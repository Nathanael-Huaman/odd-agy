package sidebar

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const spikeUsageJSON = `{"conversation_id":"","status":"SUCCESS","response":"Gemini Models\tWeekly Limit Remaining\t98%\t2026-12-08T06:04:43Z\n","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"description":"Quota usage","groups":[{"name":"Gemini Models","description":"Models within this group: gemini-3-pro","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","description":"Weekly quota","window":"weekly","remaining_fraction":0.9848646521568298,"reset_time":"2026-12-08T06:04:43Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","description":"5h quota","window":"5h","remaining_fraction":0.9405781626701355,"reset_time":"2026-12-01T18:41:31Z"}]},{"name":"Claude and GPT models","description":"Third party models","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`

const spikeCreditsZeroJSON = `{"conversation_id":"","status":"SUCCESS","response":"Remaining credits\t0\nUpgrade\thttps://antigravity.google/g1-upgrade\n","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"credits","data":{"remaining_credits":0,"upgrade_uri":"https://antigravity.google/g1-upgrade"}}}`

func TestFetchAgyUsage_RealSpikePayloadsAndSequentialExecution(t *testing.T) {
	fixedNow := time.Date(2026, 12, 1, 16, 0, 0, 0, time.FixedZone("EST", -5*3600))
	lookPath := func(name string) (string, error) {
		if name != "agy" {
			t.Fatalf("lookPath called with %q, want agy", name)
		}
		return "/usr/local/bin/agy", nil
	}

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var callOrder []string
	var usageCalls, creditsCalls atomic.Int32

	runCmd := func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
		if bin != "/usr/local/bin/agy" {
			t.Fatalf("runner bin = %q, want /usr/local/bin/agy", bin)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("expected bounded context deadline passed to runner")
		}
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		// Small sleep to catch any accidental concurrency.
		time.Sleep(15 * time.Millisecond)

		argJoined := strings.Join(args, " ")
		switch argJoined {
		case "-p /usage --output-format json":
			usageCalls.Add(1)
			callOrder = append(callOrder, "/usage")
			return []byte(spikeUsageJSON), nil, nil
		case "-p /credits --output-format json":
			creditsCalls.Add(1)
			callOrder = append(callOrder, "/credits")
			return []byte(spikeCreditsZeroJSON), nil, nil
		default:
			t.Fatalf("unexpected agy args: %q", argJoined)
			return nil, nil, nil
		}
	}

	sec := fetchAgyUsageWithRunner(context.Background(), lookPath, runCmd, func() time.Time { return fixedNow })

	if maxInFlight.Load() != 1 {
		t.Fatalf("max in-flight commands = %d, want strictly sequential 1", maxInFlight.Load())
	}
	if strings.Join(callOrder, ",") != "/usage,/credits" {
		t.Fatalf("callOrder = %v, want [/usage /credits]", callOrder)
	}
	if usageCalls.Load() != 1 || creditsCalls.Load() != 1 {
		t.Fatalf("call counts = (usage:%d, credits:%d), want (1, 1)", usageCalls.Load(), creditsCalls.Load())
	}
	if !sec.Available || sec.Loading || sec.Error != "" {
		t.Fatalf("unexpected section header state: %+v", sec)
	}
	if !sec.FetchedAt.Equal(fixedNow.UTC()) {
		t.Fatalf("FetchedAt = %v, want %v", sec.FetchedAt, fixedNow.UTC())
	}
	if !sec.CreditsAvailable || sec.RemainingCredits != 0 {
		t.Fatalf("credits = (avail:%v, rem:%v), want (true, 0)", sec.CreditsAvailable, sec.RemainingCredits)
	}
	if len(sec.Groups) != 2 {
		t.Fatalf("len(Groups) = %d, want 2", len(sec.Groups))
	}

	g0 := sec.Groups[0]
	if g0.Name != "Gemini Models" || len(g0.Buckets) != 2 {
		t.Fatalf("Groups[0] = %+v", g0)
	}
	if g0.Buckets[0].ID != "gemini-weekly" || g0.Buckets[0].Window != "weekly" {
		t.Fatalf("Buckets[0] metadata = %+v", g0.Buckets[0])
	}
	if g0.Buckets[0].RemainingFraction == nil || math.Abs(*g0.Buckets[0].RemainingFraction-0.9848646521568298) > 1e-12 {
		t.Fatalf("Buckets[0].RemainingFraction = %v", g0.Buckets[0].RemainingFraction)
	}
	wantReset0 := time.Date(2026, 12, 8, 6, 4, 43, 0, time.UTC)
	if !g0.Buckets[0].ResetTime.Equal(wantReset0) {
		t.Fatalf("Buckets[0].ResetTime = %v, want %v", g0.Buckets[0].ResetTime, wantReset0)
	}

	g1 := sec.Groups[1]
	if g1.Name != "Claude and GPT models" || len(g1.Buckets) != 2 {
		t.Fatalf("Groups[1] = %+v", g1)
	}
	for i, b := range g1.Buckets {
		if b.RemainingFraction == nil || *b.RemainingFraction != 1.0 {
			t.Fatalf("Groups[1].Buckets[%d].RemainingFraction = %v, want 1.0", i, b.RemainingFraction)
		}
		if !b.ResetTime.IsZero() {
			t.Fatalf("Groups[1].Buckets[%d].ResetTime = %v, want zero time for 1970 epoch", i, b.ResetTime)
		}
	}
}

