package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hatchet-dev/hatchet/pkg/client/create" //nolint:staticcheck // required to implement hatchet.Context.ParentOutput
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

type fakeDurableContext struct {
	hatchet.DurableContext
	parentState devFlowState
	parentErr   error
	waitErr     error
	logs        []string
}

func (f *fakeDurableContext) Log(message string) {
	f.logs = append(f.logs, message)
}

func (f *fakeDurableContext) ParentOutput(_ create.NamedTask, output any) error {
	if f.parentErr != nil {
		return f.parentErr
	}
	raw, err := json.Marshal(f.parentState)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, output)
}

func (f *fakeDurableContext) WaitForEvent(_, _ string, _ ...hatchet.UserEventConditionOpt) (*hatchet.SingleWaitResult, error) {
	if f.waitErr != nil {
		return nil, f.waitErr
	}
	return nil, errors.New("unexpected WaitForEvent in unit test")
}

func TestDevFlowInputDefaults(t *testing.T) {
	got := (devFlowInput{}).withDefaults()

	if got.IssueID != "HATCH-1" {
		t.Fatalf("IssueID = %q, want HATCH-1", got.IssueID)
	}
	if got.Title != "Hello world feature" {
		t.Fatalf("Title = %q, want Hello world feature", got.Title)
	}
	if got.Repo != "hatchery/demo" {
		t.Fatalf("Repo = %q, want hatchery/demo", got.Repo)
	}
	if got.MaxPlanCycles != 3 || got.MaxImplCycles != 3 || got.MaxCICycles != 3 {
		t.Fatalf("cycles = (%d, %d, %d), want (3, 3, 3)", got.MaxPlanCycles, got.MaxImplCycles, got.MaxCICycles)
	}
	if got.Models.Planner != defaultDevFlowModel || got.Models.Concluder != defaultDevFlowModel {
		t.Fatalf("unexpected default models: %+v", got.Models)
	}
}

func TestDevFlowInputPreservesOverrides(t *testing.T) {
	got := (devFlowInput{
		IssueID:       "ENG-99",
		Title:         "Add billing webhook",
		Repo:          "voxdez/hatchery",
		MaxPlanCycles: 2,
		MaxImplCycles: 4,
		MaxCICycles:   5,
		Models: devFlowModels{
			Planner:      "gemini-pro-custom",
			PlanReviewer: "gemini-flash-custom",
		},
	}).withDefaults()

	if got.IssueID != "ENG-99" || got.Repo != "voxdez/hatchery" {
		t.Fatalf("unexpected identity overrides: %+v", got)
	}
	if got.MaxPlanCycles != 2 || got.MaxImplCycles != 4 || got.MaxCICycles != 5 {
		t.Fatalf("cycles = (%d, %d, %d), want (2, 4, 5)", got.MaxPlanCycles, got.MaxImplCycles, got.MaxCICycles)
	}
	if got.Models.Planner != "gemini-pro-custom" || got.Models.PlanReviewer != "gemini-flash-custom" {
		t.Fatalf("unexpected model overrides: %+v", got.Models)
	}
	if got.Models.Implementer != defaultDevFlowModel {
		t.Fatalf("Implementer = %q, want %q", got.Models.Implementer, defaultDevFlowModel)
	}
}

