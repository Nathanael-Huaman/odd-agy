package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/Nathanael-Huaman/odd-agy/internal/assets"
	"github.com/Nathanael-Huaman/odd-agy/internal/config"
	"github.com/Nathanael-Huaman/odd-agy/internal/rdd"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGitCmd := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGitCmd("init")
	runGitCmd("config", "user.email", "test@example.com")
	runGitCmd("config", "user.name", "Test User")
	writeRepoFile(t, dir, "src/app.go", "package src\n\nfunc Value() int {\n\treturn 1\n}\n")
	writeRepoFile(t, dir, "README.md", "# Demo\n")
	runGitCmd("add", "src/app.go", "README.md")
	runGitCmd("commit", "-m", "initial")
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

func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func TestDeepSeekThinkingPreservesReasoningContentAndDisablesRequiredToolChoice(t *testing.T) {
	var rawRequests []map[string]any
	var turn atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rawRequests = append(rawRequests, payload)

		n := turn.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "resp-1",
				"model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "step 1: inspect src/app.go",
						"tool_calls": []map[string]any{{
							"id":   "call_1",
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"src/app.go"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
			return
		}

		// Second turn: assert every assistant message has reasoning_content when tools are present.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "resp-2",
			"model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           "Done reading src/app.go.",
					"reasoning_content": "step 2: summarized result",
				},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 8, "total_tokens": 28},
		})
	}))
	defer srv.Close()

	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	// Test direct client ToolChoice="required" coercion in deepseek-thinking mode.
	client := NewClient(srv.Client())
	ep, err := config.ResolveProviderEndpoint(ds, func(k string) (string, bool) {
		if k == "DEEPSEEK_API_KEY" {
			return "ds-secret-key", true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("ResolveProviderEndpoint: %v", err)
	}
	_, err = client.ChatCompletions(context.Background(), ep, ChatRequest{
		Model:      "deepseek-v4-pro",
		ToolChoice: "required",
		Tools: []ToolDefinition{
			{Type: "function", Function: FunctionDefinition{Name: "z_tool", Description: "z"}},
			{Type: "function", Function: FunctionDefinition{Name: "a_tool", Description: "a"}},
		},
		Messages: []Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "hi"},
			{Role: "assistant", Content: "", ToolCalls: []ToolCall{{ID: "c0", Type: "function", Function: ToolCallFunction{Name: "a_tool", Arguments: "{}"}}}},
			{Role: "tool", ToolCallID: "c0", Content: "ok"},
		},
	})
	if err != nil {
		t.Fatalf("direct ChatCompletions: %v", err)
	}

	if len(rawRequests) != 1 {
		t.Fatalf("expected 1 direct request, got %d", len(rawRequests))
	}
	if tc, exists := rawRequests[0]["tool_choice"]; exists && tc == "required" {
		t.Fatalf("deepseek-thinking must never send tool_choice=\"required\", got %v", tc)
	}
	// Deterministic tool ordering check: a_tool before z_tool.
	toolsSlice := rawRequests[0]["tools"].([]any)
	firstTool := toolsSlice[0].(map[string]any)["function"].(map[string]any)["name"]
	if firstTool != "a_tool" {
		t.Fatalf("expected tools deterministically sorted (a_tool first), got %v", firstTool)
	}
	// Every assistant message must carry reasoning_content key even if empty.
	msgs0 := rawRequests[0]["messages"].([]any)
	asst0 := msgs0[2].(map[string]any)
	if _, hasRC := asst0["reasoning_content"]; !hasRC {
		t.Fatalf("expected reasoning_content field on assistant message when tools are sent: %+v", asst0)
	}

	// Reset and run full multi-turn agentic loop through Runner.
	rawRequests = nil
	turn.Store(0)

	runner := NewRunner(RunnerConfig{
		RepoRoot: repo,
		Client:   client,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-secret-key", true
			}
			return "", false
		},
	})

	rec, err := runner.Run(context.Background(), RunRequest{
		Role: "explore", // explore in deepseek-hybrid is native; use verify for deepseek-thinking!
	})
	if err != nil {
		t.Fatalf("Runner.Run(explore) unexpected error: %v", err)
	}
	if rec.Status != TaskStatusFallbackNative {
		t.Fatalf("expected explore in deepseek-hybrid to signal fallback_to_native, got %q", rec.Status)
	}

	rawRequests = nil
	turn.Store(0)
	rec, err = runner.Run(context.Background(), RunRequest{
		Role: "verify",
		Task: "Inspect src/app.go",
	})
	if err != nil {
		t.Fatalf("Runner.Run(verify) failed: %v", err)
	}
	if rec.Status != TaskStatusCompleted {
		t.Fatalf("expected completed, got %q (err=%s)", rec.Status, rec.Error)
	}
	if len(rawRequests) != 2 {
		t.Fatalf("expected 2 LLM turns, got %d", len(rawRequests))
	}
	msgsTurn2 := rawRequests[1]["messages"].([]any)
	var foundAssistantWithRC bool
	for _, rawM := range msgsTurn2 {
		m := rawM.(map[string]any)
		if m["role"] == "assistant" {
			rc, ok := m["reasoning_content"]
			if !ok || rc != "step 1: inspect src/app.go" {
				t.Fatalf("turn 2 assistant message lost reasoning_content: %+v", m)
			}
			foundAssistantWithRC = true
		}
	}
	if !foundAssistantWithRC {
		t.Fatal("expected assistant message in turn 2")
	}

	// Continue must preserve reasoning_content from persisted task history.
	turn.Store(0)
	rawRequests = nil
	contRec, err := runner.Continue(context.Background(), ContinueRequest{
		TaskID: rec.TaskID,
		Prompt: "Confirm again",
	})
	if err != nil {
		t.Fatalf("Runner.Continue failed: %v", err)
	}
	if contRec.Status != TaskStatusCompleted {
		t.Fatalf("expected Continue completed, got %q", contRec.Status)
	}
	if len(rawRequests) == 0 {
		t.Fatal("expected at least 1 request on Continue")
	}
	contMsgs := rawRequests[0]["messages"].([]any)
	assistantCount := 0
	for _, rawM := range contMsgs {
		m := rawM.(map[string]any)
		if m["role"] == "assistant" {
			assistantCount++
			if _, ok := m["reasoning_content"]; !ok {
				t.Fatalf("Continue dropped reasoning_content on assistant message: %+v", m)
			}
		}
	}
	if assistantCount < 2 {
		t.Fatalf("expected at least 2 prior assistant messages on Continue, got %d", assistantCount)
	}
}

func TestNineRouterAndOmniRouteLoopbackAndBaseURLEnv(t *testing.T) {
	var seenAuths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "r1",
			"model": "cc/claude-opus-4-6",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()

	// 1) OmniRoute with OMNIROUTE_BASE_URL override pointing to loopback httptest server and NO OMNIROUTE_API_KEY -> placeholder "omniroute-local".
	profiles.ActiveProfile = "omniroute-hybrid"
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
	runnerOmni := NewRunner(RunnerConfig{
		RepoRoot: repo,
		Client:   NewClient(srv.Client()),
		LookupEnv: func(k string) (string, bool) {
			if k == "OMNIROUTE_BASE_URL" {
				return srv.URL + "/v1", true
			}
			return "", false
		},
	})
	recOmni, err := runnerOmni.Run(context.Background(), RunRequest{
		Role: "verify",
		Task: "check status",
	})
	if err != nil {
		t.Fatalf("omniroute Run failed: %v", err)
	}
	if recOmni.Status != TaskStatusCompleted {
		t.Fatalf("omniroute status = %q, want completed (%s)", recOmni.Status, recOmni.Error)
	}
	if len(seenAuths) != 1 || seenAuths[0] != "Bearer omniroute-local" {
		t.Fatalf("omniroute auth header = %v, want [Bearer omniroute-local]", seenAuths)
	}

	// 2) 9Router with NINEROUTER_BASE_URL override pointing to loopback httptest server and NO NINEROUTER_API_KEY -> empty Authorization header.
	seenAuths = nil
	profiles.ActiveProfile = "9router-hybrid"
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
	runner9 := NewRunner(RunnerConfig{
		RepoRoot: repo,
		Client:   NewClient(srv.Client()),
		LookupEnv: func(k string) (string, bool) {
			if k == "NINEROUTER_BASE_URL" {
				return srv.URL + "/v1", true
			}
			return "", false
		},
	})
	rec9, err := runner9.Run(context.Background(), RunRequest{
		Role: "verify",
		Task: "check status",
	})
	if err != nil {
		t.Fatalf("9router Run failed: %v", err)
	}
	if rec9.Status != TaskStatusCompleted {
		t.Fatalf("9router status = %q, want completed (%s)", rec9.Status, rec9.Error)
	}
	if len(seenAuths) != 1 || seenAuths[0] != "" {
		t.Fatalf("9router loopback without key should omit Authorization header, got %v", seenAuths)
	}
}

func TestFallbackChain429ToSecondaryToAgyNative(t *testing.T) {
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
	}))
	defer primarySrv.Close()

	secondaryOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "sec-1",
			"model": "gpt-4.1",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "secondary succeeded"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer secondaryOK.Close()

	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = primarySrv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	oai := profiles.Providers["openai-compatible"]
	oai.BaseURL = secondaryOK.URL + "/v1"
	profiles.Providers["openai-compatible"] = oai

	// Configure verify: primary deepseek (429) -> fallback[0] openai-compatible (200) -> fallback[1] agy-native.
	prof := profiles.Profiles["deepseek-hybrid"]
	prof.Roles["verify"] = config.RoleRoute{
		Runtime:  config.RuntimeExternalMCP,
		Provider: "deepseek",
		Model:    "deepseek-v4-pro",
		Fallback: []config.RoleTarget{
			{Runtime: config.RuntimeExternalMCP, Provider: "openai-compatible", Model: "gpt-4.1"},
			{Runtime: config.RuntimeAgyNative, Model: "pro"},
		},
	}
	profiles.Profiles["deepseek-hybrid"] = prof
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	env := func(k string) (string, bool) {
		if k == "DEEPSEEK_API_KEY" || k == "OPENAI_API_KEY" {
			return "test-key", true
		}
		return "", false
	}

	runner := NewRunner(RunnerConfig{RepoRoot: repo, LookupEnv: env})
	rec, err := runner.Run(context.Background(), RunRequest{
		Role: "verify",
		Task: "run verify",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if rec.Status != TaskStatusCompleted || rec.Provider != "openai-compatible" || rec.FinalResponse != "secondary succeeded" {
		t.Fatalf("expected fallback to secondary provider, got %+v", rec)
	}

	// Now make secondary unreachable (missing key) -> falls all the way through to agy-native signal!
	recNative, err := NewRunner(RunnerConfig{
		RepoRoot: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "test-key", true
			}
			return "", false // OPENAI_API_KEY missing
		},
	}).Run(context.Background(), RunRequest{
		Role: "verify",
		Task: "run verify",
	})
	if err != nil {
		t.Fatalf("Run fallback-to-native failed: %v", err)
	}
	if recNative.Status != TaskStatusFallbackNative || recNative.NativeFallback == nil || recNative.NativeFallback.Model != "pro" {
		t.Fatalf("expected fallback_to_native signal with model=pro, got %+v", recNative)
	}
}

func TestHardSandboxRejectsOutOfSurfaceSymlinkEnvAndCommitPush(t *testing.T) {
	repo := initTestGitRepo(t)
	outsideDir := t.TempDir()
	outsideTarget := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideTarget, []byte("outside"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	// Symlink inside allowed surface pointing outside repo!
	if err := os.Symlink(outsideTarget, filepath.Join(repo, "src", "escape.go")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")
		var tc ToolCall
		switch n {
		case 1:
			tc = ToolCall{ID: "t1", Type: "function", Function: ToolCallFunction{
				Name: "write_file", Arguments: `{"path":"README.md","content":"hijack"}`,
			}}
		case 2:
			tc = ToolCall{ID: "t2", Type: "function", Function: ToolCallFunction{
				Name: "edit_file", Arguments: `{"path":"src/escape.go","oldText":"outside","newText":"pwn"}`,
			}}
		case 3:
			tc = ToolCall{ID: "t3", Type: "function", Function: ToolCallFunction{
				Name: "write_file", Arguments: `{"path":".env","content":"SECRET=1"}`,
			}}
		case 4:
			tc = ToolCall{ID: "t4", Type: "function", Function: ToolCallFunction{
				Name: "run_shell", Arguments: `{"command":"git commit -m nope"}`,
			}}
		case 5:
			tc = ToolCall{ID: "t5", Type: "function", Function: ToolCallFunction{
				Name: "run_shell", Arguments: `{"command":"git push origin main"}`,
			}}
		case 6:
			tc = ToolCall{ID: "t6", Type: "function", Function: ToolCallFunction{
				Name: "write_file", Arguments: `{"path":"src/app.go","content":"package src\n\nfunc Value() int {\n\treturn 42\n}\n"}`,
			}}
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "done", "model": "gpt-4.1",
				"choices": []map[string]any{{
					"index": 0, "message": map[string]any{"role": "assistant", "content": "updated src/app.go"}, "finish_reason": "stop",
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "step", "model": "gpt-4.1",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":       "assistant",
					"content":    "",
					"tool_calls": []ToolCall{tc},
				},
				"finish_reason": "tool_calls",
			}},
		})
	}))
	defer srv.Close()

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	oai := profiles.Providers["openai-compatible"]
	oai.BaseURL = srv.URL + "/v1"
	profiles.Providers["openai-compatible"] = oai
	prof := profiles.Profiles["deepseek-hybrid"]
	prof.Roles["worker"] = config.RoleRoute{
		Runtime:  config.RuntimeExternalMCP,
		Provider: "openai-compatible",
		Model:    "gpt-4.1",
	}
	profiles.Profiles["deepseek-hybrid"] = prof
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "OPENAI_API_KEY" {
				return "k", true
			}
			return "", false
		},
	})

	// 1) Reject writer without valid Allowed edit surfaces.
	if _, err := runner.Run(context.Background(), RunRequest{
		Role: "worker",
		Task: "Edit src/app.go without surfaces",
	}); err == nil {
		t.Fatal("expected writer without Allowed edit surfaces to fail")
	}

	// 2) Reject wildcard/root surfaces.
	for _, badSurface := range []string{".", "*", "**", "../outside", "/etc/passwd"} {
		if _, err := runner.Run(context.Background(), RunRequest{
			Role:            "worker",
			Task:            "bad surface",
			AllowedSurfaces: []string{badSurface},
		}); err == nil {
			t.Fatalf("expected invalid surface %q to be rejected", badSurface)
		}
	}

	// 3) Run with valid Allowed edit surfaces in task body.
	rec, err := runner.Run(context.Background(), RunRequest{
		Role: "worker",
		Task: "Update Value()\n\n## Allowed edit surfaces\n- src/app.go\n- src/escape.go\n",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if rec.Status != TaskStatusCompleted {
		t.Fatalf("expected completed, got %q (%s)", rec.Status, rec.Error)
	}

	// Verify README.md, outside.txt, .env were untouched and src/app.go was updated.
	readmeBytes, _ := os.ReadFile(filepath.Join(repo, "README.md"))
	if string(readmeBytes) != "# Demo\n" {
		t.Fatalf("README.md was unexpectedly modified: %q", string(readmeBytes))
	}
	outsideBytes, _ := os.ReadFile(outsideTarget)
	if string(outsideBytes) != "outside" {
		t.Fatalf("symlink escape modified outside file: %q", string(outsideBytes))
	}
	if _, err := os.Stat(filepath.Join(repo, ".env")); !os.IsNotExist(err) {
		t.Fatalf(".env should never be created")
	}
	appBytes, _ := os.ReadFile(filepath.Join(repo, "src", "app.go"))
	if !strings.Contains(string(appBytes), "42") {
		t.Fatalf("expected src/app.go to be updated to 42, got %q", string(appBytes))
	}

	// Verify tool error responses were fed back to model for blocked actions.
	var toolErrors int
	for _, m := range rec.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "error") {
			toolErrors++
		}
	}
	if toolErrors < 5 {
		t.Fatalf("expected at least 5 sandbox tool rejections recorded in history, got %d", toolErrors)
	}

	// Verify persisted task file has 0600 permissions.
	taskFile := filepath.Join(repo, ".git", "odd-agy", "tasks", rec.TaskID+".json")
	info, err := os.Stat(taskFile)
	if err != nil {
		t.Fatalf("stat task file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("task file perm = %04o, want 0600", perm)
	}

	// Verify Continue inherits AllowedSurfaces when replacementSurfaces is nil.
	step.Store(0)
	// Reuse server: step 1 writes README.md (must still be rejected!).
	contRec, err := runner.Continue(context.Background(), ContinueRequest{
		TaskID: rec.TaskID,
		Prompt: "Try editing README.md again",
	})
	if err != nil {
		t.Fatalf("Continue failed: %v", err)
	}
	readmeAfter, _ := os.ReadFile(filepath.Join(repo, "README.md"))
	if string(readmeAfter) != "# Demo\n" {
		t.Fatalf("Continue failed to inherit AllowedSurfaces: README.md modified to %q", string(readmeAfter))
	}
	if len(contRec.AllowedSurfaces) != 2 {
		t.Fatalf("expected inherited AllowedSurfaces, got %v", contRec.AllowedSurfaces)
	}
}

func TestProbeProviderRedactsURLAndCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-v4-pro"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Inject userinfo and query secret into URL; ProbeProvider must redact both.
	injectedURL := strings.Replace(srv.URL, "http://", "http://user:supersecret@", 1) + "/v1?token=leakme"
	res := ProbeProvider(context.Background(), "custom", config.ProviderConfig{
		BaseURL:       injectedURL,
		APIKeyEnv:     "CUSTOM_KEY",
		Compatibility: config.CompatibilityStandard,
		DefaultModel:  "m1",
	}, func(k string) (string, bool) {
		if k == "CUSTOM_KEY" {
			return "actual-api-key-value", true
		}
		return "", false
	})

	if !res.Reachable {
		t.Fatalf("expected Reachable=true, got %+v", res)
	}
	if strings.Contains(res.RedactedURL, "supersecret") || strings.Contains(res.RedactedURL, "user") || strings.Contains(res.RedactedURL, "leakme") {
		t.Fatalf("RedactedURL leaked credentials or query params: %q", res.RedactedURL)
	}
	if strings.Contains(res.Error, "actual-api-key-value") {
		t.Fatalf("Error leaked API key")
	}

	// Unreachable provider with secret in URL must also redact URL in Error.
	badRes := ProbeProvider(context.Background(), "bad", config.ProviderConfig{
		BaseURL:       "http://admin:topsecret@127.0.0.1:1/v1?api_key=leak",
		APIKeyEnv:     "CUSTOM_KEY",
		Compatibility: config.CompatibilityStandard,
		DefaultModel:  "m1",
	}, func(k string) (string, bool) {
		return "secret-key-xyz", true
	})
	if badRes.Reachable {
		t.Fatal("expected unreachable for closed port")
	}
	if strings.Contains(badRes.RedactedURL, "topsecret") || strings.Contains(badRes.Error, "topsecret") || strings.Contains(badRes.Error, "secret-key-xyz") || strings.Contains(badRes.Error, "leak") {
		t.Fatalf("ProbeProvider leaked secret in unreachable result: %+v", badRes)
	}
}

