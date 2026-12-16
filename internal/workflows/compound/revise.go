package compound

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/langfuse"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
)

const (
	compoundReviseActionNoop   = "noop"
	compoundReviseActionMerged = "merged"
	compoundReviseActionRevise = "revise"

	compoundReplyPrefixAddressed = "Addressed compound PR feedback (round "
	compoundReplyPrefixReplied   = "Replied to compound PR feedback (round "
	compoundReplyPrefixHeld      = "Held compound PR revision (round "
)

// ReviseInput is the Hatchet workflow input for compound-revise.
type ReviseInput struct {
	Repo                string  `json:"repo"`
	PRNumber            int     `json:"pr_number"`
	EventAction         string  `json:"event_action,omitempty"`
	Author              string  `json:"author,omitempty"`
	Model               string  `json:"model,omitempty"`
	MaxNetAgentsMDLines int     `json:"max_net_agents_md_lines,omitempty"`
	MaxTokenDeltaPct    float64 `json:"max_token_delta_pct,omitempty"`
	MaxCICycles         int     `json:"max_ci_cycles,omitempty"`
	DryRun              bool    `json:"dry_run,omitempty"`
}

func (in ReviseInput) withDefaults() ReviseInput {
	in.Repo = strings.Trim(strings.TrimSpace(in.Repo), "/")
	in.Model = strings.TrimSpace(in.Model)
	if in.MaxNetAgentsMDLines <= 0 {
		in.MaxNetAgentsMDLines = defaultMaxNetAgentsMDLines
	}
	if in.MaxTokenDeltaPct <= 0 {
		in.MaxTokenDeltaPct = defaultMaxTokenDeltaPct
	}
	if in.MaxCICycles <= 0 {
		in.MaxCICycles = defaultMaxCompoundCICycles
	}
	return in
}

func (in ReviseInput) asCompoundFlowInput() compoundFlowInput {
	return compoundFlowInput{
		MaxNetAgentsMDLines: in.MaxNetAgentsMDLines,
		MaxTokenDeltaPct:    in.MaxTokenDeltaPct,
		MaxCICycles:         in.MaxCICycles,
		Model:               in.Model,
		DryRun:              in.DryRun,
	}.withDefaults()
}

type compoundReviseState struct {
	RunDate           string                  `json:"run_date"`
	Repo              string                  `json:"repo"`
	PRNumber          int                     `json:"pr_number"`
	Decision          string                  `json:"decision"`
	Round             int                     `json:"round,omitempty"`
	Feedback          string                  `json:"feedback,omitempty"`
	InitialCIFeedback string                  `json:"initial_ci_feedback,omitempty"`
	InlineComments    []forge.PRReviewComment `json:"inline_comments,omitempty"`
	BeforeHeadSHA     string                  `json:"before_head_sha,omitempty"`
	CurrentDiff       string                  `json:"current_diff,omitempty"`
	ReplyOnly         bool                    `json:"reply_only,omitempty"`
	Merged            bool                    `json:"merged,omitempty"`
	DryRun            bool                    `json:"dry_run,omitempty"`
	Target            compoundTargetState     `json:"target,omitzero"`
	Trace             []string                `json:"trace,omitempty"`
}

func compoundReviseConcurrency() hatchet.Concurrency {
	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	return hatchet.Concurrency{
		Expression:    "input.repo",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	}
}

// RegisterRevise registers the event-driven compound-revise workflow that responds
// to human reviews/comments and auto-merges approved rolling [Compound] PRs.
func RegisterRevise(client *hatchet.Client, rt workflowrt.Runtime) hatchet.WorkflowBase {
	return New(rt).RegisterRevise(client)
}

// RegisterRevise registers the event-driven compound-revise workflow using f's BaseFlow policies.
func (f Flow) RegisterRevise(client *hatchet.Client) hatchet.WorkflowBase {
	rt := f.Runtime
	wf := client.NewWorkflow(
		forge.CompoundReviseWorkflowName,
		hatchet.WithWorkflowConcurrency(compoundReviseConcurrency()),
	)

	triage := wf.NewDurableTask("triage-compound-pr", f.handleTriageCompoundPR, f.SandboxTaskOpts()...)

	revise := wf.NewDurableTask("revise-compound", func(ctx hatchet.DurableContext, raw ReviseInput) (compoundReviseState, error) {
		return handleReviseCompound(ctx, raw, triage, rt)
	}, f.SandboxTaskOpts(triage)...)

	evalAndUpdate := wf.NewDurableTask("eval-and-update-pr", func(ctx hatchet.DurableContext, raw ReviseInput) (compoundReviseState, error) {
		return handleEvalAndUpdateCompoundPR(ctx, raw, revise, rt)
	}, f.SandboxTaskOpts(revise)...)

	wf.NewDurableTask("ci-and-fix", func(ctx hatchet.DurableContext, raw ReviseInput) (compoundReviseState, error) {
		return f.handleCompoundReviseCIAndFix(ctx, raw, evalAndUpdate)
	}, f.SandboxTaskOpts(evalAndUpdate)...)

	return wf
}

func handleTriageCompoundPR(ctx hatchet.DurableContext, raw ReviseInput, rt workflowrt.Runtime) (compoundReviseState, error) {
	return New(rt).handleTriageCompoundPR(ctx, raw)
}

