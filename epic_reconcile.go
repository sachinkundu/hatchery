package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/epic"
	"hatchery/internal/linear"
)

type epicReconcileState struct {
	EpicID      string              `json:"epic_id"`
	EpicState   string              `json:"epic_state,omitempty"`
	Project     string              `json:"project,omitempty"`
	Repo        string              `json:"repo,omitempty"`
	Trigger     string              `json:"trigger,omitempty"`
	Paused      bool                `json:"paused,omitempty"`
	PauseReason string              `json:"pause_reason,omitempty"`
	Completed   bool                `json:"completed,omitempty"`
	Dispatched  []epicDispatchedRun `json:"dispatched,omitempty"`
	Trace       []string            `json:"trace,omitempty"`
}

type epicExecutionContext struct {
	EpicID          string
	ProjectName     string
	BaseBranch      string
	Subtree         epic.Subtree
	TriggerTemplate linear.TriggerPayload
	Persona         string
}

func epicReconcileConcurrency() hatchet.Concurrency {
	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	return hatchet.Concurrency{
		Expression:    epicReconcileConcurrencyExpr,
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	}
}

func registerEpicReconcileWorkflow(client *hatchet.Client, rt devFlowRuntime) hatchet.WorkflowBase {
	wf := client.NewWorkflow(
		epicReconcileWorkflowName,
		hatchet.WithWorkflowConcurrency(epicReconcileConcurrency()),
	)

	wf.NewTask("reconcile", func(ctx hatchet.Context, in linear.EpicReconcilePayload) (epicReconcileState, error) {
		return handleEpicReconcile(ctx, in, rt)
	}, sandboxTaskOpts()...)

	return wf
}

func readEpicLaunchParentState(ctx hatchet.Context, parent *hatchet.Task) (epicLaunchState, error) {
	var state epicLaunchState
	if err := ctx.ParentOutput(parent, &state); err != nil {
		name := "plan-epic-dag"
		if parent != nil && parent.GetName() != "" {
			name = parent.GetName()
		}
		return epicLaunchState{}, fmt.Errorf("read %s output: %w", name, err)
	}
	return state, nil
}

func handleSyncAndDispatchEpic(
	ctx hatchet.Context,
	in linear.TriggerPayload,
	parent *hatchet.Task,
	rt devFlowRuntime,
) (epicLaunchState, error) {
	state, err := readEpicLaunchParentState(ctx, parent)
	if err != nil {
		return epicLaunchState{}, err
	}
	if state.ShortCircuited {
		state.Trace = append(state.Trace, "sync:short-circuited")
		return state, nil
	}
	lin, err := requireEpicLinearClient(rt, "sync-and-dispatch")
	if err != nil {
		return state, err
	}

	freshLinSub, err := lin.GetEpicSubtree(ctx, state.EpicID)
	if err != nil {
		return state, fmt.Errorf("sync-and-dispatch: refresh epic subtree %s: %w", state.EpicID, err)
	}
	freshSubtree := toEpicSubtree(freshLinSub)
	freshRoot := freshSubtree.Nodes[freshSubtree.RootID]

	projectName, projCfg, hasProjCfg := resolveEpicProjectConfig(rt, state.Project, freshLinSub.Root.Issue, cmp.Or(state.Repo, in.Repo))
	if state.Project == "" {
		state.Project = projectName
	}
	if shouldHalt, reason := shouldHaltEpicSync(state, freshRoot, projCfg.TriggerStates); shouldHalt {
		state.Paused = true
		state.PauseReason = reason
		state.FinalState = freshRoot.StateName
		state.Trace = append(state.Trace, "sync:halted")
		safeLog(ctx, "[epic-launch] "+reason)
		return state, nil
	}

	if err := ensureEpicContainerInProgress(ctx, rt, &freshSubtree, &state); err != nil {
		return state, err
	}
	if err := materializeNewEpicRelations(ctx, lin, &freshSubtree, &state); err != nil {
		return state, err
	}
	if err := postEpicExecutionPlanComment(ctx, lin, freshSubtree, &state); err != nil {
		return state, err
	}

	trigTemplate := state.TriggerTemplate
	if strings.TrimSpace(trigTemplate.Repo) == "" {
		trigTemplate = mergeEpicTriggerTemplate(in, projCfg, hasProjCfg)
	}
	recPlan := epic.ComputeReconcilePlan(freshSubtree)
	actions := applyPlannerLeafOverrides(recPlan.Actions, state.Plan.LeavesByID)

	dispatched, err := executeEpicActions(ctx, rt, lin, epicExecutionContext{
		EpicID:          state.EpicID,
		ProjectName:     state.Project,
		BaseBranch:      cmp.Or(state.BaseBranch, trigTemplate.BaseBranch, "main"),
		Subtree:         freshSubtree,
		TriggerTemplate: trigTemplate,
		Persona:         epicPlannerPersona,
	}, actions, &state.Trace)
	if err != nil {
		return state, fmt.Errorf("sync-and-dispatch: %w", err)
	}
	state.Dispatched = dispatched
	if slices.ContainsFunc(actions, func(a epic.ReconcileAction) bool { return a.Kind == epic.ActionCompleteEpic }) {
		state.FinalState = "Done"
	}
	return state, nil
}

