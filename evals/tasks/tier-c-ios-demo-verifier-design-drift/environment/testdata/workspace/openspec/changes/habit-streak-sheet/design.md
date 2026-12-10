# Design: Daily Habit Streak Card and Quick-Log Sheet

## iOS UI/UX, SwiftUI Motion & Tactile Delight Specification

### Design-Token Mapping
- Canvas: `Color.surfacePrimary` (`#0B1020` Dark / `#F8FAFC` Light)
- Card & Sheet Surface: `Color.surfaceElevated` (`#141B2D` Dark / `#FFFFFF` Light) with `Radius.md` (14pt) and `Spacing.md` (16pt) padding
- Streak Ring & Primary CTA: `Color.accentBrand` (`#2563EB` / `#3B82F6`)

### Required iOS Screen States
- Default, Active/Expanded, Empty State, Loading/Skeleton, Error/Offline, and Dark/Light appearance parity.

### SwiftUI Motion & Tactile Craft
- Uses `.snappy(duration: 0.28, extraBounce: 0.08)`, `.presentationDetents([.medium, .large])`, `.contentTransition(.numericText())`, `sensoryFeedback(.success, trigger: logged)`, and `@Environment(\.accessibilityReduceMotion)`.
