package statusline

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxReadBytes  = 512 * 1024
	maxTitleRunes = 80

	ansiReset   = "\x1b[0m"
	ansiDim     = "\x1b[2m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiBlue    = "\x1b[34m"
	ansiMagenta = "\x1b[35m"
	ansiCyan    = "\x1b[36m"
)

// ModelInfo holds the model metadata from the agy statusline payload.
type ModelInfo struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Effort      string `json:"effort"`
}

// WorkspaceInfo holds workspace directory hints from the agy statusline payload.
type WorkspaceInfo struct {
	CurrentDir string `json:"current_dir"`
	ProjectDir string `json:"project_dir"`
}

// CostInfo holds session cost metrics from the agy statusline payload.
type CostInfo struct {
	TotalUSD    float64 `json:"total_usd"`
	SubagentUSD float64 `json:"subagent_usd"`
	Estimated   bool    `json:"estimated"`
}

// TokenUsageInfo holds per-turn or current token usage metrics from the agy payload.
type TokenUsageInfo struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

// ContextWindowInfo holds context window sizing and token totals from the agy payload.
type ContextWindowInfo struct {
	TotalInputTokens    int64           `json:"total_input_tokens"`
	TotalOutputTokens   int64           `json:"total_output_tokens"`
	ContextWindowSize   int64           `json:"context_window_size"`
	UsedPercentage      *float64        `json:"used_percentage"`
	RemainingPercentage *float64        `json:"remaining_percentage"`
	CurrentUsage        *TokenUsageInfo `json:"current_usage"`
}

// SubagentInfo describes an active or recent native subagent in the agy payload.
type SubagentInfo struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Model  string `json:"model"`
	Status string `json:"status"`
}

// Payload represents the official agy statusline JSON payload read from stdin.
// Sensitive or unused fields such as email and transcript_path are intentionally omitted.
type Payload struct {
	CWD               string             `json:"cwd"`
	ConversationID    string             `json:"conversation_id"`
	SessionID         string             `json:"session_id"`
	ConversationTitle string             `json:"conversation_title"`
	Model             *ModelInfo         `json:"model"`
	Workspace         *WorkspaceInfo     `json:"workspace"`
	AgentState        string             `json:"agent_state"`
	Subagents         []SubagentInfo     `json:"subagents"`
	TaskCount         int                `json:"task_count"`
	TerminalWidth     int                `json:"terminal_width"`
	Cost              *CostInfo          `json:"cost"`
	ContextWindow     *ContextWindowInfo `json:"context_window"`
}

// LiveSessionState is the secret-free bounded live session snapshot persisted by Render
// for consumption by odd-agy sidebar and sidecars.
type LiveSessionState struct {
	ConversationID    string             `json:"conversationId"`
	ConversationTitle string             `json:"conversationTitle,omitempty"`
	Model             *ModelInfo         `json:"model,omitempty"`
	AgentState        string             `json:"agentState,omitempty"`
	Subagents         []SubagentInfo     `json:"subagents,omitempty"`
	ContextWindow     *ContextWindowInfo `json:"contextWindow,omitempty"`
	Cost              *CostInfo          `json:"cost,omitempty"`
	TaskCount         int                `json:"taskCount,omitempty"`
	UpdatedAt         string             `json:"updatedAt"`
}

// Options configures statusline and title rendering.
type Options struct {
	FallbackCWD    string
	NoColor        bool
	PricingHomeDir string
}

type oddConfig struct {
	DelegationMode string `json:"delegationMode"`
	RDDEnabled     bool   `json:"rddEnabled"`
}

type oddProfiles struct {
	ActiveProfile string `json:"activeProfile"`
}

type todoState struct {
	Tasks []struct {
		Title  string `json:"title"`
		Status string `json:"status"`
	} `json:"tasks"`
}

type rddLineage struct {
	Status    string            `json:"status"`
	Authority string            `json:"authority"`
	Blockers  []json.RawMessage `json:"blockers"`
	UpdatedAt string            `json:"updatedAt"`
}

