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
	"hatchery/internal/prompts"
)

const (
	defaultDevFlowCycles = 3
	defaultDevFlowModel  = "gemini-4-neon-medium"
	humanEventKey        = "linear:human:response"
)

type linearClient interface {
	GetIssue(ctx context.Context, idOrIdentifier string) (linear.Issue, error)
	MoveAndComment(ctx context.Context, issueIDOrIdentifier, stateName string, comment linear.CommentInput) error
}

type forgeFactory func(gitProvider, gitRemote string) (forge.Provider, error)

type devFlowRuntime struct {
	sandbox      sandboxRunner
	macosSandbox sandboxRunner
	linear       linearClient
	forge        forgeFactory
	prompts      prompts.Store
}

func (rt devFlowRuntime) withCodeRunner(state devFlowState) (devFlowRuntime, error) {
	if !state.usesMacOSCodeRunner() {
		if rt.sandbox == nil {
			return devFlowRuntime{}, errors.New("sandbox runner is not configured")
		}
		return rt, nil
	}
	if rt.macosSandbox == nil {
		return devFlowRuntime{}, errors.New("macos sandbox runner is not configured for code_runner=macos")
	}
	codeRT := rt
	if mac, ok := rt.macosSandbox.(hatchetMacSandboxRunner); ok {
		codeRT.sandbox = mac.withProjectContext(state.Repo, state.DeveloperDir)
	} else {
		codeRT.sandbox = rt.macosSandbox
	}
	return codeRT, nil
}

func (rt devFlowRuntime) moveLinear(ctx hatchet.Context, issueID, stateName, persona, body string) error {
	if strings.TrimSpace(body) != "" {
		ctx.Log(fmt.Sprintf("[linear] %s -> %s (%s)", issueID, stateName, truncateText(strings.ReplaceAll(body, "\n", " "), 160)))
	} else {
		ctx.Log(fmt.Sprintf("[linear] %s -> %s", issueID, stateName))
	}
	if rt.linear == nil {
		return nil
	}
	return rt.linear.MoveAndComment(ctx, issueID, stateName, linear.CommentInput{
		IssueID:      issueID,
		Body:         body,
		CreateAsUser: persona,
	})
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
	CodeRunner            string        `json:"code_runner,omitempty"`
	CIMode                string        `json:"ci_mode,omitempty"`
	SetupCommand          string        `json:"setup_command,omitempty"`
	VerifyCommand         string        `json:"verify_command,omitempty"`
	DeveloperDir          string        `json:"developer_dir,omitempty"`
}

type devFlowState struct {
	IssueID            string   `json:"issue_id"`
	IssueDescription   string   `json:"issue_description,omitempty"`
	IssueURL           string   `json:"issue_url,omitempty"`
	Title              string   `json:"title"`
	GitProvider        string   `json:"git_provider,omitempty"`
	GitRemote          string   `json:"git_remote,omitempty"`
	VMGitRemote        string   `json:"vm_git_remote,omitempty"`
	Repo               string   `json:"repo"`
	BaseBranch         string   `json:"base_branch,omitempty"`
	BotUsername        string   `json:"bot_username,omitempty"`
	Branch             string   `json:"branch"`
	CodeRunner         string   `json:"code_runner,omitempty"`
	CIMode             string   `json:"ci_mode,omitempty"`
	SetupCommand       string   `json:"setup_command,omitempty"`
	VerifyCommand      string   `json:"verify_command,omitempty"`
	DeveloperDir       string   `json:"developer_dir,omitempty"`
	WorkspaceJobID     string   `json:"workspace_job_id,omitempty"`
	CodeWorkspaceJobID string   `json:"code_workspace_job_id,omitempty"`
	Plan               string   `json:"plan,omitempty"`
	PlanBranch         string   `json:"plan_branch,omitempty"`
	PlanFile           string   `json:"plan_file,omitempty"`
	PlanPRNumber       int      `json:"plan_pr_number,omitempty"`
	PlanPRURL          string   `json:"plan_pr_url,omitempty"`
	PlanCycles         int      `json:"plan_cycles,omitempty"`
	PlanFeedbackCycles int      `json:"plan_feedback_cycles,omitempty"`
	PRNumber           int      `json:"pr_number,omitempty"`
	PRURL              string   `json:"pr_url,omitempty"`
	HeadSHA            string   `json:"head_sha,omitempty"`
	Diff               string   `json:"diff,omitempty"`
	ImplCycles         int      `json:"impl_cycles,omitempty"`
	CIPassed           bool     `json:"ci_passed,omitempty"`
	CICycles           int      `json:"ci_cycles,omitempty"`
	PRApproved         bool     `json:"pr_approved,omitempty"`
	PRFeedbackCycles   int      `json:"pr_feedback_cycles,omitempty"`
	FinalState         string   `json:"final_state,omitempty"`
	CompoundLog        string   `json:"compound_log,omitempty"`
	Report             string   `json:"report,omitempty"`
	Trace              []string `json:"trace,omitempty"`
}

