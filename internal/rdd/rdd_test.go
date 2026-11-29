package rdd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Nathanael-Huaman/odd-agy/internal/config"
)

func initTempRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test User")
	t.Cleanup(func() {
		candRoot := filepath.Join(dir, ".git", "odd-agy", "candidates")
		_ = filepath.WalkDir(candRoot, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				_ = os.Chmod(path, 0o755)
			} else {
				_ = os.Chmod(path, 0o644)
			}
			return nil
		})
	})
	return dir
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, dir, rel, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestModeToggle(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	res, err := eng.Mode("status")
	if err != nil {
		t.Fatalf("Mode(status) failed: %v", err)
	}
	if !res.RDDEnabled {
		t.Fatalf("expected default RDDEnabled=true, got false")
	}

	res, err = eng.Mode("disable")
	if err != nil || res.RDDEnabled {
		t.Fatalf("Mode(disable) = (%+v, %v), want RDDEnabled=false", res, err)
	}

	cfg, err := config.LoadConfig(dir)
	if err != nil || cfg.RDDEnabled {
		t.Fatalf("LoadConfig after disable = (%+v, %v), want RDDEnabled=false", cfg, err)
	}

	res, err = eng.Mode("enable")
	if err != nil || !res.RDDEnabled {
		t.Fatalf("Mode(enable) = (%+v, %v), want RDDEnabled=true", res, err)
	}

	if _, err := eng.Mode("bogus"); err == nil {
		t.Fatal("expected error for invalid mode action")
	}
}

func TestAssessLiveCommittedAndEscalate(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	// Unborn repo with untracked Go file.
	writeFile(t, dir, "main.go", "package main\nfunc main() {\n\tprintln(\"hi\")\n}\n", 0o644)

	res, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess on unborn repo failed: %v", err)
	}
	if !res.RDDEnabled || !res.ReviewDue {
		t.Fatalf("expected RDDEnabled=true and ReviewDue=true, got %+v", res)
	}
	if res.NativeRisk == "passive" || res.Risk == "passive" {
		t.Fatalf("expected medium or high risk for Go file, got %+v", res)
	}
	if len(res.ChangedPaths) != 1 || res.ChangedPaths[0] != "main.go" {
		t.Fatalf("ChangedPaths = %v, want [main.go]", res.ChangedPaths)
	}
	if res.CandidateDigest == "" {
		t.Fatal("expected non-empty CandidateDigest")
	}

	// Ensure Assess is read-only (creates no rdd/candidates dirs).
	if _, err := os.Stat(filepath.Join(dir, ".git", "odd-agy", "candidates")); !os.IsNotExist(err) {
		t.Fatalf("Assess must be read-only, candidates dir exists or stat err: %v", err)
	}

	// Commit base and create docs-only commit (passive).
	runGit(t, dir, "add", "main.go")
	runGit(t, dir, "commit", "-m", "initial")
	baseSHA := runGit(t, dir, "rev-parse", "HEAD")

	writeFile(t, dir, "README.md", "# Docs\nHello\n", 0o644)
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "docs")

	// Reject BaseRef without CommittedOnly.
	if _, err := eng.Assess(AssessRequest{BaseRef: baseSHA, CommittedOnly: false}); err == nil {
		t.Fatal("expected error when BaseRef is set without CommittedOnly=true")
	}

	// Docs-only committed range should be passive.
	passiveRes, err := eng.Assess(AssessRequest{BaseRef: baseSHA, CommittedOnly: true})
	if err != nil {
		t.Fatalf("Assess committed docs failed: %v", err)
	}
	if passiveRes.NativeRisk != "passive" || passiveRes.Risk != "passive" || passiveRes.ReviewDue {
		t.Fatalf("expected passive without reviewDue, got %+v", passiveRes)
	}
	if passiveRes.IndependentVerifier {
		t.Fatal("expected IndependentVerifier=false without Escalate")
	}

	// Escalate validation (1..6, non-empty reason <= 500 UTF-8 bytes).
	for _, bad := range []Escalation{
		{Item: 0, Reason: "valid"},
		{Item: 7, Reason: "valid"},
		{Item: 2, Reason: "   "},
		{Item: 3, Reason: strings.Repeat("a", 501)},
	} {
		b := bad
		if _, err := eng.Assess(AssessRequest{BaseRef: baseSHA, CommittedOnly: true, Escalate: &b}); err == nil {
			t.Fatalf("expected validation error for escalate %+v", bad)
		}
	}

	// Valid Escalate raises Risk to high, sets ReviewDue=true, IndependentVerifier=true.
	escRes, err := eng.Assess(AssessRequest{
		BaseRef:       baseSHA,
		CommittedOnly: true,
		Escalate:      &Escalation{Item: 4, Reason: "Concurrency boundary check"},
	})
	if err != nil {
		t.Fatalf("Assess with valid Escalate failed: %v", err)
	}
	if escRes.NativeRisk != "passive" || escRes.Risk != "high" || !escRes.ReviewDue || !escRes.IndependentVerifier {
		t.Fatalf("unexpected escalate result: %+v", escRes)
	}
}

