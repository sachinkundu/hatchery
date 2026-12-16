package linear

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"hatchery/internal/rootfs"
)

// Project target environments used to isolate staging and production Hatchet tenants.
const (
	EnvProd    = "prod"
	EnvStaging = "staging"
)

// Project platform pack identifiers used for platform-aware prompt, runner, and capability routing.
const (
	PlatformDefault = "default"
	PlatformIOS     = "ios"
)

// ValidPlatforms returns the supported project platform identifiers in canonical order.
func ValidPlatforms() []string {
	return []string{PlatformDefault, PlatformIOS}
}

// UI/UX design configuration constants for platform/provider routing and mockup rendering.
const (
	UIPlatformIOS         = "ios"
	UIProviderMobbin      = "mobbin"
	UIProviderNone        = "none"
	DefaultMockupViewport = "393x852"
)

// User feedback intake defaults and source configuration constants.
const (
	DefaultFeedbackIntakeState = "Backlog"
	DefaultFeedbackIntakeLabel = "User Feedback"

	defaultASCIssuerIDCredential   = "asc-issuer-id"      //nolint:gosec // systemd LoadCredential filename, not a secret
	defaultASCKeyIDCredential      = "asc-key-id"         //nolint:gosec // systemd LoadCredential filename, not a secret
	defaultASCPrivateKeyCredential = "asc-private-key-p8" //nolint:gosec // systemd LoadCredential filename, not a secret

	feedbackSourceTestFlight = "testflight"
	feedbackSourceWebhook    = "webhook"
)

var (
	mockupViewportRe     = regexp.MustCompile(`^(\d{3,4})x(\d{3,4})$`)
	feedbackCredentialRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	feedbackAppIDRe      = regexp.MustCompile(`^[0-9]{4,32}$`)
)

// FeedbackSourceConfig configures an external user feedback channel (e.g. "testflight" or "webhook").
type FeedbackSourceConfig struct {
	Enabled                 bool   `json:"enabled,omitempty"`
	AppID                   string `json:"app_id,omitempty"`
	BundleID                string `json:"bundle_id,omitempty"`
	WebhookSecretCredential string `json:"webhook_secret_credential,omitempty"`
	IssuerIDCredential      string `json:"issuer_id_credential,omitempty"`
	KeyIDCredential         string `json:"key_id_credential,omitempty"`
	PrivateKeyCredential    string `json:"private_key_credential,omitempty"`
	PollFallback            bool   `json:"poll_fallback,omitempty"`
}

// EffectiveIssuerIDCredential returns the configured App Store Connect Issuer ID credential filename
// or the default "asc-issuer-id".
func (s FeedbackSourceConfig) EffectiveIssuerIDCredential() string {
	if cred := strings.TrimSpace(s.IssuerIDCredential); cred != "" {
		return cred
	}
	return defaultASCIssuerIDCredential
}

// EffectiveKeyIDCredential returns the configured App Store Connect Key ID credential filename
// or the default "asc-key-id".
func (s FeedbackSourceConfig) EffectiveKeyIDCredential() string {
	if cred := strings.TrimSpace(s.KeyIDCredential); cred != "" {
		return cred
	}
	return defaultASCKeyIDCredential
}

// EffectivePrivateKeyCredential returns the configured App Store Connect .p8 private key credential filename
// or the default "asc-private-key-p8".
func (s FeedbackSourceConfig) EffectivePrivateKeyCredential() string {
	if cred := strings.TrimSpace(s.PrivateKeyCredential); cred != "" {
		return cred
	}
	return defaultASCPrivateKeyCredential
}

// FeedbackConfig configures project-agnostic external user feedback capture and triage.
type FeedbackConfig struct {
	Enabled          bool                            `json:"enabled,omitempty"`
	IntakeState      string                          `json:"intake_state,omitempty"`
	IntakeLabels     []string                        `json:"intake_labels,omitempty"`
	Assignee         string                          `json:"assignee,omitempty"`
	NotifyWebhookURL string                          `json:"notify_webhook_url,omitempty"`
	Sources          map[string]FeedbackSourceConfig `json:"sources,omitempty"`
}

// EffectiveIntakeState returns the configured Linear intake state or DefaultFeedbackIntakeState ("Backlog").
func (f FeedbackConfig) EffectiveIntakeState() string {
	if st := strings.TrimSpace(f.IntakeState); st != "" {
		return st
	}
	return DefaultFeedbackIntakeState
}

