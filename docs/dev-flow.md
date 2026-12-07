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
  - **Git-host Plan PR review surface:** After the internal Planner ↔ Plan Reviewer loop finishes, `plan-and-review` commits the plan markdown to `docs/plans/<issue-id>.md` on `hatchery/<issue-id>-plan`, opens a dedicated ready-for-review `[Plan]` PR on the Git host (Forgejo or GitHub), and moves the Linear issue to **Plan Review** with the PR link. General comments and inline diff comments on the plan file accumulate silently; submitting **`REQUEST_CHANGES`** (or mentioning `@<bot_username>`) moves Linear back to **Planning**, revises the plan file, pushes a new commit, replies on the PR, and moves Linear back to **Plan Review**. Once approved (`APPROVED`) or merged, `dev-flow` moves on to `open-pr` (branching cleanly off `origin/<baseBranch>`); closing the Plan PR without merging moves Linear to **Canceled** and aborts.
  - **Git-host Code PR review surface (SAC-300):** Once CI is green and the implementation PR is marked ready, human review comments and final PR approval happen natively on the **Git host PR surface** (Forgejo or GitHub) via `POST /webhooks/forgejo` / `POST /webhooks/github` (`forge:pr:event`). Standalone PR conversation comments and single inline comments accumulate silently so multiple comments do not trigger separate agent runs; submitting a formal **`REQUEST_CHANGES`** review (or directly mentioning `@<bot_username>`, e.g. `@hatchery-bot`) wakes up `pr-review` immediately and passes all accumulated comments, inline diff comments, and review feedback in one batch to the agent, pushes updated commits, re-verifies CI, and replies on the PR. Once the human approves (`APPROVED`) or merges the PR, `pr-review` proceeds to `conclude`; closing the PR without merging moves the Linear issue to **Canceled** and aborts.
  - **Linear escalation gates** (`ctx.WaitForEvent("linear:human:response", ...)`): **CI escalation** (after 3 consecutive CI failures) and **Auth escalation** (`gate == 'auth'`), both via **Needs Human** (`/resume`, `/abort`).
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
- **Linear escalation gate commands (`Needs Human`):** Commenting on the issue with a command on the first non-empty line emits `linear:human:response` for `auth` and `ci-escalation` gates:
  - `/resume [auth|ci] [notes]` (aliases: `/retry`, `resume`, `retry`)
  - `/abort [auth|ci] [reason]` (aliases: `abort`, `/cancel`)
  - When the gate name is omitted, it is inferred from the comment (`auth` if it mentions auth/oauth/token, otherwise `ci-escalation`).
  - Plan Review and PR Review happen natively on the Git host PRs (`forge:pr:event`), not via Linear comments.

## Current Status

The full 7-node DAG, state handoff (`devFlowState`), configurable cycle loops, event-driven Forgejo webhook bridge (`POST /webhooks/forgejo`), and durable human gates are implemented in [`devflow.go`](../devflow.go), [`devflow_agy.go`](../devflow_agy.go), and [`devflow_pr.go`](../devflow_pr.go), with externalized Go `text/template` agent prompts in [`prompts/`](../prompts/README.md) loaded via [`internal/prompts`](../internal/prompts/prompts.go) (`HATCHERY_PROMPTS_DIR`). All seven nodes (`intake`, `plan-and-review`, `open-pr`, `implement-and-review`, `ci-and-fix`, `pr-review`, and `conclude`) run live against Firecracker `agy` sandboxes, Linear, and Forgejo. Example payload: [`deploy/dev-flow-input.json`](../deploy/dev-flow-input.json).

### Implementation Roadmap

1. **Networked Firecracker sandbox + `agy` guest image (Done — SAC-295, SAC-296):** TAP/NAT outbound internet, `agy` + `git` in rootfs, per-step runner job IDs (`<workflow-run-id>-<stage>-<cycle>`) with `resume_from` chaining, per-step model selection, runtime OAuth/Forgejo secret injection (`tmpfs` + log redaction), and `deploy/sync-agy-oauth.sh` rotation helper.
2. **Linear webhook bridge & API client (Done — SAC-297):** `internal/linear` (`client_credentials` `actor=app` OAuth client with per-stage `createAsUser` comment personas, state transitions, HMAC-SHA256 verification) and `cmd/hatchery-linear` (`deploy/hatchery-linear.service`) exposed via Tailscale Funnel on `homedesktop`.
3. **Forgejo integration & project registry (Done — SAC-298):** Host-agnostic `internal/forge` `Provider` interface + Forgejo client (draft PRs, ready toggle, Actions runs/jobs CI polling, failing stdout log extraction), declarative `/etc/hatchery/projects.json` mapping Linear projects to Git remotes, scoped TAP allowlist (`10.200.0.1:8098`), and `devpts` + `bash` in guest rootfs for `agy` PTY tool execution.
4. **Wire `dev-flow` first half (Done — SAC-299):** Wired `intake`, `plan-and-review`, `open-pr`, and `implement-and-review` to sandboxed `agy` CLI steps, structured JSON verdicts, durable `auth` expiry escalation to **Needs Human**, Linear state/comment updates, and Forgejo draft PR creation.
5. **Wire `dev-flow` second half (Done — SAC-300):** Wired `ci-and-fix` (event-driven CI observation + `agy` CI Fixer loop + **Needs Human** escalation), `pr-review` (Forgejo webhook-driven native PR review surface supporting general PR comments, inline diff comments, `REQUEST_CHANGES`, `APPROVED`, direct merge, and close-to-abort), and `conclude` (agent-owned compound step committing learnings directly to `main` and posting the final Linear report).