func TestFullLifecycleConsentDeclineAndTamperAndCorrectionAndAck(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "app.go", "package app\n\nfunc Run() int {\n\treturn 1\n}\n", 0o644)
	runGit(t, dir, "add", "app.go")
	runGit(t, dir, "commit", "-m", "base")

	writeFile(t, dir, "app.go", "package app\n\nfunc Run() int {\n\treturn 2\n}\n", 0o644)
	writeFile(t, dir, "helper.go", "package app\n\nfunc Help() int {\n\treturn 3\n}\n", 0o644)
	writeFile(t, dir, "odd/tasks/spec.md", "# Spec\n", 0o644)

	// Start requires RDD enabled.
	if _, err := eng.Mode("disable"); err != nil {
		t.Fatalf("Mode(disable): %v", err)
	}
	if _, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "check"}); err == nil {
		t.Fatal("expected Start to fail when RDD is disabled")
	}
	if _, err := eng.Mode("enable"); err != nil {
		t.Fatalf("Mode(enable): %v", err)
	}

	// Invalid lenses/reason rejected.
	if _, err := eng.Start(StartRequest{Lenses: []string{}, LensesReason: "check"}); err == nil {
		t.Fatal("expected error for empty lenses")
	}
	if _, err := eng.Start(StartRequest{Lenses: []string{"risk", "risk"}, LensesReason: "check"}); err == nil {
		t.Fatal("expected error for duplicate lenses")
	}
	if _, err := eng.Start(StartRequest{Lenses: []string{"unknown"}, LensesReason: "check"}); err == nil {
		t.Fatal("expected error for unknown lens")
	}
	if _, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "   "}); err == nil {
		t.Fatal("expected error for empty lensesReason")
	}

	// 1) Decline consent path: candidate-scoped, does not disable project RDD.
	declinedStart, err := eng.Start(StartRequest{
		Lenses:       []string{"risk"},
		LensesReason: "decline test",
	})
	if err != nil {
		t.Fatalf("Start (decline path) failed: %v", err)
	}
	if !declinedStart.ConsentRequired || declinedStart.NextAction != "answer_consent" {
		t.Fatalf("unexpected StartResult: %+v", declinedStart)
	}
	declinedStatus, err := eng.AnswerConsent(declinedStart.LineageID, "declined")
	if err != nil {
		t.Fatalf("AnswerConsent(declined) failed: %v", err)
	}
	if declinedStatus.Status != "declined" {
		t.Fatalf("status = %q, want declined", declinedStatus.Status)
	}
	modeAfterDecline, err := eng.Mode("status")
	if err != nil || !modeAfterDecline.RDDEnabled {
		t.Fatalf("declining candidate must not disable project RDD: %+v, err=%v", modeAfterDecline, err)
	}

	// 2) Full review lifecycle with granted consent, scope pagination, tamper detection, refuter, 1-correction budget, and ack.
	startRes, err := eng.Start(StartRequest{
		Lenses:             []string{"risk", "reliability"},
		LensesReason:       "Core logic changed",
		RequestContextPath: "odd/tasks/spec.md",
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Cannot submit before consent granted.
	if _, err := eng.Submit(SubmitRequest{LineageID: startRes.LineageID, Lens: "risk"}); err == nil {
		t.Fatal("expected Submit to fail before consent granted")
	}

	status, err := eng.AnswerConsent(startRes.LineageID, "granted")
	if err != nil {
		t.Fatalf("AnswerConsent(granted) failed: %v", err)
	}
	if status.Status != "collecting_lenses" || len(status.PendingLenses) != 2 {
		t.Fatalf("unexpected status after consent granted: %+v", status)
	}

	// Scope pagination & worktree isolation: edit live worktree AFTER Start.
	writeFile(t, dir, "app.go", "package app\n\nfunc Run() int {\n\treturn 999\n}\n", 0o644)
	page1, err := eng.Scope(startRes.LineageID, 0, 2)
	if err != nil {
		t.Fatalf("Scope page 1 failed: %v", err)
	}
	// 3 changed files: app.go, helper.go, odd/tasks/spec.md (untracked .agents/odd/config.json is ignored)
	if page1.TotalFiles != 3 || len(page1.Files) != 2 || !page1.HasMore {
		t.Fatalf("unexpected page 1: total=%d len=%d hasMore=%v", page1.TotalFiles, len(page1.Files), page1.HasMore)
	}
	page2, err := eng.Scope(startRes.LineageID, page1.NextCursor, 2)
	if err != nil {
		t.Fatalf("Scope page 2 failed: %v", err)
	}
	if len(page2.Files) != 1 || page2.HasMore {
		t.Fatalf("unexpected page 2: len=%d hasMore=%v", len(page2.Files), page2.HasMore)
	}
	// Verify frozen content does NOT reflect live edit "999".
	for _, f := range append(page1.Files, page2.Files...) {
		if f.Path == "app.go" && strings.Contains(f.Content, "999") {
			t.Fatal("Scope leaked live worktree modification instead of frozen snapshot")
		}
	}

	// Submit risk lens with pre_existing severe + warning (non-blocking) and 1 candidate severe blocker.
	status, err = eng.Submit(SubmitRequest{
		LineageID: startRes.LineageID,
		Lens:      "risk",
		Findings: []Finding{
			{ID: "F-PRE", Severity: SeveritySEVERE, Causality: CausalityPreExisting, Location: "app.go:1", Claim: "pre-existing issue"},
			{ID: "F-WARN", Severity: SeverityWARNING, Causality: CausalityCandidate, Location: "helper.go:1", Claim: "minor style"},
			{ID: "F-BLK1", Severity: SeveritySEVERE, Causality: CausalityCandidate, Location: "app.go:3", Claim: "returns wrong constant"},
		},
	})
	if err != nil {
		t.Fatalf("Submit risk failed: %v", err)
	}
	if status.Status != "collecting_lenses" || len(status.Advisories) != 2 || len(status.Blockers) != 1 {
		t.Fatalf("unexpected status after risk lens: %+v", status)
	}

	// Submit reliability lens cleanly -> enters collecting_refuter because F-BLK1 exists.
	status, err = eng.Submit(SubmitRequest{
		LineageID: startRes.LineageID,
		Lens:      "reliability",
	})
	if err != nil {
		t.Fatalf("Submit reliability failed: %v", err)
	}
	if status.Status != "collecting_refuter" || status.NextAction != "submit_refuter" {
		t.Fatalf("expected collecting_refuter, got %+v", status)
	}

	// Refuter confirms F-BLK1 -> opens 1 bounded correction budget.
	status, err = eng.Submit(SubmitRequest{
		LineageID: startRes.LineageID,
		Lens:      "refuter",
		Verdicts: []RefuterVerdict{
			{FindingID: "F-BLK1", Verdict: VerdictConfirmed, Rationale: "confirmed bug"},
		},
	})
	if err != nil {
		t.Fatalf("Submit refuter failed: %v", err)
	}
	if status.Status != "correction_required" || status.CorrectionsUsed != 0 || status.CorrectionBudget != 1 {
		t.Fatalf("expected correction_required, got %+v", status)
	}

	// Ack must fail while correction_required.
	if _, err := eng.Ack(startRes.LineageID); err == nil {
		t.Fatal("expected Ack to fail before approved_pending_ack")
	}

	// Apply correction -> re-freezes rev 2 (captures the live 999 change), increments CorrectionsUsed to 1.
	status, err = eng.ApplyCorrection(startRes.LineageID)
	if err != nil {
		t.Fatalf("ApplyCorrection failed: %v", err)
	}
	if status.Status != "collecting_lenses" || status.Revision != 2 || status.CorrectionsUsed != 1 || len(status.PendingLenses) != 2 {
		t.Fatalf("unexpected status after ApplyCorrection: %+v", status)
	}

	// Verify Scope now shows rev 2 content ("999").
	rev2Page, err := eng.Scope(startRes.LineageID, 0, 10)
	if err != nil {
		t.Fatalf("Scope rev 2 failed: %v", err)
	}
	found999 := false
	for _, f := range rev2Page.Files {
		if f.Path == "app.go" && strings.Contains(f.Content, "999") {
			found999 = true
		}
	}
	if !found999 {
		t.Fatal("expected rev 2 frozen snapshot to contain corrected content 999")
	}

	// Pass rev 2 lenses cleanly -> approved_pending_ack.
	if _, err := eng.Submit(SubmitRequest{LineageID: startRes.LineageID, Lens: "risk"}); err != nil {
		t.Fatalf("Submit rev 2 risk failed: %v", err)
	}
	status, err = eng.Submit(SubmitRequest{LineageID: startRes.LineageID, Lens: "reliability"})
	if err != nil {
		t.Fatalf("Submit rev 2 reliability failed: %v", err)
	}
	if status.Status != "approved_pending_ack" || status.NextAction != "ack" {
		t.Fatalf("expected approved_pending_ack, got %+v", status)
	}

	// Ack burns authority and records CandidateDigest.
	ackRes, err := eng.Ack(startRes.LineageID)
	if err != nil {
		t.Fatalf("Ack failed: %v", err)
	}
	if ackRes.Status != "closed" || ackRes.Authority != "burned" || ackRes.DeliveryPolicy != "ordinary-repository-policy" {
		t.Fatalf("unexpected AckResult: %+v", ackRes)
	}

	// Assess on unchanged candidate reports AlreadyApproved=true.
	assessAfterAck, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess after Ack failed: %v", err)
	}
	if !assessAfterAck.AlreadyApproved || assessAfterAck.ReviewDue {
		t.Fatalf("expected AlreadyApproved=true and ReviewDue=false after Ack, got %+v", assessAfterAck)
	}

	// Modifying worktree invalidates AlreadyApproved.
	writeFile(t, dir, "app.go", "package app\n\nfunc Run() int {\n\treturn 1000\n}\n", 0o644)
	assessModified, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess after modification failed: %v", err)
	}
	if assessModified.AlreadyApproved || !assessModified.ReviewDue {
		t.Fatalf("expected AlreadyApproved=false and ReviewDue=true after edit, got %+v", assessModified)
	}

	// Tamper detection: alter frozen manifest.json and assert Scope fails closed.
	manifestPath := filepath.Join(dir, ".git", "odd-agy", "candidates", startRes.LineageID, "manifest.json")
	candDir := filepath.Dir(manifestPath)
	if err := os.Chmod(candDir, 0o755); err != nil {
		t.Fatalf("chmod candDir: %v", err)
	}
	if err := os.Chmod(manifestPath, 0o644); err != nil {
		t.Fatalf("chmod manifestPath: %v", err)
	}
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	tampered := strings.Replace(string(rawManifest), "999", "888", 1)
	if err := os.WriteFile(manifestPath, []byte(tampered), 0o444); err != nil {
		t.Fatalf("write tampered manifest: %v", err)
	}
	if _, err := eng.Scope(startRes.LineageID, 0, 10); err == nil {
		t.Fatal("expected Scope to fail closed when frozen manifest was tampered with")
	}

	// Double Ack must fail.
	if _, err := eng.Ack(startRes.LineageID); err == nil {
		t.Fatal("expected second Ack on closed lineage to fail")
	}
}

