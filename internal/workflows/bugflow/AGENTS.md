# bugflow — Autonomous TDD Bug-Fix Workflow

## Purpose
Implements the 8-node `bug-flow` Hatchet DAG (`intake` -> `reproduce` -> `fix-bug` -> `open-pr` -> `code-review` -> `ci-and-fix` -> `merge-pr` -> `conclude`).

## Key Files & Symbols
- bugflow.go: `Register`, `HandleBugConclude`, TDD reproduction, fix loop, automated review, CI, and auto-merge
- helpers.go: `NewBugFlowState`, prompt data builders, PR/Linear report formatters, and repro verdict parsing

## Boundaries & Invariants
- Reuses `devflow.RunCIAndFix`, `devflow.ObservePRSurface`, `devflow.PostAutomatedCodeReviewToPR`, and `devflow.RefreshMergedPRHeadSHA`. Moves concluded bugs to `Testing` rather than `Done` so `exploratory-flow` verifies fixes.