func (s devFlowState) gitCredential() string {
	if strings.EqualFold(strings.TrimSpace(s.GitProvider), "github") {
		return microvm.CredentialGitHub
	}
	return microvm.CredentialForgejo
}

func (s devFlowState) usesMacOSCodeRunner() bool {
	return strings.EqualFold(strings.TrimSpace(s.CodeRunner), "macos")
}

func (s devFlowState) usesLocalCI() bool {
	return strings.EqualFold(strings.TrimSpace(s.CIMode), "local")
}

func (s devFlowState) codeWorkspaceID() string {
	if s.usesMacOSCodeRunner() {
		return s.CodeWorkspaceJobID
	}
	return s.WorkspaceJobID
}

func (s *devFlowState) setCodeWorkspaceID(id string) {
	if s.usesMacOSCodeRunner() {
		s.CodeWorkspaceJobID = id
		return
	}
	s.WorkspaceJobID = id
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
		return handleCIAndFix(ctx, raw, implementAndReview, rt)
	}, hatchet.WithParents(implementAndReview), hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	prReview := wf.NewDurableTask("pr-review", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handlePRReview(ctx, raw, ciAndFix, rt)
	}, hatchet.WithParents(ciAndFix), hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	wf.NewDurableTask("conclude", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handleConclude(ctx, raw, prReview, rt)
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
		IssueID:       in.IssueID,
		Title:         in.Title,
		GitProvider:   in.GitProvider,
		GitRemote:     in.GitRemote,
		VMGitRemote:   in.VMGitRemote,
		Repo:          in.Repo,
		BaseBranch:    in.BaseBranch,
		BotUsername:   in.BotUsername,
		Branch:        branch,
		CodeRunner:    strings.ToLower(strings.TrimSpace(in.CodeRunner)),
		CIMode:        strings.ToLower(strings.TrimSpace(in.CIMode)),
		SetupCommand:  strings.TrimSpace(in.SetupCommand),
		VerifyCommand: strings.TrimSpace(in.VerifyCommand),
		DeveloperDir:  strings.TrimSpace(in.DeveloperDir),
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
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return devFlowState{}, fmt.Errorf("intake: clone repo %s: %w", state.Repo, err)
	}
	state.WorkspaceJobID = res.ID
	if sha := parseHeadSHA(res.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "intake:clone")

	if err := rt.moveLinear(ctx, state.IssueID, "Planning", "", ""); err != nil {
		return state, fmt.Errorf("intake: move linear issue to Planning: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Planning")
	return state, nil
}

func handlePlanAndReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if rt.sandbox == nil {
		return devFlowState{}, errors.New("plan-and-review: sandbox runner is not configured")
	}
	if rt.forge == nil {
		return devFlowState{}, errors.New("plan-and-review: forge provider is not configured")
	}
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}

	provider, err := rt.forge(state.GitProvider, state.GitRemote)
	if err != nil {
		return state, fmt.Errorf("plan-and-review: init forge provider: %w", err)
	}
	if strings.TrimSpace(state.PlanBranch) == "" {
		state.PlanBranch = planBranchName(state.IssueID)
	}
	if strings.TrimSpace(state.PlanFile) == "" {
		state.PlanFile = planFilePath(state.IssueID)
	}

	lastVerdict, err := runPlanReviewLoop(ctx, rt, in, &state, "")
	if err != nil {
		return state, err
	}

	if _, _, err := pushPlanFile(ctx, rt, &state, 0); err != nil {
		return state, fmt.Errorf("plan-and-review: push plan branch %s: %w", state.PlanBranch, err)
	}

	pr, err := provider.CreateDraftPR(ctx, forge.CreatePRInput{
		Repo:  state.Repo,
		Head:  state.PlanBranch,
		Base:  state.BaseBranch,
		Title: fmt.Sprintf("[Plan] %s: %s", state.IssueID, state.Title),
		Body:  buildPlanPRBody(state, lastVerdict),
		Draft: false,
	})
	if err != nil {
		return state, fmt.Errorf("plan-and-review: create plan PR: %w", err)
	}
	state.PlanPRNumber = pr.Number
	state.PlanPRURL = pr.HTMLURL
	state.Trace = append(state.Trace, "plan-pr:"+state.PlanPRURL)

	reviewComment := formatPlanReviewComment(state, lastVerdict)
	if err := rt.moveLinear(ctx, state.IssueID, "Plan Review", "Hatchery Planner", reviewComment); err != nil {
		return state, fmt.Errorf("plan-and-review: move issue to Plan Review: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Plan Review")

	if !in.WaitForHuman {
		ctx.Log("[gate:plan] wait_for_human=false; auto-approving")
		state.Trace = append(state.Trace, "gate:plan:auto-approve")
		return state, nil
	}

	return observePlanPRSurface(ctx, rt, in, provider, state, resolveBotUsername(in, state))
}

func runPlanReviewLoop(ctx hatchet.DurableContext, rt devFlowRuntime, in devFlowInput, state *devFlowState, feedback string) (reviewVerdict, error) {
	var lastVerdict reviewVerdict
	for cycle := 1; cycle <= in.MaxPlanCycles; cycle++ {
		state.PlanCycles++
		planPrompt, err := rt.renderPrompt(prompts.Planner, state.plannerPromptData(feedback))
		if err != nil {
			return lastVerdict, err
		}
		planRes, planOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
			Stage:        "plan",
			Cycle:        state.PlanCycles,
			Model:        in.Models.Planner,
			Mode:         agyModePlan,
			Prompt:       planPrompt,
			ResumeFrom:   state.WorkspaceJobID,
			RestoreState: "Planning",
		})
		if err != nil {
			return lastVerdict, err
		}
		state.WorkspaceJobID = planRes.ID
		state.Plan = strings.TrimSpace(planOut.Response)
		state.Trace = append(state.Trace, fmt.Sprintf("plan:%d", state.PlanCycles))

		reviewPrompt, err := rt.renderPrompt(prompts.PlanReviewer, state.planReviewerPromptData())
		if err != nil {
			return lastVerdict, err
		}
		reviewRes, reviewOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
			Stage:        "plan-review",
			Cycle:        state.PlanCycles,
			Model:        in.Models.PlanReviewer,
			Mode:         agyModePlan,
			Prompt:       reviewPrompt,
			JSONSchema:   reviewVerdictSchema,
			ResumeFrom:   state.WorkspaceJobID,
			RestoreState: "Planning",
		})
		if err != nil {
			return lastVerdict, err
		}
		state.WorkspaceJobID = reviewRes.ID

		verdict, err := parseAgyReviewVerdict(reviewOut)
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
		Credentials: []string{state.gitCredential()},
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

	if err := rt.moveLinear(ctx, state.IssueID, "In Progress", "", ""); err != nil {
		return state, fmt.Errorf("open-pr: move issue to In Progress: %w", err)
	}
	state.Trace = append(state.Trace, "open-pr:"+state.PRURL, "linear:In Progress")
	return state, nil
}

func handleImplementAndReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("implement-and-review: %w", err)
	}
	if err := ensureCodeWorkspace(ctx, codeRT, in, &state); err != nil {
		return state, err
	}

	if err := runImplementReviewLoop(ctx, codeRT, in, &state); err != nil {
		return state, err
	}

	pushCmd := buildPushPRCommand(state.Branch, state.IssueID, state.Title)
	pushRes, err := codeRT.sandbox.RunStep(ctx, "push-pr", 1, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.codeWorkspaceID(),
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("implement-and-review: push commits to %s: %w", state.Branch, err)
	}
	state.setCodeWorkspaceID(pushRes.ID)
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "implement:push")
	return state, nil
}

func ensureCodeWorkspace(ctx hatchet.Context, codeRT devFlowRuntime, in devFlowInput, state *devFlowState) error {
	if !state.usesMacOSCodeRunner() || state.CodeWorkspaceJobID != "" {
		return nil
	}
	remote := strings.TrimSpace(state.GitRemote)
	if remote == "" {
		return errors.New("implement-and-review: git_remote is required for macos code_runner")
	}
	checkoutCmd := buildCodeCheckoutCommand(remote, state.Branch, in.GitAuthorName, in.GitAuthorEmail, state.SetupCommand)
	res, err := codeRT.sandbox.RunStep(ctx, "macos-checkout", 1, microvm.Request{
		Command:     checkoutCmd,
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return fmt.Errorf("implement-and-review: macos checkout %s: %w", state.Branch, err)
	}
	state.CodeWorkspaceJobID = res.ID
	if sha := parseHeadSHA(res.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "macos:checkout")
	return nil
}

func runImplementReviewLoop(ctx hatchet.DurableContext, rt devFlowRuntime, in devFlowInput, state *devFlowState) error {
	var feedback string
	for cycle := 1; cycle <= in.MaxImplCycles; cycle++ {
		state.ImplCycles++
		implPrompt, err := rt.renderPrompt(prompts.Implementer, state.implementerPromptData(feedback))
		if err != nil {
			return err
		}
		implRes, implOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
			Stage:        "implement",
			Cycle:        state.ImplCycles,
			Model:        in.Models.Implementer,
			Mode:         agyModeAuto,
			Prompt:       implPrompt,
			ResumeFrom:   state.codeWorkspaceID(),
			RestoreState: "In Progress",
		})
		if err != nil {
			return err
		}
		state.setCodeWorkspaceID(implRes.ID)
		state.Diff = strings.TrimSpace(implOut.Response)
		state.Trace = append(state.Trace, fmt.Sprintf("implement:%d", state.ImplCycles))

		reviewPrompt, err := rt.renderPrompt(prompts.CodeReviewer, state.codeReviewerPromptData())
		if err != nil {
			return err
		}
		reviewRes, reviewOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
			Stage:        "code-review",
			Cycle:        state.ImplCycles,
			Model:        in.Models.CodeReviewer,
			Mode:         agyModePlan,
			Prompt:       reviewPrompt,
			JSONSchema:   reviewVerdictSchema,
			ResumeFrom:   state.codeWorkspaceID(),
			RestoreState: "In Progress",
		})
		if err != nil {
			return err
		}
		state.setCodeWorkspaceID(reviewRes.ID)

		verdict, err := parseAgyReviewVerdict(reviewOut)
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
	fmt.Fprintf(&b, "Plan PR #%d ready for review: %s\n", state.PlanPRNumber, state.PlanPRURL)
	if state.PlanFile != "" {
		fmt.Fprintf(&b, "\nPlan file: `%s` (cycle %d).\n", state.PlanFile, state.PlanCycles)
	}
	if lastVerdict.Summary != "" {
		fmt.Fprintf(&b, "\n**Plan Reviewer (%s):** %s\n", lastVerdict.Verdict, lastVerdict.Summary)
	}
	b.WriteString("\nReview and comment directly on the Plan PR: submit **Request Changes** (or mention `@hatchery-bot`) to revise, **Approve** or **Merge** to start implementation, or **Close** to abort.")
	return b.String()
}

