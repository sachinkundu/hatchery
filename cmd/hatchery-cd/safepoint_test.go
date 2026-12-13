package main

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hatchet-dev/hatchet/pkg/client/rest"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/sdks/go/features"

	"hatchery/internal/cockpit"
)

type fakeProdHatchetInspector struct {
	mu        sync.Mutex
	tasks     []rest.V1TaskSummary
	runs      []rest.V1TaskSummary
	details   map[string]*rest.V1WorkflowRunDetails
	envelopes map[string][]cockpit.StreamEnvelope
}

func (f *fakeProdHatchetInspector) ListActiveTasks(_ context.Context) ([]rest.V1TaskSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rest.V1TaskSummary(nil), f.tasks...), nil
}

func (f *fakeProdHatchetInspector) ListActiveWorkflowRuns(_ context.Context) ([]rest.V1TaskSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rest.V1TaskSummary(nil), f.runs...), nil
}

func (f *fakeProdHatchetInspector) GetWorkflowRun(_ context.Context, runID string) (*rest.V1WorkflowRunDetails, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.details[runID], nil
}

func (f *fakeProdHatchetInspector) ReadRunEnvelopes(_ context.Context, runID string) ([]cockpit.StreamEnvelope, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cockpit.StreamEnvelope(nil), f.envelopes[runID]...), nil
}

func startFakeRunnerUnixSock(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hry-cd-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "r.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sock
}

func TestProdSafePointChecker_DrainedBlockedAndPRGateQuiescent(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 8, 30, 0, 0, time.UTC)
	runID := uuid.MustParse("0b720e10-4d97-430a-b7e7-9b3aa5fbbb4e")

	var prodActive int
	var activeJobs any
	sock := startFakeRunnerUnixSock(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":               "ok",
			"busy":                 true, // Staging VM busy, but prod_active_count controls Prod safe-point!
			"capacity":             3,
			"active_count":         max(prodActive, 1),
			"prod_active_count":    prodActive,
			"staging_active_count": 1,
			"active_job_id":        "staging-job-0",
			"active_jobs":          activeJobs,
		})
	})

	insp := &fakeProdHatchetInspector{
		details:   make(map[string]*rest.V1WorkflowRunDetails),
		envelopes: make(map[string][]cockpit.StreamEnvelope),
	}
	checker := &prodSafePointChecker{
		runnerSock: sock,
		hatchet:    insp,
		nowFn:      func() time.Time { return now },
	}

	// 1. 0 active Prod VMs (even while Staging VM object is in active_jobs) + 0 Prod runs => safe ("drained").
	activeJobs = []map[string]any{
		{"slot": 0, "job_id": "staging-job-0", "tenant_env": "staging", "image": "base.ext4"},
	}
	res, err := checker.Evaluate(t.Context())
	if err != nil || !res.Safe || res.Kind != "drained" {
		t.Fatalf("drained Evaluate = (%+v, %v)", res, err)
	}

	// 2. Active Prod Firecracker VM object in active_jobs => NOT safe, reports the Prod job_id over slot-0 staging job.
	prodActive = 1
	activeJobs = []map[string]any{
		{"slot": 0, "job_id": "staging-job-0", "tenant_env": "staging", "image": "base.ext4"},
		{"slot": 1, "job_id": "prod-job-1", "tenant_env": "prod", "image": "ios-planning.ext4"},
	}
	res, err = checker.Evaluate(t.Context())
	if err != nil || res.Safe || !strings.Contains(res.Reason, "prod-job-1") {
		t.Fatalf("VM busy Evaluate = (%+v, %v), want blocked with prod-job-1", res, err)
	}

	// 2b. Legacy string active_jobs array remains supported.
	activeJobs = []string{"legacy-prod-job"}
	res, err = checker.Evaluate(t.Context())
	if err != nil || res.Safe || !strings.Contains(res.Reason, "legacy-prod-job") {
		t.Fatalf("legacy string active_jobs Evaluate = (%+v, %v)", res, err)
	}
	prodActive = 0
	activeJobs = nil

	// 3. Active ios-sandbox-job / apply-change => NOT safe.
	actionApply := "dev-flow:apply-change"
	insp.tasks = []rest.V1TaskSummary{{
		ActionId: &actionApply,
		Status:   enums.V1TaskStatusRUNNING,
	}}
	insp.runs = []rest.V1TaskSummary{{
		WorkflowRunExternalId: runID,
		DisplayName:           "SAC-350",
		Status:                enums.V1TaskStatusRUNNING,
	}}
	res, err = checker.Evaluate(t.Context())
	if err != nil || res.Safe || !strings.Contains(res.Reason, "apply-change") {
		t.Fatalf("apply-change Evaluate = (%+v, %v)", res, err)
	}

	// 4. Task is design-and-review, AND stream shows settled waiting gate => SAFE ("pr_gate_quiescent")!
	actionDesign := "dev-flow:design-and-review"
	insp.tasks = []rest.V1TaskSummary{{
		ActionId: &actionDesign,
		Status:   enums.V1TaskStatusRUNNING,
	}}
	details := &rest.V1WorkflowRunDetails{}
	details.Run.Input = map[string]any{"issue_id": "SAC-350"}
	details.Tasks = []rest.V1TaskSummary{{
		ActionId:    &actionDesign,
		DisplayName: "design-and-review",
		Status:      enums.V1TaskStatusRUNNING,
	}}
	insp.details[runID.String()] = details
	insp.envelopes[runID.String()] = []cockpit.StreamEnvelope{
		{
			Type:      cockpit.EventPhaseTransition,
			Phase:     "design",
			Timestamp: now.Add(-2 * time.Minute),
			PhaseTransition: &cockpit.PhaseTransitionPayload{
				Phase:    "design",
				State:    "waiting",
				Status:   "Awaiting Design Approval",
				PRNumber: 18,
			},
		},
	}

	res, err = checker.Evaluate(t.Context())
	if err != nil || !res.Safe || res.Kind != "pr_gate_quiescent" || !strings.Contains(res.Reason, "SAC-350 (design PR)") {
		t.Fatalf("pr_gate_quiescent Evaluate = (%+v, %v)", res, err)
	}

	// 5. Post-gate ledger_step "running" (REQUEST_CHANGES revision in progress) => NOT safe!
	insp.envelopes[runID.String()] = append(insp.envelopes[runID.String()], cockpit.StreamEnvelope{
		Type:      cockpit.EventLedgerStep,
		Phase:     "design",
		Timestamp: now.Add(-10 * time.Second),
		LedgerStep: &cockpit.LedgerStepPayload{
			Phase:  "design",
			StepID: "design",
			Title:  "Draft design",
			State:  "running",
		},
	})
	res, err = checker.Evaluate(t.Context())
	if err != nil || res.Safe || !strings.Contains(res.Reason, "Revising design.md") {
		t.Fatalf("mid-revision Evaluate = (%+v, %v), want unsafe Revising design.md", res, err)
	}
}

