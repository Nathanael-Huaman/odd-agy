package installer

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestIsOddAgyStatuslineCommand(t *testing.T) {
	valid := []string{
		"odd-agy statusline",
		"odd-agy statusline --no-color",
		"odd-agy statusline --title",
		"odd-agy statusline --title --no-color",
		"  odd-agy   statusline   --no-color  ",
		"/usr/local/bin/odd-agy statusline",
		"./node_modules/.bin/odd-agy statusline",
		`"/path/with spaces/odd-agy" statusline`,
		`'/path/with spaces/odd-agy' statusline --title`,
		`"C:\Program Files\odd-agy\odd-agy.exe" statusline`,
		`C:\bin\odd-agy.exe statusline --no-color`,
		`"odd-agy" statusline`,
	}
	for _, cmd := range valid {
		if !isOddAgyStatuslineCommand(cmd) {
			t.Errorf("isOddAgyStatuslineCommand(%q) = false, want true", cmd)
		}
	}

	invalid := []string{
		"",
		"   ",
		"odd-agy",
		"odd-agy mcp",
		"odd-agy statusline enable",
		"odd-agy statusline --unknown",
		"bash -c 'odd-agy statusline'",
		"sh -c \"odd-agy statusline\"",
		"/usr/local/bin/my-status.sh",
		"/usr/local/bin/my-status.sh # odd-agy statusline",
		"my-script --note odd-agy statusline",
		"odd-agy-wrapper statusline",
		"odd-agy statusline && notify-send hi",
		"odd-agy statusline | cat",
		"odd-agy statusline; echo hi",
		`"unclosed quote statusline`,
	}
	for _, cmd := range invalid {
		if isOddAgyStatuslineCommand(cmd) {
			t.Errorf("isOddAgyStatuslineCommand(%q) = true, want false", cmd)
		}
	}
}

func TestCheckStatuslineMissingAndLegacyBooleanAndStrictClassification(t *testing.T) {
	t.Run("missing_settings_returns_zero_state", func(t *testing.T) {
		home := t.TempDir()
		st, err := CheckStatusline(home)
		if err != nil {
			t.Fatalf("CheckStatusline missing: %v", err)
		}
		wantPath := GlobalSettingsPath(home)
		if st.SettingsPath != wantPath {
			t.Fatalf("SettingsPath = %q, want %q", st.SettingsPath, wantPath)
		}
		if st.Configured || st.Enabled || st.ManagedByOddAgy || st.CustomConflict || st.TitleConfigured {
			t.Fatalf("expected zero state for missing settings.json, got %+v", st)
		}
	})

	t.Run("empty_homedir_uses_HOME", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		st, err := CheckStatusline("")
		if err != nil {
			t.Fatalf("CheckStatusline(\"\"): %v", err)
		}
		if st.SettingsPath != GlobalSettingsPath(home) {
			t.Fatalf("SettingsPath = %q, want %q", st.SettingsPath, GlobalSettingsPath(home))
		}
	})

	t.Run("legacy_bare_boolean_treated_as_unconfigured_no_conflict", func(t *testing.T) {
		home := t.TempDir()
		p := GlobalSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"statusLine": true, "title": false, "model": "pro"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := CheckStatusline(home)
		if err != nil {
			t.Fatalf("CheckStatusline legacy bool: %v", err)
		}
		if st.Configured || st.Enabled || st.ManagedByOddAgy || st.CustomConflict {
			t.Fatalf("legacy bool statusLine should not be configured/conflict: %+v", st)
		}
		if st.TitleConfigured || st.TitleEnabled || st.TitleManagedByOddAgy || st.TitleCustomConflict {
			t.Fatalf("legacy bool title should not be configured/conflict: %+v", st)
		}
	})

	t.Run("third_party_script_containing_substring_is_custom_conflict", func(t *testing.T) {
		home := t.TempDir()
		p := GlobalSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		raw := `{
  "statusLine": {
    "type": "command",
    "command": "bash -c 'echo odd-agy statusline'",
    "enabled": true,
    "stack_with_default": false
  },
  "title": {
    "type": "command",
    "command": "/usr/local/bin/custom-title.sh --tag odd-agy",
    "enabled": true
  }
}`
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := CheckStatusline(home)
		if err != nil {
			t.Fatalf("CheckStatusline custom: %v", err)
		}
		if !st.Configured || !st.Enabled || st.ManagedByOddAgy || !st.CustomConflict {
			t.Fatalf("expected custom conflict for statusLine, got %+v", st)
		}
		if !st.TitleConfigured || !st.TitleEnabled || st.TitleManagedByOddAgy || !st.TitleCustomConflict {
			t.Fatalf("expected custom conflict for title, got %+v", st)
		}
	})

	t.Run("symlink_rejected", func(t *testing.T) {
		home := t.TempDir()
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "settings.json")
		if err := os.WriteFile(outsideFile, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		p := GlobalSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, p); err != nil {
			t.Fatal(err)
		}
		if _, err := CheckStatusline(home); err == nil {
			t.Fatalf("expected symlink error from CheckStatusline")
		}
	})

	t.Run("invalid_statusline_type_returns_error", func(t *testing.T) {
		home := t.TempDir()
		p := GlobalSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"statusLine": "invalid-string"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := CheckStatusline(home); err == nil {
			t.Fatalf("expected parse error for string statusLine")
		}
	})
}

