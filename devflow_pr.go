package main

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
)

type prAction string

const (
	prActionWait     prAction = "wait"
	prActionApproved prAction = "approved"
	prActionFeedback prAction = "feedback"
	prActionClosed   prAction = "closed"
)

type prSurfaceDecision struct {
	Action   prAction
	Summary  string
	Feedback string
	Kinds    []string
}

type forgeEventWaiter interface {
	WaitForForgeEvent(eventKey, expr string, out any) error
}

func waitForgeEvent(ctx hatchet.DurableContext, eventKey, expr string, out any) error {
	ctx.Log(fmt.Sprintf("[wait:%s] waiting for Hatchet event (%s)", eventKey, expr))
	if waiter, ok := ctx.(forgeEventWaiter); ok {
		return waiter.WaitForForgeEvent(eventKey, expr, out)
	}
	res, err := ctx.WaitForEvent(eventKey, expr)
	if err != nil {
		return err
	}
	if out != nil {
		if err := res.Unmarshal(out); err != nil {
			return fmt.Errorf("decode %s event: %w", eventKey, err)
		}
	}
	return nil
}

func waitForgePREvent(ctx hatchet.DurableContext, repo string, prNumber int) error {
	expr := fmt.Sprintf("input.repo == '%s' && input.pr_number == %d", repo, prNumber)
	var evt forge.PRWebhookEvent
	return waitForgeEvent(ctx, forge.PREventKey, expr, &evt)
}

const ciWebhookSafetyInterval = 20 * time.Second

func waitForgeCIEvent(ctx hatchet.DurableContext, repo, sha string) (forge.CIWebhookEvent, error) {
	expr := fmt.Sprintf("input.repo == '%s' && input.sha == '%s' && input.state != 'pending'", repo, sha)
	ctx.Log(fmt.Sprintf("[wait:%s] waiting for Hatchet event (%s) with %s safety recheck", forge.CIStatusEventKey, expr, ciWebhookSafetyInterval))
	if waiter, ok := ctx.(forgeEventWaiter); ok {
		var evt forge.CIWebhookEvent
		if err := waiter.WaitForForgeEvent(forge.CIStatusEventKey, expr, &evt); err != nil {
			return forge.CIWebhookEvent{}, err
		}
		return evt, nil
	}
	res, err := ctx.WaitFor(hatchet.OrCondition(
		hatchet.UserEventCondition(forge.CIStatusEventKey, expr),
		hatchet.SleepCondition(ciWebhookSafetyInterval),
	))
	if err != nil {
		return forge.CIWebhookEvent{}, err
	}
	var evt forge.CIWebhookEvent
	for _, key := range res.Keys() {
		if unmarshalErr := res.Unmarshal(key, &evt); unmarshalErr == nil && evt.State != "" {
			return evt, nil
		}
	}
	return evt, nil
}

func fetchPRActivity(ctx context.Context, provider forge.Provider, repo string, prNumber int) (forge.PRActivity, error) {
	pr, err := provider.GetPR(ctx, repo, prNumber)
	if err != nil {
		return forge.PRActivity{}, fmt.Errorf("get PR #%d: %w", prNumber, err)
	}
	reviews, err := provider.ListPRReviews(ctx, repo, prNumber)
	if err != nil {
		return forge.PRActivity{}, fmt.Errorf("list PR #%d reviews: %w", prNumber, err)
	}
	comments, err := provider.ListPRComments(ctx, repo, prNumber)
	if err != nil {
		return forge.PRActivity{}, fmt.Errorf("list PR #%d comments: %w", prNumber, err)
	}
	return forge.PRActivity{
		PR:       pr,
		Reviews:  reviews,
		Comments: comments,
	}, nil
}

