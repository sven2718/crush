// Package agent is the core orchestration layer for Crush AI agents.
//
// It provides session-based AI agent functionality for managing
// conversations, tool execution, and message handling. It coordinates
// interactions between language models, messages, sessions, and tools while
// handling features like automatic summarization, queuing, and token
// management.
package agent

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"github.com/charmbracelet/crush/internal/agent/hyper"
	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/agent/tools/mcp"
	"github.com/charmbracelet/crush/internal/compaction"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/hooks"
	"github.com/charmbracelet/crush/internal/ledger"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/proto"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/redact"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/charmbracelet/crush/internal/shell"
	"github.com/charmbracelet/crush/internal/skills"
	"github.com/charmbracelet/crush/internal/stringext"
	"github.com/charmbracelet/crush/internal/version"
	"github.com/charmbracelet/x/ansi"
)

const (
	DefaultSessionName = "Untitled Session"
)

var userAgent = fmt.Sprintf("Charm-Crush/%s (https://charm.land/crush)", version.Version)

// providerStoppedTurnMessage is the banner title recorded when a provider
// ends the response on its own terms (fantasy's error/other finish
// reasons) instead of completing it. Details are filled in per turn.
const providerStoppedTurnMessage = "Provider stopped the response"

// Used to remove <think> tags from generated titles.
var (
	thinkTagRegex       = regexp.MustCompile(`(?s)<think>.*?</think>`)
	orphanThinkTagRegex = regexp.MustCompile(`</?think>`)
)

type SessionAgentCall struct {
	SessionID string
	// RunID, when non-empty, is the caller-supplied correlator that
	// gets echoed back on the notify.RunComplete event emitted for
	// this turn. It is preserved when the call is enqueued behind a
	// busy session so the queued turn's terminal event is still
	// recognisable to the original caller. Callers that need a
	// reliable completion contract (e.g. `crush run` against a
	// session that may be busy) MUST set it; SessionID alone is
	// ambiguous when concurrent turns share the same session.
	RunID string
	// ClientID names the client that sent the prompt, if one did.
	ClientID          string
	Channel           string
	HiddenUserMessage bool
	// Main agents render their system prompt for this session and model.
	systemPrompt string
	// Resume retries a failed turn without persisting its user prompt again.
	Resume bool
	// QueueOnly delivers the call only into an active turn; on an idle
	// session Run returns ErrSessionIdle instead of starting one.
	QueueOnly bool
	Prompt    string
	// Report is a subagent or job report this call delivers. It is written to
	// the transcript only when delivered, so it lands where the model
	// reads it. Prompt is still what the model reads for it.
	Report *message.SubAgentReport
	// Model is the large model the options below were built for. Run pins
	// an unset one to the current model on entry.
	Model            Model
	ProviderOptions  fantasy.ProviderOptions
	Attachments      []message.Attachment
	MaxOutputTokens  int64
	Temperature      *float64
	TopP             *float64
	TopK             *int64
	FrequencyPenalty *float64
	PresencePenalty  *float64
	NonInteractive   bool
	// MaxSteps ends the run once it has taken this many model steps. Zero
	// means no limit.
	MaxSteps int
	// DisableTools sends the request without any tools, so the model can
	// only reply. Used for a wrap-up step after a subagent exhausts its
	// step budget.
	DisableTools bool

	// HostContext is what the host application had in view when the
	// prompt was sent. The model sees it with this prompt only; it is
	// not stored with the message.
	HostContext proto.HostContext
	// OnComplete, when non-nil, is handed the call's RunComplete instead of
	// the broker. Queueing the call drops it, since by the time the queue
	// drains the caller may have returned.
	OnComplete func(notify.RunComplete)
	// Accepted, when non-nil, is the accept reservation taken by
	// BeginAccepted before the call was dispatched onto a goroutine
	// (the client/server fire-and-forget path). Run consumes it under
	// dispatchMu[SessionID] once the accepted -> (cancel-on-entry |
	// queued | active) transition has been chosen. When nil
	// (in-process / local callers like AppWorkspace), behavior is
	// unchanged and no accept tracking applies.
	Accepted *AcceptedRun
	// acceptSeq carries the accept sequence of the handle that produced
	// this call after it has been enqueued and its Accepted handle
	// stripped. The queue-drain paths compare it against a session's
	// cancel mark so a follow-up queued before a cancel is dropped while
	// one queued after the cancel survives. 0 means untracked (an
	// in-process enqueue with no accept reservation), which the drain
	// paths treat as covered by any present mark, preserving the
	// pre-sequence behavior.
	acceptSeq uint64
	// OnAuthRefresh, when non-nil, is called by fantasy when a stream
	// fails with an authentication error (HTTP 401). The callback should
	// refresh credentials and return nil on success, in which case
	// fantasy retries the stream transparently. Returning an error
	// surfaces the original auth error without retry.
	OnAuthRefresh func(ctx context.Context, err *fantasy.ProviderError) error
	// stepLimit, when non-nil, is set once the turn has used its MaxSteps
	// budget. It is a pointer so it survives continuations of the call.
	stepLimit *atomic.Bool
	// continuation is set when Crush queued this call again on its own.
	continuation continuation
}

// filterToolsForChannel scopes the tool list for a turn. A channel-originated
// turn (channel != "") sees only the originating channel server's tools plus
// all non-channel tools — the model's reach is restricted to the channel it
// is replying through, so it cannot accidentally send via a different
// messaging backend. A local turn (channel == "") keeps every tool,
// including channel server tools, so a user in the TUI can still ask the
// agent to send a message through Signal or any other enabled channel.
func filterToolsForChannel(agentTools []fantasy.AgentTool, channel string, states map[string]mcp.ClientInfo) []fantasy.AgentTool {
	if channel == "" {
		return agentTools
	}
	filtered := make([]fantasy.AgentTool, 0, len(agentTools))
	for _, agentTool := range agentTools {
		mcpTool, ok := agentTool.(interface{ MCP() string })
		if !ok {
			filtered = append(filtered, agentTool)
			continue
		}
		state, found := states[mcpTool.MCP()]
		if !found || !state.Channel || channel == mcpTool.MCP() {
			filtered = append(filtered, agentTool)
		}
	}
	return filtered
}

// ErrSessionIdle is returned for a QueueOnly call when no turn is active.
var ErrSessionIdle = errors.New("session is idle")

type SessionAgent interface {
	Run(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)
	BeginAccepted(sessionID string) *AcceptedRun
	SetTools(tools []fantasy.AgentTool)
	SetSystemPrompt(systemPrompt string)
	Cancel(sessionID string)
	CancelClient(sessionID, clientID string)
	CancelAll()
	HasActiveTurn(sessionID string) bool
	HasPendingWork(sessionID string) bool
	IsBusy() bool
	QueuedPrompts(sessionID string) int
	QueuedPromptsList(sessionID string) []string
	ClearQueue(sessionID string)
	AddNote(sessionID, text string)
	Summarize(context.Context, string, Model, string, fantasy.ProviderOptions, func(context.Context, *fantasy.ProviderError) error) error
	RestoreSummarize(context.Context, string) error
	SummarizePreview(context.Context, string, Model, string, fantasy.ProviderOptions, func(context.Context, *fantasy.ProviderError) error) (compaction.Preview, error)
	ConfirmSummarize(context.Context, string, compaction.Preview) error
	DiscardSummarize(context.Context, string, string) error
	Model() Model
	GenerateTitle(ctx context.Context, sessionID, userPrompt string)
}

type Model struct {
	Model      fantasy.LanguageModel
	CatwalkCfg catwalk.Model
	ModelCfg   config.SelectedModel
	FlatRate   bool
	// OAuth is true when the provider signs in by OAuth, so a rejected
	// credential calls for a new sign-in rather than a config change.
	OAuth bool
	// ProviderName is the provider's display name, such as "GitHub Copilot".
	ProviderName string
	// SystemPromptPrefix is the provider's configured system prompt prefix.
	SystemPromptPrefix string
	// SessionAffinityHeader is the provider's extra session header name,
	// sent alongside the defaults; empty sends only the defaults.
	SessionAffinityHeader string
	// build is the shared build this model came from; nil for test doubles.
	build *sharedBuild
}

type sessionAgent struct {
	models func() ModelSet
	// sessionModels is models with what a session has pinned.
	sessionModels func(sessionID string) ModelSet
	systemPrompt  *csync.Value[string]
	tools         *csync.Slice[fantasy.AgentTool]

	isSubAgent bool
	sessions   session.Service
	messages   message.Service
	// cfg backs channel reply routing (config lookup + MCP tool
	// invocation) and cache warming settings. Nil in tests and subagents
	// that never see channel turns; sendChannelReply treats nil as
	// "routing disabled".
	cfg *config.ConfigStore
	// mcp is the app's MCP manager: the servers whose states, instructions
	// and channel tools this agent sees. Never nil.
	mcp                  *mcp.Manager
	effectiveSkills      func(context.Context) []*skills.Skill
	disableAutoSummarize bool
	// autoSummarizeThreshold is the percent of the context window that may
	// fill before auto-summarizing. 0 uses the built-in thresholds.
	autoSummarizeThreshold int
	// prompts is every prompt's text as read at startup; summarize and
	// generateTitle take theirs from it. Nil falls back to the built-ins.
	prompts map[string]string
	// permissions answers whether the user is being asked about tool
	// calls at all. Nil in tests and anywhere that never needs to know.
	permissions permission.Service
	notify      pubsub.Publisher[notify.Notification]
	runComplete pubsub.Publisher[notify.RunComplete]
	hooks       *hooks.Runner
	// shellEnv is applied per run, as dispatched runs start from a fresh context.
	shellEnv []string
	// ledger is the session memory store; nil when observation is off.
	ledger        ledger.Service
	observeMemory bool

	messageQueue *messageQueue
	// activeRequests holds the lease of every session being worked on.
	activeRequests *csync.Map[string, *sessionLease]
	// pendingPreviews tracks staged, unaccepted checkpoint message IDs by
	// session so they can be removed if the user keeps chatting or quits.
	pendingPreviews *csync.Map[string, string]
	// notes are what the host told the agent since its last turn, by
	// session, to add to the next prompt. They are not chat messages.
	notes *csync.Map[string, []string]
	// titles tracks in-flight title generation so CancelAll can drain it.
	titles *titleTracker

	// dispatchMu holds a per-session mutex that serializes the
	// accepted -> (cancel-on-entry | queued | active) transition in
	// Run against a concurrent Cancel. The lock is held only during
	// the brief handoff (no DB or LLM I/O under the lock).
	dispatchMu *csync.Map[string, *sync.Mutex]
	// acceptedRuns counts dispatched-but-not-yet-active runs per
	// session. A counter > 0 means a dispatched prompt is in flight
	// and has not yet completed the dispatch handoff in Run. Only
	// BeginAccepted increments it; only AcceptedRun.Close decrements
	// it.
	acceptedRuns *csync.Map[string, int]
	// lastAccepted holds, per session, the released channel of the newest
	// reservation, which the next one waits on. Guarded by acceptedMu.
	lastAccepted map[string]<-chan struct{}
	// cancelMark records, per session, a high-water accept sequence: an
	// accepted handle is canceled by it iff the handle's sequence is at
	// or below the mark. Cancel raises the mark to the latest sequence
	// assigned at cancel time, so a single Cancel covers every prompt
	// accepted-but-not-yet-active then, while a prompt accepted later
	// (higher sequence) is never poisoned. Absent or 0 means no pending
	// cancel. It is only raised by Cancel when acceptedRuns > 0, so an
	// idle Escape never records a mark.
	cancelMark *csync.Map[string, uint64]
	// clientCancelMarks is cancelMark for one client's prompts, by client
	// ID; see CancelClient. The inner maps are never modified once set.
	clientCancelMarks *csync.Map[string, map[string]uint64]
	// dispatchMuCreate guards lazy creation of per-session entries in
	// dispatchMu so two goroutines can't race to lock different mutex
	// instances for the same session.
	dispatchMuCreate sync.Mutex
	// observeMu serializes background memory observation passes per session.
	observeMu       *csync.Map[string, *sync.Mutex]
	observeMuCreate sync.Mutex
	// acceptedMu serializes increments/decrements of acceptedRuns and
	// the assignment of accept sequence numbers from acceptSeqGen. It
	// is separate from dispatchMu so AcceptedRun.Close (which may run
	// while Run holds dispatchMu for the same session) does not
	// deadlock by re-entering the dispatch lock.
	acceptedMu sync.Mutex
	// acceptSeqGen is the monotonic source of accept sequence numbers.
	// Each BeginAccepted increments it under acceptedMu and stamps the
	// returned handle, so sequences strictly increase in accept order
	// across the agent. Cancel uses its current value as the per-session
	// high-water mark.
	acceptSeqGen uint64
}

type SessionAgentOptions struct {
	// Models hands out the agent's current models on every call, so a
	// credential refresh reaches requests already in flight.
	Models func() ModelSet
	// SessionModels is Models with what a session has pinned. Nil means
	// sessions pin nothing.
	SessionModels        func(sessionID string) ModelSet
	SystemPrompt         string
	IsSubAgent           bool
	DisableAutoSummarize bool
	// AutoSummarizeThreshold is the percent of the context window that may
	// fill before auto-summarizing. 0 uses the built-in thresholds.
	AutoSummarizeThreshold int
	Sessions               session.Service
	Messages               message.Service
	Permissions            permission.Service
	Cfg                    *config.ConfigStore
	// MCP is the app's MCP manager; required.
	MCP             *mcp.Manager
	EffectiveSkills func(context.Context) []*skills.Skill
	// Prompts is every prompt's text, read once at startup. Nil uses the
	// built-ins.
	Prompts     map[string]string
	Tools       []fantasy.AgentTool
	Notify      pubsub.Publisher[notify.Notification]
	RunComplete pubsub.Publisher[notify.RunComplete]
	// QueueChanged is told whenever the prompts a session has waiting
	// change. Nil reports nothing.
	QueueChanged pubsub.Publisher[notify.QueueChanged]
	// Ledger persists session memory for the observer and the renderer. Nil
	// leaves observation off entirely, which is the default: this feature is
	// opt-in until it has measured well enough to trust.
	Ledger ledger.Service
	// ObserveMemory distills each completed turn into the ledger when true.
	ObserveMemory bool
	// Hooks runs lifecycle hooks for turns and compaction. Nil runs none.
	Hooks *hooks.Runner
	// ShellEnv overrides the environment of every command the agent's tools run.
	ShellEnv []string
	// titles is shared by a coordinator's agents so one drain covers all.
	titles *titleTracker
}

