package devflow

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
	"hatchery/internal/workflowrt"
)

type prAction string

const (
	prActionWait     prAction = "wait"
	prActionApproved prAction = "approved"
	prActionFeedback prAction = "feedback"
	prActionClosed   prAction = "closed"
)

type prSurfaceDecision struct {
	Action         prAction
	Summary        string
	Feedback       string
	ApprovalNotes  string
	Kinds          []string
	InlineComments []forge.PRReviewComment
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

// seedHandledFeedbackFromBotReplies pre-populates seenReviews and seenComments across
// worker restarts so human reviews and comments that precede an already-posted bot
// feedback-reply comment are not re-executed when a durable PR gate replays after promotion.
func seedHandledFeedbackFromBotReplies(
	activity forge.PRActivity,
	botUsername string,
	seenReviews, seenComments map[int64]bool,
) int {
	var latestReplyAt time.Time
	var handledRounds int
	for _, c := range activity.Comments {
		if !isSameUser(c.Author, botUsername) || !isBotFeedbackReplyComment(c.Body) {
			continue
		}
		handledRounds++
		if c.CreatedAt.After(latestReplyAt) {
			latestReplyAt = c.CreatedAt
		}
	}
	if handledRounds == 0 || latestReplyAt.IsZero() {
		return 0
	}
	for _, r := range activity.Reviews {
		if !r.SubmittedAt.IsZero() && !r.SubmittedAt.After(latestReplyAt) {
			seenReviews[r.ID] = true
		}
	}
	for _, c := range activity.Comments {
		if !c.CreatedAt.IsZero() && !c.CreatedAt.After(latestReplyAt) {
			seenComments[c.ID] = true
		}
	}
	return handledRounds
}

func isBotFeedbackReplyComment(body string) bool {
	trimmed := strings.TrimSpace(body)
	return strings.HasPrefix(trimmed, "Updated OpenSpec ") ||
		strings.HasPrefix(trimmed, "Addressed PR feedback (round ")
}

func evaluatePRActivity(activity forge.PRActivity, botUsername string, seenReviews, seenComments map[int64]bool) prSurfaceDecision {
	if activity.PR.Merged {
		reviews := filterUnseenHumanReviews(activity.Reviews, botUsername, seenReviews)
		comments := filterUnseenHumanComments(activity.Comments, botUsername, seenComments)
		notes := formatHumanApprovalNotes(reviews, comments, botUsername)
		markReviewsSeen(reviews, seenReviews)
		markCommentsSeen(comments, seenComments)
		return prSurfaceDecision{
			Action:        prActionApproved,
			Summary:       "PR merged on Git host",
			ApprovalNotes: notes,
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
		notes := formatHumanApprovalNotes(reviews, comments, botUsername)
		markReviewsSeen(reviews, seenReviews)
		markCommentsSeen(comments, seenComments)
		summary := "PR approved on Git host"
		if approver != "" {
			summary = fmt.Sprintf("PR approved by @%s", approver)
		}
		return prSurfaceDecision{
			Action:        prActionApproved,
			Summary:       summary,
			ApprovalNotes: notes,
		}
	}

	if !hasFeedbackTrigger(reviews, comments, botUsername) {
		return prSurfaceDecision{Action: prActionWait}
	}

	feedbackReviews := make([]forge.PRReview, 0, len(reviews))
	for _, r := range reviews {
		if r.State != forge.ReviewStateApproved || reviewHasHumanContent(r, botUsername) {
			feedbackReviews = append(feedbackReviews, r)
		}
	}
	markReviewsSeen(reviews, seenReviews)
	markCommentsSeen(comments, seenComments)

	feedback, kinds := formatPRFeedback(feedbackReviews, comments, botUsername)
	return prSurfaceDecision{
		Action:         prActionFeedback,
		Summary:        strings.Join(kinds, ", "),
		Feedback:       feedback,
		Kinds:          kinds,
		InlineComments: collectInlineCommentsFromReviews(feedbackReviews, botUsername),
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

func formatPRFeedback(reviews []forge.PRReview, comments []forge.PRComment, botUsername string) (string, []string) {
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
		if hasHumanInlineComments(r.Comments, botUsername) {
			addKind("inline_diff_comment")
		}
		if (r.State == forge.ReviewStateComment || r.State == forge.ReviewStateApproved) && strings.TrimSpace(r.Body) != "" {
			addKind("review_comment")
		}
		appendReviewSection(&b, r, botUsername)
	}

	for _, c := range comments {
		addKind("pr_comment")
		author := fallbackAuthor(c.Author)
		fmt.Fprintf(&b, "### PR Conversation Comment by @%s\n\n%s\n\n", author, strings.TrimSpace(c.Body))
	}

	return strings.TrimSpace(b.String()), kinds
}

func appendReviewSection(b *strings.Builder, r forge.PRReview, botUsername string) {
	author := fallbackAuthor(r.Author)
	fmt.Fprintf(b, "### PR Review (%s) by @%s\n\n", r.State, author)
	if body := strings.TrimSpace(r.Body); body != "" {
		fmt.Fprintf(b, "%s\n\n", body)
	}
	wroteInline := false
	for _, ic := range r.Comments {
		if isSameUser(ic.Author, botUsername) || strings.TrimSpace(ic.Body) == "" {
			continue
		}
		wroteInline = true
		loc := formatInlineLocation(ic)
		if ic.ID > 0 {
			fmt.Fprintf(b, "- Inline comment [#%d] on `%s` by @%s: %s\n", ic.ID, loc, fallbackAuthor(ic.Author), strings.TrimSpace(ic.Body))
		} else {
			fmt.Fprintf(b, "- Inline comment on `%s` by @%s: %s\n", loc, fallbackAuthor(ic.Author), strings.TrimSpace(ic.Body))
		}
		if hunk := strings.TrimSpace(ic.DiffHunk); hunk != "" {
			fmt.Fprintf(b, "  ```diff\n  %s\n  ```\n", workflowrt.TruncateText(hunk, 400))
		}
	}
	if wroteInline {
		b.WriteByte('\n')
	}
}

func formatInlineLocation(ic forge.PRReviewComment) string {
	loc := strings.TrimSpace(ic.Path)
	line := ic.Line
	if line == 0 {
		line = ic.OriginalLine
	}
	if loc != "" && line > 0 {
		return fmt.Sprintf("%s:%d", loc, line)
	}
	return loc
}

func hasHumanInlineComments(comments []forge.PRReviewComment, botUsername string) bool {
	for _, ic := range comments {
		if !isSameUser(ic.Author, botUsername) && strings.TrimSpace(ic.Body) != "" {
			return true
		}
	}
	return false
}

func reviewHasHumanContent(r forge.PRReview, botUsername string) bool {
	return strings.TrimSpace(r.Body) != "" || hasHumanInlineComments(r.Comments, botUsername)
}

type humanApprovalNote struct {
	at   time.Time
	kind int // 0 = comment, 1 = review
	id   int64
	text string
}

// extractHumanApprovalNotes collects all unhandled non-bot human PR activity
// (approval reviews, COMMENT reviews, inline diff comments, unseen change
// requests, and top-level PR comments) since the last bot feedback reply in
// chronological order so downstream stages honor every human note on approval.
func extractHumanApprovalNotes(activity forge.PRActivity, botUsername string) string {
	seenReviews := make(map[int64]bool)
	seenComments := make(map[int64]bool)
	seedHandledFeedbackFromBotReplies(activity, botUsername, seenReviews, seenComments)
	reviews := filterUnseenHumanReviews(activity.Reviews, botUsername, seenReviews)
	comments := filterUnseenHumanComments(activity.Comments, botUsername, seenComments)
	return formatHumanApprovalNotes(reviews, comments, botUsername)
}

func formatHumanApprovalNotes(reviews []forge.PRReview, comments []forge.PRComment, botUsername string) string {
	notes := make([]humanApprovalNote, 0, len(reviews)+len(comments))
	for _, r := range reviews {
		if text := formatReviewApprovalNote(r, botUsername); text != "" {
			notes = append(notes, humanApprovalNote{
				at:   r.SubmittedAt,
				kind: 1,
				id:   r.ID,
				text: text,
			})
		}
	}
	for _, c := range comments {
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		notes = append(notes, humanApprovalNote{
			at:   c.CreatedAt,
			kind: 0,
			id:   c.ID,
			text: fmt.Sprintf("@%s (comment): %s", fallbackAuthor(c.Author), body),
		})
	}
	if len(notes) == 0 {
		return ""
	}
	slices.SortStableFunc(notes, func(a, b humanApprovalNote) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		if c := cmp.Compare(a.kind, b.kind); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	parts := make([]string, 0, len(notes))
	for _, n := range notes {
		parts = append(parts, n.text)
	}
	return strings.Join(parts, "\n\n")
}

func reviewApprovalNoteLabel(state forge.ReviewState) string {
	switch state {
	case forge.ReviewStateApproved:
		return "approval"
	case forge.ReviewStateRequestChanges:
		return "change request"
	default:
		return "review comment"
	}
}

func formatReviewApprovalNote(r forge.PRReview, botUsername string) string {
	body := strings.TrimSpace(r.Body)
	inline := make([]string, 0, len(r.Comments))
	for _, ic := range r.Comments {
		if isSameUser(ic.Author, botUsername) {
			continue
		}
		if line := formatInlineApprovalComment(ic); line != "" {
			inline = append(inline, line)
		}
	}
	if body == "" && len(inline) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "@%s (%s):", fallbackAuthor(r.Author), reviewApprovalNoteLabel(r.State))
	if body != "" {
		b.WriteByte(' ')
		b.WriteString(body)
	}
	for _, entry := range inline {
		b.WriteByte('\n')
		b.WriteString(entry)
	}
	return b.String()
}

func formatInlineApprovalComment(ic forge.PRReviewComment) string {
	icBody := strings.TrimSpace(ic.Body)
	if icBody == "" {
		return ""
	}
	var b strings.Builder
	if loc := formatInlineLocation(ic); loc != "" {
		fmt.Fprintf(&b, "- `%s`: %s", loc, icBody)
	} else {
		fmt.Fprintf(&b, "- %s", icBody)
	}
	if hunk := strings.TrimSpace(ic.DiffHunk); hunk != "" {
		fmt.Fprintf(&b, "\n  ```diff\n  %s\n  ```", workflowrt.TruncateText(hunk, 400))
	}
	return b.String()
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
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	decision prSurfaceDecision,
) error {
	state.PRFeedbackCycles++
	round := state.PRFeedbackCycles
	rt = rt.WithProjectImage(state.EffectiveRootfsImage())
	state.Trace = append(state.Trace, fmt.Sprintf("pr:feedback:%d:%s", round, decision.Summary))
	ctx.Log(fmt.Sprintf("[pr-review] round %d (%s); running agent update loop", round, decision.Summary))
	rt.EmitPhaseTransition(ctx, state.IssueID, "final_pr", "running", "Addressing PR feedback", "pr-review", decision.Summary)

	replySummary, err := runPRFeedbackLoop(ctx, rt, in, state, decision.Feedback, round)
	if err != nil {
		return err
	}
	cleanedSummary, parsedInlineReplies := forge.ExtractCommentRepliesBlock(replySummary)
	replySummary = cleanedSummary
	rt = rt.WithProjectImage(state.EffectiveRootfsImage())

	prevSHA := state.HeadSHA
	pushCmd := workflowrt.BuildPushPRFeedbackCommand(state.Branch, state.IssueID, round)
	pushRes, err := rt.Sandbox.RunStep(ctx, "push-pr-feedback", round, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.CodeWorkspaceID(),
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return fmt.Errorf("pr-review: push feedback round %d commits: %w", round, err)
	}
	state.RecordCodeWorkspaceResult(pushRes)
	if sha := workflowrt.ParseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}

	pushedNewCommit := state.HeadSHA != "" && state.HeadSHA != prevSHA
	if pushedNewCommit {
		state.Trace = append(state.Trace, fmt.Sprintf("pr:feedback-push:%d", round))
		preCISHA := state.HeadSHA
		if err := ensureCIGreen(ctx, rt, in, provider, state, "PR Review"); err != nil {
			return err
		}
		if !state.SkipsDemo() && (state.FastTrack || strings.TrimSpace(state.ChangeID) != "") && state.HeadSHA != "" && state.HeadSHA != preCISHA {
			refreshDemoAfterCIFix(ctx, rt, state)
		}
	}

	demoRefreshed, err := refreshPRBodyAfterFeedback(ctx, rt, provider, state)
	if err != nil {
		return err
	}

	postInlineReviewCommentReplies(ctx, provider, state.Repo, state.PRNumber, decision.InlineComments, parsedInlineReplies, state.HeadSHA, pushedNewCommit)
	prReply := formatPRFeedbackReply(round, decision.Summary, replySummary, state.HeadSHA, pushedNewCommit, demoRefreshed)
	if _, err := provider.CreatePRComment(ctx, state.Repo, state.PRNumber, prReply); err != nil {
		return fmt.Errorf("pr-review: post reply comment on PR #%d: %w", state.PRNumber, err)
	}
	rt.EmitPRGateWaiting(ctx, state.IssueID, "final_pr", "PR", "pr-review", state.PRNumber, state.PRURL)
	return nil
}

func collectInlineCommentsFromReviews(reviews []forge.PRReview, botUsername string) []forge.PRReviewComment {
	var out []forge.PRReviewComment
	for _, r := range reviews {
		for _, ic := range r.Comments {
			if isSameUser(ic.Author, botUsername) || strings.TrimSpace(ic.Body) == "" {
				continue
			}
			if ic.CommitID == "" {
				ic.CommitID = r.CommitID
			}
			out = append(out, ic)
		}
	}
	return out
}

func postInlineReviewCommentReplies(
	ctx hatchet.Context,
	provider forge.Provider,
	repo string,
	prNumber int,
	inlineComments []forge.PRReviewComment,
	parsed []forge.ParsedInlineReply,
	headSHA string,
	pushedNewCommit bool,
) {
	replier, ok := provider.(forge.ReviewCommentReplier)
	if !ok || len(inlineComments) == 0 {
		return
	}
	fallback := "**Acknowledged:** Reviewed and addressed in this update — see the PR summary comment."
	if pushedNewCommit && strings.TrimSpace(headSHA) != "" {
		fallback = fmt.Sprintf("**Acknowledged:** Updated in `%s` — see the PR summary comment.", shortPRCommit(headSHA))
	}
	replies := forge.BuildReviewCommentReplies(inlineComments, parsed, fallback)
	if len(replies) == 0 {
		return
	}
	if err := replier.ReplyToReviewComments(ctx, repo, prNumber, replies); err != nil {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[pr-review] warning: inline comment replies on %s#%d failed: %v", repo, prNumber, err))
	}
}

func shortPRCommit(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func refreshPRBodyAfterFeedback(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
) (bool, error) {
	if state.SkipsDemo() {
		_, _ = provider.UpdatePRBody(ctx, state.Repo, state.PRNumber, formatFastTrackNoDemoPRBody(*state))
		return false, nil
	}
	if !state.FastTrack && strings.TrimSpace(state.ChangeID) == "" {
		return false, nil
	}
	demoRefreshed, err := publishDemoToPR(ctx, rt, provider, state)
	if err != nil {
		return false, fmt.Errorf("pr-review: refresh PR #%d demo: %w", state.PRNumber, err)
	}
	return demoRefreshed, nil
}

func runPRFeedbackLoop(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	prFeedback string,
	round int,
) (string, error) {
	var reviewFeedback string
	var demoFeedback string
	var summary string
	var lastCodeVerdict workflowrt.ReviewVerdict
	var lastDemoVerdict workflowrt.ReviewVerdict
	verifyDemo := !state.SkipsDemo() && (state.FastTrack || strings.TrimSpace(state.ChangeID) != "")

	for cycle := 1; cycle <= in.MaxImplCycles; cycle++ {
		stepCycle := (round-1)*in.MaxImplCycles + cycle
		fbPrompt, err := rt.RenderPrompt(prompts.PRFeedback, state.PRFeedbackPromptData(prFeedback, reviewFeedback, demoFeedback))
		if err != nil {
			return "", err
		}
		implRes, implOut, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, in, state, workflowrt.AgyStepSpec{
			Stage:        "pr-feedback",
			Cycle:        stepCycle,
			Model:        in.Models.Implementer,
			Mode:         workflowrt.AgyModeAuto,
			PromptName:   prompts.PRFeedback,
			Prompt:       fbPrompt,
			ResumeFrom:   state.CodeWorkspaceID(),
			RestoreState: "PR Review",
		})
		if err != nil {
			return "", err
		}
		state.RecordCodeWorkspaceResult(implRes)
		summary = strings.TrimSpace(implOut.Response)
		state.Diff = summary
		if err := workflowrt.RefreshProjectRootfsImage(ctx, rt, state); err != nil {
			return "", fmt.Errorf("pr-feedback round %d cycle %d: %w", round, cycle, err)
		}
		rt = rt.WithProjectImage(state.EffectiveRootfsImage())

		codeVerdict, err := runSandboxedCodeReview(ctx, rt, in, state, stepCycle, "PR Review")
		if err != nil {
			return "", fmt.Errorf("pr-feedback-review round %d cycle %d: %w", round, cycle, err)
		}
		lastCodeVerdict = codeVerdict
		state.ReviewVerdict = codeVerdict.Verdict
		state.ReviewFeedback = codeVerdict.Feedback
		if codeVerdict.Verdict != "approve" {
			reviewFeedback = codeVerdict.Feedback
			demoFeedback = ""
			continue
		}
		demoApproved, dv, err := verifyPRFeedbackDemo(ctx, rt, in, state, verifyDemo, round, cycle, stepCycle)
		if err != nil {
			return "", err
		}
		lastDemoVerdict = dv
		demoFeedback = dv.Feedback
		if demoApproved {
			state.MaxImplCyclesReached = false
			state.DemoFailureReason = ""
			return summary, nil
		}
		reviewFeedback = ""
	}
	state.MaxImplCyclesReached = true
	state.DemoFailureReason = buildMaxImplCyclesFailureReason(in.MaxImplCycles, lastCodeVerdict, lastDemoVerdict, false)
	return summary, nil
}

func verifyPRFeedbackDemo(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	verifyDemo bool,
	round, cycle, stepCycle int,
) (bool, workflowrt.ReviewVerdict, error) {
	if !verifyDemo {
		return true, workflowrt.ReviewVerdict{}, nil
	}
	demoVerdict, err := runSandboxedDemoVerify(ctx, rt, in, state, stepCycle, "PR Review")
	if err != nil {
		return false, workflowrt.ReviewVerdict{}, fmt.Errorf("pr-feedback-demo-verify round %d cycle %d: %w", round, cycle, err)
	}
	state.DemoVerdict = demoVerdict.Verdict
	state.DemoFeedback = demoVerdict.Feedback
	state.DemoNotes = collectDemoNonBlockingNotes(demoVerdict)
	if demoVerdict.Verdict == "approve" {
		return true, demoVerdict, nil
	}
	return false, demoVerdict, nil
}

func formatPRFeedbackReply(round int, kindsSummary, agentSummary, headSHA string, pushedNewCommit, demoRefreshed bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Addressed PR feedback (round %d: `%s`).\n\n", round, kindsSummary)
	if agentSummary != "" {
		fmt.Fprintf(&b, "%s\n\n", workflowrt.TruncateText(agentSummary, 1500))
	}
	switch {
	case pushedNewCommit && demoRefreshed:
		fmt.Fprintf(&b, "Updated commit `%s` pushed, CI is green, and the visual demo in the PR description has been refreshed. Ready for re-review.", headSHA)
	case pushedNewCommit:
		fmt.Fprintf(&b, "Updated commit `%s` pushed and CI is green. Ready for re-review.", headSHA)
	case demoRefreshed:
		b.WriteString("The visual demo in the PR description has been refreshed. Ready for re-review.")
	default:
		b.WriteString("No additional code changes were needed.")
	}
	return b.String()
}

func needsMaxImplCyclesHandoffBody(state workflowrt.DevFlowState) bool {
	if state.MaxImplCyclesReached || strings.TrimSpace(state.DemoFailureReason) != "" {
		return true
	}
	if rv := strings.TrimSpace(state.ReviewVerdict); rv != "" && rv != "approve" {
		return true
	}
	if dv := strings.TrimSpace(state.DemoVerdict); dv != "" && dv != "approve" && dv != "skipped" {
		return true
	}
	return false
}

func formatMaxImplCyclesHandoffPRBody(state workflowrt.DevFlowState) string {
	var b strings.Builder
	issueID := strings.TrimSpace(state.IssueID)
	title := strings.TrimSpace(state.Title)
	switch {
	case issueID != "" && title != "":
		fmt.Fprintf(&b, "## %s — %s\n\n", issueID, title)
	case issueID != "":
		fmt.Fprintf(&b, "## %s\n\n", issueID)
	case title != "":
		fmt.Fprintf(&b, "## %s\n\n", title)
	}

	b.WriteString("### Human Review Handoff (`MaxImplCycles` Reached)\n\n")
	if state.ImplCycles > 0 {
		fmt.Fprintf(&b, "Automated implementation and verification reached the `MaxImplCycles` limit (%d cycle(s)) and handed this PR off for human review without an attached verified visual demo.\n\n", state.ImplCycles)
	} else {
		b.WriteString("Automated implementation and verification reached the `MaxImplCycles` limit and handed this PR off for human review without an attached verified visual demo.\n\n")
	}

	reviewVerdict := strings.TrimSpace(state.ReviewVerdict)
	if reviewVerdict == "" {
		reviewVerdict = "unapproved"
	}
	demoVerdict := strings.TrimSpace(state.DemoVerdict)
	if demoVerdict == "" {
		if reviewVerdict != "approve" {
			demoVerdict = "not run (blocked by code review)"
		} else {
			demoVerdict = "unverified"
		}
	}

	fmt.Fprintf(&b, "- **Code Review Verdict:** `%s`\n", reviewVerdict)
	fmt.Fprintf(&b, "- **Visual Demo Verdict:** `%s`\n", demoVerdict)
	if state.DemoSalvageUsed {
		b.WriteString("- **1-Shot Demo Salvage Pass:** Attempted (demo-only; zero repository edits) and did not produce a verified demo.\n")
	}

	reason := strings.TrimSpace(state.DemoFailureReason)
	if reason == "" {
		reason = deriveFallbackHandoffReason(state)
	}
	fmt.Fprintf(&b, "- **Why No Verified Visual Demo Is Attached:** %s\n", reason)

	if detail := selectHandoffFailureDetail(state); detail != "" {
		fmt.Fprintf(&b, "\n### Last Verification Details\n\n%s\n", workflowrt.TruncateText(detail, 2500))
	}
	if included := workflowrt.FormatIncludedIssuesPRSection(state); included != "" {
		b.WriteString("\n")
		b.WriteString(included)
		b.WriteByte('\n')
	}

	if footer := formatPRReferenceFooter(state); footer != "" {
		b.WriteString("\n---\n")
		b.WriteString(footer)
	}
	return strings.TrimSpace(b.String()) + "\n"
}

func deriveFallbackHandoffReason(state workflowrt.DevFlowState) string {
	rv := strings.TrimSpace(state.ReviewVerdict)
	if rv != "" && rv != "approve" {
		return "Code review did not approve within `MaxImplCycles`, so visual demo capture and verification were not finalized."
	}
	if state.DemoSalvageUsed {
		return "Visual demo capture/verification failed even after the 1-shot demo-only salvage pass."
	}
	return "Visual demo capture/verification did not pass within `MaxImplCycles`."
}

func selectHandoffFailureDetail(state workflowrt.DevFlowState) string {
	if rv := strings.TrimSpace(state.ReviewVerdict); rv != "" && rv != "approve" {
		if fb := strings.TrimSpace(state.ReviewFeedback); fb != "" {
			return fb
		}
	}
	if fb := strings.TrimSpace(state.DemoFeedback); fb != "" {
		return fb
	}
	return strings.TrimSpace(state.ReviewFeedback)
}