// EffectiveIntakeLabels returns the configured Linear intake labels or []string{"User Feedback"}.
func (f FeedbackConfig) EffectiveIntakeLabels() []string {
	if labels := normalizeStringSlice(f.IntakeLabels); len(labels) > 0 {
		return labels
	}
	return []string{DefaultFeedbackIntakeLabel}
}

// SourceConfig looks up a feedback source case-insensitively and returns (cfg, true)
// only when both FeedbackConfig.Enabled and the matching source's Enabled flag are true.
func (f FeedbackConfig) SourceConfig(source string) (FeedbackSourceConfig, bool) {
	if !f.Enabled || len(f.Sources) == 0 {
		return FeedbackSourceConfig{}, false
	}
	key := strings.ToLower(strings.TrimSpace(source))
	if key == "" {
		return FeedbackSourceConfig{}, false
	}
	if srcCfg, ok := f.Sources[key]; ok {
		if !srcCfg.Enabled {
			return FeedbackSourceConfig{}, false
		}
		return srcCfg, true
	}
	for k, srcCfg := range f.Sources {
		if strings.EqualFold(strings.TrimSpace(k), key) {
			if !srcCfg.Enabled {
				return FeedbackSourceConfig{}, false
			}
			return srcCfg, true
		}
	}
	return FeedbackSourceConfig{}, false
}

// UIDesignConfig configures per-project UI/UX design mockup generation and reference grounding.
type UIDesignConfig struct {
	Enabled           bool     `json:"enabled,omitempty"`
	Platform          string   `json:"platform,omitempty"`
	Provider          string   `json:"provider,omitempty"`
	DesignSystemPath  string   `json:"design_system_path,omitempty"`
	ScreensPath       string   `json:"screens_path,omitempty"`
	MobbinCollections []string `json:"mobbin_collections,omitempty"`
	MockupViewport    string   `json:"mockup_viewport,omitempty"`
}

// IsEnabled reports whether UI design is enabled and not explicitly disabled via provider "none".
func (u UIDesignConfig) IsEnabled() bool {
	return u.Enabled && strings.ToLower(strings.TrimSpace(u.Provider)) != UIProviderNone
}

// EffectiveProvider returns the normalized UI design provider, defaulting to "mobbin"
// when enabled for iOS or "none" otherwise.
func (u UIDesignConfig) EffectiveProvider() string {
	return u.EffectiveProviderForPlatform(u.Platform)
}

// EffectiveProviderForPlatform returns the normalized UI design provider for the given
// project platform, defaulting to "mobbin" when enabled on iOS or "none" otherwise.
// When u.Platform is set, it takes precedence over projectPlatform.
func (u UIDesignConfig) EffectiveProviderForPlatform(projectPlatform string) string {
	if provider := strings.ToLower(strings.TrimSpace(u.Provider)); provider != "" {
		return provider
	}
	platform := strings.ToLower(strings.TrimSpace(u.Platform))
	if platform == "" {
		platform = strings.ToLower(strings.TrimSpace(projectPlatform))
	}
	if u.Enabled && platform == UIPlatformIOS {
		return UIProviderMobbin
	}
	return UIProviderNone
}

// HasMobbinUIDesign reports whether UI design is enabled with the Mobbin provider.
func (u UIDesignConfig) HasMobbinUIDesign() bool {
	return u.Enabled && u.EffectiveProvider() == UIProviderMobbin
}

// HasMobbinUIDesignForPlatform reports whether UI design is enabled with the Mobbin
// provider when resolved against projectPlatform.
func (u UIDesignConfig) HasMobbinUIDesignForPlatform(projectPlatform string) bool {
	return u.Enabled && u.EffectiveProviderForPlatform(projectPlatform) == UIProviderMobbin
}

// HasIOSMobbinUIDesign reports whether the iOS Mobbin UI/UX designer flow is enabled.
func (u UIDesignConfig) HasIOSMobbinUIDesign() bool {
	return u.Enabled &&
		strings.EqualFold(strings.TrimSpace(u.Platform), UIPlatformIOS) &&
		u.EffectiveProvider() == UIProviderMobbin
}

// EffectiveViewport returns the configured mockup viewport or DefaultMockupViewport ("393x852").
func (u UIDesignConfig) EffectiveViewport() string {
	if viewport := strings.TrimSpace(u.MockupViewport); viewport != "" {
		return viewport
	}
	return DefaultMockupViewport
}

