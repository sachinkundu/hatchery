package workflowrt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	"go.opentelemetry.io/otel/trace"

	"hatchery/internal/feedback"
	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/packs"
	"hatchery/internal/prompts"
)

const (
	DefaultDevFlowCycles         = 3
	DefaultPlanModel             = "gemini-4-carbon-high"
	DefaultPlanReviewModel       = "claude-opus-5-5-high"
	DefaultImplModel             = "gemini-4-neon-high"
	DefaultCodeReviewModel       = "claude-sonnet-5-5-high"
	DefaultDevFlowModel          = DefaultImplModel
	HumanEventKey                = "linear:human:response"
	DevFlowOpenWIPPRNode         = "open-wip-pr"
	MaxApprovedDesignBundleBytes = 16 << 20
	DefaultIOSPlanningImage      = "ios-planning.ext4"
	EpicReconcileWorkflowName    = "epic-reconcile"
	BugFlowRepoConcurrencyExpr   = "has(input.repo) && input.repo != '' ? input.repo : 'default-repo'"

	DemoModeFull     = "full"
	DemoModeNone     = "none"
	DemoModeSnapshot = "snapshot"
	DemoModeMotion   = "motion"

	// Out-of-repo persistent runtime scratch constants (re-exported from microvm).
	EnvScratchDir          = microvm.EnvScratchDir
	GuestScratchDir        = microvm.GuestScratchDir
	ScratchSubpathDemo     = microvm.ScratchSubpathDemo
	ScratchSubpathDesign   = microvm.ScratchSubpathDesign
	ScratchSubpathLinear   = microvm.ScratchSubpathLinear
	ScratchSubpathHooks    = microvm.ScratchSubpathHooks
	ScratchSubpathFeedback = microvm.ScratchSubpathFeedback
)

// ScratchShellPath returns a double-quoted POSIX shell expression rooted at
// $HATCHERY_SCRATCH_DIR (failing closed if unset).
func ScratchShellPath(elems ...string) string {
	return microvm.ScratchShellPath(elems...)
}

// NormalizeDemoMode canonicalizes a requested demo proof tier ("full", "none", "snapshot", "motion").
// Unknown or empty values return "".
func NormalizeDemoMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DemoModeFull:
		return DemoModeFull
	case DemoModeNone:
		return DemoModeNone
	case DemoModeSnapshot:
		return DemoModeSnapshot
	case DemoModeMotion:
		return DemoModeMotion
	default:
		return ""
	}
}

type LinearClient interface {
	GetIssue(ctx context.Context, idOrIdentifier string) (linear.Issue, error)
	MoveAndComment(ctx context.Context, issueIDOrIdentifier, stateName string, comment linear.CommentInput) error
	ListProjectIssues(ctx context.Context, filter linear.ListProjectIssuesFilter) ([]linear.Issue, error)
	ListIssueComments(ctx context.Context, issueIDOrIdentifier string) ([]linear.Comment, error)
	ResolveProjectTarget(ctx context.Context, projectName string) (linear.ProjectTarget, error)
	EnsureTeamWorkflowState(ctx context.Context, teamID, stateName, stateType string) (linear.WorkflowState, error)
	CreateIssue(ctx context.Context, in linear.CreateIssueInput) (linear.Issue, error)
}

type DevFlowTriggerFunc func(ctx context.Context, payload linear.TriggerPayload) (string, error)

type BugFlowTriggerFunc func(ctx context.Context, payload linear.TriggerPayload) (string, error)

type EpicReconcileTriggerFunc func(ctx context.Context, payload linear.EpicReconcilePayload) (string, error)

type ExploratoryFlowTriggerFunc func(ctx context.Context, payload ExploratoryFlowInput) (string, error)

type ForgeFactory func(gitProvider, gitRemote string) (forge.Provider, error)

type Runtime struct {
	Sandbox                SandboxRunner
	MacOSSandbox           SandboxRunner
	Linear                 LinearClient
	Forge                  ForgeFactory
	RepoFiles              RepoFileReaderFactory
	Prompts                prompts.Store
	Packs                  *packs.Loader
	Tracer                 trace.Tracer
	Cockpit                CockpitEventPublisher
	Langfuse               ScorePoster
	LangfuseMiner          LangfuseFrictionMiner
	EvalGate               HarborEvalGateRunner
	TrajectoryDir          string
	Projects               map[string]linear.ProjectConfig
	ModelsFile             string
	WorkerEnv              string
	TriggerDevFlow         DevFlowTriggerFunc
	TriggerBugFlow         BugFlowTriggerFunc
	TriggerEpicReconcile   EpicReconcileTriggerFunc
	TriggerExploratoryFlow ExploratoryFlowTriggerFunc
	StagingCD              StagingCDDeployer
	FeedbackSources        map[string]feedback.Source
	FeedbackHTTPClient     *http.Client
	NowFn                  func() time.Time
}

func (rt Runtime) EffectiveModelsFile() string {
	if p := strings.TrimSpace(rt.ModelsFile); p != "" {
		return p
	}
	return strings.TrimSpace(os.Getenv(models.EnvModelsFile))
}

func (rt Runtime) EffectiveWorkerEnv() string {
	if env := strings.ToLower(strings.TrimSpace(rt.WorkerEnv)); env != "" {
		return env
	}
	return models.EnvProd
}

func (rt Runtime) LoadModelsConfig() (models.Config, error) {
	cfg, _, err := models.Load(rt.EffectiveModelsFile())
	if err != nil {
		return models.Config{}, err
	}
	return cfg, nil
}

