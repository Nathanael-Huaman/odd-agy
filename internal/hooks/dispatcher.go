package hooks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Nathanael-Huaman/odd-agy/internal/config"
	"github.com/Nathanael-Huaman/odd-agy/internal/todo"
)

const todoReminderTurnThreshold = 4

// Dispatch reads a single Antigravity hook JSON payload from stdin, executes
// the handler for event, and writes the camelCase JSON response to stdout.
func Dispatch(event string, stdin io.Reader, stdout io.Writer) error {
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("read %s hook stdin: %w", event, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		raw = []byte("{}")
	}

	var resp any
	switch event {
	case EventSessionStart:
		var in InvocationInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return fmt.Errorf("parse %s stdin: %w", event, err)
		}
		resp, err = handleSessionStart(in)
	case EventPreToolUse:
		var in PreToolUseInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return fmt.Errorf("parse %s stdin: %w", event, err)
		}
		resp, err = handlePreToolUse(in)
	case EventPostToolUse:
		var in PostToolUseInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return fmt.Errorf("parse %s stdin: %w", event, err)
		}
		resp, err = handlePostToolUse(in)
	case EventPreInvocation:
		var in InvocationInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return fmt.Errorf("parse %s stdin: %w", event, err)
		}
		resp, err = handlePreInvocation(in)
	case EventStop:
		var in StopInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return fmt.Errorf("parse %s stdin: %w", event, err)
		}
		resp, err = handleStop(in)
	default:
		return fmt.Errorf("unknown hook event %q", event)
	}

	if err != nil {
		return err
	}

	outBytes, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("marshal %s stdout: %w", event, err)
	}
	outBytes = append(outBytes, '\n')
	if _, err := stdout.Write(outBytes); err != nil {
		return fmt.Errorf("write %s stdout: %w", event, err)
	}
	return nil
}

func handleSessionStart(in InvocationInput) (InvocationOutput, error) {
	workspace, err := resolveWorkspace(in.CommonInput)
	if err != nil {
		return InvocationOutput{}, err
	}
	cfg, err := config.LoadConfig(workspace)
	if err != nil {
		return InvocationOutput{}, err
	}
	profiles, err := config.LoadProfiles(workspace)
	if err != nil {
		return InvocationOutput{}, err
	}

	openTaskFiles, err := scanOpenTaskFiles(workspace)
	if err != nil {
		return InvocationOutput{}, err
	}

	todoState, err := todo.NewStore(workspace).List()
	if err != nil {
		return InvocationOutput{}, err
	}
	openTodos := countOpenTodos(todoState.Tasks)

	tasksSummary := "none"
	if len(openTaskFiles) > 0 {
		tasksSummary = strings.Join(openTaskFiles, ", ")
	}

	msg := fmt.Sprintf(
		"ODD harness active: delegationMode=%s | rddEnabled=%t | activeProfile=%s | openTasks=[%s] | openTodos=%d",
		cfg.DelegationMode,
		cfg.RDDEnabled,
		profiles.ActiveProfile,
		tasksSummary,
		openTodos,
	)
	if len(openTaskFiles) > 0 || isEngramConfigured(workspace) {
		msg += " | engramResume: run mem_current_project first (inspect workspace scope; resolve no-project/ambiguous/project_transition_conflict before passing project) -> mem_context (with resolved project) -> project-scoped mem_search -> mem_get_observation and reconcile with odd/tasks/*.md"
	}

	return InvocationOutput{
		InjectSteps: []InjectStep{{
			SystemMessage: &SystemMessagePayload{
				SystemMessage: msg,
			},
		}},
	}, nil
}

