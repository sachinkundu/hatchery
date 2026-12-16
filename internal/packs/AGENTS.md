# packs — Platform Packs Loader & Hat Mapping

## Purpose
Loads and validates built-in (`packs/embed.go`) or disk-backed platform packs (`pack.yaml` + `architect.md`, `builder.md`, `reviewer.md`, `qa.md`) and maps every prompt stage in `internal/prompts` to its pack hat.

## Key Files & Symbols
- hats.go (`Hat`, `AllHats`, `ParseHat`, `StageHat`)
- pack.go (`Pack`, `PackConfig`, `PackConventions`)
- loader.go (`Loader`, `NewEmbeddedLoader`, `NewLoader`, `ErrUnknownPlatform`)

## Boundaries & Invariants
- Every prompt in `prompts.AllNames()` must be explicitly classified in `stageHats`.
- `pack.yaml` parsing uses strict YAML decoding (`KnownFields(true)`) and rejects path traversal, absolute convention paths, malformed viewports, and missing hat guides.
- Every pack directory loaded by `Loader` must include a valid `default` pack.
