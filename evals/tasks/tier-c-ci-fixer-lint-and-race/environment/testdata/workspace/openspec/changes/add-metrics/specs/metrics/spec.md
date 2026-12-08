# Spec Delta

## Purpose
Provide a concurrency-safe named counter and deterministic Prometheus-style text writer for service instrumentation.

## ADDED Requirements

### Requirement: Concurrent counter increments and export
`Counter` SHALL safely support concurrent `Inc` and `Get` calls and return any write error from `WritePrometheus`.

#### Scenario: Concurrent increments remain race-free
- **WHEN** multiple goroutines call `Inc` and `Get` concurrently
- **THEN** all increments are preserved without data races

#### Scenario: Write error propagated
- **WHEN** the destination `io.Writer` returns an error
- **THEN** `WritePrometheus` returns that error immediately
