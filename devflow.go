package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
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

type subflowRunner interface {
	RunPlanFlow(ctx hatchet.DurableContext, rt devFlowRuntime, input subFlowInput) (devFlowState, error)
	RunImplementFlow(ctx hatchet.DurableContext, rt devFlowRuntime, input subFlowInput) (devFlowState, error)
	RunCodeReviewFlow(ctx hatchet.DurableContext, rt devFlowRuntime, input codeReviewInput) (codeReviewOutput, error)
}

type hatchetSubflowRunner struct {
	client *hatchet.Client
}

func (r hatchetSubflowRunner) RunPlanFlow(ctx hatchet.DurableContext, _ devFlowRuntime, input subFlowInput) (devFlowState, error) {
	wr, err := r.client.Run(ctx, openSpecPlanWorkflowName, input)
	if err != nil {
		return devFlowState{}, fmt.Errorf("run %s child workflow: %w", openSpecPlanWorkflowName, err)
	}
	var out devFlowState
	if err := wr.TaskOutput(openSpecPlanTerminalTaskName).Into(&out); err != nil {
		return devFlowState{}, fmt.Errorf("decode %s output: %w", openSpecPlanWorkflowName, err)
	}
	return out, nil
}

func (r hatchetSubflowRunner) RunImplementFlow(ctx hatchet.DurableContext, _ devFlowRuntime, input subFlowInput) (devFlowState, error) {
	wr, err := r.client.Run(ctx, openSpecImplementWorkflowName, input)
	if err != nil {
		return devFlowState{}, fmt.Errorf("run %s child workflow: %w", openSpecImplementWorkflowName, err)
	}
	var out devFlowState
	if err := wr.TaskOutput(openSpecImplementTerminalTaskName).Into(&out); err != nil {
		return devFlowState{}, fmt.Errorf("decode %s output: %w", openSpecImplementWorkflowName, err)
	}
	return out, nil
}

func (r hatchetSubflowRunner) RunCodeReviewFlow(ctx hatchet.DurableContext, _ devFlowRuntime, input codeReviewInput) (codeReviewOutput, error) {
	wr, err := r.client.Run(ctx, codeReviewWorkflowName, input)
	if err != nil {
		return codeReviewOutput{}, fmt.Errorf("run %s child workflow: %w", codeReviewWorkflowName, err)
	}
	var out codeReviewOutput
	if err := wr.TaskOutput(codeReviewTerminalTaskName).Into(&out); err != nil {
		return codeReviewOutput{}, fmt.Errorf("decode %s output: %w", codeReviewWorkflowName, err)
	}
	return out, nil
}

type devFlowRuntime struct {
	sandbox      sandboxRunner
	macosSandbox sandboxRunner
	linear       linearClient
	forge        forgeFactory
	prompts      prompts.Store
	subflows     subflowRunner
}

func (rt devFlowRuntime) runPlanSubflow(ctx hatchet.DurableContext, input subFlowInput) (devFlowState, error) {
	if rt.subflows != nil {
		return rt.subflows.RunPlanFlow(ctx, rt, input)
	}
	return runInlineOpenSpecPlanFlow(ctx, rt, input)
}

func (rt devFlowRuntime) runImplementSubflow(ctx hatchet.DurableContext, input subFlowInput) (devFlowState, error) {
	if rt.subflows != nil {
		return rt.subflows.RunImplementFlow(ctx, rt, input)
	}
	return runInlineOpenSpecImplementFlow(ctx, rt, input)
}