func TestHighRiskModeChangeAndDeletedFileAndFrozenFileTamper(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "run.sh", "#!/bin/sh\necho hi\n", 0o644)
	writeFile(t, dir, "old.txt", "obsolete\n", 0o644)
	runGit(t, dir, "add", "run.sh", "old.txt")
	runGit(t, dir, "commit", "-m", "base")

	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o755); err != nil {
		t.Fatalf("chmod run.sh: %v", err)
	}
	runGit(t, dir, "rm", "old.txt")

	assessRes, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess failed: %v", err)
	}
	if assessRes.NativeRisk != RiskHigh || assessRes.Risk != RiskHigh {
		t.Fatalf("expected high risk for executable mode change, got %+v", assessRes)
	}

	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "mode and deletion"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}
	page, err := eng.Scope(st.LineageID, 0, 10)
	if err != nil {
		t.Fatalf("Scope failed: %v", err)
	}
	if page.TotalFiles != 2 {
		t.Fatalf("expected 2 files in scope, got %d", page.TotalFiles)
	}

	// Tamper with frozen file copy on disk (leaving manifest.json untouched).
	frozenFile := filepath.Join(dir, ".git", "odd-agy", "candidates", st.LineageID, "rev-1", "files", "run.sh")
	frozenDir := filepath.Dir(frozenFile)
	if err := os.Chmod(frozenDir, 0o755); err != nil {
		t.Fatalf("chmod frozenDir: %v", err)
	}
	if err := os.Chmod(frozenFile, 0o644); err != nil {
		t.Fatalf("chmod frozenFile: %v", err)
	}
	if err := os.WriteFile(frozenFile, []byte("#!/bin/sh\necho pwned\n"), 0o444); err != nil {
		t.Fatalf("overwrite frozenFile: %v", err)
	}
	if _, err := eng.Scope(st.LineageID, 0, 10); err == nil {
		t.Fatal("expected Scope to fail closed when frozen file on disk was tampered with")
	}
}

func TestSecondBlockerEscalatesAndUnknownEscalatesAndRefutedApproves(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)
	writeFile(t, dir, "svc.go", "package svc\nfunc Do() {}\n", 0o644)

	// Case A: 2nd confirmed blocker after 1 correction -> escalated.
	s1, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "check"})
	if err != nil {
		t.Fatalf("Start A: %v", err)
	}
	if _, err := eng.AnswerConsent(s1.LineageID, "granted"); err != nil {
		t.Fatalf("consent A: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{
		LineageID: s1.LineageID,
		Lens:      "risk",
		Findings:  []Finding{{ID: "B1", Severity: SeveritySEVERE, Causality: CausalityCandidate, Location: "svc.go:1", Claim: "bug 1"}},
	}); err != nil {
		t.Fatalf("submit 1 A: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{
		LineageID: s1.LineageID,
		Lens:      "refuter",
		Verdicts:  []RefuterVerdict{{FindingID: "B1", Verdict: VerdictConfirmed}},
	}); err != nil {
		t.Fatalf("refuter 1 A: %v", err)
	}
	if _, err := eng.ApplyCorrection(s1.LineageID); err != nil {
		t.Fatalf("ApplyCorrection A: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{
		LineageID: s1.LineageID,
		Lens:      "risk",
		Findings:  []Finding{{ID: "B2", Severity: SeveritySEVERE, Causality: CausalityCandidate, Location: "svc.go:1", Claim: "bug 2"}},
	}); err != nil {
		t.Fatalf("submit 2 A: %v", err)
	}
	stA, err := eng.Submit(SubmitRequest{
		LineageID: s1.LineageID,
		Lens:      "refuter",
		Verdicts:  []RefuterVerdict{{FindingID: "B2", Verdict: VerdictConfirmed}},
	})
	if err != nil {
		t.Fatalf("refuter 2 A: %v", err)
	}
	if stA.Status != "escalated" {
		t.Fatalf("expected escalated on 2nd blocker, got %+v", stA)
	}
	if _, err := eng.ApplyCorrection(s1.LineageID); err == nil {
		t.Fatal("expected ApplyCorrection to fail when escalated / budget exhausted")
	}

	// Case B: refuter unknown -> escalated.
	s2, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "check unknown"})
	if err != nil {
		t.Fatalf("Start B: %v", err)
	}
	if _, err := eng.AnswerConsent(s2.LineageID, "granted"); err != nil {
		t.Fatalf("consent B: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{
		LineageID: s2.LineageID,
		Lens:      "risk",
		Findings:  []Finding{{ID: "U1", Severity: SeveritySEVERE, Causality: CausalityUnknown, Location: "svc.go:1", Claim: "unclear"}},
	}); err != nil {
		t.Fatalf("submit B: %v", err)
	}
	stB, err := eng.Submit(SubmitRequest{
		LineageID: s2.LineageID,
		Lens:      "refuter",
		Verdicts:  []RefuterVerdict{{FindingID: "U1", Verdict: VerdictUnknown}},
	})
	if err != nil {
		t.Fatalf("refuter B: %v", err)
	}
	if stB.Status != "escalated" {
		t.Fatalf("expected escalated on unknown causality, got %+v", stB)
	}

	// Case C: all blockers refuted -> approved_pending_ack.
	s3, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "check refuted"})
	if err != nil {
		t.Fatalf("Start C: %v", err)
	}
	if _, err := eng.AnswerConsent(s3.LineageID, "granted"); err != nil {
		t.Fatalf("consent C: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{
		LineageID: s3.LineageID,
		Lens:      "risk",
		Findings:  []Finding{{ID: "R1", Severity: SeveritySEVERE, Causality: CausalityCandidate, Location: "svc.go:1", Claim: "false alarm"}},
	}); err != nil {
		t.Fatalf("submit C: %v", err)
	}
	stC, err := eng.Submit(SubmitRequest{
		LineageID: s3.LineageID,
		Lens:      "refuter",
		Verdicts:  []RefuterVerdict{{FindingID: "R1", Verdict: VerdictRefuted}},
	})
	if err != nil {
		t.Fatalf("refuter C: %v", err)
	}
	if stC.Status != "approved_pending_ack" {
		t.Fatalf("expected approved_pending_ack when all refuted, got %+v", stC)
	}
}

func TestStartRequestContextPathValidationAndPrivatePermissions(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	writeFile(t, dir, "app.go", "package app\n", 0o644)
	writeFile(t, dir, "docs/spec.md", "# Valid Spec\n", 0o644)
	symlinkPath := filepath.Join(dir, "escape-link.txt")
	if err := os.Symlink(outsideFile, symlinkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	relTraversal, err := filepath.Rel(dir, outsideFile)
	if err != nil {
		t.Fatalf("filepath.Rel: %v", err)
	}

	for _, bad := range []string{outsideFile, relTraversal, "escape-link.txt", "docs"} {
		if _, err := eng.Start(StartRequest{
			Lenses:             []string{"risk"},
			LensesReason:       "context path validation",
			RequestContextPath: bad,
		}); err == nil {
			t.Fatalf("expected Start to reject RequestContextPath %q", bad)
		}
	}

	entries, err := os.ReadDir(filepath.Join(dir, ".git", "odd-agy", "candidates"))
	if err == nil && len(entries) > 0 {
		t.Fatalf("expected no snapshot directories created for rejected RequestContextPath, found %d", len(entries))
	}

	okRes, err := eng.Start(StartRequest{
		Lenses:             []string{"risk"},
		LensesReason:       "valid context path",
		RequestContextPath: "docs/spec.md",
	})
	if err != nil {
		t.Fatalf("Start with valid RequestContextPath failed: %v", err)
	}

	candDir := filepath.Join(dir, ".git", "odd-agy", "candidates", okRes.LineageID)
	for _, p := range []string{
		candDir,
		filepath.Join(candDir, "rev-1"),
		filepath.Join(candDir, "manifest.json"),
		filepath.Join(candDir, "rev-1", "request-context.txt"),
		filepath.Join(candDir, "rev-1", "files", "app.go"),
	} {
		info, statErr := os.Stat(p)
		if statErr != nil {
			t.Fatalf("stat %s: %v", p, statErr)
		}
		if mode := info.Mode().Perm(); mode&0o077 != 0 {
			t.Fatalf("path %s has group/other permissions %04o; want private owner-only", p, mode)
		}
	}
}

func TestUntrackedSymlinkHighRisk(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "README.md", "# Readme\n", 0o644)
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "base")

	docsDir := filepath.Join(dir, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	if err := os.Symlink("../README.md", filepath.Join(docsDir, "link.md")); err != nil {
		t.Fatalf("symlink docs/link.md: %v", err)
	}

	res, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess failed: %v", err)
	}
	if res.NativeRisk != RiskHigh || res.Risk != RiskHigh || !res.ReviewDue {
		t.Fatalf("untracked symlink docs/link.md expected RiskHigh and ReviewDue=true, got %+v", res)
	}
}

