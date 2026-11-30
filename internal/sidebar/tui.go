package sidebar

import (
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
	maxVisibleChanges      = 8
	maxVisibleModels       = 6
)

const (
	secAgents = iota
	secChanges
	secTasks
	secStats
	secIntegrations
	sectionCount
)

var sectionTitles = [sectionCount]string{
	"AGENTS",
	"CHANGES",
	"TASKS & RDD",
	"STATS",
	"INTEGRATIONS",
}

// TUIOptions configures the Bubbletea sidebar TUI and static renderer.
type TUIOptions struct {
	Workspace string
	HomeDir   string
	SessionID string
	Interval  time.Duration
	NoColor   bool
}

type tickMsg time.Time

type snapshotMsg struct {
	snap            Snapshot
	includedGitDiff bool
}

// Model is the Bubble Tea model for the live odd-agy sidebar.
type Model struct {
	opts       TUIOptions
	snap       Snapshot
	cache      *TranscriptCache
	cursor     int
	collapsed  [sectionCount]bool
	width      int
	height     int
	tickCount  int
	collecting bool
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
	return Model{
		opts:  opts,
		snap:  snap,
		cache: cache,
		width: defaultSidebarWidth,
	}
}

// Run launches the interactive Bubble Tea sidebar in alt-screen mode.
func Run(opts TUIOptions) error {
	p := tea.NewProgram(NewModel(opts), tea.WithAltScreen())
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
	return m.View()
}

// Init implements tea.Model.
func (m Model) Init() tea.Cmd {
	return scheduleTick(m.opts.Interval)
}

