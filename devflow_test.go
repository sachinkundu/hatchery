package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/client/create" //nolint:staticcheck // required to implement hatchet.Context.ParentOutput
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
)

func mustTestPrompts(t *testing.T) prompts.Store {
	t.Helper()
	store, err := prompts.NewDirRenderer("prompts")
	if err != nil {
		t.Fatalf("load test prompts: %v", err)
	}
	return store
}

type recordedSandboxCall struct {
	stage string
	cycle int
	req   microvm.Request
}

type recordedEnsureImageCall struct {
	workspaceJobID string
	repo           string
	dockerfile     string
}

type fakeSandboxRunner struct {
	calls       []recordedSandboxCall
	runFn       func(call recordedSandboxCall) (microvm.Result, error)
	ensureCalls []recordedEnsureImageCall
	ensureFn    func(workspaceJobID, repo, dockerfile string) (string, error)
	logs        map[string]string
}

func (f *fakeSandboxRunner) RunStep(_ hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error) {
	call := recordedSandboxCall{stage: stage, cycle: cycle, req: req}
	f.calls = append(f.calls, call)
	if f.runFn != nil {
		return f.runFn(call)
	}
	return microvm.Result{
		ID:    fmt.Sprintf("job-%s-%d", stage, cycle),
		State: "completed",
	}, nil
}

func (f *fakeSandboxRunner) EnsureImage(_ context.Context, workspaceJobID, repo, dockerfile string) (string, error) {
	f.ensureCalls = append(f.ensureCalls, recordedEnsureImageCall{
		workspaceJobID: workspaceJobID,
		repo:           repo,
		dockerfile:     dockerfile,
	})
	if f.ensureFn != nil {
		return f.ensureFn(workspaceJobID, repo, dockerfile)
	}
	return "", nil
}

func (f *fakeSandboxRunner) ReadLog(_ context.Context, jobID, name string) (string, error) {
	if f.logs != nil {
		if body, ok := f.logs[jobID+"/"+name]; ok {
			return body, nil
		}
	}
	return "", errors.New("log not found")
}

type recordedLinearMove struct {
	issueID string
	state   string
	comment linear.CommentInput
}

type recordedEnsureState struct {
	teamID    string
	stateName string
	stateType string
}

type fakeLinearClient struct {
	issue        linear.Issue
	issueContext *linear.IssueContext
	getErr       error
	getCalls     int
	moveErr      error
	moves        []recordedLinearMove

	projectIssuesFn func(filter linear.ListProjectIssuesFilter) ([]linear.Issue, error)
	listFilters     []linear.ListProjectIssuesFilter

	commentsByIssue map[string][]linear.Comment
	listCommentsErr error
	commentQueries  []string

	projectTargets map[string]linear.ProjectTarget
	resolveProjErr error
	resolvedProjs  []string

	ensuredStates  []recordedEnsureState
	ensureStateErr error

	createdIssues []linear.CreateIssueInput
	createFn      func(idx int, in linear.CreateIssueInput) (linear.Issue, error)
	createErr     error
}

func (f *fakeLinearClient) GetIssue(_ context.Context, idOrIdentifier string) (linear.Issue, error) {
	f.getCalls++
	if f.getErr != nil {
		return linear.Issue{}, f.getErr
	}
	if f.issue.Identifier == "" {
		f.issue.Identifier = idOrIdentifier
	}
	return f.issue, nil
}

func (f *fakeLinearClient) GetIssueContext(ctx context.Context, idOrIdentifier string) (linear.IssueContext, error) {
	if f.issueContext != nil {
		f.getCalls++
		if f.getErr != nil {
			return linear.IssueContext{}, f.getErr
		}
		ic := *f.issueContext
		if ic.Issue.Identifier == "" {
			ic.Issue.Identifier = idOrIdentifier
		}
		return ic, nil
	}
	issue, err := f.GetIssue(ctx, idOrIdentifier)
	if err != nil {
		return linear.IssueContext{}, err
	}
	return linear.IssueContext{Issue: issue}, nil
}

func (f *fakeLinearClient) MoveAndComment(_ context.Context, issueIDOrIdentifier, stateName string, comment linear.CommentInput) error {
	if f.moveErr != nil {
		return f.moveErr
	}
	f.moves = append(f.moves, recordedLinearMove{
		issueID: issueIDOrIdentifier,
		state:   stateName,
		comment: comment,
	})
	return nil
}

func (f *fakeLinearClient) ListProjectIssues(_ context.Context, filter linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
	f.listFilters = append(f.listFilters, filter)
	if f.projectIssuesFn != nil {
		return f.projectIssuesFn(filter)
	}
	return nil, nil
}

func (f *fakeLinearClient) ListIssueComments(_ context.Context, issueIDOrIdentifier string) ([]linear.Comment, error) {
	f.commentQueries = append(f.commentQueries, issueIDOrIdentifier)
	if f.listCommentsErr != nil {
		return nil, f.listCommentsErr
	}
	if f.commentsByIssue != nil {
		return f.commentsByIssue[issueIDOrIdentifier], nil
	}
	return nil, nil
}

func (f *fakeLinearClient) ResolveProjectTarget(_ context.Context, projectName string) (linear.ProjectTarget, error) {
	f.resolvedProjs = append(f.resolvedProjs, projectName)
	if f.resolveProjErr != nil {
		return linear.ProjectTarget{}, f.resolveProjErr
	}
	if f.projectTargets != nil {
		if t, ok := f.projectTargets[projectName]; ok {
			return t, nil
		}
	}
	return linear.ProjectTarget{
		ProjectID:   "proj-id-" + strings.ToLower(projectName),
		ProjectName: projectName,
		TeamID:      "team-id-1",
		TeamKey:     "SAC",
	}, nil
}

func (f *fakeLinearClient) EnsureTeamWorkflowState(_ context.Context, teamID, stateName, stateType string) (linear.WorkflowState, error) {
	f.ensuredStates = append(f.ensuredStates, recordedEnsureState{
		teamID:    teamID,
		stateName: stateName,
		stateType: stateType,
	})
	if f.ensureStateErr != nil {
		return linear.WorkflowState{}, f.ensureStateErr
	}
	return linear.WorkflowState{ID: "state-" + strings.ToLower(stateName), Name: stateName, Type: stateType}, nil
}

func (f *fakeLinearClient) CreateIssue(_ context.Context, in linear.CreateIssueInput) (linear.Issue, error) {
	f.createdIssues = append(f.createdIssues, in)
	if f.createErr != nil {
		return linear.Issue{}, f.createErr
	}
	idx := len(f.createdIssues)
	if f.createFn != nil {
		return f.createFn(idx, in)
	}
	ident := fmt.Sprintf("SAC-%d", 500+idx)
	return linear.Issue{
		ID:          "uuid-" + strings.ToLower(ident),
		Identifier:  ident,
		Title:       in.Title,
		Description: in.Description,
		URL:         "https://linear.app/sachin/issue/" + ident,
	}, nil
}

type fakeForgeProvider struct {
	createdPRs     []forge.CreatePRInput
	prResp         forge.PullRequest
	createErr      error
	markReadyCalls int
	markReadyResp  forge.PullRequest
	markReadyErr   error
	mergedPRs      []int
	mergeCalls     int
	mergeErr       error
	mergeErrs      []error

	ciResponses []forge.CIStatus
	ciErrs      []error
	ciCall      int
	failingLogs string

	activitySteps       []forge.PRActivity
	activityIdx         int
	prComments          []string
	submittedReviews    []forge.SubmitPRReviewInput
	submitReviewErrs    []error
	updatedPRBodies     []string
	updateBodyErr       error
	uploadedAttachments [][]forge.AttachmentInput
	replaceAttachErr    error
}

func (f *fakeForgeProvider) CreateDraftPR(_ context.Context, input forge.CreatePRInput) (forge.PullRequest, error) {
	f.createdPRs = append(f.createdPRs, input)
	if f.createErr != nil {
		return forge.PullRequest{}, f.createErr
	}
	if f.prResp.HTMLURL != "" && len(f.createdPRs) == 1 {
		return f.prResp, nil
	}
	num := 41 + len(f.createdPRs)
	title := input.Title
	if input.Draft && !strings.HasPrefix(title, "WIP: ") {
		title = "WIP: " + title
	}
	return forge.PullRequest{
		Number:  num,
		Title:   title,
		HTMLURL: fmt.Sprintf("https://forgejo.local/%s/pulls/%d", input.Repo, num),
		Head:    input.Head,
		Base:    input.Base,
		Draft:   input.Draft,
		State:   "open",
	}, nil
}

func (f *fakeForgeProvider) currentActivity() forge.PRActivity {
	if len(f.activitySteps) == 0 {
		return forge.PRActivity{PR: f.prResp}
	}
	idx := min(f.activityIdx, len(f.activitySteps)-1)
	return f.activitySteps[idx]
}

func (f *fakeForgeProvider) GetPR(_ context.Context, _ string, _ int) (forge.PullRequest, error) {
	return f.currentActivity().PR, nil
}

func (f *fakeForgeProvider) UpdatePRBody(_ context.Context, _ string, number int, body string) (forge.PullRequest, error) {
	f.updatedPRBodies = append(f.updatedPRBodies, body)
	if f.updateBodyErr != nil {
		return forge.PullRequest{}, f.updateBodyErr
	}
	pr := f.prResp
	pr.Number = number
	return pr, nil
}

func (f *fakeForgeProvider) ReplacePRAttachments(_ context.Context, _ string, _ int, assets []forge.AttachmentInput) ([]forge.Attachment, error) {
	copied := make([]forge.AttachmentInput, len(assets))
	copy(copied, assets)
	f.uploadedAttachments = append(f.uploadedAttachments, copied)
	if f.replaceAttachErr != nil {
		return nil, f.replaceAttachErr
	}
	out := make([]forge.Attachment, 0, len(assets))
	for i, a := range assets {
		out = append(out, forge.Attachment{
			ID:          int64(500 + i),
			Name:        a.Name,
			DownloadURL: "https://forgejo.local/attachments/" + a.Name,
			Size:        int64(len(a.Data)),
		})
	}
	return out, nil
}

func (f *fakeForgeProvider) MarkPRReady(_ context.Context, _ string, number int) (forge.PullRequest, error) {
	f.markReadyCalls++
	if f.markReadyErr != nil {
		return forge.PullRequest{}, f.markReadyErr
	}
	if f.markReadyResp.HTMLURL != "" {
		return f.markReadyResp, nil
	}
	pr := f.prResp
	pr.Number = number
	pr.Draft = false
	if pr.HTMLURL == "" {
		pr.HTMLURL = fmt.Sprintf("https://forgejo.local/repo/pulls/%d", number)
	}
	return pr, nil
}

func (f *fakeForgeProvider) MergePR(_ context.Context, _ string, number int) error {
	idx := f.mergeCalls
	f.mergeCalls++
	if idx < len(f.mergeErrs) {
		if err := f.mergeErrs[idx]; err != nil {
			return err
		}
		f.mergedPRs = append(f.mergedPRs, number)
		return nil
	}
	if f.mergeErr != nil {
		return f.mergeErr
	}
	f.mergedPRs = append(f.mergedPRs, number)
	return nil
}

func (f *fakeForgeProvider) ListPRReviews(_ context.Context, _ string, _ int) ([]forge.PRReview, error) {
	return f.currentActivity().Reviews, nil
}

func (f *fakeForgeProvider) SubmitPRReview(_ context.Context, input forge.SubmitPRReviewInput) (forge.PRReview, error) {
	idx := len(f.submittedReviews)
	f.submittedReviews = append(f.submittedReviews, input)
	if idx < len(f.submitReviewErrs) && f.submitReviewErrs[idx] != nil {
		return forge.PRReview{}, f.submitReviewErrs[idx]
	}
	return forge.PRReview{
		ID:       int64(800 + len(f.submittedReviews)),
		Author:   "hatchery-bot",
		State:    forge.ReviewStateComment,
		Body:     input.Body,
		CommitID: input.CommitID,
	}, nil
}

func (f *fakeForgeProvider) ListPRComments(_ context.Context, _ string, _ int) ([]forge.PRComment, error) {
	act := f.currentActivity()
	if f.activityIdx+1 < len(f.activitySteps) {
		f.activityIdx++
	}
	return act.Comments, nil
}

func (f *fakeForgeProvider) CreatePRComment(_ context.Context, _ string, _ int, body string) (forge.PRComment, error) {
	f.prComments = append(f.prComments, body)
	return forge.PRComment{ID: int64(900 + len(f.prComments)), Author: "hatchery-bot", Body: body}, nil
}

func (f *fakeForgeProvider) GetCIStatus(_ context.Context, _, sha string) (forge.CIStatus, error) {
	idx := f.ciCall
	f.ciCall++
	var err error
	if idx < len(f.ciErrs) {
		err = f.ciErrs[idx]
	}
	if idx < len(f.ciResponses) {
		st := f.ciResponses[idx]
		if st.SHA == "" {
			st.SHA = sha
		}
		return st, err
	}
	return forge.CIStatus{SHA: sha, State: forge.CIStateSuccess, Summary: "all checks passed"}, err
}

func (f *fakeForgeProvider) WaitForCI(ctx context.Context, repo, sha string, _ forge.WaitCIOptions) (forge.CIStatus, error) {
	return f.GetCIStatus(ctx, repo, sha)
}

func (f *fakeForgeProvider) GetFailingJobLogs(_ context.Context, _, _ string) (string, error) {
	if f.failingLogs != "" {
		return f.failingLogs, nil
	}
	return "FAIL TestAdd: expected 4, got 5", nil
}

type fakeDurableContext struct {
	hatchet.DurableContext
	ctx              context.Context
	runID            string
	parentState      devFlowState
	parentQueue      []any
	wasSkipped       bool
	parentErr        error
	waitErr          error
	waitEvents       []string
	waitExprs        []string
	waitResults      []humanGateResponse
	forgeWaitEvents  []string
	forgeWaitExprs   []string
	forgeWaitResults []any
	logs             []string
}

func (f *fakeDurableContext) WaitForForgeEvent(eventKey, expr string, out any) error {
	f.forgeWaitEvents = append(f.forgeWaitEvents, eventKey)
	f.forgeWaitExprs = append(f.forgeWaitExprs, expr)
	if f.waitErr != nil {
		return f.waitErr
	}
	if len(f.forgeWaitResults) > 0 && out != nil {
		raw, err := json.Marshal(f.forgeWaitResults[0])
		if err != nil {
			return err
		}
		f.forgeWaitResults = f.forgeWaitResults[1:]
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (f *fakeDurableContext) baseCtx() context.Context {
	if f.ctx != nil {
		return f.ctx
	}
	return context.Background()
}

func (f *fakeDurableContext) Deadline() (time.Time, bool) { return f.baseCtx().Deadline() }
func (f *fakeDurableContext) Done() <-chan struct{}       { return f.baseCtx().Done() }
func (f *fakeDurableContext) Err() error                  { return f.baseCtx().Err() }
func (f *fakeDurableContext) Value(key any) any           { return f.baseCtx().Value(key) }
func (f *fakeDurableContext) GetContext() context.Context { return f.baseCtx() }

func (f *fakeDurableContext) WorkflowRunId() string { //nolint:revive // implements hatchet.Context
	if f.runID != "" {
		return f.runID
	}
	return "00000000-0000-0000-0000-000000000001"
}

func (f *fakeDurableContext) Log(message string) {
	f.logs = append(f.logs, message)
}

func (f *fakeDurableContext) ParentOutput(_ create.NamedTask, output any) error {
	if f.parentErr != nil {
		return f.parentErr
	}
	var src any = f.parentState
	if len(f.parentQueue) > 0 {
		src = f.parentQueue[0]
		f.parentQueue = f.parentQueue[1:]
	}
	raw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, output)
}

func (f *fakeDurableContext) WasSkipped(_ create.NamedTask) bool {
	return f.wasSkipped
}

func runTestPlanningDAG(ctx *fakeDurableContext, in devFlowInput, rt devFlowRuntime) (devFlowState, error) {
	state, err := handleProposeAndReview(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.parentState = state
	state, err = handleDesignAndReview(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.parentState = state
	return handleSpecsAndTasks(ctx, in, nil, rt)
}

func runTestImplementationDAG(ctx *fakeDurableContext, in devFlowInput, rt devFlowRuntime) (devFlowState, error) {
	state, err := handleApplyChange(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.parentState = state
	return handleCodeReview(ctx, in, nil, rt)
}

func (f *fakeDurableContext) WaitForGate(eventKey, expr string, out *humanGateResponse) error {
	f.waitEvents = append(f.waitEvents, eventKey)
	f.waitExprs = append(f.waitExprs, expr)
	if f.waitErr != nil {
		return f.waitErr
	}
	if len(f.waitResults) == 0 {
		return errors.New("unexpected WaitForEvent in unit test")
	}
	*out = f.waitResults[0]
	f.waitResults = f.waitResults[1:]
	return nil
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return string(b)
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
	if got.Models.Planner != defaultPlanModel ||
		got.Models.Proposer != defaultPlanModel ||
		got.Models.Designer != defaultPlanModel ||
		got.Models.SpecTasks != defaultPlanModel {
		t.Fatalf("unexpected default planning models: %+v", got.Models)
	}
	if got.Models.PlanReviewer != defaultPlanReviewModel ||
		got.Models.ProposalReviewer != defaultPlanReviewModel ||
		got.Models.DesignReviewer != defaultPlanReviewModel ||
		got.Models.SpecTasksReviewer != defaultPlanReviewModel {
		t.Fatalf("unexpected default planning review models: %+v", got.Models)
	}
	if got.Models.Implementer != defaultImplModel ||
		got.Models.Archiver != defaultImplModel ||
		got.Models.CIFixer != defaultImplModel ||
		got.Models.BugReproducer != defaultImplModel ||
		got.Models.BugFixer != defaultImplModel {
		t.Fatalf("unexpected default implementation models: %+v", got.Models)
	}
	if got.Models.CodeReviewer != defaultCodeReviewModel ||
		got.Models.BugReviewer != defaultCodeReviewModel {
		t.Fatalf("unexpected default code review models: %+v", got.Models)
	}
	if got.Models.DemoPlanner != defaultPlanReviewModel ||
		got.Models.DemoVerifier != defaultPlanReviewModel ||
		got.Models.DemoPlanner == got.Models.Implementer ||
		got.Models.DemoVerifier == got.Models.Implementer {
		t.Fatalf("expected non-implementer default demo models (%s), got: %+v", defaultPlanReviewModel, got.Models)
	}
	if got.Models.Concluder != defaultDevFlowModel {
		t.Fatalf("unexpected default concluder model: %+v", got.Models)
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
	if got.Models.Proposer != "gemini-pro-custom" || got.Models.Designer != "gemini-pro-custom" || got.Models.SpecTasks != "gemini-pro-custom" {
		t.Fatalf("expected planning sub-models to inherit Planner override: %+v", got.Models)
	}
	if got.Models.ProposalReviewer != "gemini-flash-custom" || got.Models.DesignReviewer != "gemini-flash-custom" || got.Models.SpecTasksReviewer != "gemini-flash-custom" {
		t.Fatalf("expected planning reviewers to inherit PlanReviewer override: %+v", got.Models)
	}
	if got.Models.Implementer != defaultImplModel ||
		got.Models.CodeReviewer != defaultCodeReviewModel ||
		got.Models.DemoPlanner != "gemini-flash-custom" ||
		got.Models.DemoVerifier != "gemini-flash-custom" ||
		got.Models.Archiver != defaultImplModel ||
		got.Models.CIFixer != defaultImplModel {
		t.Fatalf("unexpected default code models: %+v", got.Models)
	}

	// When Implementer is overridden to match PlanReviewer, DemoPlanner/DemoVerifier still pick a distinct model.
	opusImpl := (devFlowInput{
		Models: devFlowModels{
			Implementer: defaultPlanReviewModel,
		},
	}).withDefaults()
	if opusImpl.Models.DemoPlanner == opusImpl.Models.Implementer || opusImpl.Models.DemoVerifier == opusImpl.Models.Implementer {
		t.Fatalf("expected DemoPlanner/DemoVerifier to differ from Implementer=%q: %+v", opusImpl.Models.Implementer, opusImpl.Models)
	}

	// Explicit overrides (even when author and reviewer intentionally match) are honored.
	sameModel := (devFlowInput{
		Models: devFlowModels{
			Implementer:  "same-custom-model",
			CodeReviewer: "same-custom-model",
		},
	}).withDefaults()
	if sameModel.Models.Implementer != "same-custom-model" ||
		sameModel.Models.CodeReviewer != "same-custom-model" ||
		sameModel.Models.Archiver != "same-custom-model" ||
		sameModel.Models.CIFixer != "same-custom-model" ||
		sameModel.Models.BugReproducer != "same-custom-model" ||
		sameModel.Models.BugFixer != "same-custom-model" {
		t.Fatalf("expected explicit matching overrides and workhorse fallbacks to be preserved: %+v", sameModel.Models)
	}
}

func TestDevFlowFirstHalfWiredEndToEnd(t *testing.T) {
	lin := &fakeLinearClient{
		issue: linear.Issue{
			ID:          "uuid-sac-299",
			Identifier:  "SAC-299",
			Title:       "Wire OpenSpec dev-flow",
			Description: "Move planning and implementation to OpenSpec sub-flows",
			URL:         "https://linear.app/sachin/issue/SAC-299",
		},
	}
	fg := &fakeForgeProvider{}
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "intake", "openspec-bootstrap", "design-sync-base", "specs-sync-base":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=aaaa1111\n"}, nil
			case "propose":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("## Proposal v%d", call.cycle)}),
				}, nil
			case "proposal-review":
				verdict := reviewVerdict{Verdict: "approve", Summary: "Proposal solid"}
				if call.cycle == 1 {
					verdict = reviewVerdict{Verdict: "revise", Summary: "Clarify capabilities", Feedback: "List modified capability"}
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: mustJSON(t, verdict)}),
				}, nil
			case "push-proposal":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=prop1111\n"}, nil
			case "design":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "## Design v1"}),
				}, nil
			case "design-review":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Design matches architecture.md"}`}),
				}, nil
			case "push-design":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn1111\n"}, nil
			case "specs-tasks":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Generated specs and tasks.md"}),
				}, nil
			case "openspec-validate":
				if call.cycle == 1 {
					return microvm.Result{ID: id, State: "failed", Stderr: "tasks.md missing checkbox"}, errors.New("exit status 1")
				}
				return microvm.Result{ID: id, State: "completed"}, nil
			case "specs-tasks-review":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Specs and tasks valid"}`}),
				}, nil
			case "plan-demo":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Wrote demo-plan.md"}),
				}, nil
			case "demo-plan-validate":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "open-wip-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=bbbb2222\n"}, nil
			case "implement":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("Applied tasks v%d", call.cycle)}),
				}, nil
			case "code-review":
				verdict := reviewVerdict{Verdict: "approve", Summary: "All OpenSpec, quality, and SAST checks clean"}
				if call.cycle == 1 {
					verdict = reviewVerdict{
						Verdict: "revise",
						Summary: "Path traversal check needed",
						Findings: []reviewFinding{
							{
								Category: "security",
								Severity: "high",
								Path:     "calc.go",
								Line:     14,
								Title:    "Path traversal",
								Message:  "Validate path under root",
							},
						},
					}
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: mustJSON(t, verdict)}),
				}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Visual demo verified"}`}),
				}, nil
			case "push-pr":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: "HEAD_SHA=cccc3333\n",
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := devFlowRuntime{
		sandbox: sb,
		linear:  lin,
		prompts: mustTestPrompts(t),
		forge: func(provider, remote string) (forge.Provider, error) {
			if provider != "forgejo" || !strings.Contains(remote, "forgejo.local") {
				t.Errorf("unexpected forge args: provider=%q remote=%q", provider, remote)
			}
			return fg, nil
		},
	}

	in := devFlowInput{
		IssueID:        "SAC-299",
		GitProvider:    "forgejo",
		GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
		VMGitRemote:    "http://10.200.0.1:8098/sachin/hatchery-test.git",
		Repo:           "sachin/hatchery-test",
		BaseBranch:     "main",
		GitAuthorName:  "Hatchery",
		GitAuthorEmail: "hatchery-bot@local",
		MaxPlanCycles:  3,
		MaxImplCycles:  3,
		Models: devFlowModels{
			Planner:      "gemini-4-neon-high",
			PlanReviewer: "gemini-4-neon-medium",
			Implementer:  "gemini-4-neon-high",
			CodeReviewer: "gemini-4-neon-medium",
		},
	}

	ctx := &fakeDurableContext{}
	state, err := handleIntake(ctx, in, rt)
	if err != nil {
		t.Fatalf("handleIntake: %v", err)
	}
	if state.Branch != "hatchery/sac-299" || state.ChangeID != "sac-299" || state.ChangeDir != "openspec/changes/sac-299" || state.WorkspaceJobID != "job-intake-1" {
		t.Fatalf("unexpected intake state: %+v", state)
	}
	if !strings.Contains(sb.calls[0].req.Command, "http://10.200.0.1:8098/sachin/hatchery-test.git") {
		t.Fatalf("intake should clone VMGitRemote, got: %s", sb.calls[0].req.Command)
	}

	ctx.parentState = state
	state, err = runTestPlanningDAG(ctx, in, rt)
	if err != nil {
		t.Fatalf("planning DAG: %v", err)
	}
	if state.ProposalCycles != 2 || state.DesignCycles != 1 || state.SpecTasksCycles != 2 || state.ProposalPRNumber != 42 || state.DesignPRNumber != 43 {
		t.Fatalf("unexpected OpenSpec plan state: %+v", state)
	}
	if !slices.Equal(fg.mergedPRs, []int{42, 43}) {
		t.Fatalf("expected Proposal PR #42 and Design PR #43 auto-merged, got %v", fg.mergedPRs)
	}

	ctx.parentState = state
	state, err = handlePlanDemo(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handlePlanDemo: %v", err)
	}
	if state.DemoPlanCycles != 1 || !slices.Contains(state.Trace, "demo-plan-validate:1:pass") {
		t.Fatalf("unexpected plan-demo state: %+v", state)
	}

	ctx.parentState = state
	state, err = handleOpenWIPPR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleOpenWIPPR: %v", err)
	}
	if state.PRNumber != 44 || !strings.Contains(state.PRURL, "/pulls/44") || state.HeadSHA != "bbbb2222" {
		t.Fatalf("unexpected open-wip-pr state: %+v", state)
	}
	if !slices.Contains(state.Trace, "open-wip-pr:"+state.PRURL) {
		t.Fatalf("expected open-wip-pr trace entry in %v", state.Trace)
	}
	if len(fg.createdPRs) != 3 || fg.createdPRs[0].Head != "hatchery/sac-299-proposal" || fg.createdPRs[1].Head != "hatchery/sac-299-design" || !fg.createdPRs[2].Draft || fg.createdPRs[2].Head != "hatchery/sac-299" {
		t.Fatalf("unexpected CreateDraftPR calls: %+v", fg.createdPRs)
	}
	if !strings.Contains(fg.createdPRs[2].Body, state.ProposalPRURL) || !strings.Contains(fg.createdPRs[2].Body, state.DesignPRURL) {
		t.Fatalf("draft PR body missing Proposal/Design PR URLs: %s", fg.createdPRs[2].Body)
	}

	ctx.parentState = state
	state, err = runTestImplementationDAG(ctx, in, rt)
	if err != nil {
		t.Fatalf("implementation DAG: %v", err)
	}
	if state.ImplCycles != 2 || state.HeadSHA != "cccc3333" || state.ArchivedChangeDir != "" || state.WorkspaceJobID != "job-demo-run-2" {
		t.Fatalf("unexpected impl state: %+v", state)
	}
	if slices.Contains(state.Trace, "openspec:archive") || !slices.Contains(state.Trace, "code-review:2:approve") || !slices.Contains(state.Trace, "demo-verify:2:approve") {
		t.Fatalf("expected active unarchived change and code-review:2:approve + demo-verify:2:approve in trace: %v", state.Trace)
	}
	if len(fg.submittedReviews) != 0 {
		t.Fatalf("expected quiet dev-flow code-review (0 PR review comments), got: %+v", fg.submittedReviews)
	}

	// Verify resume_from chaining across every sandbox step after intake.
	for i := 1; i < len(sb.calls); i++ {
		if sb.calls[i].req.ResumeFrom == "" {
			t.Errorf("call %d (%s) missing ResumeFrom", i, sb.calls[i].stage)
		}
	}
	// Verify Linear state transitions: Planning -> Plan Review (proposal) -> Planning -> Plan Review (design) -> Planning (specs/tasks) -> In Progress.
	gotStates := make([]string, 0, len(lin.moves))
	for _, m := range lin.moves {
		gotStates = append(gotStates, m.state)
	}
	wantStates := []string{"Planning", "Plan Review", "Planning", "Plan Review", "Planning", "In Progress"}
	if !slices.Equal(gotStates, wantStates) {
		t.Fatalf("linear moves = %v, want %v", gotStates, wantStates)
	}
	inProgressMove := lin.moves[len(lin.moves)-1]
	wantComment := formatOpenWIPPRComment(state)
	if inProgressMove.comment.CreateAsUser != "Hatchery" || inProgressMove.comment.Body != wantComment {
		t.Fatalf("In Progress move comment = %+v, want persona=Hatchery body=%q", inProgressMove.comment, wantComment)
	}
}

