# hatchery-linear — Linear, Forge & Feedback Webhook Bridge

## Purpose
HTTP bridge behind Tailscale Funnel (`/webhooks/linear`, `/webhooks/forge`, `/webhooks/feedback/...`, `/internal/drain`) that validates signatures and dispatches Hatchet workflows.

## Key Files & Symbols
- main.go / server.go / drain.go / feedback.go

## Boundaries & Invariants
- Enforces fail-closed `projects.json` lookup and durable drain queueing during Production promotions.
