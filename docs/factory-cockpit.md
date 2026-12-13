# On-Demand Factory Cockpit (`hatchery-ui`), Live Sandbox Stream Bridge & Instrument Motion

> **Tracking Ticket:** [SAC-419](https://linear.app/sachinkundu/issue/SAC-419/epic-on-demand-factory-cockpit-hatchery-ui-live-sandbox-stream-bridge) (`hatchery` · `P-SAC-14`)
>
> **Approved Visual Blueprint:** [`docs/designs/factory-cockpit/cockpit-blueprint.html`](designs/factory-cockpit/cockpit-blueprint.html) (Light & Dark Technical Blueprint with live theme switch and Instrument Motion CSS primitives; Superdesign canvas: [Light v3](https://p.superdesign.dev/draft/c81d1a3a-f605-4d28-b04f-0e31a04a78ec) · [Dark](https://p.superdesign.dev/draft/c18dee78-d28a-4f9c-969c-962b07519355))

This document specifies Hatchery's on-demand **Factory Cockpit** (`cmd/hatchery-ui` — read-only for teammates, with a dedicated **Settings** workspace and `Models` tab that is inspectable read-only for teammates and editable for allowlisted Tailscale admins), the **live sandbox stream bridge** (`sandbox.go`, `cmd/hatchery-macos`, `internal/trajectory`, Hatchet Durable Streams), the **self-contained Factory domain abstraction**, and the **Technical Instrument Motion** visual-accent system. See also [`docs/model-routing-and-opencode.md`](model-routing-and-opencode.md) for the shared `internal/models` catalog and dual-runner (`agy` + `opencode`) architecture.

---

## Problem Statement

1. **Multi-VM inner loops look frozen for 15+ minutes:** A single Hatchet DAG task such as `design-and-review` (`devflow_plan.go`) orchestrates branch sync, multiple draft and adversary review microVMs, PR creation, and human PR review waiting. Inside Firecracker, `hatchery-guest` already flushes redacted `agy --output-format stream-json` NDJSON to `/dev/vdc` every `2s` and `hatchery-runner` copies deltas into `<job>/stdout.log` every `500ms` (serving `GET /jobs/{id}/artifacts/stdout.log` via `http.ServeContent` with native HTTP `Range` support). Yet `sandboxPoller` (`sandbox.go`) logs only a byte-count heartbeat once every `5m` and parses trajectories only after VM exit.
2. **Single-slot VM queueing looks identical to a hang:** Both Linux Firecracker (`/run/hatchery-runner.sock`) and macOS (`software-factory-worker-ios`) serialize execution per slot. When a second workflow run queues behind an active microVM, Linear continues showing `Planning` or `In Progress` with no indication of queue position or wait duration.
3. **Factory users may not have access to Hatchet or Langfuse:** Engineers and teammates collaborating on repositories through Linear and Git PRs (Forgejo/GitHub) should never hit a dead end requiring an admin to inspect Hatchet task outputs or Langfuse OTLP traces to understand where work stands, why a phase took 15 minutes, or why a check failed.
4. **Linear must remain calm and uncluttered:** Live agent thoughts and tool invocations must **not** be dumped onto Linear issues. Agent visibility is strictly **on-demand (pull)** in the Factory Cockpit; Linear receives only clean state transitions and human-gate/escalation comments.

---

## End-to-End Target Architecture

```mermaid
flowchart LR
    subgraph SANDBOX["Execution Sandboxes"]
        FG["Firecracker Guest\n(flushes stream-json every 2s)"] -->|"500ms delta copy"| HR["hatchery-runner\n(stdout.log + HTTP Range)"]
        MAC["hatchery-macos\n(ios-sandbox-job)"]
    end

    HR -->|"2s Range tail"| WK["hatchery.service\n(sandboxPoller + StreamAccumulator)"]
    WK -->|"Publish cursor topic\ncockpit:run:<run-id>"| HDS["Hatchet Durable Streams\n(Prod & Staging Tenants)"]
    MAC -->|"Publish live semantic events"| HDS

    subgraph UI["cmd/hatchery-ui (127.0.0.1:8110 · Tailscale Serve)"]
        PROJ["internal/cockpit\nFactory Domain Projector\n(Phase Map · Slot Queue · Cost Rollup)"]
        HTTP["HTTP/SSE Server\n(Tailscale-User-Login Guard\n+ Embedded Blueprint Web App)"]
    end

    HDS -->|"Subscribe(cursor)"| PROJ
    PROJ --> HTTP
    HTTP -->|"Tailnet-only HTTPS\n(isolated from :8100 Funnel)"| USER["Operator / Teammate Browser\n(Light & Dark Blueprint)"]
```

---

## 1. Live Sandbox Stream Tailing, Semantic Events & Per-Model Cost Estimator

### Incremental `Range` Tailing (`sandbox.go`, `devflow_agy.go`, `cmd/hatchery-macos`)
- **Firecracker (`sandboxPoller` in `sandbox.go`):** Track `stdoutCursor int64` alongside existing `2s` status polling. Whenever `status.StdoutBytes > stdoutCursor`, issue `GET http://runner/jobs/{id}/artifacts/stdout.log` with `Range: bytes=<cursor>-` (bounded per poll chunk), advance `stdoutCursor` on complete UTF-8/NDJSON lines, and feed lines into `trajectory.StreamAccumulator`.
- **macOS (`cmd/hatchery-macos/main.go`):** Tap `outCapture` in `executeMacCommand` via an in-process line observer that feeds the same `trajectory.StreamAccumulator` and publishes live events to the parent workflow run's Hatchet Durable Stream topic while `cmd.Run()` runs.
- **Hatchet Durable Topic Streams (`hatchet v0.121.2` `client.Streams()`):** Publish typed JSON envelopes onto topic `cockpit:run:<workflow-run-id>`. Unlike ephemeral `ctx.PutStream`, Hatchet Durable Streams persist topic records with cursors — opening the Cockpit 15 minutes into a run replays the phase ledger and recent semantic entries immediately and transitions seamlessly into live SSE tailing.
- **Coarse Milestone Logs:** Continue emitting concise single-line phase/sub-step transitions via `ctx.Log` so Hatchet's native Logs tab also stays informative for operators.

### Redacted Semantic Event Model (Zero Raw Output Exposed)
`trajectory.StreamAccumulator` (`internal/trajectory`) auto-detects both `agy --output-format stream-json` and `opencode run --format json` NDJSON streams, reusing `trajectory.Sanitize` (including `MELIOUS_API_KEY` / `sk-mel-*` redaction) to emit compact, secret-scrubbed semantic events (`internal/cockpit/stream.go`) — **never** streaming raw `stdout.log` bytes to the Cockpit UI:

| Event Kind | Payload Summary | UI Rendering |
| --- | --- | --- |
| `FOCUS` | Short sanitized reasoning/intent summary for the active turn | Single-line entry in `LIVE ACTIVITY` |
| `READ` | Grouped read burst count + repo-relative basenames (`3 files: design.md, vm.go, ...`) | Single collapsed line in `LIVE ACTIVITY` |
| `EDIT` | Repo-relative path + net line diff (`+92 -18`) | Ledger subtitle / `LIVE ACTIVITY` line |
| `VERIFY` | Sanitized validation/test command (`openspec validate sac-345 --strict`, `make check`) + exit code & duration | `LIVE ACTIVITY` line; failing snippet surfaced inline on failure |
| `VERDICT` | Reviewer outcome (`approve` / `revise`) + structured findings list (severity, path, message) | Foldable `<details>` Adversary Feedback drawer |
| `STEP_STATE` | Phase, step title, state (`running` / `done` / `failed`), model ID, token counts, estimated USD cost | Updates Phase Ledger & Overview cost rollup |
| `HEARTBEAT` | `live` (`<15s`), `thinking` (`15s–60s` with healthy VM heartbeat), `stalled` (`>60s` without guest progress), or `queued` (`position`, `blocking_issue_id`) | Drives header/row status dot and motion cadence |

### Per-Model USD Cost Estimator (`internal/cockpit/cost.go`)
Because every Hatchery stage can run a different model and runner (`Proposer`, `Designer`, `DesignReviewer`, `Implementer`, `Reviewer`, `DemoVerifier` across `agy` Google AI Ultra and `opencode` Melious), the overview strip **never** displays a single misleading model name. Instead:
- Each completed or active ledger step carries its actual `model` ID and computed USD cost (derived from `TokenUsage` — input, output, thinking, and cache-read tokens — sourced directly from the shared `internal/models` pricing catalog covering Gemini 4, Claude 5.5, and Melious `glm-5.3`, `glm-5.3-flash`, `kimi-k2.7-code`, and `kimi-k2.6`, with safe fallback when a model is unlisted).
- The issue overview strip displays the **summed run cost** (`$0.38`) alongside quiet total tokens (`142K TOK`) and elapsed duration (`15M 42S`).

---

## 2. Self-Sufficiency & Factory Domain Abstraction Contract (`internal/cockpit`)

### The Self-Sufficiency Rule
A teammate with access **only** to **Linear**, **Git PRs (Forgejo/GitHub)**, and **Hatchery Cockpit** must never need Hatchet or Langfuse access to understand where work stands, why a phase took 15+ minutes, or why a step failed.

- **Own inside the Cockpit:**
  - **4-Column Dispatch Floor, Unnumbered Sections & Workflow Badges:** `Needs You` (human PR gates and `Needs Human` escalations pinned at top; automatically hidden when 0 items are waiting), `Failed` (unresolved failed workflow runs displayed prominently and unfolded immediately below `Needs You` with a `3px` Coral left bar and failure summary, automatically suppressing older failures once a newer non-cancelled run for the same `(repo, issue_id, workflow)` is active, completed, or failed; automatically hidden when 0 failed runs exist — never folded into `Recently Completed`), `Active & Queued` (4-column table: `ID & Repo | Work Item | Current Status | Heartbeat`, folding just the active/target phase name into `Current Status` for multi-phase workflows — `PHASE · status` for active runs and `QUEUED #N · BEHIND <ISSUE-ID> FOR <PHASE>` for queued runs, while single-phase flows omit redundant phase labels), and `Recently Completed` (succeeded and cancelled runs only — auto-folded by default, capped at the top 20 items inside the fold with an inline outcome pill `IN TESTING` / `DONE` / `CANCELLED` and a `VIEW ALL COMPLETED` action opening the dedicated `Completed Runs` history view with `ALL` / `DONE` / `IN TESTING` / `CANCELLED` filters). Every row and inspection sheet displays an explicit workflow micro-badge (`DEV-FLOW`, `BUG-FLOW`, `EXPLORATORY-FLOW`, `COMPOUND-FLOW`, `TRIAGE`), and repo-level `exploratory-flow` runs without a Linear ticket display `QA SWEEP`.
  - **Strict Active-Only Live Streaming:** Only actively executing runs open `/api/v1/stream/runs/{id}` and display `LIVE ACTIVITY` with an active heartbeat dot; queued runs display static `ACTIVITY LOG · QUEUED FOR SLOT` (or `PRIOR PHASE ACTIVITY · QUEUED FOR SLOT`), and paused/completed/testing/failed runs display static `RECORDED ACTIVITY` with zero simulated streaming or breathing indicators.
  - **Clickable Full-Run Phase History (Unnumbered):**
    - Features (`dev-flow`): `Proposal` → `Design` → `Specs` → `Build` → `Final PR` (hiding plumbing tasks `setup-workspace`, `design-sync-base`, `archive-change`, `conclude`).
    - Bugfixes (`bug-flow`): `Reproduce` → `Fix` → `CI & Merge` → `Testing`.
    - Clicking any completed or active phase inspects that phase's ledger, adversary feedback, CI/demo results, and cost breakdown.
  - **Current Status Without Round-Count Clutter:** Omit `"Approved in 2 rounds"`, `"ADV. REVIEW 2/3"`, `"Round 1: 2 revisions"`, and `"2 ROUNDS"`. Show present-tense status only (`Reviewing design.md`, `Awaiting Design Approval`, `[Design] PR #18 open 24m`, `Queued #1 · Behind SAC-345`).
  - **Graceful Foldable Adversary Feedback:** Large multi-finding reviews render inside a native `<details>` disclosure (`Adversary Feedback · N findings addressed` + per-step model/cost) with a bounded `max-h-40 overflow-y-auto` scroll container so long critiques never push the active running step or `LIVE ACTIVITY` off screen.
  - **Self-Contained Failure & Demo Visibility:** Failing `openspec validate`, failing CI check summaries, `Needs Human` escalation reasons, and demo verification outcomes surface directly in the phase ledger.
- **External Links Strictly to Product Surfaces:**
  - Right-column sheet header shows the issue ID + workflow badge kicker row above the title and compact, uniform `22px` horizontal micro-links strictly for **Linear** and **Git PRs** (`Linear ↗`, `Proposal #41 ↗`, `Design #44 ↗` or dashed `Design —`, `Code #48 ↗` or dashed `Code —`) directly below the title. Zero primary links to Hatchet or Langfuse.
- **V1 Scope Boundary:** All authenticated Tailscale users can open the dedicated **Settings** view (`SETTINGS` header toggle + left navigation rail with `Models` tab) to inspect active model assignments in strict read-only mode (`READ-ONLY` badge, disabled controls, zero save actions). Allowlisted Tailscale admins (`HATCHERY_UI_ADMINS`, matched against `Tailscale-User-Login`) additionally get full read-write editing in `Settings → Models` to switch active profiles and per-role/per-project model overrides via atomic writes to `/var/lib/hatchery-config/models.json` (zero API keys or Git/Linear write secrets in `hatchery-ui`). Interactive agent steering (queueing notes, `cancel` + `workspace.ext4` + `agy --resume`) remains explicitly deferred to V2.

---

## 3. Service & Security Boundary (`cmd/hatchery-ui`)

| Dimension | `hatchery-linear.service` (`:8100`) | `hatchery-ui.service` (`:8110`) |
| --- | --- | --- |
| **Network Exposure** | Public **Tailscale Funnel** (`/webhooks/linear`, `/webhooks/github`, `/webhooks/feedback`) | Strictly **Tailscale Serve** at `https://homedesktop.tailde98db.ts.net:8462` (tailnet-only HTTPS, NEVER Funnel) |
| **Authentication** | HMAC-SHA256 webhook signatures | Fail-closed `Tailscale-User-Login` identity header (`HATCHERY_UI_ADMINS` gates `PUT /api/v1/admin/models` and `POST/DELETE /api/v1/admin/promote`; `--dev-local` opt-in strictly for `127.0.0.1` dev) |
| **Credentials** | Linear OAuth + webhook secrets + Hatchet dispatch tokens | Read-only Hatchet Prod/Staging tokens + `projects.json` / `projects-staging.json` + non-secret `StateDirectory=hatchery-config` (`models.json` RW) + `SupplementaryGroups=hatchery-vm` (`/run/hatchery-cd.sock` safe-point status & admin promotion trigger); zero API keys, OAuth, or Git/Linear write secrets |
| **Deployment** | Coupled to webhook bridge & `promote-prod.sh` | Independent `<1s` zero-drain restarts anytime via `deploy/deploy-ui.sh` while Production runs are mid-flight |

### HTTP & SSE API Surface (`cmd/hatchery-ui`)
- `GET /healthz` — process & Hatchet client readiness check.
- `GET /api/v1/floor?env=prod|staging&project=<repo>&q=<query>` — dispatch sections (`needs_you`, `failed`, `active_and_queued`, `recently_moved` for completed/cancelled runs only, excluding internal plumbing workflows `ios-sandbox-job`, `ios-read-log`, `sandbox-job`, and `epic-reconcile` at both the Hatchet `WorkflowIds` query layer and projection layer, reconciling active `RUNNING`/`QUEUED` child tasks via `only_tasks=true` — including branched/replayed durable steps on previously failed or `>24h` parent runs while scrubbing stale un-started `CANCELLED` downstream nodes — folding retained `cockpit:run:<id>` `phase_transition` gate & PR envelopes plus post-gate revision `ledger_step` unlatching with pinned structural retention across 500+ `activity`/`heartbeat` streams into in-flight runs, and attributing hybrid `code_runner: "macos"` OpenSpec planning tasks to `linux_vm`), worker slot occupancy (`linux_vm`, `macos_ios`), and full project catalog for the 100+ project combobox.
- `GET /api/v1/runs/{id}?env=prod|staging` — full clickable multi-phase ledger, uniform artifact links, overview cost/token rollup, per-step model/cost entries, and foldable adversary findings.
- `GET /api/v1/stream/floor?env=prod|staging` — Server-Sent Events pushing slot handoffs, floor status changes, and heartbeat ticks.
- `GET /api/v1/stream/runs/{id}?env=prod|staging&cursor=<n>` — cursor-resumable SSE bridged directly from Hatchet Durable Stream `cockpit:run:<id>` (honoring `Last-Event-ID` on reconnect).
- `GET /api/v1/models?env=prod|staging` — returns active profile, effective per-role models (`AGY` / `OPENCODE` runner badge, modality tags, per-1M token pricing), model catalog, `version`, and `is_admin` boolean for the current `Tailscale-User-Login`.
- `PUT /api/v1/admin/models?env=prod|staging` — admin-only (`403 Forbidden` unless `Tailscale-User-Login` matches `HATCHERY_UI_ADMINS` or `--dev-local` on `127.0.0.1`); validates modality guardrails (`demo_verifier` and `feedback_triager` require `image` input modality) and optimistic concurrency `version` (`409 Conflict` on stale writes), then atomically persists `/var/lib/hatchery-config/models.json` (`internal/models.SaveAtomic`) so the next workflow run picks up the new routing with zero restarts.
- `POST /api/v1/admin/promote` & `DELETE /api/v1/admin/promote` — admin-only (`403 Forbidden` for non-admin tailnet viewers); proxies safe-point drain-and-promote (`POST /promote-prod`) and drain cancellation (`POST /cancel-promote`) to `hatchery-cd` over `/run/hatchery-cd.sock`, while `FloorResponse.Promotion` exposes live read-only Staging/Production version, safe-point readiness, and queued webhook drain counts on `GET /api/v1/floor` and `/api/v1/stream/floor`.
- `GET /` — embedded static web application (`go:embed`, served with `Cache-Control: no-cache` on `.html`/`.js`/`.css` assets so zero-drain UI deployments take effect on reload without stale browser caching, with self-hosted/bundled fonts & CSS so the UI loads instantaneously on tailnet with zero runtime external CDN dependency).

---

## 4. Visual Design System — Light & Dark Technical Blueprint

Canonical HTML/CSS reference: [`docs/designs/factory-cockpit/cockpit-blueprint.html`](designs/factory-cockpit/cockpit-blueprint.html) (grounded in `mosaic-grid-architecture-style`: flat 2D technical blueprint, `0px–2px` border-radius, zero `box-shadow`, `1px` hairlines, `10px` L-shaped corner registration marks, and `3px` left-border status bars).

| Token | Light Blueprint (`:root`) | Dark Blueprint (`html.dark`) | Role |
| --- | --- | --- | --- |
| `--paper` | `#F7F7F5` | `#121311` | Primary canvas & dispatch background |
| `--surface` | `#FFFFFF` | `#191B18` | Elevated active inspection sheet & priority rows |
| `--subtle` | `#F9F9F8` | `#151714` | Row hover & folded disclosure well |
| `--ink` | `#1D1D1B` | `#EAEAE4` | Primary typography |
| `--muted` | `#5C5C57` | `#8E8E87` | Secondary technical metadata & timestamps |
| `--hairline` | `rgba(58, 58, 56, 0.20)` | `rgba(234, 234, 228, 0.13)` | `1px` grid & table dividers |
| `--forest-fill` | `#1A3C2B` | `#1F4732` | Brand mark, active phase tab, active tenant/theme pill |
| `--forest-text` | `#1A3C2B` | `#8AD8A6` | Active issue ID, live heartbeat text, diff additions |
| `--mint` | `#9EFFBF` | `#7EE0A3` | Active `8×8` live square & `3px` executing left bar |
| `--coral-bar` / `--coral-ink` | `#FF8C69` / `#8F2D14` | `#E57D5C` / `#FFA588` | Human gate left bar, stalled warning, diff deletions |
| `--gold-bar` / `--gold-ink` | `#F4D35E` / `#6B5300` | `#D9B94E` / `#E2C35A` | Queued VM slot left bar & `THINKING` cadence |
| `--stream-bg` | `#1D1D1B` | `#0E0F0D` | Inset `LIVE ACTIVITY` paper-tape panel |

### Layout & Component Invariants
- **4-Column Dispatch Floor (`ID & Repo | Work Item | Current Status | Heartbeat`):** Full multi-phase trails live in the right-column Inspection Sheet, keeping the Dispatch Floor to 4 breathable columns with a `272px` `Current Status` column. For multi-phase workflows, only the active/target phase label folds inline into `Current Status` (`PHASE · status` on active rows; `[QUEUED #N ...] FOR PHASE` on queued rows), while single-phase flows (`exploratory-flow`, `compound-flow`) omit redundant phase labels. `Failed` runs render prominently in their own unfolded section above `Active & Queued` with a `FAILED` chip, failure summary, and `3px` Coral left bar, while `Recently Completed` rows hold only succeeded and cancelled runs with the `IN TESTING` / `DONE` / `CANCELLED` pill inline before the summary.
- **Scalable 100+ Project Filtering & Collapsible Details Pane:** Single compact toolbar directly under the top header with a searchable `Project: All (N) ▾` combobox (type-ahead filtering + keyboard navigation), an inline `Filter issue or repo...` search input — **never** a horizontal row of per-project tabs — and a right-aligned `HIDE DETAILS` / `SHOW DETAILS` toggle (persisted in `localStorage`) so operators can collapse the right-hand Inspection Sheet for a full-width floor or completed-runs table and expand it on demand (or by clicking any row).
- **URL State Persistence, Explicit Selection & Brand Home Navigation:** Navigation state (`env`, `view` = floor/`completed`/`settings`, `tab=models`, `outcome`, `project`, `q`, `run`) syncs bidirectionally with the browser URL via `history.pushState`/`replaceState` and `popstate`, so refreshing or using Back/Forward preserves the exact tenant, view, settings tab, filters, and selected run. The right-hand Inspection Sheet stays cleanly on `No work item selected` until a row is explicitly clicked (or deep-linked via `?run=<id>`), never auto-selecting an item on floor load. Clicking the top-left `H | Hatchery | Factory Floor` brand lockup acts as a true Home button returning to the main floor for the current tenant, clearing active filters and selection without requiring a page reload.
- **Safe-Point Promotion & Drain Strip (`#promotion-banner`):** When Staging is ahead of Production (or a drain/promotion is active or failed), a flat `1px`-bordered `3px`-left-accent strip renders directly below the project filter toolbar across both `PROD` and `STAGING` Dispatch Floors (`STAGING READY`, `DRAINING FOR UPGRADE`, `PROMOTING TO PROD`, `PROMOTION FAILED`) showing `<prod_sha> → <staging_sha>`, live safe-point readiness or active drain blockers + held webhook count, and `HATCHERY_UI_ADMINS`-only `DRAIN & PROMOTE` / `CANCEL DRAIN` action buttons.
- **No Redundant Repo Label:** The right-column inspection sheet displays the issue ID (`SAC-345`) without repeating `"in <repo>"`.
- **Uniform `22px` Artifact Micro-Links:** Every chip in the artifact row (`Linear ↗`, `Proposal #41 ↗`, `Design —`, `Code —`) enforces fixed `height: 22px`, `inline-flex`, `items-center`, `leading-none`, `box-sizing: border-box`, and fixed `10×10` inline SVG arrows (no fallback Unicode checkmark glyphs that distort line-box height).
- **Single Status Indicator:** Exactly one `8×8` square dot precedes `LIVE · 1.8S AGO` (never paired with a second text square `■`).
- **Simple Persistent Theme Switch:** Flat `1px`-bordered `LIGHT | DARK` control in the top header persisted in `localStorage` with `prefers-color-scheme` initial fallback.
- **Dedicated Settings View (`SETTINGS` → `Models`):** A compact `1px`-bordered `SETTINGS` toggle button appears in the top header beside the VM slot pills and `LIGHT | DARK` switch for all authenticated sessions. Clicking opens a dedicated 2-column Swiss Blueprint workspace directly below the header (keeping `PROD | STAGING`, VM slot meters, `SETTINGS`, and `LIGHT | DARK` live) with a `228px` left navigation rail (`← BACK TO FLOOR · ESC` + active `Models` tab) and framed right-hand `Model Routing` panel:
  - Read-only inspection (`READ-ONLY` badge, disabled presets/dropdowns, `Read-only · Managed by HATCHERY_UI_ADMINS` footer) for non-admin teammates, and full read-write editing for `HATCHERY_UI_ADMINS`;
  - 1-click preset profile pills (`MELIOUS REVIEWS`, `ALL ULTRA`, `ALL MELIOUS`);
  - Per-role model dropdown matrix (`Planner`, `Plan Reviewer`, `Demo Planner`, `Implementer`, `Code / Bug Reviewer`, `Demo Verifier [VISION REQUIRED]`, `CI Fixer`, `Exploratory QA`, `Compounder`) displaying runner badge (`AGY` / `OPENCODE`), clean model-ID `<select>` options paired with aligned tabular per-1M pricing, and modality enforcement (text-only models like `melious/glm-5.3` disabled for `demo_verifier`, highlighting vision-capable `melious/glm-5.3-flash` / `ultra/gemini-4-carbon-high`);
  - Optional per-project override selector and explicit save confirmation with optimistic concurrency (`409` `Reload latest v`) feedback.

---

## 5. Technical Instrument Motion & Liveness Specification

Static design mockups cannot show liveness. Hatchery Cockpit uses a restrained **Technical Instrument Motion** language (inspired by precision avionics and Braun instrumentation — zero bouncy springs, zero neon glow, zero decorative loops) so an operator glancing from across the desk can tell instantly what is alive, thinking, queued, or stalled:

| # | Primitive | Spec & Timing | Scope & Invariants |
| --- | --- | --- | --- |
| **1** | **Active-Only Breathing** | `@keyframes instrumentBreathe`: `opacity: 1 → 0.42 → 1` over `2.8s cubic-bezier(0.4, 0, 0.2, 1) infinite` | Applied **strictly** to actively executing items: active row `3px` Mint left bar, active `8×8` Mint live dots, busy VM header dot, and `5×5` inner square of the active ledger step. `Needs You`, `Queued`, and `Recently Moved` rows remain **100% still** so active work pops effortlessly in peripheral vision. |
| **2** | **3-State Heartbeat Cadence** | `LIVE` (`<15s`): Mint `2.8s` breathe → `THINKING` (`15s–60s`, VM heartbeat healthy): `300ms` transition to Gold `4.2s ease-in-out` slow breathe (`THINKING · 34S`) → `STALLED` (`>60s` missed guest heartbeat / SSE drop): stops breathing, Coral `1.2s steps(2, end)` 3-cycle alert then steady Coral border (`STALLED · 68S`) | Reassures operators during long reasoning turns without crying wolf, while alerting cleanly on real stalls. |
| **3** | **Paper-Tape Stream Entry** | `@keyframes tapeSlideIn`: `translateY(4px) → 0`, `opacity: 0 → 1` (`160ms cubic-bezier(0.16, 1, 0.3, 1)`) + `600ms` subtle Mint wash (`14% → 0%`) | New `LIVE ACTIVITY` entries settle cleanly like a mechanical telemetry tape. Auto-scroll pins only within `32px` of bottom; scrolling up pauses auto-scroll and shows a flat hairline `[↓ Jump to live (N new)]` button. |
| **4** | **Step Completion & Slot Handoff** | Active step square → check circle morph (`180ms ease-out`); queued row claiming VM slot transitions `3px` left bar Gold → Mint breathing (`240ms ease-out`) | Makes queue advancement and phase completion legible at a glance without jarring layout jumps. |
| **5** | **Disclosure & Tabular Stability** | `<details>` chevron rotates `0deg → 90deg` (`150ms cubic-bezier(0.2, 0, 0, 1)`); all timers/costs enforce `font-variant-numeric: tabular-nums`; `$0.XX` increments trigger a `400ms` ink wash (`--forest-text → --ink`) | Eliminates horizontal digit jitter on ticking timers and makes cost increments quietly noticeable. |
| **6** | **Accessibility & CPU Discipline** | `@media (prefers-reduced-motion: reduce)` disables all infinite breathing and `translateY` transforms while retaining static color/shape states; compositor-only properties (`opacity`, `transform`) only | Zero layout thrash and `<0.1%` idle CPU/GPU when pinned open all day. |

---

## 6. Delivery Breakdown (`SAC-419`)

Work is decomposed in Linear under **[SAC-419](https://linear.app/sachinkundu/issue/SAC-419/epic-on-demand-factory-cockpit-hatchery-ui-live-sandbox-stream-bridge)** into 4 Features and 10 focused delivery slices (all initialized in `Backlog` so `hatchery-linear` never auto-triggers parent tickets):

1. **Feature 1 — Live Sandbox Stream Tailing, Incremental Semantic Parser & Per-Model Cost Estimator:**
   - `Slice 1.1`: Incremental `stream-json` (`agy` + `opencode`) semantic event accumulator, secret scrubber & shared `internal/models` per-model USD cost estimator (`internal/trajectory`, `internal/cockpit`).
   - `Slice 1.2`: `2s` HTTP `Range` `stdout.log` tailing & Hatchet Durable Stream publishing across Firecracker and macOS runners (`sandbox.go`, `devflow_agy.go`, `cmd/hatchery-macos`).
2. **Feature 2 — Self-Contained Factory Domain Projection & Cockpit Server (`cmd/hatchery-ui`):**
   - `Slice 2.1`: Factory domain projector, clickable phase/ledger mapper, slot-queue resolver & dual-tenant Prod/Staging reader (`internal/cockpit`).
   - `Slice 2.2`: `cmd/hatchery-ui` HTTP/SSE server on `127.0.0.1:8110` with fail-closed `Tailscale-User-Login` auth, cursor-resumable SSE streams, and `HATCHERY_UI_ADMINS`-gated `GET/PUT /api/v1/admin/models`.
3. **Feature 3 — Technical Blueprint Web UI, Light/Dark Themes, Instrument Motion & Admin Model Switcher:**
   - `Slice 3.1`: Swiss Tabular Dispatch Floor, 100+ project searchable combobox & Light/Dark Blueprint shell (`cmd/hatchery-ui/web`).
   - `Slice 3.2`: Self-contained Issue Inspection Sheet, uniform `22px` artifact micro-links, foldable `<details>` Adversary Feedback drawer & semantic `LIVE ACTIVITY` feed.
   - `Slice 3.3`: Technical Instrument Motion (active-only breathing, 3-state heartbeat cadence, tape entry, slot handoff, tabular cost transitions & `prefers-reduced-motion`).
   - `Slice 3.4`: Admin Model Routing drawer (`MODELS` header pill, 1-click `PROD`/`STAGING` profile switcher, per-role `AGY`/`OPENCODE` dropdown matrix & `[VISION]` modality guardrails).
4. **Feature 4 — Systemd Service, Drain-Free UI Deployer & Live Tailscale Serve Rollout:**
   - `Slice 4.1`: `deploy/hatchery-ui.service` (with `StateDirectory=hatchery-config` + `HATCHERY_UI_ADMINS`, zero API keys), drain-free `deploy/deploy-ui.sh` & `Makefile` cross-OS CI integration.
   - `Slice 4.2 [Ops]`: Provision `hatchery-ui.service` behind Tailscale Serve on `homedesktop` & live E2E streaming, motion, and admin model-switching verification.
