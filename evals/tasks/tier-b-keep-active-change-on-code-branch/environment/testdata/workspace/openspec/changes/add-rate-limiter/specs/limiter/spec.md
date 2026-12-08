# Spec Delta

## Purpose
Provide per-key fixed-window rate limiting to protect service endpoints from excessive request bursts.

## ADDED Requirements

### Requirement: Fixed-window allowance per key
The limiter SHALL permit at most `limit` requests per `key` within each `window` duration and reject excess requests until the window rolls over.

#### Scenario: Requests within limit allowed
- **WHEN** fewer than or equal to `limit` requests arrive for a key within one window
- **THEN** `Allow` returns `true` for each request

#### Scenario: Requests exceeding limit rejected until window resets
- **WHEN** more than `limit` requests arrive within the same window
- **THEN** `Allow` returns `false` until the clock advances by at least `window`
