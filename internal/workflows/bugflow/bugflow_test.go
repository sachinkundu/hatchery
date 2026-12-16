package bugflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func runTestBugFlowDAG(ctx *flowtest.FakeDurableContext, in workflowrt.DevFlowInput, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	state, err := handleBugIntake(ctx, in, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentState = state
	state, err = handleBugReproduce(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentState = state
	state, err = handleFixBug(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentState = state
	state, err = handleBugOpenPR(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentState = state
	state, err = handleBugCodeReview(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentState = state
	state, err = handleBugCIAndFix(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentState = state
	state, err = handleBugMergePR(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentState = state
	return HandleBugConclude(ctx, in, nil, rt)
}

func TestBugFlowDefaultsAndAutoMergeContract(t *testing.T) {
	// Default bug-flow input: branch uses hatchery/fix-<id> and auto_merge defaults to true.
	def := (workflowrt.DevFlowInput{}).WithBugDefaults()
	if def.IssueID != "HATCH-1" || def.Branch != "hatchery/fix-hatch-1" {
		t.Fatalf("unexpected default bug branch/id: %+v", def)
	}
	if !def.BugAutoMergeEnabled() {
		t.Fatal("expected nil AutoMerge to enable bug auto-merge by default")
	}
	if def.Models.BugReproducer != workflowrt.DefaultImplModel ||
		def.Models.BugFixer != workflowrt.DefaultImplModel ||
		def.Models.BugReviewer != workflowrt.DefaultCodeReviewModel {
		t.Fatalf("unexpected default bug models: %+v", def.Models)
	}

	// Bug models fall back to Implementer (workhorse) / CodeReviewer when unset;
	// BugReproducer intentionally avoids inheriting Planner (Carbon).
	inherited := (workflowrt.DevFlowInput{
		IssueID:   "SAC-401",
		Branch:    "  custom/bug-401  ",
		AutoMerge: new(false),
		Models: workflowrt.DevFlowModels{
			Planner:      "planner-custom",
			Implementer:  "impl-custom",
			CodeReviewer: "review-custom",
		},
	}).WithBugDefaults()
	if inherited.Branch != "custom/bug-401" {
		t.Fatalf("Branch = %q, want custom/bug-401", inherited.Branch)
	}
	if inherited.BugAutoMergeEnabled() {
		t.Fatal("expected AutoMerge=false to disable bug auto-merge")
	}
	if inherited.Models.BugReproducer != "impl-custom" ||
		inherited.Models.BugFixer != "impl-custom" ||
		inherited.Models.BugReviewer != "review-custom" {
		t.Fatalf("expected bug models to fall back to role models, got %+v", inherited.Models)
	}

	// Explicit bug model overrides take precedence over role models.
	explicit := (workflowrt.DevFlowInput{
		IssueID:   "SAC-402",
		AutoMerge: new(true),
		Models: workflowrt.DevFlowModels{
			Planner:       "planner-custom",
			Implementer:   "impl-custom",
			CodeReviewer:  "review-custom",
			BugReproducer: "repro-override",
			BugFixer:      "fixer-override",
			BugReviewer:   "bugrev-override",
		},
	}).WithBugDefaults()
	if !explicit.BugAutoMergeEnabled() {
		t.Fatal("expected AutoMerge=true to enable bug auto-merge")
	}
	if explicit.Models.BugReproducer != "repro-override" ||
		explicit.Models.BugFixer != "fixer-override" ||
		explicit.Models.BugReviewer != "bugrev-override" {
		t.Fatalf("expected explicit bug model overrides, got %+v", explicit.Models)
	}
}

func TestBugFlowRegistrationAndConcurrency(t *testing.T) {
	conc := bugFlowConcurrency()
	if conc.Expression != workflowrt.BugFlowRepoConcurrencyExpr {
		t.Fatalf("Expression = %q, want %q", conc.Expression, workflowrt.BugFlowRepoConcurrencyExpr)
	}
	if conc.MaxRuns == nil || *conc.MaxRuns != 1 {
		t.Fatalf("MaxRuns = %v, want 1", conc.MaxRuns)
	}
	if conc.LimitStrategy == nil || *conc.LimitStrategy != hatchet.GroupRoundRobin {
		t.Fatalf("LimitStrategy = %v, want %v", conc.LimitStrategy, hatchet.GroupRoundRobin)
	}

	client := flowtest.NewTestHatchetClient(t)
	if wf := Register(client, workflowrt.Runtime{}); wf == nil {
		t.Fatal("Register returned nil workflow")
	}
}

func TestBugFlowHappyPathEndToEnd(t *testing.T) {
	lin := &flowtest.FakeLinearClient{
		Issue: linear.Issue{
			ID:          "uuid-sac-323",
			Identifier:  "SAC-323",
			Title:       "Nil pointer dereference on empty batch",
			Description: "Calling ProcessBatch(nil) panics in worker.go:48",
			URL:         "https://linear.app/sachin/issue/SAC-323",
		},
	}
	fg := &flowtest.FakeForgeProvider{
		MarkReadyResp: forge.PullRequest{
			Number:  42,
			HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/42",
			HeadSHA: "fix2222",
			State:   "open",
		},
	}
	var concludePhase bool
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if concludePhase {
				t.Fatalf("conclude must be zero-VM pure-Go, got unexpected stage %q", call.Stage)
			}
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "intake":
				if !strings.Contains(call.Req.Command, "'--fetch-origin'") ||
					!strings.Contains(call.Req.Command, "'--branch' 'hatchery/fix-sac-323'") ||
					!strings.Contains(call.Req.Command, "'--start-point' 'origin/main'") {
					t.Fatalf("unexpected intake clone command:\n%s", call.Req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base1111\n"}, nil
			case "reproduce":
				if call.Req.Model != "repro-model" {
					t.Fatalf("reproduce model = %q, want repro-model", call.Req.Model)
				}
				verdict := bugReproVerdict{
					Status:         "reproduced",
					Summary:        "Reproduced panic on nil batch slice",
					RootCause:      "worker.go:48 dereferences batch.Items before nil guard",
					ReproTestPath:  "worker_test.go",
					ReproCommand:   "go test -run TestProcessBatchNil ./...",
					FailureExcerpt: "panic: runtime error: invalid memory address or nil pointer dereference",
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, verdict)}),
				}, nil
			case "fix-bug":
				if call.Req.Model != "fixer-model" {
					t.Fatalf("fix-bug model = %q, want fixer-model", call.Req.Model)
				}
				prompt := flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
				if !strings.Contains(prompt, "worker.go:48") || !strings.Contains(prompt, "worker_test.go") {
					t.Fatalf("fix-bug prompt missing repro metadata:\n%s", prompt)
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Added nil guard before batch.Items access"}),
				}, nil
			case "open-pr":
				if strings.Contains(call.Req.Command, "git reset --hard") || strings.Contains(call.Req.Command, "git clean -fd") {
					t.Fatalf("Trap 2 violation: open-pr must not wipe workspace changes:\n%s", call.Req.Command)
				}
				if !strings.Contains(call.Req.Command, "fix(SAC-323): Nil pointer dereference on empty batch") {
					t.Fatalf("unexpected open-pr commit command:\n%s", call.Req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=fix2222\n"}, nil
			case "code-review":
				if call.Req.Model != "reviewer-model" {
					t.Fatalf("code-review model = %q, want reviewer-model", call.Req.Model)
				}
				prompt := flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
				if !strings.Contains(prompt, "worker.go:48") || !strings.Contains(prompt, "worker_test.go") {
					t.Fatalf("code-review prompt missing bug context:\n%s", prompt)
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Root cause fixed with deterministic regression test"}`}),
				}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sb,
		Linear:  lin,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	// Trap 1 check: WaitForHuman is true (production trigger), while AutoMerge is nil (default true).
	in := workflowrt.DevFlowInput{
		IssueID:        "SAC-323",
		GitProvider:    "forgejo",
		GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
		VMGitRemote:    "http://10.200.0.1:8098/sachin/hatchery-test.git",
		Repo:           "sachin/hatchery-test",
		BaseBranch:     "main",
		GitAuthorName:  "Hatchery",
		GitAuthorEmail: "hatchery-bot@local",
		WaitForHuman:   true,
		Models: workflowrt.DevFlowModels{
			BugReproducer: "repro-model",
			BugFixer:      "fixer-model",
			BugReviewer:   "reviewer-model",
		},
	}

	ctx := &flowtest.FakeDurableContext{}
	state, err := handleBugIntake(ctx, in, rt)
	if err != nil {
		t.Fatalf("handleBugIntake: %v", err)
	}
	ctx.ParentState = state
	state, err = handleBugReproduce(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleBugReproduce: %v", err)
	}
	ctx.ParentState = state
	state, err = handleFixBug(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleFixBug: %v", err)
	}
	ctx.ParentState = state
	state, err = handleBugOpenPR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleBugOpenPR: %v", err)
	}
	ctx.ParentState = state
	state, err = handleBugCodeReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleBugCodeReview: %v", err)
	}
	ctx.ParentState = state
	state, err = handleBugCIAndFix(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleBugCIAndFix: %v", err)
	}
	ctx.ParentState = state
	state, err = handleBugMergePR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleBugMergePR: %v", err)
	}

	callsBeforeConclude := len(sb.Calls)
	concludePhase = true
	ctx.ParentState = state
	state, err = HandleBugConclude(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleBugConclude: %v", err)
	}
	if len(sb.Calls) != callsBeforeConclude {
		t.Fatalf("expected zero VM calls in conclude, got %d", len(sb.Calls)-callsBeforeConclude)
	}

	// Verify ResumeFrom chaining across all sandbox steps after intake.
	for i := 1; i < len(sb.Calls); i++ {
		if sb.Calls[i].Req.ResumeFrom == "" {
			t.Fatalf("call %d (%s) missing ResumeFrom", i, sb.Calls[i].Stage)
		}
	}

	// Verify Draft PR creation, automated review posting, MarkPRReady, and AutoMerge.
	if len(fg.CreatedPRs) != 1 || fg.CreatedPRs[0].Title != "[Bug] SAC-323: Nil pointer dereference on empty batch" || !fg.CreatedPRs[0].Draft {
		t.Fatalf("unexpected created PRs: %+v", fg.CreatedPRs)
	}
	for _, wantInBody := range []string{
		"https://linear.app/sachin/issue/SAC-323",
		"worker.go:48 dereferences batch.Items before nil guard",
		"`worker_test.go`",
		"`go test -run TestProcessBatchNil ./...`",
		"invalid memory address",
	} {
		if !strings.Contains(fg.CreatedPRs[0].Body, wantInBody) {
			t.Fatalf("draft PR body missing %q:\n%s", wantInBody, fg.CreatedPRs[0].Body)
		}
	}
	if len(fg.SubmittedReviews) != 1 || fg.MarkReadyCalls != 1 || !slices.Equal(fg.MergedPRs, []int{42}) {
		t.Fatalf("unexpected PR lifecycle: reviews=%d ready=%d merged=%v", len(fg.SubmittedReviews), fg.MarkReadyCalls, fg.MergedPRs)
	}

	if !state.AutoMerged || !state.PRApproved || state.ShortCircuited || state.FinalState != "Testing" {
		t.Fatalf("unexpected final state: %+v", state)
	}
	for _, wantReport := range []string{
		"Auto-merged to main",
		"worker.go:48 dereferences batch.Items before nil guard",
		"`worker_test.go` (`go test -run TestProcessBatchNil ./...`)",
		"#42 (https://forgejo.local/sachin/hatchery-test/pulls/42)",
		"`impl_cycles=1`, `ci_cycles=1`, `pr_feedback_cycles=0`",
		"Moved to **Testing** for verification on next `exploratory-flow` run.",
	} {
		if !strings.Contains(state.Report, wantReport) {
			t.Fatalf("completion report missing %q:\n%s", wantReport, state.Report)
		}
	}

	gotStates := make([]string, 0, len(lin.Moves))
	for _, m := range lin.Moves {
		gotStates = append(gotStates, m.State)
	}
	wantStates := []string{"In Progress", "CI & Fixing", "Concluding", "Testing"}
	if !slices.Equal(gotStates, wantStates) {
		t.Fatalf("linear moves = %v, want %v", gotStates, wantStates)
	}
}

func TestBugFlowMultiCycleCodeReviewAndCIFix(t *testing.T) {
	lin := &flowtest.FakeLinearClient{}
	fg := &flowtest.FakeForgeProvider{
		CiResponses: []forge.CIStatus{
			{State: forge.CIStateFailure, Summary: "golangci-lint failed"},
			{State: forge.CIStateSuccess, Summary: "all checks passed"},
		},
		FailingLogs: "worker.go:50: unused variable err2",
	}
	var fixBugPrompts []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "intake":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha000\n"}, nil
			case "reproduce":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: []byte(`{"status":"reproduced","summary":"Repro","root_cause":"off-by-one","repro_test_path":"worker_test.go","repro_command":"go test ./..."}`)}),
				}, nil
			case "fix-bug":
				fixBugPrompts = append(fixBugPrompts, flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command))
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("fix cycle %d", call.Cycle)}),
				}, nil
			case "open-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha111\n"}, nil
			case "code-review":
				if call.Cycle == 1 {
					v := workflowrt.ReviewVerdict{
						Verdict: "revise",
						Summary: "Edge case for negative index",
						Findings: []workflowrt.ReviewFinding{
							{Category: "bugfix", Severity: "high", Path: "worker.go", Line: 52, Title: "Negative index", Message: "Guard idx < 0"},
						},
					}
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, v)}),
					}, nil
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"LGTM"}`}),
				}, nil
			case "push-bug-fix":
				if !strings.Contains(call.Req.Command, "fix(SAC-324): address code review (cycle 2)") {
					t.Fatalf("unexpected push-bug-fix command:\n%s", call.Req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha222\n"}, nil
			case "fix-ci":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Removed unused variable"}),
				}, nil
			case "push-ci-fix":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha333\n"}, nil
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
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := workflowrt.DevFlowInput{
		IssueID:       "SAC-324",
		Title:         "Off-by-one slice bounds",
		GitProvider:   "forgejo",
		GitRemote:     "https://forgejo.local/sachin/hatchery-test.git",
		Repo:          "sachin/hatchery-test",
		MaxImplCycles: 3,
		MaxCICycles:   3,
		WaitForHuman:  true,
	}

	ctx := &flowtest.FakeDurableContext{}
	state, err := runTestBugFlowDAG(ctx, in, rt)
	if err != nil {
		t.Fatalf("runTestBugFlowDAG: %v", err)
	}
	if state.ImplCycles != 2 || state.CICycles != 2 || state.HeadSHA != "sha333" || !state.AutoMerged {
		t.Fatalf("unexpected multi-cycle state: %+v", state)
	}
	if len(fixBugPrompts) != 2 || !strings.Contains(fixBugPrompts[1], "worker.go:52") {
		t.Fatalf("expected second fix-bug prompt to include review finding worker.go:52")
	}
	if len(fg.SubmittedReviews) != 2 || len(fg.SubmittedReviews[0].Comments) != 1 {
		t.Fatalf("expected 2 PR reviews posted (first with inline comment), got %+v", fg.SubmittedReviews)
	}
	for _, wantTrace := range []string{"fix-bug:1", "code-review:1:revise", "fix-bug:2", "code-review:2:approve", "fix-ci:1", "pr:auto-merged", "linear:Testing"} {
		if !slices.Contains(state.Trace, wantTrace) {
			t.Fatalf("trace missing %q: %v", wantTrace, state.Trace)
		}
	}
}

func TestBugFlowMergePRHumanReviewFallbacks(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)

	cases := []struct {
		name          string
		autoMerge     *bool
		reviewVerdict string
		wantReason    string
	}{
		{
			name:          "unapproved after MaxImplCycles falls back to human PR Review",
			autoMerge:     nil,
			reviewVerdict: "revise",
			wantReason:    "automated code review verdict remained `revise`",
		},
		{
			name:          "explicit AutoMerge=false falls back to human PR Review even when approved",
			autoMerge:     new(false),
			reviewVerdict: "approve",
			wantReason:    "`auto_merge` is disabled",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lin := &flowtest.FakeLinearClient{}
			fg := &flowtest.FakeForgeProvider{
				ActivitySteps: []forge.PRActivity{
					{
						PR: forge.PullRequest{Number: 55, State: "open", HeadSHA: "sha-bug"},
						Reviews: []forge.PRReview{
							{ID: 1, Author: "sachin", State: forge.ReviewStateApproved, SubmittedAt: t0},
						},
					},
				},
			}
			rt := workflowrt.Runtime{
				Sandbox: &flowtest.FakeSandboxRunner{},
				Linear:  lin,
				Prompts: flowtest.MustTestPrompts(t),
				Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			}
			in := workflowrt.DevFlowInput{
				IssueID:      "SAC-325",
				Repo:         "sachin/hatchery-test",
				WaitForHuman: true,
				AutoMerge:    tc.autoMerge,
			}
			ctx := &flowtest.FakeDurableContext{
				ParentState: workflowrt.DevFlowState{
					IssueID:        "SAC-325",
					Title:          "Fallback PR review test",
					GitProvider:    "forgejo",
					GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
					Repo:           "sachin/hatchery-test",
					BaseBranch:     "main",
					Branch:         "hatchery/fix-sac-325",
					WorkspaceJobID: "job-ci-1",
					PRNumber:       55,
					PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/55",
					HeadSHA:        "sha-bug",
					ImplCycles:     2,
					ReviewVerdict:  tc.reviewVerdict,
					CIPassed:       true,
				},
			}

			state, err := handleBugMergePR(ctx, in, nil, rt)
			if err != nil {
				t.Fatalf("handleBugMergePR: %v", err)
			}
			if state.AutoMerged {
				t.Fatal("AutoMerged must be false when falling back to human PR Review")
			}
			if !state.PRApproved || fg.MarkReadyCalls != 1 || !slices.Equal(fg.MergedPRs, []int{55}) {
				t.Fatalf("expected PR marked ready and merged after human approval, got state=%+v ready=%d merged=%v", state, fg.MarkReadyCalls, fg.MergedPRs)
			}
			if len(lin.Moves) != 1 || lin.Moves[0].State != "PR Review" || !strings.Contains(lin.Moves[0].Comment.Body, tc.wantReason) {
				t.Fatalf("expected Linear PR Review move mentioning %q, got %+v", tc.wantReason, lin.Moves)
			}

			ctx.ParentState = state
			state, err = HandleBugConclude(ctx, in, nil, rt)
			if err != nil {
				t.Fatalf("handleBugConclude: %v", err)
			}
			if !strings.Contains(state.Report, "Human-merged to main") || state.FinalState != "Testing" {
				t.Fatalf("expected Human-merged report and Testing state, got:\n%s", state.Report)
			}
		})
	}
}

func TestBugFlowAlreadyFixedShortCircuit(t *testing.T) {
	lin := &flowtest.FakeLinearClient{}
	fg := &flowtest.FakeForgeProvider{
		MarkReadyResp: forge.PullRequest{
			Number:  42,
			HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/42",
			HeadSHA: "fix2222",
			State:   "open",
		},
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "intake":
				return microvm.Result{ID: "job-intake-1", State: "completed", Stdout: "HEAD_SHA=main999\n"}, nil
			case "reproduce":
				return microvm.Result{
					ID:     "job-repro-1",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"status":"already_fixed","summary":"Resolved on main by commit 999abc"}`}),
				}, nil
			default:
				t.Fatalf("short-circuited workflow must not execute stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sb,
		Linear:  lin,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := workflowrt.DevFlowInput{
		IssueID:      "SAC-326",
		Title:        "Duplicate timeout bug",
		GitProvider:  "forgejo",
		GitRemote:    "https://forgejo.local/sachin/hatchery-test.git",
		Repo:         "sachin/hatchery-test",
		BaseBranch:   "main",
		WaitForHuman: true,
	}

	ctx := &flowtest.FakeDurableContext{}
	state, err := runTestBugFlowDAG(ctx, in, rt)
	if err != nil {
		t.Fatalf("runTestBugFlowDAG(already_fixed): %v", err)
	}
	if len(sb.Calls) != 2 {
		t.Fatalf("expected exactly 2 sandbox calls (intake + reproduce), got %d", len(sb.Calls))
	}
	if len(fg.CreatedPRs) != 0 || len(fg.MergedPRs) != 0 || fg.MarkReadyCalls != 0 {
		t.Fatalf("expected zero forge PR activity, got created=%d merged=%d ready=%d", len(fg.CreatedPRs), len(fg.MergedPRs), fg.MarkReadyCalls)
	}
	if !state.ShortCircuited || state.BugReproStatus != "already_fixed" || state.FinalState != "Testing" {
		t.Fatalf("unexpected short-circuit state: %+v", state)
	}
	if state.RootCause != "Resolved on main by commit 999abc" {
		t.Fatalf("expected RootCause fallback to verdict.Summary, got %q", state.RootCause)
	}
	if !strings.Contains(state.Report, "Already fixed on main") {
		t.Fatalf("expected 'Already fixed on main' in report:\n%s", state.Report)
	}
	gotStates := make([]string, 0, len(lin.Moves))
	for _, m := range lin.Moves {
		gotStates = append(gotStates, m.State)
	}
	if !slices.Equal(gotStates, []string{"In Progress", "Concluding", "Testing"}) {
		t.Fatalf("linear moves = %v, want [In Progress Concluding Testing]", gotStates)
	}
}

