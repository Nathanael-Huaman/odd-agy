package assets_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Nathanael-Huaman/odd-agy/internal/assets"
)

var expectedRules = []string{
	"rules/odd-01-core.md",
	"rules/odd-02-orchestrator.md",
	"rules/odd-03-tracking.md",
	"rules/odd-04-verification.md",
	"rules/odd-05-rdd.md",
}

var expectedAgents = []string{
	"agents/odd-orchestrator.md",
	"agents/gentle-ai-explore.md",
	"agents/gentle-ai-worker.md",
	"agents/gentle-ai-verify.md",
	"agents/jd-judge-a.md",
	"agents/jd-judge-b.md",
	"agents/jd-fix-agent.md",
	"agents/review-risk.md",
	"agents/review-resilience.md",
	"agents/review-readability.md",
	"agents/review-reliability.md",
	"agents/review-refuter.md",
}

var expectedSkills = []string{
	"skills/odd-status/SKILL.md",
	"skills/odd-rdd/SKILL.md",
	"skills/odd-profile/SKILL.md",
	"skills/odd-doctor/SKILL.md",
	"skills/work-unit-commits/SKILL.md",
	"skills/judgment-day/SKILL.md",
	"skills/branch-pr/SKILL.md",
	"skills/chained-pr/SKILL.md",
	"skills/issue-creation/SKILL.md",
	"skills/comment-writer/SKILL.md",
	"skills/cognitive-doc-design/SKILL.md",
	"skills/gentle-ui-design/SKILL.md",
	"skills/skill-creator/SKILL.md",
	"skills/skill-improver/SKILL.md",
	"skills/rdd-defect-workflow/SKILL.md",
}

var expectedAllowedTools = []string{
	"view_file",
	"write_to_file",
	"replace_file_content",
	"multi_replace_file_content",
	"list_dir",
	"find_by_name",
	"grep_search",
	"run_command",
	"invoke_subagent",
	"send_message",
	"manage_subagents",
	"ask_question",
	"manage_task",
}

var forbiddenPiTokens = []string{
	"subagent_run",
	"subagent_continue",
	"gentle_review_run",
	"gentle_review_capture",
	"gentle_review",
	"gentle_design",
	"ask_user_choice",
	"ask_user_question",
	".atl/skill-registry.md",
}

func TestAllowedAntigravityToolsMatchesSpec(t *testing.T) {
	if len(assets.AllowedAntigravityTools) != len(expectedAllowedTools) {
		t.Fatalf("AllowedAntigravityTools len = %d, want %d: %v", len(assets.AllowedAntigravityTools), len(expectedAllowedTools), assets.AllowedAntigravityTools)
	}
	for _, want := range expectedAllowedTools {
		if !slices.Contains(assets.AllowedAntigravityTools, want) {
			t.Errorf("AllowedAntigravityTools missing %q", want)
		}
	}
}

func TestValidateAllEmbeddedAssets(t *testing.T) {
	if err := assets.ValidateAll(); err != nil {
		t.Fatalf("ValidateAll() unexpected error: %v", err)
	}
}

func TestAssetCountsAndPaths(t *testing.T) {
	rules, err := assets.Rules()
	if err != nil {
		t.Fatalf("Rules() error: %v", err)
	}
	if got := relPaths(rules); !slices.Equal(got, sortedCopy(expectedRules)) {
		t.Fatalf("Rules() paths = %v, want %v", got, sortedCopy(expectedRules))
	}
	for _, r := range rules {
		if r.Category != assets.CategoryRule {
			t.Errorf("rule %s Category = %q, want %q", r.RelPath, r.Category, assets.CategoryRule)
		}
	}

	agents, err := assets.Agents()
	if err != nil {
		t.Fatalf("Agents() error: %v", err)
	}
	if got := relPaths(agents); !slices.Equal(got, sortedCopy(expectedAgents)) {
		t.Fatalf("Agents() paths = %v, want %v", got, sortedCopy(expectedAgents))
	}
	for _, a := range agents {
		if a.Category != assets.CategoryAgent {
			t.Errorf("agent %s Category = %q, want %q", a.RelPath, a.Category, assets.CategoryAgent)
		}
	}

	skills, err := assets.Skills()
	if err != nil {
		t.Fatalf("Skills() error: %v", err)
	}
	if got := relPaths(skills); !slices.Equal(got, sortedCopy(expectedSkills)) {
		t.Fatalf("Skills() paths = %v, want %v", got, sortedCopy(expectedSkills))
	}
	for _, s := range skills {
		if s.Category != assets.CategorySkill {
			t.Errorf("skill %s Category = %q, want %q", s.RelPath, s.Category, assets.CategorySkill)
		}
	}

	all, err := assets.All()
	if err != nil {
		t.Fatalf("All() error: %v", err)
	}
	wantTotal := len(expectedRules) + len(expectedAgents) + len(expectedSkills)
	if len(all) != wantTotal {
		t.Fatalf("All() len = %d, want %d", len(all), wantTotal)
	}
}

