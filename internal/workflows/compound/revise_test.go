package compound

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func runTestCompoundReviseDAG(ctx *flowtest.FakeDurableContext, in ReviseInput, rt workflowrt.Runtime) (compoundReviseState, error) {
	s1, err := handleTriageCompoundPR(ctx, in, rt)
	if err != nil {
		return s1, err
	}
	ctx.ParentQueue = []any{s1}
	s2, err := handleReviseCompound(ctx, in, nil, rt)
	if err != nil {
		return s2, err
	}
	ctx.ParentQueue = []any{s2}
	s3, err := handleEvalAndUpdateCompoundPR(ctx, in, nil, rt)
	if err != nil {
		return s3, err
	}
	ctx.ParentQueue = []any{s3}
	return handleCompoundReviseCIAndFix(ctx, in, nil, rt)
}

func testReviseProjectRegistry() map[string]linear.ProjectConfig {
	return map[string]linear.ProjectConfig{
		"polestr": {
			Repo:        "sachin/polestr",
			BaseBranch:  "main",
			GitProvider: "forgejo",
			GitRemote:   "http://forgejo.local/sachin/polestr.git",
			BotUsername: "hatchery-bot",
			CodeRunner:  "macos",
			Compound: linear.CompoundConfig{
				Enabled:      true,
				Reviewers:    []string{"sachin"},
				EvalMode:     linear.CompoundEvalModeProject,
				EvalTasksDir: "evals/tasks",
			},
		},
	}
}

func TestCompoundReviseAutoMergesOnApproval(t *testing.T) {
	now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	fp := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{
					Number:  44,
					Title:   "[Compound 2026-12-15] Extract demo check",
					Head:    defaultCompoundBranch,
					Base:    "main",
					State:   "open",
					HTMLURL: "https://forgejo.local/sachin/polestr/pulls/44",
				},
				Reviews: []forge.PRReview{
					{ID: 10, Author: "sachin", State: forge.ReviewStateApproved, SubmittedAt: now},
				},
			},
		},
	}
	rt := workflowrt.Runtime{
		NowFn:    func() time.Time { return now },
		Projects: testReviseProjectRegistry(),
		Forge: func(_, _ string) (forge.Provider, error) {
			return fp, nil
		},
	}

	state, err := runTestCompoundReviseDAG(&flowtest.FakeDurableContext{}, ReviseInput{
		Repo:        "sachin/polestr",
		PRNumber:    44,
		EventAction: "approved",
		Author:      "sachin",
	}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundReviseDAG: %v", err)
	}
	if state.Decision != compoundReviseActionMerged || !state.Merged {
		t.Fatalf("state = %+v, want Decision=merged Merged=true", state)
	}
	if len(fp.MergedPRs) != 1 || fp.MergedPRs[0] != 44 {
		t.Fatalf("MergedPRs = %v, want [44]", fp.MergedPRs)
	}
}

func TestCompoundReviseSkipsAlreadyHandledFeedback(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	fp := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{
					Number: 44,
					Head:   defaultCompoundBranch,
					Base:   "main",
					State:  "open",
				},
				Reviews: []forge.PRReview{
					{
						ID:          96,
						Author:      "sachin",
						State:       forge.ReviewStateRequestChanges,
						SubmittedAt: t0,
						Comments: []forge.PRReviewComment{
							{ID: 994, Author: "sachin", Path: "Makefile", Line: 40, Body: "Move inline bash to scripts/check-demo.sh"},
						},
					},
				},
				Comments: []forge.PRComment{
					{ID: 1001, Author: "hatchery-bot", Body: "Addressed compound PR feedback (round 1):\n\n- Extracted scripts/check-demo.sh", CreatedAt: t0.Add(2 * time.Minute)},
				},
			},
		},
	}
	rt := workflowrt.Runtime{
		NowFn:    func() time.Time { return t0.Add(5 * time.Minute) },
		Projects: testReviseProjectRegistry(),
		Forge: func(_, _ string) (forge.Provider, error) {
			return fp, nil
		},
	}

	state, err := runTestCompoundReviseDAG(&flowtest.FakeDurableContext{}, ReviseInput{
		Repo:     "sachin/polestr",
		PRNumber: 44,
	}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundReviseDAG: %v", err)
	}
	if state.Decision != compoundReviseActionNoop {
		t.Fatalf("Decision = %q, want noop", state.Decision)
	}
}

