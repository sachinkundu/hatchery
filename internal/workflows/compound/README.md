# compound — Daily Friction Mining, Harbor Eval Gate & CI Follow-Through

Implements the 5-node `compound-flow` Hatchet DAG (`mine-traces` -> `propose-compound` -> `eval-gate` -> `open-compound-pr` -> `ci-and-fix`) and the 4-node event-driven `compound-revise` DAG (`triage-compound-pr` -> `revise-compound` -> `eval-and-update-pr` -> `ci-and-fix`) that mine Langfuse friction digests, gate instruction/skill/guardrail improvements via Harbor A/B evals, verify Forge/local CI before requesting human review, address PR feedback/inline comments, and auto-merge approved Compound PRs once CI is green.

## Contents
- `compound.go`: `Register`, `RunLocalHarborCompare`, Langfuse trace mining, allowlisted compound proposals, Harbor eval gate, and Draft `[Compound YYYY-MM-DD]` PR creation
- `revise.go`: `RegisterRevise`, webhook-driven PR feedback triage, inline reply publishing, and CI-gated approval auto-merge
- `ci.go`: shared `ci-and-fix` verification/fix loop (Forge webhook + poll or local `verify_command`, docs-only CI skip, allowlist-guarded CI fixes re-gated by Harbor, and fail-closed Draft/held reporting)
