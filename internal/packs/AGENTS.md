# packs — Platform Packs Loader, Repo Delta & Config Merger

## Purpose
Loads and validates built-in (`packs/embed.go`) or disk-backed platform packs (`pack.yaml` + `architect.md`, `builder.md`, `reviewer.md`, `qa.md`), loads optional target-repository `.hatchery/config.yaml` and `.hatchery/agents/*.md` deltas, maps every prompt stage in `internal/prompts` to its pack hat, and merges Pack Defaults < Repo Delta < Registry overrides into `EffectiveProjectConfig`.

## Key Files & Symbols
- hats.go (`Hat`, `AllHats`, `ParseHat`, `StageHat`)
- pack.go (`Pack`, `PackConfig`, `PackConventions`)
- loader.go (`EnvPacksDir`, `Loader`, `NewEmbeddedLoader`, `NewLoader`, `NewLoaderFromEnv`, `ErrUnknownPlatform`)
- project_delta.go (`RepoUIDesignConfig`, `RepoConfig`, `ProjectDelta`, `LoadProjectDelta`, `LoadProjectDeltaFromFS`)
- merge.go (`EffectiveProjectConfig`, `MergeProjectConfig`, `ResolveStageGuidance`)

## Boundaries & Invariants
- Every prompt in `prompts.AllNames()` must be explicitly classified in `stageHats`.
- Disk loaders (`NewLoader`, `LoadProjectDelta`, `MergeProjectConfig` repo probing) confine reads with `os.OpenRoot`, enforce bounded file sizes, and reject symlinks and non-regular files fail-closed.
- `pack.yaml` and `.hatchery/config.yaml` use strict YAML decoding (`KnownFields(true)`, single-document enforcement) and reject path traversal, absolute paths, malformed viewports, and multiline commands.
- `.hatchery/agents/` only accepts canonical hat filenames (`architect.md`, `builder.md`, `reviewer.md`, `qa.md`), rejects unknown files/subdirectories, and rejects Go template delimiters (`{{` / `}}`).
- Every pack directory loaded by `Loader` must include a valid `default` pack.
