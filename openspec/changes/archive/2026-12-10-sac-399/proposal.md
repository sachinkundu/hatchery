# Proposal

## Why

In `dev-flow`, the task node between `plan-demo` and `apply-change` is currently named `open-pr`, obscuring that it runs *before* code implementation to push the unarchived OpenSpec planning bundle (`proposal.md`, `design.md`, `specs/**`, `tasks.md`, `demo-plan.md`) and open a `WIP:` Draft Code PR — unlike `bug-flow`'s `open-pr`, which runs *after* `fix-bug` — while its silent Linear transition to `In Progress` leaves humans without a link to follow live implementation commits before `pr-review`. Delivering this explicit `open-wip-pr` handoff and Linear Draft PR link comment as the first self-hosted `dev-flow` change on `sachin/hatchery` also validates Hatchery's end-to-end DAG-change release lifecycle (`Prod PR -> Merge -> Staging E2E -> Drain-Gated Promote`).

## What Changes

- **BREAKING (in-flight `dev-flow` DAG checkpoints):** Rename `dev-flow`'s `open-pr` Hatchet task node to `open-wip-pr` in `devflow.go` (`registerDevFlow`, `handleOpenWIPPR`, sandbox step stage name, log/error prefixes, and `devFlowState.Trace` entry `open-wip-pr:<pr_url>`).
- Post a concise Linear comment attributed to the `Hatchery` persona containing the `WIP:` Draft Code PR link when `open-wip-pr` transitions the Linear issue to `In Progress`, allowing humans to follow implementation, code-review, and CI commits live before `pr-review` marks the PR ready.
- Update unit tests in `devflow_test.go` to assert the `open-wip-pr` DAG task name, sandbox/trace entries, and Linear `In Progress` Draft PR URL comment.
- Update living workflow documentation and DAG diagrams in `docs/dev-flow.md`, `README.md`, `architecture.md`, and `AGENTS.md`.

### Non-Goals / Out of Scope

- Changing `bug-flow`'s post-fix `open-pr` node (`bugflow.go`, `bugflow_test.go`, `docs/bug-flow.md`), `exploratory-flow`, or `compound-flow`.
- Altering Draft PR body content, Git forge draft PR semantics, or `pr-review` ready-for-review behavior.
- Modifying externalized agent prompt templates (`prompts/*.tmpl`), systemd service units, or project-registry schemas.

## Capabilities

### New Capabilities
- `dev-flow-wip-pr-handoff`: Pre-implementation branch push, `WIP:` Draft Code PR creation, `open-wip-pr` Hatchet DAG task contract, and Linear `In Progress` Draft PR URL notification in `dev-flow`.

### Modified Capabilities
None (`openspec/specs/` currently has no existing capability specs).

## Impact

- **Code & Unit Tests:** `devflow.go` (`registerDevFlow`, `handleOpenWIPPR`) and `devflow_test.go`.
- **Living Documentation:** `docs/dev-flow.md`, `README.md`, `architecture.md`, and `AGENTS.md`.
- **Contract & Surface Compatibility:**
  - **Hatchet DAG task name:** **Changed (`open-pr` -> `open-wip-pr` in `dev-flow` only).** Because Hatchet resolves durable checkpoints and `ctx.ParentOutput` by DAG task name, deploying directly onto an active Production worker would break in-flight `dev-flow` runs. `bug-flow` (`open-pr`), `exploratory-flow`, and `compound-flow` DAG task names are unchanged.
  - **Workflow state JSON contract (`devFlowInput` / `devFlowState`):** No struct field or JSON tag changes (`devFlowState.Trace` records `open-wip-pr:<pr_url>` instead of `open-pr:<pr_url>`).
  - **Prompt templates (`prompts/*.tmpl`):** Unchanged.
  - **Systemd units (`deploy/*.service`):** Unchanged.
  - **Project-registry schema (`/etc/hatchery/projects*.json`):** Unchanged.
  - **Dependencies & External APIs:** Uses existing `internal/forge` (`CreateDraftPR`) and `internal/linear` (`MoveAndComment` with `CreateAsUser: "Hatchery"`); no new Go module dependencies.
- **Post-Merge Rollout & Self-Hosting Validation:**
  - Because `dev-flow` renames a Hatchet DAG task node, post-merge deployment MUST follow the two-stage promotion flow (`docs/staging-and-self-hosting.md`): deploy merged `main` to Staging via `deploy/deploy-staging.sh`, verify a live Staging `dev-flow` E2E run on `hatchery-test` executes `open-wip-pr` and posts the Draft PR URL on Linear `In Progress`, and promote atomically to Production via `deploy/promote-prod.sh` once Production drains to `0` active runs (without disrupting `polestr`).
