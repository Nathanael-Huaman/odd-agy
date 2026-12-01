package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Nathanael-Huaman/odd-agy/internal/config"
	"github.com/Nathanael-Huaman/odd-agy/internal/llm"
	"github.com/Nathanael-Huaman/odd-agy/internal/rdd"
)

func initMCPRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	runGit("add", "main.go")
	runGit("commit", "-m", "initial")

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

type rpcClient struct {
	t      *testing.T
	pw     *io.PipeWriter
	reader *bufio.Reader
	nextID int
}

func (c *rpcClient) notify(method string, params any) {
	c.t.Helper()
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	b, err := json.Marshal(msg)
	if err != nil {
		c.t.Fatalf("marshal notification: %v", err)
	}
	b = append(b, '\n')
	if _, err := c.pw.Write(b); err != nil {
		c.t.Fatalf("write notification: %v", err)
	}
}

func (c *rpcClient) call(method string, params any) map[string]any {
	c.t.Helper()
	c.nextID++
	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.nextID,
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	b, err := json.Marshal(msg)
	if err != nil {
		c.t.Fatalf("marshal request: %v", err)
	}
	b = append(b, '\n')
	if _, err := c.pw.Write(b); err != nil {
		c.t.Fatalf("write request: %v", err)
	}

	line, err := c.reader.ReadString('\n')
	if err != nil {
		c.t.Fatalf("read response for %s: %v", method, err)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		c.t.Fatalf("unmarshal response %q: %v", line, err)
	}
	return resp
}

func (c *rpcClient) callTool(name string, args map[string]any) (string, bool) {
	c.t.Helper()
	resp := c.call("tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if errObj, hasErr := resp["error"]; hasErr {
		c.t.Fatalf("tools/call(%s) JSON-RPC error: %v", name, errObj)
	}
	res := resp["result"].(map[string]any)
	isErr, _ := res["isError"].(bool)
	content := res["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	return text, isErr
}

func TestStdioMCPEndToEnd(t *testing.T) {
	var llmTurns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := llmTurns.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "m1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "checking main.go",
						"tool_calls": []map[string]any{{
							"id":   "call_read",
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"main.go"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "m2", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           "verified main.go",
					"reasoning_content": "verified",
				},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	const secretKey = "super-secret-deepseek-token"
	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return secretKey, true
			}
			return "", false
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{
		t:      t,
		pw:     inW,
		reader: bufio.NewReader(outR),
	}

	// 1. initialize + notifications/initialized + ping
	initResp := cli.call("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
	})
	if initResp["error"] != nil {
		t.Fatalf("initialize error: %v", initResp["error"])
	}
	cli.notify("notifications/initialized", map[string]any{})
	pingResp := cli.call("ping", map[string]any{})
	if pingResp["error"] != nil {
		t.Fatalf("ping error: %v", pingResp["error"])
	}

	// 2. tools/list contains all expected tools
	listResp := cli.call("tools/list", map[string]any{})
	toolsRaw := listResp["result"].(map[string]any)["tools"].([]any)
	toolNames := make(map[string]bool)
	for _, item := range toolsRaw {
		toolNames[item.(map[string]any)["name"].(string)] = true
	}
	for _, required := range []string{
		"todo",
		"odd_review_mode", "odd_review_assess", "odd_review_start", "odd_review_consent",
		"odd_review_scope", "odd_review_file", "odd_review_submit", "odd_review_run_lenses", "odd_review_apply_correction", "odd_review_status", "odd_review_ack",
		"odd_review_abandon", "odd_review_recover",
		"odd_external_profiles", "odd_external_run", "odd_external_continue", "odd_external_status",
	} {
		if !toolNames[required] {
			t.Fatalf("tools/list missing %q", required)
		}
	}

	// 3. todo write + list
	todoOut, isErr := cli.callTool("todo", map[string]any{
		"action": "write",
		"tasks": []map[string]any{
			{"title": "Wire MCP", "status": "in_progress"},
			{"title": "Run tests", "status": "pending"},
		},
	})
	if isErr {
		t.Fatalf("todo write failed: %s", todoOut)
	}
	todoListOut, isErr := cli.callTool("todo", map[string]any{"action": "list"})
	if isErr || !strings.Contains(todoListOut, "Wire MCP") {
		t.Fatalf("todo list unexpected (err=%v): %s", isErr, todoListOut)
	}

	// 4. RDD lifecycle over MCP
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(1) }\n"), 0o644); err != nil {
		t.Fatalf("edit main.go: %v", err)
	}
	modeOut, isErr := cli.callTool("odd_review_mode", map[string]any{"action": "status"})
	if isErr || !strings.Contains(modeOut, `"rddEnabled": true`) {
		t.Fatalf("odd_review_mode unexpected (err=%v): %s", isErr, modeOut)
	}
	assessOut, isErr := cli.callTool("odd_review_assess", map[string]any{})
	if isErr || !strings.Contains(assessOut, `"reviewDue": true`) {
		t.Fatalf("odd_review_assess unexpected (err=%v): %s", isErr, assessOut)
	}
	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "main.go changed",
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	if err := json.Unmarshal([]byte(startOut), &startRes); err != nil {
		t.Fatalf("unmarshal StartResult: %v", err)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent failed")
	}
	scopeOut, isErr := cli.callTool("odd_review_scope", map[string]any{
		"lineageId": startRes.LineageID,
		"cursor":    0,
		"limit":     10,
	})
	if isErr || !strings.Contains(scopeOut, "main.go") {
		t.Fatalf("odd_review_scope unexpected (err=%v): %s", isErr, scopeOut)
	}
	if submitOut, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": startRes.LineageID,
		"role":      "risk",
		"findings":  []any{},
	}); isErr {
		t.Fatalf("odd_review_submit failed: %s", submitOut)
	}
	statusOut, isErr := cli.callTool("odd_review_status", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr || !strings.Contains(statusOut, rdd.StatusApprovedPending) {
		t.Fatalf("odd_review_status unexpected (err=%v): %s", isErr, statusOut)
	}
	ackOut, isErr := cli.callTool("odd_review_ack", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr || !strings.Contains(ackOut, rdd.AuthorityBurned) {
		t.Fatalf("odd_review_ack unexpected (err=%v): %s", isErr, ackOut)
	}

	// 5. odd_external_profiles must never leak API key values.
	profOut, isErr := cli.callTool("odd_external_profiles", map[string]any{})
	if isErr {
		t.Fatalf("odd_external_profiles failed: %s", profOut)
	}
	if strings.Contains(profOut, secretKey) {
		t.Fatalf("odd_external_profiles leaked API key value!")
	}
	if !strings.Contains(profOut, "deepseek-hybrid") || !strings.Contains(profOut, `"apiKeyPresent": true`) {
		t.Fatalf("odd_external_profiles missing expected fields: %s", profOut)
	}

	// 6. odd_external_run + odd_external_status + odd_external_continue
	runOut, isErr := cli.callTool("odd_external_run", map[string]any{
		"role": "verify",
		"task": "Verify main.go",
	})
	if isErr {
		t.Fatalf("odd_external_run failed: %s", runOut)
	}
	var runObj map[string]any
	if err := json.Unmarshal([]byte(runOut), &runObj); err != nil {
		t.Fatalf("unmarshal runOut: %v", err)
	}
	taskID := runObj["taskId"].(string)
	if runObj["status"] != "completed" || strings.Contains(runOut, secretKey) {
		t.Fatalf("unexpected odd_external_run output: %s", runOut)
	}

	extStatusOut, isErr := cli.callTool("odd_external_status", map[string]any{"taskId": taskID})
	if isErr || !strings.Contains(extStatusOut, taskID) {
		t.Fatalf("odd_external_status unexpected (err=%v): %s", isErr, extStatusOut)
	}

	contOut, isErr := cli.callTool("odd_external_continue", map[string]any{
		"taskId": taskID,
		"prompt": "Double check",
	})
	if isErr || !strings.Contains(contOut, "verified main.go") {
		t.Fatalf("odd_external_continue unexpected (err=%v): %s", isErr, contOut)
	}

	// 7. RDD refuter + apply_correction lifecycle via MCP
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(2) }\n"), 0o644); err != nil {
		t.Fatalf("edit main.go v2: %v", err)
	}
	start2Out, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "verify refuter and correction over MCP",
	})
	if isErr {
		t.Fatalf("odd_review_start 2 failed: %s", start2Out)
	}
	var start2 rdd.StartResult
	if err := json.Unmarshal([]byte(start2Out), &start2); err != nil {
		t.Fatalf("unmarshal start2: %v", err)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      start2.LineageID,
		"answer":         "granted",
		"consentBinding": start2.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent 2 failed")
	}
	if out, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": start2.LineageID,
		"role":      "review-risk",
		"findings": []map[string]any{{
			"id":        "F-MCP-1",
			"severity":  "severe",
			"causality": "candidate",
			"location":  "main.go:3",
			"claim":     "bad constant",
		}},
	}); isErr || !strings.Contains(out, rdd.StatusCollectingRefuter) {
		t.Fatalf("odd_review_submit blocker unexpected (err=%v): %s", isErr, out)
	}
	if out, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": start2.LineageID,
		"role":      "review-refuter",
		"refuterVerdicts": []map[string]any{{
			"findingId": "F-MCP-1",
			"verdict":   "uphold",
			"rationale": "confirmed",
		}},
	}); isErr || !strings.Contains(out, rdd.StatusCorrectionReq) {
		t.Fatalf("odd_review_submit refuter unexpected (err=%v): %s", isErr, out)
	}
	if out, isErr := cli.callTool("odd_review_apply_correction", map[string]any{
		"lineageId": start2.LineageID,
	}); isErr || !strings.Contains(out, `"revision": 2`) {
		t.Fatalf("odd_review_apply_correction unexpected (err=%v): %s", isErr, out)
	}

	// Verify graceful EOF shutdown.
	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve returned error on EOF: %v", err)
	}
	_ = bytes.Buffer{}
}

