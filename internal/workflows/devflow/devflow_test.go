package devflow

import (
	"context"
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

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/packs"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func runTestPlanningDAG(ctx *flowtest.FakeDurableContext, in workflowrt.DevFlowInput, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	state, err := handleProposeAndReview(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentState = state
	state, err = handleDesignAndReview(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentState = state
	return handleSpecsAndTasks(ctx, in, nil, rt)
}

func runTestImplementationDAG(ctx *flowtest.FakeDurableContext, in workflowrt.DevFlowInput, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	state, err := handleApplyChange(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentState = state
	return handleCodeReview(ctx, in, nil, rt)
}

func TestDevFlowInputDefaults(t *testing.T) {
	got := (workflowrt.DevFlowInput{}).WithDefaults()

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
	if got.Models.Planner != workflowrt.DefaultPlanModel ||
		got.Models.Proposer != workflowrt.DefaultPlanModel ||
		got.Models.Designer != workflowrt.DefaultPlanModel ||
		got.Models.SpecTasks != workflowrt.DefaultPlanModel {
		t.Fatalf("unexpected default planning models: %+v", got.Models)
	}
	if got.Models.PlanReviewer != workflowrt.DefaultPlanReviewModel ||
		got.Models.ProposalReviewer != workflowrt.DefaultPlanReviewModel ||
		got.Models.DesignReviewer != workflowrt.DefaultPlanReviewModel ||
		got.Models.SpecTasksReviewer != workflowrt.DefaultPlanReviewModel {
		t.Fatalf("unexpected default planning review models: %+v", got.Models)
	}
	if got.Models.Implementer != workflowrt.DefaultImplModel ||
		got.Models.Archiver != workflowrt.DefaultImplModel ||
		got.Models.CIFixer != workflowrt.DefaultImplModel ||
		got.Models.BugReproducer != workflowrt.DefaultImplModel ||
		got.Models.BugFixer != workflowrt.DefaultImplModel {
		t.Fatalf("unexpected default implementation models: %+v", got.Models)
	}
	if got.Models.CodeReviewer != workflowrt.DefaultCodeReviewModel ||
		got.Models.BugReviewer != workflowrt.DefaultCodeReviewModel {
		t.Fatalf("unexpected default code review models: %+v", got.Models)
	}
	if got.Models.DemoPlanner != workflowrt.DefaultPlanReviewModel ||
		got.Models.DemoVerifier != workflowrt.DefaultPlanReviewModel ||
		got.Models.DemoPlanner == got.Models.Implementer ||
		got.Models.DemoVerifier == got.Models.Implementer {
		t.Fatalf("expected non-implementer default demo models (%s), got: %+v", workflowrt.DefaultPlanReviewModel, got.Models)
	}
	if got.Models.Concluder != workflowrt.DefaultDevFlowModel {
		t.Fatalf("unexpected default concluder model: %+v", got.Models)
	}
}

func TestDevFlowInputPreservesOverrides(t *testing.T) {
	got := (workflowrt.DevFlowInput{
		IssueID:       "ENG-99",
		Title:         "Add billing webhook",
		Repo:          "voxdez/hatchery",
		MaxPlanCycles: 2,
		MaxImplCycles: 4,
		MaxCICycles:   5,
		Models: workflowrt.DevFlowModels{
			Planner:      "gemini-pro-custom",
			PlanReviewer: "gemini-flash-custom",
		},
	}).WithDefaults()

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
	if got.Models.Implementer != workflowrt.DefaultImplModel ||
		got.Models.CodeReviewer != workflowrt.DefaultCodeReviewModel ||
		got.Models.DemoPlanner != "gemini-flash-custom" ||
		got.Models.DemoVerifier != "gemini-flash-custom" ||
		got.Models.Archiver != workflowrt.DefaultImplModel ||
		got.Models.CIFixer != workflowrt.DefaultImplModel {
		t.Fatalf("unexpected default code models: %+v", got.Models)
	}

	// When Implementer is overridden to match PlanReviewer, DemoPlanner/DemoVerifier still pick a distinct model.
	opusImpl := (workflowrt.DevFlowInput{
		Models: workflowrt.DevFlowModels{
			Implementer: workflowrt.DefaultPlanReviewModel,
		},
	}).WithDefaults()
	if opusImpl.Models.DemoPlanner == opusImpl.Models.Implementer || opusImpl.Models.DemoVerifier == opusImpl.Models.Implementer {
		t.Fatalf("expected DemoPlanner/DemoVerifier to differ from Implementer=%q: %+v", opusImpl.Models.Implementer, opusImpl.Models)
	}

	// Explicit overrides (even when author and reviewer intentionally match) are honored.
	sameModel := (workflowrt.DevFlowInput{
		Models: workflowrt.DevFlowModels{
			Implementer:  "same-custom-model",
			CodeReviewer: "same-custom-model",
		},
	}).WithDefaults()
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
	lin := &flowtest.FakeLinearClient{
		Issue: linear.Issue{
			ID:          "uuid-sac-299",
			Identifier:  "SAC-299",
			Title:       "Wire OpenSpec dev-flow",
			Description: "Move planning and implementation to OpenSpec sub-flows",
			URL:         "https://linear.app/sachin/issue/SAC-299",
		},
	}
	fg := &flowtest.FakeForgeProvider{}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "intake", "openspec-bootstrap", "design-sync-base", "specs-sync-base":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=aaaa1111\n"}, nil
			case "propose":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("## Proposal v%d", call.Cycle)}),
				}, nil
			case "proposal-review":
				verdict := workflowrt.ReviewVerdict{Verdict: "approve", Summary: "Proposal solid"}
				if call.Cycle == 1 {
					verdict = workflowrt.ReviewVerdict{Verdict: "revise", Summary: "Clarify capabilities", Feedback: "List modified capability"}
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, verdict)}),
				}, nil
			case "push-proposal":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=prop1111\n"}, nil
			case "design":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "## Design v1"}),
				}, nil
			case "design-review":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Design matches architecture.md"}`}),
				}, nil
			case "push-design":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn1111\n"}, nil
			case "specs-tasks":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Generated specs and tasks.md"}),
				}, nil
			case "openspec-validate":
				if call.Cycle == 1 {
					return microvm.Result{ID: id, State: "failed", Stderr: "tasks.md missing checkbox"}, errors.New("exit status 1")
				}
				return microvm.Result{ID: id, State: "completed"}, nil
			case "specs-tasks-review":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Specs and tasks valid"}`}),
				}, nil
			case "plan-demo":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Wrote demo-plan.md"}),
				}, nil
			case "demo-plan-validate":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "open-wip-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=bbbb2222\n"}, nil
			case "implement":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("Applied tasks v%d", call.Cycle)}),
				}, nil
			case "code-review":
				verdict := workflowrt.ReviewVerdict{Verdict: "approve", Summary: "All OpenSpec, quality, and SAST checks clean"}
				if call.Cycle == 1 {
					verdict = workflowrt.ReviewVerdict{
						Verdict: "revise",
						Summary: "Path traversal check needed",
						Findings: []workflowrt.ReviewFinding{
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
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, verdict)}),
				}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Visual demo verified"}`}),
				}, nil
			case "push-pr":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: "HEAD_SHA=cccc3333\n",
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sb,
		Linear:  lin,
		Prompts: flowtest.MustTestPrompts(t),
		Forge: func(provider, remote string) (forge.Provider, error) {
			if provider != "forgejo" || !strings.Contains(remote, "forgejo.local") {
				t.Errorf("unexpected forge args: provider=%q remote=%q", provider, remote)
			}
			return fg, nil
		},
	}

	in := workflowrt.DevFlowInput{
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
		Models: workflowrt.DevFlowModels{
			Planner:      "gemini-4-neon-high",
			PlanReviewer: "gemini-4-neon-medium",
			Implementer:  "gemini-4-neon-high",
			CodeReviewer: "gemini-4-neon-medium",
		},
	}

	ctx := &flowtest.FakeDurableContext{}
	state, err := handleIntake(ctx, in, rt)
	if err != nil {
		t.Fatalf("handleIntake: %v", err)
	}
	if state.Branch != "hatchery/sac-299" || state.ChangeID != "sac-299" || state.ChangeDir != "openspec/changes/sac-299" || state.WorkspaceJobID != "job-intake-1" {
		t.Fatalf("unexpected intake state: %+v", state)
	}
	if !strings.Contains(sb.Calls[0].Req.Command, "http://10.200.0.1:8098/sachin/hatchery-test.git") {
		t.Fatalf("intake should clone VMGitRemote, got: %s", sb.Calls[0].Req.Command)
	}

	ctx.ParentState = state
	state, err = runTestPlanningDAG(ctx, in, rt)
	if err != nil {
		t.Fatalf("planning DAG: %v", err)
	}
	if state.ProposalCycles != 2 || state.DesignCycles != 1 || state.SpecTasksCycles != 2 || state.ProposalPRNumber != 42 || state.DesignPRNumber != 43 {
		t.Fatalf("unexpected OpenSpec plan state: %+v", state)
	}
	if !slices.Equal(fg.MergedPRs, []int{42, 43}) {
		t.Fatalf("expected Proposal PR #42 and Design PR #43 auto-merged, got %v", fg.MergedPRs)
	}

	ctx.ParentState = state
	state, err = handlePlanDemo(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handlePlanDemo: %v", err)
	}
	if state.DemoPlanCycles != 1 || !slices.Contains(state.Trace, "demo-plan-validate:1:pass") {
		t.Fatalf("unexpected plan-demo state: %+v", state)
	}

	ctx.ParentState = state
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
	if len(fg.CreatedPRs) != 3 || fg.CreatedPRs[0].Head != "hatchery/sac-299-proposal" || fg.CreatedPRs[1].Head != "hatchery/sac-299-design" || !fg.CreatedPRs[2].Draft || fg.CreatedPRs[2].Head != "hatchery/sac-299" {
		t.Fatalf("unexpected CreateDraftPR calls: %+v", fg.CreatedPRs)
	}
	if !strings.Contains(fg.CreatedPRs[2].Body, state.ProposalPRURL) || !strings.Contains(fg.CreatedPRs[2].Body, state.DesignPRURL) {
		t.Fatalf("draft PR body missing Proposal/Design PR URLs: %s", fg.CreatedPRs[2].Body)
	}

	ctx.ParentState = state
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
	if len(fg.SubmittedReviews) != 0 {
		t.Fatalf("expected quiet dev-flow code-review (0 PR review comments), got: %+v", fg.SubmittedReviews)
	}

	// Verify resume_from chaining across every sandbox step after intake.
	for i := 1; i < len(sb.Calls); i++ {
		if sb.Calls[i].Req.ResumeFrom == "" {
			t.Errorf("call %d (%s) missing ResumeFrom", i, sb.Calls[i].Stage)
		}
	}
	// Verify Linear state transitions: Planning -> Plan Review (proposal) -> Planning -> Plan Review (design) -> Planning (specs/tasks) -> In Progress.
	gotStates := make([]string, 0, len(lin.Moves))
	for _, m := range lin.Moves {
		gotStates = append(gotStates, m.State)
	}
	wantStates := []string{"Planning", "Plan Review", "Planning", "Plan Review", "Planning", "In Progress"}
	if !slices.Equal(gotStates, wantStates) {
		t.Fatalf("linear moves = %v, want %v", gotStates, wantStates)
	}
	inProgressMove := lin.Moves[len(lin.Moves)-1]
	wantComment := formatOpenWIPPRComment(state)
	if inProgressMove.Comment.CreateAsUser != "Hatchery" || inProgressMove.Comment.Body != wantComment {
		t.Fatalf("In Progress move comment = %+v, want persona=Hatchery body=%q", inProgressMove.Comment, wantComment)
	}
}