func NewSessionAgent(
	opts SessionAgentOptions,
) SessionAgent {
	return &sessionAgent{
		models:                 opts.Models,
		sessionModels:          opts.SessionModels,
		systemPrompt:           csync.NewValue(opts.SystemPrompt),
		isSubAgent:             opts.IsSubAgent,
		sessions:               opts.Sessions,
		messages:               opts.Messages,
		cfg:                    opts.Cfg,
		mcp:                    opts.MCP,
		effectiveSkills:        opts.EffectiveSkills,
		prompts:                opts.Prompts,
		disableAutoSummarize:   opts.DisableAutoSummarize,
		autoSummarizeThreshold: opts.AutoSummarizeThreshold,
		permissions:            opts.Permissions,
		tools:                  csync.NewSliceFrom(opts.Tools),
		notify:                 opts.Notify,
		runComplete:            opts.RunComplete,
		hooks:                  opts.Hooks,
		shellEnv:               opts.ShellEnv,
		ledger:                 opts.Ledger,
		observeMemory:          opts.ObserveMemory,
		messageQueue:           newMessageQueue(opts.QueueChanged),
		notes:                  csync.NewMap[string, []string](),
		activeRequests:         csync.NewMap[string, *sessionLease](),
		pendingPreviews:        csync.NewMap[string, string](),
		titles:                 cmp.Or(opts.titles, new(titleTracker)),
		dispatchMu:             csync.NewMap[string, *sync.Mutex](),
		observeMu:              csync.NewMap[string, *sync.Mutex](),
		acceptedRuns:           csync.NewMap[string, int](),
		lastAccepted:           make(map[string]<-chan struct{}),
		cancelMark:             csync.NewMap[string, uint64](),
		clientCancelMarks:      csync.NewMap[string, map[string]uint64](),
	}
}

// modelsFor returns the models a session uses.
func (a *sessionAgent) modelsFor(sessionID string) ModelSet {
	if a.sessionModels == nil {
		return a.models()
	}
	return a.sessionModels(sessionID)
}

// AcceptedRun owns exactly one accept reservation taken by
// BeginAccepted. It is the only carrier of accept-state across the
// backend.runAgent / Coordinator.Run / sessionAgent.Run layers: a
// counter > 0 means a dispatched prompt is in flight and has not yet
// completed the dispatch handoff in Run. Close is the only way to
// release the reservation and is idempotent.
type AcceptedRun struct {
	agent     *sessionAgent
	sessionID string
	// seq is the monotonic accept sequence stamped by BeginAccepted. A
	// cancel covers this handle iff seq is at or below the session's
	// cancel mark, so a handle accepted after a cancel (higher seq) is
	// never poisoned by it.
	seq  uint64
	done atomic.Bool
	// released is closed by Close. prev is the released channel of the
	// session's reservation before this one, or nil.
	released chan struct{}
	prev     <-chan struct{}
}

// Close decrements the accept counter for this reservation. It is safe
// to call multiple times; only the first call has effect.
func (r *AcceptedRun) Close() {
	if r == nil {
		return
	}
	if !r.done.CompareAndSwap(false, true) {
		return
	}
	r.agent.endAccepted(r.sessionID)
	close(r.released)
}

// awaitTurn blocks until the prompt accepted for the session before this one
// is queued or running, or ctx is done. Accepted prompts are prepared on
// goroutines of their own, so without it a later one could get ahead.
func (r *AcceptedRun) awaitTurn(ctx context.Context) {
	if r == nil || r.prev == nil {
		return
	}
	select {
	case <-r.prev:
	case <-ctx.Done():
	}
}

// SessionID exposes the session this reservation is for so the run path
// can use it without an extra parameter.
func (r *AcceptedRun) SessionID() string {
	if r == nil {
		return ""
	}
	return r.sessionID
}

// BeginAccepted increments the accept counter for sessionID and returns
// a handle whose Close is the only way to decrement it. It is the only
// entry point that mutates acceptedRuns.
func (a *sessionAgent) BeginAccepted(sessionID string) *AcceptedRun {
	a.acceptedMu.Lock()
	defer a.acceptedMu.Unlock()
	count, _ := a.acceptedRuns.Get(sessionID)
	a.acceptedRuns.Set(sessionID, count+1)
	a.acceptSeqGen++
	run := &AcceptedRun{
		agent:     a,
		sessionID: sessionID,
		seq:       a.acceptSeqGen,
		released:  make(chan struct{}),
		prev:      a.lastAccepted[sessionID],
	}
	a.lastAccepted[sessionID] = run.released
	return run
}

// endAccepted decrements the accept counter for sessionID. It is only
// called via AcceptedRun.Close. It uses a dedicated lock (not the
// per-session dispatch mutex) so it can run while Run holds dispatchMu
// for the same session without deadlocking.
//
// When the count reaches zero the session's cancel mark is dropped: no
// accepted handle remains for it to cover, and any handle accepted later
// gets a strictly higher sequence that the mark would not match anyway.
// Handles canceled on entry never reach RunComplete, so this is the only
// place that clears the mark for an all-canceled batch. Sibling handles
// covered by the same mark are serialized on the per-session dispatch
// mutex and read the mark before they Close, so this never clears it out
// from under a covered handle still waiting to enter Run.
func (a *sessionAgent) endAccepted(sessionID string) {
	a.acceptedMu.Lock()
	defer a.acceptedMu.Unlock()
	count, ok := a.acceptedRuns.Get(sessionID)
	if !ok || count <= 1 {
		a.acceptedRuns.Del(sessionID)
		delete(a.lastAccepted, sessionID)
		a.cancelMark.Del(sessionID)
		a.clientCancelMarks.Del(sessionID)
		return
	}
	a.acceptedRuns.Set(sessionID, count-1)
}

// sessionMu returns the per-session dispatch mutex, creating it on first
// use. Creation is guarded so concurrent callers always observe the same
// mutex instance for a given session.
func (a *sessionAgent) sessionMu(sessionID string) *sync.Mutex {
	if mu, ok := a.dispatchMu.Get(sessionID); ok {
		return mu
	}
	a.dispatchMuCreate.Lock()
	defer a.dispatchMuCreate.Unlock()
	if mu, ok := a.dispatchMu.Get(sessionID); ok {
		return mu
	}
	mu := &sync.Mutex{}
	a.dispatchMu.Set(sessionID, mu)
	return mu
}

// enqueueCall appends call to the session's message queue, without its
// OnComplete hook: the caller that set it has returned by the time the queue
// drains, so the queued turn publishes to the broker.
func (a *sessionAgent) enqueueCall(call SessionAgentCall) {
	existing, ok := a.messageQueue.Get(call.SessionID)
	if !ok {
		existing = []SessionAgentCall{}
	}
	queued := call
	if call.Accepted != nil {
		// Preserve the accept sequence after the handle is stripped so
		// the queue-drain paths can tell a follow-up queued before a
		// cancel (covered by the mark) from one queued after it.
		queued.acceptSeq = call.Accepted.seq
	}
	queued.OnComplete = nil
	queued.Accepted = nil
	// Once queued the call is accepted: if no step folds it in, it runs as
	// its own turn rather than being refused as idle.
	queued.QueueOnly = false
	a.messageQueue.Set(call.SessionID, insertQueued(existing, queued))
}

// insertQueued appends call, except that the user's own prompts go ahead of
// queued subagent reports: delivered together they read as one message, and
// a short line trailing a long report gets missed.
func insertQueued(queue []SessionAgentCall, call SessionAgentCall) []SessionAgentCall {
	at := len(queue)
	if call.Report == nil {
		for at > 0 && queue[at-1].Report != nil {
			at--
		}
	}
	return slices.Insert(queue, at, call)
}

// drainQueueForStep partitions the session's queued calls for the current
// streaming step under the per-session dispatch mutex so the filtering is
// atomic against a concurrent Cancel: canceledBySeq requires the caller to
// hold that mutex, and evaluating it here (rather than after unlocking)
// prevents a cancel recorded between the drain and the check from being
// observed inconsistently.
//
// Calls covered by a pending cancel are dropped and returned in canceled
// for the caller to settle (see settleDroppedCalls). Uncanceled calls without
// a RunID are returned in fold to be folded into the active turn,
// preserving the existing follow-up behavior. Uncanceled calls that carry
// a RunID are left in the queue so each runs as its own turn (see
// nextCall) and publishes its own RunComplete, giving every
// RunID-bearing prompt an explicit lifecycle instead of being silently
// absorbed into another turn. fold is processed by the caller without the
// lock held.
func (a *sessionAgent) drainQueueForStep(sessionID string) (fold, canceled []SessionAgentCall) {
	dispatchLock := a.sessionMu(sessionID)
	dispatchLock.Lock()
	defer dispatchLock.Unlock()
	queuedCalls, _ := a.messageQueue.Get(sessionID)
	var keep []SessionAgentCall
	for _, queued := range queuedCalls {
		if a.canceledBySeq(sessionID, queued.acceptSeq) {
			canceled = append(canceled, queued)
			continue
		}
		if queued.RunID != "" {
			keep = append(keep, queued)
			continue
		}
		fold = append(fold, queued)
	}
	a.setQueue(sessionID, keep)
	return fold, canceled
}

func (a *sessionAgent) setQueue(sessionID string, queue []SessionAgentCall) {
	if len(queue) == 0 {
		a.messageQueue.Del(sessionID)
		return
	}
	a.messageQueue.Set(sessionID, queue)
}

// midTurnCall marks a queued call folded into a running turn and returns
// the model-only note to store ahead of its prompt. Folded calls share a
// user turn with the step's tool results, so each is framed as new input to
// act on. Hidden prompts are harness scaffolding and stay as they are.
func midTurnCall(call SessionAgentCall) (SessionAgentCall, string) {
	if call.Report != nil {
		report := *call.Report
		report.MidTurn = true
		call.Report = &report
		return call, ""
	}
	if call.HiddenUserMessage {
		return call, ""
	}
	return call, message.MidTurnUserNote
}

type foldedPromptInsertion struct {
	index    int
	messages []fantasy.Message
}

// applyFoldedPromptInsertions restores queued prompts that PrepareStep added
// during an earlier autonomous step. Fantasy rebuilds each step from its
// original prompt plus model/tool responses, so PrepareStep-only additions
// otherwise disappear on the following step and invalidate the prompt prefix.
func applyFoldedPromptInsertions(messages []fantasy.Message, insertions []foldedPromptInsertion) []fantasy.Message {
	if len(insertions) == 0 {
		return messages
	}

	extra := 0
	for _, insertion := range insertions {
		extra += len(insertion.messages)
	}
	result := make([]fantasy.Message, 0, len(messages)+extra)
	start := 0
	for _, insertion := range insertions {
		index := min(max(insertion.index, start), len(messages))
		result = append(result, messages[start:index]...)
		result = append(result, insertion.messages...)
		start = index
	}
	result = append(result, messages[start:]...)
	return result
}

// settleDroppedCalls settles queued calls removed without running. A
// subagent report is written to the transcript, where the model reads it
// next turn, so cancelling a turn never loses one. Each call that carries a
// RunID gets a terminal cancelled RunComplete. A queued prompt removed
// from the queue without ever running — covered by a pending cancel, or
// cleared by Cancel/ClearQueue — would otherwise leave a caller blocked on
// that RunID: `crush run` ignores live message events and exits only on a
// RunComplete whose RunID matches. Calls without a RunID had no such waiter
// and are dropped silently as before. A detached, bounded context keeps the
// must-deliver publish alive even when the run context that triggered the
// drop is already canceled.
func (a *sessionAgent) settleDroppedCalls(drops []SessionAgentCall) {
	if len(drops) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, d := range drops {
		if d.Report != nil {
			if _, err := a.createUserMessage(ctx, d, ""); err != nil {
				slog.Error("Failed to record a dropped report", "session_id", d.SessionID, "error", err)
			}
		}
		if d.RunID == "" && d.OnComplete == nil {
			continue
		}
		a.publishRunComplete(ctx, d, notify.RunComplete{
			SessionID: d.SessionID,
			RunID:     d.RunID,
			Cancelled: true,
		})
	}
}

// clearQueueAndNotify removes all queued prompts for the session and
// publishes a terminal cancelled RunComplete for any that carried a RunID,
// so callers waiting on those RunIDs (e.g. `crush run`) are not left
// hanging when their queued prompt is discarded without running.
func (a *sessionAgent) clearQueueAndNotify(sessionID string) {
	queued, ok := a.messageQueue.Get(sessionID)
	a.messageQueue.Del(sessionID)
	if !ok {
		return
	}
	a.settleDroppedCalls(queued)
}

// clearPendingCancel removes any pending-cancel mark for sessionID. It
// takes the per-session dispatch lock so it is ordered against Cancel
// and the dispatch handoff.
func (a *sessionAgent) clearPendingCancel(sessionID string) {
	mu := a.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	a.cancelMark.Del(sessionID)
}

