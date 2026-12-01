package sidebar

import (
	"context"
	"time"
)

// UsageFetcher retrieves active agy CLI account quota and credits usage.
type UsageFetcher func(ctx context.Context) UsageSection

// CollectOptions configures sidebar snapshot collection.
type CollectOptions struct {
	HomeDir         string
	SessionID       string
	IncludeGitDiff  bool
	IncludeUsage    bool
	UsageFetcher    UsageFetcher
	TranscriptCache *TranscriptCache
}

// DefaultCollectOptions returns CollectOptions with git diff collection enabled
// and slow subprocess usage polling disabled by default.
func DefaultCollectOptions() CollectOptions {
	return CollectOptions{
		IncludeGitDiff: true,
	}
}

// Snapshot is the UI-agnostic telemetry snapshot for a workspace session.
type Snapshot struct {
	WorkspaceRoot  string              `json:"workspaceRoot"`
	ProjectName    string              `json:"projectName"`
	Branch         string              `json:"branch"`
	IsODDWorkspace bool                `json:"isOddWorkspace"`
	DelegationMode string              `json:"delegationMode,omitempty"`
	RDDEnabled     bool                `json:"rddEnabled"`
	ActiveProfile  string              `json:"activeProfile,omitempty"`
	CollectedAt    time.Time           `json:"collectedAt"`
	Agents         AgentsSection       `json:"agents"`
	Changes        ChangesSection      `json:"changes"`
	Tasks          TasksSection        `json:"tasks"`
	Stats          StatsSection        `json:"stats"`
	Integrations   IntegrationsSection `json:"integrations"`
	Usage          UsageSection        `json:"usage"`
}

// AgentsSection summarizes live orchestrator state, native subagents, and external runner tasks.
type AgentsSection struct {
	State    string              `json:"state"`
	Model    string              `json:"model,omitempty"`
	Native   []AgentEntry        `json:"native,omitempty"`
	External []ExternalTaskEntry `json:"external,omitempty"`
}

// AgentEntry describes a native agy subagent from live-session.json.
type AgentEntry struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Model  string `json:"model"`
	Status string `json:"status"`
}

// ExternalTaskEntry describes a persisted odd_external_run task.
type ExternalTaskEntry struct {
	TaskID       string    `json:"taskId"`
	Role         string    `json:"role"`
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	Effort       string    `json:"effort,omitempty"`
	Turns        int       `json:"turns"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"createdAt,omitzero"`
	UpdatedAt    time.Time `json:"updatedAt"`
	DurationSec  int       `json:"durationSec,omitempty"`
	TotalTokens  int64     `json:"totalTokens,omitempty"`
	SurfaceCount int       `json:"surfaceCount,omitempty"`
	Error        string    `json:"error,omitempty"`
}

// ChangesSection summarizes bounded working tree and index changes.
type ChangesSection struct {
	Clean        bool         `json:"clean"`
	Error        string       `json:"error,omitempty"`
	Files        []FileChange `json:"files,omitempty"`
	TotalFiles   int          `json:"totalFiles"`
	TotalAdded   int          `json:"totalAdded"`
	TotalDeleted int          `json:"totalDeleted"`
}

// FileChange describes a single modified, added, deleted, or untracked file.
type FileChange struct {
	Status  string `json:"status"`
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
}

// TaskEntry describes a single non-dropped todo item for checklist rendering.
type TaskEntry struct {
	ID     int    `json:"id,omitempty"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

// TasksSection summarizes todo progress and the latest RDD review lineage.
type TasksSection struct {
	Done          int         `json:"done"`
	Total         int         `json:"total"`
	Blocked       int         `json:"blocked"`
	Items         []TaskEntry `json:"items,omitempty"`
	ActiveTitle   string      `json:"activeTitle,omitempty"`
	RDDStatus     string      `json:"rddStatus,omitempty"`
	RDDAuthority  string      `json:"rddAuthority,omitempty"`
	RDDRevision   int         `json:"rddRevision,omitempty"`
	RDDBlockers   int         `json:"rddBlockers,omitempty"`
	RDDAdvisories int         `json:"rddAdvisories,omitempty"`
	RDDLabel      string      `json:"rddLabel,omitempty"`
}

// StatsSection summarizes session tokens, context usage, tool calls, and per-model costs.
type StatsSection struct {
	SessionID       string       `json:"sessionId,omitempty"`
	Profile         string       `json:"profile,omitempty"`
	Turns           int          `json:"turns"`
	ToolCalls       int          `json:"toolCalls"`
	NewInputTokens  int64        `json:"newInputTokens"`
	CacheReadTokens int64        `json:"cacheReadTokens"`
	OutputTokens    int64        `json:"outputTokens"`
	CacheHitPct     float64      `json:"cacheHitPct"`
	ContextUsedPct  *float64     `json:"contextUsedPct,omitempty"`
	TotalCostUSD    float64      `json:"totalCostUsd"`
	CostEstimated   bool         `json:"costEstimated"`
	Models          []ModelStats `json:"models,omitempty"`
}

// ModelStats holds per-model token and cost totals sorted by CostUSD desc then Turns desc.
type ModelStats struct {
	Model           string  `json:"model"`
	MatchedKey      string  `json:"matchedKey,omitempty"`
	Turns           int     `json:"turns"`
	NewInputTokens  int64   `json:"newInputTokens"`
	CacheReadTokens int64   `json:"cacheReadTokens"`
	OutputTokens    int64   `json:"outputTokens"`
	CostUSD         float64 `json:"costUsd"`
}

// IntegrationsSection holds workspace integration readiness items.
type IntegrationsSection struct {
	Items []IntegrationStatus `json:"items,omitempty"`
}

// IntegrationStatus describes readiness of an integration without exposing any secrets.
type IntegrationStatus struct {
	Name   string `json:"name"`
	Detail string `json:"detail"`
	Ready  bool   `json:"ready"`
	Kind   string `json:"kind"`
}

// UsageSection summarizes active agy CLI account model quotas and AI credits.
type UsageSection struct {
	Available        bool         `json:"available"`
	Loading          bool         `json:"loading,omitempty"`
	Error            string       `json:"error,omitempty"`
	AuthRequired     bool         `json:"authRequired,omitempty"`
	Groups           []UsageGroup `json:"groups,omitempty"`
	RemainingCredits float64      `json:"remainingCredits,omitempty"`
	CreditsAvailable bool         `json:"creditsAvailable"`
	FetchedAt        time.Time    `json:"fetchedAt,omitzero"`
}

// UsageGroup represents a model quota group returned by `agy -p /usage --output-format json`.
type UsageGroup struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Buckets     []UsageBucket `json:"buckets,omitempty"`
}

// UsageBucket represents a single time-windowed quota bucket within a UsageGroup.
type UsageBucket struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	Window            string    `json:"window,omitempty"`
	RemainingFraction *float64  `json:"remainingFraction,omitempty"`
	ResetTime         time.Time `json:"resetTime,omitzero"`
	Disabled          bool      `json:"disabled,omitempty"`
}
