---
name: run-e2e
description: >-
  Run a live end-to-end (E2E) verification of Hatchery workflows — either the
  unified 12-node Demo-Driven OpenSpec `dev-flow` DAG (`dev`, default), the 4-stage
  closed-loop `exploratory-flow` + 8-node autonomous `bug-flow` pipeline
  (`bug` / `exploratory`), or `both` — across Linux Firecracker (`hatchery-test`),
  macOS/iOS (`ios` -> `hatchery-ios-test` via `com.hatchery.ios-worker-staging`), or
  `all` (Linux then iOS). Use whenever the user invokes `/run-e2e` or asks to
  run a live end-to-end test of Hatchery.
---

# Run Hatchery Live End-to-End Test (`/run-e2e`)

Executes live end-to-end verification across Linear, Hatchet (`homedesktop`), Firecracker (`software-factory-worker`), macOS/iOS (`software-factory-worker-ios` via `com.hatchery.ios-worker-staging` for Staging / `com.hatchery.ios-worker` for Prod), and Forgejo/GitHub, monitoring runs with `schedule` timers and reporting all generated runs, PRs, CI checks, and Linear verification outcomes.

## Invocation, Chains, Flows & Steering

```text
/run-e2e [flow] [chain] [optional steering prompt]
```

### Supported Arguments

- **Flows** (order-independent keywords):
  - `dev` *(default)*: Unified 12-node linear Demo-Driven OpenSpec `dev-flow` DAG (`Linear Todo -> propose-and-review [Proposal PR] -> design-and-review [Design PR] -> specs-and-tasks -> plan-demo -> open-wip-pr -> apply-change -> code-review (+ demo-run + demo-verify) -> ci-and-fix -> pr-review (visual demo PR body + Forgejo attachments) -> archive-change -> conclude -> Linear Done`).
  - `bug` or `exploratory`: 4-stage closed-loop QA + autonomous bug-fixing pipeline (`exploratory-flow` Run 1 -> `Bug`-labeled Linear issue -> 8-node autonomous `bug-flow` (`intake -> reproduce -> fix-bug -> open-pr -> code-review -> ci-and-fix -> merge-pr -> conclude` to `Testing`) -> `exploratory-flow` Run 2 verifying `Testing -> Done`).
  - `both`: Run `dev` followed by `bug` on each selected chain.
- **Chains** (order-independent keywords):
  - *(default)* Linux Firecracker: Linear project **`hatchery-test`** (team `SAC`, Forgejo repo `sachin/hatchery-test`, `code_runner=firecracker`, `ci_mode=forge`).
  - `ios` (or `on ios` / `hatchery-ios-test`): Linear project **`hatchery-ios-test`** (team `SAC`, Forgejo repo `sachin/hatchery-ios-test`, `code_runner=macos`, `ci_mode=local`, `verify_command="swift test"`), running code stages on `software-factory-worker-ios`.
  - `all`: Run the Linux Firecracker chain (`hatchery-test`) first, then the macOS/iOS chain (`hatchery-ios-test`).
- **Examples:**
  - `/run-e2e` — `dev-flow` on Linux Firecracker (`hatchery-test`)
  - `/run-e2e ios` — `dev-flow` hybrid Linux planning + macOS/iOS code execution (`hatchery-ios-test`)
  - `/run-e2e bug` — 4-stage closed-loop `exploratory-flow` -> `bug-flow` -> `Testing` -> `Done` on Linux Firecracker (`hatchery-test`)
  - `/run-e2e bug ios` — 4-stage closed-loop `exploratory-flow` -> `bug-flow` -> `Testing` -> `Done` on macOS/iOS (`hatchery-ios-test`)
  - `/run-e2e all` — `dev-flow` across Linux (`hatchery-test`) then iOS (`hatchery-ios-test`)
  - `/run-e2e bug all` — 4-stage `bug` closed loop across Linux (`hatchery-test`) then iOS (`hatchery-ios-test`)
