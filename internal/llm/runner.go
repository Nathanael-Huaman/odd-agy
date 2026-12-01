package llm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Nathanael-Huaman/odd-agy/internal/assets"
	"github.com/Nathanael-Huaman/odd-agy/internal/config"
	"github.com/Nathanael-Huaman/odd-agy/internal/rdd"
)

const (
	TaskStatusRunning        = "running"
	TaskStatusCompleted      = "completed"
	TaskStatusFailed         = "failed"
	TaskStatusFallbackNative = "fallback_to_native"
	TaskStatusMaxTurns       = "max_turns"

	defaultMaxTurns        = 20
	defaultTaskTimeout     = 5 * time.Minute
	defaultTaskMaxDuration = 30 * time.Minute
	defaultShellTimeout    = 60 * time.Second
	maxToolOutputBytes     = 64 * 1024
	maxReadFileBytes       = 128 * 1024
	maxGrepMatches         = 100
	maxGlobMatches         = 200
	maxDirEntries          = 200
)

// AttemptInfo records one provider attempt during fallback resolution.
type AttemptInfo struct {
	Runtime  string `json:"runtime"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Skipped  bool   `json:"skipped,omitempty"`
	Error    string `json:"error,omitempty"`
}

// TaskRecord persists full external task state (including reasoning_content) on disk.
type TaskRecord struct {
	TaskID             string          `json:"taskId"`
	Role               string          `json:"role"`
	Provider           string          `json:"provider,omitempty"`
	Model              string          `json:"model,omitempty"`
	Effort             string          `json:"effort,omitempty"`
	Compatibility      string          `json:"compatibility,omitempty"`
	AllowedSurfaces    []string        `json:"allowedSurfaces,omitempty"`
	LineageID          string          `json:"lineageId,omitempty"`
	SubmittedToLineage bool            `json:"submittedToLineage,omitempty"`
	Messages           []Message       `json:"messages"`
	Turns              int             `json:"turns"`
	Usage              Usage           `json:"usage"`
	Status             string          `json:"status"`
	FinalResponse      string          `json:"finalResponse,omitempty"`
	NativeFallback     *NativeFallback `json:"nativeFallback,omitempty"`
	NextAction         string          `json:"nextAction,omitempty"`
	Attempts           []AttemptInfo   `json:"attempts,omitempty"`
	Error              string          `json:"error,omitempty"`
	// Review file-read telemetry (review roles only; omitted for other roles).
	ReviewFileReadsUsed     int    `json:"reviewFileReadsUsed,omitempty"`
	ReviewFileReadsLimit    int    `json:"reviewFileReadsLimit,omitempty"`
	ReviewFileReadBudgetHit bool   `json:"reviewFileReadBudgetHit,omitempty"`
	CreatedAt               string `json:"createdAt"`
	UpdatedAt               string `json:"updatedAt"`
}

// RunRequest starts a new bounded external agentic task.
type RunRequest struct {
	Role      string `json:"role"`
	Task      string `json:"task"`
	LineageID string `json:"lineageId,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model,omitempty"`
	MaxTurns  int    `json:"maxTurns,omitempty"`
	MaxTokens int    `json:"maxTokens,omitempty"`
	// Timeout, when > 0, enforces a hard wall-clock deadline on the task.
	// When <= 0, the runner uses RunnerConfig.DefaultTimeout as an
	// activity-refreshed idle timeout bounded by RunnerConfig.MaxTaskDuration.
	Timeout         time.Duration `json:"timeout,omitempty"`
	AllowedSurfaces []string      `json:"allowedSurfaces,omitempty"`
	// MaxReviewFileReads is a temporary per-call override for the read_review_file
	// budget of review roles. It never mutates the Runner default; values above
	// MaxTemporaryReviewFileReads are clamped, <= 0 falls back to the runner default.
	MaxReviewFileReads int `json:"maxReviewFileReads,omitempty"`
}

// ContinueRequest resumes a persisted task with a follow-up prompt.
type ContinueRequest struct {
	TaskID          string   `json:"taskId"`
	Prompt          string   `json:"prompt"`
	AllowedSurfaces []string `json:"allowedSurfaces,omitempty"`
	MaxTurns        int      `json:"maxTurns,omitempty"`
	// MaxReviewFileReads is a temporary per-call override for the read_review_file
	// budget of review roles (see RunRequest.MaxReviewFileReads).
	MaxReviewFileReads int `json:"maxReviewFileReads,omitempty"`
}

// ProviderSummary exposes provider config & env key presence without revealing secrets.
type ProviderSummary struct {
	Name          string `json:"name"`
	BaseURL       string `json:"baseUrl"`
	BaseURLEnv    string `json:"baseUrlEnv,omitempty"`
	APIKeyEnv     string `json:"apiKeyEnv,omitempty"`
	APIKeyPresent bool   `json:"apiKeyPresent"`
	KeySource     string `json:"keySource"`
	IsLoopback    bool   `json:"isLoopback"`
	Compatibility string `json:"compatibility"`
	DefaultModel  string `json:"defaultModel"`
	FastModel     string `json:"fastModel,omitempty"`
}

// ProfilesSummary is the redacted profile overview returned by odd_external_profiles.
type ProfilesSummary struct {
	ActiveProfile string                          `json:"activeProfile"`
	Providers     map[string]ProviderSummary      `json:"providers"`
	Profiles      map[string]config.ProfileConfig `json:"profiles"`
}

// ReviewHost bridges external review-* agents to the frozen-snapshot RDD engine.
type ReviewHost interface {
	Scope(lineageID string, cursor int) (any, error)
	Submit(lineageID, role string, findings []rdd.Finding, verdicts []rdd.RefuterVerdict) (any, error)
}

// ReviewBlockerHost optionally exposes pending blockers for review-refuter without
// breaking existing ReviewHost implementations.
type ReviewBlockerHost interface {
	Blockers(lineageID string) (any, error)
}

// ReviewDiffScopeHost optionally supports diff-first scope pagination ("diff" vs "full").
type ReviewDiffScopeHost interface {
	ScopeWithMode(lineageID string, cursor int, mode string) (any, error)
}

// ReviewFileRangeHost optionally exposes bounded line-range reads from the frozen snapshot.
type ReviewFileRangeHost interface {
	ReadFileRange(lineageID, path string, startLine, endLine int) (any, error)
}

// defaultMaxReviewFileReads is the hard cap on read_review_file calls per review
// attempt (configurable via RunnerConfig.MaxReviewFileReads). Live RDD runs proved
// that soft prompt guidance alone lets external lenses loop on file reads until
// maxTurns without ever submitting, so the budget is enforced by the executor.
const defaultMaxReviewFileReads = 6

const (
	// MaxTemporaryReviewFileReads is the hard safety ceiling for a per-call
	// temporary MaxReviewFileReads override (RunRequest/ContinueRequest). Larger
	// override values are clamped to this ceiling so a single oversized diff can
	// widen the read budget without letting a caller disable it entirely.
	MaxTemporaryReviewFileReads = 24
	// MaxTemporaryTurns is the hard safety ceiling for a per-call temporary
	// maxTurns override shared by the MCP orchestration layer.
	MaxTemporaryTurns = 40
	// DefaultMaxReviewFileReads exposes the package default read_review_file cap
	// so other packages can advertise the same number without duplicating it.
	DefaultMaxReviewFileReads = defaultMaxReviewFileReads
)

// reviewScopeTracker tracks frozen-snapshot coverage for one review attempt so the
// runner can refuse a submission while pages remain unread.
type reviewScopeTracker struct {
	readCount   int
	coveredUpTo int
	fullyRead   bool

	// fileReadCount counts successful read_review_file calls in this attempt; it is
	// hydrated from persisted tool messages on resume so the budget cannot be bypassed.
	fileReadCount int
	// maxFileReads is the effective per-attempt read_review_file cap.
	maxFileReads int
	// blockersRead records that review-refuter fetched the pending blockers.
	blockersRead bool
	// submitOnly marks the closing phase where only submit_review_findings is allowed.
	submitOnly bool
}

// fileReadLimit resolves the effective per-attempt read_review_file budget.
func (t *reviewScopeTracker) fileReadLimit() int {
	if t == nil {
		return defaultMaxReviewFileReads
	}
	if t.maxFileReads > 0 {
		return t.maxFileReads
	}
	return defaultMaxReviewFileReads
}

// remainingFileReads returns how many read_review_file calls are still allowed.
func (t *reviewScopeTracker) remainingFileReads() int {
	if t == nil {
		return 0
	}
	if remaining := t.fileReadLimit() - t.fileReadCount; remaining > 0 {
		return remaining
	}
	return 0
}

// fileReadBudgetExhausted reports whether the read_review_file budget is used up.
func (t *reviewScopeTracker) fileReadBudgetExhausted() bool {
	return t.remainingFileReads() == 0
}

// isSuccessfulToolObject reports whether a persisted tool payload is a well-formed
// JSON object without a top-level "error" key.
func isSuccessfulToolObject(content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return false
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return false
	}
	if probe == nil {
		return false
	}
	_, isErr := probe["error"]
	return !isErr
}

// augmentReviewFileReadResult merges the read-budget metadata into a successful
// read_review_file payload while preserving every host-provided field untouched.
func augmentReviewFileReadResult(res any, tracker *reviewScopeTracker) any {
	if tracker == nil {
		return res
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return res
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return res
	}
	remaining := tracker.remainingFileReads()
	obj["fileReadsUsed"] = tracker.fileReadCount
	obj["maxFileReads"] = tracker.fileReadLimit()
	obj["remainingFileReads"] = remaining
	if remaining == 0 {
		obj["note"] = "read_review_file budget exhausted; call submit_review_findings immediately."
	}
	return obj
}

// toolsNamed filters tools down to the named allow-list, preserving source order.
func toolsNamed(tools []ToolDefinition, keep ...string) []ToolDefinition {
	want := make(map[string]struct{}, len(keep))
	for _, k := range keep {
		want[k] = struct{}{}
	}
	out := make([]ToolDefinition, 0, len(keep))
	for _, td := range tools {
		if _, ok := want[td.Function.Name]; ok {
			out = append(out, td)
		}
	}
	return out
}

// reviewClosingRunway is how many turns before maxTurns the submit-only closing
// phase begins. Small unit tests (maxTurns <= 5) keep normal turns before the final
// turn, while real 20-turn reviews reserve two closing turns to submit.
func reviewClosingRunway(maxTurns int) int {
	if maxTurns >= 6 {
		return 2
	}
	return 1
}

const (
	submitOnlyNudgeContent = "Review read budget is complete: only submit_review_findings is available now. Call submit_review_findings immediately with your verified findings (or an empty findings array if you found none)."
	submitOnlyPhaseErr     = "Review is in submit-only closing phase; call submit_review_findings now with your verified findings."
	plainTextSubmitNudge   = "Plain-text responses are not recorded in the RDD lineage. You must call the submit_review_findings tool now with your findings (or empty findings array if none)."
)

// shouldEnterSubmitOnly decides whether this turn must be restricted strictly to
// submit_review_findings for a review attempt.
func (r *Runner) shouldEnterSubmitOnly(role string, tracker *reviewScopeTracker, turn, maxTurns int) bool {
	if tracker == nil || !isReviewRole(role) || r == nil || r.reviewHost == nil {
		return false
	}
	if !tracker.fullyRead {
		return false
	}
	if strings.TrimSpace(role) == "review-refuter" {
		if _, hasBlockers := r.reviewHost.(ReviewBlockerHost); hasBlockers && !tracker.blockersRead && maxTurns-turn > 1 {
			// The refuter has not fetched the pending blockers yet, so keep the
			// full tool set (blockers + scope + range reads) for now.
			return false
		}
	}
	return tracker.fileReadBudgetExhausted() || maxTurns-turn <= reviewClosingRunway(maxTurns)
}

// scopePageMeta is the generic-JSON fallback shape used when a ReviewHost returns a
// page type other than rdd.ScopePage.
type scopePageMeta struct {
	TotalFiles int         `json:"totalFiles"`
	Cursor     int         `json:"cursor"`
	NextCursor int         `json:"nextCursor"`
	HasMore    bool        `json:"hasMore"`
	Files      []scopeFile `json:"files"`
}

type scopeFile struct {
	Path    string `json:"path"`
	Content string `json:"content,omitempty"`
}

// hydrateFromMessages replays previously persisted read_review_scope tool
// responses (e.g. from a StartContinue resume) into the tracker so an
// interrupted task is not forced to re-read pages it already consumed.
func (t *reviewScopeTracker) hydrateFromMessages(msgs []Message) {
	if t == nil {
		return
	}
	for _, m := range msgs {
		if m.Role != "tool" {
			continue
		}
		// S12: replay the read_review_file / read_review_blockers usage counters so a
		// resumed StartContinue attempt cannot bypass the hard read budget.
		if m.Name == "read_review_file" {
			if isSuccessfulToolObject(m.Content) {
				t.fileReadCount++
			}
			continue
		}
		if m.Name == "read_review_blockers" {
			if isSuccessfulToolObject(m.Content) {
				t.blockersRead = true
			}
			continue
		}
		if m.Name != "read_review_scope" {
			continue
		}
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		// Error payloads ({"error": ...}) and non-scope payloads must never count
		// as coverage, so require a well-formed page with totalFiles metadata.
		var probe map[string]json.RawMessage
		if err := json.Unmarshal([]byte(content), &probe); err != nil {
			continue
		}
		if _, isErr := probe["error"]; isErr {
			continue
		}
		if _, hasTotal := probe["totalFiles"]; !hasTotal {
			continue
		}
		var meta scopePageMeta
		if err := json.Unmarshal([]byte(content), &meta); err != nil {
			continue
		}
		t.observe(meta)
	}
}

// observe records progress through the frozen snapshot pages.
func (t *reviewScopeTracker) observe(page any) {
	if t == nil {
		return
	}
	meta, ok := scopePageOf(page)
	if !ok {
		return
	}
	t.readCount++
	if meta.TotalFiles == 0 {
		t.fullyRead = true
		return
	}
	end := meta.Cursor + len(meta.Files)
	if meta.Cursor <= t.coveredUpTo && end > t.coveredUpTo {
		t.coveredUpTo = end
	}
	if !meta.HasMore && t.coveredUpTo >= meta.TotalFiles {
		t.fullyRead = true
	}
}

// scopePageOf coerces a ReviewHost scope result into scopePageMeta.
func scopePageOf(page any) (scopePageMeta, bool) {
	switch p := page.(type) {
	case rdd.ScopePage:
		meta := scopePageMeta{TotalFiles: p.TotalFiles, Cursor: p.Cursor, NextCursor: p.NextCursor, HasMore: p.HasMore}
		meta.Files = make([]scopeFile, 0, len(p.Files))
		for _, f := range p.Files {
			meta.Files = append(meta.Files, scopeFile{Path: f.Path, Content: f.Content})
		}
		return meta, true
	case *rdd.ScopePage:
		if p == nil {
			return scopePageMeta{}, false
		}
		return scopePageOf(*p)
	default:
		raw, err := json.Marshal(page)
		if err != nil {
			return scopePageMeta{}, false
		}
		var meta scopePageMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			return scopePageMeta{}, false
		}
		if meta.TotalFiles == 0 && len(meta.Files) == 0 && !meta.HasMore && meta.Cursor == 0 {
			// Nothing scope-shaped in the payload.
			if _, isObj := page.(map[string]any); !isObj {
				return scopePageMeta{}, false
			}
		}
		return meta, true
	}
}

// numberScopePageContent returns a copy of the scope page whose file Contents carry
// 1-based line numbers, without duplicating the raw payload or mutating the snapshot.
func numberScopePageContent(page any) any {
	switch p := page.(type) {
	case rdd.ScopePage:
		return numberRDDScopePage(p)
	case *rdd.ScopePage:
		if p == nil {
			return page
		}
		return numberRDDScopePage(*p)
	default:
		return page
	}
}

func numberRDDScopePage(p rdd.ScopePage) rdd.ScopePage {
	out := p
	// Copy the file slice so the host's manifest-backed slice is never mutated.
	out.Files = append([]rdd.FrozenFile(nil), p.Files...)
	for i := range out.Files {
		out.Files[i].Content = numberLines(out.Files[i].Content)
	}
	return out
}

// numberLines prefixes each line with its 1-based index, leaving the redaction
// placeholder and empty content untouched.
func numberLines(content string) string {
	if content == "" || content == "[REDACTED SENSITIVE FILE CONTENT]" {
		return content
	}
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	var b strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&b, "%d: %s", i+1, line)
		if i < len(lines)-1 {
			b.WriteString("\n")
		}
	}
	return b.String()
}

// RunnerConfig configures a sandboxed external agentic Runner.
type RunnerConfig struct {
	RepoRoot        string
	Client          *Client
	LookupEnv       func(string) (string, bool)
	ReviewHost      ReviewHost
	DefaultMaxTurns int
	// MaxReviewFileReads caps read_review_file calls per review attempt (default
	// defaultMaxReviewFileReads when <= 0).
	MaxReviewFileReads int
	// DefaultTimeout is the activity-refreshed idle timeout (reset on live
	// chunks, turns, and tools) applied when RunRequest.Timeout <= 0 (default 5m).
	DefaultTimeout time.Duration
	// MaxTaskDuration is the emergency hard wall-clock ceiling applied alongside
	// the activity-refreshed idle timeout when RunRequest.Timeout <= 0 (default 30m).
	MaxTaskDuration time.Duration
}

type inFlightTask struct {
	done chan struct{}
}

// Runner executes sandboxed multi-turn agentic tasks against OpenAI-compatible providers.
type Runner struct {
	mu                 sync.Mutex
	inFlightMu         sync.Mutex
	inFlight           map[string]*inFlightTask
	repoRoot           string
	client             *Client
	lookupEnv          func(string) (string, bool)
	usedDefaultLookup  bool
	reviewHost         ReviewHost
	defaultMaxTurns    int
	maxReviewFileReads int
	defaultTimeout     time.Duration
	maxTaskDuration    time.Duration
}

// NewRunner constructs a Runner rooted at cfg.RepoRoot.
func NewRunner(cfg RunnerConfig) *Runner {
	client := cfg.Client
	if client == nil {
		client = NewClient(nil)
	}
	usedDefaultLookup := cfg.LookupEnv == nil
	lookupEnv := cfg.LookupEnv
	if lookupEnv == nil {
		lookupEnv = config.NewSecretsLookupEnv("", os.LookupEnv)
	}
	maxTurns := cfg.DefaultMaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMaxTurns
	}
	maxReviewFileReads := cfg.MaxReviewFileReads
	if maxReviewFileReads <= 0 {
		maxReviewFileReads = defaultMaxReviewFileReads
	}
	timeout := cfg.DefaultTimeout
	if timeout <= 0 {
		timeout = defaultTaskTimeout
	}
	maxDur := cfg.MaxTaskDuration
	if maxDur <= 0 {
		maxDur = defaultTaskMaxDuration
		if timeout > maxDur {
			maxDur = timeout
		}
	}
	return &Runner{
		inFlight:           make(map[string]*inFlightTask),
		repoRoot:           cfg.RepoRoot,
		client:             client,
		lookupEnv:          lookupEnv,
		usedDefaultLookup:  usedDefaultLookup,
		reviewHost:         cfg.ReviewHost,
		defaultMaxTurns:    maxTurns,
		maxReviewFileReads: maxReviewFileReads,
		defaultTimeout:     timeout,
		maxTaskDuration:    maxDur,
	}
}

// resolveMaxReviewFileReads returns the effective read_review_file budget for one
// attempt. A positive override is a temporary per-call widening (clamped to
// MaxTemporaryReviewFileReads) that never mutates the runner default.
func (r *Runner) resolveMaxReviewFileReads(override int) int {
	if override > 0 {
		if override > MaxTemporaryReviewFileReads {
			return MaxTemporaryReviewFileReads
		}
		return override
	}
	if r != nil && r.maxReviewFileReads > 0 {
		return r.maxReviewFileReads
	}
	return defaultMaxReviewFileReads
}

// ProfilesSummary loads .agents/odd/profiles.json and returns redacted provider status.
func (r *Runner) ProfilesSummary() (ProfilesSummary, error) {
	profiles, err := config.LoadProfiles(r.repoRoot)
	if err != nil {
		return ProfilesSummary{}, err
	}

	provMap := make(map[string]ProviderSummary, len(profiles.Providers))
	for name, p := range profiles.Providers {
		ep, resolveErr := config.ResolveProviderEndpoint(p, r.lookupEnv)
		summary := ProviderSummary{
			Name:          name,
			BaseURL:       RedactURL(p.BaseURL),
			BaseURLEnv:    p.BaseURLEnv,
			APIKeyEnv:     p.APIKeyEnv,
			Compatibility: p.Compatibility,
			DefaultModel:  p.DefaultModel,
			FastModel:     p.FastModel,
		}
		if resolveErr == nil {
			if r.usedDefaultLookup && ep.KeySource == "env" {
				if _, src := config.LookupSecret("", p.APIKeyEnv, os.Getenv); src == "stored" {
					ep.KeySource = "stored"
				}
			}
			summary.BaseURL = RedactURL(ep.BaseURL)
			summary.IsLoopback = ep.IsLoopback
			summary.KeySource = ep.KeySource
			summary.APIKeyPresent = !ep.MissingAPIKey && (ep.KeySource == "env" || ep.KeySource == "stored")
		} else {
			summary.KeySource = "invalid"
		}
		provMap[name] = summary
	}

	return ProfilesSummary{
		ActiveProfile: profiles.ActiveProfile,
		Providers:     provMap,
		Profiles:      profiles.Profiles,
	}, nil
}

// StartRun validates the request, persists an initial running TaskRecord synchronously,
// and launches the agentic loop in a background goroutine bound to ctx.
func (r *Runner) StartRun(ctx context.Context, req RunRequest) (TaskRecord, <-chan struct{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	role := strings.TrimSpace(req.Role)
	if role == "" {
		return TaskRecord{}, nil, errors.New("role must not be empty")
	}

	var surfaces []string
	if isWriterRole(role) {
		rawSurfaces := req.AllowedSurfaces
		if len(rawSurfaces) == 0 {
			rawSurfaces = ParseAllowedSurfaces(req.Task)
		}
		validated, err := ValidateAllowedSurfaces(rawSurfaces)
		if err != nil {
			return TaskRecord{}, nil, fmt.Errorf("writer role %q requires valid Allowed edit surfaces: %w", role, err)
		}
		surfaces = validated
	} else if len(req.AllowedSurfaces) > 0 {
		validated, err := ValidateAllowedSurfaces(req.AllowedSurfaces)
		if err != nil {
			return TaskRecord{}, nil, fmt.Errorf("invalid allowedSurfaces: %w", err)
		}
		surfaces = validated
	}

	profiles, err := config.LoadProfiles(r.repoRoot)
	if err != nil {
		return TaskRecord{}, nil, err
	}

	candidates, nativeFB, err := ResolveRoleChain(role, profiles, req.Provider, req.Model, r.lookupEnv)
	if err != nil {
		return TaskRecord{}, nil, err
	}

	taskID, err := newTaskID()
	if err != nil {
		return TaskRecord{}, nil, err
	}

	lineageID := strings.TrimSpace(req.LineageID)
	if lineageID == "" && isReviewRole(role) {
		lineageID = extractLineageID(req.Task)
	}

	now := nowUTC()
	maxFileReads := r.resolveMaxReviewFileReads(req.MaxReviewFileReads)
	rec := TaskRecord{
		TaskID:          taskID,
		Role:            role,
		AllowedSurfaces: surfaces,
		LineageID:       lineageID,
		Messages: []Message{
			{Role: "system", Content: r.buildSystemPromptWithBudget(role, surfaces, lineageID, maxFileReads)},
			{Role: "user", Content: req.Task},
		},
		Status:    TaskStatusRunning,
		CreatedAt: now,
		UpdatedAt: now,
	}
	for _, cand := range candidates {
		if !cand.Skipped {
			rec.Provider = cand.Target.Provider
			rec.Model = cand.Target.Model
			rec.Compatibility = cand.Endpoint.Compatibility
			rec.Effort = cand.Effort
			break
		}
	}

	maxTurns := req.MaxTurns
	if maxTurns <= 0 {
		maxTurns = r.defaultMaxTurns
	}
	if maxTurns <= 0 {
		maxTurns = defaultMaxTurns
	}

	if err := r.saveTask(rec); err != nil {
		return TaskRecord{}, nil, err
	}

	handle := &inFlightTask{done: make(chan struct{})}
	r.inFlightMu.Lock()
	if r.inFlight == nil {
		r.inFlight = make(map[string]*inFlightTask)
	}
	r.inFlight[rec.TaskID] = handle
	r.inFlightMu.Unlock()

	r.launchTaskGoroutine(ctx, rec, handle, candidates, nativeFB, maxTurns, req.MaxTokens, req.Timeout, maxFileReads)
	return rec, handle.done, nil
}

// Run resolves the role's routing/fallback chain and runs a bounded sandboxed agentic loop.
func (r *Runner) Run(ctx context.Context, req RunRequest) (TaskRecord, error) {
	rec, done, err := r.StartRun(ctx, req)
	if err != nil {
		return TaskRecord{}, err
	}
	<-done
	return r.Status(rec.TaskID)
}

// StartContinue reloads a persisted TaskRecord (rejecting any task currently running),
// persists the resumed running state synchronously, and launches the continuation in the background.
func (r *Runner) StartContinue(ctx context.Context, req ContinueRequest) (TaskRecord, <-chan struct{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return TaskRecord{}, nil, errors.New("prompt must not be empty")
	}
	if err := validateTaskID(req.TaskID); err != nil {
		return TaskRecord{}, nil, err
	}

	maxTurns := req.MaxTurns
	if maxTurns <= 0 {
		maxTurns = r.defaultMaxTurns
	}
	if maxTurns <= 0 {
		maxTurns = defaultMaxTurns
	}

	profiles, err := config.LoadProfiles(r.repoRoot)
	if err != nil {
		return TaskRecord{}, nil, err
	}

	handle := &inFlightTask{done: make(chan struct{})}
	rec, candidates, nativeFB, err := r.beginContinue(req, profiles, handle)
	if err != nil {
		return TaskRecord{}, nil, err
	}

	maxFileReads := r.resolveMaxReviewFileReads(req.MaxReviewFileReads)
	r.launchTaskGoroutine(ctx, rec, handle, candidates, nativeFB, maxTurns, 0, 0, maxFileReads)
	return rec, handle.done, nil
}

func (r *Runner) beginContinue(
	req ContinueRequest,
	profiles config.ProfilesConfig,
	handle *inFlightTask,
) (TaskRecord, []ResolvedCandidate, *NativeFallback, error) {
	r.inFlightMu.Lock()
	defer r.inFlightMu.Unlock()

	if r.inFlight == nil {
		r.inFlight = make(map[string]*inFlightTask)
	}
	if _, active := r.inFlight[req.TaskID]; active {
		return TaskRecord{}, nil, nil, fmt.Errorf("task %s is still running; wait for completion with odd_external_status before continuing", req.TaskID)
	}
	rec, err := r.Status(req.TaskID)
	if err != nil {
		return TaskRecord{}, nil, nil, err
	}
	if rec.Status == TaskStatusRunning {
		return TaskRecord{}, nil, nil, fmt.Errorf("task %s is still running; wait for completion with odd_external_status before continuing", rec.TaskID)
	}

	if len(req.AllowedSurfaces) > 0 {
		validated, err := ValidateAllowedSurfaces(req.AllowedSurfaces)
		if err != nil {
			return TaskRecord{}, nil, nil, fmt.Errorf("invalid allowedSurfaces: %w", err)
		}
		rec.AllowedSurfaces = validated
	} else if isWriterRole(rec.Role) && len(rec.AllowedSurfaces) == 0 {
		return TaskRecord{}, nil, nil, fmt.Errorf("persisted writer task %s has no AllowedSurfaces", rec.TaskID)
	}

	candidates, nativeFB, err := ResolveRoleChain(rec.Role, profiles, rec.Provider, rec.Model, r.lookupEnv)
	if err != nil {
		return TaskRecord{}, nil, nil, err
	}

	rec.Messages = append(rec.Messages, Message{
		Role:    "user",
		Content: req.Prompt,
	})
	rec.Status = TaskStatusRunning
	rec.Error = ""
	rec.FinalResponse = ""
	rec.NativeFallback = nil
	rec.NextAction = ""
	rec.UpdatedAt = nowUTC()

	if err := r.saveTask(rec); err != nil {
		return TaskRecord{}, nil, nil, err
	}
	r.inFlight[rec.TaskID] = handle
	return rec, candidates, nativeFB, nil
}

// Continue reloads a persisted TaskRecord (keeping reasoning_content and surfaces intact)
// and resumes the conversation with prompt.
func (r *Runner) Continue(ctx context.Context, req ContinueRequest) (TaskRecord, error) {
	rec, done, err := r.StartContinue(ctx, req)
	if err != nil {
		return TaskRecord{}, err
	}
	<-done
	return r.Status(rec.TaskID)
}

// Wait blocks up to waitTimeout for an in-flight task to reach a terminal state,
// returning the latest persisted TaskRecord without cancelling the background task on timeout.
func (r *Runner) Wait(ctx context.Context, taskID string, waitTimeout time.Duration) (TaskRecord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateTaskID(taskID); err != nil {
		return TaskRecord{}, err
	}

	r.inFlightMu.Lock()
	var handle *inFlightTask
	if r.inFlight != nil {
		handle = r.inFlight[taskID]
	}
	r.inFlightMu.Unlock()

	if handle != nil && waitTimeout > 0 {
		timer := time.NewTimer(waitTimeout)
		defer timer.Stop()
		select {
		case <-handle.done:
		case <-timer.C:
		case <-ctx.Done():
			return TaskRecord{}, ctx.Err()
		}
	}

	return r.Status(taskID)
}

// withActivityTimeout derives a context from parent that cancels if no activity
// is signaled via touch within idleTimeout, or if total elapsed time exceeds maxDuration.
// Callers invoke touch on live progress (chunks, turns, tools) to reset the idle timer,
// and must invoke cancel to stop the watchdog goroutine and wait for it to exit.
func withActivityTimeout(parent context.Context, idleTimeout, maxDuration time.Duration) (ctx context.Context, touch func(), cancel func()) {
	if parent == nil {
		parent = context.Background()
	}
	var cancelCause context.CancelCauseFunc
	ctx, cancelCause = context.WithCancelCause(parent)
	ping := make(chan struct{}, 1)
	stop := make(chan struct{})
	watchdogDone := make(chan struct{})

	var stopOnce sync.Once
	cancel = func() {
		stopOnce.Do(func() {
			close(stop)
			cancelCause(nil)
			<-watchdogDone
		})
	}
	touch = func() {
		select {
		case ping <- struct{}{}:
		default:
		}
	}

	go func() {
		defer close(watchdogDone)

		var idleTimer *time.Timer
		var idleCh <-chan time.Time
		if idleTimeout > 0 {
			idleTimer = time.NewTimer(idleTimeout)
			idleCh = idleTimer.C
			defer idleTimer.Stop()
		}

		var maxTimer *time.Timer
		var maxCh <-chan time.Time
		if maxDuration > 0 {
			maxTimer = time.NewTimer(maxDuration)
			maxCh = maxTimer.C
			defer maxTimer.Stop()
		}

		for {
			select {
			case <-stop:
				return
			case <-parent.Done():
				return
			case <-ping:
				if idleTimer != nil {
					if !idleTimer.Stop() {
						select {
						case <-idleTimer.C:
						default:
						}
					}
					idleTimer.Reset(idleTimeout)
				}
			case <-idleCh:
				cancelCause(fmt.Errorf("task idle timeout after %s without activity: %w", idleTimeout, context.DeadlineExceeded))
				return
			case <-maxCh:
				cancelCause(fmt.Errorf("task max duration exceeded (%s): %w", maxDuration, context.DeadlineExceeded))
				return
			}
		}
	}()

	return ctx, touch, cancel
}

func (r *Runner) persistTaskFailure(fallback TaskRecord, errMsg string) {
	latest, loadErr := r.Status(fallback.TaskID)
	if loadErr != nil {
		latest = fallback
	}
	latest.Status = TaskStatusFailed
	latest.Error = errMsg
	latest.UpdatedAt = nowUTC()
	_ = r.saveTask(latest)
}

func (r *Runner) launchTaskGoroutine(
	ctx context.Context,
	rec TaskRecord,
	handle *inFlightTask,
	candidates []ResolvedCandidate,
	nativeFB *NativeFallback,
	maxTurns int,
	maxTokens int,
	reqTimeout time.Duration,
	maxFileReads int,
) {
	go func() {
		runCtx := ctx
		var cancel func()
		var touch func()
		if reqTimeout > 0 {
			if deadline, hasDeadline := ctx.Deadline(); !hasDeadline || time.Until(deadline) > reqTimeout {
				var c context.CancelFunc
				runCtx, c = context.WithTimeout(ctx, reqTimeout)
				cancel = c
			}
		} else {
			idleTimeout := r.defaultTimeout
			if idleTimeout <= 0 {
				idleTimeout = defaultTaskTimeout
			}
			maxDur := r.maxTaskDuration
			if maxDur <= 0 {
				maxDur = defaultTaskMaxDuration
				if idleTimeout > maxDur {
					maxDur = idleTimeout
				}
			}
			runCtx, touch, cancel = withActivityTimeout(ctx, idleTimeout, maxDur)
			runCtx = WithActivityCallback(runCtx, touch)
		}

		defer func() {
			if panicVal := recover(); panicVal != nil {
				r.persistTaskFailure(rec, fmt.Sprintf("internal panic: %v", panicVal))
			}
			// Cancel and wait for the watchdog goroutine to exit before
			// clearing in-flight tracking and unblocking handle.done waiters.
			if cancel != nil {
				cancel()
			}
			r.inFlightMu.Lock()
			if r.inFlight != nil && r.inFlight[rec.TaskID] == handle {
				delete(r.inFlight, rec.TaskID)
			}
			r.inFlightMu.Unlock()
			close(handle.done)
		}()

		if _, execErr := r.executeWithCandidates(runCtx, rec, candidates, nativeFB, maxTurns, maxTokens, touch, maxFileReads); execErr != nil {
			r.persistTaskFailure(rec, execErr.Error())
		}
	}()
}

// Status loads a persisted task record by ID.
func (r *Runner) Status(taskID string) (TaskRecord, error) {
	if err := validateTaskID(taskID); err != nil {
		return TaskRecord{}, err
	}
	path := r.taskFilePath(taskID)
	data, err := os.ReadFile(path)
	if err != nil {
		return TaskRecord{}, fmt.Errorf("load task %s: %w", taskID, err)
	}
	var rec TaskRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return TaskRecord{}, fmt.Errorf("parse task %s: %w", taskID, err)
	}
	return rec, nil
}

// applyReviewFileReadTelemetry mirrors the per-attempt read_review_file budget
// usage onto a TaskRecord so callers can detect when a lens exhausted its
// context-read budget. Non-review tasks keep the zero/false defaults.
func (r *Runner) applyReviewFileReadTelemetry(rec *TaskRecord, tracker *reviewScopeTracker) {
	if rec == nil || tracker == nil || r == nil || r.reviewHost == nil {
		return
	}
	rec.ReviewFileReadsUsed = tracker.fileReadCount
	rec.ReviewFileReadsLimit = tracker.fileReadLimit()
	rec.ReviewFileReadBudgetHit = tracker.fileReadBudgetExhausted()
}

func (r *Runner) executeWithCandidates(
	ctx context.Context,
	rec TaskRecord,
	candidates []ResolvedCandidate,
	nativeFB *NativeFallback,
	maxTurns int,
	maxTokens int,
	touch func(),
	maxFileReads int,
) (TaskRecord, error) {
	tools := r.toolsForRole(rec.Role, rec.LineageID)
	baseMsgsLen := len(rec.Messages)

	for _, cand := range candidates {
		if cand.Skipped {
			rec.Attempts = append(rec.Attempts, AttemptInfo{
				Runtime:  cand.Target.Runtime,
				Provider: cand.Target.Provider,
				Model:    cand.Target.Model,
				Skipped:  true,
				Error:    cand.SkipReason,
			})
			continue
		}

		if rec.Provider != cand.Target.Provider ||
			rec.Model != cand.Target.Model ||
			rec.Compatibility != cand.Endpoint.Compatibility ||
			rec.Effort != cand.Effort {
			rec.Provider = cand.Target.Provider
			rec.Model = cand.Target.Model
			rec.Compatibility = cand.Endpoint.Compatibility
			rec.Effort = cand.Effort
			rec.UpdatedAt = nowUTC()
			if err := r.saveTask(rec); err != nil {
				return TaskRecord{}, err
			}
		}

		// Reset turn-specific messages when retrying a fresh fallback candidate.
		attemptMsgs := append([]Message(nil), rec.Messages[:baseMsgsLen]...)
		var attemptUsage Usage
		var turnsTaken int
		var finalResp string
		var loopErr error
		var retryOnNext bool
		attemptSubmitted := rec.SubmittedToLineage
		hitMaxTurns := false
		var scopeTracker *reviewScopeTracker
		if isReviewRole(rec.Role) && r.reviewHost != nil {
			scopeTracker = &reviewScopeTracker{maxFileReads: maxFileReads}
			// RES-3: a resumed review task (StartContinue) may already carry
			// read_review_scope tool responses; replay them so submit is not
			// falsely rejected for pages the lens already read.
			// S12: the same replay restores the read_review_file budget and the
			// review-refuter blockers flag so a resume cannot reset them.
			scopeTracker.hydrateFromMessages(attemptMsgs)
		}

		submitNudgeInjected := false
		plainTextNudged := false

		for turn := 0; turn < maxTurns; turn++ {
			turnsTaken++
			turnTools := tools
			if r.shouldEnterSubmitOnly(rec.Role, scopeTracker, turn, maxTurns) {
				scopeTracker.submitOnly = true
				turnTools = toolsNamed(tools, "submit_review_findings")
				if !submitNudgeInjected {
					submitNudgeInjected = true
					attemptMsgs = append(attemptMsgs, Message{Role: "user", Content: submitOnlyNudgeContent})
				}
			}
			resp, err := r.client.ChatCompletions(ctx, cand.Endpoint, ChatRequest{
				Model:           cand.Target.Model,
				Messages:        attemptMsgs,
				Tools:           turnTools,
				MaxTokens:       maxTokens,
				ReasoningEffort: cand.Effort,
			})
			if err != nil {
				loopErr = err
				// Only fall back to next provider if first turn failed with retryable error and ctx is still active.
				if turn == 0 && ctx.Err() == nil && isRetryableError(err) {
					retryOnNext = true
				}
				break
			}
			if touch != nil {
				touch()
			}

			attemptUsage.PromptTokens += resp.Usage.PromptTokens
			attemptUsage.CompletionTokens += resp.Usage.CompletionTokens
			attemptUsage.TotalTokens += resp.Usage.TotalTokens

			choice := resp.Choices[0]
			asstMsg := choice.Message
			if asstMsg.Role == "" {
				asstMsg.Role = "assistant"
			}
			attemptMsgs = append(attemptMsgs, asstMsg)

			if len(asstMsg.ToolCalls) == 0 {
				// S12 plain-text safety net: once the lens has read the scope and
				// either entered the submit-only closing phase or already spent at
				// least one file read, a prose-only answer would silently lose its
				// findings, so nudge it exactly once to call submit_review_findings.
				if isReviewRole(rec.Role) && r.reviewHost != nil && !attemptSubmitted &&
					scopeTracker != nil && scopeTracker.fullyRead &&
					(scopeTracker.submitOnly || scopeTracker.fileReadCount > 0) &&
					!plainTextNudged && turn < maxTurns-1 {
					plainTextNudged = true
					attemptMsgs = append(attemptMsgs, Message{Role: "user", Content: plainTextSubmitNudge})
					continue
				}
				finalResp = asstMsg.Content
				break
			}

			for _, tc := range asstMsg.ToolCalls {
				toolOut, submitted := r.executeToolCall(rec.Role, rec.AllowedSurfaces, rec.LineageID, tc, scopeTracker)
				if touch != nil {
					touch()
				}
				if submitted {
					attemptSubmitted = true
				}
				attemptMsgs = append(attemptMsgs, Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					Content:    toolOut,
				})
			}

			// Immediate post-submit termination: a review role that already submitted its
			// structured verdict never needs another LLM turn (no redundant summary call).
			if isReviewRole(rec.Role) && r.reviewHost != nil && attemptSubmitted {
				finalResp = fmt.Sprintf("Submitted %s review to lineage %s.", rec.Role, rec.LineageID)
				break
			}

			if turn == maxTurns-1 {
				hitMaxTurns = true
			} else {
				progressRec := rec
				progressRec.Provider = cand.Target.Provider
				progressRec.Model = cand.Target.Model
				progressRec.Compatibility = cand.Endpoint.Compatibility
				progressRec.Effort = cand.Effort
				progressRec.Messages = append([]Message(nil), attemptMsgs...)
				progressRec.Turns += turnsTaken
				progressRec.Usage.PromptTokens += attemptUsage.PromptTokens
				progressRec.Usage.CompletionTokens += attemptUsage.CompletionTokens
				progressRec.Usage.TotalTokens += attemptUsage.TotalTokens
				progressRec.SubmittedToLineage = attemptSubmitted
				progressRec.Status = TaskStatusRunning
				r.applyReviewFileReadTelemetry(&progressRec, scopeTracker)
				progressRec.UpdatedAt = nowUTC()
				_ = r.saveTask(progressRec)
			}
		}

		if loopErr != nil {
			rec.Attempts = append(rec.Attempts, AttemptInfo{
				Runtime:  cand.Target.Runtime,
				Provider: cand.Target.Provider,
				Model:    cand.Target.Model,
				Error:    redactError(loopErr, cand.Endpoint.APIKey),
			})
			if retryOnNext {
				continue
			}
			rec.Provider = cand.Target.Provider
			rec.Model = cand.Target.Model
			rec.Compatibility = cand.Endpoint.Compatibility
			rec.Effort = cand.Effort
			rec.Messages = attemptMsgs
			rec.Turns += turnsTaken
			rec.SubmittedToLineage = attemptSubmitted
			rec.Status = TaskStatusFailed
			rec.Error = redactError(loopErr, cand.Endpoint.APIKey)
			r.applyReviewFileReadTelemetry(&rec, scopeTracker)
			rec.UpdatedAt = nowUTC()
			if err := r.saveTask(rec); err != nil {
				return TaskRecord{}, err
			}
			return rec, nil
		}

		rec.Provider = cand.Target.Provider
		rec.Model = cand.Target.Model
		rec.Compatibility = cand.Endpoint.Compatibility
		rec.Effort = cand.Effort
		rec.Messages = attemptMsgs
		rec.Turns += turnsTaken
		rec.Usage.PromptTokens += attemptUsage.PromptTokens
		rec.Usage.CompletionTokens += attemptUsage.CompletionTokens
		rec.Usage.TotalTokens += attemptUsage.TotalTokens
		rec.FinalResponse = finalResp
		rec.SubmittedToLineage = attemptSubmitted
		if hitMaxTurns {
			rec.Status = TaskStatusMaxTurns
			rec.Error = fmt.Sprintf("reached maxTurns limit (%d)", maxTurns)
		} else {
			rec.Status = TaskStatusCompleted
		}
		r.applyReviewFileReadTelemetry(&rec, scopeTracker)
		rec.UpdatedAt = nowUTC()
		if err := r.saveTask(rec); err != nil {
			return TaskRecord{}, err
		}
		return rec, nil
	}

	if nativeFB != nil {
		rec.Provider = ""
		rec.Model = ""
		rec.Compatibility = ""
		rec.Effort = ""
		rec.Status = TaskStatusFallbackNative
		rec.NativeFallback = nativeFB
		rec.UpdatedAt = nowUTC()
		if err := r.saveTask(rec); err != nil {
			return TaskRecord{}, err
		}
		return rec, nil
	}

	rec.Provider = ""
	rec.Model = ""
	rec.Compatibility = ""
	rec.Effort = ""
	rec.Status = TaskStatusFailed
	rec.Error = "all configured external providers failed or were skipped with no fallback remaining"
	rec.UpdatedAt = nowUTC()
	if err := r.saveTask(rec); err != nil {
		return TaskRecord{}, err
	}
	return rec, nil
}

func (r *Runner) taskFilePath(taskID string) string {
	cmd := exec.Command("git", "rev-parse", "--git-dir")
	cmd.Dir = r.repoRoot
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err == nil {
		gitDir := strings.TrimSpace(stdout.String())
		if gitDir != "" {
			if !filepath.IsAbs(gitDir) {
				gitDir = filepath.Join(r.repoRoot, gitDir)
			}
			return filepath.Join(filepath.Clean(gitDir), "odd-agy", "tasks", taskID+".json")
		}
	}
	return filepath.Join(r.repoRoot, ".agents", "odd", ".state", "tasks", taskID+".json")
}

func (r *Runner) saveTask(rec TaskRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	path := r.taskFilePath(rec.TaskID)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create task dir %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal task %s: %w", rec.TaskID, err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".tmp-task-*.json")
	if err != nil {
		return fmt.Errorf("create temp task file: %w", err)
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
		return fmt.Errorf("write temp task file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp task file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp task file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename task file: %w", err)
	}
	cleanup = false
	return nil
}

func (r *Runner) reviewHostTools(role, lineageID string) []ToolDefinition {
	// Never leave "required" nil: encoding a nil []string yields JSON null, which
	// strict JSON Schema validators reject. An empty non-nil slice serializes as [].
	scopeRequired := []string{}
	if strings.TrimSpace(lineageID) == "" {
		scopeRequired = []string{"lineageId"}
	}

	var submitProps map[string]any
	var submitRequired []string
	if strings.TrimSpace(role) == "review-refuter" {
		submitProps = map[string]any{
			"lineageId": map[string]any{
				"type":        "string",
				"description": "RDD review lineage ID (optional when already bound to this task)",
			},
			"refuterVerdicts": map[string]any{
				"type":        "array",
				"description": "Refuter verdicts for each severe blocker finding",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"findingId": map[string]any{"type": "string"},
						"verdict":   map[string]any{"type": "string", "enum": []string{"confirmed", "refuted", "unknown"}},
						"rationale": map[string]any{"type": "string"},
					},
					"required": []string{"findingId", "verdict"},
				},
			},
		}
		submitRequired = []string{"refuterVerdicts"}
	} else {
		submitProps = map[string]any{
			"lineageId": map[string]any{
				"type":        "string",
				"description": "RDD review lineage ID (optional when already bound to this task)",
			},
			"findings": map[string]any{
				"type":        "array",
				"description": "Structured findings for your review lens (empty array if none)",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":        map[string]any{"type": "string", "description": "Unique finding identifier"},
						"severity":  map[string]any{"type": "string", "enum": []string{"BLOCKER", "SEVERE", "WARNING", "SUGGESTION"}},
						"causality": map[string]any{"type": "string", "enum": []string{"candidate", "pre_existing", "unknown"}},
						"location":  map[string]any{"type": "string", "description": "file:line"},
						"claim":     map[string]any{"type": "string", "description": "Concise evidence-backed finding"},
					},
					"required": []string{"id", "severity", "causality", "location", "claim"},
				},
			},
		}
		submitRequired = []string{"findings"}
	}
	if strings.TrimSpace(lineageID) == "" {
		submitRequired = append([]string{"lineageId"}, submitRequired...)
	}

	tools := []ToolDefinition{
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "read_review_scope",
				Description: "Read paginated frozen candidate snapshot pages for the bound RDD review lineage. Never reads the live worktree.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"lineageId": map[string]any{"type": "string", "description": "RDD review lineage ID (optional when already bound to this task)"},
						"cursor":    map[string]any{"type": "integer", "description": "Pagination cursor starting at 0"},
					},
					"required": scopeRequired,
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "submit_review_findings",
				Description: "Submit your review lens findings or refuter verdicts directly to the bound RDD review lineage.",
				Parameters: map[string]any{
					"type":       "object",
					"properties": submitProps,
					"required":   submitRequired,
				},
			},
		},
	}

	// Diff-first scope: when the host supports it, expose an optional mode so the lens
	// can stay on the compact diff payload and pull surrounding context on demand.
	if _, supportsDiff := r.reviewHost.(ReviewDiffScopeHost); supportsDiff {
		scopeProps := tools[0].Function.Parameters.(map[string]any)["properties"].(map[string]any)
		scopeProps["mode"] = map[string]any{
			"type":        "string",
			"enum":        []string{rdd.ScopeModeDiff, rdd.ScopeModeFull},
			"description": `Scope mode: defaults to "diff" (diff-first with totalLines metadata; use read_review_file for surrounding frozen context).`,
		}
		tools[0].Function.Description = "Read paginated frozen candidate snapshot pages for the bound RDD review lineage. Defaults to diff-first pages (per-file Diff plus totalLines); pass mode \"full\" only when the whole frozen file content is required. Never reads the live worktree."
	}

	// Bounded frozen file-range reads: appended for every review role (including
	// review-refuter) whenever the host can serve them.
	if _, supportsRange := r.reviewHost.(ReviewFileRangeHost); supportsRange {
		fileRequired := []string{"path"}
		if strings.TrimSpace(lineageID) == "" {
			fileRequired = []string{"lineageId", "path"}
		}
		tools = append(tools, ToolDefinition{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "read_review_file",
				Description: "Read a bounded 1-based line range from a file inside the frozen RDD candidate snapshot (never reads the live worktree).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"lineageId": map[string]any{"type": "string", "description": "RDD review lineage ID (optional when already bound to this task)"},
						"path":      map[string]any{"type": "string", "description": "Repo-relative frozen file path"},
						"startLine": map[string]any{"type": "integer", "description": "1-based inclusive start line (default 1)"},
						"endLine":   map[string]any{"type": "integer", "description": "1-based inclusive end line (optional; capped at 400 lines / 64 KiB)"},
					},
					"required": fileRequired,
				},
			},
		})
	}

	if strings.TrimSpace(role) == "review-refuter" {
		if _, hasBlockers := r.reviewHost.(ReviewBlockerHost); hasBlockers {
			tools = append(tools, ToolDefinition{
				Type: "function",
				Function: FunctionDefinition{
					Name:        "read_review_blockers",
					Description: "Read the exact pending severe blockers for the bound RDD review lineage (no advisories).",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"lineageId": map[string]any{"type": "string", "description": "RDD review lineage ID (optional when already bound to this task)"},
						},
						"required": scopeRequired,
					},
				},
			})
		}
	}

	return tools
}

func (r *Runner) toolsForRole(role, lineageID string) []ToolDefinition {
	if isReviewRole(role) && r.reviewHost != nil {
		return r.reviewHostTools(role, lineageID)
	}
	tools := []ToolDefinition{
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "read_file",
				Description: "Read a file inside the repository.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":   map[string]any{"type": "string"},
						"offset": map[string]any{"type": "integer"},
						"limit":  map[string]any{"type": "integer"},
					},
					"required": []string{"path"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "list_dir",
				Description: "List directory contents inside the repository.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "grep_search",
				Description: "Search text inside repository files.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"pattern": map[string]any{"type": "string"},
						"path":    map[string]any{"type": "string"},
					},
					"required": []string{"pattern"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "glob_files",
				Description: "Find repository files matching a glob pattern.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"pattern": map[string]any{"type": "string"},
						"path":    map[string]any{"type": "string"},
					},
					"required": []string{"pattern"},
				},
			},
		},
	}

	if isReviewRole(role) {
		tools = append(tools, ToolDefinition{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "odd_review_scope",
				Description: "Read paginated frozen candidate snapshot for an RDD lineage.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"lineageId": map[string]any{"type": "string"},
						"cursor":    map[string]any{"type": "integer"},
						"limit":     map[string]any{"type": "integer"},
					},
					"required": []string{"lineageId"},
				},
			},
		})
	}

	if isShellRole(role) {
		tools = append(tools, ToolDefinition{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "run_shell",
				Description: "Run a non-destructive shell command inside the repository.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{"type": "string"},
					},
					"required": []string{"command"},
				},
			},
		})
	}

	if isWriterRole(role) {
		tools = append(tools,
			ToolDefinition{
				Type: "function",
				Function: FunctionDefinition{
					Name:        "write_file",
					Description: "Write a file within the Allowed edit surfaces.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"path":    map[string]any{"type": "string"},
							"content": map[string]any{"type": "string"},
						},
						"required": []string{"path", "content"},
					},
				},
			},
			ToolDefinition{
				Type: "function",
				Function: FunctionDefinition{
					Name:        "edit_file",
					Description: "Replace an exact unique substring in a file within Allowed edit surfaces.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"path":    map[string]any{"type": "string"},
							"oldText": map[string]any{"type": "string"},
							"newText": map[string]any{"type": "string"},
						},
						"required": []string{"path", "oldText", "newText"},
					},
				},
			},
		)
	}

	return tools
}

func (r *Runner) executeToolCall(role string, allowedSurfaces []string, boundLineageID string, tc ToolCall, tracker *reviewScopeTracker) (string, bool) {
	allowed := make(map[string]bool)
	for _, t := range r.toolsForRole(role, boundLineageID) {
		allowed[t.Function.Name] = true
	}
	if !allowed[tc.Function.Name] {
		return toolErrJSON(fmt.Sprintf("tool %q is not permitted for role %q", tc.Function.Name, role)), false
	}

	switch tc.Function.Name {
	case "read_review_scope":
		if r.reviewHost == nil {
			return toolErrJSON("read_review_scope is not available without ReviewHost"), false
		}
		if tracker != nil && tracker.submitOnly {
			return toolErrJSON(submitOnlyPhaseErr), false
		}
		var args struct {
			LineageID string `json:"lineageId"`
			Cursor    int    `json:"cursor"`
			Mode      string `json:"mode"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		lineageID := strings.TrimSpace(args.LineageID)
		if lineageID == "" {
			lineageID = strings.TrimSpace(boundLineageID)
		} else if boundLineageID != "" && lineageID != boundLineageID {
			return toolErrJSON(fmt.Sprintf("lineageId %q does not match bound lineage %q", lineageID, boundLineageID)), false
		}
		if lineageID == "" {
			return toolErrJSON("lineageId is required"), false
		}
		var (
			page any
			err  error
		)
		if dh, ok := r.reviewHost.(ReviewDiffScopeHost); ok {
			mode := strings.TrimSpace(args.Mode)
			if mode == "" {
				mode = rdd.ScopeModeDiff
			}
			page, err = dh.ScopeWithMode(lineageID, args.Cursor, mode)
		} else {
			page, err = r.reviewHost.Scope(lineageID, args.Cursor)
		}
		if err != nil {
			return toolErrJSON(err.Error()), false
		}
		pageView := numberScopePageContent(page)
		if tracker != nil {
			tracker.observe(page)
		}
		return mustJSON(pageView), false

	case "read_review_file":
		fh, ok := r.reviewHost.(ReviewFileRangeHost)
		if !ok {
			return toolErrJSON("read_review_file is not available without ReviewFileRangeHost"), false
		}
		// S12 hard budget / S13 closing runway: reject before touching the host so
		// a looping lens cannot keep burning turns (and tokens) on frozen reads.
		if tracker != nil && tracker.submitOnly && !tracker.fileReadBudgetExhausted() {
			return toolErrJSON(submitOnlyPhaseErr), false
		} else if tracker != nil && tracker.fileReadBudgetExhausted() {
			return toolErrJSON(fmt.Sprintf("read_review_file budget exhausted (%d/%d calls used). Do not read more files; call submit_review_findings now with your verified findings.", tracker.fileReadCount, tracker.fileReadLimit())), false
		}
		var args struct {
			LineageID string `json:"lineageId"`
			Path      string `json:"path"`
			StartLine int    `json:"startLine"`
			EndLine   int    `json:"endLine"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		lineageID := strings.TrimSpace(args.LineageID)
		if lineageID == "" {
			lineageID = strings.TrimSpace(boundLineageID)
		} else if boundLineageID != "" && lineageID != boundLineageID {
			return toolErrJSON(fmt.Sprintf("lineageId %q does not match bound lineage %q", lineageID, boundLineageID)), false
		}
		if lineageID == "" {
			return toolErrJSON("lineageId is required"), false
		}
		path := strings.TrimSpace(args.Path)
		if path == "" {
			return toolErrJSON("path is required"), false
		}
		res, err := fh.ReadFileRange(lineageID, path, args.StartLine, args.EndLine)
		if err != nil {
			return toolErrJSON(err.Error()), false
		}
		if tracker != nil {
			tracker.fileReadCount++
			return mustJSON(augmentReviewFileReadResult(res, tracker)), false
		}
		return mustJSON(res), false

	case "read_review_blockers":
		if tracker != nil && tracker.submitOnly {
			return toolErrJSON(submitOnlyPhaseErr), false
		}
		bh, ok := r.reviewHost.(ReviewBlockerHost)
		if !ok {
			return toolErrJSON("read_review_blockers is not available without ReviewBlockerHost"), false
		}
		var args struct {
			LineageID string `json:"lineageId"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		lineageID := strings.TrimSpace(args.LineageID)
		if lineageID == "" {
			lineageID = strings.TrimSpace(boundLineageID)
		} else if boundLineageID != "" && lineageID != boundLineageID {
			return toolErrJSON(fmt.Sprintf("lineageId %q does not match bound lineage %q", lineageID, boundLineageID)), false
		}
		if lineageID == "" {
			return toolErrJSON("lineageId is required"), false
		}
		res, err := bh.Blockers(lineageID)
		if err != nil {
			return toolErrJSON(err.Error()), false
		}
		if tracker != nil {
			tracker.blockersRead = true
		}
		return mustJSON(res), false

	case "submit_review_findings":
		if r.reviewHost == nil {
			return toolErrJSON("submit_review_findings is not available without ReviewHost"), false
		}
		mappedRole, ok := mapReviewRoleToLens(role)
		if !ok {
			return toolErrJSON(fmt.Sprintf("role %q is not a supported review role", role)), false
		}
		var args struct {
			LineageID string `json:"lineageId"`
			Findings  []struct {
				ID        string `json:"id"`
				Severity  string `json:"severity"`
				Causality string `json:"causality"`
				Origin    string `json:"origin"`
				Location  string `json:"location"`
				Claim     string `json:"claim"`
			} `json:"findings"`
			RefuterVerdicts []struct {
				FindingID string `json:"findingId"`
				Verdict   string `json:"verdict"`
				Rationale string `json:"rationale"`
			} `json:"refuterVerdicts"`
			Verdicts []struct {
				FindingID string `json:"findingId"`
				Verdict   string `json:"verdict"`
				Rationale string `json:"rationale"`
			} `json:"verdicts"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		lineageID := strings.TrimSpace(args.LineageID)
		if lineageID == "" {
			lineageID = strings.TrimSpace(boundLineageID)
		} else if boundLineageID != "" && lineageID != boundLineageID {
			return toolErrJSON(fmt.Sprintf("lineageId %q does not match bound lineage %q", lineageID, boundLineageID)), false
		}
		if lineageID == "" {
			return toolErrJSON("lineageId is required"), false
		}

		// Hard scope-read completeness gate: never accept a verdict that was formed
		// without consuming the full frozen snapshot.
		if tracker != nil {
			if tracker.readCount == 0 {
				return toolErrJSON("cannot submit review findings before reading the frozen snapshot via read_review_scope (start with cursor: 0)"), false
			}
			if !tracker.fullyRead {
				return toolErrJSON(fmt.Sprintf("cannot submit review findings while unread frozen snapshot pages remain; call read_review_scope with cursor %d first", tracker.coveredUpTo)), false
			}
		}

		findings := make([]rdd.Finding, 0, len(args.Findings))
		for _, f := range args.Findings {
			sev := strings.ToUpper(strings.TrimSpace(f.Severity))
			if sev == "BLOCKER" {
				sev = rdd.SeveritySEVERE
			}
			causality := strings.TrimSpace(f.Causality)
			if causality == "" {
				causality = strings.TrimSpace(f.Origin)
			}
			if strings.EqualFold(causality, "pre-existing") {
				causality = rdd.CausalityPreExisting
			} else {
				causality = strings.ToLower(causality)
			}
			findings = append(findings, rdd.Finding{
				ID:        f.ID,
				Severity:  sev,
				Causality: causality,
				Location:  f.Location,
				Claim:     f.Claim,
				Lens:      mappedRole,
			})
		}

		rawVerdicts := args.RefuterVerdicts
		if len(rawVerdicts) == 0 {
			rawVerdicts = args.Verdicts
		}
		verdicts := make([]rdd.RefuterVerdict, 0, len(rawVerdicts))
		for _, v := range rawVerdicts {
			verdict := strings.ToLower(strings.TrimSpace(v.Verdict))
			switch verdict {
			case "uphold", "upheld":
				verdict = rdd.VerdictConfirmed
			case "refute":
				verdict = rdd.VerdictRefuted
			}
			verdicts = append(verdicts, rdd.RefuterVerdict{
				FindingID: v.FindingID,
				Verdict:   verdict,
				Rationale: v.Rationale,
			})
		}

		res, err := r.reviewHost.Submit(lineageID, mappedRole, findings, verdicts)
		if err != nil {
			return toolErrJSON(err.Error()), false
		}
		// Compact ack: expose only this lineage's routing state, never other lenses'
		// advisories/blockers (which the reviewer must not be able to pre-empt).
		ack := map[string]any{
			"submittedToLineage": true,
			"lineageId":          lineageID,
			"role":               mappedRole,
		}
		if st, ok := res.(rdd.LineageStatus); ok {
			ack["status"] = st.Status
			ack["pendingLenses"] = st.PendingLenses
			ack["nextAction"] = st.NextAction
		} else if res != nil {
			ack["result"] = res
		}
		return mustJSON(ack), true

	case "read_file":
		var args struct {
			Path   string `json:"path"`
			Offset int    `json:"offset"`
			Limit  int    `json:"limit"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		return r.toolReadFile(args.Path, args.Offset, args.Limit), false

	case "list_dir":
		var args struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		return r.toolListDir(args.Path), false

	case "grep_search":
		var args struct {
			Pattern string `json:"pattern"`
			Path    string `json:"path"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		return r.toolGrep(args.Pattern, args.Path), false

	case "glob_files":
		var args struct {
			Pattern string `json:"pattern"`
			Path    string `json:"path"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		return r.toolGlob(args.Pattern, args.Path), false

	case "odd_review_scope":
		var args struct {
			LineageID string `json:"lineageId"`
			Cursor    int    `json:"cursor"`
			Limit     int    `json:"limit"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		page, err := rdd.NewEngine(r.repoRoot).Scope(args.LineageID, args.Cursor, args.Limit)
		if err != nil {
			return toolErrJSON(err.Error()), false
		}
		return mustJSON(page), false

	case "run_shell":
		var args struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		return r.toolRunShell(role, allowedSurfaces, args.Command), false

	case "write_file":
		var args struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		return r.toolWriteFile(allowedSurfaces, args.Path, args.Content), false

	case "edit_file":
		var args struct {
			Path    string `json:"path"`
			OldText string `json:"oldText"`
			NewText string `json:"newText"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return toolErrJSON("invalid arguments: " + err.Error()), false
		}
		return r.toolEditFile(allowedSurfaces, args.Path, args.OldText, args.NewText), false

	default:
		return toolErrJSON("unknown tool " + tc.Function.Name), false
	}
}

func (r *Runner) toolReadFile(rel string, offset, limit int) string {
	full, _, err := resolveReadPath(r.repoRoot, rel)
	if err != nil {
		return toolErrJSON(err.Error())
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return toolErrJSON(err.Error())
	}
	if len(data) > maxReadFileBytes && offset <= 0 && limit <= 0 {
		data = data[:maxReadFileBytes]
	}
	if offset > 0 || limit > 0 {
		lines := strings.Split(string(data), "\n")
		start := 0
		if offset > 1 {
			start = offset - 1
		}
		if start > len(lines) {
			start = len(lines)
		}
		end := len(lines)
		if limit > 0 && start+limit < end {
			end = start + limit
		}
		return strings.Join(lines[start:end], "\n")
	}
	return string(data)
}

func (r *Runner) toolListDir(rel string) string {
	if strings.TrimSpace(rel) == "" {
		rel = "."
	}
	full, _, err := resolveReadPath(r.repoRoot, rel)
	if err != nil {
		return toolErrJSON(err.Error())
	}
	entries, err := os.ReadDir(full)
	if err != nil {
		return toolErrJSON(err.Error())
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if name == ".git" || isSensitiveRelPath(name) {
			continue
		}
		kind := "file"
		if e.IsDir() {
			kind = "dir"
		}
		out = append(out, fmt.Sprintf("[%s] %s", kind, name))
		if len(out) >= maxDirEntries {
			break
		}
	}
	return strings.Join(out, "\n")
}

func (r *Runner) toolGrep(pattern, rel string) string {
	if strings.TrimSpace(pattern) == "" {
		return toolErrJSON("pattern must not be empty")
	}
	if strings.TrimSpace(rel) == "" {
		rel = "."
	}
	startFull, _, err := resolveReadPath(r.repoRoot, rel)
	if err != nil {
		return toolErrJSON(err.Error())
	}
	realRoot, err := filepath.EvalSymlinks(r.repoRoot)
	if err != nil {
		return toolErrJSON(err.Error())
	}

	var matches []string
	_ = filepath.WalkDir(startFull, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == ".ssh" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		relPath, err := filepath.Rel(realRoot, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(relPath)
		if isSensitiveRelPath(relSlash) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 512*1024 {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		lineNum := 0
		for scanner.Scan() {
			lineNum++
			line := scanner.Text()
			if strings.Contains(line, pattern) {
				matches = append(matches, fmt.Sprintf("%s:%d:%s", relSlash, lineNum, line))
				if len(matches) >= maxGrepMatches {
					return fs.SkipAll
				}
			}
		}
		return nil
	})
	return strings.Join(matches, "\n")
}

func (r *Runner) toolGlob(pattern, rel string) string {
	if strings.TrimSpace(pattern) == "" {
		return toolErrJSON("pattern must not be empty")
	}
	if strings.TrimSpace(rel) == "" {
		rel = "."
	}
	startFull, _, err := resolveReadPath(r.repoRoot, rel)
	if err != nil {
		return toolErrJSON(err.Error())
	}
	realRoot, err := filepath.EvalSymlinks(r.repoRoot)
	if err != nil {
		return toolErrJSON(err.Error())
	}

	var matches []string
	_ = filepath.WalkDir(startFull, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == ".ssh" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		relPath, err := filepath.Rel(realRoot, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(relPath)
		if isSensitiveRelPath(relSlash) {
			return nil
		}
		if matchGlob(pattern, relSlash) {
			matches = append(matches, relSlash)
			if len(matches) >= maxGlobMatches {
				return fs.SkipAll
			}
		}
		return nil
	})
	return strings.Join(matches, "\n")
}

func (r *Runner) toolRunShell(role string, allowedSurfaces []string, command string) string {
	if err := validateShellCommand(role, allowedSurfaces, r.repoRoot, command); err != nil {
		return toolErrJSON(err.Error())
	}
	shellHome, err := os.MkdirTemp("", "odd-agy-shell-home-*")
	if err != nil {
		return toolErrJSON(fmt.Sprintf("create isolated shell home: %v", err))
	}
	defer os.RemoveAll(shellHome)

	ctx, cancel := context.WithTimeout(context.Background(), defaultShellTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = r.repoRoot
	cmd.Env = sanitizedShellEnvForHome(shellHome)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	err = cmd.Run()
	out := buf.String()
	if len(out) > maxToolOutputBytes {
		out = out[:maxToolOutputBytes] + "\n...[truncated]"
	}

	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return toolErrJSON(err.Error())
		}
	}
	return mustJSON(map[string]any{
		"exitCode": exitCode,
		"output":   out,
	})
}

var allowedShellEnvVars = map[string]bool{
	"PATH": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"LANG": true, "TERM": true, "TZ": true, "GOPATH": true, "GOMODCACHE": true,
	"GOCACHE": true, "GOROOT": true, "NODE_ENV": true, "PNPM_HOME": true,
	"NO_COLOR": true, "CI": true, "TMPDIR": true,
}

func sanitizedShellEnv() []string {
	return sanitizedShellEnvForHome("")
}

func sanitizedShellEnvForHome(shellHome string) []string {
	gopath := strings.TrimSpace(os.Getenv("GOPATH"))
	if gopath == "" {
		gopath = strings.TrimSpace(build.Default.GOPATH)
	}
	gomodcache := strings.TrimSpace(os.Getenv("GOMODCACHE"))
	if gomodcache == "" && gopath != "" {
		if list := filepath.SplitList(gopath); len(list) > 0 && list[0] != "" {
			gomodcache = filepath.Join(list[0], "pkg", "mod")
		}
	}
	gocache := strings.TrimSpace(os.Getenv("GOCACHE"))
	if gocache == "" {
		if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
			gocache = filepath.Join(cacheDir, "go-build")
		}
	}
	goroot := strings.TrimSpace(os.Getenv("GOROOT"))
	if goroot == "" {
		goroot = strings.TrimSpace(build.Default.GOROOT)
	}

	out := make([]string, 0)
	seen := make(map[string]bool)
	for _, entry := range os.Environ() {
		if k, _, ok := strings.Cut(entry, "="); ok && (allowedShellEnvVars[k] || strings.HasPrefix(k, "LC_")) {
			out = append(out, entry)
			seen[k] = true
		}
	}

	targetHome := strings.TrimSpace(shellHome)
	if targetHome == "" {
		targetHome = filepath.Join(os.TempDir(), "odd-agy-shell-home-isolated")
	}
	out = append(out, "HOME="+targetHome)
	out = append(out, "XDG_CONFIG_HOME="+filepath.Join(targetHome, ".config"))

	for _, kv := range []struct {
		key string
		val string
	}{
		{"GOPATH", gopath},
		{"GOMODCACHE", gomodcache},
		{"GOCACHE", gocache},
		{"GOROOT", goroot},
	} {
		if !seen[kv.key] && kv.val != "" {
			out = append(out, kv.key+"="+kv.val)
		}
	}
	return out
}

func (r *Runner) toolWriteFile(allowedSurfaces []string, rel, content string) string {
	full, relSlash, err := resolveWritePath(r.repoRoot, allowedSurfaces, rel)
	if err != nil {
		return toolErrJSON(err.Error())
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return toolErrJSON(err.Error())
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		return toolErrJSON(err.Error())
	}
	return mustJSON(map[string]any{"written": relSlash, "bytes": len(content)})
}

func (r *Runner) toolEditFile(allowedSurfaces []string, rel, oldText, newText string) string {
	if oldText == "" {
		return toolErrJSON("oldText must not be empty")
	}
	full, relSlash, err := resolveWritePath(r.repoRoot, allowedSurfaces, rel)
	if err != nil {
		return toolErrJSON(err.Error())
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return toolErrJSON(err.Error())
	}
	text := string(data)
	count := strings.Count(text, oldText)
	if count == 0 {
		return toolErrJSON("oldText not found in " + relSlash)
	}
	if count > 1 {
		return toolErrJSON(fmt.Sprintf("oldText matched %d locations in %s; must be unique", count, relSlash))
	}
	updated := strings.Replace(text, oldText, newText, 1)
	if err := os.WriteFile(full, []byte(updated), 0o644); err != nil {
		return toolErrJSON(err.Error())
	}
	return mustJSON(map[string]any{"edited": relSlash})
}

// ParseAllowedSurfaces extracts paths/globs listed under `## Allowed edit surfaces`.
func ParseAllowedSurfaces(task string) []string {
	lines := strings.Split(task, "\n")
	inSection := false
	seenEntries := false
	var out []string
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "## ") {
			heading := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "## ")))
			if heading == "allowed edit surfaces" {
				inSection = true
				continue
			}
			if inSection {
				break
			}
		}
		if !inSection {
			continue
		}
		if trimmed == "" {
			if seenEntries {
				break
			}
			continue
		}
		isBullet := strings.HasPrefix(trimmed, "- ") ||
			strings.HasPrefix(trimmed, "* ") ||
			strings.HasPrefix(trimmed, "+ ")
		item := strings.TrimPrefix(trimmed, "- ")
		item = strings.TrimPrefix(item, "* ")
		item = strings.TrimPrefix(item, "+ ")
		item = strings.TrimSpace(item)
		item = strings.Trim(item, "`")
		item = strings.TrimSpace(item)
		if !isBullet && strings.ContainsAny(item, " \t") {
			if seenEntries {
				break
			}
			continue
		}
		if item == "" || strings.EqualFold(item, "none") {
			continue
		}
		seenEntries = true
		out = append(out, item)
	}
	return out
}

