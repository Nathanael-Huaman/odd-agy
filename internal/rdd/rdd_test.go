package rdd

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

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
	for _, want := range []string{"ask_question", "granted", "declined", "odd_review_consent"} {
		if !strings.Contains(declinedStart.ConsentPrompt, want) {
			t.Fatalf("StartResult.ConsentPrompt = %q, want substring %q", declinedStart.ConsentPrompt, want)
		}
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

func TestStartRequestContextPathRejectsSensitiveAndGitTargets(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "app.go", "package app\n", 0o644)
	writeFile(t, dir, ".env", "TOKEN=secret\n", 0o600)
	writeFile(t, dir, "cert.pem", "-----BEGIN CERTIFICATE-----\n", 0o600)
	if err := os.Symlink(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "link.pem")); err != nil {
		t.Fatalf("symlink link.pem: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, ".env"), filepath.Join(dir, "link-env.txt")); err != nil {
		t.Fatalf("symlink link-env.txt: %v", err)
	}

	for _, bad := range []string{".env", ".git/config", "link.pem", "link-env.txt"} {
		_, err := eng.Start(StartRequest{
			Lenses:             []string{"risk"},
			LensesReason:       "sensitive request context rejection",
			RequestContextPath: bad,
		})
		if err == nil {
			t.Fatalf("expected Start to reject requestContextPath %q", bad)
		}
		if !strings.Contains(err.Error(), "targets a sensitive or .git path") {
			t.Fatalf("requestContextPath %q error = %v, want sensitive/.git rejection", bad, err)
		}
	}

	entries, err := os.ReadDir(filepath.Join(dir, ".git", "odd-agy", "candidates"))
	if err == nil && len(entries) > 0 {
		t.Fatalf("expected no snapshots created for rejected requestContextPath, found %d", len(entries))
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
		".env":             true,
		".env.production":  true,
		"certs/server.key": true,
		"certs/ca.pem":     true,
		"secrets.json":     true,
		"keys/id_rsa":      true,
		"keys/id_ed25519":  true,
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

// --- T1 RED tests (S1 frozen requestContext, S2 byte budget + scope audit, S3 rev-2 archival) ---

func TestScopePageFrozenRequestContextOnFirstPageOnly(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	frozenCtx := "# Frozen Spec\nImmutable request context body\n"
	writeFile(t, dir, "app.go", "package app\nfunc Run() int { return 1 }\n", 0o644)
	writeFile(t, dir, "docs/spec.md", frozenCtx, 0o644)
	writeFile(t, dir, "docs/extra.md", "# Extra\n", 0o644)
	writeFile(t, dir, "docs/more.md", "# More\n", 0o644)

	st, err := eng.Start(StartRequest{
		Lenses:             []string{"risk"},
		LensesReason:       "frozen request context delivery",
		RequestContextPath: "docs/spec.md",
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	page1, err := eng.Scope(st.LineageID, 0, 1)
	if err != nil {
		t.Fatalf("Scope page 1 failed: %v", err)
	}
	if page1.RequestContext != frozenCtx {
		t.Fatalf("page1.RequestContext = %q, want exact frozen %q", page1.RequestContext, frozenCtx)
	}

	// Page 0 with a large limit must still carry the frozen context.
	fullPage, err := eng.Scope(st.LineageID, 0, 100)
	if err != nil {
		t.Fatalf("Scope full page failed: %v", err)
	}
	if fullPage.RequestContext != frozenCtx {
		t.Fatalf("fullPage.RequestContext = %q, want exact frozen %q", fullPage.RequestContext, frozenCtx)
	}

	// Subsequent pages must omit the request context entirely (no payload repetition).
	if !page1.HasMore {
		t.Fatalf("expected hasMore on page 1, got %+v", page1)
	}
	page2, err := eng.Scope(st.LineageID, page1.NextCursor, 1)
	if err != nil {
		t.Fatalf("Scope page 2 failed: %v", err)
	}
	if page2.Cursor == 0 {
		t.Fatalf("expected non-zero cursor for page 2, got %+v", page2)
	}
	if page2.RequestContext != "" {
		t.Fatalf("page2.RequestContext = %q, want omitted on cursor > 0", page2.RequestContext)
	}

	rawJSON, err := json.Marshal(page2)
	if err != nil {
		t.Fatalf("marshal page2: %v", err)
	}
	if strings.Contains(string(rawJSON), "requestContext") {
		t.Fatalf("expected requestContext omitted from subsequent page JSON, got %s", string(rawJSON))
	}

	// A lineage frozen without a requestContextPath never exposes requestContext.
	dir2 := initTempRepo(t)
	eng2 := NewEngine(dir2)
	writeFile(t, dir2, "app.go", "package app\n", 0o644)
	st2, err := eng2.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "no context"})
	if err != nil {
		t.Fatalf("Start without context failed: %v", err)
	}
	if _, err := eng2.AnswerConsent(st2.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}
	noCtxPage, err := eng2.Scope(st2.LineageID, 0, 10)
	if err != nil {
		t.Fatalf("Scope without context failed: %v", err)
	}
	if noCtxPage.RequestContext != "" {
		t.Fatalf("expected empty RequestContext without frozen context, got %q", noCtxPage.RequestContext)
	}
	noCtxJSON, err := json.Marshal(noCtxPage)
	if err != nil {
		t.Fatalf("marshal noCtxPage: %v", err)
	}
	if strings.Contains(string(noCtxJSON), "requestContext") {
		t.Fatalf("expected requestContext omitted when not frozen, got %s", string(noCtxJSON))
	}
}

func TestScopeByteBudgetPaginationAlwaysAdvancesAndTracksAudit(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "README.md", "# Base\n", 0o644)
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "base")

	// Sorted order: f0_big.txt, f1.txt, f2.txt, f3.txt, f4.txt
	// f0_big.txt alone already exceeds the 128 KiB budget but must still be returned.
	writeFile(t, dir, "f0_big.txt", strings.Repeat("B", 200*1024), 0o644)
	chunk := strings.Repeat("A", 40*1024)
	for _, name := range []string{"f1.txt", "f2.txt", "f3.txt", "f4.txt"} {
		writeFile(t, dir, name, chunk+"\n", 0o644)
	}

	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "byte budget pagination"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	before, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status before scope failed: %v", err)
	}
	if before.ScopeReadCount != 0 || before.ScopeFullyRead {
		t.Fatalf("expected fresh audit state, got %+v", before)
	}

	var allPaths []string
	cursor := 0
	pageCount := 0
	for {
		page, err := eng.Scope(st.LineageID, cursor, 0)
		if err != nil {
			t.Fatalf("Scope(cursor=%d) failed: %v", cursor, err)
		}
		pageCount++
		if len(page.Files) == 0 {
			t.Fatalf("page at cursor %d returned zero files; pagination must always advance", cursor)
		}
		if page.Limit != defaultScopeLimit {
			t.Fatalf("page.Limit = %d, want default %d", page.Limit, defaultScopeLimit)
		}
		if len(page.Files) > defaultScopeLimit {
			t.Fatalf("page at cursor %d returned %d files, exceeding limit %d", cursor, len(page.Files), defaultScopeLimit)
		}
		byteSum := 0
		for _, f := range page.Files {
			byteSum += len(f.Diff) + len(f.Content)
			allPaths = append(allPaths, f.Path)
		}
		if len(page.Files) > 1 && byteSum > defaultScopeMaxBytes {
			t.Fatalf("page at cursor %d returned %d files totalling %d bytes, exceeding budget %d", cursor, len(page.Files), byteSum, defaultScopeMaxBytes)
		}
		if page.HasMore {
			if page.NextCursor <= cursor {
				t.Fatalf("page at cursor %d has hasMore=true but nextCursor=%d does not advance", cursor, page.NextCursor)
			}
		} else if page.NextCursor != 0 {
			t.Fatalf("terminal page has nextCursor=%d, want 0", page.NextCursor)
		}
		cursor = page.NextCursor
		if !page.HasMore {
			break
		}
		if pageCount > 100 {
			t.Fatal("pagination did not terminate")
		}
	}

	if pageCount < 2 {
		t.Fatalf("expected the snapshot to be split across multiple pages, got %d page(s)", pageCount)
	}
	wantPaths := []string{"f0_big.txt", "f1.txt", "f2.txt", "f3.txt", "f4.txt"}
	if !slices.Equal(allPaths, wantPaths) {
		t.Fatalf("pagination coverage = %v, want %v", allPaths, wantPaths)
	}

	after, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status after scope failed: %v", err)
	}
	if after.ScopeReadCount != pageCount {
		t.Fatalf("ScopeReadCount = %d, want %d", after.ScopeReadCount, pageCount)
	}
	if !after.ScopeFullyRead {
		t.Fatalf("expected ScopeFullyRead=true after reading every page, got %+v", after)
	}
}