// canceledBySeq reports whether an accepted handle or queued call with
// the given accept sequence is covered by a pending cancel for the
// session. Callers must hold the session's dispatch mutex. A tracked
// sequence (seq > 0) is covered only when it is at or below the cancel
// high-water mark, so a prompt accepted after the cancel (higher seq) is
// never poisoned. An untracked sequence (seq == 0, an in-process enqueue
// with no accept reservation) is covered whenever any mark is present,
// preserving the pre-sequence behavior. The mark is not consumed: it
// stays so every sibling handle it covers observes the same cancel, and
// a later handle (higher seq) ignores it regardless.
func (a *sessionAgent) canceledBySeq(sessionID string, seq uint64) bool {
	mark, ok := a.cancelMark.Get(sessionID)
	if !ok || mark == 0 {
		return false
	}
	return seq == 0 || seq <= mark
}

// persistCanceledTurn writes the user/assistant records for a turn that
// was canceled before (or just as) streaming would have produced them.
// It creates the user message only when it was not already created by an
// earlier createUserMessage call (userMsgCreated), then writes an
// assistant message with FinishReasonCanceled. Both writes use
// context.WithoutCancel(ctx) so workspace shutdown (which cancels the run
// context) can't drop them.
func (a *sessionAgent) persistCanceledTurn(ctx context.Context, call SessionAgentCall, userMsgCreated bool) error {
	writeCtx, cancel := finalWrites(ctx)
	defer cancel()
	if !userMsgCreated {
		if _, err := a.createUserMessage(writeCtx, call, ""); err != nil {
			return err
		}
	}
	largeModel := call.Model
	assistant, err := a.messages.Create(writeCtx, call.SessionID, message.CreateMessageParams{
		Role:      message.Assistant,
		Parts:     []message.ContentPart{},
		Model:     largeModel.ModelCfg.Model,
		ModelName: a.modelDisplayName(largeModel.ModelCfg),
		Provider:  largeModel.ModelCfg.Provider,
	})
	if err != nil {
		return err
	}
	assistant.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
	return a.messages.Update(writeCtx, assistant)
}

// publishRunComplete emits the authoritative terminal event for a turn.
// It honors the per-call OnComplete hook when set and otherwise falls back to
// the RunComplete broker.
// ctx is used only for the bounded-blocking must-deliver publish; the
// terminal payload is supplied by the caller. This is the single emit path
// shared by the streaming defer and the cancel-on-entry early return so a
// caller waiting on RunComplete (e.g. `crush run` with a RunID) always
// observes exactly one terminal event regardless of which Run branch ends
// the turn.
func (a *sessionAgent) publishRunComplete(ctx context.Context, call SessionAgentCall, complete notify.RunComplete) {
	// Memory is distilled before either terminal path is taken. The
	// coordinator always supplies an OnComplete hook, so a call placed after
	// the branch below never runs for an ordinary session - which is how this
	// feature sat inert while its own tests passed, because they drove the
	// distillation directly rather than through the event that triggers it.
	//
	// Firing on both paths is safe because observation is idempotent: a
	// retried attempt reports the same messages, entry ids are content
	// addressed, and covered messages are not read twice.
	if complete.Error == "" && !complete.Cancelled {
		a.observeTurn(complete)
	}

	if call.OnComplete != nil {
		call.OnComplete(complete)
		return
	}
	if a.runComplete == nil {
		return
	}
	a.runComplete.PublishMustDeliver(ctx, pubsub.UpdatedEvent, complete)
}

// ValidateCall performs the cheap structural validation that
// sessionAgent.Run requires before a call can be dispatched: a call must
// carry either a non-empty prompt or a text attachment, and it must name a
// session. It is exported so callers that accept a run before dispatching it
// (e.g. backend.SendMessage) can apply the same checks and keep the error
// contract consistent.
func ValidateCall(call SessionAgentCall) error {
	if strings.TrimSpace(call.Prompt) == "" && !call.Resume && !message.ContainsTextAttachment(call.Attachments) {
		return ErrEmptyPrompt
	}
	if call.SessionID == "" {
		return ErrSessionMissing
	}
	return nil
}

// turnFinish maps the upstream finish reason of a step onto what the
// assistant message records: the reason itself plus the banner copy the
// agent owns for the stops it has to explain (empty copy means the TUI
// supplies its own). Abnormal stops are logged because they otherwise
// look exactly like a turn that completed normally — the response just
// stops short.
func turnFinish(largeModel Model, sessionID string, reason fantasy.FinishReason) (message.FinishReason, string, string) {
	switch reason {
	case fantasy.FinishReasonStop:
		return message.FinishReasonEndTurn, "", ""
	case fantasy.FinishReasonToolCalls:
		return message.FinishReasonToolUse, "", ""
	case fantasy.FinishReasonLength:
		// The turn looks like a normal, completed answer that simply
		// stops mid-sentence, so leave a trace in the log even though
		// the TUI owns the display copy.
		slog.Warn(
			"Model response truncated at the output token limit",
			"session_id", sessionID,
			"provider", largeModel.ModelCfg.Provider,
			"model", largeModel.ModelCfg.Model,
			"finish_reason", string(reason),
		)
		return message.FinishReasonMaxTokens, "", ""
	case fantasy.FinishReasonContentFilter:
		// Provider safety classifier stopped the model
		// (Anthropic stop_reason=refusal, OpenAI content_filter).
		// The TUI owns the display copy; we only persist the
		// reason so the UI can show a REFUSED banner.
		slog.Warn(
			"Provider content filter stopped the model",
			"session_id", sessionID,
			"finish_reason", string(reason),
		)
		return message.FinishReasonContentFilter, "", ""
	case fantasy.FinishReasonError, fantasy.FinishReasonOther:
		// The provider gave up on the response from its own side
		// (e.g. insufficient_system_resource) but the stream still
		// completed, so no error reaches the run's error path. Record
		// it as an error finish, with copy generic enough for any
		// provider reason, or the turn renders as a normal completed
		// answer that stops short.
		slog.Warn(
			"Provider stopped the model",
			"session_id", sessionID,
			"provider", largeModel.ModelCfg.Provider,
			"model", largeModel.ModelCfg.Model,
			"finish_reason", string(reason),
		)
		return message.FinishReasonError, providerStoppedTurnMessage, fmt.Sprintf(
			"The provider ended this response before it was complete (finish_reason=%s). Try again, or use a different model.",
			string(reason),
		)
	}
	return message.FinishReasonUnknown, "", ""
}

// Run runs call as a turn, or queues it when the session is busy, and then
// every call queued behind it.
func (a *sessionAgent) Run(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
	if err := ValidateCall(call); err != nil {
		return nil, err
	}
	if call.Model.Model == nil {
		call.Model = a.modelsFor(call.SessionID).Large
	}
	ctx = a.withRedaction(ctx)
	call.Attachments = hideAttachmentSecrets(ctx, call.Attachments)

	lease, err := a.admit(ctx, call)
	if lease == nil {
		return nil, err
	}
	defer a.release(lease)
	return a.runTurns(ctx, lease, &call)
}