func shouldHaltEpicSync(state epicLaunchState, freshRoot epic.IssueNode, triggerStates []string) (bool, string) {
	if freshRoot.IsTerminal() {
		return true, fmt.Sprintf("epic %s moved to terminal state %q before dispatch", state.EpicID, freshRoot.StateName)
	}
	currState := strings.TrimSpace(freshRoot.StateName)
	if strings.EqualFold(currState, "In Progress") {
		return false, ""
	}
	if strings.EqualFold(strings.TrimSpace(state.InitialEpicState), "In Progress") {
		return true, fmt.Sprintf("epic %s moved out of In Progress to %q during planning", state.EpicID, currState)
	}
	if !matchesEpicTriggerState(currState, triggerStates) {
		return true, fmt.Sprintf("epic %s moved to paused/non-trigger state %q before dispatch", state.EpicID, currState)
	}
	return false, ""
}

func matchesEpicTriggerState(stateName string, triggerStates []string) bool {
	if strings.TrimSpace(stateName) == "" {
		return false
	}
	if len(triggerStates) == 0 {
		triggerStates = []string{"Ready", "Todo"}
	}
	return slices.ContainsFunc(triggerStates, func(s string) bool {
		return strings.EqualFold(strings.TrimSpace(s), stateName)
	})
}

func ensureEpicContainerInProgress(
	ctx hatchet.Context,
	rt devFlowRuntime,
	subtree *epic.Subtree,
	state *epicLaunchState,
) error {
	root := subtree.Nodes[subtree.RootID]
	if !strings.EqualFold(strings.TrimSpace(root.StateName), "In Progress") {
		if err := rt.moveLinear(ctx, state.EpicID, "In Progress", "", ""); err != nil {
			return fmt.Errorf("sync-and-dispatch: move epic %s to In Progress: %w", state.EpicID, err)
		}
		root.StateName = "In Progress"
		root.StateType = epic.StateTypeStarted
		subtree.Nodes[subtree.RootID] = root
		state.Trace = append(state.Trace, "linear:In Progress")
	}
	state.FinalState = "In Progress"
	return nil
}

func materializeNewEpicRelations(
	ctx context.Context,
	lin epicLinearClient,
	subtree *epic.Subtree,
	state *epicLaunchState,
) error {
	for _, edge := range state.Plan.NewRelations {
		if err := lin.CreateIssueRelation(ctx, edge.From, edge.To, linear.RelationBlocks); err != nil {
			return fmt.Errorf("sync-and-dispatch: create blocks relation %s -> %s: %w", edge.From, edge.To, err)
		}
		state.RelationsCreated++
	}
	applyNewRelationsToSubtree(subtree, state.Plan.NewRelations)
	if state.RelationsCreated > 0 {
		state.Trace = append(state.Trace, fmt.Sprintf("sync:relations=%d", state.RelationsCreated))
	}
	return nil
}

func applyNewRelationsToSubtree(subtree *epic.Subtree, newRelations []epic.PlannerEdge) {
	if subtree == nil || len(newRelations) == 0 {
		return
	}
	for _, edge := range newRelations {
		fromID := strings.ToUpper(strings.TrimSpace(edge.From))
		toID := strings.ToUpper(strings.TrimSpace(edge.To))
		fromNode, okFrom := subtree.Nodes[fromID]
		toNode, okTo := subtree.Nodes[toID]
		if !okFrom || !okTo || fromID == toID {
			continue
		}
		already := slices.ContainsFunc(toNode.BlockedBy, func(b epic.BlockerRef) bool {
			return strings.EqualFold(b.Identifier, fromID)
		})
		if already {
			continue
		}
		toNode.BlockedBy = append(toNode.BlockedBy, epic.BlockerRef{
			ID:         fromNode.ID,
			Identifier: fromID,
			Title:      fromNode.Title,
			StateName:  fromNode.StateName,
			StateType:  fromNode.StateType,
		})
		subtree.Nodes[toID] = toNode
	}
}

func postEpicExecutionPlanComment(
	ctx context.Context,
	lin epicLinearClient,
	subtree epic.Subtree,
	state *epicLaunchState,
) error {
	marker := epic.PlanMarker(state.EpicID)
	exists, err := hasExistingCommentWithMarker(ctx, lin, state.EpicID, marker)
	if err != nil {
		return fmt.Errorf("sync-and-dispatch: list comments on %s: %w", state.EpicID, err)
	}
	if exists {
		state.Trace = append(state.Trace, "sync:plan-comment-exists")
		return nil
	}
	body := epic.FormatExecutionPlanMarkdown(state.EpicID, subtree, state.Plan)
	if _, err := lin.CreateComment(ctx, linear.CommentInput{
		IssueID:      state.EpicID,
		Body:         body,
		CreateAsUser: epicPlannerPersona,
	}); err != nil {
		return fmt.Errorf("sync-and-dispatch: post execution plan comment on %s: %w", state.EpicID, err)
	}
	state.PlanCommented = true
	state.Trace = append(state.Trace, "sync:plan-commented")
	return nil
}

