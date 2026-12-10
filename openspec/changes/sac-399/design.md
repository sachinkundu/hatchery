# Design

## Context

See `proposal.md` (*Why* and *What Changes*) for motivation and scope.

In the root `main` package (`devflow.go`), `registerDevFlow` currently wires a 12-node linear Hatchet workflow (`client.NewWorkflow("dev-flow")`) where node 6 is registered via `wf.NewTask("open-pr", ...)` between `plan-demo` and `apply-change` and delegates to `handleOpenPR` (`devflow.go:528-534`, `642-693`). Despite its generic name, `handleOpenPR` executes **before** code implementation:

1. It resumes the Linux Firecracker planning workspace (`state.WorkspaceJobID`) using `state.effectiveRootfsImage()` and runs `buildOpenPRPushCommand` (`devflow_agy.go:359-380`) under sandbox stage `"open-pr"` (cycle `1`) to carry the active `openspec/changes/<change-id>/` bundle (`proposal.md`, `design.md`, `specs/**`, `tasks.md`, and `demo-plan.md`) onto a fresh `origin/<BaseBranch>` checkout of `state.Branch` (`hatchery/<issue-id>`) and push `state.Branch` to `origin`.
2. It calls `provider.CreateDraftPR` (`internal/forge`) with `Draft: true` (producing a `WIP: <IssueID>: <Title>` PR on Forgejo or a native draft PR on GitHub) and records `state.PRNumber` and `state.PRURL`.
3. It calls `rt.moveLinear(ctx, state.IssueID, "In Progress", "", "")`, which updates the Linear issue state via `internal/linear.Client.MoveAndComment` (`internal/linear/client.go:436-448`) without posting a comment because `body` is empty, and appends `"open-pr:" + state.PRURL` and `"linear:In Progress"` to `state.Trace`.

Key architectural constraints shaping this design:

- **Hatchet checkpoint compatibility:** Hatchet persists task outputs and resolves `ctx.ParentOutput(parent, &state)` (`readParentState` in `devflow.go:559-569`) by registered DAG task name (`parent.GetName()`). Renaming `"open-pr"` to `"open-wip-pr"` in `dev-flow` is a DAG-breaking change for in-flight `dev-flow` runs and must roll out via Staging E2E verification followed by drain-gated Production promotion (`docs/staging-and-self-hosting.md`).
- **Workflow isolation:** `bug-flow` (`bugflow.go:44`, `handleBugOpenPR`) registers its own `"open-pr"` node *after* `fix-bug` within `(tenant_id, "bug-flow")` and must remain untouched.
- **Hybrid macOS workspace chaining (`code_runner: "macos"`):** Even for macOS/iOS projects, `open-wip-pr` runs on the Linux planning runner (`rt.sandbox`) and updates `state.WorkspaceJobID` (to `<run-id>-open-wip-pr-1`). Downstream macOS stages (`apply-change`, `code-review`, `ci-and-fix`) operate on `state.CodeWorkspaceJobID`, while post-merge `archive-change` on Linux resumes directly from `state.WorkspaceJobID` (`devflow.go:1134-1139`).
- **Quality & security gates:** All production Go functions must satisfy `.golangci.yml` (`funlen <= 100` lines / `60` statements, `gocognit <= 20`, `gocyclo <= 15`, `nestif <= 5`, `gosec`, `errorlint`, `revive`, `modernize`), compile cleanly under both `GOOS=linux` and `GOOS=darwin` (`make check`), never leak credentials into logs or CLI argv, and keep `.hatchery/` git-excluded.

## Goals / Non-Goals

**Goals:**

- Rename `dev-flow`'s pre-implementation PR node, handler, sandbox step stage, error prefixes, and `devFlowState.Trace` tag from `open-pr` to `open-wip-pr` using a single constant source of truth in `devflow.go`.
- Expose a lightweight package-internal DAG construction seam so unit tests in `devflow_test.go` deterministically assert the 12 registered `dev-flow` Hatchet task names in topological order without live Hatchet network calls.
- Post a concise, single-line Linear comment attributed to `"Hatchery"` containing the `WIP:` Draft Code PR number and URL during the `In Progress` transition in `handleOpenWIPPR`, guaranteeing single-emission semantics across downstream `apply-change` and OAuth `auth`-escalation retries.
- Align workflow diagrams and architecture/touchpoint prose in `docs/dev-flow.md`, `README.md`, `architecture.md`, and `AGENTS.md`, and define the exact post-merge Staging-to-Production promotion and rollback procedure.

