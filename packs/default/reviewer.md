## Default Platform Pack — Reviewer Guide (Linux / Firecracker)

- **Repository conventions:** Audit changes against `AGENTS.md`, `openspec/config.yaml`, and `Makefile` contracts, verifying clean architectural boundaries, error handling, concurrency safety, and deterministic unit/integration test coverage.
- **Demo verification:** Confirm `$HATCHERY_SCRATCH_DIR/demo/run.sh` executes real compiled production code or binaries (not hardcoded `echo`/`printf` stubs), produces legible `termshot` `.png` (or `.svg`) evidence matching the planned scenarios, and keeps `$HATCHERY_SCRATCH_DIR/demo/demo.md` human-first without unit test counts, CI logs, or file-by-file changelogs.
- **Scope discipline:** Only require demo states genuinely affected by the change. Surface minor visual or wording polish as non-blocking notes/findings rather than blocking approval.
- **Clean working tree:** Confirm no temporary demo binaries, scratch outputs, or binary assets were staged or committed into the Git repository.
