package dialog

import (
	"sort"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/crush/internal/skills"
	"github.com/charmbracelet/crush/internal/ui/common"
	"github.com/charmbracelet/crush/internal/ui/list"
	uv "github.com/charmbracelet/ultraviolet"
)

// SkillsID identifies the "Load Skill..." picker dialog.
const SkillsID = "skills"

// Skills is a filterable picker that lets the user append a skill to
// the active session's LoadedSkills column.  Mechanically: select a
// skill -> emit ActionLoadSkill{Name} -> the UI handler routes it
// through Workspace.SaveSessionLoadedSkills.  The agent's PrepareStep
// re-reads LoadedSkills before every model step, so a mid-turn pick
// reaches the model on the next step without interrupting the
// in-flight turn.
//
// The list is built from the discovery-state snapshot the parent UI
// already owns (m.skillStates), keeping this dialog independent of
// any workspace fetch.  Error-state skills are filtered out (you
// can't load a broken SKILL.md).  Already-loaded skills remain
// selectable but render with a "loaded" info tag; reselecting one
// is harmless since the underlying SaveLoadedSkills dedups.
type Skills struct {
	com    *common.Common
	keyMap struct {
		Select,
		UpDown,
		Next,
		Previous,
		Close key.Binding
	}

	help  help.Model
	input textinput.Model
	list  *list.FilterableList
}

var _ Dialog = (*Skills)(nil)

// NewSkills builds the picker.  `states` is the discovery snapshot
// the UI maintains via skills pubsub events; `loaded` is the active
// session's current LoadedSkills slice (used only for the visual
// "loaded" tag, since the save path is idempotent anyway).
func NewSkills(com *common.Common, states []*skills.SkillState, loaded []string) (*Skills, error) {
	s := &Skills{com: com}

	h := help.New()
	h.Styles = com.Styles.DialogHelpStyles()
	s.help = h

	s.list = list.NewFilterableList()
	s.list.Focus()
	s.list.SetSelected(0)

	s.input = textinput.New()
	s.input.SetVirtualCursor(false)
	s.input.Placeholder = "Type to filter"
	s.input.SetStyles(com.Styles.TextInput)
	s.input.Focus()

	s.keyMap.Select = key.NewBinding(
		key.WithKeys("enter", "ctrl+y"),
		key.WithHelp("enter", "load"),
	)
	s.keyMap.UpDown = key.NewBinding(
		key.WithKeys("up", "down"),
		key.WithHelp("↑/↓", "choose"),
	)
	s.keyMap.Next = key.NewBinding(
		key.WithKeys("down"),
		key.WithHelp("↓", "next item"),
	)
	s.keyMap.Previous = key.NewBinding(
		key.WithKeys("up", "ctrl+p"),
		key.WithHelp("↑", "previous item"),
	)
	closeKey := CloseKey
	closeKey.SetHelp("esc", "cancel")
	s.keyMap.Close = closeKey

	s.setItems(states, loaded)
	return s, nil
}

// setItems populates the filterable list from the discovery snapshot.
// Skills sort alphabetically by name; error-state entries are
// dropped.  We use CommandItem here rather than a dedicated type
// because the ergonomics line up exactly: a title (the skill name),
// an info slot we can stamp with "loaded", and an Action payload
// that the dialog dispatch already understands.
func (s *Skills) setItems(states []*skills.SkillState, loaded []string) {
	loadedSet := make(map[string]struct{}, len(loaded))
	for _, n := range loaded {
		loadedSet[n] = struct{}{}
	}

	// Dedup by name (the discovery snapshot can carry the same name
	// twice when a user skill overrides a builtin).  First-seen wins;
	// for the picker UI this only affects sort stability and is
	// observably identical to skills.Deduplicate's last-wins policy
	// because the visible row is just the name.
	seen := make(map[string]struct{})
	names := make([]string, 0, len(states))
	for _, st := range states {
		if st.State == skills.StateError || st.Name == "" {
			continue
		}
		if _, ok := seen[st.Name]; ok {
			continue
		}
		seen[st.Name] = struct{}{}
		names = append(names, st.Name)
	}
	sort.Strings(names)

	items := make([]list.FilterableItem, 0, len(names))
	for _, name := range names {
		info := ""
		if _, ok := loadedSet[name]; ok {
			info = "loaded"
		}
		items = append(items, NewCommandItem(s.com.Styles, "skill_"+name, name, info, ActionLoadSkill{Name: name}))
	}
	s.list.SetItems(items...)
	s.list.SetFilter("")
	s.list.ScrollToTop()
	s.list.SetSelected(0)
}