func (rt devFlowRuntime) runCodeReviewSubflow(ctx hatchet.DurableContext, input codeReviewInput) (codeReviewOutput, error) {
	if rt.subflows != nil {
		return rt.subflows.RunCodeReviewFlow(ctx, rt, input)
	}
	return runInlineCodeReviewFlow(ctx, rt, input)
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
	Planner           string `json:"planner,omitempty"`
	PlanReviewer      string `json:"plan_reviewer,omitempty"`
	Proposer          string `json:"proposer,omitempty"`
	ProposalReviewer  string `json:"proposal_reviewer,omitempty"`
	Designer          string `json:"designer,omitempty"`
	DesignReviewer    string `json:"design_reviewer,omitempty"`
	SpecTasks         string `json:"spec_tasks,omitempty"`
	SpecTasksReviewer string `json:"spec_tasks_reviewer,omitempty"`
	Implementer       string `json:"implementer,omitempty"`
	OpenSpecVerifier  string `json:"openspec_verifier,omitempty"`
	CodeReviewer      string `json:"code_reviewer,omitempty"`
	SecurityReviewer  string `json:"security_reviewer,omitempty"`
	Archiver          string `json:"archiver,omitempty"`
	CIFixer           string `json:"ci_fixer,omitempty"`
	Concluder         string `json:"concluder,omitempty"`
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
	IssueID                string   `json:"issue_id"`
	IssueDescription       string   `json:"issue_description,omitempty"`
	IssueURL               string   `json:"issue_url,omitempty"`
	Title                  string   `json:"title"`
	GitProvider            string   `json:"git_provider,omitempty"`
	GitRemote              string   `json:"git_remote,omitempty"`
	VMGitRemote            string   `json:"vm_git_remote,omitempty"`
	Repo                   string   `json:"repo"`
	BaseBranch             string   `json:"base_branch,omitempty"`
	BotUsername            string   `json:"bot_username,omitempty"`
	Branch                 string   `json:"branch"`
	ChangeID               string   `json:"change_id,omitempty"`
	ChangeDir              string   `json:"change_dir,omitempty"`
	ArchivedChangeDir      string   `json:"archived_change_dir,omitempty"`
	CodeRunner             string   `json:"code_runner,omitempty"`
	CIMode                 string   `json:"ci_mode,omitempty"`
	SetupCommand           string   `json:"setup_command,omitempty"`
	VerifyCommand          string   `json:"verify_command,omitempty"`
	DeveloperDir           string   `json:"developer_dir,omitempty"`
	WorkspaceJobID         string   `json:"workspace_job_id,omitempty"`
	CodeWorkspaceJobID     string   `json:"code_workspace_job_id,omitempty"`
	Plan                   string   `json:"plan,omitempty"`
	ProposalBranch         string   `json:"proposal_branch,omitempty"`
	ProposalPRNumber       int      `json:"proposal_pr_number,omitempty"`
	ProposalPRURL          string   `json:"proposal_pr_url,omitempty"`
	ProposalCycles         int      `json:"proposal_cycles,omitempty"`
	ProposalFeedbackCycles int      `json:"proposal_feedback_cycles,omitempty"`
	DesignBranch           string   `json:"design_branch,omitempty"`
	DesignPRNumber         int      `json:"design_pr_number,omitempty"`
	DesignPRURL            string   `json:"design_pr_url,omitempty"`
	DesignCycles           int      `json:"design_cycles,omitempty"`
	DesignFeedbackCycles   int      `json:"design_feedback_cycles,omitempty"`
	SpecTasksCycles        int      `json:"spec_tasks_cycles,omitempty"`
	PlanPRNumber           int      `json:"plan_pr_number,omitempty"`
	PlanPRURL              string   `json:"plan_pr_url,omitempty"`
	PlanCycles             int      `json:"plan_cycles,omitempty"`
	PlanFeedbackCycles     int      `json:"plan_feedback_cycles,omitempty"`
	PRNumber               int      `json:"pr_number,omitempty"`
	PRURL                  string   `json:"pr_url,omitempty"`
	HeadSHA                string   `json:"head_sha,omitempty"`
	Diff                   string   `json:"diff,omitempty"`
	ImplCycles             int      `json:"impl_cycles,omitempty"`
	CIPassed               bool     `json:"ci_passed,omitempty"`
	CICycles               int      `json:"ci_cycles,omitempty"`
	PRApproved             bool     `json:"pr_approved,omitempty"`
	PRFeedbackCycles       int      `json:"pr_feedback_cycles,omitempty"`
	FinalState             string   `json:"final_state,omitempty"`
	CompoundLog            string   `json:"compound_log,omitempty"`
	Report                 string   `json:"report,omitempty"`
	Trace                  []string `json:"trace,omitempty"`
}

