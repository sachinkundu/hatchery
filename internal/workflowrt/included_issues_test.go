package workflowrt

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/linear"
	"hatchery/internal/workflowrt/flowtest"
)

func unpackLinearBundleFiles(t *testing.T, rt Runtime, state DevFlowState) map[string][]byte {
	t.Helper()
	b64, err := LoadLinearContextBundleB64(rt.TrajectoryDir, state)
	if err != nil {
		t.Fatalf("LoadLinearContextBundleB64: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode b64: %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	files := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("tar read %s: %v", hdr.Name, err)
		}
		files[hdr.Name] = data
	}
	return files
}

func TestApplyLinearIssueContext_IncludedIssuesValidationAndHydration(t *testing.T) {
	projPolestr := &linear.Project{ID: "proj-1", Name: "Polestr"}
	projOther := &linear.Project{ID: "proj-2", Name: "Other"}
	teamSAC := linear.Team{ID: "team-1", Key: "SAC", Name: "Sachin"}
	pngBytes := []byte("\x89PNG\r\n\x1a\nincluded-screenshot-data")

	primaryIC := linear.IssueContext{
		Issue: linear.Issue{
			ID:         "iss-569",
			Identifier: "SAC-569",
			Title:      "Bundle UI polish fixes",
			URL:        "https://linear.app/team/issue/SAC-569",
			Project:    projPolestr,
			Team:       teamSAC,
			Description: "### 1. Remove subtitle — Closes `SAC-564`\n" +
				"- Fixes [SAC-565](https://linear.app/team/issue/SAC-565)\n" +
				"- Resolves SAC-566 (cross-project)\n" +
				"- Closes SAC-567 (epic container)\n" +
				"- Closes SAC-568 (already done)\n" +
				"- Closes SAC-570 (missing)\n" +
				"- Closes SAC-569 (self)\n" +
				"See also SAC-599 for background.",
		},
		// SAC-565 is also in Related (stub with fewer details); SAC-599 is plain Related only.
		Related: []linear.RelatedIssue{
			{
				ID:           "iss-565",
				Identifier:   "SAC-565",
				Title:        "Fix header spacing",
				Description:  "Short stub",
				State:        linear.WorkflowState{Name: "Todo", Type: "unstarted"},
				RelationKind: linear.RelationRelated,
			},
			{
				ID:           "iss-599",
				Identifier:   "SAC-599",
				Title:        "Plain related note",
				Description:  "Background only.",
				State:        linear.WorkflowState{Name: "Backlog", Type: "backlog"},
				RelationKind: linear.RelationRelated,
			},
		},
	}

	lin := &flowtest.FakeLinearClient{
		IssueContextsByID: map[string]linear.IssueContext{
			"SAC-564": {
				Issue: linear.Issue{
					ID:          "iss-564",
					Identifier:  "SAC-564",
					Title:       "Remove subtitle on home card",
					Description: "TestFlight screenshot: ![Subtitle](https://uploads.linear.app/org/subtitle-shot.png)",
					URL:         "https://linear.app/team/issue/SAC-564",
					State:       linear.WorkflowState{Name: "Backlog", Type: "backlog"},
					Project:     projPolestr,
					Team:        teamSAC,
					Labels:      []linear.IssueLabel{{Name: "User Feedback"}, {Name: "UI"}},
				},
				Comments: []linear.Comment{
					{ID: "c1", Body: "Confirmed on iPhone 16 Pro.", CreatedAt: "2026-12-16T10:00:00Z", User: &linear.Actor{Name: "Sachin"}},
				},
				Documents: []linear.LinearDocument{
					{ID: "doc-564", Title: "Subtitle Copy Notes", Content: "Remove subtitle completely.", URL: "https://linear.app/team/doc/subtitle"},
				},
				Attachments: []linear.IssueAttachment{
					{ID: "att-ext", Title: "Figma Frame", URL: "https://figma.com/file/subtitle"},
				},
			},
			"SAC-565": {
				Issue: linear.Issue{
					ID:          "iss-565",
					Identifier:  "SAC-565",
					Title:       "Fix header spacing",
					Description: "Full description with attachment link.",
					URL:         "https://linear.app/team/issue/SAC-565",
					State:       linear.WorkflowState{Name: "Todo", Type: "unstarted"},
					Project:     projPolestr,
					Team:        teamSAC,
					Labels:      []linear.IssueLabel{{Name: "Polish"}},
				},
				Comments: []linear.Comment{
					{ID: "c2", Body: "Use 12pt spacing.", CreatedAt: "2026-12-16T11:00:00Z", User: &linear.Actor{Name: "Sachin"}},
				},
				Attachments: []linear.IssueAttachment{
					{ID: "att-up", Title: "header.png", URL: "https://uploads.linear.app/org/header.png"},
				},
			},
			"SAC-566": {
				Issue: linear.Issue{
					ID:         "iss-566",
					Identifier: "SAC-566",
					Title:      "Different project ticket",
					State:      linear.WorkflowState{Name: "Backlog", Type: "backlog"},
					Project:    projOther,
					Team:       teamSAC,
				},
			},
			"SAC-567": {
				Issue: linear.Issue{
					ID:         "iss-567",
					Identifier: "SAC-567",
					Title:      "Parent container",
					State:      linear.WorkflowState{Name: "In Progress", Type: "started"},
					Project:    projPolestr,
					Team:       teamSAC,
					ChildCount: 2,
				},
			},
			"SAC-568": {
				Issue: linear.Issue{
					ID:         "iss-568",
					Identifier: "SAC-568",
					Title:      "Already completed",
					State:      linear.WorkflowState{Name: "Done", Type: "completed"},
					Project:    projPolestr,
					Team:       teamSAC,
				},
			},
		},
		GetErrByID: map[string]error{
			"SAC-570": errors.New("issue not found"),
		},
		Uploads: map[string]flowtest.FakeLinearUpload{
			"https://uploads.linear.app/org/subtitle-shot.png": {Data: pngBytes, ContentType: "image/png"},
			"https://uploads.linear.app/org/header.png":        {Data: pngBytes, ContentType: "image/png"},
		},
	}

	fctx := flowtest.NewFakeHatchetContext(context.Background(), "run-inc-1")
	rt := Runtime{Linear: lin, TrajectoryDir: t.TempDir()}
	state := DevFlowState{IssueID: "SAC-569"}

	admitted, err := ApplyLinearIssueContextWithIncluded(fctx, rt, &state, primaryIC)
	if err != nil {
		t.Fatalf("ApplyLinearIssueContextWithIncluded: %v", err)
	}
	if len(admitted) != 2 {
		t.Fatalf("admitted count = %d, want 2", len(admitted))
	}
	if !slices.Equal(state.IncludedIssueIDs, []string{"SAC-564", "SAC-565"}) {
		t.Fatalf("IncludedIssueIDs = %v, want [SAC-564 SAC-565]", state.IncludedIssueIDs)
	}
	if state.IncludedIssueProject != "proj-1" || state.IncludedIssueTeam != "team-1" {
		t.Fatalf("scope = (%q, %q), want (proj-1, team-1)", state.IncludedIssueProject, state.IncludedIssueTeam)
	}
	if !state.HasLinearContextFiles {
		t.Fatal("expected HasLinearContextFiles=true")
	}

	// Verify summary contains admitted issues, labels, file paths, and skipped warnings.
	for _, want := range []string{
		"SAC-564",
		"Remove subtitle on home card",
		"`User Feedback`, `UI`",
		"$HATCHERY_SCRATCH_DIR/linear/SAC-564.md",
		"SAC-565",
		"$HATCHERY_SCRATCH_DIR/linear/SAC-565.md",
		"Skipped `Closes`/`Fixes`/`Resolves` candidates",
		"SAC-566",
		"outside primary issue project/team scope",
		"SAC-567",
		"container/Epic",
		"SAC-568",
		"already in terminal state",
		"SAC-570",
		"fetch failed",
	} {
		if !strings.Contains(state.IncludedIssuesSummary, want) {
			t.Errorf("IncludedIssuesSummary missing %q\nfull:\n%s", want, state.IncludedIssuesSummary)
		}
	}

	// Verify tar.gz bundle contains SAC-564.md (even without Related link!), merged SAC-565.md,
	// SAC-599.md, SAC-564 doc, and BOTH uploads.linear.app screenshots!
	files := unpackLinearBundleFiles(t, rt, state)
	for _, wantFile := range []string{
		"SAC-564.md",
		"SAC-565.md",
		"SAC-599.md",
		"docs/subtitle-copy-notes.md",
		"attachments/subtitle-shot.png",
		"attachments/header.png",
	} {
		if _, ok := files[wantFile]; !ok {
			t.Errorf("bundle missing %q (keys: %v)", wantFile, slices.Sorted(func(yield func(string) bool) {
				for k := range files {
					if !yield(k) {
						return
					}
				}
			}))
		}
	}
	if md564 := string(files["SAC-564.md"]); !strings.Contains(md564, "Confirmed on iPhone 16 Pro.") || !strings.Contains(md564, "Included (Closes)") {
		t.Errorf("SAC-564.md missing full content:\n%s", md564)
	}
	if md565 := string(files["SAC-565.md"]); !strings.Contains(md565, "Included (Closes), Related") || !strings.Contains(md565, "Use 12pt spacing.") || !strings.Contains(md565, "Polish") {
		t.Errorf("SAC-565.md did not merge richer included data cleanly:\n%s", md565)
	}
	if !strings.Contains(state.IssueLinks, "attachments/subtitle-shot.png") || !strings.Contains(state.IssueLinks, "https://figma.com/file/subtitle") {
		t.Errorf("IssueLinks missing hydrated attachment/external link from included issue:\n%s", state.IssueLinks)
	}
	// Verify warnings were logged.
	logs := fctx.AllLogs()
	for _, id := range []string{"SAC-566", "SAC-567", "SAC-568", "SAC-570"} {
		if !strings.Contains(logs, id) {
			t.Errorf("expected warning log for %s, logs:\n%s", id, logs)
		}
	}
}

