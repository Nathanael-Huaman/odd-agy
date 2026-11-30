package installer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Nathanael-Huaman/odd-agy/internal/statusline"
)

const (
	// DefaultPricesCatalogURL is the primary public pricing catalog endpoint (models.dev).
	DefaultPricesCatalogURL = "https://models.dev/api.json"
	// FallbackPricesCatalogURL is the fallback public pricing catalog endpoint (LiteLLM).
	FallbackPricesCatalogURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

	maxPricesCatalogBytes = 10 * 1024 * 1024
	defaultHTTPTimeout    = 10 * time.Second
)

// PricesUpdateOptions configures UpdateStatuslinePrices.
type PricesUpdateOptions struct {
	URL        string
	File       string
	HTTPClient *http.Client
}

// PricesUpdateResult summarizes an InitStatuslinePrices or UpdateStatuslinePrices operation.
type PricesUpdateResult struct {
	Path               string
	BackupPath         string
	Source             string
	UpdatedModels      int
	TotalCatalogModels int
	UserOverrides      int
	Aliases            int
}

// InitStatuslinePrices initializes or refreshes defaults in
// <homeDir>/.gemini/antigravity-cli/odd-agy-prices.json while preserving any
// user-edited overrides, aliases, and catalog entries, writing a 0600 backup
// before modifying an existing file.
func InitStatuslinePrices(homeDir string) (PricesUpdateResult, error) {
	hd := resolveHomeDir(homeDir)
	if hd == "" {
		return PricesUpdateResult{}, errors.New("home directory unavailable")
	}
	if err := checkStatuslinePricesSymlinks(hd); err != nil {
		return PricesUpdateResult{}, err
	}
	targetPath := statusline.PricesFilePath(hd)

	pf, origBytes, exists, err := readExistingPricesFile(targetPath)
	if err != nil {
		return PricesUpdateResult{}, err
	}

	seedPricesDefaults(&pf)
	pf.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if strings.TrimSpace(pf.Source) == "" {
		pf.Source = "builtin"
	}

	var backupPath string
	if exists {
		backupPath, err = allocateSettingsBackupPath(targetPath)
		if err != nil {
			return PricesUpdateResult{}, err
		}
		if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
			return PricesUpdateResult{}, fmt.Errorf("write backup %s: %w", sanitizePluginDisplay(backupPath), sanitizePathErr(err))
		}
	}

	if err := writeJSONAtomic(targetPath, pf, 0o600); err != nil {
		return PricesUpdateResult{}, err
	}

	return PricesUpdateResult{
		Path:               targetPath,
		BackupPath:         backupPath,
		Source:             pf.Source,
		TotalCatalogModels: len(pf.Catalog),
		UserOverrides:      len(pf.Prices),
		Aliases:            len(pf.Aliases),
	}, nil
}

