package exploratory

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/linear"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
)

const (
	exploratoryCronEnv     = "HATCHERY_EXPLORATORY_CRON"
	defaultExploratoryCron = "0 2 * * *"
	verifyFailedMarker     = "<!-- hatchery:verify-failed -->"
	exploratoryDedupWindow = 14 * 24 * time.Hour
)

type exploratoryFiledIssue struct {
	IssueID      string `json:"issue_id"`
	Title        string `json:"title,omitempty"`
	Severity     string `json:"severity,omitempty"`
	Disposition  string `json:"disposition,omitempty"`
	IssueURL     string `json:"issue_url,omitempty"`
	BugFlowRunID string `json:"bug_flow_run_id,omitempty"`
}

type exploratoryReopenedIssue struct {
	IssueID      string `json:"issue_id"`
	Attempt      int    `json:"attempt"`
	BugFlowRunID string `json:"bug_flow_run_id,omitempty"`
}

type exploratoryProjectState struct {
	Project         string                     `json:"project"`
	Repo            string                     `json:"repo"`
	BaseBranch      string                     `json:"base_branch"`
	CodeRunner      string                     `json:"code_runner,omitempty"`
	RootfsImage     string                     `json:"rootfs_image,omitempty"`
	WorkspaceJobID  string                     `json:"workspace_job_id,omitempty"`
	HeadSHA         string                     `json:"head_sha,omitempty"`
	TestingCount    int                        `json:"testing_count"`
	VerifiedCount   int                        `json:"verified_count"`
	ReopenedCount   int                        `json:"reopened_count"`
	EscalatedCount  int                        `json:"escalated_count"`
	VerifiedIssues  []string                   `json:"verified_issues,omitempty"`
	ReopenedIssues  []exploratoryReopenedIssue `json:"reopened_issues,omitempty"`
	EscalatedIssues []string                   `json:"escalated_issues,omitempty"`
	ExploreSummary  string                     `json:"explore_summary,omitempty"`
	AreasTested     []string                   `json:"areas_tested,omitempty"`
	DiscoveredBugs  []exploratoryCandidateBug  `json:"discovered_bugs,omitempty"`
	FiledIssues     []exploratoryFiledIssue    `json:"filed_issues,omitempty"`
	TriggeredRuns   []string                   `json:"triggered_runs,omitempty"`
}

type exploratoryFlowState struct {
	DryRun   bool                      `json:"dry_run,omitempty"`
	Projects []exploratoryProjectState `json:"projects,omitempty"`
	Trace    []string                  `json:"trace,omitempty"`
}

func exploratoryFlowConcurrency() hatchet.Concurrency {
	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	return hatchet.Concurrency{
		Expression:    "'exploratory-flow'",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	}
}

func resolveExploratoryCron(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultExploratoryCron, true
	}
	if strings.EqualFold(trimmed, "off") || strings.EqualFold(trimmed, "disabled") || strings.EqualFold(trimmed, "none") {
		return "", false
	}
	return trimmed, true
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
	rt := f.Runtime
	opts := []hatchet.WorkflowOption{
		hatchet.WithWorkflowConcurrency(exploratoryFlowConcurrency()),
	}
	if cronExpr, enabled := resolveExploratoryCron(os.Getenv(exploratoryCronEnv)); enabled {
		opts = append(opts, hatchet.WithWorkflowCron(cronExpr))
	}
	wf := client.NewWorkflow(workflowrt.ExploratoryFlowWorkflowName, opts...)

	verifyTesting := wf.NewDurableTask("verify-testing", func(ctx hatchet.DurableContext, raw workflowrt.ExploratoryFlowInput) (exploratoryFlowState, error) {
		return handleVerifyTesting(ctx, raw, rt)
	}, f.SandboxTaskOpts()...)

	wf.NewDurableTask("explore-and-file", func(ctx hatchet.DurableContext, raw workflowrt.ExploratoryFlowInput) (exploratoryFlowState, error) {
		return handleExploreAndFile(ctx, raw, verifyTesting, rt)
	}, f.SandboxTaskOpts(verifyTesting)...)

	return wf
}

