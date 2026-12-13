//go:build darwin

package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/cockpit"
	"hatchery/internal/executil"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/otel"
	"hatchery/internal/trajectory"
)

const (
	workerName              = "software-factory-worker-ios"
	workerTierLocal         = "local"
	workerTierCloud         = "cloud"
	defaultServerURL        = "https://homedesktop.tailde98db.ts.net:8450"
	defaultGRPCHostPort     = "homedesktop.tailde98db.ts.net:8451"
	defaultTLSStrategy      = "tls"
	defaultProfile          = "default"
	iosScheduleTimeout      = 48 * time.Hour
	iosExecutionTimeout     = 2*time.Hour + 10*time.Minute
	defaultCommandLimit     = 2 * time.Hour
	macStreamPublishTimeout = 3 * time.Second
	macStreamHeartbeatTick  = 2 * time.Second
	macStreamQueueBuffer    = 128
	macStreamSlotName       = "macos_ios"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := runWorker(ctx)
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

func configureHatchetEnv() error {
	if os.Getenv("HATCHET_CLIENT_SERVER_URL") == "" {
		_ = os.Setenv("HATCHET_CLIENT_SERVER_URL", defaultServerURL)
	}
	if os.Getenv("HATCHET_CLIENT_HOST_PORT") == "" {
		_ = os.Setenv("HATCHET_CLIENT_HOST_PORT", defaultGRPCHostPort)
	}
	if os.Getenv("HATCHET_CLIENT_TLS_STRATEGY") == "" {
		_ = os.Setenv("HATCHET_CLIENT_TLS_STRATEGY", defaultTLSStrategy)
	}
	if os.Getenv("HATCHET_CLIENT_TOKEN") != "" {
		return nil
	}
	profile := os.Getenv("HATCHET_PROFILE")
	if profile == "" {
		profile = defaultProfile
	}
	account := "profiles.yaml:" + strings.ToLower(profile)
	out, err := exec.Command("/usr/bin/security", "find-generic-password", "-s", "hatchet", "-a", account, "-w").Output() //nolint:gosec // fixed /usr/bin/security binary reading configured keychain account
	if err != nil {
		return fmt.Errorf("load Hatchet token from macOS Keychain (service=hatchet account=%s): %w", account, err)
	}
	token, err := decodeKeychainToken(string(out))
	if err != nil {
		return fmt.Errorf("decode Hatchet token from macOS Keychain for %s: %w", account, err)
	}
	return os.Setenv("HATCHET_CLIENT_TOKEN", token)
}

func decodeKeychainToken(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if token == "" {
		return "", errors.New("empty token")
	}
	// macOS `security -w` prints hex when the keychain item contains non-ASCII or long binary data.
	if !strings.Contains(token, ".") && !strings.HasPrefix(token, "go-keyring-base64:") && len(token)%2 == 0 {
		if decoded, err := hex.DecodeString(token); err == nil {
			token = strings.TrimSpace(string(decoded))
		}
	}
	// zalando/go-keyring encodes some values with a "go-keyring-base64:" prefix.
	if b64, ok := strings.CutPrefix(token, "go-keyring-base64:"); ok {
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return "", fmt.Errorf("base64 decode: %w", err)
		}
		token = strings.TrimSpace(string(decoded))
	}
	if strings.Count(token, ".") != 2 {
		return "", errors.New("decoded value is not a JWT")
	}
	return token, nil
}

func resolveWorkerIdentity() (tier, workerID string, err error) {
	rawTier := strings.ToLower(strings.TrimSpace(os.Getenv("HATCHERY_IOS_WORKER_TIER")))
	switch rawTier {
	case "", workerTierLocal:
		tier = workerTierLocal
	case workerTierCloud:
		tier = workerTierCloud
	default:
		return "", "", fmt.Errorf("unsupported HATCHERY_IOS_WORKER_TIER %q (want %q or %q)", rawTier, workerTierLocal, workerTierCloud)
	}
	if customID := strings.TrimSpace(os.Getenv("HATCHERY_IOS_WORKER_ID")); customID != "" {
		return tier, customID, nil
	}
	host, hostErr := os.Hostname()
	if hostErr != nil {
		host = ""
	}
	sanitizedHost := sanitizeWorkerHost(host)
	return tier, fmt.Sprintf("%s-%s", tier, sanitizedHost), nil
}

