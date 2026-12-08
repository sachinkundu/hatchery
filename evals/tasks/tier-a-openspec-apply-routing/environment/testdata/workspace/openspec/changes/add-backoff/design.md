# Design

## Context
Callers invoke `BackoffDelay(attempt, base, maxDelay)` with 1-based attempt numbers.

## Decisions
- Return `0` when `attempt <= 0` or `base <= 0`.
- Double `base` by `attempt - 1` steps while preventing integer overflow and clamping to `maxDelay` when `maxDelay > 0`.