func TestScopeByteBudgetSingleOversizedFileStillAdvances(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "README.md", "# Base\n", 0o644)
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "base")
	writeFile(t, dir, "huge.txt", strings.Repeat("Z", defaultScopeMaxBytes+4096), 0o644)

	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "single oversized file"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	page, err := eng.Scope(st.LineageID, 0, 0)
	if err != nil {
		t.Fatalf("Scope failed: %v", err)
	}
	if len(page.Files) != 1 || page.Files[0].Path != "huge.txt" {
		t.Fatalf("expected exactly the oversized file on page 0, got %+v", page.Files)
	}
	if page.HasMore || page.NextCursor != 0 {
		t.Fatalf("expected terminal single-file page, got hasMore=%v nextCursor=%d", page.HasMore, page.NextCursor)
	}
	status, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if !status.ScopeFullyRead {
		t.Fatalf("expected ScopeFullyRead=true for single-file snapshot, got %+v", status)
	}
}

func TestApplyCorrectionArchivesRevisionAndResetsAdvisories(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "svc.go", "package svc\nfunc Do() int { return 1 }\n", 0o644)
	runGit(t, dir, "add", "svc.go")
	runGit(t, dir, "commit", "-m", "base")
	writeFile(t, dir, "svc.go", "package svc\nfunc Do() int { return 2 }\n", 0o644)

	st, err := eng.Start(StartRequest{Lenses: []string{"risk", "reliability"}, LensesReason: "rev2 archival"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}
	rev1Status, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	rev1Digest := rev1Status.CandidateDigest

	// Accumulate scope audit state in rev 1 so the correction reset is observable.
	if _, err := eng.Scope(st.LineageID, 0, 10); err != nil {
		t.Fatalf("Scope rev1 failed: %v", err)
	}

	if _, err := eng.Submit(SubmitRequest{
		LineageID: st.LineageID,
		Lens:      "risk",
		Findings: []Finding{
			{ID: "rel-1", Severity: SeverityWARNING, Causality: CausalityCandidate, Location: "svc.go:2", Claim: "rev1 warning"},
			{ID: "rel-2", Severity: SeveritySUGGESTION, Causality: CausalityCandidate, Location: "svc.go:2", Claim: "rev1 suggestion"},
			{ID: "rel-blk", Severity: SeveritySEVERE, Causality: CausalityCandidate, Location: "svc.go:2", Claim: "rev1 blocker"},
		},
	}); err != nil {
		t.Fatalf("Submit risk rev1 failed: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{LineageID: st.LineageID, Lens: "reliability"}); err != nil {
		t.Fatalf("Submit reliability rev1 failed: %v", err)
	}
	if _, err := eng.Submit(SubmitRequest{
		LineageID: st.LineageID,
		Lens:      "refuter",
		Verdicts:  []RefuterVerdict{{FindingID: "rel-blk", Verdict: VerdictConfirmed, Rationale: "real bug"}},
	}); err != nil {
		t.Fatalf("Submit refuter rev1 failed: %v", err)
	}

	preCorrection, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status before correction failed: %v", err)
	}
	if preCorrection.ScopeReadCount == 0 || !preCorrection.ScopeFullyRead {
		t.Fatalf("expected rev1 scope audit state before correction, got %+v", preCorrection)
	}

	rev2Status, err := eng.ApplyCorrection(st.LineageID)
	if err != nil {
		t.Fatalf("ApplyCorrection failed: %v", err)
	}

	// Rev-1 snapshot archived and rev-2 state reset.
	if len(rev2Status.RevisionHistory) != 1 {
		t.Fatalf("RevisionHistory length = %d, want 1 (%+v)", len(rev2Status.RevisionHistory), rev2Status.RevisionHistory)
	}
	archived := rev2Status.RevisionHistory[0]
	if archived.Revision != 1 || archived.CandidateDigest != rev1Digest {
		t.Fatalf("archived record = %+v, want revision 1 / digest %s", archived, rev1Digest)
	}
	if len(archived.Advisories) != 2 || len(archived.Blockers) != 1 || len(archived.RefuterVerdicts) != 1 {
		t.Fatalf("archived findings = %+v, want 2 advisories / 1 blocker / 1 verdict", archived)
	}
	if archived.Advisories[0].ID != "rel-1" || archived.Blockers[0].ID != "rel-blk" || archived.RefuterVerdicts[0].FindingID != "rel-blk" {
		t.Fatalf("archived findings content unexpected: %+v", archived)
	}
	if len(rev2Status.Advisories) != 0 || len(rev2Status.Blockers) != 0 || rev2Status.RefuterVerdicts != nil {
		t.Fatalf("expected rev-2 advisories/blockers/verdicts reset, got %+v", rev2Status)
	}
	if rev2Status.ScopeReadCount != 0 || rev2Status.ScopeFullyRead {
		t.Fatalf("expected scope audit reset on correction, got count=%d fully=%v", rev2Status.ScopeReadCount, rev2Status.ScopeFullyRead)
	}

	// Rev-2 accepts finding IDs that existed in rev-1 advisories/blockers.
	rev2AfterSubmit, err := eng.Submit(SubmitRequest{
		LineageID: st.LineageID,
		Lens:      "risk",
		Findings: []Finding{
			{ID: "rel-1", Severity: SeverityWARNING, Causality: CausalityCandidate, Location: "svc.go:2", Claim: "rev2 warning"},
			{ID: "rel-2", Severity: SeverityWARNING, Causality: CausalityCandidate, Location: "svc.go:2", Claim: "rev2 warning two"},
			{ID: "rel-blk", Severity: SeveritySEVERE, Causality: CausalityCandidate, Location: "svc.go:2", Claim: "rev2 blocker"},
		},
	})
	if err != nil {
		t.Fatalf("rev-2 Submit with rev-1 finding ids failed: %v", err)
	}
	if len(rev2AfterSubmit.Advisories) != 2 || len(rev2AfterSubmit.Blockers) != 1 {
		t.Fatalf("unexpected rev-2 findings after submit: %+v", rev2AfterSubmit)
	}
	for _, f := range rev2AfterSubmit.Advisories {
		if f.Claim == "rev1 warning" || f.Claim == "rev1 suggestion" {
			t.Fatalf("rev-2 advisories leaked rev-1 finding %+v", f)
		}
	}

	// Duplicates within the same revision are still rejected.
	if _, err := eng.Submit(SubmitRequest{
		LineageID: st.LineageID,
		Lens:      "reliability",
		Findings:  []Finding{{ID: "rel-1", Severity: SeverityWARNING, Causality: CausalityCandidate, Location: "svc.go:2", Claim: "dup across lenses"}},
	}); err == nil {
		t.Fatal("expected cross-lens duplicate finding id in the same revision to be rejected")
	} else if !strings.Contains(err.Error(), "duplicate finding id") {
		t.Fatalf("expected duplicate finding id error, got %v", err)
	}

	// RevisionHistory must be deep-copied out of Status.
	first, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	first.RevisionHistory[0].Advisories[0].Claim = "mutated"
	second, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if second.RevisionHistory[0].Advisories[0].Claim == "mutated" {
		t.Fatal("RevisionHistory is not deep-copied by cloneStatus")
	}
}

