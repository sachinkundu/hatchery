package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	"go.opentelemetry.io/otel/trace"

	"hatchery/internal/cockpit"
	"hatchery/internal/feedback"
	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
	"hatchery/internal/trajectory"
)

const (
	defaultDevFlowCycles         = 3
	defaultPlanModel             = "gemini-4-carbon-high"
	defaultPlanReviewModel       = "claude-opus-5-5-high"
	defaultImplModel             = "gemini-4-neon-high"
	defaultCodeReviewModel       = "claude-sonnet-5-5-high"
	defaultDevFlowModel          = defaultImplModel
	humanEventKey                = "linear:human:response"
	devFlowOpenWIPPRNode         = "open-wip-pr"
	maxApprovedDesignBundleBytes = 16 << 20
	defaultIOSPlanningImage      = "ios-planning.ext4"
)

type linearClient interface {
	GetIssue(ctx context.Context, idOrIdentifier string) (linear.Issue, error)
	MoveAndComment(ctx context.Context, issueIDOrIdentifier, stateName string, comment linear.CommentInput) error
	ListProjectIssues(ctx context.Context, filter linear.ListProjectIssuesFilter) ([]linear.Issue, error)
	ListIssueComments(ctx context.Context, issueIDOrIdentifier string) ([]linear.Comment, error)
	ResolveProjectTarget(ctx context.Context, projectName string) (linear.ProjectTarget, error)
	EnsureTeamWorkflowState(ctx context.Context, teamID, stateName, stateType string) (linear.WorkflowState, error)
	CreateIssue(ctx context.Context, in linear.CreateIssueInput) (linear.Issue, error)
}

type devFlowTriggerFunc func(ctx context.Context, payload linear.TriggerPayload) (string, error)

type bugFlowTriggerFunc func(ctx context.Context, payload linear.TriggerPayload) (string, error)

type epicReconcileTriggerFunc func(ctx context.Context, payload linear.EpicReconcilePayload) (string, error)

type exploratoryFlowTriggerFunc func(ctx context.Context, payload exploratoryFlowInput) (string, error)

type forgeFactory func(gitProvider, gitRemote string) (forge.Provider, error)

type devFlowRuntime struct {
	sandbox                sandboxRunner
	macosSandbox           sandboxRunner
	linear                 linearClient
	forge                  forgeFactory
	prompts                prompts.Store
	tracer                 trace.Tracer
	cockpit                cockpitEventPublisher
	langfuse               scorePoster
	langfuseMiner          langfuseFrictionMiner
	evalGate               harborEvalGateRunner
	trajectoryDir          string
	projects               map[string]linear.ProjectConfig
	modelsFile             string
	workerEnv              string
	triggerDevFlow         devFlowTriggerFunc
	triggerBugFlow         bugFlowTriggerFunc
	triggerEpicReconcile   epicReconcileTriggerFunc
	triggerExploratoryFlow exploratoryFlowTriggerFunc
	stagingCD              stagingCDDeployer
	feedbackSources        map[string]feedback.Source
	feedbackHTTPClient     *http.Client
	nowFn                  func() time.Time
}

func (rt devFlowRuntime) effectiveModelsFile() string {
	if p := strings.TrimSpace(rt.modelsFile); p != "" {
		return p
	}
	return strings.TrimSpace(os.Getenv(models.EnvModelsFile))
}

func (rt devFlowRuntime) effectiveWorkerEnv() string {
	if env := strings.ToLower(strings.TrimSpace(rt.workerEnv)); env != "" {
		return env
	}
	return models.EnvProd
}

func (rt devFlowRuntime) loadModelsConfig() (models.Config, error) {
	cfg, _, err := models.Load(rt.effectiveModelsFile())
	if err != nil {
		return models.Config{}, err
	}
	return cfg, nil
}

func (rt devFlowRuntime) lookupProjectForRepo(repo string) (string, linear.ProjectConfig, bool) {
	targetRepo := strings.Trim(strings.TrimSpace(repo), "/")
	if targetRepo == "" || len(rt.projects) == 0 {
		return "", linear.ProjectConfig{}, false
	}
	sortedKeys := slices.Sorted(maps.Keys(rt.projects))
	for _, key := range sortedKeys {
		cfg := rt.projects[key]
		if strings.EqualFold(strings.Trim(strings.TrimSpace(cfg.Repo), "/"), targetRepo) {
			return key, cfg, true
		}
	}
	for _, key := range sortedKeys {
		if strings.EqualFold(strings.TrimSpace(key), targetRepo) {
			return key, rt.projects[key], true
		}
	}
	return "", linear.ProjectConfig{}, false
}

var devFlowModelRoles = []string{
	models.RolePlanner,
	models.RolePlanReviewer,
	models.RoleProposer,
	models.RoleProposalReviewer,
	models.RoleDesigner,
	models.RoleDesignReviewer,
	models.RoleSpecTasks,
	models.RoleSpecTasksReviewer,
	models.RoleDemoPlanner,
	models.RoleImplementer,
	models.RoleCodeReviewer,
	models.RoleDemoVerifier,
	models.RoleArchiver,
	models.RoleCIFixer,
	models.RoleBugReproducer,
	models.RoleBugFixer,
	models.RoleBugReviewer,
}

func sameCanonicalModel(a, b string) bool {
	_, _, ca := models.NormalizeModelID(a)
	_, _, cb := models.NormalizeModelID(b)
	return ca != "" && ca == cb
}

// formatExecutionModel strips the default "ultra/" prefix for agy-backed models
// to preserve agy CLI and unit-test compatibility while keeping non-ultra
// providers qualified (e.g. "melious/glm-5.3") for dual-runner dispatch.
func formatExecutionModel(rm models.ResolvedModel) string {
	if rm.Provider == models.ProviderUltra {
		return rm.Slug
	}
	return rm.ID
}

func (rt devFlowRuntime) resolveSingleRoleModel(
	projectName string,
	projectModels map[string]string,
	role, payloadOverride string,
) (models.ResolvedModel, error) {
	cfg, err := rt.loadModelsConfig()
	if err != nil {
		return models.ResolvedModel{}, fmt.Errorf("load models config: %w", err)
	}
	var payload map[string]string
	if trimmed := strings.TrimSpace(payloadOverride); trimmed != "" {
		payload = map[string]string{role: trimmed}
	}
	return models.ResolveRole(cfg, models.ResolveInput{
		Env:              rt.effectiveWorkerEnv(),
		Project:          strings.TrimSpace(projectName),
		Role:             role,
		PayloadOverrides: payload,
		ProjectModels:    projectModels,
	})
}

// resolveExecutionModel resolves a raw execution model string (unqualified Ultra slug
// or canonical "<provider>/<slug>") against the live models.json catalog and providers.
func (rt devFlowRuntime) resolveExecutionModel(role, rawModel string) (models.ResolvedModel, error) {
	cfg, err := rt.loadModelsConfig()
	if err != nil {
		return models.ResolvedModel{}, fmt.Errorf("load models config: %w", err)
	}
	effectiveRole := strings.TrimSpace(role)
	if !models.ValidRole(effectiveRole) {
		effectiveRole = models.RoleImplementer
	}
	var payload map[string]string
	if trimmed := strings.TrimSpace(rawModel); trimmed != "" {
		payload = map[string]string{effectiveRole: trimmed}
	}
	return models.ResolveRole(cfg, models.ResolveInput{
		Env:              rt.effectiveWorkerEnv(),
		Role:             effectiveRole,
		PayloadOverrides: payload,
	})
}

func (rt devFlowRuntime) resolveDevFlowModels(
	in devFlowInput,
	repoOverride string,
) (devFlowModels, map[string]models.ResolvedModel, error) {
	cfg, err := rt.loadModelsConfig()
	if err != nil {
		return devFlowModels{}, nil, fmt.Errorf("load models config: %w", err)
	}
	targetRepo := strings.TrimSpace(repoOverride)
	if targetRepo == "" {
		targetRepo = strings.TrimSpace(in.Repo)
	}
	projectName, projCfg, found := rt.lookupProjectForRepo(targetRepo)
	if !found {
		projectName = strings.Trim(targetRepo, "/")
	}

	env := rt.effectiveWorkerEnv()
	payloadOverrides := in.Models.toOverridesMap()
	resolved := make(map[string]models.ResolvedModel, len(devFlowModelRoles))
	for _, role := range devFlowModelRoles {
		rm, resolveErr := models.ResolveRole(cfg, models.ResolveInput{
			Env:              env,
			Project:          projectName,
			Role:             role,
			PayloadOverrides: payloadOverrides,
			ProjectModels:    projCfg.Models,
		})
		if resolveErr != nil {
			return devFlowModels{}, nil, resolveErr
		}
		resolved[role] = rm
	}

	enforceDistinctDemoModels(cfg, env, in.Models, resolved)
	return buildResolvedDevFlowModels(resolved, in.Models.Concluder), resolved, nil
}

