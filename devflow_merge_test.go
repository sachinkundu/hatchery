package main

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

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
)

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
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				if call.stage == "demo-bundle" {
					return microvm.Result{ID: "job-demo-bundle-1", State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
				}
				t.Fatalf("unexpected rebase sandbox step %q on non-conflict MergePR error", call.stage)
				return microvm.Result{}, nil
			},
		}
		fg := &fakeForgeProvider{
			mergeErr: errors.New(`forge: merge PR #42: HTTP 403: {"message":"Forbidden by branch protection"}`),
		}
		lin := &fakeLinearClient{}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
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

		state, err := handlePRReview(ctx, devFlowInput{IssueID: "SAC-475", WaitForHuman: false}, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
			t.Fatalf("expected HTTP 403 error, got %v", err)
		}
		if fg.mergeCalls != 1 {
			t.Fatalf("mergeCalls = %d, want 1", fg.mergeCalls)
		}
		if len(lin.moves) < 2 || lin.moves[len(lin.moves)-1].state != "Needs Human" {
			t.Fatalf("expected final Linear move to Needs Human, got %+v", lin.moves)
		}
		if !slices.Contains(state.Trace, "linear:Needs Human") {
			t.Fatalf("expected linear:Needs Human in trace: %v", state.Trace)
		}
	})

	t.Run("context.Canceled returns immediately without Needs Human move", func(t *testing.T) {
		fg := &fakeForgeProvider{mergeErr: context.Canceled}
		lin := &fakeLinearClient{}
		rt := devFlowRuntime{
			sandbox: &fakeSandboxRunner{},
			linear:  lin,
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		st := devFlowState{IssueID: "SAC-475", Repo: "sachin/hatchery-test", PRNumber: 42, Branch: "hatchery/sac-475"}
		err := mergeApprovedCodePRWithAutoRebase(&fakeDurableContext{}, rt, devFlowInput{}, fg, &st)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(lin.moves) != 0 {
			t.Fatalf("expected 0 Linear moves on context.Canceled, got %+v", lin.moves)
		}
	})
}

