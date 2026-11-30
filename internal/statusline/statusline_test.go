package statusline

import (
	"encoding/json"
	"math"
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

func TestNormalizeModelKey(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"  Gemini 4 Neon (High) ", "gemini 4 neon"},
		{"Claude Opus 4.6 (xhigh)", "claude opus 4.6"},
		{"Claude Sonnet 4.6 (Medium) (Max)", "claude sonnet 4.6"},
		{"  GPT-4o   (LOW) ", "gpt-4o"},
		{"anthropic/claude-sonnet-4-6", "anthropic/claude-sonnet-4-6"},
	}
	for _, tc := range cases {
		if got := NormalizeModelKey(tc.raw); got != tc.want {
			t.Errorf("NormalizeModelKey(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestContextWindowPercentageAndColors(t *testing.T) {
	t.Run("explicit_used_percentage_color_thresholds", func(t *testing.T) {
		root, _ := setupODDWorkspace(t, "full-delegation", true, "")
		cases := []struct {
			name      string
			pct       float64
			wantLabel string
			wantColor string
		}{
			{"green_low", 42.4, "ctx 42%", ansiGreen},
			{"green_zero_with_size", 0, "ctx 0%", ansiGreen},
			{"yellow_65", 65.0, "ctx 65%", ansiYellow},
			{"yellow_84", 84.4, "ctx 84%", ansiYellow},
			{"red_round_85", 84.6, "ctx 85%", ansiRed},
			{"red_clamp_100", 125.0, "ctx 100%", ansiRed},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stdin := mustJSON(t, map[string]any{
					"cwd": root,
					"context_window": map[string]any{
						"context_window_size": 200000,
						"used_percentage":     tc.pct,
					},
				})
				out := Render([]byte(stdin), Options{NoColor: false, PricingHomeDir: t.TempDir()})
				wantColored := tc.wantColor + tc.wantLabel + ansiReset
				if !strings.Contains(out, wantColored) {
					t.Fatalf("got %q, want colored %q", out, wantColored)
				}
			})
		}
	})

	t.Run("zero_used_percentage_on_empty_context_window_is_omitted", func(t *testing.T) {
		root, _ := setupODDWorkspace(t, "full-delegation", true, "")
		stdin := mustJSON(t, map[string]any{
			"cwd": root,
			"context_window": map[string]any{
				"used_percentage": 0,
			},
		})
		out := Render([]byte(stdin), Options{NoColor: true, PricingHomeDir: t.TempDir()})
		if strings.Contains(out, "ctx") {
			t.Fatalf("expected no ctx segment for empty context_window, got %q", out)
		}
	})

	t.Run("computed_from_current_usage_and_total_fallback", func(t *testing.T) {
		nonODD := t.TempDir()
		// current_usage: (50k + 10k + 10k) / 100k = 70% -> yellow
		stdinCur := mustJSON(t, map[string]any{
			"cwd": nonODD,
			"model": map[string]any{
				"display_name": "Gemini 4 Neon (High)",
			},
			"context_window": map[string]any{
				"context_window_size": 100000,
				"current_usage": map[string]any{
					"input_tokens":                 50000,
					"output_tokens":                20000,
					"cache_creation_input_tokens":  10000,
					"cache_read_input_tokens":      10000,
				},
			},
		})
		outCur := Render([]byte(stdinCur), Options{NoColor: false, PricingHomeDir: t.TempDir()})
		if !strings.Contains(outCur, ansiYellow+"ctx 70%"+ansiReset) {
			t.Fatalf("expected yellow ctx 70%% in %q", outCur)
		}
		if !strings.Contains(stripANSI(outCur), "Gemini 4 Neon (High) · ctx 70%") {
			t.Fatalf("expected ctx after model in non-ODD: %q", stripANSI(outCur))
		}

		// Fallback to total_input_tokens + total_output_tokens when current_usage is nil.
		stdinTot := mustJSON(t, map[string]any{
			"cwd": nonODD,
			"context_window": map[string]any{
				"context_window_size": 100000,
				"total_input_tokens":  80000,
				"total_output_tokens": 10000,
			},
		})
		outTot := Render([]byte(stdinTot), Options{NoColor: false, PricingHomeDir: t.TempDir()})
		if !strings.Contains(outTot, ansiRed+"ctx 90%"+ansiReset) {
			t.Fatalf("expected red ctx 90%% in %q", outTot)
		}
	})

	t.Run("segment_order_in_odd_and_non_odd", func(t *testing.T) {
		root, _ := setupODDWorkspace(t, "organic", false, "")
		stdinODD := mustJSON(t, map[string]any{
			"cwd": root,
			"context_window": map[string]any{
				"context_window_size": 200000,
				"used_percentage":     50,
			},
			"cost": map[string]any{
				"total_usd": 0.42,
			},
		})
		outODD := Render([]byte(stdinODD), Options{NoColor: true, PricingHomeDir: t.TempDir()})
		wantODD := "ODD organic · RDD off · ⎇ main · ctx 50% · $0.42"
		if outODD != wantODD {
			t.Fatalf("ODD order = %q, want %q", outODD, wantODD)
		}

		nonODD := t.TempDir()
		if err := os.MkdirAll(filepath.Join(nonODD, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nonODD, ".git", "HEAD"), []byte("ref: refs/heads/feat/x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		stdinNonODD := mustJSON(t, map[string]any{
			"cwd": nonODD,
			"model": map[string]any{
				"display_name": "Gemini 4 Neon (High)",
			},
			"context_window": map[string]any{
				"context_window_size": 200000,
				"total_input_tokens":  100000,
				"total_output_tokens": 10000,
				"used_percentage":     55,
			},
		})
		outNonODD := Render([]byte(stdinNonODD), Options{NoColor: true, PricingHomeDir: t.TempDir()})
		wantNonODD := "⎇ feat/x · Gemini 4 Neon (High) · ctx 55% · ~$0.45"
		if outNonODD != wantNonODD {
			t.Fatalf("non-ODD order = %q, want %q", outNonODD, wantNonODD)
		}
	})
}