func TestDevFlowAuthEscalationAndDurableRetry(t *testing.T) {
	cases := []struct {
		name  string
		fail  func(call recordedSandboxCall) (microvm.Result, error)
		stage string
	}{
		{
			name:  "runner HTTP 412 precondition failed",
			stage: "propose",
			fail: func(_ recordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{}, &sandboxHTTPError{
					StatusCode: http.StatusPreconditionFailed,
					Status:     "412 Precondition Failed",
					Message:    "requested sandbox credential is not configured: agy-oauth-token",
				}
			},
		},
		{
			name:  "agy JSON ERROR authentication failed or timed out",
			stage: "propose",
			fail: func(_ recordedSandboxCall) (microvm.Result, error) {
				exit1 := 1
				return microvm.Result{
					ID:         "job-failed-1",
					State:      "failed",
					ExitStatus: &exit1,
					Stdout:     `{"status":"ERROR","error":"authentication failed or timed out"}`,
				}, errors.New("guest run exited with status 1")
			},
		},
		{
			name:  "stderr Authentication required",
			stage: "propose",
			fail: func(_ recordedSandboxCall) (microvm.Result, error) {
				exit1 := 1
				return microvm.Result{
					ID:         "job-failed-2",
					State:      "failed",
					ExitStatus: &exit1,
					Stderr:     "Error: Authentication required. Please login.",
				}, errors.New("guest run exited with status 1")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			lin := &fakeLinearClient{}
			sb := &fakeSandboxRunner{
				runFn: func(call recordedSandboxCall) (microvm.Result, error) {
					if call.stage == tc.stage && attempts == 0 {
						attempts++
						return tc.fail(call)
					}
					switch call.stage {
					case "openspec-bootstrap", "design-sync-base", "specs-sync-base", "openspec-validate":
						return microvm.Result{ID: "job-" + call.stage, State: "completed", Stdout: "HEAD_SHA=baseok1\n"}, nil
					case "push-proposal", "push-design":
						return microvm.Result{ID: "job-" + call.stage, State: "completed", Stdout: "HEAD_SHA=planok1\n"}, nil
					}
					if strings.HasSuffix(call.stage, "-review") {
						return microvm.Result{
							ID:     "job-review-ok",
							State:  "completed",
							Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`}),
						}, nil
					}
					return microvm.Result{
						ID:     "job-" + call.stage + "-ok",
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Recovered artifact"}),
					}, nil
				},
			}

			fg := &fakeForgeProvider{
				activitySteps: []forge.PRActivity{
					{
						PR: forge.PullRequest{Number: 42, State: "open"},
						Reviews: []forge.PRReview{
							{ID: 1, Author: "sachin", State: forge.ReviewStateApproved, SubmittedAt: time.Now()},
						},
					},
					{
						PR: forge.PullRequest{Number: 43, State: "open"},
						Reviews: []forge.PRReview{
							{ID: 2, Author: "sachin", State: forge.ReviewStateApproved, SubmittedAt: time.Now()},
						},
					},
				},
			}

			ctx := &fakeDurableContext{
				parentState: devFlowState{
					IssueID:        "SAC-299",
					Title:          "Auth escalation test",
					Repo:           "sachin/hatchery-test",
					BaseBranch:     "main",
					Branch:         "hatchery/sac-299",
					WorkspaceJobID: "job-intake-1",
				},
				waitResults: []humanGateResponse{
					{IssueID: "SAC-299", Gate: "auth", Action: "resume"},
				},
			}
			in := devFlowInput{IssueID: "SAC-299", WaitForHuman: true, MaxPlanCycles: 2}
			rt := devFlowRuntime{
				sandbox: sb,
				linear:  lin,
				forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
				prompts: mustTestPrompts(t),
			}

			state, err := runTestPlanningDAG(ctx, in, rt)
			if err != nil {
				t.Fatalf("planning DAG: %v", err)
			}
			if state.ProposalPRNumber != 42 || state.DesignPRNumber != 43 {
				t.Fatalf("unexpected plan state: %+v", state)
			}
			// Verify durable wait expression for auth gate.
			if len(ctx.waitExprs) < 1 || ctx.waitExprs[0] != "input.issue_id == 'SAC-299' && input.gate == 'auth'" {
				t.Fatalf("waitExprs = %v", ctx.waitExprs)
			}
			// Verify retry used a fresh attempt stage and preserved the bootstrapped workspace disk.
			if len(sb.calls) < 3 || sb.calls[2].stage != "propose-a1" || sb.calls[2].req.ResumeFrom != "job-openspec-bootstrap" {
				t.Fatalf("unexpected retry call: %+v", sb.calls)
			}
			// Verify Linear moved to Needs Human with refresh command and then restored to Planning.
			if len(lin.moves) < 2 || lin.moves[0].state != "Needs Human" || !strings.Contains(lin.moves[0].comment.Body, "./deploy/sync-agy-oauth.sh") {
				t.Fatalf("unexpected Needs Human move: %+v", lin.moves)
			}
			if lin.moves[1].state != "Planning" {
				t.Fatalf("expected restore to Planning, got: %+v", lin.moves[1])
			}
		})
	}
}

func TestDevFlowPlanPRReviseApproveAndAbort(t *testing.T) {
	t.Run("revise Proposal PR on REQUEST_CHANGES then approve+merge Proposal & Design PRs", func(t *testing.T) {
		lin := &fakeLinearClient{}
		var proposerPrompts []string
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "openspec-bootstrap", "design-sync-base", "specs-sync-base", "openspec-validate":
					return microvm.Result{ID: "job-" + call.stage, State: "completed", Stdout: "HEAD_SHA=base001\n"}, nil
				case "push-proposal", "push-design":
					return microvm.Result{ID: "job-" + call.stage, State: "completed", Stdout: "HEAD_SHA=plan001\n"}, nil
				case "push-proposal-feedback":
					return microvm.Result{ID: fmt.Sprintf("job-push-prop-fb-%d", call.cycle), State: "completed", Stdout: "HEAD_SHA=prop002\n"}, nil
				case "proposal-review", "design-review", "specs-tasks-review":
					return microvm.Result{
						ID:     fmt.Sprintf("job-%s-%d", call.stage, call.cycle),
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"artifact looks good"}`}),
					}, nil
				case "propose":
					proposerPrompts = append(proposerPrompts, call.req.Command)
					return microvm.Result{
						ID:     fmt.Sprintf("job-prop-%d", call.cycle),
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("# Proposal cycle %d", call.cycle)}),
					}, nil
				default:
					return microvm.Result{
						ID:     fmt.Sprintf("job-%s-%d", call.stage, call.cycle),
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "# Artifact"}),
					}, nil
				}
			},
		}

		t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
		fg := &fakeForgeProvider{
			activitySteps: []forge.PRActivity{
				// Step 1 (Proposal PR #42): standalone comment accumulates silently.
				{
					PR: forge.PullRequest{Number: 42, State: "open"},
					Comments: []forge.PRComment{
						{ID: 10, Author: "sachin", Body: "Also mention rollback steps", CreatedAt: t0},
					},
				},
				// Step 2 (Proposal PR #42): formal REQUEST_CHANGES with inline diff comment triggers revision.
				{
					PR: forge.PullRequest{Number: 42, State: "open"},
					Comments: []forge.PRComment{
						{ID: 10, Author: "sachin", Body: "Also mention rollback steps", CreatedAt: t0},
					},
					Reviews: []forge.PRReview{
						{
							ID:          20,
							Author:      "sachin",
							State:       forge.ReviewStateRequestChanges,
							Body:        "Please address the inline note.",
							SubmittedAt: t0.Add(time.Minute),
							Comments: []forge.PRReviewComment{
								{ID: 21, Author: "sachin", Path: "openspec/changes/sac-299/proposal.md", Line: 12, Body: "Add edge case for empty repo"},
							},
						},
					},
				},
				// Step 3 (Proposal PR #42): human approves -> Hatchery auto-merges Proposal PR #42!
				{
					PR: forge.PullRequest{Number: 42, State: "open"},
					Comments: []forge.PRComment{
						{ID: 10, Author: "sachin", Body: "Also mention rollback steps", CreatedAt: t0},
					},
					Reviews: []forge.PRReview{
						{ID: 20, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Please address the inline note.", SubmittedAt: t0.Add(time.Minute)},
						{ID: 30, Author: "sachin", State: forge.ReviewStateApproved, SubmittedAt: t0.Add(2 * time.Minute)},
					},
				},
				// Step 4 (Design PR #43): human approves -> Hatchery auto-merges Design PR #43!
				{
					PR: forge.PullRequest{Number: 43, State: "open"},
					Reviews: []forge.PRReview{
						{ID: 40, Author: "sachin", State: forge.ReviewStateApproved, SubmittedAt: t0.Add(3 * time.Minute)},
					},
				},
			},
		}

		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:        "SAC-299",
				Title:          "Plan PR test",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-299",
				BotUsername:    "hatchery-bot",
				WorkspaceJobID: "job-intake-1",
			},
			forgeWaitResults: []any{
				forge.PRWebhookEvent{Repo: "sachin/hatchery-test", PRNumber: 42, Action: "review_submitted"},
			},
		}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			prompts: mustTestPrompts(t),
		}
		state, err := runTestPlanningDAG(ctx, devFlowInput{IssueID: "SAC-299", WaitForHuman: true, MaxPlanCycles: 1}, rt)
		if err != nil {
			t.Fatalf("planning DAG: %v", err)
		}
		if state.ProposalFeedbackCycles != 1 || state.ProposalCycles != 2 || len(proposerPrompts) != 2 {
			t.Fatalf("unexpected proposal feedback state: cycles=%d fb=%d prompts=%d", state.ProposalCycles, state.ProposalFeedbackCycles, len(proposerPrompts))
		}
		if !slices.Equal(fg.mergedPRs, []int{42, 43}) {
			t.Fatalf("expected approved Proposal PR #42 and Design PR #43 to be auto-merged, got: %v", fg.mergedPRs)
		}
		if len(fg.prComments) != 1 || !strings.Contains(fg.prComments[0], "prop002") {
			t.Fatalf("expected reply comment on proposal PR with updated SHA, got: %+v", fg.prComments)
		}
		gotStates := make([]string, 0, len(lin.moves))
		for _, m := range lin.moves {
			gotStates = append(gotStates, m.state)
		}
		wantStates := []string{"Plan Review", "Planning", "Plan Review", "Planning", "Plan Review", "Planning"}
		if !slices.Equal(gotStates, wantStates) {
			t.Fatalf("linear moves = %v, want %v", gotStates, wantStates)
		}
	})

	t.Run("close proposal PR without merging aborts and cancels Linear issue", func(t *testing.T) {
		lin := &fakeLinearClient{}
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "openspec-bootstrap":
					return microvm.Result{ID: "job-boot-1", State: "completed"}, nil
				case "push-proposal":
					return microvm.Result{ID: "job-push-prop-1", State: "completed", Stdout: "HEAD_SHA=prop001\n"}, nil
				case "proposal-review":
					return microvm.Result{ID: "job-pr-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
				default:
					return microvm.Result{ID: "job-p-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "# Proposal"})}, nil
				}
			},
		}
		fg := &fakeForgeProvider{
			activitySteps: []forge.PRActivity{
				{PR: forge.PullRequest{Number: 42, State: "closed", Merged: false}},
			},
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:        "SAC-299",
				Title:          "Proposal PR abort test",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-299",
				WorkspaceJobID: "job-intake-1",
			},
		}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			prompts: mustTestPrompts(t),
		}
		_, err := handleProposeAndReview(ctx, devFlowInput{IssueID: "SAC-299", WaitForHuman: true, MaxPlanCycles: 1}, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "proposal PR #42 closed without merging") {
			t.Fatalf("got err=%v, want proposal PR closed abort", err)
		}
		if !slices.ContainsFunc(lin.moves, func(m recordedLinearMove) bool { return m.state == "Canceled" }) {
			t.Fatalf("expected move to Canceled on closed proposal PR, got: %+v", lin.moves)
		}
	})

	t.Run("error branches for missing config, forge failures, and unchanged artifact reply", func(t *testing.T) {
		ctx := &fakeDurableContext{
			parentState: devFlowState{IssueID: "SAC-299", Title: "Errs", Repo: "sachin/hatchery-test", BaseBranch: "main"},
		}
		if _, err := handleProposeAndReview(ctx, devFlowInput{IssueID: "SAC-299"}, nil, devFlowRuntime{}); err == nil {
			t.Fatal("expected error when sandbox is nil")
		}
		if _, err := handleProposeAndReview(ctx, devFlowInput{IssueID: "SAC-299"}, nil, devFlowRuntime{sandbox: &fakeSandboxRunner{}}); err == nil {
			t.Fatal("expected error when forge is nil")
		}
		if _, err := handleProposeAndReview(ctx, devFlowInput{IssueID: "SAC-299"}, nil, devFlowRuntime{
			sandbox: &fakeSandboxRunner{},
			forge:   func(_, _ string) (forge.Provider, error) { return nil, errors.New("forge init boom") },
		}); err == nil || !strings.Contains(err.Error(), "init forge provider") {
			t.Fatalf("got err=%v, want init forge provider error", err)
		}

		// push-proposal failure
		sbPushFail := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "openspec-bootstrap":
					return microvm.Result{ID: "job-boot-1", State: "completed"}, nil
				case "push-proposal":
					return microvm.Result{}, errors.New("git push rejected")
				case "proposal-review":
					return microvm.Result{ID: "job-pr-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
				default:
					return microvm.Result{ID: "job-p-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "# Proposal"})}, nil
				}
			},
		}
		if _, err := handleProposeAndReview(ctx, devFlowInput{IssueID: "SAC-299", MaxPlanCycles: 1}, nil, devFlowRuntime{
			sandbox: sbPushFail,
			forge:   func(_, _ string) (forge.Provider, error) { return &fakeForgeProvider{}, nil },
			prompts: mustTestPrompts(t),
		}); err == nil || !strings.Contains(err.Error(), "push branch") {
			t.Fatalf("got err=%v, want push branch error", err)
		}

		// CreateDraftPR failure
		sbOK := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "openspec-bootstrap":
					return microvm.Result{ID: "job-boot-1", State: "completed"}, nil
				case "push-proposal":
					return microvm.Result{ID: "job-push-1", State: "completed", Stdout: "HEAD_SHA=abc1\n"}, nil
				case "proposal-review":
					return microvm.Result{ID: "job-pr-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
				default:
					return microvm.Result{ID: "job-p-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "# Proposal"})}, nil
				}
			},
		}
		if _, err := handleProposeAndReview(ctx, devFlowInput{IssueID: "SAC-299", MaxPlanCycles: 1}, nil, devFlowRuntime{
			sandbox: sbOK,
			prompts: mustTestPrompts(t),
			forge: func(_, _ string) (forge.Provider, error) {
				return &fakeForgeProvider{createErr: errors.New("pr boom")}, nil
			},
		}); err == nil || !strings.Contains(err.Error(), "create Proposal PR") {
			t.Fatalf("got err=%v, want create Proposal PR error", err)
		}

		// WaitForForgeEvent error in observeArtifactPRSurface
		errCtx := &fakeDurableContext{waitErr: errors.New("wait boom")}
		st := devFlowState{IssueID: "SAC-299", Repo: "sachin/hatchery-test", ProposalPRNumber: 42}
		_, err := observeArtifactPRSurface(errCtx, devFlowRuntime{}, devFlowInput{}, &fakeForgeProvider{
			activitySteps: []forge.PRActivity{{PR: forge.PullRequest{Number: 42, State: "open"}}},
		}, st, proposalStageConfig(&st), "hatchery-bot")
		if err == nil || !strings.Contains(err.Error(), "wait for PR event") {
			t.Fatalf("got err=%v, want wait for PR event error", err)
		}

		// Unchanged artifact reply formatting
		reply := formatArtifactPRFeedbackReply("Proposal", 1, "pr_comment", reviewVerdict{Verdict: "approve", Summary: "No edits needed"}, "openspec/changes/sac-299/proposal.md", "abc1", false)
		if !strings.Contains(reply, "No changes were needed to `openspec/changes/sac-299/proposal.md`.") {
			t.Fatalf("unexpected unchanged artifact reply: %s", reply)
		}
	})
}

func TestParseAgyOutputAndFullLogFallback(t *testing.T) {
	noisy := "jetski: warning line\n{\"status\":\"SUCCESS\",\"response\":\"hello\"}\n"
	out, err := parseAgyOutput(noisy)
	if err != nil || out.Response != "hello" {
		t.Fatalf("parseAgyOutput noisy = (%+v, %v)", out, err)
	}

	fenced := "```json\n{\"verdict\":\"REVISE\",\"summary\":\"Fix nil check\",\"issues\":[\"nil guard\"]}\n```"
	verdict, err := parseReviewVerdict(fenced)
	if err != nil || verdict.Verdict != "revise" || verdict.Feedback != "nil guard" {
		t.Fatalf("parseReviewVerdict fenced = (%+v, %v)", verdict, err)
	}

	prosePrefixed := "I'm going to inspect the repository state.\n{\"verdict\":\"approve\",\"summary\":\"Looks good\"}\n"
	verdict, err = parseReviewVerdict(prosePrefixed)
	if err != nil || verdict.Verdict != "approve" || verdict.Summary != "Looks good" {
		t.Fatalf("parseReviewVerdict prosePrefixed = (%+v, %v)", verdict, err)
	}

	structuredVerdict, err := parseAgyReviewVerdict(agyJSONOutput{
		Status:           "SUCCESS",
		Response:         "I'm going to inspect the repo.",
		StructuredOutput: []byte(`{"verdict":"approve","summary":"Structured OK"}`),
	})
	if err != nil || structuredVerdict.Verdict != "approve" || structuredVerdict.Summary != "Structured OK" {
		t.Fatalf("parseAgyReviewVerdict structured = (%+v, %v)", structuredVerdict, err)
	}

	sb := &fakeSandboxRunner{
		logs: map[string]string{
			"job-1/stdout.log": `{"status":"SUCCESS","response":"full log content"}`,
		},
	}
	stdout, _ := readFullStepLogs(context.Background(), sb, microvm.Result{
		ID:          "job-1",
		Stdout:      "truncated...",
		StdoutBytes: 5000,
	})
	if !strings.Contains(stdout, "full log content") {
		t.Fatalf("expected full stdout log fetch, got %q", stdout)
	}
}

func TestDevFlowCIAndFixEscalationAndRecovery(t *testing.T) {
	lin := &fakeLinearClient{}
	fg := &fakeForgeProvider{
		ciResponses: []forge.CIStatus{
			{State: forge.CIStatePending, Summary: "checks in progress"},
			{State: forge.CIStateFailure, Summary: "unit tests failed"},
			{State: forge.CIStateFailure, Summary: "lint failed"},
			{State: forge.CIStateSuccess, Summary: "all checks passed"},
		},
		failingLogs: "FAIL TestDivide: panic divide by zero",
	}
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "fix-ci":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Fixed CI failure"}),
				}, nil
			case "push-ci-fix":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: fmt.Sprintf("HEAD_SHA=fixsha%d\n", call.cycle),
				}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := devFlowRuntime{
		sandbox: sb,
		linear:  lin,
		forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		prompts: mustTestPrompts(t),
	}
	in := devFlowInput{
		IssueID:      "SAC-300",
		MaxCICycles:  2,
		WaitForHuman: true,
	}
	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID:        "SAC-300",
			Title:          "CI fix test",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-300",
			WorkspaceJobID: "job-push-pr-1",
			HeadSHA:        "initsha",
			PRNumber:       7,
			PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/7",
		},
		waitResults: []humanGateResponse{
			{IssueID: "SAC-300", Gate: "ci-escalation", Action: "resume", Feedback: "Guard zero divisor"},
		},
	}

	state, err := handleCIAndFix(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleCIAndFix: %v", err)
	}
	if !state.CIPassed || state.CICycles != 3 || state.HeadSHA != "fixsha2" {
		t.Fatalf("unexpected CI state: %+v", state)
	}
	if !slices.Contains(state.Trace, "linear:Needs Human") {
		t.Fatalf("expected Needs Human escalation in trace: %v", state.Trace)
	}
	if len(ctx.waitExprs) != 1 || ctx.waitExprs[0] != "input.issue_id == 'SAC-300' && input.gate == 'ci-escalation'" {
		t.Fatalf("unexpected waitExprs: %v", ctx.waitExprs)
	}
}

