package feedback

import (
	"cmp"
	"errors"
	"fmt"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/feedback"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
)

const (
	feedbackDedupWindow          = 30 * 24 * time.Hour
	maxStateCrashLogPreviewBytes = 16 << 10
	feedbackScoreTriaged         = "feedback_triaged"
	feedbackTriagePersona        = "Hatchery Triage"

	feedbackDispositionNewBug         = "new_bug"
	feedbackDispositionNewFeature     = "new_feature"
	feedbackDispositionNewImprovement = "new_improvement"
	feedbackDispositionDuplicate      = "duplicate"
	feedbackDispositionAlreadyFixed   = "already_fixed"
	feedbackDispositionNonActionable  = "non_actionable"
)

type feedbackTriageVerdict struct {
	Disposition           string   `json:"disposition,omitempty"`
	Category              string   `json:"category,omitempty"`
	MatchedIssueID        string   `json:"matched_issue_id,omitempty"`
	Title                 string   `json:"title,omitempty"`
	Severity              string   `json:"severity,omitempty"`
	Summary               string   `json:"summary,omitempty"`
	VisualFindings        string   `json:"visual_findings,omitempty"`
	CrashAnalysis         string   `json:"crash_analysis,omitempty"`
	ReproSteps            string   `json:"repro_steps,omitempty"`
	Expected              string   `json:"expected,omitempty"`
	Actual                string   `json:"actual,omitempty"`
	UserProblem           string   `json:"user_problem,omitempty"`
	Evidence              string   `json:"evidence,omitempty"`
	SuspectedFiles        []string `json:"suspected_files,omitempty"`
	FixedInRef            string   `json:"fixed_in_ref,omitempty"`
	RecommendedDemoMode   string   `json:"recommended_demo_mode,omitempty"`
	RecommendedDemoReason string   `json:"recommended_demo_reason,omitempty"`
}

type feedbackFlowState struct {
	Project           string                `json:"project"`
	Repo              string                `json:"repo"`
	BaseBranch        string                `json:"base_branch"`
	HeadSHA           string                `json:"head_sha,omitempty"`
	HeadCommitCount   int                   `json:"head_commit_count,omitempty"`
	Source            string                `json:"source"`
	SubmissionID      string                `json:"submission_id"`
	Kind              string                `json:"kind"`
	DryRun            bool                  `json:"dry_run,omitempty"`
	Submission        feedback.Submission   `json:"submission,omitzero"`
	HasFeedbackBundle bool                  `json:"has_feedback_bundle,omitempty"`
	FeedbackBundleKey string                `json:"feedback_bundle_key,omitempty"`
	FeedbackBundleB64 string                `json:"feedback_bundle_b64,omitempty"`
	Title             string                `json:"title,omitempty"`
	Disposition       string                `json:"disposition,omitempty"`
	MatchedIssueID    string                `json:"matched_issue_id,omitempty"`
	Verdict           feedbackTriageVerdict `json:"verdict,omitzero"`
	IssueID           string                `json:"issue_id,omitempty"`
	IssueURL          string                `json:"issue_url,omitempty"`
	ShortCircuited    bool                  `json:"short_circuited,omitempty"`
	DuplicateDelivery bool                  `json:"duplicate_delivery,omitempty"`
	Summary           string                `json:"summary,omitempty"`
	ModelsByRole      map[string]string     `json:"models_by_role,omitempty"`
	Trace             []string              `json:"trace,omitempty"`
}

