package rdd

const (
	RiskPassive = "passive"
	RiskMedium  = "medium"
	RiskHigh    = "high"

	LensRisk        = "risk"
	LensResilience  = "resilience"
	LensReadability = "readability"
	LensReliability = "reliability"
	LensRefuter     = "refuter"

	StatusConsentRequired   = "consent_required"
	StatusDeclined          = "declined"
	StatusCollectingLenses  = "collecting_lenses"
	StatusCollectingRefuter = "collecting_refuter"
	StatusCorrectionReq     = "correction_required"
	StatusApprovedPending   = "approved_pending_ack"
	StatusEscalated         = "escalated"
	StatusClosed            = "closed"
	StatusAbandoned         = "abandoned"
	StatusRecovered         = "recovered"

	UntrackedScopeExclude = "exclude"
	UntrackedScopeSelect  = "select"

	// ScopeModeFull returns every frozen file with its full frozen Content.
	ScopeModeFull = "full"
	// ScopeModeDiff returns every frozen file with its Diff only, omitting Content and
	// reporting TotalLines so a reviewer can fetch exact ranges on demand.
	ScopeModeDiff = "diff"

	SeveritySEVERE     = "SEVERE"
	SeverityWARNING    = "WARNING"
	SeveritySUGGESTION = "SUGGESTION"

	CausalityCandidate   = "candidate"
	CausalityPreExisting = "pre_existing"
	CausalityUnknown     = "unknown"

	VerdictConfirmed = "confirmed"
	VerdictRefuted   = "refuted"
	VerdictUnknown   = "unknown"

	AuthorityPending   = "pending"
	AuthorityActive    = "approved"
	AuthorityBurned    = "burned"
	AuthorityAbandoned = "abandoned"
	AuthorityRecovered = "recovered"

	DeliveryPolicyOrdinary = "ordinary-repository-policy"
)

// ModeResult reports the current project RDD toggle state.
type ModeResult struct {
	RDDEnabled bool   `json:"rddEnabled"`
	ConfigPath string `json:"configPath"`
}

// Escalation represents an explicit Risk item 1..6 escalation with rationale.
type Escalation struct {
	Item   int    `json:"item"`
	Reason string `json:"reason"`
}

// AssessRequest specifies parameters for read-only risk and review-due assessment.
type AssessRequest struct {
	BaseRef           string      `json:"baseRef,omitempty"`
	CommittedOnly     bool        `json:"committedOnly,omitempty"`
	UntrackedScope    string      `json:"untrackedScope,omitempty"`
	IntendedUntracked []string    `json:"intendedUntracked,omitempty"`
	Escalate          *Escalation `json:"escalate,omitempty"`
}

// AssessResult describes risk tier, review readiness, and candidate digest.
type AssessResult struct {
	RDDEnabled          bool     `json:"rddEnabled"`
	Risk                string   `json:"risk"`
	NativeRisk          string   `json:"nativeRisk"`
	ReviewDue           bool     `json:"reviewDue"`
	ReviewDueReason     string   `json:"reviewDueReason,omitempty"`
	ChangedPaths        []string `json:"changedPaths"`
	UntrackedFiles      []string `json:"untrackedFiles,omitempty"`
	ChangedLines        int      `json:"changedLines"`
	IndependentVerifier bool     `json:"independentVerifier"`
	CandidateDigest     string   `json:"candidateDigest"`
	AlreadyApproved     bool     `json:"alreadyApproved"`
}

// StartRequest initiates a frozen-snapshot review lineage.
type StartRequest struct {
	BaseRef            string   `json:"baseRef,omitempty"`
	CommittedOnly      bool     `json:"committedOnly,omitempty"`
	UntrackedScope     string   `json:"untrackedScope,omitempty"`
	IntendedUntracked  []string `json:"intendedUntracked,omitempty"`
	Lenses             []string `json:"lenses"`
	LensesReason       string   `json:"lensesReason"`
	RequestContextPath string   `json:"requestContextPath,omitempty"`
}

// ReviewForecast summarizes the bounded lens routing and estimated model runs for a lineage.
type ReviewForecast struct {
	Lenses             []string `json:"lenses"`
	EstimatedModelRuns int      `json:"estimatedModelRuns"`
	ExternalLenses     []string `json:"externalLenses"`
	NativeLenses       []string `json:"nativeLenses"`
	Horizon            string   `json:"horizon"`
}