func TestDevFlowPRReviewSurfaceAllInputTypes(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	lin := &fakeLinearClient{}
	fg := &fakeForgeProvider{
		markReadyResp: forge.PullRequest{
			Number:  12,
			Title:   "SAC-300: Demo",
			HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/12",
			HeadSHA: "sha-initial",
			State:   "open",
		},
		activitySteps: []forge.PRActivity{
			// Poll 1: standalone PR comment + single inline comment (no REQUEST_CHANGES or @bot mention) -> accumulates silently and waits!
			{
				PR: forge.PullRequest{Number: 12, State: "open", HeadSHA: "sha-initial"},
				Reviews: []forge.PRReview{
					{ID: 1, Author: "sachin", State: forge.ReviewStatePending, Body: "draft", SubmittedAt: t0},
					{
						ID: 2, Author: "sachin", State: forge.ReviewStateComment, SubmittedAt: t0.Add(time.Minute),
						Comments: []forge.PRReviewComment{
							{ID: 201, ReviewID: 2, Author: "sachin", Path: "calc.go", Line: 9, Body: "Add doc comment"},
						},
					},
				},
				Comments: []forge.PRComment{
					{ID: 10, Author: "hatchery-bot", Body: "bot note", CreatedAt: t0},
					{ID: 11, Author: "sachin", Body: "Please also export helper", CreatedAt: t0.Add(2 * time.Minute)},
				},
			},
			// Poll 2: formal REQUEST_CHANGES arrives -> batches the accumulated inline comment + standalone comment + change request in round 1!
			{
				PR: forge.PullRequest{Number: 12, State: "open", HeadSHA: "sha-initial"},
				Reviews: []forge.PRReview{
					{
						ID: 2, Author: "sachin", State: forge.ReviewStateComment, SubmittedAt: t0.Add(time.Minute),
						Comments: []forge.PRReviewComment{
							{ID: 201, ReviewID: 2, Author: "sachin", Path: "calc.go", Line: 9, Body: "Add doc comment"},
						},
					},
					{ID: 3, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Handle negative input", SubmittedAt: t0.Add(3 * time.Minute)},
				},
				Comments: []forge.PRComment{
					{ID: 11, Author: "sachin", Body: "Please also export helper", CreatedAt: t0.Add(2 * time.Minute)},
				},
			},
			// Poll 3: direct @hatchery-bot mention in a standalone PR comment -> triggers round 2 immediately!
			{
				PR: forge.PullRequest{Number: 12, State: "open", HeadSHA: "sha-fb-1"},
				Reviews: []forge.PRReview{
					{ID: 2, Author: "sachin", State: forge.ReviewStateComment, SubmittedAt: t0.Add(time.Minute)},
					{ID: 3, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Handle negative input", SubmittedAt: t0.Add(3 * time.Minute)},
				},
				Comments: []forge.PRComment{
					{ID: 11, Author: "sachin", Body: "Please also export helper", CreatedAt: t0.Add(2 * time.Minute)},
					{ID: 12, Author: "sachin", Body: "@hatchery-bot please also add a benchmark", CreatedAt: t0.Add(4 * time.Minute)},
				},
			},
			// Poll 4: formal APPROVED review -> proceed to conclude.
			{
				PR: forge.PullRequest{Number: 12, State: "open", HeadSHA: "sha-fb-2"},
				Reviews: []forge.PRReview{
					{ID: 2, Author: "sachin", State: forge.ReviewStateComment, SubmittedAt: t0.Add(time.Minute)},
					{ID: 3, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Handle negative input", SubmittedAt: t0.Add(3 * time.Minute)},
					{ID: 4, Author: "sachin", State: forge.ReviewStateApproved, Body: "Looks great!", SubmittedAt: t0.Add(5 * time.Minute)},
				},
			},
		},
	}

	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "pr-feedback":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("Addressed feedback round %d", call.cycle)}),
				}, nil
			case "code-review":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"clean"}`}),
				}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"demo refreshed"}`}),
				}, nil
			case "demo-bundle":
				return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
			case "push-pr-feedback":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: fmt.Sprintf("HEAD_SHA=sha-fb-%d\n", call.cycle),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := devFlowRuntime{
		sandbox: sb,
		linear:  lin,
		forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		prompts: mustTestPrompts(t),
	}
	in := devFlowInput{
		IssueID:       "SAC-300",
		BotUsername:   "hatchery-bot",
		MaxImplCycles: 2,
		MaxCICycles:   2,
		WaitForHuman:  true,
	}
	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID:        "SAC-300",
			Title:          "PR surface test",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-300",
			WorkspaceJobID: "job-ci-1",
			HeadSHA:        "sha-initial",
			PRNumber:       12,
			PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/12",
		},
	}

	state, err := handlePRReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handlePRReview: %v", err)
	}
	if !state.PRApproved || state.PRFeedbackCycles != 2 || state.HeadSHA != "sha-fb-2" {
		t.Fatalf("unexpected PR review state: %+v", state)
	}
	if fg.markReadyCalls != 1 {
		t.Fatalf("markReadyCalls = %d, want 1", fg.markReadyCalls)
	}
	if len(ctx.forgeWaitEvents) != 1 || ctx.forgeWaitEvents[0] != forge.PREventKey {
		t.Fatalf("expected 1 forge:pr:event wait, got %v", ctx.forgeWaitEvents)
	}
	if len(fg.prComments) != 2 {
		t.Fatalf("expected 2 bot reply comments on PR, got %v", fg.prComments)
	}
	if fg.ciCall != 2 {
		t.Fatalf("expected CI re-observed after both feedback pushes, got %d", fg.ciCall)
	}
	if !slices.Equal(fg.mergedPRs, []int{12}) {
		t.Fatalf("expected approved Code PR #12 to be auto-merged, got %v", fg.mergedPRs)
	}
}

func TestDevFlowPRReviewMergedAndClosed(t *testing.T) {
	// Direct merge on Git host proceeds as approved.
	fgMerged := &fakeForgeProvider{
		activitySteps: []forge.PRActivity{
			{PR: forge.PullRequest{Number: 5, State: "closed", Merged: true}},
		},
	}
	rtMerged := devFlowRuntime{
		sandbox: &fakeSandboxRunner{},
		linear:  &fakeLinearClient{},
		forge:   func(_, _ string) (forge.Provider, error) { return fgMerged, nil },
	}
	ctx := &fakeDurableContext{parentState: devFlowState{IssueID: "SAC-300", Repo: "sachin/hatchery-test", PRNumber: 5, Branch: "hatchery/sac-300"}}
	state, err := handlePRReview(ctx, devFlowInput{IssueID: "SAC-300", WaitForHuman: true}, nil, rtMerged)
	if err != nil || !state.PRApproved {
		t.Fatalf("merged PR = (%+v, %v), want approved", state, err)
	}

	// Closed without merge aborts and moves Linear issue to Canceled.
	linClosed := &fakeLinearClient{}
	fgClosed := &fakeForgeProvider{
		activitySteps: []forge.PRActivity{
			{PR: forge.PullRequest{Number: 6, State: "closed", Merged: false}},
		},
	}
	rtClosed := devFlowRuntime{
		sandbox: &fakeSandboxRunner{},
		linear:  linClosed,
		forge:   func(_, _ string) (forge.Provider, error) { return fgClosed, nil },
	}
	ctxClosed := &fakeDurableContext{parentState: devFlowState{IssueID: "SAC-300", Repo: "sachin/hatchery-test", PRNumber: 6, Branch: "hatchery/sac-300"}}
	if _, err := handlePRReview(ctxClosed, devFlowInput{IssueID: "SAC-300", WaitForHuman: true}, nil, rtClosed); err == nil || !strings.Contains(err.Error(), "closed without merging") {
		t.Fatalf("expected closed PR abort error, got %v", err)
	}
	if !slices.ContainsFunc(linClosed.moves, func(m recordedLinearMove) bool { return m.state == "Canceled" }) {
		t.Fatalf("expected Linear move to Canceled, got %+v", linClosed.moves)
	}
}

func TestDevFlowConcludeWiredAndErrors(t *testing.T) {
	lin := &fakeLinearClient{}
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("handleConclude must not invoke sandboxRunner.RunStep, got stage %q", call.stage)
			return microvm.Result{}, nil
		},
	}

	rt := devFlowRuntime{sandbox: sb, linear: lin}
	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID:           "SAC-300",
			Title:             "Conclude test",
			Repo:              "sachin/hatchery-test",
			BaseBranch:        "main",
			Branch:            "hatchery/sac-300",
			ChangeID:          "sac-300",
			ArchivedChangeDir: "openspec/changes/archive/2026-12-08-sac-300",
			HeadSHA:           "arch0001",
			WorkspaceJobID:    "job-pr-1",
			ProposalPRURL:     "https://forgejo.local/sachin/hatchery-test/pulls/10",
			DesignPRURL:       "https://forgejo.local/sachin/hatchery-test/pulls/11",
			PRURL:             "https://forgejo.local/sachin/hatchery-test/pulls/12",
			ProposalCycles:    1,
			DesignCycles:      2,
			SpecTasksCycles:   1,
			ImplCycles:        3,
			CICycles:          1,
			PRFeedbackCycles:  2,
		},
	}

	state, err := handleConclude(ctx, devFlowInput{IssueID: "SAC-300"}, nil, rt)
	if err != nil {
		t.Fatalf("handleConclude: %v", err)
	}
	if len(sb.calls) != 0 {
		t.Fatalf("expected zero sandbox calls in handleConclude, got %d", len(sb.calls))
	}
	if state.FinalState != "Done" || state.CompoundLog != "Deferred to daily compound-flow" {
		t.Fatalf("unexpected conclude state: %+v", state)
	}
	if !slices.Equal(state.Trace, []string{"linear:Concluding", "conclude", "linear:Done"}) {
		t.Fatalf("unexpected conclude trace: %v", state.Trace)
	}
	for _, want := range []string{
		"## Completion Report",
		"`SAC-300` — Conclude test",
		"`sachin/hatchery-test` (`main`, HEAD `arch0001`)",
		"`[Proposal]`: https://forgejo.local/sachin/hatchery-test/pulls/10",
		"`[Design]`: https://forgejo.local/sachin/hatchery-test/pulls/11",
		"Code PR: https://forgejo.local/sachin/hatchery-test/pulls/12",
		"`sac-300` archived at `openspec/changes/archive/2026-12-08-sac-300`",
		"`proposal_cycles=1`, `design_cycles=2`, `spec_tasks_cycles=1`, `impl_cycles=3`, `ci_cycles=1`, `pr_feedback_cycles=2`",
	} {
		if !strings.Contains(state.Report, want) {
			t.Fatalf("completion report missing %q:\n%s", want, state.Report)
		}
	}
	gotStates := make([]string, 0, len(lin.moves))
	for _, m := range lin.moves {
		gotStates = append(gotStates, m.state)
	}
	if !slices.Equal(gotStates, []string{"Concluding", "Done"}) {
		t.Fatalf("linear moves = %v, want [Concluding Done]", gotStates)
	}
	if lin.moves[1].comment.CreateAsUser != "Hatchery Concluder" || lin.moves[1].comment.Body != state.Report {
		t.Fatalf("unexpected Done Linear move comment: %+v", lin.moves[1].comment)
	}

	// Verify pure-Go conclude also works with nil sandbox and minimal state fields.
	minCtx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID: "SAC-301",
			Repo:    "sachin/hatchery-test",
			Trace:   []string{"linear:Concluding"},
		},
	}
	minState, err := handleConclude(minCtx, devFlowInput{}, nil, devFlowRuntime{})
	if err != nil {
		t.Fatalf("handleConclude minimal: %v", err)
	}
	if !strings.Contains(minState.Report, "- **Delivered:** `SAC-301`\n") ||
		!strings.Contains(minState.Report, "- **Repository:** `sachin/hatchery-test` (`main`)\n") ||
		!strings.Contains(minState.Report, "- **OpenSpec Change:** `sac-301`\n") ||
		strings.Contains(minState.Report, "Pull Requests") {
		t.Fatalf("unexpected minimal completion report:\n%s", minState.Report)
	}
	emptyIDReport := formatDevFlowCompletionReport(devFlowState{Repo: "sachin/hatchery-test"})
	if strings.Contains(emptyIDReport, "OpenSpec") {
		t.Fatalf("expected no OpenSpec line when IssueID/ChangeID/ArchivedChangeDir empty:\n%s", emptyIDReport)
	}

	// Verify Linear error propagation on Concluding and Done transitions.
	linErr := errors.New("linear API unavailable")
	if _, err := handleConclude(
		&fakeDurableContext{parentState: devFlowState{IssueID: "SAC-302"}},
		devFlowInput{},
		nil,
		devFlowRuntime{linear: &fakeLinearClient{moveErr: linErr}},
	); !errors.Is(err, linErr) {
		t.Fatalf("handleConclude Concluding move err = %v, want %v", err, linErr)
	}
	if _, err := handleConclude(
		&fakeDurableContext{parentState: devFlowState{IssueID: "SAC-302", Trace: []string{"linear:Concluding"}}},
		devFlowInput{},
		nil,
		devFlowRuntime{linear: &fakeLinearClient{moveErr: linErr}},
	); !errors.Is(err, linErr) {
		t.Fatalf("handleConclude Done move err = %v, want %v", err, linErr)
	}

	baseURL, err := forgeBaseURLFromRemote("https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test.git")
	if err != nil || baseURL != "https://homedesktop.tailde98db.ts.net:8460" {
		t.Fatalf("forgeBaseURLFromRemote = (%q, %v)", baseURL, err)
	}

	wantErr := errors.New("event wait failed")
	errCtx := &fakeDurableContext{waitErr: wantErr, parentErr: wantErr}
	var trace []string
	if _, err := waitHumanGate(errCtx, devFlowInput{WaitForHuman: true}, "ENG-9", "plan", &trace); !errors.Is(err, wantErr) {
		t.Fatalf("waitHumanGate err = %v, want %v", err, wantErr)
	}
	if _, err := handleOpenWIPPR(errCtx, devFlowInput{}, &hatchet.Task{}, devFlowRuntime{sandbox: &fakeSandboxRunner{}, forge: func(_, _ string) (forge.Provider, error) { return &fakeForgeProvider{}, nil }}); !errors.Is(err, wantErr) {
		t.Fatalf("handleOpenWIPPR parent err = %v, want %v", err, wantErr)
	}
	if _, err := handleConclude(errCtx, devFlowInput{}, &hatchet.Task{}, devFlowRuntime{}); !errors.Is(err, wantErr) {
		t.Fatalf("handleConclude parent err = %v, want %v", err, wantErr)
	}
}

func TestDevFlowArchiveChangePostPRApproval(t *testing.T) {
	lin := &fakeLinearClient{}
	fg := &fakeForgeProvider{}
	var archivePrompts []string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "demo-bundle":
				return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
			case "archive-checkout":
				if !strings.Contains(call.req.Command, "git checkout -B 'main' 'origin/main'") {
					t.Fatalf("unexpected archive-checkout command: %s", call.req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=merged01\n"}, nil
			case "openspec-archive":
				archivePrompts = append(archivePrompts, call.req.Command)
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Synced specs and archived sac-300"}),
				}, nil
			case "archive-push":
				if !strings.Contains(call.req.Command, "openspec/changes/sac-300") {
					t.Fatalf("unexpected archive-push command: %s", call.req.Command)
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: "ARCHIVE_PUSHED=true\nHEAD_SHA=arch0001\nARCHIVED_DIR=openspec/changes/archive/2026-12-07-sac-300\n",
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := devFlowRuntime{
		sandbox: sb,
		linear:  lin,
		forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		prompts: mustTestPrompts(t),
	}
	in := devFlowInput{IssueID: "SAC-300", WaitForHuman: false}
	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID:        "SAC-300",
			Title:          "Post-PR archive test",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-300",
			WorkspaceJobID: "job-ci-1",
			PRNumber:       12,
			PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/12",
		},
	}

	state, err := handlePRReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handlePRReview(wait_for_human=false): %v", err)
	}
	if !state.PRApproved || !slices.Equal(fg.mergedPRs, []int{12}) {
		t.Fatalf("expected auto-approved PR #12 to be merged before archive-change, got state=%+v merged=%v", state, fg.mergedPRs)
	}

	ctx.parentState = state
	state, err = handleArchiveChange(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleArchiveChange: %v", err)
	}
	if state.ArchivedChangeDir != "openspec/changes/archive/2026-12-07-sac-300" || !slices.Contains(state.Trace, "openspec:archive") {
		t.Fatalf("unexpected archive-change state: %+v", state)
	}
	if len(archivePrompts) != 1 {
		t.Fatalf("expected 1 openspec-archive invocation, got %d", len(archivePrompts))
	}

	ctx.parentState = state
	callsBeforeConclude := len(sb.calls)
	state, err = handleConclude(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleConclude after handleArchiveChange: %v", err)
	}
	if len(sb.calls) != callsBeforeConclude {
		t.Fatalf("expected zero sandbox calls during handleConclude, got %d new calls", len(sb.calls)-callsBeforeConclude)
	}
	if state.HeadSHA != "arch0001" || state.CompoundLog != "Deferred to daily compound-flow" || !strings.Contains(state.Report, "openspec/changes/archive/2026-12-07-sac-300") {
		t.Fatalf("unexpected state after archive+conclude: %+v", state)
	}
	gotStates := make([]string, 0, len(lin.moves))
	for _, m := range lin.moves {
		gotStates = append(gotStates, m.state)
	}
	if !slices.Equal(gotStates, []string{"PR Review", "Concluding", "Done"}) {
		t.Fatalf("linear moves = %v, want [PR Review Concluding Done]", gotStates)
	}

	if _, err := handleArchiveChange(ctx, in, nil, devFlowRuntime{}); err == nil {
		t.Fatal("expected error when sandbox runner is nil")
	}
}