func TestFetchAgyUsage_CreditsVariants(t *testing.T) {
	okLook := func(string) (string, error) { return "/bin/agy", nil }
	nowFn := func() time.Time { return time.Unix(1700000000, 0).UTC() }

	t.Run("positive_credits", func(t *testing.T) {
		sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			if args[1] == "/usage" {
				return []byte(spikeUsageJSON), nil, nil
			}
			return []byte(`{"status":"SUCCESS","command":{"name":"credits","data":{"remaining_credits":125.75}}}`), nil, nil
		}, nowFn)
		if !sec.Available || !sec.CreditsAvailable || sec.RemainingCredits != 125.75 {
			t.Fatalf("got %+v, want Available=true CreditsAvailable=true RemainingCredits=125.75", sec)
		}
	})

	t.Run("negative_credits_clamped_to_zero", func(t *testing.T) {
		sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			if args[1] == "/usage" {
				return []byte(spikeUsageJSON), nil, nil
			}
			return []byte(`{"status":"SUCCESS","command":{"name":"credits","data":{"remaining_credits":-10}}}`), nil, nil
		}, nowFn)
		if !sec.CreditsAvailable || sec.RemainingCredits != 0 {
			t.Fatalf("got (avail:%v, rem:%v), want (true, 0)", sec.CreditsAvailable, sec.RemainingCredits)
		}
	})

	t.Run("missing_remaining_credits_field", func(t *testing.T) {
		sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			if args[1] == "/usage" {
				return []byte(spikeUsageJSON), nil, nil
			}
			return []byte(`{"status":"SUCCESS","command":{"name":"credits","data":{}}}`), nil, nil
		}, nowFn)
		if !sec.Available || sec.CreditsAvailable {
			t.Fatalf("got (avail:%v, creditsAvail:%v), want (true, false)", sec.Available, sec.CreditsAvailable)
		}
	})

	t.Run("usage_ok_credits_failure_degrades_gracefully", func(t *testing.T) {
		sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			if args[1] == "/usage" {
				return []byte(spikeUsageJSON), nil, nil
			}
			return []byte(`not json`), []byte("credits unsupported"), errors.New("exit status 1")
		}, nowFn)
		if !sec.Available || sec.Error != "" || sec.CreditsAvailable || len(sec.Groups) != 2 {
			t.Fatalf("expected graceful degradation with usage groups intact, got %+v", sec)
		}
	})
}

