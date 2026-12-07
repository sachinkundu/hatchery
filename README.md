# Hatchery

[![CI](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery/actions/workflows/ci.yml/badge.svg)](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery/actions?workflow=ci.yml)
[![Nightly Security](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery/actions/workflows/security-nightly.yml/badge.svg)](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery/actions?workflow=security-nightly.yml)
[![Quality Gate Status](https://homedesktop.tailde98db.ts.net:8461/api/project_badges/measure?project=hatchery&metric=alert_status)](https://homedesktop.tailde98db.ts.net:8461/dashboard?id=hatchery)
[![Coverage](https://homedesktop.tailde98db.ts.net:8461/api/project_badges/measure?project=hatchery&metric=coverage)](https://homedesktop.tailde98db.ts.net:8461/component_measures?id=hatchery&metric=coverage)
[![Security Rating](https://homedesktop.tailde98db.ts.net:8461/api/project_badges/measure?project=hatchery&metric=security_rating)](https://homedesktop.tailde98db.ts.net:8461/dashboard?id=hatchery)
[![Reliability Rating](https://homedesktop.tailde98db.ts.net:8461/api/project_badges/measure?project=hatchery&metric=reliability_rating)](https://homedesktop.tailde98db.ts.net:8461/dashboard?id=hatchery)
[![Maintainability Rating](https://homedesktop.tailde98db.ts.net:8461/api/project_badges/measure?project=hatchery&metric=sqale_rating)](https://homedesktop.tailde98db.ts.net:8461/dashboard?id=hatchery)

Hatchery is the execution layer of a self-hosted **software factory** built on [Hatchet](https://hatchet.run/) and [Firecracker](https://firecracker-microvm.github.io/).

Hatchet handles workflow scheduling, retries, concurrency limits, logs, and OpenTelemetry traces, while Hatchery runs workloads across dedicated workers:

- **Linux / Firecracker worker (`software-factory-worker`):** Runs general-purpose builds, `git`, and `agy` CLI steps inside fresh Firecracker microVMs on a Linux host with controlled TAP/NAT outbound internet, per-step workspace chaining, runtime systemd credential injection (`tmpfs` + log redaction), incremental log capture, and crash recovery.
- **macOS / Xcode worker (`software-factory-worker-ios`):** Runs iOS/Swift builds, `xcodebuild` tests, and headless iOS Simulator tasks on a Mac connected to the same Hatchet control plane over Tailscale.

![Hatchery architecture](docs/hatchery-architecture.png)

See [architecture.md](architecture.md) for the full design, disk IPC protocol, resource limits, and failure-recovery paths.

## Components

| Binary / Path | Target OS | Role |
| --- | --- | --- |
| `.` (`main.go`, `sandbox.go`, `devflow*.go`) | Linux | Hatchet worker (`software-factory-worker`) that registers `dev-flow`, its OpenSpec sub-flows (`openspec-plan-flow`, `openspec-implement-flow`, `code-review-flow`), and `sandbox-job`, renders externalized prompts from `prompts/*.tmpl`, invokes sandboxed `agy` + `openspec` CLI steps with durable OAuth escalation, drives Proposal/Design/Code PR review on Forgejo/GitHub, mirrors status in Linear, and talks to the local runner over `/run/hatchery-runner.sock`. |
| `cmd/hatchery-runner` | Linux | Hardened, socket-activated systemd service that owns VM admission, Firecracker `jailer` lifecycle, incremental log collection, artifact storage, cancellation, and startup recovery. |
| `cmd/hatchery-guest` | Linux (VM) | Static Go binary compiled as `/init` (PID 1) inside a minimal read-only ext4 rootfs (BusyBox, Go, `git`, `agy` CLI, CA bundle). Configures `eth0`, mounts `/work` and RAM-only `/run` `tmpfs` for ephemeral secrets, runs commands as UID `1000`, redacts secrets from logs, publishes heartbeats/logs over raw virtio block devices, and exports workspace archives. |
| `cmd/hatchery-macos` | macOS | Persistent `launchd` Hatchet worker (`software-factory-worker-ios`) that registers `ios-sandbox-job` for Xcode and iOS Simulator workloads. |
| `cmd/hatchery-linear` | Linux | Lightweight Go webhook receiver exposing `POST /webhooks/linear` (Tailscale Funnel), `POST /webhooks/forgejo`, and `POST /webhooks/github`; verifies HMAC signatures, filters self-authored bot events, triggers `dev-flow`, and emits `linear:human:response`, `forge:pr:event`, and `forge:ci:status` Hatchet events. |
| `internal/linear` | Shared | Linear GraphQL API client with `client_credentials` OAuth App (`actor=app`) auth, per-stage `createAsUser` comment personas, project registry loader, and HMAC-SHA256 webhook verification/routing. |
| `internal/forge` | Shared | Git-host-agnostic `Provider` interface with Forgejo API v1 and GitHub REST/GraphQL (GitHub App) clients and webhook classifiers for Plan PRs, draft/ready code PRs, PR reviews/comments, CI status polling, and failing job stdout extraction. |
| `internal/microvm` | Shared | Block-device framing, progress/heartbeat records, request validation, and size/timeout constants shared between worker, runner, and guest. |

## Workflows

| Workflow | Worker | Description |
| --- | --- | --- |
| `dev-flow` | `software-factory-worker` | 8-node Linear + Forgejo/GitHub software development orchestrator (`intake` → `plan-and-review` → `open-pr` → `implement-and-review` → `ci-and-fix` → `pr-review` → `archive-change` → `conclude`) delegating planning, implementation, and review to OpenSpec child sub-flows (`openspec-plan-flow`, `openspec-implement-flow`, `code-review-flow`), with separate `[Proposal]` and `[Design]` PR gates, post-PR-approval `archive-change` on `BaseBranch`, and optional hybrid macOS routing. See [`docs/dev-flow.md`](docs/dev-flow.md) and [`deploy/dev-flow-input.json`](deploy/dev-flow-input.json). |
| `openspec-plan-flow` | `software-factory-worker` | Child sub-flow executing OpenSpec planning: auto-bootstraps `openspec/` if missing, generates & reviews `proposal.md` (separate `[Proposal]` PR), generates & reviews `design.md` from repo architecture (separate `[Design]` PR), and generates delta `specs/**` + `tasks.md` verified by `openspec validate --strict`. |
| `openspec-implement-flow` | `software-factory-worker` | Child sub-flow running `apply-change` over `tasks.md` looped against `code-review-flow` while keeping `openspec/changes/<change-id>/` active on the Code PR branch for human review. |
| `code-review-flow` | `software-factory-worker` | Parallel multi-angle review sub-flow (`openspec-verify`, `code-quality-review`, `security-sast-review` → `aggregate-verdict`) invoked during implementation and PR feedback rounds. |
| `sandbox-job` | `software-factory-worker` | Runs an arbitrary shell `command` in `/work/workspace` inside a Firecracker microVM. Supports starting empty, unpacking a staged `.tar`/`.tar.gz` `bundle`, or cloning a prior run's saved `workspace.ext4` via `resume_from`. |
| `ios-sandbox-job` | `software-factory-worker-ios` | Runs shell commands (`xcodebuild`, `swift test`, `xcrun simctl`, etc.) on macOS in a per-run workspace or a local `working_dir` under `$HOME`, saving bounded logs and artifacts locally. |

## Isolation, Networking & Block-Device IPC (Linux)

Firecracker guests boot with **no host directory mounts** and a single virtio-net interface (`eth0`, `10.200.0.2/30`) attached to host TAP device `hatchery-tap0`. Host `iptables`/`ip6tables` rules (`deploy/hatchery-net.sh`) allow outbound public internet + DNS (`10.200.0.1:53`) while dropping all inbound connections and all traffic to host ports, RFC1918 LANs, Docker, Tailscale, and link-local subnets. Host ↔ guest job IPC happens strictly over four virtio block devices (configured in [`cmd/hatchery-runner/vm.json`](cmd/hatchery-runner/vm.json)) plus a RAM-only `/run` `tmpfs` for ephemeral secrets:

1. `/dev/vda` (`rootfs.ext4`, read-only): Guest supervisor (`/init`), BusyBox, Go toolchain, `git`, `agy` CLI, and CA certificates.
2. `/dev/vdb` (`source.img`, read-only, `0600`): Length-prefixed JSON `GuestInput`, optional runtime secrets (deleted on VM exit), and optional workspace tar bundle (up to 256 MiB).
3. `/dev/vdc` (`result.img`, read/write): Final `GuestResult` frame, 512-byte heartbeat/progress sector, 8 MiB `stdout` and 8 MiB `stderr` buffers, and optional compressed `workspace.tar.gz` export (up to 128 MiB).
4. `/dev/vdd` (`workspace.ext4`, read/write): 2 GiB ext4 workspace disk (reflink/sparse copy), synced periodically and retained for `resume_from`.

## Deployment

### Linux host (Hatchet worker + Firecracker runner + Linear webhook bridge)

Follow [`deploy/firecracker.md`](deploy/firecracker.md) to build the guest rootfs (`deploy/build-guest.sh`), install Firecracker/jailer, configure TAP/NAT (`hatchery-net.service`), and enable `hatchery-runner.socket`, `hatchery-runner.service`, `hatchery.service`, and `hatchery-linear.service` (exposed publicly on `/webhooks/linear` via Tailscale Funnel).

### macOS host (iOS worker)

Build and install the macOS worker binary and LaunchAgent:

```bash
go build -trimpath -o ~/.local/bin/hatchery-macos ./cmd/hatchery-macos
cp deploy/com.hatchery.ios-worker.plist ~/Library/LaunchAgents/
# Edit paths and Hatchet server URLs in the plist if needed, then load:
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.hatchery.ios-worker.plist
```

`hatchery-macos` reads connection settings from `HATCHET_CLIENT_SERVER_URL` / `HATCHET_CLIENT_HOST_PORT` and loads the Hatchet API token from `HATCHET_CLIENT_TOKEN` or the macOS login Keychain (`hatchet` CLI `default` profile).

## Development & Testing

```bash
make check      # fmt-check, golangci-lint (linux+darwin, gosec), vet, build, race tests, tidy-check
make security   # govulncheck ./...
```