func TestSubmitWithoutScopeStaysAllowedAndScopeAuditTracksCoverage(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "a.txt", "alpha\n", 0o644)
	writeFile(t, dir, "b.txt", "beta\n", 0o644)
	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "submit without scope"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	// Direct Engine.Submit without any Scope call stays backward-compatible.
	if _, err := eng.Submit(SubmitRequest{LineageID: st.LineageID, Lens: "risk"}); err != nil {
		t.Fatalf("Submit without prior Scope must remain allowed, got %v", err)
	}

	dir2 := initTempRepo(t)
	eng2 := NewEngine(dir2)
	for i := 0; i < 3; i++ {
		writeFile(t, dir2, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("content-%d\n", i), 0o644)
	}
	st2, err := eng2.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "coverage tracking"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng2.AnswerConsent(st2.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	first, err := eng2.Scope(st2.LineageID, 0, 1)
	if err != nil {
		t.Fatalf("Scope page 1 failed: %v", err)
	}
	if !first.HasMore {
		t.Fatalf("expected hasMore on page 1, got %+v", first)
	}
	mid, err := eng2.Status(st2.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if mid.ScopeReadCount != 1 {
		t.Fatalf("ScopeReadCount = %d, want 1", mid.ScopeReadCount)
	}
	if mid.ScopeFullyRead {
		t.Fatal("ScopeFullyRead must stay false until every page is read")
	}

	// Re-reading the same page must not falsely mark full coverage.
	if _, err := eng2.Scope(st2.LineageID, 0, 1); err != nil {
		t.Fatalf("Scope re-read failed: %v", err)
	}
	reRead, err := eng2.Status(st2.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if reRead.ScopeFullyRead {
		t.Fatal("re-reading page 0 must not mark ScopeFullyRead")
	}
	if reRead.ScopeReadCount != 2 {
		t.Fatalf("ScopeReadCount = %d, want 2", reRead.ScopeReadCount)
	}
}

func TestPreserveScopePageAndLineageStatusWireCompatibility(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "a.txt", "alpha\n", 0o644)
	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "wire compatibility"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	// Fresh lineage: every pre-existing Status field survives and new fields stay omitted.
	fresh, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	freshJSON, err := json.Marshal(fresh)
	if err != nil {
		t.Fatalf("marshal fresh status: %v", err)
	}
	for _, key := range []string{
		`"lineageId"`, `"status"`, `"revision"`, `"manifestSha256"`, `"candidateDigest"`,
		`"lenses"`, `"lensesReason"`, `"pendingLenses"`, `"completedLenses"`,
		`"advisories"`, `"blockers"`, `"correctionBudget"`, `"correctionsUsed"`,
		`"authority"`, `"nextAction"`, `"createdAt"`, `"updatedAt"`,
	} {
		if !strings.Contains(string(freshJSON), key) {
			t.Fatalf("LineageStatus JSON lost pre-existing key %s: %s", key, string(freshJSON))
		}
	}
	for _, key := range []string{`"scopeReadCount"`, `"scopeFullyRead"`, `"revisionHistory"`, `"scopeCoveredUpTo"`} {
		if strings.Contains(string(freshJSON), key) {
			t.Fatalf("LineageStatus JSON must omit %s when zero/nil, got %s", key, string(freshJSON))
		}
	}

	page, err := eng.Scope(st.LineageID, 0, 0)
	if err != nil {
		t.Fatalf("Scope failed: %v", err)
	}
	pageJSON, err := json.Marshal(page)
	if err != nil {
		t.Fatalf("marshal scope page: %v", err)
	}
	for _, key := range []string{
		`"lineageId"`, `"revision"`, `"manifestSha256"`, `"totalFiles"`, `"cursor"`,
		`"limit"`, `"nextCursor"`, `"hasMore"`, `"files"`, `"diff"`, `"content"`,
	} {
		if !strings.Contains(string(pageJSON), key) {
			t.Fatalf("ScopePage JSON lost pre-existing key %s: %s", key, string(pageJSON))
		}
	}
	if strings.Contains(string(pageJSON), `"requestContext"`) {
		t.Fatalf("ScopePage JSON must omit requestContext when absent, got %s", string(pageJSON))
	}

	// Cursor past the end stays a well-formed empty terminal page (no error, no advance).
	over, err := eng.Scope(st.LineageID, 9999, 0)
	if err != nil {
		t.Fatalf("Scope with cursor past end failed: %v", err)
	}
	if len(over.Files) != 0 || over.HasMore || over.NextCursor != 0 {
		t.Fatalf("cursor past end = %+v, want empty terminal page", over)
	}

	// A lineage without a frozen manifest still fails closed exactly as before.
	candidateDir := filepath.Join(dir, ".git", "odd-agy", "candidates", st.LineageID)
	// freezeSnapshot locks the snapshot tree (dirs 0o500, files 0o400), which makes
	// os.RemoveAll fail with permission denied. Relax modes during a pre-walk first.
	if err := filepath.WalkDir(candidateDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return os.Chmod(path, 0o700)
		}
		return os.Chmod(path, 0o600)
	}); err != nil {
		t.Fatalf("relax candidate dir modes: %v", err)
	}
	if err := os.RemoveAll(candidateDir); err != nil {
		t.Fatalf("remove candidate dir: %v", err)
	}
	if _, err := eng.Scope(st.LineageID, 0, 10); err == nil {
		t.Fatal("expected Scope to fail closed when the frozen manifest is missing")
	}
}

// writeLineFile builds deterministic multi-line content with n padded lines.
func writeLineFile(n, lineLen int, prefix string) string {
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		body := fmt.Sprintf("%s-%04d ", prefix, i)
		if pad := lineLen - len(body); pad > 0 {
			body += strings.Repeat("x", pad)
		}
		sb.WriteString(body)
		sb.WriteString("\n")
	}
	return sb.String()
}

