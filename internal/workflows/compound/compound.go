package compound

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
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/gitctrl"
	"hatchery/internal/langfuse"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/packs"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
)

const (
	compoundFlowWorkflowName   = "compound-flow"
	compoundCronEnv            = "HATCHERY_COMPOUND_CRON"
	defaultCompoundCron        = "0 3 * * *"
	defaultCompoundBranch      = "hatchery/compound"
	defaultCompoundModel       = "gemini-4-neon-high"
	defaultMaxNetAgentsMDLines = 25
	defaultMaxTokenDeltaPct    = 15.0
	compoundDigestSandboxPath  = "${TMPDIR:-/tmp}/hatchery-friction-digest.json"
	defaultEvalsDir            = "/opt/hatchery/evals"
	defaultEvalsJobsDir        = "/var/lib/hatchery-evals/jobs"
	compoundProjectHatcheryDir = ".hatchery"
	compoundProjectAgentsDir   = ".hatchery/agents"
	maxCompoundAgentDeltaBytes = 64 << 10
	compoundTargetLayerNone    = "none"
)

var harborDockerInspectFn = defaultHarborDockerInspect

type compoundFlowInput struct {
	LookbackHours         int      `json:"lookback_hours,omitempty"`
	Repos                 []string `json:"repos,omitempty"`
	MinPatternOccurrences int      `json:"min_pattern_occurrences,omitempty"`
	MaxNetAgentsMDLines   int      `json:"max_net_agents_md_lines,omitempty"`
	MaxTokenDeltaPct      float64  `json:"max_token_delta_pct,omitempty"`
	MaxCICycles           int      `json:"max_ci_cycles,omitempty"`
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
	if in.MaxCICycles <= 0 {
		in.MaxCICycles = defaultMaxCompoundCICycles
	}
	in.Model = strings.TrimSpace(in.Model)
	return in
}

type compoundProposal struct {
	Summary          string                    `json:"summary"`
	TargetLayer      string                    `json:"target_layer"`
	ChangedFiles     []string                  `json:"changed_files"`
	RegressionTaskID string                    `json:"regression_task_id,omitempty"`
	Rationale        string                    `json:"rationale"`
	Reply            string                    `json:"reply,omitempty"`
	CommentReplies   []forge.ParsedInlineReply `json:"comment_replies,omitempty"`
}

type compoundTargetState struct {
	Project          string                     `json:"project"`
	Repo             string                     `json:"repo"`
	BaseBranch       string                     `json:"base_branch"`
	CompoundBranch   string                     `json:"compound_branch"`
	HeadSHA          string                     `json:"head_sha,omitempty"`
	RootfsImage      string                     `json:"rootfs_image,omitempty"`
	WorkspaceJobID   string                     `json:"workspace_job_id,omitempty"`
	Digest           langfuse.FrictionDigest    `json:"digest"`
	Proposal         compoundProposal           `json:"proposal,omitzero"`
	ChangedFiles     []string                   `json:"changed_files,omitempty"`
	AgentsMDNetDelta int                        `json:"agents_md_net_delta,omitempty"`
	NewCompoundTasks []string                   `json:"new_compound_tasks,omitempty"`
	BaselineTarB64   string                     `json:"baseline_tar_b64,omitempty"`
	CandidateTarB64  string                     `json:"candidate_tar_b64,omitempty"`
	EvalAttempts     int                        `json:"eval_attempts,omitempty"`
	EvalPassed       bool                       `json:"eval_passed,omitempty"`
	CICycles         int                        `json:"ci_cycles,omitempty"`
	CIPassed         bool                       `json:"ci_passed,omitempty"`
	CISkippedReason  string                     `json:"ci_skipped_reason,omitempty"`
	CISummary        string                     `json:"ci_summary,omitempty"`
	CIFailureLogs    string                     `json:"ci_failure_logs,omitempty"`
	Scorecard        workflowrt.HarborScorecard `json:"scorecard,omitzero"`
	ScorecardMD      string                     `json:"scorecard_md,omitempty"`
	PRNumber         int                        `json:"pr_number,omitempty"`
	PRURL            string                     `json:"pr_url,omitempty"`
	PRDraft          bool                       `json:"pr_draft,omitempty"`
	PRState          string                     `json:"pr_state,omitempty"`
	PRUpdated        bool                       `json:"pr_updated,omitempty"`
	RequestedReview  []string                   `json:"requested_reviewers,omitempty"`
	NoOp             bool                       `json:"no_op,omitempty"`
	SkippedReason    string                     `json:"skipped_reason,omitempty"`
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

func resolveCompoundCronForEnv(workerEnv, raw string) (string, bool) {
	if strings.EqualFold(strings.TrimSpace(workerEnv), linear.EnvStaging) {
		return "", false
	}
	return resolveCompoundCron(raw)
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
		hatchet.WithWorkflowConcurrency(compoundFlowConcurrency()),
	}
	if cronExpr, enabled := resolveCompoundCronForEnv(f.EffectiveWorkerEnv(), os.Getenv(compoundCronEnv)); enabled {
		opts = append(opts, hatchet.WithWorkflowCron(cronExpr))
	}
	wf := client.NewWorkflow(compoundFlowWorkflowName, opts...)

	mineTraces := wf.NewDurableTask("mine-traces", func(ctx hatchet.DurableContext, raw compoundFlowInput) (compoundFlowState, error) {
		return handleMineTraces(ctx, raw, rt)
	}, f.SandboxTaskOpts()...)

	proposeCompound := wf.NewDurableTask("propose-compound", func(ctx hatchet.DurableContext, raw compoundFlowInput) (compoundFlowState, error) {
		return handleProposeCompound(ctx, raw, mineTraces, rt)
	}, f.SandboxTaskOpts(mineTraces)...)

	evalGate := wf.NewDurableTask("eval-gate", func(ctx hatchet.DurableContext, raw compoundFlowInput) (compoundFlowState, error) {
		return handleEvalGate(ctx, raw, proposeCompound, rt)
	}, f.SandboxTaskOpts(proposeCompound)...)

	openCompoundPR := wf.NewDurableTask("open-compound-pr", func(ctx hatchet.DurableContext, raw compoundFlowInput) (compoundFlowState, error) {
		return handleOpenCompoundPR(ctx, raw, evalGate, rt)
	}, f.SandboxTaskOpts(evalGate)...)

	wf.NewDurableTask("ci-and-fix", func(ctx hatchet.DurableContext, raw compoundFlowInput) (compoundFlowState, error) {
		return f.handleCompoundCIAndFix(ctx, raw, openCompoundPR)
	}, f.SandboxTaskOpts(openCompoundPR)...)

	return wf
}