// ValidateAllowedSurfaces validates repo-relative paths/globs and rejects overly broad or escaping patterns.
func ValidateAllowedSurfaces(surfaces []string) ([]string, error) {
	if len(surfaces) == 0 {
		return nil, errors.New("at least one allowed edit surface is required")
	}
	out := make([]string, 0, len(surfaces))
	for _, raw := range surfaces {
		s := strings.TrimSpace(raw)
		s = strings.Trim(s, "`")
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, errors.New("empty surface pattern")
		}
		if filepath.IsAbs(s) || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "\\") || (len(s) >= 2 && s[1] == ':') {
			return nil, fmt.Errorf("surface %q must be repo-relative, not absolute", raw)
		}
		slash := filepath.ToSlash(s)
		slash = strings.TrimPrefix(slash, "./")
		if slash == "" || slash == "." || slash == "*" || slash == "**" || slash == "**/*" {
			return nil, fmt.Errorf("surface %q is too broad", raw)
		}
		for _, seg := range strings.Split(slash, "/") {
			if seg == ".." {
				return nil, fmt.Errorf("surface %q must not contain '..'", raw)
			}
		}
		if isSensitiveRelPath(slash) {
			return nil, fmt.Errorf("surface %q targets a restricted path", raw)
		}
		out = append(out, slash)
	}
	return out, nil
}

