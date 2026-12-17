# External Project Onboarding Runbook

This runbook captures the end-to-end procedure for bringing a new external repository onto Hatchery's self-hosted software factory (`dev-flow`, `bug-flow`, `exploratory-flow`, `compound-flow`, and `feedback-flow`), distilled from onboarding the first real product repository (`polestr`, `SAC-344`).

It serves two purposes:
1. A repeatable **manual checklist & zero-job smoke test** for onboarding projects today.
2. The **contract specification** for future onboarding automation (`hatchery-onboard`).

---

## 1. Supported Project Archetypes

Hatchery supports three proven execution topologies via `/etc/hatchery/projects.json` (see [`deploy/projects.example.json`](../deploy/projects.example.json)):

| Archetype | Example | `platform` | `code_runner` | `ci_mode` | Planning / PR / Archive | Code / Demo / Verify | CI Backstop |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **Linux / Go / Backend** | `hatchery-test` | `default` *(default)* | `firecracker` *(default)* | `forge` *(default)* | `homedesktop` Firecracker | `homedesktop` Firecracker | Forgejo Actions (Linux) + SonarQube |
| **macOS Headless Swift / CLI** | `hatchery-ios-test` | `ios` | `macos` | `local` | `homedesktop` Firecracker | `com.hatchery.ios-worker` (Mac) | Local `verify_command` (`swift test`) |
| **Hybrid macOS / iOS UI App** | `polestr` | `ios` | `macos` | `forge` | `homedesktop` Firecracker | `com.hatchery.ios-worker` (Mac) | Forgejo Actions (`macos-latest` runner) + SonarQube |

See [`docs/platform-packs.md`](platform-packs.md) for the 3-tier Platform Pack & `.hatchery/` repo extension model (`Pack Defaults < .hatchery/config.yaml < projects.json`) and built-in `default` / `ios` pack conventions.

---

## 2. Six-Layer Project Onboarding Checklist

Complete these six layers in order before moving the project's first feature issue into `Todo`.

### Layer 1 — Repository & OpenSpec Contract

Every repository managed by Hatchery should satisfy these local conventions before onboarding:

1. **Agent Instructions (`AGENTS.md`):** Document architecture invariants, build/test commands, design rules, and pre-push verification expectations concisely.
2. **Single-Command Verification (`Makefile`):** Expose one deterministic local gate (`make check`) that runs code generation, architecture/boundary tests, formatting, strict linting, dead-code/security scans, and unit/UI tests with exit code `0`.
3. **OpenSpec Configuration (`openspec/config.yaml`):** Initialize OpenSpec (`schema: spec-driven`) with project context, proposal/spec/design/tasks rules, and `operations.apply.guidance` so `propose-and-review`, `design-and-review`, `specs-and-tasks`, and `archive-change` produce domain-accurate artifacts.
4. **Optional `.hatchery/` Extensions & Clean-Replay `.gitignore` Invariant:**
   - Optional committed extensions: `.hatchery/config.yaml` (project overrides for commands, `focus_hints`, `ui_design`) and `.hatchery/agents/{architect,builder,reviewer,qa}.md` (additive per-hat domain guidance; see [`docs/platform-packs.md`](platform-packs.md)).
   - Exclude runtime scratch directories (`.hatchery/demo/`, `.hatchery/design/`, `.hatchery/linear/`, `.hatchery/feedback/` — or `.hatchery/` if you commit no extensions) and any generated project/build files (`*.xcodeproj/`, `build/`, `DerivedData/`, `.scannerwork/`, `.periphery/`, `xcuserdata/`).
   - **Why:** `dev-flow`'s `demo-run` snapshots `git status --porcelain` before and after `sh .hatchery/demo/run.sh` and rejects any run that leaves untracked or dirty files outside `.hatchery/`. Verify that running `setup_command` (e.g., `make generate`) leaves `git status --porcelain` completely empty (`hatchery doctor <project> --run-setup` executes repository `setup_command` locally on the host under a scrubbed minimal environment to verify this automatically).

### Layer 2 — CI, SonarQube & Single-Host Simulator Serialization

