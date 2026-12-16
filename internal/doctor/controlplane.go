package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/packs"
	"hatchery/internal/workflowrt"
)

const (
	defaultProjectsFile     = "/etc/hatchery/projects.json"
	defaultCredentialsDir   = "/etc/hatchery" //nolint:gosec // systemd credentials directory path, not a hardcoded secret
	maxControlPlaneRespSize = 2 << 20         // 2 MiB
	githubAPIVersion        = "2022-11-28"
	defaultGitHubAPIURL     = "https://api.github.com"
)

// ErrWebhookScopeUnavailable indicates the configured Git host credential lacks
// permission to list repository webhooks (for example a GitHub App without
// Administration: Read).
var ErrWebhookScopeUnavailable = errors.New("doctor: git host credential cannot list repository webhooks")

// RepoPermissions describes the bot's access level to a target repository.
type RepoPermissions struct {
	FullName      string
	DefaultBranch string
	Pull          bool
	Push          bool
	Admin         bool
}

// WebhookInfo describes a repository webhook configured on a Git forge.
type WebhookInfo struct {
	ID     int64
	URL    string
	Active bool
	Events []string
}

// ForgeProber probes Git host bot permissions and webhooks for a project.
type ForgeProber interface {
	GetRepoPermissions(ctx context.Context, cfg linear.ProjectConfig) (RepoPermissions, error)
	ListWebhooks(ctx context.Context, cfg linear.ProjectConfig) ([]WebhookInfo, error)
}

// LinearProber probes Linear project resolution and team workflow states.
// *linear.Client satisfies this interface directly.
type LinearProber interface {
	ResolveProjectTarget(ctx context.Context, projectName string) (linear.ProjectTarget, error)
	ListTeamStates(ctx context.Context, teamID string) ([]linear.WorkflowState, error)
}

func checkRegistryProject(report *Report, projectName, projectsFile string, deps Deps) (string, linear.ProjectConfig, bool) {
	path := resolveProjectsFilePath(projectsFile)
	loadFn := deps.LoadProjects
	if loadFn == nil {
		loadFn = linear.LoadProjectRegistry
	}
	projects, err := loadFn(path)
	if err != nil {
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "registry_project",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("failed to load project registry %q: %v", path, err),
			Remediation: "Pass --projects-file <path> or set HATCHERY_PROJECTS_FILE to a valid projects.json file.",
		})
		return "", linear.ProjectConfig{}, false
	}

	resolvedName, cfg, ok := findProjectCaseInsensitive(projects, projectName)
	if !ok {
		available := make([]string, 0, len(projects))
		for name := range projects {
			available = append(available, name)
		}
		slices.Sort(available)
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "registry_project",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("project %q not found in %s (registered: %s)", projectName, path, strings.Join(available, ", ")),
			Remediation: fmt.Sprintf("Add %q under \"projects\" in %s and restart hatchery-linear.service + hatchery.service.", projectName, path),
		})
		return "", linear.ProjectConfig{}, false
	}

	report.Add(CheckResult{
		Seam:   SeamControlPlane,
		Name:   "registry_project",
		Status: StatusPass,
		Detail: fmt.Sprintf("found %q in %s (repo=%s, base_branch=%s, env=%s)", resolvedName, path, cfg.Repo, cfg.BaseBranch, cfg.EffectiveEnv()),
	})
	return resolvedName, cfg, true
}

func resolveProjectsFilePath(flagPath string) string {
	if p := strings.TrimSpace(flagPath); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv("HATCHERY_PROJECTS_FILE")); p != "" {
		return p
	}
	return defaultProjectsFile
}

func findProjectCaseInsensitive(projects map[string]linear.ProjectConfig, want string) (string, linear.ProjectConfig, bool) {
	if cfg, ok := projects[want]; ok {
		return want, cfg, true
	}
	for name, cfg := range projects {
		if strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(want)) {
			return name, cfg, true
		}
	}
	return "", linear.ProjectConfig{}, false
}