func TestAssessRenamedFileCountsFullLinesWithDiffRenamesTrue(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	runGit(t, dir, "config", "diff.renames", "true")
	writeFile(t, dir, "old.go", "package p\n\nfunc F() int {\n\treturn 42\n}\n", 0o644)
	runGit(t, dir, "add", "old.go")
	runGit(t, dir, "commit", "-m", "base")

	runGit(t, dir, "mv", "old.go", "new.go")

	res, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess failed: %v", err)
	}
	if len(res.ChangedPaths) != 2 {
		t.Fatalf("ChangedPaths = %v, want 2 paths (old.go and new.go)", res.ChangedPaths)
	}
	if res.ChangedLines != 10 {
		t.Fatalf("ChangedLines = %d, want 10 (5 deleted + 5 added)", res.ChangedLines)
	}
}

func TestTamperedOrMissingRequestContextFailsClosed(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "app.go", "package app\nfunc Run() int { return 1 }\n", 0o644)
	runGit(t, dir, "add", "app.go")
	runGit(t, dir, "commit", "-m", "base")

	writeFile(t, dir, "app.go", "package app\nfunc Run() int { return 2 }\n", 0o644)
	writeFile(t, dir, "docs/spec.md", "# Spec\nImmutable context\n", 0o644)

	st, err := eng.Start(StartRequest{
		Lenses:             []string{"risk"},
		LensesReason:       "context integrity",
		RequestContextPath: "docs/spec.md",
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	rev1Dir := filepath.Join(dir, ".git", "odd-agy", "candidates", st.LineageID, "rev-1")
	ctxPath := filepath.Join(rev1Dir, "request-context.txt")
	if err := os.Chmod(rev1Dir, 0o755); err != nil {
		t.Fatalf("chmod rev1Dir: %v", err)
	}
	if err := os.Chmod(ctxPath, 0o644); err != nil {
		t.Fatalf("chmod ctxPath: %v", err)
	}
	if err := os.WriteFile(ctxPath, []byte("tampered context\n"), 0o444); err != nil {
		t.Fatalf("tamper request-context.txt: %v", err)
	}
	if _, err := eng.Scope(st.LineageID, 0, 10); err == nil {
		t.Fatal("expected Scope to fail closed when request-context.txt was tampered with")
	}

	// Restore valid context, submit blocker -> refuter confirms -> remove request-context.txt -> ApplyCorrection must fail closed.
	if err := os.Chmod(ctxPath, 0o644); err != nil {
		t.Fatalf("chmod ctxPath: %v", err)
	}
	if err := os.WriteFile(ctxPath, []byte("# Spec\nImmutable context\n"), 0o444); err != nil {
		t.Fatalf("restore request-context.txt: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{
		LineageID: st.LineageID,
		Lens:      "risk",
		Findings:  []Finding{{ID: "B1", Severity: SeveritySEVERE, Causality: CausalityCandidate, Location: "app.go:2", Claim: "bug"}},
	}); err != nil {
		t.Fatalf("Submit risk: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{
		LineageID: st.LineageID,
		Lens:      "refuter",
		Verdicts:  []RefuterVerdict{{FindingID: "B1", Verdict: VerdictConfirmed}},
	}); err != nil {
		t.Fatalf("Submit refuter: %v", err)
	}
	if err := os.Remove(ctxPath); err != nil {
		t.Fatalf("remove request-context.txt: %v", err)
	}
	if _, err := eng.ApplyCorrection(st.LineageID); err == nil {
		t.Fatal("expected ApplyCorrection to fail when prior revision request-context.txt is missing")
	}
}

func TestAssessIgnoresUntrackedAgentsHarnessButTracksCommittedAgentsEdits(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "README.md", "# Project\n", 0o644)
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "base")

	// Simulate untracked local .agents/ and .atl/ harness files alongside a small docs note.
	writeFile(t, dir, ".agents/hooks.json", "{}\n", 0o644)
	writeFile(t, dir, ".agents/rules/odd-01-core.md", "# rule\n", 0o644)
	writeFile(t, dir, ".agents/agents/odd-orchestrator.md", "# agent\n", 0o644)
	writeFile(t, dir, ".agents/odd/config.json", "{\"rddEnabled\":true}\n", 0o644)
	writeFile(t, dir, ".atl/state.json", "{}\n", 0o644)
	writeFile(t, dir, "docs/note.md", "# Note\n", 0o644)

	passiveRes, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess with untracked .agents and docs/note.md failed: %v", err)
	}
	if len(passiveRes.ChangedPaths) != 1 || passiveRes.ChangedPaths[0] != "docs/note.md" {
		t.Fatalf("ChangedPaths = %v, want [docs/note.md]", passiveRes.ChangedPaths)
	}
	if passiveRes.Risk != RiskPassive || passiveRes.ReviewDue {
		t.Fatalf("expected passive risk and ReviewDue=false, got %+v", passiveRes)
	}

	// Add a small 2-file JS change -> medium risk (not high from untracked .agents/).
	writeFile(t, dir, "src/math.js", "export const add = (a, b) => a + b;\n", 0o644)
	medRes, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess with src/math.js failed: %v", err)
	}
	if len(medRes.ChangedPaths) != 2 || medRes.ChangedPaths[0] != "docs/note.md" || medRes.ChangedPaths[1] != "src/math.js" {
		t.Fatalf("ChangedPaths = %v, want [docs/note.md src/math.js]", medRes.ChangedPaths)
	}
	if medRes.Risk != RiskMedium || !medRes.ReviewDue {
		t.Fatalf("expected RiskMedium and ReviewDue=true, got %+v", medRes)
	}

	// Commit .agents/hooks.json (tracked) while leaving other .agents/* files untracked.
	runGit(t, dir, "add", ".agents/hooks.json", "docs/note.md", "src/math.js")
	runGit(t, dir, "commit", "-m", "track hooks.json")

	// Modify tracked .agents/hooks.json -> must be included in ChangedPaths and classified RiskHigh.
	writeFile(t, dir, ".agents/hooks.json", "{\"PreToolUse\":[]}\n", 0o644)
	trackedRes, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess after modifying tracked .agents/hooks.json failed: %v", err)
	}
	if len(trackedRes.ChangedPaths) != 1 || trackedRes.ChangedPaths[0] != ".agents/hooks.json" {
		t.Fatalf("ChangedPaths = %v, want [.agents/hooks.json]", trackedRes.ChangedPaths)
	}
	if trackedRes.Risk != RiskHigh || !trackedRes.ReviewDue {
		t.Fatalf("expected RiskHigh and ReviewDue=true for modified tracked .agents/hooks.json, got %+v", trackedRes)
	}
}