func evaluatePRActivity(activity forge.PRActivity, botUsername string, seenReviews, seenComments map[int64]bool) prSurfaceDecision {
	if activity.PR.Merged {
		return prSurfaceDecision{
			Action:  prActionApproved,
			Summary: "PR merged on Git host",
		}
	}
	if strings.EqualFold(strings.TrimSpace(activity.PR.State), "closed") {
		return prSurfaceDecision{
			Action:  prActionClosed,
			Summary: "PR closed without merging",
		}
	}

	reviews := filterUnseenHumanReviews(activity.Reviews, botUsername, seenReviews)
	comments := filterUnseenHumanComments(activity.Comments, botUsername, seenComments)
	if len(reviews) == 0 && len(comments) == 0 {
		return prSurfaceDecision{Action: prActionWait}
	}

	if approver, ok := latestApprovalWins(reviews, comments); ok {
		markReviewsSeen(reviews, seenReviews)
		markCommentsSeen(comments, seenComments)
		summary := "PR approved on Git host"
		if approver != "" {
			summary = fmt.Sprintf("PR approved by @%s", approver)
		}
		return prSurfaceDecision{
			Action:  prActionApproved,
			Summary: summary,
		}
	}

	if !hasFeedbackTrigger(reviews, comments, botUsername) {
		return prSurfaceDecision{Action: prActionWait}
	}

	feedbackReviews := make([]forge.PRReview, 0, len(reviews))
	for _, r := range reviews {
		if r.State != forge.ReviewStateApproved {
			feedbackReviews = append(feedbackReviews, r)
		}
	}
	markReviewsSeen(reviews, seenReviews)
	markCommentsSeen(comments, seenComments)

	feedback, kinds := formatPRFeedback(feedbackReviews, comments)
	return prSurfaceDecision{
		Action:   prActionFeedback,
		Summary:  strings.Join(kinds, ", "),
		Feedback: feedback,
		Kinds:    kinds,
	}
}

// hasFeedbackTrigger reports whether unseen PR activity contains an explicit
// "send" signal: a formal REQUEST_CHANGES review or a direct @<botUsername> mention.
// Standalone PR comments and single inline COMMENT reviews accumulate silently
// until one of these triggers arrives so all feedback is batched in one agent run.
func hasFeedbackTrigger(reviews []forge.PRReview, comments []forge.PRComment, botUsername string) bool {
	for _, r := range reviews {
		if r.State == forge.ReviewStateRequestChanges {
			return true
		}
		if mentionsBot(r.Body, botUsername) {
			return true
		}
		for _, ic := range r.Comments {
			if mentionsBot(ic.Body, botUsername) {
				return true
			}
		}
	}
	for _, c := range comments {
		if mentionsBot(c.Body, botUsername) {
			return true
		}
	}
	return false
}

func mentionsBot(body, botUsername string) bool {
	bot := strings.TrimSpace(botUsername)
	if bot == "" {
		return false
	}
	return strings.Contains(strings.ToLower(body), "@"+strings.ToLower(bot))
}

