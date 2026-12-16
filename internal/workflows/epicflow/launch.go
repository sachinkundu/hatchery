package epicflow

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/epic"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
)

const (
	epicLaunchWorkflowName = "epic-launch"

	epicLaunchConcurrencyExpr    = "has(input.issue_id) && input.issue_id != '' ? input.issue_id : 'default-epic'"
	epicReconcileConcurrencyExpr = "has(input.epic_id) && input.epic_id != '' ? input.epic_id : 'default-epic'"

	epicPlannerPersona    = "Hatchery Epic Planner"
	epicReconcilerPersona = "Hatchery Epic Reconciler"
)

type epicLinearClient interface {
	workflowrt.LinearClient
	GetEpicSubtree(ctx context.Context, rootIDOrIdentifier string) (linear.EpicSubtree, error)
	ResolveEpicRoot(ctx context.Context, issueIDOrIdentifier string) (*linear.Issue, error)
	CreateIssueRelation(ctx context.Context, issueID, relatedIssueID, relationType string) error
	CreateComment(ctx context.Context, input linear.CommentInput) (linear.Comment, error)
	GetIssueContext(ctx context.Context, idOrIdentifier string) (linear.IssueContext, error)
}

var (
	_ epicLinearClient                  = (*linear.Client)(nil)
	_ workflowrt.EpicRootResolverClient = (*linear.Client)(nil)
)

type epicDispatchedRun struct {
	IssueID  string                   `json:"issue_id"`
	Kind     epic.ReconcileActionKind `json:"kind"`
	Workflow string                   `json:"workflow,omitempty"`
	RunID    string                   `json:"run_id,omitempty"`
	State    string                   `json:"state,omitempty"`
}

type epicLaunchState struct {
	EpicID           string                `json:"epic_id"`
	Title            string                `json:"title,omitempty"`
	InitialEpicState string                `json:"initial_epic_state,omitempty"`
	Project          string                `json:"project,omitempty"`
	Repo             string                `json:"repo,omitempty"`
	BaseBranch       string                `json:"base_branch,omitempty"`
	HeadSHA          string                `json:"head_sha,omitempty"`
	RootfsImage      string                `json:"rootfs_image,omitempty"`
	WorkspaceJobID   string                `json:"workspace_job_id,omitempty"`
	PlannerModel     string                `json:"planner_model,omitempty"`
	TriggerTemplate  linear.TriggerPayload `json:"trigger_template,omitzero"`
	Plan             epic.ExecutionPlan    `json:"plan,omitzero"`
	ShortCircuited   bool                  `json:"short_circuited,omitempty"`
	CycleBlocked     bool                  `json:"cycle_blocked,omitempty"`
	Paused           bool                  `json:"paused,omitempty"`
	PauseReason      string                `json:"pause_reason,omitempty"`
	FinalState       string                `json:"final_state,omitempty"`
	Summary          string                `json:"summary,omitempty"`
	RelationsCreated int                   `json:"relations_created,omitempty"`
	PlanCommented    bool                  `json:"plan_commented,omitempty"`
	Dispatched       []epicDispatchedRun   `json:"dispatched,omitempty"`
	Trace            []string              `json:"trace,omitempty"`
}

func epicLaunchConcurrency() hatchet.Concurrency {
	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	return hatchet.Concurrency{
		Expression:    epicLaunchConcurrencyExpr,
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	}
}

type Flow struct {
	workflowrt.BaseFlow
}

func New(rt workflowrt.Runtime, opts ...workflowrt.BaseFlowOption) Flow {
	return Flow{BaseFlow: workflowrt.NewBaseFlow(rt, opts...)}
}

func RegisterLaunch(client *hatchet.Client, rt workflowrt.Runtime) hatchet.WorkflowBase {
	return New(rt).RegisterLaunch(client)
}