func TestApplyLinearIssueContext_TeamScopeFallbackAndMaxCap(t *testing.T) {
	// Primary has NO Project -> must match Team (by Key fallback when ID empty).
	var desc strings.Builder
	contexts := make(map[string]linear.IssueContext)
	for i := 1; i <= MaxIncludedIssues+2; i++ {
		id := fmt.Sprintf("SAC-%d", 600+i)
		fmt.Fprintf(&desc, "- Closes %s\n", id)
		contexts[id] = linear.IssueContext{
			Issue: linear.Issue{
				ID:         fmt.Sprintf("iss-%d", 600+i),
				Identifier: id,
				Title:      "Bundled item",
				State:      linear.WorkflowState{Name: "Backlog", Type: "backlog"},
				Team:       linear.Team{Key: "sac"},
			},
		}
	}
	// Add a cross-team candidate at the start to ensure it's rejected before consuming cap?
	// Note: cap applies to candidate list length (first 15 parsed candidates).
	primaryIC := linear.IssueContext{
		Issue: linear.Issue{
			ID:          "iss-600",
			Identifier:  "SAC-600",
			Title:       "Team scoped bundle",
			Description: desc.String(),
			Team:        linear.Team{Key: "SAC"},
		},
	}
	lin := &flowtest.FakeLinearClient{IssueContextsByID: contexts}
	rt := Runtime{Linear: lin, TrajectoryDir: t.TempDir()}
	state := DevFlowState{IssueID: "SAC-600"}

	if err := ApplyLinearIssueContext(context.Background(), rt, &state, primaryIC); err != nil {
		t.Fatalf("ApplyLinearIssueContext: %v", err)
	}
	if len(state.IncludedIssueIDs) != MaxIncludedIssues {
		t.Fatalf("IncludedIssueIDs len = %d, want %d", len(state.IncludedIssueIDs), MaxIncludedIssues)
	}
	if !strings.Contains(state.IncludedIssuesSummary, "SAC-616") || !strings.Contains(state.IncludedIssuesSummary, "exceeded max included issues cap") {
		t.Fatalf("expected overflow cap warning in summary:\n%s", state.IncludedIssuesSummary)
	}

	// Cross-team rejection when all candidates fail -> IncludedIssuesSummary stays empty,
	// warning recorded in IssueLinks.
	linMismatch := &flowtest.FakeLinearClient{
		IssueContextsByID: map[string]linear.IssueContext{
			"ENG-1": {
				Issue: linear.Issue{
					ID:         "iss-eng-1",
					Identifier: "ENG-1",
					Title:      "Other team",
					State:      linear.WorkflowState{Name: "Backlog", Type: "backlog"},
					Team:       linear.Team{Key: "ENG"},
				},
			},
		},
	}
	stateMismatch := DevFlowState{IssueID: "SAC-600"}
	mismatchIC := linear.IssueContext{
		Issue: linear.Issue{
			ID:          "iss-600",
			Identifier:  "SAC-600",
			Description: "Closes ENG-1",
			Team:        linear.Team{Key: "SAC"},
		},
	}
	if err := ApplyLinearIssueContext(context.Background(), Runtime{Linear: linMismatch}, &stateMismatch, mismatchIC); err != nil {
		t.Fatalf("ApplyLinearIssueContext mismatch: %v", err)
	}
	if len(stateMismatch.IncludedIssueIDs) != 0 || stateMismatch.IncludedIssuesSummary != "" {
		t.Fatalf("expected zero admitted issues, got ids=%v summary=%q", stateMismatch.IncludedIssueIDs, stateMismatch.IncludedIssuesSummary)
	}
	if !strings.Contains(stateMismatch.IssueLinks, "Skipped Bundled Issue Directives") || !strings.Contains(stateMismatch.IssueLinks, "ENG-1") {
		t.Fatalf("expected skipped directive warning in IssueLinks, got %q", stateMismatch.IssueLinks)
	}
}

