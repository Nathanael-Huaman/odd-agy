package sidebar

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Nathanael-Huaman/odd-agy/internal/statusline"
)

var (
	maxTranscriptScanPerCall int64 = 32 * 1024 * 1024
	maxTranscriptLineBytes         = 4 * 1024 * 1024
)

// TranscriptModelAccum accumulates raw token and turn metrics for one model name.
type TranscriptModelAccum struct {
	Model           string
	Turns           int
	ToolCalls       int
	NewInputTokens  int64
	CacheReadTokens int64
	OutputTokens    int64
}

// TranscriptStats holds cumulative session token and turn metrics parsed from transcript.jsonl.
type TranscriptStats struct {
	Turns     int
	ToolCalls int
	NewInput  int64
	CacheRead int64
	Output    int64
	Models    map[string]*TranscriptModelAccum
}

// TranscriptCache stores incremental read state for a single transcript.jsonl file.
type TranscriptCache struct {
	mu               sync.Mutex
	Path             string
	Offset           int64
	Size             int64
	ModTime          time.Time
	skipUntilNewline bool
	Stats            TranscriptStats
}

type transcriptEntry struct {
	Type            string            `json:"type"`
	Model           string            `json:"model"`
	InputTokens     int64             `json:"input_tokens"`
	CacheReadTokens int64             `json:"cache_read_tokens"`
	OutputTokens    int64             `json:"output_tokens"`
	ToolCalls       []json.RawMessage `json:"tool_calls"`
}

// IsValidUUID reports whether id strictly matches the 8-4-4-4-12 hexadecimal UUID format.
func IsValidUUID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

// TranscriptPath validates sessionID as a strict UUID and returns the safe transcript.jsonl path.
func TranscriptPath(homeDir, sessionID string) (string, bool) {
	hd := strings.TrimSpace(homeDir)
	if hd == "" || !IsValidUUID(sessionID) {
		return "", false
	}
	p := filepath.Join(filepath.Clean(hd), ".gemini", "antigravity-cli", "brain", sessionID, ".system_generated", "logs", "transcript.jsonl")
	return p, true
}

func validateNoSymlinkTranscriptPath(homeDir, sessionID string) (string, os.FileInfo, bool) {
	path, ok := TranscriptPath(homeDir, sessionID)
	if !ok {
		return "", nil, false
	}
	cur := filepath.Clean(homeDir)
	dirParts := []string{".gemini", "antigravity-cli", "brain", sessionID, ".system_generated", "logs"}
	for _, part := range dirParts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", nil, false
		}
	}
	fileInfo, err := os.Lstat(path)
	if err != nil || fileInfo.Mode()&os.ModeSymlink != 0 || !fileInfo.Mode().IsRegular() {
		return "", nil, false
	}
	return path, fileInfo, true
}

