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

- **Linux / Firecracker worker (`software-factory-worker`):** Runs general-purpose builds, `git`, dual-runner `agy` + `opencode` CLI steps (hot-routed per run via `/var/lib/hatchery-config/models.json`), and iOS Mobbin-grounded UI/UX planning + offline iPhone mockup rendering (`ios-planning.ext4` + `hatchery-mockup` + `CredentialMobbin`) inside fresh Firecracker microVMs on a Linux host with controlled TAP/NAT outbound internet, per-step workspace chaining, runtime systemd credential injection (`tmpfs` + log redaction), incremental log capture, and crash recovery.
- **macOS / Xcode worker (`software-factory-worker-ios`):** Runs iOS/Swift builds, `xcodebuild` tests, `96 KiB` chunked `.hatchery/design/approved/` mockup handoffs, and `/usr/bin/lockf`-serialized headless iOS Simulator tasks (including `xcrun simctl io recordVideo` animated `.webp` motion captures) on a Mac connected to the same Hatchet control plane over Tailscale.

![Hatchery architecture](docs/hatchery-architecture.png)

See [architecture.md](architecture.md) for the full design, disk IPC protocol, resource limits, and failure-recovery paths.

## Components

| Binary / Path | Target OS | Role |
| --- | --- | --- |
| `.` (`main.go`, `sandbox.go`, `devflow*.go`, `bugflow*.go`, `exploratory*.go`, `compound.go`, `feedback*.go`) | Linux | Hatchet worker (`software-factory-worker`) that registers the 12-node linear Demo-Driven `dev-flow` DAG, 8-node `bug-flow` DAG, daily/manual `exploratory-flow` QA DAG, daily/manual `compound-flow` eval-gated compounding DAG, 3-node `feedback-flow` external user feedback triage DAG, and `sandbox-job`, renders 20 externalized prompts from `prompts/*.tmpl`, hot-resolves per-run model routing from `/var/lib/hatchery-config/models.json` (`internal/models`) and invokes sandboxed `agy` (`ultra/*`) + `opencode` (`melious/*`) + `openspec` CLI steps with durable OAuth escalation, verifies clean-slate visual demos and uploads PR attachments (`ReplacePRAttachments` + `UpdatePRBody`), drives PR review / auto-merge on Forgejo/GitHub, mirrors status in Linear, and talks to the local runner over `/run/hatchery-runner.sock`. |
| `cmd/hatchery-termshot` | Linux / macOS | Zero-CGO pure-Go terminal screenshot renderer (`/usr/bin/termshot` in Firecracker guests and `~/.local/bin/termshot` on macOS) that executes demo commands (or reads stdin), parses ANSI SGR 16/256/truecolor escape sequences, and renders crisp dark-mode terminal window `.png` / `.svg` visual proof artifacts. |
| `cmd/hatchery-mockup` | Linux / macOS | Offline iPhone `393×852` design-token artboard & SwiftUI-spring motion storyboard CLI (`render` + `validate`, overlaid into `ios-planning.ext4` and installed at `~/.local/bin/hatchery-mockup` on macOS) with an offline external-URL fail-closed scanner, pure-Go RFC 6455 loopback CDP client, and virtual-time animated `.webp` encoding. |
| `cmd/hatchery-runner` | Linux | Hardened, socket-activated systemd service that owns VM admission, Firecracker `jailer` lifecycle, LRU-cached per-project & hard-link-pinned `ios-planning.ext4` rootfs builds, host-side rotating `CredentialMobbin` OAuth refresh caching, incremental log collection, artifact storage, cancellation, and startup recovery. |
| `cmd/hatchery-cd` | Linux / macOS | Privileged, socket-activated Staging CD daemon (`/run/hatchery-cd.sock`, group `hatchery-vm`) that serializes CI-gated `origin/main` deployments (`POST /deploy-staging`, `POST /sync-main`), skips redundant CI waits/rebuilds on docs/OpenSpec-only `main` commits, respects `.rolled-back-sha` pins, and exposes `GET /status` and `POST /rollback-staging`. |
| `cmd/hatchery-guest` | Linux (VM) | Static Go binary compiled as `/init` (PID 1) inside a minimal read-only ext4 rootfs (BusyBox, Go, `git`, `agy` CLI, `opencode` CLI, `openspec`, `termshot`, CA bundle, plus headless Chromium, `hatchery-mockup`, pinned `mobbin/skills`, and `/usr/share/hatchery/mockup-kit/` in `ios-planning.ext4`). Configures `eth0`, mounts `/work` and RAM-only `/run` `tmpfs` for ephemeral secrets, `opencode.json`, and short-lived Mobbin Bearer MCP configs, runs commands as UID `1000`, redacts secrets from logs, publishes heartbeats/logs over raw virtio block devices, and exports workspace archives. |
| `cmd/hatchery-macos` | macOS | Persistent `launchd` Hatchet workers (`com.hatchery.ios-worker` for Prod and `com.hatchery.ios-worker-staging` for Staging, `software-factory-worker-ios`) and on-demand cloud failover workers (`tier=local|cloud`, `worker_id` affinity) that register `ios-sandbox-job` (with APFS copy-on-write `resume_from` workspace chaining + cross-worker Git fallback, per-repo caches, Keychain or headless cloud credentials + ephemeral `opencode.json` + redaction, and Xcode/Simulator hygiene) and worker-pinned `ios-read-log` (`<= 2 MiB` gRPC-safe chunked log streaming up to `32 MiB` for iOS Simulator visual demo bundles). |
| `internal/maccloud` | Shared | Vendor-agnostic `MacHostProvider` interface, NoMac REST v1 adapter, secret-free ephemeral `--state=mem:` Tailscale bootstrapper, and opt-in `Scaler` (`HATCHERY_MAC_CLOUD_PROVIDER=nomac`) for local-first, zero-cost-at-rest cloud macOS failover ([`docs/cloud-macos-failover.md`](docs/cloud-macos-failover.md)). |
| `cmd/hatchery-linear` | Linux | Lightweight Go webhook receiver exposing `POST /webhooks/linear`, `POST /webhooks/github`, and `POST /webhooks/feedback/{source}/{project}` (Tailscale Funnel), plus `POST /webhooks/forgejo`; verifies HMAC signatures before JSON parsing, filters self-authored bot events, routes `Bug`-labeled issues to `bug-flow`, feature issues to `dev-flow`, and TestFlight / generic feedback submissions to `feedback-flow`, and emits `linear:human:response`, `forge:pr:event`, and `forge:ci:status` Hatchet events. |
| `internal/feedback` | Shared | Pluggable external user-feedback domain (`Source` interface), Apple App Store Connect / TestFlight REST v1 adapter (`ES256` JWTs, `X-Apple-Signature` verification, screenshot + `crashLog` hydration, `/v1/webhooks` registration & ping), generic signed webhook adapter (`X-Hatchery-Signature`), and atomic `0600` idempotency seen-ledger. |
| `cmd/hatchery-ui` | Linux / macOS | On-demand Light/Dark Technical Blueprint Factory Cockpit HTTP/SSE server on `127.0.0.1:8110` behind tailnet-only Tailscale Serve (`https://homedesktop.tailde98db.ts.net:8462`), enforcing fail-closed `Tailscale-User-Login` auth, bridging cursor-resumable Hatchet Durable Streams (`cockpit:run:<id>`), and serving `HATCHERY_UI_ADMINS`-gated atomic `/var/lib/hatchery-config/models.json` routing in `Settings → Models`. |
| `internal/models` | Shared | Hot-reloaded `/var/lib/hatchery-config/models.json` catalog, named profiles (`melious-reviews`, `all-ultra`), `RequiresVision` modality guardrails, and atomic `SaveAtomic` persistence. |
| `internal/cockpit` | Shared | Self-contained Factory domain projector, clickable multi-phase ledger mapper, single-slot VM FIFO queue resolver, dual-tenant Prod/Staging reader, and per-model USD cost estimator. |
| `internal/trajectory` | Shared | Unified NDJSON trajectory parser and incremental `StreamAccumulator` for `agy --output-format stream-json` and `opencode --format json`, secret redaction (including `MELIOUS_API_KEY` / `sk-mel-*`), behavioral summaries, and Harbor `ATIF-v1.6` persistence. |
| `internal/linear` | Shared | Linear GraphQL API client with `client_credentials` OAuth App (`actor=app`) auth, per-stage `createAsUser` comment personas, `UploadFile` screenshot persistence, `CreateIssueRelation` linked-feedback relations, `Testing` state bootstrap + project issue queries, project registry loader, and HMAC-SHA256 webhook verification/routing (`ActionTriggerBugFlow` / `ActionTriggerFlow`). |
| `internal/forge` | Shared | Git-host-agnostic `Provider` interface with Forgejo API v1 and GitHub REST/GraphQL (GitHub App) clients and webhook classifiers for Plan PRs, draft/ready code PRs, PR body updates and attachment replacement, PR reviews/comments, CI status polling, and failing job stdout extraction. |
| `internal/microvm` | Shared | Block-device framing, progress/heartbeat records, request validation, and size/timeout constants shared between worker, runner, and guest. |
| `evals/` | Linux / macOS | Self-hosted [Harbor](https://github.com/harbor-framework/harbor) evaluation harness (`AgyAgent`, `HatcheryFirecrackerEnvironment`, `atif_converter`, `verifiers`, `langfuse_reporter`, and `runner/run_suite.py`) for deterministic + ATIF trajectory testing and Langfuse v4 Dataset Experiment A/B gating. See [`evals/README.md`](evals/README.md). |

## Workflows

| Workflow | Worker | Description |
| --- | --- | --- |
| `dev-flow` | `software-factory-worker` | Unified 12-node linear Demo-Driven Linear + Forgejo/GitHub software development DAG (`intake` → `propose-and-review` → `design-and-review` → `specs-and-tasks` → `plan-demo` → `open-wip-pr` → `apply-change` → `code-review` → `ci-and-fix` → `pr-review` → `archive-change` → `conclude`) with separate `[Proposal]` and `[Design]` PR gates (augmented for iOS `ui_design` projects with Mobbin-grounded concept `.png` boards, full state `.png` + animated `*-motion.webp` storyboards, SwiftUI motion specs, out-of-band `ApprovedDesignBundleKey` + `96 KiB` chunked macOS handoff, and `ui_impact: false` fast-path; skipped fail-closed on non-iOS repos), cross-model `demo-plan.md`, quiet multi-agent `code-review` + clean-slate `demo-run` (including `/usr/bin/lockf` Simulator animated `.webp` recordings) + multimodal `demo-verify` (with Criterion 5 Approved-Mockup-vs-Live-App QA), clean visual Demo Walkthrough PR descriptions with native Forgejo attachments, post-PR-approval `archive-change` on `BaseBranch`, and optional hybrid macOS routing. See [`docs/dev-flow.md`](docs/dev-flow.md), [`docs/ui-ux-mobbin-flow.md`](docs/ui-ux-mobbin-flow.md), and [`deploy/dev-flow-input.json`](deploy/dev-flow-input.json). |
| `bug-flow` | `software-factory-worker` | Autonomous 8-node linear TDD bugfix DAG (`intake` → `reproduce` → `fix-bug` → `open-pr` → `code-review` → `ci-and-fix` → `merge-pr` → `conclude`) triggered by `Bug`-labeled Linear issues or `exploratory-flow`: writes a failing regression test first (short-circuiting with zero PR when `already_fixed`), fixes root cause without `openspec/changes/` ceremony, runs multi-agent PR review + CI (`forge` or `local`), auto-merges green approved PRs, and concludes to **`Testing`**. See [`docs/bug-flow.md`](docs/bug-flow.md) and [`deploy/bug-flow-input.json`](deploy/bug-flow-input.json). |
| `exploratory-flow` | `software-factory-worker` | Daily/manual 2-node closed-loop QA workflow (`verify-testing` → `explore-and-file`, cron `0 2 * * *`): independently verifies `Testing` issues to **`Done`** (or reopens/escalates after `MaxFixAttempts = 2`), hunts for 2x-reproducible regressions, files deduplicated `Bug`-labeled Linear issues, and dispatches `bug-flow`. See [`docs/bug-flow.md`](docs/bug-flow.md) and [`deploy/exploratory-flow-input.json`](deploy/exploratory-flow-input.json). |
| `compound-flow` | `software-factory-worker` | Daily/manual 4-node eval-gated compounding DAG (`mine-traces` → `propose-compound` → `eval-gate` → `open-compound-pr`, cron `0 3 * * *`): mines 24h Langfuse friction digests, proposes allowlisted skill/instruction/linter (and iOS `DesignSystemPath`) fixes within a `+25` `AGENTS.md` line budget, gates on Harbor `run_suite.py compare` (including iOS UI/UX positive & negative-control evals), and opens `[Compound YYYY-MM-DD]` PRs with embedded scorecards. See [`docs/dev-flow.md`](docs/dev-flow.md) and [`deploy/compound-flow-input.json`](deploy/compound-flow-input.json). |
| `feedback-flow` | `software-factory-worker` | Webhook/manual 3-node external user feedback capture & multimodal triage DAG (`ingest-and-persist` → `triage-submission` → `record-triage`, concurrency `1` per project): verifies Apple TestFlight (`X-Apple-Signature`) or custom (`X-Hatchery-Signature`) webhooks, uploads expiring screenshots permanently to Linear via `fileUpload`, runs two-step credential-isolated Firecracker vision triage (`feedback_triager`) against `BaseBranch` and existing Linear issues, and files standalone `Backlog` issues labeled `User Feedback` (linking matching existing issues via Linear `related` relations) without ever auto-triggering `bug-flow` or `dev-flow`. See [`docs/feedback-triage-flow.md`](docs/feedback-triage-flow.md), [`deploy/sync-asc-feedback.sh`](deploy/sync-asc-feedback.sh), and [`deploy/feedback-flow-input.json`](deploy/feedback-flow-input.json). |
| `sandbox-job` | `software-factory-worker` | Runs an arbitrary shell `command` in `/work/workspace` inside a Firecracker microVM. Supports starting empty, unpacking a staged `.tar`/`.tar.gz` `bundle`, or cloning a prior run's saved `workspace.ext4` via `resume_from`. |
| `ios-sandbox-job` / `ios-read-log` | `software-factory-worker-ios` | Runs shell commands (`xcodebuild`, `swift test`, `xcrun simctl`, etc.) on macOS in a per-run APFS copy-on-write workspace (supporting `resume_from` chaining) or a local `working_dir` under `$HOME`, saving bounded `32 MiB` logs and streaming full log artifacts in `2 MiB` chunks via `ios-read-log`. |

## Isolation, Networking & Block-Device IPC (Linux)

Firecracker guests boot with **no host directory mounts** and a single virtio-net interface (`eth0`, `10.200.0.2/30`) attached to host TAP device `hatchery-tap0`. Host `iptables`/`ip6tables` rules (`deploy/hatchery-net.sh`) allow outbound public internet + DNS (`10.200.0.1:53`) while dropping all inbound connections and all traffic to host ports, RFC1918 LANs, Docker, Tailscale, and link-local subnets. Host ↔ guest job IPC happens strictly over four virtio block devices (configured in [`cmd/hatchery-runner/vm.json`](cmd/hatchery-runner/vm.json)) plus a RAM-only `/run` `tmpfs` for ephemeral secrets:

1. `/dev/vda` (`rootfs.ext4`, read-only): Guest supervisor (`/init`), BusyBox, `bash`, Go toolchain, `git`, `agy` CLI, `opencode` CLI, `openspec`, `termshot`, and CA certificates.
2. `/dev/vdb` (`source.img`, read-only, `0600`): Length-prefixed JSON `GuestInput`, optional runtime secrets (deleted on VM exit), and optional workspace tar bundle (up to 256 MiB).
3. `/dev/vdc` (`result.img`, read/write): Final `GuestResult` frame, 512-byte heartbeat/progress sector, 8 MiB `stdout` and 8 MiB `stderr` buffers, and optional compressed `workspace.tar.gz` export (up to 128 MiB).
4. `/dev/vdd` (`workspace.ext4`, read/write): 8 GiB sparse ext4 workspace disk (reflink/sparse copy), synced periodically and retained for `resume_from`.

## Deployment

### Linux host (Hatchet worker + Firecracker runner + Linear webhook bridge + Factory Cockpit UI)

Follow [`deploy/firecracker.md`](deploy/firecracker.md) to build the guest rootfs (`deploy/build-guest.sh`), warm up the LRU-pinned iOS planning rootfs (`deploy/ios-planning.Dockerfile` → `ios-planning.ext4`), provision Mobbin OAuth via standalone PKCE (`./deploy/sync-mobbin-oauth.sh`, minting a dedicated `Hatchery Runner` session separate from Antigravity Desktop), install Firecracker/jailer, configure TAP/NAT (`hatchery-net.service`), and enable `hatchery-runner.socket`, `hatchery-runner.service`, `hatchery-cd.socket`, `hatchery-cd.service`, `hatchery-cd-sync.timer`, `hatchery.service`, `hatchery-staging.service`, `hatchery-linear.service` (exposed publicly on `/webhooks/linear`, `/webhooks/github`, and `/webhooks/feedback` via Tailscale Funnel), and `hatchery-ui.service` (exposed exclusively on the tailnet via Tailscale Serve at `https://homedesktop.tailde98db.ts.net:8462` and redeployed zero-drain via `deploy/deploy-ui.sh`).

### macOS host (iOS worker)

Build and install the macOS worker binary and LaunchAgents (Prod `com.hatchery.ios-worker` and optional Staging `com.hatchery.ios-worker-staging` for `hatchery-ios-test`):

```bash
go build -trimpath -o ~/.local/bin/hatchery-macos ./cmd/hatchery-macos
go build -trimpath -o ~/.local/bin/termshot ./cmd/hatchery-termshot
go build -trimpath -o ~/.local/bin/hatchery-mockup ./cmd/hatchery-mockup
cp deploy/com.hatchery.ios-worker.plist ~/Library/LaunchAgents/
cp deploy/com.hatchery.ios-worker-staging.plist ~/Library/LaunchAgents/
# Edit paths and Hatchet server URLs in the plists if needed, then load:
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.hatchery.ios-worker.plist
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.hatchery.ios-worker-staging.plist
```

`hatchery-macos` puts `~/.opencode/bin` and `~/.local/bin` on `PATH` (alongside Homebrew `ffmpeg` and `webp` for animated `.webp` Simulator recordings), reads connection settings from `HATCHET_CLIENT_SERVER_URL` / `HATCHET_CLIENT_HOST_PORT`, loads the Hatchet API token from `HATCHET_CLIENT_TOKEN` or the macOS login Keychain (`hatchet` CLI `default` or `staging` profile), and loads the Melious API key from macOS Keychain (`service: "hatchery-melious"`) for `CredentialMelious` `opencode` review steps.

### Onboarding a new project

Follow [`docs/project-onboarding.md`](docs/project-onboarding.md) for the six-layer repository, CI/SonarQube, Forgejo webhook, Linear state, macOS Simulator `lockf` queue, and `/etc/hatchery/projects.json` onboarding runbook and zero-job smoke-test checklist.

For Staging/Prod Hatchet tenant isolation, Continuous Deployment to Staging (`hatchery-cd`, `rollback-staging.sh`, `verify-staging-e2e.sh`), drain-gated promotion, per-project Firecracker `Dockerfile` rootfs overlays, and local Hatchery development + Staging CD, see [`docs/staging-and-self-hosting.md`](docs/staging-and-self-hosting.md).

For the shipped iOS-only Mobbin-grounded UI/UX designer workflow, visual `[Proposal]`/`[Design]` mockup PRs, standalone PKCE Mobbin OAuth (`deploy/sync-mobbin-oauth.sh`), `ios-planning.ext4` + `hatchery-mockup`, out-of-band approved design handoff, and animated `.webp` SwiftUI motion verification (with non-iOS UI design skipped fail-closed), see [`docs/ui-ux-mobbin-flow.md`](docs/ui-ux-mobbin-flow.md).

For the active on-demand Factory Cockpit UI (`cmd/hatchery-ui` on `127.0.0.1:8110` behind tailnet-only Tailscale Serve at `https://homedesktop.tailde98db.ts.net:8462`, redeployed zero-drain via `deploy/deploy-ui.sh`), live sandbox `stream-json` bridge, `Settings → Models` routing, and Technical Instrument Motion specification, see [`docs/factory-cockpit.md`](docs/factory-cockpit.md) and the approved Light/Dark reference blueprint [`docs/designs/factory-cockpit/cockpit-blueprint.html`](docs/designs/factory-cockpit/cockpit-blueprint.html).

For dual-runner (`agy` + `opencode`) execution, Melious GLM 5.3 / 5.3-Flash routing (`CredentialMelious`), and hot-reloaded `/var/lib/hatchery-config/models.json` configuration, see [`docs/model-routing-and-opencode.md`](docs/model-routing-and-opencode.md).

For on-demand Cloud macOS Failover (`tier=local|cloud` Hatchet affinity, cross-worker `ResumeFrom` Git fallback, vendor-agnostic `internal/maccloud.MacHostProvider` + NoMac REST v1 adapter, ephemeral `--state=mem:` Tailscale `tag:hatchery-cloud-ios` ACL, and systemd drop-in activation), see [`docs/cloud-macos-failover.md`](docs/cloud-macos-failover.md).

For project-agnostic external user feedback capture & multimodal triage (`feedback-flow`, `POST /webhooks/feedback/{source}/{project}`, permanent Linear `fileUpload` screenshot persistence, two-step credential-isolated Firecracker `feedback_triager` vision triage, linked `Backlog` feedback intake, and zero-echo App Store Connect TestFlight provisioning via `deploy/sync-asc-feedback.sh`), see [`docs/feedback-triage-flow.md`](docs/feedback-triage-flow.md).

## Development & Testing

```bash
make check      # fmt-check, golangci-lint (linux+darwin, gosec), vet, build, race tests, tidy-check
make build-ui   # compile ./cmd/hatchery-ui Factory Cockpit binary
make security   # govulncheck ./..., gitleaks git, and trivy fs (when installed)
```
