package installer

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

const maxPluginConfigBytes int64 = 1 << 20 // 1 MiB

var (
	pluginMCPConfigCandidates = []string{"mcp_config.json", ".mcp.json", "mcp.json"}
	errPluginConfigTooLarge   = errors.New("plugin config exceeds maximum size")
)

type pluginManifest struct {
	Name string `json:"name"`
}

type pluginMCPConfigDoc struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
}

type pluginMCPServerEntry struct {
	Command   string `json:"command"`
	URL       string `json:"url"`
	ServerURL string `json:"serverUrl"`
	Disabled  bool   `json:"disabled"`
}

// DetectEngramMCPPlugins scans <homeDir>/.gemini/antigravity-cli/plugins/ and
// <homeDir>/.gemini/config/plugins/ for enabled Engram MCP server definitions.
//
// An empty or whitespace-only homeDir intentionally returns (nil, nil) without
// falling back to os.UserHomeDir() (unlike sibling Global* helpers), allowing
// callers such as Doctor to skip home-directory inspection when unavailable.
// Missing plugin roots and symlinks/non-regular files are ignored without error;
// non-ErrNotExist filesystem/permission errors (such as EACCES) are joined and
// returned alongside any partial detections found in readable roots. Config reads
// are bounded to 1 MiB, and env/secret fields are never decoded or exposed.
func DetectEngramMCPPlugins(homeDir string) ([]EngramMCPPlugin, error) {
	hd := strings.TrimSpace(homeDir)
	if hd == "" {
		return nil, nil
	}

	baseRoot, err := os.OpenRoot(hd)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open home directory %s: %w", hd, err)
	}
	defer baseRoot.Close()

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
	var scanErrs []error

	for _, parts := range roots {
		matches, rootErr := scanPluginsRoot(baseRoot, hd, parts)
		if rootErr != nil {
			scanErrs = append(scanErrs, rootErr)
		}
		for _, m := range matches {
			key := dedupeKey{pluginDir: m.PluginDir, serverName: m.ServerName}
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			detected = append(detected, m)
		}
	}

	slices.SortFunc(detected, func(a, b EngramMCPPlugin) int {
		if c := cmp.Compare(a.PluginDir, b.PluginDir); c != 0 {
			return c
		}
		return cmp.Compare(a.ServerName, b.ServerName)
	})
	return detected, errors.Join(scanErrs...)
}

func scanPluginsRoot(baseRoot *os.Root, hd string, parts []string) ([]EngramMCPPlugin, error) {
	curRoot := baseRoot
	curPath := hd
	for _, part := range parts {
		curPath = filepath.Join(curPath, part)
		nextRoot, ok, err := openSafeChildDirRoot(curRoot, part)
		if curRoot != baseRoot {
			_ = curRoot.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("inspect %s: %w", curPath, err)
		}
		if !ok {
			return nil, nil
		}
		curRoot = nextRoot
	}
	defer curRoot.Close()

	dirFile, err := curRoot.Open(".")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open %s: %w", curPath, err)
	}
	entries, readErr := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read %s: %w", curPath, readErr)
	}

	var detected []EngramMCPPlugin
	var scanErrs []error
	for _, entry := range entries {
		entryName := entry.Name()
		pluginDir := filepath.Join(curPath, entryName)
		pluginRoot, ok, err := openSafeChildDirRoot(curRoot, entryName)
		if err != nil {
			scanErrs = append(scanErrs, fmt.Errorf("inspect %s: %w", pluginDir, err))
			continue
		}
		if !ok {
			continue
		}

		matches, pluginErr := scanPluginDir(pluginRoot, pluginDir, entryName)
		_ = pluginRoot.Close()
		if pluginErr != nil {
			scanErrs = append(scanErrs, pluginErr)
		}
		detected = append(detected, matches...)
	}
	return detected, errors.Join(scanErrs...)
}

