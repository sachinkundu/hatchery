package devflow

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/linear"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
)

var feedbackDemoModeMarkerPattern = regexp.MustCompile(`(?i)<!--\s*hatchery:demo-mode:(none|snapshot|motion)\s*-->`)

// parseFeedbackDemoModeMarker extracts a recommended demo mode embedded by feedback-flow
// (e.g. <!-- hatchery:demo-mode:none -->) from a Linear issue description.
func parseFeedbackDemoModeMarker(description string) string {
	m := feedbackDemoModeMarkerPattern.FindStringSubmatch(description)
	if len(m) != 2 {
		return ""
	}
	return workflowrt.NormalizeDemoMode(m[1])
}

type fastTrackDemoPlanVerdict struct {
	DemoMode string `json:"demo_mode"`
	Reason   string `json:"reason"`
	DemoPlan string `json:"demo_plan"`
}

func parseFastTrackDemoPlanVerdict(out workflowrt.AgyJSONOutput) (fastTrackDemoPlanVerdict, error) {
	if trimmed := strings.TrimSpace(string(out.StructuredOutput)); trimmed != "" && trimmed != "null" {
		if verdict, err := parseFastTrackDemoPlanJSON(trimmed); err == nil {
			return verdict, nil
		}
	}
	return parseFastTrackDemoPlanJSON(out.Response)
}

func parseFastTrackDemoPlanJSON(raw string) (fastTrackDemoPlanVerdict, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return fastTrackDemoPlanVerdict{}, fmt.Errorf("empty fast-track demo plan response")
	}
	verdict, err := workflowrt.UnmarshalJSONWithLineFallback[fastTrackDemoPlanVerdict](cleaned, func(v fastTrackDemoPlanVerdict) bool {
		return workflowrt.NormalizeDemoMode(v.DemoMode) != ""
	})
	if err != nil {
		return fastTrackDemoPlanVerdict{}, fmt.Errorf("parse fast-track demo plan JSON: %w", err)
	}
	mode := workflowrt.NormalizeDemoMode(verdict.DemoMode)
	if mode == "" || mode == workflowrt.DemoModeFull {
		return fastTrackDemoPlanVerdict{}, fmt.Errorf("invalid fast-track demo_mode %q (want none, snapshot, or motion)", verdict.DemoMode)
	}
	verdict.DemoMode = mode
	verdict.Reason = strings.TrimSpace(verdict.Reason)
	verdict.DemoPlan = strings.TrimSpace(verdict.DemoPlan)
	return verdict, nil
}

func runFastTrackPlanDemo(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
) error {
	forcedMode := workflowrt.NormalizeDemoMode(in.DemoMode)
	if forcedMode == workflowrt.DemoModeFull {
		forcedMode = ""
	}
	state.DemoPlanCycles++
	promptText, err := rt.RenderPrompt(prompts.DemoPlanner, state.DemoPlannerPromptData(""))
	if err != nil {
		return err
	}
	res, out, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, in, state, workflowrt.AgyStepSpec{
		Stage:        "plan-demo",
		Cycle:        state.DemoPlanCycles,
		Model:        in.Models.DemoPlanner,
		Mode:         workflowrt.AgyModePlan,
		PromptName:   prompts.DemoPlanner,
		Prompt:       promptText,
		JSONSchema:   prompts.FastTrackDemoPlanSchema,
		ResumeFrom:   state.WorkspaceJobID,
		Image:        state.PlanningRootfsImage(),
		RestoreState: "In Progress",
	})
	if err != nil {
		return err
	}
	if res.ID != "" {
		state.WorkspaceJobID = res.ID
	}
	verdict, err := parseFastTrackDemoPlanVerdict(out)
	if err != nil {
		// Fail open to "none" on unparseable classifier output if no explicit mode was requested,
		// so a small improvement never stalls on demo-mode classification.
		if forcedMode != "" {
			state.DemoMode = forcedMode
			state.DemoModeReason = "set by issue label or explicit demo override"
			state.Trace = append(state.Trace, fmt.Sprintf("plan-demo:fast-track:%s", state.DemoMode))
			return nil
		}
		ctx.Log(fmt.Sprintf("[plan-demo] fast-track classifier parse fallback to none: %v", err))
		state.DemoMode = workflowrt.DemoModeNone
		state.DemoModeReason = "fallback to none after unparseable demo-mode verdict"
		state.Trace = append(state.Trace, "plan-demo:fast-track:none")
		return nil
	}

	if forcedMode != "" {
		state.DemoMode = forcedMode
	} else {
		state.DemoMode = verdict.DemoMode
	}
	if verdict.Reason != "" {
		state.DemoModeReason = verdict.Reason
	}
	if state.DemoMode != workflowrt.DemoModeNone {
		state.FastTrackDemoPlan = verdict.DemoPlan
	} else {
		state.FastTrackDemoPlan = ""
	}
	ctx.Log(fmt.Sprintf("[plan-demo] fast-track demo_mode=%s (%s)", state.DemoMode, state.DemoModeReason))
	state.Trace = append(state.Trace, fmt.Sprintf("plan-demo:fast-track:%s", state.DemoMode))
	return nil
}