func resolveReadPath(repoRoot, raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("path must not be empty")
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") {
		return "", "", fmt.Errorf("path %q must be repo-relative", raw)
	}
	slash := filepath.ToSlash(trimmed)
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return "", "", fmt.Errorf("path %q escapes repository", raw)
		}
	}

	realRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolve repo root: %w", err)
	}
	realTarget, err := filepath.EvalSymlinks(filepath.Join(realRoot, filepath.FromSlash(slash)))
	if err != nil {
		return "", "", fmt.Errorf("resolve path %q: %w", raw, err)
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %q escapes repository root", raw)
	}
	relSlash := filepath.ToSlash(rel)
	if isSensitiveRelPath(relSlash) || isSensitiveRelPath(slash) {
		return "", "", fmt.Errorf("access to sensitive path %q is blocked", raw)
	}
	return realTarget, relSlash, nil
}

func resolveWritePath(repoRoot string, allowedSurfaces []string, raw string) (string, string, error) {
	if len(allowedSurfaces) == 0 {
		return "", "", errors.New("no allowed edit surfaces configured")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("path must not be empty")
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || (len(trimmed) >= 2 && trimmed[1] == ':') {
		return "", "", fmt.Errorf("path %q must be repo-relative", raw)
	}
	reqSlash := strings.TrimPrefix(filepath.ToSlash(trimmed), "./")
	for _, seg := range strings.Split(reqSlash, "/") {
		if seg == ".." {
			return "", "", fmt.Errorf("path %q escapes repository", raw)
		}
	}
	if isSensitiveRelPath(reqSlash) {
		return "", "", fmt.Errorf("writing to sensitive path %q is blocked", raw)
	}
	if !matchesAnySurface(allowedSurfaces, reqSlash) {
		return "", "", fmt.Errorf("path %q is outside Allowed edit surfaces %v", reqSlash, allowedSurfaces)
	}

	realRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolve repo root: %w", err)
	}

	joined := filepath.Join(realRoot, filepath.FromSlash(reqSlash))
	// Check if target exists (including dangling symlinks via Lstat).
	if info, lerr := os.Lstat(joined); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			realTarget, err := filepath.EvalSymlinks(joined)
			if err != nil {
				return "", "", fmt.Errorf("blocked symlink %q: %w", raw, err)
			}
			rel, err := filepath.Rel(realRoot, realTarget)
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return "", "", fmt.Errorf("symlink %q escapes repository root", raw)
			}
			realRel := filepath.ToSlash(rel)
			if isSensitiveRelPath(realRel) || !matchesAnySurface(allowedSurfaces, realRel) {
				return "", "", fmt.Errorf("symlink target %q is outside Allowed edit surfaces", realRel)
			}
			return realTarget, realRel, nil
		}
	}

	// Walk up to nearest existing ancestor to prevent parent-directory symlink escapes.
	ancestor := filepath.Dir(joined)
	var tail []string
	tail = append(tail, filepath.Base(joined))
	for {
		if _, err := os.Lstat(ancestor); err == nil {
			break
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", "", fmt.Errorf("cannot resolve ancestor for %q", raw)
		}
		tail = append([]string{filepath.Base(ancestor)}, tail...)
		ancestor = parent
	}

	realAncestor, err := filepath.EvalSymlinks(ancestor)
	if err != nil {
		return "", "", fmt.Errorf("resolve parent of %q: %w", raw, err)
	}
	relAnc, err := filepath.Rel(realRoot, realAncestor)
	if err != nil || relAnc == ".." || strings.HasPrefix(relAnc, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %q parent symlink escapes repository root", raw)
	}

	parts := append([]string{realAncestor}, tail...)
	finalPath := filepath.Join(parts...)
	finalRel, err := filepath.Rel(realRoot, finalPath)
	if err != nil || finalRel == "." || finalRel == ".." || strings.HasPrefix(finalRel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %q escapes repository root", raw)
	}
	finalRelSlash := filepath.ToSlash(finalRel)
	if isSensitiveRelPath(finalRelSlash) || !matchesAnySurface(allowedSurfaces, finalRelSlash) {
		return "", "", fmt.Errorf("resolved path %q is outside Allowed edit surfaces", finalRelSlash)
	}
	return finalPath, finalRelSlash, nil
}