func TestScopeRedactsSensitiveFilesAndIsConcurrencySafe(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "src/app.go", "package src\nfunc Run() int { return 1 }\n", 0o644)
	writeFile(t, dir, ".env", "OLD_SECRET=initial-secret\n", 0o644)
	runGit(t, dir, "add", "src/app.go", ".env")
	runGit(t, dir, "commit", "-m", "base")

	// Modify .env, add .env.production, certs, secrets.json, ssh keys, and code file.
	writeFile(t, dir, "src/app.go", "package src\nfunc Run() int { return 2 }\n", 0o644)
	writeFile(t, dir, ".env", "API_KEY=super-secret-env-val\n", 0o644)
	writeFile(t, dir, ".env.production", "PROD_KEY=prod-secret-val\n", 0o644)
	writeFile(t, dir, "certs/server.key", "PRIVATE-KEY-MATERIAL\n", 0o644)
	writeFile(t, dir, "certs/ca.pem", "PEM-CERT-MATERIAL\n", 0o644)
	writeFile(t, dir, "secrets.json", `{"token":"json-secret-val"}`+"\n", 0o644)
	writeFile(t, dir, "keys/id_rsa", "SSH-RSA-SECRET\n", 0o644)
	writeFile(t, dir, "keys/id_ed25519", "SSH-ED25519-SECRET\n", 0o644)

	assessRes, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess failed: %v", err)
	}
	if assessRes.Risk != RiskHigh || !assessRes.ReviewDue {
		t.Fatalf("expected RiskHigh and ReviewDue=true, got %+v", assessRes)
	}

	// Also verify .env.production alone (without .env) is classified RiskHigh.
	dir2 := initTempRepo(t)
	eng2 := NewEngine(dir2)
	writeFile(t, dir2, "README.md", "# Hi\n", 0o644)
	runGit(t, dir2, "add", "README.md")
	runGit(t, dir2, "commit", "-m", "base")
	writeFile(t, dir2, "keys/id_ed25519", "SSH-ED25519-SECRET\n", 0o644)
	assess2, err := eng2.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess dir2 failed: %v", err)
	}
	if assess2.Risk != RiskHigh {
		t.Fatalf("expected RiskHigh for keys/id_ed25519, got %+v", assess2)
	}

	st, err := eng.Start(StartRequest{
		Lenses:       []string{"risk", "resilience", "readability"},
		LensesReason: "check redaction and concurrency",
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	page, err := eng.Scope(st.LineageID, 0, 50)
	if err != nil {
		t.Fatalf("Scope failed: %v", err)
	}

	sensitivePaths := map[string]bool{
		".env":               true,
		".env.production":    true,
		"certs/server.key":   true,
		"certs/ca.pem":       true,
		"secrets.json":       true,
		"keys/id_rsa":        true,
		"keys/id_ed25519":    true,
	}
	secretNeedles := []string{
		"super-secret-env-val",
		"prod-secret-val",
		"PRIVATE-KEY-MATERIAL",
		"PEM-CERT-MATERIAL",
		"json-secret-val",
		"SSH-RSA-SECRET",
		"SSH-ED25519-SECRET",
	}

	seenSensitive := 0
	sawAppGo := false
	for _, f := range page.Files {
		if f.Path == "src/app.go" {
			sawAppGo = true
			if !strings.Contains(f.Content, "return 2") {
				t.Fatalf("expected src/app.go unredacted content, got %q", f.Content)
			}
		}
		if sensitivePaths[f.Path] {
			seenSensitive++
			if f.Content != "[REDACTED SENSITIVE FILE CONTENT]" {
				t.Fatalf("sensitive file %s content = %q, want [REDACTED SENSITIVE FILE CONTENT]", f.Path, f.Content)
			}
			if f.Diff != "[REDACTED SENSITIVE FILE CONTENT]" {
				t.Fatalf("sensitive file %s diff = %q, want [REDACTED SENSITIVE FILE CONTENT]", f.Path, f.Diff)
			}
			for _, needle := range secretNeedles {
				if strings.Contains(f.Content, needle) || strings.Contains(f.Diff, needle) {
					t.Fatalf("sensitive file %s leaked secret %q", f.Path, needle)
				}
			}
		}
	}
	if !sawAppGo {
		t.Fatal("expected src/app.go in Scope output")
	}
	if seenSensitive != len(sensitivePaths) {
		t.Fatalf("seenSensitive = %d, want %d", seenSensitive, len(sensitivePaths))
	}

	// Concurrent Scope + Status + Submit under -race.
	var wg sync.WaitGroup
	lenses := []string{"risk", "resilience", "readability"}
	errs := make(chan error, 20)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := eng.Scope(st.LineageID, 0, 5); err != nil {
				errs <- err
			}
			if _, err := eng.Status(st.LineageID); err != nil {
				errs <- err
			}
		}()
	}
	for _, l := range lenses {
		lens := l
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := eng.Submit(SubmitRequest{LineageID: st.LineageID, Lens: lens}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent engine call failed: %v", err)
	}

	// Verify deleted sensitive file also has its Diff redacted in Scope.
	dirDel := initTempRepo(t)
	engDel := NewEngine(dirDel)
	writeFile(t, dirDel, ".env", "DELETED_SECRET=must-not-appear-in-diff\n", 0o644)
	runGit(t, dirDel, "add", ".env")
	runGit(t, dirDel, "commit", "-m", "add env")
	runGit(t, dirDel, "rm", ".env")
	stDel, err := engDel.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "deleted env check"})
	if err != nil {
		t.Fatalf("Start deleted env: %v", err)
	}
	if _, err := engDel.AnswerConsent(stDel.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent deleted env: %v", err)
	}
	delPage, err := engDel.Scope(stDel.LineageID, 0, 10)
	if err != nil {
		t.Fatalf("Scope deleted env: %v", err)
	}
	if len(delPage.Files) != 1 || delPage.Files[0].Status != "D" || delPage.Files[0].Diff != "[REDACTED SENSITIVE FILE CONTENT]" {
		t.Fatalf("expected deleted .env diff redacted while preserving Status=D, got %+v", delPage.Files)
	}
}