// UpdateStatuslinePrices fetches or reads a pricing catalog, parses and filters
// valid model tariffs, merges them into odd-agy-prices.json (preserving all
// existing user price overrides and aliases), writes a 0600 backup if the file
// already existed, and persists the result atomically with 0600 permissions.
func UpdateStatuslinePrices(homeDir string, opts PricesUpdateOptions) (PricesUpdateResult, error) {
	rawURL := strings.TrimSpace(opts.URL)
	rawFile := strings.TrimSpace(opts.File)
	if rawURL != "" && rawFile != "" {
		return PricesUpdateResult{}, errors.New("cannot specify both --url and --file")
	}

	hd := resolveHomeDir(homeDir)
	if hd == "" {
		return PricesUpdateResult{}, errors.New("home directory unavailable")
	}
	if err := checkStatuslinePricesSymlinks(hd); err != nil {
		return PricesUpdateResult{}, err
	}
	targetPath := statusline.PricesFilePath(hd)

	pf, origBytes, exists, err := readExistingPricesFile(targetPath)
	if err != nil {
		return PricesUpdateResult{}, err
	}

	var (
		parsed map[string]statusline.ModelTariff
		source string
	)

	switch {
	case rawFile != "":
		raw, err := readBoundedCatalogFile(rawFile)
		if err != nil {
			return PricesUpdateResult{}, err
		}
		parsed, err = ParseCatalogPrices(raw)
		if err != nil {
			return PricesUpdateResult{}, fmt.Errorf("parse catalog %s: %w", sanitizePluginDisplay(rawFile), err)
		}
		source = rawFile

	case rawURL != "":
		if err := validateCatalogURL(rawURL); err != nil {
			return PricesUpdateResult{}, err
		}
		client := buildCatalogHTTPClient(opts.HTTPClient)
		raw, err := fetchCatalogFromURL(client, rawURL)
		if err != nil {
			return PricesUpdateResult{}, err
		}
		parsed, err = ParseCatalogPrices(raw)
		if err != nil {
			return PricesUpdateResult{}, fmt.Errorf("parse catalog from %s: %w", redactCatalogURL(rawURL), err)
		}
		source = redactCatalogURL(rawURL)

	default:
		client := buildCatalogHTTPClient(opts.HTTPClient)
		raw, err := fetchCatalogFromURL(client, DefaultPricesCatalogURL)
		if err == nil {
			parsed, err = ParseCatalogPrices(raw)
			if err == nil {
				source = DefaultPricesCatalogURL
			}
		}
		if err != nil {
			primaryErr := err
			fbRaw, fbErr := fetchCatalogFromURL(client, FallbackPricesCatalogURL)
			if fbErr != nil {
				return PricesUpdateResult{}, fmt.Errorf("fetch default catalog (%v) and fallback (%w)", primaryErr, fbErr)
			}
			parsed, fbErr = ParseCatalogPrices(fbRaw)
			if fbErr != nil {
				return PricesUpdateResult{}, fmt.Errorf("fetch default catalog (%v) and parse fallback (%w)", primaryErr, fbErr)
			}
			source = FallbackPricesCatalogURL
		}
	}

	seedPricesDefaults(&pf)

	// Index existing catalog keys by normalized name so overwritten entries don't
	// leave stale cased duplicates in pf.Catalog.
	existingNormKeys := make(map[string][]string, len(pf.Catalog))
	for k := range pf.Catalog {
		if nk := statusline.NormalizeModelKey(k); nk != "" {
			existingNormKeys[nk] = append(existingNormKeys[nk], k)
		}
	}
	for k, tariff := range parsed {
		for _, oldKey := range existingNormKeys[k] {
			if oldKey != k {
				delete(pf.Catalog, oldKey)
			}
		}
		pf.Catalog[k] = tariff
	}

	pf.SchemaVersion = 1
	pf.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	pf.Source = source

	var backupPath string
	if exists {
		backupPath, err = allocateSettingsBackupPath(targetPath)
		if err != nil {
			return PricesUpdateResult{}, err
		}
		if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
			return PricesUpdateResult{}, fmt.Errorf("write backup %s: %w", sanitizePluginDisplay(backupPath), sanitizePathErr(err))
		}
	}

	if err := writeJSONAtomic(targetPath, pf, 0o600); err != nil {
		return PricesUpdateResult{}, err
	}

	return PricesUpdateResult{
		Path:               targetPath,
		BackupPath:         backupPath,
		Source:             pf.Source,
		UpdatedModels:      len(parsed),
		TotalCatalogModels: len(pf.Catalog),
		UserOverrides:      len(pf.Prices),
		Aliases:            len(pf.Aliases),
	}, nil
}

