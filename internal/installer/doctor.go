package installer

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Nathanael-Huaman/odd-agy/internal/assets"
	"github.com/Nathanael-Huaman/odd-agy/internal/config"
)

// Doctor runs read-only diagnostics on <workspaceRoot>/.agents/, PATH prerequisites,
// active profile provider readiness, and global ~/.gemini/ gentle-ai collisions.
func Doctor(workspaceRoot string, opts DoctorOptions) (DoctorReport, error) {
	ws, err := validateWorkspaceRoot(workspaceRoot)
	if err != nil {
		return DoctorReport{}, err
	}

	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	homeDir := strings.TrimSpace(opts.HomeDir)
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = config.NewSecretsLookupEnv(homeDir, os.LookupEnv)
	} else if strings.TrimSpace(opts.HomeDir) != "" {
		lookupEnv = config.NewSecretsLookupEnv(opts.HomeDir, lookupEnv)
	}

	var checks []Check

	// 1. agy CLI on PATH
	if agyPath, err := lookPath("agy"); err == nil {
		checks = append(checks, Check{
			Name:   "agy-cli",
			Status: CheckOK,
			Detail: fmt.Sprintf("found at %s", agyPath),
		})
	} else {
		checks = append(checks, Check{
			Name:   "agy-cli",
			Status: CheckFail,
			Detail: "agy binary not found on PATH",
		})
	}

	// 2. global engram binary on PATH
	engramOnPath := false
	if engramPath, err := lookPath("engram"); err == nil {
		engramOnPath = true
		checks = append(checks, Check{
			Name:   "engram-cli",
			Status: CheckOK,
			Detail: fmt.Sprintf("found at %s", engramPath),
		})
	} else {
		checks = append(checks, Check{
			Name:   "engram-cli",
			Status: CheckWarn,
			Detail: "engram binary not found on PATH (global memory MCP disabled)",
		})
	}

	// 3. .agents/odd/config.json validity
	checks = append(checks, checkConfig(ws))

	// 4. .agents/odd/profiles.json validity & load for provider check
	profCheck, profCfg, profOK := checkProfiles(ws)
	checks = append(checks, profCheck)

	// 5. Managed files integrity vs .agents/odd/.managed-manifest.json
	checks = append(checks, checkManagedFiles(ws))

	// 6. .agents/hooks.json validity & odd-agy entry
	checks = append(checks, checkHooksConfig(ws))

	// 7. .agents/mcp_config.json validity & odd-agy entry
	checks = append(checks, checkMCPConfig(ws))

	// 8. Global ~/.gemini/config/mcp_config.json registration check
	checks = append(checks, checkGlobalMCPRegistration(homeDir, profCfg, profOK))

	// 9. Global ~/.gemini/config/mcp_config.json Engram registration check
	checks = append(checks, checkGlobalEngramMCPRegistration(homeDir, engramOnPath))

	// 10. Global ~/.gemini/*/plugins duplicate Engram MCP plugin check
	checks = append(checks, checkEngramPluginCollision(homeDir))

	// 11. Active profile provider readiness (never leaks API key values)
	checks = append(checks, checkProviderReadiness(profCfg, profOK, lookupEnv))

	// 12. Global ~/.gemini/ gentle-ai collision check
	checks = append(checks, checkGlobalCollision(homeDir))

	// 13. Global ~/.gemini/antigravity-cli/settings.json opt-in statusline check
	checks = append(checks, checkStatusline(homeDir))

	return DoctorReport{Checks: checks}, nil
}

func checkConfig(ws string) Check {
	p := config.ConfigPath(ws)
	if _, err := os.Stat(p); err != nil {
		return Check{
			Name:   "config",
			Status: CheckFail,
			Detail: "missing .agents/odd/config.json",
		}
	}
	cfg, err := config.LoadConfig(ws)
	if err != nil {
		return Check{
			Name:   "config",
			Status: CheckFail,
			Detail: err.Error(),
		}
	}
	return Check{
		Name:   "config",
		Status: CheckOK,
		Detail: fmt.Sprintf("mode=%s rdd=%t install=%s", cfg.DelegationMode, cfg.RDDEnabled, cfg.InstallMode),
	}
}

func checkProfiles(ws string) (Check, config.ProfilesConfig, bool) {
	p := config.ProfilesPath(ws)
	if _, err := os.Stat(p); err != nil {
		return Check{
			Name:   "profiles",
			Status: CheckFail,
			Detail: "missing .agents/odd/profiles.json",
		}, config.ProfilesConfig{}, false
	}
	cfg, err := config.LoadProfiles(ws)
	if err != nil {
		return Check{
			Name:   "profiles",
			Status: CheckFail,
			Detail: err.Error(),
		}, config.ProfilesConfig{}, false
	}
	return Check{
		Name:   "profiles",
		Status: CheckOK,
		Detail: fmt.Sprintf("activeProfile=%s (%d profiles)", cfg.ActiveProfile, len(cfg.Profiles)),
	}, cfg, true
}

