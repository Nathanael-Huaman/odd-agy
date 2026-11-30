package sidebar

import (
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
		Workspace: repo,
		HomeDir:   home,
		SessionID: sessionUUID,
		NoColor:   true,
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
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected expanded header %q in view:\n%s", want, view)
		}
	}
}

func TestSidebarNavigationCollapseRefreshQuitAndResize(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace: repo,
		HomeDir:   home,
		SessionID: sessionUUID,
		Interval:  50 * time.Millisecond, // should clamp to >= 250ms
		NoColor:   true,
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
		Workspace: repo,
		HomeDir:   home,
		SessionID: sessionUUID,
		NoColor:   true,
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
		Workspace: repo,
		HomeDir:   home,
		SessionID: sessionUUID,
		NoColor:   true,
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
		Workspace: repo,
		HomeDir:   home,
		SessionID: sessionUUID,
		NoColor:   true,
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
		Workspace: repo,
		HomeDir:   home,
		SessionID: sessionUUID,
		NoColor:   true,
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
	for i := 1; i <= 10; i++ {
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
					{TaskID: "ext-1", Role: "refuter", Provider: "codex", Turns: 4, Status: "completed"},
				},
			},
		},
	}

	view := m.View()

	// Running agent is shown first, before any finished rows.
	runningIdx := strings.Index(view, "explore · agy")
	if runningIdx < 0 {
		t.Fatalf("expected running agent row in view:\n%s", view)
	}
	if firstFinished := strings.Index(view, "○"); firstFinished < 0 || firstFinished < runningIdx {
		t.Fatalf("expected running agent before finished rows:\n%s", view)
	}

	// Finished agents are capped to maxRecentFinishedAgents, newest-first.
	if got := countOccurrences(view, "○"); got != maxRecentFinishedAgents {
		t.Fatalf("finished rows = %d, want %d:\n%s", got, maxRecentFinishedAgents, view)
	}
	for _, want := range []string{"agent-10", "agent-09", "refuter · codex"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected newest finished agent %q in view:\n%s", want, view)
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
	if want := "+8 completed · press a"; !strings.Contains(view, want) {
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
	if got := countOccurrences(view, "○"); got != 11 {
		t.Fatalf("expanded finished rows = %d, want 11:\n%s", got, view)
	}
	for _, want := range []string{"agent-01", "agent-05", "agent-10", "refuter · codex"} {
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
	if got := countOccurrences(view, "○"); got != maxRecentFinishedAgents {
		t.Fatalf("folded finished rows = %d, want %d:\n%s", got, maxRecentFinishedAgents, view)
	}
	if !strings.Contains(view, "+8 completed · press a") {
		t.Fatalf("expected capping hint to return after folding back:\n%s", view)
	}
}

func TestSidebarPinnedViewportScrollingAndAutoScroll(t *testing.T) {
	repo, home, sessionUUID := setupSidebarTestRepo(t)
	m := NewModel(TUIOptions{
		Workspace: repo,
		HomeDir:   home,
		SessionID: sessionUUID,
		NoColor:   true,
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
		Workspace: repo,
		HomeDir:   home,
		SessionID: sessionUUID,
		NoColor:   true,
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
		Workspace: repo,
		HomeDir:   home,
		SessionID: sessionUUID,
		NoColor:   true,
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