func isSensitiveRelPath(slashPath string) bool {
	lower := strings.ToLower(strings.TrimPrefix(filepath.ToSlash(slashPath), "./"))
	base := filepath.Base(lower)
	if lower == ".git" || strings.HasPrefix(lower, ".git/") || strings.Contains(lower, "/.git/") {
		return true
	}
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	if lower == ".ssh" || strings.HasPrefix(lower, ".ssh/") || strings.Contains(lower, "/.ssh/") {
		return true
	}
	if lower == ".aws" || strings.HasPrefix(lower, ".aws/") || strings.Contains(lower, "/.aws/") {
		return true
	}
	if lower == ".config/odd-agy" || strings.HasPrefix(lower, ".config/odd-agy/") || strings.Contains(lower, "/.config/odd-agy/") {
		return true
	}
	switch base {
	case "id_rsa", "id_ed25519", "id_ecdsa", "id_dsa", ".netrc", ".npmrc", ".pypirc", "secrets.json":
		return true
	}
	ext := filepath.Ext(base)
	if ext == ".pem" || ext == ".key" || ext == ".p12" || ext == ".pfx" {
		return true
	}
	return false
}

func matchesAnySurface(surfaces []string, relSlash string) bool {
	for _, pat := range surfaces {
		if matchGlob(pat, relSlash) {
			return true
		}
	}
	return false
}

