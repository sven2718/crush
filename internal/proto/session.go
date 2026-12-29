package proto

import "github.com/charmbracelet/crush/internal/config"

// Session represents a session in the proto layer.
//
// IsBusy is computed on read (it is not persisted with the session) and
// reflects whether an agent run is currently in flight for this session.
// It is populated by REST handlers in internal/server/proto.go from the
// workspace's AgentCoordinator. The Session SSE event path does not set
// it, since SSE consumers can compute presence from other agent signals.
//
// AttachedClients counts the number of clients currently viewing this
// session — i.e. entries in the workspace's clients map whose
// currentSessionID equals this session's ID and which have at least one
// live SSE stream. Hold-only clients (streams == 0) do not contribute.
// Like IsBusy, it is computed on read by REST handlers.
type Session struct {
	ID               string                                            `json:"id"`
	ParentSessionID  string                                            `json:"parent_session_id"`
	Title            string                                            `json:"title"`
	MessageCount     int64                                             `json:"message_count"`
	PromptTokens     int64                                             `json:"prompt_tokens"`
	CompletionTokens int64                                             `json:"completion_tokens"`
	EstimatedUsage   bool                                              `json:"estimated_usage,omitempty"`
	SummaryMessageID string                                            `json:"summary_message_id"`
	Cost             float64                                           `json:"cost"`
	Todos            []Todo                                            `json:"todos,omitempty"`
	SelectedModels   map[config.SelectedModelType]config.SelectedModel `json:"selected_models,omitempty"`
	ModelUsage       map[string]*ModelUsage                            `json:"model_usage,omitempty"`
	LoadedSkills     []string                                          `json:"loaded_skills,omitempty"`
	GitStatus        string                                            `json:"git_status,omitempty"`
	SystemPrompt     string                                            `json:"system_prompt,omitempty"`
	Channel          string                                            `json:"channel,omitempty"`
	CreatedAt        int64                                             `json:"created_at"`
	UpdatedAt        int64                                             `json:"updated_at"`
	IsBusy           bool                                              `json:"is_busy"`
	AttachedClients  int                                               `json:"attached_clients"`
}

// ModelUsage is the wire form of one per-model session usage tally.
type ModelUsage struct {
	Provider            string  `json:"provider"`
	Model               string  `json:"model"`
	Role                string  `json:"role"`
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens,omitempty"`
	CacheReadTokens     int64   `json:"cache_read_tokens,omitempty"`
	ReasoningTokens     int64   `json:"reasoning_tokens,omitempty"`
	Cost                float64 `json:"cost"`
	FirstUsed           int64   `json:"first_used"`
	LastUsed            int64   `json:"last_used"`
}

// SessionRename is the body of PUT /workspaces/{id}/sessions/{sid}.
type SessionRename struct {
	Title string `json:"title"`
}

// Todo represents a single todo entry on a session in the proto layer.
type Todo struct {
	Content    string `json:"content"`
	Status     string `json:"status"`
	ActiveForm string `json:"active_form"`
}