func TestCompoundReviseFullFeedbackEvalAndUpdatePR(t *testing.T) {
	now := time.Date(2026, 12, 15, 14, 30, 0, 0, time.UTC)
	fp := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{
					Number:  44,
					Title:   "[Compound 2026-12-15] Old title",
					Head:    defaultCompoundBranch,
					Base:    "main",
					State:   "open",
					HTMLURL: "https://forgejo.local/sachin/polestr/pulls/44",
				},
				Reviews: []forge.PRReview{
					{
						ID:          96,
						Author:      "sachin",
						State:       forge.ReviewStateRequestChanges,
						CommitID:    "aaaa1111",
						SubmittedAt: now,
						Comments: []forge.PRReviewComment{
							{ID: 994, CommitID: "aaaa1111", Author: "sachin", Path: "Makefile", Line: 42, Body: "Extract inline bash into scripts/check-demo.sh"},
						},
					},
				},
			},
		},
	}

	propJSON, _ := json.Marshal(compoundProposal{
		Summary:      "Extract demo check into scripts/check-demo.sh and drop dark mode",
		TargetLayer:  "script_or_lint",
		ChangedFiles: []string{"Makefile", "scripts/check-demo.sh"},
		Rationale:    "- Replaced inline Makefile bash with reusable `scripts/check-demo.sh`.",
		Reply:        "- Extracted inline `Makefile` script into `scripts/check-demo.sh`.",
		CommentReplies: []forge.ParsedInlineReply{
			{CommentID: 994, Status: "fixed", Body: "Moved to scripts/check-demo.sh."},
		},
	})
	agyResp := flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
		Status:           "SUCCESS",
		StructuredOutput: json.RawMessage(propJSON),
	})

	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-revise-checkout":
				return microvm.Result{
					ID:     "job-checkout",
					State:  "completed",
					Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=aaaa1111\nCOMPOUND_DIFF_START\n+inline bash\nCOMPOUND_DIFF_END\n",
				}, nil
			case "revise-compound":
				return microvm.Result{ID: "job-agent", State: "completed", Stdout: agyResp}, nil
			case "compound-revise-inspect":
				return microvm.Result{
					ID:    "job-inspect",
					State: "completed",
					Stdout: strings.Join([]string{
						"CHANGED_FILES_START",
						"Makefile",
						"scripts/check-demo.sh",
						"CHANGED_FILES_END",
						"AGENTS_MD_NET_DELTA=2",
						"BASELINE_TAR_B64=",
						"CANDIDATE_TAR_B64=",
						"HEAD_SHA=bbbb2222",
					}, "\n"),
				}, nil
			case "compound-push":
				return microvm.Result{ID: "job-push", State: "completed", Stdout: "HEAD_SHA=bbbb2222\n"}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	passed := true
	reward := 1.0
	tokens := 120000
	evalCalled := false
	rt := workflowrt.Runtime{
		NowFn:    func() time.Time { return now },
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: testReviseProjectRegistry(),
		Sandbox:  sb,
		Forge: func(_, _ string) (forge.Provider, error) {
			return fp, nil
		},
		EvalGate: func(_ context.Context, req workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			evalCalled = true
			if !req.RequireTargetTasks || req.EvalMode != linear.CompoundEvalModeProject {
				t.Fatalf("unexpected eval req: %+v", req)
			}
			return workflowrt.HarborEvalGateResponse{
				Passed: true,
				Scorecard: workflowrt.HarborScorecard{
					Passed:           true,
					MedianTokenDelta: 3.5,
					Tasks: []workflowrt.HarborScorecardTaskRow{
						{
							TaskID:          "tier-b-polestr-ddd",
							BaselinePassed:  &passed,
							BaselineReward:  &reward,
							BaselineTokens:  &tokens,
							CandidatePassed: true,
							CandidateReward: &reward,
							CandidateTokens: &tokens,
						},
					},
				},
			}, nil
		},
	}

	state, err := runTestCompoundReviseDAG(&flowtest.FakeDurableContext{}, ReviseInput{
		Repo:        "sachin/polestr",
		PRNumber:    44,
		EventAction: "request_changes",
		Author:      "sachin",
	}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundReviseDAG: %v", err)
	}
	if !evalCalled || !state.Target.EvalPassed || !state.Target.PRUpdated {
		t.Fatalf("unexpected final state: evalCalled=%v state=%+v", evalCalled, state)
	}
	if len(fp.UpdatedPRTitles) != 2 || !strings.Contains(fp.UpdatedPRTitles[len(fp.UpdatedPRTitles)-1], "[Compound 2026-12-15]") {
		t.Fatalf("UpdatedPRTitles = %v", fp.UpdatedPRTitles)
	}
	if len(fp.PRComments) != 1 || !strings.HasPrefix(fp.PRComments[0], compoundReplyPrefixAddressed+"1):") || !strings.Contains(fp.PRComments[0], "CI is green.") {
		t.Fatalf("PRComments = %+v", fp.PRComments)
	}
	if len(fp.RequestedReviewers) != 1 || len(fp.RequestedReviewers[0]) != 1 || fp.RequestedReviewers[0][0] != "sachin" {
		t.Fatalf("RequestedReviewers = %v, want [[sachin]]", fp.RequestedReviewers)
	}
	if len(fp.RepliedReviewComments) != 1 || len(fp.RepliedReviewComments[0]) != 1 {
		t.Fatalf("RepliedReviewComments = %+v, want 1 inline reply", fp.RepliedReviewComments)
	}
	if got := fp.RepliedReviewComments[0][0]; got.CommentID != 994 || got.CommitID != "aaaa1111" || got.Body != "**Fixed:** Moved to scripts/check-demo.sh." {
		t.Fatalf("inline reply = %+v", got)
	}
}

