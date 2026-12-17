package devflow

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

func sampleLinearIssueContext() linear.IssueContext {
	return linear.IssueContext{
		Issue: linear.Issue{
			ID:          "iss-500",
			Identifier:  "SAC-500",
			Title:       "Implement offline sync queue",
			Description: "Build durable offline queue for mutations.",
			URL:         "https://linear.app/team/issue/SAC-500",
		},
		Comments: []linear.Comment{
			{
				ID:        "c-1",
				Body:      "Make sure retries use exponential backoff.\nCap at 5 attempts.",
				CreatedAt: "2026-12-11T10:30:00Z",
				User:      &linear.Actor{ID: "u-1", Name: "Sachin"},
			},
			{
				ID:        "c-2",
				Body:      "   ",
				CreatedAt: "2026-12-11T11:00:00Z",
				User:      &linear.Actor{ID: "u-1", Name: "Sachin"},
			},
			{
				ID:        "c-3",
				Body:      "Confirmed schema migration landed.",
				CreatedAt: "2026-12-12T07:15:00Z",
				BotActor:  &linear.Actor{ID: "b-1", Name: "Hatchery"},
			},
		},
		Epic: &linear.RelatedIssue{
			ID:           "iss-400",
			Identifier:   "SAC-400",
			Title:        "Offline-First Sync Engine",
			Description:  "Top-level architecture for offline sync across iOS and backend.",
			URL:          "https://linear.app/team/issue/SAC-400",
			State:        linear.WorkflowState{Name: "In Progress"},
			Labels:       []linear.IssueLabel{{Name: "Epic"}, {Name: "Sync"}},
			RelationKind: linear.RelationEpic,
			Comments: []linear.Comment{
				{ID: "ec-1", Body: "Prefer SQLite WAL journal mode.", CreatedAt: "2026-12-10T09:00:00Z", User: &linear.Actor{Name: "Sachin"}},
			},
		},
		Parent: &linear.RelatedIssue{
			ID:           "iss-490",
			Identifier:   "SAC-490",
			Title:        "Mutation Queue Feature",
			Description:  "Parent feature covering queue persistence and replay.",
			URL:          "https://linear.app/team/issue/SAC-490",
			State:        linear.WorkflowState{Name: "In Progress"},
			RelationKind: linear.RelationParent,
		},
		Related: []linear.RelatedIssue{
			{
				ID:           "iss-498",
				Identifier:   "SAC-498",
				Title:        "Define mutation schema",
				Description:  "Schema tables and indices.",
				URL:          "https://linear.app/team/issue/SAC-498",
				State:        linear.WorkflowState{Name: "Done"},
				RelationKind: linear.RelationBlockedBy,
			},
			{
				ID:           "iss-502",
				Identifier:   "SAC-502",
				Title:        "Sync status indicator UI",
				Description:  "Display pending count in toolbar once queue exists.",
				URL:          "https://linear.app/team/issue/SAC-502",
				State:        linear.WorkflowState{Name: "Todo"},
				RelationKind: linear.RelationBlocks,
			},
			{
				ID:           "iss-505",
				Identifier:   "SAC-505",
				Title:        "Sync telemetry counters",
				Description:  "",
				URL:          "https://linear.app/team/issue/SAC-505",
				State:        linear.WorkflowState{Name: "Backlog"},
				RelationKind: linear.RelationRelated,
			},
		},
	}
}