func applyPlannerLeafOverrides(
	actions []epic.ReconcileAction,
	leavesByID map[string]epic.PlannerLeaf,
) []epic.ReconcileAction {
	if len(actions) == 0 || len(leavesByID) == 0 {
		return actions
	}
	out := slices.Clone(actions)
	for i := range out {
		pl, ok := leavesByID[strings.ToUpper(strings.TrimSpace(out[i].IssueID))]
		if !ok {
			continue
		}
		switch pl.Mode {
		case epic.ModeManualOps:
			if out[i].Kind == epic.ActionDispatchDevFlow {
				out[i].Kind = epic.ActionEscalateManualOps
				out[i].Reason = "planner-classified manual_ops ticket requires human execution"
			}
		case epic.ModeBugFlow:
			if out[i].Kind == epic.ActionVerifyBugInTesting {
				out[i].Kind = epic.ActionDispatchBugFlow
				out[i].Reason = "planner-classified bug_flow leaf"
			}
		case epic.ModeBugVerifyAfterFeatures:
			if out[i].Kind == epic.ActionDispatchBugFlow {
				out[i].Kind = epic.ActionVerifyBugInTesting
				out[i].Reason = "planner-classified bug_verify_after_features leaf"
			}
		}
	}
	return out
}

func handleEpicReconcile(
	ctx hatchet.Context,
	in linear.EpicReconcilePayload,
	rt devFlowRuntime,
) (epicReconcileState, error) {
	lin, err := requireEpicLinearClient(rt, "reconcile")
	if err != nil {
		return epicReconcileState{}, err
	}

	rootID, err := resolveReconcileRootID(ctx, lin, in)
	if err != nil {
		return epicReconcileState{}, err
	}

	linSubtree, err := lin.GetEpicSubtree(ctx, rootID)
	if err != nil {
		return epicReconcileState{}, fmt.Errorf("reconcile: fetch epic subtree %s: %w", rootID, err)
	}
	subtree := toEpicSubtree(linSubtree)
	epicID := cmp.Or(subtree.RootID, strings.ToUpper(rootID))

	projectName, projCfg, hasProjCfg := resolveEpicProjectConfig(rt, in.Project, linSubtree.Root.Issue, in.Repo)
	repo := cmp.Or(strings.TrimSpace(projCfg.Repo), strings.TrimSpace(in.Repo))

	state := epicReconcileState{
		EpicID:  epicID,
		Project: projectName,
		Repo:    repo,
		Trigger: strings.TrimSpace(in.Trigger),
	}

	recPlan := epic.ComputeReconcilePlan(subtree)
	state.EpicState = recPlan.EpicState
	if recPlan.Paused {
		state.Paused = true
		state.PauseReason = recPlan.PauseReason
		state.Trace = append(state.Trace, "reconcile:paused")
		safeLog(ctx, fmt.Sprintf("[epic-reconcile] %s paused: %s", epicID, recPlan.PauseReason))
		return state, nil
	}

	trigTemplate := buildProjectTriggerTemplate(repo, projCfg, hasProjCfg)
	dispatched, err := executeEpicActions(ctx, rt, lin, epicExecutionContext{
		EpicID:          epicID,
		ProjectName:     projectName,
		BaseBranch:      cmp.Or(trigTemplate.BaseBranch, "main"),
		Subtree:         subtree,
		TriggerTemplate: trigTemplate,
		Persona:         epicReconcilerPersona,
	}, recPlan.Actions, &state.Trace)
	if err != nil {
		return state, fmt.Errorf("reconcile: %w", err)
	}
	state.Dispatched = dispatched
	if slices.ContainsFunc(recPlan.Actions, func(a epic.ReconcileAction) bool { return a.Kind == epic.ActionCompleteEpic }) {
		state.Completed = true
		state.EpicState = "Done"
	}
	if len(recPlan.Actions) == 0 {
		state.Trace = append(state.Trace, "reconcile:noop")
	}
	return state, nil
}

func resolveReconcileRootID(
	ctx context.Context,
	lin epicLinearClient,
	in linear.EpicReconcilePayload,
) (string, error) {
	candidate := strings.TrimSpace(in.EpicID)
	if candidate != "" {
		if anc, err := lin.ResolveEpicRoot(ctx, candidate); err == nil && anc != nil && isActiveEpicRoot(*anc) {
			if promoted := cmp.Or(strings.TrimSpace(anc.Identifier), strings.TrimSpace(anc.ID)); promoted != "" {
				return promoted, nil
			}
		}
		return candidate, nil
	}
	for _, blockedID := range in.BlockedIDs {
		trimmed := strings.TrimSpace(blockedID)
		if trimmed == "" {
			continue
		}
		anc, err := lin.ResolveEpicRoot(ctx, trimmed)
		if err != nil {
			return "", fmt.Errorf("reconcile: resolve epic root for %s: %w", trimmed, err)
		}
		if anc != nil {
			if resolved := cmp.Or(strings.TrimSpace(anc.Identifier), strings.TrimSpace(anc.ID)); resolved != "" {
				return resolved, nil
			}
		}
	}
	return "", errors.New("reconcile: epic_id is required")
}

