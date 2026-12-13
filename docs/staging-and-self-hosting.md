# Staging/Prod Tenant Isolation, Per-Project Firecracker Rootfs, and Hatchery Self-Hosting

> **Tracking Ticket:** [SAC-384](https://linear.app/sachinkundu/issue/SAC-384/stagingprod-tenant-isolation-per-project-firecracker-rootfs-and) (`hatchery` · `P-SAC-14`)

This document specifies how Hatchery evolves safely while production projects (such as `polestr`) are actively running on the factory, how each project supplies its own Linux Firecracker runtime dependencies without bloating Hatchery's base guest image, and how `hatchery` itself is developed, continuously deployed to Staging, verified, and promoted to Production.

---

## Problem Statement

1. **In-flight production runs break on DAG changes:** Hatchet persists durable checkpoints and reads upstream outputs by **DAG task name** (`ctx.ParentOutput(parent, &state)` in [`devflow.go`](../devflow.go)). Renaming a node (for example, `open-pr` → `open-wip-pr`), changing `devFlowState` contracts incompatibly, or restarting `hatchery.service` with a changed DAG shape while a `polestr` ticket is parked in `Plan Review`, `In Progress`, or `PR Review` can break active runs.
2. **A single monolithic Firecracker rootfs does not scale across projects:** Today [`deploy/build-guest.sh`](../deploy/build-guest.sh) builds one shared `rootfs.ext4` (`1.5 GiB`) containing BusyBox, `bash`, `git`, `agy`, `opencode`, `openspec`, `termshot`, and `/go`. Hatchery cannot — and should not — know or pre-bake every onboarded project's compilers, linters, C toolchains, or package managers (including `hatchery`'s own `make check` dependencies: `make`, `golangci-lint`, `gcc`/libc-dev for `go test -race`, and `uv`).
3. **Factory evolution requires a hard deploy boundary:** An experimental or broken `hatchery` commit must never auto-deploy onto the live Production worker — otherwise a regression could brick the live factory serving `polestr`.

---

## Target Architecture

```mermaid
flowchart LR
    LIN["Linear & Forgejo Webhooks"] --> BRIDGE["hatchery-linear (:8100)"]

    subgraph HATCHET["Single Hatchet Server (homedesktop:8450)"]
        PT["Prod Tenant (hatchet-token)"]
        ST["Staging Tenant (hatchet-staging-token)"]
    end

    BRIDGE -->|"env: prod (polestr)"| PT
    BRIDGE -->|"env: staging (hatchery-test, hatchery-ios-test)"| ST

    PT --> PW["hatchery.service (/opt/hatchery)"]
    ST --> SW["hatchery-staging.service (/opt/hatchery-staging)"]

    PW --> RUNNER["Shared hatchery-runner.socket"]
    SW --> RUNNER

    RUNNER --> IMG["Cached Per-Project Rootfs (<repo>-<sha256>.ext4 + 5-Binary Overlay)"]

    DEV["1. Local Dev / /launch-epic PR"] --> PR["Forgejo PR Merged to main"]
    PR -->|"2. hatchery-cd (CI-gated deploy-staging.sh)"| SW
    SW -->|"3. verify-staging-e2e.sh on hatchery-test + ios-worker-staging"| PROMOTE["4. promote-prod.sh (Drain Check: 0 Active Prod Runs)"]
    PROMOTE -->|"Atomic Binary + Prompt Swap"| PW
```

---

## 1. Production vs. Staging Tenant Isolation (Zero Workflow Replication)

### Why Separate Hatchet Tenants (Instead of Code Duplication or Namespaces)

Hatchet is natively multi-tenant inside the single Coolify deployment on `homedesktop` (`127.0.0.1:8091` HTTP / `127.0.0.1:8092` gRPC) — no second database, queue, or container stack is required. Every workflow definition, DAG version, worker pool, cron schedule, and event stream is scoped strictly by `(tenant_id, workflow_name)`:

