package sidebar

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/Nathanael-Huaman/odd-agy/internal/statusline"
)

const (
	defaultSidebarWidth    = 40
	minSidebarWidth        = 28
	defaultSidebarInterval = 1 * time.Second
	minSidebarInterval     = 250 * time.Millisecond
	minUsageInterval       = 60 * time.Second
	maxVisibleChanges      = 8
	maxVisibleModels       = 6
	maxVisibleTasks        = 5

	// maxRecentFinishedAgents bounds how many finished agents are shown
	// before the "+N earlier · press a" hint appears.
	maxRecentFinishedAgents = 3
	// maxSidebarWidth caps the sidebar so extreme --width values cannot
	// cause huge allocations or unusable layouts.
	maxSidebarWidth = 200

	footerHintPlain = "↑↓ · ⏎ fold · 1-6 · a/t · r · q"
)

const (
	secAgents = iota
	secChanges
	secTasks
	secStats
	secIntegrations
	secUsage
	sectionCount
)

var sectionTitles = [sectionCount]string{
	"AGENTS",
	"CHANGES",
	"TASKS & RDD",
	"STATS",
	"INTEGRATIONS",
	"AGY USAGE",
}

// TUIOptions configures the Bubbletea sidebar TUI and static renderer.
type TUIOptions struct {
	Workspace     string
	HomeDir       string
	SessionID     string
	Interval      time.Duration
	UsageInterval time.Duration
	DisableUsage  bool
	UsageFetcher  UsageFetcher
	Now           func() time.Time
	NoColor       bool
	Context       context.Context
}

type tickMsg time.Time

type usageStartMsg struct{}

type usageTickMsg time.Time

type usageMsg struct {
	usage UsageSection
}

type snapshotMsg struct {
	snap            Snapshot
	includedGitDiff bool
}

// sectionRange records the 0-based inclusive line indices of a section inside
// the rendered body lines (top border at start, header at start+1, bottom
// border at end).
type sectionRange struct {
	start int
	end   int
}

// Model is the Bubble Tea model for the live odd-agy sidebar.
type Model struct {
	opts             TUIOptions
	snap             Snapshot
	cache            *TranscriptCache
	cursor           int
	collapsed        [sectionCount]bool
	width            int
	height           int
	tickCount        int
	collecting       bool
	fetchingUsage    bool
	usageAuthPaused  bool
	usageTickStopped bool
	showAllAgents    bool
	showAllTasks     bool
	scrollOffset     int
}

type sidebarPalette struct {
	border      lipgloss.Style
	borderFocus lipgloss.Style
	title       lipgloss.Style
	branch      lipgloss.Style
	secHeader   lipgloss.Style
	secFocus    lipgloss.Style
	muted       lipgloss.Style
	green       lipgloss.Style
	yellow      lipgloss.Style
	red         lipgloss.Style
	cyan        lipgloss.Style
	magenta     lipgloss.Style
	text        lipgloss.Style
}

var gentlePalette = sidebarPalette{
	border:      lipgloss.NewStyle().Foreground(lipgloss.Color("#3b4252")),
	borderFocus: lipgloss.NewStyle().Foreground(lipgloss.Color("#7aa2f7")),
	title:       lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#88c0d0")),
	branch:      lipgloss.NewStyle().Foreground(lipgloss.Color("#7aa2f7")),
	secHeader:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#d8dee9")),
	secFocus:    lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#88c0d0")),
	muted:       lipgloss.NewStyle().Foreground(lipgloss.Color("#6c7086")),
	green:       lipgloss.NewStyle().Foreground(lipgloss.Color("#a6e3a1")),
	yellow:      lipgloss.NewStyle().Foreground(lipgloss.Color("#f9e2af")),
	red:         lipgloss.NewStyle().Foreground(lipgloss.Color("#f38ba8")),
	cyan:        lipgloss.NewStyle().Foreground(lipgloss.Color("#89dceb")),
	magenta:     lipgloss.NewStyle().Foreground(lipgloss.Color("#cba6f7")),
	text:        lipgloss.NewStyle().Foreground(lipgloss.Color("#cdd6f4")),
}

func normalizeTUIOptions(opts TUIOptions) TUIOptions {
	if strings.TrimSpace(opts.Workspace) == "" {
		if cwd, err := os.Getwd(); err == nil {
			opts.Workspace = cwd
		} else {
			opts.Workspace = "."
		}
	}
	if opts.Interval <= 0 {
		opts.Interval = defaultSidebarInterval
	} else if opts.Interval < minSidebarInterval {
		opts.Interval = minSidebarInterval
	}
	if opts.UsageInterval <= 0 {
		opts.UsageInterval = 0
	} else if opts.UsageInterval < minUsageInterval {
		opts.UsageInterval = minUsageInterval
	}
	if opts.UsageFetcher == nil {
		opts.UsageFetcher = DefaultFetchAgyUsage
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	return opts
}

// NewModel creates an initialized sidebar Model with an immediate first snapshot.
func NewModel(opts TUIOptions) Model {
	opts = normalizeTUIOptions(opts)
	cache := &TranscriptCache{}
	snap := Collect(opts.Workspace, CollectOptions{
		HomeDir:         opts.HomeDir,
		SessionID:       opts.SessionID,
		IncludeGitDiff:  true,
		TranscriptCache: cache,
	})
	if !opts.DisableUsage {
		snap.Usage.Loading = true
	}
	return Model{
		opts:  opts,
		snap:  snap,
		cache: cache,
		width: defaultSidebarWidth,
	}
}

// Run launches the interactive Bubble Tea sidebar in alt-screen mode with
// mouse cell-motion events enabled (wheel scroll + click to fold/focus).
func Run(opts TUIOptions) error {
	parentCtx := opts.Context
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()
	opts.Context = ctx
	p := tea.NewProgram(NewModel(opts), tea.WithAltScreen(), tea.WithMouseCellMotion())
	_, err := p.Run()
	return err
}

// RenderOnce renders a single static sidebar frame for --once and tests.
func RenderOnce(workspace string, opts TUIOptions, width int) string {
	if strings.TrimSpace(opts.Workspace) == "" {
		opts.Workspace = workspace
	}
	m := NewModel(opts)
	if width > 0 {
		m.width = width
	}
	if !m.opts.DisableUsage {
		usageCtx, cancel := context.WithTimeout(m.opts.Context, usageCommandTimeout)
		u := m.opts.UsageFetcher(usageCtx)
		cancel()
		u.Loading = false
		m.snap.Usage = u
	}
	return m.View()
}

// Init implements tea.Model.
func (m Model) Init() tea.Cmd {
	if m.opts.DisableUsage {
		return scheduleTick(m.opts.Interval)
	}
	cmds := []tea.Cmd{
		scheduleTick(m.opts.Interval),
		func() tea.Msg { return usageStartMsg{} },
	}
	if m.opts.UsageInterval > 0 {
		cmds = append(cmds, scheduleUsageTick(m.opts.UsageInterval))
	}
	return tea.Batch(cmds...)
}

var usageTickFn = tea.Tick

func scheduleTick(interval time.Duration) tea.Cmd {
	return tea.Tick(interval, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func scheduleUsageTick(interval time.Duration) tea.Cmd {
	if interval <= 0 {
		return nil
	}
	if interval < minUsageInterval {
		interval = minUsageInterval
	}
	return usageTickFn(interval, func(t time.Time) tea.Msg {
		return usageTickMsg(t)
	})
}

func fetchUsageCmd(parentCtx context.Context, fetcher UsageFetcher) tea.Cmd {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if fetcher == nil {
		fetcher = DefaultFetchAgyUsage
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parentCtx, usageCommandTimeout)
		defer cancel()
		u := fetcher(ctx)
		u.Loading = false
		return usageMsg{usage: u}
	}
}

func collectCmd(workspace, homeDir, sessionID string, cache *TranscriptCache, includeGitDiff bool) tea.Cmd {
	return func() tea.Msg {
		snap := Collect(workspace, CollectOptions{
			HomeDir:         homeDir,
			SessionID:       sessionID,
			IncludeGitDiff:  includeGitDiff,
			TranscriptCache: cache,
		})
		return snapshotMsg{
			snap:            snap,
			includedGitDiff: includeGitDiff,
		}
	}
}

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
		if msg.Height > 0 {
			m.height = msg.Height
		}
		m.clampScrollOffset()
		return m, nil

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyCtrlC:
			return m, tea.Quit
		case tea.KeyUp:
			if m.cursor > 0 {
				m.cursor--
			}
			m.ensureCursorVisible()
			return m, nil
		case tea.KeyDown:
			if m.cursor < sectionCount-1 {
				m.cursor++
			}
			m.ensureCursorVisible()
			return m, nil
		case tea.KeyPgUp, tea.KeyCtrlU:
			m.scrollBy(-m.scrollStep())
			return m, nil
		case tea.KeyPgDown, tea.KeyCtrlD:
			m.scrollBy(m.scrollStep())
			return m, nil
		case tea.KeyEnter, tea.KeySpace:
			m.collapsed[m.cursor] = !m.collapsed[m.cursor]
			m.clampScrollOffset()
			return m, nil
		}

		switch msg.String() {
		case "q":
			return m, tea.Quit
		case "k":
			if m.cursor > 0 {
				m.cursor--
			}
			m.ensureCursorVisible()
		case "j":
			if m.cursor < sectionCount-1 {
				m.cursor++
			}
			m.ensureCursorVisible()
		case "1", "2", "3", "4", "5", "6":
			idx := int(msg.String()[0] - '1')
			m.cursor = idx
			m.collapsed[idx] = !m.collapsed[idx]
			// ensureCursorVisible already clamps the scroll offset; avoid a
			// second (identical) layout pass in interactive mode.
			if m.viewHeight() > 0 {
				m.ensureCursorVisible()
			} else {
				m.scrollOffset = 0
			}
		case "a":
			m.showAllAgents = !m.showAllAgents
			m.clampScrollOffset()
		case "t":
			m.showAllTasks = !m.showAllTasks
			m.clampScrollOffset()
		case "r":
			var cmds []tea.Cmd
			if !m.collecting {
				m.collecting = true
				cmds = append(cmds, collectCmd(m.opts.Workspace, m.opts.HomeDir, m.opts.SessionID, m.cache, true))
			}
			if !m.opts.DisableUsage && !m.fetchingUsage {
				m.usageAuthPaused = false
				m.fetchingUsage = true
				cmds = append(cmds, fetchUsageCmd(m.opts.Context, m.opts.UsageFetcher))
			}
			if len(cmds) == 1 {
				return m, cmds[0]
			}
			if len(cmds) > 1 {
				return m, tea.Batch(cmds...)
			}
		}
		return m, nil

	case tickMsg:
		m.tickCount++
		tickCmd := scheduleTick(m.opts.Interval)
		if m.collecting {
			return m, tickCmd
		}
		m.collecting = true
		includeDiff := m.tickCount%3 == 0
		return m, tea.Batch(
			collectCmd(m.opts.Workspace, m.opts.HomeDir, m.opts.SessionID, m.cache, includeDiff),
			tickCmd,
		)

	case snapshotMsg:
		m.collecting = false
		prevUsage := m.snap.Usage
		if !msg.includedGitDiff {
			msg.snap.Changes = m.snap.Changes
		}
		msg.snap.Usage = prevUsage
		m.snap = msg.snap
		m.clampScrollOffset()
		return m, nil

	case usageStartMsg:
		if !m.opts.DisableUsage && !m.fetchingUsage {
			m.fetchingUsage = true
			return m, fetchUsageCmd(m.opts.Context, m.opts.UsageFetcher)
		}
		return m, nil

	case usageTickMsg:
		if m.opts.DisableUsage || m.opts.UsageInterval <= 0 {
			return m, nil
		}
		if m.usageAuthPaused {
			m.usageTickStopped = true
			return m, nil
		}
		nextTick := scheduleUsageTick(m.opts.UsageInterval)
		if m.fetchingUsage {
			return m, nextTick
		}
		m.fetchingUsage = true
		return m, tea.Batch(fetchUsageCmd(m.opts.Context, m.opts.UsageFetcher), nextTick)

	case usageMsg:
		m.fetchingUsage = false
		var cmd tea.Cmd
		if msg.usage.Available {
			msg.usage.Loading = false
			msg.usage.AuthRequired = false
			m.usageAuthPaused = false
			m.snap.Usage = msg.usage
			if m.usageTickStopped && !m.opts.DisableUsage && m.opts.UsageInterval > 0 {
				m.usageTickStopped = false
				cmd = scheduleUsageTick(m.opts.UsageInterval)
			}
		} else {
			if msg.usage.AuthRequired {
				m.usageAuthPaused = true
			}
			if m.snap.Usage.Available {
				m.snap.Usage.Loading = false
				m.snap.Usage.Error = msg.usage.Error
				m.snap.Usage.AuthRequired = msg.usage.AuthRequired
			} else {
				msg.usage.Loading = false
				m.snap.Usage = msg.usage
			}
		}
		m.clampScrollOffset()
		return m, cmd
	}

	return m, nil
}