func TestDevFlowAuthEscalationAndDurableRetry(t *testing.T) {
	cases := []struct {
		name  string
		fail  func(call flowtest.RecordedSandboxCall) (microvm.Result, error)
		stage string
	}{
		{
			name:  "runner HTTP 412 precondition failed",
			stage: "propose",
			fail: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{}, &workflowrt.SandboxHTTPError{
					StatusCode: http.StatusPreconditionFailed,
					Status:     "412 Precondition Failed",
					Message:    "requested sandbox credential is not configured: agy-oauth-token",
				}
			},
		},
		{
			name:  "agy JSON ERROR authentication failed or timed out",
			stage: "propose",
			fail: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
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
			fail: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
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
			lin := &flowtest.FakeLinearClient{}
			sb := &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					if call.Stage == tc.stage && attempts == 0 {
						attempts++
						return tc.fail(call)
					}
					switch call.Stage {
					case "openspec-bootstrap", "design-sync-base", "specs-sync-base", "openspec-validate":
						return microvm.Result{ID: "job-" + call.Stage, State: "completed", Stdout: "HEAD_SHA=baseok1\n"}, nil
					case "push-proposal", "push-design":
						return microvm.Result{ID: "job-" + call.Stage, State: "completed", Stdout: "HEAD_SHA=planok1\n"}, nil
					}
					if strings.HasSuffix(call.Stage, "-review") {
						return microvm.Result{
							ID:     "job-review-ok",
							State:  "completed",
							Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`}),
						}, nil
					}
					return microvm.Result{
						ID:     "job-" + call.Stage + "-ok",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Recovered artifact"}),
					}, nil
				},
			}

			fg := &flowtest.FakeForgeProvider{
				ActivitySteps: []forge.PRActivity{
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

			ctx := &flowtest.FakeDurableContext{
				ParentState: workflowrt.DevFlowState{
					IssueID:        "SAC-299",
					Title:          "Auth escalation test",
					Repo:           "sachin/hatchery-test",
					BaseBranch:     "main",
					Branch:         "hatchery/sac-299",
					WorkspaceJobID: "job-intake-1",
				},
				WaitResults: []any{workflowrt.HumanGateResponse{IssueID: "SAC-299", Gate: "auth", Action: "resume"}},
			}
			in := workflowrt.DevFlowInput{IssueID: "SAC-299", WaitForHuman: true, MaxPlanCycles: 2}
			rt := workflowrt.Runtime{
				Sandbox: sb,
				Linear:  lin,
				Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
				Prompts: flowtest.MustTestPrompts(t),
			}

			state, err := runTestPlanningDAG(ctx, in, rt)
			if err != nil {
				t.Fatalf("planning DAG: %v", err)
			}
			if state.ProposalPRNumber != 42 || state.DesignPRNumber != 43 {
				t.Fatalf("unexpected plan state: %+v", state)
			}
			// Verify durable wait expression for auth gate.
			if len(ctx.WaitExprs) < 1 || ctx.WaitExprs[0] != "input.issue_id == 'SAC-299' && input.gate == 'auth'" {
				t.Fatalf("waitExprs = %v", ctx.WaitExprs)
			}
			// Verify retry used a fresh attempt stage and preserved the bootstrapped workspace disk.
			if len(sb.Calls) < 3 || sb.Calls[2].Stage != "propose-a1" || sb.Calls[2].Req.ResumeFrom != "job-openspec-bootstrap" {
				t.Fatalf("unexpected retry call: %+v", sb.Calls)
			}
			// Verify Linear moved to Needs Human with refresh command and then restored to Planning.
			if len(lin.Moves) < 2 || lin.Moves[0].State != "Needs Human" || !strings.Contains(lin.Moves[0].Comment.Body, "./deploy/sync-agy-oauth.sh") {
				t.Fatalf("unexpected Needs Human move: %+v", lin.Moves)
			}
			if lin.Moves[1].State != "Planning" {
				t.Fatalf("expected restore to Planning, got: %+v", lin.Moves[1])
			}
		})
	}
}

func TestDevFlowPlanPRReviseApproveAndAbort(t *testing.T) {
	t.Run("revise Proposal PR on REQUEST_CHANGES then approve+merge Proposal & Design PRs", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		var proposerPrompts []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "openspec-bootstrap", "design-sync-base", "specs-sync-base", "openspec-validate":
					return microvm.Result{ID: "job-" + call.Stage, State: "completed", Stdout: "HEAD_SHA=base001\n"}, nil
				case "push-proposal", "push-design":
					return microvm.Result{ID: "job-" + call.Stage, State: "completed", Stdout: "HEAD_SHA=plan001\n"}, nil
				case "push-proposal-feedback":
					return microvm.Result{ID: fmt.Sprintf("job-push-prop-fb-%d", call.Cycle), State: "completed", Stdout: "HEAD_SHA=prop002\n"}, nil
				case "proposal-review", "design-review", "specs-tasks-review":
					return microvm.Result{
						ID:     fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle),
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"artifact looks good"}`}),
					}, nil
				case "propose":
					proposerPrompts = append(proposerPrompts, call.Req.Command)
					return microvm.Result{
						ID:     fmt.Sprintf("job-prop-%d", call.Cycle),
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("# Proposal cycle %d", call.Cycle)}),
					}, nil
				default:
					return microvm.Result{
						ID:     fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle),
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "# Artifact"}),
					}, nil
				}
			},
		}

		t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
		fg := &flowtest.FakeForgeProvider{
			ActivitySteps: []forge.PRActivity{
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

		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-299",
				Title:          "Plan PR test",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-299",
				BotUsername:    "hatchery-bot",
				WorkspaceJobID: "job-intake-1",
			},
			ForgeWaitResults: []any{
				forge.PRWebhookEvent{Repo: "sachin/hatchery-test", PRNumber: 42, Action: "review_submitted"},
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			Prompts: flowtest.MustTestPrompts(t),
		}
		state, err := runTestPlanningDAG(ctx, workflowrt.DevFlowInput{IssueID: "SAC-299", WaitForHuman: true, MaxPlanCycles: 1}, rt)
		if err != nil {
			t.Fatalf("planning DAG: %v", err)
		}
		if state.ProposalFeedbackCycles != 1 || state.ProposalCycles != 2 || len(proposerPrompts) != 2 {
			t.Fatalf("unexpected proposal feedback state: cycles=%d fb=%d prompts=%d", state.ProposalCycles, state.ProposalFeedbackCycles, len(proposerPrompts))
		}
		if !slices.Equal(fg.MergedPRs, []int{42, 43}) {
			t.Fatalf("expected approved Proposal PR #42 and Design PR #43 to be auto-merged, got: %v", fg.MergedPRs)
		}
		if len(fg.PRComments) != 1 || !strings.Contains(fg.PRComments[0], "prop002") {
			t.Fatalf("expected reply comment on proposal PR with updated SHA, got: %+v", fg.PRComments)
		}
		gotStates := make([]string, 0, len(lin.Moves))
		for _, m := range lin.Moves {
			gotStates = append(gotStates, m.State)
		}
		wantStates := []string{"Plan Review", "Planning", "Plan Review", "Planning", "Plan Review", "Planning"}
		if !slices.Equal(gotStates, wantStates) {
			t.Fatalf("linear moves = %v, want %v", gotStates, wantStates)
		}
	})

	t.Run("close proposal PR without merging aborts and cancels Linear issue", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "openspec-bootstrap":
					return microvm.Result{ID: "job-boot-1", State: "completed"}, nil
				case "push-proposal":
					return microvm.Result{ID: "job-push-prop-1", State: "completed", Stdout: "HEAD_SHA=prop001\n"}, nil
				case "proposal-review":
					return microvm.Result{ID: "job-pr-1", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
				default:
					return microvm.Result{ID: "job-p-1", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "# Proposal"})}, nil
				}
			},
		}
		fg := &flowtest.FakeForgeProvider{
			ActivitySteps: []forge.PRActivity{
				{PR: forge.PullRequest{Number: 42, State: "closed", Merged: false}},
			},
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-299",
				Title:          "Proposal PR abort test",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-299",
				WorkspaceJobID: "job-intake-1",
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			Prompts: flowtest.MustTestPrompts(t),
		}
		_, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-299", WaitForHuman: true, MaxPlanCycles: 1}, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "proposal PR #42 closed without merging") {
			t.Fatalf("got err=%v, want proposal PR closed abort", err)
		}
		if !slices.ContainsFunc(lin.Moves, func(m flowtest.RecordedLinearMove) bool { return m.State == "Canceled" }) {
			t.Fatalf("expected move to Canceled on closed proposal PR, got: %+v", lin.Moves)
		}
	})

	t.Run("error branches for missing config, forge failures, and unchanged artifact reply", func(t *testing.T) {
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{IssueID: "SAC-299", Title: "Errs", Repo: "sachin/hatchery-test", BaseBranch: "main"},
		}
		if _, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-299"}, nil, workflowrt.Runtime{}); err == nil {
			t.Fatal("expected error when sandbox is nil")
		}
		if _, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-299"}, nil, workflowrt.Runtime{Sandbox: &flowtest.FakeSandboxRunner{}}); err == nil {
			t.Fatal("expected error when forge is nil")
		}
		if _, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-299"}, nil, workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{},
			Forge:   func(_, _ string) (forge.Provider, error) { return nil, errors.New("forge init boom") },
		}); err == nil || !strings.Contains(err.Error(), "init forge provider") {
			t.Fatalf("got err=%v, want init forge provider error", err)
		}

		// push-proposal failure
		sbPushFail := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "openspec-bootstrap":
					return microvm.Result{ID: "job-boot-1", State: "completed"}, nil
				case "push-proposal":
					return microvm.Result{}, errors.New("git push rejected")
				case "proposal-review":
					return microvm.Result{ID: "job-pr-1", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
				default:
					return microvm.Result{ID: "job-p-1", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "# Proposal"})}, nil
				}
			},
		}
		if _, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-299", MaxPlanCycles: 1}, nil, workflowrt.Runtime{
			Sandbox: sbPushFail,
			Forge:   func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
			Prompts: flowtest.MustTestPrompts(t),
		}); err == nil || !strings.Contains(err.Error(), "push branch") {
			t.Fatalf("got err=%v, want push branch error", err)
		}

		// CreateDraftPR failure
		sbOK := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "openspec-bootstrap":
					return microvm.Result{ID: "job-boot-1", State: "completed"}, nil
				case "push-proposal":
					return microvm.Result{ID: "job-push-1", State: "completed", Stdout: "HEAD_SHA=abc1\n"}, nil
				case "proposal-review":
					return microvm.Result{ID: "job-pr-1", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
				default:
					return microvm.Result{ID: "job-p-1", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "# Proposal"})}, nil
				}
			},
		}
		if _, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-299", MaxPlanCycles: 1}, nil, workflowrt.Runtime{
			Sandbox: sbOK,
			Prompts: flowtest.MustTestPrompts(t),
			Forge: func(_, _ string) (forge.Provider, error) {
				return &flowtest.FakeForgeProvider{CreateErr: errors.New("pr boom")}, nil
			},
		}); err == nil || !strings.Contains(err.Error(), "create Proposal PR") {
			t.Fatalf("got err=%v, want create Proposal PR error", err)
		}

		// WaitForForgeEvent error in observeArtifactPRSurface
		errCtx := &flowtest.FakeDurableContext{WaitErr: errors.New("wait boom")}
		st := workflowrt.DevFlowState{IssueID: "SAC-299", Repo: "sachin/hatchery-test", ProposalPRNumber: 42}
		_, err := observeArtifactPRSurface(errCtx, workflowrt.Runtime{}, workflowrt.DevFlowInput{}, &flowtest.FakeForgeProvider{
			ActivitySteps: []forge.PRActivity{{PR: forge.PullRequest{Number: 42, State: "open"}}},
		}, st, proposalStageConfig(&st), "hatchery-bot")
		if err == nil || !strings.Contains(err.Error(), "wait for PR event") {
			t.Fatalf("got err=%v, want wait for PR event error", err)
		}

		// Unchanged artifact reply formatting
		reply := formatArtifactPRFeedbackReply("Proposal", 1, "pr_comment", workflowrt.ReviewVerdict{Verdict: "approve", Summary: "No edits needed"}, "openspec/changes/sac-299/proposal.md", "abc1", false)
		if !strings.Contains(reply, "No changes were needed to `openspec/changes/sac-299/proposal.md`.") {
			t.Fatalf("unexpected unchanged artifact reply: %s", reply)
		}
	})
}

func TestParseAgyOutputAndFullLogFallback(t *testing.T) {
	noisy := "jetski: warning line\n{\"status\":\"SUCCESS\",\"response\":\"hello\"}\n"
	out, err := workflowrt.ParseAgyOutput(noisy)
	if err != nil || out.Response != "hello" {
		t.Fatalf("workflowrt.ParseAgyOutput noisy = (%+v, %v)", out, err)
	}

	fenced := "```json\n{\"verdict\":\"REVISE\",\"summary\":\"Fix nil check\",\"issues\":[\"nil guard\"]}\n```"
	verdict, err := workflowrt.ParseReviewVerdict(fenced)
	if err != nil || verdict.Verdict != "revise" || verdict.Feedback != "nil guard" {
		t.Fatalf("workflowrt.ParseReviewVerdict fenced = (%+v, %v)", verdict, err)
	}

	prosePrefixed := "I'm going to inspect the repository state.\n{\"verdict\":\"approve\",\"summary\":\"Looks good\"}\n"
	verdict, err = workflowrt.ParseReviewVerdict(prosePrefixed)
	if err != nil || verdict.Verdict != "approve" || verdict.Summary != "Looks good" {
		t.Fatalf("workflowrt.ParseReviewVerdict prosePrefixed = (%+v, %v)", verdict, err)
	}

	structuredVerdict, err := workflowrt.ParseAgyReviewVerdict(workflowrt.AgyJSONOutput{
		Status:           "SUCCESS",
		Response:         "I'm going to inspect the repo.",
		StructuredOutput: []byte(`{"verdict":"approve","summary":"Structured OK"}`),
	})
	if err != nil || structuredVerdict.Verdict != "approve" || structuredVerdict.Summary != "Structured OK" {
		t.Fatalf("workflowrt.ParseAgyReviewVerdict structured = (%+v, %v)", structuredVerdict, err)
	}

	sb := &flowtest.FakeSandboxRunner{
		Logs: map[string]string{
			"job-1/stdout.log": `{"status":"SUCCESS","response":"full log content"}`,
		},
	}
	stdout, _ := workflowrt.ReadFullStepLogs(context.Background(), sb, microvm.Result{
		ID:          "job-1",
		Stdout:      "truncated...",
		StdoutBytes: 5000,
	})
	if !strings.Contains(stdout, "full log content") {
		t.Fatalf("expected full stdout log fetch, got %q", stdout)
	}
}

func TestDevFlowCIAndFixEscalationAndRecovery(t *testing.T) {
	lin := &flowtest.FakeLinearClient{}
	fg := &flowtest.FakeForgeProvider{
		CiResponses: []forge.CIStatus{
			{State: forge.CIStatePending, Summary: "checks in progress"},
			{State: forge.CIStateFailure, Summary: "unit tests failed"},
			{State: forge.CIStateFailure, Summary: "lint failed"},
			{State: forge.CIStateSuccess, Summary: "all checks passed"},
		},
		FailingLogs: "FAIL TestDivide: panic divide by zero",
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "fix-ci":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Fixed CI failure"}),
				}, nil
			case "push-ci-fix":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: fmt.Sprintf("HEAD_SHA=fixsha%d\n", call.Cycle),
				}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sb,
		Linear:  lin,
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		Prompts: flowtest.MustTestPrompts(t),
	}
	in := workflowrt.DevFlowInput{
		IssueID:      "SAC-300",
		MaxCICycles:  2,
		WaitForHuman: true,
	}
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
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
		WaitResults: []any{workflowrt.HumanGateResponse{IssueID: "SAC-300", Gate: "ci-escalation", Action: "resume", Feedback: "Guard zero divisor"}},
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
	if len(ctx.WaitExprs) != 1 || ctx.WaitExprs[0] != "input.issue_id == 'SAC-300' && input.gate == 'ci-escalation'" {
		t.Fatalf("unexpected waitExprs: %v", ctx.WaitExprs)
	}
}

func TestDevFlowPRReviewSurfaceAllInputTypes(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	lin := &flowtest.FakeLinearClient{}
	fg := &flowtest.FakeForgeProvider{
		MarkReadyResp: forge.PullRequest{
			Number:  12,
			Title:   "SAC-300: Demo",
			HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/12",
			HeadSHA: "sha-initial",
			State:   "open",
		},
		ActivitySteps: []forge.PRActivity{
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

	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "pr-feedback":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("Addressed feedback round %d", call.Cycle)}),
				}, nil
			case "code-review":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"clean"}`}),
				}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"demo refreshed"}`}),
				}, nil
			case "demo-bundle":
				return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
			case "push-pr-feedback":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: fmt.Sprintf("HEAD_SHA=sha-fb-%d\n", call.Cycle),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sb,
		Linear:  lin,
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		Prompts: flowtest.MustTestPrompts(t),
	}
	in := workflowrt.DevFlowInput{
		IssueID:       "SAC-300",
		BotUsername:   "hatchery-bot",
		MaxImplCycles: 2,
		MaxCICycles:   2,
		WaitForHuman:  true,
	}
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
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
	if fg.MarkReadyCalls != 1 {
		t.Fatalf("markReadyCalls = %d, want 1", fg.MarkReadyCalls)
	}
	if len(ctx.ForgeWaitEvents) != 1 || ctx.ForgeWaitEvents[0] != forge.PREventKey {
		t.Fatalf("expected 1 forge:pr:event wait, got %v", ctx.ForgeWaitEvents)
	}
	if len(fg.PRComments) != 2 {
		t.Fatalf("expected 2 bot reply comments on PR, got %v", fg.PRComments)
	}
	if fg.CiCall != 2 {
		t.Fatalf("expected CI re-observed after both feedback pushes, got %d", fg.CiCall)
	}
	if !slices.Equal(fg.MergedPRs, []int{12}) {
		t.Fatalf("expected approved Code PR #12 to be auto-merged, got %v", fg.MergedPRs)
	}
}

func TestDevFlowPRReviewMergedAndClosed(t *testing.T) {
	// Direct merge on Git host proceeds as approved.
	fgMerged := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{PR: forge.PullRequest{Number: 5, State: "closed", Merged: true}},
		},
	}
	rtMerged := workflowrt.Runtime{
		Sandbox: &flowtest.FakeSandboxRunner{},
		Linear:  &flowtest.FakeLinearClient{},
		Forge:   func(_, _ string) (forge.Provider, error) { return fgMerged, nil },
	}
	ctx := &flowtest.FakeDurableContext{ParentState: workflowrt.DevFlowState{IssueID: "SAC-300", Repo: "sachin/hatchery-test", PRNumber: 5, Branch: "hatchery/sac-300"}}
	state, err := handlePRReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-300", WaitForHuman: true}, nil, rtMerged)
	if err != nil || !state.PRApproved {
		t.Fatalf("merged PR = (%+v, %v), want approved", state, err)
	}

	// Closed without merge aborts and moves Linear issue to Canceled.
	linClosed := &flowtest.FakeLinearClient{}
	fgClosed := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{PR: forge.PullRequest{Number: 6, State: "closed", Merged: false}},
		},
	}
	rtClosed := workflowrt.Runtime{
		Sandbox: &flowtest.FakeSandboxRunner{},
		Linear:  linClosed,
		Forge:   func(_, _ string) (forge.Provider, error) { return fgClosed, nil },
	}
	ctxClosed := &flowtest.FakeDurableContext{ParentState: workflowrt.DevFlowState{IssueID: "SAC-300", Repo: "sachin/hatchery-test", PRNumber: 6, Branch: "hatchery/sac-300"}}
	if _, err := handlePRReview(ctxClosed, workflowrt.DevFlowInput{IssueID: "SAC-300", WaitForHuman: true}, nil, rtClosed); err == nil || !strings.Contains(err.Error(), "closed without merging") {
		t.Fatalf("expected closed PR abort error, got %v", err)
	}
	if !slices.ContainsFunc(linClosed.Moves, func(m flowtest.RecordedLinearMove) bool { return m.State == "Canceled" }) {
		t.Fatalf("expected Linear move to Canceled, got %+v", linClosed.Moves)
	}
}

