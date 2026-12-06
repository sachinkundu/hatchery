package main

import (
	"fmt"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

const (
	defaultDevFlowCycles = 3
	defaultDevFlowModel  = "gemini-pro"
	humanEventKey        = "linear:human:response"
)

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
	Repo                  string        `json:"repo,omitempty"`
	BaseBranch            string        `json:"base_branch,omitempty"`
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
	IssueID     string   `json:"issue_id"`
	Title       string   `json:"title"`
	GitProvider string   `json:"git_provider,omitempty"`
	GitRemote   string   `json:"git_remote,omitempty"`
	Repo        string   `json:"repo"`
	BaseBranch  string   `json:"base_branch,omitempty"`
	Branch      string   `json:"branch"`
	Plan        string   `json:"plan,omitempty"`
	PlanCycles  int      `json:"plan_cycles,omitempty"`
	PRURL       string   `json:"pr_url,omitempty"`
	Diff        string   `json:"diff,omitempty"`
	ImplCycles  int      `json:"impl_cycles,omitempty"`
	CIPassed    bool     `json:"ci_passed,omitempty"`
	CICycles    int      `json:"ci_cycles,omitempty"`
	PRApproved  bool     `json:"pr_approved,omitempty"`
	FinalState  string   `json:"final_state,omitempty"`
	CompoundLog string   `json:"compound_log,omitempty"`
	Report      string   `json:"report,omitempty"`
	Trace       []string `json:"trace,omitempty"`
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

func registerDevFlow(client *hatchet.Client) hatchet.WorkflowBase {
	wf := client.NewWorkflow("dev-flow")

	intake := wf.NewTask("intake", handleIntake)
	planAndReview := wf.NewDurableTask("plan-and-review", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handlePlanAndReview(ctx, raw, intake)
	}, hatchet.WithParents(intake))
	openPR := wf.NewTask("open-pr", func(ctx hatchet.Context, raw devFlowInput) (devFlowState, error) {
		return handleOpenPR(ctx, raw, planAndReview)
	}, hatchet.WithParents(planAndReview))
	implementAndReview := wf.NewDurableTask("implement-and-review", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handleImplementAndReview(ctx, raw, openPR)
	}, hatchet.WithParents(openPR))
	ciAndFix := wf.NewDurableTask("ci-and-fix", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handleCIAndFix(ctx, raw, implementAndReview)
	}, hatchet.WithParents(implementAndReview))
	prReview := wf.NewDurableTask("pr-review", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handlePRReview(ctx, raw, ciAndFix)
	}, hatchet.WithParents(ciAndFix))
	wf.NewTask("conclude", func(ctx hatchet.Context, raw devFlowInput) (devFlowState, error) {
		return handleConclude(ctx, raw, prReview)
	}, hatchet.WithParents(prReview))

	return wf
}

func readParentState(ctx hatchet.Context, parent *hatchet.Task) (devFlowState, error) {
	var state devFlowState
	if err := ctx.ParentOutput(parent, &state); err != nil {
		return devFlowState{}, fmt.Errorf("read %s output: %w", parent.GetName(), err)
	}
	return state, nil
}

func handleIntake(ctx hatchet.Context, raw devFlowInput) (devFlowState, error) {
	in := raw.withDefaults()
	branch := "hatchery/" + strings.ToLower(in.IssueID)
	logLinearState(ctx, in.IssueID, "Planning", fmt.Sprintf("Picked up %q on branch %s", in.Title, branch))
	return devFlowState{
		IssueID:     in.IssueID,
		Title:       in.Title,
		GitProvider: in.GitProvider,
		GitRemote:   in.GitRemote,
		Repo:        in.Repo,
		BaseBranch:  in.BaseBranch,
		Branch:      branch,
		Trace:       []string{"linear:Planning"},
	}, nil
}

func handlePlanAndReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task) (devFlowState, error) {
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}

	var feedback string
	for {
		runPlanReviewLoop(ctx, in, &state, feedback)
		logLinearState(ctx, state.IssueID, "Plan Review", "Plan ready for human review: "+state.Plan)
		state.Trace = append(state.Trace, "linear:Plan Review")

		gate, err := waitHumanGate(ctx, in, state.IssueID, "plan", &state.Trace)
		if err != nil {
			return state, err
		}
		if gate.Action == "revise" {
			feedback = gate.Feedback
			logLinearState(ctx, state.IssueID, "Planning", "Human requested plan revisions")
			state.Trace = append(state.Trace, "linear:Planning")
			continue
		}
		return state, nil
	}
}

