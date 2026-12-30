package model

import (
	"cmp"
	"fmt"
	"image"
	"slices"
	"sort"
	"strings"
	"unsafe"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/crush/internal/agent"
	mcp "github.com/charmbracelet/crush/internal/agent/tools/mcp"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/charmbracelet/crush/internal/ui/common"
	"github.com/charmbracelet/crush/internal/ui/logo"
	"github.com/charmbracelet/crush/internal/ui/styles"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/ultraviolet/layout"
)

// modelInfo renders the current model information including reasoning
// settings and context usage/cost for the sidebar.
func (m *UI) modelInfo(width int) string {
	model := m.selectedLargeModel()
	reasoningInfo := ""
	providerName := ""

	// Layout measures the model info too, so it must not depend on a
	// loaded config.
	if cfg := m.com.Config(); model != nil && cfg != nil && cfg.Providers != nil {
		// Get provider name first
		providerConfig, ok := cfg.Providers.Get(model.ModelCfg.Provider)
		if ok {
			providerName = providerConfig.Name

			// Only check reasoning if model can reason
			if model.CatwalkCfg.CanReason() {
				reasoningEffort := cmp.Or(model.ModelCfg.ReasoningEffort, model.CatwalkCfg.Reasoning.DefaultEffortLevel)
				if reasoningEffort != "" {
					// An explicit effort level is the more informative
					// knob, so it wins over the binary think flag when
					// both are set.
					reasoningInfo = fmt.Sprintf("Reasoning %s", common.FormatReasoningEffort(reasoningEffort))
				} else if model.ModelCfg.Think {
					reasoningInfo = "Thinking On"
				} else {
					reasoningInfo = "Thinking Off"
				}
				if m.session != nil && agent.ReasoningDegraded(m.session.ID) {
					reasoningInfo += " (degraded)"
				}
			}
		}
	}

	var modelContext *common.ModelContextInfo
	if model != nil && m.session != nil {
		modelContext = &common.ModelContextInfo{
			ContextUsed:    m.session.CompletionTokens + m.session.PromptTokens,
			Cost:           m.session.Cost,
			ModelContext:   model.CatwalkCfg.ContextWindow,
			EstimatedUsage: m.session.EstimatedUsage,
		}
	}
	var modelName string
	if model != nil {
		modelName = model.CatwalkCfg.Name
	}
	return common.ModelInfo(m.com.Styles, modelName, providerName, reasoningInfo, modelContext, width, m.hyperCredits, m.usageForCurrentModel())
}

// modelUsageBreakdown renders the per-(role, model) spend rows directly
// under the active-model block.  The current active model gets the
// headline numbers from `m.session.Cost` etc.; this section keeps the
// older rows alive when the user switches models mid-session, and
// surfaces the sub-agent spend the sub-agent override config makes
// possible.  Renders nothing when there is no usage to show.
func (m *UI) modelUsageBreakdown(width int) string {
	if m.session == nil || len(m.session.ModelUsage) == 0 {
		return ""
	}

	// Don't bother showing a breakdown that only contains a single
	// "main" entry matching the current active model — the headline
	// block above already conveys the same numbers.
	if len(m.session.ModelUsage) == 1 {
		for _, u := range m.session.ModelUsage {
			if u.Role == session.ModelUsageRoleMain {
				return ""
			}
		}
	}

	entries := make([]*session.ModelUsage, 0, len(m.session.ModelUsage))
	for _, u := range m.session.ModelUsage {
		entries = append(entries, u)
	}
	// Stable ordering: main first, then subagent; within each group,
	// chronological by first appearance, then by provider/model so
	// snapshots with the same first-use timestamp stay deterministic.
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.Role != b.Role {
			return a.Role == session.ModelUsageRoleMain
		}
		if a.FirstUsed != b.FirstUsed {
			return a.FirstUsed < b.FirstUsed
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.Model < b.Model
	})

	t := m.com.Styles
	header := t.ModelInfo.Reasoning.Render("Usage by model")
	parts := []string{header}

	for _, u := range entries {
		// Role tag is intentionally short ("main"/"sub") because the
		// sidebar is narrow.
		roleTag := "main"
		if u.Role == session.ModelUsageRoleSubAgent {
			roleTag = "sub"
		}
		// Prefer the catwalk display name when we can find one; falls
		// back to the raw model id (which is usually still readable).
		display := u.Model
		if pcfg, ok := m.com.Config().Providers.Get(u.Provider); ok {
			for _, mm := range pcfg.Models {
				if mm.ID == u.Model && mm.Name != "" {
					display = mm.Name
					break
				}
			}
		}
		head := fmt.Sprintf("  %s · %s", roleTag, display)
		head = lipgloss.NewStyle().Width(width).Render(head)
		stats := fmt.Sprintf("       %s %s",
			formatCompactTokens(u.InputTokens+u.OutputTokens+u.CacheReadTokens),
			formatCompactCost(u.Cost),
		)
		statsStyled := t.ModelInfo.TokenCount.Render(stats)
		parts = append(parts, head, statsStyled)
	}
	return lipgloss.NewStyle().Width(width).Render(
		lipgloss.JoinVertical(lipgloss.Left, parts...),
	)
}