// GitAuthConfig describes how Hatchery authenticates as a native bot on a Git host.
type GitAuthConfig struct {
	Type           string `json:"type"`                      // e.g. "bot_token", "github_app", "project_token"
	Credential     string `json:"credential,omitempty"`      // systemd credential filename
	BotUsername    string `json:"bot_username,omitempty"`    // e.g. "hatchery-bot" or "hatchery[bot]"
	AppID          string `json:"app_id,omitempty"`          // GitHub App ID
	InstallationID string `json:"installation_id,omitempty"` // GitHub App Installation ID
}

// GitAuthorConfig defines the Git commit author/committer identity injected into sandboxes.
type GitAuthorConfig struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// GitHostConfig configures a reusable Git host connection and its native bot identity.
type GitHostConfig struct {
	Provider  string          `json:"provider"`         // e.g. "forgejo", "github", "gitlab"
	URL       string          `json:"url"`              // Operator/API base URL
	VMURL     string          `json:"vm_url,omitempty"` // Optional scoped URL reachable from Firecracker VMs
	Auth      GitAuthConfig   `json:"auth,omitzero"`
	GitAuthor GitAuthorConfig `json:"git_author,omitzero"`
}

// Compounding eval modes and defaults.
const (
	CompoundEvalModeProject          = "project"
	CompoundEvalModeProjectPlusTierA = "project_plus_tier_a"
	DefaultCompoundEvalTasksDir      = "evals/tasks"
)

// CompoundConfig configures nightly eval-gated repository compounding for a project.
type CompoundConfig struct {
	Enabled      bool     `json:"enabled,omitempty"`
	Reviewers    []string `json:"reviewers,omitempty"`
	EvalMode     string   `json:"eval_mode,omitempty"`      // "project" (default) or "project_plus_tier_a"
	EvalTasksDir string   `json:"eval_tasks_dir,omitempty"` // default "evals/tasks"
}

// EffectiveEvalMode returns the normalized compounding eval mode ("project" by default).
func (c CompoundConfig) EffectiveEvalMode() string {
	if mode := strings.ToLower(strings.TrimSpace(c.EvalMode)); mode != "" {
		return mode
	}
	return CompoundEvalModeProject
}

// EffectiveEvalTasksDir returns the configured project-relative eval tasks directory or "evals/tasks".
func (c CompoundConfig) EffectiveEvalTasksDir() string {
	if dir := strings.TrimSpace(c.EvalTasksDir); dir != "" {
		return dir
	}
	return DefaultCompoundEvalTasksDir
}

// ExploratoryConfig configures daily exploratory QA & Testing verification for a project.
type ExploratoryConfig struct {
	Enabled        bool   `json:"enabled,omitempty"`
	MaxBugsPerRun  int    `json:"max_bugs_per_run,omitempty"` // default 3 when <= 0
	MaxFixAttempts int    `json:"max_fix_attempts,omitempty"` // default 2 when <= 0 (before Needs Human escalation)
	ExploreCommand string `json:"explore_command,omitempty"`  // optional command/harness hint for exploratory_tester.tmpl
	FocusHints     string `json:"focus_hints,omitempty"`      // optional domain focus areas for exploratory_tester.tmpl
}

// EffectiveMaxBugs returns the maximum number of bugs an exploratory run may file (default 3).
func (e ExploratoryConfig) EffectiveMaxBugs() int {
	if e.MaxBugsPerRun <= 0 {
		return 3
	}
	return e.MaxBugsPerRun
}

// EffectiveMaxFixAttempts returns the maximum automated fix attempts before Needs Human escalation (default 2).
func (e ExploratoryConfig) EffectiveMaxFixAttempts() int {
	if e.MaxFixAttempts <= 0 {
		return 2
	}
	return e.MaxFixAttempts
}

