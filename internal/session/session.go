package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/agent/prompt"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/event"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/google/uuid"
	"github.com/zeebo/xxh3"
)

// ErrNotFound is returned when a session does not exist.
var ErrNotFound = errors.New("session not found")

// ErrEmptyTitle is returned when renaming a session to a blank title.
var ErrEmptyTitle = errors.New("title is required")

type TodoStatus string

const (
	TodoStatusPending    TodoStatus = "pending"
	TodoStatusInProgress TodoStatus = "in_progress"
	TodoStatusCompleted  TodoStatus = "completed"
)

// HashID returns the XXH3 hash of a session ID (UUID) as a hex string.
func HashID(id string) string {
	h := xxh3.New()
	h.WriteString(id)
	return fmt.Sprintf("%x", h.Sum(nil))
}

type Todo struct {
	Content    string     `json:"content"`
	Status     TodoStatus `json:"status"`
	ActiveForm string     `json:"active_form"`
}

// HasIncompleteTodos returns true if there are any non-completed todos.
func HasIncompleteTodos(todos []Todo) bool {
	for _, todo := range todos {
		if todo.Status != TodoStatusCompleted {
			return true
		}
	}
	return false
}

type Session struct {
	ID               string
	ParentSessionID  string
	Title            string
	MessageCount     int64
	PromptTokens     int64
	CompletionTokens int64
	EstimatedUsage   bool
	SummaryMessageID string
	// SummaryCutMessageID is the first message the checkpoint left untouched.
	// Everything before it was folded into the summary; everything from it on
	// still goes to the model verbatim. Empty when a checkpoint replaced the
	// whole transcript.
	SummaryCutMessageID string
	// PrevSummaryMessageID and PrevSummaryCutMessageID hold the checkpoint
	// that was active before the current one, so undo restores it instead of
	// falling all the way back to the raw history.
	PrevSummaryMessageID    string
	PrevSummaryCutMessageID string
	Cost                    float64
	Todos                   []Todo
	SelectedModels          map[config.SelectedModelType]config.SelectedModel
	// ModelUsage breaks the session's lifetime spend out per (role, model).
	// Role is "main" for models used as the session's primary agent and
	// "subagent" for models that were used to service `agent`/sub-agent
	// tool calls (merged in from child sessions via
	// updateParentSessionCost).  Both groups can hold multiple entries:
	// switching the primary model mid-session adds a new "main" row
	// without erasing the previous model's tally, and parallel sub-agent
	// invocations can light up several "subagent" rows.
	//
	// Persisted as a JSON map in the `model_usage` column; nil on legacy
	// sessions and on sessions that have not yet completed an API call.
	ModelUsage map[string]*ModelUsage
	// LoadedSkills is the set of skill names the model has explicitly
	// loaded via the `load_skill` tool. Their bodies become persistent
	// system instructions, either in the top-level prompt or in appended
	// system messages, according to the model's delivery mode.
	//
	// Persisted as a JSON array in the `loaded_skills` column; nil on
	// legacy sessions and on freshly created sessions. Set semantics:
	// load_skill is idempotent.
	LoadedSkills []string
	// GitStatus is the snapshot of the working directory's git state
	// captured at the moment the session was created.  It is rendered
	// verbatim into every system prompt for this session so models do
	// not confuse the initial repo state with dynamic changes that
	// happen later in the conversation.
	GitStatus string
	Channel   string
	// SystemPrompt is the exact top-level prompt first sent by an
	// append-only session. Once set, later runs reuse it verbatim so
	// preserved-thinking prefixes survive restarts and template edits.
	SystemPrompt string
	// LastModelConfig and LastGitStatus describe the context at the end of
	// the previous turn. They let the next turn notice changes made while
	// the agent was idle, including across a Crush restart.
	LastModelConfig string
	LastGitStatus   string
	CreatedAt       int64
	UpdatedAt       int64
}

// ModelUsageRoleMain tags entries for calls the parent agent made.
const ModelUsageRoleMain = "main"

// ModelUsageRoleSubAgent tags entries that were rolled up from child
// (sub-agent) sessions.  Nested sub-agents flatten to a single
// "subagent" role at the top-level session: the sidebar's audience is
// the user, who cares about "what did sub-agents cost me", not the
// depth at which a particular sub-call lived.
const ModelUsageRoleSubAgent = "subagent"

// ModelUsage tracks a single (role, provider, model) tally for a
// session.  Tokens are cumulative across every API call the
// (role, model) pair has served, including cache hits and reasoning.
// Cost is the same dollar number that gets added to Session.Cost.
//
// FirstUsed/LastUsed are unix timestamps; useful so the sidebar can
// order rows by when the model first showed up rather than by map
// iteration order.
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

// ModelUsageKey is the canonical map key for ModelUsage entries.  Same
// (provider, model) used in both roles intentionally produces two
// rows; collapsing them would lose Sven's "what did sub-agents cost
// me separately" use case.
func ModelUsageKey(role, provider, model string) string {
	return role + ":" + provider + "/" + model
}