**Non-Goals:**

- Modifying `bug-flow` (`bugflow.go`, `bugflow_test.go`, `docs/bug-flow.md`), `exploratory-flow`, or `compound-flow`.
- Changing `devFlowInput` or `devFlowState` struct fields/JSON tags, `buildOpenPRPushCommand` Git mechanics, `buildDraftPRBody` Markdown content, `internal/forge`, `internal/linear`, `prompts/*.tmpl`, systemd units, or `/etc/hatchery/projects*.json`.
- Converting `open-wip-pr` into a `NewDurableTask` or adding new human wait gates during `In Progress`.

## Decisions

### 1. Scoped `open-wip-pr` Hatchet Task Registration & Testable DAG Construction Seam

**Decision:**
Define `const devFlowOpenWIPPRNode = "open-wip-pr"` in `devflow.go` and extract a package-internal helper `buildDevFlow(client *hatchet.Client, rt devFlowRuntime) (hatchet.WorkflowBase, []*hatchet.Task)` called by `registerDevFlow(client, rt)`. Inside `buildDevFlow`, register node 6 as:

```go
openWIPPR := wf.NewTask(devFlowOpenWIPPRNode, func(ctx hatchet.Context, raw devFlowInput) (devFlowState, error) {
    return handleOpenWIPPR(ctx, raw, planDemo, rt)
}, sandboxTaskOpts(planDemo)...)
```

and pass `openWIPPR` as the sole parent of `applyChange` (`wf.NewDurableTask("apply-change", ..., sandboxTaskOpts(openWIPPR)...)`). `buildDevFlow` returns `wf` along with the ordered slice of all 12 `*hatchet.Task` handles (`intake` through `conclude`) so unit tests can inspect `task.GetName()` directly (using the same `*hatchet.Task.GetName()` method already relied upon by `readParentState` in `devflow.go:563`). Keep `open-wip-pr` as a standard `wf.NewTask` rather than `wf.NewDurableTask`.

**Rationale:**
- Keeping `wf.NewTask` preserves durable worker slot capacity (`hatchet.WithDurableSlots(64)` in `main.go:79`): `open-wip-pr` performs three bounded synchronous calls (one non-`agy` sandboxed `git push`, `CreateDraftPR`, and `MoveAndComment`) and never calls `WaitForEvent` or `runAgyStepWithAuthEscalation`.
- Returning `[]*hatchet.Task` from `buildDevFlow` lets `devflow_test.go` verify the exact registered Hatchet task names (`"open-wip-pr"` present after `"plan-demo"` and before `"apply-change"`, `"open-pr"` absent from `dev-flow`, while `bug-flow` remains `"open-pr"`) offline via `newTestHatchetClient(t)` without reflecting over private SDK fields.

**Alternatives Considered:**
- *Register both `open-pr` and `open-wip-pr` temporarily for dual-node backwards compatibility:* Rejected. In Hatchet's static parent-linked DAG, wiring both nodes would either duplicate Draft PR creation or require conditional skip branches in `apply-change`, whereas Hatchery's `hatchery-staging` tenant and drain-gated `deploy/promote-prod.sh` already solve DAG node renames cleanly with zero code debt.
- *Switch `open-wip-pr` to `wf.NewDurableTask`:* Rejected. Consumes a durable execution slot with no durable sleep/event wait benefit.

### 2. Handler, Sandbox Stage, Error Prefix, and Hybrid Workspace Alignment (`handleOpenWIPPR`)

**Decision:**
Rename `handleOpenPR` to `handleOpenWIPPR` in `devflow.go` and align all stage identifiers while preserving `buildOpenPRPushCommand` and `buildDraftPRBody` unchanged:

