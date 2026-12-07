package main

import (
	"fmt"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
)

const (
	openSpecImplementWorkflowName     = "openspec-implement-flow"
	openSpecImplementTerminalTaskName = "apply-and-archive"
)

func registerOpenSpecImplementFlow(client *hatchet.Client, rt devFlowRuntime) hatchet.WorkflowBase {
	wf := client.NewWorkflow(openSpecImplementWorkflowName)

	wf.NewDurableTask(openSpecImplementTerminalTaskName, func(ctx hatchet.DurableContext, in subFlowInput) (devFlowState, error) {
		return runApplyAndArchive(ctx, rt, in.FlowInput, in.State)
	}, hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	return wf
}

func runInlineOpenSpecImplementFlow(ctx hatchet.DurableContext, rt devFlowRuntime, in subFlowInput) (devFlowState, error) {
	return runApplyAndArchive(ctx, rt, in.FlowInput, in.State)
}

func runApplyAndArchive(ctx hatchet.DurableContext, rt devFlowRuntime, raw devFlowInput, state devFlowState) (devFlowState, error) {
	in := raw.withDefaults()
	state.ensureOpenSpecDefaults()

	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("openspec-implement-flow: %w", err)
	}
	if err := ensureCodeWorkspace(ctx, codeRT, in, &state); err != nil {
		return state, err
	}

	if err := runImplementAndReviewSubflowLoop(ctx, rt, codeRT, in, &state); err != nil {
		return state, err
	}

	if err := runCodeLevelOpenSpecArchive(ctx, codeRT, in, &state); err != nil {
		return state, err
	}

	pushCmd := buildPushPRCommand(state.Branch, state.IssueID, state.Title, state.ChangeID)
	pushRes, err := codeRT.sandbox.RunStep(ctx, "push-pr", 1, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.codeWorkspaceID(),
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("openspec-implement-flow: push commits to %s: %w", state.Branch, err)
	}
	state.setCodeWorkspaceID(pushRes.ID)
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if archivedDir := parseArchivedDir(pushRes.Stdout); archivedDir != "" {
		state.ArchivedChangeDir = archivedDir
	}
	state.Trace = append(state.Trace, "implement:push")
	return state, nil
}

func runImplementAndReviewSubflowLoop(
	ctx hatchet.DurableContext,
	parentRT devFlowRuntime,
	codeRT devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
) error {
	var feedback string
	for cycle := 1; cycle <= in.MaxImplCycles; cycle++ {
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

		reviewOut, err := parentRT.runCodeReviewSubflow(ctx, codeReviewInput{
			FlowInput:    in,
			State:        *state,
			Cycle:        state.ImplCycles,
			RestoreState: "In Progress",
		})
		if err != nil {
			return err
		}
		state.Trace = append(state.Trace, reviewOut.Trace...)
		if reviewOut.Verdict.Verdict == "approve" {
			return nil
		}
		feedback = reviewOut.Verdict.Feedback
	}
	return nil
}

func runCodeLevelOpenSpecArchive(ctx hatchet.DurableContext, codeRT devFlowRuntime, in devFlowInput, state *devFlowState) error {
	archivePrompt, err := codeRT.renderPrompt(prompts.Archiver, state.archiverPromptData())
	if err != nil {
		return err
	}
	archRes, _, err := runAgyStepWithAuthEscalation(ctx, codeRT, in, state, agyStepSpec{
		Stage:        "openspec-archive",
		Cycle:        1,
		Model:        in.Models.Archiver,
		Mode:         agyModeAuto,
		Prompt:       archivePrompt,
		ResumeFrom:   state.codeWorkspaceID(),
		RestoreState: "In Progress",
	})
	if err != nil {
		return err
	}
	state.setCodeWorkspaceID(archRes.ID)
	state.Trace = append(state.Trace, "openspec:archive")
	return nil
}
