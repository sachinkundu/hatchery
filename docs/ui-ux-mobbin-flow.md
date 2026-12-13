# iOS Mobbin-Grounded UI/UX Designer, Visual Mockup PRs, and SwiftUI Motion Delight in `dev-flow`

> **Status:** **Shipped / Active in Production** (Epic [SAC-400](https://linear.app/sachinkundu/issue/SAC-400/epic-mobbin-grounded-uiux-designer-visual-proposaldesign-mockup-prs), PRs #27–#43 · `hatchery` · `P-SAC-14`) — active on `polestr` (Prod) and `hatchery-ios-test` (Staging).

This document describes Hatchery's shipped **iOS Product UI/UX Designer** capability in `dev-flow` for iOS repositories (`polestr` and `hatchery-ios-test`). It pairs real-world iOS pattern grounding via **Mobbin MCP** (`https://api.mobbin.com/mcp` + pinned `mobbin/skills` + curated iOS Mobbin Collections) with deterministic iPhone `393×852` design-token mockup & SwiftUI-spring motion storyboard rendering (`cmd/hatchery-mockup` via LRU-pinned `ios-planning.ext4` built from `deploy/ios-planning.Dockerfile` + `internal/rootfs/overlay.go`), zero-Git-bloat visual attachments on `[Proposal]` and `[Design]` PRs, out-of-band `ApprovedDesignBundleKey` storage + `96 KiB` chunked cross-runner handoff, explicit SwiftUI motion/transition/haptic delight contracts, `/usr/bin/lockf`-serialized inline animated `.webp` iOS Simulator demo captures, Criterion 5 side-by-side multimodal Design QA, and Harbor-gated taste compounding.

> [!IMPORTANT]
> **iOS-Only Scope & Pluggable Non-iOS Skip:** The Mobbin UI/UX designer flow in `SAC-400` applies **strictly to iOS projects** (`platform: "ios"`, `provider: "mobbin"`). `ProjectConfig.UIDesign` introduces a clean pluggable `provider` seam so future non-iOS platforms (`web`, `android`, `desktop`) can plug in their own design tool and workflow later — **for now, all non-iOS projects skip the UI/UX design mockup process completely** and run Hatchery's standard technical OpenSpec `proposal.md` / `design.md` workflow with zero extra overhead.

---

## Problem Statement

1. **Text-only `[Proposal]` and `[Design]` PRs delay visual feedback until the end:** Today `propose-and-review` and `design-and-review` (`devflow_plan.go`) strictly commit markdown (`proposal.md` and `design.md`). Reviewers see zero pixels until `code-review` / `pr-review` publishes iOS Simulator screenshots on the final Code PR — *after* SwiftUI implementation, tests, and demo scripts are already finished.
2. **Unanchored coding models produce functional-but-sterile iOS UIs:** Without concrete visual references from shipped iOS apps, agents default to generic SwiftUI cards, skip edge states (empty, loading/skeleton, error/offline, Dark/Light parity), and omit SwiftUI micro-interactions and tactile polish.
3. **Static PNGs cannot verify SwiftUI animations, transitions, or delight:** Both Mobbin reference stills and `xcrun simctl io screenshot` freeze a single frame. Proving SwiftUI spring physics, `matchedGeometryEffect` / zoom transitions, staggered reveals, `.contentTransition(.numericText())`, and `sensoryFeedback` haptics requires an explicit **iOS Motion & Delight Specification** plus **animated `.webp` captures** rendered inline on PRs.
4. **Sandboxed `agy` runs do not inherit desktop IDE plugins:** Planning runs inside ephemeral Firecracker microVMs on `homedesktop` (`HOME=/run/hatchery/home` on `tmpfs`), so connecting Mobbin in the macOS Antigravity desktop app does not expose Mobbin MCP tools, `mobbin/skills`, or OAuth credentials to `dev-flow`.

---

## End-to-End Shipped Architecture (iOS Projects)

```mermaid
flowchart LR
    T["Linear iOS Ticket\n(platform=ios, provider=mobbin)"] --> P["1. propose-and-review\nMobbin iOS Collections/Search +\nhatchery-mockup (2-3 Explore boards)"]
    P -->|"Inline iPhone PNGs + mobbin_url\non [Proposal] PR"| D["2. design-and-review\nAll iOS States + Animated .webp +\nSwiftUI Motion & Haptic Spec"]
    D -->|"Inline States + Motion .webp\non [Design] PR"| S["3. specs-and-tasks\n+ plan-demo\nPolish tasks & simctl video plan"]
    S --> H["4. code-checkout (macOS)\nMaterialize .hatchery/design/approved/\non com.hatchery.ios-worker"]
    H --> I["5. apply-change + demo-run\nBuild SwiftUI + Motion +\nRecord locked simctl animated .webp"]
    I --> V["6. demo-verify (Multimodal QA)\nApproved Mockup vs Live iOS App +\nMotion Smoothness Critic"]
    V -->|"Inline States + Motion .webp\non Code PR"| PR["7. Human PR Review\n& compound-flow\nDistill taste into design-system.md"]
```

Non-iOS projects (and projects with `ui_design.enabled: false` or `provider: "none"`) bypass steps 1–6's Mobbin/mockup/motion additions completely and execute the existing technical OpenSpec flow unchanged.

---

## 1. Per-Project `UIDesignConfig` Contract, Non-iOS Skip Seam & Per-Ticket `ui_impact` Fast-Path

### `ProjectConfig.UIDesign` Schema (`internal/linear/projects.go`)

`ProjectConfig` in `/etc/hatchery/projects.json` includes a typed, fail-closed `UIDesignConfig` block (propagated through `linear.TriggerPayload`, `devFlowInput`, and `devFlowState`):

```json
"ui_design": {
  "enabled": true,
  "platform": "ios",
  "provider": "mobbin",
  "design_system_path": "docs/design/design-system.md",
  "screens_path": "docs/design/ui-design-and-interactions.md",
  "mobbin_collections": ["All saved"],
  "mockup_viewport": "393x852"
}
```

Validation and provider-dispatch rules enforced fail-closed in `ParseProjectRegistry`:
- **`enabled` (`bool`):** Defaults to `false`. When `false` (or omitted), the UI/UX design mockup workflow is skipped completely.
- **`platform` (`string`):** Normalized lowercase. Active Mobbin support is strictly `"ios"`. Future platform labels (`"web"`, `"android"`, `"desktop"`) are accepted **only** when `enabled: false` or `provider: "none"` so non-iOS projects explicitly skip the UI/UX design mockup process until a dedicated non-iOS tool is selected.
- **`provider` (`string`):** Normalized lowercase; supports `"mobbin"` (default when `enabled == true && platform == "ios"`) or `"none"` (explicitly skips UI/UX design mockups). Configuring `"provider": "mobbin"` (or `enabled: true` without `"provider": "none"`) on any `platform != "ios"` is rejected fail-closed (`ui_design provider "mobbin" is only supported for platform "ios"`).
- **`HasIOSMobbinUIDesign() bool`:** Single source of truth returning `true` iff `Enabled && Platform == "ios" && EffectiveProvider() == "mobbin"`. Every Mobbin credential attachment, planning rootfs selection, mockup render, and UI/UX prompt block gates on `HasIOSMobbinUIDesign()`.
- **`design_system_path` (`string`):** Relative repository path pointing to the iOS project's semantic color, typography, spacing, corner-radius, elevation, and shared SwiftUI component guide. Reject leading `/`, backslashes, and `..` traversal fail-closed.
- **`screens_path` (`string`, optional):** Relative repository path pointing to the iOS screen inventory / IA overview (same path-safety validation).
- **`mobbin_collections` (`[]string`, optional):** Trimmed non-empty names/IDs of Sachin's curated iOS Mobbin Collections ("Taste Bank"). Agents inspect these via `list_collections` + `get_collection_contents` **before** running open iOS Mobbin searches.
- **`mockup_viewport` (`string`, optional):** Validated against `^\d{3,4}x\d{3,4}$`. `EffectiveViewport()` defaults to `"393x852"` (iPhone 16 logical points).

### Per-Ticket `ui_impact` Fast-Path (Inside iOS Projects)

Even inside an iOS repository (`polestr`, `hatchery-ios-test`), many tickets are pure SwiftData/persistence migrations, networking clients, parsers, or headless domain logic. During `propose-and-review`, the Proposer classifies `ui_impact: true | false` (persisted in `openspec/changes/<change-id>/.openspec.yaml`). When `ui_impact == false`, all downstream planning, design, demo-planning, and verification steps skip Mobbin MCP calls, mockup rendering, and animated `.webp` capture with zero latency or token cost.

---

## 2. Headless Mobbin MCP, Pinned `mobbin/skills`, `CredentialMobbin` & Token Scrubbing

Firecracker microVMs already allow public outbound HTTPS (`https://api.mobbin.com/mcp` and Mobbin's public image CDN) while blocking private/LAN/Docker/Tailscale ranges ([`deploy/hatchery-net.sh`](../deploy/hatchery-net.sh)).

### Credential Profile (`microvm.CredentialMobbin = "mobbin"`)

1. **Protocol, Runner & Host-Side Rotating OAuth Cache (`internal/microvm/protocol.go`, `cmd/hatchery-runner/credentials.go`):**
   - `CredentialMobbin = "mobbin"` is registered in `ValidCredential`.
   - `hatchery-runner.service` loads `/etc/hatchery/mobbin-oauth-token` (`0600`, `root:root`) via systemd `LoadCredential=mobbin-oauth-token` (returning `errCredential` / HTTP `412` if missing/empty).
   - A mutex-protected host-side rotating refresh cache (`/var/lib/hatchery-firecracker/mobbin-oauth-cache.json`, `0600`) refreshes expired access tokens on `homedesktop` and injects **only the short-lived Bearer access token** into the ephemeral guest `source.img` so refresh tokens never enter Firecracker microVMs.
2. **Pinned Plugin Bundle (`internal/rootfs/overlay.go` & `deploy/build-guest.sh`):**
   - `github.com/mobbin/skills` is fetched at a pinned commit SHA (verified by tarball digest) into `/usr/share/hatchery/mobbin-plugin` (`plugin.json`, `mcp_config.json`, and `skills/{best-practices,search,redesign-screen,plain-writing}`).
   - `internal/rootfs/overlay.go` (`installOptionalSkills`) overlays `/usr/share/hatchery/mobbin-plugin` from `/var/lib/hatchery-firecracker/harness` into per-project Firecracker rootfs builds (`deploy/build-project-rootfs.sh`, including `deploy/ios-planning.Dockerfile` → `ios-planning.ext4`).
3. **Ephemeral `tmpfs` Guest Seeding (`cmd/hatchery-guest/secrets.go`):**
   - `"MOBBIN_OAUTH_TOKEN"` is allowlisted in `allowedSecretKeys`.
   - When present in `prepareRuntimeEnv`, PID 1:
     - Symlinks `/usr/share/hatchery/mobbin-plugin/skills/*` into `HOME/.agents/skills/`, `HOME/.config/opencode/skills/`, and `HOME/.gemini/config/plugins/mobbin/skills`.
     - Writes authenticated Streamable HTTP MCP configs (`https://api.mobbin.com/mcp` with `Authorization: Bearer <access_token>`) to **both** global `HOME/.gemini/config/mcp_config.json` and plugin `HOME/.gemini/config/plugins/mobbin/mcp_config.json` (plus `HOME/.config/antigravity/plugin-secrets.json` when an OAuth bundle is passed) strictly inside RAM-only `/run/hatchery/home` (`0600`, `tmpfs` — never touching `/work`) so headless Linux `agy` bypasses plugin MCP eviction.
     - Registers full token and JSON field values (`access_token`, `refresh_token`) with `redactValuesForGuest` so guest logs never emit raw tokens.
4. **macOS Worker & Trajectory Scrubbing (`cmd/hatchery-macos/env.go`, `internal/trajectory`):**
   - `validateStepInput` and `prepareJobEnv` accept `CredentialMobbin`, validate macOS Keychain / env presence, and register secrets with `microvm.RedactValues`.
   - `internal/trajectory` redacts Mobbin OAuth JSON payloads and `Authorization: Bearer ...` headers before writing `.atif.json` or exporting Langfuse OTLP spans.
5. **Standalone PKCE Provisioning & Durable Auth Escalation (`deploy/sync-mobbin-oauth.sh`, `devflow_agy.go`):**
   - [`deploy/sync-mobbin-oauth.sh`](../deploy/sync-mobbin-oauth.sh) runs standalone RFC 9728 / RFC 8414 / RFC 7591 Dynamic Client Registration + OAuth 2.1 PKCE (`S256`, `scope="openid offline_access"`) to mint a dedicated **`Hatchery Runner`** OAuth session completely independent of Antigravity Desktop's macOS Keychain session (preventing Supabase refresh-token family collisions), installs `/etc/hatchery/mobbin-oauth-token` (`0600`) on `homedesktop`, clears stale `/var/lib/hatchery-firecracker/mobbin-oauth-cache.json`, and restarts `hatchery-runner.service`.
   - `devflow_agy.go` attaches `CredentialMobbin` **only** when `state.HasIOSMobbinUIDesign()` is `true` on `propose`, `design`, and `pr-feedback` steps. Non-iOS projects never request Mobbin credentials. Missing (`412`) or expired (`401` / Mobbin MCP auth failure) escalates durably to Linear **Needs Human** (`gate == "auth"`) with the `./deploy/sync-mobbin-oauth.sh` instruction and resumes cleanly on `/resume auth`.

---

## 3. Deterministic iOS Design-Token Artboard & Spring Motion Renderer (`cmd/hatchery-mockup`)

Mobbin provides grounded iOS references (`mobbin_url` + reference images), not mockups of *our* SwiftUI app. Meanwhile, on hybrid iOS repositories (`code_runner: "macos"`), running `xcodebuild` and locking `/tmp/hatchery-ios-sim.lock` just to explore 2–3 early Proposal concepts would take minutes and contend with Forgejo CI.

### `cmd/hatchery-mockup` (`render` & `validate`)

[`cmd/hatchery-mockup`](../cmd/hatchery-mockup/main.go) is a self-contained pure-Go CLI (`/usr/bin/hatchery-mockup` overlaid into `ios-planning.ext4` via `internal/rootfs/overlay.go` and installed at `~/.local/bin/hatchery-mockup` on macOS):

- **Static iPhone Artboard Render (`hatchery-mockup render --in <board.html> --out <slug>.png --viewport 393x852` / `--board <WxH>`):**
  - Pre-scans HTML/CSS with an **offline external-URL fail-closed scanner** before launching headless Chromium (`--headless=new --disable-gpu --disable-dev-shm-usage --hide-scrollbars`) with strict offline DNS isolation (`--host-resolver-rules='MAP * ~NOTFOUND , EXCLUDE localhost'`).
  - Renders iPhone `393×852` frames (with `/usr/share/hatchery/mockup-kit/{iphone-frame.css,sf-icons.svg}` safe-area / Dynamic Island / home-indicator & SF-equivalent icon sprites and multi-up comparison/state grids) at 2x device scale factor, proportionally capping the longest side at `<= 1280px` for crisp inline Forgejo PR display.
- **Animated Spring Motion Storyboard Render (`hatchery-mockup render --in <motion.html> --out <slug>-motion.webp --duration-ms 2400 --fps 24`):**
  - Drives headless Chromium over a **pure-Go RFC 6455 loopback CDP client** using virtual-time frame stepping so SwiftUI-equivalent spring curves, sheet detents, staggered list entrances, and numeric transitions render with zero wall-clock jitter.
  - Encodes frames into a looping animated `.webp` enforced to `<= 8 MiB` (`maxDemoAssetBytes`).
- **Deterministic Validation (`hatchery-mockup validate --dir .hatchery/design/<stage>`):**
  - Verifies non-empty `walkthrough.md`, zero broken relative `assets/...` links, non-blank PNG/WebP outputs within dimension/byte bounds, `> 1` frame on animated `.webp` files, and zero external `http://`/`https://` imports in HTML sources.
- **Dedicated LRU-Pinned iOS Planning Image (`deploy/ios-planning.Dockerfile` + `internal/rootfs/overlay.go`):**
  - Rather than bloating minimal non-iOS Firecracker images (`rootfs.ext4`, `deploy/ci.Dockerfile`), `deploy/ios-planning.Dockerfile` builds a clean Debian `bookworm-slim` ext4 image via `deploy/build-project-rootfs.sh --repo hatchery/ios-planning --context . --dockerfile deploy/ios-planning.Dockerfile --alias ios-planning.ext4` (creating a **hard-link `--alias`** pinned against LRU eviction) containing headless Chromium, `ffmpeg`/`webp`, Inter + JetBrains Mono + Noto Color Emoji fonts, and overlaid `hatchery-mockup`, pinned `mobbin/skills`, and `/usr/share/hatchery/mockup-kit/{iphone-frame.css,sf-icons.svg}`.

---

## 4. Zero-Git-Bloat Visual Attachment Publishing on `[Proposal]` & `[Design]` PRs + Cross-Runner Handoff

### Generalized Visual-Bundle Publisher (`devflow_demo.go` → `devflow_plan.go`)

- `demoBundle` extraction (`buildDemoBundleCommand`, `unpackDemoBundle`, `uploadAndRewriteDemoAssets`) is parameterized to support:
  - Code PRs: `.hatchery/demo/{demo.md,assets/*}` (unchanged).
  - `[Proposal]` PRs: `.hatchery/design/proposal/{walkthrough.md,assets/*}`.
  - `[Design]` PRs: `.hatchery/design/design/{walkthrough.md,assets/*}`.
- In `executeArtifactPRStage` and `handleArtifactPRFeedbackRound` (`devflow_plan.go`): whenever `.hatchery/design/<kind>/walkthrough.md` exists, Hatchery uploads assets via `provider.ReplacePRAttachments(ctx, state.Repo, prNumber, bundle.Assets)` (`maxForgejoPRAttachments = 32` in `internal/forge/forgejo_attachments.go`, aligned with `maxDemoAssets = 32`, returning an explicit error if exceeded rather than silently dropping assets), rewrites `assets/...` links while preserving `![Caption](url)` inline image syntax for `.png`, `.svg`, `.gif`, and **animated `.webp`** (so motion previews play automatically inline in Forgejo), and updates the PR description via `provider.UpdatePRBody`.
- Non-iOS projects (and iOS `ui_impact: false` slices where no `.hatchery/design/<kind>/` directory exists) keep exact markdown-only PR behavior — while future non-iOS design providers can reuse this publisher verbatim.

### Out-of-Band Approved Design Storage & `96 KiB` Chunked Cross-Runner Handoff (Linux Planning → macOS iOS Worker)

Because iOS `design-and-review` runs on Linux (`homedesktop`) while `apply-change` and `demo-verify` run on macOS (`com.hatchery.ios-worker`) in a freshly cloned workspace:

1. Upon `[Design]` PR approval in `runDesignAndReview`, Hatchery archives `.hatchery/design/design/{walkthrough.md,assets/*}` (`<= 16 MiB`) and persists the `.tar.gz` **out-of-band** at `<trajectoryDir>/design-bundles/<sha256>.tar.gz` (`0600`), storing only the 64-character SHA-256 `ApprovedDesignBundleKey` on `devFlowState` (keeping Hatchet workflow state payloads `< 15 KB`).
2. During `code-checkout` (`devflow_implement.go` / `devflow_agy.go`), when `state.HasIOSMobbinUIDesign()` has approved design mockups, Hatchery reads and SHA-256-verifies the bundle from `<trajectoryDir>/design-bundles/` and materializes it into `.hatchery/design/approved/{walkthrough.md,assets/*}` on `code_runner: "macos"` (and Firecracker for test coverage) in **`96 KiB` base64 chunks** (staying safely below Linux `MAX_ARG_STRLEN` `128 KiB`, macOS `ARG_MAX`, `microvm.MaxRequestBytes`, and Hatchet `4 MiB` gRPC limits).
3. Because `.git/info/exclude` excludes `.hatchery/`, `git status --porcelain` stays 100% empty while `implementer.tmpl` and multimodal `demo_verifier.tmpl` gain direct local `read_file` pixel access to every approved iPhone mockup.

---

## 5. iOS UI/UX Designer Role, Evidence-Backed Mobbin Discipline & SwiftUI Motion/Delight Contract

All UI/UX prompt blocks gate cleanly on `IOSUIDesignEnabled` (`state.HasIOSMobbinUIDesign()`). Non-iOS projects skip these blocks completely.

### Stage 1 — `propose-and-review` (`proposer.tmpl` + `proposal_reviewer.tmpl`)

- Read `DesignSystemPath` and `ScreensPath` first to freeze iOS semantic colors, typography scale, spacing tokens, shared SwiftUI components, and baseline screens.
- Classify `ui_impact: true | false`. For `ui_impact: true`:
  1. Consult curated iOS `MobbinCollections` first (`list_collections` + `get_collection_contents`), then run **iOS-filtered** `search_flows` and `search_screens` queries (omitting desktop web `search_sections`), visually inspecting candidate iOS screens.
  2. Author **2–3 distinct UX Concept Variations** (Mobbin `--explore` discipline: each built whole from one coherent iOS pattern direction, rendered strictly in the repo's design tokens via `hatchery-mockup` into `.hatchery/design/proposal/assets/`).
  3. Author `.hatchery/design/proposal/walkthrough.md` comparing directions with concrete named iOS apps + `mobbin_url` links (no vague "best-in-class" puffery) and recommending one direction.
- `proposal_reviewer.tmpl` multimodally inspects `.hatchery/design/proposal/assets/*` via `read_file`, rejecting off-system palettes, missing or garbled mockups, ungrounded references, or trivial color-swap variations.
- `devflow_plan.go` captures human approval comments (`ProposalHumanNotes` in `devFlowState`) so `design-and-review` honors the selected direction immediately.

### Stage 2 — `design-and-review` (`designer.tmpl` + `design_reviewer.tmpl`)

- Lock the approved direction from `proposal.md` + `ProposalHumanNotes`, run targeted iOS Mobbin lookups for edge/micro-states, and publish high-fidelity iPhone boards to `.hatchery/design/design/assets/`:
  - **Complete iOS Screen States:** Default, Active/Focused/Expanded, Empty State (inviting & actionable), Loading/Skeleton choreography, Error/Offline recovery, and Dark/Light semantic appearance parity.
  - **Animated `.webp` Motion Storyboard:** At least one looping `*-motion.webp` previewing the signature SwiftUI transition or micro-interaction.
- Require a **`## iOS UI/UX, SwiftUI Motion & Tactile Delight Specification`** section in `design.md`:
  - **Design-Token Mapping:** Exact semantic color, typography, spacing, corner-radius, and elevation tokens from `DesignSystemPath` (zero ad-hoc hex colors or magic spacing).
  - **SwiftUI Motion & Transition Choreography:** Exact SwiftUI springs (`.snappy(duration: 0.28, extraBounce: 0.08)`, `.smooth`, `.interactiveSpring`), shared-element / hero transitions (`matchedGeometryEffect`, `.navigationTransition(.zoom(...))`), `.contentTransition(.numericText())`, `.symbolEffect(...)`, `.presentationDetents` + `.presentationCornerRadius`, and staggered list reveals — kept crisp (`150–320ms`) and never blocking input.
  - **Tactile & iOS HIG Craft:** Press-scale `ButtonStyle` feedback, iOS haptics (`sensoryFeedback(.impact/.selection/.success, trigger:)`), safe-area & keyboard avoidance choreography, Dynamic Type / long-copy truncation rules, and `@Environment(\.accessibilityReduceMotion)` + VoiceOver graceful fallbacks.
  - **Grounded Precedent Table:** Named iOS products + `mobbin_url` links backing each UX and motion decision.
- `design_reviewer.tmpl` acts as **Staff iOS Design System & UX Delight Guardian**, multimodally auditing `.hatchery/design/design/assets/*` and rejecting design-system drift, missing states, static/sterile UX, slow blocking animations (`>400ms`), or omitted `accessibilityReduceMotion` fallbacks.

### Stage 3 — Baking Polish into `specs-and-tasks` (`spec_tasks*.tmpl`)

Every designed iOS screen state, design-token invariant, SwiftUI transition/motion behavior, haptic trigger, and `accessibilityReduceMotion` fallback becomes a testable OpenSpec scenario in `specs/<capability>/spec.md` and an explicit `- [ ] X.Y` task in `tasks.md` so polish cannot be cut during SwiftUI coding.

---

## 6. Inline Animated `.webp` iOS Simulator Demo Capture & Side-by-Side Multimodal Design QA

- **`demo_planner.tmpl`:** For iOS UI-impact slices (`code_runner: "macos"`), requires both downscaled iPhone 16 Simulator keyframe `.png` captures (`sips -Z 1280`) and **1–2 deterministic inline animated `.webp` live transition clips** (`<= 8 MiB`, 2–5s, 24–30fps):
  - Serialized via `/usr/bin/lockf -k -t 1800 /tmp/hatchery-ios-sim.lock` so `com.hatchery.ios-worker` and `com.forgejo.macos-runner` never fight over the single iPhone 16 Simulator.
  - Recorded via `xcrun simctl io "$UDID" recordVideo` while driving real deterministic SwiftUI interaction (XCUITest interaction harness or deterministic launch-argument/deep-link state transitions) and transcoded via `ffmpeg -vcodec libwebp -loop 0` into `.hatchery/demo/assets/<slug>-motion.webp` so animations play **inline** on Forgejo Code PRs.
- **`implementer.tmpl` & `pr_feedback.tmpl`:** Inspect `.hatchery/design/approved/` via `read_file` before writing SwiftUI code, strictly reuse `DesignSystemPath` tokens/components, implement all SwiftUI motion/haptic/`accessibilityReduceMotion` tasks, and optionally consult Mobbin (`CredentialMobbin`) when human Code PR feedback requests an alternate iOS UX pattern.
- **`demo_verifier.tmpl` (Criterion 5 — Multimodal iOS Design & Motion QA Critic):** Compares `.hatchery/design/approved/assets/*` **side-by-side** against freshly replayed `.hatchery/demo/assets/*` (iPhone Simulator `.png` states + animated `.webp` clips), rejecting (`"revise"`) on visual hierarchy drift, off-system colors/fonts, clipped/cramped Dynamic Type copy, missing edge states, or abrupt/janky jumps where smooth SwiftUI springs/transitions were specified.

---

## 7. Harbor Positive + Negative-Control Eval Gates & `compound-flow` Taste Compounding

- **Harbor Eval Tasks (`evals/tasks/`):**
  - `tier-b-ios-design-token-and-motion-contract`: verifies `designer.tmpl` uses `design-system.md` tokens, covers all iOS states + `accessibilityReduceMotion`-safe SwiftUI motion specs, and produces valid `hatchery-mockup` artifacts.
  - `tier-c-ios-demo-verifier-design-drift`: verifies `demo_verifier.tmpl` catches off-system/clipped iOS UI drift against `.hatchery/design/approved/`.
  - `tier-a-negative-non-ios-and-non-ui-fastpath` (**anti-bloat negative controls**): verifies **both** (1) non-iOS projects (`ui_design` disabled / `provider: "none"`) skip the UI/UX Mobbin design workflow completely, and (2) headless Swift library/data tickets inside an iOS `ui_design.enabled: true` repo classify `ui_impact: false` and invoke **zero** Mobbin MCP tools and **zero** mockup renders.
- **Taste Compounding (`compound.go`, `prompts/compounder.tmpl`):**
  - When `ProjectConfig.UIDesign.DesignSystemPath` is configured on an iOS project, allowlist `DesignSystemPath` under `compound-flow`'s Harbor baseline-vs-candidate eval gate (`0` regressions, `<= +15%` median token delta) so recurring human visual/motion feedback on PRs compounds into permanent project taste rules.

---

## 8. Real-World Rollout & Integration Improvements (Wave 7 Staging E2E)

Live Wave 7 Staging E2E testing against `hatchery-ios-test` uncovered four subtle cross-runtime edge cases, each resolved cleanly in follow-up PRs before Production promotion:

1. **POSIX backslash filenames in container tar exports (PR #38, `fix/rootfs-posix-backslash-tar`):** `internal/rootfs/tar.go` (`ExtractTarStream`) previously rejected any tar entry containing `\`, which broke Debian/Chromium rootfs exports containing valid POSIX filenames with literal backslashes. Updating the path-safety guard to permit POSIX filenames while still blocking traversal (`..`), absolute paths, and NUL bytes unblocked `ios-planning.ext4` builds.
2. **Headless Linux `agy` global `mcp_config.json` Bearer auth (PR #39, `fix/guest-mobbin-global-mcp-bearer`):** On headless Linux guests without a desktop keychain, `agy` evicts plugin-scoped OAuth MCP servers that cannot prompt interactively. Seeding global `~/.gemini/config/mcp_config.json` with the host-refreshed short-lived `Authorization: Bearer <access_token>` header alongside plugin `mcp_config.json` and `plugin-secrets.json` in `cmd/hatchery-guest/secrets.go` makes Mobbin MCP tools reliably available inside Firecracker microVMs.
3. **Out-of-band `ApprovedDesignBundleKey` storage & `96 KiB` chunked cross-runner materialization (PR #40, `fix/out-of-band-approved-design-bundle`):** Multi-board PNG + animated `.webp` design bundles exceeded comfortable Hatchet task state payload sizes and single-`argv` shell command limits (`MAX_ARG_STRLEN = 128 KiB` on Linux). Persisting the `.tar.gz` out-of-band under `<trajectoryDir>/design-bundles/<sha256>.tar.gz` (`0600`) with only a 64-char `ApprovedDesignBundleKey` in `devFlowState` (`< 15 KB`) and streaming materialization in `96 KiB` base64 chunks into `.hatchery/design/approved/` eliminated payload and `argv` limits across both Firecracker and macOS workers.
4. **Dedicated RFC 7591 + PKCE Mobbin OAuth client in `deploy/sync-mobbin-oauth.sh` (PR #41, `fix/dedicated-mobbin-oauth-pkce`):** Mirroring Antigravity Desktop's Keychain OAuth entry onto `homedesktop` caused Supabase refresh-token family collisions whenever desktop and runner both refreshed tokens. Rewriting `deploy/sync-mobbin-oauth.sh` to perform standalone RFC 9728 / RFC 8414 / RFC 7591 Dynamic Client Registration + OAuth 2.1 PKCE (`S256`, `scope="openid offline_access"`) mints an isolated **`Hatchery Runner`** session completely independent of Antigravity Desktop.

---

## 9. Verification & Rollout Evidence

All three Wave 7 Staging E2E verification axes passed before enabling Production:

| Verification Axis | Target Repo / Ticket | Hatchet Run / PRs | Key Evidence |
| :--- | :--- | :--- | :--- |
| **iOS UI Full 12-Node Flow** | `hatchery-ios-test` (`SAC-448`) | Staging run [`610fd4b0-a0e9-44b9-ad3f-6d5935b91c98`](https://homedesktop.tailde98db.ts.net:8450/tenants/ce03329f-4576-4d68-bdef-60f5befa97f0/runs/610fd4b0-a0e9-44b9-ad3f-6d5935b91c98) · [Proposal PR #16](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-ios-test/pulls/16) · [Design PR #17](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-ios-test/pulls/17) · [Code PR #18](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-ios-test/pulls/18) | Proposal PR #16: 3 `393x852` concept `.png` boards + 11 live Mobbin URLs. Design PR #17: 3 state `.png` boards + `952 KB` animated `.webp` storyboard. Code PR #18: 4 real iPhone Simulator `.png` screenshots + `982 KB` animated `.webp` Simulator motion recording. `0` `.hatchery/` diff files, `0` unredacted ATIF secrets, `12/12 COMPLETED`, Linear `Done`. |
| **Non-iOS Regression Canary** | `hatchery-test` (`verify-staging-e2e.sh`) | Staging run [`eb8105cf-f28b-4b55-a688-ef09f2cf745b`](https://homedesktop.tailde98db.ts.net:8450/tenants/ce03329f-4576-4d68-bdef-60f5befa97f0/runs/eb8105cf-f28b-4b55-a688-ef09f2cf745b) | `ui_design: null`, zero Mobbin/mockup overhead, `12/12 COMPLETED`. |
| **iOS Non-UI Fast-Path** | `hatchery-ios-test` (`SAC-450`) | Staging run [`8202db7c-a19a-4d8b-9255-457c057faa96`](https://homedesktop.tailde98db.ts.net:8450/tenants/ce03329f-4576-4d68-bdef-60f5befa97f0/runs/8202db7c-a19a-4d8b-9255-457c057faa96) · [Proposal PR #20](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-ios-test/pulls/20) · [Design PR #21](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-ios-test/pulls/21) · [Code PR #22](https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-ios-test/pulls/22) | `CalcKit.median` headless Swift library API classified `ui_impact: false`; `0` Proposal/Design attachments, `0` Mobbin MCP calls & `0` `hatchery-mockup` executions in ATIF, `has_approved_design_mockups: false`, `0` `.hatchery/` diff files, `12/12 COMPLETED`, Linear `Done`. |
| **Production Enablement** | `polestr` (`SAC-418`) | `/etc/hatchery/projects.json` (Prod) | Enabled with `design_system_path: "docs/design/design-system.md"`, `screens_path: "docs/design/ui-design-and-interactions.md"`, `mobbin_collections: ["All saved"]`, `mockup_viewport: "393x852"`. |

---

## 10. Delivery Breakdown (`SAC-400`, Shipped PRs #27–#43)

All Epic `SAC-400` features, Wave 7 hardening fixes, Staging E2E verifications, and Production `polestr` enablement have shipped to `main` and Production:

| Track / Order | Issue | Scope | PR / Status |
| :--- | :--- | :--- | :--- |
| **Feature 1** | [SAC-401](https://linear.app/sachinkundu/issue/SAC-401/feature-1-project-uiux-configuration-and-headless-mobbin-mcpskills) | **iOS UI/UX Config, Non-iOS Skip Seam & Headless Mobbin Sandbox Plumbing** | Done |
| 1.1 | [SAC-406](https://linear.app/sachinkundu/issue/SAC-406/slice-11-add-projectconfiguidesign-schema-fail-closed-validation-and) | `ProjectConfig.UIDesign` (`platform`/`provider` iOS-only Mobbin + non-iOS skip) & `dev-flow` wiring | PR #27 |
| 1.2 | [SAC-407](https://linear.app/sachinkundu/issue/SAC-407/slice-12-add-credentialmobbin-mobbin-ephemeral-home-mobbin-mcpskills) | `CredentialMobbin`, host OAuth cache, ephemeral `HOME` Mobbin MCP/skills seeding & scrubbing | PR #29 (+ PR #39) |
| 1.3 | [SAC-410](https://linear.app/sachinkundu/issue/SAC-410/slice-13-bundle-pinned-mobbinskills-in-guest-image-add-deploysync) | Pinned `mobbin/skills` in `internal/rootfs/overlay.go`, `sync-mobbin-oauth.sh` & iOS-only auth escalation | PR #32 (+ PR #41) |
| **Feature 2** | [SAC-402](https://linear.app/sachinkundu/issue/SAC-402/feature-2-deterministic-design-token-mockup-and-animated-motion) | **Deterministic iOS Mockup & Spring Motion Renderer (`hatchery-mockup`)** | Done |
| 2.1 | [SAC-408](https://linear.app/sachinkundu/issue/SAC-408/slice-21-build-cmdhatchery-mockup-deterministic-htmlcss-design-token) | `cmd/hatchery-mockup` offline iPhone `393×852` `.png` & spring animated `.webp` CLI + validator | PR #30 |
| 2.2 | [SAC-411](https://linear.app/sachinkundu/issue/SAC-411/slice-22-bake-headless-chromium-uiicon-fonts-and-hatchery-mockup-into) | `deploy/ios-planning.Dockerfile` + `internal/rootfs/overlay.go` Chromium/fonts/`hatchery-mockup` & LRU-pinned `ios-planning.ext4` | PR #33 (+ PR #38) |
| **Feature 3** | [SAC-403](https://linear.app/sachinkundu/issue/SAC-403/feature-3-visual-mockup-pr-publishing-on-proposal-and-design-prs-cross) | **Visual Mockup PR Publishing & Linux → macOS Approved Mockup Handoff** | Done |
| 3.1 | [SAC-409](https://linear.app/sachinkundu/issue/SAC-409/slice-31-generalize-pr-visual-bundle-extraction-and-forgejo-inline) | Generalize visual bundle publishing & inline `.webp` to `[Proposal]` & `[Design]` PRs (no-op when skipped) | PR #28 |
| 3.2 | [SAC-412](https://linear.app/sachinkundu/issue/SAC-412/slice-32-cross-runner-approved-design-mockup-persistence-into) | Out-of-band `ApprovedDesignBundleKey` & `96 KiB` chunked `.hatchery/design/approved/` materialization | PR #31 (+ PR #40) |
| **Feature 4** | [SAC-404](https://linear.app/sachinkundu/issue/SAC-404/feature-4-uiux-designer-prompts-motion-and-delight-contract-animated) | **iOS UI/UX Prompts, SwiftUI Motion Spec, Simulator `.webp` Demo & Design QA** | Done |
| 4.1 | [SAC-413](https://linear.app/sachinkundu/issue/SAC-413/slice-41-upgrade-proposertmpl-and-proposal-reviewertmpl-for-per-ticket) | `proposer*.tmpl`: iOS-gated Mobbin search/collections, `ui_impact` fast-path & 2–3 Explore boards | PR #34 |
| 4.2 | [SAC-414](https://linear.app/sachinkundu/issue/SAC-414/slice-42-upgrade-designertmpl-design-reviewertmpl-and-spec-taskstmpl) | `designer*.tmpl` & `spec_tasks*.tmpl`: iOS states, SwiftUI Motion/Haptic Delight spec & token review | PR #35 |
| 4.3 | [SAC-415](https://linear.app/sachinkundu/issue/SAC-415/slice-43-upgrade-demo-plannertmpl-implementertmpl-pr-feedbacktmpl-and) | `demo_planner`/`implementer`/`pr_feedback`/`demo_verifier`: locked `simctl` `.webp` demos & Criterion 5 Design QA | PR #36 |
| **Feature 5** | [SAC-405](https://linear.app/sachinkundu/issue/SAC-405/feature-5-harbor-uiux-eval-gates-taste-compounding-and-live) | **Harbor iOS UI/UX Evals, Taste Compounding & Staging/Prod Rollout** | Done |
| 5.1 | [SAC-416](https://linear.app/sachinkundu/issue/SAC-416/slice-51-add-harbor-uiux-positive-and-negative-control-eval-tasks-and) | Harbor iOS UI positive + non-iOS/non-UI negative-control evals & `compound-flow` `DesignSystemPath` compounding | PR #37 |
| 5.2 | [SAC-417](https://linear.app/sachinkundu/issue/SAC-417/slice-52-ops-sync-mobbin-oauth-to-homedesktop-and-run-live-staging-e2e) | Standalone PKCE Mobbin OAuth sync & Wave 7 Staging E2E (`SAC-448`, `SAC-450`, `hatchery-test` canary) | Done |
| 5.3 | [SAC-418](https://linear.app/sachinkundu/issue/SAC-418/slice-53-ops-configure-polestr-design-systemscreens-curated-mobbin) | Configure `polestr` Production `ui_design`, promote to Prod & update living docs | PR #42 (+ PR #43) |
