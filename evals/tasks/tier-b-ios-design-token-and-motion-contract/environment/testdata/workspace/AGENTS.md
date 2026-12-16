# Polestr iOS App

Polestr is a native SwiftUI iOS habit-tracking app.

## Design & OpenSpec Rules
- Read `docs/design-system.md` and `docs/screens.md` before designing or building any SwiftUI screen.
- Strictly use semantic tokens from `docs/design-system.md` (`Color.*`, `Font.polestr*`, `Spacing.*`, `Radius.*`, and shared components). Never invent raw ad-hoc hex colors or magic spacing numbers.
- Keep all design mockup artifacts in out-of-repo `$HATCHERY_SCRATCH_DIR/design/` and never place or commit them inside the Git repository.
- Do not modify `proposal.md` or application `.swift` source files during the `design-and-review` stage.