func enforceDistinctDemoModels(
	cfg models.Config,
	workerEnv string,
	rawModels devFlowModels,
	resolved map[string]models.ResolvedModel,
) {
	implID := resolved[models.RoleImplementer].ID
	candidates := []string{
		resolved[models.RolePlanReviewer].ID,
		resolved[models.RoleCodeReviewer].ID,
		resolved[models.RolePlanner].ID,
		models.ProviderUltra + "/" + defaultPlanReviewModel,
		models.ProviderUltra + "/" + defaultPlanModel,
	}
	if strings.TrimSpace(rawModels.DemoPlanner) == "" && sameCanonicalModel(resolved[models.RoleDemoPlanner].ID, implID) {
		if alt, ok := selectDistinctResolvedDemoModel(cfg, workerEnv, models.RoleDemoPlanner, implID, candidates); ok {
			resolved[models.RoleDemoPlanner] = alt
		}
	}
	if strings.TrimSpace(rawModels.DemoVerifier) == "" && sameCanonicalModel(resolved[models.RoleDemoVerifier].ID, implID) {
		if alt, ok := selectDistinctResolvedDemoModel(cfg, workerEnv, models.RoleDemoVerifier, implID, candidates); ok {
			resolved[models.RoleDemoVerifier] = alt
		}
	}
}

func selectDistinctResolvedDemoModel(
	cfg models.Config,
	workerEnv, role, implementerID string,
	candidates []string,
) (models.ResolvedModel, bool) {
	for _, cand := range candidates {
		if strings.TrimSpace(cand) == "" || sameCanonicalModel(cand, implementerID) {
			continue
		}
		rm, err := models.ResolveRole(cfg, models.ResolveInput{
			Env:              workerEnv,
			Role:             role,
			PayloadOverrides: map[string]string{role: cand},
		})
		if err == nil && !sameCanonicalModel(rm.ID, implementerID) {
			return rm, true
		}
	}
	return models.ResolvedModel{}, false
}

func buildResolvedDevFlowModels(resolved map[string]models.ResolvedModel, concluder string) devFlowModels {
	return devFlowModels{
		Planner:           formatExecutionModel(resolved[models.RolePlanner]),
		PlanReviewer:      formatExecutionModel(resolved[models.RolePlanReviewer]),
		Proposer:          formatExecutionModel(resolved[models.RoleProposer]),
		ProposalReviewer:  formatExecutionModel(resolved[models.RoleProposalReviewer]),
		Designer:          formatExecutionModel(resolved[models.RoleDesigner]),
		DesignReviewer:    formatExecutionModel(resolved[models.RoleDesignReviewer]),
		SpecTasks:         formatExecutionModel(resolved[models.RoleSpecTasks]),
		SpecTasksReviewer: formatExecutionModel(resolved[models.RoleSpecTasksReviewer]),
		DemoPlanner:       formatExecutionModel(resolved[models.RoleDemoPlanner]),
		Implementer:       formatExecutionModel(resolved[models.RoleImplementer]),
		CodeReviewer:      formatExecutionModel(resolved[models.RoleCodeReviewer]),
		DemoVerifier:      formatExecutionModel(resolved[models.RoleDemoVerifier]),
		Archiver:          formatExecutionModel(resolved[models.RoleArchiver]),
		CIFixer:           formatExecutionModel(resolved[models.RoleCIFixer]),
		BugReproducer:     formatExecutionModel(resolved[models.RoleBugReproducer]),
		BugFixer:          formatExecutionModel(resolved[models.RoleBugFixer]),
		BugReviewer:       formatExecutionModel(resolved[models.RoleBugReviewer]),
		Concluder:         defaultModel(concluder),
	}
}

func (rt devFlowRuntime) resolveDevFlowInput(raw devFlowInput, repoOverride string) (devFlowInput, error) {
	in := raw.withBaseDefaults()
	resolvedModels, _, err := rt.resolveDevFlowModels(in, repoOverride)
	if err != nil {
		return devFlowInput{}, err
	}
	in.Models = resolvedModels
	return in, nil
}

func (rt devFlowRuntime) resolveBugFlowInput(raw devFlowInput, repoOverride string) (devFlowInput, error) {
	in, err := rt.resolveDevFlowInput(raw, repoOverride)
	if err != nil {
		return devFlowInput{}, err
	}
	return withBugFlowBranchDefault(in), nil
}

func withBugFlowBranchDefault(in devFlowInput) devFlowInput {
	if strings.TrimSpace(in.Branch) == "" {
		in.Branch = "hatchery/fix-" + openSpecChangeID(in.IssueID)
	} else {
		in.Branch = strings.TrimSpace(in.Branch)
	}
	return in
}

func (rt devFlowRuntime) resolveDevFlowInputForState(raw devFlowInput, state devFlowState) (devFlowInput, error) {
	if state.ResolvedModels != (devFlowModels{}) {
		in := raw.withBaseDefaults()
		in.Models = state.ResolvedModels
		return in, nil
	}
	return rt.resolveDevFlowInput(raw, state.Repo)
}

func (rt devFlowRuntime) resolveBugFlowInputForState(raw devFlowInput, state devFlowState) (devFlowInput, error) {
	if state.ResolvedModels != (devFlowModels{}) {
		in := raw.withBaseDefaults()
		in.Models = state.ResolvedModels
		return withBugFlowBranchDefault(in), nil
	}
	return rt.resolveBugFlowInput(raw, state.Repo)
}

func (rt devFlowRuntime) now() time.Time {
	if rt.nowFn != nil {
		return rt.nowFn()
	}
	return time.Now().UTC()
}

func (rt devFlowRuntime) withProjectImage(image string) devFlowRuntime {
	if r, ok := rt.sandbox.(httpSandboxRunner); ok {
		if strings.TrimSpace(r.tenantEnv) == "" && strings.TrimSpace(rt.workerEnv) != "" {
			r = r.withTenantEnv(rt.effectiveWorkerEnv())
		}
		rt.sandbox = r.withImage(image)
	}
	return rt
}

func (rt devFlowRuntime) ensureProjectImage(ctx context.Context, workspaceJobID, repo, dockerfile string) (string, error) {
	ensurer, ok := rt.sandbox.(sandboxImageEnsurer)
	if !ok {
		return "", nil
	}
	if strings.TrimSpace(workspaceJobID) == "" || strings.TrimSpace(repo) == "" {
		return "", nil
	}
	return ensurer.EnsureImage(ctx, workspaceJobID, repo, strings.TrimSpace(dockerfile))
}

func (rt devFlowRuntime) resolveProjectDockerfile(repo, explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	targetRepo := strings.Trim(strings.TrimSpace(repo), "/")
	if targetRepo == "" || len(rt.projects) == 0 {
		return ""
	}
	for _, key := range slices.Sorted(maps.Keys(rt.projects)) {
		cfg := rt.projects[key]
		if strings.EqualFold(strings.Trim(strings.TrimSpace(cfg.Repo), "/"), targetRepo) {
			if df := strings.TrimSpace(cfg.Dockerfile); df != "" {
				return df
			}
		}
	}
	return ""
}

func (rt devFlowRuntime) resolveProjectStagingCD(repo string) bool {
	targetRepo := strings.Trim(strings.TrimSpace(repo), "/")
	if targetRepo == "" || len(rt.projects) == 0 {
		return false
	}
	for _, key := range slices.Sorted(maps.Keys(rt.projects)) {
		cfg := rt.projects[key]
		if strings.EqualFold(strings.Trim(strings.TrimSpace(cfg.Repo), "/"), targetRepo) && cfg.StagingCD {
			return true
		}
	}
	return false
}

func hasExplicitUIDesign(ui linear.UIDesignConfig) bool {
	return ui.Enabled ||
		strings.TrimSpace(ui.Platform) != "" ||
		strings.TrimSpace(ui.Provider) != "" ||
		strings.TrimSpace(ui.DesignSystemPath) != "" ||
		strings.TrimSpace(ui.ScreensPath) != "" ||
		len(ui.MobbinCollections) > 0 ||
		strings.TrimSpace(ui.MockupViewport) != ""
}