func handleVerifyTesting(ctx hatchet.DurableContext, in workflowrt.ExploratoryFlowInput, rt workflowrt.Runtime) (exploratoryFlowState, error) {
	selected, err := selectExploratoryProjects(rt.Projects, in.Projects)
	if err != nil {
		return exploratoryFlowState{}, err
	}
	state := exploratoryFlowState{
		DryRun:   in.DryRun,
		Projects: make([]exploratoryProjectState, 0, len(selected)),
	}
	if len(selected) == 0 {
		ctx.Log("[exploratory] 0 projects enabled for exploratory-flow; skipping")
		state.Trace = append(state.Trace, "exploratory:no-projects")
		return state, nil
	}
	for _, sel := range selected {
		projState, err := verifyProjectTestingIssues(ctx, in, rt, sel, &state.Trace)
		if err != nil {
			return state, err
		}
		state.Projects = append(state.Projects, projState)
	}
	return state, nil
}

func verifyProjectTestingIssues(
	ctx hatchet.DurableContext,
	in workflowrt.ExploratoryFlowInput,
	rt workflowrt.Runtime,
	sel selectedExploratoryProject,
	trace *[]string,
) (exploratoryProjectState, error) {
	projState := newExploratoryProjectState(sel)
	if in.SkipVerify {
		*trace = append(*trace, fmt.Sprintf("verify:%s:skipped", sel.Name))
		return projState, nil
	}
	if rt.Linear == nil {
		return projState, errors.New("verify-testing: linear client is not configured")
	}

	testingIssues, err := rt.Linear.ListProjectIssues(ctx, linear.ListProjectIssuesFilter{
		ProjectName: sel.Name,
		StateNames:  []string{"Testing"},
	})
	if err != nil {
		return projState, fmt.Errorf("verify-testing: list Testing issues for %s: %w", sel.Name, err)
	}
	projState.TestingCount = len(testingIssues)
	if len(testingIssues) == 0 {
		ctx.Log(fmt.Sprintf("[exploratory] %s: 0 issues in Testing; skipping verification VM", sel.Name))
		*trace = append(*trace, fmt.Sprintf("verify:%s:zero-issues", sel.Name))
		return projState, nil
	}

	codeRT, err := checkoutExploratoryWorkspace(ctx, rt, sel.Name, sel.Config, &projState)
	if err != nil {
		return projState, fmt.Errorf("verify-testing: %w", err)
	}
	contexts, issuesJSON, err := buildVerifierIssuesContext(ctx, rt, testingIssues)
	if err != nil {
		return projState, err
	}

	batch, err := runSandboxedBugVerification(ctx, codeRT, in, sel, issuesJSON, &projState)
	if err != nil {
		return projState, err
	}
	if err := applyBugVerifyBatch(ctx, rt, in, sel, contexts, batch, &projState, trace); err != nil {
		return projState, err
	}
	return projState, nil
}