// ParseCatalogPrices parses model pricing from any of the 3 supported schemas:
//  1. statusline.PricesFile JSON (catalog and/or prices maps)
//  2. models.dev/api.json provider->models->cost schema (USD per 1M tokens)
//  3. LiteLLM model_prices_and_context_window.json schema (per-token * 1_000_000)
func ParseCatalogPrices(raw []byte) (map[string]statusline.ModelTariff, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty catalog payload")
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return nil, fmt.Errorf("invalid catalog JSON: %w", err)
	}
	if top == nil {
		return nil, errors.New("invalid catalog JSON: expected JSON object")
	}

	out := make(map[string]statusline.ModelTariff)

	// 1. statusline.PricesFile schema
	_, hasCatalog := top["catalog"]
	_, hasPrices := top["prices"]
	_, hasSchemaVer := top["schemaVersion"]
	if hasCatalog || hasPrices || hasSchemaVer {
		var pf statusline.PricesFile
		if err := json.Unmarshal(trimmed, &pf); err != nil {
			return nil, fmt.Errorf("parse prices file catalog: %w", err)
		}
		addValidatedTariffMap(out, pf.Catalog)
		addValidatedTariffMap(out, pf.Prices)
		if len(out) == 0 {
			return nil, errors.New("no valid model prices found in catalog")
		}
		return out, nil
	}

	topKeys := make([]string, 0, len(top))
	for k := range top {
		topKeys = append(topKeys, k)
	}
	slices.Sort(topKeys)

	// 2. models.dev/api.json schema
	if modelsDev := parseModelsDevCatalog(top, topKeys); len(modelsDev) > 0 {
		return modelsDev, nil
	}

	// 3. LiteLLM schema
	for _, mk := range topKeys {
		var entry litellmModelEntry
		if err := json.Unmarshal(top[mk], &entry); err != nil {
			continue
		}
		t := statusline.ModelTariff{
			InputPer1M:      entry.InputCostPerToken * 1_000_000.0,
			OutputPer1M:     entry.OutputCostPerToken * 1_000_000.0,
			CacheReadPer1M:  entry.CacheReadInputTokenCost * 1_000_000.0,
			CacheWritePer1M: entry.CacheCreationInputTokenCost * 1_000_000.0,
		}
		addValidatedTariff(out, mk, t)
	}
	if len(out) == 0 {
		return nil, errors.New("no valid model prices found in catalog")
	}
	return out, nil
}

