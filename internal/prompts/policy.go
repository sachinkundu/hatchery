package prompts

import (
	"fmt"
	"strings"
)

const (
	testingPolicyGuide = "Follow the repository's testing policy in `AGENTS.md` (and `openspec/config.yaml` when present) and the **testing pyramid**: cover domain rules, validation, persistence, navigation/state, and view-model/rendering logic with fast deterministic unit tests that run in CI. Do **NOT** add or maintain flaky UI/XCUITest suites unless the repository's `AGENTS.md` and CI pipeline explicitly require them; for visual or UI-wiring proof, rely on deterministic unit/rendering tests plus the PR visual demo."

	iosSimMotionCaptureGuide = `Wrap Simulator commands in ` + "`/usr/bin/lockf -k -t 1800 /tmp/hatchery-ios-sim.lock`" + ` (honoring ` + "`\"$HATCHERY_IOS_SIM_LOCK\"`" + ` when set so ` + "`com.hatchery.ios-worker`" + ` and ` + "`com.forgejo.macos-runner`" + ` serialize cleanly onto the single Simulator), honor ` + "`\"$HATCHERY_IOS_SIM_UDID\"`" + ` (or select/boot an available iPhone Simulator UDID via ` + "`xcrun simctl boot \"$UDID\" 2>/dev/null || true && xcrun simctl bootstatus \"$UDID\" -b`" + `), build with ` + "`-derivedDataPath \"${HATCHERY_IOS_DERIVED_DATA_DIR:-${HATCHERY_CACHE_DIR:-$TMPDIR}/DerivedData}\" CODE_SIGNING_ALLOWED=NO`" + `, downscale ` + "`.png`" + ` captures with ` + "`sips -Z 1280`" + `, and record deterministic SwiftUI transitions via ` + "`xcrun simctl io \"$UDID\" recordVideo`" + ` transcoded into ` + "`\"$HATCHERY_SCRATCH_DIR/demo/assets/<slug>-motion.webp\"`" + ` (` + "`<= 8 MiB`" + `, embedded inline via ` + "`![Caption](assets/<slug>-motion.webp)`" + ` in ` + "`\"$HATCHERY_SCRATCH_DIR/demo/demo.md\"`" + `) using ` + "`ffmpeg -vcodec libwebp -loop 0 -r 24 -q:v 75 -an`" + ` when ` + "`ffmpeg -hide_banner -encoders`" + ` supports ` + "`libwebp`" + ` or ` + "`ffmpeg`" + ` scaled PNG frame extraction (` + "`-vf \"fps=24,scale=590:-2\"`" + `) + ` + "`img2webp -loop 0 -d 42 -lossy -q 75`" + ` when Homebrew ` + "`ffmpeg`" + ` omits ` + "`libwebp`" + `. When recording animated ` + "`.webp`" + ` motion clips, keep UIKit/SwiftUI animations enabled (opt out of any UI-test ` + "`UIView.setAnimationsEnabled(false)`" + ` shortcut via the repo's keep-animations env flag or by launching the app directly).`
)

func testingPolicy() string {
	return testingPolicyGuide
}

func iosSimMotionCaptureRules() string {
	return iosSimMotionCaptureGuide
}

func verifyCommandsBlock(_, fastVerifyCmd, verifyCmd string) string {
	var lines []string
	if fast := strings.TrimSpace(fastVerifyCmd); fast != "" {
		lines = append(lines, fmt.Sprintf("Fast local verification command (fast static + unit checks): `%s`", fast))
	}
	if full := strings.TrimSpace(verifyCmd); full != "" {
		lines = append(lines, fmt.Sprintf("Project verification command: `%s`", full))
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n" + strings.Join(lines, "\n")
}

func localVerifyPolicy(ciMode, fastVerifyCmd, verifyCmd string) string {
	full := strings.TrimSpace(verifyCmd)
	fullLabel := "`make check`"
	if full != "" {
		fullLabel = fmt.Sprintf("`%s`", full)
	}
	fast := strings.TrimSpace(fastVerifyCmd)
	fastLabel := "fast static + unit test checks"
	if fast != "" {
		fastLabel = fmt.Sprintf("`%s`", fast)
	}

	if strings.TrimSpace(ciMode) == "local" {
		return fmt.Sprintf(
			"Run the project's full deterministic verification suite (%s) **once** after targeted checks pass (reusing build caches / `DerivedData` / `test-without-building` when possible).",
			fullLabel,
		)
	}
	return fmt.Sprintf(
		"Run %s plus any targeted test class directly touched by your change (reusing build caches / `DerivedData` / `test-without-building` when possible). Do **NOT** run the full repo-wide %s locally (even if `AGENTS.md` recommends it for human pre-push checks) — Hatchery runs the full authoritative CI suite **once** in `ci-and-fix` immediately after push.",
		fastLabel,
		fullLabel,
	)
}