func TestRulesContractAndBudget(t *testing.T) {
	rules, err := assets.Rules()
	if err != nil {
		t.Fatalf("Rules() error: %v", err)
	}

	var alwaysOnBytes int
	byPath := map[string]assets.AssetFile{}
	for _, r := range rules {
		byPath[r.RelPath] = r
		if len(r.Content) >= 24000 {
			t.Errorf("rule %s size = %d bytes, must be strictly < 24000", r.RelPath, len(r.Content))
		}
		fm, _, err := assets.ParseFrontmatter(r.Content)
		if err != nil {
			t.Fatalf("rule %s frontmatter parse error: %v", r.RelPath, err)
		}
		if fm.Trigger == "always_on" {
			alwaysOnBytes += len(r.Content)
		}
		if fm.Trigger == "model_decision" && strings.TrimSpace(fm.Description) == "" {
			t.Errorf("model_decision rule %s missing description", r.RelPath)
		}
	}

	if alwaysOnBytes >= 24000 {
		t.Errorf("combined always_on rules size = %d bytes, must be < 24000", alwaysOnBytes)
	}

	// Verify key semantic content in always_on rules
	core := string(byPath["rules/odd-01-core.md"].Content)
	for _, needle := range []string{"Authorize", "Explore", "Resolve", "Classify", "Track", "Implement", "Close", "odd/tasks/", "High-Risk", "Organic Driven Development", "reviewDue: false", "Medium/Large", "> 3", "gentle-ai-explore", "external `explore`", "<= 3` bounded reads"} {
		if !strings.Contains(core, needle) {
			t.Errorf("odd-01-core.md missing %q", needle)
		}
	}
	if strings.Contains(core, "Objective-Driven") {
		t.Errorf("odd-01-core.md must not say Objective-Driven")
	}
	lowerCore := strings.ToLower(core)
	if !strings.Contains(lowerCore, "small") || !strings.Contains(lowerCore, "must not") {
		t.Errorf("odd-01-core.md must explicitly forbid creating odd/tasks/ for small tasks")
	}
	for _, needle := range []string{"Assumption Challenge", "premise", "consequence", "refuter"} {
		if !strings.Contains(core, needle) {
			t.Errorf("odd-01-core.md missing assumption challenge guidance %q", needle)
		}
	}

	tracking := string(byPath["rules/odd-03-tracking.md"].Content)
	for _, needle := range []string{
		"mem_current_project",
		"project_transition_conflict",
		"engram init <project>",
		"mem_search",
		"mem_get_observation",
		"mem_update",
		"mem_save",
		"expected_project",
		"topic_key",
		"odd/<feature>/tasks",
		"mem_context",
		"mem_session_summary",
		"mem_capture_passive",
		"ask-on-risk",
		"chain_strategy=feature-branch-chain",
		"chain_strategy=stacked-to-main",
		"delivery_strategy=single-pr",
		"least recommended",
	} {
		if !strings.Contains(tracking, needle) {
			t.Errorf("odd-03-tracking.md missing %q", needle)
		}
	}
	idxResume := strings.Index(tracking, "**Resume Protocol**")
	idxClosure := strings.Index(tracking, "**Closure & Compaction Recovery**")
	if idxResume < 0 || idxClosure <= idxResume {
		t.Fatalf("odd-03-tracking.md missing ordered Resume Protocol / Closure sections")
	}
	resumeSection := tracking[idxResume:idxClosure]
	idxResumeCurrent := strings.Index(resumeSection, "mem_current_project")
	idxResumeContext := strings.Index(resumeSection, "mem_context")
	idxResumeSearch := strings.Index(resumeSection, "mem_search")
	idxResumeObs := strings.Index(resumeSection, "mem_get_observation")
	if idxResumeCurrent < 0 || idxResumeContext <= idxResumeCurrent || idxResumeSearch <= idxResumeContext || idxResumeObs <= idxResumeSearch {
		t.Errorf("odd-03-tracking.md Resume Protocol must order mem_current_project -> mem_context -> mem_search -> mem_get_observation, got %q", resumeSection)
	}
	for _, needle := range []string{"workspace", "unique", "ambiguous", "project_transition_conflict", "no-project", "mem_list_projects", "ask_question", "project", "engram init <project>"} {
		if !strings.Contains(strings.ToLower(resumeSection), strings.ToLower(needle)) {
			t.Errorf("odd-03-tracking.md Resume Protocol missing %q: %q", needle, resumeSection)
		}
	}
	if count := strings.Count(resumeSection, "mem_context"); count != 1 {
		t.Errorf("odd-03-tracking.md Resume Protocol should reference mem_context once cleanly without repetition, got %d in %q", count, resumeSection)
	}
	idxUnknown := strings.Index(resumeSection, "unknown_project")
	idxResumeSave := strings.Index(resumeSection, "mem_save")
	if idxUnknown < 0 || idxResumeSave <= idxUnknown {
		t.Errorf("odd-03-tracking.md Resume Protocol must document unknown_project -> mem_save fallback, got %q", resumeSection)
	}
	for _, needle := range []string{"brand-new", "empty initial state", "without retrying or blocking"} {
		if !strings.Contains(strings.ToLower(resumeSection), needle) {
			t.Errorf("odd-03-tracking.md Resume Protocol missing brand-new repo guidance %q: %q", needle, resumeSection)
		}
	}
	idxTrackFeature := strings.Index(tracking, "chain_strategy=feature-branch-chain")
	idxTrackMain := strings.Index(tracking, "chain_strategy=stacked-to-main")
	idxTrackSingle := strings.Index(tracking, "delivery_strategy=single-pr")
	if idxTrackFeature < 0 || idxTrackMain <= idxTrackFeature || idxTrackSingle <= idxTrackMain {
		t.Errorf("odd-03-tracking.md must preserve exact option order: feature-branch-chain -> stacked-to-main -> single-pr")
	}
	if !strings.Contains(strings.ToLower(tracking), "compaction") {
		t.Errorf("odd-03-tracking.md missing post-compaction recovery guidance")
	}

	verif := string(byPath["rules/odd-04-verification.md"].Content)
	for _, needle := range []string{"quota", "exhausted", "new hypothesis"} {
		if !strings.Contains(strings.ToLower(verif), needle) {
			t.Errorf("odd-04-verification.md missing %q", needle)
		}
	}

	rddRule := string(byPath["rules/odd-05-rdd.md"].Content)
	for _, needle := range []string{
		"odd_review_consent",
		"consent_required",
		"ask_question",
		"granted",
		"declined",
		"lineageId",
		"odd_review_run_lenses",
		"nativeLensesPending",
		"PreToolUse",
		"agy-native",
		"external-mcp",
		"invoke_subagent",
		"odd_external_run",
		"read_review_scope",
		"submit_review_findings",
		"submittedToLineage",
		"odd_review_submit",
		"odd_review_status",
		"odd_review_ack",
		"causality",
		"location",
		"claim",
		"workspaceRoot",
		"waitSeconds",
		"120",
		"odd_external_status",
		"taskId",
		"runningLenses",
		"executedLenses[].fallbackToNative: true",
		"fallbackToNative",
		"fallback_to_native",
		"3m0s",
		"untrackedScope",
		"intendedUntracked",
		"untrackedFiles",
		"forecast",
		"estimatedModelRuns",
		"consentBinding",
		"sha256:",
		"odd_review_abandon",
		"odd_review_recover",
		"force_ask",
	} {
		if !strings.Contains(rddRule, needle) {
			t.Errorf("odd-05-rdd.md missing %q", needle)
		}
	}
	if strings.Contains(rddRule, "completes with `fallbackToNative: true` / `nativeLensesPending`") {
		t.Errorf("odd-05-rdd.md must not imply fallbackToNative is top-level")
	}
	lowerRddRule := strings.ToLower(rddRule)
	for _, phrase := range []string{"parallel", "risk tier", "lenses", "explain", "single parallel", "one by one", `status: "running"`, "attach", "duplicate"} {
		if !strings.Contains(lowerRddRule, phrase) {
			t.Errorf("odd-05-rdd.md missing pre-consent/parallel/polling guidance %q", phrase)
		}
	}

	orch := string(byPath["rules/odd-02-orchestrator.md"].Content)
	for _, needle := range []string{
		"full-delegation",
		"organic",
		"gentle-ai-worker",
		"gentle-ai-explore",
		"gentle-ai-verify",
		"Allowed edit surfaces",
		"odd_external_run",
		"odd_external_continue",
		"odd_external_status",
		"odd_review_run_lenses",
		"odd_review_status",
		"nativeLensesPending",
		"PreToolUse",
		"agy-native",
		"external-mcp",
		"profiles.json",
		"3 bounded reads",
		"Medium/Large",
		"> 3",
		`role: "explore"`,
		"invoke_subagent",
		"manage_subagents",
		"duplicate",
		"Risk: none",
		"Risk: item N",
		"lineageId",
		"review-*",
		"waitSeconds",
		"120",
		"taskId",
		"runningLenses",
		"executedLenses[].fallbackToNative: true",
		"fallbackToNative",
		"fallback_to_native",
		"3m0s",
	} {
		if !strings.Contains(orch, needle) {
			t.Errorf("odd-02-orchestrator.md missing %q", needle)
		}
	}
	if idxMed, idxSmall := strings.Index(orch, "Medium/Large"), strings.Index(orch, "3 bounded reads"); idxMed < 0 || idxSmall <= idxMed {
		t.Errorf("odd-02-orchestrator.md must lead Explore with Medium/Large delegation before the 3 bounded reads exception")
	}
	if strings.Contains(orch, "Otherwise, invoke `gentle-ai-explore` (`flash`, read-only) via `invoke_subagent`") {
		t.Errorf("odd-02-orchestrator.md must not hardcode invoke_subagent for explore without profile routing")
	}
	if strings.Contains(orch, "returns `fallbackToNative: true` / `nativeLensesPending`") {
		t.Errorf("odd-02-orchestrator.md must not imply fallbackToNative is top-level")
	}
	lowerOrch := strings.ToLower(orch)
	for _, phrase := range []string{"single parallel", `status: "running"`, "attach", "exhausted", "context backstop", "quota"} {
		if !strings.Contains(lowerOrch, phrase) {
			t.Errorf("odd-02-orchestrator.md missing %q", phrase)
		}
	}
}

