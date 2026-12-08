# Proposal

## Why
Transient upstream errors currently retry immediately without delay, amplifying load spikes.

## What Changes
Add a deterministic exponential backoff helper `BackoffDelay(attempt int, base, maxDelay time.Duration) time.Duration` in package `retry`.

## Capabilities

### New Capabilities
- `retry`: Bounded exponential backoff calculation for retry attempts.

### Modified Capabilities
<!-- none -->

## Impact
- `retry.go` and `retry_test.go`