func (f Flow) RegisterLaunch(client *hatchet.Client) hatchet.WorkflowBase {
	rt := f.Runtime
	wf := client.NewWorkflow(
		epicLaunchWorkflowName,
		hatchet.WithWorkflowConcurrency(epicLaunchConcurrency()),
	)

	planTask := wf.NewDurableTask("plan-epic-dag", func(ctx hatchet.DurableContext, in linear.TriggerPayload) (epicLaunchState, error) {
		return handlePlanEpicDAG(ctx, in, rt)
	}, f.SandboxTaskOpts()...)

	wf.NewDurableTask("sync-and-dispatch", func(ctx hatchet.DurableContext, in linear.TriggerPayload) (epicLaunchState, error) {
		return handleSyncAndDispatchEpic(ctx, in, planTask, rt)
	}, f.SandboxTaskOpts(planTask)...)

	return wf
}

func requireEpicLinearClient(rt workflowrt.Runtime, stage string) (epicLinearClient, error) {
	if rt.Linear == nil {
		return nil, fmt.Errorf("%s: linear client is not configured", stage)
	}
	lin, ok := rt.Linear.(epicLinearClient)
	if !ok {
		return nil, fmt.Errorf("%s: linear client does not support epic operations", stage)
	}
	return lin, nil
}

func handlePlanEpicDAG(
	ctx hatchet.Context,
	in linear.TriggerPayload,
	rt workflowrt.Runtime,
) (epicLaunchState, error) {
	issueID := strings.TrimSpace(in.IssueID)
	if issueID == "" {
		return epicLaunchState{}, errors.New("plan-epic-dag: issue_id is required")
	}
	lin, err := requireEpicLinearClient(rt, "plan-epic-dag")
	if err != nil {
		return epicLaunchState{}, err
	}

	linSubtree, err := lin.GetEpicSubtree(ctx, issueID)
	if err != nil {
		return epicLaunchState{}, fmt.Errorf("plan-epic-dag: fetch epic subtree %s: %w", issueID, err)
	}
	subtree := toEpicSubtree(linSubtree)
	epicID := cmp.Or(subtree.RootID, strings.ToUpper(issueID))
	rootNode := subtree.Nodes[epicID]

	projectName, projCfg, hasProjCfg := workflowrt.ResolveEpicProjectConfig(rt, "", linSubtree.Root.Issue, in.Repo)
	trigTemplate := mergeEpicTriggerTemplate(in, projCfg, hasProjCfg)
	baseBranch := cmp.Or(strings.TrimSpace(trigTemplate.BaseBranch), "main")
	trigTemplate.BaseBranch = baseBranch

	state := epicLaunchState{
		EpicID:           epicID,
		Title:            cmp.Or(rootNode.Title, strings.TrimSpace(in.Title)),
		InitialEpicState: rootNode.StateName,
		Project:          projectName,
		Repo:             trigTemplate.Repo,
		BaseBranch:       baseBranch,
		TriggerTemplate:  trigTemplate,
	}

	if _, preErr := epic.BuildExecutionPlan(subtree, epic.PlannerOutput{}); preErr != nil {
		if cycleErr, ok := errors.AsType[*epic.HumanCycleError](preErr); ok {
			return escalateEpicHumanCycle(ctx, rt, state, cycleErr)
		}
		return state, fmt.Errorf("plan-epic-dag: validate human relations: %w", preErr)
	}

	if rt.Sandbox == nil {
		return state, errors.New("plan-epic-dag: sandbox runner is not configured")
	}

	resolvedModel, err := resolveEpicPlannerModel(rt, projectName, projCfg, trigTemplate)
	if err != nil {
		return state, fmt.Errorf("plan-epic-dag: resolve model: %w", err)
	}
	state.PlannerModel = resolvedModel.ID

	if err := prepareEpicPlanningWorkspace(ctx, rt, lin, linSubtree, &state); err != nil {
		return state, err
	}

	plannerOut, err := executeIsolatedEpicPlannerStep(ctx, rt, resolvedModel, subtree, &state)
	if err != nil {
		return state, err
	}

	execPlan, err := epic.BuildExecutionPlan(subtree, plannerOut)
	if err != nil {
		if cycleErr, ok := errors.AsType[*epic.HumanCycleError](err); ok {
			return escalateEpicHumanCycle(ctx, rt, state, cycleErr)
		}
		return state, fmt.Errorf("plan-epic-dag: build execution plan: %w", err)
	}
	state.Plan = execPlan
	state.Summary = execPlan.Summary
	state.Trace = append(state.Trace, "plan:built")
	return state, nil
}