func checkManagedFiles(ws string) Check {
	if err := assets.ValidateAll(); err != nil {
		return Check{
			Name:   "managed-files",
			Status: CheckFail,
			Detail: fmt.Sprintf("embedded asset contract error: %v", err),
		}
	}

	manifest, err := LoadManifest(ws)
	if err != nil {
		return Check{
			Name:   "managed-files",
			Status: CheckFail,
			Detail: fmt.Sprintf("missing or invalid .agents/odd/.managed-manifest.json: %v", err),
		}
	}

	var missing []string
	var drifted []string

	keys := make([]string, 0, len(manifest.Files))
	for k := range manifest.Files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, rel := range keys {
		expectedHash := manifest.Files[rel]
		abs, err := resolveContainedPath(ws, rel)
		if err != nil {
			missing = append(missing, rel)
			continue
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			missing = append(missing, rel)
			continue
		}
		if sha256PrefixedHex(data) != expectedHash {
			drifted = append(drifted, rel)
		}
	}

	if allAssets, err := assets.All(); err == nil {
		for _, af := range allAssets {
			rel := ".agents/" + af.RelPath
			if _, ok := manifest.Files[rel]; !ok {
				missing = append(missing, rel)
			}
		}
	}
	if _, ok := manifest.Files[SessionSettingsRelPath]; !ok {
		missing = append(missing, SessionSettingsRelPath)
	}

	if len(missing) > 0 {
		return Check{
			Name:   "managed-files",
			Status: CheckFail,
			Detail: fmt.Sprintf("%d managed file(s) missing: %s", len(missing), strings.Join(missing, ", ")),
		}
	}
	if len(drifted) > 0 {
		return Check{
			Name:   "managed-files",
			Status: CheckWarn,
			Detail: fmt.Sprintf("%d managed file(s) modified locally: %s", len(drifted), strings.Join(drifted, ", ")),
		}
	}
	return Check{
		Name:   "managed-files",
		Status: CheckOK,
		Detail: fmt.Sprintf("%d managed file(s) verified", len(manifest.Files)),
	}
}