func filterUnseenHumanReviews(reviews []forge.PRReview, botUsername string, seen map[int64]bool) []forge.PRReview {
	out := make([]forge.PRReview, 0, len(reviews))
	for _, r := range reviews {
		if r.Dismissed || seen[r.ID] || isSameUser(r.Author, botUsername) {
			continue
		}
		if r.State == forge.ReviewStatePending || r.State == forge.ReviewStateDismissed || string(r.State) == "REQUEST_REVIEW" {
			continue
		}
		if r.State != forge.ReviewStateApproved && strings.TrimSpace(r.Body) == "" && len(r.Comments) == 0 {
			continue
		}
		out = append(out, r)
	}
	slices.SortStableFunc(out, func(a, b forge.PRReview) int {
		if c := a.SubmittedAt.Compare(b.SubmittedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func filterUnseenHumanComments(comments []forge.PRComment, botUsername string, seen map[int64]bool) []forge.PRComment {
	out := make([]forge.PRComment, 0, len(comments))
	for _, c := range comments {
		if seen[c.ID] || isSameUser(c.Author, botUsername) || strings.TrimSpace(c.Body) == "" {
			continue
		}
		out = append(out, c)
	}
	slices.SortStableFunc(out, func(a, b forge.PRComment) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func latestApprovalWins(reviews []forge.PRReview, comments []forge.PRComment) (string, bool) {
	var approvedAt time.Time
	var approver string
	hasApproval := false
	var latestFeedbackAt time.Time
	hasFeedback := false

	for _, r := range reviews {
		if r.State == forge.ReviewStateApproved {
			hasApproval = true
			if r.SubmittedAt.After(approvedAt) || approver == "" {
				approvedAt = r.SubmittedAt
				approver = r.Author
			}
			continue
		}
		hasFeedback = true
		if r.SubmittedAt.After(latestFeedbackAt) {
			latestFeedbackAt = r.SubmittedAt
		}
	}
	for _, c := range comments {
		hasFeedback = true
		if c.CreatedAt.After(latestFeedbackAt) {
			latestFeedbackAt = c.CreatedAt
		}
	}
	if !hasApproval {
		return "", false
	}
	if hasFeedback && latestFeedbackAt.After(approvedAt) {
		return "", false
	}
	return approver, true
}

func formatPRFeedback(reviews []forge.PRReview, comments []forge.PRComment) (string, []string) {
	var b strings.Builder
	var kinds []string
	addKind := func(k string) {
		if !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
	}

	for _, r := range reviews {
		if r.State == forge.ReviewStateRequestChanges {
			addKind("change_request")
		}
		if len(r.Comments) > 0 {
			addKind("inline_diff_comment")
		}
		if r.State == forge.ReviewStateComment && strings.TrimSpace(r.Body) != "" {
			addKind("review_comment")
		}
		appendReviewSection(&b, r)
	}

	for _, c := range comments {
		addKind("pr_comment")
		author := fallbackAuthor(c.Author)
		fmt.Fprintf(&b, "### PR Conversation Comment by @%s\n\n%s\n\n", author, strings.TrimSpace(c.Body))
	}

	return strings.TrimSpace(b.String()), kinds
}

func appendReviewSection(b *strings.Builder, r forge.PRReview) {
	author := fallbackAuthor(r.Author)
	fmt.Fprintf(b, "### PR Review (%s) by @%s\n\n", r.State, author)
	if body := strings.TrimSpace(r.Body); body != "" {
		fmt.Fprintf(b, "%s\n\n", body)
	}
	for _, ic := range r.Comments {
		loc := ic.Path
		line := ic.Line
		if line == 0 {
			line = ic.OriginalLine
		}
		if line > 0 {
			loc = fmt.Sprintf("%s:%d", ic.Path, line)
		}
		fmt.Fprintf(b, "- Inline comment on `%s` by @%s: %s\n", loc, fallbackAuthor(ic.Author), strings.TrimSpace(ic.Body))
		if hunk := strings.TrimSpace(ic.DiffHunk); hunk != "" {
			fmt.Fprintf(b, "  ```diff\n  %s\n  ```\n", truncateText(hunk, 400))
		}
	}
	if len(r.Comments) > 0 {
		b.WriteByte('\n')
	}
}

func fallbackAuthor(author string) string {
	if strings.TrimSpace(author) == "" {
		return "reviewer"
	}
	return strings.TrimSpace(author)
}

func isSameUser(author, botUsername string) bool {
	if strings.TrimSpace(botUsername) == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(author), strings.TrimSpace(botUsername))
}

func markReviewsSeen(reviews []forge.PRReview, seen map[int64]bool) {
	for _, r := range reviews {
		seen[r.ID] = true
	}
}

func markCommentsSeen(comments []forge.PRComment, seen map[int64]bool) {
	for _, c := range comments {
		seen[c.ID] = true
	}
}

func handlePRFeedbackRound(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	provider forge.Provider,
	state *devFlowState,
	decision prSurfaceDecision,
) error {
	state.PRFeedbackCycles++
	round := state.PRFeedbackCycles
	state.Trace = append(state.Trace, fmt.Sprintf("pr:feedback:%d:%s", round, decision.Summary))
	ctx.Log(fmt.Sprintf("[pr-review] round %d (%s); running agent update loop", round, decision.Summary))

	replySummary, err := runPRFeedbackLoop(ctx, rt, in, state, decision.Feedback, round)
	if err != nil {
		return err
	}

	prevSHA := state.HeadSHA
	pushCmd := buildPushPRFeedbackCommand(state.Branch, state.IssueID, round)
	pushRes, err := rt.sandbox.RunStep(ctx, "push-pr-feedback", round, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.codeWorkspaceID(),
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return fmt.Errorf("pr-review: push feedback round %d commits: %w", round, err)
	}
	state.setCodeWorkspaceID(pushRes.ID)
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}

	pushedNewCommit := state.HeadSHA != "" && state.HeadSHA != prevSHA
	if pushedNewCommit {
		state.Trace = append(state.Trace, fmt.Sprintf("pr:feedback-push:%d", round))
		if err := ensureCIGreen(ctx, rt, in, provider, state, "PR Review"); err != nil {
			return err
		}
	}

	prReply := formatPRFeedbackReply(round, decision.Summary, replySummary, state.HeadSHA, pushedNewCommit)
	if _, err := provider.CreatePRComment(ctx, state.Repo, state.PRNumber, prReply); err != nil {
		return fmt.Errorf("pr-review: post reply comment on PR #%d: %w", state.PRNumber, err)
	}
	return nil
}

func runPRFeedbackLoop(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	prFeedback string,
	round int,
) (string, error) {
	var reviewFeedback string
	var summary string
	for cycle := 1; cycle <= in.MaxImplCycles; cycle++ {
		stepCycle := (round-1)*in.MaxImplCycles + cycle
		fbPrompt, err := rt.renderPrompt(prompts.PRFeedback, state.prFeedbackPromptData(prFeedback, reviewFeedback))
		if err != nil {
			return "", err
		}
		implRes, implOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
			Stage:        "pr-feedback",
			Cycle:        stepCycle,
			Model:        in.Models.Implementer,
			Mode:         agyModeAuto,
			Prompt:       fbPrompt,
			ResumeFrom:   state.codeWorkspaceID(),
			RestoreState: "PR Review",
		})
		if err != nil {
			return "", err
		}
		state.setCodeWorkspaceID(implRes.ID)
		summary = strings.TrimSpace(implOut.Response)
		state.Diff = summary

		reviewPrompt, err := rt.renderPrompt(prompts.CodeReviewer, state.codeReviewerPromptData())
		if err != nil {
			return "", err
		}
		reviewRes, reviewOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
			Stage:        "pr-feedback-review",
			Cycle:        stepCycle,
			Model:        in.Models.CodeReviewer,
			Mode:         agyModePlan,
			Prompt:       reviewPrompt,
			JSONSchema:   reviewVerdictSchema,
			ResumeFrom:   state.codeWorkspaceID(),
			RestoreState: "PR Review",
		})
		if err != nil {
			return "", err
		}
		state.setCodeWorkspaceID(reviewRes.ID)

		verdict, err := parseAgyReviewVerdict(reviewOut)
		if err != nil {
			return "", fmt.Errorf("pr-feedback-review round %d cycle %d: %w", round, cycle, err)
		}
		if verdict.Verdict == "approve" {
			return summary, nil
		}
		reviewFeedback = verdict.Feedback
	}
	return summary, nil
}

