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
	state.SkipLinear = state.SkipLinear || in.SkipLinear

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
	if err := pushImplementationPatch(ctx, codeRT, &state); err != nil {
		return state, err
	}
	if err := refreshProjectRootfsImage(ctx, codeRT, &state); err != nil {
		return state, fmt.Errorf("apply-change: %w", err)
	}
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
		PromptName:   prompts.Implementer,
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

func pushImplementationPatch(ctx hatchet.Context, codeRT devFlowRuntime, state *devFlowState) error {
	cycle := max(state.ImplCycles, 1)
	pushCmd := buildPushPRCommand(state.Branch, state.IssueID, state.Title)
	pushRes, err := codeRT.sandbox.RunStep(ctx, "push-pr", cycle, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.codeWorkspaceID(),
		Image:       state.effectiveRootfsImage(),
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return fmt.Errorf("push-pr: push commits to %s: %w", state.Branch, err)
	}
	state.setCodeWorkspaceID(pushRes.ID)
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "implement:push")
	return nil
}
