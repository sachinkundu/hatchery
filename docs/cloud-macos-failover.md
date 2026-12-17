# Cloud macOS Failover for iOS Hatchet Worker (`SAC-451`)

Hatchery runs Linux Firecracker microVMs on `homedesktop` and delegates macOS/iOS code, `xcodebuild`, and iOS Simulator visual demo steps (`ios-sandbox-job` / `ios-read-log`) to `software-factory-worker-ios` (`cmd/hatchery-macos`).

By default, iOS tasks execute on the developer's local Apple Silicon MacBook (`tier=local`). When the MacBook is offline or asleep, queued iOS tasks previously waited until the laptop returned. Cloud macOS Failover introduces a **local-first, zero-cost-at-rest** autoscaling fallback that boots an on-demand Apple Silicon cloud Mac (via the vendor-agnostic `internal/maccloud.MacHostProvider` interface, implemented first for **NoMac REST v1**) only when `ios-sandbox-job` work is queued and no local worker is online, and automatically stops the host once drained.

## Architecture

```mermaid
flowchart LR
    subgraph Homedesktop["homedesktop (Hatchet Control Plane + Go Worker)"]
        DF["dev-flow / bug-flow / exploratory-flow"]
        REG["macJobWorkerRegistry\n(jobID -> worker_id)"]
        SC["maccloud.Scaler\n(opt-in, Poll=15s)"]
        HAPI["Hatchet API / gRPC\n(:8450 / :8451)"]
        FG["Forgejo Git\n(:8460)"]
    end

    subgraph LocalMac["Local MacBook Pro (Primary, $0)"]
        LW["hatchery-macos\ntier=local\nworker_id=local-<host>"]
    end

    subgraph CloudMac["NoMac Apple Silicon Host (On-Demand Failover)"]
        TS["tailscaled --state=mem:\n(ephemeral tag:hatchery-cloud-ios)"]
        CW["hatchery-macos\ntier=cloud\nworker_id=cloud-nomac-<session>"]
        DRV["Persistent ~/drive\n(bin/, hatchery-ios/, caches/)"]
    end

    DF --> REG
    DF -->|"WithDesiredWorkerLabels"| HAPI
    SC -->|"Inspect Workers & Runs"| HAPI
    SC -->|"NoMac REST v1\n(EnsureRunning / WriteFile / Exec / Extend / Stop)"| CloudMac
    LW -->|"Tailscale (Preferred)"| HAPI
    CW --> TS -->|"Tailscale ACL: TCP 8450,8451,8460 only"| HAPI
    CW --> TS --> FG
    CW --- DRV
```

## Hatchet Worker Affinity & Routing Weights

Every `hatchery-macos` instance registers two Hatchet worker labels via `hatchet.WithLabels`:

- `tier`: `"local"` (default) or `"cloud"` (controlled by `HATCHERY_IOS_WORKER_TIER`; fails closed on unknown values)
- `worker_id`: explicit `HATCHERY_IOS_WORKER_ID` or default `<tier>-<sanitized-hostname>`

Each completed `ios-sandbox-job` returns `worker_id` and `worker_tier` on `microvm.Result`. `hatchetMacSandboxRunner` records `jobID -> worker_id` in its thread-safe `macJobWorkerRegistry` and attaches desired worker labels:

| Dispatch Type | `worker_id` Label | `tier` Label | Purpose |
| :--- | :--- | :--- | :--- |
| Fresh `ios-sandbox-job` (`ResumeFrom == ""`) | _none_ | `value="local"`, `required=false`, `weight=100` | Always prefer the free local MacBook when online; seamlessly spill over to `tier=cloud` when offline. |
| Resumed `ios-sandbox-job` (`ResumeFrom != ""`, prior worker known) | `value=<prior_worker_id>`, `required=false`, `weight=200` | `value="local"`, `required=false`, `weight=50` | Strongly prefer the worker that already holds the APFS workspace clone, while still allowing cross-worker failover if that worker disappears. |
| `ios-read-log` (chunked log reader) | `value=<recorded_worker_id>`, `required=true`, `weight=100` | _none_ | Strictly pin log reads to the exact worker holding `stdout.log` / `stderr.log` on disk. |