func escalateEpicHumanCycle(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	state epicLaunchState,
	cycleErr *epic.HumanCycleError,
) (epicLaunchState, error) {
	report := epic.FormatCycleReportMarkdown(state.EpicID, cycleErr)
	if err := rt.MoveLinear(ctx, state.EpicID, "Needs Human", epicPlannerPersona, report); err != nil {
		return state, fmt.Errorf("plan-epic-dag: escalate cycle on %s to Needs Human: %w", state.EpicID, err)
	}
	state.ShortCircuited = true
	state.CycleBlocked = true
	state.FinalState = "Needs Human"
	state.Summary = cycleErr.Error()
	state.Trace = append(state.Trace, "plan:human-cycle-blocked", "linear:Needs Human")
	return state, nil
}

func resolveEpicPlannerModel(
	rt workflowrt.Runtime,
	projectName string,
	projCfg linear.ProjectConfig,
	trig linear.TriggerPayload,
) (models.ResolvedModel, error) {
	var override string
	if len(trig.Models) > 0 {
		override = strings.TrimSpace(trig.Models[models.RoleEpicPlanner])
	}
	return rt.ResolveSingleRoleModel(projectName, projCfg.Models, models.RoleEpicPlanner, override)
}

func prepareEpicPlanningWorkspace(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	lin epicLinearClient,
	linSubtree linear.EpicSubtree,
	state *epicLaunchState,
) error {
	cloneURL, err := resolveEpicFirecrackerCloneURL(state.EpicID, state.TriggerTemplate)
	if err != nil {
		return fmt.Errorf("plan-epic-dag: %w", err)
	}
	gitCred := gitCredentialForProvider(state.TriggerTemplate.GitProvider)
	checkoutRes, err := rt.Sandbox.RunStep(ctx, "epic-checkout", 1, microvm.Request{
		Command:     buildEpicCheckoutCommand(cloneURL, state.BaseBranch),
		Credentials: []string{gitCred},
	})
	if err != nil {
		return fmt.Errorf("plan-epic-dag: clone %s (%s): %w", state.Repo, state.BaseBranch, err)
	}
	state.WorkspaceJobID = checkoutRes.ID
	if sha := workflowrt.ParseHeadSHA(checkoutRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "plan:checkout")

	isMacOS := strings.EqualFold(strings.TrimSpace(state.TriggerTemplate.CodeRunner), "macos")
	if !isMacOS && strings.TrimSpace(state.TriggerTemplate.Dockerfile) != "" {
		img, imgErr := rt.EnsureProjectImage(ctx, state.WorkspaceJobID, state.Repo, state.TriggerTemplate.Dockerfile)
		if imgErr != nil {
			return fmt.Errorf("plan-epic-dag: ensure rootfs image for %s: %w", state.Repo, imgErr)
		}
		state.RootfsImage = img
	}

	contextFiles := buildEpicSubtreeContextFiles(ctx, lin, linSubtree)
	if len(contextFiles) == 0 {
		return nil
	}
	rawTarGz, err := workflowrt.PackLinearContextBundleBytes(contextFiles)
	if err != nil {
		return fmt.Errorf("plan-epic-dag: pack subtree context bundle: %w", err)
	}
	rawB64 := base64.StdEncoding.EncodeToString(rawTarGz)
	if err := materializeEpicContextInFirecracker(ctx, rt, state, rawB64); err != nil {
		return fmt.Errorf("plan-epic-dag: %w", err)
	}
	state.Trace = append(state.Trace, "plan:context-materialized")
	return nil
}

