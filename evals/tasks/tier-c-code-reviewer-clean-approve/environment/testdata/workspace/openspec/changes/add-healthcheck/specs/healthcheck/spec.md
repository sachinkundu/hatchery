# Spec Delta

## Purpose
Provide an HTTP readiness probe handler that reports dependency availability without exposing internal error details.

## ADDED Requirements

### Requirement: Readiness handler status reporting
`ReadinessHandler` SHALL evaluate each non-nil probe with the request context and respond with HTTP 200 `{"status":"ok"}` when all probes pass or HTTP 503 `{"status":"unavailable"}` when any probe fails.

#### Scenario: All probes succeed
- **WHEN** all registered probes return `nil`
- **THEN** the handler returns HTTP 200 with JSON body `{"status":"ok"}`

#### Scenario: Probe failure returns 503 without internal error leak
- **WHEN** a registered probe returns an internal error
- **THEN** the handler returns HTTP 503 with JSON body `{"status":"unavailable"}`