type fakeSafePointEval struct {
	mu      sync.Mutex
	results []SafePointResult
	idx     int
}

func (f *fakeSafePointEval) Evaluate(_ context.Context) (SafePointResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.results) == 0 {
		return SafePointResult{Status: "ok", Safe: true, Kind: "drained"}, nil
	}
	i := min(f.idx, len(f.results)-1)
	f.idx++
	return f.results[i], nil
}

type fakeLinearDrain struct {
	mu       sync.Mutex
	draining bool
	reason   string
	held     int
	armed    int
	released int
}

func (f *fakeLinearDrain) GetDrainStatus(_ context.Context) (linearDrainBridgeStatus, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return linearDrainBridgeStatus{Draining: f.draining, Reason: f.reason, HeldCount: f.held}, true
}

func (f *fakeLinearDrain) ArmDrain(_ context.Context, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.draining = true
	f.reason = reason
	f.armed++
	return nil
}

func (f *fakeLinearDrain) ReleaseDrain(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.draining = false
	f.reason = ""
	f.held = 0
	f.released++
	return nil
}

func TestCDServer_PromoteProdDrainAndCancelLifecycle(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	stgDir := filepath.Join(tmp, "staging")
	prodDir := filepath.Join(tmp, "prod")
	if err := os.MkdirAll(stgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(prodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stgVer := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb 2026-12-13T07:00:00Z"
	prodVer := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 2026-12-12T13:00:00Z"
	if err := os.WriteFile(filepath.Join(stgDir, "VERSION"), []byte(stgVer+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, "VERSION"), []byte(prodVer+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sp := &fakeSafePointEval{
		results: []SafePointResult{
			{Status: "ok", Safe: false, Reason: "Waiting for SAC-350 (apply-change)"},
			{Status: "ok", Safe: false, Reason: "Waiting for SAC-350 (apply-change)"},
			{Status: "ok", Safe: true, Kind: "pr_gate_quiescent", Reason: "SAC-350 at Final PR"},
		},
	}
	linDrain := &fakeLinearDrain{held: 1}
	promotedDone := make(chan struct{})
	var promoteArgs []string

	srv := &cdServer{
		stagingDir:          stgDir,
		prodDir:             prodDir,
		promoteScript:       "/bin/promote-prod.sh",
		safePoint:           sp,
		linearDrain:         linDrain,
		promotePollInterval: 15 * time.Millisecond,
		runner: fakeCmdRunnerFunc(func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "/bin/promote-prod.sh" {
				promoteArgs = append([]string(nil), args...)
				_ = os.WriteFile(filepath.Join(prodDir, "VERSION"), []byte(stgVer+"\n"), 0o644)
				select {
				case <-promotedDone:
				default:
					close(promotedDone)
				}
			}
			return []byte("Promoted\n"), nil
		}),
	}
	h := srv.handler()

	// 1. Initial GET /status shows staging_ahead=true, promote_state=idle.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", http.NoBody))
	var st statusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.StagingAhead || st.PromoteState != PromoteStateIdle {
		t.Fatalf("initial /status = %+v", st)
	}

	// 2. POST /promote-prod arms drain, polls until safe point, runs promote-prod.sh --at-safe-point, and releases drain.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/promote-prod", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /promote-prod = %d (%s)", rec.Code, rec.Body.String())
	}

	select {
	case <-promotedDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background drain promotion")
	}

	// Wait briefly for post-swap ReleaseDrain & finishPromotionAttempt.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if srv.ensurePromoter().snapshot().State == PromoteStateIdle {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if len(promoteArgs) != 1 || promoteArgs[0] != "--at-safe-point" {
		t.Fatalf("promoteScript args = %v, want [--at-safe-point]", promoteArgs)
	}
	linDrain.mu.Lock()
	armed, released := linDrain.armed, linDrain.released
	linDrain.mu.Unlock()
	if armed != 1 || released < 1 {
		t.Fatalf("linearDrain armed=%d released=%d, want 1 / >=1", armed, released)
	}

	// 3. Re-calling POST /promote-prod when versions match returns already_promoted=true.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/promote-prod", strings.NewReader(`{}`)))
	var promResp promoteProdResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &promResp)
	if !promResp.AlreadyPromoted {
		t.Fatalf("expected AlreadyPromoted=true, got %+v", promResp)
	}

	// 4. Test POST /cancel-promote while draining.
	if err := os.WriteFile(filepath.Join(prodDir, "VERSION"), []byte(prodVer+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.safePoint = &fakeSafePointEval{
		results: []SafePointResult{{Status: "ok", Safe: false, Reason: "Waiting forever"}},
	}
	srv.promotePollInterval = 500 * time.Millisecond

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/promote-prod", strings.NewReader(`{"drain":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("re-arm POST /promote-prod = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/cancel-promote", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /cancel-promote = %d (%s)", rec.Code, rec.Body.String())
	}
	if got := srv.ensurePromoter().snapshot().State; got != PromoteStateIdle {
		t.Fatalf("state after cancel = %q, want idle", got)
	}
}

type fakeCmdRunnerFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

func (fn fakeCmdRunnerFunc) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return fn(ctx, name, args...)
}

func TestHTTPLinearDrainClient_StatusArmReleaseAndLegacy404(t *testing.T) {
	t.Parallel()

	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "404":
			http.NotFound(w, r)
		case "500":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && r.URL.Path == "/internal/drain" {
				_ = json.NewEncoder(w).Encode(linearDrainBridgeStatus{Draining: true, Reason: "upgrade", HeldCount: 2})
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}
	}))
	defer srv.Close()

	cli := newHTTPLinearDrainClient(srv.URL + "/")
	st, ok := cli.GetDrainStatus(t.Context())
	if !ok || !st.Draining || st.HeldCount != 2 {
		t.Fatalf("GetDrainStatus = (%+v, %v)", st, ok)
	}
	if err := cli.ArmDrain(t.Context(), "upgrade"); err != nil {
		t.Fatalf("ArmDrain 200: %v", err)
	}
	if err := cli.ReleaseDrain(t.Context()); err != nil {
		t.Fatalf("ReleaseDrain 200: %v", err)
	}

	mode = "404"
	if _, ok := cli.GetDrainStatus(t.Context()); ok {
		t.Fatal("expected ok=false on 404 status")
	}
	if err := cli.ArmDrain(t.Context(), "legacy"); err != nil {
		t.Fatalf("ArmDrain 404 legacy should succeed: %v", err)
	}
	if err := cli.ReleaseDrain(t.Context()); err != nil {
		t.Fatalf("ReleaseDrain 404 legacy should succeed: %v", err)
	}

	mode = "500"
	if err := cli.ArmDrain(t.Context(), "fail"); err == nil {
		t.Fatal("expected ArmDrain 500 error")
	}
	if err := cli.ReleaseDrain(t.Context()); err == nil {
		t.Fatal("expected ReleaseDrain 500 error")
	}
}

