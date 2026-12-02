package rdd

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Nathanael-Huaman/odd-agy/internal/config"
)

const (
	defaultCorrectionBudget = 1
	defaultScopeLimit       = 20
	// defaultScopeMaxBytes bounds the cumulative diff+content payload of a single
	// ScopePage so a reviewer never receives an unbounded context blow-up.
	defaultScopeMaxBytes = 128 * 1024
	// defaultFileRangeLines is the default number of lines ReadFileRange returns when
	// the caller does not request an explicit range.
	defaultFileRangeLines = 250
	// maxFileRangeLines hard-caps a single ReadFileRange response.
	maxFileRangeLines = 400
	// defaultFileRangeMaxBytes hard-caps the byte size of a single ReadFileRange response.
	defaultFileRangeMaxBytes = 64 * 1024
	// fileRangeTruncationMarker terminates a single line entry that had to be truncated
	// because that one line alone exceeded defaultFileRangeMaxBytes.
	fileRangeTruncationMarker = "...[truncated]"
	maxEscalationReasonByte   = 500
)

type persistedLineage struct {
	LineageStatus
	BaseRef            string   `json:"baseRef,omitempty"`
	CommittedOnly      bool     `json:"committedOnly"`
	UntrackedScope     string   `json:"untrackedScope,omitempty"`
	IntendedUntracked  []string `json:"intendedUntracked,omitempty"`
	RequestContextHash string   `json:"requestContextHash,omitempty"`
	ManifestFileSHA256 string   `json:"manifestFileSha256"`
	// ScopeCoveredUpTo tracks the exact contiguous file index ([0, ScopeCoveredUpTo))
	// that has been delivered through Scope, so ScopeFullyRead can never be earned by
	// re-reading already-seen pages.
	ScopeCoveredUpTo int `json:"scopeCoveredUpTo,omitempty"`
}

type consumedDigests struct {
	Digests map[string]string `json:"digests"` // candidateDigest -> lineageId
}

// Engine manages per-repository RDD mode, risk assessment, and frozen-snapshot review lineages.
type Engine struct {
	mu       sync.Mutex
	repoRoot string
}

// NewEngine creates an RDD Engine rooted at repoRoot.
func NewEngine(repoRoot string) *Engine {
	return &Engine{repoRoot: repoRoot}
}

// Mode reads or updates the project-scoped RDDEnabled flag in .agents/odd/config.json.
func (e *Engine) Mode(action string) (ModeResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	cfg, err := config.LoadConfig(e.repoRoot)
	if err != nil {
		return ModeResult{}, err
	}

	switch action {
	case "status":
	case "enable":
		cfg.RDDEnabled = true
		if err := config.SaveConfig(e.repoRoot, cfg); err != nil {
			return ModeResult{}, err
		}
	case "disable":
		cfg.RDDEnabled = false
		if err := config.SaveConfig(e.repoRoot, cfg); err != nil {
			return ModeResult{}, err
		}
	default:
		return ModeResult{}, fmt.Errorf("invalid mode action %q: must be status, enable, or disable", action)
	}

	return ModeResult{
		RDDEnabled: cfg.RDDEnabled,
		ConfigPath: config.ConfigPath(e.repoRoot),
	}, nil
}

// Assess evaluates candidate risk and review readiness without mutating RDD state.
func (e *Engine) Assess(req AssessRequest) (AssessResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err := validateEscalation(req.Escalate); err != nil {
		return AssessResult{}, err
	}
	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return AssessResult{}, err
	}
	cfg, err := config.LoadConfig(e.repoRoot)
	if err != nil {
		return AssessResult{}, err
	}
	snap, err := collectCandidate(e.repoRoot, req.BaseRef, req.CommittedOnly, req.UntrackedScope, req.IntendedUntracked)
	if err != nil {
		return AssessResult{}, err
	}

	nativeRisk, reason := classifyRisk(snap)
	if nativeRisk != RiskHigh {
		for _, f := range snap.Files {
			if isSensitiveScopePath(f.Path) {
				nativeRisk = RiskHigh
				reason = fmt.Sprintf("sensitive/credential path changed: %s", f.Path)
				break
			}
		}
	}
	effectiveRisk := nativeRisk
	independentVerifier := false
	if req.Escalate != nil {
		effectiveRisk = RiskHigh
		independentVerifier = true
	}

	alreadyApproved, err := e.isDigestConsumed(gitDir, snap.CandidateDigest)
	if err != nil {
		return AssessResult{}, err
	}

	var reviewDue bool
	var reviewDueReason string
	if !cfg.RDDEnabled {
		reviewDue = false
		reviewDueReason = "rdd is disabled for this project"
	} else if req.Escalate != nil {
		reviewDue = true
		reviewDueReason = fmt.Sprintf("escalated (item %d): %s", req.Escalate.Item, strings.TrimSpace(req.Escalate.Reason))
	} else if alreadyApproved {
		reviewDue = false
		reviewDueReason = "candidate digest already approved and acknowledged"
	} else if effectiveRisk == RiskMedium || effectiveRisk == RiskHigh {
		reviewDue = true
		reviewDueReason = reason
	} else {
		reviewDue = false
		reviewDueReason = reason
	}

	return AssessResult{
		RDDEnabled:          cfg.RDDEnabled,
		Risk:                effectiveRisk,
		NativeRisk:          nativeRisk,
		ReviewDue:           reviewDue,
		ReviewDueReason:     reviewDueReason,
		ChangedPaths:        snap.ChangedPaths,
		UntrackedFiles:      snap.UntrackedFiles,
		ChangedLines:        snap.ChangedLines,
		IndependentVerifier: independentVerifier,
		CandidateDigest:     snap.CandidateDigest,
		AlreadyApproved:     alreadyApproved,
	}, nil
}