func TestCostAuthoritativeEstimatedAndTokenFallback(t *testing.T) {
	home := t.TempDir()
	root, _ := setupODDWorkspace(t, "organic", false, "")

	// Authoritative cost with estimated=true -> ~$0.42
	stdinEst := mustJSON(t, map[string]any{
		"cwd": root,
		"cost": map[string]any{
			"total_usd": 0.42,
			"estimated": true,
		},
	})
	if got := Render([]byte(stdinEst), Options{NoColor: true, PricingHomeDir: home}); !strings.HasSuffix(got, "· ~$0.42") {
		t.Fatalf("estimated cost = %q, want suffix ~$0.42", got)
	}

	// Sub-cent estimated cost -> ~$0.0090
	stdinSubCent := mustJSON(t, map[string]any{
		"cwd": root,
		"model": map[string]any{
			"id":           "opaque-internal-id",
			"display_name": "Gemini 4 Neon (High)",
		},
		"context_window": map[string]any{
			"context_window_size": 200000,
			"total_input_tokens":  2000,
			"total_output_tokens": 200,
			"used_percentage":     1,
		},
	})
	// 2000 * 3.00 / 1M + 200 * 15.00 / 1M = 0.0060 + 0.0030 = 0.0090
	if got := Render([]byte(stdinSubCent), Options{NoColor: true, PricingHomeDir: home}); !strings.HasSuffix(got, "· ctx 1% · ~$0.0090") {
		t.Fatalf("ODD Ultra sub-cent estimated cost = %q, want suffix '· ctx 1%% · ~$0.0090'", got)
	}

	// Negative cost is ignored and does not emit negative USD.
	stdinNeg := mustJSON(t, map[string]any{
		"cwd": root,
		"cost": map[string]any{
			"total_usd": -2.50,
		},
	})
	if got := Render([]byte(stdinNeg), Options{NoColor: true, PricingHomeDir: home}); strings.Contains(got, "$") {
		t.Fatalf("negative cost should be ignored, got %q", got)
	}

	// NaN / Inf CostInfo and NaN UsedPercentage are safely ignored.
	if _, _, ok := EstimateCostUSD(Payload{Cost: &CostInfo{TotalUSD: math.NaN()}}, home); ok {
		t.Fatalf("NaN TotalUSD should return ok=false")
	}
	if _, _, ok := EstimateCostUSD(Payload{Cost: &CostInfo{TotalUSD: math.Inf(1)}}, home); ok {
		t.Fatalf("Inf TotalUSD should return ok=false")
	}
	if isValidTariff(ModelTariff{InputPer1M: math.NaN(), OutputPer1M: 1}) {
		t.Fatalf("NaN tariff must be rejected")
	}
	if isValidTariff(ModelTariff{InputPer1M: 1, OutputPer1M: math.Inf(1)}) {
		t.Fatalf("Inf tariff must be rejected")
	}
	nanVal := math.NaN()
	if seg := formatContextSegment(&ContextWindowInfo{UsedPercentage: &nanVal}, true); seg != "" {
		t.Fatalf("NaN UsedPercentage with zero context_window_size must return empty, got %q", seg)
	}

	// No double counting: total_input_tokens + total_output_tokens take precedence over current_usage.
	pDouble := Payload{
		Model: &ModelInfo{ID: "claude-sonnet-4-6", DisplayName: "Claude Sonnet 4.6"},
		ContextWindow: &ContextWindowInfo{
			TotalInputTokens:  1_000_000,
			TotalOutputTokens: 100_000,
			CurrentUsage: &TokenUsageInfo{
				InputTokens:              500_000,
				OutputTokens:             50_000,
				CacheCreationInputTokens: 200_000,
				CacheReadInputTokens:     300_000,
			},
		},
	}
	usd, est, ok := EstimateCostUSD(pDouble, home)
	// claude-sonnet-4: $3/1M in + $15/1M out => $3.00 + $1.50 = $4.50 (not double counted)
	if !ok || !est || usd < 4.499 || usd > 4.501 {
		t.Fatalf("EstimateCostUSD double-count check = (%v, %v, %v), want (~4.5, true, true)", usd, est, ok)
	}

	// Fallback to current_usage when total_input_tokens == 0 && total_output_tokens == 0.
	pCurOnly := Payload{
		Model: &ModelInfo{ID: "claude-sonnet-4"},
		ContextWindow: &ContextWindowInfo{
			CurrentUsage: &TokenUsageInfo{
				InputTokens:              1_000_000, // $3.00
				OutputTokens:             100_000,   // $1.50
				CacheReadInputTokens:     1_000_000, // $0.30 (CacheReadPer1M)
				CacheCreationInputTokens: 1_000_000, // $3.75 (CacheWritePer1M)
			},
		},
	}
	usdCur, estCur, okCur := EstimateCostUSD(pCurOnly, home)
	if !okCur || !estCur || usdCur < 8.549 || usdCur > 8.551 {
		t.Fatalf("EstimateCostUSD current_usage fallback = (%v, %v, %v), want (~8.55, true, true)", usdCur, estCur, okCur)
	}

	// Provider prefix and date suffix fallback.
	pPrefixed := Payload{
		Model: &ModelInfo{ID: "anthropic/claude-sonnet-4-20250514"},
		ContextWindow: &ContextWindowInfo{
			TotalInputTokens:  1_000_000,
			TotalOutputTokens: 0,
		},
	}
	usdPre, estPre, okPre := EstimateCostUSD(pPrefixed, home)
	if !okPre || !estPre || usdPre < 2.999 || usdPre > 3.001 {
		t.Fatalf("EstimateCostUSD prefix fallback = (%v, %v, %v), want (~3.0, true, true)", usdPre, estPre, okPre)
	}
}

