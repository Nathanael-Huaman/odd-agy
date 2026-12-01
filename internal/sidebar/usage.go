package sidebar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Nathanael-Huaman/odd-agy/internal/statusline"
)

const (
	usageCommandTimeout   = 8 * time.Second
	creditsCommandTimeout = 3 * time.Second
	usageWaitDelay        = 500 * time.Millisecond
	maxUsageOutputBytes   = 1 << 20 // 1 MiB
	maxUsageErrorRunes    = 120
)

var (
	agyUsageExecMu       sync.Mutex
	emailRedactRe        = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	secretRedactRe       = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_\-]{8,}|AIza[A-Za-z0-9_\-]{8,})\b`)
	oauthTokenRedactRe   = regexp.MustCompile(`(?:ya29\.[A-Za-z0-9._\-]+|1//[A-Za-z0-9._\-]+|GOCSPX-[A-Za-z0-9._\-]+)`)
	authSchemeRedactRe   = regexp.MustCompile(`(?i)\b(Basic|Bearer)\s+[A-Za-z0-9._\-~+/]+=*`)
	urlUserinfoRedactRe  = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)[^/\s@]+:[^/\s@]*@`)
	urlQuerySecretRe     = regexp.MustCompile(`(?i)([?&](?:token|access_token|refresh_token|id_token|client_secret|api_key|key|secret|auth)=)[^&\s]+`)
	jsonSecretRedactRe   = regexp.MustCompile(`(?i)("(?:access_token|refresh_token|id_token|client_secret|api_key|token|secret)"\s*:\s*")[^"]+(")`)
	apiKeyHeaderRedactRe = regexp.MustCompile(`(?i)\b(x-goog-api-key|x-api-key)\s*:\s*\S+`)
)

