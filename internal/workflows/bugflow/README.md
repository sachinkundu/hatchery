# bugflow — Autonomous TDD Bug-Fix Workflow

Implements the 8-node `bug-flow` Hatchet DAG (`intake` -> `reproduce` -> `fix-bug` -> `open-pr` -> `code-review` -> `ci-and-fix` -> `merge-pr` -> `conclude`).

## Contents
- bugflow.go: `Register`, `HandleBugConclude`, TDD reproduction, fix loop, automated review, CI, and auto-merge
- helpers.go: `NewBugFlowState`, prompt data builders, PR/Linear report formatters, and repro verdict parsing
