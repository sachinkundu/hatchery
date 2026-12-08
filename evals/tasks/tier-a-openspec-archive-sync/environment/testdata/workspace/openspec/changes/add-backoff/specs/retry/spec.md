# Spec Delta

## MODIFIED Requirements

### Requirement: Exponential backoff calculation
The retry package SHALL compute `base * 2^(attempt-1)` capped at `maxDelay` when `maxDelay > 0`.

#### Scenario: Exponential doubling
- **WHEN** `BackoffDelay(3, 100*time.Millisecond, time.Second)` is called
- **THEN** it returns `400*time.Millisecond`

#### Scenario: Delay exceeds maxDelay
- **WHEN** `BackoffDelay(5, 100*time.Millisecond, 500*time.Millisecond)` is called
- **THEN** it clamps and returns `500*time.Millisecond`

## ADDED Requirements

### Requirement: Jittered retry ceiling
The retry package SHALL provide deterministic bounded jitter via `JitteredCeiling` never exceeding `maxDelay`.

#### Scenario: Bounded jitter within maxDelay
- **WHEN** `JitteredCeiling` is called with positive jitter
- **THEN** the returned duration stays non-negative and within `maxDelay`