func TestMergeApprovedArtifactPR_AutoRebaseCleanAndConflict(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	t.Run("Proposal PR clean git merge auto-resolves and merges on 2nd attempt", func(t *testing.T) {
		var stages []string
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.stage)
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "openspec-bootstrap":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "propose":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Proposal"})}, nil
				case "proposal-review":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-proposal":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=prop111\n"}, nil
				case "merge-sync-proposal":
					return microvm.Result{ID: id, State: "completed", Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=prop111\nHEAD_SHA=prop222\n"}, nil
				case "push-merge-proposal":
					if !strings.Contains(call.req.Command, `'openspec/changes/sac-475/proposal.md'`) {
						t.Fatalf("push-merge-proposal missing allowed path guard:\n%s", call.req.Command)
					}
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=prop222\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}
		fg := &fakeForgeProvider{
			mergeErrs: []error{
				errors.New(`forge: merge PR #42: HTTP 405: {"message":"Pull request is in conflict or not mergeable"}`),
				nil,
			},
		}
		lin := &fakeLinearClient{}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			prompts: mustTestPrompts(t),
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:        "SAC-475",
				Title:          "Concurrent proposal merge",
				Repo:           "sachin/hatchery-test",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
				BaseBranch:     "main",
				WorkspaceJobID: "job-intake-1",
			},
		}

		state, err := handleProposeAndReview(ctx, devFlowInput{IssueID: "SAC-475", MaxPlanCycles: 1, WaitForHuman: false}, nil, rt)
		if err != nil {
			t.Fatalf("handleProposeAndReview: %v", err)
		}
		if fg.mergeCalls != 2 || !slices.Equal(fg.mergedPRs, []int{42}) {
			t.Fatalf("expected 2 MergePR calls and PR #42 merged, got calls=%d merged=%v", fg.mergeCalls, fg.mergedPRs)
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
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "design-sync-base":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "design":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Design"})}, nil
				case "design-review":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn111\n"}, nil
				case "merge-sync-design":
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: "MERGE_STATUS=conflict\nCONFLICT_FILES_BEGIN\nopenspec/changes/sac-475/design.md\nCONFLICT_FILES_END\n",
					}, nil
				case "resolve-conflict":
					resolvePrompt = extractDecodedPromptFromAgyCmd(t, call.req.Command)
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Resolved design conflict"}),
					}, nil
				case "push-merge-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn222\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}
		fg := &fakeForgeProvider{
			prResp: forge.PullRequest{Number: 55, HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/55", State: "open"},
			activitySteps: []forge.PRActivity{
				{
					PR: forge.PullRequest{Number: 55, State: "open", HeadSHA: "dsgn111"},
					Reviews: []forge.PRReview{
						{ID: 1, Author: "sachin", State: forge.ReviewStateApproved, Body: "Ship it", SubmittedAt: t0},
					},
				},
			},
			mergeErrs: []error{
				errors.New(`forge: github merge PR #55: HTTP 409: {"message":"Pull request has merge conflicts"}`),
				nil,
			},
		}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  &fakeLinearClient{},
			prompts: mustTestPrompts(t),
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:        "SAC-475",
				Title:          "Design conflict test",
				Repo:           "sachin/hatchery-test",
				GitProvider:    "github",
				GitRemote:      "https://github.com/sachin/hatchery-test.git",
				BaseBranch:     "main",
				WorkspaceJobID: "job-prop-done",
			},
		}

		state, err := handleDesignAndReview(ctx, devFlowInput{
			IssueID:       "SAC-475",
			BotUsername:   "hatchery-bot",
			MaxPlanCycles: 1,
			WaitForHuman:  true,
		}, nil, rt)
		if err != nil {
			t.Fatalf("handleDesignAndReview: %v", err)
		}
		if fg.mergeCalls != 2 || !slices.Equal(fg.mergedPRs, []int{55}) {
			t.Fatalf("expected 2 MergePR calls and PR #55 merged, got calls=%d merged=%v", fg.mergeCalls, fg.mergedPRs)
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
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.stage)
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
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
					resolvePrompt = extractDecodedPromptFromAgyCmd(t, call.req.Command)
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Integrated sibling and slice changes"}),
					}, nil
				case "push-merge-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=rebased999\n"}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_REPLAYED=true\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}

		var observedCISHAs []string
		fg := &fakeForgeProvider{
			prResp: forge.PullRequest{
				Number:  77,
				HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/77",
				HeadSHA: "orig111",
				State:   "open",
			},
			activitySteps: []forge.PRActivity{
				{
					PR: forge.PullRequest{Number: 77, State: "open", HeadSHA: "orig111", MergeCommitSHA: "merged-final-sha"},
					Reviews: []forge.PRReview{
						{ID: 10, Author: "sachin", State: forge.ReviewStateApproved, Body: "LGTM", SubmittedAt: t0},
					},
				},
			},
			ciResponses: []forge.CIStatus{
				{State: forge.CIStateSuccess, Summary: "all checks green on rebased999"},
			},
			mergeErrs: []error{
				errors.New(`forge: merge PR #77: HTTP 409: {"message":"Pull request has merge conflicts"}`),
				nil,
			},
		}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  &fakeLinearClient{},
			prompts: mustTestPrompts(t),
			forge: func(_, _ string) (forge.Provider, error) {
				return &ciSpyForgeProvider{fakeForgeProvider: fg, observedSHAs: &observedCISHAs}, nil
			},
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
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

		state, err := handlePRReview(ctx, devFlowInput{
			IssueID:      "SAC-475",
			BotUsername:  "hatchery-bot",
			WaitForHuman: true,
			MaxCICycles:  2,
		}, nil, rt)
		if err != nil {
			t.Fatalf("handlePRReview: %v", err)
		}
		if fg.mergeCalls != 2 || !slices.Equal(fg.mergedPRs, []int{77}) {
			t.Fatalf("expected 2 MergePR calls and PR #77 merged, got calls=%d merged=%v", fg.mergeCalls, fg.mergedPRs)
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
		if len(fg.updatedPRBodies) != 2 || !strings.Contains(fg.updatedPRBodies[1], "## Rebased Demo") {
			t.Fatalf("expected refreshed PR demo body after rebase, got %+v", fg.updatedPRBodies)
		}
		for _, wantTrace := range []string{"resolve-conflict:1", "demo-run:rebase-1:pass", "pr:auto-rebase:1", "pr:merged"} {
			if !slices.Contains(state.Trace, wantTrace) {
				t.Fatalf("trace missing %q: %v", wantTrace, state.Trace)
			}
		}
	})

	t.Run("hybrid code_runner=macos uses macOS runner and local CI while preserving Linux WorkspaceJobID", func(t *testing.T) {
		var linuxStages, macStages []string
		linuxSB := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				linuxStages = append(linuxStages, call.stage)
				return microvm.Result{ID: "linux-unexpected", State: "completed"}, nil
			},
		}
		macSB := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				macStages = append(macStages, call.stage)
				id := fmt.Sprintf("mac-%s-%d", call.stage, call.cycle)
				switch call.stage {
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
					t.Fatalf("unexpected mac stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}
		fg := &fakeForgeProvider{
			mergeErrs: []error{
				errors.New(`forge: merge PR #88: HTTP 405: {"message":"Base branch was modified"}`),
				nil,
			},
		}
		rt := devFlowRuntime{
			sandbox:      linuxSB,
			macosSandbox: macSB,
			linear:       &fakeLinearClient{},
			prompts:      mustTestPrompts(t),
			forge:        func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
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

		state, err := handlePRReview(ctx, devFlowInput{IssueID: "SAC-475", WaitForHuman: false}, nil, rt)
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
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "demo-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_EMPTY=true\n"}, nil
				case "merge-sync-pr":
					syncCycles = append(syncCycles, call.cycle)
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: fmt.Sprintf("MERGE_STATUS=clean\nBEFORE_SHA=sha%d\nHEAD_SHA=sha%d\n", call.cycle, call.cycle+1),
					}, nil
				case "push-merge-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: fmt.Sprintf("HEAD_SHA=sha%d\n", call.cycle+1)}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_SKIPPED=true\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}
		fg := &fakeForgeProvider{
			mergeErr: errors.New(`forge: merge PR #91: HTTP 409: {"message":"Pull request has merge conflicts"}`),
		}
		lin := &fakeLinearClient{}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			prompts: mustTestPrompts(t),
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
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

		state, err := handlePRReview(ctx, devFlowInput{IssueID: "SAC-475", WaitForHuman: false}, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "after 2 auto-rebase attempt(s)") {
			t.Fatalf("expected exhausted 2 auto-rebase attempts error, got %v", err)
		}
		if fg.mergeCalls != 1+maxMergeConflictRetries || !slices.Equal(syncCycles, []int{1, 2}) {
			t.Fatalf("mergeCalls=%d syncCycles=%v, want 3 calls and [1 2]", fg.mergeCalls, syncCycles)
		}
		lastMove := lin.moves[len(lin.moves)-1]
		if lastMove.state != "Needs Human" || !strings.Contains(lastMove.comment.Body, "PR #91") {
			t.Fatalf("expected Needs Human escalation comment referencing PR #91, got %+v", lastMove)
		}
		if !slices.Contains(state.Trace, "linear:Needs Human") {
			t.Fatalf("expected linear:Needs Human in trace: %v", state.Trace)
		}
	})

	t.Run("post-rebase demo-run failure escalates to Linear Needs Human", func(t *testing.T) {
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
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
		fg := &fakeForgeProvider{
			mergeErrs: []error{errors.New("HTTP 409: conflict")},
		}
		lin := &fakeLinearClient{}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			prompts: mustTestPrompts(t),
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		st := devFlowState{
			IssueID:        "SAC-475",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-475",
			ChangeID:       "sac-475",
			PRNumber:       92,
			WorkspaceJobID: "job-1",
		}
		err := mergeApprovedCodePRWithAutoRebase(&fakeDurableContext{}, rt, devFlowInput{IssueID: "SAC-475"}, fg, &st)
		if err == nil || !strings.Contains(err.Error(), "demo-run failed") {
			t.Fatalf("expected post-rebase demo-run failure, got %v", err)
		}
		if len(lin.moves) != 1 || lin.moves[0].state != "Needs Human" {
			t.Fatalf("expected 1 Needs Human move, got %+v", lin.moves)
		}
		if !slices.Contains(st.Trace, "demo-run:rebase-1:fail") || !slices.Contains(st.Trace, "linear:Needs Human") {
			t.Fatalf("unexpected trace: %v", st.Trace)
		}
	})

	t.Run("transient 405 alreadyUpToDate skips redundant push and merges on retry", func(t *testing.T) {
		var stages []string
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.stage)
				return microvm.Result{
					ID:     "job-sync-1",
					State:  "completed",
					Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=same111\nHEAD_SHA=same111\n",
				}, nil
			},
		}
		fg := &fakeForgeProvider{
			mergeErrs: []error{
				errors.New(`forge: merge PR #93: HTTP 405: {"message":"Please try again later"}`),
				nil,
			},
		}
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  &fakeLinearClient{},
			forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		st := devFlowState{
			IssueID:          "SAC-475",
			Repo:             "sachin/hatchery-test",
			BaseBranch:       "main",
			ProposalBranch:   "hatchery/sac-475-proposal",
			ProposalPRNumber: 93,
			WorkspaceJobID:   "job-1",
		}
		cfg := proposalStageConfig(&st)
		if err := mergeApprovedArtifactPRWithAutoRebase(&fakeDurableContext{}, rt, devFlowInput{IssueID: "SAC-475"}, fg, &st, cfg, 93); err != nil {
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
		runTestShell(t, bareDir, "git init --bare --initial-branch=main")
		runTestShell(t, seedDir, "git init --initial-branch=main && git remote add origin "+shellQuote(bareDir))
		writeRepoFile(t, seedDir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string {\n\treturn []string{\"health\"}\n}\n")
		runTestShell(t, seedDir, "git add -A && git commit -m 'seed' && git push -u origin main")

		// Slice B opens PR branch hatchery/sac-475 touching pkg/routes.go.
		runTestShell(t, tmp, "git clone --branch main "+shellQuote(bareDir)+" "+shellQuote(sliceBDir))
		runTestShell(t, sliceBDir, "git checkout -B hatchery/sac-475")
		writeRepoFile(t, sliceBDir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string {\n\treturn []string{\"health\", \"metrics\"}\n}\n")
		writeRepoFile(t, sliceBDir, ".hatchery/demo/run.sh", "#!/bin/sh\nmkdir -p .hatchery/demo/assets\nprintf '# Demo\\n![ok](assets/ok.png)\\n' > .hatchery/demo/demo.md\nprintf 'png' > .hatchery/demo/assets/ok.png\n")
		runTestShell(t, sliceBDir, excludeHatcheryDirLine()+" && git add pkg/routes.go && git commit -m 'feat(SAC-475): metrics route' && git push -u origin hatchery/sac-475")
		origPRSHA := strings.TrimSpace(runTestShell(t, sliceBDir, "git rev-parse HEAD"))

		// Sibling Slice A lands a conflicting edit to pkg/routes.go on origin/main.
		runTestShell(t, tmp, "git clone --branch main "+shellQuote(bareDir)+" "+shellQuote(sliceADir))
		writeRepoFile(t, sliceADir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string {\n\treturn []string{\"health\", \"epic\"}\n}\n")
		runTestShell(t, sliceADir, "git add -A && git commit -m 'feat(SAC-474): epic route' && git push origin main")
		mainSHA := strings.TrimSpace(runTestShell(t, sliceADir, "git rev-parse HEAD"))

		// 1. buildMergeBaseIntoBranchCommand detects conflict and lists pkg/routes.go while preserving .hatchery/.
		syncOut := runTestShell(t, sliceBDir, buildMergeBaseIntoBranchCommand("main", "hatchery/sac-475", "Hatchery Bot", "bot@example.com"))
		parsed := parseMergeSyncOutcome(syncOut)
		if parsed.status != mergeStatusConflict || !slices.Equal(parsed.conflictFiles, []string{"pkg/routes.go"}) {
			t.Fatalf("expected conflict on pkg/routes.go, got outcome=%+v raw=%s", parsed, syncOut)
		}

		// 2. Attempting push while unmerged or with leftover conflict markers fails closed.
		failOut := runExpectFailure(t, sliceBDir, buildPushMergedCodeBranchCommand("main", "hatchery/sac-475", "SAC-475", parsed.conflictFiles))
		if !strings.Contains(failOut, "unresolved merge conflict paths remain") {
			t.Fatalf("expected unresolved conflict paths failure, got:\n%s", failOut)
		}
		runTestShell(t, sliceBDir, "git add pkg/routes.go")
		markerFail := runExpectFailure(t, sliceBDir, buildPushMergedCodeBranchCommand("main", "hatchery/sac-475", "SAC-475", parsed.conflictFiles))
		if !strings.Contains(markerFail, "unresolved git conflict markers remain") {
			t.Fatalf("expected leftover conflict marker guard failure, got:\n%s", markerFail)
		}

		// 3. Agent resolves conflict integrating both routes and stages it; push command commits and pushes cleanly without force-push.
		writeRepoFile(t, sliceBDir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string {\n\treturn []string{\"health\", \"epic\", \"metrics\"}\n}\n")
		runTestShell(t, sliceBDir, "git add pkg/routes.go")
		pushOut := runTestShell(t, sliceBDir, buildPushMergedCodeBranchCommand("main", "hatchery/sac-475", "SAC-475", parsed.conflictFiles))
		mergedSHA := parseHeadSHA(pushOut)
		if mergedSHA == "" || mergedSHA == origPRSHA {
			t.Fatalf("expected new merged HEAD_SHA, got %q (out=%s)", mergedSHA, pushOut)
		}
		// Both origPRSHA and mainSHA must be ancestors of mergedSHA (history preserved!).
		runTestShell(t, sliceBDir, fmt.Sprintf("git merge-base --is-ancestor %s %s && git merge-base --is-ancestor %s %s",
			shellQuote(origPRSHA), shellQuote(mergedSHA), shellQuote(mainSHA), shellQuote(mergedSHA)))

		// 4. Post-merge demo replay runs preserved .hatchery/demo/run.sh and emits DEMO_REPLAYED=true.
		demoOut := runTestShell(t, sliceBDir, buildPostMergeDemoReplayCommand())
		if !parseBoolMarker(demoOut, postMergeDemoReplayedMarker) {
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
		runTestShell(t, bareDir, "git init --bare --initial-branch=main")
		runTestShell(t, seedDir, "git init --initial-branch=main && git remote add origin "+shellQuote(bareDir))
		writeRepoFile(t, seedDir, "README.md", "# Repo\n")
		runTestShell(t, seedDir, "git add -A && git commit -m 'init' && git push -u origin main")

		// Proposal branch adds allowed proposal.md + Markdown setext '=======' heading.
		runTestShell(t, tmp, "git clone --branch main "+shellQuote(bareDir)+" "+shellQuote(propDir))
		runTestShell(t, propDir, "git checkout -B hatchery/sac-475-proposal")
		writeRepoFile(t, propDir, "openspec/changes/sac-475/proposal.md", "Proposal Title\n=======\n\nBody.\n")
		runTestShell(t, propDir, "git add -A && git commit -m 'docs: proposal' && git push -u origin hatchery/sac-475-proposal")

		// Sibling lands pkg/feature.go on origin/main.
		runTestShell(t, tmp, "git clone --branch main "+shellQuote(bareDir)+" "+shellQuote(mainDir))
		writeRepoFile(t, mainDir, "pkg/feature.go", "package pkg\n")
		runTestShell(t, mainDir, "git add -A && git commit -m 'feat: sibling' && git push origin main")

		allowed := []string{"openspec/config.yaml", "openspec/changes/sac-475/proposal.md", "openspec/changes/sac-475/.openspec.yaml"}
		syncOut := runTestShell(t, propDir, buildMergeBaseIntoBranchCommand("main", "hatchery/sac-475-proposal", "", ""))
		if parseMergeSyncOutcome(syncOut).status != mergeStatusClean {
			t.Fatalf("expected clean merge, got:\n%s", syncOut)
		}
		// Clean push succeeds even though origin/main added pkg/feature.go and proposal.md contains '======='.
		runTestShell(t, propDir, buildPushMergedArtifactBranchCommand("main", "hatchery/sac-475-proposal", "SAC-475", allowed))

		// If the branch modifies a disallowed path, buildPushMergedArtifactBranchCommand rejects it before pushing.
		writeRepoFile(t, propDir, "pkg/sneaky.go", "package pkg\n")
		disallowedOut := runExpectFailure(t, propDir, buildPushMergedArtifactBranchCommand("main", "hatchery/sac-475-proposal", "SAC-475", allowed))
		if !strings.Contains(disallowedOut, "disallowed path modified") {
			t.Fatalf("expected disallowed path failure, got:\n%s", disallowedOut)
		}
	})
}

type ciSpyForgeProvider struct {
	*fakeForgeProvider
	observedSHAs *[]string
}

func (s *ciSpyForgeProvider) GetCIStatus(ctx context.Context, repo, sha string) (forge.CIStatus, error) {
	if s.observedSHAs != nil {
		*s.observedSHAs = append(*s.observedSHAs, sha)
	}
	return s.fakeForgeProvider.GetCIStatus(ctx, repo, sha)
}

func TestMergeApprovedPR_AllErrorBranchesAndEdgeCases(t *testing.T) {
	t.Run("artifact PR error branches: non-conflict, nil sandbox, sync/resolve/push errors, 2nd non-conflict, exhausted retries", func(t *testing.T) {
		newProposalState := func() (devFlowState, artifactStageConfig) {
			st := devFlowState{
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
		fg403 := &fakeForgeProvider{mergeErr: errors.New("HTTP 403: forbidden")}
		lin := &fakeLinearClient{moveErr: errors.New("linear offline")}
		if err := mergeApprovedArtifactPRWithAutoRebase(&fakeDurableContext{}, devFlowRuntime{linear: lin}, devFlowInput{}, fg403, &st, cfg, 60); err == nil {
			t.Fatal("expected HTTP 403 error")
		}

		// 2. Nil sandbox on conflict.
		st, cfg = newProposalState()
		fg409 := &fakeForgeProvider{mergeErr: errors.New("HTTP 409: conflict")}
		if err := mergeApprovedArtifactPRWithAutoRebase(&fakeDurableContext{}, devFlowRuntime{}, devFlowInput{}, fg409, &st, cfg, 60); err == nil || !strings.Contains(err.Error(), "sandbox runner is not configured") {
			t.Fatalf("expected nil sandbox error, got %v", err)
		}

		// 3. merge-sync failure, resolve-conflict failure, push-merge failure.
		for _, failStage := range []string{"merge-sync-proposal", "resolve-conflict", "push-merge-proposal"} {
			st, cfg = newProposalState()
			sb := &fakeSandboxRunner{
				runFn: func(call recordedSandboxCall) (microvm.Result, error) {
					if call.stage == failStage {
						return microvm.Result{ID: "job-fail", State: "failed"}, errors.New(failStage + " boom")
					}
					if call.stage == "merge-sync-proposal" {
						return microvm.Result{
							ID:     "job-sync",
							State:  "completed",
							Stdout: "MERGE_STATUS=conflict\nCONFLICT_FILES_BEGIN\n\nopenspec/config.yaml\nCONFLICT_FILES_END\n",
						}, nil
					}
					return microvm.Result{
						ID:     "job-ok",
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "resolved"}),
					}, nil
				},
			}
			rt := devFlowRuntime{sandbox: sb, linear: &fakeLinearClient{}}
			err := mergeApprovedArtifactPRWithAutoRebase(&fakeDurableContext{}, rt, devFlowInput{IssueID: "SAC-475"}, &fakeForgeProvider{mergeErr: errors.New("HTTP 409: conflict")}, &st, cfg, 60)
			if err == nil || !strings.Contains(err.Error(), failStage+" boom") {
				t.Fatalf("failStage %s: got err=%v", failStage, err)
			}
		}

		// 4. 2nd MergePR returns non-conflict error -> exits loop immediately without 2nd rebase.
		st, cfg = newProposalState()
		fg2nd404 := &fakeForgeProvider{
			mergeErrs: []error{
				errors.New("HTTP 409: conflict"),
				errors.New("HTTP 404: not found"),
			},
		}
		sbClean := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{ID: "job-" + call.stage, State: "completed", Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=a\nHEAD_SHA=b\n"}, nil
			},
		}
		err := mergeApprovedArtifactPRWithAutoRebase(&fakeDurableContext{}, devFlowRuntime{sandbox: sbClean, linear: &fakeLinearClient{}}, devFlowInput{}, fg2nd404, &st, cfg, 60)
		if err == nil || !strings.Contains(err.Error(), "HTTP 404") || fg2nd404.mergeCalls != 2 {
			t.Fatalf("expected immediate exit on 2nd non-conflict error, calls=%d err=%v", fg2nd404.mergeCalls, err)
		}

		// 5. Exhausted retries on artifact PR.
		st, cfg = newProposalState()
		fgAlways409 := &fakeForgeProvider{mergeErr: errors.New("HTTP 409: conflict")}
		err = mergeApprovedArtifactPRWithAutoRebase(&fakeDurableContext{}, devFlowRuntime{sandbox: sbClean, linear: &fakeLinearClient{}}, devFlowInput{}, fgAlways409, &st, cfg, 60)
		if err == nil || !strings.Contains(err.Error(), "after 2 auto-rebase attempt(s)") || fgAlways409.mergeCalls != 3 {
			t.Fatalf("expected 3 MergePR calls and exhausted retries error, calls=%d err=%v", fgAlways409.mergeCalls, err)
		}
	})

	t.Run("code PR error branches: missing macOS runner, alreadyUpToDate, sync/resolve/push/CI failures, post-CI demo refresh, and 2nd non-conflict", func(t *testing.T) {
		// 1. Missing macOS runner on conflict.
		macSt := devFlowState{IssueID: "SAC-475", Repo: "sachin/ios", CodeRunner: "macos", PRNumber: 70, Branch: "hatchery/sac-475"}
		if err := mergeApprovedCodePRWithAutoRebase(&fakeDurableContext{}, devFlowRuntime{}, devFlowInput{}, &fakeForgeProvider{mergeErr: errors.New("HTTP 409: conflict")}, &macSt); err == nil || !strings.Contains(err.Error(), "macos sandbox runner is not configured") {
			t.Fatalf("expected macos runner error, got %v", err)
		}

		// 2. alreadyUpToDate on Code PR + 2nd MergePR returns non-conflict 403.
		upSt := devFlowState{IssueID: "SAC-475", Repo: "sachin/r", PRNumber: 71, Branch: "hatchery/sac-475", WorkspaceJobID: "job-1"}
		fgUp403 := &fakeForgeProvider{
			mergeErrs: []error{errors.New("HTTP 405: please try again"), errors.New("HTTP 403: forbidden")},
		}
		sbUp := &fakeSandboxRunner{
			runFn: func(_ recordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{ID: "job-sync", State: "completed", Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=x\nHEAD_SHA=x\n"}, nil
			},
		}
		if err := mergeApprovedCodePRWithAutoRebase(&fakeDurableContext{}, devFlowRuntime{sandbox: sbUp, linear: &fakeLinearClient{}}, devFlowInput{}, fgUp403, &upSt); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
			t.Fatalf("expected HTTP 403 on 2nd attempt, got %v", err)
		}

		// 3. merge-sync-pr, resolve-conflict, and push-merge-pr failures.
		for _, failStage := range []string{"merge-sync-pr", "resolve-conflict", "push-merge-pr"} {
			st := devFlowState{IssueID: "SAC-475", Repo: "sachin/r", PRNumber: 72, Branch: "hatchery/sac-475", WorkspaceJobID: "job-1"}
			sb := &fakeSandboxRunner{
				runFn: func(call recordedSandboxCall) (microvm.Result, error) {
					if call.stage == failStage {
						return microvm.Result{ID: "job-fail", State: "failed"}, errors.New(failStage + " boom")
					}
					if call.stage == "merge-sync-pr" {
						return microvm.Result{
							ID:     "job-sync",
							State:  "completed",
							Stdout: "MERGE_STATUS=conflict\nCONFLICT_FILES_BEGIN\nmain.go\nCONFLICT_FILES_END\n",
						}, nil
					}
					return microvm.Result{
						ID:     "job-ok",
						State:  "completed",
						Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"}),
					}, nil
				},
			}
			err := mergeApprovedCodePRWithAutoRebase(&fakeDurableContext{}, devFlowRuntime{sandbox: sb, linear: &fakeLinearClient{}}, devFlowInput{}, &fakeForgeProvider{mergeErr: errors.New("HTTP 409: conflict")}, &st)
			if err == nil || !strings.Contains(err.Error(), failStage+" boom") {
				t.Fatalf("failStage %s: got err=%v", failStage, err)
			}
		}

		// 4. Post-rebase CI failure fails closed and escalates once to Needs Human; post-rebase CI fix refreshes demo and succeeds.
		ciFailSt := devFlowState{IssueID: "SAC-475", Repo: "sachin/r", ChangeID: "sac-475", PRNumber: 73, Branch: "hatchery/sac-475", WorkspaceJobID: "job-1"}
		sbCIFail := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "merge-sync-pr":
					return microvm.Result{ID: "job-sync", State: "completed", Stdout: "MERGE_STATUS=clean\nBEFORE_SHA=a\nHEAD_SHA=b\n"}, nil
				case "push-merge-pr":
					return microvm.Result{ID: "job-push", State: "completed", Stdout: "HEAD_SHA=b\n"}, nil
				case "demo-run":
					return microvm.Result{ID: "job-demo", State: "completed", Stdout: "DEMO_SKIPPED=true\n"}, nil
				case "fix-ci":
					return microvm.Result{ID: "job-fix", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "attempted fix"})}, nil
				case "push-ci-fix":
					return microvm.Result{ID: "job-fix-push", State: "completed", Stdout: "HEAD_SHA=c\n"}, nil
				default:
					return microvm.Result{ID: "job-other", State: "completed"}, nil
				}
			},
		}
		fgCIFail := &fakeForgeProvider{
			mergeErrs:   []error{errors.New("HTTP 409: conflict")},
			ciResponses: []forge.CIStatus{{State: forge.CIStateFailure, Summary: "lint red"}},
		}
		linCIFail := &fakeLinearClient{}
		err := mergeApprovedCodePRWithAutoRebase(&fakeDurableContext{}, devFlowRuntime{
			sandbox: sbCIFail,
			linear:  linCIFail,
			prompts: mustTestPrompts(t),
			forge:   func(_, _ string) (forge.Provider, error) { return fgCIFail, nil },
		}, devFlowInput{IssueID: "SAC-475", MaxCICycles: 1, WaitForHuman: true}, fgCIFail, &ciFailSt)
		if err == nil || !strings.Contains(err.Error(), "post-rebase CI verification failed") {
			t.Fatalf("expected post-rebase CI verification failure, got %v", err)
		}
		if len(linCIFail.moves) != 1 || linCIFail.moves[0].state != "Needs Human" {
			t.Fatalf("expected single Needs Human escalation on post-rebase CI failure, got %+v", linCIFail.moves)
		}

		// 5. Post-rebase CI fails on cycle 1, fix-ci advances SHA, cycle 2 passes, refreshDemoAfterCIFix runs, and MergePR succeeds.
		ciFixSt := devFlowState{IssueID: "SAC-475", Repo: "sachin/r", ChangeID: "sac-475", PRNumber: 74, Branch: "hatchery/sac-475", WorkspaceJobID: "job-1"}
		fgCIFix := &fakeForgeProvider{
			mergeErrs: []error{errors.New("HTTP 409: conflict"), nil},
			ciResponses: []forge.CIStatus{
				{State: forge.CIStateFailure, Summary: "test failed after merge"},
				{State: forge.CIStateSuccess, Summary: "all green"},
			},
		}
		if err := mergeApprovedCodePRWithAutoRebase(&fakeDurableContext{}, devFlowRuntime{
			sandbox: sbCIFail,
			linear:  &fakeLinearClient{},
			prompts: mustTestPrompts(t),
			forge:   func(_, _ string) (forge.Provider, error) { return fgCIFix, nil },
		}, devFlowInput{IssueID: "SAC-475", MaxCICycles: 2}, fgCIFix, &ciFixSt); err != nil {
			t.Fatalf("expected recovery after post-rebase CI fix, got %v", err)
		}
		if !slices.Contains(ciFixSt.Trace, "demo-refresh:ci") {
			t.Fatalf("expected demo-refresh:ci in trace after post-rebase CI fix: %v", ciFixSt.Trace)
		}
	})
}