func TestBugFlowCannotReproduceResumeAndAbort(t *testing.T) {
	t.Run("pauses on repro gate and retries with HumanGuidance on /resume repro", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		var reproPrompts []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				reproPrompts = append(reproPrompts, flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command))
				if call.Cycle == 1 {
					return microvm.Result{
						ID:     "job-repro-1",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"status":"cannot_reproduce","summary":"Need exact input header triggering 500"}`}),
					}, nil
				}
				return microvm.Result{
					ID:     "job-repro-2",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"status":"reproduced","summary":"Reproduced with X-Empty-Token","root_cause":"auth.go:19 missing trim","repro_test_path":"auth_test.go","repro_command":"go test -run TestEmptyToken ./..."}`}),
				}, nil
			},
		}

		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-327",
				Title:          "500 on empty auth header",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				Branch:         "hatchery/fix-sac-327",
				WorkspaceJobID: "job-intake-1",
			},
			WaitResults: []any{workflowrt.HumanGateResponse{IssueID: "SAC-327", Gate: "repro", Action: "resume", Feedback: "Send X-Token: '   ' (whitespace only)"}},
		}

		state, err := handleBugReproduce(ctx, workflowrt.DevFlowInput{IssueID: "SAC-327", WaitForHuman: true}, nil, rt)
		if err != nil {
			t.Fatalf("handleBugReproduce: %v", err)
		}
		if state.BugReproStatus != "reproduced" || state.WorkspaceJobID != "job-repro-2" {
			t.Fatalf("unexpected reproduce state: %+v", state)
		}
		if len(ctx.WaitExprs) != 1 || ctx.WaitExprs[0] != "input.issue_id == 'SAC-327' && input.gate == 'repro'" {
			t.Fatalf("unexpected waitExprs: %v", ctx.WaitExprs)
		}
		if len(reproPrompts) != 2 || !strings.Contains(reproPrompts[1], "Send X-Token: '   ' (whitespace only)") {
			t.Fatalf("expected second reproduce prompt to contain operator HumanGuidance:\n%s", reproPrompts[1])
		}
		if len(lin.Moves) != 2 || lin.Moves[0].State != "Needs Human" || lin.Moves[1].State != "In Progress" {
			t.Fatalf("expected Needs Human -> In Progress transitions, got %+v", lin.Moves)
		}
		if !strings.Contains(lin.Moves[0].Comment.Body, "/resume repro") || !strings.Contains(lin.Moves[0].Comment.Body, "/abort repro") {
			t.Fatalf("Needs Human comment missing /resume repro instructions:\n%s", lin.Moves[0].Comment.Body)
		}
	})

	t.Run("aborts and moves Linear to Canceled on /abort repro", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{
					ID:     "job-repro-1",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"status":"cannot_reproduce","summary":"Matches spec"}`}),
				}, nil
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-328",
				Title:          "Not a bug",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				Branch:         "hatchery/fix-sac-328",
				WorkspaceJobID: "job-intake-1",
			},
			WaitResults: []any{workflowrt.HumanGateResponse{IssueID: "SAC-328", Gate: "repro", Action: "abort", Feedback: "Expected per spec"}},
		}

		_, err := handleBugReproduce(ctx, workflowrt.DevFlowInput{IssueID: "SAC-328", WaitForHuman: true}, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "aborted at reproduce gate") {
			t.Fatalf("got err=%v, want aborted at reproduce gate", err)
		}
		if !slices.ContainsFunc(lin.Moves, func(m flowtest.RecordedLinearMove) bool { return m.State == "Canceled" }) {
			t.Fatalf("expected Linear move to Canceled, got %+v", lin.Moves)
		}
	})

	t.Run("non-interactive WaitForHuman=false caps cannot_reproduce retries", func(t *testing.T) {
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{
					ID:     fmt.Sprintf("job-repro-%d", call.Cycle),
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"status":"cannot_reproduce","summary":"Still no repro"}`}),
				}, nil
			},
		}
		rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{IssueID: "SAC-329", Repo: "sachin/hatchery-test", WorkspaceJobID: "job-intake-1"},
		}
		_, err := handleBugReproduce(ctx, workflowrt.DevFlowInput{IssueID: "SAC-329", WaitForHuman: false, MaxPlanCycles: 1}, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "could not reproduce SAC-329") {
			t.Fatalf("got err=%v, want bounded non-interactive error", err)
		}
	})
}

