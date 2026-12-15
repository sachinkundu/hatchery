# microvm — Firecracker & macOS Sandbox Protocol

## Purpose
Defines sandbox `Request`/`Result` contracts, credential constants, strict validation (`ValidJobID`, `ValidImageName`, `ValidGitRemoteURL`), secret redaction, and chunked stream bundle transfer.

## Key Files & Symbols
- protocol.go / redact.go / stream_transfer.go

## Boundaries & Invariants
- Shared contract across `workflowrt`, `cmd/hatchery-runner`, `cmd/hatchery-guest`, and `cmd/hatchery-macos`.
