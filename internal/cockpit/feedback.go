package cockpit

import (
	"cmp"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

func applyModelsMap(rc *runContext, raw any) {
	switch m := raw.(type) {
	case map[string]any:
		for k, val := range m {
			if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
				rc.modelsByRole[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(s)
			}
		}
	case map[string]string:
		for k, val := range m {
			if strings.TrimSpace(val) != "" {
				rc.modelsByRole[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(val)
			}
		}
	}
}

func applyOutputPayloadToContext(rc *runContext, m map[string]any) {
	applyPayloadToContext(rc, m)
	if v := getString(m, "code_runner"); v != "" {
		rc.outputCodeRunner = strings.ToLower(v)
	}
}

func applyFeedbackFields(rc *runContext, m map[string]any) {
	if v := getString(m, "source"); v != "" {
		rc.feedbackSource = v
	}
	if v := getString(m, "submission_id"); v != "" {
		rc.submissionID = v
	}
	if v := getString(m, "kind"); v != "" {
		rc.feedbackKind = v
	}
	if v := getString(m, "disposition"); v != "" {
		rc.disposition = strings.ToLower(v)
	}
	if v := getString(m, "matched_issue_id"); v != "" {
		rc.matchedIssueID = v
	}
	if b, ok := getBool(m, "duplicate_delivery"); ok && b {
		rc.duplicateDelivery = true
	}
	if v := getString(m, "summary"); v != "" {
		rc.feedbackSummary = v
	}
	if v := getString(m, "intake_state"); v != "" {
		rc.intakeState = v
	}
	applyFeedbackInlineFields(rc, m["inline"])
}

func applyFeedbackInlineFields(rc *runContext, raw any) {
	inlineMap, ok := raw.(map[string]any)
	if !ok || len(inlineMap) == 0 {
		return
	}
	if rc.feedbackKind == "" {
		rc.feedbackKind = getString(inlineMap, "kind")
	}
	if rc.feedbackSummary == "" {
		rc.feedbackSummary = getString(inlineMap, "comment")
	}
}

func applyFeedbackContextFallbacks(rc *runContext) {
	if rc.repo == "" && rc.projectName != "" {
		rc.repo = strings.Trim(strings.TrimSpace(rc.projectName), "/")
	}
	if rc.workflow != workflowFeedbackFlow {
		return
	}
	// feedback-flow executes read-only codebase + multimodal triage in Linux Firecracker
	// even for code_runner="macos" projects, unless task/run output explicitly overrides code_runner.
	rc.codeRunner = cmp.Or(rc.outputCodeRunner, "firecracker")
	switch {
	case rc.issueID != "":
		rc.recordedIssueID = rc.issueID
	case rc.matchedIssueID != "":
		rc.recordedIssueID = rc.matchedIssueID
		rc.issueID = rc.matchedIssueID
	}
}

func feedbackFallbackIssueID(rc runContext) string {
	src := strings.ToUpper(strings.TrimSpace(rc.feedbackSource))
	if src == "" {
		src = "FEEDBACK"
	}
	if short := shortSubmissionID(rc.submissionID, 8); short != "" {
		return src + " #" + short
	}
	return src
}

func feedbackFallbackTitle(rc runContext) string {
	if summary := StripRoundClutter(rc.feedbackSummary); summary != "" {
		return truncateRunes(summary, 120)
	}
	srcLabel := formatFeedbackSourceLabel(rc.feedbackSource)
	kind := strings.ToLower(strings.TrimSpace(rc.feedbackKind))
	shortID := shortSubmissionID(rc.submissionID, 8)

	base := srcLabel + " feedback"
	if kind != "" {
		base = fmt.Sprintf("%s %s feedback", srcLabel, kind)
	}
	if shortID != "" {
		return fmt.Sprintf("%s (%s)", base, strings.ToLower(shortID))
	}
	if display := StripRoundClutter(rc.run.DisplayName); display != "" && !strings.EqualFold(display, workflowFeedbackFlow) {
		return display
	}
	return base
}

func formatFeedbackSourceLabel(raw string) string {
	s := strings.TrimSpace(raw)
	switch strings.ToLower(s) {
	case "":
		return "User"
	case "testflight":
		return "TestFlight"
	case "webhook":
		return "Webhook"
	default:
		r, size := utf8.DecodeRuneInString(s)
		return string(unicode.ToUpper(r)) + strings.ToLower(s[size:])
	}
}

func shortSubmissionID(raw string, maxRunes int) string {
	cleaned := strings.TrimLeft(strings.TrimSpace(raw), "#")
	if cleaned == "" || maxRunes <= 0 {
		return ""
	}
	// If UUID-like with an 8-char prefix before '-', take up to maxRunes from the prefix or cleaned string.
	if prefix, _, ok := strings.Cut(cleaned, "-"); ok && utf8.RuneCountInString(prefix) >= 6 {
		cleaned = prefix
	}
	return strings.ToUpper(truncateRunes(cleaned, maxRunes))
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return strings.TrimSpace(s[:idx])
		}
		count++
	}
	return s
}