func TestUntrackedScopeSelectionAndAssessUntrackedFiles(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "base.go", "package main\nfunc base() int { return 1 }\n", 0o644)
	runGit(t, dir, "add", "base.go")
	runGit(t, dir, "commit", "-m", "base")

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	writeFile(t, dir, "base.go", "package main\nfunc base() int { return 2 }\n", 0o644)
	writeFile(t, dir, "a.go", "package main\nfunc a() int { return 1 }\n", 0o644)
	writeFile(t, dir, "b.go", "package main\nfunc b() int { return 2 }\n", 0o644)
	writeFile(t, dir, "docs/note.md", "# Note\n", 0o644)
	writeFile(t, dir, ".agents/odd/config.json", "{\"rddEnabled\":true}\n", 0o644)

	// Default "" preserves backward-compatible inclusion of all non-excluded untracked files and populates UntrackedFiles.
	defRes, err := eng.Assess(AssessRequest{})
	if err != nil {
		t.Fatalf("Assess default failed: %v", err)
	}
	wantUntracked := []string{"a.go", "b.go", "docs/note.md"}
	if !slices.Equal(defRes.UntrackedFiles, wantUntracked) {
		t.Fatalf("UntrackedFiles = %v, want %v", defRes.UntrackedFiles, wantUntracked)
	}
	wantDefaultChanged := []string{"a.go", "b.go", "base.go", "docs/note.md"}
	if !slices.Equal(defRes.ChangedPaths, wantDefaultChanged) {
		t.Fatalf("default ChangedPaths = %v, want %v", defRes.ChangedPaths, wantDefaultChanged)
	}

	// "exclude" omits all untracked files from candidate while still reporting UntrackedFiles.
	exclRes, err := eng.Assess(AssessRequest{UntrackedScope: UntrackedScopeExclude})
	if err != nil {
		t.Fatalf("Assess exclude failed: %v", err)
	}
	if !slices.Equal(exclRes.UntrackedFiles, wantUntracked) {
		t.Fatalf("exclude UntrackedFiles = %v, want %v", exclRes.UntrackedFiles, wantUntracked)
	}
	if !slices.Equal(exclRes.ChangedPaths, []string{"base.go"}) {
		t.Fatalf("exclude ChangedPaths = %v, want [base.go]", exclRes.ChangedPaths)
	}

	// "select" deduplicates, sorts, and includes only selected untracked files when present.
	selRes, err := eng.Assess(AssessRequest{
		UntrackedScope:    UntrackedScopeSelect,
		IntendedUntracked: []string{"docs/note.md", "a.go", "./docs/note.md", "missing.go"},
	})
	if err != nil {
		t.Fatalf("Assess select failed: %v", err)
	}
	if !slices.Equal(selRes.ChangedPaths, []string{"a.go", "base.go", "docs/note.md"}) {
		t.Fatalf("select ChangedPaths = %v, want [a.go base.go docs/note.md]", selRes.ChangedPaths)
	}

	// CommittedOnly ignores untracked files, but still validates untrackedScope / intendedUntracked.
	commRes, err := eng.Assess(AssessRequest{CommittedOnly: true, UntrackedScope: UntrackedScopeExclude})
	if err != nil {
		t.Fatalf("Assess committedOnly+exclude failed: %v", err)
	}
	if len(commRes.UntrackedFiles) != 0 {
		t.Fatalf("expected empty UntrackedFiles when CommittedOnly=true, got %v", commRes.UntrackedFiles)
	}
	if _, err := eng.Assess(AssessRequest{CommittedOnly: true, UntrackedScope: "bogus"}); err == nil {
		t.Fatal("expected error for invalid untrackedScope with CommittedOnly=true")
	}
	if _, err := eng.Assess(AssessRequest{CommittedOnly: true, UntrackedScope: UntrackedScopeExclude, IntendedUntracked: []string{"a.go"}}); err == nil {
		t.Fatal("expected error for non-empty intendedUntracked with exclude and CommittedOnly=true")
	}
	if _, err := eng.Assess(AssessRequest{CommittedOnly: true, UntrackedScope: UntrackedScopeSelect, IntendedUntracked: []string{"a.go"}}); err == nil {
		t.Fatal("expected error for CommittedOnly=true with untrackedScope=select")
	}
	if _, err := eng.Start(StartRequest{CommittedOnly: true, UntrackedScope: UntrackedScopeSelect, IntendedUntracked: []string{"a.go"}, Lenses: []string{"risk"}, LensesReason: "contradictory"}); err == nil {
		t.Fatal("expected Start to reject CommittedOnly=true with untrackedScope=select")
	}

	// Invalid scope / mismatched intendedUntracked rejected.
	for _, tc := range []AssessRequest{
		{UntrackedScope: "", IntendedUntracked: []string{"a.go"}},
		{UntrackedScope: UntrackedScopeExclude, IntendedUntracked: []string{"a.go"}},
		{UntrackedScope: UntrackedScopeSelect, IntendedUntracked: nil},
		{UntrackedScope: "all"},
	} {
		if _, err := eng.Assess(tc); err == nil {
			t.Fatalf("expected validation error for %+v", tc)
		}
	}

	// Traversal, backslashes, NUL bytes, absolute, .git, directory, non-dir parent, and symlink-escape paths rejected.
	if err := os.Symlink(outsideFile, filepath.Join(dir, "escape.txt")); err != nil {
		t.Fatalf("symlink escape.txt: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(dir, "escape-dir")); err != nil {
		t.Fatalf("symlink escape-dir: %v", err)
	}
	if err := os.Symlink("escape-dir/missing.txt", filepath.Join(dir, "nested-dangling.txt")); err != nil {
		t.Fatalf("symlink nested-dangling.txt: %v", err)
	}
	if err := os.Symlink("chain2", filepath.Join(dir, "chain1")); err != nil {
		t.Fatalf("symlink chain1: %v", err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "missing.txt"), filepath.Join(dir, "chain2")); err != nil {
		t.Fatalf("symlink chain2: %v", err)
	}
	if err := os.Symlink("loop", filepath.Join(dir, "loop")); err != nil {
		t.Fatalf("symlink loop: %v", err)
	}
	if err := os.Symlink(".git/config", filepath.Join(dir, "git-config-link")); err != nil {
		t.Fatalf("symlink git-config-link: %v", err)
	}
	if err := os.Symlink(".git", filepath.Join(dir, "git-dir-link")); err != nil {
		t.Fatalf("symlink git-dir-link: %v", err)
	}
	_ = os.MkdirAll(filepath.Join(outsideDir, "nested"), 0o755)
	_ = os.WriteFile(filepath.Join(outsideDir, "outside_secret.txt"), []byte("secret"), 0o600)
	for _, l := range [][2]string{{"sub", filepath.Join(outsideDir, "nested")}, {"escape_dotdot", "sub/../outside_secret.txt"}, {"git_sub", ".git/hooks"}, {"git_dotdot", "git_sub/../config"}} {
		if err := os.Symlink(l[1], filepath.Join(dir, l[0])); err != nil {
			t.Fatalf("symlink %s: %v", l[0], err)
		}
	}
	for _, badPath := range []string{
		"",
		"   ",
		"a\x00b.go",
		"docs\\note.md",
		"../outside.txt",
		"docs/../../outside.txt",
		outsideFile,
		".git",
		".git/config",
		".GIT/config",
		"docs",
		".",
		"escape.txt",
		"escape-dir/outside.txt",
		"nested-dangling.txt",
		"chain1",
		"loop",
		"git-config-link",
		"git-dir-link",
		"git-dir-link/config",
		"a.go/child.txt",
		"escape_dotdot",
		"git_dotdot",
	} {
		if _, err := eng.Assess(AssessRequest{
			UntrackedScope:    UntrackedScopeSelect,
			IntendedUntracked: []string{badPath},
		}); err == nil {
			t.Fatalf("expected path validation error for intendedUntracked=%q", badPath)
		}
	}

	// Internal symlink staying within repoRoot is permitted.
	if err := os.Symlink("../docs/note.md", filepath.Join(dir, "docs/note-link.md")); err == nil {
		if _, err := eng.Assess(AssessRequest{
			UntrackedScope:    UntrackedScopeSelect,
			IntendedUntracked: []string{"docs/note-link.md"},
		}); err != nil {
			t.Fatalf("internal symlink should be allowed, got: %v", err)
		}
	}

	// Start with select preserves exact untracked selection across ApplyCorrection (rev 2).
	startRes, err := eng.Start(StartRequest{
		Lenses:            []string{"risk"},
		LensesReason:      "verify untrackedScope preserved across ApplyCorrection",
		UntrackedScope:    UntrackedScopeSelect,
		IntendedUntracked: []string{"a.go"},
	})
	if err != nil {
		t.Fatalf("Start with select failed: %v", err)
	}
	if _, err := eng.AnswerConsentWithBinding(startRes.LineageID, "granted", startRes.ConsentBinding); err != nil {
		t.Fatalf("AnswerConsentWithBinding failed: %v", err)
	}
	rev1Page, err := eng.Scope(startRes.LineageID, 0, 20)
	if err != nil {
		t.Fatalf("Scope rev 1 failed: %v", err)
	}
	if rev1Page.TotalFiles != 2 {
		t.Fatalf("rev1 TotalFiles = %d, want 2 (a.go and base.go)", rev1Page.TotalFiles)
	}
	for _, f := range rev1Page.Files {
		if f.Path == "b.go" || f.Path == "docs/note.md" {
			t.Fatalf("rev1 unexpectedly included excluded untracked file %s", f.Path)
		}
	}

	if _, err := eng.Submit(SubmitRequest{
		LineageID: startRes.LineageID,
		Lens:      "risk",
		Findings:  []Finding{{ID: "F-U1", Severity: SeveritySEVERE, Causality: CausalityCandidate, Location: "a.go:1", Claim: "fix a.go"}},
	}); err != nil {
		t.Fatalf("Submit risk failed: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{
		LineageID: startRes.LineageID,
		Lens:      "refuter",
		Verdicts:  []RefuterVerdict{{FindingID: "F-U1", Verdict: VerdictConfirmed}},
	}); err != nil {
		t.Fatalf("Submit refuter failed: %v", err)
	}

	// Modify a.go and add brand-new untracked c.go before ApplyCorrection.
	writeFile(t, dir, "a.go", "package main\nfunc a() int { return 42 }\n", 0o644)
	writeFile(t, dir, "c.go", "package main\nfunc c() int { return 3 }\n", 0o644)

	rev2Status, err := eng.ApplyCorrection(startRes.LineageID)
	if err != nil {
		t.Fatalf("ApplyCorrection failed: %v", err)
	}
	if rev2Status.Revision != 2 {
		t.Fatalf("Revision = %d, want 2", rev2Status.Revision)
	}
	rev2Page, err := eng.Scope(startRes.LineageID, 0, 20)
	if err != nil {
		t.Fatalf("Scope rev 2 failed: %v", err)
	}
	if rev2Page.TotalFiles != 2 {
		t.Fatalf("rev2 TotalFiles = %d, want 2 (only a.go and base.go)", rev2Page.TotalFiles)
	}
	sawUpdatedA := false
	for _, f := range rev2Page.Files {
		if f.Path == "b.go" || f.Path == "c.go" || f.Path == "docs/note.md" {
			t.Fatalf("rev2 leaked non-selected untracked file %s", f.Path)
		}
		if f.Path == "a.go" && strings.Contains(f.Content, "42") {
			sawUpdatedA = true
		}
	}
	if !sawUpdatedA {
		t.Fatal("expected rev2 a.go to reflect corrected content 42")
	}
}

