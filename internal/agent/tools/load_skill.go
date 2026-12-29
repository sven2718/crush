package tools

import (
	"context"
	_ "embed"
	"fmt"
	"slices"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/charmbracelet/crush/internal/skills"
)

//go:embed load_skill.md
var loadSkillDescription string

// LoadSkillToolName is the registered tool name surfaced to models.
const LoadSkillToolName = "load_skill"

// LoadSkillParams is the JSON schema seen by models.  The single
// `name` parameter must match an active skill's name from
// <available_skills>; anything else returns a NewTextErrorResponse so
// the model gets feedback rather than blowing up the whole step.
type LoadSkillParams struct {
	Name string `json:"name" description:"The name of the skill to load, exactly as listed in <available_skills>"`
}

// LoadSkillResponseMetadata travels back to the UI in the tool result's
// client metadata so the chat layer can render a distinct "skill
// loaded" affordance rather than dumping the raw confirmation text.
// Inspired by the existing skill-view path in view.go (which sets
// ViewResourceSkill). SkillXML is an exact activation-time snapshot used by
// the agent to reconstruct a mid-conversation system message on
// replay; it is metadata, not model-facing tool output.
type LoadSkillResponseMetadata struct {
	SkillName        string `json:"skill_name"`
	SkillDescription string `json:"skill_description,omitempty"`
	SkillXML         string `json:"skill_xml,omitempty"`
	AlreadyLoaded    bool   `json:"already_loaded,omitempty"`
}

// NewLoadSkillTool builds the load_skill tool. activeSkills is the
// startup fallback; when effectiveSkills is supplied, each invocation
// resolves the live config and repository toggle state instead.
//
// Only the first load carries instructions. Repeated calls acknowledge the
// active skill without adding another copy to the conversation.
func NewLoadSkillTool(sessions session.Service, activeSkills []*skills.Skill, effectiveSkills ...func(context.Context) []*skills.Skill) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		LoadSkillToolName,
		loadSkillDescription,
		func(ctx context.Context, params LoadSkillParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for loading a skill")
			}
			if params.Name == "" {
				return fantasy.NewTextErrorResponse("name is required"), nil
			}

			available := activeSkills
			if len(effectiveSkills) > 0 && effectiveSkills[0] != nil {
				available = effectiveSkills[0](ctx)
			}
			var sk *skills.Skill
			for _, candidate := range available {
				if candidate.Name == params.Name {
					sk = candidate
					break
				}
			}
			if sk == nil {
				// Soft error so the model can re-read <available_skills>
				// and pick a real name rather than killing the step.
				return fantasy.NewTextErrorResponse(fmt.Sprintf(
					"unknown skill %q; check <available_skills> for the exact name", params.Name)), nil
			}
			if sk.DisableModelInvocation {
				// disable-model-invocation is the front-matter opt-out
				// for user-only skills.  Same soft-error shape; the
				// model probably shouldn't have called this in the
				// first place, but a refusal it can recover from is
				// better than a hard step failure.
				return fantasy.NewTextErrorResponse(fmt.Sprintf(
					"skill %q is marked disable-model-invocation and can only be loaded by a user command", sk.Name)), nil
			}

			// Idempotent: if the skill is already in the set, we still
			// return a successful response with AlreadyLoaded=true so
			// the model gets a useful confirmation, but we skip the
			// DB write.
			currentSession, err := sessions.Get(ctx, sessionID)
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("failed to get session: %w", err)
			}

			alreadyLoaded := slices.Contains(currentSession.LoadedSkills, sk.Name)
			if !alreadyLoaded {
				updated := append([]string(nil), currentSession.LoadedSkills...)
				updated = append(updated, sk.Name)
				if err := sessions.SaveLoadedSkills(ctx, sessionID, updated); err != nil {
					return fantasy.ToolResponse{}, fmt.Errorf("failed to save loaded skills: %w", err)
				}
			}

			var msg string
			if alreadyLoaded {
				msg = fmt.Sprintf("Skill %q was already loaded; its instructions are already part of your system context.", sk.Name)
			} else {
				msg = fmt.Sprintf("Skill %q loaded. Its instructions take effect on the next model step.", sk.Name)
			}

			metadata := LoadSkillResponseMetadata{
				SkillName:        sk.Name,
				SkillDescription: sk.Description,
				AlreadyLoaded:    alreadyLoaded,
			}
			if !alreadyLoaded {
				metadata.SkillXML = skills.LoadedSkillsToPromptXML([]*skills.Skill{sk})
			}
			return fantasy.WithResponseMetadata(fantasy.NewTextResponse(msg), metadata), nil
		},
	)
}
