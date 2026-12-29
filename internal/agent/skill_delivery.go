package agent

import (
	"context"
	"encoding/json"
	"strings"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/skills"
)

// The picker records names, not tool calls. At the first step that sees
// a selection, freeze its instructions alongside the conversation. This
// also handles a pick made while idle or just before a cancelled request.
// Never insert it retroactively into a prefix the model has already seen.
func (a *sessionAgent) pendingSkillMessages(ctx context.Context, id string, history []fantasy.Message, delivered map[string]bool) ([]fantasy.Message, error) {
	sess, err := a.sessions.Get(ctx, id)
	if err != nil || len(sess.LoadedSkills) == 0 {
		return nil, err
	}
	// Tool activations have their own snapshots, including calls that
	// just finished and haven't been converted to system messages yet.
	for _, msg := range history {
		if msg.Role != fantasy.MessageRoleTool {
			continue
		}
		_, activations := skillActivations(msg)
		for _, meta := range activations {
			delivered[meta.SkillName] = true
		}
	}
	var available []*skills.Skill
	var pending []fantasy.Message
	for _, name := range sess.LoadedSkills {
		if delivered[name] {
			continue
		}
		if available == nil {
			available = a.effectiveSkills(ctx)
		}
		for _, sk := range available {
			if sk.Name != name {
				continue
			}
			xml := skills.LoadedSkillsToPromptXML([]*skills.Skill{sk})
			_, err := a.messages.Create(ctx, id, message.CreateMessageParams{
				Role:  message.System,
				Parts: []message.ContentPart{message.TextContent{Text: name, Context: xml}},
			})
			if err != nil {
				return nil, err
			}
			delivered[name] = true
			pending = append(pending, fantasy.NewSystemMessage(xml))
			break
		}
	}
	return pending, nil
}

// injectMidConversationSkills turns recorded load_skill activations into
// persistent system instructions at the point where they first took effect.
//
// The activation's exact XML snapshot lives in the tool result metadata. This
// makes the transformation deterministic across steps, restarts, and forks:
// replay never re-reads a SKILL.md that may since have changed. Each batch is
// inserted after the complete run of tool results, not between two results,
// which is Anthropic's required placement for mid-conversation system messages.
//
// The transformation is idempotent. PrepareStep calls it on history that may
// already contain messages injected by the initial preparePrompt pass, so a
// matching system message immediately following its activation is kept rather
// than duplicated.
func injectMidConversationSkills(messages []fantasy.Message) []fantasy.Message {
	out := make([]fantasy.Message, 0, len(messages))
	var pending []string

	for i := 0; i < len(messages); {
		msg := messages[i]
		hasToolResults, activations := skillActivations(msg)
		if hasToolResults {
			out = append(out, msg)
			for _, meta := range activations {
				pending = append(pending, meta.SkillXML)
			}
			i++
			continue
		}

		if len(pending) > 0 {
			for _, xml := range pending {
				if i < len(messages) && isSystemMessageWithText(messages[i], xml) {
					out = append(out, messages[i])
					i++
				} else {
					out = append(out, fantasy.NewSystemMessage(xml))
				}
			}
			pending = nil
			// The current non-tool message still needs to be emitted unless a
			// matching injected message consumed it above.
			continue
		}

		out = append(out, msg)
		i++
	}

	for _, xml := range pending {
		out = append(out, fantasy.NewSystemMessage(xml))
	}
	return out
}

// skillActivations reports whether a message carries tool results and returns
// the rendered skill snapshots attached to those results. Other tools' metadata
// is deliberately ignored.
func skillActivations(msg fantasy.Message) (bool, []tools.LoadSkillResponseMetadata) {
	var hasToolResults bool
	var activations []tools.LoadSkillResponseMetadata
	for _, part := range msg.Content {
		result, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
		if !ok {
			continue
		}
		hasToolResults = true
		if !strings.Contains(result.ClientMetadata, `"skill_xml"`) {
			continue
		}
		var metadata tools.LoadSkillResponseMetadata
		if json.Unmarshal([]byte(result.ClientMetadata), &metadata) != nil || metadata.SkillXML == "" || metadata.AlreadyLoaded {
			continue
		}
		activations = append(activations, metadata)
	}
	return hasToolResults, activations
}

func isSystemMessageWithText(msg fantasy.Message, text string) bool {
	if msg.Role != fantasy.MessageRoleSystem {
		return false
	}
	var got string
	for _, part := range msg.Content {
		if textPart, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok {
			got += textPart.Text
		}
	}
	return got == text
}
