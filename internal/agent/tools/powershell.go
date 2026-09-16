package tools

import (
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"path/filepath"
	"strings"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/shell"
)

// PowerShellToolName is the agent-facing name of the PowerShell tool. The
// tool is only registered on Windows hosts where shell.PowerShellExe()
// resolves an interpreter.
const PowerShellToolName = "powershell"

type PowerShellParams struct {
	Description         string `json:"description" description:"A brief description of what the script does, try to keep it under 30 characters or so"`
	Command             string `json:"command" description:"The PowerShell script to execute, written exactly as you would paste it into a PowerShell prompt - no extra quoting or escaping, newlines welcome"`
	WorkingDir          string `json:"working_dir,omitempty" description:"The working directory to execute the script in (defaults to current directory)"`
	RunInBackground     bool   `json:"run_in_background,omitempty" description:"Set to true (boolean) to run this script in the background. Use job_output to read the output later."`
	AutoBackgroundAfter int    `json:"auto_background_after,omitempty" description:"Seconds to wait before automatically moving the script to a background job (default: 60)"`
}

// The permission request and response metadata intentionally alias the bash
// tool's wire types: the two tools carry identical information, and the
// aliasing lets the UI and the herdr permission bridge handle powershell
// through the existing bash code paths.
type (
	PowerShellPermissionsParams = BashPermissionsParams
	PowerShellResponseMetadata  = BashResponseMetadata
)

//go:embed powershell.md.tpl
var powerShellDescriptionTmpl []byte

var powerShellDescriptionTpl = template.Must(
	template.New("powershellDescription").
		Parse(string(powerShellDescriptionTmpl)),
)

type powerShellDescriptionData struct {
	Exe            string
	Legacy         bool
	MaxChars       int
	BannedCommands string
}

func powerShellDescription(banned []string) string {
	return renderTemplate(powerShellDescriptionTpl, powerShellDescriptionData{
		Exe:            filepath.Base(shell.PowerShellExe()),
		Legacy:         shell.PowerShellExeIsLegacy(),
		MaxChars:       shell.MaxPowerShellScriptChars,
		BannedCommands: strings.Join(banned, ", "),
	})
}

// NewPowerShellTool constructs the powershell tool. It mirrors the bash
// tool's shape - permission-gated execution, background-job orchestration
// via runManagedCommand - but executes through a real PowerShell process
// (pwsh preferred, Windows PowerShell 5.1 as fallback), which removes every
// bash-quoting layer between the model and Windows-native commands.
//
// Two deliberate divergences from the bash tool:
//   - Every call prompts for permission. The safe-read-only fast path is
//     built on bash command names and does not translate to PowerShell.
//   - The banned-command list is enforced by a best-effort text scan
//     (checkPowerShellBlocked), not a syntax-tree walk.
func NewPowerShellTool(permissions permission.Service, workingDir string) fantasy.AgentTool {
	banned := bannedCommands
	return fantasy.NewAgentTool(
		PowerShellToolName,
		powerShellDescription(banned),
		func(ctx context.Context, params PowerShellParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Command == "" {
				return fantasy.NewTextErrorResponse("missing command"), nil
			}

			// Determine working directory
			execWorkingDir := cmp.Or(params.WorkingDir, workingDir)

			if err := checkPowerShellBlocked(params.Command, banned); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for executing powershell")
			}
			p, err := permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:   sessionID,
					Path:        execWorkingDir,
					ToolCallID:  call.ID,
					ToolName:    PowerShellToolName,
					Action:      "execute",
					Description: fmt.Sprintf("Execute PowerShell: %s", params.Command),
					Params:      PowerShellPermissionsParams(params),
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return NewPermissionDeniedResponse(), nil
			}

			execFn := func(ctx context.Context, stdout, stderr io.Writer) error {
				return shell.RunPowerShell(ctx, execWorkingDir, stdout, stderr, params.Command)
			}
			return runManagedCommand(ctx, execFn, params.Command, params.Description, execWorkingDir, params.RunInBackground, params.AutoBackgroundAfter)
		},
	)
}

// checkPowerShellBlocked applies the banned-command list to a PowerShell
// script. PowerShell's real tokenizer is not available in-process, so this
// deliberately simple scan cuts the script into statement/pipeline segments
// and checks each segment's command name (path, call operator, and .exe
// decoration stripped) case-insensitively. It is blind to quoting and
// expansions and exists to catch plain invocations, not to prove a script
// safe - the permission prompt is the actual gate for this tool.
func checkPowerShellBlocked(script string, banned []string) error {
	if len(banned) == 0 {
		return nil
	}
	bannedSet := make(map[string]struct{}, len(banned))
	for _, cmd := range banned {
		bannedSet[strings.ToLower(cmd)] = struct{}{}
	}

	for segment := range strings.FieldsFuncSeq(script, func(r rune) bool {
		return strings.ContainsRune(";|&\r\n", r)
	}) {
		name := strings.TrimLeft(segment, "( \t")
		if i := strings.IndexAny(name, " \t"); i >= 0 {
			name = name[:i]
		}
		name = strings.Trim(name, `"'`)
		raw := name

		// Normalize to a bare command name: strip any path prefix (either
		// slash direction) and a trailing .exe.
		if i := strings.LastIndexAny(name, `/\`); i >= 0 {
			name = name[i+1:]
		}
		name = strings.ToLower(strings.TrimSuffix(name, ".exe"))

		if _, blocked := bannedSet[name]; blocked {
			return fmt.Errorf("command is not allowed for security reasons: %q", raw)
		}
	}
	return nil
}
