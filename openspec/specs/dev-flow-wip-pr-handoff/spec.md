# dev-flow-wip-pr-handoff Specification

## Purpose

Defines the pre-implementation `open-wip-pr` handoff stage in `dev-flow`, covering Hatchet DAG task naming, sandboxed branch push of active OpenSpec planning artifacts, Draft Code PR creation, concise Linear `In Progress` Draft PR link notification, and fail-closed error handling.

## Requirements

### Requirement: Explicit pre-implementation open-wip-pr DAG node in dev-flow
The `dev-flow` workflow SHALL register its pre-implementation branch and draft pull request handoff task under the exact Hatchet task name `open-wip-pr`, positioned immediately after `plan-demo` and immediately before `apply-change`, while leaving `bug-flow`'s post-fix `open-pr` task unchanged.

#### Scenario: dev-flow registers open-wip-pr between plan-demo and apply-change
- **WHEN** the worker registers the 12-node `dev-flow` workflow with Hatchet
- **THEN** node 6 MUST be named `open-wip-pr` with `plan-demo` as its parent and `apply-change` depending on `open-wip-pr`
- **AND** no task named `open-pr` SHALL exist in `dev-flow`

#### Scenario: bug-flow retains its post-fix open-pr node
- **WHEN** the worker registers all workflows including `dev-flow` and `bug-flow`
- **THEN** `bug-flow` MUST continue registering its post-fix pull request task as `open-pr` after `fix-bug`

### Requirement: Sandboxed pre-implementation branch push and Draft Code PR creation
During `open-wip-pr`, `dev-flow` SHALL resume the Linux planning workspace under sandbox stage `open-wip-pr` (cycle `1`), push the active `openspec/changes/<change-id>/` planning bundle on branch `hatchery/<issue-id>`, open a Draft Code PR against the configured base branch, and record the resulting workspace job ID, commit SHA, PR metadata, and `open-wip-pr:<pr_url>` trace entry.

#### Scenario: Standard Linux project pushes planning bundle and opens Draft PR
- **WHEN** `open-wip-pr` executes after `plan-demo` with a valid Linux planning workspace and configured Git forge
- **THEN** the worker MUST run sandbox stage `open-wip-pr` (cycle `1`) resuming from the prior planning workspace using the project's effective rootfs image and Git credentials
- **AND** the worker MUST open a Draft Code PR targeting the base branch from `hatchery/<issue-id>` and persist the returned PR number, PR HTML URL, updated head commit SHA, and trace entry `open-wip-pr:<pr_url>`

#### Scenario: Hybrid macOS project preserves Linux planning workspace for archive-change
- **WHEN** `open-wip-pr` executes for a project configured with `code_runner: "macos"`
- **THEN** `open-wip-pr` MUST still execute on the Linux planning sandbox under stage `open-wip-pr` and persist the Linux planning workspace ID `<run-id>-open-wip-pr-1`
- **AND** downstream `apply-change` MUST check out the pushed remote branch on the macOS runner while post-merge `archive-change` resumes from the Linux `<run-id>-open-wip-pr-1` workspace

### Requirement: Concise Linear In Progress notification with Draft PR URL
After creating the Draft Code PR in `open-wip-pr`, `dev-flow` SHALL transition the tracked Linear issue to `In Progress`, post a single-line comment attributed to the `Hatchery` persona containing the Draft PR URL so humans can follow implementation commits live before `pr-review`, and append `linear:In Progress` to the workflow trace without duplicating the comment in downstream stages.

#### Scenario: Linear issue transitions to In Progress with numbered Draft PR link
- **WHEN** `open-wip-pr` creates a Draft Code PR with positive PR number `42` and HTML URL `https://forgejo.local/org/repo/pulls/42` while Linear integration is configured
- **THEN** `open-wip-pr` MUST move the Linear issue to `In Progress` and post `WIP Draft PR #42 opened (follow implementation commits live): https://forgejo.local/org/repo/pulls/42` attributed to persona `Hatchery`
- **AND** `open-wip-pr` MUST append `linear:In Progress` to the workflow trace without logging or exposing Git or OAuth credentials

#### Scenario: Draft PR response without positive PR number omits hash-zero token
- **WHEN** `open-wip-pr` receives a Draft Code PR response with HTML URL `https://forgejo.local/org/repo/pulls/pending` and PR number `0`
- **THEN** the `Hatchery` Linear comment on `In Progress` MUST omit `#0` and read `WIP Draft PR opened (follow implementation commits live): https://forgejo.local/org/repo/pulls/pending`

#### Scenario: Downstream stages and OAuth recovery do not duplicate the WIP Draft PR comment
- **WHEN** `open-wip-pr` has already recorded `linear:In Progress` and the workflow advances to `apply-change` or recovers from a `Needs Human` OAuth `auth` escalation back to `In Progress`
- **THEN** downstream execution MUST NOT re-post the WIP Draft PR comment on Linear

#### Scenario: Worker runs without configured Linear integration
- **WHEN** `open-wip-pr` creates a Draft Code PR in an environment where Linear credentials are not configured
- **THEN** `open-wip-pr` MUST log the `In Progress` transition locally, append `open-wip-pr:<pr_url>` and `linear:In Progress` to the workflow trace, and complete without error

### Requirement: Fail-closed error handling and side-effect ordering in open-wip-pr
`open-wip-pr` SHALL execute branch push, Draft Code PR creation, and Linear `In Progress` transition in strict sequence and MUST fail closed with an `open-wip-pr: ` error prefix (or upstream parent-output error) whenever prerequisites, sandbox push, Git forge calls, or Linear transitions fail.

#### Scenario: Missing runtime prerequisites or unreadable parent output fails fast
- **WHEN** `open-wip-pr` is invoked without a configured sandbox runner, without a configured forge provider, or when reading `plan-demo` parent output fails
- **THEN** `open-wip-pr` MUST return an error immediately without running a sandbox job, creating a Draft PR, or mutating Linear state

#### Scenario: Sandbox branch push or Draft PR creation fails before Linear transition
- **WHEN** the sandboxed `open-wip-pr` branch push fails, forge provider initialization fails, or Draft PR creation returns an error
- **THEN** `open-wip-pr` MUST return an `open-wip-pr: `-prefixed error and MUST NOT transition the Linear issue to `In Progress` or post a Draft PR comment

#### Scenario: Linear In Progress transition or comment fails after Draft PR creation
- **WHEN** Draft PR creation succeeds but the Linear `In Progress` state transition and comment request returns an error
- **THEN** `open-wip-pr` MUST fail closed with an `open-wip-pr: move issue to In Progress:` error and MUST NOT record `linear:In Progress` in the workflow trace
