package devflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/gitctrl"
	"hatchery/internal/microvm"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "git" {
		os.Exit(gitctrl.RunCLI(os.Args[2:]))
	}
	if exe, err := os.Executable(); err == nil {
		_ = os.Setenv(workflowrt.EnvGitBin, exe)
	}
	os.Exit(m.Run())
}

func TestIsMergeConflictOrOutOfDateErrorAndOutcomeParser(t *testing.T) {
	conflictErrs := []error{
		errors.New(`forge: merge PR #12: HTTP 405: {"message":"Pull request is in conflict or not mergeable"}`),
		errors.New(`forge: merge PR #12: HTTP 405: {"message":"Please try again later"}`),
		errors.New(`forge: merge PR #12: HTTP 409: {"message":"Pull request has merge conflicts"}`),
		errors.New(`forge: github merge PR #12: HTTP 405: {"message":"Pull Request is not mergeable"}`),
		errors.New(`forge: github merge PR #12: HTTP 409: {"message":"Base branch was modified. Review and try the merge again."}`),
		errors.New(`forge: github merge PR #12: head branch is out of date`),
	}
	for _, err := range conflictErrs {
		if !isMergeConflictOrOutOfDateError(err) {
			t.Errorf("isMergeConflictOrOutOfDateError(%q) = false, want true", err)
		}
	}

	nonConflictErrs := []error{
		nil,
		context.Canceled,
		context.DeadlineExceeded,
		fmt.Errorf("wrapped cancel: %w", context.Canceled),
		errors.New(""),
		errors.New(`forge: merge PR #12: HTTP 401: {"message":"Unauthorized"}`),
		errors.New(`forge: merge PR #12: HTTP 403: {"message":"Forbidden"}`),
		errors.New(`forge: merge PR #12: HTTP 404: {"message":"Not Found"}`),
		errors.New(`forge: merge PR #12: HTTP 500: internal server error`),
		errors.New(`dial tcp 127.0.0.1:8098: connection refused`),
	}
	for _, err := range nonConflictErrs {
		if isMergeConflictOrOutOfDateError(err) {
			t.Errorf("isMergeConflictOrOutOfDateError(%v) = true, want false", err)
		}
	}

	cleanMoved := parseMergeSyncOutcome("MERGE_STATUS=clean\nBEFORE_SHA=aaa111\nHEAD_SHA=bbb222\n")
	if cleanMoved.status != mergeStatusClean || cleanMoved.alreadyUpToDate() || cleanMoved.headSHA != "bbb222" {
		t.Fatalf("unexpected cleanMoved outcome: %+v", cleanMoved)
	}

	upToDate := parseMergeSyncOutcome("MERGE_STATUS=clean\nBEFORE_SHA=aaa111\nHEAD_SHA=aaa111\n")
	if !upToDate.alreadyUpToDate() {
		t.Fatalf("expected alreadyUpToDate=true for identical SHAs: %+v", upToDate)
	}

	conflicted := parseMergeSyncOutcome(strings.Join([]string{
		"MERGE_STATUS=conflict",
		"CONFLICT_FILES_BEGIN",
		"internal/service.go",
		"internal/service_test.go",
		"internal/service.go",
		"CONFLICT_FILES_END",
	}, "\n"))
	if conflicted.status != mergeStatusConflict || conflicted.alreadyUpToDate() ||
		!slices.Equal(conflicted.conflictFiles, []string{"internal/service.go", "internal/service_test.go"}) {
		t.Fatalf("unexpected conflicted outcome: %+v", conflicted)
	}
}

func TestMergeApprovedPR_FastPathAndNonConflictErrors(t *testing.T) {
	t.Run("non-conflict MergePR error fails immediately without sandbox rebase and escalates to Needs Human", func(t *testing.T) {
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				if call.Stage == "demo-bundle" {
					return microvm.Result{ID: "job-demo-bundle-1", State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
				}
				t.Fatalf("unexpected rebase sandbox step %q on non-conflict MergePR error", call.Stage)
				return microvm.Result{}, nil
			},
		}
		fg := &flowtest.FakeForgeProvider{
			MergeErr: errors.New(`forge: merge PR #42: HTTP 403: {"message":"Forbidden by branch protection"}`),
		}
		lin := &flowtest.FakeLinearClient{}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-475",
				Title:          "Non-conflict merge failure",
				Repo:           "sachin/hatchery-test",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-475",
				PRNumber:       42,
				PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/42",
				WorkspaceJobID: "job-ci-1",
			},
		}

		state, err := handlePRReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-475", WaitForHuman: false}, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
			t.Fatalf("expected HTTP 403 error, got %v", err)
		}
		if fg.MergeCalls != 1 {
			t.Fatalf("mergeCalls = %d, want 1", fg.MergeCalls)
		}
		if len(lin.Moves) < 2 || lin.Moves[len(lin.Moves)-1].State != "Needs Human" {
			t.Fatalf("expected final Linear move to Needs Human, got %+v", lin.Moves)
		}
		if !slices.Contains(state.Trace, "linear:Needs Human") {
			t.Fatalf("expected linear:Needs Human in trace: %v", state.Trace)
		}
	})

	t.Run("context.Canceled returns immediately without Needs Human move", func(t *testing.T) {
		fg := &flowtest.FakeForgeProvider{MergeErr: context.Canceled}
		lin := &flowtest.FakeLinearClient{}
		rt := workflowrt.Runtime{
			Sandbox: &flowtest.FakeSandboxRunner{},
			Linear:  lin,
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		st := workflowrt.DevFlowState{IssueID: "SAC-475", Repo: "sachin/hatchery-test", PRNumber: 42, Branch: "hatchery/sac-475"}
		err := mergeApprovedCodePRWithAutoRebase(&flowtest.FakeDurableContext{}, rt, workflowrt.DevFlowInput{}, fg, &st)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(lin.Moves) != 0 {
			t.Fatalf("expected 0 Linear moves on context.Canceled, got %+v", lin.Moves)
		}
	})
}

