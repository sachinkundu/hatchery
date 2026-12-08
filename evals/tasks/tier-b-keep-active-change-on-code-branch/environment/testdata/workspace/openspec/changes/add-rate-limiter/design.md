# Design

## Context
Track request counts per key within discrete time windows using an injectable clock (`now func() time.Time`).

## Decisions
- Use a `sync.Mutex` protecting per-key `(windowStart, count)` entries.
- Reset the counter when `now.Sub(windowStart) >= window`.
