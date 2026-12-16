# doctor — Onboarding Preflight Engine (`hatchery doctor <project>`)

## Purpose
Validates a target project's end-to-end onboarding readiness across three seams — Control Plane (`control_plane`), Repository (`repo`), and Worker Capabilities (`worker`) — returning a structured `Report` formatted as colored text or JSON.

## Key Files & Symbols
- `doctor.go`: `Seam`, `Status`, `CheckResult`, `Report`, `Options`, `Deps`, `Run`
- `controlplane.go`: `ForgeProber`, `LinearProber`, `HTTPForgeProber`, `RepoPermissions`, `WebhookInfo`, `ErrWebhookScopeUnavailable`
- `repo.go`: `RepoCloner`, `GitRepoCloner`, `SetupRunner`, `ShellSetupRunner`, `SetupResult`
- `worker.go`: `ToolProber`, `ToolProbeResult`, `LocalToolProber`, `SSHToolProber`, `ValidateSSHHost`
- `format.go`: `FormatText`, `FormatJSON`

## Boundaries & Invariants
- All network, Git clone, setup shell, and worker tool probes sit behind injectable interfaces in `Deps` so `doctor_test.go` exercises every seam hermetically with zero live external calls.
- Zero-config repositories must never false-fail: missing optional pack conventions (`AGENTS.md`, `openspec/config.yaml`, `Makefile`) emit `warn`, whereas malformed `.hatchery/` deltas, missing explicitly configured `design_system_path` / `screens_path`, or missing required worker binaries emit `fail`.
- Credentials never appear on command-line `argv`: `GitRepoCloner` uses `executil.WriteGitAskPass` via env vars, and `SSHToolProber` strictly regex-validates both SSH hostnames and tool names before invoking `ssh -- <host>`.
- `setup_command` execution is strictly opt-in via `--run-setup` and runs locally on the host under a scrubbed minimal allowlisted environment (`PATH`, isolated temp `HOME`/`TMPDIR`, optional `LANG`/`LC_ALL`/`DEVELOPER_DIR` — zero secret or token variables).
