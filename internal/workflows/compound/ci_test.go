package compound

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/langfuse"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func TestCompoundCIAndFixRecoversFromAllowlistedFailure(t *testing.T) {
	now := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	baseTar := makeTestTarGzB64(t, map[string]string{"scripts/check-demo.sh": "#!/bin/sh\necho old\n"})
	candTar := makeTestTarGzB64(t, map[string]string{"scripts/check-demo.sh": "#!/bin/sh\necho fixed\n"})

	fp := &flowtest.FakeForgeProvider{
		CiResponses: []forge.CIStatus{
			{State: forge.CIStateFailure, Summary: "shellcheck failed on scripts/check-demo.sh"},
			{State: forge.CIStateSuccess, Summary: "all checks green"},
		},
		FailingLogs: "scripts/check-demo.sh:12: SC2086 Double quote to prevent globbing",
	}
	scores := &fakeScorePoster{}
	var evalCalls int
	var sawCIFeedback bool

	fixPropJSON, _ := json.Marshal(compoundProposal{
		Summary:      "Fix shellcheck quoting in check-demo.sh",
		TargetLayer:  "script_or_lint",
		ChangedFiles: []string{"scripts/check-demo.sh"},
		Rationale:    "Quotes variables in scripts/check-demo.sh to satisfy CI.",
		Reply:        "Fixed SC2086 quoting in scripts/check-demo.sh.",
	})

	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-ci-prep":
				return microvm.Result{ID: "ws-prep", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\n"}, nil
			case "fix-ci":
				if strings.Contains(flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command), "SC2086") {
					sawCIFeedback = true
				}
				rawOut, _ := json.Marshal(map[string]any{"response": string(fixPropJSON)})
				return microvm.Result{ID: "ws-fix", State: "completed", Stdout: string(rawOut) + "\n"}, nil
			case "compound-ci-inspect":
				stdout := strings.Join([]string{
					"CHANGED_FILES_START",
					"scripts/check-demo.sh",
					"CHANGED_FILES_END",
					"AGENTS_MD_NET_DELTA=0",
					"BASELINE_TAR_B64=" + baseTar,
					"CANDIDATE_TAR_B64=" + candTar,
					"HEAD_SHA=fixedsha2",
				}, "\n")
				return microvm.Result{ID: "ws-inspect", State: "completed", Stdout: stdout}, nil
			case "compound-push":
				return microvm.Result{ID: "ws-push", State: "completed", Stdout: "HEAD_SHA=fixedsha2\n"}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	bPass := true
	bRew := 1.0
	cRew := 1.0
	tok := 100
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: testCompoundProjectRegistry(),
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
		Langfuse: scores,
		NowFn:    func() time.Time { return now },
		EvalGate: func(_ context.Context, _ workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			evalCalls++
			return workflowrt.HarborEvalGateResponse{
				Passed: true,
				Scorecard: workflowrt.HarborScorecard{
					Passed:           true,
					MedianTokenDelta: 1.0,
					Tasks: []workflowrt.HarborScorecardTaskRow{
						{
							TaskID:          "tier-a-demo",
							BaselinePassed:  &bPass,
							BaselineReward:  &bRew,
							BaselineTokens:  &tok,
							CandidatePassed: true,
							CandidateReward: &cRew,
							CandidateTokens: &tok,
						},
					},
				},
			}, nil
		},
	}

	state := compoundFlowState{
		RunDate:        "2026-12-16",
		ActionRequired: true,
		Targets: []compoundTargetState{
			{
				Project:        "hatchery-test",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				CompoundBranch: defaultCompoundBranch,
				HeadSHA:        "initialsha1",
				WorkspaceJobID: "ws-open",
				ChangedFiles:   []string{"scripts/check-demo.sh"},
				EvalPassed:     true,
				PRNumber:       48,
				PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/48",
				PRDraft:        true,
				PRState:        "open",
				Proposal:       compoundProposal{Summary: "Add check-demo.sh"},
			},
		},
	}
	ctx := &flowtest.FakeDurableContext{ParentQueue: []any{state}}
	out, err := handleCompoundCIAndFix(ctx, compoundFlowInput{}, nil, rt)
	if err != nil {
		t.Fatalf("handleCompoundCIAndFix: %v", err)
	}
	if !sawCIFeedback {
		t.Fatal("expected failing CI logs to be injected into compounder prompt")
	}
	if evalCalls != 1 {
		t.Fatalf("expected Harbor eval gate to re-run once for CI fix, got %d", evalCalls)
	}
	target := out.Targets[0]
	if !target.CIPassed || target.CICycles != 2 || target.HeadSHA != "fixedsha2" {
		t.Fatalf("unexpected target state: %+v", target)
	}
	if fp.MarkReadyCalls != 1 {
		t.Fatalf("MarkReadyCalls = %d, want 1", fp.MarkReadyCalls)
	}
	if len(fp.RequestedReviewers) != 1 || !slices.Equal(fp.RequestedReviewers[0], []string{"sachin"}) {
		t.Fatalf("RequestedReviewers = %+v, want [[sachin]]", fp.RequestedReviewers)
	}
	if len(fp.UpdatedPRBodies) == 0 || !strings.Contains(fp.UpdatedPRBodies[len(fp.UpdatedPRBodies)-1], "- **CI:** `PASS`") {
		t.Fatalf("expected PR body to report CI PASS, got %+v", fp.UpdatedPRBodies)
	}
	foundCIFirstPass := false
	for _, s := range scores.scores {
		if s.Name == langfuse.ScoreCIFirstPass && s.Value == 0.0 {
			foundCIFirstPass = true
		}
	}
	if !foundCIFirstPass {
		t.Fatalf("expected ci_first_pass=0.0 score after retry pass, got %+v", scores.scores)
	}
}