// formatCompactTokens renders a cumulative token count with K/M
// suffixes; mirrors common.formatTokensAndCost's number formatting
// without the context-window percentage (which makes no sense across
// multiple models, each of which has its own window).
func formatCompactTokens(tokens int64) string {
	switch {
	case tokens >= 1_000_000:
		s := fmt.Sprintf("%.1fM", float64(tokens)/1_000_000)
		if len(s) > 3 && s[len(s)-3:] == ".0M" {
			s = s[:len(s)-3] + "M"
		}
		return s
	case tokens >= 1_000:
		s := fmt.Sprintf("%.1fK", float64(tokens)/1_000)
		if len(s) > 3 && s[len(s)-3:] == ".0K" {
			s = s[:len(s)-3] + "K"
		}
		return s
	default:
		return fmt.Sprintf("%d", tokens)
	}
}

// formatCompactCost mirrors the adaptive-precision rule from
// common.formatTokensAndCost so a $0.0001 deepseek line and a $1.23
// opus line read consistently across the breakdown.
func formatCompactCost(cost float64) string {
	switch {
	case cost == 0:
		return "$0.00"
	case cost < 0.01:
		return fmt.Sprintf("$%.4f", cost)
	case cost < 1:
		return fmt.Sprintf("$%.3f", cost)
	default:
		return fmt.Sprintf("$%.2f", cost)
	}
}

// sidebarFilesKey identifies the inputs of a rendered sidebar files section.
// m.sessionFiles is only ever replaced as a whole, never changed in place, so
// its backing array and length identify its contents. The key's pointer
// keeps that array alive, so a later slice can never reuse its address.
type sidebarFilesKey struct {
	files  *SessionFile
	n      int
	cwd    string
	width  int
	styles *styles.Styles
}

// sidebarFilesCache holds the last rendered sidebar files section. It is
// reset by refreshStyles, since a theme change replaces the styles in place.
type sidebarFilesCache struct {
	key     sidebarFilesKey
	section string
	valid   bool
}

// sidebarFilesSection returns the sidebar's modified files section,
// rendering it only when the session files, working directory, width or
// styles changed. The section lists every changed file, so rebuilding it on
// every frame would make each frame cost grow with the number of files.
func (m *UI) sidebarFilesSection(cwd string, width int) string {
	key := sidebarFilesKey{
		files:  unsafe.SliceData(m.sessionFiles),
		n:      len(m.sessionFiles),
		cwd:    cwd,
		width:  width,
		styles: m.com.Styles,
	}
	if m.sidebarFiles.valid && m.sidebarFiles.key == key {
		return m.sidebarFiles.section
	}
	section := m.filesInfo(cwd, width, fileChangeCount(m.sessionFiles), true)
	m.sidebarFiles = sidebarFilesCache{key: key, section: section, valid: true}
	return section
}