func TestScopeWithOptionsDiffModeOmitsContentAndSetsTotalLines(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "svc.go", "package svc\n\nfunc Run() int { return 1 }\n", 0o644)
	runGit(t, dir, "add", "svc.go")
	runGit(t, dir, "commit", "-m", "base")
	frozenContent := "package svc\n\nfunc Run() int { return 2 }\n\n// tail\n"
	writeFile(t, dir, "svc.go", frozenContent, 0o644)

	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "diff scope mode"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	diffPage, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Mode: ScopeModeDiff})
	if err != nil {
		t.Fatalf("ScopeWithOptions(diff) failed: %v", err)
	}
	if diffPage.Mode != ScopeModeDiff {
		t.Fatalf("diff page Mode = %q, want %q", diffPage.Mode, ScopeModeDiff)
	}
	if len(diffPage.Files) != 1 {
		t.Fatalf("diff page files = %d, want 1", len(diffPage.Files))
	}
	diffFile := diffPage.Files[0]
	if diffFile.Path != "svc.go" {
		t.Fatalf("diff page file path = %q, want svc.go", diffFile.Path)
	}
	if diffFile.Content != "" {
		t.Fatalf("diff mode must omit Content, got %q", diffFile.Content)
	}
	if diffFile.Diff == "" {
		t.Fatal("diff mode must keep the frozen Diff payload")
	}
	if diffFile.TotalLines != 5 {
		t.Fatalf("TotalLines = %d, want 5", diffFile.TotalLines)
	}

	diffJSON, err := json.Marshal(diffPage)
	if err != nil {
		t.Fatalf("marshal diff page: %v", err)
	}
	if !strings.Contains(string(diffJSON), `"mode":"diff"`) {
		t.Fatalf("diff page JSON missing mode=diff: %s", string(diffJSON))
	}
	if !strings.Contains(string(diffJSON), `"totalLines":5`) {
		t.Fatalf("diff page JSON missing totalLines: %s", string(diffJSON))
	}

	// Default (full) mode is unchanged: raw Content present, TotalLines zero, Mode empty.
	fullPage, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Mode: ""})
	if err != nil {
		t.Fatalf("ScopeWithOptions(default) failed: %v", err)
	}
	if fullPage.Mode != "" {
		t.Fatalf("full page Mode = %q, want empty for wire compatibility", fullPage.Mode)
	}
	if len(fullPage.Files) != 1 {
		t.Fatalf("full page files = %d, want 1", len(fullPage.Files))
	}
	if fullPage.Files[0].Content != frozenContent {
		t.Fatalf("full mode Content = %q, want raw frozen content", fullPage.Files[0].Content)
	}
	if fullPage.Files[0].TotalLines != 0 {
		t.Fatalf("full mode TotalLines = %d, want 0", fullPage.Files[0].TotalLines)
	}
	fullJSON, err := json.Marshal(fullPage)
	if err != nil {
		t.Fatalf("marshal full page: %v", err)
	}
	if strings.Contains(string(fullJSON), `"mode"`) {
		t.Fatalf("full page JSON must omit mode: %s", string(fullJSON))
	}
	if strings.Contains(string(fullJSON), `"totalLines"`) {
		t.Fatalf("full page JSON must omit totalLines: %s", string(fullJSON))
	}

	// Engine.Scope stays a full-mode delegate.
	legacyPage, err := eng.Scope(st.LineageID, 0, 0)
	if err != nil {
		t.Fatalf("Scope failed: %v", err)
	}
	if legacyPage.Mode != "" || legacyPage.Files[0].Content == "" {
		t.Fatalf("Scope must delegate to full mode, got %+v", legacyPage)
	}

	// Mode normalization lowercases and trims.
	upperPage, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Mode: "  DIFF  "})
	if err != nil {
		t.Fatalf("ScopeWithOptions(normalized DIFF) failed: %v", err)
	}
	if upperPage.Mode != ScopeModeDiff {
		t.Fatalf("normalized mode page Mode = %q, want diff", upperPage.Mode)
	}

	// Unknown modes are rejected with a clear error.
	if _, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Mode: "sideways"}); err == nil {
		t.Fatal("expected error for unknown scope mode")
	} else if !strings.Contains(err.Error(), "invalid scope mode") {
		t.Fatalf("unknown mode error = %v, want it to mention invalid scope mode", err)
	}

	// Freeze path never persists TotalLines, so manifest SHA-256 hashes stay stable.
	manifestPath := filepath.Join(dir, ".git", "odd-agy", "candidates", st.LineageID, "manifest.json")
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	if strings.Contains(string(rawManifest), "totalLines") {
		t.Fatal("manifest.json must never persist totalLines")
	}
}

func TestScopeWithOptionsDiffModeBudgetsOnDiffBytesOnly(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	bigContent := writeLineFile(2000, 100, "big")
	for i := 0; i < 3; i++ {
		writeFile(t, dir, fmt.Sprintf("f%d.txt", i), bigContent, 0o644)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	// Tiny diffs, huge untouched Content: only diff bytes may drive the budget.
	for i := 0; i < 3; i++ {
		writeFile(t, dir, fmt.Sprintf("f%d.txt", i), bigContent+fmt.Sprintf("tweak-%d\n", i), 0o644)
	}

	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "diff byte budget"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	// Full mode budget (diff+content) splits one oversized file per page.
	fullPages := 0
	cursor := 0
	for {
		page, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Cursor: cursor})
		if err != nil {
			t.Fatalf("full Scope(cursor=%d) failed: %v", cursor, err)
		}
		if len(page.Files) == 0 {
			t.Fatalf("full page at cursor %d returned zero files", cursor)
		}
		fullPages++
		cursor = page.NextCursor
		if !page.HasMore {
			break
		}
		if fullPages > 20 {
			t.Fatal("full pagination did not terminate")
		}
	}
	if fullPages != 3 {
		t.Fatalf("full mode pages = %d, want 3 (one oversized file per page)", fullPages)
	}

	// Diff mode packs the same snapshot into a single page.
	diffPage, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Mode: ScopeModeDiff})
	if err != nil {
		t.Fatalf("diff Scope failed: %v", err)
	}
	if len(diffPage.Files) != 3 || diffPage.HasMore || diffPage.NextCursor != 0 {
		t.Fatalf("diff page = %d files, hasMore=%v, nextCursor=%d; want all 3 in one terminal page", len(diffPage.Files), diffPage.HasMore, diffPage.NextCursor)
	}
	totalDiff := 0
	for _, f := range diffPage.Files {
		if f.Content != "" {
			t.Fatalf("diff mode leaked Content for %s", f.Path)
		}
		if f.TotalLines != 2001 {
			t.Fatalf("%s TotalLines = %d, want 2001", f.Path, f.TotalLines)
		}
		totalDiff += len(f.Diff)
	}
	if totalDiff > defaultScopeMaxBytes {
		t.Fatalf("diff payload %d exceeded budget %d unexpectedly", totalDiff, defaultScopeMaxBytes)
	}

	// Diff budget also counts the cursor-0 request context.
	dirCtx := initTempRepo(t)
	engCtx := NewEngine(dirCtx)
	frozenCtx := strings.Repeat("#", 126*1024)
	writeFile(t, dirCtx, "docs/spec.md", frozenCtx, 0o644)
	runGit(t, dirCtx, "add", "docs/spec.md")
	runGit(t, dirCtx, "commit", "-m", "base")
	for i := 0; i < 3; i++ {
		writeFile(t, dirCtx, fmt.Sprintf("f%d.txt", i), writeLineFile(80, 100, "small"), 0o644)
	}
	stCtx, err := engCtx.Start(StartRequest{
		Lenses:             []string{"risk"},
		LensesReason:       "diff budget with request context",
		RequestContextPath: "docs/spec.md",
	})
	if err != nil {
		t.Fatalf("Start with context failed: %v", err)
	}
	if _, err := engCtx.AnswerConsent(stCtx.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	ctxPage, err := engCtx.ScopeWithOptions(stCtx.LineageID, ScopeOptions{Mode: ScopeModeDiff})
	if err != nil {
		t.Fatalf("diff Scope with context failed: %v", err)
	}
	if ctxPage.RequestContext != frozenCtx {
		t.Fatalf("diff page RequestContext = %d bytes, want %d bytes", len(ctxPage.RequestContext), len(frozenCtx))
	}
	if len(ctxPage.Files) != 1 || !ctxPage.HasMore {
		t.Fatalf("cursor-0 diff page = %d files/hasMore=%v, want the request context to consume the budget", len(ctxPage.Files), ctxPage.HasMore)
	}
	ctxPage2, err := engCtx.ScopeWithOptions(stCtx.LineageID, ScopeOptions{Cursor: ctxPage.NextCursor, Mode: ScopeModeDiff})
	if err != nil {
		t.Fatalf("diff Scope page 2 failed: %v", err)
	}
	if ctxPage2.RequestContext != "" {
		t.Fatal("requestContext must only be delivered on cursor 0")
	}
	if len(ctxPage2.Files) != 2 || ctxPage2.HasMore {
		t.Fatalf("cursor>0 diff page = %d files/hasMore=%v, want the remaining 2 files", len(ctxPage2.Files), ctxPage2.HasMore)
	}
}

