# compound — Daily Friction Mining & Harbor Eval Gate Workflow

Implements the 4-node `compound-flow` Hatchet DAG (`mine-traces` -> `propose-compound` -> `eval-gate` -> `open-compound-pr`) that mines Langfuse friction digests and gates instruction/skill improvements via Harbor A/B evals.

## Contents
- compound.go: `Register`, `RunLocalHarborCompare`, Langfuse trace mining, allowlisted compound proposals, Harbor eval gate, and `[Compound YYYY-MM-DD]` PR creation
