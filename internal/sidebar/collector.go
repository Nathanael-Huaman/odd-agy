package sidebar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Nathanael-Huaman/odd-agy/internal/config"
	"github.com/Nathanael-Huaman/odd-agy/internal/statusline"
)

const (
	maxCollectorReadBytes = 512 * 1024
	maxTaskReadBytes      = 2 * 1024 * 1024
	maxGitStdoutBytes     = 2 * 1024 * 1024
	maxDisplayedFiles     = 25
	maxRecentExternal     = 12
	recentExternalWindow  = 6 * time.Hour
	gitWaitDelay          = 500 * time.Millisecond
)

var gitCommandTimeout = 2 * time.Second

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit > 0 && c.buf.Len() < c.limit {
		rem := c.limit - c.buf.Len()
		if len(p) > rem {
			c.buf.Write(p[:rem])
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}

type rawODDConfig struct {
	DelegationMode string `json:"delegationMode"`
	RDDEnabled     bool   `json:"rddEnabled"`
}

type rawTodoFile struct {
	Tasks []struct {
		ID     int    `json:"id"`
		Title  string `json:"title"`
		Status string `json:"status"`
	} `json:"tasks"`
}

type rawLineageFile struct {
	Status     string            `json:"status"`
	Authority  string            `json:"authority"`
	Revision   int               `json:"revision"`
	Blockers   []json.RawMessage `json:"blockers"`
	Advisories []json.RawMessage `json:"advisories"`
	UpdatedAt  string            `json:"updatedAt"`
}

type rawExternalTask struct {
	TaskID          string   `json:"taskId"`
	Role            string   `json:"role"`
	Provider        string   `json:"provider"`
	Model           string   `json:"model"`
	Effort          string   `json:"effort"`
	Turns           int      `json:"turns"`
	Status          string   `json:"status"`
	CreatedAt       string   `json:"createdAt"`
	UpdatedAt       string   `json:"updatedAt"`
	AllowedSurfaces []string `json:"allowedSurfaces"`
	Error           string   `json:"error"`
	Usage           struct {
		TotalTokens int64 `json:"total_tokens"`
	} `json:"usage"`
}

type rawEngramConfig struct {
	ProjectName string `json:"project_name"`
}

// Collect gathers a read-only, sanitized, secret-free telemetry Snapshot for workspace.
// It never returns fatal errors and degrades cleanly on missing or corrupt files.
func Collect(workspace string, opts CollectOptions) Snapshot {
	now := time.Now().UTC()

	homeDir := strings.TrimSpace(opts.HomeDir)
	if homeDir == "" {
		if h, err := os.UserHomeDir(); err == nil {
			homeDir = h
		}
	}

	gitDir, gitRoot, branch, oddRoot := statusline.ResolveWorkspaceState(workspace)

	var workspaceRoot string
	switch {
	case oddRoot != "":
		workspaceRoot = oddRoot
	case gitRoot != "":
		workspaceRoot = gitRoot
	case strings.TrimSpace(workspace) != "":
		workspaceRoot = filepath.Clean(strings.TrimSpace(workspace))
	}

	var projectName string
	if workspaceRoot != "" {
		base := statusline.SanitizeText(filepath.Base(workspaceRoot))
		if base != "." && base != string(filepath.Separator) {
			projectName = base
		}
	}

	snap := Snapshot{
		WorkspaceRoot:  workspaceRoot,
		ProjectName:    projectName,
		Branch:         statusline.SanitizeText(branch),
		IsODDWorkspace: oddRoot != "",
		CollectedAt:    now,
		Agents: AgentsSection{
			State: "idle",
		},
	}

	var profCfg *config.ProfilesConfig
	if oddRoot != "" {
		if cfg, ok := readODDConfigFile(oddRoot); ok {
			snap.DelegationMode = statusline.SanitizeText(cfg.DelegationMode)
			snap.RDDEnabled = cfg.RDDEnabled
		}
		if profs, ok := readProfilesFile(oddRoot); ok {
			profCfg = &profs
			snap.ActiveProfile = statusline.SanitizeText(profs.ActiveProfile)
		}
	}

	live, hasLive := readLiveSessionForWorkspace(gitDir, oddRoot)
	explicitSession := statusline.SanitizeText(opts.SessionID)
	liveMatchesSession := hasLive && (explicitSession == "" || strings.EqualFold(statusline.SanitizeText(live.ConversationID), explicitSession))

	if liveMatchesSession {
		if st := statusline.SanitizeText(live.AgentState); st != "" {
			snap.Agents.State = st
		}
		if live.Model != nil {
			model := statusline.SanitizeText(live.Model.DisplayName)
			if model == "" {
				model = statusline.SanitizeText(live.Model.ID)
			}
			snap.Agents.Model = model
		}
		if len(live.Subagents) > 0 {
			snap.Agents.Native = make([]AgentEntry, 0, len(live.Subagents))
			for _, sa := range live.Subagents {
				snap.Agents.Native = append(snap.Agents.Native, AgentEntry{
					Name:   statusline.SanitizeText(sa.Name),
					Role:   statusline.SanitizeText(sa.Role),
					Model:  statusline.SanitizeText(sa.Model),
					Status: statusline.SanitizeText(sa.Status),
				})
			}
		}
	}
	snap.Agents.External = collectExternalTasks(gitDir, oddRoot, now)

	if opts.IncludeGitDiff {
		if gitRoot != "" {
			snap.Changes = collectGitChanges(gitRoot)
		} else {
			snap.Changes = ChangesSection{Clean: true}
		}
	}

	snap.Tasks = collectTasksSection(gitDir, oddRoot, snap.RDDEnabled)

	sessionID := explicitSession
	if sessionID == "" && hasLive {
		sessionID = statusline.SanitizeText(live.ConversationID)
	}

	var stats StatsSection
	if IsValidUUID(sessionID) {
		stats = buildTranscriptStatsSection(homeDir, sessionID, opts.TranscriptCache)
	} else {
		stats = StatsSection{SessionID: sessionID}
	}
	stats.Profile = snap.ActiveProfile

	if liveMatchesSession && live.ContextWindow != nil {
		stats.ContextUsedPct = extractContextUsedPct(live.ContextWindow)
	}

	if stats.Turns == 0 && liveMatchesSession {
		applyLiveStatsFallback(&stats, live, homeDir)
	}

	snap.Stats = stats
	snap.Integrations = collectIntegrations(workspaceRoot, oddRoot, profCfg)

	if opts.IncludeUsage {
		fetcher := opts.UsageFetcher
		if fetcher == nil {
			fetcher = DefaultFetchAgyUsage
		}
		usageCtx, cancel := context.WithTimeout(context.Background(), usageCommandTimeout)
		snap.Usage = fetcher(usageCtx)
		cancel()
	}

	return snap
}

func readODDConfigFile(oddRoot string) (rawODDConfig, bool) {
	data, err := readRegularBoundedFileUnder(oddRoot, maxCollectorReadBytes, ".agents", "odd", "config.json")
	if err != nil {
		return rawODDConfig{}, false
	}
	var cfg rawODDConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return rawODDConfig{}, false
	}
	return cfg, true
}

