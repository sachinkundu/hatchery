# compound — Daily Friction Mining, Harbor Eval Gate & CI Follow-Through

## Purpose
Implements the 5-node `compound-flow` Hatchet DAG (`mine-traces` -> `propose-compound` -> `eval-gate` -> `open-compound-pr` -> `ci-and-fix`) and the 4-node event-driven `compound-revise` DAG (`triage-compound-pr` -> `revise-compound` -> `eval-and-update-pr` -> `ci-and-fix`).

## Key Files & Symbols
- `compound.go`: `Register`, `RunLocalHarborCompare`, Langfuse trace mining, allowlisted compound proposals, Harbor eval gate, and Draft `[Compound YYYY-MM-DD]` PR creation
- `revise.go`: `RegisterRevise`, webhook-driven PR feedback triage, inline reply publishing, and CI-gated approval auto-merge
- `ci.go`: shared `ci-and-fix` verification/fix loop (Forge CI webhook + poll or local `verify_command`, docs-only skip, allowlisted CI fix + Harbor re-gate, and approval CI check)

## Boundaries & Invariants
- Proposals are strictly allowlist-gated (instructions, `.hatchery/agents/{architect,builder,reviewer,qa}.md` plain-Markdown hat deltas with no Go template syntax or symlinks, skills, linters, `scripts/check-*.sh`, and validated `DesignSystemPath` when UI design is enabled) and must pass `RunLocalHarborCompare` before pushing.
- PRs stay Draft (and reviewers are NOT requested) until `ci-and-fix` confirms CI passes (or skips cleanly for docs-only diffs); unfixable/exhausted CI failures keep the PR out of ready-for-review, post a diagnostic comment, and fail the run.
- `compound-revise` auto-merge on human approval waits for pending CI and blocks merge if CI is failing.