func (rt Runtime) LookupProjectForRepo(repo string) (string, linear.ProjectConfig, bool) {
	targetRepo := strings.Trim(strings.TrimSpace(repo), "/")
	if targetRepo == "" || len(rt.Projects) == 0 {
		return "", linear.ProjectConfig{}, false
	}
	sortedKeys := slices.Sorted(maps.Keys(rt.Projects))
	for _, key := range sortedKeys {
		cfg := rt.Projects[key]
		if strings.EqualFold(strings.Trim(strings.TrimSpace(cfg.Repo), "/"), targetRepo) {
			return key, cfg, true
		}
	}
	for _, key := range sortedKeys {
		if strings.EqualFold(strings.TrimSpace(key), targetRepo) {
			return key, rt.Projects[key], true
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

func SameCanonicalModel(a, b string) bool {
	_, _, ca := models.NormalizeModelID(a)
	_, _, cb := models.NormalizeModelID(b)
	return ca != "" && ca == cb
}

// FormatExecutionModel strips the default "ultra/" prefix for agy-backed models
// to preserve agy CLI and unit-test compatibility while keeping non-ultra
// providers qualified (e.g. "melious/glm-5.3") for dual-runner dispatch.
func FormatExecutionModel(rm models.ResolvedModel) string {
	if rm.Provider == models.ProviderUltra {
		return rm.Slug
	}
	return rm.ID
}

func (rt Runtime) ResolveSingleRoleModel(
	projectName string,
	projectModels map[string]string,
	role, payloadOverride string,
) (models.ResolvedModel, error) {
	cfg, err := rt.LoadModelsConfig()
	if err != nil {
		return models.ResolvedModel{}, fmt.Errorf("load models config: %w", err)
	}
	var payload map[string]string
	if trimmed := strings.TrimSpace(payloadOverride); trimmed != "" {
		payload = map[string]string{role: trimmed}
	}
	return models.ResolveRole(cfg, models.ResolveInput{
		Env:              rt.EffectiveWorkerEnv(),
		Project:          strings.TrimSpace(projectName),
		Role:             role,
		PayloadOverrides: payload,
		ProjectModels:    projectModels,
	})
}

// ResolveExecutionModel resolves a raw execution model string (unqualified Ultra slug
// or canonical "<provider>/<slug>") against the live models.json catalog and providers.
func (rt Runtime) ResolveExecutionModel(role, rawModel string) (models.ResolvedModel, error) {
	cfg, err := rt.LoadModelsConfig()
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
		Env:              rt.EffectiveWorkerEnv(),
		Role:             effectiveRole,
		PayloadOverrides: payload,
	})
}

func (rt Runtime) ResolveDevFlowModels(
	in DevFlowInput,
	repoOverride string,
) (DevFlowModels, map[string]models.ResolvedModel, error) {
	cfg, err := rt.LoadModelsConfig()
	if err != nil {
		return DevFlowModels{}, nil, fmt.Errorf("load models config: %w", err)
	}
	targetRepo := strings.TrimSpace(repoOverride)
	if targetRepo == "" {
		targetRepo = strings.TrimSpace(in.Repo)
	}
	projectName, projCfg, found := rt.LookupProjectForRepo(targetRepo)
	if !found {
		projectName = strings.Trim(targetRepo, "/")
	}

	env := rt.EffectiveWorkerEnv()
	payloadOverrides := in.Models.ToOverridesMap()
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
			return DevFlowModels{}, nil, resolveErr
		}
		resolved[role] = rm
	}

	enforceDistinctDemoModels(cfg, env, in.Models, resolved)
	return buildResolvedDevFlowModels(resolved, in.Models.Concluder), resolved, nil
}

func enforceDistinctDemoModels(
	cfg models.Config,
	workerEnv string,
	rawModels DevFlowModels,
	resolved map[string]models.ResolvedModel,
) {
	implID := resolved[models.RoleImplementer].ID
	candidates := []string{
		resolved[models.RolePlanReviewer].ID,
		resolved[models.RoleCodeReviewer].ID,
		resolved[models.RolePlanner].ID,
		models.ProviderUltra + "/" + DefaultPlanReviewModel,
		models.ProviderUltra + "/" + DefaultPlanModel,
	}
	if strings.TrimSpace(rawModels.DemoPlanner) == "" && SameCanonicalModel(resolved[models.RoleDemoPlanner].ID, implID) {
		if alt, ok := selectDistinctResolvedDemoModel(cfg, workerEnv, models.RoleDemoPlanner, implID, candidates); ok {
			resolved[models.RoleDemoPlanner] = alt
		}
	}
	if strings.TrimSpace(rawModels.DemoVerifier) == "" && SameCanonicalModel(resolved[models.RoleDemoVerifier].ID, implID) {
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
		if strings.TrimSpace(cand) == "" || SameCanonicalModel(cand, implementerID) {
			continue
		}
		rm, err := models.ResolveRole(cfg, models.ResolveInput{
			Env:              workerEnv,
			Role:             role,
			PayloadOverrides: map[string]string{role: cand},
		})
		if err == nil && !SameCanonicalModel(rm.ID, implementerID) {
			return rm, true
		}
	}
	return models.ResolvedModel{}, false
}