func TestCompoundCIAndFixBlocksUnfixableFailureOutsideAllowlist(t *testing.T) {
	now := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	fp := &flowtest.FakeForgeProvider{
		CiResponses: []forge.CIStatus{
			{State: forge.CIStateFailure, Summary: "make deadcode failed in PolestrApp"},
		},
		FailingLogs: "Sources/PolestrApp/Workspace/RoutineQuickFrameSummaryCard.swift:9:8: warning: Unused struct",
	}
	diagJSON, _ := json.Marshal(compoundProposal{
		Summary:      "Guard demo scripts",
		TargetLayer:  "script_or_lint",
		ChangedFiles: nil,
		Rationale:    "Original demo guardrail change.",
		Reply:        "CI failed in Periphery deadcode scan on Swift app files outside the compound allowlist.",
	})
	var fixCalls int
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-ci-prep":
				return microvm.Result{ID: "ws-prep", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\n"}, nil
			case "fix-ci":
				fixCalls++
				rawOut, _ := json.Marshal(map[string]any{"response": string(diagJSON)})
				return microvm.Result{ID: "ws-fix", State: "completed", Stdout: string(rawOut) + "\n"}, nil
			case "compound-ci-inspect":
				// Unchanged HEAD SHA signals the agent did not edit files (outside allowlist).
				return microvm.Result{ID: "ws-inspect", State: "completed", Stdout: "HEAD_SHA=initialsha1\n"}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: testCompoundProjectRegistry(),
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
		NowFn:    func() time.Time { return now },
	}
	state := compoundFlowState{
		RunDate:        "2026-12-16",
		ActionRequired: true,
		Targets: []compoundTargetState{
			{
				Project:        "hatchery-test",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				CompoundBranch: defaultCompoundBranch,
				HeadSHA:        "initialsha1",
				WorkspaceJobID: "ws-open",
				ChangedFiles:   []string{"scripts/check-demo-contract.sh"},
				EvalPassed:     true,
				PRNumber:       48,
				PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/48",
				PRDraft:        true,
				PRState:        "open",
				Proposal:       compoundProposal{Summary: "Guard demo scripts"},
			},
		},
	}
	ctx := &flowtest.FakeDurableContext{ParentQueue: []any{state}}
	out, err := handleCompoundCIAndFix(ctx, compoundFlowInput{MaxCICycles: 2}, nil, rt)
	if err == nil || !strings.Contains(err.Error(), "CI failed on initials") {
		t.Fatalf("expected CI failure error, got %v", err)
	}
	if fixCalls != 1 {
		t.Fatalf("expected loop to stop immediately after 1 unfixable diagnosis, got %d fix calls", fixCalls)
	}
	if fp.MarkReadyCalls != 0 {
		t.Fatalf("PR must stay Draft when CI fails, got MarkReadyCalls=%d", fp.MarkReadyCalls)
	}
	if len(fp.RequestedReviewers) != 0 {
		t.Fatalf("must not request reviewers when CI fails, got %+v", fp.RequestedReviewers)
	}
	if len(fp.UpdatedPRTitles) == 0 || !strings.Contains(fp.UpdatedPRTitles[len(fp.UpdatedPRTitles)-1], "(CI Failed)") {
		t.Fatalf("expected (CI Failed) title suffix, got %+v", fp.UpdatedPRTitles)
	}
	if len(fp.PRComments) != 1 || !strings.Contains(fp.PRComments[0], "outside the compound allowlist") {
		t.Fatalf("expected diagnostic PR comment, got %+v", fp.PRComments)
	}
	if out.Targets[0].CIPassed {
		t.Fatalf("expected CIPassed=false, got %+v", out.Targets[0])
	}
}

