# Tasks

## 1. Readiness Handler
- [x] 1.1 Implement `Probe` and `ReadinessHandler` in `health.go` with defensive probe slice copy and JSON response encoding.
- [x] 1.2 Add unit tests in `health_test.go` covering healthy, failing, nil-probe, and cancelled-context scenarios, verified with `go test -race ./...` and `golangci-lint run ./...`.