func TestAgentsContractAndToolAllowlist(t *testing.T) {
	agents, err := assets.Agents()
	if err != nil {
		t.Fatalf("Agents() error: %v", err)
	}

	byPath := map[string]assets.AssetFile{}
	for _, a := range agents {
		byPath[a.RelPath] = a
		fm, _, err := assets.ParseFrontmatter(a.Content)
		if err != nil {
			t.Fatalf("agent %s frontmatter parse error: %v", a.RelPath, err)
		}
		if strings.TrimSpace(fm.Name) == "" {
			t.Errorf("agent %s missing name", a.RelPath)
		}
		if strings.TrimSpace(fm.Description) == "" {
			t.Errorf("agent %s missing description", a.RelPath)
		}
		if len(fm.Tools) == 0 {
			t.Errorf("agent %s has empty tools list", a.RelPath)
		}
		for _, tool := range fm.Tools {
			if !slices.Contains(assets.AllowedAntigravityTools, tool) {
				t.Errorf("agent %s uses disallowed tool %q", a.RelPath, tool)
			}
		}
	}

	orchFM, _, _ := assets.ParseFrontmatter(byPath["agents/odd-orchestrator.md"].Content)
	if orchFM.MainAgent == nil || !*orchFM.MainAgent {
		t.Errorf("odd-orchestrator must set mainAgent: true")
	}
	if orchFM.Subagent == nil || *orchFM.Subagent {
		t.Errorf("odd-orchestrator must set subagent: false")
	}
	if slices.Contains(orchFM.Tools, "replace_file_content") || slices.Contains(orchFM.Tools, "multi_replace_file_content") {
		t.Errorf("odd-orchestrator must omit replace_file_content and multi_replace_file_content")
	}
	orchAgent := string(byPath["agents/odd-orchestrator.md"].Content)
	for _, needle := range []string{
		"odd_review_consent",
		"consent_required",
		"ask_question",
		"granted",
		"declined",
		"odd_review_run_lenses",
		"nativeLensesPending",
		"PreToolUse",
		"agy-native",
		"external-mcp",
		"3 bounded reads",
		"Medium/Large",
		"> 3",
		`role: "explore"`,
		"odd-agy/odd_external_run",
		"invoke_subagent",
		"manage_subagents",
		"duplicate",
		"Risk: none",
		"Risk: item N",
		"lineageId",
		"review-*",
		"workspaceRoot",
		"odd_external_status",
		"waitSeconds",
		"120",
		"taskId",
		"runningLenses",
		"executedLenses[].fallbackToNative: true",
		"fallbackToNative",
		"fallback_to_native",
		"odd_review_status",
		"3m0s",
	} {
		if !strings.Contains(orchAgent, needle) {
			t.Errorf("odd-orchestrator.md missing %q", needle)
		}
	}
	if idxMed, idxSmall := strings.Index(orchAgent, "Medium/Large"), strings.Index(orchAgent, "3 bounded reads"); idxMed < 0 || idxSmall <= idxMed {
		t.Errorf("odd-orchestrator.md must lead Explore with Medium/Large delegation before the 3 bounded reads exception")
	}
	if strings.Contains(orchAgent, "completes with `fallbackToNative: true` / `nativeLensesPending`") {
		t.Errorf("odd-orchestrator.md must not imply fallbackToNative is top-level")
	}
	lowerOrchAgent := strings.ToLower(orchAgent)
	for _, phrase := range []string{"single parallel", `status: "running"`, "attach", "exhausted", "context backstop", "quota"} {
		if !strings.Contains(lowerOrchAgent, phrase) {
			t.Errorf("odd-orchestrator.md missing %q", phrase)
		}
	}

	workerAgent := string(byPath["agents/gentle-ai-worker.md"].Content)
	for _, needle := range []string{"mem_search", "mem_get_observation", "mem_update", "mem_save", "expected_project", "topic_key"} {
		if !strings.Contains(workerAgent, needle) {
			t.Errorf("gentle-ai-worker.md missing %q", needle)
		}
	}

	for _, writerPath := range []string{"agents/gentle-ai-worker.md", "agents/jd-fix-agent.md"} {
		fm, _, _ := assets.ParseFrontmatter(byPath[writerPath].Content)
		if fm.InheritCustomizations == nil || *fm.InheritCustomizations {
			t.Errorf("%s must set inheritCustomizations: false", writerPath)
		}
	}

	readOnlyAgents := []string{
		"agents/gentle-ai-explore.md",
		"agents/gentle-ai-verify.md",
		"agents/jd-judge-a.md",
		"agents/jd-judge-b.md",
		"agents/review-risk.md",
		"agents/review-resilience.md",
		"agents/review-readability.md",
		"agents/review-reliability.md",
		"agents/review-refuter.md",
	}
	for _, roPath := range readOnlyAgents {
		fm, _, _ := assets.ParseFrontmatter(byPath[roPath].Content)
		for _, writeTool := range []string{"write_to_file", "replace_file_content", "multi_replace_file_content"} {
			if slices.Contains(fm.Tools, writeTool) {
				t.Errorf("read-only agent %s must not include %q", roPath, writeTool)
			}
		}
	}

	mcpAgents := []string{
		"agents/odd-orchestrator.md",
		"agents/gentle-ai-worker.md",
		"agents/review-risk.md",
		"agents/review-resilience.md",
		"agents/review-readability.md",
		"agents/review-reliability.md",
		"agents/review-refuter.md",
	}
	for _, mcpPath := range mcpAgents {
		fm, _, _ := assets.ParseFrontmatter(byPath[mcpPath].Content)
		if fm.InheritMcp == nil || !*fm.InheritMcp {
			t.Errorf("%s must declare inheritMcp: true", mcpPath)
		}
		if slices.Contains(fm.Tools, "call_mcp_tool") {
			t.Errorf("%s must not include call_mcp_tool in tools", mcpPath)
		}
	}
}