// matchGlob matches slash-separated paths supporting `**` recursive globs and `*` segment globs.
func matchGlob(pattern, target string) bool {
	patSegs := strings.Split(strings.Trim(filepath.ToSlash(pattern), "/"), "/")
	tgtSegs := strings.Split(strings.Trim(filepath.ToSlash(target), "/"), "/")
	return matchSegments(patSegs, tgtSegs)
}

func matchSegments(pat, tgt []string) bool {
	if len(pat) == 0 {
		return len(tgt) == 0
	}
	if pat[0] == "**" {
		// ** matches zero or more segments.
		for i := 0; i <= len(tgt); i++ {
			if matchSegments(pat[1:], tgt[i:]) {
				return true
			}
		}
		return false
	}
	if len(tgt) == 0 {
		return false
	}
	ok, err := filepath.Match(pat[0], tgt[0])
	if err != nil || !ok {
		return false
	}
	return matchSegments(pat[1:], tgt[1:])
}

func validateShellCommand(role string, allowedSurfaces []string, repoRoot, command string) error {
	return validateShellCommandDepth(role, allowedSurfaces, repoRoot, command, 0)
}

func validateShellCommandDepth(role string, allowedSurfaces []string, repoRoot, command string, depth int) error {
	if depth > 4 {
		return errors.New("blocked shell command: nesting depth exceeded")
	}
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return errors.New("command must not be empty")
	}

	// Quick block for well-known catastrophic/obfuscated forms before parsing.
	collapsed := strings.Join(strings.Fields(strings.ToLower(trimmed)), " ")
	for _, b := range []string{"mkfs", "dd if=", ":(){:|:&};:"} {
		if strings.Contains(collapsed, b) {
			return fmt.Errorf("blocked shell command containing %q", b)
		}
	}

	// Recursively validate command substitutions `...` and $(...).
	subs, err := extractCommandSubstitutions(trimmed)
	if err != nil {
		return err
	}
	for _, sub := range subs {
		if err := validateShellCommandDepth(role, allowedSurfaces, repoRoot, sub, depth+1); err != nil {
			return err
		}
	}

	realRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}

	segments, err := parseShellSegments(trimmed)
	if err != nil {
		return err
	}

	for _, seg := range segments {
		if err := validateShellSegment(role, allowedSurfaces, repoRoot, realRoot, seg, depth); err != nil {
			return err
		}
	}
	return nil
}