- **Sandbox step stage:** `rt.sandbox.RunStep(ctx, devFlowOpenWIPPRNode, 1, ...)` so Firecracker job IDs (`<workflow-run-id>-open-wip-pr-1`) and runner artifact directories (`/var/lib/hatchery-firecracker/jobs/<run-id>-open-wip-pr-1/`) match the Hatchet DAG task name 1:1.
- **Error prefixes:** Prefix every error returned directly by `handleOpenWIPPR` with `"open-wip-pr: "` (`"open-wip-pr: sandbox runner is not configured"`, `"open-wip-pr: forge provider is not configured"`, `"open-wip-pr: push branch %s: %w"`, `"open-wip-pr: init forge provider: %w"`, `"open-wip-pr: create draft PR: %w"`, and `"open-wip-pr: move issue to In Progress: %w"`). Upstream `readParentState` continues returning `"read <parent> output: %w"`.
- **Trace contract:** Record `"open-wip-pr:" + state.PRURL` followed by `"linear:In Progress"` in `state.Trace`. No `devFlowState` struct fields or JSON tags change.
- **Hybrid macOS workspace preservation:** `handleOpenWIPPR` continues running against `rt.withProjectImage(state.effectiveRootfsImage())` on the Linux runner and updating `state.WorkspaceJobID = pushRes.ID` (`<run-id>-open-wip-pr-1`), preserving both the Git remote branch push needed by `ensureCodeWorkspace` (`macos-checkout`) in `apply-change` and the Linux `ResumeFrom` workspace needed by `archive-checkout` in `archive-change`.

**Rationale:**
- Aligning the DAG node name, sandbox `stage`, error prefix, and `Trace` entry eliminates split terminology between the Hatchet UI, journald/task logs, and `/var/lib/hatchery-firecracker/jobs/`.
- Leaving `buildOpenPRPushCommand` (`devflow_agy.go`) and `buildDraftPRBody` (`devflow.go`) untouched keeps the diff strictly focused on `devflow.go` and `devflow_test.go` without churning unrelated shell-command builders.

**Alternatives Considered:**
- *Rename only the Hatchet DAG task string `"open-wip-pr"` while keeping `RunStep(..., "open-pr", 1, ...)` and `"open-pr:"` in `state.Trace`:* Rejected because `proposal.md` explicitly scopes renaming the sandbox step stage, log/error prefixes, and `open-wip-pr:<pr_url>` trace entry, and mismatched names would complicate log correlation.

### 3. Concise Linear `In Progress` Draft PR Comment, Persona Attribution, and Single-Emission Ordering

**Decision:**
Add a pure formatting helper `formatOpenWIPPRComment(state devFlowState) string` in `devflow.go` and pass its output to `rt.moveLinear` with the `"Hatchery"` persona after `provider.CreateDraftPR` succeeds:

```go
func formatOpenWIPPRComment(state devFlowState) string {
    if state.PRNumber > 0 {
        return fmt.Sprintf("WIP Draft PR #%d opened (follow implementation commits live): %s", state.PRNumber, state.PRURL)
    }
    return fmt.Sprintf("WIP Draft PR opened (follow implementation commits live): %s", state.PRURL)
}
```

`handleOpenWIPPR` invokes:

```go
if err := rt.moveLinear(ctx, state.IssueID, "In Progress", "Hatchery", formatOpenWIPPRComment(state)); err != nil {
    return state, fmt.Errorf("open-wip-pr: move issue to In Progress: %w", err)
}
```