type todoSummary struct {
	Done            int
	Total           int
	Blocked         int
	ActiveTaskTitle string
}

// ParsePayload decodes the stdin JSON payload, degrading gracefully on empty or malformed input.
func ParsePayload(stdin []byte) Payload {
	var p Payload
	if len(stdin) == 0 {
		return p
	}
	_ = json.Unmarshal(stdin, &p)
	return p
}

// Render builds a single-line statusline for the agy status payload and workspace on disk.
func Render(stdin []byte, opts Options) string {
	if strings.TrimSpace(opts.PricingHomeDir) == "" {
		if home, err := os.UserHomeDir(); err == nil {
			opts.PricingHomeDir = home
		}
	}

	p := ParsePayload(stdin)
	workspace := resolveWorkspace(p, opts.FallbackCWD)
	gitDir, _, branch, oddRoot := ResolveWorkspaceState(workspace)

	WriteLiveSessionBestEffort(p, gitDir, oddRoot)

	var out string
	if oddRoot != "" {
		out = renderODD(p, opts, oddRoot, gitDir, branch)
	} else {
		out = renderNonODD(p, opts, branch)
	}

	if p.TerminalWidth > 0 && out != "" {
		out = truncateANSI(out, p.TerminalWidth)
	}
	return out
}

// ResolveWorkspaceState resolves git and ODD workspace directories and branch name
// without spawning subprocesses.
func ResolveWorkspaceState(workspace string) (gitDir, gitRoot, branch, oddRoot string) {
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		return "", "", "", ""
	}
	ws = filepath.Clean(ws)
	gitDir, gitRoot, branch = resolveGit(ws)
	oddRoot = resolveODDRoot(ws, gitRoot)
	return gitDir, gitRoot, branch, oddRoot
}

// LiveSessionPath returns the path to the live-session bridge JSON file for a workspace,
// or "" if neither gitDir nor oddRoot is available.
func LiveSessionPath(gitDir, oddRoot string) string {
	if gd := strings.TrimSpace(gitDir); gd != "" {
		return filepath.Join(filepath.Clean(gd), "odd-agy", "live-session.json")
	}
	if or := strings.TrimSpace(oddRoot); or != "" {
		return filepath.Join(filepath.Clean(or), ".agents", "odd", ".state", "live-session.json")
	}
	return ""
}

// WriteLiveSessionBestEffort persists a bounded, sanitized, secret-free LiveSessionState
// atomically when live session identity or state+model is present and a valid target path exists.
// It rejects symlinks and silently ignores any I/O errors so Render never slows down or fails.
func WriteLiveSessionBestEffort(p Payload, gitDir, oddRoot string) {
	convID := sanitizeText(firstNonEmpty(p.ConversationID, p.SessionID))
	agentState := sanitizeText(p.AgentState)
	if convID == "" && (agentState == "" || p.Model == nil) {
		return
	}

	stateDir, target, ok := prepareLiveSessionTarget(gitDir, oddRoot)
	if !ok {
		return
	}

	st := LiveSessionState{
		ConversationID:    convID,
		ConversationTitle: sanitizeText(p.ConversationTitle),
		AgentState:        agentState,
		UpdatedAt:         time.Now().UTC().Format(time.RFC3339),
	}
	if p.TaskCount > 0 {
		st.TaskCount = p.TaskCount
	}
	if p.Model != nil {
		st.Model = &ModelInfo{
			ID:          sanitizeText(p.Model.ID),
			DisplayName: sanitizeText(p.Model.DisplayName),
			Effort:      sanitizeText(p.Model.Effort),
		}
	}
	if len(p.Subagents) > 0 {
		subs := make([]SubagentInfo, 0, len(p.Subagents))
		for _, sa := range p.Subagents {
			subs = append(subs, SubagentInfo{
				Name:   sanitizeText(sa.Name),
				Role:   sanitizeText(sa.Role),
				Model:  sanitizeText(sa.Model),
				Status: sanitizeText(sa.Status),
			})
		}
		st.Subagents = subs
	}
	if p.ContextWindow != nil {
		st.ContextWindow = sanitizeContextWindow(p.ContextWindow)
	}
	if p.Cost != nil {
		st.Cost = sanitizeCostInfo(p.Cost)
	}

	data, err := json.Marshal(st)
	if err != nil {
		return
	}

	tmp, err := os.CreateTemp(stateDir, ".tmp-live-session-*.json")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpName, target); err != nil {
		return
	}
	cleanup = false
}

