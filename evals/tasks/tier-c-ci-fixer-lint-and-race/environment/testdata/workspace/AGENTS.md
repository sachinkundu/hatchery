# Metrics Package Instructions

- Keep `openspec/changes/<id>/` active on feature branches; never run `openspec archive` on a feature branch.
- Run `make check` (`golangci-lint fmt --diff ./...`, `golangci-lint run ./...`, `go vet ./...`, `go test -race ./...`, `go mod tidy -diff`) before finishing.
