package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/Nathanael-Huaman/odd-agy/internal/assets"
	"github.com/Nathanael-Huaman/odd-agy/internal/config"
	"github.com/Nathanael-Huaman/odd-agy/internal/installer"
	"github.com/Nathanael-Huaman/odd-agy/internal/sidebar"
	"github.com/Nathanael-Huaman/odd-agy/internal/version"
)

func runCLI(t *testing.T, cwd string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(args, &stdout, &stderr, cwd)
	return code, stdout.String(), stderr.String()
}

func runCLIWithIO(t *testing.T, cwd string, stdinData string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := RunWithIO(args, strings.NewReader(stdinData), &stdout, &stderr, cwd)
	return code, stdout.String(), stderr.String()
}

func TestVersionAndHelp(t *testing.T) {
	dir := t.TempDir()

	for _, args := range [][]string{{"--version"}, {"version"}} {
		code, out, errOut := runCLI(t, dir, args...)
		if code != 0 || errOut != "" || !strings.Contains(out, version.Version) {
			t.Fatalf("args %v => code=%d out=%q err=%q", args, code, out, errOut)
		}
	}

	for _, args := range [][]string{{"--help"}, {"help"}} {
		code, out, errOut := runCLI(t, dir, args...)
		if code != 0 || errOut != "" || !strings.Contains(out, "mode") || !strings.Contains(out, "rdd") || !strings.Contains(out, "profile") {
			t.Fatalf("args %v => code=%d out=%q err=%q", args, code, out, errOut)
		}
	}
}

