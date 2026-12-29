package tools

import (
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/template"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/lsp"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/shell"
)

// PowerShellToolName is the agent-facing name of the PowerShell tool. The
// tool is only registered on Windows hosts where shell.PowerShellExe()
// resolves an interpreter.
const PowerShellToolName = "powershell"

type PowerShellParams struct {
	Description         string `json:"description,omitempty" description:"A brief description of what the script does, try to keep it under 30 characters or so"`
	Command             string `json:"command" description:"The PowerShell script to execute, written exactly as you would paste it into a PowerShell prompt - no extra quoting or escaping, newlines welcome"`
	WorkingDir          string `json:"working_dir,omitempty" description:"The working directory to execute the script in (defaults to current directory)"`
	RunInBackground     bool   `json:"run_in_background,omitempty" description:"Set to true (boolean) to run this script in the background. Use job_output to read the output later."`
	AutoBackgroundAfter int    `json:"auto_background_after,omitempty" description:"Seconds to wait before automatically moving the script to a background job (default: 60)"`
	Timeout             int    `json:"timeout,omitempty" description:"Foreground: seconds before moving the script to a background job (alias for auto_background_after). With run_in_background=true: maximum runtime in seconds before termination."`
}

// The permission request and response metadata intentionally alias the bash
// tool's wire types: the two tools carry identical information, and the
// aliasing lets the UI and the herdr permission bridge handle powershell
// through the existing bash code paths.
type PowerShellPermissionsParams = BashPermissionsParams
type PowerShellResponseMetadata = BashResponseMetadata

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
	AutoApprove    bool
	BlockCommands  bool
	JobReports     bool
}

func powerShellDescription(banned []string, autoApprove, blockCommands, jobReports bool) string {
	return renderTemplate(powerShellDescriptionTpl, powerShellDescriptionData{
		Exe:            filepath.Base(shell.PowerShellExe()),
		Legacy:         shell.PowerShellExeIsLegacy(),
		MaxChars:       shell.MaxPowerShellScriptChars,
		BannedCommands: strings.Join(banned, ", "),
		AutoApprove:    autoApprove,
		BlockCommands:  blockCommands,
		JobReports:     jobReports,
	})
}

// NewPowerShellTool constructs the powershell tool. It mirrors the bash
// tool's shape - permission-gated execution, background-job orchestration
// via runManagedCommand - but executes through a real PowerShell process
// (pwsh preferred, Windows PowerShell 5.1 as fallback), which removes every
// bash-quoting layer between the model and Windows-native commands.
//
// Two deliberate divergences from the bash tool:
//   - Every call goes through the permission service. Bash's safe-read-only
//     fast path is built on bash command names and does not translate here.
//   - The banned-command list is enforced by a best-effort text scan
//     (checkPowerShellBlocked), not a syntax-tree walk.
func NewPowerShellTool(lspManager *lsp.Manager, permissions permission.Service, workingDir, spillDir string, maxBackgroundJobs int, jobs BackgroundJobs, progress pubsub.Publisher[ToolProgress], bannedCommandsOverride *[]string) fantasy.AgentTool {
	yolo := permissions.PermissionMode() == permission.PermissionModeYolo || permissions.PermissionMode() == permission.PermissionModeSysadmin
	blockCommands := permissions.PermissionMode() != permission.PermissionModeSysadmin
	banned := ResolveBannedCommands(bannedCommandsOverride)
	return fantasy.NewAgentTool(
		PowerShellToolName,
		powerShellDescription(banned, yolo, blockCommands, jobs.Reports()),
		func(ctx context.Context, params PowerShellParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Command == "" {
				return fantasy.NewTextErrorResponse("missing command"), nil
			}

			// commandFinished gates the post-run LSP cleanup below: we only
			// want to drop tracking for vanished files once we know the
			// script actually ran to completion (vs. a permission denial or
			// a still-running background job).
			var commandFinished bool
			defer func() {
				if commandFinished {
					closeMissingFilesInLSPs(ctx, lspManager)
				}
			}()

			// Determine working directory
			execWorkingDir := cmp.Or(params.WorkingDir, workingDir)

			if permissions.PermissionMode() != permission.PermissionModeSysadmin {
				if err := checkPowerShellBlocked(params.Command, banned); err != nil {
					return fantasy.NewTextErrorResponse(err.Error()), nil
				}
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
					Params: PowerShellPermissionsParams{
						Description:         params.Description,
						Command:             params.Command,
						WorkingDir:          params.WorkingDir,
						RunInBackground:     params.RunInBackground,
						AutoBackgroundAfter: params.AutoBackgroundAfter,
						Timeout:             params.Timeout,
					},
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return NewPermissionDeniedResponse(), nil
			}

			scope, err := jobs.Scope(ctx)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			execFn := func(ctx context.Context, stdout, stderr io.Writer) error {
				return shell.RunPowerShell(ctx, execWorkingDir, stdout, stderr, params.Command)
			}
			reporter := newProgressReporter(ctx, progress, sessionID, call.ID)
			resp, finished, err := runManagedCommand(ctx, scope, nil, execFn, params.Command, params.Description, execWorkingDir, spillDir, maxBackgroundJobs, params.RunInBackground, params.AutoBackgroundAfter, params.Timeout, jobs, reporter)
			commandFinished = finished
			return resp, err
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
