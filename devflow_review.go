package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/prompts"
)

func handleCodeReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "code-review"); err != nil || skipped {
		return state, err
	}
	if rt.forge == nil {
		return devFlowState{}, errors.New("code-review: forge provider is not configured")
	}
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	state.ensureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear

	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("code-review: %w", err)
	}
	codeRT.emitPhaseTransition(ctx, state.IssueID, "build", "running", "Reviewing implementation & demo", "code-review", "")
	if _, err := codeRT.forge(state.GitProvider, state.GitRemote); err != nil {
		return state, fmt.Errorf("code-review: init forge provider: %w", err)
	}
	if err := ensureCodeWorkspace(ctx, codeRT, in, &state); err != nil {
		return state, err
	}
	if state.ImplCycles <= 0 {
		state.ImplCycles = 1
	}
	if err := runCodeReviewAndReviseLoop(ctx, codeRT, in, &state); err != nil {
		return state, err
	}
	return state, nil
}

type codeReviewCycleTracker struct {
	lastCodeVerdict     reviewVerdict
	lastCodeReviewedSHA string
	lastDemoVerdict     reviewVerdict
	lastDemoSHA         string
	pendingCodeDirty    bool
	pendingDemoDirty    bool
	pendingCleanSlate   bool
}

func isDemoMetaFile(path string) bool {
	norm := strings.TrimPrefix(strings.TrimSpace(path), "./")
	return strings.HasPrefix(norm, ".hatchery/demo/") || strings.HasSuffix(norm, "/demo-plan.md") || norm == "demo-plan.md"
}

func isNonRuntimeTestOrCIFile(path string) bool {
	norm := strings.TrimPrefix(strings.TrimSpace(path), "./")
	lower := strings.ToLower(norm)
	if strings.HasPrefix(lower, "tests/") || strings.HasPrefix(lower, "test/") ||
		strings.Contains(lower, "/tests/") || strings.HasSuffix(lower, "_test.go") ||
		strings.HasSuffix(lower, "tests.swift") {
		return true
	}
	return strings.HasPrefix(lower, ".forgejo/") || strings.HasPrefix(lower, ".github/") ||
		(strings.HasSuffix(lower, ".md") && !isDemoMetaFile(norm))
}

func classifyRevisionFiles(files []string) (codeDirty, demoDirty, cleanSlate bool) {
	for _, f := range files {
		switch {
		case isDemoMetaFile(f):
			demoDirty = true
		case isNonRuntimeTestOrCIFile(f):
			// Test/CI/doc fixes do not alter app runtime behavior or visual demo assets.
			if strings.Contains(strings.ToLower(f), "test") {
				codeDirty = true
			}
		default:
			codeDirty = true
			demoDirty = true
			cleanSlate = true
		}
	}
	return codeDirty, demoDirty, cleanSlate
}

func (t *codeReviewCycleTracker) recordRevision(prevSHA, currSHA string, changedFiles []string) {
	prev := strings.TrimSpace(prevSHA)
	curr := strings.TrimSpace(currSHA)
	if curr == "" || curr == prev {
		return
	}
	if len(changedFiles) == 0 {
		// Unknown diff (e.g. mocked sandbox without CHANGED_FILES): fall back safely.
		t.pendingCodeDirty = true
		t.pendingDemoDirty = true
		t.pendingCleanSlate = true
		return
	}
	codeDirty, demoDirty, cleanSlate := classifyRevisionFiles(changedFiles)
	t.pendingCodeDirty = t.pendingCodeDirty || codeDirty
	t.pendingDemoDirty = t.pendingDemoDirty || demoDirty
	t.pendingCleanSlate = t.pendingCleanSlate || cleanSlate
}

