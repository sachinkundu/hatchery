# linear — Linear GraphQL Client, OAuth, Registry & Webhooks

## Purpose
Provides OAuth app token management, Linear issue/comment/relation/subtree GraphQL operations, permanent file uploads, webhook signature verification, and `projects.json` registry loading.

## Key Files & Symbols
- auth.go / client.go / context.go / projects.go / relations.go / subtree.go / upload.go / webhook.go

## Boundaries & Invariants
- Enforces fail-closed project registry (`LoadProjectRegistry`) and env isolation (`prod` vs `staging`).
