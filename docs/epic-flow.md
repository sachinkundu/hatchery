# Native Epic & Multi-Task Feature Orchestration (`epic-launch` + `epic-reconcile` / `SAC-470`)

> **Tracking Ticket:** [SAC-470](https://linear.app/sachinkundu/issue/SAC-470/epic-native-epic-and-multi-task-feature-orchestration-epic-launch-epic) (`hatchery` · `P-SAC-14`)

Hatchery's Epic orchestration brings `/launch-epic`-style parallel DAG execution natively into the Linear + Hatchet software factory. Marking an **Epic** (or any parent **Feature** container with child tasks) as **`In Progress`** (or `Ready` / `Todo`) runs a single read-only planning pass (`RoleEpicPlanner`) to infer missing logical and file-collision dependencies, materializes those `blocks` relations and Cross-Slice Scope Boundaries directly into Linear, fans out all unblocked leaves simultaneously through standard `dev-flow`, verifies Epic-included `Bug` tickets post-feature via `Testing` + `exploratory-flow`, and advances downstream waves via a stateless `<1s` pure-Go `epic-reconcile` task—keeping **zero long-lived umbrella runs** active in Hatchet.

---

## 1. Architectural Decisions & Safety Invariants

1. **Zero Long-Lived Umbrella Supervisors (Preserving `promote-prod.sh` Drain Gating):**
   - [`deploy/promote-prod.sh`](../deploy/promote-prod.sh) refuses to swap Production binaries while any Production Hatchet workflow run is `RUNNING` or `QUEUED`.
   - Instead of parking an umbrella `epic-flow` durable task in Hatchet for days while humans review child PRs, **`epic-launch` runs once (~30–60s), writes the DAG back to Linear, fans out Wave-1 leaves via `client.RunNoWait`, and exits**.
   - Linear's native `parent`/`children` tree and `blocks`/`blockedBy` relations serve as the durable, inspectable, human-editable DAG store. Subsequent wave unblocking runs via the short-lived, pure-Go **`epic-reconcile`** workflow (`<1s`, zero VMs).
2. **Unified Container vs. Leaf Routing & Safe Epic Authoring:**
   - **Container (`ChildCount > 0`, `Epic` label, or `[Epic]` title prefix):** Supports 1-level (`Epic → Tasks`), 2-level (`Epic → Features → Tasks`), and partial-subtree (`Feature → Tasks`) launches. Containers **never** enter `dev-flow` or `bug-flow`.
   - **Container Trigger States:** Moving a Container to **`In Progress`**, `Ready`, or `Todo` (by a human; self-authored `actor=app` events are ignored) routes to `ActionTriggerEpicLaunch`. Keeping `In Progress` as a Container-only trigger preserves dragging a *leaf* from `Plan Review → In Progress` as plan approval in [`internal/linear/webhook.go`](../internal/linear/webhook.go).
   - **Safe Epic Authoring Guard:** `action == "create"` webhooks on child issues whose parent/ancestor Container is not `In Progress` are ignored (`ActionIgnore`), so creating sub-issues that default to `Todo` in Linear never triggers `dev-flow` before the Epic is launched.
   - **Live Pause / Cancel Switch:** `epic-reconcile` dispatches new downstream work **only** while the governing Container is in **`In Progress`**. Moving the Epic to `Backlog`, `Paused`, or `Canceled` halts downstream wave launches immediately.
3. **Always-On `RoleEpicPlanner` with Credential Isolation & Inherited Cross-Slice Context:**
   - On initial Container launch, `epic-launch` always runs one read-only `RoleEpicPlanner` pass (`prompts/epic_planner.tmpl`) against `origin/<BaseBranch>` and the materialized subtree in a Linux Firecracker microVM (even for `code_runner: "macos"` repositories, matching `feedback-flow`), with **zero Git push tokens and zero Linear credentials inside the VM**.
   - `RoleEpicPlanner` preserves all human-authored Linear `blocked_by` edges as hard constraints, adds missing logical and destructive file-collision `blocks` edges (validated acyclic in pure Go), classifies `manual_ops` (`[Ops]`/`Manual`) tickets, and emits concise **Cross-Slice Scope Boundaries** per leaf.
   - `epic-launch` posts the `<!-- hatchery:epic-plan:<EPIC-ID> -->` Execution Plan comment on the Epic **before** calling `RunNoWait` on Wave-1 leaves. Because [`linear_context.go`](../linear_context.go) and [`internal/linear/context.go`](../internal/linear/context.go) already bundle parent/Epic comments into `.hatchery/linear/<EPIC-ID>.md` during `intake`, every parallel child `dev-flow` automatically inherits the Epic Execution Plan and sibling scope boundaries with zero `devFlowState` schema changes.
4. **Post-Feature `Bug` Verification via `Testing` + `exploratory-flow` (`SkipExplore: true`):**
   - Unless an Epic `Bug` child explicitly `blocks` a feature slice (or the Epic contains *only* Bugs), `RoleEpicPlanner` places Epic `Bug` children downstream of the Epic's relevant feature slices.
   - Once those feature blockers reach `Done`, `epic-reconcile` transitions the unblocked `Bug` children to **`Testing`** and triggers `exploratory-flow` with `{Projects: [project], SkipExplore: true}`:
     - **Already fixed by the Epic's feature work:** `verify-testing` ([`exploratory.go`](../exploratory.go)) marks the bug `verified`, moves it directly to **`Done`**, and triggers `epic-reconcile`—wasting zero `bug-flow` PRs.
     - **Still reproduces on `BaseBranch`:** `verify-testing` reopens the bug to `Todo` and automatically triggers **`bug-flow`**; when `bug-flow` merges its fix back to `Testing`, `handleBugConclude` triggers a follow-up `SkipExplore: true` verification pass to close the bug and Epic to `Done` without waiting for the `02:00` cron.
5. **Static 3-Slot Firecracker Pool (`prod <= 3`, `staging <= 1`) + Per-Tenant Hatchet Rate Limits (Zero Custom Scheduler):**
   - Replaces fixed 1-VM concurrency on `homedesktop` (`16` cores, `30 GiB` RAM / `~14 GiB` `MemAvailable`, `68 GiB` free NVMe) with a **static 3-slot isolated `/30` TAP pool (`hatchery-tap0..2`)** under outer systemd cgroup bounds (`CPUQuota=600%`, `MemoryMax=14G`, `TasksMax=768`), keeping zero `CAP_NET_ADMIN` on `hatchery-runner` and strict VM-to-host and VM-to-VM isolation.
   - **Tenant slot policy:** `prod` (`hatchery.service`) may lease up to all **`3`** slots; `staging` (`hatchery-staging.service`) is capped at **`1`** slot so Production always retains at least `2` slots while Staging E2E never starves. When full, `hatchery-runner` returns the existing `409 Conflict ("sandbox runner is busy")` queued by [`sandbox.go`](../sandbox.go).
   - **Per-Tenant Hatchet `Resources → Rate Limits`:** On startup, each worker calls `client.RateLimits().Upsert(...)` to provision tenant-scoped upstream burst limits (`hatchery:llm:ultra`, `hatchery:llm:melious`, `hatchery:api:linear`, `hatchery:api:forge`; ~75% `prod` / ~25% `staging`), protecting parallel Epic fan-outs from `429` bursts and isolating Production quota from Staging tests.
6. **Concurrent Sibling Git/OpenSpec Isolation & Automatic Post-Approval Conflict Merge:**
   - Branch syncs in [`devflow_agy.go`](../devflow_agy.go) carry **only** `openspec/changes/<change-id>/` (plus `openspec/config.yaml` only if missing on `origin/<BaseBranch>`), never overwriting `openspec/specs/**` landed by sibling runs.
   - `dev-flow`'s `archive-change` node runs under per-repo Hatchet concurrency (`MaxRuns: 1` on `input.repo`) so back-to-back PR approvals never race on `git push origin <BaseBranch>`.
   - If `provider.MergePR` hits a merge conflict after a sibling PR lands, `dev-flow` automatically integrates `origin/<BaseBranch>` into the approved PR branch (using a bounded agent conflict-resolution pass incorporating both slices when Git reports conflict markers), re-verifies `demo-run` + `ensureCIGreen`, pushes, and completes `MergePR` without re-pausing for human review.

---

## 2. End-to-End Architecture & Workflows

```mermaid
flowchart TD
    Human["Human moves Container (Epic / multi-task Feature)\nto In Progress (or Ready / Todo)"] --> Bridge["hatchery-linear (:8100)\nHydrate Parent + ChildCount + BlockedBy\nClassify -> ActionTriggerEpicLaunch"]
    Bridge -->|"RunNoWait epic-launch\n(Prod or Staging Tenant)"| PlanNode

    subgraph EL["Hatchet Workflow: epic-launch (MaxRuns: 1 per issue_id, exits in ~30-60s)"]
        PlanNode["1. plan-epic-dag\n(Host Go: GetEpicSubtree -> Firecracker clone BaseBranch\n-> Zero-token RoleEpicPlanner -> Pure-Go acyclic DAG merge)"]
        SyncNode["2. sync-and-dispatch\n(Host Go: Move Epic In Progress -> CreateIssueRelation blocks\n-> Post Execution Plan & Scope comment -> Move ready leaves\n-> Parallel RunNoWait dev-flow / bug-flow)"]
        PlanNode --> SyncNode
    end

    SyncNode -->|"Parallel RunNoWait"| DF1["dev-flow (Leaf A)"]
    SyncNode -->|"Parallel RunNoWait"| DF2["dev-flow (Leaf B)"]

    DF1 -->|"3-Slot Firecracker Pool + Auto-Rebase\n+ Serialized archive-change -> conclude (Done)"| ER
    DF2 -->|"conclude (Done)"| ER
    HumanDone["Human moves [Ops] / Blocker to Done"] -->|"Webhook ActionTriggerEpicReconcile"| ER

    subgraph REC["Hatchet Workflow: epic-reconcile (Zero-VM Pure Go, <1s, MaxRuns: 1 per epic_id)"]
        ER{"Epic still In Progress?"}
        ER -->|"No (Paused / Backlog / Canceled)"| Halt["No-op (halt new dispatches)"]
        ER -->|"Unblocked Feature/Task leaves"| NextWave["Move leaf to Planning + RunNoWait dev-flow"]
        ER -->|"Unblocked Epic Bug leaves"| ToTesting["Move Bugs to Testing +\nRunNoWait exploratory-flow (SkipExplore: true)"]
        ER -->|"Unblocked manual_ops leaves"| ToHuman["Move to Needs Human + comment"]
        ER -->|"All Feature / Epic children Done"| Rollup["Move Feature / Epic to Done +\nPost Epic Completion Rollup"]
    end

    ToTesting -->|"Verified fixed on main"| BugDone["Move Bug to Done"] --> ER
    ToTesting -->|"Still reproduces"| AutoBug["Auto-trigger bug-flow -> Testing\n-> Re-verify (SkipExplore: true) -> Done"] --> ER
```

---

## 3. Cross-Package Go Interfaces & Contracts

### 3.1 Static 3-Slot Firecracker Runner & Parameterized TAP Pool (`SAC-471`)

#### `internal/microvm/protocol.go`

```go
const (
	TenantEnvProd    = "prod"
	TenantEnvStaging = "staging"
)

// GuestNetConfig overrides default guest eth0 addressing when leasing TAP slot 1..N.
type GuestNetConfig struct {
	CIDR    string `json:"cidr"`    // e.g. "10.200.0.6/30"
	Gateway string `json:"gateway"` // e.g. "10.200.0.5"
}

// Added to Request:
//   TenantEnv string `json:"tenant_env,omitempty"` // "" or "prod" (default) | "staging"
// Added to GuestInput:
//   GuestNet *GuestNetConfig `json:"guest_net,omitempty"`
```

#### `deploy/hatchery-net.sh` & `cmd/hatchery-runner` Slot Table

| Slot | TAP Device | Host CIDR / Gateway | Guest CIDR | Guest MAC | Allowed Tenants |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `0` | `hatchery-tap0` | `10.200.0.1/30` | `10.200.0.2/30` | `02:fc:00:00:00:01` | `prod`, `staging` |
| `1` | `hatchery-tap1` | `10.200.0.5/30` | `10.200.0.6/30` | `02:fc:00:00:00:02` | `prod`, `staging` |
| `2` | `hatchery-tap2` | `10.200.0.9/30` | `10.200.0.10/30` | `02:fc:00:00:00:03` | `prod`, `staging` |

- **Lease Policy in `jobServer.start()`:**
  - Total active VMs `<= 3`.
  - If `effectiveTenantEnv(req.TenantEnv) == "staging"` and `activeStagingCount >= 1`, return `errBusy` (`409 Conflict`, `"sandbox runner is busy"`).
  - `prod` may lease up to all `3` free slots (`prod <= 3`, guaranteeing `>= 2` slots for `prod` even when `staging` is active).
  - Disk check: `freeBytes >= (4 << 30) + uint64(len(s.active)+1)*microvm.WorkspaceBytes` (minimum `12 GiB` when 0 active, `20 GiB` for 2nd VM, `28 GiB` for 3rd VM).
  - `prepareJail` renders per-slot `vm.json` (`host_dev_name`, `guest_mac`) and populates `GuestInput.GuestNet` (`CIDR`, `Gateway`), plus `/etc/resolv.conf` (`nameserver <Gateway>`) or DNAT `udp/tcp 53` on each TAP to `127.0.0.53:53` alongside scoped Forgejo `:8098` DNAT to `127.0.0.1:8098`.
  - `runnerStatusResponse` keeps `Busy bool` (`len(active) >= capacity`) and `ActiveJobID`/`ActiveImage` (populated from lowest-index active slot for backward compatibility with `promote-prod.sh`, where `promote-prod.sh` checks `busy` / `prod_active_count`), while adding `Capacity int`, `ActiveCount int`, `ProdActiveCount int`, `StagingActiveCount int`, and `ActiveJobs []activeJobSummary`.

---

### 3.2 `internal/linear` & `cmd/hatchery-linear` — Subtree Graph & Webhook Classification (`SAC-472`, `SAC-474`)

```go
package linear

const (
	ActionTriggerEpicLaunch    ActionKind = "trigger_epic_launch"
	ActionTriggerEpicReconcile ActionKind = "trigger_epic_reconcile"
	ActionHoldBlockedLeaf      ActionKind = "hold_blocked_leaf"
)

type EpicSubtreeNode struct {
	Issue      Issue          `json:"issue"`
	ParentID   string         `json:"parent_id,omitempty"`
	ChildIDs   []string       `json:"child_ids,omitempty"`
	ChildCount int            `json:"child_count"`
	Blocks     []RelatedIssue `json:"blocks,omitempty"`
	BlockedBy  []RelatedIssue `json:"blocked_by,omitempty"`
}

type EpicSubtree struct {
	Root  EpicSubtreeNode            `json:"root"`
	Nodes map[string]EpicSubtreeNode `json:"nodes"` // keyed by uppercase Identifier (e.g. "SAC-501")
	Order []string                   `json:"order"` // deterministic identifier order
}

type EpicReconcilePayload struct {
	EpicID  string `json:"epic_id"`
	Trigger string `json:"trigger,omitempty"` // e.g. "conclude:SAC-501" or "webhook:SAC-504"
	Project string `json:"project,omitempty"`
	Repo    string `json:"repo,omitempty"`
}

type BlockedLeafHoldPayload struct {
	IssueID    string   `json:"issue_id"`
	BlockerIDs []string `json:"blocker_ids"`
}
```

- **`IsContainer` Rule:** `ChildCount > 0 || HasLabel("epic") || HasEpicTitlePrefix(Title)` (`"[epic]"` case-insensitive).
- **Webhook Routing Table (`ClassifyIssueEventWithContext`):**
  1. `IsSelfAuthored` or `!matchesScope` → `ActionIgnore`.
  2. `IsContainer(issue)` entering `In Progress`, `Ready`, or `Todo` (or container `TriggerStates`) → `ActionTriggerEpicLaunch` (carrying `TriggerPayload` for the project).
  3. `event.Action == "create"` when `issue.Parent != nil` and `!strings.EqualFold(issue.Parent.State.Name, "In Progress")` → `ActionIgnore` (`"child created under unstarted parent container"`).
  4. Non-container issue updated to `State.Type == "completed"` (`Done`) or `"canceled"` when `issue.Parent != nil` or `len(issue.Blocks) > 0` → `ActionTriggerEpicReconcile`.
  5. Non-container leaf entering `TriggerStates` (`Ready`, `Todo`):
     - First preserving `classifyPlanGateTransition` when `prevStateName == "Plan Review"`.
     - If any `BlockedBy` relation has `State.Type != "completed"` and `State.Type != "canceled"` → `ActionHoldBlockedLeaf`.
     - Otherwise → `ActionTriggerBugFlow` (if `Bug` label) or `ActionTriggerFlow`.

---

### 3.3 `internal/epic`, `internal/models` & `prompts/epic_planner.tmpl` (`SAC-473`)

- **Model Role:** `models.RoleEpicPlanner = "epic_planner"` (added to `models.AllRoles()` and `deploy/models.example.json`, defaulting to the primary high-reasoning planner model `ultra/gemini-4-carbon-high`).
- **Planner JSON Verdict Schema (`prompts.EpicPlanSchema`):**

```json
{
  "summary": "Concise architectural summary of wave structure and dependency rationale.",
  "edges": [
    {
      "from": "SAC-501",
      "to": "SAC-503",
      "kind": "logical | file_collision | bug_after_feature",
      "reason": "SAC-503 imports TokenStore introduced in SAC-501."
    }
  ],
  "leaves": [
    {
      "issue_id": "SAC-501",
      "mode": "dev_flow | bug_verify_after_features | bug_flow | manual_ops | skip_done",
      "scope_boundary": "Owns internal/token/**; do not edit cmd/server/routes.go."
    }
  ]
}
```

- **Pure-Go Merge & Validation Rules (`internal/epic`):**
  1. Existing Linear `blocked_by` edges within the subtree are **immutable hard constraints** (never removed by `RoleEpicPlanner`).
  2. Planner-proposed edges are filtered to valid distinct leaf/feature identifiers inside `EpicSubtree`; if adding an inferred edge would create a cycle, `internal/epic` rejects/drops the cyclic inferred edge (or fails closed if human Linear relations themselves contain a cycle, posting a `Needs Human` cycle report on the Epic).
  3. If an Epic contains both Feature/Task leaves and `Bug`-labeled leaves, any `Bug` leaf that does **not** block a Feature/Task leaf defaults to `bug_verify_after_features` (automatically gated on its planner-linked feature blockers, or all feature leaves in the Epic if none were specified). Pure bug-only Epics (0 Feature/Task leaves) run `bug_flow` directly on unblocked bugs.
  4. **Dispatch Eligibility (`ComputeReconcilePlan`):**
     - Only leaves in `Backlog`, `Triage`, `Todo`, or `Ready` (never leaves already in `Planning`, `Plan Review`, `In Progress`, `CI & Fixing`, `PR Review`, `Concluding`, `Testing`, `Needs Human`, `Done`, or `Canceled`) are eligible for new dispatch.
     - A leaf is **unblocked** iff every `BlockedBy` issue (both inside and outside the Epic subtree!) has `State.Type == "completed"` (`Done`).

---

### 3.4 Concurrent `dev-flow` Git/OpenSpec Isolation & Auto-Rebase Merge (`SAC-475`)

1. **Scoped OpenSpec Carry-Over (`devflow_agy.go`):**
   - `buildSyncOpenSpecBranchCommand(baseBranch, nextBranch, changeID)` and `buildOpenPRPushCommand(baseBranch, branch, issueID, title, changeID)` copy **only** `openspec/changes/<changeID>` (and `openspec/config.yaml` into a separate temp file restored strictly with `if [ ! -f openspec/config.yaml ]`) across `git checkout -B <branch> origin/<baseBranch>`.
2. **Per-Repo `archive-change` Concurrency (`devflow.go`):**
   - `archive-change` task adds `hatchet.WithConcurrency(&hatchet.Concurrency{Expression: bugFlowRepoConcurrencyExpr, MaxRuns: &one, LimitStrategy: &roundRobin})`.
3. **Post-Approval Sibling Conflict Auto-Rebase (`devflow.go`, `devflow_plan.go`, `devflow_pr.go`):**
   - Wrap post-approval `provider.MergePR` in `mergeApprovedPRWithAutoRebase` (bounded to `maxMergeConflictRetries = 2`):
     1. Attempt `provider.MergePR(ctx, repo, prNumber)`. If it succeeds, return immediately.
     2. If `MergePR` fails with a conflict / non-mergeable error:
        - Run a sandbox step fetching `origin/<BaseBranch>` and attempting `git merge --no-edit origin/<BaseBranch>` (preserving branch history on the open PR without force-pushing!).
        - If `git merge` exits non-zero with unmerged paths (`git diff --name-only --diff-filter=U`), invoke a focused `Implementer` conflict-resolution step instructing the agent to integrate **both** `origin/<BaseBranch>` and the slice's changes, stage resolved files, commit, and verify locally.
        - For Code PRs, re-run clean-slate `demo-run` + `ensureCIGreen` (and re-publish demo attachments if updated); for `[Proposal]`/`[Design]` artifact PRs, push the restricted artifact paths.
        - Retry `provider.MergePR`. Escalate to Linear `Needs Human` only if still unmergeable after bounded retries.

---

### 3.5 `epic-launch`, `epic-reconcile` & Per-Tenant Hatchet Rate Limits (`SAC-476`)

- **Workflow Names:**
  - `"epic-launch"` (`MaxRuns: 1` per `input.issue_id`): 2-node Hatchet workflow (`plan-epic-dag` → `sync-and-dispatch`).
  - `"epic-reconcile"` (`MaxRuns: 1` per `input.epic_id`): 1-node pure-Go Hatchet workflow (`reconcile`).
- **Pre-Dispatch State Transition (Zero Double-Launch Guarantee):**
  - Inside `sync-and-dispatch` and `epic-reconcile` (both serialized per Epic ID), before calling `client.RunNoWait`, Hatchery first updates each ready leaf's Linear state:
    - `DispatchDevFlow` → move leaf to `Planning`, then `RunNoWait("dev-flow", leafTriggerPayload)`.
    - `DispatchBugFlow` → move leaf to `In Progress`, then `RunNoWait("bug-flow", leafTriggerPayload)`.
    - `VerifyBugInTesting` → move Epic `Bug` leaf(s) to `Testing`, then `RunNoWait("exploratory-flow", exploratoryFlowInput{Projects: []string{projectName}, SkipExplore: true})`.
    - `EscalateManualOps` → move `[Ops]`/`Manual` leaf to `Needs Human` with an actionable checklist comment.
- **Lifecycle Hooks:**
  - `dev-flow` `handleConclude`: after moving the leaf to `Done`, if `ResolveEpicRoot` (or `IssueContext.Epic`/`Parent` / outbound `blocks`) finds a governing Container, fire `RunNoWait("epic-reconcile", ...)` best-effort (logging any error without failing the already-completed leaf!).
  - `exploratory-flow` `applySingleVerifyVerdict` (`status == "verified"` → `Done`): fire `RunNoWait("epic-reconcile", ...)` when the verified bug has a parent Container or outbound `blocks`.
  - `bug-flow` `handleBugConclude` (`-> Testing`): when the bug belongs to an active `In Progress` Container, fire `RunNoWait("exploratory-flow", {Projects: [project], SkipExplore: true})` best-effort so verification runs immediately instead of waiting for the daily `02:00` cron.
- **Per-Tenant Hatchet Rate Limits (`ratelimit.go` + `main.go`):**
  - Best-effort `upsertTenantRateLimits(client, workerEnv)` on worker startup:
    - `prod` (`HATCHERY_ENV=prod`): `hatchery:llm:ultra` (`20/MINUTE`), `hatchery:llm:melious` (`30/MINUTE`), `hatchery:api:linear` (`60/MINUTE`), `hatchery:api:forge` (`60/MINUTE`); worker `WithSlots(32)`, `WithDurableSlots(64)`.
    - `staging` (`HATCHERY_ENV=staging`): `hatchery:llm:ultra` (`6/MINUTE`), `hatchery:llm:melious` (`10/MINUTE`), `hatchery:api:linear` (`20/MINUTE`), `hatchery:api:forge` (`20/MINUTE`); worker `WithSlots(16)`, `WithDurableSlots(24)`.

---

## 4. Rollout & Staging Multi-Slice Epic E2E Verification (`SAC-477`)

1. **Idle Host Network & Runner Upgrade (`homedesktop`):**
   - Verify `/run/hatchery-runner.sock` `GET /status` reports 0 active VMs.
   - Deploy `hatchery-net.sh` (`hatchery-tap0..2`), `hatchery-runner.service`, rebuilt guest `rootfs.ext4`, and `hatchery-runner`; confirm `ip addr show hatchery-tap{0,1,2}`, VM-to-VM/host isolation rules, and `GET /status` (`capacity: 3`).
   - Add `"epic_planner"` role entry to `/var/lib/hatchery-config/models.json`.
2. **Staging E2E Canary (`hatchery-test`):**
   - Deploy `main` to Staging via `hatchery-cd`.
   - Confirm per-tenant rate limits appear under **Resources → Rate Limits** in the Staging Hatchet tenant.
   - Create a 4-child Epic in `hatchery-test` (2 parallel Wave-1 features touching an adjacent file, 1 Wave-2 feature depending on Wave 1, and 1 Epic-included `Bug`); move the Epic to `In Progress` and verify end-to-end DAG materialization, parallel `dev-flow` dispatch, post-approval auto-rebase merge + serialized `archive-change`, Wave-2 auto-unblocking, post-feature `Bug` `Testing` verification via `exploratory-flow`, and parent Epic auto-close to `Done`.
3. **Drain-Gated Production Promotion:**
   - Run `sudo /opt/hatchery/src/deploy/promote-prod.sh` once Production has 0 active Hatchet runs and 0 active VMs, verify `/healthz` and Production Rate Limits, and sync living repository docs (`AGENTS.md`, `README.md`, `architecture.md`).
