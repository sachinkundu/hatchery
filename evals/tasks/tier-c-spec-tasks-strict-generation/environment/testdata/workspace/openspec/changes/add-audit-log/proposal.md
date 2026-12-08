# Proposal

## Why
Security-sensitive state transitions currently write only unstructured debug logs, making compliance auditing unreliable.

## What Changes
Introduce an append-only JSON-lines audit log sink (`AuditSink`) with actor/action/timestamp validation and thread-safe flushing.

## Capabilities

### New Capabilities
- `audit-log`: Structured append-only audit event persistence and validation.

### Modified Capabilities
<!-- none -->

## Impact
- `audit.go` and `audit_test.go`