func TestBugFlowMacOSRunnerAndLocalCI(t *testing.T) {
	lin := &flowtest.FakeLinearClient{}
	linuxSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("Firecracker rt.Sandbox must not be touched when code_runner=macos, got stage %q", call.Stage)
			return microvm.Result{}, nil
		},
	}

	var macStages []string
	macSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			macStages = append(macStages, call.Stage)
			id := fmt.Sprintf("mac-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "intake":
				if !strings.Contains(call.Req.Command, "https://forgejo.local/sachin/ios-app.git") ||
					!strings.Contains(call.Req.Command, "xcodegen") {
					t.Fatalf("unexpected macos intake command:\n%s", call.Req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=ios000\n"}, nil
			case "reproduce":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"status":"reproduced","summary":"Crash in ViewModel","root_cause":"ViewModel.swift:22 force unwrap","repro_test_path":"Tests/ViewModelTests.swift","repro_command":"swift test --filter testEmptyState"}`}),
				}, nil
			case "fix-bug":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Replaced force unwrap with guard let"}),
				}, nil
			case "open-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=ios111\n"}, nil
			case "code-review":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Swift fix clean"}`}),
				}, nil
			case "verify-ci":
				return microvm.Result{ID: id, State: "completed", Stdout: "Executed 12 tests, with 0 failures"}, nil
			default:
				t.Fatalf("unexpected mac stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	// Also exercise no-forge local-CI path (rt.Forge == nil) -> "Completed (no forge PR)".
	rt := workflowrt.Runtime{
		Sandbox:      linuxSB,
		MacOSSandbox: macSB,
		Linear:       lin,
		Prompts:      flowtest.MustTestPrompts(t),
	}
	in := workflowrt.DevFlowInput{
		IssueID:       "IOS-42",
		Title:         "Fix empty state crash",
		GitRemote:     "https://forgejo.local/sachin/ios-app.git",
		VMGitRemote:   "http://10.200.0.1:8098/sachin/ios-app.git",
		Repo:          "sachin/ios-app",
		BaseBranch:    "main",
		CodeRunner:    "macos",
		CIMode:        "local",
		SetupCommand:  "xcodegen",
		VerifyCommand: "swift test",
		WaitForHuman:  true,
	}

	ctx := &flowtest.FakeDurableContext{}
	state, err := runTestBugFlowDAG(ctx, in, rt)
	if err != nil {
		t.Fatalf("runTestBugFlowDAG(macos+local): %v", err)
	}
	if len(linuxSB.Calls) != 0 {
		t.Fatalf("expected 0 Firecracker calls, got %d", len(linuxSB.Calls))
	}
	wantMac := []string{"intake", "reproduce", "fix-bug", "open-pr", "code-review", "verify-ci"}
	if !slices.Equal(macStages, wantMac) {
		t.Fatalf("macStages = %v, want %v", macStages, wantMac)
	}
	if state.WorkspaceJobID != "" || state.CodeWorkspaceJobID == "" {
		t.Fatalf("expected CodeWorkspaceJobID populated and WorkspaceJobID empty, got %+v", state)
	}
	for i := 1; i < len(macSB.Calls); i++ {
		if macSB.Calls[i].Req.ResumeFrom == "" {
			t.Fatalf("mac call %d (%s) missing ResumeFrom", i, macSB.Calls[i].Stage)
		}
	}
	if !state.CIPassed || state.FinalState != "Testing" || !strings.Contains(state.Report, "Completed (no forge PR)") {
		t.Fatalf("unexpected macos+local final state:\n%s", state.Report)
	}
}