func readProfilesFile(oddRoot string) (config.ProfilesConfig, bool) {
	data, err := readRegularBoundedFileUnder(oddRoot, maxCollectorReadBytes, ".agents", "odd", "profiles.json")
	if err != nil {
		return config.ProfilesConfig{}, false
	}
	var profs config.ProfilesConfig
	if err := json.Unmarshal(data, &profs); err != nil {
		return config.ProfilesConfig{}, false
	}
	return profs, true
}

func readLiveSessionForWorkspace(gitDir, oddRoot string) (statusline.LiveSessionState, bool) {
	if strings.TrimSpace(gitDir) != "" {
		if st, ok := readLiveSessionUnder(gitDir, "odd-agy", "live-session.json"); ok {
			return st, true
		}
	}
	if strings.TrimSpace(oddRoot) != "" {
		if st, ok := readLiveSessionUnder(oddRoot, ".agents", "odd", ".state", "live-session.json"); ok {
			return st, true
		}
	}
	return statusline.LiveSessionState{}, false
}

func readLiveSessionUnder(baseDir string, relParts ...string) (statusline.LiveSessionState, bool) {
	data, err := readRegularBoundedFileUnder(baseDir, maxCollectorReadBytes, relParts...)
	if err != nil || len(data) == 0 {
		return statusline.LiveSessionState{}, false
	}
	var st statusline.LiveSessionState
	if err := json.Unmarshal(data, &st); err != nil {
		return statusline.LiveSessionState{}, false
	}
	return st, true
}

