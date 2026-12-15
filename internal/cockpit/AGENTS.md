# cockpit — Factory Cockpit Event Stream & Store

## Purpose
Provides Cockpit SSE envelope types, cost estimation, slot tracking, feedback view helpers, and in-memory event projection/storage for `hatchery-ui`.

## Key Files & Symbols
- types.go / events.go / projector.go / store.go / slots.go / cost.go / feedback.go

## Boundaries & Invariants
- Used by both `workflowrt` (publishing run/stream events) and `cmd/hatchery-ui` (projecting live floor and sheet state).