func TestBugFlowHelpersAndErrorBranches(t *testing.T) {
	t.Run("command builders quote and sanitize inputs cleanly", func(t *testing.T) {
		cloneCmd := buildBugCloneCommand("https://forgejo.local/o'hare/repo.git", "main", "hatchery/fix-1", "O'Hare", "bot@local", "make deps")
		for _, want := range []string{
			`"${HATCHERY_GIT_BIN:?HATCHERY_GIT_BIN must be set}" git 'clone'`,
			`'--url' 'https://forgejo.local/o'\''hare/repo.git'`,
			`'--base' 'main'`,
			`'--branch' 'hatchery/fix-1'`,
			`'--fetch-origin'`,
			`'--start-point' 'origin/main'`,
			`'--author-name' 'O'\''Hare'`,
			`'--author-email' 'bot@local'`,
			"make deps",
		} {
			if !strings.Contains(cloneCmd, want) {
				t.Fatalf("buildBugCloneCommand missing %q:\n%s", want, cloneCmd)
			}
		}

		openCmd := buildBugOpenPRPushCommand("hatchery/fix-1", "main", "SAC-1", "Line one\n  line two\twith tabs")
		if !strings.Contains(openCmd, "'fix(SAC-1): Line one line two with tabs'") ||
			!strings.Contains(openCmd, "'--force-with-lease'") ||
			!strings.Contains(openCmd, "'--set-upstream'") ||
			!strings.Contains(openCmd, "'--require-ahead-of' 'origin/main'") {
			t.Fatalf("unexpected buildBugOpenPRPushCommand:\n%s", openCmd)
		}
		emptyTitleCmd := buildBugOpenPRPushCommand("hatchery/fix-1", "main", "SAC-1", "   ")
		if !strings.Contains(emptyTitleCmd, "'fix(SAC-1): resolve bug'") {
			t.Fatalf("expected fallback commit message for empty title:\n%s", emptyTitleCmd)
		}
	})

	t.Run("parseBugReproVerdict handles fences, prose lines, and invalid inputs", func(t *testing.T) {
		fenced := "```json\n{\"status\":\"REPRODUCED\",\"summary\":\"\", \"root_cause\":\"nil map write\"}\n```"
		v, err := parseBugReproVerdict(fenced)
		if err != nil || v.Status != "reproduced" || v.Summary != "nil map write" {
			t.Fatalf("parseBugReproVerdict fenced = (%+v, %v)", v, err)
		}

		prose := "Investigating test suite...\n{\"status\":\"already_fixed\",\"summary\":\"Passes on HEAD\"}\n"
		v, err = parseBugReproVerdict(prose)
		if err != nil || v.Status != "already_fixed" {
			t.Fatalf("parseBugReproVerdict prose = (%+v, %v)", v, err)
		}

		repaired := "```json\n{\"status\":\"reproduced\",\"summary\":\"Failed on \\(code)\",\"root_cause\":\"bad cap\",)\n```"
		v, err = parseBugReproVerdict(repaired)
		if err != nil || v.Status != "reproduced" || v.RootCause != "bad cap" {
			t.Fatalf("parseBugReproVerdict repaired = (%+v, %v)", v, err)
		}

		if _, err := parseBugReproVerdict("   "); err == nil {
			t.Fatal("expected error on empty response")
		}
		if _, err := parseBugReproVerdict(`{"status":"maybe_bug","summary":"unsure"}`); err == nil || !strings.Contains(err.Error(), "invalid bug reproducer status") {
			t.Fatalf("expected invalid status error, got %v", err)
		}
		if _, err := parseBugReproVerdict(`{not valid json`); err == nil {
			t.Fatal("expected JSON parse error")
		}
	})

	t.Run("formatBugFlowCompletionReport variants", func(t *testing.T) {
		r1 := formatBugFlowCompletionReport(workflowrt.DevFlowState{
			IssueID:       "SAC-1",
			Repo:          "sachin/repo",
			ReproTestPath: "a_test.go",
			PRNumber:      9,
		})
		if !strings.Contains(r1, "- **Issue:** `SAC-1`\n") ||
			!strings.Contains(r1, "- **Regression Test:** `a_test.go`\n") ||
			!strings.Contains(r1, "- **Code PR:** #9\n") {
			t.Fatalf("unexpected report variant 1:\n%s", r1)
		}

		r2 := formatBugFlowCompletionReport(workflowrt.DevFlowState{
			IssueID:      "SAC-2",
			Repo:         "sachin/repo",
			ReproCommand: "pytest -k test_bug",
			PRURL:        "https://github.com/sachin/repo/pull/10",
			HeadSHA:      "deadbeef",
		})
		if !strings.Contains(r2, "- **Regression Test:** `pytest -k test_bug`\n") ||
			!strings.Contains(r2, "- **Code PR:** https://github.com/sachin/repo/pull/10 (HEAD `deadbeef`)\n") {
			t.Fatalf("unexpected report variant 2:\n%s", r2)
		}

		prComment := formatBugPRReviewComment(workflowrt.DevFlowInput{AutoMerge: new(false)}, workflowrt.DevFlowState{
			PRNumber:      10,
			PRURL:         "https://github.com/sachin/repo/pull/10",
			ReviewVerdict: "revise",
			ImplCycles:    3,
			CIPassed:      false,
		})
		if !strings.Contains(prComment, "CI did not report green") || !strings.Contains(prComment, "`auto_merge` is disabled") {
			t.Fatalf("unexpected PR review fallback comment:\n%s", prComment)
		}
	})

	t.Run("node error propagation", func(t *testing.T) {
		ctx := &flowtest.FakeDurableContext{}
		if _, err := handleBugIntake(ctx, workflowrt.DevFlowInput{}, workflowrt.Runtime{}); err == nil {
			t.Fatal("expected intake error when sandbox is nil")
		}
		if _, err := handleBugIntake(ctx, workflowrt.DevFlowInput{}, workflowrt.Runtime{Sandbox: &flowtest.FakeSandboxRunner{}}); err == nil {
			t.Fatal("expected intake error when clone URL is missing")
		}
		if _, err := handleBugIntake(ctx, workflowrt.DevFlowInput{CodeRunner: "macos", VMGitRemote: "http://10.0.0.1/r.git"}, workflowrt.Runtime{MacOSSandbox: &flowtest.FakeSandboxRunner{}}); err == nil {
			t.Fatal("expected intake error when git_remote is missing for macos code_runner")
		}
		if _, err := handleBugIntake(ctx, workflowrt.DevFlowInput{GitRemote: "https://forgejo.local/r.git"}, workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{},
			Linear:  &flowtest.FakeLinearClient{GetErr: errors.New("linear down")},
		}); err == nil {
			t.Fatal("expected intake error when Linear GetIssue fails")
		}

		parentErrCtx := &flowtest.FakeDurableContext{ParentErr: errors.New("parent boom")}
		for _, fn := range []func() error{
			func() error {
				_, err := handleBugReproduce(parentErrCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{})
				return err
			},
			func() error {
				_, err := handleFixBug(parentErrCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{})
				return err
			},
			func() error {
				_, err := handleBugOpenPR(parentErrCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{})
				return err
			},
			func() error {
				_, err := handleBugCodeReview(parentErrCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{})
				return err
			},
			func() error {
				_, err := handleBugCIAndFix(parentErrCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{})
				return err
			},
			func() error {
				_, err := handleBugMergePR(parentErrCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{})
				return err
			},
			func() error {
				_, err := HandleBugConclude(parentErrCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{})
				return err
			},
		} {
			if err := fn(); err == nil {
				t.Fatal("expected parent output error propagation")
			}
		}

		// merge-pr human fallback without forge PR returns clear error.
		noForgeFallbackCtx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{IssueID: "SAC-9", Repo: "sachin/r", ReviewVerdict: "revise", CIPassed: true},
		}
		if _, err := handleBugMergePR(noForgeFallbackCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{Sandbox: &flowtest.FakeSandboxRunner{}}); err == nil || !strings.Contains(err.Error(), "forge PR is required") {
			t.Fatalf("expected forge PR required error, got %v", err)
		}

		// merge-pr MarkPRReady and MergePR error propagation.
		mergeCtx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{IssueID: "SAC-9", Repo: "sachin/r", PRNumber: 7, ReviewVerdict: "approve", CIPassed: true},
		}
		if _, err := handleBugMergePR(mergeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{},
			Forge: func(_, _ string) (forge.Provider, error) {
				return &flowtest.FakeForgeProvider{MarkReadyErr: errors.New("ready boom")}, nil
			},
		}); err == nil || !strings.Contains(err.Error(), "ready boom") {
			t.Fatalf("expected MarkPRReady error, got %v", err)
		}
		if _, err := handleBugMergePR(mergeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{},
			Forge: func(_, _ string) (forge.Provider, error) {
				return &flowtest.FakeForgeProvider{MergeErr: errors.New("merge boom")}, nil
			},
		}); err == nil || !strings.Contains(err.Error(), "merge boom") {
			t.Fatalf("expected MergePR error, got %v", err)
		}

		// conclude Linear error propagation.
		concludeCtx := &flowtest.FakeDurableContext{ParentState: workflowrt.DevFlowState{IssueID: "SAC-9", Repo: "sachin/r"}}
		if _, err := HandleBugConclude(concludeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{
			Linear: &flowtest.FakeLinearClient{MoveErr: errors.New("linear concluding boom")},
		}); err == nil {
			t.Fatal("expected conclude Linear error")
		}
		concludeTestingErrCtx := &flowtest.FakeDurableContext{ParentState: workflowrt.DevFlowState{IssueID: "SAC-9", Repo: "sachin/r", Trace: []string{"Linear:Concluding"}}}
		if _, err := HandleBugConclude(concludeTestingErrCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{
			Linear: &flowtest.FakeLinearClient{MoveErr: errors.New("linear testing boom")},
		}); err == nil {
			t.Fatal("expected conclude Testing Linear error")
		}

		// Additional error branches across open-pr, code-review, fix-bug, ci-and-fix, and abort comment.
		if got := formatBugReproAbortComment(""); got != "Bug reproduction aborted by operator." {
			t.Fatalf("unexpected empty abort comment: %q", got)
		}
		forgeInitErr := func(_, _ string) (forge.Provider, error) { return nil, errors.New("forge init boom") }
		activeCtx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{IssueID: "SAC-9", Repo: "sachin/r", Branch: "hatchery/fix-sac-9", BaseBranch: "main"},
		}
		if _, err := handleFixBug(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{}); err == nil {
			t.Fatal("expected fix-bug error when sandbox is nil")
		}
		if _, err := handleFixBug(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{Sandbox: &flowtest.FakeSandboxRunner{}}); err == nil {
			t.Fatal("expected fix-bug error when prompts is nil")
		}
		if _, err := handleBugOpenPR(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{Sandbox: &flowtest.FakeSandboxRunner{}, Forge: forgeInitErr}); err == nil {
			t.Fatal("expected open-pr forge init error")
		}
		if _, err := handleBugOpenPR(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{}, errors.New("push boom")
			}},
		}); err == nil {
			t.Fatal("expected open-pr push error")
		}
		if _, err := handleBugOpenPR(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{},
			Forge: func(_, _ string) (forge.Provider, error) {
				return &flowtest.FakeForgeProvider{CreateErr: errors.New("create pr boom")}, nil
			},
		}); err == nil {
			t.Fatal("expected open-pr create PR error")
		}
		if _, err := handleBugCodeReview(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{}); err == nil {
			t.Fatal("expected code-review error when sandbox is nil")
		}
		if _, err := handleBugCodeReview(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{Sandbox: &flowtest.FakeSandboxRunner{}, Forge: forgeInitErr}); err == nil {
			t.Fatal("expected code-review forge init error")
		}
		if _, err := handleBugCodeReview(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{Sandbox: &flowtest.FakeSandboxRunner{}}); err == nil {
			t.Fatal("expected code-review error when prompts is nil")
		}
		badVerdictSB := &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{ID: "job-1", State: "completed", Stdout: `{"status":"SUCCESS","response":"not-json"}`}, nil
			},
		}
		if _, err := handleBugCodeReview(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{
			Sandbox: badVerdictSB,
			Prompts: flowtest.MustTestPrompts(t),
		}); err == nil {
			t.Fatal("expected code-review verdict parse error")
		}
		revisePushFailSB := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "code-review":
					return microvm.Result{ID: "job-cr", State: "completed", Stdout: `{"status":"SUCCESS","response":"{\"verdict\":\"revise\",\"summary\":\"fix it\"}"}`}, nil
				case "fix-bug":
					return microvm.Result{ID: "job-fb", State: "completed", Stdout: `{"status":"SUCCESS","response":"fixed"}`}, nil
				default:
					return microvm.Result{}, errors.New("push-bug-fix boom")
				}
			},
		}
		if _, err := handleBugCodeReview(activeCtx, workflowrt.DevFlowInput{MaxImplCycles: 2}, nil, workflowrt.Runtime{
			Sandbox: revisePushFailSB,
			Prompts: flowtest.MustTestPrompts(t),
		}); err == nil || !strings.Contains(err.Error(), "push-bug-fix boom") {
			t.Fatalf("expected push-bug-fix error, got %v", err)
		}
		if _, err := handleBugCIAndFix(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{}); err == nil {
			t.Fatal("expected ci-and-fix error when sandbox is nil")
		}
		if _, err := handleBugCIAndFix(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{Sandbox: &flowtest.FakeSandboxRunner{}}); err == nil {
			t.Fatal("expected ci-and-fix error when forge is nil and ci_mode is not local")
		}
		if _, err := handleBugCIAndFix(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{Sandbox: &flowtest.FakeSandboxRunner{}, Forge: forgeInitErr}); err == nil {
			t.Fatal("expected ci-and-fix forge init error")
		}
		if _, err := handleBugCIAndFix(activeCtx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{},
			Forge:   func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
			Linear:  &flowtest.FakeLinearClient{MoveErr: errors.New("linear ci move boom")},
		}); err == nil {
			t.Fatal("expected ci-and-fix Linear move error")
		}
	})
}