// StartResult returns the created lineage and human consent gate details.
type StartResult struct {
	LineageID       string          `json:"lineageId"`
	ManifestSHA256  string          `json:"manifestSha256"`
	CandidateDigest string          `json:"candidateDigest"`
	ConsentRequired bool            `json:"consentRequired"`
	ConsentPrompt   string          `json:"consentPrompt"`
	ConsentBinding  string          `json:"consentBinding,omitempty"`
	Forecast        *ReviewForecast `json:"forecast,omitempty"`
	NextAction      string          `json:"nextAction"`
}

// FrozenFile represents one candidate file entry stored inside a frozen manifest.
type FrozenFile struct {
	Path          string `json:"path"`
	Status        string `json:"status"`
	OldMode       string `json:"oldMode,omitempty"`
	NewMode       string `json:"newMode,omitempty"`
	Diff          string `json:"diff"`
	Content       string `json:"content,omitempty"`
	ContentSHA256 string `json:"contentSha256,omitempty"`
	ChangedLines  int    `json:"changedLines"`
	// TotalLines reports the frozen Content line count. It is NEVER persisted inside
	// freezeSnapshot/manifest.json (so manifest SHA-256 hashes stay stable) and is only
	// populated on ScopePage.Files copies returned in diff scope mode.
	TotalLines int `json:"totalLines,omitempty"`
}

// ScopeOptions selects a bounded page of the frozen snapshot.
type ScopeOptions struct {
	Cursor int
	Limit  int
	// Mode is "full" (default) or "diff". Empty means "full".
	Mode string
}

// Manifest is the canonical immutable candidate snapshot saved at manifest.json.
type Manifest struct {
	LineageID          string       `json:"lineageId"`
	Revision           int          `json:"revision"`
	BaseRef            string       `json:"baseRef,omitempty"`
	CommittedOnly      bool         `json:"committedOnly"`
	UntrackedScope     string       `json:"untrackedScope,omitempty"`
	IntendedUntracked  []string     `json:"intendedUntracked,omitempty"`
	Lenses             []string     `json:"lenses"`
	LensesReason       string       `json:"lensesReason"`
	RequestContextHash string       `json:"requestContextHash,omitempty"`
	CandidateDigest    string       `json:"candidateDigest"`
	Files              []FrozenFile `json:"files"`
	ManifestSHA256     string       `json:"manifestSha256"`
}

// ScopePage returns a bounded paginated view of the frozen snapshot.
type ScopePage struct {
	LineageID      string       `json:"lineageId"`
	Revision       int          `json:"revision"`
	ManifestSHA256 string       `json:"manifestSha256"`
	TotalFiles     int          `json:"totalFiles"`
	Cursor         int          `json:"cursor"`
	Limit          int          `json:"limit"`
	NextCursor     int          `json:"nextCursor"`
	HasMore        bool         `json:"hasMore"`
	Files          []FrozenFile `json:"files"`
	// Mode echoes the requested scope mode. It stays empty for the default "full"
	// mode to preserve wire compatibility and is set to "diff" only for diff scope.
	Mode string `json:"mode,omitempty"`
	// RequestContext carries the SHA-256-verified frozen request-context.txt body.
	// It is populated only on the first page (cursor == 0) and only when the
	// manifest froze a request context, so later pages never repeat the payload.
	RequestContext string `json:"requestContext,omitempty"`
}

// FrozenFileRange is one SHA-256-verified, 1-based line-numbered slice of a frozen file.
type FrozenFileRange struct {
	LineageID      string `json:"lineageId"`
	Revision       int    `json:"revision"`
	ManifestSHA256 string `json:"manifestSha256"`
	Path           string `json:"path"`
	StartLine      int    `json:"startLine"`
	EndLine        int    `json:"endLine"`
	TotalLines     int    `json:"totalLines"`
	HasMore        bool   `json:"hasMore"`
	Content        string `json:"content"`
}

// RevisionRecord archives one reviewed revision snapshot before a correction resets
// the live lineage state, keeping prior findings auditable.
type RevisionRecord struct {
	Revision        int              `json:"revision"`
	CandidateDigest string           `json:"candidateDigest"`
	Advisories      []Finding        `json:"advisories,omitempty"`
	Blockers        []Finding        `json:"blockers,omitempty"`
	RefuterVerdicts []RefuterVerdict `json:"refuterVerdicts,omitempty"`
}

