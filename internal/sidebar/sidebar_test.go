package sidebar

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Nathanael-Huaman/odd-agy/internal/statusline"
)

func TestIsValidUUIDAndTranscriptSecurity(t *testing.T) {
	valid := []string{
		"11111111-2222-3333-4444-555555555555",
		"A1B2C3D4-E5F6-7890-ABCD-EF1234567890",
		"00000000-0000-0000-0000-000000000000",
	}
	for _, id := range valid {
		if !IsValidUUID(id) {
			t.Errorf("IsValidUUID(%q) = false, want true", id)
		}
		if p, ok := TranscriptPath("/tmp/home", id); !ok || !strings.HasSuffix(p, filepath.Join("brain", id, ".system_generated", "logs", "transcript.jsonl")) {
			t.Errorf("TranscriptPath(%q) = (%q, %v)", id, p, ok)
		}
	}

	invalid := []string{
		"",
		"not-a-uuid",
		"../11111111-2222-3333-4444-555555555555",
		"11111111-2222-3333-4444-55555555555g",
		"11111111-2222-3333-4444-55555555555",
		"11111111-2222-3333-4444-5555555555555",
		"11111111-2222-3333-4444-555555555555/../../etc/passwd",
		" 11111111-2222-3333-4444-555555555555 ",
	}
	for _, id := range invalid {
		if IsValidUUID(id) {
			t.Errorf("IsValidUUID(%q) = true, want false", id)
		}
		if p, ok := TranscriptPath("/tmp/home", id); ok || p != "" {
			t.Errorf("TranscriptPath(%q) = (%q, %v), want empty/false", id, p, ok)
		}
	}

	t.Run("rejects_symlinks_along_transcript_path", func(t *testing.T) {
		home := t.TempDir()
		uuid := "11111111-2222-3333-4444-555555555555"
		logsDir := filepath.Join(home, ".gemini", "antigravity-cli", "brain", uuid, ".system_generated", "logs")
		if err := os.MkdirAll(logsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "real.jsonl")
		if err := os.WriteFile(target, []byte(`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_tokens":1000}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(logsDir, "transcript.jsonl")
		if err := os.Symlink(target, linkPath); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}

		cache := &TranscriptCache{}
		st, ok := ReadTranscriptStats(home, uuid, cache)
		if ok || st.Turns != 0 {
			t.Fatalf("expected symlinked transcript.jsonl to be rejected, got (%+v, %v)", st, ok)
		}

		// Also test symlinked parent directory (.system_generated).
		home2 := t.TempDir()
		brainUUID := filepath.Join(home2, ".gemini", "antigravity-cli", "brain", uuid)
		if err := os.MkdirAll(brainUUID, 0o755); err != nil {
			t.Fatal(err)
		}
		realSys := filepath.Join(t.TempDir(), "sys")
		if err := os.MkdirAll(filepath.Join(realSys, "logs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realSys, "logs", "transcript.jsonl"), []byte(`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_tokens":1000}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realSys, filepath.Join(brainUUID, ".system_generated")); err == nil {
			if st2, ok2 := ReadTranscriptStats(home2, uuid, nil); ok2 || st2.Turns != 0 {
				t.Fatalf("expected symlinked parent dir to be rejected, got (%+v, %v)", st2, ok2)
			}
		}
	})
}

func TestTranscriptCacheIncrementalTruncationAndPerModelPricing(t *testing.T) {
	home := t.TempDir()
	uuid := "11111111-2222-3333-4444-555555555555"
	tPath, ok := TranscriptPath(home, uuid)
	if !ok {
		t.Fatal("expected valid TranscriptPath")
	}
	if err := os.MkdirAll(filepath.Dir(tPath), 0o755); err != nil {
		t.Fatal(err)
	}

	initialLines := strings.Join([]string{
		`{"type":"USER_MESSAGE","text":"hello"}`,
		`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":1000000,"cache_read_tokens":2000000,"output_tokens":100000,"tool_calls":[{},{"name":"b"}]}`,
		`{"type":"PLANNER_RESPONSE","model":"claude-opus-5-5-high","input_tokens":500000,"cache_read_tokens":1000000,"output_tokens":50000,"tool_calls":[{}]}`,
		"",
	}, "\n")
	if err := os.WriteFile(tPath, []byte(initialLines), 0o600); err != nil {
		t.Fatal(err)
	}

	cache := &TranscriptCache{}
	stats := buildTranscriptStatsSection(home, uuid, cache)

	if stats.Turns != 2 {
		t.Fatalf("Turns = %d, want 2", stats.Turns)
	}
	if stats.ToolCalls != 3 {
		t.Fatalf("ToolCalls = %d, want 3", stats.ToolCalls)
	}
	if stats.NewInputTokens != 1_500_000 || stats.CacheReadTokens != 3_000_000 || stats.OutputTokens != 150_000 {
		t.Fatalf("tokens = (%d, %d, %d), want (1500000, 3000000, 150000)",
			stats.NewInputTokens, stats.CacheReadTokens, stats.OutputTokens)
	}
	wantHitPct := 3_000_000.0 / 4_500_000.0 * 100.0
	if math.Abs(stats.CacheHitPct-wantHitPct) > 0.01 {
		t.Fatalf("CacheHitPct = %v, want ~%v", stats.CacheHitPct, wantHitPct)
	}
	// gemini-4-neon: 1M*3.00 + 2M*0.15 + 0.1M*15.00 = 3.00 + 0.30 + 1.50 = 4.80
	// claude-opus-5-5: 0.5M*4.00 + 1M*0.20 + 0.05M*20.00 = 2.00 + 0.20 + 1.00 = 3.20
	// total = 8.00
	if math.Abs(stats.TotalCostUSD-8.00) > 0.0001 {
		t.Fatalf("TotalCostUSD = %v, want 8.00", stats.TotalCostUSD)
	}
	if !stats.CostEstimated {
		t.Fatal("expected CostEstimated = true")
	}
	if len(stats.Models) != 2 {
		t.Fatalf("len(Models) = %d, want 2", len(stats.Models))
	}
	if stats.Models[0].MatchedKey != "gemini-4-neon" || math.Abs(stats.Models[0].CostUSD-4.80) > 0.0001 {
		t.Fatalf("Models[0] = %+v, want gemini-4-neon ($4.80)", stats.Models[0])
	}
	if stats.Models[1].MatchedKey != "claude-opus-5-5" || math.Abs(stats.Models[1].CostUSD-3.20) > 0.0001 {
		t.Fatalf("Models[1] = %+v, want claude-opus-5-5 ($3.20)", stats.Models[1])
	}

	prevOffset := cache.Offset
	if prevOffset <= 0 {
		t.Fatalf("expected positive cache.Offset, got %d", prevOffset)
	}

	// Append 1 more turn without modifying earlier lines.
	f, err := os.OpenFile(tPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"type":"PLANNER_RESPONSE","model":"claude-opus-5-5-high","input_tokens":500000,"cache_read_tokens":0,"output_tokens":50000,"tool_calls":[{},{},{}]}` + "\n")
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}

	stats2 := buildTranscriptStatsSection(home, uuid, cache)
	if stats2.Turns != 3 || stats2.ToolCalls != 6 {
		t.Fatalf("after append: Turns=%d ToolCalls=%d, want 3, 6", stats2.Turns, stats2.ToolCalls)
	}
	if cache.Offset <= prevOffset {
		t.Fatalf("expected cache.Offset to advance (%d -> %d)", prevOffset, cache.Offset)
	}
	// claude-opus-5-5 added 0.5M*4 + 0.05M*20 = 3.00 -> total 6.20, overtaking gemini-4-neon ($4.80)!
	if math.Abs(stats2.TotalCostUSD-11.00) > 0.0001 {
		t.Fatalf("after append TotalCostUSD = %v, want 11.00", stats2.TotalCostUSD)
	}
	if stats2.Models[0].MatchedKey != "claude-opus-5-5" || stats2.Models[0].Turns != 2 {
		t.Fatalf("expected claude-opus-5-5 sorted first after append, got %+v", stats2.Models[0])
	}

	// Re-reading without changes returns identical cached result.
	statsSame := buildTranscriptStatsSection(home, uuid, cache)
	if statsSame.Turns != 3 || math.Abs(statsSame.TotalCostUSD-11.00) > 0.0001 {
		t.Fatalf("cached reread mismatch: %+v", statsSame)
	}

	// Truncation resets cache cleanly.
	shortContent := `{"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_tokens":1000000,"cache_read_tokens":0,"output_tokens":0,"tool_calls":[]}` + "\n"
	if err := os.WriteFile(tPath, []byte(shortContent), 0o600); err != nil {
		t.Fatal(err)
	}
	statsTrunc := buildTranscriptStatsSection(home, uuid, cache)
	if statsTrunc.Turns != 1 || statsTrunc.ToolCalls != 0 || math.Abs(statsTrunc.TotalCostUSD-3.00) > 0.0001 {
		t.Fatalf("after truncation = %+v, want Turns=1 ToolCalls=0 Cost=3.00", statsTrunc)
	}
}

func TestTranscriptCacheRateFallbackToInputPer1M(t *testing.T) {
	home := t.TempDir()
	pPath := statusline.PricesFilePath(home)
	if err := os.MkdirAll(filepath.Dir(pPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Custom model with CacheReadPer1M == 0 -> must use InputPer1M for cacheRead!
	pf := statusline.PricesFile{
		SchemaVersion: 1,
		Prices: map[string]statusline.ModelTariff{
			"no-cache-discount": {InputPer1M: 2.0, OutputPer1M: 8.0, CacheReadPer1M: 0},
		},
	}
	b, _ := json.Marshal(pf)
	if err := os.WriteFile(pPath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	uuid := "22222222-3333-4444-5555-666666666666"
	tPath, _ := TranscriptPath(home, uuid)
	_ = os.MkdirAll(filepath.Dir(tPath), 0o755)
	line := `{"type":"PLANNER_RESPONSE","model":"no-cache-discount","input_tokens":500000,"cache_read_tokens":500000,"output_tokens":250000}` + "\n"
	if err := os.WriteFile(tPath, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	stats := buildTranscriptStatsSection(home, uuid, &TranscriptCache{})
	// (0.5M * 2) + (0.5M * 2) + (0.25M * 8) = 1 + 1 + 2 = 4.00
	if math.Abs(stats.TotalCostUSD-4.00) > 0.0001 {
		t.Fatalf("TotalCostUSD = %v, want 4.00", stats.TotalCostUSD)
	}
}

func TestCollectFullODDGitWorkspace(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	runGit("checkout", "-b", "feat/live-sidebar")

	// Setup ODD workspace configs before baseline commit so only our test edits show in git status.
	oddDir := filepath.Join(repo, ".agents", "odd")
	if err := os.MkdirAll(oddDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oddDir, "config.json"), []byte(`{"schemaVersion":1,"delegationMode":"full-delegation","rddEnabled":true,"installMode":"local","binaryCommand":"odd-agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	profs := map[string]any{
		"schemaVersion": 1,
		"activeProfile": "deepseek-hybrid",
		"providers": map[string]any{
			"deepseek": map[string]any{
				"baseUrl":       "https://api.deepseek.com/v1",
				"apiKeyEnv":     "DEEPSEEK_API_KEY",
				"compatibility": "deepseek-thinking",
				"defaultModel":  "deepseek-v4-pro",
			},
		},
		"profiles": map[string]any{
			"deepseek-hybrid": map[string]any{
				"roles": map[string]any{
					"verify": map[string]any{
						"runtime":  "external-mcp",
						"provider": "deepseek",
						"model":    "deepseek-v4-pro",
					},
				},
			},
		},
	}
	profsBytes, _ := json.Marshal(profs)
	if err := os.WriteFile(filepath.Join(oddDir, "profiles.json"), profsBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agents", "mcp_config.json"), []byte(`{"mcpServers":{"odd-agy":{"command":"odd-agy","args":["mcp"]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(repo, ".engram"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".engram", "config.json"), []byte(`{"project_name":"odd-side"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	trackedPath := filepath.Join(repo, "main.go")
	if err := os.WriteFile(trackedPath, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")

	// Modify tracked file (+3/-1 lines) and add untracked file.
	if err := os.WriteFile(trackedPath, []byte("package main\n\nfunc main() {\n\tprintln(1)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new_file.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fake engram on PATH + fake API key env (never leaked!).
	binDir := t.TempDir()
	fakeEngram := filepath.Join(binDir, "engram")
	if err := os.WriteFile(fakeEngram, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const secretAPIKey = "sk-super-secret-value-never-leak"
	t.Setenv("DEEPSEEK_API_KEY", secretAPIKey)

	// Home dir with secrets.json (must never be read!) and transcript.jsonl.
	home := t.TempDir()
	agDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const secretsJSONVal = "sk-secrets-json-must-never-appear"
	_ = os.WriteFile(filepath.Join(agDir, "secrets.json"), []byte(`{"DEEPSEEK_API_KEY":"`+secretsJSONVal+`"}`), 0o600)

	sessionUUID := "11111111-2222-3333-4444-555555555555"
	tPath, _ := TranscriptPath(home, sessionUUID)
	_ = os.MkdirAll(filepath.Dir(tPath), 0o755)
	_ = os.WriteFile(tPath, []byte(`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_tokens":100000,"cache_read_tokens":900000,"output_tokens":10000,"tool_calls":[{},{}]}`+"\n"), 0o600)

	gitDir := filepath.Join(repo, ".git")

	// Live session with ANSI injection attempt in agent_state & subagents.
	usedPct := 37.5
	statusline.WriteLiveSessionBestEffort(statusline.Payload{
		ConversationID: sessionUUID,
		AgentState:     "working\x1b[31m",
		Model:          &statusline.ModelInfo{ID: "gemini-4-neon", DisplayName: "Gemini 4 Neon"},
		Subagents: []statusline.SubagentInfo{
			{Name: "sub-1", Role: "explore\x07", Model: "gemini-3.8-flash", Status: "running"},
		},
		ContextWindow: &statusline.ContextWindowInfo{UsedPercentage: &usedPct},
	}, gitDir, repo)

	// Todos in <gitDir>/odd-agy/todo.json.
	todoBytes, _ := json.Marshal(map[string]any{
		"tasks": []map[string]any{
			{"id": 1, "title": "Spike", "status": "done"},
			{"id": 2, "title": "Build \x1b[31msidebar\x1b[0m", "status": "in_progress"},
			{"id": 3, "title": "Blocked item", "status": "blocked"},
			{"id": 4, "title": "Old", "status": "dropped"},
		},
	})
	if err := os.WriteFile(filepath.Join(gitDir, "odd-agy", "todo.json"), todoBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// RDD lineage in <gitDir>/odd-agy/rdd/lineages/.
	linDir := filepath.Join(gitDir, "odd-agy", "rdd", "lineages")
	if err := os.MkdirAll(linDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linBytes, _ := json.Marshal(map[string]any{
		"lineageId":  "lin-1",
		"status":     "approved_pending_ack",
		"authority":  "approved",
		"revision":   2,
		"blockers":   []any{},
		"advisories": []any{map[string]any{"id": "A1"}, map[string]any{"id": "A2"}},
		"updatedAt":  time.Now().UTC().Format(time.RFC3339),
	})
	if err := os.WriteFile(filepath.Join(linDir, "lin-1.json"), linBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// External tasks: 2 running (even >6h old!), 13 recent completed (cap 12), 1 stale completed (>6h).
	tasksDir := filepath.Join(gitDir, "odd-agy", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	writeExtTask := func(id, role, status string, age time.Duration) {
		b, _ := json.Marshal(map[string]any{
			"taskId":    id,
			"role":      role,
			"provider":  "deepseek",
			"model":     "deepseek-v4-pro",
			"turns":     4,
			"status":    status,
			"updatedAt": now.Add(-age).Format(time.RFC3339),
		})
		if err := os.WriteFile(filepath.Join(tasksDir, id+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeExtTask("run-1", "verify\x1b[31m", "running", 7*time.Hour)
	writeExtTask("run-2", "review-risk", "running", 2*time.Minute)
	for i := 1; i <= 13; i++ {
		writeExtTask(fmt.Sprintf("done-%02d", i), "review-resilience", "completed", time.Duration(i)*time.Minute)
	}
	writeExtTask("old-1", "verify", "completed", 7*time.Hour)

	cache := &TranscriptCache{}
	snap := Collect(repo, CollectOptions{
		HomeDir:         home,
		IncludeGitDiff:  true,
		TranscriptCache: cache,
	})

	if !snap.IsODDWorkspace || snap.DelegationMode != "full-delegation" || !snap.RDDEnabled || snap.ActiveProfile != "deepseek-hybrid" {
		t.Fatalf("workspace metadata = %+v", snap)
	}
	if snap.Branch != "feat/live-sidebar" {
		t.Fatalf("Branch = %q, want feat/live-sidebar", snap.Branch)
	}
	if snap.Agents.State != "working" || snap.Agents.Model != "Gemini 4 Neon" {
		t.Fatalf("Agents = %+v, want State=working Model='Gemini 4 Neon'", snap.Agents)
	}
	if len(snap.Agents.Native) != 1 || snap.Agents.Native[0].Role != "explore" {
		t.Fatalf("Agents.Native = %+v", snap.Agents.Native)
	}
	// 2 running + 12 most recent completed = 14 external tasks.
	if len(snap.Agents.External) != 14 {
		t.Fatalf("len(Agents.External) = %d, want 14: %+v", len(snap.Agents.External), snap.Agents.External)
	}
	var sawOldRunning bool
	for _, ext := range snap.Agents.External {
		if ext.TaskID == "done-13" || ext.TaskID == "old-1" {
			t.Fatalf("unexpected task %q in External list", ext.TaskID)
		}
		if ext.TaskID == "run-1" {
			sawOldRunning = true
		}
		if strings.ContainsRune(ext.Role, '\x1b') {
			t.Fatalf("unsanitized Role in External task: %q", ext.Role)
		}
	}
	if !sawOldRunning {
		t.Fatal("expected running task >6h old (run-1) to remain included")
	}

	if snap.Changes.Clean {
		t.Fatal("expected Changes.Clean = false")
	}
	if snap.Changes.TotalFiles != 2 {
		t.Fatalf("Changes.TotalFiles = %d, want 2 (%+v)", snap.Changes.TotalFiles, snap.Changes.Files)
	}
	if snap.Changes.TotalAdded != 3 || snap.Changes.TotalDeleted != 1 {
		t.Fatalf("Changes totals = +%d/-%d, want +3/-1", snap.Changes.TotalAdded, snap.Changes.TotalDeleted)
	}

	if snap.Tasks.Done != 1 || snap.Tasks.Total != 3 || snap.Tasks.Blocked != 1 || snap.Tasks.ActiveTitle != "Build sidebar" {
		t.Fatalf("Tasks = %+v", snap.Tasks)
	}
	wantItems := []TaskEntry{
		{ID: 1, Title: "Spike", Status: "done"},
		{ID: 2, Title: "Build sidebar", Status: "in_progress"},
		{ID: 3, Title: "Blocked item", Status: "blocked"},
	}
	if len(snap.Tasks.Items) != len(wantItems) {
		t.Fatalf("len(Tasks.Items) = %d, want %d: %+v", len(snap.Tasks.Items), len(wantItems), snap.Tasks.Items)
	}
	for i, want := range wantItems {
		if snap.Tasks.Items[i] != want {
			t.Fatalf("Tasks.Items[%d] = %+v, want %+v", i, snap.Tasks.Items[i], want)
		}
	}
	for _, it := range snap.Tasks.Items {
		if it.Status == "dropped" {
			t.Fatalf("Tasks.Items must exclude dropped tasks: %+v", it)
		}
		if strings.ContainsRune(it.Title, '\x1b') {
			t.Fatalf("Tasks.Items leaked unsanitized title: %q", it.Title)
		}
	}
	if snap.Tasks.RDDStatus != "approved_pending_ack" || snap.Tasks.RDDAuthority != "approved" ||
		snap.Tasks.RDDRevision != 2 || snap.Tasks.RDDAdvisories != 2 || snap.Tasks.RDDLabel != "RDD ! ack" {
		t.Fatalf("RDD fields = %+v", snap.Tasks)
	}

	if snap.Stats.SessionID != sessionUUID || snap.Stats.Turns != 1 || snap.Stats.ToolCalls != 2 {
		t.Fatalf("Stats = %+v", snap.Stats)
	}
	if snap.Stats.ContextUsedPct == nil || *snap.Stats.ContextUsedPct != 37.5 {
		t.Fatalf("ContextUsedPct = %v, want 37.5", snap.Stats.ContextUsedPct)
	}
	if math.Abs(snap.Stats.CacheHitPct-90.0) > 0.01 {
		t.Fatalf("CacheHitPct = %v, want 90.0", snap.Stats.CacheHitPct)
	}

	// Integrations: engram + odd-agy MCP + deepseek.
	byName := map[string]IntegrationStatus{}
	for _, it := range snap.Integrations.Items {
		byName[it.Name] = it
	}
	if it, ok := byName["engram"]; !ok || !it.Ready || !strings.Contains(it.Detail, "odd-side") {
		t.Fatalf("engram integration = (%+v, %v)", it, ok)
	}
	if it, ok := byName["odd-agy MCP"]; !ok || !it.Ready {
		t.Fatalf("odd-agy MCP integration = (%+v, %v)", it, ok)
	}
	if it, ok := byName["deepseek"]; !ok || !it.Ready {
		t.Fatalf("deepseek integration = (%+v, %v)", it, ok)
	}

	// Ensure zero secrets anywhere in serialized Snapshot!
	snapJSON, _ := json.Marshal(snap)
	for _, leak := range []string{secretAPIKey, secretsJSONVal} {
		if strings.Contains(string(snapJSON), leak) {
			t.Fatalf("Snapshot leaked secret %q: %s", leak, string(snapJSON))
		}
	}

	// Verify IncludeGitDiff=false skips git diff cleanly.
	snapNoDiff := Collect(repo, CollectOptions{
		HomeDir:        home,
		IncludeGitDiff: false,
	})
	if snapNoDiff.Changes.TotalFiles != 0 || len(snapNoDiff.Changes.Files) != 0 {
		t.Fatalf("expected skipped Changes when IncludeGitDiff=false, got %+v", snapNoDiff.Changes)
	}
}

func TestCollectCapsChangedFilesAt25(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "base.txt")
	runGit("commit", "-m", "init")

	for i := 0; i < 30; i++ {
		if err := os.WriteFile(filepath.Join(repo, fmt.Sprintf("file-%02d.txt", i)), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	snap := Collect(repo, CollectOptions{HomeDir: t.TempDir(), IncludeGitDiff: true})
	if snap.Changes.TotalFiles != 30 {
		t.Fatalf("TotalFiles = %d, want 30", snap.Changes.TotalFiles)
	}
	if len(snap.Changes.Files) != 25 {
		t.Fatalf("len(Files) = %d, want 25", len(snap.Changes.Files))
	}
}

func TestCollectDegradesGracefullyAndLiveFallbackStats(t *testing.T) {
	t.Run("non_existent_and_non_git_dirs", func(t *testing.T) {
		snapMissing := Collect(filepath.Join(t.TempDir(), "missing"), CollectOptions{HomeDir: t.TempDir(), IncludeGitDiff: true})
		if snapMissing.IsODDWorkspace || snapMissing.Agents.State != "idle" {
			t.Fatalf("unexpected missing workspace snap: %+v", snapMissing)
		}

		plain := t.TempDir()
		snapPlain := Collect(plain, CollectOptions{HomeDir: t.TempDir(), IncludeGitDiff: true})
		if snapPlain.IsODDWorkspace || !snapPlain.Changes.Clean || snapPlain.Agents.State != "idle" {
			t.Fatalf("unexpected plain workspace snap: %+v", snapPlain)
		}
	})

	t.Run("corrupt_files_and_brand_new_session_fallback", func(t *testing.T) {
		oddRoot := t.TempDir()
		oddDir := filepath.Join(oddRoot, ".agents", "odd")
		stateDir := filepath.Join(oddDir, ".state")
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(oddDir, "config.json"), []byte("{bad"), 0o644)
		_ = os.WriteFile(filepath.Join(oddDir, "profiles.json"), []byte("{bad"), 0o644)
		_ = os.WriteFile(filepath.Join(oddRoot, ".agents", "mcp_config.json"), []byte("{bad"), 0o644)
		_ = os.MkdirAll(filepath.Join(oddRoot, ".engram"), 0o755)
		_ = os.WriteFile(filepath.Join(oddRoot, ".engram", "config.json"), []byte("{bad"), 0o644)
		_ = os.WriteFile(filepath.Join(stateDir, "todo.json"), []byte("{bad"), 0o644)
		_ = os.MkdirAll(filepath.Join(stateDir, "tasks"), 0o755)
		_ = os.WriteFile(filepath.Join(stateDir, "tasks", "bad.json"), []byte("{bad"), 0o644)

		// Valid live-session.json without transcript.jsonl -> falls back to EstimateCostUSD.
		usedPct := 10.0
		liveBytes, _ := json.Marshal(statusline.LiveSessionState{
			ConversationID: "33333333-4444-5555-6666-777777777777",
			Model:          &statusline.ModelInfo{ID: "gemini-4-neon", DisplayName: "Gemini 4 Neon (High)"},
			AgentState:     "working",
			ContextWindow: &statusline.ContextWindowInfo{
				TotalInputTokens:  1_000_000,
				TotalOutputTokens: 100_000,
				ContextWindowSize: 200_000,
				UsedPercentage:    &usedPct,
			},
			UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		})
		if err := os.WriteFile(filepath.Join(stateDir, "live-session.json"), liveBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		snap := Collect(oddRoot, CollectOptions{HomeDir: t.TempDir(), IncludeGitDiff: true})
		if !snap.IsODDWorkspace {
			t.Fatal("expected IsODDWorkspace = true when .agents/odd/config.json exists")
		}
		if snap.Agents.State != "working" {
			t.Fatalf("Agents.State = %q, want working", snap.Agents.State)
		}
		// gemini-4-neon: 1M * 3.00 + 0.1M * 15.00 = 4.50
		if !snap.Stats.CostEstimated || math.Abs(snap.Stats.TotalCostUSD-4.50) > 0.001 {
			t.Fatalf("fallback Stats cost = (%v, est=%v), want (4.50, true)", snap.Stats.TotalCostUSD, snap.Stats.CostEstimated)
		}
	})
}

func TestCollectGitFailureSetsErrorAndBoundedGitFlags(t *testing.T) {
	t.Run("cappedBuffer_bounds_storage_without_error", func(t *testing.T) {
		cb := &cappedBuffer{limit: 10}
		n, err := cb.Write([]byte("0123456789abcdef"))
		if err != nil || n != 16 {
			t.Fatalf("Write = (%d, %v), want (16, nil)", n, err)
		}
		n2, err2 := cb.Write([]byte("xyz"))
		if err2 != nil || n2 != 3 {
			t.Fatalf("second Write = (%d, %v), want (3, nil)", n2, err2)
		}
		if got := cb.buf.String(); got != "0123456789" {
			t.Fatalf("cappedBuffer content = %q, want %q", got, "0123456789")
		}
	})

	t.Run("git_status_failure_reports_error", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git binary not available")
		}
		// Non-git directory passed directly to collectGitChanges fails git status.
		ch := collectGitChanges(t.TempDir())
		if ch.Clean {
			t.Fatalf("expected Clean=false on git status failure, got %+v", ch)
		}
		if ch.Error != "git status unavailable" {
			t.Fatalf("Error = %q, want %q", ch.Error, "git status unavailable")
		}
	})

	t.Run("runBoundedGit_passes_no_optional_locks_and_env_and_handles_timeout", func(t *testing.T) {
		binDir := t.TempDir()
		logFile := filepath.Join(t.TempDir(), "git-call.log")
		fakeGit := filepath.Join(binDir, "git")
		script := fmt.Sprintf("#!/bin/sh\nprintf 'ENV=%%s\\nARGS=%%s\\n' \"$GIT_OPTIONAL_LOCKS\" \"$*\" > %q\nexit 0\n", logFile)
		if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		repo := t.TempDir()
		ch := collectGitChanges(repo)
		if !ch.Clean || ch.Error != "" {
			t.Fatalf("unexpected ChangesSection: %+v", ch)
		}
		loggedBytes, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		logged := string(loggedBytes)
		if !strings.Contains(logged, "ENV=0\n") {
			t.Fatalf("expected GIT_OPTIONAL_LOCKS=0 in git env, got:\n%s", logged)
		}
		if !strings.Contains(logged, "ARGS=--no-optional-locks -C "+repo+" status --porcelain=v1 -z") {
			t.Fatalf("expected --no-optional-locks before -C in git args, got:\n%s", logged)
		}

		// Simulate timed-out git binary.
		slowScript := "#!/bin/sh\nsleep 2\nexit 0\n"
		if err := os.WriteFile(fakeGit, []byte(slowScript), 0o755); err != nil {
			t.Fatal(err)
		}
		origTimeout := gitCommandTimeout
		gitCommandTimeout = 30 * time.Millisecond
		defer func() { gitCommandTimeout = origTimeout }()

		chTimeout := collectGitChanges(repo)
		if chTimeout.Clean || chTimeout.Error != "git status timed out" {
			t.Fatalf("timeout ChangesSection = %+v, want Clean=false Error='git status timed out'", chTimeout)
		}
	})
}

func TestTranscriptStatsBoundedLineSkipAndResume(t *testing.T) {
	t.Run("skips_oversized_line_and_parses_subsequent_lines", func(t *testing.T) {
		origLineLimit := maxTranscriptLineBytes
		maxTranscriptLineBytes = 256
		defer func() { maxTranscriptLineBytes = origLineLimit }()

		home := t.TempDir()
		uuid := "11111111-2222-3333-4444-555555555555"
		tPath, _ := TranscriptPath(home, uuid)
		_ = os.MkdirAll(filepath.Dir(tPath), 0o755)

		giant := `{"type":"USER_MESSAGE","text":"` + strings.Repeat("A", 1024) + `"}`
		content := strings.Join([]string{
			`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_tokens":100,"output_tokens":10}`,
			giant,
			`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_tokens":200,"output_tokens":20}`,
			"",
		}, "\n")
		if err := os.WriteFile(tPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		cache := &TranscriptCache{}
		st, ok := ReadTranscriptStats(home, uuid, cache)
		if !ok || st.Turns != 2 || st.NewInput != 300 || st.Output != 30 {
			t.Fatalf("ReadTranscriptStats = (%+v, %v), want Turns=2 NewInput=300 Output=30", st, ok)
		}
		if cache.skipUntilNewline {
			t.Fatal("expected skipUntilNewline=false after terminated oversized line")
		}
	})

	t.Run("resumes_skipping_across_budget_exhaustion_and_eof_append", func(t *testing.T) {
		origLineLimit := maxTranscriptLineBytes
		origScanLimit := maxTranscriptScanPerCall
		maxTranscriptLineBytes = 256
		maxTranscriptScanPerCall = 1024
		defer func() {
			maxTranscriptLineBytes = origLineLimit
			maxTranscriptScanPerCall = origScanLimit
		}()

		home := t.TempDir()
		uuid := "22222222-3333-4444-5555-666666666666"
		tPath, _ := TranscriptPath(home, uuid)
		_ = os.MkdirAll(filepath.Dir(tPath), 0o755)

		// Giant line without trailing newline yet (simulating in-progress write at EOF).
		line1 := `{"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_tokens":50,"output_tokens":5}` + "\n"
		giantStart := `{"type":"USER_MESSAGE","text":"` + strings.Repeat("B", 2000)
		if err := os.WriteFile(tPath, []byte(line1+giantStart), 0o600); err != nil {
			t.Fatal(err)
		}

		cache := &TranscriptCache{}
		st1, ok1 := ReadTranscriptStats(home, uuid, cache)
		if !ok1 || st1.Turns != 1 || st1.NewInput != 50 {
			t.Fatalf("poll 1 = (%+v, %v), want Turns=1 NewInput=50", st1, ok1)
		}
		if !cache.skipUntilNewline {
			t.Fatal("expected skipUntilNewline=true when giant line hits budget/EOF without newline")
		}

		// Finish reading giantStart if budget paused before EOF.
		for cache.Offset < int64(len(line1)+len(giantStart)) {
			_, _ = ReadTranscriptStats(home, uuid, cache)
		}
		if !cache.skipUntilNewline {
			t.Fatal("expected skipUntilNewline=true while giant line still lacks newline")
		}

		// Append remainder of giant line + newline + valid line 2 + normal partial line 3.
		f, err := os.OpenFile(tPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		giantEnd := strings.Repeat("C", 1500) + "\"}\n"
		line2 := `{"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_tokens":150,"output_tokens":15}` + "\n"
		partial3 := `{"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_to`
		if _, err := f.WriteString(giantEnd + line2 + partial3); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()

		// Poll until giantEnd + line2 are processed (may take >1 poll due to 1024-byte budget).
		var st2 TranscriptStats
		var ok2 bool
		for i := 0; i < 10; i++ {
			st2, ok2 = ReadTranscriptStats(home, uuid, cache)
			if st2.Turns == 2 {
				break
			}
		}
		if !ok2 || st2.Turns != 2 || st2.NewInput != 200 || st2.Output != 20 {
			t.Fatalf("after giant finish + line2 = (%+v, %v), want Turns=2 NewInput=200 Output=20", st2, ok2)
		}
		if cache.skipUntilNewline {
			t.Fatal("expected skipUntilNewline=false on normal partial trailing line")
		}

		// Complete partial3 and verify it parses cleanly.
		f, err = os.OpenFile(tPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(`kens":25,"output_tokens":5}` + "\n"); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()

		st3, ok3 := ReadTranscriptStats(home, uuid, cache)
		if !ok3 || st3.Turns != 3 || st3.NewInput != 225 || st3.Output != 25 {
			t.Fatalf("after completing partial3 = (%+v, %v), want Turns=3 NewInput=225 Output=25", st3, ok3)
		}
	})
}

func TestCollectSessionIsolationAgainstLiveSession(t *testing.T) {
	oddRoot := t.TempDir()
	oddDir := filepath.Join(oddRoot, ".agents", "odd")
	stateDir := filepath.Join(oddDir, ".state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(oddDir, "config.json"), []byte(`{"schemaVersion":1,"delegationMode":"full-delegation","rddEnabled":true}`), 0o644)

	sessionA := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	sessionB := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	sessionC := "cccccccc-cccc-cccc-cccc-cccccccccccc"

	usedPct := 77.0
	liveBytes, _ := json.Marshal(statusline.LiveSessionState{
		ConversationID: sessionA,
		Model:          &statusline.ModelInfo{ID: "gemini-4-neon", DisplayName: "Gemini 4 Neon"},
		AgentState:     "working",
		Subagents: []statusline.SubagentInfo{
			{Name: "sub-a", Role: "explore", Model: "flash", Status: "running"},
		},
		ContextWindow: &statusline.ContextWindowInfo{
			TotalInputTokens:  1_000_000,
			TotalOutputTokens: 100_000,
			ContextWindowSize: 200_000,
			UsedPercentage:    &usedPct,
		},
		Cost:      &statusline.CostInfo{TotalUSD: 9.99},
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err := os.WriteFile(filepath.Join(stateDir, "live-session.json"), liveBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	tPathB, _ := TranscriptPath(home, sessionB)
	_ = os.MkdirAll(filepath.Dir(tPathB), 0o755)
	if err := os.WriteFile(tPathB, []byte(`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_tokens":100000,"output_tokens":10000,"tool_calls":[{}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Explicit --session B (with transcript): must NOT inherit sessionA live agents/context/cost.
	snapB := Collect(oddRoot, CollectOptions{
		HomeDir:   home,
		SessionID: sessionB,
	})
	if snapB.Agents.State != "idle" || len(snapB.Agents.Native) != 0 {
		t.Fatalf("sessionB leaked live agents: %+v", snapB.Agents)
	}
	if snapB.Stats.ContextUsedPct != nil {
		t.Fatalf("sessionB leaked live ContextUsedPct: %v", *snapB.Stats.ContextUsedPct)
	}
	if snapB.Stats.SessionID != sessionB || snapB.Stats.Turns != 1 || snapB.Stats.NewInputTokens != 100000 {
		t.Fatalf("sessionB Stats = %+v", snapB.Stats)
	}

	// 2. Explicit --session C (without transcript): must NOT apply sessionA live fallback stats.
	snapC := Collect(oddRoot, CollectOptions{
		HomeDir:   home,
		SessionID: sessionC,
	})
	if snapC.Agents.State != "idle" || len(snapC.Agents.Native) != 0 {
		t.Fatalf("sessionC leaked live agents: %+v", snapC.Agents)
	}
	if snapC.Stats.ContextUsedPct != nil || snapC.Stats.TotalCostUSD != 0 || snapC.Stats.Turns != 0 || snapC.Stats.NewInputTokens != 0 {
		t.Fatalf("sessionC leaked live fallback stats: %+v", snapC.Stats)
	}

	// 3. Explicit --session matching sessionA (case-insensitive): DOES apply live state.
	snapA := Collect(oddRoot, CollectOptions{
		HomeDir:   home,
		SessionID: strings.ToUpper(sessionA),
	})
	if snapA.Agents.State != "working" || len(snapA.Agents.Native) != 1 {
		t.Fatalf("matching sessionA Agents = %+v, want working + 1 subagent", snapA.Agents)
	}
	if snapA.Stats.ContextUsedPct == nil || *snapA.Stats.ContextUsedPct != 77.0 {
		t.Fatalf("matching sessionA ContextUsedPct = %v, want 77.0", snapA.Stats.ContextUsedPct)
	}
	if math.Abs(snapA.Stats.TotalCostUSD-9.99) > 0.001 {
		t.Fatalf("matching sessionA TotalCostUSD = %v, want 9.99", snapA.Stats.TotalCostUSD)
	}
}

func TestCheckExternalProvidersBaseURLEnvLoopback(t *testing.T) {
	t.Run("env_overrides_remote_baseurl_to_loopback_without_leaking_value", func(t *testing.T) {
		oddRoot := t.TempDir()
		oddDir := filepath.Join(oddRoot, ".agents", "odd")
		if err := os.MkdirAll(oddDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(oddDir, "config.json"), []byte(`{"schemaVersion":1,"delegationMode":"organic"}`), 0o644)
		profs := map[string]any{
			"schemaVersion": 1,
			"activeProfile": "local",
			"providers": map[string]any{
				"omniroute": map[string]any{
					"baseUrl":                 "https://remote.example.com/v1",
					"baseUrlEnv":              "TEST_OMNIROUTE_BASE_URL",
					"apiKeyEnv":               "TEST_OMNIROUTE_API_KEY",
					"allowLoopbackWithoutKey": true,
				},
			},
			"profiles": map[string]any{
				"local": map[string]any{
					"roles": map[string]any{
						"verify": map[string]any{
							"runtime":  "external-mcp",
							"provider": "omniroute",
						},
					},
				},
			},
		}
		b, _ := json.Marshal(profs)
		_ = os.WriteFile(filepath.Join(oddDir, "profiles.json"), b, 0o644)

		// Without BaseURLEnv set -> remote URL + unset key -> not ready.
		snapUnset := Collect(oddRoot, CollectOptions{HomeDir: t.TempDir()})
		var foundUnset *IntegrationStatus
		for i := range snapUnset.Integrations.Items {
			if snapUnset.Integrations.Items[i].Name == "omniroute" {
				foundUnset = &snapUnset.Integrations.Items[i]
			}
		}
		if foundUnset == nil || foundUnset.Ready {
			t.Fatalf("expected omniroute not ready when BaseURLEnv unset, got %+v", foundUnset)
		}

		// With BaseURLEnv set to loopback -> ready, and env value never leaks into Snapshot.
		const envURL = "http://127.0.0.1:20128/v1"
		t.Setenv("TEST_OMNIROUTE_BASE_URL", envURL)
		snapSet := Collect(oddRoot, CollectOptions{HomeDir: t.TempDir()})
		var foundSet *IntegrationStatus
		for i := range snapSet.Integrations.Items {
			if snapSet.Integrations.Items[i].Name == "omniroute" {
				foundSet = &snapSet.Integrations.Items[i]
			}
		}
		if foundSet == nil || !foundSet.Ready || foundSet.Detail != "loopback ready" {
			t.Fatalf("expected omniroute loopback ready via BaseURLEnv, got %+v", foundSet)
		}
		snapJSON, _ := json.Marshal(snapSet)
		if strings.Contains(string(snapJSON), envURL) || strings.Contains(string(snapJSON), "20128") {
			t.Fatalf("Snapshot leaked BaseURLEnv value: %s", string(snapJSON))
		}
	})

	t.Run("env_overrides_loopback_baseurl_to_remote_marks_not_ready", func(t *testing.T) {
		oddRoot := t.TempDir()
		oddDir := filepath.Join(oddRoot, ".agents", "odd")
		if err := os.MkdirAll(oddDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(oddDir, "config.json"), []byte(`{"schemaVersion":1,"delegationMode":"organic"}`), 0o644)
		profs := map[string]any{
			"schemaVersion": 1,
			"activeProfile": "local",
			"providers": map[string]any{
				"9router": map[string]any{
					"baseUrl":                 "http://localhost:20128/v1",
					"baseUrlEnv":              "TEST_NINEROUTER_BASE_URL",
					"apiKeyEnv":               "TEST_NINEROUTER_API_KEY",
					"allowLoopbackWithoutKey": true,
				},
			},
			"profiles": map[string]any{
				"local": map[string]any{
					"roles": map[string]any{
						"verify": map[string]any{
							"runtime":  "external-mcp",
							"provider": "9router",
						},
					},
				},
			},
		}
		b, _ := json.Marshal(profs)
		_ = os.WriteFile(filepath.Join(oddDir, "profiles.json"), b, 0o644)

		t.Setenv("TEST_NINEROUTER_BASE_URL", "https://remote.example.com/v1")
		snap := Collect(oddRoot, CollectOptions{HomeDir: t.TempDir()})
		for _, it := range snap.Integrations.Items {
			if it.Name == "9router" {
				if it.Ready {
					t.Fatalf("expected 9router not ready when BaseURLEnv overrides loopback to remote, got %+v", it)
				}
				return
			}
		}
		t.Fatal("missing 9router integration item")
	})
}

// TestCollectLiveSessionFallbackSymmetryAndIntermediateDirSymlinks is the
// regression test for git-anchored live-session reads: when the git-local
// bridge file is absent the ODD-root fallback must still be used, while any
// symlinked intermediate directory must never be followed out of the workspace.
func TestCollectLiveSessionFallbackSymmetryAndIntermediateDirSymlinks(t *testing.T) {
	writeLive := func(t *testing.T, path, state string, usedPct float64) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		usedPctCopy := usedPct
		payload := statusline.LiveSessionState{
			ConversationID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			AgentState:     state,
			UpdatedAt:      time.Now().UTC().Format(time.RFC3339),
			ContextWindow: &statusline.ContextWindowInfo{
				UsedPercentage:    &usedPctCopy,
				ContextWindowSize: 200000,
			},
		}
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("git_local_bridge_missing_falls_back_to_odd_state", func(t *testing.T) {
		repo := t.TempDir()
		// Fake .git directory: no HEAD and no .git/odd-agy/live-session.json.
		if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		oddDir := filepath.Join(repo, ".agents", "odd")
		if err := os.MkdirAll(filepath.Join(oddDir, ".state"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(oddDir, "config.json"), []byte(`{"delegationMode":"full-delegation","rddEnabled":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		writeLive(t, filepath.Join(oddDir, ".state", "live-session.json"), "working", 25.0)

		snap := Collect(repo, CollectOptions{HomeDir: t.TempDir(), IncludeGitDiff: false})
		if !snap.IsODDWorkspace {
			t.Fatalf("expected IsODDWorkspace = true, got snapshot %+v", snap)
		}
		if snap.Agents.State != "working" {
			t.Fatalf("Agents.State = %q, want %q (ODD-state fallback not read)", snap.Agents.State, "working")
		}
		if snap.Stats.ContextUsedPct == nil || math.Abs(*snap.Stats.ContextUsedPct-25.0) > 0.001 {
			t.Fatalf("Stats.ContextUsedPct = %v, want ~25", snap.Stats.ContextUsedPct)
		}
	})

	t.Run("symlinked_intermediate_dirs_are_rejected", func(t *testing.T) {
		outside := t.TempDir()
		// Populate the outside directory trees that must never be read.
		writeLive(t, filepath.Join(outside, "odd", ".state", "live-session.json"), "outside-state", 99.0)
		if err := os.WriteFile(filepath.Join(outside, "odd", "config.json"), []byte(`{"delegationMode":"outside-mode","rddEnabled":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(outside, "engram"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "engram", "config.json"), []byte(`{"project_name":"outside-project"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(outside, "lineages"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "lineages", "lin.json"), []byte(`{"status":"blocked","authority":"user","blockers":[{}]}`), 0o644); err != nil {
			t.Fatal(err)
		}

		repo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, ".git", "odd-agy", "rdd"), 0o755); err != nil {
			t.Fatal(err)
		}
		agentsDir := filepath.Join(repo, ".agents")
		if err := os.MkdirAll(agentsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Symlinked intermediates: .agents/odd, .engram, .git/odd-agy/rdd/lineages.
		if err := os.Symlink(filepath.Join(outside, "odd"), filepath.Join(agentsDir, "odd")); err != nil {
			t.Skipf("symlinks unsupported on this platform: %v", err)
		}
		if err := os.Symlink(filepath.Join(outside, "engram"), filepath.Join(repo, ".engram")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "lineages"), filepath.Join(repo, ".git", "odd-agy", "rdd", "lineages")); err != nil {
			t.Fatal(err)
		}

		snap := Collect(repo, CollectOptions{HomeDir: t.TempDir(), IncludeGitDiff: false})
		if snap.Agents.State == "outside-state" {
			t.Fatal("Collect followed a symlinked intermediate dir to read live-session.json")
		}
		if snap.DelegationMode == "outside-mode" {
			t.Fatal("Collect followed a symlinked intermediate dir to read odd config.json")
		}
		if snap.Tasks.RDDBlockers != 0 || snap.Tasks.RDDStatus != "" {
			t.Fatalf("Collect read RDD lineages through a symlinked dir: %+v", snap.Tasks)
		}
		for _, it := range snap.Integrations.Items {
			if strings.Contains(it.Detail, "outside-project") {
				t.Fatalf("engram integration leaked outside metadata through symlinked .engram: %+v", it)
			}
		}
	})
}

func TestCollectIncludeUsageOptIn(t *testing.T) {
	t.Run("default_and_false_IncludeUsage_never_calls_fetcher", func(t *testing.T) {
		opts := DefaultCollectOptions()
		if opts.IncludeUsage {
			t.Fatal("DefaultCollectOptions().IncludeUsage must be false")
		}

		called := false
		opts.HomeDir = t.TempDir()
		opts.IncludeGitDiff = false
		opts.UsageFetcher = func(ctx context.Context) UsageSection {
			called = true
			return UsageSection{Available: true}
		}

		snap := Collect(t.TempDir(), opts)
		if called {
			t.Fatal("UsageFetcher must not be called when IncludeUsage is false")
		}
		if snap.Usage.Available || snap.Usage.Loading || snap.Usage.Error != "" || len(snap.Usage.Groups) != 0 {
			t.Fatalf("expected zero-valued UsageSection when IncludeUsage=false, got %+v", snap.Usage)
		}
	})

	t.Run("IncludeUsage_true_invokes_UsageFetcher_with_bounded_ctx", func(t *testing.T) {
		var hasDeadline bool
		frac := 0.75
		snap := Collect(t.TempDir(), CollectOptions{
			HomeDir:      t.TempDir(),
			IncludeUsage: true,
			UsageFetcher: func(ctx context.Context) UsageSection {
				_, hasDeadline = ctx.Deadline()
				return UsageSection{
					Available:        true,
					CreditsAvailable: true,
					RemainingCredits: 42,
					Groups: []UsageGroup{
						{
							Name: "Gemini Models",
							Buckets: []UsageBucket{
								{ID: "gemini-5h", Name: "5h", Window: "5h", RemainingFraction: &frac},
							},
						},
					},
				}
			},
		})
		if !hasDeadline {
			t.Fatal("expected Collect to pass a bounded context with deadline to UsageFetcher")
		}
		if !snap.Usage.Available || !snap.Usage.CreditsAvailable || snap.Usage.RemainingCredits != 42 {
			t.Fatalf("unexpected snap.Usage: %+v", snap.Usage)
		}
		if len(snap.Usage.Groups) != 1 || len(snap.Usage.Groups[0].Buckets) != 1 {
			t.Fatalf("unexpected snap.Usage.Groups: %+v", snap.Usage.Groups)
		}
	})

	t.Run("IncludeUsage_true_nil_fetcher_uses_default_and_handles_missing_agy", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		snap := Collect(t.TempDir(), CollectOptions{
			HomeDir:      t.TempDir(),
			IncludeUsage: true,
		})
		if snap.Usage.Available || snap.Usage.Error != "agy CLI not found" {
			t.Fatalf("expected default fetcher missing binary error, got %+v", snap.Usage)
		}
	})
}

func TestCollectExternalTaskMetadataAndRedaction(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("agents_model_display_name_and_id_fallback", func(t *testing.T) {
		oddRoot := t.TempDir()
		stateDir := filepath.Join(oddRoot, ".agents", "odd", ".state")
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(oddRoot, ".agents", "odd", "config.json"), []byte(`{"delegationMode":"organic"}`), 0o644)

		liveDisplay, _ := json.Marshal(statusline.LiveSessionState{
			ConversationID: "44444444-5555-6666-7777-888888888888",
			AgentState:     "working",
			Model:          &statusline.ModelInfo{ID: "gemini-4-neon", DisplayName: "Gemini 4 Neon (High)"},
			UpdatedAt:      now.Format(time.RFC3339),
		})
		if err := os.WriteFile(filepath.Join(stateDir, "live-session.json"), liveDisplay, 0o600); err != nil {
			t.Fatal(err)
		}
		snap1 := Collect(oddRoot, CollectOptions{HomeDir: t.TempDir()})
		if snap1.Agents.Model != "Gemini 4 Neon (High)" {
			t.Fatalf("Agents.Model = %q, want %q", snap1.Agents.Model, "Gemini 4 Neon (High)")
		}

		// Empty DisplayName falls back to Model.ID.
		liveFallback, _ := json.Marshal(statusline.LiveSessionState{
			ConversationID: "44444444-5555-6666-7777-888888888888",
			AgentState:     "idle",
			Model:          &statusline.ModelInfo{ID: "gemini-4-flash"},
			UpdatedAt:      now.Format(time.RFC3339),
		})
		if err := os.WriteFile(filepath.Join(stateDir, "live-session.json"), liveFallback, 0o600); err != nil {
			t.Fatal(err)
		}
		snap2 := Collect(oddRoot, CollectOptions{HomeDir: t.TempDir()})
		if snap2.Agents.Model != "gemini-4-flash" {
			t.Fatalf("Agents.Model fallback = %q, want %q", snap2.Agents.Model, "gemini-4-flash")
		}
	})

	t.Run("external_task_metadata_clamping_clock_skew_and_redaction", func(t *testing.T) {
		oddRoot := t.TempDir()
		tasksDir := filepath.Join(oddRoot, ".agents", "odd", ".state", "tasks")
		if err := os.MkdirAll(tasksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(oddRoot, ".agents", "odd", "config.json"), []byte(`{"delegationMode":"full-delegation"}`), 0o644)

		writeTask := func(name string, body map[string]any) {
			t.Helper()
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tasksDir, name), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		// 1. Completed task with metadata + ANSI & secret in Error.
		created1 := now.Add(-105 * time.Second)
		updated1 := now.Add(-20 * time.Second) // 85s duration
		writeTask("task-done.json", map[string]any{
			"taskId":          "t-done",
			"role":            "refuter",
			"provider":        "codex",
			"model":           "gpt-5.4",
			"turns":           5,
			"status":          "failed",
			"createdAt":       created1.Format(time.RFC3339),
			"updatedAt":       updated1.Format(time.RFC3339),
			"allowedSurfaces": []string{"a.go", "b.go", "c.go"},
			"error":           "err \x1b[31mfailed\x1b[0m: Bearer tok-secret-123 https://user:pw123@example.com/x?api_key=abc&ok=1 sk-ant-secret456\nline2",
			"usage":           map[string]any{"total_tokens": 12345},
		})

		// 2. Clock skew (updatedAt < createdAt -> DurationSec == 0) + negative total_tokens & turns -> clamped to 0.
		created2 := now.Add(-30 * time.Second)
		updated2 := now.Add(-90 * time.Second)
		writeTask("task-skew.json", map[string]any{
			"taskId":    "t-skew",
			"role":      "worker",
			"provider":  "claude",
			"model":     "sonnet-4",
			"turns":     -3,
			"status":    "completed",
			"createdAt": created2.Format(time.RFC3339),
			"updatedAt": updated2.Format(time.RFC3339),
			"usage":     map[string]any{"total_tokens": -500},
		})

		// 3. Running task -> DurationSec stays 0 even when updatedAt > createdAt.
		created3 := now.Add(-50 * time.Second)
		updated3 := now.Add(-10 * time.Second)
		writeTask("task-run.json", map[string]any{
			"taskId":          "t-run",
			"role":            "reviewer",
			"provider":        "codex",
			"model":           "gpt-5.4",
			"turns":           3,
			"status":          "running",
			"createdAt":       created3.Format(time.RFC3339),
			"updatedAt":       updated3.Format(time.RFC3339),
			"allowedSurfaces": []string{"main.go"},
			"usage":           map[string]any{"total_tokens": 4200},
		})

		// 4. Mixed-case "Running" task older than 6h -> still included as running with DurationSec == 0.
		created4 := now.Add(-8 * time.Hour)
		updated4 := now.Add(-7 * time.Hour)
		writeTask("task-run-old.json", map[string]any{
			"taskId":    "t-run-old",
			"role":      "worker",
			"provider":  "codex",
			"model":     "gpt-5.4",
			"turns":     1,
			"status":    "Running",
			"createdAt": created4.Format(time.RFC3339),
			"updatedAt": updated4.Format(time.RFC3339),
		})

		snap := Collect(oddRoot, CollectOptions{HomeDir: t.TempDir()})
		byID := make(map[string]ExternalTaskEntry, len(snap.Agents.External))
		for _, ext := range snap.Agents.External {
			byID[ext.TaskID] = ext
		}

		done, ok := byID["t-done"]
		if !ok {
			t.Fatalf("missing t-done in %+v", snap.Agents.External)
		}
		if !done.CreatedAt.Equal(created1) {
			t.Errorf("t-done CreatedAt = %v, want %v", done.CreatedAt, created1)
		}
		if done.DurationSec != 85 {
			t.Errorf("t-done DurationSec = %d, want 85", done.DurationSec)
		}
		if done.TotalTokens != 12345 {
			t.Errorf("t-done TotalTokens = %d, want 12345", done.TotalTokens)
		}
		if done.SurfaceCount != 3 {
			t.Errorf("t-done SurfaceCount = %d, want 3", done.SurfaceCount)
		}
		for _, leaked := range []string{"\x1b", "tok-secret-123", "pw123", "api_key=abc", "sk-ant-secret456", "\n"} {
			if strings.Contains(done.Error, leaked) {
				t.Errorf("t-done Error leaked %q: %q", leaked, done.Error)
			}
		}
		if !strings.Contains(done.Error, "[redacted]") || !strings.Contains(done.Error, "line2") {
			t.Errorf("t-done Error missing expected redacted content: %q", done.Error)
		}

		skew, ok := byID["t-skew"]
		if !ok {
			t.Fatalf("missing t-skew in %+v", snap.Agents.External)
		}
		if skew.DurationSec != 0 {
			t.Errorf("t-skew DurationSec = %d, want 0 on clock skew", skew.DurationSec)
		}
		if skew.TotalTokens != 0 {
			t.Errorf("t-skew TotalTokens = %d, want 0 (clamped negative)", skew.TotalTokens)
		}
		if skew.Turns != 0 {
			t.Errorf("t-skew Turns = %d, want 0 (clamped negative)", skew.Turns)
		}

		run, ok := byID["t-run"]
		if !ok {
			t.Fatalf("missing t-run in %+v", snap.Agents.External)
		}
		if run.DurationSec != 0 {
			t.Errorf("t-run DurationSec = %d, want 0 while running", run.DurationSec)
		}
		if run.SurfaceCount != 1 || run.TotalTokens != 4200 {
			t.Errorf("t-run metadata = (%d surfaces, %d tok), want (1, 4200)", run.SurfaceCount, run.TotalTokens)
		}

		runOld, ok := byID["t-run-old"]
		if !ok {
			t.Fatalf("missing mixed-case running t-run-old (>6h) in %+v", snap.Agents.External)
		}
		if runOld.DurationSec != 0 {
			t.Errorf("t-run-old DurationSec = %d, want 0 while running", runOld.DurationSec)
		}
	})

	t.Run("external_task_effort_persistence_and_model_inference", func(t *testing.T) {
		oddRoot := t.TempDir()
		tasksDir := filepath.Join(oddRoot, ".agents", "odd", ".state", "tasks")
		if err := os.MkdirAll(tasksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(oddRoot, ".agents", "odd", "config.json"), []byte(`{"delegationMode":"full-delegation"}`), 0o644)

		writeTask := func(name string, body map[string]any) {
			t.Helper()
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tasksDir, name), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		ts := now.Add(-1 * time.Minute).Format(time.RFC3339)
		writeTask("explicit.json", map[string]any{
			"taskId":    "explicit",
			"role":      "worker",
			"provider":  "deepseek",
			"model":     "deepseek-v4-pro",
			"effort":    "  MEDIUM\x1b[31m ",
			"status":    "completed",
			"updatedAt": ts,
		})
		writeTask("explicit-override.json", map[string]any{
			"taskId":    "explicit-override",
			"role":      "worker",
			"provider":  "9router",
			"model":     "ag/gemini-4-hydrogen-high",
			"effort":    "low",
			"status":    "completed",
			"updatedAt": ts,
		})
		writeTask("infer-high.json", map[string]any{
			"taskId":    "infer-high",
			"role":      "review-resilience",
			"provider":  "9router",
			"model":     "ag/gemini-4-hydrogen-high",
			"status":    "completed",
			"updatedAt": ts,
		})
		writeTask("infer-xhigh.json", map[string]any{
			"taskId":    "infer-xhigh",
			"role":      "refuter",
			"provider":  "codex",
			"model":     "gpt-5.4-xhigh",
			"status":    "running",
			"updatedAt": ts,
		})
		writeTask("infer-paren.json", map[string]any{
			"taskId":    "infer-paren",
			"role":      "planner",
			"provider":  "agy",
			"model":     "Gemini 4 Hydrogen (XHigh)",
			"status":    "completed",
			"updatedAt": ts,
		})
		writeTask("infer-max.json", map[string]any{
			"taskId":    "infer-max",
			"role":      "auditor",
			"provider":  "claude",
			"model":     "claude-opus-5-max",
			"status":    "completed",
			"updatedAt": ts,
		})
		writeTask("no-effort.json", map[string]any{
			"taskId":    "no-effort",
			"role":      "worker",
			"provider":  "codex",
			"model":     "gpt-4.1",
			"status":    "completed",
			"updatedAt": ts,
		})

		snap := Collect(oddRoot, CollectOptions{HomeDir: t.TempDir()})
		byID := make(map[string]ExternalTaskEntry, len(snap.Agents.External))
		for _, ext := range snap.Agents.External {
			byID[ext.TaskID] = ext
		}

		wants := map[string]string{
			"explicit":          "medium",
			"explicit-override": "low",
			"infer-high":        "high",
			"infer-xhigh":       "xhigh",
			"infer-paren":       "xhigh",
			"infer-max":         "max",
			"no-effort":         "",
		}
		for id, want := range wants {
			got, ok := byID[id]
			if !ok {
				t.Fatalf("missing task %q in %+v", id, snap.Agents.External)
			}
			if got.Effort != want {
				t.Errorf("%s Effort = %q, want %q", id, got.Effort, want)
			}
		}
	})
}