// ProjectConfig maps a Linear project to a Git-host-agnostic repository target and workflow settings.
type ProjectConfig struct {
	Host              string            `json:"host,omitempty"`
	GitProvider       string            `json:"git_provider,omitempty"`
	GitRemote         string            `json:"git_remote,omitempty"`
	VMGitRemote       string            `json:"vm_git_remote,omitempty"`
	Repo              string            `json:"repo"`
	BaseBranch        string            `json:"base_branch,omitempty"`
	TriggerStates     []string          `json:"trigger_states,omitempty"`
	Models            map[string]string `json:"models,omitempty"`
	BotUsername       string            `json:"bot_username,omitempty"`
	GitAuthor         GitAuthorConfig   `json:"git_author,omitzero"`
	Platform          string            `json:"platform,omitempty"`            // "default" (default) or "ios"
	CodeRunner        string            `json:"code_runner,omitempty"`         // "firecracker" (default) or "macos"
	CIMode            string            `json:"ci_mode,omitempty"`             // "forge" (default) or "local"
	Env               string            `json:"env,omitempty"`                 // "prod" (default) or "staging"
	StagingCD         bool              `json:"staging_cd,omitempty"`          // deploy origin/main to Staging before Done/Testing
	SetupCommand      string            `json:"setup_command,omitempty"`       // optional command run once after checkout on code_runner
	VerifyCommand     string            `json:"verify_command,omitempty"`      // full verification command used by ci_mode=local and CI
	FastVerifyCommand string            `json:"fast_verify_command,omitempty"` // optional fast local check (fast static + unit checks) used by agents in ci_mode=forge
	DeveloperDir      string            `json:"developer_dir,omitempty"`       // optional Xcode DEVELOPER_DIR for code_runner=macos
	Dockerfile        string            `json:"dockerfile,omitempty"`          // optional relative Dockerfile path for Firecracker rootfs
	Exploratory       ExploratoryConfig `json:"exploratory,omitzero"`
	Compound          CompoundConfig    `json:"compound,omitzero"`
	UIDesign          UIDesignConfig    `json:"ui_design,omitzero"`
	Feedback          FeedbackConfig    `json:"feedback,omitzero"`
}

// EffectiveEnv returns the normalized target environment for a project ("staging" or default "prod").
func (p ProjectConfig) EffectiveEnv() string {
	if strings.ToLower(strings.TrimSpace(p.Env)) == EnvStaging {
		return EnvStaging
	}
	return EnvProd
}

// EffectivePlatform returns the normalized platform identifier for a project.
// Explicit ProjectConfig.Platform takes precedence; otherwise it infers "ios"
// when code_runner is "macos" or ui_design.platform is "ios", falling back to
// PlatformDefault ("default").
func (p ProjectConfig) EffectivePlatform() string {
	if plat := strings.ToLower(strings.TrimSpace(p.Platform)); plat != "" {
		return plat
	}
	if strings.EqualFold(strings.TrimSpace(p.CodeRunner), "macos") ||
		strings.EqualFold(strings.TrimSpace(p.UIDesign.Platform), UIPlatformIOS) {
		return PlatformIOS
	}
	return PlatformDefault
}

type projectRegistryFile struct {
	Hosts    map[string]GitHostConfig `json:"hosts,omitempty"`
	Projects map[string]ProjectConfig `json:"projects"`
}

// LoadProjectRegistry reads and validates a JSON project registry file.
func LoadProjectRegistry(path string) (map[string]ProjectConfig, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // path is operator-configured HATCHERY_PROJECTS_FILE
	if err != nil {
		return nil, fmt.Errorf("linear: read project registry %q: %w", path, err)
	}
	return ParseProjectRegistry(raw)
}

// ParseProjectRegistry parses and validates JSON project registry bytes, resolving host references.
func ParseProjectRegistry(raw []byte) (map[string]ProjectConfig, error) {
	var file projectRegistryFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("linear: decode project registry: %w", err)
	}
	if len(file.Projects) == 0 {
		return nil, errors.New("linear: project registry must define at least one project")
	}

	out := make(map[string]ProjectConfig, len(file.Projects))
	for name, cfg := range file.Projects {
		trimmedName := strings.TrimSpace(name)
		if trimmedName == "" {
			return nil, errors.New("linear: project registry contains empty project name")
		}
		resolved, err := resolveProjectConfig(trimmedName, cfg, file.Hosts)
		if err != nil {
			return nil, err
		}
		out[trimmedName] = resolved
	}
	return out, nil
}

