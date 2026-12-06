package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
)

const (
	defaultDevFlowCycles = 3
	defaultDevFlowModel  = "gemini-4-neon-medium"
	humanEventKey        = "linear:human:response"
)

type linearClient interface {
	GetIssue(ctx context.Context, idOrIdentifier string) (linear.Issue, error)
	MoveAndComment(ctx context.Context, issueIDOrIdentifier, stateName string, comment linear.CommentInput) error
	CreateComment(ctx context.Context, input linear.CommentInput) (linear.Comment, error)
}

type forgeFactory func(gitProvider, gitRemote string) (forge.Provider, error)

type devFlowRuntime struct {
	sandbox sandboxRunner
	linear  linearClient
	forge   forgeFactory
}

func (rt devFlowRuntime) moveLinear(ctx hatchet.Context, issueID, stateName, persona, body string) error {
	ctx.Log(fmt.Sprintf("[linear] %s -> %s (%s)", issueID, stateName, truncateText(strings.ReplaceAll(body, "\n", " "), 160)))
	if rt.linear == nil {
		return nil
	}
	return rt.linear.MoveAndComment(ctx, issueID, stateName, linear.CommentInput{
		IssueID:      issueID,
		Body:         body,
		CreateAsUser: persona,
	})
}

func (rt devFlowRuntime) commentLinear(ctx hatchet.Context, issueID, persona, body string) error {
	ctx.Log(fmt.Sprintf("[linear comment] %s (%s)", issueID, truncateText(strings.ReplaceAll(body, "\n", " "), 160)))
	if rt.linear == nil {
		return nil
	}
	_, err := rt.linear.CreateComment(ctx, linear.CommentInput{
		IssueID:      issueID,
		Body:         body,
		CreateAsUser: persona,
	})
	return err
}

type devFlowModels struct {
	Planner      string `json:"planner,omitempty"`
	PlanReviewer string `json:"plan_reviewer,omitempty"`
	Implementer  string `json:"implementer,omitempty"`
	CodeReviewer string `json:"code_reviewer,omitempty"`
	CIFixer      string `json:"ci_fixer,omitempty"`
	Concluder    string `json:"concluder,omitempty"`
}

type devFlowInput struct {
	IssueID               string        `json:"issue_id,omitempty"`
	Title                 string        `json:"title,omitempty"`
	GitProvider           string        `json:"git_provider,omitempty"`
	GitRemote             string        `json:"git_remote,omitempty"`
	VMGitRemote           string        `json:"vm_git_remote,omitempty"`
	Repo                  string        `json:"repo,omitempty"`
	BaseBranch            string        `json:"base_branch,omitempty"`
	BotUsername           string        `json:"bot_username,omitempty"`
	GitAuthorName         string        `json:"git_author_name,omitempty"`
	GitAuthorEmail        string        `json:"git_author_email,omitempty"`
	MaxPlanCycles         int           `json:"max_plan_cycles,omitempty"`
	MaxImplCycles         int           `json:"max_impl_cycles,omitempty"`
	MaxCICycles           int           `json:"max_ci_cycles,omitempty"`
	WaitForHuman          bool          `json:"wait_for_human,omitempty"`
	SimulatePlanRevisions int           `json:"simulate_plan_revisions,omitempty"`
	SimulateImplRevisions int           `json:"simulate_impl_revisions,omitempty"`
	SimulateCIFailures    int           `json:"simulate_ci_failures,omitempty"`
	Models                devFlowModels `json:"models,omitzero"`
}

type devFlowState struct {
	IssueID          string   `json:"issue_id"`
	IssueDescription string   `json:"issue_description,omitempty"`
	IssueURL         string   `json:"issue_url,omitempty"`
	Title            string   `json:"title"`
	GitProvider      string   `json:"git_provider,omitempty"`
	GitRemote        string   `json:"git_remote,omitempty"`
	VMGitRemote      string   `json:"vm_git_remote,omitempty"`
	Repo             string   `json:"repo"`
	BaseBranch       string   `json:"base_branch,omitempty"`
	Branch           string   `json:"branch"`
	WorkspaceJobID   string   `json:"workspace_job_id,omitempty"`
	Plan             string   `json:"plan,omitempty"`
	PlanCycles       int      `json:"plan_cycles,omitempty"`
	PRNumber         int      `json:"pr_number,omitempty"`
	PRURL            string   `json:"pr_url,omitempty"`
	HeadSHA          string   `json:"head_sha,omitempty"`
	Diff             string   `json:"diff,omitempty"`
	ImplCycles       int      `json:"impl_cycles,omitempty"`
	CIPassed         bool     `json:"ci_passed,omitempty"`
	CICycles         int      `json:"ci_cycles,omitempty"`
	PRApproved       bool     `json:"pr_approved,omitempty"`
	FinalState       string   `json:"final_state,omitempty"`
	CompoundLog      string   `json:"compound_log,omitempty"`
	Report           string   `json:"report,omitempty"`
	Trace            []string `json:"trace,omitempty"`
}