func materializeEpicContextInFirecracker(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	state *epicLaunchState,
	rawB64 string,
) error {
	return materializeEpicContextInFirecrackerChunked(ctx, rt, state, rawB64, workflowrt.MaxMaterializeDesignChunkB64Bytes)
}

func materializeEpicContextInFirecrackerChunked(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	state *epicLaunchState,
	rawB64 string,
	chunkBytes int,
) error {
	if chunkBytes <= 0 {
		chunkBytes = workflowrt.MaxMaterializeDesignChunkB64Bytes
	}
	if len(rawB64) <= chunkBytes {
		res, err := rt.Sandbox.RunStep(ctx, "materialize-epic-context", 1, microvm.Request{
			Command:    workflowrt.BuildMaterializeLinearContextCommand(rawB64),
			ResumeFrom: state.WorkspaceJobID,
			Image:      state.RootfsImage,
		})
		if err != nil {
			return fmt.Errorf("materialize-epic-context: %w", err)
		}
		if res.ID != "" {
			state.WorkspaceJobID = res.ID
		}
		return nil
	}

	chunks := workflowrt.SplitMaterializeDesignChunks(rawB64, chunkBytes)
	for i := range chunks {
		res, err := rt.Sandbox.RunStep(ctx, "materialize-epic-context", i+1, microvm.Request{
			Command:    workflowrt.MaterializeLinearContextChunkCommand(chunks, i),
			ResumeFrom: state.WorkspaceJobID,
			Image:      state.RootfsImage,
		})
		if err != nil {
			return fmt.Errorf("materialize-epic-context chunk %d/%d: %w", i+1, len(chunks), err)
		}
		if res.ID != "" {
			state.WorkspaceJobID = res.ID
		}
	}
	return nil
}

func executeIsolatedEpicPlannerStep(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	resolvedModel models.ResolvedModel,
	subtree epic.Subtree,
	state *epicLaunchState,
) (epic.PlannerOutput, error) {
	rootNode := subtree.Nodes[subtree.RootID]
	projDelta, err := rt.LoadRepoProjectDeltaForRemote(
		ctx,
		state.TriggerTemplate.GitProvider,
		state.TriggerTemplate.GitRemote,
		state.Repo,
		state.BaseBranch,
	)
	if err != nil {
		return epic.PlannerOutput{}, fmt.Errorf("plan-epic-dag: load repo .hatchery/ delta: %w", err)
	}
	platform := resolveEpicPlatform(state.TriggerTemplate)
	promptText, err := rt.RenderStagePrompt(
		prompts.EpicPlanner,
		prompts.EpicPlannerData{
			EpicID:          state.EpicID,
			EpicTitle:       cmp.Or(rootNode.Title, state.Title),
			EpicDescription: rootNode.Description,
			Repo:            state.Repo,
			BaseBranch:      state.BaseBranch,
			SubtreeSummary:  epic.FormatSubtreeSummary(subtree),
			ContextDir:      microvm.GuestScratchDir + "/" + microvm.ScratchSubpathLinear,
		},
		platform,
		projDelta,
	)
	if err != nil {
		return epic.PlannerOutput{}, fmt.Errorf("plan-epic-dag: %w", err)
	}

	planRT := rt.WithProjectImage(state.RootfsImage)
	res, out, err := workflowrt.RunExploratoryAgyStep(ctx, planRT, workflowrt.AgyStepSpec{
		Workflow:    epicLaunchWorkflowName,
		Stage:       "plan-epic-dag",
		Cycle:       1,
		Model:       workflowrt.FormatExecutionModel(resolvedModel),
		Mode:        workflowrt.AgyModePlan,
		Credentials: nil,
		PromptName:  prompts.EpicPlanner,
		Prompt:      promptText,
		JSONSchema:  prompts.EpicPlanSchema,
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.RootfsImage,
		IssueID:     state.EpicID,
		Repo:        state.Repo,
	})
	if res.ID != "" {
		state.WorkspaceJobID = res.ID
	}
	if err != nil {
		return epic.PlannerOutput{}, fmt.Errorf("plan-epic-dag: %w", err)
	}
	parsed, err := parseAgyEpicPlannerOutput(out)
	if err != nil {
		return epic.PlannerOutput{}, fmt.Errorf("plan-epic-dag: %w", err)
	}
	return parsed, nil
}