// Start freezes the exact candidate snapshot and creates a lineage awaiting human consent.
func (e *Engine) Start(req StartRequest) (StartResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	cfg, err := config.LoadConfig(e.repoRoot)
	if err != nil {
		return StartResult{}, err
	}
	if !cfg.RDDEnabled {
		return StartResult{}, errors.New("rdd is disabled for this project; enable it before starting a review")
	}

	lenses, err := validateLenses(req.Lenses)
	if err != nil {
		return StartResult{}, err
	}
	lensesReason := strings.TrimSpace(req.LensesReason)
	if lensesReason == "" {
		return StartResult{}, errors.New("lensesReason must not be empty")
	}

	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return StartResult{}, err
	}
	normScope, normIntended, err := normalizeUntrackedSelection(e.repoRoot, req.UntrackedScope, req.IntendedUntracked)
	if err != nil {
		return StartResult{}, err
	}
	snap, err := collectCandidate(e.repoRoot, req.BaseRef, req.CommittedOnly, normScope, normIntended)
	if err != nil {
		return StartResult{}, err
	}

	var reqCtxBytes []byte
	var reqCtxHash string
	if strings.TrimSpace(req.RequestContextPath) != "" {
		reqCtxPath, err := resolveRequestContextPath(e.repoRoot, req.RequestContextPath)
		if err != nil {
			return StartResult{}, err
		}
		reqCtxBytes, err = os.ReadFile(reqCtxPath)
		if err != nil {
			return StartResult{}, fmt.Errorf("read requestContextPath %q: %w", req.RequestContextPath, err)
		}
		reqCtxHash = sha256Hex(reqCtxBytes)
	}

	lineageID, err := newLineageID()
	if err != nil {
		return StartResult{}, err
	}

	manifest, manifestFileHash, err := freezeSnapshot(gitDir, lineageID, 1, req.BaseRef, req.CommittedOnly, normScope, normIntended, lenses, lensesReason, reqCtxHash, reqCtxBytes, snap)
	if err != nil {
		return StartResult{}, err
	}

	forecast := e.buildForecast(lenses)
	consentBinding := computeConsentBinding(lineageID, manifest.ManifestSHA256, snap.CandidateDigest)

	now := nowUTC()
	st := persistedLineage{
		LineageStatus: LineageStatus{
			LineageID:        lineageID,
			Status:           StatusConsentRequired,
			Revision:         1,
			ManifestSHA256:   manifest.ManifestSHA256,
			CandidateDigest:  snap.CandidateDigest,
			Lenses:           append([]string(nil), lenses...),
			LensesReason:     lensesReason,
			PendingLenses:    append([]string(nil), lenses...),
			CompletedLenses:  []string{},
			Advisories:       []Finding{},
			Blockers:         []Finding{},
			CorrectionBudget: defaultCorrectionBudget,
			CorrectionsUsed:  0,
			Authority:        AuthorityPending,
			ConsentBinding:   consentBinding,
			Forecast:         cloneForecast(&forecast),
			NextAction:       "answer_consent",
			CreatedAt:        now,
			UpdatedAt:        now,
		},
		BaseRef:            req.BaseRef,
		CommittedOnly:      req.CommittedOnly,
		UntrackedScope:     normScope,
		IntendedUntracked:  append([]string(nil), normIntended...),
		RequestContextHash: reqCtxHash,
		ManifestFileSHA256: manifestFileHash,
	}

	if err := saveLineage(gitDir, st); err != nil {
		return StartResult{}, err
	}

	return StartResult{
		LineageID:       lineageID,
		ManifestSHA256:  manifest.ManifestSHA256,
		CandidateDigest: snap.CandidateDigest,
		ConsentRequired: true,
		ConsentPrompt:   fmt.Sprintf("Review lineage %s frozen (%d files, sha256=%s). Explain the risk tier, trigger reason, lenses/forecast, and granted vs declined effect to the human, ask via ask_question with choices \"granted\" and \"declined\", then call odd_review_consent with their literal answer and consentBinding.", lineageID, len(manifest.Files), manifest.ManifestSHA256),
		ConsentBinding:  consentBinding,
		Forecast:        cloneForecast(&forecast),
		NextAction:      "answer_consent",
	}, nil
}

// AnswerConsent records the human decision ("granted" or "declined") on a frozen lineage
// for legacy callers that omit a consentBinding.
func (e *Engine) AnswerConsent(lineageID, answer string) (LineageStatus, error) {
	return e.answerConsent(lineageID, answer, "", false)
}

// AnswerConsentWithBinding records the human decision ("granted" or "declined") on a frozen lineage,
// requiring and verifying consentBinding in constant time whenever the lineage has a persisted ConsentBinding.
func (e *Engine) AnswerConsentWithBinding(lineageID, answer, consentBinding string) (LineageStatus, error) {
	return e.answerConsent(lineageID, answer, consentBinding, true)
}

func (e *Engine) answerConsent(lineageID, answer, consentBinding string, requireBinding bool) (LineageStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if answer != "granted" && answer != "declined" {
		return LineageStatus{}, fmt.Errorf("invalid consent answer %q: must be \"granted\" or \"declined\"", answer)
	}

	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return LineageStatus{}, err
	}
	st, err := loadLineage(gitDir, lineageID)
	if err != nil {
		return LineageStatus{}, err
	}
	if st.Status != StatusConsentRequired {
		return LineageStatus{}, fmt.Errorf("lineage %s is in status %q, expected %q", lineageID, st.Status, StatusConsentRequired)
	}
	if requireBinding {
		if st.ConsentBinding != "" {
			if strings.TrimSpace(consentBinding) == "" {
				return LineageStatus{}, fmt.Errorf("consentBinding is required and must not be empty for lineage %s", lineageID)
			}
			if subtle.ConstantTimeCompare([]byte(consentBinding), []byte(st.ConsentBinding)) != 1 {
				return LineageStatus{}, fmt.Errorf("consentBinding mismatch or stale for lineage %s", lineageID)
			}
		} else if consentBinding != "" {
			return LineageStatus{}, fmt.Errorf("consentBinding mismatch or stale for lineage %s", lineageID)
		}
	} else if consentBinding != "" {
		if st.ConsentBinding == "" || subtle.ConstantTimeCompare([]byte(consentBinding), []byte(st.ConsentBinding)) != 1 {
			return LineageStatus{}, fmt.Errorf("consentBinding mismatch or stale for lineage %s", lineageID)
		}
	}

	st.ConsentBinding = ""
	if answer == "declined" {
		st.Status = StatusDeclined
		st.NextAction = "none"
	} else {
		st.Status = StatusCollectingLenses
		st.PendingLenses = append([]string(nil), st.Lenses...)
		st.CompletedLenses = []string{}
		st.NextAction = "submit_lenses"
	}
	st.UpdatedAt = nowUTC()

	if err := saveLineage(gitDir, st); err != nil {
		return LineageStatus{}, err
	}
	return cloneStatus(st.LineageStatus), nil
}

// Scope returns a paginated, SHA-256-verified read-only view of the frozen snapshot.
// It never reads the live working tree and fails closed on any tamper detection.
//
// Pagination is bounded both by the page limit (defaultScopeLimit) and by a cumulative
// diff+content byte budget (defaultScopeMaxBytes). A page always contains at least one
// file when files remain, so pagination always makes forward progress even when a single
// file exceeds the byte budget on its own.
func (e *Engine) Scope(lineageID string, cursor, limit int) (ScopePage, error) {
	return e.ScopeWithOptions(lineageID, ScopeOptions{
		Cursor: cursor,
		Limit:  limit,
		Mode:   ScopeModeFull,
	})
}

