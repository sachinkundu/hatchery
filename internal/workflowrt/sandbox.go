package workflowrt

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/cockpit"
	"hatchery/internal/executil"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/trajectory"
)

const (
	SandboxScheduleLimit               = 2 * microvm.RunLimit
	SandboxTaskLimit                   = 2*microvm.RunLimit + 5*time.Minute
	sandboxPollInterval                = 2 * time.Second
	ensureImageTimeout                 = 20 * time.Minute
	defaultStagingCDSock               = "/run/hatchery-cd.sock"
	stagingCDDeployTimeout             = 35 * time.Minute
	defaultSandboxTailChunkBytes int64 = 256 << 10
	maxFinalTailChunks                 = 32
	SandboxSlotLinuxVM                 = "linux_vm"
	sandboxSlotMacOSIOS                = "macos_ios"
)

type SandboxStreamContext struct {
	accumulator *trajectory.StreamAccumulator
	publisher   CockpitEventPublisher
	runID       string
	issueID     string
	repo        string
	phase       string
	stepID      string
	stepTitle   string
	command     string
	model       string
	modelsCfg   models.Config
	slot        string
}

type StagingCDDeployer interface {
	DeployStaging(ctx context.Context, minSHA string) (string, error)
}

type httpStagingCDClient struct {
	client  *http.Client
	baseURL string
}

type stagingCDDeployRequest struct {
	MinSHA string `json:"min_sha,omitempty"`
	Force  bool   `json:"force,omitempty"`
}

type stagingCDDeployResponse struct {
	Status          string `json:"status"`
	SHA             string `json:"sha"`
	Version         string `json:"version"`
	AlreadyDeployed bool   `json:"already_deployed"`
	Error           string `json:"error,omitempty"`
}

func NewStagingCDClient() StagingCDDeployer {
	sockPath := strings.TrimSpace(os.Getenv("HATCHERY_CD_SOCK"))
	if sockPath == "" {
		sockPath = defaultStagingCDSock
	}
	return httpStagingCDClient{
		baseURL: "http://cd",
		client: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var dialer net.Dialer
					return dialer.DialContext(ctx, "unix", sockPath)
				},
			},
			Timeout: stagingCDDeployTimeout,
		},
	}
}

func (c httpStagingCDClient) DeployStaging(ctx context.Context, minSHA string) (string, error) {
	if c.client == nil {
		return "", errors.New("staging CD client is not configured")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(c.baseURL), "/")
	if baseURL == "" {
		baseURL = "http://cd"
	}
	payload, err := json.Marshal(stagingCDDeployRequest{
		MinSHA: strings.TrimSpace(minSHA),
	})
	if err != nil {
		return "", fmt.Errorf("encode deploy-staging request: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, stagingCDDeployTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, baseURL+"/deploy-staging", bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("build deploy-staging request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	reqClient := *c.client
	reqClient.Timeout = 0
	resp, err := reqClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("contact staging CD daemon: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
	if err != nil {
		return "", fmt.Errorf("read deploy-staging response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var errResp stagingCDDeployResponse
		if json.Unmarshal(raw, &errResp) == nil && strings.TrimSpace(errResp.Error) != "" {
			return "", fmt.Errorf("staging CD (%s): %s", resp.Status, strings.TrimSpace(errResp.Error))
		}
		return "", fmt.Errorf("staging CD (%s): %s", resp.Status, strings.TrimSpace(string(raw)))
	}

	var result stagingCDDeployResponse
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("decode deploy-staging response: %w", err)
	}
	version := strings.TrimSpace(result.Version)
	if version == "" {
		version = strings.TrimSpace(result.SHA)
	}
	if version == "" {
		return "", errors.New("staging CD returned empty version")
	}
	return version, nil
}

type WorkspaceInput = microvm.StepInput

func NewSandboxClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "unix", "/run/hatchery-runner.sock")
			},
		},
		Timeout: 10 * time.Second,
	}
}

func executeSandbox(ctx hatchet.Context, client *http.Client, request microvm.Request) (microvm.Result, error) {
	return executeSandboxWithID(ctx, client, ctx.WorkflowRunId(), request)
}

func ExecuteSandboxStep(ctx hatchet.Context, client *http.Client, stage string, cycle int, request microvm.Request) (microvm.Result, error) {
	return ExecuteSandboxStepWithStream(ctx, client, stage, cycle, request, nil)
}

