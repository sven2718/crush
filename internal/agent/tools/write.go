package tools

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"strings"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/diff"
	"github.com/charmbracelet/crush/internal/filepathext"
	"github.com/charmbracelet/crush/internal/filetracker"
	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/history"

	"github.com/charmbracelet/crush/internal/lsp"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/redact"
)

//go:embed write.md
var writeDescription string

type WriteParams struct {
	FilePath string `json:"file_path"`
	Content  string `json:"content"`
}

type WritePermissionsParams struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

type WriteResponseMetadata struct {
	Diff      string `json:"diff"`
	Additions int    `json:"additions"`
	Removals  int    `json:"removals"`
}

const WriteToolName = "write"

func NewWriteTool(
	lspManager *lsp.Manager,
	permissions permission.Service,
	files history.Service,
	filetracker filetracker.Service,
	workingDir string,
) fantasy.AgentTool {
	root := fsext.NewRoot(workingDir)
	return fantasy.NewAgentTool(
		WriteToolName,
		writeDescription,
		func(ctx context.Context, params WriteParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path is required"), nil
			}

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session_id is required")
			}

			filePath := filepathext.SmartJoin(workingDir, params.FilePath)

			fileInfo, err := os.Stat(filePath)
			var note string
			if err == nil {
				if fileInfo.IsDir() {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Path is a directory, not a file: %s", filePath)), nil
				}

				// Staleness no longer blocks the write; it only attaches an
				// advisory note to the result so the model can sanity-check
				// if it wants.
				note = stalenessNote(ctx, filetracker, sessionID, filePath, fileInfo)
			} else if !os.IsNotExist(err) {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to check file: %s", err)), nil
			}

			target := newWriteTarget(ctx, root, filePath)
			oldContent := ""
			var oldBytes []byte
			if fileInfo != nil && !fileInfo.IsDir() {
				var readErr error
				oldBytes, readErr = readFile(ctx, filePath)
				if readErr != nil {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to read file: %s", readErr)), nil
				}
				oldContent = string(oldBytes)
			}
			if err := restoreSecrets(ctx, oldContent, &params.Content); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if fileInfo != nil && oldContent == params.Content {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("File %s already contains the exact content. No changes made.", filePath)), nil
			}
			if err := redact.Exposes(ctx, oldContent, params.Content); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			diff, additions, removals := diff.GenerateDiff(
				oldContent,
				params.Content,
				strings.TrimPrefix(filePath, workingDir),
			)

			p, err := permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:   sessionID,
					Path:        target.grantPath,
					GrantKey:    target.grantKey,
					ToolCallID:  call.ID,
					ToolName:    WriteToolName,
					Action:      "write",
					Description: fmt.Sprintf("Create file %s", target.shown),
					Params: WritePermissionsParams{
						FilePath:   target.shown,
						OldContent: oldContent,
						NewContent: params.Content,
					},
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return NewPermissionDeniedResponse(WriteResponseMetadata{
					Diff:      diff,
					Additions: additions,
					Removals:  removals,
				}), nil
			}

			writeContent := fsext.ApplyEOL(params.Content, fsext.ResolveEOLForWrite(filePath, oldBytes))
			edit := editContext{ctx: ctx, files: files, filetracker: filetracker}
			if err := commitFileChange(edit, sessionID, target, oldContent, writeContent); err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to write file: %s", err)), nil
			}

			pending := notifyLSPs(ctx, lspManager, params.FilePath)

			result := fmt.Sprintf("File successfully written: %s", filePath)
			result = fmt.Sprintf("<result>\n%s\n</result>", result)
			if note != "" {
				result += "\n" + note
			}
			result += getDiagnostics(filePath, lspManager) + pending
			return fantasy.WithResponseMetadata(
				fantasy.NewTextResponse(result),
				WriteResponseMetadata{
					Diff:      diff,
					Additions: additions,
					Removals:  removals,
				},
			), nil
		},
	)
}