func TestScopeWithOptionsDiffModeRedactsSensitiveFiles(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "app.go", "package app\nfunc Run() int { return 1 }\n", 0o644)
	writeFile(t, dir, ".env", "BASE=1\n", 0o644)
	runGit(t, dir, "add", "app.go", ".env")
	runGit(t, dir, "commit", "-m", "base")

	writeFile(t, dir, "app.go", "package app\nfunc Run() int { return 2 }\n", 0o644)
	writeFile(t, dir, ".env", "API_KEY=diff-mode-secret\nSECOND=line\n", 0o644)

	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "diff redaction"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	page, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Mode: ScopeModeDiff, Limit: 10})
	if err != nil {
		t.Fatalf("ScopeWithOptions(diff) failed: %v", err)
	}
	if len(page.Files) != 2 {
		t.Fatalf("diff page files = %d, want 2", len(page.Files))
	}
	for _, f := range page.Files {
		if strings.Contains(f.Diff, "diff-mode-secret") {
			t.Fatalf("diff mode leaked sensitive secret for %s", f.Path)
		}
		if f.Path != ".env" {
			continue
		}
		if f.Diff != "[REDACTED SENSITIVE FILE CONTENT]" {
			t.Fatalf(".env diff = %q, want redaction marker", f.Diff)
		}
		if f.Content != "" {
			t.Fatalf(".env diff-mode content = %q, want empty", f.Content)
		}
		if f.TotalLines != 0 {
			t.Fatalf(".env diff-mode TotalLines = %d, want 0", f.TotalLines)
		}
	}

	// Full mode keeps the historical redaction contract for both Diff and Content.
	fullPage, err := eng.Scope(st.LineageID, 0, 10)
	if err != nil {
		t.Fatalf("Scope failed: %v", err)
	}
	for _, f := range fullPage.Files {
		if f.Path != ".env" {
			continue
		}
		if f.Diff != "[REDACTED SENSITIVE FILE CONTENT]" || f.Content != "[REDACTED SENSITIVE FILE CONTENT]" {
			t.Fatalf("full mode .env = %+v, want both redacted", f)
		}
		if f.TotalLines != 0 {
			t.Fatalf("full mode .env TotalLines = %d, want 0", f.TotalLines)
		}
	}
}

func TestScopeWithOptionsPreservesScopeAuditTracking(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "README.md", "# Base\n", 0o644)
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "base")
	for i := 0; i < 3; i++ {
		writeFile(t, dir, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("content-%d\n", i), 0o644)
	}
	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "diff audit tracking"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	page1, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Limit: 1, Mode: ScopeModeDiff})
	if err != nil {
		t.Fatalf("diff Scope page 1 failed: %v", err)
	}
	if !page1.HasMore || len(page1.Files) != 1 {
		t.Fatalf("page1 = %d files/hasMore=%v, want 1 file with more", len(page1.Files), page1.HasMore)
	}
	mid, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if mid.ScopeReadCount != 1 || mid.ScopeFullyRead {
		t.Fatalf("mid audit = count %d fully %v, want 1/false", mid.ScopeReadCount, mid.ScopeFullyRead)
	}

	page2, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Cursor: page1.NextCursor, Limit: 1, Mode: ScopeModeDiff})
	if err != nil {
		t.Fatalf("diff Scope page 2 failed: %v", err)
	}
	page3, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Cursor: page2.NextCursor, Limit: 1, Mode: ScopeModeDiff})
	if err != nil {
		t.Fatalf("diff Scope page 3 failed: %v", err)
	}
	if page3.HasMore {
		t.Fatalf("page3 must be terminal, got %+v", page3)
	}
	after, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if after.ScopeReadCount != 3 || !after.ScopeFullyRead {
		t.Fatalf("audit = count %d fully %v, want 3/true", after.ScopeReadCount, after.ScopeFullyRead)
	}

	// Invalid cursors are still rejected in diff mode.
	if _, err := eng.ScopeWithOptions(st.LineageID, ScopeOptions{Cursor: -1, Mode: ScopeModeDiff}); err == nil {
		t.Fatal("expected error for negative cursor in diff mode")
	}
}

