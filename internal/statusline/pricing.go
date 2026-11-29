package statusline

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxPricesReadBytes = 10 * 1024 * 1024
	maxAliasDepth      = 5
)

// ModelTariff holds USD pricing per 1,000,000 tokens for a model.
type ModelTariff struct {
	InputPer1M      float64 `json:"inputPer1M"`
	OutputPer1M     float64 `json:"outputPer1M"`
	CacheReadPer1M  float64 `json:"cacheReadPer1M,omitempty"`
	CacheWritePer1M float64 `json:"cacheWritePer1M,omitempty"`
}

// PricesFile represents ~/.gemini/antigravity-cli/odd-agy-prices.json.
type PricesFile struct {
	SchemaVersion int                    `json:"schemaVersion"`
	UpdatedAt     string                 `json:"updatedAt,omitempty"`
	Source        string                 `json:"source,omitempty"`
	Aliases       map[string]string      `json:"aliases,omitempty"`
	Prices        map[string]ModelTariff `json:"prices,omitempty"`
	Catalog       map[string]ModelTariff `json:"catalog,omitempty"`
}

// PricesFilePath returns the path to <homeDir>/.gemini/antigravity-cli/odd-agy-prices.json.
func PricesFilePath(homeDir string) string {
	return filepath.Join(homeDir, ".gemini", "antigravity-cli", "odd-agy-prices.json")
}

// DefaultPricesConfig returns schemaVersion 1 starter aliases and built-in model tariffs.
func DefaultPricesConfig() PricesFile {
	return PricesFile{
		SchemaVersion: 1,
		Source:        "builtin",
		Aliases: map[string]string{
			// Antigravity / Gemini model aliases
			"gemini 4 neon":     "gemini-2.5-pro",
			"gemini-4-neon":     "gemini-2.5-pro",
			"gemini 4 hydrogen": "gemini-2.5-pro",
			"gemini-4-hydrogen": "gemini-2.5-pro",
			"gemini 4 argon":    "gemini-2.5-flash",
			"gemini-4-argon":    "gemini-2.5-flash",
			"gemini 4 flash":    "gemini-2.5-flash",
			"gemini-4-flash":    "gemini-2.5-flash",
			"gemini 3.8 flash":  "gemini-2.5-flash",
			"gemini-3.8-flash":  "gemini-2.5-flash",
			"gemini 3.5 pro":    "gemini-2.5-pro",
			"gemini-3.5-pro":    "gemini-2.5-pro",
			"gemini 3 pro":      "gemini-2.5-pro",
			"gemini-3-pro":      "gemini-2.5-pro",
			"gemini 2.5 pro":    "gemini-2.5-pro",
			"gemini 2.5 flash":  "gemini-2.5-flash",
			"gemini 2.0 flash":  "gemini-2.0-flash",
			// Claude model aliases
			"claude opus 4":     "claude-opus-4",
			"claude opus 4.1":   "claude-opus-4",
			"claude opus 4.5":   "claude-opus-4",
			"claude opus 4.6":   "claude-opus-4",
			"claude opus 5.5":   "claude-opus-4",
			"claude-opus-4-1":   "claude-opus-4",
			"claude-opus-4-5":   "claude-opus-4",
			"claude-opus-4-6":   "claude-opus-4",
			"claude-opus-5-5":   "claude-opus-4",
			"claude sonnet 4":   "claude-sonnet-4",
			"claude sonnet 4.5": "claude-sonnet-4",
			"claude sonnet 4.6": "claude-sonnet-4",
			"claude-sonnet-4-5": "claude-sonnet-4",
			"claude-sonnet-4-6": "claude-sonnet-4",
			"claude haiku 3.5":  "claude-haiku-3.5",
			"claude haiku 4.5":  "claude-haiku-3.5",
			"claude-haiku-4-5":  "claude-haiku-3.5",
			"claude 3.5 sonnet": "claude-sonnet-4",
			"claude 3.5 haiku":  "claude-haiku-3.5",
			// DeepSeek / OpenAI aliases
			"deepseek-v3": "deepseek-chat",
			"deepseek-r1": "deepseek-reasoner",
			"gpt-5":       "gpt-4.1",
		},
		Prices: map[string]ModelTariff{},
		Catalog: map[string]ModelTariff{
			"gemini-2.5-pro":    {InputPer1M: 1.25, OutputPer1M: 10.00, CacheReadPer1M: 0.31},
			"gemini-2.5-flash":  {InputPer1M: 0.30, OutputPer1M: 2.50, CacheReadPer1M: 0.075},
			"gemini-2.0-flash":  {InputPer1M: 0.10, OutputPer1M: 0.40, CacheReadPer1M: 0.025},
			"gemini-1.5-pro":    {InputPer1M: 1.25, OutputPer1M: 5.00, CacheReadPer1M: 0.3125},
			"gemini-1.5-flash":  {InputPer1M: 0.075, OutputPer1M: 0.30, CacheReadPer1M: 0.01875},
			"claude-opus-4":     {InputPer1M: 15.00, OutputPer1M: 75.00, CacheReadPer1M: 1.50, CacheWritePer1M: 18.75},
			"claude-sonnet-4":   {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75},
			"claude-haiku-3.5":  {InputPer1M: 0.80, OutputPer1M: 4.00, CacheReadPer1M: 0.08, CacheWritePer1M: 1.00},
			"claude-3-5-haiku":  {InputPer1M: 0.80, OutputPer1M: 4.00, CacheReadPer1M: 0.08, CacheWritePer1M: 1.00},
			"claude-3-5-sonnet": {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75},
			"deepseek-chat":     {InputPer1M: 0.27, OutputPer1M: 1.10, CacheReadPer1M: 0.07},
			"deepseek-reasoner": {InputPer1M: 0.55, OutputPer1M: 2.19, CacheReadPer1M: 0.14},
			"gpt-4o":            {InputPer1M: 2.50, OutputPer1M: 10.00, CacheReadPer1M: 1.25},
			"gpt-4o-mini":       {InputPer1M: 0.15, OutputPer1M: 0.60, CacheReadPer1M: 0.075},
			"gpt-4.1":           {InputPer1M: 2.00, OutputPer1M: 8.00, CacheReadPer1M: 0.50},
			"gpt-4.1-mini":      {InputPer1M: 0.40, OutputPer1M: 1.60, CacheReadPer1M: 0.10},
			"o3":                {InputPer1M: 2.00, OutputPer1M: 8.00, CacheReadPer1M: 0.50},
			"o3-mini":           {InputPer1M: 1.10, OutputPer1M: 4.40, CacheReadPer1M: 0.55},
			"o4-mini":           {InputPer1M: 1.10, OutputPer1M: 4.40, CacheReadPer1M: 0.275},
		},
	}
}