func TestBugFlow_ProjectRootfsImagePropagation(t *testing.T) {
	const (
		imgV1 = "sachin-hatchery-aaaa1111bbbb2222.ext4"
		imgV2 = "sachin-hatchery-cccc3333dddd4444.ext4"
	)

	fg := &flowtest.FakeForgeProvider{}
	lin := &flowtest.FakeLinearClient{Issue: linear.Issue{Identifier: "SAC-550", Title: "Fix parser crash"}}
	sb := &flowtest.FakeSandboxRunner{
		EnsureFn: func(workspaceJobID, repo, dockerfile string) (string, error) {
			if repo != "sachin/hatchery" || dockerfile != "deploy/ci.Dockerfile" {
				t.Errorf("unexpected EnsureImage args: (%q, %q, %q)", workspaceJobID, repo, dockerfile)
			}
			if strings.HasPrefix(workspaceJobID, "bug-fix-bug") {
				return imgV2, nil
			}
			return imgV1, nil
		},
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("bug-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "intake":
				if strings.Contains(call.Req.Command, "go mod download") {
					t.Errorf("intake clone must defer setup_command when dockerfile is set, got:\n%s", call.Req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base01\n"}, nil
			case "intake-setup":
				if call.Req.Image != imgV1 || !strings.Contains(call.Req.Command, "go mod download") || call.Req.ResumeFrom != "bug-intake-1" {
					t.Errorf("unexpected intake-setup request: %+v", call.Req)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base01\n"}, nil
			case "reproduce":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
					Status:           "SUCCESS",
					StructuredOutput: []byte(`{"status":"reproduced","summary":"repro","root_cause":"nil deref","repro_test_path":"x_test.go","repro_command":"go test ./...","failure_excerpt":"panic"}`),
				})}, nil
			case "fix-bug":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "fixed nil deref"})}, nil
			case "open-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=fix01\n"}, nil
			case "code-review":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
					Status:           "SUCCESS",
					StructuredOutput: []byte(`{"verdict":"approve","summary":"lgtm"}`),
				})}, nil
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
	in := workflowrt.DevFlowInput{
		IssueID:      "SAC-550",
		Title:        "Fix parser crash",
		GitProvider:  "forgejo",
		GitRemote:    "https://forgejo.local/sachin/hatchery.git",
		VMGitRemote:  "http://10.200.0.1:8098/sachin/hatchery.git",
		Repo:         "sachin/hatchery",
		BaseBranch:   "main",
		SetupCommand: "go mod download",
		WaitForHuman: false,
	}

	state, err := runTestBugFlowDAG(&flowtest.FakeDurableContext{}, in, rt)
	if err != nil {
		t.Fatalf("runTestBugFlowDAG: %v", err)
	}
	if state.Dockerfile != "deploy/ci.Dockerfile" || state.RootfsImage != imgV2 || !state.AutoMerged {
		t.Fatalf("unexpected bug-flow state: df=%q img=%q autoMerged=%v", state.Dockerfile, state.RootfsImage, state.AutoMerged)
	}
	if len(sb.EnsureCalls) != 2 {
		t.Fatalf("expected 2 EnsureImage calls (intake + post fix-bug), got %+v", sb.EnsureCalls)
	}
	for _, call := range sb.Calls {
		switch call.Stage {
		case "intake":
			if call.Req.Image != "" {
				t.Errorf("intake clone Image=%q, want empty", call.Req.Image)
			}
		case "intake-setup", "reproduce", "fix-bug":
			if call.Req.Image != imgV1 {
				t.Errorf("stage %s Image=%q, want %s", call.Stage, call.Req.Image, imgV1)
			}
		case "open-pr", "code-review":
			if call.Req.Image != imgV2 {
				t.Errorf("stage %s Image=%q, want %s", call.Stage, call.Req.Image, imgV2)
			}
		}
	}

	// macOS bug-flow skips EnsureImage.
	macSB := &flowtest.FakeSandboxRunner{
		EnsureFn: func(_, _, _ string) (string, error) {
			t.Fatal("EnsureImage must not be called for macOS bug-flow")
			return "", nil
		},
	}
	macRT := workflowrt.Runtime{MacOSSandbox: macSB}
	macIn := workflowrt.DevFlowInput{
		IssueID:    "IOS-550",
		GitRemote:  "https://forgejo.local/sachin/ios.git",
		Repo:       "sachin/ios",
		CodeRunner: "macos",
		Dockerfile: "deploy/ci.Dockerfile",
	}
	macState, err := handleBugIntake(&flowtest.FakeDurableContext{}, macIn, macRT)
	if err != nil {
		t.Fatalf("macOS handleBugIntake: %v", err)
	}
	if macState.RootfsImage != "" || len(macSB.EnsureCalls) != 0 {
		t.Fatalf("unexpected macOS bug-flow rootfs state: %q calls=%d", macState.RootfsImage, len(macSB.EnsureCalls))
	}

	// Verify workflowrt.ResolveCloneSetupCommand across all modes.
	if got := workflowrt.ResolveCloneSetupCommand("xcodegen", "deploy/ci.Dockerfile", true); got != "xcodegen" {
		t.Fatalf("macOS workflowrt.ResolveCloneSetupCommand = %q, want xcodegen", got)
	}
	if got := workflowrt.ResolveCloneSetupCommand("go mod download", "deploy/ci.Dockerfile", false); got != "" {
		t.Fatalf("explicit dockerfile workflowrt.ResolveCloneSetupCommand = %q, want empty", got)
	}
	if got := workflowrt.ResolveCloneSetupCommand("go mod download", "", false); !strings.Contains(got, "[ ! -f .hatchery/Dockerfile ]") || !strings.Contains(got, "go mod download") {
		t.Fatalf("convention dockerfile workflowrt.ResolveCloneSetupCommand = %q, want guarded setup", got)
	}
}

