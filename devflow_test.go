package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/client/create" //nolint:staticcheck // required to implement hatchet.Context.ParentOutput
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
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

type fakeSandboxRunner struct {
	calls []recordedSandboxCall
	runFn func(call recordedSandboxCall) (microvm.Result, error)
	logs  map[string]string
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

type fakeLinearClient struct {
	issue   linear.Issue
	getErr  error
	moveErr error
	moves   []recordedLinearMove
}

func (f *fakeLinearClient) GetIssue(_ context.Context, idOrIdentifier string) (linear.Issue, error) {
	if f.getErr != nil {
		return linear.Issue{}, f.getErr
	}
	if f.issue.Identifier == "" {
		f.issue.Identifier = idOrIdentifier
	}
	return f.issue, nil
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

type fakeForgeProvider struct {
	createdPRs     []forge.CreatePRInput
	prResp         forge.PullRequest
	createErr      error
	markReadyCalls int
	markReadyResp  forge.PullRequest
	markReadyErr   error

	ciResponses []forge.CIStatus
	ciErrs      []error
	ciCall      int
	failingLogs string

	activitySteps []forge.PRActivity
	activityIdx   int
	prComments    []string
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

func (f *fakeForgeProvider) ListPRReviews(_ context.Context, _ string, _ int) ([]forge.PRReview, error) {
	return f.currentActivity().Reviews, nil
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
	parentState      devFlowState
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

func TestDevFlowFirstHalfWiredEndToEnd(t *testing.T) {
	lin := &fakeLinearClient{
		issue: linear.Issue{
			ID:          "uuid-sac-299",
			Identifier:  "SAC-299",
			Title:       "Wire dev-flow first half",
			Description: "Replace stubs with agy sandboxes",
			URL:         "https://linear.app/sachin/issue/SAC-299",
		},
	}
	fg := &fakeForgeProvider{}
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "intake":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=aaaa1111\n"}, nil
			case "plan":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("## Plan v%d\n- Step 1", call.cycle)}),
				}, nil
			case "plan-review":
				verdict := reviewVerdict{Verdict: "approve", Summary: "Looks solid"}
				if call.cycle == 1 {
					verdict = reviewVerdict{Verdict: "revise", Summary: "Needs tests", Feedback: "Add unit test plan"}
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: mustJSON(t, verdict)}),
				}, nil
			case "push-plan":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=plan1111\n"}, nil
			case "open-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=bbbb2222\n"}, nil
			case "implement":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("Implemented v%d", call.cycle)}),
				}, nil
			case "code-review":
				verdict := reviewVerdict{Verdict: "approve", Summary: "Clean diff"}
				if call.cycle == 1 {
					verdict = reviewVerdict{Verdict: "revise", Summary: "Missing edge case", Issues: []string{"Handle 412 error"}}
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: mustJSON(t, verdict)}),
				}, nil
			case "push-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=cccc3333\n"}, nil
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
	if state.Branch != "hatchery/sac-299" || state.Title != "Wire dev-flow first half" || state.WorkspaceJobID != "job-intake-1" {
		t.Fatalf("unexpected intake state: %+v", state)
	}
	if !strings.Contains(sb.calls[0].req.Command, "http://10.200.0.1:8098/sachin/hatchery-test.git") {
		t.Fatalf("intake should clone VMGitRemote, got: %s", sb.calls[0].req.Command)
	}

	ctx.parentState = state
	state, err = handlePlanAndReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handlePlanAndReview: %v", err)
	}
	if state.PlanCycles != 2 || state.WorkspaceJobID != "job-push-plan-1" || state.PlanPRNumber != 42 || state.PlanBranch != "hatchery/sac-299-plan" || state.PlanFile != "docs/plans/sac-299.md" {
		t.Fatalf("unexpected plan state: %+v", state)
	}

	ctx.parentState = state
	state, err = handleOpenPR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleOpenPR: %v", err)
	}
	if state.PRNumber != 43 || !strings.Contains(state.PRURL, "/pulls/43") || state.HeadSHA != "bbbb2222" {
		t.Fatalf("unexpected open-pr state: %+v", state)
	}
	if len(fg.createdPRs) != 2 || fg.createdPRs[0].Draft || fg.createdPRs[0].Head != "hatchery/sac-299-plan" || !fg.createdPRs[1].Draft || fg.createdPRs[1].Head != "hatchery/sac-299" {
		t.Fatalf("unexpected CreateDraftPR calls: %+v", fg.createdPRs)
	}
	if !strings.Contains(fg.createdPRs[1].Body, state.PlanPRURL) {
		t.Fatalf("draft PR body missing Plan PR URL %q: %s", state.PlanPRURL, fg.createdPRs[1].Body)
	}

	ctx.parentState = state
	state, err = handleImplementAndReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleImplementAndReview: %v", err)
	}
	if state.ImplCycles != 2 || state.HeadSHA != "cccc3333" || state.WorkspaceJobID != "job-push-pr-1" {
		t.Fatalf("unexpected impl state: %+v", state)
	}

	// Verify resume_from chaining across every sandbox step after intake.
	for i := 1; i < len(sb.calls); i++ {
		if sb.calls[i].req.ResumeFrom == "" {
			t.Errorf("call %d (%s) missing ResumeFrom", i, sb.calls[i].stage)
		}
	}
	// Verify Linear state transitions: Planning -> Plan Review -> In Progress.
	gotStates := make([]string, 0, len(lin.moves))
	for _, m := range lin.moves {
		gotStates = append(gotStates, m.state)
	}
	wantStates := []string{"Planning", "Plan Review", "In Progress"}
	if !slices.Equal(gotStates, wantStates) {
		t.Fatalf("linear moves = %v, want %v", gotStates, wantStates)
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
			stage: "plan",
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
			stage: "plan",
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
			stage: "plan",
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
					if call.stage == "push-plan" {
						return microvm.Result{
							ID:     "job-push-plan-ok",
							State:  "completed",
							Stdout: "HEAD_SHA=planok1\n",
						}, nil
					}
					if strings.HasPrefix(call.stage, "plan-review") {
						return microvm.Result{
							ID:     "job-review-ok",
							State:  "completed",
							Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`}),
						}, nil
					}
					return microvm.Result{
						ID:     "job-plan-retried",
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Recovered plan"}),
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

			state, err := handlePlanAndReview(ctx, in, nil, rt)
			if err != nil {
				t.Fatalf("handlePlanAndReview: %v", err)
			}
			if state.Plan != "Recovered plan" || state.PlanPRNumber != 42 {
				t.Fatalf("unexpected plan state: %+v", state)
			}
			// Verify durable wait expression for auth gate.
			if len(ctx.waitExprs) < 1 || ctx.waitExprs[0] != "input.issue_id == 'SAC-299' && input.gate == 'auth'" {
				t.Fatalf("waitExprs = %v", ctx.waitExprs)
			}
			// Verify retry used a fresh attempt stage and preserved the last saved resume_from workspace disk.
			if len(sb.calls) < 2 || sb.calls[1].stage != "plan-a1" || sb.calls[1].req.ResumeFrom != "job-intake-1" {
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
	t.Run("revise on REQUEST_CHANGES with inline diff comment then approve", func(t *testing.T) {
		lin := &fakeLinearClient{}
		var capturedPrompts []string
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "push-plan":
					return microvm.Result{ID: "job-push-plan-1", State: "completed", Stdout: "HEAD_SHA=plan001\n"}, nil
				case "push-plan-feedback":
					return microvm.Result{ID: fmt.Sprintf("job-push-plan-fb-%d", call.cycle), State: "completed", Stdout: "HEAD_SHA=plan002\n"}, nil
				case "plan-review":
					return microvm.Result{
						ID:     fmt.Sprintf("job-pr-%d", call.cycle),
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"plan looks good"}`}),
					}, nil
				default:
					capturedPrompts = append(capturedPrompts, call.req.Command)
					return microvm.Result{
						ID:     fmt.Sprintf("job-p-%d", call.cycle),
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("# Plan cycle %d", call.cycle)}),
					}, nil
				}
			},
		}

		t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
		fg := &fakeForgeProvider{
			activitySteps: []forge.PRActivity{
				// Step 1: standalone comment accumulates silently without waking planner.
				{
					PR: forge.PullRequest{Number: 42, State: "open"},
					Comments: []forge.PRComment{
						{ID: 10, Author: "sachin", Body: "Also mention rollback steps", CreatedAt: t0},
					},
				},
				// Step 2: formal REQUEST_CHANGES with inline diff comment wakes planner with batched feedback.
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
								{ID: 21, Author: "sachin", Path: "docs/plans/sac-299.md", Line: 12, Body: "Add edge case for empty repo"},
							},
						},
					},
				},
				// Step 3: human approves the revised Plan PR.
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
		state, err := handlePlanAndReview(ctx, devFlowInput{IssueID: "SAC-299", WaitForHuman: true, MaxPlanCycles: 1}, nil, rt)
		if err != nil {
			t.Fatalf("handlePlanAndReview: %v", err)
		}
		if state.PlanFeedbackCycles != 1 || state.PlanCycles != 2 || len(capturedPrompts) != 2 {
			t.Fatalf("unexpected plan feedback state: cycles=%d fb=%d prompts=%d", state.PlanCycles, state.PlanFeedbackCycles, len(capturedPrompts))
		}
		if len(fg.prComments) != 1 || !strings.Contains(fg.prComments[0], "plan002") {
			t.Fatalf("expected reply comment on plan PR with updated SHA, got: %+v", fg.prComments)
		}
		gotStates := make([]string, 0, len(lin.moves))
		for _, m := range lin.moves {
			gotStates = append(gotStates, m.state)
		}
		wantStates := []string{"Plan Review", "Planning", "Plan Review"}
		if !slices.Equal(gotStates, wantStates) {
			t.Fatalf("linear moves = %v, want %v", gotStates, wantStates)
		}
	})

	t.Run("close plan PR without merging aborts and cancels Linear issue", func(t *testing.T) {
		lin := &fakeLinearClient{}
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "push-plan":
					return microvm.Result{ID: "job-push-plan-1", State: "completed", Stdout: "HEAD_SHA=plan001\n"}, nil
				case "plan-review":
					return microvm.Result{ID: "job-pr-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
				default:
					return microvm.Result{ID: "job-p-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "# Plan"})}, nil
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
				Title:          "Plan PR abort test",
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
		_, err := handlePlanAndReview(ctx, devFlowInput{IssueID: "SAC-299", WaitForHuman: true, MaxPlanCycles: 1}, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "plan PR #42 closed without merging") {
			t.Fatalf("got err=%v, want plan PR closed abort", err)
		}
		if !slices.ContainsFunc(lin.moves, func(m recordedLinearMove) bool { return m.state == "Canceled" }) {
			t.Fatalf("expected move to Canceled on closed plan PR, got: %+v", lin.moves)
		}
	})

	t.Run("error branches for missing config, forge failures, and unchanged plan reply", func(t *testing.T) {
		ctx := &fakeDurableContext{
			parentState: devFlowState{IssueID: "SAC-299", Title: "Errs", Repo: "sachin/hatchery-test", BaseBranch: "main"},
		}
		if _, err := handlePlanAndReview(ctx, devFlowInput{IssueID: "SAC-299"}, nil, devFlowRuntime{}); err == nil {
			t.Fatal("expected error when sandbox is nil")
		}
		if _, err := handlePlanAndReview(ctx, devFlowInput{IssueID: "SAC-299"}, nil, devFlowRuntime{sandbox: &fakeSandboxRunner{}}); err == nil {
			t.Fatal("expected error when forge is nil")
		}
		if _, err := handlePlanAndReview(ctx, devFlowInput{IssueID: "SAC-299"}, nil, devFlowRuntime{
			sandbox: &fakeSandboxRunner{},
			forge:   func(_, _ string) (forge.Provider, error) { return nil, errors.New("forge init boom") },
		}); err == nil || !strings.Contains(err.Error(), "init forge provider") {
			t.Fatalf("got err=%v, want init forge provider error", err)
		}

		// push-plan failure
		sbPushFail := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "push-plan":
					return microvm.Result{}, errors.New("git push rejected")
				case "plan-review":
					return microvm.Result{ID: "job-pr-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
				default:
					return microvm.Result{ID: "job-p-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "# Plan"})}, nil
				}
			},
		}
		if _, err := handlePlanAndReview(ctx, devFlowInput{IssueID: "SAC-299", MaxPlanCycles: 1}, nil, devFlowRuntime{
			sandbox: sbPushFail,
			forge:   func(_, _ string) (forge.Provider, error) { return &fakeForgeProvider{}, nil },
			prompts: mustTestPrompts(t),
		}); err == nil || !strings.Contains(err.Error(), "push plan branch") {
			t.Fatalf("got err=%v, want push plan branch error", err)
		}

		// CreateDraftPR failure
		sbOK := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "push-plan":
					return microvm.Result{ID: "job-push-1", State: "completed", Stdout: "HEAD_SHA=abc1\n"}, nil
				case "plan-review":
					return microvm.Result{ID: "job-pr-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
				default:
					return microvm.Result{ID: "job-p-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "# Plan"})}, nil
				}
			},
		}
		if _, err := handlePlanAndReview(ctx, devFlowInput{IssueID: "SAC-299", MaxPlanCycles: 1}, nil, devFlowRuntime{
			sandbox: sbOK,
			prompts: mustTestPrompts(t),
			forge: func(_, _ string) (forge.Provider, error) {
				return &fakeForgeProvider{createErr: errors.New("pr boom")}, nil
			},
		}); err == nil || !strings.Contains(err.Error(), "create plan PR") {
			t.Fatalf("got err=%v, want create plan PR error", err)
		}

		// WaitForForgeEvent error in observePlanPRSurface
		errCtx := &fakeDurableContext{waitErr: errors.New("wait boom")}
		_, err := observePlanPRSurface(errCtx, devFlowRuntime{}, devFlowInput{}, &fakeForgeProvider{
			activitySteps: []forge.PRActivity{{PR: forge.PullRequest{Number: 42, State: "open"}}},
		}, devFlowState{Repo: "sachin/hatchery-test", PlanPRNumber: 42}, "hatchery-bot")
		if err == nil || !strings.Contains(err.Error(), "wait for plan PR event") {
			t.Fatalf("got err=%v, want wait for plan PR event error", err)
		}

		// Unchanged plan reply formatting
		reply := formatPlanPRFeedbackReply(1, "pr_comment", reviewVerdict{Verdict: "approve", Summary: "No edits needed"}, "docs/plans/sac-299.md", "abc1", false)
		if !strings.Contains(reply, "No changes were needed to `docs/plans/sac-299.md`.") {
			t.Fatalf("unexpected unchanged plan reply: %s", reply)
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
			case "pr-feedback-review":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"clean"}`}),
				}, nil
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
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "conclude-checkout":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=main0001\n"}, nil
			case "conclude":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "## Final Report\nAll done and compounded."}),
				}, nil
			case "conclude-push":
				return microvm.Result{ID: id, State: "completed", Stdout: "COMPOUND_PUSHED=true\nHEAD_SHA=main0002\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := devFlowRuntime{sandbox: sb, linear: lin, prompts: mustTestPrompts(t)}
	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID:        "SAC-300",
			Title:          "Conclude test",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-300",
			WorkspaceJobID: "job-pr-1",
			PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/12",
		},
	}

	state, err := handleConclude(ctx, devFlowInput{IssueID: "SAC-300"}, nil, rt)
	if err != nil {
		t.Fatalf("handleConclude: %v", err)
	}
	if state.FinalState != "Done" || !strings.Contains(state.CompoundLog, "main0002") || !strings.Contains(state.Report, "Final Report") {
		t.Fatalf("unexpected conclude state: %+v", state)
	}
	gotStates := make([]string, 0, len(lin.moves))
	for _, m := range lin.moves {
		gotStates = append(gotStates, m.state)
	}
	if !slices.Equal(gotStates, []string{"Concluding", "Done"}) {
		t.Fatalf("linear moves = %v, want [Concluding Done]", gotStates)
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
	if _, err := handleOpenPR(errCtx, devFlowInput{}, &hatchet.Task{}, devFlowRuntime{sandbox: &fakeSandboxRunner{}, forge: func(_, _ string) (forge.Provider, error) { return &fakeForgeProvider{}, nil }}); !errors.Is(err, wantErr) {
		t.Fatalf("handleOpenPR parent err = %v, want %v", err, wantErr)
	}
	if _, err := handleConclude(errCtx, devFlowInput{}, &hatchet.Task{}, devFlowRuntime{sandbox: &fakeSandboxRunner{}}); !errors.Is(err, wantErr) {
		t.Fatalf("handleConclude parent err = %v, want %v", err, wantErr)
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
			case "intake":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base001\n"}, nil
			case "plan":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "iOS plan"})}, nil
			case "plan-review":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"ok"}`)})}, nil
			case "push-plan":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=plan001\n"}, nil
			case "open-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=open001\n"}, nil
			case "conclude-checkout":
				if call.req.ResumeFrom != "linux-open-pr-1" {
					t.Fatalf("conclude-checkout ResumeFrom = %q, want linux-open-pr-1", call.req.ResumeFrom)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=main001\n"}, nil
			case "conclude":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "iOS done"})}, nil
			case "conclude-push":
				return microvm.Result{ID: id, State: "completed", Stdout: "COMPOUND_PUSHED=false\nHEAD_SHA=main001\n"}, nil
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
	state, err = handlePlanAndReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("plan-and-review: %v", err)
	}
	ctx.parentState = state
	state, err = handleOpenPR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("open-pr: %v", err)
	}
	ctx.parentState = state
	state, err = handleImplementAndReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("implement-and-review: %v", err)
	}
	ctx.parentState = state
	state, err = handleCIAndFix(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("ci-and-fix: %v", err)
	}
	ctx.parentState = state
	state, err = handlePRReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("pr-review: %v", err)
	}
	ctx.parentState = state
	state, err = handleConclude(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("conclude: %v", err)
	}

	wantLinux := []string{"intake", "plan", "plan-review", "push-plan", "open-pr", "conclude-checkout", "conclude", "conclude-push"}
	wantMac := []string{"macos-checkout", "implement", "code-review", "push-pr", "verify-ci", "fix-ci", "push-ci-fix", "verify-ci"}
	if !slices.Equal(linuxStages, wantLinux) {
		t.Fatalf("linux stages = %v, want %v", linuxStages, wantLinux)
	}
	if !slices.Equal(macStages, wantMac) {
		t.Fatalf("mac stages = %v, want %v", macStages, wantMac)
	}
	if !state.CIPassed || state.FinalState != "Done" {
		t.Fatalf("unexpected final hybrid state: %+v", state)
	}
}