func executeEpicActions(
	ctx hatchet.Context,
	rt devFlowRuntime,
	lin epicLinearClient,
	execCtx epicExecutionContext,
	actions []epic.ReconcileAction,
	trace *[]string,
) ([]epicDispatchedRun, error) {
	if len(actions) == 0 {
		return nil, nil
	}
	dispatched, testingBugIndices, err := executeEpicLeafActions(ctx, rt, execCtx, actions, trace)
	if err != nil {
		return dispatched, err
	}
	if len(testingBugIndices) > 0 {
		runID, err := triggerBatchedBugVerification(ctx, rt, execCtx.ProjectName, trace)
		if err != nil {
			return dispatched, err
		}
		for _, idx := range testingBugIndices {
			dispatched[idx].RunID = runID
		}
	}
	return executeEpicContainerRollups(ctx, rt, lin, execCtx, actions, dispatched, trace)
}

func executeEpicLeafActions(
	ctx hatchet.Context,
	rt devFlowRuntime,
	execCtx epicExecutionContext,
	actions []epic.ReconcileAction,
	trace *[]string,
) ([]epicDispatchedRun, []int, error) {
	dispatched := make([]epicDispatchedRun, 0, len(actions))
	var testingBugIndices []int

	for _, action := range actions {
		var (
			item epicDispatchedRun
			err  error
		)
		switch action.Kind {
		case epic.ActionDispatchDevFlow:
			item, err = dispatchEpicDevFlowLeaf(ctx, rt, execCtx, action, trace)
		case epic.ActionDispatchBugFlow:
			item, err = dispatchEpicBugFlowLeaf(ctx, rt, execCtx, action, trace)
		case epic.ActionVerifyBugInTesting:
			item, err = stageEpicBugInTesting(ctx, rt, execCtx, action, trace)
			if err == nil {
				testingBugIndices = append(testingBugIndices, len(dispatched))
			}
		case epic.ActionEscalateManualOps:
			item, err = escalateEpicManualOpsLeaf(ctx, rt, execCtx, action, trace)
		default:
			continue
		}
		if err != nil {
			return dispatched, nil, err
		}
		dispatched = append(dispatched, item)
	}
	return dispatched, testingBugIndices, nil
}

func executeEpicContainerRollups(
	ctx hatchet.Context,
	rt devFlowRuntime,
	lin epicLinearClient,
	execCtx epicExecutionContext,
	actions []epic.ReconcileAction,
	dispatched []epicDispatchedRun,
	trace *[]string,
) ([]epicDispatchedRun, error) {
	for _, action := range actions {
		switch action.Kind {
		case epic.ActionRollupFeatureDone:
			item, err := rollupEpicFeatureContainer(ctx, rt, execCtx, action, trace)
			if err != nil {
				return dispatched, err
			}
			dispatched = append(dispatched, item)
		case epic.ActionCompleteEpic:
			item, err := completeRootEpicContainer(ctx, rt, lin, execCtx, action, trace)
			if err != nil {
				return dispatched, err
			}
			dispatched = append(dispatched, item)
		}
	}
	return dispatched, nil
}

func dispatchEpicDevFlowLeaf(
	ctx hatchet.Context,
	rt devFlowRuntime,
	execCtx epicExecutionContext,
	action epic.ReconcileAction,
	trace *[]string,
) (epicDispatchedRun, error) {
	if rt.triggerDevFlow == nil {
		return epicDispatchedRun{}, fmt.Errorf("dispatch %s: dev-flow trigger is not configured", action.IssueID)
	}
	if err := rt.moveLinear(ctx, action.IssueID, "Planning", "", ""); err != nil {
		return epicDispatchedRun{}, fmt.Errorf("move %s to Planning: %w", action.IssueID, err)
	}
	payload := buildEpicLeafTriggerPayload(execCtx.TriggerTemplate, execCtx.Subtree.Nodes[action.IssueID], action, false)
	runID, err := rt.triggerDevFlow(ctx, payload)
	if err != nil {
		return epicDispatchedRun{}, fmt.Errorf("trigger dev-flow for %s: %w", action.IssueID, err)
	}
	*trace = append(*trace, "dispatch:dev-flow:"+action.IssueID)
	return epicDispatchedRun{
		IssueID:  action.IssueID,
		Kind:     action.Kind,
		Workflow: "dev-flow",
		RunID:    runID,
		State:    "Planning",
	}, nil
}

