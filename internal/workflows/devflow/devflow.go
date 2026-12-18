package devflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/cockpit"
	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
	"hatchery/internal/trajectory"
	"hatchery/internal/workflowrt"
)

func archiveChangeConcurrency() *hatchet.Concurrency {
	one := int32(1)
	roundRobin := hatchet.GroupRoundRobin
	return &hatchet.Concurrency{
		Expression:    workflowrt.BugFlowRepoConcurrencyExpr,
		MaxRuns:       &one,
		LimitStrategy: &roundRobin,
	}
}

func archiveChangeTaskOpts(parents ...*hatchet.Task) []hatchet.TaskOption {
	return append(workflowrt.SandboxTaskOpts(parents...), hatchet.WithConcurrency(archiveChangeConcurrency()))
}

type Flow struct {
	workflowrt.BaseFlow
}

func New(rt workflowrt.Runtime, opts ...workflowrt.BaseFlowOption) Flow {
	return Flow{BaseFlow: workflowrt.NewBaseFlow(rt, opts...)}
}

func Register(client *hatchet.Client, rt workflowrt.Runtime) hatchet.WorkflowBase {
	return New(rt).Register(client)
}

func (f Flow) Register(client *hatchet.Client) hatchet.WorkflowBase {
	wf, _ := f.buildDevFlow(client)
	return wf
}

func WrapResolvedDurableTask(
	rt workflowrt.Runtime,
	parent *hatchet.Task,
	fn func(hatchet.DurableContext, workflowrt.DevFlowInput, *hatchet.Task, workflowrt.Runtime) (workflowrt.DevFlowState, error),
) func(hatchet.DurableContext, workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
	return func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		state, stateErr := workflowrt.ReadParentState(ctx, parent)
		if stateErr == nil && state.ResolvedModels != (workflowrt.DevFlowModels{}) {
			in := raw.WithBaseDefaults()
			in.Models = state.ResolvedModels
			return fn(ctx, in, parent, rt.WithLinearFor(in.SkipLinear))
		}
		in, err := rt.ResolveDevFlowInput(raw, "")
		if err != nil {
			return workflowrt.DevFlowState{}, err
		}
		return fn(ctx, in, parent, rt.WithLinearFor(in.SkipLinear))
	}
}

func buildDevFlow(client *hatchet.Client, rt workflowrt.Runtime) (hatchet.WorkflowBase, []*hatchet.Task) {
	return New(rt).buildDevFlow(client)
}