func (f Flow) handleTriageCompoundPR(ctx hatchet.DurableContext, raw ReviseInput) (compoundReviseState, error) {
	in := raw.withDefaults()
	runDate := f.Now().UTC().Format("2006-01-02")
	state := compoundReviseState{
		RunDate:  runDate,
		Repo:     in.Repo,
		PRNumber: in.PRNumber,
		Decision: compoundReviseActionNoop,
		DryRun:   in.DryRun,
	}
	if in.Repo == "" || in.PRNumber <= 0 {
		return state, errors.New("triage-compound-pr: repo and positive pr_number are required")
	}
	if f.Forge == nil {
		return state, errors.New("triage-compound-pr: forge provider is not configured")
	}

	binding, ok := lookupCompoundBindingByRepo(f.Projects, in.Repo)
	if !ok {
		state.Trace = append(state.Trace, "triage:untracked-or-disabled")
		return state, nil
	}
	provider, err := f.Forge(binding.Config.GitProvider, binding.Config.GitRemote)
	if err != nil {
		return state, fmt.Errorf("triage-compound-pr: init forge provider: %w", err)
	}
	activity, err := fetchCompoundPRActivity(ctx, provider, in.Repo, in.PRNumber)
	if err != nil {
		return state, err
	}
	if reason := validateOpenCompoundPR(activity.PR); reason != "" {
		state.Trace = append(state.Trace, "triage:"+reason)
		return state, nil
	}

	seenReviews, seenComments, handledRounds := seedCompoundHandledFeedback(activity, binding.Config.BotUsername)
	reviews := filterCompoundHumanReviews(activity.Reviews, binding.Config.BotUsername, seenReviews)
	comments := filterCompoundHumanComments(activity.Comments, binding.Config.BotUsername, seenComments)
	if len(reviews) == 0 && len(comments) == 0 {
		state.Trace = append(state.Trace, "triage:no-new-feedback")
		return state, nil
	}

	if approver, approved := compoundLatestApprovalWins(reviews, comments); approved {
		return f.handleCompoundApprovalMerge(ctx, binding.Config, provider, in, activity.PR.HeadSHA, approver, state)
	}

	feedback := formatCompoundPRFeedback(reviews, comments)
	if feedback == "" {
		state.Trace = append(state.Trace, "triage:empty-feedback")
		return state, nil
	}

	baseBranch := cmp.Or(strings.TrimSpace(activity.PR.Base), strings.TrimSpace(binding.Config.BaseBranch), "main")
	state.Decision = compoundReviseActionRevise
	state.Round = handledRounds + 1
	state.Feedback = feedback
	state.InitialCIFeedback = fetchExistingCIFailureForTriage(ctx, binding.Config, provider, in.Repo, activity.PR.HeadSHA)
	state.InlineComments = collectCompoundInlineComments(reviews)
	state.Target = compoundTargetState{
		Project:        binding.Name,
		Repo:           binding.Config.Repo,
		BaseBranch:     baseBranch,
		CompoundBranch: defaultCompoundBranch,
		HeadSHA:        strings.TrimSpace(activity.PR.HeadSHA),
		PRNumber:       activity.PR.Number,
		PRURL:          activity.PR.HTMLURL,
		PRDraft:        activity.PR.Draft,
		PRState:        "open",
	}
	state.Trace = append(state.Trace, fmt.Sprintf("triage:revise:round=%d", state.Round))
	return state, nil
}

func (f Flow) handleCompoundApprovalMerge(
	ctx hatchet.DurableContext,
	cfg linear.ProjectConfig,
	provider forge.Provider,
	in ReviseInput,
	headSHA, approver string,
	state compoundReviseState,
) (compoundReviseState, error) {
	if in.DryRun {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound-revise] dry_run=true; would auto-merge %s#%d (approved by @%s)", in.Repo, in.PRNumber, approver))
		state.Decision = compoundReviseActionNoop
		state.Trace = append(state.Trace, "triage:approved-dry-run")
		return state, nil
	}
	ciOK, ciSummary, err := f.checkApprovalCIStatus(ctx, cfg, provider, in.Repo, headSHA)
	if err != nil {
		return state, fmt.Errorf("triage-compound-pr: check CI before auto-merge %s#%d: %w", in.Repo, in.PRNumber, err)
	}
	if !ciOK {
		msg := fmt.Sprintf("Auto-merge blocked after approval by @%s: CI is failing on `%s` (%s). Fix CI before merging.", approver, shortCompoundSHA(headSHA), ciSummary)
		if _, commentErr := provider.CreatePRComment(ctx, in.Repo, in.PRNumber, msg); commentErr != nil {
			workflowrt.SafeLog(ctx, fmt.Sprintf("[compound-revise] warning: failed posting CI merge block comment on %s#%d: %v", in.Repo, in.PRNumber, commentErr))
		}
		state.Trace = append(state.Trace, "triage:merge-blocked-ci")
		return state, fmt.Errorf("triage-compound-pr: auto-merge blocked for %s#%d because CI is failing on %s: %s", in.Repo, in.PRNumber, shortCompoundSHA(headSHA), ciSummary)
	}
	if err := provider.MergePR(ctx, in.Repo, in.PRNumber); err != nil {
		return state, fmt.Errorf("triage-compound-pr: auto-merge %s#%d: %w", in.Repo, in.PRNumber, err)
	}
	workflowrt.SafeLog(ctx, fmt.Sprintf("[compound-revise] auto-merged %s#%d after approval by @%s", in.Repo, in.PRNumber, approver))
	state.Decision = compoundReviseActionMerged
	state.Merged = true
	state.Trace = append(state.Trace, fmt.Sprintf("triage:merged:by=%s", approver))
	return state, nil
}