func TestReadFileRangeReturnsExactFrozenLines(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "data.txt", "one\ntwo\nthree\n", 0o644)
	runGit(t, dir, "add", "data.txt")
	runGit(t, dir, "commit", "-m", "base")
	writeFile(t, dir, "data.txt", "one\ntwo\nthree\nfour\n", 0o644)

	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "frozen range reads"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}
	status, err := eng.Status(st.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}

	// A live worktree edit after the freeze must never leak into range reads.
	writeFile(t, dir, "data.txt", "live-secret-line\n", 0o644)

	all, err := eng.ReadFileRange(st.LineageID, "data.txt", 0, 0)
	if err != nil {
		t.Fatalf("ReadFileRange failed: %v", err)
	}
	if all.LineageID != st.LineageID || all.Revision != 1 || all.ManifestSHA256 != status.ManifestSHA256 {
		t.Fatalf("range identity = %+v, want lineage/revision/manifest of the frozen snapshot", all)
	}
	if all.Path != "data.txt" || all.StartLine != 1 || all.EndLine != 4 || all.TotalLines != 4 || all.HasMore {
		t.Fatalf("range metadata = %+v, want data.txt lines 1..4 of 4", all)
	}
	want := "1: one\n2: two\n3: three\n4: four\n"
	if all.Content != want {
		t.Fatalf("range content = %q, want %q", all.Content, want)
	}
	if strings.Contains(all.Content, "live-secret-line") {
		t.Fatal("ReadFileRange leaked the live worktree file")
	}

	// Exact explicit 1-based window.
	mid, err := eng.ReadFileRange(st.LineageID, "data.txt", 2, 3)
	if err != nil {
		t.Fatalf("ReadFileRange(2,3) failed: %v", err)
	}
	if mid.Content != "2: two\n3: three\n" || mid.StartLine != 2 || mid.EndLine != 3 || !mid.HasMore {
		t.Fatalf("ReadFileRange(2,3) = %+v, want lines 2..3 of 4 with more", mid)
	}

	// Inclusive single-line window.
	single, err := eng.ReadFileRange(st.LineageID, "data.txt", 4, 4)
	if err != nil {
		t.Fatalf("ReadFileRange(4,4) failed: %v", err)
	}
	if single.Content != "4: four\n" || single.EndLine != 4 || single.HasMore {
		t.Fatalf("ReadFileRange(4,4) = %+v", single)
	}

	// endLine < startLine falls back to the default window.
	fallback, err := eng.ReadFileRange(st.LineageID, "data.txt", 3, 1)
	if err != nil {
		t.Fatalf("ReadFileRange(3,1) failed: %v", err)
	}
	if fallback.StartLine != 3 || fallback.EndLine != 4 || fallback.Content != "3: three\n4: four\n" {
		t.Fatalf("ReadFileRange(3,1) = %+v", fallback)
	}

	// Normalized path lookups (leading "./" and/or whitespace) still resolve.
	norm, err := eng.ReadFileRange(st.LineageID, "  ./data.txt  ", 1, 1)
	if err != nil {
		t.Fatalf("ReadFileRange(normalized) failed: %v", err)
	}
	if norm.Content != "1: one\n" {
		t.Fatalf("ReadFileRange(normalized) = %+v", norm)
	}

	// The frozen snapshot keeps serving the pre-edit content afterwards.
	again, err := eng.ReadFileRange(st.LineageID, "data.txt", 4, 4)
	if err != nil {
		t.Fatalf("ReadFileRange repeat failed: %v", err)
	}
	if again.Content != "4: four\n" {
		t.Fatalf("repeat range content = %q, want the frozen line", again.Content)
	}
}

func TestReadFileRangeCapsAndHasMore(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "README.md", "# Base\n", 0o644)
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "base")
	writeFile(t, dir, "wide.txt", writeLineFile(1000, 20, "line"), 0o644)
	writeFile(t, dir, "padded.txt", writeLineFile(400, 300, "pad"), 0o644)
	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "range caps"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	// Default window: defaultFileRangeLines lines.
	defaulted, err := eng.ReadFileRange(st.LineageID, "wide.txt", 0, 0)
	if err != nil {
		t.Fatalf("ReadFileRange(default) failed: %v", err)
	}
	if defaulted.StartLine != 1 || defaulted.EndLine != defaultFileRangeLines || defaulted.TotalLines != 1000 || !defaulted.HasMore {
		t.Fatalf("default window = %+v, want lines 1..%d of 1000 with more", defaulted, defaultFileRangeLines)
	}
	if got := strings.Count(defaulted.Content, "\n"); got != defaultFileRangeLines {
		t.Fatalf("default window emitted %d lines, want %d", got, defaultFileRangeLines)
	}
	if !strings.HasPrefix(defaulted.Content, "1: line-0001 ") {
		t.Fatalf("default window must use the 1-based numbered prefix, got %q", defaulted.Content[:min(40, len(defaulted.Content))])
	}

	// An explicit huge window is clamped to maxFileRangeLines.
	capped, err := eng.ReadFileRange(st.LineageID, "wide.txt", 1, 1000)
	if err != nil {
		t.Fatalf("ReadFileRange(capped) failed: %v", err)
	}
	if capped.StartLine != 1 || capped.EndLine != maxFileRangeLines || !capped.HasMore {
		t.Fatalf("capped window = %+v, want lines 1..%d with more", capped, maxFileRangeLines)
	}
	if got := strings.Count(capped.Content, "\n"); got != maxFileRangeLines {
		t.Fatalf("capped window emitted %d lines, want %d", got, maxFileRangeLines)
	}

	// The byte cap clamps a maxFileRangeLines request further down.
	byteCapped, err := eng.ReadFileRange(st.LineageID, "padded.txt", 1, 400)
	if err != nil {
		t.Fatalf("ReadFileRange(byte cap) failed: %v", err)
	}
	if byteCapped.TotalLines != 400 {
		t.Fatalf("padded TotalLines = %d, want 400", byteCapped.TotalLines)
	}
	if byteCapped.EndLine >= 400 || byteCapped.EndLine < 1 {
		t.Fatalf("byte-capped EndLine = %d, want 1 <= end < 400", byteCapped.EndLine)
	}
	if !byteCapped.HasMore {
		t.Fatal("byte-capped window must report HasMore=true")
	}
	if len(byteCapped.Content) > defaultFileRangeMaxBytes {
		t.Fatalf("byte-capped content = %d bytes, want <= %d", len(byteCapped.Content), defaultFileRangeMaxBytes)
	}
	if got := strings.Count(byteCapped.Content, "\n"); got != byteCapped.EndLine {
		t.Fatalf("byte-capped window emitted %d lines, want %d", got, byteCapped.EndLine)
	}

	// The tail window terminates without HasMore.
	tail, err := eng.ReadFileRange(st.LineageID, "wide.txt", 990, 0)
	if err != nil {
		t.Fatalf("ReadFileRange(tail) failed: %v", err)
	}
	if tail.StartLine != 990 || tail.EndLine != 1000 || tail.HasMore || tail.TotalLines != 1000 {
		t.Fatalf("tail window = %+v, want 990..1000 without more", tail)
	}
	if got := strings.Count(tail.Content, "\n"); got != 11 {
		t.Fatalf("tail window emitted %d lines, want 11", got)
	}
}