func TestReviewAgentsNarrowedToolAllowlist(t *testing.T) {
	agents, err := assets.Agents()
	if err != nil {
		t.Fatalf("Agents() error: %v", err)
	}

	reviewPaths := []string{
		"agents/review-risk.md",
		"agents/review-resilience.md",
		"agents/review-readability.md",
		"agents/review-reliability.md",
		"agents/review-refuter.md",
	}
	byPath := map[string]assets.AssetFile{}
	for _, a := range agents {
		byPath[a.RelPath] = a
	}

	forbiddenLiveTools := []string{"grep_search", "find_by_name", "list_dir", "run_command"}
	for _, relPath := range reviewPaths {
		af, ok := byPath[relPath]
		if !ok {
			t.Fatalf("missing review agent %s", relPath)
		}
		fm, _, err := assets.ParseFrontmatter(af.Content)
		if err != nil {
			t.Fatalf("%s frontmatter parse error: %v", relPath, err)
		}
		for _, tool := range forbiddenLiveTools {
			if slices.Contains(fm.Tools, tool) {
				t.Errorf("%s must omit live-worktree tool %q, got tools %v", relPath, tool, fm.Tools)
			}
		}
		if !slices.Contains(fm.Tools, "view_file") {
			t.Errorf("%s must still include view_file, got tools %v", relPath, fm.Tools)
		}
		if len(fm.Tools) != 1 {
			t.Errorf("%s must declare exactly [view_file], got tools %v", relPath, fm.Tools)
		}
	}
}

