package statusline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var ansiRegexp = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func stripANSI(s string) string {
	return ansiRegexp.ReplaceAllString(s, "")
}

func setupODDWorkspace(t *testing.T, delegationMode string, rddEnabled bool, activeProfile string) (root string, gitDir string) {
	t.Helper()
	root = t.TempDir()
	gitDir = filepath.Join(root, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oddDir := filepath.Join(root, ".agents", "odd")
	if err := os.MkdirAll(oddDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"schemaVersion":  1,
		"delegationMode": delegationMode,
		"rddEnabled":     rddEnabled,
		"installMode":    "local",
		"binaryCommand":  "odd-agy",
	}
	cfgBytes, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(oddDir, "config.json"), cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if activeProfile != "" {
		profs := map[string]any{
			"schemaVersion": 1,
			"activeProfile": activeProfile,
		}
		profsBytes, _ := json.Marshal(profs)
		if err := os.WriteFile(filepath.Join(oddDir, "profiles.json"), profsBytes, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root, gitDir
}

func writeTodos(t *testing.T, todoPath string, tasks []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(todoPath), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{
		"tasks":  tasks,
		"nextId": len(tasks) + 1,
	}
	b, _ := json.Marshal(payload)
	if err := os.WriteFile(todoPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeLineage(t *testing.T, gitDir, id string, data map[string]any) string {
	t.Helper()
	dir := filepath.Join(gitDir, "odd-agy", "rdd", "lineages")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, id+".json")
	b, _ := json.Marshal(data)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRenderODDWorkspaceFullAndColors(t *testing.T) {
	root, gitDir := setupODDWorkspace(t, "full-delegation", true, "agy-oauth")
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/feat/live-statusline\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTodos(t, filepath.Join(gitDir, "odd-agy", "todo.json"), []map[string]any{
		{"id": 1, "title": "Spike", "status": "done"},
		{"id": 2, "title": "Implement renderer", "status": "in_progress"},
		{"id": 3, "title": "Docs", "status": "pending"},
		{"id": 4, "title": "Old task", "status": "dropped"},
	})
	writeLineage(t, gitDir, "lin-1", map[string]any{
		"lineageId": "lin-1",
		"status":    "closed",
		"authority": "burned",
		"updatedAt": "2026-11-29T10:00:00Z",
	})

	stdin := `{"workspace":{"project_dir":` + mustJSON(t, root) + `},"cost":{"total_usd":0.42}}`
	outColored := Render([]byte(stdin), Options{NoColor: false})
	if !strings.Contains(outColored, "\x1b[") {
		t.Fatalf("expected ANSI color codes when NoColor=false, got %q", outColored)
	}
	plain := stripANSI(outColored)
	want := "ODD full-delegation · agy-oauth · ☑ 1/3 · RDD ✓ burned · ⎇ feat/live-statusline · $0.42"
	if plain != want {
		t.Fatalf("plain rendered = %q, want %q", plain, want)
	}

	outNoColor := Render([]byte(stdin), Options{NoColor: true})
	if strings.Contains(outNoColor, "\x1b[") {
		t.Fatalf("expected zero ANSI codes when NoColor=true, got %q", outNoColor)
	}
	if outNoColor != want {
		t.Fatalf("NoColor rendered = %q, want %q", outNoColor, want)
	}
}

func TestRenderCostPrecisionAndSubdirectoryFallback(t *testing.T) {
	root, _ := setupODDWorkspace(t, "organic", false, "")
	sub := filepath.Join(root, "internal", "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	// Todo stored in .agents/odd/.state/todo.json fallback (and all done -> green).
	writeTodos(t, filepath.Join(root, ".agents", "odd", ".state", "todo.json"), []map[string]any{
		{"id": 1, "title": "Done 1", "status": "done"},
		{"id": 2, "title": "Done 2", "status": "done"},
	})

	stdin := `{"cwd":` + mustJSON(t, sub) + `,"cost":{"total_usd":0.0045}}`
	out := Render([]byte(stdin), Options{NoColor: true})
	want := "ODD organic · ☑ 2/2 · RDD off · ⎇ main · $0.0045"
	if out != want {
		t.Fatalf("rendered = %q, want %q", out, want)
	}

	// Zero cost should omit cost segment.
	stdinZero := `{"cwd":` + mustJSON(t, sub) + `,"cost":{"total_usd":0}}`
	outZero := Render([]byte(stdinZero), Options{NoColor: true})
	wantZero := "ODD organic · ☑ 2/2 · RDD off · ⎇ main"
	if outZero != wantZero {
		t.Fatalf("rendered zero cost = %q, want %q", outZero, wantZero)
	}
}

func TestRenderRDDStatesAndNewestLineageSelection(t *testing.T) {
	cases := []struct {
		name      string
		lineage   map[string]any
		rddOn     bool
		wantLabel string
		wantColor string // ANSI prefix expected
	}{
		{
			name:      "burned",
			lineage:   map[string]any{"status": "closed", "authority": "burned", "updatedAt": "2026-11-29T12:00:00Z"},
			wantLabel: "RDD ✓ burned",
			wantColor: "\x1b[32m",
		},
		{
			name:      "pending_ack",
			lineage:   map[string]any{"status": "approved_pending_ack", "updatedAt": "2026-11-29T12:00:00Z"},
			wantLabel: "RDD ! ack",
			wantColor: "\x1b[33m",
		},
		{
			name:      "consent_required",
			lineage:   map[string]any{"status": "consent_required", "updatedAt": "2026-11-29T12:00:00Z"},
			wantLabel: "RDD ? consent",
			wantColor: "\x1b[33m",
		},
		{
			name:      "collecting_lenses",
			lineage:   map[string]any{"status": "collecting_lenses", "updatedAt": "2026-11-29T12:00:00Z"},
			wantLabel: "RDD … reviewing",
			wantColor: "\x1b[33m",
		},
		{
			name:      "refuting",
			lineage:   map[string]any{"status": "refuting", "updatedAt": "2026-11-29T12:00:00Z"},
			wantLabel: "RDD … reviewing",
			wantColor: "\x1b[33m",
		},
		{
			name:      "blocked_status",
			lineage:   map[string]any{"status": "blocked", "updatedAt": "2026-11-29T12:00:00Z"},
			wantLabel: "RDD ✗ blocked",
			wantColor: "\x1b[31m",
		},
		{
			name:      "blocked_by_findings",
			lineage:   map[string]any{"status": "correction_required", "blockers": []map[string]any{{"id": "F1"}}, "updatedAt": "2026-11-29T12:00:00Z"},
			wantLabel: "RDD ✗ blocked",
			wantColor: "\x1b[31m",
		},
		{
			name:      "declined",
			lineage:   map[string]any{"status": "declined", "updatedAt": "2026-11-29T12:00:00Z"},
			wantLabel: "RDD ✗ declined",
			wantColor: "\x1b[31m",
		},
		{
			name:      "abandoned",
			lineage:   map[string]any{"status": "abandoned", "updatedAt": "2026-11-29T12:00:00Z"},
			wantLabel: "RDD ✗ abandoned",
			wantColor: "\x1b[31m",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, gitDir := setupODDWorkspace(t, "full-delegation", tc.rddOn, "")
			// Older lineage that must NOT be selected.
			writeLineage(t, gitDir, "lin-old", map[string]any{
				"lineageId": "lin-old",
				"status":    "closed",
				"authority": "burned",
				"updatedAt": "2026-11-28T00:00:00Z",
			})
			tc.lineage["lineageId"] = "lin-new"
			writeLineage(t, gitDir, "lin-new", tc.lineage)

			out := Render([]byte(`{"cwd":`+mustJSON(t, root)+`}`), Options{NoColor: false})
			if !strings.Contains(stripANSI(out), tc.wantLabel) {
				t.Fatalf("got %q, want label %q", stripANSI(out), tc.wantLabel)
			}
			if !strings.Contains(out, tc.wantColor+tc.wantLabel) {
				t.Fatalf("got %q, want color %q on %q", out, tc.wantColor, tc.wantLabel)
			}
		})
	}

	t.Run("no_lineages_rdd_on_and_off", func(t *testing.T) {
		rootOn, _ := setupODDWorkspace(t, "full-delegation", true, "")
		outOn := Render([]byte(`{"cwd":`+mustJSON(t, rootOn)+`}`), Options{NoColor: true})
		if !strings.Contains(outOn, "RDD on") {
			t.Fatalf("expected RDD on, got %q", outOn)
		}

		rootOff, _ := setupODDWorkspace(t, "full-delegation", false, "")
		outOff := Render([]byte(`{"cwd":`+mustJSON(t, rootOff)+`}`), Options{NoColor: true})
		if !strings.Contains(outOff, "RDD off") {
			t.Fatalf("expected RDD off, got %q", outOff)
		}
	})

	t.Run("modtime_fallback_when_updatedAt_missing", func(t *testing.T) {
		root, gitDir := setupODDWorkspace(t, "full-delegation", true, "")
		pOld := writeLineage(t, gitDir, "a-old", map[string]any{"status": "consent_required"})
		pNew := writeLineage(t, gitDir, "b-new", map[string]any{"status": "closed", "authority": "burned"})
		t1 := time.Now().Add(-2 * time.Hour)
		t2 := time.Now().Add(-1 * time.Minute)
		_ = os.Chtimes(pOld, t1, t1)
		_ = os.Chtimes(pNew, t2, t2)

		out := Render([]byte(`{"cwd":`+mustJSON(t, root)+`}`), Options{NoColor: true})
		if !strings.Contains(out, "RDD ✓ burned") {
			t.Fatalf("expected newer ModTime lineage to win, got %q", out)
		}
	})
}

func TestRenderNonODDWorkspace(t *testing.T) {
	t.Run("branch_and_model_display_name", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/topic/x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		stdin := `{"cwd":` + mustJSON(t, dir) + `,"model":{"id":"claude-sonnet-4-6","display_name":"Claude Sonnet 4.6"}}`
		out := Render([]byte(stdin), Options{NoColor: true})
		if out != "⎇ topic/x · Claude Sonnet 4.6" {
			t.Fatalf("got %q", out)
		}
	})

	t.Run("model_id_fallback_without_git", func(t *testing.T) {
		dir := t.TempDir()
		stdin := `{"cwd":` + mustJSON(t, dir) + `,"model":{"id":"gemini-3.8-flash"}}`
		out := Render([]byte(stdin), Options{NoColor: true})
		if out != "gemini-3.8-flash" {
			t.Fatalf("got %q", out)
		}
	})

	t.Run("empty_without_git_or_model", func(t *testing.T) {
		dir := t.TempDir()
		out := Render([]byte(`{"cwd":`+mustJSON(t, dir)+`}`), Options{NoColor: true})
		if out != "" {
			t.Fatalf("expected empty string, got %q", out)
		}
	})
}

func TestGitWorktreeAndDetachedHead(t *testing.T) {
	t.Run("git_file_relative_gitdir_and_detached_sha", func(t *testing.T) {
		base := t.TempDir()
		realGit := filepath.Join(base, "repo", ".git", "worktrees", "wt1")
		wtDir := filepath.Join(base, "wt1")
		if err := os.MkdirAll(realGit, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(wtDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Relative gitdir pointing to ../repo/.git/worktrees/wt1
		if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: ../repo/.git/worktrees/wt1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realGit, "HEAD"), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		out := Render([]byte(`{"cwd":`+mustJSON(t, wtDir)+`}`), Options{NoColor: true})
		if out != "⎇ 0123456" {
			t.Fatalf("got %q, want %q", out, "⎇ 0123456")
		}
	})

	t.Run("symbolic_non_heads_ref", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/tags/v1.2.3\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out := Render([]byte(`{"cwd":`+mustJSON(t, dir)+`}`), Options{NoColor: true})
		if out != "⎇ refs/tags/v1.2.3" {
			t.Fatalf("got %q", out)
		}
	})
}

func TestDegradesGracefullyOnCorruptInputs(t *testing.T) {
	root, gitDir := setupODDWorkspace(t, "full-delegation", true, "agy-oauth")
	// Corrupt config.json, profiles.json, todo.json, and a corrupt lineage alongside a valid one.
	if err := os.WriteFile(filepath.Join(root, ".agents", "odd", "config.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agents", "odd", "profiles.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(gitDir, "odd-agy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "odd-agy", "todo.json"), []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLineage(t, gitDir, "bad", map[string]any{})
	if err := os.WriteFile(filepath.Join(gitDir, "odd-agy", "rdd", "lineages", "bad.json"), []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Malformed stdin JSON with FallbackCWD must still render safely without panicking.
	out := Render([]byte("{malformed json"), Options{FallbackCWD: root, NoColor: true})
	if !strings.Contains(out, "⎇ main") {
		t.Fatalf("expected graceful fallback rendering with branch, got %q", out)
	}

	// Empty stdin with nonexistent dir returns empty without panic.
	outEmpty := Render(nil, Options{FallbackCWD: filepath.Join(t.TempDir(), "does-not-exist"), NoColor: true})
	if outEmpty != "" {
		t.Fatalf("expected empty output for nonexistent empty workspace, got %q", outEmpty)
	}
}

func TestSanitizesControlAndANSIEscapeSequences(t *testing.T) {
	root, gitDir := setupODDWorkspace(t, "full-delegation", true, "prof\x1b[31mX\x1b[0m\x07\n")
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/feat\x1b]0;pwn\x07/branch\x1b[2J\x7f\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTodos(t, filepath.Join(gitDir, "odd-agy", "todo.json"), []map[string]any{
		{"id": 1, "title": "Fix\x1b[31m bug\x07\nnow", "status": "in_progress"},
	})

	stdin := mustJSON(t, map[string]any{
		"cwd": root,
		"model": map[string]any{
			"display_name": "M\x1b[33m1",
		},
		"conversation_title": "Chat\x1b[1mTitle\r\n",
	})
	out := Render([]byte(stdin), Options{NoColor: true})
	if strings.ContainsRune(out, '\x1b') || strings.ContainsRune(out, '\x07') || strings.ContainsRune(out, '\n') || strings.ContainsRune(out, '\x7f') {
		t.Fatalf("control/escape chars leaked in statusline: %q", out)
	}
	if !strings.Contains(out, "profX") || !strings.Contains(out, "⎇ feat/branch") {
		t.Fatalf("unexpected sanitized output: %q", out)
	}

	// Non-ODD workspace model sanitization.
	nonODD := t.TempDir()
	nonODDStdin := mustJSON(t, map[string]any{
		"cwd": nonODD,
		"model": map[string]any{
			"display_name": "Model\x1b[31mEvil\x07\n",
		},
	})
	nonODDOut := Render([]byte(nonODDStdin), Options{NoColor: true})
	if nonODDOut != "ModelEvil" {
		t.Fatalf("non-ODD sanitized model = %q, want %q", nonODDOut, "ModelEvil")
	}

	title := RenderTitle([]byte(stdin), Options{NoColor: false})
	if strings.ContainsRune(title, '\x1b') || strings.ContainsRune(title, '\x07') || strings.ContainsRune(title, '\n') {
		t.Fatalf("control/escape chars leaked in title: %q", title)
	}
	if !strings.Contains(title, "Fix bugnow") {
		t.Fatalf("expected sanitized active task title, got %q", title)
	}
}

func TestTaskColorsRedYellowGreen(t *testing.T) {
	// Blocked -> red
	rootBlocked, gitBlocked := setupODDWorkspace(t, "full-delegation", true, "")
	writeTodos(t, filepath.Join(gitBlocked, "odd-agy", "todo.json"), []map[string]any{
		{"id": 1, "title": "Done", "status": "done"},
		{"id": 2, "title": "Stuck", "status": "blocked"},
	})
	outBlocked := Render([]byte(`{"cwd":`+mustJSON(t, rootBlocked)+`}`), Options{NoColor: false})
	if !strings.Contains(outBlocked, "\x1b[31m☑ 1/2\x1b[0m") {
		t.Fatalf("expected red blocked task segment, got %q", outBlocked)
	}

	// All done -> green
	rootDone, gitDone := setupODDWorkspace(t, "full-delegation", true, "")
	writeTodos(t, filepath.Join(gitDone, "odd-agy", "todo.json"), []map[string]any{
		{"id": 1, "title": "Done", "status": "done"},
	})
	outDone := Render([]byte(`{"cwd":`+mustJSON(t, rootDone)+`}`), Options{NoColor: false})
	if !strings.Contains(outDone, "\x1b[32m☑ 1/1\x1b[0m") {
		t.Fatalf("expected green all-done task segment, got %q", outDone)
	}

	// Pending/in_progress -> yellow
	rootPend, gitPend := setupODDWorkspace(t, "full-delegation", true, "")
	writeTodos(t, filepath.Join(gitPend, "odd-agy", "todo.json"), []map[string]any{
		{"id": 1, "title": "Doing", "status": "in_progress"},
	})
	outPend := Render([]byte(`{"cwd":`+mustJSON(t, rootPend)+`}`), Options{NoColor: false})
	if !strings.Contains(outPend, "\x1b[33m☑ 0/1\x1b[0m") {
		t.Fatalf("expected yellow in-progress task segment, got %q", outPend)
	}
}

func TestANSIAwareTruncation(t *testing.T) {
	root, _ := setupODDWorkspace(t, "full-delegation", true, "agy-oauth")
	stdin := `{"cwd":` + mustJSON(t, root) + `,"terminal_width":24,"cost":{"total_usd":1.23}}`

	out := Render([]byte(stdin), Options{NoColor: false})
	plain := stripANSI(out)
	if got := utf8.RuneCountInString(plain); got > 24 {
		t.Fatalf("visible rune count = %d > 24 (%q)", got, plain)
	}
	if !strings.HasSuffix(plain, "…") {
		t.Fatalf("expected trailing ellipsis in %q", plain)
	}
	if !strings.HasSuffix(out, "\x1b[0m") {
		t.Fatalf("expected trailing ANSI reset \\x1b[0m in %q", out)
	}

	// Also verify width=1 edge case.
	stdin1 := `{"cwd":` + mustJSON(t, root) + `,"terminal_width":1}`
	out1 := Render([]byte(stdin1), Options{NoColor: false})
	if stripANSI(out1) != "…" {
		t.Fatalf("width=1 plain = %q, want %q", stripANSI(out1), "…")
	}
}

func TestRenderTitlePriorityPlainTextAnd80RuneLimit(t *testing.T) {
	root, gitDir := setupODDWorkspace(t, "full-delegation", true, "agy-oauth")
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/feat/title\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	project := filepath.Base(root)

	// 1. Active in_progress task takes priority over conversation_title and branch.
	writeTodos(t, filepath.Join(gitDir, "odd-agy", "todo.json"), []map[string]any{
		{"id": 1, "title": "Done task", "status": "done"},
		{"id": 2, "title": "Active task", "status": "in_progress"},
	})
	stdin := `{"cwd":` + mustJSON(t, root) + `,"conversation_title":"Conv Title"}`
	got := RenderTitle([]byte(stdin), Options{NoColor: false})
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("RenderTitle must never emit ANSI codes: %q", got)
	}
	if got != project+" · Active task" {
		t.Fatalf("got %q, want %q", got, project+" · Active task")
	}

	// 2. Without active task, conversation_title takes priority over branch.
	writeTodos(t, filepath.Join(gitDir, "odd-agy", "todo.json"), []map[string]any{
		{"id": 1, "title": "Done task", "status": "done"},
	})
	got = RenderTitle([]byte(stdin), Options{NoColor: false})
	if got != project+" · Conv Title" {
		t.Fatalf("got %q, want %q", got, project+" · Conv Title")
	}

	// 3. Without active task or conversation_title, branch is used.
	got = RenderTitle([]byte(`{"cwd":`+mustJSON(t, root)+`}`), Options{NoColor: false})
	if got != project+" · feat/title" {
		t.Fatalf("got %q, want %q", got, project+" · feat/title")
	}

	// 4. Without git/branch, just project name.
	plainDir := t.TempDir()
	got = RenderTitle([]byte(`{"cwd":`+mustJSON(t, plainDir)+`}`), Options{NoColor: false})
	if got != filepath.Base(plainDir) {
		t.Fatalf("got %q, want %q", got, filepath.Base(plainDir))
	}

	// 5. Truncated cleanly to <= 80 runes.
	longTitle := strings.Repeat("x", 120)
	gotLong := RenderTitle([]byte(`{"cwd":`+mustJSON(t, root)+`,"conversation_title":`+mustJSON(t, longTitle)+`}`), Options{})
	if utf8.RuneCountInString(gotLong) > 80 {
		t.Fatalf("title rune length = %d > 80: %q", utf8.RuneCountInString(gotLong), gotLong)
	}
	if !strings.HasSuffix(gotLong, "…") {
		t.Fatalf("expected truncated title to end with …, got %q", gotLong)
	}
}

func TestNeverLeaksSecretsOrUnknownPayloadFields(t *testing.T) {
	root, _ := setupODDWorkspace(t, "full-delegation", true, "agy-oauth")
	stdin := `{
		"cwd": ` + mustJSON(t, root) + `,
		"email": "secret-user@example.com",
		"transcript_path": "/secret/path/transcript.jsonl",
		"conversation_title": "Normal Chat"
	}`
	out := Render([]byte(stdin), Options{NoColor: false})
	title := RenderTitle([]byte(stdin), Options{})
	for _, needle := range []string{"secret-user@example.com", "transcript.jsonl", "/secret/path"} {
		if strings.Contains(out, needle) || strings.Contains(title, needle) {
			t.Fatalf("leaked secret field %q in out=%q title=%q", needle, out, title)
		}
	}
}

func TestPerformanceUnder50ms(t *testing.T) {
	root, gitDir := setupODDWorkspace(t, "full-delegation", true, "agy-oauth")
	writeTodos(t, filepath.Join(gitDir, "odd-agy", "todo.json"), []map[string]any{
		{"id": 1, "title": "Task 1", "status": "done"},
		{"id": 2, "title": "Task 2", "status": "in_progress"},
	})
	writeLineage(t, gitDir, "lin-1", map[string]any{
		"lineageId": "lin-1",
		"status":    "approved_pending_ack",
		"updatedAt": "2026-11-29T12:00:00Z",
	})
	stdin := []byte(`{"cwd":` + mustJSON(t, root) + `,"cost":{"total_usd":0.15}}`)

	start := time.Now()
	for i := 0; i < 20; i++ {
		_ = Render(stdin, Options{})
	}
	avg := time.Since(start) / 20
	if avg >= 50*time.Millisecond {
		t.Fatalf("average render took %v, expected < 50ms", avg)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
