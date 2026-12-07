package main

import (
	"fmt"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/prompts"
)

const (
	codeReviewWorkflowName     = "code-review-flow"
	codeReviewTerminalTaskName = "aggregate-verdict"
)

type codeReviewInput struct {
	FlowInput    devFlowInput `json:"flow_input"`
	State        devFlowState `json:"state"`
	Cycle        int          `json:"cycle"`
	RestoreState string       `json:"restore_state,omitempty"`
}

type reviewCheckOutput struct {
	Name    string        `json:"name"`
	Label   string        `json:"label"`
	Verdict reviewVerdict `json:"verdict"`
	Trace   []string      `json:"trace,omitempty"`
}

type codeReviewOutput struct {
	Verdict reviewVerdict       `json:"verdict"`
	Checks  []reviewCheckOutput `json:"checks,omitempty"`
	Trace   []string            `json:"trace,omitempty"`
}

type devFlowReviewCheckState struct {
	State devFlowState      `json:"state"`
	Check reviewCheckOutput `json:"check"`
}

func handleOpenSpecVerify(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowReviewCheckState, error) {
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowReviewCheckState{}, err
	}
	out, err := runOpenSpecVerifyCheck(ctx, rt, codeReviewInput{
		FlowInput:    raw,
		State:        state,
		Cycle:        max(state.ImplCycles, 1),
		RestoreState: "In Progress",
	})
	if err != nil {
		return devFlowReviewCheckState{}, err
	}
	return devFlowReviewCheckState{State: state, Check: out}, nil
}

func handleCodeQualityReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowReviewCheckState, error) {
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowReviewCheckState{}, err
	}
	out, err := runCodeQualityCheck(ctx, rt, codeReviewInput{
		FlowInput:    raw,
		State:        state,
		Cycle:        max(state.ImplCycles, 1),
		RestoreState: "In Progress",
	})
	if err != nil {
		return devFlowReviewCheckState{}, err
	}
	return devFlowReviewCheckState{State: state, Check: out}, nil
}

func handleSecuritySASTReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowReviewCheckState, error) {
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowReviewCheckState{}, err
	}
	out, err := runSecuritySASTCheck(ctx, rt, codeReviewInput{
		FlowInput:    raw,
		State:        state,
		Cycle:        max(state.ImplCycles, 1),
		RestoreState: "In Progress",
	})
	if err != nil {
		return devFlowReviewCheckState{}, err
	}
	return devFlowReviewCheckState{State: state, Check: out}, nil
}

func handleReviewVerdict(ctx hatchet.Context, raw devFlowInput, verifyTask, qualityTask, securityTask *hatchet.Task) (devFlowState, error) {
	var verifyRes, qualityRes, securityRes devFlowReviewCheckState
	if err := ctx.ParentOutput(verifyTask, &verifyRes); err != nil {
		return devFlowState{}, fmt.Errorf("read openspec-verify output: %w", err)
	}
	if err := ctx.ParentOutput(qualityTask, &qualityRes); err != nil {
		return devFlowState{}, fmt.Errorf("read code-quality-review output: %w", err)
	}
	if err := ctx.ParentOutput(securityTask, &securityRes); err != nil {
		return devFlowState{}, fmt.Errorf("read security-sast-review output: %w", err)
	}
	in := raw.withDefaults()
	state := verifyRes.State
	agg := aggregateCodeReviewVerdicts([]reviewCheckOutput{verifyRes.Check, qualityRes.Check, securityRes.Check})
	state.Trace = append(state.Trace, agg.Trace...)
	state.ReviewVerdict = agg.Verdict.Verdict
	state.ReviewFeedback = agg.Verdict.Feedback
	if agg.Verdict.Verdict != "approve" && state.ImplCycles < in.MaxImplCycles {
		state.ReviewAction = "revise"
	} else {
		state.ReviewAction = "proceed"
	}
	return state, nil
}

