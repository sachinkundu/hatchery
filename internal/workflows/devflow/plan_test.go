package devflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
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
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "openspec-bootstrap", "design-sync-base":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base111\n"}, nil
			case "propose":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Drafted proposal + mockups"})}, nil
			case "proposal-review":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Proposal mockups grounded in Mobbin"}`})}, nil
			case "push-proposal":
				pushProposalCmd = call.Req.Command
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=prop111\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "proposal-design-bundle":
				bundleResumeFrom = append(bundleResumeFrom, call.Req.ResumeFrom)
				return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + proposalBundle + "\n"}, nil
			case "design":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Drafted design + motion spec"})}, nil
			case "design-review":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"All iOS states and spring motion verified"}`})}, nil
			case "push-design":
				pushDesignCmd = call.Req.Command
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn111\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "design-design-bundle":
				bundleResumeFrom = append(bundleResumeFrom, call.Req.ResumeFrom)
				return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + designBundle + "\n"}, nil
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
	in := workflowrt.DevFlowInput{
		IssueID:       "SAC-409",
		Title:         "iOS Habit Card Redesign",
		Repo:          "sachin/hatchery-ios-test",
		GitProvider:   "forgejo",
		GitRemote:     "https://forgejo.local/sachin/hatchery-ios-test.git",
		BaseBranch:    "main",
		MaxPlanCycles: 1,
		WaitForHuman:  false,
	}
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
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
	ctx.ParentState = propState
	designState, err := handleDesignAndReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleDesignAndReview: %v", err)
	}

	wantProposalCheck := fmt.Sprintf("if [ -s %s ]; then printf 'HAS_VISUAL_BUNDLE=true\\n'; fi", workflowrt.ScratchShellPath(workflowrt.ScratchSubpathDesign, "proposal", "walkthrough.md"))
	if !strings.Contains(pushProposalCmd, wantProposalCheck) {
		t.Errorf("push-proposal command missing visual bundle marker check:\n%s", pushProposalCmd)
	}
	wantDesignCheck := fmt.Sprintf("if [ -s %s ]; then printf 'HAS_VISUAL_BUNDLE=true\\n'; fi", workflowrt.ScratchShellPath(workflowrt.ScratchSubpathDesign, "design", "walkthrough.md"))
	if !strings.Contains(pushDesignCmd, wantDesignCheck) {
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
	if len(fg.UploadedAttachments) != 2 || len(fg.UpdatedPRBodies) != 2 {
		t.Fatalf("expected 2 attachment uploads and 2 PR body updates, got uploads=%d bodies=%d", len(fg.UploadedAttachments), len(fg.UpdatedPRBodies))
	}

	// Verify Proposal PR body has inline PNG + inline animated WebP + Mobbin URL + reviewer summary.
	propBody := fg.UpdatedPRBodies[0]
	for _, want := range []string{
		"OpenSpec **Proposal**",
		"## Proposal Visual Directions",
		"![Direction A](https://forgejo.local/attachments/explore-a.png)",
		"![Direction B](https://forgejo.local/attachments/explore-b.png)",
		"![Sheet Preview](https://forgejo.local/attachments/explore-motion.webp)",
		"[Things 3](https://mobbin.com/screens/things-ios)",
		"<summary>Automated proposal review: approved</summary>",
	} {
		if !strings.Contains(propBody, want) {
			t.Errorf("proposal PR body missing %q:\n%s", want, propBody)
		}
	}

	// Verify Design PR body has inline PNG + inline animated WebP + Proposal PR backlink.
	designBody := fg.UpdatedPRBodies[1]
	for _, want := range []string{
		"OpenSpec **Design**",
		"Proposal PR: " + propState.ProposalPRURL,
		"## iOS Design States & Motion",
		"![Default & Empty](https://forgejo.local/attachments/states-grid.png)",
		"![Spring Sheet Transition](https://forgejo.local/attachments/sheet-spring-motion.webp)",
		"<summary>Automated design review: approved</summary>",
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
	fg := &flowtest.FakeForgeProvider{
		PRResp: forge.PullRequest{
			Number:  51,
			HTMLURL: "https://forgejo.local/sachin/hatchery-ios-test/pulls/51",
			State:   "open",
		},
		ActivitySteps: []forge.PRActivity{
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
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "design-sync-base":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base1\n"}, nil
			case "design":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf("Design v%d", call.Cycle)})}, nil
			case "design-review":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Looks good"}`})}, nil
			case "push-design":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-v1\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "push-design-feedback":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-v2\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "design-design-bundle":
				bundleCycles = append(bundleCycles, call.Cycle)
				if call.Cycle == 1 {
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + bundleV1 + "\n"}, nil
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + bundleV2 + "\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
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
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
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

	state, err := handleDesignAndReview(ctx, workflowrt.DevFlowInput{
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
	if len(fg.UploadedAttachments) != 2 || len(fg.UpdatedPRBodies) != 2 {
		t.Fatalf("expected 2 attachment replacements and 2 PR body updates, got uploads=%d bodies=%d", len(fg.UploadedAttachments), len(fg.UpdatedPRBodies))
	}
	if !strings.Contains(fg.UpdatedPRBodies[0], "![Motion v1](https://forgejo.local/attachments/motion-v1.webp)") {
		t.Fatalf("v1 PR body missing inline webp:\n%s", fg.UpdatedPRBodies[0])
	}
	if !strings.Contains(fg.UpdatedPRBodies[1], "## Design v2") ||
		!strings.Contains(fg.UpdatedPRBodies[1], "![States v2](https://forgejo.local/attachments/states-v2.png)") ||
		!strings.Contains(fg.UpdatedPRBodies[1], "![Motion v2](https://forgejo.local/attachments/motion-v2.webp)") {
		t.Fatalf("v2 PR body not refreshed:\n%s", fg.UpdatedPRBodies[1])
	}
	if len(fg.PRComments) != 1 || !strings.Contains(fg.PRComments[0], "visual mockups in the PR description have been refreshed") {
		t.Fatalf("expected refreshed mockups note in feedback reply comment, got %+v", fg.PRComments)
	}
	if !slices.Equal(fg.MergedPRs, []int{51}) || state.DesignFeedbackCycles != 1 {
		t.Fatalf("expected PR #51 merged after 1 feedback round, got merged=%v cycles=%d", fg.MergedPRs, state.DesignFeedbackCycles)
	}
}

func TestArtifactPRVisualBundle_UnsupportedAttachmentsFallback(t *testing.T) {
	proposalBundle := buildTestDemoBundleB64(t, map[string][]byte{
		"walkthrough.md":   []byte("## Visual Options\n\n![Option A](.hatchery/design/proposal/assets/opt-a.png)\n\nReference: [Linear iOS](https://mobbin.com/screens/linear)\n"),
		"assets/opt-a.png": []byte("png-opt-a"),
	})

	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "openspec-bootstrap":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "propose":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Proposal"})}, nil
			case "proposal-review":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
			case "push-proposal":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=gh111\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "proposal-design-bundle":
				return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + proposalBundle + "\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	fg := &flowtest.FakeForgeProvider{ReplaceAttachErr: forge.ErrAttachmentsUnsupported}
	rt := workflowrt.Runtime{
		Sandbox: sb,
		Linear:  &flowtest.FakeLinearClient{},
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
			IssueID:        "SAC-409",
			Title:          "GitHub graceful fallback",
			Repo:           "acme/ios-app",
			GitProvider:    "github",
			GitRemote:      "https://github.com/acme/ios-app.git",
			BaseBranch:     "main",
			WorkspaceJobID: "job-intake-1",
		},
	}

	state, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{
		IssueID:       "SAC-409",
		MaxPlanCycles: 1,
		WaitForHuman:  false,
	}, nil, rt)
	if err != nil {
		t.Fatalf("handleProposeAndReview(github): %v", err)
	}
	if len(fg.UpdatedPRBodies) != 1 {
		t.Fatalf("expected 1 PR body update, got %d", len(fg.UpdatedPRBodies))
	}
	body := fg.UpdatedPRBodies[0]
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
	fg := &flowtest.FakeForgeProvider{
		PRResp: forge.PullRequest{
			Number:  61,
			HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/61",
			State:   "open",
		},
		ActivitySteps: []forge.PRActivity{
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
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.Stage)
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "openspec-bootstrap":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "propose":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Backend proposal"})}, nil
			case "proposal-review":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clear backend proposal"}`})}, nil
			case "push-proposal":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-1\n"}, nil
			case "push-proposal-feedback":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-2\n"}, nil
			default:
				t.Fatalf("unexpected extra sandbox step %q when no visual bundle exists", call.Stage)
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
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
			IssueID:        "SAC-409",
			Title:          "Backend Go service slice",
			Repo:           "sachin/hatchery-test",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
			BaseBranch:     "main",
			WorkspaceJobID: "job-intake-1",
		},
	}

	state, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{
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
	if len(fg.UploadedAttachments) != 0 || len(fg.UpdatedPRBodies) != 0 {
		t.Fatalf("expected zero attachment uploads and zero PR body updates, got uploads=%d bodies=%d", len(fg.UploadedAttachments), len(fg.UpdatedPRBodies))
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
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.Stage)
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "openspec-bootstrap", "design-sync-base":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base111\n"}, nil
				case "propose", "design":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
				case "proposal-review", "design-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-proposal":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=prop1\nHAS_VISUAL_BUNDLE=true\n"}, nil
				case "proposal-design-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + propRawBundle + "\n"}, nil
				case "push-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn1\nHAS_VISUAL_BUNDLE=true\n"}, nil
				case "design-design-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + designRawBundle + "\n"}, nil
				case "snapshot-approved-design":
					snapshotResumeFrom = call.Req.ResumeFrom
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + designRawBundle + "\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
		}
		in := workflowrt.DevFlowInput{
			IssueID:       "SAC-412",
			Title:         "iOS Approved Design Handoff",
			Repo:          "sachin/hatchery-ios-test",
			GitProvider:   "forgejo",
			GitRemote:     "https://forgejo.local/sachin/hatchery-ios-test.git",
			BaseBranch:    "main",
			MaxPlanCycles: 1,
			WaitForHuman:  false,
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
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

		ctx.ParentState = propState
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
		if err := validateApprovedDesignArchive(designState.ApprovedDesignBundleB64, microvm.StreamBundleDesignWalkthroughFile); err != nil {
			t.Fatalf("re-encoded approved bundle failed strict validation: %v", err)
		}
		unpacked, err := unpackVisualBundle(designState.ApprovedDesignBundleB64, microvm.StreamBundleDesignWalkthroughFile)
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
		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{
				Number:  72,
				HTMLURL: "https://forgejo.local/sachin/hatchery-ios-test/pulls/72",
				State:   "open",
			},
			ActivitySteps: []forge.PRActivity{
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
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "design-sync-base":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base\n"}, nil
				case "design":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "design"})}, nil
				case "design-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-v1\nHAS_VISUAL_BUNDLE=true\n"}, nil
				case "push-design-feedback":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-v2\nHAS_VISUAL_BUNDLE=true\n"}, nil
				case "design-design-bundle":
					if call.Cycle == 1 {
						return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + bundleV1 + "\n"}, nil
					}
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + bundleV2 + "\n"}, nil
				case "snapshot-approved-design":
					snapshotResumeFrom = call.Req.ResumeFrom
					return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + bundleV2 + "\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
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
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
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

		state, err := handleDesignAndReview(ctx, workflowrt.DevFlowInput{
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
		unpacked, err := unpackVisualBundle(state.ApprovedDesignBundleB64, microvm.StreamBundleDesignWalkthroughFile)
		if err != nil {
			t.Fatalf("unpackVisualBundle: %v", err)
		}
		if !strings.Contains(unpacked.DemoMarkdown, "## Design v2 Approved") || len(unpacked.Assets) != 2 {
			t.Fatalf("expected v2 approved bundle, got md=%q assets=%d", unpacked.DemoMarkdown, len(unpacked.Assets))
		}
	})

	t.Run("zero-overhead no-op on iOS ui_impact=false without published visuals", func(t *testing.T) {
		var stages []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.Stage)
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "design-sync-base":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base\n"}, nil
				case "design":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "headless swiftdata migration"})}, nil
				case "design-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn-noui\n"}, nil
				default:
					t.Fatalf("unexpected extra stage %q on ui_impact=false iOS run", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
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

		state, err := handleDesignAndReview(ctx, workflowrt.DevFlowInput{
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

func TestProposerAndReviewerPromptData_IOSUIDesign(t *testing.T) {
	t.Run("iOS Mobbin enabled populates and clones UI design fields", func(t *testing.T) {
		state := workflowrt.DevFlowState{
			IssueID:    "SAC-413",
			Title:      "iOS Explore Mockups",
			Repo:       "sachin/polestr",
			BaseBranch: "main",
			CodeRunner: "macos",
			UIDesign: linear.UIDesignConfig{
				Enabled:           true,
				Platform:          "ios",
				Provider:          "mobbin",
				DesignSystemPath:  "docs/design-system.md",
				ScreensPath:       "docs/screens.md",
				MobbinCollections: []string{"Polestr References", "iOS Sheets"},
				MockupViewport:    "402x874",
			},
		}

		propData := state.ProposerPromptData("Check empty state")
		if !propData.UIDesignEnabled {
			t.Fatal("ProposerData.UIDesignEnabled = false, want true")
		}
		if propData.Platform != "ios" || !strings.Contains(propData.PackGuidance, "iOS Platform Pack — Architect Guide") {
			t.Fatalf("unexpected ProposerData.PackContext: %+v", propData.PackContext)
		}
		if propData.DesignSystemPath != "docs/design-system.md" || propData.ScreensPath != "docs/screens.md" || propData.MockupViewport != "402x874" {
			t.Fatalf("unexpected ProposerData UI fields: %+v", propData)
		}
		if !slices.Equal(propData.MobbinCollections, []string{"Polestr References", "iOS Sheets"}) {
			t.Fatalf("ProposerData.MobbinCollections = %v", propData.MobbinCollections)
		}
		propData.MobbinCollections[0] = "mutated"
		if state.UIDesign.MobbinCollections[0] != "Polestr References" {
			t.Fatal("proposerPromptData did not clone MobbinCollections")
		}

		revData := state.ProposalReviewerPromptData()
		if !revData.UIDesignEnabled {
			t.Fatal("ProposalReviewerData.UIDesignEnabled = false, want true")
		}
		if revData.Platform != "ios" || !strings.Contains(revData.PackGuidance, "iOS Platform Pack — Reviewer Guide") {
			t.Fatalf("unexpected ProposalReviewerData.PackContext: %+v", revData.PackContext)
		}
		if revData.DesignSystemPath != "docs/design-system.md" || revData.ScreensPath != "docs/screens.md" || revData.MockupViewport != "402x874" {
			t.Fatalf("unexpected ProposalReviewerData UI fields: %+v", revData)
		}
		if !slices.Equal(revData.MobbinCollections, []string{"Polestr References", "iOS Sheets"}) {
			t.Fatalf("ProposalReviewerData.MobbinCollections = %v", revData.MobbinCollections)
		}
		revData.MobbinCollections[0] = "mutated"
		if state.UIDesign.MobbinCollections[0] != "Polestr References" {
			t.Fatal("proposalReviewerPromptData did not clone MobbinCollections")
		}
	})

	t.Run("non-iOS disabled keeps UIDesignEnabled false with default viewport", func(t *testing.T) {
		state := workflowrt.DevFlowState{
			IssueID:    "SAC-413",
			Title:      "Go service slice",
			Repo:       "sachin/hatchery-test",
			BaseBranch: "main",
		}
		propData := state.ProposerPromptData("")
		revData := state.ProposalReviewerPromptData()
		if propData.UIDesignEnabled || revData.UIDesignEnabled {
			t.Fatalf("expected UIDesignEnabled=false, got prop=%v rev=%v", propData.UIDesignEnabled, revData.UIDesignEnabled)
		}
		if propData.Platform != "default" || revData.Platform != "default" {
			t.Fatalf("expected default PackContext platform, got prop=%q rev=%q", propData.Platform, revData.Platform)
		}
		if propData.MockupViewport != linear.DefaultMockupViewport || revData.MockupViewport != linear.DefaultMockupViewport {
			t.Fatalf("expected default viewport %q, got prop=%q rev=%q", linear.DefaultMockupViewport, propData.MockupViewport, revData.MockupViewport)
		}
	})
}

func TestExtractHumanApprovalNotes(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)

	t.Run("captures approval, COMMENT reviews, inline diff comments with hunks, and PR comments after last bot reply while excluding prior handled round", func(t *testing.T) {
		activity := forge.PRActivity{
			Reviews: []forge.PRReview{
				{
					ID:          1,
					Author:      "sachin",
					State:       forge.ReviewStateRequestChanges,
					Body:        "Earlier change request already addressed",
					SubmittedAt: t0,
				},
				{
					ID:          2,
					Author:      "sachin",
					State:       forge.ReviewStateApproved,
					Body:        "Dismissed approval should be ignored",
					Dismissed:   true,
					SubmittedAt: t0.Add(time.Minute),
				},
				{
					ID:          3,
					Author:      "Hatchery-Bot",
					State:       forge.ReviewStateApproved,
					Body:        "Bot approval should be ignored",
					SubmittedAt: t0.Add(2 * time.Minute),
				},
				{
					ID:          4,
					Author:      "sachin",
					State:       forge.ReviewStateComment,
					Body:        "",
					SubmittedAt: t0.Add(3*time.Minute + 30*time.Second),
					Comments: []forge.PRReviewComment{
						{
							ID:       12,
							Author:   "sachin",
							Path:     "openspec/changes/sac-413/proposal.md",
							Line:     15,
							DiffHunk: "@@ -12,4 +12,4 @@\n-Use modal sheet\n+Use full screen",
							Body:     "Make this a compact bottom sheet instead",
						},
					},
				},
				{
					ID:          5,
					Author:      "sachin",
					State:       forge.ReviewStateApproved,
					Body:        "Approved — go with Option B, pin bar to bottom",
					SubmittedAt: t0.Add(4 * time.Minute),
					Comments: []forge.PRReviewComment{
						{ID: 10, Author: "sachin", Path: "openspec/changes/sac-413/proposal.md", Line: 22, Body: "Keep compact chip height"},
						{ID: 11, Author: "hatchery-bot", Path: "openspec/changes/sac-413/proposal.md", Line: 25, Body: "Bot inline note"},
					},
				},
			},
			Comments: []forge.PRComment{
				{ID: 19, Author: "sachin", Body: "Pre-round comment already addressed", CreatedAt: t0.Add(30 * time.Second)},
				{ID: 20, Author: "hatchery-bot", Body: "Updated OpenSpec proposal (round 1)", CreatedAt: t0.Add(2 * time.Minute)},
				{ID: 21, Author: "sachin", Body: "Option B feels clearest on small screens.", CreatedAt: t0.Add(3 * time.Minute)},
				{ID: 22, Author: "sachin", Body: "   ", CreatedAt: t0.Add(5 * time.Minute)},
			},
		}

		got := extractHumanApprovalNotes(activity, "hatchery-bot")
		for _, want := range []string{
			"@sachin (comment): Option B feels clearest on small screens.",
			"@sachin (review comment):",
			"- `openspec/changes/sac-413/proposal.md:15`: Make this a compact bottom sheet instead",
			"+Use full screen",
			"@sachin (approval): Approved — go with Option B, pin bar to bottom",
			"- `openspec/changes/sac-413/proposal.md:22`: Keep compact chip height",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("extractHumanApprovalNotes missing %q\ngot:\n%s", want, got)
			}
		}
		for _, unwanted := range []string{
			"Earlier change request",
			"Pre-round comment already addressed",
			"Dismissed approval",
			"Bot approval",
			"Updated OpenSpec proposal",
			"Bot inline note",
		} {
			if strings.Contains(got, unwanted) {
				t.Errorf("extractHumanApprovalNotes unexpectedly contains %q\ngot:\n%s", unwanted, got)
			}
		}
		commentIdx := strings.Index(got, "Option B feels clearest")
		inlineIdx := strings.Index(got, "Make this a compact bottom sheet")
		approvalIdx := strings.Index(got, "Approved — go with Option B")
		if commentIdx < 0 || inlineIdx < 0 || approvalIdx < 0 || commentIdx >= inlineIdx || inlineIdx >= approvalIdx {
			t.Errorf("expected chronological ordering (comment -> inline review comment -> approval), got:\n%s", got)
		}
	})

	t.Run("captures unhandled change request when approved without an intervening bot round", func(t *testing.T) {
		activity := forge.PRActivity{
			Reviews: []forge.PRReview{
				{
					ID:          1,
					Author:      "sachin",
					State:       forge.ReviewStateRequestChanges,
					Body:        "Keep timeout configurable",
					SubmittedAt: t0,
				},
				{
					ID:          2,
					Author:      "sachin",
					State:       forge.ReviewStateApproved,
					Body:        "Actually approve and carry that into design",
					SubmittedAt: t0.Add(time.Minute),
				},
			},
		}
		got := extractHumanApprovalNotes(activity, "hatchery-bot")
		for _, want := range []string{
			"@sachin (change request): Keep timeout configurable",
			"@sachin (approval): Actually approve and carry that into design",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("extractHumanApprovalNotes missing %q\ngot:\n%s", want, got)
			}
		}
	})

	t.Run("returns empty string for commentless approval with only bot comments", func(t *testing.T) {
		activity := forge.PRActivity{
			Reviews: []forge.PRReview{
				{ID: 1, Author: "sachin", State: forge.ReviewStateApproved, Body: "  \n ", SubmittedAt: t0},
			},
			Comments: []forge.PRComment{
				{ID: 2, Author: "hatchery-bot", Body: "Ready for review", CreatedAt: t0},
			},
		}
		if got := extractHumanApprovalNotes(activity, "hatchery-bot"); got != "" {
			t.Fatalf("extractHumanApprovalNotes = %q, want empty string", got)
		}
	})
}

