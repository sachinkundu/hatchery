package main

import (
	"fmt"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
)

func handleApplyChange(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	state.ensureOpenSpecDefaults()

	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("apply-change: %w", err)
	}
	if !slices.Contains(state.Trace, "linear:In Progress") {
		if err := codeRT.moveLinear(ctx, state.IssueID, "In Progress", "", ""); err != nil {
			return state, fmt.Errorf("apply-change: move issue to In Progress: %w", err)
		}
		state.Trace = append(state.Trace, "linear:In Progress")
	}

	if err := ensureCodeWorkspace(ctx, codeRT, in, &state); err != nil {
		return state, err
	}
	if err := runSingleImplementCycle(ctx, codeRT, in, &state, ""); err != nil {
		return state, err
	}
	return state, nil
}

func handleReviseIfNeeded(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	state.ensureOpenSpecDefaults()
	if state.ReviewAction != "revise" {
		return state, nil
	}

	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("revise-if-needed: %w", err)
	}
	if err := ensureCodeWorkspace(ctx, codeRT, in, &state); err != nil {
		return state, err
	}

	feedback := state.ReviewFeedback
	for state.ImplCycles < in.MaxImplCycles {
		if err := runSingleImplementCycle(ctx, codeRT, in, &state, feedback); err != nil {
			return state, err
		}
		reviewOut, err := rt.runCodeReviewSubflow(ctx, codeReviewInput{
			FlowInput:    in,
			State:        state,
			Cycle:        state.ImplCycles,
			RestoreState: "In Progress",
		})
		if err != nil {
			return state, err
		}
		state.Trace = append(state.Trace, reviewOut.Trace...)
		state.ReviewVerdict = reviewOut.Verdict.Verdict
		state.ReviewFeedback = reviewOut.Verdict.Feedback
		if reviewOut.Verdict.Verdict == "approve" {
			break
		}
		feedback = reviewOut.Verdict.Feedback
	}
	state.ReviewAction = "proceed"
	return state, nil
}

func handlePushPR(ctx hatchet.Context, reviewVerdict, reviseIfNeeded *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	parent := reviewVerdict
	if reviseIfNeeded != nil && !ctx.WasSkipped(reviseIfNeeded) {
		parent = reviseIfNeeded
	}
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	state.ensureOpenSpecDefaults()

	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("push-pr: %w", err)
	}
	pushCmd := buildPushPRCommand(state.Branch, state.IssueID, state.Title)
	pushRes, err := codeRT.sandbox.RunStep(ctx, "push-pr", 1, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.codeWorkspaceID(),
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("push-pr: push commits to %s: %w", state.Branch, err)
	}
	state.setCodeWorkspaceID(pushRes.ID)
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "implement:push")
	return state, nil
}

func runSingleImplementCycle(
	ctx hatchet.DurableContext,
	codeRT devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	feedback string,
) error {
	state.ImplCycles++
	implPrompt, err := codeRT.renderPrompt(prompts.Implementer, state.implementerPromptData(feedback))
	if err != nil {
		return err
	}
	implRes, implOut, err := runAgyStepWithAuthEscalation(ctx, codeRT, in, state, agyStepSpec{
		Stage:        "implement",
		Cycle:        state.ImplCycles,
		Model:        in.Models.Implementer,
		Mode:         agyModeAuto,
		Prompt:       implPrompt,
		ResumeFrom:   state.codeWorkspaceID(),
		RestoreState: "In Progress",
	})
	if err != nil {
		return err
	}
	state.setCodeWorkspaceID(implRes.ID)
	state.Diff = strings.TrimSpace(implOut.Response)
	state.Trace = append(state.Trace, fmt.Sprintf("implement:%d", state.ImplCycles))
	return nil
}