type Service interface {
	pubsub.Subscriber[Session]
	Create(ctx context.Context, title string) (Session, error)
	CreateTitleSession(ctx context.Context, parentSessionID string) (Session, error)
	CreateTaskSession(ctx context.Context, toolCallID, parentSessionID, title string) (Session, error)
	Fork(ctx context.Context, sourceID, title, lastMessageID string) (Session, error)
	Get(ctx context.Context, id string) (Session, error)
	GetLast(ctx context.Context) (Session, error)
	List(ctx context.Context) ([]Session, error)
	Save(ctx context.Context, session Session) (Session, error)
	SaveSelectedModels(ctx context.Context, sessionID string, models map[config.SelectedModelType]config.SelectedModel) error
	SaveLoadedSkills(ctx context.Context, sessionID string, names []string) error
	SaveTurnContext(ctx context.Context, sessionID, modelConfig, gitStatus string) error
	WorkingDir() string
	// SaveCheckpoint writes only session's checkpoint pointers and token
	// counters, so a rename or cost recorded meanwhile survives.
	SaveCheckpoint(ctx context.Context, session Session) (Session, error)
	AddCost(ctx context.Context, id string, cost float64) (Session, error)
	// AddUsage atomically applies a cost delta and per-model usage deltas.
	AddUsage(ctx context.Context, id string, cost float64, usage map[string]*ModelUsage) (Session, error)
	SetChannel(ctx context.Context, sessionID, channel string) (Session, error)
	UpdateTitleAndUsage(ctx context.Context, sessionID, title string, promptTokens, completionTokens int64, cost float64) error
	Rename(ctx context.Context, id string, title string) (Session, error)
	Delete(ctx context.Context, id string) error
	// Close stops the reclaiming of deleted sessions' space that is still
	// pending, and waits for one in progress. The database must stay open
	// until it returns.
	Close()
	MCPDisabledServers(ctx context.Context) ([]string, error)
	SetMCPServerDisabled(ctx context.Context, name string, disabled bool) error
	MCPServersEnabled(ctx context.Context) ([]string, error)
	SkillsDisabled(ctx context.Context) ([]string, error)
	SetSkillDisabled(ctx context.Context, name string, disabled, configDisabled bool) error
	SkillsEnabled(ctx context.Context) ([]string, error)

	// Agent tool session management
	CreateAgentToolSessionID(messageID, toolCallID string) string
	ParseAgentToolSessionID(sessionID string) (messageID string, toolCallID string, ok bool)
	IsAgentToolSession(sessionID string) bool
}

type service struct {
	*pubsub.Broker[Session]
	db         *sql.DB
	q          *db.Queries
	workingDir string

	// Estimated usage stays in memory so fetch-modify-save paths (e.g.,
	// updating todos or parent-session cost) do not rebuild a session from
	// SQLite and incorrectly clear the UI "~" marker.
	estimatedUsageMu sync.RWMutex
	estimatedUsage   map[string]bool

	// reclaimMu guards the fields below, which coalesce [db.Reclaim] runs.
	reclaimMu       sync.Mutex
	reclaimInterval time.Duration
	lastReclaim     time.Time
	reclaimTimer    *time.Timer
	closed          bool
}

// defaultReclaimInterval is how long deleting sessions waits between runs of
// [db.Reclaim].
const defaultReclaimInterval = 5 * time.Second

func (s *service) Create(ctx context.Context, title string) (Session, error) {
	var gitStatus string
	if s.workingDir != "" {
		if gs, err := prompt.GetGitStatus(ctx, s.workingDir); err == nil {
			gitStatus = gs
		}
	}
	dbSession, err := s.q.CreateSession(ctx, db.CreateSessionParams{
		ID:        uuid.New().String(),
		Title:     title,
		GitStatus: sql.NullString{String: gitStatus, Valid: gitStatus != ""},
	})
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.Publish(pubsub.CreatedEvent, session)
	event.SessionCreated()
	return session, nil
}

func (s *service) CreateTaskSession(ctx context.Context, toolCallID, parentSessionID, title string) (Session, error) {
	dbSession, err := s.q.CreateSession(ctx, db.CreateSessionParams{
		ID:              toolCallID,
		ParentSessionID: sql.NullString{String: parentSessionID, Valid: true},
		Title:           title,
	})
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.Publish(pubsub.CreatedEvent, session)
	return session, nil
}

func (s *service) CreateTitleSession(ctx context.Context, parentSessionID string) (Session, error) {
	dbSession, err := s.q.CreateSession(ctx, db.CreateSessionParams{
		ID:              "title-" + parentSessionID,
		ParentSessionID: sql.NullString{String: parentSessionID, Valid: true},
		Title:           "Generate a title",
	})
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.Publish(pubsub.CreatedEvent, session)
	return session, nil
}