func registerCodeReviewFlow(client *hatchet.Client, rt devFlowRuntime) hatchet.WorkflowBase {
	wf := client.NewWorkflow(codeReviewWorkflowName)

	verifyTask := wf.NewDurableTask("openspec-verify", func(ctx hatchet.DurableContext, in codeReviewInput) (reviewCheckOutput, error) {
		return runOpenSpecVerifyCheck(ctx, rt, in)
	}, hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	qualityTask := wf.NewDurableTask("code-quality-review", func(ctx hatchet.DurableContext, in codeReviewInput) (reviewCheckOutput, error) {
		return runCodeQualityCheck(ctx, rt, in)
	}, hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	securityTask := wf.NewDurableTask("security-sast-review", func(ctx hatchet.DurableContext, in codeReviewInput) (reviewCheckOutput, error) {
		return runSecuritySASTCheck(ctx, rt, in)
	}, hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	wf.NewTask(codeReviewTerminalTaskName, func(ctx hatchet.Context, _ codeReviewInput) (codeReviewOutput, error) {
		var verifyOut, qualityOut, securityOut reviewCheckOutput
		if err := ctx.ParentOutput(verifyTask, &verifyOut); err != nil {
			return codeReviewOutput{}, fmt.Errorf("read openspec-verify output: %w", err)
		}
		if err := ctx.ParentOutput(qualityTask, &qualityOut); err != nil {
			return codeReviewOutput{}, fmt.Errorf("read code-quality-review output: %w", err)
		}
		if err := ctx.ParentOutput(securityTask, &securityOut); err != nil {
			return codeReviewOutput{}, fmt.Errorf("read security-sast-review output: %w", err)
		}
		return aggregateCodeReviewVerdicts([]reviewCheckOutput{verifyOut, qualityOut, securityOut}), nil
	}, hatchet.WithParents(verifyTask, qualityTask, securityTask))

	return wf
}

func runOpenSpecVerifyCheck(ctx hatchet.DurableContext, rt devFlowRuntime, raw codeReviewInput) (reviewCheckOutput, error) {
	in := raw.FlowInput.withDefaults()
	promptText, err := rt.renderPrompt(prompts.OpenSpecVerifier, raw.State.openSpecVerifierPromptData())
	if err != nil {
		return reviewCheckOutput{}, err
	}
	return executeReviewCheck(ctx, rt, in, raw, "openspec-verify", "OpenSpec Verify", in.Models.OpenSpecVerifier, promptText)
}

func runCodeQualityCheck(ctx hatchet.DurableContext, rt devFlowRuntime, raw codeReviewInput) (reviewCheckOutput, error) {
	in := raw.FlowInput.withDefaults()
	promptText, err := rt.renderPrompt(prompts.CodeReviewer, raw.State.codeReviewerPromptData())
	if err != nil {
		return reviewCheckOutput{}, err
	}
	return executeReviewCheck(ctx, rt, in, raw, "code-review", "Code Quality", in.Models.CodeReviewer, promptText)
}

func runSecuritySASTCheck(ctx hatchet.DurableContext, rt devFlowRuntime, raw codeReviewInput) (reviewCheckOutput, error) {
	in := raw.FlowInput.withDefaults()
	promptText, err := rt.renderPrompt(prompts.SecurityReviewer, raw.State.securityReviewerPromptData())
	if err != nil {
		return reviewCheckOutput{}, err
	}
	return executeReviewCheck(ctx, rt, in, raw, "security-review", "Security & SAST", in.Models.SecurityReviewer, promptText)
}

func executeReviewCheck(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	raw codeReviewInput,
	stage, label, model, promptText string,
) (reviewCheckOutput, error) {
	state := raw.State
	state.Trace = nil
	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return reviewCheckOutput{}, fmt.Errorf("%s: %w", stage, err)
	}
	cycle := raw.Cycle
	if cycle <= 0 {
		cycle = 1
	}
	restore := raw.RestoreState
	if restore == "" {
		restore = "In Progress"
	}
	_, out, err := runAgyStepWithAuthEscalation(ctx, codeRT, in, &state, agyStepSpec{
		Stage:        stage,
		Cycle:        cycle,
		Model:        model,
		Mode:         agyModePlan,
		Prompt:       promptText,
		JSONSchema:   reviewVerdictSchema,
		ResumeFrom:   state.codeWorkspaceID(),
		RestoreState: restore,
	})
	if err != nil {
		return reviewCheckOutput{}, err
	}
	verdict, err := parseAgyReviewVerdict(out)
	if err != nil {
		return reviewCheckOutput{}, fmt.Errorf("%s cycle %d: %w", stage, cycle, err)
	}
	state.Trace = append(state.Trace, fmt.Sprintf("%s:%d:%s", stage, cycle, verdict.Verdict))
	return reviewCheckOutput{
		Name:    stage,
		Label:   label,
		Verdict: verdict,
		Trace:   state.Trace,
	}, nil
}

func aggregateCodeReviewVerdicts(checks []reviewCheckOutput) codeReviewOutput {
	allApproved := true
	var summaries []string
	var feedbackBlocks []string
	var issues []string
	var trace []string

	for _, c := range checks {
		trace = append(trace, c.Trace...)
		if c.Verdict.Summary != "" {
			summaries = append(summaries, fmt.Sprintf("[%s: %s] %s", c.Label, c.Verdict.Verdict, c.Verdict.Summary))
		}
		if c.Verdict.Verdict != "approve" {
			allApproved = false
			block, checkIssues := formatFailedCheckFeedback(c)
			if block != "" {
				feedbackBlocks = append(feedbackBlocks, block)
			}
			issues = append(issues, checkIssues...)
		}
	}

	verdictStr := "approve"
	if !allApproved {
		verdictStr = "revise"
	}
	summary := strings.Join(summaries, " | ")
	if summary == "" {
		summary = "code review completed (" + verdictStr + ")"
	}
	feedback := strings.Join(feedbackBlocks, "\n\n")
	if feedback == "" && !allApproved {
		feedback = summary
	}
	trace = append(trace, "code-review-flow:"+verdictStr)

	return codeReviewOutput{
		Verdict: reviewVerdict{
			Verdict:  verdictStr,
			Summary:  summary,
			Feedback: feedback,
			Issues:   issues,
		},
		Checks: checks,
		Trace:  trace,
	}
}

func formatFailedCheckFeedback(c reviewCheckOutput) (string, []string) {
	fb := strings.TrimSpace(c.Verdict.Feedback)
	if fb == "" {
		fb = strings.TrimSpace(c.Verdict.Summary)
	}
	var block string
	if fb != "" {
		block = fmt.Sprintf("### %s\n%s", c.Label, fb)
	}
	var issues []string
	for _, iss := range c.Verdict.Issues {
		if trimmed := strings.TrimSpace(iss); trimmed != "" {
			issues = append(issues, fmt.Sprintf("[%s] %s", c.Label, trimmed))
		}
	}
	return block, issues
}

func runInlineCodeReviewFlow(ctx hatchet.DurableContext, rt devFlowRuntime, in codeReviewInput) (codeReviewOutput, error) {
	vOut, err := runOpenSpecVerifyCheck(ctx, rt, in)
	if err != nil {
		return codeReviewOutput{}, err
	}
	qOut, err := runCodeQualityCheck(ctx, rt, in)
	if err != nil {
		return codeReviewOutput{}, err
	}
	sOut, err := runSecuritySASTCheck(ctx, rt, in)
	if err != nil {
		return codeReviewOutput{}, err
	}
	return aggregateCodeReviewVerdicts([]reviewCheckOutput{vOut, qOut, sOut}), nil
}