func handlePostToolUse(in PostToolUseInput) (PostToolUseOutput, error) {
	workspace, err := resolveWorkspace(in.CommonInput)
	if err != nil {
		return PostToolUseOutput{}, err
	}

	toolName := strings.ToLower(strings.TrimSpace(in.ToolCall.Name))
	errored := hasToolError(in.Error)

	isMutating := false
	switch toolName {
	case "write_to_file", "replace_file_content", "multi_replace_file_content":
		isMutating = true
	case "invoke_subagent":
		for _, entry := range parseSubagents(in.ToolCall.Args) {
			if isWriterRole(entry.effectiveRole()) {
				isMutating = true
				break
			}
		}
	}
	if mcpTool, isCallMCP, ok := resolveOddAgyMCPTool(in.ToolCall.Name, in.ToolCall.Args); ok {
		switch mcpTool {
		case "odd_external_run":
			if mcpArgs, argsOK := extractMCPToolArgs(in.ToolCall.Args, isCallMCP); argsOK {
				if isWriterRole(getStringArg(mcpArgs, "role")) {
					isMutating = true
				}
			}
		case "odd_external_continue":
			if mcpArgs, argsOK := extractMCPToolArgs(in.ToolCall.Args, isCallMCP); argsOK {
				taskID := strings.TrimSpace(getStringArg(mcpArgs, "taskId"))
				if role, ok := persistedOddAgyTaskRole(workspace, taskID); ok && isWriterRole(role) {
					isMutating = true
				}
			}
		}
	}

	var isConsentAsk bool
	var consentAskLineages []string
	if toolName == "ask_question" && !errored {
		isConsentAsk, consentAskLineages = extractConsentAskQuestion(in.ToolCall.Args)
	}

	if _, err := updateHookState(workspace, func(st *HookState) error {
		if isMutating && !errored {
			st.DirtyMutations = true
		}
		if isConsentAsk {
			st.LastConsentAskAt = time.Now().UTC().Format(time.RFC3339Nano)
			st.LastConsentAskLineages = consentAskLineages
			st.LastConsentAskConversationID = strings.TrimSpace(in.ConversationID)
		}
		if toolName == "invoke_subagent" {
			key := admissionKey(in.ConversationID, in.StepIdx)
			if _, exists := st.ActiveWriterSurfaces[key]; exists {
				delete(st.ActiveWriterSurfaces, key)
			} else if in.StepIdx == 0 {
				conv := strings.TrimSpace(in.ConversationID)
				if conv == "" {
					conv = "default"
				}
				prefix := conv + "#"
				for k := range st.ActiveWriterSurfaces {
					if strings.HasPrefix(k, prefix) {
						delete(st.ActiveWriterSurfaces, k)
					}
				}
			}
		}
		return nil
	}); err != nil {
		return PostToolUseOutput{}, err
	}

	if _, err := todo.NewStore(workspace).IncrementToolTurns(); err != nil {
		return PostToolUseOutput{}, err
	}

	return PostToolUseOutput{}, nil
}

func handlePreInvocation(in InvocationInput) (InvocationOutput, error) {
	workspace, err := resolveWorkspace(in.CommonInput)
	if err != nil {
		return InvocationOutput{}, err
	}

	store := todo.NewStore(workspace)
	st, err := store.List()
	if err != nil {
		return InvocationOutput{}, err
	}

	openTasks := filterOpenTodos(st.Tasks)
	if len(openTasks) == 0 || st.ToolTurnsSinceUpdate < todoReminderTurnThreshold {
		return InvocationOutput{}, nil
	}

	hash := computeTodoReminderHash(openTasks)
	hookSt, err := loadHookState(workspace)
	if err != nil {
		return InvocationOutput{}, err
	}
	if hookSt.LastTodoReminderHash == hash {
		return InvocationOutput{}, nil
	}

	if _, err := updateHookState(workspace, func(hs *HookState) error {
		hs.LastTodoReminderHash = hash
		return nil
	}); err != nil {
		return InvocationOutput{}, err
	}

	if err := store.ResetToolTurns(); err != nil {
		return InvocationOutput{}, err
	}

	msg := fmt.Sprintf("Reminder: keep the project todo list updated (%d open task(s); %d tool turns since last update).", len(openTasks), st.ToolTurnsSinceUpdate)
	return InvocationOutput{
		InjectSteps: []InjectStep{{
			SystemMessage: &SystemMessagePayload{
				SystemMessage: msg,
			},
		}},
	}, nil
}