func TestStartForecastAndConsentBinding(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "app.go", "package app\nfunc F() {}\n", 0o644)

	// 1. Default profile (all-native).
	stNative, err := eng.Start(StartRequest{
		Lenses:       []string{"risk", "reliability"},
		LensesReason: "check native forecast",
	})
	if err != nil {
		t.Fatalf("Start native failed: %v", err)
	}
	if stNative.Forecast == nil {
		t.Fatal("expected non-nil Forecast in StartResult")
	}
	if !slices.Equal(stNative.Forecast.Lenses, []string{"risk", "reliability"}) ||
		stNative.Forecast.EstimatedModelRuns != 2 ||
		len(stNative.Forecast.ExternalLenses) != 0 ||
		!slices.Equal(stNative.Forecast.NativeLenses, []string{"risk", "reliability"}) ||
		stNative.Forecast.Horizon != "bounded" {
		t.Fatalf("unexpected native Forecast: %+v", stNative.Forecast)
	}
	if !strings.HasPrefix(stNative.ConsentBinding, "sha256:") || len(stNative.ConsentBinding) != len("sha256:")+64 {
		t.Fatalf("unexpected ConsentBinding format: %q", stNative.ConsentBinding)
	}
	forecastJSON, err := json.Marshal(stNative.Forecast)
	if err != nil {
		t.Fatalf("marshal Forecast: %v", err)
	}
	if !strings.Contains(string(forecastJSON), `"externalLenses":[]`) {
		t.Fatalf("expected empty ExternalLenses to marshal as [], got %s", string(forecastJSON))
	}

	// Status while awaiting consent includes ConsentBinding and Forecast.
	statusBefore, err := eng.Status(stNative.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if statusBefore.ConsentBinding != stNative.ConsentBinding {
		t.Fatalf("Status.ConsentBinding = %q, want %q", statusBefore.ConsentBinding, stNative.ConsentBinding)
	}
	if statusBefore.Forecast == nil || statusBefore.Forecast.EstimatedModelRuns != 2 {
		t.Fatalf("Status.Forecast unexpected: %+v", statusBefore.Forecast)
	}

	// Empty, whitespace, and mismatched ConsentBinding values all fail closed and leave status consent_required.
	for _, badBinding := range []string{"", "   ", "sha256:0000"} {
		if _, err := eng.AnswerConsentWithBinding(stNative.LineageID, "granted", badBinding); err == nil {
			t.Fatalf("expected AnswerConsentWithBinding(%q) to fail closed when persisted ConsentBinding is non-empty", badBinding)
		}
		statusAfterBad, err := eng.Status(stNative.LineageID)
		if err != nil || statusAfterBad.Status != StatusConsentRequired || statusAfterBad.ConsentBinding != stNative.ConsentBinding {
			t.Fatalf("expected status=consent_required and unchanged ConsentBinding after %q, got (%+v, %v)", badBinding, statusAfterBad, err)
		}
	}

	// Matching ConsentBinding succeeds.
	granted, err := eng.AnswerConsentWithBinding(stNative.LineageID, "granted", stNative.ConsentBinding)
	if err != nil {
		t.Fatalf("AnswerConsentWithBinding matching failed: %v", err)
	}
	if granted.Status != StatusCollectingLenses {
		t.Fatalf("status = %q, want collecting_lenses", granted.Status)
	}

	// 2. Hybrid profile splits ExternalLenses vs NativeLenses cleanly.
	profs := config.DefaultProfilesConfig()
	profs.ActiveProfile = "deepseek-hybrid"
	p := profs.Profiles["deepseek-hybrid"]
	p.Roles["review-readability"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "pro"}
	profs.Profiles["deepseek-hybrid"] = p
	if err := config.SaveProfiles(dir, profs); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	stHybrid, err := eng.Start(StartRequest{
		Lenses:       []string{"risk", "readability"},
		LensesReason: "check hybrid forecast",
	})
	if err != nil {
		t.Fatalf("Start hybrid failed: %v", err)
	}
	if stHybrid.Forecast == nil ||
		!slices.Equal(stHybrid.Forecast.ExternalLenses, []string{"risk"}) ||
		!slices.Equal(stHybrid.Forecast.NativeLenses, []string{"readability"}) ||
		stHybrid.Forecast.EstimatedModelRuns != 2 {
		t.Fatalf("unexpected hybrid Forecast: %+v", stHybrid.Forecast)
	}

	// Legacy AnswerConsent without binding stays backward-compatible.
	if stLegacy, err := eng.AnswerConsent(stHybrid.LineageID, "granted"); err != nil || stLegacy.Status != StatusCollectingLenses {
		t.Fatalf("legacy AnswerConsent failed: (%+v, %v)", stLegacy, err)
	}
}

