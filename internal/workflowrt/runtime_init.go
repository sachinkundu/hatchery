package workflowrt

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	"go.opentelemetry.io/otel/trace"

	"hatchery/internal/forge"
	"hatchery/internal/langfuse"
	"hatchery/internal/linear"
	"hatchery/internal/models"
	"hatchery/internal/packs"
	"hatchery/internal/prompts"
)

func NewDevFlowRuntime(client *hatchet.Client, sandbox *http.Client, tracer trace.Tracer) (Runtime, error) {
	promptsDir := strings.TrimSpace(os.Getenv("HATCHERY_PROMPTS_DIR"))
	if promptsDir == "" {
		promptsDir = "prompts"
	}
	promptStore, err := prompts.NewDirRenderer(promptsDir)
	if err != nil {
		return Runtime{}, fmt.Errorf("load prompt templates from %q: %w", promptsDir, err)
	}
	packLoader, err := packs.NewLoaderFromEnv()
	if err != nil {
		return Runtime{}, fmt.Errorf("load platform packs: %w", err)
	}

	cockpitPub := NewHatchetCockpitPublisher(client)
	workerEnv, err := ResolveWorkerEnv()
	if err != nil {
		return Runtime{}, err
	}
	rt := Runtime{
		Sandbox:                HTTPSandboxRunner{Client: sandbox, TenantEnv: workerEnv, publisher: cockpitPub},
		MacOSSandbox:           HatchetMacSandboxRunner{client: client, Workers: NewMacJobWorkerRegistry()},
		Prompts:                promptStore,
		Packs:                  packLoader,
		Tracer:                 tracer,
		Cockpit:                cockpitPub,
		TrajectoryDir:          strings.TrimSpace(os.Getenv("HATCHERY_TRAJECTORY_DIR")),
		WorkerEnv:              workerEnv,
		TriggerDevFlow:         NewDevFlowTrigger(client),
		TriggerBugFlow:         NewBugFlowTrigger(client),
		TriggerEpicReconcile:   NewEpicReconcileTrigger(client),
		TriggerExploratoryFlow: NewExploratoryFlowTrigger(client),
	}
	rt.ModelsFile = resolveModelsFilePath()
	projects, err := LoadRuntimeProjectsForEnv(workerEnv)
	if err != nil {
		return Runtime{}, err
	}
	rt.Projects = projects
	rt.FeedbackHTTPClient = &http.Client{Timeout: 60 * time.Second}
	if workerEnv != linear.EnvStaging {
		rt.StagingCD = NewStagingCDClient()
	}
	if lfCfg, ok := langfuse.ConfigFromEnv(); ok {
		lfClient, lfErr := langfuse.NewClient(lfCfg)
		if lfErr != nil {
			return Runtime{}, lfErr
		}
		rt.Langfuse = lfClient
		rt.LangfuseMiner = lfClient
	}

	clientID := LoadOptionalSecret("LINEAR_CLIENT_ID", "linear-client-id")
	clientSecret := LoadOptionalSecret("LINEAR_CLIENT_SECRET", "linear-client-secret")
	if clientID == "" && clientSecret == "" {
		log.Printf("linear credentials not configured; dev-flow will log Linear updates locally")
	} else {
		linClient, err := newLinearClient(clientID, clientSecret)
		if err != nil {
			return Runtime{}, err
		}
		rt.Linear = linClient
	}

	forgeFactoryFn, repoFilesFactoryFn, err := newForgeFactories()
	if err != nil {
		return Runtime{}, err
	}
	rt.Forge = forgeFactoryFn
	rt.RepoFiles = repoFilesFactoryFn
	return rt, nil
}

func ExtractWorkflowRunID(ref *hatchet.WorkflowRunRef, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if ref == nil {
		return "", nil
	}
	return ref.RunId, nil
}

