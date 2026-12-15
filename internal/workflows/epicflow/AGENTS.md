# epicflow — Parallel Epic & Feature Orchestration

## Purpose
Implements `epic-launch` (2-node DAG planner & Wave-1 fan-out) and `epic-reconcile` (zero-VM pure-Go wave reconciler and post-feature `Bug` verification).

## Key Files & Symbols
- launch.go: `RegisterLaunch`, Linear subtree hydration, `RoleEpicPlanner` invocation, and Wave-1 child dispatch
- reconcile.go: `RegisterReconcile`, wave advancement, blocked leaf holding, and container rollup completion

## Boundaries & Invariants
- Pure-Go `epic-reconcile` must stay zero-VM and sub-second; lifecycle hooks called by `devflow`/`bugflow`/`exploratory` live in `workflowrt/epic_hooks.go` to prevent import cycles.