func dispatchEpicBugFlowLeaf(
	ctx hatchet.Context,
	rt devFlowRuntime,
	execCtx epicExecutionContext,
	action epic.ReconcileAction,
	trace *[]string,
) (epicDispatchedRun, error) {
	if rt.triggerBugFlow == nil {
		return epicDispatchedRun{}, fmt.Errorf("dispatch %s: bug-flow trigger is not configured", action.IssueID)
	}
	if err := rt.moveLinear(ctx, action.IssueID, "In Progress", "", ""); err != nil {
		return epicDispatchedRun{}, fmt.Errorf("move %s to In Progress: %w", action.IssueID, err)
	}
	payload := buildEpicLeafTriggerPayload(execCtx.TriggerTemplate, execCtx.Subtree.Nodes[action.IssueID], action, true)
	runID, err := rt.triggerBugFlow(ctx, payload)
	if err != nil {
		return epicDispatchedRun{}, fmt.Errorf("trigger bug-flow for %s: %w", action.IssueID, err)
	}
	*trace = append(*trace, "dispatch:bug-flow:"+action.IssueID)
	return epicDispatchedRun{
		IssueID:  action.IssueID,
		Kind:     action.Kind,
		Workflow: "bug-flow",
		RunID:    runID,
		State:    "In Progress",
	}, nil
}

func stageEpicBugInTesting(
	ctx hatchet.Context,
	rt devFlowRuntime,
	execCtx epicExecutionContext,
	action epic.ReconcileAction,
	trace *[]string,
) (epicDispatchedRun, error) {
	if rt.triggerExploratoryFlow == nil {
		return epicDispatchedRun{}, fmt.Errorf("verify %s: exploratory-flow trigger is not configured", action.IssueID)
	}
	if strings.TrimSpace(execCtx.ProjectName) == "" {
		return epicDispatchedRun{}, fmt.Errorf("verify %s: project name is required for exploratory-flow", action.IssueID)
	}
	baseBranch := cmp.Or(strings.TrimSpace(execCtx.BaseBranch), "main")
	comment := fmt.Sprintf("Feature blockers completed — queued for post-feature verification on `%s`.", baseBranch)
	if err := rt.moveLinear(ctx, action.IssueID, "Testing", execCtx.Persona, comment); err != nil {
		return epicDispatchedRun{}, fmt.Errorf("move %s to Testing: %w", action.IssueID, err)
	}
	*trace = append(*trace, "verify-bug:Testing:"+action.IssueID)
	return epicDispatchedRun{
		IssueID:  action.IssueID,
		Kind:     action.Kind,
		Workflow: exploratoryFlowWorkflowName,
		State:    "Testing",
	}, nil
}

func triggerBatchedBugVerification(
	ctx hatchet.Context,
	rt devFlowRuntime,
	projectName string,
	trace *[]string,
) (string, error) {
	runID, err := rt.triggerExploratoryFlow(ctx, exploratoryFlowInput{
		Projects:    []string{strings.TrimSpace(projectName)},
		SkipExplore: true,
	})
	if err != nil {
		return "", fmt.Errorf("trigger exploratory-flow verification for %s: %w", projectName, err)
	}
	*trace = append(*trace, "dispatch:exploratory-verify:"+strings.TrimSpace(projectName))
	return runID, nil
}

func escalateEpicManualOpsLeaf(
	ctx hatchet.Context,
	rt devFlowRuntime,
	execCtx epicExecutionContext,
	action epic.ReconcileAction,
	trace *[]string,
) (epicDispatchedRun, error) {
	leaf := execCtx.Subtree.Nodes[action.IssueID]
	title := cmp.Or(strings.TrimSpace(leaf.Title), strings.TrimSpace(action.Title))
	comment := formatManualOpsEscalationComment(execCtx.EpicID, action.IssueID, title)
	if err := rt.moveLinear(ctx, action.IssueID, "Needs Human", execCtx.Persona, comment); err != nil {
		return epicDispatchedRun{}, fmt.Errorf("move %s to Needs Human: %w", action.IssueID, err)
	}
	*trace = append(*trace, "escalate:manual-ops:"+action.IssueID)
	return epicDispatchedRun{
		IssueID: action.IssueID,
		Kind:    action.Kind,
		State:   "Needs Human",
	}, nil
}

func formatManualOpsEscalationComment(epicID, issueID, title string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Manual / Operational Step Ready (`%s`)\n\n", issueID)
	if title != "" {
		fmt.Fprintf(&b, "All blocking code prerequisites under Epic `%s` are **Done** for **%s**.\n\n", epicID, title)
	} else {
		fmt.Fprintf(&b, "All blocking code prerequisites under Epic `%s` are **Done**.\n\n", epicID)
	}
	b.WriteString("### Action Checklist\n\n")
	b.WriteString("- [ ] Execute the operational / provisioning steps described in this ticket.\n")
	fmt.Fprintf(&b, "- [ ] Move `%s` to **Done** (or **Canceled**) in Linear so `epic-reconcile` automatically unblocks downstream waves.\n", issueID)
	return b.String()
}