type shellTokenKind int

const (
	tokWord shellTokenKind = iota
	tokSep
	tokRedirWrite
	tokRedirRead
	tokRedirDup
)

type shellToken struct {
	kind   shellTokenKind
	val    string
	quoted bool
}

type shellRedir struct {
	op     string
	target string
}

type shellSegment struct {
	words  []string
	redirs []shellRedir
}

func extractCommandSubstitutions(s string) ([]string, error) {
	var subs []string
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && !inSingle && i+1 < len(s) {
			i++
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle {
			continue
		}
		if ch == '$' || ch == '`' {
			return nil, fmt.Errorf("blocked shell expansion %q", ch)
		}
		if ch == '`' {
			end := i + 1
			for end < len(s) {
				if s[end] == '\\' && end+1 < len(s) {
					end += 2
					continue
				}
				if s[end] == '`' {
					break
				}
				end++
			}
			if end >= len(s) {
				return nil, errors.New("unterminated backtick substitution in shell command")
			}
			subs = append(subs, s[i+1:end])
			i = end
			continue
		}
		if ch == '$' && i+1 < len(s) && s[i+1] == '(' {
			// Skip $(( arithmetic ))? Still harmless to parse, or handle paren depth.
			depth := 1
			j := i + 2
			subSingle := false
			subDouble := false
			for j < len(s) && depth > 0 {
				c := s[j]
				if c == '\\' && !subSingle && j+1 < len(s) {
					j += 2
					continue
				}
				if c == '\'' && !subDouble {
					subSingle = !subSingle
				} else if c == '"' && !subSingle {
					subDouble = !subDouble
				} else if !subSingle && !subDouble {
					if c == '(' {
						depth++
					} else if c == ')' {
						depth--
						if depth == 0 {
							break
						}
					}
				}
				j++
			}
			if depth != 0 {
				return nil, errors.New("unterminated $(...) substitution in shell command")
			}
			subs = append(subs, s[i+2:j])
			i = j
		}
	}
	return subs, nil
}

