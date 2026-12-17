package devflow

import (
	"strings"
	"testing"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func TestEvaluatePRActivityCollectsInlineCommentsAndReplies(t *testing.T) {
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	activity := forge.PRActivity{
		PR: forge.PullRequest{Number: 12, State: "open"},
		Reviews: []forge.PRReview{
			{
				ID:          50,
				Author:      "sachin",
				State:       forge.ReviewStateRequestChanges,
				CommitID:    "deadbeef",
				SubmittedAt: now,
				Comments: []forge.PRReviewComment{
					{ID: 701, Author: "sachin", Path: "calc.go", Line: 18, Body: "Check overflow here"},
					{ID: 702, Author: "sachin", Path: "calc.go", Line: 42, Body: "Why not use uint64?"},
				},
			},
		},
	}

	decision := evaluatePRActivity(activity, "hatchery-bot", map[int64]bool{}, map[int64]bool{})
	if decision.Action != prActionFeedback {
		t.Fatalf("Action = %q, want feedback", decision.Action)
	}
	if !strings.Contains(decision.Feedback, "[#701]") || !strings.Contains(decision.Feedback, "[#702]") {
		t.Fatalf("Feedback missing inline comment IDs:\n%s", decision.Feedback)
	}
	if len(decision.InlineComments) != 2 || decision.InlineComments[0].CommitID != "deadbeef" {
		t.Fatalf("InlineComments = %+v", decision.InlineComments)
	}

	fp := &flowtest.FakeForgeProvider{}
	agentOutput := "Fixed overflow check.\n\n```comment-replies\n" +
		`[{"comment_id":701,"status":"fixed","body":"Added math.MinInt guard."}]` +
		"\n```"
	cleaned, parsed := forge.ExtractCommentRepliesBlock(agentOutput)
	if cleaned != "Fixed overflow check." {
		t.Fatalf("cleaned = %q", cleaned)
	}
	postInlineReviewCommentReplies(&flowtest.FakeDurableContext{}, fp, "sachin/hatchery-test", 12, decision.InlineComments, parsed, "cafebabe1234", true)
	if len(fp.RepliedReviewComments) != 1 || len(fp.RepliedReviewComments[0]) != 2 {
		t.Fatalf("RepliedReviewComments = %+v, want 2 replies (1 explicit + 1 fallback)", fp.RepliedReviewComments)
	}
	if fp.RepliedReviewComments[0][0].Body != "**Fixed:** Added math.MinInt guard." {
		t.Fatalf("reply[0] = %q", fp.RepliedReviewComments[0][0].Body)
	}
	if !strings.Contains(fp.RepliedReviewComments[0][1].Body, "cafebabe") {
		t.Fatalf("reply[1] fallback = %q, want commit SHA", fp.RepliedReviewComments[0][1].Body)
	}
}

func TestEvaluatePRActivityPreservesApprovalCommentsInFeedbackLoop(t *testing.T) {
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	activity := forge.PRActivity{
		PR: forge.PullRequest{Number: 15, State: "open"},
		Reviews: []forge.PRReview{
			{
				ID:          60,
				Author:      "sachin",
				State:       forge.ReviewStateApproved,
				Body:        "Looks good except please rename foo to bar",
				CommitID:    "abc123",
				SubmittedAt: now,
				Comments: []forge.PRReviewComment{
					{ID: 801, Author: "sachin", Path: "main.go", Line: 10, Body: "Rename foo here"},
					{ID: 802, Author: "hatchery-bot", Path: "main.go", Line: 11, Body: "Bot comment ignored"},
				},
			},
		},
		Comments: []forge.PRComment{
			{ID: 901, Author: "sachin", Body: "@hatchery-bot please apply that rename first", CreatedAt: now.Add(time.Minute)},
		},
	}

	decision := evaluatePRActivity(activity, "hatchery-bot", map[int64]bool{}, map[int64]bool{})
	if decision.Action != prActionFeedback {
		t.Fatalf("Action = %q, want feedback", decision.Action)
	}
	for _, want := range []string{
		"Looks good except please rename foo to bar",
		"[#801]",
		"Rename foo here",
		"@hatchery-bot please apply that rename first",
	} {
		if !strings.Contains(decision.Feedback, want) {
			t.Fatalf("Feedback missing %q:\n%s", want, decision.Feedback)
		}
	}
	if strings.Contains(decision.Feedback, "Bot comment ignored") {
		t.Fatalf("Feedback unexpectedly contains bot inline comment:\n%s", decision.Feedback)
	}
	if len(decision.InlineComments) != 1 || decision.InlineComments[0].ID != 801 {
		t.Fatalf("InlineComments = %+v, want only human comment 801", decision.InlineComments)
	}
}

func TestObservePRSurfaceCapturesPRHumanNotesOnApproval(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	fg := &flowtest.FakeForgeProvider{
		ActivitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{Number: 91, State: "open", HeadSHA: "head1"},
				Comments: []forge.PRComment{
					{ID: 1, Author: "sachin", Body: "Document the new retry flag in capabilities.md", CreatedAt: t0},
				},
				Reviews: []forge.PRReview{
					{
						ID:          2,
						Author:      "sachin",
						State:       forge.ReviewStateComment,
						SubmittedAt: t0.Add(15 * time.Second),
						Comments: []forge.PRReviewComment{
							{ID: 301, Author: "sachin", Path: "internal/retry.go", Line: 22, Body: "Call out 3-attempt default in spec"},
						},
					},
					{ID: 3, Author: "sachin", State: forge.ReviewStateApproved, Body: "LGTM!", SubmittedAt: t0.Add(30 * time.Second)},
				},
			},
		},
	}
	rt := workflowrt.Runtime{
		Linear: &flowtest.FakeLinearClient{},
	}
	ctx := &flowtest.FakeDurableContext{}
	state, err := ObservePRSurface(ctx, rt, workflowrt.DevFlowInput{
		IssueID:     "SAC-600",
		BotUsername: "hatchery-bot",
		SkipLinear:  true,
	}, fg, workflowrt.DevFlowState{
		IssueID:  "SAC-600",
		Repo:     "sachin/hatchery-test",
		PRNumber: 91,
		PRURL:    "https://forgejo.local/sachin/hatchery-test/pulls/91",
	}, "hatchery-bot")
	if err != nil {
		t.Fatalf("ObservePRSurface: %v", err)
	}
	for _, want := range []string{
		"Document the new retry flag in capabilities.md",
		"Call out 3-attempt default in spec",
		"LGTM!",
	} {
		if !strings.Contains(state.PRHumanNotes, want) {
			t.Fatalf("PRHumanNotes missing %q:\n%s", want, state.PRHumanNotes)
		}
	}
}