func buildPlanPRBody(state devFlowState, lastVerdict reviewVerdict) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Implementation plan for **%s**", state.IssueID)
	if state.IssueURL != "" {
		fmt.Fprintf(&b, " ([Linear](%s))", state.IssueURL)
	}
	b.WriteString(".\n")
	if state.PlanFile != "" {
		fmt.Fprintf(&b, "\nPlan file: `%s`\n", state.PlanFile)
	}
	if lastVerdict.Summary != "" {
		fmt.Fprintf(&b, "\n### Plan Reviewer (%s)\n\n%s\n", lastVerdict.Verdict, lastVerdict.Summary)
	}
	b.WriteString("\n---\nLeave inline or general comments on the plan and submit **Request Changes** (or mention the bot) to revise, **Approve** or **Merge** to proceed to implementation, or **Close** to abort.")
	return b.String()
}

func buildDraftPRBody(state devFlowState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Automated draft PR for **%s**", state.IssueID)
	if state.IssueURL != "" {
		fmt.Fprintf(&b, " ([Linear](%s))", state.IssueURL)
	}
	if state.PlanPRURL != "" {
		fmt.Fprintf(&b, " — Plan PR: %s", state.PlanPRURL)
	}
	b.WriteString(".\n")
	if state.Plan != "" {
		fmt.Fprintf(&b, "\n## Approved Plan\n\n%s\n", state.Plan)
	}
	return b.String()
}

func resolveBotUsername(in devFlowInput, state devFlowState) string {
	if botUser := strings.TrimSpace(in.BotUsername); botUser != "" {
		return botUser
	}
	return strings.TrimSpace(state.BotUsername)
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

func handleCIAndFix(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if rt.forge == nil {
		return devFlowState{}, errors.New("ci-and-fix: forge provider is not configured")
	}
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("ci-and-fix: %w", err)
	}

	provider, err := codeRT.forge(state.GitProvider, state.GitRemote)
	if err != nil {
		return state, fmt.Errorf("ci-and-fix: init forge provider: %w", err)
	}

	if err := codeRT.moveLinear(ctx, state.IssueID, "CI & Fixing", "", ""); err != nil {
		return state, fmt.Errorf("ci-and-fix: move issue to CI & Fixing: %w", err)
	}
	state.Trace = append(state.Trace, "linear:CI & Fixing")

	if err := ensureCIGreen(ctx, codeRT, in, provider, &state, "CI & Fixing"); err != nil {
		return state, err
	}
	return state, nil
}

func ensureCIGreen(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	provider forge.Provider,
	state *devFlowState,
	restoreState string,
) error {
	var humanGuidance string
	for {
		passed, lastSummary, lastLogs, err := runCIWindow(ctx, rt, in, provider, state, restoreState, humanGuidance)
		if err != nil {
			return err
		}
		if passed {
			state.CIPassed = true
			return nil
		}

		escComment := formatCIEscalationComment(*state, in.MaxCICycles, lastSummary, lastLogs)
		if err := rt.moveLinear(ctx, state.IssueID, "Needs Human", "Hatchery CI", escComment); err != nil {
			return fmt.Errorf("ci-and-fix: move issue to Needs Human: %w", err)
		}
		state.Trace = append(state.Trace, "linear:Needs Human")

		gate, err := waitHumanGate(ctx, in, state.IssueID, "ci-escalation", &state.Trace)
		if err != nil {
			return err
		}
		if gate.Action == "abort" {
			return fmt.Errorf("dev-flow aborted at CI escalation: %s", gate.Feedback)
		}
		humanGuidance = gate.Feedback

		if state.PRNumber > 0 {
			if pr, prErr := provider.GetPR(ctx, state.Repo, state.PRNumber); prErr == nil && pr.HeadSHA != "" {
				state.HeadSHA = pr.HeadSHA
			}
		}
		if err := rt.moveLinear(ctx, state.IssueID, restoreState, "", ""); err != nil {
			return fmt.Errorf("ci-and-fix: restore issue state %s: %w", restoreState, err)
		}
		state.Trace = append(state.Trace, "linear:"+restoreState)
	}
}