- **Zero workflow replication:** Both tenants run the exact same workflow names (`dev-flow`, `bug-flow`, `exploratory-flow`, `compound-flow`, `sandbox-job`, `ios-sandbox-job`) and event keys (`forge:pr:event`, `forge:ci:status`, `linear:human:response`) with zero Go code duplication.
- **Cleaner than `HATCHET_CLIENT_NAMESPACE`:** While the Hatchet Go SDK also supports `HATCHET_CLIENT_NAMESPACE=staging_`, separate Tenants provide a clean top-left tenant switcher in the Hatchet UI, zero `staging_` prefix clutter in logs/traces, and completely independent cron schedules and worker pools.
- **Zero interference with Production:** Deploying a renamed DAG node (`open-wip-pr`), modified prompt template, or experimental workflow to `hatchery-staging.service` updates only `(staging_tenant_id, "dev-flow")`. Active `polestr` runs on `(prod_tenant_id, "dev-flow")` remain untouched until explicit promotion.

### `homedesktop` Systemd & Credential Layout

| Component | Production | Staging |
| :--- | :--- | :--- |
| **Systemd unit** | `hatchery.service` | `hatchery-staging.service` |
| **Binary & prompts dir** | `/opt/hatchery/{hatchery,prompts}` | `/opt/hatchery-staging/{hatchery,prompts}` |
| **Hatchet token (`0600`)** | `/etc/hatchery/hatchet-token` | `/etc/hatchery/hatchet-staging-token` |
| **Project registry (`0600`)** | `/etc/hatchery/projects.json` | `/etc/hatchery/projects-staging.json` |
| **Model routing config (`0644`, RO mount)** | `BindReadOnlyPaths=-/var/lib/hatchery-config` (`HATCHERY_MODELS_FILE=/var/lib/hatchery-config/models.json`) | `BindReadOnlyPaths=-/var/lib/hatchery-config` (`HATCHERY_MODELS_FILE=/var/lib/hatchery-config/models.json`) |
| **Firecracker runner** | Shared `/run/hatchery-runner.sock` (`LoadCredential=melious-api-key`) | Shared `/run/hatchery-runner.sock` (`LoadCredential=melious-api-key`) |
| **macOS worker** | `com.hatchery.ios-worker` (`deploy/com.hatchery.ios-worker.plist`, `HATCHET_PROFILE=default`) | `com.hatchery.ios-worker-staging` (`deploy/com.hatchery.ios-worker-staging.plist`, `HATCHET_PROFILE=staging`) |

- **Shared `hatchery-runner.socket` works without modification:** Firecracker job directories are keyed by Hatchet's unique `<workflow-run-id>-<stage>-<cycle>` UUID ([`sandbox.go`](../sandbox.go)). If one tenant is using the VM slot, [`cmd/hatchery-runner/jobs.go`](../cmd/hatchery-runner/jobs.go) returns `409 runner is busy` and `sandboxPoller` queues cleanly (`"Waiting for a sandbox slot on homedesktop"`) until the active microVM finishes.
- **macOS Simulator serialization:** If an optional `com.hatchery.ios-worker-staging` LaunchAgent is enabled for testing `cmd/hatchery-macos` changes on `hatchery-ios-test`, it shares the existing `/usr/bin/lockf -k` FIFO lock (`/tmp/hatchery-ios-sim.lock`) with Production and Forgejo CI (see [`docs/project-onboarding.md`](project-onboarding.md)).
- **Staging Durable Streams entitlement:** After provisioning the Staging Hatchet tenant, enable `durable_streams` in Hatchet's `tenant_entitlement` table (`UPDATE tenant_entitlement SET durable_streams = true WHERE tenant_id = '<staging-tenant-id>';`) so live Factory Cockpit SSE streaming and stream-backed floor heartbeats work on Staging.

### Single-Funnel Multi-Tenant Webhook Routing & Hard Project Lock

Rather than exposing a second Tailscale Funnel or maintaining duplicate Forgejo webhook URLs, the single `hatchery-linear.service` on `127.0.0.1:8100` routes per project:

1. **Extend `linear.ProjectConfig` ([`internal/linear/projects.go`](../internal/linear/projects.go)):**
   Add `Env string` (`json:"env,omitempty"`), accepting `"prod"` (default when omitted) or `"staging"`. Reject any other value during `ParseProjectRegistry` validation (fail-closed).
