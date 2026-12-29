package agent

import (
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/stretchr/testify/require"
)

func TestTurnContextChangesModelConfiguration(t *testing.T) {
	t.Parallel()
	previous := session.Session{LastModelConfig: `{"model":"old","provider":"fake","reasoning_effort":"low"}`}
	current := Model{ModelCfg: config.SelectedModel{Provider: "fake", Model: "old", ReasoningEffort: "high"}}
	notices := turnContextChanges(previous, modelConfigFingerprint(current), "", "Old Model")
	require.Equal(t, []string{"Your Crush model configuration has changed; you are now running under Old Model."}, notices)

	previous.LastModelConfig = modelConfigFingerprint(current)
	require.Empty(t, turnContextChanges(previous, modelConfigFingerprint(current), "", "Old Model"))
}

func TestTurnContextChangesGitState(t *testing.T) {
	t.Parallel()
	previous := session.Session{LastGitStatus: "Status: clean\n"}
	notices := turnContextChanges(previous, "", "Current branch: main\nStatus:\n M main.go\nRecent commits:\nabc123 latest\n", "")
	require.Len(t, notices, 1)
	require.Contains(t, notices[0], "git repository state has changed")
	require.Contains(t, notices[0], " M main.go")
	require.Contains(t, notices[0], "abc123 latest")
}

func TestRunPersistsModelChangeAsSystemNotice(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	model := Model{
		Model:      &finishStreamModel{text: "hello"},
		CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000},
		ModelCfg:   config.SelectedModel{Provider: "fake", Model: "old"},
	}
	sa := NewSessionAgent(SessionAgentOptions{
		Models:   func() ModelSet { return ModelSet{Large: model, Small: model} },
		Sessions: env.sessions,
		Messages: env.messages,
		Cfg:      testConfigStore(),
	}).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "model change")
	require.NoError(t, err)
	sess.SystemPrompt = "base"
	sess, err = env.sessions.Save(t.Context(), sess)
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "first", Model: model})
	require.NoError(t, err)
	model.ModelCfg.Model = "new"
	sa.models = func() ModelSet { return ModelSet{Large: model, Small: model} }
	persisted, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "second", Model: model})
	require.NoError(t, err)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var systemNotices []message.Message
	for _, msg := range msgs {
		if msg.Role == message.System {
			systemNotices = append(systemNotices, msg)
		}
	}
	require.Len(t, systemNotices, 1, "messages: %#v", msgs)
	require.Contains(t, systemNotices[0].Content().Text, "you are now running under new")

	persisted, err = env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, modelConfigFingerprint(model), persisted.LastModelConfig)
	require.Empty(t, turnContextChanges(persisted, modelConfigFingerprint(model), persisted.LastGitStatus, "new"))

	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "third", Model: model})
	require.NoError(t, err)
	msgs, err = env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	systemNotices = systemNotices[:0]
	for _, msg := range msgs {
		if msg.Role == message.System {
			systemNotices = append(systemNotices, msg)
		}
	}
	require.Len(t, systemNotices, 1, "an unchanged turn does not repeat the notice")
}

func TestPrepareTurnContextHistory(t *testing.T) {
	t.Parallel()
	sa := &sessionAgent{isSubAgent: true}
	prefix := turnContextChangesText([]string{"model changed"})
	msgs := []message.Message{
		{Role: message.System, Parts: []message.ContentPart{message.TextContent{Text: "model changed"}}},
		{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "hello", Context: prefix}}},
	}
	history, _ := sa.preparePrompt(msgs, false, false)
	require.Equal(t, []fantasy.Message{fantasy.NewUserMessage(prefix + "hello")}, history)
}
