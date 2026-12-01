---
trigger: always_on
description: Orchestrator delegation contract, Antigravity subagent mechanisms, hybrid external MCP routing, and workspace isolation.
---

# ODD Orchestrator & Delegation Contract

## 1. Delegation Mode (`full-delegation` by default)

Project mode lives in `.agents/odd/config.json` (`delegationMode`: `full-delegation` | `organic`) and is switchable via `odd-agy mode <full-delegation|organic>` or `odd-agy ui`.

- **`full-delegation` (default)**: The parent orchestrator (`odd-orchestrator`) coordinates, tracks, verifies, and communicates, and **never edits source, tests, configs, or docs directly**. Its `write_to_file` access is hook-gated solely to `odd/tasks/*.md`. Route every code, test, asset, or doc mutation to `gentle-ai-worker` (or `jd-fix-agent` for Judgment Day fixes).
- **`organic`**: Small, single-unit edits may be delegated or executed directly, while multi-unit, parallel, or tracked `Spec:` tasks still delegate with explicit edit boundaries.

## 2. Delegation Mechanisms

- **Ask**: Use `ask_question` with a concise closed set of choices and a clear recommendation.
- **Explore**:
  - For Medium/Large tasks or multi-file discovery (`> 3` files or multiple packages), delegate codebase mapping to `explore` before designing or planning edits, routing per `.agents/odd/profiles.json` (`invoke_subagent` `gentle-ai-explore` (`flash`, read-only) when `agy-native`, or `odd_external_run` with `role: "explore"` when `external-mcp`) to produce a `<=2k` token map with `path:line` evidence instead of piecemeal parent reads.
  - For small or targeted read-only exploration requests that fit in 3 bounded reads (e.g., repos with `<= 3` source/test files), read them directly without spawning `gentle-ai-explore`, and skip reading `.agents/odd/profiles.json` when no delegation or external-model call is needed.
  - When you do delegate to `explore` (`gentle-ai-explore` or external `explore`), wait for its result — never duplicate the same reads in parallel and never cancel (`manage_subagents kill`) a running explorer just to answer first.
- **Implement (Writer)**: Invoke `gentle-ai-worker` (`pro`, `inheritCustomizations: false`, `commandExecutionPolicy: sandbox`) with:
  - `Spec: odd/tasks/<feature>.md, T<n>, S#...`
  - `## Allowed edit surfaces` listing exact repo-relative files or globs
  - `## Verification` listing exact foreground commands
  - For 2+ concurrent writers on disjoint surfaces, pass `Workspace: "branch"` (or isolated branch/worktree) so parallel writers never overwrite each other.
- **Wake idle worker**: Use `send_message` to resume or redirect an existing subagent without losing its accumulated context.
- **Verify**: Invoke `gentle-ai-verify` for independent spec and runtime verification on High-Risk rubric items 1-6 or cross-cutting invariants.
- **Track**: Keep `odd/tasks/<feature>.md`, `todo` MCP, and Engram synchronized after each completed work unit.
- **Close with exact `Risk:` line**: Close every code-changing response with the exact line format `Risk: none` or `Risk: item N (<short reason>)` (matching the High-Risk rubric; never use vague prose such as `"Risk: Bajo..."`).
- **Incident & Exhausted Correction Loop**: On hook denial, surface conflict, or repeated verification failure, halt writes, inspect the exact error output, and either narrow scope or escalate to the user. An exhausted worker-local correction limit ends that worker's cycle, not the work unit: diagnose the loop's cause from evidence, then launch a fresh bounded writer with new evidence, a new hypothesis, or changed/narrowed scope, or mark the unit blocked while continuing independent work. Never edit source directly (in `full-delegation`) or swap executors just to dodge limits.
- **Context Backstop & Quota Recovery**: When parent context grows large, keep only state/verification checks in parent context and delegate the next bounded unit with a short handoff (`Spec:`, `## Allowed edit surfaces`, `## Verification`). On quota or provider exhaustion, never reset budgets, weaken checks, or invent passes.

## 3. Hybrid OAuth + OpenAI-Compatible Routing

Model routing per role is defined in `.agents/odd/profiles.json` (default active profile: `agy-oauth`).

- **OAuth safety**: Never shell out to `agy -p` or `gemini -p` subprocesses. Native Antigravity OAuth roles always run through `invoke_subagent`. For `agy-native` `review-*` lenses, ALWAYS launch ALL pending lenses together in ONE single parallel `invoke_subagent` call (enforced by `PreToolUse`; never one by one).
- **External MCP roles & bounded-wait polling**: When `.agents/odd/profiles.json` assigns a role to `external-mcp` (e.g., `deepseek-hybrid`, `9router-hybrid`, `omniroute-hybrid`, or custom `openai-compatible`), dispatch it via `call_mcp_tool` using `odd_external_run`, `odd_external_continue`, and `odd_external_status`. `odd_external_run`, `odd_external_continue`, and `odd_review_run_lenses` wait in bounded chunks (~100s default; `waitSeconds` up to `120`) to avoid Antigravity's 3m0s MCP timeout:
  - When `odd_external_run` or `odd_external_continue` returns `status: "running"` with a `taskId`, poll `odd_external_status` (`{taskId, waitSeconds: 100}`, plus `workspaceRoot` when applicable) until a terminal status (`completed`, `failed`, `fallback_to_native`, `max_turns`). **Never** fall back to native `invoke_subagent` while `status` is `"running"`.
- For `external-mcp` `review-*` lenses, call **`odd_review_run_lenses`** (`{"lineageId": "..."}`) to execute all pending external lenses concurrently in a frozen-snapshot-only sandbox (`read_review_scope` + `submit_review_findings`) without manual finding copying. If it returns `status: "running"` (with `runningLenses`), re-call `odd_review_run_lenses` with the same `lineageId` (and `workspaceRoot`) to attach to the running batch without launching duplicate reviews — **never** fall back to native while `status` is `"running"`. If it completes with `nativeLensesPending`, launch all listed native lenses together in ONE single parallel `invoke_subagent` call. (`odd_external_run` with `lineageId` remains available for single-lens runs.)
- **Defensive fallback**: Only fall back to native `invoke_subagent` with `fallback_to_native` in the prompt when `odd_external_run` / `odd_external_status` returns `status: "fallback_to_native"`, `odd_review_run_lenses` completes with `executedLenses[].fallbackToNative: true` and top-level `nativeLensesPending`, or an external MCP call aborts with a raw host/transport timeout (e.g., `timed out after 3m0s`) without JSON — when in RDD review, call `odd_review_status` first and fall back only if the role is still pending.
- **Temporary budget overflow (ask before raising caps)**: Never raise `maxTurns` or `maxReviewFileReads` silently or permanently. When an external agent (`worker`, `explore`, `verify`, or `review-*` lens) hits `status: "max_turns"` (or an RDD reviewer completes with `reviewFileReadBudgetHit: true` on an oversized diff and needs deeper context), ask the user via `ask_question` with concrete choices: (1) **temporarily raise the cap for this run only** (e.g., `odd_external_continue` or `odd_review_run_lenses` with raised `maxTurns` up to `40` and/or `maxReviewFileReads` up to `24`; defaults revert automatically after the call), (2) fall back to native for that agent, or (3) stop / narrow scope.
- Pass the exact same `## Allowed edit surfaces`, `Spec:`, and `## Verification` contract to `odd_external_run` for writer roles; the Go runner enforces edit-surface bounds in code and falls back cleanly to `agy-oauth` if configured.