func buildResolvedDevFlowModels(resolved map[string]models.ResolvedModel, concluder string) DevFlowModels {
	return DevFlowModels{
		Planner:           FormatExecutionModel(resolved[models.RolePlanner]),
		PlanReviewer:      FormatExecutionModel(resolved[models.RolePlanReviewer]),
		Proposer:          FormatExecutionModel(resolved[models.RoleProposer]),
		ProposalReviewer:  FormatExecutionModel(resolved[models.RoleProposalReviewer]),
		Designer:          FormatExecutionModel(resolved[models.RoleDesigner]),
		DesignReviewer:    FormatExecutionModel(resolved[models.RoleDesignReviewer]),
		SpecTasks:         FormatExecutionModel(resolved[models.RoleSpecTasks]),
		SpecTasksReviewer: FormatExecutionModel(resolved[models.RoleSpecTasksReviewer]),
		DemoPlanner:       FormatExecutionModel(resolved[models.RoleDemoPlanner]),
		Implementer:       FormatExecutionModel(resolved[models.RoleImplementer]),
		CodeReviewer:      FormatExecutionModel(resolved[models.RoleCodeReviewer]),
		DemoVerifier:      FormatExecutionModel(resolved[models.RoleDemoVerifier]),
		Archiver:          FormatExecutionModel(resolved[models.RoleArchiver]),
		CIFixer:           FormatExecutionModel(resolved[models.RoleCIFixer]),
		BugReproducer:     FormatExecutionModel(resolved[models.RoleBugReproducer]),
		BugFixer:          FormatExecutionModel(resolved[models.RoleBugFixer]),
		BugReviewer:       FormatExecutionModel(resolved[models.RoleBugReviewer]),
		Concluder:         DefaultModel(concluder),
	}
}

func (rt Runtime) ResolveDevFlowInput(raw DevFlowInput, repoOverride string) (DevFlowInput, error) {
	in := raw.WithBaseDefaults()
	targetRepo := strings.TrimSpace(repoOverride)
	if targetRepo == "" {
		targetRepo = strings.TrimSpace(in.Repo)
	}
	if plat := rt.ResolveProjectPlatform(targetRepo, in.Platform); plat != "" {
		in.Platform = plat
	}
	if in.CodeGraphEnabled == nil && rt.ResolveProjectCodeGraphEnabled(targetRepo, nil) {
		enabled := true
		in.CodeGraphEnabled = &enabled
	}
	resolvedModels, _, err := rt.ResolveDevFlowModels(in, repoOverride)
	if err != nil {
		return DevFlowInput{}, err
	}
	in.Models = resolvedModels
	return in, nil
}

func (rt Runtime) ResolveBugFlowInput(raw DevFlowInput, repoOverride string) (DevFlowInput, error) {
	in, err := rt.ResolveDevFlowInput(raw, repoOverride)
	if err != nil {
		return DevFlowInput{}, err
	}
	return WithBugFlowBranchDefault(in), nil
}

func WithBugFlowBranchDefault(in DevFlowInput) DevFlowInput {
	if strings.TrimSpace(in.Branch) == "" {
		in.Branch = "hatchery/fix-" + OpenSpecChangeID(in.IssueID)
	} else {
		in.Branch = strings.TrimSpace(in.Branch)
	}
	return in
}

func (rt Runtime) ResolveDevFlowInputForState(raw DevFlowInput, state DevFlowState) (DevFlowInput, error) {
	if state.ResolvedModels != (DevFlowModels{}) {
		in := raw.WithBaseDefaults()
		in.Platform = rt.resolveStateInputPlatform(in.Platform, state.Platform, cmp.Or(strings.TrimSpace(state.Repo), strings.TrimSpace(in.Repo)))
		in.Models = state.ResolvedModels
		return in, nil
	}
	return rt.ResolveDevFlowInput(raw, state.Repo)
}

func (rt Runtime) ResolveBugFlowInputForState(raw DevFlowInput, state DevFlowState) (DevFlowInput, error) {
	if state.ResolvedModels != (DevFlowModels{}) {
		in := raw.WithBaseDefaults()
		in.Platform = rt.resolveStateInputPlatform(in.Platform, state.Platform, cmp.Or(strings.TrimSpace(state.Repo), strings.TrimSpace(in.Repo)))
		in.Models = state.ResolvedModels
		return WithBugFlowBranchDefault(in), nil
	}
	return rt.ResolveBugFlowInput(raw, state.Repo)
}

func (rt Runtime) resolveStateInputPlatform(inputPlatform, statePlatform, repo string) string {
	if plat := strings.ToLower(strings.TrimSpace(inputPlatform)); plat != "" {
		return plat
	}
	if plat := strings.ToLower(strings.TrimSpace(statePlatform)); plat != "" {
		return plat
	}
	return rt.ResolveProjectPlatform(repo, "")
}

// ResolveProjectCodeGraphEnabled returns whether CodeGraph indexing & MCP
// should be enabled for repo, honoring explicit per-run overrides (including
// explicit false for A/B baselines) before falling back to projects.json.
func (rt Runtime) ResolveProjectCodeGraphEnabled(repo string, explicit *bool) bool {
	if explicit != nil {
		return *explicit
	}
	if _, projCfg, ok := rt.LookupProjectForRepo(repo); ok {
		return projCfg.CodeGraphEnabled
	}
	return false
}

// ResolveProjectPlatform returns the normalized platform for repo, preferring explicit
// input over the project registry entry's EffectivePlatform().
func (rt Runtime) ResolveProjectPlatform(repo, explicit string) string {
	if plat := strings.ToLower(strings.TrimSpace(explicit)); plat != "" {
		return plat
	}
	if _, projCfg, ok := rt.LookupProjectForRepo(repo); ok {
		return projCfg.EffectivePlatform()
	}
	return ""
}

func (rt Runtime) Now() time.Time {
	if rt.NowFn != nil {
		return rt.NowFn()
	}
	return time.Now().UTC()
}