// NormalizeModelKey lowercases, trims, strips trailing parenthetical effort/variant
// suffixes repeatedly, and collapses internal whitespace.
func NormalizeModelKey(raw string) string {
	s := strings.ToLower(strings.TrimSpace(sanitizeText(raw)))
	if s == "" {
		return ""
	}
	for {
		s = strings.TrimSpace(s)
		if !strings.HasSuffix(s, ")") {
			break
		}
		idx := strings.LastIndexByte(s, '(')
		if idx <= 0 {
			break
		}
		prefix := strings.TrimSpace(s[:idx])
		if prefix == "" {
			break
		}
		s = prefix
	}
	return strings.Join(strings.Fields(s), " ")
}

// EstimateCostUSD returns the session cost in USD.
// Authoritative payload cost (> 0 and finite) takes precedence; otherwise it estimates
// offline from context_window tokens and local/built-in pricing tables.
func EstimateCostUSD(p Payload, homeDir string) (usd float64, estimated bool, ok bool) {
	if p.Cost != nil && isFinitePositive(p.Cost.TotalUSD) {
		return p.Cost.TotalUSD, p.Cost.Estimated, true
	}
	if p.ContextWindow == nil || p.Model == nil {
		return 0, false, false
	}

	cw := p.ContextWindow
	totalIn := clampNonNegInt64(cw.TotalInputTokens)
	totalOut := clampNonNegInt64(cw.TotalOutputTokens)

	var (
		useCurrentUsage bool
		curIn           int64
		curOut          int64
		curCacheWrite   int64
		curCacheRead    int64
	)

	if totalIn == 0 && totalOut == 0 {
		if cw.CurrentUsage == nil {
			return 0, false, false
		}
		curIn = clampNonNegInt64(cw.CurrentUsage.InputTokens)
		curOut = clampNonNegInt64(cw.CurrentUsage.OutputTokens)
		curCacheWrite = clampNonNegInt64(cw.CurrentUsage.CacheCreationInputTokens)
		curCacheRead = clampNonNegInt64(cw.CurrentUsage.CacheReadInputTokens)
		if curIn+curOut+curCacheWrite+curCacheRead == 0 {
			return 0, false, false
		}
		useCurrentUsage = true
	}

	tariff, found := resolveModelTariff(p.Model, homeDir)
	if !found || !isValidTariff(tariff) {
		return 0, false, false
	}

	if useCurrentUsage {
		cacheReadRate := tariff.InputPer1M
		if tariff.CacheReadPer1M > 0 {
			cacheReadRate = tariff.CacheReadPer1M
		}
		cacheWriteRate := tariff.InputPer1M
		if tariff.CacheWritePer1M > 0 {
			cacheWriteRate = tariff.CacheWritePer1M
		}
		usd = (float64(curIn)*tariff.InputPer1M +
			float64(curCacheRead)*cacheReadRate +
			float64(curCacheWrite)*cacheWriteRate +
			float64(curOut)*tariff.OutputPer1M) / 1_000_000.0
	} else {
		usd = (float64(totalIn)*tariff.InputPer1M + float64(totalOut)*tariff.OutputPer1M) / 1_000_000.0
	}

	if !isFinitePositive(usd) {
		return 0, false, false
	}
	return usd, true, true
}

