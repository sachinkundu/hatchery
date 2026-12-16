package devflow

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func TestParseFeedbackDemoModeMarker(t *testing.T) {
	cases := []struct {
		name string
		desc string
		want string
	}{
		{name: "empty", desc: "", want: ""},
		{name: "none", desc: "Body\n<!-- hatchery:demo-mode:none -->", want: workflowrt.DemoModeNone},
		{name: "snapshot_upper", desc: "<!-- HATCHERY:DEMO-MODE:SNAPSHOT -->", want: workflowrt.DemoModeSnapshot},
		{name: "motion_spaces", desc: "<!--  hatchery:demo-mode:motion  -->", want: workflowrt.DemoModeMotion},
		{name: "invalid", desc: "<!-- hatchery:demo-mode:full -->", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseFeedbackDemoModeMarker(tc.desc); got != tc.want {
				t.Fatalf("parseFeedbackDemoModeMarker() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsLikelyVisualOrUIFileAndAutoDowngrade(t *testing.T) {
	if !isLikelyVisualOrUIFile("Sources/PolestrApp/Workspace/RoutineEntryCardView+Controls.swift", true) {
		t.Fatal("expected SwiftUI View file to be classified as visual")
	}
	if isLikelyVisualOrUIFile("Sources/PolestrCore/Services/RoutineValidator.swift", true) {
		t.Fatal("expected pure Swift service file to be non-visual")
	}
	if isLikelyVisualOrUIFile("Tests/PolestrAppTests/RoutineEntryCardViewTests.swift", true) {
		t.Fatal("expected Swift test file to be non-visual")
	}
	if isLikelyVisualOrUIFile("docs/design/ui-design-and-interactions.md", true) {
		t.Fatal("expected markdown doc to be non-visual")
	}
	if !isLikelyVisualOrUIFile("cmd/hatchery/main.go", false) {
		t.Fatal("expected Go cmd/ file to be visual/CLI")
	}
	if isLikelyVisualOrUIFile("internal/linear/webhook.go", false) {
		t.Fatal("expected Go internal library file to be non-visual")
	}

	// Auto-downgrade triggers when fast-track diff touches no UI files and no explicit override was set.
	ctx := &flowtest.FakeDurableContext{RunID: "run-downgrade"}
	state := workflowrt.DevFlowState{
		FastTrack:         true,
		CodeRunner:        "macos",
		DemoMode:          workflowrt.DemoModeMotion,
		FastTrackDemoPlan: "Record drag lift",
		LastChangedFiles: []string{
			"Sources/PolestrCore/Services/DragThreshold.swift",
			"Tests/PolestrCoreTests/DragThresholdTests.swift",
		},
	}
	maybeAutoDowngradeFastTrackDemoMode(ctx, workflowrt.DevFlowInput{FastTrack: true}, &state)
	if !state.SkipsDemo() || state.DemoMode != workflowrt.DemoModeNone {
		t.Fatalf("expected auto-downgrade to none, got mode=%q reason=%q", state.DemoMode, state.DemoModeReason)
	}
	if state.FastTrackDemoPlan != "" {
		t.Fatalf("expected FastTrackDemoPlan cleared on auto-downgrade, got %q", state.FastTrackDemoPlan)
	}
	if !slices.Contains(state.Trace, "demo:auto-downgrade:none") {
		t.Fatalf("expected trace to include demo:auto-downgrade:none, got %v", state.Trace)
	}

	// Explicit human override (in.DemoMode) must NOT be auto-downgraded.
	stateExplicit := workflowrt.DevFlowState{
		FastTrack:        true,
		CodeRunner:       "macos",
		DemoMode:         workflowrt.DemoModeMotion,
		LastChangedFiles: []string{"Sources/PolestrCore/Services/DragThreshold.swift"},
	}
	maybeAutoDowngradeFastTrackDemoMode(ctx, workflowrt.DevFlowInput{FastTrack: true, DemoMode: workflowrt.DemoModeMotion}, &stateExplicit)
	if stateExplicit.DemoMode != workflowrt.DemoModeMotion {
		t.Fatalf("explicit demo_mode should not auto-downgrade, got %q", stateExplicit.DemoMode)
	}
}

func TestDevFlowFastTrackNoDemoEndToEnd(t *testing.T) {
	sandbox := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "intake":
				return microvm.Result{ID: "job-intake", State: "completed", Stdout: "HEAD_SHA=aaa111\n"}, nil
			case workflowrt.DevFlowOpenWIPPRNode:
				return microvm.Result{ID: "job-wip", State: "completed", Stdout: "HEAD_SHA=aaa112\n"}, nil
			case "implement":
				decoded := flowtest.DecodePromptFromCommand(t, call.Req.Command)
				if !strings.Contains(decoded, "Fast-Track Improvement") || !strings.Contains(decoded, "demo_mode=none") {
					t.Errorf("implement prompt missing fast-track/no-demo guidance:\n%s", decoded)
				}
				return microvm.Result{
					ID:    "job-impl",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status:   "SUCCESS",
						Response: "Added long-press hold threshold before drag-reorder activates.",
					}),
				}, nil
			case "push-pr":
				return microvm.Result{
					ID:     "job-push",
					State:  "completed",
					Stdout: "HEAD_SHA=bbb222\nCHANGED_FILES=Sources/PolestrApp/Workspace/RoutineEntryCardView+Controls.swift\n",
				}, nil
			case "code-review":
				decoded := flowtest.DecodePromptFromCommand(t, call.Req.Command)
				if !strings.Contains(decoded, "Fast-Track Improvement") {
					t.Errorf("code-review prompt missing fast-track mode:\n%s", decoded)
				}
				revJSON := flowtest.MustJSON(t, workflowrt.ReviewVerdict{
					Verdict: "approve",
					Summary: "Clean fast-track improvement with unit tests.",
				})
				return microvm.Result{
					ID:    "job-review",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status:           "SUCCESS",
						Response:         revJSON,
						StructuredOutput: json.RawMessage(revJSON),
					}),
				}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q called in fast-track no-demo flow", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	lin := &flowtest.FakeLinearClient{
		Issue: linear.Issue{
			ID:          "uuid-523",
			Identifier:  "SAC-523",
			Title:       "Require long-press hold on drag handle",
			Description: "Make drag-reorder require a deliberate hold.\n<!-- hatchery:demo-mode:none -->",
			URL:         "https://linear.app/sachinkundu/issue/SAC-523",
		},
	}
	fg := &flowtest.FakeForgeProvider{
		CiResponses: []forge.CIStatus{{State: forge.CIStateSuccess, Summary: "CI green"}},
	}

	rt := workflowrt.Runtime{
		Sandbox: sandbox,
		Linear:  lin,
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		Prompts: flowtest.MustTestPrompts(t),
	}
	in := workflowrt.DevFlowInput{
		IssueID:      "SAC-523",
		Title:        "Require long-press hold on drag handle",
		GitProvider:  "forgejo",
		GitRemote:    "https://forgejo.example/sachin/polestr.git",
		Repo:         "sachin/polestr",
		BaseBranch:   "main",
		FastTrack:    true,
		WaitForHuman: false,
	}.WithDefaults()

	ctx := &flowtest.FakeDurableContext{RunID: "run-fast-track-none"}
	state, err := handleIntake(ctx, in, rt)
	if err != nil {
		t.Fatalf("handleIntake: %v", err)
	}
	if !state.FastTrack || state.DemoMode != workflowrt.DemoModeNone {
		t.Fatalf("intake state = (fast_track=%v, demo_mode=%q), want (true, none)", state.FastTrack, state.DemoMode)
	}

	ctx.ParentState = state
	state, err = runTestPlanningDAG(ctx, in, rt)
	if err != nil {
		t.Fatalf("planning stages: %v", err)
	}
	ctx.ParentState = state
	state, err = handlePlanDemo(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handlePlanDemo: %v", err)
	}
	ctx.ParentState = state
	state, err = handleOpenWIPPR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleOpenWIPPR: %v", err)
	}
	ctx.ParentState = state
	state, err = handleApplyChange(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleApplyChange: %v", err)
	}
	ctx.ParentState = state
	state, err = handleCIAndFix(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleCIAndFix: %v", err)
	}
	ctx.ParentState = state
	state, err = handleCodeReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleCodeReview: %v", err)
	}
	ctx.ParentState = state
	state, err = handlePRReview(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handlePRReview: %v", err)
	}
	ctx.ParentState = state
	state, err = handleArchiveChange(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleArchiveChange: %v", err)
	}
	ctx.ParentState = state
	state, err = HandleConclude(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("HandleConclude: %v", err)
	}

	for _, wantTrace := range []string{
		"demo-mode:triage:none",
		"skip:propose-and-review:fast-track",
		"skip:design-and-review:fast-track",
		"skip:specs-and-tasks:fast-track",
		"skip:plan-demo:no-demo",
		"demo-verify:1:skip-no-demo",
		"pr:body-updated:no-demo",
		"skip:archive-change:fast-track",
		"linear:Done",
	} {
		if !slices.Contains(state.Trace, wantTrace) {
			t.Errorf("missing expected trace %q in %v", wantTrace, state.Trace)
		}
	}
	if len(fg.UpdatedPRBodies) == 0 || !strings.Contains(fg.UpdatedPRBodies[len(fg.UpdatedPRBodies)-1], "Fast-Track Improvement") || !strings.Contains(fg.UpdatedPRBodies[len(fg.UpdatedPRBodies)-1], "demo_mode=none") {
		t.Fatalf("unexpected no-demo PR bodies:\n%v", fg.UpdatedPRBodies)
	}
	if !strings.Contains(state.Report, "Fast-Track Improvement (`demo_mode=none`)") {
		t.Fatalf("unexpected completion report:\n%s", state.Report)
	}
}