func prepareLiveSessionTarget(gitDir, oddRoot string) (stateDir, target string, ok bool) {
	gd := strings.TrimSpace(gitDir)
	or := strings.TrimSpace(oddRoot)

	if gd != "" {
		cleanGD := filepath.Clean(gd)
		if isRealDir(cleanGD) && isRealRegularFile(filepath.Join(cleanGD, "HEAD")) {
			stateDir = filepath.Join(cleanGD, "odd-agy")
		}
	}
	if stateDir == "" && or != "" {
		cleanOR := filepath.Clean(or)
		agentsDir := filepath.Join(cleanOR, ".agents")
		oddDir := filepath.Join(agentsDir, "odd")
		if isRealDir(cleanOR) && isRealDir(agentsDir) && isRealDir(oddDir) {
			stateDir = filepath.Join(oddDir, ".state")
		}
	}
	if stateDir == "" {
		return "", "", false
	}

	if info, err := os.Lstat(stateDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", "", false
		}
	} else if os.IsNotExist(err) {
		if err := os.Mkdir(stateDir, 0o700); err != nil {
			return "", "", false
		}
	} else {
		return "", "", false
	}

	target = filepath.Join(stateDir, "live-session.json")
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", "", false
		}
	} else if !os.IsNotExist(err) {
		return "", "", false
	}

	return stateDir, target, true
}

func isRealDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

func isRealRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func sanitizeContextWindow(cw *ContextWindowInfo) *ContextWindowInfo {
	if cw == nil {
		return nil
	}
	cp := &ContextWindowInfo{
		TotalInputTokens:  cw.TotalInputTokens,
		TotalOutputTokens: cw.TotalOutputTokens,
		ContextWindowSize: cw.ContextWindowSize,
	}
	if cw.UsedPercentage != nil && !math.IsNaN(*cw.UsedPercentage) && !math.IsInf(*cw.UsedPercentage, 0) {
		v := *cw.UsedPercentage
		cp.UsedPercentage = &v
	}
	if cw.RemainingPercentage != nil && !math.IsNaN(*cw.RemainingPercentage) && !math.IsInf(*cw.RemainingPercentage, 0) {
		v := *cw.RemainingPercentage
		cp.RemainingPercentage = &v
	}
	if cw.CurrentUsage != nil {
		u := *cw.CurrentUsage
		cp.CurrentUsage = &u
	}
	return cp
}

func sanitizeCostInfo(c *CostInfo) *CostInfo {
	if c == nil {
		return nil
	}
	cp := &CostInfo{
		Estimated: c.Estimated,
	}
	if !math.IsNaN(c.TotalUSD) && !math.IsInf(c.TotalUSD, 0) {
		cp.TotalUSD = c.TotalUSD
	}
	if !math.IsNaN(c.SubagentUSD) && !math.IsInf(c.SubagentUSD, 0) {
		cp.SubagentUSD = c.SubagentUSD
	}
	return cp
}