func (t *codeReviewCycleTracker) evaluateCodeReview(
	ctx hatchet.DurableContext,
	codeRT devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	cycle int,
) (reviewVerdict, error) {
	currentSHA := strings.TrimSpace(state.HeadSHA)
	if cycle > 1 && t.lastCodeVerdict.Verdict == "approve" && !t.pendingCodeDirty {
		ctx.Log(fmt.Sprintf("[code-review] cycle %d: skipping code review (already approved; no app/test code changed)", cycle))
		state.Trace = append(state.Trace, fmt.Sprintf("code-review:%d:skip-approved", cycle))
		return t.lastCodeVerdict, nil
	}
	verdict, err := runSandboxedCodeReview(ctx, codeRT, in, state, cycle, "In Progress")
	if err != nil {
		return reviewVerdict{}, err
	}
	t.lastCodeVerdict = verdict
	t.lastCodeReviewedSHA = currentSHA
	t.pendingCodeDirty = false
	return verdict, nil
}

func (t *codeReviewCycleTracker) needsCleanSlateDemo(cycle int, headSHA string) bool {
	currentSHA := strings.TrimSpace(headSHA)
	return cycle == 1 || currentSHA == "" || t.pendingCleanSlate
}

func (t *codeReviewCycleTracker) evaluateDemoVerify(
	ctx hatchet.DurableContext,
	codeRT devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	cycle int,
) (reviewVerdict, error) {
	currentSHA := strings.TrimSpace(state.HeadSHA)
	if cycle > 1 && t.lastDemoVerdict.Verdict == "approve" && currentSHA != "" && !t.pendingDemoDirty {
		ctx.Log(fmt.Sprintf("[demo-verify] cycle %d: skipping demo-run & demo-verify (already approved; no app/demo files changed)", cycle))
		state.Trace = append(state.Trace, fmt.Sprintf("demo-verify:%d:skip-approved", cycle))
		return t.lastDemoVerdict, nil
	}
	cleanSlate := t.needsCleanSlateDemo(cycle, state.HeadSHA)
	verdict, err := runSandboxedDemoVerifyWithMode(ctx, codeRT, in, state, cycle, "In Progress", cleanSlate)
	if err != nil {
		return reviewVerdict{}, err
	}
	t.lastDemoVerdict = verdict
	t.lastDemoSHA = strings.TrimSpace(state.HeadSHA)
	t.pendingDemoDirty = false
	t.pendingCleanSlate = false
	return verdict, nil
}

func runCodeReviewAndReviseLoop(
	ctx hatchet.DurableContext,
	codeRT devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
) error {
	var tracker codeReviewCycleTracker
	for {
		cycle := state.ImplCycles
		codeVerdict, err := tracker.evaluateCodeReview(ctx, codeRT, in, state, cycle)
		if err != nil {
			return err
		}
		state.ReviewVerdict = codeVerdict.Verdict
		state.ReviewFeedback = codeVerdict.Feedback

		var demoVerdict reviewVerdict
		if codeVerdict.Verdict == "approve" {
			// Demo is the LAST step: run clean-slate demo replay only after code review
			// is clean (or whenever tracked repository code changed); preserve existing
			// .hatchery/demo/assets on demo-only fix cycles so fixing demo.md or a
			// single failed capture does not wipe and re-record every passing screenshot.
			demoVerdict, err = tracker.evaluateDemoVerify(ctx, codeRT, in, state, cycle)
			if err != nil {
				return err
			}
			state.DemoVerdict = demoVerdict.Verdict
			state.DemoFeedback = demoVerdict.Feedback
			state.DemoNotes = collectDemoNonBlockingNotes(demoVerdict)

			if demoVerdict.Verdict == "approve" {
				codeRT.recordStageFirstPass(ctx, "code-review", cycle, true)
				codeRT.recordStageFirstPass(ctx, "demo-verify", cycle, true)
				return nil
			}
		}

		if state.ImplCycles >= in.MaxImplCycles {
			codeRT.recordStageFirstPass(ctx, "code-review", cycle, codeVerdict.Verdict == "approve")
			if codeVerdict.Verdict == "approve" {
				codeRT.recordStageFirstPass(ctx, "demo-verify", cycle, demoVerdict.Verdict == "approve")
			}
			return nil
		}

		prevSHA := strings.TrimSpace(state.HeadSHA)
		state.LastChangedFiles = nil
		if err := runCodeReviewRevisionStep(ctx, &codeRT, in, state, codeVerdict, demoVerdict); err != nil {
			return err
		}
		tracker.recordRevision(prevSHA, state.HeadSHA, state.LastChangedFiles)
	}
}