func TestFetchAgyUsage_BucketsSanitizationAndNormalization(t *testing.T) {
	okLook := func(string) (string, error) { return "/bin/agy", nil }
	nowFn := func() time.Time { return time.Unix(1700000000, 0).UTC() }

	payload := `{
		"status": "success",
		"command": {
			"name": "usage",
			"data": {
				"groups": [
					{
						"name": "\u001b[31mEvil\u001b[0m Group\t\n",
						"description": "Desc\u0007 text",
						"buckets": [
							{
								"id": "\u001b[32mb1\u001b[0m",
								"name": "Under Zero",
								"window": "5h\u001b[0m",
								"remaining_fraction": -0.2,
								"reset_time": "2026-12-08T06:04:43.123456Z",
								"disabled": true
							},
							{
								"id": "b2",
								"name": "Over One",
								"window": "weekly",
								"remaining_fraction": 1.5,
								"reset_time": "not-a-timestamp"
							},
							{
								"id": "b3",
								"name": "Missing Fraction",
								"window": "daily",
								"remaining_fraction": null,
								"reset_time": "1969-12-31T23:59:59Z"
							}
						]
					}
				]
			}
		}
	}`

	sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
		if args[1] == "/usage" {
			return []byte(payload), nil, nil
		}
		return []byte(spikeCreditsZeroJSON), nil, nil
	}, nowFn)

	if !sec.Available || sec.Error != "" || len(sec.Groups) != 1 {
		t.Fatalf("unexpected section: %+v", sec)
	}
	g := sec.Groups[0]
	if g.Name != "Evil Group" || g.Description != "Desc text" {
		t.Fatalf("unsanitized group: %+v", g)
	}
	if len(g.Buckets) != 3 {
		t.Fatalf("len(Buckets) = %d, want 3", len(g.Buckets))
	}

	b0 := g.Buckets[0]
	if b0.ID != "b1" || b0.Window != "5h" || !b0.Disabled {
		t.Fatalf("b0 = %+v", b0)
	}
	if b0.RemainingFraction == nil || *b0.RemainingFraction != 0.0 {
		t.Fatalf("b0.RemainingFraction = %v, want 0.0", b0.RemainingFraction)
	}
	if !b0.ResetTime.Equal(time.Date(2026, 12, 8, 6, 4, 43, 123456000, time.UTC)) {
		t.Fatalf("b0.ResetTime = %v", b0.ResetTime)
	}

	b1 := g.Buckets[1]
	if b1.RemainingFraction == nil || *b1.RemainingFraction != 1.0 || !b1.ResetTime.IsZero() {
		t.Fatalf("b1 = %+v", b1)
	}

	b2 := g.Buckets[2]
	if b2.RemainingFraction != nil || !b2.ResetTime.IsZero() {
		t.Fatalf("b2 = %+v", b2)
	}

	// Verify NaN and Inf normalization helper.
	nan := math.NaN()
	posInf := math.Inf(1)
	negInf := math.Inf(-1)
	if got := normalizeRemainingFraction(&nan); got != nil {
		t.Fatalf("NaN normalized = %v, want nil", *got)
	}
	if got := normalizeRemainingFraction(&posInf); got != nil {
		t.Fatalf("+Inf normalized = %v, want nil", *got)
	}
	if got := normalizeRemainingFraction(&negInf); got != nil {
		t.Fatalf("-Inf normalized = %v, want nil", *got)
	}
}