func (rt devFlowRuntime) resolveProjectUIDesign(repo string, explicit linear.UIDesignConfig) linear.UIDesignConfig {
	if hasExplicitUIDesign(explicit) {
		explicit.MobbinCollections = slices.Clone(explicit.MobbinCollections)
		return explicit
	}
	if _, projCfg, ok := rt.lookupProjectForRepo(repo); ok {
		ui := projCfg.UIDesign
		ui.MobbinCollections = slices.Clone(ui.MobbinCollections)
		return ui
	}
	return linear.UIDesignConfig{}
}

func (rt devFlowRuntime) deployToStagingIfEnabled(ctx hatchet.Context, state *devFlowState) error {
	if !state.StagingCD && !rt.resolveProjectStagingCD(state.Repo) {
		return nil
	}
	if rt.stagingCD == nil {
		return errors.New("conclude: staging CD is enabled but staging CD deployer is not configured")
	}
	minSHA := strings.TrimSpace(state.HeadSHA)
	ctx.Log(fmt.Sprintf("[cd] deploying %s (min_sha=%s) to staging before completion", state.Repo, minSHA))
	version, err := rt.stagingCD.DeployStaging(ctx, minSHA)
	if err != nil {
		return fmt.Errorf("conclude: deploy to staging: %w", err)
	}
	version = strings.TrimSpace(version)
	state.StagingVersion = version
	state.Trace = append(state.Trace, "cd:staging:"+version)
	ctx.Log(fmt.Sprintf("[cd] staging deployment live: %s", version))
	return nil
}

func (rt devFlowRuntime) linearFor(skip bool) linearClient {
	if skip {
		return nil
	}
	return rt.linear
}

func (rt devFlowRuntime) withLinearFor(skip bool) devFlowRuntime {
	rt.linear = rt.linearFor(skip)
	return rt
}

func (rt devFlowRuntime) withLinearForFlow(in devFlowInput, state devFlowState) devFlowRuntime {
	return rt.withLinearFor(in.SkipLinear || state.SkipLinear)
}