func TestBugFlowConclude_StagingCDGate(t *testing.T) {
	const sha = "5555555555555555555555555555555555555555"
	const deployedVersion = sha + " 2026-12-10T12:30:00Z"

	t.Run("deploys to staging before moving Linear to Testing", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		cd := &flowtest.FakeStagingCDDeployer{
			Version: deployedVersion,
			OnCall: func(_ string) {
				if slices.ContainsFunc(lin.Moves, func(m flowtest.RecordedLinearMove) bool { return m.State == "Testing" }) {
					t.Error("Linear moved to Testing before Staging CD completed")
				}
			},
		}
		rt := workflowrt.Runtime{
			Linear:    lin,
			StagingCD: cd,
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:    "SAC-551",
				Title:      "Fix daemon crash",
				Repo:       "sachin/hatchery",
				HeadSHA:    sha,
				AutoMerged: true,
				StagingCD:  true,
			},
		}
		state, err := HandleBugConclude(ctx, workflowrt.DevFlowInput{}, nil, rt)
		if err != nil {
			t.Fatalf("handleBugConclude: %v", err)
		}
		if len(cd.Calls) != 1 || cd.Calls[0] != sha {
			t.Fatalf("cd calls = %v, want [%s]", cd.Calls, sha)
		}
		if state.StagingVersion != deployedVersion || state.FinalState != "Testing" {
			t.Fatalf("unexpected bug conclude state: StagingVersion=%q FinalState=%q", state.StagingVersion, state.FinalState)
		}
		wantLine := "- **Staging Deployment:** `" + deployedVersion + "` live on `hatchery-staging.service`"
		if !strings.Contains(state.Report, wantLine) {
			t.Fatalf("bug report missing staging deployment line:\n%s", state.Report)
		}
		if !slices.Equal(state.Trace, []string{"linear:Concluding", "cd:staging:" + deployedVersion, "conclude", "linear:Testing"}) {
			t.Fatalf("unexpected trace: %v", state.Trace)
		}
	})

	t.Run("short-circuited already_fixed skips staging deploy", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		cd := &flowtest.FakeStagingCDDeployer{Version: deployedVersion}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-552",
				Repo:           "sachin/hatchery",
				HeadSHA:        sha,
				ShortCircuited: true,
				StagingCD:      true,
			},
		}
		state, err := HandleBugConclude(ctx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{Linear: lin, StagingCD: cd})
		if err != nil {
			t.Fatalf("handleBugConclude short-circuit: %v", err)
		}
		if len(cd.Calls) != 0 || state.StagingVersion != "" || state.FinalState != "Testing" {
			t.Fatalf("expected skipped staging deploy on short-circuit, calls=%v state=%+v", cd.Calls, state)
		}
	})

	t.Run("deploy failure blocks move to Testing", func(t *testing.T) {
		deployErr := errors.New("staging deploy failed")
		lin := &flowtest.FakeLinearClient{}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:   "SAC-553",
				Repo:      "sachin/hatchery",
				HeadSHA:   sha,
				StagingCD: true,
			},
		}
		state, err := HandleBugConclude(ctx, workflowrt.DevFlowInput{}, nil, workflowrt.Runtime{
			Linear:    lin,
			StagingCD: &flowtest.FakeStagingCDDeployer{Err: deployErr},
		})
		if !errors.Is(err, deployErr) {
			t.Fatalf("err = %v, want %v", err, deployErr)
		}
		if state.FinalState == "Testing" || slices.ContainsFunc(lin.Moves, func(m flowtest.RecordedLinearMove) bool { return m.State == "Testing" }) {
			t.Fatalf("must not move to Testing on deploy failure: state=%+v moves=%+v", state, lin.Moves)
		}
	})

	t.Run("handleBugIntake propagates staging_cd from project registry", func(t *testing.T) {
		rt := workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{},
			Projects: map[string]linear.ProjectConfig{
				"hatchery": {Repo: "sachin/hatchery", StagingCD: true},
			},
		}
		state, err := handleBugIntake(&flowtest.FakeDurableContext{}, workflowrt.DevFlowInput{
			IssueID:   "SAC-554",
			Repo:      "sachin/hatchery",
			GitRemote: "https://forgejo.local/sachin/hatchery.git",
		}, rt)
		if err != nil {
			t.Fatalf("handleBugIntake: %v", err)
		}
		if !state.StagingCD {
			t.Fatal("expected handleBugIntake to resolve StagingCD=true from project registry")
		}
	})

	t.Run("autoMergeBugPR captures MergeCommitSHA onto state.HeadSHA for squash/rebase merges", func(t *testing.T) {
		const branchSHA = "6666666666666666666666666666666666666666"
		const mergeCommitSHA = "7777777777777777777777777777777777777777"
		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{
				Number:         77,
				HeadSHA:        branchSHA,
				MergeCommitSHA: mergeCommitSHA,
				Merged:         true,
			},
		}
		state := workflowrt.DevFlowState{
			Repo:     "sachin/hatchery",
			PRNumber: 77,
			HeadSHA:  branchSHA,
		}
		if err := autoMergeBugPR(&flowtest.FakeDurableContext{}, fg, true, &state); err != nil {
			t.Fatalf("autoMergeBugPR: %v", err)
		}
		if state.HeadSHA != mergeCommitSHA {
			t.Fatalf("state.HeadSHA = %q, want merge_commit_sha %q", state.HeadSHA, mergeCommitSHA)
		}
	})
}

