# Hatchery `bug-flow` & `exploratory-flow`

Hatchery separates feature delivery (`dev-flow`) from autonomous defect discovery, TDD fixing, and adversarial verification using two complementary Hatchet workflows (`bugflow.go` and `exploratory.go`):

- **`bug-flow`**: An 8-node linear workflow (`intake` → `reproduce` → `fix-bug` → `open-pr` → `code-review` → `ci-and-fix` → `merge-pr` → `conclude`) tailored for `Bug`-labeled Linear issues. It skips OpenSpec `proposal.md` / `design.md` / `tasks.md` planning ceremony, enforces a TDD red-to-green loop (`bug_reproducer.tmpl` → `bug_fixer.tmpl`), runs multi-agent PR review (`bug_reviewer.tmpl`), auto-merges green approved PRs (`auto_merge: true`), and concludes to **`Testing`** rather than **`Done`**.
- **`exploratory-flow`**: A 2-node scheduled/manual workflow (`verify-testing` → `explore-and-file`, cron `HATCHERY_EXPLORATORY_CRON`, default `0 2 * * *`) that closes the loop: Phase 1 (`verify-testing`) adversarially verifies all issues sitting in **`Testing`** on `BaseBranch` before promoting them to **`Done`** (or reopening/escalating failures), and Phase 2 (`explore-and-file`) hunts for real, 2x-reproducible regressions, labels deduplicated tickets with `Bug` + their `Severity` label (`Critical`, `Major`, `Minor`, `Trivial`), auto-dispatches `bug-flow` (`Todo` + `RunNoWait`) only for unambiguous `Critical`/`Major` defects, and notes `Minor`/`Trivial` (and ambiguous `triage`) bugs in **`Backlog`**.

---

## Workflow DAGs

### `bug-flow` (8-Node Linear DAG)

```mermaid
flowchart LR
    A["intake"] --> B["reproduce"]
    B -->|"reproduced"| C["fix-bug"]
    B -->|"already_fixed (short-circuit)"| H["conclude"]
    C --> D["open-pr"]
    D --> E["code-review"]
    E -->|"revise (loop)"| C
    E -->|"approve"| F["ci-and-fix"]
    F --> G["merge-pr"]
    G --> H
```

1. **`intake`**: Hydrates the Linear issue, clones `BaseBranch` onto branch `hatchery/fix-<issue-id>` on the configured runner (`firecracker` or `macos`), and moves Linear **`Todo` → `In Progress`** (skipping `Planning` and `Plan Review`).
2. **`reproduce` (`bug_reproducer.tmpl`, `ultra/gemini-4-neon-high` via `agy`)**: Investigates the defect against `AGENTS.md`, `architecture.md`, and `openspec/specs/**` (`openspec list --specs` when installed) and emits a structured verdict (`BugReproVerdictSchema`):
   - `reproduced`: Writes a deterministic failing regression test (`repro_test_path`, `repro_command`, `failure_excerpt`) without fixing production code yet.
   - `already_fixed`: Sets `ShortCircuited = true`; `fix-bug`, `open-pr`, `code-review`, `ci-and-fix`, and `merge-pr` become no-ops (zero PR opened), jumping straight to pure-Go `conclude` → **`Testing`**.
   - `cannot_reproduce`: Escalates to **`Needs Human`** (`waitHumanGate`, `/resume repro ...` or `/abort repro`) when `wait_for_human: true`.
