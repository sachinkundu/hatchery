package maccloud

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hatchet-dev/hatchet/pkg/client/rest"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

const (
	iosSandboxWorkflowName   = "ios-sandbox-job"
	defaultHeartbeatMaxAge   = 45 * time.Second
	defaultPollInterval      = 15 * time.Second
	defaultFailoverGrace     = 30 * time.Second
	defaultKeepaliveInterval = 60 * time.Second
	defaultIdleCooldown      = 5 * time.Minute
	defaultExtendThreshold   = 15 * time.Minute
	defaultExtendMinutes     = 60
	defaultBurstThreshold    = 1
	defaultRunsLookback      = 24 * time.Hour
	defaultRunsListLimit     = int64(200)
)

// IOSDemandSnapshot captures live local/cloud iOS worker availability and queue depth.
type IOSDemandSnapshot struct {
	LocalWorkerOnline   bool
	CloudWorkerOnline   bool
	QueuedIOSRuns       int
	RunningIOSRuns      int
	CloudRunningIOSRuns int
}

// QueueInspector inspects Hatchet for iOS worker heartbeats and pending/running iOS jobs.
type QueueInspector interface {
	InspectIOSDemand(ctx context.Context) (IOSDemandSnapshot, error)
}

type hatchetWorkersAPI interface {
	List(ctx context.Context) (*rest.WorkerList, error)
}

type hatchetRunsAPI interface {
	List(ctx context.Context, opts rest.V1WorkflowRunListParams) (*rest.V1TaskSummaryList, error)
}

// HatchetQueueInspector implements QueueInspector against the Hatchet REST API.
type HatchetQueueInspector struct {
	workers         hatchetWorkersAPI
	runs            hatchetRunsAPI
	HeartbeatMaxAge time.Duration
	Now             func() time.Time
}

// NewHatchetQueueInspector constructs a QueueInspector backed by a Hatchet SDK client.
func NewHatchetQueueInspector(client *hatchet.Client) *HatchetQueueInspector {
	if client == nil {
		return nil
	}
	return &HatchetQueueInspector{
		workers:         client.Workers(),
		runs:            client.Runs(),
		HeartbeatMaxAge: defaultHeartbeatMaxAge,
		Now:             time.Now,
	}
}

func (i *HatchetQueueInspector) InspectIOSDemand(ctx context.Context) (IOSDemandSnapshot, error) {
	if i == nil || i.workers == nil || i.runs == nil {
		return IOSDemandSnapshot{}, errors.New("hatchet queue inspector is not initialized")
	}
	nowFn := i.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	maxAge := i.HeartbeatMaxAge
	if maxAge <= 0 {
		maxAge = defaultHeartbeatMaxAge
	}

	workerList, err := i.workers.List(ctx)
	if err != nil {
		return IOSDemandSnapshot{}, fmt.Errorf("list hatchet workers: %w", err)
	}
	snap, cloudWorkerIDs := classifyIOSWorkers(workerList, now, maxAge)

	includePayloads := false
	limit := defaultRunsListLimit
	statuses := []rest.V1TaskStatus{enums.V1TaskStatusQUEUED, enums.V1TaskStatusRUNNING}
	runList, err := i.runs.List(ctx, rest.V1WorkflowRunListParams{
		Since:           now.Add(-defaultRunsLookback),
		Limit:           &limit,
		Statuses:        &statuses,
		OnlyTasks:       false,
		IncludePayloads: &includePayloads,
	})
	if err != nil {
		return IOSDemandSnapshot{}, fmt.Errorf("list hatchet iOS runs: %w", err)
	}
	snap.QueuedIOSRuns, snap.RunningIOSRuns = countIOSRunStates(runList)

	if snap.RunningIOSRuns > 0 && snap.CloudWorkerOnline {
		cloudRunning, countErr := i.countCloudRunningRuns(ctx, now, cloudWorkerIDs, snap)
		if countErr != nil {
			return IOSDemandSnapshot{}, countErr
		}
		snap.CloudRunningIOSRuns = cloudRunning
	}
	return snap, nil
}

func countIOSRunStates(runList *rest.V1TaskSummaryList) (queued, running int) {
	if runList == nil {
		return 0, 0
	}
	for _, row := range runList.Rows {
		if !isIOSSandboxRun(row) {
			continue
		}
		switch row.Status {
		case enums.V1TaskStatusQUEUED:
			queued++
		case enums.V1TaskStatusRUNNING:
			running++
		}
	}
	return queued, running
}