- **Free-form steering** (any remaining text after flow/chain keywords):
  - **Feature / defect steering** (e.g., `/run-e2e add a Clamp helper to calc`, `/run-e2e bug test negative overflow in average`): Use as the Linear issue spec (`dev`) or planted defect scenario (`bug`). If omitted, inspect target repo `main` first and select a small self-contained feature (`dev`) or plant a subtle spec-violating edge-case defect where existing tests still pass (`bug`).
  - **Review gate steering** (e.g., `/run-e2e request changes on the proposal PR once before approving` or `/run-e2e pause at PR review so I can click approve myself`): Exercise `REQUEST_CHANGES` / `@hatchery-bot` rounds or stop at a specified PR gate. By default in `dev`, inspect each PR and submit `APPROVED` as `sachin`.
- **Autonomous Staging canary (zero Linear touch):** For an unattended Staging canary on `hatchery-test` (`wait_for_human: false`, `skip_linear: true`), run `ssh homedesktop 'sudo /opt/hatchery/src/deploy/verify-staging-e2e.sh --timeout 3600'` (`--timeout 3600` is recommended for high-thinking models).
- **Partial-flow / stage-targeted testing (`start_from` + `stop_after`):** When testing changes made to `hatchery` itself (already pushed to Staging) without needing to re-run proposal/Mobbin/design/specs, inspect what changed in `hatchery` (`git diff` of the staging commits) and map it to the earliest affected `dev-flow` stage:
  - `prompts/proposal*.tmpl` or proposal logic (`internal/workflows/devflow/plan.go`) → `start_from: "propose-and-review"`
  - `prompts/designer*.tmpl`, Mobbin, or design PR logic (`internal/workflows/devflow/plan.go`) → `start_from: "design-and-review"`
  - `prompts/specs_tasks*.tmpl` (`internal/workflows/devflow/plan.go`) → `start_from: "specs-and-tasks"`
  - `prompts/demo_planner.tmpl` or `handlePlanDemo` (`internal/workflows/devflow/demo.go`) → `start_from: "plan-demo"`
  - `handleOpenWIPPR` (`internal/workflows/devflow/devflow.go`) → `start_from: "open-wip-pr"`
  - `internal/workflows/devflow/implement.go` or `prompts/implementer.tmpl` → `start_from: "apply-change"`
  - `internal/workflows/devflow/merge.go` / `handleCIAndFix` (`internal/workflows/devflow/devflow.go`) → `start_from: "ci-and-fix"`
  - `internal/workflows/devflow/demo.go` (`demo-run` / `demo-verify`), `internal/workflows/devflow/review.go`, or `prompts/demo_verifier.tmpl` → `start_from: "code-review"`
  - `internal/workflows/devflow/pr.go` or `handlePRReview` (`internal/workflows/devflow/devflow.go`) → `start_from: "pr-review"`
  - `handleArchiveChange` (`internal/workflows/devflow/devflow.go`) → `start_from: "archive-change"`
  - `handleConclude` (`internal/workflows/devflow/devflow.go`) → `start_from: "conclude"`
  Trigger `dev-flow` on the Staging tenant (`ce03329f-4576-4d68-bdef-60f5befa97f0`) with `"branch": "<existing-fixture-branch>"`, `"start_from": "<stage>"`, optionally `"stop_after": "<stage>"` (so a reusable fixture branch/PR is not merged or archived), `"skip_linear": true`, and `"wait_for_human": false`. `intake` clones the existing branch and auto-discovers its open PR; skipped nodes pass `devFlowState` straight through with zero VM/LLM/Mobbin cost.

---

## 1. Pre-Flight Check