## Cross-Worker `ResumeFrom` Git Fallback

When a resumed step is scheduled onto a different worker (for example, `implement` ran on `cloud-nomac-<id>`, then the local MacBook woke up and claimed `code-review`, or vice versa):

1. `prepareStepWorkspace` checks `<baseDir>/<ResumeFrom>/workspace`. If present on the local disk, it performs the fast APFS copy-on-write clone (`cp -cR`) as before.
2. If the directory does **not** exist on that worker and `StepInput.GitRemote` is populated (automatically wired by `devFlowRuntime.withCodeRunner` from `state.GitRemote`, `state.Branch`, `state.BaseBranch`, and `state.gitCredential()`):
   - Validates `GitRemote` (`microvm.ValidGitRemoteURL`: `http://` or `https://`, non-empty host, no whitespace/userinfo), `GitBranch` (`microvm.ValidGitFallbackRef`), optional `GitBaseBranch`, and `GitCredential` (`""`, `forgejo`, or `github`).
   - Creates a short-lived ephemeral directory (`hatchery-ios-fallback-git-*`, deleted immediately via `defer os.RemoveAll`) for `GIT_ASKPASS` so clone-only credentials **never** leak into `executeMacCommand`'s job `Env` for read-only steps (`code-review`, `demo-verify`).
   - Runs `git clone --branch <GitBranch> --single-branch -- <GitRemote> <workDir>` (5-minute timeout).
   - If `<GitBranch>` is not yet pushed on the remote and `<GitBaseBranch>` is set, cleans `workDir`, clones `<GitBaseBranch>`, and runs `git -C <workDir> checkout -b <GitBranch>`.
   - Redacts any credential substrings from clone errors before returning.

## Persistent `~/drive` vs Ephemeral Tailscale & Secrets

Cloud macOS sessions attach a persistent NoMac drive (`default: hatchery-ios`) mounted at `~/drive`:

- **Persistent across sessions (`~/drive`):**
  - `~/drive/bin/`: pre-staged `darwin/arm64` binaries (`hatchery-macos`, `termshot`, `hatchery-mockup`, `tailscale`, `tailscaled`, `opencode`, `agy`, `openspec`, and optionally `axe`) plus `ensure-host-deps.sh`, which `maccloud.BootstrapCloudWorker` runs on boot to restore cached Homebrew `ffmpeg`, `webp` (`img2webp` / `cwebp`), and `axe` (`cameroncooke/axe/axe`) from `~/drive/brew-cache/` (since Homebrew `ffmpeg 9+` omits `libwebp`, iOS demo prompts fall back cleanly to `ffmpeg` PNG frame extraction + `img2webp`). Right after `ensure-host-deps.sh`, `maccloud.BootstrapCloudWorker` checks `command -v axe`: if already present on `PATH` (pre-staged in `~/drive/bin/axe` or restored by `ensure-host-deps.sh`) it skips installation with zero latency; otherwise it falls back to `HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_CLEANUP=1 brew install cameroncooke/axe/axe` (reusing `HOMEBREW_CACHE="$DRIVE_DIR/brew-cache"` when present) and fails bootstrap fast (`axe binary not found on PATH after bootstrap`) if `axe` is still unavailable before launching `hatchery-macos`. `ensureLocalBinPath` prepends `~/drive/bin` ahead of `~/.local/bin` and `~/.opencode/bin`.
  - `~/drive/hatchery-ios/`: `HATCHERY_IOS_DATA_DIR` (DerivedData, SwiftPM caches, Xcode caches, job workspaces).