// handleMouse implements wheel scrolling and click-to-fold/focus.
func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	// Hover/drag motion never changes cursor, folds or scroll; short-circuit before
	// any layout computation so mouse motion stays free.
	if msg.Action == tea.MouseActionMotion {
		return m, nil
	}
	switch msg.Button {
	case tea.MouseButtonWheelUp:
		m.scrollBy(-3)
		return m, nil
	case tea.MouseButtonWheelDown:
		m.scrollBy(3)
		return m, nil
	case tea.MouseButtonLeft:
		if msg.Action != tea.MouseActionPress {
			return m, nil
		}
		w := m.effectiveWidth()
		if msg.X < 0 || msg.X >= w {
			// Click outside the sidebar width — ignore so it cannot trigger a
			// stray fold/focus change.
			return m, nil
		}
		if msg.Y < 1 {
			return m, nil
		}
		if m.height > 0 && msg.Y >= m.height-1 {
			// footer (or below) — not a body line.
			return m, nil
		}
		innerW := w - 4
		_, bodyLines, ranges, _ := m.renderLayout(w, innerW)
		viewH := m.viewHeight()
		bodyY := (msg.Y - 1) + clampScroll(m.scrollOffset, len(bodyLines), viewH)
		for idx := 0; idx < sectionCount; idx++ {
			r := ranges[idx]
			if bodyY >= r.start && bodyY <= r.end {
				m.cursor = idx
				if bodyY <= r.start+1 {
					m.collapsed[idx] = !m.collapsed[idx]
				}
				m.clampScrollOffset()
				return m, nil
			}
		}
		return m, nil
	}
	return m, nil
}

// viewHeight returns the number of body lines visible in the viewport, or 0
// when running in static (--once / RenderOnce) mode.
func (m Model) viewHeight() int {
	if m.height <= 0 {
		return 0
	}
	return m.height - 2
}

// scrollStep returns the number of lines a PgUp/PgDown press scrolls.
func (m Model) scrollStep() int {
	step := m.viewHeight() / 2
	if step < 3 {
		step = 3
	}
	return step
}

// scrollBy scrolls the viewport by delta lines, clamped to the valid range.
func (m *Model) scrollBy(delta int) {
	w := m.effectiveWidth()
	innerW := w - 4
	_, bodyLines, _, _ := m.renderLayout(w, innerW)
	next := m.scrollOffset + delta
	m.scrollOffset = clampScroll(next, len(bodyLines), m.viewHeight())
}

// clampScrollOffset clamps m.scrollOffset to the current valid range.
func (m *Model) clampScrollOffset() {
	w := m.effectiveWidth()
	innerW := w - 4
	_, bodyLines, _, _ := m.renderLayout(w, innerW)
	m.scrollOffset = clampScroll(m.scrollOffset, len(bodyLines), m.viewHeight())
}

// ensureCursorVisible auto-scrolls so the focused section is fully visible
// (or its header is at the top when it is taller than the viewport).
func (m *Model) ensureCursorVisible() {
	viewH := m.viewHeight()
	if viewH <= 0 {
		return
	}
	w := m.effectiveWidth()
	innerW := w - 4
	_, bodyLines, ranges, _ := m.renderLayout(w, innerW)
	r := ranges[m.cursor]

	// Scroll up so the section header is not hidden above the viewport.
	if r.start < m.scrollOffset {
		m.scrollOffset = r.start
	}
	// Scroll down so the section fits (prefer the whole section, fall back to
	// aligning its start at the top when it is taller than the viewport).
	if r.end > m.scrollOffset+viewH-1 {
		if r.end-r.start+1 <= viewH {
			m.scrollOffset = r.end - viewH + 1
		} else {
			m.scrollOffset = r.start
		}
	}
	m.scrollOffset = clampScroll(m.scrollOffset, len(bodyLines), viewH)
}

// clampScroll bounds offset to [0, max(0, total-viewH)].
func clampScroll(offset, total, viewH int) int {
	if offset < 0 {
		return 0
	}
	if viewH <= 0 {
		return 0
	}
	maxOffset := total - viewH
	if maxOffset < 0 {
		maxOffset = 0
	}
	if offset > maxOffset {
		return maxOffset
	}
	return offset
}

