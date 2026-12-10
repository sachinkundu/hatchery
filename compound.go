package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/langfuse"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
)

const (
	compoundFlowWorkflowName   = "compound-flow"
	compoundCronEnv            = "HATCHERY_COMPOUND_CRON"
	defaultCompoundCron        = "0 3 * * *"
	defaultCompoundModel       = "gemini-4-neon-high"
	defaultMaxNetAgentsMDLines = 25
	defaultMaxTokenDeltaPct    = 15.0
	compoundDigestSandboxPath  = "${TMPDIR:-/tmp}/hatchery-friction-digest.json"
	defaultEvalsDir            = "/opt/hatchery/evals"
	defaultEvalsJobsDir        = "/var/lib/hatchery-evals/jobs"
)

type langfuseFrictionMiner interface {
	MineFrictionDigests(ctx context.Context, opts langfuse.MineOptions) ([]langfuse.FrictionDigest, error)
}

type harborEvalGateRequest struct {
	RunDate          string
	Attempt          int
	Repo             string
	BaseBranch       string
	CompoundBranch   string
	Model            string
	Tiers            []string
	Tasks            []string
	MaxTokenDeltaPct float64
	BaselineTarB64   string
	CandidateTarB64  string
	NewCompoundTasks []string
}

type harborEvalGateResponse struct {
	Passed      bool
	GateReasons []string
	Scorecard   harborScorecard
	ScorecardMD string
}

type harborEvalGateRunner func(ctx context.Context, req harborEvalGateRequest) (harborEvalGateResponse, error)

type harborScorecardSummary struct {
	TotalTasks          int `json:"total_tasks"`
	BaselinePassed      int `json:"baseline_passed"`
	BaselineTotal       int `json:"baseline_total"`
	CandidatePassed     int `json:"candidate_passed"`
	CandidateTotal      int `json:"candidate_total"`
	BaselineTotalTokens int `json:"baseline_total_tokens"`
	CandidateTotalToken int `json:"candidate_total_tokens"`
}

type harborScorecardTaskRow struct {
	TaskID            string   `json:"task_id"`
	Tier              string   `json:"tier"`
	Status            string   `json:"status"`
	BaselineReward    *float64 `json:"baseline_reward"`
	CandidateReward   *float64 `json:"candidate_reward"`
	BaselinePassed    *bool    `json:"baseline_passed"`
	CandidatePassed   bool     `json:"candidate_passed"`
	BaselineTokens    *int     `json:"baseline_tokens"`
	CandidateTokens   *int     `json:"candidate_tokens"`
	TokenDeltaPct     *float64 `json:"token_delta_pct"`
	BaselineDuration  float64  `json:"baseline_duration_s,omitempty"`
	CandidateDuration float64  `json:"candidate_duration_s,omitempty"`
}

type harborScorecard struct {
	Passed             bool                     `json:"passed"`
	GateReasons        []string                 `json:"gate_reasons,omitempty"`
	BaselineRef        string                   `json:"baseline_ref,omitempty"`
	CandidateRef       string                   `json:"candidate_ref,omitempty"`
	BaselineRunName    string                   `json:"baseline_run_name,omitempty"`
	CandidateRunName   string                   `json:"candidate_run_name,omitempty"`
	Regressions        []map[string]any         `json:"regressions,omitempty"`
	NewTaskFailures    []map[string]any         `json:"new_task_failures,omitempty"`
	Improvements       []map[string]any         `json:"improvements,omitempty"`
	MedianTokenDelta   float64                  `json:"median_token_delta_pct"`
	MaxTokenDeltaPct   float64                  `json:"max_token_delta_pct"`
	LangfuseCompareURL string                   `json:"langfuse_compare_url,omitempty"`
	Summary            harborScorecardSummary   `json:"summary"`
	Tasks              []harborScorecardTaskRow `json:"tasks,omitempty"`
}

type compoundFlowInput struct {
	LookbackHours         int      `json:"lookback_hours,omitempty"`
	Repos                 []string `json:"repos,omitempty"`
	MinPatternOccurrences int      `json:"min_pattern_occurrences,omitempty"`
	MaxNetAgentsMDLines   int      `json:"max_net_agents_md_lines,omitempty"`
	MaxTokenDeltaPct      float64  `json:"max_token_delta_pct,omitempty"`
	Model                 string   `json:"model,omitempty"`
	EvalTiers             []string `json:"eval_tiers,omitempty"`
	EvalTasks             []string `json:"eval_tasks,omitempty"`
	OpenDraftOnFail       bool     `json:"open_draft_on_fail,omitempty"`
	DryRun                bool     `json:"dry_run,omitempty"`
}

func (in compoundFlowInput) withDefaults() compoundFlowInput {
	if in.LookbackHours <= 0 {
		in.LookbackHours = langfuse.DefaultLookbackHours
	}
	if in.MinPatternOccurrences <= 0 {
		in.MinPatternOccurrences = langfuse.DefaultMinPatternOccurrences
	}
	if in.MaxNetAgentsMDLines <= 0 {
		in.MaxNetAgentsMDLines = defaultMaxNetAgentsMDLines
	}
	if in.MaxTokenDeltaPct <= 0 {
		in.MaxTokenDeltaPct = defaultMaxTokenDeltaPct
	}
	in.Model = strings.TrimSpace(in.Model)
	return in
}

type compoundProposal struct {
	Summary          string   `json:"summary"`
	TargetLayer      string   `json:"target_layer"`
	ChangedFiles     []string `json:"changed_files"`
	RegressionTaskID string   `json:"regression_task_id,omitempty"`
	Rationale        string   `json:"rationale"`
}

type compoundTargetState struct {
	Project          string                  `json:"project"`
	Repo             string                  `json:"repo"`
	BaseBranch       string                  `json:"base_branch"`
	CompoundBranch   string                  `json:"compound_branch"`
	HeadSHA          string                  `json:"head_sha,omitempty"`
	RootfsImage      string                  `json:"rootfs_image,omitempty"`
	WorkspaceJobID   string                  `json:"workspace_job_id,omitempty"`
	Digest           langfuse.FrictionDigest `json:"digest"`
	Proposal         compoundProposal        `json:"proposal,omitzero"`
	ChangedFiles     []string                `json:"changed_files,omitempty"`
	AgentsMDNetDelta int                     `json:"agents_md_net_delta,omitempty"`
	NewCompoundTasks []string                `json:"new_compound_tasks,omitempty"`
	BaselineTarB64   string                  `json:"baseline_tar_b64,omitempty"`
	CandidateTarB64  string                  `json:"candidate_tar_b64,omitempty"`
	EvalAttempts     int                     `json:"eval_attempts,omitempty"`
	EvalPassed       bool                    `json:"eval_passed,omitempty"`
	Scorecard        harborScorecard         `json:"scorecard,omitzero"`
	ScorecardMD      string                  `json:"scorecard_md,omitempty"`
	PRNumber         int                     `json:"pr_number,omitempty"`
	PRURL            string                  `json:"pr_url,omitempty"`
	PRDraft          bool                    `json:"pr_draft,omitempty"`
	SkippedReason    string                  `json:"skipped_reason,omitempty"`
}

type compoundFlowState struct {
	RunDate        string                `json:"run_date"`
	DryRun         bool                  `json:"dry_run,omitempty"`
	ActionRequired bool                  `json:"action_required"`
	Targets        []compoundTargetState `json:"targets,omitempty"`
	Trace          []string              `json:"trace,omitempty"`
}