// runTurn runs one turn. Canceling genCtx stops it; ctx outlives that, so
// that what the turn did is still recorded. Everything is written by the time
// it returns.
func (a *sessionAgent) runTurn(ctx, genCtx context.Context, call SessionAgentCall) turnOutcome {
	// The setting may have changed while the call was queued.
	ctx, genCtx = a.withRedaction(ctx), a.withRedaction(genCtx)
	call.Attachments = hideAttachmentSecrets(ctx, call.Attachments)

	sc, _ := a.sessionContext(call.SessionID)
	genCtx = context.WithValue(genCtx, tools.SessionIDContextKey, call.SessionID)
	if len(sc.Roots) > 0 {
		genCtx = tools.WithRoots(genCtx, sc.Roots)
	}
	// A subagent's run keeps the host of the run that started it.
	genCtx = tools.WithHost(genCtx, tools.HostOf(call.SessionID))
	genCtx = withRefusalRetries(genCtx, refusalRetriesPerTurn)
	genCtx = shell.WithEnv(genCtx, a.shellEnv...)

	// currentAssistant is the message of the step in progress; PrepareStep
	// replaces it for each step.
	var currentAssistant *message.Message
	// Debounced updates must land before the turn is announced as over.
	defer func() {
		flushCtx, cancel := finalWrites(ctx)
		defer cancel()
		if err := a.messages.FlushAll(flushCtx); err != nil {
			slog.Error("Failed to flush pending message updates after run", "error", err)
		}
	}()

	// Copy mutable fields under lock to avoid races with SetTools.
	foreignMCP := a.foreignMCPServers(call.SessionID)
	agentTools := withoutMCPServers(filterToolsForChannel(a.tools.Copy(), call.Channel, a.mcp.GetStates()), foreignMCP)
	largeModel := call.Model
	modelConfig := modelConfigFingerprint(largeModel)
	defer func() { a.captureTurnContext(ctx, call.SessionID, modelConfig) }()
	systemPrompt := withSessionPrompt(cmp.Or(call.systemPrompt, a.systemPrompt.Get()), sc)
	promptPrefix := largeModel.SystemPromptPrefix
	var cacheWarmEvery time.Duration
	var spillDir string
	if a.cfg != nil {
		opts := a.cfg.Config().Options
		cacheWarmEvery = opts.GetCacheWarmingInterval()
		if opts != nil {
			spillDir = opts.DataDirectory
		}
	}
	serverInstructions := make(map[string]string)
	for name, server := range a.mcp.GetStates() {
		if server.State != mcp.StateConnected || foreignMCP[name] {
			continue
		}
		serverInstructions[name] = server.Client.InitializeResult().Instructions
	}
	systemPrompt += mcpInstructions(serverInstructions)
	sessionLock := sync.Mutex{}
	a.discardPendingPreview(ctx, call.SessionID)
	currentSession, err := a.sessions.Get(ctx, call.SessionID)
	if err != nil {
		return turnOutcome{err: fmt.Errorf("failed to get session: %w", err)}
	}

	// Freeze the opening prompt across model and MCP changes. Skills join
	// the history at activation, never by rewriting this prefix.
	if currentSession.SystemPrompt != "" {
		systemPrompt = currentSession.SystemPrompt
	} else {
		currentSession.SystemPrompt = systemPrompt
		if _, err := a.sessions.Save(ctx, currentSession); err != nil {
			return turnOutcome{err: fmt.Errorf("failed to freeze session system prompt: %w", err)}
		}
	}

	resultLimit := toolResultLimit(int64(largeModel.CatwalkCfg.ContextWindow))
	agentTools = markLastToolForCache(capToolResults(agentTools, spillDir, resultLimit), a.getCacheControlOptions())

	agent := fantasy.NewAgent(
		largeModel.Model,
		fantasy.WithSystemPrompt(systemPrompt),
		fantasy.WithTools(agentTools...),
		fantasy.WithUserAgent(userAgent),
	)

	msgs, err := a.getSessionMessages(ctx, currentSession)
	if err != nil {
		return turnOutcome{err: fmt.Errorf("failed to get session messages: %w", err)}
	}
	if call.Resume {
		if err := validateResumeTarget(msgs); err != nil {
			return turnOutcome{err: err}
		}
	}

	// Generate title from the first real (non-shell) user prompt in the
	// background; Run must not wait on it. CancelAll stops it.
	if !hasUserTextMessage(msgs) || strings.HasPrefix(currentSession.Title, "Fork of ") {
		titleCtx, endTitle := a.titles.begin(ctx)
		go func() {
			defer endTitle()
			a.generateTitle(titleCtx, call.SessionID, call.Prompt)
		}()
	}

	// Add the user message to the session. The context sent ahead of the
	// prompt is stored with it so later requests replay the same text.
	modelContext := hostContextPrompt(call.HostContext) + notesPrompt(a.takeNotes(call.SessionID))
	contextChanges := turnContextChanges(currentSession, modelConfig, a.currentGitStatus(ctx, currentSession.LastGitStatus), a.modelDisplayName(largeModel.ModelCfg))
	modelContext += turnContextChangesText(contextChanges)
	for _, notice := range contextChanges {
		if _, err := a.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
			Role:  message.System,
			Parts: []message.ContentPart{message.TextContent{Text: notice}},
		}); err != nil {
			slog.Warn("Failed to record turn context change", "session_id", call.SessionID, "error", err)
		}
	}
	if !call.Resume {
		_, err = a.createUserMessage(ctx, call, modelContext)
		if err != nil {
			return turnOutcome{err: err}
		}
	}

	ctx = context.WithValue(ctx, tools.SessionIDContextKey, call.SessionID)

	// Stale tool output is dropped from the request rather than from storage:
	// it is the largest thing a long session carries, the least likely to
	// still matter, and trivially re-derivable by re-running the call.
	view, pruned := compaction.Prune(msgs, a.prunePolicy(int64(largeModel.CatwalkCfg.ContextWindow)))
	if pruned > 0 {
		slog.Debug("Pruned stale tool output from the request",
			"session_id", call.SessionID, "tokens", pruned)
	}
	history, files := a.preparePrompt(view, largeModel.CatwalkCfg.Capabilities.Vision, largeModel.CatwalkCfg.Capabilities.Audio, call.Attachments...)
	history = append(a.todoReminder(currentSession.Todos), history...)

	startTime := time.Now()
	a.eventPromptSent(call.SessionID, call.Model)
	a.fireTurnHook(genCtx, call, hooks.Event{Name: hooks.EventTurnStart})

	var stepMessages []fantasy.Message
	var foldedPromptInsertions []foldedPromptInsertion
	deliveredSkills := make(map[string]bool)
	for _, m := range msgs {
		if m.Role == message.System && strings.HasPrefix(m.Content().Context, "<loaded_skills>") {
			deliveredSkills[m.Content().Text] = true
		}
	}
	var shouldSummarize bool
	// stepsSeen counts this stream's completed steps against MaxSteps.
	var stepsSeen int
	// compactedOnFirstStep and tooSmall describe why the stream stopped
	// for lack of room.
	var compactedOnFirstStep bool
	var tooSmall *contextTooSmallError
	// Written from OnToolCall and read from OnToolResult, which fantasy
	// invokes concurrently for parallel tool calls.
	sanitizedToolCalls := csync.NewMap[string, bool]()
	// Full names of tool calls that completed without error this turn.
	// Written from OnToolResult, which runs concurrently for parallel
	// tool calls, and read after Stream returns, where sendChannelReply
	// uses it to tell whether the model already replied on the
	// originating channel.
	completedToolCalls := csync.NewMap[string, struct{}]()
	// Calls that got a reply this turn; the rest are settled when it ends.
	answeredToolCalls := csync.NewMap[string, struct{}]()
	// startToolCall stamps when a call begins running, so its duration
	// covers the run and not the time spent streaming the response or
	// queued behind other calls. Parallel calls start concurrently.
	var startMu sync.Mutex
	startToolCall := func(callID string) {
		startMu.Lock()
		defer startMu.Unlock()
		if currentAssistant == nil || !currentAssistant.StartToolCall(callID, time.Now().UnixMilli()) {
			return
		}
		if err := a.messages.Update(ctx, *currentAssistant); err != nil {
			slog.Error("Failed to record tool call start", "error", err)
		}
	}
	// Don't send MaxOutputTokens if 0 — some providers (e.g. LM Studio) reject it
	var maxOutputTokens *int64
	if call.MaxOutputTokens > 0 {
		maxOutputTokens = &call.MaxOutputTokens
	}
	result, err := agent.Stream(genCtx, fantasy.AgentStreamCall{
		// fantasy's Stream ignores WithRepairToolCall, so set it per call.
		RepairToolCall:   repairToolCall,
		Prompt:           modelContext + message.PromptWithTextAttachments(call.modelPrompt(), call.Attachments),
		Files:            files,
		Messages:         history,
		Headers:          sessionHeaders(call.SessionID, largeModel.SessionAffinityHeader),
		ProviderOptions:  call.ProviderOptions,
		MaxOutputTokens:  maxOutputTokens,
		TopP:             call.TopP,
		Temperature:      call.Temperature,
		PresencePenalty:  call.PresencePenalty,
		TopK:             call.TopK,
		FrequencyPenalty: call.FrequencyPenalty,
		PrepareStep: func(callContext context.Context, options fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			// Use latest tools (updated by SetTools when MCP tools
			// change), filtered for the session's channel and minus MCP
			// servers disabled for this repository.
			prepared.Tools = reportToolStarts(a.filterDisabledMCPTools(
				callContext,
				withoutMCPServers(filterToolsForChannel(a.tools.Copy(), call.Channel, a.mcp.GetStates()), foreignMCP),
			), startToolCall)
			prepared.Tools = markLastToolForCache(capToolResults(prepared.Tools, spillDir, resultLimit), a.getCacheControlOptions())
			if call.DisableTools {
				prepared.DisableAllTools = true
			}

			// Drain queued follow-up prompts for this step. Calls covered
			// by a cancel recorded while they sat in the queue are dropped:
			// a cancel that arrived after a prompt was queued must not let
			// it run as part of this step. Coverage is per-call by accept
			// sequence so a follow-up queued after the cancel (higher seq)
			// is not dropped. A dropped prompt carrying a RunID still gets
			// its terminal cancelled RunComplete so a caller waiting on it
			// does not hang. Uncanceled prompts without a RunID are folded
			// into this turn; uncanceled prompts with a RunID are left
			// queued so each runs as its own turn (with its own
			// RunComplete) after this one.
			fold, canceled := a.drainQueueForStep(call.SessionID)
			a.settleDroppedCalls(canceled)
			var foldedMessages []fantasy.Message
			for _, queued := range fold {
				queued, note := midTurnCall(queued)
				userMessage, createErr := a.createUserMessage(callContext, queued, note)
				if createErr != nil {
					return callContext, prepared, createErr
				}
				foldedMessages = append(foldedMessages, userMessage.ToAIMessage()...)
			}

			// Picker activations have no tool result for Fantasy to replay.
			// Anchor them alongside queued prompts for the rest of this turn.
			if a.effectiveSkills != nil {
				pending, skillErr := a.pendingSkillMessages(callContext, call.SessionID, options.Messages, deliveredSkills)
				if skillErr != nil {
					return callContext, prepared, skillErr
				}
				foldedMessages = append(foldedMessages, pending...)
			}
			if len(foldedMessages) > 0 {
				foldedPromptInsertions = append(foldedPromptInsertions, foldedPromptInsertion{
					index:    len(options.Messages),
					messages: foldedMessages,
				})
			}

			prepared.Messages = applyFoldedPromptInsertions(options.Messages, foldedPromptInsertions)
			prepared.Messages = uniqueMessageToolCallIDs(prepared.Messages)
			for i := range prepared.Messages {
				prepared.Messages[i].ProviderOptions = nil
			}

			prepared.Messages = dropEmptyToolMedia(prepared.Messages)
			var evictedImages int
			prepared.Messages, evictedImages = evictOldImagesToFitPayloadBudget(prepared.Messages)
			if evictedImages > 0 {
				slog.Info("Evicted old images to fit request payload budget", "session_id", call.SessionID, "evicted", evictedImages, "budget_bytes", MaxImagePayloadBytes)
			}
			prepared.Messages = a.workaroundProviderMediaLimitations(prepared.Messages, largeModel)
			prepared.Messages = injectMidConversationSkills(prepared.Messages)

			lastSystemRoleInx := 0
			systemMessageUpdated := false
			for i, msg := range prepared.Messages {
				// Only add cache control to the last message.
				if msg.Role == fantasy.MessageRoleSystem {
					lastSystemRoleInx = i
				} else if !systemMessageUpdated {
					prepared.Messages[lastSystemRoleInx].ProviderOptions = a.getCacheControlOptions()
					systemMessageUpdated = true
				}
				// Than add cache control to the last 2 messages.
				if i > len(prepared.Messages)-3 {
					prepared.Messages[i].ProviderOptions = a.getCacheControlOptions()
				}
			}

			if promptPrefix != "" {
				prepared.Messages = append([]fantasy.Message{fantasy.NewSystemMessage(promptPrefix)}, prepared.Messages...)
			}
			prepared.Tools = wrapToolsWithCacheWarmer(
				prepared.Tools,
				newCacheWarmer(largeModel, prepared.Messages, prepared.Tools, call.ProviderOptions, sessionHeaders(call.SessionID, largeModel.SessionAffinityHeader), cacheWarmEvery),
			)

			sessionLock.Lock()
			stepMessages = cloneFantasyMessages(prepared.Messages)
			sessionLock.Unlock()

			var assistantMsg message.Message
			assistantMsg, err = a.messages.Create(callContext, call.SessionID, message.CreateMessageParams{
				Role:      message.Assistant,
				Parts:     []message.ContentPart{},
				Model:     largeModel.ModelCfg.Model,
				ModelName: a.modelDisplayName(largeModel.ModelCfg),
				Provider:  largeModel.ModelCfg.Provider,
			})
			if err != nil {
				return callContext, prepared, err
			}
			callContext = context.WithValue(callContext, tools.MessageIDContextKey, assistantMsg.ID)
			callContext = context.WithValue(callContext, tools.ChannelContextKey, call.Channel)
			callContext = context.WithValue(callContext, tools.SupportsImagesContextKey, largeModel.CatwalkCfg.Capabilities.Vision)
			callContext = context.WithValue(callContext, tools.ModelNameContextKey, largeModel.CatwalkCfg.Name)
			// Tools that report the model (crush_info) read it per call, so a
			// concurrent session swapping the shared tool list cannot misreport.
			callContext = context.WithValue(callContext, tools.RunModelContextKey, largeModel.ModelCfg)
			currentAssistant = &assistantMsg
			return callContext, prepared, err
		},
		OnReasoningStart: func(id string, reasoning fantasy.ReasoningContent) error {
			currentAssistant.AppendReasoningContent(reasoning.Text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnReasoningDelta: func(id string, text string) error {
			currentAssistant.AppendReasoningContent(text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnReasoningEnd: func(id string, reasoning fantasy.ReasoningContent) error {
			storeReasoningMetadata(currentAssistant, reasoning)
			currentAssistant.FinishThinking()
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnTextDelta: func(id string, text string) error {
			// Strip the leading newline only when printing. This is
			// particularly important in non-interactive mode where leading
			// newlines are very visible.
			currentAssistant.AppendContent(text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnToolInputStart: func(id string, toolName string) error {
			toolCall := message.ToolCall{
				ID:               id,
				Name:             toolName,
				ProviderExecuted: false,
				Finished:         false,
			}
			currentAssistant.AddToolCall(toolCall)
			// Use parent ctx instead of genCtx to ensure the update succeeds
			// even if the request is canceled mid-stream
			return a.messages.Update(ctx, *currentAssistant)
		},
		OnRetry: func(err *fantasy.ProviderError, delay time.Duration) {
			slog.Warn("Provider request failed, retrying", providerRetryLogFields(err, delay)...)
			a.publishRetrying(call, currentSession.Title, err, delay)
			// Reset streamed content so the retried response doesn't
			// concatenate with partial content from the failed attempt.
			// On the final attempt (no more retries), any partial content
			// stays in the message as useful context beneath the error.
			currentAssistant.ResetStreamedContent()
			if updateErr := a.messages.Update(genCtx, *currentAssistant); updateErr != nil {
				slog.Error("Failed to reset message on retry", "error", updateErr)
			}
		},
		OnAuthRefresh: call.OnAuthRefresh,
		ModelProvider: func() fantasy.LanguageModel {
			slog.Info("ModelProvider called",
				"provider", largeModel.ModelCfg.Provider,
				"model", largeModel.ModelCfg.Model)
			return largeModel.latest()
		},
		OnToolCall: func(tc fantasy.ToolCallContent) error {
			input, wasSanitized := sanitizeToolInput(tc.ToolName, tc.ToolCallID, tc.Input)
			if wasSanitized {
				sanitizedToolCalls.Set(tc.ToolCallID, true)
			}
			toolCall := message.ToolCall{
				ID:               tc.ToolCallID,
				Name:             tc.ToolName,
				Input:            input,
				ProviderExecuted: false,
				Finished:         true,
			}
			currentAssistant.AddToolCall(toolCall)
			// Use parent ctx instead of genCtx to ensure the update succeeds
			// even if the request is canceled mid-stream
			return a.messages.Update(ctx, *currentAssistant)
		},
		OnToolResult: func(result fantasy.ToolResultContent) error {
			toolResult := a.convertToToolResult(result)
			if _, ok := sanitizedToolCalls.Get(result.ToolCallID); ok {
				toolResult.Content = "Tool call failed: arguments were not valid JSON. Please check your tool call format and try again."
				toolResult.IsError = true
			} else if toolResult.IsError && genCtx.Err() != nil {
				// The turn was cancelled out from under the tool.
				toolResult.Content = interruptedToolCallResult
				toolResult.Outcome = message.ToolResultOutcomeInterrupted
			}
			if !toolResult.IsError && toolResult.Name != "" {
				completedToolCalls.Set(toolResult.Name, struct{}{})
			}
			toolResult.FinishedAtMs = time.Now().UnixMilli()
			// Use parent ctx instead of genCtx to ensure the message is created
			// even if the request is canceled mid-stream
			_, createMsgErr := a.messages.Create(ctx, currentAssistant.SessionID, message.CreateMessageParams{
				Role: message.Tool,
				Parts: []message.ContentPart{
					toolResult,
				},
			})
			if createMsgErr == nil {
				answeredToolCalls.Set(result.ToolCallID, struct{}{})
			}
			return createMsgErr
		},
		OnStepFinish: func(stepResult fantasy.StepResult) error {
			stepsSeen++
			for _, w := range stepResult.Warnings {
				slog.Warn("Provider warning", "type", w.Type, "message", w.Message)
			}
			finishReason, finishMessage, finishDetails := turnFinish(largeModel, call.SessionID, stepResult.FinishReason)
			// If a tool result halted the turn (e.g. a hook halt or a
			// permission denial), the step ends on FinishReasonToolCalls but
			// the model will not be called again. Treat it as the end of the
			// turn so the UI can render the assistant footer.
			if finishReason == message.FinishReasonToolUse {
				for _, tr := range stepResult.Content.ToolResults() {
					if tr.StopTurn {
						finishReason = message.FinishReasonEndTurn
						break
					}
				}
			}
			currentAssistant.AddFinish(finishReason, finishMessage, finishDetails)
			setPrismModel(currentAssistant, extractPrismModel(stepResult.ProviderMetadata))
			currentAssistant.PrismHypercreditSavings, currentAssistant.PrismDollarSavings = extractPrismSavings(stepResult.ProviderMetadata)
			sessionLock.Lock()
			defer sessionLock.Unlock()

			updatedSession, getSessionErr := a.sessions.Get(ctx, call.SessionID)
			if getSessionErr != nil {
				return getSessionErr
			}
			usage, estimated := fallbackStepUsage(stepMessages, stepResult)
			pricingModel := a.modelForStepCost(largeModel, stepResult.ProviderMetadata)
			cost := a.updateSessionUsage(pricingModel, &updatedSession, usage, a.openrouterCost(stepResult.ProviderMetadata), estimated)
			var usageDelta map[string]*session.ModelUsage
			if !estimated {
				usageDelta = newMainModelUsage(pricingModel, usage, cost)
				if !usageIsZero(usage) {
					currentAssistant.Usage = measuredMessageUsage(usage, cost)
				}
			}
			_, sessionErr := a.sessions.AddUsage(ctx, call.SessionID, cost, usageDelta)
			if sessionErr != nil {
				return sessionErr
			}
			// AddUsage is deliberately delta-only. Persist the absolute context
			// counters and estimated marker separately without replacing costs.
			updatedSession, sessionErr = a.sessions.SaveCheckpoint(ctx, updatedSession)
			if sessionErr != nil {
				return sessionErr
			}
			currentSession = updatedSession
			return a.messages.Update(genCtx, *currentAssistant)
		},
		StopWhen: []fantasy.StopCondition{
			func(steps []fantasy.StepResult) bool {
				if a.disableAutoSummarize {
					return false
				}
				// A context window of zero means unknown: custom and local
				// models are then never summarized out from under the user.
				// The reserve also covers the completion this turn would ask
				// for, which the raw buffer did not. A configured threshold
				// replaces the built-in reserve.
				used := currentSession.PromptTokens + currentSession.CompletionTokens
				cw := int64(largeModel.CatwalkCfg.ContextWindow)
				if a.autoSummarizeThreshold > 0 {
					if cw <= 0 || cw-used > summarizeBuffer(cw, a.autoSummarizeThreshold) {
						return false
					}
				} else if !compaction.ShouldCompact(used, cw, call.MaxOutputTokens) {
					return false
				}
				compactedOnFirstStep = len(steps) <= 1
				if call.contextTooSmall(compactedOnFirstStep) {
					tooSmall = &contextTooSmallError{contextWindow: cw}
					return true
				}
				shouldSummarize = true
				return true
			},
			func(steps []fantasy.StepResult) bool {
				return hasRepeatedToolCalls(steps, loopDetectionWindowSize, loopDetectionMaxRepeats)
			},
			func(steps []fantasy.StepResult) bool {
				return call.MaxSteps > 0 && call.continuation.stepsTaken+len(steps) >= call.MaxSteps
			},
		},
	})

	a.eventPromptResponded(call.SessionID, call.Model, time.Since(startTime).Truncate(time.Second))
	if err == nil && tooSmall != nil {
		err = tooSmall
	}

	// Final writes use a context detached from the run: workspace shutdown
	// cancels ctx before agent goroutines finish, and the turn's ending
	// must still land.
	cleanupCtx, cleanupCancel := finalWrites(ctx)
	defer cleanupCancel()
	if currentAssistant != nil {
		answered := func(id string) bool {
			_, ok := answeredToolCalls.Get(id)
			return ok
		}
		if settleErr := a.settleTurn(cleanupCtx, currentAssistant, answered, err); settleErr != nil {
			slog.Error("Failed to settle unanswered tool calls",
				"session_id", call.SessionID, "error", settleErr)
		}
	}

	call.continuation.stepsTaken += stepsSeen
	// next is this call queued again, when Crush has to go on by itself.
	var next *SessionAgentCall

	// A request the provider rejects as too large would be rejected again
	// unchanged, so compact the session and retry the turn once.
	overflowed := err != nil && currentAssistant != nil && !call.continuation.overflowRetried &&
		!a.disableAutoSummarize && isContextOverflow(err)
	// A turn that already used its step budget ends here instead of
	// compacting into a continuation that would exceed it.
	outOfSteps := call.MaxSteps > 0 && call.continuation.stepsTaken >= call.MaxSteps
	if overflowed {
		slog.Warn("Provider rejected the request as too large, compacting",
			"session_id", call.SessionID, "error", err)
	}
	if overflowed || (err == nil && shouldSummarize && !outOfSteps) {
		_, compactErr := a.runSummarize(genCtx, largeModel, call.SessionID, compactTriggerAuto, "", call.ProviderOptions, call.OnAuthRefresh, true)
		switch {
		case errors.Is(compactErr, context.Canceled):
			// A turn that has its reply only had the compaction left to do,
			// so canceling that leaves the reply as it is.
			if overflowed || len(currentAssistant.ToolCalls()) > 0 {
				err = compactErr
			}
		case overflowed && compactErr != nil:
			// The provider's error is reported as for any other failure.
			slog.Warn("Could not compact after the provider rejected the request as too large",
				"session_id", call.SessionID, "error", compactErr)
		case overflowed:
			err = a.finishOverflowed(ctx, currentAssistant)
			next = new(call.retryAfterOverflow())
		case errors.Is(compactErr, ErrCompactionBlocked):
			// Uncompacted, the next step would only hit the limit
			// again, so the turn ends here.
			slog.Info("PreCompact hook blocked compaction", "session_id", call.SessionID)
		case compactErr != nil:
			return turnOutcome{err: compactErr, assistant: currentAssistant}
		case len(currentAssistant.ToolCalls()) > 0:
			next = new(call.resumeAfterCompaction(compactedOnFirstStep))
		}
	}
	if err == nil && next == nil && !call.continuation.nudged && currentAssistant != nil &&
		len(currentAssistant.ToolCalls()) == 0 && textToolCall(currentAssistant.Content().Text, toolNames(agentTools)) {
		slog.Info("Reply was a tool call written as text; asking the model to make the call", "session_id", call.SessionID)
		next = new(call.nudge())
	}
	if err == nil && next != nil {
		err = a.enqueue(genCtx, *next)
	}

	if err != nil {
		err = a.failTurn(ctx, call, currentAssistant, err, completedToolCalls.Copy())
		return turnOutcome{err: err, assistant: currentAssistant}
	}

	// A continued turn replies and fires TurnEnd when it actually finishes.
	if currentAssistant != nil && next == nil {
		if call.stepLimit != nil && outOfSteps {
			call.stepLimit.Store(true)
		}
		// Reply on the channel while the session is still busy, so a push
		// queued behind this turn cannot overtake it. The text carries a
		// closing note when the response stopped short, because a channel
		// recipient never sees the TUI banner.
		a.sendChannelReply(ctx, call, channelReplyText(currentAssistant), completedToolCalls.Copy())
	}
	return turnOutcome{
		result:       result,
		assistant:    currentAssistant,
		sessionTitle: currentSession.Title,
		continued:    next != nil,
	}
}

func (a *sessionAgent) getCacheControlOptions() fantasy.ProviderOptions {
	if t, _ := strconv.ParseBool(os.Getenv("CRUSH_DISABLE_ANTHROPIC_CACHE")); t {
		return fantasy.ProviderOptions{}
	}
	return fantasy.ProviderOptions{
		anthropic.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
		bedrock.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
		vercel.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
	}
}

// markLastToolForCache puts the cache marker on the last tool of a
// request-local copy. The tool objects are shared across sessions and
// steps, so setting it on them would leave stale markers behind once the
// last tool changes, pushing requests past Anthropic's 4-marker limit.
func markLastToolForCache(tools []fantasy.AgentTool, opts fantasy.ProviderOptions) []fantasy.AgentTool {
	if len(tools) == 0 {
		return tools
	}
	marked := slices.Clone(tools)
	marked[len(marked)-1] = &cacheMarkedTool{AgentTool: tools[len(tools)-1], opts: opts}
	return marked
}

type cacheMarkedTool struct {
	fantasy.AgentTool
	opts fantasy.ProviderOptions
}

func (t *cacheMarkedTool) ProviderOptions() fantasy.ProviderOptions {
	return t.opts
}

func (t *cacheMarkedTool) SetProviderOptions(opts fantasy.ProviderOptions) {
	t.opts = opts
}

// sessionCacheKey is the opaque routing key shared by affinity headers and
// provider-native prompt-cache controls.
func sessionCacheKey(sessionID string) string {
	return session.HashID(sessionID)
}

// sessionHeaders returns the HTTP headers we use for cache affinity on
// every LLM request for a given session: x-session-id and
// x-session-affinity always, plus the provider's session_affinity_header
// when it names one, so a gateway that routes on its own header (LiteLLM,
// OpenCode) pins the session too.
//
// We use the session hash instead of the raw UUID so the header value is
// deterministic and opaque. Every header carries the same hash.
func sessionHeaders(sessionID, affinityHeader string) map[string]string {
	hash := sessionCacheKey(sessionID)
	headers := map[string]string{
		"x-session-id":       hash,
		"x-session-affinity": hash,
	}
	if affinityHeader != "" {
		headers[affinityHeader] = hash
	}
	return headers
}

// hideAttachmentSecrets returns attachments with the secrets in the text
// ones hidden, leaving the caller's slice alone.
func hideAttachmentSecrets(ctx context.Context, attachments []message.Attachment) []message.Attachment {
	out := slices.Clone(attachments)
	for i, a := range out {
		if a.IsText() {
			out[i].Content = []byte(redact.Secrets(ctx, string(a.Content)))
		}
	}
	return out
}

func (a *sessionAgent) createUserMessage(ctx context.Context, call SessionAgentCall, modelContext string) (message.Message, error) {
	if call.Report != nil {
		return a.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
			Role:  message.User,
			Parts: []message.ContentPart{*call.Report},
		})
	}
	parts := []message.ContentPart{message.TextContent{Text: call.modelPrompt(), Hidden: call.HiddenUserMessage, Context: modelContext}}
	var attachmentParts []message.ContentPart
	for _, attachment := range call.Attachments {
		attachmentParts = append(attachmentParts, message.BinaryContent{Path: attachment.FilePath, MIMEType: attachment.MimeType, Data: attachment.Content})
	}
	parts = append(parts, attachmentParts...)
	msg, err := a.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
		Role:  message.User,
		Parts: parts,
	})
	if err != nil {
		return message.Message{}, fmt.Errorf("failed to create user message: %w", err)
	}
	return msg, nil
}

// todoReminder returns the system reminder that nudges the main agent
// toward the todos tool. It is nil once the session has todos, since the
// reminder would then be false, and for sub-agents, which have no list.
func (a *sessionAgent) todoReminder(todos []session.Todo) []fantasy.Message {
	if a.isSubAgent || len(todos) > 0 {
		return nil
	}
	return []fantasy.Message{fantasy.NewUserMessage(
		fmt.Sprintf(
			"<system_reminder>%s</system_reminder>",
			`This is a reminder that your todo list is currently empty. DO NOT mention this to the user explicitly because they are already aware.
If you are working on tasks that would benefit from a todo list please use the "todos" tool to create one.
If not, please feel free to ignore. Again do not mention this message to the user.`,
		),
	)}
}

// mcpInstructions renders the per-server MCP instructions block appended to
// the system prompt. Servers are visited in name order because map order is
// random per call, and any change to the system prompt busts the provider's
// prompt cache.
func mcpInstructions(byServer map[string]string) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(byServer)) {
		if s := byServer[name]; s != "" {
			b.WriteString(s)
			b.WriteString("\n\n")
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "\n\n<mcp-instructions>\n" + b.String() + "\n</mcp-instructions>"
}

func (a *sessionAgent) preparePrompt(msgs []message.Message, supportsImages, supportsAudio bool, attachments ...message.Attachment) ([]fantasy.Message, []fantasy.FilePart) {
	var history []fantasy.Message
	// Pair each tool result with a tool call of the same id: the k-th
	// stored result for an id answers the k-th stored call for that id.
	// Pairing runs over the stored messages BEFORE error-finished
	// assistants are stripped below, so the synthetic error result that
	// closed a dead call keeps its dead owner instead of riding along
	// with a later turn that reused the id. Pairing by sequence rather
	// than by adjacency tolerates concurrent session writes, which can
	// store a result before (or far after) the assistant that called it.
	callsByID := make(map[string][]string) // call id -> IDs of the assistant messages that made the call
	resultsByID := make(map[string][]fantasy.MessagePart)
	for _, m := range msgs {
		switch m.Role {
		case message.Assistant:
			for _, tc := range m.ToolCalls() {
				callsByID[tc.ID] = append(callsByID[tc.ID], m.ID)
			}
		case message.Tool:
			for _, aiMsg := range m.ToAIMessage() {
				for _, part := range aiMsg.Content {
					tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
					if !ok {
						// Tool-role ToAIMessage only emits ToolResultParts today;
						// log so unexpected parts do not vanish silently.
						slog.Warn(
							"Dropping unexpected non-tool-result part from tool message",
							"part_type", fmt.Sprintf("%T", part),
						)
						continue
					}
					resultsByID[tr.ToolCallID] = append(resultsByID[tr.ToolCallID], part)
				}
			}
		}
	}
	// resultsAt[msgID][id] holds the results paired with the calls of
	// that assistant message, in pairing order.
	resultsAt := make(map[string]map[string][]fantasy.MessagePart)
	for id, results := range resultsByID {
		calls := callsByID[id]
		if len(calls) == 0 {
			slog.Warn(
				"Dropping orphaned tool result with no matching tool call",
				"tool_call_id", id,
			)
			continue
		}
		if len(results) > len(calls) {
			slog.Warn(
				"Dropping extra tool results beyond the calls they could answer",
				"tool_call_id", id,
				"extra", len(results)-len(calls),
			)
		}
		if len(calls) == 1 && len(results) > 1 {
			// A call can acquire a premature interrupted result and then its real
			// output. Keep the real output; if both are errors, prefer the later
			// one because it describes the actual tool failure.
			kept := results[0]
			for _, candidate := range results[1:] {
				keptResult, keptOK := fantasy.AsMessagePart[fantasy.ToolResultPart](kept)
				_, candidateOK := fantasy.AsMessagePart[fantasy.ToolResultPart](candidate)
				if keptOK && candidateOK {
					_, keptIsError := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](keptResult.Output)
					if keptIsError {
						kept = candidate
					}
				}
			}
			results = []fantasy.MessagePart{kept}
		}
		for k, part := range results[:min(len(results), len(calls))] {
			owner := calls[k]
			if resultsAt[owner] == nil {
				resultsAt[owner] = make(map[string][]fantasy.MessagePart)
			}
			resultsAt[owner][id] = append(resultsAt[owner][id], part)
		}
	}

	// Error-finished assistant messages (provider errors, rate limits,
	// safety refusals) stay in the database and render as error banners
	// in the UI, but are withheld from the prompt: the partial content
	// and failure details are deployment noise that would only distract
	// the model. Their tool calls never ran; the synthetic error results
	// that closed those calls paired with them above and drop out here.
	filtered := make([]message.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == message.Assistant && m.IsErrorLike() {
			delete(resultsAt, m.ID)
			continue
		}
		filtered = append(filtered, m)
	}
	msgs = filtered

	// Emit the history. Tool results are re-emitted right after the
	// assistant message that requested them instead of at their stored
	// position: LLM APIs require every tool call to be followed by its
	// results before any other message, and strict-adjacency providers
	// (e.g. Kimi, DeepSeek) reject the request otherwise, permanently
	// locking the session.
	for _, m := range msgs {
		if len(m.Parts) == 0 {
			continue
		}
		// Assistant message without content or tool calls (cancelled before it returned anything).
		if m.Role == message.Assistant && len(m.ToolCalls()) == 0 && m.Content().Text == "" && m.ReasoningContent().String() == "" {
			continue
		}
		// Turn notices are already embedded in the user prompt. Manual
		// skill activations carry their own replayable system context.
		if m.Role == message.System {
			if xml := m.Content().Context; strings.HasPrefix(xml, "<loaded_skills>") {
				history = append(history, fantasy.NewSystemMessage(xml))
			}
			continue
		}
		if m.Role == message.Tool {
			continue
		}
		aiMsgs := m.ToAIMessage()
		if !supportsImages {
			for i := range aiMsgs {
				if aiMsgs[i].Role == fantasy.MessageRoleUser {
					aiMsgs[i].Content = filterFileParts(aiMsgs[i].Content)
				}
			}
		}
		history = append(history, aiMsgs...)

		if m.Role == message.Assistant && len(m.ToolCalls()) > 0 {
			history = append(history, toolResultsForCalls(m, resultsAt[m.ID]))
		}
	}
	var files []fantasy.FilePart
	for _, attachment := range attachments {
		if attachment.IsText() {
			continue
		}
		if attachment.IsAudio() {
			if !supportsAudio {
				continue
			}
		} else if !supportsImages {
			continue
		}
		files = append(files, fantasy.FilePart{
			Filename:  attachment.FileName,
			Data:      attachment.Content,
			MediaType: attachment.MimeType,
		})
	}

	// Rename only after pairing, when each result immediately follows its call.
	history = uniqueMessageToolCallIDs(history)
	return injectMidConversationSkills(history), files
}

// sessionContext returns what a front end set for the session (see
// [config.RuntimeOverrides.SessionContext]).
func (a *sessionAgent) sessionContext(sessionID string) (config.SessionContext, bool) {
	if a.cfg == nil {
		return config.SessionContext{}, false
	}
	return a.cfg.SessionContextOf(sessionID)
}

// withSessionPrompt applies the instructions a front end set for a session
// to the agent's system prompt.
func withSessionPrompt(systemPrompt string, sc config.SessionContext) string {
	switch {
	case sc.ReplaceSystemPrompt:
		return sc.SystemPrompt
	case sc.SystemPrompt != "":
		return systemPrompt + "\n\n" + sc.SystemPrompt
	}
	return systemPrompt
}

// foreignMCPServers names the MCP servers a front end added only for
// sessions other than sessionID (see [config.RuntimeOverrides.SessionMCP]).
func (a *sessionAgent) foreignMCPServers(sessionID string) map[string]bool {
	if a.cfg == nil {
		return nil
	}
	var foreign map[string]bool
	for name, m := range a.cfg.Overrides().SessionMCP {
		if slices.Contains(m.Sessions, sessionID) {
			continue
		}
		if foreign == nil {
			foreign = make(map[string]bool)
		}
		foreign[name] = true
	}
	return foreign
}

// withoutMCPServers drops the tools of the given MCP servers from
// toolList, which it may reorder in place.
func withoutMCPServers(toolList []fantasy.AgentTool, servers map[string]bool) []fantasy.AgentTool {
	if len(servers) == 0 {
		return toolList
	}
	return slices.DeleteFunc(toolList, func(t fantasy.AgentTool) bool {
		if h, ok := t.(*hookedTool); ok {
			t = h.inner
		}
		m, ok := t.(interface{ MCP() string })
		return ok && servers[m.MCP()]
	})
}

// filterDisabledMCPTools removes tools from MCP servers disabled via the
// "Toggle MCPs" dialog. The override set is repository-scoped and shared
// by every session in the repository, including subagent sessions.
// Connections are left untouched; only the tool list changes.
func (a *sessionAgent) filterDisabledMCPTools(ctx context.Context, toolList []fantasy.AgentTool) []fantasy.AgentTool {
	disabledServers, err := a.sessions.MCPDisabledServers(ctx)
	if err != nil {
		slog.Error("Failed to list disabled MCP servers", "error", err)
		return toolList
	}
	if len(disabledServers) == 0 {
		return toolList
	}
	disabled := make(map[string]struct{}, len(disabledServers))
	for _, name := range disabledServers {
		disabled[name] = struct{}{}
	}
	filtered := make([]fantasy.AgentTool, 0, len(toolList))
	for _, t := range toolList {
		if mcpTool, ok := t.(*tools.Tool); ok {
			if _, off := disabled[mcpTool.MCP()]; off {
				continue
			}
		}
		filtered = append(filtered, t)
	}
	return filtered
}

// filterFileParts removes fantasy.FilePart entries from a slice of message
// parts. Used to strip image attachments from historical user messages when
// the current model does not support them.
func filterFileParts(parts []fantasy.MessagePart) []fantasy.MessagePart {
	filtered := make([]fantasy.MessagePart, 0, len(parts))
	for _, part := range parts {
		if _, ok := fantasy.AsMessagePart[fantasy.FilePart](part); ok {
			continue
		}
		filtered = append(filtered, part)
	}
	return filtered
}

// hasUserTextMessage reports whether any user message in msgs contains
// text content (as opposed to only shell commands or other non-text parts).
func hasUserTextMessage(msgs []message.Message) bool {
	for _, msg := range msgs {
		if msg.Role != message.User {
			continue
		}
		for _, part := range msg.Parts {
			if tc, ok := part.(message.TextContent); ok && tc.Text != "" {
				return true
			}
		}
	}
	return false
}

// titleProviderOptions returns the provider_options the user configured for
// model, so a title call honors them (e.g. turning thinking off) without
// picking up the reasoning settings a normal run adds. Nil when the agent
// has no config store.
func (a *sessionAgent) titleProviderOptions(model Model) fantasy.ProviderOptions {
	if a.cfg == nil {
		return nil
	}
	cfg := a.cfg.Config()
	if cfg == nil {
		return nil
	}
	providerCfg, _ := cfg.Providers.Get(model.ModelCfg.Provider)
	return userProviderOptions(model, providerCfg)
}

// GenerateTitle generates a session title based on the initial prompt.
func (a *sessionAgent) GenerateTitle(ctx context.Context, sessionID string, userPrompt string) {
	ctx, endTitle := a.titles.begin(ctx)
	defer endTitle()
	a.generateTitle(ctx, sessionID, userPrompt)
}

// generateTitle is GenerateTitle without tracking, for callers that
// register with a.titles themselves.
func (a *sessionAgent) generateTitle(ctx context.Context, sessionID string, userPrompt string) {
	if userPrompt == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, titleTimeout)
	defer cancel()

	// A title the user chose stays, also when they set it while this runs.
	userTitle := func(ctx context.Context) (string, bool) {
		sess, err := a.sessions.Get(ctx, sessionID)
		return sess.Title, err == nil && !a.titles.mayReplace(sess)
	}
	if _, chosen := userTitle(ctx); chosen {
		return
	}

	// Ensure the session always gets a title even if every path below
	// fails or the context is cancelled before we finish.
	var titleSaved bool
	defer func() {
		if !titleSaved {
			// WithoutCancel also drops the title timeout's deadline.
			fallbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if _, chosen := userTitle(fallbackCtx); chosen {
				return
			}
			if _, err := a.sessions.Rename(fallbackCtx, sessionID, DefaultSessionName); err != nil {
				slog.Error("Failed to save fallback session title", "error", err)
			}
		}
	}()

	models := a.modelsFor(sessionID)
	smallModel, largeModel := models.Small, models.Large
	// The prefix of whichever model is being tried.
	var systemPromptPrefix string
	titlePrompt := promptOrBuiltin(a.prompts, "title")

	newAgent := func(m fantasy.LanguageModel, p string, tok int64) fantasy.Agent {
		return fantasy.NewAgent(
			m,
			fantasy.WithSystemPrompt(p+"\n /no_think"),
			fantasy.WithMaxOutputTokens(tok),
			fantasy.WithUserAgent(userAgent),
		)
	}

	streamCall := fantasy.AgentStreamCall{
		Prompt: fmt.Sprintf("Generate a concise title for the following content:\n\n%s\n <think>\n\n</think>", userPrompt),
		PrepareStep: func(callCtx context.Context, opts fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = opts.Messages
			if systemPromptPrefix != "" {
				prepared.Messages = append([]fantasy.Message{
					fantasy.NewSystemMessage(systemPromptPrefix),
				}, prepared.Messages...)
			}
			return callCtx, prepared, nil
		},
	}

	type modelAttempt struct {
		name  string
		model Model
	}
	attempts := []modelAttempt{
		{"small", smallModel},
		{"large", largeModel},
	}

	var resp *fantasy.AgentResult
	var err error
	var model Model
	var success bool
	for _, attempt := range attempts {
		tok := int64(40)
		if attempt.model.CatwalkCfg.CanReason() {
			tok = attempt.model.CatwalkCfg.DefaultMaxTokens
		}
		systemPromptPrefix = attempt.model.SystemPromptPrefix
		agent := newAgent(attempt.model.Model, titlePrompt, tok)
		// The small and large models may sit on different providers, so
		// each attempt carries its own provider's session headers and
		// provider options.
		call := streamCall
		call.Headers = sessionHeaders(sessionID, attempt.model.SessionAffinityHeader)
		call.ProviderOptions = a.titleProviderOptions(attempt.model)
		resp, err = agent.Stream(ctx, call)
		if err == nil && resp.Response.FinishReason != fantasy.FinishReasonLength {
			model = attempt.model
			slog.Debug("Generated title with " + attempt.name + " model")
			success = true
			break
		}
		if err != nil {
			slog.Error("Error generating title with "+attempt.name+" model; trying next", "err", err)
		} else {
			slog.Error("Title generation hit token limit with " + attempt.name + " model; trying next")
		}
	}
	if !success {
		// The deferred fallback will save the default session name.
		return
	}

	// Clean up title.
	var title string
	title = strings.ReplaceAll(resp.Response.Content.Text(), "\n", " ")

	// Remove thinking tags if present.
	title = thinkTagRegex.ReplaceAllString(title, "")
	title = orphanThinkTagRegex.ReplaceAllString(title, "")

	title = strings.TrimSpace(title)
	if title == "" {
		// LLM returned empty content. Use the prompt itself as a
		// fallback title, truncated to 50 chars, before resorting to
		// the generic default.
		fallback := strings.ReplaceAll(userPrompt, "\n", " ")
		fallback = strings.TrimSpace(fallback)
		if len(fallback) > 50 {
			fallback = ansi.Truncate(fallback, 50, "…")
		}
		title = cmp.Or(fallback, DefaultSessionName)
	}

	// Calculate usage and cost.
	var overrideCost *float64
	for _, step := range resp.Steps {
		stepCost := a.openrouterCost(step.ProviderMetadata)
		if stepCost != nil {
			newCost := *stepCost
			if overrideCost != nil {
				newCost += *overrideCost
			}
			overrideCost = &newCost
		}
	}
	if hyperCost := a.hyperStepsCost(model, resp.Steps); hyperCost != nil {
		overrideCost = hyperCost
	}

	cost := usageCost(model.CatwalkCfg.Pricing, resp.TotalUsage)

	// Use override cost if available (e.g., from OpenRouter or Hyper Prism).
	if overrideCost != nil {
		cost = *overrideCost
	}

	// Skip cost accumulation
	if model.FlatRate {
		cost = 0
	}

	promptTokens := contextTokens(resp.TotalUsage)
	completionTokens := resp.TotalUsage.OutputTokens

	if chosenTitle, chosen := userTitle(ctx); chosen {
		title = chosenTitle
	} else {
		a.titles.generated.Store(sessionID, title)
	}

	// Atomically update only title and usage fields to avoid overriding other
	// concurrent session updates.
	saveErr := a.sessions.UpdateTitleAndUsage(ctx, sessionID, title, promptTokens, completionTokens, cost)
	if saveErr != nil {
		slog.Error("Failed to save session title and usage", "error", saveErr)
		return
	}
	titleSaved = true
}