func (i *HatchetQueueInspector) countCloudRunningRuns(
	ctx context.Context,
	now time.Time,
	cloudWorkerIDs []uuid.UUID,
	snap IOSDemandSnapshot,
) (int, error) {
	if len(cloudWorkerIDs) == 0 {
		if !snap.LocalWorkerOnline {
			return snap.RunningIOSRuns, nil
		}
		return 0, nil
	}
	includePayloads := false
	limit := defaultRunsListLimit
	statuses := []rest.V1TaskStatus{enums.V1TaskStatusRUNNING}
	total := 0
	for _, wid := range cloudWorkerIDs {
		workerUUID := wid
		list, err := i.runs.List(ctx, rest.V1WorkflowRunListParams{
			Since:           now.Add(-defaultRunsLookback),
			Limit:           &limit,
			Statuses:        &statuses,
			WorkerId:        &workerUUID,
			OnlyTasks:       false,
			IncludePayloads: &includePayloads,
		})
		if err != nil {
			return 0, fmt.Errorf("list running iOS runs for cloud worker %s: %w", wid, err)
		}
		_, running := countIOSRunStates(list)
		total += running
	}
	return total, nil
}

func classifyIOSWorkers(list *rest.WorkerList, now time.Time, maxAge time.Duration) (IOSDemandSnapshot, []uuid.UUID) {
	var snap IOSDemandSnapshot
	var cloudIDs []uuid.UUID
	if list == nil || list.Rows == nil {
		return snap, nil
	}
	for _, w := range *list.Rows {
		if !isHealthyIOSWorker(w, now, maxAge) {
			continue
		}
		if workerTierLabel(w) == "cloud" {
			snap.CloudWorkerOnline = true
			if parsed, err := uuid.Parse(strings.TrimSpace(w.Metadata.Id)); err == nil {
				cloudIDs = append(cloudIDs, parsed)
			}
		} else {
			snap.LocalWorkerOnline = true
		}
	}
	return snap, cloudIDs
}

func isHealthyIOSWorker(w rest.Worker, now time.Time, maxAge time.Duration) bool {
	if w.Status == nil || *w.Status != rest.ACTIVE {
		return false
	}
	if w.LastHeartbeatAt == nil || now.Sub(*w.LastHeartbeatAt) > maxAge {
		return false
	}
	return workerRegistersIOSSandbox(w)
}

func workerRegistersIOSSandbox(w rest.Worker) bool {
	if w.RegisteredWorkflows != nil {
		for _, wf := range *w.RegisteredWorkflows {
			if strings.EqualFold(strings.TrimSpace(wf.Name), iosSandboxWorkflowName) {
				return true
			}
		}
	}
	if w.Actions != nil {
		for _, act := range *w.Actions {
			if strings.Contains(strings.ToLower(act), iosSandboxWorkflowName) {
				return true
			}
		}
	}
	return false
}

func workerTierLabel(w rest.Worker) string {
	if w.Labels == nil {
		return "local"
	}
	for _, lbl := range *w.Labels {
		if strings.EqualFold(strings.TrimSpace(lbl.Key), "tier") && lbl.Value != nil {
			if tier := strings.ToLower(strings.TrimSpace(*lbl.Value)); tier != "" {
				return tier
			}
		}
	}
	return "local"
}

func isIOSSandboxRun(row rest.V1TaskSummary) bool {
	if row.WorkflowName != nil && strings.EqualFold(strings.TrimSpace(*row.WorkflowName), iosSandboxWorkflowName) {
		return true
	}
	if row.ActionId != nil && strings.Contains(strings.ToLower(*row.ActionId), iosSandboxWorkflowName) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(row.DisplayName)), iosSandboxWorkflowName)
}

// BootstrapFunc bootstraps a newly started or recovered cloud macOS worker.
type BootstrapFunc func(ctx context.Context, provider MacHostProvider, session HostSession, cfg BootstrapConfig) error

// ScalerConfig configures the cloud macOS failover/burst autoscaler loop.
type ScalerConfig struct {
	Provider            MacHostProvider
	Inspector           QueueInspector
	Bootstrap           BootstrapConfig
	StartRequest        StartRequest
	PollInterval        time.Duration
	FailoverGrace       time.Duration
	KeepaliveInterval   time.Duration
	IdleCooldown        time.Duration
	ExtendThreshold     time.Duration
	ExtendMinutes       int
	BurstQueueThreshold int
	Now                 func() time.Time
	Logf                func(format string, args ...any)
	BootstrapFn         BootstrapFunc
}

// Scaler monitors Hatchet iOS queue demand and scales an on-demand cloud macOS
// worker up when the local MacBook worker is offline, keeps it alive while active,
// and stops it after IdleCooldown.
type Scaler struct {
	cfg           ScalerConfig
	activeSession *HostSession
	failoverSince time.Time
	idleSince     time.Time
	lastKeepalive time.Time
}