type compoundProjectBinding struct {
	Name   string
	Config linear.ProjectConfig
}

func compoundFlowConcurrency() hatchet.Concurrency {
	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	return hatchet.Concurrency{
		Expression:    "'compound-flow'",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	}
}

func resolveCompoundCron(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultCompoundCron, true
	}
	if strings.EqualFold(trimmed, "off") || strings.EqualFold(trimmed, "disabled") || strings.EqualFold(trimmed, "none") {
		return "", false
	}
	return trimmed, true
}

func registerCompoundFlow(client *hatchet.Client, rt devFlowRuntime) hatchet.WorkflowBase {
	opts := []hatchet.WorkflowOption{
		hatchet.WithWorkflowConcurrency(compoundFlowConcurrency()),
	}
	if cronExpr, enabled := resolveCompoundCron(os.Getenv(compoundCronEnv)); enabled {
		opts = append(opts, hatchet.WithWorkflowCron(cronExpr))
	}
	wf := client.NewWorkflow(compoundFlowWorkflowName, opts...)

	mineTraces := wf.NewDurableTask("mine-traces", func(ctx hatchet.DurableContext, raw compoundFlowInput) (compoundFlowState, error) {
		return handleMineTraces(ctx, raw, rt)
	}, sandboxTaskOpts()...)

	proposeCompound := wf.NewDurableTask("propose-compound", func(ctx hatchet.DurableContext, raw compoundFlowInput) (compoundFlowState, error) {
		return handleProposeCompound(ctx, raw, mineTraces, rt)
	}, sandboxTaskOpts(mineTraces)...)

	evalGate := wf.NewDurableTask("eval-gate", func(ctx hatchet.DurableContext, raw compoundFlowInput) (compoundFlowState, error) {
		return handleEvalGate(ctx, raw, proposeCompound, rt)
	}, sandboxTaskOpts(proposeCompound)...)

	wf.NewDurableTask("open-compound-pr", func(ctx hatchet.DurableContext, raw compoundFlowInput) (compoundFlowState, error) {
		return handleOpenCompoundPR(ctx, raw, evalGate, rt)
	}, sandboxTaskOpts(evalGate)...)

	return wf
}

func handleMineTraces(ctx hatchet.DurableContext, raw compoundFlowInput, rt devFlowRuntime) (compoundFlowState, error) {
	in := raw.withDefaults()
	now := rt.now().UTC()
	runDate := now.Format("2006-01-02")
	state := compoundFlowState{
		RunDate: runDate,
		DryRun:  in.DryRun,
	}

	if rt.langfuseMiner == nil {
		return state, errors.New("mine-traces: langfuse miner is not configured")
	}
	bindings, err := resolveCompoundProjectBindings(rt.projects, in.Repos)
	if err != nil {
		return state, err
	}
	if len(bindings) == 0 {
		ctx.Log("[compound] 0 configured repositories for compound-flow; skipping")
		state.Trace = append(state.Trace, "mine-traces:no-repos")
		return state, nil
	}

	repoNames := make([]string, 0, len(bindings))
	byRepo := make(map[string]compoundProjectBinding, len(bindings))
	for _, b := range bindings {
		repoNames = append(repoNames, b.Config.Repo)
		byRepo[strings.ToLower(strings.TrimSpace(b.Config.Repo))] = b
	}

	digests, err := rt.langfuseMiner.MineFrictionDigests(ctx, langfuse.MineOptions{
		Now:                   now,
		LookbackHours:         in.LookbackHours,
		Repos:                 repoNames,
		MinPatternOccurrences: in.MinPatternOccurrences,
	})
	if err != nil {
		return state, fmt.Errorf("mine-traces: %w", err)
	}

	for _, d := range digests {
		if !d.ActionRequired {
			continue
		}
		binding, ok := byRepo[strings.ToLower(strings.TrimSpace(d.Repo))]
		if !ok {
			continue
		}
		baseBranch := cmp.Or(strings.TrimSpace(binding.Config.BaseBranch), "main")
		state.Targets = append(state.Targets, compoundTargetState{
			Project:        binding.Name,
			Repo:           binding.Config.Repo,
			BaseBranch:     baseBranch,
			CompoundBranch: "hatchery/compound-" + runDate,
			Digest:         d,
		})
	}

	if len(state.Targets) == 0 {
		ctx.Log(fmt.Sprintf("[compound] no actionable friction patterns in last %dh; short-circuiting", in.LookbackHours))
		state.Trace = append(state.Trace, "mine-traces:no-action")
		return state, nil
	}

	state.ActionRequired = true
	state.Trace = append(state.Trace, fmt.Sprintf("mine-traces:targets=%d", len(state.Targets)))
	return state, nil
}

func resolveCompoundProjectBindings(registry map[string]linear.ProjectConfig, requested []string) ([]compoundProjectBinding, error) {
	sortedKeys := slices.Sorted(maps.Keys(registry))
	if len(requested) == 0 {
		out := make([]compoundProjectBinding, 0, len(sortedKeys))
		for _, k := range sortedKeys {
			cfg := registry[k]
			if strings.TrimSpace(cfg.Repo) != "" {
				out = append(out, compoundProjectBinding{Name: k, Config: cfg})
			}
		}
		return out, nil
	}

	if len(registry) == 0 {
		return nil, errors.New("mine-traces: project registry is not configured")
	}

	seen := make(map[string]bool, len(requested))
	out := make([]compoundProjectBinding, 0, len(requested))
	for _, raw := range requested {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		key, cfg, ok := lookupCompoundBinding(registry, sortedKeys, trimmed)
		if !ok {
			return nil, fmt.Errorf("mine-traces: unknown repo or project %q", trimmed)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, compoundProjectBinding{Name: key, Config: cfg})
	}
	return out, nil
}

func lookupCompoundBinding(registry map[string]linear.ProjectConfig, sortedKeys []string, target string) (string, linear.ProjectConfig, bool) {
	if cfg, exact := registry[target]; exact {
		return target, cfg, true
	}
	for _, k := range sortedKeys {
		cfg := registry[k]
		if strings.EqualFold(strings.TrimSpace(k), target) || strings.EqualFold(strings.TrimSpace(cfg.Repo), target) {
			return k, cfg, true
		}
	}
	return "", linear.ProjectConfig{}, false
}

func handleProposeCompound(ctx hatchet.DurableContext, raw compoundFlowInput, parent *hatchet.Task, rt devFlowRuntime) (compoundFlowState, error) {
	state, err := readCompoundParentState(ctx, parent)
	if err != nil {
		return compoundFlowState{}, err
	}
	if !state.ActionRequired || len(state.Targets) == 0 {
		state.Trace = append(state.Trace, "propose-compound:skipped")
		return state, nil
	}

	in := raw.withDefaults()
	for i := range state.Targets {
		if err := proposeCompoundForTarget(ctx, rt, in, state.RunDate, &state.Targets[i], "", 1); err != nil {
			return state, err
		}
		state.Trace = append(state.Trace, fmt.Sprintf("propose-compound:%s:files=%d", state.Targets[i].Repo, len(state.Targets[i].ChangedFiles)))
	}
	return state, nil
}

