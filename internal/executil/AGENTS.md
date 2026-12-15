# executil — Subprocess Log & Git Askpass Utilities

## Purpose
Provides bounded/redacting log writers (`BoundedLogWriter`, `HatchetPreview`) and temporary `GIT_ASKPASS` helpers (`WriteGitAskPass`).

## Key Files & Symbols
- log.go / gitauth.go

## Boundaries & Invariants
- Never leak tokens into logs or argv; `BoundedLogWriter` redacts configured secrets before buffering.
