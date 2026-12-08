---
name: run-e2e
description: >-
  Run a live end-to-end (E2E) verification of Hatchery's unified 11-node linear
  OpenSpec dev-flow DAG (Linear -> propose-and-review [Proposal PR] ->
  design-and-review [Design PR] -> specs-and-tasks -> open-pr -> apply-change
  -> code-review [multi-agent sandbox review posted to PR] -> ci-and-fix ->
  pr-review -> archive-change -> conclude -> Linear Done) and report all live
  run/PR/artifact outputs. Use whenever the user invokes /run-e2e (with or
  without an optional steering prompt) or asks to run a live end-to-end test of
  Hatchery dev-flow.
---

# Run Hatchery Live End-to-End Test (`/run-e2e`)

Executes a real end-to-end `dev-flow` run through Linear, Hatchet (`homedesktop`), Firecracker (and optionally `com.hatchery.ios-worker`), and Forgejo/GitHub, driving the human PR review gates and presenting a complete walkthrough of every generated OpenSpec artifact, PR, CI check, and sub-flow run.

## Invocation & Steering Prompt

```text
/run-e2e [optional steering prompt]
```

Interpret any text passed after `/run-e2e` as **run-specific steering**:
- **Feature / task steering** (e.g., `/run-e2e add a Clamp helper to calc`): Use the requested feature as the Linear issue title and description. If no feature is specified, inspect the target repository's current files first and pick a small, self-contained, deterministic feature not yet implemented (with clear edge cases for specs and unit tests).
- **Target project steering** (e.g., `/run-e2e on ios` or `/run-e2e hatchery-ios-test ...`): Route to Linear project `hatchery-ios-test` (`sachin/hatchery-ios-test`, `code_runner=macos`, `ci_mode=local`). Otherwise default to Linear project **`hatchery-test`** (team `SAC`, Forgejo repo `sachin/hatchery-test`).
- **Review gate steering** (e.g., `/run-e2e request changes on the proposal PR once before approving` or `/run-e2e pause at PR review so I can click approve myself`): Exercise `REQUEST_CHANGES` / `@hatchery-bot` revision rounds or stop at a specified PR gate for manual user review when asked. By default (when unsteered), inspect each opened PR (`[Proposal]`, `[Design]`, and Code PR) and submit an `APPROVED` review as `sachin` once verified so the full flow runs to `Done`.

## Execution Procedure

### 1. Pre-Flight Check
Verify the runtime services on `homedesktop` (and `com.hatchery.ios-worker` on macOS if testing iOS) are active:
```bash
ssh homedesktop 'systemctl is-active hatchery.service hatchery-linear.service hatchery-runner.service'
```
Inspect the target repository on Forgejo (`https://homedesktop.tailde98db.ts.net:8460/api/v1/repos/<owner>/<repo>/contents`) using the user's Keychain token (`security find-generic-password -s forgejo-token -a "$USER" -w` or `-s forgejo`, never printing the token) so the chosen issue builds cleanly on current `main`.

### 2. Create & Trigger the Linear Issue
1. Use the `linear` MCP `save_issue` tool to create the issue in **`Backlog`** (`team: "SAC"`, `project: "<hatchery-test|hatchery-ios-test>"`, `state: "Backlog"`) with a clear title and Markdown description.
2. Call `save_issue` a second time to transition `state` from `"Backlog"` to **`"Todo"`**.
3. Confirm `hatchery-linear.service` received the webhook and triggered `dev-flow` (`sudo journalctl -u hatchery-linear.service -n 20 --no-pager` on `homedesktop` or Hatchet MCP `get_run`), capturing the parent **`dev-flow` Run ID**.

### 3. Monitor & Drive the Gates (Use `schedule` Timers — Never Shell `sleep`)
Agent steps inside Firecracker typically take 30–90 seconds per stage. Use the `schedule` tool (`DurationSeconds: 45`–`60`) between checks instead of shell `sleep`.

At each human PR gate (`WaitForHuman: true`):
1. **`[Proposal]` PR Gate (`dev-flow` → `propose-and-review`):**
   - Wait until Linear moves to `Plan Review` and `[Proposal] <ISSUE-ID>: ...` opens on Forgejo.
   - Fetch and inspect `openspec/changes/<change-id>/proposal.md` on the PR branch.
   - Submit the review via Forgejo API (`POST /api/v1/repos/<owner>/<repo>/pulls/<num>/reviews` with `{"event":"APPROVED","body":"LGTM — proposal approved."}`, or `"REQUEST_CHANGES"` first if steered to test revisions) and confirm Hatchery auto-merges `[Proposal]` into `BaseBranch`.
2. **`[Design]` PR Gate (`dev-flow` → `design-and-review`):**
   - Wait until `[Design] <ISSUE-ID>: ...` opens and Linear returns to `Plan Review`.
   - Fetch and inspect `openspec/changes/<change-id>/design.md` on the PR branch.
   - Submit `APPROVED` (or steered feedback) and confirm Hatchery auto-merges `[Design]` into `BaseBranch`.
3. **Automated `specs-and-tasks` → `open-pr` → `apply-change` → `code-review` → `ci-and-fix`:**
   - No human action needed while `specs-and-tasks` generates `specs/**` + `tasks.md` (`openspec validate --strict`), `open-pr` opens the Draft Code PR, `apply-change` implements `tasks.md` and pushes the initial patch (keeping `openspec/changes/<change-id>/` active on the Code PR branch), `code-review` runs the sandboxed multi-agent review and posts its consolidated review + inline findings onto the PR (auto-looping `implement → push → code-review` if revisions are needed), and `ci-and-fix` waits for green CI and marks the Code PR ready (`PR Review` in Linear).
   - If the run escalates to `Needs Human` (e.g. expired `agy` OAuth token), report immediately to the user (`./deploy/sync-agy-oauth.sh` + `/resume auth`).
4. **Code PR Gate (`pr-review`) → `archive-change` → `conclude` → `Done`:**
   - Inspect the ready Code PR diff (implementation, tests, and active unarchived `openspec/changes/<change-id>/{specs,tasks.md}`).
   - Unless steered to pause for manual approval, submit `APPROVED` on the Code PR, confirm Hatchery auto-merges it, and wait for `archive-change` (syncing `openspec/specs/` and moving `openspec/changes/<change-id>/` into `openspec/changes/archive/YYYY-MM-DD-<change-id>/` on `BaseBranch`) and `conclude` (zero-VM pure-Go completion report, with repository compounding decoupled to `compound-flow`) to finish and move the Linear issue to **`Done`**.

### 4. Final Report to User
Present a concise, structured walkthrough containing:
- **Links table**: Linear issue, Hatchet `dev-flow` run URL (`https://homedesktop.tailde98db.ts.net:8450/tenants/707d0855-80ab-4e1f-a156-f1c4546cbf52/runs/<run-id>`), `[Proposal]` PR URL, `[Design]` PR URL, and Code PR URL.
- **Artifact excerpts / highlights**: Key sections generated in `proposal.md`, `design.md`, delta/synced `openspec/specs/<capability>/spec.md`, checked-off `tasks.md`, the automated `code-review` findings posted onto the Code PR, CI outcome, and the final `conclude` report posted to Linear.