func parseModelsDevCatalog(top map[string]json.RawMessage, topKeys []string) map[string]statusline.ModelTariff {
	// Sort providers lowest-priority first -> highest-priority last so canonical
	// first-party providers deterministically win on model key collisions.
	sortedProviders := append([]string(nil), topKeys...)
	slices.SortStableFunc(sortedProviders, func(a, b string) int {
		ta := modelsDevProviderTier(a)
		tb := modelsDevProviderTier(b)
		if ta != tb {
			// Higher tier number (Tier 2) comes first; Tier 0 comes last (wins).
			if ta > tb {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})

	out := make(map[string]statusline.ModelTariff)
	for _, provKey := range sortedProviders {
		var prov modelsDevProvider
		if err := json.Unmarshal(top[provKey], &prov); err != nil || len(prov.Models) == 0 {
			continue
		}
		modelKeys := make([]string, 0, len(prov.Models))
		for mk := range prov.Models {
			modelKeys = append(modelKeys, mk)
		}
		slices.Sort(modelKeys)
		for _, mk := range modelKeys {
			entry := prov.Models[mk]
			if entry.Cost == nil {
				continue
			}
			t := statusline.ModelTariff{
				InputPer1M:      entry.Cost.Input,
				OutputPer1M:     entry.Cost.Output,
				CacheReadPer1M:  firstFloatPtr(entry.Cost.CacheReadSnake, entry.Cost.CacheReadCamel),
				CacheWritePer1M: firstFloatPtr(entry.Cost.CacheWriteSnake, entry.Cost.CacheWriteCamel),
			}
			addValidatedTariff(out, mk, t)
		}
	}
	return out
}

func modelsDevProviderTier(providerKey string) int {
	switch strings.ToLower(strings.TrimSpace(providerKey)) {
	case "google", "anthropic", "openai", "deepseek", "xai", "mistral", "cohere":
		return 0
	case "google-vertex", "google-ai-studio", "vertex-anthropic":
		return 1
	default:
		return 2
	}
}

type modelsDevProvider struct {
	Models map[string]modelsDevModel `json:"models"`
}

type modelsDevModel struct {
	Cost *modelsDevCost `json:"cost"`
}

type modelsDevCost struct {
	Input           float64  `json:"input"`
	Output          float64  `json:"output"`
	CacheReadSnake  *float64 `json:"cache_read"`
	CacheReadCamel  *float64 `json:"cacheRead"`
	CacheWriteSnake *float64 `json:"cache_write"`
	CacheWriteCamel *float64 `json:"cacheWrite"`
}

type litellmModelEntry struct {
	InputCostPerToken           float64 `json:"input_cost_per_token"`
	OutputCostPerToken          float64 `json:"output_cost_per_token"`
	CacheReadInputTokenCost     float64 `json:"cache_read_input_token_cost"`
	CacheCreationInputTokenCost float64 `json:"cache_creation_input_token_cost"`
}

func firstFloatPtr(ptrs ...*float64) float64 {
	for _, p := range ptrs {
		if p != nil {
			return *p
		}
	}
	return 0
}

func addValidatedTariffMap(dst map[string]statusline.ModelTariff, src map[string]statusline.ModelTariff) {
	if len(src) == 0 {
		return
	}
	keys := make([]string, 0, len(src))
	for k := range src {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		addValidatedTariff(dst, k, src[k])
	}
}

func addValidatedTariff(dst map[string]statusline.ModelTariff, rawKey string, t statusline.ModelTariff) {
	norm := statusline.NormalizeModelKey(rawKey)
	if norm == "" || !isValidCatalogTariff(t) {
		return
	}
	dst[norm] = t
}

func isValidCatalogTariff(t statusline.ModelTariff) bool {
	if !isFiniteNonNegFloat(t.InputPer1M) ||
		!isFiniteNonNegFloat(t.OutputPer1M) ||
		!isFiniteNonNegFloat(t.CacheReadPer1M) ||
		!isFiniteNonNegFloat(t.CacheWritePer1M) {
		return false
	}
	return t.InputPer1M > 0 || t.OutputPer1M > 0
}

func isFiniteNonNegFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func checkStatuslinePricesSymlinks(hd string) error {
	return checkGlobalFilePathSymlinks(hd, ".gemini", "antigravity-cli", "odd-agy-prices.json")
}

func readExistingPricesFile(targetPath string) (statusline.PricesFile, []byte, bool, error) {
	safePath := sanitizePluginDisplay(targetPath)
	info, err := os.Lstat(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return statusline.PricesFile{}, nil, false, nil
		}
		return statusline.PricesFile{}, nil, false, fmt.Errorf("stat %s: %w", safePath, sanitizePathErr(err))
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return statusline.PricesFile{}, nil, false, fmt.Errorf("%s: symlink is not allowed", safePath)
	}
	if !info.Mode().IsRegular() {
		return statusline.PricesFile{}, nil, false, fmt.Errorf("%s: expected regular file", safePath)
	}

	f, err := os.Open(targetPath)
	if err != nil {
		return statusline.PricesFile{}, nil, false, fmt.Errorf("open %s: %w", safePath, sanitizePathErr(err))
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxPricesCatalogBytes+1))
	if err != nil {
		return statusline.PricesFile{}, nil, false, fmt.Errorf("read %s: %w", safePath, sanitizePathErr(err))
	}
	if len(data) > maxPricesCatalogBytes {
		return statusline.PricesFile{}, nil, false, fmt.Errorf("%s: exceeds maximum size of %d bytes", safePath, maxPricesCatalogBytes)
	}

	var objCheck map[string]any
	if err := json.Unmarshal(data, &objCheck); err != nil {
		return statusline.PricesFile{}, nil, true, fmt.Errorf("parse %s: %w", safePath, sanitizeDisplayErr(err))
	}
	if objCheck == nil {
		return statusline.PricesFile{}, nil, true, fmt.Errorf("parse %s: expected JSON object, got null", safePath)
	}

	var pf statusline.PricesFile
	if err := json.Unmarshal(data, &pf); err != nil {
		return statusline.PricesFile{}, nil, true, fmt.Errorf("parse %s: %w", safePath, sanitizeDisplayErr(err))
	}
	return pf, data, true, nil
}

