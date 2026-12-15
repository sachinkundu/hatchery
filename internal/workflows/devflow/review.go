package devflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
)

func handleCodeReview(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if rt.Forge == nil {
		return workflowrt.DevFlowState{}, errors.New("code-review: forge provider is not configured")
	}
	in := raw.WithDefaults()
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	state.EnsureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear

	codeRT, err := rt.WithCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("code-review: %w", err)
	}
	codeRT.EmitPhaseTransition(ctx, state.IssueID, "build", "running", "Reviewing implementation & demo", "code-review", "")
	if _, err := codeRT.Forge(state.GitProvider, state.GitRemote); err != nil {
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
	lastCodeVerdict     workflowrt.ReviewVerdict
	lastCodeReviewedSHA string
	lastDemoSHA         string
}

func (t *codeReviewCycleTracker) evaluateCodeReview(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	cycle int,
) (workflowrt.ReviewVerdict, error) {
	currentSHA := strings.TrimSpace(state.HeadSHA)
	if cycle > 1 && t.lastCodeVerdict.Verdict == "approve" && currentSHA != "" && currentSHA == t.lastCodeReviewedSHA {
		ctx.Log(fmt.Sprintf("[code-review] cycle %d: skipping code review (already approved at %s; demo-only revision)", cycle, currentSHA))
		state.Trace = append(state.Trace, fmt.Sprintf("code-review:%d:skip-approved", cycle))
		return t.lastCodeVerdict, nil
	}
	verdict, err := runSandboxedCodeReview(ctx, codeRT, in, state, cycle, "In Progress")
	if err != nil {
		return workflowrt.ReviewVerdict{}, err
	}
	t.lastCodeVerdict = verdict
	t.lastCodeReviewedSHA = currentSHA
	return verdict, nil
}

func (t *codeReviewCycleTracker) needsCleanSlateDemo(cycle int, headSHA string) bool {
	currentSHA := strings.TrimSpace(headSHA)
	return cycle == 1 || currentSHA == "" || currentSHA != t.lastDemoSHA
}

func runCodeReviewAndReviseLoop(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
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

		var demoVerdict workflowrt.ReviewVerdict
		if codeVerdict.Verdict == "approve" {
			// Demo is the LAST step: run clean-slate demo replay only after code review
			// is clean (or whenever tracked repository code changed); preserve existing
			// .hatchery/demo/assets on demo-only fix cycles so fixing demo.md or a
			// single failed capture does not wipe and re-record every passing screenshot.
			cleanSlate := tracker.needsCleanSlateDemo(cycle, state.HeadSHA)
			demoVerdict, err = runSandboxedDemoVerifyWithMode(ctx, codeRT, in, state, cycle, "In Progress", cleanSlate)
			if err != nil {
				return err
			}
			tracker.lastDemoSHA = strings.TrimSpace(state.HeadSHA)
			state.DemoVerdict = demoVerdict.Verdict
			state.DemoFeedback = demoVerdict.Feedback
			state.DemoNotes = collectDemoNonBlockingNotes(demoVerdict)

			if demoVerdict.Verdict == "approve" {
				codeRT.RecordStageFirstPass(ctx, "code-review", cycle, true)
				codeRT.RecordStageFirstPass(ctx, "demo-verify", cycle, true)
				return nil
			}
		}

		if state.ImplCycles >= in.MaxImplCycles {
			codeRT.RecordStageFirstPass(ctx, "code-review", cycle, codeVerdict.Verdict == "approve")
			if codeVerdict.Verdict == "approve" {
				codeRT.RecordStageFirstPass(ctx, "demo-verify", cycle, demoVerdict.Verdict == "approve")
			}
			return nil
		}

		if err := runCodeReviewRevisionStep(ctx, &codeRT, in, state, codeVerdict, demoVerdict); err != nil {
			return err
		}
	}
}