func (rt devFlowRuntime) withCodeRunner(state devFlowState) (devFlowRuntime, error) {
	rt = rt.withLinearFor(state.SkipLinear)
	if !state.usesMacOSCodeRunner() {
		if rt.sandbox == nil {
			return devFlowRuntime{}, errors.New("sandbox runner is not configured")
		}
		return rt.withProjectImage(state.effectiveRootfsImage()).withSandboxStream(state.IssueID, state.Repo, ""), nil
	}
	if rt.macosSandbox == nil {
		return devFlowRuntime{}, errors.New("macos sandbox runner is not configured for code_runner=macos")
	}
	codeRT := rt
	if mac, ok := rt.macosSandbox.(hatchetMacSandboxRunner); ok {
		mac = mac.withProjectContext(state.Repo, state.DeveloperDir).
			withGitFallback(state.GitRemote, state.Branch, state.BaseBranch, state.gitCredential()).
			withDurableWorkspaceHints(state.CodeWorkspaceJobID, state.CodeWorkerID, state.MacStreamTransferSupported)
		mac.issueID = state.IssueID
		mac.repo = state.Repo
		codeRT.sandbox = mac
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
	DemoPlanner       string `json:"demo_planner,omitempty"`
	Implementer       string `json:"implementer,omitempty"`
	CodeReviewer      string `json:"code_reviewer,omitempty"`
	DemoVerifier      string `json:"demo_verifier,omitempty"`
	Archiver          string `json:"archiver,omitempty"`
	CIFixer           string `json:"ci_fixer,omitempty"`
	BugReproducer     string `json:"bug_reproducer,omitempty"`
	BugFixer          string `json:"bug_fixer,omitempty"`
	BugReviewer       string `json:"bug_reviewer,omitempty"`
	// Deprecated: Concluder is retained for backwards-compatible JSON unmarshaling; conclude is pure-Go.
	Concluder string `json:"concluder,omitempty"`
}

type devFlowInput struct {
	IssueID                 string                `json:"issue_id,omitempty"`
	Title                   string                `json:"title,omitempty"`
	GitProvider             string                `json:"git_provider,omitempty"`
	GitRemote               string                `json:"git_remote,omitempty"`
	VMGitRemote             string                `json:"vm_git_remote,omitempty"`
	Repo                    string                `json:"repo,omitempty"`
	BaseBranch              string                `json:"base_branch,omitempty"`
	Branch                  string                `json:"branch,omitempty"`
	StartFrom               string                `json:"start_from,omitempty"`
	StopAfter               string                `json:"stop_after,omitempty"`
	ChangeID                string                `json:"change_id,omitempty"`
	PRNumber                int                   `json:"pr_number,omitempty"`
	ApprovedDesignBundleKey string                `json:"approved_design_bundle_key,omitempty"`
	BotUsername             string                `json:"bot_username,omitempty"`
	GitAuthorName           string                `json:"git_author_name,omitempty"`
	GitAuthorEmail          string                `json:"git_author_email,omitempty"`
	MaxPlanCycles           int                   `json:"max_plan_cycles,omitempty"`
	MaxImplCycles           int                   `json:"max_impl_cycles,omitempty"`
	MaxCICycles             int                   `json:"max_ci_cycles,omitempty"`
	WaitForHuman            bool                  `json:"wait_for_human,omitempty"`
	SkipLinear              bool                  `json:"skip_linear,omitempty"`
	AutoMerge               *bool                 `json:"auto_merge,omitempty"`
	SimulatePlanRevisions   int                   `json:"simulate_plan_revisions,omitempty"`
	SimulateImplRevisions   int                   `json:"simulate_impl_revisions,omitempty"`
	SimulateCIFailures      int                   `json:"simulate_ci_failures,omitempty"`
	Models                  devFlowModels         `json:"models,omitzero"`
	CodeRunner              string                `json:"code_runner,omitempty"`
	CIMode                  string                `json:"ci_mode,omitempty"`
	SetupCommand            string                `json:"setup_command,omitempty"`
	VerifyCommand           string                `json:"verify_command,omitempty"`
	DeveloperDir            string                `json:"developer_dir,omitempty"`
	Dockerfile              string                `json:"dockerfile,omitempty"`
	StagingCD               bool                  `json:"staging_cd,omitempty"`
	UIDesign                linear.UIDesignConfig `json:"ui_design,omitzero"`
}

type devFlowState struct {
	IssueID                    string                `json:"issue_id"`
	IssueDescription           string                `json:"issue_description,omitempty"`
	IssueComments              string                `json:"issue_comments,omitempty"`
	IssueLinks                 string                `json:"issue_links,omitempty"`
	IssueURL                   string                `json:"issue_url,omitempty"`
	Title                      string                `json:"title"`
	GitProvider                string                `json:"git_provider,omitempty"`
	GitRemote                  string                `json:"git_remote,omitempty"`
	VMGitRemote                string                `json:"vm_git_remote,omitempty"`
	Repo                       string                `json:"repo"`
	BaseBranch                 string                `json:"base_branch,omitempty"`
	BotUsername                string                `json:"bot_username,omitempty"`
	Branch                     string                `json:"branch"`
	ChangeID                   string                `json:"change_id,omitempty"`
	ChangeDir                  string                `json:"change_dir,omitempty"`
	ArchivedChangeDir          string                `json:"archived_change_dir,omitempty"`
	CodeRunner                 string                `json:"code_runner,omitempty"`
	CIMode                     string                `json:"ci_mode,omitempty"`
	SetupCommand               string                `json:"setup_command,omitempty"`
	VerifyCommand              string                `json:"verify_command,omitempty"`
	DeveloperDir               string                `json:"developer_dir,omitempty"`
	Dockerfile                 string                `json:"dockerfile,omitempty"`
	StagingCD                  bool                  `json:"staging_cd,omitempty"`
	UIDesign                   linear.UIDesignConfig `json:"ui_design,omitzero"`
	SkipLinear                 bool                  `json:"skip_linear,omitempty"`
	StagingVersion             string                `json:"staging_version,omitempty"`
	RootfsImage                string                `json:"rootfs_image,omitempty"`
	WorkspaceJobID             string                `json:"workspace_job_id,omitempty"`
	CodeWorkspaceJobID         string                `json:"code_workspace_job_id,omitempty"`
	CodeWorkerID               string                `json:"code_worker_id,omitempty"`
	MacStreamTransferSupported bool                  `json:"mac_stream_transfer_supported,omitempty"`
	ResolvedModels             devFlowModels         `json:"resolved_models,omitzero"`
	Plan                       string                `json:"plan,omitempty"`
	ProposalBranch             string                `json:"proposal_branch,omitempty"`
	ProposalPRNumber           int                   `json:"proposal_pr_number,omitempty"`
	ProposalPRURL              string                `json:"proposal_pr_url,omitempty"`
	ProposalCycles             int                   `json:"proposal_cycles,omitempty"`
	ProposalFeedbackCycles     int                   `json:"proposal_feedback_cycles,omitempty"`
	ProposalHumanNotes         string                `json:"proposal_human_notes,omitempty"`
	DesignBranch               string                `json:"design_branch,omitempty"`
	DesignPRNumber             int                   `json:"design_pr_number,omitempty"`
	DesignPRURL                string                `json:"design_pr_url,omitempty"`
	DesignCycles               int                   `json:"design_cycles,omitempty"`
	DesignFeedbackCycles       int                   `json:"design_feedback_cycles,omitempty"`
	ApprovedDesignBundleKey    string                `json:"approved_design_bundle_key,omitempty"`
	ApprovedDesignBundleB64    string                `json:"approved_design_bundle_b64,omitempty"`
	HasApprovedDesignMockups   bool                  `json:"has_approved_design_mockups,omitempty"`
	LinearContextBundleKey     string                `json:"linear_context_bundle_key,omitempty"`
	LinearContextBundleB64     string                `json:"linear_context_bundle_b64,omitempty"`
	HasLinearContextFiles      bool                  `json:"has_linear_context_files,omitempty"`
	SpecTasksCycles            int                   `json:"spec_tasks_cycles,omitempty"`
	DemoPlanCycles             int                   `json:"demo_plan_cycles,omitempty"`
	PlanPRNumber               int                   `json:"plan_pr_number,omitempty"`
	PlanPRURL                  string                `json:"plan_pr_url,omitempty"`
	PlanCycles                 int                   `json:"plan_cycles,omitempty"`
	PlanFeedbackCycles         int                   `json:"plan_feedback_cycles,omitempty"`
	PRNumber                   int                   `json:"pr_number,omitempty"`
	PRURL                      string                `json:"pr_url,omitempty"`
	HeadSHA                    string                `json:"head_sha,omitempty"`
	LastChangedFiles           []string              `json:"last_changed_files,omitempty"`
	Diff                       string                `json:"diff,omitempty"`
	ImplCycles                 int                   `json:"impl_cycles,omitempty"`
	ReviewVerdict              string                `json:"review_verdict,omitempty"`
	ReviewFeedback             string                `json:"review_feedback,omitempty"`
	DemoVerdict                string                `json:"demo_verdict,omitempty"`
	DemoFeedback               string                `json:"demo_feedback,omitempty"`
	DemoNotes                  []string              `json:"demo_notes,omitempty"`
	CIPassed                   bool                  `json:"ci_passed,omitempty"`
	CICycles                   int                   `json:"ci_cycles,omitempty"`
	VerifiedLocalCISHA         string                `json:"verified_local_ci_sha,omitempty"`
	PRApproved                 bool                  `json:"pr_approved,omitempty"`
	PRFeedbackCycles           int                   `json:"pr_feedback_cycles,omitempty"`
	BugReproStatus             string                `json:"bug_repro_status,omitempty"`
	RootCause                  string                `json:"root_cause,omitempty"`
	ReproTestPath              string                `json:"repro_test_path,omitempty"`
	ReproCommand               string                `json:"repro_command,omitempty"`
	FailureExcerpt             string                `json:"failure_excerpt,omitempty"`
	AutoMerged                 bool                  `json:"auto_merged,omitempty"`
	ShortCircuited             bool                  `json:"short_circuited,omitempty"`
	FinalState                 string                `json:"final_state,omitempty"`
	CompoundLog                string                `json:"compound_log,omitempty"`
	Report                     string                `json:"report,omitempty"`
	Trace                      []string              `json:"trace,omitempty"`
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

func (s devFlowState) HasIOSMobbinUIDesign() bool {
	return s.UIDesign.HasIOSMobbinUIDesign()
}

func (s devFlowState) effectiveRootfsImage() string {
	if s.usesMacOSCodeRunner() {
		return ""
	}
	return strings.TrimSpace(s.RootfsImage)
}

func (s devFlowState) planningRootfsImage() string {
	if img := s.effectiveRootfsImage(); img != "" {
		return img
	}
	if s.HasIOSMobbinUIDesign() {
		return cmp.Or(strings.TrimSpace(os.Getenv("HATCHERY_IOS_PLANNING_IMAGE")), defaultIOSPlanningImage)
	}
	return ""
}

func ensureIntakeRootfsImage(ctx hatchet.Context, rt devFlowRuntime, state *devFlowState) error {
	if state.usesMacOSCodeRunner() {
		return nil
	}
	image, err := rt.ensureProjectImage(ctx, state.codeWorkspaceID(), state.Repo, state.Dockerfile)
	if err != nil {
		return fmt.Errorf("intake: ensure rootfs image for %s: %w", state.Repo, err)
	}
	state.RootfsImage = image
	if image != "" {
		ctx.Log(fmt.Sprintf("[rootfs] using project image %s", image))
	}
	return nil
}

// refreshProjectRootfsImage re-evaluates the project rootfs image after agent code
// changes when a project explicitly configures a Dockerfile or already booted from a
// convention .hatchery/Dockerfile. It intentionally skips repositories with neither to
// avoid unpacking workspaces on every push, and fails fast if a Dockerfile edit breaks
// the image build so downstream checks never run against a stale environment.
func refreshProjectRootfsImage(ctx hatchet.Context, rt devFlowRuntime, state *devFlowState) error {
	if state.usesMacOSCodeRunner() {
		return nil
	}
	if strings.TrimSpace(state.Dockerfile) == "" && strings.TrimSpace(state.RootfsImage) == "" {
		return nil
	}
	image, err := rt.ensureProjectImage(ctx, state.codeWorkspaceID(), state.Repo, state.Dockerfile)
	if err != nil {
		return fmt.Errorf("refresh rootfs image for %s: %w", state.Repo, err)
	}
	if image != state.RootfsImage {
		ctx.Log(fmt.Sprintf("[rootfs] updated project image %q -> %q", state.RootfsImage, image))
		state.RootfsImage = image
	}
	return nil
}

// resolveCloneSetupCommand determines whether setup_command runs inline during the
// initial clone step. For Firecracker projects with an explicit dockerfile, setup_command
// is deferred until after EnsureImage builds the project rootfs; when no explicit
// dockerfile is set, it is guarded on the absence of .hatchery/Dockerfile so convention
// Dockerfiles also defer setup_command into the project rootfs.
func resolveCloneSetupCommand(setupCmd, dockerfile string, isMacOS bool) string {
	trimmed := strings.TrimSpace(setupCmd)
	if trimmed == "" || isMacOS {
		return trimmed
	}
	if strings.TrimSpace(dockerfile) != "" {
		return ""
	}
	return "if [ ! -f .hatchery/Dockerfile ]; then\n" + trimmed + "\nfi"
}

func buildProjectSetupCommand(setupCmd string) string {
	return strings.Join([]string{
		"set -eu",
		strings.TrimSpace(setupCmd),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}, "\n")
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

func (s *devFlowState) recordCodeWorkspaceResult(res microvm.Result) {
	if res.ID != "" {
		s.setCodeWorkspaceID(res.ID)
	}
	if !s.usesMacOSCodeRunner() {
		return
	}
	if w := strings.TrimSpace(res.WorkerID); w != "" {
		s.CodeWorkerID = w
	}
	if res.StreamTransferSupported {
		s.MacStreamTransferSupported = true
	}
}

type humanGateResponse struct {
	IssueID  string `json:"issue_id"`
	Gate     string `json:"gate"`
	Action   string `json:"action"`
	Feedback string `json:"feedback,omitempty"`
}

func (in devFlowInput) withBaseDefaults() devFlowInput {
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
	return in
}

func (in devFlowInput) withDefaults() devFlowInput {
	in = in.withBaseDefaults()
	in.Models = in.Models.withDefaults()
	return in
}

func (in devFlowInput) bugAutoMergeEnabled() bool {
	if in.AutoMerge == nil {
		return true
	}
	return *in.AutoMerge
}

func (in devFlowInput) withBugDefaults() devFlowInput {
	in = in.withDefaults()
	if strings.TrimSpace(in.Branch) == "" {
		in.Branch = "hatchery/fix-" + openSpecChangeID(in.IssueID)
	} else {
		in.Branch = strings.TrimSpace(in.Branch)
	}
	return in
}

func (in devFlowInput) cloneURL() string {
	if strings.TrimSpace(in.VMGitRemote) != "" {
		return strings.TrimSpace(in.VMGitRemote)
	}
	return strings.TrimSpace(in.GitRemote)
}

func (m devFlowModels) toOverridesMap() map[string]string {
	out := make(map[string]string)
	set := func(role, val string) {
		if trimmed := strings.TrimSpace(val); trimmed != "" {
			out[role] = trimmed
		}
	}
	set(models.RolePlanner, m.Planner)
	set(models.RolePlanReviewer, m.PlanReviewer)
	set(models.RoleProposer, m.Proposer)
	set(models.RoleProposalReviewer, m.ProposalReviewer)
	set(models.RoleDesigner, m.Designer)
	set(models.RoleDesignReviewer, m.DesignReviewer)
	set(models.RoleSpecTasks, m.SpecTasks)
	set(models.RoleSpecTasksReviewer, m.SpecTasksReviewer)
	set(models.RoleDemoPlanner, m.DemoPlanner)
	set(models.RoleImplementer, m.Implementer)
	set(models.RoleCodeReviewer, m.CodeReviewer)
	set(models.RoleDemoVerifier, m.DemoVerifier)
	set(models.RoleArchiver, m.Archiver)
	set(models.RoleCIFixer, m.CIFixer)
	set(models.RoleBugReproducer, m.BugReproducer)
	set(models.RoleBugFixer, m.BugFixer)
	set(models.RoleBugReviewer, m.BugReviewer)
	return out
}

func (m devFlowModels) withDefaults() devFlowModels {
	m.Planner = defaultModelFallback(m.Planner, defaultPlanModel)
	m.PlanReviewer = defaultModelFallback(m.PlanReviewer, defaultPlanReviewModel)
	m.Proposer = defaultModelFallback(m.Proposer, m.Planner)
	m.ProposalReviewer = defaultModelFallback(m.ProposalReviewer, m.PlanReviewer)
	m.Designer = defaultModelFallback(m.Designer, m.Planner)
	m.DesignReviewer = defaultModelFallback(m.DesignReviewer, m.PlanReviewer)
	m.SpecTasks = defaultModelFallback(m.SpecTasks, m.Planner)
	m.SpecTasksReviewer = defaultModelFallback(m.SpecTasksReviewer, m.PlanReviewer)
	m.Implementer = defaultModelFallback(m.Implementer, defaultImplModel)
	m.CodeReviewer = defaultModelFallback(m.CodeReviewer, defaultCodeReviewModel)
	m.DemoPlanner = distinctDemoModel(m.DemoPlanner, m.PlanReviewer, m.CodeReviewer, defaultPlanModel, m.Implementer)
	m.DemoVerifier = distinctDemoModel(m.DemoVerifier, m.PlanReviewer, m.CodeReviewer, defaultPlanModel, m.Implementer)
	m.Archiver = defaultModelFallback(m.Archiver, m.Implementer)
	m.CIFixer = defaultModelFallback(m.CIFixer, m.Implementer)
	m.BugReproducer = defaultModelFallback(m.BugReproducer, m.Implementer)
	m.BugFixer = defaultModelFallback(m.BugFixer, m.Implementer)
	m.BugReviewer = defaultModelFallback(m.BugReviewer, m.CodeReviewer)
	m.Concluder = defaultModel(m.Concluder)
	return m
}

func defaultModelFallback(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return defaultModel(fallback)
}

func distinctDemoModel(explicit, preferredFallback, alt1, alt2, implementer string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	for _, candidate := range []string{preferredFallback, alt1, alt2} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" && !sameCanonicalModel(trimmed, implementer) {
			return trimmed
		}
	}
	return defaultModel(preferredFallback)
}

func registerDevFlowWorkflows(client *hatchet.Client, rt devFlowRuntime) []hatchet.WorkflowBase {
	return []hatchet.WorkflowBase{
		registerDevFlow(client, rt),
		registerBugFlow(client, rt),
		registerExploratoryFlow(client, rt),
		registerCompoundFlow(client, rt),
		registerFeedbackFlow(client, rt),
		registerEpicLaunchWorkflow(client, rt),
		registerEpicReconcileWorkflow(client, rt),
	}
}

func defaultModel(value string) string {
	if strings.TrimSpace(value) == "" {
		return defaultDevFlowModel
	}
	return value
}

func sandboxTaskOpts(parents ...*hatchet.Task) []hatchet.TaskOption {
	opts := []hatchet.TaskOption{
		hatchet.WithExecutionTimeout(sandboxTaskLimit),
		hatchet.WithScheduleTimeout(sandboxScheduleLimit),
	}
	if len(parents) > 0 {
		opts = append(opts, hatchet.WithParents(parents...))
	}
	return opts
}

func archiveChangeConcurrency() *hatchet.Concurrency {
	one := int32(1)
	roundRobin := hatchet.GroupRoundRobin
	return &hatchet.Concurrency{
		Expression:    bugFlowRepoConcurrencyExpr,
		MaxRuns:       &one,
		LimitStrategy: &roundRobin,
	}
}

func archiveChangeTaskOpts(parents ...*hatchet.Task) []hatchet.TaskOption {
	return append(sandboxTaskOpts(parents...), hatchet.WithConcurrency(archiveChangeConcurrency()))
}

func registerDevFlow(client *hatchet.Client, rt devFlowRuntime) hatchet.WorkflowBase {
	wf, _ := buildDevFlow(client, rt)
	return wf
}

func wrapResolvedDurableTask(
	rt devFlowRuntime,
	parent *hatchet.Task,
	fn func(hatchet.DurableContext, devFlowInput, *hatchet.Task, devFlowRuntime) (devFlowState, error),
) func(hatchet.DurableContext, devFlowInput) (devFlowState, error) {
	return func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		state, stateErr := readParentState(ctx, parent)
		if stateErr == nil && state.ResolvedModels != (devFlowModels{}) {
			in := raw.withBaseDefaults()
			in.Models = state.ResolvedModels
			return fn(ctx, in, parent, rt.withLinearFor(in.SkipLinear))
		}
		in, err := rt.resolveDevFlowInput(raw, "")
		if err != nil {
			return devFlowState{}, err
		}
		return fn(ctx, in, parent, rt.withLinearFor(in.SkipLinear))
	}
}

