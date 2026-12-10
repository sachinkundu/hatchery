package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
)

func TestProposeAndDesignPRVisualBundlePublishing(t *testing.T) {
	proposalBundle := buildTestDemoBundleB64(t, map[string][]byte{
		"walkthrough.md": []byte(strings.Join([]string{
			"## Proposal Visual Directions",
			"![Direction A](.hatchery/design/proposal/assets/explore-a.png)",
			"![Direction B](assets/explore-b.png)",
			"![Sheet Preview](assets/explore-motion.webp)",
			"Reference: [Things 3](https://mobbin.com/screens/things-ios)",
		}, "\n\n")),
		"assets/explore-a.png":       []byte("png-a"),
		"assets/explore-b.png":       []byte("png-b"),
		"assets/explore-motion.webp": []byte("webp-explore"),
	})
	designBundle := buildTestDemoBundleB64(t, map[string][]byte{
		"walkthrough.md": []byte(strings.Join([]string{
			"## iOS Design States & Motion",
			"![Default & Empty](.hatchery/design/design/assets/states-grid.png)",
			"![Spring Sheet Transition](assets/sheet-spring-motion.webp)",
		}, "\n\n")),
		"assets/states-grid.png":          []byte("png-states"),
		"assets/sheet-spring-motion.webp": []byte("webp-spring"),
	})

	var pushProposalCmd, pushDesignCmd string
	var bundleResumeFrom []string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "openspec-bootstrap", "design-sync-base":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base111\n"}, nil
			case "propose":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Drafted proposal + mockups"})}, nil
			case "proposal-review":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Proposal mockups grounded in Mobbin"}`})}, nil
			case "push-proposal":
				pushProposalCmd = call.req.Command
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=prop111\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "proposal-design-bundle":
				bundleResumeFrom = append(bundleResumeFrom, call.req.ResumeFrom)
				return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + proposalBundle + "\n"}, nil
			case "design":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Drafted design + motion spec"})}, nil
			case "design-review":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"All iOS states and spring motion verified"}`})}, nil
			case "push-design":
				pushDesignCmd = call.req.Command
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn111\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "design-design-bundle":
				bundleResumeFrom = append(bundleResumeFrom, call.req.ResumeFrom)
				return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + designBundle + "\n"}, nil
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
	in := devFlowInput{
		IssueID:       "SAC-409",
		Title:         "iOS Habit Card Redesign",
		Repo:          "sachin/hatchery-ios-test",
		GitProvider:   "forgejo",
		GitRemote:     "https://forgejo.local/sachin/hatchery-ios-test.git",
		BaseBranch:    "main",
		MaxPlanCycles: 1,
		WaitForHuman:  false,
	}
	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID:        "SAC-409",
			IssueURL:       "https://linear.app/sachin/issue/SAC-409",
			Title:          "iOS Habit Card Redesign",
			Repo:           "sachin/hatchery-ios-test",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-ios-test.git",
			BaseBranch:     "main",
			WorkspaceJobID: "job-intake-1",
		},
	}

	propState, err := handleProposeAndReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleProposeAndReview: %v", err)
	}
	ctx.parentState = propState
	designState, err := handleDesignAndReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleDesignAndReview: %v", err)
	}

	if !strings.Contains(pushProposalCmd, "if [ -s '.hatchery/design/proposal/walkthrough.md' ]; then printf 'HAS_VISUAL_BUNDLE=true\\n'; fi") {
		t.Errorf("push-proposal command missing visual bundle marker check:\n%s", pushProposalCmd)
	}
	if !strings.Contains(pushDesignCmd, "if [ -s '.hatchery/design/design/walkthrough.md' ]; then printf 'HAS_VISUAL_BUNDLE=true\\n'; fi") {
		t.Errorf("push-design command missing visual bundle marker check:\n%s", pushDesignCmd)
	}
	if !slices.Equal(bundleResumeFrom, []string{"job-push-proposal-1", "job-push-design-1"}) {
		t.Fatalf("visual bundle ResumeFrom = %v, want [job-push-proposal-1 job-push-design-1]", bundleResumeFrom)
	}
	if !slices.Contains(propState.Trace, "proposal-pr:visuals-published") {
		t.Fatalf("proposal trace missing proposal-pr:visuals-published: %v", propState.Trace)
	}
	if !slices.Contains(designState.Trace, "design-pr:visuals-published") {
		t.Fatalf("design trace missing design-pr:visuals-published: %v", designState.Trace)
	}
	if len(fg.uploadedAttachments) != 2 || len(fg.updatedPRBodies) != 2 {
		t.Fatalf("expected 2 attachment uploads and 2 PR body updates, got uploads=%d bodies=%d", len(fg.uploadedAttachments), len(fg.updatedPRBodies))
	}

	// Verify Proposal PR body has inline PNG + inline animated WebP + Mobbin URL + reviewer summary.
	propBody := fg.updatedPRBodies[0]
	for _, want := range []string{
		"OpenSpec **Proposal**",
		"## Proposal Visual Directions",
		"![Direction A](https://forgejo.local/attachments/explore-a.png)",
		"![Direction B](https://forgejo.local/attachments/explore-b.png)",
		"![Sheet Preview](https://forgejo.local/attachments/explore-motion.webp)",
		"[Things 3](https://mobbin.com/screens/things-ios)",
		"### Proposal Reviewer (approve)",
	} {
		if !strings.Contains(propBody, want) {
			t.Errorf("proposal PR body missing %q:\n%s", want, propBody)
		}
	}

	// Verify Design PR body has inline PNG + inline animated WebP + Proposal PR backlink.
	designBody := fg.updatedPRBodies[1]
	for _, want := range []string{
		"OpenSpec **Design**",
		"Proposal PR: " + propState.ProposalPRURL,
		"## iOS Design States & Motion",
		"![Default & Empty](https://forgejo.local/attachments/states-grid.png)",
		"![Spring Sheet Transition](https://forgejo.local/attachments/sheet-spring-motion.webp)",
		"### Design Reviewer (approve)",
	} {
		if !strings.Contains(designBody, want) {
			t.Errorf("design PR body missing %q:\n%s", want, designBody)
		}
	}
}

func TestArtifactPRFeedbackRoundRefreshesVisualBundle(t *testing.T) {
	bundleV1 := buildTestDemoBundleB64(t, map[string][]byte{
		"walkthrough.md":        []byte("## Design v1\n\n![States v1](assets/states-v1.png)\n\n![Motion v1](assets/motion-v1.webp)\n"),
		"assets/states-v1.png":  []byte("png-v1"),
		"assets/motion-v1.webp": []byte("webp-v1"),
	})
	bundleV2 := buildTestDemoBundleB64(t, map[string][]byte{
		"walkthrough.md":        []byte("## Design v2\n\n![States v2](assets/states-v2.png)\n\n![Motion v2](assets/motion-v2.webp)\n"),
		"assets/states-v2.png":  []byte("png-v2"),
		"assets/motion-v2.webp": []byte("webp-v2"),
	})

	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	fg := &fakeForgeProvider{
		prResp: forge.PullRequest{
			Number:  51,
			HTMLURL: "https://forgejo.local/sachin/hatchery-ios-test/pulls/51",
			State:   "open",
		},
		activitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{Number: 51, State: "open", HeadSHA: "sha-v1"},
				Reviews: []forge.PRReview{
					{ID: 1, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Tighten spring damping", SubmittedAt: t0},
				},
			},
			{
				PR: forge.PullRequest{Number: 51, State: "open", HeadSHA: "sha-v2"},
				Reviews: []forge.PRReview{
					{ID: 1, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Tighten spring damping", SubmittedAt: t0},
					{ID: 2, Author: "sachin", State: forge.ReviewStateApproved, Body: "Looks crisp!", SubmittedAt: t0.Add(time.Minute)},
				},
			},
		},
	}

	var bundleCycles []int
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "design-sync-base":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base1\n"}, nil
			case "design":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("Design v%d", call.cycle)})}, nil
			case "design-review":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Looks good"}`})}, nil
			case "push-design":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-v1\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "push-design-feedback":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-v2\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "design-design-bundle":
				bundleCycles = append(bundleCycles, call.cycle)
				if call.cycle == 1 {
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + bundleV1 + "\n"}, nil
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + bundleV2 + "\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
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
			IssueID:        "SAC-409",
			Title:          "Spring feedback loop",
			Repo:           "sachin/hatchery-ios-test",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-ios-test.git",
			BaseBranch:     "main",
			ProposalPRURL:  "https://forgejo.local/sachin/hatchery-ios-test/pulls/50",
			WorkspaceJobID: "job-prop-1",
		},
	}

	state, err := handleDesignAndReview(ctx, devFlowInput{
		IssueID:       "SAC-409",
		BotUsername:   "hatchery-bot",
		WaitForHuman:  true,
		MaxPlanCycles: 1,
	}, nil, rt)
	if err != nil {
		t.Fatalf("handleDesignAndReview: %v", err)
	}
	if !slices.Equal(bundleCycles, []int{1, 2}) {
		t.Fatalf("design-design-bundle cycles = %v, want [1 2]", bundleCycles)
	}
	if len(fg.uploadedAttachments) != 2 || len(fg.updatedPRBodies) != 2 {
		t.Fatalf("expected 2 attachment replacements and 2 PR body updates, got uploads=%d bodies=%d", len(fg.uploadedAttachments), len(fg.updatedPRBodies))
	}
	if !strings.Contains(fg.updatedPRBodies[0], "![Motion v1](https://forgejo.local/attachments/motion-v1.webp)") {
		t.Fatalf("v1 PR body missing inline webp:\n%s", fg.updatedPRBodies[0])
	}
	if !strings.Contains(fg.updatedPRBodies[1], "## Design v2") ||
		!strings.Contains(fg.updatedPRBodies[1], "![States v2](https://forgejo.local/attachments/states-v2.png)") ||
		!strings.Contains(fg.updatedPRBodies[1], "![Motion v2](https://forgejo.local/attachments/motion-v2.webp)") {
		t.Fatalf("v2 PR body not refreshed:\n%s", fg.updatedPRBodies[1])
	}
	if len(fg.prComments) != 1 || !strings.Contains(fg.prComments[0], "visual mockups in the PR description have been refreshed") {
		t.Fatalf("expected refreshed mockups note in feedback reply comment, got %+v", fg.prComments)
	}
	if !slices.Equal(fg.mergedPRs, []int{51}) || state.DesignFeedbackCycles != 1 {
		t.Fatalf("expected PR #51 merged after 1 feedback round, got merged=%v cycles=%d", fg.mergedPRs, state.DesignFeedbackCycles)
	}
}

