# Proposal

## Why
Load balancers need a readiness endpoint that reports whether all registered probes succeed.

## What Changes
Add `ReadinessHandler(probes ...Probe) http.HandlerFunc` returning HTTP 200 when all probes succeed or HTTP 503 when any probe fails.

## Capabilities

### New Capabilities
- `healthcheck`: HTTP readiness endpoint executing registered dependency probes.

### Modified Capabilities
<!-- none -->

## Impact
- `health.go` and `health_test.go`