1. **Forgejo Actions CI (`.forgejo/workflows/ci.yml`) & SonarQube (`sonar-project.properties`):**
   - Trigger on `push` (`main`) and `pull_request` (including Draft PRs, because `dev-flow`'s `ci-and-fix` runs **before** `pr-review` marks the PR Ready), plus unrestricted `workflow_dispatch` for manual runs.
   - Add `paths-ignore: ['**/*.md', 'openspec/**']` to `on.push` and `on.pull_request` so `[Proposal]`/`[Design]` PRs, `open-wip-pr`, `archive-change`, and Markdown-only doc updates skip redundant CI runs. Never ignore `'docs/**'` as a blanket directory so machine-validated files such as `docs/architecture/*.json` still trigger CI.
   - Add `concurrency: { group: ci-${{ github.workflow }}-${{ github.ref }}, cancel-in-progress: true }` so rapid follow-up pushes cancel superseded runs immediately.
   - For Go Linux jobs running on `homedesktop` (`hatchery-ci:go1.26`), mount the runner-allowlisted named cache volumes (`ci-gocache:/root/.cache/go-build`, `ci-gomod:/go/pkg/mod`, `ci-golangci:/root/.cache/golangci-lint`, `ci-trivy:/root/.cache/trivy`, `ci-sonar:/root/.sonar/cache`) under `container.volumes`.
   - Pass `-Dsonar.qualitygate.wait=true` to `sonar-scanner` and include an `if: failure()` step that prints exact failing Quality Gate conditions and `file:line [rule] (severity) message` issues to stdout so Hatchery's `ci-and-fix` loop can parse and fix failures automatically.
   - Verify `main` is green before onboarding.
2. **Shared 2-Simulator Cross-Daemon Lease Pool (`hatchery-sim`, for Hybrid macOS/iOS + `ci_mode: "forge"`):**
   - When `com.hatchery.ios-worker` (`2` slots), `com.hatchery.ios-worker-staging`, `com.forgejo.macos-runner` (`capacity: 2`), and local developer runs share the **same Mac**, use Hatchery's multicall `hatchery-sim` lease pool (`~/.local/bin/hatchery-sim -> ~/.local/bin/hatchery-macos`, initialized via `hatchery-sim init` to provision `Hatchery-iPhone-0` and `Hatchery-iPhone-1` under `/tmp/hatchery-ios-sim-pool/slot-{0,1}.lock`).
   - `hatchery-sim run -- <cmd>` and `hatchery-sim sh --boot -- [args...] <<'EOF'` acquire the first free Simulator slot via OS kernel `flock(2)`, inject `HATCHERY_IOS_SIM_UDID`, `HATCHERY_IOS_SIM_SLOT`, `HATCHERY_IOS_SIM_LOCK`, `HATCHERY_IOS_SIM_LEASE_ACTIVE=1`, and `SIMULATOR_DESTINATION=platform=iOS Simulator,id=<UDID>` (re-entrant for nested calls), and release automatically on exit or `SIGKILL`.
   - Wrap Simulator-bound targets (`make deadcode`, `make test`, `make test-unit`, `make test-ui`) with `hatchery-sim run -- sh -euo pipefail -c '...'` (expanding `$SIMULATOR_DESTINATION` and slot-isolated `DERIVED_DATA_PATH` *inside* the leased shell, with `/usr/bin/lockf -k -t 1800 /tmp/hatchery-ios-sim.lock` fallback when `hatchery-sim` is absent). Instruct agents in `AGENTS.md` / `openspec/config.yaml` to use `hatchery-sim sh --boot -- ... <<'EOF'` in `.hatchery/demo/run.sh`.

### Layer 3 — Git Host Permissions & Forgejo Webhook

1. **Bot Collaborator Permissions:**
   - Add `hatchery-bot` as a **Write** collaborator (`push: true`, `pull: true`) on `<owner>/<repo>`.
   - Verify via Forgejo API (`GET /api/v1/repos/<owner>/<repo>` authenticated with `/etc/hatchery/forgejo-token`) that `permissions.push == true`.
   - Ensure `BaseBranch` (`main`) branch protection does **not** block `hatchery-bot` from auto-merging approved PRs or pushing post-merge `openspec archive` commits in `archive-change`.
2. **Repository Webhook (`forge:pr:event`):**
   - Because Forgejo runs in Docker on `homedesktop`, target the Docker bridge host gateway URL reaching `hatchery-linear.service` on `:8100`:
     - **URL:** `http://192.168.160.1:8100/webhooks/forgejo`
     - **Content Type:** `json`
     - **Secret:** contents of `/etc/hatchery/forgejo-webhook-secret` on `homedesktop` (read in memory only — never echo or pass on CLI `argv`)
     - **Branch Filter:** `*`
     - **Events:**
       - `issue_comment`
       - `pull_request`
       - `pull_request_assign`
       - `pull_request_label`
       - `pull_request_milestone`
       - `pull_request_comment`
       - `pull_request_review_approved`
       - `pull_request_review_rejected`
       - `pull_request_review_comment`
       - `pull_request_sync`
       - `pull_request_review_request`
   - **Forgejo 17.0.2 Note:** Forgejo's REST API (`POST /api/v1/repos/{owner}/{repo}/hooks`) persists those 11 PR/comment events and silently drops `status` / `action_run_*`. That is expected: PR approvals, change requests, comments, and merges arrive instantaneously via `forge:pr:event`, while `ci-and-fix` (`ci_mode: "forge"`) observes Forgejo Actions CI via `provider.GetCIStatus` with its 20-second `ciWebhookSafetyInterval` safety recheck.

### Layer 4 — Linear Team States & Trigger Hygiene

1. **Required Workflow States:** Confirm the Linear team (`SAC` or target team) has all workflow states used by Hatchery:
   - `Backlog`, `Todo` (or `Ready`), `Planning`, `Plan Review`, `In Progress`, `CI & Fixing`, `PR Review`, `Concluding`, `Testing` (`started` category — created by a Workspace Admin), `Needs Human`, `Done`, `Canceled` (plus the `"User Feedback"` label alongside `"Bug"`, `"Feature"`, and `"Improvement"` when enabling `feedback-flow`).
2. **Routing Rules:**
   - Moving an issue in a registered project into `trigger_states` (`["Ready", "Todo"]`) dispatches **`bug-flow`** when the issue carries the `Bug` label, or **`dev-flow`** otherwise.
   - **Leaf-Slice Discipline:** Keep **Parent Epics** (`[Epic] ...`) and **manual bootstrap/ops tasks** out of `Todo`/`Ready` — transition them directly `Backlog → In Progress → Done` so only scoped leaf feature/bug issues trigger Hatchery runs.

### Layer 5 — Worker Runtime Preflight

- **Linux (`homedesktop`):**
  1. Confirm `hatchery.service`, `hatchery-linear.service`, and `hatchery-runner.socket` are `active`, `/etc/hatchery/melious-api-key` (`0600`) is provisioned for `hatchery-runner.service`, and `/var/lib/hatchery-config/models.json` (`0644`, template `deploy/models.example.json`) is present (mounted read-only via `BindReadOnlyPaths=-/var/lib/hatchery-config` in both `hatchery.service` and `hatchery-staging.service`).
  2. **For iOS `ui_design` projects (`platform: "ios"`, `provider: "mobbin"`):**
     - Run `./deploy/sync-mobbin-oauth.sh` from your macOS workstation to authorize a dedicated **`Hatchery Runner`** Mobbin OAuth session via standalone RFC 9728 / RFC 8414 / RFC 7591 Dynamic Client Registration + OAuth 2.1 PKCE (`S256`, `scope="openid offline_access"`), write `/etc/hatchery/mobbin-oauth-token` (`0600`) on `homedesktop`, clear any stale `/var/lib/hatchery-firecracker/mobbin-oauth-cache.json`, and restart `hatchery-runner.service`. Because it registers its own client separate from Antigravity Desktop, Supabase refresh-token families never collide.
     - Warm up the hard-link-pinned `ios-planning.ext4` rootfs (exempt from LRU eviction) on `homedesktop`:
       ```bash
       ssh homedesktop 'cd /opt/hatchery/src && sudo ./deploy/build-project-rootfs.sh --repo hatchery/ios-planning --context . --dockerfile deploy/ios-planning.Dockerfile --alias ios-planning.ext4'
       ```
- **macOS (`code_runner: "macos"`):**
  1. Confirm `com.hatchery.ios-worker` (Prod) — and `com.hatchery.ios-worker-staging` (`deploy/com.hatchery.ios-worker-staging.plist`, `HATCHET_PROFILE=staging`) when testing Staging — is running (`launchctl list | grep hatchery`) and heartbeating in `~/Library/Logs/hatchery-macos.log` (or `~/Library/Logs/hatchery-macos-staging.log`).
  2. Confirm `xcode-select -p` matches `developer_dir` (`/Applications/Xcode.app/Contents/Developer`).
  3. Confirm macOS Keychain holds the `hatchet` profile token, `hatchery-forgejo` (`account=hatchery-bot`), and `hatchery-melious` (for `CredentialMelious` / `opencode` review stages):
     ```bash
     security find-generic-password -s hatchery-forgejo -a hatchery-bot >/dev/null && echo "OK"
     security find-generic-password -s hatchery-melious >/dev/null && echo "OK"
     ```
  4. Verify every required tool resolves inside the exact LaunchAgent `PATH` from [`deploy/com.hatchery.ios-worker.plist`](../deploy/com.hatchery.ios-worker.plist) (and [`deploy/com.hatchery.ios-worker-staging.plist`](../deploy/com.hatchery.ios-worker-staging.plist)), including **`axe`** (`brew install cameroncooke/axe/axe`, required by the `ios` Platform Pack for `<1s` interactive Simulator driving without throwaway XCUITests), `hatchery-mockup` (`~/.local/bin/hatchery-mockup`), `ffmpeg`, and `img2webp`/`cwebp` (`brew install ffmpeg webp`) for iOS UI/UX mockup rendering and animated `.webp` Simulator demo captures:
     ```bash
     PATH="$HOME/.opencode/bin:$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin" \
       zsh -c 'for c in agy opencode openspec termshot hatchery-mockup axe ffmpeg img2webp cwebp xcodegen swiftformat swiftlint periphery gitleaks semgrep sonar-scanner jq sips xcrun xcodebuild lockf; do printf "%-15s %s\n" "$c" "$(command -v "$c" || echo MISSING)"; done'
     ```
  5. Confirm the target iOS Simulator (`iPhone 16`) is available via `xcrun simctl list devices available`.

### Layer 6 — Project Registry (`/etc/hatchery/projects.json`), Dual-Service Reload & Day-2 Flows

1. **Add the Project Entry on `homedesktop`:**
   Update `/etc/hatchery/projects.json` atomically (preserving `root:root` ownership and `0600` mode, validating JSON before replacing):
   ```json
   "polestr": {
     "host": "local-forgejo",
     "repo": "sachin/polestr",
     "platform": "ios",
     "base_branch": "main",
     "trigger_states": ["Ready", "Todo"],
     "code_runner": "macos",
     "ci_mode": "forge",
     "setup_command": "make generate",
     "verify_command": "make check",
     "developer_dir": "/Applications/Xcode.app/Contents/Developer",
     "ui_design": {
       "enabled": true,
       "platform": "ios",
       "provider": "mobbin",
       "design_system_path": "docs/design/design-system.md",
       "screens_path": "docs/design/ui-design-and-interactions.md",
       "mobbin_collections": ["All saved"],
       "mockup_viewport": "393x852"
     }
   }
   ```
   Key fields (defined in [`internal/linear/projects.go`](../internal/linear/projects.go)):
   - Key name (`"polestr"`): matched case-insensitively against the Linear **Project Name**.
   - `host`: inherits `git_provider`, `git_remote`, `vm_git_remote`, `bot_username`, and `git_author` from `hosts.<name>`.
   - `env`: `"prod"` (default when omitted) or `"staging"` (validated fail-closed). Projects marked `"staging"` route webhooks to the Staging Hatchet tenant, must also be mirrored into `/etc/hatchery/projects-staging.json` (`0600`), and require restarting `hatchery-staging.service` in addition to `hatchery-linear.service`.
   - `staging_cd`: optional boolean (`false` by default). Note that `hatchery` itself is **not** registered in `/etc/hatchery/projects.json` (infrastructure/compiler changes are developed locally, merged to Forgejo `main`, continuously deployed to Staging via `hatchery-cd`, verified on `hatchery-test` / `hatchery-ios-test`, and promoted via `deploy/promote-prod.sh`).
   - `platform`: `"default"` *(default)* or `"ios"` — selects the built-in Platform Pack (`packs/<platform>/`) for runner/CI defaults, required worker tools, and per-hat agent guidance (`architect`, `builder`, `reviewer`, `qa`). Omitted `platform` auto-infers `"ios"` when `code_runner: "macos"` or `ui_design.platform: "ios"`. See [`docs/platform-packs.md`](platform-packs.md).
   - `code_runner`: `"firecracker"` (default) or `"macos"`.
   - `ci_mode`: `"forge"` (default, waits for Forgejo/GitHub CI) or `"local"` (runs `verify_command` inside the worker).
   - `dockerfile`: optional relative path to a Dockerfile inside the repository (e.g., `"deploy/ci.Dockerfile"`) used to build and cache a per-project Firecracker `ext4` rootfs (`hatchery-rootfs-v2` 5-binary harness: `init`, `agy`, `opencode`, `openspec`, `termshot`) via `POST /images/ensure` (ignored when `code_runner: "macos"`). Paths are validated fail-closed (no leading `/`, `..`, `\`, or NUL). When omitted, Firecracker projects auto-detect `.hatchery/Dockerfile` if present or fall back to Hatchery's default `rootfs.ext4`. When explicitly configured, a missing file fails intake with HTTP 400. In `dev-flow` and `bug-flow`, active project images are automatically refreshed after agent code pushes (cache hit when unchanged; fails fast if a Dockerfile edit breaks the build).
   - `setup_command`: optional shell command run once after checkout (e.g., `make generate` on macOS, or `go mod download` on Firecracker). When a Firecracker project uses a custom `dockerfile` or `.hatchery/Dockerfile`, `setup_command` is automatically deferred to run inside the resolved project rootfs image rather than the minimal default rootfs.
   - `verify_command`: injected into agent prompts (`implement`, `code-review`, `ci-fix`, `pr-feedback`, `bug-flow`) and executed by `ci_mode: "local"`.
   - `developer_dir`: optional `DEVELOPER_DIR` validated under `/Applications/` or `/Library/Developer/` on `hatchery-macos`.
   - `ui_design`: optional `UIDesignConfig` enabling Hatchery's iOS Mobbin-grounded UI/UX designer, visual `[Proposal]`/`[Design]` mockup PRs, and SwiftUI motion verification (see [`docs/ui-ux-mobbin-flow.md`](ui-ux-mobbin-flow.md)). Validated fail-closed (`HasIOSMobbinUIDesign()`): non-iOS repos omit `ui_design` (or set `enabled: false` / `provider: "none"`) and skip UI/UX design mockups completely. For iOS repos (`enabled: true`, `platform: "ios"`, `provider: "mobbin"`):
     - `design_system_path`: relative path to the repo's semantic design-token & SwiftUI component guide (also allowlisted for `compound-flow` taste compounding).
     - `screens_path` *(optional)*: relative path to the repo's screen inventory / interaction architecture doc.
     - `mobbin_collections` *(optional)*: curated iOS Mobbin collection names/IDs consulted before open Mobbin search (e.g., `["All saved"]`).
     - `mockup_viewport` *(optional)*: logical iPhone viewport matching `^\d{3,4}x\d{3,4}$` (defaults to `"393x852"`).
   - `compound`: optional `CompoundConfig` enabling Production-only nightly `compound-flow` (`0 3 * * *` cron, automatically suppressed on `HATCHERY_ENV=staging`). Defaults to fail-closed (`enabled: false`):
     - `enabled`: must be `true` to enroll the project in nightly or manual `compound-flow`.
     - `reviewers` *(optional)*: Forgejo/GitHub usernames requested on the rolling `hatchery/compound` PR (defaults to repo owner excluding `bot_username`).
     - `eval_mode` *(optional)*: `"project"` (default — runs only project-owned Harbor tasks under `eval_tasks_dir`) or `"project_plus_tier_a"` (adds Hatchery's stack-agnostic OpenSpec `tier-a-*` routing tasks while excluding Go `tier-b`/`tier-c` tasks).
     - `eval_tasks_dir` *(optional)*: relative path to project-owned Harbor eval tasks (defaults to `"evals/tasks"`). Must contain at least one `task.toml` before enabling `compound.enabled: true` — `compound-flow` fails closed rather than falling back to Hatchery's Go tasks.
   - `feedback`: optional `FeedbackConfig` enabling `feedback-flow` (`POST /webhooks/feedback/{source}/{project}` via Tailscale Funnel; see [`docs/feedback-triage-flow.md`](feedback-triage-flow.md)). Enforces a fail-closed human-in-the-loop intake state (`intake_state` defaults to `"Backlog"` and rejects `"Ready"`/`"Todo"` or any `trigger_states` value), files standalone `"User Feedback"` + `"Bug"`/`"Feature"`/`"Improvement"` issues (attaching overlapping reports to matched open/`Backlog` issues via Linear `related` relations), auto-assigns `assignee` for native Linear notification, and configures per-source adapters (`testflight` with numeric `app_id` and `deploy/sync-asc-feedback.sh` provisioning, or generic `webhook`).

2. **Restart Affected Systemd Services (Mandatory):**
   [`deploy/hatchery-linear.service`](../deploy/hatchery-linear.service) and [`deploy/hatchery.service`](../deploy/hatchery.service) load `/etc/hatchery/projects.json` via systemd `LoadCredential=projects.json:/etc/hatchery/projects.json` (and [`deploy/hatchery-staging.service`](../deploy/hatchery-staging.service) loads `/etc/hatchery/projects-staging.json`), which snapshots the file into a per-unit private tmpfs at service start. Editing `projects.json` does **not** hot-reload (unlike `/var/lib/hatchery-config/models.json`, which hot-reloads per workflow run with zero restarts). Check that no workflow is mid-flight, then restart `hatchery-linear.service` and `hatchery.service` (plus `hatchery-staging.service` whenever `"env": "staging"` entries change):
   ```bash
   ssh homedesktop 'sudo systemctl restart hatchery-linear.service hatchery.service && systemctl is-active hatchery-linear.service hatchery.service'
   # If updating /etc/hatchery/projects-staging.json for a staging project:
   ssh homedesktop 'sudo systemctl restart hatchery-staging.service && systemctl is-active hatchery-staging.service'
   ```

3. **Day-2 Background & Intake Flows (`exploratory-flow`, `compound-flow` & `feedback-flow`):**
   - **`exploratory-flow` (`0 2 * * *`):** Defaults to disabled (`exploratory.enabled: false`). Leave off during initial scaffolding; enable once the app has real interactive workflows worth adversarial QA (setting `explore_command` and `focus_hints` as needed).
   - **`compound-flow` (`0 3 * * *`, Production only):** Defaults to disabled (`compound.enabled: false`) and is automatically suppressed on `HATCHERY_ENV=staging`. Before opting a Production project in:
     1. Author a project-native Harbor eval suite under `<repo>/evals/tasks/<task-id>/` (`task.toml`, `instruction.md`, `environment/Dockerfile` based on `hatchery-eval-base:go1.26`, and `tests/test.sh` calling `python3 -m hatchery_evals.verifiers`) covering the repo's recurring friction modes (DDD/architecture rules, `Makefile` guardrails, language conventions, and `design_system_path` rules).
     2. Ensure `hatchery-eval-base:go1.26` is built and anchored on `homedesktop` (`sudo /opt/hatchery/src/deploy/ensure-eval-base.sh`).
     3. Verify baseline tasks pass `N/N` with `0` trial exceptions and non-zero tokens (`run_suite.py run --tasks-dir <repo>/evals/tasks`).
     4. Enable `compound.enabled: true` (and `reviewers`) in `/etc/hatchery/projects.json`, restart `hatchery.service`, and verify with a manual `dry_run: true` trigger. Active unmerged `[Compound]` PRs update a single rolling `hatchery/compound` branch and appear in Factory Cockpit's **Needs You** queue until merged or closed.
   - **`feedback-flow` (webhook-driven external beta feedback):** Defaults to disabled (`feedback.enabled: false`). For iOS TestFlight apps, add the `feedback` block in `/etc/hatchery/projects.json`, restart `hatchery-linear.service` + `hatchery.service`, and run `./deploy/sync-asc-feedback.sh --project <name> --app-id <asc-app-id>` from macOS to sync zero-echo `/etc/hatchery/asc-*` credentials, install systemd `LoadCredential=` drop-ins, register the App Store Connect webhook, and verify live `webhookPings` delivery (see [`docs/feedback-triage-flow.md`](feedback-triage-flow.md)).

---

## 3. Automated Preflight (`hatchery doctor`) & Zero-Job Smoke Test

Verify full readiness **before** moving any feature issue into `Todo`:

0. **Automated 3-Seam Preflight (`hatchery doctor <project>`):**
   Run `hatchery doctor <project>` (available on the main `hatchery` binary, supporting `--json`, `--projects-file`, `--packs-dir`, `--repo-dir`, `--run-setup`, `--skip-control-plane`, `--skip-worker`, `--local-tools`, and `--worker-ssh <host>`) to check control-plane wiring (registry, Platform Pack, Git host bot write permissions & active webhook, Linear project & required states including `Testing`), repository conventions & `.hatchery/` schema/path validation + clean `setup_command`, and worker `requires_tools` (including `axe` on macOS):
   ```bash
   hatchery doctor polestr --repo-dir ~/src/polestr --run-setup --worker-ssh mac-worker.tailnet
   ```
   Exit code `0` means all blocking checks passed (warnings allowed); exit code `1` lists exact failing checks and remediation steps.

1. **Registry Reload Check (`homedesktop`):**
   Confirm `hatchery.service` logs `loaded <N> project(s) from HATCHERY_PROJECTS_FILE` and `hatchery-linear.service` logs `hatchery-linear listening on "0.0.0.0:8100"` with zero startup errors.
2. **Webhook End-to-End Test Ping:**
   Trigger Forgejo's test delivery (`POST /api/v1/repos/<owner>/<repo>/hooks/<id>/tests`, expecting `HTTP 204`) and inspect the delivery result in Forgejo UI (or `hook_task` in Postgres):
   - Expect `is_delivered = t`, `is_succeed = t`, HTTP `200`, and body:
     `{"status":"ignored","reason":"unhandled forgejo event \"push\""}`
   - That single response proves all three links: Docker bridge reachability (`192.168.160.1:8100`), HMAC-SHA256 signature verification (`/etc/hatchery/forgejo-webhook-secret`), and tracked-repo resolution (if the repo were missing from `projects.json`, the reason would say `untracked repository`).
3. **Single-Simulator Lock Test (Hybrid macOS + `ci_mode: "forge"`):**
   - Run a 3-process `/usr/bin/lockf -k` FIFO test confirming strict ordering, timeout (`EX_TEMPFAIL = 75`), and wrapped exit-code propagation.
   - Run `make check` locally and push a test commit to Forgejo `origin/main` while holding `/usr/bin/lockf -k -t 30 /tmp/hatchery-ios-sim.lock sleep 5` locally to confirm cross-daemon queuing and a green Forgejo CI + SonarQube Quality Gate run.
4. **Linear Zero-Trigger Check:**
   Transition the manual onboarding issue directly `Backlog → In Progress → Done` (never `Todo`) and verify `sudo journalctl -u hatchery-linear.service` shows zero unintended `dev-flow`/`bug-flow` triggers.

---

## 4. Onboarding Automation Roadmap

To turn this runbook into a one-command onboarding experience, build these four follow-up capabilities in Hatchery:

1. **`hatchery-onboard` Provisioning CLI (`cmd/hatchery-onboard`):**
   - Builds on the shipped `hatchery doctor <project>` read-only preflight validator to also idempotently provision `hatchery-bot` collaborator access, create/update the Forgejo webhook, trigger test delivery, update `/etc/hatchery/projects.json`, and restart `hatchery-linear.service` + `hatchery.service`.
2. **Webhook Epic & Manual-Task Guardrail (`internal/linear/webhook.go`):**
   - Automatically ignore issues that have child sub-issues (Parent Epics) or carry an `Epic` / `Manual` / `no-hatchery` label even if moved into `Todo` or `Ready`.
3. **Host-Level Simulator Lock in `cmd/hatchery-macos`:**
   - Optionally acquire `/tmp/hatchery-ios-sim.lock` around Simulator-using stages directly in `hatchery-macos` (paired with the same lock in CI runners) so individual iOS repos don't have to hand-wire `lockf` into every `Makefile` and demo script.
4. **Per-Project `compound-flow` Eval Suite Config (`internal/linear/projects.go`, `compound.go`):**
   - Add per-project `compound` settings (`enabled`, optional custom eval suite/runner) so non-Go repos either run their own eval harness or skip Harbor Go tasks cleanly during the nightly `03:00` cron.