func (a *sessionAgent) openrouterCost(metadata fantasy.ProviderMetadata) *float64 {
	openrouterMetadata, ok := metadata[openrouter.Name]
	if !ok {
		return nil
	}

	opts, ok := openrouterMetadata.(*openrouter.ProviderMetadata)
	if !ok {
		return nil
	}
	return &opts.Usage.Cost
}

// prismModel describes the model that actually served a turn, as reported
// by the Hyper Prism model router headers. The zero value means the turn
// was not routed through a Prism model.
type prismModel struct {
	ID         string
	Name       string
	EffortID   string
	EffortName string
}

// setPrismModel copies the routed model and reasoning effort reported by
// the Prism headers onto the message.
func setPrismModel(msg *message.Message, prism prismModel) {
	msg.PrismModelID = prism.ID
	msg.PrismModelName = prism.Name
	msg.PrismModelEffortID = prism.EffortID
	msg.PrismModelEffortName = prism.EffortName
}

// extractPrismModel returns the ID, name, and reasoning effort of the model
// that actually served the turn, as reported by the Hyper Prism model
// router headers, or zero values when the turn was not routed through a
// Prism model. The effort fields are empty whenever the router did not
// report them, even when the model ID and name are present.
func extractPrismModel(metadata fantasy.ProviderMetadata) prismModel {
	openaiMeta, ok := metadata[openai.Name]
	if !ok {
		return prismModel{}
	}
	pm, ok := openaiMeta.(*openai.ProviderMetadata)
	if !ok {
		return prismModel{}
	}
	var prism prismModel
	_ = pm.ExtraField(hyper.PrismModelIDField, &prism.ID)
	_ = pm.ExtraField(hyper.PrismModelNameField, &prism.Name)
	_ = pm.ExtraField(hyper.PrismModelEffortIDField, &prism.EffortID)
	_ = pm.ExtraField(hyper.PrismModelEffortNameField, &prism.EffortName)
	return prism
}