func runCIWindow(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	provider forge.Provider,
	state *devFlowState,
	restoreState string,
	humanGuidance string,
) (bool, string, string, error) {
	var lastSummary, lastLogs string
	for cycle := 1; cycle <= in.MaxCICycles; cycle++ {
		state.CICycles++
		var (
			passed  bool
			summary string
			logs    string
			err     error
		)
		if state.usesLocalCI() {
			passed, summary, logs, err = observeLocalCIOnce(ctx, rt, state)
		} else {
			passed, summary, logs, err = observeCIOnce(ctx, provider, state.Repo, state.HeadSHA)
		}
		if err != nil {
			return false, lastSummary, lastLogs, err
		}
		if passed {
			state.Trace = append(state.Trace, fmt.Sprintf("observe-ci:%d:passed=true", state.CICycles))
			return true, summary, "", nil
		}
		lastSummary, lastLogs = summary, logs
		state.Trace = append(state.Trace, fmt.Sprintf("observe-ci:%d:passed=false", state.CICycles))

		if err := runCIFixStep(ctx, rt, in, state, restoreState, summary, logs, humanGuidance); err != nil {
			return false, lastSummary, lastLogs, err
		}
		humanGuidance = ""
	}
	return false, lastSummary, lastLogs, nil
}

func observeCIOnce(ctx hatchet.DurableContext, provider forge.Provider, repo, sha string) (bool, string, string, error) {
	status, err := provider.GetCIStatus(ctx, repo, sha)
	for err == nil && status.State == forge.CIStatePending {
		evt, waitErr := waitForgeCIEvent(ctx, repo, sha)
		if waitErr != nil {
			return false, "", "", fmt.Errorf("wait for CI webhook on %s: %w", sha, waitErr)
		}
		status, err = provider.GetCIStatus(ctx, repo, sha)
		if err == nil && status.State == forge.CIStatePending && len(status.Jobs) == 0 && evt.State != "" {
			status.State = forge.CIState(evt.State)
			status.Summary = "reported via webhook: " + evt.State
		}
	}
	if err == nil && status.State == forge.CIStateSuccess {
		return true, status.Summary, "", nil
	}
	summary := status.Summary
	if err != nil {
		if summary != "" {
			summary = fmt.Sprintf("%s (%v)", summary, err)
		} else {
			summary = err.Error()
		}
	}
	logs, logErr := provider.GetFailingJobLogs(ctx, repo, sha)
	if logErr != nil && logs == "" {
		logs = fmt.Sprintf("unable to fetch CI logs: %v", logErr)
	}
	if logs == "" {
		logs = summary
	}
	return false, summary, logs, nil
}

func observeLocalCIOnce(ctx hatchet.Context, rt devFlowRuntime, state *devFlowState) (bool, string, string, error) {
	verifyCmd := strings.TrimSpace(state.VerifyCommand)
	if verifyCmd == "" {
		return false, "", "", errors.New("ci_mode=local requires verify_command to be configured")
	}
	res, runErr := rt.sandbox.RunStep(ctx, "verify-ci", state.CICycles, microvm.Request{
		Command:    verifyCmd,
		ResumeFrom: state.codeWorkspaceID(),
	})
	if runErr == nil {
		return true, "local verification passed: " + verifyCmd, "", nil
	}
	stdout, stderr := readFullStepLogs(ctx, rt.sandbox, res)
	var logParts []string
	if strings.TrimSpace(stdout) != "" {
		logParts = append(logParts, stdout)
	}
	if strings.TrimSpace(stderr) != "" {
		logParts = append(logParts, stderr)
	}
	logs := strings.Join(logParts, "\n")
	if logs == "" {
		logs = runErr.Error()
	}
	return false, fmt.Sprintf("local verification failed (%s): %v", verifyCmd, runErr), logs, nil
}