func sanitizeWorkerHost(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range trimmed {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		case r == '.' || r == ' ':
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "mac"
	}
	return out
}

func resolveMaxConcurrentRuns() (int32, error) {
	raw := strings.TrimSpace(os.Getenv("HATCHERY_IOS_MAX_CONCURRENT_RUNS"))
	if raw == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 8 {
		return 0, fmt.Errorf("invalid HATCHERY_IOS_MAX_CONCURRENT_RUNS %q (want integer in 1..8)", raw)
	}
	return int32(n), nil //nolint:gosec // n verified in 1..8 above
}

func runWorker(ctx context.Context) error {
	if err := configureHatchetEnv(); err != nil {
		return err
	}
	tier, workerID, err := resolveWorkerIdentity()
	if err != nil {
		return err
	}
	maxRuns, err := resolveMaxConcurrentRuns()
	if err != nil {
		return err
	}

	client, err := hatchet.NewClient()
	if err != nil {
		return fmt.Errorf("create Hatchet client: %w", err)
	}

	instrumentor, err := otel.NewInstrumentor(ctx, "hatchery-ios", "mac")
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

	strategy := hatchet.GroupRoundRobin
	iosConcurrency := hatchet.WithConcurrency(&hatchet.Concurrency{
		Expression:    "'macos-ios'",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	})

	streamPub := newHatchetMacStreamPublisher(client)
	rawStreams := newHatchetRawStreamTransport(client)
	sandbox := client.NewStandaloneTask("ios-sandbox-job", func(ctx hatchet.Context, input microvm.StepInput) (microvm.Result, error) {
		if err := validateStepInput(input); err != nil {
			return microvm.Result{}, err
		}
		return runIOSCommand(ctx, input, streamPub, rawStreams, workerID, tier)
	}, hatchet.WithScheduleTimeout(iosScheduleTimeout),
		hatchet.WithExecutionTimeout(iosExecutionTimeout),
		iosConcurrency,
	)

	readLog := client.NewStandaloneTask("ios-read-log", func(_ hatchet.Context, input microvm.LogReadInput) (microvm.LogReadResult, error) {
		base, err := jobsBaseDir()
		if err != nil {
			return microvm.LogReadResult{}, err
		}
		return readJobLog(base, input)
	}, hatchet.WithScheduleTimeout(5*time.Minute),
		hatchet.WithExecutionTimeout(30*time.Second),
	)

	worker, err := client.NewWorker(
		workerName,
		hatchet.WithWorkflows(sandbox, readLog),
		hatchet.WithLabels(map[string]any{
			"tier":      tier,
			"worker_id": workerID,
		}),
	)
	if err != nil {
		return fmt.Errorf("create Hatchet worker: %w", err)
	}
	worker.Use(instrumentor.Middleware())
	log.Printf("starting %s (tier=%s worker_id=%s max_runs=%d) against %q", workerName, tier, workerID, maxRuns, os.Getenv("HATCHET_CLIENT_SERVER_URL")) //nolint:gosec // quoted server URL and validated worker metadata
	if err := worker.StartBlocking(ctx); err != nil {
		return fmt.Errorf("run Hatchet worker: %w", err)
	}
	return nil
}