func TestDevFlowFastTrackPlanDemoClassifiesSnapshot(t *testing.T) {
	sandbox := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage != "plan-demo" {
				t.Fatalf("unexpected stage %q", call.Stage)
			}
			verdictJSON := flowtest.MustJSON(t, fastTrackDemoPlanVerdict{
				DemoMode: workflowrt.DemoModeSnapshot,
				Reason:   "Static card badge spacing changed on a single screen.",
				DemoPlan: "Capture 1 PNG screenshot of Routine Editor showing updated spacing.",
			})
			return microvm.Result{
				ID:    "job-plan-demo-ft",
				State: "completed",
				Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
					Status:           "SUCCESS",
					Response:         verdictJSON,
					StructuredOutput: json.RawMessage(verdictJSON),
				}),
			}, nil
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sandbox,
		Prompts: flowtest.MustTestPrompts(t),
	}
	in := workflowrt.DevFlowInput{
		IssueID:   "SAC-524",
		Title:     "Tighten routine badge spacing",
		Repo:      "sachin/polestr",
		FastTrack: true,
	}.WithDefaults()
	ctx := &flowtest.FakeDurableContext{RunID: "run-fast-track-snapshot"}
	ctx.ParentState = workflowrt.DevFlowState{
		IssueID:        "SAC-524",
		Title:          "Tighten routine badge spacing",
		Repo:           "sachin/polestr",
		BaseBranch:     "main",
		FastTrack:      true,
		WorkspaceJobID: "job-intake",
	}

	state, err := handlePlanDemo(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handlePlanDemo: %v", err)
	}
	if state.DemoMode != workflowrt.DemoModeSnapshot {
		t.Fatalf("DemoMode = %q, want snapshot", state.DemoMode)
	}
	if !strings.Contains(state.FastTrackDemoPlan, "Capture 1 PNG screenshot") {
		t.Fatalf("unexpected FastTrackDemoPlan: %q", state.FastTrackDemoPlan)
	}
	if !slices.Contains(state.Trace, "plan-demo:fast-track:snapshot") {
		t.Fatalf("missing trace plan-demo:fast-track:snapshot in %v", state.Trace)
	}
}