func runCIFixStep(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	restoreState, summary, logs, humanGuidance string,
) error {
	fixPrompt, err := rt.renderPrompt(prompts.CIFixer, state.ciFixerPromptData(summary, logs, humanGuidance))
	if err != nil {
		return err
	}
	fixRes, _, err := runAgyStepWithAuthEscalation(ctx, rt, in, state, agyStepSpec{
		Stage:        "fix-ci",
		Cycle:        state.CICycles,
		Model:        in.Models.CIFixer,
		Mode:         agyModeAuto,
		Prompt:       fixPrompt,
		ResumeFrom:   state.codeWorkspaceID(),
		RestoreState: restoreState,
	})
	if err != nil {
		return err
	}
	state.setCodeWorkspaceID(fixRes.ID)

	pushCmd := buildPushCIFixCommand(state.Branch, state.IssueID, state.CICycles)
	pushRes, err := rt.sandbox.RunStep(ctx, "push-ci-fix", state.CICycles, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.codeWorkspaceID(),
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return fmt.Errorf("ci-and-fix: push fix cycle %d to %s: %w", state.CICycles, state.Branch, err)
	}
	state.setCodeWorkspaceID(pushRes.ID)
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, fmt.Sprintf("fix-ci:%d", state.CICycles))
	return nil
}

func formatCIEscalationComment(state devFlowState, maxCycles int, summary, logs string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CI failed %d consecutive cycle(s) on `%s` (HEAD `%s`).\n\n", maxCycles, state.Branch, state.HeadSHA)
	if summary != "" {
		fmt.Fprintf(&b, "**Summary:** %s\n\n", summary)
	}
	if logs != "" {
		fmt.Fprintf(&b, "**Last failing logs (excerpt):**\n```\n%s\n```\n\n", truncateText(logs, 2500))
	}
	b.WriteString("Reply `/resume ci <guidance>` to retry the CI fix loop (or `/abort ci` to stop).")
	return b.String()
}

func handlePRReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if rt.forge == nil {
		return devFlowState{}, errors.New("pr-review: forge provider is not configured")
	}
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("pr-review: %w", err)
	}

	provider, err := codeRT.forge(state.GitProvider, state.GitRemote)
	if err != nil {
		return state, fmt.Errorf("pr-review: init forge provider: %w", err)
	}

	pr, err := provider.MarkPRReady(ctx, state.Repo, state.PRNumber)
	if err != nil {
		return state, fmt.Errorf("pr-review: mark PR #%d ready: %w", state.PRNumber, err)
	}
	if pr.HTMLURL != "" {
		state.PRURL = pr.HTMLURL
	}
	if pr.HeadSHA != "" {
		state.HeadSHA = pr.HeadSHA
	}
	state.Trace = append(state.Trace, "pr:ready")

	reviewBody := fmt.Sprintf("PR #%d ready for review: %s", state.PRNumber, state.PRURL)
	if err := codeRT.moveLinear(ctx, state.IssueID, "PR Review", "Hatchery", reviewBody); err != nil {
		return state, fmt.Errorf("pr-review: move issue to PR Review: %w", err)
	}
	state.Trace = append(state.Trace, "linear:PR Review")

	if !in.WaitForHuman {
		ctx.Log("[gate:pr] wait_for_human=false; auto-approving")
		state.PRApproved = true
		state.Trace = append(state.Trace, "gate:pr:auto-approve")
		return state, nil
	}

	return observePRSurface(ctx, codeRT, in, provider, state, resolveBotUsername(in, state))
}

