# Hatchery architecture

Hatchery is the execution layer of a software factory. Hatchet schedules work and makes runs visible. The Hatchery runner starts a Firecracker microVM with controlled outbound internet networking (TAP/NAT), runs the job, and keeps its logs and workspace on the server. The control plane, worker, runner, and VMs all run on `homedesktop`. Operators use the [Hatchet dashboard](https://homedesktop.tailde98db.ts.net:8450/) over Tailscale.

![Hatchery deployment and recovery paths](docs/hatchery-architecture.png)

The PNG above contains the editable Excalidraw scene. The live canvas also has a snapshot named `hatchery-architecture`. [Open Excalidraw](https://homedesktop.tailde98db.ts.net:8448/)

## Components

| Component | Responsibility |
| --- | --- |
| Hatchet control plane | The Coolify-managed dashboard/API and engine schedule work and record task status, outputs, logs, and traces. The worker connects to the API at `127.0.0.1:8091` and to gRPC at `127.0.0.1:8092`. |
| Hatchery worker | The systemd service `hatchery.service` registers all five Linux-hosted workflows (`dev-flow`, `bug-flow`, `exploratory-flow`, `compound-flow`, and `sandbox-job`). Its dynamic user reaches the runner through the `hatchery-vm` group, runs Harbor A/B eval gates via the `docker` group (`HATCHERY_EVALS_DIR=/opt/hatchery/evals`, `HATCHERY_EVALS_JOBS_DIR=/var/lib/hatchery-evals/jobs`), fetches full runner log artifacts when stdout exceeds the 4 KiB preview, parses `agy --output-format stream-json` trajectories into redacted Harbor `ATIF-v1.6` files under `/var/lib/hatchery-trajectories/`, exports inner agent/tool OTLP HTTP spans and outcome scores directly to Langfuse v4 (`127.0.0.1:8094`), and loads Hatchet, `agy` OAuth, Linear OAuth, Forgejo, GitHub App, and Langfuse credentials via systemd `LoadCredential=`. |
| Sandbox runner | The socket-activated systemd service `hatchery-runner.service` serves HTTP over `/run/hatchery-runner.sock`. It owns admission, job state, Firecracker lifecycle, artifact storage, cancellation, and cleanup. |
| Firecracker guest | The jailer starts Firecracker as `hatchery-vmm` with KVM and a virtio-net device on `hatchery-tap0`. The guest boots a read-only Linux image with Go, BusyBox, `bash`, `git`, `agy` CLI, and CA certificates. A Go supervisor configures `eth0` (`10.200.0.2/30`), mounts `/work`, `/dev/pts` (`devpts` + `/dev/ptmx` for `agy` PTY tools), and an ephemeral `tmpfs` at `/run`, injects requested runtime secrets and model env vars, redacts secret values from logs, and runs commands under guest UID 1000. |
| Sandbox networking | `hatchery-net.service` manages `hatchery-tap0` (`10.200.0.1/30`), IPv4 NAT/masquerade out the host uplink, a scoped `PREROUTING` DNAT allowing only the local Forgejo HTTP port (`10.200.0.1:8098` → `127.0.0.1:8098`), and `iptables`/`ip6tables` isolation rules blocking all other host ports (except DNS on `10.200.0.1:53`) and all RFC1918, Docker, Tailscale, and link-local subnets. |
| Webhook bridge | `hatchery-linear.service` (`cmd/hatchery-linear`) listens on `0.0.0.0:8100`. Linear webhooks arrive via **Tailscale Funnel** (`https://homedesktop.tailde98db.ts.net/webhooks/linear` → `POST /webhooks/linear`), and Forgejo webhooks arrive over the local Docker bridge (`http://192.168.160.1:8100/webhooks/forgejo` → `POST /webhooks/forgejo`). Both endpoints verify HMAC-SHA256 signatures, filter out self-authored bot events, enforce `/etc/hatchery/projects.json`, hydrate `Labels` when needed, dispatch `bug-flow` (`Bug`-labeled issues) or `dev-flow`, and emit `linear:human:response`, `forge:pr:event`, and `forge:ci:status` Hatchet events. |
| Git forge client | `internal/forge` provides a Git-host-agnostic `Provider` interface (`CreateDraftPR`, `GetPR`, `MarkPRReady`, `MergePR`, `ListPRReviews`, `SubmitPRReview`, `ListPRComments`, `CreatePRComment`, `GetCIStatus`, `WaitForCI`, `GetFailingJobLogs`) and webhook classifiers with both Forgejo API v1 (`forgejo.go`) and GitHub REST/GraphQL (`github.go`, `POST /webhooks/github`) implementations. |
| Harbor eval harness | [`evals/`](evals/README.md) (`hatchery_evals`) runs deterministic and ATIF trajectory evaluations of `AGENTS.md`, skills (`.agents/skills/**/SKILL.md`), and `prompts/*.tmpl` templates on `homedesktop` using `AgyAgent(BaseInstalledAgent)` over pre-baked `hatchery-eval-base:latest` Docker containers (or `HatcheryFirecrackerEnvironment` over `/run/hatchery-runner.sock`), injecting `/etc/hatchery/agy-oauth-token` strictly into RAM-backed `/dev/shm` and logging Dataset Runs + A/B scorecards to Langfuse v4 (`hatchery-agent-evals` on `127.0.0.1:8094`). |

## Workflow entry points

| Workflow | Input and execution |
| --- | --- |
| `dev-flow` | Unified 11-node linear software development DAG (`intake` → `propose-and-review` → `design-and-review` → `specs-and-tasks` → `open-pr` → `apply-change` → `code-review` → `ci-and-fix` → `pr-review` → `archive-change` → `conclude`) rendered on a single Hatchet workflow canvas with zero Hatchet child sub-flows: OpenSpec planning auto-bootstraps `openspec/` if missing, opens separate `[Proposal]` and `[Design]` PRs auto-merged on approval, and generates `specs/**` + `tasks.md` with `openspec validate --strict`; `apply-change` implements `tasks.md` (keeping `openspec/changes/<change-id>/` active on the Code PR branch) and pushes the initial patch; `code-review` runs a single sandboxed multi-agent review orchestrator (`code_reviewer.tmpl`, fanning out sub-agents for OpenSpec compliance, code quality, and security/SAST and deduplicating findings) and posts the summary + inline `path:line` review comments directly onto the PR via `Provider.SubmitPRReview` (looping `implement → push → code-review` up to `MaxImplCycles` if revisions are needed); once `pr-review` approves and merges the Code PR, `archive-change` runs internally on `BaseBranch` to sync delta specs into `openspec/specs/` and archive `openspec/changes/<change-id>/`, followed by `conclude`, a zero-VM pure-Go completion node that posts the structured delivery report and moves Linear to `Done` (with repository compounding decoupled to `compound-flow`). Supports hybrid execution (`code_runner: "macos"` routes code stages to `software-factory-worker-ios` via Git branch handoff) and `ci_mode: "local"` (`verify_command`). [Design doc](docs/dev-flow.md) · [Example input](deploy/dev-flow-input.json) |
| `bug-flow` | Autonomous 8-node linear bug-fixing DAG (`intake` → `reproduce` → `fix-bug` → `open-pr` → `code-review` → `ci-and-fix` → `merge-pr` → `conclude`) triggered by `Bug`-labeled Linear issues (`ActionTriggerBugFlow`) or `exploratory-flow`. Skips OpenSpec `openspec/changes/` ceremony, runs TDD red-phase reproduction (`bug_reproducer.tmpl`, short-circuiting to `conclude` with zero PR if `already_fixed`, or escalating via `Needs Human` if `cannot_reproduce`), minimal root-cause fix (`bug_fixer.tmpl`), multi-agent PR review (`bug_reviewer.tmpl`), CI (`forge` or `local`), auto-merge when `auto_merge: true` + approved + CI green (falling back to `PR Review` otherwise), and pure-Go `conclude` transitioning to **`Testing`**. Per-repo concurrency (`MaxRuns: 1`) serializes merges safely; supports `code_runner: "macos"` + `ci_mode: "local"`. [Design doc](docs/bug-flow.md) · [Example input](deploy/bug-flow-input.json) |
| `exploratory-flow` | Scheduled/manual 2-node closed-loop QA workflow (`verify-testing` → `explore-and-file`, cron `HATCHERY_EXPLORATORY_CRON`, default `0 2 * * *`). Phase 1 (`verify-testing`, zero-VM fast path when `Testing` is empty) adversarially verifies `Testing` issues on `BaseBranch` via `bug_verifier.tmpl` (promoting `Testing` → `Done`, or reopening `Todo` + re-dispatching `bug-flow` up to `MaxFixAttempts = 2` before `Needs Human`). Phase 2 (`explore-and-file`) runs adversarial QA (`exploratory_tester.tmpl`), enforces 2x deterministic reproduction and 14-day title deduplication, creates `Bug`-labeled Linear issues in `Todo`, and dispatches `bug-flow` via `RunNoWait`. [Design doc](docs/bug-flow.md) · [Example input](deploy/exploratory-flow-input.json) |
| `compound-flow` | Scheduled/manual 4-node eval-gated daily compounding DAG (`mine-traces` → `propose-compound` → `eval-gate` → `open-compound-pr`, cron `HATCHERY_COMPOUND_CRON`, default `0 3 * * *`, concurrency `1`). `mine-traces` queries Langfuse v4 `events_only` read endpoints (`GET /api/public/v2/observations` and `/api/public/v2/metrics` `scores-numeric`) over `LookbackHours` (`24h`), short-circuiting cleanly when zero repos meet friction thresholds; `propose-compound` runs `agy` (`prompts/compounder.tmpl`) on `hatchery/compound-YYYY-MM-DD` enforcing a Go path allowlist (zero `.go`/app logic edits) and `+25` net `AGENTS.md` line budget; `eval-gate` executes Harbor `run_suite.py compare` (0 regressions, `1.0` on new `compound-*` tasks, `<= +15%` median token delta, 1 bounded retry, recording `compound_eval_gate` score); `open-compound-pr` opens a ready `[Compound YYYY-MM-DD]` PR via `internal/forge` with evidence table and embedded `scorecard.md` (never pushing to `BaseBranch`). [Design doc](docs/dev-flow.md) · [Example input](deploy/compound-flow-input.json) |
| `sandbox-job` | Runs a shell `command` in `/work/workspace`. Start with an empty workspace, import a staged `.tar` or `.tar.gz` named by `bundle`, or use `resume_from` to clone a saved workspace disk. Stage any additional dependencies with the workspace or provide them in the guest image. |

## Job lifecycle

```mermaid
sequenceDiagram
    participant H as Hatchet
    participant W as Hatchery worker
    participant R as Local runner
    participant D as Host disk
    participant G as Firecracker guest

    H->>W: Assign task with workflow run ID
    W->>R: PUT /jobs/{run-id}
    R->>D: Save job record
    R-->>W: Return job status
    R->>G: Boot with root, input, result, and workspace disks
    par Background execution
        loop While the command runs
            G-->>R: Publish heartbeat and committed log bytes
            R->>D: Save incremental stdout and stderr
        end
        G-->>R: Commit exit status and workspace archive when available
        R->>D: Save any export and remaining log bytes
        R->>G: Stop and reap the VM
        R->>D: Remove the jail and commit final job status
    and Status tracking
        loop Until job finishes
            W->>R: GET /jobs/{run-id}
            R-->>W: State and captured byte counts
        end
    end
    W-->>H: Report outcome, previews, and artifact location
```

The Hatchet workflow run ID is the default sandbox job ID; multi-step workflows use per-step IDs (`<workflow-run-id>-<stage>-<cycle>`) and chain workspaces across steps via `resume_from`. Submitting the same ID and request again reads the existing job. The runner rejects a changed request for that ID. The VM belongs to a background job in the runner, so a dropped HTTP connection or worker restart leaves it running. When Hatchet assigns the task again, the worker reattaches using the same ID.

The runner admits one VM across all Linux workflows. Hatchet limits concurrency within each sandbox task, and the worker waits and retries when the local slot is occupied.

## VM boundary and saved files

The guest has no host directory mounts and receives a single virtio-net interface (`eth0`, `10.200.0.2/30`) attached to the host TAP device `hatchery-tap0` (`10.200.0.1/30`). Host `iptables`/`ip6tables` rules (`deploy/hatchery-net.sh`) masquerade outbound public internet traffic while dropping all inbound connections, all host `INPUT` traffic except DNS to `10.200.0.1:53` (`systemd-resolved`), and all forwarded traffic to private, LAN, Docker, Tailscale, and link-local ranges. The runner and guest exchange job inputs, logs, and artifacts through virtual block devices. The Hatchet credential is supplied to the worker by systemd and stays outside the VM. Host-side artifact collection reads bounded regions of the result disk as bytes. The guest mounts and modifies the workspace filesystem inside the VM. [Firecracker configuration](cmd/hatchery-runner/vm.json) · [Host network setup](deploy/hatchery-net.sh) · [Disk protocol](internal/microvm/protocol.go)

| Disk | Access | Contents |
| --- | --- | --- |
| Root image | Read-only | Guest supervisor, BusyBox, `git`, `agy` CLI, CA bundle, and Go toolchain. |
| Input disk | Read-only (`0600`) | Command or verified Go source, optional model/runtime secrets (deleted on VM exit), and optional workspace bundle. |
| Runtime `tmpfs` (`/run`) | RAM-only (`128 MiB`) | Ephemeral per-VM `$HOME/.gemini/antigravity-cli/antigravity-oauth-token` (`0600`) and `/run/hatchery/git-askpass` (`0700`); vanishes on VM power-off and never touches `/work`. |
| Result disk | Writable by the guest supervisor | Heartbeat, committed log byte counts, exit metadata, and the compressed workspace archive when available. |
| Workspace disk | Read/write | Files in `/work/workspace` and tool caches. The guest syncs this disk about every 10 seconds and at completion. |

The runner stores job records and artifacts on `homedesktop`.

```text
/var/lib/hatchery-firecracker/
├── inbox/                    staged workspace bundles
├── jails/firecracker/        temporary per-VM files
└── jobs/<run-id>/
    ├── job.json              job state and final result
    ├── stdout.log            captured stdout bytes
    ├── stderr.log            captured stderr bytes
    ├── workspace.ext4        saved workspace disk
    └── workspace.tar.gz      compressed export when available
```

Hatchet displays the job ID, outcome, exit status when available, byte counts, short text previews, and artifact location. The original log bytes and workspace files can be retrieved on `homedesktop`. See the [artifact retrieval and deployment guide](deploy/firecracker.md).

## Linear control plane & webhook bridge

Linear serves as the human-facing control plane for `dev-flow` via [`cmd/hatchery-linear`](cmd/hatchery-linear/main.go) and [`internal/linear`](internal/linear/client.go):

- **Public ingress:** Only `/webhooks/linear` is exposed publicly via Tailscale Funnel (`https://homedesktop.tailde98db.ts.net/webhooks/linear` → `http://127.0.0.1:8100/webhooks/linear`). All requests are size-limited (`1 MiB`), verified with constant-time HMAC-SHA256 against `Linear-Signature`, and checked against a 5-minute `webhookTimestamp` replay window.
- **Dedicated bot identity (`actor=app`):** `internal/linear` authenticates using a Linear OAuth Application (`Hatchery`) with the `client_credentials` grant (auto-renewing 30-day tokens and retrying once on `401`). Comments and state transitions are attributed to **Hatchery** (with optional per-stage `createAsUser` / `displayIconUrl` personas like `Hatchery Planner (via Hatchery)`), never a personal user account.
- **Loop prevention & two-layer project registry (`hosts` + `projects`):** At startup, the bridge resolves its own Linear actor ID via `viewer` and ignores all application/self-authored webhooks. `/etc/hatchery/projects.json` (example: [`deploy/projects.example.json`](deploy/projects.example.json), loaded via systemd `LoadCredential=projects.json`) separates reusable **Git host connections** (`hosts`: `provider`, `url`, optional `vm_url`, native bot `auth`, and `git_author`) from **Linear project bindings** (`projects`: `host`, `repo`, `base_branch`, optional `trigger_states` and `models`) and fails closed for any unlisted project.

### Cross-platform bot attribution

Hatchery keeps agent actions visually and cryptographically separated from human actions across every connected platform:

| Layer | Linear | Forgejo (`bot_token`) | GitHub (`github_app`) | GitLab (`project_token`, planned) |
| --- | --- | --- | --- | --- |
| **Platform actor** (PRs, comments, state moves) | OAuth App (`actor=app`, **Hatchery**) | Dedicated `hatchery-bot` account + PAT + Hatchery avatar | Native GitHub App installation token (`hatchery[bot]`) | Native project/group access token bot |
| **Git commits** | — | Runner injects `GIT_AUTHOR_*` / `GIT_COMMITTER_*` (`Hatchery <hatchery-bot@local>`) from host config | Same (`hatchery[bot]` noreply email) | Same |
| **Sub-agent role** | Native `createAsUser` (`Hatchery Planner (via Hatchery)`) | Bot actor + role header (`**[Hatchery · CI Fixer]**`) | Bot actor + role header | Bot actor + role header |
- **Required Linear workflow states (v1 1:1 contract):** Compatible Linear teams define states matching `dev-flow` (`Todo` trigger → `Planning` → `Plan Review` → `In Progress` → `CI & Fixing` → `PR Review` → `Concluding` → `Done`, plus `Needs Human`) and **`Testing`** (`started` category, created by a workspace admin under Team Settings → Workflow/Statuses because `actor=app` lacks admin scope) used as the verification staging state between `bug-flow` and `exploratory-flow`. Intermediate state moves are silent (no redundant status comments); Hatchery posts comments on Linear only at human touchpoints (**Plan Review** Plan PR link, **PR Review** code PR link, **Testing** bugfix completion report, **Done** report / QA verification evidence, and **Needs Human** escalations).
- **Routing & human review surfaces:** Issue moves into `HATCHERY_TRIGGER_STATES` (default `Ready,Todo`) trigger **`bug-flow`** (`ActionTriggerBugFlow`, `auto_merge: true`) when the issue carries the `Bug` label, or **`dev-flow`** (`wait_for_human: true`) otherwise. Both **Plan Review** (separate `[Proposal]` and `[Design]` PRs committing `openspec/changes/<change-id>/proposal.md` and `design.md`) and **PR Review** happen natively on the **Git host PR surface** (Forgejo or GitHub) via `forge:pr:event`: general and inline diff comments accumulate silently, `REQUEST_CHANGES` or `@<bot_username>` triggers a revision round, `APPROVED` auto-merges the PR (if not already merged) and advances the workflow, and closing without merging cancels the Linear issue and aborts. Linear slash commands (`/resume`, `/abort`) handle **Needs Human** escalations (`auth` / `ci-escalation` / `repro`).

## Runtime secrets, OAuth rotation, and expiry escalation

Secrets never pass through Hatchet payloads, `job.json`, `rootfs.ext4`, `/work` (`workspace.ext4` / `workspace.tar.gz`), or logs:

- **Host credential store:** Root-only (`0600`) files in `/etc/hatchery/` are loaded via systemd `LoadCredential=`:
  - `hatchery.service`: `hatchet-token`, `agy-oauth-token`, `linear-client-id`, `linear-client-secret`, `forgejo-token`, `github-app-id`, `github-installation-id`, `github-app-private-key`, `langfuse-public-key`, `langfuse-secret-key`, and `projects.json`
  - `hatchery-runner.service`: `agy-oauth-token` (raw Google OAuth JSON bundle), `forgejo-token` (`hatchery-bot` PAT), `forgejo-user` (`hatchery-bot`), `github-app-id`, `github-installation-id`, and `github-app-private-key` (short-lived 1-hour installation tokens minted on host; private key never enters VMs)
  - `hatchery-linear.service`: `hatchet-token`, `linear-client-id`, `linear-client-secret`, `linear-webhook-secret`, `forgejo-webhook-secret`, `github-webhook-secret`, and `projects.json`
- **Guest materialization & redaction:** When a request specifies `"credentials": ["agy"]` or `["forgejo"]`, the runner embeds the requested values in the ephemeral `0600` `source.img` (deleted on VM exit). Inside the guest, PID 1 locks down `/dev/vdb` (`0600`), writes `antigravity-oauth-token` (`0600`) and `git-askpass` (`0700`) exclusively on RAM-only `tmpfs` (`/run/hatchery`), and redacts full secret values plus nested JSON fields (`access_token`, `refresh_token`, `id_token`) to `[REDACTED]` in guest logs and errors (with defense-in-depth redaction in the runner).
- **Key rotation / re-sync:** Run [`deploy/sync-agy-oauth.sh`](deploy/sync-agy-oauth.sh) from an authenticated macOS workstation to re-extract the `gemini`/`antigravity` OAuth bundle from Apple Keychain (stripping the `go-keyring-base64:` prefix), validate its JSON without printing secrets, install it atomically as `/etc/hatchery/agy-oauth-token` on `homedesktop`, and restart `hatchery-runner.service`.
- **Expired OAuth handling:** If a credential file is missing/empty, the runner fails fast with HTTP `412 Precondition Failed`. If the OAuth refresh token has expired or been revoked, `agy -p ... --output-format stream-json` emits a terminal `"result"` event with `"status": "ERROR"` and `"error": "authentication failed or timed out"`. In `dev-flow`, durable agent tasks detect auth failures, move the Linear issue to **Needs Human**, post a comment instructing the operator to run `./deploy/sync-agy-oauth.sh`, pause durably on `linear:human:response` (`gate == 'auth'`), and retry the step from the last saved `resume_from` workspace once acknowledged.

## Limits and recovery

| Setting | Current default |
| --- | --- |
| VM capacity | One VM, 2 vCPUs, 4 GiB RAM, and a 2 GiB workspace disk |
| Runner service | 2 CPUs, 5 GiB RAM, and zero swap |
| Runner deadline | 24 hours from admission, including setup, execution, and export. The smoke timeout fixture uses 30 seconds. |
| Hatchet sandbox task deadlines | 48 hours to schedule and 48 hours 5 minutes to execute, including any wait for the local VM slot |
| Guest heartbeat | Sent every 2 seconds. The runner stops the VM after 60 seconds without a new heartbeat. |
| Transfer and logs | 256 MiB input bundle, 128 MiB compressed workspace export, first 8 MiB per log stream, and a 4 KiB preview per stream |
| Artifact retention | Stored until an operator removes them. Admission requires at least 12 GiB of free space. |

The heartbeat measures whether the guest supervisor is responsive, including when a command is quiet. The runtime deadline bounds how long a responsive VM can hold the slot.

| Event | Outcome |
| --- | --- |
| Command exits | The runner collects the result and any archive, reaps the VM, and removes the jail. A nonzero exit fails the Hatchet task. |
| Cancellation, deadline, or heartbeat loss | The runner stops the VM and retains the logs and workspace data already saved. A running Hatchet worker forwards cancellation to the runner. |
| Hatchet worker restarts | The VM keeps running. A reassigned worker reattaches to the same job. |
| Runner or host restarts | The live process ends. On startup the runner marks the job interrupted. A new `sandbox-job` can use `resume_from` to continue from the saved files in a fresh VM. |
| Missing or expired OAuth token | Missing/empty host credentials return HTTP `412`. Expired OAuth tokens cause `agy` to exit with `"authentication failed or timed out"`. `dev-flow` moves the Linear issue to **Needs Human**, prompts the operator to run `deploy/sync-agy-oauth.sh`, waits durably on `gate == 'auth'`, and retries from the saved `resume_from` workspace. |

## Implementation and evidence

- The [worker entry point](main.go) registers all workflows (`dev-flow`, `bug-flow`, `exploratory-flow`, `compound-flow`, and `sandbox-job`) and OpenTelemetry middleware (shared with [`cmd/hatchery-macos`](cmd/hatchery-macos/main.go) via [`internal/otel`](internal/otel/otel.go), which exports redacted traces directly to Langfuse v4 `/api/public/otel/v1/traces` with `x-langfuse-ingestion-version: "4"`). [`internal/trajectory`](internal/trajectory/parser.go) parses `agy --output-format stream-json` NDJSON into redacted Harbor `ATIF-v1.6` files (`/var/lib/hatchery-trajectories/<job-id>.atif.json`) and behavioral summaries (`skills_read`, `instructions_read`, tool call/error counts, failed commands, subagents, token usage), while [`internal/langfuse`](internal/langfuse/client.go) posts stage and workflow evaluation scores (`stage_first_pass`, `ci_first_pass`, `human_pr_revisions`, `tool_error_rate`, `compound_eval_gate`) and mines 24h friction digests via [`miner.go`](internal/langfuse/miner.go). The macOS worker (`software-factory-worker-ios`, [`deploy/com.hatchery.ios-worker.plist`](deploy/com.hatchery.ios-worker.plist)) registers `ios-sandbox-job` (with APFS copy-on-write `resume_from` workspace chaining, per-repo caches, Keychain `git-askpass` credentials + redaction, and Xcode/Simulator hygiene) and `ios-read-log` for full log retrieval. The [runner client](sandbox.go) submits jobs, polls status, fetches full log artifacts, and reports results to Hatchet, sharing bounded log capture, preview sanitization, and `git-askpass` helpers in [`internal/executil`](internal/executil/log.go). The [dev-flow orchestrator](devflow.go), [OpenSpec planning stages](devflow_plan.go), [OpenSpec implementation stage](devflow_implement.go), [multi-agent sandboxed code review stage](devflow_review.go), [sandboxed `agy` runner](devflow_agy.go), [trajectory telemetry bridge](devflow_telemetry.go), [PR review surface](devflow_pr.go), [8-node `bug-flow` orchestrator](bugflow.go) ([helpers](bugflow_helpers.go)), [daily `exploratory-flow` QA orchestrator](exploratory.go) ([helpers](exploratory_helpers.go)), and [daily `compound-flow` orchestrator](compound.go) wire all workflows with `structured_output` JSON verdicts, automated PR review + inline `path:line` posting (`Provider.SubmitPRReview`), auto-merge on approval via `Provider.MergePR`, post-PR-approval `archive-change` on `BaseBranch` (`dev-flow`), pure-Go deterministic `conclude` completion reporting, Harbor A/B eval gating, and durable `auth`/CI/repro escalation, rendering 17 externalized agent prompt templates from [`prompts/`](prompts/README.md) (`HATCHERY_PROMPTS_DIR`) via [`internal/prompts`](internal/prompts/prompts.go).
- The [runner job store](cmd/hatchery-runner/jobs.go) handles admission, idempotency, recovery, and artifact requests. The [VM lifecycle](cmd/hatchery-runner/vm.go) prepares disks, starts Firecracker, collects results, and cleans up.
- The [guest supervisor](cmd/hatchery-guest/main.go) mounts the workspace and runs commands. Its [output collector](cmd/hatchery-guest/output.go) publishes heartbeats and committed log data.
- The [Linear client & webhook router](internal/linear/client.go) handles `actor=app` OAuth authentication, GraphQL mutations/queries (`EnsureTeamWorkflowState`, `ListProjectIssues`, `CreateIssue`), HMAC-SHA256 verification, `Bug`-label routing (`ActionTriggerBugFlow`), project registry routing, and gate command parsing. The [webhook bridge](cmd/hatchery-linear/server.go) connects Tailscale Funnel ingress to Hatchet. The [Git forge client](internal/forge/forgejo.go) manages draft PRs, ready-for-review toggles, CI polling, and failing job log extraction.
- A 96-second job survived a worker restart and produced a 2 MiB log and an edited workspace. A recovery job returned a saved workspace and an 8 MiB binary log, with a text marker in the dashboard. [Worker restart test](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/b3c70dfd-90a0-49fe-9741-a61b9b66fd87) · [Workspace recovery test](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/db01952f-c8fa-4d52-b998-1211ea34630b) · [Linear webhook end-to-end test (`SAC-302`)](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/424f3029-8b42-4bdd-b054-1d33d274133f) · [Live `agy` CI-fix sandbox test (`SAC-298`)](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/44de2437-623c-43e6-ab2d-e3802271ed46) · [Live `dev-flow` first-half run (`SAC-303`)](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/dabe7c2c-5363-47d6-b3f8-15eb9bf2c898) · [Live board-drag revise+approve run (`SAC-304`)](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/a1695eb7-610e-4178-a83c-a505a55b40f9) · [Full end-to-end `dev-flow` run (`SAC-305`)](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/9f7af22a-0c4c-44e8-9eb1-6ee744e26cb7) · [Generated Forgejo PR #4](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/4) · [Dedicated Plan PR + Code PR end-to-end run (`SAC-311`)](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/5737d8cb-07b7-4547-ba48-80e0a5c7ec3b) ([Plan PR #8](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/8) · [Code PR #9](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/9)) · [OpenSpec multi-subflow end-to-end run (`SAC-312`)](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/8b019278-afbb-4ab8-b250-4ae3e0bf7975) ([`openspec-plan-flow`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/e2bf845f-67bb-4e97-935a-2af3900151f0) · [`openspec-implement-flow`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/504d972c-0bac-4e43-bb2e-63e84ea785c0) · [`code-review-flow`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/effe4c00-ee94-4aaa-9721-70895be66187) · [Proposal PR #10](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/10) · [Design PR #11](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/11) · [Code PR #12](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/12)) · [Unified 11-node linear DAG + multi-agent PR review + post-approval archive end-to-end run (`SAC-313`)](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/62f020d4-0842-47f2-aba9-e1812b5f4a34) ([Proposal PR #13](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/13) · [Design PR #14](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/14) · [Code PR #15](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/15)) · [Linux closed-loop `exploratory-flow` + `bug-flow` E2E (`SAC-325` / `SAC-326`)](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/fc7237d8-2f95-4f5f-af3a-acac4ff5e880) ([`bug-flow` `b4de3d30`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/b4de3d30-aadf-42ef-89dd-e5fc69bf3c4a) · [PR #16](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/16) · [Verify Run 2 `13cfe265`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/13cfe265-12dc-47de-8cf7-69d49c9a60cc) · [Webhook `already_fixed` `SAC-327`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/7b74c2ed-3b43-4b76-bcbd-a3775e82f874) · [Verify `68419e87`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/68419e87-1f2e-420d-aef3-9b1534918f41)) · [iOS closed-loop `exploratory-flow` + `bug-flow` E2E (`SAC-328`)](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/d9e901b9-9825-464a-a8a5-93a8dbb79247) ([`bug-flow` `477349ed`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/477349ed-88d8-4ba8-966f-67d0ee6e8236) · [PR #3](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-ios-test/pulls/3) · [Verify Run 2 `d214821f`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/d214821f-00c6-4a1c-bd1f-25f4be33f4e0))