func TestDevFlowFastTrackStartReasoningAndCommentOverride(t *testing.T) {
	newSandbox := func() *flowtest.FakeSandboxRunner {
		return &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "intake":
					return microvm.Result{ID: "job-intake", State: "completed", Stdout: "HEAD_SHA=aaa111\n"}, nil
				case workflowrt.DevFlowOpenWIPPRNode:
					return microvm.Result{ID: "job-wip", State: "completed", Stdout: "HEAD_SHA=aaa112\n"}, nil
				default:
					return microvm.Result{ID: "job-other", State: "completed"}, nil
				}
			},
		}
	}

	t.Run("fast-track intake posts human-readable reasoning and WIP PR includes demo decision", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			IssueContext: &linear.IssueContext{
				Issue: linear.Issue{
					ID:         "uuid-524",
					Identifier: "SAC-524",
					Title:      "Collapse Quick Frame header",
					URL:        "https://linear.app/sachinkundu/issue/SAC-524",
					Labels:     []linear.IssueLabel{{Name: "User Feedback"}, {Name: "Improvement"}},
				},
			},
		}
		fg := &flowtest.FakeForgeProvider{}
		rt := workflowrt.Runtime{
			Sandbox: newSandbox(),
			Linear:  lin,
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
			Prompts: flowtest.MustTestPrompts(t),
		}
		in := workflowrt.DevFlowInput{
			IssueID:         "SAC-524",
			Title:           "Collapse Quick Frame header",
			GitProvider:     "forgejo",
			GitRemote:       "https://forgejo.example/sachin/polestr.git",
			Repo:            "sachin/polestr",
			BaseBranch:      "main",
			FastTrack:       true,
			FastTrackReason: "labeled Improvement without Feature",
		}.WithDefaults()

		ctx := &flowtest.FakeDurableContext{RunID: "run-ft-reason"}
		state, err := handleIntake(ctx, in, rt)
		if err != nil {
			t.Fatalf("handleIntake: %v", err)
		}
		if !state.FastTrack {
			t.Fatal("expected state.FastTrack=true")
		}
		if len(lin.CreatedComments) != 1 {
			t.Fatalf("CreatedComments = %d, want 1", len(lin.CreatedComments))
		}
		body := lin.CreatedComments[0].Body
		if !strings.Contains(body, "fast-track mode") || !strings.Contains(body, "Improvement") || !strings.Contains(body, "Feature") {
			t.Fatalf("expected human-readable fast-track explanation, got:\n%s", body)
		}
		if strings.Contains(body, "{") || strings.Contains(body, "fast_track") {
			t.Fatalf("fast-track comment should be human-readable prose, not JSON or raw keys:\n%s", body)
		}
		if !slices.Contains(state.Trace, "linear:fast-track-notice") {
			t.Fatalf("missing linear:fast-track-notice trace in %v", state.Trace)
		}

		// Open WIP PR should also include human-readable visual demo reasoning once plan-demo runs.
		state.DemoMode = workflowrt.DemoModeSnapshot
		state.DemoModeReason = "Layout changes on the Routine screen are best proven with two static screenshots."
		ctx.ParentState = state
		if _, err := handleOpenWIPPR(ctx, in, nil, rt); err != nil {
			t.Fatalf("handleOpenWIPPR: %v", err)
		}
		if len(lin.Moves) != 1 {
			t.Fatalf("Moves = %d, want 1", len(lin.Moves))
		}
		wipComment := lin.Moves[0].Comment.Body
		if !strings.Contains(wipComment, "Visual demo: **Snapshot**") || !strings.Contains(wipComment, "two static screenshots") {
			t.Fatalf("expected human-readable demo reasoning in WIP PR comment, got:\n%s", wipComment)
		}
	})

	t.Run("human comment in intake overrides fast-track to full dev-flow", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			IssueContext: &linear.IssueContext{
				Issue: linear.Issue{
					ID:         "uuid-524",
					Identifier: "SAC-524",
					Title:      "Collapse Quick Frame header",
					URL:        "https://linear.app/sachinkundu/issue/SAC-524",
					Labels:     []linear.IssueLabel{{Name: "User Feedback"}, {Name: "Improvement"}},
				},
				Comments: []linear.Comment{
					{ID: "c1", CreatedAt: "2026-12-15T18:19:52Z", User: &linear.Actor{ID: "u1", Name: "Sachin"}, Body: "Put details behind an edit button."},
					{ID: "c2", CreatedAt: "2026-12-15T18:20:16Z", User: &linear.Actor{ID: "u1", Name: "Sachin"}, Body: "This issue needs full dev flow cycle"},
				},
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: newSandbox(),
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
		}
		in := workflowrt.DevFlowInput{
			IssueID:         "SAC-524",
			Title:           "Collapse Quick Frame header",
			GitProvider:     "forgejo",
			GitRemote:       "https://forgejo.example/sachin/polestr.git",
			Repo:            "sachin/polestr",
			BaseBranch:      "main",
			FastTrack:       true,
			FastTrackReason: "labeled Improvement without Feature",
		}.WithDefaults()

		ctx := &flowtest.FakeDurableContext{RunID: "run-ft-override"}
		state, err := handleIntake(ctx, in, rt)
		if err != nil {
			t.Fatalf("handleIntake: %v", err)
		}
		if state.FastTrack {
			t.Fatal("expected state.FastTrack=false when human comment requested full dev flow")
		}
		if !slices.Contains(state.Trace, "fast-track:overridden-by-comment") {
			t.Fatalf("missing fast-track:overridden-by-comment trace in %v", state.Trace)
		}
		if len(lin.CreatedComments) != 0 {
			t.Fatalf("should not post fast-track notice when overridden, got %+v", lin.CreatedComments)
		}
		if len(lin.Moves) != 1 || lin.Moves[0].State != "Planning" {
			t.Fatalf("expected move to Planning, got %+v", lin.Moves)
		}
		if !strings.Contains(lin.Moves[0].Comment.Body, "full dev flow") || !strings.Contains(lin.Moves[0].Comment.Body, "comment") {
			t.Fatalf("expected override confirmation comment on Planning move, got:\n%s", lin.Moves[0].Comment.Body)
		}
	})

	t.Run("webhook-overridden full dev-flow posts confirmation comment on Planning move", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			IssueContext: &linear.IssueContext{
				Issue: linear.Issue{
					ID:         "uuid-524",
					Identifier: "SAC-524",
					Title:      "Collapse Quick Frame header",
					Labels:     []linear.IssueLabel{{Name: "Improvement"}},
				},
			},
		}
		rt := workflowrt.Runtime{
			Sandbox: newSandbox(),
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
		}
		in := workflowrt.DevFlowInput{
			IssueID:         "SAC-524",
			Title:           "Collapse Quick Frame header",
			GitProvider:     "forgejo",
			GitRemote:       "https://forgejo.example/sachin/polestr.git",
			Repo:            "sachin/polestr",
			BaseBranch:      "main",
			FastTrack:       false,
			FastTrackReason: "human comment requested full dev flow",
		}.WithDefaults()

		ctx := &flowtest.FakeDurableContext{RunID: "run-ft-webhook-override"}
		state, err := handleIntake(ctx, in, rt)
		if err != nil {
			t.Fatalf("handleIntake: %v", err)
		}
		if state.FastTrack {
			t.Fatal("expected state.FastTrack=false")
		}
		if len(lin.Moves) != 1 || lin.Moves[0].State != "Planning" || !strings.Contains(lin.Moves[0].Comment.Body, "full dev flow") {
			t.Fatalf("expected Planning move with override confirmation, got %+v", lin.Moves)
		}
	})
}