func NewDevFlowTrigger(client *hatchet.Client) DevFlowTriggerFunc {
	if client == nil {
		return nil
	}
	return func(ctx context.Context, payload linear.TriggerPayload) (string, error) {
		return ExtractWorkflowRunID(client.RunNoWait(ctx, "dev-flow", payload))
	}
}

func NewBugFlowTrigger(client *hatchet.Client) BugFlowTriggerFunc {
	if client == nil {
		return nil
	}
	return func(ctx context.Context, payload linear.TriggerPayload) (string, error) {
		return ExtractWorkflowRunID(client.RunNoWait(ctx, "bug-flow", payload))
	}
}

func NewEpicReconcileTrigger(client *hatchet.Client) EpicReconcileTriggerFunc {
	if client == nil {
		return nil
	}
	return func(ctx context.Context, payload linear.EpicReconcilePayload) (string, error) {
		return ExtractWorkflowRunID(client.RunNoWait(ctx, EpicReconcileWorkflowName, payload))
	}
}

func NewExploratoryFlowTrigger(client *hatchet.Client) ExploratoryFlowTriggerFunc {
	if client == nil {
		return nil
	}
	return func(ctx context.Context, payload ExploratoryFlowInput) (string, error) {
		return ExtractWorkflowRunID(client.RunNoWait(ctx, ExploratoryFlowWorkflowName, payload))
	}
}

func resolveModelsFilePath() string {
	if p := strings.TrimSpace(os.Getenv(models.EnvModelsFile)); p != "" {
		return p
	}
	return models.DefaultModelsFile
}

func ResolveWorkerEnv() (string, error) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("HATCHERY_ENV")))
	switch raw {
	case "", linear.EnvProd:
		return linear.EnvProd, nil
	case linear.EnvStaging:
		return linear.EnvStaging, nil
	default:
		return "", fmt.Errorf("unsupported HATCHERY_ENV %q (want %q or %q)", raw, linear.EnvProd, linear.EnvStaging)
	}
}

func LoadRuntimeProjects() (map[string]linear.ProjectConfig, error) {
	workerEnv, err := ResolveWorkerEnv()
	if err != nil {
		return nil, err
	}
	return LoadRuntimeProjectsForEnv(workerEnv)
}

func LoadRuntimeProjectsForEnv(workerEnv string) (map[string]linear.ProjectConfig, error) {
	projectsFile := strings.TrimSpace(os.Getenv("HATCHERY_PROJECTS_FILE"))
	if projectsFile == "" {
		return map[string]linear.ProjectConfig{}, nil
	}
	projects, err := linear.LoadProjectRegistry(projectsFile)
	if err != nil {
		return nil, fmt.Errorf("load project registry: %w", err)
	}
	filtered := make(map[string]linear.ProjectConfig, len(projects))
	for name, cfg := range projects {
		if cfg.EffectiveEnv() == workerEnv {
			filtered[name] = cfg
		}
	}
	log.Printf("loaded %d/%d project(s) for env=%s from HATCHERY_PROJECTS_FILE", len(filtered), len(projects), workerEnv) //nolint:gosec // logs integer counts and validated constant env
	return filtered, nil
}