func runPlanReviewLoop(ctx hatchet.Context, in devFlowInput, state *devFlowState, feedback string) {
	for cycle := 1; cycle <= in.MaxPlanCycles; cycle++ {
		state.PlanCycles++
		ctx.Log(fmt.Sprintf("[hello-world plan] issue=%s cycle=%d model=%s feedback=%q", state.IssueID, cycle, in.Models.Planner, feedback))
		state.Plan = fmt.Sprintf("Hello-world plan v%d for %s (%s)", state.PlanCycles, state.IssueID, state.Title)
		state.Trace = append(state.Trace, fmt.Sprintf("plan:%d", state.PlanCycles))

		ctx.Log(fmt.Sprintf("[hello-world plan-review] issue=%s cycle=%d model=%s", state.IssueID, cycle, in.Models.PlanReviewer))
		if state.PlanCycles <= in.SimulatePlanRevisions {
			feedback = fmt.Sprintf("Clarify step details (simulated revision %d)", state.PlanCycles)
			state.Trace = append(state.Trace, fmt.Sprintf("plan-review:%d:revise", state.PlanCycles))
			continue
		}
		state.Trace = append(state.Trace, fmt.Sprintf("plan-review:%d:approve", state.PlanCycles))
		return
	}
}

func handleOpenPR(ctx hatchet.Context, _ devFlowInput, parent *hatchet.Task) (devFlowState, error) {
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	state.PRURL = fmt.Sprintf("https://forgejo.local/%s/pulls/1", state.Repo)
	ctx.Log(fmt.Sprintf("[hello-world open-pr] opened draft PR %s on %s for plan %q", state.PRURL, state.Branch, state.Plan))
	logLinearState(ctx, state.IssueID, "In Progress", "Draft PR opened: "+state.PRURL)
	state.Trace = append(state.Trace, "open-pr:"+state.PRURL, "linear:In Progress")
	return state, nil
}

func handleImplementAndReview(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task) (devFlowState, error) {
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}

	var feedback string
	for cycle := 1; cycle <= in.MaxImplCycles; cycle++ {
		state.ImplCycles++
		ctx.Log(fmt.Sprintf("[hello-world implement] issue=%s cycle=%d model=%s branch=%s plan=%q feedback=%q",
			state.IssueID, cycle, in.Models.Implementer, state.Branch, state.Plan, feedback))
		state.Diff = fmt.Sprintf("Hello-world implementation commit v%d on %s", state.ImplCycles, state.Branch)
		state.Trace = append(state.Trace, fmt.Sprintf("implement:%d", state.ImplCycles))

		ctx.Log(fmt.Sprintf("[hello-world code-review] issue=%s cycle=%d model=%s", state.IssueID, cycle, in.Models.CodeReviewer))
		if state.ImplCycles <= in.SimulateImplRevisions {
			feedback = fmt.Sprintf("Add edge-case test (simulated revision %d)", state.ImplCycles)
			state.Trace = append(state.Trace, fmt.Sprintf("code-review:%d:revise", state.ImplCycles))
			continue
		}
		state.Trace = append(state.Trace, fmt.Sprintf("code-review:%d:approve", state.ImplCycles))
		return state, nil
	}
	return state, nil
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

func waitHumanGate(ctx hatchet.DurableContext, in devFlowInput, issueID, gate string, trace *[]string) (humanGateResponse, error) {
	if !in.WaitForHuman {
		ctx.Log(fmt.Sprintf("[hello-world gate:%s] wait_for_human=false; auto-approving", gate))
		*trace = append(*trace, fmt.Sprintf("gate:%s:auto-approve", gate))
		return humanGateResponse{IssueID: issueID, Gate: gate, Action: "approve"}, nil
	}
	expr := fmt.Sprintf("input.issue_id == '%s' && input.gate == '%s'", issueID, gate)
	ctx.Log(fmt.Sprintf("[gate:%s] waiting for Hatchet event %s (%s)", gate, humanEventKey, expr))
	waitRes, err := ctx.WaitForEvent(humanEventKey, expr)
	if err != nil {
		return humanGateResponse{}, fmt.Errorf("wait for %s gate: %w", gate, err)
	}
	var resp humanGateResponse
	if err := waitRes.Unmarshal(&resp); err != nil {
		return humanGateResponse{}, fmt.Errorf("decode %s gate response: %w", gate, err)
	}
	if resp.Action == "" {
		resp.Action = "approve"
	}
	*trace = append(*trace, fmt.Sprintf("gate:%s:%s", gate, resp.Action))
	return resp, nil
}
