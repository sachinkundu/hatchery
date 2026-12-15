package devflow

import (
	"strings"
	"testing"
	"time"

	"hatchery/internal/forge"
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