func checkPlatformPack(report *Report, cfg linear.ProjectConfig, packsDir string, deps Deps) (packs.Pack, bool) {
	dir := strings.TrimSpace(packsDir)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv(packs.EnvPacksDir))
	}
	loadPacks := deps.LoadPacks
	if loadPacks == nil {
		loadPacks = packs.NewLoader
	}
	loader, err := loadPacks(dir)
	if err != nil {
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "platform_pack",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("failed to load platform packs: %v", err),
			Remediation: "Verify --packs-dir / HATCHERY_PACKS_DIR contains valid pack manifests or omit it to use embedded packs.",
		})
		return packs.Pack{}, false
	}

	platform := cfg.EffectivePlatform()
	pack, err := loader.Get(platform)
	if err != nil {
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "platform_pack",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("platform %q could not be resolved: %v", platform, err),
			Remediation: fmt.Sprintf("Set \"platform\" in projects.json to one of: %s.", strings.Join(loader.Platforms(), ", ")),
		})
		return packs.Pack{}, false
	}

	report.Add(CheckResult{
		Seam:   SeamControlPlane,
		Name:   "platform_pack",
		Status: StatusPass,
		Detail: fmt.Sprintf("resolved pack %q (runner=%s, ci_mode=%s, requires_tools=%d)", pack.Config.Name, pack.Config.Runner, pack.Config.CIMode, len(pack.Config.RequiresTools)),
	})
	return pack, true
}

func runControlPlaneProbes(ctx context.Context, report *Report, projectName string, cfg linear.ProjectConfig, deps Deps) {
	forgeProber := deps.ForgeProber
	if forgeProber == nil {
		forgeProber = newDefaultForgeProber()
	}
	checkGitHostPermissions(ctx, report, cfg, forgeProber)
	checkGitHostWebhook(ctx, report, cfg, forgeProber)

	linearProber := deps.LinearProber
	if linearProber == nil {
		var err error
		linearProber, err = newDefaultLinearProber()
		if err != nil {
			report.Add(CheckResult{
				Seam:        SeamControlPlane,
				Name:        "linear_project",
				Status:      StatusFail,
				Detail:      err.Error(),
				Remediation: "Provide LINEAR_CLIENT_ID and LINEAR_CLIENT_SECRET (or CREDENTIALS_DIRECTORY with linear-client-id/linear-client-secret), or pass --skip-control-plane.",
			})
			return
		}
	}
	checkLinearProjectAndStates(ctx, report, projectName, cfg, linearProber)
}

func checkGitHostPermissions(ctx context.Context, report *Report, cfg linear.ProjectConfig, prober ForgeProber) {
	perms, err := prober.GetRepoPermissions(ctx, cfg)
	if err != nil {
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "git_host_auth",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("failed to probe %s repository %q: %v", effectiveGitProvider(cfg), cfg.Repo, err),
			Remediation: "Verify Git host bot credentials (FORGEJO_TOKEN / GITHUB_TOKEN / GitHub App credentials) and repository visibility.",
		})
		return
	}
	if !perms.Push && !perms.Admin {
		bot := strings.TrimSpace(cfg.BotUsername)
		if bot == "" {
			bot = "hatchery-bot"
		}
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "git_host_auth",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("authenticated to %s (%s), but push permission is false", cfg.Repo, effectiveGitProvider(cfg)),
			Remediation: fmt.Sprintf("Grant Write/Push access to %s on %s.", bot, cfg.Repo),
		})
		return
	}
	report.Add(CheckResult{
		Seam:   SeamControlPlane,
		Name:   "git_host_auth",
		Status: StatusPass,
		Detail: fmt.Sprintf("authenticated to %s (%s) with push=%t admin=%t", cfg.Repo, effectiveGitProvider(cfg), perms.Push, perms.Admin),
	})
}