func TestArtifactPRVisualBundle_UnsupportedAttachmentsFallback(t *testing.T) {
	proposalBundle := buildTestDemoBundleB64(t, map[string][]byte{
		"walkthrough.md":   []byte("## Visual Options\n\n![Option A](.hatchery/design/proposal/assets/opt-a.png)\n\nReference: [Linear iOS](https://mobbin.com/screens/linear)\n"),
		"assets/opt-a.png": []byte("png-opt-a"),
	})

	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "openspec-bootstrap":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "propose":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Proposal"})}, nil
			case "proposal-review":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
			case "push-proposal":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=gh111\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "proposal-design-bundle":
				return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + proposalBundle + "\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	fg := &fakeForgeProvider{replaceAttachErr: forge.ErrAttachmentsUnsupported}
	rt := devFlowRuntime{
		sandbox: sb,
		linear:  &fakeLinearClient{},
		prompts: mustTestPrompts(t),
		forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	ctx := &fakeDurableContext{
		parentState: devFlowState{
			IssueID:        "SAC-409",
			Title:          "GitHub graceful fallback",
			Repo:           "acme/ios-app",
			GitProvider:    "github",
			GitRemote:      "https://github.com/acme/ios-app.git",
			BaseBranch:     "main",
			WorkspaceJobID: "job-intake-1",
		},
	}

	state, err := handleProposeAndReview(ctx, devFlowInput{
		IssueID:       "SAC-409",
		MaxPlanCycles: 1,
		WaitForHuman:  false,
	}, nil, rt)
	if err != nil {
		t.Fatalf("handleProposeAndReview(github): %v", err)
	}
	if len(fg.updatedPRBodies) != 1 {
		t.Fatalf("expected 1 PR body update, got %d", len(fg.updatedPRBodies))
	}
	body := fg.updatedPRBodies[0]
	if strings.Contains(body, ".hatchery/design/proposal/assets/opt-a.png") {
		t.Fatalf("unresolved local path should be stripped from GitHub PR body:\n%s", body)
	}
	if !strings.Contains(body, "binary attachments unsupported") || !strings.Contains(body, "[Linear iOS](https://mobbin.com/screens/linear)") {
		t.Fatalf("expected graceful fallback notice and preserved external URL:\n%s", body)
	}
	if !slices.Contains(state.Trace, "proposal-pr:visuals-published") {
		t.Fatalf("expected proposal-pr:visuals-published in trace: %v", state.Trace)
	}
}

func TestArtifactPRZeroOverheadNoOpWhenNoDesignBundle(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
	fg := &fakeForgeProvider{
		prResp: forge.PullRequest{
			Number:  61,
			HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/61",
			State:   "open",
		},
		activitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{Number: 61, State: "open", HeadSHA: "sha-1"},
				Reviews: []forge.PRReview{
					{ID: 1, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Clarify API error codes", SubmittedAt: t0},
				},
			},
			{
				PR: forge.PullRequest{Number: 61, State: "open", HeadSHA: "sha-2"},
				Reviews: []forge.PRReview{
					{ID: 1, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Clarify API error codes", SubmittedAt: t0},
					{ID: 2, Author: "sachin", State: forge.ReviewStateApproved, Body: "LGTM", SubmittedAt: t0.Add(time.Minute)},
				},
			},
		},
	}

	var stages []string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.stage)
			id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
			switch call.stage {
			case "openspec-bootstrap":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "propose":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Backend proposal"})}, nil
			case "proposal-review":
				return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clear backend proposal"}`})}, nil
			case "push-proposal":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-1\n"}, nil
			case "push-proposal-feedback":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-2\n"}, nil
			default:
				t.Fatalf("unexpected extra sandbox step %q when no visual bundle exists", call.stage)
				return microvm.Result{}, nil
			}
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
			IssueID:        "SAC-409",
			Title:          "Backend Go service slice",
			Repo:           "sachin/hatchery-test",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
			BaseBranch:     "main",
			WorkspaceJobID: "job-intake-1",
		},
	}

	state, err := handleProposeAndReview(ctx, devFlowInput{
		IssueID:       "SAC-409",
		BotUsername:   "hatchery-bot",
		WaitForHuman:  true,
		MaxPlanCycles: 1,
	}, nil, rt)
	if err != nil {
		t.Fatalf("handleProposeAndReview(no visuals): %v", err)
	}

	wantStages := []string{
		"openspec-bootstrap",
		"propose",
		"proposal-review",
		"push-proposal",
		"propose",
		"proposal-review",
		"push-proposal-feedback",
	}
	if !slices.Equal(stages, wantStages) {
		t.Fatalf("sandbox stages = %v, want %v", stages, wantStages)
	}
	if len(fg.uploadedAttachments) != 0 || len(fg.updatedPRBodies) != 0 {
		t.Fatalf("expected zero attachment uploads and zero PR body updates, got uploads=%d bodies=%d", len(fg.uploadedAttachments), len(fg.updatedPRBodies))
	}
	if slices.Contains(state.Trace, "proposal-pr:visuals-published") {
		t.Fatalf("trace should not contain visuals-published: %v", state.Trace)
	}
}