// sidebarSkillsSection returns the sidebar's skills section, rendering it
// only when the skill list or width changed. It lists every skill, built-in
// ones included, so it is the costliest section to rebuild per frame.
func (m *UI) sidebarSkillsSection(width int) string {
	items := m.skillStatusItems()
	if m.skillsSection == "" || m.skillsSectionWidth != width {
		m.skillsSection = m.skillsInfo(width, len(items), true)
		m.skillsSectionWidth = width
	}
	return m.skillsSection
}

// sidebarMemo holds what the sidebar was last joined and clipped from, and
// the results, so frames that change none of it reuse them.
type sidebarMemo struct {
	// sections are the sections sidebarContent was joined from.
	sections []string
	// logoOut and contentOut are the clipped logo and content drawn for the
	// inputs beside them.
	logo, content         string
	offset, width, height int
	logoOut, contentOut   string
}

// updateSidebarScrollState renders the sidebar content and computes scroll
// state (scrollability, max offset, clamp) before drawing. This keeps all
// state mutation in the update path rather than in the draw function.
func (m *UI) updateSidebarScrollState() {
	if m.session == nil || m.isCompact {
		return
	}

	const logoHeightBreakpoint = 30

	t := m.com.Styles
	width := m.layout.sidebar.Dx()
	height := m.layout.sidebar.Dy()

	contentWidth := max(width-2, 1)

	title := t.Sidebar.SessionTitle.Width(contentWidth).MaxHeight(2).Render(m.session.Title)
	cwd := common.PrettyPathWithBranch(t, m.com.Workspace.WorkingDir(), m.gitBranchLabel(), contentWidth)
	sidebarLogo := m.sidebarLogo
	if height < logoHeightBreakpoint {
		sidebarLogo = lipgloss.JoinVertical(lipgloss.Left, logo.SmallRender(m.com.Styles, contentWidth, logo.Opts{
			Hyper: m.com.IsHyper(),
		}), "")
	}

	var logoRect, contentRect image.Rectangle
	layout.Vertical(
		layout.Len(lipgloss.Height(sidebarLogo)),
		layout.Fill(1),
	).Split(m.layout.sidebar).Assign(&logoRect, &contentRect)

	contentHeight := contentRect.Dy()

	// Render all items without truncation; virtual scrolling handles overflow.
	lspSection := m.lspInfo(contentWidth, len(m.lspStates), true)
	mcpSection := m.mcpInfo(contentWidth, mcpCount(m.com.Config().MCP.Sorted(), m.mcpStates), true)
	skillsSection := m.sidebarSkillsSection(contentWidth)
	channels := m.channelStatusItems()
	filesSection := m.sidebarFilesSection(m.com.Workspace.WorkingDir(), contentWidth)

	// Build the scrollable content. The subagent section renders empty
	// until something is dispatched, so it takes no space in a session
	// that never uses them.
	sections := []string{
		title,
		"",
		cwd,
		"",
		m.modelInfo(contentWidth),
	}
	if breakdown := m.modelUsageBreakdown(contentWidth); breakdown != "" {
		sections = append(sections, "", breakdown)
	}
	sections = append(sections, "")
	subAgents := m.subAgentStatuses()
	if subAgentSection := m.subAgentsInfo(subAgents, contentWidth, len(subAgents), true); subAgentSection != "" {
		sections = append(sections, subAgentSection, "")
	}
	if m.backgroundJobs > 0 {
		sections = append(sections, t.Resource.AdditionalText.Render(backgroundJobsLabel(m.backgroundJobs)+" running in background"), "")
	}
	sections = append(sections,
		filesSection,
		"",
		lspSection,
		"",
		mcpSection,
		"",
		skillsSection,
	)
	// Channels are experimental and opt-in: only give them a section once
	// at least one server is opted in.
	if len(channels) > 0 {
		sections = append(sections, "", m.channelsInfo(channels, contentWidth, len(channels), true))
	}
	// Sections rarely change between frames, and joining them pads every
	// line to the widest one.
	content := m.sidebarContent
	if !slices.Equal(sections, m.sidebarMemo.sections) {
		content = lipgloss.JoinVertical(lipgloss.Left, sections...)
		m.sidebarMemo.sections = sections
	}

	totalLines := strings.Count(content, "\n") + 1
	m.sidebarContent = content
	m.sidebarTotalLines = totalLines
	m.sidebarContentWidth = contentWidth
	m.sidebarContentHeight = contentHeight
	m.sidebarDrawLogo = sidebarLogo
	m.sidebarScrollable = totalLines > contentHeight
	m.sidebarMaxOffsetVal = max(0, totalLines-contentHeight)

	// If the sidebar is focused but no longer scrollable (e.g. after a
	// resize), return focus to the chat.
	if m.focus == uiFocusSidebar && !m.sidebarScrollable {
		m.focus = uiFocusMain
		m.chat.Focus()
	}

	// Clamp sidebarOffset.
	if m.sidebarOffset > m.sidebarMaxOffsetVal {
		m.sidebarOffset = m.sidebarMaxOffsetVal
	}
}

