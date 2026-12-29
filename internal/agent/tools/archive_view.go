package tools

import (
	"context"
	_ "embed"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/archive/archivepath"
)

const ArchiveViewToolName = "archive_view"

//go:embed archive_view.md
var archiveViewDescription string

type ArchiveViewParams struct {
	ID              string `json:"id" description:"Session UUID from archive_search results. Unique prefixes work (e.g. the first 8 characters)."`
	Offset          int    `json:"offset,omitempty" description:"Message index to start rendering from (default 0). Use with limit to page through long sessions."`
	Limit           int    `json:"limit,omitempty" description:"Maximum number of messages to render (default 0 = all, subject to max_chars)."`
	MaxChars        int    `json:"max_chars,omitempty" description:"Total output budget in characters (default 2000000, matching the view tool's 2MB cap)."`
	SkipReasoning   bool   `json:"skip_reasoning,omitempty" description:"Omit assistant reasoning (thinking) parts. Reasoning is included by default because it's the richest source for why something happened."`
	SkipToolResults bool   `json:"skip_tool_results,omitempty" description:"Omit tool_result parts (often the bulkiest content)."`
}

// archiveViewDefaultMaxChars mirrors the view tool's MaxViewSize (2 MB):
// the effective cap on a single tool result's raw data.
const archiveViewDefaultMaxChars = 2 * 1024 * 1024

func NewArchiveViewTool(dataDir string) fantasy.AgentTool {
	archiveRoot := archivepath.Root(dataDir)
	return fantasy.NewAgentTool(
		ArchiveViewToolName,
		archiveViewDescription,
		func(ctx context.Context, params ArchiveViewParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse(runArchiveView(archiveRoot, params)), nil
		},
	)
}

func runArchiveView(archiveRoot string, params ArchiveViewParams) string {
	if params.ID == "" {
		return "Error: id must not be empty"
	}
	if _, err := statArchiveRoot(archiveRoot); err != nil {
		return err.Error()
	}

	path, candidates, err := findArchiveSession(archiveRoot, params.ID)
	if err != nil {
		return fmt.Sprintf("Error locating session: %v", err)
	}
	if path == "" {
		if len(candidates) > 0 {
			var b strings.Builder
			fmt.Fprintf(&b, "id %q is ambiguous — %d sessions match. Longer prefix needed. Candidates:\n",
				params.ID, len(candidates))
			for _, c := range candidates {
				fmt.Fprintf(&b, "  %s\n", c)
			}
			return b.String()
		}
		return fmt.Sprintf("No archived session found matching id %q under %s.\nUse archive_search to find session ids by content.", params.ID, archiveRoot)
	}

	snap, err := loadArchiveSnapshot(path)
	if err != nil {
		return fmt.Sprintf("Error reading session: %v", err)
	}

	maxChars := params.MaxChars
	if maxChars <= 0 {
		maxChars = archiveViewDefaultMaxChars
	}

	offset := max(params.Offset, 0)
	if offset > len(snap.Messages) {
		offset = len(snap.Messages)
	}
	end := len(snap.Messages)
	if params.Limit > 0 && offset+params.Limit < end {
		end = offset + params.Limit
	}

	w := &archiveViewWriter{maxChars: maxChars}
	w.writeArchiveHeader(snap, path, archiveRoot, offset, end)
	for i := offset; i < end; i++ {
		if w.budget() <= 0 {
			w.printfTruncationNote(len(snap.Messages) - i)
			break
		}
		w.writeArchiveMessage(i, snap.Messages[i], params)
	}
	if !w.truncated && end < len(snap.Messages) {
		fmt.Fprintf(&w.buf, "\n[%d more messages; use offset=%d to continue]\n", len(snap.Messages)-end, end)
	}
	return w.buf.String()
}

// archiveViewWriter accumulates rendered session text under a total
// character budget.  Parts render in full; the only clipping happens
// when the global budget runs out mid-part, so a targeted view (the
// agent knows which messages it wants) never sacrifices the part it
// came for to an arbitrary per-part cap.
type archiveViewWriter struct {
	buf       strings.Builder
	maxChars  int
	truncated bool
}

func (w *archiveViewWriter) budget() int {
	return w.maxChars - w.buf.Len()
}