func TestPricesFileOverridesAliasesCyclesSymlinksAndCorrupt(t *testing.T) {
	t.Run("prices_file_path_and_builtin_validity", func(t *testing.T) {
		home := filepath.Join(string(filepath.Separator), "tmp", "user-home")
		want := filepath.Join(home, ".gemini", "antigravity-cli", "odd-agy-prices.json")
		if got := PricesFilePath(home); got != want {
			t.Fatalf("PricesFilePath(%q) = %q, want %q", home, got, want)
		}

		def := DefaultPricesConfig()
		if def.SchemaVersion != 1 {
			t.Fatalf("SchemaVersion = %d, want 1", def.SchemaVersion)
		}
		if len(def.Catalog) == 0 || len(def.Aliases) == 0 {
			t.Fatalf("expected non-empty default Catalog and Aliases")
		}
		for k, tr := range def.Catalog {
			if !isValidTariff(tr) {
				t.Fatalf("invalid built-in tariff %q: %+v", k, tr)
			}
		}
	})

	t.Run("custom_prices_catalog_and_alias_cycle_safety", func(t *testing.T) {
		home := t.TempDir()
		pPath := PricesFilePath(home)
		if err := os.MkdirAll(filepath.Dir(pPath), 0o755); err != nil {
			t.Fatal(err)
		}
		pf := PricesFile{
			SchemaVersion: 1,
			Aliases: map[string]string{
				"cycle-a":      "cycle-b",
				"cycle-b":      "cycle-a",
				"custom-alias": "custom-model",
				"hop-1":        "hop-2",
				"hop-2":        "custom-model",
			},
			Prices: map[string]ModelTariff{
				"custom-model":  {InputPer1M: 10.0, OutputPer1M: 20.0},
				"gemini-4-neon": {InputPer1M: 99.0, OutputPer1M: 99.0},
				"bad-neg":       {InputPer1M: -5.0, OutputPer1M: 1.0},
			},
			Catalog: map[string]ModelTariff{
				"catalog-only": {InputPer1M: 2.0, OutputPer1M: 4.0},
			},
		}
		b, _ := json.Marshal(pf)
		if err := os.WriteFile(pPath, b, 0o600); err != nil {
			t.Fatal(err)
		}

		// Alias cycle must terminate cleanly with ok=false.
		if _, _, ok := EstimateCostUSD(Payload{
			Model:         &ModelInfo{ID: "cycle-a"},
			ContextWindow: &ContextWindowInfo{TotalInputTokens: 1_000_000},
		}, home); ok {
			t.Fatalf("expected alias cycle to return ok=false")
		}

		// Multi-hop alias -> custom prices override.
		usd, est, ok := EstimateCostUSD(Payload{
			Model:         &ModelInfo{ID: "hop-1"},
			ContextWindow: &ContextWindowInfo{TotalInputTokens: 1_000_000, TotalOutputTokens: 500_000},
		}, home)
		if !ok || !est || usd < 19.999 || usd > 20.001 {
			t.Fatalf("multi-hop custom override = (%v, %v, %v), want (~20.0, true, true)", usd, est, ok)
		}

		// Custom prices overrides built-in catalog via built-in alias.
		usdOv, _, okOv := EstimateCostUSD(Payload{
			Model:         &ModelInfo{DisplayName: "Gemini 4 Neon (High)"},
			ContextWindow: &ContextWindowInfo{TotalInputTokens: 1_000_000},
		}, home)
		if !okOv || usdOv < 98.999 || usdOv > 99.001 {
			t.Fatalf("custom prices override of builtin = (%v, %v), want (~99.0, true)", usdOv, okOv)
		}

		// Catalog entry used when not in Prices.
		usdCat, _, okCat := EstimateCostUSD(Payload{
			Model:         &ModelInfo{ID: "catalog-only"},
			ContextWindow: &ContextWindowInfo{TotalInputTokens: 1_000_000},
		}, home)
		if !okCat || usdCat < 1.999 || usdCat > 2.001 {
			t.Fatalf("custom catalog = (%v, %v), want (~2.0, true)", usdCat, okCat)
		}

		// Negative tariff rejected.
		if _, _, okNeg := EstimateCostUSD(Payload{
			Model:         &ModelInfo{ID: "bad-neg"},
			ContextWindow: &ContextWindowInfo{TotalInputTokens: 1_000_000},
		}, home); okNeg {
			t.Fatalf("expected negative tariff to be rejected")
		}
	})

	t.Run("symlink_rejected_and_corrupt_json_falls_back_to_builtin", func(t *testing.T) {
		// Symlinked prices file must be ignored, falling back to built-in tariffs.
		homeSym := t.TempDir()
		pPath := PricesFilePath(homeSym)
		if err := os.MkdirAll(filepath.Dir(pPath), 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(homeSym, "target.json")
		targetBytes, _ := json.Marshal(PricesFile{
			SchemaVersion: 1,
			Prices:        map[string]ModelTariff{"gemini-2.5-pro": {InputPer1M: 999.0, OutputPer1M: 999.0}},
		})
		if err := os.WriteFile(target, targetBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, pPath); err == nil {
			usd, _, ok := EstimateCostUSD(Payload{
				Model:         &ModelInfo{ID: "gemini-2.5-pro"},
				ContextWindow: &ContextWindowInfo{TotalInputTokens: 1_000_000},
			}, homeSym)
			if !ok || usd < 1.249 || usd > 1.251 {
				t.Fatalf("symlinked prices file must be skipped in favor of built-in 1.25, got (%v, %v)", usd, ok)
			}
		}

		// Symlinked parent directory (.gemini/antigravity-cli) must also be skipped.
		homeDirSym := t.TempDir()
		realDir := filepath.Join(homeDirSym, "real-ag")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realDir, "odd-agy-prices.json"), targetBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(homeDirSym, ".gemini"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realDir, filepath.Join(homeDirSym, ".gemini", "antigravity-cli")); err == nil {
			usd, _, ok := EstimateCostUSD(Payload{
				Model:         &ModelInfo{ID: "gemini-2.5-pro"},
				ContextWindow: &ContextWindowInfo{TotalInputTokens: 1_000_000},
			}, homeDirSym)
			if !ok || usd < 1.249 || usd > 1.251 {
				t.Fatalf("symlinked parent dir must be skipped in favor of built-in 1.25, got (%v, %v)", usd, ok)
			}
		}

		// Corrupt JSON falls back silently to built-ins.
		homeCorrupt := t.TempDir()
		corruptPath := PricesFilePath(homeCorrupt)
		if err := os.MkdirAll(filepath.Dir(corruptPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(corruptPath, []byte("{not valid json"), 0o600); err != nil {
			t.Fatal(err)
		}
		usdCor, _, okCor := EstimateCostUSD(Payload{
			Model:         &ModelInfo{ID: "gemini-2.5-pro"},
			ContextWindow: &ContextWindowInfo{TotalInputTokens: 1_000_000},
		}, homeCorrupt)
		if !okCor || usdCor < 1.249 || usdCor > 1.251 {
			t.Fatalf("corrupt prices file must fall back to built-in 1.25, got (%v, %v)", usdCor, okCor)
		}
	})
}

func TestCostEstimationPerformanceUnder50ms(t *testing.T) {
	home := t.TempDir()
	pPath := PricesFilePath(home)
	if err := os.MkdirAll(filepath.Dir(pPath), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(DefaultPricesConfig())
	if err := os.WriteFile(pPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	root, _ := setupODDWorkspace(t, "full-delegation", true, "agy-oauth")
	stdin := []byte(mustJSON(t, map[string]any{
		"cwd": root,
		"model": map[string]any{
			"display_name": "Gemini 4 Neon (High)",
		},
		"context_window": map[string]any{
			"context_window_size": 200000,
			"total_input_tokens":  120000,
			"total_output_tokens": 15000,
		},
	}))

	start := time.Now()
	for i := 0; i < 20; i++ {
		_ = Render(stdin, Options{PricingHomeDir: home})
	}
	avg := time.Since(start) / 20
	if avg >= 50*time.Millisecond {
		t.Fatalf("average render with cost estimation took %v, expected < 50ms", avg)
	}
}

func TestResolveModelPriceExactAndPrecedence(t *testing.T) {
	home := t.TempDir()

	t.Run("exact_first_party_models_and_effort_suffixes", func(t *testing.T) {
		cases := []struct {
			name        string
			model       ModelInfo
			wantKey     string
			wantIn      float64
			wantOut     float64
			wantCacheRd float64
		}{
			{
				name:        "gemini_4_neon_display",
				model:       ModelInfo{DisplayName: "Gemini 4 Neon (High)"},
				wantKey:     "gemini-4-neon",
				wantIn:      3.00,
				wantOut:     15.00,
				wantCacheRd: 0.15,
			},
			{
				name:        "gemini_4_neon_id_with_effort",
				model:       ModelInfo{ID: "gemini-4-neon-high"},
				wantKey:     "gemini-4-neon",
				wantIn:      3.00,
				wantOut:     15.00,
				wantCacheRd: 0.15,
			},
			{
				name:        "gemini_4_hydrogen_display",
				model:       ModelInfo{DisplayName: "Gemini 4 Hydrogen (High)"},
				wantKey:     "gemini-4-hydrogen",
				wantIn:      1.50,
				wantOut:     7.50,
				wantCacheRd: 0.075,
			},
			{
				name:        "gemini_4_argon_display",
				model:       ModelInfo{DisplayName: "Gemini 4 Argon (Medium)"},
				wantKey:     "gemini-4-argon",
				wantIn:      2.00,
				wantOut:     10.00,
				wantCacheRd: 0.10,
			},
			{
				name:        "claude_opus_5_5_display",
				model:       ModelInfo{DisplayName: "Claude Opus 5.5 (High)"},
				wantKey:     "claude-opus-5-5",
				wantIn:      4.00,
				wantOut:     20.00,
				wantCacheRd: 0.20,
			},
			{
				name:        "claude_opus_5_5_id_with_effort",
				model:       ModelInfo{ID: "claude-opus-5-5-medium"},
				wantKey:     "claude-opus-5-5",
				wantIn:      4.00,
				wantOut:     20.00,
				wantCacheRd: 0.20,
			},
			{
				name:        "deepseek_v4_pro",
				model:       ModelInfo{DisplayName: "DeepSeek V4 Pro"},
				wantKey:     "deepseek-v4-pro",
				wantIn:      0.66,
				wantOut:     1.98,
				wantCacheRd: 0.022,
			},
			{
				name:        "provider_prefix_and_effort",
				model:       ModelInfo{ID: "ag/gemini-4-neon-xhigh"},
				wantKey:     "gemini-4-neon",
				wantIn:      3.00,
				wantOut:     15.00,
				wantCacheRd: 0.15,
			},
			{
				name:        "hyphen_to_dot_gpt_5_6",
				model:       ModelInfo{ID: "gpt-5-6"},
				wantKey:     "gpt-5.6",
				wantIn:      4.00,
				wantOut:     20.00,
				wantCacheRd: 0.40,
			},
			{
				name:        "gemini_3_8_flash_low",
				model:       ModelInfo{ID: "gemini-3.8-flash-low"},
				wantKey:     "gemini-3.8-flash",
				wantIn:      0.75,
				wantOut:     3.75,
				wantCacheRd: 0.075,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rp, ok := ResolveModelPrice(&tc.model, home)
				if !ok {
					t.Fatalf("ResolveModelPrice(%+v) returned ok=false, want true", tc.model)
				}
				if rp.ModelKey != tc.wantKey || rp.Source != "builtin" {
					t.Fatalf("ResolveModelPrice(%+v) = (key=%q, source=%q), want (%q, builtin)", tc.model, rp.ModelKey, rp.Source, tc.wantKey)
				}
				if rp.Tariff.InputPer1M != tc.wantIn || rp.Tariff.OutputPer1M != tc.wantOut || rp.Tariff.CacheReadPer1M != tc.wantCacheRd {
					t.Fatalf("ResolveModelPrice(%+v) tariff = %+v, want (%v, %v, %v)", tc.model, rp.Tariff, tc.wantIn, tc.wantOut, tc.wantCacheRd)
				}
			})
		}
	})

	t.Run("unknown_models_never_fall_back_to_older_generation", func(t *testing.T) {
		for _, raw := range []string{"gemini-9-ultra", "gemini-4-neon-ultra", "claude-opus-9", "gpt-99"} {
			if rp, ok := ResolveModelPrice(&ModelInfo{ID: raw, DisplayName: raw}, home); ok {
				t.Fatalf("unknown model %q unexpectedly matched %+v", raw, rp)
			}
		}
	})

	t.Run("override_beats_catalog_and_builtin", func(t *testing.T) {
		customHome := t.TempDir()
		pPath := PricesFilePath(customHome)
		if err := os.MkdirAll(filepath.Dir(pPath), 0o755); err != nil {
			t.Fatal(err)
		}
		pf := PricesFile{
			SchemaVersion: 1,
			Aliases: map[string]string{
				"my-neon": "gemini-4-neon",
			},
			Prices: map[string]ModelTariff{
				"gemini-4-neon": {InputPer1M: 9.0, OutputPer1M: 45.0},
			},
			Catalog: map[string]ModelTariff{
				"gemini-4-neon":  {InputPer1M: 3.5, OutputPer1M: 17.5},
				"gemini-4-argon": {InputPer1M: 2.1, OutputPer1M: 10.5},
			},
		}
		b, _ := json.Marshal(pf)
		if err := os.WriteFile(pPath, b, 0o600); err != nil {
			t.Fatal(err)
		}

		// Direct Prices override wins over Catalog and builtin
		rp, ok := ResolveModelPrice(&ModelInfo{ID: "gemini-4-neon-high"}, customHome)
		if !ok || rp.Source != "override" || rp.ModelKey != "gemini-4-neon" || rp.Tariff.InputPer1M != 9.0 {
			t.Fatalf("override lookup = (%+v, %v), want source=override input=9.0", rp, ok)
		}

		// User alias pointing to Prices override resolves with source=override
		rpAlias, ok := ResolveModelPrice(&ModelInfo{ID: "my-neon"}, customHome)
		if !ok || rpAlias.Source != "override" || rpAlias.ModelKey != "gemini-4-neon" || rpAlias.Tariff.InputPer1M != 9.0 {
			t.Fatalf("alias->override lookup = (%+v, %v), want source=override input=9.0", rpAlias, ok)
		}

		// Catalog entry wins over builtin when not in Prices
		rpCat, ok := ResolveModelPrice(&ModelInfo{DisplayName: "Gemini 4 Argon (Medium)"}, customHome)
		if !ok || rpCat.Source != "catalog" || rpCat.ModelKey != "gemini-4-argon" || rpCat.Tariff.InputPer1M != 2.1 {
			t.Fatalf("catalog lookup = (%+v, %v), want source=catalog input=2.1", rpCat, ok)
		}

		// Builtin used when not in Prices or Catalog
		rpBuilt, ok := ResolveModelPrice(&ModelInfo{DisplayName: "Gemini 4 Hydrogen (High)"}, customHome)
		if !ok || rpBuilt.Source != "builtin" || rpBuilt.ModelKey != "gemini-4-hydrogen" || rpBuilt.Tariff.InputPer1M != 1.50 {
			t.Fatalf("builtin lookup = (%+v, %v), want source=builtin input=1.50", rpBuilt, ok)
		}
	})
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLiveSessionPathAndResolveWorkspaceState(t *testing.T) {
	if got := LiveSessionPath("/repo/.git", "/repo"); got != filepath.Join("/repo/.git", "odd-agy", "live-session.json") {
		t.Fatalf("LiveSessionPath(gitDir, oddRoot) = %q", got)
	}
	if got := LiveSessionPath("", "/repo"); got != filepath.Join("/repo", ".agents", "odd", ".state", "live-session.json") {
		t.Fatalf("LiveSessionPath(\"\", oddRoot) = %q", got)
	}
	if got := LiveSessionPath("", ""); got != "" {
		t.Fatalf("LiveSessionPath(\"\", \"\") = %q, want empty", got)
	}

	root, gitDir := setupODDWorkspace(t, "full-delegation", true, "agy-oauth")
	sub := filepath.Join(root, "internal", "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	gotGitDir, gotGitRoot, gotBranch, gotOddRoot := ResolveWorkspaceState(sub)
	if gotGitDir != gitDir || gotGitRoot != root || gotBranch != "main" || gotOddRoot != root {
		t.Fatalf("ResolveWorkspaceState = (%q, %q, %q, %q), want (%q, %q, %q, %q)",
			gotGitDir, gotGitRoot, gotBranch, gotOddRoot, gitDir, root, "main", root)
	}
}

func TestLiveSessionBridgeWritePermissionsAndNoSecrets(t *testing.T) {
	t.Run("writes_git_live_session_0600_sanitized_without_secrets", func(t *testing.T) {
		root, gitDir := setupODDWorkspace(t, "full-delegation", true, "agy-oauth")
		usedPct := 42.5
		stdin := mustJSON(t, map[string]any{
			"cwd":                root,
			"conversation_id":    "11111111-2222-3333-4444-555555555555",
			"conversation_title": "Fix \x1b[31mSidebar\x1b[0m\n",
			"email":              "leaked-email@example.com",
			"transcript_path":    "/Users/secret/.gemini/transcript.jsonl",
			"agent_state":        "tool_use\x07",
			"task_count":         3,
			"model": map[string]any{
				"id":           "gemini-4-neon-high",
				"display_name": "Gemini 4 Neon (High)\x1b[32m",
				"effort":       "high",
			},
			"subagents": []map[string]any{
				{
					"name":   "explorer-1",
					"role":   "explore\x1b[31m",
					"model":  "gemini-3.8-flash",
					"status": "running",
				},
			},
			"context_window": map[string]any{
				"context_window_size": 200000,
				"used_percentage":     usedPct,
			},
			"cost": map[string]any{
				"total_usd": 0.42,
				"estimated": true,
			},
		})

		out := Render([]byte(stdin), Options{NoColor: true, PricingHomeDir: t.TempDir()})
		if out == "" {
			t.Fatal("expected non-empty rendered statusline")
		}

		p := LiveSessionPath(gitDir, root)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("expected live-session.json at %s: %v", p, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("live-session.json perm = %o, want 0600", perm)
		}

		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		rawStr := string(raw)
		for _, secret := range []string{"leaked-email@example.com", "/Users/secret", "transcript.jsonl", "\x1b[", "\x07"} {
			if strings.Contains(rawStr, secret) {
				t.Fatalf("live-session.json leaked forbidden substring %q: %s", secret, rawStr)
			}
		}

		var st LiveSessionState
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatalf("unmarshal live-session.json: %v", err)
		}
		if st.ConversationID != "11111111-2222-3333-4444-555555555555" {
			t.Fatalf("ConversationID = %q", st.ConversationID)
		}
		if st.ConversationTitle != "Fix Sidebar" {
			t.Fatalf("ConversationTitle = %q", st.ConversationTitle)
		}
		if st.AgentState != "tool_use" {
			t.Fatalf("AgentState = %q", st.AgentState)
		}
		if st.TaskCount != 3 {
			t.Fatalf("TaskCount = %d, want 3", st.TaskCount)
		}
		if st.Model == nil || st.Model.DisplayName != "Gemini 4 Neon (High)" {
			t.Fatalf("Model = %+v", st.Model)
		}
		if len(st.Subagents) != 1 || st.Subagents[0].Role != "explore" || st.Subagents[0].Status != "running" {
			t.Fatalf("Subagents = %+v", st.Subagents)
		}
		if st.ContextWindow == nil || st.ContextWindow.UsedPercentage == nil || *st.ContextWindow.UsedPercentage != usedPct {
			t.Fatalf("ContextWindow = %+v", st.ContextWindow)
		}
		if st.Cost == nil || st.Cost.TotalUSD != 0.42 || !st.Cost.Estimated {
			t.Fatalf("Cost = %+v", st.Cost)
		}
		if _, err := time.Parse(time.RFC3339, st.UpdatedAt); err != nil {
			t.Fatalf("UpdatedAt %q not RFC3339: %v", st.UpdatedAt, err)
		}
	})

	t.Run("session_id_fallback_and_non_git_odd_state_dir", func(t *testing.T) {
		oddRoot := t.TempDir()
		oddDir := filepath.Join(oddRoot, ".agents", "odd")
		if err := os.MkdirAll(oddDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(oddDir, "config.json"), []byte(`{"schemaVersion":1,"delegationMode":"organic","rddEnabled":false,"installMode":"local","binaryCommand":"odd-agy"}`), 0o644); err != nil {
			t.Fatal(err)
		}

		stdin := mustJSON(t, map[string]any{
			"cwd":        oddRoot,
			"session_id": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		})
		_ = Render([]byte(stdin), Options{NoColor: true, PricingHomeDir: t.TempDir()})

		p := LiveSessionPath("", oddRoot)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("expected non-git odd state live-session.json at %s: %v", p, err)
		}
		var st LiveSessionState
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
		if st.ConversationID != "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
			t.Fatalf("ConversationID = %q", st.ConversationID)
		}
	})

	t.Run("writes_when_agent_state_and_model_present_without_conv_id", func(t *testing.T) {
		root, gitDir := setupODDWorkspace(t, "organic", false, "")
		stdin := mustJSON(t, map[string]any{
			"cwd":         root,
			"agent_state": "working",
			"model":       map[string]any{"id": "gemini-4-neon"},
		})
		_ = Render([]byte(stdin), Options{NoColor: true, PricingHomeDir: t.TempDir()})
		if _, err := os.Stat(LiveSessionPath(gitDir, root)); err != nil {
			t.Fatalf("expected live-session.json when agent_state+model present: %v", err)
		}
	})

	t.Run("skips_when_neither_conv_id_nor_agent_state_model", func(t *testing.T) {
		root, gitDir := setupODDWorkspace(t, "organic", false, "")
		stdin := mustJSON(t, map[string]any{
			"cwd":   root,
			"model": map[string]any{"id": "gemini-4-neon"},
		})
		_ = Render([]byte(stdin), Options{NoColor: true, PricingHomeDir: t.TempDir()})
		if _, err := os.Stat(LiveSessionPath(gitDir, root)); !os.IsNotExist(err) {
			t.Fatalf("expected no live-session.json when conv_id and agent_state missing, err=%v", err)
		}
	})
}

func TestLiveSessionBridgeRejectsSymlinks(t *testing.T) {
	t.Run("rejects_symlinked_target_file", func(t *testing.T) {
		root, gitDir := setupODDWorkspace(t, "organic", false, "")
		stateDir := filepath.Join(gitDir, "odd-agy")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside.json")
		if err := os.WriteFile(outside, []byte("keep-intact"), 0o600); err != nil {
			t.Fatal(err)
		}
		target := LiveSessionPath(gitDir, root)
		if err := os.Symlink(outside, target); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}

		stdin := mustJSON(t, map[string]any{
			"cwd":             root,
			"conversation_id": "11111111-2222-3333-4444-555555555555",
			"agent_state":     "working",
		})
		out := Render([]byte(stdin), Options{NoColor: true, PricingHomeDir: t.TempDir()})
		if out == "" {
			t.Fatal("Render should still succeed when live-session target is a symlink")
		}
		got, err := os.ReadFile(outside)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "keep-intact" {
			t.Fatalf("symlink target was overwritten: %q", string(got))
		}
	})

	t.Run("rejects_symlinked_state_dir", func(t *testing.T) {
		root, gitDir := setupODDWorkspace(t, "organic", false, "")
		outsideDir := t.TempDir()
		if err := os.Symlink(outsideDir, filepath.Join(gitDir, "odd-agy")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}

		stdin := mustJSON(t, map[string]any{
			"cwd":             root,
			"conversation_id": "11111111-2222-3333-4444-555555555555",
		})
		out := Render([]byte(stdin), Options{NoColor: true, PricingHomeDir: t.TempDir()})
		if out == "" {
			t.Fatal("Render should still succeed when odd-agy dir is a symlink")
		}
		if _, err := os.Stat(filepath.Join(outsideDir, "live-session.json")); !os.IsNotExist(err) {
			t.Fatalf("symlinked odd-agy dir must not be written into, err=%v", err)
		}
	})
}

func TestLiveSessionBridgePerformanceUnder50ms(t *testing.T) {
	root, _ := setupODDWorkspace(t, "full-delegation", true, "agy-oauth")
	home := t.TempDir()
	stdin := []byte(mustJSON(t, map[string]any{
		"cwd":             root,
		"conversation_id": "11111111-2222-3333-4444-555555555555",
		"agent_state":     "working",
		"model":           map[string]any{"display_name": "Gemini 4 Neon (High)"},
		"context_window":  map[string]any{"context_window_size": 200000, "used_percentage": 25},
	}))

	start := time.Now()
	for i := 0; i < 20; i++ {
		_ = Render(stdin, Options{PricingHomeDir: home})
	}
	avg := time.Since(start) / 20
	if avg >= 50*time.Millisecond {
		t.Fatalf("average render with live-session write took %v, expected < 50ms", avg)
	}
}

func TestPrepareLiveSessionTargetValidatesRealGitHead(t *testing.T) {
	t.Run("rejects_fake_git_dir_without_HEAD_when_no_oddRoot", func(t *testing.T) {
		fakeGit := filepath.Join(t.TempDir(), ".git")
		if err := os.MkdirAll(fakeGit, 0o755); err != nil {
			t.Fatal(err)
		}
		sd, target, ok := prepareLiveSessionTarget(fakeGit, "")
		if ok || sd != "" || target != "" {
			t.Fatalf("prepareLiveSessionTarget(fakeGit, \"\") = (%q, %q, %v), want empty/false", sd, target, ok)
		}
		WriteLiveSessionBestEffort(Payload{
			ConversationID: "11111111-2222-3333-4444-555555555555",
			AgentState:     "working",
		}, fakeGit, "")
		if _, err := os.Stat(filepath.Join(fakeGit, "odd-agy", "live-session.json")); !os.IsNotExist(err) {
			t.Fatalf("must not write into fake .git dir without HEAD, err=%v", err)
		}
	})

	t.Run("falls_back_to_oddRoot_when_git_HEAD_missing_or_symlinked", func(t *testing.T) {
		oddRoot := t.TempDir()
		oddDir := filepath.Join(oddRoot, ".agents", "odd")
		if err := os.MkdirAll(oddDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeGit := filepath.Join(oddRoot, ".git")
		if err := os.MkdirAll(fakeGit, 0o755); err != nil {
			t.Fatal(err)
		}

		// Missing HEAD -> falls back to oddRoot/.agents/odd/.state
		sd, target, ok := prepareLiveSessionTarget(fakeGit, oddRoot)
		wantDir := filepath.Join(oddDir, ".state")
		wantTarget := filepath.Join(wantDir, "live-session.json")
		if !ok || sd != wantDir || target != wantTarget {
			t.Fatalf("missing HEAD fallback = (%q, %q, %v), want (%q, %q, true)", sd, target, ok, wantDir, wantTarget)
		}

		// Symlinked HEAD -> also rejected, falls back to oddRoot/.agents/odd/.state
		realHead := filepath.Join(t.TempDir(), "HEAD")
		_ = os.WriteFile(realHead, []byte("ref: refs/heads/main\n"), 0o644)
		if err := os.Symlink(realHead, filepath.Join(fakeGit, "HEAD")); err == nil {
			sd2, target2, ok2 := prepareLiveSessionTarget(fakeGit, oddRoot)
			if !ok2 || sd2 != wantDir || target2 != wantTarget {
				t.Fatalf("symlinked HEAD fallback = (%q, %q, %v), want (%q, %q, true)", sd2, target2, ok2, wantDir, wantTarget)
			}
		}
	})

	t.Run("accepts_real_git_dir_with_regular_HEAD", func(t *testing.T) {
		root, gitDir := setupODDWorkspace(t, "organic", false, "")
		sd, target, ok := prepareLiveSessionTarget(gitDir, root)
		wantDir := filepath.Join(gitDir, "odd-agy")
		wantTarget := filepath.Join(wantDir, "live-session.json")
		if !ok || sd != wantDir || target != wantTarget {
			t.Fatalf("valid gitDir = (%q, %q, %v), want (%q, %q, true)", sd, target, ok, wantDir, wantTarget)
		}
	})
}