// ScopeWithOptions returns a paginated, SHA-256-verified read-only view of the frozen
// snapshot for the requested scope mode ("full" or "diff").
// It never reads the live working tree and fails closed on any tamper detection.
//
// Pagination is bounded both by the page limit (defaultScopeLimit) and by a cumulative
// byte budget (defaultScopeMaxBytes): full mode budgets diff+content bytes, diff mode
// budgets diff bytes plus the cursor-0 request context. A page always contains at least
// one file when files remain, so pagination always makes forward progress even when a
// single file exceeds the byte budget on its own.
func (e *Engine) ScopeWithOptions(lineageID string, opts ScopeOptions) (ScopePage, error) {
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = ScopeModeFull
	}
	if mode != ScopeModeFull && mode != ScopeModeDiff {
		return ScopePage{}, fmt.Errorf("invalid scope mode %q: must be %q or %q", opts.Mode, ScopeModeFull, ScopeModeDiff)
	}
	cursor := opts.Cursor
	limit := opts.Limit

	e.mu.Lock()
	defer e.mu.Unlock()

	if cursor < 0 {
		return ScopePage{}, fmt.Errorf("invalid negative cursor %d", cursor)
	}
	if limit <= 0 {
		limit = defaultScopeLimit
	}

	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return ScopePage{}, err
	}
	st, err := loadLineage(gitDir, lineageID)
	if err != nil {
		return ScopePage{}, err
	}

	manifest, requestContext, err := loadAndVerifyManifestWithContext(gitDir, st)
	if err != nil {
		return ScopePage{}, err
	}

	// Frozen request context is delivered exactly once, on the first page, so later
	// pages never re-send the (potentially large) spec body.
	pageRequestContext := ""
	if cursor == 0 && requestContext != "" {
		pageRequestContext = requestContext
	}

	total := len(manifest.Files)
	start := cursor
	if start > total {
		start = total
	}

	end := start
	endCost := 0
	if mode == ScopeModeDiff && cursor == 0 {
		endCost = len(pageRequestContext)
	}
	for end < total && end-start < limit {
		next := manifest.Files[end]
		cost := len(next.Diff) + len(next.Content)
		if mode == ScopeModeDiff {
			cost = len(next.Diff)
		}
		if end > start && endCost+cost > defaultScopeMaxBytes {
			break
		}
		endCost += cost
		end++
	}

	files := append([]FrozenFile(nil), manifest.Files[start:end]...)
	for i := range files {
		if isSensitiveScopePath(files[i].Path) {
			files[i].Diff = "[REDACTED SENSITIVE FILE CONTENT]"
			files[i].TotalLines = 0
			if mode == ScopeModeDiff {
				files[i].Content = ""
			} else {
				files[i].Content = "[REDACTED SENSITIVE FILE CONTENT]"
			}
			continue
		}
		if mode == ScopeModeDiff {
			files[i].TotalLines = countContentLines(files[i].Content)
			files[i].Content = ""
		}
	}
	hasMore := end < total
	nextCursor := 0
	if hasMore {
		nextCursor = end
	}

	// Terminal lineages are read-only: serve the frozen page without rewriting state.
	if !isTerminalStatus(st.Status) {
		// Scope audit tracking: ScopeReadCount counts every read, while ScopeFullyRead is
		// only earned once exact contiguous coverage of [0, total) has been delivered.
		st.ScopeReadCount++
		if total == 0 {
			st.ScopeCoveredUpTo = 0
		} else if cursor <= st.ScopeCoveredUpTo && end > st.ScopeCoveredUpTo {
			st.ScopeCoveredUpTo = end
		}
		if total == 0 || st.ScopeCoveredUpTo >= total {
			st.ScopeFullyRead = true
		}
		st.UpdatedAt = nowUTC()
		if err := saveLineage(gitDir, st); err != nil {
			return ScopePage{}, err
		}
	}

	page := ScopePage{
		LineageID:      lineageID,
		Revision:       manifest.Revision,
		ManifestSHA256: manifest.ManifestSHA256,
		TotalFiles:     total,
		Cursor:         cursor,
		Limit:          limit,
		NextCursor:     nextCursor,
		HasMore:        hasMore,
		Files:          files,
		RequestContext: pageRequestContext,
	}
	if mode == ScopeModeDiff {
		page.Mode = ScopeModeDiff
	}
	return page, nil
}

// ReadFileRange returns a SHA-256-verified, 1-based line-numbered slice of one frozen
// snapshot file. It never reads the live working tree, so an already-edited worktree file
// can never leak into a review. Sensitive paths are redacted.
func (e *Engine) ReadFileRange(lineageID, relPath string, startLine, endLine int) (FrozenFileRange, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	normPath := filepath.ToSlash(filepath.Clean(strings.TrimSpace(relPath)))
	if normPath == "" || normPath == "." || normPath == ".." || strings.HasPrefix(normPath, "../") {
		return FrozenFileRange{}, fmt.Errorf("invalid path %q: must be a relative file path inside the frozen snapshot", relPath)
	}

	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return FrozenFileRange{}, err
	}
	st, err := loadLineage(gitDir, lineageID)
	if err != nil {
		return FrozenFileRange{}, err
	}
	manifest, _, err := loadAndVerifyManifestWithContext(gitDir, st)
	if err != nil {
		return FrozenFileRange{}, err
	}

	var file *FrozenFile
	for i := range manifest.Files {
		if filepath.ToSlash(manifest.Files[i].Path) == normPath {
			file = &manifest.Files[i]
			break
		}
	}
	if file == nil {
		return FrozenFileRange{}, fmt.Errorf("path %q is not part of frozen snapshot %s", relPath, lineageID)
	}

	base := FrozenFileRange{
		LineageID:      lineageID,
		Revision:       manifest.Revision,
		ManifestSHA256: manifest.ManifestSHA256,
		Path:           file.Path,
	}

	if isSensitiveScopePath(file.Path) {
		base.Content = "[REDACTED SENSITIVE FILE CONTENT]"
		return base, nil
	}

	lines := splitContentLines(file.Content)
	totalLines := len(lines)
	base.TotalLines = totalLines
	if totalLines == 0 {
		return base, nil
	}

	start := startLine
	if start <= 0 {
		start = 1
	}
	if start > totalLines {
		return FrozenFileRange{}, fmt.Errorf("startLine %d exceeds frozen file %q total lines %d", startLine, file.Path, totalLines)
	}
	end := endLine
	if end <= 0 || end < start {
		end = start + defaultFileRangeLines - 1
	}
	end = min(end, start+maxFileRangeLines-1, totalLines)

	var sb strings.Builder
	actualEnd := start - 1
	for n := start; n <= end; n++ {
		entry := fmt.Sprintf("%d: %s", n, lines[n-1])
		// addLen is the exact number of bytes this line adds to Content: the numbered
		// entry plus one byte for the "\n" that terminates it (and, for n > start, also
		// separates it from the previous line). Accounting for that byte is what keeps
		// len(Content) <= defaultFileRangeMaxBytes instead of overshooting by one byte
		// per emitted line.
		addLen := len(entry) + 1
		if n == start && addLen > defaultFileRangeMaxBytes {
			// A single line larger than the entire budget (e.g. a minified bundle) must
			// not bypass the cap: truncate it on a UTF-8 rune boundary and mark it so the
			// reviewer knows the line was cut. Content then ends exactly with the marker
			// and still fits within defaultFileRangeMaxBytes.
			room := defaultFileRangeMaxBytes - len(fileRangeTruncationMarker)
			sb.WriteString(truncateUTF8Prefix(entry, room))
			sb.WriteString(fileRangeTruncationMarker)
			actualEnd = n
			break
		}
		if sb.Len()+addLen > defaultFileRangeMaxBytes {
			// Budget exhausted: break BEFORE writing either the "\n" or the entry so the
			// byte cap is never exceeded by a partially written line.
			break
		}
		sb.WriteString(entry)
		sb.WriteString("\n")
		actualEnd = n
	}

	base.StartLine = start
	base.EndLine = actualEnd
	base.HasMore = actualEnd < totalLines
	base.Content = sb.String()
	return base, nil
}

// truncateUTF8Prefix returns the longest prefix of s that is at most maxBytes long and
// does not split a multi-byte UTF-8 rune.
func truncateUTF8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// splitContentLines splits frozen file content into logical lines without a trailing
// empty element caused by a single terminating newline.
func splitContentLines(content string) []string {
	if content == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(content, "\n"), "\n")
}