func runSandboxedBugVerification(
	ctx hatchet.Context,
	codeRT workflowrt.Runtime,
	in workflowrt.ExploratoryFlowInput,
	sel selectedExploratoryProject,
	issuesJSON string,
	projState *exploratoryProjectState,
) (bugVerifyBatch, error) {
	projDelta, err := codeRT.LoadRepoProjectDeltaForRemote(ctx, sel.Config.GitProvider, sel.Config.GitRemote, sel.Config.Repo, projState.BaseBranch)
	if err != nil {
		return bugVerifyBatch{}, fmt.Errorf("verify-testing %s: load repo .hatchery/ delta: %w", sel.Name, err)
	}
	promptText, err := codeRT.RenderStagePrompt(
		prompts.BugVerifier,
		prompts.BugVerifierData{
			Repo:              sel.Config.Repo,
			BaseBranch:        projState.BaseBranch,
			HeadSHA:           projState.HeadSHA,
			SetupCommand:      cmp.Or(strings.TrimSpace(sel.Config.SetupCommand), strings.TrimSpace(projDelta.Config.SetupCommand)),
			CIMode:            strings.ToLower(strings.TrimSpace(sel.Config.CIMode)),
			VerifyCommand:     cmp.Or(strings.TrimSpace(sel.Config.VerifyCommand), strings.TrimSpace(projDelta.Config.VerifyCommand)),
			FastVerifyCommand: cmp.Or(strings.TrimSpace(sel.Config.FastVerifyCommand), strings.TrimSpace(projDelta.Config.FastVerifyCommand)),
			ExploreCommand:    cmp.Or(strings.TrimSpace(sel.Config.Exploratory.ExploreCommand), strings.TrimSpace(projDelta.Config.ExploreCommand)),
			IssuesJSON:        issuesJSON,
		},
		sel.Config.EffectivePlatform(),
		projDelta,
	)
	if err != nil {
		return bugVerifyBatch{}, err
	}
	resolvedModel, err := resolveExploratoryModel(codeRT, in.Model, sel.Name, sel.Config, prompts.BugVerifier)
	if err != nil {
		return bugVerifyBatch{}, fmt.Errorf("verify-testing %s: %w", sel.Name, err)
	}
	res, out, err := workflowrt.RunExploratoryAgyStep(ctx, codeRT, workflowrt.AgyStepSpec{
		Workflow:   workflowrt.ExploratoryFlowWorkflowName,
		Stage:      "verify-testing",
		Cycle:      1,
		Model:      workflowrt.FormatExecutionModel(resolvedModel),
		Mode:       workflowrt.AgyModeAuto,
		PromptName: prompts.BugVerifier,
		Prompt:     promptText,
		JSONSchema: prompts.BugVerifyBatchSchema,
		ResumeFrom: projState.WorkspaceJobID,
		Image:      projState.RootfsImage,
		Repo:       sel.Config.Repo,
	})
	if res.ID != "" {
		projState.WorkspaceJobID = res.ID
	}
	if err != nil {
		return bugVerifyBatch{}, err
	}
	batch, err := parseAgyBugVerifyBatch(out)
	if err != nil {
		return bugVerifyBatch{}, fmt.Errorf("verify-testing %s: %w", sel.Name, err)
	}
	return batch, nil
}

func applyBugVerifyBatch(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	in workflowrt.ExploratoryFlowInput,
	sel selectedExploratoryProject,
	contexts []verifyIssueContext,
	batch bugVerifyBatch,
	projState *exploratoryProjectState,
	trace *[]string,
) error {
	seen := make(map[string]bool, len(contexts))
	for _, verdict := range batch.Results {
		item, ok := matchVerifyIssueContext(contexts, verdict.IssueID)
		if !ok || seen[item.issueKey] {
			continue
		}
		seen[item.issueKey] = true
		if err := applySingleVerifyVerdict(ctx, rt, in, sel, item, verdict, projState, trace); err != nil {
			return err
		}
	}
	return nil
}

func applySingleVerifyVerdict(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	in workflowrt.ExploratoryFlowInput,
	sel selectedExploratoryProject,
	item verifyIssueContext,
	verdict bugVerifyResult,
	projState *exploratoryProjectState,
	trace *[]string,
) error {
	if verdict.Status == "verified" {
		projState.VerifiedCount++
		projState.VerifiedIssues = append(projState.VerifiedIssues, item.issueID)
		*trace = append(*trace, fmt.Sprintf("verify:%s:%s:verified", sel.Name, item.issueID))
		if in.DryRun {
			return nil
		}
		body := formatVerifyPassedComment(projState.BaseBranch, projState.HeadSHA, verdict)
		if err := rt.MoveLinear(ctx, item.issueID, "Done", "Hatchery QA", body); err != nil {
			return fmt.Errorf("verify-testing: move %s to Done: %w", item.issueID, err)
		}
		workflowrt.MaybeTriggerEpicReconcileAfterDone(ctx, rt, item.issueID, sel.Config.Repo, "verify:"+item.issueID)
		return nil
	}

	attempt := item.priorFailures + 1
	maxAttempts := sel.Config.Exploratory.EffectiveMaxFixAttempts()
	if attempt >= maxAttempts {
		projState.EscalatedCount++
		projState.EscalatedIssues = append(projState.EscalatedIssues, item.issueID)
		*trace = append(*trace, fmt.Sprintf("verify:%s:%s:escalated", sel.Name, item.issueID))
		if in.DryRun {
			return nil
		}
		body := formatVerifyEscalatedComment(projState.BaseBranch, projState.HeadSHA, attempt, maxAttempts, verdict)
		if err := rt.MoveLinear(ctx, item.issueID, "Needs Human", "Hatchery QA", body); err != nil {
			return fmt.Errorf("verify-testing: move %s to Needs Human: %w", item.issueID, err)
		}
		return nil
	}

	projState.ReopenedCount++
	*trace = append(*trace, fmt.Sprintf("verify:%s:%s:reopened", sel.Name, item.issueID))
	if in.DryRun {
		projState.ReopenedIssues = append(projState.ReopenedIssues, exploratoryReopenedIssue{
			IssueID: item.issueID,
			Attempt: attempt,
		})
		return nil
	}
	if rt.TriggerBugFlow == nil {
		return errors.New("verify-testing: bug-flow trigger is not configured")
	}
	body := formatVerifyReopenComment(projState.BaseBranch, projState.HeadSHA, attempt, maxAttempts, verdict)
	if err := rt.MoveLinear(ctx, item.issueID, "Todo", "Hatchery QA", body); err != nil {
		return fmt.Errorf("verify-testing: reopen %s to Todo: %w", item.issueID, err)
	}
	runID, err := rt.TriggerBugFlow(ctx, buildProjectBugTriggerPayload(sel.Config, item.issue))
	if err != nil {
		return fmt.Errorf("verify-testing: trigger bug-flow for %s: %w", item.issueID, err)
	}
	projState.ReopenedIssues = append(projState.ReopenedIssues, exploratoryReopenedIssue{
		IssueID:      item.issueID,
		Attempt:      attempt,
		BugFlowRunID: runID,
	})
	if runID != "" {
		projState.TriggeredRuns = append(projState.TriggeredRuns, runID)
	}
	return nil
}

