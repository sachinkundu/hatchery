package maccloud

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hatchet-dev/hatchet/pkg/client/rest"
	"github.com/hatchet-dev/hatchet/pkg/enums"
)

type fakeScalerInspector struct {
	mu   sync.Mutex
	snap IOSDemandSnapshot
	err  error
}

func (f *fakeScalerInspector) set(s IOSDemandSnapshot) {
	f.mu.Lock()
	f.snap = s
	f.mu.Unlock()
}

func (f *fakeScalerInspector) InspectIOSDemand(_ context.Context) (IOSDemandSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap, f.err
}

type fakeScalerProvider struct {
	mu           sync.Mutex
	ensureCalls  int
	statusCalls  int
	execCalls    int
	extendCalls  int
	stopCalls    int
	nextSession  HostSession
	statusSess   HostSession
	execResult   ExecResult
	lastExtendBy int
}

func (f *fakeScalerProvider) Name() string { return "nomac" }

func (f *fakeScalerProvider) EnsureRunning(_ context.Context, _ StartRequest) (HostSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureCalls++
	return f.nextSession, nil
}

func (f *fakeScalerProvider) Status(_ context.Context, _ string) (HostSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusCalls++
	return f.statusSess, nil
}

func (f *fakeScalerProvider) WriteFile(_ context.Context, _ string, _ BootstrapFile) error {
	return nil
}

func (f *fakeScalerProvider) Exec(_ context.Context, _ string, _ ExecSpec) (ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execCalls++
	return f.execResult, nil
}

func (f *fakeScalerProvider) Extend(_ context.Context, _ string, minutes int) (HostSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.extendCalls++
	f.lastExtendBy = minutes
	out := f.statusSess
	out.StopNotice = nil
	return out, nil
}

func (f *fakeScalerProvider) Stop(_ context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	return nil
}