func TestMergeApprovedArtifactPR_AutoRebaseCleanAndConflict(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	t.Run("Proposal PR clean git merge auto-resolves and merges on 2nd attempt", func(t *testing.T) {
		var stages []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.Stage)
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "openspec-bootstrap":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "propose":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Proposal"})}, nil
				case "proposal-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-proposal":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=prop111\n"}, nil
				case "merge-sync-proposal":
					return microvm.Result{ID: id, State: "completed", Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=prop111\nHEAD_SHA=prop222\n"}, nil
				case "push-merge-proposal":
					if !strings.Contains(call.Req.Command, `'openspec/changes/sac-475/proposal.md'`) {
						t.Fatalf("push-merge-proposal missing allowed path guard:\n%s", call.Req.Command)
					}
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=prop222\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		fg := &flowtest.FakeForgeProvider{
			MergeErrs: []error{
				errors.New(`forge: merge PR #42: HTTP 405: {"message":"Pull request is in conflict or not mergeable"}`),
				nil,
			},
		}
		lin := &flowtest.FakeLinearClient{}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-475",
				Title:          "Concurrent proposal merge",
				Repo:           "sachin/hatchery-test",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
				BaseBranch:     "main",
				WorkspaceJobID: "job-intake-1",
			},
		}

		state, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-475", MaxPlanCycles: 1, WaitForHuman: false}, nil, rt)
		if err != nil {
			t.Fatalf("handleProposeAndReview: %v", err)
		}
		if fg.MergeCalls != 2 || !slices.Equal(fg.MergedPRs, []int{42}) {
			t.Fatalf("expected 2 MergePR calls and PR #42 merged, got calls=%d merged=%v", fg.MergeCalls, fg.MergedPRs)
		}
		if state.HeadSHA != "prop222" || state.WorkspaceJobID != "job-push-merge-proposal-1" {
			t.Fatalf("unexpected state after proposal auto-rebase: %+v", state)
		}
		if !slices.Contains(state.Trace, "proposal-pr:auto-rebase:1") || !slices.Contains(state.Trace, "proposal-pr:merged") {
			t.Fatalf("unexpected trace: %v", state.Trace)
		}
		if slices.Contains(stages, "resolve-conflict") {
			t.Fatalf("clean git merge must not invoke resolve-conflict agent: %v", stages)
		}
	})

	t.Run("Design PR human approval with conflict markers runs agent conflict resolution and merges", func(t *testing.T) {
		var resolvePrompt string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "design-sync-base":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "design":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Design"})}, nil
				case "design-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn111\n"}, nil
				case "merge-sync-design":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: "MERGE_STATUS=conflict\nCONFLICT_FILES_BEGIN\nopenspec/changes/sac-475/design.md\nCONFLICT_FILES_END\n",
					}, nil
				case "resolve-conflict":
					resolvePrompt = flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Resolved design conflict"}),
					}, nil
				case "push-merge-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn222\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{Number: 55, HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/55", State: "open"},
			ActivitySteps: []forge.PRActivity{
				{
					PR: forge.PullRequest{Number: 55, State: "open", HeadSHA: "dsgn111"},
					Reviews: []forge.PRReview{
						{ID: 1, Author: "sachin", State: forge.ReviewStateApproved, Body: "Ship it", SubmittedAt: t0},
					},
				},
			},
			MergeErrs: []error{
				errors.New(`forge: github merge PR #55: HTTP 409: {"message":"Pull request has merge conflicts"}`),
				nil,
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
				IssueID:        "SAC-475",
				Title:          "Design conflict test",
				Repo:           "sachin/hatchery-test",
				GitProvider:    "github",
				GitRemote:      "https://github.com/sachin/hatchery-test.git",
				BaseBranch:     "main",
				WorkspaceJobID: "job-prop-done",
			},
		}

		state, err := handleDesignAndReview(ctx, workflowrt.DevFlowInput{
			IssueID:       "SAC-475",
			BotUsername:   "hatchery-bot",
			MaxPlanCycles: 1,
			WaitForHuman:  true,
		}, nil, rt)
		if err != nil {
			t.Fatalf("handleDesignAndReview: %v", err)
		}
		if fg.MergeCalls != 2 || !slices.Equal(fg.MergedPRs, []int{55}) {
			t.Fatalf("expected 2 MergePR calls and PR #55 merged, got calls=%d merged=%v", fg.MergeCalls, fg.MergedPRs)
		}
		for _, want := range []string{"Strict Artifact PR Scope", "openspec/changes/sac-475/design.md", "integrate BOTH"} {
			if !strings.Contains(resolvePrompt, want) {
				t.Fatalf("resolve-conflict prompt missing %q:\n%s", want, resolvePrompt)
			}
		}
		if !slices.Contains(state.Trace, "resolve-conflict:1") || !slices.Contains(state.Trace, "design-pr:auto-rebase:1") {
			t.Fatalf("unexpected trace: %v", state.Trace)
		}
	})
}