func ExecuteSandboxStepWithStream(
	ctx hatchet.Context,
	client *http.Client,
	stage string,
	cycle int,
	request microvm.Request,
	stream *SandboxStreamContext,
) (microvm.Result, error) {
	id, err := microvm.StepJobID(ctx.WorkflowRunId(), stage, cycle)
	if err != nil {
		return microvm.Result{}, err
	}
	return executeSandboxWithIDAndStreamMode(ctx, client, id, request, stream, true)
}

func probeCompletedSandboxStep(ctx hatchet.Context, client *http.Client, stage string, cycle int) (microvm.Result, bool) {
	if client == nil {
		return microvm.Result{}, false
	}
	id, err := microvm.StepJobID(ctx.WorkflowRunId(), stage, cycle)
	if err != nil {
		return microvm.Result{}, false
	}
	existing, code, reqErr := sandboxRequest(ctx, client, http.MethodGet, "http://runner/jobs/"+id, nil)
	if reqErr != nil || code != http.StatusOK || existing.State != "completed" {
		return microvm.Result{}, false
	}
	return existing, true
}

func executeSandboxWithID(ctx hatchet.Context, client *http.Client, id string, request microvm.Request) (microvm.Result, error) {
	return ExecuteSandboxWithIDAndStream(ctx, client, id, request, nil)
}

func resolveRunnerTenantEnv(runnerTenantEnv string) string {
	if trimmed := strings.ToLower(strings.TrimSpace(runnerTenantEnv)); trimmed != "" {
		return microvm.EffectiveTenantEnv(trimmed)
	}
	return microvm.EffectiveTenantEnv(strings.ToLower(strings.TrimSpace(os.Getenv("HATCHERY_ENV"))))
}

func applyDefaultSandboxTenantEnv(req microvm.Request) microvm.Request {
	if strings.TrimSpace(req.TenantEnv) == "" {
		req.TenantEnv = resolveRunnerTenantEnv("")
	}
	return req
}

func ExecuteSandboxWithIDAndStream(
	ctx hatchet.Context,
	client *http.Client,
	id string,
	request microvm.Request,
	stream *SandboxStreamContext,
) (microvm.Result, error) {
	return executeSandboxWithIDAndStreamMode(ctx, client, id, request, stream, false)
}

func executeSandboxWithIDAndStreamMode(
	ctx hatchet.Context,
	client *http.Client,
	id string,
	request microvm.Request,
	stream *SandboxStreamContext,
	allowReplayReuse bool,
) (microvm.Result, error) {
	var result microvm.Result
	request = applyDefaultSandboxTenantEnv(request)
	if err := request.Validate(); err != nil {
		return result, err
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return result, err
	}
	url := "http://runner/jobs/" + id
	defer cancelSandboxIfNeeded(ctx, client, url)

	if stream != nil {
		if stream.accumulator == nil {
			stream.accumulator = trajectory.NewStreamAccumulator("/work/workspace")
		}
		if strings.TrimSpace(stream.slot) == "" {
			stream.slot = SandboxSlotLinuxVM
		}
		if strings.TrimSpace(stream.runID) == "" {
			stream.runID = SafeWorkflowRunID(ctx, "")
		}
		if strings.TrimSpace(stream.command) == "" {
			stream.command = request.Command
		}
	}

	poller := &sandboxPoller{
		ctx:              ctx,
		client:           client,
		id:               id,
		url:              url,
		payload:          payload,
		method:           http.MethodPut,
		allowReplayReuse: allowReplayReuse,
		stream:           stream,
	}
	for {
		done, res, err := poller.step()
		if done {
			return res, err
		}
		select {
		case <-ctx.Done():
			return poller.result, ctx.Err()
		case <-time.After(sandboxPollInterval):
		}
	}
}

func cancelSandboxIfNeeded(ctx hatchet.Context, client *http.Client, url string) {
	if !errors.Is(context.Cause(ctx.GetContext()), hatchet.ErrTaskCancelled) {
		return
	}
	cancelCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	_, _, _ = sandboxRequest(cancelCtx, client, http.MethodPost, url+"/cancel", nil)
}

type sandboxPoller struct {
	ctx              hatchet.Context
	client           *http.Client
	id               string
	url              string
	payload          []byte
	method           string
	allowReplayReuse bool
	result           microvm.Result
	unreachableSince time.Time
	nextLog          time.Time
	queued           bool
	stdoutCursor     int64
	lastActivityAt   time.Time
	lastHeartbeat    cockpit.HeartbeatState
	lastHeartbeatAt  time.Time
	lastActionLabel  string
	lastActionKind   string
	actionStartedAt  time.Time
	stream           *SandboxStreamContext
	NowFn            func() time.Time
}