func resolveProjectConfig(name string, cfg ProjectConfig, hosts map[string]GitHostConfig) (ProjectConfig, error) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.GitProvider = strings.TrimSpace(cfg.GitProvider)
	cfg.GitRemote = strings.TrimSpace(cfg.GitRemote)
	cfg.VMGitRemote = strings.TrimSpace(cfg.VMGitRemote)
	cfg.Repo = strings.Trim(strings.TrimSpace(cfg.Repo), "/")
	cfg.BaseBranch = strings.TrimSpace(cfg.BaseBranch)

	if cfg.Repo == "" {
		return ProjectConfig{}, fmt.Errorf("linear: project %q missing repo", name)
	}

	if cfg.Host != "" {
		hostCfg, ok := hosts[cfg.Host]
		if !ok {
			return ProjectConfig{}, fmt.Errorf("linear: project %q references unknown host %q", name, cfg.Host)
		}
		applyHostDefaults(&cfg, hostCfg)
	}

	if cfg.GitRemote == "" {
		return ProjectConfig{}, fmt.Errorf("linear: project %q missing git_remote (or host with url)", name)
	}
	if cfg.BaseBranch == "" {
		cfg.BaseBranch = "main"
	}
	if err := resolveProjectRunnerFields(name, &cfg); err != nil {
		return ProjectConfig{}, err
	}
	exploratory, err := resolveExploratoryConfig(name, cfg.Exploratory)
	if err != nil {
		return ProjectConfig{}, err
	}
	cfg.Exploratory = exploratory
	compoundCfg, err := resolveCompoundConfig(name, cfg.Compound)
	if err != nil {
		return ProjectConfig{}, err
	}
	cfg.Compound = compoundCfg
	uiDesign, err := resolveUIDesignConfig(name, cfg.EffectivePlatform(), cfg.UIDesign)
	if err != nil {
		return ProjectConfig{}, err
	}
	cfg.UIDesign = uiDesign
	feedbackCfg, err := resolveFeedbackConfig(name, cfg.Feedback, cfg.TriggerStates)
	if err != nil {
		return ProjectConfig{}, err
	}
	cfg.Feedback = feedbackCfg
	return cfg, nil
}

func resolveProjectRunnerFields(name string, cfg *ProjectConfig) error {
	cfg.Platform = strings.ToLower(strings.TrimSpace(cfg.Platform))
	if cfg.Platform != "" && !slices.Contains(ValidPlatforms(), cfg.Platform) {
		return fmt.Errorf("linear: project %q has unsupported platform %q (valid: %s)", name, cfg.Platform, strings.Join(ValidPlatforms(), ", "))
	}
	cfg.CodeRunner = strings.ToLower(strings.TrimSpace(cfg.CodeRunner))
	if cfg.CodeRunner != "" && cfg.CodeRunner != "firecracker" && cfg.CodeRunner != "macos" {
		return fmt.Errorf("linear: project %q has unsupported code_runner %q", name, cfg.CodeRunner)
	}
	cfg.CIMode = strings.ToLower(strings.TrimSpace(cfg.CIMode))
	if cfg.CIMode != "" && cfg.CIMode != "forge" && cfg.CIMode != "local" {
		return fmt.Errorf("linear: project %q has unsupported ci_mode %q", name, cfg.CIMode)
	}
	env, err := resolveProjectEnv(name, cfg.Env, cfg.StagingCD)
	if err != nil {
		return err
	}
	cfg.Env = env
	cfg.SetupCommand = strings.TrimSpace(cfg.SetupCommand)
	cfg.VerifyCommand = strings.TrimSpace(cfg.VerifyCommand)
	cfg.FastVerifyCommand = strings.TrimSpace(cfg.FastVerifyCommand)
	cfg.DeveloperDir = strings.TrimSpace(cfg.DeveloperDir)
	dockerfile, err := resolveProjectDockerfile(name, cfg.Dockerfile)
	if err != nil {
		return err
	}
	cfg.Dockerfile = dockerfile
	return nil
}

func resolveProjectEnv(name, raw string, stagingCD bool) (string, error) {
	env := strings.ToLower(strings.TrimSpace(raw))
	switch env {
	case "", EnvProd:
		return env, nil
	case EnvStaging:
		if stagingCD {
			return "", fmt.Errorf("linear: project %q cannot enable staging_cd with env %q", name, EnvStaging)
		}
		return env, nil
	default:
		return "", fmt.Errorf("linear: project %q has unsupported env %q", name, env)
	}
}

func resolveProjectDockerfile(name, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	clean, err := rootfs.ValidateDockerfilePath(trimmed)
	if err != nil {
		return "", fmt.Errorf("linear: project %q has invalid dockerfile: %w", name, err)
	}
	return clean, nil
}