func handleMineTraces(ctx hatchet.DurableContext, raw compoundFlowInput, rt workflowrt.Runtime) (compoundFlowState, error) {
	in := raw.withDefaults()
	now := rt.Now().UTC()
	runDate := now.Format("2006-01-02")
	state := compoundFlowState{
		RunDate: runDate,
		DryRun:  in.DryRun,
	}

	if rt.LangfuseMiner == nil {
		return state, errors.New("mine-traces: langfuse miner is not configured")
	}
	bindings, err := resolveCompoundProjectBindings(rt.Projects, in.Repos)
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

	digests, err := rt.LangfuseMiner.MineFrictionDigests(ctx, langfuse.MineOptions{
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
			CompoundBranch: defaultCompoundBranch,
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
			if cfg.Compound.Enabled && strings.TrimSpace(cfg.Repo) != "" {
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
		if !cfg.Compound.Enabled {
			return nil, fmt.Errorf("mine-traces: project %q does not have compound.enabled=true", key)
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

func handleProposeCompound(ctx hatchet.DurableContext, raw compoundFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (compoundFlowState, error) {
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
		if state.Targets[i].NoOp {
			workflowrt.SafeLog(ctx, fmt.Sprintf("[compound] %s marked no-op (%s)", state.Targets[i].Repo, state.Targets[i].SkippedReason))
			state.Trace = append(state.Trace, fmt.Sprintf("propose-compound:%s:no-op", state.Targets[i].Repo))
			continue
		}
		state.Trace = append(state.Trace, fmt.Sprintf("propose-compound:%s:files=%d", state.Targets[i].Repo, len(state.Targets[i].ChangedFiles)))
	}
	return state, nil
}

func proposeCompoundForTarget(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	in compoundFlowInput,
	runDate string,
	target *compoundTargetState,
	evalFeedback string,
	attempt int,
) error {
	cfg, ok := rt.Projects[target.Project]
	if !ok {
		return fmt.Errorf("propose-compound: unknown project %q", target.Project)
	}
	if rt.Sandbox == nil {
		return errors.New("propose-compound: sandbox runner is not configured")
	}

	hasEvalsDir, isHatcheryRepo, err := prepareCompoundSandboxWorkspace(ctx, rt, cfg, target, attempt)
	if err != nil {
		return err
	}
	if !hasEvalsDir {
		return fmt.Errorf(
			"propose-compound %s: compound.enabled=true requires project-owned Harbor eval tasks under %s/ (refusing cross-stack fallback)",
			target.Repo,
			cfg.Compound.EffectiveEvalTasksDir(),
		)
	}
	stepRT := rt.WithProjectImage(target.RootfsImage)

	digestBytes, err := langfuse.MarshalBoundedDigest(target.Digest, langfuse.MaxFrictionDigestBytes)
	if err != nil {
		return fmt.Errorf("propose-compound: marshal friction digest: %w", err)
	}

	designSystemPath, _ := allowedDesignSystemCompoundPath(cfg.UIDesign)
	platformPackName, platformPackSummary := buildCompoundPlatformPackContext(stepRT, cfg)
	promptText, err := stepRT.RenderPrompt(prompts.Compounder, prompts.CompounderData{
		Repo:                target.Repo,
		BaseBranch:          target.BaseBranch,
		CompoundBranch:      target.CompoundBranch,
		RunDate:             runDate,
		MaxNetAgentsMDLines: in.MaxNetAgentsMDLines,
		HasEvalsDir:         hasEvalsDir,
		IsHatcheryRepo:      isHatcheryRepo,
		PlatformPackName:    platformPackName,
		PlatformPackSummary: platformPackSummary,
		DigestPath:          compoundDigestSandboxPath,
		DigestJSON:          string(digestBytes),
		EvalFeedback:        evalFeedback,
		UIDesignEnabled:     cfg.UIDesign.IsEnabled(),
		DesignSystemPath:    designSystemPath,
	})
	if err != nil {
		return err
	}

	resolvedModel, err := resolveCompoundModel(stepRT, in.Model, target.Project, cfg)
	if err != nil {
		return fmt.Errorf("propose-compound %s: %w", target.Repo, err)
	}

	res, out, err := runCompoundAgyStep(ctx, stepRT, workflowrt.AgyStepSpec{
		Workflow:   compoundFlowWorkflowName,
		Stage:      "propose-compound",
		Cycle:      attempt,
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
		return err
	}

	proposal, err := parseAgyCompoundProposal(out)
	if err != nil {
		return fmt.Errorf("propose-compound %s: %w", target.Repo, err)
	}
	target.Proposal = proposal

	return inspectAndValidateCompoundChanges(ctx, stepRT, in, cfg, target, attempt)
}

func prepareCompoundSandboxWorkspace(
	ctx hatchet.Context,
	codeRT workflowrt.Runtime,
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

	cmd := buildCompoundRetryPrepCommand(cfg.Compound.EffectiveEvalTasksDir(), digestBytes)
	stepRT := codeRT.WithProjectImage(target.RootfsImage)
	res, err := stepRT.Sandbox.RunStep(ctx, "compound-retry-prep", attempt, microvm.Request{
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
	return workflowrt.ParseBoolMarker(res.Stdout, "HAS_EVALS_DIR="), workflowrt.ParseBoolMarker(res.Stdout, "IS_HATCHERY_REPO="), nil
}

func checkoutCompoundWorkspace(
	ctx hatchet.Context,
	codeRT workflowrt.Runtime,
	cfg linear.ProjectConfig,
	target *compoundTargetState,
	attempt int,
	digestBytes []byte,
) (bool, bool, error) {
	cloneURL, err := resolveCompoundCloneURL(target.Project, cfg)
	if err != nil {
		return false, false, err
	}
	pState := workflowrt.ProjectDevFlowState(cfg)
	cmd := buildCompoundCheckoutCommand(cloneURL, target.BaseBranch, target.CompoundBranch, cfg.GitAuthor.Name, cfg.GitAuthor.Email, cfg.Compound.EffectiveEvalTasksDir(), digestBytes)
	res, err := codeRT.Sandbox.RunStep(ctx, "compound-checkout", attempt, microvm.Request{
		Command:     cmd,
		Credentials: []string{pState.GitCredential()},
	})
	if err != nil {
		return false, false, fmt.Errorf("propose-compound: checkout %s: %w", target.Repo, err)
	}
	target.WorkspaceJobID = res.ID
	if sha := workflowrt.ParseHeadSHA(res.Stdout); sha != "" {
		target.HeadSHA = sha
	}
	if !pState.UsesMacOSCodeRunner() {
		image, imgErr := codeRT.EnsureProjectImage(ctx, target.WorkspaceJobID, target.Repo, cfg.Dockerfile)
		if imgErr != nil {
			return false, false, fmt.Errorf("propose-compound: ensure rootfs image for %s: %w", target.Repo, imgErr)
		}
		target.RootfsImage = image
	}
	return workflowrt.ParseBoolMarker(res.Stdout, "HAS_EVALS_DIR="), workflowrt.ParseBoolMarker(res.Stdout, "IS_HATCHERY_REPO="), nil
}

func inspectAndValidateCompoundChanges(
	ctx hatchet.Context,
	codeRT workflowrt.Runtime,
	in compoundFlowInput,
	cfg linear.ProjectConfig,
	target *compoundTargetState,
	attempt int,
) error {
	var extraPaths []string
	if designPath, ok := allowedDesignSystemCompoundPath(cfg.UIDesign); ok {
		extraPaths = append(extraPaths, designPath)
	}
	evalTasksDir := cfg.Compound.EffectiveEvalTasksDir()
	if evalTasksDir != linear.DefaultCompoundEvalTasksDir {
		extraPaths = append(extraPaths, evalTasksDir)
	}
	inspectCmd := buildCompoundInspectCommand(target.BaseBranch, target.CompoundBranch, attempt, extraPaths...)
	res, err := codeRT.Sandbox.RunStep(ctx, "compound-inspect", attempt, microvm.Request{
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
	stdout, _ := workflowrt.ReadFullStepLogs(ctx, codeRT.Sandbox, res)

	changedFiles, netDelta, baselineTar, candidateTar := parseCompoundInspectOutput(stdout)
	if strings.EqualFold(strings.TrimSpace(target.Proposal.TargetLayer), compoundTargetLayerNone) {
		if len(changedFiles) > 0 {
			return fmt.Errorf(
				"propose-compound %s: guardrail rejected target_layer=%q with non-empty working tree changes (%s)",
				target.Repo,
				compoundTargetLayerNone,
				strings.Join(changedFiles, ", "),
			)
		}
		target.NoOp = true
		target.SkippedReason = cmp.Or(strings.TrimSpace(target.Proposal.Rationale), strings.TrimSpace(target.Proposal.Summary), "all mined friction patterns already addressed")
		target.ChangedFiles = nil
		target.AgentsMDNetDelta = 0
		target.NewCompoundTasks = nil
		target.BaselineTarB64 = ""
		target.CandidateTarB64 = ""
		return nil
	}
	if err := validateCompoundInspection(changedFiles, netDelta, in.MaxNetAgentsMDLines, cfg.UIDesign, evalTasksDir, candidateTar); err != nil {
		return fmt.Errorf("propose-compound %s: %w", target.Repo, err)
	}

	target.NoOp = false
	target.ChangedFiles = changedFiles
	target.AgentsMDNetDelta = netDelta
	target.NewCompoundTasks = extractNewCompoundTaskIDsFromDir(changedFiles, evalTasksDir)
	target.BaselineTarB64 = baselineTar
	target.CandidateTarB64 = candidateTar
	if sha := workflowrt.ParseHeadSHA(stdout); sha != "" {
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

func buildCompoundCheckoutCommand(cloneURL, baseBranch, compoundBranch, authorName, authorEmail, evalTasksDir string, digestJSON []byte) string {
	b64Digest := base64.StdEncoding.EncodeToString(digestJSON)
	tasksDir := cmp.Or(strings.TrimSpace(evalTasksDir), linear.DefaultCompoundEvalTasksDir)
	lines := []string{
		"set -eu",
		workflowrt.GitControllerLine(gitctrl.CloneArgs(gitctrl.CloneOptions{
			URL:         cloneURL,
			BaseBranch:  baseBranch,
			Branch:      compoundBranch,
			AuthorName:  authorName,
			AuthorEmail: authorEmail,
		})...),
		`digest_path="${TMPDIR:-/tmp}/hatchery-friction-digest.json"`,
		`mkdir -p "$(dirname "$digest_path")"`,
		fmt.Sprintf(`printf '%%s' %s | base64 -d > "$digest_path"`, workflowrt.ShellQuote(b64Digest)),
		fmt.Sprintf(`if [ -d %s ] && find %s -maxdepth 2 -name task.toml -type f 2>/dev/null | grep -q .; then echo "HAS_EVALS_DIR=true"; else echo "HAS_EVALS_DIR=false"; fi`, workflowrt.ShellQuote(tasksDir), workflowrt.ShellQuote(tasksDir)),
		`if [ -d prompts ] && [ -d internal/prompts ]; then echo "IS_HATCHERY_REPO=true"; else echo "IS_HATCHERY_REPO=false"; fi`,
	}
	return strings.Join(lines, "\n")
}

func buildCompoundRetryPrepCommand(evalTasksDir string, digestJSON []byte) string {
	b64Digest := base64.StdEncoding.EncodeToString(digestJSON)
	tasksDir := cmp.Or(strings.TrimSpace(evalTasksDir), linear.DefaultCompoundEvalTasksDir)
	return strings.Join([]string{
		"set -eu",
		`digest_path="${TMPDIR:-/tmp}/hatchery-friction-digest.json"`,
		`mkdir -p "$(dirname "$digest_path")"`,
		fmt.Sprintf(`printf '%%s' %s | base64 -d > "$digest_path"`, workflowrt.ShellQuote(b64Digest)),
		fmt.Sprintf(`if [ -d %s ] && find %s -maxdepth 2 -name task.toml -type f 2>/dev/null | grep -q .; then echo "HAS_EVALS_DIR=true"; else echo "HAS_EVALS_DIR=false"; fi`, workflowrt.ShellQuote(tasksDir), workflowrt.ShellQuote(tasksDir)),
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
		"scripts",
		".golangci.yml",
		".forgejo/workflows",
	}
	archivePaths = append(archivePaths, canonicalCompoundAgentPaths()...)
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
		quotedPaths = append(quotedPaths, workflowrt.ShellQuote(p))
	}
	pathArgs := strings.Join(quotedPaths, " ")

	agentSymlinkChecks := append([]string{compoundProjectHatcheryDir, compoundProjectAgentsDir}, canonicalCompoundAgentPaths()...)
	quotedSymlinkChecks := make([]string, 0, len(agentSymlinkChecks))
	for _, p := range agentSymlinkChecks {
		quotedSymlinkChecks = append(quotedSymlinkChecks, workflowrt.ShellQuote(p))
	}
	symlinkCheckArgs := strings.Join(quotedSymlinkChecks, " ")

	lines := []string{
		"set -eu",
		workflowrt.GitControllerLine(gitctrl.CommitPushArgs(gitctrl.CommitPushOptions{
			Branch:  compoundBranch,
			Message: msg,
			NoPush:  true,
		})...),
		`echo "CHANGED_FILES_START"`,
		fmt.Sprintf(`git diff --no-renames --name-only %s..HEAD`, workflowrt.ShellQuote(baseRef)),
		`echo "CHANGED_FILES_END"`,
		fmt.Sprintf(`net_delta=$(git diff --no-renames --numstat %s..HEAD -- AGENTS.md | awk '{print ($1 == "-" ? 0 : $1) - ($2 == "-" ? 0 : $2)}')`, workflowrt.ShellQuote(baseRef)),
		`printf 'AGENTS_MD_NET_DELTA=%s\n' "${net_delta:-0}"`,
		fmt.Sprintf(`for p in %s; do if [ -L "$p" ]; then echo "guardrail rejected symlink $p" >&2; exit 1; fi; done`, symlinkCheckArgs),
		`base_dir="${TMPDIR:-/tmp}/compound-base" && cand_dir="${TMPDIR:-/tmp}/compound-cand"`,
		`rm -rf "$base_dir" "$cand_dir" && mkdir -p "$base_dir" "$cand_dir"`,
		fmt.Sprintf(`base_files=$(git ls-tree -r --name-only %s -- %s 2>/dev/null || true)`, workflowrt.ShellQuote(baseRef), pathArgs),
		`if [ -n "$base_files" ]; then printf '%s\n' "$base_files" | tr '\n' '\0' | xargs -0 git archive ` + workflowrt.ShellQuote(baseRef) + ` -- | tar -x -C "$base_dir"; fi`,
		fmt.Sprintf(`for p in %s; do if [ -e "$p" ] || [ -L "$p" ]; then mkdir -p "$cand_dir/$(dirname "$p")" && cp -a "$p" "$cand_dir/$p"; fi; done`, pathArgs),
		`printf 'BASELINE_TAR_B64=%s\n' "$(tar -czf - -C "$base_dir" . | base64 | tr -d '\n')"`,
		`printf 'CANDIDATE_TAR_B64=%s\n' "$(tar -czf - -C "$cand_dir" . | base64 | tr -d '\n')"`,
		`rm -rf "$base_dir" "$cand_dir"`,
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
// a project's validated design_system_path when UI design is enabled) and AGENTS.md net line budget.
func validateCompoundChangesForProject(changedFiles []string, agentsMDNetDelta, maxNetAgentsMDLines int, uiDesign linear.UIDesignConfig) error {
	return validateCompoundChangesForProjectWithEvalDir(changedFiles, agentsMDNetDelta, maxNetAgentsMDLines, uiDesign, linear.DefaultCompoundEvalTasksDir)
}

func validateCompoundInspection(
	changedFiles []string,
	agentsMDNetDelta, maxNetAgentsMDLines int,
	uiDesign linear.UIDesignConfig,
	evalTasksDir, candidateTarB64 string,
) error {
	if err := validateCompoundChangesForProjectWithEvalDir(changedFiles, agentsMDNetDelta, maxNetAgentsMDLines, uiDesign, evalTasksDir); err != nil {
		return err
	}
	return validateCompoundCandidateArchive(candidateTarB64, changedFiles)
}

func validateCompoundChangesForProjectWithEvalDir(changedFiles []string, agentsMDNetDelta, maxNetAgentsMDLines int, uiDesign linear.UIDesignConfig, evalTasksDir string) error {
	if len(changedFiles) == 0 {
		return errors.New("no files changed by compounder")
	}
	extraAllowed, _ := allowedDesignSystemCompoundPath(uiDesign)
	cleanEvalDir, _ := sanitizeCompoundExtraPath(evalTasksDir)
	var disallowed []string
	for _, p := range changedFiles {
		if !isAllowedCompoundPathWithExtras(p, extraAllowed, cleanEvalDir) {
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
// UI/UX design compounding is enabled and the path passes fail-closed safety checks.
func allowedDesignSystemCompoundPath(uiDesign linear.UIDesignConfig) (string, bool) {
	if !uiDesign.IsEnabled() {
		return "", false
	}
	return sanitizeCompoundExtraPath(uiDesign.DesignSystemPath)
}

func canonicalCompoundAgentPaths() []string {
	hats := packs.AllHats()
	out := make([]string, 0, len(hats))
	for _, hat := range hats {
		if fn := hat.Filename(); fn != "" {
			out = append(out, path.Join(compoundProjectAgentsDir, fn))
		}
	}
	return out
}

func buildCompoundPlatformPackContext(rt workflowrt.Runtime, cfg linear.ProjectConfig) (string, string) {
	platform := cfg.EffectivePlatform()
	pack, err := rt.LoadPack(platform)
	if err != nil {
		return platform, ""
	}
	var b strings.Builder
	for _, hat := range packs.AllHats() {
		guide := strings.TrimSpace(pack.HatGuide(hat))
		if guide == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "### Hat: %s (`packs/%s/%s`)\n\n%s", hat, pack.Config.Name, hat.Filename(), guide)
	}
	return pack.Config.Name, b.String()
}

func isAllowedCompoundAgentPath(cleaned string) bool {
	return slices.Contains(canonicalCompoundAgentPaths(), cleaned)
}

func collectChangedCompoundAgentPaths(changedFiles []string) map[string]bool {
	var out map[string]bool
	for _, raw := range changedFiles {
		cleaned := path.Clean(strings.TrimSpace(raw))
		if isAllowedCompoundAgentPath(cleaned) {
			if out == nil {
				out = make(map[string]bool)
			}
			out[cleaned] = true
		}
	}
	return out
}

func validateCompoundCandidateArchive(candidateTarB64 string, changedFiles []string) error {
	changedAgents := collectChangedCompoundAgentPaths(changedFiles)
	trimmed := strings.TrimSpace(candidateTarB64)
	if trimmed == "" {
		if len(changedAgents) > 0 {
			return errors.New("guardrail rejected .hatchery/agents/*.md change: missing candidate archive for content validation")
		}
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return fmt.Errorf("guardrail rejected candidate archive: decode base64: %w", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("guardrail rejected candidate archive: open gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("guardrail rejected candidate archive: read tar: %w", err)
		}
		if err := validateCompoundCandidateTarEntry(tr, hdr, changedAgents); err != nil {
			return err
		}
	}
}

func validateCompoundCandidateTarEntry(tr *tar.Reader, hdr *tar.Header, changedAgents map[string]bool) error {
	cleaned, skip, err := cleanCandidateTarEntryPath(hdr.Name)
	if err != nil || skip {
		return err
	}
	isLink := hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink
	if cleaned == compoundProjectHatcheryDir || cleaned == compoundProjectAgentsDir {
		if isLink {
			return fmt.Errorf("guardrail rejected symlink %q", cleaned)
		}
		return nil
	}
	if !strings.HasPrefix(cleaned, compoundProjectAgentsDir+"/") {
		return nil
	}
	return validateCompoundAgentTarFile(tr, hdr, cleaned, isLink, changedAgents[cleaned])
}

func cleanCandidateTarEntryPath(rawHeaderName string) (string, bool, error) {
	rawName := strings.TrimSpace(rawHeaderName)
	if rawName == "" || rawName == "." || rawName == "./" {
		return "", true, nil
	}
	if strings.ContainsAny(rawName, "\\\x00") || slices.Contains(strings.Split(rawName, "/"), "..") {
		return "", false, fmt.Errorf("guardrail rejected unsafe candidate archive entry %q", rawHeaderName)
	}
	cleaned := path.Clean(strings.TrimPrefix(rawName, "./"))
	if cleaned == "." {
		return "", true, nil
	}
	return cleaned, false, nil
}

func validateCompoundAgentTarFile(tr *tar.Reader, hdr *tar.Header, cleaned string, isLink, isChanged bool) error {
	if isLink {
		return fmt.Errorf("guardrail rejected symlink %q", cleaned)
	}
	if !isAllowedCompoundAgentPath(cleaned) {
		return fmt.Errorf("guardrail rejected disallowed file path(s): %s", cleaned)
	}
	if hdr.Typeflag != tar.TypeReg {
		return fmt.Errorf("guardrail rejected non-regular file %q", cleaned)
	}
	if !isChanged {
		return nil
	}
	content, err := io.ReadAll(io.LimitReader(tr, maxCompoundAgentDeltaBytes+1))
	if err != nil {
		return fmt.Errorf("guardrail rejected %s: read content: %w", cleaned, err)
	}
	if len(content) > maxCompoundAgentDeltaBytes {
		return fmt.Errorf("guardrail rejected %s: exceeds maximum size of %d bytes", cleaned, maxCompoundAgentDeltaBytes)
	}
	return validateCompoundAgentMarkdownContent(cleaned, string(content))
}

func validateCompoundAgentMarkdownContent(relPath, content string) error {
	if strings.Contains(content, "{{") || strings.Contains(content, "}}") {
		return fmt.Errorf("guardrail rejected %s: plain Markdown agent delta must not contain Go template delimiters ({{ or }})", relPath)
	}
	return nil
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
		cleaned == compoundProjectHatcheryDir ||
		strings.HasPrefix(cleaned, compoundProjectHatcheryDir+"/")
}

func isAllowedCompoundPathWithExtras(rawPath, extraAllowed, evalTasksDir string) bool {
	if isAllowedCompoundPath(rawPath) {
		return true
	}
	cleaned, ok := sanitizeCompoundExtraPath(rawPath)
	if !ok {
		return false
	}
	if extraAllowed != "" && cleaned == extraAllowed {
		return true
	}
	if evalTasksDir != "" && strings.HasPrefix(cleaned, evalTasksDir+"/") {
		return true
	}
	return false
}

func isAllowedCompoundPath(rawPath string) bool {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.HasSuffix(trimmed, "/") || strings.ContainsAny(trimmed, "\\\x00") {
		return false
	}
	if slices.Contains(strings.Split(trimmed, "/"), "..") {
		return false
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || !fs.ValidPath(cleaned) {
		return false
	}
	return isAllowedExactOrDirCompoundPath(cleaned) ||
		isAllowedCompoundAgentPath(cleaned) ||
		isAllowedSingleLevelCompoundFile(cleaned, "prompts/", "", ".tmpl") ||
		isAllowedSingleLevelCompoundFile(cleaned, "scripts/", "check-", ".sh")
}

func isAllowedExactOrDirCompoundPath(cleaned string) bool {
	switch cleaned {
	case "AGENTS.md", "openspec/config.yaml", "Makefile", ".golangci.yml":
		return true
	}
	return strings.HasPrefix(cleaned, ".agents/") ||
		strings.HasPrefix(cleaned, "evals/tasks/") ||
		strings.HasPrefix(cleaned, ".forgejo/workflows/")
}

func isAllowedSingleLevelCompoundFile(cleaned, dirPrefix, filePrefix, suffix string) bool {
	rest, ok := strings.CutPrefix(cleaned, dirPrefix)
	if !ok || strings.Contains(rest, "/") {
		return false
	}
	return strings.HasPrefix(rest, filePrefix) && strings.HasSuffix(rest, suffix)
}

func extractNewCompoundTaskIDsFromDir(changedFiles []string, evalTasksDir string) []string {
	prefix := strings.Trim(cmp.Or(strings.TrimSpace(evalTasksDir), linear.DefaultCompoundEvalTasksDir), "/") + "/"
	seen := make(map[string]bool)
	var out []string
	for _, f := range changedFiles {
		cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(f), `\`, "/"))
		rest, ok := strings.CutPrefix(cleaned, prefix)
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

func resolveCompoundModel(rt workflowrt.Runtime, override, projectName string, cfg linear.ProjectConfig) (models.ResolvedModel, error) {
	return rt.ResolveSingleRoleModel(projectName, cfg.Models, models.RoleCompounder, override)
}

func runCompoundAgyStep(ctx hatchet.Context, rt workflowrt.Runtime, spec workflowrt.AgyStepSpec) (microvm.Result, workflowrt.AgyJSONOutput, error) {
	if spec.Workflow == "" {
		spec.Workflow = compoundFlowWorkflowName
	}
	if spec.PromptSHA256 == "" {
		spec.PromptSHA256 = rt.PromptTemplateSHA256(spec.PromptName, spec.Prompt)
	}
	prep, err := workflowrt.PrepareAgentStep(rt, spec)
	if err != nil {
		return microvm.Result{}, workflowrt.AgyJSONOutput{}, err
	}
	res, parsed, authFailed, err := workflowrt.ExecuteAgentAttempt(ctx, rt, spec, prep, 0)
	if authFailed {
		return res, parsed, workflowrt.AuthFailureError(prep.Runner, spec.Stage)
	}
	return res, parsed, err
}

func parseAgyCompoundProposal(out workflowrt.AgyJSONOutput) (compoundProposal, error) {
	trimmed := strings.TrimSpace(string(out.StructuredOutput))
	if trimmed != "" && trimmed != "null" {
		if prop, err := parseCompoundProposal(trimmed); err == nil {
			return prop, nil
		}
	}
	return parseCompoundProposal(out.Response)
}

func parseCompoundProposal(raw string) (compoundProposal, error) {
	cleaned := workflowrt.StripJSONFences(raw)
	if cleaned == "" {
		return compoundProposal{}, errors.New("empty compound proposal response")
	}
	prop, err := workflowrt.UnmarshalJSONObjectWithFallback(cleaned, func(p compoundProposal) bool {
		return p.Summary != "" || p.TargetLayer != "" || len(p.ChangedFiles) > 0
	})
	if err != nil {
		return compoundProposal{}, fmt.Errorf("parse compound proposal JSON: %w", err)
	}
	prop.Summary = strings.TrimSpace(prop.Summary)
	prop.TargetLayer = strings.TrimSpace(prop.TargetLayer)
	prop.Rationale = strings.TrimSpace(prop.Rationale)
	prop.RegressionTaskID = strings.TrimSpace(prop.RegressionTaskID)
	prop.Reply = strings.TrimSpace(prop.Reply)
	return prop, nil
}

func handleEvalGate(ctx hatchet.DurableContext, raw compoundFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (compoundFlowState, error) {
	state, err := readCompoundParentState(ctx, parent)
	if err != nil {
		return compoundFlowState{}, err
	}
	if !state.ActionRequired || len(state.Targets) == 0 {
		state.Trace = append(state.Trace, "eval-gate:skipped")
		return state, nil
	}
	if rt.EvalGate == nil {
		return state, errors.New("eval-gate: harbor eval gate runner is not configured")
	}

	in := raw.withDefaults()
	workflowRunID := workflowrt.SafeWorkflowRunID(ctx, "")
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
	rt workflowrt.Runtime,
	in compoundFlowInput,
	runDate, workflowRunID string,
	target *compoundTargetState,
	trace *[]string,
) error {
	if target.NoOp {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound] skipping eval-gate for %s (no-op: %s)", target.Repo, target.SkippedReason))
		*trace = append(*trace, fmt.Sprintf("eval-gate:%s:skipped-no-op", target.Repo))
		return nil
	}
	cfg := rt.Projects[target.Project]
	for attempt := 1; attempt <= 2; attempt++ {
		target.EvalAttempts = attempt
		tiers := resolveCompoundEvalTiers(in.EvalTiers, target.ChangedFiles, target.NewCompoundTasks)
		resolvedModel, err := resolveCompoundModel(rt, in.Model, target.Project, cfg)
		if err != nil {
			return fmt.Errorf("eval-gate %s (attempt %d): %w", target.Repo, attempt, err)
		}
		designSystemPath, _ := allowedDesignSystemCompoundPath(cfg.UIDesign)
		evalResp, err := rt.EvalGate(ctx, workflowrt.HarborEvalGateRequest{
			RunDate:            runDate,
			Attempt:            attempt,
			Repo:               target.Repo,
			BaseBranch:         target.BaseBranch,
			CompoundBranch:     target.CompoundBranch,
			Model:              workflowrt.FormatExecutionModel(resolvedModel),
			Tiers:              tiers,
			Tasks:              in.EvalTasks,
			MaxTokenDeltaPct:   in.MaxTokenDeltaPct,
			BaselineTarB64:     target.BaselineTarB64,
			CandidateTarB64:    target.CandidateTarB64,
			NewCompoundTasks:   target.NewCompoundTasks,
			DesignSystemPath:   designSystemPath,
			EvalTasksDir:       cfg.Compound.EffectiveEvalTasksDir(),
			EvalMode:           cfg.Compound.EffectiveEvalMode(),
			RequireTargetTasks: true,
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
			rt.PostScoreNonFatal(ctx, "", workflowRunID, langfuse.ScoreCompoundEvalGate, 1.0, fmt.Sprintf("repo=%s attempt=%d", target.Repo, attempt))
			return nil
		}

		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound] eval-gate failed for %s (attempt %d): %s", target.Repo, attempt, strings.Join(reasons, "; ")))
		if attempt == 2 {
			target.EvalPassed = false
			target.SkippedReason = strings.Join(reasons, "; ")
			*trace = append(*trace, fmt.Sprintf("eval-gate:%s:failed", target.Repo))
			rt.PostScoreNonFatal(ctx, "", workflowRunID, langfuse.ScoreCompoundEvalGate, 0.0, fmt.Sprintf("repo=%s failed: %s", target.Repo, target.SkippedReason))
			return nil
		}

		feedback := buildEvalRetryFeedback(evalResp.ScorecardMD, reasons)
		if err := proposeCompoundForTarget(ctx, rt, in, runDate, target, feedback, attempt+1); err != nil {
			return err
		}
		if target.NoOp {
			workflowrt.SafeLog(ctx, fmt.Sprintf("[compound] skipping eval-gate retry for %s (no-op: %s)", target.Repo, target.SkippedReason))
			*trace = append(*trace, fmt.Sprintf("eval-gate:%s:skipped-no-op", target.Repo))
			return nil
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

func evaluateHarborScorecardGate(sc workflowrt.HarborScorecard, newCompoundTasks []string, maxTokenDeltaPct float64) (bool, []string) {
	var reasons []string
	if len(sc.Tasks) == 0 {
		reasons = append(reasons, "No evaluation tasks were executed.")
	}
	reasons = appendScorecardIntegrityFailures(reasons, sc)
	if len(sc.Regressions) > 0 {
		reasons = append(reasons, fmt.Sprintf("Detected %d regression(s).", len(sc.Regressions)))
	}
	if len(sc.NewTaskFailures) > 0 {
		reasons = append(reasons, fmt.Sprintf("Detected %d failing new task(s).", len(sc.NewTaskFailures)))
	}

	taskMap := make(map[string]workflowrt.HarborScorecardTaskRow, len(sc.Tasks))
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

func appendScorecardIntegrityFailures(reasons []string, sc workflowrt.HarborScorecard) []string {
	if len(sc.Tasks) == 0 {
		return reasons
	}
	baseTotal, basePassed, baseTokens, candTokens, rowExcCount := summarizeScorecardRows(sc)
	totalExceptions := max(len(sc.TrialExceptions), sc.Summary.BaselineExceptions+sc.Summary.CandidateExceptions, rowExcCount)
	if totalExceptions > 0 {
		reasons = append(reasons, fmt.Sprintf("Detected %d trial exception(s); refusing unreliable comparison.", totalExceptions))
	}
	if baseTotal > 0 && basePassed == 0 {
		reasons = append(reasons, fmt.Sprintf("Baseline passed 0/%d task(s); refusing vacuous comparison.", baseTotal))
	}
	if baseTokens == 0 || candTokens == 0 {
		reasons = append(reasons, fmt.Sprintf("Zero total tokens recorded (baseline=%d, candidate=%d); refusing vacuous comparison.", baseTokens, candTokens))
	}
	return reasons
}

func summarizeScorecardRows(sc workflowrt.HarborScorecard) (baseTotal, basePassed, baseTokens, candTokens, rowExceptions int) {
	for _, row := range sc.Tasks {
		if row.BaselinePassed != nil {
			baseTotal++
			if *row.BaselinePassed {
				basePassed++
			}
		}
		if row.BaselineTokens != nil {
			baseTokens += *row.BaselineTokens
		}
		if row.CandidateTokens != nil {
			candTokens += *row.CandidateTokens
		}
		if strings.TrimSpace(row.BaselineExceptionType) != "" {
			rowExceptions++
		}
		if strings.TrimSpace(row.CandidateExceptionType) != "" {
			rowExceptions++
		}
	}
	if sc.Summary.BaselineTotal > baseTotal {
		baseTotal = sc.Summary.BaselineTotal
	}
	if sc.Summary.BaselinePassed > basePassed {
		basePassed = sc.Summary.BaselinePassed
	}
	if sc.Summary.BaselineTotalTokens > baseTokens {
		baseTokens = sc.Summary.BaselineTotalTokens
	}
	if sc.Summary.CandidateTotalToken > candTokens {
		candTokens = sc.Summary.CandidateTotalToken
	}
	return baseTotal, basePassed, baseTokens, candTokens, rowExceptions
}

func appendScorecardRowFailures(reasons []string, row workflowrt.HarborScorecardTaskRow) []string {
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

func rowPassedFullReward(row workflowrt.HarborScorecardTaskRow) bool {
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

func handleOpenCompoundPR(ctx hatchet.DurableContext, raw compoundFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (compoundFlowState, error) {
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
	rt workflowrt.Runtime,
	in compoundFlowInput,
	runDate string,
	target *compoundTargetState,
	trace *[]string,
) error {
	if target.NoOp {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound] skipping PR for %s (no-op: %s)", target.Repo, target.SkippedReason))
		*trace = append(*trace, fmt.Sprintf("open-compound-pr:%s:skipped-no-op", target.Repo))
		return nil
	}
	if !target.EvalPassed && !in.OpenDraftOnFail {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound] skipping PR for %s because eval-gate failed (%s)", target.Repo, target.SkippedReason))
		*trace = append(*trace, fmt.Sprintf("open-compound-pr:%s:aborted", target.Repo))
		return nil
	}
	if in.DryRun {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound] dry_run=true; skipping branch push & PR for %s", target.Repo))
		*trace = append(*trace, fmt.Sprintf("open-compound-pr:%s:dry-run", target.Repo))
		return nil
	}
	if rt.Forge == nil {
		return errors.New("open-compound-pr: forge provider is not configured")
	}
	cfg, ok := rt.Projects[target.Project]
	if !ok {
		return fmt.Errorf("open-compound-pr: unknown project %q", target.Project)
	}
	if rt.Sandbox == nil {
		return errors.New("open-compound-pr: sandbox runner is not configured")
	}
	if err := pushCompoundBranch(ctx, rt, cfg, target); err != nil {
		return err
	}

	provider, err := rt.Forge(cfg.GitProvider, cfg.GitRemote)
	if err != nil {
		return fmt.Errorf("open-compound-pr: init forge provider: %w", err)
	}
	title := formatCompoundPRTitle(runDate, target.Proposal.Summary, target.EvalPassed, false)
	body := renderCompoundPRBody(*target, runDate)
	pr, updated, err := upsertCompoundPR(ctx, provider, *target, title, body, false)
	if err != nil {
		return err
	}
	target.PRNumber = pr.Number
	target.PRURL = pr.HTMLURL
	target.PRDraft = pr.Draft
	target.PRState = "open"
	target.PRUpdated = updated
	action := "open"
	if updated {
		action = "update"
	}
	*trace = append(*trace, fmt.Sprintf("open-compound-pr:%s:%s:#%d", target.Repo, action, pr.Number))
	return nil
}

//nolint:unparam // preserves task handler signature for package unit tests
func handleCompoundCIAndFix(ctx hatchet.DurableContext, raw compoundFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (compoundFlowState, error) {
	return New(rt).handleCompoundCIAndFix(ctx, raw, parent)
}

func (f Flow) handleCompoundCIAndFix(ctx hatchet.DurableContext, raw compoundFlowInput, parent *hatchet.Task) (compoundFlowState, error) {
	state, err := readCompoundParentState(ctx, parent)
	if err != nil {
		return compoundFlowState{}, err
	}
	if !state.ActionRequired || len(state.Targets) == 0 {
		state.Trace = append(state.Trace, "ci-and-fix:skipped")
		return state, nil
	}
	in := raw.withDefaults()
	if in.DryRun {
		state.Trace = append(state.Trace, "ci-and-fix:dry-run")
		return state, nil
	}
	workflowRunID := workflowrt.SafeWorkflowRunID(ctx, "")
	var ciErrs []error
	for i := range state.Targets {
		if err := f.verifyAndPublishCompoundTargetCI(ctx, in, state.RunDate, workflowRunID, &state.Targets[i], &state.Trace); err != nil {
			ciErrs = append(ciErrs, err)
		}
	}
	return state, errors.Join(ciErrs...)
}

func verifyAndPublishCompoundTargetCI(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in compoundFlowInput,
	runDate, workflowRunID string,
	target *compoundTargetState,
	trace *[]string,
) error {
	return New(rt).verifyAndPublishCompoundTargetCI(ctx, in, runDate, workflowRunID, target, trace)
}

func (f Flow) verifyAndPublishCompoundTargetCI(
	ctx hatchet.DurableContext,
	in compoundFlowInput,
	runDate, workflowRunID string,
	target *compoundTargetState,
	trace *[]string,
) error {
	if target.NoOp {
		*trace = append(*trace, fmt.Sprintf("ci-and-fix:%s:skipped-no-op", target.Repo))
		return nil
	}
	if target.PRNumber <= 0 || !target.EvalPassed {
		*trace = append(*trace, fmt.Sprintf("ci-and-fix:%s:skipped", target.Repo))
		return nil
	}
	if f.Forge == nil {
		return errors.New("ci-and-fix: forge provider is not configured")
	}
	cfg, ok := f.Projects[target.Project]
	if !ok {
		return fmt.Errorf("ci-and-fix: unknown project %q", target.Project)
	}
	provider, err := f.Forge(cfg.GitProvider, cfg.GitRemote)
	if err != nil {
		return fmt.Errorf("ci-and-fix: init forge provider: %w", err)
	}
	opts := compoundCIRunOptions{
		WorkflowName: compoundFlowWorkflowName,
		RunDate:      runDate,
		WorkflowID:   workflowRunID,
		Input:        in,
		PRNumber:     target.PRNumber,
	}
	if err := f.runCompoundCIAndFix(ctx, cfg, provider, opts, target, trace); err != nil {
		return fmt.Errorf("ci-and-fix %s#%d: %w", target.Repo, target.PRNumber, err)
	}
	if target.CIPassed {
		return finalizeCompoundPRReady(ctx, provider, cfg, runDate, target, trace)
	}
	return finalizeCompoundPRCIFailed(ctx, provider, runDate, target, trace)
}

func finalizeCompoundPRReady(
	ctx hatchet.Context,
	provider forge.Provider,
	cfg linear.ProjectConfig,
	runDate string,
	target *compoundTargetState,
	trace *[]string,
) error {
	title := formatCompoundPRTitle(runDate, target.Proposal.Summary, target.EvalPassed, false)
	body := renderCompoundPRBody(*target, runDate)
	pr, err := updateExistingCompoundPR(ctx, provider, target.Repo, target.PRNumber, title, body)
	if err != nil {
		return err
	}
	pr.Draft = pr.Draft || target.PRDraft
	pr, err = maybeMarkCompoundPRReady(ctx, provider, target.Repo, pr, true)
	if err != nil {
		return err
	}
	reviewers, err := requestCompoundReviewers(ctx, provider, cfg, target.Repo, pr.Number)
	if err != nil {
		return err
	}
	target.PRDraft = pr.Draft
	target.RequestedReview = reviewers
	*trace = append(*trace, fmt.Sprintf("ci-and-fix:%s:ready:#%d", target.Repo, target.PRNumber))
	return nil
}

func finalizeCompoundPRCIFailed(
	ctx hatchet.Context,
	provider forge.Provider,
	runDate string,
	target *compoundTargetState,
	trace *[]string,
) error {
	title := formatCompoundPRTitle(runDate, target.Proposal.Summary, target.EvalPassed, true)
	body := renderCompoundPRBody(*target, runDate)
	if _, err := updateExistingCompoundPR(ctx, provider, target.Repo, target.PRNumber, title, body); err != nil {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound] warning: failed updating PR #%d metadata after CI failure: %v", target.PRNumber, err))
	}
	comment := formatCompoundCIFailureComment("Compound PR CI verification failed", *target)
	if _, err := provider.CreatePRComment(ctx, target.Repo, target.PRNumber, comment); err != nil {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[compound] warning: failed posting CI failure comment on %s#%d: %v", target.Repo, target.PRNumber, err))
	}
	*trace = append(*trace, fmt.Sprintf("ci-and-fix:%s:blocked:#%d", target.Repo, target.PRNumber))
	return fmt.Errorf("ci-and-fix %s#%d: CI failed on %s: %s", target.Repo, target.PRNumber, shortCompoundSHA(target.HeadSHA), cmp.Or(strings.TrimSpace(target.CISummary), "checks failed"))
}

func pushCompoundBranch(ctx hatchet.Context, rt workflowrt.Runtime, cfg linear.ProjectConfig, target *compoundTargetState) error {
	pState := workflowrt.ProjectDevFlowState(cfg)
	stepRT := rt.WithProjectImage(target.RootfsImage)
	pushRes, err := stepRT.Sandbox.RunStep(ctx, "compound-push", 1, microvm.Request{
		Command:     buildCompoundPushCommand(target.CompoundBranch),
		ResumeFrom:  target.WorkspaceJobID,
		Image:       target.RootfsImage,
		Credentials: []string{pState.GitCredential()},
	})
	if err != nil {
		return fmt.Errorf("open-compound-pr: push branch %s for %s: %w", target.CompoundBranch, target.Repo, err)
	}
	if pushRes.ID != "" {
		target.WorkspaceJobID = pushRes.ID
	}
	if sha := workflowrt.ParseHeadSHA(pushRes.Stdout); sha != "" {
		target.HeadSHA = sha
	}
	return nil
}

func formatCompoundPRTitle(runDate, summary string, evalPassed, ciFailed bool) string {
	clean := cmp.Or(strings.TrimSpace(summary), "Trace-driven repository compounding")
	title := fmt.Sprintf("[Compound %s] %s", runDate, workflowrt.TruncateText(clean, 96))
	switch {
	case !evalPassed:
		title += " (Eval Gate Failed)"
	case ciFailed:
		title += " (CI Failed)"
	}
	return title
}

func requestCompoundReviewers(ctx context.Context, provider forge.Provider, cfg linear.ProjectConfig, repo string, prNumber int) ([]string, error) {
	reviewers := resolveCompoundReviewers(cfg, repo)
	if len(reviewers) == 0 {
		return nil, nil
	}
	requester, ok := provider.(forge.ReviewerRequester)
	if !ok {
		return nil, nil
	}
	if err := requester.RequestPRReviewers(ctx, repo, prNumber, reviewers); err != nil {
		return nil, fmt.Errorf("open-compound-pr: request reviewers on PR #%d: %w", prNumber, err)
	}
	return reviewers, nil
}

func upsertCompoundPR(ctx context.Context, provider forge.Provider, target compoundTargetState, title, body string, markReady bool) (forge.PullRequest, bool, error) {
	if existing, found, err := findOpenCompoundPR(ctx, provider, target); err != nil {
		return forge.PullRequest{}, false, err
	} else if found {
		pr, updErr := updateExistingCompoundPR(ctx, provider, target.Repo, existing.Number, title, body)
		if updErr != nil {
			return forge.PullRequest{}, false, updErr
		}
		pr, readyErr := maybeMarkCompoundPRReady(ctx, provider, target.Repo, pr, markReady)
		return pr, true, readyErr
	}

	pr, err := provider.CreateDraftPR(ctx, forge.CreatePRInput{
		Repo:  target.Repo,
		Head:  target.CompoundBranch,
		Base:  target.BaseBranch,
		Title: title,
		Body:  body,
		Draft: true,
	})
	if err != nil {
		return forge.PullRequest{}, false, fmt.Errorf("open-compound-pr: create PR for %s: %w", target.Repo, err)
	}
	pr, readyErr := maybeMarkCompoundPRReady(ctx, provider, target.Repo, pr, markReady)
	return pr, false, readyErr
}

func findOpenCompoundPR(ctx context.Context, provider forge.Provider, target compoundTargetState) (forge.PullRequest, bool, error) {
	finder, ok := provider.(forge.OpenPRFinder)
	if !ok {
		return forge.PullRequest{}, false, nil
	}
	existing, found, err := finder.FindOpenPR(ctx, target.Repo, target.CompoundBranch, target.BaseBranch)
	if err != nil {
		return forge.PullRequest{}, false, fmt.Errorf("open-compound-pr: find open PR for %s: %w", target.Repo, err)
	}
	return existing, found, nil
}

func maybeMarkCompoundPRReady(ctx context.Context, provider forge.Provider, repo string, pr forge.PullRequest, evalPassed bool) (forge.PullRequest, error) {
	if !evalPassed || !pr.Draft {
		return pr, nil
	}
	readyPR, err := provider.MarkPRReady(ctx, repo, pr.Number)
	if err != nil {
		return forge.PullRequest{}, fmt.Errorf("open-compound-pr: mark PR #%d ready: %w", pr.Number, err)
	}
	return readyPR, nil
}

func updateExistingCompoundPR(ctx context.Context, provider forge.Provider, repo string, number int, title, body string) (forge.PullRequest, error) {
	if updater, ok := provider.(forge.PRMetadataUpdater); ok {
		pr, err := updater.UpdatePR(ctx, repo, number, title, body)
		if err != nil {
			return forge.PullRequest{}, fmt.Errorf("open-compound-pr: update PR #%d: %w", number, err)
		}
		return pr, nil
	}
	pr, err := provider.UpdatePRBody(ctx, repo, number, body)
	if err != nil {
		return forge.PullRequest{}, fmt.Errorf("open-compound-pr: update PR #%d body: %w", number, err)
	}
	return pr, nil
}

func resolveCompoundReviewers(cfg linear.ProjectConfig, repo string) []string {
	candidates := cfg.Compound.Reviewers
	if len(candidates) == 0 {
		if owner, _, ok := strings.Cut(strings.Trim(strings.TrimSpace(repo), "/"), "/"); ok && strings.TrimSpace(owner) != "" {
			candidates = []string{strings.TrimSpace(owner)}
		}
	}
	bot := strings.TrimSpace(cfg.BotUsername)
	seen := make(map[string]bool, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		name := strings.TrimSpace(raw)
		if name == "" || (bot != "" && strings.EqualFold(name, bot)) {
			continue
		}
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, name)
	}
	return out
}

func buildCompoundPushCommand(branch string) string {
	return workflowrt.BuildGitCommitPushCommand(gitctrl.CommitPushOptions{
		Branch:         branch,
		NoStage:        true,
		ForceWithLease: true,
		SetUpstream:    true,
	})
}

func renderCompoundPRBody(target compoundTargetState, runDate string) string {
	var b strings.Builder
	summary := strings.TrimSpace(target.Proposal.Summary)
	rationale := strings.TrimSpace(target.Proposal.Rationale)

	b.WriteString("## Why\n\n")
	if rationale != "" {
		fmt.Fprintf(&b, "%s\n\n", rationale)
	} else if summary != "" {
		fmt.Fprintf(&b, "%s\n\n", summary)
	}

	if signal := formatCompoundSignalLine(target.Digest, runDate); signal != "" {
		fmt.Fprintf(&b, "%s\n\n", signal)
	}

	verdict := "FAIL"
	if target.EvalPassed {
		verdict = "PASS"
	}
	fmt.Fprintf(&b, "## Eval Gate: **%s**\n\n", verdict)
	sc := target.Scorecard
	baseTotal, basePassed, _, _, excCount := summarizeScorecardRows(sc)
	candTotal := max(sc.Summary.CandidateTotal, len(sc.Tasks))
	candPassed := sc.Summary.CandidatePassed
	if candPassed == 0 {
		for _, row := range sc.Tasks {
			if row.CandidatePassed {
				candPassed++
			}
		}
	}
	totalExc := max(len(sc.TrialExceptions), sc.Summary.BaselineExceptions+sc.Summary.CandidateExceptions, excCount)
	fmt.Fprintf(&b, "- **Pass Rate:** `%d/%d` -> `%d/%d` (`%d` regressions, `%d` exceptions)\n",
		basePassed, baseTotal, candPassed, candTotal, len(sc.Regressions), totalExc)
	maxDelta := sc.MaxTokenDeltaPct
	if maxDelta <= 0 {
		maxDelta = defaultMaxTokenDeltaPct
	}
	fmt.Fprintf(&b, "- **Median Token Delta:** `%+.2f%%` (limit `<= +%.2f%%`)\n", sc.MedianTokenDelta, maxDelta)
	fmt.Fprintf(&b, "- **`AGENTS.md` Net Delta:** `%+d` lines\n", target.AgentsMDNetDelta)
	writeCompoundPRCIStatusLine(&b, target)
	if compareURL := resolvePublicLangfuseURL(sc.LangfuseCompareURL); compareURL != "" {
		fmt.Fprintf(&b, "- **Langfuse Experiment:** [View per-task comparison](%s)\n", compareURL)
	}
	if !target.EvalPassed && len(sc.GateReasons) > 0 {
		b.WriteString("\n### Gate Failures\n\n")
		for _, reason := range sc.GateReasons {
			fmt.Fprintf(&b, "- %s\n", strings.TrimSpace(reason))
		}
	}
	return strings.TrimSpace(b.String())
}

func writeCompoundPRCIStatusLine(b *strings.Builder, target compoundTargetState) {
	switch {
	case target.CISkippedReason != "":
		fmt.Fprintf(b, "- **CI:** `SKIPPED` (%s)\n", strings.TrimSpace(target.CISkippedReason))
	case target.CIPassed:
		b.WriteString("- **CI:** `PASS`\n")
	case target.CICycles > 0:
		fmt.Fprintf(b, "- **CI:** `FAIL` (%s)\n", cmp.Or(strings.TrimSpace(target.CISummary), "checks failed"))
	}
}

func formatCompoundSignalLine(d langfuse.FrictionDigest, runDate string) string {
	issueSet := make(map[string]bool)
	for _, c := range d.Clusters {
		for _, id := range c.IssueIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				issueSet[trimmed] = true
			}
		}
	}
	issues := slices.Sorted(maps.Keys(issueSet))
	if d.TotalSessions == 0 && d.TotalObservations == 0 && len(issues) == 0 {
		return ""
	}
	line := fmt.Sprintf("_Mined `%s`: %d observations across %d sessions", runDate, d.TotalObservations, d.TotalSessions)
	if len(issues) > 0 {
		line += " (" + strings.Join(issues, ", ") + ")"
	}
	return line + "._"
}

func resolvePublicLangfuseURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	isLoopback := host == "127.0.0.1" || host == "localhost" || host == "::1"
	if !isLoopback {
		return trimmed
	}
	uiBase := strings.TrimRight(strings.TrimSpace(os.Getenv("HATCHERY_LANGFUSE_UI_URL")), "/")
	if uiBase == "" {
		return ""
	}
	uiParsed, err := url.Parse(uiBase)
	if err != nil || uiParsed.Scheme == "" || uiParsed.Host == "" {
		return ""
	}
	parsed.Scheme = uiParsed.Scheme
	parsed.Host = uiParsed.Host
	return parsed.String()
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

func RunLocalHarborCompare(ctx context.Context, req workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
	evalsDir := cmp.Or(strings.TrimSpace(os.Getenv("HATCHERY_EVALS_DIR")), defaultEvalsDir)
	jobsDir := cmp.Or(strings.TrimSpace(os.Getenv("HATCHERY_EVALS_JOBS_DIR")), defaultEvalsJobsDir)
	if err := os.MkdirAll(jobsDir, 0o755); err != nil { //nolint:gosec // Harbor docker compose mounts jobsDir
		return workflowrt.HarborEvalGateResponse{}, fmt.Errorf("create eval jobs dir: %w", err)
	}

	workRoot := filepath.Join(filepath.Dir(jobsDir), "work")
	if err := os.MkdirAll(workRoot, 0o755); err != nil { //nolint:gosec // Docker daemon mounts files under workRoot
		return workflowrt.HarborEvalGateResponse{}, fmt.Errorf("create eval work root: %w", err)
	}
	workDir, err := os.MkdirTemp(workRoot, fmt.Sprintf("compound-%s-a%d-", req.RunDate, req.Attempt))
	if err != nil {
		return workflowrt.HarborEvalGateResponse{}, fmt.Errorf("create eval work dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }() //nolint:gosec // workDir created by os.MkdirTemp under evals workRoot

	baselineDir := filepath.Join(workDir, "baseline")
	candidateDir := filepath.Join(workDir, "candidate")
	outDir := filepath.Join(workDir, "out")
	for _, dir := range []string{baselineDir, candidateDir, outDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // readable by Harbor eval subprocess
			return workflowrt.HarborEvalGateResponse{}, err
		}
	}
	if err := extractBase64TarGz(req.BaselineTarB64, baselineDir); err != nil {
		return workflowrt.HarborEvalGateResponse{}, fmt.Errorf("unpack baseline archive: %w", err)
	}
	if err := extractBase64TarGz(req.CandidateTarB64, candidateDir); err != nil {
		return workflowrt.HarborEvalGateResponse{}, fmt.Errorf("unpack candidate archive: %w", err)
	}

	pythonBin := filepath.Join(evalsDir, ".venv", "bin", "python")
	runSuitePy := filepath.Join(evalsDir, "runner", "run_suite.py")
	tasksDir := filepath.Join(evalsDir, "tasks")

	if err := preflightLocalHarborCompare(ctx, pythonBin, runSuitePy, baselineDir, candidateDir, tasksDir, req); err != nil {
		return workflowrt.HarborEvalGateResponse{}, err
	}

	env, err := buildHarborCompareEnv(evalsDir, jobsDir)
	if err != nil {
		return workflowrt.HarborEvalGateResponse{}, fmt.Errorf("prepare eval env: %w", err)
	}
	args := buildRunSuiteCompareArgs(runSuitePy, baselineDir, candidateDir, tasksDir, jobsDir, outDir, req)
	cmd := exec.CommandContext(ctx, pythonBin, args...) //nolint:gosec // fixed eval venv python and controlled CLI flags
	cmd.Dir = evalsDir
	cmd.Env = env
	outBytes, runErr := cmd.CombinedOutput()

	scorecardPath := filepath.Join(outDir, "scorecard.json")
	scBytes, readErr := os.ReadFile(scorecardPath) //nolint:gosec // fixed path under workDir
	if readErr != nil {
		return workflowrt.HarborEvalGateResponse{}, fmt.Errorf("run_suite.py compare failed (%w): %s", cmp.Or(runErr, readErr), workflowrt.TruncateText(string(outBytes), 2000))
	}
	var sc workflowrt.HarborScorecard
	if err := json.Unmarshal(scBytes, &sc); err != nil {
		return workflowrt.HarborEvalGateResponse{}, fmt.Errorf("decode scorecard.json: %w", err)
	}
	mdBytes, _ := os.ReadFile(filepath.Join(outDir, "scorecard.md")) //nolint:gosec // fixed path under workDir
	return workflowrt.HarborEvalGateResponse{
		Passed:      sc.Passed,
		GateReasons: sc.GateReasons,
		Scorecard:   sc,
		ScorecardMD: string(mdBytes),
	}, nil
}

func preflightLocalHarborCompare(ctx context.Context, pythonBin, runSuitePy, baselineDir, candidateDir, fallbackTasksDir string, req workflowrt.HarborEvalGateRequest) error {
	info, err := os.Stat(pythonBin) //nolint:gosec // operator-configured evals venv python path
	if err != nil || info.IsDir() {
		return fmt.Errorf("eval-gate preflight: python venv executable missing at %s", pythonBin)
	}
	if _, err := os.Stat(runSuitePy); err != nil { //nolint:gosec // operator-configured evals runner script path
		return fmt.Errorf("eval-gate preflight: run_suite.py missing at %s", runSuitePy)
	}
	evalRelDir, ok := sanitizeCompoundExtraPath(req.EvalTasksDir)
	if !ok {
		evalRelDir = linear.DefaultCompoundEvalTasksDir
	}
	baseTasks := filepath.Join(baselineDir, filepath.FromSlash(evalRelDir))
	candTasks := filepath.Join(candidateDir, filepath.FromSlash(evalRelDir))
	if req.RequireTargetTasks {
		if !dirHasHarborTask(baseTasks) || !dirHasHarborTask(candTasks) {
			return fmt.Errorf("eval-gate preflight: repo %s missing required Harbor tasks under %s/ (refusing cross-stack fallback)", req.Repo, evalRelDir)
		}
	}
	scanDirs := []string{baseTasks, candTasks}
	if !req.RequireTargetTasks || strings.EqualFold(strings.TrimSpace(req.EvalMode), linear.CompoundEvalModeProjectPlusTierA) {
		scanDirs = append(scanDirs, fallbackTasksDir)
	}
	evalsDir := filepath.Dir(filepath.Dir(runSuitePy))
	images := collectLocalHarborDockerImages(scanDirs...)
	for _, img := range images {
		if err := harborDockerInspectFn(ctx, img); err != nil {
			return fmt.Errorf("eval-gate preflight: required local Docker image %q not found (rebuild via ./deploy/ensure-eval-base.sh): %w", img, err)
		}
		if err := verifyEvalBaseImageFresh(ctx, evalsDir, img); err != nil {
			return err
		}
	}
	return nil
}

func defaultHarborDockerInspect(ctx context.Context, image string) error {
	return exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() //nolint:gosec // image validated to start with hatchery- and single token
}

func dirHasHarborTask(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, e.Name(), "task.toml")); err == nil { //nolint:gosec // task directory entry inside sanitized eval dir
			return true
		}
	}
	return false
}

func collectLocalHarborDockerImages(dirs ...string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			raw, readErr := os.ReadFile(filepath.Join(dir, e.Name(), "environment", "Dockerfile")) //nolint:gosec // fixed Dockerfile path inside eval task dir
			if readErr != nil {
				continue
			}
			for line := range strings.SplitSeq(string(raw), "\n") {
				img := parseLocalDockerFromImage(line)
				if img != "" && !seen[img] {
					seen[img] = true
					out = append(out, img)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func parseLocalDockerFromImage(line string) string {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 2 || !strings.EqualFold(fields[0], "FROM") {
		return ""
	}
	idx := 1
	if strings.HasPrefix(strings.ToLower(fields[idx]), "--platform=") {
		idx++
	}
	if idx >= len(fields) {
		return ""
	}
	img := strings.TrimSpace(fields[idx])
	if !strings.HasPrefix(img, "hatchery-") {
		return ""
	}
	return img
}

func buildRunSuiteCompareArgs(runSuitePy, baselineDir, candidateDir, tasksDir, jobsDir, outDir string, req workflowrt.HarborEvalGateRequest) []string {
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
	if ds := strings.TrimSpace(req.DesignSystemPath); ds != "" {
		args = append(args, "--design-system-path", ds)
	}
	if evalDir := strings.TrimSpace(req.EvalTasksDir); evalDir != "" {
		args = append(args, "--eval-tasks-dir", evalDir)
	}
	if mode := strings.TrimSpace(req.EvalMode); mode != "" {
		args = append(args, "--eval-mode", mode)
	}
	if req.RequireTargetTasks {
		args = append(args, "--require-target-tasks")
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