func observePRSurface(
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
		activity, err := fetchPRActivity(ctx, provider, state.Repo, state.PRNumber)
		if err != nil {
			return state, fmt.Errorf("pr-review: %w", err)
		}
		decision := evaluatePRActivity(activity, botUser, seenReviews, seenComments)
		switch decision.Action {
		case prActionWait:
			if err := waitForgePREvent(ctx, state.Repo, state.PRNumber); err != nil {
				return state, fmt.Errorf("pr-review: wait for PR event: %w", err)
			}
		case prActionClosed:
			state.Trace = append(state.Trace, "pr:closed")
			_ = rt.moveLinear(ctx, state.IssueID, "Canceled", "", "")
			return state, errors.New("dev-flow aborted: PR closed without merging")
		case prActionApproved:
			state.PRApproved = true
			state.Trace = append(state.Trace, "pr:approved")
			ctx.Log(fmt.Sprintf("[pr-review] %s; proceeding to conclude", decision.Summary))
			return state, nil
		case prActionFeedback:
			if err := handlePRFeedbackRound(ctx, rt, in, provider, &state, decision); err != nil {
				return state, err
			}
		}
	}
}

func handleConclude(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if rt.sandbox == nil {
		return devFlowState{}, errors.New("conclude: sandbox runner is not configured")
	}
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}

	if err := rt.moveLinear(ctx, state.IssueID, "Concluding", "", ""); err != nil {
		return state, fmt.Errorf("conclude: move issue to Concluding: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Concluding")

	checkoutRes, err := rt.sandbox.RunStep(ctx, "conclude-checkout", 1, microvm.Request{
		Command:     buildConcludeCheckoutCommand(state.BaseBranch),
		ResumeFrom:  state.WorkspaceJobID,
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("conclude: checkout %s: %w", state.BaseBranch, err)
	}
	state.WorkspaceJobID = checkoutRes.ID

	concludePrompt, err := rt.renderPrompt(prompts.Concluder, state.concluderPromptData())
	if err != nil {
		return state, err
	}
	concludeRes, concludeOut, err := runAgyStepWithAuthEscalation(ctx, rt, in, &state, agyStepSpec{
		Stage:        "conclude",
		Cycle:        1,
		Model:        in.Models.Concluder,
		Mode:         agyModeAuto,
		Prompt:       concludePrompt,
		ResumeFrom:   state.WorkspaceJobID,
		RestoreState: "Concluding",
	})
	if err != nil {
		return state, err
	}
	state.WorkspaceJobID = concludeRes.ID

	pushRes, err := rt.sandbox.RunStep(ctx, "conclude-push", 1, microvm.Request{
		Command:     buildConcludePushCommand(state.BaseBranch, state.IssueID),
		ResumeFrom:  state.WorkspaceJobID,
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("conclude: push compound updates to %s: %w", state.BaseBranch, err)
	}
	state.WorkspaceJobID = pushRes.ID
	if parseCompoundPushed(pushRes.Stdout) {
		state.CompoundLog = fmt.Sprintf("Pushed compound updates directly to %s (HEAD %s)", state.BaseBranch, parseHeadSHA(pushRes.Stdout))
	} else {
		state.CompoundLog = fmt.Sprintf("No compound updates required on %s", state.BaseBranch)
	}

	report := strings.TrimSpace(concludeOut.Response)
	if report == "" {
		report = fmt.Sprintf("Completed **%s** (%s). %s.", state.IssueID, state.PRURL, state.CompoundLog)
	}
	state.Report = report
	state.FinalState = "Done"
	state.Trace = append(state.Trace, "conclude", "linear:Done")

	if err := rt.moveLinear(ctx, state.IssueID, "Done", "Hatchery Concluder", state.Report); err != nil {
		return state, fmt.Errorf("conclude: move issue to Done: %w", err)
	}
	return state, nil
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