func collectExternalTasks(gitDir, oddRoot string, now time.Time) []ExternalTaskEntry {
	var dirs []string
	if d, ok := isRealDirChain(gitDir, "odd-agy", "tasks"); ok {
		dirs = append(dirs, d)
	}
	if d, ok := isRealDirChain(oddRoot, ".agents", "odd", ".state", "tasks"); ok {
		dirs = append(dirs, d)
	}

	if len(dirs) == 0 {
		return nil
	}
	tasksDir := dirs[0]

	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return nil
	}

	var running []ExternalTaskEntry
	var recent []ExternalTaskEntry

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		p := filepath.Join(tasksDir, entry.Name())
		data, err := readRegularBoundedFile(p, maxTaskReadBytes)
		if err != nil {
			continue
		}
		var raw rawExternalTask
		if err := json.Unmarshal(data, &raw); err != nil {
			continue
		}
		createdAt := parseExternalTaskTime(raw.CreatedAt)
		updatedAt := parseExternalTaskTime(raw.UpdatedAt)
		if updatedAt.IsZero() {
			if info, err := entry.Info(); err == nil {
				updatedAt = info.ModTime().UTC()
			}
		}

		status := statusline.SanitizeText(raw.Status)
		isRunning := strings.EqualFold(strings.TrimSpace(status), "running")
		var durationSec int
		if !isRunning && !createdAt.IsZero() && !updatedAt.IsZero() && updatedAt.After(createdAt) {
			durationSec = int(updatedAt.Sub(createdAt).Seconds())
			if durationSec < 0 {
				durationSec = 0
			}
		}

		turns := raw.Turns
		if turns < 0 {
			turns = 0
		}

		model := statusline.SanitizeText(raw.Model)
		effort := strings.ToLower(strings.TrimSpace(statusline.SanitizeText(raw.Effort)))
		if effort == "" {
			effort = inferModelEffort(model)
		}

		item := ExternalTaskEntry{
			TaskID:       statusline.SanitizeText(raw.TaskID),
			Role:         statusline.SanitizeText(raw.Role),
			Provider:     statusline.SanitizeText(raw.Provider),
			Model:        model,
			Effort:       effort,
			Turns:        turns,
			Status:       status,
			CreatedAt:    createdAt,
			UpdatedAt:    updatedAt,
			DurationSec:  durationSec,
			TotalTokens:  clampNonNeg(raw.Usage.TotalTokens),
			SurfaceCount: len(raw.AllowedSurfaces),
			Error:        sanitizeExternalTaskError(raw.Error),
		}
		if item.TaskID == "" {
			item.TaskID = statusline.SanitizeText(strings.TrimSuffix(entry.Name(), ".json"))
		}

		if isRunning {
			running = append(running, item)
		} else if !updatedAt.IsZero() && now.Sub(updatedAt) <= recentExternalWindow {
			recent = append(recent, item)
		}
	}

	sortTasks := func(s []ExternalTaskEntry) {
		sort.Slice(s, func(i, j int) bool {
			if !s[i].UpdatedAt.Equal(s[j].UpdatedAt) {
				return s[i].UpdatedAt.After(s[j].UpdatedAt)
			}
			return s[i].TaskID < s[j].TaskID
		})
	}
	sortTasks(running)
	sortTasks(recent)

	if len(recent) > maxRecentExternal {
		recent = recent[:maxRecentExternal]
	}

	out := make([]ExternalTaskEntry, 0, len(running)+len(recent))
	out = append(out, running...)
	out = append(out, recent...)
	return out
}

