// Package sessionjson renders a session and its messages into a stable
// JSON shape used by both the `crush session show --json` CLI and the
// passive on-disk archive (see internal/archive).
//
// Keeping a single rendering function means the two consumers can
// never drift in shape.  The format is intentionally human-readable
// and diff-friendly: every meaningful field has its own JSON key, and
// long blobs (tool input, tool output, message text) live on their
// own keys so a per-line `git diff` is meaningful when a session is
// re-snapshotted.
package sessionjson

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/session"
)

// Snapshot is the top-level JSON document for a single session.
type Snapshot struct {
	Meta     Meta      `json:"meta"`
	Messages []Message `json:"messages"`
}

// Meta describes the session itself: identity, costs, loaded skills.
type Meta struct {
	ID               string  `json:"id"`
	UUID             string  `json:"uuid"`
	Title            string  `json:"title"`
	Created          string  `json:"created"`
	Modified         string  `json:"modified"`
	Cost             float64 `json:"cost"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	Skills           []Skill `json:"skills,omitempty"`
	// SelectedModels is the per-session pin of large/small model
	// configurations (provider, model id, reasoning effort, thinking,
	// max_tokens, ...) as set by the user via the model picker /
	// thinking toggle / reasoning effort dialog.  Embedded directly so
	// `git diff` on a re-snapshotted archive surfaces a model swap as
	// a focused, readable change.  Omitted entirely on legacy or
	// freshly-created sessions that have no pin yet.
	SelectedModels map[config.SelectedModelType]config.SelectedModel `json:"selected_models,omitempty"`
	// ModelUsage is the per-(role, model) spend/token breakdown the
	// sidebar renders, snapshotted at archive time.  Map key follows
	// session.ModelUsageKey ("main:provider/model" vs "subagent:...");
	// values are the raw tallies.  Omitted on legacy sessions that
	// never ran an API call under the new accounting code.
	ModelUsage map[string]*session.ModelUsage `json:"model_usage,omitempty"`
	// ParentUUID links a sub-agent session (agent task tool,
	// agentic_fetch) back to the session that spawned it.  Empty for
	// top-level sessions.
	ParentUUID string `json:"parent_uuid,omitempty"`
}

// Skill records a SKILL.md that was loaded during the session.  We
// extract these from `view` tool results so the metadata survives
// even if the agent's reasoning trace doesn't mention them
// explicitly.
type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	LoadedAt    string `json:"loaded_at"`
}

// Message is one persisted message in a session.  Streaming-only
// state (start/finish timestamps inside reasoning, partial tool input)
// is captured inside Part to keep this struct compact.
type Message struct {
	ID       string `json:"id"`
	Role     string `json:"role"`
	Created  string `json:"created"`
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	Parts    []Part `json:"parts"`
}

// Part is the discriminated-union representation of message content.
// Field set is intentionally flat so that reading a JSON archive in
// `jq` or by eye doesn't require chasing nested objects.  The Type
// field selects which other fields are populated.
type Part struct {
	Type string `json:"type"`

	// Text content
	Text string `json:"text,omitempty"`

	// Reasoning
	Thinking   string `json:"thinking,omitempty"`
	StartedAt  int64  `json:"started_at,omitempty"`
	FinishedAt int64  `json:"finished_at,omitempty"`

	// Tool timing, in Unix milliseconds.
	StartedAtMs  int64 `json:"started_at_ms,omitempty"`
	FinishedAtMs int64 `json:"finished_at_ms,omitempty"`

	// Tool call
	ToolCallID string `json:"tool_call_id,omitempty"`
	Name       string `json:"name,omitempty"`
	Input      string `json:"input,omitempty"`

	// Tool result
	Content  string `json:"content,omitempty"`
	IsError  bool   `json:"is_error,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`

	// Binary
	Size int64 `json:"size,omitempty"`

	// Image URL
	URL    string `json:"url,omitempty"`
	Detail string `json:"detail,omitempty"`

	// Subagent report
	Label  string `json:"label,omitempty"`
	Output string `json:"output,omitempty"`
	Failed bool   `json:"failed,omitempty"`

	// Finish
	Reason string `json:"reason,omitempty"`
	Time   int64  `json:"time,omitempty"`
}