type rawUsageEnvelope struct {
	Status   string          `json:"status"`
	Response string          `json:"response"`
	Error    json.RawMessage `json:"error"`
	Command  *struct {
		Name string `json:"name"`
		Data *struct {
			Description string `json:"description"`
			Groups      []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Buckets     []struct {
					ID                string   `json:"id"`
					Name              string   `json:"name"`
					Description       string   `json:"description"`
					Window            string   `json:"window"`
					RemainingFraction *float64 `json:"remaining_fraction"`
					ResetTime         string   `json:"reset_time"`
					Disabled          bool     `json:"disabled"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type rawCreditsEnvelope struct {
	Status  string `json:"status"`
	Command *struct {
		Name string `json:"name"`
		Data *struct {
			RemainingCredits *float64 `json:"remaining_credits"`
		} `json:"data"`
	} `json:"command"`
}

// DefaultFetchAgyUsage fetches the active agy CLI account quota and AI credits
// sequentially with headless process isolation, bounded subprocess timeouts,
// and output buffers.
func DefaultFetchAgyUsage(ctx context.Context) UsageSection {
	return fetchAgyUsageWithRunner(ctx, exec.LookPath, runBoundedAgyCommand, time.Now)
}

func headlessAgyEnv(base []string) []string {
	overrides := []struct {
		key string
		val string
	}{
		{"NO_BROWSER", "1"},
		{"BROWSER", "false"},
		{"CI", "1"},
		{"TERM", "dumb"},
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		if key, _, ok := strings.Cut(entry, "="); ok {
			switch strings.ToUpper(key) {
			case "NO_BROWSER", "BROWSER", "CI", "TERM":
				continue
			}
		}
		out = append(out, entry)
	}
	for _, ov := range overrides {
		out = append(out, ov.key+"="+ov.val)
	}
	return out
}

func runBoundedAgyCommand(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
	agyUsageExecMu.Lock()
	defer agyUsageExecMu.Unlock()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = nil
	cmd.WaitDelay = usageWaitDelay
	cmd.Env = headlessAgyEnv(os.Environ())
	applyHeadlessProcAttr(cmd)
	outBuf := &cappedBuffer{limit: maxUsageOutputBytes}
	errBuf := &cappedBuffer{limit: maxUsageOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf
	err := cmd.Run()
	return outBuf.buf.Bytes(), errBuf.buf.Bytes(), err
}

func fetchAgyUsageWithRunner(
	ctx context.Context,
	lookPath func(string) (string, error),
	runCmd func(ctx context.Context, bin string, args ...string) (stdout, stderr []byte, err error),
	now func() time.Time,
) UsageSection {
	if ctx == nil {
		ctx = context.Background()
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if runCmd == nil {
		runCmd = runBoundedAgyCommand
	}
	if now == nil {
		now = time.Now
	}

	bin, err := lookPath("agy")
	if err != nil || strings.TrimSpace(bin) == "" {
		return UsageSection{Error: "agy CLI not found"}
	}

	usageCtx, usageCancel := context.WithTimeout(ctx, usageCommandTimeout)
	defer usageCancel()

	uOut, uErrOut, uErr := runCmd(usageCtx, bin, "-p", "/usage", "--output-format", "json")

	var env rawUsageEnvelope
	var parseErr error
	if len(bytes.TrimSpace(uOut)) > 0 {
		parseErr = json.Unmarshal(uOut, &env)
	} else if uErr == nil {
		parseErr = errors.New("empty usage response")
	}

	status := strings.TrimSpace(env.Status)
	statusFailed := status != "" && !strings.EqualFold(status, "SUCCESS")
	missingData := env.Command == nil || env.Command.Data == nil

	if uErr != nil || parseErr != nil || statusFailed || missingData {
		errMsg, authReq := mapUsageError(usageCtx, uErr, uOut, uErrOut, &env, parseErr)
		return UsageSection{
			Error:        errMsg,
			AuthRequired: authReq,
		}
	}

	sec := UsageSection{
		Available: true,
		FetchedAt: now().UTC(),
	}

	rawGroups := env.Command.Data.Groups
	if len(rawGroups) > 0 {
		sec.Groups = make([]UsageGroup, 0, len(rawGroups))
		for _, rg := range rawGroups {
			ug := UsageGroup{
				Name:        sanitizeUsageField(rg.Name),
				Description: sanitizeUsageField(rg.Description),
			}
			if len(rg.Buckets) > 0 {
				ug.Buckets = make([]UsageBucket, 0, len(rg.Buckets))
				for _, rb := range rg.Buckets {
					ub := UsageBucket{
						ID:                sanitizeUsageField(rb.ID),
						Name:              sanitizeUsageField(rb.Name),
						Window:            sanitizeUsageField(rb.Window),
						RemainingFraction: normalizeRemainingFraction(rb.RemainingFraction),
						ResetTime:         parseResetTime(rb.ResetTime),
						Disabled:          rb.Disabled,
					}
					ug.Buckets = append(ug.Buckets, ub)
				}
			}
			sec.Groups = append(sec.Groups, ug)
		}
	}

	// Run /credits sequentially after /usage succeeds under a short bounded child context.
	creditsCtx, creditsCancel := context.WithTimeout(usageCtx, creditsCommandTimeout)
	cOut, _, cErr := runCmd(creditsCtx, bin, "-p", "/credits", "--output-format", "json")
	creditsCancel()

	if cErr == nil && len(bytes.TrimSpace(cOut)) > 0 {
		var cEnv rawCreditsEnvelope
		if err := json.Unmarshal(cOut, &cEnv); err == nil {
			cStatus := strings.TrimSpace(cEnv.Status)
			if (cStatus == "" || strings.EqualFold(cStatus, "SUCCESS")) &&
				cEnv.Command != nil &&
				cEnv.Command.Data != nil &&
				cEnv.Command.Data.RemainingCredits != nil {
				val := *cEnv.Command.Data.RemainingCredits
				if !math.IsNaN(val) && !math.IsInf(val, 0) {
					if val < 0 {
						val = 0
					}
					sec.CreditsAvailable = true
					sec.RemainingCredits = val
				}
			}
		}
	}

	return sec
}

func sanitizeUsageField(s string) string {
	replaced := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(s)
	cleaned := statusline.SanitizeText(replaced)
	return strings.Join(strings.Fields(cleaned), " ")
}

func normalizeRemainingFraction(f *float64) *float64 {
	if f == nil {
		return nil
	}
	v := *f
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	if v <= 0 {
		v = 0
	} else if v > 1 {
		v = 1
	}
	return &v
}

func parseResetTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return time.Time{}
		}
	}
	if t.Unix() <= 0 {
		return time.Time{}
	}
	return t.UTC()
}

func extractEnvelopeError(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var asStr string
	if err := json.Unmarshal(trimmed, &asStr); err == nil {
		return asStr
	}
	var asObj struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &asObj); err == nil {
		if strings.TrimSpace(asObj.Message) != "" {
			return asObj.Message
		}
		return asObj.Error
	}
	return ""
}

func isUsageAuthError(combinedLower string) bool {
	for _, marker := range []string{
		"sign in",
		"sign-in",
		"not signed in",
		"authentication required",
		"unauthenticated",
		"oauth",
		"keychain",
		"login required",
		"401",
		"authorize",
		"headless",
	} {
		if strings.Contains(combinedLower, marker) {
			return true
		}
	}
	return false
}

func mapUsageError(
	ctx context.Context,
	cmdErr error,
	stdout, stderr []byte,
	env *rawUsageEnvelope,
	parseErr error,
) (string, bool) {
	var envErr string
	var envResp string
	var envStatus string
	if env != nil {
		envErr = extractEnvelopeError(env.Error)
		envResp = env.Response
		envStatus = strings.TrimSpace(env.Status)
	}

	combined := strings.ToLower(strings.Join([]string{
		string(stderr),
		string(stdout),
		envErr,
		envResp,
		func() string {
			if cmdErr != nil {
				return cmdErr.Error()
			}
			return ""
		}(),
	}, "\n"))

	if strings.Contains(combined, "gemini_api_key") ||
		strings.Contains(combined, "api key") ||
		strings.Contains(combined, "no account quota") {
		return "API key mode (no account quota)", false
	}

	if isUsageAuthError(combined) {
		return "agy sign-in required (press r)", true
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(cmdErr, context.DeadlineExceeded) {
		return "usage refresh timed out", false
	}

	candidate := ""
	switch {
	case strings.TrimSpace(envErr) != "":
		candidate = envErr
	case strings.TrimSpace(envResp) != "":
		candidate = envResp
	case strings.TrimSpace(string(stderr)) != "":
		candidate = string(stderr)
	case parseErr != nil:
		candidate = "invalid usage response"
	case envStatus != "" && !strings.EqualFold(envStatus, "SUCCESS"):
		candidate = "usage status: " + envStatus
	case cmdErr != nil:
		candidate = cmdErr.Error()
	default:
		candidate = "agy usage unavailable"
	}

	return sanitizeUsageErrorText(candidate), false
}

func sanitizeUsageErrorText(s string) string {
	s = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(s)
	s = statusline.SanitizeText(s)
	s = urlUserinfoRedactRe.ReplaceAllString(s, "${1}[redacted]@")
	s = urlQuerySecretRe.ReplaceAllString(s, "${1}[redacted]")
	s = authSchemeRedactRe.ReplaceAllString(s, "${1} [redacted]")
	s = jsonSecretRedactRe.ReplaceAllString(s, "${1}[redacted]${2}")
	s = apiKeyHeaderRedactRe.ReplaceAllString(s, "${1}: [redacted]")
	s = emailRedactRe.ReplaceAllString(s, "[redacted]")
	s = secretRedactRe.ReplaceAllString(s, "[redacted]")
	s = oauthTokenRedactRe.ReplaceAllString(s, "[redacted]")
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "agy usage unavailable"
	}
	runes := []rune(s)
	if len(runes) > maxUsageErrorRunes {
		return string(runes[:maxUsageErrorRunes-3]) + "..."
	}
	return s
}