func TestDevFlowConcludeWiredAndErrors(t *testing.T) {
	lin := &flowtest.FakeLinearClient{}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("HandleConclude must not invoke workflowrt.SandboxRunner.RunStep, got stage %q", call.Stage)
			return microvm.Result{}, nil
		},
	}

	rt := workflowrt.Runtime{Sandbox: sb, Linear: lin}
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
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

	state, err := HandleConclude(ctx, workflowrt.DevFlowInput{IssueID: "SAC-300"}, nil, rt)
	if err != nil {
		t.Fatalf("HandleConclude: %v", err)
	}
	if len(sb.Calls) != 0 {
		t.Fatalf("expected zero sandbox calls in HandleConclude, got %d", len(sb.Calls))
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
	gotStates := make([]string, 0, len(lin.Moves))
	for _, m := range lin.Moves {
		gotStates = append(gotStates, m.State)
	}
	if !slices.Equal(gotStates, []string{"Concluding", "Done"}) {
		t.Fatalf("linear moves = %v, want [Concluding Done]", gotStates)
	}
	if lin.Moves[1].Comment.CreateAsUser != "Hatchery Concluder" || lin.Moves[1].Comment.Body != state.Report {
		t.Fatalf("unexpected Done Linear move comment: %+v", lin.Moves[1].Comment)
	}

	// Verify pure-Go conclude also works with nil sandbox and minimal state fields.
	minCtx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
			IssueID: "SAC-301",
			Repo:    "sachin/hatchery-test",
			Trace:   []string{"Linear:Concluding"},
		},
	}
	minState, err := HandleConclude(minCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{})
	if err != nil {
		t.Fatalf("HandleConclude minimal: %v", err)
	}
	if !strings.Contains(minState.Report, "- **Delivered:** `SAC-301`\n") ||
		!strings.Contains(minState.Report, "- **Repository:** `sachin/hatchery-test` (`main`)\n") ||
		!strings.Contains(minState.Report, "- **OpenSpec Change:** `sac-301`\n") ||
		strings.Contains(minState.Report, "Pull Requests") {
		t.Fatalf("unexpected minimal completion report:\n%s", minState.Report)
	}
	emptyIDReport := formatDevFlowCompletionReport(workflowrt.DevFlowState{Repo: "sachin/hatchery-test"})
	if strings.Contains(emptyIDReport, "OpenSpec") {
		t.Fatalf("expected no OpenSpec line when IssueID/ChangeID/ArchivedChangeDir empty:\n%s", emptyIDReport)
	}

	// Verify Linear error propagation on Concluding and Done transitions.
	linErr := errors.New("linear API unavailable")
	if _, err := HandleConclude(
		&flowtest.FakeDurableContext{ParentState: workflowrt.DevFlowState{IssueID: "SAC-302"}},
		workflowrt.DevFlowInput{},
		nil,
		workflowrt.Runtime{Linear: &flowtest.FakeLinearClient{MoveErr: linErr}},
	); !errors.Is(err, linErr) {
		t.Fatalf("HandleConclude Concluding move err = %v, want %v", err, linErr)
	}
	if _, err := HandleConclude(
		&flowtest.FakeDurableContext{ParentState: workflowrt.DevFlowState{IssueID: "SAC-302", Trace: []string{"Linear:Concluding"}}},
		workflowrt.DevFlowInput{},
		nil,
		workflowrt.Runtime{Linear: &flowtest.FakeLinearClient{MoveErr: linErr}},
	); !errors.Is(err, linErr) {
		t.Fatalf("HandleConclude Done move err = %v, want %v", err, linErr)
	}

	baseURL, err := workflowrt.ForgeBaseURLFromRemote("https://homedesktop.tailde98db.ts.net:8460/sachin/hatchery-test.git")
	if err != nil || baseURL != "https://homedesktop.tailde98db.ts.net:8460" {
		t.Fatalf("workflowrt.ForgeBaseURLFromRemote = (%q, %v)", baseURL, err)
	}

	wantErr := errors.New("event wait failed")
	errCtx := &flowtest.FakeDurableContext{WaitErr: wantErr, ParentErr: wantErr}
	var trace []string
	if _, err := workflowrt.WaitHumanGate(errCtx, workflowrt.DevFlowInput{WaitForHuman: true}, "ENG-9", "plan", &trace); !errors.Is(err, wantErr) {
		t.Fatalf("workflowrt.WaitHumanGate err = %v, want %v", err, wantErr)
	}
	if _, err := handleOpenWIPPR(errCtx, workflowrt.DevFlowInput{}, &hatchet.Task{}, workflowrt.Runtime{Sandbox: &flowtest.FakeSandboxRunner{}, Forge: func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil }}); !errors.Is(err, wantErr) {
		t.Fatalf("handleOpenWIPPR parent err = %v, want %v", err, wantErr)
	}
	if _, err := HandleConclude(errCtx, workflowrt.DevFlowInput{}, &hatchet.Task{}, workflowrt.Runtime{}); !errors.Is(err, wantErr) {
		t.Fatalf("HandleConclude parent err = %v, want %v", err, wantErr)
	}
}

func TestDevFlowArchiveChangePostPRApproval(t *testing.T) {
	lin := &flowtest.FakeLinearClient{}
	fg := &flowtest.FakeForgeProvider{}
	var archivePrompts []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "demo-bundle":
				return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
			case "archive-checkout":
				if !strings.Contains(call.Req.Command, "git 'archive-checkout' '--base' 'main'") {
					t.Fatalf("unexpected archive-checkout command: %s", call.Req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=merged01\n"}, nil
			case "openspec-archive":
				archivePrompts = append(archivePrompts, call.Req.Command)
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Synced specs and archived sac-300"}),
				}, nil
			case "archive-push":
				if !strings.Contains(call.Req.Command, "git 'archive-push'") || !strings.Contains(call.Req.Command, "'--change-id' 'sac-300'") {
					t.Fatalf("unexpected archive-push command: %s", call.Req.Command)
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: "ARCHIVE_PUSHED=true\nHEAD_SHA=arch0001\nARCHIVED_DIR=openspec/changes/archive/2026-12-07-sac-300\n",
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sb,
		Linear:  lin,
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		Prompts: flowtest.MustTestPrompts(t),
	}
	in := workflowrt.DevFlowInput{IssueID: "SAC-300", WaitForHuman: false}
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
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
	if !state.PRApproved || !slices.Equal(fg.MergedPRs, []int{12}) {
		t.Fatalf("expected auto-approved PR #12 to be merged before archive-change, got state=%+v merged=%v", state, fg.MergedPRs)
	}

	ctx.ParentState = state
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

	ctx.ParentState = state
	callsBeforeConclude := len(sb.Calls)
	state, err = HandleConclude(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("HandleConclude after handleArchiveChange: %v", err)
	}
	if len(sb.Calls) != callsBeforeConclude {
		t.Fatalf("expected zero sandbox calls during HandleConclude, got %d new calls", len(sb.Calls)-callsBeforeConclude)
	}
	if state.HeadSHA != "arch0001" || state.CompoundLog != "Deferred to daily compound-flow" || !strings.Contains(state.Report, "openspec/changes/archive/2026-12-07-sac-300") {
		t.Fatalf("unexpected state after archive+conclude: %+v", state)
	}
	gotStates := make([]string, 0, len(lin.Moves))
	for _, m := range lin.Moves {
		gotStates = append(gotStates, m.State)
	}
	if !slices.Equal(gotStates, []string{"PR Review", "Concluding", "Done"}) {
		t.Fatalf("linear moves = %v, want [PR Review Concluding Done]", gotStates)
	}

	if _, err := handleArchiveChange(ctx, in, nil, workflowrt.Runtime{}); err == nil {
		t.Fatal("expected error when sandbox runner is nil")
	}
}

func TestDevFlowHybridMacOSAndLocalCI(t *testing.T) {
	lin := &flowtest.FakeLinearClient{}
	fg := &flowtest.FakeForgeProvider{}
	var linuxStages []string
	var macStages []string
	verifyAttempts := 0

	linuxSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			linuxStages = append(linuxStages, call.Stage)
			id := fmt.Sprintf("linux-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "intake", "openspec-bootstrap", "design-sync-base", "specs-sync-base", "openspec-validate":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base001\n"}, nil
			case "propose", "design", "specs-tasks":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "iOS OpenSpec artifact"})}, nil
			case "proposal-review", "design-review", "specs-tasks-review":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"ok"}`)})}, nil
			case "plan-demo":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "iOS demo plan"})}, nil
			case "demo-plan-validate":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "push-proposal", "push-design":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=plan001\n"}, nil
			case "open-wip-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=open001\n"}, nil
			case "archive-checkout":
				if call.Req.ResumeFrom != "linux-open-wip-pr-1" {
					t.Fatalf("archive-checkout ResumeFrom = %q, want linux-open-wip-pr-1", call.Req.ResumeFrom)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=main001\n"}, nil
			case "openspec-archive":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "archived ios-1 on main"})}, nil
			case "archive-push":
				return microvm.Result{ID: id, State: "completed", Stdout: "ARCHIVE_PUSHED=true\nHEAD_SHA=arch001\nARCHIVED_DIR=openspec/changes/archive/2026-12-07-ios-1\n"}, nil
			default:
				t.Fatalf("unexpected linux stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	macSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			macStages = append(macStages, call.Stage)
			id := fmt.Sprintf("mac-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "macos-checkout":
				if !strings.Contains(call.Req.Command, "https://forgejo.local/sachin/ios-app.git") || !strings.Contains(call.Req.Command, "xcodegen") {
					t.Fatalf("unexpected macos-checkout command: %s", call.Req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=open001\n"}, nil
			case "implement":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "implemented swift code"})}, nil
			case "code-review":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"swift ok"}`)})}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"ios demo ok"}`)})}, nil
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
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "fixed swift test"})}, nil
			case "push-ci-fix":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=fix001\n"}, nil
			default:
				t.Fatalf("unexpected mac stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox:      linuxSB,
		MacOSSandbox: macSB,
		Linear:       lin,
		Forge:        func(_, _ string) (forge.Provider, error) { return fg, nil },
		Prompts:      flowtest.MustTestPrompts(t),
	}
	in := workflowrt.DevFlowInput{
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

	ctx := &flowtest.FakeDurableContext{}
	state, err := handleIntake(ctx, in, rt)
	if err != nil {
		t.Fatalf("intake: %v", err)
	}
	ctx.ParentState = state
	state, err = runTestPlanningDAG(ctx, in, rt)
	if err != nil {
		t.Fatalf("planning DAG: %v", err)
	}
	ctx.ParentState = state
	state, err = handlePlanDemo(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("plan-demo: %v", err)
	}
	ctx.ParentState = state
	state, err = handleOpenWIPPR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("open-wip-pr: %v", err)
	}
	ctx.ParentState = state
	state, err = handleApplyChange(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("apply-change: %v", err)
	}
	ctx.ParentState = state
	state, err = handleCIAndFix(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("ci-and-fix: %v", err)
	}
	ctx.ParentState = state
	state, err = handleCodeReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("code-review: %v", err)
	}
	ctx.ParentState = state
	state, err = handlePRReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("pr-review: %v", err)
	}
	ctx.ParentState = state
	state, err = handleArchiveChange(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("archive-change: %v", err)
	}
	ctx.ParentState = state
	state, err = HandleConclude(ctx, in, nil, rt)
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
	verdict, err := workflowrt.ParseReviewVerdict(`{
		"verdict": "revise",
		"summary": "Found 2 issues across OpenSpec and SAST passes",
		"findings": [
			{"category": "security", "severity": "high", "path": "handler.go", "line": 27, "title": "Unbounded body", "message": "Wrap r.Body with http.MaxBytesReader"},
			{"category": "openspec", "severity": "medium", "path": "openspec/changes/sac-1/tasks.md", "message": "Task 2.1 checkbox still unchecked"}
		]
	}`)
	if err != nil {
		t.Fatalf("workflowrt.ParseReviewVerdict: %v", err)
	}
	if verdict.Verdict != "revise" || len(verdict.Findings) != 2 || !strings.Contains(verdict.Feedback, "handler.go:27") {
		t.Fatalf("unexpected parsed verdict: %+v", verdict)
	}

	// Fallback 1: inline comment rejected (422) -> retries body-only SubmitPRReview.
	fgInlineFail := &flowtest.FakeForgeProvider{
		SubmitReviewErrs: []error{errors.New("422 line outside diff hunk")},
	}
	st := workflowrt.DevFlowState{Repo: "sachin/hatchery-test", PRNumber: 9, HeadSHA: "abcdef123456"}
	if err := PostAutomatedCodeReviewToPR(context.Background(), fgInlineFail, st, 1, verdict); err != nil {
		t.Fatalf("postAutomatedCodeReviewToPR inline fallback: %v", err)
	}
	if len(fgInlineFail.SubmittedReviews) != 2 || len(fgInlineFail.SubmittedReviews[0].Comments) != 1 || len(fgInlineFail.SubmittedReviews[1].Comments) != 0 {
		t.Fatalf("expected retry without inline comments, got: %+v", fgInlineFail.SubmittedReviews)
	}

	// Fallback 2: SubmitPRReview fails completely -> falls back to CreatePRComment.
	fgReviewFail := &flowtest.FakeForgeProvider{
		SubmitReviewErrs: []error{errors.New("reviews endpoint unavailable"), errors.New("reviews endpoint unavailable")},
	}
	if err := PostAutomatedCodeReviewToPR(context.Background(), fgReviewFail, st, 1, verdict); err != nil {
		t.Fatalf("postAutomatedCodeReviewToPR comment fallback: %v", err)
	}
	if len(fgReviewFail.PRComments) != 1 || !strings.Contains(fgReviewFail.PRComments[0], "REVISIONS NEEDED") {
		t.Fatalf("expected fallback PR comment, got: %+v", fgReviewFail.PRComments)
	}

	bootCmd := workflowrt.BuildBootstrapOpenSpecCommand("main", "hatchery/sac-1-proposal", "sac-1")
	if !strings.Contains(bootCmd, "openspec init --tools none") || !strings.Contains(bootCmd, "schema: spec-driven") {
		t.Fatalf("unexpected bootstrap cmd:\n%s", bootCmd)
	}
	valCmd := workflowrt.BuildValidateOpenSpecCommand("sac-1", "openspec/changes/sac-1")
	if !strings.Contains(valCmd, "openspec validate 'sac-1' --strict") {
		t.Fatalf("unexpected validate cmd:\n%s", valCmd)
	}
	if got := workflowrt.ParseArchivedDir("HEAD_SHA=abc\nARCHIVED_DIR=openspec/changes/archive/2026-12-07-sac-1\n"); got != "openspec/changes/archive/2026-12-07-sac-1" {
		t.Fatalf("workflowrt.ParseArchivedDir = %q", got)
	}
}

func TestDevFlow_ProjectRootfsImagePropagationAndRefresh(t *testing.T) {
	const (
		imgV1 = "sachin-hatchery-1111111111111111.ext4"
		imgV2 = "sachin-hatchery-2222222222222222.ext4"
		imgV3 = "sachin-hatchery-3333333333333333.ext4"
	)

	t.Run("explicit project dockerfile, propagation across all stages, and refresh on revision", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			Issue: linear.Issue{Identifier: "SAC-395", Title: "Wire project rootfs"},
		}
		fg := &flowtest.FakeForgeProvider{}
		verifyAttempts := 0
		sb := &flowtest.FakeSandboxRunner{
			EnsureFn: func(workspaceJobID, repo, dockerfile string) (string, error) {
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
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("fc-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "intake":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base001\n"}, nil
				case "propose", "design", "specs-tasks", "plan-demo", "implement", "fix-ci", "openspec-archive":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
				case "proposal-review", "design-review", "specs-tasks-review", "code-review", "demo-verify":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"ok"}`)})}, nil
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

		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			Prompts: flowtest.MustTestPrompts(t),
			Projects: map[string]linear.ProjectConfig{
				"hatchery": {
					Repo:       "sachin/hatchery",
					Dockerfile: "deploy/ci.Dockerfile",
				},
			},
		}
		// Leave in.Dockerfile empty to also verify rt.Projects fallback by Repo.
		in := workflowrt.DevFlowInput{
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

		ctx := &flowtest.FakeDurableContext{}
		state, err := handleIntake(ctx, in, rt)
		if err != nil {
			t.Fatalf("intake: %v", err)
		}
		if state.Dockerfile != "deploy/ci.Dockerfile" || state.RootfsImage != imgV1 {
			t.Fatalf("post-intake Dockerfile=%q RootfsImage=%q, want deploy/ci.Dockerfile and %s", state.Dockerfile, state.RootfsImage, imgV1)
		}
		ctx.ParentState = state
		state, err = runTestPlanningDAG(ctx, in, rt)
		if err != nil {
			t.Fatalf("planning DAG: %v", err)
		}
		ctx.ParentState = state
		state, err = handlePlanDemo(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("plan-demo: %v", err)
		}
		ctx.ParentState = state
		state, err = handleOpenWIPPR(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("open-wip-pr: %v", err)
		}
		ctx.ParentState = state
		state, err = handleApplyChange(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("apply-change: %v", err)
		}
		if state.RootfsImage != imgV2 {
			t.Fatalf("post-impl RootfsImage = %q, want refreshed %s", state.RootfsImage, imgV2)
		}
		ctx.ParentState = state
		state, err = handleCIAndFix(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("ci-and-fix: %v", err)
		}
		if state.RootfsImage != imgV3 {
			t.Fatalf("post-ci RootfsImage = %q, want refreshed %s", state.RootfsImage, imgV3)
		}
		ctx.ParentState = state
		state, err = handleCodeReview(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("code-review: %v", err)
		}
		ctx.ParentState = state
		state, err = handlePRReview(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("pr-review: %v", err)
		}
		ctx.ParentState = state
		state, err = handleArchiveChange(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("archive-change: %v", err)
		}
		ctx.ParentState = state
		state, err = HandleConclude(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("conclude: %v", err)
		}

		// Verify EnsureImage was called at intake + after apply-change push + after ci fix push.
		if len(sb.EnsureCalls) != 3 {
			t.Fatalf("ensureCalls = %+v, want 3 calls", sb.EnsureCalls)
		}

		// Verify every Firecracker call got the expected image version.
		seenVerifyCI := 0
		for _, call := range sb.Calls {
			switch call.Stage {
			case "intake":
				if call.Req.Image != "" {
					t.Errorf("intake clone should use default rootfs, got Image=%q", call.Req.Image)
				}
			case "openspec-bootstrap", "propose", "proposal-review", "push-proposal",
				"design-sync-base", "design", "design-review", "push-design",
				"specs-sync-base", "specs-tasks", "openspec-validate", "specs-tasks-review",
				"plan-demo", "demo-plan-validate", "open-wip-pr", "implement", "push-pr":
				if call.Req.Image != imgV1 {
					t.Errorf("stage %s cycle %d Image=%q, want %s", call.Stage, call.Cycle, call.Req.Image, imgV1)
				}
			case "fix-ci", "push-ci-fix":
				if call.Req.Image != imgV2 {
					t.Errorf("stage %s cycle %d Image=%q, want %s", call.Stage, call.Cycle, call.Req.Image, imgV2)
				}
			case "code-review", "demo-verify":
				if call.Req.Image != imgV3 {
					t.Errorf("stage %s cycle %d Image=%q, want %s", call.Stage, call.Cycle, call.Req.Image, imgV3)
				}
			case "verify-ci":
				seenVerifyCI++
				want := imgV2
				if seenVerifyCI == 2 {
					want = imgV3
				}
				if call.Req.Image != want {
					t.Errorf("verify-ci #%d Image=%q, want %s", seenVerifyCI, call.Req.Image, want)
				}
			case "demo-run":
				if call.Req.Image != imgV3 {
					t.Errorf("demo-run cycle %d Image=%q, want %s", call.Cycle, call.Req.Image, imgV3)
				}
			case "demo-bundle", "archive-checkout", "openspec-archive", "archive-push":
				if call.Req.Image != imgV3 {
					t.Errorf("stage %s Image=%q, want %s", call.Stage, call.Req.Image, imgV3)
				}
			}
		}
		if state.FinalState != "Done" {
			t.Fatalf("FinalState = %q, want Done", state.FinalState)
		}
	})

	t.Run("convention .hatchery/Dockerfile auto-detection and default rootfs fallback", func(t *testing.T) {
		autoSB := &flowtest.FakeSandboxRunner{
			EnsureFn: func(_, _, dockerfile string) (string, error) {
				if dockerfile != "" {
					t.Errorf("expected empty explicit dockerfile for convention auto-detect, got %q", dockerfile)
				}
				return "sachin-app-aaaaaaaaaaaaaaaa.ext4", nil
			},
		}
		in := workflowrt.DevFlowInput{
			IssueID:     "SAC-395A",
			GitRemote:   "https://forgejo.local/sachin/app.git",
			VMGitRemote: "http://10.200.0.1:8098/sachin/app.git",
			Repo:        "sachin/app",
		}
		st, err := handleIntake(&flowtest.FakeDurableContext{}, in, workflowrt.Runtime{Sandbox: autoSB})
		if err != nil {
			t.Fatalf("auto-detect intake: %v", err)
		}
		if st.RootfsImage != "sachin-app-aaaaaaaaaaaaaaaa.ext4" || len(autoSB.EnsureCalls) != 1 {
			t.Fatalf("auto-detect state=%+v ensureCalls=%+v", st, autoSB.EnsureCalls)
		}

		// Fallback to default rootfs.ext4 when runner returns "".
		fallbackSB := &flowtest.FakeSandboxRunner{
			EnsureFn: func(_, _, _ string) (string, error) { return "", nil },
		}
		stFallback, err := handleIntake(&flowtest.FakeDurableContext{}, in, workflowrt.Runtime{Sandbox: fallbackSB})
		if err != nil {
			t.Fatalf("fallback intake: %v", err)
		}
		if stFallback.RootfsImage != "" || len(fallbackSB.EnsureCalls) != 1 {
			t.Fatalf("fallback state=%+v ensureCalls=%+v", stFallback, fallbackSB.EnsureCalls)
		}

		// EnsureImage failure fails intake cleanly.
		errSB := &flowtest.FakeSandboxRunner{
			EnsureFn: func(_, _, _ string) (string, error) { return "", errors.New("docker build failed") },
		}
		if _, err := handleIntake(&flowtest.FakeDurableContext{}, in, workflowrt.Runtime{Sandbox: errSB}); err == nil || !strings.Contains(err.Error(), "docker build failed") {
			t.Fatalf("expected ensure error, got %v", err)
		}
	})

	t.Run("macos code_runner skips EnsureImage and clears effectiveRootfsImage", func(t *testing.T) {
		sb := &flowtest.FakeSandboxRunner{
			EnsureFn: func(_, _, _ string) (string, error) {
				t.Fatal("EnsureImage must not be called for code_runner=macos")
				return "", nil
			},
		}
		in := workflowrt.DevFlowInput{
			IssueID:    "IOS-99",
			GitRemote:  "https://forgejo.local/sachin/ios.git",
			Repo:       "sachin/ios",
			CodeRunner: "macos",
			Dockerfile: "deploy/ci.Dockerfile",
		}
		st, err := handleIntake(&flowtest.FakeDurableContext{}, in, workflowrt.Runtime{Sandbox: sb})
		if err != nil {
			t.Fatalf("macos intake: %v", err)
		}
		if st.RootfsImage != "" || len(sb.EnsureCalls) != 0 {
			t.Fatalf("expected empty RootfsImage and 0 ensure calls, got image=%q calls=%d", st.RootfsImage, len(sb.EnsureCalls))
		}
		st.RootfsImage = "should-be-ignored-1111111111111111.ext4"
		if got := st.EffectiveRootfsImage(); got != "" {
			t.Fatalf("effectiveRootfsImage for macos = %q, want empty", got)
		}
	})
}