type humanGateResponse struct {
	IssueID  string `json:"issue_id"`
	Gate     string `json:"gate"`
	Action   string `json:"action"`
	Feedback string `json:"feedback,omitempty"`
}

func (in devFlowInput) withDefaults() devFlowInput {
	if strings.TrimSpace(in.IssueID) == "" {
		in.IssueID = "HATCH-1"
	}
	if strings.TrimSpace(in.Title) == "" {
		in.Title = "Hello world feature"
	}
	if strings.TrimSpace(in.Repo) == "" {
		in.Repo = "hatchery/demo"
	}
	if strings.TrimSpace(in.BaseBranch) == "" {
		in.BaseBranch = "main"
	}
	if in.MaxPlanCycles <= 0 {
		in.MaxPlanCycles = defaultDevFlowCycles
	}
	if in.MaxImplCycles <= 0 {
		in.MaxImplCycles = defaultDevFlowCycles
	}
	if in.MaxCICycles <= 0 {
		in.MaxCICycles = defaultDevFlowCycles
	}
	in.Models = in.Models.withDefaults()
	return in
}

func (in devFlowInput) cloneURL() string {
	if strings.TrimSpace(in.VMGitRemote) != "" {
		return strings.TrimSpace(in.VMGitRemote)
	}
	return strings.TrimSpace(in.GitRemote)
}

func (m devFlowModels) withDefaults() devFlowModels {
	m.Planner = defaultModel(m.Planner)
	m.PlanReviewer = defaultModel(m.PlanReviewer)
	m.Implementer = defaultModel(m.Implementer)
	m.CodeReviewer = defaultModel(m.CodeReviewer)
	m.CIFixer = defaultModel(m.CIFixer)
	m.Concluder = defaultModel(m.Concluder)
	return m
}

func defaultModel(value string) string {
	if strings.TrimSpace(value) == "" {
		return defaultDevFlowModel
	}
	return value
}

