package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
)

const (
	defaultListenAddr = "127.0.0.1:8100"
	shutdownTimeout   = 10 * time.Second
)

type hatchetAdapter struct {
	client *hatchet.Client
}

func (a hatchetAdapter) TriggerDevFlow(ctx context.Context, payload linear.TriggerPayload) (string, error) {
	ref, err := a.client.RunNoWait(ctx, devFlowWorkflowName, payload)
	if err != nil {
		return "", err
	}
	if ref == nil {
		return "", nil
	}
	return ref.RunId, nil
}

func (a hatchetAdapter) TriggerBugFlow(ctx context.Context, payload linear.TriggerPayload) (string, error) {
	ref, err := a.client.RunNoWait(ctx, bugFlowWorkflowName, payload)
	if err != nil {
		return "", err
	}
	if ref == nil {
		return "", nil
	}
	return ref.RunId, nil
}

func (a hatchetAdapter) PushHumanResponse(ctx context.Context, payload linear.HumanResponsePayload) error {
	return a.client.Events().Push(ctx, humanEventKey, payload)
}

func (a hatchetAdapter) PushForgePREvent(ctx context.Context, payload forge.PRWebhookEvent) error {
	return a.client.Events().Push(ctx, forge.PREventKey, payload)
}

func (a hatchetAdapter) PushForgeCIEvent(ctx context.Context, payload forge.CIWebhookEvent) error {
	return a.client.Events().Push(ctx, forge.CIStatusEventKey, payload)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx)
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

type bridgeConfig struct {
	webhookSecret       string
	forgeWebhookSecret  string
	githubWebhookSecret string
	clientID            string
	clientSecret        string
	listenAddr          string
	triggerStates       []string
	projectNames        []string
	projects            map[string]linear.ProjectConfig
	teamKeys            []string
	defaultRepo         string
}

func loadBridgeConfig() (bridgeConfig, error) {
	webhookSecret, err := loadSecret("LINEAR_WEBHOOK_SECRET", "linear-webhook-secret")
	if err != nil {
		return bridgeConfig{}, fmt.Errorf("load linear webhook secret: %w", err)
	}
	clientID, err := loadSecret("LINEAR_CLIENT_ID", "linear-client-id")
	if err != nil {
		return bridgeConfig{}, fmt.Errorf("load linear oauth client id: %w", err)
	}
	clientSecret, err := loadSecret("LINEAR_CLIENT_SECRET", "linear-client-secret")
	if err != nil {
		return bridgeConfig{}, fmt.Errorf("load linear oauth client secret: %w", err)
	}

	var projects map[string]linear.ProjectConfig
	if projectsFile := strings.TrimSpace(os.Getenv("HATCHERY_PROJECTS_FILE")); projectsFile != "" {
		projects, err = linear.LoadProjectRegistry(projectsFile)
		if err != nil {
			return bridgeConfig{}, err
		}
	}
	projectNames := splitCSV(os.Getenv("HATCHERY_LINEAR_PROJECTS"))
	if len(projects) == 0 && len(projectNames) == 0 {
		return bridgeConfig{}, errors.New("HATCHERY_PROJECTS_FILE or HATCHERY_LINEAR_PROJECTS must configure at least one tracked Linear project")
	}
	triggerStates := splitCSV(os.Getenv("HATCHERY_TRIGGER_STATES"))
	if len(triggerStates) == 0 {
		triggerStates = []string{"Ready", "Todo"}
	}
	listenAddr := strings.TrimSpace(os.Getenv("HATCHERY_LINEAR_LISTEN"))
	if listenAddr == "" {
		listenAddr = defaultListenAddr
	}
	forgeWebhookSecret, _ := loadSecret("FORGEJO_WEBHOOK_SECRET", "forgejo-webhook-secret")
	githubWebhookSecret, _ := loadSecret("GITHUB_WEBHOOK_SECRET", "github-webhook-secret")
	return bridgeConfig{
		webhookSecret:       webhookSecret,
		forgeWebhookSecret:  forgeWebhookSecret,
		githubWebhookSecret: githubWebhookSecret,
		clientID:            clientID,
		clientSecret:        clientSecret,
		listenAddr:          listenAddr,
		triggerStates:       triggerStates,
		projectNames:        projectNames,
		projects:            projects,
		teamKeys:            splitCSV(os.Getenv("HATCHERY_LINEAR_TEAMS")),
		defaultRepo:         strings.TrimSpace(os.Getenv("HATCHERY_DEFAULT_REPO")),
	}, nil
}

func run(ctx context.Context) error {
	cfg, err := loadBridgeConfig()
	if err != nil {
		return err
	}

	tokenSource, err := linear.NewOAuthAppTokenSource(linear.OAuthAppConfig{
		ClientID:     cfg.clientID,
		ClientSecret: cfg.clientSecret,
	})
	if err != nil {
		return err
	}
	linearClient, err := linear.NewClient(linear.ClientConfig{
		TokenSource: tokenSource,
	})
	if err != nil {
		return err
	}

	actor, err := linearClient.Viewer(ctx)
	if err != nil {
		return fmt.Errorf("resolve linear oauth app identity: %w", err)
	}
	log.Printf("authenticated with Linear as app actor %q (%s)", actor.Name, actor.ID)

	hatchetClient, err := hatchet.NewClient()
	if err != nil {
		return fmt.Errorf("create hatchet client: %w", err)
	}

	b := &bridge{
		webhookSecret:       []byte(cfg.webhookSecret),
		forgeWebhookSecret:  []byte(cfg.forgeWebhookSecret),
		githubWebhookSecret: []byte(cfg.githubWebhookSecret),
		router: linear.RouterConfig{
			AppActorID:    actor.ID,
			TriggerStates: cfg.triggerStates,
			ProjectNames:  cfg.projectNames,
			Projects:      cfg.projects,
			TeamKeys:      cfg.teamKeys,
			DefaultRepo:   cfg.defaultRepo,
		},
		issues:       linearClient,
		dispatcher:   hatchetAdapter{client: hatchetClient},
		replayWindow: linear.DefaultWebhookReplayWindow,
	}

	srv := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           b.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("hatchery-linear listening on %q", cfg.listenAddr)
		if serveErr := srv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case serveErr := <-errCh:
		return serveErr
	}
}

func loadSecret(envKey, credName string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v, nil
	}
	credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY"))
	if credDir != "" && credName != "" {
		path := filepath.Join(credDir, credName)
		data, err := os.ReadFile(path) //nolint:gosec // path is systemd CREDENTIALS_DIRECTORY + fixed credential name
		if err != nil {
			return "", fmt.Errorf("read credential %s: %w", credName, err)
		}
		if v := strings.TrimSpace(string(data)); v != "" {
			return v, nil
		}
	}
	return "", fmt.Errorf("missing %s (and systemd credential %s)", envKey, credName)
}

func splitCSV(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