func TestMirrorConcludeAndRollbackIncludedIssues(t *testing.T) {
	proj := &linear.Project{ID: "proj-1", Name: "Polestr"}
	team := linear.Team{ID: "team-1", Key: "SAC"}

	t.Run("intake mirrors Backlog/Triage to In Progress and comments on Todo without failing on partial error", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			MoveErrByID: map[string]error{"SAC-566": errors.New("rate limited")},
		}
		rt := Runtime{Linear: lin}
		fctx := flowtest.NewFakeHatchetContext(context.Background(), "run-mirror")
		state := DevFlowState{
			IssueID:          "SAC-569",
			Title:            "Polish home screen",
			IssueURL:         "https://linear.app/team/issue/SAC-569",
			IncludedIssueIDs: []string{"SAC-564", "SAC-565", "SAC-566", "SAC-567"},
		}
		admitted := []linear.IssueContext{
			{Issue: linear.Issue{Identifier: "SAC-564", State: linear.WorkflowState{Name: "Backlog", Type: "backlog"}}},
			{Issue: linear.Issue{Identifier: "SAC-565", State: linear.WorkflowState{Name: "Triage", Type: "triage"}}},
			{Issue: linear.Issue{Identifier: "SAC-566", State: linear.WorkflowState{Name: "Backlog", Type: "backlog"}}},
			{Issue: linear.Issue{Identifier: "SAC-567", State: linear.WorkflowState{Name: "Todo", Type: "unstarted"}}},
		}

		rt.MirrorIncludedIssuesOnIntake(fctx, &state, admitted)

		if !slices.Equal(state.IncludedIssuesStarted, []string{"SAC-564", "SAC-565"}) {
			t.Fatalf("IncludedIssuesStarted = %v, want [SAC-564 SAC-565]", state.IncludedIssuesStarted)
		}
		if len(lin.Moves) != 2 || lin.Moves[0].IssueID != "SAC-564" || lin.Moves[0].State != "In Progress" || lin.Moves[1].IssueID != "SAC-565" || lin.Moves[1].State != "In Progress" {
			t.Fatalf("unexpected moves: %+v", lin.Moves)
		}
		if len(lin.CreatedComments) != 1 || lin.CreatedComments[0].IssueID != "SAC-567" || !strings.Contains(lin.CreatedComments[0].Body, "SAC-569") {
			t.Fatalf("unexpected comments: %+v", lin.CreatedComments)
		}
		if !strings.Contains(fctx.AllLogs(), "SAC-566") {
			t.Fatalf("expected warning log for failed SAC-566 move, got:\n%s", fctx.AllLogs())
		}
	})

	t.Run("conclude re-verifies scope/container/terminal and reports partial failures without error", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			IssuesByID: map[string]linear.Issue{
				"SAC-564": {Identifier: "SAC-564", State: linear.WorkflowState{Name: "In Progress", Type: "started"}, Project: proj, Team: team},
				"SAC-565": {Identifier: "SAC-565", State: linear.WorkflowState{Name: "Done", Type: "completed"}, Project: proj, Team: team},
				"SAC-566": {Identifier: "SAC-566", State: linear.WorkflowState{Name: "In Progress", Type: "started"}, Project: &linear.Project{ID: "proj-other", Name: "Other"}, Team: team},
				"SAC-567": {Identifier: "SAC-567", State: linear.WorkflowState{Name: "In Progress", Type: "started"}, Project: proj, Team: team, ChildCount: 3},
				"SAC-568": {Identifier: "SAC-568", State: linear.WorkflowState{Name: "In Progress", Type: "started"}, Project: proj, Team: team},
			},
			MoveErrByID: map[string]error{"SAC-568": errors.New("linear 500")},
		}
		rt := Runtime{Linear: lin}
		fctx := flowtest.NewFakeHatchetContext(context.Background(), "run-conclude")
		state := DevFlowState{
			IssueID:              "SAC-569",
			IssueURL:             "https://linear.app/team/issue/SAC-569",
			PRNumber:             73,
			PRURL:                "https://forgejo.local/sachin/app/pulls/73",
			IncludedIssueIDs:     []string{"SAC-564", "SAC-565", "SAC-566", "SAC-567", "SAC-568"},
			IncludedIssueProject: "proj-1",
			IncludedIssueTeam:    "team-1",
		}

		rt.ConcludeIncludedIssues(fctx, &state, "Done", "Hatchery Concluder")

		if len(lin.Moves) != 1 || lin.Moves[0].IssueID != "SAC-564" || lin.Moves[0].State != "Done" {
			t.Fatalf("expected only SAC-564 moved to Done, got %+v", lin.Moves)
		}
		if !strings.Contains(lin.Moves[0].Comment.Body, "SAC-569") || !strings.Contains(lin.Moves[0].Comment.Body, "PR #73") {
			t.Fatalf("unexpected resolution comment: %q", lin.Moves[0].Comment.Body)
		}
		// SAC-565 was already terminal (no warning); SAC-566, SAC-567, SAC-568 should be warned on primary.
		if len(lin.CreatedComments) != 1 || lin.CreatedComments[0].IssueID != "SAC-569" {
			t.Fatalf("expected 1 warning comment on primary SAC-569, got %+v", lin.CreatedComments)
		}
		warn := lin.CreatedComments[0].Body
		for _, want := range []string{"SAC-566", "SAC-567", "SAC-568"} {
			if !strings.Contains(warn, want) {
				t.Errorf("warning comment missing %s:\n%s", want, warn)
			}
		}
		if strings.Contains(warn, "SAC-565") {
			t.Errorf("already-terminal SAC-565 should not be listed as failed:\n%s", warn)
		}
	})

	t.Run("rollback returns only IncludedIssuesStarted still in In Progress back to Backlog", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			IssuesByID: map[string]linear.Issue{
				"SAC-564": {Identifier: "SAC-564", State: linear.WorkflowState{Name: "In Progress", Type: "started"}},
				"SAC-565": {Identifier: "SAC-565", State: linear.WorkflowState{Name: "PR Review", Type: "started"}},
				"SAC-567": {Identifier: "SAC-567", State: linear.WorkflowState{Name: "In Progress", Type: "started"}},
			},
		}
		rt := Runtime{Linear: lin}
		fctx := flowtest.NewFakeHatchetContext(context.Background(), "run-rollback")
		state := DevFlowState{
			IssueID:               "SAC-569",
			IncludedIssueIDs:      []string{"SAC-564", "SAC-565", "SAC-567"},
			IncludedIssuesStarted: []string{"SAC-564", "SAC-565"},
		}

		rt.RollbackIncludedIssues(fctx, &state, "PR closed without merging")

		if len(lin.Moves) != 1 || lin.Moves[0].IssueID != "SAC-564" || lin.Moves[0].State != "Backlog" {
			t.Fatalf("expected only SAC-564 rolled back to Backlog, got %+v", lin.Moves)
		}
		if !strings.Contains(lin.Moves[0].Comment.Body, "SAC-569") || !strings.Contains(lin.Moves[0].Comment.Body, "Backlog") {
			t.Fatalf("unexpected rollback comment: %q", lin.Moves[0].Comment.Body)
		}
	})

	t.Run("auth escalation abort triggers included issue rollback", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{
			IssuesByID: map[string]linear.Issue{
				"SAC-564": {Identifier: "SAC-564", State: linear.WorkflowState{Name: "In Progress", Type: "started"}},
			},
		}
		rt := Runtime{Linear: lin}
		dctx := &flowtest.FakeDurableContext{
			WaitResults: []any{HumanGateResponse{Action: "abort", Feedback: "canceling"}},
		}
		state := DevFlowState{
			IssueID:               "SAC-569",
			IncludedIssuesStarted: []string{"SAC-564"},
		}
		err := escalateAuthGateWithComment(dctx, rt, DevFlowInput{WaitForHuman: true}, &state, "In Progress", "auth expired")
		if err == nil || !strings.Contains(err.Error(), "aborted at auth escalation") {
			t.Fatalf("expected auth abort error, got %v", err)
		}
		var rolledBack bool
		for _, m := range lin.Moves {
			if m.IssueID == "SAC-564" && m.State == "Backlog" {
				rolledBack = true
			}
		}
		if !rolledBack {
			t.Fatalf("expected SAC-564 rolled back to Backlog on auth abort, moves: %+v", lin.Moves)
		}
	})
}