func TestDevFlowHybridMacOSAndLocalCI(t *testing.T) {
	lin := &fakeLinearClient{}
	fg := &fakeForgeProvider{}
	var linuxStages []string
	var macStages []string
	verifyAttempts := 0

	linuxSB := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			linuxStages = append(linuxStages, call.stage)
			id := fmt.Sprintf("linux-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "intake", "openspec-bootstrap", "design-sync-base", "specs-sync-base", "openspec-validate":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base001\n"}, nil
			case "propose", "design", "specs-tasks":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "iOS OpenSpec artifact"})}, nil
			case "proposal-review", "design-review", "specs-tasks-review":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"ok"}`)})}, nil
			case "plan-demo":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "iOS demo plan"})}, nil
			case "demo-plan-validate":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "push-proposal", "push-design":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=plan001\n"}, nil
			case "open-wip-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=open001\n"}, nil
			case "archive-checkout":
				if call.req.ResumeFrom != "linux-open-wip-pr-1" {
					t.Fatalf("archive-checkout ResumeFrom = %q, want linux-open-wip-pr-1", call.req.ResumeFrom)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=main001\n"}, nil
			case "openspec-archive":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "archived ios-1 on main"})}, nil
			case "archive-push":
				return microvm.Result{ID: id, State: "completed", Stdout: "ARCHIVE_PUSHED=true\nHEAD_SHA=arch001\nARCHIVED_DIR=openspec/changes/archive/2026-12-07-ios-1\n"}, nil
			default:
				t.Fatalf("unexpected linux stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	macSB := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			macStages = append(macStages, call.stage)
			id := fmt.Sprintf("mac-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "macos-checkout":
				if !strings.Contains(call.req.Command, "https://forgejo.local/sachin/ios-app.git") || !strings.Contains(call.req.Command, "xcodegen") {
					t.Fatalf("unexpected macos-checkout command: %s", call.req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=open001\n"}, nil
			case "implement":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "implemented swift code"})}, nil
			case "code-review":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"swift ok"}`)})}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"ios demo ok"}`)})}, nil
			case "demo-bundle":
				return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
			case "push-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=impl001\n"}, nil
			case "verify-ci":
				verifyAttempts++
				if verifyAttempts == 1 {
					return microvm.Result{ID: id, State: "failed", Stderr: "XCTAssertEqual failed"}, errors.New("exit status 1")
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "All tests passed"}, nil
			case "fix-ci":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "fixed swift test"})}, nil
			case "push-ci-fix":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=fix001\n"}, nil
			default:
				t.Fatalf("unexpected mac stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := devFlowRuntime{
		sandbox:      linuxSB,
		macosSandbox: macSB,
		linear:       lin,
		forge:        func(_, _ string) (forge.Provider, error) { return fg, nil },
		prompts:      mustTestPrompts(t),
	}
	in := devFlowInput{
		IssueID:       "IOS-1",
		Title:         "Add Swift feature",
		GitProvider:   "forgejo",
		GitRemote:     "https://forgejo.local/sachin/ios-app.git",
		VMGitRemote:   "http://10.200.0.1:8098/sachin/ios-app.git",
		Repo:          "sachin/ios-app",
		BaseBranch:    "main",
		CodeRunner:    "macos",
		CIMode:        "local",
		SetupCommand:  "xcodegen",
		VerifyCommand: "swift test",
		WaitForHuman:  false,
	}

	ctx := &fakeDurableContext{}
	state, err := handleIntake(ctx, in, rt)
	if err != nil {
		t.Fatalf("intake: %v", err)
	}
	ctx.parentState = state
	state, err = runTestPlanningDAG(ctx, in, rt)
	if err != nil {
		t.Fatalf("planning DAG: %v", err)
	}
	ctx.parentState = state
	state, err = handlePlanDemo(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("plan-demo: %v", err)
	}
	ctx.parentState = state
	state, err = handleOpenWIPPR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("open-wip-pr: %v", err)
	}
	ctx.parentState = state
	state, err = handleApplyChange(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("apply-change: %v", err)
	}
	ctx.parentState = state
	state, err = handleCIAndFix(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("ci-and-fix: %v", err)
	}
	ctx.parentState = state
	state, err = handleCodeReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("code-review: %v", err)
	}
	ctx.parentState = state
	state, err = handlePRReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("pr-review: %v", err)
	}
	ctx.parentState = state
	state, err = handleArchiveChange(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("archive-change: %v", err)
	}
	ctx.parentState = state
	state, err = handleConclude(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("conclude: %v", err)
	}

	wantLinux := []string{
		"intake",
		"openspec-bootstrap", "propose", "proposal-review", "push-proposal",
		"design-sync-base", "design", "design-review", "push-design",
		"specs-sync-base", "specs-tasks", "openspec-validate", "specs-tasks-review",
		"plan-demo", "demo-plan-validate",
		"open-wip-pr",
		"archive-checkout", "openspec-archive", "archive-push",
	}
	wantMac := []string{
		"macos-checkout",
		"implement", "push-pr",
		"verify-ci", "fix-ci", "push-ci-fix", "verify-ci",
		"code-review", "demo-run", "demo-verify",
		"demo-bundle",
	}
	if !slices.Equal(linuxStages, wantLinux) {
		t.Fatalf("linux stages = %v, want %v", linuxStages, wantLinux)
	}
	if !slices.Equal(macStages, wantMac) {
		t.Fatalf("mac stages = %v, want %v", macStages, wantMac)
	}
	if !state.CIPassed || state.FinalState != "Done" || state.ArchivedChangeDir != "openspec/changes/archive/2026-12-07-ios-1" {
		t.Fatalf("unexpected final hybrid state: %+v", state)
	}
}

func TestMultiAgentCodeReviewPRPostingAndFallbacks(t *testing.T) {
	verdict, err := parseReviewVerdict(`{
		"verdict": "revise",
		"summary": "Found 2 issues across OpenSpec and SAST passes",
		"findings": [
			{"category": "security", "severity": "high", "path": "handler.go", "line": 27, "title": "Unbounded body", "message": "Wrap r.Body with http.MaxBytesReader"},
			{"category": "openspec", "severity": "medium", "path": "openspec/changes/sac-1/tasks.md", "message": "Task 2.1 checkbox still unchecked"}
		]
	}`)
	if err != nil {
		t.Fatalf("parseReviewVerdict: %v", err)
	}
	if verdict.Verdict != "revise" || len(verdict.Findings) != 2 || !strings.Contains(verdict.Feedback, "handler.go:27") {
		t.Fatalf("unexpected parsed verdict: %+v", verdict)
	}

	// Fallback 1: inline comment rejected (422) -> retries body-only SubmitPRReview.
	fgInlineFail := &fakeForgeProvider{
		submitReviewErrs: []error{errors.New("422 line outside diff hunk")},
	}
	st := devFlowState{Repo: "sachin/hatchery-test", PRNumber: 9, HeadSHA: "abcdef123456"}
	if err := postAutomatedCodeReviewToPR(context.Background(), fgInlineFail, st, 1, verdict); err != nil {
		t.Fatalf("postAutomatedCodeReviewToPR inline fallback: %v", err)
	}
	if len(fgInlineFail.submittedReviews) != 2 || len(fgInlineFail.submittedReviews[0].Comments) != 1 || len(fgInlineFail.submittedReviews[1].Comments) != 0 {
		t.Fatalf("expected retry without inline comments, got: %+v", fgInlineFail.submittedReviews)
	}

	// Fallback 2: SubmitPRReview fails completely -> falls back to CreatePRComment.
	fgReviewFail := &fakeForgeProvider{
		submitReviewErrs: []error{errors.New("reviews endpoint unavailable"), errors.New("reviews endpoint unavailable")},
	}
	if err := postAutomatedCodeReviewToPR(context.Background(), fgReviewFail, st, 1, verdict); err != nil {
		t.Fatalf("postAutomatedCodeReviewToPR comment fallback: %v", err)
	}
	if len(fgReviewFail.prComments) != 1 || !strings.Contains(fgReviewFail.prComments[0], "REVISIONS NEEDED") {
		t.Fatalf("expected fallback PR comment, got: %+v", fgReviewFail.prComments)
	}

	bootCmd := buildBootstrapOpenSpecCommand("main", "hatchery/sac-1-proposal", "sac-1")
	if !strings.Contains(bootCmd, "openspec init --tools none") || !strings.Contains(bootCmd, "schema: spec-driven") {
		t.Fatalf("unexpected bootstrap cmd:\n%s", bootCmd)
	}
	valCmd := buildValidateOpenSpecCommand("sac-1", "openspec/changes/sac-1")
	if !strings.Contains(valCmd, "openspec validate 'sac-1' --strict") {
		t.Fatalf("unexpected validate cmd:\n%s", valCmd)
	}
	if got := parseArchivedDir("HEAD_SHA=abc\nARCHIVED_DIR=openspec/changes/archive/2026-12-07-sac-1\n"); got != "openspec/changes/archive/2026-12-07-sac-1" {
		t.Fatalf("parseArchivedDir = %q", got)
	}
}

func TestDevFlow_ProjectRootfsImagePropagationAndRefresh(t *testing.T) {
	const (
		imgV1 = "sachin-hatchery-1111111111111111.ext4"
		imgV2 = "sachin-hatchery-2222222222222222.ext4"
		imgV3 = "sachin-hatchery-3333333333333333.ext4"
	)

	t.Run("explicit project dockerfile, propagation across all stages, and refresh on revision", func(t *testing.T) {
		lin := &fakeLinearClient{
			issue: linear.Issue{Identifier: "SAC-395", Title: "Wire project rootfs"},
		}
		fg := &fakeForgeProvider{}
		verifyAttempts := 0
		sb := &fakeSandboxRunner{
			ensureFn: func(workspaceJobID, repo, dockerfile string) (string, error) {
				if repo != "sachin/hatchery" || dockerfile != "deploy/ci.Dockerfile" {
					t.Errorf("EnsureImage(%q, %q, %q) unexpected args", workspaceJobID, repo, dockerfile)
				}
				switch {
				case strings.HasPrefix(workspaceJobID, "fc-intake"):
					return imgV1, nil
				case strings.HasPrefix(workspaceJobID, "fc-push-pr"):
					return imgV2, nil
				case strings.HasPrefix(workspaceJobID, "fc-push-ci-fix"):
					return imgV3, nil
				default:
					return imgV3, nil
				}
			},
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("fc-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "intake":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base001\n"}, nil
				case "propose", "design", "specs-tasks", "plan-demo", "implement", "fix-ci", "openspec-archive":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
				case "proposal-review", "design-review", "specs-tasks-review", "code-review", "demo-verify":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"ok"}`)})}, nil
				case "push-proposal", "push-design", "open-wip-pr", "push-pr", "push-ci-fix":
					return microvm.Result{ID: id, State: "completed", Stdout: fmt.Sprintf("HEAD_SHA=%s\n", id)}, nil
				case "verify-ci":
					verifyAttempts++
					if verifyAttempts == 1 {
						return microvm.Result{ID: id, State: "failed", Stderr: "lint error"}, errors.New("exit status 1")
					}
					return microvm.Result{ID: id, State: "completed", Stdout: "ok"}, nil
				case "demo-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
				case "archive-push":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=arch001\nARCHIVED_DIR=openspec/changes/archive/2026-12-10-sac-395\n"}, nil
				default:
					return microvm.Result{ID: id, State: "completed"}, nil
				}
			},
		}

		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			prompts: mustTestPrompts(t),
			projects: map[string]linear.ProjectConfig{
				"hatchery": {
					Repo:       "sachin/hatchery",
					Dockerfile: "deploy/ci.Dockerfile",
				},
			},
		}
		// Leave in.Dockerfile empty to also verify rt.projects fallback by Repo.
		in := devFlowInput{
			IssueID:       "SAC-395",
			Title:         "Wire project rootfs",
			GitProvider:   "forgejo",
			GitRemote:     "https://forgejo.local/sachin/hatchery.git",
			VMGitRemote:   "http://10.200.0.1:8098/sachin/hatchery.git",
			Repo:          "sachin/hatchery",
			BaseBranch:    "main",
			CIMode:        "local",
			VerifyCommand: "make check",
			WaitForHuman:  false,
		}

		ctx := &fakeDurableContext{}
		state, err := handleIntake(ctx, in, rt)
		if err != nil {
			t.Fatalf("intake: %v", err)
		}
		if state.Dockerfile != "deploy/ci.Dockerfile" || state.RootfsImage != imgV1 {
			t.Fatalf("post-intake Dockerfile=%q RootfsImage=%q, want deploy/ci.Dockerfile and %s", state.Dockerfile, state.RootfsImage, imgV1)
		}
		ctx.parentState = state
		state, err = runTestPlanningDAG(ctx, in, rt)
		if err != nil {
			t.Fatalf("planning DAG: %v", err)
		}
		ctx.parentState = state
		state, err = handlePlanDemo(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("plan-demo: %v", err)
		}
		ctx.parentState = state
		state, err = handleOpenWIPPR(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("open-wip-pr: %v", err)
		}
		ctx.parentState = state
		state, err = handleApplyChange(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("apply-change: %v", err)
		}
		if state.RootfsImage != imgV2 {
			t.Fatalf("post-impl RootfsImage = %q, want refreshed %s", state.RootfsImage, imgV2)
		}
		ctx.parentState = state
		state, err = handleCIAndFix(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("ci-and-fix: %v", err)
		}
		if state.RootfsImage != imgV3 {
			t.Fatalf("post-ci RootfsImage = %q, want refreshed %s", state.RootfsImage, imgV3)
		}
		ctx.parentState = state
		state, err = handleCodeReview(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("code-review: %v", err)
		}
		ctx.parentState = state
		state, err = handlePRReview(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("pr-review: %v", err)
		}
		ctx.parentState = state
		state, err = handleArchiveChange(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("archive-change: %v", err)
		}
		ctx.parentState = state
		state, err = handleConclude(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("conclude: %v", err)
		}

		// Verify EnsureImage was called at intake + after apply-change push + after ci fix push.
		if len(sb.ensureCalls) != 3 {
			t.Fatalf("ensureCalls = %+v, want 3 calls", sb.ensureCalls)
		}

		// Verify every Firecracker call got the expected image version.
		seenVerifyCI := 0
		for _, call := range sb.calls {
			switch call.stage {
			case "intake":
				if call.req.Image != "" {
					t.Errorf("intake clone should use default rootfs, got Image=%q", call.req.Image)
				}
			case "openspec-bootstrap", "propose", "proposal-review", "push-proposal",
				"design-sync-base", "design", "design-review", "push-design",
				"specs-sync-base", "specs-tasks", "openspec-validate", "specs-tasks-review",
				"plan-demo", "demo-plan-validate", "open-wip-pr", "implement", "push-pr":
				if call.req.Image != imgV1 {
					t.Errorf("stage %s cycle %d Image=%q, want %s", call.stage, call.cycle, call.req.Image, imgV1)
				}
			case "fix-ci", "push-ci-fix":
				if call.req.Image != imgV2 {
					t.Errorf("stage %s cycle %d Image=%q, want %s", call.stage, call.cycle, call.req.Image, imgV2)
				}
			case "code-review", "demo-verify":
				if call.req.Image != imgV3 {
					t.Errorf("stage %s cycle %d Image=%q, want %s", call.stage, call.cycle, call.req.Image, imgV3)
				}
			case "verify-ci":
				seenVerifyCI++
				want := imgV2
				if seenVerifyCI == 2 {
					want = imgV3
				}
				if call.req.Image != want {
					t.Errorf("verify-ci #%d Image=%q, want %s", seenVerifyCI, call.req.Image, want)
				}
			case "demo-run":
				if call.req.Image != imgV3 {
					t.Errorf("demo-run cycle %d Image=%q, want %s", call.cycle, call.req.Image, imgV3)
				}
			case "demo-bundle", "archive-checkout", "openspec-archive", "archive-push":
				if call.req.Image != imgV3 {
					t.Errorf("stage %s Image=%q, want %s", call.stage, call.req.Image, imgV3)
				}
			}
		}
		if state.FinalState != "Done" {
			t.Fatalf("FinalState = %q, want Done", state.FinalState)
		}
	})

	t.Run("convention .hatchery/Dockerfile auto-detection and default rootfs fallback", func(t *testing.T) {
		autoSB := &fakeSandboxRunner{
			ensureFn: func(_, _, dockerfile string) (string, error) {
				if dockerfile != "" {
					t.Errorf("expected empty explicit dockerfile for convention auto-detect, got %q", dockerfile)
				}
				return "sachin-app-aaaaaaaaaaaaaaaa.ext4", nil
			},
		}
		in := devFlowInput{
			IssueID:     "SAC-395A",
			GitRemote:   "https://forgejo.local/sachin/app.git",
			VMGitRemote: "http://10.200.0.1:8098/sachin/app.git",
			Repo:        "sachin/app",
		}
		st, err := handleIntake(&fakeDurableContext{}, in, devFlowRuntime{sandbox: autoSB})
		if err != nil {
			t.Fatalf("auto-detect intake: %v", err)
		}
		if st.RootfsImage != "sachin-app-aaaaaaaaaaaaaaaa.ext4" || len(autoSB.ensureCalls) != 1 {
			t.Fatalf("auto-detect state=%+v ensureCalls=%+v", st, autoSB.ensureCalls)
		}

		// Fallback to default rootfs.ext4 when runner returns "".
		fallbackSB := &fakeSandboxRunner{
			ensureFn: func(_, _, _ string) (string, error) { return "", nil },
		}
		stFallback, err := handleIntake(&fakeDurableContext{}, in, devFlowRuntime{sandbox: fallbackSB})
		if err != nil {
			t.Fatalf("fallback intake: %v", err)
		}
		if stFallback.RootfsImage != "" || len(fallbackSB.ensureCalls) != 1 {
			t.Fatalf("fallback state=%+v ensureCalls=%+v", stFallback, fallbackSB.ensureCalls)
		}

		// EnsureImage failure fails intake cleanly.
		errSB := &fakeSandboxRunner{
			ensureFn: func(_, _, _ string) (string, error) { return "", errors.New("docker build failed") },
		}
		if _, err := handleIntake(&fakeDurableContext{}, in, devFlowRuntime{sandbox: errSB}); err == nil || !strings.Contains(err.Error(), "docker build failed") {
			t.Fatalf("expected ensure error, got %v", err)
		}
	})

	t.Run("macos code_runner skips EnsureImage and clears effectiveRootfsImage", func(t *testing.T) {
		sb := &fakeSandboxRunner{
			ensureFn: func(_, _, _ string) (string, error) {
				t.Fatal("EnsureImage must not be called for code_runner=macos")
				return "", nil
			},
		}
		in := devFlowInput{
			IssueID:    "IOS-99",
			GitRemote:  "https://forgejo.local/sachin/ios.git",
			Repo:       "sachin/ios",
			CodeRunner: "macos",
			Dockerfile: "deploy/ci.Dockerfile",
		}
		st, err := handleIntake(&fakeDurableContext{}, in, devFlowRuntime{sandbox: sb})
		if err != nil {
			t.Fatalf("macos intake: %v", err)
		}
		if st.RootfsImage != "" || len(sb.ensureCalls) != 0 {
			t.Fatalf("expected empty RootfsImage and 0 ensure calls, got image=%q calls=%d", st.RootfsImage, len(sb.ensureCalls))
		}
		st.RootfsImage = "should-be-ignored-1111111111111111.ext4"
		if got := st.effectiveRootfsImage(); got != "" {
			t.Fatalf("effectiveRootfsImage for macos = %q, want empty", got)
		}
	})
}