2. **Dual Hatchet clients in [`cmd/hatchery-linear/main.go`](../cmd/hatchery-linear/main.go):**
   Initialize `prodClient` (required, from `hatchet-token`) and optional `stagingClient` (from `hatchet-staging-token`, loaded via systemd `LoadCredential=hatchet-staging-token:/etc/hatchery/hatchet-staging-token`). Fail startup if any project specifies `"env": "staging"` while `hatchet-staging-token` is missing.
3. **Environment-aware dispatch in [`cmd/hatchery-linear/server.go`](../cmd/hatchery-linear/server.go):**
   Route Linear triggers (`TriggerDevFlow`, `TriggerBugFlow`), escalation responses (`PushHumanResponse`), and Git-host webhooks (`PushForgePREvent`, `PushForgeCIEvent`) to `prodClient` or `stagingClient` based on the matched project/repository's `Env`.
4. **Hard Staging Project Lock (`/etc/hatchery/projects-staging.json`):**
   `hatchery-staging.service` loads a dedicated `/etc/hatchery/projects-staging.json` containing **only** test projects (`hatchery-test` and `hatchery-ios-test`). This guarantees at the systemd credential boundary that Staging workers and crons (`exploratory-flow`, `compound-flow`) can **never** mutate `polestr` or any production repository — while allowing cron and QA workflow changes themselves to be tested safely against `hatchery-test`.

---

## 2. Drain-Gated Promotion & Instant Rollback (`Staging → Prod`)

Deployments follow a strict two-stage artifact lifecycle on `homedesktop`, never rebuilding directly into Production:

```text
/opt/hatchery-staging/       <── live Staging build (hatchery, hatchery-linear, prompts/, VERSION, optional .rolled-back-sha)
/opt/hatchery-staging-prev/  <── previous Staging snapshot (instant rollback target for rollback-staging.sh)
/opt/hatchery/               <── live Production (atomically promoted from staging)
/opt/hatchery-prev/          <── previous Production snapshot (instant rollback target for rollback-prod.sh)
```

### Continuous Deployment to Staging (`cmd/hatchery-cd` + `Done`-on-Staging Gate)

Every green commit on `sachin/hatchery` `main` is continuously deployed to `hatchery-staging.service` while Production stays strictly manual and drain-gated:

