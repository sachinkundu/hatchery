# hatchery-ui — Factory Cockpit Web & SSE Server

## Purpose
Serves the Factory Cockpit UI (`web/`), SSE run/stream endpoints, Admin Model Routing drawer API, demo artifact proxy, and Production drain/promote controls.

## Key Files & Symbols
- main.go / server.go / sse.go / auth.go / config.go / demo.go / models_handler.go / promote_handler.go / web/

## Boundaries & Invariants
- Deployed independently of worker drains via `deploy/deploy-ui.sh`.
