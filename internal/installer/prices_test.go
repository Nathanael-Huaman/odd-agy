package installer

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Nathanael-Huaman/odd-agy/internal/statusline"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestInitStatuslinePrices(t *testing.T) {
	t.Run("creates_0600_file_with_defaults_and_preserves_edits_on_rerun", func(t *testing.T) {
		home := t.TempDir()

		res, err := InitStatuslinePrices(home)
		if err != nil {
			t.Fatalf("InitStatuslinePrices fresh: %v", err)
		}
		wantPath := statusline.PricesFilePath(home)
		if res.Path != wantPath {
			t.Fatalf("Path = %q, want %q", res.Path, wantPath)
		}
		if res.BackupPath != "" {
			t.Fatalf("expected no BackupPath on fresh init, got %q", res.BackupPath)
		}
		if res.Source != "builtin" {
			t.Fatalf("Source = %q, want builtin", res.Source)
		}
		if res.TotalCatalogModels == 0 || res.Aliases == 0 || res.UserOverrides != 0 {
			t.Fatalf("unexpected counts: %+v", res)
		}

		if runtime.GOOS != "windows" {
			info, err := os.Stat(res.Path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("prices file perm = %04o, want 0600", info.Mode().Perm())
			}
		}

		raw, err := os.ReadFile(res.Path)
		if err != nil {
			t.Fatal(err)
		}
		var pf statusline.PricesFile
		if err := json.Unmarshal(raw, &pf); err != nil {
			t.Fatal(err)
		}
		if pf.SchemaVersion != 1 {
			t.Fatalf("SchemaVersion = %d, want 1", pf.SchemaVersion)
		}
		if _, err := time.Parse(time.RFC3339, pf.UpdatedAt); err != nil {
			t.Fatalf("UpdatedAt %q not RFC3339: %v", pf.UpdatedAt, err)
		}
		if pf.Aliases["gemini 4 neon"] != "gemini-4-neon" {
			t.Fatalf("expected exact Antigravity alias seeded, got %q", pf.Aliases["gemini 4 neon"])
		}

		// Customize user overrides, alias override, custom alias, and remove one builtin key.
		pf.Prices = map[string]statusline.ModelTariff{
			"custom-model": {InputPer1M: 9.5, OutputPer1M: 19.5},
		}
		pf.Aliases["gemini 4 neon"] = "custom-model"
		pf.Aliases["my-alias"] = "custom-model"
		delete(pf.Aliases, "claude opus 5.5")
		delete(pf.Catalog, "gpt-4o")
		pf.Source = "manual"
		editedBytes, _ := json.MarshalIndent(pf, "", "  ")
		if err := os.WriteFile(res.Path, editedBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		// Re-running seeds missing defaults while backing up 0600 and preserving user edits.
		res2, err := InitStatuslinePrices(home)
		if err != nil {
			t.Fatalf("InitStatuslinePrices rerun: %v", err)
		}
		if res2.BackupPath == "" {
			t.Fatalf("expected BackupPath on rerun")
		}
		bakBytes, err := os.ReadFile(res2.BackupPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(bakBytes, editedBytes) {
			t.Fatalf("backup mismatch")
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(res2.BackupPath)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("backup perm = %04o, want 0600", info.Mode().Perm())
			}
		}
		if res2.UserOverrides != 1 {
			t.Fatalf("UserOverrides = %d, want 1", res2.UserOverrides)
		}

		raw2, _ := os.ReadFile(res.Path)
		var pf2 statusline.PricesFile
		if err := json.Unmarshal(raw2, &pf2); err != nil {
			t.Fatal(err)
		}
		if pf2.Aliases["gemini 4 neon"] != "custom-model" {
			t.Fatalf("user alias override overwritten: %q", pf2.Aliases["gemini 4 neon"])
		}
		if pf2.Aliases["my-alias"] != "custom-model" {
			t.Fatalf("custom alias lost: %q", pf2.Aliases["my-alias"])
		}
		if pf2.Aliases["claude opus 5.5"] != "claude-opus-5-5" {
			t.Fatalf("missing default alias not re-seeded: %q", pf2.Aliases["claude opus 5.5"])
		}
		if pf2.Prices["custom-model"].InputPer1M != 9.5 {
			t.Fatalf("user price override lost: %+v", pf2.Prices["custom-model"])
		}
		if _, ok := pf2.Catalog["gpt-4o"]; !ok {
			t.Fatalf("missing default catalog entry gpt-4o not re-seeded")
		}
		if pf2.Source != "manual" {
			t.Fatalf("existing non-empty Source overwritten: %q", pf2.Source)
		}
	})

	t.Run("rejects_corrupt_json_and_symlinks", func(t *testing.T) {
		home := t.TempDir()
		p := statusline.PricesFilePath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		const corrupt = `{invalid json`
		if err := os.WriteFile(p, []byte(corrupt), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := InitStatuslinePrices(home); err == nil {
			t.Fatalf("expected error on corrupt existing JSON")
		}
		if got, _ := os.ReadFile(p); string(got) != corrupt {
			t.Fatalf("corrupt file was mutated")
		}
		if baks, _ := filepath.Glob(p + ".odd-agy.bak.*"); len(baks) != 0 {
			t.Fatalf("unexpected backup created on corrupt JSON: %v", baks)
		}

		// Symlinked leaf rejected
		homeSym := t.TempDir()
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "prices.json")
		if err := os.WriteFile(outsideFile, []byte(`{"schemaVersion":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		pSym := statusline.PricesFilePath(homeSym)
		if err := os.MkdirAll(filepath.Dir(pSym), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, pSym); err != nil {
			t.Fatal(err)
		}
		if _, err := InitStatuslinePrices(homeSym); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got %v", err)
		}
	})
}

func TestParseCatalogPricesAllFormatsAndFiltering(t *testing.T) {
	t.Run("models_dev_format", func(t *testing.T) {
		raw := []byte(`{
  "anthropic": {
    "models": {
      "Claude-Sonnet-4": {
        "cost": { "input": 3.0, "output": 15.0, "cache_read": 0.3, "cache_write": 3.75 }
      },
      "free-model": {
        "cost": { "input": 0, "output": 0 }
      },
      "negative-model": {
        "cost": { "input": -1.0, "output": 2.0 }
      },
      "no-cost": {}
    }
  },
  "openai": {
    "models": {
      "gpt-4.1": {
        "cost": { "input": 2.0, "output": 8.0, "cacheRead": 0.5 }
      }
    }
  }
}`)
		parsed, err := ParseCatalogPrices(raw)
		if err != nil {
			t.Fatalf("ParseCatalogPrices models.dev: %v", err)
		}
		if len(parsed) != 2 {
			t.Fatalf("len(parsed) = %d, want 2: %+v", len(parsed), parsed)
		}
		if tr := parsed["claude-sonnet-4"]; tr.InputPer1M != 3.0 || tr.OutputPer1M != 15.0 || tr.CacheReadPer1M != 0.3 || tr.CacheWritePer1M != 3.75 {
			t.Fatalf("unexpected claude-sonnet-4 tariff: %+v", tr)
		}
		if tr := parsed["gpt-4.1"]; tr.InputPer1M != 2.0 || tr.OutputPer1M != 8.0 || tr.CacheReadPer1M != 0.5 {
			t.Fatalf("unexpected gpt-4.1 tariff: %+v", tr)
		}
	})

	t.Run("litellm_format", func(t *testing.T) {
		raw := []byte(`{
  "sample_spec": {
    "input_cost_per_token": 0,
    "output_cost_per_token": 0
  },
  "deepseek-chat": {
    "input_cost_per_token": 2.7e-7,
    "output_cost_per_token": 1.1e-6,
    "cache_read_input_token_cost": 7e-8,
    "cache_creation_input_token_cost": 0
  },
  "bad-neg": {
    "input_cost_per_token": 1e-6,
    "output_cost_per_token": -1e-6
  }
}`)
		parsed, err := ParseCatalogPrices(raw)
		if err != nil {
			t.Fatalf("ParseCatalogPrices litellm: %v", err)
		}
		if len(parsed) != 1 {
			t.Fatalf("len(parsed) = %d, want 1: %+v", len(parsed), parsed)
		}
		tr := parsed["deepseek-chat"]
		if tr.InputPer1M < 0.2699 || tr.InputPer1M > 0.2701 || tr.OutputPer1M < 1.0999 || tr.OutputPer1M > 1.1001 || tr.CacheReadPer1M < 0.0699 || tr.CacheReadPer1M > 0.0701 {
			t.Fatalf("unexpected deepseek-chat tariff: %+v", tr)
		}
	})

	t.Run("prices_file_format", func(t *testing.T) {
		raw := []byte(`{
  "schemaVersion": 1,
  "catalog": {
    "model-a": { "inputPer1M": 1.5, "outputPer1M": 4.5 },
    "zero-model": { "inputPer1M": 0, "outputPer1M": 0 }
  },
  "prices": {
    "model-b": { "inputPer1M": 2.5, "outputPer1M": 5.5 }
  }
}`)
		parsed, err := ParseCatalogPrices(raw)
		if err != nil {
			t.Fatalf("ParseCatalogPrices PricesFile: %v", err)
		}
		if len(parsed) != 2 {
			t.Fatalf("len(parsed) = %d, want 2: %+v", len(parsed), parsed)
		}
		if parsed["model-a"].InputPer1M != 1.5 || parsed["model-b"].OutputPer1M != 5.5 {
			t.Fatalf("unexpected parsed map: %+v", parsed)
		}
	})

	t.Run("rejects_zero_valid_or_bad_json", func(t *testing.T) {
		for _, bad := range [][]byte{
			[]byte(`{invalid`),
			[]byte(`[]`),
			[]byte(`{}`),
			[]byte(`{"anthropic":{"models":{"free":{"cost":{"input":0,"output":0}}}}}`),
			[]byte(`{"schemaVersion":1,"catalog":{"neg":{"inputPer1M":-1,"outputPer1M":2}}}`),
		} {
			if _, err := ParseCatalogPrices(bad); err == nil {
				t.Fatalf("expected error for %q", string(bad))
			}
		}
	})
}

func TestUpdateStatuslinePricesSourcesOverridesAndSecurity(t *testing.T) {
	t.Run("url_models_dev_updates_catalog_preserves_overrides_and_aliases", func(t *testing.T) {
		home := t.TempDir()
		pPath := statusline.PricesFilePath(home)
		if err := os.MkdirAll(filepath.Dir(pPath), 0o755); err != nil {
			t.Fatal(err)
		}
		initial := statusline.PricesFile{
			SchemaVersion: 1,
			Aliases: map[string]string{
				"gemini 4 neon": "my-override-model",
				"custom-alias":  "gemini-2.5-pro",
			},
			Prices: map[string]statusline.ModelTariff{
				"gemini-2.5-pro": {InputPer1M: 99.0, OutputPer1M: 199.0},
			},
			Catalog: map[string]statusline.ModelTariff{
				"gemini-2.5-pro": {InputPer1M: 1.0, OutputPer1M: 2.0},
			},
		}
		initBytes, _ := json.MarshalIndent(initial, "", "  ")
		if err := os.WriteFile(pPath, initBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
  "google": {
    "models": {
      "gemini-2.5-pro": { "cost": { "input": 1.75, "output": 12.0, "cache_read": 0.4 } },
      "brand-new-model": { "cost": { "input": 4.0, "output": 16.0 } }
    }
  }
}`))
		}))
		defer srv.Close()

		res, err := UpdateStatuslinePrices(home, PricesUpdateOptions{URL: srv.URL + "/api.json"})
		if err != nil {
			t.Fatalf("UpdateStatuslinePrices URL: %v", err)
		}
		if res.UpdatedModels != 2 || res.UserOverrides != 1 || res.BackupPath == "" {
			t.Fatalf("unexpected result: %+v", res)
		}
		if res.Source != srv.URL+"/api.json" {
			t.Fatalf("Source = %q, want %q", res.Source, srv.URL+"/api.json")
		}

		raw, err := os.ReadFile(pPath)
		if err != nil {
			t.Fatal(err)
		}
		var pf statusline.PricesFile
		if err := json.Unmarshal(raw, &pf); err != nil {
			t.Fatal(err)
		}
		// User Prices override and Aliases MUST be preserved.
		if pf.Prices["gemini-2.5-pro"].InputPer1M != 99.0 {
			t.Fatalf("user price override mutated: %+v", pf.Prices["gemini-2.5-pro"])
		}
		if pf.Aliases["gemini 4 neon"] != "my-override-model" || pf.Aliases["custom-alias"] != "gemini-2.5-pro" {
			t.Fatalf("user aliases mutated: %+v", pf.Aliases)
		}
		// Catalog updated from server + builtin defaults seeded.
		if pf.Catalog["gemini-2.5-pro"].InputPer1M != 1.75 || pf.Catalog["brand-new-model"].OutputPer1M != 16.0 {
			t.Fatalf("catalog not updated: %+v", pf.Catalog)
		}
		if _, ok := pf.Catalog["claude-opus-4"]; !ok {
			t.Fatalf("builtin catalog defaults not seeded")
		}

		// End-to-end with statusline.EstimateCostUSD:
		// 1) User override in Prices wins over updated Catalog for gemini-2.5-pro (99.0 vs 1.75)
		usdOverride, estOverride, okOverride := statusline.EstimateCostUSD(statusline.Payload{
			Model:         &statusline.ModelInfo{ID: "gemini-2.5-pro"},
			ContextWindow: &statusline.ContextWindowInfo{TotalInputTokens: 1_000_000},
		}, home)
		if !okOverride || !estOverride || usdOverride < 98.999 || usdOverride > 99.001 {
			t.Fatalf("EstimateCostUSD override = (%v, %v, %v), want (~99.0, true, true)", usdOverride, estOverride, okOverride)
		}
		// 2) Newly synced model in Catalog resolves accurately
		usdNew, estNew, okNew := statusline.EstimateCostUSD(statusline.Payload{
			Model:         &statusline.ModelInfo{ID: "brand-new-model"},
			ContextWindow: &statusline.ContextWindowInfo{TotalInputTokens: 1_000_000},
		}, home)
		if !okNew || !estNew || usdNew < 3.999 || usdNew > 4.001 {
			t.Fatalf("EstimateCostUSD new catalog model = (%v, %v, %v), want (~4.0, true, true)", usdNew, estNew, okNew)
		}
	})

	t.Run("file_litellm_and_pricesfile", func(t *testing.T) {
		home := t.TempDir()
		ltFile := filepath.Join(t.TempDir(), "litellm.json")
		if err := os.WriteFile(ltFile, []byte(`{
  "claude-sonnet-4": {
    "input_cost_per_token": 3e-6,
    "output_cost_per_token": 1.5e-5,
    "cache_read_input_token_cost": 3e-7,
    "cache_creation_input_token_cost": 3.75e-6
  }
}`), 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := UpdateStatuslinePrices(home, PricesUpdateOptions{File: ltFile})
		if err != nil {
			t.Fatalf("UpdateStatuslinePrices file litellm: %v", err)
		}
		if res.UpdatedModels != 1 {
			t.Fatalf("UpdatedModels = %d, want 1", res.UpdatedModels)
		}

		pfFile := filepath.Join(t.TempDir(), "pf.json")
		if err := os.WriteFile(pfFile, []byte(`{
  "schemaVersion": 1,
  "catalog": { "custom-cat": { "inputPer1M": 5.0, "outputPer1M": 10.0 } }
}`), 0o600); err != nil {
			t.Fatal(err)
		}
		res2, err := UpdateStatuslinePrices(home, PricesUpdateOptions{File: pfFile})
		if err != nil {
			t.Fatalf("UpdateStatuslinePrices file PricesFile: %v", err)
		}
		if res2.BackupPath == "" || res2.UpdatedModels != 1 {
			t.Fatalf("expected backup and 1 updated model, got %+v", res2)
		}
	})

	t.Run("default_url_falls_back_to_litellm_when_primary_fails", func(t *testing.T) {
		home := t.TempDir()
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case DefaultPricesCatalogURL:
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Body:       io.NopCloser(strings.NewReader("unavailable")),
						Header:     make(http.Header),
					}, nil
				case FallbackPricesCatalogURL:
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"gpt-4o":{"input_cost_per_token":2.5e-6,"output_cost_per_token":1e-5}}`)),
						Header:     make(http.Header),
					}, nil
				default:
					return nil, errors.New("unexpected URL: " + r.URL.String())
				}
			}),
		}

		res, err := UpdateStatuslinePrices(home, PricesUpdateOptions{HTTPClient: client})
		if err != nil {
			t.Fatalf("UpdateStatuslinePrices fallback: %v", err)
		}
		if res.Source != FallbackPricesCatalogURL || res.UpdatedModels != 1 {
			t.Fatalf("unexpected fallback result: %+v", res)
		}
	})

	t.Run("security_and_error_handling", func(t *testing.T) {
		home := t.TempDir()
		// Seed a valid prices file and verify failures never mutate it.
		if _, err := InitStatuslinePrices(home); err != nil {
			t.Fatal(err)
		}
		pPath := statusline.PricesFilePath(home)
		origBytes, err := os.ReadFile(pPath)
		if err != nil {
			t.Fatal(err)
		}

		// Both URL and File rejected
		if _, err := UpdateStatuslinePrices(home, PricesUpdateOptions{URL: "https://models.dev/api.json", File: "/tmp/x.json"}); err == nil {
			t.Fatalf("expected error when both URL and File are set")
		}

		// Non-HTTPS non-localhost URLs rejected
		for _, badURL := range []string{
			"http://example.com/api.json",
			"file:///etc/passwd",
			"ftp://models.dev/api.json",
			"not-a-url",
		} {
			if _, err := UpdateStatuslinePrices(home, PricesUpdateOptions{URL: badURL}); err == nil {
				t.Fatalf("expected error for disallowed URL %q", badURL)
			}
		}

		// HTTP 500 does not mutate existing file
		srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv500.Close()
		if _, err := UpdateStatuslinePrices(home, PricesUpdateOptions{URL: srv500.URL}); err == nil {
			t.Fatalf("expected error on HTTP 500")
		}

		// Bad JSON from server does not mutate existing file
		srvBad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{bad json`))
		}))
		defer srvBad.Close()
		if _, err := UpdateStatuslinePrices(home, PricesUpdateOptions{URL: srvBad.URL}); err == nil {
			t.Fatalf("expected error on bad JSON")
		}

		// Oversize >10 MiB payload rejected (HTTP and File)
		oversize := bytes.Repeat([]byte(" "), 10*1024*1024+5)
		clientBig := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(oversize)),
					Header:     make(http.Header),
				}, nil
			}),
		}
		if _, err := UpdateStatuslinePrices(home, PricesUpdateOptions{URL: "https://models.dev/api.json", HTTPClient: clientBig}); err == nil {
			t.Fatalf("expected error on oversize HTTP response")
		}

		bigFile := filepath.Join(t.TempDir(), "big.json")
		if err := os.WriteFile(bigFile, oversize, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := UpdateStatuslinePrices(home, PricesUpdateOptions{File: bigFile}); err == nil {
			t.Fatalf("expected error on oversize file")
		}

		// Symlinked catalog file rejected
		realCat := filepath.Join(t.TempDir(), "real.json")
		if err := os.WriteFile(realCat, []byte(`{"gpt-4o":{"input_cost_per_token":2.5e-6,"output_cost_per_token":1e-5}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		symCat := filepath.Join(t.TempDir(), "sym.json")
		if err := os.Symlink(realCat, symCat); err != nil {
			t.Fatal(err)
		}
		if _, err := UpdateStatuslinePrices(home, PricesUpdateOptions{File: symCat}); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error for catalog file, got %v", err)
		}

		// Directory as catalog file rejected
		if _, err := UpdateStatuslinePrices(home, PricesUpdateOptions{File: t.TempDir()}); err == nil {
			t.Fatalf("expected error when catalog file is a directory")
		}

		// Existing prices file must remain completely untouched with zero backups created
		afterBytes, _ := os.ReadFile(pPath)
		if !bytes.Equal(afterBytes, origBytes) {
			t.Fatalf("existing prices file mutated on error")
		}
		if baks, _ := filepath.Glob(pPath + ".odd-agy.bak.*"); len(baks) != 0 {
			t.Fatalf("unexpected backups created on failed updates: %v", baks)
		}

		// Symlinked odd-agy-prices.json rejected BEFORE fetching
		homeSym := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside.json")
		if err := os.WriteFile(outside, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		pSym := statusline.PricesFilePath(homeSym)
		if err := os.MkdirAll(filepath.Dir(pSym), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, pSym); err != nil {
			t.Fatal(err)
		}
		fetched := false
		srvCalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetched = true
			_, _ = w.Write([]byte(`{"gpt-4o":{"input_cost_per_token":2.5e-6,"output_cost_per_token":1e-5}}`))
		}))
		defer srvCalled.Close()
		if _, err := UpdateStatuslinePrices(homeSym, PricesUpdateOptions{URL: srvCalled.URL}); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got %v", err)
		}
		if fetched {
			t.Fatalf("server was fetched despite symlinked target path")
		}
	})

	t.Run("redacts_url_credentials_query_and_sanitizes_control_chars", func(t *testing.T) {
		home := t.TempDir()

		// 1. Direct fetch failure must never leak user, password, query, or fragment.
		_, err := UpdateStatuslinePrices(home, PricesUpdateOptions{
			URL: "http://user:secretpass@127.0.0.1:1/api.json?token=leak#frag",
		})
		if err == nil {
			t.Fatalf("expected error for unreachable URL")
		}
		for _, forbidden := range []string{"secretpass", "user", "token=leak", "frag", "?", "#"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("direct fetch error leaked %q: %v", forbidden, err)
			}
		}

		// 2. Redirect error must never leak redirect target credentials, query, or fragment.
		srvRedir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://user:leakpass@example.com/evil.json?secret=tok123#redirfrag", http.StatusFound)
		}))
		defer srvRedir.Close()

		_, err = UpdateStatuslinePrices(home, PricesUpdateOptions{
			URL: srvRedir.URL + "/start.json?init=1",
		})
		if err == nil {
			t.Fatalf("expected error on disallowed redirect")
		}
		for _, forbidden := range []string{"leakpass", "user", "secret=tok123", "redirfrag", "init=1", "?", "#"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("redirect error leaked %q: %v", forbidden, err)
			}
		}

		// 3. Bare '?' and '#' stripped by redactCatalogURL.
		if got := redactCatalogURL("http://user:pass@127.0.0.1:1/api.json?#"); got != "http://127.0.0.1:1/api.json" {
			t.Fatalf("redactCatalogURL bare query/fragment = %q, want %q", got, "http://127.0.0.1:1/api.json")
		}

		// 4. redactFetchError does not mutate shared *url.Error and recursively redacts nested *url.Error.
		inner := &url.Error{
			Op:  "Get",
			URL: "http://inneruser:innerpass@example.com/inner.json?k=v",
			Err: errors.New("boom\x1b[31m\x07"),
		}
		outer := &url.Error{
			Op:  "Get",
			URL: "http://outeruser:outerpass@example.com/outer.json?a=b",
			Err: inner,
		}
		sanitized := redactFetchError(outer)
		if outer.URL != "http://outeruser:outerpass@example.com/outer.json?a=b" || inner.URL != "http://inneruser:innerpass@example.com/inner.json?k=v" {
			t.Fatalf("redactFetchError mutated original *url.Error in place")
		}
		for _, forbidden := range []string{"outeruser", "outerpass", "a=b", "inneruser", "innerpass", "k=v", "\x1b", "\x07"} {
			if strings.Contains(sanitized.Error(), forbidden) {
				t.Fatalf("redactFetchError leaked %q: %v", forbidden, sanitized)
			}
		}

		// 5. --file path containing terminal escape/control sequences never leaves raw \x1b or \x07.
		badFilePath := filepath.Join(t.TempDir(), "missing\x1b[31m\x07.json")
		_, err = UpdateStatuslinePrices(home, PricesUpdateOptions{File: badFilePath})
		if err == nil {
			t.Fatalf("expected error for missing --file path")
		}
		for _, forbidden := range []string{"\x1b", "\x07"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("--file missing error leaked control char %q: %q", forbidden, err.Error())
			}
		}

		// Directory path containing escape/control sequences also sanitized.
		badDirPath := filepath.Join(t.TempDir(), "dir\x1b[31m\x07")
		if err := os.MkdirAll(badDirPath, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err = UpdateStatuslinePrices(home, PricesUpdateOptions{File: badDirPath})
		if err == nil {
			t.Fatalf("expected error for directory --file path")
		}
		for _, forbidden := range []string{"\x1b", "\x07"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("--file dir error leaked control char %q: %q", forbidden, err.Error())
			}
		}

		// 6. readExistingPricesFile sanitizes paths containing escape/control sequences.
		badPricesDir := filepath.Join(t.TempDir(), "prices\x1b[31m\x07.json")
		if err := os.MkdirAll(badPricesDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_, _, _, err = readExistingPricesFile(badPricesDir)
		if err == nil {
			t.Fatalf("expected error for directory prices path")
		}
		for _, forbidden := range []string{"\x1b", "\x07"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("readExistingPricesFile error leaked control char %q: %q", forbidden, err.Error())
			}
		}
	})
}

func TestParseModelsDevCanonicalProviderPriority(t *testing.T) {
	raw := []byte(`{
  "databricks": {
    "models": {
      "gemini-4-argon": { "cost": { "input": 2.5, "output": 12.5, "cache_read": 0.25 } }
    }
  },
  "openrouter": {
    "models": {
      "gemini-4-argon": { "cost": { "input": 2.4, "output": 12.0 } },
      "claude-opus-5-5": { "cost": { "input": 4.4, "output": 22.0 } }
    }
  },
  "bedrock": {
    "models": {
      "claude-opus-5-5": { "cost": { "input": 6.0, "output": 30.0 } }
    }
  },
  "google-vertex": {
    "models": {
      "gemini-4-argon": { "cost": { "input": 2.2, "output": 11.0 } }
    }
  },
  "google": {
    "models": {
      "gemini-4-argon": { "cost": { "input": 2.0, "output": 10.0, "cache_read": 0.10 } }
    }
  },
  "anthropic": {
    "models": {
      "claude-opus-5-5": { "cost": { "input": 4.0, "output": 20.0, "cache_read": 0.20, "cache_write": 5.0 } }
    }
  }
}`)

	for i := 0; i < 50; i++ {
		parsed, err := ParseCatalogPrices(raw)
		if err != nil {
			t.Fatalf("iteration %d: ParseCatalogPrices: %v", i, err)
		}
		argon, ok := parsed["gemini-4-argon"]
		if !ok || argon.InputPer1M != 2.0 || argon.OutputPer1M != 10.0 || argon.CacheReadPer1M != 0.10 {
			t.Fatalf("iteration %d: canonical google gemini-4-argon lost priority: %+v", i, argon)
		}
		opus, ok := parsed["claude-opus-5-5"]
		if !ok || opus.InputPer1M != 4.0 || opus.OutputPer1M != 20.0 || opus.CacheReadPer1M != 0.20 || opus.CacheWritePer1M != 5.0 {
			t.Fatalf("iteration %d: canonical anthropic claude-opus-5-5 lost priority: %+v", i, opus)
		}
	}
}

func TestMigrateLegacySeededAliases(t *testing.T) {
	seedLegacyFile := func(t *testing.T, home string) string {
		t.Helper()
		pPath := statusline.PricesFilePath(home)
		if err := os.MkdirAll(filepath.Dir(pPath), 0o755); err != nil {
			t.Fatal(err)
		}
		legacy := statusline.PricesFile{
			SchemaVersion: 1,
			Aliases: map[string]string{
				"gemini 4 neon":     "gemini-2.5-pro",
				"gemini-4-neon":     "gemini-2.5-pro",
				"claude opus 5.5":   "claude-opus-4",
				"gpt-5":             "gpt-4.1",
				"my-alias":          "gpt-4o",
				"gemini 4 hydrogen": "my-custom-hydrogen",
			},
			Prices: map[string]statusline.ModelTariff{
				"my-custom-hydrogen": {InputPer1M: 7.0, OutputPer1M: 14.0},
			},
		}
		b, _ := json.MarshalIndent(legacy, "", "  ")
		if err := os.WriteFile(pPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return pPath
	}

	assertMigrated := func(t *testing.T, pPath string) {
		t.Helper()
		raw, err := os.ReadFile(pPath)
		if err != nil {
			t.Fatal(err)
		}
		var pf statusline.PricesFile
		if err := json.Unmarshal(raw, &pf); err != nil {
			t.Fatal(err)
		}
		if pf.Aliases["gemini 4 neon"] != "gemini-4-neon" {
			t.Fatalf("gemini 4 neon alias = %q, want gemini-4-neon", pf.Aliases["gemini 4 neon"])
		}
		if pf.Aliases["claude opus 5.5"] != "claude-opus-5-5" {
			t.Fatalf("claude opus 5.5 alias = %q, want claude-opus-5-5", pf.Aliases["claude opus 5.5"])
		}
		if _, exists := pf.Aliases["gemini-4-neon"]; exists {
			t.Fatalf("stale cross-gen alias gemini-4-neon should have been removed, got %q", pf.Aliases["gemini-4-neon"])
		}
		if _, exists := pf.Aliases["gpt-5"]; exists {
			t.Fatalf("stale cross-gen alias gpt-5 should have been removed, got %q", pf.Aliases["gpt-5"])
		}
		if pf.Aliases["my-alias"] != "gpt-4o" {
			t.Fatalf("genuine user alias my-alias lost: %q", pf.Aliases["my-alias"])
		}
		if pf.Aliases["gemini 4 hydrogen"] != "my-custom-hydrogen" {
			t.Fatalf("custom user override alias gemini 4 hydrogen lost: %q", pf.Aliases["gemini 4 hydrogen"])
		}
		if pf.Prices["my-custom-hydrogen"].InputPer1M != 7.0 {
			t.Fatalf("user Prices override lost: %+v", pf.Prices)
		}
	}

	t.Run("init_prices_migrates_stale_aliases", func(t *testing.T) {
		home := t.TempDir()
		pPath := seedLegacyFile(t, home)
		if _, err := InitStatuslinePrices(home); err != nil {
			t.Fatalf("InitStatuslinePrices: %v", err)
		}
		assertMigrated(t, pPath)
	})

	t.Run("update_prices_migrates_stale_aliases", func(t *testing.T) {
		home := t.TempDir()
		pPath := seedLegacyFile(t, home)
		catFile := filepath.Join(t.TempDir(), "cat.json")
		if err := os.WriteFile(catFile, []byte(`{"google":{"models":{"gemini-4-neon":{"cost":{"input":3.0,"output":15.0}}}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := UpdateStatuslinePrices(home, PricesUpdateOptions{File: catFile}); err != nil {
			t.Fatalf("UpdateStatuslinePrices: %v", err)
		}
		assertMigrated(t, pPath)
	})
}

func TestRemoteHTTPSRedirectDowngradeToLoopbackRejected(t *testing.T) {
	home := t.TempDir()

	// Remote https:// redirecting to loopback http://127.0.0.1 must be rejected.
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Scheme == "https" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"http://127.0.0.1:9999/evil.json"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"gpt-4o":{"input_cost_per_token":2.5e-6,"output_cost_per_token":1e-5}}`)),
				Request:    r,
			}, nil
		}),
	}

	_, err := UpdateStatuslinePrices(home, PricesUpdateOptions{
		URL:        "https://models.dev/api.json",
		HTTPClient: client,
	})
	if err == nil {
		t.Fatalf("expected error on https -> loopback http redirect downgrade")
	}
	if !strings.Contains(err.Error(), "downgrade") && !strings.Contains(err.Error(), "https") {
		t.Fatalf("unexpected error message for redirect downgrade: %v", err)
	}

	// Loopback http:// redirecting to loopback http:// remains allowed.
	var targetSrv *httptest.Server
	targetSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"gpt-4o":{"input_cost_per_token":2.5e-6,"output_cost_per_token":1e-5}}`))
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/api.json", http.StatusFound)
	}))
	defer redirSrv.Close()

	res, err := UpdateStatuslinePrices(home, PricesUpdateOptions{URL: redirSrv.URL + "/start.json"})
	if err != nil {
		t.Fatalf("expected loopback http -> loopback http redirect to succeed, got: %v", err)
	}
	if res.UpdatedModels != 1 {
		t.Fatalf("UpdatedModels = %d, want 1", res.UpdatedModels)
	}
}