func registerDevFlow(client *hatchet.Client, rt devFlowRuntime) hatchet.WorkflowBase {
	wf := client.NewWorkflow("dev-flow")

	intake := wf.NewTask("intake", func(ctx hatchet.Context, raw devFlowInput) (devFlowState, error) {
		return handleIntake(ctx, raw, rt)
	}, hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	planAndReview := wf.NewDurableTask("plan-and-review", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handlePlanAndReview(ctx, raw, intake, rt)
	}, hatchet.WithParents(intake), hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	openPR := wf.NewTask("open-pr", func(ctx hatchet.Context, raw devFlowInput) (devFlowState, error) {
		return handleOpenPR(ctx, raw, planAndReview, rt)
	}, hatchet.WithParents(planAndReview), hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	implementAndReview := wf.NewDurableTask("implement-and-review", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handleImplementAndReview(ctx, raw, openPR, rt)
	}, hatchet.WithParents(openPR), hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	ciAndFix := wf.NewDurableTask("ci-and-fix", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handleCIAndFix(ctx, raw, implementAndReview)
	}, hatchet.WithParents(implementAndReview), hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	prReview := wf.NewDurableTask("pr-review", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handlePRReview(ctx, raw, ciAndFix)
	}, hatchet.WithParents(ciAndFix), hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	wf.NewTask("conclude", func(ctx hatchet.Context, raw devFlowInput) (devFlowState, error) {
		return handleConclude(ctx, raw, prReview)
	}, hatchet.WithParents(prReview), hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	return wf
}

func readParentState(ctx hatchet.Context, parent *hatchet.Task) (devFlowState, error) {
	var state devFlowState
	if err := ctx.ParentOutput(parent, &state); err != nil {
		return devFlowState{}, fmt.Errorf("read %s output: %w", parent.GetName(), err)
	}
	return state, nil
}

func handleIntake(ctx hatchet.Context, raw devFlowInput, rt devFlowRuntime) (devFlowState, error) {
	if rt.sandbox == nil {
		return devFlowState{}, errors.New("intake: sandbox runner is not configured")
	}
	in := raw.withDefaults()
	cloneURL := in.cloneURL()
	if cloneURL == "" {
		return devFlowState{}, errors.New("intake: git_remote or vm_git_remote is required")
	}

	branch := "hatchery/" + strings.ToLower(in.IssueID)
	state := devFlowState{
		IssueID:     in.IssueID,
		Title:       in.Title,
		GitProvider: in.GitProvider,
		GitRemote:   in.GitRemote,
		VMGitRemote: in.VMGitRemote,
		Repo:        in.Repo,
		BaseBranch:  in.BaseBranch,
		Branch:      branch,
	}

	if rt.linear != nil {
		issue, err := rt.linear.GetIssue(ctx, in.IssueID)
		if err != nil {
			return devFlowState{}, fmt.Errorf("intake: fetch linear issue %s: %w", in.IssueID, err)
		}
		if strings.TrimSpace(issue.Title) != "" {
			state.Title = issue.Title
		}
		state.IssueDescription = issue.Description
		state.IssueURL = issue.URL
	}

	cmd := buildCloneCommand(cloneURL, state.BaseBranch, state.Branch, in.GitAuthorName, in.GitAuthorEmail)
	res, err := rt.sandbox.RunStep(ctx, "intake", 1, microvm.Request{
		Command:     cmd,
		Credentials: []string{microvm.CredentialForgejo},
	})
	if err != nil {
		return devFlowState{}, fmt.Errorf("intake: clone repo %s: %w", state.Repo, err)
	}
	state.WorkspaceJobID = res.ID
	if sha := parseHeadSHA(res.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "intake:clone")

	comment := fmt.Sprintf("Picked up **%s** on branch `%s` from `%s`.", state.Title, state.Branch, state.Repo)
	if err := rt.moveLinear(ctx, state.IssueID, "Planning", "Hatchery Intake", comment); err != nil {
		return state, fmt.Errorf("intake: move linear issue to Planning: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Planning")
	return state, nil
}

func handlePlanAndReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if rt.sandbox == nil {
		return devFlowState{}, errors.New("plan-and-review: sandbox runner is not configured")
	}
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}

	var feedback string
	for {
		lastVerdict, err := runPlanReviewLoop(ctx, rt, in, &state, feedback)
		if err != nil {
			return state, err
		}

		reviewComment := formatPlanReviewComment(state, lastVerdict)
		if err := rt.moveLinear(ctx, state.IssueID, "Plan Review", "Hatchery Planner", reviewComment); err != nil {
			return state, fmt.Errorf("plan-and-review: move issue to Plan Review: %w", err)
		}
		state.Trace = append(state.Trace, "linear:Plan Review")

		gate, err := waitHumanGate(ctx, in, state.IssueID, "plan", &state.Trace)
		if err != nil {
			return state, err
		}
		if gate.Action == "abort" {
			return state, fmt.Errorf("dev-flow aborted at plan gate: %s", gate.Feedback)
		}
		if gate.Action == "revise" {
			feedback = gate.Feedback
			if err := rt.moveLinear(ctx, state.IssueID, "Planning", "Hatchery Planner", "Revising plan based on human feedback."); err != nil {
				return state, fmt.Errorf("plan-and-review: move issue back to Planning: %w", err)
			}
			state.Trace = append(state.Trace, "linear:Planning")
			continue
		}
		return state, nil
	}
}

func runPlanReviewLoop(ctx hatchet.DurableContext, rt devFlowRuntime, in devFlowInput, state *devFlowState, feedback string) (reviewVerdict, error) {
	var lastVerdict reviewVerdict
	for cycle := 1; cycle <= in.MaxPlanCycles; cycle++ {
		state.PlanCycles++
		planRes, planOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
			Stage:        "plan",
			Cycle:        state.PlanCycles,
			Model:        in.Models.Planner,
			Mode:         agyModePlan,
			Prompt:       buildPlannerPrompt(*state, feedback),
			ResumeFrom:   state.WorkspaceJobID,
			RestoreState: "Planning",
		})
		if err != nil {
			return lastVerdict, err
		}
		state.WorkspaceJobID = planRes.ID
		state.Plan = strings.TrimSpace(planOut.Response)
		state.Trace = append(state.Trace, fmt.Sprintf("plan:%d", state.PlanCycles))

		reviewRes, reviewOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
			Stage:        "plan-review",
			Cycle:        state.PlanCycles,
			Model:        in.Models.PlanReviewer,
			Mode:         agyModePlan,
			Prompt:       buildPlanReviewerPrompt(*state),
			JSONSchema:   reviewVerdictSchema,
			ResumeFrom:   state.WorkspaceJobID,
			RestoreState: "Planning",
		})
		if err != nil {
			return lastVerdict, err
		}
		state.WorkspaceJobID = reviewRes.ID

		verdict, err := parseReviewVerdict(reviewOut.Response)
		if err != nil {
			return lastVerdict, fmt.Errorf("plan-review cycle %d: %w", state.PlanCycles, err)
		}
		lastVerdict = verdict
		state.Trace = append(state.Trace, fmt.Sprintf("plan-review:%d:%s", state.PlanCycles, verdict.Verdict))
		if verdict.Verdict == "approve" {
			return lastVerdict, nil
		}
		feedback = verdict.Feedback
	}
	return lastVerdict, nil
}