- **Ephemeral per session (RAM / `/tmp`, never persisted on `~/drive`):**
  - **Tailscale:** `tailscaled` runs with `--state=mem: --socket=/tmp/tailscaled.sock` and authenticates with a single-use/ephemeral pre-auth key tagged `tag:hatchery-cloud-ios` and `--accept-routes=false`. When the session stops, the Tailscale node automatically vanishes.
  - **Bootstrap secrets:** `maccloud.BootstrapCloudWorker` stages secrets exclusively via `Provider.WriteFile` to `/tmp/.hatchery-cloud-env` (never in `ExecSpec.Argv` or command-line logs). The bootstrap script `chmod 600`s, sources, and **immediately deletes** `/tmp/.hatchery-cloud-env`, then `unset TS_AUTHKEY` right after `tailscale up`.
  - **Headless `agy` auth:** On `tier=cloud` (or `HATCHERY_SEED_HEADLESS_AGY_KEYCHAIN=1`), `cmd/hatchery-macos` reads `HATCHERY_AGY_OAUTH_TOKEN` (or `HATCHERY_AGY_OAUTH_TOKEN_FILE`), registers both raw and nested JSON `access_token`/`refresh_token` for log redaction, writes `0600` token files to `<runtimeDir>/antigravity-oauth-token` and `~/.gemini/antigravity-cli/antigravity-oauth-token`, and seeds macOS Keychain (`gemini` / `antigravity`) only if empty. On local MacBooks where those env vars are unset, zero Keychain writes occur.

### Recommended Tailscale ACL for `tag:hatchery-cloud-ios`

Restrict cloud macOS nodes so they can only reach Hatchet (`8450`, `8451`) and Forgejo (`8460`) on `homedesktop`:

```json
{
  "tagOwners": {
    "tag:hatchery-cloud-ios": ["autogroup:admin"]
  },
  "acls": [
    {
      "action": "accept",
      "src": ["tag:hatchery-cloud-ios"],
      "dst": [
        "100.117.123.66:8450",
        "100.117.123.66:8451",
        "100.117.123.66:8460"
      ]
    }
  ]
}
```

## NoMac Keepalive, Auto-Extend & Idle Drain

The opt-in `maccloud.Scaler` reconciles every `15s` (`PollInterval`):

1. **Scale Up (`FailoverGrace = 30s`):** When `QueuedIOSRuns > 0 && !LocalWorkerOnline && !CloudWorkerOnline` (failover) or `LocalWorkerOnline && !CloudWorkerOnline && QueuedIOSRuns >= BurstQueueThreshold` (burst, default `1` when local slots are saturated) persists continuously for at least `30s`, calls `Provider.EnsureRunning` (reusing any active session on `hatchery-ios` before creating a new one) and `BootstrapCloudWorker` (which also symlinks `~/drive/bin/hatchery-sim -> hatchery-macos`). Because `hatchery-macos` registers per-worker `WithSlots(2)` with global `'macos-ios'` `MaxRuns: 4`, local + cloud burst workers execute up to `4` iOS jobs concurrently.
2. **Keepalive (`KeepaliveInterval = 60s`):** Executes `pgrep -f hatchery-macos` every `60s` to reset NoMac's 10-minute idle auto-stop timer. If `hatchery-macos` exited unexpectedly, `Scaler` automatically re-bootstraps it.
3. **Auto-Extend (`ExtendThreshold = 15m`):** After keepalive, checks `Provider.Status`. If `StopNotice != nil && MinutesLeft <= 15` while iOS work is still queued or running on cloud, calls `Provider.Extend(ctx, sessionID, 60)`.
4. **Idle Drain (`IdleCooldown = 5m`):** When `CloudRunningIOSRuns == 0 && (QueuedIOSRuns == 0 || LocalWorkerOnline)` holds continuously for `5m`, calls `Provider.Stop(ctx, sessionID)` (`DELETE /api/v1/mac/sessions/{id}?confirm=true`) and polls until the session leaves `"stopping"`.