// Render builds a Snapshot from a session and its message list.  Both
// the CLI (`crush session show --json`) and the on-disk archive call
// this; the archive caller pretty-prints with two-space indent so each
// part lands on its own line for clean diffs, and the CLI compacts.
func Render(sess session.Session, msgs []*message.Message) Snapshot {
	skills := extractSkills(msgs)
	out := Snapshot{
		Meta: Meta{
			ID:               session.HashID(sess.ID),
			UUID:             sess.ID,
			Title:            sess.Title,
			Created:          time.Unix(sess.CreatedAt, 0).Format(time.RFC3339),
			Modified:         time.Unix(sess.UpdatedAt, 0).Format(time.RFC3339),
			Cost:             sess.Cost,
			PromptTokens:     sess.PromptTokens,
			CompletionTokens: sess.CompletionTokens,
			TotalTokens:      sess.PromptTokens + sess.CompletionTokens,
			Skills:           skills,
			SelectedModels:   sess.SelectedModels,
			ModelUsage:       sess.ModelUsage,
			ParentUUID:       sess.ParentSessionID,
		},
		Messages: make([]Message, len(msgs)),
	}
	for i, msg := range msgs {
		out.Messages[i] = Message{
			ID:       msg.ID,
			Role:     string(msg.Role),
			Created:  time.Unix(msg.CreatedAt, 0).Format(time.RFC3339),
			Model:    msg.Model,
			Provider: msg.Provider,
			Parts:    convertParts(msg.Parts),
		}
	}
	return out
}

// extractSkills walks the message stream looking for `view` tool
// results whose metadata identifies a SKILL.md.  Each skill is
// reported once at the time of its first load; later re-views are
// ignored.  Output is sorted by load time (then name) so successive
// renders of the same session are diff-stable.
func extractSkills(msgs []*message.Message) []Skill {
	var skills []Skill
	seen := make(map[string]bool)

	for _, msg := range msgs {
		for _, part := range msg.Parts {
			tr, ok := part.(message.ToolResult)
			if !ok || tr.Metadata == "" {
				continue
			}
			var meta tools.ViewResponseMetadata
			if err := json.Unmarshal([]byte(tr.Metadata), &meta); err != nil {
				continue
			}
			if meta.ResourceType != tools.ViewResourceSkill || meta.ResourceName == "" {
				continue
			}
			if seen[meta.ResourceName] {
				continue
			}
			seen[meta.ResourceName] = true
			skills = append(skills, Skill{
				Name:        meta.ResourceName,
				Description: meta.ResourceDescription,
				LoadedAt:    time.Unix(msg.CreatedAt, 0).Format(time.RFC3339),
			})
		}
	}

	sort.Slice(skills, func(i, j int) bool {
		if skills[i].LoadedAt == skills[j].LoadedAt {
			return skills[i].Name < skills[j].Name
		}
		return skills[i].LoadedAt < skills[j].LoadedAt
	})
	return skills
}

// convertParts maps the in-memory ContentPart union into the flat
// Part struct used on the wire / on disk.  A new ContentPart concrete
// type added to internal/message MUST get a case here; the default
// branch emits {"type":"unknown"} so the omission is visible in the
// snapshot rather than silently dropped.
func convertParts(parts []message.ContentPart) []Part {
	result := make([]Part, 0, len(parts))
	for _, part := range parts {
		switch p := part.(type) {
		case message.TextContent:
			result = append(result, Part{
				Type: "text",
				Text: p.Text,
			})
		case message.ReasoningContent:
			result = append(result, Part{
				Type:       "reasoning",
				Thinking:   p.Thinking,
				StartedAt:  p.StartedAt,
				FinishedAt: p.FinishedAt,
			})
		case message.ToolCall:
			result = append(result, Part{
				Type:        "tool_call",
				ToolCallID:  p.ID,
				Name:        p.Name,
				Input:       p.Input,
				StartedAtMs: p.StartedAtMs,
			})
		case message.ToolResult:
			result = append(result, Part{
				Type:         "tool_result",
				ToolCallID:   p.ToolCallID,
				Name:         p.Name,
				Content:      p.Content,
				IsError:      p.IsError,
				MIMEType:     p.MIMEType,
				FinishedAtMs: p.FinishedAtMs,
			})
		case message.BinaryContent:
			result = append(result, Part{
				Type:     "binary",
				MIMEType: p.MIMEType,
				Size:     int64(len(p.Data)),
			})
		case message.ImageURLContent:
			result = append(result, Part{
				Type:   "image_url",
				URL:    p.URL,
				Detail: p.Detail,
			})
		case message.SubAgentReport:
			result = append(result, Part{
				Type:   "subagent_report",
				Label:  p.Label,
				Output: p.Output,
				Failed: p.Failed,
				Name:   p.Model,
			})
		case message.Finish:
			result = append(result, Part{
				Type:   "finish",
				Reason: string(p.Reason),
				Time:   p.Time,
			})
		default:
			result = append(result, Part{
				Type: "unknown",
			})
		}
	}
	return result
}
