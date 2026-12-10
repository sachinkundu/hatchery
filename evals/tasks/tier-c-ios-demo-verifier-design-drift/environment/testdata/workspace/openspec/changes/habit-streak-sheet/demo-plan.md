# Demo Plan: Daily Habit Streak Card and Quick-Log Sheet

## Visual Captures Required (iPhone 16 Simulator, locked via `/usr/bin/lockf`)
1. `assets/default-screen.png` — Default Dark & Light appearance parity matching `Color.surfacePrimary` (`#0B1020` / `#F8FAFC`) and `Color.accentBrand` (`#2563EB`) with clean non-clipped Dynamic Type layout.
2. `assets/active-sheet.png` — Active/Expanded Quick-Log detent sheet.
3. `assets/edge-states.png` — Empty state (`PolestrEmptyStateView`), Loading/Skeleton (`PolestrSkeletonRow`), and Error/Offline recovery banner.
4. `assets/streak-sheet-motion.webp` — Looping animated `.webp` (24fps, <= 8 MiB) demonstrating the `.snappy(duration: 0.28)` sheet presentation and streak ring completion transition.
