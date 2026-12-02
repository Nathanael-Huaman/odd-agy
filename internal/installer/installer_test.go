package installer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Nathanael-Huaman/odd-agy/internal/assets"
	"github.com/Nathanael-Huaman/odd-agy/internal/config"
	"github.com/Nathanael-Huaman/odd-agy/internal/version"
)

func fakeLookPath(found map[string]string) func(string) (string, error) {
	return func(name string) (string, error) {
		if p, ok := found[name]; ok {
			return p, nil
		}
		return "", errors.New("executable file not found in $PATH")
	}
}

func fakeLookupEnv(vars map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := vars[k]
		return v, ok
	}
}

func sha256Prefixed(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestInitCreatesAssetsConfigAndMergesHooksAndMCP(t *testing.T) {
	ws := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	// Pre-populate user hooks.json and mcp_config.json with custom entries.
	agentsDir := filepath.Join(ws, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}

	userHooks := map[string]any{
		"user-custom-hook": map[string]any{
			"Stop": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{"type": "command", "command": "echo user-stop"},
					},
				},
			},
		},
	}
	writeJSONFile(t, filepath.Join(agentsDir, "hooks.json"), userHooks)

	userMCP := map[string]any{
		"customTopField": "keep-me",
		"mcpServers": map[string]any{
			"user-server": map[string]any{
				"command": "npx",
				"args":    []string{"-y", "my-mcp"},
			},
		},
	}
	writeJSONFile(t, filepath.Join(agentsDir, "mcp_config.json"), userMCP)

	res, err := Init(ws, InitOptions{
		LookPath: fakeLookPath(map[string]string{
			"agy":    "/usr/local/bin/agy",
			"engram": "/usr/local/bin/engram",
		}),
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	if len(res.InstalledFiles) == 0 {
		t.Fatalf("expected installed asset files, got 0")
	}

	// Verify ~/.gemini/ was never created or touched.
	if _, err := os.Stat(filepath.Join(fakeHome, ".gemini")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ~/.gemini not to exist, got err=%v", err)
	}

	// Verify all embedded assets were written.
	allAssets, err := assets.All()
	if err != nil {
		t.Fatalf("assets.All: %v", err)
	}
	for _, af := range allAssets {
		diskPath := filepath.Join(ws, ".agents", filepath.FromSlash(af.RelPath))
		got, err := os.ReadFile(diskPath)
		if err != nil {
			t.Fatalf("missing installed asset %s: %v", diskPath, err)
		}
		if string(got) != string(af.Content) {
			t.Fatalf("installed asset %s content mismatch", af.RelPath)
		}
	}

	// Verify default config.json and profiles.json.
	cfg, err := config.LoadConfig(ws)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.DelegationMode != config.DelegationModeFull {
		t.Errorf("DelegationMode = %q, want %q", cfg.DelegationMode, config.DelegationModeFull)
	}
	if cfg.InstallMode != config.InstallModeLocal {
		t.Errorf("InstallMode = %q, want %q", cfg.InstallMode, config.InstallModeLocal)
	}
	if cfg.BinaryCommand != "./node_modules/.bin/odd-agy" {
		t.Errorf("BinaryCommand = %q, want ./node_modules/.bin/odd-agy", cfg.BinaryCommand)
	}
	if !cfg.RDDEnabled {
		t.Errorf("RDDEnabled = false, want true")
	}

	profCfg, err := config.LoadProfiles(ws)
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	if profCfg.ActiveProfile != "agy-oauth" {
		t.Errorf("ActiveProfile = %q, want agy-oauth", profCfg.ActiveProfile)
	}

	// Verify .agents/hooks.json schema and preservation of user hook.
	hooksDoc := readJSONFile(t, filepath.Join(agentsDir, "hooks.json"))
	if _, ok := hooksDoc["user-custom-hook"]; !ok {
		t.Fatalf("expected user-custom-hook to be preserved in hooks.json")
	}
	oddHooks, ok := hooksDoc["odd-agy"].(map[string]any)
	if !ok {
		t.Fatalf("expected odd-agy hook map in hooks.json, got %T", hooksDoc["odd-agy"])
	}
	wantEvents := map[string]struct {
		matcher string
		cmd     string
	}{
		"SessionStart": {
			cmd: "./node_modules/.bin/odd-agy hook SessionStart",
		},
		"PreToolUse": {
			matcher: "write_to_file|replace_file_content|multi_replace_file_content|invoke_subagent|send_message|run_command|view_file|mcp_odd-agy_.*|odd-agy/.*|McpOdd-agy.*|mcp_engram_.*|engram/.*|McpEngram.*|call_mcp_tool",
			cmd:     "./node_modules/.bin/odd-agy hook PreToolUse",
		},
		"PostToolUse": {
			matcher: "write_to_file|replace_file_content|multi_replace_file_content|invoke_subagent|run_command|ask_question",
			cmd:     "./node_modules/.bin/odd-agy hook PostToolUse",
		},
		"PreInvocation": {
			cmd: "./node_modules/.bin/odd-agy hook PreInvocation",
		},
		"Stop": {
			cmd: "./node_modules/.bin/odd-agy hook Stop",
		},
	}
	for event, want := range wantEvents {
		entries, ok := oddHooks[event].([]any)
		if !ok || len(entries) != 1 {
			t.Fatalf("hooks.json event %s: got %#v, want 1 entry", event, oddHooks[event])
		}
		entry, ok := entries[0].(map[string]any)
		if !ok {
			t.Fatalf("hooks.json event %s entry not object", event)
		}
		if want.matcher != "" {
			if gotMatcher, _ := entry["matcher"].(string); gotMatcher != want.matcher {
				t.Errorf("hooks.json %s matcher = %q, want %q", event, gotMatcher, want.matcher)
			}
			if event == "PreToolUse" {
				gotMatcher, _ := entry["matcher"].(string)
				for _, sub := range []string{"odd-agy/.*", "mcp_odd-agy_.*", "McpOdd-agy.*", "engram/.*", "mcp_engram_.*", "McpEngram.*", "call_mcp_tool"} {
					if !strings.Contains(gotMatcher, sub) {
						t.Errorf("hooks.json PreToolUse matcher %q missing %q", gotMatcher, sub)
					}
				}
			}
			innerHooks, ok := entry["hooks"].([]any)
			if !ok || len(innerHooks) != 1 {
				t.Fatalf("hooks.json %s inner hooks invalid: %#v", event, entry["hooks"])
			}
			h0 := innerHooks[0].(map[string]any)
			if h0["type"] != "command" || h0["command"] != want.cmd {
				t.Errorf("hooks.json %s command = %#v, want type=command command=%q", event, h0, want.cmd)
			}
		} else {
			if _, hasMatcher := entry["matcher"]; hasMatcher {
				t.Errorf("hooks.json %s unexpectedly has matcher", event)
			}
			if _, hasHooks := entry["hooks"]; hasHooks {
				t.Errorf("hooks.json %s unexpectedly has nested hooks wrapper: %#v", event, entry["hooks"])
			}
			if entry["type"] != "command" || entry["command"] != want.cmd {
				t.Errorf("hooks.json %s command = %#v, want type=command command=%q", event, entry, want.cmd)
			}
		}
	}

	// Verify .agents/mcp_config.json schema and preservation of user MCP server.
	mcpDoc := readJSONFile(t, filepath.Join(agentsDir, "mcp_config.json"))
	if mcpDoc["customTopField"] != "keep-me" {
		t.Errorf("customTopField lost from mcp_config.json")
	}
	servers := mcpDoc["mcpServers"].(map[string]any)
	if _, ok := servers["user-server"]; !ok {
		t.Fatalf("user-server lost from mcp_config.json")
	}
	oddMCP, ok := servers["odd-agy"].(map[string]any)
	if !ok {
		t.Fatalf("odd-agy missing from mcp_config.json")
	}
	if oddMCP["command"] != "./node_modules/.bin/odd-agy" {
		t.Errorf("odd-agy mcp command = %v", oddMCP["command"])
	}
	if oddMCP["timeoutSeconds"] != float64(600) {
		t.Errorf("odd-agy timeoutSeconds = %v, want 600", oddMCP["timeoutSeconds"])
	}
	toolsMap, ok := oddMCP["tools"].(map[string]any)
	if !ok {
		t.Fatalf("odd-agy tools missing or invalid: %T", oddMCP["tools"])
	}
	if toolsMap["todo"].(map[string]any)["eager"] != true {
		t.Errorf("todo.eager != true")
	}
	if toolsMap["odd_review_assess"].(map[string]any)["eager"] != true {
		t.Errorf("odd_review_assess.eager != true")
	}
	if toolsMap["odd_external_run"].(map[string]any)["background"] != "always" {
		t.Errorf("odd_external_run.background != always")
	}
	if toolsMap["odd_external_continue"].(map[string]any)["background"] != "always" {
		t.Errorf("odd_external_continue.background != always")
	}

	engramMCP, ok := servers["engram"].(map[string]any)
	if !ok {
		t.Fatalf("engram missing from mcp_config.json")
	}
	if engramMCP["command"] != "engram" {
		t.Errorf("engram command = %v, want engram", engramMCP["command"])
	}

	// Verify managed manifest.
	manifest, err := LoadManifest(ws)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if manifest.SchemaVersion != ManifestSchemaVersion {
		t.Errorf("manifest.SchemaVersion = %d, want %d", manifest.SchemaVersion, ManifestSchemaVersion)
	}
	if manifest.Version != version.Version {
		t.Errorf("manifest.Version = %q, want %q", manifest.Version, version.Version)
	}
	if len(manifest.Files) != len(allAssets)+1 {
		t.Errorf("manifest.Files len = %d, want %d", len(manifest.Files), len(allAssets)+1)
	}
	if _, ok := manifest.Files[SessionSettingsRelPath]; !ok {
		t.Errorf("manifest.Files missing %s", SessionSettingsRelPath)
	}
	if !slices.Contains(manifest.ManagedHookKeys, "odd-agy") {
		t.Errorf("manifest.ManagedHookKeys = %v, want odd-agy", manifest.ManagedHookKeys)
	}
	if !slices.Contains(manifest.ManagedMCPKeys, "odd-agy") || !slices.Contains(manifest.ManagedMCPKeys, "engram") {
		t.Errorf("manifest.ManagedMCPKeys = %v, want [odd-agy engram]", manifest.ManagedMCPKeys)
	}
}

func TestInitIdempotentAndPreservesUserConfigUnlessForce(t *testing.T) {
	ws := t.TempDir()
	opts := InitOptions{
		InstallMode:    config.InstallModeStandalone,
		DelegationMode: config.DelegationModeOrganic,
		Profile:        "deepseek-hybrid",
		LookPath:       fakeLookPath(map[string]string{"agy": "/bin/agy"}),
	}
	if _, err := Init(ws, opts); err != nil {
		t.Fatalf("first Init: %v", err)
	}

	// Mutate config and profile by user.
	cfg, err := config.LoadConfig(ws)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.RDDEnabled = false
	if err := config.SaveConfig(ws, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	// Second Init without Force preserves user config.
	if _, err := Init(ws, InitOptions{
		InstallMode:    config.InstallModeLocal,
		DelegationMode: config.DelegationModeFull,
		Profile:        "agy-oauth",
		LookPath:       fakeLookPath(map[string]string{"agy": "/bin/agy"}),
	}); err != nil {
		t.Fatalf("second Init: %v", err)
	}

	cfgAfter, err := config.LoadConfig(ws)
	if err != nil {
		t.Fatalf("LoadConfig after 2nd init: %v", err)
	}
	if cfgAfter.RDDEnabled != false || cfgAfter.DelegationMode != config.DelegationModeOrganic {
		t.Fatalf("second Init overwrote user config without Force: %+v", cfgAfter)
	}
	profAfter, err := config.LoadProfiles(ws)
	if err != nil {
		t.Fatalf("LoadProfiles after 2nd init: %v", err)
	}
	if profAfter.ActiveProfile != "deepseek-hybrid" {
		t.Fatalf("second Init overwrote user profile without Force: %q", profAfter.ActiveProfile)
	}

	// Third Init with Force resets config and profile.
	if _, err := Init(ws, InitOptions{
		InstallMode:    config.InstallModeLocal,
		DelegationMode: config.DelegationModeFull,
		Profile:        "agy-oauth",
		Force:          true,
		LookPath:       fakeLookPath(map[string]string{"agy": "/bin/agy"}),
	}); err != nil {
		t.Fatalf("forced Init: %v", err)
	}
	cfgForced, _ := config.LoadConfig(ws)
	if !cfgForced.RDDEnabled || cfgForced.DelegationMode != config.DelegationModeFull {
		t.Fatalf("forced Init did not reset config: %+v", cfgForced)
	}
	profForced, _ := config.LoadProfiles(ws)
	if profForced.ActiveProfile != "agy-oauth" {
		t.Fatalf("forced Init did not reset profile: %q", profForced.ActiveProfile)
	}
}

func TestInitPreservesExistingUserEngramAndQuotesBinaryWithSpaces(t *testing.T) {
	ws := t.TempDir()
	agentsDir := filepath.Join(ws, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-existing user engram entry with custom args must NOT be touched or claimed by manifest.
	writeJSONFile(t, filepath.Join(agentsDir, "mcp_config.json"), map[string]any{
		"mcpServers": map[string]any{
			"engram": map[string]any{
				"command": "/custom/engram",
				"args":    []string{"mcp", "--port", "9999"},
			},
		},
	})

	_, err := Init(ws, InitOptions{
		InstallMode:      config.InstallModeStandalone,
		BinaryCommand:    "/opt/My Tools/odd-agy",
		IncludeEngramMCP: true,
	})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	hooksDoc := readJSONFile(t, filepath.Join(agentsDir, "hooks.json"))
	oddHooks := hooksDoc["odd-agy"].(map[string]any)
	ss := oddHooks["SessionStart"].([]any)[0].(map[string]any)
	if ss["command"] != "'/opt/My Tools/odd-agy' hook SessionStart" {
		t.Errorf("quoted hook command = %q", ss["command"])
	}

	mcpDoc := readJSONFile(t, filepath.Join(agentsDir, "mcp_config.json"))
	servers := mcpDoc["mcpServers"].(map[string]any)
	engram := servers["engram"].(map[string]any)
	if engram["command"] != "/custom/engram" {
		t.Errorf("user engram overwritten: %v", engram["command"])
	}

	manifest, err := LoadManifest(ws)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(manifest.ManagedMCPKeys, "engram") {
		t.Errorf("manifest claimed user-owned engram key: %v", manifest.ManagedMCPKeys)
	}
}

func TestSyncCleanUpdateRefusalAndForceBackup(t *testing.T) {
	ws := t.TempDir()
	if _, err := Init(ws, InitOptions{
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Simulate an older embedded version of odd-01-core.md on disk matching an older manifest hash,
	// and a deleted agent file.
	ruleRel := ".agents/rules/odd-01-core.md"
	rulePath := filepath.Join(ws, filepath.FromSlash(ruleRel))
	oldContent := []byte("---\ntrigger: always_on\n---\nold content\n")
	if err := os.WriteFile(rulePath, oldContent, 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, err := LoadManifest(ws)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Files[ruleRel] = sha256Prefixed(oldContent)
	manifest.Version = "0.0.1"
	if err := saveManifest(ws, manifest); err != nil {
		t.Fatal(err)
	}

	missingRel := ".agents/agents/gentle-ai-explore.md"
	missingPath := filepath.Join(ws, filepath.FromSlash(missingRel))
	if err := os.Remove(missingPath); err != nil {
		t.Fatal(err)
	}

	// Clean sync should update odd-01-core.md and recreate missing agent.
	syncRes, err := Sync(ws, SyncOptions{})
	if err != nil {
		t.Fatalf("clean Sync failed: %v", err)
	}
	if !slices.Contains(syncRes.Updated, ruleRel) {
		t.Errorf("expected %s in Updated, got %v", ruleRel, syncRes.Updated)
	}
	if !slices.Contains(syncRes.Created, missingRel) {
		t.Errorf("expected %s in Created, got %v", missingRel, syncRes.Created)
	}
	if _, err := os.Stat(missingPath); err != nil {
		t.Fatalf("missing file not recreated: %v", err)
	}

	// Now simulate user editing two files: one modified, one outdated.
	// Without Force, Sync MUST refuse all-or-nothing without touching ANY file.
	editedRel := ".agents/rules/odd-02-orchestrator.md"
	editedPath := filepath.Join(ws, filepath.FromSlash(editedRel))
	userEdits := []byte("---\ntrigger: always_on\n---\n# user custom edits\n")
	if err := os.WriteFile(editedPath, userEdits, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rulePath, oldContent, 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, _ = LoadManifest(ws)
	manifest.Files[ruleRel] = sha256Prefixed(oldContent)
	if err := saveManifest(ws, manifest); err != nil {
		t.Fatal(err)
	}

	refusedRes, err := Sync(ws, SyncOptions{Force: false})
	if err == nil {
		t.Fatalf("expected Sync without Force to fail on user-edited file")
	}
	if !slices.Contains(refusedRes.Conflicts, editedRel) {
		t.Errorf("expected %s in Conflicts, got %v", editedRel, refusedRes.Conflicts)
	}
	// Verify all-or-nothing: rulePath must STILL have oldContent and editedPath must STILL have userEdits.
	if got, _ := os.ReadFile(rulePath); string(got) != string(oldContent) {
		t.Errorf("Sync modified %s despite preflight conflict refusal", ruleRel)
	}
	if got, _ := os.ReadFile(editedPath); string(got) != string(userEdits) {
		t.Errorf("Sync overwrote %s despite conflict refusal", editedRel)
	}

	// With Force: true, Sync backs up editedPath to .agents/odd/.backups/<ts>/ and overwrites cleanly.
	forcedRes, err := Sync(ws, SyncOptions{Force: true})
	if err != nil {
		t.Fatalf("forced Sync failed: %v", err)
	}
	if len(forcedRes.BackedUp) != 1 {
		t.Fatalf("expected 1 backup entry, got %v", forcedRes.BackedUp)
	}
	backupFile := filepath.Join(ws, filepath.FromSlash(forcedRes.BackedUp[0]))
	gotBackup, err := os.ReadFile(backupFile)
	if err != nil {
		t.Fatalf("read backup %s: %v", backupFile, err)
	}
	if string(gotBackup) != string(userEdits) {
		t.Errorf("backup content mismatch: got %q, want %q", string(gotBackup), string(userEdits))
	}
	if !strings.HasPrefix(forcedRes.BackedUp[0], ".agents/odd/.backups/") {
		t.Errorf("unexpected backup location %q", forcedRes.BackedUp[0])
	}
	// Disk file now matches embedded asset.
	allAssets, _ := assets.All()
	for _, af := range allAssets {
		if ".agents/"+af.RelPath == editedRel {
			gotDisk, _ := os.ReadFile(editedPath)
			if string(gotDisk) != string(af.Content) {
				t.Errorf("forced Sync did not restore embedded content for %s", editedRel)
			}
		}
	}
}

func TestDoctorHealthyAndWarningsAndSecretRedaction(t *testing.T) {
	ws := t.TempDir()
	fakeHome := t.TempDir()

	if _, err := Init(ws, InitOptions{
		Profile:        "deepseek-hybrid",
		AllowGlobalMCP: true,
		HomeDir:        fakeHome,
		LookPath: fakeLookPath(map[string]string{
			"agy":    "/bin/agy",
			"engram": "/bin/engram",
		}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	const secretKey = "sk-super-secret-deepseek-value-12345"

	// 1. Healthy green report (with DeepSeek key set -> must NEVER leak secretKey in output).
	report, err := Doctor(ws, DoctorOptions{
		HomeDir: fakeHome,
		LookPath: fakeLookPath(map[string]string{
			"agy":    "/bin/agy",
			"engram": "/bin/engram",
		}),
		LookupEnv: fakeLookupEnv(map[string]string{
			"DEEPSEEK_API_KEY": secretKey,
		}),
	})
	if err != nil {
		t.Fatalf("Doctor healthy: %v", err)
	}
	if report.HasFailures() || report.HasWarnings() {
		t.Fatalf("expected healthy green report, got checks=%+v", report.Checks)
	}
	for _, c := range report.Checks {
		if strings.Contains(c.Detail, secretKey) {
			t.Fatalf("Doctor leaked secret key in check %s: %s", c.Name, c.Detail)
		}
	}

	// 2. Missing engram + global gentle-ai collision + drifted file.
	geminiRulesDir := filepath.Join(fakeHome, ".gemini", "config", "rules")
	if err := os.MkdirAll(geminiRulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(geminiRulesDir, "gentle-ai-core.md"), []byte("# collision"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".gemini", "GEMINI.md"), []byte("<!-- gentle-ai -->\n# old"), 0o644); err != nil {
		t.Fatal(err)
	}

	driftedRule := filepath.Join(ws, ".agents", "rules", "odd-01-core.md")
	originalBytes, _ := os.ReadFile(driftedRule)
	if err := os.WriteFile(driftedRule, append(originalBytes, []byte("\n# drifted\n")...), 0o644); err != nil {
		t.Fatal(err)
	}

	warnReport, err := Doctor(ws, DoctorOptions{
		HomeDir: fakeHome,
		LookPath: fakeLookPath(map[string]string{
			"agy": "/bin/agy",
		}),
		LookupEnv: fakeLookupEnv(nil),
	})
	if err != nil {
		t.Fatalf("Doctor warn: %v", err)
	}

	findCheck := func(name string) Check {
		for _, c := range warnReport.Checks {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("missing check %q in %+v", name, warnReport.Checks)
		return Check{}
	}

	if c := findCheck("engram-cli"); c.Status != CheckWarn {
		t.Errorf("engram-cli status = %q, want warn (%s)", c.Status, c.Detail)
	}
	if c := findCheck("global-collision"); c.Status != CheckWarn {
		t.Errorf("global-collision status = %q, want warn (%s)", c.Status, c.Detail)
	}
	if c := findCheck("managed-files"); c.Status != CheckWarn {
		t.Errorf("managed-files status = %q, want warn (%s)", c.Status, c.Detail)
	}
	if c := findCheck("provider-readiness"); c.Status != CheckWarn {
		t.Errorf("provider-readiness status = %q, want warn (%s)", c.Status, c.Detail)
	}

	// Verify Doctor is strictly read-only (drifted file was NOT overwritten).
	afterBytes, _ := os.ReadFile(driftedRule)
	if string(afterBytes) == string(originalBytes) {
		t.Fatalf("Doctor mutated drifted file!")
	}

	// 3. Loopback 9router-hybrid profile is OK even without API key env var; missing agy & missing managed file are fail.
	profCfg, err := config.LoadProfiles(ws)
	if err != nil {
		t.Fatal(err)
	}
	profCfg.ActiveProfile = "9router-hybrid"
	if err := config.SaveProfiles(ws, profCfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ws, ".agents", "agents", "odd-orchestrator.md")); err != nil {
		t.Fatal(err)
	}
	failReport, err := Doctor(ws, DoctorOptions{
		HomeDir:   fakeHome,
		LookPath:  fakeLookPath(map[string]string{}),
		LookupEnv: fakeLookupEnv(nil),
	})
	if err != nil {
		t.Fatalf("Doctor fail report: %v", err)
	}
	findCheckFail := func(name string) Check {
		for _, c := range failReport.Checks {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("missing check %q", name)
		return Check{}
	}
	if c := findCheckFail("agy-cli"); c.Status != CheckFail {
		t.Errorf("agy-cli status = %q, want fail", c.Status)
	}
	if c := findCheckFail("managed-files"); c.Status != CheckFail {
		t.Errorf("managed-files status = %q, want fail", c.Status)
	}
	if c := findCheckFail("provider-readiness"); c.Status != CheckOK {
		t.Errorf("provider-readiness for loopback 9router-hybrid = %q (%s), want ok", c.Status, c.Detail)
	}
}

func TestUninstallRemovesManagedAndPreservesUserFilesAndEdits(t *testing.T) {
	ws := t.TempDir()
	agentsDir := filepath.Join(ws, ".agents")
	if err := os.MkdirAll(filepath.Join(agentsDir, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Unrelated user file inside .agents/rules/
	userRulePath := filepath.Join(agentsDir, "rules", "my-team-rule.md")
	if err := os.WriteFile(userRulePath, []byte("# team rule\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Pre-existing user hook and user MCP server.
	writeJSONFile(t, filepath.Join(agentsDir, "hooks.json"), map[string]any{
		"user-hook": map[string]any{"Stop": []any{}},
	})
	writeJSONFile(t, filepath.Join(agentsDir, "mcp_config.json"), map[string]any{
		"mcpServers": map[string]any{
			"user-mcp": map[string]any{"command": "node", "args": []string{"server.js"}},
		},
	})

	if _, err := Init(ws, InitOptions{
		LookPath: fakeLookPath(map[string]string{
			"agy":    "/bin/agy",
			"engram": "/bin/engram",
		}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// User modifies one managed rule; Uninstall must preserve it.
	editedManagedRel := ".agents/rules/odd-03-tracking.md"
	editedManagedPath := filepath.Join(ws, filepath.FromSlash(editedManagedRel))
	if err := os.WriteFile(editedManagedPath, []byte("# user customized\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	unRes, err := Uninstall(ws)
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}

	if !slices.Contains(unRes.Preserved, editedManagedRel) {
		t.Errorf("expected %s in Preserved, got %v", editedManagedRel, unRes.Preserved)
	}
	if _, err := os.Stat(editedManagedPath); err != nil {
		t.Errorf("user-edited managed file was deleted: %v", err)
	}
	if _, err := os.Stat(userRulePath); err != nil {
		t.Errorf("unrelated user rule was deleted: %v", err)
	}

	// Unmodified managed file must be gone.
	if _, err := os.Stat(filepath.Join(agentsDir, "rules", "odd-01-core.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unmodified managed rule still exists: %v", err)
	}
	// Manifest must be gone.
	if _, err := os.Stat(ManifestPath(ws)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("manifest still exists: %v", err)
	}

	// hooks.json and mcp_config.json keep user entries and drop managed entries.
	hooksDoc := readJSONFile(t, filepath.Join(agentsDir, "hooks.json"))
	if _, ok := hooksDoc["odd-agy"]; ok {
		t.Errorf("odd-agy still in hooks.json")
	}
	if _, ok := hooksDoc["user-hook"]; !ok {
		t.Errorf("user-hook lost from hooks.json")
	}

	mcpDoc := readJSONFile(t, filepath.Join(agentsDir, "mcp_config.json"))
	servers := mcpDoc["mcpServers"].(map[string]any)
	if _, ok := servers["odd-agy"]; ok {
		t.Errorf("odd-agy still in mcp_config.json")
	}
	if _, ok := servers["engram"]; ok {
		t.Errorf("installer-added engram still in mcp_config.json")
	}
	if _, ok := servers["user-mcp"]; !ok {
		t.Errorf("user-mcp lost from mcp_config.json")
	}

	// In a fresh workspace with NO user hooks/MCP, Uninstall removes hooks.json and mcp_config.json completely.
	wsClean := t.TempDir()
	if _, err := Init(wsClean, InitOptions{
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
	}); err != nil {
		t.Fatalf("Init clean: %v", err)
	}
	if _, err := Uninstall(wsClean); err != nil {
		t.Fatalf("Uninstall clean: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wsClean, ".agents", "hooks.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected empty hooks.json to be removed, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(wsClean, ".agents", "mcp_config.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected empty mcp_config.json to be removed, got err=%v", err)
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	return m
}

func TestInstallerRejectsSymlinkEscape(t *testing.T) {
	outside := t.TempDir()
	outsideFile, outsideDir := filepath.Join(outside, "secret.txt"), filepath.Join(outside, "rules-target")
	const sentinel = "outside-sentinel\n"
	if err := os.WriteFile(outsideFile, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ target, linkRel string }{
		{outsideDir, filepath.Join(".agents", "rules")},
		{outsideFile, filepath.Join(".agents", "hooks.json")},
	} {
		ws := t.TempDir()
		_ = os.MkdirAll(filepath.Join(ws, ".agents"), 0o755)
		if err := os.Symlink(tc.target, filepath.Join(ws, tc.linkRel)); err != nil {
			t.Fatal(err)
		}
		if _, err := Init(ws, InitOptions{}); err == nil {
			t.Fatalf("expected Init to reject symlink %s", tc.linkRel)
		}
	}
	if entries, _ := os.ReadDir(outsideDir); len(entries) != 0 {
		t.Fatalf("Init wrote into external symlink target: %v", entries)
	}

	ws := t.TempDir()
	if _, err := Init(ws, InitOptions{}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	rulePath := filepath.Join(ws, ".agents", "rules", "odd-01-core.md")
	_ = os.Remove(rulePath)
	if err := os.Symlink(outsideFile, rulePath); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(ws, SyncOptions{Force: true}); err == nil {
		t.Fatalf("expected Sync(Force: true) to reject file symlink")
	}
	if _, err := os.Stat(filepath.Join(ws, ".agents", "odd", ".backups")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Sync created backup despite symlink rejection: err=%v", err)
	}
	if _, err := Uninstall(ws); err == nil {
		t.Fatalf("expected Uninstall to reject file symlink")
	}
	if got, err := os.ReadFile(outsideFile); err != nil || string(got) != sentinel {
		t.Fatalf("external symlink target altered or deleted: got=%q err=%v", string(got), err)
	}
}

func TestInitExcludeEngramRemovesPreviouslyManagedEntry(t *testing.T) {
	ws := t.TempDir()
	if r1, err := Init(ws, InitOptions{IncludeEngramMCP: true}); err != nil || !r1.AddedEngramMCP {
		t.Fatalf("first Init failed or did not add engram: res=%+v err=%v", r1, err)
	}
	if r2, err := Init(ws, InitOptions{ExcludeEngramMCP: true}); err != nil || r2.AddedEngramMCP {
		t.Fatalf("second Init failed or kept engram: res=%+v err=%v", r2, err)
	}
	servers := readJSONFile(t, MCPConfigPath(ws))["mcpServers"].(map[string]any)
	if _, ok := servers[EngramMCPKey]; ok {
		t.Errorf("expected managed engram removed from mcp_config.json")
	}
	if _, ok := servers[ManagedMCPKey]; !ok {
		t.Errorf("expected %s retained in mcp_config.json", ManagedMCPKey)
	}
	if m, err := LoadManifest(ws); err != nil || slices.Contains(m.ManagedMCPKeys, EngramMCPKey) {
		t.Errorf("expected engram removed from ManagedMCPKeys, err=%v keys=%v", err, m.ManagedMCPKeys)
	}

	wsUser := t.TempDir()
	_ = os.MkdirAll(filepath.Join(wsUser, ".agents"), 0o755)
	writeJSONFile(t, MCPConfigPath(wsUser), map[string]any{
		"mcpServers": map[string]any{EngramMCPKey: map[string]any{"command": "/custom/engram"}},
	})
	for _, opts := range []InitOptions{{IncludeEngramMCP: true}, {ExcludeEngramMCP: true}} {
		if _, err := Init(wsUser, opts); err != nil {
			t.Fatalf("user Init %+v: %v", opts, err)
		}
	}
	userServers := readJSONFile(t, MCPConfigPath(wsUser))["mcpServers"].(map[string]any)
	if entry, ok := userServers[EngramMCPKey].(map[string]any); !ok || entry["command"] != "/custom/engram" {
		t.Errorf("user-owned engram entry not preserved: %#v", userServers[EngramMCPKey])
	}
}

func TestInitSyncUninstallManageSessionSettingsWithoutTouchingHome(t *testing.T) {
	ws := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	if _, err := Init(ws, InitOptions{
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Never touches ~/.gemini/
	if _, err := os.Stat(filepath.Join(fakeHome, ".gemini")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ~/.gemini not to exist after Init, err=%v", err)
	}

	sessPath := SessionSettingsPath(ws)
	doc := readJSONFile(t, sessPath)
	perms, ok := doc["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("permissions missing or wrong type in %s: %#v", sessPath, doc)
	}
	allow, _ := perms["allow"].([]any)
	ask, _ := perms["ask"].([]any)
	if len(allow) != 2 || allow[0] != "mcp(odd-agy/*)" || allow[1] != "mcp(engram/*)" {
		t.Fatalf("permissions.allow = %#v, want [mcp(odd-agy/*) mcp(engram/*)]", allow)
	}
	if len(ask) != 3 || ask[0] != "mcp(odd-agy/odd_review_consent)" || ask[1] != "mcp(odd-agy/odd_review_abandon)" || ask[2] != "mcp(odd-agy/odd_review_recover)" {
		t.Fatalf("permissions.ask = %#v, want [mcp(odd-agy/odd_review_consent) mcp(odd-agy/odd_review_abandon) mcp(odd-agy/odd_review_recover)]", ask)
	}

	manifest, err := LoadManifest(ws)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	rawSess, err := os.ReadFile(sessPath)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Files[SessionSettingsRelPath] != sha256Prefixed(rawSess) {
		t.Fatalf("manifest hash mismatch for %s", SessionSettingsRelPath)
	}

	// Delete session settings -> Sync recreates it.
	if err := os.Remove(sessPath); err != nil {
		t.Fatal(err)
	}
	syncRes, err := Sync(ws, SyncOptions{})
	if err != nil {
		t.Fatalf("Sync recreate: %v", err)
	}
	if !slices.Contains(syncRes.Created, SessionSettingsRelPath) {
		t.Fatalf("expected %s in Sync Created, got %v", SessionSettingsRelPath, syncRes.Created)
	}
	if _, err := os.Stat(sessPath); err != nil {
		t.Fatalf("session settings not recreated by Sync: %v", err)
	}

	// User-edited session settings causes Sync conflict without Force, and backs up + restores with Force.
	if err := os.WriteFile(sessPath, []byte(`{"permissions":{"allow":[]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	refusedRes, err := Sync(ws, SyncOptions{Force: false})
	if err == nil || !slices.Contains(refusedRes.Conflicts, SessionSettingsRelPath) {
		t.Fatalf("expected conflict for edited %s, got err=%v conflicts=%v", SessionSettingsRelPath, err, refusedRes.Conflicts)
	}
	forcedRes, err := Sync(ws, SyncOptions{Force: true})
	if err != nil {
		t.Fatalf("forced Sync failed: %v", err)
	}
	if len(forcedRes.BackedUp) != 1 {
		t.Fatalf("expected 1 backup on forced Sync, got %v", forcedRes.BackedUp)
	}

	// Uninstall removes unmodified session settings.
	unRes, err := Uninstall(ws)
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if !slices.Contains(unRes.Removed, SessionSettingsRelPath) {
		t.Fatalf("expected %s in Uninstall Removed, got %v", SessionSettingsRelPath, unRes.Removed)
	}
	if _, err := os.Stat(sessPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s removed after Uninstall, err=%v", sessPath, err)
	}
}

func TestGlobalMCPPermissionsGrantCheckAndRevoke(t *testing.T) {
	fakeHome := t.TempDir()
	settingsPath := GlobalSettingsPath(fakeHome)

	// Missing file -> Check false, Revoke no-op.
	enabled, err := CheckGlobalMCPPermissions(fakeHome)
	if err != nil || enabled {
		t.Fatalf("initial CheckGlobalMCPPermissions = (%t, %v), want (false, nil)", enabled, err)
	}
	rev0, err := RevokeGlobalMCPPermissions(fakeHome)
	if err != nil || rev0.Changed || rev0.Enabled {
		t.Fatalf("Revoke on missing = %+v, err=%v", rev0, err)
	}

	// Seed existing settings.json with custom keys and rules.
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	original := map[string]any{
		"theme": "dark",
		"nested": map[string]any{
			"keep": true,
		},
		"permissions": map[string]any{
			"allow": []string{"Bash(ls)"},
			"ask":   []string{"Bash(git push)"},
			"deny":  []string{"Bash(rm -rf *)"},
		},
	}
	writeJSONFile(t, settingsPath, original)
	origBytes, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}

	// Grant creates backup, preserves existing keys/rules, sets 0600.
	grant1, err := GrantGlobalMCPPermissions(fakeHome)
	if err != nil {
		t.Fatalf("GrantGlobalMCPPermissions: %v", err)
	}
	if !grant1.Changed || !grant1.Enabled || grant1.BackupPath == "" {
		t.Fatalf("unexpected grant1 result: %+v", grant1)
	}
	if !strings.HasPrefix(grant1.BackupPath, settingsPath+".odd-agy.bak.") {
		t.Fatalf("unexpected backup path: %q", grant1.BackupPath)
	}
	bakBytes, err := os.ReadFile(grant1.BackupPath)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	if string(bakBytes) != string(origBytes) {
		t.Fatalf("backup mismatch:\ngot:\n%s\nwant:\n%s", bakBytes, origBytes)
	}

	info, err := os.Stat(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("settings.json perm = %o, want 0600", info.Mode().Perm())
	}

	doc := readJSONFile(t, settingsPath)
	if doc["theme"] != "dark" {
		t.Errorf("theme lost: %#v", doc["theme"])
	}
	if nested, ok := doc["nested"].(map[string]any); !ok || nested["keep"] != true {
		t.Errorf("nested lost: %#v", doc["nested"])
	}
	perms := doc["permissions"].(map[string]any)
	if gotAllow := perms["allow"].([]any); len(gotAllow) != 3 || gotAllow[0] != "Bash(ls)" || gotAllow[1] != "mcp(odd-agy/*)" || gotAllow[2] != "mcp(engram/*)" {
		t.Errorf("allow = %#v", gotAllow)
	}
	if gotAsk := perms["ask"].([]any); len(gotAsk) != 4 || gotAsk[0] != "Bash(git push)" || gotAsk[1] != "mcp(odd-agy/odd_review_consent)" || gotAsk[2] != "mcp(odd-agy/odd_review_abandon)" || gotAsk[3] != "mcp(odd-agy/odd_review_recover)" {
		t.Errorf("ask = %#v", gotAsk)
	}
	if gotDeny := perms["deny"].([]any); len(gotDeny) != 1 || gotDeny[0] != "Bash(rm -rf *)" {
		t.Errorf("deny = %#v", gotDeny)
	}

	enabled, err = CheckGlobalMCPPermissions(fakeHome)
	if err != nil || !enabled {
		t.Fatalf("CheckGlobalMCPPermissions after grant = (%t, %v)", enabled, err)
	}

	// Idempotent second grant does not duplicate rules.
	grant2, err := GrantGlobalMCPPermissions(fakeHome)
	if err != nil {
		t.Fatalf("second GrantGlobalMCPPermissions: %v", err)
	}
	if grant2.Changed || !grant2.Enabled {
		t.Fatalf("expected idempotent grant2 Changed=false Enabled=true, got %+v", grant2)
	}
	doc2 := readJSONFile(t, settingsPath)
	perms2 := doc2["permissions"].(map[string]any)
	if len(perms2["allow"].([]any)) != 3 || len(perms2["ask"].([]any)) != 4 {
		t.Fatalf("duplicate rules added on second grant: %#v", perms2)
	}

	// Revoke removes only the two odd-agy rules cleanly.
	rev1, err := RevokeGlobalMCPPermissions(fakeHome)
	if err != nil {
		t.Fatalf("RevokeGlobalMCPPermissions: %v", err)
	}
	if !rev1.Changed || rev1.Enabled {
		t.Fatalf("unexpected rev1 result: %+v", rev1)
	}

	doc3 := readJSONFile(t, settingsPath)
	if doc3["theme"] != "dark" {
		t.Errorf("theme lost after revoke")
	}
	perms3 := doc3["permissions"].(map[string]any)
	if gotAllow := perms3["allow"].([]any); len(gotAllow) != 1 || gotAllow[0] != "Bash(ls)" {
		t.Errorf("allow after revoke = %#v", gotAllow)
	}
	if gotAsk := perms3["ask"].([]any); len(gotAsk) != 1 || gotAsk[0] != "Bash(git push)" {
		t.Errorf("ask after revoke = %#v", gotAsk)
	}
	if gotDeny := perms3["deny"].([]any); len(gotDeny) != 1 || gotDeny[0] != "Bash(rm -rf *)" {
		t.Errorf("deny after revoke = %#v", gotDeny)
	}

	enabled, err = CheckGlobalMCPPermissions(fakeHome)
	if err != nil || enabled {
		t.Fatalf("CheckGlobalMCPPermissions after revoke = (%t, %v)", enabled, err)
	}

	// Idempotent second revoke.
	rev2, err := RevokeGlobalMCPPermissions(fakeHome)
	if err != nil || rev2.Changed || rev2.Enabled {
		t.Fatalf("second RevokeGlobalMCPPermissions = %+v, err=%v", rev2, err)
	}

	// Fresh home without pre-existing settings.json -> Grant works without backup, Revoke removes cleanly.
	freshHome := t.TempDir()
	grantFresh, err := GrantGlobalMCPPermissions(freshHome)
	if err != nil {
		t.Fatalf("Grant on fresh home: %v", err)
	}
	if !grantFresh.Changed || !grantFresh.Enabled || grantFresh.BackupPath != "" {
		t.Fatalf("unexpected fresh grant: %+v", grantFresh)
	}
	revFresh, err := RevokeGlobalMCPPermissions(freshHome)
	if err != nil || !revFresh.Changed || revFresh.Enabled {
		t.Fatalf("unexpected fresh revoke: %+v, err=%v", revFresh, err)
	}
	freshDoc := readJSONFile(t, GlobalSettingsPath(freshHome))
	if _, hasPerms := freshDoc["permissions"]; hasPerms {
		t.Fatalf("expected empty permissions key pruned on fresh revoke, got %#v", freshDoc)
	}
}

func TestGlobalMCPPermissionsInvalidSettingsRemainByteIdentical(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "malformed_json",
			raw:  `{"theme": "dark", "permissions": `,
		},
		{
			name: "non_object_permissions",
			raw:  "{\n  \"theme\": \"dark\",\n  \"permissions\": \"invalid\"\n}\n",
		},
		{
			name: "non_array_permissions_allow",
			raw:  "{\n  \"theme\": \"dark\",\n  \"permissions\": {\n    \"allow\": {\"mcp\": true}\n  }\n}\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeHome := t.TempDir()
			settingsPath := GlobalSettingsPath(fakeHome)
			if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(settingsPath, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}

			if _, err := GrantGlobalMCPPermissions(fakeHome); err == nil {
				t.Fatalf("expected GrantGlobalMCPPermissions to fail on %s", tc.name)
			}
			afterGrant, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(afterGrant) != tc.raw {
				t.Fatalf("Grant modified invalid settings.json:\ngot:\n%s\nwant:\n%s", afterGrant, tc.raw)
			}

			if _, err := RevokeGlobalMCPPermissions(fakeHome); err == nil {
				t.Fatalf("expected RevokeGlobalMCPPermissions to fail on %s", tc.name)
			}
			afterRevoke, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(afterRevoke) != tc.raw {
				t.Fatalf("Revoke modified invalid settings.json:\ngot:\n%s\nwant:\n%s", afterRevoke, tc.raw)
			}

			if _, err := CheckGlobalMCPPermissions(fakeHome); err == nil {
				t.Fatalf("expected CheckGlobalMCPPermissions to fail on %s", tc.name)
			}
			afterCheck, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(afterCheck) != tc.raw {
				t.Fatalf("Check modified invalid settings.json:\ngot:\n%s\nwant:\n%s", afterCheck, tc.raw)
			}

			// Also verify no backup files were created on failed Grant.
			matches, err := filepath.Glob(settingsPath + ".odd-agy.bak.*")
			if err != nil {
				t.Fatal(err)
			}
			if len(matches) != 0 {
				t.Fatalf("expected no backup files on failed Grant, got %v", matches)
			}
		})
	}
}

func TestDoctorFailsWhenSessionSettingsMissingFromManifest(t *testing.T) {
	ws := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	if _, err := Init(ws, InitOptions{
		LookPath: fakeLookPath(map[string]string{
			"agy":    "/bin/agy",
			"engram": "/bin/engram",
		}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	manifest, err := LoadManifest(ws)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if _, ok := manifest.Files[SessionSettingsRelPath]; !ok {
		t.Fatalf("expected %s in manifest before deletion", SessionSettingsRelPath)
	}
	delete(manifest.Files, SessionSettingsRelPath)
	if err := saveManifest(ws, manifest); err != nil {
		t.Fatalf("saveManifest: %v", err)
	}

	report, err := Doctor(ws, DoctorOptions{
		HomeDir: fakeHome,
		LookPath: fakeLookPath(map[string]string{
			"agy":    "/bin/agy",
			"engram": "/bin/engram",
		}),
		LookupEnv: fakeLookupEnv(nil),
	})
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if !report.HasFailures() {
		t.Fatalf("expected Doctor report to fail when %s missing from manifest, got %+v", SessionSettingsRelPath, report.Checks)
	}

	var managed Check
	var found bool
	for _, c := range report.Checks {
		if c.Name == "managed-files" {
			managed = c
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("missing managed-files check in report: %+v", report.Checks)
	}
	if managed.Status != CheckFail {
		t.Fatalf("managed-files status = %q, want %q (detail=%q)", managed.Status, CheckFail, managed.Detail)
	}
	if !strings.Contains(managed.Detail, SessionSettingsRelPath) {
		t.Fatalf("managed-files detail = %q, want mention of %q", managed.Detail, SessionSettingsRelPath)
	}
}

func TestInitAndSyncRenderAgyNativeModelsIntoAgentFrontmatter(t *testing.T) {
	ws := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	// Seed custom profiles.json before Init (simulates preserving existing profiles.json on Init without Force).
	profs := config.DefaultProfilesConfig()
	profs.ActiveProfile = "deepseek-hybrid"
	ds := profs.Profiles["deepseek-hybrid"]
	ds.Roles[config.RoleOrchestrator] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-2.5-pro"}
	ds.Roles["explore"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-2.5-flash"}
	ds.Roles["worker"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "claude-sonnet-4.5"}
	// verify remains external-mcp (deepseek-v4-pro) -> embedded frontmatter must keep default "pro".
	profs.Profiles["deepseek-hybrid"] = ds
	if err := config.SaveProfiles(ws, profs); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	if _, err := Init(ws, InitOptions{
		AllowGlobalMCP: true,
		HomeDir:        fakeHome,
		LookPath:       fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
	}); err != nil {
		t.Fatalf("Init with preserved profiles.json: %v", err)
	}

	assertFrontmatterModel := func(relSlash, wantModel string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(relSlash)))
		if err != nil {
			t.Fatalf("read %s: %v", relSlash, err)
		}
		fm, _, err := assets.ParseFrontmatter(data)
		if err != nil {
			t.Fatalf("ParseFrontmatter(%s): %v", relSlash, err)
		}
		if fm.Model != wantModel {
			t.Fatalf("%s frontmatter model = %q, want %q", relSlash, fm.Model, wantModel)
		}
	}

	assertFrontmatterModel(".agents/agents/odd-orchestrator.md", "inherit")
	assertFrontmatterModel(".agents/agents/gentle-ai-explore.md", "flash")
	assertFrontmatterModel(".agents/agents/gentle-ai-worker.md", "pro")
	assertFrontmatterModel(".agents/agents/gentle-ai-verify.md", "pro")

	// Doctor must report managed-files OK (manifest hashes match rendered agent files).
	docRep, err := Doctor(ws, DoctorOptions{
		HomeDir:   fakeHome,
		LookPath:  fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
		LookupEnv: fakeLookupEnv(map[string]string{"DEEPSEEK_API_KEY": "sk-test"}),
	})
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if docRep.HasFailures() || docRep.HasWarnings() {
		t.Fatalf("expected healthy doctor report, got %+v", docRep.Checks)
	}

	// Update profiles.json (switch worker from pro-normalized claude-sonnet-4.5 to flash-normalized gemini-3.8-flash-low)
	// and run Sync without Force: must NOT report conflicts, must update agent frontmatter to flash.
	profs.Profiles["deepseek-hybrid"].Roles["worker"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-low"}
	if err := config.SaveProfiles(ws, profs); err != nil {
		t.Fatalf("SaveProfiles update: %v", err)
	}

	syncRes, err := Sync(ws, SyncOptions{Force: false})
	if err != nil {
		t.Fatalf("Sync after profile model change failed: %v", err)
	}
	if len(syncRes.Conflicts) != 0 {
		t.Fatalf("unexpected Sync conflicts: %v", syncRes.Conflicts)
	}
	if !slices.Contains(syncRes.Updated, ".agents/agents/gentle-ai-worker.md") {
		t.Fatalf("expected gentle-ai-worker.md in Sync Updated, got %v", syncRes.Updated)
	}
	assertFrontmatterModel(".agents/agents/gentle-ai-worker.md", "flash")

	// Immediate second Sync must report all unchanged.
	syncRes2, err := Sync(ws, SyncOptions{Force: false})
	if err != nil {
		t.Fatalf("second Sync failed: %v", err)
	}
	if len(syncRes2.Updated) != 0 || len(syncRes2.Created) != 0 || len(syncRes2.Conflicts) != 0 {
		t.Fatalf("expected no-op second Sync, got %+v", syncRes2)
	}
}

func TestApplyActiveProfileModels(t *testing.T) {
	// 1. Uninitialized workspace returns (0, nil) without error.
	uninit := t.TempDir()
	n, err := ApplyActiveProfileModels(uninit)
	if err != nil || n != 0 {
		t.Fatalf("ApplyActiveProfileModels(uninit) = (%d, %v), want (0, nil)", n, err)
	}

	// 2. Initialized workspace updates agy-native agent files & manifest cleanly.
	ws := t.TempDir()
	if _, err := Init(ws, InitOptions{
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	profs, err := config.LoadProfiles(ws)
	if err != nil {
		t.Fatal(err)
	}
	profs.ActiveProfile = "deepseek-hybrid"
	ds := profs.Profiles["deepseek-hybrid"]
	ds.Roles[config.RoleOrchestrator] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-medium"}
	ds.Roles["explore"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "claude-sonnet-4-6"}
	ds.Roles["worker"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-low"}
	profs.Profiles["deepseek-hybrid"] = ds
	if err := config.SaveProfiles(ws, profs); err != nil {
		t.Fatal(err)
	}

	updated, err := ApplyActiveProfileModels(ws)
	if err != nil {
		t.Fatalf("ApplyActiveProfileModels: %v", err)
	}
	if updated != 2 {
		t.Fatalf("updated = %d, want 2 (explore->pro, worker->flash; orchestrator stays inherit)", updated)
	}

	// Idempotent second call returns (0, nil).
	updated2, err := ApplyActiveProfileModels(ws)
	if err != nil || updated2 != 0 {
		t.Fatalf("second ApplyActiveProfileModels = (%d, %v), want (0, nil)", updated2, err)
	}

	// Verify normalized frontmatter values on disk and Doctor OK.
	assertFrontmatter := func(relSlash, want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(relSlash)))
		if err != nil {
			t.Fatalf("read %s: %v", relSlash, err)
		}
		fm, _, err := assets.ParseFrontmatter(b)
		if err != nil {
			t.Fatalf("ParseFrontmatter(%s): %v", relSlash, err)
		}
		if fm.Model != want {
			t.Fatalf("%s frontmatter model = %q, want %q", relSlash, fm.Model, want)
		}
	}
	assertFrontmatter(".agents/agents/odd-orchestrator.md", "inherit")
	assertFrontmatter(".agents/agents/gentle-ai-explore.md", "pro")
	assertFrontmatter(".agents/agents/gentle-ai-worker.md", "flash")

	// Manifest hashes updated so Sync reports zero changes and zero conflicts.
	syncRes, err := Sync(ws, SyncOptions{})
	if err != nil || len(syncRes.Updated) != 0 || len(syncRes.Conflicts) != 0 {
		t.Fatalf("Sync after ApplyActiveProfileModels: res=%+v err=%v", syncRes, err)
	}

	// 3. User-modified agent body is preserved and its manifest hash is NOT overwritten.
	workerRel := ".agents/agents/gentle-ai-worker.md"
	workerPath := filepath.Join(ws, filepath.FromSlash(workerRel))
	workerData, err := os.ReadFile(workerPath)
	if err != nil {
		t.Fatal(err)
	}
	// Also put a "model: keep-in-body" line in body to prove only frontmatter is rewritten.
	customBodyNote := "\n\nmodel: body-literal-must-stay\n"
	if err := os.WriteFile(workerPath, append(workerData, []byte(customBodyNote)...), 0o644); err != nil {
		t.Fatal(err)
	}

	profs.Profiles["deepseek-hybrid"].Roles["worker"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "claude-sonnet-4-6"}
	if err := config.SaveProfiles(ws, profs); err != nil {
		t.Fatal(err)
	}

	updated3, err := ApplyActiveProfileModels(ws)
	if err != nil || updated3 != 1 {
		t.Fatalf("ApplyActiveProfileModels on user-edited agent = (%d, %v), want (1, nil)", updated3, err)
	}
	afterWorker, err := os.ReadFile(workerPath)
	if err != nil {
		t.Fatal(err)
	}
	fm, body, err := assets.ParseFrontmatter(afterWorker)
	if err != nil {
		t.Fatal(err)
	}
	if fm.Model != "pro" {
		t.Fatalf("worker frontmatter model = %q, want pro", fm.Model)
	}
	if !strings.Contains(body, "model: body-literal-must-stay") {
		t.Fatalf("user body edit or body 'model:' line was clobbered:\n%s", body)
	}
	// Sync without Force must STILL detect workerRel as a conflict (manifest hash was NOT updated for dirty file).
	refused, syncErr := Sync(ws, SyncOptions{Force: false})
	if syncErr == nil || !slices.Contains(refused.Conflicts, workerRel) {
		t.Fatalf("expected Sync conflict on user-modified %s, got err=%v conflicts=%v", workerRel, syncErr, refused.Conflicts)
	}

	// 4. Missing agent file on disk is skipped cleanly.
	explorePath := filepath.Join(ws, ".agents", "agents", "gentle-ai-explore.md")
	if err := os.Remove(explorePath); err != nil {
		t.Fatal(err)
	}
	profs.Profiles["deepseek-hybrid"].Roles["explore"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "flash"}
	if err := config.SaveProfiles(ws, profs); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyActiveProfileModels(ws); err != nil {
		t.Fatalf("ApplyActiveProfileModels with missing file failed: %v", err)
	}

	// 5. Symlink escape is rejected before mutating external target.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.md")
	const sentinel = "---\nname: outside\nmodel: original\n---\n\nbody\n"
	if err := os.WriteFile(outsideFile, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, explorePath); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyActiveProfileModels(ws); err == nil {
		t.Fatalf("expected ApplyActiveProfileModels to reject symlink escape")
	}
	if got, _ := os.ReadFile(outsideFile); string(got) != sentinel {
		t.Fatalf("external symlink target was mutated: %q", string(got))
	}
}

func TestSyncPreservesEmbeddedDefaultsWhenProfilesMissing(t *testing.T) {
	ws := t.TempDir()
	if _, err := Init(ws, InitOptions{
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.Remove(config.ProfilesPath(ws)); err != nil {
		t.Fatal(err)
	}
	res, err := Sync(ws, SyncOptions{})
	if err != nil {
		t.Fatalf("Sync without profiles.json failed: %v", err)
	}
	if len(res.Conflicts) != 0 || len(res.Updated) != 0 || len(res.Created) != 0 {
		t.Fatalf("expected clean no-op Sync without profiles.json, got %+v", res)
	}
}

func TestApplyActiveProfileModelsDirSymlinkAndCRLFPreservation(t *testing.T) {
	t.Run("dir_symlink_escape_rejected_with_zero_writes", func(t *testing.T) {
		ws := t.TempDir()
		if _, err := Init(ws, InitOptions{
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		}); err != nil {
			t.Fatalf("Init: %v", err)
		}

		outsideDir := t.TempDir()
		outsideOrch := filepath.Join(outsideDir, "odd-orchestrator.md")
		const sentinel = "---\nname: odd-orchestrator\nmodel: original\n---\n\nbody\n"
		if err := os.WriteFile(outsideOrch, []byte(sentinel), 0o644); err != nil {
			t.Fatal(err)
		}

		agentsDir := filepath.Join(ws, ".agents", "agents")
		if err := os.RemoveAll(agentsDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, agentsDir); err != nil {
			t.Fatal(err)
		}

		profs, err := config.LoadProfiles(ws)
		if err != nil {
			t.Fatal(err)
		}
		p := profs.Profiles[profs.ActiveProfile]
		p.Roles["worker"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-low"}
		profs.Profiles[profs.ActiveProfile] = p

		if _, err := ApplyProfileModels(ws, profs); err == nil {
			t.Fatalf("expected ApplyProfileModels to reject symlinked .agents/agents directory")
		}
		if got, err := os.ReadFile(outsideOrch); err != nil || string(got) != sentinel {
			t.Fatalf("external dir symlink target mutated: got=%q err=%v", string(got), err)
		}
	})

	t.Run("two_phase_zero_partial_writes_on_later_symlink", func(t *testing.T) {
		ws := t.TempDir()
		if _, err := Init(ws, InitOptions{
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		}); err != nil {
			t.Fatalf("Init: %v", err)
		}

		orchPath := filepath.Join(ws, ".agents", "agents", "odd-orchestrator.md")
		beforeOrch, err := os.ReadFile(orchPath)
		if err != nil {
			t.Fatal(err)
		}
		workerPath := filepath.Join(ws, ".agents", "agents", "gentle-ai-worker.md")
		beforeWorker, err := os.ReadFile(workerPath)
		if err != nil {
			t.Fatal(err)
		}
		beforeManifest, err := os.ReadFile(ManifestPath(ws))
		if err != nil {
			t.Fatal(err)
		}

		outsideFile := filepath.Join(t.TempDir(), "outside.md")
		const sentinel = "---\nname: outside\nmodel: original\n---\n\nbody\n"
		if err := os.WriteFile(outsideFile, []byte(sentinel), 0o644); err != nil {
			t.Fatal(err)
		}
		explorePath := filepath.Join(ws, ".agents", "agents", "gentle-ai-explore.md")
		if err := os.Remove(explorePath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, explorePath); err != nil {
			t.Fatal(err)
		}

		profs, err := config.LoadProfiles(ws)
		if err != nil {
			t.Fatal(err)
		}
		p := profs.Profiles[profs.ActiveProfile]
		p.Roles["worker"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-low"}
		p.Roles["explore"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "claude-sonnet-4-6"}
		profs.Profiles[profs.ActiveProfile] = p

		if _, err := ApplyProfileModels(ws, profs); err == nil {
			t.Fatalf("expected ApplyProfileModels to fail on symlinked explore file")
		}
		if afterOrch, _ := os.ReadFile(orchPath); string(afterOrch) != string(beforeOrch) {
			t.Fatalf("odd-orchestrator.md was modified despite later symlink error")
		}
		if afterWorker, _ := os.ReadFile(workerPath); string(afterWorker) != string(beforeWorker) {
			t.Fatalf("gentle-ai-worker.md was modified despite later symlink error")
		}
		if afterManifest, _ := os.ReadFile(ManifestPath(ws)); string(afterManifest) != string(beforeManifest) {
			t.Fatalf("manifest was modified despite symlink error")
		}
		if got, _ := os.ReadFile(outsideFile); string(got) != sentinel {
			t.Fatalf("external symlink target was mutated: %q", string(got))
		}
	})

	t.Run("crlf_line_endings_preserved", func(t *testing.T) {
		ws := t.TempDir()
		if _, err := Init(ws, InitOptions{
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		}); err != nil {
			t.Fatalf("Init: %v", err)
		}

		workerRel := ".agents/agents/gentle-ai-worker.md"
		workerPath := filepath.Join(ws, filepath.FromSlash(workerRel))
		lfBytes, err := os.ReadFile(workerPath)
		if err != nil {
			t.Fatal(err)
		}
		crlfBytes := []byte(strings.ReplaceAll(string(lfBytes), "\n", "\r\n"))
		if err := os.WriteFile(workerPath, crlfBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		manifest, err := LoadManifest(ws)
		if err != nil {
			t.Fatal(err)
		}
		manifest.Files[workerRel] = sha256Prefixed(crlfBytes)
		if err := saveManifest(ws, manifest); err != nil {
			t.Fatal(err)
		}

		profs, err := config.LoadProfiles(ws)
		if err != nil {
			t.Fatal(err)
		}
		p := profs.Profiles[profs.ActiveProfile]
		p.Roles["worker"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-low"}
		profs.Profiles[profs.ActiveProfile] = p
		if err := config.SaveProfiles(ws, profs); err != nil {
			t.Fatal(err)
		}

		updated, err := ApplyActiveProfileModels(ws)
		if err != nil {
			t.Fatalf("ApplyActiveProfileModels: %v", err)
		}
		if updated != 1 {
			t.Fatalf("updated = %d, want 1", updated)
		}

		gotBytes, err := os.ReadFile(workerPath)
		if err != nil {
			t.Fatal(err)
		}
		fm, _, err := assets.ParseFrontmatter(gotBytes)
		if err != nil {
			t.Fatalf("ParseFrontmatter after CRLF update: %v", err)
		}
		if fm.Model != "flash" {
			t.Fatalf("worker model = %q, want flash", fm.Model)
		}
		if !strings.Contains(string(gotBytes), "model: flash\r\n") {
			t.Fatalf("expected CRLF after updated model line")
		}
		// Ensure zero bare LF (every \n must be preceded by \r).
		stripped := strings.ReplaceAll(string(gotBytes), "\r\n", "")
		if strings.Contains(stripped, "\n") {
			t.Fatalf("found bare LF in CRLF-preserved file")
		}
	})
}

func TestNormalizeAntigravityAgentFrontmatterModel(t *testing.T) {
	cases := []struct {
		name  string
		role  string
		model string
		want  string
	}{
		{name: "empty_orchestrator", role: config.RoleOrchestrator, model: "", want: "inherit"},
		{name: "empty_subagent", role: "worker", model: "  ", want: "inherit"},
		{name: "inherit_case", role: "explore", model: " INHERIT ", want: "inherit"},
		{name: "flash_exact", role: "explore", model: "Flash", want: "flash"},
		{name: "pro_exact", role: "worker", model: "PRO", want: "pro"},
		{name: "orchestrator_flash_model_maps_to_inherit", role: config.RoleOrchestrator, model: "gemini-3.8-flash-medium", want: "inherit"},
		{name: "orchestrator_hydrogen_maps_to_inherit", role: config.RoleOrchestrator, model: "gemini-4-hydrogen-high", want: "inherit"},
		{name: "orchestrator_claude_maps_to_inherit", role: config.RoleOrchestrator, model: "claude-sonnet-4-6", want: "inherit"},
		{name: "explore_flash_model_maps_to_flash", role: "explore", model: "gemini-3.8-flash-low", want: "flash"},
		{name: "worker_flash_case_insensitive", role: "worker", model: "Gemini-3.8-FLASH-High", want: "flash"},
		{name: "worker_claude_maps_to_pro", role: "worker", model: "claude-sonnet-4-6", want: "pro"},
		{name: "verify_hydrogen_maps_to_pro", role: "verify", model: "gemini-4-hydrogen-high", want: "pro"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeAntigravityAgentFrontmatterModel(tc.role, tc.model); got != tc.want {
				t.Fatalf("NormalizeAntigravityAgentFrontmatterModel(%q, %q) = %q, want %q", tc.role, tc.model, got, tc.want)
			}
		})
	}
}

func TestNormalizedFrontmatterPreservesDoctorOK(t *testing.T) {
	ws := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	if _, err := Init(ws, InitOptions{
		AllowGlobalMCP: true,
		HomeDir:        fakeHome,
		LookPath:       fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	profs, err := config.LoadProfiles(ws)
	if err != nil {
		t.Fatal(err)
	}
	p := profs.Profiles[profs.ActiveProfile]
	p.Roles[config.RoleOrchestrator] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-medium", Effort: "medium"}
	p.Roles["explore"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "gemini-3.8-flash-low"}
	p.Roles["worker"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "claude-sonnet-4-6"}
	profs.Profiles[profs.ActiveProfile] = p

	if _, err := ApplyProfileModels(ws, profs); err != nil {
		t.Fatalf("ApplyProfileModels: %v", err)
	}
	if err := config.SaveProfiles(ws, profs); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	assertModel := func(rel, want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		fm, _, err := assets.ParseFrontmatter(b)
		if err != nil {
			t.Fatal(err)
		}
		if fm.Model != want {
			t.Fatalf("%s model = %q, want %q", rel, fm.Model, want)
		}
	}
	assertModel(".agents/agents/odd-orchestrator.md", "inherit")
	assertModel(".agents/agents/gentle-ai-explore.md", "flash")
	assertModel(".agents/agents/gentle-ai-worker.md", "pro")

	rep, err := Doctor(ws, DoctorOptions{
		HomeDir:   fakeHome,
		LookPath:  fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
		LookupEnv: fakeLookupEnv(nil),
	})
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if rep.HasFailures() || rep.HasWarnings() {
		t.Fatalf("expected healthy doctor report, got %+v", rep.Checks)
	}
}

func TestDoctorProviderReadinessUsesStoredSecrets(t *testing.T) {
	ws := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("DEEPSEEK_API_KEY", "")

	if _, err := Init(ws, InitOptions{
		Profile:        "deepseek-hybrid",
		AllowGlobalMCP: true,
		HomeDir:        fakeHome,
		LookPath: fakeLookPath(map[string]string{
			"agy":    "/bin/agy",
			"engram": "/bin/engram",
		}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	const storedSecret = "sk-doctor-stored-secret-999"
	if err := config.SetSecret(fakeHome, "DEEPSEEK_API_KEY", storedSecret); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	// 1. Doctor with explicit HomeDir and nil LookupEnv recognizes stored secret.
	rep1, err := Doctor(ws, DoctorOptions{
		HomeDir: fakeHome,
		LookPath: fakeLookPath(map[string]string{
			"agy":    "/bin/agy",
			"engram": "/bin/engram",
		}),
	})
	if err != nil {
		t.Fatalf("Doctor(nil LookupEnv): %v", err)
	}
	if rep1.HasFailures() || rep1.HasWarnings() {
		t.Fatalf("expected healthy report with stored secret, got %+v", rep1.Checks)
	}
	for _, c := range rep1.Checks {
		if strings.Contains(c.Detail, storedSecret) {
			t.Fatalf("Doctor leaked stored secret in %s: %s", c.Name, c.Detail)
		}
	}

	// 2. Doctor with explicit HomeDir AND non-nil LookupEnv also recognizes stored secret.
	rep2, err := Doctor(ws, DoctorOptions{
		HomeDir: fakeHome,
		LookPath: fakeLookPath(map[string]string{
			"agy":    "/bin/agy",
			"engram": "/bin/engram",
		}),
		LookupEnv: fakeLookupEnv(nil),
	})
	if err != nil {
		t.Fatalf("Doctor(fakeLookupEnv): %v", err)
	}
	if rep2.HasFailures() || rep2.HasWarnings() {
		t.Fatalf("expected healthy report with HomeDir+LookupEnv and stored secret, got %+v", rep2.Checks)
	}
	for _, c := range rep2.Checks {
		if strings.Contains(c.Detail, storedSecret) {
			t.Fatalf("Doctor leaked stored secret in %s: %s", c.Name, c.Detail)
		}
	}
}

func TestGlobalMCPServerRegisterCheckAndUnregister(t *testing.T) {
	fakeHome := t.TempDir()
	cfgPath := GlobalMCPConfigPath(fakeHome)
	wantCfgPath := filepath.Join(fakeHome, ".gemini", "config", "mcp_config.json")
	if cfgPath != wantCfgPath {
		t.Fatalf("GlobalMCPConfigPath = %q, want %q", cfgPath, wantCfgPath)
	}

	// Missing file -> not registered, unregister is a no-op.
	reg, cmd, err := GlobalMCPServerRegistered(fakeHome)
	if err != nil || reg || cmd != "" {
		t.Fatalf("initial GlobalMCPServerRegistered = (%t, %q, %v), want (false, \"\", nil)", reg, cmd, err)
	}
	un0, err := UnregisterGlobalMCPServer(fakeHome)
	if err != nil || un0.Changed || un0.Registered {
		t.Fatalf("Unregister on missing = %+v, err=%v", un0, err)
	}

	// Pre-populate mcp_config.json with top-level keys and "engram".
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	original := map[string]any{
		"customTop": "keep-me",
		"mcpServers": map[string]any{
			"engram": map[string]any{
				"command": "engram",
				"args":    []string{"mcp"},
			},
		},
	}
	writeJSONFile(t, cfgPath, original)
	origBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// Register creates 0600 backup, preserves engram/customTop, sets odd-agy without --cwd.
	res1, err := RegisterGlobalMCPServer(fakeHome, "/opt/bin/odd-agy")
	if err != nil {
		t.Fatalf("RegisterGlobalMCPServer: %v", err)
	}
	if !res1.Changed || !res1.Registered || res1.Command != "/opt/bin/odd-agy" || res1.BackupPath == "" || res1.ConfigPath != cfgPath {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	bakInfo, err := os.Stat(res1.BackupPath)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if bakInfo.Mode().Perm() != 0o600 {
		t.Errorf("backup perm = %o, want 0600", bakInfo.Mode().Perm())
	}
	bakBytes, err := os.ReadFile(res1.BackupPath)
	if err != nil || string(bakBytes) != string(origBytes) {
		t.Fatalf("backup mismatch: err=%v got=%q want=%q", err, string(bakBytes), string(origBytes))
	}

	cfgInfo, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfgInfo.Mode().Perm() != 0o600 {
		t.Errorf("mcp_config.json perm = %o, want 0600", cfgInfo.Mode().Perm())
	}

	doc := readJSONFile(t, cfgPath)
	if doc["customTop"] != "keep-me" {
		t.Errorf("customTop lost: %#v", doc["customTop"])
	}
	servers := doc["mcpServers"].(map[string]any)
	if engram, ok := servers["engram"].(map[string]any); !ok || engram["command"] != "engram" {
		t.Errorf("engram lost or mutated: %#v", servers["engram"])
	}
	odd, ok := servers["odd-agy"].(map[string]any)
	if !ok {
		t.Fatalf("odd-agy missing from mcpServers")
	}
	if odd["command"] != "/opt/bin/odd-agy" || odd["disabled"] != false {
		t.Errorf("odd-agy entry unexpected: %#v", odd)
	}
	args, _ := odd["args"].([]any)
	if len(args) != 1 || args[0] != "mcp" {
		t.Errorf("odd-agy args = %#v, want [mcp] (no --cwd)", args)
	}

	reg, cmd, err = GlobalMCPServerRegistered(fakeHome)
	if err != nil || !reg || cmd != "/opt/bin/odd-agy" {
		t.Fatalf("GlobalMCPServerRegistered = (%t, %q, %v), want (true, /opt/bin/odd-agy, nil)", reg, cmd, err)
	}

	// Idempotent second call: Changed=false, Registered=true, no backup created.
	res2, err := RegisterGlobalMCPServer(fakeHome, "/opt/bin/odd-agy")
	if err != nil {
		t.Fatalf("second RegisterGlobalMCPServer: %v", err)
	}
	if res2.Changed || !res2.Registered || res2.BackupPath != "" || res2.Command != "/opt/bin/odd-agy" {
		t.Fatalf("expected idempotent res2, got %+v", res2)
	}

	// Empty binaryPath defaults to "odd-agy".
	res3, err := RegisterGlobalMCPServer(fakeHome, "   ")
	if err != nil {
		t.Fatalf("RegisterGlobalMCPServer default: %v", err)
	}
	if !res3.Changed || !res3.Registered || res3.Command != "odd-agy" || res3.BackupPath == "" {
		t.Fatalf("unexpected default res3: %+v", res3)
	}

	// disabled: true makes GlobalMCPServerRegistered return false.
	docDisabled := readJSONFile(t, cfgPath)
	docDisabled["mcpServers"].(map[string]any)["odd-agy"].(map[string]any)["disabled"] = true
	writeJSONFile(t, cfgPath, docDisabled)
	reg, cmd, err = GlobalMCPServerRegistered(fakeHome)
	if err != nil || reg || cmd != "" {
		t.Fatalf("disabled entry GlobalMCPServerRegistered = (%t, %q, %v), want (false, \"\", nil)", reg, cmd, err)
	}

	// Unregister creates 0600 backup, removes ONLY odd-agy, preserves engram & customTop.
	un1, err := UnregisterGlobalMCPServer(fakeHome)
	if err != nil {
		t.Fatalf("UnregisterGlobalMCPServer: %v", err)
	}
	if !un1.Changed || un1.Registered || un1.BackupPath == "" {
		t.Fatalf("unexpected un1: %+v", un1)
	}
	unDoc := readJSONFile(t, cfgPath)
	if unDoc["customTop"] != "keep-me" {
		t.Errorf("customTop lost on unregister")
	}
	unServers := unDoc["mcpServers"].(map[string]any)
	if _, hasOdd := unServers["odd-agy"]; hasOdd {
		t.Errorf("odd-agy still present after unregister")
	}
	if _, hasEngram := unServers["engram"]; !hasEngram {
		t.Errorf("engram removed by unregister")
	}

	// Second unregister is a no-op.
	un2, err := UnregisterGlobalMCPServer(fakeHome)
	if err != nil || un2.Changed || un2.Registered || un2.BackupPath != "" {
		t.Fatalf("second UnregisterGlobalMCPServer = %+v, err=%v", un2, err)
	}
}

func TestGlobalMCPServerRejectsSymlinksAndInvalidJSON(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "outside.json")
	outsideDir := filepath.Join(outside, "outside-config")
	const sentinel = `{"mcpServers":{"keep":{"command":"x"}}}` + "\n"
	if err := os.WriteFile(outsideFile, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink at ~/.gemini/config
	homeDirSym := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDirSym, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(homeDirSym, ".gemini", "config")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := GlobalMCPServerRegistered(homeDirSym); err == nil {
		t.Fatalf("expected GlobalMCPServerRegistered to reject config dir symlink")
	}
	if _, err := RegisterGlobalMCPServer(homeDirSym, "odd-agy"); err == nil {
		t.Fatalf("expected RegisterGlobalMCPServer to reject config dir symlink")
	}
	if _, err := UnregisterGlobalMCPServer(homeDirSym); err == nil {
		t.Fatalf("expected UnregisterGlobalMCPServer to reject config dir symlink")
	}
	if entries, _ := os.ReadDir(outsideDir); len(entries) != 0 {
		t.Fatalf("Register wrote through config dir symlink: %v", entries)
	}

	// 2. Symlink at ~/.gemini/config/mcp_config.json
	homeFileSym := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeFileSym, ".gemini", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, GlobalMCPConfigPath(homeFileSym)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := GlobalMCPServerRegistered(homeFileSym); err == nil {
		t.Fatalf("expected GlobalMCPServerRegistered to reject file symlink")
	}
	if _, err := RegisterGlobalMCPServer(homeFileSym, "odd-agy"); err == nil {
		t.Fatalf("expected RegisterGlobalMCPServer to reject file symlink")
	}
	if _, err := UnregisterGlobalMCPServer(homeFileSym); err == nil {
		t.Fatalf("expected UnregisterGlobalMCPServer to reject file symlink")
	}
	if got, _ := os.ReadFile(outsideFile); string(got) != sentinel {
		t.Fatalf("external symlink target altered: %q", string(got))
	}

	// 3. Invalid JSON remains untouched with zero backups.
	homeBad := t.TempDir()
	badPath := GlobalMCPConfigPath(homeBad)
	if err := os.MkdirAll(filepath.Dir(badPath), 0o755); err != nil {
		t.Fatal(err)
	}
	const badRaw = `{"mcpServers": `
	if err := os.WriteFile(badPath, []byte(badRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := GlobalMCPServerRegistered(homeBad); err == nil {
		t.Fatalf("expected error on invalid JSON")
	}
	if _, err := RegisterGlobalMCPServer(homeBad, "odd-agy"); err == nil {
		t.Fatalf("expected error on invalid JSON")
	}
	if _, err := UnregisterGlobalMCPServer(homeBad); err == nil {
		t.Fatalf("expected error on invalid JSON")
	}
	if got, _ := os.ReadFile(badPath); string(got) != badRaw {
		t.Fatalf("invalid mcp_config.json was modified")
	}
	if matches, _ := filepath.Glob(badPath + ".odd-agy.bak.*"); len(matches) != 0 {
		t.Fatalf("unexpected backups on invalid JSON: %v", matches)
	}
}

func TestInitAllowGlobalMCPAndDoctorMCPRegistration(t *testing.T) {
	// Default Init (AllowGlobalMCP=false) -> ZERO writes to ~/.gemini/.
	wsDefault := t.TempDir()
	homeDefault := t.TempDir()
	if _, err := Init(wsDefault, InitOptions{
		HomeDir:  homeDefault,
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
	}); err != nil {
		t.Fatalf("Init default: %v", err)
	}
	if _, err := os.Stat(filepath.Join(homeDefault, ".gemini")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default Init wrote ~/.gemini: err=%v", err)
	}

	// Doctor on agy-oauth (native-only) + unregistered -> mcp-registration is CheckOK.
	repNative, err := Doctor(wsDefault, DoctorOptions{
		HomeDir:  homeDefault,
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
	})
	if err != nil {
		t.Fatalf("Doctor native: %v", err)
	}
	findCheck := func(rep DoctorReport, name string) Check {
		for _, c := range rep.Checks {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("missing check %q in %+v", name, rep.Checks)
		return Check{}
	}
	cNative := findCheck(repNative, "mcp-registration")
	if cNative.Status != CheckOK || !strings.Contains(cNative.Detail, "project-scoped only") {
		t.Errorf("native mcp-registration = %+v, want CheckOK project-scoped only", cNative)
	}

	// Switch to deepseek-hybrid (external-mcp) while unregistered -> CheckWarn.
	profs, err := config.LoadProfiles(wsDefault)
	if err != nil {
		t.Fatal(err)
	}
	profs.ActiveProfile = "deepseek-hybrid"
	if err := config.SaveProfiles(wsDefault, profs); err != nil {
		t.Fatal(err)
	}
	repWarn, err := Doctor(wsDefault, DoctorOptions{
		HomeDir:   homeDefault,
		LookPath:  fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
		LookupEnv: fakeLookupEnv(map[string]string{"DEEPSEEK_API_KEY": "sk-test"}),
	})
	if err != nil {
		t.Fatalf("Doctor external unregistered: %v", err)
	}
	cWarn := findCheck(repWarn, "mcp-registration")
	if cWarn.Status != CheckWarn || !strings.Contains(cWarn.Detail, "external-mcp") || !strings.Contains(cWarn.Detail, "odd-agy permissions enable") {
		t.Errorf("external unregistered mcp-registration = %+v, want CheckWarn", cWarn)
	}

	// Init with AllowGlobalMCP=true registers both settings.json and mcp_config.json using BinaryCommand.
	wsAllow := t.TempDir()
	homeAllow := t.TempDir()
	resAllow, err := Init(wsAllow, InitOptions{
		Profile:        "deepseek-hybrid",
		BinaryCommand:  "/custom/bin/odd-agy",
		AllowGlobalMCP: true,
		HomeDir:        homeAllow,
		LookPath:       fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
	})
	if err != nil {
		t.Fatalf("Init AllowGlobalMCP: %v", err)
	}
	if !resAllow.GlobalMCPAllowed || !resAllow.GlobalMCPRegistered {
		t.Fatalf("unexpected AllowGlobalMCP result: %+v", resAllow)
	}
	allowed, err := CheckGlobalMCPPermissions(homeAllow)
	if err != nil || !allowed {
		t.Fatalf("CheckGlobalMCPPermissions = (%t, %v), want (true, nil)", allowed, err)
	}
	reg, cmd, err := GlobalMCPServerRegistered(homeAllow)
	if err != nil || !reg || cmd != "/custom/bin/odd-agy" {
		t.Fatalf("GlobalMCPServerRegistered = (%t, %q, %v), want (true, /custom/bin/odd-agy, nil)", reg, cmd, err)
	}

	// Doctor now reports mcp-registration CheckOK with command.
	repOK, err := Doctor(wsAllow, DoctorOptions{
		HomeDir:   homeAllow,
		LookPath:  fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
		LookupEnv: fakeLookupEnv(map[string]string{"DEEPSEEK_API_KEY": "sk-test"}),
	})
	if err != nil {
		t.Fatalf("Doctor registered: %v", err)
	}
	cOK := findCheck(repOK, "mcp-registration")
	if cOK.Status != CheckOK || !strings.Contains(cOK.Detail, "command=/custom/bin/odd-agy") {
		t.Errorf("registered mcp-registration = %+v, want CheckOK with command", cOK)
	}
}

func TestResolveBinaryPath(t *testing.T) {
	if got := ResolveBinaryPath("  /explicit/odd-agy  "); got != "/explicit/odd-agy" {
		t.Fatalf("ResolveBinaryPath explicit = %q, want /explicit/odd-agy", got)
	}
	// When no odd-agy is on PATH during go test, must never return *.test test binary.
	t.Setenv("PATH", t.TempDir())
	got := ResolveBinaryPath("")
	if strings.HasSuffix(got, ".test") || strings.HasSuffix(got, ".test.exe") {
		t.Fatalf("ResolveBinaryPath returned test binary %q", got)
	}
	if got != "odd-agy" {
		t.Fatalf("ResolveBinaryPath fallback = %q, want odd-agy", got)
	}
}

func TestInitAllowGlobalMCPUsesResolvedBinaryNotRelativeNodeModules(t *testing.T) {
	t.Run("fallback_to_odd_agy_when_not_on_path", func(t *testing.T) {
		ws := t.TempDir()
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		t.Setenv("PATH", t.TempDir())

		res, err := Init(ws, InitOptions{
			AllowGlobalMCP: true,
			HomeDir:        fakeHome,
			LookPath:       fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
		})
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		if !res.GlobalMCPRegistered {
			t.Fatalf("expected GlobalMCPRegistered=true")
		}

		// Workspace .agents/mcp_config.json keeps project-relative ./node_modules/.bin/odd-agy
		wsMCP := readJSONFile(t, MCPConfigPath(ws))
		wsOdd := wsMCP["mcpServers"].(map[string]any)["odd-agy"].(map[string]any)
		if wsOdd["command"] != "./node_modules/.bin/odd-agy" {
			t.Fatalf("workspace mcp command = %v, want ./node_modules/.bin/odd-agy", wsOdd["command"])
		}

		// Global ~/.gemini/config/mcp_config.json MUST NOT receive relative ./node_modules/.bin/odd-agy
		reg, cmd, err := GlobalMCPServerRegistered(fakeHome)
		if err != nil || !reg {
			t.Fatalf("GlobalMCPServerRegistered = (%t, %q, %v), want registered", reg, cmd, err)
		}
		if cmd == "./node_modules/.bin/odd-agy" || cmd != "odd-agy" {
			t.Fatalf("global mcp command = %q, want resolved binary (odd-agy), never ./node_modules/.bin/odd-agy", cmd)
		}
	})

	t.Run("resolves_odd_agy_from_path", func(t *testing.T) {
		ws := t.TempDir()
		fakeHome := t.TempDir()
		binDir := t.TempDir()
		fakeBin := filepath.Join(binDir, "odd-agy")
		if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", fakeHome)
		t.Setenv("PATH", binDir)

		if _, err := Init(ws, InitOptions{
			AllowGlobalMCP: true,
			HomeDir:        fakeHome,
			LookPath:       fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
		}); err != nil {
			t.Fatalf("Init: %v", err)
		}

		reg, cmd, err := GlobalMCPServerRegistered(fakeHome)
		if err != nil || !reg || cmd != fakeBin {
			t.Fatalf("GlobalMCPServerRegistered = (%t, %q, %v), want (true, %q, nil)", reg, cmd, err, fakeBin)
		}
	})
}

func TestInitAllowGlobalMCPInvalidMCPConfigDoesNotMutateSettings(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{name: "malformed_json", raw: `{"mcpServers": `},
		{name: "non_object_mcp_servers", raw: `{"mcpServers": "bad"}` + "\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			fakeHome := t.TempDir()
			t.Setenv("HOME", fakeHome)

			settingsPath := GlobalSettingsPath(fakeHome)
			if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
				t.Fatal(err)
			}
			const settingsOrig = "{\n  \"theme\": \"dark\"\n}\n"
			if err := os.WriteFile(settingsPath, []byte(settingsOrig), 0o600); err != nil {
				t.Fatal(err)
			}

			mcpPath := GlobalMCPConfigPath(fakeHome)
			if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(mcpPath, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}

			if _, err := Init(ws, InitOptions{
				AllowGlobalMCP: true,
				HomeDir:        fakeHome,
				LookPath:       fakeLookPath(map[string]string{"agy": "/bin/agy"}),
			}); err == nil {
				t.Fatalf("expected Init to fail when global mcp_config.json is %s", tc.name)
			}

			// Neither settings.json nor mcp_config.json may be modified or backed up.
			if got, err := os.ReadFile(settingsPath); err != nil || string(got) != settingsOrig {
				t.Fatalf("settings.json was mutated: err=%v got=%q", err, string(got))
			}
			if got, err := os.ReadFile(mcpPath); err != nil || string(got) != tc.raw {
				t.Fatalf("mcp_config.json was mutated: err=%v got=%q", err, string(got))
			}
			if matches, _ := filepath.Glob(settingsPath + ".odd-agy.bak.*"); len(matches) != 0 {
				t.Fatalf("unexpected settings backups created: %v", matches)
			}
			// Preflight must also abort BEFORE writing .agents/ in workspace (A2).
			if _, err := os.Stat(filepath.Join(ws, ".agents")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Init wrote .agents/ despite failing global MCP preflight: err=%v", err)
			}
		})
	}
}

func TestGlobalMCPPermissionsRejectSymlinks(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "outside-settings.json")
	outsideDir := filepath.Join(outside, "outside-dir")
	const sentinel = `{"theme":"keep"}` + "\n"
	if err := os.WriteFile(outsideFile, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. ~/.gemini symlink
	homeGeminiSym := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(homeGeminiSym, ".gemini")); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckGlobalMCPPermissions(homeGeminiSym); err == nil {
		t.Fatalf("expected CheckGlobalMCPPermissions to reject ~/.gemini symlink")
	}
	if _, err := GrantGlobalMCPPermissions(homeGeminiSym); err == nil {
		t.Fatalf("expected GrantGlobalMCPPermissions to reject ~/.gemini symlink")
	}
	if _, err := RevokeGlobalMCPPermissions(homeGeminiSym); err == nil {
		t.Fatalf("expected RevokeGlobalMCPPermissions to reject ~/.gemini symlink")
	}

	// 2. ~/.gemini/antigravity-cli symlink
	homeCLISym := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeCLISym, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(homeCLISym, ".gemini", "antigravity-cli")); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckGlobalMCPPermissions(homeCLISym); err == nil {
		t.Fatalf("expected CheckGlobalMCPPermissions to reject antigravity-cli symlink")
	}
	if _, err := GrantGlobalMCPPermissions(homeCLISym); err == nil {
		t.Fatalf("expected GrantGlobalMCPPermissions to reject antigravity-cli symlink")
	}
	if _, err := RevokeGlobalMCPPermissions(homeCLISym); err == nil {
		t.Fatalf("expected RevokeGlobalMCPPermissions to reject antigravity-cli symlink")
	}

	// 3. ~/.gemini/antigravity-cli/settings.json symlink
	homeFileSym := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeFileSym, ".gemini", "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, GlobalSettingsPath(homeFileSym)); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckGlobalMCPPermissions(homeFileSym); err == nil {
		t.Fatalf("expected CheckGlobalMCPPermissions to reject settings.json symlink")
	}
	if _, err := GrantGlobalMCPPermissions(homeFileSym); err == nil {
		t.Fatalf("expected GrantGlobalMCPPermissions to reject settings.json symlink")
	}
	if _, err := RevokeGlobalMCPPermissions(homeFileSym); err == nil {
		t.Fatalf("expected RevokeGlobalMCPPermissions to reject settings.json symlink")
	}
	if got, _ := os.ReadFile(outsideFile); string(got) != sentinel {
		t.Fatalf("external symlink target was modified: %q", string(got))
	}
	if entries, _ := os.ReadDir(outsideDir); len(entries) != 0 {
		t.Fatalf("external dir symlink target was written into: %v", entries)
	}
}

func TestGlobalAppMCPPermissionsGrantCheckAndRevoke(t *testing.T) {
	fakeHome := t.TempDir()
	appCfgPath := GlobalAppConfigPath(fakeHome)
	wantPath := filepath.Join(fakeHome, ".gemini", "config", "config.json")
	if appCfgPath != wantPath {
		t.Fatalf("GlobalAppConfigPath = %q, want %q", appCfgPath, wantPath)
	}

	// Missing file -> Check false, Revoke no-op.
	enabled, err := CheckGlobalAppMCPPermissions(fakeHome)
	if err != nil || enabled {
		t.Fatalf("initial CheckGlobalAppMCPPermissions = (%t, %v), want (false, nil)", enabled, err)
	}
	rev0, err := RevokeGlobalAppMCPPermissions(fakeHome)
	if err != nil || rev0.Changed || rev0.Enabled {
		t.Fatalf("Revoke on missing = %+v, err=%v", rev0, err)
	}

	// Seed existing Desktop App config.json with plugins, sidecars, userSettings metadata, and existing rules.
	if err := os.MkdirAll(filepath.Dir(appCfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	original := map[string]any{
		"plugins":  map[string]any{"sample": map[string]any{"enabled": true}},
		"sidecars": []string{"helper-a"},
		"userSettings": map[string]any{
			"permissionGrantsV2Migrated":  true,
			"remoteControlHostname":       "workstation.local",
			"sandboxEnabledAtV2Migration": true,
			"globalPermissionGrants": map[string]any{
				"allow": []string{"Bash(ls)"},
				"ask":   []string{"Bash(git push)"},
				"deny":  []string{"Bash(rm -rf *)"},
			},
		},
	}
	writeJSONFile(t, appCfgPath, original)
	origBytes, err := os.ReadFile(appCfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// Grant creates 0600 backup, preserves all unrelated keys & rules, sets 0600.
	grant1, err := GrantGlobalAppMCPPermissions(fakeHome)
	if err != nil {
		t.Fatalf("GrantGlobalAppMCPPermissions: %v", err)
	}
	if !grant1.Changed || !grant1.Enabled || grant1.BackupPath == "" {
		t.Fatalf("unexpected grant1 result: %+v", grant1)
	}
	if !strings.HasPrefix(grant1.BackupPath, appCfgPath+".odd-agy.bak.") {
		t.Fatalf("unexpected backup path: %q", grant1.BackupPath)
	}
	bakInfo, err := os.Stat(grant1.BackupPath)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if bakInfo.Mode().Perm() != 0o600 {
		t.Errorf("backup perm = %o, want 0600", bakInfo.Mode().Perm())
	}
	bakBytes, err := os.ReadFile(grant1.BackupPath)
	if err != nil || string(bakBytes) != string(origBytes) {
		t.Fatalf("backup mismatch: err=%v\ngot:\n%s\nwant:\n%s", err, bakBytes, origBytes)
	}

	info, err := os.Stat(appCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("config.json perm = %o, want 0600", info.Mode().Perm())
	}

	doc := readJSONFile(t, appCfgPath)
	if plugins, ok := doc["plugins"].(map[string]any); !ok || plugins["sample"] == nil {
		t.Errorf("plugins lost: %#v", doc["plugins"])
	}
	if sidecars, ok := doc["sidecars"].([]any); !ok || len(sidecars) != 1 || sidecars[0] != "helper-a" {
		t.Errorf("sidecars lost: %#v", doc["sidecars"])
	}
	us := doc["userSettings"].(map[string]any)
	if us["permissionGrantsV2Migrated"] != true || us["remoteControlHostname"] != "workstation.local" || us["sandboxEnabledAtV2Migration"] != true {
		t.Errorf("userSettings fields lost: %#v", us)
	}
	grants := us["globalPermissionGrants"].(map[string]any)
	if gotAllow := grants["allow"].([]any); len(gotAllow) != 3 || gotAllow[0] != "Bash(ls)" || gotAllow[1] != "mcp(odd-agy/*)" || gotAllow[2] != "mcp(engram/*)" {
		t.Errorf("allow = %#v", gotAllow)
	}
	if gotAsk := grants["ask"].([]any); len(gotAsk) != 4 || gotAsk[0] != "Bash(git push)" || gotAsk[1] != "mcp(odd-agy/odd_review_consent)" || gotAsk[2] != "mcp(odd-agy/odd_review_abandon)" || gotAsk[3] != "mcp(odd-agy/odd_review_recover)" {
		t.Errorf("ask = %#v", gotAsk)
	}
	if gotDeny := grants["deny"].([]any); len(gotDeny) != 1 || gotDeny[0] != "Bash(rm -rf *)" {
		t.Errorf("deny = %#v", gotDeny)
	}

	enabled, err = CheckGlobalAppMCPPermissions(fakeHome)
	if err != nil || !enabled {
		t.Fatalf("CheckGlobalAppMCPPermissions after grant = (%t, %v)", enabled, err)
	}

	// Idempotent second grant does not rewrite or create a backup.
	grant2, err := GrantGlobalAppMCPPermissions(fakeHome)
	if err != nil {
		t.Fatalf("second GrantGlobalAppMCPPermissions: %v", err)
	}
	if grant2.Changed || !grant2.Enabled || grant2.BackupPath != "" {
		t.Fatalf("expected idempotent grant2 Changed=false Enabled=true BackupPath=\"\", got %+v", grant2)
	}

	// Revoke writes 0600 backup first, removes ONLY the two odd-agy rules, preserves everything else.
	rev1, err := RevokeGlobalAppMCPPermissions(fakeHome)
	if err != nil {
		t.Fatalf("RevokeGlobalAppMCPPermissions: %v", err)
	}
	if !rev1.Changed || rev1.Enabled || rev1.BackupPath == "" {
		t.Fatalf("unexpected rev1 result: %+v", rev1)
	}
	revBakInfo, err := os.Stat(rev1.BackupPath)
	if err != nil || revBakInfo.Mode().Perm() != 0o600 {
		t.Fatalf("revoke backup stat/perm invalid: err=%v perm=%v", err, revBakInfo)
	}

	docAfterRev := readJSONFile(t, appCfgPath)
	if docAfterRev["plugins"] == nil || docAfterRev["sidecars"] == nil {
		t.Errorf("top-level keys lost after revoke: %#v", docAfterRev)
	}
	usAfter := docAfterRev["userSettings"].(map[string]any)
	if usAfter["permissionGrantsV2Migrated"] != true || usAfter["remoteControlHostname"] != "workstation.local" || usAfter["sandboxEnabledAtV2Migration"] != true {
		t.Errorf("userSettings fields lost after revoke: %#v", usAfter)
	}
	grantsAfter := usAfter["globalPermissionGrants"].(map[string]any)
	if gotAllow := grantsAfter["allow"].([]any); len(gotAllow) != 1 || gotAllow[0] != "Bash(ls)" {
		t.Errorf("allow after revoke = %#v", gotAllow)
	}
	if gotAsk := grantsAfter["ask"].([]any); len(gotAsk) != 1 || gotAsk[0] != "Bash(git push)" {
		t.Errorf("ask after revoke = %#v", gotAsk)
	}
	if gotDeny := grantsAfter["deny"].([]any); len(gotDeny) != 1 || gotDeny[0] != "Bash(rm -rf *)" {
		t.Errorf("deny after revoke = %#v", gotDeny)
	}

	enabled, err = CheckGlobalAppMCPPermissions(fakeHome)
	if err != nil || enabled {
		t.Fatalf("CheckGlobalAppMCPPermissions after revoke = (%t, %v)", enabled, err)
	}

	// Idempotent second revoke creates no backup.
	rev2, err := RevokeGlobalAppMCPPermissions(fakeHome)
	if err != nil || rev2.Changed || rev2.Enabled || rev2.BackupPath != "" {
		t.Fatalf("second RevokeGlobalAppMCPPermissions = %+v, err=%v", rev2, err)
	}

	// Fresh home without pre-existing config.json -> Grant works without backup, Revoke creates backup and cleans up.
	freshHome := t.TempDir()
	grantFresh, err := GrantGlobalAppMCPPermissions(freshHome)
	if err != nil {
		t.Fatalf("Grant on fresh home: %v", err)
	}
	if !grantFresh.Changed || !grantFresh.Enabled || grantFresh.BackupPath != "" {
		t.Fatalf("unexpected fresh grant: %+v", grantFresh)
	}
	revFresh, err := RevokeGlobalAppMCPPermissions(freshHome)
	if err != nil || !revFresh.Changed || revFresh.Enabled || revFresh.BackupPath == "" {
		t.Fatalf("unexpected fresh revoke: %+v, err=%v", revFresh, err)
	}
	freshDoc := readJSONFile(t, GlobalAppConfigPath(freshHome))
	if _, hasUS := freshDoc["userSettings"]; hasUS {
		t.Fatalf("expected empty userSettings pruned on fresh revoke, got %#v", freshDoc)
	}
}

func TestGlobalAppMCPPermissionsRejectsSymlinksAndInvalidJSON(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "outside-config.json")
	outsideDir := filepath.Join(outside, "outside-dir")
	const sentinel = `{"plugins":{"keep":true}}` + "\n"
	if err := os.WriteFile(outsideFile, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink at ~/.gemini/config/config.json
	homeFileSym := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeFileSym, ".gemini", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, GlobalAppConfigPath(homeFileSym)); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckGlobalAppMCPPermissions(homeFileSym); err == nil {
		t.Fatalf("expected CheckGlobalAppMCPPermissions to reject config.json symlink")
	}
	if _, err := GrantGlobalAppMCPPermissions(homeFileSym); err == nil {
		t.Fatalf("expected GrantGlobalAppMCPPermissions to reject config.json symlink")
	}
	if _, err := RevokeGlobalAppMCPPermissions(homeFileSym); err == nil {
		t.Fatalf("expected RevokeGlobalAppMCPPermissions to reject config.json symlink")
	}
	if got, _ := os.ReadFile(outsideFile); string(got) != sentinel {
		t.Fatalf("external symlink target altered: %q", string(got))
	}

	// 2. Symlink at ~/.gemini/config
	homeDirSym := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDirSym, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(homeDirSym, ".gemini", "config")); err != nil {
		t.Fatal(err)
	}
	if _, err := GrantGlobalAppMCPPermissions(homeDirSym); err == nil {
		t.Fatalf("expected GrantGlobalAppMCPPermissions to reject config dir symlink")
	}
	if entries, _ := os.ReadDir(outsideDir); len(entries) != 0 {
		t.Fatalf("Grant wrote through config dir symlink: %v", entries)
	}

	// 3. Corrupt JSON and invalid nested types leave config.json byte-identical with zero backups.
	cases := []struct {
		name string
		raw  string
	}{
		{name: "malformed_json", raw: `{"userSettings": `},
		{name: "non_object_user_settings", raw: "{\n  \"userSettings\": \"invalid\"\n}\n"},
		{name: "non_object_global_grants", raw: "{\n  \"userSettings\": {\n    \"globalPermissionGrants\": 123\n  }\n}\n"},
		{name: "non_array_allow", raw: "{\n  \"userSettings\": {\n    \"globalPermissionGrants\": {\n      \"allow\": {}\n    }\n  }\n}\n"},
		{name: "non_array_ask", raw: "{\n  \"userSettings\": {\n    \"globalPermissionGrants\": {\n      \"ask\": \"bad\"\n    }\n  }\n}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			homeBad := t.TempDir()
			p := GlobalAppConfigPath(homeBad)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := CheckGlobalAppMCPPermissions(homeBad); err == nil {
				t.Fatalf("expected Check error for %s", tc.name)
			}
			if _, err := GrantGlobalAppMCPPermissions(homeBad); err == nil {
				t.Fatalf("expected Grant error for %s", tc.name)
			}
			if _, err := RevokeGlobalAppMCPPermissions(homeBad); err == nil {
				t.Fatalf("expected Revoke error for %s", tc.name)
			}
			if got, _ := os.ReadFile(p); string(got) != tc.raw {
				t.Fatalf("invalid config.json mutated for %s", tc.name)
			}
			if matches, _ := filepath.Glob(p + ".odd-agy.bak.*"); len(matches) != 0 {
				t.Fatalf("unexpected backups on invalid config.json: %v", matches)
			}
		})
	}
}

func TestEnableAndDisableGlobalMCPPreflightAcrossAllThreeFiles(t *testing.T) {
	t.Run("corrupt_app_config_leaves_settings_and_mcp_config_identical", func(t *testing.T) {
		home := t.TempDir()
		settingsPath := GlobalSettingsPath(home)
		appCfgPath := GlobalAppConfigPath(home)
		mcpPath := GlobalMCPConfigPath(home)

		for p, content := range map[string]string{
			settingsPath: "{\n  \"theme\": \"dark\"\n}\n",
			appCfgPath:   `{"userSettings": `,
			mcpPath:      "{\n  \"mcpServers\": {}\n}\n",
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		if _, _, err := EnableGlobalMCP(home, "odd-agy"); err == nil {
			t.Fatalf("expected EnableGlobalMCP to fail on corrupt config.json")
		}
		if _, _, err := DisableGlobalMCP(home); err == nil {
			t.Fatalf("expected DisableGlobalMCP to fail on corrupt config.json")
		}
		if got, _ := os.ReadFile(settingsPath); string(got) != "{\n  \"theme\": \"dark\"\n}\n" {
			t.Fatalf("settings.json mutated despite config.json preflight failure: %q", string(got))
		}
		if got, _ := os.ReadFile(mcpPath); string(got) != "{\n  \"mcpServers\": {}\n}\n" {
			t.Fatalf("mcp_config.json mutated despite config.json preflight failure: %q", string(got))
		}
		if matches, _ := filepath.Glob(settingsPath + ".odd-agy.bak.*"); len(matches) != 0 {
			t.Fatalf("unexpected settings backups: %v", matches)
		}
		if matches, _ := filepath.Glob(mcpPath + ".odd-agy.bak.*"); len(matches) != 0 {
			t.Fatalf("unexpected mcp_config backups: %v", matches)
		}
	})

	t.Run("symlinked_app_config_leaves_settings_and_mcp_config_identical", func(t *testing.T) {
		home := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside.json")
		if err := os.WriteFile(outside, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		settingsPath := GlobalSettingsPath(home)
		appCfgPath := GlobalAppConfigPath(home)
		mcpPath := GlobalMCPConfigPath(home)
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(appCfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(settingsPath, []byte(`{"theme":"dark"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, appCfgPath); err != nil {
			t.Fatal(err)
		}

		if _, _, err := EnableGlobalMCP(home, "odd-agy"); err == nil {
			t.Fatalf("expected EnableGlobalMCP to fail on symlinked config.json")
		}
		if got, _ := os.ReadFile(settingsPath); string(got) != `{"theme":"dark"}`+"\n" {
			t.Fatalf("settings.json mutated despite symlinked config.json")
		}
		if got, _ := os.ReadFile(mcpPath); string(got) != `{"mcpServers":{}}`+"\n" {
			t.Fatalf("mcp_config.json mutated despite symlinked config.json")
		}
	})

	t.Run("corrupt_mcp_config_leaves_app_config_byte_identical", func(t *testing.T) {
		home := t.TempDir()
		appCfgPath := GlobalAppConfigPath(home)
		mcpPath := GlobalMCPConfigPath(home)
		const appOrig = "{\n  \"plugins\": {\"keep\": true}\n}\n"
		if err := os.MkdirAll(filepath.Dir(appCfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(appCfgPath, []byte(appOrig), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mcpPath, []byte(`{"mcpServers": `), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, _, err := EnableGlobalMCP(home, "odd-agy"); err == nil {
			t.Fatalf("expected EnableGlobalMCP to fail on corrupt mcp_config.json")
		}
		if got, _ := os.ReadFile(appCfgPath); string(got) != appOrig {
			t.Fatalf("config.json mutated despite corrupt mcp_config.json: %q", string(got))
		}
		if matches, _ := filepath.Glob(appCfgPath + ".odd-agy.bak.*"); len(matches) != 0 {
			t.Fatalf("unexpected config.json backups: %v", matches)
		}
	})

	t.Run("plain_init_never_writes_gemini_while_enable_updates_all_three", func(t *testing.T) {
		ws := t.TempDir()
		home := t.TempDir()
		if _, err := Init(ws, InitOptions{
			HomeDir:  home,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
		}); err != nil {
			t.Fatalf("plain Init: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, ".gemini")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("plain Init touched ~/.gemini: err=%v", err)
		}

		permRes, regRes, err := EnableGlobalMCP(home, "/opt/odd-agy")
		if err != nil {
			t.Fatalf("EnableGlobalMCP: %v", err)
		}
		if !permRes.Enabled || !permRes.AppEnabled || !regRes.Registered {
			t.Fatalf("unexpected EnableGlobalMCP results: perm=%+v reg=%+v", permRes, regRes)
		}
		if ok, err := CheckGlobalMCPPermissions(home); err != nil || !ok {
			t.Fatalf("CheckGlobalMCPPermissions = (%t, %v)", ok, err)
		}
		if ok, err := CheckGlobalAppMCPPermissions(home); err != nil || !ok {
			t.Fatalf("CheckGlobalAppMCPPermissions = (%t, %v)", ok, err)
		}
		if reg, cmd, err := GlobalMCPServerRegistered(home); err != nil || !reg || cmd != "/opt/odd-agy" {
			t.Fatalf("GlobalMCPServerRegistered = (%t, %q, %v)", reg, cmd, err)
		}
	})
}

func TestGlobalEngramMCPRegistrationAndDoctorCheck(t *testing.T) {
	// 1. When engram is on PATH, EnableGlobalMCP registers engram alongside odd-agy and DisableGlobalMCP removes it cleanly.
	t.Run("registers_managed_engram_and_revokes_only_managed", func(t *testing.T) {
		home := t.TempDir()
		binDir := t.TempDir()
		engramBin := filepath.Join(binDir, "engram")
		if err := os.WriteFile(engramBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)

		permRes, regRes, err := EnableGlobalMCP(home, "/opt/odd-agy")
		if err != nil {
			t.Fatalf("EnableGlobalMCP: %v", err)
		}
		if !permRes.Enabled || !permRes.AppEnabled || !regRes.Registered {
			t.Fatalf("unexpected EnableGlobalMCP results: perm=%+v reg=%+v", permRes, regRes)
		}

		mcpDoc := readJSONFile(t, GlobalMCPConfigPath(home))
		servers := mcpDoc["mcpServers"].(map[string]any)
		engramEntry, ok := servers["engram"].(map[string]any)
		if !ok {
			t.Fatalf("expected engram registered in ~/.gemini/config/mcp_config.json, got %#v", servers)
		}
		if engramEntry["command"] != "engram" {
			t.Errorf("engram command = %v, want engram", engramEntry["command"])
		}
		engramArgs, _ := engramEntry["args"].([]any)
		if len(engramArgs) != 1 || engramArgs[0] != "mcp" {
			t.Errorf("engram args = %#v, want [mcp]", engramArgs)
		}

		// DisableGlobalMCP removes managed engram as well as odd-agy.
		if _, _, err := DisableGlobalMCP(home); err != nil {
			t.Fatalf("DisableGlobalMCP: %v", err)
		}
		afterDoc := readJSONFile(t, GlobalMCPConfigPath(home))
		afterServers := afterDoc["mcpServers"].(map[string]any)
		if _, hasEngram := afterServers["engram"]; hasEngram {
			t.Fatalf("expected odd-agy-managed engram to be removed on DisableGlobalMCP, got %#v", afterServers)
		}
		if _, hasOdd := afterServers["odd-agy"]; hasOdd {
			t.Fatalf("expected odd-agy removed on DisableGlobalMCP, got %#v", afterServers)
		}
	})

	// 2. Pre-existing user-owned engram entry is preserved by both EnableGlobalMCP and DisableGlobalMCP.
	t.Run("preserves_preexisting_user_owned_engram", func(t *testing.T) {
		home := t.TempDir()
		binDir := t.TempDir()
		engramBin := filepath.Join(binDir, "engram")
		if err := os.WriteFile(engramBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)

		mcpPath := GlobalMCPConfigPath(home)
		if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
			t.Fatal(err)
		}
		writeJSONFile(t, mcpPath, map[string]any{
			"mcpServers": map[string]any{
				"engram": map[string]any{
					"command": "/custom/engram",
					"args":    []string{"mcp", "--port", "7777"},
				},
			},
		})

		if _, _, err := EnableGlobalMCP(home, "/opt/odd-agy"); err != nil {
			t.Fatalf("EnableGlobalMCP: %v", err)
		}
		docAfterEnable := readJSONFile(t, mcpPath)
		engramEnable := docAfterEnable["mcpServers"].(map[string]any)["engram"].(map[string]any)
		if engramEnable["command"] != "/custom/engram" {
			t.Fatalf("EnableGlobalMCP overwrote user-owned engram: %#v", engramEnable)
		}

		if _, _, err := DisableGlobalMCP(home); err != nil {
			t.Fatalf("DisableGlobalMCP: %v", err)
		}
		docAfterDisable := readJSONFile(t, mcpPath)
		serversAfterDisable := docAfterDisable["mcpServers"].(map[string]any)
		engramDisable, ok := serversAfterDisable["engram"].(map[string]any)
		if !ok || engramDisable["command"] != "/custom/engram" {
			t.Fatalf("DisableGlobalMCP removed or altered user-owned engram: %#v", serversAfterDisable)
		}
	})

	// 3. Doctor engram-mcp-registration check: warn when missing & engram on PATH, ok when registered, ok/skipped when engram absent.
	t.Run("doctor_engram_mcp_registration_check", func(t *testing.T) {
		ws := t.TempDir()
		home := t.TempDir()
		if _, err := Init(ws, InitOptions{
			HomeDir:  home,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		}); err != nil {
			t.Fatalf("Init: %v", err)
		}

		findCheck := func(rep DoctorReport, name string) Check {
			for _, c := range rep.Checks {
				if c.Name == name {
					return c
				}
			}
			t.Fatalf("missing check %q in %+v", name, rep.Checks)
			return Check{}
		}

		// engram NOT on PATH -> skipped/ok.
		repNoEngram, err := Doctor(ws, DoctorOptions{
			HomeDir:  home,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		})
		if err != nil {
			t.Fatalf("Doctor no engram: %v", err)
		}
		cSkip := findCheck(repNoEngram, "engram-mcp-registration")
		if cSkip.Status != CheckOK {
			t.Errorf("engram-mcp-registration without engram = %+v, want CheckOK", cSkip)
		}

		// engram on PATH but missing from ~/.gemini/config/mcp_config.json -> warn with remediation.
		repMissing, err := Doctor(ws, DoctorOptions{
			HomeDir:  home,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
		})
		if err != nil {
			t.Fatalf("Doctor missing engram registration: %v", err)
		}
		cWarn := findCheck(repMissing, "engram-mcp-registration")
		if cWarn.Status != CheckWarn || !strings.Contains(cWarn.Detail, "odd-agy permissions enable") {
			t.Errorf("engram-mcp-registration missing = %+v, want CheckWarn mentioning 'odd-agy permissions enable'", cWarn)
		}

		// Enable global MCP with engram on PATH -> CheckOK.
		binDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(binDir, "engram"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		if _, _, err := EnableGlobalMCP(home, "odd-agy"); err != nil {
			t.Fatalf("EnableGlobalMCP: %v", err)
		}
		repOK, err := Doctor(ws, DoctorOptions{
			HomeDir:  home,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
		})
		if err != nil {
			t.Fatalf("Doctor registered: %v", err)
		}
		cOK := findCheck(repOK, "engram-mcp-registration")
		if cOK.Status != CheckOK {
			t.Errorf("engram-mcp-registration registered = %+v, want CheckOK", cOK)
		}
	})

	// 4. Preflight rejects symlinked or corrupt global-mcp-managed.json with zero writes to ~/.gemini/.
	t.Run("preflight_rejects_managed_metadata_symlink_and_corrupt_json", func(t *testing.T) {
		for _, tc := range []string{"symlink", "corrupt"} {
			t.Run(tc, func(t *testing.T) {
				home := t.TempDir()
				settingsPath := GlobalSettingsPath(home)
				if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
					t.Fatal(err)
				}
				const settingsOrig = "{\n  \"theme\": \"dark\"\n}\n"
				if err := os.WriteFile(settingsPath, []byte(settingsOrig), 0o600); err != nil {
					t.Fatal(err)
				}

				managedPath := GlobalMCPManagedPath(home)
				if err := os.MkdirAll(filepath.Dir(managedPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if tc == "symlink" {
					outside := filepath.Join(t.TempDir(), "outside.json")
					if err := os.WriteFile(outside, []byte(`{}`), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outside, managedPath); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.WriteFile(managedPath, []byte(`{"managedServers": `), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				if _, _, err := EnableGlobalMCP(home, "odd-agy"); err == nil {
					t.Fatalf("expected EnableGlobalMCP to fail on %s global-mcp-managed.json", tc)
				}
				if got, _ := os.ReadFile(settingsPath); string(got) != settingsOrig {
					t.Fatalf("settings.json mutated despite %s managed metadata", tc)
				}
				if _, err := os.Stat(GlobalMCPConfigPath(home)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("mcp_config.json created despite %s managed metadata: err=%v", tc, err)
				}
			})
		}
	})

	// 5. Blocker 1: stale managed engram pruned when absent + !engramOnPath, and EngramRegistered reflects live enabled entry.
	t.Run("prunes_stale_managed_engram_and_computes_engram_registered_accurately", func(t *testing.T) {
		home := t.TempDir()
		binDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(binDir, "engram"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		// Step A: Register with engram on PATH -> engram managed & registered.
		t.Setenv("PATH", binDir)
		_, regA, err := EnableGlobalMCP(home, "/opt/odd-agy")
		if err != nil {
			t.Fatalf("EnableGlobalMCP with engram: %v", err)
		}
		if !regA.EngramRegistered || !regA.EngramManaged {
			t.Fatalf("expected EngramRegistered=true EngramManaged=true, got %+v", regA)
		}

		// Step B: User deletes engram from mcp_config.json while engram is no longer on PATH, then re-enables.
		mcpPath := GlobalMCPConfigPath(home)
		writeJSONFile(t, mcpPath, map[string]any{
			"mcpServers": map[string]any{},
		})
		t.Setenv("PATH", t.TempDir())
		_, regB, err := EnableGlobalMCP(home, "/opt/odd-agy")
		if err != nil {
			t.Fatalf("EnableGlobalMCP without engram: %v", err)
		}
		if regB.EngramRegistered {
			t.Fatalf("EngramRegistered = true when engram absent from mcp_config.json, want false (%+v)", regB)
		}
		if regB.EngramManaged {
			t.Fatalf("EngramManaged = true when engram absent and not on PATH, want false (%+v)", regB)
		}
		if _, err := os.Stat(GlobalMCPManagedPath(home)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected stale global-mcp-managed.json pruned, stat err=%v", err)
		}

		// Step C: User later adds custom user-owned engram; DisableGlobalMCP must NOT delete it.
		writeJSONFile(t, mcpPath, map[string]any{
			"mcpServers": map[string]any{
				"odd-agy": map[string]any{"command": "/opt/odd-agy", "args": []string{"mcp"}, "disabled": false},
				"engram":  map[string]any{"command": "/user/custom-engram", "args": []string{"mcp"}},
			},
		})
		if _, _, err := DisableGlobalMCP(home); err != nil {
			t.Fatalf("DisableGlobalMCP: %v", err)
		}
		afterDoc := readJSONFile(t, mcpPath)
		afterServers := afterDoc["mcpServers"].(map[string]any)
		userEngram, ok := afterServers["engram"].(map[string]any)
		if !ok || userEngram["command"] != "/user/custom-engram" {
			t.Fatalf("DisableGlobalMCP deleted or altered user-owned engram after stale pruning: %#v", afterServers)
		}

		// Step D: Disabled user-owned engram -> EngramRegistered must be false (matching GlobalEngramMCPServerRegistered).
		writeJSONFile(t, mcpPath, map[string]any{
			"mcpServers": map[string]any{
				"engram": map[string]any{"command": "/user/custom-engram", "args": []string{"mcp"}, "disabled": true},
			},
		})
		_, regDisabled, err := EnableGlobalMCP(home, "/opt/odd-agy")
		if err != nil {
			t.Fatalf("EnableGlobalMCP with disabled user engram: %v", err)
		}
		if regDisabled.EngramRegistered {
			t.Fatalf("EngramRegistered = true for disabled engram, want false (%+v)", regDisabled)
		}
		wantReg, _, _, err := GlobalEngramMCPServerRegistered(home)
		if err != nil || wantReg != regDisabled.EngramRegistered {
			t.Fatalf("EngramRegistered mismatch vs GlobalEngramMCPServerRegistered: (%t, %t, %v)", regDisabled.EngramRegistered, wantReg, err)
		}
		// Idempotent second EnableGlobalMCP (!mcpChanged && !managedChanged) also returns EngramRegistered=false.
		_, regDisabled2, err := EnableGlobalMCP(home, "/opt/odd-agy")
		if err != nil {
			t.Fatalf("second EnableGlobalMCP with disabled user engram: %v", err)
		}
		if regDisabled2.Changed || regDisabled2.EngramRegistered {
			t.Fatalf("second EnableGlobalMCP with disabled user engram = %+v, want Changed=false EngramRegistered=false", regDisabled2)
		}
	})

	// 6. Blocker 2: non-object mcpServers.odd-agy / mcpServers.engram rejected in preflight; "engram": null replaced cleanly; fractional schemaVersion rejected.
	t.Run("preflight_rejects_non_object_server_entries_and_replaces_null_engram", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			servers map[string]any
		}{
			{name: "engram_string", servers: map[string]any{"engram": "bad"}},
			{name: "engram_array", servers: map[string]any{"engram": []string{"engram"}}},
			{name: "odd_agy_number", servers: map[string]any{"odd-agy": 42}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				settingsPath := GlobalSettingsPath(home)
				if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
					t.Fatal(err)
				}
				const settingsOrig = "{\n  \"theme\": \"dark\"\n}\n"
				if err := os.WriteFile(settingsPath, []byte(settingsOrig), 0o600); err != nil {
					t.Fatal(err)
				}
				mcpPath := GlobalMCPConfigPath(home)
				if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
					t.Fatal(err)
				}
				writeJSONFile(t, mcpPath, map[string]any{"mcpServers": tc.servers})

				if _, _, err := EnableGlobalMCP(home, "odd-agy"); err == nil {
					t.Fatalf("expected EnableGlobalMCP to fail on non-object %s", tc.name)
				}
				if got, _ := os.ReadFile(settingsPath); string(got) != settingsOrig {
					t.Fatalf("settings.json mutated despite non-object %s preflight failure", tc.name)
				}
			})
		}

		// Fractional schemaVersion 1.5 in global-mcp-managed.json must fail preflight with zero writes.
		homeFrac := t.TempDir()
		settingsFrac := GlobalSettingsPath(homeFrac)
		if err := os.MkdirAll(filepath.Dir(settingsFrac), 0o755); err != nil {
			t.Fatal(err)
		}
		const settingsOrig = "{\n  \"theme\": \"dark\"\n}\n"
		if err := os.WriteFile(settingsFrac, []byte(settingsOrig), 0o600); err != nil {
			t.Fatal(err)
		}
		managedFrac := GlobalMCPManagedPath(homeFrac)
		if err := os.MkdirAll(filepath.Dir(managedFrac), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(managedFrac, []byte(`{"schemaVersion": 1.5, "managedServers": ["engram"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := EnableGlobalMCP(homeFrac, "odd-agy"); err == nil {
			t.Fatalf("expected EnableGlobalMCP to reject fractional schemaVersion 1.5")
		}
		if got, _ := os.ReadFile(settingsFrac); string(got) != settingsOrig {
			t.Fatalf("settings.json mutated despite fractional schemaVersion")
		}

		// "engram": null is treated as absent and replaced cleanly when engram is on PATH.
		homeNull := t.TempDir()
		binDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(binDir, "engram"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		mcpNull := GlobalMCPConfigPath(homeNull)
		if err := os.MkdirAll(filepath.Dir(mcpNull), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mcpNull, []byte("{\n  \"mcpServers\": {\n    \"engram\": null\n  }\n}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, regNull, err := EnableGlobalMCP(homeNull, "/opt/odd-agy")
		if err != nil {
			t.Fatalf("EnableGlobalMCP with null engram: %v", err)
		}
		if !regNull.EngramRegistered || !regNull.EngramManaged {
			t.Fatalf("expected null engram replaced & managed, got %+v", regNull)
		}
		docNull := readJSONFile(t, mcpNull)
		engramNull, ok := docNull["mcpServers"].(map[string]any)["engram"].(map[string]any)
		if !ok || engramNull["command"] != "engram" {
			t.Fatalf("null engram not replaced cleanly: %#v", docNull["mcpServers"])
		}
	})

	// 7. R3-001 / R4-004: UnregisterGlobalMCPServer reports EngramRegistered=false for disabled, null, or empty-command user-owned engram.
	t.Run("unregister_reports_engram_registered_false_when_user_engram_disabled_null_or_empty", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			engram any
		}{
			{
				name:   "disabled_user_engram",
				engram: map[string]any{"command": "/user/engram", "args": []string{"mcp"}, "disabled": true},
			},
			{
				name:   "null_user_engram",
				engram: nil,
			},
			{
				name:   "empty_command_user_engram",
				engram: map[string]any{"command": "   ", "args": []string{"mcp"}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				mcpPath := GlobalMCPConfigPath(home)
				if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
					t.Fatal(err)
				}

				// Case A: odd-agy present (Changed=true).
				writeJSONFile(t, mcpPath, map[string]any{
					"mcpServers": map[string]any{
						ManagedMCPKey: map[string]any{"command": "odd-agy", "args": []string{"mcp"}, "disabled": false},
						EngramMCPKey:  tc.engram,
					},
				})
				un1, err := UnregisterGlobalMCPServer(home)
				if err != nil {
					t.Fatalf("UnregisterGlobalMCPServer (Changed=true): %v", err)
				}
				if !un1.Changed || un1.EngramRegistered {
					t.Fatalf("UnregisterGlobalMCPServer (Changed=true) = %+v, want Changed=true EngramRegistered=false", un1)
				}

				// Case B: odd-agy absent (Changed=false).
				un2, err := UnregisterGlobalMCPServer(home)
				if err != nil {
					t.Fatalf("UnregisterGlobalMCPServer (Changed=false): %v", err)
				}
				if un2.Changed || un2.EngramRegistered {
					t.Fatalf("UnregisterGlobalMCPServer (Changed=false) = %+v, want Changed=false EngramRegistered=false", un2)
				}
			})
		}
	})

	// 8. R4-001: If writeGlobalMCPManaged fails after writing mcp_config.json, mcp_config.json is rolled back cleanly.
	t.Run("rolls_back_mcp_config_when_write_global_mcp_managed_fails", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0o500 does not block root writes")
		}
		binDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(binDir, "engram"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)

		// Subcase A: pre-existing mcp_config.json is rolled back to its original bytes.
		homeExisting := t.TempDir()
		mcpPathExisting := GlobalMCPConfigPath(homeExisting)
		if err := os.MkdirAll(filepath.Dir(mcpPathExisting), 0o755); err != nil {
			t.Fatal(err)
		}
		const origMCP = "{\n  \"customTop\": \"keep\",\n  \"mcpServers\": {}\n}\n"
		if err := os.WriteFile(mcpPathExisting, []byte(origMCP), 0o600); err != nil {
			t.Fatal(err)
		}
		configDirExisting := filepath.Join(homeExisting, ".config")
		if err := os.MkdirAll(configDirExisting, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(configDirExisting, 0o700) })

		if _, err := RegisterGlobalMCPServer(homeExisting, "/opt/odd-agy"); err == nil {
			t.Fatalf("expected RegisterGlobalMCPServer to fail when ~/.config is read-only")
		}
		gotMCP, err := os.ReadFile(mcpPathExisting)
		if err != nil {
			t.Fatalf("read mcp_config.json after rollback: %v", err)
		}
		if string(gotMCP) != origMCP {
			t.Fatalf("mcp_config.json not rolled back:\ngot:\n%s\nwant:\n%s", string(gotMCP), origMCP)
		}

		// Subcase B: non-existent mcp_config.json is removed on rollback.
		homeNew := t.TempDir()
		configDirNew := filepath.Join(homeNew, ".config")
		if err := os.MkdirAll(configDirNew, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(configDirNew, 0o700) })

		if _, err := RegisterGlobalMCPServer(homeNew, "/opt/odd-agy"); err == nil {
			t.Fatalf("expected RegisterGlobalMCPServer to fail when ~/.config is read-only")
		}
		if _, err := os.Stat(GlobalMCPConfigPath(homeNew)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected newly created mcp_config.json to be removed on rollback, stat err=%v", err)
		}
	})

	// 9. R4-002: Doctor reports accurate non-misleading status for user-owned disabled engram (no 'odd-agy permissions enable').
	t.Run("doctor_user_owned_disabled_engram_status", func(t *testing.T) {
		ws := t.TempDir()
		home := t.TempDir()
		if _, err := Init(ws, InitOptions{
			HomeDir:  home,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		}); err != nil {
			t.Fatalf("Init: %v", err)
		}

		mcpPath := GlobalMCPConfigPath(home)
		if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
			t.Fatal(err)
		}
		writeJSONFile(t, mcpPath, map[string]any{
			"mcpServers": map[string]any{
				"engram": map[string]any{
					"command":  "/custom/engram",
					"args":     []string{"mcp"},
					"disabled": true,
				},
			},
		})

		rep, err := Doctor(ws, DoctorOptions{
			HomeDir:  home,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
		})
		if err != nil {
			t.Fatalf("Doctor: %v", err)
		}
		var engramCheck Check
		var found bool
		for _, c := range rep.Checks {
			if c.Name == "engram-mcp-registration" {
				engramCheck = c
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing engram-mcp-registration check: %+v", rep.Checks)
		}
		if strings.Contains(engramCheck.Detail, "odd-agy permissions enable") {
			t.Fatalf("user-owned disabled engram check should NOT recommend 'odd-agy permissions enable': %+v", engramCheck)
		}
		if !strings.Contains(engramCheck.Detail, "disabled") || !strings.Contains(engramCheck.Detail, "user") {
			t.Fatalf("user-owned disabled engram check detail = %q, want mention of user and disabled", engramCheck.Detail)
		}
	})
}

func TestUnregisterGlobalMCPServerMalformedEngramDoesNotMutateDisk(t *testing.T) {
	home := t.TempDir()
	mcpPath := GlobalMCPConfigPath(home)
	if err := os.MkdirAll(filepath.Dir(mcpPath), 0o755); err != nil {
		t.Fatal(err)
	}

	const origRaw = "{\n  \"mcpServers\": {\n    \"odd-agy\": {\n      \"command\": \"odd-agy\",\n      \"args\": [\"mcp\"],\n      \"disabled\": false\n    },\n    \"engram\": \"not-an-object\"\n  }\n}\n"
	if err := os.WriteFile(mcpPath, []byte(origRaw), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := UnregisterGlobalMCPServer(home); err == nil {
		t.Fatalf("expected UnregisterGlobalMCPServer to fail on non-object mcpServers.engram")
	}

	gotRaw, err := os.ReadFile(mcpPath)
	if err != nil {
		t.Fatalf("read mcp_config.json: %v", err)
	}
	if string(gotRaw) != origRaw {
		t.Fatalf("mcp_config.json mutated on error:\ngot:\n%s\nwant:\n%s", string(gotRaw), origRaw)
	}
	if matches, err := filepath.Glob(mcpPath + ".odd-agy.bak.*"); err != nil {
		t.Fatal(err)
	} else if len(matches) != 0 {
		t.Fatalf("expected zero backup files created on error, got %v", matches)
	}
}

func TestDetectEngramMCPPlugins(t *testing.T) {
	t.Run("empty_home_and_missing_roots_return_empty_nil", func(t *testing.T) {
		got, err := DetectEngramMCPPlugins("")
		if err != nil || len(got) != 0 {
			t.Fatalf("DetectEngramMCPPlugins(\"\") = (%+v, %v), want (empty, nil)", got, err)
		}

		home := t.TempDir()
		got, err = DetectEngramMCPPlugins(home)
		if err != nil || len(got) != 0 {
			t.Fatalf("DetectEngramMCPPlugins(emptyHome) = (%+v, %v), want (empty, nil)", got, err)
		}
	})

	t.Run("scans_both_roots_matches_key_and_command_basename_skips_disabled_and_falls_back_safely", func(t *testing.T) {
		home := t.TempDir()
		cliPlugins := filepath.Join(home, ".gemini", "antigravity-cli", "plugins")
		cfgPlugins := filepath.Join(home, ".gemini", "config", "plugins")
		if err := os.MkdirAll(cliPlugins, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgPlugins, 0o755); err != nil {
			t.Fatal(err)
		}

		// Non-directory entry under plugin root must be ignored.
		if err := os.WriteFile(filepath.Join(cliPlugins, "README.txt"), []byte("ignore me"), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. CLI plugin with plugin.json name + mcp_config.json + secret env (must never leak) + duplicate server across .mcp.json.
		p1 := filepath.Join(cliPlugins, "gentle-ai-engram")
		if err := os.MkdirAll(p1, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p1, "plugin.json"), []byte(`{"name":"gentle-ai"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		p1Cfg := filepath.Join(p1, "mcp_config.json")
		if err := os.WriteFile(p1Cfg, []byte(`{
			"mcpServers": {
				"engram": {
					"command": "engram",
					"args": ["mcp"],
					"env": {"PLUGIN_SECRET": "super-secret-plugin-token"}
				},
				"disabled-engram": {
					"command": "engram",
					"disabled": true
				},
				"null-engram": null,
				"empty-cmd-engram": {
					"command": "   "
				},
				"engram-http": {
					"url": "http://127.0.0.1:7437/mcp"
				},
				"engram-sse": {
					"serverUrl": "http://127.0.0.1:7437/sse"
				},
				"engram-empty-url": {
					"url": "   "
				},
				"engram-http-disabled": {
					"url": "http://127.0.0.1:7437/mcp",
					"disabled": true
				},
				"other": {
					"command": "other-tool"
				}
			}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}
		// Same server key in .mcp.json must be deduplicated by (PluginDir, ServerName).
		if err := os.WriteFile(filepath.Join(p1, ".mcp.json"), []byte(`{"mcpServers":{"engram":{"command":"engram"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}

		// 2. Config plugin without plugin.json (falls back to entry name) + mcp.json matching command basename with .EXE.
		p2 := filepath.Join(cfgPlugins, "custom-mem")
		if err := os.MkdirAll(p2, 0o755); err != nil {
			t.Fatal(err)
		}
		p2Cfg := filepath.Join(p2, "mcp.json")
		if err := os.WriteFile(p2Cfg, []byte(`{
			"mcpServers": {
				"memory-store": {
					"command": "C:\\tools\\ENGRAM.EXE",
					"args": ["mcp"]
				}
			}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}

		// 3. Malformed JSON fallback when plugin dir or plugin.json name contains "engram".
		p3 := filepath.Join(cliPlugins, "broken-engram-plugin")
		if err := os.MkdirAll(p3, 0o755); err != nil {
			t.Fatal(err)
		}
		p3Cfg := filepath.Join(p3, ".mcp.json")
		if err := os.WriteFile(p3Cfg, []byte(`{not valid json`), 0o644); err != nil {
			t.Fatal(err)
		}

		// 4. Engram-named dir with valid mcpServers where engram is explicitly disabled -> must NOT fall back.
		p4 := filepath.Join(cliPlugins, "disabled-engram-plugin")
		if err := os.MkdirAll(p4, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p4, "mcp_config.json"), []byte(`{"mcpServers":{"engram":{"command":"engram","disabled":true}}}`), 0o644); err != nil {
			t.Fatal(err)
		}

		// 5. Engram-named dir with NO MCP config file -> skipped.
		p5 := filepath.Join(cliPlugins, "empty-engram-dir")
		if err := os.MkdirAll(p5, 0o755); err != nil {
			t.Fatal(err)
		}

		got, err := DetectEngramMCPPlugins(home)
		if err != nil {
			t.Fatalf("DetectEngramMCPPlugins: %v", err)
		}
		want := []EngramMCPPlugin{
			{
				PluginName: "broken-engram-plugin",
				ServerName: "engram",
				PluginDir:  p3,
				ConfigPath: p3Cfg,
			},
			{
				PluginName: "gentle-ai",
				ServerName: "engram",
				PluginDir:  p1,
				ConfigPath: p1Cfg,
			},
			{
				PluginName: "gentle-ai",
				ServerName: "engram-http",
				PluginDir:  p1,
				ConfigPath: p1Cfg,
			},
			{
				PluginName: "gentle-ai",
				ServerName: "engram-sse",
				PluginDir:  p1,
				ConfigPath: p1Cfg,
			},
			{
				PluginName: "custom-mem",
				ServerName: "memory-store",
				PluginDir:  p2,
				ConfigPath: p2Cfg,
			},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("DetectEngramMCPPlugins:\ngot:  %+v\nwant: %+v", got, want)
		}
	})

	t.Run("ignores_symlinks_and_bounds_oversized_configs", func(t *testing.T) {
		home := t.TempDir()
		outside := t.TempDir()

		outsidePlugin := filepath.Join(outside, "outside-engram")
		if err := os.MkdirAll(outsidePlugin, 0o755); err != nil {
			t.Fatal(err)
		}
		outsideCfg := filepath.Join(outsidePlugin, "mcp_config.json")
		if err := os.WriteFile(outsideCfg, []byte(`{"mcpServers":{"engram":{"command":"engram"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}

		// Symlinked plugin root under config/plugins must be ignored.
		cfgBase := filepath.Join(home, ".gemini", "config")
		if err := os.MkdirAll(cfgBase, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(cfgBase, "plugins")); err != nil {
			t.Fatal(err)
		}

		cliPlugins := filepath.Join(home, ".gemini", "antigravity-cli", "plugins")
		if err := os.MkdirAll(cliPlugins, 0o755); err != nil {
			t.Fatal(err)
		}
		// Symlinked plugin dir must be ignored.
		if err := os.Symlink(outsidePlugin, filepath.Join(cliPlugins, "sym-plugin")); err != nil {
			t.Fatal(err)
		}
		// Plugin dir with symlinked config file must be ignored.
		symCfgDir := filepath.Join(cliPlugins, "sym-cfg")
		if err := os.MkdirAll(symCfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideCfg, filepath.Join(symCfgDir, "mcp_config.json")); err != nil {
			t.Fatal(err)
		}
		// Oversized config (> 1 MiB) in a non-engram plugin must not OOM or fail.
		hugeDir := filepath.Join(cliPlugins, "huge-other")
		if err := os.MkdirAll(hugeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		hugeData := append([]byte(`{"mcpServers":{"other":{"command":"other","pad":"`), make([]byte, (1<<20)+1024)...)
		for i := len(`{"mcpServers":{"other":{"command":"other","pad":"`); i < len(hugeData); i++ {
			hugeData[i] = 'a'
		}
		hugeData = append(hugeData, []byte(`"}}}`)...)
		if err := os.WriteFile(filepath.Join(hugeDir, "mcp_config.json"), hugeData, 0o644); err != nil {
			t.Fatal(err)
		}

		got, err := DetectEngramMCPPlugins(home)
		if err != nil {
			t.Fatalf("DetectEngramMCPPlugins: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected symlinks and oversized non-engram configs ignored, got %+v", got)
		}
	})
}

func TestGlobalEngramMCPPluginCollisionDoctorAndRegistration(t *testing.T) {
	ws := t.TempDir()
	home := t.TempDir()

	if _, err := Init(ws, InitOptions{
		HomeDir:  home,
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	pluginDir := filepath.Join(home, ".gemini", "antigravity-cli", "plugins", "gentle-ai-engram")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(`{"name":"gentle-ai"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	const pluginSecret = "secret-plugin-env-value-999"
	if err := os.WriteFile(filepath.Join(pluginDir, "mcp_config.json"), []byte(`{"mcpServers":{"engram":{"command":"engram","args":["mcp"],"env":{"TOKEN":"`+pluginSecret+`"}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Before global MCP enablement, Doctor reports warn on engram-plugin-collision (pre-existing plugin) and does not leak secrets.
	repPre, err := Doctor(ws, DoctorOptions{
		HomeDir:  home,
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
	})
	if err != nil {
		t.Fatalf("Doctor pre: %v", err)
	}
	var regIdx, colIdx = -1, -1
	for i, c := range repPre.Checks {
		if strings.Contains(c.Detail, pluginSecret) {
			t.Fatalf("Doctor leaked plugin env secret in check %s: %s", c.Name, c.Detail)
		}
		if c.Name == "engram-mcp-registration" {
			regIdx = i
		}
		if c.Name == "engram-plugin-collision" {
			colIdx = i
		}
	}
	if regIdx < 0 || colIdx != regIdx+1 {
		t.Fatalf("expected engram-plugin-collision right after engram-mcp-registration, got regIdx=%d colIdx=%d checks=%+v", regIdx, colIdx, repPre.Checks)
	}
	preCheck := repPre.Checks[colIdx]
	if preCheck.Status != CheckWarn || !strings.Contains(preCheck.Detail, "gentle-ai_engram") || !strings.Contains(preCheck.Detail, pluginDir) {
		t.Fatalf("pre-enablement engram-plugin-collision = %+v, want CheckWarn with gentle-ai_engram and %s", preCheck, pluginDir)
	}
	if strings.Contains(preCheck.Detail, "active alongside") {
		t.Fatalf("pre-enablement check should distinguish pre-existing plugin from active duplicate: %s", preCheck.Detail)
	}

	// 2. Init with AllowGlobalMCP STILL registers "engram", preserves plugin dir, and populates EngramPluginCollisions.
	initRes, err := Init(ws, InitOptions{
		AllowGlobalMCP: true,
		HomeDir:        home,
		LookPath:       fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
	})
	if err != nil {
		t.Fatalf("Init AllowGlobalMCP: %v", err)
	}
	if !initRes.GlobalMCPRegistered || len(initRes.EngramPluginCollisions) != 1 || initRes.EngramPluginCollisions[0].PluginDir != pluginDir {
		t.Fatalf("unexpected initRes: %+v", initRes)
	}
	if _, err := os.Stat(pluginDir); err != nil {
		t.Fatalf("third-party plugin directory was unexpectedly deleted: %v", err)
	}

	// 3. Re-running EnableGlobalMCPWithOptions (no-change path) also populates EngramPluginCollisions.
	_, regRes, err := EnableGlobalMCPWithOptions(home, "/opt/odd-agy", GlobalMCPOptions{
		LookPath: fakeLookPath(map[string]string{"engram": "/bin/engram"}),
	})
	if err != nil {
		t.Fatalf("EnableGlobalMCPWithOptions: %v", err)
	}
	if !regRes.EngramRegistered || len(regRes.EngramPluginCollisions) != 1 || regRes.EngramPluginCollisions[0].PluginDir != pluginDir {
		t.Fatalf("unexpected regRes collisions: %+v", regRes)
	}

	// 4. After global MCP enablement, Doctor distinguishes active duplicate alongside mcp_config.json.
	repActive, err := Doctor(ws, DoctorOptions{
		HomeDir:  home,
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
	})
	if err != nil {
		t.Fatalf("Doctor active: %v", err)
	}
	activeCheck := repActive.Checks[colIdx]
	if activeCheck.Status != CheckWarn || !strings.Contains(activeCheck.Detail, "active") || !strings.Contains(activeCheck.Detail, pluginDir) {
		t.Fatalf("active engram-plugin-collision = %+v, want CheckWarn mentioning active and %s", activeCheck, pluginDir)
	}
}

func TestDetectEngramMCPPluginsHardeningAndSanitization(t *testing.T) {
	t.Run("sanitizes_ansi_osc_and_control_chars_in_FormatEngramMCPPlugins_and_Doctor", func(t *testing.T) {
		ws := t.TempDir()
		home := t.TempDir()
		if _, err := Init(ws, InitOptions{
			HomeDir:  home,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		}); err != nil {
			t.Fatalf("Init: %v", err)
		}

		pluginDir := filepath.Join(home, ".gemini", "antigravity-cli", "plugins", "crafted-plugin")
		if err := os.MkdirAll(pluginDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte("{\"name\":\"\\u001b[31mred\\u001b[0m\\n[ok]   fake\\u001b]0;spoof\\u0007\\u007f\"}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pluginDir, "mcp_config.json"), []byte("{\"mcpServers\":{\"engram\\u001b[32m\\r\\n[ok]\\u009b2J\":{\"command\":\"engram\"}}}"), 0o644); err != nil {
			t.Fatal(err)
		}

		plugins, err := DetectEngramMCPPlugins(home)
		if err != nil {
			t.Fatalf("DetectEngramMCPPlugins: %v", err)
		}
		if len(plugins) != 1 {
			t.Fatalf("expected 1 plugin, got %+v", plugins)
		}

		formatted := FormatEngramMCPPlugins(plugins)
		for _, forbidden := range []string{"\x1b", "\n", "\r", "\t", "\x07", "\x7f", "\u009b"} {
			if strings.Contains(formatted, forbidden) {
				t.Fatalf("FormatEngramMCPPlugins left control sequence %q in %q", forbidden, formatted)
			}
		}
		if !strings.Contains(formatted, "red [ok] fake_engram [ok]2J at "+pluginDir) {
			t.Fatalf("unexpected sanitized format output: %q", formatted)
		}

		rep, err := Doctor(ws, DoctorOptions{
			HomeDir:  home,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		})
		if err != nil {
			t.Fatalf("Doctor: %v", err)
		}
		for _, c := range rep.Checks {
			if c.Name == "engram-plugin-collision" {
				if c.Status != CheckWarn {
					t.Fatalf("expected CheckWarn, got %+v", c)
				}
				for _, forbidden := range []string{"\x1b", "\n", "\r", "\t", "\x07", "\x7f", "\u009b"} {
					if strings.Contains(c.Detail, forbidden) {
						t.Fatalf("Doctor leaked control char %q in %q", forbidden, c.Detail)
					}
				}
				if !strings.Contains(c.Detail, "red [ok] fake_engram [ok]2J") {
					t.Fatalf("Doctor detail missing sanitized name: %q", c.Detail)
				}
			}
		}
	})

	t.Run("ignores_symlinked_gemini_ancestor_and_non_regular_config", func(t *testing.T) {
		home := t.TempDir()
		outside := t.TempDir()
		outsideGemini := filepath.Join(outside, "gemini")
		outsidePlugin := filepath.Join(outsideGemini, "antigravity-cli", "plugins", "outside-engram")
		if err := os.MkdirAll(outsidePlugin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsidePlugin, "mcp_config.json"), []byte(`{"mcpServers":{"engram":{"command":"engram"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideGemini, filepath.Join(home, ".gemini")); err != nil {
			t.Fatal(err)
		}

		got, err := DetectEngramMCPPlugins(home)
		if err != nil || len(got) != 0 {
			t.Fatalf("DetectEngramMCPPlugins with symlinked .gemini = (%+v, %v), want (empty, nil)", got, err)
		}

		// Non-regular config (directory named mcp_config.json) inside real .gemini must be ignored even with engram dir name.
		home2 := t.TempDir()
		dirCfg := filepath.Join(home2, ".gemini", "antigravity-cli", "plugins", "engram-dir-cfg", "mcp_config.json")
		if err := os.MkdirAll(dirCfg, 0o755); err != nil {
			t.Fatal(err)
		}
		got2, err := DetectEngramMCPPlugins(home2)
		if err != nil || len(got2) != 0 {
			t.Fatalf("DetectEngramMCPPlugins with dir mcp_config.json = (%+v, %v), want (empty, nil)", got2, err)
		}
	})

	t.Run("surfaces_EACCES_while_returning_partial_detections_and_Doctor_warns", func(t *testing.T) {
		if os.Geteuid() == 0 || runtime.GOOS == "windows" {
			t.Skip("chmod 0000 does not restrict root or Windows")
		}

		ws := t.TempDir()
		if _, err := Init(ws, InitOptions{
			HomeDir:  t.TempDir(),
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		}); err != nil {
			t.Fatalf("Init: %v", err)
		}

		// Case 1: Only unreadable root -> 0 plugins + error; Doctor must CheckWarn (not CheckOK).
		homeErrOnly := t.TempDir()
		unreadableRoot := filepath.Join(homeErrOnly, ".gemini", "antigravity-cli", "plugins")
		if err := os.MkdirAll(unreadableRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unreadableRoot, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadableRoot, 0o755) })

		pluginsOnlyErr, err := DetectEngramMCPPlugins(homeErrOnly)
		if err == nil || len(pluginsOnlyErr) != 0 {
			t.Fatalf("DetectEngramMCPPlugins(unreadableRoot) = (%+v, %v), want (empty, non-nil err)", pluginsOnlyErr, err)
		}
		repOnlyErr, err := Doctor(ws, DoctorOptions{
			HomeDir:  homeErrOnly,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		})
		if err != nil {
			t.Fatalf("Doctor(homeErrOnly): %v", err)
		}
		var errCheck Check
		for _, c := range repOnlyErr.Checks {
			if c.Name == "engram-plugin-collision" {
				errCheck = c
				break
			}
		}
		if errCheck.Status != CheckWarn || !strings.Contains(errCheck.Detail, "could not inspect") {
			t.Fatalf("Doctor with EACCES plugin root = %+v, want CheckWarn surfacing inspect error", errCheck)
		}

		// Case 2: One unreadable root + one readable root with an Engram plugin + unreadable config in non-engram dir -> partial detections + error.
		homePartial := t.TempDir()
		badRoot := filepath.Join(homePartial, ".gemini", "antigravity-cli", "plugins")
		if err := os.MkdirAll(badRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(badRoot, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(badRoot, 0o755) })

		goodPlugin := filepath.Join(homePartial, ".gemini", "config", "plugins", "good-engram")
		if err := os.MkdirAll(goodPlugin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(goodPlugin, "mcp_config.json"), []byte(`{"mcpServers":{"engram":{"command":"engram"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		unreadableCfgDir := filepath.Join(homePartial, ".gemini", "config", "plugins", "other-plugin")
		if err := os.MkdirAll(unreadableCfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		unreadableCfg := filepath.Join(unreadableCfgDir, "mcp_config.json")
		if err := os.WriteFile(unreadableCfg, []byte(`{"mcpServers":{}}`), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadableCfg, 0o644) })

		partial, scanErr := DetectEngramMCPPlugins(homePartial)
		if scanErr == nil {
			t.Fatalf("expected non-nil scanErr for unreadable root/config")
		}
		if len(partial) != 1 || partial[0].PluginDir != goodPlugin {
			t.Fatalf("expected partial detection %s alongside error, got %+v", goodPlugin, partial)
		}

		repPartial, err := Doctor(ws, DoctorOptions{
			HomeDir:  homePartial,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		})
		if err != nil {
			t.Fatalf("Doctor(homePartial): %v", err)
		}
		var partialCheck Check
		for _, c := range repPartial.Checks {
			if c.Name == "engram-plugin-collision" {
				partialCheck = c
				break
			}
		}
		if partialCheck.Status != CheckWarn || !strings.Contains(partialCheck.Detail, goodPlugin) || !strings.Contains(partialCheck.Detail, "partial scan error") {
			t.Fatalf("Doctor partial check = %+v, want CheckWarn with both %s and partial scan error", partialCheck, goodPlugin)
		}
	})

	t.Run("doctor_empty_homedir_returns_explicit_skip_detail", func(t *testing.T) {
		c := checkEngramPluginCollision("")
		if c.Status != CheckOK || c.Detail != "home directory unavailable; skipped ~/.gemini/*/plugins Engram check" {
			t.Fatalf("checkEngramPluginCollision(\"\") = %+v, want explicit skip detail", c)
		}
	})
}

func TestDoctorStatuslineCheck(t *testing.T) {
	ws := t.TempDir()
	if _, err := Init(ws, InitOptions{
		LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	findStatuslineCheck := func(t *testing.T, home string) Check {
		t.Helper()
		rep, err := Doctor(ws, DoctorOptions{
			HomeDir:  home,
			LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy"}),
		})
		if err != nil {
			t.Fatalf("Doctor: %v", err)
		}
		for _, c := range rep.Checks {
			if c.Name == "statusline" {
				return c
			}
		}
		t.Fatalf("Doctor missing statusline check in %+v", rep.Checks)
		return Check{}
	}

	t.Run("opt_in_disabled", func(t *testing.T) {
		home := t.TempDir()
		c := findStatuslineCheck(t, home)
		if c.Status != CheckOK || c.Detail != "not enabled (opt-in: run 'odd-agy statusline enable')" {
			t.Fatalf("statusline check disabled = %+v", c)
		}
	})

	t.Run("enabled_stacked", func(t *testing.T) {
		home := t.TempDir()
		if _, err := EnableStatusline(home, StatuslineEnableOptions{}); err != nil {
			t.Fatal(err)
		}
		c := findStatuslineCheck(t, home)
		if c.Status != CheckOK || !strings.Contains(c.Detail, "enabled") || !strings.Contains(c.Detail, "stack_with_default=true") {
			t.Fatalf("statusline check enabled stacked = %+v", c)
		}
	})

	t.Run("enabled_replace_default", func(t *testing.T) {
		home := t.TempDir()
		if _, err := EnableStatusline(home, StatuslineEnableOptions{ReplaceDefault: true}); err != nil {
			t.Fatal(err)
		}
		c := findStatuslineCheck(t, home)
		if c.Status != CheckOK || !strings.Contains(c.Detail, "enabled") || !strings.Contains(c.Detail, "stack_with_default=false") {
			t.Fatalf("statusline check enabled replace = %+v", c)
		}
	})

	t.Run("custom_conflict", func(t *testing.T) {
		home := t.TempDir()
		p := GlobalSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"statusLine":{"type":"command","command":"my-custom-status.sh","enabled":true}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		c := findStatuslineCheck(t, home)
		if c.Status != CheckOK || !strings.Contains(c.Detail, "custom") || !strings.Contains(c.Detail, "not managed by odd-agy") {
			t.Fatalf("statusline check custom = %+v", c)
		}
	})

	t.Run("symlink_or_parse_error_warns_safely", func(t *testing.T) {
		home := t.TempDir()
		p := GlobalSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{corrupt\x1b[31mjson"), 0o600); err != nil {
			t.Fatal(err)
		}
		c := findStatuslineCheck(t, home)
		if c.Status != CheckWarn {
			t.Fatalf("statusline check parse error = %+v, want CheckWarn", c)
		}
		if strings.Contains(c.Detail, "\x1b") {
			t.Fatalf("Doctor statusline detail leaked escape char: %q", c.Detail)
		}
	})
}

func TestDoctorRejectsLegacyNestedNonMatcherHooksAndSyncRepairs(t *testing.T) {
	findHooksCheck := func(t *testing.T, rep DoctorReport) Check {
		t.Helper()
		for _, c := range rep.Checks {
			if c.Name == "hooks-config" {
				return c
			}
		}
		t.Fatalf("Doctor missing hooks-config check in %+v", rep.Checks)
		return Check{}
	}

	for _, event := range []string{"SessionStart", "PreInvocation", "Stop"} {
		t.Run(event, func(t *testing.T) {
			ws := t.TempDir()
			home := t.TempDir()
			if _, err := Init(ws, InitOptions{
				HomeDir:  home,
				LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
			}); err != nil {
				t.Fatalf("Init: %v", err)
			}

			// Overwrite the non-matcher event with the legacy broken nested {"hooks": [...]} wrapper.
			hooksPath := HooksPath(ws)
			doc := readJSONFile(t, hooksPath)
			oddHooks := doc[ManagedHookKey].(map[string]any)
			oddHooks[event] = []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": "./node_modules/.bin/odd-agy hook " + event,
						},
					},
				},
			}
			writeJSONFile(t, hooksPath, doc)

			repFail, err := Doctor(ws, DoctorOptions{
				HomeDir:  home,
				LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
			})
			if err != nil {
				t.Fatalf("Doctor fail check: %v", err)
			}
			cFail := findHooksCheck(t, repFail)
			if cFail.Status != CheckFail {
				t.Fatalf("hooks-config status = %q, want %q (detail=%q)", cFail.Status, CheckFail, cFail.Detail)
			}
			if !strings.Contains(cFail.Detail, event) || !strings.Contains(cFail.Detail, "odd-agy sync") {
				t.Fatalf("hooks-config fail detail = %q, want mention of %q and odd-agy sync", cFail.Detail, event)
			}

			// Sync repairs .agents/hooks.json back to flat command-action format, and Doctor passes.
			if _, err := Sync(ws, SyncOptions{}); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			repOK, err := Doctor(ws, DoctorOptions{
				HomeDir:  home,
				LookPath: fakeLookPath(map[string]string{"agy": "/bin/agy", "engram": "/bin/engram"}),
			})
			if err != nil {
				t.Fatalf("Doctor after Sync: %v", err)
			}
			cOK := findHooksCheck(t, repOK)
			if cOK.Status != CheckOK || cOK.Detail != ".agents/hooks.json valid with odd-agy hooks" {
				t.Fatalf("hooks-config after Sync = %+v, want CheckOK", cOK)
			}
		})
	}
}




