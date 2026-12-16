package compound

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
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
	defaultMaxCompoundCICycles      = 2
	compoundCIWebhookSafetyInterval = 20 * time.Second
)

var (
	compoundNoChecksGrace = 2 * time.Minute
	compoundCISafetyWait  = compoundCIWebhookSafetyInterval
)

type compoundForgeEventWaiter interface {
	WaitForForgeEvent(eventKey, expr string, out any) error
}

type compoundCIRunOptions struct {
	WorkflowName string
	RunDate      string
	WorkflowID   string
	Input        compoundFlowInput
	PRNumber     int
	PRFeedback   string
	CurrentDiff  string
}

type compoundCIObservation struct {
	Passed          bool
	SkippedDocsOnly bool
	Summary         string
	Logs            string
}

func allCompoundDocsOnlyPaths(files []string) bool {
	if len(files) == 0 {
		return false
	}
	for _, raw := range files {
		cleaned := path.Clean(strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/"), "./"))
		if cleaned == "" || cleaned == "." {
			return false
		}
		if !strings.HasSuffix(cleaned, ".md") && !strings.HasPrefix(cleaned, "openspec/") {
			return false
		}
	}
	return true
}

func shortCompoundSHA(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func waitCompoundForgeCIEvent(ctx hatchet.DurableContext, repo, sha string) (forge.CIWebhookEvent, error) {
	expr := fmt.Sprintf("input.repo == '%s' && input.sha == '%s' && input.state != 'pending'", repo, sha)
	if waiter, ok := ctx.(compoundForgeEventWaiter); ok {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[wait:%s] waiting for Hatchet event (%s) with %s safety recheck", forge.CIStatusEventKey, expr, compoundCISafetyWait))
		var evt forge.CIWebhookEvent
		if err := waiter.WaitForForgeEvent(forge.CIStatusEventKey, expr, &evt); err != nil {
			return forge.CIWebhookEvent{}, err
		}
		return evt, nil
	}
	workflowrt.SafeLog(ctx, fmt.Sprintf("[wait:%s] waiting for Hatchet event (%s) with %s safety recheck", forge.CIStatusEventKey, expr, compoundCISafetyWait))
	res, err := ctx.WaitFor(hatchet.OrCondition(
		hatchet.UserEventCondition(forge.CIStatusEventKey, expr),
		hatchet.SleepCondition(compoundCISafetyWait),
	))
	if err != nil {
		return forge.CIWebhookEvent{}, err
	}
	var evt forge.CIWebhookEvent
	for _, key := range res.Keys() {
		if unmarshalErr := res.Unmarshal(key, &evt); unmarshalErr == nil && evt.State != "" {
			return evt, nil
		}
	}
	return evt, nil
}

func waitForCompoundPendingCI(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	provider forge.Provider,
	repo, sha string,
	status forge.CIStatus,
) (forge.CIStatus, error, error) {
	var statusErr error
	start := rt.Now()
	for statusErr == nil && status.State == forge.CIStatePending {
		if len(status.Jobs) == 0 && status.Summary == "no checks reported" && rt.Now().Sub(start) > compoundNoChecksGrace {
			return status, nil, fmt.Errorf("no CI checks reported for %s after %s", shortCompoundSHA(sha), compoundNoChecksGrace)
		}
		evt, waitErr := waitCompoundForgeCIEvent(ctx, repo, sha)
		if waitErr != nil {
			return status, fmt.Errorf("wait for CI webhook on %s: %w", shortCompoundSHA(sha), waitErr), nil
		}
		status, statusErr = provider.GetCIStatus(ctx, repo, sha)
		if statusErr == nil && status.State == forge.CIStatePending && len(status.Jobs) == 0 && evt.State != "" {
			status.State = forge.CIState(evt.State)
			status.Summary = "reported via webhook: " + evt.State
		}
	}
	return status, nil, statusErr
}

func observeCompoundCI(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	cfg linear.ProjectConfig,
	provider forge.Provider,
	target *compoundTargetState,
	cycle int,
) (compoundCIObservation, error) {
	if strings.EqualFold(strings.TrimSpace(cfg.CIMode), "local") {
		return observeCompoundLocalCI(ctx, rt, cfg, target, cycle)
	}
	return observeCompoundForgeCI(ctx, rt, provider, target)
}

func observeCompoundLocalCI(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	cfg linear.ProjectConfig,
	target *compoundTargetState,
	cycle int,
) (compoundCIObservation, error) {
	verifyCmd := strings.TrimSpace(cfg.VerifyCommand)
	if verifyCmd == "" {
		return compoundCIObservation{}, errors.New("ci_mode=local requires verify_command to be configured")
	}
	if rt.Sandbox == nil {
		return compoundCIObservation{}, errors.New("local CI verification requires sandbox runner")
	}
	stepRT := rt.WithProjectImage(target.RootfsImage)
	res, runErr := stepRT.Sandbox.RunStep(ctx, "compound-verify-ci", cycle, microvm.Request{
		Command:    verifyCmd,
		ResumeFrom: target.WorkspaceJobID,
		Image:      target.RootfsImage,
	})
	if runErr == nil {
		return compoundCIObservation{
			Passed:  true,
			Summary: "local verification passed: " + verifyCmd,
		}, nil
	}
	stdout, stderr := workflowrt.ReadFullStepLogs(ctx, stepRT.Sandbox, res)
	logs := joinNonEmptyLogs(stdout, stderr)
	if logs == "" {
		logs = runErr.Error()
	}
	return compoundCIObservation{
		Passed:  false,
		Summary: fmt.Sprintf("local verification failed (%s): %v", verifyCmd, runErr),
		Logs:    logs,
	}, nil
}

func observeCompoundForgeCI(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	provider forge.Provider,
	target *compoundTargetState,
) (compoundCIObservation, error) {
	sha, err := resolveCompoundTargetHeadSHA(ctx, provider, target)
	if err != nil {
		return compoundCIObservation{}, err
	}

	status, err := provider.GetCIStatus(ctx, target.Repo, sha)
	if err == nil && status.State == forge.CIStatePending && len(status.Jobs) == 0 && allCompoundDocsOnlyPaths(target.ChangedFiles) {
		return compoundCIObservation{
			Passed:          true,
			SkippedDocsOnly: true,
			Summary:         "skipped (docs-only diff)",
		}, nil
	}
	if err == nil && status.State == forge.CIStatePending {
		var waitErr error
		status, waitErr, err = waitForCompoundPendingCI(ctx, rt, provider, target.Repo, sha, status)
		if waitErr != nil {
			return compoundCIObservation{}, waitErr
		}
	}
	if err == nil && status.State == forge.CIStateSuccess {
		return compoundCIObservation{
			Passed:  true,
			Summary: cmp.Or(strings.TrimSpace(status.Summary), "CI passed"),
		}, nil
	}
	summary := formatObservedCIFailureSummary(status, err)
	return compoundCIObservation{
		Passed:  false,
		Summary: summary,
		Logs:    fetchCompoundCIFailureLogs(ctx, provider, target.Repo, sha, summary),
	}, nil
}

func resolveCompoundTargetHeadSHA(ctx context.Context, provider forge.Provider, target *compoundTargetState) (string, error) {
	sha := strings.TrimSpace(target.HeadSHA)
	if sha == "" && target.PRNumber > 0 {
		if pr, err := provider.GetPR(ctx, target.Repo, target.PRNumber); err == nil {
			if fetched := strings.TrimSpace(pr.HeadSHA); fetched != "" {
				sha = fetched
				target.HeadSHA = fetched
			}
		}
	}
	if sha == "" {
		return "", fmt.Errorf("missing head SHA for %s#%d", target.Repo, target.PRNumber)
	}
	return sha, nil
}

func fetchCompoundCIFailureLogs(ctx context.Context, provider forge.Provider, repo, sha, fallbackSummary string) string {
	logs, logErr := provider.GetFailingJobLogs(ctx, repo, sha)
	if logErr != nil && strings.TrimSpace(logs) == "" {
		return fmt.Sprintf("unable to fetch CI logs: %v", logErr)
	}
	return cmp.Or(strings.TrimSpace(logs), fallbackSummary)
}

func formatObservedCIFailureSummary(status forge.CIStatus, err error) string {
	summary := strings.TrimSpace(status.Summary)
	if err != nil {
		if summary != "" {
			return fmt.Sprintf("%s (%v)", summary, err)
		}
		return err.Error()
	}
	if summary == "" {
		return fmt.Sprintf("CI reported state %q", status.State)
	}
	return summary
}

func joinNonEmptyLogs(parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	return strings.Join(nonEmpty, "\n")
}

func buildCompoundCIFeedback(summary, logs string) string {
	var b strings.Builder
	if s := strings.TrimSpace(summary); s != "" {
		fmt.Fprintf(&b, "CI status summary: %s\n\n", s)
	}
	if l := strings.TrimSpace(logs); l != "" {
		b.WriteString("Failing CI logs:\n")
		b.WriteString(l)
	}
	return strings.TrimSpace(b.String())
}

func runCompoundCIAndFix(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	cfg linear.ProjectConfig,
	provider forge.Provider,
	opts compoundCIRunOptions,
	target *compoundTargetState,
	trace *[]string,
) error {
	maxFixAttempts := opts.Input.MaxCICycles
	if maxFixAttempts <= 0 {
		maxFixAttempts = defaultMaxCompoundCICycles
	}
	for cycle := 1; ; cycle++ {
		target.CICycles = cycle
		obs, err := observeCompoundCI(ctx, rt, cfg, provider, target, cycle)
		if err != nil {
			return err
		}
		if obs.Passed {
			recordCompoundCIPass(ctx, rt, opts.WorkflowID, target, obs, cycle, trace)
			return nil
		}

		target.CIPassed = false
		target.CISummary = obs.Summary
		target.CIFailureLogs = workflowrt.TruncateText(obs.Logs, 4000)
		*trace = append(*trace, fmt.Sprintf("ci-and-fix:%s:fail:cycle=%d", target.Repo, cycle))
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound] CI failed for %s#%d (cycle %d): %s", target.Repo, target.PRNumber, cycle, obs.Summary))

		if cycle > maxFixAttempts {
			rt.PostScoreNonFatal(ctx, "", opts.WorkflowID, langfuse.ScoreCIFirstPass, 0.0, fmt.Sprintf("repo=%s pr=#%d failed after %d fix attempts", target.Repo, target.PRNumber, maxFixAttempts))
			return nil
		}

		pushedFix, stopReason, fixErr := attemptCompoundCIFix(ctx, rt, cfg, opts, target, cycle, obs.Summary, obs.Logs)
		if fixErr != nil {
			return fixErr
		}
		if !pushedFix {
			*trace = append(*trace, fmt.Sprintf("ci-and-fix:%s:%s", target.Repo, stopReason))
			rt.PostScoreNonFatal(ctx, "", opts.WorkflowID, langfuse.ScoreCIFirstPass, 0.0, fmt.Sprintf("repo=%s pr=#%d %s", target.Repo, target.PRNumber, stopReason))
			return nil
		}
		*trace = append(*trace, fmt.Sprintf("ci-and-fix:%s:fix-pushed:cycle=%d", target.Repo, cycle))
	}
}

func recordCompoundCIPass(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	workflowRunID string,
	target *compoundTargetState,
	obs compoundCIObservation,
	cycle int,
	trace *[]string,
) {
	target.CIPassed = true
	target.CISummary = obs.Summary
	target.CIFailureLogs = ""
	if obs.SkippedDocsOnly {
		target.CISkippedReason = "docs-only"
		*trace = append(*trace, fmt.Sprintf("ci-and-fix:%s:skipped-docs-only", target.Repo))
		return
	}
	target.CISkippedReason = ""
	*trace = append(*trace, fmt.Sprintf("ci-and-fix:%s:pass:cycle=%d", target.Repo, cycle))
	score := 0.0
	if cycle == 1 {
		score = 1.0
	}
	rt.PostScoreNonFatal(ctx, "", workflowRunID, langfuse.ScoreCIFirstPass, score, fmt.Sprintf("repo=%s pr=#%d cycle=%d", target.Repo, target.PRNumber, cycle))
}

func attemptCompoundCIFix(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	cfg linear.ProjectConfig,
	opts compoundCIRunOptions,
	target *compoundTargetState,
	cycle int,
	summary, logs string,
) (pushed bool, stopReason string, err error) {
	if rt.Sandbox == nil {
		return false, "", errors.New("ci-and-fix: sandbox runner is not configured")
	}
	beforeSHA := strings.TrimSpace(target.HeadSHA)
	hasEvalsDir, isHatcheryRepo, err := prepareCompoundCIFixWorkspace(ctx, rt, cfg, target, cycle)
	if err != nil {
		return false, "", err
	}

	stepRT := rt.WithProjectImage(target.RootfsImage)
	designSystemPath, _ := allowedDesignSystemCompoundPath(cfg.UIDesign)
	promptText, err := stepRT.RenderPrompt(prompts.Compounder, prompts.CompounderData{
		Repo:                target.Repo,
		BaseBranch:          target.BaseBranch,
		CompoundBranch:      target.CompoundBranch,
		RunDate:             opts.RunDate,
		MaxNetAgentsMDLines: opts.Input.MaxNetAgentsMDLines,
		HasEvalsDir:         hasEvalsDir,
		IsHatcheryRepo:      isHatcheryRepo,
		IOSUIDesignEnabled:  cfg.UIDesign.HasIOSMobbinUIDesign(),
		DesignSystemPath:    designSystemPath,
		PRNumber:            cmp.Or(opts.PRNumber, target.PRNumber),
		PRFeedback:          opts.PRFeedback,
		CurrentDiff:         opts.CurrentDiff,
		CIFeedback:          buildCompoundCIFeedback(summary, logs),
	})
	if err != nil {
		return false, "", err
	}

	resolvedModel, err := resolveCompoundModel(stepRT, opts.Input.Model, target.Project, cfg)
	if err != nil {
		return false, "", fmt.Errorf("ci-and-fix %s (cycle %d): %w", target.Repo, cycle, err)
	}
	res, out, err := runCompoundAgyStep(ctx, stepRT, workflowrt.AgyStepSpec{
		Workflow:   opts.WorkflowName,
		Stage:      "fix-ci",
		Cycle:      cycle,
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
		return false, "", err
	}

	if proposal, parseErr := parseAgyCompoundProposal(out); parseErr == nil {
		mergeCIFixProposal(&target.Proposal, proposal)
	}

	edited, err := inspectAndValidateCompoundCIFix(ctx, stepRT, opts.Input, cfg, target, beforeSHA, cycle)
	if err != nil {
		return false, "", err
	}
	if !edited {
		return false, "unfixable-in-allowlist", nil
	}

	evalPassed, evalReasons, err := gateCompoundCIFixWithHarbor(ctx, rt, cfg, opts, target, cycle)
	if err != nil {
		return false, "", err
	}
	if !evalPassed {
		target.CISummary = fmt.Sprintf("CI fix blocked by Harbor eval gate: %s", strings.Join(evalReasons, "; "))
		return false, "eval-blocked", nil
	}

	if err := pushCompoundBranch(ctx, rt, cfg, target); err != nil {
		return false, "", err
	}
	return true, "", nil
}

func mergeCIFixProposal(dst *compoundProposal, next compoundProposal) {
	if dst == nil {
		return
	}
	if next.Summary != "" {
		dst.Summary = next.Summary
	}
	if next.TargetLayer != "" {
		dst.TargetLayer = next.TargetLayer
	}
	if len(next.ChangedFiles) > 0 {
		dst.ChangedFiles = next.ChangedFiles
	}
	if next.RegressionTaskID != "" {
		dst.RegressionTaskID = next.RegressionTaskID
	}
	if next.Rationale != "" {
		dst.Rationale = next.Rationale
	}
	if next.Reply != "" {
		dst.Reply = next.Reply
	}
	if len(next.CommentReplies) > 0 {
		dst.CommentReplies = next.CommentReplies
	}
}

func prepareCompoundCIFixWorkspace(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	cfg linear.ProjectConfig,
	target *compoundTargetState,
	cycle int,
) (bool, bool, error) {
	evalTasksDir := cfg.Compound.EffectiveEvalTasksDir()
	if strings.TrimSpace(target.WorkspaceJobID) != "" {
		stepRT := rt.WithProjectImage(target.RootfsImage)
		res, err := stepRT.Sandbox.RunStep(ctx, "compound-ci-prep", cycle, microvm.Request{
			Command:    buildReviseRetryPrepCommand(evalTasksDir),
			ResumeFrom: target.WorkspaceJobID,
			Image:      target.RootfsImage,
		})
		if err != nil {
			return false, false, fmt.Errorf("ci-and-fix: prep workspace %s: %w", target.Repo, err)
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
	cmd := buildCompoundReviseCheckoutCommand(cloneURL, target.BaseBranch, target.CompoundBranch, cfg.GitAuthor.Name, cfg.GitAuthor.Email, evalTasksDir)
	res, err := rt.Sandbox.RunStep(ctx, "compound-ci-checkout", cycle, microvm.Request{
		Command:     cmd,
		Credentials: []string{pState.GitCredential()},
	})
	if err != nil {
		return false, false, fmt.Errorf("ci-and-fix: checkout %s: %w", target.Repo, err)
	}
	target.WorkspaceJobID = res.ID
	stdout, _ := workflowrt.ReadFullStepLogs(ctx, rt.Sandbox, res)
	if sha := workflowrt.ParseHeadSHA(stdout); sha != "" {
		target.HeadSHA = sha
	}
	if !pState.UsesMacOSCodeRunner() {
		image, imgErr := rt.EnsureProjectImage(ctx, target.WorkspaceJobID, target.Repo, cfg.Dockerfile)
		if imgErr != nil {
			return false, false, fmt.Errorf("ci-and-fix: ensure rootfs image for %s: %w", target.Repo, imgErr)
		}
		target.RootfsImage = image
	}
	return workflowrt.ParseBoolMarker(stdout, "HAS_EVALS_DIR="), workflowrt.ParseBoolMarker(stdout, "IS_HATCHERY_REPO="), nil
}

func inspectAndValidateCompoundCIFix(
	ctx hatchet.Context,
	stepRT workflowrt.Runtime,
	in compoundFlowInput,
	cfg linear.ProjectConfig,
	target *compoundTargetState,
	beforeSHA string,
	cycle int,
) (bool, error) {
	var extraPaths []string
	if designPath, ok := allowedDesignSystemCompoundPath(cfg.UIDesign); ok {
		extraPaths = append(extraPaths, designPath)
	}
	evalTasksDir := cfg.Compound.EffectiveEvalTasksDir()
	if evalTasksDir != linear.DefaultCompoundEvalTasksDir {
		extraPaths = append(extraPaths, evalTasksDir)
	}
	inspectCmd := buildCompoundInspectCommand(target.BaseBranch, target.CompoundBranch, cycle, extraPaths...)
	res, err := stepRT.Sandbox.RunStep(ctx, "compound-ci-inspect", cycle, microvm.Request{
		Command:    inspectCmd,
		ResumeFrom: target.WorkspaceJobID,
		Image:      target.RootfsImage,
	})
	if err != nil {
		return false, fmt.Errorf("ci-and-fix: inspect changes on %s: %w", target.Repo, err)
	}
	if res.ID != "" {
		target.WorkspaceJobID = res.ID
	}
	stdout, _ := workflowrt.ReadFullStepLogs(ctx, stepRT.Sandbox, res)
	newSHA := workflowrt.ParseHeadSHA(stdout)
	if newSHA != "" {
		target.HeadSHA = newSHA
	}
	if beforeSHA != "" && newSHA == beforeSHA {
		return false, nil
	}

	changedFiles, netDelta, baselineTar, candidateTar := parseCompoundInspectOutput(stdout)
	if err := validateCompoundChangesForProjectWithEvalDir(changedFiles, netDelta, in.MaxNetAgentsMDLines, cfg.UIDesign, evalTasksDir); err != nil {
		return false, fmt.Errorf("ci-and-fix %s: %w", target.Repo, err)
	}
	target.ChangedFiles = changedFiles
	target.AgentsMDNetDelta = netDelta
	target.NewCompoundTasks = extractNewCompoundTaskIDsFromDir(changedFiles, evalTasksDir)
	target.BaselineTarB64 = baselineTar
	target.CandidateTarB64 = candidateTar
	return true, nil
}

func gateCompoundCIFixWithHarbor(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	cfg linear.ProjectConfig,
	opts compoundCIRunOptions,
	target *compoundTargetState,
	cycle int,
) (bool, []string, error) {
	defer func() {
		target.BaselineTarB64 = ""
		target.CandidateTarB64 = ""
	}()
	if rt.EvalGate == nil {
		return true, nil, nil
	}
	tiers := resolveCompoundEvalTiers(opts.Input.EvalTiers, target.ChangedFiles, target.NewCompoundTasks)
	resolvedModel, err := resolveCompoundModel(rt, opts.Input.Model, target.Project, cfg)
	if err != nil {
		return false, nil, fmt.Errorf("ci-and-fix eval-gate %s (cycle %d): %w", target.Repo, cycle, err)
	}
	designSystemPath, _ := allowedDesignSystemCompoundPath(cfg.UIDesign)
	evalResp, err := rt.EvalGate(ctx, workflowrt.HarborEvalGateRequest{
		RunDate:            opts.RunDate,
		Attempt:            target.EvalAttempts + cycle,
		Repo:               target.Repo,
		BaseBranch:         target.BaseBranch,
		CompoundBranch:     target.CompoundBranch,
		Model:              workflowrt.FormatExecutionModel(resolvedModel),
		Tiers:              tiers,
		Tasks:              opts.Input.EvalTasks,
		MaxTokenDeltaPct:   opts.Input.MaxTokenDeltaPct,
		BaselineTarB64:     target.BaselineTarB64,
		CandidateTarB64:    target.CandidateTarB64,
		NewCompoundTasks:   target.NewCompoundTasks,
		DesignSystemPath:   designSystemPath,
		EvalTasksDir:       cfg.Compound.EffectiveEvalTasksDir(),
		EvalMode:           cfg.Compound.EffectiveEvalMode(),
		RequireTargetTasks: true,
	})
	if err != nil {
		return false, nil, fmt.Errorf("ci-and-fix eval-gate %s (cycle %d): %w", target.Repo, cycle, err)
	}
	passed, reasons := evaluateHarborScorecardGate(evalResp.Scorecard, target.NewCompoundTasks, opts.Input.MaxTokenDeltaPct)
	evalResp.Scorecard.Passed = passed
	evalResp.Scorecard.GateReasons = reasons
	target.Scorecard = evalResp.Scorecard
	target.ScorecardMD = evalResp.ScorecardMD
	return passed, reasons, nil
}

func formatCompoundCIFailureComment(prefix string, target compoundTargetState) string {
	var b strings.Builder
	b.WriteString(prefix)
	if sha := shortCompoundSHA(target.HeadSHA); sha != "" {
		fmt.Fprintf(&b, " (HEAD `%s`)", sha)
	}
	b.WriteString(".\n")
	if s := strings.TrimSpace(target.CISummary); s != "" {
		fmt.Fprintf(&b, "\n**CI summary:** %s\n", s)
	}
	if diag := strings.TrimSpace(target.Proposal.Reply); diag != "" {
		fmt.Fprintf(&b, "\n**Agent diagnosis:**\n%s\n", workflowrt.TruncateText(diag, 1500))
	}
	if logs := strings.TrimSpace(target.CIFailureLogs); logs != "" {
		fmt.Fprintf(&b, "\n**Failing CI logs (excerpt):**\n```\n%s\n```\n", workflowrt.TruncateText(logs, 2000))
	}
	b.WriteString("\nPR kept out of ready-for-review until CI is green. Comment on this PR to steer a follow-up revision.")
	return strings.TrimSpace(b.String())
}

func checkApprovalCIStatus(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	cfg linear.ProjectConfig,
	provider forge.Provider,
	repo, sha string,
) (bool, string, error) {
	if strings.EqualFold(strings.TrimSpace(cfg.CIMode), "local") || strings.TrimSpace(sha) == "" {
		return true, "", nil
	}
	status, err := provider.GetCIStatus(ctx, repo, sha)
	if err != nil {
		return false, "", fmt.Errorf("check CI status on %s: %w", shortCompoundSHA(sha), err)
	}
	if status.State == forge.CIStatePending && len(status.Jobs) > 0 {
		var waitErr error
		status, waitErr, err = waitForCompoundPendingCI(ctx, rt, provider, repo, sha, status)
		if waitErr != nil {
			return false, "", waitErr
		}
		if err != nil {
			return false, "", fmt.Errorf("wait for CI status on %s: %w", shortCompoundSHA(sha), err)
		}
	}
	if status.State == forge.CIStateSuccess {
		return true, status.Summary, nil
	}
	if status.State == forge.CIStatePending && len(status.Jobs) == 0 {
		return true, "", nil
	}
	return false, cmp.Or(strings.TrimSpace(status.Summary), fmt.Sprintf("CI state %q", status.State)), nil
}

func fetchExistingCIFailureForTriage(ctx context.Context, cfg linear.ProjectConfig, provider forge.Provider, repo, sha string) string {
	if strings.EqualFold(strings.TrimSpace(cfg.CIMode), "local") || strings.TrimSpace(sha) == "" {
		return ""
	}
	status, err := provider.GetCIStatus(ctx, repo, sha)
	if err != nil || (status.State != forge.CIStateFailure && status.State != forge.CIStateError) {
		return ""
	}
	logs, _ := provider.GetFailingJobLogs(ctx, repo, sha)
	return buildCompoundCIFeedback(status.Summary, logs)
}
