# Design

## Context
Existing `retry` capability lacked clamping and deterministic ceiling jitter.

## Decisions
- Clamp `BackoffDelay` at `maxDelay` when `maxDelay > 0`.
- Add `JitteredCeiling(delay, jitter time.Duration, seed int64) time.Duration` bounded within `[delay-jitter, delay+jitter]`.