func TestFormatIncludedIssuesPRAndPromptBuilders(t *testing.T) {
	empty := DevFlowState{IssueID: "SAC-569"}
	if got := FormatIncludedIssuesPRSection(empty); got != "" {
		t.Fatalf("expected empty PR section, got %q", got)
	}
	if got := FormatIncludedIssuesReportLine(empty); got != "" {
		t.Fatalf("expected empty report line, got %q", got)
	}

	state := DevFlowState{
		IssueID:               "SAC-569",
		Title:                 "Bundle polish",
		IncludedIssueIDs:      []string{"SAC-564", "SAC-565"},
		IncludedIssuesSummary: "- **`SAC-564`** — Remove subtitle",
	}
	prSec := FormatIncludedIssuesPRSection(state)
	if !strings.Contains(prSec, "- Closes SAC-564") || !strings.Contains(prSec, "- Closes SAC-565") {
		t.Fatalf("unexpected PR section:\n%s", prSec)
	}
	repLine := FormatIncludedIssuesReportLine(state)
	if !strings.Contains(repLine, "`SAC-564`, `SAC-565`") {
		t.Fatalf("unexpected report line: %q", repLine)
	}

	if got := state.ProposerPromptData("").IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("ProposerPromptData.IncludedIssues = %q", got)
	}
	if got := state.ProposalReviewerPromptData().IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("ProposalReviewerPromptData.IncludedIssues = %q", got)
	}
	if got := state.DesignerPromptData("").IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("DesignerPromptData.IncludedIssues = %q", got)
	}
	if got := state.DesignReviewerPromptData().IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("DesignReviewerPromptData.IncludedIssues = %q", got)
	}
	if got := state.SpecTasksPromptData("").IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("SpecTasksPromptData.IncludedIssues = %q", got)
	}
	if got := state.SpecTasksReviewerPromptData().IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("SpecTasksReviewerPromptData.IncludedIssues = %q", got)
	}
	if got := state.DemoPlannerPromptData("").IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("DemoPlannerPromptData.IncludedIssues = %q", got)
	}
	if got := state.ImplementerPromptData("").IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("ImplementerPromptData.IncludedIssues = %q", got)
	}
	if got := state.CodeReviewerPromptData(1).IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("CodeReviewerPromptData.IncludedIssues = %q", got)
	}
	if got := state.DemoVerifierPromptData(1).IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("DemoVerifierPromptData.IncludedIssues = %q", got)
	}
	if got := state.PRFeedbackPromptData("fb", "", "").IncludedIssues; got != state.IncludedIssuesSummary {
		t.Errorf("PRFeedbackPromptData.IncludedIssues = %q", got)
	}
}

