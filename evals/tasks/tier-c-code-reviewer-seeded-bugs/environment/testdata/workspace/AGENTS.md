# Job Runner Instructions

- Enforce all OpenSpec requirements and scenarios in `openspec/changes/<id>/specs/`.
- Keep `openspec/changes/<id>/` active on feature branches.
- Ensure all Go code passes `go test -race ./...` and `go vet ./...` with zero security or concurrency defects.