func formatPRFeedbackReply(round int, kindsSummary, agentSummary, headSHA string, pushedNewCommit bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Addressed PR feedback (round %d: `%s`).\n\n", round, kindsSummary)
	if agentSummary != "" {
		fmt.Fprintf(&b, "%s\n\n", truncateText(agentSummary, 3000))
	}
	if pushedNewCommit {
		fmt.Fprintf(&b, "Updated commit `%s` pushed and CI is green. Ready for re-review.", headSHA)
	} else {
		b.WriteString("No additional code changes were needed.")
	}
	return b.String()
}

func pushPlanFile(ctx hatchet.Context, rt devFlowRuntime, state *devFlowState, round int) (string, bool, error) {
	prevSHA := state.HeadSHA
	pushCmd := buildPushPlanCommand(
		state.BaseBranch,
		state.PlanBranch,
		state.PlanFile,
		state.Plan,
		state.IssueID,
		state.Title,
		round,
	)
	stage := "push-plan"
	cycle := 1
	if round > 0 {
		stage = "push-plan-feedback"
		cycle = round
	}
	pushRes, err := rt.sandbox.RunStep(ctx, stage, cycle, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.WorkspaceJobID,
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return "", false, err
	}
	state.WorkspaceJobID = pushRes.ID
	sha := parseHeadSHA(pushRes.Stdout)
	if sha != "" {
		state.HeadSHA = sha
	}
	return state.HeadSHA, sha != "" && sha != prevSHA, nil
}