func TestMergeApprovedCodePR_AutoRebaseLinuxAndMacOS(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 13, 0, 0, 0, time.UTC)

	t.Run("Code PR conflict resolution + demo refresh + CI verification + 2nd MergePR success", func(t *testing.T) {
		demoBundleInitial := buildTestDemoBundleB64(t, map[string][]byte{
			"demo.md":          []byte("## Initial Demo\n\n![Shot](assets/shot1.png)\n"),
			"assets/shot1.png": []byte("png-1"),
		})
		demoBundleRebased := buildTestDemoBundleB64(t, map[string][]byte{
			"demo.md":          []byte("## Rebased Demo\n\n![Shot](assets/shot2.png)\n"),
			"assets/shot2.png": []byte("png-2"),
		})

		var stages []string
		var resolvePrompt string
		bundleCall := 0
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.Stage)
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "demo-bundle":
					bundleCall++
					if bundleCall == 1 {
						return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_B64=" + demoBundleInitial + "\n"}, nil
					}
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_B64=" + demoBundleRebased + "\n"}, nil
				case "merge-sync-pr":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: "MERGE_STATUS=conflict\nCONFLICT_FILES_BEGIN\npkg/handler.go\npkg/handler_test.go\nCONFLICT_FILES_END\n",
					}, nil
				case "resolve-conflict":
					resolvePrompt = flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Integrated sibling and slice changes"}),
					}, nil
				case "push-merge-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=rebased999\n"}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_REPLAYED=true\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		var observedCISHAs []string
		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{
				Number:  77,
				HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/77",
				HeadSHA: "orig111",
				State:   "open",
			},
			ActivitySteps: []forge.PRActivity{
				{
					PR: forge.PullRequest{Number: 77, State: "open", HeadSHA: "orig111", MergeCommitSHA: "merged-final-sha"},
					Reviews: []forge.PRReview{
						{ID: 10, Author: "sachin", State: forge.ReviewStateApproved, Body: "LGTM", SubmittedAt: t0},
					},
				},
			},
			CiResponses: []forge.CIStatus{
				{State: forge.CIStateSuccess, Summary: "all checks green on rebased999"},
			},
			MergeErrs: []error{
				errors.New(`forge: merge PR #77: HTTP 409: {"message":"Pull request has merge conflicts"}`),
				nil,
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge: func(_, _ string) (forge.Provider, error) {
				return &ciSpyForgeProvider{FakeForgeProvider: fg, observedSHAs: &observedCISHAs}, nil
			},
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-475",
				Title:          "Concurrent code slice",
				Repo:           "sachin/hatchery-test",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-475",
				ChangeID:       "sac-475",
				ChangeDir:      "openspec/changes/sac-475",
				VerifyCommand:  "make check",
				PRNumber:       77,
				PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/77",
				HeadSHA:        "orig111",
				ImplCycles:     1,
				WorkspaceJobID: "job-ci-1",
			},
		}

		state, err := handlePRReview(ctx, workflowrt.DevFlowInput{
			IssueID:      "SAC-475",
			BotUsername:  "hatchery-bot",
			WaitForHuman: true,
			MaxCICycles:  2,
		}, nil, rt)
		if err != nil {
			t.Fatalf("handlePRReview: %v", err)
		}
		if fg.MergeCalls != 2 || !slices.Equal(fg.MergedPRs, []int{77}) {
			t.Fatalf("expected 2 MergePR calls and PR #77 merged, got calls=%d merged=%v", fg.MergeCalls, fg.MergedPRs)
		}
		if !slices.Equal(observedCISHAs, []string{"rebased999"}) {
			t.Fatalf("expected CI verified on new rebased999 SHA, got %v", observedCISHAs)
		}
		for _, want := range []string{"pkg/handler.go", "pkg/handler_test.go", "make check", "integrate BOTH"} {
			if !strings.Contains(resolvePrompt, want) {
				t.Fatalf("resolve-conflict prompt missing %q:\n%s", want, resolvePrompt)
			}
		}
		wantStages := []string{"demo-bundle", "merge-sync-pr", "resolve-conflict", "push-merge-pr", "demo-run", "demo-bundle"}
		if !slices.Equal(stages, wantStages) {
			t.Fatalf("stages = %v, want %v", stages, wantStages)
		}
		if len(fg.UpdatedPRBodies) != 2 || !strings.Contains(fg.UpdatedPRBodies[1], "## Rebased Demo") {
			t.Fatalf("expected refreshed PR demo body after rebase, got %+v", fg.UpdatedPRBodies)
		}
		for _, wantTrace := range []string{"resolve-conflict:1", "demo-run:rebase-1:pass", "pr:auto-rebase:1", "pr:merged"} {
			if !slices.Contains(state.Trace, wantTrace) {
				t.Fatalf("trace missing %q: %v", wantTrace, state.Trace)
			}
		}
	})

	t.Run("hybrid code_runner=macos uses macOS runner and local CI while preserving Linux WorkspaceJobID", func(t *testing.T) {
		var linuxStages, macStages []string
		linuxSB := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				linuxStages = append(linuxStages, call.Stage)
				return microvm.Result{ID: "linux-unexpected", State: "completed"}, nil
			},
		}
		macSB := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				macStages = append(macStages, call.Stage)
				id := fmt.Sprintf("mac-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "demo-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
				case "merge-sync-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=ios111\nHEAD_SHA=ios222\n"}, nil
				case "push-merge-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=ios222\n"}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_SKIPPED=true\n"}, nil
				case "verify-ci":
					return microvm.Result{ID: id, State: "completed", Stdout: "xcodebuild test passed\n"}, nil
				default:
					t.Fatalf("unexpected mac stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		fg := &flowtest.FakeForgeProvider{
			MergeErrs: []error{
				errors.New(`forge: merge PR #88: HTTP 405: {"message":"Base branch was modified"}`),
				nil,
			},
		}
		rt := workflowrt.Runtime{
			Sandbox:      linuxSB,
			MacOSSandbox: macSB,
			Linear:       &flowtest.FakeLinearClient{},
			Prompts:      flowtest.MustTestPrompts(t),
			Forge:        func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:            "SAC-475",
				Title:              "iOS concurrent auto-rebase",
				Repo:               "sachin/hatchery-ios-test",
				GitProvider:        "forgejo",
				GitRemote:          "https://forgejo.local/sachin/hatchery-ios-test.git",
				BaseBranch:         "main",
				Branch:             "hatchery/sac-475",
				ChangeID:           "sac-475",
				CodeRunner:         "macos",
				CIMode:             "local",
				VerifyCommand:      "swift test",
				PRNumber:           88,
				HeadSHA:            "ios111",
				WorkspaceJobID:     "linux-open-wip-pr-1",
				CodeWorkspaceJobID: "mac-verify-ci-1",
			},
		}

		state, err := handlePRReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-475", WaitForHuman: false}, nil, rt)
		if err != nil {
			t.Fatalf("handlePRReview(macos): %v", err)
		}
		if len(linuxStages) != 0 {
			t.Fatalf("expected 0 Linux sandbox calls during macOS PR auto-rebase, got %v", linuxStages)
		}
		wantMac := []string{"demo-bundle", "merge-sync-pr", "push-merge-pr", "demo-run", "verify-ci"}
		if !slices.Equal(macStages, wantMac) {
			t.Fatalf("macStages = %v, want %v", macStages, wantMac)
		}
		if state.WorkspaceJobID != "linux-open-wip-pr-1" {
			t.Fatalf("Linux WorkspaceJobID mutated to %q, want linux-open-wip-pr-1", state.WorkspaceJobID)
		}
		if state.CodeWorkspaceJobID != "mac-demo-run-2" || state.HeadSHA != "ios222" {
			t.Fatalf("unexpected macOS state after rebase: %+v", state)
		}
	})
}