func checkGitHostWebhook(ctx context.Context, report *Report, cfg linear.ProjectConfig, prober ForgeProber) {
	hooks, err := prober.ListWebhooks(ctx, cfg)
	if err != nil {
		if errors.Is(err, ErrWebhookScopeUnavailable) {
			report.Add(CheckResult{
				Seam:        SeamControlPlane,
				Name:        "git_host_webhook",
				Status:      StatusWarn,
				Detail:      fmt.Sprintf("could not list webhooks on %s: %v", cfg.Repo, err),
				Remediation: "Confirm a Hatchery webhook is configured in the repository settings (or grant hook-read/admin scope to verify automatically).",
			})
			return
		}
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "git_host_webhook",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("failed to list webhooks on %s: %v", cfg.Repo, err),
			Remediation: "Verify bot permissions and repository webhook endpoint connectivity.",
		})
		return
	}

	provider := effectiveGitProvider(cfg)
	var activeMatch *WebhookInfo
	var inactiveMatch *WebhookInfo
	for i := range hooks {
		if isHatcheryWebhookURL(hooks[i].URL, provider) {
			if hooks[i].Active {
				activeMatch = &hooks[i]
				break
			}
			inactiveMatch = &hooks[i]
		}
	}

	if activeMatch != nil {
		report.Add(CheckResult{
			Seam:   SeamControlPlane,
			Name:   "git_host_webhook",
			Status: StatusPass,
			Detail: fmt.Sprintf("active Hatchery webhook found (id=%d, url=%s)", activeMatch.ID, activeMatch.URL),
		})
		return
	}
	if inactiveMatch != nil {
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "git_host_webhook",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("Hatchery webhook exists (id=%d, url=%s) but is inactive", inactiveMatch.ID, inactiveMatch.URL),
			Remediation: "Enable the Hatchery repository webhook so PR approvals and comments reach hatchery-linear.",
		})
		return
	}
	report.Add(CheckResult{
		Seam:        SeamControlPlane,
		Name:        "git_host_webhook",
		Status:      StatusFail,
		Detail:      fmt.Sprintf("no Hatchery webhook found among %d webhook(s) on %s", len(hooks), cfg.Repo),
		Remediation: fmt.Sprintf("Configure a %s repository webhook pointing to Hatchery (/webhooks/%s) with PR and issue_comment events.", provider, provider),
	})
}

func isHatcheryWebhookURL(rawURL, provider string) bool {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "/webhooks/"+provider) || strings.Contains(lower, "/webhooks/forgejo") || strings.Contains(lower, "/webhooks/github") {
		return true
	}
	return strings.Contains(lower, "hatchery")
}

func checkLinearProjectAndStates(ctx context.Context, report *Report, projectName string, cfg linear.ProjectConfig, prober LinearProber) {
	target, err := prober.ResolveProjectTarget(ctx, projectName)
	if err != nil {
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "linear_project",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("failed to resolve Linear project %q: %v", projectName, err),
			Remediation: fmt.Sprintf("Verify a Linear project named %q exists and is associated with a Linear team accessible to the Hatchery OAuth app.", projectName),
		})
		return
	}
	if strings.TrimSpace(target.TeamID) == "" {
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "linear_project",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("Linear project %q has no associated team", target.ProjectName),
			Remediation: "Assign at least one Linear team to the project.",
		})
		return
	}
	report.Add(CheckResult{
		Seam:   SeamControlPlane,
		Name:   "linear_project",
		Status: StatusPass,
		Detail: fmt.Sprintf("resolved Linear project %q (team=%s)", target.ProjectName, target.TeamKey),
	})

	states, err := prober.ListTeamStates(ctx, target.TeamID)
	if err != nil {
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "linear_states",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("failed to list Linear workflow states for team %s: %v", target.TeamKey, err),
			Remediation: "Verify Linear OAuth app read permissions on the team.",
		})
		return
	}

	evaluateLinearStates(report, target.TeamKey, cfg.TriggerStates, states)
}