func (f Flow) buildDevFlow(client *hatchet.Client) (hatchet.WorkflowBase, []*hatchet.Task) {
	rt := f.Runtime
	wf := client.NewWorkflow("dev-flow")

	intake := wf.NewTask("intake", func(ctx hatchet.Context, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handleIntake(ctx, raw, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts()...)

	proposeAndReview := wf.NewDurableTask("propose-and-review", WrapResolvedDurableTask(rt, intake, handleProposeAndReview), f.SandboxTaskOpts(intake)...)

	designAndReview := wf.NewDurableTask("design-and-review", WrapResolvedDurableTask(rt, proposeAndReview, handleDesignAndReview), f.SandboxTaskOpts(proposeAndReview)...)

	specsAndTasks := wf.NewDurableTask("specs-and-tasks", WrapResolvedDurableTask(rt, designAndReview, handleSpecsAndTasks), f.SandboxTaskOpts(designAndReview)...)

	planDemo := wf.NewDurableTask("plan-demo", func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handlePlanDemo(ctx, raw, specsAndTasks, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts(specsAndTasks)...)

	openWIPPR := wf.NewTask(workflowrt.DevFlowOpenWIPPRNode, func(ctx hatchet.Context, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handleOpenWIPPR(ctx, raw, planDemo, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts(planDemo)...)

	applyChange := wf.NewDurableTask("apply-change", WrapResolvedDurableTask(rt, openWIPPR, handleApplyChange), f.SandboxTaskOpts(openWIPPR)...)

	ciAndFix := wf.NewDurableTask("ci-and-fix", func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return Flow{BaseFlow: f.WithLinearFor(raw.SkipLinear)}.handleCIAndFix(ctx, raw, applyChange)
	}, f.SandboxTaskOpts(applyChange)...)

	codeReview := wf.NewDurableTask("code-review", WrapResolvedDurableTask(rt, ciAndFix, handleCodeReview), f.SandboxTaskOpts(ciAndFix)...)

	prReview := wf.NewDurableTask("pr-review", func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handlePRReview(ctx, raw, codeReview, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts(codeReview)...)

	archiveChange := wf.NewDurableTask("archive-change", func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handleArchiveChange(ctx, raw, prReview, rt.WithLinearFor(raw.SkipLinear))
	}, archiveChangeTaskOpts(prReview)...)

	conclude := wf.NewDurableTask("conclude", func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return HandleConclude(ctx, raw, archiveChange, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts(archiveChange)...)

	return wf, []*hatchet.Task{
		intake,
		proposeAndReview,
		designAndReview,
		specsAndTasks,
		planDemo,
		openWIPPR,
		applyChange,
		ciAndFix,
		codeReview,
		prReview,
		archiveChange,
		conclude,
	}
}

var devFlowStageOrder = []string{
	"intake",
	"propose-and-review",
	"design-and-review",
	"specs-and-tasks",
	"plan-demo",
	workflowrt.DevFlowOpenWIPPRNode,
	"apply-change",
	"ci-and-fix",
	"code-review",
	"pr-review",
	"archive-change",
	"conclude",
}

func devFlowStageIndex(stage string) (int, bool) {
	norm := strings.ToLower(strings.TrimSpace(stage))
	if norm == "" {
		return -1, false
	}
	idx := slices.Index(devFlowStageOrder, norm)
	return idx, idx >= 0
}

func validateDevFlowStageRange(startFrom, stopAfter string) error {
	var startIdx, stopIdx int
	var hasStart, hasStop bool
	if strings.TrimSpace(startFrom) != "" {
		idx, ok := devFlowStageIndex(startFrom)
		if !ok {
			return fmt.Errorf("invalid start_from stage %q (valid: %s)", startFrom, strings.Join(devFlowStageOrder, ", "))
		}
		startIdx, hasStart = idx, true
	}
	if strings.TrimSpace(stopAfter) != "" {
		idx, ok := devFlowStageIndex(stopAfter)
		if !ok {
			return fmt.Errorf("invalid stop_after stage %q (valid: %s)", stopAfter, strings.Join(devFlowStageOrder, ", "))
		}
		stopIdx, hasStop = idx, true
	}
	if hasStart && hasStop && startIdx > stopIdx {
		return fmt.Errorf("stop_after %q cannot precede start_from %q", stopAfter, startFrom)
	}
	return nil
}

func devFlowStartsAfterStage(raw workflowrt.DevFlowInput, stage string) bool {
	stageIdx, okStage := devFlowStageIndex(stage)
	if !okStage {
		return false
	}
	startIdx, okStart := devFlowStageIndex(raw.StartFrom)
	return okStart && startIdx > stageIdx
}

func shouldSkipDevFlowStage(raw workflowrt.DevFlowInput, currentStage string) bool {
	currIdx, okCurr := devFlowStageIndex(currentStage)
	if !okCurr {
		return false
	}
	if strings.TrimSpace(raw.StartFrom) != "" {
		if startIdx, okStart := devFlowStageIndex(raw.StartFrom); okStart && currIdx < startIdx {
			return true
		}
	}
	if strings.TrimSpace(raw.StopAfter) != "" {
		if stopIdx, okStop := devFlowStageIndex(raw.StopAfter); okStop && currIdx > stopIdx {
			return true
		}
	}
	return false
}

func skipDevFlowStageIfNeeded(ctx hatchet.Context, raw workflowrt.DevFlowInput, parent *hatchet.Task, stage string) (workflowrt.DevFlowState, bool, error) {
	if !shouldSkipDevFlowStage(raw, stage) {
		return workflowrt.DevFlowState{}, false, nil
	}
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, false, err
	}
	ctx.Log(fmt.Sprintf("[skip:%s] start_from=%q stop_after=%q; passing parent state through", stage, strings.TrimSpace(raw.StartFrom), strings.TrimSpace(raw.StopAfter)))
	state.Trace = append(state.Trace, "skip:"+stage)
	return state, true, nil
}

func seedIntakeOpenPR(ctx context.Context, rt workflowrt.Runtime, in workflowrt.DevFlowInput, state *workflowrt.DevFlowState) {
	if state == nil {
		return
	}
	if in.PRNumber > 0 {
		state.PRNumber = in.PRNumber
	}
	if rt.Forge == nil {
		return
	}
	provider, err := rt.Forge(state.GitProvider, state.GitRemote)
	if err != nil {
		return
	}
	if state.PRNumber > 0 {
		if pr, err := provider.GetPR(ctx, state.Repo, state.PRNumber); err == nil {
			state.PRURL = pr.HTMLURL
			if strings.TrimSpace(pr.HeadSHA) != "" {
				state.HeadSHA = strings.TrimSpace(pr.HeadSHA)
			}
		}
		return
	}
	if finder, ok := provider.(forge.OpenPRFinder); ok {
		if pr, found, err := finder.FindOpenPR(ctx, state.Repo, state.Branch, state.BaseBranch); err == nil && found {
			state.PRNumber = pr.Number
			state.PRURL = pr.HTMLURL
			if strings.TrimSpace(pr.HeadSHA) != "" {
				state.HeadSHA = strings.TrimSpace(pr.HeadSHA)
			}
		}
	}
}

func initDevFlowStateFromInput(rt workflowrt.Runtime, in workflowrt.DevFlowInput) (workflowrt.DevFlowState, bool) {
	branch := strings.TrimSpace(in.Branch)
	if branch == "" {
		branch = "hatchery/" + strings.ToLower(in.IssueID)
	}
	changeID := strings.TrimSpace(in.ChangeID)
	if changeID == "" {
		changeID = workflowrt.OpenSpecChangeID(in.IssueID)
	}
	resumeExistingBranch := devFlowStartsAfterStage(in, workflowrt.DevFlowOpenWIPPRNode) || in.PRNumber > 0
	state := workflowrt.DevFlowState{
		IssueID:           in.IssueID,
		Title:             in.Title,
		GitProvider:       in.GitProvider,
		GitRemote:         in.GitRemote,
		VMGitRemote:       in.VMGitRemote,
		Repo:              in.Repo,
		BaseBranch:        in.BaseBranch,
		BotUsername:       in.BotUsername,
		Branch:            branch,
		ChangeID:          changeID,
		ChangeDir:         workflowrt.OpenSpecChangeDir(changeID),
		ProposalBranch:    workflowrt.ProposalBranchName(in.IssueID),
		DesignBranch:      workflowrt.DesignBranchName(in.IssueID),
		Platform:          rt.ResolveProjectPlatform(in.Repo, in.Platform),
		CodeRunner:        strings.ToLower(strings.TrimSpace(in.CodeRunner)),
		CIMode:            strings.ToLower(strings.TrimSpace(in.CIMode)),
		SetupCommand:      strings.TrimSpace(in.SetupCommand),
		VerifyCommand:     strings.TrimSpace(in.VerifyCommand),
		FastVerifyCommand: strings.TrimSpace(in.FastVerifyCommand),
		DeveloperDir:      strings.TrimSpace(in.DeveloperDir),
		Dockerfile:        rt.ResolveProjectDockerfile(in.Repo, in.Dockerfile),
		StagingCD:         in.StagingCD || rt.ResolveProjectStagingCD(in.Repo),
		CodeGraphEnabled:  rt.ResolveProjectCodeGraphEnabled(in.Repo, in.CodeGraphEnabled),
		UIDesign:          rt.ResolveProjectUIDesign(in.Repo, in.UIDesign),
		FastTrack:         in.FastTrack,
		FastTrackReason:   strings.TrimSpace(in.FastTrackReason),
		DemoMode:          workflowrt.NormalizeDemoMode(in.DemoMode),
		SkipLinear:        in.SkipLinear,
		ResolvedModels:    in.Models,
	}
	if state.Platform == "" {
		state.Platform = state.EffectivePlatform()
	}
	if state.DemoMode != "" {
		state.DemoModeReason = "set by issue label or explicit demo override"
	}
	if key := strings.TrimSpace(in.ApprovedDesignBundleKey); key != "" {
		state.ApprovedDesignBundleKey = key
		state.HasApprovedDesignMockups = true
	}
	return state, resumeExistingBranch
}

func cloneIntakeWorkspace(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	cloneURL string,
	resumeExistingBranch bool,
) error {
	cmd := workflowrt.BuildCloneCommand(cloneURL, state.BaseBranch, state.Branch, in.GitAuthorName, in.GitAuthorEmail)
	if resumeExistingBranch {
		cmd = workflowrt.BuildCodeCheckoutCommand(cloneURL, state.Branch, in.GitAuthorName, in.GitAuthorEmail, "")
	}
	res, err := rt.Sandbox.RunStep(ctx, "intake", 1, microvm.Request{
		Command:     cmd,
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return fmt.Errorf("intake: clone repo %s: %w", state.Repo, err)
	}
	state.WorkspaceJobID = res.ID
	if sha := workflowrt.ParseHeadSHA(res.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if !resumeExistingBranch {
		state.Trace = append(state.Trace, "intake:clone")
		return nil
	}
	state.Trace = append(state.Trace, "intake:checkout-existing")
	if devFlowStartsAfterStage(in, workflowrt.DevFlowOpenWIPPRNode) || in.PRNumber > 0 {
		seedIntakeOpenPR(ctx, rt, in, state)
	}
	return nil
}

func handleIntake(ctx hatchet.Context, raw workflowrt.DevFlowInput, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if rt.Sandbox == nil {
		return workflowrt.DevFlowState{}, errors.New("intake: sandbox runner is not configured")
	}
	if err := validateDevFlowStageRange(raw.StartFrom, raw.StopAfter); err != nil {
		return workflowrt.DevFlowState{}, fmt.Errorf("intake: %w", err)
	}
	in, err := rt.ResolveDevFlowInput(raw, "")
	if err != nil {
		return workflowrt.DevFlowState{}, fmt.Errorf("intake: %w", err)
	}
	cloneURL := in.CloneURL()
	if cloneURL == "" {
		return workflowrt.DevFlowState{}, errors.New("intake: git_remote or vm_git_remote is required")
	}

	state, resumeExistingBranch := initDevFlowStateFromInput(rt, in)
	if err := rt.LoadAndApplyProjectDelta(ctx, &state); err != nil {
		return workflowrt.DevFlowState{}, fmt.Errorf("intake: %w", err)
	}

	rt = rt.WithLinearFor(state.SkipLinear)
	var (
		fetchedIssue     linear.IssueContext
		admittedIncluded []linear.IssueContext
	)
	hasFetchedIssue := false
	if lin := rt.LinearFor(state.SkipLinear); lin != nil {
		ic, err := workflowrt.FetchLinearIssueContext(ctx, lin, in.IssueID)
		if err != nil {
			return workflowrt.DevFlowState{}, fmt.Errorf("intake: fetch linear issue %s: %w", in.IssueID, err)
		}
		admitted, err := workflowrt.ApplyLinearIssueContextWithIncluded(ctx, rt, &state, ic)
		if err != nil {
			return workflowrt.DevFlowState{}, fmt.Errorf("intake: prepare linear context %s: %w", in.IssueID, err)
		}
		fetchedIssue = ic
		admittedIncluded = admitted
		hasFetchedIssue = true
	} else if state.SkipLinear {
		ctx.Log(fmt.Sprintf("[linear] skip_linear=true; skipping Linear API calls for %s", state.IssueID))
	}

	applyIntakeFastTrackCommentOverride(ctx, &state, fetchedIssue, hasFetchedIssue)

	if err := cloneIntakeWorkspace(ctx, rt, in, &state, cloneURL, resumeExistingBranch); err != nil {
		return workflowrt.DevFlowState{}, err
	}

	if err := workflowrt.EnsureIntakeRootfsImage(ctx, rt, &state); err != nil {
		return state, err
	}
	if err := workflowrt.MaterializeLinearContextBundle(ctx, rt, &state, false, workflowrt.LinearContextMaterializedTrace, state.PlanningRootfsImage()); err != nil {
		return state, fmt.Errorf("intake: %w", err)
	}

	applyIntakeFeedbackDemoMode(&state)

	if err := announceIntakeLinearStart(ctx, rt, in, &state, fetchedIssue.Issue); err != nil {
		return state, err
	}
	rt.MirrorIncludedIssuesOnIntake(ctx, &state, admittedIncluded)
	return state, nil
}

func applyIntakeFastTrackCommentOverride(ctx hatchet.Context, state *workflowrt.DevFlowState, ic linear.IssueContext, hasIssueCtx bool) {
	if state == nil || !state.FastTrack || !hasIssueCtx {
		return
	}
	overrideFull, excerpt := linear.EvaluateFastTrackCommentOverride(ic.Comments, "")
	if !overrideFull {
		return
	}
	state.FastTrack = false
	state.FastTrackReason = "human comment requested full dev flow"
	ctx.Log(fmt.Sprintf("[intake] overriding fast-track to full dev-flow based on human comment: %s", excerpt))
	state.Trace = append(state.Trace, "fast-track:overridden-by-comment")
}

func announceIntakeLinearStart(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	issue linear.Issue,
) error {
	if shouldSkipDevFlowStage(in, "propose-and-review") {
		return nil
	}
	if state.FastTrack {
		if err := rt.CommentLinear(ctx, state.IssueID, "Hatchery", formatFastTrackStartComment(*state, issue)); err != nil {
			return fmt.Errorf("intake: post fast-track reasoning comment: %w", err)
		}
		state.Trace = append(state.Trace, "linear:fast-track-notice")
		return nil
	}
	persona, comment := "", ""
	if strings.TrimSpace(state.FastTrackReason) != "" {
		persona = "Hatchery"
		comment = formatFastTrackOverrideComment(*state)
	}
	if err := rt.MoveLinear(ctx, state.IssueID, "Planning", persona, comment); err != nil {
		return fmt.Errorf("intake: move linear issue to Planning: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Planning")
	return nil
}

func applyIntakeFeedbackDemoMode(state *workflowrt.DevFlowState) {
	if state == nil || !state.FastTrack || state.DemoMode != "" {
		return
	}
	if markerMode := parseFeedbackDemoModeMarker(state.IssueDescription); markerMode != "" {
		state.DemoMode = markerMode
		state.DemoModeReason = "recommended by feedback triage"
		state.Trace = append(state.Trace, "demo-mode:triage:"+markerMode)
	}
}

func formatOpenWIPPRComment(state workflowrt.DevFlowState) string {
	var base string
	if state.PRNumber > 0 {
		base = fmt.Sprintf("WIP Draft PR #%d opened (follow implementation commits live): %s", state.PRNumber, state.PRURL)
	} else {
		base = fmt.Sprintf("WIP Draft PR opened (follow implementation commits live): %s", state.PRURL)
	}
	if state.FastTrack {
		if demoLine := formatFastTrackDemoSummaryLine(state.DemoMode, state.DemoModeReason); demoLine != "" {
			return base + "\n\n" + demoLine
		}
	}
	return base
}

func handleOpenWIPPR(ctx hatchet.Context, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, workflowrt.DevFlowOpenWIPPRNode); err != nil || skipped {
		return state, err
	}
	if rt.Sandbox == nil {
		return workflowrt.DevFlowState{}, errors.New("open-wip-pr: sandbox runner is not configured")
	}
	if rt.Forge == nil {
		return workflowrt.DevFlowState{}, errors.New("open-wip-pr: forge provider is not configured")
	}
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	state.EnsureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || raw.SkipLinear
	rt = rt.WithLinearFor(state.SkipLinear).WithProjectImage(state.EffectiveRootfsImage())

	pushCmd := workflowrt.BuildOpenPRPushCommand(state.BaseBranch, state.Branch, state.IssueID, state.Title, state.ChangeID)
	if state.FastTrack {
		pushCmd = workflowrt.BuildFastTrackOpenWIPPRPushCommand(state.BaseBranch, state.Branch, state.IssueID, state.Title)
	}
	pushRes, err := rt.Sandbox.RunStep(ctx, workflowrt.DevFlowOpenWIPPRNode, 1, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("open-wip-pr: push branch %s: %w", state.Branch, err)
	}
	state.WorkspaceJobID = pushRes.ID
	if sha := workflowrt.ParseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if files := workflowrt.ParseChangedFiles(pushRes.Stdout); len(files) > 0 {
		state.LastChangedFiles = append(state.LastChangedFiles, files...)
	}

	provider, err := rt.Forge(state.GitProvider, state.GitRemote)
	if err != nil {
		return state, fmt.Errorf("open-wip-pr: init forge provider: %w", err)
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
		return state, fmt.Errorf("open-wip-pr: create draft PR: %w", err)
	}
	state.PRNumber = pr.Number
	state.PRURL = pr.HTMLURL

	if err := rt.MoveLinear(ctx, state.IssueID, "In Progress", "Hatchery", formatOpenWIPPRComment(state)); err != nil {
		return state, fmt.Errorf("open-wip-pr: move issue to In Progress: %w", err)
	}
	state.Trace = append(state.Trace, workflowrt.DevFlowOpenWIPPRNode+":"+state.PRURL, "linear:In Progress")
	return state, nil
}

func ensureCodeWorkspace(ctx hatchet.Context, codeRT workflowrt.Runtime, in workflowrt.DevFlowInput, state *workflowrt.DevFlowState) error {
	if !state.UsesMacOSCodeRunner() || state.CodeWorkspaceJobID != "" {
		return nil
	}
	remote := strings.TrimSpace(state.GitRemote)
	if remote == "" {
		return errors.New("implement-and-review: git_remote is required for macos code_runner")
	}
	checkoutCmd := workflowrt.BuildCodeCheckoutCommand(remote, state.Branch, in.GitAuthorName, in.GitAuthorEmail, state.SetupCommand)
	res, err := codeRT.Sandbox.RunStep(ctx, "macos-checkout", 1, microvm.Request{
		Command:     checkoutCmd,
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return fmt.Errorf("implement-and-review: macos checkout %s: %w", state.Branch, err)
	}
	state.RecordCodeWorkspaceResult(res)
	if sha := workflowrt.ParseHeadSHA(res.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "macos:checkout")
	return nil
}

const wipDraftPRPlaceholder = "Implementation and visual demo verification are in progress"

func buildDraftPRBody(state workflowrt.DevFlowState) string {
	var b strings.Builder
	if state.FastTrack {
		fmt.Fprintf(&b, "Automated fast-track improvement draft PR for **%s**", state.IssueID)
	} else {
		fmt.Fprintf(&b, "Automated OpenSpec draft PR for **%s**", state.IssueID)
	}
	if state.IssueURL != "" {
		fmt.Fprintf(&b, " ([Linear](%s))", state.IssueURL)
	}
	if !state.FastTrack && state.ChangeID != "" {
		fmt.Fprintf(&b, " — OpenSpec change `%s`", state.ChangeID)
	}
	if state.SkipsDemo() {
		b.WriteString(". " + wipDraftPRPlaceholder + " — this description will be replaced with the implementation summary when ready for review.\n")
	} else {
		b.WriteString(". " + wipDraftPRPlaceholder + " — this description will be replaced with the verified visual demo when ready for review.\n")
	}
	if state.ProposalPRURL != "" {
		fmt.Fprintf(&b, "\n- **Proposal PR:** %s\n", state.ProposalPRURL)
	}
	if state.DesignPRURL != "" {
		fmt.Fprintf(&b, "- **Design PR:** %s\n", state.DesignPRURL)
	}
	if included := workflowrt.FormatIncludedIssuesPRSection(state); included != "" {
		b.WriteString("\n")
		b.WriteString(included)
		b.WriteByte('\n')
	}
	return b.String()
}

func ResolveBotUsername(in workflowrt.DevFlowInput, state workflowrt.DevFlowState) string {
	if botUser := strings.TrimSpace(in.BotUsername); botUser != "" {
		return botUser
	}
	return strings.TrimSpace(state.BotUsername)
}

func handleCIAndFix(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	return New(rt).handleCIAndFix(ctx, raw, parent)
}

func (f Flow) handleCIAndFix(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task) (workflowrt.DevFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "ci-and-fix"); err != nil || skipped {
		return state, err
	}
	if f.Forge == nil {
		return workflowrt.DevFlowState{}, errors.New("ci-and-fix: forge provider is not configured")
	}
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	in, err := f.ResolveDevFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("ci-and-fix: %w", err)
	}
	return f.RunCIAndFix(ctx, in, state)
}

func RunCIAndFix(ctx hatchet.DurableContext, in workflowrt.DevFlowInput, state workflowrt.DevFlowState, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	return New(rt).RunCIAndFix(ctx, in, state)
}

func (f Flow) RunCIAndFix(ctx hatchet.DurableContext, in workflowrt.DevFlowInput, state workflowrt.DevFlowState) (workflowrt.DevFlowState, error) {
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	codeBase, err := f.WithCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("ci-and-fix: %w", err)
	}
	codeFlow := Flow{BaseFlow: codeBase}
	codeRT := codeFlow.Runtime

	var provider forge.Provider
	if codeRT.Forge != nil {
		provider, err = codeRT.Forge(state.GitProvider, state.GitRemote)
		if err != nil {
			return state, fmt.Errorf("ci-and-fix: init forge provider: %w", err)
		}
	}
	if provider == nil && !state.UsesLocalCI() {
		return state, errors.New("ci-and-fix: forge provider is not configured")
	}

	if err := codeRT.MoveLinear(ctx, state.IssueID, "CI & Fixing", "", ""); err != nil {
		return state, fmt.Errorf("ci-and-fix: move issue to CI & Fixing: %w", err)
	}
	state.Trace = append(state.Trace, "linear:CI & Fixing")

	ciPhase := "build"
	if strings.TrimSpace(state.ChangeID) == "" {
		ciPhase = "ci_and_merge"
	}
	codeRT.EmitLedgerStep(ctx, state.IssueID, cockpit.LedgerStepPayload{
		Phase:  ciPhase,
		StepID: "ci-and-fix",
		Title:  "CI verification",
		State:  "running",
	})
	if err := codeFlow.ensureCIGreen(ctx, in, provider, &state, "CI & Fixing"); err != nil {
		codeRT.EmitLedgerStep(ctx, state.IssueID, cockpit.LedgerStepPayload{
			Phase:    ciPhase,
			StepID:   "ci-and-fix",
			Title:    "CI verification",
			Subtitle: err.Error(),
			State:    "failed",
		})
		return state, err
	}
	codeRT.EmitLedgerStep(ctx, state.IssueID, cockpit.LedgerStepPayload{
		Phase:  ciPhase,
		StepID: "ci-and-fix",
		Title:  "CI verification",
		State:  "done",
	})
	codeRT.RecordCIFirstPass(ctx, state)
	return state, nil
}

func ensureCIGreen(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	restoreState string,
) error {
	return New(rt).ensureCIGreen(ctx, in, provider, state, restoreState)
}

func (f Flow) ensureCIGreen(
	ctx hatchet.DurableContext,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	restoreState string,
) error {
	flow := Flow{BaseFlow: f.WithLinearForFlow(in, *state)}
	var humanGuidance string
	for {
		passed, lastSummary, lastLogs, err := flow.runCIWindow(ctx, in, provider, state, restoreState, humanGuidance)
		if err != nil {
			if workflowrt.IsCIWaitBoundError(err) && in.WaitForHuman {
				humanGuidance, err = escalateCIFailure(ctx, flow.Runtime, in, provider, state, restoreState, err.Error(), "")
				if err != nil {
					return err
				}
				continue
			}
			return err
		}
		if passed {
			state.CIPassed = true
			return nil
		}
		if !in.WaitForHuman {
			return fmt.Errorf("ci-and-fix: CI failed after %d cycle(s) on %s (HEAD %s): %s", in.MaxCICycles, state.Branch, state.HeadSHA, lastSummary)
		}
		humanGuidance, err = escalateCIFailure(ctx, flow.Runtime, in, provider, state, restoreState, lastSummary, lastLogs)
		if err != nil {
			return err
		}
	}
}

func escalateCIFailure(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	restoreState, lastSummary, lastLogs string,
) (string, error) {
	escComment := formatCIEscalationComment(*state, in.MaxCICycles, lastSummary, lastLogs)
	if err := rt.MoveLinear(ctx, state.IssueID, "Needs Human", "Hatchery CI", escComment); err != nil {
		return "", fmt.Errorf("ci-and-fix: move issue to Needs Human: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Needs Human")
	rt.EmitNeedsHumanWaiting(ctx, state.IssueID, "build", "ci-and-fix", "CI checks failed")

	gate, err := workflowrt.WaitHumanGate(ctx, in, state.IssueID, "ci-escalation", &state.Trace)
	if err != nil {
		return "", err
	}
	if gate.Action == "abort" {
		rt.RollbackIncludedIssues(ctx, state, "CI escalation aborted")
		return "", fmt.Errorf("dev-flow aborted at CI escalation: %s", gate.Feedback)
	}
	if state.PRNumber > 0 && provider != nil {
		if pr, prErr := provider.GetPR(ctx, state.Repo, state.PRNumber); prErr == nil && pr.HeadSHA != "" {
			state.HeadSHA = pr.HeadSHA
		}
	}
	if err := rt.MoveLinear(ctx, state.IssueID, restoreState, "", ""); err != nil {
		return "", fmt.Errorf("ci-and-fix: restore issue state %s: %w", restoreState, err)
	}
	state.Trace = append(state.Trace, "linear:"+restoreState)
	rt.EmitPhaseTransition(ctx, state.IssueID, "build", "running", "Verifying CI", "ci-and-fix", "")
	return gate.Feedback, nil
}

func (f Flow) runCIWindow(
	ctx hatchet.DurableContext,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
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
		if state.UsesLocalCI() {
			passed, summary, logs, err = observeLocalCIOnce(ctx, f.Runtime, state)
		} else {
			passed, summary, logs, err = f.observeCIOnce(ctx, state, provider, state.Repo, state.HeadSHA, restoreState)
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

		if err := runCIFixStep(ctx, f.Runtime, in, state, restoreState, summary, logs, humanGuidance); err != nil {
			return false, lastSummary, lastLogs, err
		}
		f.BaseFlow = f.WithProjectImage(state.EffectiveRootfsImage())
		humanGuidance = ""
	}
	return false, lastSummary, lastLogs, nil
}

func emitCIWaitHeartbeat(ctx hatchet.DurableContext, rt workflowrt.Runtime, state *workflowrt.DevFlowState) {
	if state == nil {
		return
	}
	ciPhase := "build"
	if strings.TrimSpace(state.ChangeID) == "" {
		ciPhase = "ci_and_merge"
	}
	rt.EmitActionHeartbeat(ctx, state.IssueID, ciPhase, "Waiting on CI", trajectory.ActionKindCIWait, cockpit.HeartbeatThinking)
}

func (f Flow) observeCIOnce(ctx hatchet.DurableContext, state *workflowrt.DevFlowState, provider forge.Provider, repo, sha, restoreState string) (bool, string, string, error) {
	status, err := provider.GetCIStatus(ctx, repo, sha)
	if err == nil && status.State == forge.CIStatePending {
		waitRes, waitErr := f.WaitForCI(ctx, workflowrt.CIWaitRequest{
			Provider:      provider,
			Repo:          repo,
			SHA:           sha,
			InitialStatus: status,
			NonDurable:    strings.EqualFold(strings.TrimSpace(restoreState), "PR Review"),
			OnWaitStart: func() {
				emitCIWaitHeartbeat(ctx, f.Runtime, state)
			},
		})
		if waitErr != nil {
			return false, "", "", waitErr
		}
		status = waitRes.Status
		err = waitRes.StatusErr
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

func observeLocalCIOnce(ctx hatchet.Context, rt workflowrt.Runtime, state *workflowrt.DevFlowState) (bool, string, string, error) {
	verifyCmd := strings.TrimSpace(state.VerifyCommand)
	if verifyCmd == "" {
		return false, "", "", errors.New("ci_mode=local requires verify_command to be configured")
	}
	headSHA := strings.TrimSpace(state.HeadSHA)
	if headSHA != "" && strings.TrimSpace(state.VerifiedLocalCISHA) == headSHA {
		ctx.Log(fmt.Sprintf("[ci-and-fix] skipping local verify_command (already passed on HEAD %s)", headSHA))
		return true, "local verification already passed on " + headSHA, "", nil
	}
	res, runErr := rt.Sandbox.RunStep(ctx, "verify-ci", state.CICycles, microvm.Request{
		Command:    verifyCmd,
		ResumeFrom: state.CodeWorkspaceID(),
		Image:      state.EffectiveRootfsImage(),
	})
	if runErr == nil {
		if headSHA != "" {
			state.VerifiedLocalCISHA = headSHA
		}
		return true, "local verification passed: " + verifyCmd, "", nil
	}
	stdout, stderr := workflowrt.ReadFullStepLogs(ctx, rt.Sandbox, res)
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
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	restoreState, summary, logs, humanGuidance string,
) error {
	fixPrompt, err := rt.RenderPrompt(prompts.CIFixer, state.CIFixerPromptData(summary, logs, humanGuidance))
	if err != nil {
		return err
	}
	fixRes, _, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, in, state, workflowrt.AgyStepSpec{
		Stage:        "fix-ci",
		Cycle:        state.CICycles,
		Model:        in.Models.CIFixer,
		Mode:         workflowrt.AgyModeAuto,
		PromptName:   prompts.CIFixer,
		Prompt:       fixPrompt,
		ResumeFrom:   state.CodeWorkspaceID(),
		RestoreState: restoreState,
	})
	if err != nil {
		return err
	}
	state.RecordCodeWorkspaceResult(fixRes)

	pushCmd := workflowrt.BuildPushCIFixCommand(state.Branch, state.IssueID, state.CICycles)
	pushRes, err := rt.Sandbox.RunStep(ctx, "push-ci-fix", state.CICycles, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.CodeWorkspaceID(),
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return fmt.Errorf("ci-and-fix: push fix cycle %d to %s: %w", state.CICycles, state.Branch, err)
	}
	state.RecordCodeWorkspaceResult(pushRes)
	if sha := workflowrt.ParseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if files := workflowrt.ParseChangedFiles(pushRes.Stdout); len(files) > 0 {
		state.LastChangedFiles = append(state.LastChangedFiles, files...)
	}
	if err := workflowrt.RefreshProjectRootfsImage(ctx, rt, state); err != nil {
		return fmt.Errorf("ci-and-fix: %w", err)
	}
	state.Trace = append(state.Trace, fmt.Sprintf("fix-ci:%d", state.CICycles))
	return nil
}

func formatCIEscalationComment(state workflowrt.DevFlowState, maxCycles int, summary, logs string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CI failed %d consecutive cycle(s) on `%s` (HEAD `%s`).\n\n", maxCycles, state.Branch, state.HeadSHA)
	if summary != "" {
		fmt.Fprintf(&b, "**Summary:** %s\n\n", summary)
	}
	if logs != "" {
		fmt.Fprintf(&b, "**Last failing logs (excerpt):**\n```\n%s\n```\n\n", workflowrt.TruncateText(logs, 2500))
	}
	b.WriteString("Reply `/resume ci <guidance>` to retry the CI fix loop (or `/abort ci` to stop).")
	return b.String()
}

func handlePRReview(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "pr-review"); err != nil || skipped {
		return state, err
	}
	if rt.Forge == nil {
		return workflowrt.DevFlowState{}, errors.New("pr-review: forge provider is not configured")
	}
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	in, err := rt.ResolveDevFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("pr-review: %w", err)
	}
	state.EnsureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	codeRT, err := rt.WithCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("pr-review: %w", err)
	}

	provider, err := codeRT.Forge(state.GitProvider, state.GitRemote)
	if err != nil {
		return state, fmt.Errorf("pr-review: init forge provider: %w", err)
	}
	if err := prepareCodePRForReview(ctx, codeRT, provider, &state); err != nil {
		return state, err
	}

	if !in.WaitForHuman {
		ctx.Log("[gate:pr] wait_for_human=false; auto-approving and merging PR")
		if err := mergeApprovedCodePRWithAutoRebase(ctx, codeRT, in, provider, &state); err != nil {
			return state, fmt.Errorf("pr-review: auto-merge PR #%d: %w", state.PRNumber, err)
		}
		state.PRApproved = true
		state.Trace = append(state.Trace, "gate:pr:auto-approve", "pr:merged")
		codeRT.RecordHumanPRRevisions(ctx, state)
		codeRT.EmitPhaseTransitionWithPR(ctx, state.IssueID, "final_pr", "done", "PR merged", "pr-review", "", state.PRNumber, state.PRURL)
		return state, nil
	}

	codeRT.EmitPRGateWaiting(ctx, state.IssueID, "final_pr", "PR", "pr-review", state.PRNumber, state.PRURL)
	outState, err := ObservePRSurface(ctx, codeRT, in, provider, state, ResolveBotUsername(in, state))
	if err == nil {
		codeRT.RecordHumanPRRevisions(ctx, outState)
		codeRT.EmitPhaseTransitionWithPR(ctx, outState.IssueID, "final_pr", "done", "PR merged", "pr-review", "", outState.PRNumber, outState.PRURL)
	}
	return outState, err
}

func prepareCodePRForReview(ctx hatchet.DurableContext, codeRT workflowrt.Runtime, provider forge.Provider, state *workflowrt.DevFlowState) error {
	if reuseReadyCodePR(ctx, codeRT.Sandbox, provider, state) {
		return nil
	}
	codeRT.EmitPhaseTransition(ctx, state.IssueID, "final_pr", "running", "Preparing PR for review", "pr-review", "")

	if state.SkipsDemo() {
		if _, err := provider.UpdatePRBody(ctx, state.Repo, state.PRNumber, formatFastTrackNoDemoPRBody(*state)); err != nil {
			return fmt.Errorf("pr-review: update PR #%d body: %w", state.PRNumber, err)
		}
		state.Trace = append(state.Trace, "pr:body-updated:no-demo")
	} else {
		if _, err := publishDemoToPR(ctx, codeRT, provider, state); err != nil {
			return fmt.Errorf("pr-review: %w", err)
		}
	}
	pr, err := provider.MarkPRReady(ctx, state.Repo, state.PRNumber)
	if err != nil {
		return fmt.Errorf("pr-review: mark PR #%d ready: %w", state.PRNumber, err)
	}
	applyPRRefUpdates(state, pr)
	state.Trace = append(state.Trace, "pr:ready")

	reviewBody := fmt.Sprintf("PR #%d ready for review: %s", state.PRNumber, state.PRURL)
	if err := codeRT.MoveLinear(ctx, state.IssueID, "PR Review", "Hatchery", reviewBody); err != nil {
		return fmt.Errorf("pr-review: move issue to PR Review: %w", err)
	}
	state.Trace = append(state.Trace, "linear:PR Review")
	return nil
}

func reuseReadyCodePR(ctx hatchet.Context, runner workflowrt.SandboxRunner, provider forge.Provider, state *workflowrt.DevFlowState) bool {
	if state.PRNumber <= 0 {
		return false
	}
	existing, err := provider.GetPR(ctx, state.Repo, state.PRNumber)
	if err != nil || existing.Number != state.PRNumber {
		return false
	}
	stateLower := strings.ToLower(strings.TrimSpace(existing.State))
	if existing.Merged || stateLower == "closed" {
		advanceProbedStepWorkspace(ctx, runner, state, "demo-bundle", 1)
		applyPRRefUpdates(state, existing)
		state.Trace = append(state.Trace, "pr:ready", "linear:PR Review")
		return true
	}
	if existing.Draft || stateLower != "open" || strings.TrimSpace(existing.Title) == "" {
		return false
	}
	if strings.Contains(existing.Body, wipDraftPRPlaceholder) {
		return false
	}
	advanceProbedStepWorkspace(ctx, runner, state, "demo-bundle", 1)
	applyPRRefUpdates(state, existing)
	state.Trace = append(state.Trace, "pr:ready", "linear:PR Review")
	return true
}

func applyPRRefUpdates(state *workflowrt.DevFlowState, pr forge.PullRequest) {
	if pr.HTMLURL != "" {
		state.PRURL = pr.HTMLURL
	}
	if pr.HeadSHA != "" {
		state.HeadSHA = pr.HeadSHA
	}
}

func ObservePRSurface(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state workflowrt.DevFlowState,
	botUser string,
) (workflowrt.DevFlowState, error) {
	rt = rt.WithLinearFor(in.SkipLinear || state.SkipLinear)
	seenReviews := make(map[int64]bool)
	seenComments := make(map[int64]bool)
	seededReplay := false

	for {
		activity, err := fetchPRActivity(ctx, provider, state.Repo, state.PRNumber)
		if err != nil {
			return state, fmt.Errorf("pr-review: %w", err)
		}
		if !seededReplay {
			seededReplay = true
			seedCodePRReplayCycles(activity, botUser, seenReviews, seenComments, &state)
		}
		decision := evaluatePRActivity(activity, botUser, seenReviews, seenComments)
		switch decision.Action {
		case prActionWait:
			if err := waitForgePREvent(ctx, state.Repo, state.PRNumber); err != nil {
				return state, fmt.Errorf("pr-review: wait for PR event: %w", err)
			}
		case prActionClosed:
			state.Trace = append(state.Trace, "pr:closed")
			_ = rt.MoveLinear(ctx, state.IssueID, "Canceled", "", "")
			rt.RollbackIncludedIssues(ctx, &state, "PR closed without merging")
			return state, errors.New("dev-flow aborted: PR closed without merging")
		case prActionApproved:
			state.PRHumanNotes = decision.ApprovalNotes
			if err := completeApprovedCodePR(ctx, rt, in, provider, &state, activity.PR, decision.Summary); err != nil {
				return state, err
			}
			return state, nil
		case prActionFeedback:
			if err := handlePRFeedbackRound(ctx, rt, in, provider, &state, decision); err != nil {
				return state, err
			}
		}
	}
}

func seedCodePRReplayCycles(activity forge.PRActivity, botUser string, seenReviews, seenComments map[int64]bool, state *workflowrt.DevFlowState) {
	if handled := seedHandledFeedbackFromBotReplies(activity, botUser, seenReviews, seenComments); handled > state.PRFeedbackCycles {
		state.PRFeedbackCycles = handled
	}
}

func completeApprovedCodePR(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	pr forge.PullRequest,
	summary string,
) error {
	state.PRApproved = true
	state.Trace = append(state.Trace, "pr:approved")
	if !pr.Merged {
		if err := mergeApprovedCodePRWithAutoRebase(ctx, rt, in, provider, state); err != nil {
			return fmt.Errorf("pr-review: merge approved PR #%d: %w", state.PRNumber, err)
		}
		state.Trace = append(state.Trace, "pr:merged")
		RefreshMergedPRHeadSHA(ctx, provider, forge.PullRequest{}, state)
	} else {
		RefreshMergedPRHeadSHA(ctx, provider, pr, state)
	}
	ctx.Log(fmt.Sprintf("[pr-review] %s; proceeding to archive-change", summary))
	return nil
}

func RefreshMergedPRHeadSHA(ctx context.Context, provider forge.Provider, pr forge.PullRequest, state *workflowrt.DevFlowState) {
	if sha := strings.TrimSpace(pr.MergeCommitSHA); sha != "" {
		state.HeadSHA = sha
		return
	}
	if sha := fetchMergedPRSHA(ctx, provider, state.Repo, state.PRNumber); sha != "" {
		state.HeadSHA = sha
		return
	}
	if sha := strings.TrimSpace(pr.HeadSHA); sha != "" {
		state.HeadSHA = sha
	}
}

func fetchMergedPRSHA(ctx context.Context, provider forge.Provider, repo string, prNumber int) string {
	if provider == nil || prNumber <= 0 {
		return ""
	}
	refreshed, err := provider.GetPR(ctx, repo, prNumber)
	if err != nil {
		return ""
	}
	if sha := strings.TrimSpace(refreshed.MergeCommitSHA); sha != "" {
		return sha
	}
	return strings.TrimSpace(refreshed.HeadSHA)
}

func handleArchiveChange(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "archive-change"); err != nil || skipped {
		return state, err
	}
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	if state.FastTrack {
		ctx.Log("[skip:archive-change] fast-track improvement; skipping OpenSpec archive")
		state.Trace = append(state.Trace, "skip:archive-change:fast-track")
		return state, nil
	}
	if rt.Sandbox == nil {
		return workflowrt.DevFlowState{}, errors.New("archive-change: sandbox runner is not configured")
	}
	in, err := rt.ResolveDevFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("archive-change: %w", err)
	}
	state.EnsureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	rt = rt.WithLinearFor(state.SkipLinear).WithProjectImage(state.EffectiveRootfsImage())

	if err := rt.MoveLinear(ctx, state.IssueID, "Concluding", "", ""); err != nil {
		return state, fmt.Errorf("archive-change: move issue to Concluding: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Concluding")

	checkoutRes, err := rt.Sandbox.RunStep(ctx, "archive-checkout", 1, microvm.Request{
		Command:     workflowrt.BuildArchiveCheckoutCommand(state.BaseBranch),
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("archive-change: checkout %s: %w", state.BaseBranch, err)
	}
	state.WorkspaceJobID = checkoutRes.ID

	archivePrompt, err := rt.RenderPrompt(prompts.Archiver, state.ArchiverPromptData())
	if err != nil {
		return state, err
	}
	archRes, _, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, in, &state, workflowrt.AgyStepSpec{
		Stage:        "openspec-archive",
		Cycle:        1,
		Model:        in.Models.Archiver,
		Mode:         workflowrt.AgyModeAuto,
		PromptName:   prompts.Archiver,
		Prompt:       archivePrompt,
		ResumeFrom:   state.WorkspaceJobID,
		RestoreState: "Concluding",
	})
	if err != nil {
		return state, err
	}
	state.WorkspaceJobID = archRes.ID

	pushRes, err := rt.Sandbox.RunStep(ctx, "archive-push", 1, microvm.Request{
		Command:     workflowrt.BuildArchivePushCommand(state.BaseBranch, state.IssueID, state.ChangeID),
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("archive-change: push archived OpenSpec change to %s: %w", state.BaseBranch, err)
	}
	recordArchivePushOutput(&state, pushRes)
	return state, nil
}

func recordArchivePushOutput(state *workflowrt.DevFlowState, pushRes microvm.Result) {
	state.WorkspaceJobID = pushRes.ID
	if sha := workflowrt.ParseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if files := workflowrt.ParseChangedFiles(pushRes.Stdout); len(files) > 0 {
		state.LastChangedFiles = append(state.LastChangedFiles, files...)
	}
	if archivedDir := workflowrt.ParseArchivedDir(pushRes.Stdout); archivedDir != "" {
		state.ArchivedChangeDir = archivedDir
	}
	state.Trace = append(state.Trace, "openspec:archive")
}

func HandleConclude(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "conclude"); err != nil || skipped {
		return state, err
	}
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	state.SkipLinear = state.SkipLinear || raw.SkipLinear
	rt = rt.WithLinearFor(state.SkipLinear)

	if !slices.Contains(state.Trace, "linear:Concluding") {
		if err := rt.MoveLinear(ctx, state.IssueID, "Concluding", "", ""); err != nil {
			return state, fmt.Errorf("conclude: move issue to Concluding: %w", err)
		}
		state.Trace = append(state.Trace, "linear:Concluding")
	}

	if err := rt.DeployToStagingIfEnabled(ctx, &state); err != nil {
		return state, err
	}

	state.CompoundLog = "Deferred to daily compound-flow"
	state.Report = formatDevFlowCompletionReport(state)
	state.FinalState = "Done"
	state.Trace = append(state.Trace, "conclude", "linear:Done")

	if err := rt.MoveLinear(ctx, state.IssueID, "Done", "Hatchery Concluder", state.Report); err != nil {
		return state, fmt.Errorf("conclude: move issue to Done: %w", err)
	}
	rt.ConcludeIncludedIssues(ctx, &state, "Done", "Hatchery Concluder")
	if !state.SkipLinear {
		workflowrt.MaybeTriggerEpicReconcileAfterDone(ctx, rt, state.IssueID, state.Repo, "conclude:"+state.IssueID)
	}
	rt.EmitPhaseTransition(ctx, state.IssueID, "final_pr", "done", "Done", "conclude", "")
	return state, nil
}

func formatDevFlowCompletionReport(state workflowrt.DevFlowState) string {
	baseBranch := strings.TrimSpace(state.BaseBranch)
	if baseBranch == "" {
		baseBranch = "main"
	}
	changeID := strings.TrimSpace(state.ChangeID)
	if changeID == "" && strings.TrimSpace(state.IssueID) != "" {
		changeID = workflowrt.OpenSpecChangeID(state.IssueID)
	}

	var b strings.Builder
	b.WriteString("## Completion Report\n\n")
	if title := strings.TrimSpace(state.Title); title != "" {
		fmt.Fprintf(&b, "- **Delivered:** `%s` — %s\n", state.IssueID, title)
	} else {
		fmt.Fprintf(&b, "- **Delivered:** `%s`\n", state.IssueID)
	}
	if line := workflowrt.FormatIncludedIssuesReportLine(state); line != "" {
		b.WriteString(line)
	}
	if sha := strings.TrimSpace(state.HeadSHA); sha != "" {
		fmt.Fprintf(&b, "- **Repository:** `%s` (`%s`, HEAD `%s`)\n", state.Repo, baseBranch, sha)
	} else {
		fmt.Fprintf(&b, "- **Repository:** `%s` (`%s`)\n", state.Repo, baseBranch)
	}

	writeCompletionPRLines(&b, state)

	if state.FastTrack {
		fmt.Fprintf(&b, "- **Workflow:** Fast-Track Improvement (`demo_mode=%s`)\n", state.EffectiveDemoMode())
	} else if archivedDir := strings.TrimSpace(state.ArchivedChangeDir); archivedDir != "" {
		fmt.Fprintf(&b, "- **OpenSpec Archive:** `%s` archived at `%s`\n", changeID, archivedDir)
	} else if changeID != "" {
		fmt.Fprintf(&b, "- **OpenSpec Change:** `%s`\n", changeID)
	}

	if stagingVer := strings.TrimSpace(state.StagingVersion); stagingVer != "" {
		fmt.Fprintf(&b, "- **Staging Deployment:** `%s` live on `hatchery-staging.service`\n", stagingVer)
	}

	fmt.Fprintf(
		&b,
		"- **Execution Summary:** `proposal_cycles=%d`, `design_cycles=%d`, `spec_tasks_cycles=%d`, `impl_cycles=%d`, `ci_cycles=%d`, `pr_feedback_cycles=%d`",
		state.ProposalCycles,
		state.DesignCycles,
		state.SpecTasksCycles,
		state.ImplCycles,
		state.CICycles,
		state.PRFeedbackCycles,
	)
	if state.DemoPlanCycles > 0 {
		fmt.Fprintf(&b, ", `demo_plan_cycles=%d`", state.DemoPlanCycles)
	}
	return b.String()
}

func writeCompletionPRLines(b *strings.Builder, state workflowrt.DevFlowState) {
	type prLink struct {
		label string
		url   string
	}
	var links []prLink
	for _, candidate := range []prLink{
		{label: "`[Proposal]`", url: strings.TrimSpace(state.ProposalPRURL)},
		{label: "`[Design]`", url: strings.TrimSpace(state.DesignPRURL)},
		{label: "Code PR", url: strings.TrimSpace(state.PRURL)},
	} {
		if candidate.url != "" {
			links = append(links, candidate)
		}
	}
	if len(links) == 0 {
		return
	}
	b.WriteString("- **Pull Requests:**\n")
	for _, link := range links {
		fmt.Fprintf(b, "  - %s: %s\n", link.label, link.url)
	}
}