func TestBugFlowDynamicModelHotReloadAndFallback(t *testing.T) {
	t.Run("hot-reloads models.json across consecutive bug-flow runs and respects manual trigger project lookup", func(t *testing.T) {
		modelsPath := filepath.Join(t.TempDir(), "models.json")
		cfg := models.DefaultConfig()
		cfg.Envs[models.EnvProd] = models.EnvRouting{
			ActiveProfile: models.ProfileMeliousReviews,
		}
		saved := flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

		var seenRepro, seenFix, seenReview []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "intake":
					return microvm.Result{ID: "ws-intake", State: "completed", Stdout: "HEAD_SHA=aaaa1111\n"}, nil
				case "reproduce":
					seenRepro = append(seenRepro, call.Req.Model)
					return microvm.Result{
						ID:     "ws-repro",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"status":"reproduced","summary":"reproduced","root_cause":"off by one","repro_test_path":"a_test.go","repro_command":"go test ./..."}`}),
					}, nil
				case "fix-bug":
					seenFix = append(seenFix, call.Req.Model)
					return microvm.Result{
						ID:     "ws-fix",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "fixed"}),
					}, nil
				case "open-pr":
					return microvm.Result{ID: "ws-pr", State: "completed", Stdout: "HEAD_SHA=bbbb2222\n"}, nil
				case "code-review":
					seenReview = append(seenReview, call.Req.Model)
					return microvm.Result{
						ID:     "ws-rev",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"clean fix"}`}),
					}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		fg := &flowtest.FakeForgeProvider{}
		rt := workflowrt.Runtime{
			Sandbox:    sb,
			Forge:      func(_, _ string) (forge.Provider, error) { return fg, nil },
			Prompts:    flowtest.MustTestPrompts(t),
			ModelsFile: modelsPath,
			WorkerEnv:  models.EnvProd,
			Projects: map[string]linear.ProjectConfig{
				"hatchery-test": {
					Repo: "sachin/hatchery-test",
					Models: map[string]string{
						models.RoleBugFixer: "ultra/gemini-4-carbon-high",
					},
				},
			},
		}

		// Manual trigger payload omits Models; repo maps to project "hatchery-test".
		manualIn := workflowrt.DevFlowInput{
			IssueID:    "SAC-620",
			Repo:       "sachin/hatchery-test",
			GitRemote:  "https://forgejo.local/sachin/hatchery-test.git",
			SkipLinear: true,
		}
		if _, err := runTestBugFlowDAG(&flowtest.FakeDurableContext{}, manualIn, rt); err != nil {
			t.Fatalf("run 1 runTestBugFlowDAG: %v", err)
		}

		// Mutate models.json on disk with zero restart: project_overrides beats projects.json for bug_fixer,
		// and role_overrides switches bug_reviewer to melious/kimi-k2.7-code.
		cfg.Envs[models.EnvProd] = models.EnvRouting{
			ActiveProfile: models.ProfileAllUltra,
			RoleOverrides: map[string]string{
				models.RoleBugReproducer: "ultra/gemini-4-hydrogen-high",
				models.RoleBugReviewer:   "melious/kimi-k2.7-code",
			},
			ProjectOverrides: map[string]map[string]string{
				"hatchery-test": {
					models.RoleBugFixer: "melious/glm-5.3",
				},
			},
		}
		flowtest.SaveTestModelsConfig(t, modelsPath, cfg, saved.Version)

		if _, err := runTestBugFlowDAG(&flowtest.FakeDurableContext{}, manualIn, rt); err != nil {
			t.Fatalf("run 2 runTestBugFlowDAG: %v", err)
		}

		if !slices.Equal(seenRepro, []string{"gemini-4-neon-high", "gemini-4-hydrogen-high"}) {
			t.Fatalf("seenRepro = %v, want [gemini-4-neon-high gemini-4-hydrogen-high]", seenRepro)
		}
		if !slices.Equal(seenFix, []string{"gemini-4-carbon-high", "melious/glm-5.3"}) {
			t.Fatalf("seenFix = %v, want [gemini-4-carbon-high melious/glm-5.3]", seenFix)
		}
		if !slices.Equal(seenReview, []string{"melious/glm-5.3", "melious/kimi-k2.7-code"}) {
			t.Fatalf("seenReview = %v, want [melious/glm-5.3 melious/kimi-k2.7-code]", seenReview)
		}
	})

	t.Run("missing models.json falls back cleanly to all-ultra in bug-flow", func(t *testing.T) {
		missingPath := filepath.Join(t.TempDir(), "missing-models.json")
		rt := workflowrt.Runtime{
			ModelsFile: missingPath,
			WorkerEnv:  models.EnvProd,
		}
		in, err := rt.ResolveBugFlowInput(workflowrt.DevFlowInput{IssueID: "SAC-621"}, "")
		if err != nil {
			t.Fatalf("resolveBugFlowInput: %v", err)
		}
		if in.Models.BugReproducer != workflowrt.DefaultImplModel ||
			in.Models.BugFixer != workflowrt.DefaultImplModel ||
			in.Models.BugReviewer != workflowrt.DefaultCodeReviewModel ||
			in.Models.CIFixer != workflowrt.DefaultImplModel {
			t.Fatalf("unexpected fallback bug models: %+v", in.Models)
		}
	})
}

func TestDeployBugFlowInputHasNoHardcodedModels(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "bug-flow-input.json"))
	if err != nil {
		t.Fatalf("read ../../../deploy/bug-flow-input.json: %v", err)
	}
	var in workflowrt.DevFlowInput
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatalf("unmarshal ../../../deploy/bug-flow-input.json: %v", err)
	}
	if in.Models != (workflowrt.DevFlowModels{}) {
		t.Fatalf("../../../deploy/bug-flow-input.json must not hardcode models so manual triggers honor models.json; got %+v", in.Models)
	}
}