func evaluateLinearStates(report *Report, teamKey string, configuredTriggers []string, states []linear.WorkflowState) {
	stateSet := make(map[string]struct{}, len(states))
	for _, st := range states {
		if norm := strings.ToLower(strings.TrimSpace(st.Name)); norm != "" {
			stateSet[norm] = struct{}{}
		}
	}

	coreRequired := []string{"In Progress", "Done", "Testing"}
	var missingCore []string
	for _, req := range coreRequired {
		if _, ok := stateSet[strings.ToLower(req)]; !ok {
			missingCore = append(missingCore, req)
		}
	}

	triggers := normalizeTriggerStates(configuredTriggers)
	explicitTriggers := len(configuredTriggers) > 0
	var matchedTriggers []string
	var missingTriggers []string
	for _, tr := range triggers {
		if _, ok := stateSet[strings.ToLower(tr)]; ok {
			matchedTriggers = append(matchedTriggers, tr)
		} else {
			missingTriggers = append(missingTriggers, tr)
		}
	}

	if len(missingCore) > 0 || len(matchedTriggers) == 0 {
		var parts []string
		if len(missingCore) > 0 {
			parts = append(parts, "missing required states: "+strings.Join(missingCore, ", "))
		}
		if len(matchedTriggers) == 0 {
			parts = append(parts, "none of trigger_states ("+strings.Join(triggers, ", ")+") exist")
		}
		remediation := fmt.Sprintf("Create the missing workflow states under Linear Team %s Settings -> Workflow / Statuses (Workspace Admin required for \"Testing\").", teamKey)
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "linear_states",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("team %s %s", teamKey, strings.Join(parts, "; ")),
			Remediation: remediation,
		})
		return
	}

	if explicitTriggers && len(missingTriggers) > 0 {
		report.Add(CheckResult{
			Seam:        SeamControlPlane,
			Name:        "linear_states",
			Status:      StatusWarn,
			Detail:      fmt.Sprintf("team %s has core states + trigger(s) [%s], but configured trigger_states missing: %s", teamKey, strings.Join(matchedTriggers, ", "), strings.Join(missingTriggers, ", ")),
			Remediation: fmt.Sprintf("Either add %s to Linear Team %s workflow states or remove unused entries from trigger_states in projects.json.", strings.Join(missingTriggers, ", "), teamKey),
		})
		return
	}

	report.Add(CheckResult{
		Seam:   SeamControlPlane,
		Name:   "linear_states",
		Status: StatusPass,
		Detail: fmt.Sprintf("team %s has required states (In Progress, Done, Testing) and trigger state(s) [%s]", teamKey, strings.Join(matchedTriggers, ", ")),
	})
}

func normalizeTriggerStates(raw []string) []string {
	var out []string
	for _, s := range raw {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return []string{"Ready", "Todo"}
	}
	return out
}

func effectiveGitProvider(cfg linear.ProjectConfig) string {
	p := strings.ToLower(strings.TrimSpace(cfg.GitProvider))
	if p == "" {
		return "forgejo"
	}
	return p
}

// HTTPForgeProber implements ForgeProber against Forgejo API v1 and GitHub REST API v3.
type HTTPForgeProber struct {
	HTTPClient         *http.Client
	ForgejoToken       string
	ForgejoURLOverride string
	GitHubTokenSource  forge.TokenSource
	GitHubURLOverride  string
}

func newDefaultForgeProber() *HTTPForgeProber {
	githubURL := strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_API_URL"))
	return &HTTPForgeProber{
		HTTPClient:         &http.Client{Timeout: 20 * time.Second},
		ForgejoToken:       loadDoctorSecret("FORGEJO_TOKEN", "forgejo-token"),
		ForgejoURLOverride: strings.TrimSpace(os.Getenv("HATCHERY_FORGEJO_URL")),
		GitHubTokenSource:  loadGitHubTokenSource(githubURL),
		GitHubURLOverride:  githubURL,
	}
}