func TestDevFlowDAGRegistersOpenWIPPR(t *testing.T) {
	client := newTestHatchetClient(t)
	wf, tasks := buildDevFlow(client, devFlowRuntime{})
	if wf == nil {
		t.Fatal("buildDevFlow returned nil workflow")
	}

	got := make([]string, 0, len(tasks))
	for _, task := range tasks {
		got = append(got, task.GetName())
	}
	want := []string{
		"intake",
		"propose-and-review",
		"design-and-review",
		"specs-and-tasks",
		"plan-demo",
		"open-wip-pr",
		"apply-change",
		"ci-and-fix",
		"code-review",
		"pr-review",
		"archive-change",
		"conclude",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("dev-flow DAG tasks = %v, want %v", got, want)
	}
	if got[5] != devFlowOpenWIPPRNode {
		t.Fatalf("dev-flow node 6 = %q, want %q", got[5], devFlowOpenWIPPRNode)
	}
	if slices.Contains(got, "open-pr") {
		t.Fatalf("dev-flow DAG must not register open-pr: %v", got)
	}

	// Verify per-repo serialization is attached strictly to archive-change on dev-flow.
	archConc := archiveChangeConcurrency()
	if archConc == nil || archConc.Expression != bugFlowRepoConcurrencyExpr {
		t.Fatalf("archiveChangeConcurrency expression = %+v, want %q", archConc, bugFlowRepoConcurrencyExpr)
	}
	if archConc.MaxRuns == nil || *archConc.MaxRuns != 1 {
		t.Fatalf("archiveChangeConcurrency MaxRuns = %v, want 1", archConc.MaxRuns)
	}
	if archConc.LimitStrategy == nil || *archConc.LimitStrategy != hatchet.GroupRoundRobin {
		t.Fatalf("archiveChangeConcurrency LimitStrategy = %v, want %v", archConc.LimitStrategy, hatchet.GroupRoundRobin)
	}
	dumpReq, _, _, _ := wf.Dump()
	dumpJSON, err := json.Marshal(dumpReq)
	if err != nil {
		t.Fatalf("marshal dev-flow Dump(): %v", err)
	}
	var dumped struct {
		Tasks []struct {
			ReadableID  string `json:"readable_id"`
			Concurrency []struct {
				Expression    string `json:"expression"`
				MaxRuns       int32  `json:"max_runs"`
				LimitStrategy int32  `json:"limit_strategy"`
			} `json:"concurrency"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(dumpJSON, &dumped); err != nil {
		t.Fatalf("unmarshal dev-flow Dump(): %v", err)
	}
	foundArchiveTask := false
	for _, task := range dumped.Tasks {
		if task.ReadableID == "archive-change" {
			foundArchiveTask = true
			if len(task.Concurrency) != 1 ||
				task.Concurrency[0].Expression != bugFlowRepoConcurrencyExpr ||
				task.Concurrency[0].MaxRuns != 1 {
				t.Fatalf("archive-change dumped concurrency = %+v (raw=%s)", task.Concurrency, string(dumpJSON))
			}
			continue
		}
		if len(task.Concurrency) != 0 {
			t.Fatalf("expected non-archive dev-flow task %q to run concurrently without per-repo lock, got %+v", task.ReadableID, task.Concurrency)
		}
	}
	if !foundArchiveTask {
		t.Fatalf("archive-change task not found in dumped dev-flow proto: %s", string(dumpJSON))
	}

	// Verify bug-flow retains its post-fix open-pr node and sandbox stage.
	if bugWF := registerBugFlow(client, devFlowRuntime{}); bugWF == nil {
		t.Fatal("registerBugFlow returned nil workflow")
	}
	bugSB := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			return microvm.Result{ID: fmt.Sprintf("bug-%s-%d", call.stage, call.cycle), State: "completed", Stdout: "HEAD_SHA=bug001\n"}, nil
		},
	}
	bugFG := &fakeForgeProvider{}
	bugCtx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID:        "SAC-401",
			Title:          "Fix nil crash",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery.git",
			Repo:           "sachin/hatchery",
			BaseBranch:     "main",
			Branch:         "hatchery/bug-sac-401",
			WorkspaceJobID: "bug-fix-bug-1",
		},
	}
	bugRT := devFlowRuntime{
		sandbox: bugSB,
		forge:   func(_, _ string) (forge.Provider, error) { return bugFG, nil },
	}
	if _, err := handleBugOpenPR(bugCtx, devFlowInput{}, nil, bugRT); err != nil {
		t.Fatalf("handleBugOpenPR: %v", err)
	}
	if len(bugSB.calls) != 1 || bugSB.calls[0].stage != "open-pr" || bugSB.calls[0].cycle != 1 {
		t.Fatalf("bug-flow open-pr sandbox calls = %+v, want stage open-pr cycle 1", bugSB.calls)
	}
}

func TestFormatOpenWIPPRComment(t *testing.T) {
	cases := []struct {
		name  string
		state devFlowState
		want  string
	}{
		{
			name: "positive PR number",
			state: devFlowState{
				PRNumber: 42,
				PRURL:    "https://forgejo.local/org/repo/pulls/42",
			},
			want: "WIP Draft PR #42 opened (follow implementation commits live): https://forgejo.local/org/repo/pulls/42",
		},
		{
			name: "zero PR number omits #0",
			state: devFlowState{
				PRNumber: 0,
				PRURL:    "https://forgejo.local/org/repo/pulls/pending",
			},
			want: "WIP Draft PR opened (follow implementation commits live): https://forgejo.local/org/repo/pulls/pending",
		},
		{
			name: "negative PR number omits #",
			state: devFlowState{
				PRNumber: -1,
				PRURL:    "https://forgejo.local/org/repo/pulls/pending",
			},
			want: "WIP Draft PR opened (follow implementation commits live): https://forgejo.local/org/repo/pulls/pending",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatOpenWIPPRComment(tc.state)
			if got != tc.want {
				t.Fatalf("formatOpenWIPPRComment = %q, want %q", got, tc.want)
			}
			if tc.state.PRNumber <= 0 && strings.Contains(got, "#0") {
				t.Fatalf("formatOpenWIPPRComment must not contain #0: %q", got)
			}
		})
	}
}

func TestOpenWIPPRCommentAndErrors(t *testing.T) {
	baseParentState := func() devFlowState {
		return devFlowState{
			IssueID:        "SAC-399",
			Title:          "Rename dev-flow open-pr to open-wip-pr",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery.git",
			Repo:           "sachin/hatchery",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-399",
			ChangeID:       "sac-399",
			ChangeDir:      "openspec/changes/sac-399",
			WorkspaceJobID: "job-plan-demo-1",
		}
	}

	t.Run("happy path posts Hatchery Draft PR comment once and apply-change does not duplicate", func(t *testing.T) {
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "open-wip-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=wip0042\n"}, nil
				case "implement":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Implemented tasks"}),
					}, nil
				case "push-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=impl0042\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}
		fg := &fakeForgeProvider{}
		lin := &fakeLinearClient{}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			prompts: mustTestPrompts(t),
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &fakeDurableContext{parentState: baseParentState()}

		state, err := handleOpenWIPPR(ctx, devFlowInput{}, nil, rt)
		if err != nil {
			t.Fatalf("handleOpenWIPPR: %v", err)
		}
		if len(sb.calls) != 1 || sb.calls[0].stage != devFlowOpenWIPPRNode || sb.calls[0].cycle != 1 || sb.calls[0].req.ResumeFrom != "job-plan-demo-1" {
			t.Fatalf("unexpected sandbox calls: %+v", sb.calls)
		}
		if state.WorkspaceJobID != "job-open-wip-pr-1" || state.HeadSHA != "wip0042" || state.PRNumber != 42 {
			t.Fatalf("unexpected open-wip-pr state: %+v", state)
		}
		wantURL := "https://forgejo.local/sachin/hatchery/pulls/42"
		wantBody := "WIP Draft PR #42 opened (follow implementation commits live): " + wantURL
		if len(lin.moves) != 1 {
			t.Fatalf("linear moves len = %d, want 1 (%+v)", len(lin.moves), lin.moves)
		}
		if lin.moves[0].issueID != "SAC-399" || lin.moves[0].state != "In Progress" ||
			lin.moves[0].comment.CreateAsUser != "Hatchery" || lin.moves[0].comment.Body != wantBody {
			t.Fatalf("unexpected Linear move: %+v", lin.moves[0])
		}
		if !slices.Equal(state.Trace, []string{"open-wip-pr:" + wantURL, "linear:In Progress"}) {
			t.Fatalf("trace = %v, want [open-wip-pr:%s linear:In Progress]", state.Trace, wantURL)
		}

		// Advancing to handleApplyChange must not duplicate the In Progress move or WIP Draft PR comment.
		ctx.parentState = state
		if _, err := handleApplyChange(ctx, devFlowInput{IssueID: "SAC-399"}, nil, rt); err != nil {
			t.Fatalf("handleApplyChange: %v", err)
		}
		if len(lin.moves) != 1 {
			t.Fatalf("handleApplyChange duplicated Linear move: %+v", lin.moves)
		}
	})

	t.Run("zero PR number omits #0 in Linear comment", func(t *testing.T) {
		sb := &fakeSandboxRunner{}
		fg := &fakeForgeProvider{
			prResp: forge.PullRequest{
				Number:  0,
				HTMLURL: "https://forgejo.local/sachin/hatchery/pulls/pending",
				Draft:   true,
			},
		}
		lin := &fakeLinearClient{}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &fakeDurableContext{parentState: baseParentState()}

		state, err := handleOpenWIPPR(ctx, devFlowInput{}, nil, rt)
		if err != nil {
			t.Fatalf("handleOpenWIPPR: %v", err)
		}
		wantBody := "WIP Draft PR opened (follow implementation commits live): https://forgejo.local/sachin/hatchery/pulls/pending"
		if len(lin.moves) != 1 || lin.moves[0].comment.Body != wantBody || strings.Contains(lin.moves[0].comment.Body, "#0") {
			t.Fatalf("unexpected Linear move for zero PRNumber: %+v", lin.moves)
		}
		if !slices.Contains(state.Trace, "open-wip-pr:https://forgejo.local/sachin/hatchery/pulls/pending") {
			t.Fatalf("unexpected trace: %v", state.Trace)
		}
	})

	t.Run("nil Linear completes cleanly and logs transition locally", func(t *testing.T) {
		sb := &fakeSandboxRunner{}
		fg := &fakeForgeProvider{}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  nil,
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &fakeDurableContext{parentState: baseParentState()}

		state, err := handleOpenWIPPR(ctx, devFlowInput{}, nil, rt)
		if err != nil {
			t.Fatalf("handleOpenWIPPR with nil linear: %v", err)
		}
		wantURL := "https://forgejo.local/sachin/hatchery/pulls/42"
		if !slices.Equal(state.Trace, []string{"open-wip-pr:" + wantURL, "linear:In Progress"}) {
			t.Fatalf("trace = %v, want [open-wip-pr:%s linear:In Progress]", state.Trace, wantURL)
		}
		if len(ctx.logs) == 0 || !strings.Contains(ctx.logs[len(ctx.logs)-1], "[linear] SAC-399 -> In Progress") {
			t.Fatalf("expected local Linear transition log, got %v", ctx.logs)
		}
	})

	t.Run("fail-closed errors", func(t *testing.T) {
		sentinel := errors.New("boom")

		t.Run("nil sandbox", func(t *testing.T) {
			lin := &fakeLinearClient{}
			rt := devFlowRuntime{
				linear: lin,
				forge:  func(_, _ string) (forge.Provider, error) { return &fakeForgeProvider{}, nil },
			}
			_, err := handleOpenWIPPR(&fakeDurableContext{parentState: baseParentState()}, devFlowInput{}, nil, rt)
			if err == nil || !strings.Contains(err.Error(), "open-wip-pr: sandbox runner is not configured") {
				t.Fatalf("err = %v, want open-wip-pr sandbox error", err)
			}
			if len(lin.moves) != 0 {
				t.Fatalf("expected 0 linear moves, got %+v", lin.moves)
			}
		})

		t.Run("nil forge", func(t *testing.T) {
			sb := &fakeSandboxRunner{}
			lin := &fakeLinearClient{}
			rt := devFlowRuntime{sandbox: sb, linear: lin}
			_, err := handleOpenWIPPR(&fakeDurableContext{parentState: baseParentState()}, devFlowInput{}, nil, rt)
			if err == nil || !strings.Contains(err.Error(), "open-wip-pr: forge provider is not configured") {
				t.Fatalf("err = %v, want open-wip-pr forge error", err)
			}
			if len(sb.calls) != 0 || len(lin.moves) != 0 {
				t.Fatalf("expected 0 sandbox calls and 0 linear moves, got sb=%d lin=%d", len(sb.calls), len(lin.moves))
			}
		})

		t.Run("parent output error", func(t *testing.T) {
			sb := &fakeSandboxRunner{}
			lin := &fakeLinearClient{}
			rt := devFlowRuntime{
				sandbox: sb,
				linear:  lin,
				forge:   func(_, _ string) (forge.Provider, error) { return &fakeForgeProvider{}, nil },
			}
			_, err := handleOpenWIPPR(&fakeDurableContext{parentErr: sentinel}, devFlowInput{}, nil, rt)
			if !errors.Is(err, sentinel) {
				t.Fatalf("err = %v, want %v", err, sentinel)
			}
			if len(sb.calls) != 0 || len(lin.moves) != 0 {
				t.Fatalf("expected 0 sandbox calls and 0 linear moves, got sb=%d lin=%d", len(sb.calls), len(lin.moves))
			}
		})

		t.Run("sandbox push failure", func(t *testing.T) {
			sb := &fakeSandboxRunner{
				runFn: func(_ recordedSandboxCall) (microvm.Result, error) {
					return microvm.Result{State: "failed"}, sentinel
				},
			}
			fg := &fakeForgeProvider{}
			lin := &fakeLinearClient{}
			rt := devFlowRuntime{
				sandbox: sb,
				linear:  lin,
				forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			}
			_, err := handleOpenWIPPR(&fakeDurableContext{parentState: baseParentState()}, devFlowInput{}, nil, rt)
			if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "open-wip-pr: push branch hatchery/sac-399:") {
				t.Fatalf("err = %v, want open-wip-pr push error wrapping sentinel", err)
			}
			if len(fg.createdPRs) != 0 || len(lin.moves) != 0 {
				t.Fatalf("expected 0 PRs and 0 linear moves, got prs=%d lin=%d", len(fg.createdPRs), len(lin.moves))
			}
		})

		t.Run("forge init failure", func(t *testing.T) {
			sb := &fakeSandboxRunner{}
			lin := &fakeLinearClient{}
			rt := devFlowRuntime{
				sandbox: sb,
				linear:  lin,
				forge:   func(_, _ string) (forge.Provider, error) { return nil, sentinel },
			}
			_, err := handleOpenWIPPR(&fakeDurableContext{parentState: baseParentState()}, devFlowInput{}, nil, rt)
			if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "open-wip-pr: init forge provider:") {
				t.Fatalf("err = %v, want open-wip-pr forge init error wrapping sentinel", err)
			}
			if len(lin.moves) != 0 {
				t.Fatalf("expected 0 linear moves, got %+v", lin.moves)
			}
		})

		t.Run("CreateDraftPR failure", func(t *testing.T) {
			sb := &fakeSandboxRunner{}
			fg := &fakeForgeProvider{createErr: sentinel}
			lin := &fakeLinearClient{}
			rt := devFlowRuntime{
				sandbox: sb,
				linear:  lin,
				forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			}
			_, err := handleOpenWIPPR(&fakeDurableContext{parentState: baseParentState()}, devFlowInput{}, nil, rt)
			if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "open-wip-pr: create draft PR:") {
				t.Fatalf("err = %v, want open-wip-pr create draft PR error wrapping sentinel", err)
			}
			if len(lin.moves) != 0 {
				t.Fatalf("expected 0 linear moves, got %+v", lin.moves)
			}
		})

		t.Run("Linear MoveAndComment failure", func(t *testing.T) {
			sb := &fakeSandboxRunner{}
			fg := &fakeForgeProvider{}
			lin := &fakeLinearClient{moveErr: sentinel}
			rt := devFlowRuntime{
				sandbox: sb,
				linear:  lin,
				forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			}
			state, err := handleOpenWIPPR(&fakeDurableContext{parentState: baseParentState()}, devFlowInput{}, nil, rt)
			if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "open-wip-pr: move issue to In Progress:") {
				t.Fatalf("err = %v, want open-wip-pr move issue error wrapping sentinel", err)
			}
			if len(fg.createdPRs) != 1 || state.PRNumber != 42 {
				t.Fatalf("expected Draft PR created before Linear failure, prs=%d state=%+v", len(fg.createdPRs), state)
			}
			if slices.Contains(state.Trace, "linear:In Progress") {
				t.Fatalf("trace must not contain linear:In Progress on failure: %v", state.Trace)
			}
		})
	})
}

type fakeStagingCDDeployer struct {
	version string
	err     error
	calls   []string
	onCall  func(minSHA string)
}

func (f *fakeStagingCDDeployer) DeployStaging(_ context.Context, minSHA string) (string, error) {
	f.calls = append(f.calls, minSHA)
	if f.onCall != nil {
		f.onCall(minSHA)
	}
	if f.err != nil {
		return "", f.err
	}
	return f.version, nil
}

func TestDevFlowConclude_StagingCDGate(t *testing.T) {
	const sha = "4444444444444444444444444444444444444444"
	const deployedVersion = sha + " 2026-12-10T12:00:00Z"

	t.Run("deploys to staging before moving Linear to Done", func(t *testing.T) {
		var order []string
		lin := &fakeLinearClient{}
		cd := &fakeStagingCDDeployer{
			version: deployedVersion,
			onCall: func(minSHA string) {
				order = append(order, "cd:"+minSHA)
				if slices.ContainsFunc(lin.moves, func(m recordedLinearMove) bool { return m.state == "Done" }) {
					t.Error("Linear moved to Done before Staging CD completed")
				}
			},
		}
		rt := devFlowRuntime{
			linear:    lin,
			stagingCD: cd,
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:   "SAC-447",
				Title:     "Staging CD gate",
				Repo:      "sachin/hatchery",
				HeadSHA:   sha,
				StagingCD: true,
			},
		}

		state, err := handleConclude(ctx, devFlowInput{IssueID: "SAC-447"}, nil, rt)
		if err != nil {
			t.Fatalf("handleConclude: %v", err)
		}
		if len(cd.calls) != 1 || cd.calls[0] != sha {
			t.Fatalf("cd calls = %v, want [%s]", cd.calls, sha)
		}
		if state.StagingVersion != deployedVersion || state.FinalState != "Done" {
			t.Fatalf("unexpected state: StagingVersion=%q FinalState=%q", state.StagingVersion, state.FinalState)
		}
		wantTrace := []string{"linear:Concluding", "cd:staging:" + deployedVersion, "conclude", "linear:Done"}
		if !slices.Equal(state.Trace, wantTrace) {
			t.Fatalf("trace = %v, want %v", state.Trace, wantTrace)
		}
		wantLine := "- **Staging Deployment:** `" + deployedVersion + "` live on `hatchery-staging.service`"
		if !strings.Contains(state.Report, wantLine) {
			t.Fatalf("report missing staging deployment line:\n%s", state.Report)
		}
		if len(lin.moves) != 2 || lin.moves[0].state != "Concluding" || lin.moves[1].state != "Done" {
			t.Fatalf("unexpected linear moves: %+v", lin.moves)
		}
		if len(order) != 1 || order[0] != "cd:"+sha {
			t.Fatalf("unexpected order: %v", order)
		}
	})

	t.Run("falls back to runtime projects registry when state.StagingCD unset", func(t *testing.T) {
		lin := &fakeLinearClient{}
		cd := &fakeStagingCDDeployer{version: deployedVersion}
		rt := devFlowRuntime{
			linear:    lin,
			stagingCD: cd,
			projects: map[string]linear.ProjectConfig{
				"hatchery": {Repo: "sachin/hatchery", StagingCD: true},
			},
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID: "SAC-448",
				Repo:    "sachin/hatchery",
				HeadSHA: sha,
			},
		}
		state, err := handleConclude(ctx, devFlowInput{}, nil, rt)
		if err != nil {
			t.Fatalf("handleConclude fallback: %v", err)
		}
		if len(cd.calls) != 1 || state.StagingVersion != deployedVersion {
			t.Fatalf("expected fallback staging deploy, calls=%v version=%q", cd.calls, state.StagingVersion)
		}
	})

	t.Run("fails closed without moving Linear to Done when deploy fails or deployer nil", func(t *testing.T) {
		deployErr := errors.New("CI red on origin/main")
		lin := &fakeLinearClient{}
		rt := devFlowRuntime{
			linear:    lin,
			stagingCD: &fakeStagingCDDeployer{err: deployErr},
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:   "SAC-449",
				Repo:      "sachin/hatchery",
				HeadSHA:   sha,
				StagingCD: true,
			},
		}
		state, err := handleConclude(ctx, devFlowInput{}, nil, rt)
		if !errors.Is(err, deployErr) {
			t.Fatalf("err = %v, want %v", err, deployErr)
		}
		if state.FinalState == "Done" || slices.ContainsFunc(lin.moves, func(m recordedLinearMove) bool { return m.state == "Done" }) {
			t.Fatalf("must not mark Done on deploy failure: state=%+v moves=%+v", state, lin.moves)
		}

		// Nil deployer also fails closed.
		linNil := &fakeLinearClient{}
		if _, err := handleConclude(ctx, devFlowInput{}, nil, devFlowRuntime{linear: linNil}); err == nil {
			t.Fatal("expected error when staging_cd enabled and stagingCD deployer is nil")
		}
		if slices.ContainsFunc(linNil.moves, func(m recordedLinearMove) bool { return m.state == "Done" }) {
			t.Fatalf("must not mark Done when stagingCD deployer is nil: %+v", linNil.moves)
		}
	})
}

func TestDevFlowSkipLinearMakesZeroLinearCalls(t *testing.T) {
	t.Run("full 12-node dev-flow DAG with WaitForHuman=false and SkipLinear=true", func(t *testing.T) {
		lin := &fakeLinearClient{
			getErr:  errors.New("Entity not found: Issue"),
			moveErr: errors.New("unexpected MoveAndComment when skip_linear=true"),
		}
		fg := &fakeForgeProvider{
			ciResponses: []forge.CIStatus{{State: forge.CIStateSuccess, Summary: "all green"}},
		}
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "intake", "openspec-bootstrap", "design-sync-base", "specs-sync-base", "openspec-validate", "demo-plan-validate", "demo-run":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base001\n"}, nil
				case "propose", "design", "specs-tasks", "plan-demo", "implement", "openspec-archive":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
				case "proposal-review", "design-review", "specs-tasks-review", "code-review", "demo-verify":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"ok"}`)})}, nil
				case "push-proposal", "push-design", "open-wip-pr", "push-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha1234\n"}, nil
				case "demo-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
				case "archive-checkout":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=main001\n"}, nil
				case "archive-push":
					return microvm.Result{ID: id, State: "completed", Stdout: "ARCHIVE_PUSHED=true\nHEAD_SHA=arch999\nARCHIVED_DIR=openspec/changes/archive/2026-12-10-stg-e2e\n"}, nil
				default:
					t.Fatalf("unexpected sandbox stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			prompts: mustTestPrompts(t),
		}
		in := devFlowInput{
			IssueID:      "STG-E2E-20261210-120000",
			Title:        "Staging E2E canary: add ClampInt helper",
			GitProvider:  "forgejo",
			GitRemote:    "https://forgejo.local/sachin/hatchery-test.git",
			VMGitRemote:  "http://10.200.0.1:8098/sachin/hatchery-test.git",
			Repo:         "sachin/hatchery-test",
			BaseBranch:   "main",
			WaitForHuman: false,
			SkipLinear:   true,
		}

		ctx := &fakeDurableContext{}
		state, err := handleIntake(ctx, in, rt)
		if err != nil {
			t.Fatalf("handleIntake: %v", err)
		}
		if !state.SkipLinear {
			t.Fatalf("expected state.SkipLinear=true after intake")
		}
		if state.Title != in.Title {
			t.Fatalf("state.Title = %q, want %q", state.Title, in.Title)
		}

		// Downstream tasks should keep skipping Linear even when raw.SkipLinear is false
		// because state.SkipLinear is persisted across parent outputs.
		downstreamIn := in
		downstreamIn.SkipLinear = false

		ctx.parentState = state
		state, err = runTestPlanningDAG(ctx, downstreamIn, rt)
		if err != nil {
			t.Fatalf("planning DAG: %v", err)
		}
		ctx.parentState = state
		state, err = handlePlanDemo(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("plan-demo: %v", err)
		}
		ctx.parentState = state
		state, err = handleOpenWIPPR(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("open-wip-pr: %v", err)
		}
		ctx.parentState = state
		state, err = handleApplyChange(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("apply-change: %v", err)
		}
		ctx.parentState = state
		state, err = handleCIAndFix(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("ci-and-fix: %v", err)
		}
		ctx.parentState = state
		state, err = handleCodeReview(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("code-review: %v", err)
		}
		ctx.parentState = state
		state, err = handlePRReview(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("pr-review: %v", err)
		}
		ctx.parentState = state
		state, err = handleArchiveChange(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("archive-change: %v", err)
		}
		ctx.parentState = state
		state, err = handleConclude(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("conclude: %v", err)
		}

		if state.FinalState != "Done" || !state.PRApproved {
			t.Fatalf("unexpected final state: FinalState=%q PRApproved=%v", state.FinalState, state.PRApproved)
		}
		if len(fg.mergedPRs) != 3 {
			t.Fatalf("expected 3 auto-merged PRs ([Proposal], [Design], Code), got %v", fg.mergedPRs)
		}
		if lin.getCalls != 0 || len(lin.moves) != 0 {
			t.Fatalf("expected ZERO Linear API calls with SkipLinear=true, got getCalls=%d moves=%+v", lin.getCalls, lin.moves)
		}
	})

	t.Run("non-interactive auth failure and red CI fail fast without Linear calls", func(t *testing.T) {
		lin := &fakeLinearClient{
			getErr:  errors.New("Entity not found: Issue"),
			moveErr: errors.New("unexpected MoveAndComment when skip_linear=true"),
		}
		var authAttempts int
		authSB := &fakeSandboxRunner{
			runFn: func(_ recordedSandboxCall) (microvm.Result, error) {
				authAttempts++
				return microvm.Result{
					ID:     "job-auth-fail",
					State:  "completed",
					Stdout: `{"status":"ERROR","error":"authentication failed or timed out"}`,
				}, nil
			},
		}
		rtAuth := devFlowRuntime{
			sandbox: authSB,
			linear:  lin,
			prompts: mustTestPrompts(t),
		}
		ctx := &fakeDurableContext{}
		st := devFlowState{IssueID: "STG-E2E-1", Repo: "sachin/hatchery-test", SkipLinear: true}
		_, _, err := runAgyStepWithAuthEscalation(ctx, rtAuth, devFlowInput{
			IssueID:      "STG-E2E-1",
			WaitForHuman: false,
			SkipLinear:   true,
		}, &st, agyStepSpec{
			Stage:        "propose",
			Cycle:        1,
			Model:        defaultPlanModel,
			Mode:         agyModeAuto,
			PromptName:   prompts.Proposer,
			Prompt:       "test",
			RestoreState: "Planning",
		})
		if err == nil || !strings.Contains(err.Error(), "authentication failed") {
			t.Fatalf("expected fast auth failure error, got %v", err)
		}
		if authAttempts != 1 {
			t.Fatalf("expected exactly 1 auth attempt when WaitForHuman=false, got %d", authAttempts)
		}

		// Interactive auth gate with SkipLinear=true resumes without calling Linear.
		gateCtx := &fakeDurableContext{
			waitResults: []humanGateResponse{{IssueID: "STG-E2E-1", Gate: "auth", Action: "resume"}},
		}
		if err := escalateAuthGate(gateCtx, rtAuth, devFlowInput{IssueID: "STG-E2E-1", WaitForHuman: true}, &st, "Planning"); err != nil {
			t.Fatalf("escalateAuthGate(WaitForHuman=true, SkipLinear=true): %v", err)
		}

		// Red CI with WaitForHuman=false fails fast after MaxCICycles instead of looping unboundedly.
		var ciFixCalls int
		ciSB := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "fix-ci":
					ciFixCalls++
					return microvm.Result{ID: fmt.Sprintf("job-fix-%d", call.cycle), State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "tried fix"})}, nil
				case "push-ci-fix":
					return microvm.Result{ID: fmt.Sprintf("job-push-%d", call.cycle), State: "completed", Stdout: fmt.Sprintf("HEAD_SHA=red%d\n", call.cycle)}, nil
				default:
					t.Fatalf("unexpected CI stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}
		fgRed := &fakeForgeProvider{
			ciResponses: []forge.CIStatus{
				{State: forge.CIStateFailure, Summary: "lint failed"},
				{State: forge.CIStateFailure, Summary: "lint still failed"},
			},
			failingLogs: "golangci-lint error",
		}
		rtCI := devFlowRuntime{
			sandbox: ciSB,
			linear:  lin,
			forge:   func(_, _ string) (forge.Provider, error) { return fgRed, nil },
			prompts: mustTestPrompts(t),
		}
		ciCtx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:        "STG-E2E-1",
				Repo:           "sachin/hatchery-test",
				Branch:         "hatchery/stg-e2e-1",
				HeadSHA:        "init001",
				WorkspaceJobID: "job-impl-1",
				SkipLinear:     true,
			},
		}
		_, ciErr := handleCIAndFix(ciCtx, devFlowInput{
			IssueID:      "STG-E2E-1",
			MaxCICycles:  2,
			WaitForHuman: false,
		}, nil, rtCI)
		if ciErr == nil || !strings.Contains(ciErr.Error(), "CI failed after 2 cycle(s)") {
			t.Fatalf("expected bounded CI failure error, got %v", ciErr)
		}
		if ciFixCalls != 2 {
			t.Fatalf("expected exactly 2 fix-ci calls, got %d", ciFixCalls)
		}
		if lin.getCalls != 0 || len(lin.moves) != 0 {
			t.Fatalf("expected ZERO Linear API calls, got getCalls=%d moves=%+v", lin.getCalls, lin.moves)
		}
	})

	t.Run("full 8-node bug-flow DAG and non-interactive failure gates skip Linear", func(t *testing.T) {
		lin := &fakeLinearClient{
			getErr:  errors.New("Entity not found: Issue"),
			moveErr: errors.New("unexpected MoveAndComment when skip_linear=true"),
		}
		fg := &fakeForgeProvider{
			ciResponses: []forge.CIStatus{{State: forge.CIStateSuccess, Summary: "all green"}},
		}
		reproCalls := 0
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "intake":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=bugbase1\n"}, nil
				case "reproduce":
					reproCalls++
					if reproCalls == 1 {
						return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"status":"cannot_reproduce","summary":"retry once"}`})}, nil
					}
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"status":"reproduced","summary":"repro ok","root_cause":"off by one","repro_test_path":"calc_test.go","repro_command":"go test ./..."}`})}, nil
				case "fix-bug":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "fixed bug"})}, nil
				case "open-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=bugfix1\n"}, nil
				case "code-review":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"looks good"}`)})}, nil
				default:
					t.Fatalf("unexpected bug-flow stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			prompts: mustTestPrompts(t),
		}

		bugIn := devFlowInput{
			IssueID:       "STG-BUG-1",
			Title:         "Synthetic bug canary",
			GitProvider:   "forgejo",
			GitRemote:     "https://forgejo.local/sachin/hatchery-test.git",
			VMGitRemote:   "http://10.200.0.1:8098/sachin/hatchery-test.git",
			Repo:          "sachin/hatchery-test",
			BaseBranch:    "main",
			MaxPlanCycles: 2,
			WaitForHuman:  false,
			SkipLinear:    true,
		}
		ctx := &fakeDurableContext{}
		state, err := handleBugIntake(ctx, bugIn, rt)
		if err != nil {
			t.Fatalf("handleBugIntake: %v", err)
		}
		downstreamIn := bugIn
		downstreamIn.SkipLinear = false

		ctx.parentState = state
		state, err = handleBugReproduce(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("handleBugReproduce: %v", err)
		}
		if reproCalls != 2 || slices.Contains(state.Trace, "linear:Needs Human") {
			t.Fatalf("expected 2 non-interactive repro attempts without Needs Human escalation, calls=%d trace=%v", reproCalls, state.Trace)
		}
		ctx.parentState = state
		state, err = handleFixBug(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("handleFixBug: %v", err)
		}
		ctx.parentState = state
		state, err = handleBugOpenPR(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("handleBugOpenPR: %v", err)
		}
		ctx.parentState = state
		state, err = handleBugCodeReview(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("handleBugCodeReview: %v", err)
		}
		ctx.parentState = state
		state, err = handleBugCIAndFix(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("handleBugCIAndFix: %v", err)
		}
		ctx.parentState = state
		state, err = handleBugMergePR(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("handleBugMergePR: %v", err)
		}
		ctx.parentState = state
		state, err = handleBugConclude(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("handleBugConclude: %v", err)
		}
		if state.FinalState != "Testing" || !state.AutoMerged {
			t.Fatalf("unexpected bug-flow final state: FinalState=%q AutoMerged=%v", state.FinalState, state.AutoMerged)
		}

		// handleBugMergePR fails fast when WaitForHuman=false and review did not approve (never blocks on WaitForEvent).
		blockedState := state
		blockedState.ReviewVerdict = "revise"
		blockedState.AutoMerged = false
		ctx.parentState = blockedState
		if _, err := handleBugMergePR(ctx, downstreamIn, nil, rt); err == nil || !strings.Contains(err.Error(), "wait_for_human=false") {
			t.Fatalf("expected non-blocking merge-pr error when review did not approve, got %v", err)
		}
		if lin.getCalls != 0 || len(lin.moves) != 0 {
			t.Fatalf("expected ZERO Linear API calls across bug-flow, got getCalls=%d moves=%+v", lin.getCalls, lin.moves)
		}
	})
}

func saveTestModelsConfig(t *testing.T, path string, cfg models.Config, expectedVersion int) models.Config {
	t.Helper()
	saved, err := models.SaveAtomic(path, cfg, expectedVersion)
	if err != nil {
		t.Fatalf("models.SaveAtomic(%s, v=%d): %v", path, expectedVersion, err)
	}
	return saved
}

func TestDevFlowDynamicModelResolutionPrecedenceAndIsolation(t *testing.T) {
	t.Run("enforces full 6-layer precedence including manual trigger project lookup", func(t *testing.T) {
		modelsPath := filepath.Join(t.TempDir(), "models.json")
		cfg := models.DefaultConfig()
		// Prod uses melious-reviews profile with role_overrides and project_overrides.
		prodEnv := cfg.Envs[models.EnvProd]
		prodEnv.ActiveProfile = models.ProfileMeliousReviews
		prodEnv.RoleOverrides = map[string]string{
			models.RolePlanner:      "ultra/gemini-4-hydrogen-high",
			models.RolePlanReviewer: "ultra/claude-sonnet-5-5-high",
			models.RoleCodeReviewer: "ultra/gemini-4-carbon-high",
			models.RoleImplementer:  "ultra/gemini-4-hydrogen-high",
		}
		prodEnv.ProjectOverrides = map[string]map[string]string{
			"hatchery-test": {
				models.RoleCodeReviewer: "melious/kimi-k2.7-code",
			},
		}
		cfg.Envs[models.EnvProd] = prodEnv
		saveTestModelsConfig(t, modelsPath, cfg, 0)

		rt := devFlowRuntime{
			modelsFile: modelsPath,
			workerEnv:  models.EnvProd,
			projects: map[string]linear.ProjectConfig{
				"hatchery-test": {
					Repo: "sachin/hatchery-test",
					Models: map[string]string{
						models.RolePlanReviewer: "melious/glm-5.3",
						models.RoleCodeReviewer: "ultra/claude-opus-5-5-high", // overridden by Layer 2 project_overrides
						models.RoleImplementer:  "ultra/gemini-4-carbon-high",
					},
				},
			},
		}

		// Manual trigger omits Models completely and provides only Repo.
		manualResolved, err := rt.resolveDevFlowInput(devFlowInput{
			IssueID: "SAC-601",
			Repo:    "sachin/hatchery-test",
		}, "")
		if err != nil {
			t.Fatalf("resolveDevFlowInput (manual): %v", err)
		}
		// Layer 2: models.json envs.prod.project_overrides["hatchery-test"].code_reviewer
		if manualResolved.Models.CodeReviewer != "melious/kimi-k2.7-code" {
			t.Fatalf("CodeReviewer = %q, want melious/kimi-k2.7-code (Layer 2)", manualResolved.Models.CodeReviewer)
		}
		// Layer 3: projects.json projects["hatchery-test"].models (plan_reviewer + leaf proposal_reviewer, implementer)
		if manualResolved.Models.PlanReviewer != "melious/glm-5.3" || manualResolved.Models.ProposalReviewer != "melious/glm-5.3" {
			t.Fatalf("PlanReviewer/ProposalReviewer = (%q, %q), want melious/glm-5.3 (Layer 3)", manualResolved.Models.PlanReviewer, manualResolved.Models.ProposalReviewer)
		}
		if manualResolved.Models.Implementer != "gemini-4-carbon-high" {
			t.Fatalf("Implementer = %q, want gemini-4-carbon-high (Layer 3, ultra stripped)", manualResolved.Models.Implementer)
		}
		// Layer 4: models.json envs.prod.role_overrides.planner (inherited by proposer/designer/spec_tasks)
		if manualResolved.Models.Planner != "gemini-4-hydrogen-high" || manualResolved.Models.Proposer != "gemini-4-hydrogen-high" {
			t.Fatalf("Planner/Proposer = (%q, %q), want gemini-4-hydrogen-high (Layer 4)", manualResolved.Models.Planner, manualResolved.Models.Proposer)
		}
		// Layer 5: models.json active_profile melious-reviews (demo_planner, demo_verifier, bug_reviewer)
		if manualResolved.Models.DemoPlanner != "melious/glm-5.3" || manualResolved.Models.DemoVerifier != "melious/glm-5.3-flash" || manualResolved.Models.BugReviewer != "melious/glm-5.3" {
			t.Fatalf("Layer 5 profile mismatch: demo_planner=%q demo_verifier=%q bug_reviewer=%q",
				manualResolved.Models.DemoPlanner, manualResolved.Models.DemoVerifier, manualResolved.Models.BugReviewer)
		}

		// Layer 1: explicit payload override beats Layer 2 project_overrides.
		payloadResolved, err := rt.resolveDevFlowInput(devFlowInput{
			IssueID: "SAC-602",
			Repo:    "sachin/hatchery-test",
			Models: devFlowModels{
				CodeReviewer: "ultra/claude-sonnet-5-5-high",
			},
		}, "")
		if err != nil {
			t.Fatalf("resolveDevFlowInput (payload): %v", err)
		}
		if payloadResolved.Models.CodeReviewer != "claude-sonnet-5-5-high" {
			t.Fatalf("CodeReviewer = %q, want claude-sonnet-5-5-high (Layer 1)", payloadResolved.Models.CodeReviewer)
		}
	})

	t.Run("isolates prod and staging envs independently from the same models.json", func(t *testing.T) {
		modelsPath := filepath.Join(t.TempDir(), "models.json")
		cfg := models.DefaultConfig()
		cfg.Envs[models.EnvProd] = models.EnvRouting{
			ActiveProfile: models.ProfileAllUltra,
			RoleOverrides: map[string]string{
				models.RoleArchiver: "ultra/gemini-4-carbon-high",
			},
			ProjectOverrides: map[string]map[string]string{
				"hatchery-test": {models.RoleCIFixer: "ultra/gemini-4-hydrogen-high"},
			},
		}
		cfg.Envs[models.EnvStaging] = models.EnvRouting{
			ActiveProfile: models.ProfileMeliousReviews,
			RoleOverrides: map[string]string{
				models.RoleArchiver: "melious/glm-5.3",
			},
			ProjectOverrides: map[string]map[string]string{
				"hatchery-test": {models.RoleCIFixer: "melious/kimi-k2.7-code"},
			},
		}
		saveTestModelsConfig(t, modelsPath, cfg, 0)

		projects := map[string]linear.ProjectConfig{
			"hatchery-test": {Repo: "sachin/hatchery-test"},
		}
		prodRT := devFlowRuntime{modelsFile: modelsPath, workerEnv: models.EnvProd, projects: projects}
		stagingRT := devFlowRuntime{modelsFile: modelsPath, workerEnv: models.EnvStaging, projects: projects}

		prodIn, err := prodRT.resolveDevFlowInput(devFlowInput{Repo: "sachin/hatchery-test"}, "")
		if err != nil {
			t.Fatalf("prod resolveDevFlowInput: %v", err)
		}
		stagingIn, err := stagingRT.resolveDevFlowInput(devFlowInput{Repo: "sachin/hatchery-test"}, "")
		if err != nil {
			t.Fatalf("staging resolveDevFlowInput: %v", err)
		}

		if prodIn.Models.PlanReviewer != "claude-opus-5-5-high" || prodIn.Models.DemoVerifier != "claude-opus-5-5-high" ||
			prodIn.Models.Archiver != "gemini-4-carbon-high" || prodIn.Models.CIFixer != "gemini-4-hydrogen-high" {
			t.Fatalf("unexpected prod models: %+v", prodIn.Models)
		}
		if stagingIn.Models.PlanReviewer != "melious/glm-5.3" || stagingIn.Models.DemoVerifier != "melious/glm-5.3-flash" ||
			stagingIn.Models.Archiver != "melious/glm-5.3" || stagingIn.Models.CIFixer != "melious/kimi-k2.7-code" {
			t.Fatalf("unexpected staging models: %+v", stagingIn.Models)
		}
	})

	t.Run("fails closed when demo_verifier is assigned a text-only model", func(t *testing.T) {
		modelsPath := filepath.Join(t.TempDir(), "models.json")
		saveTestModelsConfig(t, modelsPath, models.DefaultConfig(), 0)
		rt := devFlowRuntime{
			sandbox:    &fakeSandboxRunner{},
			modelsFile: modelsPath,
			workerEnv:  models.EnvProd,
		}

		_, err := handleIntake(&fakeDurableContext{}, devFlowInput{
			IssueID:   "SAC-603",
			GitRemote: "https://forgejo.local/sachin/hatchery-test.git",
			Models: devFlowModels{
				DemoVerifier: "melious/glm-5.3",
			},
		}, rt)
		if err == nil || !strings.Contains(err.Error(), `requires "image" modality`) {
			t.Fatalf("expected demo_verifier vision guardrail error, got: %v", err)
		}

		// Vision-capable melious/glm-5.3-flash is accepted.
		in, err := rt.resolveDevFlowInput(devFlowInput{
			IssueID: "SAC-603",
			Models: devFlowModels{
				DemoVerifier: "melious/glm-5.3-flash",
			},
		}, "")
		if err != nil {
			t.Fatalf("expected vision-capable demo_verifier to succeed, got: %v", err)
		}
		if in.Models.DemoVerifier != "melious/glm-5.3-flash" {
			t.Fatalf("DemoVerifier = %q, want melious/glm-5.3-flash", in.Models.DemoVerifier)
		}
	})

	t.Run("enforces distinctDemoModel across qualified/unqualified IDs and preserves vision modality", func(t *testing.T) {
		// Unqualified vs qualified Ultra comparison treats identical models as equal.
		if got := distinctDemoModel("", "ultra/gemini-4-neon-high", "claude-sonnet-5-5-high", "gemini-4-carbon-high", "gemini-4-neon-high"); got != "claude-sonnet-5-5-high" {
			t.Fatalf("distinctDemoModel(qualified vs unqualified) = %q, want claude-sonnet-5-5-high", got)
		}

		// Under melious-reviews, overriding implementer to melious/glm-5.3-flash collides with demo_verifier;
		// demo_verifier must skip text-only melious/glm-5.3 and pick a distinct vision-capable model.
		modelsPath := filepath.Join(t.TempDir(), "models.json")
		saveTestModelsConfig(t, modelsPath, models.DefaultConfig(), 0)
		rt := devFlowRuntime{modelsFile: modelsPath, workerEnv: models.EnvProd}

		resolvedModels, resolvedMap, err := rt.resolveDevFlowModels(devFlowInput{
			Models: devFlowModels{
				Implementer: "melious/glm-5.3-flash",
			},
		}, "")
		if err != nil {
			t.Fatalf("resolveDevFlowModels: %v", err)
		}
		if sameCanonicalModel(resolvedModels.DemoVerifier, resolvedModels.Implementer) {
			t.Fatalf("expected distinct DemoVerifier from Implementer=%q, got %q", resolvedModels.Implementer, resolvedModels.DemoVerifier)
		}
		if !slices.Contains(resolvedMap[models.RoleDemoVerifier].InputModalities, models.ModalityImage) {
			t.Fatalf("expected vision-capable DemoVerifier, got %+v", resolvedMap[models.RoleDemoVerifier])
		}
		if resolvedModels.DemoVerifier == "melious/glm-5.3" {
			t.Fatal("DemoVerifier must never fall back to text-only melious/glm-5.3")
		}
	})

	t.Run("gracefully falls back to compiled all-ultra when models.json is missing", func(t *testing.T) {
		missingPath := filepath.Join(t.TempDir(), "does-not-exist", "models.json")
		rt := devFlowRuntime{modelsFile: missingPath, workerEnv: models.EnvProd}

		in, err := rt.resolveDevFlowInput(devFlowInput{IssueID: "SAC-604"}, "")
		if err != nil {
			t.Fatalf("resolveDevFlowInput (missing file): %v", err)
		}
		if in.Models.Planner != defaultPlanModel ||
			in.Models.PlanReviewer != defaultPlanReviewModel ||
			in.Models.Implementer != defaultImplModel ||
			in.Models.CodeReviewer != defaultCodeReviewModel ||
			in.Models.DemoVerifier != defaultPlanReviewModel {
			t.Fatalf("unexpected all-ultra fallback models: %+v", in.Models)
		}
	})

	t.Run("resolveExecutionModel bridges Wave 3 runner lookup cleanly", func(t *testing.T) {
		modelsPath := filepath.Join(t.TempDir(), "models.json")
		saveTestModelsConfig(t, modelsPath, models.DefaultConfig(), 0)
		rt := devFlowRuntime{modelsFile: modelsPath, workerEnv: models.EnvProd}

		ultraRM, err := rt.resolveExecutionModel(models.RoleImplementer, "gemini-4-neon-high")
		if err != nil {
			t.Fatalf("resolveExecutionModel(ultra): %v", err)
		}
		if ultraRM.Runner != models.RunnerAgy || ultraRM.Credential != models.CredentialAgy || ultraRM.ID != "ultra/gemini-4-neon-high" {
			t.Fatalf("unexpected ultra ResolvedModel: %+v", ultraRM)
		}

		meliousRM, err := rt.resolveExecutionModel(models.RoleCodeReviewer, "melious/glm-5.3")
		if err != nil {
			t.Fatalf("resolveExecutionModel(melious): %v", err)
		}
		if meliousRM.Runner != models.RunnerOpenCode || meliousRM.Credential != models.CredentialMelious || meliousRM.ID != "melious/glm-5.3" {
			t.Fatalf("unexpected melious ResolvedModel: %+v", meliousRM)
		}
	})
}

func TestDevFlowHotReloadModelsAcrossConsecutiveRuns(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := models.DefaultConfig()
	cfg.Envs[models.EnvProd] = models.EnvRouting{ActiveProfile: models.ProfileAllUltra}
	saved := saveTestModelsConfig(t, modelsPath, cfg, 0)

	var seenArchiverModels []string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			switch call.stage {
			case "archive-checkout":
				return microvm.Result{ID: "ws-arch-checkout", State: "completed"}, nil
			case "openspec-archive":
				seenArchiverModels = append(seenArchiverModels, call.req.Model)
				return microvm.Result{
					ID:     "ws-arch-agy",
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Archived"}),
				}, nil
			case "archive-push":
				return microvm.Result{ID: "ws-arch-push", State: "completed", Stdout: "HEAD_SHA=abc123\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}
	rt := devFlowRuntime{
		sandbox:    sb,
		prompts:    mustTestPrompts(t),
		modelsFile: modelsPath,
		workerEnv:  models.EnvProd,
		projects: map[string]linear.ProjectConfig{
			"hatchery-test": {Repo: "sachin/hatchery-test"},
		},
	}

	runArchive := func() {
		t.Helper()
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:        "SAC-610",
				Title:          "Hot reload check",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				WorkspaceJobID: "ws-base",
			},
		}
		if _, err := handleArchiveChange(ctx, devFlowInput{IssueID: "SAC-610", Repo: "sachin/hatchery-test"}, nil, rt); err != nil {
			t.Fatalf("handleArchiveChange: %v", err)
		}
	}

	// Run 1: all-ultra -> gemini-4-neon-high
	runArchive()

	// Mutate models.json on disk with zero service restart: override archiver to melious/glm-5.3.
	cfg.Envs[models.EnvProd] = models.EnvRouting{
		ActiveProfile: models.ProfileMeliousReviews,
		RoleOverrides: map[string]string{models.RoleArchiver: "melious/glm-5.3"},
	}
	saveTestModelsConfig(t, modelsPath, cfg, saved.Version)

	// Run 2 on the SAME devFlowRuntime immediately resolves the new model.
	runArchive()

	if !slices.Equal(seenArchiverModels, []string{"gemini-4-neon-high", "melious/glm-5.3"}) {
		t.Fatalf("seenArchiverModels = %v, want [gemini-4-neon-high melious/glm-5.3]", seenArchiverModels)
	}
}

func TestDevFlowWrappedDurableTaskHotReloadsModels(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := models.DefaultConfig()
	cfg.Envs[models.EnvProd] = models.EnvRouting{ActiveProfile: models.ProfileAllUltra}
	saved := saveTestModelsConfig(t, modelsPath, cfg, 0)

	var capturedCodeReviewModels []string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			switch call.stage {
			case "code-review":
				capturedCodeReviewModels = append(capturedCodeReviewModels, call.req.Model)
				return microvm.Result{ID: "ws-cr", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
			case "demo-run":
				return microvm.Result{ID: "ws-dr", State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{ID: "ws-dv", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}
	rt := devFlowRuntime{
		sandbox:    sb,
		forge:      func(_, _ string) (forge.Provider, error) { return &fakeForgeProvider{}, nil },
		prompts:    mustTestPrompts(t),
		modelsFile: modelsPath,
		workerEnv:  models.EnvProd,
	}
	wrapped := wrapResolvedDurableTask(rt, nil, handleCodeReview)

	invoke := func() {
		t.Helper()
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:        "SAC-611",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				WorkspaceJobID: "ws-impl",
			},
		}
		if _, err := wrapped(ctx, devFlowInput{IssueID: "SAC-611", Repo: "sachin/hatchery-test"}); err != nil {
			t.Fatalf("wrapped handleCodeReview: %v", err)
		}
	}

	invoke()
	cfg.Envs[models.EnvProd] = models.EnvRouting{ActiveProfile: models.ProfileMeliousReviews}
	saveTestModelsConfig(t, modelsPath, cfg, saved.Version)
	invoke()

	if !slices.Equal(capturedCodeReviewModels, []string{"claude-sonnet-5-5-high", "melious/glm-5.3"}) {
		t.Fatalf("capturedCodeReviewModels = %v, want [claude-sonnet-5-5-high melious/glm-5.3]", capturedCodeReviewModels)
	}
}

func TestDeployDevFlowInputHasNoHardcodedModels(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("deploy", "dev-flow-input.json"))
	if err != nil {
		t.Fatalf("read deploy/dev-flow-input.json: %v", err)
	}
	var in devFlowInput
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatalf("unmarshal deploy/dev-flow-input.json: %v", err)
	}
	if in.Models != (devFlowModels{}) {
		t.Fatalf("deploy/dev-flow-input.json must not hardcode models so manual triggers honor models.json; got %+v", in.Models)
	}
}

func decodePromptFromCommand(t *testing.T, cmd string) string {
	t.Helper()
	const marker = "printf '%s' '"
	_, rest, ok := strings.Cut(cmd, marker)
	if !ok {
		t.Fatalf("command missing base64 prompt payload:\n%s", cmd)
	}
	b64, _, ok := strings.Cut(rest, "'")
	if !ok {
		t.Fatalf("unterminated base64 prompt payload:\n%s", cmd)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode prompt base64: %v", err)
	}
	return string(raw)
}

func TestOpenCodeDispatchAndReadOnlyGuardrails(t *testing.T) {
	t.Run("routes melious/glm-5.3 reviews to opencode reviewer and ultra builders to agy", func(t *testing.T) {
		var calls []recordedSandboxCall
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				calls = append(calls, call)
				if call.stage == "implement" {
					return microvm.Result{
						ID:     "ws-impl",
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "implemented"}),
					}, nil
				}
				return microvm.Result{
					ID:    "ws-" + call.stage,
					State: "completed",
					Stdout: strings.Join([]string{
						`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_rev"}`,
						`{"type":"text","timestamp":1710000001000,"sessionID":"ses_rev","part":{"id":"p1","type":"text","text":"{\"verdict\":\"approve\",\"summary\":\"LGTM\"}"}}`,
						`{"type":"step_finish","timestamp":1710000001500,"sessionID":"ses_rev","part":{"id":"p2","type":"step-finish","reason":"stop","tokens":{"input":100,"output":20}}}`,
					}, "\n"),
				}, nil
			},
		}
		rt := devFlowRuntime{sandbox: sb, prompts: mustTestPrompts(t)}
		ctx := &fakeDurableContext{}
		st := &devFlowState{IssueID: "SAC-442", Repo: "sachin/hatchery-test"}

		for _, stage := range []string{"proposal-review", "code-review"} {
			_, out, err := runAgyStepWithAuthEscalation(ctx, rt, devFlowInput{IssueID: "SAC-442"}, st, agyStepSpec{
				Stage:      stage,
				Cycle:      1,
				Model:      "melious/glm-5.3",
				Mode:       agyModePlan,
				Prompt:     "Review changes for " + stage,
				JSONSchema: reviewVerdictSchema,
			})
			if err != nil {
				t.Fatalf("%s failed: %v", stage, err)
			}
			verdict, err := parseAgyReviewVerdict(out)
			if err != nil || verdict.Verdict != "approve" {
				t.Fatalf("%s verdict = (%+v, %v)", stage, verdict, err)
			}
		}

		// Builder step with qualified ultra/* model must dispatch agy with CredentialAgy and stripped slug.
		if _, _, err := runAgyStepWithAuthEscalation(ctx, rt, devFlowInput{IssueID: "SAC-442"}, st, agyStepSpec{
			Stage:  "implement",
			Cycle:  1,
			Model:  "ultra/gemini-4-neon-high",
			Mode:   agyModeAuto,
			Prompt: "Implement feature",
		}); err != nil {
			t.Fatalf("implement failed: %v", err)
		}

		if len(calls) != 3 {
			t.Fatalf("captured %d calls, want 3", len(calls))
		}
		for i, wantStage := range []string{"proposal-review", "code-review"} {
			call := calls[i]
			if call.stage != wantStage {
				t.Fatalf("call[%d].stage = %q, want %q", i, call.stage, wantStage)
			}
			if call.req.Model != "melious/glm-5.3" {
				t.Fatalf("%s req.Model = %q, want melious/glm-5.3", wantStage, call.req.Model)
			}
			if !slices.Equal(call.req.Credentials, []string{microvm.CredentialMelious}) {
				t.Fatalf("%s req.Credentials = %v, want [%s]", wantStage, call.req.Credentials, microvm.CredentialMelious)
			}
			for _, wantFrag := range []string{
				"run --standalone --format json --auto --archived",
				"--agent reviewer",
				`--model "$HATCHERY_MODEL"`,
				`opencode "$@" "$(cat "$prompt_file")"`,
				"read-only reviewer step mutated tracked workspace files",
			} {
				if !strings.Contains(call.req.Command, wantFrag) {
					t.Fatalf("%s command missing %q:\n%s", wantStage, wantFrag, call.req.Command)
				}
			}
			promptText := decodePromptFromCommand(t, call.req.Command)
			if !strings.Contains(promptText, "## Required JSON Output Contract") || !strings.Contains(promptText, reviewVerdictSchema) {
				t.Fatalf("%s prompt missing strict JSON schema contract:\n%s", wantStage, promptText)
			}
		}

		implCall := calls[2]
		if implCall.req.Model != "gemini-4-neon-high" {
			t.Fatalf("implement req.Model = %q, want stripped slug gemini-4-neon-high", implCall.req.Model)
		}
		if !slices.Equal(implCall.req.Credentials, []string{microvm.CredentialAgy}) {
			t.Fatalf("implement req.Credentials = %v, want [%s]", implCall.req.Credentials, microvm.CredentialAgy)
		}
		if !strings.Contains(implCall.req.Command, "--output-format stream-json") || !strings.Contains(implCall.req.Command, `agy "$@"`) {
			t.Fatalf("implement command should invoke agy:\n%s", implCall.req.Command)
		}
		if strings.Contains(implCall.req.Command, "opencode") || strings.Contains(implCall.req.Command, "--agent reviewer") {
			t.Fatalf("implement command must not invoke opencode or reviewer agent:\n%s", implCall.req.Command)
		}
	})

	t.Run("read-only reviewer shell guard rejects tracked file mutation", func(t *testing.T) {
		repoDir := t.TempDir()
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repoDir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		runGit("init")
		runGit("config", "user.name", "Test")
		runGit("config", "user.email", "test@example.com")
		tracked := filepath.Join(repoDir, "tracked.txt")
		if err := os.WriteFile(tracked, []byte("original\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runGit("add", "tracked.txt")
		runGit("commit", "-m", "init")

		binDir := t.TempDir()
		fakeOpenCode := filepath.Join(binDir, "opencode")
		if err := os.WriteFile(fakeOpenCode, []byte("#!/bin/sh\necho '{\"type\":\"step_start\",\"sessionID\":\"ses_1\",\"timestamp\":1}'\n"), 0700); err != nil {
			t.Fatal(err)
		}

		reviewCmd := buildOpenCodeCommand("inspect repo", agyModePlan, reviewVerdictSchema)
		if strings.Contains(reviewCmd, "cksum") || !strings.Contains(reviewCmd, "git hash-object --stdin") {
			t.Fatalf("read-only guard should use git hash-object --stdin instead of cksum:\n%s", reviewCmd)
		}
		execShell := func(extraEnv []string) ([]byte, error) {
			c := exec.Command("sh", "-c", reviewCmd)
			c.Dir = repoDir
			c.Env = append(os.Environ(), append([]string{"PATH=" + binDir + ":" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir()}, extraEnv...)...)
			return c.CombinedOutput()
		}

		if out, err := execShell(nil); err != nil {
			t.Fatalf("clean read-only review failed: %v\n%s", err, out)
		}

		// Now make fake opencode mutate tracked.txt; guard must reject it.
		if err := os.WriteFile(fakeOpenCode, []byte("#!/bin/sh\necho mutated >> tracked.txt\n"), 0700); err != nil {
			t.Fatal(err)
		}
		out, err := execShell(nil)
		if err == nil {
			t.Fatalf("expected read-only guard to reject tracked file mutation, output:\n%s", out)
		}
		if !strings.Contains(string(out), "read-only reviewer step mutated tracked workspace files") {
			t.Fatalf("unexpected error output:\n%s", out)
		}
	})
}

func TestParseOpenCodeOutputAndVerdicts(t *testing.T) {
	t.Run("plain JSON verdict from multi-turn opencode NDJSON", func(t *testing.T) {
		ndjson := strings.Join([]string{
			`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_plain_1"}`,
			`{"type":"tool_use","timestamp":1710000000500,"sessionID":"ses_plain_1","part":{"id":"prt_t1","type":"tool","callID":"call_1","tool":"read","state":{"status":"completed","input":{"filePath":"devflow_agy.go"},"output":"package main","time":{"start":1710000000200,"end":1710000000500}}}}`,
			`{"type":"text","timestamp":1710000000800,"sessionID":"ses_plain_1","part":{"id":"prt_1","type":"text","text":"Checking implementation..."}}`,
			`{"type":"step_finish","timestamp":1710000001000,"sessionID":"ses_plain_1","part":{"id":"prt_f1","type":"step-finish","reason":"tool-calls","tokens":{"input":500,"output":30,"reasoning":10,"cache":{"read":100,"write":0}}}}`,
			`{"type":"step_start","timestamp":1710000001100,"sessionID":"ses_plain_1"}`,
			`{"type":"text","timestamp":1710000002000,"sessionID":"ses_plain_1","part":{"id":"prt_2","type":"text","text":"{\"verdict\":\"approve\",\"summary\":\"Clean implementation\"}"}}`,
			`{"type":"step_finish","timestamp":1710000002500,"sessionID":"ses_plain_1","part":{"id":"prt_f2","type":"step-finish","reason":"stop","tokens":{"input":600,"output":40,"reasoning":15,"cache":{"read":200,"write":0}}}}`,
		}, "\n")

		out, err := parseAgyOutput(ndjson)
		if err != nil {
			t.Fatalf("parseAgyOutput: %v", err)
		}
		if out.ConversationID != "ses_plain_1" || out.Status != "SUCCESS" || out.NumTurns != 2 || out.FinishedReason != "stop" {
			t.Fatalf("unexpected opencode output envelope: %+v", out)
		}
		if out.DurationSeconds != 2.5 {
			t.Fatalf("DurationSeconds = %v, want 2.5", out.DurationSeconds)
		}
		if out.Usage == nil || out.Usage.InputTokens != 1100 || out.Usage.OutputTokens != 70 || out.Usage.ThinkingTokens != 25 || out.Usage.CacheReadTokens != 300 {
			t.Fatalf("unexpected Usage: %+v", out.Usage)
		}
		verdict, err := parseAgyReviewVerdict(out)
		if err != nil || verdict.Verdict != "approve" || verdict.Summary != "Clean implementation" {
			t.Fatalf("parseAgyReviewVerdict = (%+v, %v)", verdict, err)
		}
	})

	t.Run("fenced json verdict with leading and trailing prose", func(t *testing.T) {
		respText := "I audited the diff carefully. Here is my verdict:\n\n```json\n{\n  \"verdict\": \"revise\",\n  \"summary\": \"Nil dereference in handler\",\n  \"findings\": [\n    {\"category\": \"correctness\", \"severity\": \"high\", \"path\": \"devflow_agy.go\", \"line\": 42, \"title\": \"Guard nil state\", \"message\": \"Check state != nil before dereferencing\"}\n  ]\n}\n```\n\nPlease fix before re-running review."
		textEvent := mustJSON(t, map[string]any{
			"type":      "text",
			"timestamp": 1710000001000,
			"sessionID": "ses_fenced_1",
			"part": map[string]any{
				"id":   "prt_1",
				"type": "text",
				"text": respText,
			},
		})
		ndjson := strings.Join([]string{
			`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_fenced_1"}`,
			textEvent,
			`{"type":"step_finish","timestamp":1710000002000,"sessionID":"ses_fenced_1","part":{"id":"prt_2","type":"step-finish","reason":"stop","tokens":{"input":200,"output":80}}}`,
		}, "\n")

		out, err := parseAgyOutput(ndjson)
		if err != nil {
			t.Fatalf("parseAgyOutput: %v", err)
		}
		verdict, err := parseAgyReviewVerdict(out)
		if err != nil {
			t.Fatalf("parseAgyReviewVerdict: %v", err)
		}
		if verdict.Verdict != "revise" || verdict.Summary != "Nil dereference in handler" || len(verdict.Findings) != 1 {
			t.Fatalf("unexpected fenced verdict: %+v", verdict)
		}
		if verdict.Findings[0].Path != "devflow_agy.go" || verdict.Findings[0].Line != 42 {
			t.Fatalf("unexpected finding: %+v", verdict.Findings[0])
		}
	})

	t.Run("unfenced multi-line JSON object surrounded by explanation prose", func(t *testing.T) {
		raw := "Note: ignore {non-json braces} above.\n{\n  \"verdict\": \"revise\",\n  \"summary\": \"Missing edge-case test\",\n  \"issues\": [\"Add 401 auth test\"]\n}\nLet me know once addressed."
		verdict, err := parseAgyReviewVerdict(agyJSONOutput{Response: raw})
		if err != nil {
			t.Fatalf("parseAgyReviewVerdict: %v", err)
		}
		if verdict.Verdict != "revise" || verdict.Summary != "Missing edge-case test" || !slices.Equal(verdict.Issues, []string{"Add 401 auth test"}) {
			t.Fatalf("unexpected prose-wrapped verdict: %+v", verdict)
		}
	})

	t.Run("opencode error turn returns ERROR status and formatted message", func(t *testing.T) {
		ndjson := `{"type":"error","timestamp":1710000000500,"sessionID":"ses_err_1","error":{"name":"APIError","data":{"message":"401 Unauthorized: invalid API key"}}}`
		out, err := parseAgyOutput(ndjson)
		if err != nil {
			t.Fatalf("parseAgyOutput(error): %v", err)
		}
		if out.ConversationID != "ses_err_1" || out.Status != "ERROR" || !strings.Contains(out.Error, "401 Unauthorized") {
			t.Fatalf("unexpected opencode error output: %+v", out)
		}
	})

	t.Run("classifyAgentAttemptOutcome surfaces parsed runner error and sanitized stderr on non-zero exit", func(t *testing.T) {
		exitCode := 1
		runErr := errors.New("guest run exited with status 1")
		_, authFail, err := classifyAgentAttemptOutcome(
			models.RunnerOpenCode,
			"feedback-triage",
			[]string{microvm.CredentialMelious},
			microvm.Result{ExitStatus: &exitCode},
			"",
			"/bin/sh: warning",
			agyJSONOutput{
				Status: "ERROR",
				Error:  "unknown: Cancelled a request for input this run cannot answer: Web Search",
			},
			runErr,
			nil,
		)
		if authFail != stepAuthFailureNone {
			t.Fatalf("authFail = %v, want none", authFail)
		}
		if !errors.Is(err, runErr) {
			t.Fatalf("expected wrapped runErr, got: %v", err)
		}
		if !strings.Contains(err.Error(), "Cancelled a request for input this run cannot answer: Web Search") {
			t.Fatalf("expected parsed error detail in message, got: %v", err)
		}

		// Falls back to sanitized stderr when parsed.Error is empty.
		_, _, stderrErr := classifyAgentAttemptOutcome(
			models.RunnerOpenCode,
			"feedback-triage",
			[]string{microvm.CredentialMelious},
			microvm.Result{ExitStatus: &exitCode},
			"",
			"fatal: Authorization: Bearer secret-token-1234567890",
			agyJSONOutput{},
			runErr,
			errors.New("empty stdout"),
		)
		if !errors.Is(stderrErr, runErr) {
			t.Fatalf("expected wrapped runErr, got: %v", stderrErr)
		}
		if !strings.Contains(stderrErr.Error(), "stderr:") || strings.Contains(stderrErr.Error(), "secret-token-1234567890") {
			t.Fatalf("expected sanitized stderr detail, got: %v", stderrErr)
		}
	})
}

func TestMeliousAuthErrorDetectionVsAgyOAuthEscalation(t *testing.T) {
	t.Run("isMeliousAuthErrorMessage distinguishes auth errors from ordinary failures", func(t *testing.T) {
		for _, msg := range []string{
			"APIError: 401 Unauthorized",
			"AI_APICallError: 403 Forbidden",
			"HTTP status 401 from https://api.melious.ai/v1/chat/completions",
			"Invalid API key provided",
			"melious credential not found in macOS Keychain (tried service=hatchery-melious)",
			"requested sandbox credential is not configured: melious-api-key",
		} {
			if !isMeliousAuthErrorMessage(msg) {
				t.Fatalf("expected isMeliousAuthErrorMessage(%q) == true", msg)
			}
		}
		for _, msg := range []string{
			"devflow.go:401: undefined: missingSymbol",
			"expected status 403 got 200 in unit test",
			"compilation failed: exit status 1",
		} {
			if isMeliousAuthErrorMessage(msg) {
				t.Fatalf("expected isMeliousAuthErrorMessage(%q) == false", msg)
			}
		}
	})

	t.Run("Melious 401 fails fast without WaitForHuman and escalates with Melious guidance with WaitForHuman", func(t *testing.T) {
		melious401Stdout := `{"type":"error","timestamp":1710000000500,"sessionID":"ses_401","error":{"name":"APIError","data":{"message":"401 Unauthorized: invalid api key"}}}`
		attempts := 0
		sb := &fakeSandboxRunner{
			runFn: func(_ recordedSandboxCall) (microvm.Result, error) {
				attempts++
				if attempts == 1 {
					return microvm.Result{ID: "ws-401", State: "completed", Stdout: melious401Stdout}, nil
				}
				return microvm.Result{
					ID:    "ws-ok",
					State: "completed",
					Stdout: strings.Join([]string{
						`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_ok"}`,
						`{"type":"text","timestamp":1710000001000,"sessionID":"ses_ok","part":{"id":"p1","type":"text","text":"{\"verdict\":\"approve\",\"summary\":\"ok\"}"}}`,
						`{"type":"step_finish","timestamp":1710000001500,"sessionID":"ses_ok","part":{"id":"p2","type":"step-finish","reason":"stop"}}`,
					}, "\n"),
				}, nil
			},
		}
		lin := &fakeLinearClient{}
		rt := devFlowRuntime{sandbox: sb, linear: lin, prompts: mustTestPrompts(t)}

		// Without WaitForHuman: fails immediately with Melious guidance (not agy sync script).
		_, _, err := runAgyStepWithAuthEscalation(&fakeDurableContext{}, rt, devFlowInput{
			IssueID:      "SAC-442",
			WaitForHuman: false,
		}, &devFlowState{IssueID: "SAC-442"}, agyStepSpec{
			Stage: "code-review",
			Cycle: 1,
			Model: "melious/glm-5.3",
			Mode:  agyModePlan,
		})
		if err == nil {
			t.Fatal("expected Melious auth failure error")
		}
		if !strings.Contains(err.Error(), "/etc/hatchery/melious-api-key") ||
			!strings.Contains(err.Error(), "hatchery-runner.service") ||
			!strings.Contains(err.Error(), "hatchery-melious") {
			t.Fatalf("expected actionable Melious guidance in error, got: %v", err)
		}
		if strings.Contains(err.Error(), "sync-agy-oauth.sh") {
			t.Fatalf("Melious auth error must not mention agy OAuth script: %v", err)
		}

		// With WaitForHuman: escalates to Linear with meliousAuthEscalationComment, then retries and succeeds.
		attempts = 0
		gateCtx := &fakeDurableContext{
			waitResults: []humanGateResponse{{Action: "resume"}},
		}
		st := &devFlowState{IssueID: "SAC-442"}
		_, out, err := runAgyStepWithAuthEscalation(gateCtx, rt, devFlowInput{
			IssueID:      "SAC-442",
			WaitForHuman: true,
		}, st, agyStepSpec{
			Stage:        "code-review",
			Cycle:        1,
			Model:        "melious/glm-5.3",
			Mode:         agyModePlan,
			RestoreState: "In Progress",
		})
		if err != nil || out.Status != "SUCCESS" {
			t.Fatalf("expected Melious auth escalation recovery, got (%+v, %v)", out, err)
		}
		if len(lin.moves) < 2 || lin.moves[0].state != "Needs Human" {
			t.Fatalf("expected Needs Human escalation move, got %+v", lin.moves)
		}
		if !strings.Contains(lin.moves[0].comment.Body, "/etc/hatchery/melious-api-key") ||
			!strings.Contains(lin.moves[0].comment.Body, "hatchery-melious") {
			t.Fatalf("unexpected Melious escalation comment:\n%s", lin.moves[0].comment.Body)
		}
		if strings.Contains(lin.moves[0].comment.Body, "sync-agy-oauth.sh") {
			t.Fatalf("Melious escalation comment must not cite agy OAuth script:\n%s", lin.moves[0].comment.Body)
		}
	})

	t.Run("agy OAuth expiry still escalates with agy sync-agy-oauth.sh guidance", func(t *testing.T) {
		lin := &fakeLinearClient{}
		attempts := 0
		sb := &fakeSandboxRunner{
			runFn: func(_ recordedSandboxCall) (microvm.Result, error) {
				attempts++
				if attempts == 1 {
					return microvm.Result{
						ID:     "ws-agy-auth",
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "ERROR", Error: "authentication failed or timed out"}),
					}, nil
				}
				return microvm.Result{
					ID:     "ws-agy-ok",
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"}),
				}, nil
			},
		}
		rt := devFlowRuntime{sandbox: sb, linear: lin, prompts: mustTestPrompts(t)}
		gateCtx := &fakeDurableContext{
			waitResults: []humanGateResponse{{Action: "resume"}},
		}
		_, out, err := runAgyStepWithAuthEscalation(gateCtx, rt, devFlowInput{
			IssueID:      "SAC-442",
			WaitForHuman: true,
		}, &devFlowState{IssueID: "SAC-442"}, agyStepSpec{
			Stage:        "implement",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         agyModeAuto,
			RestoreState: "In Progress",
		})
		if err != nil || out.Status != "SUCCESS" {
			t.Fatalf("expected agy auth recovery, got (%+v, %v)", out, err)
		}
		if len(lin.moves) == 0 || !strings.Contains(lin.moves[0].comment.Body, "./deploy/sync-agy-oauth.sh") {
			t.Fatalf("expected agy OAuth escalation comment, got %+v", lin.moves)
		}
		if strings.Contains(lin.moves[0].comment.Body, "melious-api-key") {
			t.Fatalf("agy escalation comment must not mention Melious:\n%s", lin.moves[0].comment.Body)
		}
	})
}

