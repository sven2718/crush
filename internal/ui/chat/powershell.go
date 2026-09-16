package chat

import (
	"cmp"
	"encoding/json"
	"strings"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/ui/common"
	"github.com/charmbracelet/crush/internal/ui/styles"
)

// -----------------------------------------------------------------------------
// PowerShell Tool
// -----------------------------------------------------------------------------

// PowerShellToolMessageItem is a message item that represents a powershell tool call.
type PowerShellToolMessageItem struct {
	*baseToolMessageItem
}

var _ ToolMessageItem = (*PowerShellToolMessageItem)(nil)

// NewPowerShellToolMessageItem creates a new [PowerShellToolMessageItem].
func NewPowerShellToolMessageItem(
	sty *styles.Styles,
	toolCall message.ToolCall,
	result *message.ToolResult,
	canceled bool,
) ToolMessageItem {
	return newBaseToolMessageItem(sty, toolCall, result, &PowerShellToolRenderContext{}, canceled)
}

// PowerShellToolRenderContext renders powershell tool messages.
type PowerShellToolRenderContext struct{}

// RenderTool implements the [ToolRenderer] interface.
func (p *PowerShellToolRenderContext) RenderTool(sty *styles.Styles, width int, opts *ToolRenderOpts) string {
	cappedWidth := cappedMessageWidth(width)
	if opts.IsPending() {
		return pendingTool(sty, "PowerShell", opts.Anim, opts.Compact)
	}

	var params tools.PowerShellParams
	if err := json.Unmarshal([]byte(opts.ToolCall.Input), &params); err != nil {
		params.Command = "failed to parse command"
	}

	// Check if this is a background job.
	var meta tools.PowerShellResponseMetadata
	if opts.HasResult() {
		_ = json.Unmarshal([]byte(opts.Result.Metadata), &meta)
	}

	if meta.Background {
		description := cmp.Or(meta.Description, params.Command)
		content := "Command: " + params.Command + "\n" + opts.Result.Content
		return renderJobTool(sty, opts, cappedWidth, "Start", meta.ShellID, description, content)
	}

	// Regular powershell script.
	cmd := params.Command
	if !opts.ExpandedContent {
		cmd = strings.ReplaceAll(cmd, "\n", " ")
	}
	cmd = strings.ReplaceAll(cmd, "\t", "    ")
	if highlighted, err := common.SyntaxHighlightLexerName(sty, cmd, "powershell", nil); err == nil {
		cmd = highlighted
	}
	toolParams := []string{cmd}
	if params.RunInBackground {
		toolParams = append(toolParams, "background", "true")
	}

	header := toolHeader(sty, opts.Status, "PowerShell", cappedWidth, opts, toolParams...)
	if opts.Compact {
		return header
	}

	if earlyState, ok := toolEarlyStateContent(sty, opts, cappedWidth); ok {
		return joinToolParts(header, earlyState)
	}

	if !opts.HasResult() {
		return header
	}

	output := meta.Output
	if output == "" && opts.Result.Content != tools.BashNoOutput {
		output = opts.Result.Content
	}
	if output == "" {
		return header
	}

	bodyWidth := cappedWidth - toolBodyLeftPaddingTotal
	body := sty.Tool.Body.Render(toolOutputPlainContent(sty, output, bodyWidth, opts.ExpandedContent))
	return joinToolParts(header, body)
}