func rollupEpicFeatureContainer(
	ctx hatchet.Context,
	rt devFlowRuntime,
	execCtx epicExecutionContext,
	action epic.ReconcileAction,
	trace *[]string,
) (epicDispatchedRun, error) {
	comment := fmt.Sprintf("All child issues under Feature `%s` are completed (Epic `%s`).", action.IssueID, execCtx.EpicID)
	if err := rt.moveLinear(ctx, action.IssueID, "Done", execCtx.Persona, comment); err != nil {
		return epicDispatchedRun{}, fmt.Errorf("rollup feature %s to Done: %w", action.IssueID, err)
	}
	*trace = append(*trace, "rollup:feature-done:"+action.IssueID)
	return epicDispatchedRun{
		IssueID: action.IssueID,
		Kind:    action.Kind,
		State:   "Done",
	}, nil
}

func completeRootEpicContainer(
	ctx hatchet.Context,
	rt devFlowRuntime,
	lin epicLinearClient,
	execCtx epicExecutionContext,
	action epic.ReconcileAction,
	trace *[]string,
) (epicDispatchedRun, error) {
	marker := epic.DoneMarker(execCtx.EpicID)
	exists, err := hasExistingCommentWithMarker(ctx, lin, action.IssueID, marker)
	if err != nil {
		return epicDispatchedRun{}, fmt.Errorf("list comments on %s: %w", action.IssueID, err)
	}
	if !exists {
		rollup := epic.FormatCompletionRollupMarkdown(execCtx.EpicID, execCtx.Subtree)
		if _, err := lin.CreateComment(ctx, linear.CommentInput{
			IssueID:      action.IssueID,
			Body:         rollup,
			CreateAsUser: execCtx.Persona,
		}); err != nil {
			return epicDispatchedRun{}, fmt.Errorf("post completion rollup on %s: %w", action.IssueID, err)
		}
		*trace = append(*trace, "complete:rollup-commented:"+action.IssueID)
	} else {
		*trace = append(*trace, "complete:rollup-comment-exists:"+action.IssueID)
	}
	if err := rt.moveLinear(ctx, action.IssueID, "Done", "", ""); err != nil {
		return epicDispatchedRun{}, fmt.Errorf("move epic %s to Done: %w", action.IssueID, err)
	}
	*trace = append(*trace, "complete:epic-done:"+action.IssueID)
	return epicDispatchedRun{
		IssueID: action.IssueID,
		Kind:    action.Kind,
		State:   "Done",
	}, nil
}

