# langfuse — Langfuse v4 Client & Friction Miner

## Purpose
Posts stage/workflow scores (`/api/public/scores`) and queries Langfuse v4 observations/metrics (`MineFrictionDigests`) for `compound-flow`.

## Key Files & Symbols
- client.go / miner.go

## Boundaries & Invariants
- Targets Langfuse v4 `events_only` endpoints directly; handles auth via `BasicAuthHeader`.