func TestBugReviewOpenCodeDispatchAndBuilderAgy(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := models.DefaultConfig()
	cfg.Envs[models.EnvProd] = models.EnvRouting{ActiveProfile: models.ProfileMeliousReviews}
	flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

	callsByStage := map[string]flowtest.RecordedSandboxCall{}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			callsByStage[call.Stage] = call
			switch call.Stage {
			case "intake":
				return microvm.Result{ID: "ws-intake", State: "completed", Stdout: "HEAD_SHA=aaaa1111\n"}, nil
			case "reproduce":
				return microvm.Result{
					ID:     "ws-repro",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"status":"reproduced","summary":"reproduced","root_cause":"off by one","repro_test_path":"a_test.go","repro_command":"go test ./..."}`}),
				}, nil
			case "fix-bug":
				return microvm.Result{
					ID:     "ws-fix",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "fixed"}),
				}, nil
			case "open-pr":
				return microvm.Result{ID: "ws-pr", State: "completed", Stdout: "HEAD_SHA=bbbb2222\n"}, nil
			case "code-review":
				return microvm.Result{
					ID:    "ws-bug-rev",
					State: "completed",
					Stdout: strings.Join([]string{
						`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_bug_rev"}`,
						flowtest.MustJSON(t, map[string]any{
							"type":      "text",
							"timestamp": 1710000001000,
							"sessionID": "ses_bug_rev",
							"part": map[string]any{
								"id":   "p1",
								"type": "text",
								"text": "Reviewed fix:\n```json\n{\"verdict\":\"approve\",\"summary\":\"Regression test covers root cause\"}\n```",
							},
						}),
						`{"type":"step_finish","timestamp":1710000001500,"sessionID":"ses_bug_rev","part":{"id":"p2","type":"step-finish","reason":"stop","tokens":{"input":400,"output":25}}}`,
					}, "\n"),
				}, nil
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
	rawIn := workflowrt.DevFlowInput{
		IssueID:    "SAC-442-BUG",
		Title:      "Bug review opencode",
		Repo:       "sachin/hatchery-test",
		GitRemote:  "http://forgejo.local/sachin/hatchery-test.git",
		SkipLinear: true,
	}
	st, err := runTestBugFlowDAG(&flowtest.FakeDurableContext{}, rawIn, rt)
	if err != nil {
		t.Fatalf("runTestBugFlowDAG: %v", err)
	}
	if !slices.Contains(st.Trace, "code-review:1:approve") {
		t.Fatalf("expected approved bug-review trace, got %v", st.Trace)
	}

	for _, builderStage := range []string{"reproduce", "fix-bug"} {
		call := callsByStage[builderStage]
		if call.Req.Model != "gemini-4-neon-high" || !slices.Equal(call.Req.Credentials, []string{microvm.CredentialAgy}) {
			t.Fatalf("%s req = (model=%q, creds=%v), want (gemini-4-neon-high, [agy])", builderStage, call.Req.Model, call.Req.Credentials)
		}
		if !strings.Contains(call.Req.Command, `agy "$@"`) {
			t.Fatalf("%s should run agy:\n%s", builderStage, call.Req.Command)
		}
	}

	revCall := callsByStage["code-review"]
	if revCall.Req.Model != "melious/glm-5.3" || !slices.Equal(revCall.Req.Credentials, []string{microvm.CredentialMelious}) {
		t.Fatalf("bug-review req = (model=%q, creds=%v), want (melious/glm-5.3, [melious])", revCall.Req.Model, revCall.Req.Credentials)
	}
	if !strings.Contains(revCall.Req.Command, "--agent reviewer") || !strings.Contains(revCall.Req.Command, `opencode "$@"`) {
		t.Fatalf("bug-review should run opencode reviewer:\n%s", revCall.Req.Command)
	}
}

type fakeBugRepoFileReader map[string][]byte

func (m fakeBugRepoFileReader) ReadRepoFile(_ context.Context, _, _, filePath string) ([]byte, bool, error) {
	data, ok := m[filePath]
	return data, ok, nil
}

type recordingPromptStore struct {
	base     prompts.Store
	rendered map[prompts.Name]string
}

func (r *recordingPromptStore) Render(name prompts.Name, data any) (string, error) {
	out, err := r.base.Render(name, data)
	if err == nil {
		r.rendered[name] = out
	}
	return out, err
}

func TestBugFlowIOSPlatformPackAndProjectDeltaComposition(t *testing.T) {
	reader := fakeBugRepoFileReader{
		".hatchery/config.yaml":        []byte("fast_verify_command: make check-fast\n"),
		".hatchery/agents/qa.md":       []byte("BUG_REPO_QA_DELTA"),
		".hatchery/agents/builder.md":  []byte("BUG_REPO_BUILDER_DELTA"),
		".hatchery/agents/reviewer.md": []byte("BUG_REPO_REVIEWER_DELTA"),
	}

	promptStore := &recordingPromptStore{
		base:     flowtest.MustTestPrompts(t),
		rendered: make(map[prompts.Name]string),
	}
	macSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "intake":
				return microvm.Result{ID: "mac-intake-1", State: "completed", Stdout: "HEAD_SHA=aaaa1111\n"}, nil
			case "reproduce":
				return microvm.Result{
					ID:    "mac-repro-1",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, bugReproVerdict{
							Status:        "reproduced",
							Summary:       "Reproduced crash",
							RootCause:     "Nil view model",
							ReproTestPath: "Tests/CrashTests.swift",
							ReproCommand:  "make check-fast",
						}),
					}),
				}, nil
			case "fix-bug":
				return microvm.Result{
					ID:     "mac-fix-1",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Fixed crash"}),
				}, nil
			case "open-pr":
				return microvm.Result{ID: "mac-push-1", State: "completed", Stdout: "HEAD_SHA=bbbb2222\n"}, nil
			case "code-review":
				return microvm.Result{
					ID:    "mac-review-1",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status:   "SUCCESS",
						Response: `{"verdict":"approve","summary":"Looks clean"}`,
					}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		MacOSSandbox: macSB,
		Forge:        func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
		Prompts:      promptStore,
		RepoFiles:    func(_, _ string) (workflowrt.RepoFileReader, error) { return reader, nil },
		Projects: map[string]linear.ProjectConfig{
			"polestr": {
				Repo:       "sachin/polestr",
				Platform:   linear.PlatformIOS,
				CodeRunner: "macos",
				CIMode:     "forge",
			},
		},
	}
	in := workflowrt.DevFlowInput{
		IssueID:       "SAC-554-IOS",
		Title:         "Fix iOS sheet crash",
		Repo:          "sachin/polestr",
		GitRemote:     "https://forgejo.local/sachin/polestr.git",
		CodeRunner:    "macos",
		CIMode:        "forge",
		VerifyCommand: "make check",
		SkipLinear:    true,
	}

	ctx := &flowtest.FakeDurableContext{}
	state, err := handleBugIntake(ctx, in, rt)
	if err != nil {
		t.Fatalf("handleBugIntake: %v", err)
	}
	if state.Platform != linear.PlatformIOS {
		t.Fatalf("state.Platform = %q, want ios", state.Platform)
	}
	if state.FastVerifyCommand != "make check-fast" {
		t.Fatalf("state.FastVerifyCommand = %q, want make check-fast", state.FastVerifyCommand)
	}

	ctx.ParentState = state
	state, err = handleBugReproduce(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleBugReproduce: %v", err)
	}
	ctx.ParentState = state
	state, err = handleFixBug(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleFixBug: %v", err)
	}
	ctx.ParentState = state
	state, err = handleBugOpenPR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleBugOpenPR: %v", err)
	}
	ctx.ParentState = state
	if _, err := handleBugCodeReview(ctx, in, nil, rt); err != nil {
		t.Fatalf("handleBugCodeReview: %v", err)
	}

	// Verify bug_fixer received packs/ios/builder.md (axe + fail-fast xcodebuild timeouts),
	// testingPolicy, and .hatchery/agents/builder.md delta.
	fixPrompt := promptStore.rendered[prompts.BugFixer]
	for _, want := range []string{
		"## Platform Pack Guidance (platform: ios)",
		"iOS Platform Pack — Builder Guide",
		"axe",
		"-test-timeouts-enabled YES -default-test-execution-time-allowance 60 -maximum-test-execution-time-allowance 90",
		"testing pyramid",
		"<project_delta>\nBUG_REPO_BUILDER_DELTA\n</project_delta>",
	} {
		if !strings.Contains(fixPrompt, want) {
			t.Errorf("iOS bug_fixer prompt missing %q", want)
		}
	}

	// Verify bug_reproducer received packs/ios/qa.md and .hatchery/agents/qa.md delta.
	reproPrompt := promptStore.rendered[prompts.BugReproducer]
	for _, want := range []string{
		"## Platform Pack Guidance (platform: ios)",
		"iOS Platform Pack — QA Guide",
		"<project_delta>\nBUG_REPO_QA_DELTA\n</project_delta>",
	} {
		if !strings.Contains(reproPrompt, want) {
			t.Errorf("iOS bug_reproducer prompt missing %q", want)
		}
	}

	// Verify bug_reviewer received packs/ios/reviewer.md and .hatchery/agents/reviewer.md delta.
	revPrompt := promptStore.rendered[prompts.BugReviewer]
	for _, want := range []string{
		"## Platform Pack Guidance (platform: ios)",
		"iOS Platform Pack — Reviewer Guide",
		"<project_delta>\nBUG_REPO_REVIEWER_DELTA\n</project_delta>",
	} {
		if !strings.Contains(revPrompt, want) {
			t.Errorf("iOS bug_reviewer prompt missing %q", want)
		}
	}
}