// Fork copies an existing session into a new top-level session that
// holds an independent duplicate of the source's message history.  The
// new session's parent_session_id is left NULL so it shows up in the
// regular session list (overloading parent_session_id for "forked from"
// would hide the fork because ListSessions filters non-NULL parents).
//
// lastMessageID selects the fork point: when non-empty, the copy stops
// after the message with that ID and the rest of the source's history
// is dropped, so the fork rewinds to an earlier turn.  An empty
// lastMessageID (the CLI / whole-history default) copies everything.
// A non-empty ID that isn't present in the source is treated as
// "copy everything" rather than an error: the source is the source of
// truth, and a stale ID from a racing client should not fail the fork.
//
// The copy is done in a single transaction.  Each message is inserted
// with a fresh UUID but the source's original created_at/updated_at
// timestamps are preserved verbatim so List/order semantics behave
// exactly like the source.  Going through the generated CreateMessage
// helper would stamp `strftime('%s','now')` for both timestamps, which
// collapses any sessions older than one wall-clock second to identical
// created_at values and breaks the ASC ordering ListMessagesBySession
// relies on.
//
// Tool-call IDs that live inside the `parts` JSON are message-local
// strings (not foreign keys), so copying the bytes verbatim is safe and
// matched ToolCall/ToolResult pairs stay consistent in the fork.  The
// source's summary_message_id is rebound through the old->new id map
// when present.  We deliberately skip per-session caches like
// `read_files` and `files` (history snapshots): forks frequently want
// to take a different exploratory path, so forcing the agent to
// re-read files in the new session is the safer default.
func (s *service) Fork(ctx context.Context, sourceID, title, lastMessageID string) (Session, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	qtx := s.q.WithTx(tx)

	src, err := qtx.GetSessionByID(ctx, sourceID)
	if err != nil {
		return Session{}, fmt.Errorf("loading source session: %w", err)
	}

	if title == "" {
		title = "Fork of " + src.Title
	}

	newID := uuid.New().String()
	if _, err := qtx.CreateSession(ctx, db.CreateSessionParams{
		ID:    newID,
		Title: title,
	}); err != nil {
		return Session{}, fmt.Errorf("creating fork session: %w", err)
	}

	srcMsgs, err := qtx.ListMessagesBySession(ctx, sourceID)
	if err != nil {
		return Session{}, fmt.Errorf("listing source messages: %w", err)
	}

	// Truncate at the fork point.  ListMessagesBySession returns rows in
	// created_at ASC order, so slicing through the matched index keeps the
	// chronological prefix and drops the tail.  A missing ID falls through
	// to "copy everything" (see the doc comment).
	if lastMessageID != "" {
		for i, m := range srcMsgs {
			if m.ID == lastMessageID {
				srcMsgs = srcMsgs[:i+1]
				break
			}
		}
	}

	// Pre-compute new message IDs so we can rebind the source's
	// summary_message_id to the corresponding fork-side message after
	// inserts complete.  Building the map from the (possibly truncated)
	// kept slice means a summary that lived past the fork point is simply
	// absent here, so the rebind below leaves summary_message_id NULL
	// rather than dangling.
	idMap := make(map[string]string, len(srcMsgs))
	for _, m := range srcMsgs {
		idMap[m.ID] = uuid.New().String()
	}

	// Raw INSERT preserves the source timestamps; the generated
	// CreateMessage hardcodes strftime('%s','now') and would clobber
	// them.  message_count is maintained automatically by the
	// update_session_message_count_on_insert trigger.
	const insertCopiedMessage = `
INSERT INTO messages (
    id, session_id, role, parts, model, provider, is_summary_message,
    created_at, updated_at, finished_at,
    input_tokens, output_tokens, reasoning_tokens,
    cache_creation_tokens, cache_read_tokens, cost
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	for _, m := range srcMsgs {
		if _, err := tx.ExecContext(ctx, insertCopiedMessage,
			idMap[m.ID],
			newID,
			m.Role,
			m.Parts,
			m.Model,
			m.Provider,
			m.IsSummaryMessage,
			m.CreatedAt,
			m.UpdatedAt,
			m.FinishedAt,
			m.InputTokens,
			m.OutputTokens,
			m.ReasoningTokens,
			m.CacheCreationTokens,
			m.CacheReadTokens,
			m.Cost,
		); err != nil {
			return Session{}, fmt.Errorf("copying message %s: %w", m.ID, err)
		}
	}

	var summaryRef, summaryCutRef, prevSummaryRef, prevSummaryCutRef sql.NullString
	rebind := func(id sql.NullString) sql.NullString {
		if id.Valid {
			if rebound, ok := idMap[id.String]; ok {
				return sql.NullString{String: rebound, Valid: true}
			}
		}
		return sql.NullString{}
	}
	summaryRef = rebind(src.SummaryMessageID)
	summaryCutRef = rebind(src.SummaryCutMessageID)
	prevSummaryRef = rebind(src.PrevSummaryMessageID)
	prevSummaryCutRef = rebind(src.PrevSummaryCutMessageID)

	// Note: CreateSession above already persisted `title` for the
	// new row; UpdateSession no longer writes the title column (see
	// internal/db/sql/sessions.sql) so we just copy the rest of the
	// source's usage/cost/todos/etc. here.  The trailing RETURNING *
	// hands back the row with the title we set in CreateSession.
	final, err := qtx.UpdateSession(ctx, db.UpdateSessionParams{
		ID:                      newID,
		PromptTokens:            src.PromptTokens,
		CompletionTokens:        src.CompletionTokens,
		SummaryMessageID:        summaryRef,
		SummaryCutMessageID:     summaryCutRef,
		PrevSummaryMessageID:    prevSummaryRef,
		PrevSummaryCutMessageID: prevSummaryCutRef,
		Cost:                    src.Cost,
		Todos:                   src.Todos,
		SelectedModels:          src.SelectedModels,
		ModelUsage:              src.ModelUsage,
		LoadedSkills:            src.LoadedSkills,
		GitStatus:               src.GitStatus,
		SystemPrompt:            src.SystemPrompt,
	})
	if err != nil {
		return Session{}, fmt.Errorf("finalizing fork session: %w", err)
	}
	turnContext, err := qtx.GetSessionTurnContext(ctx, src.ID)
	if err != nil {
		return Session{}, fmt.Errorf("reading turn context: %w", err)
	}
	if err := qtx.SaveSessionTurnContext(ctx, db.SaveSessionTurnContextParams{
		ID:              newID,
		LastModelConfig: turnContext.LastModelConfig,
		LastGitStatus:   turnContext.LastGitStatus,
	}); err != nil {
		return Session{}, fmt.Errorf("copying turn context: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("committing fork: %w", err)
	}

	forked := s.fromDBItem(final)
	s.Publish(pubsub.CreatedEvent, forked)
	event.SessionCreated()
	return forked, nil
}

func (s *service) Delete(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	qtx := s.q.WithTx(tx)

	dbSession, err := qtx.GetSessionByID(ctx, id)
	if err != nil {
		return notFound(err)
	}

	// Sub-agent sessions point at their parent without a foreign key, so
	// they have to be removed explicitly or they (and their messages and
	// file history) would stay in the database with nothing referencing
	// them.
	descendants, err := qtx.ListDescendantSessionIDs(ctx, sql.NullString{String: dbSession.ID, Valid: true})
	if err != nil {
		return fmt.Errorf("listing child sessions: %w", err)
	}
	ids := make([]string, 0, len(descendants)+1)
	ids = append(ids, dbSession.ID)
	for _, childID := range descendants {
		if childID != dbSession.ID {
			ids = append(ids, childID)
		}
	}

	for _, sessionID := range ids {
		if err = qtx.DeleteSessionMessages(ctx, sessionID); err != nil {
			return fmt.Errorf("deleting session messages: %w", err)
		}
		if err = qtx.DeleteSessionFiles(ctx, sessionID); err != nil {
			return fmt.Errorf("deleting session files: %w", err)
		}
		if err = qtx.DeleteSession(ctx, sessionID); err != nil {
			return fmt.Errorf("deleting session: %w", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("committing transaction: %w", err)
	}

	session := s.fromDBItem(dbSession)
	for _, sessionID := range ids {
		s.clearEstimatedUsageState(sessionID)
	}
	// Only the requested session is announced, as before; its child
	// sessions are only ever reached through it.
	s.Publish(pubsub.DeletedEvent, session)
	event.SessionDeleted()

	s.reclaim(ctx)
	return nil
}

// reclaim returns the space of deleted sessions to the file system. Doing
// that after every delete makes deleting many sessions slow, so a delete
// reclaims right away only when none did within the reclaim interval, and
// otherwise leaves one run for the end of that interval to cover the deletes
// in between. The rows are gone either way, so a failure to shrink the file
// is only logged.
func (s *service) reclaim(ctx context.Context) {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	if s.closed || s.reclaimTimer != nil {
		return
	}
	if wait := s.reclaimInterval - time.Since(s.lastReclaim); wait > 0 {
		s.reclaimTimer = time.AfterFunc(wait, s.reclaimLater)
		return
	}
	s.reclaimLocked(ctx)
}

func (s *service) Close() {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	s.closed = true
	if s.reclaimTimer != nil {
		s.reclaimTimer.Stop()
		s.reclaimTimer = nil
	}
}

func (s *service) reclaimLater() {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	s.reclaimTimer = nil
	if s.closed {
		return
	}
	s.reclaimLocked(context.Background())
}

func (s *service) reclaimLocked(ctx context.Context) {
	if err := db.Reclaim(ctx, s.db); err != nil {
		slog.Warn("Failed to reclaim space after deleting sessions", "error", err)
	}
	s.lastReclaim = time.Now()
}

func (s *service) Get(ctx context.Context, id string) (Session, error) {
	dbSession, err := s.q.GetSessionByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	if err != nil {
		return Session{}, notFound(err)
	}
	session := s.fromDBItem(dbSession)
	turnContext, err := s.q.GetSessionTurnContext(ctx, id)
	if err != nil {
		return Session{}, err
	}
	session.LastModelConfig = turnContext.LastModelConfig.String
	session.LastGitStatus = turnContext.LastGitStatus.String
	s.applyEstimatedUsageState(&session)
	return session, nil
}

func (s *service) GetLast(ctx context.Context) (Session, error) {
	dbSession, err := s.q.GetLastSession(ctx)
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.applyEstimatedUsageState(&session)
	return session, nil
}

// Save persists everything-except-title of a session row: usage,
// cost, summary message id, todos, selected models, and model usage.
// The `session.Title` field on the argument is read back from the DB
// via UpdateSession's RETURNING * (so the returned Session and the
// UpdatedEvent broadcast both carry the current title), but is NOT
// written.  See internal/db/sql/sessions.sql for the rationale.
//
// Callers that genuinely want to change the title must use Rename
// instead.  Workspace.SaveSession (the public entry point used by the
// rename dialog) dual-writes by calling Rename first and Save second.
func (s *service) Save(ctx context.Context, session Session) (Session, error) {
	todosJSON, err := marshalTodos(session.Todos)
	if err != nil {
		return Session{}, err
	}
	selectedModelsJSON, err := marshalSelectedModels(session.SelectedModels)
	if err != nil {
		return Session{}, err
	}

	modelUsageJSON, err := marshalModelUsage(session.ModelUsage)
	if err != nil {
		return Session{}, err
	}

	loadedSkillsJSON, err := marshalLoadedSkills(session.LoadedSkills)
	if err != nil {
		return Session{}, err
	}

	dbSession, err := s.q.UpdateSession(ctx, db.UpdateSessionParams{
		ID:                      session.ID,
		PromptTokens:            session.PromptTokens,
		CompletionTokens:        session.CompletionTokens,
		SummaryMessageID:        nullString(session.SummaryMessageID),
		SummaryCutMessageID:     nullString(session.SummaryCutMessageID),
		PrevSummaryMessageID:    nullString(session.PrevSummaryMessageID),
		PrevSummaryCutMessageID: nullString(session.PrevSummaryCutMessageID),
		Cost:                    session.Cost,
		Todos:                   nullString(todosJSON),
		SelectedModels:          nullString(selectedModelsJSON),
		ModelUsage:              nullString(modelUsageJSON),
		LoadedSkills:            nullString(loadedSkillsJSON),
		GitStatus:               nullString(session.GitStatus),
		SystemPrompt:            nullString(session.SystemPrompt),
	})
	if err != nil {
		return Session{}, err
	}
	s.setEstimatedUsageState(session.ID, session.EstimatedUsage)
	return s.publishUpdated(dbSession), nil
}

func (s *service) SaveCheckpoint(ctx context.Context, session Session) (Session, error) {
	dbSession, err := s.q.SetSessionCheckpoint(ctx, db.SetSessionCheckpointParams{
		ID:                      session.ID,
		SummaryMessageID:        nullString(session.SummaryMessageID),
		SummaryCutMessageID:     nullString(session.SummaryCutMessageID),
		PrevSummaryMessageID:    nullString(session.PrevSummaryMessageID),
		PrevSummaryCutMessageID: nullString(session.PrevSummaryCutMessageID),
		PromptTokens:            session.PromptTokens,
		CompletionTokens:        session.CompletionTokens,
	})
	if err != nil {
		return Session{}, notFound(err)
	}
	s.setEstimatedUsageState(session.ID, session.EstimatedUsage)
	return s.publishUpdated(dbSession), nil
}

func (s *service) AddCost(ctx context.Context, id string, cost float64) (Session, error) {
	return s.AddUsage(ctx, id, cost, nil)
}

// AddUsage applies usage deltas inside one SQLite transaction. Cost is the
// parent-session cost delta; each ModelUsage value contributes its counters,
// timestamps, and Cost to the existing entry with the same map key. Nil
// entries are rejected. No state is mutated if a read, merge, marshal, or
// write fails.
func (s *service) AddUsage(ctx context.Context, id string, cost float64, usage map[string]*ModelUsage) (Session, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, fmt.Errorf("beginning usage transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	qtx := s.q.WithTx(tx)

	row, err := qtx.GetSessionByID(ctx, id)
	if err != nil {
		return Session{}, notFound(err)
	}
	current, err := unmarshalModelUsage(row.ModelUsage.String)
	if err != nil {
		return Session{}, fmt.Errorf("decoding model usage: %w", err)
	}
	if len(usage) > 0 && current == nil {
		current = make(map[string]*ModelUsage, len(usage))
	}
	for key, delta := range usage {
		if delta == nil {
			return Session{}, fmt.Errorf("nil model usage delta for %q", key)
		}
		dst := current[key]
		if dst == nil {
			copy := *delta
			current[key] = &copy
			continue
		}
		dst.Provider = delta.Provider
		dst.Model = delta.Model
		dst.Role = delta.Role
		dst.InputTokens += delta.InputTokens
		dst.OutputTokens += delta.OutputTokens
		dst.CacheCreationTokens += delta.CacheCreationTokens
		dst.CacheReadTokens += delta.CacheReadTokens
		dst.ReasoningTokens += delta.ReasoningTokens
		dst.Cost += delta.Cost
		if dst.FirstUsed == 0 || (delta.FirstUsed != 0 && delta.FirstUsed < dst.FirstUsed) {
			dst.FirstUsed = delta.FirstUsed
		}
		dst.LastUsed = max(dst.LastUsed, delta.LastUsed)
	}
	usageJSON, err := marshalModelUsage(current)
	if err != nil {
		return Session{}, fmt.Errorf("encoding model usage: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sessions SET cost = cost + ?, model_usage = ? WHERE id = ?`,
		cost, nullString(usageJSON), id); err != nil {
		return Session{}, fmt.Errorf("updating session usage: %w", err)
	}
	row, err = qtx.GetSessionByID(ctx, id)
	if err != nil {
		return Session{}, fmt.Errorf("reloading updated session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("committing usage transaction: %w", err)
	}
	return s.publishUpdated(row), nil
}