func (s *devFlowState) ensureOpenSpecDefaults() {
	if strings.TrimSpace(s.BaseBranch) == "" {
		s.BaseBranch = "main"
	}
	if strings.TrimSpace(s.Branch) == "" && strings.TrimSpace(s.IssueID) != "" {
		s.Branch = "hatchery/" + openSpecChangeID(s.IssueID)
	}
	if strings.TrimSpace(s.ChangeID) == "" && strings.TrimSpace(s.IssueID) != "" {
		s.ChangeID = openSpecChangeID(s.IssueID)
	}
	if strings.TrimSpace(s.ChangeDir) == "" && strings.TrimSpace(s.ChangeID) != "" {
		s.ChangeDir = openSpecChangeDir(s.ChangeID)
	}
	if strings.TrimSpace(s.ProposalBranch) == "" && strings.TrimSpace(s.IssueID) != "" {
		s.ProposalBranch = proposalBranchName(s.IssueID)
	}
	if strings.TrimSpace(s.DesignBranch) == "" && strings.TrimSpace(s.IssueID) != "" {
		s.DesignBranch = designBranchName(s.IssueID)
	}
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
	m.Proposer = defaultModelFallback(m.Proposer, m.Planner)
	m.ProposalReviewer = defaultModelFallback(m.ProposalReviewer, m.PlanReviewer)
	m.Designer = defaultModelFallback(m.Designer, m.Planner)
	m.DesignReviewer = defaultModelFallback(m.DesignReviewer, m.PlanReviewer)
	m.SpecTasks = defaultModelFallback(m.SpecTasks, m.Planner)
	m.SpecTasksReviewer = defaultModelFallback(m.SpecTasksReviewer, m.PlanReviewer)
	m.Implementer = defaultModel(m.Implementer)
	m.CodeReviewer = defaultModel(m.CodeReviewer)
	m.OpenSpecVerifier = defaultModelFallback(m.OpenSpecVerifier, m.CodeReviewer)
	m.SecurityReviewer = defaultModelFallback(m.SecurityReviewer, m.CodeReviewer)
	m.Archiver = defaultModelFallback(m.Archiver, m.Implementer)
	m.CIFixer = defaultModel(m.CIFixer)
	m.Concluder = defaultModel(m.Concluder)
	return m
}

func defaultModelFallback(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return defaultModel(fallback)
}

func registerDevFlowWorkflows(client *hatchet.Client, rt devFlowRuntime) []hatchet.WorkflowBase {
	return []hatchet.WorkflowBase{
		registerDevFlow(client, rt),
		registerOpenSpecPlanFlow(client, rt),
		registerOpenSpecImplementFlow(client, rt),
		registerCodeReviewFlow(client, rt),
	}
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

	archiveChange := wf.NewDurableTask("archive-change", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handleArchiveChange(ctx, raw, prReview, rt)
	}, hatchet.WithParents(prReview), hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

	wf.NewDurableTask("conclude", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handleConclude(ctx, raw, archiveChange, rt)
	}, hatchet.WithParents(archiveChange), hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit))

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
	changeID := openSpecChangeID(in.IssueID)
	state := devFlowState{
		IssueID:        in.IssueID,
		Title:          in.Title,
		GitProvider:    in.GitProvider,
		GitRemote:      in.GitRemote,
		VMGitRemote:    in.VMGitRemote,
		Repo:           in.Repo,
		BaseBranch:     in.BaseBranch,
		BotUsername:    in.BotUsername,
		Branch:         branch,
		ChangeID:       changeID,
		ChangeDir:      openSpecChangeDir(changeID),
		ProposalBranch: proposalBranchName(in.IssueID),
		DesignBranch:   designBranchName(in.IssueID),
		CodeRunner:     strings.ToLower(strings.TrimSpace(in.CodeRunner)),
		CIMode:         strings.ToLower(strings.TrimSpace(in.CIMode)),
		SetupCommand:   strings.TrimSpace(in.SetupCommand),
		VerifyCommand:  strings.TrimSpace(in.VerifyCommand),
		DeveloperDir:   strings.TrimSpace(in.DeveloperDir),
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
	if err := validatePlanningRuntime(rt, "plan-and-review"); err != nil {
		return devFlowState{}, err
	}
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	state.ensureOpenSpecDefaults()
	if _, err := rt.forge(state.GitProvider, state.GitRemote); err != nil {
		return state, fmt.Errorf("plan-and-review: init forge provider: %w", err)
	}

	return rt.runPlanSubflow(ctx, subFlowInput{
		FlowInput: in,
		State:     state,
	})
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
	state.ensureOpenSpecDefaults()
	if _, err := rt.withCodeRunner(state); err != nil {
		return state, fmt.Errorf("implement-and-review: %w", err)
	}

	return rt.runImplementSubflow(ctx, subFlowInput{
		FlowInput: in,
		State:     state,
	})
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

func buildDraftPRBody(state devFlowState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Automated OpenSpec draft PR for **%s**", state.IssueID)
	if state.IssueURL != "" {
		fmt.Fprintf(&b, " ([Linear](%s))", state.IssueURL)
	}
	if state.ChangeID != "" {
		fmt.Fprintf(&b, " — OpenSpec change `%s`", state.ChangeID)
	}
	b.WriteString(".\n")
	if state.ProposalPRURL != "" {
		fmt.Fprintf(&b, "\n- **Proposal PR:** %s\n", state.ProposalPRURL)
	}
	if state.DesignPRURL != "" {
		fmt.Fprintf(&b, "- **Design PR:** %s\n", state.DesignPRURL)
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
		ctx.Log("[gate:pr] wait_for_human=false; auto-approving and merging PR")
		if err := provider.MergePR(ctx, state.Repo, state.PRNumber); err != nil {
			return state, fmt.Errorf("pr-review: auto-merge PR #%d: %w", state.PRNumber, err)
		}
		state.PRApproved = true
		state.Trace = append(state.Trace, "gate:pr:auto-approve", "pr:merged")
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
			if !activity.PR.Merged {
				if err := provider.MergePR(ctx, state.Repo, state.PRNumber); err != nil {
					return state, fmt.Errorf("pr-review: merge approved PR #%d: %w", state.PRNumber, err)
				}
				state.Trace = append(state.Trace, "pr:merged")
			}
			ctx.Log(fmt.Sprintf("[pr-review] %s; proceeding to archive-change", decision.Summary))
			return state, nil
		case prActionFeedback:
			if err := handlePRFeedbackRound(ctx, rt, in, provider, &state, decision); err != nil {
				return state, err
			}
		}
	}
}

