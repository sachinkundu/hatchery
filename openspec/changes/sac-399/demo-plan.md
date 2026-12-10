# Demo Plan — SAC-399: `dev-flow` `open-wip-pr` handoff + Linear Draft PR link

## End-User Proof Goal

A reviewer must see, without reading code, that (1) the `dev-flow` pipeline now shows a node called **`open-wip-pr`** (not `open-pr`) between `plan-demo` and `apply-change`, while `bug-flow` still shows its own post-fix `open-pr`; and (2) when that node opens the `WIP:` Draft PR, the Linear issue moves to **In Progress** with a single **Hatchery**-attributed comment containing the clickable Draft PR link, so a human can follow implementation commits live. The reviewer must also see that odd situations (no PR number, no Linear configured, forge/Linear failures) behave sensibly: no `#0`, no crash, and no half-finished Linear updates.

## Executable Demo Script (`.hatchery/demo/run.sh`)

`run.sh` MUST be POSIX `sh`, start with `set -eu`, `cd` to the repository root, and run from scratch with no network, Hatchet server, Forgejo, Linear, or Firecracker. It drives the **real compiled `devflow.go` code** (`buildDevFlow`, `handleOpenWIPPR`, `formatOpenWIPPRComment`, `rt.moveLinear`, `handleBugOpenPR`). Only the outer services (microVM sandbox, Forgejo, Linear GraphQL) are replaced by the repository's existing in-memory recorders (`fakeSandboxRunner`, `fakeForgeProvider`, `fakeLinearClient`, `fakeDurableContext`). Nothing is echoed or hard-coded: every output line is printed from the values the real handler produced or the recorders captured.

**Harness build (keeps repository source clean).** Package `main` cannot be imported, so the harness is a demo-only Go test file that lives in `.hatchery/demo/harness/demo_open_wip_pr_test.go` (git-ignored via `.hatchery/`) and is overlaid onto the package at compile time without touching the tree:

1. `mkdir -p .hatchery/demo/bin .hatchery/demo/assets .hatchery/demo/out`.
2. Write `.hatchery/demo/out/overlay.json` with `{"Replace": {"<abs repo root>/zz_demo_harness_test.go": "<abs repo root>/.hatchery/demo/harness/demo_open_wip_pr_test.go"}}`.
3. `go test -c -overlay .hatchery/demo/out/overlay.json -o .hatchery/demo/bin/devflow-demo.test .` (a compiled binary inside `.hatchery/demo/bin/`; no file is added to the repo).
4. Each scenario runs `HATCHERY_DEMO_SCENARIO=<name> .hatchery/demo/bin/devflow-demo.test -test.run '^TestDemoScenario$'`. The harness test reads the env var, prints a transcript to stdout, self-checks the expectations below, and ends with `os.Exit(0)` on success or prints `DEMO FAILED: <reason>` and `os.Exit(1)` on mismatch (so no Go `PASS`/`ok` lines appear in captures).

Every scenario builds a `devFlowState` for issue `SAC-399` (repo `sachin/hatchery`, branch `hatchery/sac-399`, base `main`, `WorkspaceJobID` from a prior `plan-demo` fake) and calls `handleOpenWIPPR` with a `fakeDurableContext` whose `parentState` is that state. Transcript lines are plain, human-readable key/value output (`stage:`, `draft PR:`, `linear move:`, `comment persona:`, `comment body:`, `trace:`).

| Scenario (`HATCHERY_DEMO_SCENARIO`) | Realistic input | Expected observable output (asserted by the harness) |
| --- | --- | --- |
| `dag` | Build the real `dev-flow` DAG via `buildDevFlow(newTestHatchetClient, devFlowRuntime{})` and the `bug-flow` open-PR path via `registerBugFlow`/`handleBugOpenPR` with the same recorders. | Prints the 12 `dev-flow` node names in order (`intake` … `conclude`) with `open-wip-pr` at position 6 directly after `plan-demo` and before `apply-change`; prints `open-pr in dev-flow: absent`. Prints `bug-flow open-pr node: unchanged (sandbox stage "open-pr")`. |
| `happy-path` | Forge fake returns PR number `42`, URL `https://forgejo.local/sachin/hatchery/pulls/42`; Linear fake configured. | Sandbox stage `open-wip-pr` cycle 1 (job id `job-open-wip-pr-1`) that resumes the planning workspace; Draft PR created with `Draft=true`, title `SAC-399: …` shown as `WIP: SAC-399: …`; exactly **one** Linear move to `In Progress` with persona `Hatchery` and body `WIP Draft PR #42 opened (follow implementation commits live): https://forgejo.local/sachin/hatchery/pulls/42`; trace `open-wip-pr:https://forgejo.local/sachin/hatchery/pulls/42`, `linear:In Progress`; summary line `Linear comments posted: 1`. |
| `no-pr-number` | Forge fake returns number `0`, URL `https://forgejo.local/sachin/hatchery/pulls/pending`. | Comment body is `WIP Draft PR opened (follow implementation commits live): https://forgejo.local/sachin/hatchery/pulls/pending`; harness asserts the body does not contain `#0`. |
| `no-linear` | `rt.linear == nil` (worker without Linear credentials), PR number `42`. | Handler returns no error; transcript prints `linear: not configured (logged locally)`, trace still contains `open-wip-pr:<url>` and `linear:In Progress`; no comment recorded. |
| `fail-closed` | Run three sub-cases: (a) forge `CreateDraftPR` returns an error, (b) sandbox push returns an error, (c) forge succeeds but Linear `MoveAndComment` returns an error. | Each prints the returned error, all starting with `open-wip-pr: ` (`create draft PR`, `push branch hatchery/sac-399`, `move issue to In Progress`). (a)/(b): `linear moves: 0`, no comment. (c): Draft PR was created, trace does **not** contain `linear:In Progress`. |