// maybeAutoDowngradeFastTrackDemoMode implements the deterministic Layer 3 diff guard:
// if a fast-track improvement was planned with snapshot/motion (without an explicit
// human override label) but the actual git diff touched zero UI/visual files, downgrade
// demo_mode to "none" before code-review boots a Simulator or demo runner.
func maybeAutoDowngradeFastTrackDemoMode(ctx hatchet.Context, in workflowrt.DevFlowInput, state *workflowrt.DevFlowState) {
	if state == nil || !state.FastTrack || state.SkipsDemo() {
		return
	}
	if workflowrt.NormalizeDemoMode(in.DemoMode) != "" {
		return
	}
	if len(state.LastChangedFiles) == 0 {
		return
	}
	for _, f := range state.LastChangedFiles {
		if isLikelyVisualOrUIFile(f, state.UsesMacOSCodeRunner()) {
			return
		}
	}
	prev := state.EffectiveDemoMode()
	state.DemoMode = workflowrt.DemoModeNone
	state.DemoModeReason = fmt.Sprintf("auto-downgraded from %s: diff touched no UI/visual files", prev)
	state.FastTrackDemoPlan = ""
	state.Trace = append(state.Trace, "demo:auto-downgrade:none")
	ctx.Log(fmt.Sprintf("[apply-change] %s", state.DemoModeReason))
}

