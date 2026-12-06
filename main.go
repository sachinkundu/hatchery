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
	devFlow := registerDevFlow(client, devFlowRT)
	worker, err := client.NewWorker("software-factory-worker", hatchet.WithWorkflows(workspace, devFlow))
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
	rt := devFlowRuntime{
		sandbox:      httpSandboxRunner{client: sandbox},
		macosSandbox: hatchetMacSandboxRunner{client: client},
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

	forgejoToken := loadOptionalSecret("FORGEJO_TOKEN", "forgejo-token")
	forgejoURLOverride := strings.TrimSpace(os.Getenv("HATCHERY_FORGEJO_URL"))
	githubToken := loadOptionalSecret("GITHUB_TOKEN", "github-token")
	githubURLOverride := strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_API_URL"))
	rt.forge = func(gitProvider, gitRemote string) (forge.Provider, error) {
		switch strings.ToLower(strings.TrimSpace(gitProvider)) {
		case "", "forgejo":
			if forgejoToken == "" {
				return nil, fmt.Errorf("forgejo token is not configured (FORGEJO_TOKEN or credential forgejo-token)")
			}
			baseURL := forgejoURLOverride
			if baseURL == "" {
				var urlErr error
				baseURL, urlErr = forgeBaseURLFromRemote(gitRemote)
				if urlErr != nil {
					return nil, urlErr
				}
			}
			return forge.NewForgejoClient(forge.ForgejoConfig{
				BaseURL: baseURL,
				Token:   forgejoToken,
			})
		case "github":
			if githubToken == "" {
				return nil, fmt.Errorf("github token is not configured (GITHUB_TOKEN or credential github-token)")
			}
			return forge.NewGitHubClient(forge.GitHubConfig{
				BaseURL: githubURLOverride,
				Token:   githubToken,
			})
		default:
			return nil, fmt.Errorf("unsupported git provider %q", gitProvider)
		}
	}
	return rt, nil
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