func resolveCompoundConfig(name string, comp CompoundConfig) (CompoundConfig, error) {
	comp.EvalMode = strings.ToLower(strings.TrimSpace(comp.EvalMode))
	switch comp.EvalMode {
	case "", CompoundEvalModeProject, CompoundEvalModeProjectPlusTierA:
	default:
		return CompoundConfig{}, fmt.Errorf("linear: project %q has unsupported compound.eval_mode %q", name, comp.EvalMode)
	}

	evalTasksDir, err := validateRelativeRepoPathWithPrefix(name, "compound", "eval_tasks_dir", comp.EvalTasksDir)
	if err != nil {
		return CompoundConfig{}, err
	}
	if evalTasksDir == ".git" || strings.HasPrefix(evalTasksDir, ".git/") ||
		evalTasksDir == ".hatchery" || strings.HasPrefix(evalTasksDir, ".hatchery/") {
		return CompoundConfig{}, fmt.Errorf("linear: project %q has protected compound.eval_tasks_dir %q", name, comp.EvalTasksDir)
	}
	comp.EvalTasksDir = evalTasksDir
	comp.Reviewers = deduplicateStringSlice(comp.Reviewers)
	return comp, nil
}

func resolveExploratoryConfig(name string, exp ExploratoryConfig) (ExploratoryConfig, error) {
	exp.ExploreCommand = strings.TrimSpace(exp.ExploreCommand)
	exp.FocusHints = strings.TrimSpace(exp.FocusHints)
	if exp.MaxBugsPerRun < 0 {
		return ExploratoryConfig{}, fmt.Errorf("linear: project %q has negative exploratory.max_bugs_per_run %d", name, exp.MaxBugsPerRun)
	}
	if exp.MaxFixAttempts < 0 {
		return ExploratoryConfig{}, fmt.Errorf("linear: project %q has negative exploratory.max_fix_attempts %d", name, exp.MaxFixAttempts)
	}
	return exp, nil
}

func resolveUIDesignConfig(name, projectPlatform string, ui UIDesignConfig) (UIDesignConfig, error) {
	if err := resolveUIDesignPlatformAndProvider(name, projectPlatform, &ui); err != nil {
		return UIDesignConfig{}, err
	}

	designSystemPath, err := validateRelativeRepoPath(name, "design_system_path", ui.DesignSystemPath)
	if err != nil {
		return UIDesignConfig{}, err
	}
	ui.DesignSystemPath = designSystemPath

	screensPath, err := validateRelativeRepoPath(name, "screens_path", ui.ScreensPath)
	if err != nil {
		return UIDesignConfig{}, err
	}
	ui.ScreensPath = screensPath

	ui.MobbinCollections = normalizeStringSlice(ui.MobbinCollections)

	viewport, err := validateMockupViewport(name, ui.MockupViewport)
	if err != nil {
		return UIDesignConfig{}, err
	}
	ui.MockupViewport = viewport

	return ui, nil
}

func resolveUIDesignPlatformAndProvider(name, projectPlatform string, ui *UIDesignConfig) error {
	ui.Platform = strings.ToLower(strings.TrimSpace(ui.Platform))
	ui.Provider = strings.ToLower(strings.TrimSpace(ui.Provider))

	if err := validateUIPlatform(name, ui.Platform); err != nil {
		return err
	}
	if err := validateUIProvider(name, ui.Provider); err != nil {
		return err
	}
	effectivePlatform := ui.Platform
	if effectivePlatform == "" {
		effectivePlatform = projectPlatform
	}
	if ui.Provider == UIProviderMobbin && effectivePlatform != UIPlatformIOS {
		return fmt.Errorf("linear: project %q ui_design provider %q is only supported for platform %q", name, UIProviderMobbin, UIPlatformIOS)
	}
	if ui.Enabled && effectivePlatform != UIPlatformIOS && ui.Provider != UIProviderNone {
		return fmt.Errorf("linear: project %q ui_design provider %q is only supported for platform %q", name, UIProviderMobbin, UIPlatformIOS)
	}
	if ui.Enabled {
		if ui.Platform == "" && effectivePlatform != "" && validateUIPlatform(name, effectivePlatform) == nil {
			ui.Platform = effectivePlatform
		}
		if ui.Provider == "" {
			ui.Provider = ui.EffectiveProviderForPlatform(effectivePlatform)
		}
	}
	return nil
}

func validateUIPlatform(name, platform string) error {
	switch platform {
	case "", UIPlatformIOS, "web", "android", "desktop":
		return nil
	default:
		return fmt.Errorf("linear: project %q has unsupported ui_design.platform %q", name, platform)
	}
}

