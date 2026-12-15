# feedback — Multimodal External User Feedback Triage

Implements the 3-node `feedback-flow` Hatchet DAG (`ingest` -> `triage` -> `file-or-link`) for App Store Connect TestFlight and generic webhook feedback.

## Contents
- feedback.go: `Register`, ingestion, credential-isolated multimodal triage, and Linear backlog filing/linking
- helpers.go: `BuildRuntimeFeedbackSources`, screenshot persistence to Linear storage, dedup ledger, and webhook notifications
