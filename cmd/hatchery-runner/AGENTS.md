# hatchery-runner — Firecracker MicroVM Pool & Job Runner

## Purpose
Host daemon managing the static 3-slot `/30` TAP Firecracker microVM pool, rootfs image caching, credential injection, and artifact storage.

## Key Files & Symbols
- main.go / vm.go / vm.json / jobs.go / images.go / credentials.go

## Boundaries & Invariants
- Exclusively holds `melious-api-key` and `mobbin-oauth-token` credentials and enforces `prod <= 3` / `staging <= 1` slot limits.