func handleExploreAndFile(
	ctx hatchet.DurableContext,
	in workflowrt.ExploratoryFlowInput,
	parent *hatchet.Task,
	rt workflowrt.Runtime,
) (exploratoryFlowState, error) {
	state, err := readExploratoryParentState(ctx, parent)
	if err != nil {
		return exploratoryFlowState{}, err
	}
	state.DryRun = in.DryRun

	selected, err := resolveExploreTargets(rt.Projects, in, &state)
	if err != nil {
		return state, err
	}
	for idx, sel := range selected {
		if err := exploreSingleProject(ctx, in, rt, sel, &state.Projects[idx], &state.Trace); err != nil {
			return state, err
		}
	}
	return state, nil
}

func exploreSingleProject(
	ctx hatchet.DurableContext,
	in workflowrt.ExploratoryFlowInput,
	rt workflowrt.Runtime,
	sel selectedExploratoryProject,
	projState *exploratoryProjectState,
	trace *[]string,
) error {
	if in.SkipExplore {
		*trace = append(*trace, fmt.Sprintf("explore:%s:skipped", sel.Name))
		return nil
	}
	if rt.Linear == nil {
		return errors.New("explore-and-file: linear client is not configured")
	}

	delta, shouldSkip := evaluateExploratorySkipGuard(ctx, rt, in, sel, projState)
	if shouldSkip {
		ctx.Log(fmt.Sprintf("[exploratory] %s: skipping explore-and-file (%s, head=%s)", sel.Name, delta.SkipReason, shortCommitSHA(delta.HeadSHA)))
		*trace = append(*trace, fmt.Sprintf("explore:%s:%s", sel.Name, delta.SkipReason))
		return nil
	}

	since := rt.Now().Add(-exploratoryDedupWindow)
	existingIssues, err := rt.Linear.ListProjectIssues(ctx, linear.ListProjectIssuesFilter{
		ProjectName:           sel.Name,
		StateNames:            workflowrt.ExploratoryDedupStates,
		IncludeCompletedSince: &since,
	})
	if err != nil {
		return fmt.Errorf("explore-and-file: list existing issues for %s: %w", sel.Name, err)
	}
	existingJSON := formatExistingIssuesJSON(existingIssues)

	codeRT, err := ensureCleanExploratoryWorkspace(ctx, rt, sel.Name, sel.Config, projState)
	if err != nil {
		return fmt.Errorf("explore-and-file: %w", err)
	}

	maxBugs := resolveMaxExploratoryBugs(in, sel.Config)
	report, err := runSandboxedExploration(ctx, codeRT, in, sel, maxBugs, existingJSON, delta, projState)
	if err != nil {
		return err
	}

	validBugs := filterAndRankExploratoryBugs(report.Bugs, existingIssues, maxBugs)
	projState.ExploreSummary = report.Summary
	projState.AreasTested = report.AreasTested
	projState.DiscoveredBugs = validBugs
	*trace = append(*trace, fmt.Sprintf("explore:%s:bugs=%d", sel.Name, len(validBugs)))

	if in.DryRun {
		return nil
	}
	if len(validBugs) > 0 {
		if err := fileAndDispatchExploratoryBugs(ctx, rt, sel, validBugs, projState, trace); err != nil {
			return err
		}
	}
	if saveErr := saveExploratoryProjectCursor(rt.TrajectoryDir, sel.Name, projState.HeadSHA, rt.Now()); saveErr != nil {
		ctx.Log(fmt.Sprintf("[exploratory] %s: warning: persist last_explored_sha: %v", sel.Name, saveErr))
	}
	return nil
}