func (p *sandboxPoller) Now() time.Time {
	if p.NowFn != nil {
		return p.NowFn()
	}
	return time.Now().UTC()
}

func (p *sandboxPoller) step() (bool, microvm.Result, error) {
	body := p.payload
	if p.method == http.MethodGet {
		body = nil
	}
	status, code, err := sandboxRequest(p.ctx, p.client, p.method, p.url, body)
	switch {
	case err == nil:
		return p.handleStatus(status)
	case p.method == http.MethodPut && code == http.StatusConflict && strings.Contains(err.Error(), "runner is busy"):
		return p.handleBusy()
	case p.allowReplayReuse && p.method == http.MethodPut && code == http.StatusConflict && strings.Contains(err.Error(), "different request"):
		p.ctx.Log(fmt.Sprintf("Sandbox step %s already recorded with prior prompt; reattaching via GET", p.id))
		p.method = http.MethodGet
		return p.step()
	case isRetryableStatus(code):
		return p.handleUnreachable(err)
	default:
		return true, p.result, err
	}
}

func (p *sandboxPoller) handleBusy() (bool, microvm.Result, error) {
	p.unreachableSince = time.Time{}
	if !p.queued {
		p.ctx.Log("Waiting for a sandbox slot on homedesktop")
		p.queued = true
	}
	p.emitHeartbeat(true, true)
	return false, p.result, nil
}

func (p *sandboxPoller) handleStatus(status microvm.Result) (bool, microvm.Result, error) {
	p.result = status
	p.unreachableSince = time.Time{}
	now := p.Now()
	if p.method == http.MethodPut {
		p.ctx.Log(fmt.Sprintf("Sandbox job %s saves artifacts at %s", p.id, p.result.ArtifactDir))
		p.method = http.MethodGet
		p.nextLog = now.Add(5 * time.Minute)
		p.lastActivityAt = now
	}
	if p.lastActivityAt.IsZero() {
		p.lastActivityAt = now
	}
	if p.result.State != "running" {
		p.drainAndFlushStream(status.StdoutBytes)
		res, err := reportSandboxResult(p.ctx, p.result)
		return true, res, err
	}
	if status.StdoutBytes > p.stdoutCursor {
		p.tailStdoutOnce()
	}
	p.emitHeartbeat(true, false)
	if now.After(p.nextLog) {
		p.ctx.Log(fmt.Sprintf("Sandbox still running, captured %d stdout bytes and %d stderr bytes", p.result.StdoutBytes, p.result.StderrBytes))
		p.nextLog = now.Add(5 * time.Minute)
	}
	return false, p.result, nil
}

func (p *sandboxPoller) handleUnreachable(err error) (bool, microvm.Result, error) {
	now := p.Now()
	if p.unreachableSince.IsZero() {
		p.unreachableSince = now
	}
	p.emitHeartbeat(false, false)
	if now.Sub(p.unreachableSince) >= 2*time.Minute {
		return true, p.result, fmt.Errorf("sandbox runner was unreachable for 2 minutes: %w", err)
	}
	return false, p.result, nil
}

func (p *sandboxPoller) tailStdoutOnce() bool {
	if p.stream == nil || p.client == nil || strings.TrimSpace(p.url) == "" {
		return false
	}
	prev := p.stdoutCursor
	chunk, nextOffset, err := fetchSandboxLogRangeURL(
		SafeStdContext(p.ctx),
		p.client,
		strings.TrimRight(p.url, "/")+"/artifacts/stdout.log",
		p.stdoutCursor,
		defaultSandboxTailChunkBytes,
	)
	if err != nil || len(chunk) == 0 {
		return false
	}
	p.stdoutCursor = nextOffset
	p.lastActivityAt = p.Now()
	if p.stream.accumulator == nil {
		p.stream.accumulator = trajectory.NewStreamAccumulator("/work/workspace")
	}
	deltas := p.stream.accumulator.Feed(chunk)
	publishStreamDeltas(p.ctx, p.stream, deltas, p.Now())
	return nextOffset > prev
}