// countContentLines reports the frozen line count of content using the same rules as
// splitContentLines, so TotalLines always matches ReadFileRange.
func countContentLines(content string) int {
	return len(splitContentLines(content))
}

// isTerminalStatus reports whether a lineage status is immutable for scope bookkeeping.
func isTerminalStatus(status string) bool {
	switch status {
	case StatusClosed, StatusAbandoned, StatusRecovered, StatusDeclined:
		return true
	default:
		return false
	}
}

// Submit admits structured findings for one pending 4R lens or verdicts for the refuter pass.
func (e *Engine) Submit(req SubmitRequest) (LineageStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return LineageStatus{}, err
	}
	st, err := loadLineage(gitDir, req.LineageID)
	if err != nil {
		return LineageStatus{}, err
	}

	if req.Lens == LensRefuter {
		if st.Status != StatusCollectingRefuter {
			return LineageStatus{}, fmt.Errorf("refuter verdicts cannot be submitted while status is %q", st.Status)
		}
		if len(req.Findings) > 0 {
			return LineageStatus{}, errors.New("refuter submission must provide verdicts, not findings")
		}
		if err := applyRefuterVerdicts(&st, req.Verdicts); err != nil {
			return LineageStatus{}, err
		}
		st.UpdatedAt = nowUTC()
		if err := saveLineage(gitDir, st); err != nil {
			return LineageStatus{}, err
		}
		return cloneStatus(st.LineageStatus), nil
	}

	if !isValid4RLens(req.Lens) {
		return LineageStatus{}, fmt.Errorf("unknown lens %q", req.Lens)
	}
	if st.Status != StatusCollectingLenses {
		return LineageStatus{}, fmt.Errorf("lens findings cannot be submitted while status is %q", st.Status)
	}
	if len(req.Verdicts) > 0 {
		return LineageStatus{}, errors.New("lens submission must provide findings, not refuter verdicts")
	}
	if !slices.Contains(st.PendingLenses, req.Lens) {
		return LineageStatus{}, fmt.Errorf("lens %q is not pending for lineage %s", req.Lens, req.LineageID)
	}

	existingIDs := make(map[string]bool, len(st.Advisories)+len(st.Blockers))
	for _, f := range st.Advisories {
		existingIDs[f.ID] = true
	}
	for _, f := range st.Blockers {
		existingIDs[f.ID] = true
	}

	newAdvisories := make([]Finding, 0)
	newBlockers := make([]Finding, 0)
	for _, f := range req.Findings {
		if err := validateFinding(f); err != nil {
			return LineageStatus{}, err
		}
		if existingIDs[f.ID] {
			return LineageStatus{}, fmt.Errorf("duplicate finding id %q", f.ID)
		}
		existingIDs[f.ID] = true
		f.Lens = req.Lens
		if f.Severity == SeveritySEVERE && (f.Causality == CausalityCandidate || f.Causality == CausalityUnknown) {
			newBlockers = append(newBlockers, f)
		} else {
			newAdvisories = append(newAdvisories, f)
		}
	}

	st.Advisories = append(st.Advisories, newAdvisories...)
	st.Blockers = append(st.Blockers, newBlockers...)
	st.PendingLenses = removeString(st.PendingLenses, req.Lens)
	st.CompletedLenses = append(st.CompletedLenses, req.Lens)

	if len(st.PendingLenses) == 0 {
		if len(st.Blockers) == 0 {
			st.Status = StatusApprovedPending
			st.Authority = AuthorityActive
			st.NextAction = "ack"
		} else {
			st.Status = StatusCollectingRefuter
			st.NextAction = "submit_refuter"
		}
	}
	st.UpdatedAt = nowUTC()

	if err := saveLineage(gitDir, st); err != nil {
		return LineageStatus{}, err
	}
	return cloneStatus(st.LineageStatus), nil
}

// ApplyCorrection re-freezes the updated candidate as revision 2 when in correction_required
// and within the 1-correction budget.
func (e *Engine) ApplyCorrection(lineageID string) (LineageStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return LineageStatus{}, err
	}
	st, err := loadLineage(gitDir, lineageID)
	if err != nil {
		return LineageStatus{}, err
	}
	if st.Status != StatusCorrectionReq {
		return LineageStatus{}, fmt.Errorf("ApplyCorrection requires status %q, got %q", StatusCorrectionReq, st.Status)
	}
	if st.CorrectionsUsed >= st.CorrectionBudget {
		return LineageStatus{}, fmt.Errorf("correction budget exhausted (%d/%d)", st.CorrectionsUsed, st.CorrectionBudget)
	}

	snap, err := collectCandidate(e.repoRoot, st.BaseRef, st.CommittedOnly, st.UntrackedScope, st.IntendedUntracked)
	if err != nil {
		return LineageStatus{}, err
	}

	nextRev := st.Revision + 1
	var reqCtxBytes []byte
	if st.RequestContextHash != "" {
		// Copy preserved request context from prior revision and verify its digest.
		prevCtxPath := filepath.Join(candidateDir(gitDir, lineageID), fmt.Sprintf("rev-%d", st.Revision), "request-context.txt")
		reqCtxBytes, err = os.ReadFile(prevCtxPath)
		if err != nil {
			return LineageStatus{}, fmt.Errorf("read frozen request context %s: %w", prevCtxPath, err)
		}
		if sha256Hex(reqCtxBytes) != st.RequestContextHash {
			return LineageStatus{}, fmt.Errorf("tamper detected: frozen request-context.txt sha256 mismatch")
		}
	}

	manifest, manifestFileHash, err := freezeSnapshot(gitDir, lineageID, nextRev, st.BaseRef, st.CommittedOnly, st.UntrackedScope, st.IntendedUntracked, st.Lenses, st.LensesReason, st.RequestContextHash, reqCtxBytes, snap)
	if err != nil {
		return LineageStatus{}, err
	}

	// Archive the prior revision snapshot before its live state is reset, so rev-1
	// advisories/blockers/verdicts stay auditable and never leak into rev-2.
	st.RevisionHistory = append(cloneRevisionHistory(st.RevisionHistory), RevisionRecord{
		Revision:        st.Revision,
		CandidateDigest: st.CandidateDigest,
		Advisories:      append([]Finding(nil), st.Advisories...),
		Blockers:        append([]Finding(nil), st.Blockers...),
		RefuterVerdicts: append([]RefuterVerdict(nil), st.RefuterVerdicts...),
	})

	st.Revision = nextRev
	st.CorrectionsUsed++
	st.ManifestSHA256 = manifest.ManifestSHA256
	st.ManifestFileSHA256 = manifestFileHash
	st.CandidateDigest = snap.CandidateDigest
	st.Status = StatusCollectingLenses
	st.Advisories = []Finding{}
	st.Blockers = []Finding{}
	st.RefuterVerdicts = nil
	st.ScopeReadCount = 0
	st.ScopeFullyRead = false
	st.ScopeCoveredUpTo = 0
	st.PendingLenses = append([]string(nil), st.Lenses...)
	st.CompletedLenses = []string{}
	st.NextAction = "submit_lenses"
	st.UpdatedAt = nowUTC()

	if err := saveLineage(gitDir, st); err != nil {
		return LineageStatus{}, err
	}
	return cloneStatus(st.LineageStatus), nil
}