// View implements tea.Model.
//
// The top bar and footer are always pinned; only the body between them scrolls
// when a real terminal height is known (interactive mode).
func (m Model) View() string {
	w := m.effectiveWidth()
	innerW := w - 4 // "│ " + content + " │"

	topBar, bodyLines, _, footer := m.renderLayout(w, innerW)

	if m.height <= 0 {
		// Static mode (--once / RenderOnce): render everything unclipped.
		var b strings.Builder
		b.WriteString(topBar)
		b.WriteByte('\n')
		for _, line := range bodyLines {
			b.WriteString(line)
			b.WriteByte('\n')
		}
		b.WriteString(footer)
		b.WriteByte('\n')
		return b.String()
	}

	viewH := m.height - 2
	if viewH < 1 {
		if m.height == 2 {
			return topBar + "\n" + footer + "\n"
		}
		return topBar
	}

	offset := clampScroll(m.scrollOffset, len(bodyLines), viewH)
	end := offset + viewH
	if end > len(bodyLines) {
		end = len(bodyLines)
	}
	visible := bodyLines[offset:end]

	var b strings.Builder
	b.WriteString(topBar)
	b.WriteByte('\n')
	for _, line := range visible {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteString(footer)
	b.WriteByte('\n')
	return b.String()
}

// renderLayout builds the pinned top bar, the scrollable body lines, the line
// ranges of each section inside bodyLines, and the pinned footer.
func (m Model) renderLayout(w, innerW int) (topBar string, bodyLines []string, ranges [sectionCount]sectionRange, footer string) {
	topBar = m.renderTopBar(w)

	sections := [sectionCount]string{
		m.renderAgentsSection(w, innerW),
		m.renderChangesSection(w, innerW),
		m.renderTasksSection(w, innerW),
		m.renderStatsSection(w, innerW),
		m.renderIntegrationsSection(w, innerW),
		m.renderUsageSection(w, innerW),
	}

	cursor := len(bodyLines)
	for idx := 0; idx < sectionCount; idx++ {
		start := cursor
		for _, line := range strings.Split(sections[idx], "\n") {
			bodyLines = append(bodyLines, line)
			cursor++
		}
		ranges[idx] = sectionRange{start: start, end: cursor - 1}
	}

	footer = m.renderFooter(w)
	return topBar, bodyLines, ranges, footer
}

// renderFooter renders the pinned, bounded key-hint footer.
func (m Model) renderFooter(w int) string {
	if w <= 0 {
		return ""
	}
	hint := truncatePlainCells(footerHintPlain, w)
	return m.style(gentlePalette.muted, hint)
}

func (m Model) effectiveWidth() int {
	if m.width <= 0 {
		return defaultSidebarWidth
	}
	if m.width < minSidebarWidth {
		return minSidebarWidth
	}
	if m.width > maxSidebarWidth {
		return maxSidebarWidth
	}
	return m.width
}

func (m Model) style(st lipgloss.Style, s string) string {
	if m.opts.NoColor {
		return s
	}
	return st.Render(s)
}

func (m Model) renderTopBar(w int) string {
	proj := statusline.SanitizeText(m.snap.ProjectName)
	if proj == "" && m.snap.WorkspaceRoot != "" {
		base := statusline.SanitizeText(filepath.Base(m.snap.WorkspaceRoot))
		if base != "." && base != string(filepath.Separator) {
			proj = base
		}
	}
	if proj == "" {
		proj = "odd-agy"
	}

	branch := statusline.SanitizeText(m.snap.Branch)
	if branch == "" {
		p := truncatePlainCells(proj, w)
		return m.style(gentlePalette.title, p)
	}

	branchLabel := "⎇ " + branch
	return alignLeftRight(
		proj,
		branchLabel,
		w,
		func(s string) string { return m.style(gentlePalette.title, s) },
		func(s string) string { return m.style(gentlePalette.branch, s) },
	)
}

func (m Model) renderSectionBlock(idx int, badgePlain string, badgeStyle lipgloss.Style, bodyLines []string, w, innerW int) string {
	focused := m.cursor == idx
	collapsed := m.collapsed[idx]

	arrow := "▾"
	if collapsed {
		arrow = "▸"
	}
	leftPlain := arrow + " " + sectionTitles[idx]

	headerStyle := gentlePalette.secHeader
	borderStyle := gentlePalette.border
	// Always use rounded borders; focus is conveyed via border/header color.
	if focused {
		headerStyle = gentlePalette.secFocus
		borderStyle = gentlePalette.borderFocus
	}

	headerLine := alignLeftRight(
		leftPlain,
		badgePlain,
		innerW,
		func(s string) string { return m.style(headerStyle, s) },
		func(s string) string { return m.style(badgeStyle, s) },
	)

	var lines []string
	lines = append(lines, m.style(borderStyle, "╭"+strings.Repeat("─", w-2)+"╮"))
	lines = append(lines, m.style(borderStyle, "│ ")+headerLine+m.style(borderStyle, " │"))

	if !collapsed {
		for _, body := range bodyLines {
			padded := padRightCells(body, innerW)
			lines = append(lines, m.style(borderStyle, "│ ")+padded+m.style(borderStyle, " │"))
		}
	}

	lines = append(lines, m.style(borderStyle, "╰"+strings.Repeat("─", w-2)+"╯"))
	return strings.Join(lines, "\n")
}

type agentStatusKind int

const (
	agentKindRunning agentStatusKind = iota
	agentKindWarn
	agentKindError
	agentKindDone
	agentKindOther
)

func classifyAgentStatus(status string, isExternal bool) agentStatusKind {
	s := strings.ToLower(strings.TrimSpace(status))
	if isExternal {
		if s == "running" {
			return agentKindRunning
		}
	} else {
		switch s {
		case "running", "working", "active":
			return agentKindRunning
		}
	}

	switch s {
	case "max_turns", "fallback_to_native", "timeout", "timed_out", "cancelled", "canceled":
		return agentKindWarn
	case "failed", "error", "crashed":
		return agentKindError
	case "", "completed", "done", "succeeded", "success", "idle":
		return agentKindDone
	default:
		return agentKindOther
	}
}

// nativeStatusIsActivelyRunning reports whether the status is running/working
// (green dot) as opposed to merely "active" (cyan dot).
func nativeStatusIsActivelyRunning(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running", "working":
		return true
	}
	return false
}

func (m Model) renderAgentsSection(w, innerW int) string {
	var (
		nativeActive                                 []AgentEntry
		externalActive                               []ExternalTaskEntry
		runningCount, doneCount, warnCount, errCount int
	)

	for _, sa := range m.snap.Agents.Native {
		switch classifyAgentStatus(sa.Status, false) {
		case agentKindRunning:
			runningCount++
			nativeActive = append(nativeActive, sa)
		case agentKindWarn:
			warnCount++
		case agentKindError:
			errCount++
		case agentKindDone:
			doneCount++
		}
	}

	for _, ext := range m.snap.Agents.External {
		switch classifyAgentStatus(ext.Status, true) {
		case agentKindRunning:
			runningCount++
			externalActive = append(externalActive, ext)
		case agentKindWarn:
			warnCount++
		case agentKindError:
			errCount++
		case agentKindDone:
			doneCount++
		}
	}

	var rows []string

	// 1. Active agents (●): native first, then external. Never folded.
	for _, sa := range nativeActive {
		l1, l2 := m.renderActiveNativeAgent(sa, innerW)
		rows = append(rows, l1, l2)
	}
	for _, ext := range externalActive {
		l1, l2 := m.renderActiveExternalAgent(ext, innerW)
		rows = append(rows, l1, l2)
	}

	// 2. Unified chronological finished agents (newest-first): external first
	// (already sorted UpdatedAt desc), then native (preserving live-session.json
	// newest-first order). Alert/error cards take 2 lines; completed/other take 1 line.
	var finishedItems [][]string
	for _, ext := range m.snap.Agents.External {
		kind := classifyAgentStatus(ext.Status, true)
		switch kind {
		case agentKindRunning:
			continue
		case agentKindWarn, agentKindError:
			l1, l2 := m.renderAlertExternalAgent(ext, innerW)
			finishedItems = append(finishedItems, []string{l1, l2})
		default:
			finishedItems = append(finishedItems, []string{m.renderFinishedExternalAgent(ext, innerW)})
		}
	}
	for _, sa := range m.snap.Agents.Native {
		kind := classifyAgentStatus(sa.Status, false)
		switch kind {
		case agentKindRunning:
			continue
		case agentKindWarn, agentKindError:
			l1, l2 := m.renderAlertNativeAgent(sa, innerW)
			finishedItems = append(finishedItems, []string{l1, l2})
		default:
			finishedItems = append(finishedItems, []string{m.renderFinishedNativeAgent(sa, innerW)})
		}
	}

	visibleFinished := finishedItems
	hiddenCount := 0
	if !m.showAllAgents && len(finishedItems) > maxRecentFinishedAgents {
		hiddenCount = len(finishedItems) - maxRecentFinishedAgents
		visibleFinished = finishedItems[:maxRecentFinishedAgents]
	}
	for _, item := range visibleFinished {
		rows = append(rows, item...)
	}

	// 3. Folding hint / empty state.
	if !m.showAllAgents && hiddenCount > 0 {
		hint := fmt.Sprintf("+%d earlier · press a", hiddenCount)
		rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells(hint, innerW)))
	} else if m.showAllAgents && len(finishedItems) > maxRecentFinishedAgents {
		rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells("showing all · press a to fold", innerW)))
	}

	if len(rows) == 0 {
		rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells("none running", innerW)))
	}

	// 5. Header badge.
	var summaryParts []string
	if doneCount > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("%d✓", doneCount))
	}
	if warnCount > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("%d!", warnCount))
	}
	if errCount > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("%d✗", errCount))
	}
	finishedSummary := strings.Join(summaryParts, " ")

	state := statusline.SanitizeText(m.snap.Agents.State)
	badge := "idle"
	badgeStyle := gentlePalette.muted
	switch {
	case runningCount > 0:
		badge = fmt.Sprintf("%d run", runningCount)
		if finishedSummary != "" {
			badge += " · " + finishedSummary
		}
		badgeStyle = gentlePalette.green
	case state != "" && state != "idle":
		badge = state
		if finishedSummary != "" {
			badge += " · " + finishedSummary
		}
		badgeStyle = gentlePalette.yellow
	case finishedSummary != "":
		badge = "idle · " + finishedSummary
		switch {
		case errCount > 0:
			badgeStyle = gentlePalette.red
		case warnCount > 0:
			badgeStyle = gentlePalette.yellow
		default:
			badgeStyle = gentlePalette.green
		}
	}

	return m.renderSectionBlock(secAgents, badge, badgeStyle, rows, w, innerW)
}

