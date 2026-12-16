# packs — Platform Packs Loader & Hat Mapping

Loads, validates, and serves Hatchery platform packs (`default`, `ios`, and optional disk overrides) along with prompt-stage-to-hat resolution.

## Contents
- `hats.go` — `Hat` enum (`architect`, `builder`, `reviewer`, `qa`, `""`), `ParseHat`, and `StageHat` mapping across `prompts.AllNames()`.
- `pack.go` — `Pack`, `PackConfig`, `PackConventions`, strict `pack.yaml` parsing/validation, and `HatGuide` / `StageGuide` / `HasTool` helpers.
- `loader.go` — `Loader`, `NewEmbeddedLoader` (backed by `hatchery/packs`), and `NewLoader(dir)` for disk overrides.
