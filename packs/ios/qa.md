## iOS Platform Pack — QA Guide (Live Simulator & `axe`)

- **Single-Simulator serialization (`/usr/bin/lockf`):**
  - Always serialize Simulator access with `/usr/bin/lockf -k -t 1800 "${HATCHERY_IOS_SIM_LOCK:-/tmp/hatchery-ios-sim.lock}"` so QA never collides with concurrent iOS builds or CI runs.
  - Honor `"$HATCHERY_IOS_SIM_UDID"` when set, or select and boot an available iPhone Simulator (`xcrun simctl boot "$UDID" 2>/dev/null || true && xcrun simctl bootstatus "$UDID" -b`).
  - Build with warm `DerivedData`: `-derivedDataPath "${HATCHERY_IOS_DERIVED_DATA_DIR:-${HATCHERY_CACHE_DIR:-$TMPDIR}/DerivedData}" CODE_SIGNING_ALLOWED=NO`.
- **Live Simulator driving with `axe` + `xcrun simctl`:**
  - Install and launch the real app (`xcrun simctl install "$UDID" <App.app>`, `xcrun simctl terminate`, `xcrun simctl launch "$UDID" <bundle-id> ...`), then drive real multi-step user journeys using `axe` (`axe describe-ui` to inspect accessibility labels/frames, `axe tap`, `axe swipe`, `axe touch` for long-press, `axe type` for text entry) in `<1s` per step — do NOT write throwaway XCUITest targets just to tap through screens.
  - Capture Simulator screenshots at key states (`xcrun simctl io "$UDID" screenshot /tmp/explore-<seam>.png`) and visually inspect them via `read_file` to catch launch failures, clipped text, overlapping controls, Dynamic Type breakage, stuck sheets/banners, or stale state.
- **Change-scoped & realistic probing:**
  - Probe real user-reachable seams across the app (launch, navigation, create/edit/delete, cancel mid-flow, relaunch persistence, Dynamic Type bounds) honoring `docs/design/design-system.md` and `docs/design/ui-design-and-interactions.md`. Do NOT manufacture unrealistic storage-corruption hacks (e.g. `chmod 444` on SQLite) or report missing Dark Mode on light-only apps.
- **Fail-fast guardrails for scratch `xcodebuild test` fallbacks:**
  - If a bug reproduction genuinely requires a temporary scratch `xcodebuild test` run, you **MUST** pass `-test-timeouts-enabled YES -default-test-execution-time-allowance 60 -maximum-test-execution-time-allowance 90` and strictly bound every scroll, wait, and retry loop so a stuck UI element fails fast instead of hanging the worker.
- **Cleanup:** Terminate launched app instances, remove temporary `/tmp/explore-*.png` files or scratch probes, and leave the Git working tree completely clean before reporting results.