func TestObserveArtifactPRSurface_ProposalHumanNotesCapture(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 17, 0, 0, 0, time.UTC)

	newTestSandbox := func() *flowtest.FakeSandboxRunner {
		return &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "openspec-bootstrap", "design-sync-base":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base\n"}, nil
				case "propose", "design":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
				case "proposal-review", "design-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
				case "push-proposal", "push-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=head1\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
	}

	t.Run("Proposal PR approval captures human review body and human comment while ignoring bot comment", func(t *testing.T) {
		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{Number: 81, HTMLURL: "https://forgejo.local/sachin/polestr/pulls/81", State: "open"},
			ActivitySteps: []forge.PRActivity{
				{
					PR: forge.PullRequest{Number: 81, State: "open", HeadSHA: "head1"},
					Comments: []forge.PRComment{
						{ID: 1, Author: "hatchery-bot", Body: "Bot status update", CreatedAt: t0},
						{ID: 2, Author: "sachin", Body: "Prefer Option B hierarchy", CreatedAt: t0.Add(10 * time.Second)},
					},
					Reviews: []forge.PRReview{
						{ID: 3, Author: "sachin", State: forge.ReviewStateApproved, Body: "Approved — go with Option B, pin bar to bottom", SubmittedAt: t0.Add(time.Minute)},
					},
				},
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: newTestSandbox(),
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-413",
				Title:          "iOS Explore Approval Notes",
				Repo:           "sachin/polestr",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/polestr.git",
				BaseBranch:     "main",
				WorkspaceJobID: "job-intake-1",
			},
		}

		state, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{
			IssueID:       "SAC-413",
			BotUsername:   "hatchery-bot",
			WaitForHuman:  true,
			MaxPlanCycles: 1,
		}, nil, rt)
		if err != nil {
			t.Fatalf("handleProposeAndReview: %v", err)
		}
		if !strings.Contains(state.ProposalHumanNotes, "Approved — go with Option B, pin bar to bottom") {
			t.Fatalf("ProposalHumanNotes missing approval body: %q", state.ProposalHumanNotes)
		}
		if !strings.Contains(state.ProposalHumanNotes, "Prefer Option B hierarchy") {
			t.Fatalf("ProposalHumanNotes missing human comment: %q", state.ProposalHumanNotes)
		}
		if strings.Contains(state.ProposalHumanNotes, "Bot status update") {
			t.Fatalf("ProposalHumanNotes should ignore bot comments: %q", state.ProposalHumanNotes)
		}
	})

	t.Run("Proposal PR commentless approval leaves ProposalHumanNotes empty", func(t *testing.T) {
		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{Number: 82, HTMLURL: "https://forgejo.local/sachin/polestr/pulls/82", State: "open"},
			ActivitySteps: []forge.PRActivity{
				{
					PR: forge.PullRequest{Number: 82, State: "open", HeadSHA: "head1"},
					Comments: []forge.PRComment{
						{ID: 1, Author: "hatchery-bot", Body: "Bot comment only", CreatedAt: t0},
					},
					Reviews: []forge.PRReview{
						{ID: 2, Author: "sachin", State: forge.ReviewStateApproved, Body: "", SubmittedAt: t0.Add(time.Minute)},
					},
				},
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: newTestSandbox(),
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-413",
				Title:          "Commentless Proposal Approval",
				Repo:           "sachin/polestr",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/polestr.git",
				BaseBranch:     "main",
				WorkspaceJobID: "job-intake-1",
			},
		}

		state, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{
			IssueID:       "SAC-413",
			BotUsername:   "hatchery-bot",
			WaitForHuman:  true,
			MaxPlanCycles: 1,
		}, nil, rt)
		if err != nil {
			t.Fatalf("handleProposeAndReview: %v", err)
		}
		if state.ProposalHumanNotes != "" {
			t.Fatalf("expected empty ProposalHumanNotes on commentless approval, got %q", state.ProposalHumanNotes)
		}
	})

	t.Run("Design PR approval captures DesignHumanNotes from inline COMMENT review and approval while preserving ProposalHumanNotes", func(t *testing.T) {
		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{Number: 83, HTMLURL: "https://forgejo.local/sachin/polestr/pulls/83", State: "open"},
			ActivitySteps: []forge.PRActivity{
				{
					PR: forge.PullRequest{Number: 83, State: "open", HeadSHA: "head1"},
					Comments: []forge.PRComment{
						{ID: 1, Author: "sachin", Body: "Use smaller section header spacing", CreatedAt: t0},
					},
					Reviews: []forge.PRReview{
						{
							ID:          2,
							Author:      "sachin",
							State:       forge.ReviewStateComment,
							SubmittedAt: t0.Add(30 * time.Second),
							Comments: []forge.PRReviewComment{
								{ID: 201, Author: "sachin", Path: "openspec/changes/sac-413/design.md", Line: 44, Body: "Drop the secondary badge here"},
							},
						},
						{ID: 3, Author: "sachin", State: forge.ReviewStateApproved, Body: "Design approved with those two tweaks!", SubmittedAt: t0.Add(time.Minute)},
					},
				},
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: newTestSandbox(),
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:            "SAC-413",
				Title:              "Design PR Approval",
				Repo:               "sachin/polestr",
				GitProvider:        "forgejo",
				GitRemote:          "https://forgejo.local/sachin/polestr.git",
				BaseBranch:         "main",
				WorkspaceJobID:     "job-prop-1",
				ProposalHumanNotes: "@sachin (approval): Keep Option B",
			},
		}

		state, err := handleDesignAndReview(ctx, workflowrt.DevFlowInput{
			IssueID:       "SAC-413",
			BotUsername:   "hatchery-bot",
			WaitForHuman:  true,
			MaxPlanCycles: 1,
		}, nil, rt)
		if err != nil {
			t.Fatalf("handleDesignAndReview: %v", err)
		}
		if state.ProposalHumanNotes != "@sachin (approval): Keep Option B" {
			t.Fatalf("Design PR approval mutated ProposalHumanNotes: %q", state.ProposalHumanNotes)
		}
		for _, want := range []string{
			"Use smaller section header spacing",
			"Drop the secondary badge here",
			"Design approved with those two tweaks!",
		} {
			if !strings.Contains(state.DesignHumanNotes, want) {
				t.Fatalf("DesignHumanNotes missing %q:\n%s", want, state.DesignHumanNotes)
			}
		}
	})

	t.Run("Direct PR merge captures inline COMMENT review and top-level comments", func(t *testing.T) {
		fg := &flowtest.FakeForgeProvider{
			PRResp: forge.PullRequest{Number: 84, HTMLURL: "https://forgejo.local/sachin/polestr/pulls/84", State: "open"},
			ActivitySteps: []forge.PRActivity{
				{
					PR: forge.PullRequest{Number: 84, State: "closed", Merged: true, HeadSHA: "head1"},
					Comments: []forge.PRComment{
						{ID: 1, Author: "sachin", Body: "Merged directly — use compact header", CreatedAt: t0},
					},
					Reviews: []forge.PRReview{
						{
							ID:          2,
							Author:      "sachin",
							State:       forge.ReviewStateComment,
							SubmittedAt: t0.Add(15 * time.Second),
							Comments: []forge.PRReviewComment{
								{ID: 202, Author: "sachin", Path: "openspec/changes/sac-413/proposal.md", Line: 12, Body: "Use inline pill"},
							},
						},
					},
				},
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: newTestSandbox(),
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-413",
				Title:          "Direct Merge Proposal",
				Repo:           "sachin/polestr",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/polestr.git",
				BaseBranch:     "main",
				WorkspaceJobID: "job-intake-1",
			},
		}

		state, err := handleProposeAndReview(ctx, workflowrt.DevFlowInput{
			IssueID:       "SAC-413",
			BotUsername:   "hatchery-bot",
			WaitForHuman:  true,
			MaxPlanCycles: 1,
		}, nil, rt)
		if err != nil {
			t.Fatalf("handleProposeAndReview: %v", err)
		}
		for _, want := range []string{
			"Merged directly — use compact header",
			"Use inline pill",
		} {
			if !strings.Contains(state.ProposalHumanNotes, want) {
				t.Fatalf("ProposalHumanNotes missing %q:\n%s", want, state.ProposalHumanNotes)
			}
		}
	})
}