1. **Linux services on `homedesktop`:**
   `hatchery-test` and `hatchery-ios-test` run on the **Staging** Hatchet tenant (`ce03329f-4576-4d68-bdef-60f5befa97f0`, `hatchery-staging.service`, `HATCHERY_PROMPTS_DIR=/opt/hatchery-staging/prompts`), whereas Production projects (`polestr`) run on `hatchery.service` (`707d0855-80ab-4e1f-a156-f1c4546cbf52`, `HATCHERY_PROMPTS_DIR=/opt/hatchery/prompts`).
   ```bash
   ssh homedesktop 'systemctl is-active hatchery-staging.service hatchery.service hatchery-linear.service hatchery-runner.service'
   ```
   *(If `prompts/*.tmpl` changed since the last deploy, ensure `hatchery-cd` deployed to `/opt/hatchery-staging/prompts/` for Staging — or sync `/opt/hatchery/src/prompts/` → `/opt/hatchery/prompts/` for Production when promoting. For an autonomous zero-Linear-touch Staging canary, use `sudo /opt/hatchery/src/deploy/verify-staging-e2e.sh --timeout 3600` with `wait_for_human: false` and `skip_linear: true`.)*
2. **macOS/iOS worker (required for `ios` or `all`):**
   Rebuild `/Users/sachin/.local/bin/{hatchery-macos,hatchery-mockup,termshot}`, kickstart the LaunchAgent (`com.hatchery.ios-worker-staging` for Staging `hatchery-ios-test` and `com.hatchery.ios-worker` for Prod), and verify `software-factory-worker-ios` reports `ACTIVE` in Hatchet (`hatchet worker list -p staging -o json` for Staging or `list_workers` MCP / `hatchet worker list -p default -o json` for Prod). For iOS UI E2E runs (`ui_design.enabled: true`), also ensure `/var/lib/hatchery-firecracker/images/ios-planning.ext4` and the dedicated Mobbin OAuth token (`/etc/hatchery/mobbin-oauth-token` via `./deploy/sync-mobbin-oauth.sh`) are provisioned on `homedesktop`:
   ```bash
   go build -trimpath -o /Users/sachin/.local/bin/hatchery-macos ./cmd/hatchery-macos
   go build -trimpath -o /Users/sachin/.local/bin/hatchery-mockup ./cmd/hatchery-mockup
   go build -trimpath -o /Users/sachin/.local/bin/termshot ./cmd/hatchery-termshot
   launchctl kickstart -k "gui/$(id -u)/com.hatchery.ios-worker-staging"
   launchctl kickstart -k "gui/$(id -u)/com.hatchery.ios-worker"
   ```
3. **Linear statuses & Forgejo access:**
   - For `bug` / `exploratory` runs, call `linear` MCP `list_issue_statuses` (`team: "SAC"`) to confirm **`Testing`** (`type: "started"`) exists (remember `actor=app` cannot create workflow statuses if missing — a Workspace Admin creates it under Linear Team Settings -> Statuses/Workflow), and verify `0` stale issues remain in `"Testing"` on the target project (`list_issues`).
   - Inspect the target repository on Forgejo (`https://homedesktop.tailde98db.ts.net:8460/api/v1/repos/<owner>/<repo>/contents`) using Keychain (`security find-generic-password -s forgejo -a "$USER" -w` with `set +x`, never printing tokens).

---

## 2. Monitoring Rule (Use `schedule` Timers — Never Shell `sleep`)

Agent and sandbox steps typically take 30–120 seconds per node. Always wait using the `schedule` tool (`DurationSeconds: 45`–`60`) between Hatchet/Forgejo/Linear polls rather than shell `sleep`.

---

## 3. Procedure A — `dev` (`dev-flow` 12-Node Linear DAG)

1. **Create & trigger Linear issue:**
   - Use `linear` MCP `save_issue` to create an issue in **`Backlog`** (`team: "SAC"`, `project: "<hatchery-test|hatchery-ios-test>"`, `state: "Backlog"`), then call `save_issue` to move `state` from `"Backlog"` to **`"Todo"`**.
   - Confirm `hatchery-linear.service` received the webhook and triggered `dev-flow` (`sudo journalctl -u hatchery-linear.service -n 20 --no-pager` on `homedesktop` or Hatchet `get_run`), recording the parent **`dev-flow` Run ID**.