func resolveModelTariff(m *ModelInfo, homeDir string) (ModelTariff, bool) {
	if m == nil {
		return ModelTariff{}, false
	}
	builtin := DefaultPricesConfig()
	userFile, hasUser := loadUserPricesFile(homeDir)

	userAliases := normalizeAliasesMap(userFile.Aliases)
	builtinAliases := normalizeAliasesMap(builtin.Aliases)
	userPrices := normalizeTariffMap(userFile.Prices)
	userCatalog := normalizeTariffMap(userFile.Catalog)
	builtinCatalog := normalizeTariffMap(builtin.Catalog)

	for _, raw := range []string{m.ID, m.DisplayName} {
		norm := NormalizeModelKey(raw)
		if norm == "" {
			continue
		}
		if hasUser {
			if tr, ok := lookupTariffExact(userPrices, norm); ok {
				return tr, true
			}
		}

		resolved, cycled := resolveAliasChain(norm, userAliases, builtinAliases, maxAliasDepth)
		if cycled {
			continue
		}

		if hasUser {
			if tr, ok := lookupTariffWithFallback(userPrices, resolved); ok {
				return tr, true
			}
			if tr, ok := lookupTariffWithFallback(userCatalog, resolved); ok {
				return tr, true
			}
		}
		if tr, ok := lookupTariffWithFallback(builtinCatalog, resolved); ok {
			return tr, true
		}
	}
	return ModelTariff{}, false
}

func loadUserPricesFile(homeDir string) (PricesFile, bool) {
	if strings.TrimSpace(homeDir) == "" {
		return PricesFile{}, false
	}
	geminiDir := filepath.Join(homeDir, ".gemini")
	if info, err := os.Lstat(geminiDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return PricesFile{}, false
	}
	agDir := filepath.Join(geminiDir, "antigravity-cli")
	if info, err := os.Lstat(agDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return PricesFile{}, false
	}
	pPath := PricesFilePath(homeDir)
	if info, err := os.Lstat(pPath); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return PricesFile{}, false
	}
	data, err := readBoundedFile(pPath, maxPricesReadBytes)
	if err != nil || len(data) == 0 {
		return PricesFile{}, false
	}
	var pf PricesFile
	if err := json.Unmarshal(data, &pf); err != nil {
		return PricesFile{}, false
	}
	return pf, true
}