func TestReviewAgentsScopePaginationAndRubricContract(t *testing.T) {
	agents, err := assets.Agents()
	if err != nil {
		t.Fatalf("Agents() error: %v", err)
	}
	byPath := map[string]assets.AssetFile{}
	for _, a := range agents {
		byPath[a.RelPath] = a
	}

	reviewPaths := []string{
		"agents/review-risk.md",
		"agents/review-resilience.md",
		"agents/review-readability.md",
		"agents/review-reliability.md",
		"agents/review-refuter.md",
	}
	for _, relPath := range reviewPaths {
		af, ok := byPath[relPath]
		if !ok {
			t.Fatalf("missing review agent %s", relPath)
		}
		text := string(af.Content)
		for _, needle := range []string{
			"hasMore",
			"requestContext",
			"read_review_scope",
			"odd_review_scope",
			"read_review_file",
			"odd_review_file",
			"cursor: 0",
			"view_file",
			"SEVERE",
			"BLOCKER",
			"WARNING",
			"SUGGESTION",
			"causality",
			"candidate",
			"pre_existing",
			"unknown",
			"id",
			"severity",
			"location",
			"claim",
			"submit_review_findings",
			"odd_review_submit",
		} {
			if !strings.Contains(text, needle) {
				t.Errorf("%s must reference %q", relPath, needle)
			}
		}
		if !strings.Contains(strings.ToLower(text), "live worktree") {
			t.Errorf("%s must forbid inspecting live worktree files", relPath)
		}
		if strings.Contains(strings.ToLower(text), "origin") {
			t.Errorf("%s must use causality instead of origin", relPath)
		}
		if strings.Contains(text, "severe") {
			t.Errorf("%s must not contain lowercase severe schema instructions", relPath)
		}
		if strings.Contains(text, "pre-existing") {
			t.Errorf("%s must not use hyphenated pre-existing", relPath)
		}
	}

	// Every review lens must document the frozen line-range reader exposed by the
	// diff-first sandbox: exact (path, startLine, endLine) reads against the frozen
	// snapshot, never live worktree files.
	for _, relPath := range reviewPaths {
		text := string(byPath[relPath].Content)
		for _, needle := range []string{
			"read_review_file",
			"odd_review_file",
			"(path, startLine, endLine)",
			"frozen snapshot",
		} {
			if !strings.Contains(text, needle) {
				t.Errorf("%s must document frozen range reads via %q", relPath, needle)
			}
		}
	}

	// The 4R lenses consume diff-first scope pages, which report totalLines per
	// file; the refuter verifies blockers instead, so it is exempt.
	for _, relPath := range []string{
		"agents/review-risk.md",
		"agents/review-resilience.md",
		"agents/review-readability.md",
		"agents/review-reliability.md",
	} {
		text := string(byPath[relPath].Content)
		if !strings.Contains(text, "totalLines") {
			t.Errorf("%s must document diff-first scope pages carrying totalLines", relPath)
		}
	}

	refuter := string(byPath["agents/review-refuter.md"].Content)
	for _, needle := range []string{"read_review_blockers", "odd_review_status", "refuterVerdicts", "confirmed", "refuted", "unknown"} {
		if !strings.Contains(refuter, needle) {
			t.Errorf("agents/review-refuter.md must reference %q", needle)
		}
	}

	// The refuter contract must document the exact RefuterVerdict schema for the
	// submitted payload: only findingId, verdict, and rationale. The 4R finding
	// fields (id/severity/causality/location/claim) belong to the evaluated input
	// findings fetched via read_review_blockers / odd_review_status.
	submissionIdx := strings.Index(refuter, "## 4. Structured Submission")
	if submissionIdx < 0 {
		t.Fatalf("agents/review-refuter.md missing ## 4. Structured Submission section")
	}
	submission := refuter[submissionIdx:]
	for _, needle := range []string{
		"read_review_blockers",
		"odd_review_status",
		"`refuterVerdicts`",
		"`findingId`",
		"`verdict`",
		"`rationale`",
		"RefuterVerdict",
		"silently discarded on unmarshal",
	} {
		if !strings.Contains(submission, needle) {
			t.Errorf("agents/review-refuter.md Structured Submission must reference %q", needle)
		}
	}

	// The documented payload example must unmarshal into entries carrying exactly
	// the RefuterVerdict keys, proving the contract never advertises extra fields.
	const payloadMarker = "Accepted payload shape: `"
	payloadIdx := strings.Index(submission, payloadMarker)
	if payloadIdx < 0 {
		t.Fatalf("agents/review-refuter.md missing documented refuterVerdicts payload shape")
	}
	payloadRest := submission[payloadIdx+len(payloadMarker):]
	payloadEnd := strings.Index(payloadRest, "`")
	if payloadEnd < 0 {
		t.Fatalf("agents/review-refuter.md payload example is not backtick-delimited")
	}
	var payload struct {
		RefuterVerdicts []map[string]any `json:"refuterVerdicts"`
	}
	if err := json.Unmarshal([]byte(payloadRest[:payloadEnd]), &payload); err != nil {
		t.Fatalf("agents/review-refuter.md payload example is not valid JSON: %v", err)
	}
	if len(payload.RefuterVerdicts) == 0 {
		t.Fatalf("agents/review-refuter.md payload example has no refuterVerdicts entries")
	}
	wantVerdictKeys := []string{"findingId", "rationale", "verdict"}
	for i, verdict := range payload.RefuterVerdicts {
		gotKeys := make([]string, 0, len(verdict))
		for key := range verdict {
			gotKeys = append(gotKeys, key)
		}
		slices.Sort(gotKeys)
		if !slices.Equal(gotKeys, wantVerdictKeys) {
			t.Errorf("agents/review-refuter.md refuterVerdicts[%d] keys = %v, want exactly %v (no severity/causality/location/claim)", i, gotKeys, wantVerdictKeys)
		}
	}
	if !strings.Contains(submission, "Do NOT emit `severity` / `causality` / `location` / `claim`") {
		t.Errorf("agents/review-refuter.md Structured Submission must forbid emitting 4R finding fields inside refuterVerdicts")
	}
}