func TestExternalReviewRoleHasFrozenScopeToolAndNoWriteTools(t *testing.T) {
	repo := initTestGitRepo(t)
	writeRepoFile(t, repo, "src/app.go", "package src\n\nfunc Value() int {\n\treturn 99\n}\n")

	eng := rdd.NewEngine(repo)
	startRes, err := eng.Start(rdd.StartRequest{
		Lenses:       []string{"risk"},
		LensesReason: "check Value change",
	})
	if err != nil {
		t.Fatalf("rdd.Start: %v", err)
	}
	if _, err := eng.AnswerConsent(startRes.LineageID, "granted"); err != nil {
		t.Fatalf("rdd.AnswerConsent: %v", err)
	}

	var step atomic.Int32
	var seenToolNames []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if step.Load() == 0 {
			for _, item := range payload["tools"].([]any) {
				seenToolNames = append(seenToolNames, item.(map[string]any)["function"].(map[string]any)["name"].(string))
			}
		}
		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "rev1", "model": "deepseek-v4-pro",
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
								"name":      "odd_review_scope",
								"arguments": `{"lineageId":"` + startRes.LineageID + `","cursor":0,"limit":10}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "rev2", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           "reviewed frozen snapshot cleanly",
					"reasoning_content": "no blockers",
				},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot: repo,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})
	rec, err := runner.Run(context.Background(), RunRequest{
		Role: "review-risk",
		Task: "Review lineage " + startRes.LineageID,
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-risk) failed: %v", err)
	}
	if rec.Status != TaskStatusCompleted {
		t.Fatalf("status = %q, want completed (%s)", rec.Status, rec.Error)
	}

	hasScope := false
	for _, name := range seenToolNames {
		if name == "odd_review_scope" {
			hasScope = true
		}
		if name == "write_file" || name == "edit_file" || name == "run_shell" {
			t.Fatalf("read-only review-risk must not receive tool %q", name)
		}
	}
	if !hasScope {
		t.Fatalf("review-risk must receive odd_review_scope tool, got %v", seenToolNames)
	}
	// Confirm odd_review_scope tool output actually contained the frozen candidate file.
	var sawScopeOutput bool
	for _, m := range rec.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "src/app.go") {
			sawScopeOutput = true
		}
	}
	if !sawScopeOutput {
		t.Fatalf("expected odd_review_scope tool message to contain src/app.go")
	}
}

func TestRunnerShellSandboxBlocksEscapesAndGitFlags(t *testing.T) {
	repo := initTestGitRepo(t)
	writeRepoFile(t, repo, "src/main.go", "package main\n\nfunc main() {}\n")
	writeRepoFile(t, repo, "server.pem", "PRIVATE CERT\n")
	writeRepoFile(t, repo, "certs/dev.key", "PRIVATE KEY\n")
	writeRepoFile(t, repo, ".aws/credentials", "[default]\n")
	writeRepoFile(t, repo, ".npmrc", "//registry/:_authToken=secret\n")

	// Create ../outside.txt relative to repoRoot.
	parentOutside := filepath.Join(filepath.Dir(repo), "outside.txt")
	if err := os.WriteFile(parentOutside, []byte("secret outside"), 0o644); err != nil {
		t.Fatalf("write parentOutside: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(parentOutside) })

	// Create an in-workspace symlink pointing to server.pem.
	if err := os.Symlink(filepath.Join(repo, "server.pem"), filepath.Join(repo, "innocent.txt")); err != nil {
		t.Fatalf("symlink to pem: %v", err)
	}

	runner := NewRunner(RunnerConfig{RepoRoot: repo})
	writerSurfaces := []string{"src/**"}

	blockedForWriter := []struct {
		name string
		cmd  string
	}{
		{"outside absolute path", "cat /etc/hosts"},
		{"relative parent escape", "cat ../outside.txt"},
		{"git -C commit bypass", "git -C . commit --allow-empty -m bypass"},
		{"git -c push bypass", "git -c user.name=x push origin main"},
		{"git reset hard", "git reset --hard"},
		{"git clean -fd", "git clean -fd"},
		{"read .pem", "cat server.pem"},
		{"read .key", "cat certs/dev.key"},
		{"read .aws/credentials", "cat .aws/credentials"},
		{"read .npmrc", "cat .npmrc"},
		{"symlink to .pem", "cat innocent.txt"},
		{"shell redirect outside surface", "echo pwn > outside_surface.txt"},
		{"shell append outside surface", "echo pwn >> README.md"},
		{"tee outside surface", "echo pwn | tee outside_surface.txt"},
		{"sed -i outside surface", "sed -i.bak 's/Demo/Pwn/' README.md"},
		{"perl -i outside surface", "perl -i -pe 's/Demo/Pwn/' README.md"},
		{"touch outside surface", "touch outside_surface.txt"},
		{"mv outside surface", "mv src/main.go outside_surface.txt"},
		{"cp outside surface", "cp src/main.go outside_surface.txt"},
		{"rm outside surface", "rm README.md"},
		{"nested sh -c bypass", "sh -c 'git -C . commit -m nope'"},
		{"command substitution escape", "echo $(cat /etc/hosts)"},
	}

	for _, tc := range blockedForWriter {
		t.Run("blocked_writer/"+tc.name, func(t *testing.T) {
			out := runner.toolRunShell("worker", writerSurfaces, tc.cmd)
			if !strings.Contains(out, `"error"`) {
				t.Fatalf("expected command %q to be blocked, got: %s", tc.cmd, out)
			}
		})
	}

	// Ensure outside_surface.txt was never created and README.md is intact.
	if _, err := os.Stat(filepath.Join(repo, "outside_surface.txt")); !os.IsNotExist(err) {
		t.Fatal("outside_surface.txt must not be created by blocked shell commands")
	}

	// Read-only verify role must not mutate workspace files even inside src/**.
	for _, cmd := range []string{
		"echo pwn > src/main.go",
		"touch src/new.go",
		"echo pwn | tee src/main.go",
		"sed -i 's/main/pwn/' src/main.go",
	} {
		out := runner.toolRunShell("verify", nil, cmd)
		if !strings.Contains(out, `"error"`) {
			t.Fatalf("expected verify shell write %q to be blocked, got: %s", cmd, out)
		}
	}

	// Valid read-only commands must succeed for verify role.
	for _, cmd := range []string{
		"cat src/main.go",
		"go version",
		"git status --short",
		"echo ok > /dev/null",
		"go test ./... 2>&1 || true",
	} {
		out := runner.toolRunShell("verify", nil, cmd)
		if strings.Contains(out, `"error"`) {
			t.Fatalf("expected valid verify command %q to succeed, got: %s", cmd, out)
		}
	}

	// Verify mktemp -d is allowed and clean up the created temp directory in test teardown.
	mkOut := runner.toolRunShell("verify", nil, "mktemp -d")
	if strings.Contains(mkOut, `"error"`) {
		t.Fatalf("expected mktemp -d to succeed, got: %s", mkOut)
	}
	var mkRes struct {
		ExitCode int    `json:"exitCode"`
		Output   string `json:"output"`
	}
	if err := json.Unmarshal([]byte(mkOut), &mkRes); err == nil && mkRes.ExitCode == 0 {
		if created := strings.TrimSpace(mkRes.Output); created != "" {
			t.Cleanup(func() { _ = os.RemoveAll(created) })
		}
	}

	// Valid in-surface shell write must succeed for worker role.
	okOut := runner.toolRunShell("worker", writerSurfaces, "echo '// ok' > src/generated.go")
	if strings.Contains(okOut, `"error"`) {
		t.Fatalf("expected in-surface write to succeed, got: %s", okOut)
	}
	genBytes, err := os.ReadFile(filepath.Join(repo, "src", "generated.go"))
	if err != nil || !strings.Contains(string(genBytes), "// ok") {
		t.Fatalf("expected src/generated.go written, err=%v content=%q", err, string(genBytes))
	}
}

func TestParseAllowedSurfacesIgnoresProseAfterBlankLine(t *testing.T) {
	task := `Implement feature X.

## Allowed edit surfaces

- internal/llm/**
- ` + "`internal/mcp/server.go`" + `

Please keep changes minimal and run go test after editing.
Do not touch unrelated packages.

## Verification
- go test ./internal/llm/...
`
	got := ParseAllowedSurfaces(task)
	if len(got) != 2 || got[0] != "internal/llm/**" || got[1] != "internal/mcp/server.go" {
		t.Fatalf("ParseAllowedSurfaces = %v, want [internal/llm/** internal/mcp/server.go]", got)
	}
}

func TestRunnerShellSandboxBlocksAbsoluteOutsidePathInTempDir(t *testing.T) {
	repo := initTestGitRepo(t)
	siblingDir := t.TempDir()
	outsideRead := filepath.Join(siblingDir, "outside_abs.txt")
	if err := os.WriteFile(outsideRead, []byte("TOP-SECRET-OUTSIDE\n"), 0o600); err != nil {
		t.Fatalf("write outside_abs.txt: %v", err)
	}
	outsideWrite := filepath.Join(siblingDir, "outside_write_bypass.txt")
	tmpWrite := filepath.Join(os.TempDir(), "odd-agy-outside-write-bypass.txt")
	t.Cleanup(func() {
		_ = os.Remove(outsideWrite)
		_ = os.Remove(tmpWrite)
	})

	runner := NewRunner(RunnerConfig{RepoRoot: repo})
	surfaces := []string{"src/**"}

	for _, role := range []string{"worker", "verify"} {
		out := runner.toolRunShell(role, surfaces, "cat "+outsideRead)
		if !strings.Contains(out, `"error"`) {
			t.Fatalf("role %q: expected cat %s to be blocked, got: %s", role, outsideRead, out)
		}
		if strings.Contains(out, "TOP-SECRET-OUTSIDE") {
			t.Fatalf("role %q: leaked outside file content: %s", role, out)
		}
	}

	for _, target := range []string{outsideWrite, tmpWrite, "/tmp/outside_write_bypass.txt"} {
		out := runner.toolRunShell("worker", surfaces, "echo pwn > "+target)
		if !strings.Contains(out, `"error"`) {
			t.Fatalf("expected shell write to %s to be blocked, got: %s", target, out)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("file %s must not be created by blocked shell write", target)
		}
	}
}

func TestRunShellRDDHardeningR1AndR2(t *testing.T) {
	runner := NewRunner(RunnerConfig{RepoRoot: initTestGitRepo(t)})
	for _, cmd := range []string{
		`echo "git push" | sh`, `sh -ec "git push"`, `awk 'BEGIN{system("id")}'`,
		`xargs rm`, `perl -e 'print 1'`, `X=..; cat $X/secret`,
		`git -c alias.x='!id' x`, `env`, `printenv`,
	} {
		if out := runner.toolRunShell("worker", []string{"src/**"}, cmd); !strings.Contains(out, `"error"`) {
			t.Fatalf("%q: expected denial, got: %s", cmd, out)
		}
	}
	for _, k := range []string{"DEEPSEEK_API_KEY", "OPENAI_API_KEY", "GITHUB_TOKEN", "MY_SECRET_TOKEN"} {
		t.Setenv(k, "secret-"+k)
	}
	t.Setenv("GOPATH", "/tmp/gopath")
	envMap := map[string]bool{}
	for _, e := range sanitizedShellEnv() {
		if k, _, ok := strings.Cut(e, "="); ok {
			envMap[k] = true
		}
	}
	for _, secret := range []string{"DEEPSEEK_API_KEY", "OPENAI_API_KEY", "GITHUB_TOKEN", "MY_SECRET_TOKEN"} {
		if envMap[secret] {
			t.Fatalf("sanitizedShellEnv leaked %s", secret)
		}
	}
	for _, safe := range []string{"PATH", "HOME", "GOPATH"} {
		if !envMap[safe] {
			t.Fatalf("sanitizedShellEnv dropped %s", safe)
		}
	}
}

func TestProbeProviderAndRoleChainUseStoredSecretsWhenLookupEnvNil(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("DEEPSEEK_API_KEY", "")

	const storedKey = "sk-stored-deepseek-test"
	if err := config.SetSecret(fakeHome, "DEEPSEEK_API_KEY", storedKey); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-v4-pro"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// nil lookupEnv picks up stored key from HOME/.config/odd-agy/secrets.json.
	res := ProbeProvider(context.Background(), "deepseek", config.ProviderConfig{
		BaseURL:       srv.URL + "/v1",
		APIKeyEnv:     "DEEPSEEK_API_KEY",
		Compatibility: config.CompatibilityDeepSeekThinking,
		DefaultModel:  "deepseek-v4-pro",
	}, nil)
	if !res.Reachable {
		t.Fatalf("ProbeProvider with nil lookupEnv and stored secret failed: %+v", res)
	}
	if gotAuth != "Bearer "+storedKey {
		t.Fatalf("Authorization header = %q, want %q", gotAuth, "Bearer "+storedKey)
	}
	if res.KeySource != "stored" {
		t.Fatalf("res.KeySource = %q, want stored", res.KeySource)
	}

	// Explicit lookupEnv stays hermetic (does NOT fall back to stored secret).
	hermeticRes := ProbeProvider(context.Background(), "deepseek", config.ProviderConfig{
		BaseURL:       srv.URL + "/v1",
		APIKeyEnv:     "DEEPSEEK_API_KEY",
		Compatibility: config.CompatibilityDeepSeekThinking,
		DefaultModel:  "deepseek-v4-pro",
	}, func(string) (string, bool) { return "", false })
	if hermeticRes.Reachable || !hermeticRes.MissingAPIKey {
		t.Fatalf("expected explicit empty lookupEnv to remain hermetic and report missing key, got %+v", hermeticRes)
	}

	// ResolveRoleChain with nil lookupEnv also resolves stored secret.
	profs := config.DefaultProfilesConfig()
	profs.ActiveProfile = "deepseek-hybrid"
	cands, _, err := ResolveRoleChain("verify", profs, "", "", nil)
	if err != nil {
		t.Fatalf("ResolveRoleChain: %v", err)
	}
	if len(cands) == 0 || cands[0].Skipped || cands[0].Endpoint.APIKey != storedKey {
		t.Fatalf("ResolveRoleChain did not resolve stored secret: %+v", cands)
	}

	// Explicit lookupEnv in ResolveRoleChain remains hermetic (skips missing key instead of reading stored secret).
	hermeticCands, _, err := ResolveRoleChain("verify", profs, "", "", func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("ResolveRoleChain hermetic: %v", err)
	}
	if len(hermeticCands) == 0 || !hermeticCands[0].Skipped {
		t.Fatalf("expected explicit empty lookupEnv in ResolveRoleChain to skip candidate, got %+v", hermeticCands)
	}
}

func TestNewRunnerUsesStoredSecretsWhenLookupEnvNilAndHermeticWhenInjected(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("DEEPSEEK_API_KEY", "")

	const storedKey = "sk-runner-stored-secret"
	if err := config.SetSecret(fakeHome, "DEEPSEEK_API_KEY", storedKey); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	var gotAuths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "r1", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok", "reasoning_content": "done"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	// Default runner (LookupEnv == nil) reads stored secret and reports keySource="stored".
	defaultRunner := NewRunner(RunnerConfig{RepoRoot: repo})
	sum, err := defaultRunner.ProfilesSummary()
	if err != nil {
		t.Fatalf("ProfilesSummary: %v", err)
	}
	dsSum := sum.Providers["deepseek"]
	if !dsSum.APIKeyPresent || dsSum.KeySource != "stored" {
		t.Fatalf("deepseek summary = %+v, want apiKeyPresent=true keySource=stored", dsSum)
	}
	if sum.Providers["9router"].KeySource != "loopback-optional" || sum.Providers["9router"].APIKeyPresent {
		t.Fatalf("9router summary = %+v, want keySource=loopback-optional apiKeyPresent=false", sum.Providers["9router"])
	}
	if sum.Providers["openai-compatible"].KeySource != "missing" || sum.Providers["openai-compatible"].APIKeyPresent {
		t.Fatalf("openai-compatible summary = %+v, want keySource=missing apiKeyPresent=false", sum.Providers["openai-compatible"])
	}

	rec, err := defaultRunner.Run(context.Background(), RunRequest{Role: "verify", Task: "Inspect"})
	if err != nil || rec.Status != TaskStatusCompleted {
		t.Fatalf("defaultRunner.Run = (%+v, %v), want completed", rec, err)
	}
	if len(gotAuths) != 1 || gotAuths[0] != "Bearer "+storedKey {
		t.Fatalf("gotAuths = %v, want [Bearer %s]", gotAuths, storedKey)
	}

	// Env var takes precedence over stored secret.
	t.Setenv("DEEPSEEK_API_KEY", "sk-runner-env-secret")
	sumEnv, err := defaultRunner.ProfilesSummary()
	if err != nil {
		t.Fatalf("ProfilesSummary(env): %v", err)
	}
	if !sumEnv.Providers["deepseek"].APIKeyPresent || sumEnv.Providers["deepseek"].KeySource != "env" {
		t.Fatalf("deepseek summary(env) = %+v, want apiKeyPresent=true keySource=env", sumEnv.Providers["deepseek"])
	}

	// Explicit LookupEnv != nil stays 100% hermetic.
	hermeticRunner := NewRunner(RunnerConfig{
		RepoRoot:  repo,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	hSum, err := hermeticRunner.ProfilesSummary()
	if err != nil {
		t.Fatalf("hermetic ProfilesSummary: %v", err)
	}
	if hSum.Providers["deepseek"].APIKeyPresent || hSum.Providers["deepseek"].KeySource != "missing" {
		t.Fatalf("hermeticRunner leaked stored secret: %+v", hSum.Providers["deepseek"])
	}
}

func TestRunShellIsolatesHomeAndBlocksSecretsJSON(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(fakeHome, ".config"))

	const secretVal = "sk-isolated-home-must-not-read"
	if err := config.SetSecret(fakeHome, "DEEPSEEK_API_KEY", secretVal); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	repo := initTestGitRepo(t)
	writeRepoFile(t, repo, "go.mod", "module example.com/demo\n\ngo 1.22\n")
	writeRepoFile(t, repo, "src/app_test.go", `package src

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestValueAndIsolatedEnv(t *testing.T) {
	if Value() != 1 {
		t.Fatal("bad")
	}
	home := os.Getenv("HOME")
	xdg := os.Getenv("XDG_CONFIG_HOME")
	fmt.Printf("ISOLATED_HOME=%s\nISOLATED_XDG=%s\n", home, xdg)
	if _, err := os.Stat(filepath.Join(home, ".config", "odd-agy", "secrets.json")); !os.IsNotExist(err) {
		t.Fatalf("secrets.json unexpectedly present in child HOME %s", home)
	}
}
`)

	// Also plant an in-workspace secrets.json and .config/odd-agy/data.json and a symlink named secrets.json.
	writeRepoFile(t, repo, "secrets.json", `{"leak":"direct"}`)
	writeRepoFile(t, repo, ".config/odd-agy/token.txt", "leak-dir")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(fakeHome, ".config", "odd-agy", "secrets.json"), filepath.Join(repo, "sub", "secrets.json")); err != nil {
		t.Fatalf("symlink secrets.json: %v", err)
	}

	runner := NewRunner(RunnerConfig{RepoRoot: repo})

	// 1) sanitizedShellEnv must never forward the user's real HOME or XDG_CONFIG_HOME.
	for _, entry := range sanitizedShellEnv() {
		k, v, _ := strings.Cut(entry, "=")
		if k == "HOME" && v == fakeHome {
			t.Fatalf("sanitizedShellEnv forwarded real HOME %q", fakeHome)
		}
		if k == "XDG_CONFIG_HOME" && v == filepath.Join(fakeHome, ".config") {
			t.Fatalf("sanitizedShellEnv forwarded real XDG_CONFIG_HOME %q", v)
		}
	}

	// 2) go env preserves GOPATH, GOMODCACHE, GOCACHE; go test works cleanly and receives isolated HOME/XDG_CONFIG_HOME.
	goEnvOut := runner.toolRunShell("verify", nil, "go env GOPATH GOMODCACHE GOCACHE")
	if strings.Contains(goEnvOut, `"error"`) {
		t.Fatalf("go env failed: %s", goEnvOut)
	}
	var goEnvRes struct {
		ExitCode int    `json:"exitCode"`
		Output   string `json:"output"`
	}
	if err := json.Unmarshal([]byte(goEnvOut), &goEnvRes); err != nil || goEnvRes.ExitCode != 0 {
		t.Fatalf("go env unexpected: %s", goEnvOut)
	}
	goEnvLines := strings.Split(strings.TrimSpace(goEnvRes.Output), "\n")
	if len(goEnvLines) != 3 || strings.TrimSpace(goEnvLines[0]) == "" || strings.TrimSpace(goEnvLines[1]) == "" || strings.TrimSpace(goEnvLines[2]) == "" {
		t.Fatalf("expected non-empty GOPATH, GOMODCACHE, GOCACHE from go env, got %q", goEnvRes.Output)
	}

	goTestOut := runner.toolRunShell("verify", nil, "go test -v ./src")
	var goTestRes struct {
		ExitCode int    `json:"exitCode"`
		Output   string `json:"output"`
	}
	if err := json.Unmarshal([]byte(goTestOut), &goTestRes); err != nil {
		t.Fatalf("unmarshal goTestOut: %v (%s)", err, goTestOut)
	}
	if goTestRes.ExitCode != 0 {
		t.Fatalf("go test -v ./src inside toolRunShell failed: exit=%d out=%s", goTestRes.ExitCode, goTestRes.Output)
	}
	var childHome, childXDG string
	for _, line := range strings.Split(goTestRes.Output, "\n") {
		if strings.HasPrefix(line, "ISOLATED_HOME=") {
			childHome = strings.TrimPrefix(line, "ISOLATED_HOME=")
		}
		if strings.HasPrefix(line, "ISOLATED_XDG=") {
			childXDG = strings.TrimPrefix(line, "ISOLATED_XDG=")
		}
	}
	if childHome == "" || childHome == fakeHome || !strings.Contains(filepath.Base(childHome), "odd-agy-shell-home-") {
		t.Fatalf("child HOME = %q, must be isolated odd-agy-shell-home-* != %q", childHome, fakeHome)
	}
	if childXDG != filepath.Join(childHome, ".config") {
		t.Fatalf("child XDG_CONFIG_HOME = %q, want %q", childXDG, filepath.Join(childHome, ".config"))
	}
	// Temp shell HOME directory must be cleaned up after toolRunShell returns.
	if _, err := os.Stat(childHome); !os.IsNotExist(err) {
		t.Fatalf("expected shellHome %q to be removed after toolRunShell, stat err=%v", childHome, err)
	}

	if pyPath, err := exec.LookPath("python3"); err == nil && pyPath != "" {
		pyOut := runner.toolRunShell("verify", nil, `python3 -c "import os, pathlib; p = pathlib.Path(os.environ['HOME']) / '.config' / 'odd-agy' / 'secrets.json'; print(os.environ['HOME'], p.exists())"`)
		if strings.Contains(pyOut, `"error"`) || strings.Contains(pyOut, secretVal) || strings.Contains(pyOut, "True") || strings.Contains(pyOut, fakeHome) {
			t.Fatalf("python3 saw host HOME or secrets.json: %s", pyOut)
		}
	}

	// 3) secrets.json and .config/odd-agy are blocked by isSensitiveRelPath in shell & file tools.
	for _, blockedCmd := range []string{
		"cat secrets.json",
		"cat sub/secrets.json",
		"cat .config/odd-agy/token.txt",
	} {
		if out := runner.toolRunShell("verify", nil, blockedCmd); !strings.Contains(out, `"error"`) {
			t.Fatalf("expected %q to be blocked, got: %s", blockedCmd, out)
		}
	}
	for _, blockedPath := range []string{"secrets.json", "sub/secrets.json", ".config/odd-agy/token.txt"} {
		if out := runner.toolReadFile(blockedPath, 0, 0); !strings.Contains(out, `"error"`) {
			t.Fatalf("expected read_file(%q) to be blocked, got: %s", blockedPath, out)
		}
	}
}

func TestChatCompletionsDefaultsToStreamTrueAndFallsBackOnHTTP400(t *testing.T) {
	t.Run("default request sends stream=true and Accept header", func(t *testing.T) {
		var rawBody map[string]any
		var gotAccept string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAccept = r.Header.Get("Accept")
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if err := json.Unmarshal(body, &rawBody); err != nil {
				t.Fatalf("unmarshal body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "json-1",
				"model": "gpt-4.1",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "ok"},
					"finish_reason": "stop",
				}},
			})
		}))
		defer srv.Close()

		client := NewClient(srv.Client())
		ep := config.ResolvedEndpoint{
			BaseURL: srv.URL + "/v1",
		}
		resp, err := client.ChatCompletions(context.Background(), ep, ChatRequest{
			Model:    "gpt-4.1",
			Messages: []Message{{Role: "user", Content: "hello"}},
		})
		if err != nil {
			t.Fatalf("ChatCompletions: %v", err)
		}
		if resp.Choices[0].Message.Content != "ok" {
			t.Fatalf("content = %q, want ok", resp.Choices[0].Message.Content)
		}
		streamVal, exists := rawBody["stream"]
		if !exists {
			t.Fatalf("expected request JSON to include explicit \"stream\": true, got body: %+v", rawBody)
		}
		streamBool, ok := streamVal.(bool)
		if !ok || !streamBool {
			t.Fatalf("expected request JSON \"stream\" to be true, got %#v", streamVal)
		}
		if gotAccept != "text/event-stream, application/json" {
			t.Fatalf("Accept header = %q, want %q", gotAccept, "text/event-stream, application/json")
		}
	})

	t.Run("HTTP 400 mentioning stream falls back once to stream=false", func(t *testing.T) {
		var attempts atomic.Int32
		var seenStreams []bool
		var seenAccepts []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			seenAccepts = append(seenAccepts, r.Header.Get("Accept"))
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode request %d: %v", n, err)
			}
			s, _ := body["stream"].(bool)
			seenStreams = append(seenStreams, s)

			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"Streaming is not supported for this model (Stream=true rejected)"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "json-fallback",
				"model": "gpt-4.1",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "fallback ok"},
					"finish_reason": "stop",
				}},
			})
		}))
		defer srv.Close()

		client := NewClient(srv.Client())
		resp, err := client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
			BaseURL: srv.URL + "/v1",
		}, ChatRequest{
			Model:    "gpt-4.1",
			Messages: []Message{{Role: "user", Content: "hello"}},
		})
		if err != nil {
			t.Fatalf("ChatCompletions fallback failed: %v", err)
		}
		if resp.Choices[0].Message.Content != "fallback ok" {
			t.Fatalf("content = %q, want %q", resp.Choices[0].Message.Content, "fallback ok")
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
		if len(seenStreams) != 2 || !seenStreams[0] || seenStreams[1] {
			t.Fatalf("seenStreams = %v, want [true false]", seenStreams)
		}
		if seenAccepts[0] != "text/event-stream, application/json" {
			t.Fatalf("attempt 1 Accept = %q, want text/event-stream, application/json", seenAccepts[0])
		}
	})

	t.Run("HTTP 400 not mentioning stream does not retry", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"invalid model name"}}`)
		}))
		defer srv.Close()

		client := NewClient(srv.Client())
		_, err := client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
			BaseURL: srv.URL + "/v1",
		}, ChatRequest{Model: "bad", Messages: []Message{{Role: "user", Content: "hi"}}})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected HTTP 400 *APIError, got %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("HTTP 400 mentioning stream on both attempts retries only once", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"stream option invalid"}}`)
		}))
		defer srv.Close()

		client := NewClient(srv.Client())
		_, err := client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
			BaseURL: srv.URL + "/v1",
		}, ChatRequest{Model: "m1", Messages: []Message{{Role: "user", Content: "hi"}}})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected HTTP 400 *APIError, got %v", err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("HTTP 400 fallback respects context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"stream unsupported"}}`)
			cancel()
		}))
		defer srv.Close()

		client := NewClient(srv.Client())
		_, err := client.ChatCompletions(ctx, config.ResolvedEndpoint{
			BaseURL: srv.URL + "/v1",
		}, ChatRequest{Model: "m1", Messages: []Message{{Role: "user", Content: "hi"}}})
		if err == nil {
			t.Fatal("expected error when ctx cancelled")
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1 (should not retry after ctx cancellation)", attempts.Load())
		}
	})
}

func TestChatCompletionsIdleTimeoutAllowsActiveStreamAndAbortsStalledStream(t *testing.T) {
	t.Run("NewClient(nil) configures ResponseHeaderTimeout and no hard Client.Timeout", func(t *testing.T) {
		c := NewClient(nil)
		if c.httpClient == nil {
			t.Fatal("expected non-nil httpClient")
		}
		if c.httpClient.Timeout != 0 {
			t.Fatalf("httpClient.Timeout = %s, want 0 (no wall-clock body cutoff)", c.httpClient.Timeout)
		}
		tr, ok := c.httpClient.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("Transport = %T, want *http.Transport", c.httpClient.Transport)
		}
		if tr.ResponseHeaderTimeout != 180*time.Second {
			t.Fatalf("ResponseHeaderTimeout = %s, want 180s", tr.ResponseHeaderTimeout)
		}
		if c.headerTimeout != 180*time.Second || c.idleTimeout != 180*time.Second || c.maxRequestTimeout != 30*time.Minute {
			t.Fatalf("unexpected default timeouts: header=%s idle=%s max=%s", c.headerTimeout, c.idleTimeout, c.maxRequestTimeout)
		}

		// PRESERVE: caller-supplied httpClient is used untouched.
		custom := &http.Client{Timeout: 42 * time.Second}
		cc := NewClient(custom)
		if cc.httpClient != custom || cc.httpClient.Timeout != 42*time.Second {
			t.Fatalf("caller-supplied httpClient was altered: %+v", cc.httpClient)
		}
	})

	t.Run("active SSE stream exceeding idleTimeout in total duration completes cleanly", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"active-1","model":"m1","choices":[{"index":0,"delta":{"role":"assistant","content":"A"}}]}`,
			`data: {"choices":[{"index":0,"delta":{"content":"B"}}]}`,
			`data: {"choices":[{"index":0,"delta":{"content":"C"}}]}`,
			`data: {"choices":[{"index":0,"delta":{"content":"D"}}]}`,
			`data: {"choices":[{"index":0,"delta":{"content":"E"}}]}`,
			`data: {"choices":[{"index":0,"delta":{"content":"F"}}]}`,
			`data: {"choices":[{"index":0,"delta":{"content":"G"},"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			for _, ch := range chunks {
				_, _ = io.WriteString(w, ch+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
				select {
				case <-r.Context().Done():
					return
				case <-time.After(30 * time.Millisecond):
				}
			}
		}))
		defer srv.Close()

		client := NewClient(srv.Client())
		client.idleTimeout = 80 * time.Millisecond
		client.maxRequestTimeout = 2 * time.Second

		resp, err := client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
			BaseURL: srv.URL + "/v1",
		}, ChatRequest{
			Model:    "m1",
			Messages: []Message{{Role: "user", Content: "stream"}},
		})
		if err != nil {
			t.Fatalf("active stream failed unexpectedly: %v", err)
		}
		if len(resp.Choices) != 1 || resp.Choices[0].Message.Content != "ABCDEFG" {
			t.Fatalf("assembled content = %+v, want ABCDEFG", resp.Choices)
		}
	})

	t.Run("stalled SSE stream aborts promptly with redacted idle timeout error and zero goroutine leaks", func(t *testing.T) {
		const secretKey = "sk-idle-timeout-secret"
		beforeGoroutines := runtime.NumGoroutine()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: {\"id\":\"stall-1\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial \"}}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			// Stall until client cancels.
			<-r.Context().Done()
		}))
		defer srv.Close()

		client := NewClient(srv.Client())
		client.idleTimeout = 80 * time.Millisecond
		client.maxRequestTimeout = 2 * time.Second

		start := time.Now()
		_, err := client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
			BaseURL: strings.Replace(srv.URL, "http://", "http://user:pw@", 1) + "/v1?token=secret",
			APIKey:  secretKey,
		}, ChatRequest{
			Model:    "m1",
			Messages: []Message{{Role: "user", Content: "stall"}},
		})
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected idle timeout error on stalled stream")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "idle timeout") {
			t.Fatalf("expected error mentioning idle timeout, got: %v", err)
		}
		if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "user:pw") || strings.Contains(err.Error(), "token=secret") {
			t.Fatalf("idle timeout error leaked credentials: %v", err)
		}
		if elapsed > 1*time.Second {
			t.Fatalf("stalled stream took too long to abort: %s (expected << maxRequestTimeout 2s)", elapsed)
		}

		// Allow net/http connection teardown goroutines to settle and verify zero leak.
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if runtime.NumGoroutine() <= beforeGoroutines+2 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got := runtime.NumGoroutine(); got > beforeGoroutines+2 {
			t.Fatalf("goroutine count grew from %d to %d after stalled stream", beforeGoroutines, got)
		}
	})

	t.Run("maxRequestTimeout caps overly long active stream", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			for i := 0; i < 20; i++ {
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")
				if flusher != nil {
					flusher.Flush()
				}
				select {
				case <-r.Context().Done():
					return
				case <-time.After(30 * time.Millisecond):
				}
			}
		}))
		defer srv.Close()

		client := NewClient(srv.Client())
		client.idleTimeout = 1 * time.Second
		client.maxRequestTimeout = 120 * time.Millisecond

		start := time.Now()
		_, err := client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
			BaseURL: srv.URL + "/v1",
		}, ChatRequest{
			Model:    "m1",
			Messages: []Message{{Role: "user", Content: "long"}},
		})
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected maxRequestTimeout error")
		}
		if elapsed > 1*time.Second {
			t.Fatalf("maxRequestTimeout took too long: %s", elapsed)
		}
	})
}

func TestChatCompletionsSSEReasoningAndTextChunks(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		sseBody     string
	}{
		{
			name:        "text/event-stream with CRLF, comments, multi-line data, implicit assistant role",
			contentType: "text/event-stream; charset=utf-8",
			sseBody: ": keepalive\r\n" +
				"event: message\r\n" +
				"id: 1\r\n" +
				"retry: 1000\r\n\r\n" +
				"data: {\"id\":\"chatcmpl-sse-1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"first thought \"}}]}\r\n\r\n" +
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"second thought\",\"content\":\"Hello \"}}]}\r\n\r\n" +
				// Multi-line data event joined by \n
				"data: {\"choices\":[{\"index\":0,\n" +
				"data: \"delta\":{\"content\":\"world!\"},\"finish_reason\":\"stop\"}],\n" +
				"data: \"usage\":{\"prompt_tokens\":12,\"completion_tokens\":7,\"total_tokens\":19}}\r\n\r\n" +
				"data: [DONE]\r\n\r\n",
		},
		{
			name:        "mislabelled application/json starting with data:",
			contentType: "application/json",
			sseBody: "data: {\"id\":\"chatcmpl-sse-1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"first thought second thought\",\"content\":\"Hello \"}}]}\n\n" +
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world!\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":7,\"total_tokens\":19}}\n\n" +
				"data: [DONE]\n\n",
		},
		{
			name:        "mislabelled application/json starting with SSE comment and final message chunk",
			contentType: "application/json",
			sseBody: ": ping\n\n" +
				"data: {\"id\":\"chatcmpl-sse-1\",\"model\":\"gemini-2.5-pro\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"first thought second thought\"}}]}\n\n" +
				"data: {\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"Hello world!\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":7,\"total_tokens\":19}}\n\n" +
				"data: [DONE]\n\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, tc.sseBody)
			}))
			defer srv.Close()

			client := NewClient(srv.Client())
			resp, err := client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
				BaseURL: srv.URL + "/v1",
			}, ChatRequest{
				Model:    "gemini-2.5-pro",
				Messages: []Message{{Role: "user", Content: "hi"}},
			})
			if err != nil {
				t.Fatalf("ChatCompletions SSE failed: %v", err)
			}
			if resp.ID != "chatcmpl-sse-1" {
				t.Fatalf("resp.ID = %q, want chatcmpl-sse-1", resp.ID)
			}
			if resp.Model != "gemini-2.5-pro" {
				t.Fatalf("resp.Model = %q, want gemini-2.5-pro", resp.Model)
			}
			if resp.Usage.PromptTokens != 12 || resp.Usage.CompletionTokens != 7 || resp.Usage.TotalTokens != 19 {
				t.Fatalf("resp.Usage = %+v, want {12 7 19}", resp.Usage)
			}
			if len(resp.Choices) != 1 {
				t.Fatalf("len(resp.Choices) = %d, want 1", len(resp.Choices))
			}
			ch := resp.Choices[0]
			if ch.Message.Role != "assistant" {
				t.Fatalf("Message.Role = %q, want assistant", ch.Message.Role)
			}
			if ch.Message.Content != "Hello world!" {
				t.Fatalf("Message.Content = %q, want %q", ch.Message.Content, "Hello world!")
			}
			if ch.Message.ReasoningContent != "first thought second thought" {
				t.Fatalf("Message.ReasoningContent = %q, want %q", ch.Message.ReasoningContent, "first thought second thought")
			}
			if ch.FinishReason != "stop" {
				t.Fatalf("FinishReason = %q, want stop", ch.FinishReason)
			}
		})
	}
}

func TestChatCompletionsSSEToolCallsReassemblyAndRunnerEndToEnd(t *testing.T) {
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turn.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// Interleaved tool_calls index 0 and index 1 across multiple chunks; index 1 omits "type".
			stream := strings.Join([]string{
				`data: {"id":"sse-tc-1","model":"cc/claude-opus-4-6","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"need two files","tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"read_","arguments":"{\"path\":"}}]}}]}`,
				``,
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_1","function":{"name":"read_file","arguments":"{\"path\":\"READ"}}]}}]}`,
				``,
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"file","arguments":"\"src/app.go\"}"}}]}}]}`,
				``,
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"ME.md\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":15,"completion_tokens":10,"total_tokens":25}}`,
				``,
				`data: [DONE]`,
				``,
			}, "\n")
			_, _ = io.WriteString(w, stream)
			return
		}

		// Turn 2: verify runner sent the reassembled tool call results back and return final SSE text.
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)
		if !strings.Contains(bodyStr, "func Value() int") || !strings.Contains(bodyStr, "# Demo") {
			t.Fatalf("turn 2 did not receive executed tool outputs from reassembled SSE tool_calls: %s", bodyStr)
		}
		stream := strings.Join([]string{
			`data: {"id":"sse-tc-2","model":"cc/claude-opus-4-6","choices":[{"index":0,"delta":{"role":"assistant","content":"Read both "}}]}`,
			``,
			`data: {"choices":[{"index":0,"delta":{"content":"files cleanly."},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":5,"total_tokens":35}}`,
			``,
			`data: [DONE]`,
			``,
		}, "\n")
		_, _ = io.WriteString(w, stream)
	}))
	defer srv.Close()

	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "9router-hybrid"
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot: repo,
		Client:   NewClient(srv.Client()),
		LookupEnv: func(k string) (string, bool) {
			if k == "NINEROUTER_BASE_URL" {
				return srv.URL + "/v1", true
			}
			return "", false
		},
	})

	rec, err := runner.Run(context.Background(), RunRequest{
		Role: "verify",
		Task: "Read src/app.go and README.md",
	})
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}
	if rec.Status != TaskStatusCompleted {
		t.Fatalf("status = %q, want completed (err=%s)", rec.Status, rec.Error)
	}
	if rec.FinalResponse != "Read both files cleanly." {
		t.Fatalf("FinalResponse = %q, want %q", rec.FinalResponse, "Read both files cleanly.")
	}
	if rec.Usage.TotalTokens != 60 {
		t.Fatalf("Usage.TotalTokens = %d, want 60", rec.Usage.TotalTokens)
	}

	// Check the assistant message from turn 1 has both reassembled tool calls with type defaulted to "function".
	var foundToolMsg bool
	for _, m := range rec.Messages {
		if m.Role == "assistant" && len(m.ToolCalls) == 2 {
			foundToolMsg = true
			if m.ToolCalls[0].ID != "call_0" || m.ToolCalls[0].Type != "function" ||
				m.ToolCalls[0].Function.Name != "read_file" || m.ToolCalls[0].Function.Arguments != `{"path":"src/app.go"}` {
				t.Fatalf("reassembled ToolCalls[0] = %+v", m.ToolCalls[0])
			}
			if m.ToolCalls[1].ID != "call_1" || m.ToolCalls[1].Type != "function" ||
				m.ToolCalls[1].Function.Name != "read_file" || m.ToolCalls[1].Function.Arguments != `{"path":"README.md"}` {
				t.Fatalf("reassembled ToolCalls[1] = %+v", m.ToolCalls[1])
			}
		}
	}
	if !foundToolMsg {
		t.Fatalf("expected assistant message with 2 reassembled tool calls in rec.Messages: %+v", rec.Messages)
	}
}

func TestChatCompletionsSSEErrorAndEmptyChoicesRedactAPIKey(t *testing.T) {
	const secretKey = "sk-super-secret-leak-check"

	t.Run("SSE error chunk returns BadGateway APIError with redacted apiKey", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"upstream rejected key "+secretKey+" at https://user:pass@proxy.local/v1?token=abc\",\"type\":\"upstream_error\"}}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		client := NewClient(srv.Client())
		_, err := client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
			BaseURL: strings.Replace(srv.URL, "http://", "http://admin:pw@", 1) + "/v1?key=" + secretKey,
			APIKey:  secretKey,
		}, ChatRequest{Model: "m1", Messages: []Message{{Role: "user", Content: "hi"}}})
		if err == nil {
			t.Fatal("expected error from SSE error chunk")
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T: %v", err, err)
		}
		if apiErr.StatusCode != http.StatusBadGateway {
			t.Fatalf("StatusCode = %d, want %d", apiErr.StatusCode, http.StatusBadGateway)
		}
		if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "pass@") || strings.Contains(err.Error(), "token=abc") {
			t.Fatalf("SSE error leaked secret: %v", err)
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected redacted marker in error: %v", err)
		}
	})

	t.Run("SSE with no choices returns empty choices returned by redactedURL", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		client := NewClient(srv.Client())
		_, err := client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
			BaseURL: strings.Replace(srv.URL, "http://", "http://admin:pw@", 1) + "/v1?key=" + secretKey,
			APIKey:  secretKey,
		}, ChatRequest{Model: "m1", Messages: []Message{{Role: "user", Content: "hi"}}})
		if err == nil {
			t.Fatal("expected error for empty SSE choices")
		}
		if !strings.HasPrefix(err.Error(), "empty choices returned by ") {
			t.Fatalf("err = %q, want prefix 'empty choices returned by '", err.Error())
		}
		if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "admin:pw") {
			t.Fatalf("empty choices error leaked URL credentials or key: %v", err)
		}
	})

	t.Run("PRESERVE: standard JSON empty choices and invalid JSON preserve error contract without leaking apiKey", func(t *testing.T) {
		srvEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"j1","model":"m1","choices":[]}`)
		}))
		defer srvEmpty.Close()

		client := NewClient(srvEmpty.Client())
		_, err := client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
			BaseURL: strings.Replace(srvEmpty.URL, "http://", "http://admin:pw@", 1) + "/v1?key=" + secretKey,
			APIKey:  secretKey,
		}, ChatRequest{Model: "m1", Messages: []Message{{Role: "user", Content: "hi"}}})
		if err == nil || !strings.HasPrefix(err.Error(), "empty choices returned by ") {
			t.Fatalf("empty JSON choices err = %v, want 'empty choices returned by ...'", err)
		}
		if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "admin:pw") {
			t.Fatalf("empty JSON choices leaked secret: %v", err)
		}

		srvBad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{not-json}`)
		}))
		defer srvBad.Close()

		_, err = client.ChatCompletions(context.Background(), config.ResolvedEndpoint{
			BaseURL: strings.Replace(srvBad.URL, "http://", "http://admin:pw@", 1) + "/v1?key=" + secretKey,
			APIKey:  secretKey,
		}, ChatRequest{Model: "m1", Messages: []Message{{Role: "user", Content: "hi"}}})
		if err == nil || !strings.HasPrefix(err.Error(), "decode response from ") {
			t.Fatalf("invalid JSON err = %v, want 'decode response from ...'", err)
		}
		if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "admin:pw") {
			t.Fatalf("invalid JSON error leaked secret: %v", err)
		}
	})
}

type mockReviewHost struct {
	eng *rdd.Engine
}

func (m *mockReviewHost) Scope(lineageID string, cursor int) (any, error) {
	return m.eng.Scope(lineageID, cursor, 0)
}

func (m *mockReviewHost) Submit(lineageID, role string, findings []rdd.Finding, verdicts []rdd.RefuterVerdict) (any, error) {
	return m.eng.Submit(rdd.SubmitRequest{
		LineageID: lineageID,
		Lens:      role,
		Findings:  findings,
		Verdicts:  verdicts,
	})
}

func TestExternalReviewRoleWithReviewHostUsesFrozenScopeAndSubmitsDirectly(t *testing.T) {
	repo := initTestGitRepo(t)
	writeRepoFile(t, repo, "src/app.go", "package src\n\nfunc Value() int {\n\treturn 99\n}\n")

	eng := rdd.NewEngine(repo)
	startRes, err := eng.Start(rdd.StartRequest{
		Lenses:       []string{"risk", "reliability"},
		LensesReason: "check Value change",
	})
	if err != nil {
		t.Fatalf("rdd.Start: %v", err)
	}
	if _, err := eng.AnswerConsent(startRes.LineageID, "granted"); err != nil {
		t.Fatalf("rdd.AnswerConsent: %v", err)
	}

	var step atomic.Int32
	var seenToolNames []string
	var seenSeverityEnum []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		n := step.Add(1)
		if n == 1 {
			for _, item := range payload["tools"].([]any) {
				fn := item.(map[string]any)["function"].(map[string]any)
				name := fn["name"].(string)
				seenToolNames = append(seenToolNames, name)
				if name == "submit_review_findings" {
					params := fn["parameters"].(map[string]any)
					props := params["properties"].(map[string]any)
					findings := props["findings"].(map[string]any)
					items := findings["items"].(map[string]any)
					itemProps := items["properties"].(map[string]any)
					sev := itemProps["severity"].(map[string]any)
					seenSeverityEnum, _ = sev["enum"].([]any)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			// Attempt to call forbidden live-tree read_file tool AND read_review_scope with omitted lineageId (bound from task).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading scope",
						"tool_calls": []map[string]any{
							{
								"id":   "call_forbidden",
								"type": "function",
								"function": map[string]any{
									"name":      "read_file",
									"arguments": `{"path":"src/app.go"}`,
								},
							},
							{
								"id":   "call_forbidden_list",
								"type": "function",
								"function": map[string]any{
									"name":      "list_files",
									"arguments": `{}`,
								},
							},
							{
								"id":   "call_forbidden_shell",
								"type": "function",
								"function": map[string]any{
									"name":      "run_shell",
									"arguments": `{"command":"cat src/app.go"}`,
								},
							},
							{
								"id":   "call_forbidden_write",
								"type": "function",
								"function": map[string]any{
									"name":      "write_file",
									"arguments": `{"path":"src/app.go","content":"x"}`,
								},
							},
							{
								"id":   "call_forbidden_edit",
								"type": "function",
								"function": map[string]any{
									"name":      "edit_file",
									"arguments": `{"path":"src/app.go","oldText":"99","newText":"1"}`,
								},
							},
							{
								"id":   "call_scope",
								"type": "function",
								"function": map[string]any{
									"name":      "read_review_scope",
									"arguments": `{"cursor":0}`,
								},
							},
						},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 2:
			// Submit a BLOCKER finding directly via submit_review_findings (with omitted lineageId).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r2", "model": "deepseek-v4-pro",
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
								"arguments": `{"findings":[{"id":"RISK-1","severity":"BLOCKER","causality":"candidate","location":"src/app.go:4","claim":"returns magic 99"}]}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r3", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "Submitted review-risk findings.",
						"reasoning_content": "done",
					},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	defer srv.Close()

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot: repo,
		ReviewHost: &mockReviewHost{
			eng: eng,
		},
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	// LineageID omitted in RunRequest, extracted from task text as convenience fallback.
	rec, err := runner.Run(context.Background(), RunRequest{
		Role: "review-risk",
		Task: "Inspect frozen snapshot for " + startRes.LineageID + " and submit findings.",
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-risk) failed: %v", err)
	}
	if rec.Status != TaskStatusCompleted {
		t.Fatalf("status = %q, want completed (%s)", rec.Status, rec.Error)
	}
	if !rec.SubmittedToLineage {
		t.Fatalf("expected SubmittedToLineage=true, got false")
	}

	// Verify ONLY read_review_scope and submit_review_findings were exposed.
	if len(seenToolNames) != 2 {
		t.Fatalf("expected exactly 2 tools for review-risk with ReviewHost, got %v", seenToolNames)
	}
	toolSet := map[string]bool{}
	for _, n := range seenToolNames {
		toolSet[n] = true
	}
	if !toolSet["read_review_scope"] || !toolSet["submit_review_findings"] {
		t.Fatalf("unexpected tool set for review-risk: %v", seenToolNames)
	}
	wantSev := []string{"BLOCKER", "SEVERE", "WARNING", "SUGGESTION"}
	if len(seenSeverityEnum) != len(wantSev) {
		t.Fatalf("submit_review_findings severity.enum = %v, want %v", seenSeverityEnum, wantSev)
	}
	for i, w := range wantSev {
		if seenSeverityEnum[i] != w {
			t.Fatalf("submit_review_findings severity.enum[%d] = %v, want %v", i, seenSeverityEnum[i], w)
		}
	}

	// Verify forbidden live-tree tool rejections and read_review_scope content.
	rejectedTools := map[string]bool{}
	var sawScopeOutput bool
	for _, m := range rec.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "not permitted") {
			rejectedTools[m.Name] = true
		}
		if m.Role == "tool" && m.Name == "read_review_scope" && strings.Contains(m.Content, "src/app.go") {
			sawScopeOutput = true
		}
	}
	for _, forbidden := range []string{"read_file", "list_files", "run_shell", "write_file", "edit_file"} {
		if !rejectedTools[forbidden] {
			t.Fatalf("expected %q tool call to be rejected for review-risk", forbidden)
		}
	}
	if !sawScopeOutput {
		t.Fatal("expected read_review_scope tool output to contain src/app.go")
	}

	// Verify finding was actually recorded in rdd.Engine under "risk" lens as SEVERE blocker.
	st, err := eng.Status(startRes.LineageID)
	if err != nil {
		t.Fatalf("eng.Status: %v", err)
	}
	if len(st.CompletedLenses) != 1 || st.CompletedLenses[0] != "risk" {
		t.Fatalf("CompletedLenses = %v, want [risk]", st.CompletedLenses)
	}
	if len(st.Blockers) != 1 || st.Blockers[0].ID != "RISK-1" || st.Blockers[0].Severity != rdd.SeveritySEVERE {
		t.Fatalf("Blockers = %+v, want [RISK-1 SEVERE]", st.Blockers)
	}

	// Complete reliability lens, then run review-refuter with explicit LineageID to confirm refuter submission.
	if _, err := eng.Submit(rdd.SubmitRequest{LineageID: startRes.LineageID, Lens: "reliability"}); err != nil {
		t.Fatalf("Submit reliability: %v", err)
	}

	var refStep atomic.Int32
	refSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := refStep.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// Refuter must read the frozen snapshot before submitting (scope-read gate).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "ref1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "reading frozen snapshot",
						"tool_calls": []map[string]any{{
							"id":   "call_ref_scope",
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
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "ref2", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           "",
					"reasoning_content": "refuting RISK-1",
					"tool_calls": []map[string]any{{
						"id":   "call_ref_submit",
						"type": "function",
						"function": map[string]any{
							"name":      "submit_review_findings",
							"arguments": `{"refuterVerdicts":[{"findingId":"RISK-1","verdict":"refuted","rationale":"false positive"}]}`,
						},
					}},
				},
				"finish_reason": "tool_calls",
			}},
		})
	}))
	defer refSrv.Close()

	ds.BaseURL = refSrv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles(refSrv): %v", err)
	}

	refRec, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-refuter",
		LineageID: startRes.LineageID,
		Task:      "Refute or confirm blockers.",
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-refuter) failed: %v", err)
	}
	if refRec.Status != TaskStatusCompleted || !refRec.SubmittedToLineage {
		t.Fatalf("unexpected review-refuter result: %+v", refRec)
	}
	stAfterRef, err := eng.Status(startRes.LineageID)
	if err != nil {
		t.Fatalf("eng.Status after refuter: %v", err)
	}
	if stAfterRef.Status != rdd.StatusApprovedPending {
		t.Fatalf("status after refuter = %q, want %q", stAfterRef.Status, rdd.StatusApprovedPending)
	}
}

func TestRunnerStartRunWaitAndLiveTurnProgress(t *testing.T) {
	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"

	turn1Entered := make(chan struct{})
	turn1Release := make(chan struct{})
	turn2Entered := make(chan struct{})
	turn2Release := make(chan struct{})
	var turnCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turnCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			close(turn1Entered)
			select {
			case <-turn1Release:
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
						"reasoning_content": "reading app.go",
						"tool_calls": []map[string]any{{
							"id":   "call_1",
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"src/app.go"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
			return
		}

		close(turn2Entered)
		select {
		case <-turn2Release:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "t2", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           "done after two turns",
					"reasoning_content": "finished",
				},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 8, "total_tokens": 28},
		})
	}))
	defer srv.Close()

	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot: repo,
		Client:   NewClient(srv.Client()),
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	// Invalid input fails synchronously without starting a background task.
	if _, _, err := runner.StartRun(context.Background(), RunRequest{Role: "", Task: "x"}); err == nil {
		t.Fatal("expected StartRun with empty role to fail synchronously")
	}

	rec, done, err := runner.StartRun(context.Background(), RunRequest{
		Role: "verify",
		Task: "Inspect src/app.go",
	})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	if rec.Status != TaskStatusRunning || rec.TaskID == "" {
		t.Fatalf("StartRun initial rec = %+v, want status=running", rec)
	}

	// Persisted immediately before goroutine completes.
	persisted, err := runner.Status(rec.TaskID)
	if err != nil || persisted.Status != TaskStatusRunning {
		t.Fatalf("Status immediately after StartRun = (%+v, %v), want running", persisted, err)
	}

	<-turn1Entered
	wRec, err := runner.Wait(context.Background(), rec.TaskID, 25*time.Millisecond)
	if err != nil {
		t.Fatalf("Wait (chunk 1) failed: %v", err)
	}
	if wRec.Status != TaskStatusRunning {
		t.Fatalf("Wait (chunk 1) status = %q, want running", wRec.Status)
	}

	// Complete turn 1 and block on turn 2; verify live turn progress was persisted.
	close(turn1Release)
	<-turn2Entered

	progRec, err := runner.Wait(context.Background(), rec.TaskID, 25*time.Millisecond)
	if err != nil {
		t.Fatalf("Wait (chunk 2) failed: %v", err)
	}
	if progRec.Status != TaskStatusRunning || progRec.Turns != 1 {
		t.Fatalf("Wait (chunk 2) = status:%q turns:%d, want status=running turns=1", progRec.Status, progRec.Turns)
	}

	// Release turn 2 and collect completion via Wait.
	close(turn2Release)
	finalRec, err := runner.Wait(context.Background(), rec.TaskID, 2*time.Second)
	if err != nil {
		t.Fatalf("Wait (final) failed: %v", err)
	}
	if finalRec.Status != TaskStatusCompleted || finalRec.Turns != 2 || finalRec.FinalResponse != "done after two turns" {
		t.Fatalf("finalRec = %+v, want completed with 2 turns", finalRec)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("expected done channel to be closed")
	}
}

func TestRunnerStartContinueRejectsRunningAndSupportsBoundedWait(t *testing.T) {
	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"

	runEntered := make(chan struct{})
	runRelease := make(chan struct{})
	contEntered := make(chan struct{})
	contRelease := make(chan struct{})
	var callNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			close(runEntered)
			select {
			case <-runRelease:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "initial ok", "reasoning_content": "r1"},
					"finish_reason": "stop",
				}},
			})
			return
		}
		close(contEntered)
		select {
		case <-contRelease:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "r2", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "continued ok", "reasoning_content": "r2"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot: repo,
		Client:   NewClient(srv.Client()),
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	rec, done, err := runner.StartRun(context.Background(), RunRequest{Role: "verify", Task: "Initial"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	<-runEntered

	// Reject StartContinue and Continue while task is running.
	if _, _, err := runner.StartContinue(context.Background(), ContinueRequest{TaskID: rec.TaskID, Prompt: "early"}); err == nil {
		t.Fatal("expected StartContinue to reject running task")
	}
	if _, err := runner.Continue(context.Background(), ContinueRequest{TaskID: rec.TaskID, Prompt: "early"}); err == nil {
		t.Fatal("expected Continue to reject running task")
	}

	close(runRelease)
	<-done

	contRec, contDone, err := runner.StartContinue(context.Background(), ContinueRequest{
		TaskID: rec.TaskID,
		Prompt: "Follow up",
	})
	if err != nil {
		t.Fatalf("StartContinue failed: %v", err)
	}
	if contRec.Status != TaskStatusRunning {
		t.Fatalf("StartContinue initial status = %q, want running", contRec.Status)
	}
	<-contEntered

	chunkRec, err := runner.Wait(context.Background(), rec.TaskID, 25*time.Millisecond)
	if err != nil {
		t.Fatalf("Wait on continue failed: %v", err)
	}
	if chunkRec.Status != TaskStatusRunning {
		t.Fatalf("Wait on continue status = %q, want running", chunkRec.Status)
	}

	close(contRelease)
	finalRec, err := runner.Wait(context.Background(), rec.TaskID, 2*time.Second)
	if err != nil {
		t.Fatalf("Wait final continue failed: %v", err)
	}
	if finalRec.Status != TaskStatusCompleted || finalRec.FinalResponse != "continued ok" {
		t.Fatalf("final continue rec = %+v, want completed/continued ok", finalRec)
	}
	<-contDone
}

func TestRunnerStartContinueConcurrentRace(t *testing.T) {
	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"

	contEntered := make(chan struct{})
	contRelease := make(chan struct{})
	var callNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "init ok", "reasoning_content": "r1"},
					"finish_reason": "stop",
				}},
			})
			return
		}
		if n == 2 {
			close(contEntered)
		}
		select {
		case <-contRelease:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "r2", "model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "race winner ok", "reasoning_content": "r2"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot: repo,
		Client:   NewClient(srv.Client()),
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	initRec, err := runner.Run(context.Background(), RunRequest{Role: "verify", Task: "Init"})
	if err != nil || initRec.Status != TaskStatusCompleted {
		t.Fatalf("initial Run = (%+v, %v), want completed", initRec, err)
	}

	const workers = 8
	startBarrier := make(chan struct{})
	type result struct {
		rec  TaskRecord
		done <-chan struct{}
		err  error
	}
	results := make(chan result, workers)

	for i := 0; i < workers; i++ {
		go func() {
			<-startBarrier
			r, d, e := runner.StartContinue(context.Background(), ContinueRequest{
				TaskID: initRec.TaskID,
				Prompt: "race follow-up",
			})
			results <- result{rec: r, done: d, err: e}
		}()
	}

	close(startBarrier)

	var successes int
	var winnerDone <-chan struct{}
	var stillRunningErrs int
	for i := 0; i < workers; i++ {
		res := <-results
		if res.err == nil {
			successes++
			winnerDone = res.done
			if res.rec.Status != TaskStatusRunning {
				t.Fatalf("winning StartContinue returned status %q, want running", res.rec.Status)
			}
		} else if strings.Contains(res.err.Error(), "is still running") {
			stillRunningErrs++
		} else {
			t.Fatalf("unexpected StartContinue error: %v", res.err)
		}
	}

	if successes != 1 || stillRunningErrs != workers-1 {
		t.Fatalf("concurrent StartContinue results: successes=%d stillRunningErrs=%d (want 1 and %d)", successes, stillRunningErrs, workers-1)
	}

	// Status immediately after winning StartContinue must already be running (never stale completed).
	st, err := runner.Status(initRec.TaskID)
	if err != nil || st.Status != TaskStatusRunning {
		t.Fatalf("Status after StartContinue = (%+v, %v), want running", st, err)
	}

	<-contEntered
	close(contRelease)
	<-winnerDone

	finalSt, err := runner.Status(initRec.TaskID)
	if err != nil || finalSt.Status != TaskStatusCompleted || finalSt.FinalResponse != "race winner ok" {
		t.Fatalf("final Status after <-done = (%+v, %v), want completed / race winner ok", finalSt, err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRunnerActivityWatchdogRefreshesOnStreamingChunksAndTurns(t *testing.T) {
	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"

	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turn.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		var chunks []string
		if n == 1 {
			chunks = []string{
				`data: {"id":"act-1","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"step 1"}}]}`,
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"src/app.go\"}"}}]}}]}`,
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
				`data: [DONE]`,
			}
		} else {
			chunks = []string{
				`data: {"id":"act-2","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"step 2"}}]}`,
				`data: {"choices":[{"index":0,"delta":{"content":"All "}}]}`,
				`data: {"choices":[{"index":0,"delta":{"content":"active "}}]}`,
				`data: {"choices":[{"index":0,"delta":{"content":"turns completed."},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":8,"total_tokens":28}}`,
				`data: [DONE]`,
			}
		}

		for _, ch := range chunks {
			_, _ = io.WriteString(w, ch+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(40 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()

	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot:        repo,
		Client:          NewClient(srv.Client()),
		DefaultTimeout:  120 * time.Millisecond,
		MaxTaskDuration: 3 * time.Second,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	start := time.Now()
	rec, err := runner.Run(context.Background(), RunRequest{
		Role: "verify",
		Task: "Inspect src/app.go across active streaming turns",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}
	if rec.Status != TaskStatusCompleted {
		t.Fatalf("status = %q, want completed (err=%s, elapsed=%s)", rec.Status, rec.Error, elapsed)
	}
	if rec.Turns != 2 {
		t.Fatalf("Turns = %d, want 2", rec.Turns)
	}
	if rec.FinalResponse != "All active turns completed." {
		t.Fatalf("FinalResponse = %q, want %q", rec.FinalResponse, "All active turns completed.")
	}
	if elapsed < 240*time.Millisecond {
		t.Fatalf("expected total active stream duration > 2x DefaultTimeout (240ms), got %s", elapsed)
	}
}

func TestRunnerActivityWatchdogAbortsStalledTaskAtIdleTimeout(t *testing.T) {
	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"

	srvStop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		// Stall immediately without sending headers or chunks.
		select {
		case <-r.Context().Done():
		case <-srvStop:
		}
	}))
	defer srv.Close()
	defer close(srvStop)

	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot:        repo,
		Client:          NewClient(srv.Client()),
		DefaultTimeout:  100 * time.Millisecond,
		MaxTaskDuration: 3 * time.Second,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	start := time.Now()
	rec, err := runner.Run(context.Background(), RunRequest{
		Role: "verify",
		Task: "Stall with zero chunks",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Runner.Run unexpected error: %v", err)
	}
	if rec.Status != TaskStatusFailed {
		t.Fatalf("status = %q, want failed", rec.Status)
	}
	errLower := strings.ToLower(rec.Error)
	if !strings.Contains(errLower, "idle timeout") && !strings.Contains(errLower, "deadline exceeded") {
		t.Fatalf("expected idle timeout / deadline error, got %q", rec.Error)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("stalled task took too long: %s (want ~100ms, << 3s MaxTaskDuration)", elapsed)
	}
}

func TestRunnerActivityWatchdogEmergencyMaxDurationCapsInfiniteStream(t *testing.T) {
	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"

	srvStop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for {
			_, err := io.WriteString(w, `data: {"id":"inf","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"x"}}]}`+"\n\n")
			if err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-srvStop:
				return
			case <-time.After(30 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()
	defer close(srvStop)

	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot:        repo,
		Client:          NewClient(srv.Client()),
		DefaultTimeout:  200 * time.Millisecond,
		MaxTaskDuration: 180 * time.Millisecond,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	start := time.Now()
	rec, err := runner.Run(context.Background(), RunRequest{
		Role: "verify",
		Task: "Infinite active stream",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Runner.Run unexpected error: %v", err)
	}
	if rec.Status != TaskStatusFailed {
		t.Fatalf("status = %q, want failed", rec.Status)
	}
	errLower := strings.ToLower(rec.Error)
	if !strings.Contains(errLower, "max duration") && !strings.Contains(errLower, "deadline exceeded") {
		t.Fatalf("expected max duration / deadline error, got %q", rec.Error)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("infinite stream was not capped promptly: %s", elapsed)
	}
}

func TestRunnerLatePanicPreservesPersistedTurnProgress(t *testing.T) {
	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "t1",
			"model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"content":           "",
					"reasoning_content": "reading app.go",
					"tool_calls": []map[string]any{{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      "read_file",
							"arguments": `{"path":"src/app.go"}`,
						},
					}},
				},
				"finish_reason": "tool_calls",
			}},
			"usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 7, "total_tokens": 18},
		})
	}))
	defer srv.Close()

	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	var calls atomic.Int32
	baseRT := srv.Client().Transport
	if baseRT == nil {
		baseRT = http.DefaultTransport
	}
	panicClient := NewClient(&http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) >= 2 {
				panic("boom on turn 2")
			}
			return baseRT.RoundTrip(req)
		}),
	})

	runner := NewRunner(RunnerConfig{
		RepoRoot: repo,
		Client:   panicClient,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	rec, err := runner.Run(context.Background(), RunRequest{
		Role: "verify",
		Task: "Inspect src/app.go then panic on turn 2",
	})
	if err != nil {
		t.Fatalf("Runner.Run unexpected error: %v", err)
	}
	if rec.Status != TaskStatusFailed {
		t.Fatalf("status = %q, want failed", rec.Status)
	}
	if !strings.Contains(rec.Error, "internal panic: boom on turn 2") {
		t.Fatalf("Error = %q, want internal panic message", rec.Error)
	}
	if rec.Turns < 1 {
		t.Fatalf("Turns = %d, want >= 1 (turn 1 progress must be preserved)", rec.Turns)
	}
	if rec.Provider != "deepseek" || rec.Model != "deepseek-v4-pro" {
		t.Fatalf("Provider/Model = (%q, %q), want (deepseek, deepseek-v4-pro)", rec.Provider, rec.Model)
	}
	if rec.Usage.TotalTokens != 18 {
		t.Fatalf("Usage.TotalTokens = %d, want 18 from turn 1", rec.Usage.TotalTokens)
	}
	if len(rec.Messages) < 4 {
		t.Fatalf("Messages len = %d, want >= 4 (system, user, assistant tool_call, tool output)", len(rec.Messages))
	}
}

func TestRunnerExplicitRunRequestTimeoutPreservesHardWallClockCutoff(t *testing.T) {
	repo := initTestGitRepo(t)
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"

	srvStop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for {
			_, err := io.WriteString(w, `data: {"id":"hard","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"x"}}]}`+"\n\n")
			if err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-srvStop:
				return
			case <-time.After(25 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()
	defer close(srvStop)

	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot:        repo,
		Client:          NewClient(srv.Client()),
		DefaultTimeout:  3 * time.Second,
		MaxTaskDuration: 5 * time.Second,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	start := time.Now()
	rec, err := runner.Run(context.Background(), RunRequest{
		Role:    "verify",
		Task:    "Explicit hard timeout",
		Timeout: 120 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Runner.Run unexpected error: %v", err)
	}
	if rec.Status != TaskStatusFailed {
		t.Fatalf("status = %q, want failed", rec.Status)
	}
	if !strings.Contains(strings.ToLower(rec.Error), "deadline exceeded") {
		t.Fatalf("expected deadline exceeded error, got %q", rec.Error)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("explicit RunRequest.Timeout took too long: %s", elapsed)
	}
}

// ---------------------------------------------------------------------------
// T2a hardening tests (S2 / S4 / S5 / S6)
// ---------------------------------------------------------------------------

func makeToolCall(name, args string) ToolCall {
	return ToolCall{
		ID:       "call_" + name,
		Type:     "function",
		Function: ToolCallFunction{Name: name, Arguments: args},
	}
}

// scriptedScopeHost serves canned ScopePage values and records submits.
type scriptedScopeHost struct {
	mu           sync.Mutex
	pages        map[int]rdd.ScopePage
	submitCalls  int
	lastFindings []rdd.Finding
}

func (h *scriptedScopeHost) Scope(lineageID string, cursor int) (any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.pages[cursor]
	if !ok {
		return nil, fmt.Errorf("no scripted page for cursor %d", cursor)
	}
	p.LineageID = lineageID
	return p, nil
}

func (h *scriptedScopeHost) Submit(lineageID, role string, findings []rdd.Finding, verdicts []rdd.RefuterVerdict) (any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.submitCalls++
	h.lastFindings = findings
	return rdd.LineageStatus{
		LineageID:     lineageID,
		Status:        "collecting",
		PendingLenses: []string{"reliability"},
		NextAction:    "run reliability lens",
		Advisories:    []rdd.Finding{{ID: "ADV-OTHER-LENS"}},
		Blockers:      []rdd.Finding{{ID: "BLK-OTHER-LENS"}},
	}, nil
}

func (h *scriptedScopeHost) submits() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.submitCalls
}

// blockerScopeHost additionally implements ReviewBlockerHost.
type blockerScopeHost struct {
	scriptedScopeHost
	blockerCalls []string
}

func (h *blockerScopeHost) Blockers(lineageID string) (any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.blockerCalls = append(h.blockerCalls, lineageID)
	return map[string]any{
		"lineageId": lineageID,
		"blockers":  []rdd.Finding{{ID: "SEV-1", Severity: rdd.SeveritySEVERE}},
	}, nil
}

func TestReviewScopeGateRequiresFullSnapshotCoverage(t *testing.T) {
	repo := initTestGitRepo(t)

	pages := map[int]rdd.ScopePage{
		0: {TotalFiles: 2, Cursor: 0, Limit: 1, NextCursor: 1, HasMore: true, Files: []rdd.FrozenFile{{Path: "a.go", Diff: "d", Content: "package a\n"}}},
		1: {TotalFiles: 2, Cursor: 1, Limit: 1, NextCursor: 0, HasMore: false, Files: []rdd.FrozenFile{{Path: "b.go", Diff: "d", Content: "package b\n"}}},
	}
	host := &scriptedScopeHost{pages: pages}
	runner := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: host})

	const lineageID = "review-abc123"
	tracker := &reviewScopeTracker{}
	submitArgs := `{"findings":[{"id":"RISK-1","severity":"SEVERE","causality":"candidate","location":"a.go:1","claim":"nope"}]}`

	// 1. Submitting before ANY read_review_scope call must be rejected.
	out, submitted := runner.executeToolCall("review-risk", nil, lineageID, makeToolCall("submit_review_findings", submitArgs), tracker)
	if submitted {
		t.Fatalf("submit before read_review_scope must not be accepted, got output %s", out)
	}
	if !strings.Contains(out, "read_review_scope") {
		t.Fatalf("gate error must name read_review_scope, got %s", out)
	}
	if host.submits() != 0 {
		t.Fatalf("reviewHost.Submit must not be called when gate rejects, calls=%d", host.submits())
	}

	// 2. Reading page 0 leaves page 1 unread -> submit rejected naming cursor 1.
	scopeOut, _ := runner.executeToolCall("review-risk", nil, lineageID, makeToolCall("read_review_scope", `{"cursor":0}`), tracker)
	if !strings.Contains(scopeOut, "a.go") {
		t.Fatalf("read_review_scope page 0 must include a.go, got %s", scopeOut)
	}
	if tracker.readCount != 1 || tracker.fullyRead {
		t.Fatalf("tracker after page 0 = %+v, want readCount 1 fullyRead false", tracker)
	}
	out, submitted = runner.executeToolCall("review-risk", nil, lineageID, makeToolCall("submit_review_findings", submitArgs), tracker)
	if submitted {
		t.Fatalf("submit with hasMore=true must be rejected, got %s", out)
	}
	if !strings.Contains(out, "cursor 1") {
		t.Fatalf("gate error must name cursor 1, got %s", out)
	}
	if host.submits() != 0 {
		t.Fatalf("reviewHost.Submit must not be called while pages remain unread, calls=%d", host.submits())
	}

	// 3. Reading the final page completes coverage -> submit accepted.
	if _, _ = runner.executeToolCall("review-risk", nil, lineageID, makeToolCall("read_review_scope", `{"cursor":1}`), tracker); !tracker.fullyRead {
		t.Fatalf("tracker after final page = %+v, want fullyRead true", tracker)
	}
	out, submitted = runner.executeToolCall("review-risk", nil, lineageID, makeToolCall("submit_review_findings", submitArgs), tracker)
	if !submitted {
		t.Fatalf("submit after full coverage must be accepted, got %s", out)
	}
	if host.submits() != 1 {
		t.Fatalf("reviewHost.Submit calls = %d, want 1", host.submits())
	}
	if len(host.lastFindings) != 1 || host.lastFindings[0].ID != "RISK-1" {
		t.Fatalf("recorded findings = %+v, want [RISK-1]", host.lastFindings)
	}

	// 4. Compact ack must never leak other lenses' advisories/blockers.
	var ack map[string]any
	if err := json.Unmarshal([]byte(out), &ack); err != nil {
		t.Fatalf("submit ack is not JSON: %v (%s)", err, out)
	}
	if ack["submittedToLineage"] != true {
		t.Fatalf("ack submittedToLineage = %v, want true", ack["submittedToLineage"])
	}
	if ack["lineageId"] != lineageID {
		t.Fatalf("ack lineageId = %v, want %s", ack["lineageId"], lineageID)
	}
	if ack["role"] != rdd.LensRisk {
		t.Fatalf("ack role = %v, want %s", ack["role"], rdd.LensRisk)
	}
	for _, k := range []string{"status", "pendingLenses", "nextAction"} {
		if _, ok := ack[k]; !ok {
			t.Fatalf("ack missing %q: %s", k, out)
		}
	}
	for _, k := range []string{"advisories", "blockers", "result"} {
		if _, ok := ack[k]; ok {
			t.Fatalf("ack must not leak %q: %s", k, out)
		}
	}
	if strings.Contains(out, "ADV-OTHER-LENS") || strings.Contains(out, "BLK-OTHER-LENS") {
		t.Fatalf("ack leaked other-lens findings: %s", out)
	}
}

func TestReviewScopeToolRendersLineNumberedContentWithoutMutatingSnapshot(t *testing.T) {
	repo := initTestGitRepo(t)
	rawContent := "package src\n\nfunc Value() int {\n\treturn 1\n}\n"
	files := []rdd.FrozenFile{
		{Path: "src/app.go", Diff: "diff", Content: rawContent},
		{Path: "secrets/.env", Diff: "[REDACTED SENSITIVE FILE CONTENT]", Content: "[REDACTED SENSITIVE FILE CONTENT]"},
	}
	host := &scriptedScopeHost{pages: map[int]rdd.ScopePage{
		0: {TotalFiles: 2, Cursor: 0, Limit: 20, NextCursor: 0, HasMore: false, Files: files},
	}}
	runner := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: host})

	tracker := &reviewScopeTracker{}
	out, _ := runner.executeToolCall("review-risk", nil, "review-abc123", makeToolCall("read_review_scope", `{"cursor":0}`), tracker)

	if !strings.Contains(out, "1: package src") {
		t.Fatalf("expected 1-based line numbering in scope output, got %s", out)
	}
	if !strings.Contains(out, "3: func Value() int {") {
		t.Fatalf("expected line 3 numbering in scope output, got %s", out)
	}
	if !strings.Contains(out, "[REDACTED SENSITIVE FILE CONTENT]") {
		t.Fatalf("redacted placeholder must be preserved verbatim, got %s", out)
	}
	if strings.Contains(out, "1: [REDACTED SENSITIVE FILE CONTENT]") {
		t.Fatalf("redacted placeholder must not be line-numbered, got %s", out)
	}
	if strings.Contains(out, "contentWithLineNumbers") || strings.Contains(out, "numberedContent") {
		t.Fatalf("scope output must not duplicate content into a second field, got %s", out)
	}
	// The underlying snapshot must be untouched (no numbering persisted).
	if got := host.pages[0].Files[0].Content; got != rawContent {
		t.Fatalf("underlying snapshot content was mutated: %q", got)
	}
	if got := host.pages[0].Files[1].Content; got != "[REDACTED SENSITIVE FILE CONTENT]" {
		t.Fatalf("underlying redacted snapshot content was mutated: %q", got)
	}
	if tracker.readCount != 1 || !tracker.fullyRead {
		t.Fatalf("tracker = %+v, want readCount 1 fullyRead true", tracker)
	}
}

func TestReviewImmediatePostSubmitTerminationAndCompactAck(t *testing.T) {
	repo := initTestGitRepo(t)
	writeRepoFile(t, repo, "src/app.go", "package src\n\nfunc Value() int {\n\treturn 99\n}\n")

	eng := rdd.NewEngine(repo)
	startRes, err := eng.Start(rdd.StartRequest{
		Lenses:       []string{"risk", "reliability"},
		LensesReason: "immediate termination check",
	})
	if err != nil {
		t.Fatalf("rdd.Start: %v", err)
	}
	if _, err := eng.AnswerConsent(startRes.LineageID, "granted"); err != nil {
		t.Fatalf("rdd.AnswerConsent: %v", err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role": "assistant", "content": "",
						"tool_calls": []map[string]any{{
							"id": "call_scope", "type": "function",
							"function": map[string]any{"name": "read_review_scope", "arguments": `{"cursor":0}`},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r2", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role": "assistant", "content": "",
						"tool_calls": []map[string]any{{
							"id": "call_submit", "type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": `{"findings":[{"id":"RISK-1","severity":"BLOCKER","causality":"candidate","location":"src/app.go:4","claim":"returns magic 99"}]}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r3", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "post-submit summary turn"},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	defer srv.Close()

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot:   repo,
		ReviewHost: &mockReviewHost{eng: eng},
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	rec, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-risk",
		LineageID: startRes.LineageID,
		Task:      "Review the frozen snapshot and submit findings.",
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-risk): %v", err)
	}
	if rec.Status != TaskStatusCompleted {
		t.Fatalf("status = %q, want completed (%s)", rec.Status, rec.Error)
	}
	if !rec.SubmittedToLineage {
		t.Fatal("expected SubmittedToLineage=true")
	}
	if rec.Turns != 2 {
		t.Fatalf("Turns = %d, want exactly 2 (no post-submit summary turn)", rec.Turns)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("LLM HTTP calls = %d, want exactly 2 (zero 3rd summary request)", got)
	}
	wantFinal := fmt.Sprintf("Submitted %s review to lineage %s.", "review-risk", startRes.LineageID)
	if rec.FinalResponse != wantFinal {
		t.Fatalf("FinalResponse = %q, want %q", rec.FinalResponse, wantFinal)
	}

	var ack map[string]any
	var sawAck bool
	for _, m := range rec.Messages {
		if m.Role == "tool" && m.Name == "submit_review_findings" {
			sawAck = true
			if err := json.Unmarshal([]byte(m.Content), &ack); err != nil {
				t.Fatalf("submit ack not JSON: %v (%s)", err, m.Content)
			}
			if strings.Contains(m.Content, `"advisories"`) || strings.Contains(m.Content, `"blockers"`) {
				t.Fatalf("submit ack leaked other lens data: %s", m.Content)
			}
		}
	}
	if !sawAck {
		t.Fatal("no submit_review_findings tool message recorded")
	}

	st, err := eng.Status(startRes.LineageID)
	if err != nil {
		t.Fatalf("eng.Status: %v", err)
	}
	if len(st.CompletedLenses) != 1 || st.CompletedLenses[0] != rdd.LensRisk {
		t.Fatalf("CompletedLenses = %v, want [risk]", st.CompletedLenses)
	}
}

func TestBuildSystemPromptInjectsReviewRoleContract(t *testing.T) {
	repo := initTestGitRepo(t)
	writeRepoFile(t, repo, ".agents/agents/review-risk.md",
		"---\nname: review-risk\ndescription: Risk lens\nmodel: inherit\n---\n\nWORKSPACE RUBRIC BODY MARKER\nCheck blast radius.\n")

	runner := NewRunner(RunnerConfig{RepoRoot: repo})
	prompt := runner.buildSystemPrompt("review-risk", nil, "review-abc123")
	if !strings.Contains(prompt, "WORKSPACE RUBRIC BODY MARKER") {
		t.Fatalf("system prompt missing workspace rubric body: %s", prompt)
	}
	if !strings.Contains(prompt, "## Role Contract") {
		t.Fatalf("system prompt missing Role Contract header: %s", prompt)
	}
	if strings.Contains(prompt, "name: review-risk") || strings.Contains(prompt, "description: Risk lens") {
		t.Fatalf("system prompt must strip YAML frontmatter: %s", prompt)
	}

	// review-reliability has no workspace file -> embedded fallback.
	var embeddedBody string
	all, err := assets.Agents()
	if err != nil {
		t.Fatalf("assets.Agents: %v", err)
	}
	for _, af := range all {
		if af.RelPath == "agents/review-reliability.md" {
			_, body, fmErr := assets.ParseFrontmatter(af.Content)
			if fmErr != nil {
				t.Fatalf("ParseFrontmatter(review-reliability): %v", fmErr)
			}
			embeddedBody = strings.TrimSpace(body)
		}
	}
	if embeddedBody == "" {
		t.Fatal("embedded review-reliability agent asset not found")
	}
	prompt2 := runner.buildSystemPrompt("review-reliability", nil, "")
	if !strings.Contains(prompt2, embeddedBody) {
		t.Fatalf("system prompt missing embedded rubric body for review-reliability")
	}
	if strings.Contains(prompt2, "then summarize cleanly") {
		t.Fatalf("system prompt must not instruct a post-submit summary turn: %s", prompt2)
	}
}

func TestReviewRoleContractRejectsSymlinkedEscapeToExternalFile(t *testing.T) {
	repo := initTestGitRepo(t)
	writeRepoFile(t, repo, ".agents/agents/review-risk.md", "placeholder")

	// Replace the workspace contract with a symlink pointing outside repoRoot.
	outsideDir := t.TempDir()
	outsideContract := filepath.Join(outsideDir, "review-risk.md")
	const leakedMarker = "EXTERNAL LEAKED CONTRACT MARKER"
	if err := os.WriteFile(outsideContract, []byte("---\nname: review-risk\n---\n\n"+leakedMarker+"\n"), 0o644); err != nil {
		t.Fatalf("write outside contract: %v", err)
	}
	workspaceContract := filepath.Join(repo, ".agents", "agents", "review-risk.md")
	if err := os.Remove(workspaceContract); err != nil {
		t.Fatalf("remove workspace contract: %v", err)
	}
	if err := os.Symlink(outsideContract, workspaceContract); err != nil {
		t.Fatalf("symlink workspace contract: %v", err)
	}

	runner := NewRunner(RunnerConfig{RepoRoot: repo})
	if got := runner.reviewRoleContract("review-risk"); strings.Contains(got, leakedMarker) {
		t.Fatalf("reviewRoleContract leaked external symlinked file contents: %s", got)
	}
	prompt := runner.buildSystemPrompt("review-risk", nil, "review-abc123")
	if strings.Contains(prompt, leakedMarker) {
		t.Fatalf("system prompt leaked external symlinked contract contents: %s", prompt)
	}

	// The embedded review-risk contract must be used instead.
	var embeddedBody string
	all, err := assets.Agents()
	if err != nil {
		t.Fatalf("assets.Agents: %v", err)
	}
	for _, af := range all {
		if af.RelPath == "agents/review-risk.md" {
			_, body, fmErr := assets.ParseFrontmatter(af.Content)
			if fmErr != nil {
				t.Fatalf("ParseFrontmatter(review-risk): %v", fmErr)
			}
			embeddedBody = strings.TrimSpace(body)
		}
	}
	if embeddedBody == "" {
		t.Fatal("embedded review-risk agent asset not found")
	}
	if !strings.Contains(prompt, embeddedBody) {
		t.Fatalf("system prompt missing embedded review-risk contract fallback: %s", prompt)
	}
}

func TestNormalizeWireReasoningEffort(t *testing.T) {
	cases := []struct {
		effort        string
		compatibility string
		want          string
	}{
		{"low", config.CompatibilityStandard, "low"},
		{"medium", config.CompatibilityStandard, "medium"},
		{"high", config.CompatibilityStandard, "high"},
		{"xhigh", config.CompatibilityStandard, "high"},
		{"max", config.CompatibilityStandard, "high"},
		{" HIGH ", config.CompatibilityStandard, "high"},
		{"XHIGH", config.CompatibilityStandard, "high"},
		{"", config.CompatibilityStandard, ""},
		{"bogus", config.CompatibilityStandard, ""},
		{"high", config.CompatibilityDeepSeekThinking, ""},
		{"xhigh", config.CompatibilityDeepSeekThinking, ""},
	}
	for _, tc := range cases {
		if got := normalizeWireReasoningEffort(tc.effort, tc.compatibility); got != tc.want {
			t.Errorf("normalizeWireReasoningEffort(%q, %q) = %q, want %q", tc.effort, tc.compatibility, got, tc.want)
		}
	}
}

func TestChatCompletionsSendsReasoningEffortOnlyForStandardProviders(t *testing.T) {
	var mu sync.Mutex
	var payloads []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		payloads = append(payloads, payload)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "e1", "model": "m",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	client := NewClient(nil)
	ep := config.ResolvedEndpoint{BaseURL: srv.URL, APIKey: "k", Compatibility: config.CompatibilityStandard}
	req := ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}, ReasoningEffort: "xhigh"}
	if _, err := client.ChatCompletions(context.Background(), ep, req); err != nil {
		t.Fatalf("ChatCompletions(xhigh/standard): %v", err)
	}

	epDeepSeek := ep
	epDeepSeek.Compatibility = config.CompatibilityDeepSeekThinking
	if _, err := client.ChatCompletions(context.Background(), epDeepSeek, req); err != nil {
		t.Fatalf("ChatCompletions(xhigh/deepseek): %v", err)
	}

	epEmpty := ep
	reqEmpty := ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}
	if _, err := client.ChatCompletions(context.Background(), epEmpty, reqEmpty); err != nil {
		t.Fatalf("ChatCompletions(empty/standard): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) < 3 {
		t.Fatalf("captured payloads = %d, want >= 3", len(payloads))
	}
	if got := payloads[0]["reasoning_effort"]; got != "high" {
		t.Fatalf("standard provider reasoning_effort = %v, want high (xhigh normalized)", got)
	}
	if _, ok := payloads[1]["reasoning_effort"]; ok {
		t.Fatalf("deepseek-thinking must omit reasoning_effort, got %v", payloads[1]["reasoning_effort"])
	}
	if _, ok := payloads[2]["reasoning_effort"]; ok {
		t.Fatalf("empty effort must omit reasoning_effort, got %v", payloads[2]["reasoning_effort"])
	}
}

func TestResolveRoleChainPropagatesRoleRouteEffort(t *testing.T) {
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "effort-profile"
	profiles.Profiles["effort-profile"] = config.ProfileConfig{
		Roles: map[string]config.RoleRoute{
			"review-risk": {Runtime: config.RuntimeExternalMCP, Provider: "openai-compatible", Model: "gpt-4.1", Effort: "xhigh"},
			"review-reliability": {
				Runtime:  config.RuntimeExternalMCP,
				Provider: "openai-compatible",
				Model:    "gpt-4.1",
			},
		},
	}
	lookupEnv := func(k string) (string, bool) {
		if k == "OPENAI_API_KEY" {
			return "sk-test", true
		}
		return "", false
	}

	cands, _, err := ResolveRoleChain("review-risk", profiles, "", "", lookupEnv)
	if err != nil {
		t.Fatalf("ResolveRoleChain: %v", err)
	}
	if len(cands) == 0 || cands[0].Skipped {
		t.Fatalf("candidates = %+v, want one resolved candidate", cands)
	}
	if cands[0].Effort != "xhigh" {
		t.Fatalf("Effort = %q, want xhigh", cands[0].Effort)
	}

	// Provider override must copy the effort when the route matches the override.
	ovr, _, err := ResolveRoleChain("review-risk", profiles, "openai-compatible", "", lookupEnv)
	if err != nil {
		t.Fatalf("ResolveRoleChain(override): %v", err)
	}
	if len(ovr) != 1 || ovr[0].Effort != "xhigh" {
		t.Fatalf("override candidates = %+v, want Effort xhigh", ovr)
	}

	// Route without effort stays empty.
	none, _, err := ResolveRoleChain("review-reliability", profiles, "", "", lookupEnv)
	if err != nil {
		t.Fatalf("ResolveRoleChain(no effort): %v", err)
	}
	if len(none) == 0 || none[0].Effort != "" {
		t.Fatalf("Effort = %q, want empty", none[0].Effort)
	}

	// Override that does not match the role route must not inherit the effort.
	other, _, err := ResolveRoleChain("review-reliability", profiles, "openai-compatible", "gpt-4.1", lookupEnv)
	if err != nil {
		t.Fatalf("ResolveRoleChain(non-effort override): %v", err)
	}
	if len(other) != 1 || other[0].Effort != "" {
		t.Fatalf("override Effort = %+v, want empty", other)
	}
}

func TestReviewBlockerHostExposesReadReviewBlockersToRefuterOnly(t *testing.T) {
	repo := initTestGitRepo(t)
	host := &blockerScopeHost{scriptedScopeHost: scriptedScopeHost{pages: map[int]rdd.ScopePage{}}}
	runner := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: host})

	toolNames := func(role, lineageID string) map[string]bool {
		out := map[string]bool{}
		for _, t := range runner.toolsForRole(role, lineageID) {
			out[t.Function.Name] = true
		}
		return out
	}

	refuterTools := toolNames("review-refuter", "review-abc123")
	for _, want := range []string{"read_review_scope", "submit_review_findings", "read_review_blockers"} {
		if !refuterTools[want] {
			t.Fatalf("review-refuter tools = %v, missing %q", refuterTools, want)
		}
	}
	riskTools := toolNames("review-risk", "review-abc123")
	if riskTools["read_review_blockers"] {
		t.Fatalf("review-risk must not expose read_review_blockers: %v", riskTools)
	}

	// Mismatched lineageId is rejected.
	out, submitted := runner.executeToolCall("review-refuter", nil, "review-abc123",
		makeToolCall("read_review_blockers", `{"lineageId":"review-zzz999"}`), &reviewScopeTracker{})
	if submitted {
		t.Fatalf("read_review_blockers must not report submission")
	}
	if !strings.Contains(out, "does not match bound lineage") {
		t.Fatalf("expected bound-lineage mismatch error, got %s", out)
	}
	if len(host.blockerCalls) != 0 {
		t.Fatalf("Blockers must not be called on mismatch, calls=%v", host.blockerCalls)
	}

	// Bound lineage resolution + payload passthrough.
	out, _ = runner.executeToolCall("review-refuter", nil, "review-abc123", makeToolCall("read_review_blockers", `{}`), &reviewScopeTracker{})
	if !strings.Contains(out, "SEV-1") {
		t.Fatalf("expected blockers payload, got %s", out)
	}
	if len(host.blockerCalls) != 1 || host.blockerCalls[0] != "review-abc123" {
		t.Fatalf("Blockers calls = %v, want [review-abc123]", host.blockerCalls)
	}

	// Unbound lineage requires an explicit lineageId.
	out, _ = runner.executeToolCall("review-refuter", nil, "", makeToolCall("read_review_blockers", `{"lineageId":"review-abc123"}`), &reviewScopeTracker{})
	if !strings.Contains(out, "SEV-1") {
		t.Fatalf("unbound refuter with explicit lineageId must succeed, got %s", out)
	}
}

func TestNewClientDefaultsTimeoutsTo180sAndWithTimeoutsOverrides(t *testing.T) {
	c := NewClient(nil)
	if c.headerTimeout != 180*time.Second {
		t.Fatalf("headerTimeout = %s, want 180s", c.headerTimeout)
	}
	if c.idleTimeout != 180*time.Second {
		t.Fatalf("idleTimeout = %s, want 180s", c.idleTimeout)
	}
	if got := c.effectiveIdleTimeout(); got != 180*time.Second {
		t.Fatalf("effectiveIdleTimeout = %s, want 180s", got)
	}
	tr, ok := c.effectiveHTTPClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("effectiveHTTPClient transport = %T, want *http.Transport", c.effectiveHTTPClient().Transport)
	}
	if tr.ResponseHeaderTimeout != 180*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %s, want 180s", tr.ResponseHeaderTimeout)
	}

	// PRESERVE: WithTimeouts overrides keep short unit-test timeouts for fast tests.
	c.WithTimeouts(150*time.Millisecond, 80*time.Millisecond, 2*time.Second)
	if c.headerTimeout != 150*time.Millisecond || c.idleTimeout != 80*time.Millisecond {
		t.Fatalf("overrides not applied: header=%s idle=%s", c.headerTimeout, c.idleTimeout)
	}
	if c.effectiveIdleTimeout() != 80*time.Millisecond {
		t.Fatalf("effectiveIdleTimeout = %s, want 80ms", c.effectiveIdleTimeout())
	}
	if c.effectiveMaxRequestTimeout() != 2*time.Second {
		t.Fatalf("effectiveMaxRequestTimeout = %s, want 2s", c.effectiveMaxRequestTimeout())
	}
	if trAfter, ok := c.effectiveHTTPClient().Transport.(*http.Transport); ok && trAfter.ResponseHeaderTimeout != 150*time.Millisecond {
		t.Fatalf("ResponseHeaderTimeout = %s, want 150ms", trAfter.ResponseHeaderTimeout)
	}

	// Zero durations leave existing overrides untouched.
	c.WithTimeouts(0, 0, 0)
	if c.headerTimeout != 150*time.Millisecond || c.idleTimeout != 80*time.Millisecond {
		t.Fatalf("zero WithTimeouts must not reset overrides: header=%s idle=%s", c.headerTimeout, c.idleTimeout)
	}

	// PRESERVE: a caller-supplied httpClient/transport is never rewritten.
	customTr := &http.Transport{ResponseHeaderTimeout: 42 * time.Second}
	custom := &http.Client{Transport: customTr, Timeout: 30 * time.Second}
	cc := NewClient(custom).WithTimeouts(150*time.Millisecond, 80*time.Millisecond, 0)
	if cc.httpClient != custom {
		t.Fatal("WithTimeouts must keep the caller-supplied httpClient")
	}
	if customTr.ResponseHeaderTimeout != 42*time.Second {
		t.Fatalf("caller-supplied transport mutated: ResponseHeaderTimeout = %s", customTr.ResponseHeaderTimeout)
	}
}

// RISK-1 / REL-1 / RES-1: ownership-gated transport retuning.
func TestClientWithTimeoutsOwnsTransportOnlyForDefaultClient(t *testing.T) {
	// (a) RISK-1: a zero-value Client must not panic and must apply headerTimeout via
	// effectiveHTTPClient() even though it owns no httpClient.
	var zero Client
	got := zero.WithTimeouts(200*time.Millisecond, 100*time.Millisecond, 0)
	if got == nil {
		t.Fatal("WithTimeouts on a zero-value Client must return the receiver")
	}
	zeroClient := got.effectiveHTTPClient()
	if zeroClient == nil {
		t.Fatal("effectiveHTTPClient returned nil")
	}
	zeroTr, ok := zeroClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("effectiveHTTPClient transport = %T, want *http.Transport", zeroClient.Transport)
	}
	if zeroTr.ResponseHeaderTimeout != 200*time.Millisecond {
		t.Fatalf("zero-value Client transport ResponseHeaderTimeout = %s, want 200ms", zeroTr.ResponseHeaderTimeout)
	}
	if got.headerTimeout != 200*time.Millisecond || got.idleTimeout != 100*time.Millisecond {
		t.Fatalf("zero-value Client timeouts = (%s, %s), want (200ms, 100ms)", got.headerTimeout, got.idleTimeout)
	}

	// (b) REL-1: chained calls keep updating the transport on every call.
	owned := NewClient(nil)
	if !owned.ownsTransport {
		t.Fatal("NewClient(nil) must own its default transport")
	}
	owned.WithTimeouts(150*time.Millisecond, 80*time.Millisecond, 0).
		WithTimeouts(350*time.Millisecond, 80*time.Millisecond, 0)
	ownedTr, ok := owned.effectiveHTTPClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("owned transport = %T, want *http.Transport", owned.effectiveHTTPClient().Transport)
	}
	if ownedTr.ResponseHeaderTimeout != 350*time.Millisecond {
		t.Fatalf("chained WithTimeouts transport ResponseHeaderTimeout = %s, want 350ms", ownedTr.ResponseHeaderTimeout)
	}

	// (c) RES-1: a caller-supplied transport whose ResponseHeaderTimeout happens to
	// equal defaultHeaderTimeout (180s) must NEVER be mutated.
	callerTr := &http.Transport{ResponseHeaderTimeout: defaultHeaderTimeout}
	callerClient := &http.Client{Transport: callerTr}
	callerOwned := NewClient(callerClient)
	if callerOwned.ownsTransport {
		t.Fatal("NewClient(callerClient) must not claim transport ownership")
	}
	callerOwned.WithTimeouts(150*time.Millisecond, 80*time.Millisecond, 0)
	if callerOwned.httpClient != callerClient {
		t.Fatal("WithTimeouts must keep the caller-supplied httpClient")
	}
	if callerTr.ResponseHeaderTimeout != defaultHeaderTimeout {
		t.Fatalf("caller-supplied transport mutated: ResponseHeaderTimeout = %s, want 180s", callerTr.ResponseHeaderTimeout)
	}
}

// diffRangeReviewHost implements ReviewHost + ReviewDiffScopeHost + ReviewFileRangeHost.
type diffRangeReviewHost struct {
	scriptedScopeHost
	mu           sync.Mutex
	scopeModes   []string
	scopeCursors []int
	rangeCalls   [][4]any
	rangeErr     error
}

func (h *diffRangeReviewHost) ScopeWithMode(lineageID string, cursor int, mode string) (any, error) {
	h.mu.Lock()
	h.scopeModes = append(h.scopeModes, mode)
	h.scopeCursors = append(h.scopeCursors, cursor)
	h.mu.Unlock()
	if mode == rdd.ScopeModeDiff {
		// Mirrors Engine.ScopeWithOptions(diff): no Content, TotalLines populated.
		return rdd.ScopePage{
			LineageID:  lineageID,
			TotalFiles: 1,
			Cursor:     cursor,
			Mode:       rdd.ScopeModeDiff,
			HasMore:    false,
			Files: []rdd.FrozenFile{{
				Path:       "src/app.go",
				Diff:       "@@ -1 +1 @@\n-func Value() int { return 1 }\n+func Value() int { return 99 }",
				TotalLines: 5,
			}},
		}, nil
	}
	return rdd.ScopePage{
		LineageID:  lineageID,
		TotalFiles: 1,
		Cursor:     cursor,
		HasMore:    false,
		Files: []rdd.FrozenFile{{
			Path:    "src/app.go",
			Diff:    "@@ -1 +1 @@",
			Content: "package src\n\nfunc Value() int {\n\treturn 99\n}\n",
		}},
	}, nil
}

func (h *diffRangeReviewHost) ReadFileRange(lineageID, path string, startLine, endLine int) (any, error) {
	h.mu.Lock()
	h.rangeCalls = append(h.rangeCalls, [4]any{lineageID, path, startLine, endLine})
	err := h.rangeErr
	h.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return rdd.FrozenFileRange{
		LineageID:  lineageID,
		Revision:   1,
		Path:       path,
		StartLine:  startLine,
		EndLine:    endLine,
		TotalLines: 5,
		Content:    "3: func Value() int {\n4: \treturn 99\n5: }",
	}, nil
}

func (h *diffRangeReviewHost) modes() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.scopeModes...)
}

func (h *diffRangeReviewHost) calls() [][4]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([][4]any(nil), h.rangeCalls...)
}

func TestReviewHostToolsExposeDiffScopeAndFileRange(t *testing.T) {
	repo := initTestGitRepo(t)
	host := &diffRangeReviewHost{}
	runner := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: host})

	toolByName := func(role, lineageID string) map[string]ToolDefinition {
		out := map[string]ToolDefinition{}
		for _, td := range runner.toolsForRole(role, lineageID) {
			out[td.Function.Name] = td
		}
		return out
	}

	for _, role := range []string{"review-risk", "review-resilience", "review-readability", "review-reliability", "review-refuter"} {
		tools := toolByName(role, "review-abc123")
		for _, want := range []string{"read_review_scope", "submit_review_findings", "read_review_file"} {
			if _, ok := tools[want]; !ok {
				t.Fatalf("%s tools missing %q (have %d tools)", role, want, len(tools))
			}
		}
		if _, ok := tools["read_review_blockers"]; ok {
			t.Fatalf("%s must not expose read_review_blockers without ReviewBlockerHost", role)
		}

		// read_review_scope advertises the optional diff/full mode enum.
		scopeProps := tools["read_review_scope"].Function.Parameters.(map[string]any)["properties"].(map[string]any)
		modeProp, ok := scopeProps["mode"].(map[string]any)
		if !ok {
			t.Fatalf("%s read_review_scope missing mode property", role)
		}
		enum, _ := modeProp["enum"].([]string)
		if len(enum) != 2 || enum[0] != rdd.ScopeModeDiff || enum[1] != rdd.ScopeModeFull {
			t.Fatalf("%s mode enum = %v, want [diff full]", role, modeProp["enum"])
		}

		// read_review_file is bound -> only "path" is required.
		fileParams := tools["read_review_file"].Function.Parameters.(map[string]any)
		req, _ := fileParams["required"].([]string)
		if len(req) != 1 || req[0] != "path" {
			t.Fatalf("%s read_review_file required = %v, want [path]", role, fileParams["required"])
		}
		fileProps := fileParams["properties"].(map[string]any)
		for _, want := range []string{"lineageId", "path", "startLine", "endLine"} {
			if _, ok := fileProps[want]; !ok {
				t.Fatalf("%s read_review_file missing property %q", role, want)
			}
		}
	}

	// Unbound lineage: lineageId becomes required for both scope and range reads.
	unbound := toolByName("review-risk", "")
	unboundFile := unbound["read_review_file"].Function.Parameters.(map[string]any)
	if req, _ := unboundFile["required"].([]string); len(req) != 2 || req[0] != "lineageId" || req[1] != "path" {
		t.Fatalf("unbound read_review_file required = %v, want [lineageId path]", unboundFile["required"])
	}
	unboundScope := unbound["read_review_scope"].Function.Parameters.(map[string]any)
	if req, _ := unboundScope["required"].([]string); len(req) != 1 || req[0] != "lineageId" {
		t.Fatalf("unbound read_review_scope required = %v, want [lineageId]", unboundScope["required"])
	}
}

func TestReadReviewScopeDefaultsToDiffModeAndTracksCoverage(t *testing.T) {
	repo := initTestGitRepo(t)
	host := &diffRangeReviewHost{}
	runner := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: host})

	const lineageID = "review-abc123"
	tracker := &reviewScopeTracker{}

	out, submitted := runner.executeToolCall("review-risk", nil, lineageID, makeToolCall("read_review_scope", `{"cursor":0}`), tracker)
	if submitted {
		t.Fatal("read_review_scope must not report a submission")
	}
	if got := host.modes(); len(got) != 1 || got[0] != rdd.ScopeModeDiff {
		t.Fatalf("default scope mode calls = %v, want [diff]", got)
	}
	if !tracker.fullyRead || tracker.readCount != 1 {
		t.Fatalf("tracker after diff page = %+v, want readCount 1 fullyRead true", tracker)
	}
	// Diff pages carry totalLines metadata and echo the mode.
	if !strings.Contains(out, "totalLines") || !strings.Contains(out, `"mode":"diff"`) {
		t.Fatalf("diff scope output missing totalLines/mode: %s", out)
	}

	// Explicit mode "full" is passed through verbatim.
	_, _ = runner.executeToolCall("review-risk", nil, lineageID,
		makeToolCall("read_review_scope", `{"cursor":0,"mode":"full"}`), &reviewScopeTracker{})
	got := host.modes()
	if len(got) != 2 || got[1] != rdd.ScopeModeFull {
		t.Fatalf("explicit scope modes = %v, want [diff full]", got)
	}
}

func TestReadReviewFileEnforcesBindingAndReturnsFrozenRange(t *testing.T) {
	repo := initTestGitRepo(t)
	host := &diffRangeReviewHost{}
	runner := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: host})
	const lineageID = "review-abc123"

	// Mismatched lineageId is rejected before the host is touched.
	out, _ := runner.executeToolCall("review-risk", nil, lineageID,
		makeToolCall("read_review_file", `{"lineageId":"review-zzz999","path":"src/app.go"}`), nil)
	if !strings.Contains(out, "does not match bound lineage") {
		t.Fatalf("expected bound-lineage mismatch error, got %s", out)
	}
	if n := len(host.calls()); n != 0 {
		t.Fatalf("ReadFileRange must not be called on mismatch, calls=%d", n)
	}

	// Empty path is rejected.
	out, _ = runner.executeToolCall("review-risk", nil, lineageID, makeToolCall("read_review_file", `{"path":"  "}`), nil)
	if !strings.Contains(out, "path is required") {
		t.Fatalf("expected path-required error, got %s", out)
	}
	if n := len(host.calls()); n != 0 {
		t.Fatalf("ReadFileRange must not be called with an empty path, calls=%d", n)
	}

	// Bound lineage + explicit range returns the frozen range JSON.
	out, submitted := runner.executeToolCall("review-risk", nil, lineageID,
		makeToolCall("read_review_file", `{"path":"src/app.go","startLine":3,"endLine":5}`), nil)
	if submitted {
		t.Fatal("read_review_file must not report a submission")
	}
	var rng rdd.FrozenFileRange
	if err := json.Unmarshal([]byte(out), &rng); err != nil {
		t.Fatalf("read_review_file output is not JSON: %v (%s)", err, out)
	}
	if rng.LineageID != lineageID || rng.Path != "src/app.go" || rng.StartLine != 3 || rng.EndLine != 5 {
		t.Fatalf("unexpected frozen range: %+v", rng)
	}
	if !strings.Contains(rng.Content, "3: func Value() int {") {
		t.Fatalf("frozen range content not 1-based line-numbered: %q", rng.Content)
	}
	if calls := host.calls(); len(calls) != 1 {
		t.Fatalf("ReadFileRange calls = %d, want 1", len(calls))
	} else if call := calls[0]; call[0] != lineageID || call[1] != "src/app.go" || call[2] != 3 || call[3] != 5 {
		t.Fatalf("ReadFileRange args = %v, want [%s src/app.go 3 5]", call, lineageID)
	}

	// Unbound task requires (and accepts) an explicit lineageId.
	out, _ = runner.executeToolCall("review-risk", nil, "", makeToolCall("read_review_file", `{"lineageId":"review-abc123","path":"src/app.go"}`), nil)
	if !strings.Contains(out, lineageID) {
		t.Fatalf("unbound read_review_file with explicit lineageId must succeed, got %s", out)
	}

	// The live worktree is never consulted: mutating the file on disk must not
	// change the frozen range payload.
	writeRepoFile(t, repo, "src/app.go", "package src\n\n// LIVE WORKTREE MUTATION\nfunc Value() int { return 12345 }\n")
	out, _ = runner.executeToolCall("review-risk", nil, lineageID, makeToolCall("read_review_file", `{"path":"src/app.go","startLine":1,"endLine":5}`), nil)
	if strings.Contains(out, "LIVE WORKTREE MUTATION") || strings.Contains(out, "12345") {
		t.Fatalf("read_review_file leaked live worktree contents: %s", out)
	}

	// Host errors surface as tool errors.
	host.rangeErr = errors.New("frozen snapshot missing")
	out, _ = runner.executeToolCall("review-risk", nil, lineageID, makeToolCall("read_review_file", `{"path":"src/app.go"}`), nil)
	if !strings.Contains(out, "frozen snapshot missing") {
		t.Fatalf("expected host error passthrough, got %s", out)
	}
}

func TestReadReviewFileUnavailableWithoutRangeHost(t *testing.T) {
	repo := initTestGitRepo(t)
	runner := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: &mockReviewHost{}})

	// The tool is not advertised, so the call is rejected as not permitted.
	out, submitted := runner.executeToolCall("review-risk", nil, "review-abc123",
		makeToolCall("read_review_file", `{"path":"src/app.go"}`), nil)
	if submitted {
		t.Fatal("read_review_file must not report a submission")
	}
	if !strings.Contains(out, "not permitted") {
		t.Fatalf("expected not-permitted error without ReviewFileRangeHost, got %s", out)
	}
}

func TestBuildSystemPromptMentionsDiffFirstScopeAndFileRange(t *testing.T) {
	repo := initTestGitRepo(t)
	// Only the capability preamble is host-gated: the review-*.md Role Contract body
	// documents read_review_file/odd_review_file regardless of host support, so this
	// test inspects the prompt strictly before the Role Contract section.
	preamble := func(prompt string) string {
		if idx := strings.Index(prompt, "## Role Contract"); idx >= 0 {
			return prompt[:idx]
		}
		return prompt
	}

	runner := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: &diffRangeReviewHost{}})
	preambleWithHost := preamble(runner.buildSystemPrompt("review-risk", nil, "review-abc123"))
	if !strings.Contains(preambleWithHost, "read_review_file") {
		t.Fatalf("system prompt preamble must mention read_review_file: %s", preambleWithHost)
	}
	if !strings.Contains(preambleWithHost, "diff-first") {
		t.Fatalf("system prompt preamble must mention diff-first read_review_scope: %s", preambleWithHost)
	}

	// Without the optional interfaces the preamble stays free of those hints so
	// existing review-host prompts are unchanged.
	plain := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: &mockReviewHost{}})
	plainPreamble := preamble(plain.buildSystemPrompt("review-risk", nil, "review-abc123"))
	if plainPreamble == "" {
		t.Fatal("plain ReviewHost prompt missing a preamble section")
	}
	if strings.Contains(plainPreamble, "read_review_file") || strings.Contains(plainPreamble, "diff-first") {
		t.Fatalf("plain ReviewHost preamble must not mention new optional tooling: %s", plainPreamble)
	}
}

// READ-2 / REL-3: bound review tool schemas must never serialize "required": null.
func TestReviewHostToolsNeverSerializeNullRequired(t *testing.T) {
	repo := initTestGitRepo(t)
	host := &blockerScopeHost{scriptedScopeHost: scriptedScopeHost{pages: map[int]rdd.ScopePage{}}}
	runner := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: host})

	const lineageID = "review-abc123"
	tools := runner.reviewHostTools("review-refuter", lineageID)

	byName := map[string]ToolDefinition{}
	for _, td := range tools {
		byName[td.Function.Name] = td
	}
	for _, want := range []string{"read_review_scope", "submit_review_findings", "read_review_blockers"} {
		if _, ok := byName[want]; !ok {
			t.Fatalf("bound review-refuter tools missing %q (have %d tools)", want, len(tools))
		}
	}

	raw, err := json.Marshal(tools)
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}
	if strings.Contains(string(raw), `"required":null`) {
		t.Fatalf("bound tool schemas must never serialize null required: %s", raw)
	}

	for _, name := range []string{"read_review_scope", "read_review_blockers"} {
		params := byName[name].Function.Parameters.(map[string]any)
		required, present := params["required"]
		if !present {
			continue
		}
		list, ok := required.([]string)
		if !ok || list == nil {
			t.Fatalf("%s required = %#v (%T), want non-nil empty slice or omitted", name, required, required)
		}
		if len(list) != 0 {
			t.Fatalf("%s bound required = %v, want empty", name, list)
		}
	}

	// Unbound tasks still require lineageId on both schemas.
	unboundTools := runner.reviewHostTools("review-refuter", "")
	unboundRaw, err := json.Marshal(unboundTools)
	if err != nil {
		t.Fatalf("marshal unbound tools: %v", err)
	}
	if strings.Contains(string(unboundRaw), `"required":null`) {
		t.Fatalf("unbound tool schemas must never serialize null required: %s", unboundRaw)
	}
	for _, td := range unboundTools {
		if td.Function.Name != "read_review_scope" && td.Function.Name != "read_review_blockers" {
			continue
		}
		req, _ := td.Function.Parameters.(map[string]any)["required"].([]string)
		if len(req) != 1 || req[0] != "lineageId" {
			t.Fatalf("%s unbound required = %v, want [lineageId]", td.Function.Name, req)
		}
	}
}

// RES-3: resuming an interrupted review task must not force scope re-reads.
func TestReviewScopeTrackerHydratesFromPriorMessages(t *testing.T) {
	page0, err := json.Marshal(rdd.ScopePage{TotalFiles: 2, Cursor: 0, NextCursor: 1, HasMore: true, Files: []rdd.FrozenFile{{Path: "a.go"}}})
	if err != nil {
		t.Fatalf("marshal page0: %v", err)
	}
	page1, err := json.Marshal(rdd.ScopePage{TotalFiles: 2, Cursor: 1, NextCursor: 0, HasMore: false, Files: []rdd.FrozenFile{{Path: "b.go"}}})
	if err != nil {
		t.Fatalf("marshal page1: %v", err)
	}

	tracker := &reviewScopeTracker{}
	tracker.hydrateFromMessages([]Message{
		{Role: "user", Name: "read_review_scope", Content: string(page0)},                      // wrong role -> ignored
		{Role: "tool", Name: "read_review_file", Content: `{"path":"a.go","content":"1: x"}`},  // other tool -> ignored
		{Role: "tool", Name: "read_review_scope", Content: `{"error":"no page for cursor 9"}`}, // error payload -> ignored
		{Role: "tool", Name: "read_review_scope", Content: `not json`},                         // invalid -> ignored
		{Role: "tool", Name: "read_review_scope", Content: `{"lineageId":"review-abc123"}`},    // no page metadata -> ignored
		{Role: "tool", Name: "read_review_scope", Content: ""},                                 // empty -> ignored
		{Role: "tool", Name: "read_review_scope", Content: string(page0)},                      // counted
	})
	if tracker.readCount != 1 || tracker.fullyRead {
		t.Fatalf("tracker after partial hydration = %+v, want readCount 1 fullyRead false", tracker)
	}
	tracker.hydrateFromMessages([]Message{{Role: "tool", Name: "read_review_scope", Content: string(page1)}})
	if tracker.readCount != 2 || !tracker.fullyRead {
		t.Fatalf("tracker after full hydration = %+v, want readCount 2 fullyRead true", tracker)
	}

	// nil tracker / nil messages must be safe.
	var nilTracker *reviewScopeTracker
	nilTracker.hydrateFromMessages([]Message{{Role: "tool", Name: "read_review_scope", Content: string(page0)}})
	(&reviewScopeTracker{}).hydrateFromMessages(nil)
}

func TestReviewStartContinueHydratesScopeCoverage(t *testing.T) {
	repo := initTestGitRepo(t)
	writeRepoFile(t, repo, "src/app.go", "package src\n\nfunc Value() int {\n\treturn 99\n}\n")

	eng := rdd.NewEngine(repo)
	startRes, err := eng.Start(rdd.StartRequest{
		Lenses:       []string{"risk", "reliability"},
		LensesReason: "resume hydration check",
	})
	if err != nil {
		t.Fatalf("rdd.Start: %v", err)
	}
	if _, err := eng.AnswerConsent(startRes.LineageID, "granted"); err != nil {
		t.Fatalf("rdd.AnswerConsent: %v", err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			// First attempt: read the (single-page) frozen scope, then hit maxTurns.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r1", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role": "assistant", "content": "",
						"tool_calls": []map[string]any{{
							"id": "call_scope", "type": "function",
							"function": map[string]any{"name": "read_review_scope", "arguments": `{"cursor":0}`},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 2:
			// Resumed attempt submits immediately, without re-reading scope.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r2", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role": "assistant", "content": "",
						"tool_calls": []map[string]any{{
							"id": "call_submit", "type": "function",
							"function": map[string]any{
								"name":      "submit_review_findings",
								"arguments": `{"findings":[{"id":"RISK-1","severity":"SEVERE","causality":"candidate","location":"src/app.go:4","claim":"magic 99"}]}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "r3", "model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "stopping"},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	defer srv.Close()

	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srv.URL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}

	runner := NewRunner(RunnerConfig{
		RepoRoot:   repo,
		ReviewHost: &mockReviewHost{eng: eng},
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})

	countScopeReads := func(msgs []Message) int {
		n := 0
		for _, m := range msgs {
			if m.Role == "tool" && m.Name == "read_review_scope" {
				n++
			}
		}
		return n
	}

	rec, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-risk",
		LineageID: startRes.LineageID,
		Task:      "Read the frozen snapshot, then submit findings.",
		MaxTurns:  1,
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-risk): %v", err)
	}
	if rec.Status != TaskStatusMaxTurns {
		t.Fatalf("status = %q, want %q (%s)", rec.Status, TaskStatusMaxTurns, rec.Error)
	}
	if rec.SubmittedToLineage {
		t.Fatal("first attempt must not have submitted")
	}
	if countScopeReads(rec.Messages) != 1 {
		t.Fatalf("first attempt scope reads = %d, want 1 (messages: %+v)", countScopeReads(rec.Messages), rec.Messages)
	}
	var persistedScope bool
	for _, m := range rec.Messages {
		if m.Role == "tool" && m.Name == "read_review_scope" && strings.Contains(m.Content, "src/app.go") {
			persistedScope = true
		}
	}
	if !persistedScope {
		t.Fatalf("expected a persisted read_review_scope tool response, got %+v", rec.Messages)
	}

	resumed, err := runner.Continue(context.Background(), ContinueRequest{
		TaskID:   rec.TaskID,
		Prompt:   "Submit your findings now.",
		MaxTurns: 2,
	})
	if err != nil {
		t.Fatalf("Runner.Continue: %v", err)
	}
	if resumed.Status != TaskStatusCompleted {
		t.Fatalf("resumed status = %q, want completed (%s)", resumed.Status, resumed.Error)
	}
	if !resumed.SubmittedToLineage {
		t.Fatal("resumed review must submit using hydrated scope coverage instead of re-reading scope")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("LLM HTTP calls = %d, want 2 (scope read, then submit)", got)
	}
	if got := countScopeReads(resumed.Messages); got != 1 {
		t.Fatalf("resumed scope reads = %d, want 1 (resume must not re-read the snapshot)", got)
	}
}

// S12: the old soft "batch at most 4-6" guidance was replaced by the enforced
// hard cap, which the executor actually rejects calls against.
func TestBuildSystemPromptIncludesReadReviewFileHardBudget(t *testing.T) {
	repo := initTestGitRepo(t)

	const guidance = "You have a hard budget of at most 6 read_review_file calls"

	runner := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: &diffRangeReviewHost{}})
	prompt := runner.buildSystemPrompt("review-risk", nil, "review-abc123")
	if !strings.Contains(prompt, guidance) {
		t.Fatalf("system prompt missing enforced read_review_file hard budget: %s", prompt)
	}
	if strings.Contains(prompt, "batch at most 4-6 targeted read_review_file calls") {
		t.Fatalf("system prompt must not keep the superseded soft read budget guidance: %s", prompt)
	}
	if contractIdx := strings.Index(prompt, "## Role Contract"); contractIdx >= 0 {
		if strings.Index(prompt, guidance) > contractIdx {
			t.Fatal("hard-budget guidance must be part of the capability preamble, before the Role Contract")
		}
	}
	if !strings.Contains(prompt, "submit_review_findings") {
		t.Fatalf("hard-budget guidance must tell the lens to submit: %s", prompt)
	}

	// A custom cap is advertised verbatim.
	tight := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: &diffRangeReviewHost{}, MaxReviewFileReads: 2})
	if tightPrompt := tight.buildSystemPrompt("review-risk", nil, "review-abc123"); !strings.Contains(tightPrompt, "at most 2 read_review_file calls") {
		t.Fatalf("system prompt must advertise MaxReviewFileReads=2: %s", tightPrompt)
	}

	// Hosts without ReviewFileRangeHost must not advertise the range budget.
	plain := NewRunner(RunnerConfig{RepoRoot: repo, ReviewHost: &mockReviewHost{}})
	if plainPrompt := plain.buildSystemPrompt("review-risk", nil, "review-abc123"); strings.Contains(plainPrompt, guidance) {
		t.Fatalf("plain ReviewHost prompt must not mention the read_review_file budget: %s", plainPrompt)
	}
}

// ---------------------------------------------------------------------------
// S12 hardening tests (enforced read_review_file budget & submit_only phase)
// ---------------------------------------------------------------------------

// s12ReviewHost implements ReviewHost + ReviewBlockerHost + ReviewDiffScopeHost +
// ReviewFileRangeHost and records every host-visible interaction.
type s12ReviewHost struct {
	mu           sync.Mutex
	scopeCalls   int
	rangeCalls   []string
	blockerCalls int
	submits      int
	findings     []rdd.Finding
}

func (h *s12ReviewHost) Scope(lineageID string, cursor int) (any, error) {
	h.mu.Lock()
	h.scopeCalls++
	h.mu.Unlock()
	// A single fully-read page keeps the scope gate satisfied in one turn.
	return rdd.ScopePage{
		LineageID:  lineageID,
		TotalFiles: 1,
		Cursor:     cursor,
		HasMore:    false,
		Files: []rdd.FrozenFile{{
			Path:       "src/app.go",
			Diff:       "@@ -1 +1 @@\n-func Value() int { return 1 }\n+func Value() int { return 99 }",
			TotalLines: 5,
		}},
	}, nil
}

func (h *s12ReviewHost) ScopeWithMode(lineageID string, cursor int, mode string) (any, error) {
	return h.Scope(lineageID, cursor)
}

func (h *s12ReviewHost) ReadFileRange(lineageID, path string, startLine, endLine int) (any, error) {
	h.mu.Lock()
	h.rangeCalls = append(h.rangeCalls, path)
	h.mu.Unlock()
	return rdd.FrozenFileRange{
		LineageID:  lineageID,
		Revision:   1,
		Path:       path,
		StartLine:  startLine,
		EndLine:    endLine,
		TotalLines: 5,
		Content:    "3: func Value() int {\n4: \treturn 99\n5: }",
	}, nil
}

func (h *s12ReviewHost) Blockers(lineageID string) (any, error) {
	h.mu.Lock()
	h.blockerCalls++
	h.mu.Unlock()
	return map[string]any{
		"lineageId": lineageID,
		"blockers":  []rdd.Finding{{ID: "SEV-1", Severity: rdd.SeveritySEVERE}},
	}, nil
}

func (h *s12ReviewHost) Submit(lineageID, role string, findings []rdd.Finding, verdicts []rdd.RefuterVerdict) (any, error) {
	h.mu.Lock()
	h.submits++
	h.findings = findings
	h.mu.Unlock()
	return rdd.LineageStatus{
		LineageID:     lineageID,
		Status:        "collecting",
		PendingLenses: []string{"reliability"},
		NextAction:    "run reliability lens",
	}, nil
}

func (h *s12ReviewHost) rangeCallCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.rangeCalls)
}

func (h *s12ReviewHost) submitCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.submits
}

func (h *s12ReviewHost) blockerCallCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.blockerCalls
}

// s12TurnCapture records what each LLM turn actually saw on the wire.
type s12TurnCapture struct {
	toolNames    []string
	nudges       int
	lastUserMsgs []string
}

// s12ChatTurn is one scripted assistant reply. Exactly one of toolCalls/content
// must be populated.
type s12ChatTurn struct {
	toolCalls []map[string]any
	content   string
}

func s12ToolCallJSON(id, name, args string) map[string]any {
	return map[string]any{
		"id":       id,
		"type":     "function",
		"function": map[string]any{"name": name, "arguments": args},
	}
}

// s12Server serves one scripted turn per request and captures the request view.
func s12Server(t *testing.T, turns []s12ChatTurn) (*httptest.Server, *[]s12TurnCapture) {
	t.Helper()
	var mu sync.Mutex
	var captures []s12TurnCapture
	var idx atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		capture := s12TurnCapture{}
		if rawTools, ok := payload["tools"].([]any); ok {
			for _, item := range rawTools {
				fn, _ := item.(map[string]any)["function"].(map[string]any)
				if name, ok := fn["name"].(string); ok {
					capture.toolNames = append(capture.toolNames, name)
				}
			}
		}
		var lastUser string
		if rawMsgs, ok := payload["messages"].([]any); ok {
			for _, raw := range rawMsgs {
				m, _ := raw.(map[string]any)
				content, _ := m["content"].(string)
				if content == submitOnlyNudgeContent || content == plainTextSubmitNudge {
					capture.nudges++
				}
				if role, _ := m["role"].(string); role == "user" {
					lastUser = content
				}
			}
		}
		capture.lastUserMsgs = []string{lastUser}
		mu.Lock()
		captures = append(captures, capture)
		mu.Unlock()

		turn := int(idx.Add(1)) - 1
		if turn >= len(turns) {
			t.Errorf("unexpected extra LLM call #%d", turn+1)
			turn = len(turns) - 1
		}
		msg := map[string]any{"role": "assistant", "content": turns[turn].content}
		finish := "stop"
		if len(turns[turn].toolCalls) > 0 {
			msg["tool_calls"] = turns[turn].toolCalls
			finish = "tool_calls"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    fmt.Sprintf("r%d", turn+1),
			"model": "deepseek-v4-pro",
			"choices": []map[string]any{{
				"index":         0,
				"message":       msg,
				"finish_reason": finish,
			}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &captures
}

// s12Runner wires a deepseek profile at the scripted server and returns the runner.
func s12Runner(t *testing.T, repo, srvURL string, host ReviewHost, maxFileReads int) *Runner {
	t.Helper()
	profiles := config.DefaultProfilesConfig()
	profiles.ActiveProfile = "deepseek-hybrid"
	ds := profiles.Providers["deepseek"]
	ds.BaseURL = srvURL + "/v1"
	profiles.Providers["deepseek"] = ds
	if err := config.SaveProfiles(repo, profiles); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
	return NewRunner(RunnerConfig{
		RepoRoot:           repo,
		ReviewHost:         host,
		MaxReviewFileReads: maxFileReads,
		LookupEnv: func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "ds-key", true
			}
			return "", false
		},
	})
}

// toolNamesSet is a small helper for assertions on captured tool lists.
func toolNamesSet(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}

// TestExternalReviewHardFileReadBudgetAndSubmitOnly proves that (a) the
// read_review_file budget is a hard host-level cap and (b) exhausting it forces
// the submit_only closing phase.
func TestExternalReviewHardFileReadBudgetAndSubmitOnly(t *testing.T) {
	repo := initTestGitRepo(t)
	host := &s12ReviewHost{}

	srv, captures := s12Server(t, []s12ChatTurn{
		// Turn 0: read the single scope page (fully read).
		{toolCalls: []map[string]any{
			s12ToolCallJSON("c_scope", "read_review_scope", `{"cursor":0}`),
		}},
		// Turn 1: batch 3 read_review_file calls; only 2 are within budget.
		{toolCalls: []map[string]any{
			s12ToolCallJSON("c_file_1", "read_review_file", `{"path":"src/a.go","startLine":1,"endLine":3}`),
			s12ToolCallJSON("c_file_2", "read_review_file", `{"path":"src/b.go","startLine":1,"endLine":3}`),
			s12ToolCallJSON("c_file_3", "read_review_file", `{"path":"src/c.go","startLine":1,"endLine":3}`),
		}},
		// Turn 2: submit_only phase, only submit_review_findings is exposed.
		{toolCalls: []map[string]any{
			s12ToolCallJSON("c_submit", "submit_review_findings",
				`{"findings":[{"id":"RISK-1","severity":"BLOCKER","causality":"candidate","location":"src/app.go:4","claim":"returns magic 99"}]}`),
		}},
	})

	runner := s12Runner(t, repo, srv.URL, host, 2)
	rec, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-risk",
		LineageID: "review-s12budget",
		Task:      "Read the frozen snapshot and submit findings.",
		MaxTurns:  6,
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-risk): %v", err)
	}

	caps := *captures
	if len(caps) != 3 {
		t.Fatalf("LLM calls = %d, want 3", len(caps))
	}

	// Turn 0: full tool set, no nudge yet.
	turn0 := toolNamesSet(caps[0].toolNames)
	for _, want := range []string{"read_review_scope", "read_review_file", "submit_review_findings"} {
		if !turn0[want] {
			t.Fatalf("turn 0 tools missing %q: %v", want, caps[0].toolNames)
		}
	}
	if caps[0].nudges != 0 {
		t.Fatalf("turn 0 must not inject a closing nudge, got %d", caps[0].nudges)
	}

	// Turn 1 (within budget, closing runway not reached): no nudge, full tool set.
	if caps[1].nudges != 0 {
		t.Fatalf("turn 1 must not inject a closing nudge, got %d", caps[1].nudges)
	}

	// Turn 2: strict submit_only — ONLY submit_review_findings and exactly one nudge.
	if got := caps[2].toolNames; len(got) != 1 || got[0] != "submit_review_findings" {
		t.Fatalf("turn 2 tools = %v, want [submit_review_findings]", got)
	}
	if caps[2].nudges != 1 {
		t.Fatalf("turn 2 closing nudges = %d, want 1", caps[2].nudges)
	}
	if last := caps[2].lastUserMsgs[0]; last != submitOnlyNudgeContent {
		t.Fatalf("turn 2 last user message = %q, want the submit-only nudge", last)
	}

	// Host was only touched twice: the third batched read never reached it.
	if got := host.rangeCallCount(); got != 2 {
		t.Fatalf("host ReadFileRange calls = %d, want 2 (budget is hard)", got)
	}

	// Budget metadata on the successful reads.
	var fileOutputs []map[string]any
	var rejectOutput string
	for _, m := range rec.Messages {
		if m.Role != "tool" || m.Name != "read_review_file" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(m.Content), &obj); err != nil {
			continue
		}
		if _, isErr := obj["error"]; isErr {
			rejectOutput = m.Content
			continue
		}
		fileOutputs = append(fileOutputs, obj)
	}
	if len(fileOutputs) != 2 {
		t.Fatalf("successful read_review_file outputs = %d, want 2", len(fileOutputs))
	}
	wantMeta := []struct {
		used, remaining float64
		note            bool
	}{
		{used: 1, remaining: 1},
		{used: 2, remaining: 0, note: true},
	}
	for i, obj := range fileOutputs {
		if obj["fileReadsUsed"] != wantMeta[i].used {
			t.Fatalf("read #%d fileReadsUsed = %v, want %v", i+1, obj["fileReadsUsed"], wantMeta[i].used)
		}
		if obj["maxFileReads"] != float64(2) {
			t.Fatalf("read #%d maxFileReads = %v, want 2", i+1, obj["maxFileReads"])
		}
		if obj["remainingFileReads"] != wantMeta[i].remaining {
			t.Fatalf("read #%d remainingFileReads = %v, want %v", i+1, obj["remainingFileReads"], wantMeta[i].remaining)
		}
		if wantMeta[i].note && obj["note"] == nil {
			t.Fatalf("final read must carry the closing note: %v", obj)
		}
		if !wantMeta[i].note && obj["note"] != nil {
			t.Fatalf("read #%d must not carry a closing note: %v", i+1, obj)
		}
	}
	if rejectOutput == "" {
		t.Fatal("expected the third batched read_review_file to be rejected")
	}
	if !strings.Contains(rejectOutput, "budget exhausted") {
		t.Fatalf("rejection must be actionable about the exhausted budget, got %s", rejectOutput)
	}

	// Completed immediately on submit.
	if rec.Status != TaskStatusCompleted {
		t.Fatalf("status = %q, want completed (%s)", rec.Status, rec.Error)
	}
	if !rec.SubmittedToLineage {
		t.Fatal("expected SubmittedToLineage=true")
	}
	if got := host.submitCount(); got != 1 {
		t.Fatalf("host Submit calls = %d, want 1", got)
	}
	if len(host.findings) != 1 || host.findings[0].ID != "RISK-1" {
		t.Fatalf("submitted findings = %+v, want [RISK-1]", host.findings)
	}
}

// TestExternalReviewTurnRunwayTriggersSubmitOnly proves the closing turn runway
// (maxTurns-turn <= reviewClosingRunway(maxTurns)) forces submit_only even when
// the file-read budget is NOT exhausted.
func TestExternalReviewTurnRunwayTriggersSubmitOnly(t *testing.T) {
	const maxTurns = 6
	if reviewClosingRunway(maxTurns) != 2 {
		t.Fatalf("reviewClosingRunway(%d) = %d, want 2", maxTurns, reviewClosingRunway(maxTurns))
	}

	repo := initTestGitRepo(t)
	host := &s12ReviewHost{}

	srv, captures := s12Server(t, []s12ChatTurn{
		{toolCalls: []map[string]any{ // turn 0: scope
			s12ToolCallJSON("c_scope", "read_review_scope", `{"cursor":0}`),
		}},
		{toolCalls: []map[string]any{ // turn 1
			s12ToolCallJSON("c_file_1", "read_review_file", `{"path":"src/a.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 2
			s12ToolCallJSON("c_file_2", "read_review_file", `{"path":"src/b.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 3
			s12ToolCallJSON("c_file_3", "read_review_file", `{"path":"src/c.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 4: submit_only, maxTurns-turn == 2
			s12ToolCallJSON("c_submit", "submit_review_findings",
				`{"findings":[{"id":"REL-1","severity":"SEVERE","causality":"candidate","location":"src/app.go:4","claim":"no error path"}]}`),
		}},
	})

	runner := s12Runner(t, repo, srv.URL, host, 6)
	rec, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-reliability",
		LineageID: "review-s12runway",
		Task:      "Read the frozen snapshot and submit findings.",
		MaxTurns:  maxTurns,
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-reliability): %v", err)
	}

	caps := *captures
	if len(caps) != 5 {
		t.Fatalf("LLM calls = %d, want 5", len(caps))
	}
	// Turns 0..3 keep the full tool set and never nudge.
	for i := 0; i < 4; i++ {
		if caps[i].nudges != 0 {
			t.Fatalf("turn %d must not inject a closing nudge, got %d", i, caps[i].nudges)
		}
		if set := toolNamesSet(caps[i].toolNames); !set["read_review_file"] || !set["submit_review_findings"] {
			t.Fatalf("turn %d tools = %v, want the full review tool set", i, caps[i].toolNames)
		}
	}
	// Turn 4 == maxTurns - reviewClosingRunway(maxTurns): strict submit_only.
	if got := caps[4].toolNames; len(got) != 1 || got[0] != "submit_review_findings" {
		t.Fatalf("turn 4 tools = %v, want [submit_review_findings]", got)
	}
	if caps[4].nudges != 1 {
		t.Fatalf("turn 4 closing nudges = %d, want exactly 1", caps[4].nudges)
	}

	// All three budgeted reads reached the host (3 < 6, budget not exhausted).
	if got := host.rangeCallCount(); got != 3 {
		t.Fatalf("host ReadFileRange calls = %d, want 3", got)
	}

	if rec.Status != TaskStatusCompleted {
		t.Fatalf("status = %q, want completed (%s)", rec.Status, rec.Error)
	}
	if !rec.SubmittedToLineage {
		t.Fatal("expected SubmittedToLineage=true")
	}
	if got := host.submitCount(); got != 1 {
		t.Fatalf("host Submit calls = %d, want 1", got)
	}
}

// TestExternalReviewSubmitOnlyPlainTextSafetyNet proves a prose-only reply in the
// submit_only phase is nudged exactly once instead of silently ending the task.
func TestExternalReviewSubmitOnlyPlainTextSafetyNet(t *testing.T) {
	repo := initTestGitRepo(t)
	host := &s12ReviewHost{}

	srv, captures := s12Server(t, []s12ChatTurn{
		{toolCalls: []map[string]any{ // turn 0: scope
			s12ToolCallJSON("c_scope", "read_review_scope", `{"cursor":0}`),
		}},
		{toolCalls: []map[string]any{ // turn 1: exhausts the 1-call budget
			s12ToolCallJSON("c_file_1", "read_review_file", `{"path":"src/a.go","startLine":1,"endLine":3}`),
		}},
		{content: "I reviewed the diff and it looks fine overall."}, // turn 2: prose in submit_only
		{toolCalls: []map[string]any{ // turn 3: complies with the nudge
			s12ToolCallJSON("c_submit", "submit_review_findings",
				`{"findings":[]}`),
		}},
	})

	runner := s12Runner(t, repo, srv.URL, host, 1)
	rec, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-readability",
		LineageID: "review-s12plain",
		Task:      "Read the frozen snapshot and submit findings.",
		MaxTurns:  6,
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-readability): %v", err)
	}

	caps := *captures
	if len(caps) != 4 {
		t.Fatalf("LLM calls = %d, want 4 (prose must be nudged, not accepted)", len(caps))
	}
	// Turn 2 already saw the submit-only nudge; the plain-text nudge appears after it.
	if got := caps[2].toolNames; len(got) != 1 || got[0] != "submit_review_findings" {
		t.Fatalf("turn 2 tools = %v, want [submit_review_findings]", got)
	}
	if last := caps[3].lastUserMsgs[0]; last != plainTextSubmitNudge {
		t.Fatalf("turn 3 last user message = %q, want the plain-text submit nudge", last)
	}

	var plainNudges, submitOnlyNudges int
	for _, m := range rec.Messages {
		if m.Role != "user" {
			continue
		}
		switch m.Content {
		case plainTextSubmitNudge:
			plainNudges++
		case submitOnlyNudgeContent:
			submitOnlyNudges++
		}
	}
	if plainNudges != 1 {
		t.Fatalf("plainTextSubmitNudge injections = %d, want exactly 1", plainNudges)
	}
	if submitOnlyNudges != 1 {
		t.Fatalf("submitOnlyNudgeContent injections = %d, want exactly 1", submitOnlyNudges)
	}

	if rec.Status != TaskStatusCompleted {
		t.Fatalf("status = %q, want completed (%s)", rec.Status, rec.Error)
	}
	if !rec.SubmittedToLineage {
		t.Fatal("expected SubmittedToLineage=true after the plain-text safety net")
	}
	if got := host.submitCount(); got != 1 {
		t.Fatalf("host Submit calls = %d, want 1", got)
	}
}

// TestReviewScopeTrackerHydratePreservesFileReadsAndBlockers covers the resume
// (StartContinue) budget replay, including a full end-to-end run that cannot
// exceed MaxReviewFileReads.
func TestReviewScopeTrackerHydratePreservesFileReadsAndBlockers(t *testing.T) {
	t.Run("hydrateFromMessages", func(t *testing.T) {
		tracker := &reviewScopeTracker{maxFileReads: 2}
		tracker.hydrateFromMessages([]Message{
			{Role: "assistant", Name: "read_review_file", Content: `{"path":"a.go"}`},          // wrong role -> ignored
			{Role: "tool", Name: "read_review_file", Content: `{"path":"a.go"}`},               // counted
			{Role: "tool", Name: "read_review_file", Content: `{"error":"range unavailable"}`}, // error payload -> ignored
			{Role: "tool", Name: "read_review_file", Content: `not json`},                      // invalid -> ignored
			{Role: "tool", Name: "read_review_file", Content: ``},                              // empty -> ignored
			{Role: "tool", Name: "read_review_file", Content: `{"path":"b.go","startLine":1}`}, // counted
			{Role: "tool", Name: "read_review_blockers", Content: `{"error":"no blockers host"}`},
			{Role: "tool", Name: "read_review_blockers", Content: `{"blockers":[]}`}, // blockersRead
		})
		if tracker.fileReadCount != 2 {
			t.Fatalf("fileReadCount = %d, want 2 (errors and non-tool messages ignored)", tracker.fileReadCount)
		}
		if !tracker.blockersRead {
			t.Fatal("blockersRead = false, want true after a successful read_review_blockers")
		}
		if !tracker.fileReadBudgetExhausted() {
			t.Fatalf("budget must be exhausted at %d/%d reads", tracker.fileReadCount, tracker.fileReadLimit())
		}
		if tracker.remainingFileReads() != 0 {
			t.Fatalf("remainingFileReads = %d, want 0", tracker.remainingFileReads())
		}

		// Only error payloads must never flip blockersRead.
		onlyErrors := &reviewScopeTracker{maxFileReads: 3}
		onlyErrors.hydrateFromMessages([]Message{
			{Role: "tool", Name: "read_review_file", Content: `{"error":"nope"}`},
			{Role: "tool", Name: "read_review_blockers", Content: `{"error":"nope"}`},
		})
		if onlyErrors.fileReadCount != 0 {
			t.Fatalf("fileReadCount = %d, want 0 for error-only payloads", onlyErrors.fileReadCount)
		}
		if onlyErrors.blockersRead {
			t.Fatal("blockersRead must stay false for error-only payloads")
		}
		if onlyErrors.remainingFileReads() != 3 {
			t.Fatalf("remainingFileReads = %d, want 3", onlyErrors.remainingFileReads())
		}

		// nil tracker is safe.
		var nilTracker *reviewScopeTracker
		nilTracker.hydrateFromMessages([]Message{{Role: "tool", Name: "read_review_file", Content: `{"path":"a.go"}`}})
	})

	t.Run("startContinueCannotExceedBudget", func(t *testing.T) {
		repo := initTestGitRepo(t)
		host := &s12ReviewHost{}

		srv, captures := s12Server(t, []s12ChatTurn{
			// Attempt 1 (MaxTurns=1): reads scope, then hits the turn limit.
			{toolCalls: []map[string]any{
				s12ToolCallJSON("c_scope", "read_review_scope", `{"cursor":0}`),
			}},
			// Attempt 2 turn 0: two reads allowed (2/2 budget on resume).
			{toolCalls: []map[string]any{
				s12ToolCallJSON("c_file_1", "read_review_file", `{"path":"src/a.go","startLine":1,"endLine":3}`),
				s12ToolCallJSON("c_file_2", "read_review_file", `{"path":"src/b.go","startLine":1,"endLine":3}`),
			}},
			// Attempt 2 turn 1: submit_only (hydrated budget exhausted).
			{toolCalls: []map[string]any{
				s12ToolCallJSON("c_submit", "submit_review_findings", `{"findings":[]}`),
			}},
		})

		runner := s12Runner(t, repo, srv.URL, host, 2)
		rec, err := runner.Run(context.Background(), RunRequest{
			Role:      "review-risk",
			LineageID: "review-s12hydrate",
			Task:      "Read the frozen snapshot, then submit findings.",
			MaxTurns:  1,
		})
		if err != nil {
			t.Fatalf("Runner.Run: %v", err)
		}
		if rec.Status != TaskStatusMaxTurns {
			t.Fatalf("first attempt status = %q, want %q (%s)", rec.Status, TaskStatusMaxTurns, rec.Error)
		}

		resumed, err := runner.Continue(context.Background(), ContinueRequest{
			TaskID:   rec.TaskID,
			Prompt:   "Submit your findings now.",
			MaxTurns: 3,
		})
		if err != nil {
			t.Fatalf("Runner.Continue: %v", err)
		}
		if resumed.Status != TaskStatusCompleted {
			t.Fatalf("resumed status = %q, want completed (%s)", resumed.Status, resumed.Error)
		}
		if !resumed.SubmittedToLineage {
			t.Fatal("resumed review must submit")
		}
		if got := host.rangeCallCount(); got != 2 {
			t.Fatalf("host ReadFileRange calls = %d, want 2 (MaxReviewFileReads)", got)
		}

		caps := *captures
		if len(caps) != 3 {
			t.Fatalf("LLM calls = %d, want 3", len(caps))
		}
		if got := caps[2].toolNames; len(got) != 1 || got[0] != "submit_review_findings" {
			t.Fatalf("post-exhaustion tools = %v, want [submit_review_findings]", got)
		}
	})
}

// TestReviewRefuterKeepsBlockersToolUntilRead proves the refuter is not locked
// into submit_only by the file-read budget while a blocker read is still owed.
func TestReviewRefuterKeepsBlockersToolUntilRead(t *testing.T) {
	const maxTurns = 6
	repo := initTestGitRepo(t)
	host := &s12ReviewHost{}

	srv, captures := s12Server(t, []s12ChatTurn{
		{toolCalls: []map[string]any{ // turn 0: scope
			s12ToolCallJSON("c_scope", "read_review_scope", `{"cursor":0}`),
		}},
		{toolCalls: []map[string]any{ // turn 1: exhausts read_review_file (1/1), no blockers read yet
			s12ToolCallJSON("c_file_1", "read_review_file", `{"path":"src/a.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 2: blockers still available, so it is read now
			s12ToolCallJSON("c_blockers", "read_review_blockers", `{}`),
		}},
		{toolCalls: []map[string]any{ // turn 3: strictly submit_only
			s12ToolCallJSON("c_submit", "submit_review_findings",
				`{"verdicts":[{"findingId":"SEV-1","verdict":"upheld","rationale":"confirmed in diff"}]}`),
		}},
	})

	runner := s12Runner(t, repo, srv.URL, host, 1)
	rec, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-refuter",
		LineageID: "review-s12refuter",
		Task:      "Read the frozen snapshot and blockers, then decide verdicts.",
		MaxTurns:  maxTurns,
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-refuter): %v", err)
	}

	caps := *captures
	if len(caps) != 4 {
		t.Fatalf("LLM calls = %d, want 4", len(caps))
	}

	// Turn 2: budget is exhausted (1/1) but blockers are still owed, and the
	// closing runway (6-2=4 > 2) has not been reached -> full tool set retained.
	if caps[2].nudges != 0 {
		t.Fatalf("turn 2 must not inject a closing nudge, got %d", caps[2].nudges)
	}
	turn2 := toolNamesSet(caps[2].toolNames)
	if !turn2["read_review_blockers"] {
		t.Fatalf("turn 2 tools = %v, must still expose read_review_blockers", caps[2].toolNames)
	}
	if !turn2["submit_review_findings"] {
		t.Fatalf("turn 2 tools = %v, must still expose submit_review_findings", caps[2].toolNames)
	}

	// Turn 3: blockers read -> submit_only with exactly one nudge.
	if got := caps[3].toolNames; len(got) != 1 || got[0] != "submit_review_findings" {
		t.Fatalf("turn 3 tools = %v, want [submit_review_findings]", got)
	}
	if caps[3].nudges != 1 {
		t.Fatalf("turn 3 closing nudges = %d, want exactly 1", caps[3].nudges)
	}

	if got := host.blockerCallCount(); got != 1 {
		t.Fatalf("host Blockers calls = %d, want 1", got)
	}
	if got := host.rangeCallCount(); got != 1 {
		t.Fatalf("host ReadFileRange calls = %d, want 1", got)
	}
	if rec.Status != TaskStatusCompleted {
		t.Fatalf("status = %q, want completed (%s)", rec.Status, rec.Error)
	}
	if !rec.SubmittedToLineage {
		t.Fatal("expected SubmittedToLineage=true")
	}
	if got := host.submitCount(); got != 1 {
		t.Fatalf("host Submit calls = %d, want 1", got)
	}
}

// ---------------------------------------------------------------------------
// S13 hardening tests (per-call temporary MaxReviewFileReads override + telemetry)
// ---------------------------------------------------------------------------

// TestRunRequestTemporaryMaxReviewFileReadsOverrideAndNoDefaultMutation proves a
// per-call RunRequest.MaxReviewFileReads override is advertised and enforced for
// that call only, that a zero override falls back to the runner default, and that
// oversized overrides clamp to MaxTemporaryReviewFileReads.
func TestRunRequestTemporaryMaxReviewFileReadsOverrideAndNoDefaultMutation(t *testing.T) {
	if MaxTemporaryReviewFileReads != 24 {
		t.Fatalf("MaxTemporaryReviewFileReads = %d, want 24", MaxTemporaryReviewFileReads)
	}
	if DefaultMaxReviewFileReads != 6 {
		t.Fatalf("DefaultMaxReviewFileReads = %d, want 6", DefaultMaxReviewFileReads)
	}

	repo := initTestGitRepo(t)
	host := &s12ReviewHost{}

	srv, _ := s12Server(t, []s12ChatTurn{
		// Run #1 (temporary override 4).
		{toolCalls: []map[string]any{ // turn 0: scope
			s12ToolCallJSON("c1_scope", "read_review_scope", `{"cursor":0}`),
		}},
		{toolCalls: []map[string]any{ // turn 1: 1/4 + 2/4
			s12ToolCallJSON("c1_file_1", "read_review_file", `{"path":"src/a.go","startLine":1,"endLine":3}`),
			s12ToolCallJSON("c1_file_2", "read_review_file", `{"path":"src/b.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 2: 3/4 + 4/4
			s12ToolCallJSON("c1_file_3", "read_review_file", `{"path":"src/c.go","startLine":1,"endLine":3}`),
			s12ToolCallJSON("c1_file_4", "read_review_file", `{"path":"src/d.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 3: submit_only (budget exhausted)
			s12ToolCallJSON("c1_submit", "submit_review_findings", `{"findings":[]}`),
		}},
		// Run #2 (override 0 -> runner default 2 must still apply).
		{toolCalls: []map[string]any{ // turn 0: scope
			s12ToolCallJSON("c2_scope", "read_review_scope", `{"cursor":0}`),
		}},
		{toolCalls: []map[string]any{ // turn 1: 1/2 + 2/2
			s12ToolCallJSON("c2_file_1", "read_review_file", `{"path":"src/e.go","startLine":1,"endLine":3}`),
			s12ToolCallJSON("c2_file_2", "read_review_file", `{"path":"src/f.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 2: submit_only
			s12ToolCallJSON("c2_submit", "submit_review_findings", `{"findings":[]}`),
		}},
	})

	runner := s12Runner(t, repo, srv.URL, host, 2)
	if runner.maxReviewFileReads != 2 {
		t.Fatalf("runner.maxReviewFileReads = %d, want 2", runner.maxReviewFileReads)
	}

	// Run #1: temporary override widens the budget to 4 for this call only.
	first, err := runner.Run(context.Background(), RunRequest{
		Role:               "review-risk",
		LineageID:          "review-s13run",
		Task:               "Read the frozen snapshot and submit findings.",
		MaxTurns:           6,
		MaxReviewFileReads: 4,
	})
	if err != nil {
		t.Fatalf("Runner.Run #1: %v", err)
	}
	if first.Status != TaskStatusCompleted {
		t.Fatalf("run #1 status = %q, want completed (%s)", first.Status, first.Error)
	}
	if !first.SubmittedToLineage {
		t.Fatal("run #1 must submit")
	}
	if len(first.Messages) == 0 || !strings.Contains(first.Messages[0].Content, "at most 4 read_review_file calls") {
		t.Fatalf("run #1 system prompt must advertise the temporary budget of 4: %q", first.Messages[0].Content)
	}
	if first.ReviewFileReadsUsed != 4 {
		t.Fatalf("run #1 ReviewFileReadsUsed = %d, want 4", first.ReviewFileReadsUsed)
	}
	if first.ReviewFileReadsLimit != 4 {
		t.Fatalf("run #1 ReviewFileReadsLimit = %d, want 4", first.ReviewFileReadsLimit)
	}
	if !first.ReviewFileReadBudgetHit {
		t.Fatal("run #1 ReviewFileReadBudgetHit = false, want true after 4/4 reads")
	}

	// Run #2: zero override must fall back to the runner default (2), proving the
	// temporary widening never mutated Runner.maxReviewFileReads.
	second, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-risk",
		LineageID: "review-s13run-default",
		Task:      "Read the frozen snapshot and submit findings.",
		MaxTurns:  6,
	})
	if err != nil {
		t.Fatalf("Runner.Run #2: %v", err)
	}
	if second.Status != TaskStatusCompleted {
		t.Fatalf("run #2 status = %q, want completed (%s)", second.Status, second.Error)
	}
	if second.TaskID == first.TaskID {
		t.Fatal("expected two distinct task records")
	}
	if len(second.Messages) == 0 || !strings.Contains(second.Messages[0].Content, "at most 2 read_review_file calls") {
		t.Fatalf("run #2 system prompt must advertise the runner default of 2: %q", second.Messages[0].Content)
	}
	if second.ReviewFileReadsUsed != 2 {
		t.Fatalf("run #2 ReviewFileReadsUsed = %d, want 2 (default cap must survive the override)", second.ReviewFileReadsUsed)
	}
	if second.ReviewFileReadsLimit != 2 {
		t.Fatalf("run #2 ReviewFileReadsLimit = %d, want 2", second.ReviewFileReadsLimit)
	}
	if !second.ReviewFileReadBudgetHit {
		t.Fatal("run #2 ReviewFileReadBudgetHit = false, want true after 2/2 reads")
	}

	// No permanent mutation of the runner default.
	if runner.maxReviewFileReads != 2 {
		t.Fatalf("runner.maxReviewFileReads = %d after runs, want 2 (zero permanent mutation)", runner.maxReviewFileReads)
	}

	// Host saw exactly the successful reads (4 + 2).
	if got := host.rangeCallCount(); got != 6 {
		t.Fatalf("host ReadFileRange calls = %d, want 6", got)
	}

	// resolveMaxReviewFileReads clamps to the shared safety ceiling.
	if got := runner.resolveMaxReviewFileReads(0); got != 2 {
		t.Fatalf("resolveMaxReviewFileReads(0) = %d, want 2", got)
	}
	if got := runner.resolveMaxReviewFileReads(-5); got != 2 {
		t.Fatalf("resolveMaxReviewFileReads(-5) = %d, want 2", got)
	}
	if got := runner.resolveMaxReviewFileReads(4); got != 4 {
		t.Fatalf("resolveMaxReviewFileReads(4) = %d, want 4", got)
	}
	if got := runner.resolveMaxReviewFileReads(99); got != MaxTemporaryReviewFileReads {
		t.Fatalf("resolveMaxReviewFileReads(99) = %d, want clamp to %d", got, MaxTemporaryReviewFileReads)
	}
	if runner.maxReviewFileReads != 2 {
		t.Fatalf("resolveMaxReviewFileReads mutated the runner default: %d", runner.maxReviewFileReads)
	}
	// The clamped value is also what the prompt would advertise.
	if clamped := runner.buildSystemPromptWithBudget("review-risk", nil, "review-x", runner.resolveMaxReviewFileReads(99)); !strings.Contains(clamped, "at most 24 read_review_file calls") {
		t.Fatalf("clamped budget must be advertised as 24: %q", clamped)
	}
}

// TestContinueRequestTemporaryMaxReviewFileReadsRaisesCapForResume proves a
// per-call ContinueRequest.MaxReviewFileReads override hydrates the persisted
// read count and raises the remaining budget for the resumed attempt.
func TestContinueRequestTemporaryMaxReviewFileReadsRaisesCapForResume(t *testing.T) {
	repo := initTestGitRepo(t)
	host := &s12ReviewHost{}

	srv, captures := s12Server(t, []s12ChatTurn{
		// Run #1 (default cap 2, MaxTurns 4): exhausts the budget then hits max_turns.
		{toolCalls: []map[string]any{ // turn 0: scope
			s12ToolCallJSON("c1_scope", "read_review_scope", `{"cursor":0}`),
		}},
		{toolCalls: []map[string]any{ // turn 1: 1/2
			s12ToolCallJSON("c1_file_1", "read_review_file", `{"path":"src/a.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 2: 2/2
			s12ToolCallJSON("c1_file_2", "read_review_file", `{"path":"src/b.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 3 (last): submit_only rejects the read -> max_turns
			s12ToolCallJSON("c1_file_3", "read_review_file", `{"path":"src/c.go","startLine":1,"endLine":3}`),
		}},
		// Continue (temporary cap 4, MaxTurns 6): 2 more reads then submit.
		{toolCalls: []map[string]any{ // resume turn 0: 3/4
			s12ToolCallJSON("c2_file_3", "read_review_file", `{"path":"src/c.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // resume turn 1: 4/4
			s12ToolCallJSON("c2_file_4", "read_review_file", `{"path":"src/d.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // resume turn 2: submit_only (exhausted)
			s12ToolCallJSON("c2_submit", "submit_review_findings", `{"findings":[]}`),
		}},
	})

	runner := s12Runner(t, repo, srv.URL, host, 2)

	first, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-risk",
		LineageID: "review-s13continue",
		Task:      "Read the frozen snapshot, then submit findings.",
		MaxTurns:  4,
	})
	if err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}
	if first.Status != TaskStatusMaxTurns {
		t.Fatalf("first attempt status = %q, want %q (%s)", first.Status, TaskStatusMaxTurns, first.Error)
	}
	if first.ReviewFileReadsUsed != 2 || first.ReviewFileReadsLimit != 2 || !first.ReviewFileReadBudgetHit {
		t.Fatalf("first attempt telemetry = (%d/%d, hit=%v), want (2/2, hit=true)",
			first.ReviewFileReadsUsed, first.ReviewFileReadsLimit, first.ReviewFileReadBudgetHit)
	}
	if got := host.rangeCallCount(); got != 2 {
		t.Fatalf("host ReadFileRange calls after run #1 = %d, want 2", got)
	}

	resumed, err := runner.Continue(context.Background(), ContinueRequest{
		TaskID:             first.TaskID,
		Prompt:             "Use the raised read budget to finish and submit.",
		MaxTurns:           6,
		MaxReviewFileReads: 4,
	})
	if err != nil {
		t.Fatalf("Runner.Continue: %v", err)
	}
	if resumed.Status != TaskStatusCompleted {
		t.Fatalf("resumed status = %q, want completed (%s)", resumed.Status, resumed.Error)
	}
	if !resumed.SubmittedToLineage {
		t.Fatal("resumed review must submit")
	}
	if resumed.ReviewFileReadsUsed != 4 {
		t.Fatalf("resumed ReviewFileReadsUsed = %d, want 4 (2 hydrated + 2 new)", resumed.ReviewFileReadsUsed)
	}
	if resumed.ReviewFileReadsLimit != 4 {
		t.Fatalf("resumed ReviewFileReadsLimit = %d, want 4 (temporary override)", resumed.ReviewFileReadsLimit)
	}
	if !resumed.ReviewFileReadBudgetHit {
		t.Fatal("resumed ReviewFileReadBudgetHit = false, want true after 4/4 reads")
	}
	// The resumed attempt only performed the 2 remaining reads (budget was hydrated).
	if got := host.rangeCallCount(); got != 4 {
		t.Fatalf("host ReadFileRange calls after resume = %d, want 4", got)
	}

	caps := *captures
	if len(caps) != 7 {
		t.Fatalf("LLM calls = %d, want 7", len(caps))
	}
	// The raised cap keeps the full tool set available on the first resume turn.
	if set := toolNamesSet(caps[4].toolNames); !set["read_review_file"] || !set["submit_review_findings"] {
		t.Fatalf("resume turn 0 tools = %v, must still expose read_review_file", caps[4].toolNames)
	}
	// Once the (raised) budget is exhausted the resume re-enters submit_only.
	if got := caps[6].toolNames; len(got) != 1 || got[0] != "submit_review_findings" {
		t.Fatalf("resume turn 2 tools = %v, want [submit_review_findings]", got)
	}

	// The temporary override never permanently mutated the runner default.
	if runner.maxReviewFileReads != 2 {
		t.Fatalf("runner.maxReviewFileReads = %d after continue, want 2", runner.maxReviewFileReads)
	}
}

// TestExternalReviewFileReadPlainTextSafetyNetBeforeSubmitOnly proves a review
// lens that reads the full scope plus at least one read_review_file (without
// exhausting budget or hitting the closing turn runway) and replies in prose
// gets nudged once with plainTextSubmitNudge and succeeds on the next turn.
func TestExternalReviewFileReadPlainTextSafetyNetBeforeSubmitOnly(t *testing.T) {
	repo := initTestGitRepo(t)
	host := &s12ReviewHost{}

	srv, captures := s12Server(t, []s12ChatTurn{
		{toolCalls: []map[string]any{ // turn 0: scope
			s12ToolCallJSON("c_scope", "read_review_scope", `{"cursor":0}`),
		}},
		{toolCalls: []map[string]any{ // turn 1: 1/6 reads (not exhausted, not in closing runway)
			s12ToolCallJSON("c_file_1", "read_review_file", `{"path":"src/a.go","startLine":1,"endLine":3}`),
		}},
		{content: "I reviewed the diff and src/a.go; no severe issues found."}, // turn 2: prose before submit_only
		{toolCalls: []map[string]any{ // turn 3: complies with plain-text nudge
			s12ToolCallJSON("c_submit", "submit_review_findings", `{"findings":[]}`),
		}},
	})

	runner := s12Runner(t, repo, srv.URL, host, 6)
	rec, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-readability",
		LineageID: "review-s13plain-prereq",
		Task:      "Read the frozen snapshot and submit findings.",
		MaxTurns:  6,
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-readability): %v", err)
	}

	caps := *captures
	if len(caps) != 4 {
		t.Fatalf("LLM calls = %d, want 4 (prose after file read must be nudged once)", len(caps))
	}
	// Turn 2 was NOT in submit_only: full tool set, no closing nudge.
	if set := toolNamesSet(caps[2].toolNames); !set["read_review_file"] || !set["submit_review_findings"] {
		t.Fatalf("turn 2 tools = %v, want full review tool set (not in submit_only)", caps[2].toolNames)
	}
	if caps[2].nudges != 0 {
		t.Fatalf("turn 2 closing nudges = %d, want 0", caps[2].nudges)
	}
	// Turn 3 received plainTextSubmitNudge.
	if len(caps[3].lastUserMsgs) == 0 || caps[3].lastUserMsgs[0] != plainTextSubmitNudge {
		t.Fatalf("turn 3 last user messages = %v, want plainTextSubmitNudge", caps[3].lastUserMsgs)
	}

	var plainNudges, submitOnlyNudges int
	for _, m := range rec.Messages {
		if m.Role != "user" {
			continue
		}
		switch m.Content {
		case plainTextSubmitNudge:
			plainNudges++
		case submitOnlyNudgeContent:
			submitOnlyNudges++
		}
	}
	if plainNudges != 1 {
		t.Fatalf("plainTextSubmitNudge injections = %d, want exactly 1", plainNudges)
	}
	if submitOnlyNudges != 0 {
		t.Fatalf("submitOnlyNudgeContent injections = %d, want 0 (never entered submit_only)", submitOnlyNudges)
	}
	if rec.Status != TaskStatusCompleted {
		t.Fatalf("status = %q, want completed (%s)", rec.Status, rec.Error)
	}
	if !rec.SubmittedToLineage {
		t.Fatal("expected SubmittedToLineage=true after plain-text safety net")
	}
	if got := host.submitCount(); got != 1 {
		t.Fatalf("host Submit calls = %d, want 1", got)
	}
}

// TestExternalReviewTurnRunwayReadRejectedWithSubmitOnlyErr proves that when
// submit_only is triggered by the closing turn runway with remaining file-read
// budget (e.g., 3/6 reads used), a stray read_review_file call is rejected with
// submitOnlyPhaseErr rather than claiming the file-read budget is exhausted.
func TestExternalReviewTurnRunwayReadRejectedWithSubmitOnlyErr(t *testing.T) {
	const maxTurns = 6
	repo := initTestGitRepo(t)
	host := &s12ReviewHost{}

	srv, captures := s12Server(t, []s12ChatTurn{
		{toolCalls: []map[string]any{ // turn 0: scope
			s12ToolCallJSON("c_scope", "read_review_scope", `{"cursor":0}`),
		}},
		{toolCalls: []map[string]any{ // turn 1: 1/6
			s12ToolCallJSON("c_file_1", "read_review_file", `{"path":"src/a.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 2: 2/6
			s12ToolCallJSON("c_file_2", "read_review_file", `{"path":"src/b.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 3: 3/6
			s12ToolCallJSON("c_file_3", "read_review_file", `{"path":"src/c.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 4: submit_only via turn runway (3/6 used); stray read
			s12ToolCallJSON("c_file_4", "read_review_file", `{"path":"src/d.go","startLine":1,"endLine":3}`),
		}},
		{toolCalls: []map[string]any{ // turn 5: submit
			s12ToolCallJSON("c_submit", "submit_review_findings", `{"findings":[]}`),
		}},
	})

	runner := s12Runner(t, repo, srv.URL, host, 6)
	rec, err := runner.Run(context.Background(), RunRequest{
		Role:      "review-reliability",
		LineageID: "review-s13runway-err",
		Task:      "Read the frozen snapshot and submit findings.",
		MaxTurns:  maxTurns,
	})
	if err != nil {
		t.Fatalf("Runner.Run(review-reliability): %v", err)
	}

	caps := *captures
	if len(caps) != 6 {
		t.Fatalf("LLM calls = %d, want 6", len(caps))
	}
	if got := caps[4].toolNames; len(got) != 1 || got[0] != "submit_review_findings" {
		t.Fatalf("turn 4 tools = %v, want [submit_review_findings]", got)
	}

	var rejectOutput string
	for _, m := range rec.Messages {
		if m.Role != "tool" || m.Name != "read_review_file" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(m.Content), &obj); err != nil {
			continue
		}
		if _, isErr := obj["error"]; isErr {
			rejectOutput = m.Content
		}
	}
	if rejectOutput == "" {
		t.Fatal("expected turn 4 read_review_file call to be rejected")
	}
	if !strings.Contains(rejectOutput, submitOnlyPhaseErr) {
		t.Fatalf("rejection = %s, want %q", rejectOutput, submitOnlyPhaseErr)
	}
	if strings.Contains(rejectOutput, "budget exhausted") {
		t.Fatalf("rejection = %s, must not claim budget exhausted when 3/6 reads used", rejectOutput)
	}

	if got := host.rangeCallCount(); got != 3 {
		t.Fatalf("host ReadFileRange calls = %d, want 3", got)
	}
	if rec.ReviewFileReadsUsed != 3 || rec.ReviewFileReadsLimit != 6 || rec.ReviewFileReadBudgetHit {
		t.Fatalf("telemetry = (%d/%d, hit=%v), want (3/6, hit=false)",
			rec.ReviewFileReadsUsed, rec.ReviewFileReadsLimit, rec.ReviewFileReadBudgetHit)
	}
	if rec.Status != TaskStatusCompleted || !rec.SubmittedToLineage {
		t.Fatalf("status=%q submitted=%v err=%q, want completed & submitted", rec.Status, rec.SubmittedToLineage, rec.Error)
	}
}

func TestTaskRecordEffortPersistence(t *testing.T) {
	t.Run("configured effort is persisted while running and after completion", func(t *testing.T) {
		repo := initTestGitRepo(t)
		gate := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-gate
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "resp-effort",
				"model": "gpt-4.1",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "done"},
					"finish_reason": "stop",
				}},
			})
		}))
		defer srv.Close()

		profiles := config.DefaultProfilesConfig()
		profiles.ActiveProfile = "deepseek-hybrid"
		oai := profiles.Providers["openai-compatible"]
		oai.BaseURL = srv.URL + "/v1"
		profiles.Providers["openai-compatible"] = oai
		prof := profiles.Profiles["deepseek-hybrid"]
		prof.Roles["verify"] = config.RoleRoute{
			Runtime:  config.RuntimeExternalMCP,
			Provider: "openai-compatible",
			Model:    "gpt-4.1",
			Effort:   "xhigh",
		}
		profiles.Profiles["deepseek-hybrid"] = prof
		if err := config.SaveProfiles(repo, profiles); err != nil {
			t.Fatalf("SaveProfiles: %v", err)
		}

		runner := NewRunner(RunnerConfig{
			RepoRoot: repo,
			LookupEnv: func(k string) (string, bool) {
				if k == "OPENAI_API_KEY" {
					return "sk-effort-test", true
				}
				return "", false
			},
		})

		started, done, err := runner.StartRun(context.Background(), RunRequest{
			Role: "verify",
			Task: "check effort persistence",
		})
		if err != nil {
			close(gate)
			t.Fatalf("StartRun: %v", err)
		}

		if started.Effort != "xhigh" {
			close(gate)
			<-done
			t.Fatalf("StartRun returned Effort=%q, want xhigh", started.Effort)
		}
		if started.Provider != "openai-compatible" || started.Model != "gpt-4.1" {
			close(gate)
			<-done
			t.Fatalf("StartRun returned provider/model=(%q,%q), want (openai-compatible,gpt-4.1)", started.Provider, started.Model)
		}

		liveRec, err := runner.Status(started.TaskID)
		if err != nil {
			close(gate)
			<-done
			t.Fatalf("Status while running: %v", err)
		}
		if liveRec.Status != TaskStatusRunning || liveRec.Effort != "xhigh" {
			close(gate)
			<-done
			t.Fatalf("live Status = (%q, effort=%q), want (running, xhigh)", liveRec.Status, liveRec.Effort)
		}

		close(gate)
		<-done

		completed, err := runner.Status(started.TaskID)
		if err != nil {
			t.Fatalf("Status after completion: %v", err)
		}
		if completed.Status != TaskStatusCompleted || completed.Effort != "xhigh" {
			t.Fatalf("completed Status = (%q, effort=%q), want (completed, xhigh)", completed.Status, completed.Effort)
		}

		raw, err := os.ReadFile(runner.taskFilePath(started.TaskID))
		if err != nil {
			t.Fatalf("ReadFile task json: %v", err)
		}
		var disk map[string]any
		if err := json.Unmarshal(raw, &disk); err != nil {
			t.Fatalf("Unmarshal task json: %v", err)
		}
		if disk["effort"] != "xhigh" {
			t.Fatalf("disk JSON effort = %v, want xhigh", disk["effort"])
		}
	})

	t.Run("empty effort omits effort field in JSON", func(t *testing.T) {
		repo := initTestGitRepo(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "resp-no-effort",
				"model": "gpt-4.1",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "done"},
					"finish_reason": "stop",
				}},
			})
		}))
		defer srv.Close()

		profiles := config.DefaultProfilesConfig()
		profiles.ActiveProfile = "deepseek-hybrid"
		oai := profiles.Providers["openai-compatible"]
		oai.BaseURL = srv.URL + "/v1"
		profiles.Providers["openai-compatible"] = oai
		prof := profiles.Profiles["deepseek-hybrid"]
		prof.Roles["verify"] = config.RoleRoute{
			Runtime:  config.RuntimeExternalMCP,
			Provider: "openai-compatible",
			Model:    "gpt-4.1",
		}
		profiles.Profiles["deepseek-hybrid"] = prof
		if err := config.SaveProfiles(repo, profiles); err != nil {
			t.Fatalf("SaveProfiles: %v", err)
		}

		runner := NewRunner(RunnerConfig{
			RepoRoot: repo,
			LookupEnv: func(k string) (string, bool) {
				if k == "OPENAI_API_KEY" {
					return "sk-no-effort-test", true
				}
				return "", false
			},
		})

		rec, err := runner.Run(context.Background(), RunRequest{
			Role: "verify",
			Task: "check empty effort omission",
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if rec.Effort != "" {
			t.Fatalf("rec.Effort = %q, want empty", rec.Effort)
		}

		raw, err := os.ReadFile(runner.taskFilePath(rec.TaskID))
		if err != nil {
			t.Fatalf("ReadFile task json: %v", err)
		}
		var disk map[string]any
		if err := json.Unmarshal(raw, &disk); err != nil {
			t.Fatalf("Unmarshal task json: %v", err)
		}
		if _, exists := disk["effort"]; exists {
			t.Fatalf("disk JSON unexpectedly contains effort=%v", disk["effort"])
		}
	})

	t.Run("fallback to secondary candidate updates provider model compatibility and clears effort", func(t *testing.T) {
		repo := initTestGitRepo(t)
		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
		}))
		defer primarySrv.Close()

		secEntered := make(chan struct{})
		secGate := make(chan struct{})
		secondarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(secEntered)
			<-secGate
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "sec-resp",
				"model": "deepseek-v4-pro",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "secondary ok", "reasoning_content": "done"},
					"finish_reason": "stop",
				}},
			})
		}))
		defer secondarySrv.Close()

		profiles := config.DefaultProfilesConfig()
		profiles.ActiveProfile = "deepseek-hybrid"
		oai := profiles.Providers["openai-compatible"]
		oai.BaseURL = primarySrv.URL + "/v1"
		profiles.Providers["openai-compatible"] = oai
		ds := profiles.Providers["deepseek"]
		ds.BaseURL = secondarySrv.URL + "/v1"
		profiles.Providers["deepseek"] = ds

		prof := profiles.Profiles["deepseek-hybrid"]
		prof.Roles["verify"] = config.RoleRoute{
			Runtime:  config.RuntimeExternalMCP,
			Provider: "openai-compatible",
			Model:    "gpt-4.1",
			Effort:   "xhigh",
			Fallback: []config.RoleTarget{
				{Runtime: config.RuntimeExternalMCP, Provider: "deepseek", Model: "deepseek-v4-pro"},
			},
		}
		profiles.Profiles["deepseek-hybrid"] = prof
		if err := config.SaveProfiles(repo, profiles); err != nil {
			t.Fatalf("SaveProfiles: %v", err)
		}

		runner := NewRunner(RunnerConfig{
			RepoRoot: repo,
			LookupEnv: func(k string) (string, bool) {
				if k == "OPENAI_API_KEY" || k == "DEEPSEEK_API_KEY" {
					return "sk-fallback-test", true
				}
				return "", false
			},
		})

		started, done, err := runner.StartRun(context.Background(), RunRequest{
			Role: "verify",
			Task: "check effort cleared on fallback",
		})
		if err != nil {
			close(secGate)
			t.Fatalf("StartRun: %v", err)
		}

		select {
		case <-secEntered:
		case <-time.After(5 * time.Second):
			close(secGate)
			<-done
			t.Fatal("timed out waiting for secondary candidate turn 0")
		}

		// Persisted BEFORE turn 0 response of secondary candidate completes.
		liveSec, err := runner.Status(started.TaskID)
		if err != nil {
			close(secGate)
			<-done
			t.Fatalf("Status during secondary turn 0: %v", err)
		}
		if liveSec.Provider != "deepseek" || liveSec.Model != "deepseek-v4-pro" ||
			liveSec.Compatibility != config.CompatibilityDeepSeekThinking || liveSec.Effort != "" {
			close(secGate)
			<-done
			t.Fatalf("live secondary Status = (provider=%q model=%q compat=%q effort=%q), want (deepseek, deepseek-v4-pro, %q, empty)",
				liveSec.Provider, liveSec.Model, liveSec.Compatibility, liveSec.Effort, config.CompatibilityDeepSeekThinking)
		}

		close(secGate)
		<-done

		finalRec, err := runner.Status(started.TaskID)
		if err != nil {
			t.Fatalf("Status after completion: %v", err)
		}
		if finalRec.Status != TaskStatusCompleted ||
			finalRec.Provider != "deepseek" ||
			finalRec.Model != "deepseek-v4-pro" ||
			finalRec.Compatibility != config.CompatibilityDeepSeekThinking ||
			finalRec.Effort != "" {
			t.Fatalf("finalRec = %+v, want completed with deepseek/deepseek-v4-pro/%s and empty effort",
				finalRec, config.CompatibilityDeepSeekThinking)
		}

		raw, err := os.ReadFile(runner.taskFilePath(started.TaskID))
		if err != nil {
			t.Fatalf("ReadFile task json: %v", err)
		}
		var disk map[string]any
		if err := json.Unmarshal(raw, &disk); err != nil {
			t.Fatalf("Unmarshal task json: %v", err)
		}
		if _, exists := disk["effort"]; exists {
			t.Fatalf("disk JSON unexpectedly contains stale effort=%v after fallback", disk["effort"])
		}
	})

	t.Run("all external candidates exhausted clears provider model compatibility and effort", func(t *testing.T) {
		failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
		}))
		defer failSrv.Close()

		for _, tc := range []struct {
			name       string
			fallback   []config.RoleTarget
			wantStatus string
		}{
			{
				name: "fallback_to_native",
				fallback: []config.RoleTarget{
					{Runtime: config.RuntimeAgyNative, Model: "pro"},
				},
				wantStatus: TaskStatusFallbackNative,
			},
			{
				name:       "failed",
				fallback:   nil,
				wantStatus: TaskStatusFailed,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo := initTestGitRepo(t)
				profiles := config.DefaultProfilesConfig()
				profiles.ActiveProfile = "deepseek-hybrid"
				oai := profiles.Providers["openai-compatible"]
				oai.BaseURL = failSrv.URL + "/v1"
				profiles.Providers["openai-compatible"] = oai

				prof := profiles.Profiles["deepseek-hybrid"]
				prof.Roles["verify"] = config.RoleRoute{
					Runtime:  config.RuntimeExternalMCP,
					Provider: "openai-compatible",
					Model:    "gpt-4.1",
					Effort:   "xhigh",
					Fallback: tc.fallback,
				}
				profiles.Profiles["deepseek-hybrid"] = prof
				if err := config.SaveProfiles(repo, profiles); err != nil {
					t.Fatalf("SaveProfiles: %v", err)
				}

				runner := NewRunner(RunnerConfig{
					RepoRoot: repo,
					LookupEnv: func(k string) (string, bool) {
						if k == "OPENAI_API_KEY" {
							return "sk-exhaust-test", true
						}
						return "", false
					},
				})

				rec, err := runner.Run(context.Background(), RunRequest{
					Role: "verify",
					Task: "exhaust all candidates",
				})
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
				if rec.Status != tc.wantStatus {
					t.Fatalf("rec.Status = %q, want %q (err=%q)", rec.Status, tc.wantStatus, rec.Error)
				}
				if rec.Provider != "" || rec.Model != "" || rec.Compatibility != "" || rec.Effort != "" {
					t.Fatalf("exhausted rec still has stale fields: provider=%q model=%q compat=%q effort=%q",
						rec.Provider, rec.Model, rec.Compatibility, rec.Effort)
				}

				persisted, err := runner.Status(rec.TaskID)
				if err != nil {
					t.Fatalf("Status: %v", err)
				}
				if persisted.Provider != "" || persisted.Model != "" || persisted.Compatibility != "" || persisted.Effort != "" {
					t.Fatalf("persisted task still has stale fields: provider=%q model=%q compat=%q effort=%q",
						persisted.Provider, persisted.Model, persisted.Compatibility, persisted.Effort)
				}

				raw, err := os.ReadFile(runner.taskFilePath(rec.TaskID))
				if err != nil {
					t.Fatalf("ReadFile task json: %v", err)
				}
				var disk map[string]any
				if err := json.Unmarshal(raw, &disk); err != nil {
					t.Fatalf("Unmarshal task json: %v", err)
				}
				for _, k := range []string{"provider", "model", "compatibility", "effort"} {
					if _, exists := disk[k]; exists {
						t.Fatalf("disk JSON unexpectedly contains %q=%v when candidates exhausted", k, disk[k])
					}
				}
			})
		}
	})
}