// modelDisplayName resolves the display name of a model from the
// current config, falling back to the model ID when no entry exists or
// the entry has no name. The result is persisted on assistant messages
// so the UI keeps showing a meaningful name after the model is renamed
// or removed from the config.
func (a *sessionAgent) modelDisplayName(model config.SelectedModel) string {
	if a.cfg != nil {
		if cfg := a.cfg.Config(); cfg != nil {
			if m := cfg.GetModel(model.Provider, model.Model); m != nil && m.Name != "" {
				return m.Name
			}
		}
	}
	return model.Model
}

func (a *sessionAgent) modelForStepCost(model Model, metadata fantasy.ProviderMetadata) Model {
	if model.ModelCfg.Provider != hyper.Name || a.cfg == nil {
		return model
	}
	routedModelID := extractPrismModel(metadata).ID
	if routedModelID == "" {
		return model
	}
	cfg := a.cfg.Config()
	if cfg == nil {
		return model
	}
	routedModel := cfg.GetModel(hyper.Name, routedModelID)
	if routedModel == nil {
		return model
	}
	model.CatwalkCfg = *routedModel
	return model
}

func (a *sessionAgent) hyperStepsCost(model Model, steps []fantasy.StepResult) *float64 {
	if model.ModelCfg.Provider != hyper.Name || len(steps) == 0 {
		return nil
	}
	var cost float64
	for _, step := range steps {
		pricingModel := a.modelForStepCost(model, step.ProviderMetadata)
		cost += usageCost(pricingModel.CatwalkCfg.Pricing, step.Usage)
	}
	return &cost
}