func (rt Runtime) WithProjectImage(image string) Runtime {
	if r, ok := rt.Sandbox.(HTTPSandboxRunner); ok {
		if strings.TrimSpace(r.TenantEnv) == "" && strings.TrimSpace(rt.WorkerEnv) != "" {
			r = r.withTenantEnv(rt.EffectiveWorkerEnv())
		}
		rt.Sandbox = r.withImage(image)
	}
	return rt
}

func (rt Runtime) EnsureProjectImage(ctx context.Context, workspaceJobID, repo, dockerfile string) (string, error) {
	ensurer, ok := rt.Sandbox.(SandboxImageEnsurer)
	if !ok {
		return "", nil
	}
	if strings.TrimSpace(workspaceJobID) == "" || strings.TrimSpace(repo) == "" {
		return "", nil
	}
	return ensurer.EnsureImage(ctx, workspaceJobID, repo, strings.TrimSpace(dockerfile))
}

func (rt Runtime) ResolveProjectDockerfile(repo, explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	targetRepo := strings.Trim(strings.TrimSpace(repo), "/")
	if targetRepo == "" || len(rt.Projects) == 0 {
		return ""
	}
	for _, key := range slices.Sorted(maps.Keys(rt.Projects)) {
		cfg := rt.Projects[key]
		if strings.EqualFold(strings.Trim(strings.TrimSpace(cfg.Repo), "/"), targetRepo) {
			if df := strings.TrimSpace(cfg.Dockerfile); df != "" {
				return df
			}
		}
	}
	return ""
}

func (rt Runtime) ResolveProjectStagingCD(repo string) bool {
	targetRepo := strings.Trim(strings.TrimSpace(repo), "/")
	if targetRepo == "" || len(rt.Projects) == 0 {
		return false
	}
	for _, key := range slices.Sorted(maps.Keys(rt.Projects)) {
		cfg := rt.Projects[key]
		if strings.EqualFold(strings.Trim(strings.TrimSpace(cfg.Repo), "/"), targetRepo) && cfg.StagingCD {
			return true
		}
	}
	return false
}

func HasExplicitUIDesign(ui linear.UIDesignConfig) bool {
	return ui.Enabled ||
		strings.TrimSpace(ui.Platform) != "" ||
		strings.TrimSpace(ui.Provider) != "" ||
		strings.TrimSpace(ui.DesignSystemPath) != "" ||
		strings.TrimSpace(ui.ScreensPath) != "" ||
		len(ui.MobbinCollections) > 0 ||
		strings.TrimSpace(ui.MockupViewport) != ""
}

func (rt Runtime) ResolveProjectUIDesign(repo string, explicit linear.UIDesignConfig) linear.UIDesignConfig {
	if HasExplicitUIDesign(explicit) {
		explicit.MobbinCollections = slices.Clone(explicit.MobbinCollections)
		return explicit
	}
	if _, projCfg, ok := rt.LookupProjectForRepo(repo); ok {
		ui := projCfg.UIDesign
		ui.MobbinCollections = slices.Clone(ui.MobbinCollections)
		return ui
	}
	return linear.UIDesignConfig{}
}

func (rt Runtime) DeployToStagingIfEnabled(ctx hatchet.Context, state *DevFlowState) error {
	if !state.StagingCD && !rt.ResolveProjectStagingCD(state.Repo) {
		return nil
	}
	if rt.StagingCD == nil {
		return errors.New("conclude: staging CD is enabled but staging CD deployer is not configured")
	}
	minSHA := strings.TrimSpace(state.HeadSHA)
	ctx.Log(fmt.Sprintf("[cd] deploying %s (min_sha=%s) to staging before completion", state.Repo, minSHA))
	version, err := rt.StagingCD.DeployStaging(ctx, minSHA)
	if err != nil {
		return fmt.Errorf("conclude: deploy to staging: %w", err)
	}
	version = strings.TrimSpace(version)
	state.StagingVersion = version
	state.Trace = append(state.Trace, "cd:staging:"+version)
	ctx.Log(fmt.Sprintf("[cd] staging deployment live: %s", version))
	return nil
}

func (rt Runtime) LinearFor(skip bool) LinearClient {
	if skip {
		return nil
	}
	return rt.Linear
}

func (rt Runtime) WithLinearFor(skip bool) Runtime {
	rt.Linear = rt.LinearFor(skip)
	return rt
}

func (rt Runtime) WithLinearForFlow(in DevFlowInput, state DevFlowState) Runtime {
	return rt.WithLinearFor(in.SkipLinear || state.SkipLinear)
}

func (rt Runtime) WithCodeRunner(state DevFlowState) (Runtime, error) {
	rt = rt.WithLinearFor(state.SkipLinear)
	if !state.UsesMacOSCodeRunner() {
		if rt.Sandbox == nil {
			return Runtime{}, errors.New("sandbox runner is not configured")
		}
		return rt.WithProjectImage(state.EffectiveRootfsImage()).WithSandboxStream(state.IssueID, state.Repo, ""), nil
	}
	if rt.MacOSSandbox == nil {
		return Runtime{}, errors.New("macos sandbox runner is not configured for code_runner=macos")
	}
	codeRT := rt
	if mac, ok := rt.MacOSSandbox.(HatchetMacSandboxRunner); ok {
		mac = mac.withProjectContext(state.Repo, state.DeveloperDir).
			withGitFallback(state.GitRemote, state.Branch, state.BaseBranch, state.GitCredential()).
			withDurableWorkspaceHints(state.CodeWorkspaceJobID, state.CodeWorkerID, state.MacStreamTransferSupported)
		mac.issueID = state.IssueID
		mac.repo = state.Repo
		codeRT.Sandbox = mac
	} else {
		codeRT.Sandbox = rt.MacOSSandbox
	}
	return codeRT, nil
}