func handleArchiveChange(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if rt.sandbox == nil {
		return devFlowState{}, errors.New("archive-change: sandbox runner is not configured")
	}
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	state.ensureOpenSpecDefaults()

	if err := rt.moveLinear(ctx, state.IssueID, "Concluding", "", ""); err != nil {
		return state, fmt.Errorf("archive-change: move issue to Concluding: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Concluding")

	checkoutRes, err := rt.sandbox.RunStep(ctx, "archive-checkout", 1, microvm.Request{
		Command:     buildArchiveCheckoutCommand(state.BaseBranch),
		ResumeFrom:  state.WorkspaceJobID,
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("archive-change: checkout %s: %w", state.BaseBranch, err)
	}
	state.WorkspaceJobID = checkoutRes.ID

	archivePrompt, err := rt.renderPrompt(prompts.Archiver, state.archiverPromptData())
	if err != nil {
		return state, err
	}
	archRes, _, err := runAgyStepWithAuthEscalation(ctx, rt, in, &state, agyStepSpec{
		Stage:        "openspec-archive",
		Cycle:        1,
		Model:        in.Models.Archiver,
		Mode:         agyModeAuto,
		Prompt:       archivePrompt,
		ResumeFrom:   state.WorkspaceJobID,
		RestoreState: "Concluding",
	})
	if err != nil {
		return state, err
	}
	state.WorkspaceJobID = archRes.ID

	pushRes, err := rt.sandbox.RunStep(ctx, "archive-push", 1, microvm.Request{
		Command:     buildArchivePushCommand(state.BaseBranch, state.IssueID, state.ChangeID),
		ResumeFrom:  state.WorkspaceJobID,
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("archive-change: push archived OpenSpec change to %s: %w", state.BaseBranch, err)
	}
	state.WorkspaceJobID = pushRes.ID
	if archivedDir := parseArchivedDir(pushRes.Stdout); archivedDir != "" {
		state.ArchivedChangeDir = archivedDir
	}
	state.Trace = append(state.Trace, "openspec:archive")
	return state, nil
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

	if !slices.Contains(state.Trace, "linear:Concluding") {
		if err := rt.moveLinear(ctx, state.IssueID, "Concluding", "", ""); err != nil {
			return state, fmt.Errorf("conclude: move issue to Concluding: %w", err)
		}
		state.Trace = append(state.Trace, "linear:Concluding")
	}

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