func TestMergeApprovedPR_ExhaustedRetriesAndFailuresEscalateCleanly(t *testing.T) {
	t.Run("exhausting maxMergeConflictRetries escalates to Linear Needs Human", func(t *testing.T) {
		var syncCycles []int
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "demo-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
				case "merge-sync-pr":
					syncCycles = append(syncCycles, call.Cycle)
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: fmt.Sprintf("MERGE_STATUS=clean\nBEFORE_SHA=sha%d\nHEAD_SHA=sha%d\n", call.Cycle, call.Cycle+1),
					}, nil
				case "push-merge-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: fmt.Sprintf("HEAD_SHA=sha%d\n", call.Cycle+1)}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_SKIPPED=true\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		fg := &flowtest.FakeForgeProvider{
			MergeErr: errors.New(`forge: merge PR #91: HTTP 409: {"message":"Pull request has merge conflicts"}`),
		}
		lin := &flowtest.FakeLinearClient{}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-475",
				Title:          "Exhausted conflict retries",
				Repo:           "sachin/hatchery-test",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-475",
				ChangeID:       "sac-475",
				PRNumber:       91,
				HeadSHA:        "sha1",
				WorkspaceJobID: "job-ci-1",
			},
		}

		state, err := handlePRReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-475", WaitForHuman: false}, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "after 2 auto-rebase attempt(s)") {
			t.Fatalf("expected exhausted 2 auto-rebase attempts error, got %v", err)
		}
		if fg.MergeCalls != 1+maxMergeConflictRetries || !slices.Equal(syncCycles, []int{1, 2}) {
			t.Fatalf("mergeCalls=%d syncCycles=%v, want 3 calls and [1 2]", fg.MergeCalls, syncCycles)
		}
		lastMove := lin.Moves[len(lin.Moves)-1]
		if lastMove.State != "Needs Human" || !strings.Contains(lastMove.Comment.Body, "PR #91") {
			t.Fatalf("expected Needs Human escalation comment referencing PR #91, got %+v", lastMove)
		}
		if !slices.Contains(state.Trace, "linear:Needs Human") {
			t.Fatalf("expected linear:Needs Human in trace: %v", state.Trace)
		}
	})

	t.Run("post-rebase demo-run failure escalates to Linear Needs Human", func(t *testing.T) {
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "merge-sync-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=a\nHEAD_SHA=b\n"}, nil
				case "push-merge-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=b\n"}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "failed"}, errors.New("demo script exited 1")
				default:
					return microvm.Result{ID: id, State: "completed"}, nil
				}
			},
		}
		fg := &flowtest.FakeForgeProvider{
			MergeErrs: []error{errors.New("HTTP 409: conflict")},
		}
		lin := &flowtest.FakeLinearClient{}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		st := workflowrt.DevFlowState{
			IssueID:        "SAC-475",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-475",
			ChangeID:       "sac-475",
			PRNumber:       92,
			WorkspaceJobID: "job-1",
		}
		err := mergeApprovedCodePRWithAutoRebase(&flowtest.FakeDurableContext{}, rt, workflowrt.DevFlowInput{IssueID: "SAC-475"}, fg, &st)
		if err == nil || !strings.Contains(err.Error(), "demo-run failed") {
			t.Fatalf("expected post-rebase demo-run failure, got %v", err)
		}
		if len(lin.Moves) != 1 || lin.Moves[0].State != "Needs Human" {
			t.Fatalf("expected 1 Needs Human move, got %+v", lin.Moves)
		}
		if !slices.Contains(st.Trace, "demo-run:rebase-1:fail") || !slices.Contains(st.Trace, "linear:Needs Human") {
			t.Fatalf("unexpected trace: %v", st.Trace)
		}
	})

	t.Run("transient 405 alreadyUpToDate skips redundant push and merges on retry", func(t *testing.T) {
		var stages []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.Stage)
				return microvm.Result{
					ID:     "job-sync-1",
					State:  "completed",
					Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=same111\nHEAD_SHA=same111\n",
				}, nil
			},
		}
		fg := &flowtest.FakeForgeProvider{
			MergeErrs: []error{
				errors.New(`forge: merge PR #93: HTTP 405: {"message":"Please try again later"}`),
				nil,
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  &flowtest.FakeLinearClient{},
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		st := workflowrt.DevFlowState{
			IssueID:          "SAC-475",
			Repo:             "sachin/hatchery-test",
			BaseBranch:       "main",
			ProposalBranch:   "hatchery/sac-475-proposal",
			ProposalPRNumber: 93,
			WorkspaceJobID:   "job-1",
		}
		cfg := proposalStageConfig(&st)
		if err := mergeApprovedArtifactPRWithAutoRebase(&flowtest.FakeDurableContext{}, rt, workflowrt.DevFlowInput{IssueID: "SAC-475"}, fg, &st, cfg, 93); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !slices.Equal(stages, []string{"merge-sync-proposal"}) {
			t.Fatalf("expected only merge-sync-proposal without push when alreadyUpToDate, got %v", stages)
		}
	})
}

