package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/langfuse"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/otel"
	"hatchery/internal/prompts"
	"hatchery/internal/trajectory"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	"go.opentelemetry.io/otel/trace"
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
	devFlowRT, err := newDevFlowRuntime(client, sandbox, instrumentor.TracerProvider().Tracer("hatchery"))
	if err != nil {
		return fmt.Errorf("initialize dev-flow runtime: %w", err)
	}

	workerEnv := devFlowRT.effectiveWorkerEnv()
	upsertTenantRateLimits(client.RateLimits(), workerEnv)

	maxRuns := sandboxMaxRunsForEnv(workerEnv)
	strategy := hatchet.GroupRoundRobin
	sandboxConcurrency := hatchet.WithConcurrency(&hatchet.Concurrency{
		Expression:    "'firecracker'",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	})

	workspace := client.NewStandaloneTask("sandbox-job", func(ctx hatchet.Context, input workspaceInput) (microvm.Result, error) {
		return runStandaloneSandboxJob(ctx, sandbox, devFlowRT, input)
	}, hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit),
		hatchet.WithMaxReassignmentsAllowed(3), sandboxConcurrency,
	)

	slots, durableSlots := workerSlotSizing(workerEnv)
	workflows := append([]hatchet.WorkflowBase{workspace}, registerDevFlowWorkflows(client, devFlowRT)...)
	worker, err := client.NewWorker(
		"software-factory-worker",
		hatchet.WithWorkflows(workflows...),
		hatchet.WithSlots(slots),
		hatchet.WithDurableSlots(durableSlots),
	)
	if err != nil {
		return fmt.Errorf("create Hatchet worker: %w", err)
	}
	worker.Use(instrumentor.Middleware())
	if err := startMacCloudScaler(ctx, client); err != nil {
		return fmt.Errorf("start mac cloud failover scaler: %w", err)
	}
	if err := worker.StartBlocking(ctx); err != nil {
		return fmt.Errorf("run Hatchet worker: %w", err)
	}
	return nil
}

func runStandaloneSandboxJob(
	ctx hatchet.Context,
	sandbox *http.Client,
	rt devFlowRuntime,
	input workspaceInput,
) (microvm.Result, error) {
	req := microvm.Request{
		Command:     input.Command,
		Bundle:      input.Bundle,
		ResumeFrom:  input.ResumeFrom,
		Image:       input.Image,
		Model:       input.Model,
		Credentials: input.Credentials,
	}
	startTime := time.Now().UTC()
	var (
		res microvm.Result
		err error
	)
	cycle := input.Cycle
	if cycle == 0 {
		cycle = 1
	}
	var stream *sandboxStreamContext
	if rt.cockpit != nil {
		cfg, cfgErr := rt.loadModelsConfig()
		if cfgErr != nil {
			cfg = models.DefaultConfig()
		}
		stageName := strings.TrimSpace(input.Stage)
		stream = &sandboxStreamContext{
			accumulator: trajectory.NewStreamAccumulator("/work/workspace"),
			publisher:   rt.cockpit,
			runID:       safeWorkflowRunID(ctx, input.ParentRunID),
			issueID:     strings.TrimSpace(input.IssueID),
			repo:        strings.TrimSpace(input.Repo),
			phase:       strings.TrimSpace(input.Phase),
			stepID:      stageName,
			stepTitle:   stepTitleForStage(stageName),
			model:       strings.TrimSpace(input.Model),
			modelsCfg:   cfg,
			slot:        sandboxSlotLinuxVM,
		}
	}
	if input.Stage != "" || input.Cycle != 0 {
		res, err = executeSandboxStepWithStream(ctx, sandbox, input.Stage, cycle, req, stream)
	} else {
		res, err = executeSandboxWithIDAndStream(ctx, sandbox, ctx.WorkflowRunId(), req, stream)
	}
	endTime := time.Now().UTC()

	if slices.Contains(input.Credentials, microvm.CredentialAgy) ||
		slices.Contains(input.Credentials, microvm.CredentialMelious) {
		recordStandaloneSandboxTelemetry(ctx, rt, input, cycle, startTime, endTime, res, err)
	}
	return res, err
}

func looksLikeAgentTrajectoryStream(stdout string) bool {
	if strings.Contains(stdout, `"event":"init"`) || strings.Contains(stdout, `"event":"step_update"`) {
		return true
	}
	return strings.Contains(stdout, `"sessionID"`) && strings.Contains(stdout, `"type"`)
}

func recordStandaloneSandboxTelemetry(
	ctx hatchet.Context,
	rt devFlowRuntime,
	input workspaceInput,
	cycle int,
	startTime, endTime time.Time,
	res microvm.Result,
	runErr error,
) {
	stdout, _ := readFullStepLogs(ctx, rt.sandbox, res)
	if strings.TrimSpace(stdout) == "" {
		return
	}
	parsed, parseErr := parseAgyOutput(stdout)
	if parseErr != nil && !looksLikeAgentTrajectoryStream(stdout) {
		return
	}
	stage := strings.TrimSpace(input.Stage)
	if stage == "" {
		stage = "sandbox-job"
	}
	runner := models.RunnerAgy
	if slices.Contains(input.Credentials, microvm.CredentialMelious) && !slices.Contains(input.Credentials, microvm.CredentialAgy) {
		runner = models.RunnerOpenCode
	}
	recordAgyAttemptTelemetry(ctx, rt, agyTelemetryEvent{
		Spec: agyStepSpec{
			Stage:        stage,
			Cycle:        cycle,
			Model:        input.Model,
			Prompt:       input.Command,
			PromptSHA256: sha256Hex(input.Command),
		},
		Runner:     runner,
		Attempt:    0,
		StartTime:  startTime,
		EndTime:    endTime,
		Result:     res,
		Stdout:     stdout,
		Parsed:     parsed,
		AttemptErr: runErr,
	})
}