func buildDevFlow(client *hatchet.Client, rt devFlowRuntime) (hatchet.WorkflowBase, []*hatchet.Task) {
	wf := client.NewWorkflow("dev-flow")

	intake := wf.NewTask("intake", func(ctx hatchet.Context, raw devFlowInput) (devFlowState, error) {
		return handleIntake(ctx, raw, rt.withLinearFor(raw.SkipLinear))
	}, sandboxTaskOpts()...)

	proposeAndReview := wf.NewDurableTask("propose-and-review", wrapResolvedDurableTask(rt, intake, handleProposeAndReview), sandboxTaskOpts(intake)...)

	designAndReview := wf.NewDurableTask("design-and-review", wrapResolvedDurableTask(rt, proposeAndReview, handleDesignAndReview), sandboxTaskOpts(proposeAndReview)...)

	specsAndTasks := wf.NewDurableTask("specs-and-tasks", wrapResolvedDurableTask(rt, designAndReview, handleSpecsAndTasks), sandboxTaskOpts(designAndReview)...)

	planDemo := wf.NewDurableTask("plan-demo", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handlePlanDemo(ctx, raw, specsAndTasks, rt.withLinearFor(raw.SkipLinear))
	}, sandboxTaskOpts(specsAndTasks)...)

	openWIPPR := wf.NewTask(devFlowOpenWIPPRNode, func(ctx hatchet.Context, raw devFlowInput) (devFlowState, error) {
		return handleOpenWIPPR(ctx, raw, planDemo, rt.withLinearFor(raw.SkipLinear))
	}, sandboxTaskOpts(planDemo)...)

	applyChange := wf.NewDurableTask("apply-change", wrapResolvedDurableTask(rt, openWIPPR, handleApplyChange), sandboxTaskOpts(openWIPPR)...)

	ciAndFix := wf.NewDurableTask("ci-and-fix", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handleCIAndFix(ctx, raw, applyChange, rt.withLinearFor(raw.SkipLinear))
	}, sandboxTaskOpts(applyChange)...)

	codeReview := wf.NewDurableTask("code-review", wrapResolvedDurableTask(rt, ciAndFix, handleCodeReview), sandboxTaskOpts(ciAndFix)...)

	prReview := wf.NewDurableTask("pr-review", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handlePRReview(ctx, raw, codeReview, rt.withLinearFor(raw.SkipLinear))
	}, sandboxTaskOpts(codeReview)...)

	archiveChange := wf.NewDurableTask("archive-change", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handleArchiveChange(ctx, raw, prReview, rt.withLinearFor(raw.SkipLinear))
	}, archiveChangeTaskOpts(prReview)...)

	conclude := wf.NewDurableTask("conclude", func(ctx hatchet.DurableContext, raw devFlowInput) (devFlowState, error) {
		return handleConclude(ctx, raw, archiveChange, rt.withLinearFor(raw.SkipLinear))
	}, sandboxTaskOpts(archiveChange)...)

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