func TestParseReviewVerdictInvalidJSONEscapesAndOpenCodeContract(t *testing.T) {
	t.Run("prose with unmatched quote followed by verdict line with invalid and valid escapes", func(t *testing.T) {
		raw := "All three review passes completed; summarizing the \"synthesis before emitting JSON:\n" +
			`{"verdict":"approve","summary":"Looks good\nChecked \"strict\" rules \\ kept \u003cok\u003e","findings":[{"category":"testing","severity":"low","path":"math_test.go","line":42,"title":"Regex note","message":"Quoted go test -run positive_\[0,10\]_lo-1 with pattern \d+ and path \users\foo plus \"quoted\" and \\literal\nline2 \u003ctag\u003e"}]}`
		verdict, err := parseReviewVerdict(raw)
		if err != nil {
			t.Fatalf("parseReviewVerdict failed: %v", err)
		}
		if verdict.Verdict != "approve" {
			t.Fatalf("verdict = %q, want approve", verdict.Verdict)
		}
		wantSummary := "Looks good\nChecked \"strict\" rules \\ kept <ok>"
		if verdict.Summary != wantSummary {
			t.Fatalf("summary = %q, want %q", verdict.Summary, wantSummary)
		}
		if len(verdict.Findings) != 1 {
			t.Fatalf("len(findings) = %d, want 1", len(verdict.Findings))
		}
		wantMsg := "Quoted go test -run positive_\\[0,10\\]_lo-1 with pattern \\d+ and path \\users\foo plus \"quoted\" and \\literal\nline2 <tag>"
		if verdict.Findings[0].Message != wantMsg {
			t.Fatalf("finding message = %q, want %q", verdict.Findings[0].Message, wantMsg)
		}
	})

	t.Run("multi-line pretty-printed embedded JSON with invalid regex escapes surrounded by prose", func(t *testing.T) {
		raw := "Reviewer notes with an unmatched \" quote and {non-json brace} before the object:\n" +
			"{\n" +
			"  \"verdict\": \"revise\",\n" +
			"  \"summary\": \"Tighten regex \\s+ and \\w+ checks\",\n" +
			"  \"findings\": [\n" +
			"    {\n" +
			"      \"category\": \"correctness\",\n" +
			"      \"severity\": \"medium\",\n" +
			"      \"path\": \"parser.go\",\n" +
			"      \"line\": 18,\n" +
			"      \"message\": \"Handle positive_\\[0,10\\]_lo-1 and \\$var\\.\"\n" +
			"    }\n" +
			"  ]\n" +
			"}\n" +
			"Trailing commentary after the JSON object.\n"

		verdict, err := parseReviewVerdict(raw)
		if err != nil {
			t.Fatalf("parseReviewVerdict embedded failed: %v", err)
		}
		if verdict.Verdict != "revise" {
			t.Fatalf("verdict = %q, want revise", verdict.Verdict)
		}
		if verdict.Summary != `Tighten regex \s+ and \w+ checks` {
			t.Fatalf("summary = %q", verdict.Summary)
		}
		if len(verdict.Findings) != 1 || verdict.Findings[0].Message != `Handle positive_\[0,10\]_lo-1 and \$var\.` {
			t.Fatalf("unexpected findings: %+v", verdict.Findings)
		}
	})

	t.Run("fenced json block with invalid escapes", func(t *testing.T) {
		directFenced := "```json\n" +
			"{\n" +
			"  \"verdict\": \"approve\",\n" +
			"  \"summary\": \"Regex positive_\\[0,10\\]_lo-1 and \\d+ verified\"\n" +
			"}\n" +
			"```"
		verdict, err := parseReviewVerdict(directFenced)
		if err != nil {
			t.Fatalf("parseReviewVerdict direct fenced failed: %v", err)
		}
		if verdict.Verdict != "approve" || verdict.Summary != `Regex positive_\[0,10\]_lo-1 and \d+ verified` {
			t.Fatalf("unexpected direct fenced verdict: %+v", verdict)
		}

		proseFenced := "Here is my \"verdict:\n```json\n" +
			"{\"verdict\":\"revise\",\"summary\":\"Fix \\+ and \\' escapes in \\u12zz\"}\n" +
			"```\nDone."
		verdict, err = parseReviewVerdict(proseFenced)
		if err != nil {
			t.Fatalf("parseReviewVerdict prose fenced failed: %v", err)
		}
		if verdict.Verdict != "revise" || verdict.Summary != `Fix \+ and \' escapes in \u12zz` {
			t.Fatalf("unexpected prose fenced verdict: %+v", verdict)
		}
	})

	t.Run("repairInvalidJSONStringEscapes handles edge cases", func(t *testing.T) {
		valid := `{"a":"\"\\\/\b\f\n\r\t\u003c\\["}`
		if got := repairInvalidJSONStringEscapes(valid); got != valid {
			t.Fatalf("valid JSON modified: got %q, want %q", got, valid)
		}
		if got := repairInvalidJSONStringEscapes(`{"a":"trailing\`); got != `{"a":"trailing\\` {
			t.Fatalf("trailing backslash = %q", got)
		}
		if got := repairInvalidJSONStringEscapes(`{"a":"short\u12"}`); got != `{"a":"short\\u12"}` {
			t.Fatalf("short unicode escape = %q", got)
		}
	})

	t.Run("appendOpenCodeJSONContract instructs double-escaping backslashes", func(t *testing.T) {
		got := appendOpenCodeJSONContract("Review the diff.", reviewVerdictSchema)
		wantLine := "Escape every literal backslash inside JSON string values as \\\\ (for example, write \\\\[ and \\\\d, never \\[ or \\d)."
		if !strings.Contains(got, wantLine) {
			t.Fatalf("expected OpenCode contract to contain %q, got:\n%s", wantLine, got)
		}
	})
}

func TestDevFlowIntake_UIDesignWiring(t *testing.T) {
	iosDesign := linear.UIDesignConfig{
		Enabled:           true,
		Platform:          linear.UIPlatformIOS,
		Provider:          linear.UIProviderMobbin,
		DesignSystemPath:  "docs/design-system.md",
		ScreensPath:       "docs/screens.md",
		MobbinCollections: []string{"Polestr UI & Motion References"},
		MockupViewport:    linear.DefaultMockupViewport,
	}

	makeRuntime := func() devFlowRuntime {
		return devFlowRuntime{
			sandbox: &fakeSandboxRunner{},
			linear:  &fakeLinearClient{},
			projects: map[string]linear.ProjectConfig{
				"polestr": {
					Repo:     "sachin/polestr",
					UIDesign: iosDesign,
				},
				"hatchery-test": {
					Repo: "sachin/hatchery-test",
				},
			},
		}
	}

	t.Run("fallback to project registry when input ui_design is omitted", func(t *testing.T) {
		rt := makeRuntime()
		st, err := handleIntake(&fakeDurableContext{}, devFlowInput{
			IssueID:   "SAC-406",
			Title:     "iOS design wiring",
			Repo:      "sachin/polestr",
			GitRemote: "https://forgejo.local/sachin/polestr.git",
		}, rt)
		if err != nil {
			t.Fatalf("handleIntake: %v", err)
		}
		if !st.HasIOSMobbinUIDesign() {
			t.Fatalf("expected st.HasIOSMobbinUIDesign() == true, got state.UIDesign=%+v", st.UIDesign)
		}
		if st.UIDesign.DesignSystemPath != "docs/design-system.md" ||
			st.UIDesign.ScreensPath != "docs/screens.md" ||
			!slices.Equal(st.UIDesign.MobbinCollections, iosDesign.MobbinCollections) ||
			st.UIDesign.EffectiveViewport() != linear.DefaultMockupViewport {
			t.Fatalf("unexpected resolved state.UIDesign: %+v", st.UIDesign)
		}
	})

	t.Run("explicit input ui_design overrides registry including provider none", func(t *testing.T) {
		rt := makeRuntime()
		st, err := handleIntake(&fakeDurableContext{}, devFlowInput{
			IssueID:   "SAC-406",
			Title:     "Override ui_design to none",
			Repo:      "sachin/polestr",
			GitRemote: "https://forgejo.local/sachin/polestr.git",
			UIDesign: linear.UIDesignConfig{
				Enabled:  false,
				Platform: linear.UIPlatformIOS,
				Provider: linear.UIProviderNone,
			},
		}, rt)
		if err != nil {
			t.Fatalf("handleIntake: %v", err)
		}
		if st.HasIOSMobbinUIDesign() || st.UIDesign.Provider != linear.UIProviderNone {
			t.Fatalf("expected explicit provider=none override, got %+v", st.UIDesign)
		}

		explicitCustom := linear.UIDesignConfig{
			Enabled:        true,
			Platform:       linear.UIPlatformIOS,
			Provider:       linear.UIProviderMobbin,
			MockupViewport: "430x932",
		}
		stCustom, err := handleIntake(&fakeDurableContext{}, devFlowInput{
			IssueID:   "SAC-406",
			Title:     "Explicit iOS ui_design on unlisted repo",
			Repo:      "sachin/custom-ios",
			GitRemote: "https://forgejo.local/sachin/custom-ios.git",
			UIDesign:  explicitCustom,
		}, rt)
		if err != nil {
			t.Fatalf("handleIntake custom: %v", err)
		}
		if !stCustom.HasIOSMobbinUIDesign() || stCustom.UIDesign.EffectiveViewport() != "430x932" {
			t.Fatalf("unexpected custom state.UIDesign: %+v", stCustom.UIDesign)
		}
	})

	t.Run("non-iOS project leaves UIDesign empty and omitted in JSON", func(t *testing.T) {
		rt := makeRuntime()
		st, err := handleIntake(&fakeDurableContext{}, devFlowInput{
			IssueID:   "SAC-406",
			Title:     "Non-iOS backend ticket",
			Repo:      "sachin/hatchery-test",
			GitRemote: "https://forgejo.local/sachin/hatchery-test.git",
		}, rt)
		if err != nil {
			t.Fatalf("handleIntake: %v", err)
		}
		if st.HasIOSMobbinUIDesign() {
			t.Fatalf("expected non-iOS HasIOSMobbinUIDesign() == false, got %+v", st.UIDesign)
		}
		rawState, err := json.Marshal(st)
		if err != nil {
			t.Fatalf("marshal devFlowState: %v", err)
		}
		if strings.Contains(string(rawState), `"ui_design"`) {
			t.Fatalf("expected zero devFlowState.UIDesign to omit ui_design JSON key, got %s", rawState)
		}
	})
}

func TestDevFlow_PlanningRootfsImageSelectionAndPropagation(t *testing.T) {
	t.Run("planningRootfsImage resolves by project type and env override", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_PLANNING_IMAGE", "")

		iosMacState := devFlowState{
			CodeRunner:  "macos",
			RootfsImage: "ignored-on-macos-0123456789abcdef.ext4",
			UIDesign: linear.UIDesignConfig{
				Enabled:  true,
				Platform: linear.UIPlatformIOS,
				Provider: linear.UIProviderMobbin,
			},
		}
		if got := iosMacState.effectiveRootfsImage(); got != "" {
			t.Fatalf("effectiveRootfsImage on macos = %q, want empty", got)
		}
		if got := iosMacState.planningRootfsImage(); got != defaultIOSPlanningImage {
			t.Fatalf("planningRootfsImage on iOS Mobbin macos = %q, want %q", got, defaultIOSPlanningImage)
		}

		t.Setenv("HATCHERY_IOS_PLANNING_IMAGE", "custom-ios-plan-v2.ext4")
		if got := iosMacState.planningRootfsImage(); got != "custom-ios-plan-v2.ext4" {
			t.Fatalf("planningRootfsImage with env override = %q, want custom-ios-plan-v2.ext4", got)
		}

		nonUIMacState := devFlowState{
			CodeRunner: "macos",
		}
		if got := nonUIMacState.planningRootfsImage(); got != "" {
			t.Fatalf("planningRootfsImage on non-UI macos = %q, want empty", got)
		}

		nonIOSState := devFlowState{
			CodeRunner: "firecracker",
			UIDesign: linear.UIDesignConfig{
				Enabled:  false,
				Platform: "web",
				Provider: linear.UIProviderNone,
			},
		}
		if got := nonIOSState.planningRootfsImage(); got != "" {
			t.Fatalf("planningRootfsImage on non-iOS without custom rootfs = %q, want empty", got)
		}

		firecrackerCustom := devFlowState{
			CodeRunner:  "firecracker",
			RootfsImage: "sachin-app-0123456789abcdef.ext4",
			UIDesign: linear.UIDesignConfig{
				Enabled:  true,
				Platform: linear.UIPlatformIOS,
				Provider: linear.UIProviderMobbin,
			},
		}
		if got := firecrackerCustom.planningRootfsImage(); got != "sachin-app-0123456789abcdef.ext4" {
			t.Fatalf("planningRootfsImage with explicit effectiveRootfsImage = %q, want project image", got)
		}
	})

	t.Run("Firecracker planning stages pass planningRootfsImage on iOS Mobbin macos project", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_PLANNING_IMAGE", "")

		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "propose", "design", "specs-tasks", "plan-demo":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"}),
					}, nil
				case "proposal-review", "design-review", "specs-tasks-review":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"looks good"}`)}),
					}, nil
				case "push-proposal", "push-design":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: "HEAD_SHA=abc123\nHAS_VISUAL_BUNDLE=true\n",
					}, nil
				case "proposal-design-bundle", "design-design-bundle":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: "VISUAL_BUNDLE_EMPTY=true\n",
					}, nil
				default:
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=abc123\n"}, nil
				}
			},
		}
		provider := &fakeForgeProvider{}
		rt := devFlowRuntime{
			sandbox: sb,
			forge:   func(_, _ string) (forge.Provider, error) { return provider, nil },
			prompts: mustTestPrompts(t),
		}
		in := devFlowInput{
			IssueID:      "SAC-411",
			Title:        "iOS planning image propagation",
			Repo:         "sachin/polestr",
			GitProvider:  "forgejo",
			GitRemote:    "https://forgejo.local/sachin/polestr.git",
			CodeRunner:   "macos",
			SkipLinear:   true,
			WaitForHuman: false,
			UIDesign: linear.UIDesignConfig{
				Enabled:  true,
				Platform: linear.UIPlatformIOS,
				Provider: linear.UIProviderMobbin,
			},
		}
		state := devFlowState{
			IssueID:        in.IssueID,
			Title:          in.Title,
			Repo:           in.Repo,
			GitProvider:    in.GitProvider,
			GitRemote:      in.GitRemote,
			BaseBranch:     "main",
			CodeRunner:     "macos",
			SkipLinear:     true,
			WorkspaceJobID: "job-intake",
			UIDesign:       in.UIDesign,
		}

		ctx := &fakeDurableContext{}
		var err error
		state, err = runProposeAndReview(ctx, rt, in, state)
		if err != nil {
			t.Fatalf("runProposeAndReview: %v", err)
		}
		state, err = runDesignAndReview(ctx, rt, in, state)
		if err != nil {
			t.Fatalf("runDesignAndReview: %v", err)
		}
		state, err = runSpecsAndTasks(ctx, rt, in, state)
		if err != nil {
			t.Fatalf("runSpecsAndTasks: %v", err)
		}
		ctx.parentState = state
		if _, err := handlePlanDemo(ctx, in, nil, rt); err != nil {
			t.Fatalf("handlePlanDemo: %v", err)
		}

		seen := make(map[string]bool)
		for _, call := range sb.calls {
			seen[call.stage] = true
			if call.req.Image != defaultIOSPlanningImage {
				t.Errorf("stage %q Image = %q, want %q", call.stage, call.req.Image, defaultIOSPlanningImage)
			}
		}
		for _, wantStage := range []string{
			"openspec-bootstrap",
			"propose",
			"proposal-review",
			"push-proposal",
			"proposal-design-bundle",
			"design-sync-base",
			"design",
			"design-review",
			"push-design",
			"design-design-bundle",
			"specs-sync-base",
			"specs-tasks",
			"openspec-validate",
			"specs-tasks-review",
			"plan-demo",
			"demo-plan-validate",
		} {
			if !seen[wantStage] {
				t.Errorf("expected planning stage %q to run", wantStage)
			}
		}
	})
}

func TestParseReviewVerdict_ProseFallbackWithoutReCallingLLM(t *testing.T) {
	t.Parallel()

	sac350Prose := "All three review passes are complete. Synthesizing the coordinated verdict now — deduplicating the overlapping UI-test findings, merging my first-hand confirmation of the medium defect with the quality agent's report, and folding the security and OpenSpec passes into the final result.\n\n" +
		"Key synthesis: OpenSpec compliance is fully green (16/16 tasks verified, all 23 spec scenarios implemented and tested, `openspec validate sac-350 --strict` passes, change active, all 5 design decisions followed); security is a pass with only low-severity hardening notes; code quality found one genuine medium correctness defect (confirmed first-hand in `POSAMovePickerDraft+Presentation.swift:16-18`: a queued base-variation move displays the live `bis` badge while the commit path freezes the base payload) plus low-severity polish items. The medium display-vs-commit divergence gates the merge as \"revise\"."

	got, err := parseAgyReviewVerdict(agyJSONOutput{Status: "SUCCESS", Response: sac350Prose})
	if err != nil {
		t.Fatalf("SAC-350 prose fallback failed: %v", err)
	}
	if got.Verdict != "revise" {
		t.Fatalf("SAC-350 Verdict = %q, want revise", got.Verdict)
	}
	if !strings.HasPrefix(got.Summary, "OpenSpec compliance is fully green") {
		t.Fatalf("SAC-350 Summary = %q", got.Summary)
	}
	if !strings.Contains(got.Feedback, "POSAMovePickerDraft+Presentation.swift:16-18") || len(got.Issues) != 1 {
		t.Fatalf("SAC-350 Feedback/Issues missing defect details: %+v", got)
	}

	cases := []struct {
		name        string
		raw         string
		wantVerdict string
		wantBullets int
		wantErr     bool
	}{
		{
			name:        "SAC-484 bug-flow TDD review synthesis with non-blocking polish items",
			raw:         "All three review dimensions are complete and consistent. Synthesizing the final verdict now: the bugfix sub-agent empirically confirmed the regression tests crash and fail on old code and pass 5/5 + 2/2 on the PR HEAD; the quality and security sub-agents found only non-blocking polish items. Verified line numbers on the HEAD side; working tree remains clean.",
			wantVerdict: "approve",
		},
		{
			name:        "explicit markdown bold approve",
			raw:         "**Verdict:** approve\n\nSummary: All three review passes completed with zero blocking findings.",
			wantVerdict: "approve",
		},
		{
			name:        "clean review synthesis without explicit verdict label",
			raw:         "All three review passes are green with no blocking findings; ready for human review.",
			wantVerdict: "approve",
		},
		{
			name:        "implicit defect synthesis with bullet findings",
			raw:         "Code quality review pass identified blocking findings:\n- Fix nil pointer dereference in handler.go:44\n- Add regression test for empty batch",
			wantVerdict: "revise",
			wantBullets: 2,
		},
		{
			name:        "sub-pass approve overridden by blocking defect fails safe to revise",
			raw:         "Security pass verdict: approve (no blocking findings).\n\nCode quality found a high-severity defect in store.go:19 that must be fixed before merge.",
			wantVerdict: "revise",
			wantBullets: 1,
		},
		{
			name:    "mid-turn non-verdict note still errors",
			raw:     "I'm going to inspect the repository state and run git diff first.",
			wantErr: true,
		},
		{
			name:    "truncated json brace still errors",
			raw:     `{"verdict": "approve", "summary": "unterminated`,
			wantErr: true,
		},
		{
			name:    "short arbitrary text still errors",
			raw:     "not json",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v, parseErr := parseReviewVerdict(tc.raw)
			if tc.wantErr {
				if parseErr == nil {
					t.Fatalf("expected error for %q, got %+v", tc.raw, v)
				}
				return
			}
			if parseErr != nil {
				t.Fatalf("unexpected error: %v", parseErr)
			}
			if v.Verdict != tc.wantVerdict {
				t.Fatalf("Verdict = %q, want %q", v.Verdict, tc.wantVerdict)
			}
			if tc.wantBullets > 0 && len(v.Issues) != tc.wantBullets {
				t.Fatalf("len(Issues) = %d, want %d (%v)", len(v.Issues), tc.wantBullets, v.Issues)
			}
		})
	}
}