func TestCompoundCIAndFixSkipsDocsOnlyForgeCI(t *testing.T) {
	now := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	fp := &flowtest.FakeForgeProvider{
		CiResponses: []forge.CIStatus{
			{State: forge.CIStatePending, Summary: "no checks reported"},
		},
	}
	rt := workflowrt.Runtime{
		Projects: testCompoundProjectRegistry(),
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
		NowFn:    func() time.Time { return now },
	}
	state := compoundFlowState{
		RunDate:        "2026-12-16",
		ActionRequired: true,
		Targets: []compoundTargetState{
			{
				Project:        "hatchery-test",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				CompoundBranch: defaultCompoundBranch,
				HeadSHA:        "docssha1",
				ChangedFiles:   []string{"AGENTS.md", ".agents/skills/polestr-ios-demo/SKILL.md"},
				EvalPassed:     true,
				PRNumber:       49,
				PRDraft:        true,
				Proposal:       compoundProposal{Summary: "Clarify skill instructions"},
			},
		},
	}
	ctx := &flowtest.FakeDurableContext{ParentQueue: []any{state}}
	out, err := handleCompoundCIAndFix(ctx, compoundFlowInput{}, nil, rt)
	if err != nil {
		t.Fatalf("handleCompoundCIAndFix: %v", err)
	}
	if !out.Targets[0].CIPassed || out.Targets[0].CISkippedReason != "docs-only" {
		t.Fatalf("expected docs-only CI skip, got %+v", out.Targets[0])
	}
	if fp.MarkReadyCalls != 1 || len(fp.RequestedReviewers) != 1 {
		t.Fatalf("expected PR marked ready & reviewers requested, got ready=%d reviewers=%+v", fp.MarkReadyCalls, fp.RequestedReviewers)
	}
}

func TestCompoundCIAndFixLocalCIMode(t *testing.T) {
	now := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	projects := testCompoundProjectRegistry()
	cfg := projects["hatchery-test"]
	cfg.CIMode = "local"
	cfg.VerifyCommand = "make check"
	projects["hatchery-test"] = cfg

	fp := &flowtest.FakeForgeProvider{}
	var verifyCalls int
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage == "compound-verify-ci" {
				verifyCalls++
				if call.Req.Command != "make check" {
					t.Fatalf("unexpected verify command %q", call.Req.Command)
				}
				return microvm.Result{ID: "ws-ci", State: "completed", Stdout: "ok"}, nil
			}
			return microvm.Result{}, errors.New("unexpected stage " + call.Stage)
		},
	}
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Projects: projects,
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
		NowFn:    func() time.Time { return now },
	}
	state := compoundFlowState{
		RunDate:        "2026-12-16",
		ActionRequired: true,
		Targets: []compoundTargetState{
			{
				Project:        "hatchery-test",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				CompoundBranch: defaultCompoundBranch,
				HeadSHA:        "localsha1",
				WorkspaceJobID: "ws-open",
				ChangedFiles:   []string{"Makefile"},
				EvalPassed:     true,
				PRNumber:       50,
				PRDraft:        true,
				Proposal:       compoundProposal{Summary: "Tighten Makefile check"},
			},
		},
	}
	ctx := &flowtest.FakeDurableContext{ParentQueue: []any{state}}
	out, err := handleCompoundCIAndFix(ctx, compoundFlowInput{}, nil, rt)
	if err != nil {
		t.Fatalf("handleCompoundCIAndFix: %v", err)
	}
	if verifyCalls != 1 || !out.Targets[0].CIPassed {
		t.Fatalf("expected 1 local verify pass, got verifyCalls=%d target=%+v", verifyCalls, out.Targets[0])
	}
}