func inferModelEffort(model string) string {
	_, effort := stripModelEffortSuffix(statusline.SanitizeText(model))
	return effort
}

func parseExternalTaskTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return parsed.UTC()
	}
	if parsed, err := time.Parse(time.RFC3339, s); err == nil {
		return parsed.UTC()
	}
	return time.Time{}
}

func sanitizeExternalTaskError(raw string) string {
	cleaned := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(raw)
	if strings.TrimSpace(statusline.SanitizeText(cleaned)) == "" {
		return ""
	}
	return sanitizeUsageErrorText(raw)
}

func collectGitChanges(gitRoot string) ChangesSection {
	ctx, cancel := context.WithTimeout(context.Background(), gitCommandTimeout)
	defer cancel()

	statusOut, err := runBoundedGit(ctx, gitRoot, "status", "--porcelain=v1", "-z")
	if err != nil {
		msg := "git status unavailable"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			msg = "git status timed out"
		}
		return ChangesSection{Clean: false, Error: msg}
	}

	type rawStatusItem struct {
		status string
		path   string
	}
	var items []rawStatusItem
	parts := bytes.Split(statusOut, []byte{0})
	for i := 0; i < len(parts); i++ {
		rec := parts[i]
		if len(rec) < 4 {
			continue
		}
		x, y := rec[0], rec[1]
		path := filepath.ToSlash(string(rec[3:]))
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			// In porcelain -z, rename/copy records are followed by an extra NUL-terminated orig_path.
			i++
		}
		st := normalizePorcelainStatus(x, y)
		items = append(items, rawStatusItem{status: st, path: path})
	}

	if len(items) == 0 {
		return ChangesSection{Clean: true}
	}

	type lineCounts struct {
		added   int
		deleted int
	}
	numstat := make(map[string]lineCounts)
	addNumstat := func(args ...string) {
		out, err := runBoundedGit(ctx, gitRoot, args...)
		if err != nil || len(out) == 0 {
			return
		}
		fields := bytes.Split(out, []byte{0})
		for i := 0; i < len(fields); i++ {
			rec := fields[i]
			if len(rec) == 0 {
				continue
			}
			t1 := bytes.IndexByte(rec, '\t')
			if t1 < 0 {
				continue
			}
			t2 := bytes.IndexByte(rec[t1+1:], '\t')
			if t2 < 0 {
				continue
			}
			t2 += t1 + 1
			addedStr := string(rec[:t1])
			delStr := string(rec[t1+1 : t2])
			path := string(rec[t2+1:])
			if path == "" {
				// Rename/copy under -z emits: added\tdel\t\0old\0new\0
				if i+2 < len(fields) {
					path = string(fields[i+2])
					i += 2
				}
			}
			if path == "" {
				continue
			}
			added, _ := strconv.Atoi(addedStr)
			deleted, _ := strconv.Atoi(delStr)
			key := filepath.ToSlash(path)
			cur := numstat[key]
			cur.added += added
			cur.deleted += deleted
			numstat[key] = cur
		}
	}

	addNumstat("diff", "--numstat", "-z")
	addNumstat("diff", "--cached", "--numstat", "-z")

	var (
		totalAdded   int
		totalDeleted int
		displayed    = make([]FileChange, 0, min(len(items), maxDisplayedFiles))
	)
	for idx, it := range items {
		counts := numstat[it.path]
		totalAdded += counts.added
		totalDeleted += counts.deleted
		if idx < maxDisplayedFiles {
			displayed = append(displayed, FileChange{
				Status:  statusline.SanitizeText(it.status),
				Path:    statusline.SanitizeText(it.path),
				Added:   counts.added,
				Deleted: counts.deleted,
			})
		}
	}

	return ChangesSection{
		Clean:        false,
		Files:        displayed,
		TotalFiles:   len(items),
		TotalAdded:   totalAdded,
		TotalDeleted: totalDeleted,
	}
}