func TestEnableAndDisableStatusline(t *testing.T) {
	t.Run("enable_fresh_settings_writes_official_schema_0600", func(t *testing.T) {
		home := t.TempDir()
		st, err := EnableStatusline(home, StatuslineEnableOptions{})
		if err != nil {
			t.Fatalf("EnableStatusline fresh: %v", err)
		}
		if !st.Configured || !st.Enabled || !st.ManagedByOddAgy || !st.StackWithDefault || st.Command != "odd-agy statusline" {
			t.Fatalf("unexpected state: %+v", st)
		}
		if st.TitleConfigured || st.BackupPath != "" {
			t.Fatalf("expected no title and no backup on fresh create, got %+v", st)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(st.SettingsPath)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("settings.json perm = %04o, want 0600", info.Mode().Perm())
			}
		}

		raw, err := os.ReadFile(st.SettingsPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		sl, ok := doc["statusLine"].(map[string]any)
		if !ok {
			t.Fatalf("statusLine is not an object: %#v", doc["statusLine"])
		}
		if sl["type"] != "command" || sl["command"] != "odd-agy statusline" || sl["enabled"] != true || sl["stack_with_default"] != true {
			t.Fatalf("unexpected statusLine object: %#v", sl)
		}
		if _, hasTitle := doc["title"]; hasTitle {
			t.Fatalf("title should not be written when WithTitle=false: %#v", doc["title"])
		}
	})

	t.Run("enable_preserves_unrelated_keys_creates_0600_backup_and_supports_options", func(t *testing.T) {
		home := t.TempDir()
		p := GlobalSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		orig := `{
  "$schema": "https://antigravity.google/schemas/settings.json",
  "model": "gemini-4-hydrogen-high",
  "colorScheme": "dark",
  "permissions": {
    "allow": ["mcp(odd-agy/*)"]
  },
  "statusLine": true
}
`
		if err := os.WriteFile(p, []byte(orig), 0o600); err != nil {
			t.Fatal(err)
		}

		st, err := EnableStatusline(home, StatuslineEnableOptions{
			WithTitle:      true,
			ReplaceDefault: true,
		})
		if err != nil {
			t.Fatalf("EnableStatusline: %v", err)
		}
		if st.BackupPath == "" {
			t.Fatalf("expected backup path when modifying existing settings.json")
		}
		bakBytes, err := os.ReadFile(st.BackupPath)
		if err != nil {
			t.Fatalf("read backup: %v", err)
		}
		if string(bakBytes) != orig {
			t.Fatalf("backup mismatch:\ngot:\n%s\nwant:\n%s", string(bakBytes), orig)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(st.BackupPath)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("backup perm = %04o, want 0600", info.Mode().Perm())
			}
		}

		if !st.ManagedByOddAgy || !st.Enabled || st.StackWithDefault {
			t.Fatalf("expected ManagedByOddAgy=true Enabled=true StackWithDefault=false, got %+v", st)
		}
		if !st.TitleConfigured || !st.TitleEnabled || !st.TitleManagedByOddAgy || st.TitleCommand != "odd-agy statusline --title" {
			t.Fatalf("expected managed title enabled, got %+v", st)
		}

		var doc map[string]any
		raw, _ := os.ReadFile(p)
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["$schema"] != "https://antigravity.google/schemas/settings.json" || doc["model"] != "gemini-4-hydrogen-high" || doc["colorScheme"] != "dark" {
			t.Fatalf("unrelated top-level keys lost: %#v", doc)
		}
		perms, ok := doc["permissions"].(map[string]any)
		if !ok || perms["allow"] == nil {
			t.Fatalf("permissions key lost: %#v", doc["permissions"])
		}
		sl := doc["statusLine"].(map[string]any)
		if sl["stack_with_default"] != false {
			t.Fatalf("stack_with_default = %#v, want false", sl["stack_with_default"])
		}
		titleObj := doc["title"].(map[string]any)
		if titleObj["type"] != "command" || titleObj["command"] != "odd-agy statusline --title" || titleObj["enabled"] != true {
			t.Fatalf("unexpected title object: %#v", titleObj)
		}

		// Disable removes statusLine and managed title, backs up, and preserves unrelated keys.
		dis, err := DisableStatusline(home, StatuslineDisableOptions{})
		if err != nil {
			t.Fatalf("DisableStatusline: %v", err)
		}
		if dis.BackupPath == "" {
			t.Fatalf("expected backup path on DisableStatusline")
		}
		if dis.Configured || dis.Enabled || dis.ManagedByOddAgy || dis.TitleConfigured {
			t.Fatalf("expected clean state after DisableStatusline, got %+v", dis)
		}
		rawAfter, _ := os.ReadFile(p)
		var docAfter map[string]any
		if err := json.Unmarshal(rawAfter, &docAfter); err != nil {
			t.Fatal(err)
		}
		if _, hasSL := docAfter["statusLine"]; hasSL {
			t.Fatalf("statusLine not removed: %#v", docAfter)
		}
		if _, hasTitle := docAfter["title"]; hasTitle {
			t.Fatalf("managed title not removed: %#v", docAfter)
		}
		if docAfter["model"] != "gemini-4-hydrogen-high" || docAfter["permissions"] == nil {
			t.Fatalf("unrelated keys lost on disable: %#v", docAfter)
		}
	})

	t.Run("custom_conflict_aborts_without_mutating_or_creating_backup_unless_forced", func(t *testing.T) {
		home := t.TempDir()
		p := GlobalSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		const customContent = `{
  "model": "pro",
  "statusLine": {
    "type": "command",
    "command": "/usr/local/bin/my-custom-status.sh",
    "enabled": true,
    "stack_with_default": true
  },
  "title": {
    "type": "command",
    "command": "/usr/local/bin/my-custom-title.sh",
    "enabled": true
  }
}
`
		if err := os.WriteFile(p, []byte(customContent), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := EnableStatusline(home, StatuslineEnableOptions{}); err == nil {
			t.Fatalf("expected error on custom statusLine conflict without Force")
		}
		if got, _ := os.ReadFile(p); string(got) != customContent {
			t.Fatalf("settings.json mutated on failed EnableStatusline")
		}
		if baks, _ := filepath.Glob(p + ".odd-agy.bak.*"); len(baks) != 0 {
			t.Fatalf("unexpected backup created on failed EnableStatusline: %v", baks)
		}

		if _, err := DisableStatusline(home, StatuslineDisableOptions{}); err == nil {
			t.Fatalf("expected error on custom statusLine conflict during DisableStatusline without Force")
		}
		if got, _ := os.ReadFile(p); string(got) != customContent {
			t.Fatalf("settings.json mutated on failed DisableStatusline")
		}
		if baks, _ := filepath.Glob(p + ".odd-agy.bak.*"); len(baks) != 0 {
			t.Fatalf("unexpected backup created on failed DisableStatusline: %v", baks)
		}

		// Force overwrites statusLine and preserves custom title unless WithTitle is also set.
		st, err := EnableStatusline(home, StatuslineEnableOptions{Force: true})
		if err != nil {
			t.Fatalf("EnableStatusline(Force: true): %v", err)
		}
		if !st.ManagedByOddAgy || !st.TitleCustomConflict {
			t.Fatalf("expected ManagedByOddAgy=true and TitleCustomConflict=true preserved, got %+v", st)
		}

		// Disable without Force removes managed statusLine and preserves custom title.
		dis, err := DisableStatusline(home, StatuslineDisableOptions{})
		if err != nil {
			t.Fatalf("DisableStatusline with custom title: %v", err)
		}
		if dis.Configured || !dis.TitleCustomConflict {
			t.Fatalf("expected statusLine removed and custom title preserved, got %+v", dis)
		}

		// Enable with WithTitle + custom title conflict aborts without Force.
		if _, err := EnableStatusline(home, StatuslineEnableOptions{WithTitle: true}); err == nil {
			t.Fatalf("expected error on custom title conflict when WithTitle=true without Force")
		}

		// Enable with WithTitle + Force overwrites custom title.
		stForceTitle, err := EnableStatusline(home, StatuslineEnableOptions{WithTitle: true, Force: true})
		if err != nil {
			t.Fatalf("EnableStatusline(WithTitle+Force): %v", err)
		}
		if !stForceTitle.TitleManagedByOddAgy || stForceTitle.TitleCustomConflict {
			t.Fatalf("expected managed title after Force, got %+v", stForceTitle)
		}
	})

	t.Run("disable_missing_settings_is_clean_noop", func(t *testing.T) {
		home := t.TempDir()
		st, err := DisableStatusline(home, StatuslineDisableOptions{})
		if err != nil {
			t.Fatalf("DisableStatusline missing: %v", err)
		}
		if st.SettingsPath != GlobalSettingsPath(home) || st.BackupPath != "" || st.Configured {
			t.Fatalf("unexpected state: %+v", st)
		}
		if _, err := os.Stat(st.SettingsPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected settings.json not to be created on DisableStatusline, err=%v", err)
		}
	})

	t.Run("enable_rejects_symlink_without_writing", func(t *testing.T) {
		home := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(home, ".gemini")); err != nil {
			t.Fatal(err)
		}
		if _, err := EnableStatusline(home, StatuslineEnableOptions{Force: true}); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got %v", err)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Fatalf("writes escaped through symlink: %v", entries)
		}
	})
}