func handleOpenPR(ctx hatchet.Context, _ devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if rt.sandbox == nil {
		return devFlowState{}, errors.New("open-pr: sandbox runner is not configured")
	}
	if rt.forge == nil {
		return devFlowState{}, errors.New("open-pr: forge provider is not configured")
	}
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}

	pushCmd := buildOpenPRPushCommand(state.BaseBranch, state.Branch, state.IssueID, state.Title)
	pushRes, err := rt.sandbox.RunStep(ctx, "open-pr", 1, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.WorkspaceJobID,
		Credentials: []string{microvm.CredentialForgejo},
	})
	if err != nil {
		return state, fmt.Errorf("open-pr: push branch %s: %w", state.Branch, err)
	}
	state.WorkspaceJobID = pushRes.ID
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}

	provider, err := rt.forge(state.GitProvider, state.GitRemote)
	if err != nil {
		return state, fmt.Errorf("open-pr: init forge provider: %w", err)
	}
	pr, err := provider.CreateDraftPR(ctx, forge.CreatePRInput{
		Repo:  state.Repo,
		Head:  state.Branch,
		Base:  state.BaseBranch,
		Title: fmt.Sprintf("%s: %s", state.IssueID, state.Title),
		Body:  buildDraftPRBody(state),
		Draft: true,
	})
	if err != nil {
		return state, fmt.Errorf("open-pr: create draft PR: %w", err)
	}
	state.PRNumber = pr.Number
	state.PRURL = pr.HTMLURL

	comment := fmt.Sprintf("Opened draft PR #%d on `%s`: %s", pr.Number, state.Branch, pr.HTMLURL)
	if err := rt.moveLinear(ctx, state.IssueID, "In Progress", "Hatchery", comment); err != nil {
		return state, fmt.Errorf("open-pr: move issue to In Progress: %w", err)
	}
	state.Trace = append(state.Trace, "open-pr:"+state.PRURL, "linear:In Progress")
	return state, nil
}

func handleImplementAndReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if rt.sandbox == nil {
		return devFlowState{}, errors.New("implement-and-review: sandbox runner is not configured")
	}
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}

	if err := runImplementReviewLoop(ctx, rt, in, &state); err != nil {
		return state, err
	}

	pushCmd := buildPushPRCommand(state.Branch, state.IssueID, state.Title)
	pushRes, err := rt.sandbox.RunStep(ctx, "push-pr", 1, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.WorkspaceJobID,
		Credentials: []string{microvm.CredentialForgejo},
	})
	if err != nil {
		return state, fmt.Errorf("implement-and-review: push commits to %s: %w", state.Branch, err)
	}
	state.WorkspaceJobID = pushRes.ID
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "implement:push")

	comment := fmt.Sprintf("Pushed implementation commits to `%s` after %d cycle(s) (HEAD `%s`).\nPR: %s",
		state.Branch, state.ImplCycles, state.HeadSHA, state.PRURL)
	if err := rt.commentLinear(ctx, state.IssueID, "Hatchery Implementer", comment); err != nil {
		return state, fmt.Errorf("implement-and-review: post Linear summary: %w", err)
	}
	return state, nil
}