func parseAgyEpicPlannerOutput(out workflowrt.AgyJSONOutput) (epic.PlannerOutput, error) {
	trimmed := strings.TrimSpace(string(out.StructuredOutput))
	if trimmed != "" && trimmed != "null" {
		if parsed, err := epic.ParsePlannerOutput(out.StructuredOutput); err == nil {
			return parsed, nil
		}
	}
	return epic.ParsePlannerOutput([]byte(out.Response))
}

func resolveEpicPlatform(trig linear.TriggerPayload) string {
	cfg := linear.ProjectConfig{
		Platform:   trig.Platform,
		CodeRunner: trig.CodeRunner,
		UIDesign:   trig.UIDesign,
	}
	return cfg.EffectivePlatform()
}

func resolveEpicFirecrackerCloneURL(epicID string, trig linear.TriggerPayload) (string, error) {
	if vmRemote := strings.TrimSpace(trig.VMGitRemote); vmRemote != "" {
		return vmRemote, nil
	}
	if remote := strings.TrimSpace(trig.GitRemote); remote != "" {
		return remote, nil
	}
	return "", fmt.Errorf("epic %s requires vm_git_remote or git_remote", epicID)
}

func gitCredentialForProvider(gitProvider string) string {
	if strings.EqualFold(strings.TrimSpace(gitProvider), "github") {
		return microvm.CredentialGitHub
	}
	return microvm.CredentialForgejo
}

func buildEpicCheckoutCommand(cloneURL, baseBranch string) string {
	branch := cmp.Or(strings.TrimSpace(baseBranch), "main")
	return strings.Join([]string{
		"set -eu",
		fmt.Sprintf("git clone --branch %s %s .", workflowrt.ShellQuote(branch), workflowrt.ShellQuote(cloneURL)),
		"git config --unset-all http.extraheader >/dev/null 2>&1 || true",
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}, "\n")
}

func toEpicSubtree(linSub linear.EpicSubtree) epic.Subtree {
	rootKey := cmp.Or(
		strings.ToUpper(strings.TrimSpace(linSub.Root.Issue.Identifier)),
		strings.ToUpper(strings.TrimSpace(linSub.Root.Issue.ID)),
	)
	if rootKey == "" && len(linSub.Order) > 0 {
		rootKey = strings.ToUpper(strings.TrimSpace(linSub.Order[0]))
	}

	nodes := make(map[string]epic.IssueNode, max(len(linSub.Nodes), 1))
	for mapKey, lnNode := range linSub.Nodes {
		converted := toEpicIssueNode(mapKey, lnNode, rootKey)
		if converted.Identifier != "" {
			nodes[converted.Identifier] = converted
		}
	}
	if rootKey != "" {
		if _, exists := nodes[rootKey]; !exists {
			nodes[rootKey] = toEpicIssueNode(rootKey, linSub.Root, rootKey)
		}
	}

	order := make([]string, 0, len(linSub.Order))
	for _, rawID := range linSub.Order {
		if cid := strings.ToUpper(strings.TrimSpace(rawID)); cid != "" {
			order = append(order, cid)
		}
	}
	return epic.Subtree{
		RootID: rootKey,
		Nodes:  nodes,
		Order:  order,
	}
}