2. **Drive human PR gates (`WaitForHuman: true`):**
   - **`[Proposal]` PR (`propose-and-review`):** Wait for Linear `Plan Review` and `[Proposal] <ISSUE-ID>: ...` on Forgejo. Inspect `openspec/changes/<change-id>/proposal.md` on the PR branch (and on `ios` projects with `ui_design.enabled: true`, verify `.openspec.yaml` sets `ui_impact`: when `ui_impact: true`, confirm 2–3 inline `393x852` concept `.png` boards + Mobbin `mobbin_url` precedents with `0` committed binaries; when `ui_impact: false`, confirm `0` attachments and `0` Mobbin/mockup calls in ATIF). Submit `APPROVED` (`POST /api/v1/repos/<owner>/<repo>/pulls/<num>/reviews` with `{"event":"APPROVED","body":"LGTM — proposal approved."}`), and confirm auto-merge into `BaseBranch`.
   - **`[Design]` PR (`design-and-review`):** Wait for `[Design] <ISSUE-ID>: ...`, inspect `openspec/changes/<change-id>/design.md` (and on `ios` `ui_impact: true` tickets, confirm inline state `.png` boards + animated `*.webp` spring storyboard + `## iOS UI/UX, SwiftUI Motion & Tactile Delight Specification` with `0` committed binaries; on `ui_impact: false`, confirm `0` attachments and empty `approved_design_bundle_key`), submit `APPROVED`, and confirm auto-merge into `BaseBranch`.
   - **Automated middle stages (`specs-and-tasks` -> `plan-demo` -> `open-wip-pr` -> `apply-change` -> `code-review` -> `ci-and-fix`):** No human touch needed. For `ios`, `apply-change` materializes any approved design bundle (`ApprovedDesignBundleKey`) in `96 KiB` chunks into git-excluded `.hatchery/design/approved/`, and `apply-change`, `code-review` (+ clean-slate `demo-run` + multimodal `demo-verify` including Criterion 5 Approved-Mockup-vs-Live-App QA), and local `ci-and-fix` (`verify_command="swift test"`) execute on `software-factory-worker-ios`; `openspec/changes/<change-id>/` (including `demo-plan.md`) stays active on the Code PR branch while `.hatchery/` remains git-excluded. If `Needs Human` (`auth` OAuth expiry) triggers, report immediately (`./deploy/sync-agy-oauth.sh` or standalone PKCE `./deploy/sync-mobbin-oauth.sh` + `/resume auth`).
   - **Code PR Gate (`pr-review`) -> `archive-change` -> `conclude` -> `Done`:** Verify the ready Code PR body was replaced with the clean visual Demo Walkthrough (embedded Forgejo attachment images — including `/usr/bin/lockf`-serialized animated `.webp` Simulator motion recordings alongside `sips -Z 1280` `.png` stills for `ios` UI tickets — zero test-count/`make check` bragging, zero internal `code-review` timeline chatter, and zero `.hatchery/` files in the Git diff). To inspect hosted Forgejo PR attachments (`/api/v1/repos/<owner>/<repo>/issues/<num>/assets` and `/attachments/<uuid>`) with `read_file`, authenticate with the `hatchery-forgejo` Keychain credential (`-u "hatchery-bot:$BOT_TOKEN"` under `set +x`). Unless steered to pause, submit `APPROVED` on the Code PR and wait for Hatchery auto-merge, `archive-change` (`openspec/specs/` sync + archive on `BaseBranch`), and pure-Go `conclude` moving Linear to **`Done`**.

---

## 4. Procedure B — `bug` / `exploratory` (4-Stage Closed-Loop Verification)

1. **Stage A — Clean baseline + planted edge-case bug:**
   - Ensure `0` leftover issues are in `"Testing"` on the target project (`hatchery-test` or `hatchery-ios-test`).
   - Clone target repo into a temporary scratch dir, plant a subtle spec-violating edge-case defect on `main` where the existing test suite still passes (e.g., off-by-one boundary check in Go or signed-shift rounding edge case in Swift), verify existing tests pass locally, push to `main`, and record the planted commit SHA.