func TestDevFlowDAGRegistersOpenWIPPR(t *testing.T) {
	client := flowtest.NewTestHatchetClient(t)
	wf, tasks := buildDevFlow(client, workflowrt.Runtime{})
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
	if got[5] != workflowrt.DevFlowOpenWIPPRNode {
		t.Fatalf("dev-flow node 6 = %q, want %q", got[5], workflowrt.DevFlowOpenWIPPRNode)
	}
	if slices.Contains(got, "open-pr") {
		t.Fatalf("dev-flow DAG must not register open-pr: %v", got)
	}

	// Verify per-repo serialization is attached strictly to archive-change on dev-flow.
	archConc := archiveChangeConcurrency()
	if archConc == nil || archConc.Expression != workflowrt.BugFlowRepoConcurrencyExpr {
		t.Fatalf("archiveChangeConcurrency expression = %+v, want %q", archConc, workflowrt.BugFlowRepoConcurrencyExpr)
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
				task.Concurrency[0].Expression != workflowrt.BugFlowRepoConcurrencyExpr ||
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
}

func TestFormatOpenWIPPRComment(t *testing.T) {
	cases := []struct {
		name  string
		state workflowrt.DevFlowState
		want  string
	}{
		{
			name: "positive PR number",
			state: workflowrt.DevFlowState{
				PRNumber: 42,
				PRURL:    "https://forgejo.local/org/repo/pulls/42",
			},
			want: "WIP Draft PR #42 opened (follow implementation commits live): https://forgejo.local/org/repo/pulls/42",
		},
		{
			name: "zero PR number omits #0",
			state: workflowrt.DevFlowState{
				PRNumber: 0,
				PRURL:    "https://forgejo.local/org/repo/pulls/pending",
			},
			want: "WIP Draft PR opened (follow implementation commits live): https://forgejo.local/org/repo/pulls/pending",
		},
		{
			name: "negative PR number omits #",
			state: workflowrt.DevFlowState{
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
	baseParentState := func() workflowrt.DevFlowState {
		return workflowrt.DevFlowState{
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
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "open-wip-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=wip0042\n"}, nil
				case "implement":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Implemented tasks"}),
					}, nil
				case "push-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=impl0042\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		fg := &flowtest.FakeForgeProvider{}
		lin := &flowtest.FakeLinearClient{}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{ParentState: baseParentState()}

		state, err := handleOpenWIPPR(ctx, workflowrt.DevFlowInput{}, nil, rt)
		if err != nil {
			t.Fatalf("handleOpenWIPPR: %v", err)
		}
		if len(sb.Calls) != 1 || sb.Calls[0].Stage != workflowrt.DevFlowOpenWIPPRNode || sb.Calls[0].Cycle != 1 || sb.Calls[0].Req.ResumeFrom != "job-plan-demo-1" {
			t.Fatalf("unexpected sandbox calls: %+v", sb.Calls)
		}
		if state.WorkspaceJobID != "job-open-wip-pr-1" || state.HeadSHA != "wip0042" || state.PRNumber != 42 {
			t.Fatalf("unexpected open-wip-pr state: %+v", state)
		}
		wantURL := "https://forgejo.local/sachin/hatchery/pulls/42"
		wantBody := "WIP Draft PR #42 opened (follow implementation commits live): " + wantURL
		if len(lin.Moves) != 1 {
			t.Fatalf("linear moves len = %d, want 1 (%+v)", len(lin.Moves), lin.Moves)
		}
		if lin.Moves[0].IssueID != "SAC-399" || lin.Moves[0].State != "In Progress" ||
			lin.Moves[0].Comment.CreateAsUser != "Hatchery" || lin.Moves[0].Comment.Body != wantBody {
			t.Fatalf("unexpected Linear move: %+v", lin.Moves[0])
		}
		if !slices.Equal(state.Trace, []string{"open-wip-pr:" + wantURL, "linear:In Progress"}) {
			t.Fatalf("trace = %v, want [open-wip-pr:%s linear:In Progress]", state.Trace, wantURL)
		}

		// Advancing to handleApplyChange must not duplicate the In Progress move or WIP Draft PR comment.
		ctx.ParentState = state
		if _, err := handleApplyChange(ctx, workflowrt.DevFlowInput{IssueID: "SAC-399"}, nil, rt); err != nil {
			t.Fatalf("handleApplyChange: %v", err)
		}
		if len(lin.Moves) != 1 {
			t.Fatalf("handleApplyChange duplicated Linear move: %+v", lin.Moves)
		}
	})

	t.Run("zero PR number omits #0 in Linear comment", func(t *testing.T) {
		sb := &flowtest.FakeSandboxRunner{}
		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{
				Number:  0,
				HTMLURL: "https://forgejo.local/sachin/hatchery/pulls/pending",
				Draft:   true,
			},
		}
		lin := &flowtest.FakeLinearClient{}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{ParentState: baseParentState()}

		state, err := handleOpenWIPPR(ctx, workflowrt.DevFlowInput{}, nil, rt)
		if err != nil {
			t.Fatalf("handleOpenWIPPR: %v", err)
		}
		wantBody := "WIP Draft PR opened (follow implementation commits live): https://forgejo.local/sachin/hatchery/pulls/pending"
		if len(lin.Moves) != 1 || lin.Moves[0].Comment.Body != wantBody || strings.Contains(lin.Moves[0].Comment.Body, "#0") {
			t.Fatalf("unexpected Linear move for zero PRNumber: %+v", lin.Moves)
		}
		if !slices.Contains(state.Trace, "open-wip-pr:https://forgejo.local/sachin/hatchery/pulls/pending") {
			t.Fatalf("unexpected trace: %v", state.Trace)
		}
	})

	t.Run("nil Linear completes cleanly and logs transition locally", func(t *testing.T) {
		sb := &flowtest.FakeSandboxRunner{}
		fg := &flowtest.FakeForgeProvider{}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  nil,
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{ParentState: baseParentState()}

		state, err := handleOpenWIPPR(ctx, workflowrt.DevFlowInput{}, nil, rt)
		if err != nil {
			t.Fatalf("handleOpenWIPPR with nil linear: %v", err)
		}
		wantURL := "https://forgejo.local/sachin/hatchery/pulls/42"
		if !slices.Equal(state.Trace, []string{"open-wip-pr:" + wantURL, "linear:In Progress"}) {
			t.Fatalf("trace = %v, want [open-wip-pr:%s linear:In Progress]", state.Trace, wantURL)
		}
		if len(ctx.Logs) == 0 || !strings.Contains(ctx.Logs[len(ctx.Logs)-1], "[linear] SAC-399 -> In Progress") {
			t.Fatalf("expected local Linear transition log, got %v", ctx.Logs)
		}
	})

	t.Run("fail-closed errors", func(t *testing.T) {
		sentinel := errors.New("boom")

		t.Run("nil sandbox", func(t *testing.T) {
			lin := &flowtest.FakeLinearClient{}
			rt := workflowrt.Runtime{
				Linear: lin,
				Forge:  func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
			}
			_, err := handleOpenWIPPR(&flowtest.FakeDurableContext{ParentState: baseParentState()}, workflowrt.DevFlowInput{}, nil, rt)
			if err == nil || !strings.Contains(err.Error(), "open-wip-pr: sandbox runner is not configured") {
				t.Fatalf("err = %v, want open-wip-pr sandbox error", err)
			}
			if len(lin.Moves) != 0 {
				t.Fatalf("expected 0 linear moves, got %+v", lin.Moves)
			}
		})

		t.Run("nil forge", func(t *testing.T) {
			sb := &flowtest.FakeSandboxRunner{}
			lin := &flowtest.FakeLinearClient{}
			rt := workflowrt.Runtime{Sandbox: sb, Linear: lin}
			_, err := handleOpenWIPPR(&flowtest.FakeDurableContext{ParentState: baseParentState()}, workflowrt.DevFlowInput{}, nil, rt)
			if err == nil || !strings.Contains(err.Error(), "open-wip-pr: forge provider is not configured") {
				t.Fatalf("err = %v, want open-wip-pr forge error", err)
			}
			if len(sb.Calls) != 0 || len(lin.Moves) != 0 {
				t.Fatalf("expected 0 sandbox calls and 0 linear moves, got sb=%d lin=%d", len(sb.Calls), len(lin.Moves))
			}
		})

		t.Run("parent output error", func(t *testing.T) {
			sb := &flowtest.FakeSandboxRunner{}
			lin := &flowtest.FakeLinearClient{}
			rt := workflowrt.Runtime{
				Sandbox: sb,
				Linear:  lin,
				Forge:   func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
			}
			_, err := handleOpenWIPPR(&flowtest.FakeDurableContext{ParentErr: sentinel}, workflowrt.DevFlowInput{}, nil, rt)
			if !errors.Is(err, sentinel) {
				t.Fatalf("err = %v, want %v", err, sentinel)
			}
			if len(sb.Calls) != 0 || len(lin.Moves) != 0 {
				t.Fatalf("expected 0 sandbox calls and 0 linear moves, got sb=%d lin=%d", len(sb.Calls), len(lin.Moves))
			}
		})

		t.Run("sandbox push failure", func(t *testing.T) {
			sb := &flowtest.FakeSandboxRunner{
				RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
					return microvm.Result{State: "failed"}, sentinel
				},
			}
			fg := &flowtest.FakeForgeProvider{}
			lin := &flowtest.FakeLinearClient{}
			rt := workflowrt.Runtime{
				Sandbox: sb,
				Linear:  lin,
				Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			}
			_, err := handleOpenWIPPR(&flowtest.FakeDurableContext{ParentState: baseParentState()}, workflowrt.DevFlowInput{}, nil, rt)
			if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "open-wip-pr: push branch hatchery/sac-399:") {
				t.Fatalf("err = %v, want open-wip-pr push error wrapping sentinel", err)
			}
			if len(fg.CreatedPRs) != 0 || len(lin.Moves) != 0 {
				t.Fatalf("expected 0 PRs and 0 linear moves, got prs=%d lin=%d", len(fg.CreatedPRs), len(lin.Moves))
			}
		})

		t.Run("forge init failure", func(t *testing.T) {
			sb := &flowtest.FakeSandboxRunner{}
			lin := &flowtest.FakeLinearClient{}
			rt := workflowrt.Runtime{
				Sandbox: sb,
				Linear:  lin,
				Forge:   func(_, _ string) (forge.Provider, error) { return nil, sentinel },
			}
			_, err := handleOpenWIPPR(&flowtest.FakeDurableContext{ParentState: baseParentState()}, workflowrt.DevFlowInput{}, nil, rt)
			if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "open-wip-pr: init forge provider:") {
				t.Fatalf("err = %v, want open-wip-pr forge init error wrapping sentinel", err)
			}
			if len(lin.Moves) != 0 {
				t.Fatalf("expected 0 linear moves, got %+v", lin.Moves)
			}
		})

		t.Run("CreateDraftPR failure", func(t *testing.T) {
			sb := &flowtest.FakeSandboxRunner{}
			fg := &flowtest.FakeForgeProvider{CreateErr: sentinel}
			lin := &flowtest.FakeLinearClient{}
			rt := workflowrt.Runtime{
				Sandbox: sb,
				Linear:  lin,
				Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			}
			_, err := handleOpenWIPPR(&flowtest.FakeDurableContext{ParentState: baseParentState()}, workflowrt.DevFlowInput{}, nil, rt)
			if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "open-wip-pr: create draft PR:") {
				t.Fatalf("err = %v, want open-wip-pr create draft PR error wrapping sentinel", err)
			}
			if len(lin.Moves) != 0 {
				t.Fatalf("expected 0 linear moves, got %+v", lin.Moves)
			}
		})

		t.Run("Linear MoveAndComment failure", func(t *testing.T) {
			sb := &flowtest.FakeSandboxRunner{}
			fg := &flowtest.FakeForgeProvider{}
			lin := &flowtest.FakeLinearClient{MoveErr: sentinel}
			rt := workflowrt.Runtime{
				Sandbox: sb,
				Linear:  lin,
				Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			}
			state, err := handleOpenWIPPR(&flowtest.FakeDurableContext{ParentState: baseParentState()}, workflowrt.DevFlowInput{}, nil, rt)
			if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "open-wip-pr: move issue to In Progress:") {
				t.Fatalf("err = %v, want open-wip-pr move issue error wrapping sentinel", err)
			}
			if len(fg.CreatedPRs) != 1 || state.PRNumber != 42 {
				t.Fatalf("expected Draft PR created before Linear failure, prs=%d state=%+v", len(fg.CreatedPRs), state)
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
		lin := &flowtest.FakeLinearClient{}
		cd := &fakeStagingCDDeployer{
			version: deployedVersion,
			onCall: func(minSHA string) {
				order = append(order, "cd:"+minSHA)
				if slices.ContainsFunc(lin.Moves, func(m flowtest.RecordedLinearMove) bool { return m.State == "Done" }) {
					t.Error("Linear moved to Done before Staging CD completed")
				}
			},
		}
		rt := workflowrt.Runtime{
			Linear:    lin,
			StagingCD: cd,
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:   "SAC-447",
				Title:     "Staging CD gate",
				Repo:      "sachin/hatchery",
				HeadSHA:   sha,
				StagingCD: true,
			},
		}

		state, err := HandleConclude(ctx, workflowrt.DevFlowInput{IssueID: "SAC-447"}, nil, rt)
		if err != nil {
			t.Fatalf("HandleConclude: %v", err)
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
		if len(lin.Moves) != 2 || lin.Moves[0].State != "Concluding" || lin.Moves[1].State != "Done" {
			t.Fatalf("unexpected linear moves: %+v", lin.Moves)
		}
		if len(order) != 1 || order[0] != "cd:"+sha {
			t.Fatalf("unexpected order: %v", order)
		}
	})

	t.Run("falls back to runtime projects registry when state.StagingCD unset", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		cd := &fakeStagingCDDeployer{version: deployedVersion}
		rt := workflowrt.Runtime{
			Linear:    lin,
			StagingCD: cd,
			Projects: map[string]linear.ProjectConfig{
				"hatchery": {Repo: "sachin/hatchery", StagingCD: true},
			},
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID: "SAC-448",
				Repo:    "sachin/hatchery",
				HeadSHA: sha,
			},
		}
		state, err := HandleConclude(ctx, workflowrt.DevFlowInput{}, nil, rt)
		if err != nil {
			t.Fatalf("HandleConclude fallback: %v", err)
		}
		if len(cd.calls) != 1 || state.StagingVersion != deployedVersion {
			t.Fatalf("expected fallback staging deploy, calls=%v version=%q", cd.calls, state.StagingVersion)
		}
	})

	t.Run("fails closed without moving Linear to Done when deploy fails or deployer nil", func(t *testing.T) {
		deployErr := errors.New("CI red on origin/main")
		lin := &flowtest.FakeLinearClient{}
		rt := workflowrt.Runtime{
			Linear:    lin,
			StagingCD: &fakeStagingCDDeployer{err: deployErr},
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:   "SAC-449",
				Repo:      "sachin/hatchery",
				HeadSHA:   sha,
				StagingCD: true,
			},
		}
		state, err := HandleConclude(ctx, workflowrt.DevFlowInput{}, nil, rt)
		if !errors.Is(err, deployErr) {
			t.Fatalf("err = %v, want %v", err, deployErr)
		}
		if state.FinalState == "Done" || slices.ContainsFunc(lin.Moves, func(m flowtest.RecordedLinearMove) bool { return m.State == "Done" }) {
			t.Fatalf("must not mark Done on deploy failure: state=%+v moves=%+v", state, lin.Moves)
		}

		// Nil deployer also fails closed.
		linNil := &flowtest.FakeLinearClient{}
		if _, err := HandleConclude(ctx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{Linear: linNil}); err == nil {
			t.Fatal("expected error when staging_cd enabled and stagingCD deployer is nil")
		}
		if slices.ContainsFunc(linNil.Moves, func(m flowtest.RecordedLinearMove) bool { return m.State == "Done" }) {
			t.Fatalf("must not mark Done when stagingCD deployer is nil: %+v", linNil.Moves)
		}
	})
}