func TestCompoundReviseApprovalBlockedWhenCIFailing(t *testing.T) {
	now := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	fp := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{
					Number:  48,
					Title:   "[Compound 2026-12-16] Guard demo scripts",
					Head:    defaultCompoundBranch,
					HeadSHA: "cdce91e89c9b",
					Base:    "main",
					State:   "open",
				},
				Reviews: []forge.PRReview{
					{ID: 12, Author: "sachin", State: forge.ReviewStateApproved, SubmittedAt: now},
				},
			},
		},
		CiResponses: []forge.CIStatus{
			{State: forge.CIStateFailure, Summary: "iOS quality failed"},
		},
	}
	rt := workflowrt.Runtime{
		NowFn:    func() time.Time { return now },
		Projects: testReviseProjectRegistry(),
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
	}
	state, err := runTestCompoundReviseDAG(&flowtest.FakeDurableContext{}, ReviseInput{
		Repo:        "sachin/polestr",
		PRNumber:    48,
		EventAction: "approved",
		Author:      "sachin",
	}, rt)
	if err == nil || !strings.Contains(err.Error(), "auto-merge blocked") {
		t.Fatalf("expected CI auto-merge block error, got err=%v state=%+v", err, state)
	}
	if len(fp.MergedPRs) != 0 {
		t.Fatalf("must not merge PR when CI is failing, got MergedPRs=%v", fp.MergedPRs)
	}
	if len(fp.PRComments) != 1 || !strings.Contains(fp.PRComments[0], "Auto-merge blocked") {
		t.Fatalf("expected merge block comment, got %+v", fp.PRComments)
	}
}

func TestCompoundReviseApprovalWaitsForPendingCIThenMerges(t *testing.T) {
	now := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	fp := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{
					Number:  48,
					Title:   "[Compound 2026-12-16] Guard demo scripts",
					Head:    defaultCompoundBranch,
					HeadSHA: "cdce91e89c9b",
					Base:    "main",
					State:   "open",
				},
				Reviews: []forge.PRReview{
					{ID: 12, Author: "sachin", State: forge.ReviewStateApproved, SubmittedAt: now},
				},
			},
		},
		CiResponses: []forge.CIStatus{
			{State: forge.CIStatePending, Jobs: []forge.CheckJob{{Name: "ci", Status: "running"}}},
			{State: forge.CIStateSuccess, Summary: "ci passed"},
		},
	}
	rt := workflowrt.Runtime{
		NowFn:    func() time.Time { return now },
		Projects: testReviseProjectRegistry(),
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
	}
	ctx := &flowtest.FakeDurableContext{
		ForgeWaitResults: []any{forge.CIWebhookEvent{Repo: "sachin/polestr", SHA: "cdce91e89c9b", State: "success"}},
	}
	state, err := runTestCompoundReviseDAG(ctx, ReviseInput{
		Repo:        "sachin/polestr",
		PRNumber:    48,
		EventAction: "approved",
		Author:      "sachin",
	}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundReviseDAG: %v", err)
	}
	if !state.Merged || len(fp.MergedPRs) != 1 || fp.MergedPRs[0] != 48 {
		t.Fatalf("expected merge after pending CI passed, state=%+v merged=%v", state, fp.MergedPRs)
	}
}