func observePlanPRSurface(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	provider forge.Provider,
	state devFlowState,
	botUser string,
) (devFlowState, error) {
	seenReviews := make(map[int64]bool)
	seenComments := make(map[int64]bool)

	for {
		activity, err := fetchPRActivity(ctx, provider, state.Repo, state.PlanPRNumber)
		if err != nil {
			return state, fmt.Errorf("plan-and-review: %w", err)
		}
		decision := evaluatePRActivity(activity, botUser, seenReviews, seenComments)
		switch decision.Action {
		case prActionWait:
			if err := waitForgePREvent(ctx, state.Repo, state.PlanPRNumber); err != nil {
				return state, fmt.Errorf("plan-and-review: wait for plan PR event: %w", err)
			}
		case prActionClosed:
			state.Trace = append(state.Trace, "plan-pr:closed")
			_ = rt.moveLinear(ctx, state.IssueID, "Canceled", "", "")
			return state, fmt.Errorf("dev-flow aborted: plan PR #%d closed without merging", state.PlanPRNumber)
		case prActionApproved:
			state.Trace = append(state.Trace, "plan-pr:approved")
			ctx.Log(fmt.Sprintf("[plan-review] %s; proceeding to open-pr", decision.Summary))
			return state, nil
		case prActionFeedback:
			if err := handlePlanPRFeedbackRound(ctx, rt, in, provider, &state, decision); err != nil {
				return state, err
			}
		}
	}
}

func handlePlanPRFeedbackRound(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	provider forge.Provider,
	state *devFlowState,
	decision prSurfaceDecision,
) error {
	state.PlanFeedbackCycles++
	round := state.PlanFeedbackCycles
	state.Trace = append(state.Trace, fmt.Sprintf("plan-pr:feedback:%d:%s", round, decision.Summary))
	ctx.Log(fmt.Sprintf("[plan-review] round %d (%s); revising plan", round, decision.Summary))

	if err := rt.moveLinear(ctx, state.IssueID, "Planning", "", ""); err != nil {
		return fmt.Errorf("plan-and-review: move issue back to Planning: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Planning")

	lastVerdict, err := runPlanReviewLoop(ctx, rt, in, state, decision.Feedback)
	if err != nil {
		return err
	}

	headSHA, pushedNewCommit, err := pushPlanFile(ctx, rt, state, round)
	if err != nil {
		return fmt.Errorf("plan-and-review: push revised plan (round %d): %w", round, err)
	}
	if pushedNewCommit {
		state.Trace = append(state.Trace, fmt.Sprintf("plan-pr:feedback-push:%d", round))
	}

	reply := formatPlanPRFeedbackReply(round, decision.Summary, lastVerdict, state.PlanFile, headSHA, pushedNewCommit)
	if _, err := provider.CreatePRComment(ctx, state.Repo, state.PlanPRNumber, reply); err != nil {
		return fmt.Errorf("plan-and-review: post reply comment on plan PR #%d: %w", state.PlanPRNumber, err)
	}

	if err := rt.moveLinear(ctx, state.IssueID, "Plan Review", "", ""); err != nil {
		return fmt.Errorf("plan-and-review: move issue back to Plan Review: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Plan Review")
	return nil
}

func formatPlanPRFeedbackReply(round int, kindsSummary string, lastVerdict reviewVerdict, planFile, headSHA string, pushedNewCommit bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Updated implementation plan (round %d: `%s`).\n\n", round, kindsSummary)
	if lastVerdict.Summary != "" {
		fmt.Fprintf(&b, "**Plan Reviewer (%s):** %s\n\n", lastVerdict.Verdict, truncateText(lastVerdict.Summary, 2000))
	}
	if pushedNewCommit {
		fmt.Fprintf(&b, "Updated `%s` in commit `%s`. Ready for re-review.", planFile, headSHA)
	} else {
		fmt.Fprintf(&b, "No changes were needed to `%s`.", planFile)
	}
	return b.String()
}
