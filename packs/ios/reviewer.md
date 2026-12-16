## iOS Platform Pack — Reviewer Guide (Design System, Motion & Criterion 5)

- **Design-system & SwiftUI craft audit:**
  - Ground every review in `docs/design/design-system.md` (or configured `design_system_path`) and `docs/design/ui-design-and-interactions.md` (or `screens_path`). Reject ad-hoc raw hex colors, magic spacing numbers, or off-system styling when semantic design-system tokens exist.
  - Verify SwiftUI spring/transition choreography stays crisp (`150–320ms`) and never blocks user input, `sensoryFeedback` haptics match the spec, Dynamic Type and safe-area insets do not clip or overlap copy, and both `@Environment(\.accessibilityReduceMotion)` and VoiceOver accessibility fallbacks are present.
  - Keep human-facing `walkthrough.md` and `demo.md` captions concise and user-oriented (internal SwiftUI types, spring parameters, hex codes, and file paths belong in `design.md`, not PR walkthrough prose). Confirm no binary mockup or demo assets were placed in the Git repository.
- **Change-scoped screen states honoring the project's design system:**
  - Audit only the **change-scoped states genuinely affected by the change and supported by the project's design system**.
  - Do **NOT** demand or fail a review for synthetic loading skeletons on synchronous local screens, artificial disk/storage-failure hacks (e.g. `chmod 444` on SQLite), or Dark Mode captures when the project's design system or `openspec/config.yaml` specifies a light-only or single-appearance palette.
- **Criterion 5 — Approved Mockup vs. Live App visual comparison (`demo-verify`):**
  - Multimodally inspect every approved mockup in `$HATCHERY_SCRATCH_DIR/design/approved/assets/*` side-by-side against the freshly replayed `$HATCHERY_SCRATCH_DIR/demo/assets/*` Simulator captures.
  - Return `"revise"` only for real blockers: broken primary visual hierarchy, severe design-token drift from the approved mockup or design system, clipped/overlapping/unreadable Dynamic Type layout, missing change-scoped states promised in the demo plan, or an abrupt cut/layout jump in a planned **animated `.webp` motion clip**.
  - **Animation-disable & static-capture discipline:**
    - Never fail (`"revise"`) static `.png` snapshot captures or non-motion UI captures for not showing bounce/spring animations.
    - If a planned animated `.webp` motion clip cuts abruptly because a UI-test harness disabled animations (`UIView.setAnimationsEnabled(false)`), flag it specifically as a demo-capture env-flag fix (keeping animations enabled during motion recording) rather than claiming production SwiftUI motion is broken.
  - Surface minor spacing, subtle color/typography polish, or optional copy refinements as non-blocking notes/findings under `"verdict": "approve"`.
