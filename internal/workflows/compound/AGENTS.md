# compound — Daily Friction Mining & Harbor Eval Gate Workflow

## Purpose
Implements the 4-node `compound-flow` Hatchet DAG (`mine-traces` -> `propose-compound` -> `eval-gate` -> `open-compound-pr`) that mines Langfuse friction digests and gates instruction/skill improvements via Harbor A/B evals.

## Key Files & Symbols
- compound.go: `Register`, `RunLocalHarborCompare`, Langfuse trace mining, allowlisted compound proposals, Harbor eval gate, and `[Compound YYYY-MM-DD]` PR creation

## Boundaries & Invariants
- Proposals are strictly allowlist-gated (instructions, skills, linters, and iOS `DesignSystemPath` when configured) and must pass `RunLocalHarborCompare` before opening a ready PR.
