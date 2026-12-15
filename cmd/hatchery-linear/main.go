package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/feedback"
	"hatchery/internal/forge"
	"hatchery/internal/linear"
)

const (
	defaultListenAddr    = "127.0.0.1:8100"
	defaultStagingCDSock = "/run/hatchery-cd.sock"
	shutdownTimeout      = 10 * time.Second
)

type hatchetRunClient interface {
	RunNoWait(ctx context.Context, workflowName string, input any, opts ...hatchet.RunOptFunc) (*hatchet.WorkflowRunRef, error)
	Events() hatchet.EventClient
}

type hatchetAdapter struct {
	client hatchetRunClient
}

func runRefID(ref *hatchet.WorkflowRunRef, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if ref == nil {
		return "", nil
	}
	return ref.RunId, nil
}

func (a hatchetAdapter) TriggerDevFlow(ctx context.Context, payload linear.TriggerPayload) (string, error) {
	return runRefID(a.client.RunNoWait(ctx, devFlowWorkflowName, payload))
}

func (a hatchetAdapter) TriggerBugFlow(ctx context.Context, payload linear.TriggerPayload) (string, error) {
	return runRefID(a.client.RunNoWait(ctx, bugFlowWorkflowName, payload))
}

func (a hatchetAdapter) TriggerEpicLaunch(ctx context.Context, payload linear.TriggerPayload) (string, error) {
	return runRefID(a.client.RunNoWait(ctx, epicLaunchWorkflowName, payload))
}

func (a hatchetAdapter) TriggerEpicReconcile(ctx context.Context, payload linear.EpicReconcilePayload) (string, error) {
	return runRefID(a.client.RunNoWait(ctx, epicReconcileWorkflowName, payload))
}

func (a hatchetAdapter) TriggerFeedbackFlow(ctx context.Context, payload feedback.TriggerPayload) (string, error) {
	return runRefID(a.client.RunNoWait(ctx, feedback.WorkflowName, payload))
}