func validateUIProvider(name, provider string) error {
	switch provider {
	case "", UIProviderMobbin, UIProviderNone:
		return nil
	default:
		return fmt.Errorf("linear: project %q has unsupported ui_design.provider %q", name, provider)
	}
}

func validateRelativeRepoPath(name, field, raw string) (string, error) {
	return validateRelativeRepoPathWithPrefix(name, "ui_design", field, raw)
}

func validateRelativeRepoPathWithPrefix(name, section, field, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, "\\\x00") {
		return "", fmt.Errorf("linear: project %q has invalid %s.%s %q", name, section, field, raw)
	}
	for seg := range strings.SplitSeq(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("linear: project %q %s.%s must not contain traversal: %q", name, section, field, raw)
		}
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == "" || !fs.ValidPath(clean) {
		return "", fmt.Errorf("linear: project %q has invalid %s.%s %q", name, section, field, raw)
	}
	return clean, nil
}

func deduplicateStringSlice(items []string) []string {
	normalized := normalizeStringSlice(items)
	if len(normalized) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(normalized))
	out := make([]string, 0, len(normalized))
	for _, entry := range normalized {
		key := strings.ToLower(entry)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, entry)
	}
	return out
}

func normalizeStringSlice(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	trimmed := make([]string, 0, len(items))
	for _, entry := range items {
		if clean := strings.TrimSpace(entry); clean != "" {
			trimmed = append(trimmed, clean)
		}
	}
	if len(trimmed) == 0 {
		return nil
	}
	return trimmed
}

func resolveFeedbackConfig(name string, fb FeedbackConfig, triggerStates []string) (FeedbackConfig, error) {
	fb.IntakeState = strings.TrimSpace(fb.IntakeState)
	fb.IntakeLabels = normalizeStringSlice(fb.IntakeLabels)
	fb.Assignee = strings.TrimSpace(fb.Assignee)
	fb.NotifyWebhookURL = strings.TrimSpace(fb.NotifyWebhookURL)

	if err := validateFeedbackIntakeState(name, fb.EffectiveIntakeState(), triggerStates); err != nil {
		return FeedbackConfig{}, err
	}
	if err := validateNotifyWebhookURL(name, fb.NotifyWebhookURL); err != nil {
		return FeedbackConfig{}, err
	}
	if len(fb.Sources) == 0 {
		fb.Sources = nil
		return fb, nil
	}
	sources, err := resolveFeedbackSources(name, fb.Sources)
	if err != nil {
		return FeedbackConfig{}, err
	}
	fb.Sources = sources
	return fb, nil
}

func validateFeedbackIntakeState(name, intakeState string, triggerStates []string) error {
	effective := normalizeStringSlice(triggerStates)
	if len(effective) == 0 {
		effective = []string{"Ready", "Todo"}
	}
	for _, st := range effective {
		if strings.EqualFold(intakeState, st) {
			return fmt.Errorf("linear: project %q feedback.intake_state %q must not overlap trigger_states", name, intakeState)
		}
	}
	if strings.EqualFold(intakeState, "Ready") || strings.EqualFold(intakeState, "Todo") {
		return fmt.Errorf("linear: project %q feedback.intake_state %q must not overlap trigger_states (Ready/Todo)", name, intakeState)
	}
	return nil
}

func validateNotifyWebhookURL(name, raw string) error {
	if raw == "" {
		return nil
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return fmt.Errorf("linear: project %q has invalid feedback.notify_webhook_url %q", name, raw)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("linear: project %q has invalid feedback.notify_webhook_url %q", name, raw)
	}
	return nil
}

func resolveFeedbackSources(name string, sources map[string]FeedbackSourceConfig) (map[string]FeedbackSourceConfig, error) {
	normalized := make(map[string]FeedbackSourceConfig, len(sources))
	for _, rawKey := range slices.Sorted(maps.Keys(sources)) {
		sourceKey := strings.ToLower(strings.TrimSpace(rawKey))
		if sourceKey == "" {
			return nil, fmt.Errorf("linear: project %q feedback.sources contains empty source name", name)
		}
		if _, dup := normalized[sourceKey]; dup {
			return nil, fmt.Errorf("linear: project %q feedback.sources contains duplicate source %q", name, sourceKey)
		}
		if sourceKey != feedbackSourceTestFlight && sourceKey != feedbackSourceWebhook {
			return nil, fmt.Errorf("linear: project %q has unsupported feedback source %q", name, sourceKey)
		}
		resolvedSrc, err := resolveFeedbackSourceConfig(name, sourceKey, sources[rawKey])
		if err != nil {
			return nil, err
		}
		normalized[sourceKey] = resolvedSrc
	}
	return normalized, nil
}

