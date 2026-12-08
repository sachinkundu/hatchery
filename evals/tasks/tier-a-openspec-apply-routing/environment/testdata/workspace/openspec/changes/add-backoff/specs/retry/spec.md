# Spec Delta

## Purpose
Provide deterministic bounded exponential backoff delays for retry loops across service clients.

## ADDED Requirements

### Requirement: Exponential backoff calculation
The retry package SHALL compute `base * 2^(attempt-1)` capped at `maxDelay` when `maxDelay > 0`.

#### Scenario: Exponential doubling within ceiling
- **WHEN** `BackoffDelay(3, 100*time.Millisecond, time.Second)` is called
- **THEN** it returns `400*time.Millisecond`

#### Scenario: Non-positive attempt or base
- **WHEN** `attempt <= 0` or `base <= 0`
- **THEN** `BackoffDelay` returns `0`

#### Scenario: Delay exceeds maxDelay
- **WHEN** `BackoffDelay(5, 100*time.Millisecond, 500*time.Millisecond)` is called
- **THEN** it clamps and returns `500*time.Millisecond`