// Finding is a structured review finding emitted by a 4R lens.
type Finding struct {
	ID        string `json:"id"`
	Severity  string `json:"severity"`
	Causality string `json:"causality"`
	Location  string `json:"location"`
	Claim     string `json:"claim"`
	Lens      string `json:"lens,omitempty"`
}

// RefuterVerdict records the refuter's decision on a single severe blocker.
type RefuterVerdict struct {
	FindingID string `json:"findingId"`
	Verdict   string `json:"verdict"`
	Rationale string `json:"rationale,omitempty"`
}

// SubmitRequest submits either one 4R lens's findings or the refuter's verdicts.
type SubmitRequest struct {
	LineageID string           `json:"lineageId"`
	Lens      string           `json:"lens"`
	Findings  []Finding        `json:"findings,omitempty"`
	Verdicts  []RefuterVerdict `json:"verdicts,omitempty"`
}

// MaintenanceEvent records an audited abandon or recover lifecycle transition.
type MaintenanceEvent struct {
	Action         string   `json:"action"`
	PreviousStatus string   `json:"previousStatus,omitempty"`
	Reason         string   `json:"reason"`
	AuditedAt      string   `json:"auditedAt"`
	Issues         []string `json:"issues,omitempty"`
}

// LineageStatus represents the full deterministic state of an RDD lineage.
type LineageStatus struct {
	LineageID          string             `json:"lineageId"`
	Status             string             `json:"status"`
	Revision           int                `json:"revision"`
	ManifestSHA256     string             `json:"manifestSha256"`
	CandidateDigest    string             `json:"candidateDigest"`
	Lenses             []string           `json:"lenses"`
	LensesReason       string             `json:"lensesReason"`
	PendingLenses      []string           `json:"pendingLenses"`
	CompletedLenses    []string           `json:"completedLenses"`
	Advisories         []Finding          `json:"advisories"`
	Blockers           []Finding          `json:"blockers"`
	RefuterVerdicts    []RefuterVerdict   `json:"refuterVerdicts,omitempty"`
	CorrectionBudget   int                `json:"correctionBudget"`
	CorrectionsUsed    int                `json:"correctionsUsed"`
	Authority          string             `json:"authority"`
	ConsentBinding     string             `json:"consentBinding,omitempty"`
	Forecast           *ReviewForecast    `json:"forecast,omitempty"`
	MaintenanceHistory []MaintenanceEvent `json:"maintenanceHistory,omitempty"`
	RevisionHistory    []RevisionRecord   `json:"revisionHistory,omitempty"`
	ScopeReadCount     int                `json:"scopeReadCount,omitempty"`
	ScopeFullyRead     bool               `json:"scopeFullyRead,omitempty"`
	NextAction         string             `json:"nextAction"`
	DeliveryPolicy     string             `json:"deliveryPolicy,omitempty"`
	CreatedAt          string             `json:"createdAt"`
	UpdatedAt          string             `json:"updatedAt"`
}

// AckResult records the burned approval authority for a closed lineage.
type AckResult struct {
	LineageID       string `json:"lineageId"`
	Status          string `json:"status"`
	Authority       string `json:"authority"`
	CandidateDigest string `json:"candidateDigest"`
	DeliveryPolicy  string `json:"deliveryPolicy"`
}

// AbandonResult records the audited abandonment of a non-closed RDD review lineage.
type AbandonResult struct {
	LineageID      string `json:"lineageId"`
	PreviousStatus string `json:"previousStatus"`
	Status         string `json:"status"`
	Authority      string `json:"authority"`
	Reason         string `json:"reason"`
	AuditedAt      string `json:"auditedAt"`
}

// RecoverResult records the audited recovery of a stale, corrupted, or missing-snapshot lineage.
type RecoverResult struct {
	LineageID      string   `json:"lineageId"`
	PreviousStatus string   `json:"previousStatus"`
	Status         string   `json:"status"`
	Authority      string   `json:"authority"`
	Reason         string   `json:"reason"`
	AuditedAt      string   `json:"auditedAt"`
	Issues         []string `json:"issues,omitempty"`
}