func feedbackFlowConcurrency() hatchet.Concurrency {
	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	return hatchet.Concurrency{
		Expression:    "input.project",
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

func Register(client *hatchet.Client, rt workflowrt.Runtime) hatchet.WorkflowBase {
	return New(rt).Register(client)
}

func (f Flow) Register(client *hatchet.Client) hatchet.WorkflowBase {
	rt := f.Runtime
	wf := client.NewWorkflow(
		feedback.WorkflowName,
		hatchet.WithWorkflowConcurrency(feedbackFlowConcurrency()),
	)

	ingestTask := wf.NewDurableTask("ingest-and-persist", func(ctx hatchet.DurableContext, raw feedback.TriggerPayload) (feedbackFlowState, error) {
		return handleFeedbackIngest(ctx, raw, rt)
	}, f.SandboxTaskOpts()...)

	triageTask := wf.NewDurableTask("triage-submission", func(ctx hatchet.DurableContext, raw feedback.TriggerPayload) (feedbackFlowState, error) {
		return handleFeedbackTriage(ctx, raw, ingestTask, rt)
	}, f.SandboxTaskOpts(ingestTask)...)

	wf.NewDurableTask("record-triage", func(ctx hatchet.DurableContext, raw feedback.TriggerPayload) (feedbackFlowState, error) {
		return handleFeedbackRecord(ctx, raw, triageTask, rt)
	}, f.SandboxTaskOpts(triageTask)...)

	return wf
}

func handleFeedbackIngest(
	ctx hatchet.DurableContext,
	in feedback.TriggerPayload,
	rt workflowrt.Runtime,
) (feedbackFlowState, error) {
	rawProject := strings.TrimSpace(in.Project)
	source := strings.ToLower(strings.TrimSpace(in.Source))
	submissionID := strings.TrimSpace(in.SubmissionID)
	if rawProject == "" || source == "" || submissionID == "" {
		return feedbackFlowState{}, errors.New("ingest-and-persist: project, source, and submission_id are required")
	}

	canonicalProject, cfg, ok := lookupFeedbackProject(rt.Projects, rawProject)
	if !ok {
		return feedbackFlowState{}, fmt.Errorf("ingest-and-persist: unknown project %q", rawProject)
	}
	srcCfg, ok := cfg.Feedback.SourceConfig(source)
	if !ok {
		return feedbackFlowState{}, fmt.Errorf("ingest-and-persist: feedback source %q is not enabled for project %q", source, canonicalProject)
	}

	state := feedbackFlowState{
		Project:      canonicalProject,
		Repo:         cfg.Repo,
		BaseBranch:   cmp.Or(strings.TrimSpace(cfg.BaseBranch), "main"),
		Source:       source,
		SubmissionID: submissionID,
		Kind:         cmp.Or(strings.ToLower(strings.TrimSpace(in.Kind)), feedback.KindReport),
		DryRun:       in.DryRun,
	}

	shortCircuited, err := checkFeedbackIdempotency(ctx, rt, &state)
	if err != nil {
		return state, err
	}
	if shortCircuited {
		return state, nil
	}

	adapter, err := resolveFeedbackSource(rt, canonicalProject, source, srcCfg)
	if err != nil {
		return state, fmt.Errorf("ingest-and-persist: %w", err)
	}

	trig := in
	trig.Project = canonicalProject
	trig.Source = source
	trig.SubmissionID = submissionID
	sub, err := adapter.FetchSubmission(ctx, trig)
	if err != nil {
		return state, fmt.Errorf("ingest-and-persist: fetch %s submission %q: %w", source, submissionID, err)
	}

	sub.Source = cmp.Or(strings.ToLower(strings.TrimSpace(sub.Source)), source)
	sub.SubmissionID = cmp.Or(strings.TrimSpace(sub.SubmissionID), submissionID)
	sub.Kind = cmp.Or(strings.ToLower(strings.TrimSpace(sub.Kind)), state.Kind)
	sub.Screenshots = normalizeFeedbackScreenshots(sub.Screenshots)
	state.Kind = sub.Kind

	if err := uploadFeedbackScreenshotsToLinear(ctx, rt.Linear, in.DryRun, sub.Screenshots); err != nil {
		return state, err
	}
	if err := persistFeedbackBundle(rt.TrajectoryDir, sub, &state); err != nil {
		return state, fmt.Errorf("ingest-and-persist: %w", err)
	}

	state.Submission = boundSubmissionForWorkflowState(sub)
	state.Trace = append(state.Trace, "ingest:persisted")
	return state, nil
}

func checkFeedbackIdempotency(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	state *feedbackFlowState,
) (bool, error) {
	seen, seenOK, err := feedback.CheckSeen(rt.TrajectoryDir, state.Project, state.Source, state.SubmissionID)
	if err != nil {
		return false, fmt.Errorf("ingest-and-persist: check seen-ledger: %w", err)
	}
	if seenOK && seen != nil {
		state.ShortCircuited = true
		state.DuplicateDelivery = true
		state.Disposition = seen.Disposition
		state.IssueID = seen.IssueID
		state.IssueURL = seen.IssueURL
		state.Summary = fmt.Sprintf("duplicate delivery short-circuited via seen-ledger (%s:%s)", state.Source, state.SubmissionID)
		state.Trace = append(state.Trace, "ingest:duplicate-seen-ledger")
		workflowrt.SafeLog(ctx, fmt.Sprintf("[feedback] %s %s:%s already in seen-ledger; short-circuiting", state.Project, state.Source, state.SubmissionID))
		return true, nil
	}

	finder, ok := rt.Linear.(linearMarkerFinder)
	if !ok || rt.Linear == nil {
		return false, nil
	}
	marker := feedback.DedupeMarker(state.Source, state.SubmissionID)
	since := rt.Now().Add(-feedbackDedupWindow)
	found, foundOK, err := finder.FindIssueWithMarker(ctx, state.Project, marker, since)
	if err != nil {
		return false, fmt.Errorf("ingest-and-persist: check Linear dedup marker: %w", err)
	}
	if !foundOK || found == nil {
		return false, nil
	}

	state.ShortCircuited = true
	state.DuplicateDelivery = true
	state.IssueID = cmp.Or(strings.TrimSpace(found.Identifier), strings.TrimSpace(found.ID))
	state.IssueURL = strings.TrimSpace(found.URL)
	state.Summary = fmt.Sprintf("duplicate delivery short-circuited via Linear marker on %s", state.IssueID)
	if !state.DryRun {
		if recErr := feedback.RecordSeen(rt.TrajectoryDir, feedback.SeenEntry{
			Project:      state.Project,
			Source:       state.Source,
			SubmissionID: state.SubmissionID,
			IssueID:      state.IssueID,
			IssueURL:     state.IssueURL,
			ProcessedAt:  rt.Now().UTC().Format(time.RFC3339),
		}); recErr != nil {
			workflowrt.SafeLog(ctx, fmt.Sprintf("[feedback] record seen-ledger after marker match failed (non-fatal): %v", recErr))
		}
	}
	state.Trace = append(state.Trace, "ingest:duplicate-linear-marker")
	workflowrt.SafeLog(ctx, fmt.Sprintf("[feedback] %s %s:%s matched Linear marker on %s; short-circuiting", state.Project, state.Source, state.SubmissionID, state.IssueID))
	return true, nil
}

func handleFeedbackTriage(
	ctx hatchet.DurableContext,
	in feedback.TriggerPayload,
	parent *hatchet.Task,
	rt workflowrt.Runtime,
) (feedbackFlowState, error) {
	state, err := readFeedbackParentState(ctx, parent)
	if err != nil {
		return feedbackFlowState{}, err
	}
	state.DryRun = state.DryRun || in.DryRun
	if state.ShortCircuited {
		state.Trace = append(state.Trace, "triage:short-circuited")
		return state, nil
	}
	if rt.Sandbox == nil {
		return state, errors.New("triage-submission: sandbox runner is not configured")
	}

	canonicalProject, cfg, ok := lookupFeedbackProject(rt.Projects, state.Project)
	if !ok {
		return state, fmt.Errorf("triage-submission: unknown project %q", state.Project)
	}
	state.Project = canonicalProject

	resolvedModel, err := rt.ResolveSingleRoleModel(state.Project, cfg.Models, models.RoleFeedbackTriager, in.Model)
	if err != nil {
		return state, fmt.Errorf("triage-submission: resolve model: %w", err)
	}
	state.ModelsByRole = map[string]string{
		models.RoleFeedbackTriager: resolvedModel.ID,
	}

	existingIssues, existingJSON, err := fetchFeedbackExistingIssues(ctx, rt, state.Project)
	if err != nil {
		return state, fmt.Errorf("triage-submission: %w", err)
	}

	workspaceJobID, rootfsImage, err := checkoutFeedbackFirecrackerWorkspace(ctx, rt, cfg, &state)
	if err != nil {
		return state, fmt.Errorf("triage-submission: %w", err)
	}

	manifest, workspaceJobID, err := materializeFeedbackBundleInFirecracker(ctx, rt, workspaceJobID, rootfsImage, &state)
	if err != nil {
		return state, fmt.Errorf("triage-submission: %w", err)
	}

	verdict, err := executeIsolatedFeedbackTriageStep(
		ctx, rt, cfg, resolvedModel, workspaceJobID, rootfsImage, existingJSON, manifest, &state,
	)
	if err != nil {
		return state, err
	}

	applyValidatedTriageVerdict(&state, verdict, existingIssues)
	return state, nil
}

func checkoutFeedbackFirecrackerWorkspace(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	cfg linear.ProjectConfig,
	state *feedbackFlowState,
) (string, string, error) {
	cloneURL, err := resolveFeedbackFirecrackerCloneURL(state.Project, cfg)
	if err != nil {
		return "", "", err
	}
	pState := workflowrt.ProjectDevFlowState(cfg)
	checkoutRes, err := rt.Sandbox.RunStep(ctx, "feedback-checkout", 1, microvm.Request{
		Command:     buildFeedbackCheckoutCommand(cloneURL, state.BaseBranch),
		Credentials: []string{pState.GitCredential()},
	})
	if err != nil {
		return "", "", fmt.Errorf("clone %s (%s): %w", cfg.Repo, state.BaseBranch, err)
	}
	if sha := workflowrt.ParseHeadSHA(checkoutRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if count := parseHeadCommitCount(checkoutRes.Stdout); count > 0 {
		state.HeadCommitCount = count
	}
	state.Trace = append(state.Trace, "triage:checkout")

	var rootfsImage string
	if !pState.UsesMacOSCodeRunner() && strings.TrimSpace(cfg.Dockerfile) != "" {
		rootfsImage, err = rt.EnsureProjectImage(ctx, checkoutRes.ID, cfg.Repo, cfg.Dockerfile)
		if err != nil {
			return "", "", fmt.Errorf("ensure rootfs image for %s: %w", cfg.Repo, err)
		}
	}
	return checkoutRes.ID, rootfsImage, nil
}

func executeIsolatedFeedbackTriageStep(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	cfg linear.ProjectConfig,
	resolvedModel models.ResolvedModel,
	workspaceJobID, rootfsImage, existingJSON string,
	manifest feedbackArchiveManifest,
	state *feedbackFlowState,
) (feedbackTriageVerdict, error) {
	projDelta, err := rt.LoadRepoProjectDeltaForRemote(ctx, cfg.GitProvider, cfg.GitRemote, cfg.Repo, state.BaseBranch)
	if err != nil {
		return feedbackTriageVerdict{}, fmt.Errorf("triage-submission: load repo .hatchery/ delta: %w", err)
	}
	promptData := buildFeedbackTriagerPromptData(*state, cfg, manifest, existingJSON)
	promptData.DesignSystemPath = cmp.Or(strings.TrimSpace(promptData.DesignSystemPath), strings.TrimSpace(projDelta.Config.UIDesign.DesignSystemPath))
	promptData.ScreensPath = cmp.Or(strings.TrimSpace(promptData.ScreensPath), strings.TrimSpace(projDelta.Config.UIDesign.ScreensPath))
	promptText, err := rt.RenderStagePrompt(
		prompts.FeedbackTriager,
		promptData,
		cfg.EffectivePlatform(),
		projDelta,
	)
	if err != nil {
		return feedbackTriageVerdict{}, fmt.Errorf("triage-submission: %w", err)
	}

	triageRT := rt.WithProjectImage(rootfsImage)
	_, out, err := workflowrt.RunExploratoryAgyStep(ctx, triageRT, workflowrt.AgyStepSpec{
		Workflow:    feedback.WorkflowName,
		Stage:       "feedback-triage",
		Cycle:       1,
		Model:       workflowrt.FormatExecutionModel(resolvedModel),
		Mode:        workflowrt.AgyModePlan,
		Credentials: nil,
		PromptName:  prompts.FeedbackTriager,
		Prompt:      promptText,
		JSONSchema:  prompts.FeedbackTriageVerdictSchema,
		ResumeFrom:  workspaceJobID,
		Image:       rootfsImage,
		IssueID:     state.SubmissionID,
		Repo:        state.Repo,
	})
	if err != nil {
		return feedbackTriageVerdict{}, fmt.Errorf("triage-submission: %w", err)
	}
	verdict, err := parseAgyFeedbackTriageVerdict(out)
	if err != nil {
		return feedbackTriageVerdict{}, fmt.Errorf("triage-submission: %w", err)
	}
	return verdict, nil
}

func handleFeedbackRecord(
	ctx hatchet.DurableContext,
	in feedback.TriggerPayload,
	parent *hatchet.Task,
	rt workflowrt.Runtime,
) (feedbackFlowState, error) {
	state, err := readFeedbackParentState(ctx, parent)
	if err != nil {
		return feedbackFlowState{}, err
	}
	state.DryRun = state.DryRun || in.DryRun
	if state.ShortCircuited {
		state.Trace = append(state.Trace, "record:short-circuited")
		return state, nil
	}
	if state.DryRun {
		state.Trace = append(state.Trace, "record:dry-run")
		return state, nil
	}

	canonicalProject, cfg, ok := lookupFeedbackProject(rt.Projects, state.Project)
	if !ok {
		return state, fmt.Errorf("record-triage: unknown project %q", state.Project)
	}
	state.Project = canonicalProject

	intakeState := cfg.Feedback.EffectiveIntakeState()
	if err := validateFeedbackIntakeGuardrail(state.Project, intakeState, cfg.TriggerStates); err != nil {
		return state, fmt.Errorf("record-triage: %w", err)
	}

	marker := feedback.DedupeMarker(state.Source, state.SubmissionID)
	if err := recordFeedbackDispositionInLinear(ctx, rt, cfg, intakeState, marker, &state); err != nil {
		return state, err
	}

	if err := feedback.RecordSeen(rt.TrajectoryDir, feedback.SeenEntry{
		Project:      state.Project,
		Source:       state.Source,
		SubmissionID: state.SubmissionID,
		Disposition:  state.Disposition,
		IssueID:      state.IssueID,
		IssueURL:     state.IssueURL,
		ProcessedAt:  rt.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return state, fmt.Errorf("record-triage: record seen-ledger: %w", err)
	}

	maybeNotifyFeedbackWebhook(ctx, rt, cfg.Feedback.NotifyWebhookURL, &state)
	postFeedbackTriagedScore(ctx, rt, state)
	return state, nil
}

func recordFeedbackDispositionInLinear(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	cfg linear.ProjectConfig,
	intakeState, marker string,
	state *feedbackFlowState,
) error {
	var (
		matchedIssue linear.Issue
		hasMatched   bool
	)
	if state.MatchedIssueID != "" &&
		(state.Disposition == feedbackDispositionDuplicate || state.Disposition == feedbackDispositionAlreadyFixed) {
		var err error
		matchedIssue, hasMatched, err = resolveMatchedLinearIssue(ctx, rt.Linear, state.MatchedIssueID)
		if err != nil {
			return fmt.Errorf("record-triage: fetch matched issue %s: %w", state.MatchedIssueID, err)
		}
	}

	if state.Disposition == feedbackDispositionDuplicate && !hasMatched {
		state.MatchedIssueID = ""
		state.Verdict.MatchedIssueID = ""
		state.Disposition = fallbackDispositionForUnmatchedDuplicate(state.Kind, state.Verdict)
		state.Verdict.Disposition = state.Disposition
		state.Title = cmp.Or(strings.TrimSpace(state.Title), synthesizeFeedbackFallbackTitle(*state))
	}

	switch state.Disposition {
	case feedbackDispositionNewBug, feedbackDispositionNewFeature, feedbackDispositionNewImprovement:
		return createFeedbackIntakeIssue(ctx, rt.Linear, cfg, intakeState, marker, state)
	case feedbackDispositionDuplicate:
		return createLinkedFeedbackIntakeIssue(ctx, rt.Linear, cfg, intakeState, matchedIssue, marker, state)
	case feedbackDispositionAlreadyFixed:
		if hasMatched {
			return postFeedbackAlreadyFixedComment(ctx, rt.Linear, matchedIssue, marker, state)
		}
		workflowrt.SafeLog(ctx, fmt.Sprintf("[feedback] %s %s:%s already fixed (%s) with no matching Linear issue; skipping Linear clutter",
			state.Project, state.Source, state.SubmissionID, cmp.Or(state.Verdict.FixedInRef, "base branch")))
		state.Trace = append(state.Trace, "record:already-fixed-no-issue")
		return nil
	case feedbackDispositionNonActionable:
		workflowrt.SafeLog(ctx, fmt.Sprintf("[feedback] %s %s:%s classified non-actionable; skipping Linear clutter: %s",
			state.Project, state.Source, state.SubmissionID, state.Summary))
		state.Trace = append(state.Trace, "record:non-actionable")
		return nil
	default:
		return fmt.Errorf("record-triage: unsupported disposition %q", state.Disposition)
	}
}