func TestCompoundReviseAttachesExistingCIFailureOnHumanCommentAndFixes(t *testing.T) {
	now := time.Date(2026, 12, 16, 8, 10, 0, 0, time.UTC)
	baseTar := makeTestTarGzB64(t, map[string]string{"scripts/check-demo-contract.sh": "old"})
	candTar := makeTestTarGzB64(t, map[string]string{"scripts/check-demo-contract.sh": "new"})

	fp := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{
					Number:  48,
					Title:   "[Compound 2026-12-16] Guard demo scripts",
					Head:    defaultCompoundBranch,
					HeadSHA: "redsha1",
					Base:    "main",
					State:   "open",
				},
				Comments: []forge.PRComment{
					{ID: 88, Author: "sachin", Body: "CI failed on this PR, please fix", CreatedAt: now},
				},
			},
		},
		CiResponses: []forge.CIStatus{
			// 1. Triage sees existing red CI on redsha1
			{State: forge.CIStateFailure, Summary: "check-demo-contract failed"},
			// 2. Post-push ci-and-fix sees green CI on greensha2
			{State: forge.CIStateSuccess, Summary: "all checks green"},
		},
		FailingLogs: "error: bash -n syntax error in scripts/check-demo-contract.sh",
	}

	propJSON, _ := json.Marshal(compoundProposal{
		Summary:      "Fix check-demo-contract syntax",
		TargetLayer:  "script_or_lint",
		ChangedFiles: []string{"scripts/check-demo-contract.sh"},
		Rationale:    "Fixes syntax error caught by CI.",
		Reply:        "Fixed the syntax error in scripts/check-demo-contract.sh.",
	})
	var sawInitialCILogs bool
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-revise-checkout":
				return microvm.Result{ID: "ws-co", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=redsha1\nCOMPOUND_DIFF_START\ndiff\nCOMPOUND_DIFF_END\n"}, nil
			case "revise-compound":
				if strings.Contains(flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command), "bash -n syntax error") {
					sawInitialCILogs = true
				}
				rawOut, _ := json.Marshal(map[string]any{"response": string(propJSON)})
				return microvm.Result{ID: "ws-rev", State: "completed", Stdout: string(rawOut) + "\n"}, nil
			case "compound-revise-inspect":
				stdout := strings.Join([]string{
					"CHANGED_FILES_START",
					"scripts/check-demo-contract.sh",
					"CHANGED_FILES_END",
					"AGENTS_MD_NET_DELTA=0",
					"BASELINE_TAR_B64=" + baseTar,
					"CANDIDATE_TAR_B64=" + candTar,
					"HEAD_SHA=greensha2",
				}, "\n")
				return microvm.Result{ID: "ws-ins", State: "completed", Stdout: stdout}, nil
			case "compound-push":
				return microvm.Result{ID: "ws-push", State: "completed", Stdout: "HEAD_SHA=greensha2\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	passed := true
	reward := 1.0
	tokens := 200
	rt := workflowrt.Runtime{
		NowFn:    func() time.Time { return now },
		Sandbox:  sb,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: testReviseProjectRegistry(),
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
		EvalGate: func(_ context.Context, _ workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			return workflowrt.HarborEvalGateResponse{
				Passed: true,
				Scorecard: workflowrt.HarborScorecard{
					Passed: true,
					Tasks: []workflowrt.HarborScorecardTaskRow{
						{TaskID: "tier-b", BaselinePassed: &passed, BaselineReward: &reward, BaselineTokens: &tokens, CandidatePassed: true, CandidateReward: &reward, CandidateTokens: &tokens},
					},
				},
			}, nil
		},
	}

	state, err := runTestCompoundReviseDAG(&flowtest.FakeDurableContext{}, ReviseInput{
		Repo:        "sachin/polestr",
		PRNumber:    48,
		EventAction: "comment",
		Author:      "sachin",
	}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundReviseDAG: %v", err)
	}
	if !sawInitialCILogs {
		t.Fatal("expected triage to attach existing failing CI logs to revise-compound prompt")
	}
	if !state.Target.CIPassed {
		t.Fatalf("expected CIPassed=true, got %+v", state.Target)
	}
	if len(fp.PRComments) != 1 || !strings.Contains(fp.PRComments[0], "CI is green. Ready for re-review.") {
		t.Fatalf("expected ready reply comment after CI pass, got %+v", fp.PRComments)
	}
}

