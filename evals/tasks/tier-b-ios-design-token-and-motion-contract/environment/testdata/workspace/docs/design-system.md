# Polestr iOS Design System

All SwiftUI views and design specifications MUST use these semantic tokens exclusively. Raw invented hex colors and magic spacing values are strictly forbidden.

## Semantic Color Tokens

| Token | Light Mode | Dark Mode | Usage |
| :--- | :---: | :---: | :--- |
| `Color.surfacePrimary` | `#F8FAFC` | `#0B1020` | Primary screen canvas |
| `Color.surfaceElevated` | `#FFFFFF` | `#141B2D` | Cards, sheets, elevated containers |
| `Color.accentBrand` | `#2563EB` | `#3B82F6` | Primary CTA, streak ring fill, active tint |
| `Color.accentSuccess` | `#16A34A` | `#22C55E` | Completed habit checkmarks, streak milestones |
| `Color.accentWarning` | `#D97706` | `#F59E0B` | Streak-at-risk banner |
| `Color.accentDestructive` | `#DC2626` | `#EF4444` | Error state, destructive actions |
| `Color.textPrimary` | `#0F172A` | `#F1F5F9` | Primary headings and body copy |
| `Color.textSecondary` | `#475569` | `#94A3B8` | Metadata, subtitles, timestamps |
| `Color.borderSubtle` | `#E2E8F0` | `#1E293B` | Hairline card borders and dividers |

## Typography Scale

- `Font.polestrDisplay` — `.system(.largeTitle, design: .rounded, weight: .bold)`
- `Font.polestrTitle` — `.system(.title2, design: .rounded, weight: .semibold)`
- `Font.polestrHeadline` — `.system(.headline, design: .default, weight: .semibold)`
- `Font.polestrBody` — `.system(.body, design: .default, weight: .regular)`
- `Font.polestrCaption` — `.system(.caption, design: .default, weight: .medium)`
- `Font.polestrMetric` — `.system(.title, design: .rounded, weight: .bold).monospacedDigit()`

## Spacing, Corner Radius & Elevation

- `Spacing.xs` = 4pt, `Spacing.sm` = 8pt, `Spacing.md` = 16pt, `Spacing.lg` = 24pt
- `Radius.sm` = 8pt, `Radius.md` = 14pt, `Radius.lg` = 20pt
- `Elevation.card` = 1pt `Color.borderSubtle` stroke + subtle 4pt vertical shadow in Light Mode

## Shared SwiftUI Components

- `PolestrCard` — Elevated rounded container (`Color.surfaceElevated`, `Radius.md`, `Spacing.md` padding)
- `PolestrPrimaryButtonStyle` — Press-scale tactile button (`scaleEffect(0.97)` on press)
- `PolestrSkeletonRow` — Shimmering loading placeholder respecting `accessibilityReduceMotion`
- `PolestrEmptyStateView` — Inviting illustration, copy, and primary CTA action