func runCodeReviewRevisionStep(
	ctx hatchet.DurableContext,
	codeRT *devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	codeVerdict, demoVerdict reviewVerdict,
) error {
	prevSHA := strings.TrimSpace(state.HeadSHA)
	combinedFeedback := combineVerificationFeedback(codeVerdict, demoVerdict)
	if err := runSingleImplementCycle(ctx, *codeRT, in, state, combinedFeedback); err != nil {
		return err
	}
	if err := pushImplementationPatch(ctx, *codeRT, state); err != nil {
		return err
	}
	if err := refreshProjectRootfsImage(ctx, *codeRT, state); err != nil {
		return fmt.Errorf("code-review: %w", err)
	}
	*codeRT = codeRT.withProjectImage(state.effectiveRootfsImage())
	return runRevisionCIIfPushed(ctx, codeRT, in, state, prevSHA)
}

func runRevisionCIIfPushed(
	ctx hatchet.DurableContext,
	codeRT *devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	prevSHA string,
) error {
	newSHA := strings.TrimSpace(state.HeadSHA)
	if newSHA == "" || newSHA == prevSHA {
		return nil
	}
	var provider forge.Provider
	if codeRT.forge != nil {
		var err error
		provider, err = codeRT.forge(state.GitProvider, state.GitRemote)
		if err != nil {
			return fmt.Errorf("code-review: init forge provider for CI: %w", err)
		}
	}
	if provider == nil && !state.usesLocalCI() {
		return errors.New("code-review: forge provider is not configured for CI")
	}
	if err := ensureCIGreen(ctx, *codeRT, in, provider, state, "In Progress"); err != nil {
		return err
	}
	*codeRT = codeRT.withProjectImage(state.effectiveRootfsImage())
	return nil
}

func runSandboxedCodeReview(
	ctx hatchet.DurableContext,
	codeRT devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	cycle int,
	restoreState string,
) (reviewVerdict, error) {
	promptText, err := codeRT.renderPrompt(prompts.CodeReviewer, state.codeReviewerPromptData(cycle))
	if err != nil {
		return reviewVerdict{}, err
	}
	_, out, err := runAgyStepWithAuthEscalation(ctx, codeRT, in, state, agyStepSpec{
		Stage:        "code-review",
		Cycle:        cycle,
		Model:        in.Models.CodeReviewer,
		Mode:         agyModePlan,
		PromptName:   prompts.CodeReviewer,
		Prompt:       promptText,
		JSONSchema:   reviewVerdictSchema,
		ResumeFrom:   state.codeWorkspaceID(),
		RestoreState: restoreState,
	})
	if err != nil {
		return reviewVerdict{}, err
	}
	verdict, err := parseAgyReviewVerdict(out)
	if err != nil {
		return reviewVerdict{}, fmt.Errorf("code-review cycle %d: %w", cycle, err)
	}
	verdict, triageCost := triageReviewVerdictIfNeeded(ctx, codeRT, in, state, minorTriageSpec{
		Workflow:     "dev-flow",
		Stage:        "code-review",
		Cycle:        cycle,
		AuthorRole:   "implementer",
		AuthorModel:  in.Models.Implementer,
		ResumeFrom:   state.codeWorkspaceID(),
		RestoreState: restoreState,
	}, verdict)
	state.Trace = append(state.Trace, fmt.Sprintf("code-review:%d:%s", cycle, verdict.Verdict))
	codeRT.emitAdversaryFindings(ctx, state.IssueID, "build", "code-review", in.Models.CodeReviewer, verdict, codeRT.verdictCostUSD(in.Models.CodeReviewer, out)+triageCost)
	return verdict, nil
}