func runSandboxedExploration(
	ctx hatchet.Context,
	codeRT workflowrt.Runtime,
	in workflowrt.ExploratoryFlowInput,
	sel selectedExploratoryProject,
	maxBugs int,
	existingJSON string,
	delta exploratoryCommitDelta,
	projState *exploratoryProjectState,
) (exploratoryReport, error) {
	projDelta, err := codeRT.LoadRepoProjectDeltaForRemote(ctx, sel.Config.GitProvider, sel.Config.GitRemote, sel.Config.Repo, projState.BaseBranch)
	if err != nil {
		return exploratoryReport{}, fmt.Errorf("explore-and-file %s: load repo .hatchery/ delta: %w", sel.Name, err)
	}
	focusHints := cmp.Or(strings.TrimSpace(sel.Config.Exploratory.FocusHints), strings.Join(projDelta.Config.FocusHints, "\n"))
	promptText, err := codeRT.RenderStagePrompt(
		prompts.ExploratoryTester,
		prompts.ExploratoryTesterData{
			Repo:                 sel.Config.Repo,
			BaseBranch:           projState.BaseBranch,
			HeadSHA:              projState.HeadSHA,
			SinceSHA:             delta.SinceSHA,
			RecentChangesSummary: delta.ChangesSummary,
			CapabilitiesPath:     exploratoryCapabilitiesFile,
			CodeRunner:           strings.TrimSpace(sel.Config.CodeRunner),
			ScreensPath:          cmp.Or(strings.TrimSpace(sel.Config.UIDesign.ScreensPath), strings.TrimSpace(projDelta.Config.UIDesign.ScreensPath)),
			DesignSystemPath:     cmp.Or(strings.TrimSpace(sel.Config.UIDesign.DesignSystemPath), strings.TrimSpace(projDelta.Config.UIDesign.DesignSystemPath)),
			SetupCommand:         cmp.Or(strings.TrimSpace(sel.Config.SetupCommand), strings.TrimSpace(projDelta.Config.SetupCommand)),
			VerifyCommand:        cmp.Or(strings.TrimSpace(sel.Config.VerifyCommand), strings.TrimSpace(projDelta.Config.VerifyCommand)),
			ExploreCommand:       cmp.Or(strings.TrimSpace(sel.Config.Exploratory.ExploreCommand), strings.TrimSpace(projDelta.Config.ExploreCommand)),
			FocusHints:           focusHints,
			MaxBugs:              maxBugs,
			ExistingIssuesJSON:   existingJSON,
		},
		sel.Config.EffectivePlatform(),
		projDelta,
	)
	if err != nil {
		return exploratoryReport{}, err
	}
	resolvedModel, err := resolveExploratoryModel(codeRT, in.Model, sel.Name, sel.Config, prompts.ExploratoryTester)
	if err != nil {
		return exploratoryReport{}, fmt.Errorf("explore-and-file %s: %w", sel.Name, err)
	}
	res, out, err := workflowrt.RunExploratoryAgyStep(ctx, codeRT, workflowrt.AgyStepSpec{
		Workflow:   workflowrt.ExploratoryFlowWorkflowName,
		Stage:      "explore",
		Cycle:      1,
		Model:      workflowrt.FormatExecutionModel(resolvedModel),
		Mode:       workflowrt.AgyModeAuto,
		PromptName: prompts.ExploratoryTester,
		Prompt:     promptText,
		JSONSchema: prompts.ExploratoryReportSchema,
		ResumeFrom: projState.WorkspaceJobID,
		Image:      projState.RootfsImage,
		Repo:       sel.Config.Repo,
	})
	if res.ID != "" {
		projState.WorkspaceJobID = res.ID
	}
	if err != nil {
		return exploratoryReport{}, err
	}
	report, err := parseAgyExploratoryReport(out)
	if err != nil {
		return exploratoryReport{}, fmt.Errorf("explore-and-file %s: %w", sel.Name, err)
	}
	return report, nil
}