2. **Stage B — `exploratory-flow` Run 1:**
   - Trigger `exploratory-flow` on the **Staging** Hatchet tenant (`ce03329f-4576-4d68-bdef-60f5befa97f0`, where `hatchery-staging.service` hosts `hatchery-test` and `hatchery-ios-test`) with `{"projects": ["<hatchery-test|hatchery-ios-test>"]}` (via the Staging Hatchet token `/etc/hatchery/hatchet-staging-token` or Hatchet Staging profile, or `trigger_run` on Production only when targeting Production projects).
   - Confirm `verify-testing` takes the zero-VM/zero-macOS fast path (`verify:<project>:zero-issues`) and `explore-and-file` discovers and deterministically 2x-reproduces the defect, creates `Bug`-labeled Linear issue `SAC-xxx` in `Todo`, and dispatches `bug-flow` (`RunNoWait`).
3. **Stage C — Autonomous 8-node `bug-flow` (zero human touches):**
   - Monitor the triggered `bug-flow` run through `intake -> reproduce -> fix-bug -> open-pr -> code-review -> ci-and-fix -> merge-pr -> conclude`:
     - `intake` moves Linear `Todo -> In Progress` (skipping `Planning` / `Plan Review`).
     - `reproduce` writes a failing regression test (`status: "reproduced"`).
     - `fix-bug` implements the minimal root-cause fix without `openspec/changes/`.
     - `open-pr` pushes `hatchery/fix-<issue-id>` and opens draft `[Bug] SAC-xxx: ...`.
     - `code-review` posts multi-agent review summary (+ inline `path:line` comments if any) and reaches `"approve"`.
     - `ci-and-fix` observes green CI (Forgejo Actions for Linux; local `swift test` for `ios`).
     - `merge-pr` marks ready and **auto-merges** into `main` (`auto_merge: true`).
     - `conclude` runs pure-Go (zero VM) and transitions `SAC-xxx` to **`Testing`**.
4. **Stage D — `exploratory-flow` Run 2 (+ optional human `Bug` webhook check):**
   - Trigger `exploratory-flow` (`{"projects": ["<hatchery-test|hatchery-ios-test>"]}`) a second time on the Staging Hatchet tenant (`ce03329f-4576-4d68-bdef-60f5befa97f0`). Confirm `verify-testing` independently verifies `SAC-xxx` on `main`, posts `Hatchery QA` evidence, and transitions `SAC-xxx` **`Testing -> Done`**, while `explore-and-file` confirms `bugs=0` (does not re-file the fixed bug).
   - *(Optional webhook check on Linux `hatchery-test`)*: Create a human `Bug`-labeled issue in `Backlog` describing the already-fixed scenario, transition `Backlog -> Todo` via `save_issue`, verify `hatchery-linear` logs `triggered bug-flow` (`ActionTriggerBugFlow`), wait for `reproduce: "already_fixed"` short-circuit (zero PR opened) -> `Testing`, then run `exploratory-flow` (`{"projects": ["hatchery-test"], "skip_explore": true}`) to close it to **`Done`**.

---

## 5. Final Report to User

Present a concise walkthrough per executed chain and flow:
- **Links table**: Linear issue(s) (with final state `Done`), Hatchet run URLs (Staging tenant `https://homedesktop.tailde98db.ts.net:8450/tenants/ce03329f-4576-4d68-bdef-60f5befa97f0/runs/<run-id>` for `hatchery-test`/`hatchery-ios-test`, or Production tenant `https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/<run-id>` for `polestr`), PR URLs (`[Proposal]`, `[Design]`, Code PR / `[Bug]` PR), and target `main` merge SHAs.
- **Verification highlights**:
  - For `dev`: key `proposal.md`, `design.md`, synced `openspec/specs/**`, checked-off `tasks.md`, automated `code-review` findings, CI outcome, and `conclude` summary.
  - For `bug`: planted commit SHA, `exploratory-flow` Run 1 `verify:zero-issues` + 2x repro evidence, `bug-flow` cycles (`impl_cycles`, `ci_cycles`, `auto_merged`), `exploratory-flow` Run 2 `Testing -> Done` verification + `bugs=0` confirmation, and (if run) `already_fixed` short-circuit verification.