func resolveAliasChain(start string, userAliases, builtinAliases map[string]string, maxDepth int) (string, bool) {
	cur := start
	visited := map[string]struct{}{cur: {}}
	for depth := 0; depth < maxDepth; depth++ {
		next, ok := lookupAlias(userAliases, cur)
		if !ok {
			next, ok = lookupAlias(builtinAliases, cur)
		}
		if !ok {
			return cur, false
		}
		nextNorm := NormalizeModelKey(next)
		if nextNorm == "" || nextNorm == cur {
			return cur, false
		}
		if _, seen := visited[nextNorm]; seen {
			return "", true
		}
		visited[nextNorm] = struct{}{}
		cur = nextNorm
	}
	// If maxDepth hops all resolved to further aliases, treat as cycle/runaway chain.
	if _, ok := lookupAlias(userAliases, cur); ok {
		return "", true
	}
	if _, ok := lookupAlias(builtinAliases, cur); ok {
		return "", true
	}
	return cur, false
}

func lookupAlias(aliases map[string]string, key string) (string, bool) {
	if len(aliases) == 0 {
		return "", false
	}
	for _, cand := range exactCandidates(key) {
		if target, ok := aliases[cand]; ok && strings.TrimSpace(target) != "" {
			return target, true
		}
	}
	return "", false
}

func lookupTariffExact(m map[string]ModelTariff, key string) (ModelTariff, bool) {
	if len(m) == 0 {
		return ModelTariff{}, false
	}
	for _, cand := range exactCandidates(key) {
		if tr, ok := m[cand]; ok && isValidTariff(tr) {
			return tr, true
		}
	}
	return ModelTariff{}, false
}

func lookupTariffWithFallback(m map[string]ModelTariff, key string) (ModelTariff, bool) {
	if tr, ok := lookupTariffExact(m, key); ok {
		return tr, true
	}
	for _, cand := range prefixFallbacks(key) {
		if tr, ok := m[cand]; ok && isValidTariff(tr) {
			return tr, true
		}
	}
	return ModelTariff{}, false
}

func exactCandidates(key string) []string {
	out := make([]string, 0, 8)
	seen := make(map[string]struct{}, 8)
	add := func(s string) {
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}

	addVariants := func(base string) {
		add(base)
		hyphenSpace := strings.NewReplacer(" ", "-", "_", "-").Replace(base)
		add(hyphenSpace)
		hyphenAll := strings.NewReplacer(" ", "-", "_", "-", ".", "-").Replace(base)
		add(hyphenAll)
		spaced := strings.NewReplacer("-", " ", "_", " ").Replace(base)
		add(spaced)
	}

	addVariants(key)
	if idx := strings.LastIndexByte(key, '/'); idx >= 0 && idx+1 < len(key) {
		addVariants(strings.TrimSpace(key[idx+1:]))
	}
	return out
}

func prefixFallbacks(key string) []string {
	exact := exactCandidates(key)
	out := make([]string, 0, 8)
	seen := make(map[string]struct{}, 8)
	for _, e := range exact {
		seen[e] = struct{}{}
	}
	for _, e := range exact {
		cur := e
		for {
			idx := strings.LastIndexByte(cur, '-')
			if idx <= 0 {
				break
			}
			cur = cur[:idx]
			if _, ok := seen[cur]; !ok {
				seen[cur] = struct{}{}
				out = append(out, cur)
			}
		}
	}
	return out
}

func normalizeAliasesMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		nk := NormalizeModelKey(k)
		nv := NormalizeModelKey(v)
		if nk != "" && nv != "" {
			out[nk] = nv
		}
	}
	return out
}

func normalizeTariffMap(in map[string]ModelTariff) map[string]ModelTariff {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]ModelTariff, len(in))
	for k, v := range in {
		nk := NormalizeModelKey(k)
		if nk != "" {
			out[nk] = v
		}
	}
	return out
}

func isValidTariff(t ModelTariff) bool {
	return isFiniteNonNeg(t.InputPer1M) &&
		isFiniteNonNeg(t.OutputPer1M) &&
		isFiniteNonNeg(t.CacheReadPer1M) &&
		isFiniteNonNeg(t.CacheWritePer1M)
}

func isFiniteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func isFinitePositive(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

func clampNonNegInt64(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}
