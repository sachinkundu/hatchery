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

func TestHandleBugIntake_HydratesAndMaterializesLinearContext(t *testing.T) {
	ic := sampleLinearIssueContext()
	ic.Related[0].Description = "Linked TestFlight crash: ![Crash](https://uploads.linear.app/org/crash.png)"
	lin := &flowtest.FakeLinearClient{
		IssueContext: &ic,
		Uploads: map[string]flowtest.FakeLinearUpload{
			"https://uploads.linear.app/org/crash.png": {
				Data:        []byte("\x89PNG\r\n\x1a\ncrash"),
				ContentType: "image/png",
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
		Repo:       "sachin/demo",
		GitRemote:  "https://git.local/sachin/demo.git",
		BaseBranch: "main",
	}
	state, err := handleBugIntake(flowtest.NewFakeHatchetContext(context.Background(), "run-linear-context"), in, rt)
	if err != nil {
		t.Fatalf("handleBugIntake: %v", err)
	}
	if !strings.Contains(state.IssueComments, "exponential backoff") {
		t.Fatalf("expected bug state to carry issue comments, got %q", state.IssueComments)
	}
	if !strings.Contains(state.IssueLinks, "$HATCHERY_SCRATCH_DIR/linear/SAC-498.md") {
		t.Fatalf("expected bug state to carry related links, got %q", state.IssueLinks)
	}
	if !slices.Contains(state.Trace, workflowrt.LinearContextMaterializedTrace) {
		t.Fatalf("expected %q in bug trace, got %v", workflowrt.LinearContextMaterializedTrace, state.Trace)
	}

	// Verify bug clone & push commands have zero repo-pollution workarounds (.git/info/exclude, :!.hatchery, git rm --cached).
	for name, cmd := range map[string]string{
		"bug-clone":           sandbox.Calls[0].Req.Command,
		"bug-open-pr-push":    buildBugOpenPRPushCommand("hatchery/fix-sac-500", "main", "SAC-500", "Fix"),
		"bug-review-fix-push": buildBugReviewFixPushCommand("hatchery/fix-sac-500", "SAC-500", 1),
	} {
		for _, forbidden := range []string{".git/info/exclude", ":!.hatchery", "git rm -rf --cached", ".hatchery/"} {
			if strings.Contains(cmd, forbidden) {
				t.Fatalf("%s still contains forbidden repo-pollution hack %q:\n%s", name, forbidden, cmd)
			}
		}
		if strings.HasSuffix(name, "-push") && !strings.Contains(cmd, `"${HATCHERY_GIT_BIN:?HATCHERY_GIT_BIN must be set}" git 'commit-push'`) {
			t.Fatalf("%s missing typed gitctrl commit-push:\n%s", name, cmd)
		}
	}

	// Verify bug reproducer prompt includes comments, links, and attached screenshots
	reproPrompt, err := rt.RenderPrompt(prompts.BugReproducer, bugReproducerPromptData(state, ""))
	if err != nil {
		t.Fatalf("render bug_reproducer prompt: %v", err)
	}
	for _, want := range []string{
		"Issue comments:",
		"Linear context (related issues, documents & attachments):",
		"$HATCHERY_SCRATCH_DIR/linear/attachments/crash.png",
	} {
		if !strings.Contains(reproPrompt, want) {
			t.Fatalf("bug_reproducer prompt missing %q:\n%s", want, reproPrompt)
		}
	}
}