func checkHooksConfig(ws string) Check {
	p := HooksPath(ws)
	doc, exists, err := readJSONObject(p)
	if err != nil {
		return Check{Name: "hooks-config", Status: CheckFail, Detail: err.Error()}
	}
	if !exists {
		return Check{Name: "hooks-config", Status: CheckFail, Detail: "missing .agents/hooks.json"}
	}
	rawOdd, ok := doc[ManagedHookKey]
	if !ok {
		return Check{Name: "hooks-config", Status: CheckFail, Detail: ".agents/hooks.json missing \"odd-agy\" entry"}
	}
	oddHooks, ok := rawOdd.(map[string]any)
	if !ok {
		return Check{
			Name:   "hooks-config",
			Status: CheckFail,
			Detail: ".agents/hooks.json \"odd-agy\" entry must be a JSON object (run 'odd-agy sync' to repair)",
		}
	}

	for _, event := range []string{"SessionStart", "PreInvocation", "Stop"} {
		rawEvent, exists := oddHooks[event]
		if !exists {
			continue
		}
		entries, ok := rawEvent.([]any)
		if !ok {
			return Check{
				Name:   "hooks-config",
				Status: CheckFail,
				Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s must be a JSON array (run 'odd-agy sync' to repair)", event),
			}
		}
		for i, rawEntry := range entries {
			entry, ok := rawEntry.(map[string]any)
			if !ok {
				return Check{
					Name:   "hooks-config",
					Status: CheckFail,
					Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s[%d] must be a JSON object (run 'odd-agy sync' to repair)", event, i),
				}
			}
			cmd, _ := entry["command"].(string)
			if _, hasNestedHooks := entry["hooks"]; hasNestedHooks && strings.TrimSpace(cmd) == "" {
				return Check{
					Name:   "hooks-config",
					Status: CheckFail,
					Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s[%d] uses legacy nested \"hooks\" wrapper without direct \"command\" (run 'odd-agy sync --force' or 'odd-agy sync' to repair)", event, i),
				}
			}
			if strings.TrimSpace(cmd) == "" {
				return Check{
					Name:   "hooks-config",
					Status: CheckFail,
					Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s[%d] missing non-empty \"command\" (run 'odd-agy sync --force' or 'odd-agy sync' to repair)", event, i),
				}
			}
			if _, hasNestedHooks := entry["hooks"]; hasNestedHooks {
				return Check{
					Name:   "hooks-config",
					Status: CheckFail,
					Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s[%d] must not use nested \"hooks\" wrapper (run 'odd-agy sync --force' or 'odd-agy sync' to repair)", event, i),
				}
			}
		}
	}

	for _, event := range []string{"PreToolUse", "PostToolUse"} {
		rawEvent, exists := oddHooks[event]
		if !exists {
			continue
		}
		entries, ok := rawEvent.([]any)
		if !ok {
			return Check{
				Name:   "hooks-config",
				Status: CheckFail,
				Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s must be a JSON array (run 'odd-agy sync' to repair)", event),
			}
		}
		for i, rawEntry := range entries {
			entry, ok := rawEntry.(map[string]any)
			if !ok {
				return Check{
					Name:   "hooks-config",
					Status: CheckFail,
					Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s[%d] must be a JSON object (run 'odd-agy sync' to repair)", event, i),
				}
			}
			matcher, _ := entry["matcher"].(string)
			if strings.TrimSpace(matcher) == "" {
				return Check{
					Name:   "hooks-config",
					Status: CheckFail,
					Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s[%d] missing non-empty \"matcher\" (run 'odd-agy sync' to repair)", event, i),
				}
			}
			if rawHooks, hasHooks := entry["hooks"]; hasHooks {
				hooks, ok := rawHooks.([]any)
				if !ok || len(hooks) == 0 {
					return Check{
						Name:   "hooks-config",
						Status: CheckFail,
						Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s[%d].hooks must be a non-empty array (run 'odd-agy sync' to repair)", event, i),
					}
				}
				for j, rawHook := range hooks {
					hook, ok := rawHook.(map[string]any)
					if !ok {
						return Check{
							Name:   "hooks-config",
							Status: CheckFail,
							Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s[%d].hooks[%d] must be a JSON object (run 'odd-agy sync' to repair)", event, i, j),
						}
					}
					cmd, _ := hook["command"].(string)
					if strings.TrimSpace(cmd) == "" {
						return Check{
							Name:   "hooks-config",
							Status: CheckFail,
							Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s[%d].hooks[%d] missing non-empty \"command\" (run 'odd-agy sync' to repair)", event, i, j),
						}
					}
				}
			} else {
				cmd, _ := entry["command"].(string)
				if strings.TrimSpace(cmd) == "" {
					return Check{
						Name:   "hooks-config",
						Status: CheckFail,
						Detail: fmt.Sprintf(".agents/hooks.json odd-agy.%s[%d] missing \"hooks\" array or direct \"command\" (run 'odd-agy sync' to repair)", event, i),
					}
				}
			}
		}
	}

	return Check{Name: "hooks-config", Status: CheckOK, Detail: ".agents/hooks.json valid with odd-agy hooks"}
}

func checkMCPConfig(ws string) Check {
	p := MCPConfigPath(ws)
	doc, exists, err := readJSONObject(p)
	if err != nil {
		return Check{Name: "mcp-config", Status: CheckFail, Detail: err.Error()}
	}
	if !exists {
		return Check{Name: "mcp-config", Status: CheckFail, Detail: "missing .agents/mcp_config.json"}
	}
	servers, ok := doc["mcpServers"].(map[string]any)
	if !ok {
		return Check{Name: "mcp-config", Status: CheckFail, Detail: ".agents/mcp_config.json missing mcpServers object"}
	}
	if _, ok := servers[ManagedMCPKey]; !ok {
		return Check{Name: "mcp-config", Status: CheckFail, Detail: ".agents/mcp_config.json missing \"odd-agy\" server"}
	}
	return Check{Name: "mcp-config", Status: CheckOK, Detail: ".agents/mcp_config.json valid with odd-agy server"}
}