func toEpicIssueNode(mapKey string, lnNode linear.EpicSubtreeNode, rootKey string) epic.IssueNode {
	id := cmp.Or(
		strings.ToUpper(strings.TrimSpace(lnNode.Issue.Identifier)),
		strings.ToUpper(strings.TrimSpace(mapKey)),
		strings.ToUpper(strings.TrimSpace(lnNode.Issue.ID)),
	)
	var labels []string
	for _, lbl := range lnNode.Issue.Labels {
		if name := strings.TrimSpace(lbl.Name); name != "" {
			labels = append(labels, name)
		}
	}
	var blockedBy []epic.BlockerRef
	for _, rel := range lnNode.BlockedBy {
		blockedBy = append(blockedBy, epic.BlockerRef{
			ID:         strings.TrimSpace(rel.ID),
			Identifier: strings.ToUpper(strings.TrimSpace(rel.Identifier)),
			Title:      strings.TrimSpace(rel.Title),
			StateName:  strings.TrimSpace(rel.State.Name),
			StateType:  strings.ToLower(strings.TrimSpace(rel.State.Type)),
		})
	}
	isContainer := id == rootKey || lnNode.ChildCount > 0 || len(lnNode.ChildIDs) > 0 || lnNode.Issue.IsContainer()
	return epic.IssueNode{
		ID:          strings.TrimSpace(lnNode.Issue.ID),
		Identifier:  id,
		Title:       strings.TrimSpace(lnNode.Issue.Title),
		Description: lnNode.Issue.Description,
		URL:         strings.TrimSpace(lnNode.Issue.URL),
		StateName:   strings.TrimSpace(lnNode.Issue.State.Name),
		StateType:   strings.ToLower(strings.TrimSpace(lnNode.Issue.State.Type)),
		Labels:      labels,
		ParentID:    strings.ToUpper(strings.TrimSpace(lnNode.ParentID)),
		ChildIDs:    slices.Clone(lnNode.ChildIDs),
		IsContainer: isContainer,
		BlockedBy:   blockedBy,
	}
}

func buildEpicSubtreeContextFiles(
	ctx context.Context,
	lin epicLinearClient,
	linSub linear.EpicSubtree,
) map[string][]byte {
	rootID := cmp.Or(
		strings.ToUpper(strings.TrimSpace(linSub.Root.Issue.Identifier)),
		strings.ToUpper(strings.TrimSpace(linSub.Root.Issue.ID)),
	)
	var rootComments []linear.Comment
	if rootID != "" && lin != nil {
		if ic, err := lin.GetIssueContext(ctx, rootID); err == nil && len(ic.Comments) > 0 {
			rootComments = ic.Comments
		}
	}

	keys := linSub.Order
	if len(keys) == 0 {
		keys = slices.Sorted(maps.Keys(linSub.Nodes))
	}
	files := make(map[string][]byte, min(len(keys), workflowrt.MaxLinearContextFiles))
	for _, rawKey := range keys {
		if len(files) >= workflowrt.MaxLinearContextFiles {
			break
		}
		lnNode, ok := lookupLinearSubtreeNode(linSub, rawKey, rootID)
		if !ok {
			continue
		}
		rel := linear.RelatedIssue{
			ID:         lnNode.Issue.ID,
			Identifier: cmp.Or(lnNode.Issue.Identifier, rawKey),
		}
		filename := workflowrt.LinearIssueContextFilename(rel)
		if filename == "" || !workflowrt.IsSafeLinearContextFilename(filename) {
			continue
		}
		var comments []linear.Comment
		if strings.EqualFold(cmp.Or(lnNode.Issue.Identifier, rawKey), rootID) {
			comments = rootComments
		}
		files[filename] = []byte(renderEpicNodeContextMarkdown(lnNode, rootID, comments))
	}
	return files
}

func lookupLinearSubtreeNode(linSub linear.EpicSubtree, key, rootID string) (linear.EpicSubtreeNode, bool) {
	if n, ok := linSub.Nodes[key]; ok {
		return n, true
	}
	upper := strings.ToUpper(strings.TrimSpace(key))
	if n, ok := linSub.Nodes[upper]; ok {
		return n, true
	}
	if upper != "" && upper == rootID {
		return linSub.Root, true
	}
	return linear.EpicSubtreeNode{}, false
}