func newForgeFactories() (ForgeFactory, RepoFileReaderFactory, error) {
	forgejoToken := LoadOptionalSecret("FORGEJO_TOKEN", "forgejo-token")
	forgejoURLOverride := strings.TrimSpace(os.Getenv("HATCHERY_FORGEJO_URL"))
	githubURLOverride := strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_API_URL"))
	githubTokenSource, hasGitHubAuth, err := newGitHubTokenSource(githubURLOverride)
	if err != nil {
		return nil, nil, err
	}
	forgeFactory := func(gitProvider, gitRemote string) (forge.Provider, error) {
		switch strings.ToLower(strings.TrimSpace(gitProvider)) {
		case "", "forgejo":
			return newForgejoProvider(forgejoToken, forgejoURLOverride, gitRemote)
		case "github":
			if !hasGitHubAuth {
				return nil, fmt.Errorf("github auth is not configured (GitHub App credentials github-app-id/github-installation-id/github-app-private-key or GITHUB_TOKEN)")
			}
			return forge.NewGitHubClient(forge.GitHubConfig{
				BaseURL:     githubURLOverride,
				TokenSource: githubTokenSource,
			})
		default:
			return nil, fmt.Errorf("unsupported git provider %q", gitProvider)
		}
	}
	repoFilesFactory := func(gitProvider, gitRemote string) (RepoFileReader, error) {
		switch strings.ToLower(strings.TrimSpace(gitProvider)) {
		case "", "forgejo":
			return newForgejoRepoFileReaderFromConfig(forgejoToken, forgejoURLOverride, gitRemote)
		case "github":
			if !hasGitHubAuth {
				return nil, fmt.Errorf("github auth is not configured (GitHub App credentials github-app-id/github-installation-id/github-app-private-key or GITHUB_TOKEN)")
			}
			return NewGitHubRepoFileReader(githubURLOverride, githubTokenSource, nil)
		default:
			return nil, fmt.Errorf("unsupported git provider %q", gitProvider)
		}
	}
	return forgeFactory, repoFilesFactory, nil
}

func newForgejoRepoFileReaderFromConfig(token, urlOverride, gitRemote string) (RepoFileReader, error) {
	if token == "" {
		return nil, fmt.Errorf("forgejo token is not configured (FORGEJO_TOKEN or credential forgejo-token)")
	}
	baseURL := urlOverride
	if baseURL == "" {
		var urlErr error
		baseURL, urlErr = ForgeBaseURLFromRemote(gitRemote)
		if urlErr != nil {
			return nil, urlErr
		}
	}
	return NewForgejoRepoFileReader(baseURL, token, nil)
}

func newForgejoProvider(token, urlOverride, gitRemote string) (forge.Provider, error) {
	if token == "" {
		return nil, fmt.Errorf("forgejo token is not configured (FORGEJO_TOKEN or credential forgejo-token)")
	}
	baseURL := urlOverride
	if baseURL == "" {
		var urlErr error
		baseURL, urlErr = ForgeBaseURLFromRemote(gitRemote)
		if urlErr != nil {
			return nil, urlErr
		}
	}
	return forge.NewForgejoClient(forge.ForgejoConfig{
		BaseURL: baseURL,
		Token:   token,
	})
}

func newGitHubTokenSource(baseURL string) (forge.TokenSource, bool, error) {
	appID := LoadOptionalSecret("GITHUB_APP_ID", "github-app-id")
	instID := LoadOptionalSecret("GITHUB_INSTALLATION_ID", "github-installation-id")
	privKey := LoadOptionalSecret("GITHUB_APP_PRIVATE_KEY", "github-app-private-key")
	if appID != "" || instID != "" || privKey != "" {
		ts, err := forge.NewGitHubAppTokenSource(forge.GitHubAppConfig{
			AppID:          appID,
			InstallationID: instID,
			PrivateKeyPEM:  []byte(privKey),
			BaseURL:        baseURL,
		})
		if err != nil {
			return nil, false, err
		}
		return ts, true, nil
	}
	if token := LoadOptionalSecret("GITHUB_TOKEN", "github-token"); token != "" {
		return forge.StaticTokenSource(token), true, nil
	}
	return nil, false, nil
}

func newLinearClient(clientID, clientSecret string) (*linear.Client, error) {
	tokenSource, err := linear.NewOAuthAppTokenSource(linear.OAuthAppConfig{
		ClientID:     clientID,
		ClientSecret: clientSecret,
	})
	if err != nil {
		return nil, fmt.Errorf("create linear oauth token source: %w", err)
	}
	return linear.NewClient(linear.ClientConfig{
		TokenSource: tokenSource,
	})
}

func ForgeBaseURLFromRemote(gitRemote string) (string, error) {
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