func openSafeChildDirRoot(parent *os.Root, name string) (*os.Root, bool, error) {
	lstatInfo, err := parent.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.IsDir() {
		return nil, false, nil
	}

	childRoot, err := parent.OpenRoot(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}

	dirFile, err := childRoot.Open(".")
	if err != nil {
		_ = childRoot.Close()
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	fstatInfo, statErr := dirFile.Stat()
	_ = dirFile.Close()
	if statErr != nil {
		_ = childRoot.Close()
		return nil, false, statErr
	}
	if !fstatInfo.IsDir() || !os.SameFile(lstatInfo, fstatInfo) {
		_ = childRoot.Close()
		return nil, false, nil
	}
	return childRoot, true, nil
}

func scanPluginDir(pluginRoot *os.Root, pluginDir, entryName string) ([]EngramMCPPlugin, error) {
	pluginName := readPluginName(pluginRoot, entryName)
	nameFallback := containsEngram(pluginName) || containsEngram(entryName)

	var matches []EngramMCPPlugin
	var scanErrs []error
	appendFallback := func(cfgPath string) {
		if nameFallback {
			matches = append(matches, EngramMCPPlugin{
				PluginName: pluginName,
				ServerName: EngramMCPKey,
				PluginDir:  pluginDir,
				ConfigPath: cfgPath,
			})
		}
	}

	for _, cfgName := range pluginMCPConfigCandidates {
		cfgPath := filepath.Join(pluginDir, cfgName)
		data, exists, readErr := readBoundedRegularFile(pluginRoot, cfgName, maxPluginConfigBytes)
		if !exists {
			if readErr != nil {
				scanErrs = append(scanErrs, fmt.Errorf("stat %s: %w", cfgPath, readErr))
			}
			continue
		}
		if readErr != nil {
			if nameFallback {
				appendFallback(cfgPath)
			} else if !errors.Is(readErr, errPluginConfigTooLarge) {
				scanErrs = append(scanErrs, fmt.Errorf("read %s: %w", cfgPath, readErr))
			}
			continue
		}

		var doc pluginMCPConfigDoc
		if err := json.Unmarshal(data, &doc); err != nil || doc.MCPServers == nil {
			appendFallback(cfgPath)
			continue
		}

		for serverName, rawEntry := range doc.MCPServers {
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
	return matches, errors.Join(scanErrs...)
}

func readPluginName(pluginRoot *os.Root, fallback string) string {
	data, exists, err := readBoundedRegularFile(pluginRoot, "plugin.json", maxPluginConfigBytes)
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

func readBoundedRegularFile(root *os.Root, name string, maxBytes int64) ([]byte, bool, error) {
	lstatInfo, err := root.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, false, nil
	}

	f, err := root.Open(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, true, err
	}
	defer f.Close()

	fstatInfo, err := f.Stat()
	if err != nil {
		return nil, true, err
	}
	if !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return nil, false, nil
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, true, err
	}
	if int64(len(data)) > maxBytes {
		return nil, true, fmt.Errorf("%s: %w (%d bytes)", name, errPluginConfigTooLarge, maxBytes)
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
// "<PluginName>_<ServerName> at <PluginDir>" joined by "; ", sanitizing
// untrusted plugin metadata against terminal escape sequences and control characters.
func FormatEngramMCPPlugins(plugins []EngramMCPPlugin) string {
	items := make([]string, 0, len(plugins))
	for _, p := range plugins {
		items = append(items, fmt.Sprintf("%s_%s at %s",
			sanitizePluginDisplay(p.PluginName),
			sanitizePluginDisplay(p.ServerName),
			sanitizePluginDisplay(p.PluginDir),
		))
	}
	return strings.Join(items, "; ")
}

func sanitizePluginDisplay(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false

	writeCollapsedSpace := func() {
		if b.Len() > 0 && !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}

	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			i = skipEscapeSequence(s, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		i += size

		switch {
		case r == ' ' || r == '\r' || r == '\n' || r == '\t' || r == '\u2028' || r == '\u2029':
			writeCollapsedSpace()
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			continue
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}
	return strings.TrimRight(b.String(), " ")
}

func skipEscapeSequence(s string, idx int) int {
	n := len(s)
	idx++ // consume ESC (0x1b)
	if idx >= n {
		return n
	}
	switch s[idx] {
	case '[': // CSI: ESC [ params/intermediates final(0x40..0x7e)
		idx++
		for idx < n && s[idx] >= 0x20 && s[idx] <= 0x3f {
			idx++
		}
		if idx < n && s[idx] >= 0x40 && s[idx] <= 0x7e {
			idx++
		}
		return idx
	case ']', 'P', 'X', '^', '_': // OSC / DCS / SOS / PM / APC terminated by BEL or ST (ESC \)
		idx++
		for idx < n {
			if s[idx] == 0x07 {
				return idx + 1
			}
			if s[idx] == 0x1b && idx+1 < n && s[idx+1] == '\\' {
				return idx + 2
			}
			if r, size := utf8.DecodeRuneInString(s[idx:]); r == 0x9c {
				return idx + size
			} else if size > 0 {
				idx += size
			} else {
				idx++
			}
		}
		return n
	default: // 2-byte ESC sequence (or ESC + intermediates + final byte)
		for idx < n && s[idx] >= 0x20 && s[idx] <= 0x2f {
			idx++
		}
		if idx < n && s[idx] >= 0x30 && s[idx] <= 0x7e {
			idx++
		}
		return idx
	}
}