func TestDesignApprovalSnapshotsApprovedBundle_AutoApproveAndHumanApprove(t *testing.T) {
	iosUIDesign := linear.UIDesignConfig{
		Enabled:          true,
		Platform:         "ios",
		Provider:         "mobbin",
		DesignSystemPath: "docs/design-system.md",
	}

	t.Run("auto-approve snapshots design bundle and skips proposal", func(t *testing.T) {
		propRawBundle := buildTestDemoBundleB64(t, map[string][]byte{
			"walkthrough.md":   []byte("## Proposal\n\n![Dir A](assets/dir-a.png)\n"),
			"assets/dir-a.png": []byte("png-dir-a"),
		})
		// Include an ignored traversal entry and non-media file in raw VM output to confirm
		// snapshotApprovedDesignBundle re-packs ONLY clean validated entries.
		designRawBundle := buildTestDemoBundleB64(t, map[string][]byte{
			"walkthrough.md":                  []byte("## Approved Design\n\n![States](assets/states-grid.png)\n\n![Spring](assets/sheet-spring-motion.webp)\n"),
			"assets/states-grid.png":          []byte("png-approved-states"),
			"assets/sheet-spring-motion.webp": []byte("webp-approved-spring"),
			"../escape.png":                   []byte("ignored-escape"),
			"assets/scratch.txt":              []byte("ignored-text"),
		})

		var stages []string
		var snapshotResumeFrom string
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.stage)
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "openspec-bootstrap", "design-sync-base":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base111\n"}, nil
				case "propose", "design":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
				case "proposal-review", "design-review":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-proposal":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=prop1\nHAS_VISUAL_BUNDLE=true\n"}, nil
				case "proposal-design-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + propRawBundle + "\n"}, nil
				case "push-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn1\nHAS_VISUAL_BUNDLE=true\n"}, nil
				case "design-design-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + designRawBundle + "\n"}, nil
				case "snapshot-approved-design":
					snapshotResumeFrom = call.req.ResumeFrom
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + designRawBundle + "\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := devFlowRuntime{
			sandbox: sb,
			linear:  &fakeLinearClient{},
			prompts: mustTestPrompts(t),
			forge:   func(_, _ string) (forge.Provider, error) { return &fakeForgeProvider{}, nil },
		}
		in := devFlowInput{
			IssueID:       "SAC-412",
			Title:         "iOS Approved Design Handoff",
			Repo:          "sachin/hatchery-ios-test",
			GitProvider:   "forgejo",
			GitRemote:     "https://forgejo.local/sachin/hatchery-ios-test.git",
			BaseBranch:    "main",
			MaxPlanCycles: 1,
			WaitForHuman:  false,
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:        "SAC-412",
				Title:          "iOS Approved Design Handoff",
				Repo:           "sachin/hatchery-ios-test",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-ios-test.git",
				BaseBranch:     "main",
				UIDesign:       iosUIDesign,
				WorkspaceJobID: "job-intake-1",
			},
		}

		propState, err := handleProposeAndReview(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("handleProposeAndReview: %v", err)
		}
		if propState.HasApprovedDesignMockups || propState.ApprovedDesignBundleB64 != "" {
			t.Fatalf("proposal approval must not snapshot design mockups: has=%v len=%d", propState.HasApprovedDesignMockups, len(propState.ApprovedDesignBundleB64))
		}
		if slices.Contains(stages, "snapshot-approved-design") {
			t.Fatalf("snapshot-approved-design should not run during propose-and-review: %v", stages)
		}

		ctx.parentState = propState
		designState, err := handleDesignAndReview(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("handleDesignAndReview: %v", err)
		}
		if !designState.HasApprovedDesignMockups || designState.ApprovedDesignBundleB64 == "" {
			t.Fatalf("expected approved design bundle saved on auto-approve: has=%v len=%d", designState.HasApprovedDesignMockups, len(designState.ApprovedDesignBundleB64))
		}
		if !slices.Contains(designState.Trace, "design:approved-bundle-saved") {
			t.Fatalf("trace missing design:approved-bundle-saved: %v", designState.Trace)
		}
		if snapshotResumeFrom != "job-design-design-bundle-1" {
			t.Fatalf("snapshot ResumeFrom = %q, want job-design-design-bundle-1", snapshotResumeFrom)
		}
		if err := validateApprovedDesignArchive(designState.ApprovedDesignBundleB64, designWalkthroughFile); err != nil {
			t.Fatalf("re-encoded approved bundle failed strict validation: %v", err)
		}
		unpacked, err := unpackVisualBundle(designState.ApprovedDesignBundleB64, designWalkthroughFile)
		if err != nil {
			t.Fatalf("unpackVisualBundle(saved): %v", err)
		}
		if !strings.Contains(unpacked.DemoMarkdown, "## Approved Design") || len(unpacked.Assets) != 2 {
			t.Fatalf("unexpected unpacked approved bundle: md=%q assets=%d", unpacked.DemoMarkdown, len(unpacked.Assets))
		}
		if unpacked.Assets[0].Name != "sheet-spring-motion.webp" || unpacked.Assets[1].Name != "states-grid.png" {
			t.Fatalf("expected deterministically sorted clean assets, got %+v", unpacked.Assets)
		}
	})

	t.Run("human PR approval after feedback captures latest revised bundle", func(t *testing.T) {
		bundleV1 := buildTestDemoBundleB64(t, map[string][]byte{
			"walkthrough.md": []byte("## Design v1\n\n![v1](assets/v1.png)\n"),
			"assets/v1.png":  []byte("png-v1"),
		})
		bundleV2 := buildTestDemoBundleB64(t, map[string][]byte{
			"walkthrough.md":        []byte("## Design v2 Approved\n\n![v2](assets/v2.png)\n\n![Motion v2](assets/v2-motion.webp)\n"),
			"assets/v2.png":         []byte("png-v2"),
			"assets/v2-motion.webp": []byte("webp-v2"),
		})

		t0 := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
		fg := &fakeForgeProvider{
			prResp: forge.PullRequest{
				Number:  72,
				HTMLURL: "https://forgejo.local/sachin/hatchery-ios-test/pulls/72",
				State:   "open",
			},
			activitySteps: []forge.PRActivity{
				{
					PR: forge.PullRequest{Number: 72, State: "open", HeadSHA: "sha-v1"},
					Reviews: []forge.PRReview{
						{ID: 1, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Use calmer spring curve", SubmittedAt: t0},
					},
				},
				{
					PR: forge.PullRequest{Number: 72, State: "open", HeadSHA: "sha-v2"},
					Reviews: []forge.PRReview{
						{ID: 1, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Use calmer spring curve", SubmittedAt: t0},
						{ID: 2, Author: "sachin", State: forge.ReviewStateApproved, Body: "Ship it!", SubmittedAt: t0.Add(time.Minute)},
					},
				},
			},
		}

		var snapshotResumeFrom string
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "design-sync-base":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base\n"}, nil
				case "design":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "design"})}, nil
				case "design-review":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-v1\nHAS_VISUAL_BUNDLE=true\n"}, nil
				case "push-design-feedback":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-v2\nHAS_VISUAL_BUNDLE=true\n"}, nil
				case "design-design-bundle":
					if call.cycle == 1 {
						return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + bundleV1 + "\n"}, nil
					}
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + bundleV2 + "\n"}, nil
				case "snapshot-approved-design":
					snapshotResumeFrom = call.req.ResumeFrom
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + bundleV2 + "\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.stage)
					return microvm.Result{}, nil
				}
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
				IssueID:        "SAC-412",
				Title:          "Human-approved iOS design",
				Repo:           "sachin/hatchery-ios-test",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-ios-test.git",
				BaseBranch:     "main",
				UIDesign:       iosUIDesign,
				WorkspaceJobID: "job-prop-1",
			},
		}

		state, err := handleDesignAndReview(ctx, devFlowInput{
			IssueID:       "SAC-412",
			BotUsername:   "hatchery-bot",
			WaitForHuman:  true,
			MaxPlanCycles: 1,
		}, nil, rt)
		if err != nil {
			t.Fatalf("handleDesignAndReview: %v", err)
		}
		if !state.HasApprovedDesignMockups || state.ApprovedDesignBundleB64 == "" {
			t.Fatalf("expected approved design bundle saved on human approval: has=%v len=%d", state.HasApprovedDesignMockups, len(state.ApprovedDesignBundleB64))
		}
		if snapshotResumeFrom != "job-design-design-bundle-2" {
			t.Fatalf("snapshot ResumeFrom = %q, want job-design-design-bundle-2", snapshotResumeFrom)
		}
		if !slices.Contains(state.Trace, "design:approved-bundle-saved") {
			t.Fatalf("trace missing design:approved-bundle-saved: %v", state.Trace)
		}
		unpacked, err := unpackVisualBundle(state.ApprovedDesignBundleB64, designWalkthroughFile)
		if err != nil {
			t.Fatalf("unpackVisualBundle: %v", err)
		}
		if !strings.Contains(unpacked.DemoMarkdown, "## Design v2 Approved") || len(unpacked.Assets) != 2 {
			t.Fatalf("expected v2 approved bundle, got md=%q assets=%d", unpacked.DemoMarkdown, len(unpacked.Assets))
		}
	})

	t.Run("zero-overhead no-op on iOS ui_impact=false without published visuals", func(t *testing.T) {
		var stages []string
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.stage)
				id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "design-sync-base":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base\n"}, nil
				case "design":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "headless swiftdata migration"})}, nil
				case "design-review":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn-noui\n"}, nil
				default:
					t.Fatalf("unexpected extra stage %q on ui_impact=false iOS run", call.stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := devFlowRuntime{
			sandbox: sb,
			linear:  &fakeLinearClient{},
			prompts: mustTestPrompts(t),
			forge:   func(_, _ string) (forge.Provider, error) { return &fakeForgeProvider{}, nil },
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:        "SAC-412",
				Title:          "SwiftData schema migration",
				Repo:           "sachin/hatchery-ios-test",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-ios-test.git",
				BaseBranch:     "main",
				UIDesign:       iosUIDesign,
				WorkspaceJobID: "job-prop-1",
			},
		}

		state, err := handleDesignAndReview(ctx, devFlowInput{
			IssueID:       "SAC-412",
			MaxPlanCycles: 1,
			WaitForHuman:  false,
		}, nil, rt)
		if err != nil {
			t.Fatalf("handleDesignAndReview(ui_impact=false): %v", err)
		}
		if state.HasApprovedDesignMockups || state.ApprovedDesignBundleB64 != "" {
			t.Fatalf("expected no approved design bundle on ui_impact=false, got has=%v len=%d", state.HasApprovedDesignMockups, len(state.ApprovedDesignBundleB64))
		}
		if slices.Contains(state.Trace, "design:approved-bundle-saved") {
			t.Fatalf("trace should not contain design:approved-bundle-saved: %v", state.Trace)
		}
		wantStages := []string{"design-sync-base", "design", "design-review", "push-design"}
		if !slices.Equal(stages, wantStages) {
			t.Fatalf("stages = %v, want %v", stages, wantStages)
		}
	})
}