func lookupCompoundBindingByRepo(registry map[string]linear.ProjectConfig, repo string) (compoundProjectBinding, bool) {
	for _, k := range slices.Sorted(maps.Keys(registry)) {
		cfg := registry[k]
		if cfg.Compound.Enabled && strings.EqualFold(strings.Trim(strings.TrimSpace(cfg.Repo), "/"), repo) {
			return compoundProjectBinding{Name: k, Config: cfg}, true
		}
	}
	return compoundProjectBinding{}, false
}

func fetchCompoundPRActivity(ctx context.Context, provider forge.Provider, repo string, prNumber int) (forge.PRActivity, error) {
	pr, err := provider.GetPR(ctx, repo, prNumber)
	if err != nil {
		return forge.PRActivity{}, fmt.Errorf("triage-compound-pr: get PR #%d: %w", prNumber, err)
	}
	reviews, err := provider.ListPRReviews(ctx, repo, prNumber)
	if err != nil {
		return forge.PRActivity{}, fmt.Errorf("triage-compound-pr: list PR #%d reviews: %w", prNumber, err)
	}
	comments, err := provider.ListPRComments(ctx, repo, prNumber)
	if err != nil {
		return forge.PRActivity{}, fmt.Errorf("triage-compound-pr: list PR #%d comments: %w", prNumber, err)
	}
	return forge.PRActivity{PR: pr, Reviews: reviews, Comments: comments}, nil
}

func validateOpenCompoundPR(pr forge.PullRequest) string {
	if pr.Merged {
		return "already-merged"
	}
	if !strings.EqualFold(strings.TrimSpace(pr.State), "open") {
		return "not-open"
	}
	if !strings.EqualFold(strings.TrimSpace(pr.Head), defaultCompoundBranch) {
		return "non-compound-branch"
	}
	return ""
}

