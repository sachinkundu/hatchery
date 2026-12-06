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

	"github.com/hatchet-dev/hatchet/pkg/client/create" //nolint:staticcheck // required to implement hatchet.Context.ParentOutput
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
)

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
	issue    linear.Issue
	getErr   error
	moveErr  error
	moves    []recordedLinearMove
	comments []linear.CommentInput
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

func (f *fakeLinearClient) CreateComment(_ context.Context, input linear.CommentInput) (linear.Comment, error) {
	f.comments = append(f.comments, input)
	return linear.Comment{ID: "cmt-1", Body: input.Body}, nil
}

type fakeForgeProvider struct {
	createdPRs []forge.CreatePRInput
	prResp     forge.PullRequest
	createErr  error
}

func (f *fakeForgeProvider) CreateDraftPR(_ context.Context, input forge.CreatePRInput) (forge.PullRequest, error) {
	f.createdPRs = append(f.createdPRs, input)
	if f.createErr != nil {
		return forge.PullRequest{}, f.createErr
	}
	if f.prResp.HTMLURL == "" {
		f.prResp = forge.PullRequest{
			Number:  42,
			Title:   "WIP: " + input.Title,
			HTMLURL: "https://forgejo.local/" + input.Repo + "/pulls/42",
			Head:    input.Head,
			Base:    input.Base,
			Draft:   true,
			State:   "open",
		}
	}
	return f.prResp, nil
}

func (f *fakeForgeProvider) MarkPRReady(_ context.Context, _ string, _ int) (forge.PullRequest, error) {
	return forge.PullRequest{}, nil
}

func (f *fakeForgeProvider) GetCIStatus(_ context.Context, _, _ string) (forge.CIStatus, error) {
	return forge.CIStatus{}, nil
}

func (f *fakeForgeProvider) WaitForCI(_ context.Context, _, _ string, _ forge.WaitCIOptions) (forge.CIStatus, error) {
	return forge.CIStatus{}, nil
}

func (f *fakeForgeProvider) GetFailingJobLogs(_ context.Context, _, _ string) (string, error) {
	return "", nil
}

type fakeDurableContext struct {
	hatchet.DurableContext
	parentState devFlowState
	parentErr   error
	waitErr     error
	waitEvents  []string
	waitExprs   []string
	waitResults []humanGateResponse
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
	if state.PlanCycles != 2 || state.WorkspaceJobID != "job-plan-review-2" {
		t.Fatalf("unexpected plan state: cycles=%d job=%q", state.PlanCycles, state.WorkspaceJobID)
	}

	ctx.parentState = state
	state, err = handleOpenPR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleOpenPR: %v", err)
	}
	if state.PRNumber != 42 || !strings.Contains(state.PRURL, "/pulls/42") || state.HeadSHA != "bbbb2222" {
		t.Fatalf("unexpected open-pr state: %+v", state)
	}
	if len(fg.createdPRs) != 1 || !fg.createdPRs[0].Draft || fg.createdPRs[0].Head != "hatchery/sac-299" {
		t.Fatalf("unexpected CreateDraftPR call: %+v", fg.createdPRs)
	}

	ctx.parentState = state
	state, err = handleImplementAndReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleImplementAndReview: %v", err)
	}
	if state.ImplCycles != 2 || state.HeadSHA != "cccc3333" || state.WorkspaceJobID != "job-push-pr-1" {
		t.Fatalf("unexpected impl state: %+v", state)
	}
	if len(lin.comments) != 1 || !strings.Contains(lin.comments[0].Body, "cccc3333") {
		t.Fatalf("expected Linear push summary comment, got: %+v", lin.comments)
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
					{IssueID: "SAC-299", Gate: "plan", Action: "approve"},
				},
			}
			in := devFlowInput{IssueID: "SAC-299", WaitForHuman: true, MaxPlanCycles: 2}
			rt := devFlowRuntime{sandbox: sb, linear: lin}

			state, err := handlePlanAndReview(ctx, in, nil, rt)
			if err != nil {
				t.Fatalf("handlePlanAndReview: %v", err)
			}
			if state.Plan != "Recovered plan" {
				t.Fatalf("Plan = %q, want Recovered plan", state.Plan)
			}
			// Verify durable wait expression for auth gate.
			if len(ctx.waitExprs) < 2 || ctx.waitExprs[0] != "input.issue_id == 'SAC-299' && input.gate == 'auth'" {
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

func TestDevFlowPlanGateReviseAndAbort(t *testing.T) {
	lin := &fakeLinearClient{}
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			if strings.HasPrefix(call.stage, "plan-review") {
				return microvm.Result{
					ID:     fmt.Sprintf("job-pr-%d", call.cycle),
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`}),
				}, nil
			}
			return microvm.Result{
				ID:     fmt.Sprintf("job-p-%d", call.cycle),
				State:  "completed",
				Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("Plan cycle %d", call.cycle)}),
			}, nil
		},
	}

	ctx := &fakeDurableContext{
		parentState: devFlowState{IssueID: "SAC-299", Branch: "hatchery/sac-299", WorkspaceJobID: "job-intake-1"},
		waitResults: []humanGateResponse{
			{IssueID: "SAC-299", Gate: "plan", Action: "revise", Feedback: "Include rollback steps"},
			{IssueID: "SAC-299", Gate: "plan", Action: "abort", Feedback: "No longer needed"},
		},
	}
	_, err := handlePlanAndReview(ctx, devFlowInput{IssueID: "SAC-299", WaitForHuman: true, MaxPlanCycles: 2}, nil, devFlowRuntime{sandbox: sb, linear: lin})
	if err == nil || !strings.Contains(err.Error(), "aborted at plan gate") {
		t.Fatalf("got err=%v, want plan gate abort", err)
	}
	if !slices.ContainsFunc(lin.moves, func(m recordedLinearMove) bool { return m.state == "Planning" }) {
		t.Fatalf("expected move back to Planning on revise, got: %+v", lin.moves)
	}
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

func TestDevFlowRemainingStubStagesAndErrors(t *testing.T) {
	in := devFlowInput{
		IssueID:            "ENG-8",
		MaxCICycles:        2,
		SimulateCIFailures: 2,
	}
	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID: "ENG-8",
			Title:   "Cap test",
			Repo:    "sachin/hatchery",
			Branch:  "hatchery/eng-8",
			PRURL:   "https://forgejo.local/sachin/hatchery/pulls/1",
		},
	}

	state, err := handleCIAndFix(ctx, in, nil)
	if err != nil || !state.CIPassed || state.CICycles != 3 {
		t.Fatalf("handleCIAndFix = (%+v, %v)", state, err)
	}
	if !slices.Contains(state.Trace, "linear:Needs Human") {
		t.Fatalf("expected Needs Human in trace: %v", state.Trace)
	}

	ctx.parentState = state
	state, err = handlePRReview(ctx, in, nil)
	if err != nil || !state.PRApproved {
		t.Fatalf("handlePRReview = (%+v, %v)", state, err)
	}

	ctx.parentState = state
	state, err = handleConclude(ctx, in, nil)
	if err != nil || state.FinalState != "Done" {
		t.Fatalf("handleConclude = (%+v, %v)", state, err)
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
	if _, err := handleConclude(errCtx, devFlowInput{}, &hatchet.Task{}); !errors.Is(err, wantErr) {
		t.Fatalf("handleConclude parent err = %v, want %v", err, wantErr)
	}
}