func TestDesignApprovalSnapshotsApprovedBundle_OutOfBandTrajectoryDir(t *testing.T) {
	trajDir := t.TempDir()
	// ~2.2 MiB of incompressible asset bytes so even the gzip archive is > 2 MiB.
	largePNG := deterministicIncompressibleBytes(4481, 1300*1024)
	largeWebP := deterministicIncompressibleBytes(4482, 1000*1024)
	designRawBundle := buildTestDemoBundleB64(t, map[string][]byte{
		"walkthrough.md":                  []byte("## Approved Multi-MiB Design\n\n![States](assets/states-grid.png)\n\n![Motion](assets/sheet-spring-motion.webp)\n"),
		"assets/states-grid.png":          largePNG,
		"assets/sheet-spring-motion.webp": largeWebP,
	})

	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "design-sync-base":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base111\n"}, nil
			case "design":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Drafted design"})}, nil
			case "design-review":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Approved"}`})}, nil
			case "push-design":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn111\nHAS_VISUAL_BUNDLE=true\n"}, nil
			case "design-design-bundle", "snapshot-approved-design":
				return microvm.Result{ID: id, State: "completed", Stdout: "VISUAL_BUNDLE_B64=" + designRawBundle + "\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox:       sb,
		Linear:        &flowtest.FakeLinearClient{},
		Prompts:       flowtest.MustTestPrompts(t),
		TrajectoryDir: trajDir,
		Forge:         func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
	}
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
			IssueID:        "SAC-448",
			Title:          "Out-of-band approved design bundle",
			Repo:           "sachin/hatchery-ios-test",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-ios-test.git",
			BaseBranch:     "main",
			UIDesign:       linear.UIDesignConfig{Enabled: true, Platform: "ios", Provider: "mobbin"},
			WorkspaceJobID: "job-prop-1",
		},
	}

	state, err := handleDesignAndReview(ctx, workflowrt.DevFlowInput{
		IssueID:       "SAC-448",
		MaxPlanCycles: 1,
		WaitForHuman:  false,
	}, nil, rt)
	if err != nil {
		t.Fatalf("handleDesignAndReview: %v", err)
	}

	if !state.HasApprovedDesignMockups {
		t.Fatal("expected HasApprovedDesignMockups=true")
	}
	if state.ApprovedDesignBundleB64 != "" {
		t.Fatalf("expected ApprovedDesignBundleB64 empty when trajectoryDir is set, got %d bytes", len(state.ApprovedDesignBundleB64))
	}
	if !workflowrt.IsValidApprovedDesignBundleKey(state.ApprovedDesignBundleKey) {
		t.Fatalf("expected 64 lowercase hex ApprovedDesignBundleKey, got %q", state.ApprovedDesignBundleKey)
	}

	encodedState, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("json.Marshal(state): %v", err)
	}
	if len(encodedState) >= 4096 {
		t.Fatalf("marshaled workflowrt.DevFlowState too large (%d bytes, want < 4096)", len(encodedState))
	}

	bundlePath := filepath.Join(trajDir, "design-bundles", state.ApprovedDesignBundleKey+".tar.gz")
	info, err := os.Stat(bundlePath)
	if err != nil {
		t.Fatalf("stat out-of-band bundle %s: %v", bundlePath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("bundle file mode = %04o, want 0600", info.Mode().Perm())
	}
	rawBytes, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatalf("read out-of-band bundle: %v", err)
	}
	if len(rawBytes) < 2<<20 {
		t.Fatalf("expected multi-megabyte compressed archive on disk, got %d bytes", len(rawBytes))
	}
	sum := sha256.Sum256(rawBytes)
	if got := hex.EncodeToString(sum[:]); got != state.ApprovedDesignBundleKey {
		t.Fatalf("bundle SHA-256 = %s, want %s", got, state.ApprovedDesignBundleKey)
	}

	loadedB64, err := loadApprovedDesignBundleB64(trajDir, state)
	if err != nil {
		t.Fatalf("loadApprovedDesignBundleB64: %v", err)
	}
	unpacked, err := unpackVisualBundle(loadedB64, microvm.StreamBundleDesignWalkthroughFile)
	if err != nil {
		t.Fatalf("unpackVisualBundle: %v", err)
	}
	if !strings.Contains(unpacked.DemoMarkdown, "## Approved Multi-MiB Design") || len(unpacked.Assets) != 2 {
		t.Fatalf("unexpected unpacked bundle: md=%q assets=%d", unpacked.DemoMarkdown, len(unpacked.Assets))
	}
	if !bytes.Equal(unpacked.Assets[0].Data, largeWebP) || !bytes.Equal(unpacked.Assets[1].Data, largePNG) {
		t.Fatal("round-tripped out-of-band bundle asset bytes mismatch")
	}
}

