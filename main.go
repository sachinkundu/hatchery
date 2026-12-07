package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/otel"
	"hatchery/internal/prompts"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := runWorker(ctx)
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

func runWorker(ctx context.Context) error {
	client, err := hatchet.NewClient()
	if err != nil {
		return fmt.Errorf("create Hatchet client: %w", err)
	}

	instrumentor, err := otel.NewInstrumentor(ctx, "hatchery", "homedesktop")
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := instrumentor.Shutdown(flushCtx); err != nil {
			log.Printf("flush Hatchet traces: %v", err)
		}
	}()

	sandbox := newSandboxClient()
	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	sandboxConcurrency := hatchet.WithConcurrency(&hatchet.Concurrency{
		Expression:    "'firecracker'",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	})

	workspace := client.NewStandaloneTask("sandbox-job", func(ctx hatchet.Context, input workspaceInput) (microvm.Result, error) {
		req := microvm.Request{
			Command:     input.Command,
			Bundle:      input.Bundle,
			ResumeFrom:  input.ResumeFrom,
			Model:       input.Model,
			Credentials: input.Credentials,
		}
		if input.Stage != "" || input.Cycle != 0 {
			cycle := input.Cycle
			if cycle == 0 {
				cycle = 1
			}
			return executeSandboxStep(ctx, sandbox, input.Stage, cycle, req)
		}
		return executeSandbox(ctx, sandbox, req)
	}, hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit),
		hatchet.WithMaxReassignmentsAllowed(3), sandboxConcurrency,
	)

	devFlowRT, err := newDevFlowRuntime(client, sandbox)
	if err != nil {
		return fmt.Errorf("initialize dev-flow runtime: %w", err)
	}
	workflows := append([]hatchet.WorkflowBase{workspace}, registerDevFlowWorkflows(client, devFlowRT)...)
	worker, err := client.NewWorker(
		"software-factory-worker",
		hatchet.WithWorkflows(workflows...),
		hatchet.WithSlots(64),
		hatchet.WithDurableSlots(64),
	)
	if err != nil {
		return fmt.Errorf("create Hatchet worker: %w", err)
	}
	worker.Use(instrumentor.Middleware())
	if err := worker.StartBlocking(ctx); err != nil {
		return fmt.Errorf("run Hatchet worker: %w", err)
	}
	return nil
}

func newDevFlowRuntime(client *hatchet.Client, sandbox *http.Client) (devFlowRuntime, error) {
	promptsDir := strings.TrimSpace(os.Getenv("HATCHERY_PROMPTS_DIR"))
	if promptsDir == "" {
		promptsDir = "prompts"
	}
	promptStore, err := prompts.NewDirRenderer(promptsDir)
	if err != nil {
		return devFlowRuntime{}, fmt.Errorf("load prompt templates from %q: %w", promptsDir, err)
	}

	rt := devFlowRuntime{
		sandbox:      httpSandboxRunner{client: sandbox},
		macosSandbox: hatchetMacSandboxRunner{client: client},
		prompts:      promptStore,
		subflows:     hatchetSubflowRunner{client: client},
	}

	clientID := loadOptionalSecret("LINEAR_CLIENT_ID", "linear-client-id")
	clientSecret := loadOptionalSecret("LINEAR_CLIENT_SECRET", "linear-client-secret")
	if clientID == "" && clientSecret == "" {
		log.Printf("linear credentials not configured; dev-flow will log Linear updates locally")
	} else {
		linClient, err := newLinearClient(clientID, clientSecret)
		if err != nil {
			return devFlowRuntime{}, err
		}
		rt.linear = linClient
	}

	forgeFactoryFn, err := newForgeFactory()
	if err != nil {
		return devFlowRuntime{}, err
	}
	rt.forge = forgeFactoryFn
	return rt, nil
}

func newForgeFactory() (forgeFactory, error) {
	forgejoToken := loadOptionalSecret("FORGEJO_TOKEN", "forgejo-token")
	forgejoURLOverride := strings.TrimSpace(os.Getenv("HATCHERY_FORGEJO_URL"))
	githubURLOverride := strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_API_URL"))
	githubTokenSource, hasGitHubAuth, err := newGitHubTokenSource(githubURLOverride)
	if err != nil {
		return nil, err
	}
	return func(gitProvider, gitRemote string) (forge.Provider, error) {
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
	}, nil
}

func newForgejoProvider(token, urlOverride, gitRemote string) (forge.Provider, error) {
	if token == "" {
		return nil, fmt.Errorf("forgejo token is not configured (FORGEJO_TOKEN or credential forgejo-token)")
	}
	baseURL := urlOverride
	if baseURL == "" {
		var urlErr error
		baseURL, urlErr = forgeBaseURLFromRemote(gitRemote)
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
	appID := loadOptionalSecret("GITHUB_APP_ID", "github-app-id")
	instID := loadOptionalSecret("GITHUB_INSTALLATION_ID", "github-installation-id")
	privKey := loadOptionalSecret("GITHUB_APP_PRIVATE_KEY", "github-app-private-key")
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
	if token := loadOptionalSecret("GITHUB_TOKEN", "github-token"); token != "" {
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

func loadOptionalSecret(envKey, credName string) string {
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
