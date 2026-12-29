package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/charmbracelet/crush/internal/agent/prompt"
	"github.com/charmbracelet/crush/internal/agent/tools/mcp"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

// newGateTestCoordinator builds a minimal coordinator against a hermetic
// config: one openai-typed provider pointed at a closed port, with large and
// small models selected so model resolution and the system-prompt build both
// succeed without any network access.
func newGateTestCoordinator(t *testing.T, interactive bool) *coordinator {
	t.Helper()

	env := testEnv(t)

	crushJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"}}
}`
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "crush.json"), []byte(crushJSON), 0o644))

	cfg, err := config.Init(t.Context(), env.workingDir, "", false)
	require.NoError(t, err)
	cfg.SetupAgents()

	coord := &coordinator{
		cfg:         cfg,
		sessions:    env.sessions,
		messages:    env.messages,
		permissions: env.permissions,
		history:     env.history,
		filetracker: *env.filetracker,
		agents:      make(map[string]SessionAgent),
		interactive: interactive,
		mcp:         mcp.NewManager(cfg),
	}

	p, err := loadPrompt(cfg, "coder", prompt.WithWorkingDir(env.workingDir))
	require.NoError(t, err)
	agentCfg := cfg.Config().Agents[config.AgentCoder]

	agent, err := coord.buildAgent(context.Background(), &coord.readyWg, p, agentCfg, false)
	require.NoError(t, err)
	coord.mainAgent = agent
	coord.mainAgentName = config.AgentCoder
	coord.agents[config.AgentCoder] = agent

	return coord
}

// TestRunWaitsForMCPOnlyWhenNonInteractive pins the split behavior for
// in-flight MCP initialization.
//
// MCP servers connect asynchronously. Interactive runs must not wait for them:
// blocking the send path meant a slow stdio server (e.g. Python via uv) froze
// the TUI for the length of its connect timeout, most visibly on the first
// message of a session. Tools from late servers simply miss that run's palette
// and show up on the next one.
//
// Non-interactive runs (`crush run`, both local and client/server) get a single
// shot at the palette, so they still wait for initialization to settle.
func TestRunWaitsForMCPOnlyWhenNonInteractive(t *testing.T) {
	t.Run("non-interactive waits", func(t *testing.T) {
		coord := newGateTestCoordinator(t, false)

		// Arm the gate and never complete initialization, standing in for an
		// MCP server that is still connecting.
		coord.mcp.ArmInit()

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()

		_, err := coord.run(ctx, nil, nil, "test-session", "hello", false)
		require.ErrorContains(t, err, "MCP initialization",
			"non-interactive run must block on MCP initialization")
	})

	t.Run("interactive does not wait", func(t *testing.T) {
		coord := newGateTestCoordinator(t, true)

		coord.mcp.ArmInit()

		done := make(chan error, 1)
		go func() {
			_, err := coord.run(context.Background(), nil, nil, "test-session", "hello", false)
			done <- err
		}()

		select {
		case err := <-done:
			// The run fails for unrelated reasons (no such session, closed
			// provider port); all that matters is that it got past the gate
			// instead of parking on MCP initialization.
			if err != nil {
				require.NotContains(t, err.Error(), "MCP initialization",
					"interactive run must not block on MCP initialization")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("interactive run blocked; it must not wait for MCP initialization")
		}
	})
}

func TestPromptForTurnUsesSessionModelAndSkillToggles(t *testing.T) {
	t.Parallel()

	coord := newGateTestCoordinator(t, true)
	require.NoError(t, coord.readyWg.Wait())

	ctx := t.Context()
	p, err := prompt.NewPrompt("coder", "{{.ModelName}}:{{.GitStatus}} {{.AvailSkillXML}}", coord.skillOverrideOptions()...)
	require.NoError(t, err)
	coord.prompts = map[string]*prompt.Prompt{config.AgentCoder: p}
	coord.promptCache = make(map[string]promptRender)
	sess, err := coord.sessions.Create(ctx, "first")
	require.NoError(t, err)
	model := coord.mainAgent.Model()
	render := func() string {
		t.Helper()
		text, err := coord.promptForTurn(ctx, config.AgentCoder, sess.ID, model)
		require.NoError(t, err)
		return text
	}
	model.ModelCfg.Model = "other"
	require.Contains(t, render(), "other:")
	model.ModelCfg.Model = "mock-model"
	require.Contains(t, render(), "Mock:")
	sess, err = coord.sessions.Create(ctx, "second")
	require.NoError(t, err)
	sess.GitStatus = "second snapshot"
	_, err = coord.sessions.Save(ctx, sess)
	require.NoError(t, err)
	require.Contains(t, render(), "Mock:second snapshot")
	require.Contains(t, render(), "<name>crush-config</name>")
	require.NoError(t, coord.sessions.SetSkillDisabled(ctx, "crush-config", true, false))
	require.NotContains(t, render(), "<name>crush-config</name>")
}