## Post-`SAC-419` Activation Steps on `homedesktop`

The autoscaler is **disabled by default** (`HATCHERY_MAC_CLOUD_PROVIDER` unset or `"disabled"`). Activate it on Staging first, verify end-to-end, and then enable on Production:

1. **Provision root-only (`0600`) credentials on `homedesktop`:**
   ```bash
   sudo install -d -m 0700 /etc/hatchery
   # Store NoMac API key and ephemeral Tailscale auth key (tagged tag:hatchery-cloud-ios) without echoing:
   sudo install -m 0600 /dev/null /etc/hatchery/nomac-api-key
   sudo install -m 0600 /dev/null /etc/hatchery/tailscale-ephemeral-authkey
   # Populate both files securely (e.g. from Bitwarden / Tailscale Admin Console)
   ```
2. **Stage `darwin/arm64` binaries onto the NoMac persistent drive `hatchery-ios` (`~/drive/bin/`):**
   - `hatchery-macos`, `termshot`, `hatchery-mockup`
   - `tailscale` and `tailscaled` (`darwin/arm64` static binaries)
   - `opencode`, `agy`, `openspec`
   - `axe` (`cameroncooke/axe/axe` iOS Simulator driver) — optionally pre-staged in `~/drive/bin/axe` or cached via `~/drive/brew-cache/` and `ensure-host-deps.sh`; otherwise installed automatically via Homebrew during cloud bootstrap
3. **Enable on Staging (`hatchery-staging.service`) via a systemd drop-in** (template in [`deploy/hatchery-staging-mac-cloud.conf.example`](../deploy/hatchery-staging-mac-cloud.conf.example)):
   ```ini
   # /etc/systemd/system/hatchery-staging.service.d/mac-cloud.conf
   [Service]
   Environment=HATCHERY_MAC_CLOUD_PROVIDER=nomac
   Environment=HATCHERY_NOMAC_DRIVE=hatchery-ios
   Environment=HATCHERY_IOS_CLOUD_HATCHET_URL=https://homedesktop.tailde98db.ts.net:8450
   Environment=HATCHERY_IOS_CLOUD_HATCHET_GRPC=homedesktop.tailde98db.ts.net:8451
   LoadCredential=nomac-api-key:/etc/hatchery/nomac-api-key
   LoadCredential=tailscale-ephemeral-authkey:/etc/hatchery/tailscale-ephemeral-authkey
   LoadCredential=hatchet-ios-cloud-token:/etc/hatchery/hatchet-staging-token
   LoadCredential=melious-api-key:/etc/hatchery/melious-api-key
   LoadCredential=forgejo-user:/etc/hatchery/forgejo-user
   ```
   Reload and restart Staging:
   ```bash
   sudo systemctl daemon-reload
   sudo systemctl restart hatchery-staging.service
   sudo journalctl -u hatchery-staging.service -f | grep maccloud
   ```
4. **Verify Staging failover end-to-end:**
   - Temporarily unload `com.hatchery.ios-worker-staging` on the local MacBook.
   - Trigger an iOS workflow on `hatchery-ios-test`.
   - Confirm `[maccloud]` boots the NoMac session after `30s`, `software-factory-worker-ios` registers with `tier=cloud`, the job completes with `worker_tier="cloud"`, and the session stops after `5m` idle.
   - Reload `com.hatchery.ios-worker-staging` and confirm subsequent runs route back to `tier=local`.
5. **Promote to Production (`hatchery.service`):**
   - Add the matching `/etc/systemd/system/hatchery.service.d/mac-cloud.conf` drop-in from [`deploy/hatchery-mac-cloud.conf.example`](../deploy/hatchery-mac-cloud.conf.example) (using `/etc/hatchery/hatchet-token` for `hatchet-ios-cloud-token`), run `sudo systemctl daemon-reload`, and roll out via drain-gated `./deploy/promote-prod.sh`.