func TestParseReviewVerdictStructuralJSONRepair(t *testing.T) {
	t.Parallel()

	// Exact malformed-JSON pattern observed in SAC-503 bug-flow:code-review cycle 1
	// where the model closed the "issues" array with ')' instead of ']'.
	sac503Raw := `{"verdict":"approve","summary":"Both root causes are fixed and verified; no blocking issues.","feedback":"All three passes are green.","issues":["Doc comment omits unrestricted-window case","Defensive fallback unreachable","Vacuous in-loop assertion","Queued base selections now suppress query bis variations (intended fix, covered by a new test)"),"findings":[{"category":"quality","severity":"low","path":"Sources/App/Picker.swift","line":10,"title":"Informational note","message":"No action needed."}]}`

	v, err := parseReviewVerdict(sac503Raw)
	if err != nil {
		t.Fatalf("parseReviewVerdict failed on SAC-503 paren-closed array: %v", err)
	}
	if v.Verdict != "approve" {
		t.Fatalf("Verdict = %q, want approve", v.Verdict)
	}
	if len(v.Issues) != 4 {
		t.Fatalf("len(Issues) = %d, want 4 (%v)", len(v.Issues), v.Issues)
	}
	if len(v.Findings) != 1 || v.Findings[0].Path != "Sources/App/Picker.swift" || v.Findings[0].Line != 10 {
		t.Fatalf("Findings = %+v, want 1 preserved finding", v.Findings)
	}

	embeddedMalformed := "Review passes complete.\n\n```json\n" +
		`{"verdict":"revise","summary":"Fix "Eligible" filter","feedback":"See issue","issues":["Check "foo" in bar",),"findings":[{"category":"bugfix","severity":"high","path":"a.go","line":42,"title":"Nil check","message":"Guard nil",},],}` +
		"\n```\nDone."
	v2, err := parseReviewVerdict(embeddedMalformed)
	if err != nil {
		t.Fatalf("parseReviewVerdict failed on embedded malformed JSON: %v", err)
	}
	if v2.Verdict != "revise" || len(v2.Issues) != 1 || len(v2.Findings) != 1 || v2.Findings[0].Line != 42 {
		t.Fatalf("unexpected embedded repaired verdict: %+v", v2)
	}
}

