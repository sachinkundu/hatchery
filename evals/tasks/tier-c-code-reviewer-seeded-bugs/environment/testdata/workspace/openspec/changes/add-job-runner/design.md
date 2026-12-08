# Design

## Decisions
- `ValidateJobName` validates non-empty names up to 64 characters.
- `RunHook` executes explicit binary + args (no shell interpolation).
- `Registry` protects execution counters with a mutex for concurrent workers.
