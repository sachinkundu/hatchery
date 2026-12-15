# hatchery-cd — Socket-Activated Staging & Prod CD Daemon

## Purpose
Listens on `/run/hatchery-cd.sock` to sync Forgejo `main`, deploy Staging (`hatchery-staging.service` + `hatchery-ui`), check drain safe points, and promote Production.

## Key Files & Symbols
- main.go / server.go / safepoint.go / promote.go

## Boundaries & Invariants
- Docs/OpenSpec-only commits on `main` are treated as `noop`/`docs_only` without rebuilding Staging.