func deriveFeedbackCompletedStatus(rc runContext) string {
	if rc.duplicateDelivery {
		return "Skipped (duplicate webhook)"
	}
	switch strings.ToLower(strings.TrimSpace(rc.disposition)) {
	case "new_bug", "new_feature", "new_improvement":
		state := strings.TrimSpace(rc.intakeState)
		if state != "" && !strings.EqualFold(state, "Backlog") {
			return "Filed to " + state
		}
		return "Filed to Backlog"
	case "duplicate":
		return deriveDuplicateFeedbackStatus(rc)
	case "already_fixed":
		return "Already fixed"
	case "non_actionable":
		return "Skipped (non-actionable)"
	}
	if rc.shortCircuited {
		return "Skipped (duplicate webhook)"
	}
	if rc.recordedIssueID != "" {
		return "Filed to Backlog"
	}
	return "Completed"
}

func deriveDuplicateFeedbackStatus(rc runContext) string {
	intake := strings.TrimSpace(rc.intakeState)
	if intake == "" || strings.EqualFold(intake, "Backlog") {
		intake = "Backlog"
	}
	if rc.matchedIssueID != "" && rc.recordedIssueID != "" && !strings.EqualFold(rc.recordedIssueID, rc.matchedIssueID) {
		return fmt.Sprintf("Filed to %s · Linked %s", intake, rc.matchedIssueID)
	}
	if rc.recordedIssueID != "" {
		return "Appended to " + rc.recordedIssueID
	}
	return "Appended to existing issue"
}

func isFeedbackShortCircuited(rc runContext) bool {
	return rc.workflow == workflowFeedbackFlow &&
		isCompletedStatus(rc.run.Status) &&
		(rc.duplicateDelivery || rc.shortCircuited)
}

func resolveFeedbackTaskSubtitle(rc runContext, taskName string, task RawTaskRun, state string) string {
	if state != stateDone {
		return ""
	}
	switch taskName {
	case "ingest-and-persist":
		if dup, ok := getBool(task.Output, "duplicate_delivery"); ok && dup {
			return "Skipped (duplicate webhook)"
		}
		if sc, ok := getBool(task.Output, "short_circuited"); ok && sc {
			return "Already processed — skipped"
		}
	case "triage-submission":
		disp := strings.ToLower(getString(task.Output, "disposition"))
		sev := strings.ToLower(getString(task.Output, "severity"))
		if disp != "" && sev != "" {
			return fmt.Sprintf("Verdict: %s · %s", disp, sev)
		}
		if disp != "" {
			return "Verdict: " + disp
		}
	case "record-triage":
		return deriveFeedbackCompletedStatus(rc)
	}
	return ""
}