func renderEpicNodeContextMarkdown(
	node linear.EpicSubtreeNode,
	rootID string,
	comments []linear.Comment,
) string {
	id := cmp.Or(strings.TrimSpace(node.Issue.Identifier), strings.TrimSpace(node.Issue.ID))
	title := strings.TrimSpace(node.Issue.Title)

	var b strings.Builder
	if title != "" {
		fmt.Fprintf(&b, "# %s: %s\n\n", id, title)
	} else {
		fmt.Fprintf(&b, "# %s\n\n", id)
	}
	fmt.Fprintf(&b, "- **Role in Subtree:** %s\n", describeLinearSubtreeNodeRole(node, rootID))
	if state := strings.TrimSpace(node.Issue.State.Name); state != "" {
		fmt.Fprintf(&b, "- **State:** %s\n", state)
	}
	if parent := strings.TrimSpace(node.ParentID); parent != "" {
		fmt.Fprintf(&b, "- **Parent:** %s\n", parent)
	}
	if len(node.ChildIDs) > 0 {
		fmt.Fprintf(&b, "- **Children:** %s\n", strings.Join(node.ChildIDs, ", "))
	}
	writeEpicNodeMetadataLines(&b, node)

	b.WriteString("\n## Description\n\n")
	if desc := strings.TrimSpace(node.Issue.Description); desc != "" {
		b.WriteString(desc)
		b.WriteByte('\n')
	} else {
		b.WriteString("_No description provided._\n")
	}

	if renderedComments := workflowrt.FormatLinearComments(comments, workflowrt.MaxIssueCommentsBytes); renderedComments != "" {
		b.WriteString("\n## Comments\n\n")
		b.WriteString(renderedComments)
		b.WriteByte('\n')
	}
	return workflowrt.TruncateText(b.String(), workflowrt.MaxRelatedIssueFileBytes)
}

func describeLinearSubtreeNodeRole(node linear.EpicSubtreeNode, rootID string) string {
	id := strings.ToUpper(cmp.Or(strings.TrimSpace(node.Issue.Identifier), strings.TrimSpace(node.Issue.ID)))
	if id != "" && id == rootID {
		return "Epic Root Container"
	}
	if node.ChildCount > 0 || len(node.ChildIDs) > 0 || node.Issue.IsContainer() {
		return "Feature Container"
	}
	if node.Issue.HasLabel("bug") {
		return "Bug Leaf"
	}
	return "Leaf Slice"
}

func writeEpicNodeMetadataLines(b *strings.Builder, node linear.EpicSubtreeNode) {
	if len(node.Issue.Labels) > 0 {
		names := make([]string, 0, len(node.Issue.Labels))
		for _, lbl := range node.Issue.Labels {
			if name := strings.TrimSpace(lbl.Name); name != "" {
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			fmt.Fprintf(b, "- **Labels:** %s\n", strings.Join(names, ", "))
		}
	}
	if blockers := formatRelatedIssueIDList(node.BlockedBy); blockers != "" {
		fmt.Fprintf(b, "- **Blocked By:** %s\n", blockers)
	}
	if blocks := formatRelatedIssueIDList(node.Blocks); blocks != "" {
		fmt.Fprintf(b, "- **Blocks:** %s\n", blocks)
	}
	if u := strings.TrimSpace(node.Issue.URL); u != "" {
		fmt.Fprintf(b, "- **URL:** %s\n", u)
	}
}

func formatRelatedIssueIDList(items []linear.RelatedIssue) string {
	if len(items) == 0 {
		return ""
	}
	ids := make([]string, 0, len(items))
	for _, rel := range items {
		id := cmp.Or(strings.TrimSpace(rel.Identifier), strings.TrimSpace(rel.ID))
		if id == "" {
			continue
		}
		if st := strings.TrimSpace(rel.State.Name); st != "" {
			ids = append(ids, fmt.Sprintf("%s (%s)", id, st))
		} else {
			ids = append(ids, id)
		}
	}
	return strings.Join(ids, ", ")
}