func newDevFlowRuntime(client *hatchet.Client, sandbox *http.Client, tracer trace.Tracer) (devFlowRuntime, error) {
	promptsDir := strings.TrimSpace(os.Getenv("HATCHERY_PROMPTS_DIR"))
	if promptsDir == "" {
		promptsDir = "prompts"
	}
	promptStore, err := prompts.NewDirRenderer(promptsDir)
	if err != nil {
		return devFlowRuntime{}, fmt.Errorf("load prompt templates from %q: %w", promptsDir, err)
	}

	cockpitPub := newHatchetCockpitPublisher(client)
	workerEnv, err := resolveWorkerEnv()
	if err != nil {
		return devFlowRuntime{}, err
	}
	rt := devFlowRuntime{
		sandbox:                httpSandboxRunner{client: sandbox, tenantEnv: workerEnv, publisher: cockpitPub},
		macosSandbox:           hatchetMacSandboxRunner{client: client, workers: newMacJobWorkerRegistry()},
		prompts:                promptStore,
		tracer:                 tracer,
		cockpit:                cockpitPub,
		evalGate:               runLocalHarborCompare,
		trajectoryDir:          strings.TrimSpace(os.Getenv("HATCHERY_TRAJECTORY_DIR")),
		workerEnv:              workerEnv,
		triggerDevFlow:         newDevFlowTrigger(client),
		triggerBugFlow:         newBugFlowTrigger(client),
		triggerEpicReconcile:   newEpicReconcileTrigger(client),
		triggerExploratoryFlow: newExploratoryFlowTrigger(client),
	}
	rt.modelsFile = resolveModelsFilePath()
	projects, err := loadRuntimeProjectsForEnv(workerEnv)
	if err != nil {
		return devFlowRuntime{}, err
	}
	rt.projects = projects
	rt.feedbackHTTPClient = &http.Client{Timeout: 60 * time.Second}
	rt.feedbackSources = buildRuntimeFeedbackSources(projects, rt.feedbackHTTPClient)
	if workerEnv != linear.EnvStaging {
		rt.stagingCD = newStagingCDClient()
	}
	if lfCfg, ok := langfuse.ConfigFromEnv(); ok {
		lfClient, lfErr := langfuse.NewClient(lfCfg)
		if lfErr != nil {
			return devFlowRuntime{}, lfErr
		}
		rt.langfuse = lfClient
		rt.langfuseMiner = lfClient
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

func extractWorkflowRunID(ref *hatchet.WorkflowRunRef, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if ref == nil {
		return "", nil
	}
	return ref.RunId, nil
}

func newDevFlowTrigger(client *hatchet.Client) devFlowTriggerFunc {
	if client == nil {
		return nil
	}
	return func(ctx context.Context, payload linear.TriggerPayload) (string, error) {
		return extractWorkflowRunID(client.RunNoWait(ctx, "dev-flow", payload))
	}
}

func newBugFlowTrigger(client *hatchet.Client) bugFlowTriggerFunc {
	if client == nil {
		return nil
	}
	return func(ctx context.Context, payload linear.TriggerPayload) (string, error) {
		return extractWorkflowRunID(client.RunNoWait(ctx, "bug-flow", payload))
	}
}

func newEpicReconcileTrigger(client *hatchet.Client) epicReconcileTriggerFunc {
	if client == nil {
		return nil
	}
	return func(ctx context.Context, payload linear.EpicReconcilePayload) (string, error) {
		return extractWorkflowRunID(client.RunNoWait(ctx, epicReconcileWorkflowName, payload))
	}
}

func newExploratoryFlowTrigger(client *hatchet.Client) exploratoryFlowTriggerFunc {
	if client == nil {
		return nil
	}
	return func(ctx context.Context, payload exploratoryFlowInput) (string, error) {
		return extractWorkflowRunID(client.RunNoWait(ctx, exploratoryFlowWorkflowName, payload))
	}
}

func resolveModelsFilePath() string {
	if p := strings.TrimSpace(os.Getenv(models.EnvModelsFile)); p != "" {
		return p
	}
	return models.DefaultModelsFile
}

func resolveWorkerEnv() (string, error) {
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

func loadRuntimeProjects() (map[string]linear.ProjectConfig, error) {
	workerEnv, err := resolveWorkerEnv()
	if err != nil {
		return nil, err
	}
	return loadRuntimeProjectsForEnv(workerEnv)
}

func loadRuntimeProjectsForEnv(workerEnv string) (map[string]linear.ProjectConfig, error) {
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