// publishUpdated announces an updated row and returns it as a Session.
func (s *service) publishUpdated(row db.Session) Session {
	session := s.fromDBItem(row)
	s.applyEstimatedUsageState(&session)
	s.Publish(pubsub.UpdatedEvent, session)
	return session
}

func nullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

func (s *service) SaveSelectedModels(ctx context.Context, sessionID string, models map[config.SelectedModelType]config.SelectedModel) error {
	jsonBlob, err := marshalSelectedModels(models)
	if err != nil {
		return err
	}
	return s.q.UpdateSessionSelectedModels(ctx, db.UpdateSessionSelectedModelsParams{
		ID:             sessionID,
		SelectedModels: sql.NullString{String: jsonBlob, Valid: jsonBlob != ""},
	})
}

func (s *service) WorkingDir() string { return s.workingDir }

func (s *service) SaveTurnContext(ctx context.Context, sessionID, modelConfig, gitStatus string) error {
	return s.q.SaveSessionTurnContext(ctx, db.SaveSessionTurnContextParams{
		ID:              sessionID,
		LastModelConfig: sql.NullString{String: modelConfig, Valid: modelConfig != ""},
		LastGitStatus:   sql.NullString{String: gitStatus, Valid: gitStatus != ""},
	})
}

func (s *service) SetChannel(ctx context.Context, sessionID, channel string) (Session, error) {
	dbSession, err := s.q.SetSessionChannel(ctx, db.SetSessionChannelParams{
		ID:      sessionID,
		Channel: nullString(channel),
	})
	if err != nil {
		return Session{}, err
	}
	return s.publishUpdated(dbSession), nil
}

