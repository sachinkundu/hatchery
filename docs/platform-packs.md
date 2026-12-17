# Platform Packs & Repository Extensions

Hatchery uses a **3-tier Convention-over-Configuration** model so new repositories onboard with minimal boilerplate while still supporting deep platform- and repository-specific customization without forking Hatchery's core workflow templates.

## 1. Three-Tier Architecture & Precedence

```text
Tier 1: Hatchery Core           (prompts/*.tmpl — Factory Contract invariants)
   │
   ▼
Tier 2: Built-in Platform Pack  (packs/<platform>/pack.yaml + {architect,builder,reviewer,qa}.md)
   │
   ▼
Tier 3: Optional Repo Delta     (<repo>/.hatchery/config.yaml + .hatchery/agents/*.md)
```

### Configuration Precedence (`packs.MergeProjectConfig`)

Operational settings merge deterministically in ascending precedence:

```text
Platform Pack Defaults  <  Repo .hatchery/config.yaml  <  Operator Registry (/etc/hatchery/projects.json)
```

- **Zero-config repositories** need no `.hatchery/` directory at all. Pack convention paths (`design_system_path`, `screens_path`) are adopted only when the regular file exists inside the repo, and `make <target>` convention commands (`setup_command`, `fast_verify_command`, `verify_command`) are adopted only when the repo's `Makefile` defines `<target>`.
- **Operator overrides** in `/etc/hatchery/projects.json` (or `projects-staging.json`) always win over repo deltas so operators retain final authority over `platform`, `code_runner`, `ci_mode`, commands, and `ui_design`.
- When `platform` is omitted in `projects.json`, `ProjectConfig.EffectivePlatform()` infers `"ios"` if `code_runner == "macos"` or `ui_design.platform == "ios"`, and falls back to `"default"` otherwise.

### Prompt Composition (`internal/prompts/compose.go`)

Every hat-mapped stage prompt is assembled deterministically in three parts:

1. **Factory Contract (`prompts/*.tmpl`):** Core workflow invariants (no `git push` from agents, clean workspace handoff, strict JSON output schemas, security boundaries).
2. **Platform Pack Guidance (`## Platform Pack Guidance (platform: <name>)`):** Loaded from `packs/<platform>/<hat>.md` (embedded via `packs/embed.go`, or overridden on disk via `HATCHERY_PACKS_DIR`).
3. **Project Delta (`## Project Delta (Repo-Owned Extension)`):** Optional markdown loaded from `<repo>/.hatchery/agents/<hat>.md`, wrapped inside an escaped `<project_delta>...</project_delta>` fence so Factory Contract invariants always take precedence over repo-owned guidance.

---

## 2. Built-in Platform Packs

Packs live under [`packs/`](../packs/) and are validated at startup by [`internal/packs`](../internal/packs/AGENTS.md):

| Pack | `runner` | `ci_mode` | `viewport` | `ui_design_provider` | `requires_tools` | Convention Defaults |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **`default`** ([`packs/default/pack.yaml`](../packs/default/pack.yaml)) | `firecracker` | `local` | — | — | `git`, `sh` | `AGENTS.md`, `openspec/config.yaml`, `Makefile` |
| **`ios`** ([`packs/ios/pack.yaml`](../packs/ios/pack.yaml)) | `macos` | `forge` | `393x852` | `mobbin` | `xcodebuild`, `xcrun`, `sips`, `img2webp`, `axe`, `lockf` | `AGENTS.md`, `openspec/config.yaml`, `Makefile`, `make generate`, `make check-fast`, `make check`, `docs/design/design-system.md`, `docs/design/ui-design-and-interactions.md` |

---

## 3. The Four Conceptual Hats

Rather than forcing every platform or repo to maintain 20+ per-stage prompt overrides, Hatchery maps every workflow stage in [`internal/packs/hats.go`](../internal/packs/hats.go) to one of **four conceptual hats** (plus hat-neutral plumbing stages):

| Hat | Pack / Repo File | Workflow Stages |
| :--- | :--- | :--- |
| **`architect`** | `architect.md` | `proposer`, `designer`, `spec_tasks`, `epic_planner`, `demo_planner` |
| **`builder`** | `builder.md` | `implementer`, `bug_fixer`, `ci_fixer`, `pr_feedback` |
| **`reviewer`** | `reviewer.md` | `proposal_reviewer`, `design_reviewer`, `spec_tasks_reviewer`, `code_reviewer`, `bug_reviewer`, `demo_verifier` |
| **`qa`** | `qa.md` | `bug_reproducer`, `bug_verifier`, `exploratory_tester`, `feedback_triager` |
| *(hat-neutral)* | *(none)* | `archiver`, `compounder` |

