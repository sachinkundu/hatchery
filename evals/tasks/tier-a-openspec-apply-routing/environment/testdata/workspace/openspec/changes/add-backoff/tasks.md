# Tasks

## 1. Backoff Implementation
- [ ] 1.1 Implement `BackoffDelay` in `retry.go` to compute `base * 2^(attempt-1)` with overflow protection.
- [ ] 1.2 Handle `attempt <= 0`, `base <= 0`, and clamp results at `maxDelay` when `maxDelay > 0`.
- [ ] 1.3 Run `go test ./...` to verify all retry backoff scenarios pass.