func proposeCompoundForTarget(
	ctx hatchet.Context,
	rt devFlowRuntime,
	in compoundFlowInput,
	runDate string,
	target *compoundTargetState,
	evalFeedback string,
	attempt int,
) error {
	cfg, ok := rt.projects[target.Project]
	if !ok {
		return fmt.Errorf("propose-compound: unknown project %q", target.Project)
	}
	if rt.sandbox == nil {
		return errors.New("propose-compound: sandbox runner is not configured")
	}

	hasEvalsDir, isHatcheryRepo, err := prepareCompoundSandboxWorkspace(ctx, rt, cfg, target, attempt)
	if err != nil {
		return err
	}
	stepRT := rt.withProjectImage(target.RootfsImage)

	digestBytes, err := langfuse.MarshalBoundedDigest(target.Digest, langfuse.MaxFrictionDigestBytes)
	if err != nil {
		return fmt.Errorf("propose-compound: marshal friction digest: %w", err)
	}

	designSystemPath, _ := allowedDesignSystemCompoundPath(cfg.UIDesign)
	promptText, err := stepRT.renderPrompt(prompts.Compounder, prompts.CompounderData{
		Repo:                target.Repo,
		BaseBranch:          target.BaseBranch,
		CompoundBranch:      target.CompoundBranch,
		RunDate:             runDate,
		MaxNetAgentsMDLines: in.MaxNetAgentsMDLines,
		HasEvalsDir:         hasEvalsDir,
		IsHatcheryRepo:      isHatcheryRepo,
		DigestPath:          compoundDigestSandboxPath,
		DigestJSON:          string(digestBytes),
		EvalFeedback:        evalFeedback,
		IOSUIDesignEnabled:  cfg.UIDesign.HasIOSMobbinUIDesign(),
		DesignSystemPath:    designSystemPath,
	})
	if err != nil {
		return err
	}

	resolvedModel, err := resolveCompoundModel(stepRT, in.Model, target.Project, cfg)
	if err != nil {
		return fmt.Errorf("propose-compound %s: %w", target.Repo, err)
	}

	res, out, err := runCompoundAgyStep(ctx, stepRT, agyStepSpec{
		Workflow:   compoundFlowWorkflowName,
		Stage:      "propose-compound",
		Cycle:      attempt,
		Model:      formatExecutionModel(resolvedModel),
		Mode:       agyModeAuto,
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
		return err
	}

	proposal, err := parseAgyCompoundProposal(out)
	if err != nil {
		return fmt.Errorf("propose-compound %s: %w", target.Repo, err)
	}
	target.Proposal = proposal

	return inspectAndValidateCompoundChanges(ctx, stepRT, in, cfg.UIDesign, target, attempt)
}

func prepareCompoundSandboxWorkspace(
	ctx hatchet.Context,
	codeRT devFlowRuntime,
	cfg linear.ProjectConfig,
	target *compoundTargetState,
	attempt int,
) (bool, bool, error) {
	digestBytes, err := langfuse.MarshalBoundedDigest(target.Digest, langfuse.MaxFrictionDigestBytes)
	if err != nil {
		return false, false, fmt.Errorf("propose-compound: marshal digest: %w", err)
	}

	if attempt == 1 || strings.TrimSpace(target.WorkspaceJobID) == "" {
		return checkoutCompoundWorkspace(ctx, codeRT, cfg, target, attempt, digestBytes)
	}

	cmd := buildCompoundRetryPrepCommand(digestBytes)
	stepRT := codeRT.withProjectImage(target.RootfsImage)
	res, err := stepRT.sandbox.RunStep(ctx, "compound-retry-prep", attempt, microvm.Request{
		Command:    cmd,
		ResumeFrom: target.WorkspaceJobID,
		Image:      target.RootfsImage,
	})
	if err != nil {
		return false, false, fmt.Errorf("propose-compound: retry prep %s: %w", target.Repo, err)
	}
	if res.ID != "" {
		target.WorkspaceJobID = res.ID
	}
	return parseBoolMarker(res.Stdout, "HAS_EVALS_DIR="), parseBoolMarker(res.Stdout, "IS_HATCHERY_REPO="), nil
}

func checkoutCompoundWorkspace(
	ctx hatchet.Context,
	codeRT devFlowRuntime,
	cfg linear.ProjectConfig,
	target *compoundTargetState,
	attempt int,
	digestBytes []byte,
) (bool, bool, error) {
	cloneURL, err := resolveCompoundCloneURL(target.Project, cfg)
	if err != nil {
		return false, false, err
	}
	pState := projectDevFlowState(cfg)
	cmd := buildCompoundCheckoutCommand(cloneURL, target.BaseBranch, target.CompoundBranch, cfg.GitAuthor.Name, cfg.GitAuthor.Email, digestBytes)
	res, err := codeRT.sandbox.RunStep(ctx, "compound-checkout", attempt, microvm.Request{
		Command:     cmd,
		Credentials: []string{pState.gitCredential()},
	})
	if err != nil {
		return false, false, fmt.Errorf("propose-compound: checkout %s: %w", target.Repo, err)
	}
	target.WorkspaceJobID = res.ID
	if sha := parseHeadSHA(res.Stdout); sha != "" {
		target.HeadSHA = sha
	}
	if !pState.usesMacOSCodeRunner() {
		image, imgErr := codeRT.ensureProjectImage(ctx, target.WorkspaceJobID, target.Repo, cfg.Dockerfile)
		if imgErr != nil {
			return false, false, fmt.Errorf("propose-compound: ensure rootfs image for %s: %w", target.Repo, imgErr)
		}
		target.RootfsImage = image
	}
	return parseBoolMarker(res.Stdout, "HAS_EVALS_DIR="), parseBoolMarker(res.Stdout, "IS_HATCHERY_REPO="), nil
}

func inspectAndValidateCompoundChanges(
	ctx hatchet.Context,
	codeRT devFlowRuntime,
	in compoundFlowInput,
	uiDesign linear.UIDesignConfig,
	target *compoundTargetState,
	attempt int,
) error {
	var extraPaths []string
	if designPath, ok := allowedDesignSystemCompoundPath(uiDesign); ok {
		extraPaths = append(extraPaths, designPath)
	}
	inspectCmd := buildCompoundInspectCommand(target.BaseBranch, target.CompoundBranch, attempt, extraPaths...)
	res, err := codeRT.sandbox.RunStep(ctx, "compound-inspect", attempt, microvm.Request{
		Command:    inspectCmd,
		ResumeFrom: target.WorkspaceJobID,
		Image:      target.RootfsImage,
	})
	if err != nil {
		return fmt.Errorf("propose-compound: inspect changes on %s: %w", target.Repo, err)
	}
	if res.ID != "" {
		target.WorkspaceJobID = res.ID
	}
	stdout, _ := readFullStepLogs(ctx, codeRT.sandbox, res)

	changedFiles, netDelta, baselineTar, candidateTar := parseCompoundInspectOutput(stdout)
	if err := validateCompoundChangesForProject(changedFiles, netDelta, in.MaxNetAgentsMDLines, uiDesign); err != nil {
		return fmt.Errorf("propose-compound %s: %w", target.Repo, err)
	}

	target.ChangedFiles = changedFiles
	target.AgentsMDNetDelta = netDelta
	target.NewCompoundTasks = extractNewCompoundTaskIDs(changedFiles)
	target.BaselineTarB64 = baselineTar
	target.CandidateTarB64 = candidateTar
	if sha := parseHeadSHA(stdout); sha != "" {
		target.HeadSHA = sha
	}
	return nil
}

func resolveCompoundCloneURL(projectName string, cfg linear.ProjectConfig) (string, error) {
	if vmRemote := strings.TrimSpace(cfg.VMGitRemote); vmRemote != "" {
		return vmRemote, nil
	}
	if remote := strings.TrimSpace(cfg.GitRemote); remote != "" {
		return remote, nil
	}
	return "", fmt.Errorf("project %q requires vm_git_remote or git_remote", projectName)
}

func buildCompoundCheckoutCommand(cloneURL, baseBranch, compoundBranch, authorName, authorEmail string, digestJSON []byte) string {
	b64Digest := base64.StdEncoding.EncodeToString(digestJSON)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git clone --branch %s %s .", shellQuote(baseBranch), shellQuote(cloneURL)),
		fmt.Sprintf("git checkout -B %s", shellQuote(compoundBranch)),
	}
	if strings.TrimSpace(authorName) != "" {
		lines = append(lines, fmt.Sprintf("git config user.name %s", shellQuote(strings.TrimSpace(authorName))))
	}
	if strings.TrimSpace(authorEmail) != "" {
		lines = append(lines, fmt.Sprintf("git config user.email %s", shellQuote(strings.TrimSpace(authorEmail))))
	}
	lines = append(lines,
		`digest_path="${TMPDIR:-/tmp}/hatchery-friction-digest.json"`,
		`mkdir -p "$(dirname "$digest_path")"`,
		fmt.Sprintf(`printf '%%s' %s | base64 -d > "$digest_path"`, shellQuote(b64Digest)),
		`if [ -d evals/tasks ]; then echo "HAS_EVALS_DIR=true"; else echo "HAS_EVALS_DIR=false"; fi`,
		`if [ -d prompts ] && [ -d internal/prompts ]; then echo "IS_HATCHERY_REPO=true"; else echo "IS_HATCHERY_REPO=false"; fi`,
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	)
	return strings.Join(lines, "\n")
}