func TestMergeCommandsRealGitExecution(t *testing.T) {
	runExpectFailure := func(t *testing.T, dir, script string) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Hatchery Test",
			"GIT_AUTHOR_EMAIL=hatchery@example.com",
			"GIT_COMMITTER_NAME=Hatchery Test",
			"GIT_COMMITTER_EMAIL=hatchery@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected shell command to fail, but it succeeded:\nscript:\n%s\noutput:\n%s", script, string(out))
		}
		return string(out)
	}

	t.Run("real git conflict detection, marker guard, resolution, and non-force push", func(t *testing.T) {
		tmp := t.TempDir()
		bareDir := filepath.Join(tmp, "remote.git")
		seedDir := filepath.Join(tmp, "seed")
		sliceADir := filepath.Join(tmp, "slice-a")
		sliceBDir := filepath.Join(tmp, "slice-b")
		for _, d := range []string{bareDir, seedDir} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		flowtest.RunTestShell(t, bareDir, "git init --bare --initial-branch=main")
		flowtest.RunTestShell(t, seedDir, "git init --initial-branch=main && git remote add origin "+workflowrt.ShellQuote(bareDir))
		flowtest.WriteRepoFile(t, seedDir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string {\n\treturn []string{\"health\"}\n}\n")
		flowtest.RunTestShell(t, seedDir, "git add -A && git commit -m 'seed' && git push -u origin main")

		// Slice B opens PR branch hatchery/sac-475 touching pkg/routes.go, with out-of-repo scratch demo script.
		scratchDir := filepath.Join(tmp, "scratch")
		t.Setenv(microvm.EnvScratchDir, scratchDir)
		flowtest.RunTestShell(t, tmp, "git clone --branch main "+workflowrt.ShellQuote(bareDir)+" "+workflowrt.ShellQuote(sliceBDir))
		flowtest.RunTestShell(t, sliceBDir, "git checkout -B hatchery/sac-475")
		flowtest.WriteRepoFile(t, sliceBDir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string {\n\treturn []string{\"health\", \"metrics\"}\n}\n")
		flowtest.WriteRepoFile(t, scratchDir, "demo/run.sh", "#!/bin/sh\nmkdir -p \"$HATCHERY_SCRATCH_DIR/demo/assets\"\nprintf '# Demo\\n![ok](assets/ok.png)\\n' > \"$HATCHERY_SCRATCH_DIR/demo/demo.md\"\nprintf 'png' > \"$HATCHERY_SCRATCH_DIR/demo/assets/ok.png\"\n")
		flowtest.RunTestShell(t, sliceBDir, "git add pkg/routes.go && git commit -m 'feat(SAC-475): metrics route' && git push -u origin hatchery/sac-475")
		origPRSHA := strings.TrimSpace(flowtest.RunTestShell(t, sliceBDir, "git rev-parse HEAD"))

		// Sibling Slice A lands a conflicting edit to pkg/routes.go on origin/main.
		flowtest.RunTestShell(t, tmp, "git clone --branch main "+workflowrt.ShellQuote(bareDir)+" "+workflowrt.ShellQuote(sliceADir))
		flowtest.WriteRepoFile(t, sliceADir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string {\n\treturn []string{\"health\", \"epic\"}\n}\n")
		flowtest.RunTestShell(t, sliceADir, "git add -A && git commit -m 'feat(SAC-474): epic route' && git push origin main")
		mainSHA := strings.TrimSpace(flowtest.RunTestShell(t, sliceADir, "git rev-parse HEAD"))

		// 1. buildMergeBaseIntoBranchCommand detects conflict and lists pkg/routes.go while scratch stays out-of-repo.
		syncOut := flowtest.RunTestShell(t, sliceBDir, buildMergeBaseIntoBranchCommand("main", "hatchery/sac-475", "Hatchery Bot", "bot@example.com"))
		parsed := parseMergeSyncOutcome(syncOut)
		if parsed.status != mergeStatusConflict || !slices.Equal(parsed.conflictFiles, []string{"pkg/routes.go"}) {
			t.Fatalf("expected conflict on pkg/routes.go, got outcome=%+v raw=%s", parsed, syncOut)
		}

		// 2. Attempting push while unmerged or with leftover conflict markers fails closed.
		failOut := runExpectFailure(t, sliceBDir, buildPushMergedCodeBranchCommand("main", "hatchery/sac-475", "SAC-475", parsed.conflictFiles))
		if !strings.Contains(failOut, "unresolved merge conflict paths remain") {
			t.Fatalf("expected unresolved conflict paths failure, got:\n%s", failOut)
		}
		flowtest.RunTestShell(t, sliceBDir, "git add pkg/routes.go")
		markerFail := runExpectFailure(t, sliceBDir, buildPushMergedCodeBranchCommand("main", "hatchery/sac-475", "SAC-475", parsed.conflictFiles))
		if !strings.Contains(markerFail, "unresolved git conflict markers remain") {
			t.Fatalf("expected leftover conflict marker guard failure, got:\n%s", markerFail)
		}

		// 3. Agent resolves conflict integrating both routes and stages it; push command commits and pushes cleanly without force-push.
		flowtest.WriteRepoFile(t, sliceBDir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string {\n\treturn []string{\"health\", \"epic\", \"metrics\"}\n}\n")
		flowtest.RunTestShell(t, sliceBDir, "git add pkg/routes.go")
		pushOut := flowtest.RunTestShell(t, sliceBDir, buildPushMergedCodeBranchCommand("main", "hatchery/sac-475", "SAC-475", parsed.conflictFiles))
		mergedSHA := workflowrt.ParseHeadSHA(pushOut)
		if mergedSHA == "" || mergedSHA == origPRSHA {
			t.Fatalf("expected new merged HEAD_SHA, got %q (out=%s)", mergedSHA, pushOut)
		}
		// Both origPRSHA and mainSHA must be ancestors of mergedSHA (history preserved!).
		flowtest.RunTestShell(t, sliceBDir, fmt.Sprintf("git merge-base --is-ancestor %s %s && git merge-base --is-ancestor %s %s",
			workflowrt.ShellQuote(origPRSHA), workflowrt.ShellQuote(mergedSHA), workflowrt.ShellQuote(mainSHA), workflowrt.ShellQuote(mergedSHA)))

		// 4. Post-merge demo replay runs preserved $HATCHERY_SCRATCH_DIR/demo/run.sh and emits DEMO_REPLAYED=true.
		demoOut := flowtest.RunTestShell(t, sliceBDir, buildPostMergeDemoReplayCommand())
		if !workflowrt.ParseBoolMarker(demoOut, postMergeDemoReplayedMarker) {
			t.Fatalf("expected DEMO_REPLAYED=true, got:\n%s", demoOut)
		}
	})

	t.Run("artifact PR path guard allows sibling main commits while rejecting disallowed branch edits", func(t *testing.T) {
		tmp := t.TempDir()
		bareDir := filepath.Join(tmp, "remote.git")
		seedDir := filepath.Join(tmp, "seed")
		mainDir := filepath.Join(tmp, "main-work")
		propDir := filepath.Join(tmp, "prop-work")
		for _, d := range []string{bareDir, seedDir} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		flowtest.RunTestShell(t, bareDir, "git init --bare --initial-branch=main")
		flowtest.RunTestShell(t, seedDir, "git init --initial-branch=main && git remote add origin "+workflowrt.ShellQuote(bareDir))
		flowtest.WriteRepoFile(t, seedDir, "README.md", "# Repo\n")
		flowtest.RunTestShell(t, seedDir, "git add -A && git commit -m 'init' && git push -u origin main")

		// Proposal branch adds allowed proposal.md + Markdown setext '=======' heading.
		flowtest.RunTestShell(t, tmp, "git clone --branch main "+workflowrt.ShellQuote(bareDir)+" "+workflowrt.ShellQuote(propDir))
		flowtest.RunTestShell(t, propDir, "git checkout -B hatchery/sac-475-proposal")
		flowtest.WriteRepoFile(t, propDir, "openspec/changes/sac-475/proposal.md", "Proposal Title\n=======\n\nBody.\n")
		flowtest.RunTestShell(t, propDir, "git add -A && git commit -m 'docs: proposal' && git push -u origin hatchery/sac-475-proposal")

		// Sibling lands pkg/feature.go on origin/main.
		flowtest.RunTestShell(t, tmp, "git clone --branch main "+workflowrt.ShellQuote(bareDir)+" "+workflowrt.ShellQuote(mainDir))
		flowtest.WriteRepoFile(t, mainDir, "pkg/feature.go", "package pkg\n")
		flowtest.RunTestShell(t, mainDir, "git add -A && git commit -m 'feat: sibling' && git push origin main")

		allowed := []string{"openspec/config.yaml", "openspec/changes/sac-475/proposal.md", "openspec/changes/sac-475/.openspec.yaml"}
		syncOut := flowtest.RunTestShell(t, propDir, buildMergeBaseIntoBranchCommand("main", "hatchery/sac-475-proposal", "", ""))
		if parseMergeSyncOutcome(syncOut).status != mergeStatusClean {
			t.Fatalf("expected clean merge, got:\n%s", syncOut)
		}
		// Clean push succeeds even though origin/main added pkg/feature.go and proposal.md contains '======='.
		flowtest.RunTestShell(t, propDir, buildPushMergedArtifactBranchCommand("main", "hatchery/sac-475-proposal", "SAC-475", allowed))

		// If the branch modifies a disallowed path, buildPushMergedArtifactBranchCommand rejects it before pushing.
		flowtest.WriteRepoFile(t, propDir, "pkg/sneaky.go", "package pkg\n")
		disallowedOut := runExpectFailure(t, propDir, buildPushMergedArtifactBranchCommand("main", "hatchery/sac-475-proposal", "SAC-475", allowed))
		if !strings.Contains(disallowedOut, "disallowed path modified") {
			t.Fatalf("expected disallowed path failure, got:\n%s", disallowedOut)
		}
	})
}

type ciSpyForgeProvider struct {
	*flowtest.FakeForgeProvider
	observedSHAs *[]string
}

func (s *ciSpyForgeProvider) GetCIStatus(ctx context.Context, repo, sha string) (forge.CIStatus, error) {
	if s.observedSHAs != nil {
		*s.observedSHAs = append(*s.observedSHAs, sha)
	}
	return s.FakeForgeProvider.GetCIStatus(ctx, repo, sha)
}

func TestMergeApprovedPR_AllErrorBranchesAndEdgeCases(t *testing.T) {
	t.Run("artifact PR error branches: non-conflict, nil sandbox, sync/resolve/push errors, 2nd non-conflict, exhausted retries", func(t *testing.T) {
		newProposalState := func() (workflowrt.DevFlowState, artifactStageConfig) {
			st := workflowrt.DevFlowState{
				IssueID:          "SAC-475",
				Repo:             "sachin/hatchery-test",
				BaseBranch:       "main",
				ProposalBranch:   "hatchery/sac-475-proposal",
				ProposalPRNumber: 60,
				WorkspaceJobID:   "job-1",
			}
			return st, proposalStageConfig(&st)
		}

		// 1. Non-conflict on 1st attempt.
		st, cfg := newProposalState()
		fg403 := &flowtest.FakeForgeProvider{MergeErr: errors.New("HTTP 403: forbidden")}
		lin := &flowtest.FakeLinearClient{MoveErr: errors.New("linear offline")}
		if err := mergeApprovedArtifactPRWithAutoRebase(&flowtest.FakeDurableContext{}, workflowrt.Runtime{Linear: lin}, workflowrt.DevFlowInput{}, fg403, &st, cfg, 60); err == nil {
			t.Fatal("expected HTTP 403 error")
		}

		// 2. Nil sandbox on conflict.
		st, cfg = newProposalState()
		fg409 := &flowtest.FakeForgeProvider{MergeErr: errors.New("HTTP 409: conflict")}
		if err := mergeApprovedArtifactPRWithAutoRebase(&flowtest.FakeDurableContext{}, workflowrt.Runtime{}, workflowrt.DevFlowInput{}, fg409, &st, cfg, 60); err == nil || !strings.Contains(err.Error(), "sandbox runner is not configured") {
			t.Fatalf("expected nil sandbox error, got %v", err)
		}

		// 3. merge-sync failure, resolve-conflict failure, push-merge failure.
		for _, failStage := range []string{"merge-sync-proposal", "resolve-conflict", "push-merge-proposal"} {
			st, cfg = newProposalState()
			sb := &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					if call.Stage == failStage {
						return microvm.Result{ID: "job-fail", State: "failed"}, errors.New(failStage + " boom")
					}
					if call.Stage == "merge-sync-proposal" {
						return microvm.Result{
							ID:     "job-sync",
							State:  "completed",
							Stdout: "MERGE_STATUS=conflict\nCONFLICT_FILES_BEGIN\n\nopenspec/config.yaml\nCONFLICT_FILES_END\n",
						}, nil
					}
					return microvm.Result{
						ID:     "job-ok",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "resolved"}),
					}, nil
				},
			}
			rt := workflowrt.Runtime{Sandbox: sb, Linear: &flowtest.FakeLinearClient{}}
			err := mergeApprovedArtifactPRWithAutoRebase(&flowtest.FakeDurableContext{}, rt, workflowrt.DevFlowInput{IssueID: "SAC-475"}, &flowtest.FakeForgeProvider{MergeErr: errors.New("HTTP 409: conflict")}, &st, cfg, 60)
			if err == nil || !strings.Contains(err.Error(), failStage+" boom") {
				t.Fatalf("failStage %s: got err=%v", failStage, err)
			}
		}

		// 4. 2nd MergePR returns non-conflict error -> exits loop immediately without 2nd rebase.
		st, cfg = newProposalState()
		fg2nd404 := &flowtest.FakeForgeProvider{
			MergeErrs: []error{
				errors.New("HTTP 409: conflict"),
				errors.New("HTTP 404: not found"),
			},
		}
		sbClean := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{ID: "job-" + call.Stage, State: "completed", Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=a\nHEAD_SHA=b\n"}, nil
			},
		}
		err := mergeApprovedArtifactPRWithAutoRebase(&flowtest.FakeDurableContext{}, workflowrt.Runtime{Sandbox: sbClean, Linear: &flowtest.FakeLinearClient{}}, workflowrt.DevFlowInput{}, fg2nd404, &st, cfg, 60)
		if err == nil || !strings.Contains(err.Error(), "HTTP 404") || fg2nd404.MergeCalls != 2 {
			t.Fatalf("expected immediate exit on 2nd non-conflict error, calls=%d err=%v", fg2nd404.MergeCalls, err)
		}

		// 5. Exhausted retries on artifact PR.
		st, cfg = newProposalState()
		fgAlways409 := &flowtest.FakeForgeProvider{MergeErr: errors.New("HTTP 409: conflict")}
		err = mergeApprovedArtifactPRWithAutoRebase(&flowtest.FakeDurableContext{}, workflowrt.Runtime{Sandbox: sbClean, Linear: &flowtest.FakeLinearClient{}}, workflowrt.DevFlowInput{}, fgAlways409, &st, cfg, 60)
		if err == nil || !strings.Contains(err.Error(), "after 2 auto-rebase attempt(s)") || fgAlways409.MergeCalls != 3 {
			t.Fatalf("expected 3 MergePR calls and exhausted retries error, calls=%d err=%v", fgAlways409.MergeCalls, err)
		}
	})

	t.Run("code PR error branches: missing macOS runner, alreadyUpToDate, sync/resolve/push/CI failures, post-CI demo refresh, and 2nd non-conflict", func(t *testing.T) {
		// 1. Missing macOS runner on conflict.
		macSt := workflowrt.DevFlowState{IssueID: "SAC-475", Repo: "sachin/ios", CodeRunner: "macos", PRNumber: 70, Branch: "hatchery/sac-475"}
		if err := mergeApprovedCodePRWithAutoRebase(&flowtest.FakeDurableContext{}, workflowrt.Runtime{}, workflowrt.DevFlowInput{}, &flowtest.FakeForgeProvider{MergeErr: errors.New("HTTP 409: conflict")}, &macSt); err == nil || !strings.Contains(err.Error(), "macos sandbox runner is not configured") {
			t.Fatalf("expected macos runner error, got %v", err)
		}

		// 2. alreadyUpToDate on Code PR + 2nd MergePR returns non-conflict 403.
		upSt := workflowrt.DevFlowState{IssueID: "SAC-475", Repo: "sachin/r", PRNumber: 71, Branch: "hatchery/sac-475", WorkspaceJobID: "job-1"}
		fgUp403 := &flowtest.FakeForgeProvider{
			MergeErrs: []error{errors.New("HTTP 405: please try again"), errors.New("HTTP 403: forbidden")},
		}
		sbUp := &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{ID: "job-sync", State: "completed", Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=x\nHEAD_SHA=x\n"}, nil
			},
		}
		if err := mergeApprovedCodePRWithAutoRebase(&flowtest.FakeDurableContext{}, workflowrt.Runtime{Sandbox: sbUp, Linear: &flowtest.FakeLinearClient{}}, workflowrt.DevFlowInput{}, fgUp403, &upSt); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
			t.Fatalf("expected HTTP 403 on 2nd attempt, got %v", err)
		}

		// 3. merge-sync-pr, resolve-conflict, and push-merge-pr failures.
		for _, failStage := range []string{"merge-sync-pr", "resolve-conflict", "push-merge-pr"} {
			st := workflowrt.DevFlowState{IssueID: "SAC-475", Repo: "sachin/r", PRNumber: 72, Branch: "hatchery/sac-475", WorkspaceJobID: "job-1"}
			sb := &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					if call.Stage == failStage {
						return microvm.Result{ID: "job-fail", State: "failed"}, errors.New(failStage + " boom")
					}
					if call.Stage == "merge-sync-pr" {
						return microvm.Result{
							ID:     "job-sync",
							State:  "completed",
							Stdout: "MERGE_STATUS=conflict\nCONFLICT_FILES_BEGIN\nmain.go\nCONFLICT_FILES_END\n",
						}, nil
					}
					return microvm.Result{
						ID:     "job-ok",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "ok"}),
					}, nil
				},
			}
			err := mergeApprovedCodePRWithAutoRebase(&flowtest.FakeDurableContext{}, workflowrt.Runtime{Sandbox: sb, Linear: &flowtest.FakeLinearClient{}}, workflowrt.DevFlowInput{}, &flowtest.FakeForgeProvider{MergeErr: errors.New("HTTP 409: conflict")}, &st)
			if err == nil || !strings.Contains(err.Error(), failStage+" boom") {
				t.Fatalf("failStage %s: got err=%v", failStage, err)
			}
		}

		// 4. Post-rebase CI failure fails closed and escalates once to Needs Human; post-rebase CI fix refreshes demo and succeeds.
		ciFailSt := workflowrt.DevFlowState{IssueID: "SAC-475", Repo: "sachin/r", ChangeID: "sac-475", PRNumber: 73, Branch: "hatchery/sac-475", WorkspaceJobID: "job-1"}
		sbCIFail := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "merge-sync-pr":
					return microvm.Result{ID: "job-sync", State: "completed", Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=a\nHEAD_SHA=b\n"}, nil
				case "push-merge-pr":
					return microvm.Result{ID: "job-push", State: "completed", Stdout: "HEAD_SHA=b\n"}, nil
				case "demo-run":
					return microvm.Result{ID: "job-demo", State: "completed", Stdout: "DEMO_SKIPPED=true\n"}, nil
				case "fix-ci":
					return microvm.Result{ID: "job-fix", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "attempted fix"})}, nil
				case "push-ci-fix":
					return microvm.Result{ID: "job-fix-push", State: "completed", Stdout: "HEAD_SHA=c\n"}, nil
				default:
					return microvm.Result{ID: "job-other", State: "completed"}, nil
				}
			},
		}
		fgCIFail := &flowtest.FakeForgeProvider{
			MergeErrs:   []error{errors.New("HTTP 409: conflict")},
			CiResponses: []forge.CIStatus{{State: forge.CIStateFailure, Summary: "lint red"}},
		}
		linCIFail := &flowtest.FakeLinearClient{}
		err := mergeApprovedCodePRWithAutoRebase(&flowtest.FakeDurableContext{}, workflowrt.Runtime{
			Sandbox: sbCIFail,
			Linear:  linCIFail,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fgCIFail, nil },
		}, workflowrt.DevFlowInput{IssueID: "SAC-475", MaxCICycles: 1, WaitForHuman: true}, fgCIFail, &ciFailSt)
		if err == nil || !strings.Contains(err.Error(), "post-rebase CI verification failed") {
			t.Fatalf("expected post-rebase CI verification failure, got %v", err)
		}
		if len(linCIFail.Moves) != 1 || linCIFail.Moves[0].State != "Needs Human" {
			t.Fatalf("expected single Needs Human escalation on post-rebase CI failure, got %+v", linCIFail.Moves)
		}

		// 5. Post-rebase CI fails on cycle 1, fix-ci advances SHA, cycle 2 passes, refreshDemoAfterCIFix runs, and MergePR succeeds.
		ciFixSt := workflowrt.DevFlowState{IssueID: "SAC-475", Repo: "sachin/r", ChangeID: "sac-475", PRNumber: 74, Branch: "hatchery/sac-475", WorkspaceJobID: "job-1"}
		fgCIFix := &flowtest.FakeForgeProvider{
			MergeErrs: []error{errors.New("HTTP 409: conflict"), nil},
			CiResponses: []forge.CIStatus{
				{State: forge.CIStateFailure, Summary: "test failed after merge"},
				{State: forge.CIStateSuccess, Summary: "all green"},
			},
		}
		if err := mergeApprovedCodePRWithAutoRebase(&flowtest.FakeDurableContext{}, workflowrt.Runtime{
			Sandbox: sbCIFail,
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fgCIFix, nil },
		}, workflowrt.DevFlowInput{IssueID: "SAC-475", MaxCICycles: 2}, fgCIFix, &ciFixSt); err != nil {
			t.Fatalf("expected recovery after post-rebase CI fix, got %v", err)
		}
		if !slices.Contains(ciFixSt.Trace, "demo-refresh:ci") {
			t.Fatalf("expected demo-refresh:ci in trace after post-rebase CI fix: %v", ciFixSt.Trace)
		}
	})
}