// UpdateTitleAndUsage updates only the title and usage fields atomically.
// This is safer than fetching, modifying, and saving the entire session.
func (s *service) UpdateTitleAndUsage(ctx context.Context, sessionID, title string, promptTokens, completionTokens int64, cost float64) error {
	if err := s.q.UpdateSessionTitleAndUsage(ctx, db.UpdateSessionTitleAndUsageParams{
		ID:               sessionID,
		Title:            title,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		Cost:             cost,
	}); err != nil {
		return err
	}
	s.publishSessionUpdate(ctx, sessionID)
	return nil
}

// SaveLoadedSkills persists only the per-session loaded-skill set.
// Mirrors SaveSelectedModels in shape (single-column UPDATE, does
// not bump updated_at), but DOES re-emit the session over the pubsub
// broker so the TUI sidebar can re-render with the new loaded set
// the moment the model finishes a load_skill call.  We pay the cost
// of one Get round-trip after the UPDATE so the emitted Session is
// a faithful copy of what's now on disk (the column write itself
// returns no row).
//
// Pass nil or an empty slice to clear the set.  The load_skill tool
// dedups before calling, so duplicates entering this layer would be
// a caller bug.
func (s *service) SaveLoadedSkills(ctx context.Context, sessionID string, names []string) error {
	jsonBlob, err := marshalLoadedSkills(names)
	if err != nil {
		return err
	}
	if err := s.q.UpdateSessionLoadedSkills(ctx, db.UpdateSessionLoadedSkillsParams{
		ID: sessionID,
		LoadedSkills: sql.NullString{
			String: jsonBlob,
			Valid:  jsonBlob != "",
		},
	}); err != nil {
		return err
	}
	// Re-emit the fresh session so subscribers (notably the TUI
	// sidebar) re-render with the new LoadedSkills slice.  Failures
	// here are non-fatal: the DB already has the new state, so the
	// next ordinary refresh will catch up.
	if fresh, err := s.Get(ctx, sessionID); err == nil {
		s.Publish(pubsub.UpdatedEvent, fresh)
	} else {
		slog.Warn("SaveLoadedSkills: failed to re-fetch session for broadcast",
			"session_id", sessionID, "error", err)
	}
	return nil
}

