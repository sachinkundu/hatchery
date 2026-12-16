package workflowrt

import (
	"fmt"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/prompts"
)

const minorTriageSchema = `{"type":"object","properties":{"decisions":{"type":"array","items":{"type":"object","properties":{"index":{"type":"integer"},"decision":{"type":"string","enum":["ignore","must_fix"]},"rationale":{"type":"string"}},"required":["index","decision","rationale"]}}},"required":["decisions"]}`

type MinorTriageDecision struct {
	Index     int    `json:"index"`
	Decision  string `json:"decision"`
	Rationale string `json:"rationale"`
}

type MinorTriageVerdict struct {
	Decisions []MinorTriageDecision `json:"decisions"`
}

type MinorTriageSpec struct {
	Workflow     string
	Stage        string
	Cycle        int
	AuthorRole   string
	AuthorModel  string
	ResumeFrom   string
	Image        string
	RestoreState string
}

// TriageReviewVerdictIfNeeded applies severity-based triage to a reviewer verdict:
//   - If verdict is "approve", returns it unchanged.
//   - Case A: If verdict is "revise" with only non-blocking findings
//     (medium/minor/low/info/nit/suggestion by default, or the flow's configured
//     ReviewPolicy) and no blocking findings or unstructured issues, runs a
//     read-only confirmation turn with the stage's author role. If all items are
//     confirmed "ignore", overrides verdict to "approve" with resolution
//     metadata; if any are "must_fix", narrows feedback to those items only; if
//     the confirmation step or parsing fails, fails closed to blocking revision.
//   - Case B: If verdict has blocking findings alongside non-blocking findings,
//     formats feedback so blocking findings are required and non-blocking
//     findings are explicitly optional.
func TriageReviewVerdictIfNeeded(
	ctx hatchet.DurableContext,
	rt Runtime,
	in DevFlowInput,
	state *DevFlowState,
	spec MinorTriageSpec,
	verdict ReviewVerdict,
) (ReviewVerdict, float64) {
	return NewBaseFlow(rt).TriageReviewVerdictIfNeeded(ctx, in, state, spec, verdict)
}

// TriageReviewVerdictIfNeeded applies this BaseFlow's ReviewPolicy to triage a
// reviewer verdict.
func (b BaseFlow) TriageReviewVerdictIfNeeded(
	ctx hatchet.DurableContext,
	in DevFlowInput,
	state *DevFlowState,
	spec MinorTriageSpec,
	verdict ReviewVerdict,
) (ReviewVerdict, float64) {
	rt := b.Runtime
	if verdict.Verdict != "revise" {
		return verdict, 0
	}

	classified := b.ClassifyReviewFindings(verdict)
	if len(classified.Blocking) > 0 {
		if len(classified.NonBlocking) > 0 {
			verdict.Feedback = FormatMixedSeverityFeedback(classified)
			state.Trace = append(state.Trace, fmt.Sprintf("minor-triage:%s:%d:mixed-blocking", spec.Stage, spec.Cycle))
		}
		return verdict, 0
	}

	// Empty-findings or unstructured Issues-only "revise" verdicts fail closed as blocking.
	if len(classified.NonBlocking) == 0 || len(verdict.Issues) > 0 {
		return verdict, 0
	}

	promptText := buildMinorTriagePrompt(state, spec, classified.NonBlocking)
	res, out, err := RunAgyStepWithAuthEscalation(ctx, rt, in, state, AgyStepSpec{
		Workflow:     spec.Workflow,
		Stage:        spec.Stage + "-minor-triage",
		Cycle:        spec.Cycle,
		Model:        spec.AuthorModel,
		Mode:         AgyModePlan,
		PromptName:   prompts.Name("minor_triage"),
		Prompt:       promptText,
		JSONSchema:   minorTriageSchema,
		ResumeFrom:   spec.ResumeFrom,
		Image:        spec.Image,
		RestoreState: spec.RestoreState,
	})
	if res.ID != "" {
		if spec.Workflow == "bug-flow" || spec.Stage == "code-review" || spec.Stage == "demo-verify" {
			state.RecordCodeWorkspaceResult(res)
		} else {
			state.WorkspaceJobID = res.ID
		}
	}
	triageCost := rt.VerdictCostUSD(spec.AuthorModel, out)
	if err != nil {
		ctx.Log(fmt.Sprintf("[%s] cycle %d: minor-triage failed (%v); failing closed to blocking revision", spec.Stage, spec.Cycle, err))
		state.Trace = append(state.Trace, fmt.Sprintf("minor-triage:%s:%d:fail-closed", spec.Stage, spec.Cycle))
		return verdict, triageCost
	}

	decisions, err := parseAgyMinorTriageVerdict(out, len(classified.NonBlocking))
	if err != nil {
		ctx.Log(fmt.Sprintf("[%s] cycle %d: minor-triage parse failed (%v); failing closed to blocking revision", spec.Stage, spec.Cycle, err))
		state.Trace = append(state.Trace, fmt.Sprintf("minor-triage:%s:%d:fail-closed", spec.Stage, spec.Cycle))
		return verdict, triageCost
	}

	return applyMinorTriageDecisions(ctx, state, spec, verdict, classified.NonBlocking, decisions), triageCost
}