// TestReadFileRangeExactByteBoundaryWithNewline pins the 1-byte newline accounting:
// a multi-line slice whose entries plus their terminating "\n" bytes land exactly on
// defaultFileRangeMaxBytes must be emitted in full, while a slice that exceeds the cap by
// a single byte must stop BEFORE writing the offending line.
func TestReadFileRangeExactByteBoundaryWithNewline(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "README.md", "# Base\n", 0o644)
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "base")

	// entry(1) = "1: " + 1000 bytes = 1003; + "\n" = 1004.
	// entry(2) = "2: " + 64528 bytes = 64531; + "\n" = 64532.
	// 1004 + 64532 == 65536 == defaultFileRangeMaxBytes (exact boundary).
	const line1Len = 1000
	exactLine2Len := defaultFileRangeMaxBytes - (len("1: ") + line1Len + 1) - len("2: ") - 1
	exactContent := strings.Repeat("a", line1Len) + "\n" + strings.Repeat("b", exactLine2Len) + "\nccc\n"
	writeFile(t, dir, "exact.txt", exactContent, 0o644)

	// One byte more than the budget: line 2 must be dropped entirely, leaving only line 1.
	overContent := strings.Repeat("a", line1Len) + "\n" + strings.Repeat("b", exactLine2Len+1) + "\nccc\n"
	writeFile(t, dir, "over.txt", overContent, 0o644)

	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "byte boundary"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	exact, err := eng.ReadFileRange(st.LineageID, "exact.txt", 0, 0)
	if err != nil {
		t.Fatalf("ReadFileRange(exact) failed: %v", err)
	}
	if len(exact.Content) > defaultFileRangeMaxBytes {
		t.Fatalf("exact boundary content = %d bytes, want <= %d", len(exact.Content), defaultFileRangeMaxBytes)
	}
	if len(exact.Content) != defaultFileRangeMaxBytes {
		t.Fatalf("exact boundary content = %d bytes, want exactly %d", len(exact.Content), defaultFileRangeMaxBytes)
	}
	if exact.StartLine != 1 || exact.EndLine != 2 || exact.TotalLines != 3 || !exact.HasMore {
		t.Fatalf("exact boundary range = %+v, want lines 1..2 of 3 with more", exact)
	}
	if got := strings.Count(exact.Content, "\n"); got != 2 {
		t.Fatalf("exact boundary emitted %d newline-terminated lines, want 2", got)
	}
	if !strings.HasSuffix(exact.Content, "\n") {
		t.Fatal("exact boundary content must end with a complete newline-terminated line")
	}
	if strings.Contains(exact.Content, "3: ccc") {
		t.Fatal("exact boundary content leaked the first over-budget line")
	}

	// The page continues cleanly from the next line.
	next, err := eng.ReadFileRange(st.LineageID, "exact.txt", 3, 0)
	if err != nil {
		t.Fatalf("ReadFileRange(exact tail) failed: %v", err)
	}
	if next.Content != "3: ccc\n" || next.EndLine != 3 || next.HasMore {
		t.Fatalf("exact tail range = %+v, want line 3 without more", next)
	}

	over, err := eng.ReadFileRange(st.LineageID, "over.txt", 0, 0)
	if err != nil {
		t.Fatalf("ReadFileRange(over) failed: %v", err)
	}
	if len(over.Content) > defaultFileRangeMaxBytes {
		t.Fatalf("over-budget content = %d bytes, want <= %d", len(over.Content), defaultFileRangeMaxBytes)
	}
	if len(over.Content) != len("1: ")+line1Len+1 {
		t.Fatalf("over-budget content = %d bytes, want only line 1 (%d bytes)", len(over.Content),
			len("1: ")+line1Len+1)
	}
	if over.StartLine != 1 || over.EndLine != 1 || over.TotalLines != 3 || !over.HasMore {
		t.Fatalf("over-budget range = %+v, want lines 1..1 of 3 with more", over)
	}
	if !strings.HasPrefix(over.Content, "1: aaa") || !strings.HasSuffix(over.Content, "\n") {
		t.Fatalf("over-budget content = %q..., want the complete first line only", over.Content[:min(20, len(over.Content))])
	}
}

// TestReadFileRangeTruncatesOversizedSingleLine verifies a single minified line larger
// than defaultFileRangeMaxBytes can never bypass the byte cap: it is truncated on a UTF-8
// rune boundary, ends with the truncation marker, and reports EndLine == start.
func TestReadFileRangeTruncatesOversizedSingleLine(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "README.md", "# Base\n", 0o644)
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "base")

	// 3-byte runes guarantee the truncation offset lands mid-rune for a "1: " prefix.
	const snowman = "\u2603"
	giant := strings.Repeat(snowman, 30000) // 90_000 bytes on ONE line
	if len(giant) <= defaultFileRangeMaxBytes {
		t.Fatalf("test fixture giant line = %d bytes, want > %d", len(giant), defaultFileRangeMaxBytes)
	}
	writeFile(t, dir, "min.js", giant+"\n", 0o644)

	// A giant line that is not the first requested line: pagination must stop before it,
	// and re-reading from that line must serve the truncated form.
	writeFile(t, dir, "mixed.txt", "head\n"+giant+"\ntail\n", 0o644)

	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "oversized line cap"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	res, err := eng.ReadFileRange(st.LineageID, "min.js", 0, 0)
	if err != nil {
		t.Fatalf("ReadFileRange(min.js) failed: %v", err)
	}
	if len(res.Content) > defaultFileRangeMaxBytes {
		t.Fatalf("truncated content = %d bytes, want <= %d", len(res.Content), defaultFileRangeMaxBytes)
	}
	if !utf8.ValidString(res.Content) {
		t.Fatal("truncated content must stay valid UTF-8 (never split a multi-byte rune)")
	}
	if !strings.HasSuffix(res.Content, fileRangeTruncationMarker) {
		t.Fatalf("truncated content must end with %q, got tail %q", fileRangeTruncationMarker,
			res.Content[max(0, len(res.Content)-32):])
	}
	if res.StartLine != 1 || res.EndLine != 1 || res.TotalLines != 1 {
		t.Fatalf("truncated range = %+v, want line 1..1 of 1", res)
	}
	if res.HasMore {
		t.Fatal("a single-line file must not report HasMore after truncation")
	}
	kept := strings.TrimSuffix(res.Content, fileRangeTruncationMarker)
	if !strings.HasPrefix(kept, "1: "+snowman) {
		t.Fatalf("truncated content must keep the 1-based numbered prefix, got %q", kept[:min(16, len(kept))])
	}
	entry := "1: " + giant
	if !strings.HasPrefix(entry, kept) {
		t.Fatal("truncated content must be a rune-aligned prefix of the numbered line")
	}
	if utf8.RuneCountInString(kept) == 0 || strings.ContainsRune(kept, utf8.RuneError) {
		t.Fatalf("truncated content corrupted a rune: %q", kept[max(0, len(kept)-16):])
	}

	// Pagination before a giant line stops cleanly...
	first, err := eng.ReadFileRange(st.LineageID, "mixed.txt", 0, 0)
	if err != nil {
		t.Fatalf("ReadFileRange(mixed) failed: %v", err)
	}
	if first.Content != "1: head\n" || first.EndLine != 1 || first.TotalLines != 3 || !first.HasMore {
		t.Fatalf("mixed first page = %+v, want line 1 only with more", first)
	}
	if len(first.Content) > defaultFileRangeMaxBytes {
		t.Fatalf("mixed first page = %d bytes, want <= %d", len(first.Content), defaultFileRangeMaxBytes)
	}

	// ...and starting at the giant line truncates it instead of overflowing.
	atGiant, err := eng.ReadFileRange(st.LineageID, "mixed.txt", 2, 3)
	if err != nil {
		t.Fatalf("ReadFileRange(mixed, 2, 3) failed: %v", err)
	}
	if len(atGiant.Content) > defaultFileRangeMaxBytes {
		t.Fatalf("mixed giant content = %d bytes, want <= %d", len(atGiant.Content), defaultFileRangeMaxBytes)
	}
	if !utf8.ValidString(atGiant.Content) {
		t.Fatal("mixed giant content must stay valid UTF-8")
	}
	if !strings.HasSuffix(atGiant.Content, fileRangeTruncationMarker) {
		t.Fatalf("mixed giant content must end with %q", fileRangeTruncationMarker)
	}
	if atGiant.StartLine != 2 || atGiant.EndLine != 2 {
		t.Fatalf("mixed giant range = %+v, want EndLine == start == 2", atGiant)
	}
	if !atGiant.HasMore {
		t.Fatal("mixed giant range must report HasMore=true")
	}
	if strings.Contains(atGiant.Content, "3: tail") {
		t.Fatal("mixed giant range must not emit the following line")
	}
}