// ValidateTitle returns ErrEmptyTitle if title is empty or only whitespace.
func ValidateTitle(title string) error {
	if strings.TrimSpace(title) == "" {
		return ErrEmptyTitle
	}
	return nil
}

// Rename updates only the title of a session without touching updated_at or
// usage fields.
func (s *service) Rename(ctx context.Context, id string, title string) (Session, error) {
	if err := ValidateTitle(title); err != nil {
		return Session{}, err
	}
	dbSession, err := s.q.RenameSession(ctx, db.RenameSessionParams{
		ID:    id,
		Title: title,
	})
	if err != nil {
		return Session{}, notFound(err)
	}
	return s.publishUpdated(dbSession), nil
}

// notFound wraps sql.ErrNoRows so it also matches [ErrNotFound].
func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

func (s *service) List(ctx context.Context) ([]Session, error) {
	dbSessions, err := s.q.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	sessions := make([]Session, len(dbSessions))
	for i, dbSession := range dbSessions {
		sessions[i] = s.fromDBItem(dbSession)
		s.applyEstimatedUsageState(&sessions[i])
	}
	return sessions, nil
}

// publishSessionUpdate re-fetches a session and publishes an UpdatedEvent so
// that UI subscribers reflect title or usage changes.
func (s *service) publishSessionUpdate(ctx context.Context, sessionID string) {
	session, err := s.Get(ctx, sessionID)
	if err != nil {
		slog.Error("Failed to re-fetch session for event publish", "error", err, "sessionID", sessionID)
		return
	}
	s.Publish(pubsub.UpdatedEvent, session)
}