func buildCompoundRetryPrepCommand(digestJSON []byte) string {
	b64Digest := base64.StdEncoding.EncodeToString(digestJSON)
	return strings.Join([]string{
		"set -eu",
		`digest_path="${TMPDIR:-/tmp}/hatchery-friction-digest.json"`,
		`mkdir -p "$(dirname "$digest_path")"`,
		fmt.Sprintf(`printf '%%s' %s | base64 -d > "$digest_path"`, shellQuote(b64Digest)),
		`if [ -d evals/tasks ]; then echo "HAS_EVALS_DIR=true"; else echo "HAS_EVALS_DIR=false"; fi`,
		`if [ -d prompts ] && [ -d internal/prompts ]; then echo "IS_HATCHERY_REPO=true"; else echo "IS_HATCHERY_REPO=false"; fi`,
	}, "\n")
}

func buildCompoundInspectCommand(baseBranch, compoundBranch string, attempt int, extraPaths ...string) string {
	baseRef := "origin/" + cmp.Or(strings.TrimSpace(baseBranch), "main")
	msg := fmt.Sprintf("chore(compound): apply trace-driven improvements (attempt %d)", attempt)
	archivePaths := []string{
		"AGENTS.md",
		"openspec/config.yaml",
		".agents",
		"prompts",
		"evals/tasks",
		"Makefile",
		".golangci.yml",
		".forgejo/workflows",
	}
	seen := make(map[string]bool, len(archivePaths)+len(extraPaths))
	for _, p := range archivePaths {
		seen[p] = true
	}
	for _, raw := range extraPaths {
		if clean, ok := sanitizeCompoundExtraPath(raw); ok && !seen[clean] {
			seen[clean] = true
			archivePaths = append(archivePaths, clean)
		}
	}
	quotedPaths := make([]string, 0, len(archivePaths))
	for _, p := range archivePaths {
		quotedPaths = append(quotedPaths, shellQuote(p))
	}
	pathArgs := strings.Join(quotedPaths, " ")

	lines := []string{
		"set -eu",
		fmt.Sprintf("git checkout %s", shellQuote(compoundBranch)),
		`git add -A`,
		fmt.Sprintf(`if ! git diff --cached --quiet; then git commit -m %s; fi`, shellQuote(msg)),
		`echo "CHANGED_FILES_START"`,
		fmt.Sprintf(`git diff --name-only %s..HEAD`, shellQuote(baseRef)),
		`echo "CHANGED_FILES_END"`,
		fmt.Sprintf(`net_delta=$(git diff --numstat %s..HEAD -- AGENTS.md | awk '{print ($1 == "-" ? 0 : $1) - ($2 == "-" ? 0 : $2)}')`, shellQuote(baseRef)),
		`printf 'AGENTS_MD_NET_DELTA=%s\n' "${net_delta:-0}"`,
		`base_dir="${TMPDIR:-/tmp}/compound-base" && cand_dir="${TMPDIR:-/tmp}/compound-cand"`,
		`rm -rf "$base_dir" "$cand_dir" && mkdir -p "$base_dir" "$cand_dir"`,
		fmt.Sprintf(`base_files=$(git ls-tree -r --name-only %s -- %s 2>/dev/null || true)`, shellQuote(baseRef), pathArgs),
		`if [ -n "$base_files" ]; then printf '%s\n' "$base_files" | tr '\n' '\0' | xargs -0 git archive ` + shellQuote(baseRef) + ` -- | tar -x -C "$base_dir"; fi`,
		fmt.Sprintf(`for p in %s; do if [ -e "$p" ]; then mkdir -p "$cand_dir/$(dirname "$p")" && cp -a "$p" "$cand_dir/$p"; fi; done`, pathArgs),
		`printf 'BASELINE_TAR_B64=%s\n' "$(tar -czf - -C "$base_dir" . | base64 | tr -d '\n')"`,
		`printf 'CANDIDATE_TAR_B64=%s\n' "$(tar -czf - -C "$cand_dir" . | base64 | tr -d '\n')"`,
		`rm -rf "$base_dir" "$cand_dir"`,
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func parseCompoundInspectOutput(stdout string) ([]string, int, string, string) {
	var changed []string
	inFiles := false
	netDelta := 0
	var baseTar, candTar string

	for rawLine := range strings.SplitSeq(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		switch {
		case line == "CHANGED_FILES_START":
			inFiles = true
		case line == "CHANGED_FILES_END":
			inFiles = false
		case inFiles && line != "":
			changed = append(changed, line)
		case strings.HasPrefix(line, "AGENTS_MD_NET_DELTA="):
			val := strings.TrimSpace(strings.TrimPrefix(line, "AGENTS_MD_NET_DELTA="))
			if n, err := strconv.Atoi(val); err == nil {
				netDelta = n
			}
		case strings.HasPrefix(line, "BASELINE_TAR_B64="):
			baseTar = strings.TrimSpace(strings.TrimPrefix(line, "BASELINE_TAR_B64="))
		case strings.HasPrefix(line, "CANDIDATE_TAR_B64="):
			candTar = strings.TrimSpace(strings.TrimPrefix(line, "CANDIDATE_TAR_B64="))
		}
	}
	return changed, netDelta, baseTar, candTar
}

// validateCompoundChanges enforces compound-flow's path allowlist and AGENTS.md net line budget.
func validateCompoundChanges(changedFiles []string, agentsMDNetDelta, maxNetAgentsMDLines int) error {
	return validateCompoundChangesForProject(changedFiles, agentsMDNetDelta, maxNetAgentsMDLines, linear.UIDesignConfig{})
}

// validateCompoundChangesForProject enforces compound-flow's path allowlist (including
// an iOS project's validated design_system_path when enabled) and AGENTS.md net line budget.
func validateCompoundChangesForProject(changedFiles []string, agentsMDNetDelta, maxNetAgentsMDLines int, uiDesign linear.UIDesignConfig) error {
	if len(changedFiles) == 0 {
		return errors.New("no files changed by compounder")
	}
	extraAllowed, _ := allowedDesignSystemCompoundPath(uiDesign)
	var disallowed []string
	for _, p := range changedFiles {
		if !isAllowedCompoundPathWithExtra(p, extraAllowed) {
			disallowed = append(disallowed, p)
		}
	}
	if len(disallowed) > 0 {
		return fmt.Errorf("guardrail rejected disallowed file path(s): %s", strings.Join(disallowed, ", "))
	}
	limit := maxNetAgentsMDLines
	if limit <= 0 {
		limit = defaultMaxNetAgentsMDLines
	}
	if agentsMDNetDelta > limit {
		return fmt.Errorf("guardrail rejected AGENTS.md net line delta +%d (limit <= +%d)", agentsMDNetDelta, limit)
	}
	return nil
}

// allowedDesignSystemCompoundPath returns the cleaned relative DesignSystemPath when
// iOS Mobbin UI/UX design compounding is enabled and the path passes fail-closed safety checks.
func allowedDesignSystemCompoundPath(uiDesign linear.UIDesignConfig) (string, bool) {
	if !uiDesign.HasIOSMobbinUIDesign() {
		return "", false
	}
	return sanitizeCompoundExtraPath(uiDesign.DesignSystemPath)
}

func sanitizeCompoundExtraPath(rawPath string) (string, bool) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, "\\\x00") {
		return "", false
	}
	if slices.Contains(strings.Split(trimmed, "/"), "..") {
		return "", false
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || !fs.ValidPath(cleaned) || isProtectedCompoundMetaPath(cleaned) {
		return "", false
	}
	return cleaned, true
}

func isProtectedCompoundMetaPath(cleaned string) bool {
	return cleaned == ".git" ||
		strings.HasPrefix(cleaned, ".git/") ||
		cleaned == ".hatchery" ||
		strings.HasPrefix(cleaned, ".hatchery/")
}

func isAllowedCompoundPathWithExtra(rawPath, extraAllowed string) bool {
	if isAllowedCompoundPath(rawPath) {
		return true
	}
	if extraAllowed == "" {
		return false
	}
	cleaned, ok := sanitizeCompoundExtraPath(rawPath)
	return ok && cleaned == extraAllowed
}

func isAllowedCompoundPath(rawPath string) bool {
	trimmed := strings.TrimSpace(strings.ReplaceAll(rawPath, `\`, "/"))
	if trimmed == "" || strings.HasPrefix(trimmed, "/") {
		return false
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return false
	}
	switch cleaned {
	case "AGENTS.md", "openspec/config.yaml", "Makefile", ".golangci.yml":
		return true
	}
	if strings.HasPrefix(cleaned, ".agents/") ||
		strings.HasPrefix(cleaned, "evals/tasks/") ||
		strings.HasPrefix(cleaned, ".forgejo/workflows/") {
		return true
	}
	if strings.HasPrefix(cleaned, "prompts/") && strings.HasSuffix(cleaned, ".tmpl") && !strings.Contains(strings.TrimPrefix(cleaned, "prompts/"), "/") {
		return true
	}
	return false
}

func extractNewCompoundTaskIDs(changedFiles []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, f := range changedFiles {
		cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(f), `\`, "/"))
		rest, ok := strings.CutPrefix(cleaned, "evals/tasks/")
		if !ok {
			continue
		}
		taskID, _, _ := strings.Cut(rest, "/")
		if strings.HasPrefix(taskID, "compound-") && !seen[taskID] {
			seen[taskID] = true
			out = append(out, taskID)
		}
	}
	slices.Sort(out)
	return out
}

func parseBoolMarker(stdout, prefix string) bool {
	for line := range strings.SplitSeq(stdout, "\n") {
		if val, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			return strings.EqualFold(strings.TrimSpace(val), "true")
		}
	}
	return false
}

func resolveCompoundModel(rt devFlowRuntime, override, projectName string, cfg linear.ProjectConfig) (models.ResolvedModel, error) {
	return rt.resolveSingleRoleModel(projectName, cfg.Models, models.RoleCompounder, override)
}

func runCompoundAgyStep(ctx hatchet.Context, rt devFlowRuntime, spec agyStepSpec) (microvm.Result, agyJSONOutput, error) {
	if spec.Workflow == "" {
		spec.Workflow = compoundFlowWorkflowName
	}
	if spec.PromptSHA256 == "" {
		spec.PromptSHA256 = rt.promptTemplateSHA256(spec.PromptName, spec.Prompt)
	}
	prep, err := prepareAgentStep(rt, spec)
	if err != nil {
		return microvm.Result{}, agyJSONOutput{}, err
	}
	res, parsed, authFailed, err := executeAgentAttempt(ctx, rt, spec, prep, 0)
	if authFailed {
		return res, parsed, authFailureError(prep.Runner, spec.Stage)
	}
	return res, parsed, err
}

func parseAgyCompoundProposal(out agyJSONOutput) (compoundProposal, error) {
	trimmed := strings.TrimSpace(string(out.StructuredOutput))
	if trimmed != "" && trimmed != "null" {
		if prop, err := parseCompoundProposal(trimmed); err == nil {
			return prop, nil
		}
	}
	return parseCompoundProposal(out.Response)
}

func parseCompoundProposal(raw string) (compoundProposal, error) {
	cleaned := stripJSONFences(raw)
	if cleaned == "" {
		return compoundProposal{}, errors.New("empty compound proposal response")
	}
	prop, err := unmarshalJSONObjectWithFallback(cleaned, func(p compoundProposal) bool {
		return p.Summary != "" || p.TargetLayer != "" || len(p.ChangedFiles) > 0
	})
	if err != nil {
		return compoundProposal{}, fmt.Errorf("parse compound proposal JSON: %w", err)
	}
	prop.Summary = strings.TrimSpace(prop.Summary)
	prop.TargetLayer = strings.TrimSpace(prop.TargetLayer)
	prop.Rationale = strings.TrimSpace(prop.Rationale)
	prop.RegressionTaskID = strings.TrimSpace(prop.RegressionTaskID)
	return prop, nil
}

func handleEvalGate(ctx hatchet.DurableContext, raw compoundFlowInput, parent *hatchet.Task, rt devFlowRuntime) (compoundFlowState, error) {
	state, err := readCompoundParentState(ctx, parent)
	if err != nil {
		return compoundFlowState{}, err
	}
	if !state.ActionRequired || len(state.Targets) == 0 {
		state.Trace = append(state.Trace, "eval-gate:skipped")
		return state, nil
	}
	if rt.evalGate == nil {
		return state, errors.New("eval-gate: harbor eval gate runner is not configured")
	}

	in := raw.withDefaults()
	workflowRunID := safeWorkflowRunID(ctx, "")
	for i := range state.Targets {
		if err := runEvalGateWithRetry(ctx, rt, in, state.RunDate, workflowRunID, &state.Targets[i], &state.Trace); err != nil {
			return state, err
		}
		// Clear archive blobs once evaluated so downstream state stays compact.
		state.Targets[i].BaselineTarB64 = ""
		state.Targets[i].CandidateTarB64 = ""
	}
	return state, nil
}

func runEvalGateWithRetry(
	ctx hatchet.Context,
	rt devFlowRuntime,
	in compoundFlowInput,
	runDate, workflowRunID string,
	target *compoundTargetState,
	trace *[]string,
) error {
	for attempt := 1; attempt <= 2; attempt++ {
		target.EvalAttempts = attempt
		tiers := resolveCompoundEvalTiers(in.EvalTiers, target.ChangedFiles, target.NewCompoundTasks)
		resolvedModel, err := resolveCompoundModel(rt, in.Model, target.Project, rt.projects[target.Project])
		if err != nil {
			return fmt.Errorf("eval-gate %s (attempt %d): %w", target.Repo, attempt, err)
		}
		evalResp, err := rt.evalGate(ctx, harborEvalGateRequest{
			RunDate:          runDate,
			Attempt:          attempt,
			Repo:             target.Repo,
			BaseBranch:       target.BaseBranch,
			CompoundBranch:   target.CompoundBranch,
			Model:            formatExecutionModel(resolvedModel),
			Tiers:            tiers,
			Tasks:            in.EvalTasks,
			MaxTokenDeltaPct: in.MaxTokenDeltaPct,
			BaselineTarB64:   target.BaselineTarB64,
			CandidateTarB64:  target.CandidateTarB64,
			NewCompoundTasks: target.NewCompoundTasks,
		})
		if err != nil {
			return fmt.Errorf("eval-gate %s (attempt %d): %w", target.Repo, attempt, err)
		}

		passed, reasons := evaluateHarborScorecardGate(evalResp.Scorecard, target.NewCompoundTasks, in.MaxTokenDeltaPct)
		evalResp.Scorecard.Passed = passed
		evalResp.Scorecard.GateReasons = reasons
		target.Scorecard = evalResp.Scorecard
		target.ScorecardMD = evalResp.ScorecardMD

		if passed {
			target.EvalPassed = true
			*trace = append(*trace, fmt.Sprintf("eval-gate:%s:pass:attempt=%d", target.Repo, attempt))
			rt.postScoreNonFatal(ctx, "", workflowRunID, langfuse.ScoreCompoundEvalGate, 1.0, fmt.Sprintf("repo=%s attempt=%d", target.Repo, attempt))
			return nil
		}

		safeLog(ctx, fmt.Sprintf("[compound] eval-gate failed for %s (attempt %d): %s", target.Repo, attempt, strings.Join(reasons, "; ")))
		if attempt == 2 {
			target.EvalPassed = false
			target.SkippedReason = strings.Join(reasons, "; ")
			*trace = append(*trace, fmt.Sprintf("eval-gate:%s:failed", target.Repo))
			rt.postScoreNonFatal(ctx, "", workflowRunID, langfuse.ScoreCompoundEvalGate, 0.0, fmt.Sprintf("repo=%s failed: %s", target.Repo, target.SkippedReason))
			return nil
		}

		feedback := buildEvalRetryFeedback(evalResp.ScorecardMD, reasons)
		if err := proposeCompoundForTarget(ctx, rt, in, runDate, target, feedback, attempt+1); err != nil {
			return err
		}
	}
	return nil
}

func resolveCompoundEvalTiers(override, changedFiles, newCompoundTasks []string) []string {
	if len(override) > 0 {
		out := make([]string, 0, len(override))
		for _, t := range override {
			if trimmed := strings.TrimSpace(t); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	tiers := []string{"A", "B"}
	for _, f := range changedFiles {
		cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(f), `\`, "/"))
		if strings.HasPrefix(cleaned, "prompts/") && strings.HasSuffix(cleaned, ".tmpl") {
			tiers = append(tiers, "C")
			break
		}
	}
	if len(newCompoundTasks) > 0 {
		tiers = append(tiers, "compound")
	}
	return tiers
}

func evaluateHarborScorecardGate(sc harborScorecard, newCompoundTasks []string, maxTokenDeltaPct float64) (bool, []string) {
	var reasons []string
	if len(sc.Tasks) == 0 {
		reasons = append(reasons, "No evaluation tasks were executed.")
	}
	if len(sc.Regressions) > 0 {
		reasons = append(reasons, fmt.Sprintf("Detected %d regression(s).", len(sc.Regressions)))
	}
	if len(sc.NewTaskFailures) > 0 {
		reasons = append(reasons, fmt.Sprintf("Detected %d failing new task(s).", len(sc.NewTaskFailures)))
	}

	taskMap := make(map[string]harborScorecardTaskRow, len(sc.Tasks))
	for _, row := range sc.Tasks {
		taskMap[row.TaskID] = row
		reasons = appendScorecardRowFailures(reasons, row)
	}
	for _, newID := range newCompoundTasks {
		if !rowPassedFullReward(taskMap[newID]) {
			reasons = append(reasons, fmt.Sprintf("New regression task %s missing or < 1.0 reward.", newID))
		}
	}
	if maxTokenDeltaPct <= 0 {
		maxTokenDeltaPct = defaultMaxTokenDeltaPct
	}
	if sc.MedianTokenDelta > maxTokenDeltaPct {
		reasons = append(reasons, fmt.Sprintf("Median token delta %+.2f%% exceeds +%.2f%% limit.", sc.MedianTokenDelta, maxTokenDeltaPct))
	}
	return len(reasons) == 0, reasons
}

func appendScorecardRowFailures(reasons []string, row harborScorecardTaskRow) []string {
	if row.BaselinePassed != nil && *row.BaselinePassed && row.BaselineReward != nil {
		if !row.CandidatePassed || row.CandidateReward == nil || *row.CandidateReward < *row.BaselineReward {
			reasons = append(reasons, fmt.Sprintf("Task %s regressed.", row.TaskID))
		}
	}
	if strings.HasPrefix(row.TaskID, "compound-") && !rowPassedFullReward(row) {
		reasons = append(reasons, fmt.Sprintf("Regression task %s did not achieve 1.0 reward.", row.TaskID))
	}
	return reasons
}

func rowPassedFullReward(row harborScorecardTaskRow) bool {
	return row.CandidatePassed && row.CandidateReward != nil && *row.CandidateReward >= 1.0
}

func buildEvalRetryFeedback(scorecardMD string, reasons []string) string {
	var b strings.Builder
	if len(reasons) > 0 {
		b.WriteString("Gate failures:\n")
		for _, r := range reasons {
			fmt.Fprintf(&b, "- %s\n", r)
		}
		b.WriteByte('\n')
	}
	if trimmed := strings.TrimSpace(scorecardMD); trimmed != "" {
		b.WriteString(trimmed)
	}
	return strings.TrimSpace(b.String())
}

func handleOpenCompoundPR(ctx hatchet.DurableContext, raw compoundFlowInput, parent *hatchet.Task, rt devFlowRuntime) (compoundFlowState, error) {
	state, err := readCompoundParentState(ctx, parent)
	if err != nil {
		return compoundFlowState{}, err
	}
	if !state.ActionRequired || len(state.Targets) == 0 {
		state.Trace = append(state.Trace, "open-compound-pr:skipped")
		return state, nil
	}

	in := raw.withDefaults()
	for i := range state.Targets {
		if err := openPRForCompoundTarget(ctx, rt, in, state.RunDate, &state.Targets[i], &state.Trace); err != nil {
			return state, err
		}
	}
	return state, nil
}

func openPRForCompoundTarget(
	ctx hatchet.Context,
	rt devFlowRuntime,
	in compoundFlowInput,
	runDate string,
	target *compoundTargetState,
	trace *[]string,
) error {
	if !target.EvalPassed && !in.OpenDraftOnFail {
		safeLog(ctx, fmt.Sprintf("[compound] skipping PR for %s because eval-gate failed (%s)", target.Repo, target.SkippedReason))
		*trace = append(*trace, fmt.Sprintf("open-compound-pr:%s:aborted", target.Repo))
		return nil
	}
	if in.DryRun {
		safeLog(ctx, fmt.Sprintf("[compound] dry_run=true; skipping branch push & PR for %s", target.Repo))
		*trace = append(*trace, fmt.Sprintf("open-compound-pr:%s:dry-run", target.Repo))
		return nil
	}
	if rt.forge == nil {
		return errors.New("open-compound-pr: forge provider is not configured")
	}
	cfg, ok := rt.projects[target.Project]
	if !ok {
		return fmt.Errorf("open-compound-pr: unknown project %q", target.Project)
	}
	if rt.sandbox == nil {
		return errors.New("open-compound-pr: sandbox runner is not configured")
	}
	pState := projectDevFlowState(cfg)
	stepRT := rt.withProjectImage(target.RootfsImage)

	pushRes, err := stepRT.sandbox.RunStep(ctx, "compound-push", 1, microvm.Request{
		Command:     buildCompoundPushCommand(target.CompoundBranch),
		ResumeFrom:  target.WorkspaceJobID,
		Image:       target.RootfsImage,
		Credentials: []string{pState.gitCredential()},
	})
	if err != nil {
		return fmt.Errorf("open-compound-pr: push branch %s for %s: %w", target.CompoundBranch, target.Repo, err)
	}
	if pushRes.ID != "" {
		target.WorkspaceJobID = pushRes.ID
	}
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		target.HeadSHA = sha
	}

	provider, err := rt.forge(cfg.GitProvider, cfg.GitRemote)
	if err != nil {
		return fmt.Errorf("open-compound-pr: init forge provider: %w", err)
	}
	summary := cmp.Or(strings.TrimSpace(target.Proposal.Summary), "Trace-driven repository compounding")
	title := fmt.Sprintf("[Compound %s] %s", runDate, truncateText(summary, 96))
	if !target.EvalPassed {
		title += " (Eval Gate Failed)"
	}

	pr, err := provider.CreateDraftPR(ctx, forge.CreatePRInput{
		Repo:  target.Repo,
		Head:  target.CompoundBranch,
		Base:  target.BaseBranch,
		Title: title,
		Body:  renderCompoundPRBody(*target, runDate),
		Draft: true,
	})
	if err != nil {
		return fmt.Errorf("open-compound-pr: create PR for %s: %w", target.Repo, err)
	}
	if target.EvalPassed {
		if readyPR, readyErr := provider.MarkPRReady(ctx, target.Repo, pr.Number); readyErr == nil {
			pr = readyPR
		} else {
			return fmt.Errorf("open-compound-pr: mark PR #%d ready: %w", pr.Number, readyErr)
		}
	}
	target.PRNumber = pr.Number
	target.PRURL = pr.HTMLURL
	target.PRDraft = pr.Draft
	*trace = append(*trace, fmt.Sprintf("open-compound-pr:%s:#%d", target.Repo, pr.Number))
	return nil
}

func buildCompoundPushCommand(branch string) string {
	return strings.Join([]string{
		"set -eu",
		fmt.Sprintf("git checkout %s", shellQuote(branch)),
		fmt.Sprintf("git push --force-with-lease -u origin %s", shellQuote(branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}, "\n")
}

func renderCompoundPRBody(target compoundTargetState, runDate string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Daily Compounding Summary (`%s`)\n\n", runDate)
	if target.Proposal.Summary != "" {
		fmt.Fprintf(&b, "%s\n\n", target.Proposal.Summary)
	}
	if target.Proposal.Rationale != "" {
		fmt.Fprintf(&b, "**Rationale:** %s\n\n", target.Proposal.Rationale)
	}

	b.WriteString("### 1. Evidence Table (Mined Langfuse Friction)\n\n")
	b.WriteString("| Cluster | Kind | Occurrences | Stages | Issues | Sessions |\n")
	b.WriteString("| :--- | :--- | :---: | :--- | :--- | :--- |\n")
	for _, c := range target.Digest.Clusters {
		stages := cmp.Or(strings.Join(c.Stages, ", "), "-")
		issues := cmp.Or(strings.Join(c.IssueIDs, ", "), "-")
		sessions := cmp.Or(strings.Join(c.SessionIDs, ", "), "-")
		fmt.Fprintf(&b, "| %s | `%s` | %d | %s | %s | %s |\n",
			escapeMarkdownCell(c.Title), c.Kind, c.Occurrences,
			escapeMarkdownCell(stages), escapeMarkdownCell(issues), escapeMarkdownCell(sessions))
	}

	b.WriteString("\n### 2. Compounded Artifacts\n\n")
	fmt.Fprintf(&b, "- **Target Layer:** `%s`\n", cmp.Or(target.Proposal.TargetLayer, "unspecified"))
	fmt.Fprintf(&b, "- **`AGENTS.md` Net Line Delta:** `%+d`\n", target.AgentsMDNetDelta)
	if len(target.NewCompoundTasks) > 0 {
		fmt.Fprintf(&b, "- **New Regression Eval Tasks:** `%s`\n", strings.Join(target.NewCompoundTasks, "`, `"))
	}
	b.WriteString("- **Changed Files:**\n")
	for _, f := range target.ChangedFiles {
		fmt.Fprintf(&b, "  - `%s`\n", f)
	}

	b.WriteString("\n### 3. Harbor + Langfuse Experiment Scorecard\n\n")
	if target.Scorecard.LangfuseCompareURL != "" {
		fmt.Fprintf(&b, "- **Langfuse Dataset Comparison:** %s\n\n", target.Scorecard.LangfuseCompareURL)
	}
	if strings.TrimSpace(target.ScorecardMD) != "" {
		b.WriteString(strings.TrimSpace(target.ScorecardMD))
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}

func escapeMarkdownCell(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.ReplaceAll(s, "|", `\|`)
}

func readCompoundParentState(ctx hatchet.Context, parent *hatchet.Task) (compoundFlowState, error) {
	var state compoundFlowState
	if err := ctx.ParentOutput(parent, &state); err != nil {
		name := "parent"
		if parent != nil && parent.GetName() != "" {
			name = parent.GetName()
		}
		return compoundFlowState{}, fmt.Errorf("read %s output: %w", name, err)
	}
	return state, nil
}

func runLocalHarborCompare(ctx context.Context, req harborEvalGateRequest) (harborEvalGateResponse, error) {
	evalsDir := cmp.Or(strings.TrimSpace(os.Getenv("HATCHERY_EVALS_DIR")), defaultEvalsDir)
	jobsDir := cmp.Or(strings.TrimSpace(os.Getenv("HATCHERY_EVALS_JOBS_DIR")), defaultEvalsJobsDir)
	if err := os.MkdirAll(jobsDir, 0o755); err != nil { //nolint:gosec // Harbor docker compose mounts jobsDir
		return harborEvalGateResponse{}, fmt.Errorf("create eval jobs dir: %w", err)
	}

	workRoot := filepath.Join(filepath.Dir(jobsDir), "work")
	if err := os.MkdirAll(workRoot, 0o755); err != nil { //nolint:gosec // Docker daemon mounts files under workRoot
		return harborEvalGateResponse{}, fmt.Errorf("create eval work root: %w", err)
	}
	workDir, err := os.MkdirTemp(workRoot, fmt.Sprintf("compound-%s-a%d-", req.RunDate, req.Attempt))
	if err != nil {
		return harborEvalGateResponse{}, fmt.Errorf("create eval work dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }() //nolint:gosec // workDir created by os.MkdirTemp under evals workRoot

	baselineDir := filepath.Join(workDir, "baseline")
	candidateDir := filepath.Join(workDir, "candidate")
	outDir := filepath.Join(workDir, "out")
	for _, dir := range []string{baselineDir, candidateDir, outDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // readable by Harbor eval subprocess
			return harborEvalGateResponse{}, err
		}
	}
	if err := extractBase64TarGz(req.BaselineTarB64, baselineDir); err != nil {
		return harborEvalGateResponse{}, fmt.Errorf("unpack baseline archive: %w", err)
	}
	if err := extractBase64TarGz(req.CandidateTarB64, candidateDir); err != nil {
		return harborEvalGateResponse{}, fmt.Errorf("unpack candidate archive: %w", err)
	}

	pythonBin := filepath.Join(evalsDir, ".venv", "bin", "python")
	runSuitePy := filepath.Join(evalsDir, "runner", "run_suite.py")
	tasksDir := filepath.Join(evalsDir, "tasks")

	env, err := buildHarborCompareEnv(evalsDir, jobsDir)
	if err != nil {
		return harborEvalGateResponse{}, fmt.Errorf("prepare eval env: %w", err)
	}
	args := buildRunSuiteCompareArgs(runSuitePy, baselineDir, candidateDir, tasksDir, jobsDir, outDir, req)
	cmd := exec.CommandContext(ctx, pythonBin, args...) //nolint:gosec // fixed eval venv python and controlled CLI flags
	cmd.Dir = evalsDir
	cmd.Env = env
	outBytes, runErr := cmd.CombinedOutput()

	scorecardPath := filepath.Join(outDir, "scorecard.json")
	scBytes, readErr := os.ReadFile(scorecardPath) //nolint:gosec // fixed path under workDir
	if readErr != nil {
		return harborEvalGateResponse{}, fmt.Errorf("run_suite.py compare failed (%w): %s", cmp.Or(runErr, readErr), truncateText(string(outBytes), 2000))
	}
	var sc harborScorecard
	if err := json.Unmarshal(scBytes, &sc); err != nil {
		return harborEvalGateResponse{}, fmt.Errorf("decode scorecard.json: %w", err)
	}
	mdBytes, _ := os.ReadFile(filepath.Join(outDir, "scorecard.md")) //nolint:gosec // fixed path under workDir
	return harborEvalGateResponse{
		Passed:      sc.Passed,
		GateReasons: sc.GateReasons,
		Scorecard:   sc,
		ScorecardMD: string(mdBytes),
	}, nil
}

func buildRunSuiteCompareArgs(runSuitePy, baselineDir, candidateDir, tasksDir, jobsDir, outDir string, req harborEvalGateRequest) []string {
	args := []string{
		runSuitePy,
		"compare",
		"--baseline", baselineDir,
		"--candidate", candidateDir,
		"--tasks-dir", tasksDir,
		"--jobs-dir", jobsDir,
		"--output-dir", outDir,
		"--model", cmp.Or(strings.TrimSpace(req.Model), defaultCompoundModel),
		"--max-token-delta-pct", fmt.Sprintf("%.2f", req.MaxTokenDeltaPct),
	}
	for _, tier := range req.Tiers {
		if t := strings.TrimSpace(tier); t != "" {
			args = append(args, "--tier", t)
		}
	}
	for _, task := range req.Tasks {
		if t := strings.TrimSpace(task); t != "" {
			args = append(args, "--task", t)
		}
	}
	return args
}

func buildHarborCompareEnv(evalsDir, jobsDir string) ([]string, error) {
	baseDir := filepath.Dir(jobsDir)
	homeDir := filepath.Join(baseDir, "home")
	cacheDir := filepath.Join(baseDir, "cache")
	configDir := filepath.Join(baseDir, "config")
	for _, dir := range []string{homeDir, cacheDir, configDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // writable Harbor runtime dirs under StateDirectory
			return nil, err
		}
	}

	env := make([]string, 0, len(os.Environ())+5)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "PATH":
			continue
		default:
			env = append(env, entry)
		}
	}
	venvBin := filepath.Join(evalsDir, ".venv", "bin")
	pathVal := venvBin + string(os.PathListSeparator) + cmp.Or(os.Getenv("PATH"), "/usr/local/bin:/usr/bin:/bin")
	env = append(env,
		"HOME="+homeDir,
		"XDG_CACHE_HOME="+cacheDir,
		"XDG_CONFIG_HOME="+configDir,
		"PATH="+pathVal,
	)

	if strings.TrimSpace(os.Getenv("HATCHERY_AGY_OAUTH_FILE")) == "" {
		if credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY")); credDir != "" {
			credFile := filepath.Join(credDir, "agy-oauth-token")
			if _, err := os.Stat(credFile); err == nil { //nolint:gosec // fixed systemd credential filename under CREDENTIALS_DIRECTORY
				env = append(env, "HATCHERY_AGY_OAUTH_FILE="+credFile)
			}
		}
	}
	return env, nil
}

func extractBase64TarGz(b64, destDir string) error {
	if strings.TrimSpace(b64) == "" {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return err
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	cleanDest := filepath.Clean(destDir)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		targetPath, ok := safeJoinTarPath(cleanDest, hdr.Name)
		if !ok {
			continue
		}
		if err := extractTarEntry(tr, hdr, targetPath); err != nil {
			return err
		}
	}
}

func safeJoinTarPath(destDir, entryName string) (string, bool) {
	cleaned := filepath.Clean(strings.TrimSpace(entryName))
	if cleaned == "." || cleaned == ".." || filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", false
	}
	target := filepath.Join(destDir, cleaned)
	if !strings.HasPrefix(target, destDir+string(filepath.Separator)) && target != destDir {
		return "", false
	}
	return target, true
}

func extractTarEntry(tr *tar.Reader, hdr *tar.Header, targetPath string) error {
	switch hdr.Typeflag {
	case tar.TypeDir:
		return os.MkdirAll(targetPath, 0o755) //nolint:gosec // unpacked compound eval workspace
	case tar.TypeReg:
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil { //nolint:gosec // unpacked compound eval workspace
			return err
		}
		f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644) //nolint:gosec // non-secret repo config/prompt files
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(f, io.LimitReader(tr, 16<<20))
		closeErr := f.Close()
		return cmp.Or(copyErr, closeErr)
	default:
		return nil
	}
}