func TestAbandonAndRecoverLifecycle(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "app.go", "package app\nfunc Run() int { return 1 }\n", 0o644)
	runGit(t, dir, "add", "app.go")
	runGit(t, dir, "commit", "-m", "base")
	writeFile(t, dir, "app.go", "package app\nfunc Run() int { return 2 }\n", 0o644)

	// Reject empty reasons and unknown/invalid lineageIDs.
	if _, err := eng.Abandon("nonexistent", "reason"); err == nil {
		t.Fatal("expected Abandon on nonexistent lineage to fail")
	}
	if _, err := eng.Recover("nonexistent", "reason"); err == nil {
		t.Fatal("expected Recover on nonexistent lineage to fail")
	}
	if _, err := eng.Abandon("../bad", "reason"); err == nil {
		t.Fatal("expected Abandon on traversal lineageId to fail")
	}

	// 1. Abandon active lineage.
	s1, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "abandon test"})
	if err != nil {
		t.Fatalf("Start s1: %v", err)
	}
	if _, err := eng.Abandon(s1.LineageID, "   "); err == nil {
		t.Fatal("expected Abandon with empty reason to fail")
	}
	abRes, err := eng.Abandon(s1.LineageID, "superseded by new approach")
	if err != nil {
		t.Fatalf("Abandon s1 failed: %v", err)
	}
	if abRes.PreviousStatus != StatusConsentRequired ||
		abRes.Status != StatusAbandoned ||
		abRes.Authority != AuthorityAbandoned ||
		abRes.Reason != "superseded by new approach" ||
		abRes.AuditedAt == "" {
		t.Fatalf("unexpected AbandonResult: %+v", abRes)
	}
	// Cannot abandon twice or mutate post-Abandon lineage.
	if _, err := eng.Abandon(s1.LineageID, "again"); err == nil {
		t.Fatal("expected second Abandon on already-abandoned lineage to fail")
	}
	if _, err := eng.Recover(s1.LineageID, "healthy terminal"); err == nil {
		t.Fatal("expected Recover on healthy already-abandoned lineage to fail")
	}
	if _, err := eng.AnswerConsent(s1.LineageID, "granted"); err == nil {
		t.Fatal("expected AnswerConsent on abandoned lineage to fail")
	}
	if _, err := eng.Submit(SubmitRequest{LineageID: s1.LineageID, Lens: "risk"}); err == nil {
		t.Fatal("expected Submit on abandoned lineage to fail")
	}
	if _, err := eng.ApplyCorrection(s1.LineageID); err == nil {
		t.Fatal("expected ApplyCorrection on abandoned lineage to fail")
	}
	if _, err := eng.Ack(s1.LineageID); err == nil {
		t.Fatal("expected Ack on abandoned lineage to fail")
	}
	stAfterAbandon, err := eng.Status(s1.LineageID)
	if err != nil || stAfterAbandon.Status != StatusAbandoned || stAfterAbandon.NextAction != "start_fresh" {
		t.Fatalf("Status after Abandon unexpected: (%+v, %v)", stAfterAbandon, err)
	}

	// 2. Recover stale non-terminal lineage.
	s2, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "recover stale test"})
	if err != nil {
		t.Fatalf("Start s2: %v", err)
	}
	if _, err := eng.AnswerConsent(s2.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent s2: %v", err)
	}
	if _, err := eng.Recover(s2.LineageID, ""); err == nil {
		t.Fatal("expected Recover with empty reason to fail")
	}
	recStale, err := eng.Recover(s2.LineageID, "stale review abandoned after crash")
	if err != nil {
		t.Fatalf("Recover stale s2 failed: %v", err)
	}
	if recStale.PreviousStatus != StatusCollectingLenses ||
		recStale.Status != StatusRecovered ||
		recStale.Authority != AuthorityRecovered ||
		len(recStale.Issues) == 0 {
		t.Fatalf("unexpected RecoverResult for stale lineage: %+v", recStale)
	}
	if _, err := eng.Abandon(s2.LineageID, "cannot abandon recovered"); err == nil {
		t.Fatal("expected Abandon on already-recovered lineage to fail")
	}
	if _, err := eng.Recover(s2.LineageID, "already recovered"); err == nil {
		t.Fatal("expected second Recover on healthy already-recovered lineage to fail")
	}
	if _, err := eng.AnswerConsent(s2.LineageID, "granted"); err == nil {
		t.Fatal("expected AnswerConsent on recovered lineage to fail")
	}
	if _, err := eng.Submit(SubmitRequest{LineageID: s2.LineageID, Lens: "risk"}); err == nil {
		t.Fatal("expected Submit on recovered lineage to fail")
	}
	if _, err := eng.ApplyCorrection(s2.LineageID); err == nil {
		t.Fatal("expected ApplyCorrection on recovered lineage to fail")
	}
	if _, err := eng.Ack(s2.LineageID); err == nil {
		t.Fatal("expected Ack on recovered lineage to fail")
	}

	// 3. Recover corrupted lineage JSON.
	s3, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "recover corrupt json"})
	if err != nil {
		t.Fatalf("Start s3: %v", err)
	}
	linPath3 := filepath.Join(dir, ".git", "odd-agy", "rdd", "lineages", s3.LineageID+".json")
	if err := os.WriteFile(linPath3, []byte("{corrupt-json"), 0o644); err != nil {
		t.Fatalf("corrupt lineage json: %v", err)
	}
	recCorrupt, err := eng.Recover(s3.LineageID, "recovering corrupt state file")
	if err != nil {
		t.Fatalf("Recover corrupt JSON failed: %v", err)
	}
	if recCorrupt.Status != StatusRecovered || len(recCorrupt.Issues) == 0 {
		t.Fatalf("unexpected RecoverResult for corrupt JSON: %+v", recCorrupt)
	}
	if st3, err := eng.Status(s3.LineageID); err != nil || st3.Status != StatusRecovered {
		t.Fatalf("Status after corrupt Recover failed: (%+v, %v)", st3, err)
	}

	// 4. Recover tampered snapshot & missing snapshot directory.
	s4, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "recover tampered snapshot"})
	if err != nil {
		t.Fatalf("Start s4: %v", err)
	}
	candDir4 := filepath.Join(dir, ".git", "odd-agy", "candidates", s4.LineageID)
	manifest4 := filepath.Join(candDir4, "manifest.json")
	_ = os.Chmod(candDir4, 0o755)
	_ = os.Chmod(manifest4, 0o644)
	if err := os.WriteFile(manifest4, []byte(`{"tampered":true}`), 0o644); err != nil {
		t.Fatalf("tamper manifest4: %v", err)
	}
	recTamper, err := eng.Recover(s4.LineageID, "snapshot tampered")
	if err != nil {
		t.Fatalf("Recover tampered snapshot failed: %v", err)
	}
	if recTamper.Status != StatusRecovered || !strings.Contains(strings.Join(recTamper.Issues, "; "), "snapshot") {
		t.Fatalf("expected snapshot verification issue in RecoverResult, got %+v", recTamper)
	}

	s5, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "recover missing snapshot"})
	if err != nil {
		t.Fatalf("Start s5: %v", err)
	}
	candDir5 := filepath.Join(dir, ".git", "odd-agy", "candidates", s5.LineageID)
	_ = filepath.WalkDir(candDir5, func(p string, d os.DirEntry, err error) error {
		if err == nil {
			_ = os.Chmod(p, 0o755)
		}
		return nil
	})
	if err := os.RemoveAll(candDir5); err != nil {
		t.Fatalf("remove candDir5: %v", err)
	}
	recMissing, err := eng.Recover(s5.LineageID, "snapshot directory removed")
	if err != nil {
		t.Fatalf("Recover missing snapshot failed: %v", err)
	}
	if recMissing.Status != StatusRecovered || !strings.Contains(strings.Join(recMissing.Issues, "; "), "snapshot") {
		t.Fatalf("expected missing snapshot issue in RecoverResult, got %+v", recMissing)
	}

	// 5. Closed / burned lineage cannot be abandoned or recovered, and fresh Start proceeds cleanly.
	s6, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "burned lineage check"})
	if err != nil {
		t.Fatalf("Start s6: %v", err)
	}
	if _, err := eng.AnswerConsent(s6.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent s6: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{LineageID: s6.LineageID, Lens: "risk"}); err != nil {
		t.Fatalf("Submit s6: %v", err)
	}
	if _, err := eng.Ack(s6.LineageID); err != nil {
		t.Fatalf("Ack s6: %v", err)
	}
	if _, err := eng.Abandon(s6.LineageID, "too late"); err == nil {
		t.Fatal("expected Abandon on closed/burned lineage to fail")
	}
	if _, err := eng.Recover(s6.LineageID, "too late"); err == nil {
		t.Fatal("expected Recover on closed/burned lineage to fail")
	}

	// Burned lineage cross-checked against consumed-digests.json even when lineage file is corrupt or deleted.
	linPath6 := filepath.Join(dir, ".git", "odd-agy", "rdd", "lineages", s6.LineageID+".json")
	if err := os.WriteFile(linPath6, []byte("{corrupt"), 0o644); err != nil {
		t.Fatalf("corrupt burned lineage6: %v", err)
	}
	if _, err := eng.Recover(s6.LineageID, "try bypass via corrupt state"); err == nil {
		t.Fatal("expected Recover to reject burned lineage even when state JSON is corrupt")
	}
	if err := os.Remove(linPath6); err != nil {
		t.Fatalf("remove burned lineage6: %v", err)
	}
	if _, err := eng.Recover(s6.LineageID, "try bypass via deleted state"); err == nil {
		t.Fatal("expected Recover to reject burned lineage even when state JSON is deleted")
	}
	if _, err := eng.Abandon(s6.LineageID, "try bypass via deleted state"); err == nil {
		t.Fatal("expected Abandon to reject burned lineage when state JSON is deleted")
	}

	// Corrupt consumed-digests.json causes Recover/Abandon to fail closed.
	consumedFile := filepath.Join(dir, ".git", "odd-agy", "rdd", "consumed-digests.json")
	origConsumed, err := os.ReadFile(consumedFile)
	if err != nil {
		t.Fatalf("read consumed-digests.json: %v", err)
	}
	if err := os.WriteFile(consumedFile, []byte("{corrupt-ledger"), 0o644); err != nil {
		t.Fatalf("corrupt consumed-digests.json: %v", err)
	}
	s7, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "ledger fail closed"})
	if err != nil {
		t.Fatalf("Start s7: %v", err)
	}
	if _, err := eng.Abandon(s7.LineageID, "ledger corrupt"); err == nil {
		t.Fatal("expected Abandon to fail closed when consumed-digests.json is corrupt")
	}
	if _, err := eng.Recover(s7.LineageID, "ledger corrupt"); err == nil {
		t.Fatal("expected Recover to fail closed when consumed-digests.json is corrupt")
	}
	if err := os.WriteFile(consumedFile, origConsumed, 0o644); err != nil {
		t.Fatalf("restore consumed-digests.json: %v", err)
	}

	// 6. Intact StatusDeclined lineage is terminal: Abandon and Recover must reject it and preserve its JSON byte-identically.
	sDeclined, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "declined terminal check"})
	if err != nil {
		t.Fatalf("Start sDeclined: %v", err)
	}
	if decSt, err := eng.AnswerConsent(sDeclined.LineageID, "declined"); err != nil || decSt.Status != StatusDeclined {
		t.Fatalf("AnswerConsent(declined) = (%+v, %v), want StatusDeclined", decSt, err)
	}
	linPathDeclined := filepath.Join(dir, ".git", "odd-agy", "rdd", "lineages", sDeclined.LineageID+".json")
	origDeclinedJSON, err := os.ReadFile(linPathDeclined)
	if err != nil {
		t.Fatalf("read declined lineage JSON: %v", err)
	}
	if _, err := eng.Abandon(sDeclined.LineageID, "cannot abandon declined"); err == nil {
		t.Fatal("expected Abandon on terminal StatusDeclined lineage to fail")
	}
	afterAbandonJSON, err := os.ReadFile(linPathDeclined)
	if err != nil {
		t.Fatalf("read declined lineage JSON after Abandon: %v", err)
	}
	if string(afterAbandonJSON) != string(origDeclinedJSON) {
		t.Fatalf("Abandon modified declined lineage JSON:\ngot:\n%s\nwant:\n%s", afterAbandonJSON, origDeclinedJSON)
	}
	if _, err := eng.Recover(sDeclined.LineageID, "cannot recover intact declined"); err == nil {
		t.Fatal("expected Recover on intact terminal StatusDeclined lineage to fail")
	}
	afterRecoverJSON, err := os.ReadFile(linPathDeclined)
	if err != nil {
		t.Fatalf("read declined lineage JSON after Recover: %v", err)
	}
	if string(afterRecoverJSON) != string(origDeclinedJSON) {
		t.Fatalf("Recover overwrote intact declined lineage JSON:\ngot:\n%s\nwant:\n%s", afterRecoverJSON, origDeclinedJSON)
	}
	if stDec, err := eng.Status(sDeclined.LineageID); err != nil || stDec.Status != StatusDeclined {
		t.Fatalf("Status after rejected Abandon/Recover = (%+v, %v), want StatusDeclined", stDec, err)
	}
}



