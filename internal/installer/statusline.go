package installer

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

const (
	statuslineCommand      = "odd-agy statusline"
	statuslineTitleCommand = "odd-agy statusline --title"
)

// StatuslineState describes the opt-in statusLine and title configuration in
// <homeDir>/.gemini/antigravity-cli/settings.json.
type StatuslineState struct {
	SettingsPath         string
	Configured           bool
	Enabled              bool
	ManagedByOddAgy      bool
	StackWithDefault     bool
	Command              string
	CustomConflict       bool
	TitleConfigured      bool
	TitleEnabled         bool
	TitleManagedByOddAgy bool
	TitleCommand         string
	TitleCustomConflict  bool
	BackupPath           string
}

// StatuslineEnableOptions configures EnableStatusline behavior.
type StatuslineEnableOptions struct {
	Force          bool
	WithTitle      bool
	ReplaceDefault bool
}

// StatuslineDisableOptions configures DisableStatusline behavior.
type StatuslineDisableOptions struct {
	Force     bool
	WithTitle bool
}

// SanitizeDisplay strips terminal escape sequences and control characters from
// untrusted display strings before writing them to stdout/stderr.
func SanitizeDisplay(s string) string {
	return sanitizePluginDisplay(s)
}

// CheckStatusline inspects <homeDir>/.gemini/antigravity-cli/settings.json without
// modifying disk and reports the current statusLine and title state.
func CheckStatusline(homeDir string) (StatuslineState, error) {
	hd := resolveHomeDir(homeDir)
	if hd == "" {
		return StatuslineState{}, errors.New("home directory unavailable")
	}
	if err := checkGlobalSettingsSymlinks(hd); err != nil {
		return StatuslineState{}, err
	}
	p := GlobalSettingsPath(hd)

	doc, exists, err := readJSONObject(p)
	if err != nil {
		return StatuslineState{}, err
	}
	if !exists {
		return StatuslineState{SettingsPath: p}, nil
	}
	return parseStatuslineDoc(doc, p)
}

// EnableStatusline writes the official agy statusLine (and optionally title)
// object into <homeDir>/.gemini/antigravity-cli/settings.json, creating a 0600
// backup of any existing file before writing and preserving all unrelated keys.
func EnableStatusline(homeDir string, opts StatuslineEnableOptions) (StatuslineState, error) {
	hd := resolveHomeDir(homeDir)
	if hd == "" {
		return StatuslineState{}, errors.New("home directory unavailable")
	}
	if err := checkGlobalSettingsSymlinks(hd); err != nil {
		return StatuslineState{}, err
	}
	p := GlobalSettingsPath(hd)

	var origBytes []byte
	doc, exists, err := readJSONObject(p)
	if err != nil {
		return StatuslineState{}, err
	}
	if exists {
		origBytes, err = os.ReadFile(p)
		if err != nil {
			return StatuslineState{}, fmt.Errorf("read %s for backup: %w", p, err)
		}
	}

	cur, err := parseStatuslineDoc(doc, p)
	if err != nil {
		return StatuslineState{}, err
	}
	if cur.CustomConflict && !opts.Force {
		return StatuslineState{}, fmt.Errorf("%s: custom statusLine already configured (%q); pass --force to overwrite", p, sanitizePluginDisplay(cur.Command))
	}
	if opts.WithTitle && cur.TitleCustomConflict && !opts.Force {
		return StatuslineState{}, fmt.Errorf("%s: custom title already configured (%q); pass --force to overwrite", p, sanitizePluginDisplay(cur.TitleCommand))
	}

	wantStack := !opts.ReplaceDefault
	needsStatuslineWrite := !exists || !isCanonicalStatuslineEntry(doc["statusLine"], wantStack)
	needsTitleWrite := opts.WithTitle && (!exists || !isCanonicalTitleEntry(doc["title"]))
	if !needsStatuslineWrite && !needsTitleWrite {
		return cur, nil
	}

	var backupPath string
	if exists {
		backupPath, err = allocateSettingsBackupPath(p)
		if err != nil {
			return StatuslineState{}, err
		}
		if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
			return StatuslineState{}, fmt.Errorf("write backup %s: %w", backupPath, err)
		}
	}

	doc["statusLine"] = map[string]any{
		"type":               "command",
		"command":            statuslineCommand,
		"enabled":            true,
		"stack_with_default": wantStack,
	}
	if opts.WithTitle {
		doc["title"] = map[string]any{
			"type":    "command",
			"command": statuslineTitleCommand,
			"enabled": true,
		}
	}

	if err := writeJSONAtomic(p, doc, 0o600); err != nil {
		return StatuslineState{}, err
	}

	next, err := parseStatuslineDoc(doc, p)
	if err != nil {
		return StatuslineState{}, err
	}
	next.BackupPath = backupPath
	return next, nil
}