// RenderTitle builds a plain-text single-line terminal/window title (<= 80 runes, never ANSI).
func RenderTitle(stdin []byte, opts Options) string {
	p := ParsePayload(stdin)
	workspace := resolveWorkspace(p, opts.FallbackCWD)
	gitDir, gitRoot, branch := resolveGit(workspace)
	oddRoot := resolveODDRoot(workspace, gitRoot)

	var projectRoot string
	switch {
	case p.Workspace != nil && strings.TrimSpace(p.Workspace.ProjectDir) != "":
		projectRoot = filepath.Clean(strings.TrimSpace(p.Workspace.ProjectDir))
	case oddRoot != "":
		projectRoot = oddRoot
	case gitRoot != "":
		projectRoot = gitRoot
	case workspace != "":
		projectRoot = workspace
	}

	var projectName string
	if projectRoot != "" {
		base := sanitizeText(filepath.Base(projectRoot))
		if base != "." && base != string(filepath.Separator) {
			projectName = base
		}
	}

	var detail string
	if oddRoot != "" || gitDir != "" {
		todos := readTodoSummary(oddRoot, gitDir)
		detail = todos.ActiveTaskTitle
	}
	if detail == "" {
		detail = sanitizeText(p.ConversationTitle)
	}
	if detail == "" {
		detail = branch
	}

	var title string
	switch {
	case projectName != "" && detail != "":
		title = projectName + " · " + detail
	case projectName != "":
		title = projectName
	default:
		title = detail
	}

	return truncatePlain(title, maxTitleRunes)
}

func renderODD(p Payload, opts Options, oddRoot, gitDir, branch string) string {
	cfg := readODDConfig(oddRoot)
	profs := readODDProfiles(oddRoot)
	todos := readTodoSummary(oddRoot, gitDir)
	rddLabel, rddColor := readRDDStatus(gitDir, cfg.RDDEnabled)

	segments := make([]string, 0, 7)

	if mode := sanitizeText(cfg.DelegationMode); mode != "" {
		segments = append(segments, colorize("ODD "+mode, ansiCyan, opts.NoColor))
	}
	if prof := sanitizeText(profs.ActiveProfile); prof != "" {
		segments = append(segments, colorize(prof, ansiMagenta, opts.NoColor))
	}
	if todos.Total > 0 {
		taskColor := ansiYellow
		if todos.Blocked > 0 {
			taskColor = ansiRed
		} else if todos.Done == todos.Total {
			taskColor = ansiGreen
		}
		segments = append(segments, colorize(fmt.Sprintf("☑ %d/%d", todos.Done, todos.Total), taskColor, opts.NoColor))
	}
	if rddLabel != "" {
		segments = append(segments, colorize(rddLabel, rddColor, opts.NoColor))
	}
	if branch != "" {
		segments = append(segments, colorize("⎇ "+branch, ansiBlue, opts.NoColor))
	}
	if ctxSeg := formatContextSegment(p.ContextWindow, opts.NoColor); ctxSeg != "" {
		segments = append(segments, ctxSeg)
	}
	if costSeg := formatCostSegment(p, opts); costSeg != "" {
		segments = append(segments, costSeg)
	}

	return strings.Join(segments, " · ")
}

func renderNonODD(p Payload, opts Options, branch string) string {
	segments := make([]string, 0, 4)
	if branch != "" {
		segments = append(segments, colorize("⎇ "+branch, ansiBlue, opts.NoColor))
	}
	var modelName string
	if p.Model != nil {
		modelName = sanitizeText(p.Model.DisplayName)
		if modelName == "" {
			modelName = sanitizeText(p.Model.ID)
		}
	}
	if modelName != "" {
		segments = append(segments, colorize(modelName, ansiDim, opts.NoColor))
	}
	if ctxSeg := formatContextSegment(p.ContextWindow, opts.NoColor); ctxSeg != "" {
		segments = append(segments, ctxSeg)
	}
	if costSeg := formatCostSegment(p, opts); costSeg != "" {
		segments = append(segments, costSeg)
	}
	return strings.Join(segments, " · ")
}