func runImplementReviewLoop(ctx hatchet.DurableContext, rt devFlowRuntime, in devFlowInput, state *devFlowState) error {
	var feedback string
	for cycle := 1; cycle <= in.MaxImplCycles; cycle++ {
		state.ImplCycles++
		implRes, implOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
			Stage:        "implement",
			Cycle:        state.ImplCycles,
			Model:        in.Models.Implementer,
			Mode:         agyModeAuto,
			Prompt:       buildImplementerPrompt(*state, feedback),
			ResumeFrom:   state.WorkspaceJobID,
			RestoreState: "In Progress",
		})
		if err != nil {
			return err
		}
		state.WorkspaceJobID = implRes.ID
		state.Diff = strings.TrimSpace(implOut.Response)
		state.Trace = append(state.Trace, fmt.Sprintf("implement:%d", state.ImplCycles))

		reviewRes, reviewOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
			Stage:        "code-review",
			Cycle:        state.ImplCycles,
			Model:        in.Models.CodeReviewer,
			Mode:         agyModePlan,
			Prompt:       buildCodeReviewerPrompt(*state),
			JSONSchema:   reviewVerdictSchema,
			ResumeFrom:   state.WorkspaceJobID,
			RestoreState: "In Progress",
		})
		if err != nil {
			return err
		}
		state.WorkspaceJobID = reviewRes.ID

		verdict, err := parseReviewVerdict(reviewOut.Response)
		if err != nil {
			return fmt.Errorf("code-review cycle %d: %w", state.ImplCycles, err)
		}
		state.Trace = append(state.Trace, fmt.Sprintf("code-review:%d:%s", state.ImplCycles, verdict.Verdict))
		if verdict.Verdict == "approve" {
			return nil
		}
		feedback = verdict.Feedback
	}
	return nil
}

func formatPlanReviewComment(state devFlowState, lastVerdict reviewVerdict) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Implementation Plan (cycle %d)\n\n%s\n", state.PlanCycles, state.Plan)
	if lastVerdict.Summary != "" {
		fmt.Fprintf(&b, "\n### Plan Reviewer (%s)\n\n%s\n", lastVerdict.Verdict, lastVerdict.Summary)
	}
	b.WriteString("\n---\nLeave any feedback comments and move this issue back to **Planning** to revise, move to **In Progress** to approve and open the draft PR, or move to **Canceled** to abort. (Slash commands `/approve`, `/revise <feedback>`, `/abort` also work.)")
	return b.String()
}

func buildDraftPRBody(state devFlowState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Automated draft PR for **%s**", state.IssueID)
	if state.IssueURL != "" {
		fmt.Fprintf(&b, " ([Linear](%s))", state.IssueURL)
	}
	b.WriteString(".\n")
	if state.Plan != "" {
		fmt.Fprintf(&b, "\n## Approved Plan\n\n%s\n", state.Plan)
	}
	return b.String()
}