func applyMinorTriageDecisions(
	ctx hatchet.Context,
	state *DevFlowState,
	spec MinorTriageSpec,
	verdict ReviewVerdict,
	findings []ReviewFinding,
	decisions []MinorTriageDecision,
) ReviewVerdict {
	var mustFix []ReviewFinding
	var mustFixRationales []string
	var ignoredNotes []string

	for i, f := range findings {
		d := decisions[i]
		if d.Decision == "must_fix" {
			mustFix = append(mustFix, f)
			mustFixRationales = append(mustFixRationales, d.Rationale)
			continue
		}
		ignoredNotes = append(ignoredNotes, fmt.Sprintf("%d. %s — ignored (%s)", i+1, FormatSingleFindingMarkdown(f), d.Rationale))
	}

	if len(mustFix) == 0 {
		verdict.Verdict = "approve"
		verdict.Resolution = ReviewResolutionAutoApprovedMinor
		verdict.IgnoredRationales = ignoredNotes
		baseSummary := strings.TrimSpace(verdict.Summary)
		if baseSummary == "" {
			verdict.Summary = "Auto-approved (minor findings ignored by author)"
		} else {
			verdict.Summary = "Auto-approved (minor findings ignored by author): " + baseSummary
		}
		verdict.Feedback = "Auto-approved after author confirmed all minor/info findings are safe to ignore:\n\n" + strings.Join(ignoredNotes, "\n")
		state.Trace = append(state.Trace, fmt.Sprintf("minor-triage:%s:%d:auto-approved", spec.Stage, spec.Cycle))
		ctx.Log(fmt.Sprintf("[%s] cycle %d: all %d minor findings confirmed safe to ignore by %s; auto-approving", spec.Stage, spec.Cycle, len(findings), spec.AuthorRole))
		return verdict
	}

	verdict.Feedback = formatMustFixMinorFeedback(mustFix, mustFixRationales)
	state.Trace = append(state.Trace, fmt.Sprintf("minor-triage:%s:%d:must-fix", spec.Stage, spec.Cycle))
	ctx.Log(fmt.Sprintf("[%s] cycle %d: %s flagged %d/%d minor findings as must_fix", spec.Stage, spec.Cycle, spec.AuthorRole, len(mustFix), len(findings)))
	return verdict
}

func parseAgyMinorTriageVerdict(out AgyJSONOutput, expectedCount int) ([]MinorTriageDecision, error) {
	trimmed := strings.TrimSpace(string(out.StructuredOutput))
	if trimmed != "" && trimmed != "null" {
		if decisions, err := parseMinorTriageVerdict(trimmed, expectedCount); err == nil {
			return decisions, nil
		}
	}
	return parseMinorTriageVerdict(out.Response, expectedCount)
}

func parseMinorTriageVerdict(raw string, expectedCount int) ([]MinorTriageDecision, error) {
	cleaned := StripJSONFences(raw)
	if cleaned == "" {
		return nil, fmt.Errorf("empty minor triage response")
	}
	parsed, err := UnmarshalJSONObjectWithFallback(cleaned, func(v MinorTriageVerdict) bool {
		return len(v.Decisions) > 0
	})
	if err != nil {
		return nil, fmt.Errorf("parse minor triage JSON: %w", err)
	}
	if len(parsed.Decisions) != expectedCount {
		return nil, fmt.Errorf("expected %d triage decisions, got %d", expectedCount, len(parsed.Decisions))
	}

	ordered := make([]MinorTriageDecision, expectedCount)
	seen := make([]bool, expectedCount)
	for _, d := range parsed.Decisions {
		if d.Index < 1 || d.Index > expectedCount {
			return nil, fmt.Errorf("triage decision index %d out of range [1..%d]", d.Index, expectedCount)
		}
		if seen[d.Index-1] {
			return nil, fmt.Errorf("duplicate triage decision for index %d", d.Index)
		}
		dec := strings.ToLower(strings.TrimSpace(d.Decision))
		if dec != "ignore" && dec != "must_fix" {
			return nil, fmt.Errorf("invalid triage decision %q for index %d (want ignore or must_fix)", d.Decision, d.Index)
		}
		rationale := strings.TrimSpace(d.Rationale)
		if rationale == "" {
			rationale = "confirmed by author"
		}
		ordered[d.Index-1] = MinorTriageDecision{
			Index:     d.Index,
			Decision:  dec,
			Rationale: rationale,
		}
		seen[d.Index-1] = true
	}
	return ordered, nil
}