func TestHandleIntake_HydratesCommentsAndMaterializesLinearContext(t *testing.T) {
	ic := sampleLinearIssueContext()
	ic.Issue.Description = "Build durable offline queue per [Spec](https://uploads.linear.app/org/spec.pdf)."
	ic.Documents = []linear.LinearDocument{
		{ID: "doc-1", Title: "Queue Spec", Content: "# Queue Spec\nWAL mode required.", URL: "https://linear.app/team/document/queue"},
	}
	ic.Attachments = []linear.IssueAttachment{
		{ID: "att-1", Title: "Design Deck", URL: "https://www.figma.com/file/deck"},
	}
	lin := &flowtest.FakeLinearClient{
		IssueContext: &ic,
		Uploads: map[string]flowtest.FakeLinearUpload{
			"https://uploads.linear.app/org/spec.pdf": {
				Data:        []byte("%PDF-1.7 queue spec"),
				ContentType: "application/pdf",
			},
		},
	}
	sandbox := &flowtest.FakeSandboxRunner{}
	trajDir := t.TempDir()
	rt := workflowrt.Runtime{
		Sandbox:       sandbox,
		Linear:        lin,
		Prompts:       flowtest.MustTestPrompts(t),
		TrajectoryDir: trajDir,
	}

	in := workflowrt.DevFlowInput{
		IssueID:    "SAC-500",
		Title:      "Placeholder",
		Repo:       "sachin/demo",
		GitRemote:  "https://git.local/sachin/demo.git",
		BaseBranch: "main",
	}
	state, err := handleIntake(flowtest.NewFakeHatchetContext(context.Background(), "run-linear-context"), in, rt)
	if err != nil {
		t.Fatalf("handleIntake: %v", err)
	}

	if state.Title != "Implement offline sync queue" {
		t.Fatalf("expected hydrated title, got %q", state.Title)
	}
	if !strings.Contains(state.IssueComments, "exponential backoff") || !strings.Contains(state.IssueComments, "Hatchery (bot)") {
		t.Fatalf("expected own issue comments on state, got %q", state.IssueComments)
	}
	if !strings.Contains(state.IssueLinks, "SAC-400") || !strings.Contains(state.IssueLinks, "SAC-502") || !strings.Contains(state.IssueLinks, "$HATCHERY_SCRATCH_DIR/linear/SAC-400.md") {
		t.Fatalf("expected related links on state, got %q", state.IssueLinks)
	}
	if !state.HasLinearContextFiles || state.LinearContextBundleKey == "" || state.LinearContextBundleB64 != "" {
		t.Fatalf("expected out-of-band linear context key, got has=%v key=%q b64len=%d", state.HasLinearContextFiles, state.LinearContextBundleKey, len(state.LinearContextBundleB64))
	}
	if !slices.Contains(state.Trace, workflowrt.LinearContextMaterializedTrace) {
		t.Fatalf("expected %q in trace, got %v", workflowrt.LinearContextMaterializedTrace, state.Trace)
	}

	// Verify sandbox ran intake clone followed by materialize-linear-context
	if len(sandbox.Calls) != 2 || sandbox.Calls[0].Stage != "intake" || sandbox.Calls[1].Stage != "materialize-linear-context" {
		t.Fatalf("expected [intake, materialize-linear-context], got %+v", sandbox.Calls)
	}
	if !strings.Contains(sandbox.Calls[1].Req.Command, workflowrt.ScratchShellPath(workflowrt.ScratchSubpathLinear)) {
		t.Fatalf("expected materialize command to target %s, got: %s", workflowrt.ScratchShellPath(workflowrt.ScratchSubpathLinear), sandbox.Calls[1].Req.Command)
	}

	// Verify proposer prompt includes comments, links, docs, attachments, and external links
	rendered, err := rt.RenderPrompt(prompts.Proposer, state.ProposerPromptData(""))
	if err != nil {
		t.Fatalf("render proposer prompt: %v", err)
	}
	for _, want := range []string{
		"Issue comments:",
		"exponential backoff",
		"Linear context (related issues, documents & attachments):",
		"$HATCHERY_SCRATCH_DIR/linear/SAC-400.md",
		"Blocks (unblocked when this issue is done)",
		"$HATCHERY_SCRATCH_DIR/linear/docs/queue-spec.md",
		"$HATCHERY_SCRATCH_DIR/linear/attachments/spec.pdf",
		"MUST inspect them directly with `read_file`",
		"https://www.figma.com/file/deck",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("proposer prompt missing %q\n%s", want, rendered)
		}
	}
}