func forgeBaseURLFromRemote(gitRemote string) (string, error) {
	trimmed := strings.TrimSpace(gitRemote)
	if trimmed == "" {
		return "", errors.New("forge: git_remote is required to determine forge base URL")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("forge: invalid git_remote %q", gitRemote)
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

func handleCIAndFix(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task) (devFlowState, error) {
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}

	logLinearState(ctx, state.IssueID, "CI & Fixing", "Observing Forgejo CI on "+state.Branch)
	state.Trace = append(state.Trace, "linear:CI & Fixing")
	for {
		if runCIWindow(ctx, in, &state) {
			state.CIPassed = true
			return state, nil
		}
		logLinearState(ctx, state.IssueID, "Needs Human", fmt.Sprintf("CI failed %d consecutive cycles; awaiting human guidance", in.MaxCICycles))
		state.Trace = append(state.Trace, "linear:Needs Human")
		gate, err := waitHumanGate(ctx, in, state.IssueID, "ci-escalation", &state.Trace)
		if err != nil {
			return state, err
		}
		if gate.Action == "abort" {
			return state, fmt.Errorf("dev-flow aborted at CI escalation: %s", gate.Feedback)
		}
		logLinearState(ctx, state.IssueID, "CI & Fixing", "Resuming CI loop after human guidance")
		state.Trace = append(state.Trace, "linear:CI & Fixing")
	}
}

func runCIWindow(ctx hatchet.Context, in devFlowInput, state *devFlowState) bool {
	for cycle := 1; cycle <= in.MaxCICycles; cycle++ {
		state.CICycles++
		ctx.Log(fmt.Sprintf("[hello-world observe-ci] repo=%s branch=%s cycle=%d", state.Repo, state.Branch, cycle))
		if state.CICycles > in.SimulateCIFailures {
			state.Trace = append(state.Trace, fmt.Sprintf("observe-ci:%d:passed=true", state.CICycles))
			return true
		}
		state.Trace = append(state.Trace, fmt.Sprintf("observe-ci:%d:passed=false", state.CICycles))
		ctx.Log(fmt.Sprintf("[hello-world fix-ci] issue=%s cycle=%d model=%s", state.IssueID, cycle, in.Models.CIFixer))
		state.Trace = append(state.Trace, fmt.Sprintf("fix-ci:%d", state.CICycles))
	}
	return false
}

func handlePRReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task) (devFlowState, error) {
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}

	logLinearState(ctx, state.IssueID, "PR Review", "CI green; PR ready for human review: "+state.PRURL)
	state.Trace = append(state.Trace, "linear:PR Review")
	gate, err := waitHumanGate(ctx, in, state.IssueID, "pr", &state.Trace)
	if err != nil {
		return state, err
	}
	state.PRApproved = gate.Action != "revise"
	return state, nil
}

func handleConclude(ctx hatchet.Context, raw devFlowInput, parent *hatchet.Task) (devFlowState, error) {
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}

	logLinearState(ctx, state.IssueID, "Concluding", "Compounding learnings directly to main")
	ctx.Log(fmt.Sprintf("[hello-world conclude] issue=%s model=%s updating AGENTS.md / skills / hooks directly on main", state.IssueID, in.Models.Concluder))
	state.CompoundLog = "Updated AGENTS.md / skills / hooks directly on main (hello-world)"
	state.Report = fmt.Sprintf("Completed %s (%s): plan approved, PR green, learnings compounded.", state.IssueID, state.PRURL)
	state.FinalState = "Done"
	logLinearState(ctx, state.IssueID, "Done", state.Report)
	state.Trace = append(state.Trace, "linear:Concluding", "conclude", "linear:Done")
	return state, nil
}

func logLinearState(ctx hatchet.Context, issueID, state, comment string) {
	ctx.Log(fmt.Sprintf("[hello-world linear] %s -> %s (%s)", issueID, state, comment))
}

type gateWaiter interface {
	WaitForGate(eventKey, expr string, out *humanGateResponse) error
}

func waitHumanGate(ctx hatchet.DurableContext, in devFlowInput, issueID, gate string, trace *[]string) (humanGateResponse, error) {
	if !in.WaitForHuman {
		ctx.Log(fmt.Sprintf("[gate:%s] wait_for_human=false; auto-approving", gate))
		*trace = append(*trace, fmt.Sprintf("gate:%s:auto-approve", gate))
		return humanGateResponse{IssueID: issueID, Gate: gate, Action: "approve"}, nil
	}
	expr := fmt.Sprintf("input.issue_id == '%s' && input.gate == '%s'", issueID, gate)
	ctx.Log(fmt.Sprintf("[gate:%s] waiting for Hatchet event %s (%s)", gate, humanEventKey, expr))
	var resp humanGateResponse
	if waiter, ok := ctx.(gateWaiter); ok {
		if err := waiter.WaitForGate(humanEventKey, expr, &resp); err != nil {
			return humanGateResponse{}, fmt.Errorf("wait for %s gate: %w", gate, err)
		}
	} else {
		waitRes, err := ctx.WaitForEvent(humanEventKey, expr)
		if err != nil {
			return humanGateResponse{}, fmt.Errorf("wait for %s gate: %w", gate, err)
		}
		if err := waitRes.Unmarshal(&resp); err != nil {
			return humanGateResponse{}, fmt.Errorf("decode %s gate response: %w", gate, err)
		}
	}
	if resp.Action == "" {
		resp.Action = "approve"
	}
	*trace = append(*trace, fmt.Sprintf("gate:%s:%s", gate, resp.Action))
	return resp, nil
}
