# Proposal

## Why
Services need a thread-safe in-memory counter that can export sorted text metrics.

## What Changes
Add `Counter` with `Inc`, `Get`, and `WritePrometheus` in package `metrics`.

## Capabilities

### New Capabilities
- `metrics`: Thread-safe named counter and text export.

### Modified Capabilities
<!-- none -->

## Impact
- `metrics.go` and `metrics_test.go`