type fakeHatchetRuns struct {
	rows    []rest.V1TaskSummary
	details *rest.V1WorkflowRunDetails
	err     error
}

func (f *fakeHatchetRuns) List(_ context.Context, _ rest.V1WorkflowRunListParams) (*rest.V1TaskSummaryList, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &rest.V1TaskSummaryList{Rows: f.rows}, nil
}

func (f *fakeHatchetRuns) Get(_ context.Context, _ string) (*rest.V1WorkflowRunDetails, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.details, nil
}

type fakeHatchetStreams struct {
	events []features.StreamEvent
}

func (f *fakeHatchetStreams) TopicMetadata(_ context.Context, _ string, _ ...features.StreamCallOpt) (*features.StreamTopicMetadata, error) {
	if len(f.events) == 0 {
		return &features.StreamTopicMetadata{MessageCount: 0}, nil
	}
	last := f.events[len(f.events)-1].Cursor
	return &features.StreamTopicMetadata{
		MessageCount: int64(len(f.events)),
		LatestCursor: &last,
	}, nil
}

func (f *fakeHatchetStreams) Subscribe(_ context.Context, _ string, _ ...features.StreamCallOpt) iter.Seq2[features.StreamEvent, error] {
	return func(yield func(features.StreamEvent, error) bool) {
		for _, ev := range f.events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestHatchetProdInspector_RunsAndPinnedStreamEnvelopes(t *testing.T) {
	t.Parallel()

	if newHatchetProdInspector(nil) != nil {
		t.Fatal("expected nil inspector for nil client")
	}
	runUUID := uuid.MustParse("3e71b16a-66b1-48db-8a1e-5388732a17f5")
	action := "dev-flow:pr-review"
	t0 := time.Date(2026, 12, 13, 8, 45, 0, 0, time.UTC)

	gatePayload, _ := json.Marshal(cockpit.StreamEnvelope{
		Type:  cockpit.EventPhaseTransition,
		Phase: "final_pr",
		PhaseTransition: &cockpit.PhaseTransitionPayload{
			Phase:    "final_pr",
			State:    "waiting",
			Status:   "Awaiting PR Approval",
			PRNumber: 20,
		},
	})
	actPayload, _ := json.Marshal(cockpit.StreamEnvelope{
		Type:      cockpit.EventActivity,
		Phase:     "final_pr",
		Timestamp: t0.Add(-30 * time.Second),
		Activity:  &cockpit.ActivityItem{Summary: "waiting"},
	})

	details := &rest.V1WorkflowRunDetails{}
	details.Run.AdditionalMetadata = &map[string]any{"issue_id": "SAC-350"}
	details.Tasks = []rest.V1TaskSummary{{
		ActionId: &action,
		Status:   enums.V1TaskStatusRUNNING,
	}}

	insp := &hatchetProdInspector{
		runs: &fakeHatchetRuns{
			rows: []rest.V1TaskSummary{{
				WorkflowRunExternalId: runUUID,
				ActionId:              &action,
				Status:                enums.V1TaskStatusRUNNING,
			}},
			details: details,
		},
		streams: &fakeHatchetStreams{
			events: []features.StreamEvent{
				{Cursor: "1", CreatedAt: t0.Add(-1 * time.Minute), Payload: gatePayload},
				{Cursor: "2", CreatedAt: t0.Add(-30 * time.Second), Payload: actPayload},
			},
		},
	}

	if _, err := insp.GetWorkflowRun(t.Context(), "not-a-uuid"); err == nil {
		t.Fatal("expected invalid UUID error")
	}
	tasks, err := insp.ListActiveTasks(t.Context())
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ListActiveTasks = (%d, %v)", len(tasks), err)
	}
	runs, err := insp.ListActiveWorkflowRuns(t.Context())
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListActiveWorkflowRuns = (%d, %v)", len(runs), err)
	}
	envs, err := insp.ReadRunEnvelopes(t.Context(), runUUID.String())
	if err != nil || len(envs) != 2 {
		t.Fatalf("ReadRunEnvelopes = (%d, %v)", len(envs), err)
	}

	var bounded []cockpit.StreamEnvelope
	for range 5 {
		bounded = appendBoundedEnvelope(bounded, envs[0], 3)
	}
	if len(bounded) != 3 {
		t.Fatalf("appendBoundedEnvelope len = %d, want 3", len(bounded))
	}
	if got := shortTaskLabel("dev-flow:apply-change"); got != "apply-change" {
		t.Fatalf("shortTaskLabel = %q", got)
	}

	// Verify prodSafePointChecker end-to-end against hatchetProdInspector + non-busy runner socket.
	sock := startFakeRunnerUnixSock(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","busy":false}`))
	})
	checker := &prodSafePointChecker{runnerSock: sock, hatchet: insp, nowFn: func() time.Time { return t0 }}
	res, err := checker.Evaluate(t.Context())
	if err != nil || !res.Safe || res.Kind != "pr_gate_quiescent" {
		t.Fatalf("Evaluate with real hatchetProdInspector = (%+v, %v)", res, err)
	}
}