func loadDoctorSecret(envKey, credName string) string {
	if val := workflowrt.LoadOptionalSecret(envKey, credName); val != "" {
		return val
	}
	if credName == "" || strings.ContainsAny(credName, `/\`) || strings.Contains(credName, "..") {
		return ""
	}
	dir := strings.TrimSpace(os.Getenv("HATCHERY_CREDENTIALS_DIR"))
	if dir == "" {
		dir = defaultCredentialsDir
	}
	data, err := os.ReadFile(filepath.Join(dir, credName)) //nolint:gosec // operator credential lookup by fixed credential filename
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func loadGitHubTokenSource(baseURL string) forge.TokenSource {
	appID := loadDoctorSecret("GITHUB_APP_ID", "github-app-id")
	instID := loadDoctorSecret("GITHUB_INSTALLATION_ID", "github-installation-id")
	privKey := loadDoctorSecret("GITHUB_APP_PRIVATE_KEY", "github-app-private-key")
	if appID != "" && instID != "" && privKey != "" {
		ts, err := forge.NewGitHubAppTokenSource(forge.GitHubAppConfig{
			AppID:          appID,
			InstallationID: instID,
			PrivateKeyPEM:  []byte(privKey),
			BaseURL:        baseURL,
		})
		if err == nil {
			return ts
		}
	}
	if tok := loadDoctorSecret("GITHUB_TOKEN", "github-token"); tok != "" {
		return forge.StaticTokenSource(tok)
	}
	return nil
}

func newDefaultLinearProber() (LinearProber, error) {
	clientID := loadDoctorSecret("LINEAR_CLIENT_ID", "linear-client-id")
	clientSecret := loadDoctorSecret("LINEAR_CLIENT_SECRET", "linear-client-secret")
	if clientID == "" || clientSecret == "" {
		return nil, errors.New("linear credentials are not configured (LINEAR_CLIENT_ID / LINEAR_CLIENT_SECRET)")
	}
	ts, err := linear.NewOAuthAppTokenSource(linear.OAuthAppConfig{
		ClientID:     clientID,
		ClientSecret: clientSecret,
	})
	if err != nil {
		return nil, fmt.Errorf("create linear oauth token source: %w", err)
	}
	return linear.NewClient(linear.ClientConfig{TokenSource: ts})
}

// GetRepoPermissions fetches repository metadata and permissions from Forgejo or GitHub.
func (p *HTTPForgeProber) GetRepoPermissions(ctx context.Context, cfg linear.ProjectConfig) (RepoPermissions, error) {
	switch effectiveGitProvider(cfg) {
	case "forgejo":
		return p.getForgejoRepoPermissions(ctx, cfg)
	case "github":
		return p.getGitHubRepoPermissions(ctx, cfg)
	default:
		return RepoPermissions{}, fmt.Errorf("unsupported git provider %q", cfg.GitProvider)
	}
}

// ListWebhooks fetches repository webhooks from Forgejo or GitHub.
func (p *HTTPForgeProber) ListWebhooks(ctx context.Context, cfg linear.ProjectConfig) ([]WebhookInfo, error) {
	switch effectiveGitProvider(cfg) {
	case "forgejo":
		return p.listForgejoWebhooks(ctx, cfg)
	case "github":
		return p.listGitHubWebhooks(ctx, cfg)
	default:
		return nil, fmt.Errorf("unsupported git provider %q", cfg.GitProvider)
	}
}

func (p *HTTPForgeProber) httpClient() *http.Client {
	if p.HTTPClient != nil {
		return p.HTTPClient
	}
	return &http.Client{Timeout: 20 * time.Second}
}

func (p *HTTPForgeProber) forgejoBaseURL(cfg linear.ProjectConfig) (string, error) {
	if p.ForgejoURLOverride != "" {
		return strings.TrimRight(p.ForgejoURLOverride, "/"), nil
	}
	return workflowrt.ForgeBaseURLFromRemote(cfg.GitRemote)
}

func (p *HTTPForgeProber) getForgejoRepoPermissions(ctx context.Context, cfg linear.ProjectConfig) (RepoPermissions, error) {
	if strings.TrimSpace(p.ForgejoToken) == "" {
		return RepoPermissions{}, errors.New("forgejo token is not configured (FORGEJO_TOKEN or credential forgejo-token)")
	}
	owner, name, err := splitOwnerRepo(cfg.Repo)
	if err != nil {
		return RepoPermissions{}, err
	}
	baseURL, err := p.forgejoBaseURL(cfg)
	if err != nil {
		return RepoPermissions{}, err
	}
	var payload struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
		Permissions   struct {
			Admin bool `json:"admin"`
			Push  bool `json:"push"`
			Pull  bool `json:"pull"`
		} `json:"permissions"`
	}
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s", baseURL, owner, name)
	if _, err := p.doGetJSON(ctx, endpoint, "token "+p.ForgejoToken, false, &payload); err != nil {
		return RepoPermissions{}, err
	}
	return RepoPermissions{
		FullName:      payload.FullName,
		DefaultBranch: payload.DefaultBranch,
		Pull:          payload.Permissions.Pull,
		Push:          payload.Permissions.Push,
		Admin:         payload.Permissions.Admin,
	}, nil
}

func (p *HTTPForgeProber) listForgejoWebhooks(ctx context.Context, cfg linear.ProjectConfig) ([]WebhookInfo, error) {
	if strings.TrimSpace(p.ForgejoToken) == "" {
		return nil, errors.New("forgejo token is not configured (FORGEJO_TOKEN or credential forgejo-token)")
	}
	owner, name, err := splitOwnerRepo(cfg.Repo)
	if err != nil {
		return nil, err
	}
	baseURL, err := p.forgejoBaseURL(cfg)
	if err != nil {
		return nil, err
	}
	var rawHooks []struct {
		ID     int64             `json:"id"`
		Active bool              `json:"active"`
		Events []string          `json:"events"`
		Config map[string]string `json:"config"`
	}
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/hooks", baseURL, owner, name)
	status, err := p.doGetJSON(ctx, endpoint, "token "+p.ForgejoToken, false, &rawHooks)
	if err != nil {
		if status == http.StatusForbidden {
			return nil, fmt.Errorf("%w: %w", ErrWebhookScopeUnavailable, err)
		}
		return nil, err
	}
	hooks := make([]WebhookInfo, 0, len(rawHooks))
	for _, h := range rawHooks {
		hooks = append(hooks, WebhookInfo{
			ID:     h.ID,
			URL:    strings.TrimSpace(h.Config["url"]),
			Active: h.Active,
			Events: h.Events,
		})
	}
	return hooks, nil
}

func (p *HTTPForgeProber) githubBaseURL() string {
	if base := strings.TrimRight(strings.TrimSpace(p.GitHubURLOverride), "/"); base != "" {
		return base
	}
	return defaultGitHubAPIURL
}

func (p *HTTPForgeProber) getGitHubRepoPermissions(ctx context.Context, cfg linear.ProjectConfig) (RepoPermissions, error) {
	if p.GitHubTokenSource == nil {
		return RepoPermissions{}, errors.New("github auth is not configured (GITHUB_TOKEN or GitHub App credentials)")
	}
	tok, err := p.GitHubTokenSource.Token(ctx)
	if err != nil {
		return RepoPermissions{}, fmt.Errorf("mint github token: %w", err)
	}
	owner, name, err := splitOwnerRepo(cfg.Repo)
	if err != nil {
		return RepoPermissions{}, err
	}
	var payload struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
		Permissions   struct {
			Admin bool `json:"admin"`
			Push  bool `json:"push"`
			Pull  bool `json:"pull"`
		} `json:"permissions"`
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s", p.githubBaseURL(), owner, name)
	if _, err := p.doGetJSON(ctx, endpoint, "Bearer "+tok, true, &payload); err != nil {
		return RepoPermissions{}, err
	}
	return RepoPermissions{
		FullName:      payload.FullName,
		DefaultBranch: payload.DefaultBranch,
		Pull:          payload.Permissions.Pull,
		Push:          payload.Permissions.Push,
		Admin:         payload.Permissions.Admin,
	}, nil
}

func (p *HTTPForgeProber) listGitHubWebhooks(ctx context.Context, cfg linear.ProjectConfig) ([]WebhookInfo, error) {
	if p.GitHubTokenSource == nil {
		return nil, errors.New("github auth is not configured (GITHUB_TOKEN or GitHub App credentials)")
	}
	tok, err := p.GitHubTokenSource.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("mint github token: %w", err)
	}
	owner, name, err := splitOwnerRepo(cfg.Repo)
	if err != nil {
		return nil, err
	}
	var rawHooks []struct {
		ID     int64          `json:"id"`
		Active bool           `json:"active"`
		Events []string       `json:"events"`
		Config map[string]any `json:"config"`
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/hooks", p.githubBaseURL(), owner, name)
	status, err := p.doGetJSON(ctx, endpoint, "Bearer "+tok, true, &rawHooks)
	if err != nil {
		if status == http.StatusForbidden || status == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %w", ErrWebhookScopeUnavailable, err)
		}
		return nil, err
	}
	hooks := make([]WebhookInfo, 0, len(rawHooks))
	for _, h := range rawHooks {
		hookURL, _ := h.Config["url"].(string)
		hooks = append(hooks, WebhookInfo{
			ID:     h.ID,
			URL:    strings.TrimSpace(hookURL),
			Active: h.Active,
			Events: h.Events,
		})
	}
	return hooks, nil
}

func (p *HTTPForgeProber) doGetJSON(ctx context.Context, endpoint, authHeader string, isGitHub bool, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", authHeader)
	if isGitHub {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	} else {
		req.Header.Set("Accept", "application/json")
	}

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxControlPlaneRespSize))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 200 {
			snippet = snippet[:200] + "..."
		}
		return resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return resp.StatusCode, fmt.Errorf("decode JSON response: %w", err)
	}
	return resp.StatusCode, nil
}

func splitOwnerRepo(repo string) (owner, name string, err error) {
	parts := strings.Split(strings.Trim(strings.TrimSpace(repo), "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid repo %q (expected owner/name)", repo)
	}
	return parts[0], parts[1], nil
}