func TestModeCommand(t *testing.T) {
	dir := t.TempDir()

	code, out, errOut := runCLI(t, dir, "mode", "status")
	if code != 0 || errOut != "" || !strings.Contains(out, config.DelegationModeFull) {
		t.Fatalf("mode status => code=%d out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = runCLI(t, dir, "mode", "organic")
	if code != 0 || errOut != "" || !strings.Contains(out, "organic") {
		t.Fatalf("mode organic => code=%d out=%q err=%q", code, out, errOut)
	}

	before, err := os.ReadFile(config.ConfigPath(dir))
	if err != nil {
		t.Fatalf("ReadFile config: %v", err)
	}

	// Invalid mode must exit non-zero and leave stored config unchanged.
	code, _, errOut = runCLI(t, dir, "mode", "invalid")
	if code != 2 || errOut == "" {
		t.Fatalf("mode invalid => code=%d err=%q, want code=2", code, errOut)
	}
	after, err := os.ReadFile(config.ConfigPath(dir))
	if err != nil {
		t.Fatalf("ReadFile config after invalid: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("config mutated on invalid mode")
	}
}

func TestRDDCommand(t *testing.T) {
	dir := t.TempDir()

	code, out, errOut := runCLI(t, dir, "rdd", "status")
	if code != 0 || errOut != "" || !strings.Contains(out, "enabled") {
		t.Fatalf("rdd status => code=%d out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = runCLI(t, dir, "rdd", "disable")
	if code != 0 || errOut != "" || !strings.Contains(out, "disabled") {
		t.Fatalf("rdd disable => code=%d out=%q err=%q", code, out, errOut)
	}

	before, err := os.ReadFile(config.ConfigPath(dir))
	if err != nil {
		t.Fatalf("ReadFile config: %v", err)
	}

	code, _, errOut = runCLI(t, dir, "rdd", "bogus")
	if code != 2 || errOut == "" {
		t.Fatalf("rdd bogus => code=%d err=%q, want code=2", code, errOut)
	}
	after, err := os.ReadFile(config.ConfigPath(dir))
	if err != nil {
		t.Fatalf("ReadFile config after invalid: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("config mutated on invalid rdd subcommand")
	}

	code, out, errOut = runCLI(t, dir, "rdd", "enable")
	if code != 0 || errOut != "" || !strings.Contains(out, "enabled") {
		t.Fatalf("rdd enable => code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestProfileCommandAndCwdFlag(t *testing.T) {
	dir := t.TempDir()
	other := t.TempDir()

	// --cwd before and after subcommand.
	code, out, errOut := runCLI(t, other, "--cwd", dir, "profile", "list")
	if code != 0 || errOut != "" || !strings.Contains(out, "* agy-oauth") {
		t.Fatalf("profile list => code=%d out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = runCLI(t, other, "profile", "use", "deepseek-hybrid", "--cwd", dir)
	if code != 0 || errOut != "" || !strings.Contains(out, "deepseek-hybrid") {
		t.Fatalf("profile use => code=%d out=%q err=%q", code, out, errOut)
	}

	before, err := os.ReadFile(config.ProfilesPath(dir))
	if err != nil {
		t.Fatalf("ReadFile profiles: %v", err)
	}

	code, _, errOut = runCLI(t, dir, "profile", "use", "unknown-profile")
	if code != 2 || errOut == "" {
		t.Fatalf("profile use unknown => code=%d err=%q, want code=2", code, errOut)
	}
	after, err := os.ReadFile(config.ProfilesPath(dir))
	if err != nil {
		t.Fatalf("ReadFile profiles after invalid: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("profiles.json mutated on invalid profile")
	}

	code, out, errOut = runCLI(t, dir, "profile", "show")
	if code != 0 || errOut != "" || !strings.Contains(out, "deepseek-hybrid") || !strings.Contains(out, "review-risk") {
		t.Fatalf("profile show => code=%d out=%q err=%q", code, out, errOut)
	}

	t.Setenv("NINEROUTER_BASE_URL", "http://127.0.0.1:29999/v1")
	code, out, errOut = runCLI(t, dir, "profile", "providers")
	if code != 0 || errOut != "" || !strings.Contains(out, "http://127.0.0.1:29999/v1") || !strings.Contains(out, "omniroute") {
		t.Fatalf("profile providers => code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestStubAndUnknownCommands(t *testing.T) {
	dir := t.TempDir()
	for _, cmd := range []string{"does-not-exist"} {
		code, _, errOut := runCLI(t, dir, cmd)
		if code != 2 || errOut == "" {
			t.Fatalf("cmd %q => code=%d err=%q, want code=2", cmd, code, errOut)
		}
	}
}

func TestUpstreamCommand(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	gsDir := filepath.Join(srcDir, "gentle-shell")
	if err := os.MkdirAll(filepath.Join(gsDir, "assets"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gsDir, "assets", "orchestrator.md"), []byte("# orch v1\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	lockPath := filepath.Join(dir, "upstream.lock.json")
	lockJSON := `{
  "schemaVersion": 1,
  "updatedAt": "2026-04-20T00:00:00Z",
  "repos": [{"name": "Gentleman-Programming/gentle-shell", "ref": "v5.0.0"}],
  "entries": [{
    "id": "orch",
    "repo": "Gentleman-Programming/gentle-shell",
    "path": "assets/orchestrator.md",
    "category": "prompts-and-skills",
    "sha256": "sha256:0000000000000000000000000000000000000000000000000000000000000000"
  }]
}
`
	if err := os.WriteFile(lockPath, []byte(lockJSON), 0o644); err != nil {
		t.Fatalf("write lock: %v", err)
	}

	// Drift detected -> exit 1 with classification output.
	code, out, errOut := runCLI(t, dir, "upstream", "check", "--lock", lockPath, "--source-dir", srcDir)
	if code != 1 || errOut != "" || !strings.Contains(out, "[prompts-and-skills]") || !strings.Contains(out, "[changed]") {
		t.Fatalf("upstream check drift => code=%d out=%q err=%q", code, out, errOut)
	}

	// Sync updates digests & validates contracts -> exit 0.
	code, out, errOut = runCLI(t, dir, "upstream", "sync", "--lock", lockPath, "--source-dir", srcDir, "--ref", "v5.0.1")
	if code != 0 || errOut != "" || !strings.Contains(out, "validated=true") {
		t.Fatalf("upstream sync => code=%d out=%q err=%q", code, out, errOut)
	}

	// Re-check -> exit 0 unchanged.
	code, out, errOut = runCLI(t, dir, "upstream", "check", "--lock", lockPath, "--source-dir", srcDir)
	if code != 0 || errOut != "" || !strings.Contains(out, "1 unchanged, 0 changed, 0 missing") {
		t.Fatalf("upstream check clean => code=%d out=%q err=%q", code, out, errOut)
	}

	// Help text no longer lists Planned commands.
	code, helpOut, _ := runCLI(t, dir, "--help")
	if code != 0 || strings.Contains(helpOut, "Planned commands:") || !strings.Contains(helpOut, "upstream check") {
		t.Fatalf("help output unexpected:\n%s", helpOut)
	}
}

func TestNoArgsAndUICommandInvokeTUI(t *testing.T) {
	dir := t.TempDir()
	orig := runTUI
	defer func() { runTUI = orig }()

	var calledWith []string
	runTUI = func(cwd string) error {
		calledWith = append(calledWith, cwd)
		return nil
	}

	code, _, errOut := runCLI(t, dir)
	if code != 0 || errOut != "" {
		t.Fatalf("no args => code=%d err=%q", code, errOut)
	}
	code, _, errOut = runCLI(t, dir, "ui", "--cwd", dir)
	if code != 0 || errOut != "" {
		t.Fatalf("ui => code=%d err=%q", code, errOut)
	}
	if len(calledWith) != 2 || calledWith[0] != dir || calledWith[1] != dir {
		t.Fatalf("runTUI called with %v, want [%q, %q]", calledWith, dir, dir)
	}
}

func TestInitSyncDoctorUninstallCommands(t *testing.T) {
	dir := t.TempDir()

	code, out, errOut := runCLI(t, dir, "init", "--mode=standalone", "--delegation=organic", "--profile=9router-hybrid")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d out=%q err=%q", code, out, errOut)
	}
	cfg, err := config.LoadConfig(dir)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.InstallMode != config.InstallModeStandalone || cfg.DelegationMode != config.DelegationModeOrganic {
		t.Fatalf("unexpected config after init: %+v", cfg)
	}
	prof, err := config.LoadProfiles(dir)
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	if prof.ActiveProfile != "9router-hybrid" {
		t.Fatalf("ActiveProfile = %q, want 9router-hybrid", prof.ActiveProfile)
	}

	// Sync on clean workspace succeeds.
	code, out, errOut = runCLI(t, dir, "sync")
	if code != 0 || errOut != "" || !strings.Contains(out, "unchanged") {
		t.Fatalf("sync => code=%d out=%q err=%q", code, out, errOut)
	}

	// Doctor outputs check table (may exit 0 or 1 depending on agy on host PATH, so validate output markers).
	code, out, errOut = runCLI(t, dir, "doctor")
	if errOut != "" {
		t.Fatalf("doctor unexpected stderr: %q", errOut)
	}
	if !strings.Contains(out, "[ok]") || !strings.Contains(out, "managed-files") {
		t.Fatalf("doctor output missing expected checks:\n%s", out)
	}
	if code != 0 && code != 1 {
		t.Fatalf("doctor exit code = %d, want 0 or 1", code)
	}

	// Doctor on uninitialized dir fails with exit 1.
	emptyDir := t.TempDir()
	code, out, _ = runCLI(t, emptyDir, "doctor")
	if code != 1 || !strings.Contains(out, "[fail]") {
		t.Fatalf("doctor on empty dir => code=%d out=%q, want code=1 and [fail]", code, out)
	}

	// Uninstall cleans up manifest.
	code, out, errOut = runCLI(t, dir, "uninstall")
	if code != 0 || errOut != "" || !strings.Contains(out, "removed") {
		t.Fatalf("uninstall => code=%d out=%q err=%q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, ".agents", "odd", ".managed-manifest.json")); !os.IsNotExist(err) {
		t.Fatalf("manifest still exists after uninstall")
	}
}

func TestHookAndMCPCommands(t *testing.T) {
	dir := t.TempDir()
	// Save full-delegation config so parent write outside odd/tasks is denied.
	if err := config.SaveConfig(dir, config.DefaultConfig()); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	hookInput, _ := json.Marshal(map[string]any{
		"conversationId": "conv-1",
		"workspacePaths": []string{dir},
		"toolCall": map[string]any{
			"name": "write_to_file",
			"args": map[string]any{
				"TargetFile": filepath.Join(dir, "main.go"),
			},
		},
	})
	code, out, errOut := runCLIWithIO(t, dir, string(hookInput), "hook", "PreToolUse")
	if code != 0 || errOut != "" {
		t.Fatalf("hook PreToolUse => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("expected deny decision from PreToolUse hook, got %q", out)
	}

	// MCP initialize + tools/list
	mcpInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
	}, "\n") + "\n"
	code, out, errOut = runCLIWithIO(t, dir, mcpInput, "mcp")
	if code != 0 || errOut != "" {
		t.Fatalf("mcp => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, `"serverInfo"`) || !strings.Contains(out, `"odd_review_start"`) || !strings.Contains(out, `"odd_external_run"`) {
		t.Fatalf("unexpected mcp output:\n%s", out)
	}
}

func TestProfileTestAndProvidersHardening(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	t.Setenv("NINEROUTER_BASE_URL", srv.URL+"/v1")
	code, out, errOut := runCLI(t, dir, "profile", "test", "9router")
	if code != 0 || errOut != "" || !strings.Contains(out, "reachable=true") {
		t.Fatalf("profile test reachable => code=%d out=%q err=%q", code, out, errOut)
	}

	// Unreachable / missing key provider exits 1.
	t.Setenv("DEEPSEEK_API_KEY", "")
	code, out, errOut = runCLI(t, dir, "profile", "test", "deepseek")
	if code != 1 || !strings.Contains(out, "reachable=false") {
		t.Fatalf("profile test unreachable => code=%d out=%q err=%q, want code=1", code, out, errOut)
	}

	// Redacts userinfo/query in profile providers.
	t.Setenv("NINEROUTER_BASE_URL", "http://user:secret@127.0.0.1:29999/v1?token=leak")
	code, out, errOut = runCLI(t, dir, "profile", "providers")
	if code != 0 || errOut != "" {
		t.Fatalf("profile providers redacted => code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.Contains(out, "secret") || strings.Contains(out, "leak") {
		t.Fatalf("profile providers leaked URL credentials: %q", out)
	}

	// Invalid baseUrlEnv override causes profile providers to exit 1.
	t.Setenv("NINEROUTER_BASE_URL", "not-a-valid-url")
	code, out, _ = runCLI(t, dir, "profile", "providers")
	if code != 1 || !strings.Contains(out, "invalid") {
		t.Fatalf("profile providers invalid env => code=%d out=%q, want code=1", code, out)
	}
}

func TestLaunchCommand(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	origLookPath := lookPath
	origRunner := runExternalCmd
	defer func() {
		lookPath = origLookPath
		runExternalCmd = origRunner
	}()

	var called bool
	var gotDir, gotBin string
	var gotArgs []string
	nextExit := 0

	lookPath = func(bin string) (string, error) {
		if bin == "agy" {
			return "/usr/local/bin/agy", nil
		}
		return "", errors.New("not found")
	}
	runExternalCmd = func(workDir string, _ io.Reader, _, _ io.Writer, name string, args ...string) int {
		called = true
		gotDir = workDir
		gotBin = name
		gotArgs = append([]string(nil), args...)
		return nextExit
	}

	// 1. Fails clearly when not initialized yet.
	code, _, errOut := runCLI(t, dir, "launch")
	if code != 1 || !strings.Contains(errOut, "odd-agy init") {
		t.Fatalf("launch before init => code=%d err=%q, want code=1 instructing odd-agy init", code, errOut)
	}
	if called {
		t.Fatalf("expected agy not to be invoked before init")
	}

	// Initialize workspace.
	code, _, errOut = runCLI(t, dir, "init")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d err=%q", code, errOut)
	}
	absSettings, err := filepath.Abs(installer.SessionSettingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	// 2. Default launch passes --agent odd-orchestrator --settings <abs>
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 || errOut != "" {
		t.Fatalf("launch default => code=%d err=%q", code, errOut)
	}
	if !called || gotDir != dir || gotBin != "/usr/local/bin/agy" {
		t.Fatalf("unexpected runner call: called=%t dir=%q bin=%q", called, gotDir, gotBin)
	}
	wantDefault := []string{"--agent", "odd-orchestrator", "--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantDefault) {
		t.Fatalf("default launch args = %v, want %v", gotArgs, wantDefault)
	}

	// 3. Custom --agent and extra args after --
	called = false
	code, _, errOut = runCLI(t, dir, "launch", "--agent=custom-agent", "--", "--model", "flash", "-p", "hello")
	if code != 0 || errOut != "" {
		t.Fatalf("launch custom => code=%d err=%q", code, errOut)
	}
	wantCustom := []string{"--agent", "custom-agent", "--settings", absSettings, "--model", "flash", "-p", "hello"}
	if !reflect.DeepEqual(gotArgs, wantCustom) {
		t.Fatalf("custom launch args = %v, want %v", gotArgs, wantCustom)
	}

	// 4. --no-agent omits --agent
	called = false
	code, _, errOut = runCLI(t, dir, "launch", "--no-agent", "--", "--resume")
	if code != 0 || errOut != "" {
		t.Fatalf("launch --no-agent => code=%d err=%q", code, errOut)
	}
	wantNoAgent := []string{"--settings", absSettings, "--resume"}
	if !reflect.DeepEqual(gotArgs, wantNoAgent) {
		t.Fatalf("no-agent launch args = %v, want %v", gotArgs, wantNoAgent)
	}

	// 5. Propagates exact exit code from agy.
	nextExit = 7
	code, _, _ = runCLI(t, dir, "launch")
	if code != 7 {
		t.Fatalf("launch exit propagation => code=%d, want 7", code)
	}
	nextExit = 0

	// 6. Unknown flag before -- exits 2 without invoking agy; --cwd after -- is passed verbatim to agy.
	called = false
	code, _, errOut = runCLI(t, dir, "launch", "--unknown-flag")
	if code != 2 || errOut == "" || called {
		t.Fatalf("launch unknown flag => code=%d err=%q called=%t", code, errOut, called)
	}

	called = false
	code, _, errOut = runCLI(t, dir, "launch", "--agent", "")
	if code != 2 || errOut == "" || called {
		t.Fatalf("launch empty agent => code=%d err=%q called=%t", code, errOut, called)
	}

	called = false
	otherDir := t.TempDir()
	code, _, errOut = runCLI(t, otherDir, "--cwd", dir, "launch", "--", "--cwd", "/pass-through")
	if code != 0 || errOut != "" || !called || gotDir != dir {
		t.Fatalf("launch --cwd before & after -- => code=%d err=%q called=%t dir=%q", code, errOut, called, gotDir)
	}
	wantPassThrough := []string{"--agent", "odd-orchestrator", "--settings", absSettings, "--cwd", "/pass-through"}
	if !reflect.DeepEqual(gotArgs, wantPassThrough) {
		t.Fatalf("pass-through launch args = %v, want %v", gotArgs, wantPassThrough)
	}

	// 7. Missing agy on PATH fails clearly.
	lookPath = func(string) (string, error) {
		return "", errors.New("executable file not found")
	}
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 1 || !strings.Contains(errOut, "agy") {
		t.Fatalf("launch missing agy => code=%d err=%q", code, errOut)
	}

	// Zero writes to ~/.gemini/
	if _, err := os.Stat(filepath.Join(fakeHome, ".gemini")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("launch/init wrote ~/.gemini unexpectedly: err=%v", err)
	}
}

func TestInitAllowMCPAndPermissionsCommand(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	// Without --allow-mcp, ~/.gemini/ stays untouched.
	code, _, errOut := runCLI(t, dir, "init")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d err=%q", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(fakeHome, ".gemini")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("init without --allow-mcp touched ~/.gemini: err=%v", err)
	}

	// permissions with no args defaults to status.
	code, out, errOut := runCLI(t, dir, "permissions")
	if code != 0 || errOut != "" || !strings.Contains(out, "disabled") {
		t.Fatalf("permissions default status => code=%d out=%q err=%q", code, out, errOut)
	}

	// permissions status reports disabled.
	code, out, errOut = runCLI(t, dir, "permissions", "status")
	if code != 0 || errOut != "" || !strings.Contains(out, "disabled") {
		t.Fatalf("permissions status => code=%d out=%q err=%q", code, out, errOut)
	}

	// init --allow-mcp grants global CLI + Desktop App MCP permissions AND registers global MCP server.
	code, out, errOut = runCLI(t, dir, "init", "--allow-mcp")
	if code != 0 || errOut != "" || !strings.Contains(out, "globalMCP=enabled") || !strings.Contains(out, "config.json") {
		t.Fatalf("init --allow-mcp => code=%d out=%q err=%q", code, out, errOut)
	}
	enabled, err := installer.CheckGlobalMCPPermissions(fakeHome)
	if err != nil || !enabled {
		t.Fatalf("CheckGlobalMCPPermissions after init --allow-mcp = (%t, %v)", enabled, err)
	}
	appEnabled, err := installer.CheckGlobalAppMCPPermissions(fakeHome)
	if err != nil || !appEnabled {
		t.Fatalf("CheckGlobalAppMCPPermissions after init --allow-mcp = (%t, %v)", appEnabled, err)
	}
	reg, cmd, err := installer.GlobalMCPServerRegistered(fakeHome)
	if err != nil || !reg || cmd == "" {
		t.Fatalf("GlobalMCPServerRegistered after init --allow-mcp = (%t, %q, %v)", reg, cmd, err)
	}

	// permissions status reports all 3 enabled/registered with paths.
	code, out, errOut = runCLI(t, dir, "permissions", "status")
	if code != 0 || errOut != "" || !strings.Contains(out, "enabled") || !strings.Contains(out, "registered") ||
		!strings.Contains(out, "settings.json") || !strings.Contains(out, "config.json") || !strings.Contains(out, "mcp_config.json") {
		t.Fatalf("permissions status enabled => code=%d out=%q err=%q", code, out, errOut)
	}

	// permissions revoke-mcp removes CLI rules, App rules, and MCP registration (PRESERVE).
	code, out, errOut = runCLI(t, dir, "permissions", "revoke-mcp")
	if code != 0 || errOut != "" || !strings.Contains(out, "revoked") || !strings.Contains(out, "config.json") {
		t.Fatalf("permissions revoke-mcp => code=%d out=%q err=%q", code, out, errOut)
	}
	enabled, err = installer.CheckGlobalMCPPermissions(fakeHome)
	if err != nil || enabled {
		t.Fatalf("CheckGlobalMCPPermissions after revoke-mcp = (%t, %v)", enabled, err)
	}
	appEnabled, err = installer.CheckGlobalAppMCPPermissions(fakeHome)
	if err != nil || appEnabled {
		t.Fatalf("CheckGlobalAppMCPPermissions after revoke-mcp = (%t, %v)", appEnabled, err)
	}
	reg, _, err = installer.GlobalMCPServerRegistered(fakeHome)
	if err != nil || reg {
		t.Fatalf("GlobalMCPServerRegistered after revoke-mcp = (%t, %v)", reg, err)
	}

	// permissions allow-mcp re-grants all 3 (PRESERVE).
	code, out, errOut = runCLI(t, dir, "permissions", "allow-mcp")
	if code != 0 || errOut != "" || !strings.Contains(out, "enabled") || !strings.Contains(out, "config.json") {
		t.Fatalf("permissions allow-mcp => code=%d out=%q err=%q", code, out, errOut)
	}
	enabled, err = installer.CheckGlobalMCPPermissions(fakeHome)
	if err != nil || !enabled {
		t.Fatalf("CheckGlobalMCPPermissions after allow-mcp = (%t, %v)", enabled, err)
	}
	appEnabled, err = installer.CheckGlobalAppMCPPermissions(fakeHome)
	if err != nil || !appEnabled {
		t.Fatalf("CheckGlobalAppMCPPermissions after allow-mcp = (%t, %v)", appEnabled, err)
	}
	reg, _, err = installer.GlobalMCPServerRegistered(fakeHome)
	if err != nil || !reg {
		t.Fatalf("GlobalMCPServerRegistered after allow-mcp = (%t, %v)", reg, err)
	}

	// permissions disable & enable --binary=<path>.
	code, out, errOut = runCLI(t, dir, "permissions", "disable")
	if code != 0 || errOut != "" || !strings.Contains(out, "revoked") {
		t.Fatalf("permissions disable => code=%d out=%q err=%q", code, out, errOut)
	}
	if enabled, _ := installer.CheckGlobalMCPPermissions(fakeHome); enabled {
		t.Fatalf("expected permissions disabled after disable")
	}
	if appEnabled, _ := installer.CheckGlobalAppMCPPermissions(fakeHome); appEnabled {
		t.Fatalf("expected app permissions disabled after disable")
	}
	if reg, _, _ := installer.GlobalMCPServerRegistered(fakeHome); reg {
		t.Fatalf("expected MCP unregistered after disable")
	}

	code, out, errOut = runCLI(t, dir, "permissions", "enable", "--binary=/custom/odd-agy")
	if code != 0 || errOut != "" || !strings.Contains(out, "enabled") || !strings.Contains(out, "/custom/odd-agy") || !strings.Contains(out, "config.json") {
		t.Fatalf("permissions enable --binary => code=%d out=%q err=%q", code, out, errOut)
	}
	if enabled, _ := installer.CheckGlobalMCPPermissions(fakeHome); !enabled {
		t.Fatalf("expected permissions enabled after enable")
	}
	if appEnabled, _ := installer.CheckGlobalAppMCPPermissions(fakeHome); !appEnabled {
		t.Fatalf("expected app permissions enabled after enable")
	}
	if reg, regCmd, _ := installer.GlobalMCPServerRegistered(fakeHome); !reg || regCmd != "/custom/odd-agy" {
		t.Fatalf("GlobalMCPServerRegistered after enable --binary = (%t, %q), want (true, /custom/odd-agy)", reg, regCmd)
	}

	// permissions status reports disabled when unregistered.
	_, _, _ = runCLI(t, dir, "permissions", "disable")
	code, out, errOut = runCLI(t, dir, "permissions", "status")
	if code != 0 || errOut != "" || !strings.Contains(out, "disabled") || !strings.Contains(out, "unregistered") {
		t.Fatalf("permissions status disabled => code=%d out=%q err=%q", code, out, errOut)
	}

	// When engram is on PATH, permissions enable registers engram, status shows it, and disable removes managed engram.
	engramBinDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(engramBinDir, "engram"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", engramBinDir)
	code, out, errOut = runCLI(t, dir, "permissions", "enable", "--binary=/custom/odd-agy")
	if code != 0 || errOut != "" || !strings.Contains(out, "enabled") {
		t.Fatalf("permissions enable with engram => code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = runCLI(t, dir, "permissions", "status")
	if code != 0 || errOut != "" || !strings.Contains(out, "Engram") || !strings.Contains(out, "command=engram") {
		t.Fatalf("permissions status with engram => code=%d out=%q err=%q", code, out, errOut)
	}
	code, _, errOut = runCLI(t, dir, "permissions", "disable")
	if code != 0 || errOut != "" {
		t.Fatalf("permissions disable with engram => code=%d err=%q", code, errOut)
	}
	code, out, errOut = runCLI(t, dir, "permissions", "status")
	if code != 0 || errOut != "" || !strings.Contains(out, "Engram") || !strings.Contains(out, "unregistered") {
		t.Fatalf("permissions status after disable => code=%d out=%q err=%q", code, out, errOut)
	}

	// Invalid permissions subcommand exits 2.
	code, _, errOut = runCLI(t, dir, "permissions", "bogus")
	if code != 2 || errOut == "" {
		t.Fatalf("permissions bogus => code=%d err=%q, want code=2", code, errOut)
	}

	// Help text includes launch and permissions.
	code, helpOut, _ := runCLI(t, dir, "--help")
	if code != 0 || !strings.Contains(helpOut, "launch") || !strings.Contains(helpOut, "permissions") || !strings.Contains(helpOut, "--allow-mcp") {
		t.Fatalf("help missing new commands:\n%s", helpOut)
	}
}

func TestLaunchRejectsConflictingAgentAndNoAgentFlags(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	origLookPath := lookPath
	origRunner := runExternalCmd
	defer func() {
		lookPath = origLookPath
		runExternalCmd = origRunner
	}()

	called := false
	lookPath = func(bin string) (string, error) {
		if bin == "agy" {
			return "/usr/local/bin/agy", nil
		}
		return "", errors.New("not found")
	}
	runExternalCmd = func(_ string, _ io.Reader, _, _ io.Writer, _ string, _ ...string) int {
		called = true
		return 0
	}

	code, _, errOut := runCLI(t, dir, "init")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d err=%q", code, errOut)
	}

	cases := [][]string{
		{"launch", "--agent", "custom", "--no-agent"},
		{"launch", "--no-agent", "--agent=custom"},
	}
	for _, args := range cases {
		called = false
		code, out, errOut := runCLI(t, dir, args...)
		if code != exitUsage {
			t.Fatalf("args %v => code=%d (out=%q err=%q), want exitUsage=%d", args, code, out, errOut, exitUsage)
		}
		if !strings.Contains(errOut, "--agent") || !strings.Contains(errOut, "--no-agent") {
			t.Fatalf("args %v => stderr=%q, want clear conflicting flags message", args, errOut)
		}
		if called {
			t.Fatalf("args %v => agy must NOT be invoked when flags conflict", args)
		}
	}
}

func TestRunExternalCmdExitAndSignalHandling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh and SIGTERM signal termination test is Unix-only")
	}

	dir := t.TempDir()

	t.Run("exit_0", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runExternalCmd(dir, strings.NewReader(""), &stdout, &stderr, "sh", "-c", "exit 0")
		if code != 0 {
			t.Fatalf("code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if stderr.String() != "" {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
	})

	t.Run("exit_7", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runExternalCmd(dir, strings.NewReader(""), &stdout, &stderr, "sh", "-c", "exit 7")
		if code != 7 {
			t.Fatalf("code = %d, want 7 (stderr=%q)", code, stderr.String())
		}
		if stderr.String() != "" {
			t.Fatalf("unexpected stderr on normal non-zero exit: %q", stderr.String())
		}
	})

	t.Run("terminated_by_signal", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runExternalCmd(dir, strings.NewReader(""), &stdout, &stderr, "sh", "-c", "kill -TERM $$")
		if code != 1 {
			t.Fatalf("code = %d, want 1 (exitError) for signal termination (stderr=%q)", code, stderr.String())
		}
		errOut := stderr.String()
		if errOut == "" || !strings.Contains(errOut, "terminated by signal") {
			t.Fatalf("expected non-empty signal diagnostic on stderr, got %q", errOut)
		}
	})
}

func TestProfileUseSyncsAgentFrontmatterInInitializedWorkspace(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	code, _, errOut := runCLI(t, dir, "init")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d err=%q", code, errOut)
	}

	profs, err := config.LoadProfiles(dir)
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	ds := profs.Profiles["deepseek-hybrid"]
	ds.Roles[config.RoleOrchestrator] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-medium"}
	ds.Roles["explore"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-low"}
	ds.Roles["worker"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "claude-sonnet-4-6"}
	profs.Profiles["deepseek-hybrid"] = ds
	if err := config.SaveProfiles(dir, profs); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	code, out, errOut := runCLI(t, dir, "profile", "use", "deepseek-hybrid")
	if code != 0 || errOut != "" || !strings.Contains(out, "deepseek-hybrid") {
		t.Fatalf("profile use deepseek-hybrid => code=%d out=%q err=%q", code, out, errOut)
	}

	orchBytes, err := os.ReadFile(filepath.Join(dir, ".agents", "agents", "odd-orchestrator.md"))
	if err != nil {
		t.Fatalf("read odd-orchestrator.md: %v", err)
	}
	orchFM, _, err := assets.ParseFrontmatter(orchBytes)
	if err != nil {
		t.Fatalf("ParseFrontmatter orchestrator: %v", err)
	}
	if orchFM.Model != "inherit" {
		t.Fatalf("odd-orchestrator.md model = %q, want inherit", orchFM.Model)
	}

	expBytes, err := os.ReadFile(filepath.Join(dir, ".agents", "agents", "gentle-ai-explore.md"))
	if err != nil {
		t.Fatalf("read gentle-ai-explore.md: %v", err)
	}
	expFM, _, err := assets.ParseFrontmatter(expBytes)
	if err != nil {
		t.Fatalf("ParseFrontmatter explore: %v", err)
	}
	if expFM.Model != "flash" {
		t.Fatalf("gentle-ai-explore.md model = %q, want flash", expFM.Model)
	}

	wrkBytes, err := os.ReadFile(filepath.Join(dir, ".agents", "agents", "gentle-ai-worker.md"))
	if err != nil {
		t.Fatalf("read gentle-ai-worker.md: %v", err)
	}
	wrkFM, _, err := assets.ParseFrontmatter(wrkBytes)
	if err != nil {
		t.Fatalf("ParseFrontmatter worker: %v", err)
	}
	if wrkFM.Model != "pro" {
		t.Fatalf("gentle-ai-worker.md model = %q, want pro", wrkFM.Model)
	}

	syncRes, err := installer.Sync(dir, installer.SyncOptions{})
	if err != nil || len(syncRes.Conflicts) != 0 || len(syncRes.Updated) != 0 {
		t.Fatalf("Sync after profile use: res=%+v err=%v", syncRes, err)
	}

	// Error from ApplyActiveProfileModels (symlink escape) must be printed to stderr and return exitError.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.md")
	const sentinel = "---\nname: outside\nmodel: original\n---\n\nbody\n"
	if err := os.WriteFile(outsideFile, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	explorePath := filepath.Join(dir, ".agents", "agents", "gentle-ai-explore.md")
	if err := os.Remove(explorePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, explorePath); err != nil {
		t.Fatal(err)
	}

	code, _, errOut = runCLI(t, dir, "profile", "use", "agy-oauth")
	if code != exitError || errOut == "" {
		t.Fatalf("profile use with symlink escape => code=%d err=%q, want code=%d and stderr error", code, errOut, exitError)
	}
	if got, _ := os.ReadFile(outsideFile); string(got) != sentinel {
		t.Fatalf("external symlink target was mutated: %q", string(got))
	}
}

func TestLaunchModelInjection(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	origLookPath := lookPath
	origRunner := runExternalCmd
	defer func() {
		lookPath = origLookPath
		runExternalCmd = origRunner
	}()

	var gotArgs []string
	lookPath = func(bin string) (string, error) {
		if bin == "agy" {
			return "/usr/local/bin/agy", nil
		}
		return "", errors.New("not found")
	}
	runExternalCmd = func(_ string, _ io.Reader, _, _ io.Writer, _ string, args ...string) int {
		gotArgs = append([]string(nil), args...)
		return 0
	}

	code, _, errOut := runCLI(t, dir, "init")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d err=%q", code, errOut)
	}
	absSettings, err := filepath.Abs(installer.SessionSettingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	// Update active profile orchestrator model to gemini-3.8-flash-high.
	profs, err := config.LoadProfiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	active := profs.Profiles[profs.ActiveProfile]
	active.Roles[config.RoleOrchestrator] = config.RoleRoute{
		Runtime: config.RuntimeAgyNative,
		Model:   "gemini-3.8-flash-high",
	}
	profs.Profiles[profs.ActiveProfile] = active
	if err := config.SaveProfiles(dir, profs); err != nil {
		t.Fatal(err)
	}

	// 1. Default odd-orchestrator without --model injects --model from active profile.
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 || errOut != "" {
		t.Fatalf("launch => code=%d err=%q", code, errOut)
	}
	wantInjected := []string{"--agent", "odd-orchestrator", "--model", "gemini-3.8-flash-high", "--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantInjected) {
		t.Fatalf("launch injected args = %v, want %v", gotArgs, wantInjected)
	}

	// 2. Explicit --model <id> in extraArgs suppresses injection.
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch", "--", "--model", "flash", "-p", "hi")
	if code != 0 || errOut != "" {
		t.Fatalf("launch with --model => code=%d err=%q", code, errOut)
	}
	wantExplicitSpace := []string{"--agent", "odd-orchestrator", "--settings", absSettings, "--model", "flash", "-p", "hi"}
	if !reflect.DeepEqual(gotArgs, wantExplicitSpace) {
		t.Fatalf("launch with --model args = %v, want %v", gotArgs, wantExplicitSpace)
	}

	// 3. Explicit --model=<id> in extraArgs suppresses injection.
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch", "--", "--model=claude-sonnet-4-6")
	if code != 0 || errOut != "" {
		t.Fatalf("launch with --model= => code=%d err=%q", code, errOut)
	}
	wantExplicitEq := []string{"--agent", "odd-orchestrator", "--settings", absSettings, "--model=claude-sonnet-4-6"}
	if !reflect.DeepEqual(gotArgs, wantExplicitEq) {
		t.Fatalf("launch with --model= args = %v, want %v", gotArgs, wantExplicitEq)
	}

	// 4. --no-agent suppresses injection.
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch", "--no-agent")
	if code != 0 || errOut != "" {
		t.Fatalf("launch --no-agent => code=%d err=%q", code, errOut)
	}
	wantNoAgent := []string{"--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantNoAgent) {
		t.Fatalf("launch --no-agent args = %v, want %v", gotArgs, wantNoAgent)
	}

	// 5. Custom --agent=<other> suppresses injection.
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch", "--agent=custom-agent")
	if code != 0 || errOut != "" {
		t.Fatalf("launch --agent=custom-agent => code=%d err=%q", code, errOut)
	}
	wantCustomAgent := []string{"--agent", "custom-agent", "--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantCustomAgent) {
		t.Fatalf("launch --agent=custom-agent args = %v, want %v", gotArgs, wantCustomAgent)
	}

	// 6. orchestrator model == "inherit" suppresses injection.
	active.Roles[config.RoleOrchestrator] = config.RoleRoute{
		Runtime: config.RuntimeAgyNative,
		Model:   "inherit",
	}
	profs.Profiles[profs.ActiveProfile] = active
	if err := config.SaveProfiles(dir, profs); err != nil {
		t.Fatal(err)
	}
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 || errOut != "" {
		t.Fatalf("launch inherit => code=%d err=%q", code, errOut)
	}
	wantInherit := []string{"--agent", "odd-orchestrator", "--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantInherit) {
		t.Fatalf("launch inherit args = %v, want %v", gotArgs, wantInherit)
	}

	// 7. Missing profiles.json suppresses injection cleanly.
	if err := os.Remove(config.ProfilesPath(dir)); err != nil {
		t.Fatal(err)
	}
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 || errOut != "" {
		t.Fatalf("launch without profiles.json => code=%d err=%q", code, errOut)
	}
	if !reflect.DeepEqual(gotArgs, wantInherit) {
		t.Fatalf("launch without profiles.json args = %v, want %v", gotArgs, wantInherit)
	}
}

func TestProfileUsePreservesProfilesJSONWhenModelSyncFails(t *testing.T) {
	t.Run("symlink_escape", func(t *testing.T) {
		dir := t.TempDir()
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)

		code, _, errOut := runCLI(t, dir, "init")
		if code != 0 || errOut != "" {
			t.Fatalf("init => code=%d err=%q", code, errOut)
		}

		// Configure deepseek-hybrid with custom agy-native models so switching from agy-oauth
		// attempts to update both odd-orchestrator.md and gentle-ai-explore.md.
		profs, err := config.LoadProfiles(dir)
		if err != nil {
			t.Fatalf("LoadProfiles: %v", err)
		}
		ds := profs.Profiles["deepseek-hybrid"]
		ds.Roles[config.RoleOrchestrator] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-high"}
		ds.Roles["explore"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-low"}
		profs.Profiles["deepseek-hybrid"] = ds
		if err := config.SaveProfiles(dir, profs); err != nil {
			t.Fatalf("SaveProfiles: %v", err)
		}

		beforeProfiles, err := os.ReadFile(config.ProfilesPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		orchPath := filepath.Join(dir, ".agents", "agents", "odd-orchestrator.md")
		beforeOrch, err := os.ReadFile(orchPath)
		if err != nil {
			t.Fatal(err)
		}

		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "outside.md")
		const sentinel = "---\nname: outside\nmodel: original\n---\n\nbody\n"
		if err := os.WriteFile(outsideFile, []byte(sentinel), 0o644); err != nil {
			t.Fatal(err)
		}
		explorePath := filepath.Join(dir, ".agents", "agents", "gentle-ai-explore.md")
		if err := os.Remove(explorePath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, explorePath); err != nil {
			t.Fatal(err)
		}

		code, _, errOut = runCLI(t, dir, "profile", "use", "deepseek-hybrid")
		if code != exitError || errOut == "" {
			t.Fatalf("profile use with symlink escape => code=%d err=%q, want code=%d and stderr error", code, errOut, exitError)
		}

		afterProfiles, err := os.ReadFile(config.ProfilesPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterProfiles, beforeProfiles) {
			t.Fatalf("profiles.json was mutated despite failed model sync:\nbefore:\n%s\nafter:\n%s", beforeProfiles, afterProfiles)
		}
		afterOrch, err := os.ReadFile(orchPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterOrch, beforeOrch) {
			t.Fatalf("odd-orchestrator.md was partially written despite preflight failure")
		}
		if got, _ := os.ReadFile(outsideFile); string(got) != sentinel {
			t.Fatalf("external symlink target mutated: %q", string(got))
		}
	})

	t.Run("corrupted_manifest", func(t *testing.T) {
		dir := t.TempDir()
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)

		code, _, errOut := runCLI(t, dir, "init")
		if code != 0 || errOut != "" {
			t.Fatalf("init => code=%d err=%q", code, errOut)
		}

		beforeProfiles, err := os.ReadFile(config.ProfilesPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(installer.ManifestPath(dir), []byte("{corrupted json"), 0o644); err != nil {
			t.Fatal(err)
		}

		code, _, errOut = runCLI(t, dir, "profile", "use", "deepseek-hybrid")
		if code != exitError || errOut == "" {
			t.Fatalf("profile use with corrupted manifest => code=%d err=%q, want code=%d and stderr error", code, errOut, exitError)
		}

		afterProfiles, err := os.ReadFile(config.ProfilesPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterProfiles, beforeProfiles) {
			t.Fatalf("profiles.json was mutated despite corrupted manifest:\nbefore:\n%s\nafter:\n%s", beforeProfiles, afterProfiles)
		}
	})
}

func TestLaunchModelInjectionEdgeCases(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	origLookPath := lookPath
	origRunner := runExternalCmd
	defer func() {
		lookPath = origLookPath
		runExternalCmd = origRunner
	}()

	var called bool
	var gotArgs []string
	lookPath = func(bin string) (string, error) {
		if bin == "agy" {
			return "/usr/local/bin/agy", nil
		}
		return "", errors.New("not found")
	}
	runExternalCmd = func(_ string, _ io.Reader, _, _ io.Writer, _ string, args ...string) int {
		called = true
		gotArgs = append([]string(nil), args...)
		return 0
	}

	code, _, errOut := runCLI(t, dir, "init")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d err=%q", code, errOut)
	}
	absSettings, err := filepath.Abs(installer.SessionSettingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Explicit --agent odd-orchestrator still injects active profile model.
	profs, err := config.LoadProfiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	active := profs.Profiles[profs.ActiveProfile]
	active.Roles[config.RoleOrchestrator] = config.RoleRoute{
		Runtime: config.RuntimeAgyNative,
		Model:   "gemini-3.8-flash-high",
	}
	profs.Profiles[profs.ActiveProfile] = active
	if err := config.SaveProfiles(dir, profs); err != nil {
		t.Fatal(err)
	}

	called = false
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch", "--agent", "odd-orchestrator")
	if code != 0 || errOut != "" || !called {
		t.Fatalf("launch --agent odd-orchestrator => code=%d err=%q called=%t", code, errOut, called)
	}
	wantExplicitOrch := []string{"--agent", "odd-orchestrator", "--model", "gemini-3.8-flash-high", "--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantExplicitOrch) {
		t.Fatalf("explicit --agent odd-orchestrator args = %v, want %v", gotArgs, wantExplicitOrch)
	}

	// 2. Whitespace-padded " inherit " suppresses --model injection.
	active.Roles[config.RoleOrchestrator] = config.RoleRoute{
		Runtime: config.RuntimeAgyNative,
		Model:   " inherit ",
	}
	profs.Profiles[profs.ActiveProfile] = active
	if err := config.SaveProfiles(dir, profs); err != nil {
		t.Fatal(err)
	}

	called = false
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 || errOut != "" || !called {
		t.Fatalf("launch with padded inherit => code=%d err=%q called=%t", code, errOut, called)
	}
	wantNoModel := []string{"--agent", "odd-orchestrator", "--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantNoModel) {
		t.Fatalf("padded inherit args = %v, want %v", gotArgs, wantNoModel)
	}

	// 3. Invalid profiles.json aborts without invoking agy.
	if err := os.WriteFile(config.ProfilesPath(dir), []byte("{invalid json"), 0o644); err != nil {
		t.Fatal(err)
	}
	called = false
	code, _, errOut = runCLI(t, dir, "launch")
	if code != exitError || errOut == "" {
		t.Fatalf("launch with invalid profiles.json => code=%d err=%q, want code=%d and stderr error", code, errOut, exitError)
	}
	if called {
		t.Fatalf("agy must NOT be invoked when profiles.json is invalid")
	}
}

func TestLaunchEffortInjectionAndProfileShow(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	origLookPath := lookPath
	origRunner := runExternalCmd
	defer func() {
		lookPath = origLookPath
		runExternalCmd = origRunner
	}()

	var gotArgs []string
	lookPath = func(bin string) (string, error) {
		if bin == "agy" {
			return "/usr/local/bin/agy", nil
		}
		return "", errors.New("not found")
	}
	runExternalCmd = func(_ string, _ io.Reader, _, _ io.Writer, _ string, args ...string) int {
		gotArgs = append([]string(nil), args...)
		return 0
	}

	code, _, errOut := runCLI(t, dir, "init")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d err=%q", code, errOut)
	}
	absSettings, err := filepath.Abs(installer.SessionSettingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	// Set orchestrator model=claude-sonnet-4-6, effort=high.
	profs, err := config.LoadProfiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	active := profs.Profiles[profs.ActiveProfile]
	active.Roles[config.RoleOrchestrator] = config.RoleRoute{
		Runtime: config.RuntimeAgyNative,
		Model:   "claude-sonnet-4-6",
		Effort:  "high",
	}
	w := active.Roles["worker"]
	w.Effort = "xhigh"
	active.Roles["worker"] = w
	profs.Profiles[profs.ActiveProfile] = active
	if err := config.SaveProfiles(dir, profs); err != nil {
		t.Fatal(err)
	}

	// 1. profile show includes effort=<val> only for roles with non-empty effort.
	code, showOut, errOut := runCLI(t, dir, "profile", "show")
	if code != 0 || errOut != "" {
		t.Fatalf("profile show => code=%d err=%q", code, errOut)
	}
	if !strings.Contains(showOut, "effort=high") || !strings.Contains(showOut, "effort=xhigh") {
		t.Fatalf("profile show missing effort=<val>:\n%s", showOut)
	}
	for _, line := range strings.Split(showOut, "\n") {
		if strings.Contains(line, "explore ") && strings.Contains(line, "effort=") {
			t.Fatalf("explore has empty effort and should not print effort=: %q", line)
		}
	}

	// 2. Default launch injects --model and --effort.
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 || errOut != "" {
		t.Fatalf("launch => code=%d err=%q", code, errOut)
	}
	wantBoth := []string{"--agent", "odd-orchestrator", "--model", "claude-sonnet-4-6", "--effort", "high", "--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantBoth) {
		t.Fatalf("launch args = %v, want %v", gotArgs, wantBoth)
	}

	// 3. Explicit --model suppresses --model injection but still injects --effort.
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch", "--", "--model", "flash")
	if code != 0 || errOut != "" {
		t.Fatalf("launch -- --model flash => code=%d err=%q", code, errOut)
	}
	wantEffortOnly := []string{"--agent", "odd-orchestrator", "--effort", "high", "--settings", absSettings, "--model", "flash"}
	if !reflect.DeepEqual(gotArgs, wantEffortOnly) {
		t.Fatalf("launch with explicit --model args = %v, want %v", gotArgs, wantEffortOnly)
	}

	// 4. Explicit --effort <val> suppresses --effort injection (still injects --model).
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch", "--", "--effort", "low")
	if code != 0 || errOut != "" {
		t.Fatalf("launch -- --effort low => code=%d err=%q", code, errOut)
	}
	wantModelOnly := []string{"--agent", "odd-orchestrator", "--model", "claude-sonnet-4-6", "--settings", absSettings, "--effort", "low"}
	if !reflect.DeepEqual(gotArgs, wantModelOnly) {
		t.Fatalf("launch with explicit --effort args = %v, want %v", gotArgs, wantModelOnly)
	}

	// 5. Explicit --effort=<val> suppresses --effort injection.
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch", "--", "--effort=medium")
	if code != 0 || errOut != "" {
		t.Fatalf("launch -- --effort=medium => code=%d err=%q", code, errOut)
	}
	wantExplicitEq := []string{"--agent", "odd-orchestrator", "--model", "claude-sonnet-4-6", "--settings", absSettings, "--effort=medium"}
	if !reflect.DeepEqual(gotArgs, wantExplicitEq) {
		t.Fatalf("launch with --effort= args = %v, want %v", gotArgs, wantExplicitEq)
	}

	// 6. --no-agent suppresses --effort injection.
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch", "--no-agent")
	if code != 0 || errOut != "" {
		t.Fatalf("launch --no-agent => code=%d err=%q", code, errOut)
	}
	wantNoAgent := []string{"--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantNoAgent) {
		t.Fatalf("launch --no-agent args = %v, want %v", gotArgs, wantNoAgent)
	}

	// 7. Custom --agent=<other> suppresses --effort injection.
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch", "--agent=custom-agent")
	if code != 0 || errOut != "" {
		t.Fatalf("launch --agent=custom-agent => code=%d err=%q", code, errOut)
	}
	wantCustom := []string{"--agent", "custom-agent", "--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantCustom) {
		t.Fatalf("launch --agent=custom-agent args = %v, want %v", gotArgs, wantCustom)
	}

	// 8. Empty orchestrator effort suppresses --effort injection.
	active.Roles[config.RoleOrchestrator] = config.RoleRoute{
		Runtime: config.RuntimeAgyNative,
		Model:   "inherit",
		Effort:  "",
	}
	profs.Profiles[profs.ActiveProfile] = active
	if err := config.SaveProfiles(dir, profs); err != nil {
		t.Fatal(err)
	}
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 || errOut != "" {
		t.Fatalf("launch empty effort => code=%d err=%q", code, errOut)
	}
	wantDefault := []string{"--agent", "odd-orchestrator", "--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantDefault) {
		t.Fatalf("launch empty effort args = %v, want %v", gotArgs, wantDefault)
	}

	// 9. Effort-suffixed model ID suppresses --effort injection (prevents agy --model/--effort conflict).
	for _, tc := range []struct {
		model  string
		effort string
	}{
		{model: "gemini-3.8-flash-medium", effort: "medium"},
		{model: "gemini-3.8-flash-low", effort: "low"},
		{model: "gemini-4-hydrogen-high", effort: "high"},
		{model: "gemini-4-hydrogen-xhigh", effort: "xhigh"},
		{model: "custom-model-MAX", effort: "max"},
	} {
		active.Roles[config.RoleOrchestrator] = config.RoleRoute{
			Runtime: config.RuntimeAgyNative,
			Model:   tc.model,
			Effort:  tc.effort,
		}
		profs.Profiles[profs.ActiveProfile] = active
		if err := config.SaveProfiles(dir, profs); err != nil {
			t.Fatal(err)
		}
		gotArgs = nil
		code, _, errOut = runCLI(t, dir, "launch")
		if code != 0 || errOut != "" {
			t.Fatalf("launch %s => code=%d err=%q", tc.model, code, errOut)
		}
		wantModelOnly := []string{"--agent", "odd-orchestrator", "--model", tc.model, "--settings", absSettings}
		if !reflect.DeepEqual(gotArgs, wantModelOnly) {
			t.Fatalf("launch %s with effort=%s args = %v, want %v", tc.model, tc.effort, gotArgs, wantModelOnly)
		}
	}

	// 10. inherit + effort=low injects --effort low without --model.
	active.Roles[config.RoleOrchestrator] = config.RoleRoute{
		Runtime: config.RuntimeAgyNative,
		Model:   "inherit",
		Effort:  "low",
	}
	profs.Profiles[profs.ActiveProfile] = active
	if err := config.SaveProfiles(dir, profs); err != nil {
		t.Fatal(err)
	}
	gotArgs = nil
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 || errOut != "" {
		t.Fatalf("launch inherit + effort=low => code=%d err=%q", code, errOut)
	}
	wantInheritEffort := []string{"--agent", "odd-orchestrator", "--effort", "low", "--settings", absSettings}
	if !reflect.DeepEqual(gotArgs, wantInheritEffort) {
		t.Fatalf("launch inherit + effort=low args = %v, want %v", gotArgs, wantInheritEffort)
	}
}

func TestProfileTestAndProvidersUseStoredSecrets(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("DEEPSEEK_API_KEY", "")

	const storedSecret = "sk-cli-stored-secret-42"
	if err := config.SetSecret(fakeHome, "DEEPSEEK_API_KEY", storedSecret); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	t.Setenv("DEEPSEEK_BASE_URL", srv.URL+"/v1")

	code, out, errOut := runCLI(t, dir, "profile", "providers")
	if code != 0 || errOut != "" {
		t.Fatalf("profile providers => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "deepseek") || !strings.Contains(out, "keyStatus=stored") {
		t.Fatalf("expected keyStatus=stored in profile providers output:\n%s", out)
	}
	if strings.Contains(out, storedSecret) {
		t.Fatalf("profile providers leaked stored secret: %q", out)
	}

	code, out, errOut = runCLI(t, dir, "profile", "test", "deepseek")
	if code != 0 || errOut != "" {
		t.Fatalf("profile test deepseek => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "reachable=true") || !strings.Contains(out, "keySource=stored") {
		t.Fatalf("expected reachable=true and keySource=stored, got:\n%s", out)
	}
	if gotAuth != "Bearer "+storedSecret {
		t.Fatalf("Authorization header = %q, want %q", gotAuth, "Bearer "+storedSecret)
	}
	if strings.Contains(out, storedSecret) {
		t.Fatalf("profile test leaked stored secret: %q", out)
	}
}

func TestLaunchWarnsWhenExternalMCPActiveAndUnregistered(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	origLookPath := lookPath
	origRunner := runExternalCmd
	defer func() {
		lookPath = origLookPath
		runExternalCmd = origRunner
	}()
	lookPath = func(bin string) (string, error) {
		if bin == "agy" {
			return "/usr/local/bin/agy", nil
		}
		return "", errors.New("not found")
	}
	runExternalCmd = func(_ string, _ io.Reader, _, _ io.Writer, _ string, _ ...string) int {
		return 0
	}

	code, _, errOut := runCLI(t, dir, "init", "--profile=deepseek-hybrid")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d err=%q", code, errOut)
	}

	// Unregistered external-mcp profile emits single helpful note to stderr before launching agy.
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 {
		t.Fatalf("launch => code=%d err=%q", code, errOut)
	}
	wantNote := `note: active profile "deepseek-hybrid" uses external-mcp roles, but "odd-agy" is not registered in ~/.gemini/config/mcp_config.json. Run "odd-agy permissions enable" or "agy mcp add odd-agy odd-agy mcp" first.` + "\n"
	if errOut != wantNote {
		t.Fatalf("launch warning stderr = %q, want %q", errOut, wantNote)
	}

	// Registering odd-agy silences the warning.
	if _, err := installer.RegisterGlobalMCPServer(fakeHome, "odd-agy"); err != nil {
		t.Fatal(err)
	}
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 || errOut != "" {
		t.Fatalf("launch after registration => code=%d err=%q (want empty stderr)", code, errOut)
	}

	// Malformed global mcp_config.json (err != nil) still emits the stderr note.
	mcpPath := installer.GlobalMCPConfigPath(fakeHome)
	if err := os.WriteFile(mcpPath, []byte(`{"mcpServers": `), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut = runCLI(t, dir, "launch")
	if code != 0 {
		t.Fatalf("launch with invalid mcp_config.json => code=%d err=%q", code, errOut)
	}
	if errOut != wantNote {
		t.Fatalf("launch warning stderr on invalid mcp_config.json = %q, want %q", errOut, wantNote)
	}
}

func TestPermissionsRejectedSymlinkLeavesSettingsUnchanged(t *testing.T) {
	t.Run("enable_mcp_config_symlink_leaves_settings_unchanged", func(t *testing.T) {
		dir := t.TempDir()
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)

		settingsPath := installer.GlobalSettingsPath(fakeHome)
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
			t.Fatal(err)
		}
		const settingsOrig = "{\n  \"theme\": \"dark\"\n}\n"
		if err := os.WriteFile(settingsPath, []byte(settingsOrig), 0o600); err != nil {
			t.Fatal(err)
		}

		outside := t.TempDir()
		outsideMCP := filepath.Join(outside, "outside-mcp.json")
		const mcpSentinel = `{"mcpServers":{"keep":{"command":"x"}}}` + "\n"
		if err := os.WriteFile(outsideMCP, []byte(mcpSentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		mcpPath := installer.GlobalMCPConfigPath(fakeHome)
		if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideMCP, mcpPath); err != nil {
			t.Fatal(err)
		}

		code, _, errOut := runCLI(t, dir, "permissions", "enable")
		if code != exitError || errOut == "" {
			t.Fatalf("permissions enable with mcp_config.json symlink => code=%d err=%q, want exitError", code, errOut)
		}
		if got, _ := os.ReadFile(settingsPath); string(got) != settingsOrig {
			t.Fatalf("settings.json mutated despite mcp_config.json symlink rejection:\ngot:\n%s\nwant:\n%s", string(got), settingsOrig)
		}
		if matches, _ := filepath.Glob(settingsPath + ".odd-agy.bak.*"); len(matches) != 0 {
			t.Fatalf("unexpected settings backups created: %v", matches)
		}
		if got, _ := os.ReadFile(outsideMCP); string(got) != mcpSentinel {
			t.Fatalf("external symlink target mutated: %q", string(got))
		}
	})

	t.Run("disable_mcp_config_symlink_leaves_settings_unchanged", func(t *testing.T) {
		dir := t.TempDir()
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)

		if _, err := installer.GrantGlobalMCPPermissions(fakeHome); err != nil {
			t.Fatal(err)
		}
		settingsPath := installer.GlobalSettingsPath(fakeHome)
		settingsOrig, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatal(err)
		}

		outside := t.TempDir()
		outsideMCP := filepath.Join(outside, "outside-mcp.json")
		const mcpSentinel = `{"mcpServers":{"odd-agy":{"command":"odd-agy","args":["mcp"],"disabled":false}}}` + "\n"
		if err := os.WriteFile(outsideMCP, []byte(mcpSentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		mcpPath := installer.GlobalMCPConfigPath(fakeHome)
		if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideMCP, mcpPath); err != nil {
			t.Fatal(err)
		}

		code, _, errOut := runCLI(t, dir, "permissions", "disable")
		if code != exitError || errOut == "" {
			t.Fatalf("permissions disable with mcp_config.json symlink => code=%d err=%q, want exitError", code, errOut)
		}
		if got, _ := os.ReadFile(settingsPath); !bytes.Equal(got, settingsOrig) {
			t.Fatalf("settings.json mutated despite mcp_config.json symlink rejection:\ngot:\n%s\nwant:\n%s", string(got), string(settingsOrig))
		}
		if got, _ := os.ReadFile(outsideMCP); string(got) != mcpSentinel {
			t.Fatalf("external symlink target mutated: %q", string(got))
		}
	})

	t.Run("enable_gemini_dir_symlink_rejected", func(t *testing.T) {
		dir := t.TempDir()
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)

		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(fakeHome, ".gemini")); err != nil {
			t.Fatal(err)
		}

		code, _, errOut := runCLI(t, dir, "permissions", "enable")
		if code != exitError || errOut == "" {
			t.Fatalf("permissions enable with ~/.gemini symlink => code=%d err=%q, want exitError", code, errOut)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Fatalf("writes escaped through ~/.gemini symlink: %v", entries)
		}
	})

	t.Run("enable_app_config_symlink_leaves_settings_and_mcp_unchanged", func(t *testing.T) {
		dir := t.TempDir()
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)

		settingsPath := installer.GlobalSettingsPath(fakeHome)
		mcpPath := installer.GlobalMCPConfigPath(fakeHome)
		appPath := installer.GlobalAppConfigPath(fakeHome)
		for p, content := range map[string]string{
			settingsPath: "{\n  \"theme\": \"dark\"\n}\n",
			mcpPath:      "{\n  \"mcpServers\": {}\n}\n",
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		outside := t.TempDir()
		outsideApp := filepath.Join(outside, "outside-app.json")
		const appSentinel = `{"plugins":{"keep":true}}` + "\n"
		if err := os.WriteFile(outsideApp, []byte(appSentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideApp, appPath); err != nil {
			t.Fatal(err)
		}

		code, _, errOut := runCLI(t, dir, "permissions", "enable")
		if code != exitError || errOut == "" {
			t.Fatalf("permissions enable with config.json symlink => code=%d err=%q, want exitError", code, errOut)
		}
		if got, _ := os.ReadFile(settingsPath); string(got) != "{\n  \"theme\": \"dark\"\n}\n" {
			t.Fatalf("settings.json mutated despite config.json symlink rejection: %q", string(got))
		}
		if got, _ := os.ReadFile(mcpPath); string(got) != "{\n  \"mcpServers\": {}\n}\n" {
			t.Fatalf("mcp_config.json mutated despite config.json symlink rejection: %q", string(got))
		}
		if got, _ := os.ReadFile(outsideApp); string(got) != appSentinel {
			t.Fatalf("external symlink target mutated: %q", string(got))
		}
	})
}

func TestPermissionsStatusReportsDisabledEngramOwnership(t *testing.T) {
	dir := t.TempDir()

	t.Run("disabled_user_owned_engram", func(t *testing.T) {
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)

		mcpPath := installer.GlobalMCPConfigPath(fakeHome)
		if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{"engram":{"command":"/custom/engram","args":["mcp"],"disabled":true}}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		code, out, errOut := runCLI(t, dir, "permissions", "status")
		if code != 0 || errOut != "" {
			t.Fatalf("permissions status => code=%d out=%q err=%q", code, out, errOut)
		}
		if !strings.Contains(out, "disabled (user-owned)") {
			t.Fatalf("expected 'disabled (user-owned)' in permissions status output:\n%s", out)
		}
	})

	t.Run("disabled_managed_engram", func(t *testing.T) {
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)

		binDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(binDir, "engram"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)

		code, _, errOut := runCLI(t, dir, "permissions", "enable", "--binary=/custom/odd-agy")
		if code != 0 || errOut != "" {
			t.Fatalf("permissions enable => code=%d err=%q", code, errOut)
		}

		mcpPath := installer.GlobalMCPConfigPath(fakeHome)
		if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{"odd-agy":{"command":"/custom/odd-agy","args":["mcp"],"disabled":false},"engram":{"command":"engram","args":["mcp"],"disabled":true}}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		code, out, errOut := runCLI(t, dir, "permissions", "status")
		if code != 0 || errOut != "" {
			t.Fatalf("permissions status => code=%d out=%q err=%q", code, out, errOut)
		}
		if !strings.Contains(out, "disabled (managed)") {
			t.Fatalf("expected 'disabled (managed)' in permissions status output:\n%s", out)
		}
	})
}

func TestEngramPluginWarningsInCLI(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "engram"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	pluginDir := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "plugins", "gentle-ai-engram")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(`{"name":"gentle-ai"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	const secretVal = "secret-cli-plugin-env-xyz"
	if err := os.WriteFile(filepath.Join(pluginDir, "mcp_config.json"), []byte(`{"mcpServers":{"engram":{"command":"engram","args":["mcp"],"env":{"KEY":"`+secretVal+`"}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. permissions status warns with pre-existing wording before global Engram MCP is enabled.
	code, out, errOut := runCLI(t, dir, "permissions", "status")
	if code != 0 || errOut != "" {
		t.Fatalf("permissions status => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "warning: pre-existing Engram MCP plugin(s) detected:") ||
		!strings.Contains(out, "gentle-ai_engram") || !strings.Contains(out, pluginDir) {
		t.Fatalf("expected pre-existing Engram plugin warning in permissions status output:\n%s", out)
	}
	if strings.Contains(out, secretVal) {
		t.Fatalf("permissions status leaked plugin env secret:\n%s", out)
	}

	// 2. init --allow-mcp registers engram, preserves plugin dir, and prints active duplicate plugin warning.
	code, out, errOut = runCLI(t, dir, "init", "--allow-mcp")
	if code != 0 || errOut != "" {
		t.Fatalf("init --allow-mcp => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "warning: duplicate Engram MCP plugin(s) detected:") ||
		!strings.Contains(out, "gentle-ai_engram") || !strings.Contains(out, pluginDir) {
		t.Fatalf("expected duplicate Engram plugin warning in init --allow-mcp output:\n%s", out)
	}
	if _, err := os.Stat(pluginDir); err != nil {
		t.Fatalf("plugin directory deleted by init --allow-mcp: %v", err)
	}

	// 3. permissions enable & allow-mcp print duplicate plugin warning, and permissions status now says duplicate.
	for _, sub := range []string{"enable", "allow-mcp"} {
		code, out, errOut = runCLI(t, dir, "permissions", sub)
		if code != 0 || errOut != "" {
			t.Fatalf("permissions %s => code=%d out=%q err=%q", sub, code, out, errOut)
		}
		if !strings.Contains(out, "warning: duplicate Engram MCP plugin(s) detected:") ||
			!strings.Contains(out, "gentle-ai_engram") || !strings.Contains(out, pluginDir) {
			t.Fatalf("expected duplicate Engram plugin warning in permissions %s output:\n%s", sub, out)
		}
	}
	code, out, errOut = runCLI(t, dir, "permissions", "status")
	if code != 0 || errOut != "" {
		t.Fatalf("permissions status (active) => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "warning: duplicate Engram MCP plugin(s) detected:") {
		t.Fatalf("expected active duplicate Engram plugin warning in permissions status output:\n%s", out)
	}

	// 4. doctor surfaces engram-plugin-collision warning.
	code, out, errOut = runCLI(t, dir, "doctor")
	if code != 0 || errOut != "" {
		t.Fatalf("doctor => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "engram-plugin-collision") || !strings.Contains(out, "gentle-ai_engram") || !strings.Contains(out, pluginDir) {
		t.Fatalf("expected engram-plugin-collision warning in doctor output:\n%s", out)
	}

	// 5. init --allow-mcp without engram on PATH emits pre-existing wording (not active duplicate).
	noEngramBinDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(noEngramBinDir, "agy"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", noEngramBinDir)
	noEngramHome := t.TempDir()
	t.Setenv("HOME", noEngramHome)
	noEngramPluginDir := filepath.Join(noEngramHome, ".gemini", "antigravity-cli", "plugins", "gentle-ai-engram")
	if err := os.MkdirAll(noEngramPluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noEngramPluginDir, "mcp_config.json"), []byte(`{"mcpServers":{"engram":{"command":"engram"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runCLI(t, t.TempDir(), "init", "--allow-mcp")
	if code != 0 || errOut != "" {
		t.Fatalf("init --allow-mcp (no engram) => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "warning: pre-existing Engram MCP plugin(s) detected:") || !strings.Contains(out, noEngramPluginDir) {
		t.Fatalf("expected pre-existing warning when engram not registered, got:\n%s", out)
	}

	// 6. permissions status with EACCES on one plugin root still prints partial detections and surfaces scan error.
	if os.Geteuid() != 0 && runtime.GOOS != "windows" {
		badRoot := filepath.Join(noEngramHome, ".gemini", "config", "plugins")
		if err := os.MkdirAll(badRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(badRoot, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(badRoot, 0o755) })

		code, out, errOut = runCLI(t, dir, "permissions", "status")
		if code != 0 {
			t.Fatalf("permissions status with partial EACCES => code=%d out=%q err=%q", code, out, errOut)
		}
		if !strings.Contains(out, noEngramPluginDir) {
			t.Fatalf("permissions status dropped partial plugin detection %s:\n%s", noEngramPluginDir, out)
		}
		if !strings.Contains(errOut, "warning:") {
			t.Fatalf("permissions status did not surface scan error to stderr: err=%q", errOut)
		}
	}
}

func TestStatuslineCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NO_COLOR", "")

	// Initialize an ODD workspace + git repo.
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/feat/sl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCLI(t, dir, "init", "--delegation=organic", "--profile=agy-oauth")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d err=%q", code, errOut)
	}

	payload, _ := json.Marshal(map[string]any{
		"cwd":                dir,
		"conversation_title": "Build statusline",
		"cost":               map[string]any{"total_usd": 0.12},
	})

	// 1. Default statusline emits ANSI color and trailing newline, exit 0.
	code, out, errOut := runCLIWithIO(t, dir, string(payload), "statusline")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "\x1b[") || !strings.HasSuffix(out, "\n") {
		t.Fatalf("expected ANSI colors and trailing newline, got %q", out)
	}
	if !strings.Contains(out, "organic") || !strings.Contains(out, "feat/sl") || !strings.Contains(out, "$0.12") {
		t.Fatalf("unexpected statusline output: %q", out)
	}

	// 2. --no-color strips ANSI codes.
	code, out, errOut = runCLIWithIO(t, dir, string(payload), "statusline", "--no-color")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline --no-color => code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("--no-color emitted ANSI codes: %q", out)
	}
	wantPlain := "ODD organic · agy-oauth · RDD on · ⎇ feat/sl · $0.12\n"
	if out != wantPlain {
		t.Fatalf("statusline --no-color = %q, want %q", out, wantPlain)
	}

	// 3. NO_COLOR env var disables ANSI codes.
	t.Setenv("NO_COLOR", "1")
	code, out, errOut = runCLIWithIO(t, dir, string(payload), "statusline")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline with NO_COLOR => code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.Contains(out, "\x1b[") || out != wantPlain {
		t.Fatalf("statusline with NO_COLOR = %q, want %q", out, wantPlain)
	}
	t.Setenv("NO_COLOR", "")

	// 4. --title emits plain text window title (zero ANSI codes).
	code, out, errOut = runCLIWithIO(t, dir, string(payload), "statusline", "--title")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline --title => code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("--title emitted ANSI codes: %q", out)
	}
	wantTitle := filepath.Base(dir) + " · Build statusline\n"
	if out != wantTitle {
		t.Fatalf("statusline --title = %q, want %q", out, wantTitle)
	}

	// 5. Malformed JSON stdin returns exit 0 and degrades gracefully using targetCwd.
	code, out, errOut = runCLIWithIO(t, dir, "{malformed json", "statusline", "--no-color")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline malformed stdin => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "ODD organic") || !strings.Contains(out, "⎇ feat/sl") {
		t.Fatalf("expected graceful fallback render on malformed stdin, got %q", out)
	}

	// 6. Help output documents statusline.
	code, helpOut, _ := runCLI(t, dir, "--help")
	if code != 0 || !strings.Contains(helpOut, "statusline") || !strings.Contains(helpOut, "statusline [enable|disable|status]") {
		t.Fatalf("help output missing statusline subcommands:\n%s", helpOut)
	}
}

func TestStatuslineManageCommands(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	// 1. statusline status when disabled
	code, out, errOut := runCLI(t, dir, "statusline", "status")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline status => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "statusline: disabled") || !strings.Contains(out, "settings.json") {
		t.Fatalf("unexpected statusline status output:\n%s", out)
	}

	// 2. statusline enable --with-title --replace-default
	code, out, errOut = runCLI(t, dir, "statusline", "enable", "--with-title", "--replace-default")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline enable => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "enabled") || !strings.Contains(out, "stack_with_default=false") || !strings.Contains(out, "withTitle=true") {
		t.Fatalf("unexpected statusline enable output:\n%s", out)
	}

	st, err := installer.CheckStatusline(fakeHome)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ManagedByOddAgy || !st.Enabled || st.StackWithDefault || !st.TitleManagedByOddAgy || !st.TitleEnabled {
		t.Fatalf("unexpected state after CLI enable: %+v", st)
	}

	// 3. statusline status reflects enabled state
	code, out, errOut = runCLI(t, dir, "statusline", "status")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline status enabled => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "statusline: enabled") || !strings.Contains(out, "title: enabled") {
		t.Fatalf("unexpected statusline status enabled output:\n%s", out)
	}

	// 4. statusline disable
	code, out, errOut = runCLI(t, dir, "statusline", "disable")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline disable => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "disabled") {
		t.Fatalf("unexpected statusline disable output:\n%s", out)
	}
	st, err = installer.CheckStatusline(fakeHome)
	if err != nil {
		t.Fatal(err)
	}
	if st.Configured || st.TitleConfigured {
		t.Fatalf("expected clean state after CLI disable, got %+v", st)
	}

	// 5. Custom conflict blocks enable & disable without --force, succeeds with --force
	settingsPath := installer.GlobalSettingsPath(fakeHome)
	if err := os.WriteFile(settingsPath, []byte(`{"statusLine":{"type":"command","command":"/custom/sl.sh","enabled":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut = runCLI(t, dir, "statusline", "enable")
	if code != exitError || errOut == "" {
		t.Fatalf("statusline enable on custom conflict => code=%d err=%q, want exitError", code, errOut)
	}
	code, _, errOut = runCLI(t, dir, "statusline", "disable")
	if code != exitError || errOut == "" {
		t.Fatalf("statusline disable on custom conflict => code=%d err=%q, want exitError", code, errOut)
	}
	code, _, errOut = runCLI(t, dir, "statusline", "enable", "--force")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline enable --force => code=%d err=%q", code, errOut)
	}
	code, _, errOut = runCLI(t, dir, "statusline", "disable", "--force")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline disable --force => code=%d err=%q", code, errOut)
	}

	// 5b. statusline disable --force preserves custom title; --force --with-title removes both
	if err := os.WriteFile(settingsPath, []byte(`{"statusLine":{"type":"command","command":"/custom/sl.sh","enabled":true},"title":{"type":"command","command":"/custom/title.sh","enabled":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut = runCLI(t, dir, "statusline", "disable", "--force")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline disable --force with custom title => code=%d err=%q", code, errOut)
	}
	st, err = installer.CheckStatusline(fakeHome)
	if err != nil {
		t.Fatal(err)
	}
	if st.Configured || !st.TitleCustomConflict || st.TitleCommand != "/custom/title.sh" {
		t.Fatalf("expected custom title preserved after disable --force, got %+v", st)
	}
	code, _, errOut = runCLI(t, dir, "statusline", "disable", "--with-title")
	if code != exitError || errOut == "" {
		t.Fatalf("statusline disable --with-title without --force on custom title => code=%d err=%q, want exitError", code, errOut)
	}
	code, _, errOut = runCLI(t, dir, "statusline", "disable", "--force", "--with-title")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline disable --force --with-title => code=%d err=%q", code, errOut)
	}
	st, err = installer.CheckStatusline(fakeHome)
	if err != nil {
		t.Fatal(err)
	}
	if st.Configured || st.TitleConfigured {
		t.Fatalf("expected both statusLine and title removed after disable --force --with-title, got %+v", st)
	}

	// 6. Invalid flag / subcommand exits 2
	for _, args := range [][]string{
		{"statusline", "bogus"},
		{"statusline", "enable", "--bogus"},
		{"statusline", "disable", "--bogus"},
		{"statusline", "status", "extra"},
	} {
		code, _, errOut = runCLI(t, dir, args...)
		if code != exitUsage || errOut == "" {
			t.Fatalf("args %v => code=%d err=%q, want exitUsage", args, code, errOut)
		}
	}
}

func TestStatuslineStatusSanitizesEscapes(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	settingsPath := installer.GlobalSettingsPath(fakeHome)
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{
		"statusLine": map[string]any{
			"type":    "command",
			"command": "\x1b[31m/custom/sl.sh\x1b[0m\x1b]0;pwn\x07",
			"enabled": true,
		},
		"title": map[string]any{
			"type":    "command",
			"command": "\x1b[32m/custom/title.sh\x1b]2;evil\x07\x08",
			"enabled": true,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCLI(t, dir, "statusline", "status")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline status => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "command=/custom/sl.sh") || !strings.Contains(out, "command=/custom/title.sh") {
		t.Fatalf("expected sanitized commands in output, got:\n%s", out)
	}
	for _, forbidden := range []string{"\x1b", "\x07", "\x08", "[31m", "[32m", "pwn", "evil"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("statusline status leaked escape/control sequence %q in output:\n%s", forbidden, out)
		}
	}
}

func TestStatuslinePricesCommands(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	// 1. --help documents init-prices and update-prices
	code, helpOut, _ := runCLI(t, dir, "--help")
	if code != 0 || !strings.Contains(helpOut, "statusline init-prices") || !strings.Contains(helpOut, "statusline update-prices [--url <url> | --file <path>]") {
		t.Fatalf("help output missing statusline prices commands:\n%s", helpOut)
	}

	// 2. statusline init-prices creates odd-agy-prices.json
	code, out, errOut := runCLI(t, dir, "statusline", "init-prices")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline init-prices => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "statusline prices initialized (path=") || !strings.Contains(out, "catalog=") || !strings.Contains(out, "aliases=") || !strings.Contains(out, "overrides=0)") {
		t.Fatalf("unexpected init-prices output: %q", out)
	}

	// Re-running init-prices writes backup=...
	code, out, errOut = runCLI(t, dir, "statusline", "init-prices")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline init-prices rerun => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "backup=") {
		t.Fatalf("expected backup= on init-prices rerun, got: %q", out)
	}

	// 3. statusline update-prices --file <path>
	ltFile := filepath.Join(t.TempDir(), "litellm.json")
	if err := os.WriteFile(ltFile, []byte(`{
  "cli-file-model": {
    "input_cost_per_token": 2e-6,
    "output_cost_per_token": 8e-6
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runCLI(t, dir, "statusline", "update-prices", "--file", ltFile)
	if code != 0 || errOut != "" {
		t.Fatalf("statusline update-prices --file => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "statusline prices updated (path=") || !strings.Contains(out, "updated=1") || !strings.Contains(out, "backup=") {
		t.Fatalf("unexpected update-prices --file output: %q", out)
	}

	// --file=<path> form
	code, out, errOut = runCLI(t, dir, "statusline", "update-prices", "--file="+ltFile)
	if code != 0 || errOut != "" || !strings.Contains(out, "updated=1") {
		t.Fatalf("statusline update-prices --file= => code=%d out=%q err=%q", code, out, errOut)
	}

	// 4. statusline update-prices --url <url> and --url=<url>
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
  "anthropic": {
    "models": {
      "cli-url-model": { "cost": { "input": 3.0, "output": 15.0 } }
    }
  }
}`))
	}))
	defer srv.Close()

	code, out, errOut = runCLI(t, dir, "statusline", "update-prices", "--url", srv.URL+"/api.json")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline update-prices --url => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "statusline prices updated (path=") || !strings.Contains(out, "source="+srv.URL+"/api.json") || !strings.Contains(out, "updated=1") {
		t.Fatalf("unexpected update-prices --url output: %q", out)
	}

	code, out, errOut = runCLI(t, dir, "statusline", "update-prices", "--url="+srv.URL+"/api.json")
	if code != 0 || errOut != "" || !strings.Contains(out, "updated=1") {
		t.Fatalf("statusline update-prices --url= => code=%d out=%q err=%q", code, out, errOut)
	}

	// 5. Invalid flags & conflicting flags rejected
	for _, args := range [][]string{
		{"statusline", "init-prices", "--extra"},
		{"statusline", "init-prices", "extra"},
		{"statusline", "update-prices", "--bogus"},
		{"statusline", "update-prices", "positional"},
		{"statusline", "update-prices", "--url"},
		{"statusline", "update-prices", "--file"},
		{"statusline", "update-prices", "--url="},
		{"statusline", "update-prices", "--file="},
	} {
		code, _, errOut = runCLI(t, dir, args...)
		if code != exitUsage || errOut == "" {
			t.Fatalf("args %v => code=%d err=%q, want exitUsage", args, code, errOut)
		}
	}

	// Conflicting --url and --file returns non-zero error
	code, _, errOut = runCLI(t, dir, "statusline", "update-prices", "--url", srv.URL, "--file", ltFile)
	if code == 0 || errOut == "" {
		t.Fatalf("conflicting --url and --file should fail, got code=%d err=%q", code, errOut)
	}

	// 6. Regression: error stderr sanitizes escape/control sequences and redacts URL credentials/queries.
	code, _, errOut = runCLI(t, dir, "statusline", "update-prices", "--file", "/tmp/missing\x1b[31m\x07.json")
	if code == 0 || errOut == "" {
		t.Fatalf("missing --file should fail, got code=%d err=%q", code, errOut)
	}
	for _, forbidden := range []string{"\x1b", "\x07"} {
		if strings.Contains(errOut, forbidden) {
			t.Fatalf("update-prices --file stderr leaked %q: %q", forbidden, errOut)
		}
	}

	code, _, errOut = runCLI(t, dir, "statusline", "update-prices", "--url", "http://user:secretpass@127.0.0.1:1/api.json?token=leak")
	if code == 0 || errOut == "" {
		t.Fatalf("unreachable --url should fail, got code=%d err=%q", code, errOut)
	}
	for _, forbidden := range []string{"secretpass", "user", "token=leak", "\x1b", "\x07"} {
		if strings.Contains(errOut, forbidden) {
			t.Fatalf("update-prices --url stderr leaked %q: %q", forbidden, errOut)
		}
	}

	// Also verify enable/disable/status/init-prices sanitize error output on stderr.
	evilHome := filepath.Join(t.TempDir(), "home\x1b[31m\x07")
	evilCfgDir := filepath.Join(evilHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(evilCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilCfgDir, "settings.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilCfgDir, "odd-agy-prices.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", evilHome)
	for _, sub := range [][]string{
		{"statusline", "status"},
		{"statusline", "enable"},
		{"statusline", "disable"},
		{"statusline", "init-prices"},
	} {
		code, _, errOut = runCLI(t, dir, sub...)
		if code == 0 || errOut == "" {
			t.Fatalf("%v should fail on corrupt files, got code=%d err=%q", sub, code, errOut)
		}
		for _, forbidden := range []string{"\x1b", "\x07"} {
			if strings.Contains(errOut, forbidden) {
				t.Fatalf("%v stderr leaked %q: %q", sub, forbidden, errOut)
			}
		}
	}
}

func TestStatuslineCheckPriceCommand(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	// 1. --help documents statusline check-price <model>
	code, helpOut, _ := runCLI(t, dir, "--help")
	if code != 0 || !strings.Contains(helpOut, "statusline check-price <model>") {
		t.Fatalf("help output missing statusline check-price:\n%s", helpOut)
	}

	// 2. Exact built-in match with cacheRead > 0
	code, out, errOut := runCLI(t, dir, "statusline", "check-price", "Gemini 4 Neon (High)")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline check-price Gemini 4 Neon (High) => code=%d out=%q err=%q", code, out, errOut)
	}
	wantNeon := "model=Gemini 4 Neon (High) matched=gemini-4-neon source=builtin input=$3.00/1M output=$15.00/1M cacheRead=$0.15/1M\n"
	if out != wantNeon {
		t.Fatalf("check-price output = %q, want %q", out, wantNeon)
	}

	// 3. Sub-cent cacheRead formatting
	code, out, errOut = runCLI(t, dir, "statusline", "check-price", "deepseek-v4-flash")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline check-price deepseek-v4-flash => code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "matched=deepseek-v4-flash") || !strings.Contains(out, "input=$0.15/1M") || !strings.Contains(out, "output=$0.60/1M") || !strings.Contains(out, "cacheRead=$0.003/1M") {
		t.Fatalf("unexpected deepseek-v4-flash output: %q", out)
	}

	// 4. Custom override with cacheRead == 0 omits cacheRead=
	pPath := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "odd-agy-prices.json")
	if err := os.MkdirAll(filepath.Dir(pPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pPath, []byte(`{"schemaVersion":1,"prices":{"custom-zero-cache":{"inputPer1M":4.5,"outputPer1M":18.0}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runCLI(t, dir, "statusline", "check-price", "custom-zero-cache")
	if code != 0 || errOut != "" {
		t.Fatalf("statusline check-price custom-zero-cache => code=%d out=%q err=%q", code, out, errOut)
	}
	wantCustom := "model=custom-zero-cache matched=custom-zero-cache source=override input=$4.50/1M output=$18.00/1M\n"
	if out != wantCustom {
		t.Fatalf("check-price custom output = %q, want %q", out, wantCustom)
	}

	// 5. Unknown model exits 1 and sanitizes ANSI/control chars
	code, out, errOut = runCLI(t, dir, "statusline", "check-price", "gemini-9\x1b[31m-ultra\x07")
	if code != exitError || out != "" || errOut == "" {
		t.Fatalf("check-price unknown => code=%d out=%q err=%q, want exitError=%d", code, out, errOut, exitError)
	}
	if !strings.Contains(errOut, "gemini-9-ultra") {
		t.Fatalf("expected sanitized model name in stderr, got %q", errOut)
	}
	for _, forbidden := range []string{"\x1b", "\x07"} {
		if strings.Contains(errOut, forbidden) {
			t.Fatalf("check-price stderr leaked %q: %q", forbidden, errOut)
		}
	}

	// 6. Missing or extra arguments exit 2 (exitUsage)
	for _, args := range [][]string{
		{"statusline", "check-price"},
		{"statusline", "check-price", "   "},
		{"statusline", "check-price", "a", "b"},
	} {
		code, _, errOut = runCLI(t, dir, args...)
		if code != exitUsage || errOut == "" {
			t.Fatalf("args %v => code=%d err=%q, want exitUsage=%d", args, code, errOut, exitUsage)
		}
	}
}

func TestSidebarCommand(t *testing.T) {
	dir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("NO_COLOR", "")

	origFetchUsage := fetchSidebarUsage
	defer func() { fetchSidebarUsage = origFetchUsage }()

	fetchCalls := 0
	frac80 := 0.80
	frac45 := 0.45
	fetchSidebarUsage = func(_ context.Context) sidebar.UsageSection {
		fetchCalls++
		return sidebar.UsageSection{
			Available: true,
			Groups: []sidebar.UsageGroup{
				{
					Name: "Gemini",
					Buckets: []sidebar.UsageBucket{
						{ID: "g-5h", Name: "5h", Window: "5h", RemainingFraction: &frac80},
						{ID: "g-wk", Name: "weekly", Window: "weekly", RemainingFraction: &frac45},
					},
				},
			},
			CreditsAvailable: true,
			RemainingCredits: 125.5,
		}
	}

	code, _, errOut := runCLI(t, dir, "init", "--profile=agy-oauth")
	if code != 0 || errOut != "" {
		t.Fatalf("init => code=%d err=%q", code, errOut)
	}

	sessionUUID := "11111111-2222-3333-4444-555555555555"

	// 1. --once --no-color renders clean frame with zero ANSI escapes including AGY USAGE
	code, out, errOut := runCLI(t, dir, "sidebar", "--once", "--no-color", "--width", "44", "--session", sessionUUID, "--interval", "500ms")
	if code != 0 || errOut != "" {
		t.Fatalf("sidebar --once => code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("sidebar --once --no-color emitted ANSI escapes:\n%q", out)
	}
	for _, want := range []string{"AGENTS", "CHANGES", "TASKS & RDD", "STATS", "INTEGRATIONS", "AGY USAGE", "Gemini", "80%", "45%", "AI credits", "125.5", "agy-oauth"} {
		if !strings.Contains(out, want) {
			t.Fatalf("sidebar --once missing %q:\n%s", want, out)
		}
	}
	if fetchCalls != 1 {
		t.Fatalf("fetchCalls after --once = %d, want 1", fetchCalls)
	}

	// 2. NO_COLOR env var honored by --once
	t.Setenv("NO_COLOR", "1")
	code, out, errOut = runCLI(t, dir, "sidebar", "--once")
	if code != 0 || errOut != "" {
		t.Fatalf("sidebar --once with NO_COLOR => code=%d err=%q", code, errOut)
	}
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("sidebar --once with NO_COLOR emitted ANSI escapes:\n%q", out)
	}
	t.Setenv("NO_COLOR", "")

	// 3. --json outputs valid pretty JSON Snapshot including usage groups, buckets, credits
	code, out, errOut = runCLI(t, dir, "sidebar", "--json", "--session="+sessionUUID)
	if code != 0 || errOut != "" {
		t.Fatalf("sidebar --json => code=%d out=%q err=%q", code, out, errOut)
	}
	var snap sidebar.Snapshot
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatalf("sidebar --json invalid JSON: %v\n%s", err, out)
	}
	if !snap.IsODDWorkspace || snap.ActiveProfile != "agy-oauth" || snap.Stats.SessionID != sessionUUID {
		t.Fatalf("unexpected sidebar --json snapshot: %+v", snap)
	}
	if !snap.Usage.Available || len(snap.Usage.Groups) != 1 || len(snap.Usage.Groups[0].Buckets) != 2 || snap.Usage.RemainingCredits != 125.5 {
		t.Fatalf("unexpected sidebar --json usage: %+v", snap.Usage)
	}

	// 3b. --no-usage skips fetcher in --once and --json
	callsBeforeNoUsage := fetchCalls
	code, out, errOut = runCLI(t, dir, "sidebar", "--once", "--no-usage", "--no-color")
	if code != 0 || errOut != "" {
		t.Fatalf("sidebar --once --no-usage => code=%d out=%q err=%q", code, out, errOut)
	}
	if fetchCalls != callsBeforeNoUsage {
		t.Fatalf("--once --no-usage invoked usage fetcher (%d -> %d)", callsBeforeNoUsage, fetchCalls)
	}
	if !strings.Contains(out, "AGY USAGE") || !strings.Contains(out, "Disabled (--no-usage)") {
		t.Fatalf("--once --no-usage missing disabled usage section:\n%s", out)
	}

	code, out, errOut = runCLI(t, dir, "sidebar", "--json", "--no-usage", "--session="+sessionUUID)
	if code != 0 || errOut != "" {
		t.Fatalf("sidebar --json --no-usage => code=%d out=%q err=%q", code, out, errOut)
	}
	if fetchCalls != callsBeforeNoUsage {
		t.Fatalf("--json --no-usage invoked usage fetcher (%d -> %d)", callsBeforeNoUsage, fetchCalls)
	}
	var noUsageSnap sidebar.Snapshot
	if err := json.Unmarshal([]byte(out), &noUsageSnap); err != nil {
		t.Fatalf("sidebar --json --no-usage invalid JSON: %v\n%s", err, out)
	}
	if noUsageSnap.Usage.Available || len(noUsageSnap.Usage.Groups) != 0 {
		t.Fatalf("expected empty usage in --json --no-usage, got %+v", noUsageSnap.Usage)
	}

	// 4. Invalid --session UUID rejected with exitUsage
	for _, args := range [][]string{
		{"sidebar", "--session", "not-a-uuid"},
		{"sidebar", "--session=../bad"},
		{"sidebar", "--session"},
	} {
		code, _, errOut = runCLI(t, dir, args...)
		if code != exitUsage || errOut == "" {
			t.Fatalf("args %v => code=%d err=%q, want exitUsage", args, code, errOut)
		}
	}

	// 5. Invalid --interval duration rejected with exitUsage
	for _, args := range [][]string{
		{"sidebar", "--interval", "bogus"},
		{"sidebar", "--interval=0s"},
		{"sidebar", "--interval=-1s"},
		{"sidebar", "--interval"},
	} {
		code, _, errOut = runCLI(t, dir, args...)
		if code != exitUsage || errOut == "" {
			t.Fatalf("args %v => code=%d err=%q, want exitUsage", args, code, errOut)
		}
	}

	// 6. Unknown flags, invalid width, positional args, conflicting --once --json rejected with exitUsage
	for _, args := range [][]string{
		{"sidebar", "--bogus"},
		{"sidebar", "positional"},
		{"sidebar", "--width", "abc"},
		{"sidebar", "--width=0"},
		{"sidebar", "--width"},
		{"sidebar", "--once", "--json"},
	} {
		code, _, errOut = runCLI(t, dir, args...)
		if code != exitUsage || errOut == "" {
			t.Fatalf("args %v => code=%d err=%q, want exitUsage", args, code, errOut)
		}
	}

	// 7. Interactive mode calls runSidebarTUI with parsed options (and UsageFetcher wired)
	origSidebar := runSidebarTUI
	defer func() { runSidebarTUI = origSidebar }()
	var gotOpts sidebar.TUIOptions
	called := false
	runSidebarTUI = func(opts sidebar.TUIOptions) error {
		called = true
		gotOpts = opts
		return nil
	}
	code, _, errOut = runCLI(t, dir, "sidebar", "--session", sessionUUID, "--interval=750ms", "--no-color")
	if code != 0 || errOut != "" || !called {
		t.Fatalf("interactive sidebar => code=%d err=%q called=%t", code, errOut, called)
	}
	if gotOpts.Workspace != dir || gotOpts.SessionID != sessionUUID || gotOpts.Interval.Milliseconds() != 750 || !gotOpts.NoColor || gotOpts.DisableUsage || gotOpts.UsageFetcher == nil {
		t.Fatalf("unexpected TUIOptions passed to runSidebarTUI: %+v", gotOpts)
	}

	// 7b. Interactive mode with --no-usage sets DisableUsage=true and omits UsageFetcher
	called = false
	gotOpts = sidebar.TUIOptions{}
	code, _, errOut = runCLI(t, dir, "sidebar", "--no-usage")
	if code != 0 || errOut != "" || !called {
		t.Fatalf("interactive sidebar --no-usage => code=%d err=%q called=%t", code, errOut, called)
	}
	if !gotOpts.DisableUsage || gotOpts.UsageFetcher != nil {
		t.Fatalf("expected DisableUsage=true and nil UsageFetcher, got %+v", gotOpts)
	}

	// 8. --help contains sidebar and --no-usage
	code, helpOut, _ := runCLI(t, dir, "--help")
	if code != 0 || !strings.Contains(helpOut, "sidebar") || !strings.Contains(helpOut, "--no-usage") {
		t.Fatalf("help output missing sidebar or --no-usage:\n%s", helpOut)
	}
}