func normalizePorcelainStatus(x, y byte) string {
	if x == '?' && y == '?' {
		return "?"
	}
	if y != ' ' && y != '?' {
		return string(y)
	}
	if x != ' ' {
		return string(x)
	}
	return "M"
}

func runBoundedGit(ctx context.Context, gitRoot string, args ...string) ([]byte, error) {
	cmdArgs := append([]string{"--no-optional-locks", "-C", gitRoot}, args...)
	cmd := exec.CommandContext(ctx, "git", cmdArgs...)
	cmd.WaitDelay = gitWaitDelay
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	out := &cappedBuffer{limit: maxGitStdoutBytes}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}

func collectTasksSection(gitDir, oddRoot string, rddEnabled bool) TasksSection {
	var sec TasksSection

	// 1. Todo store
	var todoData []byte
	var todoErr error
	if gitDir != "" {
		todoData, todoErr = readRegularBoundedFileUnder(gitDir, maxCollectorReadBytes, "odd-agy", "todo.json")
	}
	if (gitDir == "" || todoErr != nil) && oddRoot != "" {
		todoData, todoErr = readRegularBoundedFileUnder(oddRoot, maxCollectorReadBytes, ".agents", "odd", ".state", "todo.json")
	}
	if todoErr == nil && len(todoData) > 0 {
		var st rawTodoFile
		if err := json.Unmarshal(todoData, &st); err == nil {
			for _, t := range st.Tasks {
				if t.Status == "dropped" {
					continue
				}
				sec.Total++
				sec.Items = append(sec.Items, TaskEntry{
					ID:     t.ID,
					Title:  statusline.SanitizeText(t.Title),
					Status: statusline.SanitizeText(t.Status),
				})
				switch t.Status {
				case "done":
					sec.Done++
				case "blocked":
					sec.Blocked++
				case "in_progress":
					if sec.ActiveTitle == "" {
						sec.ActiveTitle = statusline.SanitizeText(t.Title)
					}
				}
			}
		}
	}

	// 2. Latest RDD lineage
	if lineagesDir, ok := isRealDirChain(gitDir, "odd-agy", "rdd", "lineages"); ok {
		if entries, err := os.ReadDir(lineagesDir); err == nil {
			var (
				found       bool
				best        rawLineageFile
				bestPrimary time.Time
				bestMod     time.Time
				bestName    string
			)
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
					continue
				}
				p := filepath.Join(lineagesDir, entry.Name())
				data, err := readRegularBoundedFile(p, maxCollectorReadBytes)
				if err != nil {
					continue
				}
				var lin rawLineageFile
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
				sec.RDDStatus = statusline.SanitizeText(best.Status)
				sec.RDDAuthority = statusline.SanitizeText(best.Authority)
				sec.RDDRevision = best.Revision
				sec.RDDBlockers = len(best.Blockers)
				sec.RDDAdvisories = len(best.Advisories)
				sec.RDDLabel = mapRDDLabel(best, rddEnabled)
				return sec
			}
		}
	}

	if rddEnabled {
		sec.RDDLabel = "RDD on"
	} else {
		sec.RDDLabel = "RDD off"
	}
	return sec
}