// ID implements [Dialog].
func (s *Skills) ID() string { return SkillsID }

// HandleMsg implements [Dialog].
func (s *Skills) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, s.keyMap.Close):
			return ActionClose{}
		case key.Matches(msg, s.keyMap.Previous):
			s.list.Focus()
			if s.list.IsSelectedFirst() {
				s.list.SelectLast()
			} else {
				s.list.SelectPrev()
			}
			s.list.ScrollToSelected()
		case key.Matches(msg, s.keyMap.Next):
			s.list.Focus()
			if s.list.IsSelectedLast() {
				s.list.SelectFirst()
			} else {
				s.list.SelectNext()
			}
			s.list.ScrollToSelected()
		case key.Matches(msg, s.keyMap.Select):
			if item, ok := s.list.SelectedItem().(*CommandItem); ok && item != nil {
				return item.Action()
			}
		default:
			var cmd tea.Cmd
			s.input, cmd = s.input.Update(msg)
			s.list.SetFilter(s.input.Value())
			s.list.ScrollToTop()
			s.list.SetSelected(0)
			return ActionCmd{cmd}
		}
	}
	return nil
}

// Cursor returns the cursor position relative to the dialog.
func (s *Skills) Cursor() *tea.Cursor {
	return InputCursor(s.com.Styles, s.input.Cursor())
}

// Draw implements [Dialog].
func (s *Skills) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := s.com.Styles
	width := max(0, min(defaultDialogMaxWidth, area.Dx()-t.Dialog.View.GetHorizontalBorderSize()))
	height := max(0, min(defaultDialogHeight, area.Dy()-t.Dialog.View.GetVerticalBorderSize()))

	innerWidth := width - t.Dialog.View.GetHorizontalFrameSize()
	heightOffset := t.Dialog.Title.GetVerticalFrameSize() + titleContentHeight +
		t.Dialog.InputPrompt.GetVerticalFrameSize() + inputContentHeight +
		t.Dialog.HelpView.GetVerticalFrameSize() +
		t.Dialog.View.GetVerticalFrameSize()

	s.input.SetWidth(max(0, innerWidth-t.Dialog.InputPrompt.GetHorizontalFrameSize()-1)) // (1) cursor padding
	s.list.SetSize(innerWidth, height-heightOffset)
	s.help.SetWidth(innerWidth)

	rc := NewRenderContext(t, width)
	rc.Title = "Load Skill"
	rc.AddPart(t.Dialog.InputPrompt.Render(s.input.View()))
	rc.AddPart(t.Dialog.List.Height(s.list.Height()).Render(s.list.Render()))
	rc.Help = s.help.View(s)

	view := rc.Render()
	cur := s.Cursor()
	DrawCenterCursor(scr, area, view, cur)
	return cur
}

// ShortHelp implements [help.KeyMap].
func (s *Skills) ShortHelp() []key.Binding {
	return []key.Binding{
		s.keyMap.UpDown,
		s.keyMap.Select,
		s.keyMap.Close,
	}
}

// FullHelp implements [help.KeyMap].
func (s *Skills) FullHelp() [][]key.Binding {
	return [][]key.Binding{
		{s.keyMap.Select, s.keyMap.Next, s.keyMap.Previous},
		{s.keyMap.Close},
	}
}