// ReadTranscriptStats incrementally parses PLANNER_RESPONSE lines from transcript.jsonl,
// rejecting invalid UUIDs and symlinks along the path.
func ReadTranscriptStats(homeDir, sessionID string, cache *TranscriptCache) (TranscriptStats, bool) {
	path, info, ok := validateNoSymlinkTranscriptPath(homeDir, sessionID)
	if !ok {
		if cache != nil {
			cache.mu.Lock()
			cache.reset("")
			cache.mu.Unlock()
		}
		return TranscriptStats{}, false
	}

	if cache == nil {
		cache = &TranscriptCache{}
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()

	size := info.Size()
	modTime := info.ModTime()

	if cache.Path == path && size == cache.Size && modTime.Equal(cache.ModTime) && size == cache.Offset {
		return cloneTranscriptStats(cache.Stats), true
	}

	if cache.Path != path || size < cache.Offset {
		cache.reset(path)
	}

	f, err := os.Open(path)
	if err != nil {
		return cloneTranscriptStats(cache.Stats), false
	}
	defer f.Close()

	if cache.Offset > 0 {
		if _, err := f.Seek(cache.Offset, io.SeekStart); err != nil {
			return cloneTranscriptStats(cache.Stats), false
		}
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	var (
		scanned int64
		lineBuf []byte
	)

	for scanned < maxTranscriptScanPerCall {
		frag, readErr := reader.ReadSlice('\n')
		if len(frag) > 0 {
			scanned += int64(len(frag))
		}

		if cache.skipUntilNewline {
			if len(frag) > 0 {
				cache.Offset += int64(len(frag))
				if frag[len(frag)-1] == '\n' {
					cache.skipUntilNewline = false
				}
			}
			if readErr != nil && readErr != bufio.ErrBufferFull {
				break
			}
			continue
		}

		if len(lineBuf)+len(frag) > maxTranscriptLineBytes {
			cache.Offset += int64(len(lineBuf) + len(frag))
			lineBuf = nil
			if len(frag) == 0 || frag[len(frag)-1] != '\n' {
				cache.skipUntilNewline = true
			}
			if readErr != nil && readErr != bufio.ErrBufferFull {
				break
			}
			continue
		}

		if readErr == bufio.ErrBufferFull {
			lineBuf = append(lineBuf, frag...)
			continue
		}

		var line []byte
		if len(lineBuf) > 0 {
			lineBuf = append(lineBuf, frag...)
			line = lineBuf
			lineBuf = nil
		} else {
			line = frag
		}

		if len(line) > 0 {
			hasNewline := line[len(line)-1] == '\n'
			trimmed := bytes.TrimSpace(line)
			if hasNewline {
				cache.Offset += int64(len(line))
				if len(trimmed) > 0 {
					var entry transcriptEntry
					if err := json.Unmarshal(trimmed, &entry); err == nil {
						cache.applyEntry(entry)
					}
				}
			} else if readErr == io.EOF {
				// Partial trailing line without newline: only advance if complete valid JSON.
				var entry transcriptEntry
				if len(trimmed) > 0 && json.Unmarshal(trimmed, &entry) == nil {
					cache.Offset += int64(len(line))
					cache.applyEntry(entry)
				}
				break
			}
		}
		if readErr != nil {
			break
		}
	}

	cache.Size = size
	cache.ModTime = modTime
	return cloneTranscriptStats(cache.Stats), true
}

func (c *TranscriptCache) reset(path string) {
	c.Path = path
	c.Offset = 0
	c.Size = 0
	c.ModTime = time.Time{}
	c.skipUntilNewline = false
	c.Stats = TranscriptStats{
		Models: make(map[string]*TranscriptModelAccum),
	}
}

func (c *TranscriptCache) applyEntry(entry transcriptEntry) {
	if entry.Type != "PLANNER_RESPONSE" {
		return
	}
	if c.Stats.Models == nil {
		c.Stats.Models = make(map[string]*TranscriptModelAccum)
	}
	newIn := clampNonNeg(entry.InputTokens)
	cacheRd := clampNonNeg(entry.CacheReadTokens)
	out := clampNonNeg(entry.OutputTokens)
	tc := len(entry.ToolCalls)
	model := statusline.SanitizeText(entry.Model)

	c.Stats.Turns++
	c.Stats.ToolCalls += tc
	c.Stats.NewInput += newIn
	c.Stats.CacheRead += cacheRd
	c.Stats.Output += out

	if model != "" {
		acc, ok := c.Stats.Models[model]
		if !ok {
			acc = &TranscriptModelAccum{Model: model}
			c.Stats.Models[model] = acc
		}
		acc.Turns++
		acc.ToolCalls += tc
		acc.NewInputTokens += newIn
		acc.CacheReadTokens += cacheRd
		acc.OutputTokens += out
	}
}

func cloneTranscriptStats(in TranscriptStats) TranscriptStats {
	out := TranscriptStats{
		Turns:     in.Turns,
		ToolCalls: in.ToolCalls,
		NewInput:  in.NewInput,
		CacheRead: in.CacheRead,
		Output:    in.Output,
		Models:    make(map[string]*TranscriptModelAccum, len(in.Models)),
	}
	for k, v := range in.Models {
		if v == nil {
			continue
		}
		cp := *v
		out.Models[k] = &cp
	}
	return out
}

func buildTranscriptStatsSection(homeDir, sessionID string, cache *TranscriptCache) StatsSection {
	ts, ok := ReadTranscriptStats(homeDir, sessionID, cache)
	if !ok {
		return StatsSection{SessionID: statusline.SanitizeText(sessionID)}
	}

	section := StatsSection{
		SessionID:       statusline.SanitizeText(sessionID),
		Turns:           ts.Turns,
		ToolCalls:       ts.ToolCalls,
		NewInputTokens:  ts.NewInput,
		CacheReadTokens: ts.CacheRead,
		OutputTokens:    ts.Output,
	}

	if totalIn := ts.NewInput + ts.CacheRead; totalIn > 0 {
		section.CacheHitPct = float64(ts.CacheRead) / float64(totalIn) * 100.0
	}

	if len(ts.Models) > 0 {
		models := make([]ModelStats, 0, len(ts.Models))
		var totalCost float64
		for _, acc := range ts.Models {
			ms := ModelStats{
				Model:           acc.Model,
				Turns:           acc.Turns,
				NewInputTokens:  acc.NewInputTokens,
				CacheReadTokens: acc.CacheReadTokens,
				OutputTokens:    acc.OutputTokens,
			}
			if rp, found := statusline.ResolveModelPrice(&statusline.ModelInfo{
				ID:          acc.Model,
				DisplayName: acc.Model,
			}, homeDir); found {
				ms.MatchedKey = rp.ModelKey
				cacheRate := rp.Tariff.InputPer1M
				if rp.Tariff.CacheReadPer1M > 0 {
					cacheRate = rp.Tariff.CacheReadPer1M
				}
				ms.CostUSD = (float64(acc.NewInputTokens)*rp.Tariff.InputPer1M +
					float64(acc.CacheReadTokens)*cacheRate +
					float64(acc.OutputTokens)*rp.Tariff.OutputPer1M) / 1_000_000.0
				totalCost += ms.CostUSD
				section.CostEstimated = true
			}
			models = append(models, ms)
		}
		sort.Slice(models, func(i, j int) bool {
			if models[i].CostUSD != models[j].CostUSD {
				return models[i].CostUSD > models[j].CostUSD
			}
			if models[i].Turns != models[j].Turns {
				return models[i].Turns > models[j].Turns
			}
			return models[i].Model < models[j].Model
		})
		section.Models = models
		section.TotalCostUSD = totalCost
	}

	return section
}

func clampNonNeg(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}