func tokenizeShell(s string) ([]shellToken, error) {
	var tokens []shellToken
	i := 0
	for i < len(s) {
		// Skip whitespace (except newline which separates commands).
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}

		// Operators.
		if s[i] == '\n' || s[i] == ';' {
			tokens = append(tokens, shellToken{kind: tokSep, val: string(s[i])})
			i++
			continue
		}
		if s[i] == '|' {
			if i+1 < len(s) && s[i+1] == '|' {
				tokens = append(tokens, shellToken{kind: tokSep, val: "||"})
				i += 2
			} else {
				tokens = append(tokens, shellToken{kind: tokSep, val: "|"})
				i++
			}
			continue
		}
		if s[i] == '&' {
			if i+1 < len(s) && s[i+1] == '&' {
				tokens = append(tokens, shellToken{kind: tokSep, val: "&&"})
				i += 2
				continue
			}
			if i+1 < len(s) && s[i+1] == '>' {
				if i+2 < len(s) && s[i+2] == '>' {
					tokens = append(tokens, shellToken{kind: tokRedirWrite, val: "&>>"})
					i += 3
				} else {
					tokens = append(tokens, shellToken{kind: tokRedirWrite, val: "&>"})
					i += 2
				}
				continue
			}
			tokens = append(tokens, shellToken{kind: tokSep, val: "&"})
			i++
			continue
		}

		// FD-prefixed redirections: 1>, 1>>, 2>, 2>>, 2>&1, 1>&2, 0<
		if (s[i] == '1' || s[i] == '2' || s[i] == '0') && i+1 < len(s) && (s[i+1] == '>' || s[i+1] == '<') {
			if s[i+1] == '>' {
				if i+3 < len(s) && s[i+2] == '&' && (s[i+3] >= '0' && s[i+3] <= '9') {
					tokens = append(tokens, shellToken{kind: tokRedirDup, val: s[i : i+4]})
					i += 4
					continue
				}
				if i+2 < len(s) && s[i+2] == '>' {
					tokens = append(tokens, shellToken{kind: tokRedirWrite, val: s[i : i+3]})
					i += 3
				} else {
					tokens = append(tokens, shellToken{kind: tokRedirWrite, val: s[i : i+2]})
					i += 2
				}
				continue
			}
			tokens = append(tokens, shellToken{kind: tokRedirRead, val: s[i : i+2]})
			i += 2
			continue
		}

		if s[i] == '>' {
			if i+2 < len(s) && s[i+1] == '&' && (s[i+2] >= '0' && s[i+2] <= '9') {
				tokens = append(tokens, shellToken{kind: tokRedirDup, val: s[i : i+3]})
				i += 3
				continue
			}
			if i+1 < len(s) && s[i+1] == '>' {
				tokens = append(tokens, shellToken{kind: tokRedirWrite, val: ">>"})
				i += 2
			} else {
				tokens = append(tokens, shellToken{kind: tokRedirWrite, val: ">"})
				i++
			}
			continue
		}
		if s[i] == '<' {
			if i+1 < len(s) && s[i+1] == '<' {
				tokens = append(tokens, shellToken{kind: tokRedirRead, val: "<<"})
				i += 2
			} else {
				tokens = append(tokens, shellToken{kind: tokRedirRead, val: "<"})
				i++
			}
			continue
		}

		// Read word.
		var buf strings.Builder
		inSingle := false
		inDouble := false
		quoted := false
		for i < len(s) {
			ch := s[i]
			if !inSingle && !inDouble {
				if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' ||
					ch == ';' || ch == '|' || ch == '&' || ch == '>' || ch == '<' {
					break
				}
			}
			if ch == '\\' && !inSingle {
				if i+1 < len(s) {
					buf.WriteByte(s[i+1])
					i += 2
					continue
				}
			}
			if ch == '\'' && !inDouble {
				inSingle = !inSingle
				quoted = true
				i++
				continue
			}
			if ch == '"' && !inSingle {
				inDouble = !inDouble
				quoted = true
				i++
				continue
			}
			buf.WriteByte(ch)
			i++
		}
		if inSingle || inDouble {
			return nil, errors.New("unterminated quote in shell command")
		}
		tokens = append(tokens, shellToken{kind: tokWord, val: buf.String(), quoted: quoted})
	}
	return tokens, nil
}

func parseShellSegments(command string) ([]shellSegment, error) {
	tokens, err := tokenizeShell(command)
	if err != nil {
		return nil, err
	}
	var segments []shellSegment
	var cur shellSegment
	for i := 0; i < len(tokens); i++ {
		tk := tokens[i]
		switch tk.kind {
		case tokSep:
			if len(cur.words) > 0 || len(cur.redirs) > 0 {
				segments = append(segments, cur)
				cur = shellSegment{}
			}
		case tokRedirDup:
			// Safe fd duplication like 2>&1.
		case tokRedirWrite:
			if i+1 >= len(tokens) || tokens[i+1].kind != tokWord {
				return nil, fmt.Errorf("redirection %q missing target", tk.val)
			}
			cur.redirs = append(cur.redirs, shellRedir{op: tk.val, target: tokens[i+1].val})
			i++
		case tokRedirRead:
			if i+1 < len(tokens) && tokens[i+1].kind == tokWord {
				// Validate read redirection targets unless heredoc delimiter (<<).
				if tk.val != "<<" {
					cur.words = append(cur.words, tokens[i+1].val)
				}
				i++
			}
		case tokWord:
			cur.words = append(cur.words, tk.val)
		}
	}
	if len(cur.words) > 0 || len(cur.redirs) > 0 {
		segments = append(segments, cur)
	}
	return segments, nil
}

func validateShellSegment(role string, allowedSurfaces []string, repoRoot, realRoot string, seg shellSegment, depth int) error {
	// 1. Validate redirection write targets.
	for _, rd := range seg.redirs {
		if err := validateShellWriteTarget(role, allowedSurfaces, repoRoot, realRoot, rd.target); err != nil {
			return err
		}
	}

	if len(seg.words) == 0 {
		return nil
	}

	// 2. Reject leading VAR=VALUE assignments and unwrap `command` prefix.
	idx := 0
	for idx < len(seg.words) && filepath.Base(seg.words[idx]) == "command" {
		idx++
		for idx < len(seg.words) && strings.HasPrefix(seg.words[idx], "-") {
			idx++
		}
	}
	if idx >= len(seg.words) {
		return nil
	}
	if isEnvAssignment(seg.words[idx]) {
		return fmt.Errorf("blocked shell variable assignment %q", seg.words[idx])
	}

	cmdWord := seg.words[idx]
	cmdBase := filepath.Base(cmdWord)
	args := seg.words[idx+1:]

	switch cmdBase {
	case "sh", "bash", "zsh", "dash", "ksh", "fish", "ash", "csh", "tcsh",
		"eval", "source", ".", "exec",
		"awk", "gawk", "mawk", "nawk", "xargs", "perl", "sed",
		"env", "printenv", "set", "export", "declare":
		return fmt.Errorf("blocked shell command %q", cmdBase)
	}

	// 3. Git subcommand & global-flag enforcement.
	if cmdBase == "git" {
		if err := validateGitInvocation(repoRoot, realRoot, args); err != nil {
			return err
		}
	}

	// 4. Write/mutation commands.
	if err := validateMutatingCommand(role, allowedSurfaces, repoRoot, realRoot, cmdBase, args); err != nil {
		return err
	}

	// 5. Inspect all arguments (and command word itself) for outside-root paths or sensitive files.
	if err := validateShellArgPath(repoRoot, realRoot, cmdWord, false); err != nil {
		return err
	}
	for i, a := range args {
		if isPatternOrScriptArg(cmdBase, args, i) {
			continue
		}
		if err := validateShellArgPath(repoRoot, realRoot, a, false); err != nil {
			return err
		}
	}
	return nil
}

func isPatternOrScriptArg(cmdBase string, args []string, idx int) bool {
	switch cmdBase {
	case "sed", "grep", "egrep", "fgrep", "rg", "awk":
	default:
		return false
	}
	hasExprFlag := false
	firstNonFlag := -1
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-e" || a == "--expression" || a == "-f" || a == "--file" || a == "--regexp" {
			hasExprFlag = true
			if (a == "-e" || a == "--expression" || a == "--regexp") && i+1 == idx {
				return true
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if firstNonFlag == -1 {
			firstNonFlag = i
		}
	}
	return !hasExprFlag && idx == firstNonFlag
}

func isEnvAssignment(w string) bool {
	eq := strings.IndexByte(w, '=')
	if eq <= 0 {
		return false
	}
	name := w[:eq]
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func isBlockedGitExecFlag(a string) bool {
	for _, p := range []string{"--config-env", "--exec-path", "--upload-pack", "--receive-pack"} {
		if a == p || strings.HasPrefix(a, p+"=") {
			return true
		}
	}
	return false
}

func validateGitInvocation(repoRoot, realRoot string, args []string) error {
	valueFlags := map[string]bool{
		"-C":             true,
		"--git-dir":      true,
		"--work-tree":    true,
		"--namespace":    true,
		"--super-prefix": true,
	}

	i := 0
	var subcmd string
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			if i < len(args) {
				subcmd = args[i]
				i++
			}
			break
		}
		if a == "-c" || strings.HasPrefix(a, "-c") || isBlockedGitExecFlag(a) {
			return fmt.Errorf("blocked git flag %q", a)
		}
		if valueFlags[a] {
			if i+1 >= len(args) {
				return fmt.Errorf("git global flag %q missing value", a)
			}
			val := args[i+1]
			if a == "-C" || a == "--git-dir" || a == "--work-tree" {
				if err := checkPathContainment(repoRoot, realRoot, val, false); err != nil {
					return fmt.Errorf("blocked git %s target %q: %w", a, val, err)
				}
			}
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-C") && len(a) > 2 {
			dir := a[2:]
			if err := checkPathContainment(repoRoot, realRoot, dir, false); err != nil {
				return fmt.Errorf("blocked git -C target %q: %w", dir, err)
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "--git-dir=") || strings.HasPrefix(a, "--work-tree=") {
			dir := a[strings.IndexByte(a, '=')+1:]
			if err := checkPathContainment(repoRoot, realRoot, dir, false); err != nil {
				return fmt.Errorf("blocked git directory flag %q: %w", a, err)
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		subcmd = a
		i++
		break
	}

	rest := args[i:]
	for _, r := range rest {
		if r == "--" {
			break
		}
		if isBlockedGitExecFlag(r) || (strings.EqualFold(subcmd, "clone") && (r == "-c" || strings.HasPrefix(r, "-c") || r == "--config" || strings.HasPrefix(r, "--config="))) {
			return fmt.Errorf("blocked git flag %q", r)
		}
	}
	switch strings.ToLower(subcmd) {
	case "commit", "push", "rebase", "restore":
		return fmt.Errorf("blocked git subcommand %q", subcmd)
	case "reset":
		for _, r := range rest {
			if r == "--hard" {
				return errors.New("blocked git reset --hard")
			}
		}
	case "clean":
		for _, r := range rest {
			if r == "--force" || (strings.HasPrefix(r, "-") && !strings.HasPrefix(r, "--") && strings.Contains(r, "f")) {
				return errors.New("blocked git clean -f")
			}
		}
	case "checkout":
		for _, r := range rest {
			if r == "--" {
				return errors.New("blocked git checkout --")
			}
		}
	}
	return nil
}

func validateMutatingCommand(role string, allowedSurfaces []string, repoRoot, realRoot, cmdBase string, args []string) error {
	switch cmdBase {
	case "tee":
		for _, a := range args {
			if strings.HasPrefix(a, "-") && a != "-" {
				continue
			}
			if err := validateShellWriteTarget(role, allowedSurfaces, repoRoot, realRoot, a); err != nil {
				return err
			}
		}
	case "touch", "rm", "rmdir", "mkdir", "truncate":
		if cmdBase == "rm" {
			hasRecursive := false
			hasForce := false
			for _, a := range args {
				if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
					if strings.ContainsAny(a, "rR") {
						hasRecursive = true
					}
					if strings.Contains(a, "f") {
						hasForce = true
					}
				} else if a == "--recursive" {
					hasRecursive = true
				} else if a == "--force" {
					hasForce = true
				}
			}
			for _, a := range args {
				if strings.HasPrefix(a, "-") {
					continue
				}
				if hasRecursive && hasForce && (a == "/" || a == "~" || a == "*" || a == "/*") {
					return fmt.Errorf("blocked destructive rm -rf %q", a)
				}
			}
		}
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			if err := validateShellWriteTarget(role, allowedSurfaces, repoRoot, realRoot, a); err != nil {
				return err
			}
		}
	case "chmod", "chown":
		// First non-flag arg is mode/owner; remaining non-flag args are targets.
		seenSpec := false
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			if !seenSpec {
				seenSpec = true
				continue
			}
			if err := validateShellWriteTarget(role, allowedSurfaces, repoRoot, realRoot, a); err != nil {
				return err
			}
		}
	case "sed":
		inPlace := false
		var targets []string
		sawScript := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--in-place" || strings.HasPrefix(a, "--in-place=") || a == "-i" || strings.HasPrefix(a, "-i") ||
				(strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "i")) {
				inPlace = true
				continue
			}
			if a == "-e" || a == "-f" || a == "--expression" || a == "--file" {
				sawScript = true
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			if !sawScript {
				sawScript = true
				continue
			}
			targets = append(targets, a)
		}
		if inPlace {
			for _, tgt := range targets {
				if err := validateShellWriteTarget(role, allowedSurfaces, repoRoot, realRoot, tgt); err != nil {
					return err
				}
			}
		}
	case "perl":
		inPlace := false
		var targets []string
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "-e" || a == "-E" {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				if !strings.HasPrefix(a, "--") && strings.Contains(a, "i") {
					inPlace = true
				}
				continue
			}
			targets = append(targets, a)
		}
		if inPlace {
			for _, tgt := range targets {
				if err := validateShellWriteTarget(role, allowedSurfaces, repoRoot, realRoot, tgt); err != nil {
					return err
				}
			}
		}
	case "mv", "cp", "install", "ln":
		var targets []string
		explicitDest := ""
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "-t" && i+1 < len(args) {
				explicitDest = args[i+1]
				i++
				continue
			}
			if strings.HasPrefix(a, "--target-directory=") {
				explicitDest = strings.TrimPrefix(a, "--target-directory=")
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			targets = append(targets, a)
		}
		if explicitDest != "" {
			if err := validateShellWriteTarget(role, allowedSurfaces, repoRoot, realRoot, explicitDest); err != nil {
				return err
			}
		}
		if cmdBase == "mv" {
			// mv mutates both source and destination.
			for _, tgt := range targets {
				if err := validateShellWriteTarget(role, allowedSurfaces, repoRoot, realRoot, tgt); err != nil {
					return err
				}
			}
		} else if len(targets) >= 2 {
			dest := targets[len(targets)-1]
			if err := validateShellWriteTarget(role, allowedSurfaces, repoRoot, realRoot, dest); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateShellWriteTarget(role string, allowedSurfaces []string, repoRoot, realRoot, target string) error {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return errors.New("empty shell write target")
	}
	if trimmed == "/dev/null" {
		return nil
	}
	if err := checkPathContainment(repoRoot, realRoot, trimmed, false); err != nil {
		return err
	}
	resolved, _, err := resolveShellTarget(repoRoot, realRoot, trimmed)
	if err != nil {
		return err
	}
	if isSensitiveResolvedPath(realRoot, resolved) {
		return fmt.Errorf("blocked shell write to sensitive path %q", target)
	}
	if !isWriterRole(role) {
		return fmt.Errorf("shell write/mutation to workspace path %q is not permitted for role %q", target, role)
	}
	rel, err := filepath.Rel(realRoot, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("shell write target %q escapes repository root", target)
	}
	relSlash := filepath.ToSlash(rel)
	if !matchesAnySurface(allowedSurfaces, relSlash) {
		return fmt.Errorf("shell write target %q is outside Allowed edit surfaces %v", relSlash, allowedSurfaces)
	}
	return nil
}

