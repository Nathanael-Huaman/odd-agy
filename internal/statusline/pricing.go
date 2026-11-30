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

// ResolvedPrice describes a matched pricing tariff and where it was resolved from.
type ResolvedPrice struct {
	ModelKey string
	Source   string // "override", "catalog", or "builtin"
	Tariff   ModelTariff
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

// LegacyDefaultAliases returns the stale cross-generation aliases previously seeded
// by DefaultPricesConfig so installer commands can migrate them cleanly without
// touching genuine custom user aliases.
func LegacyDefaultAliases() map[string]string {
	return map[string]string{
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
		"claude opus 4.1":   "claude-opus-4",
		"claude opus 4.5":   "claude-opus-4",
		"claude opus 4.6":   "claude-opus-4",
		"claude opus 5.5":   "claude-opus-4",
		"claude-opus-4-1":   "claude-opus-4",
		"claude-opus-4-5":   "claude-opus-4",
		"claude-opus-4-6":   "claude-opus-4",
		"claude-opus-5-5":   "claude-opus-4",
		"claude sonnet 4.5": "claude-sonnet-4",
		"claude sonnet 4.6": "claude-sonnet-4",
		"claude-sonnet-4-5": "claude-sonnet-4",
		"claude-sonnet-4-6": "claude-sonnet-4",
		"claude haiku 4.5":  "claude-haiku-3.5",
		"claude-haiku-4-5":  "claude-haiku-3.5",
		"claude 3.5 sonnet": "claude-sonnet-4",
		"gpt-5":             "gpt-4.1",
	}
}

// DefaultPricesConfig returns schemaVersion 1 exact canonical aliases and verified built-in model tariffs.
func DefaultPricesConfig() PricesFile {
	return PricesFile{
		SchemaVersion: 1,
		Source:        "builtin",
		Aliases: map[string]string{
			// Gemini display-name -> exact canonical ID
			"gemini 4 neon":        "gemini-4-neon",
			"gemini 4 hydrogen":    "gemini-4-hydrogen",
			"gemini 4 argon":       "gemini-4-argon",
			"gemini 4 carbon":      "gemini-4-carbon",
			"gemini 3.8 flash":     "gemini-3.8-flash",
			"gemini 3.7 flash":     "gemini-3.7-flash",
			"gemini 3.6 flash":     "gemini-3.6-flash",
			"gemini 3.5 flash":     "gemini-3.5-flash",
			"gemini 3.5 flash lite": "gemini-3.5-flash-lite",
			"gemini 3.1 pro preview": "gemini-3.1-pro-preview",
			"gemini 3.1 flash lite":  "gemini-3.1-flash-lite",
			"gemini 3 flash preview": "gemini-3-flash-preview",
			"gemini 2.5 pro":       "gemini-2.5-pro",
			"gemini 2.5 flash":     "gemini-2.5-flash",
			"gemini 2.0 flash":     "gemini-2.0-flash",
			// Claude display-name -> exact canonical ID
			"claude opus 5.5":   "claude-opus-5-5",
			"claude opus 5":     "claude-opus-5",
			"claude opus 4.8":   "claude-opus-4-8",
			"claude opus 4.7":   "claude-opus-4-7",
			"claude opus 4.6":   "claude-opus-4-6",
			"claude opus 4.5":   "claude-opus-4-5",
			"claude opus 4":     "claude-opus-4",
			"claude sonnet 5.5": "claude-sonnet-5-5",
			"claude sonnet 5":   "claude-sonnet-5",
			"claude sonnet 4.6": "claude-sonnet-4-6",
			"claude sonnet 4.5": "claude-sonnet-4-5",
			"claude sonnet 4":   "claude-sonnet-4",
			"claude haiku 5.5":  "claude-haiku-5-5",
			"claude haiku 4.5":  "claude-haiku-4-5",
			"claude haiku 3.5":  "claude-haiku-3.5",
			"claude 3.5 sonnet": "claude-3-5-sonnet",
			"claude 3.5 haiku":  "claude-3-5-haiku",
			// DeepSeek display-name / API-name -> exact canonical ID
			"deepseek v4 pro":   "deepseek-v4-pro",
			"deepseek v4 flash": "deepseek-v4-flash",
			"deepseek flash":    "deepseek-flash",
			"deepseek-v3":       "deepseek-chat",
			"deepseek-r1":       "deepseek-reasoner",
		},
		Prices: map[string]ModelTariff{},
		Catalog: map[string]ModelTariff{
			"gemini-4-neon":          {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.15},
			"gemini-4-hydrogen":      {InputPer1M: 1.50, OutputPer1M: 7.50, CacheReadPer1M: 0.075},
			"gemini-4-argon":         {InputPer1M: 2.00, OutputPer1M: 10.00, CacheReadPer1M: 0.10},
			"gemini-4-carbon":        {InputPer1M: 2.00, OutputPer1M: 10.00, CacheReadPer1M: 0.10},
			"gemini-3.8-flash":       {InputPer1M: 0.75, OutputPer1M: 3.75, CacheReadPer1M: 0.075},
			"gemini-3.7-flash":       {InputPer1M: 0.75, OutputPer1M: 3.75, CacheReadPer1M: 0.075},
			"gemini-3.6-flash":       {InputPer1M: 0.75, OutputPer1M: 3.75, CacheReadPer1M: 0.075},
			"gemini-3.5-flash":       {InputPer1M: 1.50, OutputPer1M: 9.00, CacheReadPer1M: 0.15},
			"gemini-3.5-flash-lite":  {InputPer1M: 0.30, OutputPer1M: 2.50, CacheReadPer1M: 0.03},
			"gemini-3.1-pro-preview": {InputPer1M: 2.00, OutputPer1M: 12.00, CacheReadPer1M: 0.20},
			"gemini-3.1-flash-lite":  {InputPer1M: 0.25, OutputPer1M: 1.50, CacheReadPer1M: 0.025},
			"gemini-3-flash-preview": {InputPer1M: 0.50, OutputPer1M: 3.00, CacheReadPer1M: 0.05},
			"gemini-2.5-pro":         {InputPer1M: 1.25, OutputPer1M: 10.00, CacheReadPer1M: 0.125},
			"gemini-2.5-flash":       {InputPer1M: 0.30, OutputPer1M: 2.50, CacheReadPer1M: 0.03},
			"gemini-2.0-flash":       {InputPer1M: 0.10, OutputPer1M: 0.40, CacheReadPer1M: 0.025},
			"gemini-1.5-pro":         {InputPer1M: 1.25, OutputPer1M: 5.00, CacheReadPer1M: 0.3125},
			"gemini-1.5-flash":       {InputPer1M: 0.075, OutputPer1M: 0.30, CacheReadPer1M: 0.01875},
			"claude-opus-5-5":        {InputPer1M: 4.00, OutputPer1M: 20.00, CacheReadPer1M: 0.20, CacheWritePer1M: 5.00},
			"claude-opus-5":          {InputPer1M: 5.00, OutputPer1M: 25.00, CacheReadPer1M: 0.50, CacheWritePer1M: 6.25},
			"claude-opus-4-8":        {InputPer1M: 5.00, OutputPer1M: 25.00, CacheReadPer1M: 0.50, CacheWritePer1M: 6.25},
			"claude-opus-4-7":        {InputPer1M: 5.00, OutputPer1M: 25.00, CacheReadPer1M: 0.50, CacheWritePer1M: 6.25},
			"claude-opus-4-6":        {InputPer1M: 5.00, OutputPer1M: 25.00, CacheReadPer1M: 0.50, CacheWritePer1M: 6.25},
			"claude-opus-4-5":        {InputPer1M: 5.00, OutputPer1M: 25.00, CacheReadPer1M: 0.50, CacheWritePer1M: 6.25},
			"claude-opus-4":          {InputPer1M: 15.00, OutputPer1M: 75.00, CacheReadPer1M: 1.50, CacheWritePer1M: 18.75},
			"claude-sonnet-5-5":      {InputPer1M: 2.00, OutputPer1M: 10.00, CacheReadPer1M: 0.10, CacheWritePer1M: 2.50},
			"claude-sonnet-5":        {InputPer1M: 2.00, OutputPer1M: 10.00, CacheReadPer1M: 0.20, CacheWritePer1M: 2.50},
			"claude-sonnet-4-6":      {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75},
			"claude-sonnet-4-5":      {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75},
			"claude-sonnet-4":        {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75},
			"claude-haiku-5-5":       {InputPer1M: 0.10, OutputPer1M: 0.50, CacheReadPer1M: 0.01, CacheWritePer1M: 0.125},
			"claude-haiku-4-5":       {InputPer1M: 1.00, OutputPer1M: 5.00, CacheReadPer1M: 0.10, CacheWritePer1M: 1.25},
			"claude-haiku-3.5":       {InputPer1M: 0.80, OutputPer1M: 4.00, CacheReadPer1M: 0.08, CacheWritePer1M: 1.00},
			"claude-3-5-haiku":       {InputPer1M: 0.80, OutputPer1M: 4.00, CacheReadPer1M: 0.08, CacheWritePer1M: 1.00},
			"claude-3-5-sonnet":      {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75},
			"deepseek-v4-pro":        {InputPer1M: 0.66, OutputPer1M: 1.98, CacheReadPer1M: 0.022},
			"deepseek-v4-flash":      {InputPer1M: 0.15, OutputPer1M: 0.60, CacheReadPer1M: 0.003},
			"deepseek-flash":         {InputPer1M: 0.15, OutputPer1M: 0.60, CacheReadPer1M: 0.003},
			"deepseek-chat":          {InputPer1M: 0.27, OutputPer1M: 1.10, CacheReadPer1M: 0.07},
			"deepseek-reasoner":      {InputPer1M: 0.55, OutputPer1M: 2.19, CacheReadPer1M: 0.14},
			"gpt-5.6":                {InputPer1M: 4.00, OutputPer1M: 20.00, CacheReadPer1M: 0.40, CacheWritePer1M: 5.00},
			"gpt-5.5":                {InputPer1M: 5.00, OutputPer1M: 30.00, CacheReadPer1M: 0.50},
			"gpt-5.4":                {InputPer1M: 2.50, OutputPer1M: 15.00, CacheReadPer1M: 0.25},
			"gpt-5":                  {InputPer1M: 1.25, OutputPer1M: 10.00, CacheReadPer1M: 0.125},
			"gpt-4.1":                {InputPer1M: 2.00, OutputPer1M: 8.00, CacheReadPer1M: 0.50},
			"gpt-4.1-mini":           {InputPer1M: 0.40, OutputPer1M: 1.60, CacheReadPer1M: 0.10},
			"gpt-4o":                 {InputPer1M: 2.50, OutputPer1M: 10.00, CacheReadPer1M: 1.25},
			"gpt-4o-mini":            {InputPer1M: 0.15, OutputPer1M: 0.60, CacheReadPer1M: 0.075},
			"o3":                     {InputPer1M: 2.00, OutputPer1M: 8.00, CacheReadPer1M: 0.50},
			"o3-mini":                {InputPer1M: 1.10, OutputPer1M: 4.40, CacheReadPer1M: 0.55},
			"o4-mini":                {InputPer1M: 1.10, OutputPer1M: 4.40, CacheReadPer1M: 0.275},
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

	resolved, found := ResolveModelPrice(p.Model, homeDir)
	if !found || !isValidTariff(resolved.Tariff) {
		return 0, false, false
	}
	tariff := resolved.Tariff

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

// ResolveModelPrice resolves the exact-first model tariff using strict precedence:
//  1. User Prices overrides
//  2. User explicit Aliases (when target resolves in Prices, Catalog, or builtin)
//  3. User Catalog entries
//  4. Built-in Catalog entries (and built-in exact aliases)
//
// It never silently falls back to an older generation via prefix matching.
func ResolveModelPrice(model *ModelInfo, homeDir string) (ResolvedPrice, bool) {
	if model == nil {
		return ResolvedPrice{}, false
	}

	inputs := make([]string, 0, 2)
	for _, raw := range []string{model.ID, model.DisplayName} {
		norm := NormalizeModelKey(raw)
		if norm == "" {
			continue
		}
		if len(inputs) == 1 && inputs[0] == norm {
			continue
		}
		inputs = append(inputs, norm)
	}
	if len(inputs) == 0 {
		return ResolvedPrice{}, false
	}

	builtin := DefaultPricesConfig()
	userFile, hasUser := loadUserPricesFile(homeDir)

	userPrices := normalizeTariffMap(userFile.Prices)
	userAliases := normalizeAliasesMap(userFile.Aliases)
	userCatalog := normalizeTariffMap(userFile.Catalog)
	builtinAliases := normalizeAliasesMap(builtin.Aliases)
	builtinCatalog := normalizeTariffMap(builtin.Catalog)

	// 1. User Prices override (direct key variants of ID / DisplayName)
	if hasUser && len(userPrices) > 0 {
		for _, norm := range inputs {
			if mk, tr, ok := lookupTariffExact(userPrices, norm); ok {
				return ResolvedPrice{ModelKey: mk, Source: "override", Tariff: tr}, true
			}
		}
	}

	// 2. User explicit Aliases (only when pointing to a target present in Prices, Catalog, or builtin)
	if hasUser && len(userAliases) > 0 {
		for _, norm := range inputs {
			if _, ok := lookupAlias(userAliases, norm); !ok {
				continue
			}
			resolved, cycled := resolveAliasChain(norm, userAliases, nil, maxAliasDepth)
			if cycled || resolved == "" {
				continue
			}
			if mk, tr, ok := lookupTariffExact(userPrices, resolved); ok {
				return ResolvedPrice{ModelKey: mk, Source: "override", Tariff: tr}, true
			}
			if mk, tr, ok := lookupTariffExact(userCatalog, resolved); ok {
				return ResolvedPrice{ModelKey: mk, Source: "catalog", Tariff: tr}, true
			}
			if mk, tr, ok := lookupTariffExact(builtinCatalog, resolved); ok {
				return ResolvedPrice{ModelKey: mk, Source: "builtin", Tariff: tr}, true
			}
			if bResolved, bCycled := resolveAliasChain(resolved, nil, builtinAliases, maxAliasDepth); !bCycled && bResolved != "" {
				if mk, tr, ok := lookupTariffExact(builtinCatalog, bResolved); ok {
					return ResolvedPrice{ModelKey: mk, Source: "builtin", Tariff: tr}, true
				}
			}
		}
	}

	// 3. Exact key variants in userFile.Catalog
	if hasUser && len(userCatalog) > 0 {
		for _, norm := range inputs {
			if mk, tr, ok := lookupTariffExact(userCatalog, norm); ok {
				return ResolvedPrice{ModelKey: mk, Source: "catalog", Tariff: tr}, true
			}
		}
	}

	// 4. Exact key variants in DefaultPricesConfig().Catalog (and built-in aliases)
	for _, norm := range inputs {
		if mk, tr, ok := lookupTariffExact(builtinCatalog, norm); ok {
			return ResolvedPrice{ModelKey: mk, Source: "builtin", Tariff: tr}, true
		}
		if _, ok := lookupAlias(builtinAliases, norm); ok {
			resolved, cycled := resolveAliasChain(norm, nil, builtinAliases, maxAliasDepth)
			if !cycled && resolved != "" {
				if mk, tr, ok := lookupTariffExact(builtinCatalog, resolved); ok {
					return ResolvedPrice{ModelKey: mk, Source: "builtin", Tariff: tr}, true
				}
			}
		}
	}

	return ResolvedPrice{}, false
}

func loadUserPricesFile(homeDir string) (PricesFile, bool) {
	hd := strings.TrimSpace(homeDir)
	if hd == "" {
		if h, err := os.UserHomeDir(); err == nil {
			hd = strings.TrimSpace(h)
		}
	}
	if hd == "" {
		return PricesFile{}, false
	}
	geminiDir := filepath.Join(hd, ".gemini")
	if info, err := os.Lstat(geminiDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return PricesFile{}, false
	}
	agDir := filepath.Join(geminiDir, "antigravity-cli")
	if info, err := os.Lstat(agDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return PricesFile{}, false
	}
	pPath := PricesFilePath(hd)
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

func lookupTariffExact(m map[string]ModelTariff, key string) (string, ModelTariff, bool) {
	if len(m) == 0 {
		return "", ModelTariff{}, false
	}
	for _, cand := range exactCandidates(key) {
		if tr, ok := m[cand]; ok && isValidTariff(tr) {
			return cand, tr, true
		}
	}
	return "", ModelTariff{}, false
}

func exactCandidates(key string) []string {
	out := make([]string, 0, 16)
	seen := make(map[string]struct{}, 16)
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

	addForms := func(h string) {
		add(h)
		dotToHyphen := strings.ReplaceAll(h, ".", "-")
		add(dotToHyphen)
		hyphenToDot := digitsHyphenToDot(h)
		add(hyphenToDot)
		add(strings.NewReplacer("-", " ", "_", " ").Replace(h))
		add(strings.NewReplacer("-", " ", "_", " ").Replace(dotToHyphen))
		add(strings.NewReplacer("-", " ", "_", " ").Replace(hyphenToDot))
	}

	addVariants := func(base string) {
		add(base)
		hyphenated := strings.NewReplacer(" ", "-", "_", "-").Replace(base)
		addForms(hyphenated)

		if noEff, ok := stripEffortSuffix(hyphenated); ok {
			addForms(noEff)
			if noDate, ok2 := stripDateSuffix(noEff); ok2 {
				addForms(noDate)
			}
		}
		if noDate, ok := stripDateSuffix(hyphenated); ok {
			addForms(noDate)
			if noEff, ok2 := stripEffortSuffix(noDate); ok2 {
				addForms(noEff)
			}
		}
	}

	addVariants(key)
	if idx := strings.LastIndexByte(key, '/'); idx >= 0 && idx+1 < len(key) {
		addVariants(strings.TrimSpace(key[idx+1:]))
	}
	return out
}

func stripEffortSuffix(s string) (string, bool) {
	for _, suf := range []string{"-xhigh", "-high", "-medium", "-low", "-max"} {
		if strings.HasSuffix(s, suf) && len(s) > len(suf) {
			return s[:len(s)-len(suf)], true
		}
	}
	return "", false
}

func stripDateSuffix(s string) (string, bool) {
	// Match -20YYYYMMDD
	if len(s) > 9 && s[len(s)-9] == '-' && s[len(s)-8:len(s)-6] == "20" && isAllASCIIDigits(s[len(s)-8:]) {
		return s[:len(s)-9], true
	}
	// Match -20YY-MM-DD
	if len(s) > 11 && s[len(s)-11] == '-' && s[len(s)-10:len(s)-8] == "20" &&
		s[len(s)-6] == '-' && s[len(s)-3] == '-' &&
		isAllASCIIDigits(s[len(s)-10:len(s)-6]) &&
		isAllASCIIDigits(s[len(s)-5:len(s)-3]) &&
		isAllASCIIDigits(s[len(s)-2:]) {
		return s[:len(s)-11], true
	}
	return "", false
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func digitsHyphenToDot(s string) string {
	if !strings.ContainsRune(s, '-') {
		return s
	}
	b := []byte(s)
	for i := 1; i+1 < len(b); i++ {
		if b[i] == '-' && b[i-1] >= '0' && b[i-1] <= '9' && b[i+1] >= '0' && b[i+1] <= '9' {
			b[i] = '.'
		}
	}
	return string(b)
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