func TestCompoundReviseCIStillFailsPostsHeldCommentAndFails(t *testing.T) {
	now := time.Date(2026, 12, 16, 8, 15, 0, 0, time.UTC)
	fp := &flowtest.FakeForgeProvider{
		CiResponses: []forge.CIStatus{
			{State: forge.CIStateFailure, Summary: "deadcode scan failed"},
		},
		FailingLogs: "Unused struct RoutineQuickFrameSummaryCard",
	}
	diagJSON, _ := json.Marshal(compoundProposal{
		Summary: "Guard demo scripts",
		Reply:   "Periphery failure is in Swift application code outside compound allowlist.",
	})
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-ci-prep":
				return microvm.Result{ID: "ws-prep", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\n"}, nil
			case "fix-ci":
				rawOut, _ := json.Marshal(map[string]any{"response": string(diagJSON)})
				return microvm.Result{ID: "ws-fix", State: "completed", Stdout: string(rawOut) + "\n"}, nil
			case "compound-ci-inspect":
				return microvm.Result{ID: "ws-ins", State: "completed", Stdout: "HEAD_SHA=revsha1\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	rt := workflowrt.Runtime{
		NowFn:    func() time.Time { return now },
		Sandbox:  sb,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: testReviseProjectRegistry(),
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
	}
	parentState := compoundReviseState{
		RunDate:  "2026-12-16",
		Repo:     "sachin/polestr",
		PRNumber: 48,
		Decision: compoundReviseActionRevise,
		Round:    1,
		Feedback: "Please fix check",
		Target: compoundTargetState{
			Project:        "polestr",
			Repo:           "sachin/polestr",
			BaseBranch:     "main",
			CompoundBranch: defaultCompoundBranch,
			HeadSHA:        "revsha1",
			WorkspaceJobID: "ws-push",
			ChangedFiles:   []string{"scripts/check-demo-contract.sh"},
			EvalPassed:     true,
			PRNumber:       48,
			Proposal:       compoundProposal{Summary: "Guard demo scripts"},
		},
	}
	ctx := &flowtest.FakeDurableContext{ParentQueue: []any{parentState}}
	_, err := handleCompoundReviseCIAndFix(ctx, ReviseInput{Repo: "sachin/polestr", PRNumber: 48}, nil, rt)
	if err == nil || !strings.Contains(err.Error(), "CI failed on revsha1") {
		t.Fatalf("expected CI failure error, got %v", err)
	}
	if len(fp.RequestedReviewers) != 0 {
		t.Fatalf("must not request reviewers when CI failed, got %+v", fp.RequestedReviewers)
	}
	if len(fp.PRComments) != 1 || !strings.HasPrefix(fp.PRComments[0], compoundReplyPrefixHeld+"1): CI failed") {
		t.Fatalf("expected Held CI failure comment, got %+v", fp.PRComments)
	}
}

func TestCompoundCIAndFixBlocksEvalRegressingCIFix(t *testing.T) {
	now := time.Date(2026, 12, 16, 8, 20, 0, 0, time.UTC)
	baseTar := makeTestTarGzB64(t, map[string]string{"scripts/check-demo.sh": "old"})
	candTar := makeTestTarGzB64(t, map[string]string{"scripts/check-demo.sh": "regressing"})
	fp := &flowtest.FakeForgeProvider{
		CiResponses: []forge.CIStatus{
			{State: forge.CIStateFailure, Summary: "shellcheck failed"},
		},
		FailingLogs: "SC2086 error",
	}
	fixJSON, _ := json.Marshal(compoundProposal{
		Summary:      "Attempt shellcheck fix",
		TargetLayer:  "script_or_lint",
		ChangedFiles: []string{"scripts/check-demo.sh"},
		Reply:        "Attempted fix.",
	})
	pushCalls := 0
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-ci-prep":
				return microvm.Result{ID: "ws-prep", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\n"}, nil
			case "fix-ci":
				rawOut, _ := json.Marshal(map[string]any{"response": string(fixJSON)})
				return microvm.Result{ID: "ws-fix", State: "completed", Stdout: string(rawOut) + "\n"}, nil
			case "compound-ci-inspect":
				stdout := strings.Join([]string{
					"CHANGED_FILES_START",
					"scripts/check-demo.sh",
					"CHANGED_FILES_END",
					"AGENTS_MD_NET_DELTA=0",
					"BASELINE_TAR_B64=" + baseTar,
					"CANDIDATE_TAR_B64=" + candTar,
					"HEAD_SHA=regressedsha2",
				}, "\n")
				return microvm.Result{ID: "ws-ins", State: "completed", Stdout: stdout}, nil
			case "compound-push":
				pushCalls++
				return microvm.Result{ID: "ws-push", State: "completed", Stdout: "HEAD_SHA=regressedsha2\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	bPass := true
	bRew := 1.0
	cRew := 0.0
	tok := 100
	rt := workflowrt.Runtime{
		NowFn:    func() time.Time { return now },
		Sandbox:  sb,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: testCompoundProjectRegistry(),
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
		EvalGate: func(_ context.Context, _ workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			return workflowrt.HarborEvalGateResponse{
				Passed: false,
				Scorecard: workflowrt.HarborScorecard{
					Passed:      false,
					Regressions: []map[string]any{{"task_id": "tier-a-demo"}},
					Tasks: []workflowrt.HarborScorecardTaskRow{
						{TaskID: "tier-a-demo", BaselinePassed: &bPass, BaselineReward: &bRew, BaselineTokens: &tok, CandidatePassed: false, CandidateReward: &cRew, CandidateTokens: &tok},
					},
				},
			}, nil
		},
	}
	state := compoundFlowState{
		RunDate:        "2026-12-16",
		ActionRequired: true,
		Targets: []compoundTargetState{
			{
				Project:        "hatchery-test",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				CompoundBranch: defaultCompoundBranch,
				HeadSHA:        "initsha1",
				WorkspaceJobID: "ws-open",
				ChangedFiles:   []string{"scripts/check-demo.sh"},
				EvalPassed:     true,
				PRNumber:       51,
				PRDraft:        true,
				Proposal:       compoundProposal{Summary: "Add check-demo.sh"},
			},
		},
	}
	ctx := &flowtest.FakeDurableContext{ParentQueue: []any{state}}
	out, err := handleCompoundCIAndFix(ctx, compoundFlowInput{}, nil, rt)
	if err == nil || !strings.Contains(err.Error(), "CI fix blocked by Harbor eval gate") {
		t.Fatalf("expected eval-blocked error, got err=%v state=%+v", err, out)
	}
	if pushCalls != 0 {
		t.Fatalf("must not push CI fix that failed Harbor eval gate, got pushCalls=%d", pushCalls)
	}
	if fp.MarkReadyCalls != 0 || len(fp.RequestedReviewers) != 0 {
		t.Fatalf("must not mark ready or request reviewers, got ready=%d reviewers=%+v", fp.MarkReadyCalls, fp.RequestedReviewers)
	}
}

func TestCompoundCIAndFixFailsCleanlyOnMaxWaitTimeout(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 8, 30, 0, 0, time.UTC)
	tick := 0
	fp := &flowtest.FakeForgeProvider{
		CiResponses: []forge.CIStatus{
			{State: forge.CIStatePending, Summary: "hung job", Jobs: []forge.CheckJob{{Name: "quality", Status: "running"}}},
			{State: forge.CIStatePending, Summary: "hung job", Jobs: []forge.CheckJob{{Name: "quality", Status: "running"}}},
		},
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("must not invoke sandbox stage %q when CI wait times out", call.Stage)
			return microvm.Result{}, nil
		},
	}
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: testCompoundProjectRegistry(),
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
		NowFn: func() time.Time {
			cur := baseTime.Add(time.Duration(tick) * 5 * time.Minute)
			tick++
			return cur
		},
	}
	state := compoundFlowState{
		RunDate:        "2026-12-16",
		ActionRequired: true,
		Targets: []compoundTargetState{
			{
				Project:        "hatchery-test",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				CompoundBranch: defaultCompoundBranch,
				HeadSHA:        "hungsha12345",
				WorkspaceJobID: "ws-open",
				ChangedFiles:   []string{"scripts/check-demo.sh"},
				EvalPassed:     true,
				PRNumber:       52,
				PRDraft:        true,
				Proposal:       compoundProposal{Summary: "Guard demo script"},
			},
		},
	}
	flow := New(rt, workflowrt.WithCIWaitPolicy(workflowrt.CIWaitPolicy{MaxWait: 10 * time.Minute}))
	ctx := &flowtest.FakeDurableContext{ParentQueue: []any{state}}
	_, err := flow.handleCompoundCIAndFix(ctx, compoundFlowInput{}, nil)
	if !errors.Is(err, workflowrt.ErrCIWaitTimeout) {
		t.Fatalf("expected ErrCIWaitTimeout, got %v", err)
	}
	if fp.MarkReadyCalls != 0 || len(fp.RequestedReviewers) != 0 {
		t.Fatalf("must not mark PR ready or request reviewers on CI timeout, got ready=%d reviewers=%+v", fp.MarkReadyCalls, fp.RequestedReviewers)
	}
}