func nativeAgentDisplayLabel(sa AgentEntry) string {
	role := statusline.SanitizeText(sa.Role)
	name := statusline.SanitizeText(sa.Name)
	if role == "" {
		return firstNonEmptyClean(name, "agent")
	}
	if name != "" && (len([]rune(role)) > 40 || strings.Contains(role, "`") || strings.Contains(role, ". ")) {
		return name
	}
	return role
}

func (m Model) renderActiveNativeAgent(sa AgentEntry, innerW int) (string, string) {
	role := nativeAgentDisplayLabel(sa)
	dotStyle := gentlePalette.cyan
	if nativeStatusIsActivelyRunning(sa.Status) {
		dotStyle = gentlePalette.green
	}
	rightMeta := firstNonEmptyClean(formatAgentModelAndEffort(sa.Model, ""), "native")
	l1 := m.renderAgentCardLine("●", dotStyle, role, gentlePalette.text, rightMeta, gentlePalette.muted, innerW)

	detail := firstNonEmptyClean(sa.Model, "agy native")
	if name := statusline.SanitizeText(sa.Name); name != "" && !strings.EqualFold(name, role) {
		detail += " · " + name
	}
	l2 := m.renderAgentDetailLine(detail, gentlePalette.muted, innerW)
	return l1, l2
}

func (m Model) renderActiveExternalAgent(ext ExternalTaskEntry, innerW int) (string, string) {
	role := firstNonEmptyClean(ext.Role, ext.TaskID, "task")

	var elapsed string
	now := m.usageNow()
	switch {
	case !ext.CreatedAt.IsZero():
		elapsed = formatAgentDuration(now.Sub(ext.CreatedAt))
	case !ext.UpdatedAt.IsZero():
		elapsed = formatAgentDuration(now.Sub(ext.UpdatedAt))
	}

	var rightMeta string
	switch {
	case ext.Turns > 0 && elapsed != "":
		rightMeta = fmt.Sprintf("%dt · %s", ext.Turns, elapsed)
	case ext.Turns > 0:
		rightMeta = fmt.Sprintf("%dt", ext.Turns)
	case elapsed != "":
		rightMeta = elapsed
	}
	l1 := m.renderAgentCardLine("●", gentlePalette.green, role, gentlePalette.text, rightMeta, gentlePalette.muted, innerW)

	var detailParts []string
	if prov := statusline.SanitizeText(ext.Provider); prov != "" {
		detailParts = append(detailParts, prov)
	}
	if modelEff := formatAgentModelAndEffort(ext.Model, ext.Effort); modelEff != "" {
		detailParts = append(detailParts, modelEff)
	}
	if ext.SurfaceCount > 0 {
		if ext.SurfaceCount == 1 {
			detailParts = append(detailParts, "1 file")
		} else {
			detailParts = append(detailParts, fmt.Sprintf("%d files", ext.SurfaceCount))
		}
	} else if ext.TotalTokens > 0 {
		detailParts = append(detailParts, formatCompactTokens(ext.TotalTokens)+" tok")
	}
	if len(detailParts) == 0 {
		detailParts = append(detailParts, "external")
	}
	l2 := m.renderAgentDetailLine(strings.Join(detailParts, " · "), gentlePalette.muted, innerW)
	return l1, l2
}

func (m Model) renderAlertExternalAgent(ext ExternalTaskEntry, innerW int) (string, string) {
	role := firstNonEmptyClean(ext.Role, ext.TaskID, "task")
	kind := classifyAgentStatus(ext.Status, true)
	icon, iconStyle := "!", gentlePalette.yellow
	if kind == agentKindError {
		icon, iconStyle = "✗", gentlePalette.red
	}

	stClean := statusline.SanitizeText(ext.Status)
	stLower := strings.ToLower(stClean)
	var rightMeta string
	switch stLower {
	case "max_turns":
		if ext.Turns > 0 {
			rightMeta = fmt.Sprintf("%dt · max", ext.Turns)
		} else {
			rightMeta = "max"
		}
	case "fallback_to_native":
		if ext.Turns > 0 {
			rightMeta = fmt.Sprintf("%dt · native", ext.Turns)
		} else {
			rightMeta = "native"
		}
	case "failed", "error":
		if ext.Turns > 0 {
			rightMeta = fmt.Sprintf("%dt · fail", ext.Turns)
		} else {
			rightMeta = "failed"
		}
	default:
		if ext.Turns > 0 {
			rightMeta = fmt.Sprintf("%dt · %s", ext.Turns, stClean)
		} else {
			rightMeta = stClean
		}
	}
	l1 := m.renderAgentCardLine(icon, iconStyle, role, gentlePalette.text, rightMeta, iconStyle, innerW)

	modelEff := formatAgentModelAndEffort(ext.Model, ext.Effort)
	errDetail := sanitizeExternalTaskError(ext.Error)
	var detail string
	if errDetail != "" {
		if modelEff != "" {
			detail = modelEff + " · " + errDetail
		} else {
			detail = errDetail
		}
	} else {
		var parts []string
		if prov := statusline.SanitizeText(ext.Provider); prov != "" {
			parts = append(parts, prov)
		}
		if modelEff != "" {
			parts = append(parts, modelEff)
		}
		if stClean != "" {
			parts = append(parts, stClean)
		}
		detail = strings.Join(parts, " · ")
	}
	l2 := m.renderAgentDetailLine(detail, gentlePalette.muted, innerW)
	return l1, l2
}

func (m Model) renderAlertNativeAgent(sa AgentEntry, innerW int) (string, string) {
	role := nativeAgentDisplayLabel(sa)
	kind := classifyAgentStatus(sa.Status, false)
	icon, iconStyle := "!", gentlePalette.yellow
	if kind == agentKindError {
		icon, iconStyle = "✗", gentlePalette.red
	}
	stClean := statusline.SanitizeText(sa.Status)
	rightMeta := firstNonEmptyClean(formatAgentModelAndEffort(sa.Model, ""), stClean)
	l1 := m.renderAgentCardLine(icon, iconStyle, role, gentlePalette.text, rightMeta, iconStyle, innerW)

	var parts []string
	parts = append(parts, firstNonEmptyClean(sa.Model, "agy native"))
	if stClean != "" {
		parts = append(parts, stClean)
	}
	l2 := m.renderAgentDetailLine(strings.Join(parts, " · "), gentlePalette.muted, innerW)
	return l1, l2
}

func (m Model) renderFinishedExternalAgent(ext ExternalTaskEntry, innerW int) string {
	kind := classifyAgentStatus(ext.Status, true)
	icon, iconStyle := "✓", gentlePalette.green
	if kind != agentKindDone {
		icon, iconStyle = "○", gentlePalette.muted
	}

	role := firstNonEmptyClean(ext.Role, ext.TaskID, "task")
	left := role
	if kind == agentKindOther {
		if st := statusline.SanitizeText(ext.Status); st != "" {
			left += " (" + st + ")"
		}
	}

	var durStr string
	if ext.DurationSec > 0 {
		durStr = formatAgentDuration(time.Duration(ext.DurationSec) * time.Second)
	}

	var rightMeta string
	modelEff := formatAgentModelAndEffort(ext.Model, ext.Effort)
	if modelEff != "" {
		var cand1, cand2 string
		if ext.Turns > 0 && durStr != "" {
			cand1 = fmt.Sprintf("%s · %dt · %s", modelEff, ext.Turns, durStr)
		}
		switch {
		case durStr != "":
			cand2 = fmt.Sprintf("%s · %s", modelEff, durStr)
		case ext.Turns > 0:
			cand2 = fmt.Sprintf("%s · %dt", modelEff, ext.Turns)
		}
		cand3 := modelEff

		leftW := lipgloss.Width(icon + " " + left)
		switch {
		case cand1 != "" && leftW+2+lipgloss.Width(cand1) <= innerW:
			rightMeta = cand1
		case cand2 != "" && leftW+2+lipgloss.Width(cand2) <= innerW:
			rightMeta = cand2
		case cand2 != "" && innerW-2-lipgloss.Width(cand2) >= 12:
			rightMeta = cand2
		default:
			rightMeta = cand3
		}
	} else {
		if durStr != "" {
			if ext.Turns > 0 {
				rightMeta = fmt.Sprintf("%dt · %s", ext.Turns, durStr)
			} else {
				rightMeta = durStr
			}
		} else {
			rightMeta = fmt.Sprintf("%dt", ext.Turns)
		}
	}

	return m.renderAgentCardLine(icon, iconStyle, left, gentlePalette.text, rightMeta, gentlePalette.muted, innerW)
}

