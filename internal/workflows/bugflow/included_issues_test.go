package bugflow

import (
	"context"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/linear"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func TestBugFlow_BundledIncludedIssues_IntakePRConcludeTestingAndAbortRollback(t *testing.T) {
	proj := &linear.Project{ID: "proj-polestr", Name: "Polestr"}
	team := linear.Team{ID: "team-sac", Key: "SAC"}
	pngBytes := []byte("\x89PNG\r\n\x1a\nbug-crash-shot")

	primaryIC := linear.IssueContext{
		Issue: linear.Issue{
			ID:          "iss-580",
			Identifier:  "SAC-580",
			Title:       "Fix session timer crashes",
			URL:         "https://linear.app/team/issue/SAC-580",
			Project:     proj,
			Team:        team,
			Description: "Fixes SAC-581 and resolves `SAC-582`.",
		},
		Related: []linear.RelatedIssue{
			{
				ID:           "iss-599",
				Identifier:   "SAC-599",
				Title:        "Unrelated background note",
				State:        linear.WorkflowState{Name: "Backlog", Type: "backlog"},
				RelationKind: linear.RelationRelated,
			},
		},
	}

	lin := &flowtest.FakeLinearClient{
		IssueContextsByID: map[string]linear.IssueContext{
			"SAC-580": primaryIC,
			"SAC-581": {
				Issue: linear.Issue{
					ID:          "iss-581",
					Identifier:  "SAC-581",
					Title:       "Timer crash on background resume",
					Description: "Crash shot: ![Crash](https://uploads.linear.app/org/timer-crash.png)",
					State:       linear.WorkflowState{Name: "Triage", Type: "triage"},
					Project:     proj,
					Team:        team,
					Labels:      []linear.IssueLabel{{Name: "Bug"}},
				},
			},
			"SAC-582": {
				Issue: linear.Issue{
					ID:          "iss-582",
					Identifier:  "SAC-582",
					Title:       "Negative countdown flash",
					Description: "Timer displays -1s briefly.",
					State:       linear.WorkflowState{Name: "Todo", Type: "unstarted"},
					Project:     proj,
					Team:        team,
				},
			},
		},
		Uploads: map[string]flowtest.FakeLinearUpload{
			"https://uploads.linear.app/org/timer-crash.png": {Data: pngBytes, ContentType: "image/png"},
		},
	}

	rt := workflowrt.Runtime{
		Sandbox:       &flowtest.FakeSandboxRunner{},
		Linear:        lin,
		Prompts:       flowtest.MustTestPrompts(t),
		TrajectoryDir: t.TempDir(),
	}
	in := workflowrt.DevFlowInput{
		IssueID:    "SAC-580",
		Repo:       "sachin/polestr",
		GitRemote:  "https://git.local/sachin/polestr.git",
		BaseBranch: "main",
	}

	state, err := handleBugIntake(flowtest.NewFakeHatchetContext(context.Background(), "run-bug-bundled"), in, rt)
	if err != nil {
		t.Fatalf("handleBugIntake: %v", err)
	}
	if !slices.Equal(state.IncludedIssueIDs, []string{"SAC-581", "SAC-582"}) {
		t.Fatalf("IncludedIssueIDs = %v, want [SAC-581 SAC-582]", state.IncludedIssueIDs)
	}
	if !slices.Equal(state.IncludedIssuesStarted, []string{"SAC-581"}) {
		t.Fatalf("IncludedIssuesStarted = %v, want [SAC-581]", state.IncludedIssuesStarted)
	}

	// Render bug reproducer, fixer, and reviewer prompts and confirm mandatory AC section + hydrated screenshot.
	for name, renderFn := range map[string]func() (string, error){
		"reproducer": func() (string, error) {
			return rt.RenderPrompt(prompts.BugReproducer, bugReproducerPromptData(state, ""))
		},
		"fixer":    func() (string, error) { return rt.RenderPrompt(prompts.BugFixer, bugFixerPromptData(state, "")) },
		"reviewer": func() (string, error) { return rt.RenderPrompt(prompts.BugReviewer, bugReviewerPromptData(state, 1)) },
	} {
		out, renderErr := renderFn()
		if renderErr != nil {
			t.Fatalf("render %s: %v", name, renderErr)
		}
		for _, want := range []string{
			"## Included Issues — Mandatory Acceptance Criteria",
			"SAC-581",
			"SAC-582",
			"$HATCHERY_SCRATCH_DIR/linear/SAC-581.md",
			"$HATCHERY_SCRATCH_DIR/linear/attachments/timer-crash.png",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("bug %s prompt missing %q", name, want)
			}
		}
	}

	// Verify bug draft PR body includes Closes block.
	draftBody := buildBugDraftPRBody(state)
	if !strings.Contains(draftBody, "- Closes SAC-581") || !strings.Contains(draftBody, "- Closes SAC-582") {
		t.Fatalf("bug draft PR body missing Closes section:\n%s", draftBody)
	}

	// Verify HandleBugConclude moves primary AND admitted included issues to Testing (not Done),
	// and never touches plain Related SAC-599.
	lin.Moves = nil
	lin.CreatedComments = nil
	lin.IssuesByID = map[string]linear.Issue{
		"SAC-581": {Identifier: "SAC-581", State: linear.WorkflowState{Name: "In Progress", Type: "started"}, Project: proj, Team: team},
		"SAC-582": {Identifier: "SAC-582", State: linear.WorkflowState{Name: "Todo", Type: "unstarted"}, Project: proj, Team: team},
		"SAC-599": {Identifier: "SAC-599", State: linear.WorkflowState{Name: "Backlog", Type: "backlog"}, Project: proj, Team: team},
	}
	state.PRNumber = 44
	state.PRURL = "https://forgejo.local/sachin/polestr/pulls/44"
	state.AutoMerged = true

	dctx := &flowtest.FakeDurableContext{ParentState: state}
	concluded, err := HandleBugConclude(dctx, in, nil, rt)
	if err != nil {
		t.Fatalf("HandleBugConclude: %v", err)
	}
	if !strings.Contains(concluded.Report, "`SAC-581`, `SAC-582`") {
		t.Fatalf("bug completion report missing included issues line:\n%s", concluded.Report)
	}
	movedStates := make(map[string]string)
	for _, m := range lin.Moves {
		movedStates[m.IssueID] = m.State
		if m.IssueID == "SAC-599" {
			t.Fatalf("plain Related issue SAC-599 must NEVER be moved at bug conclude: %+v", m)
		}
	}
	for _, id := range []string{"SAC-580", "SAC-581", "SAC-582"} {
		if movedStates[id] != "Testing" {
			t.Errorf("issue %s state = %q, want Testing (moves: %+v)", id, movedStates[id], lin.Moves)
		}
	}

	// Verify reproduce gate /abort rolls back SAC-581 (started at intake) to Backlog, leaving SAC-582 untouched.
	lin.Moves = nil
	dctxAbort := &flowtest.FakeDurableContext{
		WaitResults: []any{workflowrt.HumanGateResponse{Action: "abort", Feedback: "not a bug"}},
	}
	abortState := state
	_, err = escalateBugReproGate(dctxAbort, rt, workflowrt.DevFlowInput{WaitForHuman: true}, &abortState, bugReproVerdict{Summary: "cannot repro"}, 1)
	if err == nil || !strings.Contains(err.Error(), "aborted at reproduce gate") {
		t.Fatalf("expected bug repro abort error, got %v", err)
	}
	var rolledBack bool
	for _, m := range lin.Moves {
		if m.IssueID == "SAC-581" && m.State == "Backlog" {
			rolledBack = true
		}
		if m.IssueID == "SAC-582" {
			t.Fatalf("SAC-582 was not started by Hatchery and must not be rolled back: %+v", m)
		}
	}
	if !rolledBack {
		t.Fatalf("expected SAC-581 rolled back to Backlog on repro abort, moves: %+v", lin.Moves)
	}
}