func (s *service) applyEstimatedUsageState(session *Session) {
	s.estimatedUsageMu.RLock()
	session.EstimatedUsage = s.estimatedUsage[session.ID]
	s.estimatedUsageMu.RUnlock()
}

func (s *service) setEstimatedUsageState(sessionID string, estimatedUsage bool) {
	s.estimatedUsageMu.Lock()
	defer s.estimatedUsageMu.Unlock()
	if estimatedUsage {
		s.estimatedUsage[sessionID] = true
		return
	}
	delete(s.estimatedUsage, sessionID)
}

func (s *service) clearEstimatedUsageState(sessionID string) {
	s.estimatedUsageMu.Lock()
	delete(s.estimatedUsage, sessionID)
	s.estimatedUsageMu.Unlock()
}

func (s *service) fromDBItem(item db.Session) Session {
	todos, err := unmarshalTodos(item.Todos.String)
	if err != nil {
		slog.Error("Failed to unmarshal todos", "session_id", item.ID, "error", err)
	}
	selectedModels, err := unmarshalSelectedModels(item.SelectedModels.String)
	if err != nil {
		slog.Error("Failed to unmarshal selected_models", "session_id", item.ID, "error", err)
	}
	modelUsage, err := unmarshalModelUsage(item.ModelUsage.String)
	if err != nil {
		slog.Error("Failed to unmarshal model_usage", "session_id", item.ID, "error", err)
	}
	loadedSkills, err := unmarshalLoadedSkills(item.LoadedSkills.String)
	if err != nil {
		slog.Error("Failed to unmarshal loaded_skills", "session_id", item.ID, "error", err)
	}
	return Session{
		ID:               item.ID,
		ParentSessionID:  item.ParentSessionID.String,
		Title:            item.Title,
		MessageCount:     item.MessageCount,
		PromptTokens:     item.PromptTokens,
		CompletionTokens: item.CompletionTokens,
		SummaryMessageID: item.SummaryMessageID.String,
		// Deliberately not the column name: keep the domain field adjacent to
		// the checkpoint it belongs to.
		SummaryCutMessageID:     item.SummaryCutMessageID.String,
		PrevSummaryMessageID:    item.PrevSummaryMessageID.String,
		PrevSummaryCutMessageID: item.PrevSummaryCutMessageID.String,
		Cost:                    item.Cost,
		Todos:                   todos,
		SelectedModels:          selectedModels,
		ModelUsage:              modelUsage,
		LoadedSkills:            loadedSkills,
		GitStatus:               item.GitStatus.String,
		Channel:                 item.Channel.String,
		SystemPrompt:            item.SystemPrompt.String,
		CreatedAt:               item.CreatedAt,
		UpdatedAt:               item.UpdatedAt,
	}
}