func TestReadFileRangeEmptyMissingAndInvalidPaths(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "keep.txt", "original\n", 0o644)
	runGit(t, dir, "add", "keep.txt")
	runGit(t, dir, "commit", "-m", "base")
	writeFile(t, dir, "keep.txt", "changed\n", 0o644)
	writeFile(t, dir, "empty.txt", "", 0o644)
	writeFile(t, dir, ".env", "EMPTY_RANGE_SECRET=range-secret-val\n", 0o644)

	st, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "range edge cases"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(st.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}

	empty, err := eng.ReadFileRange(st.LineageID, "empty.txt", 0, 0)
	if err != nil {
		t.Fatalf("ReadFileRange(empty) failed: %v", err)
	}
	if empty.StartLine != 0 || empty.EndLine != 0 || empty.TotalLines != 0 || empty.HasMore || empty.Content != "" {
		t.Fatalf("empty file range = %+v, want a zero-valued empty range", empty)
	}
	if empty.Path != "empty.txt" || empty.LineageID != st.LineageID {
		t.Fatalf("empty file range identity = %+v", empty)
	}

	// startLine beyond the frozen line count is an error.
	if _, err := eng.ReadFileRange(st.LineageID, "keep.txt", 2, 3); err == nil {
		t.Fatal("expected error for startLine beyond total lines")
	}

	// Missing snapshot entry.
	if _, err := eng.ReadFileRange(st.LineageID, "nope.txt", 0, 0); err == nil {
		t.Fatal("expected error for a path outside the frozen snapshot")
	}

	// Traversal and empty paths are rejected before any snapshot access.
	for _, bad := range []string{"", "   ", ".", "..", "../outside.txt", "docs/../../outside.txt"} {
		if _, err := eng.ReadFileRange(st.LineageID, bad, 0, 0); err == nil {
			t.Fatalf("expected error for invalid path %q", bad)
		}
	}

	// Sensitive paths are redacted regardless of the requested range.
	redacted, err := eng.ReadFileRange(st.LineageID, ".env", 1, 1)
	if err != nil {
		t.Fatalf("ReadFileRange(.env) failed: %v", err)
	}
	if redacted.Content != "[REDACTED SENSITIVE FILE CONTENT]" {
		t.Fatalf(".env range content = %q, want the redaction marker", redacted.Content)
	}
	if strings.Contains(redacted.Content, "range-secret-val") {
		t.Fatal("ReadFileRange leaked a sensitive secret")
	}
	if redacted.Path != ".env" || redacted.LineageID != st.LineageID {
		t.Fatalf(".env range identity = %+v", redacted)
	}
}

func TestTerminalLineageScopeReadsAreReadOnly(t *testing.T) {
	dir := initTempRepo(t)
	eng := NewEngine(dir)

	writeFile(t, dir, "a.txt", "alpha\n", 0o644)
	writeFile(t, dir, "b.txt", "beta\n", 0o644)

	// Declined lineage is terminal.
	declined, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "declined read-only"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(declined.LineageID, "declined"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}
	beforeDeclined, err := eng.Status(declined.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if _, err := eng.Scope(declined.LineageID, 0, 10); err != nil {
		t.Fatalf("Scope on declined lineage must still serve the frozen page: %v", err)
	}
	if _, err := eng.ScopeWithOptions(declined.LineageID, ScopeOptions{Mode: ScopeModeDiff}); err != nil {
		t.Fatalf("ScopeWithOptions on declined lineage failed: %v", err)
	}
	if _, err := eng.ReadFileRange(declined.LineageID, "a.txt", 0, 0); err != nil {
		t.Fatalf("ReadFileRange on declined lineage failed: %v", err)
	}
	afterDeclined, err := eng.Status(declined.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if afterDeclined.ScopeReadCount != beforeDeclined.ScopeReadCount || afterDeclined.ScopeFullyRead != beforeDeclined.ScopeFullyRead || afterDeclined.UpdatedAt != beforeDeclined.UpdatedAt {
		t.Fatalf("declined lineage mutated by scope reads: before=%+v after=%+v", beforeDeclined, afterDeclined)
	}

	// Abandoned lineage is terminal.
	abandoned, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "abandoned read-only"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.Abandon(abandoned.LineageID, "read-only guard"); err != nil {
		t.Fatalf("Abandon failed: %v", err)
	}
	beforeAbandoned, err := eng.Status(abandoned.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if _, err := eng.Scope(abandoned.LineageID, 0, 10); err != nil {
		t.Fatalf("Scope on abandoned lineage failed: %v", err)
	}
	afterAbandoned, err := eng.Status(abandoned.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if afterAbandoned.ScopeReadCount != 0 || afterAbandoned.ScopeFullyRead || afterAbandoned.UpdatedAt != beforeAbandoned.UpdatedAt {
		t.Fatalf("abandoned lineage mutated by scope reads: before=%+v after=%+v", beforeAbandoned, afterAbandoned)
	}

	// Closed lineage is terminal too.
	closed, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "closed read-only"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(closed.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}
	preSubmit, err := eng.Status(closed.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if preSubmit.ScopeReadCount != 0 {
		t.Fatalf("expected no scope reads before close, got %d", preSubmit.ScopeReadCount)
	}
	if _, err := eng.Submit(SubmitRequest{LineageID: closed.LineageID, Lens: "risk"}); err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	if _, err := eng.Ack(closed.LineageID); err != nil {
		t.Fatalf("Ack failed: %v", err)
	}
	beforeClosed, err := eng.Status(closed.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if beforeClosed.Status != StatusClosed {
		t.Fatalf("status = %q, want closed", beforeClosed.Status)
	}
	page, err := eng.Scope(closed.LineageID, 0, 10)
	if err != nil {
		t.Fatalf("Scope on closed lineage failed: %v", err)
	}
	if len(page.Files) != 2 {
		t.Fatalf("closed lineage page files = %d, want 2", len(page.Files))
	}
	afterClosed, err := eng.Status(closed.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if afterClosed.ScopeReadCount != beforeClosed.ScopeReadCount || afterClosed.ScopeFullyRead || afterClosed.UpdatedAt != beforeClosed.UpdatedAt {
		t.Fatalf("closed lineage mutated by scope reads: before=%+v after=%+v", beforeClosed, afterClosed)
	}

	// Non-terminal lineages keep tracking audit state after the guard.
	live, err := eng.Start(StartRequest{Lenses: []string{"risk"}, LensesReason: "live read tracking"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if _, err := eng.AnswerConsent(live.LineageID, "granted"); err != nil {
		t.Fatalf("AnswerConsent failed: %v", err)
	}
	if _, err := eng.ScopeWithOptions(live.LineageID, ScopeOptions{Mode: ScopeModeDiff}); err != nil {
		t.Fatalf("diff Scope on live lineage failed: %v", err)
	}
	liveStatus, err := eng.Status(live.LineageID)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if liveStatus.ScopeReadCount != 1 || !liveStatus.ScopeFullyRead {
		t.Fatalf("live audit = count %d fully %v, want 1/true", liveStatus.ScopeReadCount, liveStatus.ScopeFullyRead)
	}
}
