# Design

## Context
Callers emit `AuditEvent{Actor, Action, Resource, Timestamp}` values concurrently from HTTP handlers.

## Decisions
- Serialize each event as a single JSON line followed by `\n` under a `sync.Mutex`.
- Reject events missing `Actor` or `Action` before writing.
- Default zero `Timestamp` values to `time.Now().UTC()` and support `Flush()` / `Close()`.
