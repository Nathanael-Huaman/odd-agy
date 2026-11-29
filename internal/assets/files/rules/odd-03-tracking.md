---
trigger: model_decision
description: Detailed guidance for odd/tasks/*.md tracking, Engram canonical memory workflow, todo MCP synchronization, and work-unit commit slicing.
---

# ODD Tracking, Memory & Work-Unit Slicing

## 1. Feature File Structure (`odd/tasks/<feature>.md`)

Create `odd/tasks/<feature>.md` for Medium/Large tasks or any task passing the Resume Test:

- **Header**: Feature title, `- **Objective**:`, `- **Branch**:`, `- **Delivery strategy**:` (`ask-on-risk`), `- **Forecast**:`, `- **Test runner**:`.
- **`## Specs`**: Record verbatim user requirements alongside `S1`, `S2`, ... IDs and concrete `**Checks**:` criteria. `## Specs` is authoritative over summaries.
- **`## Tasks`**: Ordered checklist:
  `- [ ] **T1** (\`S1, S2\`) · Route: \`gentle-ai-worker\` · <scope> · Commit: pending`
- **`## Log`**: Chronological `L1`, `L2`, ... entries capturing verbatim user constraints, architectural choices, commits, verification results, and RDD review receipts.

## 2. Engram Persistent Memory Protocol

Persist durable project learnings (decisions with rationale, non-obvious root causes, constraints, resumption-relevant state) via Engram without duplicating topics:
1. **Canonical Topic Workflow**:
   - **Search first**: `mem_search` on the bounded subject in the active project and intended scope.
   - **Read in full**: `mem_get_observation` on plausible matches (search snippets are not proof of identity).
   - **Update vs Save**: For the same bounded topic, use `mem_update` by `id` with `expected_project`, preserving `topic_key` and every still-valid fact while recording superseded facts as history. Use `mem_save` with a deliberate, distinct `topic_key` only for genuinely new topics; never blindly overwrite on a failed or ambiguous lookup.
2. **ODD Task Mirror**: For tracked features, create both `odd/tasks/<feature>.md` and the Engram mirror (`topic_key`: `odd/<feature>/tasks`) before the first source write, and update both at each task transition.
3. **Resume Protocol**: On startup/resume, call `mem_current_project` first to inspect workspace scope and resolve the explicit `project`:
   - **`unique`**: use that active project.
   - **`ambiguous` / `project_transition_conflict`**: inspect candidates via `mem_list_projects` or confirm with the user via `ask_question` to pick the intended workspace `project` (and advise `engram init <project>` when setting future scope).
   - **`no-project`**: confirm the workspace `project` via `mem_list_projects` or `ask_question` (or advise `engram init <project>`) before making project-scoped memory calls.
   - Once resolved, run `mem_context(project)` -> project/feature-scoped `mem_search` -> `mem_get_observation`, and reconcile with `odd/tasks/<feature>.md`. In brand-new repositories with no saved Engram observations yet (if `mem_search` returns `unknown_project` or empty after `mem_current_project`), treat it as an empty initial state and proceed directly to `mem_save` without retrying or blocking.
4. **Closure & Compaction Recovery**:
   - At significant closure or handoff, call `mem_session_summary` (`Goal`, `Instructions`, `Discoveries`, `Accomplished`, `Next Steps`, `Relevant Files`).
   - After compaction, save the compacted summary via `mem_session_summary` (when not already saved), then call `mem_context` before continuing.
5. **Passive Capture & Safety**: Do not rely on `mem_capture_passive` or a final `## Key Learnings` prose section as a persistence guarantee—run the canonical workflow before replying. Exclude secrets, credentials, tokens, raw file dumps, personal data, and unverified speculation; honestly report unavailable memory rather than claiming unconfirmed persistence.

## 3. `todo` MCP Synchronization

Use the `todo` MCP tool (`write`, `add`, `update`, `list`, `clear`) to mirror active execution steps:
- Keep at most **one** item `in_progress` at a time.
- Require a `note` whenever marking an item `blocked`.
- Prefer `dropped` over silent deletion when an active item is intentionally superseded.

## 4. Work-Unit Commits & Oversized Delivery Menu

- Commit each completed, verified work unit at natural boundaries (~400 authored changed lines per slice; hard-warn above 800 lines unless split or explicitly waived).
- Follow `ask-on-risk` by default: cache the chosen delivery strategy in `odd/tasks/<feature>.md`, record each slice's boundaries, and **never** push or open PRs before explicit user authorization (with passing RDD when enabled).
- When a feature exceeds ~400 authored lines, present this exact 3-option oversized-delivery menu in order via `ask_question`:
  1. Feature/tracker branch chain — `chain_strategy=feature-branch-chain`
  2. Verified default/main branch chain — `chain_strategy=stacked-to-main` (verify default branch name first)
  3. One single PR — least recommended — `delivery_strategy=single-pr`