func isLikelyVisualOrUIFile(rawPath string, isMacOS bool) bool {
	norm := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(rawPath), `\`, "/"), "./")
	if norm == "" || isNonRuntimeTestOrCIFile(norm) || isDemoMetaFile(norm) {
		return false
	}
	lower := strings.ToLower(norm)
	ext := path.Ext(lower)
	base := path.Base(lower)

	// Storyboards, XIBs, Asset Catalogs, and web/UI templates are always visual.
	switch ext {
	case ".storyboard", ".xib", ".tsx", ".jsx", ".vue", ".svelte", ".html", ".css", ".scss":
		return true
	}
	if strings.Contains(lower, ".xcassets/") {
		return true
	}

	// Directory-level UI signals.
	for _, dirToken := range []string{"/views/", "/screens/", "/components/", "/ui/", "/frontend/", "/web/", "/templates/"} {
		if strings.Contains("/"+lower, dirToken) {
			return true
		}
	}

	if isMacOS || ext == ".swift" {
		for _, hint := range []string{
			"view", "screen", "sheet", "card", "row", "bar", "button",
			"dialog", "modal", "popover", "cell", "header", "footer",
			"badge", "pill", "controller", "overlay", "canvas",
			"animation", "transition", "theme", "style", "design",
		} {
			if strings.Contains(base, hint) {
				return true
			}
		}
		return false
	}

	// For non-iOS Go/CLI projects, cmd/ changes may affect CLI terminal output.
	return strings.HasPrefix(lower, "cmd/")
}

func formatFastTrackStartComment(state workflowrt.DevFlowState, issue linear.Issue) string {
	var b strings.Builder
	reason := strings.TrimSpace(state.FastTrackReason)
	switch {
	case issue.HasLabel("improvement") || strings.Contains(strings.ToLower(reason), "improvement"):
		b.WriteString("Starting in **fast-track mode** because this issue is labeled **Improvement** (without **Feature**) and no comment requested the full dev flow.\n\n")
		b.WriteString("Skipping the separate Proposal, Design, and Specs stages and going straight to implementation and PR review.")
		if line := formatFastTrackDemoSummaryLine(state.DemoMode, state.DemoModeReason); line != "" {
			b.WriteString(" ")
			b.WriteString(line)
		}
		b.WriteString(" To run the full dev flow instead, add the **Feature** label or mention it in a comment before moving the issue to Todo.")
	default:
		if reason != "" {
			fmt.Fprintf(&b, "Starting in **fast-track mode** (%s).\n\n", reason)
		} else {
			b.WriteString("Starting in **fast-track mode** as requested when this run started.\n\n")
		}
		b.WriteString("Skipping the separate Proposal, Design, and Specs stages and going straight to implementation and PR review.")
		if line := formatFastTrackDemoSummaryLine(state.DemoMode, state.DemoModeReason); line != "" {
			b.WriteString(" ")
			b.WriteString(line)
		}
	}
	return b.String()
}

func formatFastTrackOverrideComment(_ workflowrt.DevFlowState) string {
	return "Starting the **full dev flow** (Proposal, Design, and Specs) based on your comment, overriding the **Improvement** fast-track default."
}

func formatFastTrackDemoSummaryLine(mode, reason string) string {
	norm := workflowrt.NormalizeDemoMode(mode)
	if norm == "" || norm == workflowrt.DemoModeFull {
		return ""
	}
	trimmedReason := strings.TrimRight(strings.TrimSpace(reason), ".")
	switch norm {
	case workflowrt.DemoModeNone:
		if trimmedReason != "" {
			return fmt.Sprintf("Visual demo is skipped (%s).", trimmedReason)
		}
		return "Visual demo is skipped."
	case workflowrt.DemoModeSnapshot:
		if trimmedReason != "" {
			return fmt.Sprintf("Visual demo: **Snapshot** — %s.", trimmedReason)
		}
		return "Visual demo: **Snapshot** (static screenshots)."
	case workflowrt.DemoModeMotion:
		if trimmedReason != "" {
			return fmt.Sprintf("Visual demo: **Motion** — %s.", trimmedReason)
		}
		return "Visual demo: **Motion** (short recording + keyframes)."
	default:
		return ""
	}
}

func formatFastTrackNoDemoPRBody(state workflowrt.DevFlowState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s — %s\n\n", state.IssueID, state.Title)
	if state.IssueURL != "" {
		fmt.Fprintf(&b, "- **Linear Issue:** [%s](%s)\n", state.IssueID, state.IssueURL)
	}
	if state.FastTrack {
		b.WriteString("- **Workflow:** Fast-Track Improvement (OpenSpec ceremony skipped)\n")
	}
	if reason := strings.TrimSpace(state.DemoModeReason); reason != "" {
		fmt.Fprintf(&b, "- **Visual Demo:** Skipped (`demo_mode=none` — %s)\n", reason)
	} else {
		b.WriteString("- **Visual Demo:** Skipped (`demo_mode=none`)\n")
	}
	if summary := strings.TrimSpace(state.Diff); summary != "" {
		fmt.Fprintf(&b, "\n### Summary\n\n%s\n", workflowrt.TruncateText(summary, 4000))
	}
	if included := workflowrt.FormatIncludedIssuesPRSection(state); included != "" {
		b.WriteString("\n")
		b.WriteString(included)
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String()) + "\n"
}