func mapRDDLabel(lin rawLineageFile, rddEnabled bool) string {
	switch {
	case lin.Status == "closed" && lin.Authority == "burned":
		return "RDD ✓ burned"
	case lin.Status == "approved_pending_ack":
		return "RDD ! ack"
	case lin.Status == "consent_required":
		return "RDD ? consent"
	case lin.Status == "declined" || lin.Status == "abandoned":
		return "RDD ✗ " + statusline.SanitizeText(lin.Status)
	case lin.Status == "collecting_lenses" || lin.Status == "collecting_refuter" || lin.Status == "refuting":
		return "RDD … reviewing"
	case lin.Status == "blocked" || lin.Status == "correction_required" || lin.Status == "escalated" || len(lin.Blockers) > 0:
		return "RDD ✗ blocked"
	case lin.Status == "" || lin.Status == "recovered":
		if rddEnabled {
			return "RDD on"
		}
		return "RDD off"
	default:
		return "RDD " + statusline.SanitizeText(lin.Status)
	}
}

func extractContextUsedPct(cw *statusline.ContextWindowInfo) *float64 {
	if cw == nil {
		return nil
	}
	if cw.UsedPercentage != nil && !math.IsNaN(*cw.UsedPercentage) && !math.IsInf(*cw.UsedPercentage, 0) {
		if *cw.UsedPercentage <= 0 && cw.ContextWindowSize <= 0 && cw.TotalInputTokens <= 0 && cw.TotalOutputTokens <= 0 && cw.CurrentUsage == nil {
			return nil
		}
		v := math.Max(0, math.Min(100, *cw.UsedPercentage))
		return &v
	}
	if cw.ContextWindowSize > 0 {
		var used int64
		if cw.CurrentUsage != nil {
			used = clampNonNeg(cw.CurrentUsage.InputTokens) +
				clampNonNeg(cw.CurrentUsage.CacheCreationInputTokens) +
				clampNonNeg(cw.CurrentUsage.CacheReadInputTokens)
		} else {
			used = clampNonNeg(cw.TotalInputTokens) + clampNonNeg(cw.TotalOutputTokens)
		}
		v := math.Max(0, math.Min(100, float64(used)/float64(cw.ContextWindowSize)*100.0))
		return &v
	}
	return nil
}

func applyLiveStatsFallback(stats *StatsSection, live statusline.LiveSessionState, homeDir string) {
	if cw := live.ContextWindow; cw != nil {
		totalIn := clampNonNeg(cw.TotalInputTokens)
		totalOut := clampNonNeg(cw.TotalOutputTokens)
		if totalIn > 0 || totalOut > 0 {
			stats.NewInputTokens = totalIn
			stats.OutputTokens = totalOut
		} else if cw.CurrentUsage != nil {
			stats.NewInputTokens = clampNonNeg(cw.CurrentUsage.InputTokens) + clampNonNeg(cw.CurrentUsage.CacheCreationInputTokens)
			stats.CacheReadTokens = clampNonNeg(cw.CurrentUsage.CacheReadInputTokens)
			stats.OutputTokens = clampNonNeg(cw.CurrentUsage.OutputTokens)
		}
		if sumIn := stats.NewInputTokens + stats.CacheReadTokens; sumIn > 0 {
			stats.CacheHitPct = float64(stats.CacheReadTokens) / float64(sumIn) * 100.0
		}
	}

	p := statusline.Payload{
		Model:         live.Model,
		ContextWindow: live.ContextWindow,
		Cost:          live.Cost,
	}
	if usd, est, ok := statusline.EstimateCostUSD(p, homeDir); ok {
		stats.TotalCostUSD = usd
		stats.CostEstimated = est
	}
}