func TestCompoundReviseReplyOnlySkipsEvalAndPostsAnswer(t *testing.T) {
	now := time.Date(2026, 12, 15, 14, 30, 0, 0, time.UTC)
	fp := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{
					Number: 44,
					Head:   defaultCompoundBranch,
					Base:   "main",
					State:  "open",
				},
				Comments: []forge.PRComment{
					{ID: 77, Author: "sachin", Body: "What is the cost of simctl clone?", CreatedAt: now},
				},
			},
		},
	}
	propJSON, _ := json.Marshal(compoundProposal{
		Summary:      "Answer simulator clone cost question",
		TargetLayer:  "skill",
		ChangedFiles: nil,
		Rationale:    "Answered reviewer question without code edits.",
		Reply:        "APFS clone is fast (~2-5s) but cold booting a second simulator adds ~1.5-3 GiB RAM.",
	})
	agyResp := flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
		Status:           "SUCCESS",
		StructuredOutput: json.RawMessage(propJSON),
	})
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-revise-checkout":
				return microvm.Result{ID: "j1", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=same1111\n"}, nil
			case "revise-compound":
				return microvm.Result{ID: "j2", State: "completed", Stdout: agyResp}, nil
			case "compound-revise-inspect":
				return microvm.Result{ID: "j3", State: "completed", Stdout: "CHANGED_FILES_START\nCHANGED_FILES_END\nHEAD_SHA=same1111\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	rt := workflowrt.Runtime{
		NowFn:    func() time.Time { return now },
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: testReviseProjectRegistry(),
		Sandbox:  sb,
		Forge: func(_, _ string) (forge.Provider, error) {
			return fp, nil
		},
		EvalGate: func(_ context.Context, _ workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			t.Fatal("EvalGate must not run for reply-only revision")
			return workflowrt.HarborEvalGateResponse{}, nil
		},
	}

	state, err := runTestCompoundReviseDAG(&flowtest.FakeDurableContext{}, ReviseInput{
		Repo:     "sachin/polestr",
		PRNumber: 44,
	}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundReviseDAG: %v", err)
	}
	if !state.ReplyOnly {
		t.Fatalf("expected ReplyOnly=true, got %+v", state)
	}
	if len(fp.PRComments) != 1 || !strings.HasPrefix(fp.PRComments[0], compoundReplyPrefixReplied+"1):") {
		t.Fatalf("expected reply comment posted, got %+v", fp.PRComments)
	}
}

func TestCompoundReviseRejectsNonCompoundBranch(t *testing.T) {
	now := time.Date(2026, 12, 15, 14, 30, 0, 0, time.UTC)
	fp := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{
					Number: 55,
					Head:   "feat/normal-branch",
					Base:   "main",
					State:  "open",
				},
				Reviews: []forge.PRReview{
					{ID: 1, Author: "sachin", State: forge.ReviewStateApproved, SubmittedAt: now},
				},
			},
		},
	}
	rt := workflowrt.Runtime{
		NowFn:    func() time.Time { return now },
		Projects: testReviseProjectRegistry(),
		Forge: func(_, _ string) (forge.Provider, error) {
			return fp, nil
		},
	}

	state, err := runTestCompoundReviseDAG(&flowtest.FakeDurableContext{}, ReviseInput{
		Repo:     "sachin/polestr",
		PRNumber: 55,
	}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundReviseDAG: %v", err)
	}
	if state.Decision != compoundReviseActionNoop || len(fp.MergedPRs) != 0 {
		t.Fatalf("non-compound PR must noop and never merge: state=%+v merged=%v", state, fp.MergedPRs)
	}
	conc := compoundReviseConcurrency()
	if conc.Expression != "input.repo" || conc.MaxRuns == nil || *conc.MaxRuns != 1 || conc.LimitStrategy == nil || *conc.LimitStrategy != hatchet.GroupRoundRobin {
		t.Fatalf("unexpected concurrency config: %+v", conc)
	}
}