func runCodeReviewRevisionStep(
	ctx hatchet.DurableContext,
	codeRT *workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	codeVerdict, demoVerdict workflowrt.ReviewVerdict,
) error {
	prevSHA := strings.TrimSpace(state.HeadSHA)
	combinedFeedback := combineVerificationFeedback(codeVerdict, demoVerdict)
	if err := runSingleImplementCycle(ctx, *codeRT, in, state, combinedFeedback); err != nil {
		return err
	}
	if err := pushImplementationPatch(ctx, *codeRT, state); err != nil {
		return err
	}
	if err := workflowrt.RefreshProjectRootfsImage(ctx, *codeRT, state); err != nil {
		return fmt.Errorf("code-review: %w", err)
	}
	*codeRT = codeRT.WithProjectImage(state.EffectiveRootfsImage())
	return runRevisionCIIfPushed(ctx, codeRT, in, state, prevSHA)
}

func runRevisionCIIfPushed(
	ctx hatchet.DurableContext,
	codeRT *workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	prevSHA string,
) error {
	newSHA := strings.TrimSpace(state.HeadSHA)
	if newSHA == "" || newSHA == prevSHA {
		return nil
	}
	var provider forge.Provider
	if codeRT.Forge != nil {
		var err error
		provider, err = codeRT.Forge(state.GitProvider, state.GitRemote)
		if err != nil {
			return fmt.Errorf("code-review: init forge provider for CI: %w", err)
		}
	}
	if provider == nil && !state.UsesLocalCI() {
		return errors.New("code-review: forge provider is not configured for CI")
	}
	if err := ensureCIGreen(ctx, *codeRT, in, provider, state, "In Progress"); err != nil {
		return err
	}
	*codeRT = codeRT.WithProjectImage(state.EffectiveRootfsImage())
	return nil
}

func runSandboxedCodeReview(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	cycle int,
	restoreState string,
) (workflowrt.ReviewVerdict, error) {
	promptText, err := codeRT.RenderPrompt(prompts.CodeReviewer, state.CodeReviewerPromptData(cycle))
	if err != nil {
		return workflowrt.ReviewVerdict{}, err
	}
	_, out, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, codeRT, in, state, workflowrt.AgyStepSpec{
		Stage:        "code-review",
		Cycle:        cycle,
		Model:        in.Models.CodeReviewer,
		Mode:         workflowrt.AgyModePlan,
		PromptName:   prompts.CodeReviewer,
		Prompt:       promptText,
		JSONSchema:   workflowrt.ReviewVerdictSchema,
		ResumeFrom:   state.CodeWorkspaceID(),
		RestoreState: restoreState,
	})
	if err != nil {
		return workflowrt.ReviewVerdict{}, err
	}
	verdict, err := workflowrt.ParseAgyReviewVerdict(out)
	if err != nil {
		return workflowrt.ReviewVerdict{}, fmt.Errorf("code-review cycle %d: %w", cycle, err)
	}
	verdict, triageCost := workflowrt.TriageReviewVerdictIfNeeded(ctx, codeRT, in, state, workflowrt.MinorTriageSpec{
		Workflow:     "dev-flow",
		Stage:        "code-review",
		Cycle:        cycle,
		AuthorRole:   "implementer",
		AuthorModel:  in.Models.Implementer,
		ResumeFrom:   state.CodeWorkspaceID(),
		RestoreState: restoreState,
	}, verdict)
	state.Trace = append(state.Trace, fmt.Sprintf("code-review:%d:%s", cycle, verdict.Verdict))
	codeRT.EmitAdversaryFindings(ctx, state.IssueID, "build", "code-review", in.Models.CodeReviewer, verdict, codeRT.VerdictCostUSD(in.Models.CodeReviewer, out)+triageCost)
	return verdict, nil
}

func PostAutomatedCodeReviewToPR(
	ctx context.Context,
	provider forge.Provider,
	state workflowrt.DevFlowState,
	cycle int,
	verdict workflowrt.ReviewVerdict,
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

func formatAutomatedPRReviewBody(cycle int, headSHA string, verdict workflowrt.ReviewVerdict) string {
	statusLabel := "APPROVED"
	if verdict.Verdict != "approve" {
		statusLabel = "REVISIONS NEEDED"
	} else if verdict.Resolution == workflowrt.ReviewResolutionAutoApprovedMinor {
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
			b.WriteString(workflowrt.FormatSingleFindingMarkdown(f))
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

func buildInlineReviewComments(findings []workflowrt.ReviewFinding) []forge.DraftReviewComment {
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

func formatInlineFindingBody(f workflowrt.ReviewFinding) string {
	tag := workflowrt.FormatFindingTag(f)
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
