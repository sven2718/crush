package dialog

import (
	"context"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/ui/common"
	"github.com/charmbracelet/crush/internal/ui/list"
	"github.com/charmbracelet/crush/internal/ui/styles"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/sahilm/fuzzy"
)

const (
	// ForkID is the identifier for the fork-point picker dialog.
	ForkID             = "fork"
	forkDialogMaxWidth = 70
	// forkDialogMaxHeight matches the standard list-dialog height; the
	// list itself shrinks to fit when a session has only a few turns.
	forkDialogMaxHeight = 20
)

// Fork is the fork-point picker.  It lists the conversation's completed
// responses so the user can branch the session from an earlier point
// rather than only from the tail.  The newest completion is preselected;
// pressing up walks back to earlier ones.
//
// A fork point is the completion of an agent response: an assistant
// message whose Finish reason is end_turn.  Anchoring on completions
// rather than on user prompts is deliberate — it guarantees a fork lands
// right after a finished agent report, never mid-tool-exchange.  The
// distinction matters because a user-role message can interrupt the
// agent (a queued prompt, or a bare image/file paste that carries no
// text), which would otherwise leave a "turn" ending on a dangling tool
// result with no report.  Forking at a completion copies the history
// through that end_turn message; see session.Service.Fork.
type Fork struct {
	com       *common.Common
	sessionID string
	help      help.Model
	list      *list.FilterableList
	input     textinput.Model

	keyMap struct {
		Select   key.Binding
		Next     key.Binding
		Previous key.Binding
		UpDown   key.Binding
		Close    key.Binding
	}
}

var _ Dialog = (*Fork)(nil)

// forkTurn is one selectable fork point distilled from a session's
// message history: the completion of an agent response, labeled with the
// prompt that drove it.
type forkTurn struct {
	ordinal       int    // 1-based position, for the info badge
	label         string // single-line snippet of the driving user prompt
	lastMessageID string // the end_turn message; last message to keep
}

// buildForkTurns walks a session's messages (chronological order, as
// returned by ListMessages) and distills them into fork points — one per
// completed agent response, i.e. each assistant message whose Finish
// reason is end_turn.  Each is labeled with the most recent preceding
// user prompt that carried text, so an interrupting image/file paste
// (an empty-text user message) doesn't produce a blank label.
//
// Anchoring on completions rather than user prompts is what keeps a fork
// from landing mid-exchange: a user message that interrupts the agent
// before it finishes (a queued prompt or a bare paste) is not itself a
// fork point, and the dangling tool calls it interrupted are never the
// tail of a fork.
//
// Degenerate input is handled so the picker is never empty for a
// non-empty session: if nothing completed with end_turn (e.g. the only
// exchange so far was interrupted), it collapses to a single
// whole-session entry anchored on the final message.
func buildForkTurns(msgs []message.Message) []forkTurn {
	var turns []forkTurn
	for i := range msgs {
		m := msgs[i]
		if m.Role != message.Assistant {
			continue
		}
		if fp := m.FinishPart(); fp == nil || fp.Reason != message.FinishReasonEndTurn {
			continue
		}
		turns = append(turns, forkTurn{
			ordinal:       len(turns) + 1,
			label:         forkTurnLabel(precedingPromptText(msgs, i)),
			lastMessageID: m.ID,
		})
	}

	if len(turns) == 0 && len(msgs) > 0 {
		return []forkTurn{{
			ordinal:       1,
			label:         "(entire session)",
			lastMessageID: msgs[len(msgs)-1].ID,
		}}
	}
	return turns
}

// precedingPromptText walks back from a completion at index i to the
// nearest preceding user message that carries non-empty text, and
// returns that text.  Empty-text user messages (image/file pastes that
// interrupted the agent) are skipped so the label names the prompt a
// reader would actually recognize.  Returns "" when no such prompt
// exists (e.g. a response that opens the session), which forkTurnLabel
// renders as a placeholder.
func precedingPromptText(msgs []message.Message, i int) string {
	for j := i - 1; j >= 0; j-- {
		if msgs[j].Role != message.User {
			continue
		}
		if text := strings.TrimSpace(msgs[j].Content().Text); text != "" {
			return text
		}
	}
	return ""
}