- **Privileged CD daemon (`cmd/hatchery-cd`):** Socket-activated systemd unit (`deploy/hatchery-cd.socket` at `/run/hatchery-cd.sock`, mode `0660`, group `hatchery-vm`, paired with `deploy/hatchery-cd.service` running `/usr/local/libexec/hatchery/hatchery-cd`). Serializes deploy/rollback operations via an internal mutex, verifies Forgejo CI on `origin/main` via `internal/forge`, and never deploys a red or pending commit:
  - `GET /status`: returns `staging_version`, `staging_prev_version`, `rolled_back_sha`, and `prod_version`.
  - `POST /deploy-staging` (`{"min_sha":"<optional-40-hex>","force":bool}`): fetches `origin/main`, verifies `min_sha` is an ancestor of `origin/main` (`409 Conflict` if not yet landed), checks whether `git diff --name-only <staging_version_sha>..<main_sha>` only touches CI-ignored Markdown/OpenSpec paths (`**/*.md`, `openspec/**` — never skipping CI for `prompts/**`, `evals/**`, `docs/architecture/*.json`, `Makefile`, `deploy/**`, or code) so docs-only `main` commits return `200 OK` (`already_deployed: true, skipped_docs_only: true`) without waiting on skipped CI or rebuilding binaries, otherwise waits up to 20m for Forgejo CI `success` (`502 Bad Gateway` fail-closed otherwise), skips if already deployed unless `force: true`, and executes `deploy/deploy-staging.sh --ref <sha>`.
  - `POST /sync-main`: non-blocking poll of `origin/main`; returns `already_deployed`, `pinned_rollback` (when `/opt/hatchery-staging/.rolled-back-sha` matches `origin/main`), `docs_only` (when every changed path since Staging's `VERSION` SHA matches `**/*.md` or `openspec/**`), `pending_ci`, `skipped_failed_ci`, or `deployed`.
  - `POST /rollback-staging`: executes `deploy/rollback-staging.sh` and returns restored `version` and `rolled_back_sha`.
- **`Done`-on-Staging workflow gate (`staging_cd: true`):** Projects configured with `"staging_cd": true` in `/etc/hatchery/projects.json` (intended exclusively for the `hatchery` repository managed by `hatchery-cd`) invoke `POST /deploy-staging` over `/run/hatchery-cd.sock` inside `conclude` (`dev-flow` before moving Linear to **`Done`**, and non-short-circuited `bug-flow` before moving Linear to **`Testing`**) from the Production worker (`HATCHERY_ENV != staging`). If `main` CI fails, the commit is pinned rolled back in `.rolled-back-sha` (`409 Conflict`), or Staging deploy fails, `conclude` fails closed so the issue is never marked `Done`/`Testing` before the change is live on Staging. Completion reports record the deployed Staging `VERSION`.
- **Background sync for direct/manual merges:** `deploy/hatchery-cd-sync.timer` + `deploy/hatchery-cd-sync.service` call `POST /sync-main` every 60 seconds, and `hatchery-linear.service` (with `SupplementaryGroups=hatchery-vm`) sends a best-effort async `POST /sync-main` nudge whenever a `pull_request` `merged` webhook arrives for a `staging_cd: true` repository. Once CI is verified, `hatchery-cd` detaches deploy/rollback script execution from the caller HTTP context so a short nudge timeout cannot abort a Staging deploy mid-build.
- **Host installation on `homedesktop`:**
  ```bash
  CGO_ENABLED=0 go build -trimpath -o /tmp/hatchery-cd ./cmd/hatchery-cd && sudo install -m 0755 /tmp/hatchery-cd /usr/local/libexec/hatchery/hatchery-cd && rm -f /tmp/hatchery-cd
  sudo install -m 0644 deploy/hatchery-cd.{socket,service} deploy/hatchery-cd-sync.{service,timer} /etc/systemd/system/
  sudo systemctl daemon-reload && sudo systemctl enable --now hatchery-cd.socket hatchery-cd-sync.timer
  ```

### Persistent Forgejo Runner Cache Volumes (`homedesktop`)

The Coolify-managed Forgejo Actions Linux runner (`runner-zpbzldozjstv655rzf9ofbxd`) runs job containers inside its dedicated DinD sidecar (`docker-zpbzldozjstv655rzf9ofbxd`, persisted on `zpbzldozjstv655rzf9ofbxd_dind-data`). Because the runner entrypoint rewrites `container.options` with `sed` on every container start to keep `--add-host=forgejo:<ip>` current, persistent CI caches are configured via `container.valid_volumes` in `/data/config.yml` (on persistent `zpbzldozjstv655rzf9ofbxd_runner-data`) and mounted declaratively by workflows via `jobs.<id>.container.volumes`:

| DinD Named Volume | Container Mount Path | Used By |
| :--- | :--- | :--- |
| `ci-gocache` | `/root/.cache/go-build` | `go build`, `go test -race`, `go vet` |
| `ci-gomod` | `/go/pkg/mod` | Go module downloads, `govulncheck` |
| `ci-golangci` | `/root/.cache/golangci-lint` | `golangci-lint` (Linux & Darwin) |
| `ci-trivy` | `/root/.cache/trivy` | `trivy fs` vulnerability DB |
| `ci-sonar` | `/root/.sonar/cache` | `sonar-scanner` plugins & analyzer cache |

Verified baseline vs. warm-cache CI timings on `sachin/hatchery` (`2026-12-11`): cold cache `4m 12s` (`3m 26s` quality + `44s` security) → warm cache `1m 26s` (`1m 16s` quality + `8s` security, ~3x faster).

To provision or restore these volumes after a fresh Coolify/DinD rebuild:

```bash
for v in ci-gocache ci-gomod ci-golangci ci-trivy ci-sonar; do
  docker exec docker-zpbzldozjstv655rzf9ofbxd docker volume create "$v"
done
# Ensure /data/config.yml inside runner-zpbzldozjstv655rzf9ofbxd lists all 5 under container.valid_volumes,
# then restart runner-zpbzldozjstv655rzf9ofbxd.
```

### `deploy/deploy-staging.sh` (Safe Anytime)

Runs while Production is busy with zero impact on active `polestr` runs:

1. Fetches the target Git ref (commit SHA or `origin/main`) in `/opt/hatchery/src`.
2. Snapshots the existing `/opt/hatchery-staging/` into `/opt/hatchery-staging-prev/`, compiles `hatchery` and `hatchery-linear` into `/opt/hatchery-staging/*.next`, writes `<sha> <utc-timestamp>` to `/opt/hatchery-staging/VERSION`, syncs `prompts/` → `/opt/hatchery-staging/prompts/`, and atomically swaps binaries (`mv -T`).
3. Restarts `hatchery-staging.service` and verifies `systemctl is-active hatchery-staging.service`. Never modifies, deletes, or overwrites `/var/lib/hatchery-config/models.json`.
4. Operator (or automation) runs `deploy/verify-staging-e2e.sh` against `hatchery-test` (and `hatchery-ios-test` via `com.hatchery.ios-worker-staging` when macOS/iOS paths changed) inside the Staging tenant before promoting to Production.

### `deploy/rollback-staging.sh` & `.rolled-back-sha` Pin Protection

Atomically restores `/opt/hatchery-staging-prev/` → `/opt/hatchery-staging/`, restarts `hatchery-staging.service`, and writes the broken commit SHA to `/opt/hatchery-staging/.rolled-back-sha`. `POST /sync-main` checks `.rolled-back-sha` and returns `pinned_rollback` so the 60s timer and PR-merge nudges never re-deploy a rolled-back revision until a newer commit lands on `main` (or an operator explicitly calls `POST /deploy-staging` with `{"force":true}`).

### `deploy/verify-staging-e2e.sh`

Triggers an autonomous canary `dev-flow` run (`wait_for_human: false`, `skip_linear: true`) on the Staging Hatchet tenant (`hatchery-test` by default) and polls Hatchet v1 (`GET /api/v1/stable/workflow-runs/{id}`) until `COMPLETED` (exit `0`) or failure/timeout (exit `1`) to validate `hatchery-staging.service` end-to-end with zero Linear API calls before running drain-gated `deploy/promote-prod.sh`. Pass `--timeout 3600` (default `1800`) when running with high-thinking models.

### `deploy/promote-prod.sh` (Fail-Closed, Safe-Point & Drain-Mode Atomic Promotion)

Promotes the **exact tested bytes** from `/opt/hatchery-staging/` to `/opt/hatchery/` without recompiling, guaranteeing zero lost work even in the middle of multi-slice Epics:

1. **Safe-point & drain evaluation:**
   - Default mode enforces a strict zero-run check: `0` Production Hatchet workflow runs in `RUNNING` or `QUEUED` status and `0` active Firecracker microVMs on `/run/hatchery-runner.sock` (`--wait` polls until `0` runs).
   - `--at-safe-point` queries `hatchery-cd` (`GET /safe-point` on `/run/hatchery-cd.sock`, falling back to `0`-run idle check if the socket is unavailable) and permits promotion at **either** of two verified zero-lost-work safe points:
     1. **Idle / Slice-Wave Boundary (`idle`):** `0` active Production workflow runs and `0` active Firecracker microVMs.
     2. **Quiescent Human PR Review Wait Gate (`pr_gate_quiescent`):** `0` active Production Firecracker microVMs and `0` active macOS (`ios-sandbox-job` / `ios-read-log`) or `sandbox-job` tasks, with **every** active Production workflow run settled and parked awaiting human review on `[Proposal]`, `[Design]`, or `[Final PR]` (verified via folded `cockpit:run:<id>` Durable Stream phase state). Because all three `dev-flow` PR gates are replay-idempotent (`ensureArtifactPR` via `FindPRsForBranch`/`FindOpenPR` across open, merged, and closed PRs, `reuseReadyCodePR` already-ready/merged/closed skip, `seedHandledFeedbackFromBotReplies`, and `409 → GET /jobs/{id}` prompt-drift job reattachment), Hatchet's durable task replay resumes waiting cleanly on the promoted binary with zero duplicate PRs, comments, or re-executed VM work.
   - `--drain` arms `hatchery-linear` Promotion Drain Mode (`POST http://127.0.0.1:8100/internal/drain`, registered with an `EXIT` trap so cancellation or failure always releases the queue), keeping PR/CI/human-gate webhooks live for in-flight slices while holding new `epic-reconcile`, `dev-flow`, `bug-flow`, `epic-launch`, and `feedback-flow` launches in `/var/lib/hatchery-linear/drain-state.json` (`0600`). It then polls until either safe point (`pr_gate_quiescent` or `idle`) is reached, swaps and restarts Production, and calls `POST /internal/drain/release` to automatically replay every queued launch on the newly promoted worker.
   - `--force` remains available strictly for emergency hotfixes that preserve DAG/state compatibility.
2. **Rollback snapshot:**
   Copies the current `/opt/hatchery/{hatchery,hatchery-linear,prompts,VERSION}` into `/opt/hatchery-prev/`.
3. **Atomic artifact swap:**
   - `rsync -a --delete /opt/hatchery-staging/prompts/ /opt/hatchery/prompts/`
   - `install -m 0755 /opt/hatchery-staging/hatchery /opt/hatchery/hatchery.next && mv -T /opt/hatchery/hatchery.next /opt/hatchery/hatchery`
   - Same atomic swap for `hatchery-linear` and `VERSION`.
4. **Restart, health verification & drain replay:**
   Restarts `hatchery.service` and `hatchery-linear.service`, asserts `systemctl is-active` on both units, confirms `GET http://127.0.0.1:8100/healthz` returns HTTP `200 OK`, and releases/replays any queued webhooks held in `/var/lib/hatchery-linear/drain-state.json`. Neither `promote-prod.sh` nor `rollback-prod.sh` ever modifies or overwrites `/var/lib/hatchery-config/models.json`.

### `deploy/rollback-prod.sh`

Atomically restores `/opt/hatchery-prev/` → `/opt/hatchery/` via `.next` + `mv -T`, restarts `hatchery.service` and `hatchery-linear.service`, and verifies `/healthz` in ~2 seconds.

---

## 3. Per-Project Firecracker Rootfs (`Dockerfile` → Cached `ext4` Overlay)

### Separation of Concerns

Hatchery should remain 100% language- and toolchain-agnostic. Each project owns its build/test environment, while Hatchery injects only its minimal guest execution harness:

| Layer | Owner | Contents |
| :--- | :--- | :--- |
| **Base OS & Toolchain** | Target repository | Declared via `.hatchery/Dockerfile` by convention, or `"dockerfile": "<relative-path>"` in `projects.json` (e.g., `"dockerfile": "deploy/ci.Dockerfile"` for `hatchery`). Omitting both falls back to Hatchery's existing minimal `rootfs.ext4`. |
| **Guest Harness Overlay** | Hatchery | 5 static/self-contained binaries (`hatchery-rootfs-v2`) + minimal runtime config: `/init` (`cmd/hatchery-guest`), `/usr/bin/agy`, `/usr/bin/opencode`, `/usr/bin/openspec` (+ `/usr/share/hatchery/openspec-skills`), `/usr/bin/termshot` (`cmd/hatchery-termshot`), UID/GID `1000` `hatchery` user entry if absent, host CA bundle (`/etc/ssl/certs/ca-certificates.crt`), and `/etc/resolv.conf` (`nameserver 10.200.0.1`). |

### Content-Addressed Build & Cache Lifecycle

1. **Cache key:** `sha256(resolved Dockerfile contents + build-arg lock + Hatchery harness binary digests)`.
2. **Cache path:** Immutable read-only (`0444`) images stored at `/var/lib/hatchery-firecracker/images/<repo-slug>-<hash16>.ext4`.
3. **On cache miss:**
   - Run `docker build` against the project's Dockerfile (with Docker layer caching for fast incremental rebuilds).
   - Export the resulting container filesystem (`docker create` + `docker export`), unpack into a staging directory, overlay Hatchery's 5-binary harness (`hatchery-rootfs-v2`) + DNS/CA/passwd entries, and pack with `mkfs.ext4 -q -F -d` into `<image>.next`, then atomically rename (`mv -T`) into `/var/lib/hatchery-firecracker/images/`.
   - Prune oldest unused images (LRU by atime/manifest) whenever disk headroom approaches `minimumFreeBytes` (`12 GiB` in [`cmd/hatchery-runner/jobs.go`](../cmd/hatchery-runner/jobs.go)).
4. **On cache hit (steady state):** Zero Docker invocation at task time — Firecracker boots directly from the cached read-only `ext4` image in ~125 ms with full KVM hardware isolation.

### Required Runner & Guest Changes

1. **`internal/microvm/protocol.go`:**
   Add optional `Image string` (`json:"image,omitempty"`) to `microvm.Request`. Validate strictly with an allowlist pattern (`^[a-z0-9][a-z0-9._-]{0,127}\.ext4$`, rejecting `/` and `..`).
2. **`cmd/hatchery-runner/vm.go` (`prepareJail`):**
   When `request.Image != ""`, resolve `filepath.Join(stateDir, "images", request.Image)` and hard-link it to `filepath.Join(root, "rootfs.ext4")`; otherwise fall back to `filepath.Join(stateDir, "rootfs.ext4")`.
3. **`cmd/hatchery-guest/main.go` (`guestEnv`):**
   - Expand default `PATH` from `/go/bin:/usr/bin:/bin` to `/usr/local/go/bin:/usr/local/bin:/go/bin:/usr/bin:/bin` (and preserve `/opt/sonar-scanner/bin` or project-declared `/etc/hatchery-guest.env` entries captured from the OCI image `ENV`).
   - Do **not** unconditionally force `GOROOT=/go` or `CGO_ENABLED=0` when `/go` is absent or when the project image provides a full C/Go toolchain (required for `go test -race` in `hatchery`'s [`Makefile`](../Makefile)).
4. **Eliminating agent-vs-CI drift:**
   Pointing `hatchery` at `"dockerfile": "deploy/ci.Dockerfile"` guarantees the `agy` agent inside Firecracker runs the exact same `golang:1.26-bookworm`, `make`, `gcc`, `golangci-lint`, `govulncheck`, `gitleaks`, and `trivy` versions enforced by Forgejo Actions CI (`.forgejo/workflows/ci.yml`).

---

## 4. Developing, Deploying & Promoting `hatchery`

### Why `hatchery` Is Not Registered in `/etc/hatchery/projects.json`

While Hatchery previously proved self-hosted `dev-flow` execution (`SAC-399`), **infrastructure and compiler-layer changes in `hatchery` itself do not suit OpenSpec `dev-flow`** (which is optimized for product features with visual end-user demos). Accordingly, `hatchery` is **not** registered as a Hatchery-managed project in `/etc/hatchery/projects.json` (nor in [`deploy/projects.example.json`](../deploy/projects.example.json)).

Instead, `hatchery` follows a clean local-development + Staging-CD + drain-gated-Promotion workflow:

1. **Develop locally:** Implement epics and slices locally (e.g., via `/launch-epic` parallel subagents or targeted feature branches), run `make check`, review, and merge to Forgejo `main`.
2. **Continuous Deployment to Staging (`hatchery-cd`):** Once Forgejo CI is green on `main`, `hatchery-cd-sync.timer` (`POST /sync-main` on `/run/hatchery-cd.sock`) runs `deploy/deploy-staging.sh` to update `/opt/hatchery-staging/` and restart `hatchery-staging.service` without touching Production or `/var/lib/hatchery-config/models.json`.
3. **Verify on Staging test projects:** Run `deploy/verify-staging-e2e.sh` against `hatchery-test` (Linux Firecracker) and validate `hatchery-ios-test` via `com.hatchery.ios-worker-staging` (`deploy/com.hatchery.ios-worker-staging.plist`) on the Staging Hatchet tenant.
4. **Promote to Production at a Safe Point (CLI or Factory Cockpit):** Trigger `DRAIN & PROMOTE` directly from the Factory Cockpit Floor banner (`POST /api/v1/admin/promote` → `hatchery-cd` `POST /promote-prod`) or run `sudo /opt/hatchery/src/deploy/promote-prod.sh --drain` (`--at-safe-point` for immediate check). Promotion executes with zero lost work as soon as active slices either park at a `[Proposal]`/`[Design]`/`[Final PR]` human review wait gate (`0` active VMs / macOS tasks) or hit an inter-slice wave boundary (`hatchery-linear` holds and replays `epic-reconcile` / next-slice triggers automatically).

### Routing Topology

| Linear Project | Repo | `env` | `code_runner` | `dockerfile` | Purpose |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `polestr` | `sachin/polestr` | `prod` | `macos` | *(n/a)* | Live product factory |
| `hatchery-test` (`P-SAC-15`) | `sachin/hatchery-test` | `staging` | `firecracker` | *(default)* | E2E verification of candidate Staging builds |
| `hatchery-ios-test` (`P-SAC-16`) | `sachin/hatchery-ios-test` | `staging` | `macos` | *(n/a)* | Hybrid macOS E2E verification of Staging builds (`com.hatchery.ios-worker-staging`) |

*(Note: `hatchery` is developed outside `/etc/hatchery/projects.json` and deployed through `hatchery-cd` → Staging → `deploy/promote-prod.sh`. `ProjectConfig.StagingCD` remains supported in code for any future repo that opts into CD-gated `conclude`.)*

### Completed Dogfood Validation (`SAC-399`, `open-wip-pr`)

The first self-hosted `dev-flow` change executed on `hatchery` (`SAC-399`) validated the Staging/Promotion lifecycle end-to-end:

- Renamed `dev-flow`'s `open-pr` DAG node to `open-wip-pr`, making its role — pushing `specs/**`, `tasks.md`, and `demo-plan.md` and opening the `WIP:` Draft Code PR before `apply-change` — explicit on the Hatchet canvas.
- Added the concise Linear `In Progress` comment linking the Draft (`WIP:`) PR URL so humans can follow implementation commits live.

Because renaming `open-pr` → `open-wip-pr` altered the DAG task name, rolling `SAC-399` through `Prod PR → Merge → Staging verify on hatchery-test → Drain-gated promote-prod.sh` proved the full Staging/Promotion workflow without disrupting `polestr`.

---

## 5. Phased Implementation Roadmap

| Phase | Scope & Deliverables | Primary Files | Verification Gate |
| :--- | :--- | :--- | :--- |
| **Phase 1 — Staging Tenant & Drain-Gated Promotion** | Provision `hatchery-staging` Tenant + `/etc/hatchery/hatchet-staging-token`; add `ProjectConfig.Env` (`prod`/`staging`) and dual-client webhook routing in `hatchery-linear`; add `deploy/hatchery-staging.service` locked to `/etc/hatchery/projects-staging.json`; add `deploy/{deploy-staging,promote-prod,rollback-prod}.sh`. | `internal/linear/projects.go`, `cmd/hatchery-linear/{main,server}.go`, `deploy/hatchery-staging.service`, `deploy/{deploy-staging,promote-prod,rollback-prod}.sh` | `make check` + live Staging `dev-flow` run on `hatchery-test` while a simulated/live run is active on Prod; verify `promote-prod.sh` refuses while Prod has active runs and succeeds cleanly once drained. |
| **Phase 2 — Per-Project Firecracker Rootfs Overlay** | Add `Dockerfile` config field on `ProjectConfig`, content-addressed OCI → `ext4` + 4-binary harness builder & LRU cache, `microvm.Request.Image` validation, `prepareJail` image hard-linking, and generalized `guestEnv()` (preserving CGO/`-race` & project `ENV`). | `internal/linear/projects.go`, `internal/microvm/protocol.go`, `cmd/hatchery-runner/{vm,jobs}.go`, `cmd/hatchery-guest/main.go`, `deploy/build-guest.sh` | `make check` + build cached `ext4` from `deploy/ci.Dockerfile` and run `make check` (including `go test -race` and `golangci-lint`) inside a jailed Firecracker VM on `homedesktop`. |
| **Phase 3 — Self-Host `hatchery` & Dogfood `open-wip-pr`** | Onboard `hatchery` (`P-SAC-14`) onto Prod with `dockerfile: "deploy/ci.Dockerfile"` and `verify_command: "make check"`; run `dev-flow` on a leaf ticket to rename `open-pr` → `open-wip-pr` and post the Draft PR URL comment on Linear; deploy to Staging, verify on `hatchery-test`, and promote to Prod via `promote-prod.sh`. | `/etc/hatchery/projects.json`, `devflow.go`, `devflow_test.go`, `docs/dev-flow.md` | Full self-hosted `dev-flow` PR on `sachin/hatchery` → Staging E2E green on `hatchery-test` → drained atomic promotion to Prod. |
