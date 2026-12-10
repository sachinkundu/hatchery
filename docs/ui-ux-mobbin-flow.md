# Mobbin-Grounded UI/UX Designer, Visual Mockup PRs, and Motion Delight in `dev-flow`

> **Tracking Ticket:** [SAC-400](https://linear.app/sachinkundu/issue/SAC-400/epic-mobbin-grounded-uiux-designer-visual-proposaldesign-mockup-prs) (`hatchery` · `P-SAC-14`)

This document specifies how Hatchery integrates a dedicated **Product UI/UX Designer** capability into `dev-flow` for UI-bearing repositories (such as `polestr` and `hatchery-ios-test`). It pairs real-world pattern grounding via **Mobbin MCP** (`https://api.mobbin.com/mcp` + `mobbin/skills` + curated Mobbin Collections) with deterministic design-token mockup & motion storyboard rendering (`cmd/hatchery-mockup`), zero-Git-bloat visual attachments on `[Proposal]` and `[Design]` PRs, explicit motion/transition/haptic delight contracts, inline animated `.webp` demo captures, side-by-side multimodal Design QA, and Harbor-gated taste compounding — while keeping non-UI repositories and backend tickets 100% zero-overhead.

---

## Problem Statement

1. **Text-only `[Proposal]` and `[Design]` PRs delay visual feedback until the end:** Today `propose-and-review` and `design-and-review` (`devflow_plan.go`) strictly commit markdown (`proposal.md` and `design.md`). Reviewers see zero pixels until `code-review` / `pr-review` publishes screenshots on the final Code PR — *after* implementation, tests, and demo scripts are already finished.
2. **Unanchored coding models produce functional-but-sterile UIs:** Without concrete visual references from shipped apps, agents default to generic layouts, skip edge states (empty, loading/skeleton, error/offline, Dark/Light parity), and omit micro-interactions and tactile polish.
3. **Static PNGs cannot verify animations, transitions, or delight:** Both Mobbin reference stills and `xcrun simctl io screenshot` freeze a single frame. Proving spring physics, shared-element transitions (`matchedGeometryEffect` / View Transitions), staggered reveals, numeric transitions, and haptic choreography requires an explicit **Motion & Delight Specification** plus **animated `.webp` captures** rendered inline on PRs.
4. **Sandboxed `agy` runs do not inherit desktop IDE plugins:** Planning runs inside ephemeral Firecracker microVMs on `homedesktop` (`HOME=/run/hatchery/home` on `tmpfs`), so connecting Mobbin in the macOS Antigravity desktop app does not expose Mobbin MCP tools, `mobbin/skills`, or OAuth credentials to `dev-flow`.

---

## End-to-End Target Architecture

```mermaid
flowchart LR
    T["Linear UI Ticket\n(ui_design.enabled=true)"] --> P["1. propose-and-review\nMobbin Collection/Search +\nhatchery-mockup (2-3 Explore boards)"]
    P -->|"Inline PNGs + mobbin_url\non [Proposal] PR"| D["2. design-and-review\nAll UI States + Animated .webp +\nMotion & Tactile Delight Spec"]
    D -->|"Inline States + Motion .webp\non [Design] PR"| S["3. specs-and-tasks\n+ plan-demo\nPolish tasks & video demo plan"]
    S --> H["4. code-checkout\nMaterialize .hatchery/design/approved/\n(Firecracker or macOS)"]
    H --> I["5. apply-change + demo-run\nBuild UI + Motion +\nRecord inline animated .webp"]
    I --> V["6. demo-verify (Multimodal QA)\nApproved Mockup vs Live App +\nMotion Smoothness Critic"]
    V -->|"Inline States + Motion .webp\non Code PR"| PR["7. Human PR Review\n& compound-flow\nDistill taste into design-system.md"]
```

---

## 1. Per-Project `UIDesignConfig` Contract & Per-Ticket `ui_impact` Fast-Path

Hatchery runs both pure backend/CLI repositories (`hatchery`, `hatchery-test`) and UI product repositories (`polestr`, `hatchery-ios-test`). UI/UX design capabilities are strictly opt-in per project and automatically bypassed on non-UI tickets.

### `ProjectConfig.UIDesign` Schema (`internal/linear/projects.go`)

Add a typed, fail-closed `UIDesignConfig` block to `ProjectConfig` in `/etc/hatchery/projects.json` (propagated through `linear.TriggerPayload`, `devFlowInput`, and `devFlowState`):

```json
"ui_design": {
  "enabled": true,
  "platform": "ios",
  "design_system_path": "docs/design-system.md",
  "screens_path": "docs/screens.md",
  "mobbin_collections": ["Polestr UI & Motion References"],
  "mockup_viewport": "393x852"
}
```

Validation rules enforced fail-closed in `ParseProjectRegistry`:
- **`enabled` (`bool`):** Defaults to `false`. When `false`, all other fields are ignored and `dev-flow` runs identically to today.
- **`platform` (`string`):** Required when `enabled == true`. Normalized lowercase; must be one of `"ios"`, `"android"`, or `"web"`. Any other value is rejected fail-closed.
- **`design_system_path` (`string`):** Relative repository path pointing to the project's palette, typography, spacing, corner-radius, elevation, and shared component guide. Reject leading `/`, backslashes, and `..` traversal fail-closed.
- **`screens_path` (`string`, optional):** Relative repository path pointing to the screen inventory / IA overview (same path-safety validation).
- **`mobbin_collections` (`[]string`, optional):** Trimmed non-empty names/IDs of Sachin's curated Mobbin Collections ("Taste Bank"). Agents inspect these via `list_collections` + `get_collection_contents` **before** running open Mobbin searches.
- **`mockup_viewport` (`string`, optional):** Validated against `^\d{3,4}x\d{3,4}$`. `EffectiveViewport()` defaults to `"393x852"` for `ios`/`android` and `"1440x900"` for `web`.

### Per-Ticket `ui_impact` Fast-Path

Even inside a `ui_design.enabled: true` repository, many slices are pure storage migrations, parsers, or headless helpers. During `propose-and-review`, the Proposer classifies `ui_impact: true | false` (persisted in `openspec/changes/<change-id>/.openspec.yaml`). When `ui_impact == false`, all downstream planning, design, demo-planning, and verification steps skip Mobbin MCP calls, mockup rendering, and animated capture with zero latency or token overhead.

---

## 2. Headless Mobbin MCP, Pinned `mobbin/skills`, `CredentialMobbin` & Token Scrubbing

Firecracker microVMs already allow public outbound HTTPS (`https://api.mobbin.com/mcp` and Mobbin's public image CDN) while blocking private/LAN/Docker/Tailscale ranges ([`deploy/hatchery-net.sh`](../deploy/hatchery-net.sh)). What is missing is credential injection, pre-baked skills, and secret redaction.

### Credential Profile (`microvm.CredentialMobbin = "mobbin"`)

1. **Protocol & Runner (`internal/microvm/protocol.go`, `cmd/hatchery-runner/credentials.go`):**
   - Add `CredentialMobbin = "mobbin"` to `ValidCredential`.
   - Load `/etc/hatchery/mobbin-oauth-token` (`0600`, `root:root`) via systemd credential `mobbin-oauth-token` into `MOBBIN_OAUTH_TOKEN` whenever a step requests `CredentialMobbin` (returning `errCredential` / HTTP `412` if missing/empty).
2. **Pinned Plugin Bundle (`deploy/build-guest.sh` & `SAC-393` Guest Overlay):**
   - Fetch `github.com/mobbin/skills` at a pinned commit SHA (verified by tarball digest) into `/usr/share/hatchery/mobbin-plugin` (`plugin.json`, `mcp_config.json`, and `skills/{best-practices,search,redesign-screen,plain-writing}`).
   - Keeping it under `/usr/share/hatchery/mobbin-plugin` ensures per-project Dockerfile rootfs overlays ([`docs/staging-and-self-hosting.md`](staging-and-self-hosting.md), `SAC-393`) inherit it automatically.
3. **Ephemeral `tmpfs` Guest Seeding (`cmd/hatchery-guest/secrets.go`):**
   - Add `"MOBBIN_OAUTH_TOKEN"` to `allowedSecretKeys`.
   - When present in `prepareRuntimeEnv`:
     - Symlink `/usr/share/hatchery/mobbin-plugin` skills into `HOME/.agents/skills/` and `HOME/.gemini/config/plugins/mobbin/`.
     - Write the authenticated Streamable HTTP MCP configuration (`https://api.mobbin.com/mcp`) and Linux OAuth credential state strictly inside `/run/hatchery/home` (`0600`, `tmpfs` — never touching `/work`).
     - Parse JSON token values (`access_token`, `refresh_token`) into `redactValuesForGuest` so guest log streams never emit raw tokens.
4. **macOS Worker & Trajectory Scrubbing (`cmd/hatchery-macos/env.go`, `internal/trajectory`):**
   - Accept `CredentialMobbin` in `validateStepInput` and `prepareJobEnv`, validating macOS Keychain (`antigravity.plugins`) / env presence and registering secrets with `microvm.RedactValues`.
   - Extend `internal/trajectory` scrubbing to redact Mobbin OAuth JSON payloads and `Authorization: Bearer ...` headers before persisting `.atif.json` or exporting Langfuse OTLP spans.
5. **One-Command Keychain Sync & Durable Auth Escalation (`deploy/sync-mobbin-oauth.sh`, `devflow_agy.go`):**
   - `deploy/sync-mobbin-oauth.sh` mirrors [`deploy/sync-agy-oauth.sh`](../deploy/sync-agy-oauth.sh): extracts the macOS Keychain entry under service `antigravity.plugins` matching `*/mcp-oauth:mobbin:https://api.mobbin.com/mcp` in Python without printing secret bytes, validates JSON shape, atomically writes `/etc/hatchery/mobbin-oauth-token` (`0600`) on `homedesktop`, and restarts `hatchery-runner.service`.
   - `devflow_agy.go` attaches `CredentialMobbin` only on UI-enabled `propose`, `design`, and `pr-feedback` steps. Missing (`412`) or expired (`401` / `"Mobbin MCP isn't working"`) Mobbin auth escalates durably to Linear **Needs Human** (`gate == "auth"`) with the `./deploy/sync-mobbin-oauth.sh` instruction and resumes cleanly on `/resume auth`.

---

## 3. Deterministic Design-Token Artboard & Animated `.webp` Motion Renderer (`cmd/hatchery-mockup`)

Mobbin provides grounded references (`mobbin_url` + reference images), not mockups of *our* application. Meanwhile, on hybrid iOS repositories (`code_runner: "macos"`), running `xcodebuild` and locking `/tmp/hatchery-ios-sim.lock` just to explore 2–3 early Proposal concepts would take minutes and contend with Forgejo CI.

### `cmd/hatchery-mockup` (`render` & `validate`)

Build a self-contained Go CLI (`/usr/bin/hatchery-mockup` in the Linux planning image/overlay and `~/.local/bin/hatchery-mockup` on macOS):

- **Static Artboard Render (`hatchery-mockup render --in <board.html> --out <slug>.png --viewport <WxH>` / `--board <WxH>`):**
  - Drives headless Chromium (`--headless=new --disable-gpu --disable-dev-shm-usage --hide-scrollbars`) with strict offline isolation (`--host-resolver-rules='MAP * ~NOTFOUND , EXCLUDE localhost'`) so artboards cannot pull flaky external CDNs or exfiltrate workspace files.
  - Captures at 2x device scale factor and proportionally caps the longest side at `<= 1280px` for sharp inline Forgejo PR display.
- **Animated Motion Storyboard Render (`hatchery-mockup render --in <motion.html> --out <slug>-motion.webp --duration-ms 2400 --fps 24`):**
  - Advances animation frames deterministically via Chrome DevTools Protocol virtual-time / frame stepping so CSS spring curves, sheet detents, staggered list entrances, and numeric transitions render with zero wall-clock jitter.
  - Encodes frames into a looping animated `.webp` enforced to `<= 8 MiB` (`maxDemoAssetBytes`).
- **Deterministic Validation (`hatchery-mockup validate --dir .hatchery/design/<stage>`):**
  - Verifies non-empty `walkthrough.md`, zero broken relative `assets/...` links, non-blank PNG/WebP outputs within dimension/byte bounds, `> 1` frame on animated `.webp` files, and zero external `http://`/`https://` imports in HTML sources.
- **Offline Typography & Icon Kit:**
  - Bake headless Chromium, `ffmpeg`/`img2webp`/`cwebp`, open-source UI/mono/emoji fonts (Inter, JetBrains Mono, Noto Color Emoji), and offline SVG icon sprites (`/usr/share/hatchery/mockup-kit/`) into the Linux planning image/overlay so renders never produce missing-glyph tofu boxes.

---

## 4. Zero-Git-Bloat Visual Attachment Publishing on `[Proposal]` & `[Design]` PRs + Cross-Runner Handoff

### Generalizing `devflow_demo.go` → `devflow_plan.go`

- Refactor `demoBundle` extraction (`buildDemoBundleCommand`, `unpackDemoBundle`, `uploadAndRewriteDemoAssets`) into a parameterized visual-bundle publisher supporting:
  - Code PRs: `.hatchery/demo/{demo.md,assets/*}` (unchanged).
  - `[Proposal]` PRs: `.hatchery/design/proposal/{walkthrough.md,assets/*}`.
  - `[Design]` PRs: `.hatchery/design/design/{walkthrough.md,assets/*}`.
- In `executeArtifactPRStage` and `handleArtifactPRFeedbackRound` (`devflow_plan.go`): whenever `.hatchery/design/<kind>/walkthrough.md` exists, upload assets via `provider.ReplacePRAttachments(ctx, state.Repo, prNumber, bundle.Assets)` (raising `maxForgejoPRAttachments` from `5` to `6` in `internal/forge/forgejo_attachments.go`), rewrite `assets/...` links while preserving `![Caption](url)` inline image syntax for `.png`, `.svg`, `.gif`, and **animated `.webp`** (so motion previews play automatically inline in Forgejo!), and update the PR description via `provider.UpdatePRBody`.
- Non-UI slices (no `.hatchery/design/<kind>/` directory) keep exact existing markdown-only PR behavior.

### Cross-Runner `.hatchery/design/approved/` Handoff

Because `design-and-review` runs on Linux (`homedesktop`) while `apply-change` and `demo-verify` for hybrid iOS apps run on macOS (`com.hatchery.ios-worker`) in a freshly cloned workspace:

1. Upon `[Design]` PR approval in `runDesignAndReview`, Hatchery snapshots the bounded approved design bundle (`.hatchery/design/design/{walkthrough.md,assets/*}`, `<= 8 MiB`) / hosted attachment metadata onto `devFlowState`.
2. During `code-checkout` (`devflow_implement.go` / `devflow_agy.go`), both `firecracker` and `code_runner: "macos"` materialize the approved bundle into `.hatchery/design/approved/{walkthrough.md,assets/*}`.
3. Because `.git/info/exclude` excludes `.hatchery/`, `git status --porcelain` stays 100% empty while `implementer.tmpl` and multimodal `demo_verifier.tmpl` gain direct local `read_file` pixel access to every approved mockup.

---

## 5. UI/UX Designer Role, Evidence-Backed Mobbin Discipline & Motion/Delight Contract

### Stage 1 — `propose-and-review` (`proposer.tmpl` + `proposal_reviewer.tmpl`)

- Read `DesignSystemPath` and `ScreensPath` first to freeze palette, typography, spacing tokens, shared components, and baseline screens.
- Classify `ui_impact: true | false`. For `ui_impact: true`:
  1. Consult curated `MobbinCollections` first (`list_collections` + `get_collection_contents`), then targeted `search_flows` / `search_screens` / `search_sections`, visually inspecting candidate screens.
  2. Author **2–3 distinct UX Concept Variations** (Mobbin `--explore` discipline: each built whole from one coherent pattern direction, rendered strictly in the repo's design tokens via `hatchery-mockup` into `.hatchery/design/proposal/assets/`).
  3. Author `.hatchery/design/proposal/walkthrough.md` comparing directions with concrete named apps + `mobbin_url` links (no vague "best-in-class" puffery) and recommending one direction.
- `proposal_reviewer.tmpl` multimodally inspects `.hatchery/design/proposal/assets/*` via `read_file`, rejecting off-system palettes, missing or garbled mockups, ungrounded references, or trivial color-swap variations.
- `devflow_plan.go` captures human approval comments (`ProposalHumanNotes` in `devFlowState`) so `design-and-review` honors the selected direction immediately.

### Stage 2 — `design-and-review` (`designer.tmpl` + `design_reviewer.tmpl`)

- Lock the approved direction from `proposal.md` + `ProposalHumanNotes`, run targeted Mobbin lookups for edge/micro-states, and publish high-fidelity boards to `.hatchery/design/design/assets/`:
  - **Complete Screen States:** Default, Active/Focused/Expanded, Empty State (inviting & actionable), Loading/Skeleton choreography, Error/Offline recovery, and Dark/Light token parity.
  - **Animated `.webp` Motion Storyboard:** At least one looping `*-motion.webp` previewing the signature transition or micro-interaction.
- Require a **`## UI/UX, Motion & Delight Specification`** section in `design.md`:
  - **Design-Token Mapping:** Exact semantic tokens from `DesignSystemPath` (zero ad-hoc hex colors or magic spacing).
  - **Motion & Transition Choreography:** Exact spring parameters / curves (e.g. SwiftUI `.snappy(duration: 0.28, extraBounce: 0.08)`, `matchedGeometryEffect`, `.contentTransition(.numericText())`, staggered reveals; or Web CSS springs / View Transitions), responsive (`150–320ms`) and never blocking input.
  - **Tactile & Attention-to-Detail Polish:** Press-scale feedback, haptic feedback points (`sensoryFeedback` on iOS), keyboard & safe-area choreography, Dynamic Type / long-copy truncation behavior, and `accessibilityReduceMotion` / VoiceOver graceful fallbacks.
  - **Grounded Precedent Table:** Named products + `mobbin_url` links backing each UX and motion decision.
- `design_reviewer.tmpl` acts as **Staff Design System & UX Delight Guardian**, multimodally auditing `.hatchery/design/design/assets/*` and rejecting token drift, missing states, static/sterile UX, slow blocking animations (`>400ms`), or omitted `ReduceMotion` fallbacks.

### Stage 3 — Baking Polish into `specs-and-tasks` (`spec_tasks*.tmpl`)

Every designed screen state, design-token invariant, transition/motion behavior, haptic trigger, and `ReduceMotion` fallback becomes a testable OpenSpec scenario in `specs/<capability>/spec.md` and an explicit `- [ ] X.Y` task in `tasks.md` so polish cannot be cut during coding.

---

## 6. Inline Animated `.webp` Demo Recording & Side-by-Side Multimodal Design QA

- **`demo_planner.tmpl`:** For UI slices, requires both keyframe `.png` state captures (`<= 1280px`) and **1–2 deterministic inline animated `.webp` live transition clips** (`<= 8 MiB`, 2–5s, 24–30fps):
  - On `code_runner: "macos"` iOS Simulator: serialized via `/usr/bin/lockf -k -t 1800 /tmp/hatchery-ios-sim.lock`, recorded with `xcrun simctl io "$UDID" recordVideo` while driving real interaction (XCUITest or deterministic deep-link state transitions), and transcoded with `ffmpeg` (`-vcodec libwebp -loop 0`) into `.hatchery/demo/assets/<slug>-motion.webp` so animations play **inline** on Forgejo Code PRs.
  - On Web/Linux UI targets: recorded via headless Chromium / Playwright into animated `.webp` + `.png` keyframes.
- **`implementer.tmpl` & `pr_feedback.tmpl`:** Inspect `.hatchery/design/approved/` via `read_file` before coding UI, strictly reuse `DesignSystemPath` tokens/components, implement all motion/haptic/`ReduceMotion` tasks, and optionally consult Mobbin (`CredentialMobbin`) when human Code PR feedback requests an alternate UX pattern.
- **`demo_verifier.tmpl` (Multimodal Design & Motion QA Critic):** Compares `.hatchery/design/approved/assets/*` **side-by-side** against freshly replayed `.hatchery/demo/assets/*` (`.png` states + animated `.webp` clips), rejecting (`"revise"`) on visual hierarchy drift, off-system colors/fonts, clipped/cramped copy, missing edge states, or abrupt/janky jumps where smooth transitions were specified.

---

## 7. Harbor Positive + Negative-Control Eval Gates & `compound-flow` Taste Compounding

- **Harbor Eval Tasks (`evals/tasks/`):**
  - `tier-b-design-token-and-motion-contract`: verifies `designer.tmpl` uses `design-system.md` tokens, covers all states + `ReduceMotion`-safe motion specs, and produces valid `hatchery-mockup` artifacts.
  - `tier-c-demo-verifier-design-drift`: verifies `demo_verifier.tmpl` catches off-token/clipped UI drift against `.hatchery/design/approved/`.
  - `tier-a-negative-non-ui-fastpath` (**anti-bloat negative control**): verifies a pure backend/CLI ticket inside a `ui_design.enabled: true` repo classifies `ui_impact: false` and makes **zero** Mobbin MCP calls and **zero** mockup renders.
- **Taste Compounding (`compound.go`, `prompts/compounder.tmpl`):**
  - When `ProjectConfig.UIDesign.DesignSystemPath` is configured, allowlist `DesignSystemPath` under `compound-flow`'s Harbor baseline-vs-candidate eval gate (`0` regressions, `<= +15%` median token delta) so recurring human visual/motion feedback on PRs compounds into permanent project taste rules.

---

## 8. Execution Roadmap & Linear Delivery Slice Breakdown (`SAC-400`)

Staging rollout coordinates with [`docs/staging-and-self-hosting.md`](staging-and-self-hosting.md) (`SAC-384` / `SAC-397` Staging tenant & `SAC-393` guest harness overlay), while Wave 1 Go code slices (`SAC-406`, `SAC-407`, `SAC-408`, `SAC-409`) can execute immediately in parallel.

| Track / Order | Issue | Scope | Mode | Blocked By |
| :--- | :--- | :--- | :--- | :--- |
| **Feature 1** | [SAC-401](https://linear.app/sachinkundu/issue/SAC-401/feature-1-project-uiux-configuration-and-headless-mobbin-mcpskills) | **Project UI/UX Config & Headless Mobbin MCP/Skills Plumbing** | Parent Feature | — *(Wave 1)* |
| 1.1 | [SAC-406](https://linear.app/sachinkundu/issue/SAC-406/slice-11-add-projectconfiguidesign-schema-fail-closed-validation-and) | `ProjectConfig.UIDesign` schema, fail-closed validation & `dev-flow` wiring | Code PR | — *(Wave 1)* |
| 1.2 | [SAC-407](https://linear.app/sachinkundu/issue/SAC-407/slice-12-add-credentialmobbin-mobbin-ephemeral-home-mobbin-mcpskills) | `CredentialMobbin`, ephemeral `HOME` Mobbin MCP/skills seeding & token scrubbing | Code PR | — *(Wave 1)* |
| 1.3 | [SAC-410](https://linear.app/sachinkundu/issue/SAC-410/slice-13-bundle-pinned-mobbinskills-in-guest-image-add-deploysync) | Pinned `mobbin/skills` bundle, `sync-mobbin-oauth.sh` & durable auth escalation | Code PR | `SAC-406`, `SAC-407` |
| **Feature 2** | [SAC-402](https://linear.app/sachinkundu/issue/SAC-402/feature-2-deterministic-design-token-mockup-and-animated-motion) | **Deterministic Mockup & Motion Storyboard Renderer (`hatchery-mockup`)** | Parent Feature | — *(Wave 1)* |
| 2.1 | [SAC-408](https://linear.app/sachinkundu/issue/SAC-408/slice-21-build-cmdhatchery-mockup-deterministic-htmlcss-design-token) | `cmd/hatchery-mockup` offline HTML/CSS `.png` & animated `.webp` CLI + validator | Code PR | — *(Wave 1)* |
| 2.2 | [SAC-411](https://linear.app/sachinkundu/issue/SAC-411/slice-22-bake-headless-chromium-uiicon-fonts-and-hatchery-mockup-into) | Bake headless Chromium, UI fonts & `hatchery-mockup` into planning image/preflight | Code PR | `SAC-408` |
| **Feature 3** | [SAC-403](https://linear.app/sachinkundu/issue/SAC-403/feature-3-visual-mockup-pr-publishing-on-proposal-and-design-prs-cross) | **Visual Mockup PR Publishing & Cross-Runner Approved Mockup Handoff** | Parent Feature | — *(Wave 1)* |
| 3.1 | [SAC-409](https://linear.app/sachinkundu/issue/SAC-409/slice-31-generalize-pr-visual-bundle-extraction-and-forgejo-inline) | Generalize visual bundle publishing & inline `.webp` to `[Proposal]` & `[Design]` PRs | Code PR | — *(Wave 1)* |
| 3.2 | [SAC-412](https://linear.app/sachinkundu/issue/SAC-412/slice-32-cross-runner-approved-design-mockup-persistence-into) | Cross-runner `.hatchery/design/approved/` materialization (Firecracker & macOS) | Code PR | `SAC-409` |
| **Feature 4** | [SAC-404](https://linear.app/sachinkundu/issue/SAC-404/feature-4-uiux-designer-prompts-motion-and-delight-contract-animated) | **UI/UX Prompts, Motion & Delight Spec, Animated Demo & Design QA** | Parent Feature | `SAC-401`, `SAC-402`, `SAC-403` |
| 4.1 | [SAC-413](https://linear.app/sachinkundu/issue/SAC-413/slice-41-upgrade-proposertmpl-and-proposal-reviewertmpl-for-per-ticket) | `proposer*.tmpl`: `ui_impact` fast-path, Mobbin research & 2–3 Explore concept boards | Code PR | `SAC-410`, `SAC-408`, `SAC-409` |
| 4.2 | [SAC-414](https://linear.app/sachinkundu/issue/SAC-414/slice-42-upgrade-designertmpl-design-reviewertmpl-and-spec-taskstmpl) | `designer*.tmpl` & `spec_tasks*.tmpl`: all states, Motion/Delight spec & token review | Code PR | `SAC-413` |
| 4.3 | [SAC-415](https://linear.app/sachinkundu/issue/SAC-415/slice-43-upgrade-demo-plannertmpl-implementertmpl-pr-feedbacktmpl-and) | `demo_planner`/`implementer`/`pr_feedback`/`demo_verifier`: `.webp` demos & Design QA | Code PR | `SAC-412`, `SAC-414` |
| **Feature 5** | [SAC-405](https://linear.app/sachinkundu/issue/SAC-405/feature-5-harbor-uiux-eval-gates-taste-compounding-and-live) | **Harbor UI/UX Evals, Taste Compounding & Staging/Prod Rollout** | Parent Feature | `SAC-404` |
| 5.1 | [SAC-416](https://linear.app/sachinkundu/issue/SAC-416/slice-51-add-harbor-uiux-positive-and-negative-control-eval-tasks-and) | Harbor positive + negative-control UI/UX evals & `compound-flow` design-system allowlist | Code PR | `SAC-415` |
| 5.2 | [SAC-417](https://linear.app/sachinkundu/issue/SAC-417/slice-52-ops-sync-mobbin-oauth-to-homedesktop-and-run-live-staging-e2e) | Sync Mobbin OAuth & live Staging E2E (UI + non-UI) on `hatchery-ios-test` | Manual Ops | `SAC-410`, `SAC-411`, `SAC-415`, `SAC-416` |
| 5.3 | [SAC-418](https://linear.app/sachinkundu/issue/SAC-418/slice-53-ops-configure-polestr-design-systemscreens-curated-mobbin) | Configure `polestr` design-system + curated Mobbin Collection & promote to Prod | Manual Ops | `SAC-417` |