type linearCommentCreator interface {
	CreateComment(ctx context.Context, input linear.CommentInput) (linear.Comment, error)
}

func (rt Runtime) MoveLinear(ctx hatchet.Context, issueID, stateName, persona, body string) error {
	if strings.TrimSpace(body) != "" {
		ctx.Log(fmt.Sprintf("[linear] %s -> %s (%s)", issueID, stateName, TruncateText(strings.ReplaceAll(body, "\n", " "), 160)))
	} else {
		ctx.Log(fmt.Sprintf("[linear] %s -> %s", issueID, stateName))
	}
	if rt.Linear == nil {
		return nil
	}
	return rt.Linear.MoveAndComment(ctx, issueID, stateName, linear.CommentInput{
		IssueID:      issueID,
		Body:         body,
		CreateAsUser: persona,
	})
}

func (rt Runtime) CommentLinear(ctx hatchet.Context, issueID, persona, body string) error {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	ctx.Log(fmt.Sprintf("[linear] comment on %s (%s)", issueID, TruncateText(strings.ReplaceAll(body, "\n", " "), 160)))
	if rt.Linear == nil {
		return nil
	}
	creator, ok := rt.Linear.(linearCommentCreator)
	if !ok {
		return nil
	}
	_, err := creator.CreateComment(ctx, linear.CommentInput{
		IssueID:      issueID,
		Body:         body,
		CreateAsUser: persona,
	})
	return err
}