After all scenarios, `run.sh` MUST:

- Capture each scenario's transcript into `.hatchery/demo/out/<scenario>.txt` and exit non-zero if any scenario exits non-zero (`DEMO FAILED`).
- `grep -q` the key lines above in the captured transcripts (node `open-wip-pr`, `In Progress`, persona `Hatchery`, `/pulls/42`, `open-wip-pr: ` error prefix) as a second, independent assertion layer.
- Produce all captures listed below and finish with `git status --porcelain` verified identical before and after (no stray files, since `.hatchery/` is git-ignored and the overlay adds nothing to the tree). Re-running `sh .hatchery/demo/run.sh` MUST be idempotent.

Out of scope for `run.sh` (cannot run in the sandbox): the post-merge Staging E2E on `hatchery-test` and `deploy/promote-prod.sh`; these are tracked in `tasks.md` workflow follow-up.

## Required Visual Captures (`.hatchery/demo/assets/`, max 5 assets)

All captured with `termshot` against the compiled harness (`B=.hatchery/demo/bin/devflow-demo.test`), each running the real binary rather than `cat`-ing a file:

1. `dag-open-wip-pr.png` — `termshot --title "dev-flow DAG: open-wip-pr replaces open-pr (bug-flow unchanged)" --out .hatchery/demo/assets/dag-open-wip-pr.png -- env HATCHERY_DEMO_SCENARIO=dag $B -test.run '^TestDemoScenario$'`. Shows the 12 ordered node names with `open-wip-pr` at slot 6, `open-pr` absent, and bug-flow's `open-pr` intact.
2. `linear-wip-draft-pr-comment.png` — `termshot --title "Linear: In Progress + Hatchery Draft PR link" --out .hatchery/demo/assets/linear-wip-draft-pr-comment.png -- env HATCHERY_DEMO_SCENARIO=happy-path $B -test.run '^TestDemoScenario$'`. The hero capture: sandbox stage `open-wip-pr`, `WIP:` Draft PR, one `Hatchery` comment with the PR #42 URL, trace entries.
3. `edge-no-pr-number.png` — same pattern with `HATCHERY_DEMO_SCENARIO=no-pr-number`, titled `"Edge case: no PR number -> no #0"`. Shows the comment reads `WIP Draft PR opened …` with no `#0`.
4. `edge-no-linear.png` — same pattern with `HATCHERY_DEMO_SCENARIO=no-linear`, titled `"Edge case: Linear not configured -> completes cleanly"`.
5. `fail-closed-errors.png` — same pattern with `HATCHERY_DEMO_SCENARIO=fail-closed`, titled `"Failures stay fail-closed with open-wip-pr: prefix"`, adding `--allow-error` for safety even though the harness exits 0 when the failures match expectations. Shows all three `open-wip-pr: …` errors and zero premature Linear updates.

## PR Walkthrough Contract (`.hatchery/demo/demo.md`)

Concise, human-facing Markdown (about one screen) written for a product reviewer. Required structure:

1. **Title and one-line outcome** (e.g., "`dev-flow` now announces its Draft PR on Linear").
2. **Section "The pipeline step is renamed"** with `![dev-flow DAG shows open-wip-pr in slot 6; bug-flow keeps open-pr](assets/dag-open-wip-pr.png)` and 1–2 sentences.
3. **Section "Linear shows where to follow the work"** with `![Linear moves to In Progress with a Hatchery comment linking the WIP Draft PR](assets/linear-wip-draft-pr-comment.png)` and a sentence that the link appears once, before implementation begins.
4. **Section "Edge cases behave sensibly"** with `![No PR number omits #0](assets/edge-no-pr-number.png)`, `![Missing Linear config completes cleanly](assets/edge-no-linear.png)`, and `![Failures are prefixed and leave Linear untouched](assets/fail-closed-errors.png)`, each with a one-sentence caption.
5. **Section "Still to happen after merge"** (two bullets max): Staging E2E on `hatchery-test` showing `open-wip-pr` in the Hatchet run and the Draft PR link on Linear, then drain-gated `deploy/promote-prod.sh`.

All five assets MUST be referenced via relative `![Caption](assets/<slug>.png)` links, and every referenced file MUST exist. `demo.md` MUST NOT contain unit test counts or runner output (`go test`, `swift test`, `pytest`, "N tests passed", `PASS`/`ok` lines), `make check` / CI / linter / SonarQube claims, coverage numbers, or file-by-file implementation changelogs; CI already enforces those. It MUST NOT expose credentials or tokens.