**Rationale:**
- **Consistent touchpoint style & persona:** Matches `handlePRReview` (`devflow.go:1048-1049`), which posts `fmt.Sprintf("PR #%d ready for review: %s", state.PRNumber, state.PRURL)` with persona `"Hatchery"`. Keeping the comment to a single concise line avoids Linear timeline bloat and fits cleanly inside `moveLinear`'s 160-character Hatchet log preview (`devflow.go:127`).
- **Provider-agnostic wording & zero-number safety:** Both Forgejo (`WIP:` title prefix) and GitHub (`draft: true`) return `PullRequest{Number, HTMLURL}`; guarding `state.PRNumber > 0` avoids rendering `#0` if a minimal test stub sets only `HTMLURL`.
- **Fail-closed side-effect ordering:** `handleOpenWIPPR` executes (1) branch push → (2) `CreateDraftPR` → (3) `moveLinear("In Progress", "Hatchery", comment)` → (4) `state.Trace` append. If branch push or PR creation fails, Linear stays in `Planning` and no misleading PR comment is posted. If `rt.linear == nil` (local worker without Linear credentials), `moveLinear` logs `[linear] <IssueID> -> In Progress (...)` and returns `nil`.
- **Single-emission across downstream stages & retries:** Appending `"linear:In Progress"` to `state.Trace` satisfies the existing guard in `handleApplyChange` (`!slices.Contains(state.Trace, "linear:In Progress")` in `devflow_implement.go:26`), which stays silent (`persona=""`, `body=""`) when reached directly in isolated unit tests, while OAuth `auth` escalation recovery (`devflow_agy.go:767`) also restores `"In Progress"` silently. Thus, the WIP Draft PR comment is emitted once when the Draft PR is opened.
- **Webhook loop safety:** `internal/linear` authenticates as `actor=app` (`Hatchery` OAuth application). Even when `createAsUser: "Hatchery"` is set on `commentCreate`, `cmd/hatchery-linear` filters out self-authored application webhooks by actor ID and ignores non-command Linear comments, preventing any recursive webhook trigger.

**Alternatives Considered:**
- *Multi-line Markdown summary repeating `[Proposal]` and `[Design]` PR links on Linear `In Progress`:* Rejected. Those links were already posted on Linear during `Plan Review` and are embedded in `buildDraftPRBody(state)` on the Draft PR itself (`devflow.go:719-736`), as well as in `conclude`'s final Completion Report; repeating them on `In Progress` adds noise instead of a crisp live-tracking link.
- *Use a sub-role persona such as `"Hatchery Implementer"` instead of `"Hatchery"`:* Rejected. `open-wip-pr` is a pure orchestrator handoff node (zero LLM invocation), and both `proposal.md` and `handlePRReview` standardize on `"Hatchery"` for Code PR lifecycle notifications.
- *Swallow Linear `MoveAndComment` errors as best-effort warnings:* Rejected. Every other Linear transition in `devflow.go` (`handleIntake`, `handlePRReview`, `handleArchiveChange`, `handleConclude`) fails closed on Linear API errors so Hatchet retries or surfaces broken OAuth/state configuration immediately rather than silently desynchronizing Linear from Forgejo.

### 4. Go Complexity Budget, Cross-OS Build Compliance, Security, and Demo/Test Verification

**Decision:**
Keep all production edits in `devflow.go` decomposed into three small functions (`buildDevFlow` + thin `registerDevFlow` wrapper, `handleOpenWIPPR`, and `formatOpenWIPPRComment`), and update unit tests in `devflow_test.go` without adding dependencies or platform-specific imports.

- **`.golangci.yml` compliance:**
  - `buildDevFlow`: ~55 lines / ~17 statements, `gocyclo = 1`, `gocognit = 0`, `nestif = 0` (`registerDevFlow` wrapper: 4 lines / 2 statements).
  - `handleOpenWIPPR`: ~52 lines / ~28 statements, `gocyclo = 7`, `gocognit = 7`, `nestif = 1`.
  - `formatOpenWIPPRComment`: ~7 lines / ~4 statements, `gocyclo = 2`, `gocognit = 1`, `nestif = 1`.
  - All metrics stay well below `.golangci.yml` ceilings (`funlen <= 100/60`, `gocognit <= 20`, `gocyclo <= 15`, `nestif <= 5`).