type DevFlowModels struct {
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

type DevFlowInput struct {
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
	Models                  DevFlowModels         `json:"models,omitzero"`
	Platform                string                `json:"platform,omitempty"`
	CodeRunner              string                `json:"code_runner,omitempty"`
	CIMode                  string                `json:"ci_mode,omitempty"`
	SetupCommand            string                `json:"setup_command,omitempty"`
	VerifyCommand           string                `json:"verify_command,omitempty"`
	FastVerifyCommand       string                `json:"fast_verify_command,omitempty"`
	DeveloperDir            string                `json:"developer_dir,omitempty"`
	Dockerfile              string                `json:"dockerfile,omitempty"`
	StagingCD               bool                  `json:"staging_cd,omitempty"`
	CodeGraphEnabled        *bool                 `json:"codegraph_enabled,omitempty"`
	UIDesign                linear.UIDesignConfig `json:"ui_design,omitzero"`
	FastTrack               bool                  `json:"fast_track,omitempty"`
	FastTrackReason         string                `json:"fast_track_reason,omitempty"`
	DemoMode                string                `json:"demo_mode,omitempty"`
}

type DevFlowState struct {
	IssueID                    string                `json:"issue_id"`
	IssueDescription           string                `json:"issue_description,omitempty"`
	IssueComments              string                `json:"issue_comments,omitempty"`
	IssueLinks                 string                `json:"issue_links,omitempty"`
	IssueURL                   string                `json:"issue_url,omitempty"`
	IncludedIssueIDs           []string              `json:"included_issue_ids,omitempty"`
	IncludedIssuesStarted      []string              `json:"included_issues_started,omitempty"`
	IncludedIssuesSummary      string                `json:"included_issues_summary,omitempty"`
	IncludedIssueProject       string                `json:"included_issue_project,omitempty"`
	IncludedIssueTeam          string                `json:"included_issue_team,omitempty"`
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
	Platform                   string                `json:"platform,omitempty"`
	ProjectDelta               packs.ProjectDelta    `json:"project_delta,omitzero"`
	CodeRunner                 string                `json:"code_runner,omitempty"`
	CIMode                     string                `json:"ci_mode,omitempty"`
	SetupCommand               string                `json:"setup_command,omitempty"`
	VerifyCommand              string                `json:"verify_command,omitempty"`
	FastVerifyCommand          string                `json:"fast_verify_command,omitempty"`
	DeveloperDir               string                `json:"developer_dir,omitempty"`
	Dockerfile                 string                `json:"dockerfile,omitempty"`
	StagingCD                  bool                  `json:"staging_cd,omitempty"`
	CodeGraphEnabled           bool                  `json:"codegraph_enabled,omitempty"`
	UIDesign                   linear.UIDesignConfig `json:"ui_design,omitzero"`
	FastTrack                  bool                  `json:"fast_track,omitempty"`
	FastTrackReason            string                `json:"fast_track_reason,omitempty"`
	DemoMode                   string                `json:"demo_mode,omitempty"`
	DemoModeReason             string                `json:"demo_mode_reason,omitempty"`
	FastTrackDemoPlan          string                `json:"fast_track_demo_plan,omitempty"`
	SkipLinear                 bool                  `json:"skip_linear,omitempty"`
	StagingVersion             string                `json:"staging_version,omitempty"`
	RootfsImage                string                `json:"rootfs_image,omitempty"`
	WorkspaceJobID             string                `json:"workspace_job_id,omitempty"`
	CodeWorkspaceJobID         string                `json:"code_workspace_job_id,omitempty"`
	CodeWorkerID               string                `json:"code_worker_id,omitempty"`
	MacStreamTransferSupported bool                  `json:"mac_stream_transfer_supported,omitempty"`
	ResolvedModels             DevFlowModels         `json:"resolved_models,omitzero"`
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
	DesignHumanNotes           string                `json:"design_human_notes,omitempty"`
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
	DemoSalvageUsed            bool                  `json:"demo_salvage_used,omitempty"`
	MaxImplCyclesReached       bool                  `json:"max_impl_cycles_reached,omitempty"`
	DemoFailureReason          string                `json:"demo_failure_reason,omitempty"`
	CIPassed                   bool                  `json:"ci_passed,omitempty"`
	CICycles                   int                   `json:"ci_cycles,omitempty"`
	VerifiedLocalCISHA         string                `json:"verified_local_ci_sha,omitempty"`
	PRApproved                 bool                  `json:"pr_approved,omitempty"`
	PRFeedbackCycles           int                   `json:"pr_feedback_cycles,omitempty"`
	PRHumanNotes               string                `json:"pr_human_notes,omitempty"`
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

func (s *DevFlowState) EnsureOpenSpecDefaults() {
	if strings.TrimSpace(s.BaseBranch) == "" {
		s.BaseBranch = "main"
	}
	if strings.TrimSpace(s.Branch) == "" && strings.TrimSpace(s.IssueID) != "" {
		s.Branch = "hatchery/" + OpenSpecChangeID(s.IssueID)
	}
	if strings.TrimSpace(s.ChangeID) == "" && strings.TrimSpace(s.IssueID) != "" {
		s.ChangeID = OpenSpecChangeID(s.IssueID)
	}
	if strings.TrimSpace(s.ChangeDir) == "" && strings.TrimSpace(s.ChangeID) != "" {
		s.ChangeDir = OpenSpecChangeDir(s.ChangeID)
	}
	if strings.TrimSpace(s.ProposalBranch) == "" && strings.TrimSpace(s.IssueID) != "" {
		s.ProposalBranch = ProposalBranchName(s.IssueID)
	}
	if strings.TrimSpace(s.DesignBranch) == "" && strings.TrimSpace(s.IssueID) != "" {
		s.DesignBranch = DesignBranchName(s.IssueID)
	}
}

func (s DevFlowState) GitCredential() string {
	if strings.EqualFold(strings.TrimSpace(s.GitProvider), "github") {
		return microvm.CredentialGitHub
	}
	return microvm.CredentialForgejo
}

func (s DevFlowState) UsesMacOSCodeRunner() bool {
	return strings.EqualFold(strings.TrimSpace(s.CodeRunner), "macos")
}

// EffectivePlatform returns the normalized platform identifier for s.
// Explicit Platform takes precedence; otherwise "ios" is inferred when CodeRunner
// is "macos" or UIDesign.Platform is "ios", falling back to "default".
func (s DevFlowState) EffectivePlatform() string {
	if plat := strings.ToLower(strings.TrimSpace(s.Platform)); plat != "" {
		return plat
	}
	if s.UsesMacOSCodeRunner() || strings.EqualFold(strings.TrimSpace(s.UIDesign.Platform), linear.UIPlatformIOS) {
		return linear.PlatformIOS
	}
	return linear.PlatformDefault
}

// HasProjectDelta reports whether s carries any target-repo .hatchery/ config or agent deltas.
func (s DevFlowState) HasProjectDelta() bool {
	return s.ProjectDelta.HasConfig || len(s.ProjectDelta.Agents) > 0
}

// HasUIDesign reports whether UI design is enabled on this state.
func (s DevFlowState) HasUIDesign() bool {
	return s.UIDesign.IsEnabled()
}

// HasMobbinUIDesign reports whether UI design is enabled with the Mobbin provider
// when resolved against this state's effective platform.
func (s DevFlowState) HasMobbinUIDesign() bool {
	return s.UIDesign.HasMobbinUIDesignForPlatform(s.EffectivePlatform())
}

// EffectiveDemoMode returns the active proof tier for this run.
// Regular dev-flow runs default to "full"; fast-track runs default to "none" if unset.
func (s DevFlowState) EffectiveDemoMode() string {
	if mode := NormalizeDemoMode(s.DemoMode); mode != "" {
		return mode
	}
	if s.FastTrack {
		return DemoModeNone
	}
	return DemoModeFull
}

// SkipsDemo reports whether visual demo planning, execution, and verification are bypassed.
func (s DevFlowState) SkipsDemo() bool {
	return s.EffectiveDemoMode() == DemoModeNone
}

func (s DevFlowState) EffectiveRootfsImage() string {
	if s.UsesMacOSCodeRunner() {
		return ""
	}
	return strings.TrimSpace(s.RootfsImage)
}

func (s DevFlowState) PlanningRootfsImage() string {
	if img := s.EffectiveRootfsImage(); img != "" {
		return img
	}
	if s.HasMobbinUIDesign() {
		return cmp.Or(strings.TrimSpace(os.Getenv("HATCHERY_IOS_PLANNING_IMAGE")), DefaultIOSPlanningImage)
	}
	return ""
}

func EnsureIntakeRootfsImage(ctx hatchet.Context, rt Runtime, state *DevFlowState) error {
	if state.UsesMacOSCodeRunner() {
		return nil
	}
	image, err := rt.EnsureProjectImage(ctx, state.CodeWorkspaceID(), state.Repo, state.Dockerfile)
	if err != nil {
		return fmt.Errorf("intake: ensure rootfs image for %s: %w", state.Repo, err)
	}
	state.RootfsImage = image
	if image != "" {
		ctx.Log(fmt.Sprintf("[rootfs] using project image %s", image))
	}
	return nil
}

// RefreshProjectRootfsImage re-evaluates the project rootfs image after agent code
// changes when a project explicitly configures a Dockerfile or already booted from a
// convention .hatchery/Dockerfile. It intentionally skips repositories with neither to
// avoid unpacking workspaces on every push, and fails fast if a Dockerfile edit breaks
// the image build so downstream checks never run against a stale environment.
func RefreshProjectRootfsImage(ctx hatchet.Context, rt Runtime, state *DevFlowState) error {
	if state.UsesMacOSCodeRunner() {
		return nil
	}
	if strings.TrimSpace(state.Dockerfile) == "" && strings.TrimSpace(state.RootfsImage) == "" {
		return nil
	}
	image, err := rt.EnsureProjectImage(ctx, state.CodeWorkspaceID(), state.Repo, state.Dockerfile)
	if err != nil {
		return fmt.Errorf("refresh rootfs image for %s: %w", state.Repo, err)
	}
	if image != state.RootfsImage {
		ctx.Log(fmt.Sprintf("[rootfs] updated project image %q -> %q", state.RootfsImage, image))
		state.RootfsImage = image
	}
	return nil
}

// ResolveCloneSetupCommand determines whether setup_command runs inline during the
// initial clone step. For Firecracker projects with an explicit dockerfile, setup_command
// is deferred until after EnsureImage builds the project rootfs; when no explicit
// dockerfile is set, it is guarded on the absence of .hatchery/Dockerfile so convention
// Dockerfiles also defer setup_command into the project rootfs.
func ResolveCloneSetupCommand(setupCmd, dockerfile string, isMacOS bool) string {
	trimmed := strings.TrimSpace(setupCmd)
	if trimmed == "" || isMacOS {
		return trimmed
	}
	if strings.TrimSpace(dockerfile) != "" {
		return ""
	}
	return "if [ ! -f .hatchery/Dockerfile ]; then\n" + trimmed + "\nfi"
}

func BuildProjectSetupCommand(setupCmd string) string {
	return strings.Join([]string{
		"set -eu",
		strings.TrimSpace(setupCmd),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}, "\n")
}

func (s DevFlowState) UsesLocalCI() bool {
	return strings.EqualFold(strings.TrimSpace(s.CIMode), "local")
}

func (s DevFlowState) EffectiveCIMode() string {
	if s.UsesLocalCI() {
		return "local"
	}
	return "forge"
}

func (s DevFlowState) CodeWorkspaceID() string {
	if s.UsesMacOSCodeRunner() {
		return s.CodeWorkspaceJobID
	}
	return s.WorkspaceJobID
}

func (s *DevFlowState) SetCodeWorkspaceID(id string) {
	if s.UsesMacOSCodeRunner() {
		s.CodeWorkspaceJobID = id
		return
	}
	s.WorkspaceJobID = id
}

func (s *DevFlowState) RecordCodeWorkspaceResult(res microvm.Result) {
	if res.ID != "" {
		s.SetCodeWorkspaceID(res.ID)
	}
	if !s.UsesMacOSCodeRunner() {
		return
	}
	if w := strings.TrimSpace(res.WorkerID); w != "" {
		s.CodeWorkerID = w
	}
	if res.StreamTransferSupported {
		s.MacStreamTransferSupported = true
	}
}

type HumanGateResponse struct {
	IssueID  string `json:"issue_id"`
	Gate     string `json:"gate"`
	Action   string `json:"action"`
	Feedback string `json:"feedback,omitempty"`
}

func (in DevFlowInput) WithBaseDefaults() DevFlowInput {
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
		in.MaxPlanCycles = DefaultDevFlowCycles
	}
	if in.MaxImplCycles <= 0 {
		in.MaxImplCycles = DefaultDevFlowCycles
	}
	if in.MaxCICycles <= 0 {
		in.MaxCICycles = DefaultDevFlowCycles
	}
	return in
}

func (in DevFlowInput) WithDefaults() DevFlowInput {
	in = in.WithBaseDefaults()
	in.Models = in.Models.WithDefaults()
	return in
}

func (in DevFlowInput) BugAutoMergeEnabled() bool {
	if in.AutoMerge == nil {
		return true
	}
	return *in.AutoMerge
}

func (in DevFlowInput) WithBugDefaults() DevFlowInput {
	in = in.WithDefaults()
	if strings.TrimSpace(in.Branch) == "" {
		in.Branch = "hatchery/fix-" + OpenSpecChangeID(in.IssueID)
	} else {
		in.Branch = strings.TrimSpace(in.Branch)
	}
	return in
}

func (in DevFlowInput) CloneURL() string {
	if strings.TrimSpace(in.VMGitRemote) != "" {
		return strings.TrimSpace(in.VMGitRemote)
	}
	return strings.TrimSpace(in.GitRemote)
}

func (m DevFlowModels) ToOverridesMap() map[string]string {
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

func (m DevFlowModels) WithDefaults() DevFlowModels {
	m.Planner = DefaultModelFallback(m.Planner, DefaultPlanModel)
	m.PlanReviewer = DefaultModelFallback(m.PlanReviewer, DefaultPlanReviewModel)
	m.Proposer = DefaultModelFallback(m.Proposer, m.Planner)
	m.ProposalReviewer = DefaultModelFallback(m.ProposalReviewer, m.PlanReviewer)
	m.Designer = DefaultModelFallback(m.Designer, m.Planner)
	m.DesignReviewer = DefaultModelFallback(m.DesignReviewer, m.PlanReviewer)
	m.SpecTasks = DefaultModelFallback(m.SpecTasks, m.Planner)
	m.SpecTasksReviewer = DefaultModelFallback(m.SpecTasksReviewer, m.PlanReviewer)
	m.Implementer = DefaultModelFallback(m.Implementer, DefaultImplModel)
	m.CodeReviewer = DefaultModelFallback(m.CodeReviewer, DefaultCodeReviewModel)
	m.DemoPlanner = DistinctDemoModel(m.DemoPlanner, m.PlanReviewer, m.CodeReviewer, DefaultPlanModel, m.Implementer)
	m.DemoVerifier = DistinctDemoModel(m.DemoVerifier, m.PlanReviewer, m.CodeReviewer, DefaultPlanModel, m.Implementer)
	m.Archiver = DefaultModelFallback(m.Archiver, m.Implementer)
	m.CIFixer = DefaultModelFallback(m.CIFixer, m.Implementer)
	m.BugReproducer = DefaultModelFallback(m.BugReproducer, m.Implementer)
	m.BugFixer = DefaultModelFallback(m.BugFixer, m.Implementer)
	m.BugReviewer = DefaultModelFallback(m.BugReviewer, m.CodeReviewer)
	m.Concluder = DefaultModel(m.Concluder)
	return m
}

func DefaultModelFallback(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return DefaultModel(fallback)
}

func DistinctDemoModel(explicit, preferredFallback, alt1, alt2, implementer string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	for _, candidate := range []string{preferredFallback, alt1, alt2} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" && !SameCanonicalModel(trimmed, implementer) {
			return trimmed
		}
	}
	return DefaultModel(preferredFallback)
}