func buildMinorTriagePrompt(state *DevFlowState, spec MinorTriageSpec, findings []ReviewFinding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the `%s` author for issue %s (%s).\n", spec.AuthorRole, strings.TrimSpace(state.IssueID), strings.TrimSpace(state.Title))
	fmt.Fprintf(&b, "The `%s` reviewer (cycle %d) returned `revise` with ONLY non-blocking medium/minor/low/info/nit/suggestion findings.\n\n", spec.Stage, spec.Cycle)
	b.WriteString("This is a READ-ONLY confirmation step. Do NOT edit files or push commits.\n")
	b.WriteString("Evaluate each numbered finding below and decide whether it:\n")
	b.WriteString("- `ignore`: Does NOT affect the delivered user-facing outcome, specification compliance, security, or correctness, and is safe to skip as minor polish/nit/nice-to-have.\n")
	b.WriteString("- `must_fix`: Actually affects the delivered user-facing outcome, correctness, or requirements and must be fixed.\n\n")
	b.WriteString("## Non-Blocking Reviewer Findings\n\n")
	for i, f := range findings {
		fmt.Fprintf(&b, "%d. %s\n", i+1, FormatSingleFindingMarkdown(f))
	}
	b.WriteString("\nReturn one JSON decision per finding (1-based `index` matching the list above, `decision` of `\"ignore\"` or `\"must_fix\"`, and a brief `rationale`).\n")
	return b.String()
}

func formatMustFixMinorFeedback(findings []ReviewFinding, rationales []string) string {
	var b strings.Builder
	b.WriteString("Fix ONLY the following author-confirmed `must_fix` findings (all other minor/info findings were confirmed safe to ignore and must not be changed):\n\n")
	for i, f := range findings {
		fmt.Fprintf(&b, "- %s", FormatSingleFindingMarkdown(f))
		if i < len(rationales) && strings.TrimSpace(rationales[i]) != "" {
			fmt.Fprintf(&b, " (Author triage: %s)", strings.TrimSpace(rationales[i]))
		}
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}

func FormatMixedSeverityFeedback(classified ClassifiedReviewFindings) string {
	var b strings.Builder
	b.WriteString("### Required Fixes (Blocking Findings)\n\n")
	b.WriteString("You MUST address all blocking findings below:\n\n")
	for _, f := range classified.Blocking {
		fmt.Fprintf(&b, "- %s\n", FormatSingleFindingMarkdown(f))
	}
	if len(classified.NonBlocking) > 0 {
		b.WriteString("\n### Optional / Non-Blocking Notes (May Be Skipped)\n\n")
		b.WriteString("The following medium/minor/info findings are non-blocking; you may skip them unless trivial to address alongside the required fixes:\n\n")
		for _, f := range classified.NonBlocking {
			fmt.Fprintf(&b, "- %s\n", FormatSingleFindingMarkdown(f))
		}
	}
	return strings.TrimSpace(b.String())
}

func FormatSingleFindingMarkdown(f ReviewFinding) string {
	var b strings.Builder
	if tag := FormatFindingTag(f); tag != "" {
		fmt.Fprintf(&b, "**[%s]** ", tag)
	}
	if path := strings.TrimSpace(f.Path); path != "" {
		if f.Line > 0 {
			fmt.Fprintf(&b, "`%s:%d` — ", path, f.Line)
		} else {
			fmt.Fprintf(&b, "`%s` — ", path)
		}
	}
	if title := strings.TrimSpace(f.Title); title != "" {
		fmt.Fprintf(&b, "**%s**: ", title)
	}
	b.WriteString(strings.TrimSpace(f.Message))
	return strings.TrimSpace(b.String())
}

func FormatFindingTag(f ReviewFinding) string {
	cat := strings.TrimSpace(f.Category)
	sev := strings.TrimSpace(f.Severity)
	switch {
	case cat != "" && sev != "":
		return cat + "/" + sev
	case cat != "":
		return cat
	default:
		return sev
	}
}

func FormatFindingsAsFeedback(findings []ReviewFinding) string {
	lines := make([]string, 0, len(findings))
	for _, f := range findings {
		if formatted := FormatSingleFindingMarkdown(f); formatted != "" {
			lines = append(lines, "- "+formatted)
		}
	}
	return strings.Join(lines, "\n")
}