func seedCompoundHandledFeedback(activity forge.PRActivity, botUsername string) (map[int64]bool, map[int64]bool, int) {
	seenReviews := make(map[int64]bool)
	seenComments := make(map[int64]bool)
	var latestReplyAt time.Time
	var handledRounds int
	for _, c := range activity.Comments {
		if !isCompoundBotReplyComment(c.Body, c.Author, botUsername) {
			continue
		}
		handledRounds++
		if c.CreatedAt.After(latestReplyAt) {
			latestReplyAt = c.CreatedAt
		}
	}
	if handledRounds == 0 || latestReplyAt.IsZero() {
		return seenReviews, seenComments, 0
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
	return seenReviews, seenComments, handledRounds
}

func isCompoundBotReplyComment(body, author, botUsername string) bool {
	if botUsername != "" && !strings.EqualFold(strings.TrimSpace(author), strings.TrimSpace(botUsername)) {
		return false
	}
	trimmed := strings.TrimSpace(body)
	return strings.HasPrefix(trimmed, compoundReplyPrefixAddressed) ||
		strings.HasPrefix(trimmed, compoundReplyPrefixReplied) ||
		strings.HasPrefix(trimmed, compoundReplyPrefixHeld)
}

func filterCompoundHumanReviews(reviews []forge.PRReview, botUsername string, seen map[int64]bool) []forge.PRReview {
	out := make([]forge.PRReview, 0, len(reviews))
	for _, r := range reviews {
		if r.Dismissed || seen[r.ID] || sameCompoundUser(r.Author, botUsername) {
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

func filterCompoundHumanComments(comments []forge.PRComment, botUsername string, seen map[int64]bool) []forge.PRComment {
	out := make([]forge.PRComment, 0, len(comments))
	for _, c := range comments {
		if seen[c.ID] || sameCompoundUser(c.Author, botUsername) || strings.TrimSpace(c.Body) == "" {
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

func sameCompoundUser(author, botUsername string) bool {
	if strings.TrimSpace(botUsername) == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(author), strings.TrimSpace(botUsername))
}

func compoundLatestApprovalWins(reviews []forge.PRReview, comments []forge.PRComment) (string, bool) {
	var approvedAt, latestFeedbackAt time.Time
	var approver string
	hasApproval, hasFeedback := false, false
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
	if !hasApproval || (hasFeedback && latestFeedbackAt.After(approvedAt)) {
		return "", false
	}
	return approver, true
}

func formatCompoundPRFeedback(reviews []forge.PRReview, comments []forge.PRComment) string {
	var b strings.Builder
	for _, r := range reviews {
		if r.State == forge.ReviewStateApproved {
			continue
		}
		author := cmp.Or(strings.TrimSpace(r.Author), "reviewer")
		fmt.Fprintf(&b, "### PR Review (%s) by @%s\n\n", r.State, author)
		if body := strings.TrimSpace(r.Body); body != "" {
			fmt.Fprintf(&b, "%s\n\n", body)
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
			fmt.Fprintf(&b, "- Inline comment [#%d] on `%s` by @%s: %s\n", ic.ID, loc, cmp.Or(strings.TrimSpace(ic.Author), author), strings.TrimSpace(ic.Body))
			if hunk := strings.TrimSpace(ic.DiffHunk); hunk != "" {
				fmt.Fprintf(&b, "  ```diff\n  %s\n  ```\n", workflowrt.TruncateText(hunk, 400))
			}
		}
		if len(r.Comments) > 0 {
			b.WriteByte('\n')
		}
	}
	for _, c := range comments {
		author := cmp.Or(strings.TrimSpace(c.Author), "reviewer")
		fmt.Fprintf(&b, "### PR Conversation Comment by @%s\n\n%s\n\n", author, strings.TrimSpace(c.Body))
	}
	return strings.TrimSpace(b.String())
}

func collectCompoundInlineComments(reviews []forge.PRReview) []forge.PRReviewComment {
	var out []forge.PRReviewComment
	for _, r := range reviews {
		if r.State == forge.ReviewStateApproved {
			continue
		}
		for _, ic := range r.Comments {
			if ic.CommitID == "" {
				ic.CommitID = r.CommitID
			}
			out = append(out, ic)
		}
	}
	return out
}

func postCompoundInlineReplies(ctx hatchet.Context, provider forge.Provider, state compoundReviseState, fallbackBody string) {
	replier, ok := provider.(forge.ReviewCommentReplier)
	if !ok || len(state.InlineComments) == 0 {
		return
	}
	replies := forge.BuildReviewCommentReplies(state.InlineComments, state.Target.Proposal.CommentReplies, fallbackBody)
	if len(replies) == 0 {
		return
	}
	if err := replier.ReplyToReviewComments(ctx, state.Repo, state.PRNumber, replies); err != nil {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound-revise] warning: inline comment replies on %s#%d failed: %v", state.Repo, state.PRNumber, err))
	}
}

func handleReviseCompound(ctx hatchet.DurableContext, raw ReviseInput, parent *hatchet.Task, rt workflowrt.Runtime) (compoundReviseState, error) {
	state, err := readCompoundReviseParentState(ctx, parent)
	if err != nil {
		return compoundReviseState{}, err
	}
	if state.Decision != compoundReviseActionRevise {
		state.Trace = append(state.Trace, "revise-compound:skipped")
		return state, nil
	}
	in := raw.withDefaults()
	if err := reviseCompoundTarget(ctx, rt, in, &state, "", 1); err != nil {
		return state, err
	}
	if state.ReplyOnly {
		state.Trace = append(state.Trace, "revise-compound:reply-only")
	} else {
		state.Trace = append(state.Trace, fmt.Sprintf("revise-compound:files=%d", len(state.Target.ChangedFiles)))
	}
	return state, nil
}

func reviseCompoundTarget(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	in ReviseInput,
	state *compoundReviseState,
	evalFeedback string,
	attempt int,
) error {
	target := &state.Target
	cfg, ok := rt.Projects[target.Project]
	if !ok {
		return fmt.Errorf("revise-compound: unknown project %q", target.Project)
	}
	if rt.Sandbox == nil {
		return errors.New("revise-compound: sandbox runner is not configured")
	}

	hasEvalsDir, isHatcheryRepo, err := prepareReviseWorkspace(ctx, rt, cfg, state, attempt)
	if err != nil {
		return err
	}
	if !hasEvalsDir {
		return fmt.Errorf("revise-compound %s: missing required Harbor eval tasks under %s/", target.Repo, cfg.Compound.EffectiveEvalTasksDir())
	}

	stepRT := rt.WithProjectImage(target.RootfsImage)
	designSystemPath, _ := allowedDesignSystemCompoundPath(cfg.UIDesign)
	promptText, err := stepRT.RenderPrompt(prompts.Compounder, prompts.CompounderData{
		Repo:                target.Repo,
		BaseBranch:          target.BaseBranch,
		CompoundBranch:      target.CompoundBranch,
		RunDate:             state.RunDate,
		MaxNetAgentsMDLines: in.MaxNetAgentsMDLines,
		HasEvalsDir:         hasEvalsDir,
		IsHatcheryRepo:      isHatcheryRepo,
		EvalFeedback:        evalFeedback,
		IOSUIDesignEnabled:  cfg.UIDesign.HasIOSMobbinUIDesign(),
		DesignSystemPath:    designSystemPath,
		PRNumber:            state.PRNumber,
		PRFeedback:          state.Feedback,
		CurrentDiff:         state.CurrentDiff,
		CIFeedback:          state.InitialCIFeedback,
	})
	if err != nil {
		return err
	}

	resolvedModel, err := resolveCompoundModel(stepRT, in.Model, target.Project, cfg)
	if err != nil {
		return fmt.Errorf("revise-compound %s: %w", target.Repo, err)
	}
	res, out, err := runCompoundAgyStep(ctx, stepRT, workflowrt.AgyStepSpec{
		Workflow:   forge.CompoundReviseWorkflowName,
		Stage:      "revise-compound",
		Cycle:      attempt,
		Model:      workflowrt.FormatExecutionModel(resolvedModel),
		Mode:       workflowrt.AgyModeAuto,
		PromptName: prompts.Compounder,
		Prompt:     promptText,
		JSONSchema: prompts.CompoundProposalSchema,
		ResumeFrom: target.WorkspaceJobID,
		Image:      target.RootfsImage,
		Repo:       target.Repo,
	})
	if res.ID != "" {
		target.WorkspaceJobID = res.ID
	}
	if err != nil {
		return err
	}

	proposal, err := parseAgyCompoundProposal(out)
	if err != nil {
		return fmt.Errorf("revise-compound %s: %w", target.Repo, err)
	}
	target.Proposal = proposal
	return inspectReviseCompoundChanges(ctx, stepRT, in, cfg, state, attempt)
}

func prepareReviseWorkspace(
	ctx hatchet.Context,
	codeRT workflowrt.Runtime,
	cfg linear.ProjectConfig,
	state *compoundReviseState,
	attempt int,
) (bool, bool, error) {
	target := &state.Target
	if attempt > 1 && strings.TrimSpace(target.WorkspaceJobID) != "" {
		cmd := buildReviseRetryPrepCommand(cfg.Compound.EffectiveEvalTasksDir())
		stepRT := codeRT.WithProjectImage(target.RootfsImage)
		res, err := stepRT.Sandbox.RunStep(ctx, "compound-revise-prep", attempt, microvm.Request{
			Command:    cmd,
			ResumeFrom: target.WorkspaceJobID,
			Image:      target.RootfsImage,
		})
		if err != nil {
			return false, false, fmt.Errorf("revise-compound: retry prep %s: %w", target.Repo, err)
		}
		if res.ID != "" {
			target.WorkspaceJobID = res.ID
		}
		return workflowrt.ParseBoolMarker(res.Stdout, "HAS_EVALS_DIR="), workflowrt.ParseBoolMarker(res.Stdout, "IS_HATCHERY_REPO="), nil
	}

	cloneURL, err := resolveCompoundCloneURL(target.Project, cfg)
	if err != nil {
		return false, false, err
	}
	pState := workflowrt.ProjectDevFlowState(cfg)
	cmd := buildCompoundReviseCheckoutCommand(cloneURL, target.BaseBranch, target.CompoundBranch, cfg.GitAuthor.Name, cfg.GitAuthor.Email, cfg.Compound.EffectiveEvalTasksDir())
	res, err := codeRT.Sandbox.RunStep(ctx, "compound-revise-checkout", attempt, microvm.Request{
		Command:     cmd,
		Credentials: []string{pState.GitCredential()},
	})
	if err != nil {
		return false, false, fmt.Errorf("revise-compound: checkout %s: %w", target.Repo, err)
	}
	target.WorkspaceJobID = res.ID
	stdout, _ := workflowrt.ReadFullStepLogs(ctx, codeRT.Sandbox, res)
	if sha := workflowrt.ParseHeadSHA(stdout); sha != "" {
		state.BeforeHeadSHA = sha
		target.HeadSHA = sha
	}
	state.CurrentDiff = parseCompoundDiffOutput(stdout)
	if !pState.UsesMacOSCodeRunner() {
		image, imgErr := codeRT.EnsureProjectImage(ctx, target.WorkspaceJobID, target.Repo, cfg.Dockerfile)
		if imgErr != nil {
			return false, false, fmt.Errorf("revise-compound: ensure rootfs image for %s: %w", target.Repo, imgErr)
		}
		target.RootfsImage = image
	}
	return workflowrt.ParseBoolMarker(stdout, "HAS_EVALS_DIR="), workflowrt.ParseBoolMarker(stdout, "IS_HATCHERY_REPO="), nil
}

func buildCompoundReviseCheckoutCommand(cloneURL, baseBranch, compoundBranch, authorName, authorEmail, evalTasksDir string) string {
	tasksDir := cmp.Or(strings.TrimSpace(evalTasksDir), linear.DefaultCompoundEvalTasksDir)
	baseRef := "origin/" + cmp.Or(strings.TrimSpace(baseBranch), "main")
	lines := []string{
		"set -eu",
		fmt.Sprintf("git clone --branch %s %s .", workflowrt.ShellQuote(baseBranch), workflowrt.ShellQuote(cloneURL)),
		fmt.Sprintf("git fetch origin %s", workflowrt.ShellQuote(compoundBranch)),
		fmt.Sprintf("git checkout -B %s %s", workflowrt.ShellQuote(compoundBranch), workflowrt.ShellQuote("origin/"+compoundBranch)),
	}
	if strings.TrimSpace(authorName) != "" {
		lines = append(lines, fmt.Sprintf("git config user.name %s", workflowrt.ShellQuote(strings.TrimSpace(authorName))))
	}
	if strings.TrimSpace(authorEmail) != "" {
		lines = append(lines, fmt.Sprintf("git config user.email %s", workflowrt.ShellQuote(strings.TrimSpace(authorEmail))))
	}
	lines = append(lines,
		fmt.Sprintf(`if [ -d %s ] && find %s -maxdepth 2 -name task.toml -type f 2>/dev/null | grep -q .; then echo "HAS_EVALS_DIR=true"; else echo "HAS_EVALS_DIR=false"; fi`, workflowrt.ShellQuote(tasksDir), workflowrt.ShellQuote(tasksDir)),
		`if [ -d prompts ] && [ -d internal/prompts ]; then echo "IS_HATCHERY_REPO=true"; else echo "IS_HATCHERY_REPO=false"; fi`,
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
		`echo "COMPOUND_DIFF_START"`,
		fmt.Sprintf(`git diff %s..HEAD | head -c 24000`, workflowrt.ShellQuote(baseRef)),
		`echo ""`,
		`echo "COMPOUND_DIFF_END"`,
	)
	return strings.Join(lines, "\n")
}

func buildReviseRetryPrepCommand(evalTasksDir string) string {
	tasksDir := cmp.Or(strings.TrimSpace(evalTasksDir), linear.DefaultCompoundEvalTasksDir)
	return strings.Join([]string{
		"set -eu",
		fmt.Sprintf(`if [ -d %s ] && find %s -maxdepth 2 -name task.toml -type f 2>/dev/null | grep -q .; then echo "HAS_EVALS_DIR=true"; else echo "HAS_EVALS_DIR=false"; fi`, workflowrt.ShellQuote(tasksDir), workflowrt.ShellQuote(tasksDir)),
		`if [ -d prompts ] && [ -d internal/prompts ]; then echo "IS_HATCHERY_REPO=true"; else echo "IS_HATCHERY_REPO=false"; fi`,
	}, "\n")
}

func parseCompoundDiffOutput(stdout string) string {
	var lines []string
	inDiff := false
	for rawLine := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		switch trimmed {
		case "COMPOUND_DIFF_START":
			inDiff = true
		case "COMPOUND_DIFF_END":
			inDiff = false
		default:
			if inDiff {
				lines = append(lines, rawLine)
			}
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func inspectReviseCompoundChanges(
	ctx hatchet.Context,
	stepRT workflowrt.Runtime,
	in ReviseInput,
	cfg linear.ProjectConfig,
	state *compoundReviseState,
	attempt int,
) error {
	target := &state.Target
	var extraPaths []string
	if designPath, ok := allowedDesignSystemCompoundPath(cfg.UIDesign); ok {
		extraPaths = append(extraPaths, designPath)
	}
	evalTasksDir := cfg.Compound.EffectiveEvalTasksDir()
	if evalTasksDir != linear.DefaultCompoundEvalTasksDir {
		extraPaths = append(extraPaths, evalTasksDir)
	}
	inspectCmd := buildCompoundInspectCommand(target.BaseBranch, target.CompoundBranch, attempt, extraPaths...)
	res, err := stepRT.Sandbox.RunStep(ctx, "compound-revise-inspect", attempt, microvm.Request{
		Command:    inspectCmd,
		ResumeFrom: target.WorkspaceJobID,
		Image:      target.RootfsImage,
	})
	if err != nil {
		return fmt.Errorf("revise-compound: inspect changes on %s: %w", target.Repo, err)
	}
	if res.ID != "" {
		target.WorkspaceJobID = res.ID
	}
	stdout, _ := workflowrt.ReadFullStepLogs(ctx, stepRT.Sandbox, res)
	newSHA := workflowrt.ParseHeadSHA(stdout)
	if newSHA != "" {
		target.HeadSHA = newSHA
	}

	if state.BeforeHeadSHA != "" && newSHA == state.BeforeHeadSHA && strings.TrimSpace(target.Proposal.Reply) != "" {
		state.ReplyOnly = true
		return nil
	}

	changedFiles, netDelta, baselineTar, candidateTar := parseCompoundInspectOutput(stdout)
	if err := validateCompoundChangesForProjectWithEvalDir(changedFiles, netDelta, in.MaxNetAgentsMDLines, cfg.UIDesign, evalTasksDir); err != nil {
		return fmt.Errorf("revise-compound %s: %w", target.Repo, err)
	}
	state.ReplyOnly = false
	target.ChangedFiles = changedFiles
	target.AgentsMDNetDelta = netDelta
	target.NewCompoundTasks = extractNewCompoundTaskIDsFromDir(changedFiles, evalTasksDir)
	target.BaselineTarB64 = baselineTar
	target.CandidateTarB64 = candidateTar
	return nil
}

func handleEvalAndUpdateCompoundPR(ctx hatchet.DurableContext, raw ReviseInput, parent *hatchet.Task, rt workflowrt.Runtime) (compoundReviseState, error) {
	state, err := readCompoundReviseParentState(ctx, parent)
	if err != nil {
		return compoundReviseState{}, err
	}
	if state.Decision != compoundReviseActionRevise {
		state.Trace = append(state.Trace, "eval-and-update-pr:skipped")
		return state, nil
	}
	in := raw.withDefaults()
	cfg, ok := rt.Projects[state.Target.Project]
	if !ok {
		return state, fmt.Errorf("eval-and-update-pr: unknown project %q", state.Target.Project)
	}
	if rt.Forge == nil {
		return state, errors.New("eval-and-update-pr: forge provider is not configured")
	}
	provider, err := rt.Forge(cfg.GitProvider, cfg.GitRemote)
	if err != nil {
		return state, fmt.Errorf("eval-and-update-pr: init forge provider: %w", err)
	}

	if state.ReplyOnly {
		return finishCompoundReplyOnly(ctx, provider, in, state)
	}
	if rt.EvalGate == nil {
		return state, errors.New("eval-and-update-pr: harbor eval gate runner is not configured")
	}

	workflowRunID := workflowrt.SafeWorkflowRunID(ctx, "")
	if err := runReviseEvalGateWithRetry(ctx, rt, in, workflowRunID, &state); err != nil {
		return state, err
	}
	state.Target.BaselineTarB64 = ""
	state.Target.CandidateTarB64 = ""

	if in.DryRun {
		state.Trace = append(state.Trace, "eval-and-update-pr:dry-run")
		return state, nil
	}
	if !state.Target.EvalPassed {
		return finishCompoundReviseGateFailed(ctx, provider, state)
	}
	return finishCompoundRevisePublished(ctx, rt, provider, cfg, state)
}

func runReviseEvalGateWithRetry(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	in ReviseInput,
	workflowRunID string,
	state *compoundReviseState,
) error {
	target := &state.Target
	cfg := rt.Projects[target.Project]
	flowIn := in.asCompoundFlowInput()
	for attempt := 1; attempt <= 2; attempt++ {
		target.EvalAttempts = attempt
		tiers := resolveCompoundEvalTiers(nil, target.ChangedFiles, target.NewCompoundTasks)
		resolvedModel, err := resolveCompoundModel(rt, in.Model, target.Project, cfg)
		if err != nil {
			return fmt.Errorf("eval-and-update-pr %s (attempt %d): %w", target.Repo, attempt, err)
		}
		designSystemPath, _ := allowedDesignSystemCompoundPath(cfg.UIDesign)
		evalResp, err := rt.EvalGate(ctx, workflowrt.HarborEvalGateRequest{
			RunDate:            state.RunDate,
			Attempt:            attempt,
			Repo:               target.Repo,
			BaseBranch:         target.BaseBranch,
			CompoundBranch:     target.CompoundBranch,
			Model:              workflowrt.FormatExecutionModel(resolvedModel),
			Tiers:              tiers,
			MaxTokenDeltaPct:   flowIn.MaxTokenDeltaPct,
			BaselineTarB64:     target.BaselineTarB64,
			CandidateTarB64:    target.CandidateTarB64,
			NewCompoundTasks:   target.NewCompoundTasks,
			DesignSystemPath:   designSystemPath,
			EvalTasksDir:       cfg.Compound.EffectiveEvalTasksDir(),
			EvalMode:           cfg.Compound.EffectiveEvalMode(),
			RequireTargetTasks: true,
		})
		if err != nil {
			return fmt.Errorf("eval-and-update-pr %s (attempt %d): %w", target.Repo, attempt, err)
		}

		passed, reasons := evaluateHarborScorecardGate(evalResp.Scorecard, target.NewCompoundTasks, flowIn.MaxTokenDeltaPct)
		evalResp.Scorecard.Passed = passed
		evalResp.Scorecard.GateReasons = reasons
		target.Scorecard = evalResp.Scorecard
		target.ScorecardMD = evalResp.ScorecardMD

		if passed {
			target.EvalPassed = true
			state.Trace = append(state.Trace, fmt.Sprintf("eval-gate:pass:attempt=%d", attempt))
			rt.PostScoreNonFatal(ctx, "", workflowRunID, langfuse.ScoreCompoundEvalGate, 1.0, fmt.Sprintf("repo=%s revise-round=%d attempt=%d", target.Repo, state.Round, attempt))
			return nil
		}
		if attempt == 2 {
			target.EvalPassed = false
			target.SkippedReason = strings.Join(reasons, "; ")
			state.Trace = append(state.Trace, "eval-gate:failed")
			rt.PostScoreNonFatal(ctx, "", workflowRunID, langfuse.ScoreCompoundEvalGate, 0.0, fmt.Sprintf("repo=%s revise-round=%d failed: %s", target.Repo, state.Round, target.SkippedReason))
			return nil
		}

		feedback := buildEvalRetryFeedback(evalResp.ScorecardMD, reasons)
		if err := reviseCompoundTarget(ctx, rt, in, state, feedback, attempt+1); err != nil {
			return err
		}
	}
	return nil
}

func finishCompoundReplyOnly(ctx hatchet.Context, provider forge.Provider, in ReviseInput, state compoundReviseState) (compoundReviseState, error) {
	if in.DryRun {
		state.Trace = append(state.Trace, "eval-and-update-pr:reply-only-dry-run")
		return state, nil
	}
	postCompoundInlineReplies(ctx, provider, state, "**Acknowledged:** "+strings.TrimSpace(state.Target.Proposal.Reply))
	comment := fmt.Sprintf("%s%d):\n\n%s", compoundReplyPrefixReplied, state.Round, strings.TrimSpace(state.Target.Proposal.Reply))
	if _, err := provider.CreatePRComment(ctx, state.Repo, state.PRNumber, comment); err != nil {
		return state, fmt.Errorf("eval-and-update-pr: post reply comment on %s#%d: %w", state.Repo, state.PRNumber, err)
	}
	state.Trace = append(state.Trace, fmt.Sprintf("eval-and-update-pr:replied:#%d", state.PRNumber))
	return state, nil
}

func finishCompoundReviseGateFailed(ctx hatchet.Context, provider forge.Provider, state compoundReviseState) (compoundReviseState, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "%s%d): Harbor eval gate failed; branch was not pushed.\n", compoundReplyPrefixHeld, state.Round)
	for _, r := range state.Target.Scorecard.GateReasons {
		fmt.Fprintf(&b, "\n- %s", strings.TrimSpace(r))
	}
	if _, err := provider.CreatePRComment(ctx, state.Repo, state.PRNumber, b.String()); err != nil {
		return state, fmt.Errorf("eval-and-update-pr: post gate failure comment on %s#%d: %w", state.Repo, state.PRNumber, err)
	}
	state.Trace = append(state.Trace, fmt.Sprintf("eval-and-update-pr:held:#%d", state.PRNumber))
	return state, nil
}

func finishCompoundRevisePublished(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	provider forge.Provider,
	cfg linear.ProjectConfig,
	state compoundReviseState,
) (compoundReviseState, error) {
	if rt.Sandbox == nil {
		return state, errors.New("eval-and-update-pr: sandbox runner is not configured")
	}
	if err := pushCompoundBranch(ctx, rt, cfg, &state.Target); err != nil {
		return state, err
	}
	title := formatCompoundPRTitle(state.RunDate, state.Target.Proposal.Summary, true, false)
	body := renderCompoundPRBody(state.Target, state.RunDate)
	pr, err := updateExistingCompoundPR(ctx, provider, state.Repo, state.PRNumber, title, body)
	if err != nil {
		return state, err
	}
	state.Target.PRDraft = pr.Draft
	state.Target.PRUpdated = true
	state.Trace = append(state.Trace, fmt.Sprintf("eval-and-update-pr:pushed:#%d", state.PRNumber))
	return state, nil
}

func handleCompoundReviseCIAndFix(ctx hatchet.DurableContext, raw ReviseInput, parent *hatchet.Task, rt workflowrt.Runtime) (compoundReviseState, error) {
	return New(rt).handleCompoundReviseCIAndFix(ctx, raw, parent)
}

func (f Flow) handleCompoundReviseCIAndFix(ctx hatchet.DurableContext, raw ReviseInput, parent *hatchet.Task) (compoundReviseState, error) {
	state, err := readCompoundReviseParentState(ctx, parent)
	if err != nil {
		return compoundReviseState{}, err
	}
	in := raw.withDefaults()
	if state.Decision != compoundReviseActionRevise || state.ReplyOnly || !state.Target.EvalPassed || in.DryRun {
		state.Trace = append(state.Trace, "ci-and-fix:skipped")
		return state, nil
	}
	cfg, ok := f.Projects[state.Target.Project]
	if !ok {
		return state, fmt.Errorf("ci-and-fix: unknown project %q", state.Target.Project)
	}
	if f.Forge == nil {
		return state, errors.New("ci-and-fix: forge provider is not configured")
	}
	provider, err := f.Forge(cfg.GitProvider, cfg.GitRemote)
	if err != nil {
		return state, fmt.Errorf("ci-and-fix: init forge provider: %w", err)
	}

	opts := compoundCIRunOptions{
		WorkflowName: forge.CompoundReviseWorkflowName,
		RunDate:      state.RunDate,
		WorkflowID:   workflowrt.SafeWorkflowRunID(ctx, ""),
		Input:        in.asCompoundFlowInput(),
		PRNumber:     state.PRNumber,
		PRFeedback:   state.Feedback,
		CurrentDiff:  state.CurrentDiff,
	}
	if err := f.runCompoundCIAndFix(ctx, cfg, provider, opts, &state.Target, &state.Trace); err != nil {
		return state, fmt.Errorf("ci-and-fix %s#%d: %w", state.Repo, state.PRNumber, err)
	}
	if state.Target.CIPassed {
		return finalizeCompoundReviseReady(ctx, provider, cfg, state)
	}
	return finalizeCompoundReviseCIFailed(ctx, provider, state)
}

func finalizeCompoundReviseReady(
	ctx hatchet.Context,
	provider forge.Provider,
	cfg linear.ProjectConfig,
	state compoundReviseState,
) (compoundReviseState, error) {
	title := formatCompoundPRTitle(state.RunDate, state.Target.Proposal.Summary, true, false)
	body := renderCompoundPRBody(state.Target, state.RunDate)
	pr, err := updateExistingCompoundPR(ctx, provider, state.Repo, state.PRNumber, title, body)
	if err != nil {
		return state, err
	}
	pr.Draft = pr.Draft || state.Target.PRDraft
	pr, err = maybeMarkCompoundPRReady(ctx, provider, state.Repo, pr, true)
	if err != nil {
		return state, err
	}
	postCompoundInlineReplies(ctx, provider, state, "**Acknowledged:** Addressed in this revision — see summary comment.")
	replyBody := cmp.Or(strings.TrimSpace(state.Target.Proposal.Reply), strings.TrimSpace(state.Target.Proposal.Summary), "Updated branch to address review feedback.")
	ciNote := "CI is green. Ready for re-review."
	if state.Target.CISkippedReason != "" {
		ciNote = fmt.Sprintf("CI skipped (%s). Ready for re-review.", state.Target.CISkippedReason)
	}
	comment := fmt.Sprintf("%s%d):\n\n%s\n\n%s", compoundReplyPrefixAddressed, state.Round, replyBody, ciNote)
	if _, err := provider.CreatePRComment(ctx, state.Repo, state.PRNumber, comment); err != nil {
		return state, fmt.Errorf("ci-and-fix: post reply comment on %s#%d: %w", state.Repo, state.PRNumber, err)
	}
	reviewers, err := requestCompoundReviewers(ctx, provider, cfg, state.Repo, state.PRNumber)
	if err != nil {
		return state, err
	}
	state.Target.PRDraft = pr.Draft
	state.Target.RequestedReview = reviewers
	state.Target.PRUpdated = true
	state.Trace = append(state.Trace, fmt.Sprintf("ci-and-fix:updated:#%d", state.PRNumber))
	return state, nil
}

func finalizeCompoundReviseCIFailed(
	ctx hatchet.Context,
	provider forge.Provider,
	state compoundReviseState,
) (compoundReviseState, error) {
	title := formatCompoundPRTitle(state.RunDate, state.Target.Proposal.Summary, true, true)
	body := renderCompoundPRBody(state.Target, state.RunDate)
	if _, err := updateExistingCompoundPR(ctx, provider, state.Repo, state.PRNumber, title, body); err != nil {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound-revise] warning: failed updating PR #%d metadata after CI failure: %v", state.PRNumber, err))
	}
	prefix := fmt.Sprintf("%s%d): CI failed after revision", compoundReplyPrefixHeld, state.Round)
	comment := formatCompoundCIFailureComment(prefix, state.Target)
	if _, err := provider.CreatePRComment(ctx, state.Repo, state.PRNumber, comment); err != nil {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound-revise] warning: failed posting CI failure comment on %s#%d: %v", state.Repo, state.PRNumber, err))
	}
	state.Trace = append(state.Trace, fmt.Sprintf("ci-and-fix:held:#%d", state.PRNumber))
	return state, fmt.Errorf("ci-and-fix %s#%d: CI failed on %s: %s", state.Repo, state.PRNumber, shortCompoundSHA(state.Target.HeadSHA), cmp.Or(strings.TrimSpace(state.Target.CISummary), "checks failed"))
}

func readCompoundReviseParentState(ctx hatchet.Context, parent *hatchet.Task) (compoundReviseState, error) {
	var state compoundReviseState
	if err := ctx.ParentOutput(parent, &state); err != nil {
		name := "parent"
		if parent != nil && parent.GetName() != "" {
			name = parent.GetName()
		}
		return compoundReviseState{}, fmt.Errorf("read %s output: %w", name, err)
	}
	return state, nil
}