func postAutomatedCodeReviewToPR(
	ctx context.Context,
	provider forge.Provider,
	state devFlowState,
	cycle int,
	verdict reviewVerdict,
) error {
	body := formatAutomatedPRReviewBody(cycle, state.HeadSHA, verdict)
	inline := buildInlineReviewComments(verdict.Findings)

	_, err := provider.SubmitPRReview(ctx, forge.SubmitPRReviewInput{
		Repo:     state.Repo,
		Number:   state.PRNumber,
		CommitID: state.HeadSHA,
		Event:    forge.ReviewStateComment,
		Body:     body,
		Comments: inline,
	})
	if err != nil && len(inline) > 0 {
		_, err = provider.SubmitPRReview(ctx, forge.SubmitPRReviewInput{
			Repo:     state.Repo,
			Number:   state.PRNumber,
			CommitID: state.HeadSHA,
			Event:    forge.ReviewStateComment,
			Body:     body,
		})
	}
	if err != nil {
		_, err = provider.CreatePRComment(ctx, state.Repo, state.PRNumber, body)
	}
	return err
}

func formatAutomatedPRReviewBody(cycle int, headSHA string, verdict reviewVerdict) string {
	statusLabel := "APPROVED"
	if verdict.Verdict != "approve" {
		statusLabel = "REVISIONS NEEDED"
	} else if verdict.Resolution == reviewResolutionAutoApprovedMinor {
		statusLabel = "APPROVED (minor findings ignored by author)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**[Hatchery · Code Review (cycle %d — %s)]**", cycle, statusLabel)
	if sha := strings.TrimSpace(headSHA); sha != "" {
		short := sha
		if len(short) > 7 {
			short = short[:7]
		}
		fmt.Fprintf(&b, " on `%s`", short)
	}
	b.WriteString("\n\n")
	if summary := strings.TrimSpace(verdict.Summary); summary != "" {
		b.WriteString(summary)
		b.WriteString("\n")
	}
	if len(verdict.Findings) > 0 {
		b.WriteString("\n### Findings\n\n")
		for _, f := range verdict.Findings {
			b.WriteString("- ")
			b.WriteString(formatSingleFindingMarkdown(f))
			b.WriteByte('\n')
		}
	} else if len(verdict.Issues) > 0 {
		b.WriteString("\n### Findings\n\n")
		for _, iss := range verdict.Issues {
			if trimmed := strings.TrimSpace(iss); trimmed != "" {
				fmt.Fprintf(&b, "- %s\n", trimmed)
			}
		}
	}
	if len(verdict.IgnoredRationales) > 0 {
		b.WriteString("\n### Author Minor-Findings Triage (Ignored)\n\n")
		for _, note := range verdict.IgnoredRationales {
			fmt.Fprintf(&b, "- %s\n", note)
		}
	}
	return strings.TrimSpace(b.String())
}

func buildInlineReviewComments(findings []reviewFinding) []forge.DraftReviewComment {
	var out []forge.DraftReviewComment
	for _, f := range findings {
		path := strings.TrimSpace(f.Path)
		msg := strings.TrimSpace(f.Message)
		if path == "" || f.Line <= 0 || msg == "" {
			continue
		}
		out = append(out, forge.DraftReviewComment{
			Path: path,
			Line: f.Line,
			Body: formatInlineFindingBody(f),
		})
	}
	return out
}

func formatInlineFindingBody(f reviewFinding) string {
	tag := formatFindingTag(f)
	title := strings.TrimSpace(f.Title)
	msg := strings.TrimSpace(f.Message)
	var b strings.Builder
	if tag != "" {
		fmt.Fprintf(&b, "**[%s]** ", tag)
	}
	if title != "" {
		fmt.Fprintf(&b, "**%s** — ", title)
	}
	b.WriteString(msg)
	return strings.TrimSpace(b.String())
}

func formatSingleFindingMarkdown(f reviewFinding) string {
	var b strings.Builder
	if tag := formatFindingTag(f); tag != "" {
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

func formatFindingTag(f reviewFinding) string {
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

func formatFindingsAsFeedback(findings []reviewFinding) string {
	lines := make([]string, 0, len(findings))
	for _, f := range findings {
		if formatted := formatSingleFindingMarkdown(f); formatted != "" {
			lines = append(lines, "- "+formatted)
		}
	}
	return strings.Join(lines, "\n")
}
