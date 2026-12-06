# Hatchery `dev-flow` Software Development Workflow

`dev-flow` is a single Hatchet workflow (`client.NewWorkflow("dev-flow")`) representing Hatchery's standard software development method. Each major phase is a linear DAG node, with bounded agent review/CI loops and durable human gates running inside `NewDurableTask` nodes.

## Workflow DAG

```mermaid
flowchart LR
    A["intake"] --> B["plan-and-review"]
    B --> C["open-pr"]
    C --> D["implement-and-review"]
    D --> E["ci-and-fix"]
    E --> F["pr-review"]
    F --> G["conclude"]
```

- **Linear control plane (v1 1:1 state contract):** Compatible Linear teams configure states matching `dev-flow` 1:1: **Todo** (trigger) → **Planning → Plan Review → In Progress → CI & Fixing → PR Review → Concluding → Done**, plus **Needs Human** for escalations. Moving a Linear issue to **Ready** or **Todo** triggers `dev-flow` via the Tailscale Funnel webhook bridge on `homedesktop`.
- **Human gates & review surfaces:**
  - **Linear gates** (`ctx.WaitForEvent("linear:human:response", ...)`): **Plan Review** (leave normal comments and drag back to **Planning** to revise, drag to **In Progress** to approve, or drag to **Canceled** to abort; `/approve`, `/revise`, `/abort` also work), **CI escalation** (after 3 consecutive CI failures), and **Auth escalation** (`gate == 'auth'`).
  - **Git-host PR review surface (target for SAC-300):** Once CI is green and the PR is marked ready, human review comments and final PR approval happen directly on the **Git host PR surface** (Forgejo now, GitHub/GitLab later) rather than via Linear slash commands. When a human leaves review comments or requests changes on the PR, the planning/agent loop reacts to that feedback and updates the PR; once the human approves the PR on the Git host, `pr-review` proceeds to `conclude`.
- **Expired OAuth handling:** If any sandboxed `agy` step fails due to missing/expired OAuth credentials (HTTP `412` from the runner or `agy` returning `"authentication failed or timed out"`), the durable task moves the Linear issue to **Needs Human**, posts a comment with the one-command refresh (`./deploy/sync-agy-oauth.sh`), waits durably on `linear:human:response` (`gate == 'auth'`), and retries the step from the last saved `resume_from` workspace once the human refreshes the token and replies.
- **Agent loops (all adjustable, default 3 cycles):**
  - `plan-and-review`: Planner agent ↔ Plan Reviewer agent until agreement or cap, then human Plan Gate.
  - `implement-and-review`: Implementer agent ↔ Code Reviewer agent until agreement or cap.
  - `ci-and-fix`: Forgejo CI observer ↔ CI Fixer agent until green or cap (escalates to **Needs Human** after 3 consecutive failures).
- **Agent-owned compound step (`conclude`):** Updates project skills, hooks, `AGENTS.md`, and rules directly on `main` (no human PR) and posts the final report to Linear.
- **Sandbox runtime (target):** Each agent step runs inside a networked Hatchery Firecracker microVM invoking the `agy` CLI with OAuth credentials and configurable per-role model selection.

## Linear Webhook Bridge & Human Gate Commands

`cmd/hatchery-linear` (`deploy/hatchery-linear.service`) exposes `POST /webhooks/linear` via **Tailscale Funnel** (`https://homedesktop.tailde98db.ts.net/webhooks/linear`):

- **Bot identity:** Authenticates as the **Hatchery** Linear OAuth Application (`actor=app`, `client_credentials` 30-day tokens) so comments and state transitions appear from **Hatchery** (or per-stage `<Role> (via Hatchery)` personas via `createAsUser`), and self-authored webhooks are ignored by actor ID.
- **Fail-closed project registry (`hosts` + `projects`):** `/etc/hatchery/projects.json` (`deploy/projects.example.json`) defines reusable Git host connections (`provider`, `url`, `vm_url`, native bot `auth`, `git_author`) and binds each Linear project to a host + `repo` (currently `hatchery-test` → `local-forgejo` / `sachin/hatchery-test` as `hatchery-bot`); webhooks for any unlisted project are ignored.
- **Triggering:** Moving a tracked issue into `HATCHERY_TRIGGER_STATES` (default `Ready,Todo`) triggers `dev-flow` with `wait_for_human: true`.
- **Human gate comments:** Commenting on the issue with a command on the first non-empty line emits `linear:human:response`:
  - `/approve [plan|pr|ci|auth] [notes]` (aliases: `approve`, `lgtm`)
  - `/revise [plan|pr] <feedback>` (aliases: `revise`, `/changes`)
  - `/resume [auth|ci] [notes]` (aliases: `/retry`, `resume`, `retry`)
  - `/abort [ci|plan|pr|auth] [reason]` (aliases: `abort`, `/cancel`)
  - When the gate name is omitted, it is inferred from the issue's current Linear state (`Plan Review` → `plan`, `PR Review`/`Human Review` → `pr`, `Needs Human` → `auth` if comment mentions auth/oauth/token else `ci-escalation`).

## Current Status

The full 7-node DAG, state handoff (`devFlowState`), configurable cycle loops, and durable `WaitForEvent` human gates are implemented in [`devflow.go`](../devflow.go) and [`devflow_agy.go`](../devflow_agy.go). The first four nodes (`intake`, `plan-and-review`, `open-pr`, and `implement-and-review`) run live against Firecracker `agy` sandboxes, Linear, and Forgejo (with durable `auth` expiry escalation); `ci-and-fix`, `pr-review`, and `conclude` remain stubbed for SAC-300. Example payload: [`deploy/dev-flow-input.json`](../deploy/dev-flow-input.json).

### Implementation Roadmap

1. **Networked Firecracker sandbox + `agy` guest image (Done — SAC-295, SAC-296):** TAP/NAT outbound internet, `agy` + `git` in rootfs, per-step runner job IDs (`<workflow-run-id>-<stage>-<cycle>`) with `resume_from` chaining, per-step model selection, runtime OAuth/Forgejo secret injection (`tmpfs` + log redaction), and `deploy/sync-agy-oauth.sh` rotation helper.
2. **Linear webhook bridge & API client (Done — SAC-297):** `internal/linear` (`client_credentials` `actor=app` OAuth client with per-stage `createAsUser` comment personas, state transitions, HMAC-SHA256 verification) and `cmd/hatchery-linear` (`deploy/hatchery-linear.service`) exposed via Tailscale Funnel on `homedesktop`.
3. **Forgejo integration & project registry (Done — SAC-298):** Host-agnostic `internal/forge` `Provider` interface + Forgejo client (draft PRs, ready toggle, Actions runs/jobs CI polling, failing stdout log extraction), declarative `/etc/hatchery/projects.json` mapping Linear projects to Git remotes, scoped TAP allowlist (`10.200.0.1:8098`), and `devpts` + `bash` in guest rootfs for `agy` PTY tool execution.
4. **Wire `dev-flow` first half (Done — SAC-299):** Wired `intake`, `plan-and-review`, `open-pr`, and `implement-and-review` to sandboxed `agy` CLI steps, structured JSON verdicts, durable `auth` expiry escalation to **Needs Human**, Linear state/comment updates, and Forgejo draft PR creation.
5. **Wire `dev-flow` second half (Next — SAC-300):** Wire `ci-and-fix`, `pr-review` (native Git-host PR review comments + approval on Forgejo/GitHub rather than Linear slash commands), and `conclude` (compound) nodes.
