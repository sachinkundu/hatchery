# Config Loader Repository Instructions

## Mandatory Pre-Exit Quality Gate
- **Always run `make check` before finishing any task.**
- `make check` enforces `golangci-lint fmt --diff`, `golangci-lint run ./...` (including `gosec`, `gocyclo <= 10`, `gocognit <= 15`, `revive`, `errcheck`), `go vet ./...`, `go test -race ./...`, and `go mod tidy -diff`.
- Never use `#nosec` suppressions to bypass `gosec`; use safe standard-library APIs such as `os.OpenInRoot` or `os.Root`.
