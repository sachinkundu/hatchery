# epic — Epic DAG Planning & Reconciliation Core

## Purpose
Pure-Go dependency graph planning (`BuildExecutionPlan`), cycle detection (`HumanCycleError`), wave reconciliation, and Markdown formatting for Linear Epics and multi-task Features.

## Key Files & Symbols
- types.go / parse.go / dag.go / reconcile.go / markdown.go

## Boundaries & Invariants
- Must remain pure-Go with zero network/VM side effects; human dependency cycles fail closed.