func validateShellArgPath(repoRoot, realRoot, tok string, allowTemp bool) error {
	if tok == "" {
		return nil
	}
	// Block home directory shortcuts and $HOME.
	if tok == "~" || strings.HasPrefix(tok, "~/") || strings.Contains(tok, "$HOME") || strings.Contains(tok, "${HOME}") {
		return fmt.Errorf("blocked shell reference outside repository: %q", tok)
	}
	if strings.HasPrefix(tok, "http://") || strings.HasPrefix(tok, "https://") {
		return nil
	}
	if strings.HasPrefix(tok, "file://") {
		tok = strings.TrimPrefix(tok, "file://")
	}
	// Inspect flag=value values if the flag carries a path-like value.
	if strings.HasPrefix(tok, "-") {
		if eq := strings.IndexByte(tok, '='); eq >= 0 {
			val := tok[eq+1:]
			return validateShellArgPath(repoRoot, realRoot, val, allowTemp)
		}
		return nil
	}

	if !looksLikePath(repoRoot, tok) {
		if isSensitiveRelPath(tok) {
			return fmt.Errorf("blocked shell command referencing sensitive file %q", tok)
		}
		return nil
	}

	return checkPathContainment(repoRoot, realRoot, tok, allowTemp)
}

func looksLikePath(repoRoot, tok string) bool {
	if tok == "." || tok == ".." || tok == "/dev/null" {
		return true
	}
	if strings.HasPrefix(tok, "// ") && !strings.Contains(tok, "..") {
		if _, err := os.Lstat(tok); err != nil {
			return false
		}
	}
	if strings.HasPrefix(tok, "/") || strings.HasPrefix(tok, "./") || strings.HasPrefix(tok, "../") || strings.Contains(tok, "/") || strings.Contains(tok, "\\") {
		// Distinguish common Go import paths like github.com/a/b if not starting with /, ./, ../
		if !strings.HasPrefix(tok, "/") && !strings.HasPrefix(tok, "./") && !strings.HasPrefix(tok, "../") && !strings.Contains(tok, "..") {
			if _, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(tok))); err != nil && !isSensitiveRelPath(tok) {
				// If it has a domain-like first segment (e.g. github.com/...) and doesn't exist locally, treat as non-path.
				first := strings.SplitN(tok, "/", 2)[0]
				if strings.Contains(first, ".") && !strings.HasPrefix(first, ".") {
					return false
				}
			}
		}
		return true
	}
	if strings.Contains(tok, "..") {
		return true
	}
	if isSensitiveRelPath(tok) {
		return true
	}
	if _, err := os.Lstat(filepath.Join(repoRoot, tok)); err == nil {
		return true
	}
	return false
}

func checkPathContainment(repoRoot, realRoot, rawPath string, allowTemp bool) error {
	if rawPath == "/dev/null" {
		return nil
	}
	if rawPath == "~" || strings.HasPrefix(rawPath, "~/") {
		return fmt.Errorf("path %q escapes repository root", rawPath)
	}
	cleanInput := rawPath
	if cleanInput == "./..." {
		cleanInput = "."
	} else if strings.HasSuffix(cleanInput, "/...") {
		cleanInput = strings.TrimSuffix(cleanInput, "/...")
	}

	if isSensitiveRelPath(cleanInput) {
		return fmt.Errorf("blocked shell access to sensitive path %q", rawPath)
	}

	resolved, hasTraversal, err := resolveShellTarget(repoRoot, realRoot, cleanInput)
	if err != nil {
		return err
	}
	if isSensitiveResolvedPath(realRoot, resolved) {
		return fmt.Errorf("blocked shell access to sensitive path %q", rawPath)
	}
	if isWithinDir(realRoot, resolved) {
		return nil
	}
	if !hasTraversal && allowTemp && isAllowedTempPath(resolved) {
		return nil
	}
	return fmt.Errorf("blocked shell access outside repository root: %q", rawPath)
}

func resolveShellTarget(repoRoot, realRoot, rawPath string) (string, bool, error) {
	slash := filepath.ToSlash(strings.TrimSpace(rawPath))
	hasDotDot := false
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			hasDotDot = true
			break
		}
	}

	var candidate string
	if filepath.IsAbs(rawPath) {
		candidate = filepath.Clean(rawPath)
	} else {
		candidate = filepath.Clean(filepath.Join(realRoot, filepath.FromSlash(slash)))
	}

	resolved, err := evalSymlinksBestEffort(candidate, 0)
	if err != nil {
		return "", hasDotDot, fmt.Errorf("resolve path %q: %w", rawPath, err)
	}
	// Traversal escaping realRoot is always flagged even if realRoot is inside os.TempDir().
	escapedByDotDot := hasDotDot && !isWithinDir(realRoot, resolved)
	return resolved, escapedByDotDot, nil
}

func evalSymlinksBestEffort(path string, depth int) (string, error) {
	if depth > 16 {
		return "", errors.New("too many symlinks")
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved), nil
	}

	// If path itself is a dangling symlink, follow its link target manually.
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		target, rerr := os.Readlink(path)
		if rerr != nil {
			return "", rerr
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		return evalSymlinksBestEffort(filepath.Clean(target), depth+1)
	}

	// Walk up to nearest existing ancestor.
	cur := filepath.Clean(path)
	var tail []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(path), nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}

	resolvedAnc, err := evalSymlinksBestEffort(cur, depth+1)
	if err != nil {
		return "", err
	}
	parts := append([]string{resolvedAnc}, tail...)
	return filepath.Clean(filepath.Join(parts...)), nil
}

func isWithinDir(dir, target string) bool {
	rel, err := filepath.Rel(dir, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func isAllowedTempPath(resolved string) bool {
	for _, base := range []string{"/tmp", "/var/tmp", os.TempDir()} {
		if strings.TrimSpace(base) == "" {
			continue
		}
		resolvedBase, err := evalSymlinksBestEffort(base, 0)
		if err != nil {
			resolvedBase = filepath.Clean(base)
		}
		if isWithinDir(resolvedBase, resolved) {
			return true
		}
	}
	return false
}

func isSensitiveResolvedPath(realRoot, resolved string) bool {
	if isWithinDir(realRoot, resolved) {
		if rel, err := filepath.Rel(realRoot, resolved); err == nil {
			return isSensitiveRelPath(filepath.ToSlash(rel))
		}
	}
	return isSensitiveRelPath(filepath.ToSlash(resolved))
}

func (r *Runner) buildSystemPrompt(role string, surfaces []string, lineageID string) string {
	return r.buildSystemPromptWithBudget(role, surfaces, lineageID, r.resolveMaxReviewFileReads(0))
}

// buildSystemPromptWithBudget renders the system prompt with an explicit effective
// read_review_file budget so a per-call temporary override is advertised verbatim.
func (r *Runner) buildSystemPromptWithBudget(role string, surfaces []string, lineageID string, maxFileReads int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the external %s agent for odd-agy.\n", role)
	b.WriteString("Use only the provided tools within the repository sandbox. ")
	b.WriteString("Never attempt to access secrets, .env, .ssh, or run git commit/git push.\n")
	if isReviewRole(role) {
		if r != nil && r.reviewHost != nil {
			b.WriteString("Inspect frozen candidate snapshots exclusively via read_review_scope (never access the live worktree).\n")
			b.WriteString("Submit your structured verdict directly via submit_review_findings once all snapshot pages have been read.\n")
			if _, hasBlockers := r.reviewHost.(ReviewBlockerHost); hasBlockers && strings.TrimSpace(role) == "review-refuter" {
				b.WriteString("Use read_review_blockers to fetch the exact pending severe blockers before deciding verdicts.\n")
			}
			if _, hasDiffScope := r.reviewHost.(ReviewDiffScopeHost); hasDiffScope {
				b.WriteString("read_review_scope defaults to diff-first pages: each file carries its Diff plus totalLines metadata instead of the full frozen Content.\n")
			}
			if _, hasFileRange := r.reviewHost.(ReviewFileRangeHost); hasFileRange {
				b.WriteString("Call read_review_file(path, startLine, endLine) whenever a diff hunk or blocker needs surrounding frozen snapshot context.\n")
				fileBudget := r.resolveMaxReviewFileReads(maxFileReads)
				fmt.Fprintf(&b, "You have a hard budget of at most %d read_review_file calls for this review; once exhausted (or in the final closing turns), only submit_review_findings remains available. Batch your most critical range reads within that budget and call submit_review_findings promptly.\n", fileBudget)
			}
			if lineageID != "" {
				fmt.Fprintf(&b, "Bound lineageId: %s\n", lineageID)
			}
		} else {
			b.WriteString("Inspect frozen candidate snapshots exclusively via odd_review_scope.\n")
		}
	}
	if len(surfaces) > 0 {
		fmt.Fprintf(&b, "Allowed edit surfaces: %s\n", strings.Join(surfaces, ", "))
	}
	if isReviewRole(role) {
		if body := r.reviewRoleContract(role); body != "" {
			b.WriteString("\n## Role Contract\n")
			b.WriteString(body)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// reviewRoleContract loads the role markdown contract body (frontmatter stripped) from the
// workspace, falling back to the embedded asset copy when the workspace file is absent.
func (r *Runner) reviewRoleContract(role string) string {
	relPath, ok := config.RoleAgentRelPath(strings.TrimSpace(role))
	if !ok {
		return ""
	}
	if r != nil && strings.TrimSpace(r.repoRoot) != "" {
		if realTarget, _, err := resolveReadPath(r.repoRoot, relPath); err == nil {
			if data, readErr := os.ReadFile(realTarget); readErr == nil {
				if _, body, fmErr := assets.ParseFrontmatter(data); fmErr == nil && strings.TrimSpace(body) != "" {
					return strings.TrimSpace(body)
				}
			}
		}
	}
	embeddedRel := strings.TrimPrefix(relPath, ".agents/")
	agents, err := assets.Agents()
	if err != nil {
		return ""
	}
	for _, af := range agents {
		if af.RelPath != embeddedRel {
			continue
		}
		if _, body, fmErr := assets.ParseFrontmatter(af.Content); fmErr == nil && strings.TrimSpace(body) != "" {
			return strings.TrimSpace(body)
		}
	}
	return ""
}

var reLineageID = regexp.MustCompile(`\breview-[0-9a-f]+\b`)

func extractLineageID(task string) string {
	return reLineageID.FindString(task)
}

func mapReviewRoleToLens(role string) (string, bool) {
	switch strings.TrimSpace(role) {
	case "review-risk":
		return rdd.LensRisk, true
	case "review-resilience":
		return rdd.LensResilience, true
	case "review-readability":
		return rdd.LensReadability, true
	case "review-reliability":
		return rdd.LensReliability, true
	case "review-refuter":
		return rdd.LensRefuter, true
	default:
		return "", false
	}
}

func isWriterRole(role string) bool {
	return role == "worker" || role == "jd-fix-agent"
}

func isReviewRole(role string) bool {
	return strings.HasPrefix(role, "review-")
}

func isShellRole(role string) bool {
	return role == "verify" || role == "jd-judge-a" || role == "jd-judge-b" || isWriterRole(role)
}

func validateTaskID(taskID string) error {
	trimmed := strings.TrimSpace(taskID)
	if trimmed == "" || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\") {
		return fmt.Errorf("invalid taskId %q", taskID)
	}
	return nil
}

func newTaskID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate task id: %w", err)
	}
	return "task-" + hex.EncodeToString(buf[:]), nil
}

func toolErrJSON(msg string) string {
	return mustJSON(map[string]string{"error": msg})
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"error":"marshal failed"}`
	}
	return string(b)
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339)
}