func DefaultModel(value string) string {
	if strings.TrimSpace(value) == "" {
		return DefaultDevFlowModel
	}
	return value
}

func SandboxTaskOpts(parents ...*hatchet.Task) []hatchet.TaskOption {
	opts := []hatchet.TaskOption{
		hatchet.WithExecutionTimeout(SandboxTaskLimit),
		hatchet.WithScheduleTimeout(SandboxScheduleLimit),
	}
	if len(parents) > 0 {
		opts = append(opts, hatchet.WithParents(parents...))
	}
	return opts
}

type GateWaiter interface {
	WaitForGate(eventKey, expr string, out any) error
}

func WaitHumanGate(ctx hatchet.DurableContext, in DevFlowInput, issueID, gate string, trace *[]string) (HumanGateResponse, error) {
	if !in.WaitForHuman {
		ctx.Log(fmt.Sprintf("[gate:%s] wait_for_human=false; auto-approving", gate))
		*trace = append(*trace, fmt.Sprintf("gate:%s:auto-approve", gate))
		return HumanGateResponse{IssueID: issueID, Gate: gate, Action: "approve"}, nil
	}
	expr := fmt.Sprintf("input.issue_id == '%s' && input.gate == '%s'", issueID, gate)
	ctx.Log(fmt.Sprintf("[gate:%s] waiting for Hatchet event %s (%s)", gate, HumanEventKey, expr))
	var resp HumanGateResponse
	if waiter, ok := ctx.(GateWaiter); ok {
		if err := waiter.WaitForGate(HumanEventKey, expr, &resp); err != nil {
			return HumanGateResponse{}, fmt.Errorf("wait for %s gate: %w", gate, err)
		}
	} else {
		waitRes, err := ctx.WaitForEvent(HumanEventKey, expr)
		if err != nil {
			return HumanGateResponse{}, fmt.Errorf("wait for %s gate: %w", gate, err)
		}
		if err := waitRes.Unmarshal(&resp); err != nil {
			return HumanGateResponse{}, fmt.Errorf("decode %s gate response: %w", gate, err)
		}
	}
	if resp.Action == "" {
		resp.Action = "approve"
	}
	*trace = append(*trace, fmt.Sprintf("gate:%s:%s", gate, resp.Action))
	return resp, nil
}