func collectIntegrations(workspaceRoot, oddRoot string, profCfg *config.ProfilesConfig) IntegrationsSection {
	var items []IntegrationStatus
	base := oddRoot
	if base == "" {
		base = workspaceRoot
	}

	// 1. Engram
	items = append(items, checkEngramIntegration(base))

	// 2. odd-agy MCP
	items = append(items, checkODDMCPIntegration(base))

	// 3. Active external provider(s) from profiles.json (never reads secrets.json or prints key values!)
	if profCfg != nil {
		items = append(items, checkExternalProviders(*profCfg)...)
	}

	return IntegrationsSection{Items: items}
}

func checkEngramIntegration(base string) IntegrationStatus {
	var projectName string
	hasProjectConfig := false
	if base != "" {
		if data, err := readRegularBoundedFileUnder(base, maxCollectorReadBytes, ".engram", "config.json"); err == nil {
			hasProjectConfig = true
			var cfg rawEngramConfig
			if json.Unmarshal(data, &cfg) == nil {
				projectName = statusline.SanitizeText(cfg.ProjectName)
			}
		}
	}

	_, err := exec.LookPath("engram")
	binFound := err == nil

	switch {
	case binFound && hasProjectConfig && projectName != "":
		return IntegrationStatus{
			Name:   "engram",
			Detail: "project: " + projectName,
			Ready:  true,
			Kind:   "memory",
		}
	case binFound && hasProjectConfig:
		return IntegrationStatus{
			Name:   "engram",
			Detail: "configured",
			Ready:  true,
			Kind:   "memory",
		}
	case !binFound && hasProjectConfig:
		detail := "binary missing"
		if projectName != "" {
			detail = fmt.Sprintf("project: %s (binary missing)", projectName)
		}
		return IntegrationStatus{
			Name:   "engram",
			Detail: detail,
			Ready:  false,
			Kind:   "memory",
		}
	case binFound:
		return IntegrationStatus{
			Name:   "engram",
			Detail: "no .engram/config.json",
			Ready:  false,
			Kind:   "memory",
		}
	default:
		return IntegrationStatus{
			Name:   "engram",
			Detail: "not configured",
			Ready:  false,
			Kind:   "memory",
		}
	}
}

func checkODDMCPIntegration(base string) IntegrationStatus {
	if base == "" {
		return IntegrationStatus{
			Name:   "odd-agy MCP",
			Detail: "missing",
			Ready:  false,
			Kind:   "mcp",
		}
	}
	data, err := readRegularBoundedFileUnder(base, maxCollectorReadBytes, ".agents", "mcp_config.json")
	if err != nil {
		return IntegrationStatus{
			Name:   "odd-agy MCP",
			Detail: "missing",
			Ready:  false,
			Kind:   "mcp",
		}
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return IntegrationStatus{
			Name:   "odd-agy MCP",
			Detail: "invalid json",
			Ready:  false,
			Kind:   "mcp",
		}
	}
	servers, ok := doc["mcpServers"].(map[string]any)
	if !ok {
		return IntegrationStatus{
			Name:   "odd-agy MCP",
			Detail: "not configured",
			Ready:  false,
			Kind:   "mcp",
		}
	}
	entry, ok := servers["odd-agy"].(map[string]any)
	if !ok {
		return IntegrationStatus{
			Name:   "odd-agy MCP",
			Detail: "not configured",
			Ready:  false,
			Kind:   "mcp",
		}
	}
	if disabled, ok := entry["disabled"].(bool); ok && disabled {
		return IntegrationStatus{
			Name:   "odd-agy MCP",
			Detail: "disabled",
			Ready:  false,
			Kind:   "mcp",
		}
	}
	cmd, _ := entry["command"].(string)
	if strings.TrimSpace(cmd) == "" {
		return IntegrationStatus{
			Name:   "odd-agy MCP",
			Detail: "missing command",
			Ready:  false,
			Kind:   "mcp",
		}
	}
	return IntegrationStatus{
		Name:   "odd-agy MCP",
		Detail: "configured",
		Ready:  true,
		Kind:   "mcp",
	}
}

