# feedback — External Feedback Source Adapters

## Purpose
Implements TestFlight and generic signed webhook feedback parsing, media hydration, seen-submission deduplication ledger, and outbound notifications.

## Key Files & Symbols
- types.go / testflight.go / generic.go / media.go / ledger.go / notify.go

## Boundaries & Invariants
- Used by `cmd/hatchery-linear` (webhook ingress) and `internal/workflows/feedback` (workflow execution).