// extractPrismSavings returns the hypercredit and dollar savings from
// routing the turn through the Hyper Prism model router, as reported by
// its savings trailers, or nil when not reported or malformed.
func extractPrismSavings(metadata fantasy.ProviderMetadata) (hypercredits, dollars *float64) {
	openaiMeta, ok := metadata[openai.Name]
	if !ok {
		return nil, nil
	}
	pm, ok := openaiMeta.(*openai.ProviderMetadata)
	if !ok {
		return nil, nil
	}
	return extraFieldFloat(pm, hyper.PrismHypercreditSavingsField), extraFieldFloat(pm, hyper.PrismDollarSavingsField)
}

func extraFieldFloat(pm *openai.ProviderMetadata, key string) *float64 {
	var value string
	if !pm.ExtraField(key, &value) {
		return nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		slog.Warn("Could not parse Prism savings", "key", key, "value", value, "error", err)
		return nil
	}
	return &parsed
}

func usageCost(pricing catwalk.Pricing, usage fantasy.Usage) float64 {
	return pricing.CacheCreate/1e6*float64(usage.CacheCreationTokens) +
		pricing.CacheHit/1e6*float64(usage.CacheReadTokens) +
		pricing.Input/1e6*float64(usage.InputTokens) +
		pricing.Output/1e6*float64(usage.OutputTokens)
}

func measuredMessageUsage(usage fantasy.Usage, cost float64) *message.Usage {
	return &message.Usage{
		InputTokens:         usage.InputTokens,
		OutputTokens:        usage.OutputTokens,
		ReasoningTokens:     usage.ReasoningTokens,
		CacheCreationTokens: usage.CacheCreationTokens,
		CacheReadTokens:     usage.CacheReadTokens,
		Cost:                cost,
	}
}

func newMainModelUsage(model Model, usage fantasy.Usage, cost float64) map[string]*session.ModelUsage {
	if usageIsZero(usage) {
		return nil
	}
	now := time.Now().Unix()
	key := session.ModelUsageKey(session.ModelUsageRoleMain, model.ModelCfg.Provider, model.ModelCfg.Model)
	return map[string]*session.ModelUsage{key: {
		Provider:            model.ModelCfg.Provider,
		Model:               model.ModelCfg.Model,
		Role:                session.ModelUsageRoleMain,
		InputTokens:         usage.InputTokens,
		OutputTokens:        usage.OutputTokens,
		CacheCreationTokens: usage.CacheCreationTokens,
		CacheReadTokens:     usage.CacheReadTokens,
		ReasoningTokens:     usage.ReasoningTokens,
		Cost:                cost,
		FirstUsed:           now,
		LastUsed:            now,
	}}
}

func (a *sessionAgent) updateSessionUsage(model Model, sess *session.Session, usage fantasy.Usage, overrideCost *float64, estimated bool) float64 {
	// Only stamp the estimated flag when the call carries real
	// data; zero-usage updates (e.g. provider stream truncation
	// followed by a separate corrective call) must not flip the
	// session's marker on or off.
	if !usageIsZero(usage) {
		sess.EstimatedUsage = estimated
	}

	cost := usageCost(model.CatwalkCfg.Pricing, usage)

	// Estimated steps don't bill (we made the number up) and
	// they don't emit an eventTokensUsed event - downstream
	// listeners would otherwise see a spike from a guess.
	if !estimated {
		a.eventTokensUsed(sess.ID, model, usage, cost)
	}

	if estimated {
		cost = 0
	} else {
		// Use override cost if available (e.g., from OpenRouter).
		if overrideCost != nil {
			cost = *overrideCost
		}

		// Skip cost accumulation
		if model.FlatRate {
			cost = 0
		}
	}

	sess.Cost += cost
	updateSessionTokenCounters(sess, usage)

	return cost
}

// contextTokens returns the size of the prompt the provider processed for
// a step. Providers with prompt caching (Anthropic, Bedrock, Vercel) report
// the prompt as three disjoint buckets: tokens served from cache, tokens
// newly written to the cache, and the uncached remainder. All three occupy
// the context window, so all three count. Providers without cache writes
// leave CacheCreationTokens at zero, and the OpenAI-style providers already
// subtract cached tokens from InputTokens, so nothing is counted twice.
func contextTokens(usage fantasy.Usage) int64 {
	return usage.InputTokens + usage.CacheReadTokens + usage.CacheCreationTokens
}

func updateSessionTokenCounters(session *session.Session, usage fantasy.Usage) {
	if usage.OutputTokens != 0 {
		session.CompletionTokens = usage.OutputTokens
	}
	if promptTokens := contextTokens(usage); promptTokens != 0 {
		session.PromptTokens = promptTokens
	}
}

func (a *sessionAgent) Cancel(sessionID string) {
	// Serialize against the dispatch handoff in Run so the accepted ->
	// (cancel-on-entry | queued | active) transition is atomic against
	// this cancel. Every cancel observes at least one of: an active
	// request, an accepted run (recorded as a pending cancel), or a
	// queue entry it then clears. If none of those hold, an idle Escape
	// is a true no-op and must not poison the next prompt.
	mu := a.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()

	// Cancel regular requests. Don't use Take() here - we need the entry to
	// remain in activeRequests so IsBusy() returns true until the goroutine
	// fully completes (including error handling that may access the DB).
	// nextCall removes the entry.
	if ac, ok := a.activeRequests.Get(sessionID); ok && ac != nil {
		slog.Debug("Request cancellation initiated", "session_id", sessionID)
		ac.cancel()
	}

	// Record a pending cancel only when a dispatched-but-not-yet-active
	// run exists. This catches runs still in the goroutine scheduler or
	// about to enter Run's busy-queue branch, while leaving an idle
	// session untouched. Active and accepted are not mutually exclusive:
	// when a run is active and a follow-up has been accepted, both the
	// cancel above and this pending record fire.
	//
	// Raise the session's cancel mark to the latest accept sequence
	// assigned so far. Every prompt currently accepted-but-not-yet-
	// active has a sequence at or below that value, so one cancel covers
	// all of them; a prompt accepted after this cancel gets a strictly
	// higher sequence and is never poisoned. Using max keeps repeated
	// cancels idempotent while the same prompts are in flight and lets a
	// later cancel extend coverage to prompts accepted since.
	a.acceptedMu.Lock()
	count, ok := a.acceptedRuns.Get(sessionID)
	mark := a.acceptSeqGen
	a.acceptedMu.Unlock()
	if ok && count > 0 {
		slog.Debug("Recording cancel mark for accepted runs", "session_id", sessionID, "count", count, "mark", mark)
		existing, _ := a.cancelMark.Get(sessionID)
		a.cancelMark.Set(sessionID, max(existing, mark))
	}

	if a.QueuedPrompts(sessionID) > 0 {
		slog.Debug("Clearing queued prompts", "session_id", sessionID)
		a.clearQueueAndNotify(sessionID)
	}
}

func (a *sessionAgent) ClearQueue(sessionID string) {
	mu := a.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	if a.QueuedPrompts(sessionID) > 0 {
		slog.Debug("Clearing queued prompts", "session_id", sessionID)
		a.clearQueueAndNotify(sessionID)
	}
}

// AddNote keeps text for the session's next prompt, which the agent reads
// with it. Nothing runs and nothing is shown in the chat.
func (a *sessionAgent) AddNote(sessionID, text string) {
	if text == "" {
		return
	}
	existing, _ := a.notes.Get(sessionID)
	a.notes.Set(sessionID, append(existing, text))
}

// takeNotes returns and forgets the session's notes, for the prompt about to run.
func (a *sessionAgent) takeNotes(sessionID string) []string {
	notes, _ := a.notes.Get(sessionID)
	a.notes.Del(sessionID)
	return notes
}

// CancelAll cancels every run and waits, up to 5s in total, for the runs
// and any in-flight title generation to finish writing.
func (a *sessionAgent) CancelAll() {
	deadline := time.Now().Add(5 * time.Second)
	if a.IsBusy() {
		// Cancelled runs unwind in milliseconds; poll finely so quit is quick.
		// Cancel each time, as a report that arrives meanwhile starts a turn.
		for a.IsBusy() {
			for sessionID := range a.activeRequests.Seq2() {
				a.Cancel(sessionID)
			}
			for sessionID := range a.acceptedRuns.Seq2() {
				a.Cancel(sessionID)
			}
			if time.Now().After(deadline) {
				slog.Warn("Gave up waiting for agent runs to cancel; their final state may not be recorded")
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	a.titles.shutdown() // Don't wait on the model; stopped titles save a fallback.
	if !a.titles.wait(time.Until(deadline)) {
		slog.Warn("Gave up waiting for session title generation to finish")
	}
	if a.pendingPreviews != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for sessionID := range a.pendingPreviews.Seq2() {
			a.discardPendingPreview(cleanupCtx, sessionID)
		}
	}
}

// IsBusy reports whether any session has an active or accepted run.
func (a *sessionAgent) IsBusy() bool {
	for ac := range a.activeRequests.Seq() {
		if ac != nil {
			return true
		}
	}
	return a.acceptedRuns.Len() > 0
}

// HasActiveTurn ignores accepts so Run, holding its own, doesn't queue behind itself.
func (a *sessionAgent) HasActiveTurn(sessionID string) bool {
	_, busy := a.activeRequests.Get(sessionID)
	return busy
}

// HasPendingWork reports whether sessionID has an active or accepted run.
func (a *sessionAgent) HasPendingWork(sessionID string) bool {
	return a.HasActiveTurn(sessionID) || a.hasAccepted(sessionID)
}

func (a *sessionAgent) hasAccepted(sessionID string) bool {
	accepted, _ := a.acceptedRuns.Get(sessionID)
	return accepted > 0
}

func (a *sessionAgent) QueuedPrompts(sessionID string) int {
	l, ok := a.messageQueue.Get(sessionID)
	if !ok {
		return 0
	}
	return len(l)
}

// QueuedPromptsList returns the queued prompts a user sees. Hidden
// continuations are left out, as they are in the transcript, though
// QueuedPrompts still counts them.
func (a *sessionAgent) QueuedPromptsList(sessionID string) []string {
	return a.messageQueue.Prompts(sessionID)
}

func (a *sessionAgent) SetTools(tools []fantasy.AgentTool) {
	a.tools.SetSlice(tools)
}

func (a *sessionAgent) SetSystemPrompt(systemPrompt string) {
	a.systemPrompt.Set(systemPrompt)
}

func (a *sessionAgent) Model() Model {
	return a.models().Large
}

// convertToToolResult converts a fantasy tool result to a message tool result.
func (a *sessionAgent) convertToToolResult(result fantasy.ToolResultContent) message.ToolResult {
	baseResult := message.ToolResult{
		ToolCallID: result.ToolCallID,
		Name:       result.ToolName,
		Metadata:   result.ClientMetadata,
	}
	var metadata struct {
		Outcome message.ToolResultOutcome `json:"outcome"`
	}
	_ = json.Unmarshal([]byte(result.ClientMetadata), &metadata)
	baseResult.Outcome = metadata.Outcome

	switch result.Result.GetType() {
	case fantasy.ToolResultContentTypeText:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Result); ok {
			baseResult.Content = r.Text
		}
	case fantasy.ToolResultContentTypeError:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](result.Result); ok {
			baseResult.Content = r.Error.Error()
			baseResult.IsError = true
		}
	case fantasy.ToolResultContentTypeMedia:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](result.Result); ok {
			switch {
			case r.Data == "":
				slog.Warn("Tool returned media with no data, storing a note instead",
					"tool", result.ToolName, "tool_call_id", result.ToolCallID)
				baseResult.Content = emptyMediaText(r.Text)
			case !stringext.IsValidBase64(r.Data):
				slog.Warn(
					"Tool returned media with invalid base64 data, discarding image",
					"tool", result.ToolName,
					"tool_call_id", result.ToolCallID,
				)
				baseResult.Content = "Tool returned image data with invalid encoding"
				baseResult.IsError = true
			default:
				content := r.Text
				if content == "" {
					content = fmt.Sprintf("Loaded %s content", r.MediaType)
				}
				baseResult.Content = content
				baseResult.Data = r.Data
				baseResult.MIMEType = r.MediaType
			}
		}
	}

	return baseResult
}