func checkGlobalMCPRegistration(homeDir string, cfg config.ProfilesConfig, profOK bool) Check {
	registered, cmd, err := GlobalMCPServerRegistered(homeDir)
	if err != nil {
		return Check{
			Name:   "mcp-registration",
			Status: CheckWarn,
			Detail: err.Error(),
		}
	}
	if registered {
		return Check{
			Name:   "mcp-registration",
			Status: CheckOK,
			Detail: fmt.Sprintf("odd-agy MCP server registered in ~/.gemini/config/mcp_config.json (command=%s)", cmd),
		}
	}

	usesExternalMCP := false
	if profOK {
		if active, ok := cfg.Profiles[cfg.ActiveProfile]; ok {
			for _, route := range active.Roles {
				if route.Runtime == config.RuntimeExternalMCP {
					usesExternalMCP = true
					break
				}
			}
		}
	}
	if usesExternalMCP {
		return Check{
			Name:   "mcp-registration",
			Status: CheckWarn,
			Detail: "active profile uses external-mcp roles, but odd-agy MCP server is not registered in ~/.gemini/config/mcp_config.json (run 'odd-agy permissions enable' or 'agy mcp add odd-agy odd-agy mcp')",
		}
	}
	return Check{
		Name:   "mcp-registration",
		Status: CheckOK,
		Detail: "project-scoped only; run 'odd-agy permissions enable' when using external-mcp or RDD MCP tools",
	}
}

func checkGlobalEngramMCPRegistration(homeDir string, engramOnPath bool) Check {
	if !engramOnPath {
		return Check{
			Name:   "engram-mcp-registration",
			Status: CheckOK,
			Detail: "skipped: engram binary not found on PATH",
		}
	}
	present, enabled, cmd, managed, err := GlobalEngramMCPStatus(homeDir)
	if err != nil {
		return Check{
			Name:   "engram-mcp-registration",
			Status: CheckWarn,
			Detail: err.Error(),
		}
	}
	if enabled {
		return Check{
			Name:   "engram-mcp-registration",
			Status: CheckOK,
			Detail: fmt.Sprintf("engram MCP server registered in ~/.gemini/config/mcp_config.json (command=%s)", cmd),
		}
	}
	if present && !managed {
		return Check{
			Name:   "engram-mcp-registration",
			Status: CheckOK,
			Detail: "\"engram\" MCP server is configured by user as disabled in ~/.gemini/config/mcp_config.json",
		}
	}
	return Check{
		Name:   "engram-mcp-registration",
		Status: CheckWarn,
		Detail: "engram binary is on PATH, but \"engram\" MCP server is not registered in ~/.gemini/config/mcp_config.json (run 'odd-agy permissions enable')",
	}
}

func checkEngramPluginCollision(homeDir string) Check {
	if strings.TrimSpace(homeDir) == "" {
		return Check{
			Name:   "engram-plugin-collision",
			Status: CheckOK,
			Detail: "home directory unavailable; skipped ~/.gemini/*/plugins Engram check",
		}
	}

	plugins, err := DetectEngramMCPPlugins(homeDir)
	if len(plugins) == 0 && err != nil {
		return Check{
			Name:   "engram-plugin-collision",
			Status: CheckWarn,
			Detail: fmt.Sprintf("could not inspect ~/.gemini/*/plugins for Engram MCP plugins: %v", err),
		}
	}
	if len(plugins) == 0 {
		return Check{
			Name:   "engram-plugin-collision",
			Status: CheckOK,
			Detail: "no duplicate Engram MCP plugins detected in ~/.gemini/*/plugins",
		}
	}

	summary := FormatEngramMCPPlugins(plugins)
	_, engramEnabled, _, _, statusErr := GlobalEngramMCPStatus(homeDir)
	var detail string
	if statusErr == nil && engramEnabled {
		detail = fmt.Sprintf("duplicate Engram MCP plugin(s) active alongside ~/.gemini/config/mcp_config.json: %s (remove the duplicate plugin directory so Antigravity only runs engram from ~/.gemini/config/mcp_config.json)", summary)
	} else {
		detail = fmt.Sprintf("pre-existing Engram MCP plugin(s) detected: %s (will duplicate engram once global MCP is enabled via 'odd-agy permissions enable'; remove the plugin directory if you only want odd-agy-managed engram)", summary)
	}
	if err != nil {
		detail += fmt.Sprintf("; partial scan error: %v", err)
	}
	return Check{
		Name:   "engram-plugin-collision",
		Status: CheckWarn,
		Detail: detail,
	}
}

