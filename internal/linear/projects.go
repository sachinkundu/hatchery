package linear

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"hatchery/internal/rootfs"
)

// Project target environments used to isolate staging and production Hatchet tenants.
const (
	EnvProd    = "prod"
	EnvStaging = "staging"
)

// UI/UX design configuration constants for platform/provider routing and mockup rendering.
const (
	UIPlatformIOS         = "ios"
	UIProviderMobbin      = "mobbin"
	UIProviderNone        = "none"
	DefaultMockupViewport = "393x852"
)

var mockupViewportRe = regexp.MustCompile(`^(\d{3,4})x(\d{3,4})$`)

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

// EffectiveProvider returns the normalized UI design provider, defaulting to "mobbin"
// when enabled for iOS or "none" otherwise.
func (u UIDesignConfig) EffectiveProvider() string {
	if provider := strings.ToLower(strings.TrimSpace(u.Provider)); provider != "" {
		return provider
	}
	if u.Enabled && strings.EqualFold(strings.TrimSpace(u.Platform), UIPlatformIOS) {
		return UIProviderMobbin
	}
	return UIProviderNone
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
	Host          string            `json:"host,omitempty"`
	GitProvider   string            `json:"git_provider,omitempty"`
	GitRemote     string            `json:"git_remote,omitempty"`
	VMGitRemote   string            `json:"vm_git_remote,omitempty"`
	Repo          string            `json:"repo"`
	BaseBranch    string            `json:"base_branch,omitempty"`
	TriggerStates []string          `json:"trigger_states,omitempty"`
	Models        map[string]string `json:"models,omitempty"`
	BotUsername   string            `json:"bot_username,omitempty"`
	GitAuthor     GitAuthorConfig   `json:"git_author,omitzero"`
	CodeRunner    string            `json:"code_runner,omitempty"`    // "firecracker" (default) or "macos"
	CIMode        string            `json:"ci_mode,omitempty"`        // "forge" (default) or "local"
	Env           string            `json:"env,omitempty"`            // "prod" (default) or "staging"
	StagingCD     bool              `json:"staging_cd,omitempty"`     // deploy origin/main to Staging before Done/Testing
	SetupCommand  string            `json:"setup_command,omitempty"`  // optional command run once after checkout on code_runner
	VerifyCommand string            `json:"verify_command,omitempty"` // verification command used by ci_mode=local and agent prompts
	DeveloperDir  string            `json:"developer_dir,omitempty"`  // optional Xcode DEVELOPER_DIR for code_runner=macos
	Dockerfile    string            `json:"dockerfile,omitempty"`     // optional relative Dockerfile path for Firecracker rootfs
	Exploratory   ExploratoryConfig `json:"exploratory,omitzero"`
	UIDesign      UIDesignConfig    `json:"ui_design,omitzero"`
}

// EffectiveEnv returns the normalized target environment for a project ("staging" or default "prod").
func (p ProjectConfig) EffectiveEnv() string {
	if strings.ToLower(strings.TrimSpace(p.Env)) == EnvStaging {
		return EnvStaging
	}
	return EnvProd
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
	uiDesign, err := resolveUIDesignConfig(name, cfg.UIDesign)
	if err != nil {
		return ProjectConfig{}, err
	}
	cfg.UIDesign = uiDesign
	return cfg, nil
}

func resolveProjectRunnerFields(name string, cfg *ProjectConfig) error {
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

func resolveUIDesignConfig(name string, ui UIDesignConfig) (UIDesignConfig, error) {
	ui.Platform = strings.ToLower(strings.TrimSpace(ui.Platform))
	ui.Provider = strings.ToLower(strings.TrimSpace(ui.Provider))

	if err := validateUIPlatform(name, ui.Platform); err != nil {
		return UIDesignConfig{}, err
	}
	if err := validateUIProvider(name, ui.Provider); err != nil {
		return UIDesignConfig{}, err
	}
	if ui.Provider == UIProviderMobbin && ui.Platform != UIPlatformIOS {
		return UIDesignConfig{}, fmt.Errorf("linear: project %q ui_design provider %q is only supported for platform %q", name, UIProviderMobbin, UIPlatformIOS)
	}
	if ui.Enabled && ui.Platform != UIPlatformIOS && ui.Provider != UIProviderNone {
		return UIDesignConfig{}, fmt.Errorf("linear: project %q ui_design provider %q is only supported for platform %q", name, UIProviderMobbin, UIPlatformIOS)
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

	ui.MobbinCollections = normalizeMobbinCollections(ui.MobbinCollections)

	viewport, err := validateMockupViewport(name, ui.MockupViewport)
	if err != nil {
		return UIDesignConfig{}, err
	}
	ui.MockupViewport = viewport

	return ui, nil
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
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, "\\\x00") {
		return "", fmt.Errorf("linear: project %q has invalid ui_design.%s %q", name, field, raw)
	}
	for seg := range strings.SplitSeq(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("linear: project %q ui_design.%s must not contain traversal: %q", name, field, raw)
		}
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == "" || !fs.ValidPath(clean) {
		return "", fmt.Errorf("linear: project %q has invalid ui_design.%s %q", name, field, raw)
	}
	return clean, nil
}

func normalizeMobbinCollections(collections []string) []string {
	if len(collections) == 0 {
		return nil
	}
	trimmed := make([]string, 0, len(collections))
	for _, entry := range collections {
		if clean := strings.TrimSpace(entry); clean != "" {
			trimmed = append(trimmed, clean)
		}
	}
	if len(trimmed) == 0 {
		return nil
	}
	return trimmed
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