3. **`fix-bug` (`bug_fixer.tmpl`, `ultra/gemini-4-neon-high` via `agy`)**: Implements the minimal root-cause fix turning the failing regression test green without `openspec/changes/` ceremony (updating `openspec/specs/<capability>/spec.md` in-place only if an existing spec lacked an invariant).
4. **`open-pr`**: Commits `fix(<ISSUE-ID>): <title>`, pushes `hatchery/fix-<issue-id>`, and creates a Draft PR titled `[Bug] <ISSUE-ID>: <title>`.
5. **`code-review` (`bug_reviewer.tmpl`, hot-resolved from `/var/lib/hatchery-config/models.json` — `melious/glm-5.3` via read-only `opencode` under `melious-reviews`, `CredentialMelious`)**: Runs the multi-agent review orchestrator (root-cause & regression-test integrity, code quality, security/SAST, with `parseReviewVerdict`'s pure-Go fail-safe prose verdict fallback extracting `approve`/`revise` + feedback from unstructured multi-dimension TDD prose syntheses without re-calling the LLM), posts the review summary + inline `path:line` comments onto the PR (`SubmitPRReview`), and loops `fix-bug → push → code-review` up to `MaxImplCycles` (default `3`) until `"approve"`.
6. **`ci-and-fix` (`ci_fixer.tmpl`, `ultra/gemini-4-neon-high` via `agy`)**: Moves Linear to **`CI & Fixing`**, observes Forgejo/GitHub Actions CI (`ci_mode: "forge"`) or executes `verify_command` on the target runner (`ci_mode: "local"`, e.g. `swift test` on `software-factory-worker-ios`), and runs `ci_fixer.tmpl` up to `MaxCICycles` (escalating to `Needs Human` if exceeded).
7. **`merge-pr`**: Marks the Draft PR ready and branches on the `AutoMerge` / `WaitForHuman` contract (see below).
8. **`conclude`**: Zero-VM, zero-LLM pure-Go completion node (`Concluding` → **`Testing`**) that posts the structured `## Bug Fix Completion Report` (commit SHA, root cause, regression test, PR link, and cycle counts) to Linear.

### `exploratory-flow` (2-Node Closed-Loop Verification & Discovery DAG)

```mermaid
flowchart LR
    V["verify-testing"] --> E["explore-and-file"]
```

1. **`verify-testing` (`bug_verifier.tmpl`)**:
   - Lists Linear issues in **`Testing`** for each enabled project (`exploratory.enabled: true` or explicit `input.projects` filter).
   - **Zero-VM / zero-macOS fast path:** When `Testing` has `0` issues (`verify:<project>:zero-issues`), skips checkout and VM/macOS execution completely.
   - Otherwise checks out `BaseBranch` once per project, passes all `Testing` issues + latest `Hatchery Concluder` reports in a single batch (`BugVerifyBatchSchema`), and executes adversarial checks beyond unit tests before rendering per-issue verdicts:
     - `verified`: Posts `Hatchery QA` verification evidence and transitions **`Testing` → `Done`**.
     - `failed` (`attempt < MaxFixAttempts`): Increments the `<!-- hatchery:verify-failed -->` marker count, moves the issue **`Testing` → `Todo`**, and re-dispatches `bug-flow`.
     - `failed` (`attempt >= MaxFixAttempts`): Moves **`Testing` → `Needs Human`** without re-triggering `bug-flow`.
2. **`explore-and-file` (`exploratory_tester.tmpl`)**:
   - **Zero-churn `HEAD` & self-fix skip guard:** Persists `last_explored_sha` per project in `<trajectoryDir>/exploratory-state.json` (skipped on `dry_run: true`, overridable via `force_explore: true`). Before checking out a workspace or booting a VM/macOS job, queries `BaseBranch` commits via `forge.BranchCommitLister` and skips cleanly when `HEAD == last_explored_sha` (`explore:<project>:unchanged-head`) or when every commit since `last_explored_sha` is a `bug-flow` fix or OpenSpec planning/archive commit (`explore:<project>:no-substantive-changes`).
   - **Representative 3-pass exploration (and live iOS Simulator visual QA):** Reuses and cleans (`git reset --hard && git clean -fd`) the workspace from Phase 1 (or checks out `BaseBranch` if Phase 1 skipped), orients from the living `openspec/capabilities.md` (kept current by `dev-flow` `archive-change`) + `ui_design.screens_path` + commits since `last_explored_sha` instead of re-running automated unit suites or crawling all spec files, and runs three representative human-QA passes: **Pass 1 — Basic Functionality** (core sanity journeys + launch/persistence), **Pass 2 — Recent Change Seams** (`last_explored_sha..HEAD` cross-feature seams), and **Pass 3 — Random Seams** (rotating older/untouched features for representative whole-app coverage over time). For iOS projects (`code_runner: "macos"` with iOS UI config), launches the built app in iPhone Simulator under `/usr/bin/lockf -k -t 1800 /tmp/hatchery-ios-sim.lock`, exercises all three passes on live Simulator journeys, and captures & visually inspects Simulator screenshots via `read_file`.
   - **Deduplication, severity labeling, & `auto_fix` vs. `noted`/`triage` routing:** Fetches open/`Testing`/14-day-closed issues for strict deduplication (normalized token containment ≥ `0.8`), enforces 2x deterministic reproduction while rejecting synthetic boundary trivia, classifies each finding by calibrated `severity` (`critical` → `Critical` / Urgent, `major` → `Major` / High, `minor` → `Minor` / Medium, `trivial` → `Trivial` / Low) and `disposition` (`auto_fix` vs. `triage`), attaches both `Bug` and the matching `Severity` label group value in Linear, and routes up to `max_bugs_per_run` (default `3`) findings:
     - `disposition: "auto_fix"` + `severity: "critical"` or `"major"`: creates the Linear issue in **`Todo`** and dispatches `bug-flow` (`RunNoWait`).
     - `disposition: "auto_fix"` + `severity: "minor"` or `"trivial"` (`noted`): creates the Linear issue in **`Backlog`** with `Bug` + `Minor`/`Trivial` without triggering `bug-flow` (promote to `Todo` manually to fix).
     - `disposition: "triage"`: creates the Linear issue in **`Backlog`** for human triage without triggering `bug-flow` regardless of severity.

---

## Linear Control Plane, `Bug` Label Routing & `Testing` State

### Webhook Routing (`cmd/hatchery-linear` & `internal/linear`)

When a human (or external integration) creates or transitions an issue into a project's `trigger_states` (`Ready`, `Todo`):

- `cmd/hatchery-linear` (`server.go`) hydrates missing `State`, `Team`, `Project`, and `Labels` fields via Linear GraphQL `GetIssue` (crucial because Linear issue webhooks may carry `labelIds` without populated `labels` objects).
- `linear.ClassifyIssueEventWithContext` inspects `issue.HasLabel("bug")` (case-insensitive):
  - **`Bug` label present** → emits `ActionTriggerBugFlow` (`auto_merge: true`) and dispatches **`bug-flow`**.
  - **No `Bug` label** → emits `ActionTriggerFlow` and dispatches **`dev-flow`**.
- Self-authored `actor=app` webhooks (`Hatchery`) are ignored to prevent feedback loops (`exploratory-flow` explicitly calls `RunNoWait` after creating `Bug` tickets).

### Linear `Testing` State Bootstrap & Permissions

- Linear teams using `bug-flow` / `exploratory-flow` require a **`Testing`** workflow state (category: `started`, suggested color `#26b5ce`).
- `EnsureTeamWorkflowState` (`internal/linear/client.go`) checks `ListTeamStates` first and returns immediately if `Testing` already exists.
- If `Testing` is missing, Hatchery attempts `workflowStateCreate`; however, Linear's OAuth `actor=app` tokens do not hold Workspace Admin scope, so Linear rejects automatic creation with `"not allowed to take action"`. Hatchery wraps that error with explicit guidance instructing a Workspace Admin to create **`Testing` (`started`)** once under **Linear Team Settings → Workflow (Statuses)** (`https://linear.app/<workspace>/settings/teams/<TEAM>/statuses`).

---

## `AutoMerge` vs. `WaitForHuman` Contract, Concurrency & Guardrails

| Setting / Guardrail | Behavior |
| :--- | :--- |
| **`AutoMerge` vs `WaitForHuman`** | `bug-flow` defaults `auto_merge: true` (`AutoMerge == nil` or `*AutoMerge == true`). In `merge-pr`, when `auto_merge == true`, `ReviewVerdict == "approve"`, and `CIPassed == true`, Hatchery marks the PR ready and immediately calls `Provider.MergePR` (`AutoMerged = true`, skipping `PR Review`). If `auto_merge: false`, automated `code-review` did not approve, or CI failed (when reachable), `merge-pr` transitions Linear to **`PR Review`** and falls back to `observePRSurface` (`WaitForHuman` PR webhook gate). |
| **Per-repo concurrency** | `bug-flow` sets Hatchet workflow concurrency `Expression: "has(input.repo) && input.repo != '' ? input.repo : 'default-repo'"`, `MaxRuns: 1`, `LimitStrategy: GroupRoundRobin`. Multiple `Bug` tickets on the same repo (e.g., when `explore-and-file` files 2–3 bugs in one run) serialize cleanly to avoid conflicting `main` merges, while separate repos (e.g., Linux `hatchery-test` + iOS `hatchery-ios-test`) execute concurrently. |
| **Exploratory concurrency** | `exploratory-flow` uses `MaxRuns: 1` (`Expression: "'exploratory-flow'"`, `GroupRoundRobin`) and shares the `firecracker` / `macos-ios` runner slot limits with `dev-flow` and `bug-flow`. |
| **Bounded reopen guardrail (`MaxFixAttempts = 2`)** | `ExploratoryConfig.EffectiveMaxFixAttempts()` defaults to **`2`**. Each `verify-testing` failure appends an invisible HTML marker (`<!-- hatchery:verify-failed -->`) on the Linear issue. On failure `1` (`< 2`), `verify-testing` reopens the issue to `Todo` and dispatches a fresh `bug-flow` run. On failure `2` (`>= 2`), `verify-testing` stops re-triggering and escalates the issue to **`Needs Human`**. |
| **14-day deduplication** | `explore-and-file` queries all active states (`Todo`, `Ready`, `Planning`, `Plan Review`, `In Progress`, `CI & Fixing`, `PR Review`, `Concluding`, `Testing`, `Needs Human`) plus issues updated within `14 days` (`exploratoryDedupWindow`), filtering duplicates in Go (`filterAndRankExploratoryBugs`) as well as in the prompt. |
| **Hybrid macOS / iOS execution** | Projects configured with `"code_runner": "macos"`, `"ci_mode": "local"`, and `"verify_command": "swift test"` (`deploy/projects.example.json`) route `verify-testing`, `explore-and-file`, `intake`, `reproduce`, `fix-bug`, `open-pr`, `code-review`, and local CI directly to `software-factory-worker-ios` (`cmd/hatchery-macos`, `com.hatchery.ios-worker` for Prod / `com.hatchery.ios-worker-staging` for Staging) via `ios-sandbox-job`, supporting both `agy` and `opencode` (`hatchery-melious` Keychain credential), while pure-Go `conclude` and Linear/Forgejo API calls run on `homedesktop`. |

---

## Live E2E Verification Evidence (`SAC-325`)

Both execution chains — Linux Firecracker (`sachin/hatchery-test`) and macOS/iOS (`sachin/hatchery-ios-test`) — passed full 4-stage closed-loop verification after planting real spec-violating edge-case bugs where existing tests passed:

| Chain | Stage / Check | Linear / PR / Commit | Hatchet Run | Outcome |
| :--- | :--- | :--- | :--- | :--- |
| **Linux Firecracker** (`hatchery-test`) | Planted defect | [`cdd9fc0`](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/commit/cdd9fc0087ce9606562d4175ddfb4f964a73d8ba) | — | Off-by-one `DivMod(-math.MaxInt, -1)` overflow check; existing `go test` passed |
| **Linux Firecracker** (`hatchery-test`) | `exploratory-flow` Run 1 | [`SAC-326`](https://linear.app/sachinkundu/issue/SAC-326/divmod-falsely-returns-errdivideoverflow-for-mathminint1-1-due-to-off) | [`fc7237d8`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/fc7237d8-2f95-4f5f-af3a-acac4ff5e880) | Zero-VM `verify-testing` (`210ms`); 2x-reproduced bug (`88.9s`), filed `SAC-326` (`Bug`), triggered `bug-flow` |
| **Linux Firecracker** (`hatchery-test`) | Autonomous 8-node `bug-flow` | [PR #16](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/pulls/16) · merge [`c896d1e`](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test/commit/c896d1e87adeae82c84a3811cd3e553c1aab2d7c) | [`b4de3d30`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/b4de3d30-aadf-42ef-89dd-e5fc69bf3c4a) | Reproduced (`52.1s`), fixed (`38.1s`), multi-agent review approved (`104.2s`), Forgejo CI passed, auto-merged, concluded to `Testing` |
| **Linux Firecracker** (`hatchery-test`) | `exploratory-flow` Run 2 | [`SAC-326`](https://linear.app/sachinkundu/issue/SAC-326/divmod-falsely-returns-errdivideoverflow-for-mathminint1-1-due-to-off) → `Done` | [`13cfe265`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/13cfe265-12dc-47de-8cf7-69d49c9a60cc) | Verified on `c896d1e` (`105.0s`, `amd64` + `386` matrix), `Testing → Done`, `explore:bugs=0` (`98.2s`) |
| **Linux Webhook + Short-Circuit** | Human `Bug` (`Backlog → Todo`) + verify | [`SAC-327`](https://linear.app/sachinkundu/issue/SAC-327/divmod-mathmaxint-1-overflow-regression-check) → `Done` | [`7b74c2ed`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/7b74c2ed-3b43-4b76-bcbd-a3775e82f874) · [`68419e87`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/68419e87-1f2e-420d-aef3-9b1534918f41) | `hatchery-linear` classified `ActionTriggerBugFlow`; `reproduce:already_fixed` (`40.1s`, zero PR) → `Testing`; verified to `Done` (`79.1s`) |
| **macOS / iOS** (`hatchery-ios-test`) | Planted Swift defect | [`ed180ad`](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-ios-test/commit/ed180ade13c8d426e60511df37f5757a89c84785) | — | `CalcKit.average` floored negative odd sums via `(a & b) + ((a ^ b) >> 1)`; existing `swift test` passed |
| **macOS / iOS** (`hatchery-ios-test`) | `exploratory-flow` Run 1 | [`SAC-328`](https://linear.app/sachinkundu/issue/SAC-328/calckitaverage-rounds-toward-negative-infinity-instead-of-truncating) | [`d9e901b9`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/d9e901b9-9825-464a-a8a5-93a8dbb79247) | Zero-macOS `verify-testing` (`82ms`); `software-factory-worker-ios` 2x-reproduced (`130.0s`), filed `SAC-328`, triggered `bug-flow` |
| **macOS / iOS** (`hatchery-ios-test`) | Autonomous 8-node `bug-flow` | [PR #3](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-ios-test/pulls/3) · merge [`4952aff`](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-ios-test/commit/4952aff7d5a72e30fbc6a3dc5d3c5c78545fe499) | [`477349ed`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/477349ed-88d8-4ba8-966f-67d0ee6e8236) | `reproduce` (`63.5s`), `fix-bug` (`89.2s`), `code-review` approved (`139.9s`), local `swift test` (`5.8s`), auto-merged, concluded to `Testing` |
| **macOS / iOS** (`hatchery-ios-test`) | `exploratory-flow` Run 2 | [`SAC-328`](https://linear.app/sachinkundu/issue/SAC-328/calckitaverage-rounds-toward-negative-infinity-instead-of-truncating) → `Done` | [`d214821f`](https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/d214821f-00c6-4a1c-bd1f-25f4be33f4e0) | Verified on `4952aff` (`103.3s`), `Testing → Done`, `explore:bugs=0` (`125.1s`, Debug/Release/iOS Simulator + 200k `Int128` fuzz) |

---

## Implementation Files

- [`bugflow.go`](../bugflow.go) & [`bugflow_helpers.go`](../bugflow_helpers.go): 8-node `bug-flow` DAG, per-repo concurrency, TDD repro/fix/review loop, `AutoMerge` vs `PR Review` fallback, and pure-Go `conclude` (`Testing`).
- [`internal/workflows/exploratory/exploratory.go`](../internal/workflows/exploratory/exploratory.go), [`helpers.go`](../internal/workflows/exploratory/helpers.go), & [`state.go`](../internal/workflows/exploratory/state.go): `exploratory-flow` cron workflow (`HATCHERY_EXPLORATORY_CRON`), `verify-testing` fast path & bounded reopen/escalation (`MaxFixAttempts = 2`), per-project `last_explored_sha` + non-substantive commit skip guard (`force_explore` override), and `explore-and-file` 14-day deduplication, `Bug` + `Severity` (`Critical`/`Major`/`Minor`/`Trivial`) labeling, and severity-gated `auto_fix` (`Critical`/`Major` → `Todo` + `bug-flow`) vs. `noted`/`triage` (`Backlog`) routing.
- [`internal/linear/client.go`](../internal/linear/client.go) & [`internal/linear/webhook.go`](../internal/linear/webhook.go): `EnsureTeamWorkflowState`, `ListProjectIssues`, `CreateIssue`, and `Bug`-label `ActionTriggerBugFlow` webhook routing.
- [`prompts/bug_reproducer.tmpl`](../prompts/bug_reproducer.tmpl), [`prompts/bug_fixer.tmpl`](../prompts/bug_fixer.tmpl), [`prompts/bug_reviewer.tmpl`](../prompts/bug_reviewer.tmpl), [`prompts/bug_verifier.tmpl`](../prompts/bug_verifier.tmpl), and [`prompts/exploratory_tester.tmpl`](../prompts/exploratory_tester.tmpl) (with JSON schemas in [`internal/prompts`](../internal/prompts/prompts.go)).
- Example payloads: [`deploy/bug-flow-input.json`](../deploy/bug-flow-input.json) and [`deploy/exploratory-flow-input.json`](../deploy/exploratory-flow-input.json).