type openPRFinderForge struct {
	*flowtest.FakeForgeProvider
	openPR  forge.PullRequest
	found   bool
	findErr error
}

func (o *openPRFinderForge) FindOpenPR(_ context.Context, _, _, _ string) (forge.PullRequest, bool, error) {
	return o.openPR, o.found, o.findErr
}

type probingSandboxRunner struct {
	*flowtest.FakeSandboxRunner
	probed map[string]string
}

func (p *probingSandboxRunner) ProbeCompletedStep(_ hatchet.Context, stage string, cycle int) (microvm.Result, bool) {
	id, ok := p.probed[fmt.Sprintf("%s:%d", stage, cycle)]
	if !ok {
		return microvm.Result{}, false
	}
	return microvm.Result{ID: id, State: "completed"}, true
}

func TestArtifactAndFinalPRGates_IdempotentReplayAcrossHandledFeedback(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 16, 50, 0, 0, time.UTC)

	sb := &probingSandboxRunner{
		FakeSandboxRunner: &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "design-sync-base":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base1\n"}, nil
				case "design":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Drafted"})}, nil
				case "design-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clean"}`})}, nil
				case "push-design":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=dsgn1\nHAS_VISUAL_BUNDLE=true\n"}, nil
				default:
					t.Fatalf("unexpected sandbox call on replay: %s-%d", call.Stage, call.Cycle)
					return microvm.Result{}, nil
				}
			},
		},
		probed: map[string]string{
			"design-design-bundle:1": "job-design-bundle-1",
			"push-design-feedback:1": "job-push-design-feedback-1",
			"design-design-bundle:2": "job-design-bundle-2",
		},
	}

	baseFg := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			// 1st poll after replay: round 1 REQUEST_CHANGES at t0+10m was ALREADY answered by bot at t0+20m -> should WAIT, not re-run round 1!
			{
				PR: forge.PullRequest{Number: 18, State: "open", HTMLURL: "https://forgejo.local/18", HeadSHA: "dsgn2"},
				Reviews: []forge.PRReview{
					{ID: 63, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "clarify shot 4", SubmittedAt: t0.Add(10 * time.Minute)},
				},
				Comments: []forge.PRComment{
					{ID: 715, Author: "sachin", Body: "avoid internal details", CreatedAt: t0.Add(9 * time.Minute)},
					{ID: 716, Author: "hatchery-bot", Body: "Updated OpenSpec design (round 1: `review`).\n\nReady for re-review.", CreatedAt: t0.Add(20 * time.Minute)},
				},
			},
			// 2nd poll after wakeup: human approves at t0+25m -> merges cleanly!
			{
				PR: forge.PullRequest{Number: 18, State: "open", HTMLURL: "https://forgejo.local/18", HeadSHA: "dsgn2"},
				Reviews: []forge.PRReview{
					{ID: 63, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "clarify shot 4", SubmittedAt: t0.Add(10 * time.Minute)},
					{ID: 64, Author: "sachin", State: forge.ReviewStateApproved, Body: "LGTM", SubmittedAt: t0.Add(25 * time.Minute)},
				},
				Comments: []forge.PRComment{
					{ID: 715, Author: "sachin", Body: "avoid internal details", CreatedAt: t0.Add(9 * time.Minute)},
					{ID: 716, Author: "hatchery-bot", Body: "Updated OpenSpec design (round 1: `review`).\n\nReady for re-review.", CreatedAt: t0.Add(20 * time.Minute)},
				},
			},
		},
	}
	fg := &openPRFinderForge{
		FakeForgeProvider: baseFg,
		openPR:            forge.PullRequest{Number: 18, State: "open", HTMLURL: "https://forgejo.local/18", HeadSHA: "dsgn2"},
		found:             true,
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
			IssueID:        "SAC-349",
			Title:          "MoveCatalog",
			Repo:           "sachin/polestr",
			BaseBranch:     "main",
			WorkspaceJobID: "job-prop-1",
		},
	}

	out, err := handleDesignAndReview(ctx, workflowrt.DevFlowInput{
		IssueID:       "SAC-349",
		BotUsername:   "hatchery-bot",
		MaxPlanCycles: 2,
		WaitForHuman:  true,
	}, nil, rt)
	if err != nil {
		t.Fatalf("handleDesignAndReview replay: %v", err)
	}
	if len(baseFg.CreatedPRs) != 0 {
		t.Fatalf("expected 0 duplicate CreateDraftPR calls when PR #18 already open, got %d", len(baseFg.CreatedPRs))
	}
	// Only initial "Planning" move ran; duplicate "Plan Review" comment was skipped, and round 1 was NOT re-triggered.
	if len(lin.Moves) != 1 || lin.Moves[0].State != "Planning" {
		t.Fatalf("expected no duplicate Plan Review comment on replay, got moves=%+v", lin.Moves)
	}
	if out.DesignFeedbackCycles != 1 || out.WorkspaceJobID != "job-design-bundle-2" {
		t.Fatalf("expected restored round=1 & WorkspaceJobID=job-design-bundle-2, got cycles=%d ws=%q", out.DesignFeedbackCycles, out.WorkspaceJobID)
	}
	if !slices.Contains(out.Trace, "design-pr:visuals-published") || !slices.Contains(out.Trace, "design-pr:merged") {
		t.Fatalf("expected visuals-published & merged trace markers, got %v", out.Trace)
	}

	// Verify handlePRReview replay skips publishDemoToPR, MarkPRReady, duplicate Linear PR Review, and round 1 feedback.
	codePR := forge.PullRequest{
		Number:  22,
		Title:   "SAC-350: Slice 2.2",
		Body:    "## Visual Demo Walkthrough",
		HTMLURL: "https://forgejo.local/22",
		HeadSHA: "code2",
		Draft:   false,
		State:   "open",
	}
	codeFg := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{
				PR: codePR,
				Reviews: []forge.PRReview{
					{ID: 81, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "fix spacing", SubmittedAt: t0.Add(5 * time.Minute)},
				},
				Comments: []forge.PRComment{
					{ID: 901, Author: "hatchery-bot", Body: "Addressed PR feedback (round 1: `review`). Ready for re-review.", CreatedAt: t0.Add(12 * time.Minute)},
				},
			},
			{
				PR: codePR,
				Reviews: []forge.PRReview{
					{ID: 81, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "fix spacing", SubmittedAt: t0.Add(5 * time.Minute)},
					{ID: 82, Author: "sachin", State: forge.ReviewStateApproved, Body: "Ship it", SubmittedAt: t0.Add(20 * time.Minute)},
				},
				Comments: []forge.PRComment{
					{ID: 901, Author: "hatchery-bot", Body: "Addressed PR feedback (round 1: `review`). Ready for re-review.", CreatedAt: t0.Add(12 * time.Minute)},
				},
			},
		},
	}
	codeLin := &flowtest.FakeLinearClient{}
	codeSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("unexpected sandbox step %q during replayed handlePRReview approval", call.Stage)
			return microvm.Result{}, nil
		},
	}
	codeCtx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
			IssueID:        "SAC-350",
			Title:          "Slice 2.2",
			Repo:           "sachin/polestr",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-350",
			PRNumber:       22,
			WorkspaceJobID: "job-ci-1",
		},
	}
	codeOut, err := handlePRReview(codeCtx, workflowrt.DevFlowInput{
		IssueID:      "SAC-350",
		BotUsername:  "hatchery-bot",
		WaitForHuman: true,
	}, nil, workflowrt.Runtime{
		Sandbox: codeSB,
		Linear:  codeLin,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return codeFg, nil },
	})
	if err != nil {
		t.Fatalf("handlePRReview replay: %v", err)
	}
	if codeFg.MarkReadyCalls != 0 || len(codeFg.UpdatedPRBodies) != 0 || len(codeLin.Moves) != 0 {
		t.Fatalf("expected 0 MarkPRReady/UpdatePRBody/Linear moves on replay, got markReady=%d bodies=%d moves=%+v", codeFg.MarkReadyCalls, len(codeFg.UpdatedPRBodies), codeLin.Moves)
	}
	if codeOut.PRFeedbackCycles != 1 || !codeOut.PRApproved {
		t.Fatalf("expected PRFeedbackCycles=1 and PRApproved=true, got %+v", codeOut)
	}
}

type branchPRFinderForge struct {
	*flowtest.FakeForgeProvider
	branchPRs []forge.PullRequest
	findErr   error
}

func (b *branchPRFinderForge) FindPRsForBranch(_ context.Context, _, _, _ string) ([]forge.PullRequest, error) {
	return b.branchPRs, b.findErr
}

func TestArtifactAndFinalPRGates_IdempotentReplayWhenPRAlreadyMergedOrClosed(t *testing.T) {
	makeDesignSandbox := func(t *testing.T, headSHA string, probed map[string]string) *probingSandboxRunner {
		t.Helper()
		return &probingSandboxRunner{
			FakeSandboxRunner: &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
					switch call.Stage {
					case "design-sync-base":
						return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base1\n"}, nil
					case "design":
						return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Drafted"})}, nil
					case "design-review":
						return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clean"}`})}, nil
					case "push-design":
						return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=" + headSHA + "\nHAS_VISUAL_BUNDLE=true\n"}, nil
					default:
						t.Fatalf("unexpected sandbox call on replay: %s-%d", call.Stage, call.Cycle)
						return microvm.Result{}, nil
					}
				},
			},
			probed: probed,
		}
	}

	t.Run("design replay reattaches to merged PR even when a newer duplicate PR was closed", func(t *testing.T) {
		mergedPR := forge.PullRequest{
			Number:  27,
			Title:   "[Design] SAC-351",
			HTMLURL: "https://forgejo.local/27",
			Head:    "hatchery/sac-351-design",
			Base:    "main",
			HeadSHA: "69d72d14",
			State:   "closed",
			Merged:  true,
		}
		closedDup := forge.PullRequest{
			Number:  28,
			Title:   "[Design] SAC-351",
			HTMLURL: "https://forgejo.local/28",
			Head:    "hatchery/sac-351-design",
			Base:    "main",
			HeadSHA: "69d72d14",
			State:   "closed",
			Merged:  false,
		}
		baseFg := &flowtest.FakeForgeProvider{
			ActivitySteps: []forge.PRActivity{{PR: mergedPR}},
		}
		fg := &branchPRFinderForge{
			FakeForgeProvider: baseFg,
			branchPRs:         []forge.PullRequest{closedDup, mergedPR},
		}
		lin := &flowtest.FakeLinearClient{}
		sb := makeDesignSandbox(t, "69d72d14", map[string]string{
			"design-design-bundle:1": "job-design-bundle-1",
		})
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-351",
				Title:          "Slice 2.3",
				Repo:           "sachin/polestr",
				BaseBranch:     "main",
				WorkspaceJobID: "job-prop-1",
			},
		}

		out, err := handleDesignAndReview(ctx, workflowrt.DevFlowInput{
			IssueID:       "SAC-351",
			BotUsername:   "hatchery-bot",
			MaxPlanCycles: 2,
			WaitForHuman:  true,
		}, nil, workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		})
		if err != nil {
			t.Fatalf("handleDesignAndReview merged replay: %v", err)
		}
		if len(baseFg.CreatedPRs) != 0 {
			t.Fatalf("expected 0 duplicate CreateDraftPR calls when PR #27 already merged, got %d", len(baseFg.CreatedPRs))
		}
		if baseFg.MergeCalls != 0 {
			t.Fatalf("expected 0 MergePR calls for already-merged PR #27, got %d", baseFg.MergeCalls)
		}
		if out.DesignPRNumber != 27 {
			t.Fatalf("DesignPRNumber = %d, want 27", out.DesignPRNumber)
		}
		if len(lin.Moves) != 1 || lin.Moves[0].State != "Planning" {
			t.Fatalf("expected no duplicate Plan Review comment on merged replay, got moves=%+v", lin.Moves)
		}
		if !slices.Contains(out.Trace, "design-pr:approved") || !slices.Contains(out.Trace, "design-pr:visuals-published") {
			t.Fatalf("expected approved + visuals-published trace markers, got %v", out.Trace)
		}
	})

	t.Run("design replay aborts cleanly when matching PR was closed without merging", func(t *testing.T) {
		closedPR := forge.PullRequest{
			Number:  27,
			Title:   "[Design] SAC-351",
			HTMLURL: "https://forgejo.local/27",
			Head:    "hatchery/sac-351-design",
			Base:    "main",
			HeadSHA: "69d72d14",
			State:   "closed",
			Merged:  false,
		}
		baseFg := &flowtest.FakeForgeProvider{
			ActivitySteps: []forge.PRActivity{{PR: closedPR}},
		}
		fg := &branchPRFinderForge{
			FakeForgeProvider: baseFg,
			branchPRs:         []forge.PullRequest{closedPR},
		}
		lin := &flowtest.FakeLinearClient{}
		sb := makeDesignSandbox(t, "69d72d14", nil)
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-351",
				Title:          "Slice 2.3",
				Repo:           "sachin/polestr",
				BaseBranch:     "main",
				WorkspaceJobID: "job-prop-1",
			},
		}

		_, err := handleDesignAndReview(ctx, workflowrt.DevFlowInput{
			IssueID:       "SAC-351",
			BotUsername:   "hatchery-bot",
			MaxPlanCycles: 2,
			WaitForHuman:  true,
		}, nil, workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		})
		if err == nil || !strings.Contains(err.Error(), "closed without merging") {
			t.Fatalf("expected closed-without-merging abort error, got %v", err)
		}
		if len(baseFg.CreatedPRs) != 0 {
			t.Fatalf("expected 0 duplicate CreateDraftPR calls for closed PR, got %d", len(baseFg.CreatedPRs))
		}
	})

	t.Run("fresh run after an older closed PR with different SHA creates a new PR", func(t *testing.T) {
		oldClosed := forge.PullRequest{
			Number:  19,
			Title:   "[Design] SAC-351",
			HTMLURL: "https://forgejo.local/19",
			Head:    "hatchery/sac-351-design",
			Base:    "main",
			HeadSHA: "oldsha11",
			State:   "closed",
			Merged:  false,
		}
		newPR := forge.PullRequest{
			Number:  29,
			Title:   "[Design] SAC-351",
			HTMLURL: "https://forgejo.local/29",
			Head:    "hatchery/sac-351-design",
			Base:    "main",
			HeadSHA: "newsha22",
			State:   "open",
		}
		baseFg := &flowtest.FakeForgeProvider{
			PRResp: newPR,
			ActivitySteps: []forge.PRActivity{{
				PR:      newPR,
				Reviews: []forge.PRReview{{ID: 1, Author: "sachin", State: forge.ReviewStateApproved}},
			}},
		}
		fg := &branchPRFinderForge{
			FakeForgeProvider: baseFg,
			branchPRs:         []forge.PullRequest{oldClosed},
		}
		sb := &probingSandboxRunner{
			FakeSandboxRunner: &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
					switch call.Stage {
					case "design-sync-base":
						return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=base1\n"}, nil
					case "design":
						return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Drafted"})}, nil
					case "design-review":
						return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clean"}`})}, nil
					case "push-design":
						return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=newsha22\n"}, nil
					default:
						t.Fatalf("unexpected sandbox call: %s-%d", call.Stage, call.Cycle)
						return microvm.Result{}, nil
					}
				},
			},
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-351",
				Title:          "Slice 2.3",
				Repo:           "sachin/polestr",
				BaseBranch:     "main",
				WorkspaceJobID: "job-prop-1",
			},
		}
		out, err := handleDesignAndReview(ctx, workflowrt.DevFlowInput{
			IssueID:       "SAC-351",
			BotUsername:   "hatchery-bot",
			MaxPlanCycles: 2,
			WaitForHuman:  true,
		}, nil, workflowrt.Runtime{
			Sandbox: sb,
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		})
		if err != nil {
			t.Fatalf("fresh design run after old closed PR: %v", err)
		}
		if len(baseFg.CreatedPRs) != 1 || out.DesignPRNumber != 29 {
			t.Fatalf("expected 1 new PR #29, got created=%d pr=%d", len(baseFg.CreatedPRs), out.DesignPRNumber)
		}
	})

	t.Run("final PR replay advances cleanly when code PR was already merged during restart", func(t *testing.T) {
		mergedCodePR := forge.PullRequest{
			Number:         22,
			Title:          "SAC-350: Slice 2.2",
			Body:           "## Visual Demo Walkthrough",
			HTMLURL:        "https://forgejo.local/22",
			HeadSHA:        "code2",
			MergeCommitSHA: "merge22",
			Draft:          false,
			State:          "closed",
			Merged:         true,
		}
		codeFg := &flowtest.FakeForgeProvider{
			ActivitySteps: []forge.PRActivity{{PR: mergedCodePR}},
		}
		codeLin := &flowtest.FakeLinearClient{}
		codeSB := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				t.Fatalf("unexpected sandbox step %q during already-merged handlePRReview replay", call.Stage)
				return microvm.Result{}, nil
			},
		}
		codeCtx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-350",
				Title:          "Slice 2.2",
				Repo:           "sachin/polestr",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-350",
				PRNumber:       22,
				WorkspaceJobID: "job-ci-1",
			},
		}
		codeOut, err := handlePRReview(codeCtx, workflowrt.DevFlowInput{
			IssueID:      "SAC-350",
			BotUsername:  "hatchery-bot",
			WaitForHuman: true,
		}, nil, workflowrt.Runtime{
			Sandbox: codeSB,
			Linear:  codeLin,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return codeFg, nil },
		})
		if err != nil {
			t.Fatalf("handlePRReview already-merged replay: %v", err)
		}
		if codeFg.MarkReadyCalls != 0 || codeFg.MergeCalls != 0 || len(codeLin.Moves) != 0 {
			t.Fatalf("expected 0 MarkPRReady/MergePR/Linear moves on merged replay, got markReady=%d merges=%d moves=%+v", codeFg.MarkReadyCalls, codeFg.MergeCalls, codeLin.Moves)
		}
		if !codeOut.PRApproved {
			t.Fatalf("expected PRApproved=true, got %+v", codeOut)
		}
	})
}

