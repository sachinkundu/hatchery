# exploratory — Exploratory QA & Testing Verification Workflow

## Purpose
Implements the 4-stage `exploratory-flow` Hatchet DAG (`verify-testing` -> `explore-and-file` -> `dedup-and-create` -> `trigger-bug-flow`) for verifying `Testing` bugs and filing deduplicated bug reports.

## Key Files & Symbols
- exploratory.go: `Register`, cron scheduling, and DAG task handlers
- helpers.go: Project selection, `Testing` verification, deduplication, and `bug-flow` triggering
- state.go: Persistent exploratory HEAD/state ledger

## Boundaries & Invariants
- Respects `SkipExplore` for immediate `Testing` verification runs triggered by `epicflow`; dedupes against active Linear states before creating new `Bug` issues.