// NewScaler validates cfg, applies safe defaults, and returns a Scaler.
func NewScaler(cfg ScalerConfig) (*Scaler, error) {
	if cfg.Provider == nil {
		return nil, errors.New("scaler provider is required")
	}
	if cfg.Inspector == nil {
		return nil, errors.New("scaler queue inspector is required")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.FailoverGrace <= 0 {
		cfg.FailoverGrace = defaultFailoverGrace
	}
	if cfg.KeepaliveInterval <= 0 {
		cfg.KeepaliveInterval = defaultKeepaliveInterval
	}
	if cfg.IdleCooldown <= 0 {
		cfg.IdleCooldown = defaultIdleCooldown
	}
	if cfg.ExtendThreshold <= 0 {
		cfg.ExtendThreshold = defaultExtendThreshold
	}
	if cfg.ExtendMinutes <= 0 {
		cfg.ExtendMinutes = defaultExtendMinutes
	}
	if cfg.BurstQueueThreshold == 0 {
		cfg.BurstQueueThreshold = defaultBurstThreshold
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	if cfg.BootstrapFn == nil {
		cfg.BootstrapFn = BootstrapCloudWorker
	}
	return &Scaler{cfg: cfg}, nil
}

// ActiveSession returns a copy of the currently tracked cloud macOS session, if any.
func (s *Scaler) ActiveSession() *HostSession {
	if s.activeSession == nil {
		return nil
	}
	cp := *s.activeSession
	return &cp
}

// Run polls Hatchet demand on PollInterval until ctx is canceled.
func (s *Scaler) Run(ctx context.Context) {
	s.cfg.Logf("[maccloud] starting failover scaler (provider=%s poll=%s grace=%s idle=%s)",
		s.cfg.Provider.Name(), s.cfg.PollInterval, s.cfg.FailoverGrace, s.cfg.IdleCooldown)
	if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
		s.cfg.Logf("[maccloud] initial scaler tick error: %v", err)
	}
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
				s.cfg.Logf("[maccloud] scaler tick error: %v", err)
			}
		}
	}
}

// Tick executes one autoscaler reconciliation pass.
func (s *Scaler) Tick(ctx context.Context) error {
	snap, err := s.cfg.Inspector.InspectIOSDemand(ctx)
	if err != nil {
		return err
	}
	now := s.cfg.Now()
	if s.activeSession == nil {
		return s.reconcileScaleUp(ctx, snap, now)
	}
	return s.reconcileActiveSession(ctx, snap, now)
}

func (s *Scaler) reconcileScaleUp(ctx context.Context, snap IOSDemandSnapshot, now time.Time) error {
	needsFailover := snap.QueuedIOSRuns > 0 && !snap.LocalWorkerOnline && !snap.CloudWorkerOnline
	needsBurst := s.cfg.BurstQueueThreshold > 0 &&
		snap.LocalWorkerOnline &&
		!snap.CloudWorkerOnline &&
		snap.QueuedIOSRuns >= s.cfg.BurstQueueThreshold
	if !needsFailover && !needsBurst {
		s.failoverSince = time.Time{}
		return nil
	}
	if s.failoverSince.IsZero() {
		s.failoverSince = now
		if needsBurst {
			s.cfg.Logf("[maccloud] queued iOS demand (%d >= burst threshold %d) with local worker online; waiting %s grace period",
				snap.QueuedIOSRuns, s.cfg.BurstQueueThreshold, s.cfg.FailoverGrace)
		} else {
			s.cfg.Logf("[maccloud] queued iOS demand (%d) with no local/cloud worker online; waiting %s grace period",
				snap.QueuedIOSRuns, s.cfg.FailoverGrace)
		}
		return nil
	}
	if now.Sub(s.failoverSince) < s.cfg.FailoverGrace {
		return nil
	}

	mode := "failover"
	if needsBurst {
		mode = "burst"
	}
	s.cfg.Logf("[maccloud] starting cloud macOS %s session via %s (queued=%d)", mode, s.cfg.Provider.Name(), snap.QueuedIOSRuns)
	sess, err := s.cfg.Provider.EnsureRunning(ctx, s.cfg.StartRequest)
	if err != nil {
		return fmt.Errorf("ensure cloud macOS session running: %w", err)
	}
	if err := s.cfg.BootstrapFn(ctx, s.cfg.Provider, sess, s.cfg.Bootstrap); err != nil {
		return fmt.Errorf("bootstrap cloud macOS worker on session %s: %w", sess.ID, err)
	}
	s.activeSession = &sess
	s.lastKeepalive = now
	s.failoverSince = time.Time{}
	s.idleSince = time.Time{}
	s.cfg.Logf("[maccloud] cloud macOS worker online on session %s (provider=%s)", sess.ID, sess.Provider)
	return nil
}