- **Cross-OS (`linux` + `darwin`) & security invariants:**
  - `devflow.go` and `devflow_test.go` use only portable standard-library and pure-Go internal packages, passing `GOOS=linux` and `GOOS=darwin` lint, vet, build, and `test-compile` targets in `make check`.
  - `formatOpenWIPPRComment` interpolates only `state.PRNumber` (`int`) and `state.PRURL` (sanitized HTML URL returned by Forgejo/GitHub API), never git remote credentials or tokens. Unit tests use synthetic low-entropy URLs (`https://forgejo.local/...`) and `newTestHatchetClient(t)` (`alg:none`, `.sig`) to satisfy `gitleaks`.
- **Unit test & clean-replay demo coverage:**
  - Add a dedicated unit test in `devflow_test.go` verifying `buildDevFlow` registers the exact 12-node `dev-flow` sequence with `"open-wip-pr"` at node 6 (and `"open-pr"` absent), `handleOpenWIPPR` posts the `"Hatchery"` comment with the Draft PR URL on `In Progress`, records `"open-wip-pr:<pr_url>"` in `state.Trace`, and fails closed with `"open-wip-pr: "` error prefixes across all error branches (nil sandbox, nil forge, parent output error, push failure, forge init failure, `CreateDraftPR` failure, and `MoveAndComment` failure).
  - Update existing DAG tests in `devflow_test.go` (`TestDevFlowFirstHalfWiredEndToEnd`, `TestDevFlowConcludeWiredAndErrors`, `TestDevFlowHybridMacOSAndLocalCI` including `linux-open-wip-pr-1` `ResumeFrom` into `archive-checkout`, and `TestDevFlow_ProjectRootfsImagePropagationAndRefresh`).
  - Downstream `.hatchery/demo/run.sh` (during `apply-change`) can hermetically run targeted `go test -v -run ...` against these DAG/comment tests and capture visual terminal proof with `termshot` into `.hatchery/demo/assets/`, leaving `git status --porcelain` completely clean outside `.hatchery/`.

### 5. Living Documentation Alignment

**Decision:**
Update only the four living documentation files scoped in `proposal.md`, keeping `bug-flow` references to `open-pr` untouched and holding `AGENTS.md` to ~0 net added lines:

- `docs/dev-flow.md`: Update the Mermaid `flowchart LR` node `B4 --> C["open-wip-pr"]` (`C --> D["apply-change"]`) and the planning/handoff prose describing `open-wip-pr` pushing `openspec/`, opening the `WIP:` Draft Code PR, and commenting the Draft PR URL on Linear `In Progress` (leaving historical `SAC-299` roadmap notes contextually accurate).
- `README.md`: Update the `dev-flow` row in `## Workflows` (`... → plan-demo → open-wip-pr → apply-change → ...`).
- `architecture.md`: Update the `dev-flow` row in `## Workflow entry points` (`... → plan-demo → open-wip-pr → apply-change → ...`) and add the **In Progress** WIP Draft PR link to the Linear comment touchpoints sentence under `### Cross-platform bot attribution` (`architecture.md:115`).
- `AGENTS.md`: Update `open-pr` → `open-wip-pr` in the hybrid macOS/iOS bullet (`AGENTS.md:11`) and include `open-wip-pr` (opening the `WIP:` Draft Code PR + Linear `In Progress` link) in the `dev-flow` stage sequence under `## Run the workflow` (`AGENTS.md:24`).

## Risks / Trade-offs