// MaxImagePayloadBytes caps the total base64-encoded image data we put
// on the wire in a single request.
//
// Anthropic enforces a hard 32 MB limit on the v1/messages request body
// at the Cloudflare edge layer; the API returns 413 request_too_large
// and the body never reaches their servers. Once a session accumulates
// enough image tool results (a long research session, a tax-form
// processing run, a multi-hour playtest with screenshots), every turn
// replays the bloated history and the session is permanently wedged.
//
// We can't trim what's already in the SQLite session store without
// rewriting user-visible history, but we *can* rewrite tool results
// at request-build time. Older images are usually less relevant -- the
// model has had subsequent turns to extract whatever information it
// needed -- so a ring-buffer-style eviction of the oldest image bytes
// is the cheapest correct fix.
//
// 24 MB base64 ≈ 18 MB raw image bytes, leaving ~8 MB for system
// prompts, tool definitions, and conversation text. The eager
// input-side WebP re-encoding in tools.prepareImageForModel makes
// individual images much smaller (5-10x for PDF page screenshots), so
// in practice eviction only fires on already-bloated sessions
// recorded before the eager-recompress change shipped.
const MaxImagePayloadBytes = 24 * 1024 * 1024

// evictOldImagesToFitPayloadBudget walks messages oldest-to-newest and,
// if the total base64-encoded image payload exceeds
// MaxImagePayloadBytes, replaces the oldest tool-result images with
// text placeholders until the payload is back under ~80% of budget.
//
// Eviction is transparent at the request-build level: the session
// store keeps the original image bytes intact for replay and UI
// inspection. Only the message list handed to the provider is
// rewritten, and only for this one request -- the next turn re-runs
// the same eviction logic against the same store.
//
// We evict to 80% of budget rather than just under 100% so that the
// next few turns of normal image activity don't immediately trigger
// another eviction. Each eviction round invalidates the provider's
// prompt cache at the eviction boundary (Anthropic's prefix cache
// breaks on the first divergent token); amortizing that cost across
// several turns is well worth a few MB of headroom.
//
// Placeholder text preserves the tool_call_id linkage (provider
// requires it to match the assistant's tool_use block) and notes the
// original mime/size, so the model can decide whether to ask the user
// to re-share if it actually needs that image again.
//
// Returns the (possibly rewritten) message list and the number of
// images that were evicted (0 if none).
func evictOldImagesToFitPayloadBudget(messages []fantasy.Message) ([]fantasy.Message, int) {
	// Pass 1: enumerate image-bearing tool results in order, summing
	// base64 bytes. We measure len(media.Data) directly because the Data
	// field is already base64-encoded -- that's the wire size we care
	// about for Anthropic's HTTP body cap.
	type imgRef struct {
		msgIdx, partIdx int
		bytes           int
		mediaType       string
	}
	var images []imgRef
	var totalBytes int
	for mi, msg := range messages {
		for pi, part := range msg.Content {
			trp, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
			if !ok {
				continue
			}
			media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](trp.Output)
			if !ok {
				continue
			}
			sz := len(media.Data)
			images = append(images, imgRef{
				msgIdx: mi, partIdx: pi,
				bytes:     sz,
				mediaType: media.MediaType,
			})
			totalBytes += sz
		}
	}
	if totalBytes <= MaxImagePayloadBytes {
		return messages, 0
	}

	// Pass 2: evict oldest until under 80% of budget.
	targetBytes := MaxImagePayloadBytes * 4 / 5

	// Shallow-copy the message slice; deep-copy a message's Content only
	// when we're about to mutate it. This keeps unmodified messages
	// shared with the caller's slice and minimizes garbage.
	out := make([]fantasy.Message, len(messages))
	copy(out, messages)
	copiedMsg := make(map[int]struct{})

	evicted := 0
	for _, img := range images {
		if totalBytes <= targetBytes {
			break
		}
		if _, ok := copiedMsg[img.msgIdx]; !ok {
			content := make([]fantasy.MessagePart, len(out[img.msgIdx].Content))
			copy(content, out[img.msgIdx].Content)
			out[img.msgIdx].Content = content
			copiedMsg[img.msgIdx] = struct{}{}
		}
		old, _ := fantasy.AsMessagePart[fantasy.ToolResultPart](out[img.msgIdx].Content[img.partIdx])
		out[img.msgIdx].Content[img.partIdx] = fantasy.ToolResultPart{
			ToolCallID: old.ToolCallID,
			Output: fantasy.ToolResultOutputContentText{
				Text: fmt.Sprintf(
					"[image evicted from this request to fit Anthropic's 32 MB cap; "+
						"was %s, ~%d bytes base64. The model viewed this image earlier in "+
						"the conversation; ask the user to re-share if it's needed again.]",
					img.mediaType, img.bytes,
				),
			},
			ProviderOptions: old.ProviderOptions,
		}
		totalBytes -= img.bytes
		evicted++
	}
	return out, evicted
}

// workaroundProviderMediaLimitations converts media content in tool results to
// user messages for providers that don't natively support images in tool results.
//
// Problem: OpenAI, Google, OpenRouter, and other OpenAI-compatible providers
// don't support sending images/media in tool result messages - they only accept
// text in tool results. However, they DO support images in user messages.
//
// If we send media in tool results to these providers, the API returns an error.
//
// Solution: For these providers, we:
//  1. Replace the media in the tool result with a text placeholder
//  2. Inject a user message with the image as a file attachment
//  3. This maintains the tool execution flow while working around API limitations
//
// The synthetic user messages are emitted after the contiguous run of tool
// messages ends, never between two tool messages: chat-completions
// validators (OpenAI's own, and stricter OpenAI-compatible backends such as
// Moonshot/Kimi) require every tool message answering an assistant's
// tool_calls to immediately follow that assistant message, so a user
// message interleaved in the run invalidates every tool result after it.
//
// Anthropic and Bedrock support images natively in tool results, so we skip
// this workaround for them.
//
// Example transformation:
//
//	BEFORE: [tool result: image data]
//	AFTER:  [tool result: "Image loaded - see attached"], [user: image attachment] (after the tool run)
func (a *sessionAgent) workaroundProviderMediaLimitations(messages []fantasy.Message, largeModel Model) []fantasy.Message {
	providerSupportsMedia := largeModel.ModelCfg.Provider == string(catwalk.InferenceProviderAnthropic) ||
		largeModel.ModelCfg.Provider == string(catwalk.InferenceProviderBedrock) ||
		largeModel.ModelCfg.Provider == string(catwalk.InferenceProviderBedrockEurope)

	if providerSupportsMedia {
		return messages
	}

	supportsImages := largeModel.CatwalkCfg.Capabilities.Vision

	convertedMessages := make([]fantasy.Message, 0, len(messages))
	var deferredMediaUsers []fantasy.Message

	for _, msg := range messages {
		if msg.Role != fantasy.MessageRoleTool {
			convertedMessages = append(convertedMessages, deferredMediaUsers...)
			deferredMediaUsers = nil
			convertedMessages = append(convertedMessages, msg)
			continue
		}

		textParts := make([]fantasy.MessagePart, 0, len(msg.Content))
		var mediaFiles []fantasy.FilePart

		for _, part := range msg.Content {
			toolResult, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
			if !ok {
				textParts = append(textParts, part)
				continue
			}

			if media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](toolResult.Output); ok {
				if !supportsImages {
					// Model cannot process images. Replace with a text
					// placeholder and skip creating a synthetic user
					// message with FilePart, which would brick the
					// session on text-only models.
					textParts = append(textParts, fantasy.ToolResultPart{
						ToolCallID: toolResult.ToolCallID,
						Output: fantasy.ToolResultOutputContentText{
							Text: "[Image/media content not supported by this model]",
						},
						ProviderOptions: toolResult.ProviderOptions,
					})
					continue
				}

				decoded, err := base64.StdEncoding.DecodeString(media.Data)
				if err != nil {
					slog.Warn("Failed to decode media data", "error", err)
					textParts = append(textParts, part)
					continue
				}

				mediaFiles = append(mediaFiles, fantasy.FilePart{
					Data:      decoded,
					MediaType: media.MediaType,
					Filename:  fmt.Sprintf("tool-result-%s", toolResult.ToolCallID),
				})

				textParts = append(textParts, fantasy.ToolResultPart{
					ToolCallID: toolResult.ToolCallID,
					Output: fantasy.ToolResultOutputContentText{
						// Keep any note the tool attached to the media
						// (e.g. view's compression narration) visible in
						// the placeholder text; the placeholder alone
						// would silently drop it for non-Anthropic
						// providers.
						Text: mediaLoadedPlaceholder(media.Text),
					},
					ProviderOptions: toolResult.ProviderOptions,
				})
			} else {
				textParts = append(textParts, part)
			}
		}

		convertedMessages = append(convertedMessages, fantasy.Message{
			Role:    fantasy.MessageRoleTool,
			Content: textParts,
		})

		if len(mediaFiles) > 0 {
			deferredMediaUsers = append(deferredMediaUsers, fantasy.NewUserMessage(
				"Here is the media content from the tool result:",
				mediaFiles...,
			))
		}
	}

	convertedMessages = append(convertedMessages, deferredMediaUsers...)
	return convertedMessages
}

// mediaLoadedPlaceholder is the text that stands in for a media tool
// result when the provider needs the image moved into a synthetic user
// message. Any note the tool attached to the media (view's compression
// narration, an MCP server's caption) is appended so it stays visible to
// the model.
func mediaLoadedPlaceholder(note string) string {
	if note == "" {
		return "[Image/media content loaded - see attached file]"
	}
	return "[Image/media content loaded - see attached file]\n\n" + note
}

// publishRetrying tells observers that a failed provider request is about to
// be sent again, so a turn that waits is not mistaken for one that hangs.
func (a *sessionAgent) publishRetrying(call SessionAgentCall, title string, err *fantasy.ProviderError, delay time.Duration) {
	if a.notify == nil {
		return
	}
	reason := defaultFailureTitle
	if err != nil {
		reason = failureTitle(err.Title)
	}
	a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
		SessionID:    call.SessionID,
		SessionTitle: title,
		RunID:        call.RunID,
		Type:         notify.TypeRetrying,
		Progress:     fmt.Sprintf("%s. Retrying in %s.", reason, max(delay.Round(time.Second), time.Second)),
	})
}

func providerRetryLogFields(err *fantasy.ProviderError, delay time.Duration) []any {
	fields := []any{
		"retry_delay", delay.String(),
	}
	if err == nil {
		return fields
	}
	fields = append(fields, "status_code", err.StatusCode)
	if err.Title != "" {
		fields = append(fields, "title", err.Title)
	}
	if err.Message != "" {
		fields = append(fields, "message", err.Message)
	}
	return fields
}

// sanitizeToolInput validates tool call JSON from the provider.
// Malformed input is replaced with an empty object to prevent
// stuck conversations from truncated or malformed model output.
// The second return value indicates whether sanitization occurred.
func sanitizeToolInput(toolName, toolCallID, input string) (string, bool) {
	if !json.Valid([]byte(input)) {
		slog.Warn(
			"Malformed tool call JSON from provider, replacing with empty object",
			"tool", toolName,
			"id", toolCallID,
			"input_len", len(input),
		)
		return "{}", true
	}
	return input, false
}

// storeReasoningMetadata saves the provider data a finished reasoning block
// needs to be replayed on later requests.
func storeReasoningMetadata(msg *message.Message, reasoning fantasy.ReasoningContent) {
	if anthropicData, ok := reasoning.ProviderMetadata[anthropic.Name]; ok {
		if meta, ok := anthropicData.(*anthropic.ReasoningOptionMetadata); ok {
			if meta.Signature != "" {
				msg.AppendReasoningSignature(meta.Signature)
			}
			if meta.RedactedData != "" {
				msg.AppendRedactedReasoning(meta.RedactedData)
			}
		}
	}
	if googleData, ok := reasoning.ProviderMetadata[google.Name]; ok {
		if meta, ok := googleData.(*google.ReasoningMetadata); ok {
			msg.AppendThoughtSignature(meta.Signature, meta.ToolID)
		}
	}
	if openaiData, ok := reasoning.ProviderMetadata[openai.Name]; ok {
		if meta, ok := openaiData.(*openai.ResponsesReasoningMetadata); ok {
			msg.SetReasoningResponsesData(meta)
		}
	}
}

// ErrNoFailedTurn reports a resume request against a session whose last
// turn did not end in an error state — there is nothing to retry.
var ErrNoFailedTurn = errors.New("no failed turn to retry")

// validateResumeTarget checks that the persisted history ends in a
// failed turn, making it a legal resume target. Tool messages at the
// tail are skipped: a turn that errored mid-tool-call leaves synthetic
// error results after the failed assistant message. The check also
// guarantees the history preparePrompt rebuilds for the retry ends in
// a user or tool message, which fantasy requires for a prompt-less
// stream.
func validateResumeTarget(msgs []message.Message) error {
	for i := len(msgs) - 1; i >= 0; i-- {
		switch msgs[i].Role {
		case message.Tool:
			continue
		case message.Assistant:
			if msgs[i].IsErrorLike() {
				return nil
			}
			return ErrNoFailedTurn
		default:
			return ErrNoFailedTurn
		}
	}
	return ErrNoFailedTurn
}