func TestMCPDefaultServerUsesStoredSecretsAndEnvPrecedence(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("DEEPSEEK_API_KEY", "")

	const storedKey = "sk-mcp-stored-secret-111"
	const envKey = "sk-mcp-env-override-222"
	if err := config.SetSecret(fakeHome, "DEEPSEEK_API_KEY", storedKey); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	var gotAuths []string
	var llmTurns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		llmTurns.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "m-stored", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           "ok from mock",
					"reasoning_content": "checked",
				},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	startClient := func(server *Server) (*rpcClient, func()) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- server.Serve(ctx, inR, outW)
			_ = outW.Close()
		}()
		cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
		_ = cli.call("initialize", map[string]any{
			"protocolVersion": "2024-11-05",
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		})
		cli.notify("notifications/initialized", map[string]any{})
		return cli, func() {
			_ = inW.Close()
			cancel()
			if err := <-done; err != nil && err != context.Canceled {
				t.Fatalf("Serve error: %v", err)
			}
		}
	}

	// 1) Default Server (LookupEnv == nil) reads stored secret from ~/.config/odd-agy/secrets.json.
	defaultSrv := NewServer(ServerConfig{Workspace: repo})
	cli, stopDefault := startClient(defaultSrv)

	profOut, isErr := cli.callTool("odd_external_profiles", map[string]any{})
	if isErr {
		t.Fatalf("odd_external_profiles failed: %s", profOut)
	}
	if strings.Contains(profOut, storedKey) {
		t.Fatalf("odd_external_profiles leaked stored secret!")
	}
	var profSummary struct {
		Providers map[string]struct {
			APIKeyPresent bool   `json:"apiKeyPresent"`
			KeySource     string `json:"keySource"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(profOut), &profSummary); err != nil {
		t.Fatalf("unmarshal profiles summary: %v\n%s", err, profOut)
	}
	if !profSummary.Providers["deepseek"].APIKeyPresent || profSummary.Providers["deepseek"].KeySource != "stored" {
		t.Fatalf("deepseek summary with stored key = %+v, want apiKeyPresent=true keySource=stored", profSummary.Providers["deepseek"])
	}

	runOut, isErr := cli.callTool("odd_external_run", map[string]any{
		"role": "verify",
		"task": "Verify main.go",
	})
	if isErr {
		t.Fatalf("odd_external_run failed: %s", runOut)
	}
	var runObj map[string]any
	if err := json.Unmarshal([]byte(runOut), &runObj); err != nil {
		t.Fatalf("unmarshal runOut: %v", err)
	}
	if runObj["status"] != "completed" {
		t.Fatalf("odd_external_run status = %v, want completed: %s", runObj["status"], runOut)
	}
	if len(gotAuths) != 1 || gotAuths[0] != "Bearer "+storedKey {
		t.Fatalf("odd_external_run Authorization = %v, want [Bearer %s]", gotAuths, storedKey)
	}

	taskID := runObj["taskId"].(string)
	contOut, isErr := cli.callTool("odd_external_continue", map[string]any{
		"taskId": taskID,
		"prompt": "Continue with stored key",
	})
	if isErr || !strings.Contains(contOut, "ok from mock") {
		t.Fatalf("odd_external_continue failed (err=%v): %s", isErr, contOut)
	}
	if len(gotAuths) != 2 || gotAuths[1] != "Bearer "+storedKey {
		t.Fatalf("odd_external_continue Authorization = %v, want second call Bearer %s", gotAuths, storedKey)
	}

	// 2) Environment variable overrides stored secret.
	t.Setenv("DEEPSEEK_API_KEY", envKey)
	profEnvOut, isErr := cli.callTool("odd_external_profiles", map[string]any{})
	if isErr {
		t.Fatalf("odd_external_profiles (env) failed: %s", profEnvOut)
	}
	if err := json.Unmarshal([]byte(profEnvOut), &profSummary); err != nil {
		t.Fatalf("unmarshal profiles summary (env): %v", err)
	}
	if !profSummary.Providers["deepseek"].APIKeyPresent || profSummary.Providers["deepseek"].KeySource != "env" {
		t.Fatalf("deepseek summary with env override = %+v, want apiKeyPresent=true keySource=env", profSummary.Providers["deepseek"])
	}

	runEnvOut, isErr := cli.callTool("odd_external_run", map[string]any{
		"role": "verify",
		"task": "Verify main.go with env key",
	})
	if isErr || !strings.Contains(runEnvOut, "completed") {
		t.Fatalf("odd_external_run (env) failed (err=%v): %s", isErr, runEnvOut)
	}
	if len(gotAuths) != 3 || gotAuths[2] != "Bearer "+envKey {
		t.Fatalf("env override Authorization = %v, want 3rd call Bearer %s", gotAuths, envKey)
	}
	stopDefault()

	// 3) Caller-injected LookupEnv != nil stays 100% hermetic (does NOT read stored secrets).
	hermeticSrv := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	hCli, stopHermetic := startClient(hermeticSrv)
	defer stopHermetic()

	hProfOut, isErr := hCli.callTool("odd_external_profiles", map[string]any{})
	if isErr {
		t.Fatalf("hermetic odd_external_profiles failed: %s", hProfOut)
	}
	if err := json.Unmarshal([]byte(hProfOut), &profSummary); err != nil {
		t.Fatalf("unmarshal hermetic profiles summary: %v", err)
	}
	if profSummary.Providers["deepseek"].APIKeyPresent || profSummary.Providers["deepseek"].KeySource != "missing" {
		t.Fatalf("hermetic server must ignore stored secrets, got %+v", profSummary.Providers["deepseek"])
	}
}

func TestMCPConcurrentExternalRunsExecuteInParallel(t *testing.T) {
	const parallelCount = 3
	var inFlight atomic.Int32
	barrierReady := make(chan struct{})
	var barrierOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n := inFlight.Add(1); n == parallelCount {
			barrierOnce.Do(func() { close(barrierReady) })
		}
		select {
		case <-barrierReady:
		case <-time.After(3 * time.Second):
			http.Error(w, "timed out waiting for concurrent peers (server is sequential!)", http.StatusGatewayTimeout)
			return
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "par-1", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           "parallel ok",
					"reasoning_content": "done",
				},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"clientInfo":      map[string]any{"name": "parallel-test", "version": "1.0"},
	})
	cli.notify("notifications/initialized", map[string]any{})

	// Write 3 tools/call requests concurrently while reading responses concurrently (avoids io.Pipe deadlock on regressions).
	var writeMu sync.Mutex
	var writeWG sync.WaitGroup
	for i := 1; i <= parallelCount; i++ {
		writeWG.Add(1)
		id := 100 + i
		go func(reqID int) {
			defer writeWG.Done()
			msg := map[string]any{
				"jsonrpc": "2.0",
				"id":      reqID,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "odd_external_run",
					"arguments": map[string]any{
						"role": "verify",
						"task": "Verify main.go",
					},
				},
			}
			b, _ := json.Marshal(msg)
			b = append(b, '\n')
			writeMu.Lock()
			_, err := inW.Write(b)
			writeMu.Unlock()
			if err != nil {
				t.Errorf("write req %d: %v", reqID, err)
			}
		}(id)
	}

	// Read all 3 responses (order may vary due to concurrency).
	seenIDs := make(map[int]bool)
	for i := 0; i < parallelCount; i++ {
		line, err := cli.reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read parallel response %d: %v", i, err)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("unmarshal response %q: %v", line, err)
		}
		if resp["error"] != nil {
			t.Fatalf("unexpected JSON-RPC error: %v", resp["error"])
		}
		id := int(resp["id"].(float64))
		seenIDs[id] = true
		res := resp["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); isErr {
			t.Fatalf("id %d tool returned error: %v", id, res)
		}
		text := res["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(text, `"status": "completed"`) {
			t.Fatalf("id %d unexpected output: %s", id, text)
		}
	}
	writeWG.Wait()
	if len(seenIDs) != parallelCount {
		t.Fatalf("seenIDs = %v, want 3 distinct responses", seenIDs)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve returned error on EOF: %v", err)
	}
}

func TestMCPServeContextCancellationUnblocksAndWaitsInFlight(t *testing.T) {
	inFlightStarted := make(chan struct{})
	inFlightCanceled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(inFlightStarted)
		select {
		case <-r.Context().Done():
			close(inFlightCanceled)
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inW.Close()
	defer outR.Close()

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()
	// Drain outR so in-flight error response (if written before ctx check) never blocks pipe.
	go func() { _, _ = io.Copy(io.Discard, outR) }()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "odd_external_run",
			"arguments": map[string]any{"role": "verify", "task": "Verify main.go"},
		},
	}
	b, _ := json.Marshal(msg)
	b = append(b, '\n')
	if _, err := cli.pw.Write(b); err != nil {
		t.Fatalf("write request: %v", err)
	}

	<-inFlightStarted
	cancel()

	select {
	case <-inFlightCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight HTTP request cancellation")
	}

	select {
	case err := <-serveDone:
		if err != context.Canceled {
			t.Fatalf("Serve error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Serve to return after cancel")
	}
}

func TestMCPExternalReviewRoleUsesFrozenScopeOnlyAndSubmitsDirectly(t *testing.T) {
	const envSecret = "SUPER_SECRET_TOKEN_XYZ"
	var step atomic.Int32
	var seenToolNames []string
	var sawRedactedEnv atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		n := step.Add(1)
		if n == 1 {
			for _, item := range payload["tools"].([]any) {
				seenToolNames = append(seenToolNames, item.(map[string]any)["function"].(map[string]any)["name"].(string))
			}
		}
		// Inspect tool outputs sent back on turn 2+ to confirm .env content is redacted.
		for _, rawMsg := range payload["messages"].([]any) {
			m := rawMsg.(map[string]any)
			if m["role"] == "tool" {
				content, _ := m["content"].(string)
				if strings.Contains(content, envSecret) {
					t.Errorf("frozen scope leaked raw .env secret in tool output: %s", content)
				}
				if strings.Contains(content, "[REDACTED SENSITIVE FILE CONTENT]") {
					sawRedactedEnv.Store(true)
				}
			}
		}

		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "m1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading scope",
						"tool_calls": []map[string]any{{
							"id":   "c1",
							"type": "function",
							"function": map[string]any{
								"name":      "read_review_scope",
								"arguments": `{"cursor":0}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "m2", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "submitting warning only",
						"tool_calls": []map[string]any{{
							"id":   "c2",
							"type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": `{"findings":[{"id":"R-ENV","severity":"WARNING","causality":"candidate","location":".env:1","claim":"env file added"}]}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "m3", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "submitted risk lens cleanly",
						"reasoning_content": "done",
					},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(42) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("API_KEY="+envSecret+"\n"), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"clientInfo":      map[string]any{"name": "review-test", "version": "1.0"},
	})
	cli.notify("notifications/initialized", map[string]any{})

	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "verify frozen scope redaction and direct submit",
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	if err := json.Unmarshal([]byte(startOut), &startRes); err != nil {
		t.Fatalf("unmarshal StartResult: %v", err)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent failed")
	}

	runOut, isErr := cli.callTool("odd_external_run", map[string]any{
		"role":      "review-risk",
		"lineageId": startRes.LineageID,
		"task":      "Review the frozen snapshot.",
	})
	if isErr {
		t.Fatalf("odd_external_run(review-risk) failed: %s", runOut)
	}
	var runObj map[string]any
	if err := json.Unmarshal([]byte(runOut), &runObj); err != nil {
		t.Fatalf("unmarshal runOut: %v", err)
	}
	if runObj["status"] != "completed" || runObj["submittedToLineage"] != true {
		t.Fatalf("unexpected review-risk runObj: %s", runOut)
	}

	if len(seenToolNames) != 3 {
		t.Fatalf("expected 3 tools for review-risk, got %v", seenToolNames)
	}
	for _, tn := range seenToolNames {
		if tn != "read_review_scope" && tn != "read_review_file" && tn != "submit_review_findings" {
			t.Fatalf("unexpected tool exposed to review-risk: %q", tn)
		}
	}
	if !sawRedactedEnv.Load() {
		t.Fatal("expected read_review_scope output to contain [REDACTED SENSITIVE FILE CONTENT]")
	}

	// Lineage should now be approved_pending_ack and acknowledgeable cleanly!
	statusOut, isErr := cli.callTool("odd_review_status", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr || !strings.Contains(statusOut, rdd.StatusApprovedPending) {
		t.Fatalf("odd_review_status unexpected (err=%v): %s", isErr, statusOut)
	}
	ackOut, isErr := cli.callTool("odd_review_ack", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr || !strings.Contains(ackOut, rdd.AuthorityBurned) {
		t.Fatalf("odd_review_ack unexpected (err=%v): %s", isErr, ackOut)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPToolsListSchemas(t *testing.T) {
	repo := initMCPRepo(t)
	server := NewServer(ServerConfig{Workspace: repo})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	listResp := cli.call("tools/list", map[string]any{})
	toolsRaw := listResp["result"].(map[string]any)["tools"].([]any)
	byName := make(map[string]map[string]any)
	for _, raw := range toolsRaw {
		obj := raw.(map[string]any)
		byName[obj["name"].(string)] = obj
	}

	// Verify odd_review_submit schema has typed findings.items.required and enums.
	submitSchema := byName["odd_review_submit"]["inputSchema"].(map[string]any)
	submitProps := submitSchema["properties"].(map[string]any)
	findingsSchema := submitProps["findings"].(map[string]any)
	if findingsSchema["type"] != "array" {
		t.Fatalf("odd_review_submit findings.type = %v, want array", findingsSchema["type"])
	}
	items := findingsSchema["items"].(map[string]any)
	reqSlice := items["required"].([]any)
	gotReq := make([]string, 0, len(reqSlice))
	for _, v := range reqSlice {
		gotReq = append(gotReq, v.(string))
	}
	wantReq := []string{"id", "severity", "causality", "location", "claim"}
	if strings.Join(gotReq, ",") != strings.Join(wantReq, ",") {
		t.Fatalf("findings.items.required = %v, want %v", gotReq, wantReq)
	}
	itemProps := items["properties"].(map[string]any)
	sevEnum := itemProps["severity"].(map[string]any)["enum"].([]any)
	wantSev := []string{"BLOCKER", "SEVERE", "WARNING", "SUGGESTION"}
	if len(sevEnum) != len(wantSev) {
		t.Fatalf("severity.enum = %v, want %v", sevEnum, wantSev)
	}
	for i, w := range wantSev {
		if sevEnum[i] != w {
			t.Fatalf("severity.enum[%d] = %v, want %v (full=%v)", i, sevEnum[i], w, sevEnum)
		}
	}

	// Verify odd_review_scope exposes the optional diff-first mode and odd_review_file
	// exposes bounded frozen range reads.
	scopeSchema := byName["odd_review_scope"]["inputSchema"].(map[string]any)
	scopeProps := scopeSchema["properties"].(map[string]any)
	modeProp, ok := scopeProps["mode"].(map[string]any)
	if !ok || modeProp["type"] != "string" {
		t.Fatalf("odd_review_scope missing string mode property: %+v", scopeProps)
	}
	modeEnum := modeProp["enum"].([]any)
	if len(modeEnum) != 2 || modeEnum[0] != rdd.ScopeModeFull || modeEnum[1] != rdd.ScopeModeDiff {
		t.Fatalf("odd_review_scope.mode.enum = %v, want [full diff]", modeEnum)
	}
	if _, ok := scopeProps["workspaceRoot"]; !ok {
		t.Fatalf("odd_review_scope missing injected workspaceRoot: %+v", scopeProps)
	}
	fileTool, hasFileTool := byName["odd_review_file"]
	if !hasFileTool {
		t.Fatal("tools/list missing odd_review_file")
	}
	fileSchema := fileTool["inputSchema"].(map[string]any)
	fileProps := fileSchema["properties"].(map[string]any)
	for _, want := range []string{"lineageId", "path", "startLine", "endLine", "workspaceRoot"} {
		if _, ok := fileProps[want]; !ok {
			t.Fatalf("odd_review_file missing %q property: %+v", want, fileProps)
		}
	}
	fileRequired := fileSchema["required"].([]any)
	if len(fileRequired) != 2 || fileRequired[0] != "lineageId" || fileRequired[1] != "path" {
		t.Fatalf("odd_review_file required = %v, want [lineageId path]", fileRequired)
	}

	// Verify todo schema documents tasks.items.properties.id clearly.
	todoTool, hasTodo := byName["todo"]
	if !hasTodo {
		t.Fatal("tools/list missing todo")
	}
	todoProps := todoTool["inputSchema"].(map[string]any)["properties"].(map[string]any)
	tasksProp := todoProps["tasks"].(map[string]any)
	tasksItemProps := tasksProp["items"].(map[string]any)["properties"].(map[string]any)
	taskIDProp := tasksItemProps["id"].(map[string]any)
	taskIDDesc, _ := taskIDProp["description"].(string)
	if !strings.Contains(taskIDDesc, "omit when creating new tasks") {
		t.Fatalf("todo.tasks.items.id description = %q, want guidance containing %q", taskIDDesc, "omit when creating new tasks")
	}

	// Verify odd_review_run_lenses schema exists and requires lineageId.
	runLensesTool, hasRunLenses := byName["odd_review_run_lenses"]
	if !hasRunLenses {
		t.Fatal("tools/list missing odd_review_run_lenses")
	}
	runLensesSchema := runLensesTool["inputSchema"].(map[string]any)
	runLensesProps := runLensesSchema["properties"].(map[string]any)
	if _, ok := runLensesProps["lineageId"]; !ok {
		t.Fatalf("odd_review_run_lenses missing lineageId property: %+v", runLensesProps)
	}
	if lensesProp, ok := runLensesProps["lenses"].(map[string]any); !ok || lensesProp["type"] != "array" {
		t.Fatalf("odd_review_run_lenses missing array lenses property: %+v", runLensesProps)
	}
	incFullProp, ok := runLensesProps["includeFullStatus"].(map[string]any)
	if !ok || incFullProp["type"] != "boolean" || incFullProp["default"] != false {
		t.Fatalf("odd_review_run_lenses missing boolean includeFullStatus (default false): %+v", runLensesProps)
	}
	causEnum := itemProps["causality"].(map[string]any)["enum"].([]any)
	if len(causEnum) != 3 || causEnum[0] != "candidate" || causEnum[1] != "pre_existing" || causEnum[2] != "unknown" {
		t.Fatalf("causality.enum = %v, want [candidate pre_existing unknown]", causEnum)
	}

	// Verify odd_external_run schema documents lineageId.
	extRunSchema := byName["odd_external_run"]["inputSchema"].(map[string]any)
	extRunProps := extRunSchema["properties"].(map[string]any)
	linProp, ok := extRunProps["lineageId"].(map[string]any)
	if !ok || linProp["type"] != "string" {
		t.Fatalf("odd_external_run missing string lineageId property: %+v", extRunProps)
	}

	// Verify odd_review_assess / start / consent / abandon / recover schemas.
	for _, toolName := range []string{"odd_review_assess", "odd_review_start"} {
		props := byName[toolName]["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if _, ok := props["untrackedScope"]; !ok {
			t.Fatalf("%s missing untrackedScope property", toolName)
		}
		if _, ok := props["intendedUntracked"]; !ok {
			t.Fatalf("%s missing intendedUntracked property", toolName)
		}
	}
	consentProps := byName["odd_review_consent"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	cbProp, ok := consentProps["consentBinding"].(map[string]any)
	if !ok {
		t.Fatal("odd_review_consent missing consentBinding property")
	}
	cbDesc, _ := cbProp["description"].(string)
	if !strings.Contains(cbDesc, "odd_review_start") || !strings.Contains(cbDesc, "sha256:") || !strings.Contains(cbDesc, "legacy") {
		t.Fatalf("odd_review_consent.consentBinding description = %q, expected guidance on odd_review_start sha256: binding and legacy unbound lineages", cbDesc)
	}
	for _, maintTool := range []string{"odd_review_abandon", "odd_review_recover"} {
		toolObj, ok := byName[maintTool]
		if !ok {
			t.Fatalf("tools/list missing %s", maintTool)
		}
		props := toolObj["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if _, ok := props["lineageId"]; !ok {
			t.Fatalf("%s missing lineageId property", maintTool)
		}
		if _, ok := props["reason"]; !ok {
			t.Fatalf("%s missing reason property", maintTool)
		}
	}

	// Verify odd_review_submit accepts BLOCKER severity from schema (PRESERVE: SEVERE also still works).
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(99) }\n"), 0o644); err != nil {
		t.Fatalf("edit main.go v3: %v", err)
	}
	start3Out, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "verify BLOCKER severity mapping",
	})
	if isErr {
		t.Fatalf("odd_review_start 3 failed: %s", start3Out)
	}
	var start3 rdd.StartResult
	if err := json.Unmarshal([]byte(start3Out), &start3); err != nil {
		t.Fatalf("unmarshal start3: %v", err)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      start3.LineageID,
		"answer":         "granted",
		"consentBinding": start3.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent 3 failed")
	}
	if out, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": start3.LineageID,
		"role":      "risk",
		"findings": []map[string]any{{
			"id":        "F-BLK-MAP",
			"severity":  "BLOCKER",
			"causality": "candidate",
			"location":  "main.go:3",
			"claim":     "blocker mapped to SEVERE",
		}},
	}); isErr || !strings.Contains(out, rdd.StatusCollectingRefuter) || !strings.Contains(out, rdd.SeveritySEVERE) {
		t.Fatalf("odd_review_submit BLOCKER unexpected (err=%v): %s", isErr, out)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPReviewRunLensesExecutesAllExternalLensesInParallel(t *testing.T) {
	const expectedLenses = 3
	var inFlight atomic.Int32
	barrierReady := make(chan struct{})
	var barrierOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		msgs := payload["messages"].([]any)
		var rolePrompt string
		if len(msgs) >= 1 {
			rolePrompt, _ = msgs[0].(map[string]any)["content"].(string)
		}
		var toolCount int
		for _, rawM := range msgs {
			if rawM.(map[string]any)["role"] == "tool" {
				toolCount++
			}
		}

		w.Header().Set("Content-Type", "application/json")
		switch toolCount {
		case 0:
			// Barrier on first turn across all 3 external lenses.
			if n := inFlight.Add(1); n == expectedLenses {
				barrierOnce.Do(func() { close(barrierReady) })
			}
			select {
			case <-barrierReady:
			case <-time.After(3 * time.Second):
				http.Error(w, "timed out waiting for all 3 lenses to run concurrently", http.StatusGatewayTimeout)
				return
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "t1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading frozen scope",
						"tool_calls": []map[string]any{{
							"id":   "call_scope",
							"type": "function",
							"function": map[string]any{
								"name":      "read_review_scope",
								"arguments": `{"cursor":0}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 1:
			// Submit finding or empty findings depending on lens; use SEVERE+pre_existing on one to verify SEVERE schema & non-blocking advisory.
			argsJSON := `{"findings":[]}`
			switch {
			case strings.Contains(rolePrompt, "review-risk"):
				argsJSON = `{"findings":[{"id":"RISK-ADV-1","severity":"SEVERE","causality":"pre_existing","location":"main.go:1","claim":"pre-existing note"}]}`
			case strings.Contains(rolePrompt, "review-reliability"):
				argsJSON = `{"findings":[{"id":"REL-1","severity":"WARNING","causality":"candidate","location":"main.go:3","claim":"minor note"}]}`
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "t2", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "submitting lens findings",
						"tool_calls": []map[string]any{{
							"id":   "call_submit",
							"type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": argsJSON,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "t3", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "lens complete",
						"reasoning_content": "done",
					},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(7) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk", "reliability", "readability"},
		"lensesReason": "verify parallel grouped external lens execution",
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	if err := json.Unmarshal([]byte(startOut), &startRes); err != nil {
		t.Fatalf("unmarshal startRes: %v", err)
	}

	// Before consent, odd_review_run_lenses must fail cleanly.
	preConsentOut, preConsentErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if !preConsentErr {
		t.Fatalf("expected error before consent, got: %s", preConsentOut)
	}

	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent failed")
	}

	runOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses failed: %s", runOut)
	}

	var runRes struct {
		LineageID      string `json:"lineageId"`
		ExecutedLenses []struct {
			Lens               string `json:"lens"`
			Role               string `json:"role"`
			Provider           string `json:"provider"`
			Model              string `json:"model"`
			Status             string `json:"status"`
			SubmittedToLineage bool   `json:"submittedToLineage"`
			TaskID             string `json:"taskId"`
			Error              string `json:"error"`
			FallbackToNative   bool   `json:"fallbackToNative"`
		} `json:"executedLenses"`
		NativeLensesPending []string          `json:"nativeLensesPending"`
		NextAction          string            `json:"nextAction"`
		ReviewStatus        rdd.LineageStatus `json:"reviewStatus"`
	}
	if err := json.Unmarshal([]byte(runOut), &runRes); err != nil {
		t.Fatalf("unmarshal odd_review_run_lenses result: %v\n%s", err, runOut)
	}
	if runRes.LineageID != startRes.LineageID {
		t.Fatalf("lineageId = %q, want %q", runRes.LineageID, startRes.LineageID)
	}
	if len(runRes.ExecutedLenses) != 3 {
		t.Fatalf("executedLenses len = %d, want 3: %s", len(runRes.ExecutedLenses), runOut)
	}
	for _, ex := range runRes.ExecutedLenses {
		if ex.Status != "completed" || !ex.SubmittedToLineage || ex.FallbackToNative || ex.TaskID == "" {
			t.Fatalf("unexpected executed lens result %+v", ex)
		}
	}
	if len(runRes.NativeLensesPending) != 0 {
		t.Fatalf("expected no nativeLensesPending, got %v", runRes.NativeLensesPending)
	}
	if runRes.ReviewStatus.Status != rdd.StatusApprovedPending {
		t.Fatalf("reviewStatus.Status = %q, want %q", runRes.ReviewStatus.Status, rdd.StatusApprovedPending)
	}

	// Ack closes/burns cleanly.
	ackOut, isErr := cli.callTool("odd_review_ack", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr || !strings.Contains(ackOut, rdd.AuthorityBurned) {
		t.Fatalf("odd_review_ack unexpected (err=%v): %s", isErr, ackOut)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPReviewRunLensesMixedAndNativeOnlyAndFailureFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		msgs := payload["messages"].([]any)
		var toolCount int
		for _, rawM := range msgs {
			if rawM.(map[string]any)["role"] == "tool" {
				toolCount++
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if toolCount == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "m1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "read scope first",
						"tool_calls": []map[string]any{{
							"id":   "c1",
							"type": "function",
							"function": map[string]any{
								"name":      "read_review_scope",
								"arguments": `{"cursor":0}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			return
		}
		if toolCount == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "m1b", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "submit directly",
						"tool_calls": []map[string]any{{
							"id":   "c2",
							"type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": `{"findings":[]}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "m2", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           "ok",
					"reasoning_content": "done",
				},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(8) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	// 1. Native-only profile (agy-oauth): reports nativeLensesPending cleanly without failing.
	if err := config.SaveProfiles(repo, config.DefaultProfilesConfig()); err != nil {
		t.Fatalf("SaveProfiles agy-oauth: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()
	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk", "reliability", "readability"},
		"lensesReason": "verify native and mixed profiles",
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	_ = json.Unmarshal([]byte(startOut), &startRes)
	_, _ = cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	})

	nativeOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr {
		t.Fatalf("native-only odd_review_run_lenses should succeed, got error: %s", nativeOut)
	}
	var nativeRes struct {
		ExecutedLenses      []any             `json:"executedLenses"`
		NativeLensesPending []string          `json:"nativeLensesPending"`
		NextAction          string            `json:"nextAction"`
		ReviewStatus        rdd.LineageStatus `json:"reviewStatus"`
	}
	if err := json.Unmarshal([]byte(nativeOut), &nativeRes); err != nil {
		t.Fatalf("unmarshal nativeRes: %v", err)
	}
	if len(nativeRes.ExecutedLenses) != 0 {
		t.Fatalf("expected 0 executedLenses for agy-oauth, got %d", len(nativeRes.ExecutedLenses))
	}
	if len(nativeRes.NativeLensesPending) != 3 {
		t.Fatalf("expected 3 nativeLensesPending, got %v", nativeRes.NativeLensesPending)
	}
	if !strings.Contains(nativeRes.NextAction, "invoke_subagent") {
		t.Fatalf("expected nextAction to mention invoke_subagent, got %q", nativeRes.NextAction)
	}

	// 2. Mixed profile: review-risk=external-mcp, review-reliability=external-mcp (missing openai key -> fallback), review-readability=agy-native.
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	prof := profiles.Profiles["deepseek-hybrid"]
	prof.Roles["review-readability"] = config.RoleRoute{Runtime: config.RuntimeAgyNative, Model: "pro"}
	prof.Roles["review-reliability"] = config.RoleRoute{
		Runtime:  config.RuntimeExternalMCP,
		Provider: "openai-compatible",
		Model:    "gpt-4.1",
		Fallback: []config.RoleTarget{{Runtime: config.RuntimeAgyNative, Model: "pro"}},
	}
	profiles.Profiles["deepseek-hybrid"] = prof
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles mixed: %v", err)
	}

	mixedOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr {
		t.Fatalf("mixed odd_review_run_lenses failed: %s", mixedOut)
	}
	var mixedRes struct {
		ExecutedLenses []struct {
			Lens               string `json:"lens"`
			Status             string `json:"status"`
			SubmittedToLineage bool   `json:"submittedToLineage"`
			FallbackToNative   bool   `json:"fallbackToNative"`
		} `json:"executedLenses"`
		NativeLensesPending []string          `json:"nativeLensesPending"`
		NextAction          string            `json:"nextAction"`
		ReviewStatus        rdd.LineageStatus `json:"reviewStatus"`
	}
	if err := json.Unmarshal([]byte(mixedOut), &mixedRes); err != nil {
		t.Fatalf("unmarshal mixedRes: %v", err)
	}
	if len(mixedRes.ExecutedLenses) != 2 {
		t.Fatalf("expected 2 executedLenses in mixed profile, got %d: %s", len(mixedRes.ExecutedLenses), mixedOut)
	}
	// review-risk should succeed; review-reliability (missing OPENAI_API_KEY) should mark fallbackToNative=true and appear in nativeLensesPending alongside review-readability.
	if len(mixedRes.NativeLensesPending) != 2 {
		t.Fatalf("expected 2 nativeLensesPending ([review-reliability, review-readability]), got %v", mixedRes.NativeLensesPending)
	}
	pendingSet := map[string]bool{}
	for _, r := range mixedRes.NativeLensesPending {
		pendingSet[r] = true
	}
	if !pendingSet["review-reliability"] || !pendingSet["review-readability"] {
		t.Fatalf("nativeLensesPending = %v, want review-reliability and review-readability", mixedRes.NativeLensesPending)
	}
	if !strings.Contains(mixedRes.NextAction, "invoke_subagent") {
		t.Fatalf("expected nextAction to mention invoke_subagent, got %q", mixedRes.NextAction)
	}
	if !strings.Contains(mixedRes.NextAction, "fallback_to_native") || !strings.Contains(mixedRes.NextAction, "review-reliability") {
		t.Fatalf("expected nextAction to mention fallback_to_native and review-reliability, got %q", mixedRes.NextAction)
	}

	// 3. Optional lenses subset and invalid lens error handling.
	// Submit reliability and readability manually so lineage closes, then verify closed lineage fails cleanly.
	if _, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": startRes.LineageID,
		"role":      "reliability",
		"findings":  []any{},
	}); isErr {
		t.Fatal("submit reliability failed")
	}

	// Invalid lens name fails cleanly.
	if badLensOut, badLensErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
		"lenses":    []string{"not-a-lens"},
	}); !badLensErr {
		t.Fatalf("expected error for invalid lens, got: %s", badLensOut)
	}

	// Already completed lens ("risk") fails cleanly.
	if doneLensOut, doneLensErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
		"lenses":    []string{"risk"},
	}); !doneLensErr {
		t.Fatalf("expected error for already-completed lens risk, got: %s", doneLensOut)
	}

	// Run subset ["readability"] via odd_review_run_lenses when readability is external-mcp.
	prof.Roles["review-readability"] = config.RoleRoute{
		Runtime:  config.RuntimeExternalMCP,
		Provider: "deepseek",
		Model:    "deepseek-v4-pro",
	}
	profiles.Profiles["deepseek-hybrid"] = prof
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles readability external: %v", err)
	}
	subOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
		"lenses":    []string{"readability"},
	})
	if isErr {
		t.Fatalf("subset odd_review_run_lenses failed: %s", subOut)
	}
	var subRes struct {
		ExecutedLenses      []struct{ Lens string } `json:"executedLenses"`
		NativeLensesPending []string                `json:"nativeLensesPending"`
		ReviewStatus        rdd.LineageStatus       `json:"reviewStatus"`
	}
	if err := json.Unmarshal([]byte(subOut), &subRes); err != nil {
		t.Fatalf("unmarshal subRes: %v", err)
	}
	if len(subRes.ExecutedLenses) != 1 || subRes.ExecutedLenses[0].Lens != "readability" {
		t.Fatalf("subset executedLenses = %+v, want [readability]", subRes.ExecutedLenses)
	}
	if len(subRes.NativeLensesPending) != 0 || subRes.ReviewStatus.Status != rdd.StatusApprovedPending {
		t.Fatalf("subset unexpected state: %+v", subRes)
	}

	// Ack and verify closed lineage rejects odd_review_run_lenses cleanly.
	if _, isErr := cli.callTool("odd_review_ack", map[string]any{"lineageId": startRes.LineageID}); isErr {
		t.Fatal("odd_review_ack failed")
	}
	if closedOut, closedErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
	}); !closedErr {
		t.Fatalf("expected error on closed lineage, got: %s", closedOut)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestReviewRunLensesPostSubmitSummaryErrorDoesNotMarkFallback(t *testing.T) {
	var failBeforeSubmit atomic.Bool
	var requestCount atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		msgs := payload["messages"].([]any)
		var toolCount int
		for _, rawM := range msgs {
			if rawM.(map[string]any)["role"] == "tool" {
				toolCount++
			}
		}

		w.Header().Set("Content-Type", "application/json")
		switch toolCount {
		case 0:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "t1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading frozen scope",
						"tool_calls": []map[string]any{{
							"id":   "call_scope",
							"type": "function",
							"function": map[string]any{
								"name":      "read_review_scope",
								"arguments": `{"cursor":0}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 1:
			if failBeforeSubmit.Load() {
				http.Error(w, "upstream error before submit", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "t2", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "submitting findings",
						"tool_calls": []map[string]any{{
							"id":   "call_submit",
							"type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": `{"findings":[]}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			// Post-submit summary turn returns HTTP 500.
			http.Error(w, "upstream summary failure", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(10) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	// 1. Post-submit HTTP 500 on summary turn must NOT mark fallbackToNative or nativeLensesPending, and nextAction == "ack".
	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "verify post-submit HTTP 500 does not trigger fallback",
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	if err := json.Unmarshal([]byte(startOut), &startRes); err != nil {
		t.Fatalf("unmarshal startRes: %v", err)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent failed")
	}

	requestsBefore := requestCount.Load()
	runOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses failed: %s", runOut)
	}
	if got := requestCount.Load() - requestsBefore; got != 2 {
		t.Fatalf("expected exactly 2 LLM calls (scope + submit, zero post-submit summary turn), got %d", got)
	}
	var runRes struct {
		ExecutedLenses []struct {
			Lens               string `json:"lens"`
			Status             string `json:"status"`
			SubmittedToLineage bool   `json:"submittedToLineage"`
			FallbackToNative   bool   `json:"fallbackToNative"`
			Error              string `json:"error"`
		} `json:"executedLenses"`
		NativeLensesPending []string          `json:"nativeLensesPending"`
		NextAction          string            `json:"nextAction"`
		ReviewStatus        rdd.LineageStatus `json:"reviewStatus"`
	}
	if err := json.Unmarshal([]byte(runOut), &runRes); err != nil {
		t.Fatalf("unmarshal runRes: %v\n%s", err, runOut)
	}
	if len(runRes.ExecutedLenses) != 1 {
		t.Fatalf("executedLenses len = %d, want 1: %s", len(runRes.ExecutedLenses), runOut)
	}
	ex := runRes.ExecutedLenses[0]
	if ex.Lens != "risk" || !ex.SubmittedToLineage || ex.FallbackToNative {
		t.Fatalf("post-submit error lens result = %+v, want SubmittedToLineage=true and FallbackToNative=false", ex)
	}
	if ex.Status != llm.TaskStatusCompleted {
		t.Fatalf("post-submit error lens status = %q, want %q (zero post-submit summary request)", ex.Status, llm.TaskStatusCompleted)
	}
	if len(runRes.NativeLensesPending) != 0 {
		t.Fatalf("expected empty nativeLensesPending after submit, got %v", runRes.NativeLensesPending)
	}
	if runRes.ReviewStatus.Status != rdd.StatusApprovedPending {
		t.Fatalf("reviewStatus.Status = %q, want %q", runRes.ReviewStatus.Status, rdd.StatusApprovedPending)
	}
	if runRes.NextAction != "ack" {
		t.Fatalf("nextAction = %q, want %q", runRes.NextAction, "ack")
	}
	if ackOut, isErr := cli.callTool("odd_review_ack", map[string]any{
		"lineageId": startRes.LineageID,
	}); isErr || !strings.Contains(ackOut, rdd.AuthorityBurned) {
		t.Fatalf("odd_review_ack unexpected (err=%v): %s", isErr, ackOut)
	}

	// 2. When an external lens actually fails BEFORE submitting, fallbackToNative=true, nativeLensesPending=["review-risk"],
	// and nextAction explicitly instructs mentioning fallback_to_native for the failed external lens role.
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(11) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go v2: %v", err)
	}
	failBeforeSubmit.Store(true)

	start2Out, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "verify pre-submit failure sets fallback_to_native guidance",
	})
	if isErr {
		t.Fatalf("odd_review_start 2 failed: %s", start2Out)
	}
	var start2Res rdd.StartResult
	if err := json.Unmarshal([]byte(start2Out), &start2Res); err != nil {
		t.Fatalf("unmarshal start2Res: %v", err)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      start2Res.LineageID,
		"answer":         "granted",
		"consentBinding": start2Res.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent 2 failed")
	}

	run2Out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": start2Res.LineageID,
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses 2 failed: %s", run2Out)
	}
	var run2Res struct {
		ExecutedLenses []struct {
			Lens               string `json:"lens"`
			SubmittedToLineage bool   `json:"submittedToLineage"`
			FallbackToNative   bool   `json:"fallbackToNative"`
		} `json:"executedLenses"`
		NativeLensesPending []string `json:"nativeLensesPending"`
		NextAction          string   `json:"nextAction"`
	}
	if err := json.Unmarshal([]byte(run2Out), &run2Res); err != nil {
		t.Fatalf("unmarshal run2Res: %v\n%s", err, run2Out)
	}
	if len(run2Res.ExecutedLenses) != 1 || run2Res.ExecutedLenses[0].SubmittedToLineage || !run2Res.ExecutedLenses[0].FallbackToNative {
		t.Fatalf("pre-submit failure lens result = %+v, want SubmittedToLineage=false and FallbackToNative=true", run2Res.ExecutedLenses)
	}
	if len(run2Res.NativeLensesPending) != 1 || run2Res.NativeLensesPending[0] != "review-risk" {
		t.Fatalf("nativeLensesPending = %v, want [review-risk]", run2Res.NativeLensesPending)
	}
	if !strings.Contains(run2Res.NextAction, "fallback_to_native") || !strings.Contains(run2Res.NextAction, "review-risk") {
		t.Fatalf("expected nextAction to mention fallback_to_native and review-risk, got %q", run2Res.NextAction)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPDesktopAppRootCwdWorkspaceRootMultiProject(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	for _, credDir := range []string{
		filepath.Join(fakeHome, ".config", "odd-agy"),
		filepath.Join(fakeHome, ".gemini"),
		filepath.Join(fakeHome, ".ssh"),
		filepath.Join(fakeHome, ".ssh", "nested"),
	} {
		if err := os.MkdirAll(credDir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", credDir, err)
		}
	}

	var llmTurns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		msgs := payload["messages"].([]any)
		var toolCount int
		for _, rawM := range msgs {
			if rawM.(map[string]any)["role"] == "tool" {
				toolCount++
			}
		}
		llmTurns.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch toolCount {
		case 0:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "d1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading scope",
						"tool_calls": []map[string]any{{
							"id":   "call_scope",
							"type": "function",
							"function": map[string]any{
								"name":      "read_review_scope",
								"arguments": `{"cursor":0}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "d2", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "submitting clean",
						"tool_calls": []map[string]any{{
							"id":   "call_submit",
							"type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": `{"findings":[]}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "d3", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "lens ok",
						"reasoning_content": "done",
					},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	defer srv.Close()

	repoA := initMCPRepo(t)
	repoB := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repoA, "main.go"), []byte("package main\n\nfunc main() { println(\"A\") }\n"), 0o644); err != nil {
		t.Fatalf("write repoA main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoB, "main.go"), []byte("package main\n\nfunc main() { println(\"B\") }\n"), 0o644); err != nil {
		t.Fatalf("write repoB main.go: %v", err)
	}

	profilesA := config.DefaultProfilesConfig()
	profilesA.ActiveProfile = "deepseek-hybrid"
	dsA := profilesA.Providers["deepseek"]
	dsA.BaseURL = srv.URL + "/v1"
	profilesA.Providers["deepseek"] = dsA
	if err := config.SaveProfiles(repoA, profilesA); err != nil {
		t.Fatalf("SaveProfiles repoA: %v", err)
	}
	if err := config.SaveProfiles(repoB, config.DefaultProfilesConfig()); err != nil {
		t.Fatalf("SaveProfiles repoB: %v", err)
	}

	startServer := func(ws string) (*rpcClient, *io.PipeWriter, chan error, context.CancelFunc) {
		server := NewServer(ServerConfig{
			Workspace: ws,
			LookupEnv: func(k string) (string, bool) {
				if k == "DEEPSEEK_API_KEY" {
					return "ds-secret", true
				}
				return "", false
			},
		})
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- server.Serve(ctx, inR, outW)
			_ = outW.Close()
		}()
		cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
		return cli, inW, done, cancel
	}

	// 1. Desktop App condition: server started with Workspace: "/".
	cli, inW, serveDone, cancel := startServer("/")
	defer cancel()

	initResp := cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	if initResp["error"] != nil {
		t.Fatalf("initialize error: %v", initResp["error"])
	}
	cli.notify("notifications/initialized", map[string]any{})

	// Verify all 18 tools expose workspaceRoot in inputSchema.properties.
	listResp := cli.call("tools/list", map[string]any{})
	toolsRaw := listResp["result"].(map[string]any)["tools"].([]any)
	if len(toolsRaw) != 18 {
		t.Fatalf("tools/list count = %d, want 18", len(toolsRaw))
	}
	for _, raw := range toolsRaw {
		obj := raw.(map[string]any)
		schema := obj["inputSchema"].(map[string]any)
		props := schema["properties"].(map[string]any)
		wsProp, ok := props["workspaceRoot"].(map[string]any)
		if !ok || wsProp["type"] != "string" {
			t.Fatalf("tool %s missing string workspaceRoot property in inputSchema: %+v", obj["name"], props)
		}
	}

	// Calling odd_review_assess({}) without workspaceRoot must fail cleanly with actionable message.
	missingOut, missingErr := cli.callTool("odd_review_assess", map[string]any{})
	if !missingErr || !strings.Contains(missingOut, "workspaceRoot") {
		t.Fatalf("expected isError=true mentioning workspaceRoot, got err=%v out=%q", missingErr, missingOut)
	}

	// Calling odd_review_assess({"workspaceRoot": repoA}) succeeds on repoA.
	assessAOut, assessAErr := cli.callTool("odd_review_assess", map[string]any{"workspaceRoot": repoA})
	if assessAErr || !strings.Contains(assessAOut, `"reviewDue": true`) {
		t.Fatalf("odd_review_assess(repoA) unexpected (err=%v): %s", assessAErr, assessAOut)
	}

	// Reject invalid and sensitive workspaceRoot paths.
	notAFile := filepath.Join(repoA, "main.go")
	sshSymlink := filepath.Join(t.TempDir(), "ssh-link")
	if err := os.Symlink(filepath.Join(fakeHome, ".ssh"), sshSymlink); err != nil {
		t.Fatalf("symlink to .ssh: %v", err)
	}
	badRoots := []struct {
		name string
		root string
	}{
		{"relative", "relative/path"},
		{"dot", "."},
		{"root", "/"},
		{"nonexistent", filepath.Join(t.TempDir(), "does-not-exist")},
		{"file_not_dir", notAFile},
		{"null_byte", repoA + "\x00bad"},
		{"home_config_odd_agy", filepath.Join(fakeHome, ".config", "odd-agy")},
		{"home_gemini", filepath.Join(fakeHome, ".gemini")},
		{"home_ssh", filepath.Join(fakeHome, ".ssh")},
		{"home_ssh_nested", filepath.Join(fakeHome, ".ssh", "nested")},
		{"symlink_to_ssh", sshSymlink},
	}
	for _, tc := range badRoots {
		out, isErr := cli.callTool("odd_review_assess", map[string]any{"workspaceRoot": tc.root})
		if !isErr {
			t.Fatalf("bad workspaceRoot %s (%q) unexpectedly succeeded: %s", tc.name, tc.root, out)
		}
	}
	for _, sysRoot := range []string{"/etc", "/private/etc", "/System", "/Library"} {
		if info, err := os.Stat(sysRoot); err == nil && info.IsDir() {
			out, isErr := cli.callTool("odd_review_assess", map[string]any{"workspaceRoot": sysRoot})
			if !isErr {
				t.Fatalf("sensitive system root %q unexpectedly succeeded: %s", sysRoot, out)
			}
		}
	}

	// Concurrent multi-project calls against repoA and repoB must stay isolated and race-free.
	var writeMu sync.Mutex
	var nextConcurrentID atomic.Int32
	nextConcurrentID.Store(500)
	var respMu sync.Mutex
	respChans := make(map[int]chan map[string]any)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			line, err := cli.reader.ReadString('\n')
			if err != nil {
				return
			}
			var resp map[string]any
			if err := json.Unmarshal([]byte(line), &resp); err != nil {
				return
			}
			id := int(resp["id"].(float64))
			respMu.Lock()
			ch := respChans[id]
			delete(respChans, id)
			respMu.Unlock()
			if ch != nil {
				ch <- resp
			}
		}
	}()

	callConcurrentTool := func(name string, args map[string]any) (string, bool) {
		id := int(nextConcurrentID.Add(1))
		ch := make(chan map[string]any, 1)
		respMu.Lock()
		respChans[id] = ch
		respMu.Unlock()

		msg := map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		}
		b, _ := json.Marshal(msg)
		b = append(b, '\n')
		writeMu.Lock()
		_, err := inW.Write(b)
		writeMu.Unlock()
		if err != nil {
			t.Fatalf("write concurrent %s: %v", name, err)
		}
		resp := <-ch
		if errObj, hasErr := resp["error"]; hasErr {
			t.Fatalf("concurrent %s JSON-RPC error: %v", name, errObj)
		}
		res := resp["result"].(map[string]any)
		isErr, _ := res["isError"].(bool)
		text := res["content"].([]any)[0].(map[string]any)["text"].(string)
		return text, isErr
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if out, isErr := callConcurrentTool("todo", map[string]any{
			"workspaceRoot": repoA,
			"action":        "write",
			"tasks":         []map[string]any{{"title": "RepoA Task", "status": "in_progress"}},
		}); isErr {
			t.Errorf("repoA todo write failed: %s", out)
			return
		}
		startOut, isErr := callConcurrentTool("odd_review_start", map[string]any{
			"workspaceRoot": repoA,
			"lenses":        []string{"risk"},
			"lensesReason":  "repoA concurrent review",
		})
		if isErr {
			t.Errorf("repoA odd_review_start failed: %s", startOut)
			return
		}
		var sr rdd.StartResult
		if err := json.Unmarshal([]byte(startOut), &sr); err != nil {
			t.Errorf("unmarshal repoA start: %v", err)
			return
		}
		if out, isErr := callConcurrentTool("odd_review_consent", map[string]any{
			"workspaceRoot":  repoA,
			"lineageId":      sr.LineageID,
			"answer":         "granted",
			"consentBinding": sr.ConsentBinding,
		}); isErr {
			t.Errorf("repoA odd_review_consent failed: %s", out)
			return
		}
		if out, isErr := callConcurrentTool("odd_review_run_lenses", map[string]any{
			"workspaceRoot": repoA,
			"lineageId":     sr.LineageID,
		}); isErr || !strings.Contains(out, `"submittedToLineage": true`) {
			t.Errorf("repoA odd_review_run_lenses unexpected (err=%v): %s", isErr, out)
			return
		}
		if out, isErr := callConcurrentTool("odd_review_ack", map[string]any{
			"workspaceRoot": repoA,
			"lineageId":     sr.LineageID,
		}); isErr || !strings.Contains(out, rdd.AuthorityBurned) {
			t.Errorf("repoA odd_review_ack unexpected (err=%v): %s", isErr, out)
		}
	}()
	go func() {
		defer wg.Done()
		if out, isErr := callConcurrentTool("todo", map[string]any{
			"workspaceRoot": repoB,
			"action":        "write",
			"tasks":         []map[string]any{{"title": "RepoB Task", "status": "pending"}},
		}); isErr {
			t.Errorf("repoB todo write failed: %s", out)
			return
		}
		if out, isErr := callConcurrentTool("odd_review_mode", map[string]any{
			"workspaceRoot": repoB,
			"action":        "disable",
		}); isErr || !strings.Contains(out, `"rddEnabled": false`) {
			t.Errorf("repoB odd_review_mode disable unexpected (err=%v): %s", isErr, out)
			return
		}
		if out, isErr := callConcurrentTool("odd_external_profiles", map[string]any{
			"workspaceRoot": repoB,
		}); isErr || !strings.Contains(out, `"activeProfile": "agy-oauth"`) {
			t.Errorf("repoB odd_external_profiles unexpected (err=%v): %s", isErr, out)
		}
	}()
	wg.Wait()

	// Verify repoA and repoB state stayed completely independent.
	todoA, isErr := callConcurrentTool("todo", map[string]any{"workspaceRoot": repoA, "action": "list"})
	if isErr || !strings.Contains(todoA, "RepoA Task") || strings.Contains(todoA, "RepoB Task") {
		t.Fatalf("repoA todo contaminated (err=%v): %s", isErr, todoA)
	}
	todoB, isErr := callConcurrentTool("todo", map[string]any{"workspaceRoot": repoB, "action": "list"})
	if isErr || !strings.Contains(todoB, "RepoB Task") || strings.Contains(todoB, "RepoA Task") {
		t.Fatalf("repoB todo contaminated (err=%v): %s", isErr, todoB)
	}
	modeA, isErr := callConcurrentTool("odd_review_mode", map[string]any{"workspaceRoot": repoA, "action": "status"})
	if isErr || !strings.Contains(modeA, `"rddEnabled": true`) {
		t.Fatalf("repoA rddEnabled should still be true (err=%v): %s", isErr, modeA)
	}

	_ = inW.Close()
	<-readDone
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}

	// 2. initialize with rootUri when Workspace: "/" adopts repoA as defaultRoot.
	spacedDir := filepath.Join(t.TempDir(), "my repo")
	if err := os.MkdirAll(spacedDir, 0o755); err != nil {
		t.Fatalf("mkdir spacedDir: %v", err)
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test User"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = spacedDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(spacedDir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	cmdAdd := exec.Command("git", "add", "a.txt")
	cmdAdd.Dir = spacedDir
	if out, err := cmdAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, string(out))
	}
	cmdCommit := exec.Command("git", "commit", "-m", "init")
	cmdCommit.Dir = spacedDir
	if out, err := cmdCommit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, string(out))
	}
	if err := os.WriteFile(filepath.Join(spacedDir, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatalf("edit a.txt: %v", err)
	}

	cliAdopt, inWAdopt, doneAdopt, cancelAdopt := startServer("/")
	defer cancelAdopt()
	encodedURI := "file://" + strings.ReplaceAll(spacedDir, " ", "%20")
	if resp := cliAdopt.call("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"rootUri":         encodedURI,
	}); resp["error"] != nil {
		t.Fatalf("initialize(rootUri) error: %v", resp["error"])
	}
	cliAdopt.notify("notifications/initialized", map[string]any{})
	adoptedOut, adoptedErr := cliAdopt.callTool("odd_review_assess", map[string]any{})
	if adoptedErr || !strings.Contains(adoptedOut, `"reviewDue":`) {
		t.Fatalf("expected odd_review_assess({}) after rootUri adoption to succeed, got err=%v out=%s", adoptedErr, adoptedOut)
	}
	_ = inWAdopt.Close()
	if err := <-doneAdopt; err != nil {
		t.Fatalf("Serve adopt error: %v", err)
	}

	// 3. PRESERVE: initialize rootUri MUST NOT override an already-valid non-root defaultRoot,
	// while explicit workspaceRoot still routes to repoB.
	cliKeep, inWKeep, doneKeep, cancelKeep := startServer(repoA)
	defer cancelKeep()
	if resp := cliKeep.call("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"rootUri":         "file://" + repoB,
	}); resp["error"] != nil {
		t.Fatalf("initialize(non-root) error: %v", resp["error"])
	}
	cliKeep.notify("notifications/initialized", map[string]any{})
	// Omitting workspaceRoot must still read repoA (rddEnabled: true), NOT repoB (rddEnabled: false).
	keepOut, keepErr := cliKeep.callTool("odd_review_mode", map[string]any{"action": "status"})
	if keepErr || !strings.Contains(keepOut, `"rddEnabled": true`) {
		t.Fatalf("non-root server defaultRoot overridden by rootUri! err=%v out=%s", keepErr, keepOut)
	}
	// Explicit workspaceRoot routes to repoB even when defaultRoot is repoA.
	explicitBOut, explicitBErr := cliKeep.callTool("odd_review_mode", map[string]any{
		"workspaceRoot": repoB,
		"action":        "status",
	})
	if explicitBErr || !strings.Contains(explicitBOut, `"rddEnabled": false`) {
		t.Fatalf("explicit workspaceRoot(repoB) unexpected (err=%v): %s", explicitBErr, explicitBOut)
	}
	_ = inWKeep.Close()
	if err := <-doneKeep; err != nil {
		t.Fatalf("Serve keep error: %v", err)
	}

	// 4. initialize rootPath and workspaceFolders[0].uri adoption + root/sensitive rejection.
	cliWF, inWWF, doneWF, cancelWF := startServer("/")
	defer cancelWF()
	if resp := cliWF.call("initialize", map[string]any{
		"protocolVersion":  "2024-11-05",
		"rootUri":          "file:///",
		"workspaceFolders": []map[string]any{{"uri": "file://" + repoA}},
	}); resp["error"] != nil {
		t.Fatalf("initialize(workspaceFolders) error: %v", resp["error"])
	}
	cliWF.notify("notifications/initialized", map[string]any{})
	if out, isErr := cliWF.callTool("odd_review_mode", map[string]any{"action": "status"}); isErr || !strings.Contains(out, `"rddEnabled": true`) {
		t.Fatalf("workspaceFolders adoption failed (err=%v): %s", isErr, out)
	}
	_ = inWWF.Close()
	if err := <-doneWF; err != nil {
		t.Fatalf("Serve wf error: %v", err)
	}

	cliRP, inWRP, doneRP, cancelRP := startServer("/")
	defer cancelRP()
	if resp := cliRP.call("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"rootPath":        repoB,
	}); resp["error"] != nil {
		t.Fatalf("initialize(rootPath) error: %v", resp["error"])
	}
	cliRP.notify("notifications/initialized", map[string]any{})
	if out, isErr := cliRP.callTool("odd_review_mode", map[string]any{"action": "status"}); isErr || !strings.Contains(out, `"rddEnabled": false`) {
		t.Fatalf("rootPath adoption failed (err=%v): %s", isErr, out)
	}
	_ = inWRP.Close()
	if err := <-doneRP; err != nil {
		t.Fatalf("Serve rp error: %v", err)
	}

	// Sensitive rootUri during initialize must NOT be adopted.
	cliSens, inWSens, doneSens, cancelSens := startServer("/")
	defer cancelSens()
	if resp := cliSens.call("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"rootUri":         "file://" + filepath.Join(fakeHome, ".ssh"),
	}); resp["error"] != nil {
		t.Fatalf("initialize(sensitive) error: %v", resp["error"])
	}
	cliSens.notify("notifications/initialized", map[string]any{})
	if out, isErr := cliSens.callTool("odd_review_assess", map[string]any{}); !isErr || !strings.Contains(out, "workspaceRoot") {
		t.Fatalf("expected sensitive rootUri not to be adopted, got err=%v out=%s", isErr, out)
	}
	_ = inWSens.Close()
	if err := <-doneSens; err != nil {
		t.Fatalf("Serve sens error: %v", err)
	}
}

