---
name: chained-pr
description: Split oversized changes into stacked/chained PR slices (~400 lines each) with explicit base branches and ask-on-risk consent.
---

# `/chained-pr` — Stacked / Chained PR Slicing

Break large features cleanly into sequential dependent PR slices:

1. **Oversized-delivery menu (>400 authored lines)**: Under `ask-on-risk` (default), present this exact 3-option menu in order via `ask_question` before splitting or opening PRs, and cache the chosen strategy in `odd/tasks/<feature>.md`:
   1. Feature/tracker branch chain — `chain_strategy=feature-branch-chain`
   2. Verified default/main branch chain — `chain_strategy=stacked-to-main` (verify the default branch name first)
   3. One single PR — least recommended — `delivery_strategy=single-pr`
2. **Plan slices**: Identify natural dependency layers (core schema/domain -> installer/engine -> hooks/MCP -> UI/docs), targeting ~400 authored lines per slice. Pair each functional slice's implementation with its own tests—avoid artificially splitting implementation-only and test-only commits or branches when the change can be partitioned by functional unit.
3. **Track lineage**: Record each slice's boundaries, base branch, commit range, and `T<n>` / `S#` coverage in `odd/tasks/<feature>.md`.
4. **Verify per slice**: Each stacked branch must compile and pass tests independently on top of its parent slice, and pass RDD review before stacking or publishing.
5. **Consent before publishing**: Never push or open PRs before explicit user authorization. Present the slice plan and exact `git push` / `gh pr create --base <parent>` commands via `ask_question` before creating any remote branch or PR.
