# devflow — Demo-Driven OpenSpec Development Workflow

## Purpose
Implements the 12-node `dev-flow` Hatchet DAG (`intake` -> `propose-and-review` -> `design-and-review` -> `specs-and-tasks` -> `plan-demo` -> `open-wip-pr` -> `apply-change` -> `ci-and-fix` -> `code-review` -> `demo-run` -> `demo-verify` -> `publish-demo` -> `pr-review` -> `archive-change` -> `conclude`).

## Key Files & Symbols
- devflow.go: `Register`, `HandleConclude`, `RunCIAndFix`, `ObservePRSurface`, `ResolveBotUsername`, `WrapResolvedDurableTask`
- plan.go: OpenSpec proposal, iOS Mobbin design, specs/tasks, demo plan, and WIP PR creation
- implement.go: Code implementation loop and `.hatchery/design/approved/` bundle materialization
- demo.go: Clean-slate demo execution, multimodal verification, and PR walkthrough publishing
- review.go: `PostAutomatedCodeReviewToPR` and automated code review / revision loop
- pr.go / merge.go: Forge PR/CI webhook waiting, human PR feedback loop, and auto-rebase merge reconciliation

## Boundaries & Invariants
- `devflow` exports `RunCIAndFix`, `ObservePRSurface`, `PostAutomatedCodeReviewToPR`, `ResolveBotUsername`, and `RefreshMergedPRHeadSHA` for reuse by `bugflow`; `devflow` must not import `bugflow`.