func checkProviderReadiness(cfg config.ProfilesConfig, profOK bool, lookupEnv func(string) (string, bool)) Check {
	if !profOK {
		return Check{
			Name:   "provider-readiness",
			Status: CheckFail,
			Detail: "skipped because profiles.json is invalid or missing",
		}
	}

	active, ok := cfg.Profiles[cfg.ActiveProfile]
	if !ok {
		return Check{
			Name:   "provider-readiness",
			Status: CheckFail,
			Detail: fmt.Sprintf("active profile %q not found", cfg.ActiveProfile),
		}
	}

	usedProviders := map[string]bool{}
	for _, route := range active.Roles {
		if route.Runtime == config.RuntimeExternalMCP && route.Provider != "" {
			usedProviders[route.Provider] = true
		}
	}

	if len(usedProviders) == 0 {
		return Check{
			Name:   "provider-readiness",
			Status: CheckOK,
			Detail: fmt.Sprintf("profile %q uses native Antigravity OAuth for all roles", cfg.ActiveProfile),
		}
	}

	names := make([]string, 0, len(usedProviders))
	for name := range usedProviders {
		names = append(names, name)
	}
	sort.Strings(names)

	var missing []string
	var summaries []string
	for _, name := range names {
		prov, exists := cfg.Providers[name]
		if !exists {
			missing = append(missing, name+"(unknown)")
			continue
		}
		ep, err := config.ResolveProviderEndpoint(prov, lookupEnv)
		if err != nil {
			missing = append(missing, fmt.Sprintf("%s(invalid url)", name))
			continue
		}
		if ep.MissingAPIKey {
			envName := prov.APIKeyEnv
			if envName == "" {
				envName = "API_KEY"
			}
			missing = append(missing, fmt.Sprintf("%s(%s unset)", name, envName))
			continue
		}
		if ep.IsLoopback && ep.KeySource != "env" {
			summaries = append(summaries, fmt.Sprintf("%s=loopback(%s)", name, ep.KeySource))
		} else {
			summaries = append(summaries, fmt.Sprintf("%s=ready(%s set, redacted)", name, prov.APIKeyEnv))
		}
	}

	if len(missing) > 0 {
		return Check{
			Name:   "provider-readiness",
			Status: CheckWarn,
			Detail: fmt.Sprintf("profile %q external provider(s) not ready: %s", cfg.ActiveProfile, strings.Join(missing, ", ")),
		}
	}

	return Check{
		Name:   "provider-readiness",
		Status: CheckOK,
		Detail: fmt.Sprintf("profile %q ready: %s", cfg.ActiveProfile, strings.Join(summaries, ", ")),
	}
}

func checkGlobalCollision(homeDir string) Check {
	if homeDir == "" {
		return Check{
			Name:   "global-collision",
			Status: CheckOK,
			Detail: "home directory unavailable; skipped global ~/.gemini check",
		}
	}

	var collisions []string
	pattern := filepath.Join(homeDir, ".gemini", "config", "rules", "gentle-ai-*.md")
	matches, _ := filepath.Glob(pattern)
	sort.Strings(matches)
	collisions = append(collisions, matches...)

	geminiMD := filepath.Join(homeDir, ".gemini", "GEMINI.md")
	if data, err := os.ReadFile(geminiMD); err == nil {
		if strings.Contains(strings.ToLower(string(data)), "gentle-ai") {
			collisions = append(collisions, geminiMD)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Check{
			Name:   "global-collision",
			Status: CheckWarn,
			Detail: fmt.Sprintf("could not inspect %s: %v", geminiMD, err),
		}
	}

	if len(collisions) > 0 {
		return Check{
			Name:   "global-collision",
			Status: CheckWarn,
			Detail: fmt.Sprintf("global gentle-ai files may collide with project .agents/rules/: %s", strings.Join(collisions, ", ")),
		}
	}
	return Check{
		Name:   "global-collision",
		Status: CheckOK,
		Detail: "no global ~/.gemini gentle-ai collisions detected",
	}
}

func checkStatusline(homeDir string) Check {
	if strings.TrimSpace(homeDir) == "" {
		return Check{
			Name:   "statusline",
			Status: CheckOK,
			Detail: "home directory unavailable; skipped global statusline check",
		}
	}
	st, err := CheckStatusline(homeDir)
	if err != nil {
		return Check{
			Name:   "statusline",
			Status: CheckWarn,
			Detail: sanitizePluginDisplay(err.Error()),
		}
	}
	if st.ManagedByOddAgy && st.Enabled {
		mode := "stacked"
		if !st.StackWithDefault {
			mode = "replaces default"
		}
		return Check{
			Name:   "statusline",
			Status: CheckOK,
			Detail: fmt.Sprintf("enabled in ~/.gemini/antigravity-cli/settings.json (%s, stack_with_default=%t)", mode, st.StackWithDefault),
		}
	}
	if st.CustomConflict {
		return Check{
			Name:   "statusline",
			Status: CheckOK,
			Detail: fmt.Sprintf("custom statusLine configured in ~/.gemini/antigravity-cli/settings.json (not managed by odd-agy: %s)", sanitizePluginDisplay(st.Command)),
		}
	}
	return Check{
		Name:   "statusline",
		Status: CheckOK,
		Detail: "not enabled (opt-in: run 'odd-agy statusline enable')",
	}
}

