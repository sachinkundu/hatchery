# Retry Specification

## Purpose

Provide deterministic bounded retry delay calculation across outbound HTTP and RPC clients in the service.

## Requirements

### Requirement: Exponential backoff calculation
The retry package SHALL compute `base * 2^(attempt-1)` for positive retry attempts.

#### Scenario: Exponential doubling
- **WHEN** `BackoffDelay(3, 100*time.Millisecond, time.Second)` is called
- **THEN** it returns `400*time.Millisecond`