func TestMCPWorkspaceRootRejectsCaseVariedSensitiveDirsOnCaseInsensitiveFS(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	for _, credDir := range []string{
		filepath.Join(fakeHome, ".config", "odd-agy"),
		filepath.Join(fakeHome, ".gemini"),
		filepath.Join(fakeHome, ".ssh"),
		filepath.Join(fakeHome, ".ssh", "nested"),
	} {
		if err := os.MkdirAll(credDir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", credDir, err)
		}
	}

	startServer := func() (*Server, *rpcClient, *io.PipeWriter, chan error, context.CancelFunc) {
		server := NewServer(ServerConfig{Workspace: "/"})
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- server.Serve(ctx, inR, outW)
			_ = outW.Close()
		}()
		cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
		return server, cli, inW, done, cancel
	}

	cases := []struct {
		name string
		path string
	}{
		{"upper_ssh", filepath.Join(fakeHome, ".SSH")},
		{"upper_ssh_nested", filepath.Join(fakeHome, ".SSH", "nested")},
		{"mixed_gemini", filepath.Join(fakeHome, ".Gemini")},
		{"upper_config_odd_agy", filepath.Join(fakeHome, ".CONFIG", "ODD-AGY")},
		{"lower_system", "/system"},
		{"lower_library", "/library"},
		{"mixed_private_etc", "/private/ETC"},
	}

	_, cli, inW, done, cancel := startServer()
	defer cancel()
	if resp := cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"}); resp["error"] != nil {
		t.Fatalf("initialize error: %v", resp["error"])
	}
	cli.notify("notifications/initialized", map[string]any{})

	for _, tc := range cases {
		info, statErr := os.Stat(tc.path)
		existsOnFS := statErr == nil && info.IsDir()
		if (runtime.GOOS == "darwin" || runtime.GOOS == "windows") && strings.HasPrefix(tc.path, fakeHome) && !existsOnFS {
			t.Logf("%s: case-varied home dir %q did not stat on this filesystem (%v)", tc.name, tc.path, statErr)
		}

		// 1. Direct workspaceRoot argument on tool call.
		out, isErr := cli.callTool("odd_review_assess", map[string]any{"workspaceRoot": tc.path})
		if !isErr {
			t.Fatalf("%s: workspaceRoot %q unexpectedly succeeded: %s", tc.name, tc.path, out)
		}
		if existsOnFS && !strings.Contains(out, "targets restricted directory") {
			t.Fatalf("%s: workspaceRoot %q failed with %q, want restricted directory rejection", tc.name, tc.path, out)
		}

		// 2. initialize rootUri must not adopt case-varied sensitive directory.
		_, cliInit, inWInit, doneInit, cancelInit := startServer()
		if resp := cliInit.call("initialize", map[string]any{
			"protocolVersion": "2024-11-05",
			"rootUri":         "file://" + tc.path,
		}); resp["error"] != nil {
			cancelInit()
			t.Fatalf("%s: initialize(rootUri) error: %v", tc.name, resp["error"])
		}
		cliInit.notify("notifications/initialized", map[string]any{})
		assessOut, assessErr := cliInit.callTool("odd_review_assess", map[string]any{})
		if !assessErr || !strings.Contains(assessOut, "workspaceRoot") {
			cancelInit()
			t.Fatalf("%s: initialize(rootUri=%q) unexpectedly adopted sensitive path: err=%v out=%s", tc.name, tc.path, assessErr, assessOut)
		}
		_ = inWInit.Close()
		cancelInit()
		if err := <-doneInit; err != nil && err != context.Canceled {
			t.Fatalf("%s: Serve error: %v", tc.name, err)
		}
	}

	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPWorkspaceCacheKeyNormalizesCaseInsensitiveOS(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "MixedCaseRepo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test User"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	for _, args := range [][]string{{"add", "main.go"}, {"commit", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	lowerRepo := filepath.Join(parent, "mixedcaserepo")
	upperRepo := filepath.Join(parent, "MIXEDCASEREPO")

	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skip("case-varied path cache test applies to darwin/windows")
	}

	infoL, errL := os.Stat(lowerRepo)
	infoU, errU := os.Stat(upperRepo)
	if errL != nil || errU != nil || !os.SameFile(infoL, infoU) {
		t.Skipf("filesystem is case-sensitive (errL=%v errU=%v)", errL, errU)
	}

	server := NewServer(ServerConfig{Workspace: "/"})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	if resp := cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"}); resp["error"] != nil {
		t.Fatalf("initialize error: %v", resp["error"])
	}
	cli.notify("notifications/initialized", map[string]any{})

	// Write todo using lowerRepo, read using upperRepo.
	if out, isErr := cli.callTool("todo", map[string]any{
		"workspaceRoot": lowerRepo,
		"action":        "write",
		"tasks":         []map[string]any{{"title": "SharedCacheTask", "status": "in_progress"}},
	}); isErr {
		t.Fatalf("todo write(lowerRepo) failed: %s", out)
	}
	listOut, isErr := cli.callTool("todo", map[string]any{
		"workspaceRoot": upperRepo,
		"action":        "list",
	})
	if isErr || !strings.Contains(listOut, "SharedCacheTask") {
		t.Fatalf("todo list(upperRepo) unexpected (err=%v): %s", isErr, listOut)
	}

	server.wsMu.Lock()
	cacheLen := len(server.workspaces)
	server.wsMu.Unlock()
	if cacheLen != 1 {
		t.Fatalf("len(server.workspaces) = %d, want 1 (case-varied paths must share cache entry)", cacheLen)
	}

	wsLower, err := server.resolveWorkspace(lowerRepo)
	if err != nil {
		t.Fatalf("resolveWorkspace(lowerRepo): %v", err)
	}
	wsUpper, err := server.resolveWorkspace(upperRepo)
	if err != nil {
		t.Fatalf("resolveWorkspace(upperRepo): %v", err)
	}
	if wsLower != wsUpper {
		t.Fatalf("expected identical *workspaceServices pointer for %q and %q", lowerRepo, upperRepo)
	}

	// PRESERVE: distinct repo still gets its own cache entry.
	otherRepo := initMCPRepo(t)
	if out, isErr := cli.callTool("odd_review_mode", map[string]any{
		"workspaceRoot": otherRepo,
		"action":        "status",
	}); isErr {
		t.Fatalf("odd_review_mode(otherRepo) failed: %s", out)
	}
	server.wsMu.Lock()
	cacheLenAfter := len(server.workspaces)
	server.wsMu.Unlock()
	if cacheLenAfter != 2 {
		t.Fatalf("len(server.workspaces) = %d, want 2 after distinct repo", cacheLenAfter)
	}

	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPExternalRunContinueStatusBoundedWaitChunking(t *testing.T) {
	runGate := make(chan struct{})
	contGate := make(chan struct{})
	var callNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			select {
			case <-runGate:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "c1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "run finished", "reasoning_content": "ok"},
					"finish_reason": "stop",
				}},
			})
			return
		}
		select {
		case <-contGate:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "c2", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "continue finished", "reasoning_content": "ok2"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})
	server.SetWaitTimeout(40 * time.Millisecond)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	// Verify waitSeconds schema properties are exposed.
	listResp := cli.call("tools/list", map[string]any{})
	toolsRaw := listResp["result"].(map[string]any)["tools"].([]any)
	byName := make(map[string]map[string]any)
	for _, raw := range toolsRaw {
		obj := raw.(map[string]any)
		byName[obj["name"].(string)] = obj
	}
	for _, toolName := range []string{"odd_external_run", "odd_external_continue", "odd_external_status", "odd_review_run_lenses"} {
		props := byName[toolName]["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if _, ok := props["waitSeconds"]; !ok {
			t.Fatalf("%s inputSchema missing waitSeconds property", toolName)
		}
	}

	// Negative waitSeconds is rejected.
	if negOut, negErr := cli.callTool("odd_external_run", map[string]any{
		"role":        "verify",
		"task":        "Verify main.go",
		"waitSeconds": -1,
	}); !negErr || !strings.Contains(negOut, "waitSeconds") {
		t.Fatalf("expected negative waitSeconds error, got err=%v out=%s", negErr, negOut)
	}

	// 1. odd_external_run exceeds 40ms waitTimeout -> returns running without cancelling background task.
	runOut, isErr := cli.callTool("odd_external_run", map[string]any{
		"role": "verify",
		"task": "Verify main.go",
	})
	if isErr {
		t.Fatalf("odd_external_run failed: %s", runOut)
	}
	var runObj struct {
		TaskID     string `json:"taskId"`
		Status     string `json:"status"`
		NextAction string `json:"nextAction"`
	}
	if err := json.Unmarshal([]byte(runOut), &runObj); err != nil {
		t.Fatalf("unmarshal runOut: %v", err)
	}
	if runObj.Status != "running" || runObj.TaskID == "" || !strings.Contains(runObj.NextAction, "odd_external_status") {
		t.Fatalf("unexpected running odd_external_run response: %s", runOut)
	}

	// 2. odd_external_status without waitSeconds returns immediate running status.
	stNowOut, isErr := cli.callTool("odd_external_status", map[string]any{"taskId": runObj.TaskID})
	if isErr {
		t.Fatalf("odd_external_status failed: %s", stNowOut)
	}
	if !strings.Contains(stNowOut, `"status": "running"`) || !strings.Contains(stNowOut, "odd_external_status") {
		t.Fatalf("expected immediate running status with nextAction, got: %s", stNowOut)
	}

	// 3. Continuing a running task is rejected cleanly.
	if earlyContOut, earlyContErr := cli.callTool("odd_external_continue", map[string]any{
		"taskId": runObj.TaskID,
		"prompt": "too soon",
	}); !earlyContErr {
		t.Fatalf("expected odd_external_continue on running task to fail, got: %s", earlyContOut)
	}

	// 4. Release background run and wait via odd_external_status(waitSeconds: 200 -> clamped to 120s).
	close(runGate)
	stDoneOut, isErr := cli.callTool("odd_external_status", map[string]any{
		"taskId":      runObj.TaskID,
		"waitSeconds": 200,
	})
	if isErr || !strings.Contains(stDoneOut, `"status": "completed"`) || !strings.Contains(stDoneOut, "run finished") {
		t.Fatalf("odd_external_status(waitSeconds) unexpected (err=%v): %s", isErr, stDoneOut)
	}

	// 5. odd_external_continue bounded wait + polling via odd_external_status.
	contOut, isErr := cli.callTool("odd_external_continue", map[string]any{
		"taskId": runObj.TaskID,
		"prompt": "Follow up",
	})
	if isErr {
		t.Fatalf("odd_external_continue failed: %s", contOut)
	}
	if !strings.Contains(contOut, `"status": "running"`) || !strings.Contains(contOut, "odd_external_status") {
		t.Fatalf("expected running odd_external_continue response, got: %s", contOut)
	}
	close(contGate)
	contDoneOut, isErr := cli.callTool("odd_external_status", map[string]any{
		"taskId":      runObj.TaskID,
		"waitSeconds": 2,
	})
	if isErr || !strings.Contains(contDoneOut, `"status": "completed"`) || !strings.Contains(contDoneOut, "continue finished") {
		t.Fatalf("odd_external_status after continue unexpected (err=%v): %s", isErr, contDoneOut)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPReviewRunLensesChunkedAttachmentZeroDuplicatesAndFinishBetweenPolls(t *testing.T) {
	var gateMu sync.Mutex
	activeGate := make(chan struct{})
	var initialCalls atomic.Int32
	var emitBlocker atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		msgs := payload["messages"].([]any)
		var toolCount int
		for _, rawM := range msgs {
			if rawM.(map[string]any)["role"] == "tool" {
				toolCount++
			}
		}

		w.Header().Set("Content-Type", "application/json")
		switch toolCount {
		case 0:
			initialCalls.Add(1)
			gateMu.Lock()
			gate := activeGate
			gateMu.Unlock()
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "l1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading scope",
						"tool_calls": []map[string]any{{
							"id":   "call_scope",
							"type": "function",
							"function": map[string]any{
								"name":      "read_review_scope",
								"arguments": `{"cursor":0}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 1:
			argsJSON := `{"findings":[]}`
			if emitBlocker.Load() {
				argsJSON = `{"findings":[{"id":"BLK-1","severity":"SEVERE","causality":"candidate","location":"main.go:3","claim":"needs fix"}]}`
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "l2", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "submitting",
						"tool_calls": []map[string]any{{
							"id":   "call_submit",
							"type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": argsJSON,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "l3", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "done",
						"reasoning_content": "done",
					},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(12) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})
	server.SetWaitTimeout(35 * time.Millisecond)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	// Subtest A: Attach while in flight with zero duplicate LLM calls.
	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk", "reliability"},
		"lensesReason": "verify chunked batch attachment",
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startA rdd.StartResult
	_ = json.Unmarshal([]byte(startOut), &startA)
	_, _ = cli.callTool("odd_review_consent", map[string]any{"lineageId": startA.LineageID, "answer": "granted", "consentBinding": startA.ConsentBinding})

	poll1Out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startA.LineageID,
		"lenses":    []string{"risk"},
	})
	if isErr {
		t.Fatalf("poll 1 failed: %s", poll1Out)
	}
	var poll1 struct {
		Status              string   `json:"status"`
		RunningLenses       []string `json:"runningLenses"`
		NativeLensesPending []string `json:"nativeLensesPending"`
		NextAction          string   `json:"nextAction"`
	}
	if err := json.Unmarshal([]byte(poll1Out), &poll1); err != nil {
		t.Fatalf("unmarshal poll1: %v\n%s", err, poll1Out)
	}
	if poll1.Status != "running" || len(poll1.RunningLenses) != 1 || poll1.RunningLenses[0] != "risk" {
		t.Fatalf("poll1 = %+v, want status=running runningLenses=[risk]", poll1)
	}
	if len(poll1.NativeLensesPending) != 0 {
		t.Fatalf("poll1 nativeLensesPending must be empty while running, got %v", poll1.NativeLensesPending)
	}
	if !strings.Contains(poll1.NextAction, "odd_review_run_lenses") {
		t.Fatalf("poll1 nextAction missing odd_review_run_lenses: %q", poll1.NextAction)
	}

	// Conflicting lens subset while active batch is running is rejected.
	if conflictOut, conflictErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startA.LineageID,
		"lenses":    []string{"reliability"},
	}); !conflictErr {
		t.Fatalf("expected conflicting subset while batch active to fail, got: %s", conflictOut)
	}

	// Re-calling with waitSeconds=0 attaches without spawning duplicates.
	poll2Out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId":   startA.LineageID,
		"waitSeconds": 0,
	})
	if isErr || !strings.Contains(poll2Out, `"status": "running"`) {
		t.Fatalf("poll2(waitSeconds=0) unexpected (err=%v): %s", isErr, poll2Out)
	}
	if got := initialCalls.Load(); got != 1 {
		t.Fatalf("expected 1 initial LLM call (zero duplicates), got %d", got)
	}

	// Release risk lens and attach with waitSeconds=2 to collect completion.
	close(activeGate)
	poll3Out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId":   startA.LineageID,
		"waitSeconds": 2,
	})
	if isErr {
		t.Fatalf("poll3 failed: %s", poll3Out)
	}
	if !strings.Contains(poll3Out, `"status": "completed"`) || !strings.Contains(poll3Out, `"submittedToLineage": true`) {
		t.Fatalf("poll3 unexpected: %s", poll3Out)
	}
	if got := initialCalls.Load(); got != 1 {
		t.Fatalf("expected still 1 initial LLM call, got %d", got)
	}

	// Finish reliability and ack startA so we can start Subtest B cleanly.
	if out, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": startA.LineageID, "role": "reliability", "findings": []any{},
	}); isErr {
		t.Fatalf("submit reliability failed: %s", out)
	}
	if _, isErr := cli.callTool("odd_review_ack", map[string]any{"lineageId": startA.LineageID}); isErr {
		t.Fatal("ack startA failed")
	}

	// Subtest B: Lenses finish BETWEEN Poll 1 and Poll 2 (lineage already approved_pending_ack before Poll 2).
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(13) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go v2: %v", err)
	}
	gateMu.Lock()
	activeGate = make(chan struct{})
	gateMu.Unlock()
	initialCalls.Store(0)

	startBOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk", "reliability"},
		"lensesReason": "verify finish-between-polls attachment",
	})
	if isErr {
		t.Fatalf("odd_review_start B failed: %s", startBOut)
	}
	var startB rdd.StartResult
	_ = json.Unmarshal([]byte(startBOut), &startB)
	_, _ = cli.callTool("odd_review_consent", map[string]any{"lineageId": startB.LineageID, "answer": "granted", "consentBinding": startB.ConsentBinding})

	pollB1Out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startB.LineageID,
	})
	if isErr || !strings.Contains(pollB1Out, `"status": "running"`) {
		t.Fatalf("pollB1 unexpected (err=%v): %s", isErr, pollB1Out)
	}

	// Release gate and wait until rdd_status has ALREADY transitioned to approved_pending_ack before Poll 2!
	gateMu.Lock()
	close(activeGate)
	gateMu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stOut, stErr := cli.callTool("odd_review_status", map[string]any{"lineageId": startB.LineageID})
		if !stErr && strings.Contains(stOut, rdd.StatusApprovedPending) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	pollB2Out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startB.LineageID,
	})
	if isErr {
		t.Fatalf("pollB2 after completion between polls failed: %s", pollB2Out)
	}
	var pollB2 struct {
		Status         string `json:"status"`
		ExecutedLenses []struct {
			Lens               string `json:"lens"`
			SubmittedToLineage bool   `json:"submittedToLineage"`
			FallbackToNative   bool   `json:"fallbackToNative"`
		} `json:"executedLenses"`
		NativeLensesPending []string          `json:"nativeLensesPending"`
		ReviewStatus        rdd.LineageStatus `json:"reviewStatus"`
	}
	if err := json.Unmarshal([]byte(pollB2Out), &pollB2); err != nil {
		t.Fatalf("unmarshal pollB2: %v\n%s", err, pollB2Out)
	}
	if pollB2.Status != "completed" || len(pollB2.ExecutedLenses) != 2 || pollB2.ReviewStatus.Status != rdd.StatusApprovedPending {
		t.Fatalf("pollB2 = %+v, want completed with 2 executed lenses and approved_pending_ack", pollB2)
	}
	for _, ex := range pollB2.ExecutedLenses {
		if !ex.SubmittedToLineage || ex.FallbackToNative {
			t.Fatalf("pollB2 unexpected lens entry: %+v", ex)
		}
	}
	if got := initialCalls.Load(); got != 2 {
		t.Fatalf("expected 2 initial calls for Subtest B, got %d", got)
	}
	if _, isErr := cli.callTool("odd_review_ack", map[string]any{"lineageId": startB.LineageID}); isErr {
		t.Fatal("ack startB failed")
	}

	// Subtest C: Fresh batch starts after odd_review_apply_correction advances to revision 2.
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(14) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go v3: %v", err)
	}
	emitBlocker.Store(true)
	initialCalls.Store(0)
	startCOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "verify fresh batch on revision 2",
	})
	if isErr {
		t.Fatalf("odd_review_start C failed: %s", startCOut)
	}
	var startC rdd.StartResult
	_ = json.Unmarshal([]byte(startCOut), &startC)
	_, _ = cli.callTool("odd_review_consent", map[string]any{"lineageId": startC.LineageID, "answer": "granted", "consentBinding": startC.ConsentBinding})

	if out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId":   startC.LineageID,
		"waitSeconds": 2,
	}); isErr || !strings.Contains(out, rdd.StatusCollectingRefuter) {
		t.Fatalf("rev1 run_lenses unexpected (err=%v): %s", isErr, out)
	}
	if out, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": startC.LineageID,
		"role":      "review-refuter",
		"refuterVerdicts": []map[string]any{{
			"findingId": "BLK-1", "verdict": "uphold", "rationale": "confirmed",
		}},
	}); isErr || !strings.Contains(out, rdd.StatusCorrectionReq) {
		t.Fatalf("refuter submit unexpected (err=%v): %s", isErr, out)
	}
	if out, isErr := cli.callTool("odd_review_apply_correction", map[string]any{
		"lineageId": startC.LineageID,
	}); isErr || !strings.Contains(out, `"revision": 2`) {
		t.Fatalf("apply_correction unexpected (err=%v): %s", isErr, out)
	}

	// Revision 2 starts a fresh batch cleanly.
	emitBlocker.Store(false)
	gateMu.Lock()
	activeGate = make(chan struct{})
	gateMu.Unlock()

	rev2Poll1, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startC.LineageID,
	})
	if isErr || !strings.Contains(rev2Poll1, `"status": "running"`) {
		t.Fatalf("rev2 poll1 unexpected (err=%v): %s", isErr, rev2Poll1)
	}
	gateMu.Lock()
	close(activeGate)
	gateMu.Unlock()

	rev2Poll2, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId":   startC.LineageID,
		"waitSeconds": 2,
	})
	if isErr || !strings.Contains(rev2Poll2, `"status": "completed"`) || !strings.Contains(rev2Poll2, rdd.StatusApprovedPending) {
		t.Fatalf("rev2 poll2 unexpected (err=%v): %s", isErr, rev2Poll2)
	}
	if got := initialCalls.Load(); got != 2 {
		t.Fatalf("expected 2 initial LLM calls across rev1 and rev2, got %d", got)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPReviewRunLensesAllSyncStartRunFailureWithZeroWaitAndEOFTeardown(t *testing.T) {
	t.Run("all synchronous StartRun failures with waitSeconds=0 return completed immediately without dead batch", func(t *testing.T) {
		repo := initMCPRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(99) }\n"), 0o644); err != nil {
			t.Fatalf("write main.go: %v", err)
		}

		profiles := config.DefaultProfilesConfig()
		profiles.ActiveProfile = "deepseek-hybrid"
		if err := config.SaveProfiles(repo, profiles); err != nil {
			t.Fatalf("SaveProfiles: %v", err)
		}

		server := NewServer(ServerConfig{
			Workspace: repo,
			LookupEnv: func(k string) (string, bool) {
				if k == "DEEPSEEK_API_KEY" {
					return "ds-secret", true
				}
				return "", false
			},
		})
		server.SetWaitTimeout(20 * time.Millisecond)

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		serveDone := make(chan error, 1)
		go func() {
			serveDone <- server.Serve(ctx, inR, outW)
			_ = outW.Close()
		}()

		cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
		_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
		cli.notify("notifications/initialized", map[string]any{})

		startOut, isErr := cli.callTool("odd_review_start", map[string]any{
			"lenses":       []string{"risk"},
			"lensesReason": "verify all-sync-StartRun failure with waitSeconds=0",
		})
		if isErr {
			t.Fatalf("odd_review_start failed: %s", startOut)
		}
		var startRes rdd.StartResult
		_ = json.Unmarshal([]byte(startOut), &startRes)
		if _, isErr := cli.callTool("odd_review_consent", map[string]any{
			"lineageId":      startRes.LineageID,
			"answer":         "granted",
			"consentBinding": startRes.ConsentBinding,
		}); isErr {
			t.Fatal("odd_review_consent failed")
		}

		// Force ws.runner.StartRun to fail synchronously inside saveTask by placing a file at .git/odd-agy/tasks.
		tasksBlocker := filepath.Join(repo, ".git", "odd-agy", "tasks")
		if err := os.MkdirAll(filepath.Dir(tasksBlocker), 0o755); err != nil {
			t.Fatalf("mkdir odd-agy: %v", err)
		}
		if err := os.WriteFile(tasksBlocker, []byte("blocker"), 0o600); err != nil {
			t.Fatalf("write tasks blocker: %v", err)
		}

		// Loop 10x to catch any scheduling race between coordinator goroutine and select.
		for i := 0; i < 10; i++ {
			out, callErr := cli.callTool("odd_review_run_lenses", map[string]any{
				"lineageId":   startRes.LineageID,
				"waitSeconds": 0,
			})
			if callErr {
				t.Fatalf("iter %d: odd_review_run_lenses returned error: %s", i, out)
			}
			var res struct {
				Status              string   `json:"status"`
				RunningLenses       []string `json:"runningLenses"`
				NativeLensesPending []string `json:"nativeLensesPending"`
				ExecutedLenses      []struct {
					Lens             string `json:"lens"`
					Status           string `json:"status"`
					FallbackToNative bool   `json:"fallbackToNative"`
				} `json:"executedLenses"`
			}
			if err := json.Unmarshal([]byte(out), &res); err != nil {
				t.Fatalf("iter %d: unmarshal error: %v\n%s", i, err, out)
			}
			if res.Status != "completed" {
				t.Fatalf("iter %d: status = %q, want completed (out=%s)", i, res.Status, out)
			}
			if len(res.RunningLenses) != 0 {
				t.Fatalf("iter %d: runningLenses = %v, want empty", i, res.RunningLenses)
			}
			if len(res.NativeLensesPending) != 1 || res.NativeLensesPending[0] != "review-risk" {
				t.Fatalf("iter %d: nativeLensesPending = %v, want [review-risk]", i, res.NativeLensesPending)
			}
			if len(res.ExecutedLenses) != 1 || !res.ExecutedLenses[0].FallbackToNative || res.ExecutedLenses[0].Status != "failed" {
				t.Fatalf("iter %d: executedLenses = %+v, want 1 failed fallbackToNative", i, res.ExecutedLenses)
			}
		}

		// Verify no dead batch was left in ws.lensBatches.
		ws, err := server.resolveWorkspace(repo)
		if err != nil {
			t.Fatalf("resolveWorkspace: %v", err)
		}
		ws.batchMu.Lock()
		_, hasDeadBatch := ws.lensBatches[startRes.LineageID]
		ws.batchMu.Unlock()
		if hasDeadBatch {
			t.Fatalf("expected no dead batch remaining in ws.lensBatches for %s", startRes.LineageID)
		}

		_ = inW.Close()
		if err := <-serveDone; err != nil {
			t.Fatalf("Serve error: %v", err)
		}
	})

	t.Run("EOF Serve shutdown cancels and awaits in-flight background review lens coordinator", func(t *testing.T) {
		handlerStarted := make(chan struct{})
		handlerExited := make(chan struct{})
		testDone := make(chan struct{})
		var startOnce sync.Once
		var exitOnce sync.Once

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			startOnce.Do(func() { close(handlerStarted) })
			defer exitOnce.Do(func() { close(handlerExited) })
			select {
			case <-r.Context().Done():
			case <-testDone:
			}
		}))
		defer srv.Close()
		defer close(testDone)

		repo := initMCPRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(100) }\n"), 0o644); err != nil {
			t.Fatalf("write main.go: %v", err)
		}
		profiles := config.DefaultProfilesConfig()
		profiles.ActiveProfile = "deepseek-hybrid"
		ds := profiles.Providers["deepseek"]
		ds.BaseURL = srv.URL + "/v1"
		profiles.Providers["deepseek"] = ds
		if err := config.SaveProfiles(repo, profiles); err != nil {
			t.Fatalf("SaveProfiles: %v", err)
		}

		server := NewServer(ServerConfig{
			Workspace: repo,
			LookupEnv: func(k string) (string, bool) {
				if k == "DEEPSEEK_API_KEY" {
					return "ds-secret", true
				}
				return "", false
			},
		})
		server.SetWaitTimeout(20 * time.Millisecond)

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		serveDone := make(chan error, 1)
		go func() {
			serveDone <- server.Serve(ctx, inR, outW)
			_ = outW.Close()
		}()

		cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
		_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
		cli.notify("notifications/initialized", map[string]any{})

		startOut, isErr := cli.callTool("odd_review_start", map[string]any{
			"lenses":       []string{"risk"},
			"lensesReason": "verify EOF teardown awaits background lens",
		})
		if isErr {
			t.Fatalf("odd_review_start failed: %s", startOut)
		}
		var startRes rdd.StartResult
		_ = json.Unmarshal([]byte(startOut), &startRes)
		if _, isErr := cli.callTool("odd_review_consent", map[string]any{
			"lineageId":      startRes.LineageID,
			"answer":         "granted",
			"consentBinding": startRes.ConsentBinding,
		}); isErr {
			t.Fatal("odd_review_consent failed")
		}

		runOut, runErr := cli.callTool("odd_review_run_lenses", map[string]any{
			"lineageId": startRes.LineageID,
		})
		if runErr || !strings.Contains(runOut, `"status": "running"`) {
			t.Fatalf("odd_review_run_lenses unexpected (err=%v): %s", runErr, runOut)
		}
		var runRes struct {
			ExecutedLenses []struct {
				TaskID string `json:"taskId"`
			} `json:"executedLenses"`
		}
		if err := json.Unmarshal([]byte(runOut), &runRes); err != nil || len(runRes.ExecutedLenses) != 1 {
			t.Fatalf("unexpected executedLenses: %v (%s)", err, runOut)
		}
		taskID := runRes.ExecutedLenses[0].TaskID

		ws, err := server.resolveWorkspace(repo)
		if err != nil {
			t.Fatalf("resolveWorkspace: %v", err)
		}
		ws.batchMu.Lock()
		batch := ws.lensBatches[startRes.LineageID]
		ws.batchMu.Unlock()
		if batch == nil {
			t.Fatal("expected active lens batch before EOF")
		}

		<-handlerStarted

		_ = inW.Close()
		if err := <-serveDone; err != nil {
			t.Fatalf("Serve error on EOF: %v", err)
		}

		// Serve must have already cancelled and awaited both the runner task and the batch.allDone coordinator.
		select {
		case <-batch.allDone:
		default:
			t.Fatal("Serve returned on EOF before lens coordinator closed batch.allDone")
		}
		taskRec, err := ws.runner.Status(taskID)
		if err != nil || taskRec.Status != "failed" {
			t.Fatalf("expected persisted task %s to be failed before Serve returned, got (%+v, %v)", taskID, taskRec, err)
		}
		select {
		case <-handlerExited:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for background HTTP handler to observe client disconnect")
		}
	})
}

func TestMCPResolveWaitTimeoutClampsExtremeValues(t *testing.T) {
	t.Run("resolveWaitTimeout clamps before multiplying to prevent int64 overflow", func(t *testing.T) {
		defaultDur := 100 * time.Second
		intPtr := func(v int) *int { return &v }

		// PRESERVE existing cases
		if got, err := resolveWaitTimeout(nil, defaultDur); err != nil || got != defaultDur {
			t.Fatalf("resolveWaitTimeout(nil) = (%v, %v), want (%v, nil)", got, err, defaultDur)
		}
		if _, err := resolveWaitTimeout(intPtr(-1), defaultDur); err == nil {
			t.Fatal("resolveWaitTimeout(-1) expected error, got nil")
		}
		if got, err := resolveWaitTimeout(intPtr(0), defaultDur); err != nil || got != 0 {
			t.Fatalf("resolveWaitTimeout(0) = (%v, %v), want (0, nil)", got, err)
		}
		if got, err := resolveWaitTimeout(intPtr(42), defaultDur); err != nil || got != 42*time.Second {
			t.Fatalf("resolveWaitTimeout(42) = (%v, %v), want (42s, nil)", got, err)
		}
		if got, err := resolveWaitTimeout(intPtr(120), defaultDur); err != nil || got != maxMCPWaitTimeout {
			t.Fatalf("resolveWaitTimeout(120) = (%v, %v), want (%v, nil)", got, err, maxMCPWaitTimeout)
		}

		// Boundary & extreme overflow cases
		for _, tc := range []struct {
			name string
			secs int
		}{
			{"above_max_121", 121},
			{"shift_54", 1 << 54},
			{"max_int64", math.MaxInt64},
		} {
			got, err := resolveWaitTimeout(intPtr(tc.secs), defaultDur)
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", tc.name, err)
			}
			if got != maxMCPWaitTimeout {
				t.Fatalf("%s: resolveWaitTimeout(%d) = %v, want %v (overflowed negative=%v)", tc.name, tc.secs, got, maxMCPWaitTimeout, got < 0)
			}
		}
	})

	t.Run("odd_external_status waits cleanly when given math.MaxInt64 or 1<<54 waitSeconds", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			waitSeconds int
		}{
			{"shift_54", 1 << 54},
			{"max_int64", math.MaxInt64},
		} {
			t.Run(tc.name, func(t *testing.T) {
				gate := make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					select {
					case <-gate:
					case <-r.Context().Done():
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": "ov-1", "model": "deepseek-v4-pro",
						"choices": []map[string]any{{
							"index":         0,
							"message":       map[string]any{"role": "assistant", "content": "clamped ok", "reasoning_content": "ok"},
							"finish_reason": "stop",
						}},
					})
				}))
				defer srv.Close()

				repo := initMCPRepo(t)
				profiles := config.DefaultProfilesConfig()
				profiles.ActiveProfile = "deepseek-hybrid"
				ds := profiles.Providers["deepseek"]
				ds.BaseURL = srv.URL + "/v1"
				profiles.Providers["deepseek"] = ds
				if err := config.SaveProfiles(repo, profiles); err != nil {
					t.Fatalf("SaveProfiles: %v", err)
				}

				server := NewServer(ServerConfig{
					Workspace: repo,
					LookupEnv: func(k string) (string, bool) {
						if k == "DEEPSEEK_API_KEY" {
							return "ds-secret", true
						}
						return "", false
					},
				})
				server.SetWaitTimeout(15 * time.Millisecond)

				inR, inW := io.Pipe()
				outR, outW := io.Pipe()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				serveDone := make(chan error, 1)
				go func() {
					serveDone <- server.Serve(ctx, inR, outW)
					_ = outW.Close()
				}()

				cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
				_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
				cli.notify("notifications/initialized", map[string]any{})

				runOut, isErr := cli.callTool("odd_external_run", map[string]any{
					"role": "verify",
					"task": "Verify main.go",
				})
				if isErr {
					t.Fatalf("odd_external_run failed: %s", runOut)
				}
				var runObj struct {
					TaskID string `json:"taskId"`
					Status string `json:"status"`
				}
				if err := json.Unmarshal([]byte(runOut), &runObj); err != nil {
					t.Fatalf("unmarshal runOut: %v", err)
				}
				if runObj.Status != "running" {
					t.Fatalf("expected running after 15ms waitTimeout, got %s", runOut)
				}

				// Release the HTTP gate shortly after calling odd_external_status; if waitSeconds overflowed to
				// a negative duration, odd_external_status would skip waiting and immediately return "running".
				go func() {
					time.Sleep(30 * time.Millisecond)
					close(gate)
				}()

				stOut, stErr := cli.callTool("odd_external_status", map[string]any{
					"taskId":      runObj.TaskID,
					"waitSeconds": tc.waitSeconds,
				})
				if stErr {
					t.Fatalf("odd_external_status(%d) failed: %s", tc.waitSeconds, stOut)
				}
				if !strings.Contains(stOut, `"status": "completed"`) || !strings.Contains(stOut, "clamped ok") {
					t.Fatalf("odd_external_status(%d) did not clamp cleanly and wait for completion: %s", tc.waitSeconds, stOut)
				}

				_ = inW.Close()
				if err := <-serveDone; err != nil {
					t.Fatalf("Serve error: %v", err)
				}
			})
		}
	})
}

func TestMCPRDDParityUntrackedScopeForecastConsentBindingAbandonRecover(t *testing.T) {
	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(10) }\n"), 0o644); err != nil {
		t.Fatalf("edit main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "extra_a.go"), []byte("package main\nfunc extraA() {}\n"), 0o644); err != nil {
		t.Fatalf("write extra_a.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "extra_b.go"), []byte("package main\nfunc extraB() {}\n"), 0o644); err != nil {
		t.Fatalf("write extra_b.go: %v", err)
	}

	server := NewServer(ServerConfig{Workspace: repo})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	// 1. odd_review_assess reports untrackedFiles and respects untrackedScope="exclude" / "select".
	assessOut, isErr := cli.callTool("odd_review_assess", map[string]any{
		"untrackedScope": "exclude",
	})
	if isErr {
		t.Fatalf("odd_review_assess(exclude) failed: %s", assessOut)
	}
	var assessRes rdd.AssessResult
	if err := json.Unmarshal([]byte(assessOut), &assessRes); err != nil {
		t.Fatalf("unmarshal AssessResult: %v", err)
	}
	if len(assessRes.UntrackedFiles) != 2 || assessRes.UntrackedFiles[0] != "extra_a.go" || assessRes.UntrackedFiles[1] != "extra_b.go" {
		t.Fatalf("UntrackedFiles = %v, want [extra_a.go extra_b.go]", assessRes.UntrackedFiles)
	}
	if len(assessRes.ChangedPaths) != 1 || assessRes.ChangedPaths[0] != "main.go" {
		t.Fatalf("ChangedPaths with exclude = %v, want [main.go]", assessRes.ChangedPaths)
	}

	// Invalid untrackedScope fails cleanly.
	if _, badErr := cli.callTool("odd_review_assess", map[string]any{"untrackedScope": "bogus"}); !badErr {
		t.Fatal("expected error for invalid untrackedScope")
	}

	// 2. odd_review_start with untrackedScope="select" returns Forecast + ConsentBinding.
	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":            []string{"risk", "readability"},
		"lensesReason":      "test parity fields",
		"untrackedScope":    "select",
		"intendedUntracked": []string{"extra_a.go"},
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	if err := json.Unmarshal([]byte(startOut), &startRes); err != nil {
		t.Fatalf("unmarshal StartResult: %v", err)
	}
	if startRes.Forecast == nil || startRes.Forecast.EstimatedModelRuns != 2 || startRes.Forecast.Horizon != "bounded" {
		t.Fatalf("unexpected Forecast: %+v", startRes.Forecast)
	}
	if !strings.HasPrefix(startRes.ConsentBinding, "sha256:") {
		t.Fatalf("unexpected ConsentBinding: %q", startRes.ConsentBinding)
	}

	// Omitting consentBinding on a bound lineage (ConsentBinding != "") fails closed and leaves lineage JSON unchanged.
	boundPath := filepath.Join(repo, ".git", "odd-agy", "rdd", "lineages", startRes.LineageID+".json")
	origBoundBytes, err := os.ReadFile(boundPath)
	if err != nil {
		t.Fatalf("read bound lineage JSON: %v", err)
	}
	if out, badErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId": startRes.LineageID,
		"answer":    "granted",
	}); !badErr {
		t.Fatalf("expected error when omitting consentBinding on bound lineage, got: %s", out)
	}
	afterOmitBytes, err := os.ReadFile(boundPath)
	if err != nil {
		t.Fatalf("read bound lineage JSON after omitted consentBinding: %v", err)
	}
	if string(afterOmitBytes) != string(origBoundBytes) {
		t.Fatalf("omitting consentBinding mutated bound lineage JSON:\ngot:\n%s\nwant:\n%s", afterOmitBytes, origBoundBytes)
	}
	if stOut, stErr := cli.callTool("odd_review_status", map[string]any{
		"lineageId": startRes.LineageID,
	}); stErr || !strings.Contains(stOut, rdd.StatusConsentRequired) {
		t.Fatalf("expected status to remain consent_required after omitted consentBinding (err=%v): %s", stErr, stOut)
	}

	// Explicit null, empty, whitespace, non-string, and mismatched consentBinding values all fail closed.
	for _, badBinding := range []any{nil, "", "   ", 123, "sha256:bad"} {
		if out, badErr := cli.callTool("odd_review_consent", map[string]any{
			"lineageId":      startRes.LineageID,
			"answer":         "granted",
			"consentBinding": badBinding,
		}); !badErr {
			t.Fatalf("expected error on consentBinding=%#v, got: %s", badBinding, out)
		}
		if stOut, stErr := cli.callTool("odd_review_status", map[string]any{
			"lineageId": startRes.LineageID,
		}); stErr || !strings.Contains(stOut, rdd.StatusConsentRequired) {
			t.Fatalf("expected status to remain consent_required after %#v (err=%v): %s", badBinding, stErr, stOut)
		}
	}

	// Matching consentBinding succeeds; scope includes main.go + extra_a.go only.
	if out, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	}); isErr {
		t.Fatalf("odd_review_consent with matching binding failed: %s", out)
	}
	scopeOut, isErr := cli.callTool("odd_review_scope", map[string]any{
		"lineageId": startRes.LineageID,
		"cursor":    0,
		"limit":     10,
	})
	if isErr || !strings.Contains(scopeOut, "extra_a.go") || strings.Contains(scopeOut, "extra_b.go") {
		t.Fatalf("odd_review_scope unexpected (err=%v): %s", isErr, scopeOut)
	}

	// 3. odd_review_abandon abandons active lineage; empty reason rejected.
	if _, badErr := cli.callTool("odd_review_abandon", map[string]any{
		"lineageId": startRes.LineageID,
		"reason":    "   ",
	}); !badErr {
		t.Fatal("expected odd_review_abandon with empty reason to fail")
	}
	abOut, isErr := cli.callTool("odd_review_abandon", map[string]any{
		"lineageId": startRes.LineageID,
		"reason":    "switching to different slice",
	})
	if isErr || !strings.Contains(abOut, `"status": "abandoned"`) {
		t.Fatalf("odd_review_abandon unexpected (err=%v): %s", isErr, abOut)
	}

	// 4. Start another lineage, recover it via odd_review_recover, then start fresh and close/ack, then verify closed lineage cannot be abandoned/recovered.
	start2Out, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "recover test",
	})
	if isErr {
		t.Fatalf("odd_review_start 2 failed: %s", start2Out)
	}
	var start2 rdd.StartResult
	_ = json.Unmarshal([]byte(start2Out), &start2)

	recOut, isErr := cli.callTool("odd_review_recover", map[string]any{
		"lineageId": start2.LineageID,
		"reason":    "stale consent recovered",
	})
	if isErr || !strings.Contains(recOut, `"status": "recovered"`) {
		t.Fatalf("odd_review_recover unexpected (err=%v): %s", isErr, recOut)
	}

	// Fresh start -> consent -> submit -> ack -> verify abandon/recover fail on closed/burned lineage.
	start3Out, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "close and burn",
	})
	if isErr {
		t.Fatalf("odd_review_start 3 failed: %s", start3Out)
	}
	var start3 rdd.StartResult
	_ = json.Unmarshal([]byte(start3Out), &start3)
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      start3.LineageID,
		"answer":         "granted",
		"consentBinding": start3.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent 3 failed")
	}
	if _, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": start3.LineageID,
		"role":      "risk",
		"findings":  []any{},
	}); isErr {
		t.Fatal("odd_review_submit 3 failed")
	}
	if _, isErr := cli.callTool("odd_review_ack", map[string]any{
		"lineageId": start3.LineageID,
	}); isErr {
		t.Fatal("odd_review_ack 3 failed")
	}
	if _, badErr := cli.callTool("odd_review_abandon", map[string]any{
		"lineageId": start3.LineageID,
		"reason":    "cannot abandon closed",
	}); !badErr {
		t.Fatal("expected odd_review_abandon on closed lineage to fail")
	}
	if _, badErr := cli.callTool("odd_review_recover", map[string]any{
		"lineageId": start3.LineageID,
		"reason":    "cannot recover closed",
	}); !badErr {
		t.Fatal("expected odd_review_recover on closed lineage to fail")
	}

	// 5. Legacy lineage (no persisted consentBinding): explicit "consentBinding": null fails WITHOUT mutating JSON on disk,
	// while omitting consentBinding succeeds.
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(11) }\n"), 0o644); err != nil {
		t.Fatalf("edit main.go for legacy test: %v", err)
	}
	startLegacyOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "legacy null consentBinding immutability check",
	})
	if isErr {
		t.Fatalf("odd_review_start legacy failed: %s", startLegacyOut)
	}
	var startLegacy rdd.StartResult
	if err := json.Unmarshal([]byte(startLegacyOut), &startLegacy); err != nil {
		t.Fatalf("unmarshal startLegacy: %v", err)
	}
	legacyPath := filepath.Join(repo, ".git", "odd-agy", "rdd", "lineages", startLegacy.LineageID+".json")
	rawLegacy, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatalf("read legacy lineage JSON: %v", err)
	}
	var legacyDoc map[string]any
	if err := json.Unmarshal(rawLegacy, &legacyDoc); err != nil {
		t.Fatalf("unmarshal legacy lineage JSON: %v", err)
	}
	delete(legacyDoc, "consentBinding")
	origLegacyBytes, err := json.MarshalIndent(legacyDoc, "", "  ")
	if err != nil {
		t.Fatalf("marshal legacy lineage JSON: %v", err)
	}
	origLegacyBytes = append(origLegacyBytes, '\n')
	if err := os.WriteFile(legacyPath, origLegacyBytes, 0o644); err != nil {
		t.Fatalf("write legacy lineage JSON: %v", err)
	}

	if out, badErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startLegacy.LineageID,
		"answer":         "granted",
		"consentBinding": nil,
	}); !badErr {
		t.Fatalf("expected error for explicit null consentBinding on legacy lineage, got: %s", out)
	}
	afterNullBytes, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatalf("read legacy lineage JSON after null consentBinding: %v", err)
	}
	if string(afterNullBytes) != string(origLegacyBytes) {
		t.Fatalf("explicit null consentBinding mutated legacy lineage JSON:\ngot:\n%s\nwant:\n%s", afterNullBytes, origLegacyBytes)
	}
	if stOut, stErr := cli.callTool("odd_review_status", map[string]any{"lineageId": startLegacy.LineageID}); stErr || !strings.Contains(stOut, rdd.StatusConsentRequired) {
		t.Fatalf("expected legacy lineage to remain consent_required after null consentBinding (err=%v): %s", stErr, stOut)
	}
	// PRESERVE: omitting consentBinding still succeeds on legacy lineage.
	if out, okErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId": startLegacy.LineageID,
		"answer":    "granted",
	}); okErr || !strings.Contains(out, rdd.StatusCollectingLenses) {
		t.Fatalf("expected omitted consentBinding to succeed on legacy lineage (err=%v): %s", okErr, out)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPConsentBindingFailClosedInvariants(t *testing.T) {
	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(42) }\n"), 0o644); err != nil {
		t.Fatalf("edit main.go: %v", err)
	}

	server := NewServer(ServerConfig{Workspace: repo})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	if resp := cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"}); resp["error"] != nil {
		t.Fatalf("initialize error: %v", resp["error"])
	}
	cli.notify("notifications/initialized", map[string]any{})

	startReview := func(reason string) rdd.StartResult {
		t.Helper()
		out, isErr := cli.callTool("odd_review_start", map[string]any{
			"lenses":       []string{"risk"},
			"lensesReason": reason,
		})
		if isErr {
			t.Fatalf("odd_review_start(%q) failed: %s", reason, out)
		}
		var res rdd.StartResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("unmarshal StartResult: %v", err)
		}
		return res
	}

	lineagePath := func(lineageID string) string {
		return filepath.Join(repo, ".git", "odd-agy", "rdd", "lineages", lineageID+".json")
	}

	assertLineageUnchanged := func(path string, orig []byte, desc string) {
		t.Helper()
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read lineage JSON (%s): %v", desc, err)
		}
		if !bytes.Equal(after, orig) {
			t.Fatalf("%s mutated persisted lineage JSON:\ngot:\n%s\nwant:\n%s", desc, after, orig)
		}
	}

	assertStatus := func(lineageID, wantStatus string) {
		t.Helper()
		out, isErr := cli.callTool("odd_review_status", map[string]any{
			"lineageId": lineageID,
		})
		if isErr {
			t.Fatalf("odd_review_status(%s) failed: %s", lineageID, out)
		}
		var st rdd.LineageStatus
		if err := json.Unmarshal([]byte(out), &st); err != nil {
			t.Fatalf("unmarshal LineageStatus: %v\n%s", err, out)
		}
		if st.Status != wantStatus {
			t.Fatalf("lineage %s status = %q, want %q", lineageID, st.Status, wantStatus)
		}
	}

	stripConsentBinding := func(lineageID string) (string, []byte) {
		t.Helper()
		path := lineagePath(lineageID)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read lineage JSON %s: %v", path, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal lineage JSON %s: %v", path, err)
		}
		delete(doc, "consentBinding")
		updated, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatalf("marshal legacy lineage JSON: %v", err)
		}
		updated = append(updated, '\n')
		if err := os.WriteFile(path, updated, 0o644); err != nil {
			t.Fatalf("write legacy lineage JSON %s: %v", path, err)
		}
		return path, updated
	}

	// 1. Bound lineage (ConsentBinding != "").
	boundStart := startReview("bound consentBinding fail-closed matrix")
	if boundStart.ConsentBinding == "" || !strings.HasPrefix(boundStart.ConsentBinding, "sha256:") {
		t.Fatalf("expected non-empty sha256 consentBinding, got %q", boundStart.ConsentBinding)
	}
	boundPath := lineagePath(boundStart.LineageID)
	origBoundBytes, err := os.ReadFile(boundPath)
	if err != nil {
		t.Fatalf("read bound lineage JSON: %v", err)
	}
	assertStatus(boundStart.LineageID, rdd.StatusConsentRequired)

	// Omitting consentBinding fails closed for BOTH "granted" and "declined" without mutating disk state.
	for _, answer := range []string{"granted", "declined"} {
		out, isErr := cli.callTool("odd_review_consent", map[string]any{
			"lineageId": boundStart.LineageID,
			"answer":    answer,
		})
		if !isErr {
			t.Fatalf("bound lineage: omitting consentBinding with answer=%q unexpectedly succeeded: %s", answer, out)
		}
		assertLineageUnchanged(boundPath, origBoundBytes, "bound omit consentBinding ("+answer+")")
		assertStatus(boundStart.LineageID, rdd.StatusConsentRequired)
	}

	// Explicit null, non-string types, empty, whitespace, and mismatched token all fail closed without mutating disk state.
	boundInvalidCases := []struct {
		name string
		val  any
	}{
		{name: "null", val: nil},
		{name: "number", val: 123},
		{name: "boolean", val: true},
		{name: "object", val: map[string]any{"a": 1}},
		{name: "array", val: []string{"sha256:abc"}},
		{name: "empty_string", val: ""},
		{name: "whitespace", val: "   \t\n"},
		{name: "mismatched_sha256", val: "sha256:" + strings.Repeat("0", 64)},
	}
	for _, tc := range boundInvalidCases {
		for _, answer := range []string{"granted", "declined"} {
			out, isErr := cli.callTool("odd_review_consent", map[string]any{
				"lineageId":      boundStart.LineageID,
				"answer":         answer,
				"consentBinding": tc.val,
			})
			if !isErr {
				t.Fatalf("bound lineage: consentBinding=%s (%#v) with answer=%q unexpectedly succeeded: %s", tc.name, tc.val, answer, out)
			}
			assertLineageUnchanged(boundPath, origBoundBytes, "bound "+tc.name+" ("+answer+")")
			assertStatus(boundStart.LineageID, rdd.StatusConsentRequired)
		}
	}

	// Providing exact matching ConsentBinding with "declined" transitions to rdd.StatusDeclined.
	declinedOut, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      boundStart.LineageID,
		"answer":         "declined",
		"consentBinding": boundStart.ConsentBinding,
	})
	if isErr {
		t.Fatalf("bound lineage: matching consentBinding with declined failed: %s", declinedOut)
	}
	var declinedRes rdd.LineageStatus
	if err := json.Unmarshal([]byte(declinedOut), &declinedRes); err != nil {
		t.Fatalf("unmarshal declined LineageStatus: %v\n%s", err, declinedOut)
	}
	if declinedRes.Status != rdd.StatusDeclined {
		t.Fatalf("bound declined status = %q, want %q", declinedRes.Status, rdd.StatusDeclined)
	}
	assertStatus(boundStart.LineageID, rdd.StatusDeclined)

	// 2. Legacy unbound lineage (persisted JSON has "consentBinding" key removed).
	legacyStart1 := startReview("legacy unbound granted matrix")
	legacy1Path, origLegacy1Bytes := stripConsentBinding(legacyStart1.LineageID)
	assertStatus(legacyStart1.LineageID, rdd.StatusConsentRequired)

	legacyInvalidCases := []struct {
		name string
		val  any
	}{
		{name: "null", val: nil},
		{name: "number", val: 42},
		{name: "boolean", val: false},
		{name: "object", val: map[string]any{}},
		{name: "array", val: []any{}},
		{name: "whitespace", val: "   "},
		{name: "stale_sha256", val: "sha256:stale"},
	}
	for _, tc := range legacyInvalidCases {
		for _, answer := range []string{"granted", "declined"} {
			out, isErr := cli.callTool("odd_review_consent", map[string]any{
				"lineageId":      legacyStart1.LineageID,
				"answer":         answer,
				"consentBinding": tc.val,
			})
			if !isErr {
				t.Fatalf("legacy lineage: consentBinding=%s (%#v) with answer=%q unexpectedly succeeded: %s", tc.name, tc.val, answer, out)
			}
			assertLineageUnchanged(legacy1Path, origLegacy1Bytes, "legacy "+tc.name+" ("+answer+")")
			assertStatus(legacyStart1.LineageID, rdd.StatusConsentRequired)
		}
	}

	// Omitting consentBinding succeeds with "granted" -> rdd.StatusCollectingLenses.
	legacyGrantedOut, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId": legacyStart1.LineageID,
		"answer":    "granted",
	})
	if isErr {
		t.Fatalf("legacy lineage: omitted consentBinding with granted failed: %s", legacyGrantedOut)
	}
	var legacyGrantedRes rdd.LineageStatus
	if err := json.Unmarshal([]byte(legacyGrantedOut), &legacyGrantedRes); err != nil {
		t.Fatalf("unmarshal legacy granted LineageStatus: %v\n%s", err, legacyGrantedOut)
	}
	if legacyGrantedRes.Status != rdd.StatusCollectingLenses {
		t.Fatalf("legacy granted status = %q, want %q", legacyGrantedRes.Status, rdd.StatusCollectingLenses)
	}
	assertStatus(legacyStart1.LineageID, rdd.StatusCollectingLenses)

	// Second legacy unbound lineage with omitted consentBinding succeeds with "declined" -> rdd.StatusDeclined.
	legacyStart2 := startReview("legacy unbound declined")
	_, _ = stripConsentBinding(legacyStart2.LineageID)
	assertStatus(legacyStart2.LineageID, rdd.StatusConsentRequired)

	legacyDeclinedOut, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId": legacyStart2.LineageID,
		"answer":    "declined",
	})
	if isErr {
		t.Fatalf("legacy lineage 2: omitted consentBinding with declined failed: %s", legacyDeclinedOut)
	}
	var legacyDeclinedRes rdd.LineageStatus
	if err := json.Unmarshal([]byte(legacyDeclinedOut), &legacyDeclinedRes); err != nil {
		t.Fatalf("unmarshal legacy declined LineageStatus: %v\n%s", err, legacyDeclinedOut)
	}
	if legacyDeclinedRes.Status != rdd.StatusDeclined {
		t.Fatalf("legacy declined status = %q, want %q", legacyDeclinedRes.Status, rdd.StatusDeclined)
	}
	assertStatus(legacyStart2.LineageID, rdd.StatusDeclined)

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestCompactExternalMCPResponses(t *testing.T) {
	var requestLog []map[string]any
	var logMu sync.Mutex
	var step atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		logMu.Lock()
		requestLog = append(requestLog, payload)
		logMu.Unlock()

		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "c1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading main.go first",
						"tool_calls": []map[string]any{{
							"id":   "call_read_1",
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"main.go"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "c2", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "run-1 summary",
						"reasoning_content": "finished reading main.go",
					},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 10, "total_tokens": 30},
			})
		case 3:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "c3", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "continue-1 summary",
						"reasoning_content": "continued cleanly",
					},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 30, "completion_tokens": 12, "total_tokens": 42},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "c4", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "verbose run summary",
						"reasoning_content": "verbose done",
					},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 6, "total_tokens": 18},
			})
		}
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	if resp := cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"}); resp["error"] != nil {
		t.Fatalf("initialize error: %v", resp["error"])
	}
	cli.notify("notifications/initialized", map[string]any{})

	// 1. tools/list exposes boolean includeMessages on odd_external_run, odd_external_continue, and odd_external_status.
	listResp := cli.call("tools/list", map[string]any{})
	toolsRaw := listResp["result"].(map[string]any)["tools"].([]any)
	byName := make(map[string]map[string]any)
	for _, raw := range toolsRaw {
		obj := raw.(map[string]any)
		byName[obj["name"].(string)] = obj
	}
	for _, toolName := range []string{"odd_external_run", "odd_external_continue", "odd_external_status"} {
		props := byName[toolName]["inputSchema"].(map[string]any)["properties"].(map[string]any)
		incProp, ok := props["includeMessages"].(map[string]any)
		if !ok {
			t.Fatalf("%s inputSchema missing includeMessages property", toolName)
		}
		if incProp["type"] != "boolean" {
			t.Fatalf("%s includeMessages type = %v, want boolean", toolName, incProp["type"])
		}
		if def, hasDef := incProp["default"]; !hasDef || def != false {
			t.Fatalf("%s includeMessages default = %v (present=%v), want false", toolName, def, hasDef)
		}
	}

	assertCompactFields := func(label string, obj map[string]any, wantFinal string) int {
		t.Helper()
		if _, hasMessages := obj["messages"]; hasMessages {
			t.Fatalf("%s default response unexpectedly included 'messages': %+v", label, obj)
		}
		mcRaw, hasMC := obj["messageCount"]
		if !hasMC {
			t.Fatalf("%s response missing 'messageCount': %+v", label, obj)
		}
		mc := int(mcRaw.(float64))
		if mc <= 0 {
			t.Fatalf("%s messageCount = %d, want > 0", label, mc)
		}
		if obj["finalResponse"] != wantFinal {
			t.Fatalf("%s finalResponse = %v, want %q", label, obj["finalResponse"], wantFinal)
		}
		if obj["status"] != "completed" {
			t.Fatalf("%s status = %v, want completed", label, obj["status"])
		}
		if obj["taskId"] == "" || obj["taskId"] == nil {
			t.Fatalf("%s missing taskId: %+v", label, obj)
		}
		for _, metaKey := range []string{"role", "provider", "model", "createdAt", "updatedAt"} {
			if v, ok := obj[metaKey].(string); !ok || v == "" {
				t.Fatalf("%s missing or empty metadata field %q: %+v", label, metaKey, obj)
			}
		}
		if turns, ok := obj["turns"].(float64); !ok || turns <= 0 {
			t.Fatalf("%s turns = %v, want > 0", label, obj["turns"])
		}
		if _, ok := obj["usage"].(map[string]any); !ok {
			t.Fatalf("%s missing usage object: %+v", label, obj)
		}
		return mc
	}

	// 2. Default odd_external_run returns compact response (omits messages, includes messageCount > 0 and metadata).
	runOut, isErr := cli.callTool("odd_external_run", map[string]any{
		"role": "verify",
		"task": "Verify main.go compactly",
	})
	if isErr {
		t.Fatalf("odd_external_run failed: %s", runOut)
	}
	var runObj map[string]any
	if err := json.Unmarshal([]byte(runOut), &runObj); err != nil {
		t.Fatalf("unmarshal runOut: %v\n%s", err, runOut)
	}
	runMC := assertCompactFields("odd_external_run", runObj, "run-1 summary")
	taskID := runObj["taskId"].(string)

	// 3. Default odd_external_status returns compact response with matching messageCount.
	stOut, isErr := cli.callTool("odd_external_status", map[string]any{
		"taskId": taskID,
	})
	if isErr {
		t.Fatalf("odd_external_status failed: %s", stOut)
	}
	var stObj map[string]any
	if err := json.Unmarshal([]byte(stOut), &stObj); err != nil {
		t.Fatalf("unmarshal stOut: %v\n%s", err, stOut)
	}
	stMC := assertCompactFields("odd_external_status", stObj, "run-1 summary")
	if stMC != runMC {
		t.Fatalf("odd_external_status messageCount = %d, want %d", stMC, runMC)
	}

	// 4. odd_external_status with includeMessages: true includes messages matching messageCount.
	stVerboseOut, isErr := cli.callTool("odd_external_status", map[string]any{
		"taskId":          taskID,
		"includeMessages": true,
	})
	if isErr {
		t.Fatalf("odd_external_status(includeMessages=true) failed: %s", stVerboseOut)
	}
	var stVerboseObj map[string]any
	if err := json.Unmarshal([]byte(stVerboseOut), &stVerboseObj); err != nil {
		t.Fatalf("unmarshal stVerboseOut: %v\n%s", err, stVerboseOut)
	}
	msgsRaw, hasMsgs := stVerboseObj["messages"].([]any)
	if !hasMsgs {
		t.Fatalf("odd_external_status(includeMessages=true) missing 'messages': %s", stVerboseOut)
	}
	if len(msgsRaw) != runMC || int(stVerboseObj["messageCount"].(float64)) != len(msgsRaw) {
		t.Fatalf("len(messages)=%d, messageCount=%v, want %d", len(msgsRaw), stVerboseObj["messageCount"], runMC)
	}

	// 5. Default odd_external_continue returns compact response AND sends full prior persisted history to provider.
	contOut, isErr := cli.callTool("odd_external_continue", map[string]any{
		"taskId": taskID,
		"prompt": "Follow-up question",
	})
	if isErr {
		t.Fatalf("odd_external_continue failed: %s", contOut)
	}
	var contObj map[string]any
	if err := json.Unmarshal([]byte(contOut), &contObj); err != nil {
		t.Fatalf("unmarshal contOut: %v\n%s", err, contOut)
	}
	contMC := assertCompactFields("odd_external_continue", contObj, "continue-1 summary")
	if contMC <= runMC {
		t.Fatalf("odd_external_continue messageCount = %d, expected > %d", contMC, runMC)
	}

	// Verify the 3rd HTTP request (for odd_external_continue) received full persisted history from disk.
	logMu.Lock()
	if len(requestLog) < 3 {
		logMu.Unlock()
		t.Fatalf("expected at least 3 HTTP requests, got %d", len(requestLog))
	}
	contReqMsgs := requestLog[2]["messages"].([]any)
	logMu.Unlock()
	if len(contReqMsgs) <= 2 {
		t.Fatalf("expected continue HTTP request to include full prior history, got %d messages", len(contReqMsgs))
	}
	var sawInitialTask, sawPriorAssistantReasoning, sawToolResult, sawFollowUp bool
	for _, rawM := range contReqMsgs {
		m := rawM.(map[string]any)
		content, _ := m["content"].(string)
		reasoning, _ := m["reasoning_content"].(string)
		role, _ := m["role"].(string)
		if role == "user" && strings.Contains(content, "Verify main.go compactly") {
			sawInitialTask = true
		}
		if role == "assistant" && reasoning == "reading main.go first" {
			sawPriorAssistantReasoning = true
		}
		if role == "tool" && strings.Contains(content, "package main") {
			sawToolResult = true
		}
		if role == "user" && strings.Contains(content, "Follow-up question") {
			sawFollowUp = true
		}
	}
	if !sawInitialTask || !sawPriorAssistantReasoning || !sawToolResult || !sawFollowUp {
		t.Fatalf("continue request missing prior persisted history: initial=%v reasoning=%v tool=%v followup=%v",
			sawInitialTask, sawPriorAssistantReasoning, sawToolResult, sawFollowUp)
	}

	// 6. Explicit includeMessages: false omits messages; includeMessages: true on run and continue includes them.
	stExplicitFalseOut, isErr := cli.callTool("odd_external_status", map[string]any{
		"taskId":          taskID,
		"includeMessages": false,
	})
	if isErr {
		t.Fatalf("odd_external_status(includeMessages=false) failed: %s", stExplicitFalseOut)
	}
	var stExplicitFalseObj map[string]any
	if err := json.Unmarshal([]byte(stExplicitFalseOut), &stExplicitFalseObj); err != nil {
		t.Fatalf("unmarshal stExplicitFalseOut: %v\n%s", err, stExplicitFalseOut)
	}
	if _, hasMsgsFalse := stExplicitFalseObj["messages"]; hasMsgsFalse {
		t.Fatalf("odd_external_status(includeMessages=false) unexpectedly included 'messages': %s", stExplicitFalseOut)
	}
	if int(stExplicitFalseObj["messageCount"].(float64)) != contMC {
		t.Fatalf("odd_external_status(includeMessages=false) messageCount = %v, want %d", stExplicitFalseObj["messageCount"], contMC)
	}

	runVerboseOut, isErr := cli.callTool("odd_external_run", map[string]any{
		"role":            "verify",
		"task":            "Verbose run",
		"includeMessages": true,
	})
	if isErr {
		t.Fatalf("odd_external_run(includeMessages=true) failed: %s", runVerboseOut)
	}
	var runVerboseObj map[string]any
	if err := json.Unmarshal([]byte(runVerboseOut), &runVerboseObj); err != nil {
		t.Fatalf("unmarshal runVerboseOut: %v\n%s", err, runVerboseOut)
	}
	runVerboseMsgs, hasRunVerboseMsgs := runVerboseObj["messages"].([]any)
	if !hasRunVerboseMsgs || len(runVerboseMsgs) == 0 || int(runVerboseObj["messageCount"].(float64)) != len(runVerboseMsgs) {
		t.Fatalf("odd_external_run(includeMessages=true) messages mismatch: %s", runVerboseOut)
	}
	verboseTaskID := runVerboseObj["taskId"].(string)

	contVerboseOut, isErr := cli.callTool("odd_external_continue", map[string]any{
		"taskId":          verboseTaskID,
		"prompt":          "Verbose follow-up",
		"includeMessages": true,
	})
	if isErr {
		t.Fatalf("odd_external_continue(includeMessages=true) failed: %s", contVerboseOut)
	}
	var contVerboseObj map[string]any
	if err := json.Unmarshal([]byte(contVerboseOut), &contVerboseObj); err != nil {
		t.Fatalf("unmarshal contVerboseOut: %v\n%s", err, contVerboseOut)
	}
	contVerboseMsgs, hasContVerboseMsgs := contVerboseObj["messages"].([]any)
	if !hasContVerboseMsgs || len(contVerboseMsgs) <= len(runVerboseMsgs) || int(contVerboseObj["messageCount"].(float64)) != len(contVerboseMsgs) {
		t.Fatalf("odd_external_continue(includeMessages=true) messages mismatch: %s", contVerboseOut)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPReviewRunLensesCompactDefaultAndIncludeFullStatus(t *testing.T) {
	var includeBlocker atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		msgs := payload["messages"].([]any)
		var toolCount int
		for _, rawM := range msgs {
			if rawM.(map[string]any)["role"] == "tool" {
				toolCount++
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if toolCount == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "m0", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading frozen scope",
						"tool_calls": []map[string]any{{
							"id":   "c0",
							"type": "function",
							"function": map[string]any{
								"name":      "read_review_scope",
								"arguments": `{"cursor":0}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			return
		}
		if toolCount == 1 {
			findingsJSON := `{"findings":[{"id":"ADV-1","severity":"WARNING","causality":"candidate","location":"main.go:3","claim":"minor style note"}]}`
			if includeBlocker.Load() {
				findingsJSON = `{"findings":[{"id":"ADV-2","severity":"WARNING","causality":"candidate","location":"main.go:3","claim":"minor style note"},{"id":"BLK-1","severity":"SEVERE","causality":"candidate","location":"main.go:3","claim":"unhandled error path"}]}`
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "m1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "submitting findings",
						"tool_calls": []map[string]any{{
							"id":   "c1",
							"type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": findingsJSON,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "m2", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           "submitted",
					"reasoning_content": "done",
				},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(42) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()
	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	// Case 1: Default compact response with advisory only (no blockers).
	start1Out, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "verify compact reviewStatus summary",
	})
	if isErr {
		t.Fatalf("odd_review_start 1 failed: %s", start1Out)
	}
	var start1 rdd.StartResult
	if err := json.Unmarshal([]byte(start1Out), &start1); err != nil {
		t.Fatalf("unmarshal start1: %v", err)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      start1.LineageID,
		"answer":         "granted",
		"consentBinding": start1.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent 1 failed")
	}

	run1Out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": start1.LineageID,
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses 1 failed: %s", run1Out)
	}
	var run1Obj map[string]any
	if err := json.Unmarshal([]byte(run1Out), &run1Obj); err != nil {
		t.Fatalf("unmarshal run1Out: %v\n%s", err, run1Out)
	}
	rs1, ok := run1Obj["reviewStatus"].(map[string]any)
	if !ok {
		t.Fatalf("run1 reviewStatus missing or not object: %s", run1Out)
	}
	for _, omitted := range []string{"advisories", "refuterVerdicts", "maintenanceHistory", "forecast", "lensesReason", "blockers"} {
		if _, exists := rs1[omitted]; exists {
			t.Fatalf("compact reviewStatus unexpectedly included %q: %+v", omitted, rs1)
		}
	}
	if rs1["status"] != rdd.StatusApprovedPending {
		t.Fatalf("rs1.status = %v, want %q", rs1["status"], rdd.StatusApprovedPending)
	}
	if int(rs1["advisoryCount"].(float64)) != 1 {
		t.Fatalf("rs1.advisoryCount = %v, want 1", rs1["advisoryCount"])
	}
	if int(rs1["blockerCount"].(float64)) != 0 {
		t.Fatalf("rs1.blockerCount = %v, want 0", rs1["blockerCount"])
	}
	if int(rs1["refuterVerdictCount"].(float64)) != 0 {
		t.Fatalf("rs1.refuterVerdictCount = %v, want 0", rs1["refuterVerdictCount"])
	}

	// Abandon lineage 1 before starting lineage 2.
	if out, isErr := cli.callTool("odd_review_abandon", map[string]any{
		"lineageId": start1.LineageID,
		"reason":    "moving to blocker + includeFullStatus test",
	}); isErr {
		t.Fatalf("odd_review_abandon 1 failed: %s", out)
	}

	// Case 2: Blocker present -> compact still omits verbose fields, includes blockers & counts.
	includeBlocker.Store(true)
	start2Out, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk", "readability"},
		"lensesReason": "verify blockers and includeFullStatus",
	})
	if isErr {
		t.Fatalf("odd_review_start 2 failed: %s", start2Out)
	}
	var start2 rdd.StartResult
	if err := json.Unmarshal([]byte(start2Out), &start2); err != nil {
		t.Fatalf("unmarshal start2: %v", err)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      start2.LineageID,
		"answer":         "granted",
		"consentBinding": start2.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent 2 failed")
	}

	// Run just "risk" compactly first (readability stays pending).
	run2CompactOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": start2.LineageID,
		"lenses":    []string{"risk"},
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses 2 compact failed: %s", run2CompactOut)
	}
	var run2CompactObj map[string]any
	if err := json.Unmarshal([]byte(run2CompactOut), &run2CompactObj); err != nil {
		t.Fatalf("unmarshal run2CompactOut: %v\n%s", err, run2CompactOut)
	}
	rs2Compact := run2CompactObj["reviewStatus"].(map[string]any)
	for _, omitted := range []string{"advisories", "refuterVerdicts", "maintenanceHistory", "forecast", "lensesReason"} {
		if _, exists := rs2Compact[omitted]; exists {
			t.Fatalf("compact reviewStatus with blocker unexpectedly included %q: %+v", omitted, rs2Compact)
		}
	}
	if int(rs2Compact["blockerCount"].(float64)) != 1 || int(rs2Compact["advisoryCount"].(float64)) != 1 {
		t.Fatalf("unexpected counts in rs2Compact: %+v", rs2Compact)
	}
	if blockers, ok := rs2Compact["blockers"].([]any); !ok || len(blockers) != 1 {
		t.Fatalf("expected 1 active blocker in compact reviewStatus, got %+v", rs2Compact["blockers"])
	}

	// Case 3: Run remaining "readability" with includeFullStatus: true -> restores full rdd.LineageStatus.
	run2FullOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId":         start2.LineageID,
		"lenses":            []string{"readability"},
		"includeFullStatus": true,
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses 2 full failed: %s", run2FullOut)
	}
	var run2FullObj map[string]any
	if err := json.Unmarshal([]byte(run2FullOut), &run2FullObj); err != nil {
		t.Fatalf("unmarshal run2FullOut: %v\n%s", err, run2FullOut)
	}
	rs2Full := run2FullObj["reviewStatus"].(map[string]any)
	if advisories, ok := rs2Full["advisories"].([]any); !ok || len(advisories) == 0 {
		t.Fatalf("includeFullStatus: true missing advisories: %+v", rs2Full)
	}
	if blockers, ok := rs2Full["blockers"].([]any); !ok || len(blockers) == 0 {
		t.Fatalf("includeFullStatus: true missing blockers: %+v", rs2Full)
	}
	if _, ok := rs2Full["forecast"].(map[string]any); !ok {
		t.Fatalf("includeFullStatus: true missing forecast: %+v", rs2Full)
	}
	if rs2Full["lensesReason"] != "verify blockers and includeFullStatus" {
		t.Fatalf("includeFullStatus: true lensesReason = %v, want %q", rs2Full["lensesReason"], "verify blockers and includeFullStatus")
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPTodoWriteIDValidation(t *testing.T) {
	repo := initMCPRepo(t)
	server := NewServer(ServerConfig{Workspace: repo})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	if resp := cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"}); resp["error"] != nil {
		t.Fatalf("initialize error: %v", resp["error"])
	}
	cli.notify("notifications/initialized", map[string]any{})

	type todoState struct {
		Tasks []struct {
			ID     int    `json:"id"`
			Title  string `json:"title"`
			Status string `json:"status"`
		} `json:"tasks"`
		NextID int `json:"nextId"`
	}

	assertIntact := func(label string) {
		t.Helper()
		listOut, listErr := cli.callTool("todo", map[string]any{"action": "list"})
		if listErr {
			t.Fatalf("%s: todo list failed: %s", label, listOut)
		}
		var st todoState
		if err := json.Unmarshal([]byte(listOut), &st); err != nil {
			t.Fatalf("%s: unmarshal todo list: %v\n%s", label, err, listOut)
		}
		if len(st.Tasks) != 2 || st.Tasks[0].ID != 5 || st.Tasks[0].Title != "A" || st.Tasks[1].ID != 6 || st.Tasks[1].Title != "B" || st.NextID != 7 {
			t.Fatalf("%s: prior tasks mutated: %+v", label, st)
		}
	}

	// 1. Empty-list todo write with explicit positive ID and omitted ID.
	writeOut, isErr := cli.callTool("todo", map[string]any{
		"action": "write",
		"tasks": []map[string]any{
			{"id": 5, "title": "A", "status": "in_progress"},
			{"title": "B", "status": "pending"},
		},
	})
	if isErr {
		t.Fatalf("empty-list todo write failed: %s", writeOut)
	}
	var st todoState
	if err := json.Unmarshal([]byte(writeOut), &st); err != nil {
		t.Fatalf("unmarshal todo write output: %v\n%s", err, writeOut)
	}
	if len(st.Tasks) != 2 || st.Tasks[0].ID != 5 || st.Tasks[1].ID != 6 || st.NextID != 7 {
		t.Fatalf("unexpected empty-list write result: %+v (want IDs [5, 6], nextId 7)", st)
	}

	// 2. Non-empty todo write with unknown positive ID (id: 99) fails and leaves prior tasks intact.
	unknownOut, unknownErr := cli.callTool("todo", map[string]any{
		"action": "write",
		"tasks": []map[string]any{
			{"id": 99, "title": "Ghost", "status": "pending"},
		},
	})
	if !unknownErr {
		t.Fatalf("expected isError=true for unknown positive ID, got: %s", unknownOut)
	}
	if !strings.Contains(unknownOut, "omit id when creating new tasks") {
		t.Fatalf("unknown ID error = %q, want substring %q", unknownOut, "omit id when creating new tasks")
	}
	assertIntact("after unknown positive ID")

	// 3. Duplicate positive IDs in todo write fails and leaves prior tasks intact.
	dupOut, dupErr := cli.callTool("todo", map[string]any{
		"action": "write",
		"tasks": []map[string]any{
			{"id": 5, "title": "Dup 1", "status": "in_progress"},
			{"id": 5, "title": "Dup 2", "status": "pending"},
		},
	})
	if !dupErr {
		t.Fatalf("expected isError=true for duplicate positive IDs, got: %s", dupOut)
	}
	assertIntact("after duplicate positive IDs")

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPReviewRunLensesExternalRefuterReadsBlockersScopeAndSubmits(t *testing.T) {
	const blockID = "BLK-1"
	const advisoryID = "ADV-1"

	var llmCalls atomic.Int32
	var sawBlockersOnly atomic.Bool
	var sawScopeRequestContext atomic.Bool
	var submittedVerdicts atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		msgs, _ := payload["messages"].([]any)
		toolOutputs := make([]string, 0, len(msgs))
		toolCount := 0
		for _, rawM := range msgs {
			m, _ := rawM.(map[string]any)
			if m == nil || m["role"] != "tool" {
				continue
			}
			toolCount++
			content, _ := m["content"].(string)
			toolOutputs = append(toolOutputs, content)
		}
		llmCalls.Add(1)

		w.Header().Set("Content-Type", "application/json")
		switch toolCount {
		case 0:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "reflex1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading pending severe blockers",
						"tool_calls": []map[string]any{{
							"id":   "call_blockers",
							"type": "function",
							"function": map[string]any{
								"name":      "read_review_blockers",
								"arguments": `{}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 1:
			if len(toolOutputs) != 1 {
				t.Errorf("expected exactly 1 tool output before scope read, got %d", len(toolOutputs))
			} else {
				blockersOut := toolOutputs[0]
				if !strings.Contains(blockersOut, blockID) {
					t.Errorf("read_review_blockers output missing %q: %s", blockID, blockersOut)
				}
				if strings.Contains(blockersOut, advisoryID) {
					t.Errorf("read_review_blockers output leaked advisory %q: %s", advisoryID, blockersOut)
				}
				if !strings.Contains(blockersOut, "blockers") {
					t.Errorf("read_review_blockers output missing blockers field: %s", blockersOut)
				}
				sawBlockersOnly.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "reflex2", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading frozen scope",
						"tool_calls": []map[string]any{{
							"id":   "call_scope",
							"type": "function",
							"function": map[string]any{
								"name": "read_review_scope",
								// External lenses default to diff-first pages; request "full"
								// explicitly to keep verifying 1-based numbered content.
								"arguments": `{"cursor":0,"mode":"full"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 2:
			if len(toolOutputs) != 2 {
				t.Errorf("expected 2 tool outputs before submit, got %d", len(toolOutputs))
			} else {
				scopeOut := toolOutputs[1]
				if !strings.Contains(scopeOut, "requestContext") {
					t.Errorf("read_review_scope output missing requestContext: %s", scopeOut)
				}
				if !strings.Contains(scopeOut, "1: ") {
					t.Errorf("read_review_scope output missing numbered lines: %s", scopeOut)
				}
				sawScopeRequestContext.Store(true)
			}
			submittedVerdicts.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "reflex3", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "submitting refuter verdicts",
						"tool_calls": []map[string]any{{
							"id":   "call_submit",
							"type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": `{"refuterVerdicts":[{"findingId":"BLK-1","verdict":"refuted","rationale":"verified false positive in main.go:1"}]}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			t.Errorf("unexpected post-submit LLM turn (toolCount=%d): the refuter run must terminate immediately after submit", toolCount)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "reflexN", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": "unexpected extra turn",
					},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(11) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "odd"), 0o755); err != nil {
		t.Fatalf("mkdir odd: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "odd", "spec.md"), []byte("# Spec\n\nRefuter must read the frozen blocker list.\n"), 0o644); err != nil {
		t.Fatalf("write odd/spec.md: %v", err)
	}

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	for name, prov := range profiles.Providers {
		if strings.Contains(strings.ToLower(name), "deepseek") {
			prov.BaseURL = srv.URL + "/v1"
			profiles.Providers[name] = prov
		}
	}
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
	if refuter, ok := profiles.Profiles["deepseek-hybrid"].Roles["review-refuter"]; ok {
		if refuter.Runtime != config.RuntimeExternalMCP {
			t.Fatalf("deepseek-hybrid review-refuter runtime = %q, want %q", refuter.Runtime, config.RuntimeExternalMCP)
		}
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":             []string{"risk"},
		"lensesReason":       "external refuter blockers/scope/submit coverage",
		"requestContextPath": "odd/spec.md",
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	if err := json.Unmarshal([]byte(startOut), &startRes); err != nil {
		t.Fatalf("unmarshal StartResult: %v\n%s", err, startOut)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent failed")
	}

	submitOut, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": startRes.LineageID,
		"lens":      "risk",
		"findings": []map[string]any{
			{
				"id":        blockID,
				"severity":  "SEVERE",
				"causality": "candidate",
				"location":  "main.go:1",
				"claim":     "candidate severe blocker for the refuter pass",
			},
			{
				"id":        advisoryID,
				"severity":  "WARNING",
				"causality": "candidate",
				"location":  "main.go:3",
				"claim":     "advisory that must never reach the refuter",
			},
		},
	})
	if isErr {
		t.Fatalf("odd_review_submit failed: %s", submitOut)
	}

	statusOut, isErr := cli.callTool("odd_review_status", map[string]any{"lineageId": startRes.LineageID})
	if isErr {
		t.Fatalf("odd_review_status failed: %s", statusOut)
	}
	if !strings.Contains(statusOut, rdd.StatusCollectingRefuter) {
		t.Fatalf("expected lineage status %q after severe blocker submit, got: %s", rdd.StatusCollectingRefuter, statusOut)
	}

	runOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses (refuter) failed: %s", runOut)
	}

	var runRes struct {
		LineageID      string `json:"lineageId"`
		Status         string `json:"status"`
		ExecutedLenses []struct {
			Lens               string `json:"lens"`
			Role               string `json:"role"`
			Status             string `json:"status"`
			SubmittedToLineage bool   `json:"submittedToLineage"`
			TaskID             string `json:"taskId"`
			Error              string `json:"error"`
		} `json:"executedLenses"`
		NativeLensesPending []string          `json:"nativeLensesPending"`
		NextAction          string            `json:"nextAction"`
		ReviewStatus        rdd.LineageStatus `json:"reviewStatus"`
	}
	if err := json.Unmarshal([]byte(runOut), &runRes); err != nil {
		t.Fatalf("unmarshal odd_review_run_lenses result: %v\n%s", err, runOut)
	}
	if runRes.LineageID != startRes.LineageID {
		t.Fatalf("lineageId = %q, want %q", runRes.LineageID, startRes.LineageID)
	}
	if runRes.Status != "completed" {
		t.Fatalf("run status = %q, want completed: %s", runRes.Status, runOut)
	}
	if len(runRes.ExecutedLenses) != 1 {
		t.Fatalf("executedLenses len = %d, want 1 (only the refuter): %s", len(runRes.ExecutedLenses), runOut)
	}
	refuter := runRes.ExecutedLenses[0]
	if refuter.Lens != "refuter" {
		t.Fatalf("executedLenses[0].lens = %q, want %q", refuter.Lens, "refuter")
	}
	if !refuter.SubmittedToLineage {
		t.Fatalf("executedLenses[0].submittedToLineage = false, want true: %s", runOut)
	}
	if refuter.Status != "completed" {
		t.Fatalf("executedLenses[0].status = %q, want completed: %s", refuter.Status, runOut)
	}
	if len(runRes.NativeLensesPending) != 0 {
		t.Fatalf("expected no nativeLensesPending, got %v", runRes.NativeLensesPending)
	}
	if runRes.ReviewStatus.Status != rdd.StatusApprovedPending {
		t.Fatalf("reviewStatus.status = %q, want %q: %s", runRes.ReviewStatus.Status, rdd.StatusApprovedPending, runOut)
	}

	if n := llmCalls.Load(); n > 3 {
		t.Fatalf("external refuter made %d LLM calls, want at most 3 (no post-submit summary turn)", n)
	}
	if !sawBlockersOnly.Load() {
		t.Fatal("external refuter never observed the pending blocker list")
	}
	if !sawScopeRequestContext.Load() {
		t.Fatal("external refuter never observed requestContext + numbered scope lines")
	}
	if !submittedVerdicts.Load() {
		t.Fatal("external refuter never submitted refuter verdicts")
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPReviewRunLensesEvictsStaleLensBatchOnPhaseChange(t *testing.T) {
	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(41) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	server := NewServer(ServerConfig{Workspace: repo})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	ws, err := server.resolveWorkspace(repo)
	if err != nil {
		t.Fatalf("resolveWorkspace: %v", err)
	}

	// Start a lineage and seed a stale 4R batch keyed to the current revision.
	startRes := startAndGrantLineage(t, cli, "stale lens batch eviction")
	submitOut, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": startRes.LineageID,
		"lens":      "risk",
		"findings": []map[string]any{
			{
				"id":        "BLK-PHASE",
				"severity":  "SEVERE",
				"causality": "candidate",
				"location":  "main.go:1",
				"claim":     "candidate severe blocker to force the refuter phase",
			},
		},
	})
	if isErr {
		t.Fatalf("odd_review_submit failed: %s", submitOut)
	}
	refuterStatus, err := ws.rdd.Status(startRes.LineageID)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if refuterStatus.Status != rdd.StatusCollectingRefuter {
		t.Fatalf("status = %q, want %q", refuterStatus.Status, rdd.StatusCollectingRefuter)
	}

	stale := &inFlightLensBatch{
		revision:     refuterStatus.Revision,
		phase:        rdd.StatusCollectingLenses,
		targetLenses: []string{"risk"},
		trackedSet:   map[string]bool{"risk": true},
		nativeSet:    map[string]bool{},
		allDone:      make(chan struct{}),
	}
	close(stale.allDone)
	ws.batchMu.Lock()
	if ws.lensBatches == nil {
		ws.lensBatches = make(map[string]*inFlightLensBatch)
	}
	ws.lensBatches[startRes.LineageID] = stale
	ws.batchMu.Unlock()

	runOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr {
		t.Fatalf("stale 4R batch blocked the refuter phase: %s", runOut)
	}
	var runRes struct {
		Status              string            `json:"status"`
		NativeLensesPending []string          `json:"nativeLensesPending"`
		ReviewStatus        rdd.LineageStatus `json:"reviewStatus"`
	}
	if err := json.Unmarshal([]byte(runOut), &runRes); err != nil {
		t.Fatalf("unmarshal run result: %v\n%s", err, runOut)
	}
	if runRes.Status != "completed" {
		t.Fatalf("status = %q, want completed: %s", runRes.Status, runOut)
	}
	if len(runRes.NativeLensesPending) != 1 || runRes.NativeLensesPending[0] != "review-refuter" {
		t.Fatalf("nativeLensesPending = %v, want [review-refuter]: %s", runRes.NativeLensesPending, runOut)
	}
	if runRes.ReviewStatus.Status != rdd.StatusCollectingRefuter {
		t.Fatalf("reviewStatus.status = %q, want %q", runRes.ReviewStatus.Status, rdd.StatusCollectingRefuter)
	}
	ws.batchMu.Lock()
	reused := ws.lensBatches[startRes.LineageID] == stale
	ws.batchMu.Unlock()
	if reused {
		t.Fatal("stale collecting_lenses batch was reused during collecting_refuter")
	}

	// An abandoned lineage must be rejected rather than served from the stale batch.
	abandonRes := startAndGrantLineage(t, cli, "abandoned lens batch eviction")
	abandonedStatus, err := ws.rdd.Status(abandonRes.LineageID)
	if err != nil {
		t.Fatalf("Status (abandon target): %v", err)
	}
	if _, isErr := cli.callTool("odd_review_abandon", map[string]any{
		"lineageId": abandonRes.LineageID,
		"reason":    "phase eviction regression coverage",
	}); isErr {
		t.Fatal("odd_review_abandon failed")
	}
	abandonedStale := &inFlightLensBatch{
		revision:     abandonedStatus.Revision,
		phase:        rdd.StatusCollectingLenses,
		targetLenses: []string{"risk"},
		trackedSet:   map[string]bool{"risk": true},
		nativeSet:    map[string]bool{},
		allDone:      make(chan struct{}),
	}
	close(abandonedStale.allDone)
	ws.batchMu.Lock()
	ws.lensBatches[abandonRes.LineageID] = abandonedStale
	ws.batchMu.Unlock()

	if out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": abandonRes.LineageID,
	}); !isErr {
		t.Fatalf("expected odd_review_run_lenses to reject an abandoned lineage, got %s", out)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

// TestMCPReviewRunLensesRefuterFinishesBetweenPollsCorrectionRequiredAndEscalated covers
// RESILIENCE-1 / REL-1: an external review-refuter batch that finishes BETWEEN polls must
// still be re-attachable via odd_review_run_lenses(lineageId) so the model collects the
// completed result instead of orphaning the batch (correction_required case) or losing the
// escalation (unknown verdict case).
func TestMCPReviewRunLensesRefuterFinishesBetweenPollsCorrectionRequiredAndEscalated(t *testing.T) {
	cases := []struct {
		name       string
		verdict    string
		wantStatus string
	}{
		{name: "confirmed verdict yields correction_required", verdict: rdd.VerdictConfirmed, wantStatus: rdd.StatusCorrectionReq},
		{name: "unknown verdict yields escalated", verdict: rdd.VerdictUnknown, wantStatus: rdd.StatusEscalated},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gate := make(chan struct{})
			var mu sync.Mutex
			calls := 0

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				idx := calls
				calls++
				mu.Unlock()

				// Hold the first LLM turn open so poll 1 observes status "running".
				if idx == 0 {
					select {
					case <-gate:
					case <-r.Context().Done():
						return
					}
				}

				w.Header().Set("Content-Type", "application/json")
				var toolName, toolArgs string
				switch idx {
				case 0:
					toolName = "read_review_blockers"
					toolArgs = `{}`
				case 1:
					toolName = "read_review_scope"
					toolArgs = `{"cursor":0}`
				case 2:
					toolName = "submit_review_findings"
					toolArgs = `{"refuterVerdicts":[{"findingId":"BLK-REF","verdict":"` + tc.verdict +
						`","rationale":"main.go:3 adjudicated against the frozen snapshot"}]}`
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": "l3", "model": "deepseek-v4-pro",
						"choices": []map[string]any{{
							"index": 0,
							"message": map[string]any{
								"role":              "assistant",
								"content":           "done",
								"reasoning_content": "done",
							},
							"finish_reason": "stop",
						}},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "l1", "model": "deepseek-v4-pro",
					"choices": []map[string]any{{
						"index": 0,
						"message": map[string]any{
							"role":              "assistant",
							"content":           "",
							"reasoning_content": "working",
							"tool_calls": []map[string]any{{
								"id":   "call_" + toolName,
								"type": "function",
								"function": map[string]any{
									"name":      toolName,
									"arguments": toolArgs,
								},
							}},
						},
						"finish_reason": "tool_calls",
					}},
				})
			}))
			defer srv.Close()

			repo := initMCPRepo(t)
			if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(21) }\n"), 0o644); err != nil {
				t.Fatalf("write main.go: %v", err)
			}
			profiles := config.DefaultProfilesConfig()
			profiles.ActiveProfile = "deepseek-hybrid"
			ds := profiles.Providers["deepseek"]
			ds.BaseURL = srv.URL + "/v1"
			profiles.Providers["deepseek"] = ds
			if err := config.SaveProfiles(repo, profiles); err != nil {
				t.Fatalf("SaveProfiles: %v", err)
			}

			server := NewServer(ServerConfig{
				Workspace: repo,
				LookupEnv: func(k string) (string, bool) {
					if k == "DEEPSEEK_API_KEY" {
						return "ds-secret", true
					}
					return "", false
				},
			})

			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			serveDone := make(chan error, 1)
			go func() {
				serveDone <- server.Serve(ctx, inR, outW)
				_ = outW.Close()
			}()

			cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
			_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
			cli.notify("notifications/initialized", map[string]any{})

			startRes := startAndGrantLineage(t, cli, "external refuter finish-between-polls coverage")

			submitOut, isErr := cli.callTool("odd_review_submit", map[string]any{
				"lineageId": startRes.LineageID,
				"lens":      "risk",
				"findings": []map[string]any{{
					"id":        "BLK-REF",
					"severity":  "SEVERE",
					"causality": "candidate",
					"location":  "main.go:3",
					"claim":     "candidate severe blocker forcing the external refuter phase",
				}},
			})
			if isErr {
				t.Fatalf("odd_review_submit failed: %s", submitOut)
			}

			// Poll 1: refuter batch starts and is still running (first LLM turn gated).
			poll1Out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
				"lineageId":   startRes.LineageID,
				"waitSeconds": 0,
			})
			if isErr {
				t.Fatalf("poll 1 failed: %s", poll1Out)
			}
			var poll1 struct {
				Status        string   `json:"status"`
				RunningLenses []string `json:"runningLenses"`
			}
			if err := json.Unmarshal([]byte(poll1Out), &poll1); err != nil {
				t.Fatalf("unmarshal poll 1: %v\n%s", err, poll1Out)
			}
			if poll1.Status != "running" {
				t.Fatalf("poll 1 status = %q, want running: %s", poll1.Status, poll1Out)
			}
			if len(poll1.RunningLenses) != 1 || poll1.RunningLenses[0] != rdd.LensRefuter {
				t.Fatalf("poll 1 runningLenses = %v, want [%s]: %s", poll1.RunningLenses, rdd.LensRefuter, poll1Out)
			}

			// Let the external refuter finish entirely between poll 1 and poll 2.
			close(gate)

			deadline := time.Now().Add(5 * time.Second)
			var settledStatus string
			for time.Now().Before(deadline) {
				stOut, stErr := cli.callTool("odd_review_status", map[string]any{"lineageId": startRes.LineageID})
				if !stErr {
					var stRes struct {
						Status string `json:"status"`
					}
					if err := json.Unmarshal([]byte(stOut), &stRes); err == nil {
						settledStatus = stRes.Status
						if settledStatus == tc.wantStatus {
							break
						}
					}
				}
				time.Sleep(5 * time.Millisecond)
			}
			if settledStatus != tc.wantStatus {
				t.Fatalf("lineage status before poll 2 = %q, want %q", settledStatus, tc.wantStatus)
			}

			// Poll 2: re-attach by lineageId only (no lenses) must return the finished batch.
			poll2Out, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
				"lineageId": startRes.LineageID,
			})
			if isErr {
				t.Fatalf("re-attach after the refuter finished between polls failed: %s", poll2Out)
			}
			var poll2 struct {
				Status         string `json:"status"`
				ExecutedLenses []struct {
					Lens               string `json:"lens"`
					SubmittedToLineage bool   `json:"submittedToLineage"`
					FallbackToNative   bool   `json:"fallbackToNative"`
				} `json:"executedLenses"`
				ReviewStatus rdd.LineageStatus `json:"reviewStatus"`
			}
			if err := json.Unmarshal([]byte(poll2Out), &poll2); err != nil {
				t.Fatalf("unmarshal poll 2: %v\n%s", err, poll2Out)
			}
			if poll2.Status != "completed" {
				t.Fatalf("poll 2 status = %q, want completed: %s", poll2.Status, poll2Out)
			}
			if len(poll2.ExecutedLenses) != 1 {
				t.Fatalf("poll 2 executedLenses = %+v, want exactly one refuter entry: %s", poll2.ExecutedLenses, poll2Out)
			}
			if poll2.ExecutedLenses[0].Lens != rdd.LensRefuter {
				t.Fatalf("poll 2 executedLenses[0].lens = %q, want %q: %s", poll2.ExecutedLenses[0].Lens, rdd.LensRefuter, poll2Out)
			}
			if !poll2.ExecutedLenses[0].SubmittedToLineage {
				t.Fatalf("poll 2 executedLenses[0].submittedToLineage = false, want true: %s", poll2Out)
			}
			if poll2.ExecutedLenses[0].FallbackToNative {
				t.Fatalf("poll 2 executedLenses[0].fallbackToNative = true, want false: %s", poll2Out)
			}
			if poll2.ReviewStatus.Status != tc.wantStatus {
				t.Fatalf("poll 2 reviewStatus.status = %q, want %q: %s", poll2.ReviewStatus.Status, tc.wantStatus, poll2Out)
			}

			_ = inW.Close()
			if err := <-serveDone; err != nil {
				t.Fatalf("Serve error: %v", err)
			}
		})
	}
}