func (m Model) renderFinishedNativeAgent(sa AgentEntry, innerW int) string {
	kind := classifyAgentStatus(sa.Status, false)
	icon, iconStyle := "✓", gentlePalette.green
	if kind != agentKindDone {
		icon, iconStyle = "○", gentlePalette.muted
	}

	left := nativeAgentDisplayLabel(sa)
	if kind == agentKindOther {
		if st := statusline.SanitizeText(sa.Status); st != "" {
			left += " (" + st + ")"
		}
	}
	rightMeta := firstNonEmptyClean(formatAgentModelAndEffort(sa.Model, ""), "native")
	return m.renderAgentCardLine(icon, iconStyle, left, gentlePalette.text, rightMeta, gentlePalette.muted, innerW)
}

func (m Model) renderAgentCardLine(
	icon string,
	iconStyle lipgloss.Style,
	leftPlain string,
	leftStyle lipgloss.Style,
	rightPlain string,
	rightStyle lipgloss.Style,
	innerW int,
) string {
	if innerW <= 0 {
		return ""
	}
	iconW := lipgloss.Width(icon)
	if innerW <= iconW+1 {
		return m.style(iconStyle, truncatePlainCells(icon, innerW))
	}
	prefix := m.style(iconStyle, icon) + " "
	availW := innerW - (iconW + 1)

	if rightPlain == "" || innerW < 18 {
		return prefix + m.style(leftStyle, truncatePlainCells(leftPlain, availW))
	}

	maxRight := availW - 6
	if maxRight < 4 {
		maxRight = availW / 2
	}
	rp := truncatePlainCells(rightPlain, maxRight)
	return prefix + alignLeftRight(
		leftPlain,
		rp,
		availW,
		func(s string) string { return m.style(leftStyle, s) },
		func(s string) string { return m.style(rightStyle, s) },
	)
}

func (m Model) renderAgentDetailLine(detail string, st lipgloss.Style, innerW int) string {
	if innerW <= 2 {
		return ""
	}
	return "  " + m.style(st, truncatePlainCells(detail, innerW-2))
}

func compactEffortTag(effort string) string {
	e := strings.ToLower(strings.TrimSpace(statusline.SanitizeText(effort)))
	switch e {
	case "":
		return ""
	case "low", "lo":
		return "lo"
	case "medium", "med":
		return "med"
	case "high", "hi":
		return "hi"
	case "xhigh", "xhi":
		return "xhi"
	case "max":
		return "max"
	default:
		return e
	}
}

func stripModelEffortSuffix(model string) (base string, embeddedEffort string) {
	s := strings.TrimSpace(model)
	if s == "" {
		return "", ""
	}
	lower := strings.ToLower(s)
	suffixes := []struct {
		suffix string
		effort string
	}{
		{"(xhigh)", "xhigh"},
		{"(high)", "high"},
		{"(medium)", "medium"},
		{"(low)", "low"},
		{"(max)", "max"},
		{"-xhigh", "xhigh"},
		{"-high", "high"},
		{"-medium", "medium"},
		{"-low", "low"},
		{"-max", "max"},
	}
	for _, item := range suffixes {
		if strings.HasSuffix(lower, item.suffix) {
			trimmed := strings.TrimSpace(s[:len(s)-len(item.suffix)])
			return trimmed, item.effort
		}
	}
	return s, ""
}

func formatAgentModelAndEffort(model, effort string) string {
	s := strings.TrimSpace(statusline.SanitizeText(model))
	if s != "" {
		if idx := strings.LastIndex(s, "/"); idx >= 0 && idx+1 < len(s) {
			s = strings.TrimSpace(s[idx+1:])
		}

		lower := strings.ToLower(s)
		if strings.HasPrefix(lower, "gemini ") {
			rest := strings.TrimSpace(s[len("gemini "):])
			if sp := strings.IndexByte(rest, ' '); sp > 0 {
				ver := rest[:sp]
				if ver[0] >= '0' && ver[0] <= '9' {
					if tail := strings.TrimSpace(rest[sp+1:]); tail != "" {
						s = tail
					}
				}
			}
		} else if strings.HasPrefix(lower, "gemini-") {
			rest := s[len("gemini-"):]
			if dash := strings.IndexByte(rest, '-'); dash > 0 && rest[0] >= '0' && rest[0] <= '9' {
				if tail := strings.TrimSpace(rest[dash+1:]); tail != "" {
					s = tail
				}
			}
		}
	}

	base, embeddedEffort := stripModelEffortSuffix(s)
	eff := compactEffortTag(effort)
	if eff == "" {
		eff = compactEffortTag(embeddedEffort)
	}

	switch {
	case base != "" && eff != "":
		return base + " (" + eff + ")"
	case base != "":
		return base
	case eff != "":
		return "(" + eff + ")"
	default:
		return ""
	}
}

func formatShortAgentModel(model string) string {
	return formatAgentModelAndEffort(model, "")
}

func formatAgentDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalSec := int(d.Seconds())
	if totalSec < 60 {
		return fmt.Sprintf("%ds", totalSec)
	}
	totalMin := totalSec / 60
	remSec := totalSec % 60
	if totalMin < 60 {
		if remSec == 0 {
			return fmt.Sprintf("%dm", totalMin)
		}
		return fmt.Sprintf("%dm%02ds", totalMin, remSec)
	}
	hours := totalMin / 60
	remMin := totalMin % 60
	return fmt.Sprintf("%dh%02dm", hours, remMin)
}

func (m Model) renderChangesSection(w, innerW int) string {
	ch := m.snap.Changes
	if errMsg := statusline.SanitizeText(ch.Error); errMsg != "" {
		rows := []string{
			m.style(gentlePalette.yellow, truncatePlainCells(errMsg, innerW)),
		}
		return m.renderSectionBlock(secChanges, "unavailable", gentlePalette.red, rows, w, innerW)
	}

	badge := "clean"
	badgeStyle := gentlePalette.green
	if !ch.Clean && ch.TotalFiles > 0 {
		if ch.TotalFiles == 1 {
			badge = "1 file"
		} else {
			badge = fmt.Sprintf("%d files", ch.TotalFiles)
		}
		badgeStyle = gentlePalette.yellow
	}

	var rows []string
	if ch.Clean || len(ch.Files) == 0 {
		rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells("no captured changes", innerW)))
	} else {
		shown := min(len(ch.Files), maxVisibleChanges)
		for i := 0; i < shown; i++ {
			f := ch.Files[i]
			st := firstNonEmptyClean(f.Status, "M")
			p := statusline.SanitizeText(f.Path)

			// Compute the plain and rendered stat in ONE switch so their widths
			// can never drift apart.
			untracked := (st == "?" || st == "??") && f.Added == 0 && f.Deleted == 0
			trackedZero := f.Added == 0 && f.Deleted == 0

			var statPlain, statRendered string
			switch {
			case untracked:
				statPlain = "new"
				statRendered = m.style(gentlePalette.green, "new")
			case trackedZero:
				statPlain = "±0"
				statRendered = m.style(gentlePalette.muted, "±0")
			default:
				statPlain = fmt.Sprintf("+%d -%d", f.Added, f.Deleted)
				statRendered = m.style(gentlePalette.green, fmt.Sprintf("+%d", f.Added)) + " " + m.style(gentlePalette.red, fmt.Sprintf("-%d", f.Deleted))
			}

			// Reserve status + space + space + statPlain
			fixedW := lipgloss.Width(st) + 2 + lipgloss.Width(statPlain)
			availPath := innerW - fixedW
			if availPath < 4 {
				// Very narrow: omit stats if necessary
				line := truncatePlainCells(st+" "+p, innerW)
				rows = append(rows, m.style(gentlePalette.text, line))
				continue
			}
			truncPath := truncatePathTail(p, availPath)
			leftPlain := st + " " + truncPath

			stStyle := gentlePalette.yellow
			switch st {
			case "A", "?":
				stStyle = gentlePalette.green
			case "D":
				stStyle = gentlePalette.red
			}
			leftRendered := m.style(stStyle, st) + " " + m.style(gentlePalette.text, truncPath)

			gap := innerW - lipgloss.Width(leftPlain) - lipgloss.Width(statPlain)
			if gap < 1 {
				gap = 1
			}
			rows = append(rows, leftRendered+strings.Repeat(" ", gap)+statRendered)
		}

		total := ch.TotalFiles
		if len(ch.Files) > total {
			total = len(ch.Files)
		}
		if total > maxVisibleChanges {
			moreLine := fmt.Sprintf("… +%d more", total-maxVisibleChanges)
			rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells(moreLine, innerW)))
		}
	}

	return m.renderSectionBlock(secChanges, badge, badgeStyle, rows, w, innerW)
}