func (p *sandboxPoller) drainAndFlushStream(stdoutBytes int64) {
	if p.stream == nil {
		return
	}
	for range maxFinalTailChunks {
		if stdoutBytes <= p.stdoutCursor {
			break
		}
		if !p.tailStdoutOnce() {
			break
		}
	}
	if p.stream.accumulator != nil {
		publishStreamDeltas(p.ctx, p.stream, p.stream.accumulator.Flush(), p.Now())
	}
}

func (p *sandboxPoller) emitHeartbeat(vmHealthy, queued bool) {
	if p.stream == nil || p.stream.publisher == nil {
		return
	}
	now := p.Now()
	idleFor := elapsedSince(p.lastActivityAt, now)
	action, actionChanged := p.trackHeartbeatAction(vmHealthy, queued, now)
	state := cockpit.ClassifyActionHeartbeat(action.Kind, idleFor, vmHealthy, queued)
	if !p.shouldEmitHeartbeat(state, actionChanged, vmHealthy, queued, now) {
		return
	}
	p.lastHeartbeat = state
	p.lastHeartbeatAt = now

	payload := buildHeartbeatPayload(
		cmp.Or(strings.TrimSpace(p.stream.slot), SandboxSlotLinuxVM),
		state,
		idleFor,
		elapsedSince(p.actionStartedAt, now),
		vmHealthy,
		queued,
		action,
	)
	publishStreamEnvelopeFailOpen(p.ctx, p.stream.publisher, p.stream.runID, cockpit.StreamEnvelope{
		Type:          cockpit.EventHeartbeat,
		WorkflowRunID: p.stream.runID,
		IssueID:       p.stream.issueID,
		Phase:         p.stream.phase,
		Timestamp:     now,
		Heartbeat:     payload,
	})
}

func (p *sandboxPoller) trackHeartbeatAction(vmHealthy, queued bool, now time.Time) (trajectory.ActiveAction, bool) {
	if queued || !vmHealthy {
		return trajectory.ActiveAction{}, false
	}
	action := p.currentAction()
	if action.Label == p.lastActionLabel && action.Kind == p.lastActionKind && !p.actionStartedAt.IsZero() {
		return action, false
	}
	p.lastActionLabel = action.Label
	p.lastActionKind = action.Kind
	p.actionStartedAt = now
	return action, true
}

func (p *sandboxPoller) shouldEmitHeartbeat(state cockpit.HeartbeatState, actionChanged, vmHealthy, queued bool, now time.Time) bool {
	if state != p.lastHeartbeat || actionChanged {
		return true
	}
	if queued || !vmHealthy {
		return false
	}
	return p.lastHeartbeatAt.IsZero() || now.Sub(p.lastHeartbeatAt) >= cockpit.HeartbeatKeepaliveInterval
}

func elapsedSince(start, now time.Time) time.Duration {
	if start.IsZero() || !now.After(start) {
		return 0
	}
	return now.Sub(start)
}

func buildHeartbeatPayload(
	slot string,
	state cockpit.HeartbeatState,
	idleFor, actionFor time.Duration,
	vmHealthy, queued bool,
	action trajectory.ActiveAction,
) *cockpit.HeartbeatPayload {
	idleSeconds := 0
	if state == cockpit.HeartbeatStalled {
		idleSeconds = int(idleFor.Seconds())
	}
	payload := &cockpit.HeartbeatPayload{
		State:       state,
		IdleSeconds: idleSeconds,
		VMHealthy:   vmHealthy,
		Message:     formatHeartbeatMessage(slot, state, vmHealthy),
	}
	if queued {
		payload.QueuePosition = 1
		return payload
	}
	if action.Label != "" {
		payload.Action = action.Label
		payload.ActionKind = action.Kind
		payload.ActionSeconds = int(actionFor.Seconds())
	}
	return payload
}

func (p *sandboxPoller) currentAction() trajectory.ActiveAction {
	if p.stream != nil && p.stream.accumulator != nil {
		if act := p.stream.accumulator.CurrentAction(); act != nil && strings.TrimSpace(act.Label) != "" {
			return *act
		}
	}
	if p.stream == nil {
		return trajectory.ActiveAction{}
	}
	return trajectory.DescribeStageAction(p.stream.stepID, p.stream.command, p.stream.model)
}

func formatHeartbeatMessage(slot string, state cockpit.HeartbeatState, vmHealthy bool) string {
	switch state {
	case cockpit.HeartbeatQueued:
		return slot + ": waiting for sandbox slot"
	case cockpit.HeartbeatStalled:
		if !vmHealthy {
			return slot + ": runner unreachable"
		}
		return slot + ": no recent sandbox activity"
	default:
		return slot
	}
}

