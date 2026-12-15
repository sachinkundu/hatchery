# forge — Git Host Abstraction (Forgejo & GitHub)

## Purpose
Defines the `Provider` interface and implementations for Forgejo (including PR attachments) and GitHub (including GitHub App JWT installation tokens and webhook verification).

## Key Files & Symbols
- forge.go / forgejo.go / forgejo_attachments.go / github.go / github_app.go / github_webhook.go / webhook.go

## Boundaries & Invariants
- Keep Git-host logic behind `Provider` so workflows remain Forgejo/GitHub agnostic.