// DisableStatusline removes odd-agy's statusLine (and managed title) entry from
// <homeDir>/.gemini/antigravity-cli/settings.json while preserving all other keys.
func DisableStatusline(homeDir string, opts StatuslineDisableOptions) (StatuslineState, error) {
	hd := resolveHomeDir(homeDir)
	if hd == "" {
		return StatuslineState{}, errors.New("home directory unavailable")
	}
	if err := checkGlobalSettingsSymlinks(hd); err != nil {
		return StatuslineState{}, err
	}
	p := GlobalSettingsPath(hd)

	doc, exists, err := readJSONObject(p)
	if err != nil {
		return StatuslineState{}, err
	}
	if !exists {
		return StatuslineState{SettingsPath: p}, nil
	}

	cur, err := parseStatuslineDoc(doc, p)
	if err != nil {
		if !opts.Force {
			return StatuslineState{}, err
		}
	}
	if cur.CustomConflict && !opts.Force {
		return StatuslineState{}, fmt.Errorf("%s: custom statusLine configured (%q); pass --force to remove", p, sanitizePluginDisplay(cur.Command))
	}
	if opts.WithTitle && cur.TitleCustomConflict && !opts.Force {
		return StatuslineState{}, fmt.Errorf("%s: custom title configured (%q); pass --force to remove", p, sanitizePluginDisplay(cur.TitleCommand))
	}

	_, hasStatusLine := doc["statusLine"]
	_, hasTitle := doc["title"]
	removeTitle := hasTitle && (cur.TitleManagedByOddAgy || (opts.WithTitle && opts.Force))
	if !hasStatusLine && !removeTitle {
		return cur, nil
	}

	origBytes, err := os.ReadFile(p)
	if err != nil {
		return StatuslineState{}, fmt.Errorf("read %s for backup: %w", p, err)
	}
	backupPath, err := allocateSettingsBackupPath(p)
	if err != nil {
		return StatuslineState{}, err
	}
	if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
		return StatuslineState{}, fmt.Errorf("write backup %s: %w", backupPath, err)
	}

	delete(doc, "statusLine")
	if removeTitle {
		delete(doc, "title")
	}

	if err := writeJSONAtomic(p, doc, 0o600); err != nil {
		return StatuslineState{}, err
	}

	next, err := parseStatuslineDoc(doc, p)
	if err != nil {
		return StatuslineState{}, err
	}
	next.BackupPath = backupPath
	return next, nil
}

type parsedStatuslineEntry struct {
	configured       bool
	enabled          bool
	managedByOddAgy  bool
	stackWithDefault bool
	command          string
	customConflict   bool
}

func parseStatuslineDoc(doc map[string]any, filePath string) (StatuslineState, error) {
	st := StatuslineState{SettingsPath: filePath}

	sl, err := parseStatuslineEntry(doc["statusLine"], filePath, "statusLine")
	if err != nil {
		return StatuslineState{}, err
	}
	st.Configured = sl.configured
	st.Enabled = sl.enabled
	st.ManagedByOddAgy = sl.managedByOddAgy
	st.StackWithDefault = sl.stackWithDefault
	st.Command = sl.command
	st.CustomConflict = sl.customConflict

	title, err := parseStatuslineEntry(doc["title"], filePath, "title")
	if err != nil {
		return StatuslineState{}, err
	}
	st.TitleConfigured = title.configured
	st.TitleEnabled = title.enabled
	st.TitleManagedByOddAgy = title.managedByOddAgy
	st.TitleCommand = title.command
	st.TitleCustomConflict = title.customConflict

	return st, nil
}