// TestExternalAgentBudgetOverflowAskBeforeRaisingCap enforces S13/T12c: the
// overflow rule must never allow silently or permanently raising external-agent
// budgets. All three orchestration contracts must document the same ask-first
// flow (maxReviewFileReads / max_turns / ask_question for temporary cap rises),
// and the combined always-on rules must stay well under the 24000-byte budget.
func TestExternalAgentBudgetOverflowAskBeforeRaisingCap(t *testing.T) {
	const (
		hardAlwaysOnBudget  = 24000
		minAlwaysOnHeadroom = 4000
	)

	rules, err := assets.Rules()
	if err != nil {
		t.Fatalf("Rules() error: %v", err)
	}
	agents, err := assets.Agents()
	if err != nil {
		t.Fatalf("Agents() error: %v", err)
	}

	ruleByPath := map[string]assets.AssetFile{}
	var alwaysOnBytes int
	for _, r := range rules {
		ruleByPath[r.RelPath] = r
		fm, _, err := assets.ParseFrontmatter(r.Content)
		if err != nil {
			t.Fatalf("rule %s frontmatter parse error: %v", r.RelPath, err)
		}
		if fm.Trigger == "always_on" {
			alwaysOnBytes += len(r.Content)
		}
	}
	agentByPath := map[string]assets.AssetFile{}
	for _, a := range agents {
		agentByPath[a.RelPath] = a
	}

	// Always-on rules (odd-01-core + odd-02-orchestrator) must remain well under
	// the 24000-byte prompt budget so the overflow rule never crowds them out.
	if alwaysOnBytes >= hardAlwaysOnBudget {
		t.Fatalf("combined always_on rules size = %d bytes, must be < %d", alwaysOnBytes, hardAlwaysOnBudget)
	}
	if headroom := hardAlwaysOnBudget - alwaysOnBytes; headroom < minAlwaysOnHeadroom {
		t.Errorf("combined always_on rules size = %d bytes leaves only %d bytes headroom, want >= %d (must stay well under %d)", alwaysOnBytes, headroom, minAlwaysOnHeadroom, hardAlwaysOnBudget)
	}
	coreRule, ok := ruleByPath["rules/odd-01-core.md"]
	if !ok {
		t.Fatalf("missing rules/odd-01-core.md")
	}
	orchRule, ok := ruleByPath["rules/odd-02-orchestrator.md"]
	if !ok {
		t.Fatalf("missing rules/odd-02-orchestrator.md")
	}
	if got, want := alwaysOnBytes, len(coreRule.Content)+len(orchRule.Content); got != want {
		t.Errorf("always_on bytes = %d, want exactly odd-01-core + odd-02-orchestrator = %d", got, want)
	}

	cases := []struct {
		relPath string
		marker  string
		content string
	}{
		{
			relPath: "rules/odd-02-orchestrator.md",
			marker:  "**Temporary budget overflow (ask before raising caps)**",
			content: string(orchRule.Content),
		},
		{
			relPath: "rules/odd-05-rdd.md",
			marker:  "**Overflow ask-before-raising-cap**",
			content: string(ruleByPath["rules/odd-05-rdd.md"].Content),
		},
		{
			relPath: "agents/odd-orchestrator.md",
			marker:  "**Temporary budget overflow — ask before raising caps**",
			content: string(agentByPath["agents/odd-orchestrator.md"].Content),
		},
	}

	for _, tc := range cases {
		if tc.content == "" {
			t.Fatalf("missing asset %s", tc.relPath)
		}
		section := ruleBulletLine(tc.content, tc.marker)
		if section == "" {
			t.Fatalf("%s missing overflow rule bullet %q", tc.relPath, tc.marker)
		}
		for _, needle := range []string{
			"maxReviewFileReads",
			"maxTurns",
			"max_turns",
			"ask_question",
			"reviewFileReadBudgetHit",
			"40",
			"24",
			"odd_review_run_lenses",
			"odd_external_continue",
			"native",
			"scope",
			"silently",
			"temporarily",
		} {
			if !strings.Contains(section, needle) {
				t.Errorf("%s overflow rule must mention %q, got %q", tc.relPath, needle, section)
			}
		}
		if !strings.Contains(strings.ToLower(section), "never raise") && !strings.Contains(strings.ToLower(section), "do not silently") {
			t.Errorf("%s overflow rule must explicitly forbid silently/permanently raising caps, got %q", tc.relPath, section)
		}
	}
}

// ruleBulletLine returns the single bullet line containing marker, or "" when
// the marker is absent.
func ruleBulletLine(content, marker string) string {
	for _, line := range strings.Split(content, "\n") {
		if strings.Contains(line, marker) {
			return line
		}
	}
	return ""
}

func TestZeroPiOnlyTokensAcrossAllAssets(t *testing.T) {
	all, err := assets.All()
	if err != nil {
		t.Fatalf("All() error: %v", err)
	}
	for _, af := range all {
		text := string(af.Content)
		for _, tok := range forbiddenPiTokens {
			if strings.Contains(text, tok) {
				t.Errorf("asset %s contains forbidden Pi-only token %q", af.RelPath, tok)
			}
		}
	}
}