func TestDevFlowSkipLinearMakesZeroLinearCalls(t *testing.T) {
	t.Run("full 12-node dev-flow DAG with WaitForHuman=false and SkipLinear=true", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			GetErr:  errors.New("Entity not found: Issue"),
			MoveErr: errors.New("unexpected MoveAndComment when skip_linear=true"),
		}
		fg := &flowtest.FakeForgeProvider{
			CiResponses: []forge.CIStatus{{State: forge.CIStateSuccess, Summary: "all green"}},
		}
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "intake", "openspec-bootstrap", "design-sync-base", "specs-sync-base", "openspec-validate", "demo-plan-validate", "demo-run":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base001\n"}, nil
				case "propose", "design", "specs-tasks", "plan-demo", "implement", "openspec-archive":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
				case "proposal-review", "design-review", "specs-tasks-review", "code-review", "demo-verify":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"ok"}`)})}, nil
				case "push-proposal", "push-design", "open-wip-pr", "push-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha1234\n"}, nil
				case "demo-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
				case "archive-checkout":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=main001\n"}, nil
				case "archive-push":
					return microvm.Result{ID: id, State: "completed", Stdout: "ARCHIVE_PUSHED=true\nHEAD_SHA=arch999\nARCHIVED_DIR=openspec/changes/archive/2026-12-10-stg-e2e\n"}, nil
				default:
					t.Fatalf("unexpected sandbox stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			Prompts: flowtest.MustTestPrompts(t),
		}
		in := workflowrt.DevFlowInput{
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

		ctx := &flowtest.FakeDurableContext{}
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

		ctx.ParentState = state
		state, err = runTestPlanningDAG(ctx, downstreamIn, rt)
		if err != nil {
			t.Fatalf("planning DAG: %v", err)
		}
		ctx.ParentState = state
		state, err = handlePlanDemo(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("plan-demo: %v", err)
		}
		ctx.ParentState = state
		state, err = handleOpenWIPPR(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("open-wip-pr: %v", err)
		}
		ctx.ParentState = state
		state, err = handleApplyChange(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("apply-change: %v", err)
		}
		ctx.ParentState = state
		state, err = handleCIAndFix(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("ci-and-fix: %v", err)
		}
		ctx.ParentState = state
		state, err = handleCodeReview(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("code-review: %v", err)
		}
		ctx.ParentState = state
		state, err = handlePRReview(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("pr-review: %v", err)
		}
		ctx.ParentState = state
		state, err = handleArchiveChange(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("archive-change: %v", err)
		}
		ctx.ParentState = state
		state, err = HandleConclude(ctx, downstreamIn, nil, rt)
		if err != nil {
			t.Fatalf("conclude: %v", err)
		}

		if state.FinalState != "Done" || !state.PRApproved {
			t.Fatalf("unexpected final state: FinalState=%q PRApproved=%v", state.FinalState, state.PRApproved)
		}
		if len(fg.MergedPRs) != 3 {
			t.Fatalf("expected 3 auto-merged PRs ([Proposal], [Design], Code), got %v", fg.MergedPRs)
		}
		if lin.GetCalls != 0 || len(lin.Moves) != 0 {
			t.Fatalf("expected ZERO Linear API calls with SkipLinear=true, got getCalls=%d moves=%+v", lin.GetCalls, lin.Moves)
		}
	})

	t.Run("non-interactive auth failure and red CI fail fast without Linear calls", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			GetErr:  errors.New("Entity not found: Issue"),
			MoveErr: errors.New("unexpected MoveAndComment when skip_linear=true"),
		}
		var authAttempts int
		authSB := &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				authAttempts++
				return microvm.Result{
					ID:     "job-auth-fail",
					State:  "completed",
					Stdout: `{"status":"ERROR","error":"authentication failed or timed out"}`,
				}, nil
			},
		}
		rtAuth := workflowrt.Runtime{
			Sandbox: authSB,
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
		}
		ctx := &flowtest.FakeDurableContext{}
		st := workflowrt.DevFlowState{IssueID: "STG-E2E-1", Repo: "sachin/hatchery-test", SkipLinear: true}
		_, _, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rtAuth, workflowrt.DevFlowInput{
			IssueID:      "STG-E2E-1",
			WaitForHuman: false,
			SkipLinear:   true,
		}, &st, workflowrt.AgyStepSpec{
			Stage:        "propose",
			Cycle:        1,
			Model:        workflowrt.DefaultPlanModel,
			Mode:         workflowrt.AgyModeAuto,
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
		gateCtx := &flowtest.FakeDurableContext{
			WaitResults: []any{workflowrt.HumanGateResponse{IssueID: "STG-E2E-1", Gate: "auth", Action: "resume"}},
		}
		if err := workflowrt.EscalateAuthGate(gateCtx, rtAuth, workflowrt.DevFlowInput{IssueID: "STG-E2E-1", WaitForHuman: true}, &st, "Planning"); err != nil {
			t.Fatalf("workflowrt.EscalateAuthGate(WaitForHuman=true, SkipLinear=true): %v", err)
		}

		// Red CI with WaitForHuman=false fails fast after MaxCICycles instead of looping unboundedly.
		var ciFixCalls int
		ciSB := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "fix-ci":
					ciFixCalls++
					return microvm.Result{ID: fmt.Sprintf("job-fix-%d", call.Cycle), State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "tried fix"})}, nil
				case "push-ci-fix":
					return microvm.Result{ID: fmt.Sprintf("job-push-%d", call.Cycle), State: "completed", Stdout: fmt.Sprintf("HEAD_SHA=red%d\n", call.Cycle)}, nil
				default:
					t.Fatalf("unexpected CI stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		fgRed := &flowtest.FakeForgeProvider{
			CiResponses: []forge.CIStatus{
				{State: forge.CIStateFailure, Summary: "lint failed"},
				{State: forge.CIStateFailure, Summary: "lint still failed"},
			},
			FailingLogs: "golangci-lint error",
		}
		rtCI := workflowrt.Runtime{
			Sandbox: ciSB,
			Linear:  lin,
			Forge:   func(_, _ string) (forge.Provider, error) { return fgRed, nil },
			Prompts: flowtest.MustTestPrompts(t),
		}
		ciCtx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "STG-E2E-1",
				Repo:           "sachin/hatchery-test",
				Branch:         "hatchery/stg-e2e-1",
				HeadSHA:        "init001",
				WorkspaceJobID: "job-impl-1",
				SkipLinear:     true,
			},
		}
		_, ciErr := handleCIAndFix(ciCtx, workflowrt.DevFlowInput{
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
		if lin.GetCalls != 0 || len(lin.Moves) != 0 {
			t.Fatalf("expected ZERO Linear API calls, got getCalls=%d moves=%+v", lin.GetCalls, lin.Moves)
		}
	})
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
		flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

		rt := workflowrt.Runtime{
			ModelsFile: modelsPath,
			WorkerEnv:  models.EnvProd,
			Projects: map[string]linear.ProjectConfig{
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
		manualResolved, err := rt.ResolveDevFlowInput(workflowrt.DevFlowInput{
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
		payloadResolved, err := rt.ResolveDevFlowInput(workflowrt.DevFlowInput{
			IssueID: "SAC-602",
			Repo:    "sachin/hatchery-test",
			Models: workflowrt.DevFlowModels{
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
		flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

		projects := map[string]linear.ProjectConfig{
			"hatchery-test": {Repo: "sachin/hatchery-test"},
		}
		prodRT := workflowrt.Runtime{ModelsFile: modelsPath, WorkerEnv: models.EnvProd, Projects: projects}
		stagingRT := workflowrt.Runtime{ModelsFile: modelsPath, WorkerEnv: models.EnvStaging, Projects: projects}

		prodIn, err := prodRT.ResolveDevFlowInput(workflowrt.DevFlowInput{Repo: "sachin/hatchery-test"}, "")
		if err != nil {
			t.Fatalf("prod resolveDevFlowInput: %v", err)
		}
		stagingIn, err := stagingRT.ResolveDevFlowInput(workflowrt.DevFlowInput{Repo: "sachin/hatchery-test"}, "")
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
		flowtest.SaveTestModelsConfig(t, modelsPath, models.DefaultConfig(), 0)
		rt := workflowrt.Runtime{
			Sandbox:    &flowtest.FakeSandboxRunner{},
			ModelsFile: modelsPath,
			WorkerEnv:  models.EnvProd,
		}

		_, err := handleIntake(&flowtest.FakeDurableContext{}, workflowrt.DevFlowInput{
			IssueID:   "SAC-603",
			GitRemote: "https://forgejo.local/sachin/hatchery-test.git",
			Models: workflowrt.DevFlowModels{
				DemoVerifier: "melious/glm-5.3",
			},
		}, rt)
		if err == nil || !strings.Contains(err.Error(), `requires "image" modality`) {
			t.Fatalf("expected demo_verifier vision guardrail error, got: %v", err)
		}

		// Vision-capable melious/glm-5.3-flash is accepted.
		in, err := rt.ResolveDevFlowInput(workflowrt.DevFlowInput{
			IssueID: "SAC-603",
			Models: workflowrt.DevFlowModels{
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

	t.Run("enforces workflowrt.DistinctDemoModel across qualified/unqualified IDs and preserves vision modality", func(t *testing.T) {
		// Unqualified vs qualified Ultra comparison treats identical models as equal.
		if got := workflowrt.DistinctDemoModel("", "ultra/gemini-4-neon-high", "claude-sonnet-5-5-high", "gemini-4-carbon-high", "gemini-4-neon-high"); got != "claude-sonnet-5-5-high" {
			t.Fatalf("workflowrt.DistinctDemoModel(qualified vs unqualified) = %q, want claude-sonnet-5-5-high", got)
		}

		// Under melious-reviews, overriding implementer to melious/glm-5.3-flash collides with demo_verifier;
		// demo_verifier must skip text-only melious/glm-5.3 and pick a distinct vision-capable model.
		modelsPath := filepath.Join(t.TempDir(), "models.json")
		flowtest.SaveTestModelsConfig(t, modelsPath, models.DefaultConfig(), 0)
		rt := workflowrt.Runtime{ModelsFile: modelsPath, WorkerEnv: models.EnvProd}

		resolvedModels, resolvedMap, err := rt.ResolveDevFlowModels(workflowrt.DevFlowInput{
			Models: workflowrt.DevFlowModels{
				Implementer: "melious/glm-5.3-flash",
			},
		}, "")
		if err != nil {
			t.Fatalf("resolveDevFlowModels: %v", err)
		}
		if workflowrt.SameCanonicalModel(resolvedModels.DemoVerifier, resolvedModels.Implementer) {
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
		rt := workflowrt.Runtime{ModelsFile: missingPath, WorkerEnv: models.EnvProd}

		in, err := rt.ResolveDevFlowInput(workflowrt.DevFlowInput{IssueID: "SAC-604"}, "")
		if err != nil {
			t.Fatalf("resolveDevFlowInput (missing file): %v", err)
		}
		if in.Models.Planner != workflowrt.DefaultPlanModel ||
			in.Models.PlanReviewer != workflowrt.DefaultPlanReviewModel ||
			in.Models.Implementer != workflowrt.DefaultImplModel ||
			in.Models.CodeReviewer != workflowrt.DefaultCodeReviewModel ||
			in.Models.DemoVerifier != workflowrt.DefaultPlanReviewModel {
			t.Fatalf("unexpected all-ultra fallback models: %+v", in.Models)
		}
	})

	t.Run("resolveExecutionModel bridges Wave 3 runner lookup cleanly", func(t *testing.T) {
		modelsPath := filepath.Join(t.TempDir(), "models.json")
		flowtest.SaveTestModelsConfig(t, modelsPath, models.DefaultConfig(), 0)
		rt := workflowrt.Runtime{ModelsFile: modelsPath, WorkerEnv: models.EnvProd}

		ultraRM, err := rt.ResolveExecutionModel(models.RoleImplementer, "gemini-4-neon-high")
		if err != nil {
			t.Fatalf("resolveExecutionModel(ultra): %v", err)
		}
		if ultraRM.Runner != models.RunnerAgy || ultraRM.Credential != models.CredentialAgy || ultraRM.ID != "ultra/gemini-4-neon-high" {
			t.Fatalf("unexpected ultra ResolvedModel: %+v", ultraRM)
		}

		meliousRM, err := rt.ResolveExecutionModel(models.RoleCodeReviewer, "melious/glm-5.3")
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
	saved := flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

	var seenArchiverModels []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "archive-checkout":
				return microvm.Result{ID: "ws-arch-checkout", State: "completed"}, nil
			case "openspec-archive":
				seenArchiverModels = append(seenArchiverModels, call.Req.Model)
				return microvm.Result{
					ID:     "ws-arch-agy",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Archived"}),
				}, nil
			case "archive-push":
				return microvm.Result{ID: "ws-arch-push", State: "completed", Stdout: "HEAD_SHA=abc123\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	rt := workflowrt.Runtime{
		Sandbox:    sb,
		Prompts:    flowtest.MustTestPrompts(t),
		ModelsFile: modelsPath,
		WorkerEnv:  models.EnvProd,
		Projects: map[string]linear.ProjectConfig{
			"hatchery-test": {Repo: "sachin/hatchery-test"},
		},
	}

	runArchive := func() {
		t.Helper()
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-610",
				Title:          "Hot reload check",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				WorkspaceJobID: "ws-base",
			},
		}
		if _, err := handleArchiveChange(ctx, workflowrt.DevFlowInput{IssueID: "SAC-610", Repo: "sachin/hatchery-test"}, nil, rt); err != nil {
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
	flowtest.SaveTestModelsConfig(t, modelsPath, cfg, saved.Version)

	// Run 2 on the SAME workflowrt.Runtime immediately resolves the new model.
	runArchive()

	if !slices.Equal(seenArchiverModels, []string{"gemini-4-neon-high", "melious/glm-5.3"}) {
		t.Fatalf("seenArchiverModels = %v, want [gemini-4-neon-high melious/glm-5.3]", seenArchiverModels)
	}
}

func TestDevFlowWrappedDurableTaskHotReloadsModels(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := models.DefaultConfig()
	cfg.Envs[models.EnvProd] = models.EnvRouting{ActiveProfile: models.ProfileAllUltra}
	saved := flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

	var capturedCodeReviewModels []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "code-review":
				capturedCodeReviewModels = append(capturedCodeReviewModels, call.Req.Model)
				return microvm.Result{ID: "ws-cr", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
			case "demo-run":
				return microvm.Result{ID: "ws-dr", State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{ID: "ws-dv", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	rt := workflowrt.Runtime{
		Sandbox:    sb,
		Forge:      func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
		Prompts:    flowtest.MustTestPrompts(t),
		ModelsFile: modelsPath,
		WorkerEnv:  models.EnvProd,
	}
	wrapped := WrapResolvedDurableTask(rt, nil, handleCodeReview)

	invoke := func() {
		t.Helper()
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-611",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				WorkspaceJobID: "ws-impl",
			},
		}
		if _, err := wrapped(ctx, workflowrt.DevFlowInput{IssueID: "SAC-611", Repo: "sachin/hatchery-test"}); err != nil {
			t.Fatalf("wrapped handleCodeReview: %v", err)
		}
	}

	invoke()
	cfg.Envs[models.EnvProd] = models.EnvRouting{ActiveProfile: models.ProfileMeliousReviews}
	flowtest.SaveTestModelsConfig(t, modelsPath, cfg, saved.Version)
	invoke()

	if !slices.Equal(capturedCodeReviewModels, []string{"claude-sonnet-5-5-high", "melious/glm-5.3"}) {
		t.Fatalf("capturedCodeReviewModels = %v, want [claude-sonnet-5-5-high melious/glm-5.3]", capturedCodeReviewModels)
	}
}

func TestDeployDevFlowInputHasNoHardcodedModels(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "dev-flow-input.json"))
	if err != nil {
		t.Fatalf("read deploy/dev-flow-input.json: %v", err)
	}
	var in workflowrt.DevFlowInput
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatalf("unmarshal deploy/dev-flow-input.json: %v", err)
	}
	if in.Models != (workflowrt.DevFlowModels{}) {
		t.Fatalf("deploy/dev-flow-input.json must not hardcode models so manual triggers honor models.json; got %+v", in.Models)
	}
}

func TestOpenCodeDispatchAndReadOnlyGuardrails(t *testing.T) {
	t.Run("routes melious/glm-5.3 reviews to opencode reviewer and ultra builders to agy", func(t *testing.T) {
		var calls []flowtest.RecordedSandboxCall
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				calls = append(calls, call)
				if call.Stage == "implement" {
					return microvm.Result{
						ID:     "ws-impl",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "implemented"}),
					}, nil
				}
				return microvm.Result{
					ID:    "ws-" + call.Stage,
					State: "completed",
					Stdout: strings.Join([]string{
						`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_rev"}`,
						`{"type":"text","timestamp":1710000001000,"sessionID":"ses_rev","part":{"id":"p1","type":"text","text":"{\"verdict\":\"approve\",\"summary\":\"LGTM\"}"}}`,
						`{"type":"step_finish","timestamp":1710000001500,"sessionID":"ses_rev","part":{"id":"p2","type":"step-finish","reason":"stop","tokens":{"input":100,"output":20}}}`,
					}, "\n"),
				}, nil
			},
		}
		rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
		ctx := &flowtest.FakeDurableContext{}
		st := &workflowrt.DevFlowState{IssueID: "SAC-442", Repo: "sachin/hatchery-test"}

		for _, stage := range []string{"proposal-review", "code-review"} {
			_, out, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, workflowrt.DevFlowInput{IssueID: "SAC-442"}, st, workflowrt.AgyStepSpec{
				Stage:      stage,
				Cycle:      1,
				Model:      "melious/glm-5.3",
				Mode:       workflowrt.AgyModePlan,
				Prompt:     "Review changes for " + stage,
				JSONSchema: workflowrt.ReviewVerdictSchema,
			})
			if err != nil {
				t.Fatalf("%s failed: %v", stage, err)
			}
			verdict, err := workflowrt.ParseAgyReviewVerdict(out)
			if err != nil || verdict.Verdict != "approve" {
				t.Fatalf("%s verdict = (%+v, %v)", stage, verdict, err)
			}
		}

		// Builder step with qualified ultra/* model must dispatch agy with CredentialAgy and stripped slug.
		if _, _, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, workflowrt.DevFlowInput{IssueID: "SAC-442"}, st, workflowrt.AgyStepSpec{
			Stage:  "implement",
			Cycle:  1,
			Model:  "ultra/gemini-4-neon-high",
			Mode:   workflowrt.AgyModeAuto,
			Prompt: "Implement feature",
		}); err != nil {
			t.Fatalf("implement failed: %v", err)
		}

		if len(calls) != 3 {
			t.Fatalf("captured %d calls, want 3", len(calls))
		}
		for i, wantStage := range []string{"proposal-review", "code-review"} {
			call := calls[i]
			if call.Stage != wantStage {
				t.Fatalf("call[%d].stage = %q, want %q", i, call.Stage, wantStage)
			}
			if call.Req.Model != "melious/glm-5.3" {
				t.Fatalf("%s req.Model = %q, want melious/glm-5.3", wantStage, call.Req.Model)
			}
			if !slices.Equal(call.Req.Credentials, []string{microvm.CredentialMelious}) {
				t.Fatalf("%s req.Credentials = %v, want [%s]", wantStage, call.Req.Credentials, microvm.CredentialMelious)
			}
			for _, wantFrag := range []string{
				"run --standalone --format json --auto --archived",
				"--agent reviewer",
				`--model "$HATCHERY_MODEL"`,
				`opencode "$@" "$(cat "$prompt_file")"`,
				"read-only reviewer step mutated tracked workspace files",
			} {
				if !strings.Contains(call.Req.Command, wantFrag) {
					t.Fatalf("%s command missing %q:\n%s", wantStage, wantFrag, call.Req.Command)
				}
			}
			promptText := flowtest.DecodePromptFromCommand(t, call.Req.Command)
			if !strings.Contains(promptText, "## Required JSON Output Contract") || !strings.Contains(promptText, workflowrt.ReviewVerdictSchema) {
				t.Fatalf("%s prompt missing strict JSON schema contract:\n%s", wantStage, promptText)
			}
		}

		implCall := calls[2]
		if implCall.Req.Model != "gemini-4-neon-high" {
			t.Fatalf("implement req.Model = %q, want stripped slug gemini-4-neon-high", implCall.Req.Model)
		}
		if !slices.Equal(implCall.Req.Credentials, []string{microvm.CredentialAgy}) {
			t.Fatalf("implement req.Credentials = %v, want [%s]", implCall.Req.Credentials, microvm.CredentialAgy)
		}
		if !strings.Contains(implCall.Req.Command, "--output-format stream-json") || !strings.Contains(implCall.Req.Command, `agy "$@"`) {
			t.Fatalf("implement command should invoke agy:\n%s", implCall.Req.Command)
		}
		if strings.Contains(implCall.Req.Command, "opencode") || strings.Contains(implCall.Req.Command, "--agent reviewer") {
			t.Fatalf("implement command must not invoke opencode or reviewer agent:\n%s", implCall.Req.Command)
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

		reviewCmd := workflowrt.BuildOpenCodeCommand("inspect repo", workflowrt.AgyModePlan, workflowrt.ReviewVerdictSchema)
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

		out, err := workflowrt.ParseAgyOutput(ndjson)
		if err != nil {
			t.Fatalf("workflowrt.ParseAgyOutput: %v", err)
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
		verdict, err := workflowrt.ParseAgyReviewVerdict(out)
		if err != nil || verdict.Verdict != "approve" || verdict.Summary != "Clean implementation" {
			t.Fatalf("workflowrt.ParseAgyReviewVerdict = (%+v, %v)", verdict, err)
		}
	})

	t.Run("fenced json verdict with leading and trailing prose", func(t *testing.T) {
		respText := "I audited the diff carefully. Here is my verdict:\n\n```json\n{\n  \"verdict\": \"revise\",\n  \"summary\": \"Nil dereference in handler\",\n  \"findings\": [\n    {\"category\": \"correctness\", \"severity\": \"high\", \"path\": \"devflow_agy.go\", \"line\": 42, \"title\": \"Guard nil state\", \"message\": \"Check state != nil before dereferencing\"}\n  ]\n}\n```\n\nPlease fix before re-running review."
		textEvent := flowtest.MustJSON(t, map[string]any{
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

		out, err := workflowrt.ParseAgyOutput(ndjson)
		if err != nil {
			t.Fatalf("workflowrt.ParseAgyOutput: %v", err)
		}
		verdict, err := workflowrt.ParseAgyReviewVerdict(out)
		if err != nil {
			t.Fatalf("workflowrt.ParseAgyReviewVerdict: %v", err)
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
		verdict, err := workflowrt.ParseAgyReviewVerdict(workflowrt.AgyJSONOutput{Response: raw})
		if err != nil {
			t.Fatalf("workflowrt.ParseAgyReviewVerdict: %v", err)
		}
		if verdict.Verdict != "revise" || verdict.Summary != "Missing edge-case test" || !slices.Equal(verdict.Issues, []string{"Add 401 auth test"}) {
			t.Fatalf("unexpected prose-wrapped verdict: %+v", verdict)
		}
	})

	t.Run("opencode error turn returns ERROR status and formatted message", func(t *testing.T) {
		ndjson := `{"type":"error","timestamp":1710000000500,"sessionID":"ses_err_1","error":{"name":"APIError","data":{"message":"401 Unauthorized: invalid API key"}}}`
		out, err := workflowrt.ParseAgyOutput(ndjson)
		if err != nil {
			t.Fatalf("workflowrt.ParseAgyOutput(error): %v", err)
		}
		if out.ConversationID != "ses_err_1" || out.Status != "ERROR" || !strings.Contains(out.Error, "401 Unauthorized") {
			t.Fatalf("unexpected opencode error output: %+v", out)
		}
	})

	t.Run("workflowrt.ClassifyAgentAttemptOutcome surfaces parsed runner error and sanitized stderr on non-zero exit", func(t *testing.T) {
		exitCode := 1
		runErr := errors.New("guest run exited with status 1")
		_, authFail, err := workflowrt.ClassifyAgentAttemptOutcome(
			models.RunnerOpenCode,
			"feedback-triage",
			[]string{microvm.CredentialMelious},
			microvm.Result{ExitStatus: &exitCode},
			"",
			"/bin/sh: warning",
			workflowrt.AgyJSONOutput{
				Status: "ERROR",
				Error:  "unknown: Cancelled a request for input this run cannot answer: Web Search",
			},
			runErr,
			nil,
		)
		if authFail != workflowrt.StepAuthFailureNone {
			t.Fatalf("authFail = %v, want none", authFail)
		}
		if !errors.Is(err, runErr) {
			t.Fatalf("expected wrapped runErr, got: %v", err)
		}
		if !strings.Contains(err.Error(), "Cancelled a request for input this run cannot answer: Web Search") {
			t.Fatalf("expected parsed error detail in message, got: %v", err)
		}

		// Falls back to sanitized stderr when parsed.Error is empty.
		_, _, stderrErr := workflowrt.ClassifyAgentAttemptOutcome(
			models.RunnerOpenCode,
			"feedback-triage",
			[]string{microvm.CredentialMelious},
			microvm.Result{ExitStatus: &exitCode},
			"",
			"fatal: Authorization: Bearer secret-token-1234567890",
			workflowrt.AgyJSONOutput{},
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
	t.Run("workflowrt.IsMeliousAuthErrorMessage distinguishes auth errors from ordinary failures", func(t *testing.T) {
		for _, msg := range []string{
			"APIError: 401 Unauthorized",
			"AI_APICallError: 403 Forbidden",
			"HTTP status 401 from https://api.melious.ai/v1/chat/completions",
			"Invalid API key provided",
			"melious credential not found in macOS Keychain (tried service=hatchery-melious)",
			"requested sandbox credential is not configured: melious-api-key",
		} {
			if !workflowrt.IsMeliousAuthErrorMessage(msg) {
				t.Fatalf("expected workflowrt.IsMeliousAuthErrorMessage(%q) == true", msg)
			}
		}
		for _, msg := range []string{
			"devflow.go:401: undefined: missingSymbol",
			"expected status 403 got 200 in unit test",
			"compilation failed: exit status 1",
		} {
			if workflowrt.IsMeliousAuthErrorMessage(msg) {
				t.Fatalf("expected workflowrt.IsMeliousAuthErrorMessage(%q) == false", msg)
			}
		}
	})

	t.Run("Melious 401 fails fast without WaitForHuman and escalates with Melious guidance with WaitForHuman", func(t *testing.T) {
		melious401Stdout := `{"type":"error","timestamp":1710000000500,"sessionID":"ses_401","error":{"name":"APIError","data":{"message":"401 Unauthorized: invalid api key"}}}`
		attempts := 0
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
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
		lin := &flowtest.FakeLinearClient{}
		rt := workflowrt.Runtime{Sandbox: sb, Linear: lin, Prompts: flowtest.MustTestPrompts(t)}

		// Without WaitForHuman: fails immediately with Melious guidance (not agy sync script).
		_, _, err := workflowrt.RunAgyStepWithAuthEscalation(&flowtest.FakeDurableContext{}, rt, workflowrt.DevFlowInput{
			IssueID:      "SAC-442",
			WaitForHuman: false,
		}, &workflowrt.DevFlowState{IssueID: "SAC-442"}, workflowrt.AgyStepSpec{
			Stage: "code-review",
			Cycle: 1,
			Model: "melious/glm-5.3",
			Mode:  workflowrt.AgyModePlan,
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
		gateCtx := &flowtest.FakeDurableContext{
			WaitResults: []any{workflowrt.HumanGateResponse{Action: "resume"}},
		}
		st := &workflowrt.DevFlowState{IssueID: "SAC-442"}
		_, out, err := workflowrt.RunAgyStepWithAuthEscalation(gateCtx, rt, workflowrt.DevFlowInput{
			IssueID:      "SAC-442",
			WaitForHuman: true,
		}, st, workflowrt.AgyStepSpec{
			Stage:        "code-review",
			Cycle:        1,
			Model:        "melious/glm-5.3",
			Mode:         workflowrt.AgyModePlan,
			RestoreState: "In Progress",
		})
		if err != nil || out.Status != "SUCCESS" {
			t.Fatalf("expected Melious auth escalation recovery, got (%+v, %v)", out, err)
		}
		if len(lin.Moves) < 2 || lin.Moves[0].State != "Needs Human" {
			t.Fatalf("expected Needs Human escalation move, got %+v", lin.Moves)
		}
		if !strings.Contains(lin.Moves[0].Comment.Body, "/etc/hatchery/melious-api-key") ||
			!strings.Contains(lin.Moves[0].Comment.Body, "hatchery-melious") {
			t.Fatalf("unexpected Melious escalation comment:\n%s", lin.Moves[0].Comment.Body)
		}
		if strings.Contains(lin.Moves[0].Comment.Body, "sync-agy-oauth.sh") {
			t.Fatalf("Melious escalation comment must not cite agy OAuth script:\n%s", lin.Moves[0].Comment.Body)
		}
	})

	t.Run("agy OAuth expiry still escalates with agy sync-agy-oauth.sh guidance", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		attempts := 0
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				attempts++
				if attempts == 1 {
					return microvm.Result{
						ID:     "ws-agy-auth",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "ERROR", Error: "authentication failed or timed out"}),
					}, nil
				}
				return microvm.Result{
					ID:     "ws-agy-ok",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "ok"}),
				}, nil
			},
		}
		rt := workflowrt.Runtime{Sandbox: sb, Linear: lin, Prompts: flowtest.MustTestPrompts(t)}
		gateCtx := &flowtest.FakeDurableContext{
			WaitResults: []any{workflowrt.HumanGateResponse{Action: "resume"}},
		}
		_, out, err := workflowrt.RunAgyStepWithAuthEscalation(gateCtx, rt, workflowrt.DevFlowInput{
			IssueID:      "SAC-442",
			WaitForHuman: true,
		}, &workflowrt.DevFlowState{IssueID: "SAC-442"}, workflowrt.AgyStepSpec{
			Stage:        "implement",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         workflowrt.AgyModeAuto,
			RestoreState: "In Progress",
		})
		if err != nil || out.Status != "SUCCESS" {
			t.Fatalf("expected agy auth recovery, got (%+v, %v)", out, err)
		}
		if len(lin.Moves) == 0 || !strings.Contains(lin.Moves[0].Comment.Body, "./deploy/sync-agy-oauth.sh") {
			t.Fatalf("expected agy OAuth escalation comment, got %+v", lin.Moves)
		}
		if strings.Contains(lin.Moves[0].Comment.Body, "melious-api-key") {
			t.Fatalf("agy escalation comment must not mention Melious:\n%s", lin.Moves[0].Comment.Body)
		}
	})
}