func LoadOptionalSecret(envKey, credName string) string {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v
	}
	credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY"))
	if credDir == "" || credName == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(credDir, credName)) //nolint:gosec // fixed systemd credential name under CREDENTIALS_DIRECTORY
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func LookupExploratoryProject(
	registry map[string]linear.ProjectConfig,
	sortedKeys []string,
	name string,
) (string, linear.ProjectConfig, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(registry) == 0 {
		return "", linear.ProjectConfig{}, false
	}
	if cfg, exact := registry[trimmed]; exact {
		return trimmed, cfg, true
	}
	for _, key := range sortedKeys {
		if strings.EqualFold(strings.TrimSpace(key), trimmed) {
			return key, registry[key], true
		}
	}
	return "", linear.ProjectConfig{}, false
}

func ProjectDevFlowState(cfg linear.ProjectConfig) DevFlowState {
	return DevFlowState{
		GitProvider:       cfg.GitProvider,
		GitRemote:         cfg.GitRemote,
		VMGitRemote:       cfg.VMGitRemote,
		Repo:              cfg.Repo,
		BaseBranch:        cmp.Or(strings.TrimSpace(cfg.BaseBranch), "main"),
		BotUsername:       cfg.BotUsername,
		Platform:          cfg.EffectivePlatform(),
		CodeRunner:        strings.ToLower(strings.TrimSpace(cfg.CodeRunner)),
		CIMode:            strings.ToLower(strings.TrimSpace(cfg.CIMode)),
		SetupCommand:      strings.TrimSpace(cfg.SetupCommand),
		VerifyCommand:     strings.TrimSpace(cfg.VerifyCommand),
		FastVerifyCommand: strings.TrimSpace(cfg.FastVerifyCommand),
		DeveloperDir:      strings.TrimSpace(cfg.DeveloperDir),
		Dockerfile:        strings.TrimSpace(cfg.Dockerfile),
	}
}

func ReadParentState(ctx hatchet.Context, parent *hatchet.Task) (DevFlowState, error) {
	var state DevFlowState
	if err := ctx.ParentOutput(parent, &state); err != nil {
		name := "parent"
		if parent != nil && parent.GetName() != "" {
			name = parent.GetName()
		}
		return DevFlowState{}, fmt.Errorf("read %s output: %w", name, err)
	}
	return state, nil
}