func scheduleTick(interval time.Duration) tea.Cmd {
	return tea.Tick(interval, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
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
		return m, nil

	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyCtrlC:
			return m, tea.Quit
		case tea.KeyUp:
			if m.cursor > 0 {
				m.cursor--
			}
			return m, nil
		case tea.KeyDown:
			if m.cursor < sectionCount-1 {
				m.cursor++
			}
			return m, nil
		case tea.KeyEnter, tea.KeySpace:
			m.collapsed[m.cursor] = !m.collapsed[m.cursor]
			return m, nil
		}

		switch msg.String() {
		case "q":
			return m, tea.Quit
		case "k":
			if m.cursor > 0 {
				m.cursor--
			}
		case "j":
			if m.cursor < sectionCount-1 {
				m.cursor++
			}
		case "1", "2", "3", "4", "5":
			idx := int(msg.String()[0] - '1')
			m.cursor = idx
			m.collapsed[idx] = !m.collapsed[idx]
		case "r":
			if !m.collecting {
				m.collecting = true
				return m, collectCmd(m.opts.Workspace, m.opts.HomeDir, m.opts.SessionID, m.cache, true)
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
		if !msg.includedGitDiff {
			msg.snap.Changes = m.snap.Changes
		}
		m.snap = msg.snap
		return m, nil
	}

	return m, nil
}

// View implements tea.Model.
func (m Model) View() string {
	w := m.effectiveWidth()
	innerW := w - 4 // "│ " + content + " │"

	var b strings.Builder

	// Top bar
	b.WriteString(m.renderTopBar(w))
	b.WriteByte('\n')

	// 5 collapsible sections
	b.WriteString(m.renderAgentsSection(w, innerW))
	b.WriteByte('\n')
	b.WriteString(m.renderChangesSection(w, innerW))
	b.WriteByte('\n')
	b.WriteString(m.renderTasksSection(w, innerW))
	b.WriteByte('\n')
	b.WriteString(m.renderStatsSection(w, innerW))
	b.WriteByte('\n')
	b.WriteString(m.renderIntegrationsSection(w, innerW))
	b.WriteByte('\n')

	// Bottom key hint
	hint := truncatePlainCells("↑↓ nav · 1-5/⏎ fold · r refresh · q quit", w)
	b.WriteString(m.style(gentlePalette.muted, hint))
	b.WriteByte('\n')

	return b.String()
}

func (m Model) effectiveWidth() int {
	if m.width <= 0 {
		return defaultSidebarWidth
	}
	if m.width < minSidebarWidth {
		return minSidebarWidth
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
	tl, hBar, tr, vBar, bl, br := "╭", "─", "╮", "│", "╰", "╯"
	if focused {
		headerStyle = gentlePalette.secFocus
		borderStyle = gentlePalette.borderFocus
		tl, hBar, tr, vBar, bl, br = "┏", "━", "┓", "┃", "┗", "┛"
	}

	headerLine := alignLeftRight(
		leftPlain,
		badgePlain,
		innerW,
		func(s string) string { return m.style(headerStyle, s) },
		func(s string) string { return m.style(badgeStyle, s) },
	)

	var lines []string
	lines = append(lines, m.style(borderStyle, tl+strings.Repeat(hBar, w-2)+tr))
	lines = append(lines, m.style(borderStyle, vBar+" ")+headerLine+m.style(borderStyle, " "+vBar))

	if !collapsed {
		for _, body := range bodyLines {
			padded := padRightCells(body, innerW)
			lines = append(lines, m.style(borderStyle, vBar+" ")+padded+m.style(borderStyle, " "+vBar))
		}
	}

	lines = append(lines, m.style(borderStyle, bl+strings.Repeat(hBar, w-2)+br))
	return strings.Join(lines, "\n")
}

func (m Model) renderAgentsSection(w, innerW int) string {
	runningCount := 0
	for _, sa := range m.snap.Agents.Native {
		if strings.EqualFold(statusline.SanitizeText(sa.Status), "running") {
			runningCount++
		}
	}
	for _, ext := range m.snap.Agents.External {
		if strings.EqualFold(statusline.SanitizeText(ext.Status), "running") {
			runningCount++
		}
	}

	state := statusline.SanitizeText(m.snap.Agents.State)
	badge := "idle"
	badgeStyle := gentlePalette.muted
	switch {
	case runningCount > 0:
		badge = fmt.Sprintf("%d running", runningCount)
		badgeStyle = gentlePalette.green
	case state != "" && state != "idle":
		badge = state
		badgeStyle = gentlePalette.yellow
	}

	var rows []string
	for _, sa := range m.snap.Agents.Native {
		role := firstNonEmptyClean(sa.Role, sa.Name, "agent")
		st := firstNonEmptyClean(sa.Status, "active")
		dotStyle := gentlePalette.cyan
		dot := "●"
		if strings.EqualFold(st, "running") {
			dotStyle = gentlePalette.green
		} else if !strings.EqualFold(st, "active") {
			dot = "○"
			dotStyle = gentlePalette.muted
		}
		text := fmt.Sprintf("%s · agy (%s)", role, st)
		text = truncatePlainCells(text, innerW-2)
		rows = append(rows, m.style(dotStyle, dot)+" "+m.style(gentlePalette.text, text))
	}
	for _, ext := range m.snap.Agents.External {
		role := firstNonEmptyClean(ext.Role, ext.TaskID, "task")
		prov := firstNonEmptyClean(ext.Provider, "external")
		st := statusline.SanitizeText(ext.Status)
		dotStyle := gentlePalette.green
		dot := "●"
		if !strings.EqualFold(st, "running") {
			dot = "○"
			dotStyle = gentlePalette.muted
		}
		text := fmt.Sprintf("%s · %s (%dt)", role, prov, ext.Turns)
		text = truncatePlainCells(text, innerW-2)
		rows = append(rows, m.style(dotStyle, dot)+" "+m.style(gentlePalette.text, text))
	}
	if len(rows) == 0 {
		rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells("none running", innerW)))
	}

	return m.renderSectionBlock(secAgents, badge, badgeStyle, rows, w, innerW)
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
		badge = fmt.Sprintf("%d files", ch.TotalFiles)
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
			statPlain := fmt.Sprintf("+%d -%d", f.Added, f.Deleted)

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
			statRendered := m.style(gentlePalette.green, fmt.Sprintf("+%d", f.Added)) + " " + m.style(gentlePalette.red, fmt.Sprintf("-%d", f.Deleted))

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

	badge := rddLabel
	if tk.Total > 0 {
		badge = fmt.Sprintf("%d/%d · %s", tk.Done, tk.Total, rddLabel)
	}

	badgeStyle := gentlePalette.muted
	switch {
	case tk.Blocked > 0 || tk.RDDBlockers > 0 || strings.Contains(rddLabel, "✗"):
		badgeStyle = gentlePalette.red
	case strings.Contains(rddLabel, "!") || strings.Contains(rddLabel, "?") || strings.Contains(rddLabel, "…"):
		badgeStyle = gentlePalette.yellow
	case strings.Contains(rddLabel, "✓") || rddLabel == "RDD on":
		badgeStyle = gentlePalette.green
	}

	var rows []string
	if title := statusline.SanitizeText(tk.ActiveTitle); title != "" {
		trunc := truncatePlainCells(title, innerW-2)
		rows = append(rows, m.style(gentlePalette.cyan, "●")+" "+m.style(gentlePalette.text, trunc))
	} else if tk.Total > 0 {
		if tk.Done == tk.Total {
			rows = append(rows, m.style(gentlePalette.green, truncatePlainCells("all tasks done", innerW)))
		} else {
			msg := fmt.Sprintf("%d/%d tasks open", tk.Total-tk.Done, tk.Total)
			rows = append(rows, m.style(gentlePalette.text, truncatePlainCells(msg, innerW)))
		}
	} else {
		rows = append(rows, m.style(gentlePalette.muted, truncatePlainCells("no active tasks", innerW)))
	}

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
	spentLeft := "spent    " + costBadge
	turnsRight := fmt.Sprintf("%d turns", st.Turns)
	rows = append(rows, alignLeftRight(
		spentLeft,
		turnsRight,
		innerW,
		func(s string) string {
			if strings.HasPrefix(s, "spent    ") {
				val := strings.TrimPrefix(s, "spent    ")
				return m.style(gentlePalette.muted, "spent    ") + m.style(gentlePalette.magenta, val)
			}
			return m.style(gentlePalette.text, s)
		},
		func(s string) string { return m.style(gentlePalette.muted, s) },
	))

	// ctx % (when available)
	if st.ContextUsedPct != nil && !math.IsNaN(*st.ContextUsedPct) && !math.IsInf(*st.ContextUsedPct, 0) {
		pctF := math.Max(0, math.Min(100, *st.ContextUsedPct))
		pct := int(math.Round(pctF))
		ctxStyle := gentlePalette.green
		if pct >= 85 {
			ctxStyle = gentlePalette.red
		} else if pct >= 65 {
			ctxStyle = gentlePalette.yellow
		}
		rows = append(rows, m.renderKeyValRow("ctx", fmt.Sprintf("%d%%", pct), ctxStyle, innerW))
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
		shown := min(len(st.Models), maxVisibleModels)
		for i := 0; i < shown; i++ {
			ms := st.Models[i]
			modelName := firstNonEmptyClean(ms.Model, ms.MatchedKey, "unknown")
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

func (m Model) renderKeyValRow(key, val string, valStyle lipgloss.Style, innerW int) string {
	prefix := fmt.Sprintf("%-9s", key)
	availVal := innerW - lipgloss.Width(prefix)
	if availVal <= 0 {
		return m.style(gentlePalette.muted, truncatePlainCells(key, innerW))
	}
	truncVal := truncatePlainCells(val, availVal)
	return m.style(gentlePalette.muted, prefix) + m.style(valStyle, truncVal)
}

func alignLeftRight(leftPlain, rightPlain string, width int, renderLeft, renderRight func(string) string) string {
	if width <= 0 {
		return ""
	}
	rw := lipgloss.Width(rightPlain)
	if rw >= width {
		r := truncatePlainCells(rightPlain, width)
		return renderRight(r)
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
