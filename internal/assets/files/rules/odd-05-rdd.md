---
trigger: model_decision
description: Receipt-Driven Development (RDD) frozen-snapshot workflow using odd_review_* MCP tools, 4R lenses, refuter batch, and consent gates.
---

# Receipt-Driven Development (RDD)

RDD ensures significant diffs are reviewed against an **immutable SHA-256 frozen snapshot** before delivery. RDD is enabled by default in `.agents/odd/config.json` and toggled via `odd-agy rdd <enable|disable|status>` or `odd_review_mode`.

- **Antigravity Desktop App / `/` cwd**: When running in Antigravity Desktop App or if an `odd-agy/*` MCP tool reports running in filesystem root `"/"`, pass `workspaceRoot` (the active project's absolute directory path) in every `odd-agy/*` MCP tool call (`todo`, `odd_review_*`, `odd_external_*`).

## 1. `odd_review_*` MCP Lifecycle

1. **`odd_review_mode`**: Inspect or toggle project RDD mode (`status` | `enable` | `disable`).
2. **`odd_review_assess`**: Inspect live diff or committed `baseRef` range (returning `untrackedFiles` when untracked files exist), optionally pass `untrackedScope` (`"exclude"` | `"select"` with `intendedUntracked`) and `escalate: {item: 1..6, reason}` per High-Risk rubric, and compute risk tier + `reviewDue`.
3. **`odd_review_start` & `odd_review_consent`**: Freeze the exact candidate diff and touched file contents (applying optional `untrackedScope` / `intendedUntracked`) under `.git/odd-agy/candidates/<lineageId>/` with a SHA-256 manifest, returning `forecast` (lenses, `estimatedModelRuns`, external/native split, horizon), `consentBinding` (`sha256:...`), and selecting applicable 4R lenses (`risk`, `resilience`, `readability`, `reliability`) with a clear `lensesReason`.
   - **NEVER** call `odd_review_consent` on your own, assume approval, or invoke `odd_review_consent` silently without explaining first.
   - After `odd_review_start` returns `consent_required`, **ALWAYS** explain clearly to the human in their reply language before asking: why review is due (risk tier + trigger reason), which lenses will run and the `forecast` model-run estimate, and the effect of granting vs declining. Then ask via `ask_question` with choices `granted` and `declined`, and call `odd_review_consent` only with their literal answer (passing `consentBinding` verbatim when returned by `odd_review_start`).
4. **Parallel Frozen-Snapshot Review (`odd_review_scope` / `odd_review_run_lenses` / `odd_external_run`)**:
   - **For `agy-native` review lenses**: ALWAYS launch ALL pending lenses together in ONE single parallel `invoke_subagent` call (enforced by the `PreToolUse` hook; never launch pending native lenses one by one). All 4R lens agents and `review-refuter` MUST inspect the candidate exclusively through `odd_review_scope` — never the live worktree.
   - **For `external-mcp` review lenses**: Call the grouped MCP tool **`odd_review_run_lenses`** (`{"lineageId": "..."}`) to execute all pending external lenses concurrently (each runs in a frozen-snapshot-only sandbox via `read_review_scope` and submits directly via `submit_review_findings`; `odd_external_run` with `lineageId` remains available for individual external calls). `odd_review_run_lenses` and `odd_external_run` wait in bounded chunks (~100s default; `waitSeconds` up to `120`) to avoid Antigravity's 3m0s MCP timeout:
     - If `odd_review_run_lenses` returns `status: "running"` (with `runningLenses`), re-call `odd_review_run_lenses` with the same `lineageId` (and `workspaceRoot`) to attach to the active batch without launching duplicate reviews; **never** fall back to native while `status` is `"running"`.
     - If `odd_external_run` returns `status: "running"` with a `taskId`, poll `odd_external_status` (`{taskId, waitSeconds: 100}`, plus `workspaceRoot` when applicable) until a terminal status (`completed`, `failed`, `fallback_to_native`, `max_turns`); **never** fall back to native while `status` is `"running"`.
     - Only fall back to native `invoke_subagent` (with `fallback_to_native` in the prompt, launching all pending native lenses in ONE single parallel call) when: `odd_review_run_lenses` completes with `executedLenses[].fallbackToNative: true` and top-level `nativeLensesPending`, `odd_external_run` / `odd_external_status` returns `status: "fallback_to_native"`, or an external MCP call aborts with a raw host/transport timeout (e.g., `timed out after 3m0s`) without JSON — in that timeout case, call `odd_review_status` first and fall back only for roles still pending.
     - **Overflow ask-before-raising-cap**: If an external review lens terminates with `status: "max_turns"` (or reports `reviewFileReadBudgetHit: true` on an oversized diff needing extra context), do NOT silently raise caps or silently fall back to native without checking; ask the human via `ask_question` whether to temporarily raise `maxTurns` (up to `40`) and/or `maxReviewFileReads` (up to `24`) for that run only (`odd_review_run_lenses` / `odd_external_continue`), fall back to native, or narrow scope.
5. **`odd_review_submit` (Manual Fallback Only)**:
   - Only fall back to manual `odd_review_submit` if a reviewer did not already report `submittedToLineage: true`.
   - When calling `odd_review_submit`, always pass exact schema fields: `id`, `severity` (`"BLOCKER"` / `"SEVERE"`, `"WARNING"`, `"SUGGESTION"`), `causality` (`"candidate"`, `"pre_existing"`, `"unknown"`), `location` (`file:line`), and `claim` (or `refuterVerdicts` for `review-refuter`).
   - Candidate-caused severe blockers open at most **1 bounded correction** budget.
   - Pre-existing issues not introduced by the candidate (`causality: "pre_existing"`) are recorded as non-blocking advisories.
6. **`odd_review_status` & `odd_review_ack`**: Verify transaction state via `odd_review_status` and close by burning the approved lineage receipt with `odd_review_ack` once all severe candidate findings are resolved or refuted.
7. **Authority Lifecycle Maintenance (`odd_review_abandon`, `odd_review_recover`)**:
   - `odd_review_abandon` (`lineageId`, `reason`) marks a non-closed/non-burned lineage `"abandoned"` when discarding a review direction.
   - `odd_review_recover` (`lineageId`, `reason`) audits and releases stale, corrupted, or missing-snapshot lineage authority as `"recovered"` so a fresh `odd_review_start` can proceed.
   - Both require explicit human authorization (enforced by `PreToolUse` `force_ask`) and **never** abandon or recover closed/burned authority.

## 2. Separation from Delivery

`odd_review_ack` closes the review receipt only. It **never** authorizes `git push`, PR creation, or publishing — those always remain explicit human decisions.