func TestCodeReviewRevisionLoopsThroughCI(t *testing.T) {
	t.Parallel()

	var stages []string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, fmt.Sprintf("%s:%d", call.stage, call.cycle))
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "code-review":
				if call.cycle == 1 {
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"revise","summary":"Add edge case guard","feedback":"Handle empty input"}`})}, nil
				}
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clean"}`})}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo verified"}`})}, nil
			case "implement":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Added guard"})}, nil
			case "push-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=bbbb2222\n"}, nil
			case "verify-ci":
				return microvm.Result{ID: id, State: "completed"}, nil
			default:
				return microvm.Result{}, fmt.Errorf("unexpected stage %s", call.stage)
			}
		},
	}

	fg := &fakeForgeProvider{}
	rt := devFlowRuntime{
		sandbox: sb,
		prompts: mustTestPrompts(t),
		forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := devFlowInput{
		IssueID:       "SAC-516",
		MaxImplCycles: 3,
		MaxCICycles:   3,
		SkipLinear:    true,
	}.withDefaults()
	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID:        "SAC-516",
			Title:          "Reorder dev-flow",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-516",
			ChangeID:       "sac-516",
			ChangeDir:      "openspec/changes/sac-516",
			HeadSHA:        "aaaa1111",
			CIMode:         "local",
			VerifyCommand:  "make check",
			WorkspaceJobID: "job-apply-1",
			ImplCycles:     1,
			SkipLinear:     true,
		},
	}

	out, err := handleCodeReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleCodeReview: %v", err)
	}
	wantStages := []string{
		"code-review:1",
		"implement:2", "push-pr:2", "verify-ci:1",
		"code-review:2", "demo-run:2", "demo-verify:2",
	}
	if !slices.Equal(stages, wantStages) {
		t.Fatalf("stages = %v, want %v", stages, wantStages)
	}
	if out.HeadSHA != "bbbb2222" || out.VerifiedLocalCISHA != "bbbb2222" {
		t.Fatalf("HeadSHA=%q VerifiedLocalCISHA=%q, want bbbb2222", out.HeadSHA, out.VerifiedLocalCISHA)
	}
}

func TestLocalCISkipsDuplicateVerifyCommandOnSameHeadSHA(t *testing.T) {
	t.Parallel()

	var verifyCalls []string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			if call.stage == "verify-ci" {
				verifyCalls = append(verifyCalls, call.req.Command)
				return microvm.Result{ID: fmt.Sprintf("job-verify-%d", len(verifyCalls)), State: "completed"}, nil
			}
			return microvm.Result{}, fmt.Errorf("unexpected stage %s", call.stage)
		},
	}
	rt := devFlowRuntime{sandbox: sb}
	state := &devFlowState{
		IssueID:        "SAC-516",
		CIMode:         "local",
		VerifyCommand:  "swift test",
		HeadSHA:        "sha1111",
		WorkspaceJobID: "job-1",
		CICycles:       1,
	}

	passed, _, _, err := observeLocalCIOnce(&fakeDurableContext{}, rt, state)
	if err != nil || !passed {
		t.Fatalf("first observeLocalCIOnce = (%v, %v), want (true, nil)", passed, err)
	}
	if len(verifyCalls) != 1 || state.VerifiedLocalCISHA != "sha1111" {
		t.Fatalf("after first run: verifyCalls=%v VerifiedLocalCISHA=%q", verifyCalls, state.VerifiedLocalCISHA)
	}

	// Second call on identical HeadSHA must skip re-running verify_command.
	state.CICycles++
	passed, summary, _, err := observeLocalCIOnce(&fakeDurableContext{}, rt, state)
	if err != nil || !passed || !strings.Contains(summary, "sha1111") {
		t.Fatalf("second observeLocalCIOnce = (%v, %q, %v)", passed, summary, err)
	}
	if len(verifyCalls) != 1 {
		t.Fatalf("expected verify_command to be skipped on same HeadSHA, got calls=%v", verifyCalls)
	}

	// Advancing HeadSHA must re-run verify_command.
	state.HeadSHA = "sha2222"
	state.CICycles++
	passed, _, _, err = observeLocalCIOnce(&fakeDurableContext{}, rt, state)
	if err != nil || !passed {
		t.Fatalf("third observeLocalCIOnce = (%v, %v), want (true, nil)", passed, err)
	}
	if len(verifyCalls) != 2 || state.VerifiedLocalCISHA != "sha2222" {
		t.Fatalf("after HeadSHA change: verifyCalls=%v VerifiedLocalCISHA=%q", verifyCalls, state.VerifiedLocalCISHA)
	}
}

func TestHandleCIAndFix_DoesNotRedundantlyRefreshDemo(t *testing.T) {
	t.Parallel()

	var stages []string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.stage)
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "verify-ci":
				if call.cycle == 1 {
					return microvm.Result{ID: id, State: "failed", Stderr: "test failed"}, errors.New("exit 1")
				}
				return microvm.Result{ID: id, State: "completed"}, nil
			case "fix-ci":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Fixed"})}, nil
			case "push-ci-fix":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=cccc3333\n"}, nil
			case "demo-run":
				t.Fatalf("ci-and-fix must not run demo-run redundantly before code-review")
				return microvm.Result{}, nil
			default:
				return microvm.Result{}, fmt.Errorf("unexpected stage %s", call.stage)
			}
		},
	}

	fg := &fakeForgeProvider{}
	rt := devFlowRuntime{
		sandbox: sb,
		prompts: mustTestPrompts(t),
		forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := devFlowInput{
		IssueID:     "SAC-516",
		MaxCICycles: 3,
		SkipLinear:  true,
	}.withDefaults()
	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID:        "SAC-516",
			Title:          "CI before review",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-516",
			ChangeID:       "sac-516",
			ChangeDir:      "openspec/changes/sac-516",
			HeadSHA:        "aaaa1111",
			CIMode:         "local",
			VerifyCommand:  "make check",
			WorkspaceJobID: "job-apply-1",
			SkipLinear:     true,
		},
	}

	out, err := handleCIAndFix(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleCIAndFix: %v", err)
	}
	if !out.CIPassed || out.HeadSHA != "cccc3333" {
		t.Fatalf("unexpected ci-and-fix state: %+v", out)
	}
	if slices.Contains(stages, "demo-run") {
		t.Fatalf("expected no demo-run inside handleCIAndFix, got stages=%v", stages)
	}
}

type fakeOpenPRFinderForge struct {
	*fakeForgeProvider
	findOpenPR func(ctx context.Context, repo, head, base string) (forge.PullRequest, bool, error)
}

func (f *fakeOpenPRFinderForge) FindOpenPR(ctx context.Context, repo, head, base string) (forge.PullRequest, bool, error) {
	if f.findOpenPR != nil {
		return f.findOpenPR(ctx, repo, head, base)
	}
	return forge.PullRequest{}, false, nil
}

func TestDevFlowStartFromValidationAndOrdering(t *testing.T) {
	if err := validateDevFlowStageRange("", ""); err != nil {
		t.Fatalf("empty start_from/stop_after should be valid: %v", err)
	}
	if err := validateDevFlowStageRange("code-review", "pr-review"); err != nil {
		t.Fatalf("code-review..pr-review should be valid: %v", err)
	}
	if err := validateDevFlowStageRange("nonexistent-stage", ""); err == nil {
		t.Fatal("expected error for invalid start_from stage")
	}
	if err := validateDevFlowStageRange("", "nonexistent-stage"); err == nil {
		t.Fatal("expected error for invalid stop_after stage")
	}
	if err := validateDevFlowStageRange("pr-review", "code-review"); err == nil {
		t.Fatal("expected error when stop_after precedes start_from")
	}

	in := devFlowInput{StartFrom: "code-review", StopAfter: "code-review"}
	if !shouldSkipDevFlowStage(in, "propose-and-review") {
		t.Fatal("expected propose-and-review to be skipped when start_from=code-review")
	}
	if !shouldSkipDevFlowStage(in, "ci-and-fix") {
		t.Fatal("expected ci-and-fix to be skipped when start_from=code-review")
	}
	if shouldSkipDevFlowStage(in, "code-review") {
		t.Fatal("expected code-review NOT to be skipped when start_from=code-review, stop_after=code-review")
	}
	if !shouldSkipDevFlowStage(in, "pr-review") {
		t.Fatal("expected pr-review to be skipped when stop_after=code-review")
	}
	if !shouldSkipDevFlowStage(in, "conclude") {
		t.Fatal("expected conclude to be skipped when stop_after=code-review")
	}
	if shouldSkipDevFlowStage(devFlowInput{}, "propose-and-review") {
		t.Fatal("expected nothing skipped when start_from and stop_after are empty")
	}
}

func TestDevFlowIntakeStartFromSeedsBranchAndOpenPR(t *testing.T) {
	var cloneCmd string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			if call.stage == "intake" {
				cloneCmd = call.req.Command
				return microvm.Result{ID: "ws-intake-existing", State: "completed", Stdout: "HEAD_SHA=deadbeef\n"}, nil
			}
			return microvm.Result{}, fmt.Errorf("unexpected sandbox call %s", call.stage)
		},
	}
	fg := &fakeOpenPRFinderForge{
		fakeForgeProvider: &fakeForgeProvider{},
		findOpenPR: func(_ context.Context, repo, head, base string) (forge.PullRequest, bool, error) {
			if repo != "sachin/hatchery-test" || head != "hatchery/sac-demo-fixture" || base != "main" {
				return forge.PullRequest{}, false, nil
			}
			return forge.PullRequest{
				Number:  77,
				HTMLURL: "https://forge.example/sachin/hatchery-test/pulls/77",
				HeadSHA: "feedface",
			}, true, nil
		},
	}
	lin := &fakeLinearClient{}
	rt := devFlowRuntime{
		sandbox: sb,
		linear:  lin,
		forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := devFlowInput{
		IssueID:                 "SAC-900",
		Title:                   "Test demo verifier only",
		Repo:                    "sachin/hatchery-test",
		GitProvider:             "forgejo",
		GitRemote:               "https://forge.example/sachin/hatchery-test.git",
		BaseBranch:              "main",
		Branch:                  "hatchery/sac-demo-fixture",
		ChangeID:                "sac-demo-fixture",
		StartFrom:               "code-review",
		ApprovedDesignBundleKey: "design/sac-demo-fixture/bundle.tar.gz",
	}

	st, err := handleIntake(&fakeDurableContext{}, in, rt)
	if err != nil {
		t.Fatalf("handleIntake: %v", err)
	}
	if !strings.Contains(cloneCmd, "git clone --branch 'hatchery/sac-demo-fixture'") {
		t.Fatalf("expected existing-branch clone, got %q", cloneCmd)
	}
	if strings.Contains(cloneCmd, "git checkout -B") {
		t.Fatalf("expected no git checkout -B reset when resuming existing branch, got %q", cloneCmd)
	}
	if st.Branch != "hatchery/sac-demo-fixture" || st.ChangeID != "sac-demo-fixture" || st.ChangeDir != "openspec/changes/sac-demo-fixture" {
		t.Fatalf("unexpected branch/change seeding: %+v", st)
	}
	if st.PRNumber != 77 || st.PRURL != "https://forge.example/sachin/hatchery-test/pulls/77" || st.HeadSHA != "feedface" {
		t.Fatalf("expected auto-discovered open PR metadata, got PR=%d URL=%q SHA=%q", st.PRNumber, st.PRURL, st.HeadSHA)
	}
	if st.ApprovedDesignBundleKey != "design/sac-demo-fixture/bundle.tar.gz" || !st.HasApprovedDesignMockups {
		t.Fatalf("expected ApprovedDesignBundleKey preserved, got %+v", st)
	}
	if len(lin.moves) != 0 {
		t.Fatalf("expected intake not to move Linear to Planning when start_from=code-review, got moves=%+v", lin.moves)
	}
}

func TestDevFlowStartFromPassesStateThroughSkippedNodes(t *testing.T) {
	// Zero sandbox, forge, or linear dependencies configured: skipped nodes must
	// pass parent state through without touching external services or VMs.
	rt := devFlowRuntime{}
	in := devFlowInput{
		IssueID:   "SAC-901",
		StartFrom: "code-review",
		StopAfter: "code-review",
	}
	seed := devFlowState{
		IssueID:  "SAC-901",
		Repo:     "sachin/hatchery-test",
		Branch:   "hatchery/sac-demo-fixture",
		ChangeID: "sac-demo-fixture",
		PRNumber: 77,
		HeadSHA:  "feedface",
	}

	type stageFn func(hatchet.DurableContext, devFlowInput, *hatchet.Task, devFlowRuntime) (devFlowState, error)
	stages := []struct {
		name string
		fn   stageFn
	}{
		{"propose-and-review", handleProposeAndReview},
		{"design-and-review", handleDesignAndReview},
		{"specs-and-tasks", handleSpecsAndTasks},
		{"plan-demo", handlePlanDemo},
		{devFlowOpenWIPPRNode, func(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
			return handleOpenWIPPR(ctx, raw, parent, rt)
		}},
		{"apply-change", handleApplyChange},
		{"ci-and-fix", handleCIAndFix},
	}

	cur := seed
	for _, s := range stages {
		ctx := &fakeDurableContext{parentState: cur}
		next, err := s.fn(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("%s failed during skip: %v", s.name, err)
		}
		if next.PRNumber != 77 || next.HeadSHA != "feedface" || next.Branch != "hatchery/sac-demo-fixture" {
			t.Fatalf("%s mutated state unexpectedly: %+v", s.name, next)
		}
		if !slices.Contains(next.Trace, "skip:"+s.name) {
			t.Fatalf("%s missing skip trace: %v", s.name, next.Trace)
		}
		cur = next
	}

	tailStages := []struct {
		name string
		fn   stageFn
	}{
		{"pr-review", handlePRReview},
		{"archive-change", handleArchiveChange},
		{"conclude", handleConclude},
	}
	for _, s := range tailStages {
		ctx := &fakeDurableContext{parentState: cur}
		next, err := s.fn(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("%s failed during stop_after skip: %v", s.name, err)
		}
		if !slices.Contains(next.Trace, "skip:"+s.name) {
			t.Fatalf("%s missing skip trace: %v", s.name, next.Trace)
		}
		cur = next
	}
}