// visibleTasksView is the result of auto-collapsing completed/older tasks: the
// rows to render plus how many done/open tasks were folded away.
type visibleTasksView struct {
	items      []TaskEntry
	hiddenDone int
	hiddenOpen int
}

// selectVisibleTasks auto-collapses completed/older tasks for checklist
// rendering. Completed tasks are folded away whenever open work exists, and up
// to limit open items are selected prioritizing active work while preserving
// the original chronological order.
func selectVisibleTasks(items []TaskEntry, limit int, showAll bool) visibleTasksView {
	if showAll || limit <= 0 {
		return visibleTasksView{items: items}
	}

	openCount := 0
	doneCount := 0
	for _, it := range items {
		if it.Status == "done" {
			doneCount++
		} else {
			openCount++
		}
	}

	if openCount > 0 {
		selected := make([]bool, len(items))
		count := 0

		mark := func(pred func(string) bool) {
			for i, it := range items {
				if count >= limit {
					return
				}
				if selected[i] {
					continue
				}
				if pred(it.Status) {
					selected[i] = true
					count++
				}
			}
		}

		mark(func(s string) bool { return s == "in_progress" })
		mark(func(s string) bool { return s == "blocked" })
		mark(func(s string) bool { return s != "done" && s != "in_progress" && s != "blocked" })

		out := make([]TaskEntry, 0, limit)
		for i, it := range items {
			if selected[i] {
				out = append(out, it)
			}
		}
		return visibleTasksView{
			items:      out,
			hiddenDone: doneCount,
			hiddenOpen: openCount - len(out),
		}
	}

	if doneCount > 0 {
		// All tasks are done: keep only the most recent one visible and fold
		// every earlier completed task.
		return visibleTasksView{
			items:      items[len(items)-1:],
			hiddenDone: doneCount - 1,
		}
	}

	return visibleTasksView{}
}

func (m Model) renderTasksSection(w, innerW int) string {
	tk := m.snap.Tasks
	rddLabel := statusline.SanitizeText(tk.RDDLabel)
	if rddLabel == "" {
		if m.snap.RDDEnabled {
			rddLabel = "RDD on"
		} else {
			rddLabel = "RDD off"
		}
	}

	// Header badge: compact "done/total" when tasks exist, else the RDD label.
	var badge string
	badgeStyle := gentlePalette.muted
	if tk.Total > 0 {
		badge = fmt.Sprintf("%d/%d", tk.Done, tk.Total)
		switch {
		case tk.Blocked > 0 || tk.RDDBlockers > 0:
			badgeStyle = gentlePalette.red
		case tk.Done == tk.Total:
			badgeStyle = gentlePalette.green
		default:
			badgeStyle = gentlePalette.yellow
		}
	} else {
		badge = rddLabel
		switch {
		case tk.Blocked > 0 || tk.RDDBlockers > 0 || strings.Contains(rddLabel, "✗"):
			badgeStyle = gentlePalette.red
		case strings.Contains(rddLabel, "!") || strings.Contains(rddLabel, "?") || strings.Contains(rddLabel, "…"):
			badgeStyle = gentlePalette.yellow
		case strings.Contains(rddLabel, "✓") || rddLabel == "RDD on":
			badgeStyle = gentlePalette.green
		}
	}

	// Row 1: tasks (live checklist when items are present, else a summary).
	var rows []string
	if len(tk.Items) > 0 {
		view := selectVisibleTasks(tk.Items, maxVisibleTasks, m.showAllTasks)
		availTitle := innerW - 2

		// Top folded line: completed tasks collapsed away.
		if !m.showAllTasks && view.hiddenDone > 0 {
			label := fmt.Sprintf("%d done · press t", view.hiddenDone)
			if len(view.items) == 1 && view.items[0].Status == "done" {
				label = fmt.Sprintf("%d earlier done · press t", view.hiddenDone)
			}
			rows = append(rows, m.style(gentlePalette.green, "✓")+" "+
				m.style(gentlePalette.muted, truncatePlainCells(label, innerW-2)))
		}

		for _, it := range view.items {
			title := truncatePlainCells(statusline.SanitizeText(it.Title), availTitle)
			var icon string
			var iconStyle, textStyle lipgloss.Style
			switch it.Status {
			case "in_progress":
				icon, iconStyle, textStyle = "●", gentlePalette.cyan, gentlePalette.text
			case "blocked":
				icon, iconStyle, textStyle = "!", gentlePalette.red, gentlePalette.red
			case "done":
				icon, iconStyle, textStyle = "✓", gentlePalette.green, gentlePalette.muted
			default:
				icon, iconStyle, textStyle = "○", gentlePalette.yellow, gentlePalette.text
			}
			rows = append(rows, m.style(iconStyle, icon)+" "+m.style(textStyle, title))
		}

		if !m.showAllTasks && view.hiddenOpen > 0 {
			hint := fmt.Sprintf("+%d more · press t", view.hiddenOpen)
			rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells(hint, innerW)))
		} else if m.showAllTasks {
			collapsed := selectVisibleTasks(tk.Items, maxVisibleTasks, false)
			if collapsed.hiddenDone > 0 || collapsed.hiddenOpen > 0 {
				hint := "showing all · press t to fold"
				rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells(hint, innerW)))
			}
		}
	} else if title := statusline.SanitizeText(tk.ActiveTitle); title != "" {
		trunc := truncatePlainCells(title, innerW-2)
		rows = append(rows, m.style(gentlePalette.cyan, "●")+" "+m.style(gentlePalette.text, trunc))
	} else if tk.Total > 0 && tk.Done == tk.Total {
		rows = append(rows, m.renderKeyValRow("tasks", fmt.Sprintf("%d/%d done", tk.Done, tk.Total), gentlePalette.green, innerW))
	} else if tk.Total > 0 {
		rows = append(rows, m.renderKeyValRow("tasks", fmt.Sprintf("%d/%d open", tk.Total-tk.Done, tk.Total), gentlePalette.text, innerW))
	} else {
		rows = append(rows, m.renderKeyValRow("tasks", "none", gentlePalette.muted, innerW))
	}

	// Row 2: rdd (strip the redundant leading "RDD " prefix).
	rddVal := strings.TrimPrefix(rddLabel, "RDD ")
	rddStyle := gentlePalette.green
	switch {
	case tk.Blocked > 0 || tk.RDDBlockers > 0 || strings.Contains(rddLabel, "✗"):
		rddStyle = gentlePalette.red
	case strings.Contains(rddLabel, "!") || strings.Contains(rddLabel, "?") || strings.Contains(rddLabel, "…"):
		rddStyle = gentlePalette.yellow
	case strings.Contains(rddLabel, "✓") || rddLabel == "RDD on":
		rddStyle = gentlePalette.green
	default:
		rddStyle = gentlePalette.muted
	}
	rows = append(rows, m.renderKeyValRow("rdd", rddVal, rddStyle, innerW))

	// Row 3: blockers (if any).
	if tk.Blocked > 0 && tk.RDDBlockers > 0 {
		msg := fmt.Sprintf("! %d blocked · %d RDD blocker(s)", tk.Blocked, tk.RDDBlockers)
		rows = append(rows, m.style(gentlePalette.red, truncatePlainCells(msg, innerW)))
	} else if tk.Blocked > 0 {
		msg := fmt.Sprintf("! %d blocked", tk.Blocked)
		rows = append(rows, m.style(gentlePalette.red, truncatePlainCells(msg, innerW)))
	} else if tk.RDDBlockers > 0 {
		msg := fmt.Sprintf("! %d RDD blocker(s)", tk.RDDBlockers)
		rows = append(rows, m.style(gentlePalette.red, truncatePlainCells(msg, innerW)))
	}

	return m.renderSectionBlock(secTasks, badge, badgeStyle, rows, w, innerW)
}

