package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/charmbracelet/crush/internal/agent/prompt"
	"github.com/charmbracelet/crush/internal/session"
)

// turnContextChanges describes differences from the observations captured at
// the end of the previous turn. Empty observations are baselined without a
// notice, so upgrading Crush does not make every old session look changed.
func turnContextChanges(previous session.Session, modelConfig, gitStatus, modelName string) []string {
	var notices []string
	if previous.LastModelConfig != "" && previous.LastModelConfig != modelConfig {
		notices = append(notices, fmt.Sprintf("Your Crush model configuration has changed; you are now running under %s.", modelName))
	}
	if previous.LastGitStatus != "" && previous.LastGitStatus != gitStatus {
		notices = append(notices, "The git repository state has changed since your last turn. Here is the current state:\n\n"+gitStatus)
	}
	return notices
}

// captureTurnContext records the model and repository as the turn leaves them.
// Capturing git here rather than at turn start keeps the agent's own edits
// from being reported as external changes on the following turn.
func (a *sessionAgent) captureTurnContext(ctx context.Context, sessionID, modelConfig string) {
	if a.sessions == nil {
		return
	}
	gitStatus := a.currentGitStatus(ctx, "")
	if a.sessions.WorkingDir() != "" && gitStatus == "" {
		// Do not replace a good baseline with a failed git inspection.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		previous, err := a.sessions.Get(ctx, sessionID)
		if err == nil {
			gitStatus = previous.LastGitStatus
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := a.sessions.SaveTurnContext(ctx, sessionID, modelConfig, gitStatus); err != nil {
		slog.Warn("Failed to save turn context", "session_id", sessionID, "error", err)
	}
}

func (a *sessionAgent) currentGitStatus(ctx context.Context, fallback string) string {
	if a.sessions == nil || a.sessions.WorkingDir() == "" {
		return fallback
	}
	status, err := prompt.GetGitStatus(ctx, a.sessions.WorkingDir())
	if err != nil {
		slog.Warn("Failed to inspect git state between turns", "error", err)
		return fallback
	}
	return status
}

// turnContextChangesText prefixes the current prompt with the notices.
func turnContextChangesText(notices []string) string {
	var text string
	for _, notice := range notices {
		text += "<system_reminder>" + notice + "</system_reminder>\n\n"
	}
	return text
}

func modelConfigFingerprint(model Model) string {
	encoded, err := json.Marshal(model.ModelCfg)
	if err != nil {
		// SelectedModel is currently JSON-safe. Retain a useful identity if a
		// future provider-specific option introduces an unsupported value.
		return model.ModelCfg.Provider + "/" + model.ModelCfg.Model
	}
	return string(encoded)
}
