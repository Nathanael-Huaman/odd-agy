package installer

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const maxPluginConfigBytes int64 = 1 << 20 // 1 MiB

var pluginMCPConfigCandidates = []string{"mcp_config.json", ".mcp.json", "mcp.json"}

type pluginManifest struct {
	Name string `json:"name"`
}

type pluginMCPConfigDoc struct {
	MCPServers *map[string]json.RawMessage `json:"mcpServers"`
}

type pluginMCPServerEntry struct {
	Command   string `json:"command"`
	URL       string `json:"url"`
	ServerURL string `json:"serverUrl"`
	Disabled  bool   `json:"disabled"`
}

// DetectEngramMCPPlugins scans <homeDir>/.gemini/antigravity-cli/plugins/ and
// <homeDir>/.gemini/config/plugins/ for enabled Engram MCP server definitions.
// Missing homeDir or plugin roots return an empty slice and nil error. Symlinked
// roots, plugin directories, and config files are ignored, config reads are
// bounded to 1 MiB, and env/secret fields are never decoded or exposed.
func DetectEngramMCPPlugins(homeDir string) ([]EngramMCPPlugin, error) {
	hd := strings.TrimSpace(homeDir)
	if hd == "" {
		return nil, nil
	}

	roots := [][]string{
		{".gemini", "antigravity-cli", "plugins"},
		{".gemini", "config", "plugins"},
	}

	type dedupeKey struct {
		pluginDir  string
		serverName string
	}
	seen := make(map[dedupeKey]struct{})
	var detected []EngramMCPPlugin

	for _, parts := range roots {
		rootDir, ok := safeExistingDir(hd, parts...)
		if !ok {
			continue
		}
		entries, err := os.ReadDir(rootDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			pluginDir := filepath.Join(rootDir, entry.Name())
			info, err := os.Lstat(pluginDir)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				continue
			}

			matches := scanPluginDir(pluginDir, entry.Name())
			for _, m := range matches {
				key := dedupeKey{pluginDir: m.PluginDir, serverName: m.ServerName}
				if _, exists := seen[key]; exists {
					continue
				}
				seen[key] = struct{}{}
				detected = append(detected, m)
			}
		}
	}

	slices.SortFunc(detected, func(a, b EngramMCPPlugin) int {
		if c := cmp.Compare(a.PluginDir, b.PluginDir); c != 0 {
			return c
		}
		return cmp.Compare(a.ServerName, b.ServerName)
	})
	return detected, nil
}

func safeExistingDir(base string, parts ...string) (string, bool) {
	cur := base
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", false
		}
	}
	return cur, true
}

func scanPluginDir(pluginDir, entryName string) []EngramMCPPlugin {
	pluginName := readPluginName(pluginDir, entryName)
	nameFallback := containsEngram(pluginName) || containsEngram(entryName)

	var matches []EngramMCPPlugin
	for _, cfgName := range pluginMCPConfigCandidates {
		cfgPath := filepath.Join(pluginDir, cfgName)
		data, exists, readErr := readBoundedRegularFile(cfgPath, maxPluginConfigBytes)
		if !exists {
			continue
		}
		if readErr != nil {
			if nameFallback {
				matches = append(matches, EngramMCPPlugin{
					PluginName: pluginName,
					ServerName: EngramMCPKey,
					PluginDir:  pluginDir,
					ConfigPath: cfgPath,
				})
			}
			continue
		}

		var doc pluginMCPConfigDoc
		if err := json.Unmarshal(data, &doc); err != nil || doc.MCPServers == nil {
			if nameFallback {
				matches = append(matches, EngramMCPPlugin{
					PluginName: pluginName,
					ServerName: EngramMCPKey,
					PluginDir:  pluginDir,
					ConfigPath: cfgPath,
				})
			}
			continue
		}

		for serverName, rawEntry := range *doc.MCPServers {
			cmd, enabled := parseEnabledPluginMCPServer(rawEntry)
			if !enabled {
				continue
			}
			if containsEngram(serverName) || commandBaseName(cmd) == EngramMCPKey {
				matches = append(matches, EngramMCPPlugin{
					PluginName: pluginName,
					ServerName: serverName,
					PluginDir:  pluginDir,
					ConfigPath: cfgPath,
				})
			}
		}
	}
	return matches
}

func readPluginName(pluginDir, fallback string) string {
	data, exists, err := readBoundedRegularFile(filepath.Join(pluginDir, "plugin.json"), maxPluginConfigBytes)
	if !exists || err != nil {
		return fallback
	}
	var mf pluginManifest
	if err := json.Unmarshal(data, &mf); err != nil {
		return fallback
	}
	if trimmed := strings.TrimSpace(mf.Name); trimmed != "" {
		return trimmed
	}
	return fallback
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, true, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, true, err
	}
	if int64(len(data)) > maxBytes {
		return nil, true, fmt.Errorf("%s exceeds %d bytes", path, maxBytes)
	}
	return data, true, nil
}

func parseEnabledPluginMCPServer(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var entry pluginMCPServerEntry
	if err := json.Unmarshal(trimmed, &entry); err != nil {
		return "", false
	}
	if entry.Disabled {
		return "", false
	}
	cmd := strings.TrimSpace(entry.Command)
	url := strings.TrimSpace(entry.URL)
	serverURL := strings.TrimSpace(entry.ServerURL)
	if cmd == "" && url == "" && serverURL == "" {
		return "", false
	}
	return cmd, true
}

func containsEngram(s string) bool {
	return strings.Contains(strings.ToLower(s), EngramMCPKey)
}

func commandBaseName(cmd string) string {
	trimmed := strings.TrimSpace(cmd)
	if idx := strings.LastIndexAny(trimmed, `/\`); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	return strings.TrimSuffix(strings.ToLower(trimmed), ".exe")
}

// FormatEngramMCPPlugins formats detected duplicate Engram MCP plugins as
// "<PluginName>_<ServerName> at <PluginDir>" joined by "; ".
func FormatEngramMCPPlugins(plugins []EngramMCPPlugin) string {
	items := make([]string, 0, len(plugins))
	for _, p := range plugins {
		items = append(items, fmt.Sprintf("%s_%s at %s", p.PluginName, p.ServerName, p.PluginDir))
	}
	return strings.Join(items, "; ")
}