// forkTurnLabel renders prompt text down to a single-line snippet for the
// list.  strings.Fields collapses runs of whitespace (including the
// newlines common in multi-line prompts) so each entry occupies one row;
// renderItem truncates with an ellipsis to the available width.
func forkTurnLabel(text string) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	if collapsed == "" {
		return "(no prompt text)"
	}
	return collapsed
}

// NewFork creates a new fork-point picker for the given session.  It
// reads the session's messages up front (the picker is only opened when
// the agent is idle, so the snapshot is stable) and preselects the
// latest completion.
func NewFork(com *common.Common, sessionID string) (*Fork, error) {
	f := &Fork{com: com, sessionID: sessionID}

	help := help.New()
	help.Styles = com.Styles.DialogHelpStyles()
	f.help = help

	f.list = list.NewFilterableList()
	f.list.Focus()

	f.input = textinput.New()
	f.input.SetVirtualCursor(false)
	f.input.Placeholder = "Type to filter"
	f.input.SetStyles(com.Styles.TextInput)
	f.input.Focus()

	f.keyMap.Select = key.NewBinding(
		key.WithKeys("enter", "ctrl+y"),
		key.WithHelp("enter", "fork here"),
	)
	f.keyMap.Next = key.NewBinding(
		key.WithKeys("down", "ctrl+n"),
		key.WithHelp("↓", "later"),
	)
	f.keyMap.Previous = key.NewBinding(
		key.WithKeys("up", "ctrl+p"),
		key.WithHelp("↑", "earlier"),
	)
	f.keyMap.UpDown = key.NewBinding(
		key.WithKeys("up", "down"),
		key.WithHelp("↑/↓", "choose"),
	)
	f.keyMap.Close = CloseKey

	msgs, err := com.Workspace.ListMessages(context.TODO(), sessionID)
	if err != nil {
		return nil, err
	}
	turns := buildForkTurns(msgs)

	items := make([]list.FilterableItem, 0, len(turns))
	for _, turn := range turns {
		items = append(items, &ForkItem{
			Versioned:     list.NewVersioned(),
			ordinal:       turn.ordinal,
			total:         len(turns),
			label:         turn.label,
			lastMessageID: turn.lastMessageID,
			t:             com.Styles,
		})
	}
	f.list.SetItems(items...)

	// Preselect the latest completion (the bottom of the chronological
	// list).  For a session whose agent just finished, that is the final
	// message, so confirming straight away reproduces a whole-history
	// fork; when a trailing exchange was left incomplete, it rewinds to
	// the last finished response instead.
	if n := len(items); n > 0 {
		f.list.SetSelected(n - 1)
		f.list.ScrollToSelected()
	}

	return f, nil
}

// ID implements Dialog.
func (f *Fork) ID() string {
	return ForkID
}

// HandleMsg implements [Dialog].
func (f *Fork) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, f.keyMap.Close):
			return ActionClose{}
		case key.Matches(msg, f.keyMap.Previous):
			f.list.Focus()
			if f.list.IsSelectedFirst() {
				f.list.SelectLast()
				f.list.ScrollToBottom()
				break
			}
			f.list.SelectPrev()
			f.list.ScrollToSelected()
		case key.Matches(msg, f.keyMap.Next):
			f.list.Focus()
			if f.list.IsSelectedLast() {
				f.list.SelectFirst()
				f.list.ScrollToTop()
				break
			}
			f.list.SelectNext()
			f.list.ScrollToSelected()
		case key.Matches(msg, f.keyMap.Select):
			selectedItem := f.list.SelectedItem()
			if selectedItem == nil {
				break
			}
			forkItem, ok := selectedItem.(*ForkItem)
			if !ok {
				break
			}
			return ActionForkSession{SessionID: f.sessionID, FromMessageID: forkItem.lastMessageID}
		default:
			var cmd tea.Cmd
			f.input, cmd = f.input.Update(msg)
			value := f.input.Value()
			f.list.SetFilter(value)
			f.list.ScrollToTop()
			f.list.SetSelected(0)
			return ActionCmd{cmd}
		}
	}
	return nil
}

// Cursor returns the cursor position relative to the dialog.
func (f *Fork) Cursor() *tea.Cursor {
	return InputCursor(f.com.Styles, f.input.Cursor())
}