func checkExternalProviders(profCfg config.ProfilesConfig) []IntegrationStatus {
	active, ok := profCfg.Profiles[profCfg.ActiveProfile]
	if !ok {
		return nil
	}
	used := make(map[string]struct{})
	for _, route := range active.Roles {
		if route.Runtime == config.RuntimeExternalMCP && strings.TrimSpace(route.Provider) != "" {
			used[route.Provider] = struct{}{}
		}
	}
	if len(used) == 0 {
		return nil
	}
	names := make([]string, 0, len(used))
	for name := range used {
		names = append(names, name)
	}
	sort.Strings(names)

	items := make([]IntegrationStatus, 0, len(names))
	for _, name := range names {
		cleanName := statusline.SanitizeText(name)
		prov, exists := profCfg.Providers[name]
		if !exists {
			items = append(items, IntegrationStatus{
				Name:   cleanName,
				Detail: "unknown provider",
				Ready:  false,
				Kind:   "provider",
			})
			continue
		}

		// Only check os.LookupEnv presence, never read secrets.json or retain/print key values.
		keyEnv := strings.TrimSpace(prov.APIKeyEnv)
		hasKey := false
		if keyEnv != "" {
			if val, present := os.LookupEnv(keyEnv); present && strings.TrimSpace(val) != "" {
				hasKey = true
			}
		}

		effectiveBaseURL := strings.TrimSpace(prov.BaseURL)
		if baseEnv := strings.TrimSpace(prov.BaseURLEnv); baseEnv != "" {
			if val, present := os.LookupEnv(baseEnv); present {
				if trimmed := strings.TrimSpace(val); trimmed != "" {
					effectiveBaseURL = trimmed
				}
			}
		}

		isLoopback := false
		if u, err := url.Parse(effectiveBaseURL); err == nil {
			h := u.Hostname()
			if strings.EqualFold(h, "localhost") {
				isLoopback = true
			} else if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
				isLoopback = true
			}
		}

		switch {
		case hasKey:
			items = append(items, IntegrationStatus{
				Name:   cleanName,
				Detail: statusline.SanitizeText(keyEnv) + " set",
				Ready:  true,
				Kind:   "provider",
			})
		case isLoopback && prov.AllowLoopbackWithoutKey:
			items = append(items, IntegrationStatus{
				Name:   cleanName,
				Detail: "loopback ready",
				Ready:  true,
				Kind:   "provider",
			})
		default:
			label := "API key unset"
			if keyEnv != "" {
				label = statusline.SanitizeText(keyEnv) + " unset"
			}
			items = append(items, IntegrationStatus{
				Name:   cleanName,
				Detail: label,
				Ready:  false,
				Kind:   "provider",
			})
		}
	}
	return items
}

func readRegularBoundedFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}

// isRealDirChain resolves baseDir plus relDirs to a path, rejecting the chain
// if baseDir itself or any intermediate component is missing, not a directory,
// or a symlink. Symlinks *above* baseDir are intentionally not inspected: only
// the components from baseDir downward must be real directories.
func isRealDirChain(baseDir string, relDirs ...string) (string, bool) {
	cur := filepath.Clean(strings.TrimSpace(baseDir))
	if cur == "" || cur == "." {
		return "", false
	}
	if info, err := os.Lstat(cur); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", false
	}
	for _, part := range relDirs {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", false
		}
	}
	return cur, true
}

// readRegularBoundedFileUnder reads a bounded regular file whose parent
// directory chain below baseDir contains no symlinks.
func readRegularBoundedFileUnder(baseDir string, limit int64, relParts ...string) ([]byte, error) {
	if len(relParts) == 0 {
		return nil, os.ErrInvalid
	}
	dir, ok := isRealDirChain(baseDir, relParts[:len(relParts)-1]...)
	if !ok {
		return nil, os.ErrInvalid
	}
	return readRegularBoundedFile(filepath.Join(dir, relParts[len(relParts)-1]), limit)
}