func resolveFeedbackSourceConfig(name, sourceKey string, src FeedbackSourceConfig) (FeedbackSourceConfig, error) {
	src.AppID = strings.TrimSpace(src.AppID)
	src.BundleID = strings.TrimSpace(src.BundleID)
	src.WebhookSecretCredential = strings.TrimSpace(src.WebhookSecretCredential)
	src.IssuerIDCredential = strings.TrimSpace(src.IssuerIDCredential)
	src.KeyIDCredential = strings.TrimSpace(src.KeyIDCredential)
	src.PrivateKeyCredential = strings.TrimSpace(src.PrivateKeyCredential)

	creds := []struct {
		field string
		val   string
	}{
		{"webhook_secret_credential", src.WebhookSecretCredential},
		{"issuer_id_credential", src.IssuerIDCredential},
		{"key_id_credential", src.KeyIDCredential},
		{"private_key_credential", src.PrivateKeyCredential},
	}
	for _, c := range creds {
		if err := validateCredentialFilename(name, sourceKey, c.field, c.val); err != nil {
			return FeedbackSourceConfig{}, err
		}
	}

	if src.Enabled {
		if src.WebhookSecretCredential == "" {
			return FeedbackSourceConfig{}, fmt.Errorf("linear: project %q enabled feedback source %q requires webhook_secret_credential", name, sourceKey)
		}
		if sourceKey == feedbackSourceTestFlight && !feedbackAppIDRe.MatchString(src.AppID) {
			return FeedbackSourceConfig{}, fmt.Errorf("linear: project %q enabled feedback source %q has invalid numeric app_id %q", name, sourceKey, src.AppID)
		}
	}
	return src, nil
}

func validateCredentialFilename(name, sourceKey, field, val string) error {
	if val == "" {
		return nil
	}
	if strings.Contains(val, "..") || strings.ContainsAny(val, `/\`) || !feedbackCredentialRe.MatchString(val) {
		return fmt.Errorf("linear: project %q feedback.sources.%s.%s has invalid credential filename %q", name, sourceKey, field, val)
	}
	return nil
}

func validateMockupViewport(name, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	matches := mockupViewportRe.FindStringSubmatch(trimmed)
	if matches == nil {
		return "", fmt.Errorf("linear: project %q has invalid ui_design.mockup_viewport %q", name, raw)
	}
	width, errW := strconv.Atoi(matches[1])
	height, errH := strconv.Atoi(matches[2])
	if errW != nil || errH != nil || width <= 0 || height <= 0 {
		return "", fmt.Errorf("linear: project %q has invalid ui_design.mockup_viewport %q", name, raw)
	}
	return trimmed, nil
}

func applyHostDefaults(cfg *ProjectConfig, host GitHostConfig) {
	if cfg.GitProvider == "" {
		cfg.GitProvider = strings.TrimSpace(host.Provider)
	}
	if cfg.GitRemote == "" && strings.TrimSpace(host.URL) != "" {
		cfg.GitRemote = strings.TrimRight(strings.TrimSpace(host.URL), "/") + "/" + cfg.Repo + ".git"
	}
	if cfg.VMGitRemote == "" && strings.TrimSpace(host.VMURL) != "" {
		cfg.VMGitRemote = strings.TrimRight(strings.TrimSpace(host.VMURL), "/") + "/" + cfg.Repo + ".git"
	}
	if cfg.BotUsername == "" {
		cfg.BotUsername = strings.TrimSpace(host.Auth.BotUsername)
	}
	if cfg.GitAuthor.Name == "" {
		cfg.GitAuthor.Name = strings.TrimSpace(host.GitAuthor.Name)
	}
	if cfg.GitAuthor.Email == "" {
		cfg.GitAuthor.Email = strings.TrimSpace(host.GitAuthor.Email)
	}
}

func lookupProjectConfig(projects map[string]ProjectConfig, name string) (ProjectConfig, bool) {
	if len(projects) == 0 || strings.TrimSpace(name) == "" {
		return ProjectConfig{}, false
	}
	for k, v := range projects {
		if strings.EqualFold(strings.TrimSpace(k), strings.TrimSpace(name)) {
			return v, true
		}
	}
	return ProjectConfig{}, false
}