- **[In-flight Production `dev-flow` checkpoint incompatibility]** → Hatchet binds durable checkpoints and `ctx.ParentOutput` lookups to `"open-pr"` vs. `"open-wip-pr"`. Mitigated by never auto-deploying on merge, validating first on the isolated `hatchery-staging` tenant (`deploy/deploy-staging.sh` + live E2E on `hatchery-test`), and promoting via `deploy/promote-prod.sh --wait` (without `--force`) only when Production reports `0` active Hatchet runs and `0` active Firecracker microVMs.
- **[Partial completion on transient Linear API failure after `CreateDraftPR`]** → If `CreateDraftPR` succeeds on Forgejo/GitHub and `MoveAndComment` fails transiently, failing `handleOpenWIPPR` causes Hatchet task retry (if retries are configured) or task failure where the branch/Draft PR already exists. Mitigated by running `MoveAndComment` only after PR creation succeeds and keeping `open-wip-pr` fast and deterministic; operators or retries see an explicit `"open-wip-pr: move issue to In Progress: ..."` error rather than silent Linear/Forgejo drift.
- **[Extra Linear timeline comment per `dev-flow` feature ticket]** → Previously `In Progress` was silent; adding one comment increases Linear notifications by 1 per `dev-flow` run. Accepted intentionally per `SAC-399` so humans have an immediate click-through to live implementation commits before `pr-review`, while keeping the body single-line and preventing re-emission during `apply-change` or OAuth `auth` retries.
- **[Accidental breakage of hybrid macOS `archive-change` workspace chaining in tests]** → `TestDevFlowHybridMacOSAndLocalCI` asserts `archive-checkout` resumes from the Linux job ID produced by node 6 (`linux-open-pr-1` → `linux-open-wip-pr-1`). Mitigated by updating the stage expectation and `ResumeFrom` assertion together in `devflow_test.go` and running `make check` before pushing.

## Migration Plan

Because this change renames a Hatchet DAG task node in `dev-flow` (`open-pr` → `open-wip-pr`), post-merge deployment on `homedesktop` MUST follow the two-stage Staging → Drain-Gated Production promotion flow (`docs/staging-and-self-hosting.md`):

1. **Self-Hosted PR Build & Merge (Production as Compiler):**
   - Production `hatchery.service` builds, verifies (`make check` inside `deploy/ci.Dockerfile`, Forgejo CI, SonarQube Quality Gate), and delivers the `SAC-399` PR on `sachin/hatchery`.
   - Merge the approved PR into `main` on Forgejo (`main` merge does not touch `/opt/hatchery/`).
2. **Deploy Candidate to Staging (`hatchery-staging.service`):**
   - On `homedesktop`, run `deploy/deploy-staging.sh --ref origin/main` to compile `hatchery` and `hatchery-linear` into `/opt/hatchery-staging/`, sync `prompts/` and `evals/`, stamp `/opt/hatchery-staging/VERSION`, and restart `hatchery-staging.service`.
   - Only `(staging_tenant_id, "dev-flow")` registers `open-wip-pr`; active Production runs (such as `polestr`) continue undisturbed on `(prod_tenant_id, "dev-flow")`.
3. **Staging Live E2E Verification (`hatchery-test`):**
   - Trigger a `dev-flow` run on Linear project `hatchery-test` (routed to the Staging Hatchet tenant via `env: "staging"` and isolated by `/etc/hatchery/projects-staging.json`).
   - Verify on the Staging Hatchet dashboard that `plan-demo` transitions to `open-wip-pr` → `apply-change`, that `open-wip-pr` opens the `WIP:` Draft Code PR on `sachin/hatchery-test`, that Linear transitions the issue to `In Progress` with the `Hatchery` comment linking the Draft PR URL, and that the run finishes `Done`.
4. **Drain-Gated Atomic Promotion to Production:**
   - On `homedesktop`, run `deploy/promote-prod.sh --wait` (do **not** use `--force` for a DAG node rename).
   - `promote-prod.sh` waits until the Production Hatchet tenant reports `0` `RUNNING`/`QUEUED` runs and `/run/hatchery-runner.sock` reports `0` active Firecracker microVMs, snapshots `/opt/hatchery/` to `/opt/hatchery-prev/`, atomically swaps the exact Staging-verified binaries, `prompts/`, `evals/`, and `VERSION` into `/opt/hatchery/`, restarts `hatchery.service` and `hatchery-linear.service`, and verifies `GET http://127.0.0.1:8100/healthz` returns HTTP `200` (`status=ok`).
5. **Rollback Strategy:**
   - If post-promotion health checks fail or an unexpected regression is observed, ensure no Production run depends on `open-wip-pr` (or recover immediately if service startup failed) and execute `deploy/rollback-prod.sh` on `homedesktop` to atomically restore `/opt/hatchery-prev/` → `/opt/hatchery/`, restart `hatchery.service` and `hatchery-linear.service`, and verify `/healthz`.
