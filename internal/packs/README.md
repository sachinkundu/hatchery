# packs — Platform Packs Loader, Repo Delta & Config Merger

Loads, validates, and serves Hatchery platform packs (`default`, `ios`, and optional disk overrides via `HATCHERY_PACKS_DIR`), loads optional target-repo `.hatchery/` config and hat markdown deltas, and merges 3-tier project configuration (`Pack Defaults < Repo .hatchery/config.yaml < Registry ProjectConfig`).

## Contents
- `hats.go` — `Hat` enum (`architect`, `builder`, `reviewer`, `qa`, `""`), `ParseHat`, and `StageHat` mapping across `prompts.AllNames()`.
- `pack.go` — `Pack`, `PackConfig`, `PackConventions`, strict `pack.yaml` parsing/validation, and `HatGuide` / `StageGuide` / `HasTool` helpers.
- `loader.go` — `EnvPacksDir`, `Loader`, `NewEmbeddedLoader`, `NewLoader(dir)`, `NewLoaderFromEnv()`, and `os.OpenRoot`-confined bounded non-symlink file readers.
- `project_delta.go` — `RepoConfig`, `RepoUIDesignConfig`, `ProjectDelta`, `LoadProjectDelta(repoRoot)`, and `LoadProjectDeltaFromFS(fsys)` for optional `.hatchery/config.yaml` and `.hatchery/agents/*.md`.
- `merge.go` — `EffectiveProjectConfig`, 3-tier `MergeProjectConfig`, and `ResolveStageGuidance`.
