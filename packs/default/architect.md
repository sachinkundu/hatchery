## Default Platform Pack — Architect Guide (Linux / Firecracker)

- **Execution environment:** Planning, implementation, and verification run inside isolated Linux Firecracker microVMs (`runner: firecracker`, `ci_mode: local`).
- **Repository conventions:** Read `AGENTS.md`, `openspec/config.yaml` (when present), and `Makefile` (when present) before locking down architecture or demo plans.
- **Change-scoped verification & demos:** Design scenarios around real compiled binaries, CLI commands, HTTP/API handlers, or consumer programs driven end-to-end against production code — never mock stubs or hardcoded `echo`/`printf` outputs.
- **Visual proof (`termshot`):** When a demo plan calls for visual captures of CLI, backend, library, or API behavior, specify `termshot --title "<Scenario>" --out "$HATCHERY_SCRATCH_DIR/demo/assets/<slug>.png" -- <command>` (adding `--allow-error` for intentional error-handling demonstrations). Keep captures focused on states genuinely affected by the change.
- **Out-of-repo scratch:** Keep all demo scripts, temporary binaries, and generated visual assets under `$HATCHERY_SCRATCH_DIR/` (never inside the Git working tree).