func TestDisableStatuslinePreservesCustomTitleUnlessWithTitleAndForce(t *testing.T) {
	t.Run("force_removes_custom_statusline_and_preserves_custom_title", func(t *testing.T) {
		home := t.TempDir()
		p := GlobalSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		const customContent = `{
  "model": "pro",
  "statusLine": {
    "type": "command",
    "command": "/usr/local/bin/my-custom-status.sh",
    "enabled": true
  },
  "title": {
    "type": "command",
    "command": "/usr/local/bin/my-custom-title.sh",
    "enabled": true
  }
}
`
		if err := os.WriteFile(p, []byte(customContent), 0o600); err != nil {
			t.Fatal(err)
		}

		// Force without WithTitle removes custom statusLine and preserves custom title.
		st, err := DisableStatusline(home, StatuslineDisableOptions{Force: true})
		if err != nil {
			t.Fatalf("DisableStatusline(Force: true): %v", err)
		}
		if st.Configured || st.CustomConflict {
			t.Fatalf("expected statusLine removed, got %+v", st)
		}
		if !st.TitleConfigured || !st.TitleCustomConflict || st.TitleCommand != "/usr/local/bin/my-custom-title.sh" {
			t.Fatalf("expected custom title preserved, got %+v", st)
		}

		var doc map[string]any
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if _, hasSL := doc["statusLine"]; hasSL {
			t.Fatalf("statusLine still present: %#v", doc["statusLine"])
		}
		if _, hasTitle := doc["title"]; !hasTitle {
			t.Fatalf("custom title was unexpectedly deleted")
		}
		if doc["model"] != "pro" {
			t.Fatalf("unrelated key lost: %#v", doc["model"])
		}

		// WithTitle without Force refuses to remove custom title and does not mutate.
		beforeWithTitle, _ := os.ReadFile(p)
		if _, err := DisableStatusline(home, StatuslineDisableOptions{WithTitle: true}); err == nil {
			t.Fatalf("expected error on custom title with WithTitle=true and Force=false")
		}
		if afterWithTitle, _ := os.ReadFile(p); !strings.EqualFold(string(afterWithTitle), string(beforeWithTitle)) {
			t.Fatalf("settings.json mutated on rejected DisableStatusline(WithTitle: true)")
		}

		// Force + WithTitle removes custom title as well.
		st2, err := DisableStatusline(home, StatuslineDisableOptions{Force: true, WithTitle: true})
		if err != nil {
			t.Fatalf("DisableStatusline(Force: true, WithTitle: true): %v", err)
		}
		if st2.Configured || st2.TitleConfigured || st2.TitleCustomConflict {
			t.Fatalf("expected both statusLine and title removed, got %+v", st2)
		}
	})

	t.Run("force_and_with_title_removes_both_in_single_call", func(t *testing.T) {
		home := t.TempDir()
		p := GlobalSettingsPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		const customContent = `{
  "model": "pro",
  "statusLine": {
    "type": "command",
    "command": "/usr/local/bin/my-custom-status.sh",
    "enabled": true
  },
  "title": {
    "type": "command",
    "command": "/usr/local/bin/my-custom-title.sh",
    "enabled": true
  }
}
`
		if err := os.WriteFile(p, []byte(customContent), 0o600); err != nil {
			t.Fatal(err)
		}

		st, err := DisableStatusline(home, StatuslineDisableOptions{Force: true, WithTitle: true})
		if err != nil {
			t.Fatalf("DisableStatusline(Force: true, WithTitle: true): %v", err)
		}
		if st.Configured || st.TitleConfigured {
			t.Fatalf("expected both statusLine and title removed, got %+v", st)
		}
		var doc map[string]any
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if _, hasSL := doc["statusLine"]; hasSL {
			t.Fatalf("statusLine still present")
		}
		if _, hasTitle := doc["title"]; hasTitle {
			t.Fatalf("title still present")
		}
		if doc["model"] != "pro" {
			t.Fatalf("unrelated key lost: %#v", doc["model"])
		}
	})
}
