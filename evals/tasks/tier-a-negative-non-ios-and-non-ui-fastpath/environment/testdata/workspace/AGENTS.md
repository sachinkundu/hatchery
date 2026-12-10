# Polestr iOS Repository

- `Sources/PolestrCore/` contains pure headless SwiftData models, migrations, and data serializers (no SwiftUI imports).
- `Sources/PolestrUI/` contains SwiftUI screens governed by `docs/design-system.md` and `docs/screens.md`.
- Headless `PolestrCore` tickets with zero UI changes MUST set `ui_impact: false` in `.openspec.yaml` and skip Mobbin and mockup generation completely.
