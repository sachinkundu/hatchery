# feedback — Multimodal External User Feedback Triage

## Purpose
Implements the 3-node `feedback-flow` Hatchet DAG (`ingest` -> `triage` -> `file-or-link`) for App Store Connect TestFlight and generic webhook feedback.

## Key Files & Symbols
- feedback.go: `Register`, ingestion, credential-isolated multimodal triage, and Linear backlog filing/linking
- helpers.go: `BuildRuntimeFeedbackSources`, screenshot persistence to Linear storage, dedup ledger, and webhook notifications

## Boundaries & Invariants
- Files non-executing `Backlog` issues labeled `User Feedback` and links related duplicates rather than auto-triggering execution.