func marshalTodos(todos []Todo) (string, error) {
	if len(todos) == 0 {
		return "", nil
	}
	data, err := json.Marshal(todos)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func unmarshalTodos(data string) ([]Todo, error) {
	if data == "" {
		return []Todo{}, nil
	}
	var todos []Todo
	if err := json.Unmarshal([]byte(data), &todos); err != nil {
		return []Todo{}, err
	}
	return todos, nil
}

// marshalSelectedModels returns "" for an empty/nil map so the column
// stays NULL in SQLite (matches the todos pattern); the storage layer
// uses Valid:false to write a real NULL.
func marshalSelectedModels(models map[config.SelectedModelType]config.SelectedModel) (string, error) {
	if len(models) == 0 {
		return "", nil
	}
	data, err := json.Marshal(models)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func unmarshalSelectedModels(data string) (map[config.SelectedModelType]config.SelectedModel, error) {
	if data == "" {
		return nil, nil
	}
	var models map[config.SelectedModelType]config.SelectedModel
	if err := json.Unmarshal([]byte(data), &models); err != nil {
		return nil, err
	}
	return models, nil
}

// marshalModelUsage returns "" for an empty/nil map so the column stays
// NULL in SQLite (same convention as todos/selected_models).
func marshalModelUsage(usage map[string]*ModelUsage) (string, error) {
	if len(usage) == 0 {
		return "", nil
	}
	data, err := json.Marshal(usage)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func unmarshalModelUsage(data string) (map[string]*ModelUsage, error) {
	if data == "" {
		return nil, nil
	}
	var usage map[string]*ModelUsage
	if err := json.Unmarshal([]byte(data), &usage); err != nil {
		return nil, err
	}
	return usage, nil
}

// marshalLoadedSkills serializes the per-session loaded-skill name set
// to JSON.  Empty / nil slice returns "" so the storage layer can
// write a SQL NULL (consistent with the rest of the JSON columns on
// this row).  Order is preserved verbatim from the slice; load_skill
// appends in observation order so future-self can reconstruct the
// rough timeline of when skills got pulled in.
func marshalLoadedSkills(names []string) (string, error) {
	if len(names) == 0 {
		return "", nil
	}
	data, err := json.Marshal(names)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func unmarshalLoadedSkills(data string) ([]string, error) {
	if data == "" {
		return nil, nil
	}
	var names []string
	if err := json.Unmarshal([]byte(data), &names); err != nil {
		return nil, err
	}
	return names, nil
}

func NewService(q *db.Queries, conn *sql.DB, workingDirs ...string) Service {
	workingDir := ""
	if len(workingDirs) > 0 {
		workingDir = workingDirs[0]
	}
	broker := pubsub.NewBroker[Session]()
	return &service{
		Broker:          broker,
		db:              conn,
		q:               q,
		workingDir:      workingDir,
		estimatedUsage:  make(map[string]bool),
		reclaimInterval: defaultReclaimInterval,
	}
}

// MCPDisabledServers returns the MCP servers disabled for this
// repository. The database is scoped to the project, so the override set
// is shared by every session in the repository, including subagent
// sessions. New repositories start empty and follow the config.
func (s *service) MCPDisabledServers(ctx context.Context) ([]string, error) {
	return s.q.ListMCPDisabledServers(ctx)
}

// SetMCPServerDisabled adds or removes a repository-scoped MCP override.
// Enabling a config-disabled server also records an enabled override so the
// runtime start survives a restart; the override is removed when the server
// is disabled again.
func (s *service) SetMCPServerDisabled(ctx context.Context, name string, disabled bool) error {
	var err error
	if disabled {
		err = s.q.InsertMCPDisabledServer(ctx, name)
	} else {
		err = s.q.DeleteMCPDisabledServer(ctx, name)
	}
	if err != nil {
		return err
	}
	if disabled {
		return s.q.DeleteMCPEnabledServer(ctx, name)
	}
	return s.q.InsertMCPEnabledServer(ctx, name)
}

// MCPServersEnabled returns the MCP servers with a repository-scoped
// enabled override: config-disabled servers the user enabled for this
// repository. Startup force-starts them so the override survives restarts.
func (s *service) MCPServersEnabled(ctx context.Context) ([]string, error) {
	return s.q.ListMCPEnabledServers(ctx)
}

// HasMCPOverride reports whether the named MCP server has a
// repository-scoped override, which takes precedence over the config.
func HasMCPOverride(ctx context.Context, s Service, name string) (bool, error) {
	disabled, err := s.MCPDisabledServers(ctx)
	if err != nil {
		return false, err
	}
	enabled, err := s.MCPServersEnabled(ctx)
	if err != nil {
		return false, err
	}
	return slices.Contains(disabled, name) || slices.Contains(enabled, name), nil
}

// SkillsDisabled returns the skills disabled for this repository.
// Same semantics as MCPDisabledServers: project-scoped, shared by every
// session in the repository.
func (s *service) SkillsDisabled(ctx context.Context) ([]string, error) {
	return s.q.ListSkillsDisabled(ctx)
}

// SetSkillDisabled adds or removes a repository-scoped skill override.
// Enabling a config-disabled skill records an enabled override so it
// stays enabled across restarts. Enabling a skill the config does not
// disable records none, so a later config disable still applies here.
func (s *service) SetSkillDisabled(ctx context.Context, name string, disabled, configDisabled bool) error {
	var err error
	if disabled {
		err = s.q.InsertSkillsDisabled(ctx, name)
	} else {
		err = s.q.DeleteSkillsDisabled(ctx, name)
	}
	if err != nil {
		return err
	}
	if !disabled && configDisabled {
		return s.q.InsertSkillsEnabled(ctx, name)
	}
	return s.q.DeleteSkillsEnabled(ctx, name)
}

// SkillsEnabled returns the skills with a repository-scoped enabled
// override: config-disabled skills the user enabled for this repository.
func (s *service) SkillsEnabled(ctx context.Context) ([]string, error) {
	return s.q.ListSkillsEnabled(ctx)
}

// ListSkillOverrides reads the repository-scoped skill toggle overrides
// straight from the database, for callers that need them before the
// session service exists (skills discovery at workspace startup). An
// error on either side leaves both overrides empty: partial data could
// contradict itself.
func ListSkillOverrides(ctx context.Context, conn *sql.DB) (disabled, enabled []string, err error) {
	q := db.New(conn)
	if disabled, err = q.ListSkillsDisabled(ctx); err != nil {
		return nil, nil, err
	}
	if enabled, err = q.ListSkillsEnabled(ctx); err != nil {
		return nil, nil, err
	}
	return disabled, enabled, nil
}

// CreateAgentToolSessionID creates a session ID for agent tool sessions using the format "messageID$$toolCallID"
func (s *service) CreateAgentToolSessionID(messageID, toolCallID string) string {
	return fmt.Sprintf("%s$$%s", messageID, toolCallID)
}

// ParseAgentToolSessionID parses an agent tool session ID into its components
func (s *service) ParseAgentToolSessionID(sessionID string) (messageID string, toolCallID string, ok bool) {
	parts := strings.Split(sessionID, "$$")
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// IsAgentToolSession checks if a session ID follows the agent tool session format
func (s *service) IsAgentToolSession(sessionID string) bool {
	_, _, ok := s.ParseAgentToolSessionID(sessionID)
	return ok
}