func startAndGrantLineage(t *testing.T, cli *rpcClient, reason string) rdd.StartResult {
	t.Helper()
	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": reason,
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	if err := json.Unmarshal([]byte(startOut), &startRes); err != nil {
		t.Fatalf("unmarshal StartResult: %v\n%s", err, startOut)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent failed")
	}
	return startRes
}

func TestMCPReviewRunLensesNativeRefuterReturnsNativePending(t *testing.T) {
	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(13) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	server := NewServer(ServerConfig{Workspace: repo})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "native refuter pending routing",
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	if err := json.Unmarshal([]byte(startOut), &startRes); err != nil {
		t.Fatalf("unmarshal StartResult: %v\n%s", err, startOut)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent failed")
	}

	submitOut, isErr := cli.callTool("odd_review_submit", map[string]any{
		"lineageId": startRes.LineageID,
		"lens":      "risk",
		"findings": []map[string]any{
			{
				"id":        "BLK-1",
				"severity":  "SEVERE",
				"causality": "candidate",
				"location":  "main.go:1",
				"claim":     "candidate severe blocker for the native refuter pass",
			},
		},
	})
	if isErr {
		t.Fatalf("odd_review_submit failed: %s", submitOut)
	}

	statusOut, isErr := cli.callTool("odd_review_status", map[string]any{"lineageId": startRes.LineageID})
	if isErr {
		t.Fatalf("odd_review_status failed: %s", statusOut)
	}
	if !strings.Contains(statusOut, rdd.StatusCollectingRefuter) {
		t.Fatalf("expected lineage status %q after severe blocker submit, got: %s", rdd.StatusCollectingRefuter, statusOut)
	}

	type nativeRunResult struct {
		LineageID           string            `json:"lineageId"`
		Status              string            `json:"status"`
		ExecutedLenses      []json.RawMessage `json:"executedLenses"`
		NativeLensesPending []string          `json:"nativeLensesPending"`
		NextAction          string            `json:"nextAction"`
		ReviewStatus        rdd.LineageStatus `json:"reviewStatus"`
	}
	assertNativePending := func(label, out string) {
		t.Helper()
		var res nativeRunResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("%s: unmarshal result: %v\n%s", label, err, out)
		}
		if res.Status != "completed" {
			t.Fatalf("%s: status = %q, want completed: %s", label, res.Status, out)
		}
		if len(res.ExecutedLenses) != 0 {
			t.Fatalf("%s: expected no executedLenses for a native-only refuter, got %d: %s", label, len(res.ExecutedLenses), out)
		}
		if len(res.NativeLensesPending) != 1 || res.NativeLensesPending[0] != "review-refuter" {
			t.Fatalf("%s: nativeLensesPending = %v, want [review-refuter]: %s", label, res.NativeLensesPending, out)
		}
		if !strings.Contains(res.NextAction, "review-refuter") {
			t.Fatalf("%s: nextAction = %q, want it to mention review-refuter", label, res.NextAction)
		}
		if res.ReviewStatus.Status != rdd.StatusCollectingRefuter {
			t.Fatalf("%s: reviewStatus.status = %q, want %q: %s", label, res.ReviewStatus.Status, rdd.StatusCollectingRefuter, out)
		}
	}

	implicitOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses (implicit refuter) failed: %s", implicitOut)
	}
	assertNativePending("implicit refuter", implicitOut)

	explicitOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
		"lenses":    []string{"refuter"},
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses (explicit refuter) failed: %s", explicitOut)
	}
	assertNativePending("explicit refuter", explicitOut)

	staleOut, isErr := cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId": startRes.LineageID,
		"lenses":    []string{"risk"},
	})
	if !isErr {
		t.Fatalf("expected tool error for lenses=[risk] during collecting_refuter, got: %s", staleOut)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

// scopePageView decodes an odd_review_scope page while distinguishing an omitted
// "content" key (diff-first scope) from an explicitly empty one.
type scopePageView struct {
	Mode           string `json:"mode"`
	HasMore        bool   `json:"hasMore"`
	NextCursor     int    `json:"nextCursor"`
	RequestContext string `json:"requestContext"`
	Files          []struct {
		Path       string  `json:"path"`
		Diff       string  `json:"diff"`
		Content    *string `json:"content"`
		TotalLines int     `json:"totalLines"`
	} `json:"files"`
}

// frozenFileRangeView decodes an odd_review_file response.
type frozenFileRangeView struct {
	LineageID  string `json:"lineageId"`
	Path       string `json:"path"`
	StartLine  int    `json:"startLine"`
	EndLine    int    `json:"endLine"`
	TotalLines int    `json:"totalLines"`
	HasMore    bool   `json:"hasMore"`
	Content    string `json:"content"`
}

func findScopeFileView(t *testing.T, page scopePageView, path string) int {
	t.Helper()
	for i := range page.Files {
		if page.Files[i].Path == path {
			return i
		}
	}
	t.Fatalf("scope page missing file %q: %+v", path, page.Files)
	return -1
}

func TestMCPReviewScopeModeDiffAndFrozenFileRangeReads(t *testing.T) {
	repo := initMCPRepo(t)
	const frozenMain = "package main\n\nfunc main() { println(1) }\n// trailing frozen line\n"
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte(frozenMain), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	const envSecret = "SUPER_SECRET_ENV_TOKEN"
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("API_KEY="+envSecret+"\n"), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	server := NewServer(ServerConfig{Workspace: repo})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":            []string{"risk"},
		"lensesReason":      "diff-first scope plus frozen file ranges",
		"untrackedScope":    rdd.UntrackedScopeSelect,
		"intendedUntracked": []string{".env"},
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	if err := json.Unmarshal([]byte(startOut), &startRes); err != nil {
		t.Fatalf("unmarshal StartResult: %v\n%s", err, startOut)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent failed")
	}

	// 1. Omitting mode must preserve the fully backward-compatible full payload.
	fullOut, isErr := cli.callTool("odd_review_scope", map[string]any{
		"lineageId": startRes.LineageID,
		"cursor":    0,
		"limit":     10,
	})
	if isErr {
		t.Fatalf("odd_review_scope (default mode) failed: %s", fullOut)
	}
	var fullPage scopePageView
	if err := json.Unmarshal([]byte(fullOut), &fullPage); err != nil {
		t.Fatalf("unmarshal full scope page: %v\n%s", err, fullOut)
	}
	if fullPage.Mode != "" {
		t.Fatalf("default scope page mode = %q, want empty (full)", fullPage.Mode)
	}
	mainIdx := findScopeFileView(t, fullPage, "main.go")
	if fullPage.Files[mainIdx].Content == nil || *fullPage.Files[mainIdx].Content != frozenMain {
		t.Fatalf("default scope main.go content = %v, want full frozen content", fullPage.Files[mainIdx].Content)
	}
	if fullPage.Files[mainIdx].TotalLines != 0 {
		t.Fatalf("default scope main.go totalLines = %d, want 0", fullPage.Files[mainIdx].TotalLines)
	}
	envIdx := findScopeFileView(t, fullPage, ".env")
	if fullPage.Files[envIdx].Content == nil || *fullPage.Files[envIdx].Content != "[REDACTED SENSITIVE FILE CONTENT]" {
		t.Fatalf("default scope .env content = %v, want redaction placeholder", fullPage.Files[envIdx].Content)
	}

	// 2. mode:"diff" must omit content and expose totalLines + mode:"diff".
	diffOut, isErr := cli.callTool("odd_review_scope", map[string]any{
		"lineageId": startRes.LineageID,
		"cursor":    0,
		"limit":     10,
		"mode":      rdd.ScopeModeDiff,
	})
	if isErr {
		t.Fatalf("odd_review_scope (diff mode) failed: %s", diffOut)
	}
	var diffPage scopePageView
	if err := json.Unmarshal([]byte(diffOut), &diffPage); err != nil {
		t.Fatalf("unmarshal diff scope page: %v\n%s", err, diffOut)
	}
	if diffPage.Mode != rdd.ScopeModeDiff {
		t.Fatalf("diff scope page mode = %q, want %q", diffPage.Mode, rdd.ScopeModeDiff)
	}
	diffMainIdx := findScopeFileView(t, diffPage, "main.go")
	if diffPage.Files[diffMainIdx].Content != nil {
		t.Fatalf("diff scope main.go leaked content %q, want it omitted", *diffPage.Files[diffMainIdx].Content)
	}
	if diffPage.Files[diffMainIdx].TotalLines != 4 {
		t.Fatalf("diff scope main.go totalLines = %d, want 4", diffPage.Files[diffMainIdx].TotalLines)
	}
	if strings.Contains(diffOut, envSecret) {
		t.Fatalf("diff scope leaked the .env secret: %s", diffOut)
	}

	// 3. Live worktree edits must never leak into frozen range reads.
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { /* LIVE MUTATION */ }\n"), 0o644); err != nil {
		t.Fatalf("mutate live main.go: %v", err)
	}
	rangeOut, isErr := cli.callTool("odd_review_file", map[string]any{
		"lineageId": startRes.LineageID,
		"path":      "main.go",
		"startLine": 3,
		"endLine":   3,
	})
	if isErr {
		t.Fatalf("odd_review_file failed: %s", rangeOut)
	}
	if strings.Contains(rangeOut, "LIVE MUTATION") {
		t.Fatalf("odd_review_file leaked the live worktree: %s", rangeOut)
	}
	var rangeRes frozenFileRangeView
	if err := json.Unmarshal([]byte(rangeOut), &rangeRes); err != nil {
		t.Fatalf("unmarshal frozen file range: %v\n%s", err, rangeOut)
	}
	if rangeRes.Path != "main.go" || rangeRes.StartLine != 3 || rangeRes.EndLine != 3 {
		t.Fatalf("frozen file range bounds = %+v, want main.go 3..3", rangeRes)
	}
	if rangeRes.TotalLines != 4 || !rangeRes.HasMore {
		t.Fatalf("frozen file range total/more = %d/%v, want 4/true", rangeRes.TotalLines, rangeRes.HasMore)
	}
	if want := "3: func main() { println(1) }\n"; rangeRes.Content != want {
		t.Fatalf("frozen file range content = %q, want exact frozen %q", rangeRes.Content, want)
	}

	// 4. Paths outside the frozen snapshot must be rejected.
	missingOut, isErr := cli.callTool("odd_review_file", map[string]any{
		"lineageId": startRes.LineageID,
		"path":      "not-frozen.go",
	})
	if !isErr || !strings.Contains(missingOut, "not part of frozen snapshot") {
		t.Fatalf("odd_review_file on missing path unexpected (err=%v): %s", isErr, missingOut)
	}

	// 5. Sensitive frozen paths stay redacted in range reads.
	envOut, isErr := cli.callTool("odd_review_file", map[string]any{
		"lineageId": startRes.LineageID,
		"path":      ".env",
	})
	if isErr {
		t.Fatalf("odd_review_file(.env) failed: %s", envOut)
	}
	if strings.Contains(envOut, envSecret) {
		t.Fatalf("odd_review_file leaked the .env secret: %s", envOut)
	}
	var envRange frozenFileRangeView
	if err := json.Unmarshal([]byte(envOut), &envRange); err != nil {
		t.Fatalf("unmarshal .env frozen range: %v\n%s", err, envOut)
	}
	if envRange.Content != "[REDACTED SENSITIVE FILE CONTENT]" {
		t.Fatalf("odd_review_file(.env) content = %q, want redaction placeholder", envRange.Content)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPExternalLensUsesDiffFirstScopeAndFrozenFileRange(t *testing.T) {
	const frozenMain = "package main\n\nfunc main() { println(2) }\n// frozen tail\n"
	var (
		seenToolNames     []string
		toolNamesRecorded atomic.Bool
		sawDiffScope      atomic.Bool
		sawFrozenRange    atomic.Bool
		sawSubmitted      atomic.Bool
		postSubmitTurns   atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if rawTools, ok := payload["tools"].([]any); ok && toolNamesRecorded.CompareAndSwap(false, true) {
			for _, rawTool := range rawTools {
				fn, _ := rawTool.(map[string]any)["function"].(map[string]any)
				name, _ := fn["name"].(string)
				seenToolNames = append(seenToolNames, name)
			}
		}
		msgs, _ := payload["messages"].([]any)
		toolOutputs := make([]string, 0, len(msgs))
		for _, rawM := range msgs {
			m, _ := rawM.(map[string]any)
			if m == nil || m["role"] != "tool" {
				continue
			}
			content, _ := m["content"].(string)
			toolOutputs = append(toolOutputs, content)
		}

		w.Header().Set("Content-Type", "application/json")
		switch len(toolOutputs) {
		case 0:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "d1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading diff-first scope",
						"tool_calls": []map[string]any{{
							"id":   "call_scope",
							"type": "function",
							"function": map[string]any{
								"name":      "read_review_scope",
								"arguments": `{"cursor":0}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 1:
			scopeOut := toolOutputs[0]
			var scopeRes scopePageView
			if err := json.Unmarshal([]byte(scopeOut), &scopeRes); err != nil {
				t.Errorf("read_review_scope output is not valid JSON: %v\n%s", err, scopeOut)
			} else {
				if scopeRes.Mode != rdd.ScopeModeDiff {
					t.Errorf("read_review_scope default mode = %q, want %q", scopeRes.Mode, rdd.ScopeModeDiff)
				}
				found := false
				for _, f := range scopeRes.Files {
					if f.Path != "main.go" {
						continue
					}
					found = true
					if f.Content != nil {
						t.Errorf("diff-first read_review_scope leaked full content for main.go: %s", scopeOut)
					}
					if f.TotalLines != 4 {
						t.Errorf("diff-first read_review_scope main.go totalLines = %d, want 4", f.TotalLines)
					}
				}
				if !found {
					t.Errorf("read_review_scope output missing main.go: %s", scopeOut)
				}
				if !strings.Contains(scopeOut, "totalLines") {
					t.Errorf("read_review_scope output missing totalLines metadata: %s", scopeOut)
				}
				sawDiffScope.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "d2", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "pulling surrounding frozen context",
						"tool_calls": []map[string]any{{
							"id":   "call_file",
							"type": "function",
							"function": map[string]any{
								"name":      "read_review_file",
								"arguments": `{"path":"main.go","startLine":1,"endLine":2}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 2:
			fileOut := toolOutputs[1]
			var fileRes frozenFileRangeView
			if err := json.Unmarshal([]byte(fileOut), &fileRes); err != nil {
				t.Errorf("read_review_file output is not valid JSON: %v\n%s", err, fileOut)
			} else {
				if fileRes.Path != "main.go" || fileRes.StartLine != 1 || fileRes.EndLine != 2 {
					t.Errorf("read_review_file bounds = %+v, want main.go 1..2", fileRes)
				}
				if want := "1: package main\n2: \n"; fileRes.Content != want {
					t.Errorf("read_review_file content = %q, want %q", fileRes.Content, want)
				}
				if fileRes.TotalLines != 4 || !fileRes.HasMore {
					t.Errorf("read_review_file total/more = %d/%v, want 4/true", fileRes.TotalLines, fileRes.HasMore)
				}
				sawFrozenRange.Store(true)
			}
			sawSubmitted.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "d3", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "submitting findings",
						"tool_calls": []map[string]any{{
							"id":   "call_submit",
							"type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": `{"findings":[{"id":"R-DIFF-1","severity":"WARNING","causality":"candidate","location":"main.go:3","claim":"diff-first review note"}]}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			postSubmitTurns.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "dN", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": "unexpected extra turn",
					},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte(frozenMain), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	startOut, isErr := cli.callTool("odd_review_start", map[string]any{
		"lenses":       []string{"risk"},
		"lensesReason": "diff-first external lens with frozen range reads",
	})
	if isErr {
		t.Fatalf("odd_review_start failed: %s", startOut)
	}
	var startRes rdd.StartResult
	if err := json.Unmarshal([]byte(startOut), &startRes); err != nil {
		t.Fatalf("unmarshal StartResult: %v\n%s", err, startOut)
	}
	if _, isErr := cli.callTool("odd_review_consent", map[string]any{
		"lineageId":      startRes.LineageID,
		"answer":         "granted",
		"consentBinding": startRes.ConsentBinding,
	}); isErr {
		t.Fatal("odd_review_consent failed")
	}

	runOut, isErr := cli.callTool("odd_external_run", map[string]any{
		"role":      "review-risk",
		"lineageId": startRes.LineageID,
		"task":      "Review the frozen diff-first snapshot.",
	})
	if isErr {
		t.Fatalf("odd_external_run(review-risk) failed: %s", runOut)
	}
	var runObj map[string]any
	if err := json.Unmarshal([]byte(runOut), &runObj); err != nil {
		t.Fatalf("unmarshal runOut: %v\n%s", err, runOut)
	}
	if runObj["status"] != "completed" || runObj["submittedToLineage"] != true {
		t.Fatalf("unexpected review-risk runObj: %s", runOut)
	}

	exposed := make(map[string]bool, len(seenToolNames))
	for _, name := range seenToolNames {
		exposed[name] = true
	}
	for _, want := range []string{"read_review_scope", "read_review_file", "submit_review_findings"} {
		if !exposed[want] {
			t.Fatalf("external lens tools missing %q: %v", want, seenToolNames)
		}
	}
	if !sawDiffScope.Load() {
		t.Fatal("external lens never observed the diff-first read_review_scope payload")
	}
	if !sawFrozenRange.Load() {
		t.Fatal("external lens never observed the frozen read_review_file range")
	}
	if !sawSubmitted.Load() {
		t.Fatal("external lens never submitted its findings")
	}
	if n := postSubmitTurns.Load(); n != 0 {
		t.Fatalf("external lens made %d post-submit LLM turns, want 0", n)
	}

	statusOut, isErr := cli.callTool("odd_review_status", map[string]any{"lineageId": startRes.LineageID})
	if isErr || !strings.Contains(statusOut, rdd.StatusApprovedPending) {
		t.Fatalf("odd_review_status unexpected (err=%v): %s", isErr, statusOut)
	}

	_ = inW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// S13: temporary maxTurns / maxReviewFileReads caps + review file-read telemetry
// ---------------------------------------------------------------------------

// s13Harness owns an in-process MCP server served over pipes for the S13 budget
// tests (temporary cap validation, telemetry, and overflow guidance).
type s13Harness struct {
	cli       *rpcClient
	inW       *io.PipeWriter
	serveDone chan error
}

func newS13Harness(t *testing.T, repo string) *s13Harness {
	t.Helper()
	server := NewServer(ServerConfig{
		Workspace: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret", true
			}
			return "", false
		},
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	cli := &rpcClient{t: t, pw: inW, reader: bufio.NewReader(outR)}
	_ = cli.call("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	cli.notify("notifications/initialized", map[string]any{})

	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case err := <-serveDone:
			if err != nil {
				t.Errorf("Serve error: %v", err)
			}
		case <-time.After(10 * time.Second):
			cancel()
			<-serveDone
			t.Errorf("Serve did not stop within 10s")
		}
		cancel()
	})
	return &s13Harness{cli: cli, inW: inW, serveDone: serveDone}
}

// configureS13ExternalProfile routes the external review roles at an httptest
// OpenAI-compatible provider through the deepseek-hybrid profile.
func configureS13ExternalProfile(t *testing.T, repo, baseURL string) {
	t.Helper()
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = baseURL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
}

// decodeS13ToolOutputs returns the persisted tool payloads of a chat request.
func decodeS13ToolOutputs(payload map[string]any) []string {
	msgs, _ := payload["messages"].([]any)
	out := make([]string, 0, len(msgs))
	for _, rawM := range msgs {
		m, _ := rawM.(map[string]any)
		if m == nil || m["role"] != "tool" {
			continue
		}
		content, _ := m["content"].(string)
		out = append(out, content)
	}
	return out
}

// writeS13ChatResponse emits either a single tool call (toolName != "") or a
// plain-text assistant turn.
func writeS13ChatResponse(w http.ResponseWriter, toolName, callID, argsJSON, content string) {
	w.Header().Set("Content-Type", "application/json")
	msg := map[string]any{"role": "assistant", "content": content}
	finish := "stop"
	if toolName != "" {
		finish = "tool_calls"
		msg["tool_calls"] = []map[string]any{{
			"id":   callID,
			"type": "function",
			"function": map[string]any{
				"name":      toolName,
				"arguments": argsJSON,
			},
		}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "s13", "model": "deepseek-v4-pro",
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
	})
}

// s13ReviewTelemetry is the shared telemetry shape of executedLenses entries and
// odd_external_run responses.
type s13ReviewTelemetry struct {
	Lens                    string `json:"lens,omitempty"`
	Role                    string `json:"role,omitempty"`
	Status                  string `json:"status"`
	SubmittedToLineage      bool   `json:"submittedToLineage"`
	FallbackToNative        bool   `json:"fallbackToNative,omitempty"`
	ReviewFileReadsUsed     int    `json:"reviewFileReadsUsed"`
	ReviewFileReadsLimit    int    `json:"reviewFileReadsLimit"`
	ReviewFileReadBudgetHit bool   `json:"reviewFileReadBudgetHit"`
}

func TestS13ToolsListSchemasExposeTemporaryBudgetCaps(t *testing.T) {
	repo := initMCPRepo(t)
	h := newS13Harness(t, repo)

	listResp := h.cli.call("tools/list", map[string]any{})
	toolsRaw := listResp["result"].(map[string]any)["tools"].([]any)
	byName := make(map[string]map[string]any, len(toolsRaw))
	for _, raw := range toolsRaw {
		obj := raw.(map[string]any)
		byName[obj["name"].(string)] = obj
	}

	propsOf := func(toolName string) map[string]any {
		t.Helper()
		toolObj, ok := byName[toolName]
		if !ok {
			t.Fatalf("tools/list missing %s", toolName)
		}
		return toolObj["inputSchema"].(map[string]any)["properties"].(map[string]any)
	}
	assertIntCap := func(toolName, propName string, wantMin, wantMax int) {
		t.Helper()
		props := propsOf(toolName)
		prop, ok := props[propName].(map[string]any)
		if !ok {
			t.Fatalf("%s missing %q property: %+v", toolName, propName, props)
		}
		if prop["type"] != "integer" {
			t.Fatalf("%s.%s type = %v, want integer", toolName, propName, prop["type"])
		}
		if prop["minimum"] != float64(wantMin) {
			t.Fatalf("%s.%s minimum = %v, want %d", toolName, propName, prop["minimum"], wantMin)
		}
		if prop["maximum"] != float64(wantMax) {
			t.Fatalf("%s.%s maximum = %v, want %d", toolName, propName, prop["maximum"], wantMax)
		}
		desc, _ := prop["description"].(string)
		if strings.TrimSpace(desc) == "" {
			t.Fatalf("%s.%s is missing guidance description", toolName, propName)
		}
	}

	assertIntCap("odd_review_run_lenses", "maxTurns", 1, llm.MaxTemporaryTurns)
	assertIntCap("odd_review_run_lenses", "maxReviewFileReads", 1, llm.MaxTemporaryReviewFileReads)
	assertIntCap("odd_external_run", "maxReviewFileReads", 1, llm.MaxTemporaryReviewFileReads)
	assertIntCap("odd_external_continue", "maxReviewFileReads", 1, llm.MaxTemporaryReviewFileReads)

	// The temporary-cap guidance must point the orchestrator at ask_question.
	runLensesDesc, _ := propsOf("odd_review_run_lenses")["maxReviewFileReads"].(map[string]any)["description"].(string)
	if !strings.Contains(runLensesDesc, "ask_question") {
		t.Fatalf("odd_review_run_lenses.maxReviewFileReads description = %q, want ask_question guidance", runLensesDesc)
	}
}

func TestS13ReviewRunLensesRejectsOutOfRangeTemporaryCaps(t *testing.T) {
	repo := initMCPRepo(t)
	h := newS13Harness(t, repo)

	cases := []struct {
		name    string
		tool    string
		args    map[string]any
		wantSub string
	}{
		{
			name:    "run_lenses negative maxReviewFileReads",
			tool:    "odd_review_run_lenses",
			args:    map[string]any{"lineageId": "lineage-s13", "maxReviewFileReads": -1},
			wantSub: "maxReviewFileReads must be between 1 and 24 (got -1)",
		},
		{
			name:    "run_lenses maxReviewFileReads above ceiling",
			tool:    "odd_review_run_lenses",
			args:    map[string]any{"lineageId": "lineage-s13", "maxReviewFileReads": 25},
			wantSub: "maxReviewFileReads must be between 1 and 24 (got 25)",
		},
		{
			name:    "run_lenses negative maxTurns",
			tool:    "odd_review_run_lenses",
			args:    map[string]any{"lineageId": "lineage-s13", "maxTurns": -1},
			wantSub: "maxTurns must be between 1 and 40 (got -1)",
		},
		{
			name:    "run_lenses maxTurns above ceiling",
			tool:    "odd_review_run_lenses",
			args:    map[string]any{"lineageId": "lineage-s13", "maxTurns": 41},
			wantSub: "maxTurns must be between 1 and 40 (got 41)",
		},
		{
			name:    "external_run maxReviewFileReads above ceiling",
			tool:    "odd_external_run",
			args:    map[string]any{"role": "review-risk", "task": "review", "maxReviewFileReads": 25},
			wantSub: "maxReviewFileReads must be between 1 and 24 (got 25)",
		},
		{
			name:    "external_continue maxReviewFileReads above ceiling",
			tool:    "odd_external_continue",
			args:    map[string]any{"taskId": "task-s13", "prompt": "continue", "maxReviewFileReads": 25},
			wantSub: "maxReviewFileReads must be between 1 and 24 (got 25)",
		},
	}

	for _, tc := range cases {
		out, isErr := h.cli.callTool(tc.tool, tc.args)
		if !isErr {
			t.Fatalf("%s: expected tool error for out-of-range temporary cap, got: %s", tc.name, out)
		}
		if !strings.Contains(out, tc.wantSub) {
			t.Fatalf("%s: error = %q, want it to contain %q", tc.name, out, tc.wantSub)
		}
	}
}

func TestS13ReviewRunLensesTemporaryMaxReviewFileReadsAndTelemetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		toolOutputs := decodeS13ToolOutputs(payload)

		// toolOutputs[0] is always the read_review_scope page, so the frozen range
		// read payloads are toolOutputs[1] and toolOutputs[2].
		switch len(toolOutputs) {
		case 0:
			writeS13ChatResponse(w, "read_review_scope", "call_scope", `{"cursor":0}`, "")
		case 1:
			writeS13ChatResponse(w, "read_review_file", "call_file_1", `{"path":"main.go","startLine":1,"endLine":2}`, "")
		case 2:
			var firstRead struct {
				FileReadsUsed      int `json:"fileReadsUsed"`
				MaxFileReads       int `json:"maxFileReads"`
				RemainingFileReads int `json:"remainingFileReads"`
			}
			if err := json.Unmarshal([]byte(toolOutputs[1]), &firstRead); err != nil {
				t.Errorf("first read_review_file output is not valid JSON: %v\n%s", err, toolOutputs[1])
			} else if firstRead.MaxFileReads != 2 || firstRead.FileReadsUsed != 1 || firstRead.RemainingFileReads != 1 {
				t.Errorf("first read_review_file budget metadata = %+v, want used 1 / max 2 / remaining 1", firstRead)
			}
			writeS13ChatResponse(w, "read_review_file", "call_file_2", `{"path":"main.go","startLine":3,"endLine":4}`, "")
		case 3:
			var secondRead struct {
				FileReadsUsed      int    `json:"fileReadsUsed"`
				MaxFileReads       int    `json:"maxFileReads"`
				RemainingFileReads int    `json:"remainingFileReads"`
				Note               string `json:"note"`
			}
			if err := json.Unmarshal([]byte(toolOutputs[2]), &secondRead); err != nil {
				t.Errorf("second read_review_file output is not valid JSON: %v\n%s", err, toolOutputs[2])
			} else {
				if secondRead.MaxFileReads != 2 || secondRead.FileReadsUsed != 2 || secondRead.RemainingFileReads != 0 {
					t.Errorf("second read_review_file budget metadata = %+v, want used 2 / max 2 / remaining 0", secondRead)
				}
				if !strings.Contains(secondRead.Note, "budget exhausted") {
					t.Errorf("second read_review_file note = %q, want exhausted-budget guidance", secondRead.Note)
				}
			}
			writeS13ChatResponse(w, "submit_review_findings", "call_submit",
				`{"findings":[{"id":"S13-READS-1","severity":"WARNING","causality":"candidate","location":"main.go:3","claim":"bounded read budget telemetry"}]}`, "")
		default:
			writeS13ChatResponse(w, "", "", "", "lens complete")
		}
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(13) }\n// s13 tail\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	configureS13ExternalProfile(t, repo, srv.URL)
	h := newS13Harness(t, repo)

	startRes := startAndGrantLineage(t, h.cli, "S13 temporary review file-read budget")

	runOut, isErr := h.cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId":          startRes.LineageID,
		"waitSeconds":        30,
		"maxReviewFileReads": 2,
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses(maxReviewFileReads=2) failed: %s", runOut)
	}
	var runRes struct {
		Status         string               `json:"status"`
		ExecutedLenses []s13ReviewTelemetry `json:"executedLenses"`
		NextAction     string               `json:"nextAction"`
	}
	if err := json.Unmarshal([]byte(runOut), &runRes); err != nil {
		t.Fatalf("unmarshal odd_review_run_lenses result: %v\n%s", err, runOut)
	}
	if runRes.Status != llm.TaskStatusCompleted {
		t.Fatalf("status = %q, want %q: %s", runRes.Status, llm.TaskStatusCompleted, runOut)
	}
	if len(runRes.ExecutedLenses) != 1 {
		t.Fatalf("executedLenses len = %d, want 1: %s", len(runRes.ExecutedLenses), runOut)
	}
	lens := runRes.ExecutedLenses[0]
	if lens.Lens != "risk" || lens.Status != llm.TaskStatusCompleted || !lens.SubmittedToLineage {
		t.Fatalf("unexpected executed lens result %+v (want completed risk lens that submitted): %s", lens, runOut)
	}
	if lens.ReviewFileReadsUsed != 2 {
		t.Fatalf("reviewFileReadsUsed = %d, want 2: %s", lens.ReviewFileReadsUsed, runOut)
	}
	if lens.ReviewFileReadsLimit != 2 {
		t.Fatalf("reviewFileReadsLimit = %d, want 2 (temporary override): %s", lens.ReviewFileReadsLimit, runOut)
	}
	if !lens.ReviewFileReadBudgetHit {
		t.Fatalf("reviewFileReadBudgetHit = false, want true: %s", runOut)
	}

	// The same telemetry must be exposed on odd_external_run responses; use a fresh
	// lineage so the first one's lens state cannot interfere.
	if out, isErr := h.cli.callTool("odd_review_abandon", map[string]any{
		"lineageId": startRes.LineageID,
		"reason":    "S13 telemetry coverage complete",
	}); isErr {
		t.Fatalf("odd_review_abandon failed: %s", out)
	}
	secondRes := startAndGrantLineage(t, h.cli, "S13 external run telemetry")
	extOut, isErr := h.cli.callTool("odd_external_run", map[string]any{
		"role":               "review-risk",
		"lineageId":          secondRes.LineageID,
		"task":               "Review the frozen snapshot.",
		"waitSeconds":        30,
		"maxReviewFileReads": 2,
	})
	if isErr {
		t.Fatalf("odd_external_run(maxReviewFileReads=2) failed: %s", extOut)
	}
	var extRes s13ReviewTelemetry
	if err := json.Unmarshal([]byte(extOut), &extRes); err != nil {
		t.Fatalf("unmarshal odd_external_run result: %v\n%s", err, extOut)
	}
	if extRes.Status != llm.TaskStatusCompleted || !extRes.SubmittedToLineage {
		t.Fatalf("unexpected odd_external_run result %+v: %s", extRes, extOut)
	}
	if extRes.ReviewFileReadsUsed != 2 || extRes.ReviewFileReadsLimit != 2 || !extRes.ReviewFileReadBudgetHit {
		t.Fatalf("odd_external_run telemetry = %+v, want used 2 / limit 2 / budgetHit true: %s", extRes, extOut)
	}
}

func TestS13ReviewRunLensesMaxTurnsOverflowNextAction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		toolOutputs := decodeS13ToolOutputs(payload)

		// Burn the turn budget on frozen range reads without ever submitting.
		switch len(toolOutputs) {
		case 0:
			writeS13ChatResponse(w, "read_review_file", "call_file_1", `{"path":"main.go","startLine":1,"endLine":2}`, "")
		case 1:
			writeS13ChatResponse(w, "read_review_file", "call_file_2", `{"path":"main.go","startLine":3,"endLine":4}`, "")
		default:
			writeS13ChatResponse(w, "", "", "", "still reviewing")
		}
	}))
	defer srv.Close()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(14) }\n// s13 tail\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	configureS13ExternalProfile(t, repo, srv.URL)
	h := newS13Harness(t, repo)

	startRes := startAndGrantLineage(t, h.cli, "S13 max_turns overflow guidance")

	runOut, isErr := h.cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId":   startRes.LineageID,
		"waitSeconds": 30,
		"maxTurns":    2,
	})
	if isErr {
		t.Fatalf("odd_review_run_lenses(maxTurns=2) failed: %s", runOut)
	}
	var runRes struct {
		Status              string               `json:"status"`
		ExecutedLenses      []s13ReviewTelemetry `json:"executedLenses"`
		NativeLensesPending []string             `json:"nativeLensesPending"`
		NextAction          string               `json:"nextAction"`
	}
	if err := json.Unmarshal([]byte(runOut), &runRes); err != nil {
		t.Fatalf("unmarshal odd_review_run_lenses result: %v\n%s", err, runOut)
	}
	if len(runRes.ExecutedLenses) != 1 {
		t.Fatalf("executedLenses len = %d, want 1: %s", len(runRes.ExecutedLenses), runOut)
	}
	lens := runRes.ExecutedLenses[0]
	if lens.Status != llm.TaskStatusMaxTurns {
		t.Fatalf("executedLenses[0].status = %q, want %q: %s", lens.Status, llm.TaskStatusMaxTurns, runOut)
	}
	if lens.SubmittedToLineage {
		t.Fatalf("executedLenses[0].submittedToLineage = true, want false: %s", runOut)
	}
	if lens.FallbackToNative {
		t.Fatalf("executedLenses[0].fallbackToNative = true, want false: %s", runOut)
	}
	overflowRole := lens.Role
	if overflowRole == "" {
		overflowRole = "review-" + lens.Lens
	}
	for _, pending := range runRes.NativeLensesPending {
		if pending == overflowRole {
			t.Fatalf("nativeLensesPending = %v, must NOT contain max_turns lens role %q: %s", runRes.NativeLensesPending, overflowRole, runOut)
		}
	}
	if !strings.HasPrefix(runRes.NextAction, "External review lens(es) ["+lens.Lens+"] hit max_turns") {
		t.Fatalf("nextAction = %q, want it to lead with max_turns ask_question overflow gate", runRes.NextAction)
	}
	if strings.Contains(runRes.NextAction, "Include fallback_to_native") {
		t.Fatalf("nextAction = %q, must NOT contain \"Include fallback_to_native\"", runRes.NextAction)
	}
	for _, want := range []string{"ask_question", "maxTurns", "maxReviewFileReads", "native"} {
		if !strings.Contains(runRes.NextAction, want) {
			t.Fatalf("nextAction = %q, want it to mention %q", runRes.NextAction, want)
		}
	}
}

func TestS13ReviewRunLensesRejectsTemporaryCapsOnAttach(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	releaseServer := func() {
		releaseOnce.Do(func() { close(release) })
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		toolOutputs := decodeS13ToolOutputs(payload)
		switch len(toolOutputs) {
		case 0:
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			writeS13ChatResponse(w, "read_review_scope", "call_scope", `{"cursor":0}`, "")
		case 1:
			writeS13ChatResponse(w, "submit_review_findings", "call_submit",
				`{"findings":[{"id":"S13-ATTACH-1","severity":"WARNING","causality":"candidate","location":"main.go:1","claim":"attach without overrides completes cleanly"}]}`, "")
		default:
			writeS13ChatResponse(w, "", "", "", "lens complete")
		}
	}))
	defer srv.Close()
	defer releaseServer()

	repo := initMCPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(15) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	configureS13ExternalProfile(t, repo, srv.URL)
	h := newS13Harness(t, repo)

	startRes := startAndGrantLineage(t, h.cli, "S13 reject temporary caps on attach")

	// Launch the batch non-blockingly so it remains running on the server.
	initOut, isErr := h.cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId":   startRes.LineageID,
		"waitSeconds": 0,
	})
	if isErr {
		t.Fatalf("initial odd_review_run_lenses(waitSeconds=0) failed: %s", initOut)
	}
	var initRes struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(initOut), &initRes); err != nil {
		t.Fatalf("unmarshal initial odd_review_run_lenses result: %v\n%s", err, initOut)
	}
	if initRes.Status != llm.TaskStatusRunning {
		t.Fatalf("initial status = %q, want %q: %s", initRes.Status, llm.TaskStatusRunning, initOut)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for external lens HTTP request to reach mock server")
	}

	// Attaching to the in-flight batch with temporary caps must fail cleanly.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{
			name: "maxTurns override on attach",
			args: map[string]any{
				"lineageId":   startRes.LineageID,
				"waitSeconds": 0,
				"maxTurns":    10,
			},
		},
		{
			name: "maxReviewFileReads override on attach",
			args: map[string]any{
				"lineageId":          startRes.LineageID,
				"waitSeconds":        0,
				"maxReviewFileReads": 4,
			},
		},
	} {
		out, isErr := h.cli.callTool("odd_review_run_lenses", tc.args)
		if !isErr {
			t.Fatalf("%s: expected tool error, got success: %s", tc.name, out)
		}
		if !strings.Contains(out, "already-running") {
			t.Fatalf("%s: error = %q, want it to mention \"already-running\"", tc.name, out)
		}
		if !strings.Contains(out, "omit overrides") {
			t.Fatalf("%s: error = %q, want actionable \"omit overrides\" guidance", tc.name, out)
		}
	}

	// Polling without overrides attaches cleanly while the batch is still running.
	pollRunningOut, isErr := h.cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId":   startRes.LineageID,
		"waitSeconds": 0,
	})
	if isErr {
		t.Fatalf("polling without overrides while running failed: %s", pollRunningOut)
	}
	var pollRunningRes struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(pollRunningOut), &pollRunningRes); err != nil {
		t.Fatalf("unmarshal running poll result: %v\n%s", err, pollRunningOut)
	}
	if pollRunningRes.Status != llm.TaskStatusRunning {
		t.Fatalf("running poll status = %q, want %q: %s", pollRunningRes.Status, llm.TaskStatusRunning, pollRunningOut)
	}

	// Unblock the running lens and confirm polling without overrides completes cleanly.
	releaseServer()
	doneOut, isErr := h.cli.callTool("odd_review_run_lenses", map[string]any{
		"lineageId":   startRes.LineageID,
		"waitSeconds": 30,
	})
	if isErr {
		t.Fatalf("final poll without overrides failed: %s", doneOut)
	}
	var doneRes struct {
		Status         string               `json:"status"`
		ExecutedLenses []s13ReviewTelemetry `json:"executedLenses"`
	}
	if err := json.Unmarshal([]byte(doneOut), &doneRes); err != nil {
		t.Fatalf("unmarshal completed poll result: %v\n%s", err, doneOut)
	}
	if doneRes.Status != llm.TaskStatusCompleted {
		t.Fatalf("completed poll status = %q, want %q: %s", doneRes.Status, llm.TaskStatusCompleted, doneOut)
	}
	if len(doneRes.ExecutedLenses) != 1 || !doneRes.ExecutedLenses[0].SubmittedToLineage {
		t.Fatalf("expected 1 submitted lens on completion, got %+v: %s", doneRes.ExecutedLenses, doneOut)
	}
}
