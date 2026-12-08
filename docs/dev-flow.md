# Hatchery `dev-flow` Software Development Workflow

`dev-flow` is a single Hatchet workflow (`client.NewWorkflow("dev-flow")`) representing Hatchery's standard software development method. Each major phase is a linear DAG node, with bounded agent review/CI loops and durable human gates running inside `NewDurableTask` nodes.

## Workflow DAG

```mermaid
flowchart LR
    A["intake"] --> B1["propose-and-review"]
    B1 --> B2["design-and-review"]
    B2 --> B3["specs-and-tasks"]
    B3 --> C["open-pr"]
    C --> D["apply-change"]
    D --> CR["code-review"]
    CR --> E["ci-and-fix"]
    E --> F["pr-review"]
    F --> G["archive-change"]
    G --> H["conclude"]
```

- **Linear control plane (v1 1:1 state contract):** Compatible Linear teams configure states matching `dev-flow` 1:1: **Todo** (trigger) → **Planning → Plan Review → In Progress → CI & Fixing → PR Review → Concluding → Done**, plus **Needs Human** for escalations. Moving a Linear issue to **Ready** or **Todo** triggers `dev-flow` via the Tailscale Funnel webhook bridge on `homedesktop`.
- **Human gates & review surfaces:**
  - **OpenSpec planning stages (`propose-and-review` → `design-and-review` → `specs-and-tasks`):** Registered directly on `dev-flow` so each gate is visible on the main Hatchet DAG: (1) `propose-and-review` auto-bootstraps `openspec/config.yaml` (`schema: spec-driven`) if missing, explores the codebase & `openspec/specs/`, generates `openspec/changes/<change-id>/proposal.md`, and opens a separate **`[Proposal]` PR** on `hatchery/<issue-id>-proposal`; (2) once `[Proposal]` is approved (auto-merged by Hatchery) or merged, `design-and-review` reads repo architecture guidance (`architecture.md`, `AGENTS.md`, `openspec/config.yaml`) + `proposal.md`, generates `design.md`, and opens a separate **`[Design]` PR** on `hatchery/<issue-id>-design`; (3) once `[Design]` is approved (auto-merged) or merged, `specs-and-tasks` generates delta `specs/<capability>/spec.md` + `- [ ] X.Y` `tasks.md` verified by `openspec validate <change-id> --strict` + reviewer agent, proceeding automatically into `open-pr`.
  - **Git-host Code PR review surface (SAC-300):** During `implement-and-review`, `ci-and-fix`, and `pr-review`, `openspec/changes/<change-id>/` (`proposal.md`, `design.md`, `specs/**`, and checked-off `- [x]` `tasks.md`) stays **active** (unarchived) on the Code PR branch so human reviewers inspect active specs and tasks alongside the implementation. Once CI is green and the implementation PR is marked ready, human review comments and final PR approval happen natively on the **Git host PR surface** (Forgejo or GitHub) via `POST /webhooks/forgejo` / `POST /webhooks/github` (`forge:pr:event`). Standalone PR conversation comments and single inline comments accumulate silently so multiple comments do not trigger separate agent runs; submitting a formal **`REQUEST_CHANGES`** review (or directly mentioning `@<bot_username>`, e.g. `@hatchery-bot`) wakes up `pr-review` immediately and passes all accumulated comments, inline diff comments, and review feedback in one batch to the agent, pushes updated commits, re-verifies CI, and replies on the PR. Once the human approves (`APPROVED`, auto-merging via `Provider.MergePR`) or merges the PR, `pr-review` proceeds to `archive-change`; closing the PR without merging moves the Linear issue to **Canceled** and aborts.
  - **Linear escalation gates** (`ctx.WaitForEvent("linear:human:response", ...)`): **CI escalation** (after 3 consecutive CI failures) and **Auth escalation** (`gate == 'auth'`), both via **Needs Human** (`/resume`, `/abort`).
- **Expired OAuth handling:** If any sandboxed `agy` step fails due to missing/expired OAuth credentials (HTTP `412` from the runner or `agy` returning `"authentication failed or timed out"`), the durable task moves the Linear issue to **Needs Human**, posts a comment with the one-command refresh (`./deploy/sync-agy-oauth.sh`), waits durably on `linear:human:response` (`gate == 'auth'`), and retries the step from the last saved `resume_from` workspace once the human refreshes the token and replies.
- **Agent DAG stages & bounded loops (all adjustable, default 3 cycles):**
  - OpenSpec planning (`propose-and-review`, `design-and-review`, `specs-and-tasks`): Proposer ↔ Proposal Reviewer (`[Proposal]` PR) → Designer ↔ Design Reviewer (`[Design]` PR) → Spec/Tasks Generator ↔ `openspec validate --strict` + Spec/Tasks Reviewer.
  - Implementation & sandboxed multi-agent code review (`apply-change` → `code-review`): `apply-change` implements `tasks.md` and pushes the initial patch to the Draft Code PR (keeping `openspec/changes/<change-id>/` active). `code-review` launches a single sandboxed multi-agent review orchestrator (`code_reviewer.tmpl`) over the PR patch — spawning sub-agents inside the sandbox for OpenSpec compliance, code quality, and security/SAST, deduplicating findings, and returning structured JSON (`verdict`, `summary`, `path:line` `findings`) that Hatchery posts directly onto the PR via `Provider.SubmitPRReview`. When issues are flagged, `code-review` loops `implement → push → code-review` up to `MaxImplCycles` before advancing to `ci-and-fix`.
  - `ci-and-fix`: CI observer ↔ CI Fixer agent until green or cap (escalates to **Needs Human** after 3 consecutive failures).