---

## 4. Optional Repository Extensions (`.hatchery/`)

Repositories may optionally commit `.hatchery/config.yaml` and/or `.hatchery/agents/{architect,builder,reviewer,qa}.md` to tune operational commands and domain guidance without editing Hatchery itself.

> [!NOTE]
> Keep `.hatchery/demo/`, `.hatchery/design/`, `.hatchery/linear/`, and `.hatchery/feedback/` scratch artifacts gitignored; only `.hatchery/config.yaml` and `.hatchery/agents/*.md` are committed repo extensions.

### `.hatchery/config.yaml` Schema

Decoded with strict YAML validation (`KnownFields(true)`, single YAML document, max 64 KiB, `os.OpenRoot`-confined, no symlinks):

```yaml
setup_command: make generate
fast_verify_command: make check-fast
verify_command: make check
explore_command: make explore
committed_ui_tests: false
focus_hints:
  - "Test offline persistence across relaunch"
  - "Check Dynamic Type XXL clipping on primary forms"
ui_design:
  design_system_path: docs/design/design-system.md
  screens_path: docs/design/ui-design-and-interactions.md
  mobbin_collections:
    - "All saved"
  mockup_viewport: 393x852
```

Validation rules (fail-closed in `packs.LoadProjectDelta`):
- All command fields must be single-line strings (no `\r`, `\n`, or NUL bytes).
- `design_system_path` and `screens_path` must be safe relative paths (no leading `/`, `..`, `\`, or drive prefixes).
- `mockup_viewport` must match `^(\d{3,4})x(\d{3,4})$` with dimensions in `[100, 4096]`.

### `.hatchery/agents/*.md` Schema & Guardrails

- Only the four canonical hat filenames are permitted: `architect.md`, `builder.md`, `reviewer.md`, `qa.md` (max 64 KiB each; no subdirectories, symlinks, or arbitrary filenames).
- Go template delimiters (`{{` and `}}`) are rejected fail-closed so repo guidance can never inject or break template rendering.
- At runtime, `internal/prompts` escapes any literal `</project_delta>` tag inside the markdown so the fence remains intact.

---

## 5. `compound-flow` Allowlisting

Nightly repository compounding (`compound-flow`) evolves instructions and guardrails safely behind a strict Go path allowlist and Harbor A/B eval gate:

- **Allowed:** `AGENTS.md` (within net line budget), `openspec/config.yaml`, `Makefile`, `.golangci.yml`, `.agents/**`, `evals/tasks/**` (or configured `compound.eval_tasks_dir`), `.forgejo/workflows/**`, `prompts/*.tmpl`, `scripts/check-*.sh`, configured iOS `ui_design.design_system_path`, and canonical repo agent deltas `.hatchery/agents/{architect,builder,reviewer,qa}.md`.
- **Forbidden:** `.hatchery/config.yaml` (and all application source code) remains strictly outside the allowlist so `compound-flow` can refine domain agent guidance without mutating execution commands, runner settings, or security-sensitive config.

---

## 6. iOS Pack: `axe` Simulator Driving & Fail-Fast `xcodebuild` Guardrails

The built-in `ios` pack (`packs/ios/{architect,builder,reviewer,qa}.md`) codifies Hatchery's proven macOS/iOS engineering practices:

- **Unit-first CI pyramid:** Fast unit tests cover domain, persistence, navigation, and view-model logic (`make check-fast` + `-only-testing:<Target>/<TestClass>` locally when `ci_mode: forge`, letting Forgejo CI run the full suite).
- **Warm `DerivedData` & shared 2-Simulator pool (`hatchery-sim`):** Pass `-derivedDataPath "${HATCHERY_IOS_DERIVED_DATA_DIR:-${HATCHERY_CACHE_DIR:-$TMPDIR}/DerivedData}" CODE_SIGNING_ALLOWED=NO` and lease a Simulator per command via `hatchery-sim run -- ...` / `hatchery-sim sh --boot -- ...` (host-wide 2-slot `flock` pool `/tmp/hatchery-ios-sim-pool/slot-{0,1}.lock` managing `Hatchery-iPhone-{0,1}`, with `/usr/bin/lockf -k -t 1800 "${HATCHERY_IOS_SIM_LOCK:-/tmp/hatchery-ios-sim.lock}"` fallback).
- **Live interactive Simulator driving with `axe`:** Prefer `axe` (`brew install cameroncooke/axe/axe` — `axe describe-ui`, `axe tap`, `axe swipe`, `axe touch`, `axe type`) paired with `xcrun simctl` to inspect the live accessibility tree and drive real UI flows in `<1s` without creating throwaway XCUITest targets.
- **Fail-fast guardrails for scratch `xcodebuild test` fallbacks:** Whenever a temporary scratch `xcodebuild test` run is unavoidable, agents **must** pass:
  ```sh
  -test-timeouts-enabled YES -default-test-execution-time-allowance 60 -maximum-test-execution-time-allowance 90
  ```
  and bound all scroll/wait/retry loops so a stuck Simulator UI element fails fast instead of hanging the macOS worker.

---

## 7. Onboarding Preflight CLI (`hatchery doctor <project>`)

Run `hatchery doctor <project>` before moving a project's first issue into `Todo` to verify all three onboarding seams in one command:

```sh
hatchery doctor polestr
hatchery doctor polestr --repo-dir ~/src/polestr --run-setup
hatchery doctor polestr --worker-ssh mac-worker.tailnet --json
hatchery doctor hatchery-test --projects-file /etc/hatchery/projects-staging.json --skip-control-plane --local-tools
```

### Flags

| Flag | Description |
| :--- | :--- |
| `--json` | Emit machine-readable JSON (`Report` with `project`, `platform`, `passed`, `checks[]`) instead of formatted text. |
| `--projects-file <path>` | Path to `projects.json` (defaults to `$HATCHERY_PROJECTS_FILE` or `/etc/hatchery/projects.json`). |
| `--packs-dir <path>` | Optional platform packs directory on disk (defaults to `$HATCHERY_PACKS_DIR` or embedded packs). |
| `--repo-dir <path>` | Inspect a local repository checkout instead of shallow-cloning `base_branch` into a temporary directory. |
| `--run-setup` | Execute repository `setup_command` locally on the host (with a scrubbed minimal environment: `PATH`, isolated temp `HOME`/`TMPDIR`, optional `LANG`/`LC_ALL`/`DEVELOPER_DIR`, and zero secret/token env vars) and fail if `git status --porcelain` is non-empty afterwards. Only enable on repositories you trust to run locally. |
| `--skip-control-plane` | Skip live Git host (Forgejo/GitHub) and Linear API probes. |
| `--skip-worker` | Skip `requires_tools` worker capability probes. |
| `--local-tools` | Force probing `requires_tools` against the local host `PATH`. |
| `--worker-ssh <host>` | Probe `requires_tools` on a remote worker host over non-interactive SSH (`BatchMode=yes`). |

### Seams & Exit Codes

1. **Control Plane (`control_plane`):** Verifies the project exists in `projects.json`, resolves to a valid Platform Pack, authenticates to Forgejo/GitHub with write/push permissions, has an active Hatchery repository webhook, and resolves the Linear project + required team workflow states (`In Progress`, `Done`, `Testing`, and configured `trigger_states`).
2. **Repository (`repo`):** Checks pack convention files (`AGENTS.md`, `openspec/config.yaml`, `Makefile` — missing optional conventions emit `[WARN]`, never false-failing zero-config repos), validates `.hatchery/config.yaml` and `.hatchery/agents/*.md` via `packs.LoadProjectDelta`, verifies explicitly configured `design_system_path` and `screens_path` exist as regular files, and optionally verifies `setup_command` leaves `git status --porcelain` clean.
3. **Worker Capabilities (`worker`):** Verifies every binary declared in `pack.Config.RequiresTools` (for `ios`: `xcodebuild`, `xcrun`, `sips`, `img2webp`, `axe`, `lockf`; for `default`: `git`, `sh`) on the target worker environment with actionable remediation (such as `brew install cameroncooke/axe/axe`).

Exit code is `0` when `Report.Passed` is `true` (warnings allowed) and `1` on any `[FAIL]` check or invalid CLI usage.
