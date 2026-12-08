# Design

## Decisions
- Protect `Counter.counts` map with a `sync.RWMutex`.
- Sort keys deterministically before writing lines in `WritePrometheus`.