func hasExistingCommentWithMarker(
	ctx context.Context,
	lin epicLinearClient,
	issueID, marker string,
) (bool, error) {
	if strings.TrimSpace(marker) == "" {
		return false, nil
	}
	comments, err := lin.ListIssueComments(ctx, issueID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(comments, func(c linear.Comment) bool {
		return strings.Contains(c.Body, marker)
	}), nil
}

func resolveEpicProjectConfig(
	rt devFlowRuntime,
	explicitProject string,
	rootIssue linear.Issue,
	repo string,
) (string, linear.ProjectConfig, bool) {
	if trimmed := strings.TrimSpace(explicitProject); trimmed != "" {
		if canonical, cfg, ok := lookupFeedbackProject(rt.projects, trimmed); ok {
			return canonical, cfg, true
		}
	}
	if rootIssue.Project != nil && strings.TrimSpace(rootIssue.Project.Name) != "" {
		rawProj := strings.TrimSpace(rootIssue.Project.Name)
		if canonical, cfg, ok := lookupFeedbackProject(rt.projects, rawProj); ok {
			return canonical, cfg, true
		}
		if name, cfg, ok := rt.lookupProjectForRepo(repo); ok {
			return name, cfg, true
		}
		return rawProj, linear.ProjectConfig{}, false
	}
	if name, cfg, ok := rt.lookupProjectForRepo(repo); ok {
		return name, cfg, true
	}
	return strings.TrimSpace(explicitProject), linear.ProjectConfig{}, false
}

func buildProjectTriggerTemplate(
	repoFallback string,
	projCfg linear.ProjectConfig,
	hasProjCfg bool,
) linear.TriggerPayload {
	if !hasProjCfg {
		return linear.TriggerPayload{
			Repo:         strings.TrimSpace(repoFallback),
			BaseBranch:   "main",
			WaitForHuman: true,
		}
	}
	ui := projCfg.UIDesign
	ui.MobbinCollections = slices.Clone(projCfg.UIDesign.MobbinCollections)
	return linear.TriggerPayload{
		GitProvider:    projCfg.GitProvider,
		GitRemote:      projCfg.GitRemote,
		VMGitRemote:    projCfg.VMGitRemote,
		Repo:           cmp.Or(strings.TrimSpace(projCfg.Repo), strings.TrimSpace(repoFallback)),
		BaseBranch:     cmp.Or(strings.TrimSpace(projCfg.BaseBranch), "main"),
		BotUsername:    projCfg.BotUsername,
		GitAuthorName:  projCfg.GitAuthor.Name,
		GitAuthorEmail: projCfg.GitAuthor.Email,
		WaitForHuman:   true,
		Models:         maps.Clone(projCfg.Models),
		CodeRunner:     projCfg.CodeRunner,
		CIMode:         projCfg.CIMode,
		SetupCommand:   projCfg.SetupCommand,
		VerifyCommand:  projCfg.VerifyCommand,
		DeveloperDir:   projCfg.DeveloperDir,
		Dockerfile:     projCfg.Dockerfile,
		StagingCD:      projCfg.StagingCD,
		UIDesign:       ui,
	}
}

func mergeEpicTriggerTemplate(
	in linear.TriggerPayload,
	projCfg linear.ProjectConfig,
	hasProjCfg bool,
) linear.TriggerPayload {
	base := buildProjectTriggerTemplate(in.Repo, projCfg, hasProjCfg)
	out := in
	out.GitProvider = cmp.Or(strings.TrimSpace(in.GitProvider), base.GitProvider)
	out.GitRemote = cmp.Or(strings.TrimSpace(in.GitRemote), base.GitRemote)
	out.VMGitRemote = cmp.Or(strings.TrimSpace(in.VMGitRemote), base.VMGitRemote)
	out.Repo = cmp.Or(strings.TrimSpace(in.Repo), base.Repo)
	out.BaseBranch = cmp.Or(strings.TrimSpace(in.BaseBranch), base.BaseBranch, "main")
	out.BotUsername = cmp.Or(strings.TrimSpace(in.BotUsername), base.BotUsername)
	out.GitAuthorName = cmp.Or(strings.TrimSpace(in.GitAuthorName), base.GitAuthorName)
	out.GitAuthorEmail = cmp.Or(strings.TrimSpace(in.GitAuthorEmail), base.GitAuthorEmail)
	out.CodeRunner = cmp.Or(strings.TrimSpace(in.CodeRunner), base.CodeRunner)
	out.CIMode = cmp.Or(strings.TrimSpace(in.CIMode), base.CIMode)
	out.SetupCommand = cmp.Or(strings.TrimSpace(in.SetupCommand), base.SetupCommand)
	out.VerifyCommand = cmp.Or(strings.TrimSpace(in.VerifyCommand), base.VerifyCommand)
	out.DeveloperDir = cmp.Or(strings.TrimSpace(in.DeveloperDir), base.DeveloperDir)
	out.Dockerfile = cmp.Or(strings.TrimSpace(in.Dockerfile), base.Dockerfile)
	out.StagingCD = in.StagingCD || base.StagingCD

	if len(base.Models) > 0 || len(in.Models) > 0 {
		mergedModels := make(map[string]string, len(base.Models)+len(in.Models))
		maps.Copy(mergedModels, base.Models)
		maps.Copy(mergedModels, in.Models)
		out.Models = mergedModels
	}
	if hasExplicitUIDesign(in.UIDesign) {
		out.UIDesign = in.UIDesign
		out.UIDesign.MobbinCollections = slices.Clone(in.UIDesign.MobbinCollections)
	} else {
		out.UIDesign = base.UIDesign
	}
	return out
}

func buildEpicLeafTriggerPayload(
	template linear.TriggerPayload,
	leaf epic.IssueNode,
	action epic.ReconcileAction,
	isBugFlow bool,
) linear.TriggerPayload {
	out := template
	out.IssueID = cmp.Or(strings.TrimSpace(action.IssueID), strings.TrimSpace(leaf.Identifier))
	out.Title = cmp.Or(strings.TrimSpace(leaf.Title), strings.TrimSpace(action.Title))
	out.BaseBranch = cmp.Or(strings.TrimSpace(template.BaseBranch), "main")
	if len(template.Models) > 0 {
		out.Models = maps.Clone(template.Models)
	}
	out.UIDesign.MobbinCollections = slices.Clone(template.UIDesign.MobbinCollections)
	if isBugFlow {
		if template.AutoMerge != nil {
			v := *template.AutoMerge
			out.AutoMerge = &v
		} else {
			out.AutoMerge = new(true)
		}
	} else if template.AutoMerge != nil {
		v := *template.AutoMerge
		out.AutoMerge = &v
	}
	return out
}

func isActiveEpicRoot(issue linear.Issue) bool {
	return strings.EqualFold(strings.TrimSpace(issue.State.Name), "In Progress")
}

// maybeTriggerEpicReconcileAfterDone fires best-effort epic-reconcile runs for any active
// governing Container (Epic or Feature) or outbound blocked Epic child when an issue finishes.
func maybeTriggerEpicReconcileAfterDone(
	ctx hatchet.Context,
	rt devFlowRuntime,
	issueID, repo, trigger string,
) {
	cleanID := strings.TrimSpace(issueID)
	if cleanID == "" || rt.linear == nil || rt.triggerEpicReconcile == nil {
		return
	}
	resolver, ok := rt.linear.(epicRootResolverClient)
	if !ok {
		return
	}

	targets := collectCompletedIssueEpicTargets(ctx, rt, resolver, cleanID, repo, trigger)
	for _, key := range slices.Sorted(maps.Keys(targets)) {
		payload := targets[key]
		runID, err := rt.triggerEpicReconcile(ctx, payload)
		if err != nil {
			safeLog(ctx, fmt.Sprintf("[epic] trigger epic-reconcile for %s (%s) failed (non-fatal): %v", payload.EpicID, payload.Trigger, err))
			continue
		}
		safeLog(ctx, fmt.Sprintf("[epic] triggered epic-reconcile for %s (trigger=%s, run=%s)", payload.EpicID, payload.Trigger, runID))
	}
}

func collectCompletedIssueEpicTargets(
	ctx hatchet.Context,
	rt devFlowRuntime,
	resolver epicRootResolverClient,
	issueID, repo, trigger string,
) map[string]linear.EpicReconcilePayload {
	targets := make(map[string]linear.EpicReconcilePayload)
	recordRoot := func(root linear.Issue, blockedID string) {
		if !isActiveEpicRoot(root) {
			return
		}
		rootID := cmp.Or(strings.TrimSpace(root.Identifier), strings.TrimSpace(root.ID))
		if rootID == "" {
			return
		}
		key := strings.ToUpper(rootID)
		existing, exists := targets[key]
		if !exists {
			projectName, _, _ := resolveEpicProjectConfig(rt, "", root, repo)
			existing = linear.EpicReconcilePayload{
				EpicID:  rootID,
				Trigger: trigger,
				Project: projectName,
				Repo:    strings.TrimSpace(repo),
			}
		}
		if trimmedBlocked := strings.TrimSpace(blockedID); trimmedBlocked != "" {
			if !slices.ContainsFunc(existing.BlockedIDs, func(s string) bool { return strings.EqualFold(s, trimmedBlocked) }) {
				existing.BlockedIDs = append(existing.BlockedIDs, trimmedBlocked)
			}
		}
		targets[key] = existing
	}

	if ownRoot, err := resolver.ResolveEpicRoot(ctx, issueID); err != nil {
		safeLog(ctx, fmt.Sprintf("[epic] resolve governing epic root for %s failed (non-fatal): %v", issueID, err))
	} else if ownRoot != nil {
		recordRoot(*ownRoot, "")
	}

	iss, err := rt.linear.GetIssue(ctx, issueID)
	if err != nil {
		safeLog(ctx, fmt.Sprintf("[epic] inspect outbound blocks for %s failed (non-fatal): %v", issueID, err))
		return targets
	}
	for _, blocked := range iss.Blocks {
		targetID := cmp.Or(strings.TrimSpace(blocked.Identifier), strings.TrimSpace(blocked.ID))
		if targetID == "" {
			continue
		}
		recordBlockedTargetEpicRoot(ctx, rt, resolver, targetID, recordRoot)
	}
	return targets
}

func recordBlockedTargetEpicRoot(
	ctx hatchet.Context,
	rt devFlowRuntime,
	resolver epicRootResolverClient,
	targetID string,
	recordRoot func(root linear.Issue, blockedID string),
) {
	targetRoot, err := resolver.ResolveEpicRoot(ctx, targetID)
	if err != nil {
		safeLog(ctx, fmt.Sprintf("[epic] resolve epic root for blocked issue %s failed (non-fatal): %v", targetID, err))
		return
	}
	if targetRoot != nil {
		recordRoot(*targetRoot, targetID)
		return
	}
	targetIssue, getErr := rt.linear.GetIssue(ctx, targetID)
	if getErr == nil && targetIssue.IsContainer() {
		recordRoot(targetIssue, targetID)
	}
}

// maybeTriggerEpicBugVerification fires an immediate SkipExplore:true exploratory-flow verification
// pass when bug-flow concludes an issue belonging to an active In Progress Epic Container.
func maybeTriggerEpicBugVerification(
	ctx hatchet.Context,
	rt devFlowRuntime,
	issueID, repo string,
) {
	cleanID := strings.TrimSpace(issueID)
	if cleanID == "" || rt.linear == nil || rt.triggerExploratoryFlow == nil {
		return
	}
	resolver, ok := rt.linear.(epicRootResolverClient)
	if !ok {
		return
	}
	root, err := resolver.ResolveEpicRoot(ctx, cleanID)
	if err != nil {
		safeLog(ctx, fmt.Sprintf("[epic] resolve epic root for bug %s failed (non-fatal): %v", cleanID, err))
		return
	}
	if root == nil || !isActiveEpicRoot(*root) {
		return
	}
	projectName, _, _ := resolveEpicProjectConfig(rt, "", *root, repo)
	if strings.TrimSpace(projectName) == "" {
		safeLog(ctx, fmt.Sprintf("[epic] skip immediate bug verification for %s: project not found for repo %q", cleanID, repo))
		return
	}
	runID, err := rt.triggerExploratoryFlow(ctx, exploratoryFlowInput{
		Projects:    []string{projectName},
		SkipExplore: true,
	})
	if err != nil {
		safeLog(ctx, fmt.Sprintf("[epic] trigger exploratory-flow verification for %s (%s) failed (non-fatal): %v", cleanID, projectName, err))
		return
	}
	rootID := cmp.Or(strings.TrimSpace(root.Identifier), strings.TrimSpace(root.ID))
	safeLog(ctx, fmt.Sprintf("[epic] triggered exploratory-flow verification for Epic bug %s (epic=%s, project=%s, run=%s)", cleanID, rootID, projectName, runID))
}