func formatContextSegment(cw *ContextWindowInfo, noColor bool) string {
	if cw == nil {
		return ""
	}
	var pctFloat float64
	hasPct := false

	if cw.UsedPercentage != nil && !math.IsNaN(*cw.UsedPercentage) && !math.IsInf(*cw.UsedPercentage, 0) {
		if *cw.UsedPercentage <= 0 && cw.ContextWindowSize <= 0 && cw.TotalInputTokens <= 0 && cw.TotalOutputTokens <= 0 && cw.CurrentUsage == nil {
			return ""
		}
		pctFloat = *cw.UsedPercentage
		hasPct = true
	} else if cw.ContextWindowSize > 0 {
		var used int64
		if cw.CurrentUsage != nil {
			used = clampNonNegInt64(cw.CurrentUsage.InputTokens) +
				clampNonNegInt64(cw.CurrentUsage.CacheCreationInputTokens) +
				clampNonNegInt64(cw.CurrentUsage.CacheReadInputTokens)
		} else {
			used = clampNonNegInt64(cw.TotalInputTokens) + clampNonNegInt64(cw.TotalOutputTokens)
		}
		pctFloat = float64(used) / float64(cw.ContextWindowSize) * 100.0
		hasPct = true
	}

	if !hasPct || math.IsNaN(pctFloat) || math.IsInf(pctFloat, 0) {
		return ""
	}
	if pctFloat < 0 {
		pctFloat = 0
	} else if pctFloat > 100 {
		pctFloat = 100
	}
	pct := int(math.Round(pctFloat))

	color := ansiGreen
	if pct >= 85 {
		color = ansiRed
	} else if pct >= 65 {
		color = ansiYellow
	}
	return colorize(fmt.Sprintf("ctx %d%%", pct), color, noColor)
}

func formatCostSegment(p Payload, opts Options) string {
	usd, estimated, ok := EstimateCostUSD(p, opts.PricingHomeDir)
	if !ok || !isFinitePositive(usd) {
		return ""
	}
	prefix := ""
	if estimated {
		prefix = "~"
	}
	var costText string
	if usd >= 0.01 {
		costText = fmt.Sprintf("%s$%.2f", prefix, usd)
	} else {
		costText = fmt.Sprintf("%s$%.4f", prefix, usd)
	}
	return colorize(costText, ansiDim, opts.NoColor)
}

func resolveWorkspace(p Payload, fallback string) string {
	candidates := make([]string, 0, 4)
	if p.Workspace != nil {
		candidates = append(candidates, p.Workspace.ProjectDir, p.Workspace.CurrentDir)
	}
	candidates = append(candidates, p.CWD, fallback)
	for _, c := range candidates {
		trimmed := strings.TrimSpace(c)
		if trimmed != "" {
			return filepath.Clean(trimmed)
		}
	}
	return ""
}