func TestCDServer_SafePointImmediatePromoteAndErrorPaths(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	stgDir := filepath.Join(tmp, "stg")
	prodDir := filepath.Join(tmp, "prod")
	_ = os.MkdirAll(stgDir, 0o755)
	_ = os.MkdirAll(prodDir, 0o755)

	srvNoSP := &cdServer{stagingDir: stgDir, prodDir: prodDir}
	hNoSP := srvNoSP.handler()

	// 1. GET /safe-point when unconfigured -> 503.
	rec := httptest.NewRecorder()
	hNoSP.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/safe-point", http.NoBody))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured GET /safe-point = %d, want 503", rec.Code)
	}

	// 2. POST /promote-prod missing staging VERSION -> 409.
	rec = httptest.NewRecorder()
	hNoSP.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/promote-prod", strings.NewReader(`{}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("missing staging VERSION = %d, want 409", rec.Code)
	}

	// 3. Rolled-back SHA -> 409.
	stgVer := "cccccccccccccccccccccccccccccccccccccccc 2026-12-13T07:00:00Z"
	prodVer := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 2026-12-12T13:00:00Z"
	_ = os.WriteFile(filepath.Join(stgDir, "VERSION"), []byte(stgVer+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(stgDir, ".rolled-back-sha"), []byte("cccccccccccccccccccccccccccccccccccccccc\n"), 0o644)
	_ = os.WriteFile(filepath.Join(prodDir, "VERSION"), []byte(prodVer+"\n"), 0o644)
	rec = httptest.NewRecorder()
	hNoSP.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/promote-prod", strings.NewReader(`{}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("rolled-back staging = %d, want 409", rec.Code)
	}
	_ = os.Remove(filepath.Join(stgDir, ".rolled-back-sha"))

	// 4. Immediate promote (drain=false) when unsafe -> 409; when safe -> 200; and GET /safe-point -> 200.
	sp := &fakeSafePointEval{
		results: []SafePointResult{
			{Status: "ok", Safe: false, Reason: "VM active"},
			{Status: "ok", Safe: true, Kind: "drained"},
			{Status: "ok", Safe: true, Kind: "drained"},
		},
	}
	srv := &cdServer{
		stagingDir:    stgDir,
		prodDir:       prodDir,
		promoteScript: "/bin/promote-prod.sh",
		safePoint:     sp,
		runner: fakeCmdRunnerFunc(func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			_ = os.WriteFile(filepath.Join(prodDir, "VERSION"), []byte(stgVer+"\n"), 0o644)
			return []byte("ok\n"), nil
		}),
	}
	h := srv.handler()

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/promote-prod", strings.NewReader(`{"drain":false}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("unsafe immediate promote = %d, want 409", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/safe-point", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /safe-point = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/promote-prod", strings.NewReader(`{"drain":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("safe immediate promote = %d (%s)", rec.Code, rec.Body.String())
	}

	// 5. Cancel while PromoteStatePromoting -> 409, and failed swap records PromoteStateFailed.
	coord := srv.ensurePromoter()
	coord.mu.Lock()
	coord.state = PromoteStatePromoting
	coord.mu.Unlock()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/cancel-promote", http.NoBody))
	if rec.Code != http.StatusConflict {
		t.Fatalf("cancel while promoting = %d, want 409", rec.Code)
	}
	srv.finishPromotionAttempt(coord, "", errors.New("swap failed"))
	if snap := coord.snapshot(); snap.State != PromoteStateFailed || snap.LastPromoteError != "swap failed" {
		t.Fatalf("failed snapshot = %+v", snap)
	}
	if got := shortVersionLabel("v1"); got != "v1" {
		t.Fatalf("shortVersionLabel = %q", got)
	}
}