func TestParseReviewVerdictInvalidJSONEscapesAndOpenCodeContract(t *testing.T) {
	t.Run("prose with unmatched quote followed by verdict line with invalid and valid escapes", func(t *testing.T) {
		raw := "All three review passes completed; summarizing the \"synthesis before emitting JSON:\n" +
			`{"verdict":"approve","summary":"Looks good\nChecked \"strict\" rules \\ kept \u003cok\u003e","findings":[{"category":"testing","severity":"low","path":"math_test.go","line":42,"title":"Regex note","message":"Quoted go test -run positive_\[0,10\]_lo-1 with pattern \d+ and path \users\foo plus \"quoted\" and \\literal\nline2 \u003ctag\u003e"}]}`
		verdict, err := workflowrt.ParseReviewVerdict(raw)
		if err != nil {
			t.Fatalf("workflowrt.ParseReviewVerdict failed: %v", err)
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

		verdict, err := workflowrt.ParseReviewVerdict(raw)
		if err != nil {
			t.Fatalf("workflowrt.ParseReviewVerdict embedded failed: %v", err)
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
		verdict, err := workflowrt.ParseReviewVerdict(directFenced)
		if err != nil {
			t.Fatalf("workflowrt.ParseReviewVerdict direct fenced failed: %v", err)
		}
		if verdict.Verdict != "approve" || verdict.Summary != `Regex positive_\[0,10\]_lo-1 and \d+ verified` {
			t.Fatalf("unexpected direct fenced verdict: %+v", verdict)
		}

		proseFenced := "Here is my \"verdict:\n```json\n" +
			"{\"verdict\":\"revise\",\"summary\":\"Fix \\+ and \\' escapes in \\u12zz\"}\n" +
			"```\nDone."
		verdict, err = workflowrt.ParseReviewVerdict(proseFenced)
		if err != nil {
			t.Fatalf("workflowrt.ParseReviewVerdict prose fenced failed: %v", err)
		}
		if verdict.Verdict != "revise" || verdict.Summary != `Fix \+ and \' escapes in \u12zz` {
			t.Fatalf("unexpected prose fenced verdict: %+v", verdict)
		}
	})

	t.Run("workflowrt.RepairInvalidJSONStringEscapes handles edge cases", func(t *testing.T) {
		valid := `{"a":"\"\\\/\b\f\n\r\t\u003c\\["}`
		if got := workflowrt.RepairInvalidJSONStringEscapes(valid); got != valid {
			t.Fatalf("valid JSON modified: got %q, want %q", got, valid)
		}
		if got := workflowrt.RepairInvalidJSONStringEscapes(`{"a":"trailing\`); got != `{"a":"trailing\\` {
			t.Fatalf("trailing backslash = %q", got)
		}
		if got := workflowrt.RepairInvalidJSONStringEscapes(`{"a":"short\u12"}`); got != `{"a":"short\\u12"}` {
			t.Fatalf("short unicode escape = %q", got)
		}
	})

	t.Run("workflowrt.AppendOpenCodeJSONContract instructs double-escaping backslashes", func(t *testing.T) {
		got := workflowrt.AppendOpenCodeJSONContract("Review the diff.", workflowrt.ReviewVerdictSchema)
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

	makeRuntime := func() workflowrt.Runtime {
		return workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{},
			Linear:  &flowtest.FakeLinearClient{},
			Projects: map[string]linear.ProjectConfig{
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
		st, err := handleIntake(&flowtest.FakeDurableContext{}, workflowrt.DevFlowInput{
			IssueID:   "SAC-406",
			Title:     "iOS design wiring",
			Repo:      "sachin/polestr",
			GitRemote: "https://forgejo.local/sachin/polestr.git",
		}, rt)
		if err != nil {
			t.Fatalf("handleIntake: %v", err)
		}
		if !st.HasMobbinUIDesign() {
			t.Fatalf("expected st.HasMobbinUIDesign() == true, got state.UIDesign=%+v", st.UIDesign)
		}
		if st.Platform != linear.PlatformIOS {
			t.Fatalf("expected st.Platform == ios, got %q", st.Platform)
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
		st, err := handleIntake(&flowtest.FakeDurableContext{}, workflowrt.DevFlowInput{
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
		if st.HasMobbinUIDesign() || st.UIDesign.Provider != linear.UIProviderNone {
			t.Fatalf("expected explicit provider=none override, got %+v", st.UIDesign)
		}

		explicitCustom := linear.UIDesignConfig{
			Enabled:        true,
			Platform:       linear.UIPlatformIOS,
			Provider:       linear.UIProviderMobbin,
			MockupViewport: "430x932",
		}
		stCustom, err := handleIntake(&flowtest.FakeDurableContext{}, workflowrt.DevFlowInput{
			IssueID:   "SAC-406",
			Title:     "Explicit iOS ui_design on unlisted repo",
			Repo:      "sachin/custom-ios",
			GitRemote: "https://forgejo.local/sachin/custom-ios.git",
			UIDesign:  explicitCustom,
		}, rt)
		if err != nil {
			t.Fatalf("handleIntake custom: %v", err)
		}
		if !stCustom.HasMobbinUIDesign() || stCustom.UIDesign.EffectiveViewport() != "430x932" {
			t.Fatalf("unexpected custom state.UIDesign: %+v", stCustom.UIDesign)
		}
	})

	t.Run("non-iOS project leaves UIDesign empty and omitted in JSON", func(t *testing.T) {
		rt := makeRuntime()
		st, err := handleIntake(&flowtest.FakeDurableContext{}, workflowrt.DevFlowInput{
			IssueID:   "SAC-406",
			Title:     "Non-iOS backend ticket",
			Repo:      "sachin/hatchery-test",
			GitRemote: "https://forgejo.local/sachin/hatchery-test.git",
		}, rt)
		if err != nil {
			t.Fatalf("handleIntake: %v", err)
		}
		if st.HasMobbinUIDesign() {
			t.Fatalf("expected non-iOS HasMobbinUIDesign() == false, got %+v", st.UIDesign)
		}
		if st.Platform != linear.PlatformDefault {
			t.Fatalf("expected non-iOS st.Platform == default, got %q", st.Platform)
		}
		rawState, err := json.Marshal(st)
		if err != nil {
			t.Fatalf("marshal workflowrt.DevFlowState: %v", err)
		}
		if strings.Contains(string(rawState), `"ui_design"`) {
			t.Fatalf("expected zero workflowrt.DevFlowState.UIDesign to omit ui_design JSON key, got %s", rawState)
		}
	})
}

func TestDevFlow_PlanningRootfsImageSelectionAndPropagation(t *testing.T) {
	t.Run("planningRootfsImage resolves by project type and env override", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_PLANNING_IMAGE", "")

		iosMacState := workflowrt.DevFlowState{
			CodeRunner:  "macos",
			RootfsImage: "ignored-on-macos-0123456789abcdef.ext4",
			UIDesign: linear.UIDesignConfig{
				Enabled:  true,
				Platform: linear.UIPlatformIOS,
				Provider: linear.UIProviderMobbin,
			},
		}
		if got := iosMacState.EffectiveRootfsImage(); got != "" {
			t.Fatalf("effectiveRootfsImage on macos = %q, want empty", got)
		}
		if got := iosMacState.PlanningRootfsImage(); got != workflowrt.DefaultIOSPlanningImage {
			t.Fatalf("planningRootfsImage on iOS Mobbin macos = %q, want %q", got, workflowrt.DefaultIOSPlanningImage)
		}

		t.Setenv("HATCHERY_IOS_PLANNING_IMAGE", "custom-ios-plan-v2.ext4")
		if got := iosMacState.PlanningRootfsImage(); got != "custom-ios-plan-v2.ext4" {
			t.Fatalf("planningRootfsImage with env override = %q, want custom-ios-plan-v2.ext4", got)
		}

		nonUIMacState := workflowrt.DevFlowState{
			CodeRunner: "macos",
		}
		if got := nonUIMacState.PlanningRootfsImage(); got != "" {
			t.Fatalf("planningRootfsImage on non-UI macos = %q, want empty", got)
		}

		nonIOSState := workflowrt.DevFlowState{
			CodeRunner: "firecracker",
			UIDesign: linear.UIDesignConfig{
				Enabled:  false,
				Platform: "web",
				Provider: linear.UIProviderNone,
			},
		}
		if got := nonIOSState.PlanningRootfsImage(); got != "" {
			t.Fatalf("planningRootfsImage on non-iOS without custom rootfs = %q, want empty", got)
		}

		firecrackerCustom := workflowrt.DevFlowState{
			CodeRunner:  "firecracker",
			RootfsImage: "sachin-app-0123456789abcdef.ext4",
			UIDesign: linear.UIDesignConfig{
				Enabled:  true,
				Platform: linear.UIPlatformIOS,
				Provider: linear.UIProviderMobbin,
			},
		}
		if got := firecrackerCustom.PlanningRootfsImage(); got != "sachin-app-0123456789abcdef.ext4" {
			t.Fatalf("planningRootfsImage with explicit effectiveRootfsImage = %q, want project image", got)
		}
	})

	t.Run("Firecracker planning stages pass planningRootfsImage on iOS Mobbin macos project", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_PLANNING_IMAGE", "")

		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "propose", "design", "specs-tasks", "plan-demo":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "ok"}),
					}, nil
				case "proposal-review", "design-review", "specs-tasks-review":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"verdict":"approve","summary":"looks good"}`)}),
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
		provider := &flowtest.FakeForgeProvider{}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Forge:   func(_, _ string) (forge.Provider, error) { return provider, nil },
			Prompts: flowtest.MustTestPrompts(t),
		}
		in := workflowrt.DevFlowInput{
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
		state := workflowrt.DevFlowState{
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

		ctx := &flowtest.FakeDurableContext{}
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
		ctx.ParentState = state
		if _, err := handlePlanDemo(ctx, in, nil, rt); err != nil {
			t.Fatalf("handlePlanDemo: %v", err)
		}

		seen := make(map[string]bool)
		for _, call := range sb.Calls {
			seen[call.Stage] = true
			if call.Req.Image != workflowrt.DefaultIOSPlanningImage {
				t.Errorf("stage %q Image = %q, want %q", call.Stage, call.Req.Image, workflowrt.DefaultIOSPlanningImage)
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

	got, err := workflowrt.ParseAgyReviewVerdict(workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: sac350Prose})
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
			v, parseErr := workflowrt.ParseReviewVerdict(tc.raw)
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

	v, err := workflowrt.ParseReviewVerdict(sac503Raw)
	if err != nil {
		t.Fatalf("workflowrt.ParseReviewVerdict failed on SAC-503 paren-closed array: %v", err)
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
	v2, err := workflowrt.ParseReviewVerdict(embeddedMalformed)
	if err != nil {
		t.Fatalf("workflowrt.ParseReviewVerdict failed on embedded malformed JSON: %v", err)
	}
	if v2.Verdict != "revise" || len(v2.Issues) != 1 || len(v2.Findings) != 1 || v2.Findings[0].Line != 42 {
		t.Fatalf("unexpected embedded repaired verdict: %+v", v2)
	}
}

func TestCodeReviewRevisionLoopsThroughCI(t *testing.T) {
	t.Parallel()

	var stages []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, fmt.Sprintf("%s:%d", call.Stage, call.Cycle))
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "code-review":
				if call.Cycle == 1 {
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"revise","summary":"Add edge case guard","feedback":"Handle empty input"}`})}, nil
				}
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clean"}`})}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo verified"}`})}, nil
			case "implement":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Added guard"})}, nil
			case "push-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=bbbb2222\n"}, nil
			case "verify-ci":
				return microvm.Result{ID: id, State: "completed"}, nil
			default:
				return microvm.Result{}, fmt.Errorf("unexpected stage %s", call.Stage)
			}
		},
	}

	fg := &flowtest.FakeForgeProvider{}
	rt := workflowrt.Runtime{
		Sandbox: sb,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := workflowrt.DevFlowInput{
		IssueID:       "SAC-516",
		MaxImplCycles: 3,
		MaxCICycles:   3,
		SkipLinear:    true,
	}.WithDefaults()
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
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
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage == "verify-ci" {
				verifyCalls = append(verifyCalls, call.Req.Command)
				return microvm.Result{ID: fmt.Sprintf("job-verify-%d", len(verifyCalls)), State: "completed"}, nil
			}
			return microvm.Result{}, fmt.Errorf("unexpected stage %s", call.Stage)
		},
	}
	rt := workflowrt.Runtime{Sandbox: sb}
	state := &workflowrt.DevFlowState{
		IssueID:        "SAC-516",
		CIMode:         "local",
		VerifyCommand:  "swift test",
		HeadSHA:        "sha1111",
		WorkspaceJobID: "job-1",
		CICycles:       1,
	}

	passed, _, _, err := observeLocalCIOnce(&flowtest.FakeDurableContext{}, rt, state)
	if err != nil || !passed {
		t.Fatalf("first observeLocalCIOnce = (%v, %v), want (true, nil)", passed, err)
	}
	if len(verifyCalls) != 1 || state.VerifiedLocalCISHA != "sha1111" {
		t.Fatalf("after first run: verifyCalls=%v VerifiedLocalCISHA=%q", verifyCalls, state.VerifiedLocalCISHA)
	}

	// Second call on identical HeadSHA must skip re-running verify_command.
	state.CICycles++
	passed, summary, _, err := observeLocalCIOnce(&flowtest.FakeDurableContext{}, rt, state)
	if err != nil || !passed || !strings.Contains(summary, "sha1111") {
		t.Fatalf("second observeLocalCIOnce = (%v, %q, %v)", passed, summary, err)
	}
	if len(verifyCalls) != 1 {
		t.Fatalf("expected verify_command to be skipped on same HeadSHA, got calls=%v", verifyCalls)
	}

	// Advancing HeadSHA must re-run verify_command.
	state.HeadSHA = "sha2222"
	state.CICycles++
	passed, _, _, err = observeLocalCIOnce(&flowtest.FakeDurableContext{}, rt, state)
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
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.Stage)
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "verify-ci":
				if call.Cycle == 1 {
					return microvm.Result{ID: id, State: "failed", Stderr: "test failed"}, errors.New("exit 1")
				}
				return microvm.Result{ID: id, State: "completed"}, nil
			case "fix-ci":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Fixed"})}, nil
			case "push-ci-fix":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=cccc3333\n"}, nil
			case "demo-run":
				t.Fatalf("ci-and-fix must not run demo-run redundantly before code-review")
				return microvm.Result{}, nil
			default:
				return microvm.Result{}, fmt.Errorf("unexpected stage %s", call.Stage)
			}
		},
	}

	fg := &flowtest.FakeForgeProvider{}
	rt := workflowrt.Runtime{
		Sandbox: sb,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := workflowrt.DevFlowInput{
		IssueID:     "SAC-516",
		MaxCICycles: 3,
		SkipLinear:  true,
	}.WithDefaults()
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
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
	*flowtest.FakeForgeProvider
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

	in := workflowrt.DevFlowInput{StartFrom: "code-review", StopAfter: "code-review"}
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
	if shouldSkipDevFlowStage(workflowrt.DevFlowInput{}, "propose-and-review") {
		t.Fatal("expected nothing skipped when start_from and stop_after are empty")
	}
}

func TestDevFlowIntakeStartFromSeedsBranchAndOpenPR(t *testing.T) {
	var cloneCmd string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage == "intake" {
				cloneCmd = call.Req.Command
				return microvm.Result{ID: "ws-intake-existing", State: "completed", Stdout: "HEAD_SHA=deadbeef\n"}, nil
			}
			return microvm.Result{}, fmt.Errorf("unexpected sandbox call %s", call.Stage)
		},
	}
	fg := &fakeOpenPRFinderForge{
		FakeForgeProvider: &flowtest.FakeForgeProvider{},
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
	lin := &flowtest.FakeLinearClient{}
	rt := workflowrt.Runtime{
		Sandbox: sb,
		Linear:  lin,
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := workflowrt.DevFlowInput{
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

	st, err := handleIntake(&flowtest.FakeDurableContext{}, in, rt)
	if err != nil {
		t.Fatalf("handleIntake: %v", err)
	}
	if !strings.Contains(cloneCmd, "git 'clone'") || !strings.Contains(cloneCmd, "'--base' 'hatchery/sac-demo-fixture'") {
		t.Fatalf("expected existing-branch clone, got %q", cloneCmd)
	}
	if strings.Contains(cloneCmd, "'--branch'") {
		t.Fatalf("expected no --branch reset when resuming existing branch, got %q", cloneCmd)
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
	if len(lin.Moves) != 0 {
		t.Fatalf("expected intake not to move Linear to Planning when start_from=code-review, got moves=%+v", lin.Moves)
	}
}

func TestDevFlowIntakeStartFromAndStopAfterCloneSelection(t *testing.T) {
	tests := []struct {
		name             string
		startFrom        string
		stopAfter        string
		wantExisting     bool
		wantLinearMoves  int
		wantTraceElement string
	}{
		{
			name:             "start_from design-and-review clones base branch",
			startFrom:        "design-and-review",
			wantExisting:     false,
			wantLinearMoves:  0,
			wantTraceElement: "intake:clone",
		},
		{
			name:             "stop_after propose-and-review without start_from clones base branch",
			stopAfter:        "propose-and-review",
			wantExisting:     false,
			wantLinearMoves:  1,
			wantTraceElement: "intake:clone",
		},
		{
			name:             "start_from design-and-review with stop_after design-and-review clones base branch",
			startFrom:        "design-and-review",
			stopAfter:        "design-and-review",
			wantExisting:     false,
			wantLinearMoves:  0,
			wantTraceElement: "intake:clone",
		},
		{
			name:             "start_from apply-change checks out existing branch",
			startFrom:        "apply-change",
			wantExisting:     true,
			wantLinearMoves:  0,
			wantTraceElement: "intake:checkout-existing",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var cloneCmd string
			sb := &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					if call.Stage == "intake" {
						cloneCmd = call.Req.Command
						return microvm.Result{ID: "ws-intake", State: "completed", Stdout: "HEAD_SHA=abc123\n"}, nil
					}
					return microvm.Result{}, fmt.Errorf("unexpected sandbox call %s", call.Stage)
				},
			}
			lin := &flowtest.FakeLinearClient{}
			rt := workflowrt.Runtime{
				Sandbox: sb,
				Linear:  lin,
			}
			in := workflowrt.DevFlowInput{
				IssueID:     "SAC-366",
				Title:       "Slice 7.1",
				Repo:        "sachin/polestr",
				GitProvider: "forgejo",
				GitRemote:   "https://forge.example/sachin/polestr.git",
				BaseBranch:  "main",
				StartFrom:   tc.startFrom,
				StopAfter:   tc.stopAfter,
			}

			st, err := handleIntake(&flowtest.FakeDurableContext{}, in, rt)
			if err != nil {
				t.Fatalf("handleIntake: %v", err)
			}
			if tc.wantExisting {
				if !strings.Contains(cloneCmd, "'--base' 'hatchery/sac-366'") || strings.Contains(cloneCmd, "'--branch'") {
					t.Fatalf("expected existing-branch checkout, got %q", cloneCmd)
				}
			} else {
				if !strings.Contains(cloneCmd, "'--base' 'main'") || !strings.Contains(cloneCmd, "'--branch' 'hatchery/sac-366'") {
					t.Fatalf("expected base-branch clone creating local hatchery/sac-366, got %q", cloneCmd)
				}
			}
			if !slices.Contains(st.Trace, tc.wantTraceElement) {
				t.Fatalf("expected %q in trace, got %v", tc.wantTraceElement, st.Trace)
			}
			if len(lin.Moves) != tc.wantLinearMoves {
				t.Fatalf("len(lin.Moves) = %d, want %d (moves=%+v)", len(lin.Moves), tc.wantLinearMoves, lin.Moves)
			}
		})
	}
}

func TestDevFlowStartFromPassesStateThroughSkippedNodes(t *testing.T) {
	// Zero sandbox, forge, or linear dependencies configured: skipped nodes must
	// pass parent state through without touching external services or VMs.
	rt := workflowrt.Runtime{}
	in := workflowrt.DevFlowInput{
		IssueID:   "SAC-901",
		StartFrom: "code-review",
		StopAfter: "code-review",
	}
	seed := workflowrt.DevFlowState{
		IssueID:  "SAC-901",
		Repo:     "sachin/hatchery-test",
		Branch:   "hatchery/sac-demo-fixture",
		ChangeID: "sac-demo-fixture",
		PRNumber: 77,
		HeadSHA:  "feedface",
	}

	type stageFn func(hatchet.DurableContext, workflowrt.DevFlowInput, *hatchet.Task, workflowrt.Runtime) (workflowrt.DevFlowState, error)
	stages := []struct {
		name string
		fn   stageFn
	}{
		{"propose-and-review", handleProposeAndReview},
		{"design-and-review", handleDesignAndReview},
		{"specs-and-tasks", handleSpecsAndTasks},
		{"plan-demo", handlePlanDemo},
		{workflowrt.DevFlowOpenWIPPRNode, func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
			return handleOpenWIPPR(ctx, raw, parent, rt)
		}},
		{"apply-change", handleApplyChange},
		{"ci-and-fix", handleCIAndFix},
	}

	cur := seed
	for _, s := range stages {
		ctx := &flowtest.FakeDurableContext{ParentState: cur}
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
		{"conclude", HandleConclude},
	}
	for _, s := range tailStages {
		ctx := &flowtest.FakeDurableContext{ParentState: cur}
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

func TestDevFlowBoundedCIWaitEscalatesAndFailsFast(t *testing.T) {
	t.Run("MaxWait timeout escalates cleanly to Needs Human when WaitForHuman=true", func(t *testing.T) {
		tick := 0
		baseTime := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		lin := &flowtest.FakeLinearClient{}
		fg := &flowtest.FakeForgeProvider{
			CiResponses: []forge.CIStatus{
				{State: forge.CIStatePending, Summary: "hung runner", Jobs: []forge.CheckJob{{Name: "quality", Status: "running"}}},
				{State: forge.CIStatePending, Summary: "hung runner", Jobs: []forge.CheckJob{{Name: "quality", Status: "running"}}},
				{State: forge.CIStateSuccess, Summary: "all checks green"},
			},
		}
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				t.Fatalf("unexpected sandbox call %q during CI wait timeout escalation", call.Stage)
				return microvm.Result{}, nil
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			Prompts: flowtest.MustTestPrompts(t),
			NowFn: func() time.Time {
				cur := baseTime.Add(time.Duration(tick) * 5 * time.Minute)
				tick++
				return cur
			},
		}
		flow := New(rt, workflowrt.WithCIWaitPolicy(workflowrt.CIWaitPolicy{MaxWait: 10 * time.Minute}))
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-533",
				Title:          "Bounded CI wait escalation",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-533",
				WorkspaceJobID: "job-1",
				HeadSHA:        "deadbeef1234",
				PRNumber:       19,
			},
			WaitResults: []any{workflowrt.HumanGateResponse{IssueID: "SAC-533", Gate: "ci-escalation", Action: "resume", Feedback: "restarted runner"}},
		}

		st, err := flow.handleCIAndFix(ctx, workflowrt.DevFlowInput{IssueID: "SAC-533", MaxCICycles: 2, WaitForHuman: true}, nil)
		if err != nil {
			t.Fatalf("flow.handleCIAndFix: %v", err)
		}
		if !st.CIPassed {
			t.Fatalf("expected CIPassed=true after human resume, got %+v", st)
		}
		if !slices.Contains(st.Trace, "linear:Needs Human") {
			t.Fatalf("expected Needs Human escalation in trace, got %v", st.Trace)
		}
		foundTimeoutComment := false
		for _, m := range lin.Moves {
			if m.State == "Needs Human" && strings.Contains(m.Comment.Body, "CI wait timed out") {
				foundTimeoutComment = true
			}
		}
		if !foundTimeoutComment {
			t.Fatalf("expected Needs Human comment mentioning CI wait timeout, got %+v", lin.Moves)
		}
	})

	t.Run("NoChecksGrace timeout returns clear error when WaitForHuman=false", func(t *testing.T) {
		tick := 0
		baseTime := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		fg := &flowtest.FakeForgeProvider{
			CiResponses: []forge.CIStatus{
				{State: forge.CIStatePending, Summary: "no checks reported"},
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{},
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			Prompts: flowtest.MustTestPrompts(t),
			NowFn: func() time.Time {
				cur := baseTime.Add(time.Duration(tick) * 2 * time.Minute)
				tick++
				return cur
			},
		}
		flow := New(rt, workflowrt.WithCIWaitPolicy(workflowrt.CIWaitPolicy{NoChecksGrace: 2 * time.Minute}))
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-533",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-533",
				WorkspaceJobID: "job-1",
				HeadSHA:        "cafebabe1234",
			},
		}
		_, err := flow.handleCIAndFix(ctx, workflowrt.DevFlowInput{IssueID: "SAC-533", MaxCICycles: 2, WaitForHuman: false}, nil)
		if !errors.Is(err, workflowrt.ErrCINoChecksReported) {
			t.Fatalf("expected ErrCINoChecksReported, got %v", err)
		}
	})
}

func TestHandlePRReview_HonestMaxImplCyclesHandoffBody(t *testing.T) {
	t.Parallel()

	t.Run("replaces stale WIP placeholder when code review never approved within MaxImplCycles", func(t *testing.T) {
		t.Parallel()

		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{
				Number:  77,
				HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/77",
				HeadSHA: "sha-final",
				State:   "open",
				Draft:   true,
				Body:    buildDraftPRBody(workflowrt.DevFlowState{IssueID: "SAC-537", ChangeID: "sac-537"}),
			},
		}
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				t.Fatalf("unexpected sandbox stage %q during MaxImplCycles handoff (must not publish unverified demo bundle)", call.Stage)
				return microvm.Result{}, nil
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:              "SAC-537",
				IssueURL:             "https://linear.app/sachin/issue/SAC-537",
				Title:                "Review severity gate",
				GitProvider:          "forgejo",
				GitRemote:            "https://forgejo.local/sachin/hatchery-test.git",
				Repo:                 "sachin/hatchery-test",
				BaseBranch:           "main",
				Branch:               "hatchery/sac-537",
				ProposalPRURL:        "https://forgejo.local/sachin/hatchery-test/pulls/75",
				DesignPRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/76",
				PRNumber:             77,
				PRURL:                "https://forgejo.local/sachin/hatchery-test/pulls/77",
				HeadSHA:              "sha-final",
				ImplCycles:           3,
				ReviewVerdict:        "revise",
				ReviewFeedback:       "### Required Fixes\n- **[security/high]** Missing rate limit check",
				MaxImplCyclesReached: true,
				DemoFailureReason:    "Code review did not approve within MaxImplCycles (3 cycle(s)), so visual demo verification could not complete: Missing rate limit check",
				WorkspaceJobID:       "job-cr-3",
			},
		}

		state, err := handlePRReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-537", WaitForHuman: false}, nil, rt)
		if err != nil {
			t.Fatalf("handlePRReview: %v", err)
		}
		if len(fg.UpdatedPRBodies) != 1 || fg.MarkReadyCalls != 1 {
			t.Fatalf("expected 1 PR body update and 1 MarkPRReady call, got bodies=%d markReady=%d", len(fg.UpdatedPRBodies), fg.MarkReadyCalls)
		}
		body := fg.UpdatedPRBodies[0]
		if strings.Contains(body, wipDraftPRPlaceholder) {
			t.Fatalf("handoff PR body still contains stale WIP placeholder:\n%s", body)
		}
		for _, want := range []string{
			"MaxImplCycles",
			"3 cycle(s)",
			"Code Review Verdict:** `revise`",
			"not run (blocked by code review)",
			"Code review did not approve within MaxImplCycles",
			"Missing rate limit check",
			"[Linear SAC-537](https://linear.app/sachin/issue/SAC-537)",
			"[Proposal PR](https://forgejo.local/sachin/hatchery-test/pulls/75)",
			"[Design PR](https://forgejo.local/sachin/hatchery-test/pulls/76)",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("handoff PR body missing %q:\n%s", want, body)
			}
		}
		if !slices.Contains(state.Trace, "pr:handoff-max-cycles") {
			t.Fatalf("trace missing pr:handoff-max-cycles: %v", state.Trace)
		}
	})

	t.Run("chains code-review post-salvage failure into honest PR handoff body", func(t *testing.T) {
		t.Parallel()

		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{
				Number:  78,
				HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/78",
				HeadSHA: "sha-code-ok",
				State:   "open",
				Draft:   true,
				Body:    buildDraftPRBody(workflowrt.DevFlowState{IssueID: "SAC-537", ChangeID: "sac-537"}),
			},
		}
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "code-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Code approved"}`})}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "failed", Stderr: "simulator boot timed out"}, errors.New("exit 1")
				case "demo-salvage":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Adjusted demo wait timeout"})}, nil
				case "demo-salvage-guard":
					return microvm.Result{ID: id, State: "completed"}, nil
				default:
					t.Fatalf("unexpected stage %s:%d", call.Stage, call.Cycle)
					return microvm.Result{}, nil
				}
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		in := workflowrt.DevFlowInput{IssueID: "SAC-537", MaxImplCycles: 1, WaitForHuman: false}
		crCtx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-537",
				IssueURL:       "https://linear.app/sachin/issue/SAC-537",
				Title:          "Post-salvage handoff",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-537",
				PRNumber:       78,
				PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/78",
				HeadSHA:        "sha-code-ok",
				ImplCycles:     1,
				WorkspaceJobID: "job-apply-1",
			},
		}

		crState, err := handleCodeReview(crCtx, in, nil, rt)
		if err != nil {
			t.Fatalf("handleCodeReview: %v", err)
		}
		if !crState.DemoSalvageUsed || !crState.MaxImplCyclesReached {
			t.Fatalf("expected salvage used and MaxImplCyclesReached after failed salvage: %+v", crState)
		}

		prCtx := &flowtest.FakeDurableContext{ParentState: crState}
		prState, err := handlePRReview(prCtx, in, nil, rt)
		if err != nil {
			t.Fatalf("handlePRReview: %v", err)
		}
		if len(fg.UpdatedPRBodies) != 1 || fg.MarkReadyCalls != 1 {
			t.Fatalf("expected 1 PR body update and 1 MarkPRReady call, got bodies=%d markReady=%d", len(fg.UpdatedPRBodies), fg.MarkReadyCalls)
		}
		body := fg.UpdatedPRBodies[0]
		if strings.Contains(body, wipDraftPRPlaceholder) {
			t.Fatalf("post-salvage handoff PR body still contains stale WIP placeholder:\n%s", body)
		}
		for _, want := range []string{
			"MaxImplCycles",
			"Code Review Verdict:** `approve`",
			"Visual Demo Verdict:** `revise`",
			"1-Shot Demo Salvage Pass:** Attempted (demo-only; zero repository edits)",
			"1-shot demo-only salvage pass",
			"simulator boot timed out",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("post-salvage handoff PR body missing %q:\n%s", want, body)
			}
		}
		if !slices.Contains(prState.Trace, "pr:handoff-max-cycles") {
			t.Fatalf("trace missing pr:handoff-max-cycles: %v", prState.Trace)
		}
	})
}