func TestDevFlowLinearPipelineEndToEnd(t *testing.T) {
	in := devFlowInput{
		IssueID:               "ENG-7",
		Title:                 "Linear flow test",
		Repo:                  "sachin/hatchery",
		MaxPlanCycles:         3,
		MaxImplCycles:         3,
		MaxCICycles:           3,
		SimulatePlanRevisions: 1,
		SimulateImplRevisions: 1,
		SimulateCIFailures:    1,
	}

	ctx := &fakeDurableContext{}
	state, err := handleIntake(ctx, in)
	if err != nil {
		t.Fatalf("handleIntake: %v", err)
	}
	if state.Branch != "hatchery/eng-7" {
		t.Fatalf("branch = %q, want hatchery/eng-7", state.Branch)
	}

	ctx.parentState = state
	state, err = handlePlanAndReview(ctx, in, nil)
	if err != nil {
		t.Fatalf("handlePlanAndReview: %v", err)
	}
	if state.PlanCycles != 2 {
		t.Fatalf("PlanCycles = %d, want 2", state.PlanCycles)
	}

	ctx.parentState = state
	state, err = handleOpenPR(ctx, in, nil)
	if err != nil {
		t.Fatalf("handleOpenPR: %v", err)
	}
	if !strings.Contains(state.PRURL, "sachin/hatchery/pulls/1") {
		t.Fatalf("PRURL = %q", state.PRURL)
	}

	ctx.parentState = state
	state, err = handleImplementAndReview(ctx, in, nil)
	if err != nil {
		t.Fatalf("handleImplementAndReview: %v", err)
	}
	if state.ImplCycles != 2 {
		t.Fatalf("ImplCycles = %d, want 2", state.ImplCycles)
	}

	ctx.parentState = state
	state, err = handleCIAndFix(ctx, in, nil)
	if err != nil {
		t.Fatalf("handleCIAndFix: %v", err)
	}
	if !state.CIPassed || state.CICycles != 2 {
		t.Fatalf("CI state = (%t, %d), want (true, 2)", state.CIPassed, state.CICycles)
	}

	ctx.parentState = state
	state, err = handlePRReview(ctx, in, nil)
	if err != nil {
		t.Fatalf("handlePRReview: %v", err)
	}
	if !state.PRApproved {
		t.Fatalf("PRApproved = false, want true")
	}

	ctx.parentState = state
	state, err = handleConclude(ctx, in, nil)
	if err != nil {
		t.Fatalf("handleConclude: %v", err)
	}
	if state.FinalState != "Done" {
		t.Fatalf("FinalState = %q, want Done", state.FinalState)
	}
	if !slices.Contains(state.Trace, "conclude") || !slices.Contains(state.Trace, "linear:Done") {
		t.Fatalf("unexpected trace: %v", state.Trace)
	}
}

func TestDevFlowCycleCapsAndEscalation(t *testing.T) {
	in := devFlowInput{
		IssueID:               "ENG-8",
		MaxPlanCycles:         2,
		MaxImplCycles:         2,
		MaxCICycles:           2,
		SimulatePlanRevisions: 5,
		SimulateImplRevisions: 5,
		SimulateCIFailures:    2,
	}

	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID: "ENG-8",
			Title:   "Cap test",
			Repo:    "sachin/hatchery",
			Branch:  "hatchery/eng-8",
		},
	}

	state, err := handlePlanAndReview(ctx, in, nil)
	if err != nil {
		t.Fatalf("handlePlanAndReview cap: %v", err)
	}
	if state.PlanCycles != 2 {
		t.Fatalf("PlanCycles = %d, want 2", state.PlanCycles)
	}

	ctx.parentState = state
	state, err = handleImplementAndReview(ctx, in, nil)
	if err != nil {
		t.Fatalf("handleImplementAndReview cap: %v", err)
	}
	if state.ImplCycles != 2 {
		t.Fatalf("ImplCycles = %d, want 2", state.ImplCycles)
	}

	// Simulate 2 CI failures (hits MaxCICycles=2 -> Needs Human -> auto-approve resumes -> cycle 3 passes).
	ctx.parentState = state
	state, err = handleCIAndFix(ctx, in, nil)
	if err != nil {
		t.Fatalf("handleCIAndFix escalation: %v", err)
	}
	if !state.CIPassed || state.CICycles != 3 {
		t.Fatalf("CI escalation = (%t, %d), want (true, 3)", state.CIPassed, state.CICycles)
	}
	if !slices.Contains(state.Trace, "linear:Needs Human") {
		t.Fatalf("expected Needs Human in trace: %v", state.Trace)
	}
}

func TestDevFlowWaitHumanGateErrorAndParentErrors(t *testing.T) {
	wantErr := errors.New("event wait failed")
	ctx := &fakeDurableContext{
		parentState: devFlowState{IssueID: "ENG-9", Branch: "hatchery/eng-9"},
		waitErr:     wantErr,
	}
	var trace []string
	_, err := waitHumanGate(ctx, devFlowInput{WaitForHuman: true}, "ENG-9", "plan", &trace)
	if !errors.Is(err, wantErr) {
		t.Fatalf("waitHumanGate err = %v, want %v", err, wantErr)
	}

	parentErr := errors.New("missing parent")
	errCtx := &fakeDurableContext{parentErr: parentErr}
	if _, err := handleOpenPR(errCtx, devFlowInput{}, &hatchet.Task{}); !errors.Is(err, parentErr) {
		t.Fatalf("handleOpenPR parent err = %v, want %v", err, parentErr)
	}
	if _, err := handleConclude(errCtx, devFlowInput{}, &hatchet.Task{}); !errors.Is(err, parentErr) {
		t.Fatalf("handleConclude parent err = %v, want %v", err, parentErr)
	}
}
