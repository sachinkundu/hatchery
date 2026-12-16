## Default Platform Pack — Builder Guide (Linux / Firecracker)

- **Execution environment:** Code builds, tests, and demo runs execute inside a Linux Firecracker microVM (`runner: firecracker`, `ci_mode: local`) with `git`, POSIX `sh`, and `termshot`.
- **Unit-first testing pyramid:** Cover domain logic, validation, persistence, and error handling with fast deterministic unit and integration tests. Follow `AGENTS.md`, `openspec/config.yaml`, and `Makefile` targets.
- **Local verification (`ci_mode: local`):** Run fast static checks and targeted package tests while iterating, then run the repository's full verification command once before finishing.
- **POSIX demo harness (`$HATCHERY_SCRATCH_DIR/demo/run.sh`):**
  - Keep `$HATCHERY_SCRATCH_DIR/demo/run.sh` POSIX `sh`-compatible, double-quote all paths, and verify syntax with `sh -n "$HATCHERY_SCRATCH_DIR/demo/run.sh"`.
  - Compile any temporary consumer/demo driver binary under `$HATCHERY_SCRATCH_DIR/demo/bin/` so `git status --porcelain` stays completely clean.
  - Capture CLI/API/library output with `termshot --title "<Scenario>" --out "$HATCHERY_SCRATCH_DIR/demo/assets/<slug>.png" -- <command>` and have `$HATCHERY_SCRATCH_DIR/demo/run.sh` generate `$HATCHERY_SCRATCH_DIR/demo/demo.md` itself.
  - Never commit files from `$HATCHERY_SCRATCH_DIR` into the repository.
