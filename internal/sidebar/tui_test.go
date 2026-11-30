package sidebar

import (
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
		"gemini-4-neon-high",
		"claude-opus-5-5-high",
		"Build sidebar view",
		"odd-agy MCP",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in RenderOnce output:\n%s", want, out)
		}
	}

	if _, err := exec.LookPath("git"); err == nil {
		for _, want := range []string{"2 files", "app.go", "notes.txt", "+3 -1"} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected git change %q in RenderOnce output:\n%s", want, out)
			}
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
