# Proposal

## Why
Unbounded per-client requests can overwhelm downstream handlers during traffic bursts.

## What Changes
Implement a thread-safe fixed-window rate limiter `FixedWindowLimiter` with `Allow(key string) bool`.

## Capabilities

### New Capabilities
- `limiter`: Per-key fixed-window request allowance tracking.

### Modified Capabilities
<!-- none -->

## Impact
- `limiter.go` and `limiter_test.go`
