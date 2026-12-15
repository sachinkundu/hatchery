# hatchery-macos — macOS / iOS Hatchet Sandbox Worker

## Purpose
Runs on Apple Silicon hosts (`tier=local` or `tier=cloud`) to execute `code_runner=macos` jobs, `xcodebuild`, `/usr/bin/lockf`-serialized iOS Simulator demos, and chunked bundle transfers.

## Key Files & Symbols
- main.go / env.go / workspace.go / stream_bundles.go

## Boundaries & Invariants
- Registers fresh-only one-shot log-stream topics and supports cross-worker Git clone fallback.