func resolveGit(workspace string) (gitDir, gitRoot, branch string) {
	if workspace == "" {
		return "", "", ""
	}
	cur := filepath.Clean(workspace)
	for {
		dotGit := filepath.Join(cur, ".git")
		if info, err := os.Stat(dotGit); err == nil {
			if info.IsDir() {
				gitDir = dotGit
				gitRoot = cur
				break
			}
			if info.Mode().IsRegular() {
				if resolved := parseGitDirFile(dotGit, cur); resolved != "" {
					gitDir = resolved
					gitRoot = cur
					break
				}
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if gitDir == "" {
		return "", "", ""
	}
	branch = readGitHead(gitDir)
	return gitDir, gitRoot, branch
}

func parseGitDirFile(dotGitFile, baseDir string) string {
	data, err := readBoundedFile(dotGitFile, maxReadBytes)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "gitdir:") {
			target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
			if target == "" {
				return ""
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(baseDir, target)
			}
			return filepath.Clean(target)
		}
	}
	return ""
}

func readGitHead(gitDir string) string {
	data, err := readBoundedFile(filepath.Join(gitDir, "HEAD"), maxReadBytes)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	if line == "" {
		return ""
	}
	if strings.HasPrefix(line, "ref: refs/heads/") {
		return sanitizeText(strings.TrimPrefix(line, "ref: refs/heads/"))
	}
	if strings.HasPrefix(line, "ref: ") {
		return sanitizeText(strings.TrimSpace(strings.TrimPrefix(line, "ref: ")))
	}
	if len(line) >= 7 && isHexString(line) {
		return line[:7]
	}
	return ""
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func resolveODDRoot(workspace, gitRoot string) string {
	if workspace == "" {
		return ""
	}
	cur := filepath.Clean(workspace)
	for {
		cfgPath := filepath.Join(cur, ".agents", "odd", "config.json")
		if info, err := os.Stat(cfgPath); err == nil && !info.IsDir() {
			return cur
		}
		if gitRoot == "" || cur == gitRoot {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func readODDConfig(oddRoot string) oddConfig {
	var cfg oddConfig
	if oddRoot == "" {
		return cfg
	}
	data, err := readBoundedFile(filepath.Join(oddRoot, ".agents", "odd", "config.json"), maxReadBytes)
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(data, &cfg)
	return cfg
}

func readODDProfiles(oddRoot string) oddProfiles {
	var profs oddProfiles
	if oddRoot == "" {
		return profs
	}
	data, err := readBoundedFile(filepath.Join(oddRoot, ".agents", "odd", "profiles.json"), maxReadBytes)
	if err != nil {
		return profs
	}
	_ = json.Unmarshal(data, &profs)
	return profs
}

func readTodoSummary(oddRoot, gitDir string) todoSummary {
	var data []byte
	var err error
	if gitDir != "" {
		data, err = readBoundedFile(filepath.Join(gitDir, "odd-agy", "todo.json"), maxReadBytes)
	}
	if (gitDir == "" || err != nil) && oddRoot != "" {
		data, err = readBoundedFile(filepath.Join(oddRoot, ".agents", "odd", ".state", "todo.json"), maxReadBytes)
	}
	if err != nil || len(data) == 0 {
		return todoSummary{}
	}

	var st todoState
	if err := json.Unmarshal(data, &st); err != nil {
		return todoSummary{}
	}

	var out todoSummary
	for _, t := range st.Tasks {
		if t.Status == "dropped" {
			continue
		}
		out.Total++
		switch t.Status {
		case "done":
			out.Done++
		case "blocked":
			out.Blocked++
		case "in_progress":
			if out.ActiveTaskTitle == "" {
				out.ActiveTaskTitle = sanitizeText(t.Title)
			}
		}
	}
	return out
}

func readRDDStatus(gitDir string, rddEnabled bool) (label, color string) {
	if gitDir != "" {
		lineagesDir := filepath.Join(gitDir, "odd-agy", "rdd", "lineages")
		if entries, err := os.ReadDir(lineagesDir); err == nil {
			var (
				found       bool
				best        rddLineage
				bestPrimary time.Time
				bestMod     time.Time
				bestName    string
			)
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
					continue
				}
				p := filepath.Join(lineagesDir, entry.Name())
				data, err := readBoundedFile(p, maxReadBytes)
				if err != nil {
					continue
				}
				var lin rddLineage
				if err := json.Unmarshal(data, &lin); err != nil {
					continue
				}
				var modTime time.Time
				if info, err := entry.Info(); err == nil {
					modTime = info.ModTime()
				}
				primary := modTime
				if lin.UpdatedAt != "" {
					if parsed, err := time.Parse(time.RFC3339Nano, lin.UpdatedAt); err == nil {
						primary = parsed
					} else if parsed, err := time.Parse(time.RFC3339, lin.UpdatedAt); err == nil {
						primary = parsed
					}
				}
				if !found ||
					primary.After(bestPrimary) ||
					(primary.Equal(bestPrimary) && modTime.After(bestMod)) ||
					(primary.Equal(bestPrimary) && modTime.Equal(bestMod) && entry.Name() > bestName) {
					found = true
					best = lin
					bestPrimary = primary
					bestMod = modTime
					bestName = entry.Name()
				}
			}
			if found {
				return mapRDDLineage(best, rddEnabled)
			}
		}
	}

	if rddEnabled {
		return "RDD on", ansiGreen
	}
	return "RDD off", ansiDim
}

func mapRDDLineage(lin rddLineage, rddEnabled bool) (string, string) {
	switch {
	case lin.Status == "closed" && lin.Authority == "burned":
		return "RDD ✓ burned", ansiGreen
	case lin.Status == "approved_pending_ack":
		return "RDD ! ack", ansiYellow
	case lin.Status == "consent_required":
		return "RDD ? consent", ansiYellow
	case lin.Status == "declined" || lin.Status == "abandoned":
		return "RDD ✗ " + lin.Status, ansiRed
	case lin.Status == "collecting_lenses" || lin.Status == "collecting_refuter" || lin.Status == "refuting":
		return "RDD … reviewing", ansiYellow
	case lin.Status == "blocked" || lin.Status == "correction_required" || lin.Status == "escalated" || len(lin.Blockers) > 0:
		return "RDD ✗ blocked", ansiRed
	case lin.Status == "" || lin.Status == "recovered":
		if rddEnabled {
			return "RDD on", ansiGreen
		}
		return "RDD off", ansiDim
	default:
		return "RDD " + sanitizeText(lin.Status), ansiDim
	}
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}

func colorize(text, code string, noColor bool) string {
	if noColor || code == "" {
		return text
	}
	return code + text + ansiReset
}

// SanitizeText strips ANSI/terminal escape sequences and ASCII/C1 control characters
// so untrusted workspace strings cannot inject terminal escapes.
func SanitizeText(s string) string {
	return sanitizeText(s)
}

// sanitizeText strips ANSI/terminal escape sequences and ASCII/C1 control characters
// so untrusted workspace strings (branch names, titles, profiles) cannot inject terminal escapes.
func sanitizeText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))

	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			i = skipEscapeSequence(s, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			i += size
			continue
		}
		b.WriteRune(r)
		i += size
	}
	return strings.TrimSpace(b.String())
}