// Status returns the full deterministic state of an RDD lineage.
func (e *Engine) Status(lineageID string) (LineageStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return LineageStatus{}, err
	}
	st, err := loadLineage(gitDir, lineageID)
	if err != nil {
		return LineageStatus{}, err
	}
	return cloneStatus(st.LineageStatus), nil
}

// Ack burns approval authority for an approved_pending_ack lineage and marks its
// CandidateDigest as consumed for subsequent Assess calls.
func (e *Engine) Ack(lineageID string) (AckResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return AckResult{}, err
	}
	st, err := loadLineage(gitDir, lineageID)
	if err != nil {
		return AckResult{}, err
	}
	if st.Status != StatusApprovedPending {
		return AckResult{}, fmt.Errorf("Ack requires status %q, got %q", StatusApprovedPending, st.Status)
	}

	if err := e.recordConsumedDigest(gitDir, st.CandidateDigest, lineageID); err != nil {
		return AckResult{}, err
	}

	st.Status = StatusClosed
	st.Authority = AuthorityBurned
	st.DeliveryPolicy = DeliveryPolicyOrdinary
	st.NextAction = "none"
	st.UpdatedAt = nowUTC()

	if err := saveLineage(gitDir, st); err != nil {
		return AckResult{}, err
	}

	return AckResult{
		LineageID:       lineageID,
		Status:          StatusClosed,
		Authority:       AuthorityBurned,
		CandidateDigest: st.CandidateDigest,
		DeliveryPolicy:  DeliveryPolicyOrdinary,
	}, nil
}

// Abandon marks a non-closed, non-burned lineage as abandoned with an audited reason.
func (e *Engine) Abandon(lineageID, reason string) (AbandonResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err := validateLineageID(lineageID); err != nil {
		return AbandonResult{}, err
	}
	trimmedReason := strings.TrimSpace(reason)
	if trimmedReason == "" {
		return AbandonResult{}, errors.New("abandon reason must not be empty")
	}

	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return AbandonResult{}, err
	}
	burned, err := e.isLineageBurned(gitDir, lineageID)
	if err != nil {
		return AbandonResult{}, err
	}
	if burned {
		return AbandonResult{}, fmt.Errorf("cannot abandon burned lineage %s", lineageID)
	}
	st, err := loadLineage(gitDir, lineageID)
	if err != nil {
		return AbandonResult{}, err
	}
	if st.Status == StatusClosed || st.Authority == AuthorityBurned {
		return AbandonResult{}, fmt.Errorf("cannot abandon closed/burned lineage %s", lineageID)
	}
	if st.Status == StatusDeclined || st.Status == StatusAbandoned || st.Status == StatusRecovered {
		return AbandonResult{}, fmt.Errorf("lineage %s is already in terminal status %q", lineageID, st.Status)
	}

	prevStatus := st.Status
	now := nowUTC()
	st.MaintenanceHistory = append(st.MaintenanceHistory, MaintenanceEvent{
		Action:         "abandon",
		PreviousStatus: prevStatus,
		Reason:         trimmedReason,
		AuditedAt:      now,
	})
	st.Status = StatusAbandoned
	st.Authority = AuthorityAbandoned
	st.ConsentBinding = ""
	st.NextAction = "start_fresh"
	st.UpdatedAt = now

	if err := saveLineage(gitDir, st); err != nil {
		return AbandonResult{}, err
	}

	return AbandonResult{
		LineageID:      lineageID,
		PreviousStatus: prevStatus,
		Status:         StatusAbandoned,
		Authority:      AuthorityAbandoned,
		Reason:         trimmedReason,
		AuditedAt:      now,
	}, nil
}

// Recover audits and releases a stale, corrupted, or missing-snapshot lineage as recovered
// so a fresh odd_review_start can proceed. Closed/burned lineages cannot be recovered.
func (e *Engine) Recover(lineageID, reason string) (RecoverResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err := validateLineageID(lineageID); err != nil {
		return RecoverResult{}, err
	}
	trimmedReason := strings.TrimSpace(reason)
	if trimmedReason == "" {
		return RecoverResult{}, errors.New("recover reason must not be empty")
	}

	gitDir, err := resolveGitDir(e.repoRoot)
	if err != nil {
		return RecoverResult{}, err
	}
	burned, err := e.isLineageBurned(gitDir, lineageID)
	if err != nil {
		return RecoverResult{}, err
	}
	if burned {
		return RecoverResult{}, fmt.Errorf("cannot recover burned lineage %s", lineageID)
	}

	linPath := lineagePath(gitDir, lineageID)
	candDir := candidateDir(gitDir, lineageID)
	var issues []string
	var st persistedLineage
	prevStatus := "unknown"

	rawBytes, readErr := os.ReadFile(linPath)
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			if _, candErr := os.Stat(candDir); candErr != nil {
				return RecoverResult{}, fmt.Errorf("load lineage %s: %w", lineageID, readErr)
			}
			issues = append(issues, "missing lineage state file; orphaned snapshot directory exists")
			prevStatus = "missing_state"
			st = persistedLineage{
				LineageStatus: LineageStatus{
					LineageID:       lineageID,
					PendingLenses:   []string{},
					CompletedLenses: []string{},
					Advisories:      []Finding{},
					Blockers:        []Finding{},
				},
			}
		} else {
			return RecoverResult{}, fmt.Errorf("read lineage %s: %w", lineageID, readErr)
		}
	} else if unmarshalErr := json.Unmarshal(rawBytes, &st); unmarshalErr != nil {
		issues = append(issues, fmt.Sprintf("corrupt lineage state JSON: %v", unmarshalErr))
		prevStatus = "corrupt"
		st = persistedLineage{
			LineageStatus: LineageStatus{
				LineageID:       lineageID,
				PendingLenses:   []string{},
				CompletedLenses: []string{},
				Advisories:      []Finding{},
				Blockers:        []Finding{},
			},
		}
		if _, candErr := os.Stat(candDir); candErr != nil {
			issues = append(issues, fmt.Sprintf("missing or unreadable snapshot directory: %v", candErr))
		}
	} else {
		if st.Status == StatusClosed || st.Authority == AuthorityBurned {
			return RecoverResult{}, fmt.Errorf("cannot recover closed/burned lineage %s", lineageID)
		}
		prevStatus = st.Status
		if _, candErr := os.Stat(candDir); candErr != nil {
			issues = append(issues, fmt.Sprintf("missing or unreadable snapshot directory: %v", candErr))
		} else if _, verifyErr := loadAndVerifyManifest(gitDir, st); verifyErr != nil {
			issues = append(issues, fmt.Sprintf("snapshot verification failed: %v", verifyErr))
		}
		if st.Status != StatusClosed && st.Status != StatusDeclined && st.Status != StatusAbandoned && st.Status != StatusRecovered {
			issues = append(issues, fmt.Sprintf("stale non-terminal status %q", st.Status))
		}
		if len(issues) == 0 && (st.Status == StatusDeclined || st.Status == StatusAbandoned || st.Status == StatusRecovered) {
			return RecoverResult{}, fmt.Errorf("lineage %s is already terminal (%s) with no integrity issues", lineageID, st.Status)
		}
	}

	now := nowUTC()
	st.LineageID = lineageID
	if st.CreatedAt == "" {
		st.CreatedAt = now
	}
	st.MaintenanceHistory = append(st.MaintenanceHistory, MaintenanceEvent{
		Action:         "recover",
		PreviousStatus: prevStatus,
		Reason:         trimmedReason,
		AuditedAt:      now,
		Issues:         append([]string(nil), issues...),
	})
	st.Status = StatusRecovered
	st.Authority = AuthorityRecovered
	st.ConsentBinding = ""
	st.NextAction = "start_fresh"
	st.UpdatedAt = now

	if err := saveLineage(gitDir, st); err != nil {
		return RecoverResult{}, err
	}

	return RecoverResult{
		LineageID:      lineageID,
		PreviousStatus: prevStatus,
		Status:         StatusRecovered,
		Authority:      AuthorityRecovered,
		Reason:         trimmedReason,
		AuditedAt:      now,
		Issues:         issues,
	}, nil
}

