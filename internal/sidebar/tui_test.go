package sidebar

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/Nathanael-Huaman/odd-agy/internal/statusline"
)

func sendSidebarKey(t *testing.T, m Model, msg tea.KeyMsg) (Model, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(msg)
	updated, ok := next.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want sidebar.Model", next)
	}
	return updated, cmd
}

func sidebarKeyRune(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}

func setupSidebarTestRepo(t *testing.T) (repo string, home string, sessionUUID string) {
	t.Helper()
	repo = t.TempDir()
	home = t.TempDir()
	sessionUUID = "11111111-2222-3333-4444-555555555555"

	oddDir := filepath.Join(repo, ".agents", "odd")
	if err := os.MkdirAll(oddDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oddDir, "config.json"), []byte(`{"schemaVersion":1,"delegationMode":"full-delegation","rddEnabled":true,"installMode":"local","binaryCommand":"odd-agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oddDir, "profiles.json"), []byte(`{"schemaVersion":1,"activeProfile":"deepseek-hybrid","providers":{},"profiles":{"deepseek-hybrid":{"roles":{}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agents", "mcp_config.json"), []byte(`{"mcpServers":{"odd-agy":{"command":"odd-agy","args":["mcp"]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := exec.LookPath("git"); err == nil {
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repo
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
		}
		runGit("init")
		runGit("config", "user.email", "test@example.com")
		runGit("config", "user.name", "Test")
		runGit("checkout", "-b", "feat/sidebar-ui")
		if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", ".")
		runGit("commit", "-m", "init")
		// Modified tracked file (+2/-1) and untracked file
		if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n\nfunc main() {\n\tprintln(1)\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Transcript with 2 models, cache hits, tool calls
	tPath, ok := TranscriptPath(home, sessionUUID)
	if !ok {
		t.Fatal("TranscriptPath")
	}
	if err := os.MkdirAll(filepath.Dir(tPath), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":1000000,"cache_read_tokens":2000000,"output_tokens":100000,"tool_calls":[{},{"name":"b"}]}`,
		`{"type":"PLANNER_RESPONSE","model":"claude-opus-5-5-high","input_tokens":500000,"cache_read_tokens":1000000,"output_tokens":50000,"tool_calls":[{}]}`,
		"",
	}, "\n")
	if err := os.WriteFile(tPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	// Live session for context % and subagent
	usedPct := 42.0
	gitDir := filepath.Join(repo, ".git")
	if _, err := os.Stat(gitDir); err != nil {
		gitDir = ""
	}
	statusline.WriteLiveSessionBestEffort(statusline.Payload{
		ConversationID: sessionUUID,
		AgentState:     "working",
		Model:          &statusline.ModelInfo{ID: "gemini-4-neon", DisplayName: "Gemini 4 Neon"},
		Subagents: []statusline.SubagentInfo{
			{Name: "sub-1", Role: "explore", Model: "flash", Status: "running"},
		},
		ContextWindow: &statusline.ContextWindowInfo{UsedPercentage: &usedPct},
	}, gitDir, repo)

	// Todos
	stateDir := filepath.Join(repo, ".agents", "odd", ".state")
	if gitDir != "" {
		stateDir = filepath.Join(gitDir, "odd-agy")
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "todo.json"), []byte(`{"tasks":[{"id":1,"title":"Setup","status":"done"},{"id":2,"title":"Build sidebar view","status":"in_progress"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	return repo, home, sessionUUID
}

func TestSidebarAllSectionsExpandedByDefault(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		DisableUsage: true,
		NoColor:      true,
	})

	for i, c := range m.collapsed {
		if c {
			t.Fatalf("section %d collapsed by default, want all expanded", i)
		}
	}

	view := m.View()
	for _, want := range []string{
		"▾ AGENTS",
		"▾ CHANGES",
		"▾ TASKS & RDD",
		"▾ STATS",
		"▾ INTEGRATIONS",
		"▾ AGY USAGE",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected expanded header %q in view:\n%s", want, view)
		}
	}
}

func TestSidebarNavigationCollapseRefreshQuitAndResize(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		Interval:     50 * time.Millisecond, // should clamp to >= 250ms
		DisableUsage: true,
		NoColor:      true,
	})

	if m.opts.Interval < 250*time.Millisecond {
		t.Fatalf("Interval = %v, want >= 250ms", m.opts.Interval)
	}

	// Navigation down / j / up / k
	m, _ = sendSidebarKey(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("cursor after down = %d, want 1", m.cursor)
	}
	m, _ = sendSidebarKey(t, m, sidebarKeyRune('j'))
	if m.cursor != 2 {
		t.Fatalf("cursor after j = %d, want 2", m.cursor)
	}
	m, _ = sendSidebarKey(t, m, tea.KeyMsg{Type: tea.KeyUp})
	if m.cursor != 1 {
		t.Fatalf("cursor after up = %d, want 1", m.cursor)
	}
	m, _ = sendSidebarKey(t, m, sidebarKeyRune('k'))
	if m.cursor != 0 {
		t.Fatalf("cursor after k = %d, want 0", m.cursor)
	}

	// Collapse via enter and space
	m, _ = sendSidebarKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if !m.collapsed[0] {
		t.Fatal("expected section 0 collapsed after enter")
	}
	if !strings.Contains(m.View(), "▸ AGENTS") {
		t.Fatalf("expected ▸ AGENTS when collapsed:\n%s", m.View())
	}
	m, _ = sendSidebarKey(t, m, tea.KeyMsg{Type: tea.KeySpace})
	if m.collapsed[0] {
		t.Fatal("expected section 0 expanded after space")
	}

	// Quick toggle via 1..5
	for i := 0; i < 5; i++ {
		r := rune('1' + i)
		m, _ = sendSidebarKey(t, m, sidebarKeyRune(r))
		if m.cursor != i || !m.collapsed[i] {
			t.Fatalf("after key %c: cursor=%d collapsed=%v", r, m.cursor, m.collapsed)
		}
		m, _ = sendSidebarKey(t, m, sidebarKeyRune(r))
		if m.collapsed[i] {
			t.Fatalf("after second key %c: expected expanded", r)
		}
	}

	// WindowSizeMsg adaptation: narrow 34-col and wide 60-col
	for _, w := range []int{34, 60} {
		next, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: 45})
		m = next.(Model)
		if m.width != w || m.height != 45 {
			t.Fatalf("size = (%d,%d), want (%d,45)", m.width, m.height, w)
		}
		view := m.View()
		for _, line := range strings.Split(strings.TrimSuffix(view, "\n"), "\n") {
			if lw := lipgloss.Width(line); lw > w {
				t.Fatalf("width %d: line exceeds width (%d > %d): %q", w, lw, w, line)
			}
		}
	}

	// Manual refresh 'r' returns async collect cmd that produces snapshotMsg
	m, cmd := sendSidebarKey(t, m, sidebarKeyRune('r'))
	if cmd == nil || !m.collecting {
		t.Fatalf("expected async collect cmd and collecting=true on 'r'")
	}
	msg := cmd()
	sm, ok := msg.(snapshotMsg)
	if !ok || !sm.includedGitDiff {
		t.Fatalf("expected snapshotMsg with includedGitDiff=true, got %#v", msg)
	}
	next, _ := m.Update(sm)
	m = next.(Model)
	if m.collecting {
		t.Fatal("expected collecting=false after snapshotMsg")
	}

	// Quit via q
	_, quitCmd := sendSidebarKey(t, m, sidebarKeyRune('q'))
	if quitCmd == nil {
		t.Fatal("expected quit cmd on q")
	}
	if _, isQuit := quitCmd().(tea.QuitMsg); !isQuit {
		t.Fatal("expected tea.QuitMsg on q")
	}
}

func TestSidebarNoColorZeroANSIEscapes(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	out := RenderOnce(repo, TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		DisableUsage: true,
		NoColor:      true,
	}, 42)
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("NoColor RenderOnce emitted ANSI escapes:\n%q", out)
	}
	if out == "" {
		t.Fatal("expected non-empty RenderOnce output")
	}
}

func TestSidebarStatsAndChangesRenderAccurately(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	out := RenderOnce(repo, TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		DisableUsage: true,
		NoColor:      true,
	}, 44)

	for _, want := range []string{
		"deepseek-hybrid",
		"~$8.00",
		"2 turns",
		"ctx",
		"42%",
		"in 1.5M",
		"out 150k",
		"67% hit",
		"3M read",
		"3 calls",
		"gemini-4-neon (hi)",
		"claude-opus-5-5 (hi)",
		"▰",
		"▱",
		"rdd",
		"Build sidebar view",
		"odd-agy MCP",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in RenderOnce output:\n%s", want, out)
		}
	}

	if _, err := exec.LookPath("git"); err == nil {
		for _, want := range []string{"2 files", "app.go", "notes.txt", "new", "+3 -1"} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected git change %q in RenderOnce output:\n%s", want, out)
			}
		}
		if strings.Contains(out, "+0 -0") {
			t.Fatalf("did not expect untracked rows to render as +0 -0:\n%s", out)
		}
	}
}

func TestSidebarMoreFilesAndSanitizationAndInit(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		DisableUsage: true,
		NoColor:      true,
	})
	if m.Init() == nil {
		t.Fatal("expected Init() to return non-nil tick cmd")
	}

	// Test >8 files truncation + ANSI sanitization
	m.snap.ProjectName = "proj\x1b[31m"
	m.snap.Branch = "feat/\x1b]0;evil\x07x"
	m.snap.Changes = ChangesSection{
		Clean:      false,
		TotalFiles: 12,
		Files: []FileChange{
			{Status: "M", Path: "very/long/nested/directory/structure/file01.go", Added: 1, Deleted: 0},
			{Status: "A", Path: "file02\x1b[31m.go", Added: 2, Deleted: 0},
			{Status: "M", Path: "file03.go", Added: 3, Deleted: 1},
			{Status: "M", Path: "file04.go", Added: 4, Deleted: 2},
			{Status: "M", Path: "file05.go", Added: 5, Deleted: 3},
			{Status: "M", Path: "file06.go", Added: 6, Deleted: 4},
			{Status: "M", Path: "file07.go", Added: 7, Deleted: 5},
			{Status: "M", Path: "file08.go", Added: 8, Deleted: 6},
			{Status: "M", Path: "file09.go", Added: 9, Deleted: 7},
		},
	}

	view := m.View()
	if strings.Contains(view, "\x1b[") || strings.Contains(view, "\x07") {
		t.Fatalf("View() leaked raw ANSI/control escapes:\n%q", view)
	}
	if !strings.Contains(view, "… +4 more") {
		t.Fatalf("expected '… +4 more' for 12 files:\n%s", view)
	}
	if strings.Contains(view, "file09.go") {
		t.Fatalf("expected file09.go beyond 8-file cap to be hidden:\n%s", view)
	}
	for _, line := range strings.Split(strings.TrimSuffix(view, "\n"), "\n") {
		if lw := lipgloss.Width(line); lw > defaultSidebarWidth {
			t.Fatalf("line exceeds default width (%d > %d): %q", lw, defaultSidebarWidth, line)
		}
	}
}

func TestSidebarFastTickPreservesPreviousChanges(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		DisableUsage: true,
		NoColor:      true,
	})

	// Seed known Changes on m.snap so test does not even depend on git binary.
	m.snap.Changes = ChangesSection{
		Clean:      false,
		TotalFiles: 1,
		TotalAdded: 5,
		Files: []FileChange{
			{Status: "M", Path: "seeded.go", Added: 5, Deleted: 0},
		},
	}

	// Simulate tick #1 (tickCount becomes 1, 1%3 != 0 -> includedGitDiff == false).
	next, cmd := m.Update(tickMsg(time.Now()))
	m = next.(Model)
	if cmd == nil {
		t.Fatal("expected batch cmd on tickMsg")
	}

	// Simulate snapshotMsg with includedGitDiff=false and empty Changes.
	next, _ = m.Update(snapshotMsg{
		includedGitDiff: false,
		snap: Snapshot{
			ProjectName: "proj",
			Changes:     ChangesSection{}, // empty because git diff was skipped
		},
	})
	m = next.(Model)

	if m.snap.Changes.Clean || m.snap.Changes.TotalFiles != 1 || len(m.snap.Changes.Files) != 1 || m.snap.Changes.Files[0].Path != "seeded.go" {
		t.Fatalf("expected previous Changes preserved on fast tick, got %+v", m.snap.Changes)
	}
}

func TestSidebarRenderChangesUnavailableError(t *testing.T) {
	m := Model{
		opts:  TUIOptions{NoColor: true},
		width: defaultSidebarWidth,
		snap: Snapshot{
			ProjectName: "proj",
			Changes: ChangesSection{
				Clean: false,
				Error: "git status unavailable\x1b[31m",
			},
		},
	}

	view := m.View()
	if strings.Contains(view, "\x1b[") {
		t.Fatalf("View() leaked raw ANSI escape in error state: %q", view)
	}
	if !strings.Contains(view, "unavailable") {
		t.Fatalf("expected 'unavailable' badge in Changes section:\n%s", view)
	}
	if !strings.Contains(view, "git status unavailable") {
		t.Fatalf("expected sanitized error message in Changes section:\n%s", view)
	}
	if strings.Contains(view, "no captured changes") {
		t.Fatalf("did not expect 'no captured changes' when Changes.Error is set:\n%s", view)
	}
}

// sidebarBodyLayout returns the rendered body lines and per-section line ranges
// for the model, mirroring what View() renders between the pinned bars.
func sidebarBodyLayout(t *testing.T, m Model) ([]string, [sectionCount]sectionRange) {
	t.Helper()
	w := m.effectiveWidth()
	_, bodyLines, ranges, _ := m.renderLayout(w, w-4)
	if len(bodyLines) == 0 {
		t.Fatal("expected non-empty body lines")
	}
	return bodyLines, ranges
}

func countOccurrences(haystack, needle string) int {
	return strings.Count(haystack, needle)
}

func TestSidebarAgentsCappingAndToggleAll(t *testing.T) {
	native := make([]AgentEntry, 0, 11)
	native = append(native, AgentEntry{Name: "sub-run", Role: "explore", Status: "running"})
	// agy live-session.json emits subagents newest-first.
	for i := 10; i >= 1; i-- {
		native = append(native, AgentEntry{
			Name:   fmt.Sprintf("agent-%02d", i),
			Role:   fmt.Sprintf("agent-%02d", i),
			Status: "completed",
		})
	}

	m := Model{
		opts:  TUIOptions{NoColor: true},
		width: defaultSidebarWidth,
		snap: Snapshot{
			ProjectName: "proj",
			Branch:      "main",
			Agents: AgentsSection{
				State:  "idle",
				Native: native,
				External: []ExternalTaskEntry{
					{TaskID: "ext-1", Role: "refuter", Provider: "codex", Turns: 4, DurationSec: 17, Status: "completed"},
				},
			},
		},
	}

	view := m.View()
	if !strings.Contains(view, "1 run · 11✓") {
		t.Fatalf("expected header badge '1 run · 11✓' in view:\n%s", view)
	}

	// Running agent 2-line card is shown first, before any completed rows.
	runningIdx := strings.Index(view, "● explore")
	if runningIdx < 0 {
		t.Fatalf("expected running agent row '● explore' in view:\n%s", view)
	}
	if !strings.Contains(view, "agy native · sub-run") {
		t.Fatalf("expected running agent detail line 'agy native · sub-run' in view:\n%s", view)
	}
	if firstFinished := strings.Index(view, "│ ✓ "); firstFinished < 0 || firstFinished < runningIdx {
		t.Fatalf("expected running agent before completed rows:\n%s", view)
	}

	// Completed agents are capped to maxRecentFinishedAgents, external first then newest-first native.
	if got := countOccurrences(view, "│ ✓ "); got != maxRecentFinishedAgents {
		t.Fatalf("completed rows = %d, want %d:\n%s", got, maxRecentFinishedAgents, view)
	}
	for _, want := range []string{"refuter", "4t · 17s", "agent-10", "agent-09"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected newest completed agent %q in view:\n%s", want, view)
		}
	}
	for _, hidden := range []string{"agent-08", "agent-01"} {
		if strings.Contains(view, hidden) {
			t.Fatalf("expected capped agent %q to be hidden by default:\n%s", hidden, view)
		}
	}
	if strings.Contains(view, "(completed)") {
		t.Fatalf("expected noisy '(completed)' status to be omitted:\n%s", view)
	}
	if want := "+8 earlier · press a"; !strings.Contains(view, want) {
		t.Fatalf("expected %q hint in view:\n%s", want, view)
	}
	if strings.Contains(view, "showing all") {
		t.Fatalf("did not expect 'showing all' before pressing a:\n%s", view)
	}

	// Pressing 'a' expands all agents.
	m, _ = sendSidebarKey(t, m, sidebarKeyRune('a'))
	if !m.showAllAgents {
		t.Fatal("expected showAllAgents=true after pressing a")
	}
	view = m.View()
	if !strings.Contains(view, "showing all · press a to fold") {
		t.Fatalf("expected 'showing all · press a to fold' after expanding:\n%s", view)
	}
	if got := countOccurrences(view, "│ ✓ "); got != 11 {
		t.Fatalf("expanded completed rows = %d, want 11:\n%s", got, view)
	}
	for _, want := range []string{"agent-01", "agent-05", "agent-10", "refuter"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected expanded agent %q in view:\n%s", want, view)
		}
	}

	// Pressing 'a' again folds back to the capped view.
	m, _ = sendSidebarKey(t, m, sidebarKeyRune('a'))
	if m.showAllAgents {
		t.Fatal("expected showAllAgents=false after second a")
	}
	view = m.View()
	if strings.Contains(view, "showing all") {
		t.Fatalf("did not expect 'showing all' after folding back:\n%s", view)
	}
	if got := countOccurrences(view, "│ ✓ "); got != maxRecentFinishedAgents {
		t.Fatalf("folded completed rows = %d, want %d:\n%s", got, maxRecentFinishedAgents, view)
	}
	if !strings.Contains(view, "+8 earlier · press a") {
		t.Fatalf("expected capping hint to return after folding back:\n%s", view)
	}
}

func TestSidebarPinnedViewportScrollingAndAutoScroll(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		DisableUsage: true,
		NoColor:      true,
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 42, Height: 16})
	m = next.(Model)
	if m.width != 42 || m.height != 16 {
		t.Fatalf("size = (%d,%d), want (42,16)", m.width, m.height)
	}

	viewH := m.viewHeight()
	if viewH != 14 {
		t.Fatalf("viewHeight = %d, want 14", viewH)
	}

	bodyLines, ranges := sidebarBodyLayout(t, m)
	if len(bodyLines) <= viewH {
		t.Fatalf("expected scrollable body (%d lines) taller than viewport (%d)", len(bodyLines), viewH)
	}
	maxOffset := len(bodyLines) - viewH

	// Pinned top bar + footer with a bounded number of body lines.
	view := m.View()
	lines := strings.Split(strings.TrimSuffix(view, "\n"), "\n")
	if len(lines) != 16 {
		t.Fatalf("View() lines = %d, want 16:\n%s", len(lines), view)
	}
	if lines[0] != m.renderTopBar(m.effectiveWidth()) {
		t.Fatalf("line 0 = %q, want pinned top bar", lines[0])
	}
	if lines[len(lines)-1] != footerHintPlain {
		t.Fatalf("last line = %q, want pinned footer %q", lines[len(lines)-1], footerHintPlain)
	}
	for i, line := range lines[1 : len(lines)-1] {
		if line != bodyLines[i] {
			t.Fatalf("line %d = %q, want body line %q", i+1, line, bodyLines[i])
		}
	}

	// PgDown / PgUp scroll within bounds.
	step := m.scrollStep()
	if step < 3 {
		t.Fatalf("scrollStep = %d, want >= 3", step)
	}
	m, _ = sendSidebarKey(t, m, tea.KeyMsg{Type: tea.KeyPgDown})
	if want := clampScroll(step, len(bodyLines), viewH); m.scrollOffset != want {
		t.Fatalf("scrollOffset after PgDown = %d, want %d", m.scrollOffset, want)
	}
	m, _ = sendSidebarKey(t, m, tea.KeyMsg{Type: tea.KeyPgUp})
	if m.scrollOffset != 0 {
		t.Fatalf("scrollOffset after PgUp = %d, want 0", m.scrollOffset)
	}

	// Repeated PgDown stops at the bottom bound.
	for i := 0; i < 20; i++ {
		m, _ = sendSidebarKey(t, m, tea.KeyMsg{Type: tea.KeyPgDown})
		if m.scrollOffset < 0 || m.scrollOffset > maxOffset {
			t.Fatalf("scrollOffset out of bounds after PgDown #%d: %d (max %d)", i, m.scrollOffset, maxOffset)
		}
	}
	if m.scrollOffset != maxOffset {
		t.Fatalf("scrollOffset after many PgDown = %d, want clamped max %d", m.scrollOffset, maxOffset)
	}

	// PgDown when already clamped keeps the offset bounded.
	m, _ = sendSidebarKey(t, m, tea.KeyMsg{Type: tea.KeyPgDown})
	if m.scrollOffset != maxOffset {
		t.Fatalf("scrollOffset overflowed past bound: %d != %d", m.scrollOffset, maxOffset)
	}

	// Mouse wheel down/up adjusts the offset within bounds.
	next, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress})
	m = next.(Model)
	if want := clampScroll(maxOffset-3, len(bodyLines), viewH); m.scrollOffset != want {
		t.Fatalf("scrollOffset after wheel up = %d, want %d", m.scrollOffset, want)
	}
	for i := 0; i < 20; i++ {
		next, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress})
		m = next.(Model)
		if m.scrollOffset < 0 || m.scrollOffset > maxOffset {
			t.Fatalf("scrollOffset out of bounds after wheel up #%d: %d", i, m.scrollOffset)
		}
	}
	if m.scrollOffset != 0 {
		t.Fatalf("scrollOffset after many wheel up = %d, want 0", m.scrollOffset)
	}
	next, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown, Action: tea.MouseActionPress})
	m = next.(Model)
	if want := clampScroll(3, len(bodyLines), viewH); m.scrollOffset != want {
		t.Fatalf("scrollOffset after wheel down = %d, want %d", m.scrollOffset, want)
	}

	// Moving the cursor down to INTEGRATIONS auto-scrolls it into view.
	m.scrollOffset = 0
	m.cursor = 0
	for i := 0; i < secIntegrations; i++ {
		m, _ = sendSidebarKey(t, m, tea.KeyMsg{Type: tea.KeyDown})
	}
	if m.cursor != secIntegrations {
		t.Fatalf("cursor = %d, want %d", m.cursor, secIntegrations)
	}
	if m.scrollOffset == 0 {
		t.Fatalf("expected auto-scroll after moving to INTEGRATIONS on a short terminal")
	}
	bodyLines, ranges = sidebarBodyLayout(t, m)
	r := ranges[secIntegrations]
	if r.start < m.scrollOffset || r.end > m.scrollOffset+viewH-1 {
		t.Fatalf(
			"INTEGRATIONS range [%d,%d] not visible in viewport [%d,%d]",
			r.start, r.end, m.scrollOffset, m.scrollOffset+viewH-1,
		)
	}
	lines = strings.Split(strings.TrimSuffix(m.View(), "\n"), "\n")
	if len(lines) != 16 {
		t.Fatalf("View() lines after auto-scroll = %d, want 16:\n%s", len(lines), m.View())
	}
	if lines[0] != m.renderTopBar(m.effectiveWidth()) {
		t.Fatalf("top bar not pinned after auto-scroll: %q", lines[0])
	}
	if lines[len(lines)-1] != footerHintPlain {
		t.Fatalf("footer not pinned after auto-scroll: %q", lines[len(lines)-1])
	}
}

func TestSidebarMouseClickFoldAndFocus(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		DisableUsage: true,
		NoColor:      true,
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 42, Height: 16})
	m = next.(Model)

	_, ranges := sidebarBodyLayout(t, m)
	target := secChanges
	r := ranges[target]
	if r.start+1 >= m.viewHeight() {
		t.Fatalf("section %d header not visible in viewport", target)
	}

	// Click on the section header line: focus moves AND the section folds.
	headerY := r.start + 1 + 1 // +1 for the pinned top bar
	next, _ = m.Update(tea.MouseMsg{
		X:      4,
		Y:      headerY,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	m = next.(Model)
	if m.cursor != target {
		t.Fatalf("cursor = %d after header click, want %d", m.cursor, target)
	}
	if !m.collapsed[target] {
		t.Fatalf("expected section %d collapsed after header click", target)
	}
	if !strings.Contains(m.View(), "▸ CHANGES") {
		t.Fatalf("expected folded CHANGES header after click:\n%s", m.View())
	}

	// Clicking the same header again expands it.
	next, _ = m.Update(tea.MouseMsg{
		X:      4,
		Y:      headerY,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	m = next.(Model)
	if m.collapsed[target] {
		t.Fatalf("expected section %d expanded after second header click", target)
	}

	// Click on a body line of another section: focus moves WITHOUT folding.
	_, ranges = sidebarBodyLayout(t, m)
	bodyTarget := secTasks
	rb := ranges[bodyTarget]
	if rb.start+2 >= m.viewHeight() {
		t.Fatalf("section %d body line not visible in viewport", bodyTarget)
	}
	bodyY := rb.start + 2 + 1 // first body row below the header + pinned top bar
	if m.collapsed[bodyTarget] {
		t.Fatalf("expected section %d expanded before body click", bodyTarget)
	}
	next, _ = m.Update(tea.MouseMsg{
		X:      4,
		Y:      bodyY,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	m = next.(Model)
	if m.cursor != bodyTarget {
		t.Fatalf("cursor = %d after body click, want %d", m.cursor, bodyTarget)
	}
	if m.collapsed[bodyTarget] {
		t.Fatalf("body click must not collapse section %d", bodyTarget)
	}
	if strings.Contains(m.View(), "▸ TASKS & RDD") {
		t.Fatalf("expected TASKS & RDD to stay expanded after body click:\n%s", m.View())
	}

	// Left clicks with a non-press action (release) are ignored.
	cursorBefore := m.cursor
	next, _ = m.Update(tea.MouseMsg{
		X:      4,
		Y:      headerY,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionRelease,
	})
	m = next.(Model)
	if m.cursor != cursorBefore {
		t.Fatalf("cursor changed on mouse release: %d != %d", m.cursor, cursorBefore)
	}
}

func TestSidebarRoundedBordersWidthCapAndAlignPadding(t *testing.T) {
	m := Model{
		opts:  TUIOptions{NoColor: true},
		width: defaultSidebarWidth,
		snap: Snapshot{
			ProjectName: "proj",
			Branch:      "main",
			Changes: ChangesSection{
				Clean:      false,
				TotalFiles: 1,
				Files:      []FileChange{{Status: "M", Path: "app.go", Added: 1, Deleted: 0}},
			},
		},
	}

	for _, cursor := range []int{secAgents, secStats} {
		m.cursor = cursor
		view := m.View()
		if !strings.Contains(view, "╭") || !strings.Contains(view, "╰") {
			t.Fatalf("expected rounded corners in view (cursor=%d):\n%s", cursor, view)
		}
		for _, heavy := range []string{"┏", "┓", "┗", "┛"} {
			if strings.Contains(view, heavy) {
				t.Fatalf("expected never-heavy border %q (cursor=%d):\n%s", heavy, cursor, view)
			}
		}
		// Focus is conveyed without changing the border glyph set.
		if got, want := countOccurrences(view, "╭"), sectionCount; got != want {
			t.Fatalf("rounded top-left corners = %d, want %d (cursor=%d)", got, want, cursor)
		}
	}

	// effectiveWidth caps extreme widths and floors tiny ones.
	for _, tc := range []struct {
		in   int
		want int
	}{
		{0, defaultSidebarWidth},
		{-7, defaultSidebarWidth},
		{1, minSidebarWidth},
		{minSidebarWidth - 1, minSidebarWidth},
		{minSidebarWidth, minSidebarWidth},
		{42, 42},
		{maxSidebarWidth, maxSidebarWidth},
		{5000, maxSidebarWidth},
	} {
		m.width = tc.in
		if got := m.effectiveWidth(); got != tc.want {
			t.Fatalf("effectiveWidth(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
	m.width = 5000
	if m.width != 5000 {
		t.Fatalf("expected model width to stay 5000, got %d", m.width)
	}
	view := m.View()
	for _, line := range strings.Split(strings.TrimSuffix(view, "\n"), "\n") {
		if lw := lipgloss.Width(line); lw > maxSidebarWidth {
			t.Fatalf("capped width line exceeds %d: %d (%q)", maxSidebarWidth, lw, line)
		}
	}

	identity := func(s string) string { return s }

	// rightPlain wider than width with double-width CJK runes must be padded.
	got := alignLeftRight("left", "日本語日本語", 6, identity, identity)
	if lw := lipgloss.Width(got); lw != 6 {
		t.Fatalf("alignLeftRight(CJK overflow) width = %d, want 6 (%q)", lw, got)
	}
	if got != "日本… " {
		t.Fatalf("alignLeftRight(CJK overflow) = %q, want %q", got, "日本… ")
	}

	// Double-width left content keeps the total cell width pinned.
	got = alignLeftRight("日本語", "x", 8, identity, identity)
	if lw := lipgloss.Width(got); lw != 8 {
		t.Fatalf("alignLeftRight(wide left) width = %d, want 8 (%q)", lw, got)
	}
	if got != "日本語"+" "+"x" {
		t.Fatalf("alignLeftRight(wide left) = %q", got)
	}

	// Double-width right content pads the gap correctly.
	got = alignLeftRight("ab", "日本", 10, identity, identity)
	if lw := lipgloss.Width(got); lw != 10 {
		t.Fatalf("alignLeftRight(wide right) width = %d, want 10 (%q)", lw, got)
	}
	if got != "ab"+"    "+"日本" {
		t.Fatalf("alignLeftRight(wide right) = %q", got)
	}

	// Exactly-fitting content is padded to the full width.
	got = alignLeftRight("k", "v", 10, identity, identity)
	if lw := lipgloss.Width(got); lw != 10 {
		t.Fatalf("alignLeftRight(pad) width = %d, want 10 (%q)", lw, got)
	}
}

// TestSidebarNarrowWidthNoBorderOverflow is the regression test for rel-1:
// renderKeyValWithRight must style the truncated argument, so rendered width
// can never exceed the plain width and overflow the panel border at
// minSidebarWidth (innerW = 24) even with large turn counts.
func TestSidebarNarrowWidthNoBorderOverflow(t *testing.T) {
	for _, noColor := range []bool{true, false} {
		m := Model{
			opts:  TUIOptions{NoColor: noColor},
			width: minSidebarWidth,
			snap: Snapshot{
				ProjectName: "proj",
				Branch:      "feat/narrow-sidebar-branch-name",
				Stats: StatsSection{
					Profile:       "deepseek-hybrid",
					Turns:         99999,
					TotalCostUSD:  8.0,
					CostEstimated: true,
					ToolCalls:     1234,
					Models: []ModelStats{
						{Model: "gemini-4-neon-high", Turns: 99999, CostUSD: 4.5},
					},
				},
			},
		}
		if got := m.effectiveWidth(); got != minSidebarWidth {
			t.Fatalf("effectiveWidth = %d, want %d", got, minSidebarWidth)
		}
		view := m.View()
		for i, line := range strings.Split(strings.TrimSuffix(view, "\n"), "\n") {
			if lw := lipgloss.Width(line); lw > minSidebarWidth {
				t.Fatalf("noColor=%v line %d width %d > %d (border overflow): %q\n%s",
					noColor, i, lw, minSidebarWidth, line, view)
			}
		}
		// The narrow stats rows must still be present (just truncated).
		if !strings.Contains(view, "spent") {
			t.Fatalf("noColor=%v expected truncated 'spent' row:\n%s", noColor, view)
		}
	}
}

// TestSidebarTrackedZeroStatAlignment is the regression test for rdb-01/rel-4:
// plain and rendered stat widths must be computed in a single switch so the
// right border stays aligned, and tracked zero-change files show "±0".
func TestSidebarTrackedZeroStatAlignment(t *testing.T) {
	w := defaultSidebarWidth
	m := Model{
		opts:  TUIOptions{NoColor: true},
		width: w,
		snap: Snapshot{
			ProjectName: "proj",
			Branch:      "main",
			Changes: ChangesSection{
				Clean:      false,
				TotalFiles: 2,
				Files: []FileChange{
					{Status: "M", Path: "zero.go", Added: 0, Deleted: 0},
					{Status: "??", Path: "notes.txt", Added: 0, Deleted: 0},
				},
			},
		},
	}

	view := m.View()
	var zeroRow, newRow string
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(line, "zero.go") {
			zeroRow = line
		}
		if strings.Contains(line, "notes.txt") {
			newRow = line
		}
	}
	if zeroRow == "" {
		t.Fatalf("expected tracked zero-stat row for zero.go:\n%s", view)
	}
	if !strings.Contains(zeroRow, "±0") {
		t.Fatalf("expected tracked zero-stat row to render '±0', got %q", zeroRow)
	}
	if !strings.Contains(zeroRow, "zero.go") {
		t.Fatalf("expected path in tracked zero-stat row, got %q", zeroRow)
	}
	if lw := lipgloss.Width(zeroRow); lw != w {
		t.Fatalf("tracked zero-stat row width = %d, want exact right-border alignment %d: %q", lw, w, zeroRow)
	}
	// Right border must sit at the last cell.
	if !strings.HasSuffix(zeroRow, "│") {
		t.Fatalf("tracked zero-stat row does not end on the right border: %q", zeroRow)
	}

	if newRow == "" {
		t.Fatalf("expected untracked row for notes.txt (status %q):\n%s", "??", view)
	}
	if !strings.Contains(newRow, "new") {
		t.Fatalf("expected \"??\" row to render 'new', got %q", newRow)
	}
	if strings.Contains(newRow, "±0") || strings.Contains(newRow, "+0 -0") {
		t.Fatalf("untracked row must not render zero line counts: %q", newRow)
	}
	if lw := lipgloss.Width(newRow); lw != w {
		t.Fatalf("untracked row width = %d, want %d: %q", lw, w, newRow)
	}
}

// TestSidebarMouseClickOutsideWidthIgnored is the regression test for rel-2:
// clicks outside the effective sidebar width must never change focus/fold.
func TestSidebarMouseClickOutsideWidthIgnored(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		DisableUsage: true,
		NoColor:      true,
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 42, Height: 16})
	m = next.(Model)
	w := m.effectiveWidth()

	_, ranges := sidebarBodyLayout(t, m)
	r := ranges[secChanges]
	headerY := r.start + 1 + 1 // header line + pinned top bar

	for _, x := range []int{w, w + 20, -1, -100} {
		cursorBefore := m.cursor
		collapsedBefore := m.collapsed
		next, _ = m.Update(tea.MouseMsg{
			X:      x,
			Y:      headerY,
			Button: tea.MouseButtonLeft,
			Action: tea.MouseActionPress,
		})
		m = next.(Model)
		if m.cursor != cursorBefore {
			t.Fatalf("X=%d (effectiveWidth=%d): cursor changed %d -> %d", x, w, cursorBefore, m.cursor)
		}
		if m.collapsed != collapsedBefore {
			t.Fatalf("X=%d (effectiveWidth=%d): collapsed changed %v -> %v", x, w, collapsedBefore, m.collapsed)
		}
	}

	// Sanity check: an in-bounds click still folds/focuses.
	next, _ = m.Update(tea.MouseMsg{
		X:      4,
		Y:      headerY,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	m = next.(Model)
	if m.cursor != secChanges || !m.collapsed[secChanges] {
		t.Fatalf("in-bounds click ignored: cursor=%d collapsed=%v", m.cursor, m.collapsed)
	}
}

// TestSidebarTasksChecklistAndToggleAll verifies the auto-collapsing TASKS & RDD
// checklist rendering: markdown-style status icons (✓ done, ● in_progress,
// ! blocked, ○ pending), the "N done · press t" fold line when open work exists,
// the "only latest done" fold when every task is done, the prioritized
// maxVisibleTasks cap with a "+N more · press t" hint, and the 't' toggle that
// expands/folds the full task list.
func TestSidebarTasksChecklistAndToggleAll(t *testing.T) {
	const width = 42

	type taskRow struct {
		marker string
		icon   string
	}

	// renderModel renders the model and validates every line: it must fit the
	// sidebar width and, in NoColor mode, must not leak ANSI escapes.
	renderModel := func(t *testing.T, m Model) ([]string, string) {
		t.Helper()
		raw := m.View()
		lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
		for _, line := range lines {
			if lw := lipgloss.Width(line); lw > width {
				t.Fatalf("line exceeds width %d (%d): %q", width, lw, line)
			}
			if strings.Contains(line, "\x1b[") {
				t.Fatalf("NoColor View() leaked an ANSI escape: %q", line)
			}
		}
		return lines, strings.Join(lines, "\n")
	}

	// lineIndex returns the index of the first line containing marker, or -1.
	lineIndex := func(lines []string, marker string) int {
		t.Helper()
		for i, line := range lines {
			if strings.Contains(line, marker) {
				return i
			}
		}
		return -1
	}

	// assertRows checks each marker renders with its icon, in the given
	// (chronological) order.
	assertRows := func(t *testing.T, lines []string, view string, rows []taskRow) {
		t.Helper()
		prev := -1
		for _, want := range rows {
			idx := lineIndex(lines, want.marker)
			if idx < 0 {
				t.Fatalf("expected task row %q in view:\n%s", want.marker, view)
			}
			if !strings.Contains(lines[idx], want.icon+" "+want.marker) {
				t.Fatalf("expected icon %q before %q, got line %q", want.icon, want.marker, lines[idx])
			}
			if idx <= prev {
				t.Fatalf("task rows out of chronological order: %q at line %d after %d", want.marker, idx, prev)
			}
			prev = idx
		}
	}

	// assertBefore checks that first is rendered above second.
	assertBefore := func(t *testing.T, lines []string, view, first, second string) {
		t.Helper()
		fi := lineIndex(lines, first)
		if fi < 0 {
			t.Fatalf("expected %q in view:\n%s", first, view)
		}
		si := lineIndex(lines, second)
		if si < 0 {
			t.Fatalf("expected %q in view:\n%s", second, view)
		}
		if fi >= si {
			t.Fatalf("expected %q (line %d) above %q (line %d):\n%s", first, fi, second, si, view)
		}
	}

	// assertHidden checks that none of the given titles are rendered.
	assertHidden := func(t *testing.T, view string, titles ...string) {
		t.Helper()
		for _, title := range titles {
			if strings.Contains(view, title) {
				t.Fatalf("expected %q hidden:\n%s", title, view)
			}
		}
	}

	t.Run("mixed_done_and_open", func(t *testing.T) {
		m := Model{
			opts:  TUIOptions{NoColor: true},
			width: width,
			snap: Snapshot{
				ProjectName: "proj",
				Branch:      "main",
				RDDEnabled:  true,
				Tasks: TasksSection{
					Done:    4,
					Total:   8,
					Blocked: 1,
					Items: []TaskEntry{
						{ID: 0, Title: "T0 scaffold", Status: "done"},
						{ID: 1, Title: "T1 collector", Status: "done"},
						{ID: 2, Title: "T2 tui", Status: "done"},
						{ID: 3, Title: "T3 cli", Status: "done"},
						{ID: 4, Title: "T4 checklist", Status: "in_progress"},
						{ID: 5, Title: "T5 rdd gate", Status: "blocked"},
						{ID: 6, Title: "T6 verify", Status: "pending"},
						{ID: 7, Title: "T7 docs", Status: "pending"},
					},
					RDDLabel: "RDD on",
				},
			},
		}

		if m.showAllTasks {
			t.Fatal("expected showAllTasks=false by default")
		}

		// ---- Default: done work is folded, open work stays visible ---------
		lines, view := renderModel(t, m)
		assertBefore(t, lines, view, "✓ 4 done · press t", "● T4 checklist")
		assertRows(t, lines, view, []taskRow{
			{"T4 checklist", "●"},
			{"T5 rdd gate", "!"},
			{"T6 verify", "○"},
			{"T7 docs", "○"},
		})
		assertHidden(t, view, "T0 scaffold", "T1 collector", "T2 tui", "T3 cli")
		for _, want := range []string{"rdd      on", "4/8"} {
			if !strings.Contains(view, want) {
				t.Fatalf("expected %q in default view:\n%s", want, view)
			}
		}
		if strings.Contains(view, "showing all") {
			t.Fatalf("did not expect 'showing all' before pressing t:\n%s", view)
		}
		if got := countOccurrences(view, "✓"); got != 1 {
			t.Fatalf("done icon rows = %d, want 1 (only the fold line):\n%s", got, view)
		}
		if got := countOccurrences(view, "○"); got != 2 {
			t.Fatalf("pending rows = %d, want 2:\n%s", got, view)
		}

		// ---- 't' expands every task ---------------------------------------
		m, _ = sendSidebarKey(t, m, sidebarKeyRune('t'))
		if !m.showAllTasks {
			t.Fatal("expected showAllTasks=true after pressing t")
		}
		lines, view = renderModel(t, m)
		assertRows(t, lines, view, []taskRow{
			{"T0 scaffold", "✓"},
			{"T1 collector", "✓"},
			{"T2 tui", "✓"},
			{"T3 cli", "✓"},
			{"T4 checklist", "●"},
			{"T5 rdd gate", "!"},
			{"T6 verify", "○"},
			{"T7 docs", "○"},
		})
		if !strings.Contains(view, "showing all · press t to fold") {
			t.Fatalf("expected 'showing all · press t to fold' hint after expanding:\n%s", view)
		}
		if strings.Contains(view, "4 done · press t") {
			t.Fatalf("did not expect the folded-done hint while expanded:\n%s", view)
		}

		// ---- 't' again folds back to the open-only view --------------------
		m, _ = sendSidebarKey(t, m, sidebarKeyRune('t'))
		if m.showAllTasks {
			t.Fatal("expected showAllTasks=false after second t")
		}
		lines, view = renderModel(t, m)
		assertBefore(t, lines, view, "✓ 4 done · press t", "● T4 checklist")
		assertRows(t, lines, view, []taskRow{
			{"T4 checklist", "●"},
			{"T5 rdd gate", "!"},
			{"T6 verify", "○"},
			{"T7 docs", "○"},
		})
		assertHidden(t, view, "T0 scaffold", "T1 collector", "T2 tui", "T3 cli")
		if strings.Contains(view, "showing all") {
			t.Fatalf("did not expect 'showing all' after folding back:\n%s", view)
		}
	})

	t.Run("all_done_keeps_only_latest", func(t *testing.T) {
		m := Model{
			opts:  TUIOptions{NoColor: true},
			width: width,
			snap: Snapshot{
				ProjectName: "proj",
				Branch:      "main",
				RDDEnabled:  true,
				Tasks: TasksSection{
					Done:  7,
					Total: 7,
					Items: []TaskEntry{
						{ID: 0, Title: "T0 scaffold", Status: "done"},
						{ID: 1, Title: "T1 collector", Status: "done"},
						{ID: 2, Title: "T2 tui", Status: "done"},
						{ID: 3, Title: "T3 cli", Status: "done"},
						{ID: 4, Title: "T4 verify", Status: "done"},
						{ID: 5, Title: "T5 docs", Status: "done"},
						{ID: 6, Title: "T6 latest", Status: "done"},
					},
					RDDLabel: "RDD ✓ burned",
				},
			},
		}

		// ---- Default: only the most recent done task survives --------------
		lines, view := renderModel(t, m)
		assertBefore(t, lines, view, "✓ 6 earlier done · press t", "✓ T6 latest")
		assertRows(t, lines, view, []taskRow{{"T6 latest", "✓"}})
		assertHidden(t, view, "T0 scaffold", "T1 collector", "T2 tui", "T3 cli", "T4 verify", "T5 docs")
		if strings.Contains(view, "showing all") {
			t.Fatalf("did not expect 'showing all' before pressing t:\n%s", view)
		}

		// ---- 't' expands the whole done list ------------------------------
		m, _ = sendSidebarKey(t, m, sidebarKeyRune('t'))
		if !m.showAllTasks {
			t.Fatal("expected showAllTasks=true after pressing t")
		}
		lines, view = renderModel(t, m)
		assertRows(t, lines, view, []taskRow{
			{"T0 scaffold", "✓"},
			{"T1 collector", "✓"},
			{"T2 tui", "✓"},
			{"T3 cli", "✓"},
			{"T4 verify", "✓"},
			{"T5 docs", "✓"},
			{"T6 latest", "✓"},
		})
		if !strings.Contains(view, "showing all · press t to fold") {
			t.Fatalf("expected 'showing all · press t to fold' hint after expanding:\n%s", view)
		}
		if strings.Contains(view, "earlier done") {
			t.Fatalf("did not expect the earlier-done fold hint while expanded:\n%s", view)
		}
	})

	t.Run("more_than_five_open_tasks", func(t *testing.T) {
		m := Model{
			opts:  TUIOptions{NoColor: true},
			width: width,
			snap: Snapshot{
				ProjectName: "proj",
				Branch:      "main",
				RDDEnabled:  true,
				Tasks: TasksSection{
					Done:    2,
					Total:   8,
					Blocked: 1,
					Items: []TaskEntry{
						{ID: 0, Title: "T0 scaffold", Status: "done"},
						{ID: 1, Title: "T1 collector", Status: "done"},
						{ID: 2, Title: "T2 checklist", Status: "in_progress"},
						{ID: 3, Title: "T3 rdd gate", Status: "blocked"},
						{ID: 4, Title: "T4 verify", Status: "pending"},
						{ID: 5, Title: "T5 docs", Status: "pending"},
						{ID: 6, Title: "T6 polish", Status: "pending"},
						{ID: 7, Title: "T7 release", Status: "pending"},
					},
					RDDLabel: "RDD on",
				},
			},
		}

		// ---- Default: 5 prioritized open rows, done and overflow folded ----
		lines, view := renderModel(t, m)
		assertBefore(t, lines, view, "✓ 2 done · press t", "● T2 checklist")
		assertRows(t, lines, view, []taskRow{
			{"T2 checklist", "●"},
			{"T3 rdd gate", "!"},
			{"T4 verify", "○"},
			{"T5 docs", "○"},
			{"T6 polish", "○"},
		})
		assertBefore(t, lines, view, "○ T6 polish", "+1 more · press t")
		assertHidden(t, view, "T0 scaffold", "T1 collector", "T7 release")
		if strings.Contains(view, "showing all") {
			t.Fatalf("did not expect 'showing all' before pressing t:\n%s", view)
		}
		if got := countOccurrences(view, "✓"); got != 1 {
			t.Fatalf("done icon rows = %d, want 1 (only the fold line):\n%s", got, view)
		}
	})
}

// TestSidebarViewHeightTwoTrailingNewline guards rel-5: every View() branch ends
// with exactly one trailing newline.
func TestSidebarViewHeightTwo(t *testing.T) {
	m := Model{
		opts:   TUIOptions{NoColor: true},
		width:  defaultSidebarWidth,
		height: 2,
		snap:   Snapshot{ProjectName: "proj"},
	}
	view := m.View()
	if !strings.HasSuffix(view, "\n") {
		t.Fatalf("height==2 View() must end with a newline, got %q", view)
	}
	if got, want := strings.Count(view, "\n"), 2; got != want {
		t.Fatalf("height==2 View() newlines = %d, want %d (%q)", got, want, view)
	}
}

func TestSidebarChangesSingularAndUntrackedAndTasksLayout(t *testing.T) {
	single := Model{
		opts:  TUIOptions{NoColor: true},
		width: defaultSidebarWidth,
		snap: Snapshot{
			ProjectName: "proj",
			Branch:      "main",
			Changes: ChangesSection{
				Clean:      false,
				TotalFiles: 1,
				TotalAdded: 3,
				Files: []FileChange{
					{Status: "?", Path: "notes.txt", Added: 0, Deleted: 0},
				},
			},
		},
	}

	view := single.View()
	if !strings.Contains(view, "1 file") {
		t.Fatalf("expected singular '1 file' badge:\n%s", view)
	}
	if strings.Contains(view, "1 files") {
		t.Fatalf("did not expect plural '1 files' badge:\n%s", view)
	}
	if strings.Contains(view, "+0 -0") || strings.Contains(view, "±0") {
		t.Fatalf("did not expect zero line counts for untracked files:\n%s", view)
	}
	untrackedRow := ""
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(line, "notes.txt") {
			untrackedRow = line
			break
		}
	}
	if untrackedRow == "" {
		t.Fatalf("expected untracked row for notes.txt:\n%s", view)
	}
	if !strings.Contains(untrackedRow, "new") {
		t.Fatalf("expected untracked row to render 'new', got %q", untrackedRow)
	}

	tasks := Model{
		opts:  TUIOptions{NoColor: true},
		width: defaultSidebarWidth,
		snap: Snapshot{
			ProjectName: "proj",
			Branch:      "main",
			RDDEnabled:  true,
			Tasks: TasksSection{
				Done:     3,
				Total:    5,
				RDDLabel: "RDD ✓ burned",
			},
		},
	}

	innerW := tasks.effectiveWidth() - 4
	sect := tasks.renderTasksSection(tasks.effectiveWidth(), innerW)
	lines := strings.Split(sect, "\n")
	// top border + header + 2 rows + bottom border
	if len(lines) != 5 {
		t.Fatalf("TASKS & RDD lines = %d, want uncluttered 5 (2 rows):\n%s", len(lines), sect)
	}
	if !strings.Contains(lines[1], "3/5") {
		t.Fatalf("expected short done/total badge '3/5' in header, got %q", lines[1])
	}
	if !strings.Contains(lines[2], "tasks") {
		t.Fatalf("expected tasks key row, got %q", lines[2])
	}
	if !strings.Contains(lines[3], "rdd") {
		t.Fatalf("expected rdd key row, got %q", lines[3])
	}
	if strings.Contains(lines[3], "RDD") {
		t.Fatalf("expected redundant 'RDD ' prefix stripped, got %q", lines[3])
	}
	if !strings.Contains(lines[3], "✓ burned") {
		t.Fatalf("expected rdd value '✓ burned', got %q", lines[3])
	}
	if !strings.Contains(lines[2], "2/5 open") {
		t.Fatalf("expected '2/5 open' tasks value, got %q", lines[2])
	}
	for i, line := range lines {
		if lw := lipgloss.Width(line); lw > tasks.effectiveWidth() {
			t.Fatalf("line %d exceeds width (%d > %d): %q", i, lw, tasks.effectiveWidth(), line)
		}
	}
}

// TestSidebarMouseMotionIsNoOp verifies that hover/drag motion events cannot
// move the cursor, fold a section, or scroll the viewport.
func TestSidebarMouseMotionIsNoOp(t *testing.T) {
	m := Model{
		width:        defaultSidebarWidth,
		height:       20,
		cursor:       2,
		scrollOffset: 3,
	}
	m.collapsed[secChanges] = true

	beforeCursor := m.cursor
	beforeCollapsed := m.collapsed
	beforeOffset := m.scrollOffset

	for _, btn := range []tea.MouseButton{tea.MouseButtonLeft, tea.MouseButtonWheelDown, tea.MouseButtonWheelUp} {
		next, cmd := m.Update(tea.MouseMsg{Button: btn, Action: tea.MouseActionMotion, X: 2, Y: 2})
		updated, ok := next.(Model)
		if !ok {
			t.Fatalf("Update returned %T, want sidebar.Model", next)
		}
		if cmd != nil {
			t.Fatalf("mouse motion (button %v) returned a non-nil cmd", btn)
		}
		if updated.cursor != beforeCursor {
			t.Fatalf("mouse motion (button %v) moved cursor: %d -> %d", btn, beforeCursor, updated.cursor)
		}
		if updated.collapsed != beforeCollapsed {
			t.Fatalf("mouse motion (button %v) changed collapsed: %v -> %v", btn, beforeCollapsed, updated.collapsed)
		}
		if updated.scrollOffset != beforeOffset {
			t.Fatalf("mouse motion (button %v) changed scrollOffset: %d -> %d", btn, beforeOffset, updated.scrollOffset)
		}
	}
}

func ptrFloat(v float64) *float64 {
	return &v
}

func TestSidebarUsageSectionCollapseKey6AndMouseAndFooter(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		DisableUsage: true,
		NoColor:      true,
	})

	if sectionCount != 6 {
		t.Fatalf("sectionCount = %d, want 6", sectionCount)
	}
	if !strings.Contains(footerHintPlain, "1-6") {
		t.Fatalf("footerHintPlain = %q, want 1-6", footerHintPlain)
	}
	view := m.View()
	if !strings.Contains(view, "▾ AGY USAGE") {
		t.Fatalf("expected expanded AGY USAGE section:\n%s", view)
	}
	if !strings.Contains(view, "1-6") {
		t.Fatalf("expected footer hint 1-6 in view:\n%s", view)
	}

	// Keys 1..5 regression preserved
	for i := 0; i < 5; i++ {
		r := rune('1' + i)
		m, _ = sendSidebarKey(t, m, sidebarKeyRune(r))
		if m.cursor != i || !m.collapsed[i] {
			t.Fatalf("after key %c: cursor=%d collapsed=%v", r, m.cursor, m.collapsed)
		}
		m, _ = sendSidebarKey(t, m, sidebarKeyRune(r))
		if m.collapsed[i] {
			t.Fatalf("after second key %c: expected expanded", r)
		}
	}

	// Key 6 toggles secUsage
	m, _ = sendSidebarKey(t, m, sidebarKeyRune('6'))
	if m.cursor != secUsage || !m.collapsed[secUsage] {
		t.Fatalf("after key 6: cursor=%d collapsed=%v", m.cursor, m.collapsed)
	}
	if !strings.Contains(m.View(), "▸ AGY USAGE") {
		t.Fatalf("expected collapsed ▸ AGY USAGE:\n%s", m.View())
	}
	m, _ = sendSidebarKey(t, m, sidebarKeyRune('6'))
	if m.collapsed[secUsage] {
		t.Fatal("expected secUsage expanded on second key 6")
	}

	// Mouse click on AGY USAGE header collapses & focuses
	next, _ := m.Update(tea.WindowSizeMsg{Width: 42, Height: 60})
	m = next.(Model)
	_, ranges := sidebarBodyLayout(t, m)
	r := ranges[secUsage]
	headerY := r.start + 1 + 1 // header line + top bar
	m.cursor = secAgents
	next, _ = m.Update(tea.MouseMsg{
		X:      4,
		Y:      headerY,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	m = next.(Model)
	if m.cursor != secUsage || !m.collapsed[secUsage] {
		t.Fatalf("mouse click on AGY USAGE header: cursor=%d collapsed=%v", m.cursor, m.collapsed)
	}
}

func TestSidebarUsageAsyncNonBlockingInitAndRefresh(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)

	origUsageTickFn := usageTickFn
	var scheduledUsageTicks []time.Duration
	usageTickFn = func(d time.Duration, fn func(time.Time) tea.Msg) tea.Cmd {
		scheduledUsageTicks = append(scheduledUsageTicks, d)
		return func() tea.Msg {
			return fn(now)
		}
	}
	defer func() { usageTickFn = origUsageTickFn }()

	fetcherCalls := 0
	fetcher := func(ctx context.Context) UsageSection {
		fetcherCalls++
		return UsageSection{
			Available: true,
			Groups: []UsageGroup{
				{
					Name: "Claude",
					Buckets: []UsageBucket{
						{ID: "b1", Name: "5h", Window: "5h", RemainingFraction: ptrFloat(0.75), ResetTime: now.Add(2*time.Hour + 3*time.Minute)},
					},
				},
			},
			CreditsAvailable: true,
			RemainingCredits: 125,
			FetchedAt:        now,
		}
	}

	// Default UsageInterval stays 0 (no automatic periodic timer in Init).
	mDefault := NewModel(TUIOptions{Workspace: repo, HomeDir: home, SessionID: sessionUUID, UsageFetcher: fetcher})
	if mDefault.opts.UsageInterval != 0 {
		t.Fatalf("default UsageInterval = %v, want 0", mDefault.opts.UsageInterval)
	}
	defaultInit := mDefault.Init()
	if defaultInit == nil {
		t.Fatal("default Init() returned nil")
	}
	defaultBatch, ok := defaultInit().(tea.BatchMsg)
	if !ok {
		t.Fatalf("default Init()() returned %T, want tea.BatchMsg", defaultInit())
	}
	if len(defaultBatch) != 2 {
		t.Fatalf("default Init() batch len = %d, want 2 (scheduleTick + usageStartMsg only)", len(defaultBatch))
	}
	if len(scheduledUsageTicks) != 0 {
		t.Fatalf("default Init() must not schedule periodic usageTickMsg, got %v", scheduledUsageTicks)
	}

	// Explicit positive UsageInterval clamps to minUsageInterval (60s) and schedules usageTickMsg in Init.
	mClamped := NewModel(TUIOptions{Workspace: repo, HomeDir: home, SessionID: sessionUUID, UsageInterval: 5 * time.Second, UsageFetcher: fetcher})
	if mClamped.opts.UsageInterval != minUsageInterval || minUsageInterval != 60*time.Second {
		t.Fatalf("clamped UsageInterval = %v, want minUsageInterval=%v (60s)", mClamped.opts.UsageInterval, minUsageInterval)
	}
	clampedInit := mClamped.Init()
	clampedBatch, ok := clampedInit().(tea.BatchMsg)
	if !ok || len(clampedBatch) != 3 {
		t.Fatalf("explicit UsageInterval Init() batch = %T len=%d, want 3", clampedInit(), len(clampedBatch))
	}
	if len(scheduledUsageTicks) != 1 || scheduledUsageTicks[0] != 60*time.Second {
		t.Fatalf("explicit UsageInterval Init() scheduled ticks = %v, want [60s]", scheduledUsageTicks)
	}
	scheduledUsageTicks = nil

	m := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		UsageFetcher: fetcher,
		Now:          func() time.Time { return now },
		NoColor:      true,
	})

	// NewModel must be non-blocking and never call UsageFetcher synchronously.
	if fetcherCalls != 0 {
		t.Fatalf("NewModel called UsageFetcher %d times, want 0", fetcherCalls)
	}
	if !m.snap.Usage.Loading {
		t.Fatal("expected NewModel to set snap.Usage.Loading = true")
	}
	initView := m.View()
	if !strings.Contains(initView, "loading…") || !strings.Contains(initView, "Fetching agy quota…") {
		t.Fatalf("expected loading state in initial view:\n%s", initView)
	}

	// Init() returns a batch containing usageStartMsg{} and no periodic usage tick.
	initCmd := m.Init()
	if initCmd == nil {
		t.Fatal("Init() returned nil")
	}
	batchMsg, ok := initCmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("Init()() returned %T, want tea.BatchMsg", initCmd())
	}
	if len(scheduledUsageTicks) != 0 {
		t.Fatalf("Init() scheduled unexpected usage ticks: %v", scheduledUsageTicks)
	}
	var gotStart bool
	for _, c := range batchMsg {
		if c == nil {
			continue
		}
		// Only invoke non-timer immediate cmd or check; note tea.Tick blocks until interval,
		// so run with a short timeout to find usageStartMsg without waiting.
		ch := make(chan tea.Msg, 1)
		go func(cmd tea.Cmd) { ch <- cmd() }(c)
		select {
		case msg := <-ch:
			if start, isStart := msg.(usageStartMsg); isStart {
				gotStart = true
				next, startCmd := m.Update(start)
				m = next.(Model)
				if !m.fetchingUsage || startCmd == nil {
					t.Fatalf("usageStartMsg: fetchingUsage=%v startCmd=%v", m.fetchingUsage, startCmd)
				}
				uMsg := startCmd()
				um, isUsage := uMsg.(usageMsg)
				if !isUsage {
					t.Fatalf("startCmd() returned %T, want usageMsg", uMsg)
				}
				next, _ = m.Update(um)
				m = next.(Model)
			}
		case <-time.After(30 * time.Millisecond):
		}
	}
	if !gotStart {
		t.Fatal("Init() batch did not emit usageStartMsg")
	}
	if fetcherCalls != 1 {
		t.Fatalf("fetcherCalls = %d, want 1", fetcherCalls)
	}
	if m.fetchingUsage || m.snap.Usage.Loading || !m.snap.Usage.Available {
		t.Fatalf("unexpected state after usageMsg: fetchingUsage=%v usage=%+v", m.fetchingUsage, m.snap.Usage)
	}
	updatedView := m.View()
	for _, want := range []string{"Claude", "75%", "2h3m", "AI credits", "125"} {
		if !strings.Contains(updatedView, want) {
			t.Fatalf("expected %q in updated view:\n%s", want, updatedView)
		}
	}
}

func TestSidebarFastSnapshotTickPreservesUsage(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace: repo,
		HomeDir:   home,
		SessionID: sessionUUID,
		NoColor:   true,
	})
	m.snap.Usage = UsageSection{
		Available: true,
		Groups: []UsageGroup{
			{Name: "Gemini", Buckets: []UsageBucket{{Window: "5h", RemainingFraction: ptrFloat(0.6)}}},
		},
		CreditsAvailable: true,
		RemainingCredits: 42,
	}

	next, _ := m.Update(tickMsg(time.Now()))
	m = next.(Model)
	next, _ = m.Update(snapshotMsg{
		includedGitDiff: false,
		snap:            Snapshot{ProjectName: "proj"},
	})
	m = next.(Model)

	if !m.snap.Usage.Available || len(m.snap.Usage.Groups) != 1 || m.snap.Usage.RemainingCredits != 42 {
		t.Fatalf("snapshotMsg wiped Usage: %+v", m.snap.Usage)
	}
}

func TestSidebarUsageTickAndOverlapGuard(t *testing.T) {
	origUsageTickFn := usageTickFn
	var tickIntervals []time.Duration
	usageTickFn = func(d time.Duration, fn func(time.Time) tea.Msg) tea.Cmd {
		tickIntervals = append(tickIntervals, d)
		return func() tea.Msg {
			return fn(time.Now())
		}
	}
	defer func() { usageTickFn = origUsageTickFn }()

	var calls int
	fetcher := func(ctx context.Context) UsageSection {
		calls++
		return UsageSection{Available: true}
	}

	m := Model{
		opts: TUIOptions{
			UsageInterval: 60 * time.Second,
			UsageFetcher:  fetcher,
			NoColor:       true,
		},
		width: defaultSidebarWidth,
	}

	// When not fetching, usageTickMsg triggers fetchUsageCmd + nextTick
	next, cmd := m.Update(usageTickMsg(time.Now()))
	m = next.(Model)
	if !m.fetchingUsage || cmd == nil {
		t.Fatalf("expected fetchingUsage=true and batch cmd on usageTickMsg, got fetching=%v cmd=%v", m.fetchingUsage, cmd)
	}
	batch, ok := cmd().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatalf("expected 2-cmd batch on usageTickMsg, got %#v", cmd())
	}

	// When already fetching, usageTickMsg must NOT start an overlapping fetch
	next, cmd = m.Update(usageTickMsg(time.Now()))
	m = next.(Model)
	if !m.fetchingUsage || cmd == nil {
		t.Fatalf("expected fetchingUsage=true and single nextTick cmd")
	}
	tickRes := cmd()
	if _, isBatch := tickRes.(tea.BatchMsg); isBatch {
		t.Fatalf("expected single tick cmd (not batch) while fetchingUsage is true")
	}
	if _, isTick := tickRes.(usageTickMsg); !isTick {
		t.Fatalf("expected single usageTickMsg while fetchingUsage is true, got %T", tickRes)
	}

	// When UsageInterval <= 0, usageTickMsg returns nil cmd
	m.opts.UsageInterval = 0
	m.fetchingUsage = false
	next, cmd = m.Update(usageTickMsg(time.Now()))
	m = next.(Model)
	if cmd != nil || m.fetchingUsage {
		t.Fatalf("expected no-op on usageTickMsg when UsageInterval=0, got cmd=%v fetching=%v", cmd, m.fetchingUsage)
	}

	// When DisableUsage is true, usageTickMsg returns nil cmd
	m.opts.UsageInterval = 60 * time.Second
	m.opts.DisableUsage = true
	m.fetchingUsage = false
	next, cmd = m.Update(usageTickMsg(time.Now()))
	m = next.(Model)
	if cmd != nil || m.fetchingUsage {
		t.Fatalf("expected no-op on usageTickMsg when DisableUsage=true, got cmd=%v fetching=%v", cmd, m.fetchingUsage)
	}

	if len(tickIntervals) != 2 {
		t.Fatalf("scheduled tick count = %d, want 2 (%v)", len(tickIntervals), tickIntervals)
	}
	for i, d := range tickIntervals {
		if d != 60*time.Second {
			t.Fatalf("tickIntervals[%d] = %v, want 60s", i, d)
		}
	}
}

func TestSidebarUsageAuthCircuitBreaker(t *testing.T) {
	origUsageTickFn := usageTickFn
	var tickCount int
	usageTickFn = func(d time.Duration, fn func(time.Time) tea.Msg) tea.Cmd {
		tickCount++
		return func() tea.Msg {
			return fn(time.Now())
		}
	}
	defer func() { usageTickFn = origUsageTickFn }()

	repo, home, sessionUUID := setupSidebarTestRepo(t)
	var fetcherCalls int
	fetcher := func(ctx context.Context) UsageSection {
		fetcherCalls++
		return UsageSection{
			Available: true,
			Groups: []UsageGroup{
				{Name: "Gemini", Buckets: []UsageBucket{{Window: "5h", RemainingFraction: ptrFloat(0.9)}}},
			},
		}
	}

	m := NewModel(TUIOptions{
		Workspace:     repo,
		HomeDir:       home,
		SessionID:     sessionUUID,
		UsageInterval: 60 * time.Second,
		UsageFetcher:  fetcher,
		NoColor:       true,
	})

	// AuthRequired usageMsg trips the circuit breaker.
	m.fetchingUsage = true
	next, _ := m.Update(usageMsg{usage: UsageSection{
		Available:    false,
		Error:        "agy sign-in required (press r)",
		AuthRequired: true,
	}})
	m = next.(Model)

	if !m.usageAuthPaused || m.fetchingUsage {
		t.Fatalf("expected usageAuthPaused=true and fetchingUsage=false, got paused=%v fetching=%v", m.usageAuthPaused, m.fetchingUsage)
	}
	if !m.snap.Usage.AuthRequired || m.snap.Usage.Error != "agy sign-in required (press r)" {
		t.Fatalf("unexpected snap.Usage after auth error: %+v", m.snap.Usage)
	}

	// Subsequent usageTickMsg becomes a complete no-op while paused.
	next, tickCmd := m.Update(usageTickMsg(time.Now()))
	m = next.(Model)
	if tickCmd != nil || m.fetchingUsage || tickCount != 0 {
		t.Fatalf("expected usageTickMsg no-op while usageAuthPaused, got cmd=%v fetching=%v tickCount=%d", tickCmd, m.fetchingUsage, tickCount)
	}

	// Pressing 'r' clears usageAuthPaused and retries once.
	m, rCmd := sendSidebarKey(t, m, sidebarKeyRune('r'))
	if m.usageAuthPaused {
		t.Fatal("expected pressing 'r' to clear usageAuthPaused")
	}
	if !m.fetchingUsage || rCmd == nil {
		t.Fatalf("expected pressing 'r' to start fetch, got fetching=%v cmd=%v", m.fetchingUsage, rCmd)
	}
	batch, ok := rCmd().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatalf("expected 2-cmd batch on 'r', got %T", rCmd())
	}
	var gotUsageMsg usageMsg
	var foundUsage bool
	for _, c := range batch {
		msg := c()
		if um, ok := msg.(usageMsg); ok {
			gotUsageMsg = um
			foundUsage = true
		}
	}
	if !foundUsage || fetcherCalls != 1 {
		t.Fatalf("expected 1 usage fetch from 'r' retry, foundUsage=%v fetcherCalls=%d", foundUsage, fetcherCalls)
	}

	// Successful retry keeps usageAuthPaused=false and clears snap.Usage.AuthRequired.
	next, _ = m.Update(gotUsageMsg)
	m = next.(Model)
	if m.usageAuthPaused || m.snap.Usage.AuthRequired || !m.snap.Usage.Available {
		t.Fatalf("expected cleared auth pause after successful retry: paused=%v usage=%+v", m.usageAuthPaused, m.snap.Usage)
	}

	// Stale-on-error mode also propagates AuthRequired=true and pauses ticks.
	m.fetchingUsage = true
	next, _ = m.Update(usageMsg{usage: UsageSection{
		Available:    false,
		Error:        "agy sign-in required (press r)",
		AuthRequired: true,
	}})
	m = next.(Model)
	if !m.usageAuthPaused || !m.snap.Usage.Available || !m.snap.Usage.AuthRequired {
		t.Fatalf("expected stale-on-error to preserve Available and propagate AuthRequired=true, got paused=%v usage=%+v", m.usageAuthPaused, m.snap.Usage)
	}
	next, tickCmd = m.Update(usageTickMsg(time.Now()))
	m = next.(Model)
	if tickCmd != nil || m.fetchingUsage {
		t.Fatalf("expected usageTickMsg no-op in stale auth-paused mode, got cmd=%v fetching=%v", tickCmd, m.fetchingUsage)
	}
}

func TestSidebarUsageAuthRecoveryResumesUsageTick(t *testing.T) {
	origUsageTickFn := usageTickFn
	var scheduledIntervals []time.Duration
	usageTickFn = func(d time.Duration, fn func(time.Time) tea.Msg) tea.Cmd {
		scheduledIntervals = append(scheduledIntervals, d)
		return func() tea.Msg {
			return fn(time.Now())
		}
	}
	defer func() { usageTickFn = origUsageTickFn }()

	repo, home, sessionUUID := setupSidebarTestRepo(t)
	fetcher := func(ctx context.Context) UsageSection {
		return UsageSection{
			Available: true,
			Groups: []UsageGroup{
				{Name: "Gemini", Buckets: []UsageBucket{{Window: "5h", RemainingFraction: ptrFloat(0.8)}}},
			},
		}
	}

	// Explicit UsageInterval: dropping usageTickMsg under auth pause sets usageTickStopped,
	// and a subsequent successful usageMsg after 'r' resumes scheduleUsageTick.
	m := NewModel(TUIOptions{
		Workspace:     repo,
		HomeDir:       home,
		SessionID:     sessionUUID,
		UsageInterval: 60 * time.Second,
		UsageFetcher:  fetcher,
		NoColor:       true,
	})

	// 1. AuthRequired pauses polling.
	m.fetchingUsage = true
	next, cmd := m.Update(usageMsg{usage: UsageSection{
		Available:    false,
		Error:        "agy sign-in required (press r)",
		AuthRequired: true,
	}})
	m = next.(Model)
	if cmd != nil || !m.usageAuthPaused || m.usageTickStopped {
		t.Fatalf("after AuthRequired: cmd=%v paused=%v stopped=%v", cmd, m.usageAuthPaused, m.usageTickStopped)
	}

	// 2. usageTickMsg arrives while paused -> drops timer chain and sets usageTickStopped.
	next, cmd = m.Update(usageTickMsg(time.Now()))
	m = next.(Model)
	if cmd != nil || !m.usageTickStopped || len(scheduledIntervals) != 0 {
		t.Fatalf("after dropped usageTickMsg: cmd=%v stopped=%v intervals=%v", cmd, m.usageTickStopped, scheduledIntervals)
	}

	// 3. Pressing 'r' clears pause and starts fetch; successful usageMsg resumes scheduleUsageTick.
	m, rCmd := sendSidebarKey(t, m, sidebarKeyRune('r'))
	if m.usageAuthPaused || !m.fetchingUsage || rCmd == nil {
		t.Fatalf("after 'r': paused=%v fetching=%v cmd=%v", m.usageAuthPaused, m.fetchingUsage, rCmd)
	}
	batch, ok := rCmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("expected tea.BatchMsg from 'r', got %T", rCmd())
	}
	var gotUsageMsg usageMsg
	var found bool
	for _, c := range batch {
		if um, isUsage := c().(usageMsg); isUsage {
			gotUsageMsg = um
			found = true
		}
	}
	if !found || !gotUsageMsg.usage.Available {
		t.Fatalf("expected successful usageMsg from 'r', found=%v msg=%+v", found, gotUsageMsg)
	}

	next, resumeCmd := m.Update(gotUsageMsg)
	m = next.(Model)
	if m.usageTickStopped || m.usageAuthPaused {
		t.Fatalf("expected usageTickStopped=false and usageAuthPaused=false after recovery, got stopped=%v paused=%v", m.usageTickStopped, m.usageAuthPaused)
	}
	if resumeCmd == nil {
		t.Fatal("expected non-nil rescheduled scheduleUsageTick cmd after recovery")
	}
	if len(scheduledIntervals) != 1 || scheduledIntervals[0] != 60*time.Second {
		t.Fatalf("scheduledIntervals = %v, want [60s]", scheduledIntervals)
	}
	if _, isTick := resumeCmd().(usageTickMsg); !isTick {
		t.Fatalf("expected resumed cmd to emit usageTickMsg, got %T", resumeCmd())
	}

	// Default UsageInterval == 0 still returns nil (zero periodic polling by default).
	scheduledIntervals = nil
	mZero := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		UsageFetcher: fetcher,
		NoColor:      true,
	})
	mZero.usageAuthPaused = true
	next, cmd = mZero.Update(usageTickMsg(time.Now()))
	mZero = next.(Model)
	if cmd != nil || mZero.usageTickStopped {
		t.Fatalf("UsageInterval=0 usageTickMsg: cmd=%v stopped=%v", cmd, mZero.usageTickStopped)
	}
	mZero.fetchingUsage = true
	next, cmd = mZero.Update(usageMsg{usage: UsageSection{Available: true}})
	mZero = next.(Model)
	if cmd != nil || len(scheduledIntervals) != 0 {
		t.Fatalf("UsageInterval=0 recovery must return nil cmd and schedule no ticks, got cmd=%v intervals=%v", cmd, scheduledIntervals)
	}
}

func TestSidebarKeyRRefreshesSnapshotAndUsageWithGuard(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	fetcher := func(ctx context.Context) UsageSection {
		return UsageSection{Available: true}
	}
	m := NewModel(TUIOptions{
		Workspace:    repo,
		HomeDir:      home,
		SessionID:    sessionUUID,
		UsageFetcher: fetcher,
		NoColor:      true,
	})

	// Both idle -> 'r' triggers batch of collectCmd + fetchUsageCmd
	m, cmd := sendSidebarKey(t, m, sidebarKeyRune('r'))
	if !m.collecting || !m.fetchingUsage || cmd == nil {
		t.Fatalf("expected both collecting and fetchingUsage true, got collecting=%v fetching=%v cmd=%v", m.collecting, m.fetchingUsage, cmd)
	}
	batch, ok := cmd().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatalf("expected 2-cmd batch on 'r', got %T", cmd())
	}

	// If fetchingUsage is still true, 'r' only runs collectCmd
	m.collecting = false
	m, cmd = sendSidebarKey(t, m, sidebarKeyRune('r'))
	if !m.collecting || !m.fetchingUsage || cmd == nil {
		t.Fatalf("expected collecting=true while fetchingUsage guarded")
	}
	if _, isSnap := cmd().(snapshotMsg); !isSnap {
		t.Fatalf("expected single snapshotMsg cmd when fetchingUsage already in progress")
	}
}

func TestSidebarUsageStaleOnError(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	m := Model{
		opts:          TUIOptions{NoColor: true, Now: func() time.Time { return now }},
		width:         44,
		fetchingUsage: true,
		snap: Snapshot{
			ProjectName: "proj",
			Usage: UsageSection{
				Available: true,
				Groups: []UsageGroup{
					{Name: "Gemini", Buckets: []UsageBucket{{Window: "5h", RemainingFraction: ptrFloat(0.8)}}},
				},
				CreditsAvailable: true,
				RemainingCredits: 50,
				FetchedAt:        now.Add(-time.Minute),
			},
		},
	}

	next, _ := m.Update(usageMsg{usage: UsageSection{
		Available: false,
		Error:     "network timeout\x1b[31m",
	}})
	m = next.(Model)

	if m.fetchingUsage || !m.snap.Usage.Available || m.snap.Usage.Loading {
		t.Fatalf("unexpected stale state: fetching=%v usage=%+v", m.fetchingUsage, m.snap.Usage)
	}
	if len(m.snap.Usage.Groups) != 1 || m.snap.Usage.RemainingCredits != 50 {
		t.Fatalf("expected cached groups and credits preserved: %+v", m.snap.Usage)
	}
	view := m.View()
	if strings.Contains(view, "\x1b[") {
		t.Fatalf("leaked ANSI escape in NoColor stale view:\n%q", view)
	}
	for _, want := range []string{"Gemini", "80%", "50", "! stale: network timeout"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected %q in stale view:\n%s", want, view)
		}
	}
}

func TestSidebarUsageRenderingModesCountdownsCreditsAndWidths(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)

	t.Run("disabled_and_error_and_na_states", func(t *testing.T) {
		mOff := Model{opts: TUIOptions{DisableUsage: true, NoColor: true}, width: 40}
		if v := mOff.View(); !strings.Contains(v, "off") || !strings.Contains(v, "Disabled (--no-usage)") {
			t.Fatalf("unexpected disabled view:\n%s", v)
		}

		mErr := Model{opts: TUIOptions{NoColor: true}, width: 40, snap: Snapshot{Usage: UsageSection{Error: "API key mode"}}}
		if v := mErr.View(); !strings.Contains(v, "err") || !strings.Contains(v, "API key mode") {
			t.Fatalf("unexpected error view:\n%s", v)
		}

		mNA := Model{opts: TUIOptions{NoColor: true}, width: 40}
		if v := mNA.View(); !strings.Contains(v, "n/a") || !strings.Contains(v, "No account quota data") {
			t.Fatalf("unexpected n/a view:\n%s", v)
		}
	})

	t.Run("countdown_formats_epoch_disabled_and_credits", func(t *testing.T) {
		cases := []struct {
			reset time.Time
			want  string
		}{
			{time.Time{}, ""},
			{time.Unix(0, 0), ""},
			{now.Add(-5 * time.Second), "now"},
			{now.Add(30 * time.Second), "<1m"},
			{now.Add(45 * time.Minute), "45m"},
			{now.Add(2*time.Hour + 3*time.Minute), "2h3m"},
			{now.Add(6*24*time.Hour + 13*time.Hour), "6d13h"},
		}
		for _, tc := range cases {
			if got := formatResetCountdown(tc.reset, now); got != tc.want {
				t.Fatalf("formatResetCountdown(%v) = %q, want %q", tc.reset, got, tc.want)
			}
		}

		m := Model{
			opts:  TUIOptions{NoColor: true, Now: func() time.Time { return now }},
			width: 44,
			snap: Snapshot{
				ProjectName: "proj",
				Usage: UsageSection{
					Available: true,
					Groups: []UsageGroup{
						{
							Name: "Claude",
							Buckets: []UsageBucket{
								{Window: "weekly", RemainingFraction: ptrFloat(0.15), ResetTime: now.Add(6*24*time.Hour + 13*time.Hour)},
								{Window: "5h", RemainingFraction: ptrFloat(0.65), ResetTime: now.Add(2*time.Hour + 3*time.Minute)},
								{Window: "daily", RemainingFraction: ptrFloat(0.90), ResetTime: time.Unix(0, 0)},
								{Window: "extra", Disabled: true},
							},
						},
					},
					CreditsAvailable: true,
					RemainingCredits: 12.50,
				},
			},
		}
		v := m.View()
		for _, want := range []string{"15%", "wk", "6d13h", "5h", "2h3m", "1d", "90%", "extra  disabled", "AI credits", "12.5"} {
			if !strings.Contains(v, want) {
				t.Fatalf("expected %q in view:\n%s", want, v)
			}
		}
		// Epoch reset time on 1d bucket must omit countdown separator
		for _, line := range strings.Split(v, "\n") {
			if strings.Contains(line, "1d") && strings.Contains(line, "·") {
				t.Fatalf("epoch reset time should omit countdown on line: %q", line)
			}
		}

		// Zero AI credits must be hidden
		m.snap.Usage.RemainingCredits = 0
		if v2 := m.View(); strings.Contains(v2, "AI credits") {
			t.Fatalf("expected zero AI credits to be hidden:\n%s", v2)
		}
	})

	t.Run("narrow_28_and_wide_120_width_bounds_and_color", func(t *testing.T) {
		for _, noColor := range []bool{true, false} {
			for _, w := range []int{28, 40, 42, 120} {
				m := Model{
					opts:  TUIOptions{NoColor: noColor, Now: func() time.Time { return now }},
					width: w,
					snap: Snapshot{
						ProjectName: "proj",
						Branch:      "feat/usage",
						Usage: UsageSection{
							Available: true,
							Groups: []UsageGroup{
								{
									Name: "VeryLongModelQuotaGroupNameForBoundsCheck",
									Buckets: []UsageBucket{
										{Window: "weekly", RemainingFraction: ptrFloat(0.85), ResetTime: now.Add(6*24*time.Hour + 13*time.Hour)},
										{Window: "5h", RemainingFraction: ptrFloat(0.35), ResetTime: now.Add(45 * time.Minute)},
										{Window: "daily", RemainingFraction: ptrFloat(0.10), ResetTime: now.Add(20 * time.Second)},
									},
								},
							},
							CreditsAvailable: true,
							RemainingCredits: 125,
							Error:            "stale warning",
						},
					},
				}
				v := m.View()
				if noColor && strings.Contains(v, "\x1b[") {
					t.Fatalf("width=%d NoColor emitted ANSI escapes:\n%q", w, v)
				}
				if strings.Contains(v, "█") || strings.Contains(v, "░") {
					t.Fatalf("noColor=%v width=%d emitted legacy block glyphs █/░:\n%s", noColor, w, v)
				}
				for i, line := range strings.Split(strings.TrimSuffix(v, "\n"), "\n") {
					lw := lipgloss.Width(line)
					if lw > w {
						t.Fatalf("noColor=%v width=%d line %d exceeds width (%d > %d): %q", noColor, w, i, lw, w, line)
					}
					if strings.Contains(line, "│") || strings.Contains(line, "╭") || strings.Contains(line, "╰") {
						if lw != w {
							t.Fatalf("noColor=%v width=%d boxed line %d misaligned (%d != %d): %q", noColor, w, i, lw, w, line)
						}
						if noColor && strings.HasPrefix(line, "│") && !strings.HasSuffix(line, "│") {
							t.Fatalf("width=%d NoColor line %d missing aligned right border: %q", w, i, line)
						}
					}
				}
			}
		}
	})

	t.Run("style_a_full_width_aligned_line_bars", func(t *testing.T) {
		m := Model{
			opts:  TUIOptions{NoColor: true, Now: func() time.Time { return now }},
			width: 42,
			snap: Snapshot{
				ProjectName: "proj",
				Branch:      "main",
				Usage: UsageSection{
					Available: true,
					Groups: []UsageGroup{
						{
							Name: "Gemini Models",
							Buckets: []UsageBucket{
								{Window: "weekly", RemainingFraction: ptrFloat(0.98), ResetTime: now.Add(6*24*time.Hour + 12*time.Hour)},
								{Window: "5h", RemainingFraction: ptrFloat(1.00), ResetTime: time.Time{}},
							},
						},
						{
							Name: "Claude",
							Buckets: []UsageBucket{
								{Window: "5h", RemainingFraction: ptrFloat(0.50), ResetTime: now.Add(1*time.Hour + 5*time.Minute)},
							},
						},
					},
				},
			},
		}

		sect := m.renderUsageSection(42, 38)
		if strings.Contains(sect, "█") || strings.Contains(sect, "░") {
			t.Fatalf("expected Style A ━/─ bars, not █/░:\n%s", sect)
		}

		var bucketRows []string
		for _, line := range strings.Split(sect, "\n") {
			if strings.Contains(line, "  wk ") || strings.Contains(line, "  5h ") {
				bucketRows = append(bucketRows, line)
			}
		}
		if len(bucketRows) != 3 {
			t.Fatalf("expected 3 active bucket rows, got %d:\n%s", len(bucketRows), sect)
		}

		for i, row := range bucketRows {
			if lw := lipgloss.Width(row); lw != 42 {
				t.Fatalf("row %d width = %d, want 42: %q", i, lw, row)
			}
			filledCount := strings.Count(row, "━")
			emptyCount := strings.Count(row, "─")
			totalBar := filledCount + emptyCount
			if totalBar != 20 {
				t.Fatalf("row %d bar width = %d (filled=%d, empty=%d), want 20: %q", i, totalBar, filledCount, emptyCount, row)
			}
			barStart := strings.IndexAny(row, "━─")
			if barStart < 0 {
				t.Fatalf("row %d missing ━/─ bar: %q", i, row)
			}
			if i == 0 && barStart != strings.IndexAny(bucketRows[0], "━─") {
				t.Fatalf("unexpected barStart mismatch")
			}
			if barStart != strings.IndexAny(bucketRows[0], "━─") {
				t.Fatalf("row %d bar start byte offset %d != row 0 (%d): %q vs %q", i, barStart, strings.IndexAny(bucketRows[0], "━─"), row, bucketRows[0])
			}
		}

		// Verify mixed filled/empty glyphs on the 50% row
		if strings.Count(bucketRows[2], "━") != 10 || strings.Count(bucketRows[2], "─") != 10 {
			t.Fatalf("expected 10 filled (━) and 10 empty (─) cells for 50%% at barW=20, got %q", bucketRows[2])
		}

		// Verify mixed label lengths still align bar start and end columns.
		mMixed := Model{
			opts:  TUIOptions{NoColor: true, Now: func() time.Time { return now }},
			width: 42,
			snap: Snapshot{
				Usage: UsageSection{
					Available: true,
					Groups: []UsageGroup{
						{
							Name: "Mixed",
							Buckets: []UsageBucket{
								{Window: "wk", RemainingFraction: ptrFloat(0.75), ResetTime: now.Add(2 * time.Hour)},
								{Window: "custom", RemainingFraction: ptrFloat(0.25)},
							},
						},
					},
				},
			},
		}
		sectMixed := mMixed.renderUsageSection(42, 38)
		var wkRow, customRow string
		for _, line := range strings.Split(sectMixed, "\n") {
			if strings.Contains(line, "  wk ") {
				wkRow = line
			}
			if strings.Contains(line, "  custom ") {
				customRow = line
			}
		}
		if wkRow == "" || customRow == "" {
			t.Fatalf("expected both wk and custom rows:\n%s", sectMixed)
		}
		barStartRune := func(line string) int {
			idx := strings.IndexAny(line, "━─")
			if idx < 0 {
				return -1
			}
			return lipgloss.Width(line[:idx])
		}
		barEndRune := func(line string) int {
			idx := strings.LastIndexAny(line, "━─")
			if idx < 0 {
				return -1
			}
			// Advance past the 3-byte UTF-8 box drawing rune.
			return lipgloss.Width(line[:idx+len("━")])
		}
		if barStartRune(wkRow) != barStartRune(customRow) {
			t.Fatalf("bar start columns differ: wk=%d custom=%d\n%s", barStartRune(wkRow), barStartRune(customRow), sectMixed)
		}
		if barEndRune(wkRow) != barEndRune(customRow) {
			t.Fatalf("bar end columns differ: wk=%d custom=%d\n%s", barEndRune(wkRow), barEndRune(customRow), sectMixed)
		}

		// Narrow width + extremely long custom label triggers clean fallback without bar.
		mNarrowLong := Model{
			opts:  TUIOptions{NoColor: true, Now: func() time.Time { return now }},
			width: 28,
			snap: Snapshot{
				Usage: UsageSection{
					Available: true,
					Groups: []UsageGroup{
						{
							Name: "Quota",
							Buckets: []UsageBucket{
								{Window: "very-long-custom-window-label", RemainingFraction: ptrFloat(0.80), ResetTime: now.Add(2 * time.Hour)},
							},
						},
					},
				},
			},
		}
		for _, noColor := range []bool{true, false} {
			mNarrowLong.opts.NoColor = noColor
			v := mNarrowLong.renderUsageSection(28, 24)
			if strings.Contains(v, "━") {
				t.Fatalf("noColor=%v expected bar fallback when sharedBarW < 4:\n%s", noColor, v)
			}
			for i, line := range strings.Split(v, "\n") {
				if lw := lipgloss.Width(line); lw != 28 {
					t.Fatalf("noColor=%v fallback line %d width = %d, want 28: %q", noColor, i, lw, line)
				}
			}
		}
	})
}

func TestSidebarUsageFetchCanceledWithProgramContext(t *testing.T) {
	parentCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	fetcherCanceled := make(chan struct{})

	m := NewModel(TUIOptions{
		Workspace: t.TempDir(),
		HomeDir:   t.TempDir(),
		Context:   parentCtx,
		NoColor:   true,
		UsageFetcher: func(ctx context.Context) UsageSection {
			close(started)
			<-ctx.Done()
			close(fetcherCanceled)
			return UsageSection{Error: ctx.Err().Error()}
		},
	})

	next, cmd := m.Update(usageStartMsg{})
	m = next.(Model)
	if !m.fetchingUsage || cmd == nil {
		t.Fatalf("expected fetchingUsage=true and non-nil cmd, got fetching=%v cmd=%v", m.fetchingUsage, cmd)
	}

	done := make(chan tea.Msg, 1)
	go func() {
		done <- cmd()
	}()

	select {
	case <-started:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for UsageFetcher to start")
	}

	cancel()

	select {
	case <-fetcherCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("canceling TUIOptions.Context did not cancel UsageFetcher context")
	}

	select {
	case msg := <-done:
		um, ok := msg.(usageMsg)
		if !ok {
			t.Fatalf("cmd() returned %T, want usageMsg", msg)
		}
		if um.usage.Loading {
			t.Fatal("expected usageMsg.usage.Loading = false")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for fetchUsageCmd to return after cancel")
	}
}

func TestSidebarAgentsOptionCHybridCardsAndBadges(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("active_cards_live_elapsed_files_tokens_and_native", func(t *testing.T) {
		m := Model{
			opts: TUIOptions{
				NoColor: true,
				Now:     func() time.Time { return now },
			},
			width: 48,
			snap: Snapshot{
				ProjectName: "proj",
				Branch:      "main",
				Agents: AgentsSection{
					State: "working",
					Native: []AgentEntry{
						{Name: "explore", Role: "Explore", Model: "Gemini 4 Neon (High)", Status: "active"},
						{Name: "sub-impl", Role: "implementer", Model: "ag/gemini-4-hydrogen-high", Status: "running"},
					},
					External: []ExternalTaskEntry{
						{
							TaskID:       "ext-files",
							Role:         "review",
							Provider:     "codex",
							Model:        "gpt-5.4",
							Turns:        7,
							Status:       "running",
							CreatedAt:    now.Add(-42 * time.Second),
							SurfaceCount: 3,
						},
						{
							TaskID:      "ext-tok",
							Role:        "audit",
							Provider:    "claude",
							Model:       "Gemini 4 Flash (Medium)",
							Turns:       0,
							Status:      "running",
							UpdatedAt:   now.Add(-15 * time.Second),
							TotalTokens: 12500,
						},
					},
				},
			},
		}

		sect := m.renderAgentsSection(48, 44)
		for _, want := range []string{
			"4 run",
			"● Explore", "Neon (hi)", "Gemini 4 Neon (High)",
			"● implementer", "hydrogen (hi)", "ag/gemini-4-hydrogen-high · sub-impl",
			"● review", "7t · 42s", "codex · gpt-5.4 · 3 files",
			"● audit", "15s", "claude · Flash (med) · 12.5k tok",
		} {
			if !strings.Contains(sect, want) {
				t.Fatalf("expected %q in active AGENTS section:\n%s", want, sect)
			}
		}
		// Name == Role case-insensitively ("explore" vs "Explore") must not duplicate on line 2.
		if strings.Contains(sect, "Gemini 4 Neon (High) · explore") {
			t.Fatalf("did not expect duplicate case-insensitive name on line 2:\n%s", sect)
		}
	})

	t.Run("unified_chronological_finished_agents_and_redacted_error", func(t *testing.T) {
		m := Model{
			opts:  TUIOptions{NoColor: true},
			width: 60,
			snap: Snapshot{
				ProjectName: "proj",
				Branch:      "main",
				Agents: AgentsSection{
					State: "idle",
					Native: []AgentEntry{
						{Name: "n-ok", Role: "explore", Model: "Gemini 4 Pro (Low)", Status: "completed"},
						{Name: "n-err", Role: "planner", Model: "Gemini 4 Hydrogen (XHigh)", Status: "failed"},
					},
					External: []ExternalTaskEntry{
						{
							TaskID:   "e-max",
							Role:     "refuter",
							Provider: "codex",
							Model:    "gpt-5.4",
							Turns:    20,
							Status:   "max_turns",
							Error:    "hit limit with Bearer secret-abc123\x1b[31m!",
						},
						{
							TaskID:   "e-fb",
							Role:     "verifier",
							Provider: "claude",
							Model:    "sonnet-4",
							Turns:    5,
							Status:   "fallback_to_native",
						},
						{
							TaskID:   "e-fail",
							Role:     "coder",
							Provider: "codex",
							Model:    "gpt-5.4",
							Effort:   "high",
							Turns:    3,
							Status:   "failed",
							Error:    "boom sk-ant-secret999",
						},
						{
							TaskID:      "e-done",
							Role:        "worker",
							Provider:    "codex",
							Turns:       6,
							DurationSec: 105,
							Status:      "completed",
						},
						{
							TaskID:      "e-other",
							Role:        "custom",
							Provider:    "local",
							Turns:       2,
							DurationSec: 3660,
							Status:      "paused",
						},
					},
				},
			},
		}

		sect := m.renderAgentsSection(60, 56)
		// 7 total finished items (5 external + 2 native); top 3 (e-max, e-fb, e-fail) shown by default.
		if !strings.Contains(sect, "idle · 2✓ 2! 2✗") {
			t.Fatalf("expected badge 'idle · 2✓ 2! 2✗' in:\n%s", sect)
		}
		if !strings.Contains(sect, "! refuter") || !strings.Contains(sect, "20t · max") {
			t.Fatalf("expected max_turns alert card in:\n%s", sect)
		}
		if strings.Contains(sect, "secret-abc123") || strings.Contains(sect, "secret999") || strings.Contains(sect, "\x1b[") {
			t.Fatalf("expected secret and ANSI escape redacted from error line:\n%s", sect)
		}
		if !strings.Contains(sect, "gpt-5.4 · hit limit with Bearer [redacted]!") {
			t.Fatalf("expected model prepended before redacted bearer token in error line:\n%s", sect)
		}
		if !strings.Contains(sect, "! verifier") || !strings.Contains(sect, "5t · native") || !strings.Contains(sect, "claude · sonnet-4 · fallback_to_native") {
			t.Fatalf("expected fallback_to_native alert card in:\n%s", sect)
		}
		if !strings.Contains(sect, "✗ coder") || !strings.Contains(sect, "3t · fail") || !strings.Contains(sect, "gpt-5.4 (hi) · boom [redacted]") {
			t.Fatalf("expected failed error card in top 3:\n%s", sect)
		}
		for _, hidden := range []string{"worker", "custom", "explore", "planner"} {
			if strings.Contains(sect, hidden) {
				t.Fatalf("expected older item %q folded by default:\n%s", hidden, sect)
			}
		}
		if !strings.Contains(sect, "+4 earlier · press a") {
			t.Fatalf("expected '+4 earlier · press a' for 4 folded items:\n%s", sect)
		}

		// Expanding via 'a' reveals all remaining items in chronological order.
		m, _ = sendSidebarKey(t, m, sidebarKeyRune('a'))
		expanded := m.renderAgentsSection(60, 56)
		for _, want := range []string{
			"✓ worker", "6t · 1m45s",
			"○ custom (paused)", "2t · 1h01m",
			"✓ explore", "Pro (lo)",
			"✗ planner", "Hydrogen (xhi)",
			"showing all · press a to fold",
		} {
			if !strings.Contains(expanded, want) {
				t.Fatalf("expected %q in expanded view:\n%s", want, expanded)
			}
		}
	})

	t.Run("newer_completed_precedes_older_alert_and_alerts_age_out", func(t *testing.T) {
		m := Model{
			opts:  TUIOptions{NoColor: true},
			width: 60,
			snap: Snapshot{
				ProjectName: "proj",
				Branch:      "main",
				Agents: AgentsSection{
					State: "working",
					Native: []AgentEntry{
						{Name: "sub-run", Role: "explore", Model: "Gemini 4 Neon (High)", Status: "running"},
						{Name: "n-old-warn", Role: "auditor", Model: "Gemini 4 Pro (Low)", Status: "timeout"},
					},
					External: []ExternalTaskEntry{
						// External slice is ordered newest-first (UpdatedAt desc).
						{
							TaskID:      "e-new-1",
							Role:        "reviewer",
							Provider:    "codex",
							Model:       "gpt-5.4",
							Turns:       4,
							DurationSec: 22,
							Status:      "completed",
						},
						{
							TaskID:      "e-new-2",
							Role:        "tester",
							Provider:    "codex",
							Model:       "gpt-5.4",
							Turns:       3,
							DurationSec: 15,
							Status:      "completed",
						},
						{
							TaskID:   "e-old-err",
							Role:     "builder",
							Provider: "codex",
							Model:    "gpt-5.4",
							Effort:   "high",
							Turns:    7,
							Status:   "failed",
							Error:    "compile failed",
						},
						{
							TaskID:      "e-new-3",
							Role:        "planner",
							Provider:    "claude",
							Model:       "sonnet-4",
							Turns:       2,
							DurationSec: 10,
							Status:      "completed",
						},
						{
							TaskID:   "e-older-warn",
							Role:     "refuter",
							Provider: "codex",
							Model:    "gpt-5.4",
							Turns:    20,
							Status:   "max_turns",
							Error:    "max turns reached",
						},
					},
				},
			},
		}

		// Case 1: newer ✓ task precedes older ✗ task within the visible top 3.
		sect := m.renderAgentsSection(60, 56)
		if !strings.Contains(sect, "1 run · 3✓ 2! 1✗") {
			t.Fatalf("expected header badge '1 run · 3✓ 2! 1✗' in:\n%s", sect)
		}
		runIdx := strings.Index(sect, "● explore")
		done1Idx := strings.Index(sect, "✓ reviewer")
		done2Idx := strings.Index(sect, "✓ tester")
		errIdx := strings.Index(sect, "✗ builder")
		if runIdx < 0 || done1Idx < 0 || done2Idx < 0 || errIdx < 0 {
			t.Fatalf("expected active and top 3 finished items in:\n%s", sect)
		}
		if !(runIdx < done1Idx && done1Idx < done2Idx && done2Idx < errIdx) {
			t.Fatalf("expected active -> newer ✓ -> older ✗ chronological order in:\n%s", sect)
		}
		// Older items beyond maxRecentFinishedAgents (e-new-3, e-older-warn, n-old-warn) are folded.
		for _, hidden := range []string{"✓ planner", "! refuter", "max turns reached", "! auditor"} {
			if strings.Contains(sect, hidden) {
				t.Fatalf("expected older finished item %q to age out into fold:\n%s", hidden, sect)
			}
		}
		if !strings.Contains(sect, "+3 earlier · press a") {
			t.Fatalf("expected '+3 earlier · press a' in:\n%s", sect)
		}

		// Case 2: once >3 newer finished items precede ALL alerts/errors, alerts age out completely
		// while the header badge still counts them and 'a' reveals their full 2-line cards.
		m.snap.Agents.State = "idle"
		m.snap.Agents.External = []ExternalTaskEntry{
			{TaskID: "e-1", Role: "newer-one", Provider: "codex", Turns: 1, DurationSec: 5, Status: "completed"},
			{TaskID: "e-2", Role: "newer-two", Provider: "codex", Turns: 2, DurationSec: 8, Status: "completed"},
			{TaskID: "e-3", Role: "newer-three", Provider: "codex", Turns: 3, DurationSec: 12, Status: "completed"},
			{TaskID: "e-4", Role: "aged-fail", Provider: "codex", Model: "gpt-5.4", Effort: "high", Turns: 9, Status: "failed", Error: "aged failure detail"},
			{TaskID: "e-5", Role: "aged-warn", Provider: "claude", Model: "sonnet-4", Turns: 12, Status: "max_turns", Error: "aged warn detail"},
		}
		m.snap.Agents.Native = nil

		sect2 := m.renderAgentsSection(60, 56)
		if !strings.Contains(sect2, "idle · 3✓ 1! 1✗") {
			t.Fatalf("expected header badge to still include aged-out 1! 1✗:\n%s", sect2)
		}
		for _, want := range []string{"✓ newer-one", "✓ newer-two", "✓ newer-three", "+2 earlier · press a"} {
			if !strings.Contains(sect2, want) {
				t.Fatalf("expected %q in:\n%s", want, sect2)
			}
		}
		for _, agedOut := range []string{"✗ aged-fail", "aged failure detail", "! aged-warn", "aged warn detail"} {
			if strings.Contains(sect2, agedOut) {
				t.Fatalf("expected aged-out alert/error %q to be folded:\n%s", agedOut, sect2)
			}
		}

		m, _ = sendSidebarKey(t, m, sidebarKeyRune('a'))
		expanded := m.renderAgentsSection(60, 56)
		for _, want := range []string{
			"✗ aged-fail", "9t · fail", "gpt-5.4 (hi) · aged failure detail",
			"! aged-warn", "12t · max", "sonnet-4 · aged warn detail",
			"showing all · press a to fold",
		} {
			if !strings.Contains(expanded, want) {
				t.Fatalf("expected %q in expanded view:\n%s", want, expanded)
			}
		}
		idx3 := strings.Index(expanded, "✓ newer-three")
		idxFail := strings.Index(expanded, "✗ aged-fail")
		idxWarn := strings.Index(expanded, "! aged-warn")
		if !(idx3 >= 0 && idx3 < idxFail && idxFail < idxWarn) {
			t.Fatalf("expected chronological order in expanded view:\n%s", expanded)
		}
	})

	t.Run("header_badge_variants", func(t *testing.T) {
		cases := []struct {
			name   string
			agents AgentsSection
			want   string
		}{
			{
				name: "running_plus_done_and_warn",
				agents: AgentsSection{
					State: "working",
					Native: []AgentEntry{
						{Role: "a1", Status: "running"},
						{Role: "a2", Status: "completed"},
						{Role: "a3", Status: "done"},
					},
					External: []ExternalTaskEntry{
						{Role: "e1", Status: "max_turns"},
					},
				},
				want: "1 run · 2✓ 1!",
			},
			{
				name: "idle_done_only",
				agents: AgentsSection{
					State: "idle",
					Native: []AgentEntry{
						{Role: "a1", Status: "completed"},
						{Role: "a2", Status: "completed"},
						{Role: "a3", Status: "completed"},
					},
				},
				want: "idle · 3✓",
			},
			{
				name: "idle_done_and_err",
				agents: AgentsSection{
					State: "idle",
					External: []ExternalTaskEntry{
						{Role: "e1", Status: "completed"},
						{Role: "e2", Status: "failed"},
					},
				},
				want: "idle · 1✓ 1✗",
			},
			{
				name:   "empty_idle",
				agents: AgentsSection{State: "idle"},
				want:   "idle",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := Model{
					opts:  TUIOptions{NoColor: true},
					width: 44,
					snap:  Snapshot{ProjectName: "proj", Agents: tc.agents},
				}
				sect := m.renderAgentsSection(44, 40)
				headerLine := strings.Split(sect, "\n")[1]
				if !strings.Contains(headerLine, tc.want) {
					t.Fatalf("headerLine = %q, want %q", headerLine, tc.want)
				}
				if tc.name == "empty_idle" && !strings.Contains(sect, "none running") {
					t.Fatalf("expected 'none running' in empty AGENTS section:\n%s", sect)
				}
			})
		}
	})
}

func TestSidebarAgentsOptionCWidthInvariants(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	snap := Snapshot{
		ProjectName: "proj",
		Branch:      "main",
		Agents: AgentsSection{
			State: "working",
			Native: []AgentEntry{
				{
					Name:   "sub-extremely-long-agent-name-for-narrow-width",
					Role:   "extremely-long-role-identifier-日本語",
					Model:  "Gemini 4 Hydrogen (XHigh)",
					Status: "running",
				},
				{
					Name:   "done-native",
					Role:   "research-assistant-with-a-very-long-name",
					Model:  "Gemini 4 Neon (High)",
					Status: "completed",
				},
			},
			External: []ExternalTaskEntry{
				{
					TaskID:       "ext-run",
					Role:         "long-external-worker-role-name",
					Provider:     "codex",
					Model:        "ag/gemini-4-hydrogen-high",
					Turns:        14,
					Status:       "running",
					CreatedAt:    now.Add(-125 * time.Second),
					SurfaceCount: 1,
				},
				{
					TaskID:   "ext-err",
					Role:     "failing-external-verifier-role",
					Provider: "claude",
					Model:    "claude-opus-5-5-high",
					Turns:    9,
					Status:   "failed",
					Error:    "long error message explaining why the external task crashed repeatedly across multiple retries",
				},
				{
					TaskID:      "ext-done",
					Role:        "worker",
					Provider:    "codex",
					Turns:       8,
					DurationSec: 65,
					Status:      "completed",
				},
			},
		},
	}

	widths := []int{28, 36, 40, 42, 60, 120, 200}
	for _, w := range widths {
		for _, noColor := range []bool{true, false} {
			m := Model{
				opts:  TUIOptions{NoColor: noColor, Now: func() time.Time { return now }},
				width: w,
				snap:  snap,
			}
			view := m.View()
			for i, line := range strings.Split(strings.TrimSuffix(view, "\n"), "\n") {
				if lw := lipgloss.Width(line); lw > w {
					t.Fatalf("width=%d noColor=%v line %d exceeds width (%d > %d): %q",
						w, noColor, i, lw, w, line)
				}
			}
		}
	}
}

func TestSidebarFormatAgentModelAndEffortAndRows(t *testing.T) {
	t.Run("formatAgentModelAndEffort_cases", func(t *testing.T) {
		cases := []struct {
			model  string
			effort string
			want   string
		}{
			{"ag/gemini-4-hydrogen-high", "high", "hydrogen (hi)"},
			{"ag/gemini-4-hydrogen-high", "", "hydrogen (hi)"},
			{"Gemini 4 Neon (High)", "", "Neon (hi)"},
			{"Gemini 4 Hydrogen (XHigh)", "", "Hydrogen (xhi)"},
			{"deepseek-v4-pro", "medium", "deepseek-v4-pro (med)"},
			{"gpt-4.1", "", "gpt-4.1"},
			{"", "high", "(hi)"},
			{"", "", ""},
			{"gemini-4-pro-max", "", "pro (max)"},
			{"gemini-4-pro-low", "xhigh", "pro (xhi)"},
		}
		for _, tc := range cases {
			if got := formatAgentModelAndEffort(tc.model, tc.effort); got != tc.want {
				t.Errorf("formatAgentModelAndEffort(%q, %q) = %q, want %q", tc.model, tc.effort, got, tc.want)
			}
		}
	})

	t.Run("all_agent_rows_include_model_and_effort_without_duplication_or_mode_header", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		m := Model{
			opts:  TUIOptions{NoColor: true, Now: func() time.Time { return now }},
			width: 40, // innerW = 36
			snap: Snapshot{
				ProjectName:    "proj",
				Branch:         "main",
				DelegationMode: "full-delegation",
				Agents: AgentsSection{
					State: "working",
					Native: []AgentEntry{
						{Name: "sub-1", Role: "explore", Model: "Gemini 4 Neon (High)", Status: "running"},
						{Name: "sub-err", Role: "architect", Model: "Gemini 4 Hydrogen (XHigh)", Status: "failed"},
						{Name: "sub-done", Role: "planner", Model: "Gemini 4 Hydrogen (XHigh)", Status: "completed"},
					},
					External: []ExternalTaskEntry{
						{
							TaskID:       "ext-run",
							Role:         "implement",
							Provider:     "9router",
							Model:        "ag/gemini-4-hydrogen-high",
							Effort:       "high",
							Turns:        2,
							Status:       "running",
							CreatedAt:    now.Add(-20 * time.Second),
							SurfaceCount: 5,
						},
						{
							TaskID:   "ext-warn",
							Role:     "verifier",
							Provider: "9router",
							Model:    "ag/gemini-4-hydrogen-xhigh",
							Effort:   "xhigh",
							Turns:    4,
							Status:   "fallback_to_native",
						},
						{
							TaskID:      "ext-done-long",
							Role:        "review-resilience",
							Provider:    "9router",
							Model:       "ag/gemini-4-hydrogen-high",
							Effort:      "high",
							Turns:       6,
							DurationSec: 59,
							Status:      "completed",
						},
					},
				},
			},
		}

		m.showAllAgents = true
		sect40 := m.renderAgentsSection(40, 36)
		if strings.Contains(sect40, "full-delegation") || strings.Contains(sect40, "mode ") {
			t.Fatalf("AGENTS section must not render full-delegation header:\n%s", sect40)
		}
		for _, want := range []string{
			"● explore", "Neon (hi)",
			"● implement", "9router · hydrogen (hi) · 5 files",
			"! verifier", "9router · hydrogen (xhi) · fallba",
			"✗ architect", "Hydrogen (xhi)",
			"hydrogen (hi) · 59s",
			"✓ planner", "Hydrogen (xhi)",
		} {
			if !strings.Contains(sect40, want) {
				t.Fatalf("expected %q in width=40 AGENTS section:\n%s", want, sect40)
			}
		}
		// Never duplicate effort tags.
		for _, bad := range []string{"(hi) (hi)", "(xhi) (xhi)", "-high (hi)", "(High) (hi)", "(XHigh) (xhi)"} {
			if strings.Contains(sect40, bad) {
				t.Fatalf("found duplicated effort %q in:\n%s", bad, sect40)
			}
		}

		// Narrow width 28 (innerW=24) drops duration on long role to show modelEff cleanly.
		sect28 := m.renderAgentsSection(28, 24)
		if !strings.Contains(sect28, "hydrogen (hi)") {
			t.Fatalf("expected modelEff at width=28:\n%s", sect28)
		}

		// Wide width 60 (innerW=56) shows full cand1: modelEff · turns · dur and full detail line.
		sect60 := m.renderAgentsSection(60, 56)
		for _, want := range []string{
			"9router · hydrogen (xhi) · fallback_to_native",
			"hydrogen (hi) · 6t · 59s",
		} {
			if !strings.Contains(sect60, want) {
				t.Fatalf("expected %q at width=60:\n%s", want, sect60)
			}
		}
	})
}

func TestSidebarNativeAgentDisplayLabel(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	longPromptRole := "Inspect internal/hooks/pretool.go and verify consent gate edge cases in full detail"
	m := Model{
		opts:          TUIOptions{NoColor: true, Now: func() time.Time { return now }},
		width:         60,
		showAllAgents: true,
		snap: Snapshot{
			ProjectName: "proj",
			Branch:      "main",
			Agents: AgentsSection{
				State: "working",
				Native: []AgentEntry{
					{Name: "review-risk", Role: longPromptRole, Model: "pro", Status: "running"},
					{Name: "sub-verify", Role: "Independent Spec Verifier", Model: "pro", Status: "completed"},
					{Name: "review-readability", Role: "Check `tui.go` formatting", Model: "flash", Status: "failed"},
					{Name: "review-resilience", Role: "Done. Report findings", Model: "flash", Status: "completed"},
					{Name: "worker-1", Role: "", Model: "pro", Status: "completed"},
					{Name: "", Role: "", Model: "flash", Status: "completed"},
				},
			},
		},
	}

	sect := m.renderAgentsSection(60, 56)
	for _, want := range []string{
		"● review-risk",
		"✓ Independent Spec Verifier",
		"✗ review-readability",
		"✓ review-resilience",
		"✓ worker-1",
		"✓ agent",
	} {
		if !strings.Contains(sect, want) {
			t.Fatalf("expected %q in AGENTS section:\n%s", want, sect)
		}
	}
	for _, unwanted := range []string{
		"Inspect internal/hooks",
		"Check `tui.go`",
		"Done. Report",
	} {
		if strings.Contains(sect, unwanted) {
			t.Fatalf("raw prompt snippet %q should not be rendered when clean Name exists:\n%s", unwanted, sect)
		}
	}
}
