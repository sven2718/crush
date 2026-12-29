package agent

import (
	"context"
	"encoding/json"
	"testing"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/skills"
	"github.com/stretchr/testify/require"
)

func skillResult(t *testing.T, id, xml string) fantasy.ToolResultPart {
	t.Helper()
	metadata, err := json.Marshal(tools.LoadSkillResponseMetadata{SkillXML: xml})
	require.NoError(t, err)
	return fantasy.ToolResultPart{
		ToolCallID:     id,
		Output:         fantasy.ToolResultOutputContentText{Text: "loaded"},
		ClientMetadata: string(metadata),
	}
}

func plainToolResult(id string) fantasy.ToolResultPart {
	return fantasy.ToolResultPart{
		ToolCallID: id,
		Output:     fantasy.ToolResultOutputContentText{Text: "done"},
	}
}

func TestRunFreezesSystemPrompt(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	model := &replayProbeModel{}
	agent := testSessionAgent(env, model, &finishStreamModel{text: "title"}, "original prompt").(*sessionAgent)
	agent.models = fixedModels(
		Model{Model: model},
		Model{Model: &finishStreamModel{text: "title"}},
	)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	_, err = agent.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "continue"})
	require.NoError(t, err)

	frozen, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "original prompt", frozen.SystemPrompt)

	agent.SetSystemPrompt("edited template and a new date")
	agent.models = fixedModels(
		Model{Model: model, ModelCfg: config.SelectedModel{Model: "replacement"}},
		Model{Model: &finishStreamModel{text: "title"}},
	)
	_, err = agent.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "continue"})
	require.NoError(t, err)

	calls := model.recordedCalls()
	require.Len(t, calls, 3)
	require.Equal(t, calls[0].Prompt[0], calls[2].Prompt[0])
	require.True(t, isSystemMessageWithText(calls[2].Prompt[0], "original prompt"))
	// The replacement model must hear about the switch before it replies.
	request := calls[2].Prompt
	require.Equal(t, fantasy.MessageRoleAssistant, request[len(request)-2].Role)
	user := request[len(request)-1]
	require.Equal(t, fantasy.MessageRoleUser, user.Role)
	const notice = "Your Crush model configuration has changed; you are now running under replacement."
	require.Equal(t, fantasy.NewUserMessage("<system_reminder>"+notice+"</system_reminder>\n\ncontinue").Content, user.Content)
}

func TestManualSkillSurvivesToolStep(t *testing.T) {
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	sk := &skills.Skill{Name: "manual", Instructions: "original"}
	require.NoError(t, env.sessions.SaveLoadedSkills(t.Context(), sess.ID, []string{sk.Name}))
	model := &replayProbeModel{}
	a := testSessionAgent(env, model, &finishStreamModel{text: "title"}, "system").(*sessionAgent)
	a.effectiveSkills = func(context.Context) []*skills.Skill { return []*skills.Skill{sk} }
	_, err = a.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "start"})
	require.NoError(t, err)
	calls := model.recordedCalls()
	require.Len(t, calls, 2)
	index := len(calls[0].Prompt) - 1
	xml := skills.LoadedSkillsToPromptXML([]*skills.Skill{sk})
	for _, call := range calls {
		require.True(t, isSystemMessageWithText(call.Prompt[index], xml))
	}
}

func TestManualSkillSurvivesModelSwitch(t *testing.T) {
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := &replayProbeModel{}
	small := &finishStreamModel{text: "title"}
	sk := &skills.Skill{Name: "manual", Instructions: "original"}
	xml := skills.LoadedSkillsToPromptXML([]*skills.Skill{sk})
	// Simulate the picker while the first tool call is outstanding.
	echo := fantasy.NewAgentTool("echo", "Echo", func(ctx context.Context, _ struct{ Message string }, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.NewTextResponse("done"), env.sessions.SaveLoadedSkills(ctx, sess.ID, []string{sk.Name})
	})
	a := testSessionAgent(env, model, small, "system", echo).(*sessionAgent)
	a.effectiveSkills = func(context.Context) []*skills.Skill { return []*skills.Skill{sk} }
	a.models = fixedModels(Model{Model: model}, Model{Model: small})
	_, err = a.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "start"})
	require.NoError(t, err)
	sk.Instructions = "edited"
	a.models = fixedModels(Model{Model: model, ModelCfg: config.SelectedModel{Model: "replacement"}}, Model{Model: small})
	_, err = a.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "continue"})
	require.NoError(t, err)
	calls := model.recordedCalls()
	require.Len(t, calls, 3)
	index := len(calls[1].Prompt) - 1
	require.Equal(t, fantasy.MessageRoleTool, calls[1].Prompt[index-1].Role)
	for _, call := range calls[1:] {
		require.True(t, isSystemMessageWithText(call.Prompt[index], xml))
		for _, msg := range call.Prompt[index+1:] {
			require.NotEqual(t, fantasy.MessageRoleSystem, msg.Role)
		}
	}
}

func TestInjectMidConversationSkillsPlacesAndReplaysActivations(t *testing.T) {
	const (
		skillA = "<loaded_skills><skill><name>a</name></skill></loaded_skills>"
		skillB = "<loaded_skills><skill><name>b</name></skill></loaded_skills>"
	)
	messages := []fantasy.Message{
		fantasy.NewSystemMessage("base"),
		fantasy.NewUserMessage("work"),
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "loading"}}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
			skillResult(t, "a", skillA),
			skillResult(t, "b", skillB),
			// Older sessions also stored XML on no-op calls.
			fantasy.ToolResultPart{ToolCallID: "again", ClientMetadata: `{"already_loaded":true,"skill_xml":"duplicate"}`},
			plainToolResult("other"),
		}},
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "continue"}}},
	}

	got := injectMidConversationSkills(messages)
	require.Len(t, got, 7)
	require.Equal(t, fantasy.MessageRoleTool, got[3].Role)
	require.Equal(t, fantasy.MessageRoleSystem, got[4].Role)
	require.Equal(t, fantasy.MessageRoleSystem, got[5].Role)
	require.True(t, isSystemMessageWithText(got[4], skillA))
	require.True(t, isSystemMessageWithText(got[5], skillB))
	require.Equal(t, messages[4], got[6])

	// PrepareStep reprocesses history already transformed by preparePrompt.
	// It must recognize the recorded activations rather than duplicate them.
	require.Equal(t, got, injectMidConversationSkills(got))
}

func TestInjectMidConversationSkillsWaitsForWholeToolBatch(t *testing.T) {
	const skill = "<loaded_skills>one</loaded_skills>"
	messages := []fantasy.Message{
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{skillResult(t, "a", skill)}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{plainToolResult("b")}},
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "next"}}},
	}

	got := injectMidConversationSkills(messages)
	require.Len(t, got, 4)
	require.Equal(t, fantasy.MessageRoleTool, got[0].Role)
	require.Equal(t, fantasy.MessageRoleTool, got[1].Role)
	require.True(t, isSystemMessageWithText(got[2], skill))
	require.Equal(t, fantasy.MessageRoleAssistant, got[3].Role)
}