func TestCompoundCIFixAgentDeltaValidationAndGenericUIDesignGating(t *testing.T) {
	cfg := linear.ProjectConfig{
		GitProvider: "forgejo",
		GitRemote:   "https://forgejo.local/sachin/web-app.git",
		VMGitRemote: "http://10.200.0.1:8098/sachin/web-app.git",
		Repo:        "sachin/web-app",
		BaseBranch:  "main",
		BotUsername: "hatchery-bot",
		GitAuthor:   linear.GitAuthorConfig{Name: "Hatchery Bot", Email: "bot@hatchery.local"},
		Compound:    linear.CompoundConfig{Enabled: true},
		UIDesign: linear.UIDesignConfig{
			Enabled:          true,
			Platform:         "web",
			DesignSystemPath: "docs/design-system.md",
		},
	}

	t.Run("accepts plain-markdown qa hat delta and passes UIDesignEnabled in fix-ci prompt", func(t *testing.T) {
		candTar := makeTestTarGzB64(t, map[string]string{
			".hatchery/agents/qa.md": "# QA\n- Verify console has zero errors.\n",
		})
		var seenPrompt string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "compound-ci-prep":
					return microvm.Result{ID: "ws-prep", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\n"}, nil
				case "fix-ci":
					seenPrompt = flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
					prop := compoundProposal{
						Summary:      "Fix qa hat delta",
						TargetLayer:  "repo_instructions",
						ChangedFiles: []string{".hatchery/agents/qa.md"},
						Reply:        "Cleaned up qa.md",
					}
					return microvm.Result{
						ID:     "ws-fix",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))}),
					}, nil
				case "compound-ci-inspect":
					stdout := strings.Join([]string{
						"CHANGED_FILES_START",
						".hatchery/agents/qa.md",
						"CHANGED_FILES_END",
						"AGENTS_MD_NET_DELTA=0",
						"BASELINE_TAR_B64=" + makeTestTarGzB64(t, map[string]string{}),
						"CANDIDATE_TAR_B64=" + candTar,
						"HEAD_SHA=newsha2",
					}, "\n")
					return microvm.Result{ID: "ws-ins", State: "completed", Stdout: stdout}, nil
				case "compound-push":
					return microvm.Result{ID: "ws-push", State: "completed", Stdout: "HEAD_SHA=newsha2\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		rt := workflowrt.Runtime{
			Sandbox:  sb,
			Prompts:  flowtest.MustTestPrompts(t),
			Projects: map[string]linear.ProjectConfig{"web-app": cfg},
		}
		target := compoundTargetState{
			Project:        "web-app",
			Repo:           "sachin/web-app",
			BaseBranch:     "main",
			CompoundBranch: defaultCompoundBranch,
			HeadSHA:        "oldsha1",
			WorkspaceJobID: "ws-init",
			PRNumber:       71,
		}
		pushed, stopReason, err := attemptCompoundCIFix(
			&flowtest.FakeDurableContext{},
			rt,
			cfg,
			compoundCIRunOptions{WorkflowName: compoundFlowWorkflowName, RunDate: "2026-12-16", Input: compoundFlowInput{}.withDefaults(), PRNumber: 71},
			&target,
			1,
			"lint failed",
			"details",
		)
		if err != nil || !pushed || stopReason != "" {
			t.Fatalf("attemptCompoundCIFix = (%v, %q, %v), want (true, '', nil)", pushed, stopReason, err)
		}
		if !strings.Contains(seenPrompt, "docs/design-system.md") {
			t.Fatalf("fix-ci prompt missing enabled non-iOS DesignSystemPath:\n%s", seenPrompt)
		}
	})

	t.Run("rejects Go template syntax in CI fix .hatchery/agents/qa.md", func(t *testing.T) {
		candTar := makeTestTarGzB64(t, map[string]string{
			".hatchery/agents/qa.md": "# QA\nBad {{ .BaseBranch }}\n",
		})
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "compound-ci-inspect":
					stdout := strings.Join([]string{
						"CHANGED_FILES_START",
						".hatchery/agents/qa.md",
						"CHANGED_FILES_END",
						"AGENTS_MD_NET_DELTA=0",
						"BASELINE_TAR_B64=" + makeTestTarGzB64(t, map[string]string{}),
						"CANDIDATE_TAR_B64=" + candTar,
						"HEAD_SHA=badsha2",
					}, "\n")
					return microvm.Result{ID: "ws-ins", State: "completed", Stdout: stdout}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		rt := workflowrt.Runtime{
			Sandbox:  sb,
			Projects: map[string]linear.ProjectConfig{"web-app": cfg},
		}
		target := compoundTargetState{
			Project:        "web-app",
			Repo:           "sachin/web-app",
			BaseBranch:     "main",
			CompoundBranch: defaultCompoundBranch,
			HeadSHA:        "oldsha1",
			WorkspaceJobID: "ws-init",
		}
		_, err := inspectAndValidateCompoundCIFix(&flowtest.FakeDurableContext{}, rt, compoundFlowInput{}.withDefaults(), cfg, &target, "oldsha1", 1)
		if err == nil || !strings.Contains(err.Error(), "Go template delimiters") {
			t.Fatalf("expected Go template delimiter rejection in inspectAndValidateCompoundCIFix, got: %v", err)
		}
	})
}