// Draw implements [Dialog].
func (f *Fork) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := f.com.Styles
	width := max(0, min(forkDialogMaxWidth, area.Dx()))
	height := max(0, min(forkDialogMaxHeight, area.Dy()))
	innerWidth := width - t.Dialog.View.GetHorizontalFrameSize()
	heightOffset := t.Dialog.Title.GetVerticalFrameSize() + titleContentHeight +
		t.Dialog.InputPrompt.GetVerticalFrameSize() + inputContentHeight +
		t.Dialog.HelpView.GetVerticalFrameSize() +
		t.Dialog.View.GetVerticalFrameSize()

	f.input.SetWidth(innerWidth - t.Dialog.InputPrompt.GetHorizontalFrameSize() - 1)
	f.list.SetSize(innerWidth, height-heightOffset)
	f.help.SetWidth(innerWidth)

	rc := NewRenderContext(t, width)
	rc.Title = "Select Fork Point"
	inputView := t.Dialog.InputPrompt.Render(f.input.View())
	rc.AddPart(inputView)

	// Mirror reasoning.go: pin to the top when every turn fits, otherwise
	// keep the (initially latest, bottom) selection in view.
	visibleCount := len(f.list.FilteredItems())
	if f.list.Height() >= visibleCount {
		f.list.ScrollToTop()
	} else {
		f.list.ScrollToSelected()
	}

	listView := t.Dialog.List.Height(f.list.Height()).Render(f.list.Render())
	rc.AddPart(listView)
	rc.Help = f.help.View(f)

	view := rc.Render()

	cur := f.Cursor()
	DrawCenterCursor(scr, area, view, cur)
	return cur
}

// ShortHelp implements [help.KeyMap].
func (f *Fork) ShortHelp() []key.Binding {
	return []key.Binding{
		f.keyMap.UpDown,
		f.keyMap.Select,
		f.keyMap.Close,
	}
}

// FullHelp implements [help.KeyMap].
func (f *Fork) FullHelp() [][]key.Binding {
	return [][]key.Binding{{
		f.keyMap.Select,
		f.keyMap.Next,
		f.keyMap.Previous,
		f.keyMap.Close,
	}}
}

// ForkItem is one completed response (fork point) in the picker list.
type ForkItem struct {
	*list.Versioned
	ordinal       int
	total         int
	label         string
	lastMessageID string
	t             *styles.Styles
	m             fuzzy.Match
	cache         rowCache
	focused       bool
}

var _ ListItem = (*ForkItem)(nil)

// Finished implements list.Item. Fork items are render-stable outside of
// explicit SetFocused / SetMatch.
func (f *ForkItem) Finished() bool {
	return true
}

// Filter implements ListItem.
func (f *ForkItem) Filter() string {
	return f.label
}

// ID implements ListItem.  The fork point's message ID is unique within
// a session, which is all the list cache needs.
func (f *ForkItem) ID() string {
	return f.lastMessageID
}

// SetFocused implements ListItem.
func (f *ForkItem) SetFocused(focused bool) {
	if f.focused == focused {
		return
	}
	f.cache = rowCache{}
	f.focused = focused
	if f.Versioned != nil {
		f.Bump()
	}
}

// SetMatch implements ListItem.
func (f *ForkItem) SetMatch(m fuzzy.Match) {
	if sameFuzzyMatch(f.m, m) {
		return
	}
	f.cache = rowCache{}
	f.m = m
	if f.Versioned != nil {
		f.Bump()
	}
}

// Render implements ListItem.  The info badge is "ordinal/total", so the
// preselected bottom row reads "N/N" — obviously the latest completion.
func (f *ForkItem) Render(width int) string {
	info := fmt.Sprintf("%d/%d", f.ordinal, f.total)
	styles := ListItemStyles{
		ItemBlurred:     f.t.Dialog.NormalItem,
		ItemFocused:     f.t.Dialog.SelectedItem,
		InfoTextBlurred: f.t.Dialog.ListItem.InfoBlurred,
		InfoTextFocused: f.t.Dialog.ListItem.InfoFocused,
	}
	return renderItem(styles, f.label, info, f.focused, width, &f.cache, &f.m)
}