func (a hatchetAdapter) TriggerCompoundRevise(ctx context.Context, payload forge.CompoundRevisePayload) (string, error) {
	return runRefID(a.client.RunNoWait(ctx, forge.CompoundReviseWorkflowName, payload))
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
	prodHatchetToken    string
	stagingHatchetToken string
	hasStaging          bool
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
	prodHatchetToken, err := loadSecret("HATCHET_CLIENT_TOKEN", "hatchet-token")
	if err != nil {
		return bridgeConfig{}, fmt.Errorf("load production hatchet token: %w", err)
	}
	stagingHatchetToken, err := loadOptionalSecret("HATCHET_STAGING_CLIENT_TOKEN", "hatchet-staging-token")
	if err != nil {
		return bridgeConfig{}, fmt.Errorf("load staging hatchet token: %w", err)
	}

	projects, projectNames, err := loadTrackedProjects()
	if err != nil {
		return bridgeConfig{}, err
	}
	hasStaging, err := validateStagingConfig(projects, stagingHatchetToken)
	if err != nil {
		return bridgeConfig{}, err
	}

	triggerStates := splitCSV(os.Getenv("HATCHERY_TRIGGER_STATES"))
	if len(triggerStates) == 0 {
		triggerStates = []string{"Ready", "Todo"}
	}
	listenAddr := strings.TrimSpace(os.Getenv("HATCHERY_LINEAR_LISTEN"))
	if listenAddr == "" {
		listenAddr = defaultListenAddr
	}
	forgeWebhookSecret, err := loadOptionalSecret("FORGEJO_WEBHOOK_SECRET", "forgejo-webhook-secret")
	if err != nil {
		return bridgeConfig{}, fmt.Errorf("load forgejo webhook secret: %w", err)
	}
	githubWebhookSecret, err := loadOptionalSecret("GITHUB_WEBHOOK_SECRET", "github-webhook-secret")
	if err != nil {
		return bridgeConfig{}, fmt.Errorf("load github webhook secret: %w", err)
	}
	return bridgeConfig{
		webhookSecret:       webhookSecret,
		forgeWebhookSecret:  forgeWebhookSecret,
		githubWebhookSecret: githubWebhookSecret,
		prodHatchetToken:    prodHatchetToken,
		stagingHatchetToken: stagingHatchetToken,
		hasStaging:          hasStaging,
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

func loadTrackedProjects() (map[string]linear.ProjectConfig, []string, error) {
	var projects map[string]linear.ProjectConfig
	if projectsFile := strings.TrimSpace(os.Getenv("HATCHERY_PROJECTS_FILE")); projectsFile != "" {
		var err error
		projects, err = linear.LoadProjectRegistry(projectsFile)
		if err != nil {
			return nil, nil, err
		}
	}
	projectNames := splitCSV(os.Getenv("HATCHERY_LINEAR_PROJECTS"))
	if len(projects) == 0 && len(projectNames) == 0 {
		return nil, nil, errors.New("HATCHERY_PROJECTS_FILE or HATCHERY_LINEAR_PROJECTS must configure at least one tracked Linear project")
	}
	if err := validateRepoEnvs(projects); err != nil {
		return nil, nil, err
	}
	return projects, projectNames, nil
}

func validateRepoEnvs(projects map[string]linear.ProjectConfig) error {
	type repoOwner struct {
		project string
		env     string
	}
	seen := make(map[string]repoOwner, len(projects))
	for _, name := range slices.Sorted(maps.Keys(projects)) {
		cfg := projects[name]
		repoKey := strings.ToLower(strings.Trim(strings.TrimSpace(cfg.Repo), "/"))
		if repoKey == "" {
			continue
		}
		env := cfg.EffectiveEnv()
		if prev, ok := seen[repoKey]; ok && prev.env != env {
			return fmt.Errorf("repository %q is mapped to conflicting envs (%s=%s, %s=%s)", repoKey, prev.project, prev.env, name, env)
		}
		seen[repoKey] = repoOwner{project: name, env: env}
	}
	return nil
}

func validateStagingConfig(projects map[string]linear.ProjectConfig, stagingToken string) (bool, error) {
	if strings.TrimSpace(stagingToken) != "" {
		return true, nil
	}
	var stagingProjects []string
	for name, cfg := range projects {
		if cfg.EffectiveEnv() == linear.EnvStaging {
			stagingProjects = append(stagingProjects, name)
		}
	}
	if len(stagingProjects) > 0 {
		slices.Sort(stagingProjects)
		return false, fmt.Errorf("staging projects %v require HATCHET_STAGING_CLIENT_TOKEN (or systemd credential hatchet-staging-token)", stagingProjects)
	}
	return false, nil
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

	prodClient, err := hatchet.NewClient(hatchet.WithToken(cfg.prodHatchetToken))
	if err != nil {
		return fmt.Errorf("create production hatchet client: %w", err)
	}

	var stagingDisp hatchetDispatcher
	if cfg.hasStaging {
		stagingClient, err := hatchet.NewClient(hatchet.WithToken(cfg.stagingHatchetToken))
		if err != nil {
			return fmt.Errorf("create staging hatchet client: %w", err)
		}
		stagingDisp = hatchetAdapter{client: stagingClient}
		log.Printf("configured staging Hatchet tenant dispatcher")
	}

	drainStateStore, prStateStore, err := initBridgeStores()
	if err != nil {
		return err
	}

	b := &bridge{
		webhookSecret:        []byte(cfg.webhookSecret),
		forgeWebhookSecret:   []byte(cfg.forgeWebhookSecret),
		githubWebhookSecret:  []byte(cfg.githubWebhookSecret),
		feedbackSecretLoader: loadFeedbackWebhookSecret,
		router: linear.RouterConfig{
			AppActorID:    actor.ID,
			TriggerStates: cfg.triggerStates,
			ProjectNames:  cfg.projectNames,
			Projects:      cfg.projects,
			TeamKeys:      cfg.teamKeys,
			DefaultRepo:   cfg.defaultRepo,
		},
		issues:            linearClient,
		dispatcher:        hatchetAdapter{client: prodClient},
		stagingDispatcher: stagingDisp,
		drain:             drainStateStore,
		prStates:          prStateStore,
		replayWindow:      linear.DefaultWebhookReplayWindow,
	}
	b.startPendingDrainFlush(ctx)
	if hasStagingCDProject(cfg.projects) {
		b.cdSyncer = newCDSyncer(os.Getenv("HATCHERY_CD_SOCK"))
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

func (b *bridge) startPendingDrainFlush(ctx context.Context) {
	if b == nil || b.drain == nil || !b.drain.hasPendingUnlockedFlush() {
		return
	}
	go func() {
		flushCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		_, _ = b.releaseAndFlushDrain(flushCtx)
	}()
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

func loadOptionalSecret(envKey, credName string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v, nil
	}
	credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY"))
	if credDir != "" && credName != "" {
		path := filepath.Join(credDir, credName)
		data, err := os.ReadFile(path) //nolint:gosec // path is systemd CREDENTIALS_DIRECTORY + fixed credential name
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", nil
			}
			return "", fmt.Errorf("read credential %s: %w", credName, err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return "", nil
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

func hasStagingCDProject(projects map[string]linear.ProjectConfig) bool {
	for _, cfg := range projects {
		if cfg.StagingCD {
			return true
		}
	}
	return false
}

func newCDSyncer(sockPath string) func(ctx context.Context) {
	sock := strings.TrimSpace(sockPath)
	if sock == "" {
		sock = defaultStagingCDSock
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "unix", sock)
			},
		},
	}
	return func(ctx context.Context) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://cd/sync-main", http.NoBody)
		if err != nil {
			log.Printf("staging CD sync-main request failed: %v", err)
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			log.Printf("staging CD sync-main nudge failed: %v", err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode != http.StatusOK {
			log.Printf("staging CD sync-main returned HTTP %d", resp.StatusCode)
		}
	}
}