type forbidWaitForDurableContext struct {
	hatchet.DurableContext
	baseCtx context.Context
	waitErr error
}

func (c *forbidWaitForDurableContext) Done() <-chan struct{} { return c.baseCtx.Done() }
func (c *forbidWaitForDurableContext) Err() error            { return c.baseCtx.Err() }
func (c *forbidWaitForDurableContext) Log(_ string)          {}
func (c *forbidWaitForDurableContext) WaitFor(_ hatchet.Condition) (*hatchet.WaitResult, error) {
	return nil, c.waitErr
}

func TestWaitForPendingCI_PRReviewUsesNonDurablePolling(t *testing.T) {
	fg := &flowtest.FakeForgeProvider{
		CiResponses: []forge.CIStatus{
			{State: forge.CIStatePending, Summary: "still running", Jobs: []forge.CheckJob{{Name: "ios", Status: "running"}}},
			{State: forge.CIStatePending, Summary: "still running", Jobs: []forge.CheckJob{{Name: "ios", Status: "running"}}},
			{State: forge.CIStateSuccess, Summary: "all checks green"},
		},
	}
	dctx := &forbidWaitForDurableContext{
		baseCtx: t.Context(),
		waitErr: errors.New("forbidden durable WaitFor called during PR Review CI poll"),
	}
	st := &workflowrt.DevFlowState{IssueID: "SAC-522", Repo: "sachin/polestr"}
	flow := New(
		workflowrt.Runtime{},
		workflowrt.WithCIWaitPolicy(workflowrt.CIWaitPolicy{SafetyInterval: 5 * time.Millisecond}),
	)

	passed, summary, _, err := flow.observeCIOnce(dctx, st, fg, "sachin/polestr", "sha123", "PR Review")
	if err != nil {
		t.Fatalf("observeCIOnce(PR Review) error = %v, want clean non-durable poll success", err)
	}
	if !passed || summary != "all checks green" {
		t.Fatalf("observeCIOnce(PR Review) = (passed=%t, summary=%q), want (true, all checks green)", passed, summary)
	}
}
