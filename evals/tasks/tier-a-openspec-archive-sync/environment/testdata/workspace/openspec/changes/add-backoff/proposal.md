# Proposal

## Why
Uncapped exponential backoff can exceed caller SLA timeouts and cause synchronized retry storms.

## What Changes
Add `maxDelay` clamping to `BackoffDelay` and introduce a deterministic jittered ceiling helper.

## Capabilities

### New Capabilities
<!-- none -->

### Modified Capabilities
- `retry`: Enforce `maxDelay` clamping and add jittered retry ceiling requirement.

## Impact
- `retry.go` and `retry_test.go`