func detectXcodeVersion(env []string) string {
	cmd := exec.Command("/usr/bin/xcodebuild", "-version")
	if len(env) > 0 {
		cmd.Env = env
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.Join(lines, " / ")
}

func runIOSCommand(
	ctx hatchet.Context,
	input microvm.StepInput,
	pub macStreamPublisher,
	rawStreams microvm.StreamTransport,
	workerID, workerTier string,
) (microvm.Result, error) {
	base, err := jobsBaseDir()
	if err != nil {
		return microvm.Result{}, err
	}
	jobID := ctx.WorkflowRunId()
	jobDir := filepath.Join(base, jobID)
	emitMacStageHeartbeat(ctx, pub, input, "Preparing workspace", trajectory.ActionKindStageCommand)
	workDir, err := prepareStepWorkspace(ctx, base, jobID, input)
	if err != nil {
		return microvm.Result{}, err
	}
	if err := materializeMacStreamBundles(ctx, rawStreams, workDir, input.StreamBundles); err != nil {
		return microvm.Result{}, err
	}
	cacheDir, err := prepareCacheDir(input.CacheKey)
	if err != nil {
		return microvm.Result{}, err
	}
	runtimeDir, err := os.MkdirTemp("", "hatchery-ios-run-*")
	if err != nil {
		return microvm.Result{}, fmt.Errorf("create ephemeral runtime dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(runtimeDir) }()

	env, redact, err := prepareJobEnv(input, cacheDir, runtimeDir)
	if err != nil {
		return microvm.Result{}, err
	}
	stage := strings.TrimSpace(input.Stage)
	if stage == "" {
		stage = "run"
	}
	ctx.Log(fmt.Sprintf("Running macOS/iOS job %s (stage=%s worker=%s tier=%s) in %s (artifacts at %s)", jobID, stage, workerID, workerTier, workDir, jobDir))
	return executeMacCommand(ctx, macExecSpec{
		JobID:                jobID,
		JobDir:               jobDir,
		WorkDir:              workDir,
		Stage:                stage,
		Command:              input.Command,
		Env:                  env,
		Redact:               redact,
		StreamRunID:          resolveMacStreamRunID(ctx, input),
		IssueID:              strings.TrimSpace(input.IssueID),
		Repo:                 strings.TrimSpace(input.Repo),
		Phase:                strings.TrimSpace(input.Phase),
		Model:                strings.TrimSpace(input.Model),
		WorkerID:             workerID,
		WorkerTier:           workerTier,
		Publisher:            pub,
		LogPublisher:         rawStreams,
		StreamBundlesApplied: len(input.StreamBundles) > 0,
	})
}

func validateWorkingDir(dir string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(dir)
	if !filepath.IsAbs(clean) {
		return "", errors.New("working_dir must be an absolute path")
	}
	rel, err := filepath.Rel(home, clean)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("working_dir must be inside %s", home)
	}
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("working_dir does not exist or is not a directory: %s", clean)
	}
	return clean, nil
}

type macExecSpec struct {
	JobID                string
	JobDir               string
	WorkDir              string
	Stage                string
	Command              string
	Env                  []string
	Redact               []string
	StreamRunID          string
	IssueID              string
	Repo                 string
	Phase                string
	Model                string
	WorkerID             string
	WorkerTier           string
	Publisher            macStreamPublisher
	LogPublisher         microvm.StreamPublisher
	StreamBundlesApplied bool
}

func executeMacCommand(ctx hatchet.Context, spec macExecSpec) (microvm.Result, error) {
	createdAt := time.Now().UTC()
	runCtx, cancel := context.WithTimeout(ctx, defaultCommandLimit)
	defer cancel()

	stdoutFile, err := os.OpenFile(filepath.Join(spec.JobDir, "stdout.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return microvm.Result{}, err
	}
	defer func() { _ = stdoutFile.Close() }()

	stderrFile, err := os.OpenFile(filepath.Join(spec.JobDir, "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return microvm.Result{}, err
	}
	defer func() { _ = stderrFile.Close() }()

	outCapture := executil.NewBoundedLogWriter(stdoutFile, microvm.MacMaxLogBytes, microvm.PreviewBytes, spec.Redact)
	errCapture := executil.NewBoundedLogWriter(stderrFile, microvm.MacMaxLogBytes, microvm.PreviewBytes, spec.Redact)

	tap := startMacLiveStreamTap(runCtx, ctx, spec)
	if tap != nil {
		outCapture.SetLineObserver(tap.ObserveLine)
	}

	cmd := exec.CommandContext(runCtx, "/bin/zsh", "-lc", spec.Command) //nolint:gosec // macOS worker intentionally executes workflow shell commands
	cmd.Dir = spec.WorkDir
	cmd.Env = spec.Env
	cmd.Stdout = outCapture
	cmd.Stderr = errCapture
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 5 * time.Second

	runErr := cmd.Run()
	if tap != nil {
		outCapture.FlushObserver()
		tap.Close()
	}
	finishedAt := time.Now().UTC()

	result := microvm.Result{
		ID:                      spec.JobID,
		State:                   "completed",
		Stage:                   spec.Stage,
		Stdout:                  executil.HatchetPreview(outCapture.Preview()),
		Stderr:                  executil.HatchetPreview(errCapture.Preview()),
		StdoutBytes:             outCapture.Written(),
		StderrBytes:             errCapture.Written(),
		OutputTruncated:         outCapture.Truncated() || errCapture.Truncated(),
		ArtifactDir:             spec.JobDir,
		Workspace:               spec.WorkDir,
		XcodeVersion:            detectXcodeVersion(spec.Env),
		WorkerID:                spec.WorkerID,
		WorkerTier:              spec.WorkerTier,
		StreamTransferSupported: true,
		StreamBundlesApplied:    spec.StreamBundlesApplied,
		CreatedAt:               createdAt,
		FinishedAt:              &finishedAt,
	}

	applyRunError(runCtx, runErr, &result)
	result.Error = microvm.RedactString(result.Error, spec.Redact)
	if result.TimedOut || result.State == "cancelled" {
		shutdownBootedSimulators()
	}
	// Flush stdout/stderr files before publishing to Durable Streams so readers see every byte.
	_ = stdoutFile.Close()
	_ = stderrFile.Close()
	publishMacJobLogs(context.Background(), func(msg string) { safeMacLog(ctx, msg) }, spec.LogPublisher, spec.JobID, spec.JobDir, &result)

	if result.Stdout != "" {
		ctx.Log("macOS stdout (preview)\n" + result.Stdout)
	}
	if result.Stderr != "" {
		ctx.Log("macOS stderr (preview)\n" + result.Stderr)
	}
	if result.State != "completed" {
		ctx.Log(result.Error)
		return result, fmt.Errorf("%s. Artifacts at %s", result.Error, result.ArtifactDir)
	}
	return result, nil
}

func applyRunError(runCtx context.Context, runErr error, result *microvm.Result) {
	if runErr == nil {
		code := 0
		result.ExitStatus = &code
		return
	}
	var exitErr *exec.ExitError
	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		result.State = "failed"
		result.TimedOut = true
		if errors.As(runErr, &exitErr) {
			code := exitErr.ExitCode()
			result.ExitStatus = &code
		}
		result.Error = fmt.Sprintf("command exceeded %s time limit", defaultCommandLimit)
	case errors.Is(runCtx.Err(), context.Canceled):
		result.State = "cancelled"
		if errors.As(runErr, &exitErr) {
			code := exitErr.ExitCode()
			result.ExitStatus = &code
		}
		result.Error = "job was cancelled"
	case errors.As(runErr, &exitErr):
		code := exitErr.ExitCode()
		result.ExitStatus = &code
		result.State = "failed"
		result.Error = fmt.Sprintf("command exited with status %d", code)
	default:
		result.State = "failed"
		result.Error = runErr.Error()
	}
}

type macStreamPublisher interface {
	Publish(ctx context.Context, topic string, env cockpit.StreamEnvelope) error
}

type hatchetMacStreamPublisher struct {
	client *hatchet.Client
}

func newHatchetMacStreamPublisher(client *hatchet.Client) macStreamPublisher {
	if client == nil {
		return nil
	}
	return hatchetMacStreamPublisher{client: client}
}

func (p hatchetMacStreamPublisher) Publish(ctx context.Context, topic string, env cockpit.StreamEnvelope) error {
	if p.client == nil || strings.TrimSpace(topic) == "" {
		return nil
	}
	data, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal cockpit envelope: %w", err)
	}
	pubCtx, cancel := context.WithTimeout(ctx, macStreamPublishTimeout)
	defer cancel()
	return p.client.Streams().Publish(pubCtx, topic, data)
}

func resolveMacStreamRunID(ctx hatchet.Context, input microvm.StepInput) string {
	if id := strings.TrimSpace(input.ParentRunID); id != "" {
		return id
	}
	if parent := safeMacParentRunID(ctx); parent != "" {
		return parent
	}
	return safeMacWorkflowRunID(ctx)
}

func safeMacParentRunID(ctx hatchet.Context) (id string) {
	if ctx == nil {
		return ""
	}
	defer func() {
		if recover() != nil {
			id = ""
		}
	}()
	if parent := ctx.ParentWorkflowRunId(); parent != nil {
		return strings.TrimSpace(*parent)
	}
	return ""
}

func safeMacWorkflowRunID(ctx hatchet.Context) (id string) {
	if ctx == nil {
		return ""
	}
	defer func() {
		if recover() != nil {
			id = ""
		}
	}()
	return strings.TrimSpace(ctx.WorkflowRunId())
}

func safeMacLog(ctx hatchet.Context, msg string) {
	if ctx == nil {
		return
	}
	defer func() { _ = recover() }()
	ctx.Log(msg)
}

type macLiveStreamTap struct {
	ctx             hatchet.Context
	pubCtx          context.Context
	publisher       macStreamPublisher
	topic           string
	runID           string
	issueID         string
	phase           string
	stepID          string
	command         string
	model           string
	modelsCfg       models.Config
	mu              sync.Mutex
	acc             *trajectory.StreamAccumulator
	lastActivity    time.Time
	lastHeartbeat   cockpit.HeartbeatState
	lastHeartbeatAt time.Time
	lastActionLabel string
	lastActionKind  string
	actionStartedAt time.Time
	queue           chan cockpit.StreamEnvelope
	stopHB          chan struct{}
	hbDone          chan struct{}
	pubDone         chan struct{}
	closed          bool
}

func emitMacStageHeartbeat(ctx hatchet.Context, pub macStreamPublisher, input microvm.StepInput, action, actionKind string) {
	runID := resolveMacStreamRunID(ctx, input)
	if pub == nil || runID == "" {
		return
	}
	now := time.Now().UTC()
	_ = pub.Publish(context.Background(), cockpit.RunStreamTopic(runID), cockpit.StreamEnvelope{
		Type:          cockpit.EventHeartbeat,
		WorkflowRunID: runID,
		IssueID:       strings.TrimSpace(input.IssueID),
		Phase:         strings.TrimSpace(input.Phase),
		Timestamp:     now,
		Heartbeat: &cockpit.HeartbeatPayload{
			State:      cockpit.HeartbeatLive,
			VMHealthy:  true,
			Message:    macStreamSlotName,
			Action:     action,
			ActionKind: actionKind,
		},
	})
}

func startMacLiveStreamTap(runCtx context.Context, hctx hatchet.Context, spec macExecSpec) *macLiveStreamTap {
	runID := strings.TrimSpace(spec.StreamRunID)
	if spec.Publisher == nil || runID == "" {
		return nil
	}
	now := time.Now().UTC()
	tap := &macLiveStreamTap{
		ctx:          hctx,
		pubCtx:       context.WithoutCancel(runCtx),
		publisher:    spec.Publisher,
		topic:        cockpit.RunStreamTopic(runID),
		runID:        runID,
		issueID:      strings.TrimSpace(spec.IssueID),
		phase:        strings.TrimSpace(spec.Phase),
		stepID:       strings.TrimSpace(spec.Stage),
		command:      spec.Command,
		model:        strings.TrimSpace(spec.Model),
		modelsCfg:    models.DefaultConfig(),
		acc:          trajectory.NewStreamAccumulator(spec.WorkDir),
		lastActivity: now,
		queue:        make(chan cockpit.StreamEnvelope, macStreamQueueBuffer),
		stopHB:       make(chan struct{}),
		hbDone:       make(chan struct{}),
		pubDone:      make(chan struct{}),
	}
	go tap.runPublishLoop()
	tap.emitHeartbeat(true)
	go tap.runHeartbeatLoop()
	return tap
}

func (t *macLiveStreamTap) runPublishLoop() {
	defer close(t.pubDone)
	for env := range t.queue {
		if err := t.publisher.Publish(t.pubCtx, t.topic, env); err != nil {
			safeMacLog(t.ctx, fmt.Sprintf("[cockpit] publish %s to %s failed: %v", env.Type, t.topic, err))
		}
	}
}

func (t *macLiveStreamTap) runHeartbeatLoop() {
	defer close(t.hbDone)
	ticker := time.NewTicker(macStreamHeartbeatTick)
	defer ticker.Stop()
	for {
		select {
		case <-t.stopHB:
			return
		case <-ticker.C:
			t.emitHeartbeat(true)
		}
	}
}

func (t *macLiveStreamTap) ObserveLine(line string) {
	now := time.Now().UTC()
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.lastActivity = now
	deltas := t.acc.Feed([]byte(line + "\n"))
	envelopes := t.buildEnvelopesLocked(deltas, now)
	hbEnv, sendHB := t.nextHeartbeatLocked(true, now)
	t.mu.Unlock()

	if sendHB {
		t.enqueue(hbEnv)
	}
	for _, env := range envelopes {
		t.enqueue(env)
	}
}

func (t *macLiveStreamTap) Close() {
	now := time.Now().UTC()
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	deltas := t.acc.Flush()
	envelopes := t.buildEnvelopesLocked(deltas, now)
	t.mu.Unlock()

	close(t.stopHB)
	<-t.hbDone
	for _, env := range envelopes {
		t.enqueue(env)
	}
	close(t.queue)
	<-t.pubDone
}

func (t *macLiveStreamTap) emitHeartbeat(vmHealthy bool) {
	now := time.Now().UTC()
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	env, ok := t.nextHeartbeatLocked(vmHealthy, now)
	t.mu.Unlock()
	if ok {
		t.enqueue(env)
	}
}

func (t *macLiveStreamTap) currentActionLocked() trajectory.ActiveAction {
	if t.acc != nil {
		if act := t.acc.CurrentAction(); act != nil && strings.TrimSpace(act.Label) != "" {
			return *act
		}
	}
	return trajectory.DescribeStageAction(t.stepID, t.command, t.model)
}

func (t *macLiveStreamTap) trackHeartbeatActionLocked(vmHealthy bool, now time.Time) (trajectory.ActiveAction, bool) {
	if !vmHealthy {
		return trajectory.ActiveAction{}, false
	}
	action := t.currentActionLocked()
	if action.Label == t.lastActionLabel && action.Kind == t.lastActionKind && !t.actionStartedAt.IsZero() {
		return action, false
	}
	t.lastActionLabel = action.Label
	t.lastActionKind = action.Kind
	t.actionStartedAt = now
	return action, true
}

func (t *macLiveStreamTap) nextHeartbeatLocked(vmHealthy bool, now time.Time) (cockpit.StreamEnvelope, bool) {
	idleFor := max(now.Sub(t.lastActivity), 0)
	action, actionChanged := t.trackHeartbeatActionLocked(vmHealthy, now)
	state := cockpit.ClassifyActionHeartbeat(action.Kind, idleFor, vmHealthy, false)
	keepaliveDue := vmHealthy && (t.lastHeartbeatAt.IsZero() || now.Sub(t.lastHeartbeatAt) >= cockpit.HeartbeatKeepaliveInterval)
	if state == t.lastHeartbeat && !actionChanged && !keepaliveDue {
		return cockpit.StreamEnvelope{}, false
	}
	t.lastHeartbeat = state
	t.lastHeartbeatAt = now

	var actionFor time.Duration
	if !t.actionStartedAt.IsZero() && now.After(t.actionStartedAt) {
		actionFor = now.Sub(t.actionStartedAt)
	}
	idleSeconds := 0
	if state == cockpit.HeartbeatStalled {
		idleSeconds = int(idleFor.Seconds())
	}
	return cockpit.StreamEnvelope{
		Type:          cockpit.EventHeartbeat,
		WorkflowRunID: t.runID,
		IssueID:       t.issueID,
		Phase:         t.phase,
		Timestamp:     now,
		Heartbeat: &cockpit.HeartbeatPayload{
			State:         state,
			IdleSeconds:   idleSeconds,
			VMHealthy:     vmHealthy,
			Message:       macStreamSlotName,
			Action:        action.Label,
			ActionKind:    action.Kind,
			ActionSeconds: int(actionFor.Seconds()),
		},
	}, true
}

func (t *macLiveStreamTap) enqueue(env cockpit.StreamEnvelope) {
	select {
	case t.queue <- env:
	default:
		safeMacLog(t.ctx, fmt.Sprintf("[cockpit] stream queue full; dropping %s event", env.Type))
	}
}

func (t *macLiveStreamTap) buildEnvelopesLocked(deltas []trajectory.SemanticDelta, now time.Time) []cockpit.StreamEnvelope {
	if len(deltas) == 0 {
		return nil
	}
	out := make([]cockpit.StreamEnvelope, 0, len(deltas))
	for _, delta := range deltas {
		if env, ok := t.deltaToEnvelopeLocked(delta, now); ok {
			out = append(out, env)
		}
	}
	return out
}

func (t *macLiveStreamTap) deltaToEnvelopeLocked(delta trajectory.SemanticDelta, now time.Time) (cockpit.StreamEnvelope, bool) {
	base := cockpit.StreamEnvelope{
		WorkflowRunID: t.runID,
		IssueID:       t.issueID,
		Phase:         t.phase,
		Timestamp:     now,
	}
	modelID := cmp.Or(strings.TrimSpace(delta.Model), strings.TrimSpace(t.acc.Model()), t.model)
	switch delta.Kind {
	case trajectory.SemanticFocus, trajectory.SemanticRead, trajectory.SemanticEdit, trajectory.SemanticVerify:
		base.Type = cockpit.EventActivity
		base.Activity = &cockpit.ActivityItem{
			Kind:            delta.Kind,
			Summary:         delta.Summary,
			Path:            delta.Path,
			Files:           delta.Files,
			LinesAdded:      delta.LinesAdded,
			LinesDeleted:    delta.LinesDeleted,
			Command:         delta.Command,
			ExitCode:        delta.ExitCode,
			DurationSeconds: delta.DurationSeconds,
			StepIndex:       delta.StepIndex,
			Timestamp:       now,
		}
		return base, true
	case trajectory.SemanticVerdict:
		costUSD := cockpit.EstimateStepCostUSD(t.modelsCfg, modelID, t.acc.Usage())
		base.Type = cockpit.EventAdversaryFindings
		base.AdversaryFindings = &cockpit.AdversaryFindingsPayload{
			Phase:    t.phase,
			StepID:   t.stepID,
			Model:    modelID,
			Verdict:  delta.Verdict,
			Summary:  delta.Summary,
			Findings: delta.Findings,
			CostUSD:  costUSD,
		}
		return base, true
	case trajectory.SemanticStepState:
		if delta.Usage == nil {
			return cockpit.StreamEnvelope{}, false
		}
		costUSD := cockpit.EstimateStepCostUSD(t.modelsCfg, modelID, *delta.Usage)
		u := *delta.Usage
		base.Type = cockpit.EventCostUpdate
		base.CostUpdate = &cockpit.CostUpdatePayload{
			Phase:       t.phase,
			StepID:      t.stepID,
			Model:       modelID,
			Usage:       &u,
			StepCostUSD: costUSD,
			TotalTokens: u.TotalTokens,
		}
		return base, true
	default:
		return cockpit.StreamEnvelope{}, false
	}
}