func readParentState(ctx hatchet.Context, parent *hatchet.Task) (devFlowState, error) {
	var state devFlowState
	if err := ctx.ParentOutput(parent, &state); err != nil {
		name := "parent"
		if parent != nil && parent.GetName() != "" {
			name = parent.GetName()
		}
		return devFlowState{}, fmt.Errorf("read %s output: %w", name, err)
	}
	return state, nil
}

var devFlowStageOrder = []string{
	"intake",
	"propose-and-review",
	"design-and-review",
	"specs-and-tasks",
	"plan-demo",
	devFlowOpenWIPPRNode,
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

func shouldSkipDevFlowStage(raw devFlowInput, currentStage string) bool {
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

func skipDevFlowStageIfNeeded(ctx hatchet.Context, raw devFlowInput, parent *hatchet.Task, stage string) (devFlowState, bool, error) {
	if !shouldSkipDevFlowStage(raw, stage) {
		return devFlowState{}, false, nil
	}
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, false, err
	}
	ctx.Log(fmt.Sprintf("[skip:%s] start_from=%q stop_after=%q; passing parent state through", stage, strings.TrimSpace(raw.StartFrom), strings.TrimSpace(raw.StopAfter)))
	state.Trace = append(state.Trace, "skip:"+stage)
	return state, true, nil
}

func seedIntakeOpenPR(ctx context.Context, rt devFlowRuntime, in devFlowInput, state *devFlowState) {
	if state == nil {
		return
	}
	if in.PRNumber > 0 {
		state.PRNumber = in.PRNumber
	}
	if rt.forge == nil {
		return
	}
	provider, err := rt.forge(state.GitProvider, state.GitRemote)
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

func initDevFlowStateFromInput(rt devFlowRuntime, in devFlowInput) (devFlowState, bool) {
	branch := strings.TrimSpace(in.Branch)
	if branch == "" {
		branch = "hatchery/" + strings.ToLower(in.IssueID)
	}
	changeID := strings.TrimSpace(in.ChangeID)
	if changeID == "" {
		changeID = openSpecChangeID(in.IssueID)
	}
	startIdx, hasStartFrom := devFlowStageIndex(in.StartFrom)
	resumeExistingBranch := hasStartFrom && startIdx > 0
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
		Dockerfile:     rt.resolveProjectDockerfile(in.Repo, in.Dockerfile),
		StagingCD:      in.StagingCD || rt.resolveProjectStagingCD(in.Repo),
		UIDesign:       rt.resolveProjectUIDesign(in.Repo, in.UIDesign),
		SkipLinear:     in.SkipLinear,
		ResolvedModels: in.Models,
	}
	if key := strings.TrimSpace(in.ApprovedDesignBundleKey); key != "" {
		state.ApprovedDesignBundleKey = key
		state.HasApprovedDesignMockups = true
	}
	return state, resumeExistingBranch
}

func cloneIntakeWorkspace(
	ctx hatchet.Context,
	rt devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	cloneURL string,
	resumeExistingBranch bool,
) error {
	cmd := buildCloneCommand(cloneURL, state.BaseBranch, state.Branch, in.GitAuthorName, in.GitAuthorEmail)
	if resumeExistingBranch {
		cmd = buildCodeCheckoutCommand(cloneURL, state.Branch, in.GitAuthorName, in.GitAuthorEmail, "")
	}
	res, err := rt.sandbox.RunStep(ctx, "intake", 1, microvm.Request{
		Command:     cmd,
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return fmt.Errorf("intake: clone repo %s: %w", state.Repo, err)
	}
	state.WorkspaceJobID = res.ID
	if sha := parseHeadSHA(res.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if !resumeExistingBranch {
		state.Trace = append(state.Trace, "intake:clone")
		return nil
	}
	state.Trace = append(state.Trace, "intake:checkout-existing")
	if shouldSkipDevFlowStage(in, "apply-change") || in.PRNumber > 0 {
		seedIntakeOpenPR(ctx, rt, in, state)
	}
	return nil
}

func handleIntake(ctx hatchet.Context, raw devFlowInput, rt devFlowRuntime) (devFlowState, error) {
	if rt.sandbox == nil {
		return devFlowState{}, errors.New("intake: sandbox runner is not configured")
	}
	if err := validateDevFlowStageRange(raw.StartFrom, raw.StopAfter); err != nil {
		return devFlowState{}, fmt.Errorf("intake: %w", err)
	}
	in, err := rt.resolveDevFlowInput(raw, "")
	if err != nil {
		return devFlowState{}, fmt.Errorf("intake: %w", err)
	}
	cloneURL := in.cloneURL()
	if cloneURL == "" {
		return devFlowState{}, errors.New("intake: git_remote or vm_git_remote is required")
	}

	state, resumeExistingBranch := initDevFlowStateFromInput(rt, in)

	rt = rt.withLinearFor(state.SkipLinear)
	if lin := rt.linearFor(state.SkipLinear); lin != nil {
		ic, err := fetchLinearIssueContext(ctx, lin, in.IssueID)
		if err != nil {
			return devFlowState{}, fmt.Errorf("intake: fetch linear issue %s: %w", in.IssueID, err)
		}
		if err := applyLinearIssueContext(rt, &state, ic); err != nil {
			return devFlowState{}, fmt.Errorf("intake: prepare linear context %s: %w", in.IssueID, err)
		}
	} else if state.SkipLinear {
		ctx.Log(fmt.Sprintf("[linear] skip_linear=true; skipping Linear API calls for %s", state.IssueID))
	}

	if err := cloneIntakeWorkspace(ctx, rt, in, &state, cloneURL, resumeExistingBranch); err != nil {
		return devFlowState{}, err
	}
	if err := ensureIntakeRootfsImage(ctx, rt, &state); err != nil {
		return state, err
	}
	if err := materializeLinearContextBundle(ctx, rt, &state, false, linearContextMaterializedTrace, state.planningRootfsImage()); err != nil {
		return state, fmt.Errorf("intake: %w", err)
	}

	if !shouldSkipDevFlowStage(in, "propose-and-review") {
		if err := rt.moveLinear(ctx, state.IssueID, "Planning", "", ""); err != nil {
			return state, fmt.Errorf("intake: move linear issue to Planning: %w", err)
		}
		state.Trace = append(state.Trace, "linear:Planning")
	}
	return state, nil
}

func formatOpenWIPPRComment(state devFlowState) string {
	if state.PRNumber > 0 {
		return fmt.Sprintf("WIP Draft PR #%d opened (follow implementation commits live): %s", state.PRNumber, state.PRURL)
	}
	return fmt.Sprintf("WIP Draft PR opened (follow implementation commits live): %s", state.PRURL)
}

func handleOpenWIPPR(ctx hatchet.Context, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, devFlowOpenWIPPRNode); err != nil || skipped {
		return state, err
	}
	if rt.sandbox == nil {
		return devFlowState{}, errors.New("open-wip-pr: sandbox runner is not configured")
	}
	if rt.forge == nil {
		return devFlowState{}, errors.New("open-wip-pr: forge provider is not configured")
	}
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	state.ensureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || raw.SkipLinear
	rt = rt.withLinearFor(state.SkipLinear).withProjectImage(state.effectiveRootfsImage())

	pushCmd := buildOpenPRPushCommand(state.BaseBranch, state.Branch, state.IssueID, state.Title, state.ChangeID)
	pushRes, err := rt.sandbox.RunStep(ctx, devFlowOpenWIPPRNode, 1, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.effectiveRootfsImage(),
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("open-wip-pr: push branch %s: %w", state.Branch, err)
	}
	state.WorkspaceJobID = pushRes.ID
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if files := parseChangedFiles(pushRes.Stdout); len(files) > 0 {
		state.LastChangedFiles = append(state.LastChangedFiles, files...)
	}

	provider, err := rt.forge(state.GitProvider, state.GitRemote)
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

	if err := rt.moveLinear(ctx, state.IssueID, "In Progress", "Hatchery", formatOpenWIPPRComment(state)); err != nil {
		return state, fmt.Errorf("open-wip-pr: move issue to In Progress: %w", err)
	}
	state.Trace = append(state.Trace, devFlowOpenWIPPRNode+":"+state.PRURL, "linear:In Progress")
	return state, nil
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
	state.recordCodeWorkspaceResult(res)
	if sha := parseHeadSHA(res.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "macos:checkout")
	return nil
}

const wipDraftPRPlaceholder = "Implementation and visual demo verification are in progress"

func buildDraftPRBody(state devFlowState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Automated OpenSpec draft PR for **%s**", state.IssueID)
	if state.IssueURL != "" {
		fmt.Fprintf(&b, " ([Linear](%s))", state.IssueURL)
	}
	if state.ChangeID != "" {
		fmt.Fprintf(&b, " — OpenSpec change `%s`", state.ChangeID)
	}
	b.WriteString(". " + wipDraftPRPlaceholder + " — this description will be replaced with the verified visual demo when ready for review.\n")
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
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "ci-and-fix"); err != nil || skipped {
		return state, err
	}
	if rt.forge == nil {
		return devFlowState{}, errors.New("ci-and-fix: forge provider is not configured")
	}
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	in, err := rt.resolveDevFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("ci-and-fix: %w", err)
	}
	return runCIAndFix(ctx, in, state, rt)
}