func publishStreamDeltas(ctx hatchet.Context, stream *SandboxStreamContext, deltas []trajectory.SemanticDelta, now time.Time) {
	if stream == nil || len(deltas) == 0 {
		return
	}
	for _, delta := range deltas {
		logSemanticMilestone(ctx, stream.stepID, delta)
		if stream.publisher == nil {
			continue
		}
		if env, ok := buildEnvelopeForDelta(stream, delta, now); ok {
			publishStreamEnvelopeFailOpen(ctx, stream.publisher, stream.runID, env)
		}
	}
}

func logSemanticMilestone(ctx hatchet.Context, stepID string, delta trajectory.SemanticDelta) {
	switch delta.Kind {
	case trajectory.SemanticFocus, trajectory.SemanticEdit, trajectory.SemanticVerify, trajectory.SemanticVerdict:
		if strings.TrimSpace(delta.Summary) == "" {
			return
		}
		prefix := "[live]"
		if s := strings.TrimSpace(stepID); s != "" {
			prefix = "[live:" + s + "]"
		}
		SafeLog(ctx, fmt.Sprintf("%s %s: %s", prefix, delta.Kind, delta.Summary))
	}
}

func buildEnvelopeForDelta(stream *SandboxStreamContext, delta trajectory.SemanticDelta, now time.Time) (cockpit.StreamEnvelope, bool) {
	base := cockpit.StreamEnvelope{
		WorkflowRunID: stream.runID,
		IssueID:       stream.issueID,
		Phase:         stream.phase,
		Timestamp:     now,
	}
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
		modelID := effectiveStreamModel(stream, delta.Model)
		var costUSD float64
		if stream.accumulator != nil {
			costUSD = cockpit.EstimateStepCostUSD(stream.modelsCfg, modelID, stream.accumulator.Usage())
		}
		base.Type = cockpit.EventAdversaryFindings
		base.AdversaryFindings = &cockpit.AdversaryFindingsPayload{
			Phase:    stream.phase,
			StepID:   stream.stepID,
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
		modelID := effectiveStreamModel(stream, delta.Model)
		costUSD := cockpit.EstimateStepCostUSD(stream.modelsCfg, modelID, *delta.Usage)
		u := *delta.Usage
		base.Type = cockpit.EventCostUpdate
		base.CostUpdate = &cockpit.CostUpdatePayload{
			Phase:       stream.phase,
			StepID:      stream.stepID,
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

func effectiveStreamModel(stream *SandboxStreamContext, deltaModel string) string {
	if m := strings.TrimSpace(deltaModel); m != "" {
		return m
	}
	if stream != nil && stream.accumulator != nil {
		if m := strings.TrimSpace(stream.accumulator.Model()); m != "" {
			return m
		}
	}
	if stream != nil {
		return strings.TrimSpace(stream.model)
	}
	return ""
}

func publishStreamEnvelopeFailOpen(ctx hatchet.Context, pub CockpitEventPublisher, runID string, env cockpit.StreamEnvelope) {
	if pub == nil {
		return
	}
	resolvedRunID := SafeWorkflowRunID(ctx, runID)
	if resolvedRunID == "" {
		return
	}
	if strings.TrimSpace(env.WorkflowRunID) == "" {
		env.WorkflowRunID = resolvedRunID
	}
	topic := cockpit.RunStreamTopic(resolvedRunID)
	if err := pub.Publish(SafeStdContext(ctx), topic, env); err != nil {
		SafeLog(ctx, fmt.Sprintf("[cockpit] publish %s to %s failed: %v", env.Type, topic, err))
	}
}

func isRetryableStatus(code int) bool {
	return code == 0 ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout
}

type SandboxHTTPError struct {
	StatusCode int
	Status     string
	Message    string
}

func (e *SandboxHTTPError) Error() string {
	return fmt.Sprintf("sandbox runner (%s): %s", e.Status, e.Message)
}

func isSandboxPreconditionFailed(err error) bool {
	var httpErr *SandboxHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusPreconditionFailed
}

type ensureImageRequest struct {
	JobID      string `json:"job_id"`
	Repo       string `json:"repo"`
	Dockerfile string `json:"dockerfile,omitempty"`
}

type ensureImageResponse struct {
	Image    string `json:"image"`
	CacheHit bool   `json:"cache_hit"`
}

func ensureSandboxImage(ctx context.Context, client *http.Client, workspaceJobID, repo, dockerfile string) (string, error) {
	if client == nil {
		return "", errors.New("sandbox client is required")
	}
	jobID := strings.TrimSpace(workspaceJobID)
	repoName := strings.TrimSpace(repo)
	if jobID == "" || repoName == "" {
		return "", errors.New("workspace job ID and repo are required to ensure rootfs image")
	}

	payload, err := json.Marshal(ensureImageRequest{
		JobID:      jobID,
		Repo:       repoName,
		Dockerfile: strings.TrimSpace(dockerfile),
	})
	if err != nil {
		return "", fmt.Errorf("encode ensure-image request: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, ensureImageTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://runner/images/ensure", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	// Reuse the runner transport without the 10s polling Timeout so cold Docker builds can complete.
	reqClient := *client
	reqClient.Timeout = 0
	resp, err := reqClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("contact sandbox runner ensure-image: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", &SandboxHTTPError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Message:    strings.TrimSpace(string(message)),
		}
	}

	var result ensureImageResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(&result); err != nil {
		return "", fmt.Errorf("read ensure-image response: %w", err)
	}
	image := strings.TrimSpace(result.Image)
	if image != "" && !microvm.ValidImageName(image) {
		return "", fmt.Errorf("sandbox runner returned invalid image name %q", image)
	}
	return image, nil
}

func fetchSandboxLog(ctx context.Context, client *http.Client, jobID, name string, maxBytes int64) (string, error) {
	if client == nil || strings.TrimSpace(jobID) == "" {
		return "", errors.New("sandbox client and job ID are required")
	}
	if maxBytes <= 0 {
		maxBytes = microvm.MaxLogBytes
	}
	url := fmt.Sprintf("http://runner/jobs/%s/artifacts/%s", jobID, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch sandbox %s: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", &SandboxHTTPError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Message:    strings.TrimSpace(string(message)),
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return "", fmt.Errorf("read sandbox %s: %w", name, err)
	}
	return string(data), nil
}

func fetchSandboxLogRange(ctx context.Context, client *http.Client, jobID, name string, offset, maxBytes int64) ([]byte, int64, error) {
	if client == nil || strings.TrimSpace(jobID) == "" {
		return nil, offset, errors.New("sandbox client and job ID are required")
	}
	url := fmt.Sprintf("http://runner/jobs/%s/artifacts/%s", jobID, name)
	return fetchSandboxLogRangeURL(ctx, client, url, offset, maxBytes)
}

func fetchSandboxLogRangeURL(ctx context.Context, client *http.Client, artifactURL string, offset, maxBytes int64) ([]byte, int64, error) {
	if client == nil || strings.TrimSpace(artifactURL) == "" {
		return nil, offset, errors.New("sandbox client and artifact URL are required")
	}
	if offset < 0 {
		offset = 0
	}
	if maxBytes <= 0 {
		maxBytes = defaultSandboxTailChunkBytes
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, artifactURL, http.NoBody)
	if err != nil {
		return nil, offset, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+maxBytes-1))

	resp, err := client.Do(req)
	if err != nil {
		return nil, offset, fmt.Errorf("fetch sandbox log range: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
		if err != nil {
			return nil, offset, fmt.Errorf("read sandbox log range: %w", err)
		}
		return data, offset + int64(len(data)), nil
	case http.StatusOK:
		all, err := io.ReadAll(io.LimitReader(resp.Body, offset+maxBytes))
		if err != nil {
			return nil, offset, fmt.Errorf("read sandbox log: %w", err)
		}
		if int64(len(all)) <= offset {
			return nil, offset, nil
		}
		delta := all[offset:]
		return delta, offset + int64(len(delta)), nil
	case http.StatusRequestedRangeNotSatisfiable, http.StatusNotFound:
		return nil, offset, nil
	default:
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, offset, &SandboxHTTPError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Message:    strings.TrimSpace(string(message)),
		}
	}
}

func sandboxRequest(ctx context.Context, client *http.Client, method, url string, payload []byte) (microvm.Result, int, error) {
	var result microvm.Result
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(payload))
	if err != nil {
		return result, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := client.Do(req)
	if err != nil {
		return result, 0, fmt.Errorf("contact sandbox runner: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		return result, response.StatusCode, &SandboxHTTPError{
			StatusCode: response.StatusCode,
			Status:     response.Status,
			Message:    strings.TrimSpace(string(message)),
		}
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 128<<10)).Decode(&result); err != nil {
		return result, 0, fmt.Errorf("read sandbox status: %w", err)
	}
	return result, response.StatusCode, nil
}

func reportSandboxResult(ctx hatchet.Context, result microvm.Result) (microvm.Result, error) {
	result.Stdout = executil.HatchetPreview(result.Stdout)
	result.Stderr = executil.HatchetPreview(result.Stderr)
	if result.Stdout != "" {
		ctx.Log("Guest stdout (preview)\n" + result.Stdout)
	}
	if result.Stderr != "" {
		ctx.Log("Guest stderr (preview)\n" + result.Stderr)
	}
	if result.OutputTruncated {
		ctx.Log("One or more guest output streams reached the 8 MiB capture limit")
	}
	if result.ArchiveError != "" {
		ctx.Log("Workspace archive: " + result.ArchiveError)
	}
	if result.State == "completed" {
		return result, nil
	}
	if result.Error == "" {
		if result.ExitStatus == nil {
			result.Error = "guest stopped without an exit status"
		} else {
			result.Error = fmt.Sprintf("guest %s exited with status %d", result.Stage, *result.ExitStatus)
		}
	}
	ctx.Log(result.Error)
	return result, fmt.Errorf("%s. Artifacts at %s", result.Error, result.ArtifactDir)
}

func RunStandaloneSandboxJob(
	ctx hatchet.Context,
	sandbox *http.Client,
	rt Runtime,
	input WorkspaceInput,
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
	var stream *SandboxStreamContext
	if rt.Cockpit != nil {
		cfg, cfgErr := rt.LoadModelsConfig()
		if cfgErr != nil {
			cfg = models.DefaultConfig()
		}
		stageName := strings.TrimSpace(input.Stage)
		stream = &SandboxStreamContext{
			accumulator: trajectory.NewStreamAccumulator("/work/workspace"),
			publisher:   rt.Cockpit,
			runID:       SafeWorkflowRunID(ctx, input.ParentRunID),
			issueID:     strings.TrimSpace(input.IssueID),
			repo:        strings.TrimSpace(input.Repo),
			phase:       strings.TrimSpace(input.Phase),
			stepID:      stageName,
			stepTitle:   StepTitleForStage(stageName),
			model:       strings.TrimSpace(input.Model),
			modelsCfg:   cfg,
			slot:        SandboxSlotLinuxVM,
		}
	}
	if input.Stage != "" || input.Cycle != 0 {
		res, err = ExecuteSandboxStepWithStream(ctx, sandbox, input.Stage, cycle, req, stream)
	} else {
		res, err = ExecuteSandboxWithIDAndStream(ctx, sandbox, ctx.WorkflowRunId(), req, stream)
	}
	endTime := time.Now().UTC()

	if slices.Contains(input.Credentials, microvm.CredentialAgy) ||
		slices.Contains(input.Credentials, microvm.CredentialMelious) {
		recordStandaloneSandboxTelemetry(ctx, rt, input, cycle, startTime, endTime, res, err)
	}
	return res, err
}

func LooksLikeAgentTrajectoryStream(stdout string) bool {
	if strings.Contains(stdout, `"event":"init"`) || strings.Contains(stdout, `"event":"step_update"`) {
		return true
	}
	return strings.Contains(stdout, `"sessionID"`) && strings.Contains(stdout, `"type"`)
}

func recordStandaloneSandboxTelemetry(
	ctx hatchet.Context,
	rt Runtime,
	input WorkspaceInput,
	cycle int,
	startTime, endTime time.Time,
	res microvm.Result,
	runErr error,
) {
	stdout, _ := ReadFullStepLogs(ctx, rt.Sandbox, res)
	if strings.TrimSpace(stdout) == "" {
		return
	}
	parsed, parseErr := ParseAgyOutput(stdout)
	if parseErr != nil && !LooksLikeAgentTrajectoryStream(stdout) {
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
	RecordAgyAttemptTelemetry(ctx, rt, AgyTelemetryEvent{
		Spec: AgyStepSpec{
			Stage:        stage,
			Cycle:        cycle,
			Model:        input.Model,
			Prompt:       input.Command,
			PromptSHA256: Sha256Hex(input.Command),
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