func TestReviewAgentsAndSkillSchemaAlignment(t *testing.T) {
	agents, err := assets.Agents()
	if err != nil {
		t.Fatalf("Agents() error: %v", err)
	}
	skills, err := assets.Skills()
	if err != nil {
		t.Fatalf("Skills() error: %v", err)
	}

	var targets []assets.AssetFile
	for _, a := range agents {
		if strings.HasPrefix(a.RelPath, "agents/review-") {
			targets = append(targets, a)
		}
	}
	for _, s := range skills {
		if s.RelPath == "skills/rdd-defect-workflow/SKILL.md" {
			targets = append(targets, s)
		}
	}
	if len(targets) != 6 {
		t.Fatalf("expected 5 review-* agents + 1 rdd-defect-workflow skill, got %d", len(targets))
	}

	for _, af := range targets {
		text := string(af.Content)
		if !strings.Contains(text, "SEVERE") {
			t.Errorf("%s must reference uppercase SEVERE", af.RelPath)
		}
		if !strings.Contains(text, "causality") {
			t.Errorf("%s must reference causality field", af.RelPath)
		}
		if !strings.Contains(text, "pre_existing") {
			t.Errorf("%s must reference pre_existing causality value", af.RelPath)
		}
		if strings.Contains(text, "pre-existing") {
			t.Errorf("%s must not use hyphenated pre-existing", af.RelPath)
		}
		if strings.Contains(strings.ToLower(text), "origin") {
			t.Errorf("%s must use causality instead of origin", af.RelPath)
		}
		if strings.Contains(text, "severe") {
			t.Errorf("%s must not contain lowercase severe schema instructions", af.RelPath)
		}
		if strings.HasPrefix(af.RelPath, "agents/review-") {
			for _, needle := range []string{
				"read_review_scope",
				"odd_review_scope",
				"submit_review_findings",
				"odd_review_submit",
				"id",
				"severity",
				"BLOCKER",
				"WARNING",
				"SUGGESTION",
				"candidate",
				"unknown",
				"location",
				"claim",
			} {
				if !strings.Contains(text, needle) {
					t.Errorf("%s must reference %q", af.RelPath, needle)
				}
			}
			if !strings.Contains(strings.ToLower(text), "live worktree") {
				t.Errorf("%s must forbid inspecting live worktree files", af.RelPath)
			}
		}
	}

	var rddSkill string
	var chainedPRSkill string
	for _, s := range skills {
		switch s.RelPath {
		case "skills/odd-rdd/SKILL.md":
			rddSkill = string(s.Content)
		case "skills/chained-pr/SKILL.md":
			chainedPRSkill = string(s.Content)
		}
	}
	for _, needle := range []string{
		"ask-on-risk",
		"chain_strategy=feature-branch-chain",
		"chain_strategy=stacked-to-main",
		"delivery_strategy=single-pr",
	} {
		if !strings.Contains(chainedPRSkill, needle) {
			t.Errorf("skills/chained-pr/SKILL.md missing %q", needle)
		}
	}
	idxFeature := strings.Index(chainedPRSkill, "chain_strategy=feature-branch-chain")
	idxMain := strings.Index(chainedPRSkill, "chain_strategy=stacked-to-main")
	idxSingle := strings.Index(chainedPRSkill, "delivery_strategy=single-pr")
	if idxFeature < 0 || idxMain <= idxFeature || idxSingle <= idxMain {
		t.Errorf("skills/chained-pr/SKILL.md must preserve exact option order: feature-branch-chain -> stacked-to-main -> single-pr")
	}
	lowerChainedPR := strings.ToLower(chainedPRSkill)
	for _, phrase := range []string{"functional slice", "implementation", "own tests", "implementation-only", "test-only"} {
		if !strings.Contains(lowerChainedPR, phrase) {
			t.Errorf("skills/chained-pr/SKILL.md missing slice-test pairing guidance %q", phrase)
		}
	}
	for _, needle := range []string{
		"odd_review_consent",
		"ask_question",
		"lineageId",
		"odd_review_run_lenses",
		"nativeLensesPending",
		"PreToolUse",
		"agy-native",
		"external-mcp",
		"invoke_subagent",
		"odd_external_run",
		"read_review_scope",
		"submit_review_findings",
		"submittedToLineage",
		"odd_review_submit",
		"odd_review_status",
		"odd_review_ack",
		"causality",
		"location",
		"claim",
		"workspaceRoot",
		"odd_external_status",
		"waitSeconds",
		"120",
		"taskId",
		"runningLenses",
		"executedLenses[].fallbackToNative: true",
		"fallbackToNative",
		"fallback_to_native",
		"3m0s",
		"untrackedScope",
		"intendedUntracked",
		"untrackedFiles",
		"forecast",
		"consentBinding",
		"odd_review_abandon",
		"odd_review_recover",
	} {
		if !strings.Contains(rddSkill, needle) {
			t.Errorf("skills/odd-rdd/SKILL.md missing %q", needle)
		}
	}
	if strings.Contains(rddSkill, "completes with `fallbackToNative: true` / `nativeLensesPending`") {
		t.Errorf("skills/odd-rdd/SKILL.md must not imply fallbackToNative is top-level")
	}
	lowerRddSkill := strings.ToLower(rddSkill)
	for _, phrase := range []string{"parallel", "risk tier", "lenses", "explain", "single parallel", "one by one", `status: "running"`, "attach", "duplicate"} {
		if !strings.Contains(lowerRddSkill, phrase) {
			t.Errorf("skills/odd-rdd/SKILL.md missing pre-consent/parallel/polling guidance %q", phrase)
		}
	}
}

