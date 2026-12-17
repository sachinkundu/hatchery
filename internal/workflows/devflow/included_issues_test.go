package devflow

import (
	"context"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func TestDevFlow_BundledIncludedIssues_IntakePRConcludeAndNoRelatedAutoClose(t *testing.T) {
	proj := &linear.Project{ID: "proj-polestr", Name: "Polestr"}
	team := linear.Team{ID: "team-sac", Key: "SAC"}
	pngBytes := []byte("\x89PNG\r\n\x1a\ntestflight-shot")

	primaryIC := linear.IssueContext{
		Issue: linear.Issue{
			ID:         "iss-569",
			Identifier: "SAC-569",
			Title:      "Single-pass onboarding polish",
			URL:        "https://linear.app/team/issue/SAC-569",
			Project:    proj,
			Team:       team,
			Description: "Bundle two polish fixes:\n" +
				"- Closes `SAC-564`\n" +
				"- Fixes [SAC-565](https://linear.app/team/issue/SAC-565)\n",
		},
		// SAC-599 is a plain Related link (NOT in Closes/Fixes) and must NEVER be auto-closed.
		Related: []linear.RelatedIssue{
			{
				ID:           "iss-599",
				Identifier:   "SAC-599",
				Title:        "Related telemetry tracking",
				State:        linear.WorkflowState{Name: "Backlog", Type: "backlog"},
				RelationKind: linear.RelationRelated,
			},
		},
	}

	lin := &flowtest.FakeLinearClient{
		IssueContextsByID: map[string]linear.IssueContext{
			"SAC-569": primaryIC,
			"SAC-564": {
				Issue: linear.Issue{
					ID:          "iss-564",
					Identifier:  "SAC-564",
					Title:       "Remove subtitle",
					Description: "Screenshot: ![Sub](https://uploads.linear.app/org/sub.png)",
					URL:         "https://linear.app/team/issue/SAC-564",
					State:       linear.WorkflowState{Name: "Backlog", Type: "backlog"},
					Project:     proj,
					Team:        team,
					Labels:      []linear.IssueLabel{{Name: "User Feedback"}},
				},
			},
			"SAC-565": {
				Issue: linear.Issue{
					ID:          "iss-565",
					Identifier:  "SAC-565",
					Title:       "Tighten spacing",
					Description: "Reduce vertical padding.",
					URL:         "https://linear.app/team/issue/SAC-565",
					State:       linear.WorkflowState{Name: "Todo", Type: "unstarted"},
					Project:     proj,
					Team:        team,
				},
			},
		},
		Uploads: map[string]flowtest.FakeLinearUpload{
			"https://uploads.linear.app/org/sub.png": {Data: pngBytes, ContentType: "image/png"},
		},
	}
	sandbox := &flowtest.FakeSandboxRunner{}
	rt := workflowrt.Runtime{
		Sandbox:       sandbox,
		Linear:        lin,
		Prompts:       flowtest.MustTestPrompts(t),
		TrajectoryDir: t.TempDir(),
	}
	in := workflowrt.DevFlowInput{
		IssueID:    "SAC-569",
		Repo:       "sachin/polestr",
		GitRemote:  "https://git.local/sachin/polestr.git",
		BaseBranch: "main",
	}

	state, err := handleIntake(flowtest.NewFakeHatchetContext(context.Background(), "run-dev-bundled"), in, rt)
	if err != nil {
		t.Fatalf("handleIntake: %v", err)
	}
	if !slices.Equal(state.IncludedIssueIDs, []string{"SAC-564", "SAC-565"}) {
		t.Fatalf("IncludedIssueIDs = %v, want [SAC-564 SAC-565]", state.IncludedIssueIDs)
	}
	if !slices.Equal(state.IncludedIssuesStarted, []string{"SAC-564"}) {
		t.Fatalf("IncludedIssuesStarted = %v, want [SAC-564]", state.IncludedIssuesStarted)
	}
	// Verify intake moved SAC-569 -> Planning, SAC-564 -> In Progress, and commented on SAC-565 (not moved).
	var moved564 bool
	for _, m := range lin.Moves {
		if m.IssueID == "SAC-564" && m.State == "In Progress" {
			moved564 = true
		}
		if m.IssueID == "SAC-565" || m.IssueID == "SAC-599" {
			t.Fatalf("unexpected move on %s during intake: %+v", m.IssueID, m)
		}
	}
	if !moved564 {
		t.Fatalf("expected SAC-564 moved to In Progress on intake, moves: %+v", lin.Moves)
	}
	if len(lin.CreatedComments) != 1 || lin.CreatedComments[0].IssueID != "SAC-565" {
		t.Fatalf("expected tracking comment on SAC-565, got %+v", lin.CreatedComments)
	}

	// Verify prompts render mandatory AC section and hydrated screenshot from included issue.
	propOut, err := rt.RenderPrompt(prompts.Proposer, state.ProposerPromptData(""))
	if err != nil {
		t.Fatalf("render proposer: %v", err)
	}
	for _, want := range []string{
		"## Included Issues — Mandatory Acceptance Criteria",
		"SAC-564",
		"$HATCHERY_SCRATCH_DIR/linear/SAC-564.md",
		"$HATCHERY_SCRATCH_DIR/linear/attachments/sub.png",
	} {
		if !strings.Contains(propOut, want) {
			t.Errorf("proposer prompt missing %q", want)
		}
	}

	// Verify all Code PR body variants include Closes directives.
	state.PRNumber = 88
	state.PRURL = "https://forgejo.local/sachin/polestr/pulls/88"
	for name, body := range map[string]string{
		"draft":      buildDraftPRBody(state),
		"demo":       formatDemoPRBody(state, "## Demo\nLooks great."),
		"fasttrack":  formatFastTrackNoDemoPRBody(state),
		"max-cycles": formatMaxImplCyclesHandoffPRBody(state),
	} {
		if !strings.Contains(body, "- Closes SAC-564") || !strings.Contains(body, "- Closes SAC-565") {
			t.Errorf("%s PR body missing Closes block:\n%s", name, body)
		}
	}

	// Simulate SAC-564 now in In Progress and conclude dev-flow -> Done.
	lin.Moves = nil
	lin.CreatedComments = nil
	lin.IssuesByID = map[string]linear.Issue{
		"SAC-564": {Identifier: "SAC-564", State: linear.WorkflowState{Name: "In Progress", Type: "started"}, Project: proj, Team: team},
		"SAC-565": {Identifier: "SAC-565", State: linear.WorkflowState{Name: "Todo", Type: "unstarted"}, Project: proj, Team: team},
		"SAC-599": {Identifier: "SAC-599", State: linear.WorkflowState{Name: "Backlog", Type: "backlog"}, Project: proj, Team: team},
	}

	dctx := &flowtest.FakeDurableContext{ParentState: state}
	concluded, err := HandleConclude(dctx, in, nil, rt)
	if err != nil {
		t.Fatalf("HandleConclude: %v", err)
	}
	if !strings.Contains(concluded.Report, "`SAC-564`, `SAC-565`") {
		t.Fatalf("completion report missing included issues line:\n%s", concluded.Report)
	}

	closedIDs := make(map[string]string)
	for _, m := range lin.Moves {
		closedIDs[m.IssueID] = m.State
		if m.IssueID == "SAC-599" {
			t.Fatalf("plain Related issue SAC-599 must NEVER be auto-closed: %+v", m)
		}
	}
	for _, id := range []string{"SAC-569", "SAC-564", "SAC-565"} {
		if closedIDs[id] != "Done" {
			t.Errorf("issue %s final state = %q, want Done (all moves: %+v)", id, closedIDs[id], lin.Moves)
		}
	}
}

func TestDevFlow_AbortAndPRClosed_RollbackIncludedIssuesStartedOnly(t *testing.T) {
	t.Run("ObservePRSurface PR closed rolls back IncludedIssuesStarted", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			IssuesByID: map[string]linear.Issue{
				"SAC-564": {Identifier: "SAC-564", State: linear.WorkflowState{Name: "In Progress", Type: "started"}},
				"SAC-565": {Identifier: "SAC-565", State: linear.WorkflowState{Name: "Todo", Type: "unstarted"}},
			},
		}
		prov := &flowtest.FakeForgeProvider{
			ActivitySteps: []forge.PRActivity{{
				PR: forge.PullRequest{Number: 12, State: "closed", Merged: false},
			}},
		}
		rt := workflowrt.Runtime{Linear: lin}
		state := workflowrt.DevFlowState{
			IssueID:               "SAC-569",
			Repo:                  "sachin/polestr",
			PRNumber:              12,
			IncludedIssueIDs:      []string{"SAC-564", "SAC-565"},
			IncludedIssuesStarted: []string{"SAC-564"},
		}
		_, err := ObservePRSurface(&flowtest.FakeDurableContext{}, rt, workflowrt.DevFlowInput{}, prov, state, "hatchery-bot")
		if err == nil || !strings.Contains(err.Error(), "PR closed without merging") {
			t.Fatalf("expected PR closed abort error, got %v", err)
		}
		assertRolledBackOnly(t, lin.Moves, "SAC-564", "SAC-565")
	})

	t.Run("observeArtifactPRSurface proposal PR closed rolls back IncludedIssuesStarted", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			IssuesByID: map[string]linear.Issue{
				"SAC-564": {Identifier: "SAC-564", State: linear.WorkflowState{Name: "In Progress", Type: "started"}},
			},
		}
		prov := &flowtest.FakeForgeProvider{
			ActivitySteps: []forge.PRActivity{{
				PR: forge.PullRequest{Number: 5, State: "closed", Merged: false},
			}},
		}
		rt := workflowrt.Runtime{Linear: lin}
		state := workflowrt.DevFlowState{
			IssueID:               "SAC-569",
			Repo:                  "sachin/polestr",
			ProposalPRNumber:      5,
			IncludedIssuesStarted: []string{"SAC-564"},
		}
		_, err := observeArtifactPRSurface(&flowtest.FakeDurableContext{}, rt, workflowrt.DevFlowInput{}, prov, state, proposalStageConfig(&state), "hatchery-bot")
		if err == nil || !strings.Contains(err.Error(), "closed without merging") {
			t.Fatalf("expected proposal PR closed abort error, got %v", err)
		}
		assertRolledBackOnly(t, lin.Moves, "SAC-564", "SAC-565")
	})

	t.Run("escalateCIFailure abort rolls back IncludedIssuesStarted", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			IssuesByID: map[string]linear.Issue{
				"SAC-564": {Identifier: "SAC-564", State: linear.WorkflowState{Name: "In Progress", Type: "started"}},
			},
		}
		rt := workflowrt.Runtime{Linear: lin}
		dctx := &flowtest.FakeDurableContext{
			WaitResults: []any{workflowrt.HumanGateResponse{Action: "abort", Feedback: "stop ci"}},
		}
		state := workflowrt.DevFlowState{
			IssueID:               "SAC-569",
			Branch:                "hatchery/sac-569",
			HeadSHA:               "abc123",
			IncludedIssuesStarted: []string{"SAC-564"},
		}
		_, err := escalateCIFailure(dctx, rt, workflowrt.DevFlowInput{WaitForHuman: true, MaxCICycles: 3}, nil, &state, "CI & Fixing", "failed", "logs")
		if err == nil || !strings.Contains(err.Error(), "aborted at CI escalation") {
			t.Fatalf("expected CI abort error, got %v", err)
		}
		assertRolledBackOnly(t, lin.Moves, "SAC-564", "SAC-565")
	})
}

func assertRolledBackOnly(t *testing.T, moves []flowtest.RecordedLinearMove, wantID, untouchedID string) {
	t.Helper()
	var rolledBack bool
	for _, m := range moves {
		if m.IssueID == wantID && m.State == "Backlog" {
			rolledBack = true
		}
		if m.IssueID == untouchedID {
			t.Fatalf("expected %s not to be touched on rollback, got move: %+v", untouchedID, m)
		}
	}
	if !rolledBack {
		t.Fatalf("expected %s rolled back to Backlog, moves: %+v", wantID, moves)
	}
}