func TestScalerLifecycleWithFakeClock(t *testing.T) {
	now := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	inspector := &fakeScalerInspector{}
	provider := &fakeScalerProvider{
		nextSession: HostSession{ID: "sess-1", Provider: "nomac", State: StateReady},
		statusSess:  HostSession{ID: "sess-1", Provider: "nomac", State: StateReady},
		execResult:  ExecResult{ExitCode: 0},
	}
	var bootstrapCalls int
	scaler, err := NewScaler(ScalerConfig{
		Provider:          provider,
		Inspector:         inspector,
		PollInterval:      15 * time.Second,
		FailoverGrace:     30 * time.Second,
		KeepaliveInterval: 60 * time.Second,
		IdleCooldown:      5 * time.Minute,
		ExtendThreshold:   15 * time.Minute,
		ExtendMinutes:     60,
		Now:               clock,
		Logf:              func(string, ...any) {},
		BootstrapFn: func(_ context.Context, _ MacHostProvider, _ HostSession, _ BootstrapConfig) error {
			bootstrapCalls++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewScaler: %v", err)
	}
	ctx := context.Background()

	// 1. Local online with no queued iOS work -> never boot cloud Mac.
	inspector.set(IOSDemandSnapshot{LocalWorkerOnline: true, QueuedIOSRuns: 0})
	for range 4 {
		if err := scaler.Tick(ctx); err != nil {
			t.Fatalf("Tick(local online): %v", err)
		}
		now = now.Add(15 * time.Second)
	}
	if provider.ensureCalls != 0 || bootstrapCalls != 0 {
		t.Fatalf("unexpected boot while local online with empty queue: ensure=%d bootstrap=%d", provider.ensureCalls, bootstrapCalls)
	}

	// 2. Local goes offline with queued work -> waits FailoverGrace (30s) before booting.
	inspector.set(IOSDemandSnapshot{LocalWorkerOnline: false, CloudWorkerOnline: false, QueuedIOSRuns: 1})
	if err := scaler.Tick(ctx); err != nil { // T+0: starts grace
		t.Fatalf("Tick T+0: %v", err)
	}
	now = now.Add(15 * time.Second)
	if err := scaler.Tick(ctx); err != nil { // T+15s: still within 30s grace
		t.Fatalf("Tick T+15s: %v", err)
	}
	if provider.ensureCalls != 0 {
		t.Fatalf("booted before FailoverGrace elapsed: ensure=%d", provider.ensureCalls)
	}
	now = now.Add(15 * time.Second)
	if err := scaler.Tick(ctx); err != nil { // T+30s: grace elapsed -> boot & bootstrap
		t.Fatalf("Tick T+30s: %v", err)
	}
	if provider.ensureCalls != 1 || bootstrapCalls != 1 || scaler.ActiveSession() == nil {
		t.Fatalf("expected failover boot after grace: ensure=%d bootstrap=%d active=%v", provider.ensureCalls, bootstrapCalls, scaler.ActiveSession())
	}

	// 3. Running job on cloud: 60s keepalive runs, re-bootstraps if worker died, and auto-extends when <=15m left.
	inspector.set(IOSDemandSnapshot{CloudWorkerOnline: true, RunningIOSRuns: 1, CloudRunningIOSRuns: 1})
	provider.execResult = ExecResult{ExitCode: 1} // simulate exited hatchery-macos
	provider.statusSess = HostSession{
		ID:         "sess-1",
		Provider:   "nomac",
		State:      StateReady,
		StopNotice: &StopNotice{MinutesLeft: 10, Reason: "max_duration"},
	}
	now = now.Add(60 * time.Second)
	if err := scaler.Tick(ctx); err != nil {
		t.Fatalf("Tick keepalive+extend: %v", err)
	}
	if provider.execCalls != 1 || bootstrapCalls != 2 || provider.extendCalls != 1 || provider.lastExtendBy != 60 {
		t.Fatalf("keepalive/extend mismatch: exec=%d bootstrap=%d extend=%d extendBy=%d",
			provider.execCalls, bootstrapCalls, provider.extendCalls, provider.lastExtendBy)
	}

	// 3b. Credit stop_notice does not call Extend (only logs warning).
	provider.execResult = ExecResult{ExitCode: 0}
	provider.statusSess = HostSession{
		ID:         "sess-1",
		Provider:   "nomac",
		State:      StateReady,
		StopNotice: &StopNotice{MinutesLeft: 5, Reason: "credit"},
	}
	now = now.Add(60 * time.Second)
	if err := scaler.Tick(ctx); err != nil {
		t.Fatalf("Tick credit stop_notice: %v", err)
	}
	if provider.extendCalls != 1 {
		t.Fatalf("expected credit stop_notice to skip Extend, extendCalls=%d", provider.extendCalls)
	}

	// 4. Job finishes and queue drains -> idle cooldown for 5m, then Stop.
	provider.execResult = ExecResult{ExitCode: 0}
	provider.statusSess.StopNotice = nil
	inspector.set(IOSDemandSnapshot{CloudWorkerOnline: true, LocalWorkerOnline: true, QueuedIOSRuns: 0, CloudRunningIOSRuns: 0})
	if err := scaler.Tick(ctx); err != nil { // idle starts
		t.Fatalf("Tick idle start: %v", err)
	}
	now = now.Add(4*time.Minute + 30*time.Second)
	if err := scaler.Tick(ctx); err != nil { // still < 5m
		t.Fatalf("Tick idle 4m30s: %v", err)
	}
	if provider.stopCalls != 0 {
		t.Fatalf("stopped before 5m IdleCooldown: stop=%d", provider.stopCalls)
	}
	now = now.Add(30 * time.Second)
	if err := scaler.Tick(ctx); err != nil { // 5m elapsed -> Stop
		t.Fatalf("Tick idle 5m: %v", err)
	}
	if provider.stopCalls != 1 || scaler.ActiveSession() != nil {
		t.Fatalf("expected Stop after 5m cooldown: stop=%d active=%v", provider.stopCalls, scaler.ActiveSession())
	}
}

type fakeWorkersAPI struct {
	list *rest.WorkerList
}

func (f fakeWorkersAPI) List(_ context.Context) (*rest.WorkerList, error) {
	return f.list, nil
}

type fakeRunsAPI struct {
	allRows  []rest.V1TaskSummary
	byWorker map[uuid.UUID][]rest.V1TaskSummary
}

func (f fakeRunsAPI) List(_ context.Context, opts rest.V1WorkflowRunListParams) (*rest.V1TaskSummaryList, error) {
	if opts.WorkerId != nil {
		return &rest.V1TaskSummaryList{Rows: f.byWorker[*opts.WorkerId]}, nil
	}
	return &rest.V1TaskSummaryList{Rows: f.allRows}, nil
}

func TestHatchetQueueInspector(t *testing.T) {
	now := time.Date(2026, 12, 11, 17, 0, 0, 0, time.UTC)
	freshHB := now.Add(-10 * time.Second)
	staleHB := now.Add(-90 * time.Second)
	active := rest.ACTIVE
	cloudTier := "cloud"
	localTier := "local"
	iosName := iosSandboxWorkflowName
	otherName := "sandbox-job"
	cloudUUID := uuid.MustParse("11111111-1111-1111-1111-111111111111")

	workers := []rest.Worker{
		{
			Status:              &active,
			LastHeartbeatAt:     &staleHB,
			RegisteredWorkflows: &[]rest.RegisteredWorkflow{{Name: iosSandboxWorkflowName}},
			Labels:              &[]rest.WorkerLabel{{Key: "tier", Value: &localTier}},
		},
		{
			Metadata:            rest.APIResourceMeta{Id: cloudUUID.String()},
			Status:              &active,
			LastHeartbeatAt:     &freshHB,
			RegisteredWorkflows: &[]rest.RegisteredWorkflow{{Name: iosSandboxWorkflowName}},
			Labels:              &[]rest.WorkerLabel{{Key: "tier", Value: &cloudTier}},
		},
	}

	inspector := &HatchetQueueInspector{
		workers: fakeWorkersAPI{list: &rest.WorkerList{Rows: &workers}},
		runs: fakeRunsAPI{
			allRows: []rest.V1TaskSummary{
				{WorkflowName: &iosName, Status: enums.V1TaskStatusQUEUED},
				{WorkflowName: &iosName, Status: enums.V1TaskStatusRUNNING},
				{WorkflowName: &otherName, Status: enums.V1TaskStatusQUEUED},
			},
			byWorker: map[uuid.UUID][]rest.V1TaskSummary{
				cloudUUID: {
					{WorkflowName: &iosName, Status: enums.V1TaskStatusRUNNING},
				},
			},
		},
		HeartbeatMaxAge: 45 * time.Second,
		Now:             func() time.Time { return now },
	}

	snap, err := inspector.InspectIOSDemand(context.Background())
	if err != nil {
		t.Fatalf("InspectIOSDemand: %v", err)
	}
	if snap.LocalWorkerOnline || !snap.CloudWorkerOnline ||
		snap.QueuedIOSRuns != 1 || snap.RunningIOSRuns != 1 || snap.CloudRunningIOSRuns != 1 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// Verify Actions-based worker matching & default local tier when labels omitted.
	actions := []string{"ios-sandbox-job:ios-sandbox-job"}
	localWorker := rest.Worker{
		Status:          &active,
		LastHeartbeatAt: &freshHB,
		Actions:         &actions,
	}
	if !isHealthyIOSWorker(localWorker, now, 45*time.Second) || workerTierLabel(localWorker) != "local" {
		t.Fatalf("expected action-matched worker to be healthy local worker")
	}
	if NewHatchetQueueInspector(nil) != nil {
		t.Fatal("expected nil inspector for nil client")
	}
}

func TestScalerDefaultsRunAndStoppedSessionRecovery(t *testing.T) {
	if _, err := NewScaler(ScalerConfig{}); err == nil {
		t.Fatal("expected error for missing provider")
	}
	if _, err := NewScaler(ScalerConfig{Provider: &fakeScalerProvider{}}); err == nil {
		t.Fatal("expected error for missing inspector")
	}

	now := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC)
	inspector := &fakeScalerInspector{
		snap: IOSDemandSnapshot{LocalWorkerOnline: true},
	}
	provider := &fakeScalerProvider{
		nextSession: HostSession{ID: "sess-run", Provider: "nomac", State: StateReady},
		statusSess:  HostSession{ID: "sess-run", Provider: "nomac", State: StateStopped},
		execResult:  ExecResult{ExitCode: 0},
	}
	scaler, err := NewScaler(ScalerConfig{
		Provider:     provider,
		Inspector:    inspector,
		PollInterval: 5 * time.Millisecond,
		Now:          func() time.Time { return now },
		Logf:         func(string, ...any) {},
		BootstrapFn:  func(context.Context, MacHostProvider, HostSession, BootstrapConfig) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewScaler: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		scaler.Run(ctx)
	}()
	time.Sleep(15 * time.Millisecond)
	cancel()
	<-done

	// Verify externally stopped session clears activeSession on keepalive status check.
	scaler.activeSession = &HostSession{ID: "sess-run", Provider: "nomac", State: StateReady}
	scaler.lastKeepalive = now.Add(-2 * time.Minute)
	inspector.set(IOSDemandSnapshot{CloudRunningIOSRuns: 1})
	if err := scaler.Tick(context.Background()); err != nil {
		t.Fatalf("Tick(stopped session): %v", err)
	}
	if scaler.ActiveSession() != nil {
		t.Fatalf("expected activeSession cleared when provider reports stopped, got %+v", scaler.ActiveSession())
	}
}

func TestScalerBurstScaleUpAndIdleTeardown(t *testing.T) {
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	inspector := &fakeScalerInspector{}
	provider := &fakeScalerProvider{
		nextSession: HostSession{ID: "sess-burst-1", Provider: "nomac", State: StateReady},
		statusSess:  HostSession{ID: "sess-burst-1", Provider: "nomac", State: StateReady},
		execResult:  ExecResult{ExitCode: 0},
	}
	var bootstrapCalls int
	scaler, err := NewScaler(ScalerConfig{
		Provider:          provider,
		Inspector:         inspector,
		PollInterval:      15 * time.Second,
		FailoverGrace:     30 * time.Second,
		KeepaliveInterval: 60 * time.Second,
		IdleCooldown:      5 * time.Minute,
		Now:               clock,
		Logf:              func(string, ...any) {},
		BootstrapFn: func(_ context.Context, _ MacHostProvider, _ HostSession, _ BootstrapConfig) error {
			bootstrapCalls++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewScaler: %v", err)
	}
	ctx := context.Background()

	// Default BurstQueueThreshold=1: local online + 1 queued run triggers burst after FailoverGrace.
	inspector.set(IOSDemandSnapshot{LocalWorkerOnline: true, QueuedIOSRuns: 1, RunningIOSRuns: 2})
	if err := scaler.Tick(ctx); err != nil {
		t.Fatalf("Tick burst T+0: %v", err)
	}
	if provider.ensureCalls != 0 {
		t.Fatalf("booted before FailoverGrace elapsed: ensure=%d", provider.ensureCalls)
	}
	now = now.Add(30 * time.Second)
	if err := scaler.Tick(ctx); err != nil {
		t.Fatalf("Tick burst T+30s: %v", err)
	}
	if provider.ensureCalls != 1 || bootstrapCalls != 1 || scaler.ActiveSession() == nil {
		t.Fatalf("expected burst boot while local online: ensure=%d bootstrap=%d active=%v",
			provider.ensureCalls, bootstrapCalls, scaler.ActiveSession())
	}

	// While queued work remains (>= threshold) and local is online, cloud session must stay alive (not idle).
	inspector.set(IOSDemandSnapshot{LocalWorkerOnline: true, CloudWorkerOnline: true, QueuedIOSRuns: 1, CloudRunningIOSRuns: 0})
	for range 6 {
		now = now.Add(60 * time.Second)
		if err := scaler.Tick(ctx); err != nil {
			t.Fatalf("Tick active burst queue: %v", err)
		}
	}
	if provider.stopCalls != 0 || scaler.ActiveSession() == nil {
		t.Fatalf("unexpected idle stop while queued burst work remains: stop=%d active=%v", provider.stopCalls, scaler.ActiveSession())
	}

	// Once queue drains (QueuedIOSRuns=0 && CloudRunningIOSRuns=0), idle cooldown starts and tears down after 5m.
	inspector.set(IOSDemandSnapshot{LocalWorkerOnline: true, CloudWorkerOnline: true, QueuedIOSRuns: 0, CloudRunningIOSRuns: 0})
	if err := scaler.Tick(ctx); err != nil {
		t.Fatalf("Tick burst idle start: %v", err)
	}
	now = now.Add(4*time.Minute + 30*time.Second)
	if err := scaler.Tick(ctx); err != nil {
		t.Fatalf("Tick burst idle 4m30s: %v", err)
	}
	if provider.stopCalls != 0 {
		t.Fatalf("stopped before 5m IdleCooldown: stop=%d", provider.stopCalls)
	}
	now = now.Add(30 * time.Second)
	if err := scaler.Tick(ctx); err != nil {
		t.Fatalf("Tick burst idle 5m: %v", err)
	}
	if provider.stopCalls != 1 || scaler.ActiveSession() != nil {
		t.Fatalf("expected Stop after 5m cooldown: stop=%d active=%v", provider.stopCalls, scaler.ActiveSession())
	}
}

func TestScalerBurstThresholdConfig(t *testing.T) {
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	ctx := context.Background()

	t.Run("custom threshold 2", func(t *testing.T) {
		inspector := &fakeScalerInspector{
			snap: IOSDemandSnapshot{LocalWorkerOnline: true, QueuedIOSRuns: 1},
		}
		provider := &fakeScalerProvider{
			nextSession: HostSession{ID: "sess-burst-2", Provider: "nomac", State: StateReady},
		}
		scaler, err := NewScaler(ScalerConfig{
			Provider:            provider,
			Inspector:           inspector,
			FailoverGrace:       30 * time.Second,
			BurstQueueThreshold: 2,
			Now:                 clock,
			Logf:                func(string, ...any) {},
			BootstrapFn:         func(context.Context, MacHostProvider, HostSession, BootstrapConfig) error { return nil },
		})
		if err != nil {
			t.Fatalf("NewScaler: %v", err)
		}

		// Queued=1 < threshold=2 -> does not boot.
		for range 3 {
			if err := scaler.Tick(ctx); err != nil {
				t.Fatalf("Tick(queued=1): %v", err)
			}
			now = now.Add(30 * time.Second)
		}
		if provider.ensureCalls != 0 {
			t.Fatalf("booted below threshold=2: ensure=%d", provider.ensureCalls)
		}

		// Queued=2 >= threshold=2 -> boots after grace.
		inspector.set(IOSDemandSnapshot{LocalWorkerOnline: true, QueuedIOSRuns: 2})
		if err := scaler.Tick(ctx); err != nil {
			t.Fatalf("Tick(queued=2 T+0): %v", err)
		}
		now = now.Add(30 * time.Second)
		if err := scaler.Tick(ctx); err != nil {
			t.Fatalf("Tick(queued=2 T+30s): %v", err)
		}
		if provider.ensureCalls != 1 {
			t.Fatalf("expected boot at threshold=2: ensure=%d", provider.ensureCalls)
		}
	})

	t.Run("disabled with negative threshold", func(t *testing.T) {
		inspector := &fakeScalerInspector{
			snap: IOSDemandSnapshot{LocalWorkerOnline: true, QueuedIOSRuns: 5},
		}
		provider := &fakeScalerProvider{}
		scaler, err := NewScaler(ScalerConfig{
			Provider:            provider,
			Inspector:           inspector,
			FailoverGrace:       30 * time.Second,
			BurstQueueThreshold: -1,
			Now:                 clock,
			Logf:                func(string, ...any) {},
			BootstrapFn:         func(context.Context, MacHostProvider, HostSession, BootstrapConfig) error { return nil },
		})
		if err != nil {
			t.Fatalf("NewScaler: %v", err)
		}
		for range 3 {
			if err := scaler.Tick(ctx); err != nil {
				t.Fatalf("Tick(disabled): %v", err)
			}
			now = now.Add(30 * time.Second)
		}
		if provider.ensureCalls != 0 {
			t.Fatalf("booted with burst disabled: ensure=%d", provider.ensureCalls)
		}
	})
}