- **Internal post-PR-approval archive (`archive-change`):** After the Code PR is approved and merged into `BaseBranch`, checks out `BaseBranch`, syncs delta specs into `openspec/specs/<capability>/spec.md`, moves `openspec/changes/<change-id>/` to `openspec/changes/archive/YYYY-MM-DD-<change-id>/` (`openspec archive <change-id> --yes` + `openspec validate --all --strict`), and pushes `chore(openspec): archive <change-id>` directly to `BaseBranch`.
- **Deterministic completion & Linear report (`conclude`):** A zero-VM, zero-LLM pure-Go node that formats a structured Markdown completion summary (delivered issue & repository `HEAD`, `[Proposal]` / `[Design]` / Code PR links, archived OpenSpec change path, and per-stage cycle counts), posts it to Linear, and transitions the issue from **Concluding** to **Done**. Repository-wide agentic compounding (`AGENTS.md`, `openspec/config.yaml`, skills, hooks, and rules) is decoupled from per-ticket `conclude` into the scheduled `compound-flow`.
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

The full 11-node linear `dev-flow` DAG, state handoff (`devFlowState`), configurable cycle loops, event-driven Forgejo/GitHub webhook bridge, and durable human gates are implemented in [`devflow.go`](../devflow.go), [`devflow_plan.go`](../devflow_plan.go), [`devflow_implement.go`](../devflow_implement.go), [`devflow_review.go`](../devflow_review.go), [`devflow_agy.go`](../devflow_agy.go), and [`devflow_pr.go`](../devflow_pr.go), with 11 externalized Go `text/template` agent prompts in [`prompts/`](../prompts/README.md) loaded via [`internal/prompts`](../internal/prompts/prompts.go) (`HATCHERY_PROMPTS_DIR`) plus pure-Go completion reporting in `conclude`. Example payload: [`deploy/dev-flow-input.json`](../deploy/dev-flow-input.json).

### Implementation Roadmap

1. **Networked Firecracker sandbox + `agy` guest image (Done — SAC-295, SAC-296):** TAP/NAT outbound internet, `agy` + `git` in rootfs, per-step runner job IDs (`<workflow-run-id>-<stage>-<cycle>`) with `resume_from` chaining, per-step model selection, runtime OAuth/Forgejo secret injection (`tmpfs` + log redaction), and `deploy/sync-agy-oauth.sh` rotation helper.
2. **Linear webhook bridge & API client (Done — SAC-297):** `internal/linear` (`client_credentials` `actor=app` OAuth client with per-stage `createAsUser` comment personas, state transitions, HMAC-SHA256 verification) and `cmd/hatchery-linear` (`deploy/hatchery-linear.service`) exposed via Tailscale Funnel on `homedesktop`.
3. **Forgejo integration & project registry (Done — SAC-298):** Host-agnostic `internal/forge` `Provider` interface + Forgejo client (draft PRs, ready toggle, Actions runs/jobs CI polling, failing stdout log extraction), declarative `/etc/hatchery/projects.json` mapping Linear projects to Git remotes, scoped TAP allowlist (`10.200.0.1:8098`), and `devpts` + `bash` in guest rootfs for `agy` PTY tool execution.
4. **Wire `dev-flow` first half (Done — SAC-299):** Wired `intake`, `plan-and-review`, `open-pr`, and `implement-and-review` to sandboxed `agy` CLI steps, structured JSON verdicts, durable `auth` expiry escalation to **Needs Human**, Linear state/comment updates, and Forgejo draft PR creation.
5. **Wire `dev-flow` second half (Done — SAC-300, updated SAC-315):** Wired `ci-and-fix` (event-driven CI observation + `agy` CI Fixer loop + **Needs Human** escalation), `pr-review` (Forgejo webhook-driven native PR review surface supporting general PR comments, inline diff comments, `REQUEST_CHANGES`, `APPROVED`, direct merge, and close-to-abort), and `conclude` (decoupled in `SAC-315` into a zero-VM pure-Go completion & Linear `Done` reporting node, moving repository compounding to `compound-flow`).