// write renders text under the remaining budget, marking the output
// truncated when it runs out mid-part.
func (w *archiveViewWriter) write(text string) {
	budget := w.budget()
	if budget < len(text) {
		w.buf.WriteString(text[:max(budget, 0)])
		fmt.Fprintf(&w.buf, "\n[... part truncated: showing %d of %d chars]", max(budget, 0), len(text))
		w.truncated = true
		return
	}
	w.buf.WriteString(text)
}

func (w *archiveViewWriter) printf(format string, args ...any) {
	fmt.Fprintf(&w.buf, format, args...)
}

func (w *archiveViewWriter) printfTruncationNote(remaining int) {
	fmt.Fprintf(&w.buf, "\n[output budget exhausted; %d more messages not shown — page with offset/limit or raise max_chars]\n", remaining)
	w.truncated = true
}

func (w *archiveViewWriter) writeArchiveHeader(snap *archiveSnapshot, path, archiveRoot string, offset, end int) {
	rel := path
	if r, err := filepath.Rel(archiveRoot, path); err == nil {
		rel = filepath.ToSlash(r)
	}
	w.printf("# Archived session %q\n", shortTitle(snap.Meta.Title))
	w.printf("id: %s   path: %s\n", snap.Meta.UUID, rel)
	w.printf("created: %s   modified: %s   messages: %d",
		snap.Meta.Created, snap.Meta.Modified, len(snap.Messages))
	if offset > 0 || end < len(snap.Messages) {
		w.printf("   (showing %d..%d)", offset, end-1)
	}
	w.printf("\n")
	if snap.Meta.Cost > 0 || snap.Meta.TotalTokens > 0 {
		w.printf("cost: $%.4f   tokens: %d (prompt %d + completion %d)\n",
			snap.Meta.Cost, snap.Meta.TotalTokens, snap.Meta.PromptTokens, snap.Meta.CompletionTokens)
	}
	if len(snap.Meta.SelectedModels) > 0 {
		roles := make([]string, 0, len(snap.Meta.SelectedModels))
		for role := range snap.Meta.SelectedModels {
			roles = append(roles, role)
		}
		sort.Strings(roles)
		var models []string
		for _, role := range roles {
			m := snap.Meta.SelectedModels[role]
			models = append(models, fmt.Sprintf("%s=%s/%s", role, m.Provider, m.Model))
		}
		w.printf("models: %s\n", strings.Join(models, "  "))
	}
	if len(snap.Meta.Skills) > 0 {
		var skills []string
		for _, s := range snap.Meta.Skills {
			skills = append(skills, s.Name)
		}
		w.printf("skills: %s\n", strings.Join(skills, ", "))
	}
	w.printf("\n")
}

func (w *archiveViewWriter) writeArchiveMessage(idx int, msg archiveMessage, params ArchiveViewParams) {
	w.printf("── [msg %d · %s · %s]", idx, msg.Role, msg.Created)
	if msg.Provider != "" || msg.Model != "" {
		w.printf(" · %s/%s", msg.Provider, msg.Model)
	}
	w.printf("\n")

	for _, part := range msg.Parts {
		switch part.Type {
		case "text":
			w.write(part.Text)
			w.printf("\n")
		case "reasoning":
			if params.SkipReasoning {
				w.printf("<reasoning omitted: %d chars>\n", len(part.Thinking))
				continue
			}
			w.printf("<reasoning>\n")
			w.write(part.Thinking)
			w.printf("\n</reasoning>\n")
		case "tool_call":
			w.printf("→ tool_call %s:\n", part.Name)
			w.write(part.Input)
			w.printf("\n")
		case "tool_result":
			if params.SkipToolResults {
				w.printf("← tool_result %s omitted (%d chars)\n", part.Name, len(part.Content))
				continue
			}
			errMark := ""
			if part.IsError {
				errMark = " (error)"
			}
			w.printf("← tool_result %s%s:\n", part.Name, errMark)
			w.write(part.Content)
			w.printf("\n")
		case "subagent_report":
			status := ""
			if part.Failed {
				status = " (failed)"
			}
			w.printf("← subagent report %s%s", part.Label, status)
			if part.Name != "" {
				w.printf(" · %s", part.Name)
			}
			w.printf(":\n")
			w.write(part.Output)
			w.printf("\n")
		case "finish":
			// finish markers carry no prose; skip them.
		default:
			// binary/image_url/unknown stubs: note their presence
			// without pretending to render them.
			w.printf("[%s part]\n", part.Type)
		}
		if w.budget() <= 0 {
			return
		}
	}
	w.printf("\n")
}