func TestValidateFSNegativeCases(t *testing.T) {
	baseFS := cloneEmbeddedToMapFS(t)

	t.Run("rejects agent declaring call_mcp_tool in tools", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		m["agents/gentle-ai-explore.md"] = &fstest.MapFile{
			Data: []byte("---\nname: gentle-ai-explore\ndescription: Explore.\nsubagent: true\ntools: [view_file, call_mcp_tool]\n---\n\nExplore.\n"),
		}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "call_mcp_tool") {
			t.Fatalf("ValidateFS() err = %v, want error mentioning call_mcp_tool", err)
		}
	})

	t.Run("rejects unknown tool name", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		m["agents/gentle-ai-explore.md"] = &fstest.MapFile{
			Data: []byte("---\nname: gentle-ai-explore\ndescription: Explore.\nsubagent: true\ntools: [view_file, nonexistent_tool]\n---\n\nExplore.\n"),
		}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "nonexistent_tool") {
			t.Fatalf("ValidateFS() err = %v, want error mentioning nonexistent_tool", err)
		}
	})

	t.Run("rejects oversized rule >= 24000 bytes", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		bigBody := strings.Repeat("a", 24000)
		m["rules/odd-03-tracking.md"] = &fstest.MapFile{
			Data: []byte("---\ntrigger: model_decision\ndescription: Tracking.\n---\n\n" + bigBody),
		}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "24000") {
			t.Fatalf("ValidateFS() err = %v, want size limit error", err)
		}
	})

	t.Run("rejects missing frontmatter", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		m["skills/odd-status/SKILL.md"] = &fstest.MapFile{
			Data: []byte("# odd-status\n\nNo frontmatter here.\n"),
		}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "frontmatter") {
			t.Fatalf("ValidateFS() err = %v, want frontmatter error", err)
		}
	})

	t.Run("rejects Pi-only token leak", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		orig := m["skills/odd-status/SKILL.md"].Data
		m["skills/odd-status/SKILL.md"] = &fstest.MapFile{
			Data: append(append([]byte(nil), orig...), []byte("\nUse subagent_run here.\n")...),
		}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "subagent_run") {
			t.Fatalf("ValidateFS() err = %v, want Pi token error", err)
		}
	})

	t.Run("rejects skill folder name mismatch", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		m["skills/odd-status/SKILL.md"] = &fstest.MapFile{
			Data: []byte("---\nname: wrong-name\ndescription: Status.\n---\n\nBody.\n"),
		}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "wrong-name") {
			t.Fatalf("ValidateFS() err = %v, want name mismatch error", err)
		}
	})

	t.Run("rejects orchestrator with replace_file_content", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		data := bytes.ReplaceAll(m["agents/odd-orchestrator.md"].Data, []byte("view_file"), []byte("view_file, replace_file_content"))
		m["agents/odd-orchestrator.md"] = &fstest.MapFile{Data: data}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "replace_file_content") {
			t.Fatalf("ValidateFS() err = %v, want orchestrator edit tool error", err)
		}
	})

	t.Run("rejects worker missing inheritCustomizations false", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		data := bytes.ReplaceAll(m["agents/gentle-ai-worker.md"].Data, []byte("inheritCustomizations: false\n"), []byte(""))
		m["agents/gentle-ai-worker.md"] = &fstest.MapFile{Data: data}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "inheritCustomizations") {
			t.Fatalf("ValidateFS() err = %v, want inheritCustomizations error", err)
		}
	})

	t.Run("rejects read-only agent with write_to_file", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		data := bytes.ReplaceAll(m["agents/review-risk.md"].Data, []byte("view_file"), []byte("view_file, write_to_file"))
		m["agents/review-risk.md"] = &fstest.MapFile{Data: data}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "write_to_file") {
			t.Fatalf("ValidateFS() err = %v, want read-only write_to_file error", err)
		}
	})

	t.Run("rejects review agent with live-worktree search tool grep_search", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		data := bytes.ReplaceAll(m["agents/review-risk.md"].Data, []byte("tools: [view_file]"), []byte("tools: [view_file, grep_search]"))
		m["agents/review-risk.md"] = &fstest.MapFile{Data: data}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "grep_search") {
			t.Fatalf("ValidateFS() err = %v, want error mentioning grep_search", err)
		}
	})

	t.Run("rejects review agent with live-worktree search tool find_by_name", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		data := bytes.ReplaceAll(m["agents/review-risk.md"].Data, []byte("tools: [view_file]"), []byte("tools: [view_file, find_by_name]"))
		m["agents/review-risk.md"] = &fstest.MapFile{Data: data}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "find_by_name") {
			t.Fatalf("ValidateFS() err = %v, want error mentioning find_by_name", err)
		}
	})

	t.Run("rejects review agent with live-worktree list_dir and run_command", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		data := bytes.ReplaceAll(m["agents/review-risk.md"].Data, []byte("tools: [view_file]"), []byte("tools: [view_file, list_dir, run_command]"))
		m["agents/review-risk.md"] = &fstest.MapFile{Data: data}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "list_dir") {
			t.Fatalf("ValidateFS() err = %v, want error mentioning list_dir", err)
		}
	})

	t.Run("rejects model_decision rule missing description", func(t *testing.T) {
		m := cloneMapFS(baseFS)
		m["rules/odd-05-rdd.md"] = &fstest.MapFile{
			Data: []byte("---\ntrigger: model_decision\n---\n\nRDD body.\n"),
		}
		if err := assets.ValidateFS(m); err == nil || !strings.Contains(err.Error(), "description") {
			t.Fatalf("ValidateFS() err = %v, want missing description error", err)
		}
	})
}

func relPaths(items []assets.AssetFile) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.RelPath
	}
	return out
}

func sortedCopy(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

func cloneEmbeddedToMapFS(t *testing.T) fstest.MapFS {
	t.Helper()
	all, err := assets.All()
	if err != nil {
		t.Fatalf("All() failed while building test fixture: %v", err)
	}
	m := fstest.MapFS{}
	for _, af := range all {
		m[af.RelPath] = &fstest.MapFile{
			Data: slices.Clone(af.Content),
			Mode: fs.FileMode(0o644),
		}
	}
	return m
}

func cloneMapFS(src fstest.MapFS) fstest.MapFS {
	dst := make(fstest.MapFS, len(src))
	for k, v := range src {
		dst[k] = &fstest.MapFile{
			Data: slices.Clone(v.Data),
			Mode: v.Mode,
		}
	}
	return dst
}
