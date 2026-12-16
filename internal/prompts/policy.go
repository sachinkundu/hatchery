package prompts

import (
	"fmt"
	"strings"
)

const (
	testingPolicyGuide = "Follow the repository's testing policy in `AGENTS.md` (and `openspec/config.yaml` when present) and the **testing pyramid**: cover domain rules, validation, persistence, navigation/state, and view-model/rendering logic with fast deterministic unit tests that run in CI. Do **NOT** add or maintain flaky UI/XCUITest suites unless the repository's `AGENTS.md` and CI pipeline explicitly require them; for visual or UI-wiring proof, rely on deterministic unit/rendering tests plus the PR visual demo."
)

func testingPolicy() string {
	return testingPolicyGuide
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