func seedPricesDefaults(pf *statusline.PricesFile) {
	defaults := statusline.DefaultPricesConfig()
	pf.SchemaVersion = 1

	if pf.Aliases == nil {
		pf.Aliases = make(map[string]string, len(defaults.Aliases))
	}
	legacyAliases := statusline.LegacyDefaultAliases()
	for k, v := range pf.Aliases {
		nk := statusline.NormalizeModelKey(k)
		legacyTarget, isLegacy := legacyAliases[k]
		if !isLegacy && nk != "" {
			legacyTarget, isLegacy = legacyAliases[nk]
		}
		if isLegacy && statusline.NormalizeModelKey(v) == statusline.NormalizeModelKey(legacyTarget) {
			delete(pf.Aliases, k)
		}
	}

	existingAliases := make(map[string]struct{}, len(pf.Aliases))
	for k := range pf.Aliases {
		if nk := statusline.NormalizeModelKey(k); nk != "" {
			existingAliases[nk] = struct{}{}
		}
	}
	for k, v := range defaults.Aliases {
		if _, exists := pf.Aliases[k]; exists {
			continue
		}
		if nk := statusline.NormalizeModelKey(k); nk != "" {
			if _, exists := existingAliases[nk]; exists {
				continue
			}
		}
		pf.Aliases[k] = v
	}

	if pf.Prices == nil {
		pf.Prices = make(map[string]statusline.ModelTariff)
	}

	if pf.Catalog == nil {
		pf.Catalog = make(map[string]statusline.ModelTariff, len(defaults.Catalog))
	}
	existingCatalog := make(map[string]struct{}, len(pf.Catalog))
	for k := range pf.Catalog {
		if nk := statusline.NormalizeModelKey(k); nk != "" {
			existingCatalog[nk] = struct{}{}
		}
	}
	for k, v := range defaults.Catalog {
		if _, exists := pf.Catalog[k]; exists {
			continue
		}
		if nk := statusline.NormalizeModelKey(k); nk != "" {
			if _, exists := existingCatalog[nk]; exists {
				continue
			}
		}
		pf.Catalog[k] = v
	}
}

func readBoundedCatalogFile(filePath string) ([]byte, error) {
	safePath := sanitizePluginDisplay(filePath)
	info, err := os.Lstat(filePath)
	if err != nil {
		return nil, fmt.Errorf("stat catalog file %s: %w", safePath, sanitizePathErr(err))
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("catalog file %s: symlink is not allowed", safePath)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("catalog file %s: expected file, got directory", safePath)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("catalog file %s: expected regular file", safePath)
	}

	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open catalog file %s: %w", safePath, sanitizePathErr(err))
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxPricesCatalogBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read catalog file %s: %w", safePath, sanitizePathErr(err))
	}
	if len(data) > maxPricesCatalogBytes {
		return nil, fmt.Errorf("catalog file %s exceeds maximum size of %d bytes", safePath, maxPricesCatalogBytes)
	}
	return data, nil
}

func validateCatalogURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid catalog URL: %w", redactFetchError(err))
	}
	if u.Host == "" {
		return fmt.Errorf("invalid catalog URL %q: missing host", redactCatalogURL(rawURL))
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return nil
	}
	if scheme == "http" {
		host := strings.ToLower(u.Hostname())
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			return nil
		}
	}
	return fmt.Errorf("disallowed catalog URL %q: requires https:// (or http:// on localhost/127.0.0.1/[::1])", redactCatalogURL(rawURL))
}

func redactCatalogURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		cleaned := sanitizePluginDisplay(rawURL)
		if u2, err2 := url.Parse(cleaned); err2 == nil {
			u = u2
			err = nil
		} else {
			return redactUnparsedURL(cleaned)
		}
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return sanitizePluginDisplay(u.String())
}

func redactUnparsedURL(cleaned string) string {
	if idx := strings.IndexAny(cleaned, "?#"); idx >= 0 {
		cleaned = cleaned[:idx]
	}
	if schemeIdx := strings.Index(cleaned, "://"); schemeIdx >= 0 {
		rest := cleaned[schemeIdx+3:]
		slashIdx := strings.IndexByte(rest, '/')
		authority := rest
		suffix := ""
		if slashIdx >= 0 {
			authority = rest[:slashIdx]
			suffix = rest[slashIdx:]
		}
		if atIdx := strings.LastIndexByte(authority, '@'); atIdx >= 0 {
			authority = authority[atIdx+1:]
		}
		cleaned = cleaned[:schemeIdx+3] + authority + suffix
	}
	return cleaned
}

type sanitizedDisplayError struct {
	msg string
	err error
}

func (e *sanitizedDisplayError) Error() string { return e.msg }
func (e *sanitizedDisplayError) Unwrap() error { return e.err }

func sanitizeDisplayErr(err error) error {
	if err == nil {
		return nil
	}
	clean := sanitizePluginDisplay(err.Error())
	if clean == err.Error() {
		return err
	}
	return &sanitizedDisplayError{msg: clean, err: err}
}

func sanitizePathErr(err error) error {
	if err == nil {
		return nil
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		if pe.Err == nil {
			return errors.New("unknown path error")
		}
		return sanitizeDisplayErr(pe.Err)
	}
	return errors.New(sanitizePluginDisplay(err.Error()))
}