func fileAndDispatchExploratoryBugs(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	sel selectedExploratoryProject,
	bugs []exploratoryCandidateBug,
	projState *exploratoryProjectState,
	trace *[]string,
) error {
	hasAutoFix := hasAutoFixExploratoryBugs(bugs)
	if hasAutoFix && rt.TriggerBugFlow == nil {
		return errors.New("explore-and-file: bug-flow trigger is not configured")
	}
	target, err := rt.Linear.ResolveProjectTarget(ctx, sel.Name)
	if err != nil {
		return fmt.Errorf("explore-and-file: resolve project %s: %w", sel.Name, err)
	}
	if hasAutoFix {
		if _, err := rt.Linear.EnsureTeamWorkflowState(ctx, target.TeamID, "Testing", "started"); err != nil {
			return fmt.Errorf("explore-and-file: ensure Testing state on team %s: %w", target.TeamID, err)
		}
	}

	for _, bug := range bugs {
		if err := fileSingleExploratoryBug(ctx, rt, sel, target, bug, projState, trace); err != nil {
			return err
		}
	}
	return nil
}

func fileSingleExploratoryBug(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	sel selectedExploratoryProject,
	target linear.ProjectTarget,
	bug exploratoryCandidateBug,
	projState *exploratoryProjectState,
	trace *[]string,
) error {
	sev := normalizeExploratorySeverity(bug.Severity)
	autoFix := bug.shouldAutoFix()
	stateName := "Backlog"
	if autoFix {
		stateName = "Todo"
	}

	body := formatExploratoryBugIssueBody(bug, projState.BaseBranch, projState.HeadSHA)
	created, err := rt.Linear.CreateIssue(ctx, linear.CreateIssueInput{
		TeamID:      target.TeamID,
		ProjectID:   target.ProjectID,
		Title:       bug.Title,
		Description: body,
		StateName:   stateName,
		LabelNames:  []string{"Bug", exploratorySeverityLabel(sev)},
		Priority:    workflowrt.MapBugSeverityToLinearPriority(sev),
	})
	if err != nil {
		return fmt.Errorf("explore-and-file: create Linear issue %q: %w", bug.Title, err)
	}
	created.Title = cmp.Or(strings.TrimSpace(created.Title), bug.Title)
	issueID := cmp.Or(strings.TrimSpace(created.Identifier), strings.TrimSpace(created.ID))

	var runID string
	filedDisposition := exploratoryDispositionNoted
	switch {
	case autoFix:
		filedDisposition = exploratoryDispositionAutoFix
		runID, err = rt.TriggerBugFlow(ctx, buildProjectBugTriggerPayload(sel.Config, created))
		if err != nil {
			return fmt.Errorf("explore-and-file: trigger bug-flow for %s: %w", issueID, err)
		}
		if runID != "" {
			projState.TriggeredRuns = append(projState.TriggeredRuns, runID)
		}
		*trace = append(*trace, fmt.Sprintf("filed:%s:%s", sel.Name, issueID))
	case bug.effectiveDisposition() == exploratoryDispositionTriage:
		filedDisposition = exploratoryDispositionTriage
		*trace = append(*trace, fmt.Sprintf("triaged:%s:%s", sel.Name, issueID))
	default:
		*trace = append(*trace, fmt.Sprintf("noted:%s:%s", sel.Name, issueID))
	}

	projState.FiledIssues = append(projState.FiledIssues, exploratoryFiledIssue{
		IssueID:      issueID,
		Title:        created.Title,
		Severity:     sev,
		Disposition:  filedDisposition,
		IssueURL:     created.URL,
		BugFlowRunID: runID,
	})
	return nil
}