func (e *Engine) buildForecast(lenses []string) ReviewForecast {
	profs, err := config.LoadProfiles(e.repoRoot)
	var pf config.ProfileConfig
	var hasPF bool
	if err == nil {
		pf, hasPF = profs.Profiles[profs.ActiveProfile]
	}

	external := make([]string, 0)
	native := make([]string, 0, len(lenses))
	for _, lens := range lenses {
		role := "review-" + lens
		if hasPF {
			if ra, ok := pf.Roles[role]; ok && ra.Runtime == config.RuntimeExternalMCP {
				external = append(external, lens)
				continue
			}
		}
		native = append(native, lens)
	}

	return ReviewForecast{
		Lenses:             append([]string(nil), lenses...),
		EstimatedModelRuns: len(lenses),
		ExternalLenses:     external,
		NativeLenses:       native,
		Horizon:            "bounded",
	}
}

func computeConsentBinding(lineageID, manifestSHA256, candidateDigest string) string {
	return "sha256:" + sha256Hex([]byte(lineageID+"|"+manifestSHA256+"|"+candidateDigest))
}

func nonNilStrings(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneForecast(f *ReviewForecast) *ReviewForecast {
	if f == nil {
		return nil
	}
	cp := *f
	cp.Lenses = nonNilStrings(f.Lenses)
	cp.ExternalLenses = nonNilStrings(f.ExternalLenses)
	cp.NativeLenses = nonNilStrings(f.NativeLenses)
	return &cp
}

func (e *Engine) isLineageBurned(gitDir, lineageID string) (bool, error) {
	data, err := os.ReadFile(consumedPath(gitDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read consumed digests: %w", err)
	}
	var c consumedDigests
	if err := json.Unmarshal(data, &c); err != nil {
		return false, fmt.Errorf("parse consumed digests: %w", err)
	}
	for _, burnedID := range c.Digests {
		if burnedID == lineageID {
			return true, nil
		}
	}
	return false, nil
}

func validateEscalation(esc *Escalation) error {
	if esc == nil {
		return nil
	}
	if esc.Item < 1 || esc.Item > 6 {
		return fmt.Errorf("escalation item %d must be strictly between 1 and 6", esc.Item)
	}
	if strings.TrimSpace(esc.Reason) == "" {
		return errors.New("escalation reason must not be empty")
	}
	if len(esc.Reason) > maxEscalationReasonByte {
		return fmt.Errorf("escalation reason exceeds %d UTF-8 bytes (%d)", maxEscalationReasonByte, len(esc.Reason))
	}
	return nil
}

func validateLenses(in []string) ([]string, error) {
	if len(in) < 1 || len(in) > 4 {
		return nil, fmt.Errorf("lenses must contain 1 to 4 unique items, got %d", len(in))
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, l := range in {
		if !isValid4RLens(l) {
			return nil, fmt.Errorf("invalid lens %q: must be one of risk, resilience, readability, reliability", l)
		}
		if seen[l] {
			return nil, fmt.Errorf("duplicate lens %q", l)
		}
		seen[l] = true
		out = append(out, l)
	}
	return out, nil
}

func isValid4RLens(l string) bool {
	switch l {
	case LensRisk, LensResilience, LensReadability, LensReliability:
		return true
	default:
		return false
	}
}

func validateFinding(f Finding) error {
	if strings.TrimSpace(f.ID) == "" {
		return errors.New("finding id must not be empty")
	}
	if strings.TrimSpace(f.Location) == "" {
		return fmt.Errorf("finding %q location must not be empty", f.ID)
	}
	if strings.TrimSpace(f.Claim) == "" {
		return fmt.Errorf("finding %q claim must not be empty", f.ID)
	}
	switch f.Severity {
	case SeveritySEVERE, SeverityWARNING, SeveritySUGGESTION:
	default:
		return fmt.Errorf("finding %q invalid severity %q", f.ID, f.Severity)
	}
	switch f.Causality {
	case CausalityCandidate, CausalityPreExisting, CausalityUnknown:
	default:
		return fmt.Errorf("finding %q invalid causality %q", f.ID, f.Causality)
	}
	return nil
}

func applyRefuterVerdicts(st *persistedLineage, verdicts []RefuterVerdict) error {
	verdictMap := make(map[string]RefuterVerdict, len(verdicts))
	for _, v := range verdicts {
		if strings.TrimSpace(v.FindingID) == "" {
			return errors.New("refuter verdict findingId must not be empty")
		}
		switch v.Verdict {
		case VerdictConfirmed, VerdictRefuted, VerdictUnknown:
		default:
			return fmt.Errorf("invalid refuter verdict %q for %q", v.Verdict, v.FindingID)
		}
		if _, dup := verdictMap[v.FindingID]; dup {
			return fmt.Errorf("duplicate refuter verdict for finding %q", v.FindingID)
		}
		verdictMap[v.FindingID] = v
	}

	blockerIDs := make(map[string]bool, len(st.Blockers))
	remainingBlockers := make([]Finding, 0, len(st.Blockers))
	hasUnknown := false
	hasConfirmed := false

	for _, b := range st.Blockers {
		blockerIDs[b.ID] = true
		v, ok := verdictMap[b.ID]
		if !ok {
			return fmt.Errorf("missing refuter verdict for blocker %q", b.ID)
		}
		switch v.Verdict {
		case VerdictRefuted:
			st.Advisories = append(st.Advisories, b)
		case VerdictUnknown:
			hasUnknown = true
			remainingBlockers = append(remainingBlockers, b)
		case VerdictConfirmed:
			hasConfirmed = true
			remainingBlockers = append(remainingBlockers, b)
		}
	}

	for id := range verdictMap {
		if !blockerIDs[id] {
			return fmt.Errorf("refuter verdict references unknown blocker %q", id)
		}
	}

	st.Blockers = remainingBlockers
	st.RefuterVerdicts = append([]RefuterVerdict(nil), verdicts...)

	if len(remainingBlockers) == 0 {
		st.Status = StatusApprovedPending
		st.Authority = AuthorityActive
		st.NextAction = "ack"
		return nil
	}
	if hasUnknown {
		st.Status = StatusEscalated
		st.NextAction = "human_escalation"
		return nil
	}
	if hasConfirmed {
		if st.CorrectionsUsed < st.CorrectionBudget {
			st.Status = StatusCorrectionReq
			st.NextAction = "apply_correction"
		} else {
			st.Status = StatusEscalated
			st.NextAction = "human_escalation"
		}
	}
	return nil
}

func freezeSnapshot(
	gitDir, lineageID string,
	revision int,
	baseRef string,
	committedOnly bool,
	untrackedScope string,
	intendedUntracked []string,
	lenses []string,
	lensesReason string,
	reqCtxHash string,
	reqCtxBytes []byte,
	snap candidateSnapshot,
) (Manifest, string, error) {
	candDir := candidateDir(gitDir, lineageID)
	revDir := filepath.Join(candDir, fmt.Sprintf("rev-%d", revision))
	filesDir := filepath.Join(revDir, "files")

	// Ensure candidate dir is writable when adding revision 2+.
	if info, err := os.Stat(candDir); err == nil && info.IsDir() {
		if err := os.Chmod(candDir, 0o700); err != nil {
			return Manifest{}, "", fmt.Errorf("unlock candidate dir %s: %w", candDir, err)
		}
	}
	manifestPath := filepath.Join(candDir, "manifest.json")
	if _, err := os.Stat(manifestPath); err == nil {
		if err := os.Chmod(manifestPath, 0o600); err != nil {
			return Manifest{}, "", fmt.Errorf("unlock manifest %s: %w", manifestPath, err)
		}
	}

	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return Manifest{}, "", fmt.Errorf("create snapshot dir %s: %w", filesDir, err)
	}

	createdDirs := map[string]bool{candDir: true, revDir: true, filesDir: true}
	var createdFiles []string

	if reqCtxHash != "" {
		ctxPath := filepath.Join(revDir, "request-context.txt")
		if err := os.WriteFile(ctxPath, reqCtxBytes, 0o400); err != nil {
			return Manifest{}, "", fmt.Errorf("write frozen request context: %w", err)
		}
		createdFiles = append(createdFiles, ctxPath)
	}

	for _, f := range snap.Files {
		if f.Status == "D" {
			continue
		}
		dst := filepath.Join(filesDir, filepath.FromSlash(f.Path))
		parent := filepath.Dir(dst)
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return Manifest{}, "", fmt.Errorf("create snapshot parent %s: %w", parent, err)
		}
		for cur := parent; strings.HasPrefix(cur, filesDir); cur = filepath.Dir(cur) {
			createdDirs[cur] = true
			if cur == filesDir {
				break
			}
		}
		if err := os.WriteFile(dst, []byte(f.Content), 0o400); err != nil {
			return Manifest{}, "", fmt.Errorf("write frozen file %s: %w", dst, err)
		}
		createdFiles = append(createdFiles, dst)
	}

	manifest := Manifest{
		LineageID:          lineageID,
		Revision:           revision,
		BaseRef:            baseRef,
		CommittedOnly:      committedOnly,
		UntrackedScope:     untrackedScope,
		IntendedUntracked:  append([]string(nil), intendedUntracked...),
		Lenses:             append([]string(nil), lenses...),
		LensesReason:       lensesReason,
		RequestContextHash: reqCtxHash,
		CandidateDigest:    snap.CandidateDigest,
		Files:              append([]FrozenFile(nil), snap.Files...),
	}

	canonicalBytes, err := json.Marshal(manifest)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("marshal canonical manifest: %w", err)
	}
	manifest.ManifestSHA256 = sha256Hex(canonicalBytes)

	finalBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return Manifest{}, "", fmt.Errorf("marshal manifest.json: %w", err)
	}
	finalBytes = append(finalBytes, '\n')
	manifestFileHash := sha256Hex(finalBytes)

	if err := os.WriteFile(manifestPath, finalBytes, 0o600); err != nil {
		return Manifest{}, "", fmt.Errorf("write manifest.json: %w", err)
	}
	if err := os.Chmod(manifestPath, 0o400); err != nil {
		return Manifest{}, "", fmt.Errorf("chmod manifest.json: %w", err)
	}
	for _, fp := range createdFiles {
		_ = os.Chmod(fp, 0o400)
	}

	// Lock directories deepest-first so files inside cannot be added/removed/renamed.
	dirs := make([]string, 0, len(createdDirs))
	for d := range createdDirs {
		dirs = append(dirs, d)
	}
	sort.Slice(dirs, func(i, j int) bool {
		return len(dirs[i]) > len(dirs[j])
	})
	for _, d := range dirs {
		if err := os.Chmod(d, 0o500); err != nil {
			return Manifest{}, "", fmt.Errorf("chmod snapshot dir %s: %w", d, err)
		}
	}

	return manifest, manifestFileHash, nil
}

