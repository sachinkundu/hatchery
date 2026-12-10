# Proposal: Daily Habit Streak Card and Quick-Log Sheet

## Why
Users currently need three taps to log a daily habit and cannot see their weekly streak momentum at a glance on `TodayView`.

## What Changes
- Introduce the redesigned Daily Habit Streak Card at the top of `TodayView` using Direction B (Compact Streak Ring + Detent Quick-Log Sheet).
- Present `QuickLogSheet` using `.presentationDetents([.medium, .large])` with `.presentationCornerRadius(Radius.lg)` for rapid one-tap completion.

## Capabilities
### New Capabilities
- `habit-streak-card`: Compact daily streak summary card with animated ring progress and numeric streak counter.
- `quick-log-sheet`: Detent-based quick-logging sheet with haptic feedback and offline retry recovery.

## Impact
- Modifies `TodayView` and adds `QuickLogSheet` using strictly `docs/design-system.md` tokens.