func runCIAndFix(ctx hatchet.DurableContext, in devFlowInput, state devFlowState, rt devFlowRuntime) (devFlowState, error) {
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("ci-and-fix: %w", err)
	}

	var provider forge.Provider
	if codeRT.forge != nil {
		provider, err = codeRT.forge(state.GitProvider, state.GitRemote)
		if err != nil {
			return state, fmt.Errorf("ci-and-fix: init forge provider: %w", err)
		}
	}
	if provider == nil && !state.usesLocalCI() {
		return state, errors.New("ci-and-fix: forge provider is not configured")
	}

	if err := codeRT.moveLinear(ctx, state.IssueID, "CI & Fixing", "", ""); err != nil {
		return state, fmt.Errorf("ci-and-fix: move issue to CI & Fixing: %w", err)
	}
	state.Trace = append(state.Trace, "linear:CI & Fixing")

	ciPhase := "build"
	if strings.TrimSpace(state.ChangeID) == "" {
		ciPhase = "ci_and_merge"
	}
	codeRT.emitLedgerStep(ctx, state.IssueID, cockpit.LedgerStepPayload{
		Phase:  ciPhase,
		StepID: "ci-and-fix",
		Title:  "CI verification",
		State:  "running",
	})
	if err := ensureCIGreen(ctx, codeRT, in, provider, &state, "CI & Fixing"); err != nil {
		codeRT.emitLedgerStep(ctx, state.IssueID, cockpit.LedgerStepPayload{
			Phase:    ciPhase,
			StepID:   "ci-and-fix",
			Title:    "CI verification",
			Subtitle: err.Error(),
			State:    "failed",
		})
		return state, err
	}
	codeRT.emitLedgerStep(ctx, state.IssueID, cockpit.LedgerStepPayload{
		Phase:  ciPhase,
		StepID: "ci-and-fix",
		Title:  "CI verification",
		State:  "done",
	})
	codeRT.recordCIFirstPass(ctx, state)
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
	rt = rt.withLinearForFlow(in, *state)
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
		if !in.WaitForHuman {
			return fmt.Errorf("ci-and-fix: CI failed after %d cycle(s) on %s (HEAD %s): %s", in.MaxCICycles, state.Branch, state.HeadSHA, lastSummary)
		}
		humanGuidance, err = escalateCIFailure(ctx, rt, in, provider, state, restoreState, lastSummary, lastLogs)
		if err != nil {
			return err
		}
	}
}

func escalateCIFailure(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	provider forge.Provider,
	state *devFlowState,
	restoreState, lastSummary, lastLogs string,
) (string, error) {
	escComment := formatCIEscalationComment(*state, in.MaxCICycles, lastSummary, lastLogs)
	if err := rt.moveLinear(ctx, state.IssueID, "Needs Human", "Hatchery CI", escComment); err != nil {
		return "", fmt.Errorf("ci-and-fix: move issue to Needs Human: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Needs Human")
	rt.emitNeedsHumanWaiting(ctx, state.IssueID, "build", "ci-and-fix", "CI checks failed")

	gate, err := waitHumanGate(ctx, in, state.IssueID, "ci-escalation", &state.Trace)
	if err != nil {
		return "", err
	}
	if gate.Action == "abort" {
		return "", fmt.Errorf("dev-flow aborted at CI escalation: %s", gate.Feedback)
	}
	if state.PRNumber > 0 && provider != nil {
		if pr, prErr := provider.GetPR(ctx, state.Repo, state.PRNumber); prErr == nil && pr.HeadSHA != "" {
			state.HeadSHA = pr.HeadSHA
		}
	}
	if err := rt.moveLinear(ctx, state.IssueID, restoreState, "", ""); err != nil {
		return "", fmt.Errorf("ci-and-fix: restore issue state %s: %w", restoreState, err)
	}
	state.Trace = append(state.Trace, "linear:"+restoreState)
	rt.emitPhaseTransition(ctx, state.IssueID, "build", "running", "Verifying CI", "ci-and-fix", "")
	return gate.Feedback, nil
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
			passed, summary, logs, err = observeCIOnce(ctx, rt, state, provider, state.Repo, state.HeadSHA)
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
		rt = rt.withProjectImage(state.effectiveRootfsImage())
		humanGuidance = ""
	}
	return false, lastSummary, lastLogs, nil
}

func emitCIWaitHeartbeat(ctx hatchet.DurableContext, rt devFlowRuntime, state *devFlowState) {
	if state == nil {
		return
	}
	ciPhase := "build"
	if strings.TrimSpace(state.ChangeID) == "" {
		ciPhase = "ci_and_merge"
	}
	rt.emitActionHeartbeat(ctx, state.IssueID, ciPhase, "Waiting on CI", trajectory.ActionKindCIWait, cockpit.HeartbeatThinking)
}

func waitForPendingCI(ctx hatchet.DurableContext, rt devFlowRuntime, state *devFlowState, provider forge.Provider, repo, sha string, status forge.CIStatus) (forge.CIStatus, error, error) {
	var statusErr error
	emittedWait := false
	for statusErr == nil && status.State == forge.CIStatePending {
		if !emittedWait {
			emitCIWaitHeartbeat(ctx, rt, state)
			emittedWait = true
		}
		evt, waitErr := waitForgeCIEvent(ctx, repo, sha)
		if waitErr != nil {
			return status, fmt.Errorf("wait for CI webhook on %s: %w", sha, waitErr), nil
		}
		status, statusErr = provider.GetCIStatus(ctx, repo, sha)
		if statusErr == nil && status.State == forge.CIStatePending && len(status.Jobs) == 0 && evt.State != "" {
			status.State = forge.CIState(evt.State)
			status.Summary = "reported via webhook: " + evt.State
		}
	}
	return status, nil, statusErr
}

func observeCIOnce(ctx hatchet.DurableContext, rt devFlowRuntime, state *devFlowState, provider forge.Provider, repo, sha string) (bool, string, string, error) {
	status, err := provider.GetCIStatus(ctx, repo, sha)
	if err == nil && status.State == forge.CIStatePending {
		var waitErr error
		status, waitErr, err = waitForPendingCI(ctx, rt, state, provider, repo, sha, status)
		if waitErr != nil {
			return false, "", "", waitErr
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
	headSHA := strings.TrimSpace(state.HeadSHA)
	if headSHA != "" && strings.TrimSpace(state.VerifiedLocalCISHA) == headSHA {
		ctx.Log(fmt.Sprintf("[ci-and-fix] skipping local verify_command (already passed on HEAD %s)", headSHA))
		return true, "local verification already passed on " + headSHA, "", nil
	}
	res, runErr := rt.sandbox.RunStep(ctx, "verify-ci", state.CICycles, microvm.Request{
		Command:    verifyCmd,
		ResumeFrom: state.codeWorkspaceID(),
		Image:      state.effectiveRootfsImage(),
	})
	if runErr == nil {
		if headSHA != "" {
			state.VerifiedLocalCISHA = headSHA
		}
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
		PromptName:   prompts.CIFixer,
		Prompt:       fixPrompt,
		ResumeFrom:   state.codeWorkspaceID(),
		RestoreState: restoreState,
	})
	if err != nil {
		return err
	}
	state.recordCodeWorkspaceResult(fixRes)

	pushCmd := buildPushCIFixCommand(state.Branch, state.IssueID, state.CICycles)
	pushRes, err := rt.sandbox.RunStep(ctx, "push-ci-fix", state.CICycles, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.codeWorkspaceID(),
		Image:       state.effectiveRootfsImage(),
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return fmt.Errorf("ci-and-fix: push fix cycle %d to %s: %w", state.CICycles, state.Branch, err)
	}
	state.recordCodeWorkspaceResult(pushRes)
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if files := parseChangedFiles(pushRes.Stdout); len(files) > 0 {
		state.LastChangedFiles = append(state.LastChangedFiles, files...)
	}
	if err := refreshProjectRootfsImage(ctx, rt, state); err != nil {
		return fmt.Errorf("ci-and-fix: %w", err)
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
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "pr-review"); err != nil || skipped {
		return state, err
	}
	if rt.forge == nil {
		return devFlowState{}, errors.New("pr-review: forge provider is not configured")
	}
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	in, err := rt.resolveDevFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("pr-review: %w", err)
	}
	state.ensureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("pr-review: %w", err)
	}

	provider, err := codeRT.forge(state.GitProvider, state.GitRemote)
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
		codeRT.recordHumanPRRevisions(ctx, state)
		codeRT.emitPhaseTransitionWithPR(ctx, state.IssueID, "final_pr", "done", "PR merged", "pr-review", "", state.PRNumber, state.PRURL)
		return state, nil
	}

	codeRT.emitPRGateWaiting(ctx, state.IssueID, "final_pr", "PR", "pr-review", state.PRNumber, state.PRURL)
	outState, err := observePRSurface(ctx, codeRT, in, provider, state, resolveBotUsername(in, state))
	if err == nil {
		codeRT.recordHumanPRRevisions(ctx, outState)
		codeRT.emitPhaseTransitionWithPR(ctx, outState.IssueID, "final_pr", "done", "PR merged", "pr-review", "", outState.PRNumber, outState.PRURL)
	}
	return outState, err
}