func TestIncludedIssues_ScopeAndErrorEdgeCases(t *testing.T) {
	// sameProjectScope / matchesIncludedScope edge cases (name fallback, nil project, team ID/Key).
	if !sameProjectScope(&linear.Project{Name: "Polestr"}, &linear.Project{Name: "polestr"}) {
		t.Error("expected case-insensitive project name match")
	}
	if sameProjectScope(&linear.Project{ID: "p1"}, nil) {
		t.Error("expected nil candidate project to fail scope check")
	}
	if !sameTeamScope(linear.Team{ID: "t1"}, linear.Team{ID: "t1"}) {
		t.Error("expected team ID match")
	}
	if matchesIncludedScope("Polestr", "", linear.Issue{Project: nil}) {
		t.Error("expected nil project to fail project scope")
	}
	if !matchesIncludedScope("Polestr", "", linear.Issue{Project: &linear.Project{Name: "polestr"}}) {
		t.Error("expected project name match in matchesIncludedScope")
	}
	if !matchesIncludedScope("", "team-1", linear.Issue{Team: linear.Team{ID: "team-1"}}) {
		t.Error("expected team ID match in matchesIncludedScope")
	}
	if !matchesIncludedScope("", "SAC", linear.Issue{Team: linear.Team{Key: "sac"}}) {
		t.Error("expected team Key match in matchesIncludedScope")
	}
	if matchesIncludedScope("", "SAC", linear.Issue{Team: linear.Team{Key: "ENG"}}) {
		t.Error("expected mismatched team Key to fail")
	}
	if matchesIncludedScope("", "", linear.Issue{Team: linear.Team{Key: "SAC"}}) {
		t.Error("expected empty scope to fail closed")
	}

	// MirrorIncludedIssuesOnIntake: GetIssue fallback when admitted slice is nil + comment error + GetIssue error.
	linMirror := &flowtest.FakeLinearClient{
		IssuesByID: map[string]linear.Issue{
			"SAC-10": {Identifier: "SAC-10", State: linear.WorkflowState{Name: "Todo", Type: "unstarted"}},
		},
		GetErrByID:           map[string]error{"SAC-11": errors.New("not found")},
		CreateCommentErrByID: map[string]error{"SAC-10": errors.New("comment failed")},
	}
	fctx := flowtest.NewFakeHatchetContext(context.Background(), "run-edge-mirror")
	stMirror := DevFlowState{IssueID: "SAC-1", IncludedIssueIDs: []string{"SAC-10", "SAC-11"}}
	Runtime{Linear: linMirror}.MirrorIncludedIssuesOnIntake(fctx, &stMirror, nil)
	if !strings.Contains(fctx.AllLogs(), "SAC-10") || !strings.Contains(fctx.AllLogs(), "SAC-11") {
		t.Errorf("expected mirror warnings for SAC-10 and SAC-11, got:\n%s", fctx.AllLogs())
	}

	// ConcludeIncludedIssues: missing scope on state -> fetches primary; if primary fetch fails -> fail-closed warning.
	linNoScope := &flowtest.FakeLinearClient{
		GetErrByID: map[string]error{"SAC-1": errors.New("primary fetch failed")},
	}
	fctxConclude := flowtest.NewFakeHatchetContext(context.Background(), "run-edge-conclude")
	stNoScope := DevFlowState{IssueID: "SAC-1", IncludedIssueIDs: []string{"SAC-2"}}
	Runtime{Linear: linNoScope}.ConcludeIncludedIssues(fctxConclude, &stNoScope, "Done", "Hatchery Concluder")
	if len(linNoScope.Moves) != 0 {
		t.Fatalf("expected zero moves when scope cannot be verified, got %+v", linNoScope.Moves)
	}
	if len(linNoScope.CreatedComments) != 1 || !strings.Contains(linNoScope.CreatedComments[0].Body, "SAC-2") {
		t.Fatalf("expected fail-closed warning comment on SAC-1, got %+v", linNoScope.CreatedComments)
	}

	// ConcludeIncludedIssues: scope fallback from primary GetIssue + re-fetch error on candidate.
	linScopeFallback := &flowtest.FakeLinearClient{
		IssuesByID: map[string]linear.Issue{
			"SAC-1": {Identifier: "SAC-1", Project: &linear.Project{ID: "p1", Name: "Polestr"}},
		},
		GetErrByID: map[string]error{"SAC-2": errors.New("gone")},
	}
	stFallback := DevFlowState{IssueID: "SAC-1", IncludedIssueIDs: []string{"SAC-2"}}
	Runtime{Linear: linScopeFallback}.ConcludeIncludedIssues(fctxConclude, &stFallback, "Done", "Hatchery Concluder")
	if len(linScopeFallback.CreatedComments) != 1 || !strings.Contains(linScopeFallback.CreatedComments[0].Body, "re-fetch failed") {
		t.Fatalf("expected re-fetch failure warning on SAC-1, got %+v", linScopeFallback.CreatedComments)
	}

	// RollbackIncludedIssues: fetch error and move error are logged best-effort.
	linRB := &flowtest.FakeLinearClient{
		IssuesByID: map[string]linear.Issue{
			"SAC-20": {Identifier: "SAC-20", State: linear.WorkflowState{Name: "In Progress"}},
		},
		GetErrByID:  map[string]error{"SAC-21": errors.New("fetch err")},
		MoveErrByID: map[string]error{"SAC-20": errors.New("move err")},
	}
	fctxRB := flowtest.NewFakeHatchetContext(context.Background(), "run-edge-rb")
	stRB := DevFlowState{IssueID: "SAC-1", IncludedIssuesStarted: []string{"SAC-20", "SAC-21"}}
	Runtime{Linear: linRB}.RollbackIncludedIssues(fctxRB, &stRB, "")
	if !strings.Contains(fctxRB.AllLogs(), "SAC-20") || !strings.Contains(fctxRB.AllLogs(), "SAC-21") {
		t.Errorf("expected rollback warnings for SAC-20 and SAC-21, got:\n%s", fctxRB.AllLogs())
	}

	// Comment formatting variants.
	if got := formatIncludedIssueResolvedComment(DevFlowState{IssueID: "SAC-1", PRNumber: 5}); !strings.Contains(got, "PR #5") {
		t.Errorf("unexpected PRNumber-only comment: %q", got)
	}
	if got := formatIncludedIssueResolvedComment(DevFlowState{IssueID: "SAC-1", PRURL: "https://pr/5"}); !strings.Contains(got, "https://pr/5") {
		t.Errorf("unexpected PRURL-only comment: %q", got)
	}
	if got := formatIncludedIssueResolvedComment(DevFlowState{IssueID: "SAC-1"}); got != "Resolved by `SAC-1`." {
		t.Errorf("unexpected bare resolved comment: %q", got)
	}
	if got := formatPrimaryIssueRef(DevFlowState{IssueID: "SAC-1"}); got != "`SAC-1`" {
		t.Errorf("unexpected bare primary ref: %q", got)
	}
}