func persistedOddAgyTaskRole(workspace, taskID string) (string, bool) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || taskID == "." || taskID == ".." {
		return "", false
	}
	if strings.ContainsAny(taskID, `/\`) || strings.Contains(taskID, "..") {
		return "", false
	}
	statePath := resolveHookStatePath(workspace)
	taskPath := filepath.Join(filepath.Dir(statePath), "tasks", taskID+".json")
	data, err := os.ReadFile(taskPath)
	if err != nil {
		return "", false
	}
	var rec struct {
		Role string `json:"role"`
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return "", false
	}
	role := strings.TrimSpace(rec.Role)
	if role == "" {
		return "", false
	}
	return role, true
}

func handleStop(in StopInput) (StopOutput, error) {
	if !in.FullyIdle {
		return StopOutput{Decision: DecisionAllow}, nil
	}

	workspace, err := resolveWorkspace(in.CommonInput)
	if err != nil {
		return StopOutput{}, err
	}
	cfg, err := config.LoadConfig(workspace)
	if err != nil {
		return StopOutput{}, err
	}
	if !cfg.RDDEnabled {
		return StopOutput{Decision: DecisionAllow}, nil
	}

	hookSt, err := loadHookState(workspace)
	if err != nil {
		return StopOutput{}, err
	}
	if !hookSt.DirtyMutations {
		return StopOutput{Decision: DecisionAllow}, nil
	}

	assess, err := assessWorkspaceForHook(workspace)
	if err != nil {
		if strings.Contains(err.Error(), "not a git repository") {
			return StopOutput{Decision: DecisionAllow}, nil
		}
		return StopOutput{}, err
	}

	if assess.ReviewDue && !assess.AlreadyApproved && hookSt.StopPreflightSentDigest != assess.CandidateDigest {
		if _, err := updateHookState(workspace, func(st *HookState) error {
			st.LastAssessedDigest = assess.CandidateDigest
			st.StopPreflightSentDigest = assess.CandidateDigest
			return nil
		}); err != nil {
			return StopOutput{}, err
		}
		return StopOutput{
			Decision: DecisionContinue,
			Reason:   "Unreviewed high-risk mutations detected; run odd_review_assess / odd_review_start before closing.",
		}, nil
	}

	return StopOutput{Decision: DecisionAllow}, nil
}

func scanOpenTaskFiles(workspace string) ([]string, error) {
	tasksDir := filepath.Join(workspace, "odd", "tasks")
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read odd/tasks directory: %w", err)
	}

	var open []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(tasksDir, e.Name()))
		if err != nil {
			continue
		}
		text := string(data)
		hasUnchecked := strings.Contains(text, "- [ ]")
		hasChecked := strings.Contains(text, "- [x]") || strings.Contains(text, "- [X]")
		if hasUnchecked || !hasChecked {
			open = append(open, filepath.ToSlash(filepath.Join("odd", "tasks", e.Name())))
		}
	}
	sort.Strings(open)
	return open, nil
}

func isEngramConfigured(workspace string) bool {
	mcpPath := filepath.Join(workspace, ".agents", "mcp_config.json")
	data, err := os.ReadFile(mcpPath)
	if err != nil {
		return false
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return false
	}
	servers, ok := doc["mcpServers"].(map[string]any)
	if !ok {
		return false
	}
	rawEngram, ok := servers["engram"]
	if !ok || rawEngram == nil {
		return false
	}
	engramEntry, ok := rawEngram.(map[string]any)
	if !ok {
		return false
	}
	if disabled, ok := engramEntry["disabled"].(bool); ok && disabled {
		return false
	}
	cmd, _ := engramEntry["command"].(string)
	return strings.TrimSpace(cmd) != ""
}

func filterOpenTodos(tasks []todo.Task) []todo.Task {
	var open []todo.Task
	for _, t := range tasks {
		switch t.Status {
		case todo.StatusPending, todo.StatusInProgress, todo.StatusBlocked:
			open = append(open, t)
		}
	}
	return open
}

func countOpenTodos(tasks []todo.Task) int {
	return len(filterOpenTodos(tasks))
}

func computeTodoReminderHash(openTasks []todo.Task) string {
	sorted := append([]todo.Task(nil), openTasks...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].ID < sorted[j].ID
	})
	raw, _ := json.Marshal(sorted)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func extractConsentAskQuestion(args map[string]any) (bool, []string) {
	rawQuestions, ok := lookupArg(args, "questions")
	if !ok || rawQuestions == nil {
		return false, nil
	}

	var questionMaps []map[string]any
	switch qs := rawQuestions.(type) {
	case []any:
		for _, item := range qs {
			if m, ok := item.(map[string]any); ok {
				questionMaps = append(questionMaps, m)
			}
		}
	case []map[string]any:
		questionMaps = qs
	default:
		return false, nil
	}

	isConsentAsk := false
	var lineages []string
	seen := make(map[string]bool)

	for _, qMap := range questionMaps {
		opts := extractStringSliceArg(qMap, "options")
		if !hasGrantedAndDeclinedOptions(opts) {
			continue
		}
		isConsentAsk = true
		qText := getStringArg(qMap, "question")
		for _, match := range reReviewLineageID.FindAllString(qText, -1) {
			if !seen[match] {
				seen[match] = true
				lineages = append(lineages, match)
			}
		}
	}

	return isConsentAsk, lineages
}

func extractStringSliceArg(m map[string]any, key string) []string {
	raw, ok := lookupArg(m, key)
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			switch it := item.(type) {
			case string:
				out = append(out, it)
			case map[string]any:
				if label, ok := extractOptionLabel(it); ok {
					out = append(out, label)
				}
			}
		}
		return out
	case []map[string]any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if label, ok := extractOptionLabel(item); ok {
				out = append(out, label)
			}
		}
		return out
	default:
		return nil
	}
}

func extractOptionLabel(m map[string]any) (string, bool) {
	for _, key := range []string{"label", "value", "text", "Label", "Value", "Text"} {
		if raw, exists := m[key]; exists {
			if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
				return s, true
			}
		}
	}
	return "", false
}

func hasGrantedAndDeclinedOptions(opts []string) bool {
	hasGranted := false
	hasDeclined := false
	bothInOne := 0
	for _, opt := range opts {
		low := strings.ToLower(opt)
		g := strings.Contains(low, "granted")
		d := strings.Contains(low, "declined")
		if g && d {
			bothInOne++
		} else if g {
			hasGranted = true
		} else if d {
			hasDeclined = true
		}
	}
	return (hasGranted && hasDeclined) || (bothInOne >= 1 && (hasGranted || hasDeclined || bothInOne >= 2))
}