// drawSidebar renders the chat sidebar with a fixed logo and a
// virtual-scrolling content area with an auto-hiding scrollbar. While the
// sidebar is focused, the scrollbar stays visible.
func (m *UI) drawSidebar(scr uv.Screen, area uv.Rectangle) {
	if m.session == nil {
		return
	}

	sidebarLogo := m.sidebarDrawLogo
	contentWidth := m.sidebarContentWidth
	contentHeight := m.sidebarContentHeight
	totalLines := m.sidebarTotalLines

	logoHeight := lipgloss.Height(sidebarLogo)
	var logoRect, contentRect image.Rectangle
	layout.Vertical(
		layout.Len(logoHeight),
		layout.Fill(1),
	).Split(area).Assign(&logoRect, &contentRect)

	// Determine scrollbar visibility: always visible when focused, otherwise
	// auto-hide.
	scrollbarVisible := totalLines > contentHeight && (m.sidebarScrollbarVisible || m.focus == uiFocusSidebar)

	// Clipping the logo and the visible content restyles every line, so it
	// is redone only when what is drawn changed.
	c := &m.sidebarMemo
	if c.logo != sidebarLogo || c.content != m.sidebarContent || c.offset != m.sidebarOffset ||
		c.width != contentWidth || c.height != contentHeight {
		end := min(m.sidebarOffset+contentHeight, totalLines)
		lines := strings.Split(m.sidebarContent, "\n")
		visibleStr := strings.Join(lines[m.sidebarOffset:end], "\n")
		c.logo, c.content, c.offset = sidebarLogo, m.sidebarContent, m.sidebarOffset
		c.width, c.height = contentWidth, contentHeight
		c.logoOut = lipgloss.NewStyle().
			MaxWidth(contentWidth).
			MaxHeight(logoHeight).
			Render(sidebarLogo)
		c.contentOut = lipgloss.NewStyle().
			MaxWidth(contentWidth).
			MaxHeight(contentHeight).
			Render(visibleStr)
	}

	// Draw the fixed logo.
	uv.NewStyledString(c.logoOut).Draw(scr, logoRect)

	// Draw the visible content in the scrollable area.
	uv.NewStyledString(c.contentOut).Draw(scr, contentRect)

	// Draw scrollbar in the reserved column.
	if scrollbarVisible {
		scrollbar := common.Scrollbar(m.com.Styles, contentHeight, totalLines, contentHeight, m.sidebarOffset)
		if scrollbar != "" {
			scrollbarArea := image.Rectangle{
				Min: image.Point{X: area.Max.X - 1, Y: contentRect.Min.Y},
				Max: image.Point{X: area.Max.X, Y: area.Max.Y},
			}
			uv.NewStyledString(scrollbar).Draw(scr, scrollbarArea)
		}
	}
}

// fileChangeCount returns the number of session files with non-zero additions
// or deletions.
func fileChangeCount(files []SessionFile) int {
	count := 0
	for _, f := range files {
		if f.Additions == 0 && f.Deletions == 0 {
			continue
		}
		count++
	}
	return count
}

// mcpCount returns the number of MCP servers that have a state entry.
func mcpCount(mcpCfgs []config.MCP, states map[string]mcp.ClientInfo) int {
	count := 0
	for _, cfg := range mcpCfgs {
		if _, ok := states[cfg.Name]; ok {
			count++
		}
	}
	return count
}