func hasGitPathSegment(slashPath string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(slashPath), "/") {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	return false
}

func resolveRequestContextPath(repoRoot, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("requestContextPath %q must be a relative path inside the repository", raw)
	}
	realRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", fmt.Errorf("resolve repository root %q: %w", repoRoot, err)
	}
	realTarget, err := filepath.EvalSymlinks(filepath.Join(realRoot, trimmed))
	if err != nil {
		return "", fmt.Errorf("resolve requestContextPath %q: %w", raw, err)
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("requestContextPath %q escapes repository root", raw)
	}
	rawSlash := filepath.ToSlash(trimmed)
	relSlash := filepath.ToSlash(rel)
	if hasGitSegment(realTarget, realRoot) || hasGitPathSegment(rawSlash) || hasGitPathSegment(relSlash) ||
		isSensitiveScopePath(rawSlash) || isSensitiveScopePath(relSlash) {
		return "", fmt.Errorf("requestContextPath %q targets a sensitive or .git path", raw)
	}
	info, err := os.Stat(realTarget)
	if err != nil {
		return "", fmt.Errorf("stat requestContextPath %q: %w", raw, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("requestContextPath %q must be a regular file", raw)
	}
	return realTarget, nil
}

func loadAndVerifyManifest(gitDir string, st persistedLineage) (Manifest, error) {
	manifest, _, err := loadAndVerifyManifestWithContext(gitDir, st)
	return manifest, err
}