func redactFetchError(err error) error {
	if err == nil {
		return nil
	}
	if ue, ok := err.(*url.Error); ok {
		return &url.Error{
			Op:  sanitizePluginDisplay(ue.Op),
			URL: redactCatalogURL(ue.URL),
			Err: sanitizeFetchSubErr(ue.Err),
		}
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		redactedUE := redactFetchError(ue)
		msg := strings.ReplaceAll(err.Error(), ue.Error(), redactedUE.Error())
		return errors.New(redactURLsInText(sanitizePluginDisplay(msg)))
	}
	return &sanitizedDisplayError{
		msg: redactURLsInText(sanitizePluginDisplay(err.Error())),
		err: err,
	}
}

func sanitizeFetchSubErr(err error) error {
	if err == nil {
		return nil
	}
	if ue, ok := err.(*url.Error); ok {
		return redactFetchError(ue)
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		redactedUE := redactFetchError(ue)
		msg := strings.ReplaceAll(err.Error(), ue.Error(), redactedUE.Error())
		return errors.New(redactURLsInText(sanitizePluginDisplay(msg)))
	}
	cleanMsg := redactURLsInText(sanitizePluginDisplay(err.Error()))
	if cleanMsg == err.Error() {
		return err
	}
	return &sanitizedDisplayError{
		msg: cleanMsg,
		err: err,
	}
}

func redactURLsInText(s string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		httpIdx := strings.Index(s[i:], "http://")
		httpsIdx := strings.Index(s[i:], "https://")
		idx := -1
		if httpIdx >= 0 && httpsIdx >= 0 {
			if httpIdx < httpsIdx {
				idx = httpIdx
			} else {
				idx = httpsIdx
			}
		} else if httpIdx >= 0 {
			idx = httpIdx
		} else {
			idx = httpsIdx
		}
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+idx])
		start := i + idx
		end := start
		for end < len(s) {
			c := s[end]
			if c <= ' ' || c == '"' || c == '\'' || c == ')' || c == ']' || c == '>' || c == ',' {
				break
			}
			end++
		}
		candidate := s[start:end]
		suffix := ""
		for len(candidate) > 0 {
			last := candidate[len(candidate)-1]
			if last == ':' || last == '.' || last == ';' {
				suffix = string(last) + suffix
				candidate = candidate[:len(candidate)-1]
			} else {
				break
			}
		}
		if u, err := url.Parse(candidate); err == nil && (u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "") {
			b.WriteString(redactCatalogURL(candidate))
		} else if err != nil && (strings.Contains(candidate, "@") || strings.ContainsAny(candidate, "?#")) {
			b.WriteString(redactCatalogURL(candidate))
		} else {
			b.WriteString(candidate)
		}
		b.WriteString(suffix)
		i = end
	}
	return b.String()
}

func buildCatalogHTTPClient(base *http.Client) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	} else {
		client = http.Client{Timeout: defaultHTTPTimeout}
	}
	origCheckRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := validateCatalogURL(req.URL.String()); err != nil {
			return err
		}
		if len(via) > 0 && via[0] != nil && via[0].URL != nil {
			initScheme := strings.ToLower(via[0].URL.Scheme)
			targetScheme := strings.ToLower(req.URL.Scheme)
			if initScheme == "https" && targetScheme != "https" {
				return fmt.Errorf("disallowed redirect downgrade from https:// to %s:// (%s)", targetScheme, redactCatalogURL(req.URL.String()))
			}
		}
		if origCheckRedirect != nil {
			return origCheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &client
}

func fetchCatalogFromURL(client *http.Client, rawURL string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request for %s: %w", redactCatalogURL(rawURL), redactFetchError(err))
	}
	req.Header.Set("User-Agent", "odd-agy")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", redactCatalogURL(rawURL), redactFetchError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("fetch %s: HTTP %d", redactCatalogURL(rawURL), resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPricesCatalogBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", redactCatalogURL(rawURL), redactFetchError(err))
	}
	if len(body) > maxPricesCatalogBytes {
		return nil, fmt.Errorf("catalog response from %s exceeds maximum size of %d bytes", redactCatalogURL(rawURL), maxPricesCatalogBytes)
	}
	return body, nil
}