type fakeRepoFileReader map[string][]byte

func (m fakeRepoFileReader) ReadRepoFile(_ context.Context, _, _, filePath string) ([]byte, bool, error) {
	data, ok := m[filePath]
	return data, ok, nil
}

func TestDevFlowIntake_PlatformPackAndProjectDeltaLoading(t *testing.T) {
	reader := fakeRepoFileReader{
		".hatchery/config.yaml":         []byte("setup_command: make repo-generate\nfast_verify_command: make repo-fast\nverify_command: make repo-check\nui_design:\n  design_system_path: docs/design/custom-ds.md\n  mockup_viewport: 402x874\n"),
		".hatchery/agents/architect.md": []byte("REPO_DEVFLOW_ARCH_DELTA"),
		".hatchery/agents/builder.md":   []byte("REPO_DEVFLOW_BUILDER_DELTA"),
	}
	rt := workflowrt.Runtime{
		Sandbox:   &flowtest.FakeSandboxRunner{},
		Prompts:   flowtest.MustTestPrompts(t),
		RepoFiles: func(_, _ string) (workflowrt.RepoFileReader, error) { return reader, nil },
		Projects: map[string]linear.ProjectConfig{
			"polestr": {
				Repo:          "sachin/polestr",
				Platform:      linear.PlatformIOS,
				CodeRunner:    "macos",
				CIMode:        "forge",
				VerifyCommand: "make operator-check",
				UIDesign:      linear.UIDesignConfig{Enabled: true},
			},
		},
	}

	st, err := handleIntake(&flowtest.FakeDurableContext{}, workflowrt.DevFlowInput{
		IssueID:       "SAC-554",
		Title:         "Wire platform packs into devflow intake",
		Repo:          "sachin/polestr",
		GitRemote:     "https://forgejo.local/sachin/polestr.git",
		VerifyCommand: "make operator-check",
		SkipLinear:    true,
	}, rt)
	if err != nil {
		t.Fatalf("handleIntake: %v", err)
	}
	if st.Platform != linear.PlatformIOS {
		t.Fatalf("Platform = %q, want ios", st.Platform)
	}
	if st.SetupCommand != "make repo-generate" || st.FastVerifyCommand != "make repo-fast" || st.VerifyCommand != "make operator-check" {
		t.Fatalf("merged commands = (setup=%q, fast=%q, verify=%q)", st.SetupCommand, st.FastVerifyCommand, st.VerifyCommand)
	}
	if !st.HasMobbinUIDesign() || st.UIDesign.DesignSystemPath != "docs/design/custom-ds.md" || st.UIDesign.MockupViewport != "402x874" {
		t.Fatalf("merged UIDesign = %+v", st.UIDesign)
	}
	if st.ProjectDelta.AgentGuidance(packs.HatArchitect) != "REPO_DEVFLOW_ARCH_DELTA" {
		t.Fatalf("architect delta = %q", st.ProjectDelta.AgentGuidance(packs.HatArchitect))
	}

	rendered, err := rt.RenderPrompt(prompts.Implementer, st.ImplementerPromptData(""))
	if err != nil {
		t.Fatalf("RenderPrompt(Implementer): %v", err)
	}
	for _, want := range []string{
		"## Platform Pack Guidance (platform: ios)",
		"axe",
		"<project_delta>\nREPO_DEVFLOW_BUILDER_DELTA\n</project_delta>",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered Implementer prompt missing %q:\n%s", want, rendered)
		}
	}
}