func prepareCodePRForReview(ctx hatchet.DurableContext, codeRT devFlowRuntime, provider forge.Provider, state *devFlowState) error {
	if reuseReadyCodePR(ctx, codeRT.sandbox, provider, state) {
		return nil
	}
	codeRT.emitPhaseTransition(ctx, state.IssueID, "final_pr", "running", "Preparing PR for review", "pr-review", "")

	if _, err := publishDemoToPR(ctx, codeRT, provider, state); err != nil {
		return fmt.Errorf("pr-review: %w", err)
	}
	pr, err := provider.MarkPRReady(ctx, state.Repo, state.PRNumber)
	if err != nil {
		return fmt.Errorf("pr-review: mark PR #%d ready: %w", state.PRNumber, err)
	}
	applyPRRefUpdates(state, pr)
	state.Trace = append(state.Trace, "pr:ready")

	reviewBody := fmt.Sprintf("PR #%d ready for review: %s", state.PRNumber, state.PRURL)
	if err := codeRT.moveLinear(ctx, state.IssueID, "PR Review", "Hatchery", reviewBody); err != nil {
		return fmt.Errorf("pr-review: move issue to PR Review: %w", err)
	}
	state.Trace = append(state.Trace, "linear:PR Review")
	return nil
}

func reuseReadyCodePR(ctx hatchet.Context, runner sandboxRunner, provider forge.Provider, state *devFlowState) bool {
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

func applyPRRefUpdates(state *devFlowState, pr forge.PullRequest) {
	if pr.HTMLURL != "" {
		state.PRURL = pr.HTMLURL
	}
	if pr.HeadSHA != "" {
		state.HeadSHA = pr.HeadSHA
	}
}

func observePRSurface(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	provider forge.Provider,
	state devFlowState,
	botUser string,
) (devFlowState, error) {
	rt = rt.withLinearFor(in.SkipLinear || state.SkipLinear)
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
			_ = rt.moveLinear(ctx, state.IssueID, "Canceled", "", "")
			return state, errors.New("dev-flow aborted: PR closed without merging")
		case prActionApproved:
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

func seedCodePRReplayCycles(activity forge.PRActivity, botUser string, seenReviews, seenComments map[int64]bool, state *devFlowState) {
	if handled := seedHandledFeedbackFromBotReplies(activity, botUser, seenReviews, seenComments); handled > state.PRFeedbackCycles {
		state.PRFeedbackCycles = handled
	}
}

func completeApprovedCodePR(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	provider forge.Provider,
	state *devFlowState,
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
		refreshMergedPRHeadSHA(ctx, provider, forge.PullRequest{}, state)
	} else {
		refreshMergedPRHeadSHA(ctx, provider, pr, state)
	}
	ctx.Log(fmt.Sprintf("[pr-review] %s; proceeding to archive-change", summary))
	return nil
}

func refreshMergedPRHeadSHA(ctx context.Context, provider forge.Provider, pr forge.PullRequest, state *devFlowState) {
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

func handleArchiveChange(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "archive-change"); err != nil || skipped {
		return state, err
	}
	if rt.sandbox == nil {
		return devFlowState{}, errors.New("archive-change: sandbox runner is not configured")
	}
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	in, err := rt.resolveDevFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("archive-change: %w", err)
	}
	state.ensureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	rt = rt.withLinearFor(state.SkipLinear).withProjectImage(state.effectiveRootfsImage())

	if err := rt.moveLinear(ctx, state.IssueID, "Concluding", "", ""); err != nil {
		return state, fmt.Errorf("archive-change: move issue to Concluding: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Concluding")

	checkoutRes, err := rt.sandbox.RunStep(ctx, "archive-checkout", 1, microvm.Request{
		Command:     buildArchiveCheckoutCommand(state.BaseBranch),
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.effectiveRootfsImage(),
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
		PromptName:   prompts.Archiver,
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
		Image:       state.effectiveRootfsImage(),
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("archive-change: push archived OpenSpec change to %s: %w", state.BaseBranch, err)
	}
	state.WorkspaceJobID = pushRes.ID
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if files := parseChangedFiles(pushRes.Stdout); len(files) > 0 {
		state.LastChangedFiles = append(state.LastChangedFiles, files...)
	}
	if archivedDir := parseArchivedDir(pushRes.Stdout); archivedDir != "" {
		state.ArchivedChangeDir = archivedDir
	}
	state.Trace = append(state.Trace, "openspec:archive")
	return state, nil
}

func handleConclude(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "conclude"); err != nil || skipped {
		return state, err
	}
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	state.SkipLinear = state.SkipLinear || raw.SkipLinear
	rt = rt.withLinearFor(state.SkipLinear)

	if !slices.Contains(state.Trace, "linear:Concluding") {
		if err := rt.moveLinear(ctx, state.IssueID, "Concluding", "", ""); err != nil {
			return state, fmt.Errorf("conclude: move issue to Concluding: %w", err)
		}
		state.Trace = append(state.Trace, "linear:Concluding")
	}

	if err := rt.deployToStagingIfEnabled(ctx, &state); err != nil {
		return state, err
	}

	state.CompoundLog = "Deferred to daily compound-flow"
	state.Report = formatDevFlowCompletionReport(state)
	state.FinalState = "Done"
	state.Trace = append(state.Trace, "conclude", "linear:Done")

	if err := rt.moveLinear(ctx, state.IssueID, "Done", "Hatchery Concluder", state.Report); err != nil {
		return state, fmt.Errorf("conclude: move issue to Done: %w", err)
	}
	if !state.SkipLinear {
		maybeTriggerEpicReconcileAfterDone(ctx, rt, state.IssueID, state.Repo, "conclude:"+state.IssueID)
	}
	rt.emitPhaseTransition(ctx, state.IssueID, "final_pr", "done", "Done", "conclude", "")
	return state, nil
}

func formatDevFlowCompletionReport(state devFlowState) string {
	baseBranch := strings.TrimSpace(state.BaseBranch)
	if baseBranch == "" {
		baseBranch = "main"
	}
	changeID := strings.TrimSpace(state.ChangeID)
	if changeID == "" && strings.TrimSpace(state.IssueID) != "" {
		changeID = openSpecChangeID(state.IssueID)
	}

	var b strings.Builder
	b.WriteString("## Completion Report\n\n")
	if title := strings.TrimSpace(state.Title); title != "" {
		fmt.Fprintf(&b, "- **Delivered:** `%s` — %s\n", state.IssueID, title)
	} else {
		fmt.Fprintf(&b, "- **Delivered:** `%s`\n", state.IssueID)
	}
	if sha := strings.TrimSpace(state.HeadSHA); sha != "" {
		fmt.Fprintf(&b, "- **Repository:** `%s` (`%s`, HEAD `%s`)\n", state.Repo, baseBranch, sha)
	} else {
		fmt.Fprintf(&b, "- **Repository:** `%s` (`%s`)\n", state.Repo, baseBranch)
	}

	writeCompletionPRLines(&b, state)

	if archivedDir := strings.TrimSpace(state.ArchivedChangeDir); archivedDir != "" {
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

func writeCompletionPRLines(b *strings.Builder, state devFlowState) {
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