// loadAndVerifyManifestWithContext verifies the frozen snapshot exactly like
// loadAndVerifyManifest and additionally returns the already-SHA256-verified
// request-context.txt bytes when the manifest froze a request context.
// Unverified bytes are never returned: any tamper or missing file fails closed.
func loadAndVerifyManifestWithContext(gitDir string, st persistedLineage) (Manifest, string, error) {
	candDir := candidateDir(gitDir, st.LineageID)
	manifestPath := filepath.Join(candDir, "manifest.json")
	rawBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("read frozen manifest %s: %w", manifestPath, err)
	}

	if actualFileHash := sha256Hex(rawBytes); actualFileHash != st.ManifestFileSHA256 {
		return Manifest{}, "", fmt.Errorf("tamper detected: manifest.json sha256 mismatch (got %s, want %s)", actualFileHash, st.ManifestFileSHA256)
	}

	var manifest Manifest
	if err := json.Unmarshal(rawBytes, &manifest); err != nil {
		return Manifest{}, "", fmt.Errorf("tamper detected: corrupt manifest.json: %w", err)
	}

	storedHash := manifest.ManifestSHA256
	manifest.ManifestSHA256 = ""
	canonicalBytes, err := json.Marshal(manifest)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("marshal manifest for verification: %w", err)
	}
	recomputed := sha256Hex(canonicalBytes)
	if recomputed != storedHash || recomputed != st.ManifestSHA256 {
		return Manifest{}, "", fmt.Errorf("tamper detected: canonical manifest sha256 mismatch (got %s, want %s)", recomputed, st.ManifestSHA256)
	}
	manifest.ManifestSHA256 = storedHash

	revDir := filepath.Join(candDir, fmt.Sprintf("rev-%d", manifest.Revision))
	requestContext := ""
	if manifest.RequestContextHash != "" {
		ctxPath := filepath.Join(revDir, "request-context.txt")
		ctxBytes, err := os.ReadFile(ctxPath)
		if err != nil {
			return Manifest{}, "", fmt.Errorf("tamper detected: missing frozen request-context.txt: %w", err)
		}
		if sha256Hex(ctxBytes) != manifest.RequestContextHash {
			return Manifest{}, "", fmt.Errorf("tamper detected: frozen request-context.txt sha256 mismatch")
		}
		requestContext = string(ctxBytes)
	}

	filesDir := filepath.Join(revDir, "files")
	for _, f := range manifest.Files {
		if f.Status == "D" {
			continue
		}
		frozenPath := filepath.Join(filesDir, filepath.FromSlash(f.Path))
		contentBytes, err := os.ReadFile(frozenPath)
		if err != nil {
			return Manifest{}, "", fmt.Errorf("tamper detected: missing frozen file %s: %w", f.Path, err)
		}
		if sha256Hex(contentBytes) != f.ContentSHA256 {
			return Manifest{}, "", fmt.Errorf("tamper detected: frozen file %s sha256 mismatch", f.Path)
		}
	}

	return manifest, requestContext, nil
}

func candidateDir(gitDir, lineageID string) string {
	return filepath.Join(gitDir, "odd-agy", "candidates", lineageID)
}

func lineagePath(gitDir, lineageID string) string {
	return filepath.Join(gitDir, "odd-agy", "rdd", "lineages", lineageID+".json")
}

func consumedPath(gitDir string) string {
	return filepath.Join(gitDir, "odd-agy", "rdd", "consumed-digests.json")
}

func validateLineageID(lineageID string) error {
	if strings.TrimSpace(lineageID) == "" ||
		strings.TrimSpace(lineageID) != lineageID ||
		lineageID == "." ||
		strings.ContainsRune(lineageID, 0) ||
		strings.Contains(lineageID, "..") ||
		strings.ContainsAny(lineageID, "/\\") {
		return fmt.Errorf("invalid lineageId %q", lineageID)
	}
	return nil
}

func loadLineage(gitDir, lineageID string) (persistedLineage, error) {
	if err := validateLineageID(lineageID); err != nil {
		return persistedLineage{}, err
	}
	data, err := os.ReadFile(lineagePath(gitDir, lineageID))
	if err != nil {
		return persistedLineage{}, fmt.Errorf("load lineage %s: %w", lineageID, err)
	}
	var st persistedLineage
	if err := json.Unmarshal(data, &st); err != nil {
		return persistedLineage{}, fmt.Errorf("parse lineage %s: %w", lineageID, err)
	}
	return st, nil
}

func saveLineage(gitDir string, st persistedLineage) error {
	return writeJSONAtomic(lineagePath(gitDir, st.LineageID), st)
}

func (e *Engine) isDigestConsumed(gitDir, digest string) (bool, error) {
	data, err := os.ReadFile(consumedPath(gitDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read consumed digests: %w", err)
	}
	var c consumedDigests
	if err := json.Unmarshal(data, &c); err != nil {
		return false, fmt.Errorf("parse consumed digests: %w", err)
	}
	_, ok := c.Digests[digest]
	return ok, nil
}

func (e *Engine) recordConsumedDigest(gitDir, digest, lineageID string) error {
	var c consumedDigests
	data, err := os.ReadFile(consumedPath(gitDir))
	if err == nil {
		if err := json.Unmarshal(data, &c); err != nil {
			return fmt.Errorf("parse consumed digests: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read consumed digests: %w", err)
	}
	if c.Digests == nil {
		c.Digests = make(map[string]string)
	}
	c.Digests[digest] = lineageID
	return writeJSONAtomic(consumedPath(gitDir), c)
}

func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal json for %s: %w", path, err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".tmp-*.json")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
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
		return fmt.Errorf("write temp file %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpName, path, err)
	}
	cleanup = false
	return nil
}

func newLineageID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate lineage id: %w", err)
	}
	return "review-" + hex.EncodeToString(buf[:]), nil
}

func removeString(items []string, target string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item != target {
			out = append(out, item)
		}
	}
	return out
}

func cloneStatus(st LineageStatus) LineageStatus {
	out := st
	out.Lenses = append([]string(nil), st.Lenses...)
	out.PendingLenses = append([]string(nil), st.PendingLenses...)
	out.CompletedLenses = append([]string(nil), st.CompletedLenses...)
	out.Advisories = append([]Finding(nil), st.Advisories...)
	out.Blockers = append([]Finding(nil), st.Blockers...)
	if st.RefuterVerdicts != nil {
		out.RefuterVerdicts = append([]RefuterVerdict(nil), st.RefuterVerdicts...)
	}
	out.Forecast = cloneForecast(st.Forecast)
	if st.MaintenanceHistory != nil {
		hist := make([]MaintenanceEvent, len(st.MaintenanceHistory))
		for i, ev := range st.MaintenanceHistory {
			hist[i] = ev
			if ev.Issues != nil {
				hist[i].Issues = append([]string(nil), ev.Issues...)
			}
		}
		out.MaintenanceHistory = hist
	}
	out.RevisionHistory = cloneRevisionHistory(st.RevisionHistory)
	return out
}

func cloneRevisionHistory(in []RevisionRecord) []RevisionRecord {
	if in == nil {
		return nil
	}
	out := make([]RevisionRecord, len(in))
	for i, rec := range in {
		out[i] = rec
		if rec.Advisories != nil {
			out[i].Advisories = append([]Finding(nil), rec.Advisories...)
		}
		if rec.Blockers != nil {
			out[i].Blockers = append([]Finding(nil), rec.Blockers...)
		}
		if rec.RefuterVerdicts != nil {
			out[i].RefuterVerdicts = append([]RefuterVerdict(nil), rec.RefuterVerdicts...)
		}
	}
	return out
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func isSensitiveScopePath(p string) bool {
	lower := strings.ToLower(strings.TrimPrefix(filepath.ToSlash(p), "./"))
	base := filepath.Base(lower)
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	if lower == ".ssh" || strings.HasPrefix(lower, ".ssh/") || strings.Contains(lower, "/.ssh/") {
		return true
	}
	if lower == ".aws" || strings.HasPrefix(lower, ".aws/") || strings.Contains(lower, "/.aws/") {
		return true
	}
	switch base {
	case "secrets.json", "id_rsa", "id_ed25519", "id_ecdsa", "id_dsa", ".netrc", ".npmrc", ".pypirc":
		return true
	}
	switch filepath.Ext(base) {
	case ".pem", ".key", ".p12", ".pfx":
		return true
	}
	return false
}
