# epicflow — Parallel Epic & Feature Orchestration

Implements `epic-launch` (2-node DAG planner & Wave-1 fan-out) and `epic-reconcile` (zero-VM pure-Go wave reconciler and post-feature `Bug` verification).

## Contents
- launch.go: `RegisterLaunch`, Linear subtree hydration, `RoleEpicPlanner` invocation, and Wave-1 child dispatch
- reconcile.go: `RegisterReconcile`, wave advancement, blocked leaf holding, and container rollup completion