func (m Model) renderStatsSection(w, innerW int) string {
	st := m.snap.Stats
	costBadge := formatCostUSD(st.TotalCostUSD, st.CostEstimated)
	badgeStyle := gentlePalette.magenta
	if st.TotalCostUSD <= 0 {
		badgeStyle = gentlePalette.muted
	}

	var rows []string

	// profile
	profile := firstNonEmptyClean(st.Profile, m.snap.ActiveProfile, "-")
	rows = append(rows, m.renderKeyValRow("profile", profile, gentlePalette.cyan, innerW))

	// spent + turns
	rows = append(rows, m.renderKeyValWithRight("spent", costBadge, fmt.Sprintf("%d turns", st.Turns), gentlePalette.magenta, gentlePalette.muted, innerW))

	// ctx % + mini progress bar (when available)
	if st.ContextUsedPct != nil && !math.IsNaN(*st.ContextUsedPct) && !math.IsInf(*st.ContextUsedPct, 0) {
		pctF := math.Max(0, math.Min(100, *st.ContextUsedPct))
		pct := int(math.Round(pctF))
		ctxStyle := gentlePalette.green
		if pct >= 85 {
			ctxStyle = gentlePalette.red
		} else if pct >= 65 {
			ctxStyle = gentlePalette.yellow
		}
		ctxVal := renderContextBar(pct, 8)
		// Fall back to the bare percentage when the bar would not fit.
		if lipgloss.Width(ctxVal) > innerW-9 {
			ctxVal = fmt.Sprintf("%d%%", pct)
		}
		rows = append(rows, m.renderKeyValRow("ctx", ctxVal, ctxStyle, innerW))
	}

	// tokens
	tokVal := fmt.Sprintf("in %s · out %s", formatCompactTokens(st.NewInputTokens), formatCompactTokens(st.OutputTokens))
	rows = append(rows, m.renderKeyValRow("tokens", tokVal, gentlePalette.text, innerW))

	// cache
	hitPct := int(math.Round(st.CacheHitPct))
	cacheVal := fmt.Sprintf("%d%% hit · %s read", hitPct, formatCompactTokens(st.CacheReadTokens))
	rows = append(rows, m.renderKeyValRow("cache", cacheVal, gentlePalette.text, innerW))

	// tools
	toolsVal := fmt.Sprintf("%d calls", st.ToolCalls)
	rows = append(rows, m.renderKeyValRow("tools", toolsVal, gentlePalette.text, innerW))

	// Per-model breakdown (up to 6)
	if len(st.Models) > 0 {
		rows = append(rows, m.style(gentlePalette.border, strings.Repeat("─", innerW)))
		shown := min(len(st.Models), maxVisibleModels)
		for i := 0; i < shown; i++ {
			ms := st.Models[i]
			modelName := formatDisplayModelName(firstNonEmptyClean(ms.Model, ms.MatchedKey, "unknown"))
			right := fmt.Sprintf("%dt · %s", ms.Turns, formatCostUSD(ms.CostUSD, st.CostEstimated))
			rows = append(rows, alignLeftRight(
				modelName,
				right,
				innerW,
				func(s string) string { return m.style(gentlePalette.cyan, s) },
				func(s string) string { return m.style(gentlePalette.muted, s) },
			))
		}
	}

	return m.renderSectionBlock(secStats, costBadge, badgeStyle, rows, w, innerW)
}

func (m Model) renderIntegrationsSection(w, innerW int) string {
	items := m.snap.Integrations.Items
	badge := fmt.Sprintf("%d", len(items))
	badgeStyle := gentlePalette.muted
	if len(items) > 0 {
		readyCount := 0
		for _, it := range items {
			if it.Ready {
				readyCount++
			}
		}
		if readyCount == len(items) {
			badgeStyle = gentlePalette.green
		} else if readyCount > 0 {
			badgeStyle = gentlePalette.yellow
		}
	}

	var rows []string
	if len(items) == 0 {
		rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells("none configured", innerW)))
	} else {
		for _, it := range items {
			name := firstNonEmptyClean(it.Name, "integration")
			detail := statusline.SanitizeText(it.Detail)
			dotStyle := gentlePalette.yellow
			if it.Ready {
				dotStyle = gentlePalette.green
			}
			label := name
			if detail != "" {
				label = name + " · " + detail
			}
			label = truncatePlainCells(label, innerW-2)
			rows = append(rows, m.style(dotStyle, "●")+" "+m.style(gentlePalette.text, label))
		}
	}

	return m.renderSectionBlock(secIntegrations, badge, badgeStyle, rows, w, innerW)
}

func (m Model) usageNow() time.Time {
	if m.opts.Now != nil {
		return m.opts.Now()
	}
	return time.Now()
}

func (m Model) renderUsageSection(w, innerW int) string {
	u := m.snap.Usage

	if m.opts.DisableUsage {
		rows := []string{
			m.style(gentlePalette.muted, truncatePlainCells("Disabled (--no-usage)", innerW)),
		}
		return m.renderSectionBlock(secUsage, "off", gentlePalette.muted, rows, w, innerW)
	}

	if u.Loading && !u.Available {
		rows := []string{
			m.style(gentlePalette.muted, truncatePlainCells("Fetching agy quota…", innerW)),
		}
		return m.renderSectionBlock(secUsage, "loading…", gentlePalette.muted, rows, w, innerW)
	}

	if !u.Available {
		if errMsg := statusline.SanitizeText(u.Error); errMsg != "" {
			rows := []string{
				m.style(gentlePalette.yellow, truncatePlainCells(errMsg, innerW)),
			}
			return m.renderSectionBlock(secUsage, "err", gentlePalette.yellow, rows, w, innerW)
		}
		rows := []string{
			m.style(gentlePalette.muted, truncatePlainCells("No account quota data", innerW)),
		}
		return m.renderSectionBlock(secUsage, "n/a", gentlePalette.muted, rows, w, innerW)
	}

	lowestPct := -1
	for _, g := range u.Groups {
		for _, b := range g.Buckets {
			if b.Disabled || b.RemainingFraction == nil {
				continue
			}
			pct := int(math.Round(clamp01(*b.RemainingFraction) * 100))
			if lowestPct < 0 || pct < lowestPct {
				lowestPct = pct
			}
		}
	}

	badge := "ok"
	badgeStyle := gentlePalette.green
	if lowestPct >= 0 {
		badge = fmt.Sprintf("%d%%", lowestPct)
		badgeStyle = usagePctStyle(lowestPct)
	}

	now := m.usageNow()

	// Pre-scan active buckets across all groups to compute aligned bar width.
	maxLeftW := 0
	maxMetaW := 0
	for _, g := range u.Groups {
		for _, b := range g.Buckets {
			if b.Disabled || b.RemainingFraction == nil {
				continue
			}
			leftPlain := "  " + compactUsageWindowLabel(b)
			if lw := lipgloss.Width(leftPlain); lw > maxLeftW {
				maxLeftW = lw
			}
			pct := int(math.Round(clamp01(*b.RemainingFraction) * 100))
			pctPart := fmt.Sprintf("%d%%", pct)
			metaPlain := pctPart
			if cd := formatResetCountdown(b.ResetTime, now); cd != "" {
				metaPlain = pctPart + " · " + cd
			}
			if mw := lipgloss.Width(metaPlain); mw > maxMetaW {
				maxMetaW = mw
			}
		}
	}

	sharedBarW := innerW - maxLeftW - maxMetaW - 3
	if sharedBarW < 4 {
		sharedBarW = innerW - maxLeftW - maxMetaW - 2
	}

	var rows []string

	for _, g := range u.Groups {
		groupName := firstNonEmptyClean(g.Name, "Quota")
		rows = append(rows, m.style(gentlePalette.cyan, truncatePlainCells(groupName, innerW)))

		for _, b := range g.Buckets {
			label := compactUsageWindowLabel(b)
			if b.Disabled || b.RemainingFraction == nil {
				rowText := truncatePlainCells("  "+label+"  disabled", innerW)
				rows = append(rows, m.style(gentlePalette.muted, rowText))
				continue
			}

			pct := int(math.Round(clamp01(*b.RemainingFraction) * 100))
			pctStyle := usagePctStyle(pct)
			cd := formatResetCountdown(b.ResetTime, now)

			pctPart := fmt.Sprintf("%d%%", pct)
			metaPlain := pctPart
			if cd != "" {
				metaPlain = pctPart + " · " + cd
			}

			leftPlain := "  " + label

			if sharedBarW >= 4 {
				leftPadded := padRightCells(leftPlain, maxLeftW)
				filled := int(math.Round(float64(pct) / 100.0 * float64(sharedBarW)))
				if filled < 0 {
					filled = 0
				} else if filled > sharedBarW {
					filled = sharedBarW
				}
				empty := sharedBarW - filled

				var barRendered strings.Builder
				if filled > 0 {
					barRendered.WriteString(m.style(pctStyle, strings.Repeat("━", filled)))
				}
				if empty > 0 {
					barRendered.WriteString(m.style(gentlePalette.muted, strings.Repeat("─", empty)))
				}

				gap := innerW - lipgloss.Width(leftPadded) - 1 - sharedBarW - lipgloss.Width(metaPlain)
				if gap < 1 {
					gap = 1
				}

				metaRendered := m.style(pctStyle, pctPart)
				if cd != "" {
					metaRendered += m.style(gentlePalette.muted, " · "+cd)
				}

				rows = append(rows, m.style(gentlePalette.text, leftPadded)+" "+barRendered.String()+strings.Repeat(" ", gap)+metaRendered)
			} else {
				rows = append(rows, alignLeftRight(
					leftPlain,
					metaPlain,
					innerW,
					func(s string) string { return m.style(gentlePalette.text, s) },
					func(s string) string {
						if cd != "" && s == metaPlain {
							return m.style(pctStyle, pctPart) + m.style(gentlePalette.muted, " · "+cd)
						}
						return m.style(pctStyle, s)
					},
				))
			}
		}
	}

	if u.CreditsAvailable && u.RemainingCredits > 0 {
		if len(u.Groups) > 0 {
			rows = append(rows, m.style(gentlePalette.border, strings.Repeat("─", innerW)))
		}
		creditsStr := formatCredits(u.RemainingCredits)
		rows = append(rows, alignLeftRight(
			"AI credits",
			creditsStr,
			innerW,
			func(s string) string { return m.style(gentlePalette.muted, s) },
			func(s string) string { return m.style(gentlePalette.green, s) },
		))
	}

	if errMsg := statusline.SanitizeText(u.Error); errMsg != "" {
		rows = append(rows, m.style(gentlePalette.yellow, truncatePlainCells("! stale: "+errMsg, innerW)))
	}

	if len(rows) == 0 {
		rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells("No active quota buckets", innerW)))
	}

	return m.renderSectionBlock(secUsage, badge, badgeStyle, rows, w, innerW)
}