func skipEscapeSequence(s string, start int) int {
	n := len(s)
	i := start + 1
	if i >= n {
		return i
	}
	switch s[i] {
	case '[': // CSI: ESC [ params intermediates final
		i++
		for i < n && s[i] >= 0x20 && s[i] <= 0x3f {
			i++
		}
		if i < n && s[i] >= 0x40 && s[i] <= 0x7e {
			i++
		}
		return i
	case ']': // OSC: ESC ] ... (BEL or ESC \)
		i++
		for i < n {
			if s[i] == '\x07' {
				return i + 1
			}
			if s[i] == '\x1b' && i+1 < n && s[i+1] == '\\' {
				return i + 2
			}
			i++
		}
		return i
	default:
		if s[i] >= 0x20 && s[i] <= 0x7e {
			return i + 1
		}
		return i
	}
}

func truncatePlain(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}

func truncateANSI(s string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	if visibleRuneCount(s) <= maxWidth {
		return s
	}
	if maxWidth == 1 {
		return "…"
	}

	limit := maxWidth - 1
	var b strings.Builder
	b.Grow(len(s))

	visible := 0
	anyStyleOpened := false
	styleOpen := false

	for i := 0; i < len(s); {
		if seqLen, isSGR := matchANSISGR(s[i:]); isSGR {
			if visible >= limit {
				break
			}
			seq := s[i : i+seqLen]
			b.WriteString(seq)
			if seq == ansiReset || seq == "\x1b[m" {
				styleOpen = false
			} else {
				styleOpen = true
				anyStyleOpened = true
			}
			i += seqLen
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if visible >= limit {
			break
		}
		b.WriteRune(r)
		visible++
		i += size
	}

	b.WriteString("…")
	if styleOpen || anyStyleOpened {
		b.WriteString(ansiReset)
	}
	return b.String()
}

func visibleRuneCount(s string) int {
	count := 0
	for i := 0; i < len(s); {
		if seqLen, isSGR := matchANSISGR(s[i:]); isSGR {
			i += seqLen
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		count++
		i += size
	}
	return count
}

func matchANSISGR(s string) (int, bool) {
	if len(s) < 3 || s[0] != '\x1b' || s[1] != '[' {
		return 0, false
	}
	i := 2
	for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == ';') {
		i++
	}
	if i < len(s) && s[i] == 'm' {
		return i + 1, true
	}
	return 0, false
}