func TestConciseReviewerSummaryAndFormatting(t *testing.T) {
	longWall := strings.Repeat("Verified every token and every file path in the repo. ", 10)

	got := conciseReviewerSummary(longWall, 120)
	if len(got) > 120 {
		t.Fatalf("conciseReviewerSummary length = %d, want <= 120: %q", len(got), got)
	}
	if !strings.HasSuffix(got, ".") {
		t.Fatalf("expected sentence-boundary truncation, got: %q", got)
	}

	state := workflowrt.DevFlowState{IssueID: "SAC-349", ChangeID: "sac-349", ChangeDir: "openspec/changes/sac-349"}
	cfg := proposalStageConfig(&state)
	pr := forge.PullRequest{Number: 17, HTMLURL: "https://forgejo.local/sachin/polestr/pulls/17"}
	linearComment := formatArtifactReviewComment(cfg, pr, workflowrt.ReviewVerdict{Verdict: "approve", Summary: longWall})
	if strings.Contains(linearComment, "OpenSpec artifact:") {
		t.Errorf("Linear comment should omit redundant OpenSpec artifact line:\n%s", linearComment)
	}
	if len(linearComment) > 520 {
		t.Errorf("Linear comment too verbose (%d chars):\n%s", len(linearComment), linearComment)
	}

	reviseBody := buildArtifactPRBodyWithVisuals(state, cfg, workflowrt.ReviewVerdict{
		Verdict: "revise",
		Summary: "Missing empty state mockup.",
	}, "## Walkthrough")
	if !strings.Contains(reviseBody, "### Proposal Reviewer (revise)") {
		t.Errorf("expected expanded heading for non-approve verdict:\n%s", reviseBody)
	}
}