func clamp01(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, -1) || f <= 0 {
		return 0
	}
	if math.IsInf(f, 1) || f >= 1 {
		return 1
	}
	return f
}

func usagePctStyle(pct int) lipgloss.Style {
	switch {
	case pct >= 50:
		return gentlePalette.green
	case pct >= 20:
		return gentlePalette.yellow
	default:
		return gentlePalette.red
	}
}

func compactUsageWindowLabel(b UsageBucket) string {
	raw := firstNonEmptyClean(b.Window, b.Name, b.ID, "quota")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "weekly", "week", "7d", "1w":
		return "wk"
	case "5h":
		return "5h"
	case "daily", "day", "1d", "24h":
		return "1d"
	default:
		return raw
	}
}

func formatResetCountdown(resetTime, now time.Time) string {
	if resetTime.IsZero() || resetTime.Unix() <= 0 {
		return ""
	}
	diff := resetTime.Sub(now)
	if diff <= 0 {
		return "now"
	}
	if diff >= 24*time.Hour {
		days := int(diff / (24 * time.Hour))
		hours := int((diff % (24 * time.Hour)) / time.Hour)
		return fmt.Sprintf("%dd%dh", days, hours)
	}
	if diff >= time.Hour {
		hours := int(diff / time.Hour)
		mins := int((diff % time.Hour) / time.Minute)
		return fmt.Sprintf("%dh%dm", hours, mins)
	}
	if diff >= time.Minute {
		mins := int(diff / time.Minute)
		return fmt.Sprintf("%dm", mins)
	}
	return "<1m"
}

func formatCredits(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return "0"
	}
	rounded := math.Round(v*100) / 100
	if math.Abs(rounded-math.Round(rounded)) < 1e-9 {
		return fmt.Sprintf("%.0f", rounded)
	}
	s := fmt.Sprintf("%.2f", rounded)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	return s
}

func (m Model) renderKeyValRow(key, val string, valStyle lipgloss.Style, innerW int) string {
	prefix := fmt.Sprintf("%-9s", key)
	availVal := innerW - lipgloss.Width(prefix)
	if availVal <= 0 {
		return m.style(gentlePalette.muted, truncatePlainCells(key, innerW))
	}
	truncVal := truncatePlainCells(val, availVal)
	return m.style(gentlePalette.muted, prefix) + m.style(valStyle, truncVal)
}

// renderKeyValWithRight renders "key + val ... right" with the key muted, val
// in valStyle, and right-aligned content in rightStyle.
func (m Model) renderKeyValWithRight(key, val, right string, valStyle, rightStyle lipgloss.Style, innerW int) string {
	prefix := fmt.Sprintf("%-9s", key)
	if lipgloss.Width(prefix) >= innerW {
		return m.style(gentlePalette.muted, truncatePlainCells(key, innerW))
	}
	leftPlain := prefix + val
	return alignLeftRight(
		leftPlain,
		right,
		innerW,
		func(s string) string {
			// Style the (possibly truncated) argument, never an untruncated
			// captured value: this keeps rendered width == plain width so the
			// section border can never overflow.
			if strings.HasPrefix(s, prefix) {
				return m.style(gentlePalette.muted, prefix) + m.style(valStyle, strings.TrimPrefix(s, prefix))
			}
			return m.style(gentlePalette.muted, s)
		},
		func(s string) string { return m.style(rightStyle, s) },
	)
}

// renderContextBar renders a mini progress bar plus percentage, e.g.
// "▰▰▱▱▱▱▱▱ 25%".
func renderContextBar(pct int, barWidth int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	if barWidth <= 0 {
		return fmt.Sprintf("%d%%", pct)
	}
	filled := int(math.Round(float64(pct) / 100.0 * float64(barWidth)))
	if filled > barWidth {
		filled = barWidth
	}
	empty := barWidth - filled
	return strings.Repeat("▰", filled) + strings.Repeat("▱", empty) + fmt.Sprintf(" %d%%", pct)
}

// formatDisplayModelName shortens trailing effort suffixes for TUI display only
// (never mutates the Snapshot).
func formatDisplayModelName(name string) string {
	if name == "" {
		return name
	}
	lower := strings.ToLower(name)
	replacements := []struct {
		suffix string
		short  string
	}{
		{"-xhigh", " (xh)"},
		{"-high", " (hi)"},
		{"-medium", " (med)"},
		{"-low", " (lo)"},
	}
	for _, r := range replacements {
		if strings.HasSuffix(lower, r.suffix) {
			base := name[:len(name)-len(r.suffix)]
			return base + r.short
		}
	}
	return name
}

func alignLeftRight(leftPlain, rightPlain string, width int, renderLeft, renderRight func(string) string) string {
	if width <= 0 {
		return ""
	}
	rw := lipgloss.Width(rightPlain)
	if rw >= width {
		r := truncatePlainCells(rightPlain, width)
		return padRightCells(renderRight(r), width)
	}

	availLeft := width - rw - 1
	if availLeft <= 0 {
		r := truncatePlainCells(rightPlain, width)
		return padRightCells(renderRight(r), width)
	}

	l := truncatePlainCells(leftPlain, availLeft)
	lw := lipgloss.Width(l)
	gap := width - lw - rw
	if gap < 1 {
		gap = 1
	}
	return renderLeft(l) + strings.Repeat(" ", gap) + renderRight(rightPlain)
}

func padRightCells(s string, targetW int) string {
	w := lipgloss.Width(s)
	if w >= targetW {
		return s
	}
	return s + strings.Repeat(" ", targetW-w)
}

func truncatePlainCells(s string, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= maxW {
		return s
	}
	if maxW == 1 {
		return "…"
	}
	limit := maxW - 1
	var b strings.Builder
	curW := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		rw := lipgloss.Width(string(r))
		if curW+rw > limit {
			break
		}
		b.WriteRune(r)
		curW += rw
		i += size
	}
	b.WriteString("…")
	return b.String()
}

func truncatePathTail(p string, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	if lipgloss.Width(p) <= maxW {
		return p
	}
	if maxW == 1 {
		return "…"
	}
	limit := maxW - 1
	runes := []rune(p)
	var tail []rune
	curW := 0
	for i := len(runes) - 1; i >= 0; i-- {
		rw := lipgloss.Width(string(runes[i]))
		if curW+rw > limit {
			break
		}
		tail = append(tail, runes[i])
		curW += rw
	}
	// Reverse tail
	for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
		tail[i], tail[j] = tail[j], tail[i]
	}
	return "…" + string(tail)
}

func firstNonEmptyClean(values ...string) string {
	for _, v := range values {
		if c := statusline.SanitizeText(v); c != "" {
			return c
		}
	}
	return ""
}

func formatCostUSD(usd float64, estimated bool) string {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd <= 0 {
		return "$0.00"
	}
	prefix := ""
	if estimated {
		prefix = "~"
	}
	if usd >= 0.01 {
		return fmt.Sprintf("%s$%.2f", prefix, usd)
	}
	return fmt.Sprintf("%s$%.4f", prefix, usd)
}

func formatCompactTokens(n int64) string {
	if n <= 0 {
		return "0"
	}
	if n < 1_000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 1_000_000 {
		val := float64(n) / 1_000.0
		if n >= 100_000 {
			return fmt.Sprintf("%.0fk", val)
		}
		s := fmt.Sprintf("%.1fk", val)
		return strings.Replace(s, ".0k", "k", 1)
	}
	if n < 1_000_000_000 {
		val := float64(n) / 1_000_000.0
		if n >= 100_000_000 {
			return fmt.Sprintf("%.0fM", val)
		}
		s := fmt.Sprintf("%.1fM", val)
		return strings.Replace(s, ".0M", "M", 1)
	}
	val := float64(n) / 1_000_000_000.0
	s := fmt.Sprintf("%.1fB", val)
	return strings.Replace(s, ".0B", "B", 1)
}