func parseStatuslineEntry(raw any, filePath, key string) (parsedStatuslineEntry, error) {
	if raw == nil {
		return parsedStatuslineEntry{}, nil
	}
	// Legacy bare boolean is treated as no command and no custom conflict.
	if _, isBool := raw.(bool); isBool {
		return parsedStatuslineEntry{}, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return parsedStatuslineEntry{}, fmt.Errorf("%s: %s must be a JSON object", filePath, key)
	}

	var cmd string
	if rawCmd, hasCmd := m["command"]; hasCmd && rawCmd != nil {
		s, ok := rawCmd.(string)
		if !ok {
			return parsedStatuslineEntry{}, fmt.Errorf("%s: %s.command must be a string", filePath, key)
		}
		cmd = strings.TrimSpace(s)
	}

	var enabled bool
	if rawEnabled, hasEnabled := m["enabled"]; hasEnabled && rawEnabled != nil {
		b, ok := rawEnabled.(bool)
		if !ok {
			return parsedStatuslineEntry{}, fmt.Errorf("%s: %s.enabled must be a boolean", filePath, key)
		}
		enabled = b
	} else if cmd != "" {
		enabled = true
	}

	var stackWithDefault bool
	if rawStack, hasStack := m["stack_with_default"]; hasStack && rawStack != nil {
		b, ok := rawStack.(bool)
		if !ok {
			return parsedStatuslineEntry{}, fmt.Errorf("%s: %s.stack_with_default must be a boolean", filePath, key)
		}
		stackWithDefault = b
	}

	if cmd == "" {
		if len(m) > 0 && enabled {
			return parsedStatuslineEntry{
				configured:       true,
				enabled:          enabled,
				stackWithDefault: stackWithDefault,
				customConflict:   true,
			}, nil
		}
		return parsedStatuslineEntry{}, nil
	}

	managed := isOddAgyStatuslineCommand(cmd)
	return parsedStatuslineEntry{
		configured:       true,
		enabled:          enabled,
		managedByOddAgy:  managed,
		stackWithDefault: stackWithDefault,
		command:          cmd,
		customConflict:   !managed,
	}, nil
}

func isCanonicalStatuslineEntry(raw any, wantStack bool) bool {
	m, ok := raw.(map[string]any)
	if !ok || len(m) != 4 {
		return false
	}
	typ, _ := m["type"].(string)
	cmd, _ := m["command"].(string)
	enabled, okE := m["enabled"].(bool)
	stack, okS := m["stack_with_default"].(bool)
	return typ == "command" && cmd == statuslineCommand && okE && enabled && okS && stack == wantStack
}

func isCanonicalTitleEntry(raw any) bool {
	m, ok := raw.(map[string]any)
	if !ok || len(m) != 3 {
		return false
	}
	typ, _ := m["type"].(string)
	cmd, _ := m["command"].(string)
	enabled, okE := m["enabled"].(bool)
	return typ == "command" && cmd == statuslineTitleCommand && okE && enabled
}

// isOddAgyStatuslineCommand strictly checks whether cmd directly invokes
// "odd-agy statusline" (optionally via an explicit path or quoted binary path,
// and optionally followed by --title and/or --no-color).
func isOddAgyStatuslineCommand(cmd string) bool {
	tokens, ok := splitCommandTokens(cmd)
	if !ok || len(tokens) < 2 {
		return false
	}
	base := tokens[0]
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	if base != "odd-agy" && !strings.EqualFold(base, "odd-agy.exe") {
		return false
	}
	if tokens[1] != "statusline" {
		return false
	}
	for _, arg := range tokens[2:] {
		if arg != "--title" && arg != "--no-color" {
			return false
		}
	}
	return true
}

func splitCommandTokens(s string) ([]string, bool) {
	var tokens []string
	var cur strings.Builder
	inToken := false
	var quote byte

	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			if quote == '"' && c == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
				i++
				cur.WriteByte(s[i])
				continue
			}
			cur.WriteByte(c)
			continue
		}

		switch c {
		case ' ', '\t', '\r', '\n':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
		case '"', '\'':
			quote = c
			inToken = true
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}

	if quote != 0 {
		return nil, false
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, true
}