func (s *Scaler) reconcileActiveSession(ctx context.Context, snap IOSDemandSnapshot, now time.Time) error {
	burstActive := s.cfg.BurstQueueThreshold > 0 && snap.LocalWorkerOnline && snap.QueuedIOSRuns >= s.cfg.BurstQueueThreshold
	isIdle := snap.CloudRunningIOSRuns == 0 && (snap.QueuedIOSRuns == 0 || (snap.LocalWorkerOnline && !burstActive))
	stopped, err := s.reconcileIdleCooldown(ctx, isIdle, now)
	if err != nil || stopped {
		return err
	}
	if now.Sub(s.lastKeepalive) < s.cfg.KeepaliveInterval {
		return nil
	}
	return s.runKeepaliveAndExtend(ctx, snap, now)
}

func (s *Scaler) reconcileIdleCooldown(ctx context.Context, isIdle bool, now time.Time) (bool, error) {
	if !isIdle {
		s.idleSince = time.Time{}
		return false, nil
	}
	if s.idleSince.IsZero() {
		s.idleSince = now
		return false, nil
	}
	if now.Sub(s.idleSince) < s.cfg.IdleCooldown {
		return false, nil
	}
	sessionID := s.activeSession.ID
	s.cfg.Logf("[maccloud] stopping idle cloud macOS session %s after %s cooldown", sessionID, s.cfg.IdleCooldown)
	if err := s.cfg.Provider.Stop(ctx, sessionID); err != nil {
		return false, fmt.Errorf("stop idle cloud macOS session %s: %w", sessionID, err)
	}
	s.activeSession = nil
	s.idleSince = time.Time{}
	s.lastKeepalive = time.Time{}
	return true, nil
}

func (s *Scaler) runKeepaliveAndExtend(ctx context.Context, snap IOSDemandSnapshot, now time.Time) error {
	sessionID := s.activeSession.ID
	res, err := s.cfg.Provider.Exec(ctx, sessionID, ExecSpec{
		Argv:           []string{"/bin/bash", "-lc", "pgrep -f hatchery-macos >/dev/null 2>&1"},
		TimeoutSeconds: 30,
	})
	if err != nil {
		return fmt.Errorf("cloud macOS keepalive on session %s: %w", sessionID, err)
	}
	s.lastKeepalive = now

	if res.ExitCode != 0 {
		s.cfg.Logf("[maccloud] hatchery-macos not running on session %s (exit=%d); re-bootstrapping", sessionID, res.ExitCode)
		if err := s.cfg.BootstrapFn(ctx, s.cfg.Provider, *s.activeSession, s.cfg.Bootstrap); err != nil {
			return fmt.Errorf("re-bootstrap cloud macOS worker on session %s: %w", sessionID, err)
		}
	}

	latest, err := s.cfg.Provider.Status(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("check cloud macOS session %s status: %w", sessionID, err)
	}
	if latest.State == StateStopped || latest.State == StateError {
		s.cfg.Logf("[maccloud] session %s transitioned to %s; clearing active session", sessionID, latest.State)
		s.activeSession = nil
		s.idleSince = time.Time{}
		s.lastKeepalive = time.Time{}
		return nil
	}
	s.activeSession = &latest

	hasWork := snap.QueuedIOSRuns > 0 || snap.CloudRunningIOSRuns > 0
	if hasWork && latest.StopNotice != nil && time.Duration(latest.StopNotice.MinutesLeft)*time.Minute <= s.cfg.ExtendThreshold {
		if strings.EqualFold(strings.TrimSpace(latest.StopNotice.Reason), "credit") {
			s.cfg.Logf("[maccloud] session %s stop_notice reason=credit (%dm remaining); top up NoMac credits (skipping Extend)",
				sessionID, latest.StopNotice.MinutesLeft)
			return nil
		}
		s.cfg.Logf("[maccloud] extending cloud macOS session %s by %dm (%dm remaining)",
			sessionID, s.cfg.ExtendMinutes, latest.StopNotice.MinutesLeft)
		extended, err := s.cfg.Provider.Extend(ctx, sessionID, s.cfg.ExtendMinutes)
		if err != nil {
			return fmt.Errorf("extend cloud macOS session %s: %w", sessionID, err)
		}
		s.activeSession = &extended
	}
	return nil
}