func TestFetchAgyUsage_ErrorMappingAndSafety(t *testing.T) {
	nowFn := func() time.Time { return time.Unix(1700000000, 0).UTC() }
	okLook := func(string) (string, error) { return "/bin/agy", nil }

	t.Run("missing_agy_binary", func(t *testing.T) {
		called := false
		sec := fetchAgyUsageWithRunner(
			context.Background(),
			func(string) (string, error) { return "", exec.ErrNotFound },
			func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
				called = true
				return nil, nil, nil
			},
			nowFn,
		)
		if called {
			t.Fatal("runner must not be called when agy binary is missing")
		}
		if sec.Available || sec.Error != "agy CLI not found" {
			t.Fatalf("got %+v, want Error='agy CLI not found'", sec)
		}
	})

	t.Run("timeout_error", func(t *testing.T) {
		sec := fetchAgyUsageWithRunner(
			context.Background(),
			okLook,
			func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
				return nil, nil, context.DeadlineExceeded
			},
			nowFn,
		)
		if sec.Available || sec.Error != "usage refresh timed out" {
			t.Fatalf("got %+v, want Error='usage refresh timed out'", sec)
		}
	})

	t.Run("api_key_mode_error", func(t *testing.T) {
		cases := []struct {
			name   string
			stdout string
			stderr string
			err    error
		}{
			{
				name:   "stderr_gemini_api_key",
				stderr: "Cannot check quota when GEMINI_API_KEY is set",
				err:    errors.New("exit status 1"),
			},
			{
				name:   "json_response_no_account_quota",
				stdout: `{"status":"ERROR","response":"Authenticated with API key; no account quota available."}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
					if args[1] == "/usage" {
						return []byte(tc.stdout), []byte(tc.stderr), tc.err
					}
					return nil, nil, tc.err
				}, nowFn)
				if sec.Available || sec.Error != "API key mode (no account quota)" {
					t.Fatalf("got %+v, want Error='API key mode (no account quota)'", sec)
				}
			})
		}
	})

	t.Run("non_success_status_sanitized_redacted_and_bounded", func(t *testing.T) {
		longMsg := "\x1b[31mError for user@example.com:\x1b[0m\n" + strings.Repeat("quota backend failure ", 10)
		sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			if args[1] == "/usage" {
				return []byte(`{"status":"ERROR","response":` + `"` + strings.ReplaceAll(strings.ReplaceAll(longMsg, "\x1b", "\\u001b"), "\n", "\\n") + `"}`), nil, nil
			}
			return []byte(spikeCreditsZeroJSON), nil, nil
		}, nowFn)
		if sec.Available {
			t.Fatalf("expected Available=false on ERROR status, got %+v", sec)
		}
		if sec.Error == "" {
			t.Fatal("expected non-empty Error")
		}
		if strings.Contains(sec.Error, "user@example.com") {
			t.Fatalf("Error leaked email: %q", sec.Error)
		}
		if strings.ContainsRune(sec.Error, '\x1b') || strings.ContainsRune(sec.Error, '\n') {
			t.Fatalf("Error contains control/newline chars: %q", sec.Error)
		}
		if len([]rune(sec.Error)) > 120 {
			t.Fatalf("Error exceeded 120 chars (%d): %q", len([]rune(sec.Error)), sec.Error)
		}
	})

	t.Run("malformed_json_error", func(t *testing.T) {
		sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			if args[1] == "/usage" {
				return []byte(`{"status":"SUCCESS","command":`), nil, nil
			}
			return []byte(spikeCreditsZeroJSON), nil, nil
		}, nowFn)
		if sec.Available || sec.Error == "" {
			t.Fatalf("expected Available=false and error on malformed JSON, got %+v", sec)
		}
	})
}

func TestLimitedBufferTruncationAndBoundedRunner(t *testing.T) {
	t.Run("cappedBuffer_caps_bytes", func(t *testing.T) {
		cb := &cappedBuffer{limit: 16}
		n, err := cb.Write([]byte("0123456789"))
		if err != nil || n != 10 {
			t.Fatalf("first Write = (%d, %v)", n, err)
		}
		n, err = cb.Write([]byte("ABCDEFGHIJ"))
		if err != nil || n != 10 {
			t.Fatalf("second Write = (%d, %v)", n, err)
		}
		if got := string(cb.buf.Bytes()); got != "0123456789ABCDEF" {
			t.Fatalf("buf.Bytes() = %q, want %q", got, "0123456789ABCDEF")
		}
	})

	t.Run("default_runner_caps_output_and_enforces_timeout", func(t *testing.T) {
		binDir := t.TempDir()
		fakeAgy := binDir + "/agy"
		// Script writes >1 MiB if called with /usage to verify truncation without OOM.
		script := "#!/bin/sh\nif [ \"$2\" = \"/usage\" ]; then\n  head -c 1200000 /dev/zero | tr '\\0' 'x'\n  exit 0\nfi\nprintf '%s' '{\"status\":\"SUCCESS\",\"command\":{\"name\":\"credits\",\"data\":{\"remaining_credits\":5}}}'\n"
		if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

		stdout, stderr, err := runBoundedAgyCommand(context.Background(), fakeAgy, "-p", "/usage", "--output-format", "json")
		if err != nil {
			t.Fatalf("runBoundedAgyCommand err = %v (stderr=%q)", err, string(stderr))
		}
		if len(stdout) != maxUsageOutputBytes {
			t.Fatalf("len(stdout) = %d, want capped %d", len(stdout), maxUsageOutputBytes)
		}

		// Timeout test.
		slowAgy := binDir + "/slow-agy"
		if err := os.WriteFile(slowAgy, []byte("#!/bin/sh\nsleep 2\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		_, _, err = runBoundedAgyCommand(ctx, slowAgy, "-p", "/usage", "--output-format", "json")
		if err == nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("expected timeout error, got err=%v ctx.Err=%v", err, ctx.Err())
		}
	})

	t.Run("parent_context_earlier_deadline_is_preserved", func(t *testing.T) {
		parentCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		parentDeadline, _ := parentCtx.Deadline()

		var observedDeadline time.Time
		_ = fetchAgyUsageWithRunner(
			parentCtx,
			func(string) (string, error) { return "/bin/agy", nil },
			func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
				if args[1] == "/usage" {
					observedDeadline, _ = ctx.Deadline()
				}
				return []byte(spikeUsageJSON), nil, nil
			},
			time.Now,
		)
		if observedDeadline.IsZero() || observedDeadline.After(parentDeadline) {
			t.Fatalf("expected deadline <= parent (%v), got %v", parentDeadline, observedDeadline)
		}
	})

	t.Run("usage_section_json_serialization", func(t *testing.T) {
		frac := 0.5
		sec := UsageSection{
			Available:        true,
			CreditsAvailable: true,
			RemainingCredits: 12.5,
			FetchedAt:        time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC),
			Groups: []UsageGroup{
				{
					Name: "Gemini",
					Buckets: []UsageBucket{
						{ID: "g-5h", Name: "5h", Window: "5h", RemainingFraction: &frac},
					},
				},
			},
		}
		b, err := json.Marshal(sec)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if strings.Contains(s, "resetTime") {
			t.Fatalf("expected zero ResetTime omitted via omitzero, got %s", s)
		}
		if !strings.Contains(s, `"remainingCredits":12.5`) || !strings.Contains(s, `"creditsAvailable":true`) {
			t.Fatalf("unexpected JSON output: %s", s)
		}
	})
}

func TestSanitizeUsageErrorText_ExpandedRedaction(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		want     string
		notShown []string
	}{
		{
			name:     "google_oauth_access_token",
			input:    "oauth failed token ya29.a0AfH6SMC_secret_value-123 expired",
			want:     "oauth failed token [redacted] expired",
			notShown: []string{"ya29.", "AfH6SMC_secret_value"},
		},
		{
			name:     "google_oauth_refresh_token",
			input:    "invalid refresh 1//04xYz_SecretRefresh-999 revoked",
			want:     "invalid refresh [redacted] revoked",
			notShown: []string{"1//", "04xYz_SecretRefresh"},
		},
		{
			name:     "http_bearer_token",
			input:    "Authorization: Bearer eyJhbGciOi.payload_123.sig+abc== denied",
			want:     "Authorization: Bearer [redacted] denied",
			notShown: []string{"eyJhbGciOi", "payload_123", "sig+abc"},
		},
		{
			name:     "url_userinfo_and_token_query_param",
			input:    "GET http://user:pass@localhost:8080/v1?token=abc123&ok=1 failed",
			want:     "GET http://[redacted]@localhost:8080/v1?token=[redacted]&ok=1 failed",
			notShown: []string{"user:pass", "abc123"},
		},
		{
			name:     "url_api_key_query_param",
			input:    "GET https://api.example.com/quota?foo=1&api_key=superSecretKey99&bar=2",
			want:     "GET https://api.example.com/quota?foo=1&api_key=[redacted]&bar=2",
			notShown: []string{"superSecretKey99"},
		},
		{
			name:     "http_basic_auth",
			input:    "Authorization: Basic dXNlcjpwYXNz denied",
			want:     "Authorization: Basic [redacted] denied",
			notShown: []string{"dXNlcjpwYXNz"},
		},
		{
			name:     "non_http_uri_userinfo",
			input:    "proxy failed via socks5://user:pass@127.0.0.1:1080",
			want:     "proxy failed via socks5://[redacted]@127.0.0.1:1080",
			notShown: []string{"user:pass"},
		},
		{
			name:     "query_client_secret_and_id_token",
			input:    "GET https://oauth.example.com/cb?client_secret=sec123&id_token=idt456",
			want:     "GET https://oauth.example.com/cb?client_secret=[redacted]&id_token=[redacted]",
			notShown: []string{"sec123", "idt456"},
		},
		{
			name:     "google_oauth_client_secret",
			input:    "oauth client GOCSPX-abcdef123456 rejected",
			want:     "oauth client [redacted] rejected",
			notShown: []string{"GOCSPX-", "abcdef123456"},
		},
		{
			name:     "json_access_token_field",
			input:    `response body: {"access_token":"tok123"}`,
			want:     `response body: {"access_token":"[redacted]"}`,
			notShown: []string{"tok123"},
		},
		{
			name:     "x_goog_api_key_header",
			input:    "request header x-goog-api-key: key987 invalid",
			want:     "request header x-goog-api-key: [redacted] invalid",
			notShown: []string{"key987"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeUsageErrorText(tc.input)
			if got != tc.want {
				t.Fatalf("sanitizeUsageErrorText(%q) = %q, want %q", tc.input, got, tc.want)
			}
			for _, secret := range tc.notShown {
				if strings.Contains(got, secret) {
					t.Fatalf("sanitized error leaked %q: %q", secret, got)
				}
			}
		})
	}
}

func TestFetchAgyUsage_SequentialCreditsAndFailureShortCircuit(t *testing.T) {
	okLook := func(string) (string, error) { return "/bin/agy", nil }
	nowFn := func() time.Time { return time.Unix(1700000000, 0).UTC() }

	t.Run("usage_failure_never_invokes_credits", func(t *testing.T) {
		cases := []struct {
			name   string
			stdout []byte
			stderr []byte
			err    error
			want   string
			auth   bool
		}{
			{
				name:   "api_key_error",
				stdout: []byte(`{"status":"ERROR","response":"Authenticated with API key; no account quota available."}`),
				want:   "API key mode (no account quota)",
			},
			{
				name:   "command_error",
				stderr: []byte("exit failure"),
				err:    errors.New("exit status 1"),
				want:   "exit failure",
			},
			{
				name:   "parse_error",
				stdout: []byte(`{"status":"SUCCESS",`),
				want:   "invalid usage response",
			},
			{
				name:   "missing_command_data",
				stdout: []byte(`{"status":"SUCCESS"}`),
				want:   "agy usage unavailable",
			},
			{
				name:   "auth_error",
				stderr: []byte("Please sign in via OAuth"),
				err:    errors.New("exit status 1"),
				want:   "agy sign-in required (press r)",
				auth:   true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var creditsCalls atomic.Int32
				sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
					if args[1] == "/credits" {
						creditsCalls.Add(1)
						return []byte(spikeCreditsZeroJSON), nil, nil
					}
					return tc.stdout, tc.stderr, tc.err
				}, nowFn)

				if creditsCalls.Load() != 0 {
					t.Fatalf("creditsCalls = %d, want 0 when /usage fails", creditsCalls.Load())
				}
				if sec.Available || sec.Error != tc.want || sec.AuthRequired != tc.auth {
					t.Fatalf("got %+v, want Available=false Error=%q AuthRequired=%v", sec, tc.want, tc.auth)
				}
			})
		}
	})

	t.Run("usage_success_and_credits_timeout_returns_usage_groups", func(t *testing.T) {
		var creditsDeadline time.Time
		var creditsCalls atomic.Int32
		before := time.Now()
		sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			if args[1] == "/usage" {
				return []byte(spikeUsageJSON), nil, nil
			}
			creditsCalls.Add(1)
			creditsDeadline, _ = ctx.Deadline()
			return nil, nil, context.DeadlineExceeded
		}, nowFn)

		if creditsCalls.Load() != 1 {
			t.Fatalf("creditsCalls = %d, want 1", creditsCalls.Load())
		}
		if creditsDeadline.IsZero() || creditsDeadline.After(before.Add(creditsCommandTimeout+time.Second)) {
			t.Fatalf("expected /credits deadline bounded by creditsCommandTimeout (%v), got %v", creditsCommandTimeout, creditsDeadline)
		}
		if !sec.Available || sec.Error != "" || sec.CreditsAvailable || len(sec.Groups) != 2 {
			t.Fatalf("expected Available=true with 2 Groups and CreditsAvailable=false, got %+v", sec)
		}
	})
}

func TestFetchAgyUsage_AuthErrorClassification(t *testing.T) {
	okLook := func(string) (string, error) { return "/bin/agy", nil }
	nowFn := func() time.Time { return time.Unix(1700000000, 0).UTC() }

	authMarkers := []string{
		"Please sign in to continue",
		"Interactive sign-in required",
		"User is not signed in",
		"Authentication required for this workspace",
		"Request unauthenticated",
		"OAuth flow aborted in non-interactive mode",
		"macOS Keychain locked",
		"login required before running /usage",
		"HTTP 401 from quota service",
		"Unable to authorize headless session",
		"Cannot prompt in headless mode",
	}

	for _, marker := range authMarkers {
		t.Run(marker, func(t *testing.T) {
			var creditsCalls atomic.Int32
			sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
				if args[1] == "/credits" {
					creditsCalls.Add(1)
				}
				return nil, []byte(marker), errors.New("exit status 1")
			}, nowFn)

			if creditsCalls.Load() != 0 {
				t.Fatalf("creditsCalls = %d, want 0", creditsCalls.Load())
			}
			if sec.Available || !sec.AuthRequired || sec.Error != "agy sign-in required (press r)" {
				t.Fatalf("got %+v, want Available=false AuthRequired=true Error='agy sign-in required (press r)'", sec)
			}
		})
	}

	t.Run("gemini_api_key_precedence_over_auth_keywords", func(t *testing.T) {
		sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			return nil, []byte("GEMINI_API_KEY set; cannot authorize OAuth sign in (401)"), errors.New("exit status 1")
		}, nowFn)
		if sec.Available || sec.AuthRequired || sec.Error != "API key mode (no account quota)" {
			t.Fatalf("got %+v, want Error='API key mode (no account quota)' and AuthRequired=false", sec)
		}
	})

	t.Run("non_auth_error_has_auth_required_false", func(t *testing.T) {
		sec := fetchAgyUsageWithRunner(context.Background(), okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			return nil, []byte("temporary 503 service unavailable"), errors.New("exit status 1")
		}, nowFn)
		if sec.Available || sec.AuthRequired || sec.Error != "temporary 503 service unavailable" {
			t.Fatalf("got %+v, want AuthRequired=false", sec)
		}
	})

	t.Run("auth_error_precedence_over_deadline_exceeded", func(t *testing.T) {
		parentCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		var creditsCalls atomic.Int32
		sec := fetchAgyUsageWithRunner(parentCtx, okLook, func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			if args[1] == "/credits" {
				creditsCalls.Add(1)
			}
			return nil, []byte("OAuth sign-in required; macOS Keychain locked"), context.DeadlineExceeded
		}, nowFn)
		if creditsCalls.Load() != 0 {
			t.Fatalf("creditsCalls = %d, want 0", creditsCalls.Load())
		}
		if sec.Available || !sec.AuthRequired || sec.Error != "agy sign-in required (press r)" {
			t.Fatalf("got %+v, want Available=false AuthRequired=true Error='agy sign-in required (press r)'", sec)
		}
	})
}

func TestHeadlessEnvAndProcAttrAndMutexSerialization(t *testing.T) {
	t.Run("headlessAgyEnv_overrides_and_deduplicates_case_insensitively", func(t *testing.T) {
		base := []string{
			"PATH=/usr/bin:/bin",
			"NO_BROWSER=0",
			"no_browser=false",
			"Browser=/Applications/Chrome.app",
			"CI=false",
			"ci=0",
			"TERM=xterm-256color",
			"term=vt100",
			"HOME=/Users/tester",
		}
		got := headlessAgyEnv(base)

		seen := make(map[string][]string)
		for _, entry := range got {
			k, v, ok := strings.Cut(entry, "=")
			if !ok {
				t.Fatalf("unexpected malformed env entry: %q", entry)
			}
			seen[strings.ToUpper(k)] = append(seen[strings.ToUpper(k)], v)
		}

		wantOverrides := map[string]string{
			"NO_BROWSER": "1",
			"BROWSER":    "false",
			"CI":         "1",
			"TERM":       "dumb",
		}
		for k, wantV := range wantOverrides {
			vals := seen[k]
			if len(vals) != 1 || vals[0] != wantV {
				t.Fatalf("env %s = %v, want [%q] (full=%v)", k, vals, wantV, got)
			}
		}
		if vals := seen["PATH"]; len(vals) != 1 || vals[0] != "/usr/bin:/bin" {
			t.Fatalf("PATH not preserved: %v", vals)
		}
		if vals := seen["HOME"]; len(vals) != 1 || vals[0] != "/Users/tester" {
			t.Fatalf("HOME not preserved: %v", vals)
		}
	})

	t.Run("applyHeadlessProcAttr_sets_setsid_and_cancel_on_non_windows", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Setsid is unix-only")
		}
		cmd := exec.Command("agy")
		applyHeadlessProcAttr(cmd)
		if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
			t.Fatalf("expected cmd.SysProcAttr.Setsid = true, got %+v", cmd.SysProcAttr)
		}
		if cmd.Cancel == nil {
			t.Fatal("expected cmd.Cancel to be set by applyHeadlessProcAttr")
		}
		if err := cmd.Cancel(); err != nil {
			t.Fatalf("cmd.Cancel() with nil Process returned %v, want nil", err)
		}
		// Nil safety check.
		applyHeadlessProcAttr(nil)
	})

	t.Run("runBoundedAgyCommand_timeout_kills_process_group_without_waitdelay", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell process group test")
		}
		binDir := t.TempDir()
		spawner := filepath.Join(binDir, "agy-spawner")
		script := "#!/bin/sh\nsleep 30 &\nwait\n"
		if err := os.WriteFile(spawner, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, _, err := runBoundedAgyCommand(ctx, spawner, "-p", "/usage", "--output-format", "json")
		elapsed := time.Since(start)

		if err == nil {
			t.Fatal("expected non-nil error when process group is killed on timeout")
		}
		if errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("expected process group kill to close child pipes before WaitDelay, got ErrWaitDelay: %v", err)
		}
		if elapsed >= usageWaitDelay {
			t.Fatalf("runBoundedAgyCommand took %v (>= WaitDelay %v), indicating child sleep kept pipes open", elapsed, usageWaitDelay)
		}
	})

	t.Run("runBoundedAgyCommand_injects_headless_env_and_serializes_concurrent_callers", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell test")
		}
		binDir := t.TempDir()
		lockDir := filepath.Join(binDir, "lock")
		overlapFile := filepath.Join(binDir, "overlap")
		envFile := filepath.Join(binDir, "env.txt")
		fakeAgy := filepath.Join(binDir, "agy")

		script := `#!/bin/sh
set -eu
if ! mkdir "` + lockDir + `" 2>/dev/null; then
  echo "overlap" >> "` + overlapFile + `"
  exit 1
fi
trap 'rmdir "` + lockDir + `" 2>/dev/null || true' EXIT
printf 'NO_BROWSER=%s\nBROWSER=%s\nCI=%s\nTERM=%s\n' "${NO_BROWSER:-}" "${BROWSER:-}" "${CI:-}" "${TERM:-}" > "` + envFile + `"
sleep 0.03
if [ "${2:-}" = "/usage" ]; then
  printf '%s' '` + spikeUsageJSON + `'
else
  printf '%s' '` + spikeCreditsZeroJSON + `'
fi
`
		if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
		t.Setenv("NO_BROWSER", "0")
		t.Setenv("BROWSER", "open")
		t.Setenv("TERM", "xterm-256color")

		var wg sync.WaitGroup
		results := make([]UsageSection, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx] = DefaultFetchAgyUsage(context.Background())
			}(i)
		}
		wg.Wait()

		if _, err := os.Stat(overlapFile); err == nil {
			t.Fatal("detected overlapping agy subprocess executions across concurrent DefaultFetchAgyUsage callers")
		}
		for i, res := range results {
			if !res.Available || !res.CreditsAvailable || res.Error != "" {
				t.Fatalf("caller %d got unexpected result: %+v", i, res)
			}
		}
		envBytes, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatal(err)
		}
		wantEnv := "NO_BROWSER=1\nBROWSER=false\nCI=1\nTERM=dumb\n"
		if string(envBytes) != wantEnv {
			t.Fatalf("subprocess env:\n%q\nwant:\n%q", string(envBytes), wantEnv)
		}
	})
}

