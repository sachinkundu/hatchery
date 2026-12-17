package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatchet-dev/hatchet/sdks/go/features"

	"hatchery/internal/cockpit"
	"hatchery/internal/linear"
	"hatchery/internal/trajectory"
)

type fakeTenantClient struct {
	runs    []cockpit.RawRun
	byID    map[string]cockpit.RawRun
	listErr error
	getErr  error
}

func (f *fakeTenantClient) ListRuns(_ context.Context, _ time.Time) ([]cockpit.RawRun, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.runs, nil
}

func (f *fakeTenantClient) GetRun(_ context.Context, runID string) (cockpit.RawRun, error) {
	if f.getErr != nil {
		return cockpit.RawRun{}, f.getErr
	}
	run, ok := f.byID[runID]
	if !ok {
		return cockpit.RawRun{}, errDemoRunNotFound
	}
	return run, nil
}

type fakeRunStreamSubscriber struct {
	mu           sync.Mutex
	recent       []StreamRecord
	streamEvents []StreamRecord
	lastEnv      string
	lastRunID    string
	lastCursor   string
	blockAfter   bool
	cancelled    chan struct{}
}

func (f *fakeRunStreamSubscriber) RecentRunEvents(_ context.Context, env, runID string, _ int) ([]StreamRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastEnv = env
	f.lastRunID = runID
	return append([]StreamRecord(nil), f.recent...), nil
}

func (f *fakeRunStreamSubscriber) SubscribeRun(ctx context.Context, env, runID, cursor string) iter.Seq2[StreamRecord, error] {
	f.mu.Lock()
	f.lastEnv = env
	f.lastRunID = runID
	f.lastCursor = cursor
	events := append([]StreamRecord(nil), f.streamEvents...)
	blockAfter := f.blockAfter
	cancelled := f.cancelled
	f.mu.Unlock()

	return func(yield func(StreamRecord, error) bool) {
		after := parseCursorSeq(cursor)
		for _, rec := range events {
			if parseCursorSeq(rec.Cursor) <= after {
				continue
			}
			if !yield(rec, nil) {
				return
			}
		}
		if blockAfter {
			<-ctx.Done()
			if cancelled != nil {
				close(cancelled)
			}
		}
	}
}

func newTestCockpitStore(t *testing.T, withStaging bool) *cockpit.Store {
	t.Helper()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-10 * time.Minute)

	prodProjects := make(map[string]linear.ProjectConfig, 104)
	for i := 1; i <= 102; i++ {
		name := fmt.Sprintf("svc-%03d", i)
		prodProjects[name] = linear.ProjectConfig{Repo: "voxdez/" + name, CodeRunner: "firecracker", Env: "prod"}
	}
	prodProjects["hatchery"] = linear.ProjectConfig{Repo: "sachinkundu/hatchery", CodeRunner: "firecracker", Env: "prod"}
	prodProjects["polestr"] = linear.ProjectConfig{Repo: "sachinkundu/polestr", CodeRunner: "macos", Env: "prod"}

	prodRun := cockpit.RawRun{
		RunID:     "run-prod-1",
		Workflow:  "dev-flow",
		Status:    "RUNNING",
		CreatedAt: started,
		StartedAt: &started,
		Input: map[string]any{
			"issue_id": "SAC-345",
			"repo":     "sachinkundu/hatchery",
			"title":    "Rootfs overlay cache",
		},
		Tasks: []cockpit.RawTaskRun{
			{TaskID: "t-des", TaskName: "design-and-review", Status: "RUNNING", CreatedAt: started, StartedAt: &started},
		},
	}
	prodRun2 := cockpit.RawRun{
		RunID:     "run-prod-2",
		Workflow:  "bug-flow",
		Status:    "QUEUED",
		CreatedAt: now.Add(-2 * time.Minute),
		Input: map[string]any{
			"issue_id": "SAC-390",
			"repo":     "voxdez/svc-050",
			"title":    "Fix VAT rounding",
		},
	}

	var stagingClient cockpit.TenantClient
	var stagingProjects map[string]linear.ProjectConfig
	if withStaging {
		stgRun := cockpit.RawRun{
			RunID:     "run-stg-1",
			Workflow:  "dev-flow",
			Status:    "RUNNING",
			CreatedAt: started,
			StartedAt: &started,
			Input: map[string]any{
				"issue_id":    "SAC-450",
				"repo":        "sachinkundu/hatchery-ios-test",
				"title":       "Staging iOS canary",
				"code_runner": "macos",
			},
		}
		stagingClient = &fakeTenantClient{
			runs: []cockpit.RawRun{stgRun},
			byID: map[string]cockpit.RawRun{stgRun.RunID: stgRun},
		}
		stagingProjects = map[string]linear.ProjectConfig{
			"hatchery-ios-test": {Repo: "sachinkundu/hatchery-ios-test", CodeRunner: "macos", Env: "staging"},
		}
	}

	return cockpit.NewStore(cockpit.StoreConfig{
		ProdClient: &fakeTenantClient{
			runs: []cockpit.RawRun{prodRun, prodRun2},
			byID: map[string]cockpit.RawRun{prodRun.RunID: prodRun, prodRun2.RunID: prodRun2},
		},
		StagingClient:   stagingClient,
		ProdProjects:    prodProjects,
		StagingProjects: stagingProjects,
		Now:             func() time.Time { return now },
	})
}

func TestFloorRunAndStaticEndpoints_DualTenantAndStreamFolding(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	mustJSON := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}

	exitZero := 0
	sub := &fakeRunStreamSubscriber{
		recent: []StreamRecord{
			{
				Cursor: "10",
				Payload: mustJSON(cockpit.StreamEnvelope{
					Type:      cockpit.EventActivity,
					Timestamp: now.Add(-10 * time.Second),
					Activity: &cockpit.ActivityItem{
						Kind:     trajectory.SemanticVerify,
						Summary:  "openspec validate sac-345 --strict",
						Command:  "openspec validate sac-345 --strict",
						ExitCode: &exitZero,
					},
				}),
			},
			{
				Cursor: "11",
				Payload: mustJSON(cockpit.StreamEnvelope{
					Type:      cockpit.EventLedgerStep,
					Phase:     "design",
					Timestamp: now.Add(-5 * time.Second),
					LedgerStep: &cockpit.LedgerStepPayload{
						Phase:   "design",
						StepID:  "step-adv",
						Title:   "Adversary Review — Running now",
						State:   "running",
						Model:   "melious/glm-5.3",
						CostUSD: 0.04,
					},
				}),
			},
			{
				Cursor: "12",
				Payload: mustJSON(cockpit.StreamEnvelope{
					Type:      cockpit.EventAdversaryFindings,
					Phase:     "design",
					Timestamp: now.Add(-4 * time.Second),
					AdversaryFindings: &cockpit.AdversaryFindingsPayload{
						Phase:   "design",
						StepID:  "step-adv",
						Model:   "melious/glm-5.3",
						Verdict: "revise",
						Findings: []trajectory.VerdictFinding{
							{Severity: "high", Path: "overlay.go", Line: 42, Message: "Handle ENOSPC"},
						},
					},
				}),
			},
			{
				Cursor: "13",
				Payload: mustJSON(cockpit.StreamEnvelope{
					Type:      cockpit.EventCostUpdate,
					Phase:     "design",
					Timestamp: now.Add(-3 * time.Second),
					CostUpdate: &cockpit.CostUpdatePayload{
						Phase:        "design",
						StepID:       "step-adv",
						Model:        "melious/glm-5.3",
						StepCostUSD:  0.06,
						TotalCostUSD: 0.38,
						TotalTokens:  142000,
					},
				}),
			},
			{
				Cursor: "14",
				Payload: mustJSON(cockpit.StreamEnvelope{
					Type:      cockpit.EventHeartbeat,
					Timestamp: now.Add(-2 * time.Second),
					Heartbeat: &cockpit.HeartbeatPayload{
						State:       cockpit.HeartbeatThinking,
						IdleSeconds: 22,
						VMHealthy:   true,
					},
				}),
			},
		},
	}

	srv := newCockpitServer(cockpitServerOptions{
		Store:   newTestCockpitStore(t, true),
		Streams: sub,
		Auth:    newAuthenticator(nil, nil, false, false),
		Now:     func() time.Time { return now },
	})
	h := srv.handler()

	// Static assets served cleanly when authenticated.
	for _, assetPath := range []string{"/", "/styles.css", "/motion.css", "/models-drawer.css", "/app.js", "/stream-motion.js", "/models-drawer.js"} {
		req := httptest.NewRequest(http.MethodGet, assetPath, http.NoBody)
		req.Header.Set(headerTailscaleUserLogin, "user@example.com")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", assetPath, rec.Code)
		}
	}

	// Floor Prod with 104 projects and query filter.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/floor?env=prod&q=vat", http.NoBody)
	req.Header.Set(headerTailscaleUserLogin, "user@example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/floor = %d (%s)", rec.Code, rec.Body.String())
	}
	var floor cockpit.FloorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &floor); err != nil {
		t.Fatalf("decode floor: %v", err)
	}
	if floor.TotalProjects != 104 || len(floor.ActiveQueued) != 1 || floor.ActiveQueued[0].IssueID != "SAC-390" {
		t.Errorf("unexpected prod floor: total=%d active=%+v", floor.TotalProjects, floor.ActiveQueued)
	}

	// Floor Staging isolated to staging tenant.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/floor?env=staging", http.NoBody)
	req.Header.Set(headerTailscaleUserLogin, "user@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET staging floor = %d", rec.Code)
	}
	var stgFloor cockpit.FloorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &stgFloor); err != nil {
		t.Fatalf("decode staging floor: %v", err)
	}
	if stgFloor.Env != "staging" || len(stgFloor.ActiveQueued) != 1 || stgFloor.ActiveQueued[0].IssueID != "SAC-450" {
		t.Errorf("unexpected staging floor: %+v", stgFloor)
	}

	// Run detail folds stream events and sets latest_cursor.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/runs/run-prod-1?env=prod", http.NoBody)
	req.Header.Set(headerTailscaleUserLogin, "user@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs/run-prod-1 = %d (%s)", rec.Code, rec.Body.String())
	}
	var detail cockpit.RunDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode run detail: %v", err)
	}
	if detail.LatestCursor != "14" {
		t.Errorf("LatestCursor = %q, want 14", detail.LatestCursor)
	}
	if detail.TotalCostUSD != 0.38 || detail.TotalTokens != 142000 || detail.TotalTokensLabel != "142K TOK" {
		t.Errorf("cost/tokens = %.2f / %d (%s)", detail.TotalCostUSD, detail.TotalTokens, detail.TotalTokensLabel)
	}
	if detail.HeartbeatState != "thinking" || detail.HeartbeatAgeSeconds != 22 {
		t.Errorf("heartbeat = %q / %.1f", detail.HeartbeatState, detail.HeartbeatAgeSeconds)
	}
	if len(detail.LiveActivity) != 1 || detail.LiveActivity[0].Kind != "VERIFY" {
		t.Errorf("LiveActivity = %+v", detail.LiveActivity)
	}

	// Unknown API endpoint returns 404 JSON, not HTML.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/does-not-exist", http.NoBody)
	req.Header.Set(headerTailscaleUserLogin, "user@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Errorf("unknown API route = %d CT=%q", rec.Code, rec.Header().Get("Content-Type"))
	}

	// Unconfigured staging returns 503.
	prodOnly := newCockpitServer(cockpitServerOptions{
		Store: newTestCockpitStore(t, false),
		Auth:  newAuthenticator(nil, nil, true, false),
	})
	rec = httptest.NewRecorder()
	prodOnly.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/floor?env=staging", http.NoBody))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("unconfigured staging floor = %d, want 503", rec.Code)
	}
}

func TestStreamRunSSE_CursorReplayLastEventIDAndDisconnect(t *testing.T) {
	t.Parallel()

	cancelled := make(chan struct{})
	sub := &fakeRunStreamSubscriber{
		streamEvents: []StreamRecord{
			{Cursor: "1", Payload: []byte(`{"cursor":1,"type":"activity","activity":{"kind":"FOCUS","summary":"one"}}`)},
			{Cursor: "2", Payload: []byte(`{"cursor":2,"type":"activity","activity":{"kind":"READ","summary":"two"}}`)},
			{Cursor: "3", Payload: []byte(`{"cursor":3,"type":"activity","activity":{"kind":"VERIFY","summary":"three"}}`)},
		},
		blockAfter: true,
		cancelled:  cancelled,
	}

	srv := newCockpitServer(cockpitServerOptions{
		Store:             newTestCockpitStore(t, true),
		Streams:           sub,
		Auth:              newAuthenticator(nil, nil, false, false),
		HeartbeatInterval: 10 * time.Second,
	})
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	// Last-Event-ID takes precedence over ?cursor= query parameter.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/stream/runs/run-prod-1?env=prod&cursor=1", http.NoBody)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set(headerTailscaleUserLogin, "user@example.com")
	req.Header.Set("Last-Event-ID", "2")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do SSE request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if resp.Header.Get("Cache-Control") != "no-cache" || resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Errorf("SSE headers = Cache-Control:%q X-Accel-Buffering:%q", resp.Header.Get("Cache-Control"), resp.Header.Get("X-Accel-Buffering"))
	}

	frame := readNextSSEFrame(t, bufio.NewReader(resp.Body))
	if frame.id != "3" || frame.event != "cockpit" || !strings.Contains(frame.data, `"three"`) {
		t.Fatalf("unexpected replayed SSE frame: %+v", frame)
	}

	// Disconnect client and verify subscriber context terminates cleanly without goroutine leaks.
	cancel()
	_ = resp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE subscriber cancellation on client disconnect")
	}

	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.lastCursor != "2" || sub.lastRunID != "run-prod-1" || sub.lastEnv != "prod" {
		t.Errorf("subscriber args = env:%q run:%q cursor:%q", sub.lastEnv, sub.lastRunID, sub.lastCursor)
	}
}

func TestStreamFloorSSE_InitialSnapshotAndHeartbeat(t *testing.T) {
	t.Parallel()

	srv := newCockpitServer(cockpitServerOptions{
		Store:             newTestCockpitStore(t, true),
		Auth:              newAuthenticator(nil, nil, true, false),
		FloorPollInterval: 40 * time.Millisecond,
		HeartbeatInterval: 30 * time.Millisecond,
	})
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/stream/floor?env=prod", http.NoBody)
	if err != nil {
		t.Fatalf("new floor SSE request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("floor SSE request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("floor SSE status = %d, want 200", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	first := readNextSSEFrame(t, reader)
	if first.event != "floor" || !strings.Contains(first.data, `"total_projects":104`) {
		t.Fatalf("first floor SSE frame = %+v", first)
	}

	sawHeartbeat := false
	for range 6 {
		f := readNextSSEFrame(t, reader)
		if f.event == "heartbeat" {
			sawHeartbeat = true
			break
		}
	}
	if !sawHeartbeat {
		t.Fatal("expected heartbeat SSE event on /api/v1/stream/floor")
	}
}

type fakeHatchetStreamsAPI struct {
	meta       *features.StreamTopicMetadata
	events     []features.StreamEvent
	lastTopic  string
	optApplied bool
}

func (f *fakeHatchetStreamsAPI) TopicMetadata(_ context.Context, topic string, _ ...features.StreamCallOpt) (*features.StreamTopicMetadata, error) {
	f.lastTopic = topic
	return f.meta, nil
}

func (f *fakeHatchetStreamsAPI) Subscribe(_ context.Context, topic string, opts ...features.StreamCallOpt) iter.Seq2[features.StreamEvent, error] {
	f.lastTopic = topic
	f.optApplied = len(opts) > 0
	return func(yield func(features.StreamEvent, error) bool) {
		for _, ev := range f.events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestHatchetStreamSubscriberAdapter(t *testing.T) {
	t.Parallel()

	latest := "c-2"
	api := &fakeHatchetStreamsAPI{
		meta: &features.StreamTopicMetadata{
			Topic:        "cockpit:run:abc-123",
			MessageCount: 2,
			LatestCursor: &latest,
		},
		events: []features.StreamEvent{
			{Cursor: "c-1", Payload: []byte(`{"type":"heartbeat"}`)},
			{Cursor: "c-2", Payload: []byte(`{"type":"heartbeat"}`)},
			{Cursor: "c-3", Payload: []byte(`{"type":"heartbeat"}`)},
		},
	}

	sub := &hatchetStreamSubscriber{prod: api}
	recent, err := sub.RecentRunEvents(context.Background(), "prod", "abc-123", 10)
	if err != nil {
		t.Fatalf("RecentRunEvents: %v", err)
	}
	if api.lastTopic != "cockpit:run:abc-123" || len(recent) != 2 || recent[1].Cursor != "c-2" {
		t.Fatalf("RecentRunEvents = topic:%q records:%+v", api.lastTopic, recent)
	}

	var got []StreamRecord
	for rec, subErr := range sub.SubscribeRun(context.Background(), "prod", "abc-123", "c-1") {
		if subErr != nil {
			t.Fatalf("SubscribeRun err: %v", subErr)
		}
		got = append(got, rec)
	}
	if !api.optApplied || len(got) != 3 {
		t.Fatalf("SubscribeRun optApplied=%v got=%d", api.optApplied, len(got))
	}
}

type sseFrame struct {
	id    string
	event string
	data  string
}

func readNextSSEFrame(t *testing.T, reader *bufio.Reader) sseFrame {
	t.Helper()
	var frame sseFrame
	var dataParts []string

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF && (frame.event != "" || len(dataParts) > 0) {
				break
			}
			t.Fatalf("read SSE line: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if frame.event != "" || frame.id != "" || len(dataParts) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "id:"):
			frame.id = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "event:"):
			frame.event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataParts = append(dataParts, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	frame.data = strings.Join(dataParts, "\n")
	return frame
}

func TestZeroSecretLeakageInHTTPResponses(t *testing.T) {
	t.Parallel()

	const secretSentinel = "Bearer sk-mel-super-secret-hatchet-token-999"
	store := cockpit.NewStore(cockpit.StoreConfig{
		ProdClient: &fakeTenantClient{
			listErr: fmt.Errorf("upstream auth failed: %s", secretSentinel),
			getErr:  fmt.Errorf("upstream auth failed: %s", secretSentinel),
		},
	})
	srv := newCockpitServer(cockpitServerOptions{
		Store:      store,
		Auth:       newAuthenticator(nil, []string{"admin@example.com"}, false, false),
		ModelsFile: t.TempDir() + "/models.json",
	})
	h := srv.handler()

	paths := []string{
		"/healthz",
		"/api/v1/floor?env=prod",
		"/api/v1/runs/run-1?env=prod",
		"/api/v1/models?env=prod",
	}
	for _, p := range paths {
		req := httptest.NewRequest(http.MethodGet, p, http.NoBody)
		req.Header.Set(headerTailscaleUserLogin, "admin@example.com")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), secretSentinel) || strings.Contains(rec.Body.String(), "sk-mel-") {
			t.Fatalf("GET %s leaked secret in response body: %s", p, rec.Body.String())
		}
	}
}

func TestEdgeCases_ValidationFoldingAndStreamErrors(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	srv := newCockpitServer(cockpitServerOptions{
		Store:      newTestCockpitStore(t, false),
		Auth:       newAuthenticator(nil, []string{"admin@example.com"}, true, false),
		ModelsFile: t.TempDir() + "/models.json",
	})
	h := srv.handler()

	// Invalid env returns 400 across all env-scoped routes.
	for _, p := range []string{
		"/api/v1/floor?env=qa",
		"/api/v1/runs/run-prod-1?env=qa",
		"/api/v1/stream/floor?env=qa",
		"/api/v1/stream/runs/run-prod-1?env=qa",
		"/api/v1/models?env=qa",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, http.NoBody))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", p, rec.Code)
		}
	}

	// Unconfigured staging / nil stream subscriber returns 503.
	for _, p := range []string{
		"/api/v1/stream/runs/run-1?env=staging",
		"/api/v1/stream/runs/run-1?env=prod",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, http.NoBody))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s = %d, want 503", p, rec.Code)
		}
	}

	// Non-GET/HEAD on static asset handler returns 405.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", http.NoBody))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST / = %d, want 405", rec.Code)
	}

	// Malformed JSON and negative expected_version on PUT /api/v1/admin/models -> 400.
	for _, body := range []string{"{not-json", `{"expected_version":-1}`, `{"unknown_field":1}`} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("PUT invalid body %q = %d, want 400", body, rec.Code)
		}
	}

	// Fold step update + phase transition + heartbeat timestamp fallback + non-matching findings append.
	detail := cockpit.RunDetail{
		ActivePhase: "design",
		Phases: []cockpit.PhaseDetail{
			{
				Key:    "design",
				Label:  "DESIGN",
				Status: "active",
				Steps:  []cockpit.LedgerStepView{{ID: "s1", Title: "Draft", State: "active"}},
			},
			{Key: "specs", Label: "SPECS", Status: "pending"},
		},
	}
	mustMarshal := func(v any) []byte {
		b, _ := json.Marshal(v)
		return b
	}
	foldStreamEvents(&detail, []StreamRecord{
		{
			Cursor: "1",
			Payload: mustMarshal(cockpit.StreamEnvelope{
				Type:      cockpit.EventLedgerStep,
				Phase:     "design",
				Timestamp: now,
				LedgerStep: &cockpit.LedgerStepPayload{
					StepID:          "s1",
					Title:           "Drafted design.md",
					Subtitle:        "Updated",
					State:           "completed",
					DurationSeconds: 120,
					Model:           "ultra/gemini-4-carbon-high",
					CostUSD:         0.15,
				},
			}),
		},
		{
			Cursor: "2",
			Payload: mustMarshal(cockpit.StreamEnvelope{
				Type:      cockpit.EventAdversaryFindings,
				Phase:     "design",
				Timestamp: now,
				AdversaryFindings: &cockpit.AdversaryFindingsPayload{
					Model:   "melious/glm-5.3",
					Verdict: "revise",
					CostUSD: 0.04,
					Findings: []trajectory.VerdictFinding{
						{Severity: "medium", Message: "Add timeout"},
					},
				},
			}),
		},
		{
			Cursor: "3",
			Payload: mustMarshal(cockpit.StreamEnvelope{
				Type:      cockpit.EventPhaseTransition,
				Timestamp: now,
				PhaseTransition: &cockpit.PhaseTransitionPayload{
					Phase: "specs",
					State: "running",
				},
			}),
		},
		{
			Cursor: "4",
			Payload: mustMarshal(cockpit.StreamEnvelope{
				Type:      cockpit.EventHeartbeat,
				Timestamp: now.Add(-3 * time.Second),
				Heartbeat: &cockpit.HeartbeatPayload{State: cockpit.HeartbeatLive, VMHealthy: true},
			}),
		},
	}, now)

	if detail.ActivePhase != "specs" || detail.Phases[1].Status != "active" {
		t.Errorf("phase transition failed: active=%q status=%q", detail.ActivePhase, detail.Phases[1].Status)
	}
	if detail.Phases[0].Steps[0].State != "done" || len(detail.Phases[0].Steps) != 2 || len(detail.Phases[0].Steps[1].Findings) != 1 {
		t.Errorf("folded design steps = %+v", detail.Phases[0].Steps)
	}
	if detail.HeartbeatState != "live" || detail.HeartbeatAgeSeconds != 3.0 {
		t.Errorf("folded heartbeat = %q %.1f", detail.HeartbeatState, detail.HeartbeatAgeSeconds)
	}
	if normalizeFoldedStepState("failed") != "failed" || normalizeFoldedStepState("queued") != "pending" || normalizeFoldedStepState("unknown") != "" {
		t.Errorf("unexpected normalizeFoldedStepState behavior")
	}
}

type fakePublishTimeSubscriber struct {
	*fakeRunStreamSubscriber
	pubTimes map[string]time.Time
}

func (f *fakePublishTimeSubscriber) LatestRunPublishTime(_ context.Context, env, runID string) (time.Time, bool) {
	ts, ok := f.pubTimes[env+":"+runID]
	return ts, ok
}

func TestFloorStreamHeartbeatHydration(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-150 * time.Second)
	activeRun := cockpit.RawRun{
		RunID:     "run-long-active",
		Workflow:  "dev-flow",
		Status:    "RUNNING",
		CreatedAt: started,
		StartedAt: &started,
		Input: map[string]any{
			"issue_id": "SAC-419",
			"repo":     "sachinkundu/hatchery",
			"title":    "Long-running design-and-review task",
		},
		Tasks: []cockpit.RawTaskRun{
			{
				TaskID:    "t-design",
				TaskName:  "design-and-review",
				Status:    "RUNNING",
				CreatedAt: started,
				StartedAt: &started,
			},
		},
	}

	store := cockpit.NewStore(cockpit.StoreConfig{
		ProdClient: &fakeTenantClient{
			runs: []cockpit.RawRun{activeRun},
			byID: map[string]cockpit.RawRun{activeRun.RunID: activeRun},
		},
		ProdProjects: map[string]linear.ProjectConfig{
			"hatchery": {Repo: "sachinkundu/hatchery", CodeRunner: "firecracker", Env: "prod"},
		},
		Now: func() time.Time { return now },
	})

	// Confirm the raw store projection would falsely report "stalled" at 150s without stream hydration.
	rawFloor, err := store.Floor(context.Background(), cockpit.FloorFilter{Env: cockpit.EnvProd})
	if err != nil {
		t.Fatalf("raw store.Floor: %v", err)
	}
	if len(rawFloor.ActiveQueued) != 1 || rawFloor.ActiveQueued[0].HeartbeatState != "stalled" {
		t.Fatalf("expected raw floor to project stalled, got %+v", rawFloor.ActiveQueued)
	}

	sub := &fakePublishTimeSubscriber{
		fakeRunStreamSubscriber: &fakeRunStreamSubscriber{},
		pubTimes: map[string]time.Time{
			"prod:run-long-active": now.Add(-2 * time.Second),
		},
	}
	srv := newCockpitServer(cockpitServerOptions{
		Store:             store,
		Streams:           sub,
		Auth:              newAuthenticator(nil, nil, true, false),
		Now:               func() time.Time { return now },
		FloorPollInterval: 50 * time.Millisecond,
		HeartbeatInterval: 10 * time.Second,
	})
	h := srv.handler()

	// 1. GET /api/v1/floor hydrates active heartbeat to "live" with age <= 5s.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/floor?env=prod", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/floor = %d (%s)", rec.Code, rec.Body.String())
	}
	var floor cockpit.FloorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &floor); err != nil {
		t.Fatalf("decode /api/v1/floor: %v", err)
	}
	if len(floor.ActiveQueued) != 1 {
		t.Fatalf("ActiveQueued len = %d, want 1", len(floor.ActiveQueued))
	}
	row := floor.ActiveQueued[0]
	if row.HeartbeatState != "live" || row.HeartbeatAgeSeconds > 5 {
		t.Errorf("GET /api/v1/floor heartbeat = %q (%.1fs), want live (<=5s)", row.HeartbeatState, row.HeartbeatAgeSeconds)
	}

	// 2. GET /api/v1/stream/floor hydrates active heartbeat to "live" with age <= 5s.
	ts := httptest.NewServer(h)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/stream/floor?env=prod", http.NoBody)
	if err != nil {
		t.Fatalf("new floor SSE request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("floor SSE request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("floor SSE status = %d, want 200", resp.StatusCode)
	}
	frame := readNextSSEFrame(t, bufio.NewReader(resp.Body))
	if frame.event != "floor" {
		t.Fatalf("SSE event = %q, want floor", frame.event)
	}
	var sseFloor cockpit.FloorResponse
	if err := json.Unmarshal([]byte(frame.data), &sseFloor); err != nil {
		t.Fatalf("decode floor SSE frame: %v", err)
	}
	if len(sseFloor.ActiveQueued) != 1 {
		t.Fatalf("SSE ActiveQueued len = %d, want 1", len(sseFloor.ActiveQueued))
	}
	sseRow := sseFloor.ActiveQueued[0]
	if sseRow.HeartbeatState != "live" || sseRow.HeartbeatAgeSeconds > 5 {
		t.Errorf("GET /api/v1/stream/floor heartbeat = %q (%.1fs), want live (<=5s)", sseRow.HeartbeatState, sseRow.HeartbeatAgeSeconds)
	}
}

func TestLatestRunPublishTime_HatchetAndDemo(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	pubAt := now.Add(-3 * time.Second)
	latest := "c-2"

	// Direct LastPublishedAt path.
	apiDirect := &fakeHatchetStreamsAPI{
		meta: &features.StreamTopicMetadata{
			Topic:           "cockpit:run:run-direct",
			MessageCount:    2,
			LatestCursor:    &latest,
			LastPublishedAt: &pubAt,
		},
	}
	subDirect := &hatchetStreamSubscriber{prod: apiDirect}
	gotAt, ok := subDirect.LatestRunPublishTime(context.Background(), cockpit.EnvProd, "run-direct")
	if !ok || !gotAt.Equal(pubAt) {
		t.Fatalf("direct LatestRunPublishTime = (%v, %v), want (%v, true)", gotAt, ok, pubAt)
	}

	// Fallback to RecentRunEvents when LastPublishedAt is nil but MessageCount > 0.
	fallbackAt := now.Add(-4 * time.Second)
	apiFallback := &fakeHatchetStreamsAPI{
		meta: &features.StreamTopicMetadata{
			Topic:        "cockpit:run:run-fallback",
			MessageCount: 2,
			LatestCursor: &latest,
		},
		events: []features.StreamEvent{
			{Cursor: "c-1", Payload: []byte(`{"type":"heartbeat"}`), CreatedAt: now.Add(-20 * time.Second)},
			{Cursor: "c-2", Payload: []byte(`{"type":"heartbeat"}`), CreatedAt: fallbackAt},
		},
	}
	subFallback := &hatchetStreamSubscriber{prod: apiFallback}
	gotFallback, ok := subFallback.LatestRunPublishTime(context.Background(), cockpit.EnvProd, "run-fallback")
	if !ok || !gotFallback.Equal(fallbackAt) {
		t.Fatalf("fallback LatestRunPublishTime = (%v, %v), want (%v, true)", gotFallback, ok, fallbackAt)
	}

	// Demo hub returns seeded publish timestamp and false for unknown runs.
	hub := newDemoStreamHub(func() time.Time { return now }, time.Second)
	demoAt, ok := hub.LatestRunPublishTime(context.Background(), cockpit.EnvProd, demoRunSAC345)
	if !ok || !demoAt.Equal(now.Add(-2*time.Second)) {
		t.Fatalf("demo LatestRunPublishTime = (%v, %v), want (%v, true)", demoAt, ok, now.Add(-2*time.Second))
	}
	if _, ok := hub.LatestRunPublishTime(context.Background(), cockpit.EnvProd, "unknown-run"); ok {
		t.Errorf("expected ok=false for unknown demo run")
	}
}

func TestFoldStreamEvents_MultiSandboxStepCostAndTokenRollup(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	mustJSON := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}

	detail := cockpit.RunDetail{
		ActivePhase: "proposal",
		Phases: []cockpit.PhaseDetail{
			{Key: "proposal", Label: "Proposal", Status: "done"},
			{Key: "design", Label: "Design", Status: "done"},
			{Key: "implement", Label: "Implement", Status: "active"},
		},
	}

	records := []StreamRecord{
		{
			Cursor: "1",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventLedgerStep,
				Phase:     "proposal",
				Timestamp: now.Add(-10 * time.Minute),
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:   "proposal",
					StepID:  "propose-draft",
					Title:   "Draft proposal.md",
					State:   "done",
					Model:   "ultra/gemini-4-carbon-high",
					CostUSD: 0.12,
				},
			}),
		},
		{
			Cursor: "2",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventCostUpdate,
				Phase:     "proposal",
				Timestamp: now.Add(-9 * time.Minute),
				CostUpdate: &cockpit.CostUpdatePayload{
					Phase:       "proposal",
					StepID:      "propose-draft",
					Model:       "ultra/gemini-4-carbon-high",
					StepCostUSD: 0.14,
					TotalTokens: 32000,
				},
			}),
		},
		{
			Cursor: "3",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventLedgerStep,
				Phase:     "design",
				Timestamp: now.Add(-6 * time.Minute),
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:   "design",
					StepID:  "design-draft",
					Title:   "Draft design.md",
					State:   "done",
					Model:   "ultra/gemini-4-carbon-high",
					CostUSD: 0.21,
				},
			}),
		},
		{
			Cursor: "4",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventCostUpdate,
				Phase:     "design",
				Timestamp: now.Add(-5 * time.Minute),
				CostUpdate: &cockpit.CostUpdatePayload{
					Phase:       "design",
					StepID:      "design-draft",
					Model:       "ultra/gemini-4-carbon-high",
					StepCostUSD: 0.21,
					TotalTokens: 45000,
				},
			}),
		},
		// Higher update for the same StepID must replace rather than double-count tokens.
		{
			Cursor: "5",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventCostUpdate,
				Phase:     "design",
				Timestamp: now.Add(-4 * time.Minute),
				CostUpdate: &cockpit.CostUpdatePayload{
					Phase:       "design",
					StepID:      "design-draft",
					Model:       "ultra/gemini-4-carbon-high",
					StepCostUSD: 0.25,
					TotalTokens: 58000,
				},
			}),
		},
		{
			Cursor: "6",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventAdversaryFindings,
				Phase:     "design",
				Timestamp: now.Add(-3 * time.Minute),
				AdversaryFindings: &cockpit.AdversaryFindingsPayload{
					Phase:   "design",
					StepID:  "design-review",
					Model:   "melious/glm-5.3",
					Verdict: "approve",
					CostUSD: 0.09,
					Summary: "Approved",
				},
			}),
		},
		{
			Cursor: "7",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventLedgerStep,
				Phase:     "implement",
				Timestamp: now.Add(-2 * time.Minute),
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:  "implement",
					StepID: "apply-change",
					Title:  "Implement tasks",
					State:  "active",
				},
			}),
		},
		{
			Cursor: "8",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventCostUpdate,
				Phase:     "implement",
				Timestamp: now.Add(-1 * time.Minute),
				CostUpdate: &cockpit.CostUpdatePayload{
					Phase:       "implement",
					StepID:      "apply-change",
					Model:       "ultra/gemini-4-neon-high",
					StepCostUSD: 0.37,
					TotalTokens: 70000,
				},
			}),
		},
	}

	// Add 230 activity events to confirm LiveActivity stays capped at 200 while folding retains all 500-window costs.
	for i := range 230 {
		records = append(records, StreamRecord{
			Cursor: fmt.Sprintf("%d", 9+i),
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventActivity,
				Timestamp: now.Add(-time.Duration(230-i) * time.Second),
				Activity: &cockpit.ActivityItem{
					Kind:    trajectory.SemanticFocus,
					Summary: fmt.Sprintf("step activity %d", i),
				},
			}),
		})
	}

	foldStreamEvents(&detail, records, now)

	// Summed step costs: 0.14 + 0.25 + 0.09 + 0.37 = 0.85
	if detail.TotalCostUSD != 0.85 {
		t.Errorf("TotalCostUSD = %.2f, want 0.85", detail.TotalCostUSD)
	}
	// Summed distinct step max tokens: 32000 + 58000 + 70000 = 160000
	if detail.TotalTokens != 160000 || detail.TotalTokensLabel != "160K TOK" {
		t.Errorf("TotalTokens = %d (%q), want 160000 (\"160K TOK\")", detail.TotalTokens, detail.TotalTokensLabel)
	}
	if len(detail.LiveActivity) != maxLiveActivityEntries {
		t.Errorf("len(LiveActivity) = %d, want %d", len(detail.LiveActivity), maxLiveActivityEntries)
	}
	if detail.LiveActivity[0].Summary != "step activity 30" || detail.LiveActivity[len(detail.LiveActivity)-1].Summary != "step activity 229" {
		t.Errorf("LiveActivity window = [%q .. %q], want newest 200 entries", detail.LiveActivity[0].Summary, detail.LiveActivity[len(detail.LiveActivity)-1].Summary)
	}
}

func TestFloorAndRunEndpoints_InFlightProposalPRWaitingGate(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 14, 5, 0, 0, time.UTC)
	started := now.Add(-20 * time.Minute)
	intakeFinished := started.Add(8 * time.Second)
	waitingAt := now.Add(-6 * time.Minute)
	prURL := "https://forgejo.example.com/sachin/polestr/pulls/17"

	mustJSON := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}

	run := cockpit.RawRun{
		RunID:      "0b720e10-4d97-430a-b7e7-9b3aa5fbbb4e",
		Workflow:   "dev-flow",
		Status:     "RUNNING",
		CreatedAt:  started,
		StartedAt:  &started,
		FinishedAt: &intakeFinished,
		Input: map[string]any{
			"issue_id": "SAC-349",
			"repo":     "sachin/polestr",
			"title":    "Slice 2.1: Bundled POSA 2026 Move Catalog",
		},
		Tasks: []cockpit.RawTaskRun{
			{
				TaskID:     "t-intake",
				TaskName:   "intake",
				Status:     "COMPLETED",
				CreatedAt:  started,
				StartedAt:  &started,
				FinishedAt: &intakeFinished,
				Output: map[string]any{
					"issue_id":     "SAC-349",
					"issue_url":    "https://linear.app/sachinkundu/issue/SAC-349",
					"repo":         "sachin/polestr",
					"code_runner":  "macos",
					"git_provider": "forgejo",
					"git_remote":   "https://forgejo.example.com/sachin/polestr.git",
				},
			},
			{
				TaskID:    "t-prop",
				TaskName:  "propose-and-review",
				Status:    "RUNNING",
				CreatedAt: intakeFinished,
				StartedAt: &intakeFinished,
			},
		},
	}

	store := cockpit.NewStore(cockpit.StoreConfig{
		ProdClient: &fakeTenantClient{
			runs: []cockpit.RawRun{run},
			byID: map[string]cockpit.RawRun{run.RunID: run},
		},
		ProdProjects: map[string]linear.ProjectConfig{
			"polestr": {
				Repo:        "sachin/polestr",
				CodeRunner:  "macos",
				Env:         "prod",
				GitProvider: "forgejo",
				GitRemote:   "https://forgejo.example.com/sachin/polestr.git",
			},
		},
		Now: func() time.Time { return now },
	})

	sub := &fakePublishTimeSubscriber{
		fakeRunStreamSubscriber: &fakeRunStreamSubscriber{
			recent: []StreamRecord{
				{
					Cursor: "1",
					Payload: mustJSON(cockpit.StreamEnvelope{
						Type:          cockpit.EventLedgerStep,
						WorkflowRunID: run.RunID,
						Phase:         "proposal",
						Timestamp:     started.Add(12 * time.Minute),
						LedgerStep: &cockpit.LedgerStepPayload{
							Phase:   "proposal",
							StepID:  "propose",
							Title:   "Draft proposal",
							State:   "done",
							Model:   "gemini-4-carbon-high",
							CostUSD: 3.43,
						},
					}),
				},
				{
					Cursor: "2",
					Payload: mustJSON(cockpit.StreamEnvelope{
						Type:          cockpit.EventLedgerStep,
						WorkflowRunID: run.RunID,
						Phase:         "proposal",
						Timestamp:     started.Add(13 * time.Minute),
						LedgerStep: &cockpit.LedgerStepPayload{
							Phase:   "proposal",
							StepID:  "proposal-review",
							Title:   "Review proposal",
							State:   "done",
							Model:   "melious/glm-5.3",
							CostUSD: 0.06,
						},
					}),
				},
				{
					Cursor: "3",
					Payload: mustJSON(cockpit.StreamEnvelope{
						Type:          cockpit.EventHeartbeat,
						WorkflowRunID: run.RunID,
						Phase:         "proposal",
						Timestamp:     waitingAt.Add(-5 * time.Second),
						Heartbeat:     &cockpit.HeartbeatPayload{State: cockpit.HeartbeatLive, VMHealthy: true},
					}),
				},
				{
					Cursor: "4",
					Payload: mustJSON(cockpit.StreamEnvelope{
						Type:          cockpit.EventPhaseTransition,
						WorkflowRunID: run.RunID,
						IssueID:       "SAC-349",
						Phase:         "proposal",
						Timestamp:     waitingAt,
						PhaseTransition: &cockpit.PhaseTransitionPayload{
							Phase:    "proposal",
							State:    "waiting",
							Status:   "Awaiting Proposal Approval",
							Task:     "propose-and-review",
							PRNumber: 17,
							PRURL:    prURL,
						},
					}),
				},
			},
		},
		pubTimes: map[string]time.Time{
			"prod:" + run.RunID: waitingAt,
		},
	}

	srv := newCockpitServer(cockpitServerOptions{
		Store:   store,
		Streams: sub,
		Auth:    newAuthenticator(nil, nil, true, false),
		Now:     func() time.Time { return now },
	})
	h := srv.handler()

	// 1. Floor surfaces SAC-349 in NeedsYou (NOT ActiveQueued / STALLED) with idle macOS/Linux slots.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/floor?env=prod", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/floor = %d (%s)", rec.Code, rec.Body.String())
	}
	var floor cockpit.FloorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &floor); err != nil {
		t.Fatalf("decode floor: %v", err)
	}
	if len(floor.ActiveQueued) != 0 || floor.Slots.MacOSIOS.Busy || floor.Slots.LinuxVM.Busy {
		t.Fatalf("expected SAC-349 out of ActiveQueued and slots idle, got active=%+v slots=%+v", floor.ActiveQueued, floor.Slots)
	}
	if len(floor.NeedsYou) != 1 || floor.NeedsYou[0].CTALabel != "Review PR #17" || floor.NeedsYou[0].CTAURL != prURL {
		t.Fatalf("NeedsYou = %+v", floor.NeedsYou)
	}

	// 2. RunDetail shows needs_you, Proposal #17 link, pruned synthetic wrapper step, and gate-wait-proposal step.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/runs/"+run.RunID+"?env=prod", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs = %d (%s)", rec.Code, rec.Body.String())
	}
	var detail cockpit.RunDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode run detail: %v", err)
	}
	if detail.RunState != "needs_you" || detail.HeartbeatState != "idle" || detail.ElapsedSeconds < 1100 {
		t.Fatalf("detail state=%q hb=%q elapsed=%.1f", detail.RunState, detail.HeartbeatState, detail.ElapsedSeconds)
	}
	if len(detail.Artifacts) < 2 || detail.Artifacts[1].Label != "Proposal #17" || detail.Artifacts[1].URL != prURL {
		t.Fatalf("detail Proposal artifact = %+v", detail.Artifacts)
	}
	propSteps := detail.Phases[0].Steps
	if len(propSteps) != 3 || propSteps[0].ID != "propose" || propSteps[1].ID != "proposal-review" || propSteps[2].ID != "gate-wait-proposal" || propSteps[2].State != "pending" {
		t.Fatalf("unexpected proposal phase steps (synthetic wrapper should be pruned): %+v", propSteps)
	}

	// 3. Folding feedback "running" removes gate-wait-proposal and restores active RunState; "done" completes gate step.
	foldStreamEvents(&detail, []StreamRecord{
		{
			Cursor: "5",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventPhaseTransition,
				Phase:     "proposal",
				Timestamp: now,
				PhaseTransition: &cockpit.PhaseTransitionPayload{
					Phase:  "proposal",
					State:  "running",
					Status: "Revising proposal.md",
				},
			}),
		},
	}, now)
	if detail.RunState != "active" || len(detail.Phases[0].Steps) != 2 {
		t.Fatalf("after feedback running: state=%q steps=%+v", detail.RunState, detail.Phases[0].Steps)
	}

	foldStreamEvents(&detail, []StreamRecord{
		{
			Cursor: "6",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventPhaseTransition,
				Phase:     "proposal",
				Timestamp: now,
				PhaseTransition: &cockpit.PhaseTransitionPayload{
					Phase:            "proposal",
					State:            "waiting",
					Status:           "Needs Human",
					NeedsHuman:       true,
					NeedsHumanReason: "Mobbin OAuth Expired",
				},
			}),
		},
		{
			Cursor: "7",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:      cockpit.EventPhaseTransition,
				Phase:     "proposal",
				Timestamp: now,
				PhaseTransition: &cockpit.PhaseTransitionPayload{
					Phase:  "proposal",
					State:  "done",
					Status: "Proposal approved",
				},
			}),
		},
	}, now)
	lastStep := detail.Phases[0].Steps[len(detail.Phases[0].Steps)-1]
	if detail.Phases[0].Status != "done" || lastStep.ID != "gate-wait-proposal" || lastStep.State != "done" || lastStep.Title != "Proposal approved" {
		t.Fatalf("after done transition: status=%q lastStep=%+v", detail.Phases[0].Status, lastStep)
	}
}

func TestFloorAndRunEndpoints_PostGateLedgerStepUnlatchesAndRelatches(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 15, 20, 0, 0, time.UTC)
	started := now.Add(-45 * time.Minute)
	waitingAt := now.Add(-26 * time.Minute)
	revisingAt := now.Add(-3 * time.Minute)

	mustJSON := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}

	run := cockpit.RawRun{
		RunID:     "0b720e10-4d97-430a-b7e7-9b3aa5fbbb4e",
		Workflow:  "dev-flow",
		Status:    "RUNNING",
		CreatedAt: started,
		StartedAt: &started,
		Input: map[string]any{
			"issue_id": "SAC-349",
			"repo":     "sachin/polestr",
			"title":    "Slice 2.1: Bundled POSA 2026 Move Catalog",
		},
		Tasks: []cockpit.RawTaskRun{
			{
				TaskID:     "t-prop",
				TaskName:   "propose-and-review",
				Status:     "COMPLETED",
				CreatedAt:  started,
				StartedAt:  &started,
				FinishedAt: &waitingAt,
				Output: map[string]any{
					"issue_id":           "SAC-349",
					"repo":               "sachin/polestr",
					"code_runner":        "macos",
					"git_provider":       "forgejo",
					"git_remote":         "https://forgejo.example.com/sachin/polestr.git",
					"proposal_pr_number": 17,
					"proposal_pr_url":    "https://forgejo.example.com/sachin/polestr/pulls/17",
				},
			},
			{
				TaskID:    "t-des",
				TaskName:  "design-and-review",
				Status:    "RUNNING",
				CreatedAt: waitingAt.Add(-20 * time.Minute),
				StartedAt: &waitingAt,
			},
		},
	}

	store := cockpit.NewStore(cockpit.StoreConfig{
		ProdClient: &fakeTenantClient{
			runs: []cockpit.RawRun{run},
			byID: map[string]cockpit.RawRun{run.RunID: run},
		},
		ProdProjects: map[string]linear.ProjectConfig{
			"polestr": {
				Repo:        "sachin/polestr",
				CodeRunner:  "macos",
				Env:         "prod",
				GitProvider: "forgejo",
				GitRemote:   "https://forgejo.example.com/sachin/polestr.git",
			},
		},
		Now: func() time.Time { return now },
	})

	baseStream := []StreamRecord{
		{
			Cursor: "1",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:          cockpit.EventLedgerStep,
				WorkflowRunID: run.RunID,
				Phase:         "design",
				Timestamp:     waitingAt.Add(-3 * time.Minute),
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:   "design",
					StepID:  "design",
					Title:   "Draft design",
					State:   "done",
					Model:   "gemini-4-carbon-high",
					CostUSD: 3.29,
					Usage:   &trajectory.TokenUsage{TotalTokens: 409888},
				},
			}),
		},
		{
			Cursor: "2",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:          cockpit.EventPhaseTransition,
				WorkflowRunID: run.RunID,
				IssueID:       "SAC-349",
				Phase:         "design",
				Timestamp:     waitingAt,
				PhaseTransition: &cockpit.PhaseTransitionPayload{
					Phase:  "design",
					State:  "waiting",
					Status: "Awaiting Design Approval",
					Task:   "design-and-review",
				},
			}),
		},
		{
			Cursor: "3",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:          cockpit.EventLedgerStep,
				WorkflowRunID: run.RunID,
				Phase:         "design",
				Timestamp:     revisingAt,
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:  "design",
					StepID: "design",
					Title:  "Draft design",
					State:  "running",
					Model:  "gemini-4-carbon-high",
				},
			}),
		},
		{
			Cursor: "4",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:          cockpit.EventHeartbeat,
				WorkflowRunID: run.RunID,
				Phase:         "design",
				Timestamp:     now.Add(-2 * time.Second),
				Heartbeat:     &cockpit.HeartbeatPayload{State: cockpit.HeartbeatLive, VMHealthy: true},
			}),
		},
	}

	innerSub := &fakeRunStreamSubscriber{recent: baseStream}
	sub := &fakePublishTimeSubscriber{
		fakeRunStreamSubscriber: innerSub,
		pubTimes:                map[string]time.Time{"prod:" + run.RunID: now.Add(-2 * time.Second)},
	}
	srv := newCockpitServer(cockpitServerOptions{
		Store:   store,
		Streams: sub,
		Auth:    newAuthenticator(nil, nil, true, false),
		Now:     func() time.Time { return now },
	})
	h := srv.handler()

	// 1. While design-2 ledger_step is running, SAC-349 moves out of NeedsYou into ActiveQueued on linux_vm.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/floor?env=prod", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/floor = %d", rec.Code)
	}
	var floor cockpit.FloorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &floor); err != nil {
		t.Fatalf("decode floor: %v", err)
	}
	if len(floor.NeedsYou) != 0 || len(floor.ActiveQueued) != 1 || !floor.Slots.LinuxVM.Busy {
		t.Fatalf("expected SAC-349 active on linux_vm, got needs_you=%+v active=%+v slots=%+v", floor.NeedsYou, floor.ActiveQueued, floor.Slots)
	}
	if floor.ActiveQueued[0].CurrentStatus != "Revising design.md" || floor.ActiveQueued[0].HeartbeatState != "live" {
		t.Fatalf("unexpected active row: %+v", floor.ActiveQueued[0])
	}

	// RunDetail also unlatches needs_you -> active, removes gate-wait-design, and folds live heartbeat + ledger usage tokens.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/runs/"+run.RunID+"?env=prod", http.NoBody))
	var detail cockpit.RunDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode run detail: %v", err)
	}
	if detail.RunState != "active" || detail.HeartbeatState != "live" || detail.TotalTokens != 409888 {
		t.Fatalf("detail while revising: state=%q hb=%q tokens=%d", detail.RunState, detail.HeartbeatState, detail.TotalTokens)
	}
	for _, s := range detail.Phases[1].Steps {
		if s.ID == "gate-wait-design" {
			t.Fatalf("gate-wait-design should be removed while design-2 is running: %+v", detail.Phases[1].Steps)
		}
	}

	// 2. Once design-2 finishes (without a new phase_transition on legacy worker), Floor & RunDetail re-latch NeedsYou.
	innerSub.recent = append(slices.Clone(baseStream), StreamRecord{
		Cursor: "5",
		Payload: mustJSON(cockpit.StreamEnvelope{
			Type:          cockpit.EventLedgerStep,
			WorkflowRunID: run.RunID,
			Phase:         "design",
			Timestamp:     now.Add(-time.Second),
			LedgerStep: &cockpit.LedgerStepPayload{
				Phase:  "design",
				StepID: "design",
				Title:  "Draft design",
				State:  "done",
			},
		}),
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/floor?env=prod", http.NoBody))
	if err := json.Unmarshal(rec.Body.Bytes(), &floor); err != nil {
		t.Fatalf("decode floor after done: %v", err)
	}
	if len(floor.NeedsYou) != 1 || len(floor.ActiveQueued) != 0 || floor.NeedsYou[0].Badge != "Awaiting Design Approval" {
		t.Fatalf("expected SAC-349 back in NeedsYou after revision round completes, got needs_you=%+v active=%+v", floor.NeedsYou, floor.ActiveQueued)
	}
}

func TestRecentRunEvents_PreservesStructuralEnvelopesAcrossHighVolumeActivity(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 15, 30, 0, 0, time.UTC)
	mustJSON := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}

	var events []features.StreamEvent
	events = append(events,
		features.StreamEvent{
			Cursor:    "1",
			CreatedAt: now.Add(-40 * time.Minute),
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:  cockpit.EventPhaseTransition,
				Phase: "proposal",
				PhaseTransition: &cockpit.PhaseTransitionPayload{
					Phase:    "proposal",
					State:    "done",
					Status:   "Proposal approved",
					PRNumber: 17,
					PRURL:    "https://forgejo.example.com/sachin/polestr/pulls/17",
				},
			}),
		},
		features.StreamEvent{
			Cursor:    "2",
			CreatedAt: now.Add(-39 * time.Minute),
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:  cockpit.EventLedgerStep,
				Phase: "proposal",
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:   "proposal",
					StepID:  "propose",
					Title:   "Draft proposal",
					State:   "done",
					CostUSD: 3.43,
					Usage:   &trajectory.TokenUsage{TotalTokens: 366163},
				},
			}),
		},
		features.StreamEvent{
			Cursor:    "3",
			CreatedAt: now.Add(-20 * time.Minute),
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:  cockpit.EventPhaseTransition,
				Phase: "design",
				PhaseTransition: &cockpit.PhaseTransitionPayload{
					Phase:    "design",
					State:    "waiting",
					Status:   "Awaiting Design Approval",
					PRNumber: 18,
					PRURL:    "https://forgejo.example.com/sachin/polestr/pulls/18",
				},
			}),
		},
	)

	// Append 620 ephemeral activity/heartbeat records so a naive 500-tail ring would drop cursors 1..123.
	for i := range 620 {
		cursor := fmt.Sprintf("%d", 4+i)
		events = append(events, features.StreamEvent{
			Cursor:    cursor,
			CreatedAt: now.Add(-time.Duration(620-i) * time.Second),
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type: cockpit.EventActivity,
				Activity: &cockpit.ActivityItem{
					Kind:    trajectory.SemanticRead,
					Summary: fmt.Sprintf("read-%d", i),
				},
			}),
		})
	}
	latestCursor := events[len(events)-1].Cursor
	api := &fakeHatchetStreamsAPI{
		meta: &features.StreamTopicMetadata{
			Topic:        "cockpit:run:run-big",
			MessageCount: int64(len(events)),
			LatestCursor: &latestCursor,
		},
		events: events,
	}
	sub := &hatchetStreamSubscriber{prod: api}
	got, err := sub.RecentRunEvents(context.Background(), cockpit.EnvProd, "run-big", maxRecentFoldEvents)
	if err != nil {
		t.Fatalf("RecentRunEvents: %v", err)
	}
	if len(got) != 3+maxRecentFoldEvents {
		t.Fatalf("len(RecentRunEvents) = %d, want %d (3 structural + 500 ephemeral)", len(got), 3+maxRecentFoldEvents)
	}
	if got[0].Cursor != "1" || got[1].Cursor != "2" || got[2].Cursor != "3" || got[3].Cursor != "124" || got[len(got)-1].Cursor != latestCursor {
		t.Fatalf("unexpected cursor ordering: [%s, %s, %s, %s .. %s]", got[0].Cursor, got[1].Cursor, got[2].Cursor, got[3].Cursor, got[len(got)-1].Cursor)
	}
}

func TestFloorAndDetail_ActionAwareHeartbeatHydration(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 14, 30, 0, 0, time.UTC)
	started := now.Add(-15 * time.Minute)
	demoRun := cockpit.RawRun{
		RunID:     "run-demo-active",
		Workflow:  "dev-flow",
		Status:    "RUNNING",
		CreatedAt: started,
		StartedAt: &started,
		Input: map[string]any{
			"issue_id": "SAC-351",
			"repo":     "sachin/polestr",
			"title":    "Long running demo script",
		},
		Tasks: []cockpit.RawTaskRun{
			{TaskID: "t-apply", TaskName: "apply-change", Status: "RUNNING", CreatedAt: started, StartedAt: &started},
		},
	}
	ciWaitRun := cockpit.RawRun{
		RunID:     "run-ci-wait",
		Workflow:  "dev-flow",
		Status:    "RUNNING",
		CreatedAt: started,
		StartedAt: &started,
		Input: map[string]any{
			"issue_id": "SAC-352",
			"repo":     "sachinkundu/hatchery",
			"title":    "Waiting on Forgejo CI",
		},
		Tasks: []cockpit.RawTaskRun{
			{TaskID: "t-ci", TaskName: "ci-and-fix", Status: "RUNNING", CreatedAt: started, StartedAt: &started},
		},
	}

	demoHB, _ := json.Marshal(cockpit.StreamEnvelope{
		Type:          cockpit.EventHeartbeat,
		WorkflowRunID: demoRun.RunID,
		IssueID:       "SAC-351",
		Phase:         "build",
		Timestamp:     now.Add(-6 * time.Second),
		Heartbeat: &cockpit.HeartbeatPayload{
			State:         cockpit.HeartbeatLive,
			VMHealthy:     true,
			Action:        "Running demo",
			ActionKind:    "tool_command",
			ActionSeconds: 320,
		},
	})
	ciHB, _ := json.Marshal(cockpit.StreamEnvelope{
		Type:          cockpit.EventHeartbeat,
		WorkflowRunID: ciWaitRun.RunID,
		IssueID:       "SAC-352",
		Phase:         "build",
		Timestamp:     now.Add(-4 * time.Minute),
		Heartbeat: &cockpit.HeartbeatPayload{
			State:      cockpit.HeartbeatThinking,
			VMHealthy:  true,
			Action:     "Waiting on CI",
			ActionKind: "ci_wait",
		},
	})

	store := cockpit.NewStore(cockpit.StoreConfig{
		ProdClient: &fakeTenantClient{
			runs: []cockpit.RawRun{demoRun, ciWaitRun},
			byID: map[string]cockpit.RawRun{
				demoRun.RunID:   demoRun,
				ciWaitRun.RunID: ciWaitRun,
			},
		},
		ProdProjects: map[string]linear.ProjectConfig{
			"polestr":  {Repo: "sachin/polestr", CodeRunner: "macos", Env: "prod"},
			"hatchery": {Repo: "sachinkundu/hatchery", CodeRunner: "firecracker", Env: "prod"},
		},
		Now: func() time.Time { return now },
	})
	sub := &fakePublishTimeSubscriber{
		fakeRunStreamSubscriber: &fakeRunStreamSubscriber{
			recent: []StreamRecord{
				{Cursor: "1", Payload: demoHB, CreatedAt: now.Add(-6 * time.Second)},
				{Cursor: "2", Payload: ciHB, CreatedAt: now.Add(-4 * time.Minute)},
			},
		},
		pubTimes: map[string]time.Time{
			"prod:" + demoRun.RunID:   now.Add(-6 * time.Second),
			"prod:" + ciWaitRun.RunID: now.Add(-4 * time.Minute),
		},
	}

	srv := newCockpitServer(cockpitServerOptions{
		Store:             store,
		Streams:           sub,
		Auth:              newAuthenticator(nil, nil, true, false),
		Now:               func() time.Time { return now },
		FloorPollInterval: 50 * time.Millisecond,
		HeartbeatInterval: 10 * time.Second,
	})
	h := srv.handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/floor?env=prod", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/floor = %d (%s)", rec.Code, rec.Body.String())
	}
	var floor cockpit.FloorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &floor); err != nil {
		t.Fatalf("decode floor: %v", err)
	}
	byID := map[string]cockpit.FloorRow{}
	for _, r := range floor.ActiveQueued {
		byID[r.RunID] = r
	}
	if r := byID[demoRun.RunID]; r.HeartbeatState != "live" || r.CurrentAction != "Running demo" || r.ActionAgeSeconds < 320 {
		t.Errorf("demo floor row = %+v, want live Running demo >=320s", r)
	}
	if r := byID[ciWaitRun.RunID]; r.HeartbeatState != "thinking" || r.CurrentAction != "Waiting on CI" || r.CurrentActionKind != "ci_wait" {
		t.Errorf("ci wait floor row = %+v, want thinking Waiting on CI (ci_wait)", r)
	}

	// Verify /api/v1/runs/{id} also exposes action fields accurately.
	recDetail := httptest.NewRecorder()
	h.ServeHTTP(recDetail, httptest.NewRequest(http.MethodGet, "/api/v1/runs/"+demoRun.RunID+"?env=prod", http.NoBody))
	if recDetail.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs/%s = %d (%s)", demoRun.RunID, recDetail.Code, recDetail.Body.String())
	}
	var detail cockpit.RunDetail
	if err := json.Unmarshal(recDetail.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode run detail: %v", err)
	}
	if detail.HeartbeatState != "live" || detail.CurrentAction != "Running demo" || detail.ActionAgeSeconds < 325 {
		t.Errorf("run detail = state=%q action=%q action_age=%.1f", detail.HeartbeatState, detail.CurrentAction, detail.ActionAgeSeconds)
	}
}

func TestApplyAdversaryFindingsAutoApprovedMinor(t *testing.T) {
	t.Parallel()

	detail := &cockpit.RunDetail{
		ActivePhase: "build",
		Phases: []cockpit.PhaseDetail{
			{Key: "build", Label: "Build"},
		},
	}
	applyAdversaryFindingsEnvelope(detail, cockpit.StreamEnvelope{
		Type:  cockpit.EventAdversaryFindings,
		Phase: "build",
		AdversaryFindings: &cockpit.AdversaryFindingsPayload{
			Phase:      "build",
			StepID:     "code-review",
			Model:      "melious/glm-5.3",
			Verdict:    "approve",
			Resolution: cockpit.AdversaryResolutionAutoApprovedMinor,
			Summary:    "Auto-approved (minor findings ignored by author): Minor nits",
			Findings: []trajectory.VerdictFinding{
				{Severity: "minor", Path: "main.go", Line: 10, Message: "Rename helper"},
			},
			CostUSD: 0.04,
		},
	})
	if len(detail.Phases[0].Steps) != 1 {
		t.Fatalf("steps count = %d, want 1", len(detail.Phases[0].Steps))
	}
	step := detail.Phases[0].Steps[0]
	if step.Resolution != cockpit.AdversaryResolutionAutoApprovedMinor {
		t.Fatalf("step.Resolution = %q, want %q", step.Resolution, cockpit.AdversaryResolutionAutoApprovedMinor)
	}
	if !strings.Contains(step.Title, "1 minor findings ignored by author") {
		t.Fatalf("step.Title = %q, want minor findings ignored label", step.Title)
	}
}

func TestFoldStreamEvents_BuildPhasePrunesPlaceholdersAndPreservesRealSteps(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	mustJSON := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}

	// Case 1: All 4 build placeholders are pending when implement starts.
	pendingDetail := cockpit.RunDetail{
		RunID:       "run-build-pending",
		ActivePhase: "specs",
		Phases: []cockpit.PhaseDetail{
			{Key: "proposal", Label: "PROPOSAL", Status: "done"},
			{Key: "design", Label: "DESIGN", Status: "done"},
			{Key: "specs", Label: "SPECS", Status: "active"},
			{
				Key:    "build",
				Label:  "BUILD",
				Status: "pending",
				Steps: []cockpit.LedgerStepView{
					{ID: "open-wip-pr", Title: "Open WIP Draft PR", State: "pending"},
					{ID: "apply-change", Title: "Implement changes", State: "pending"},
					{ID: "ci-and-fix", Title: "Verify CI", State: "pending"},
					{ID: "code-review", Title: "Adversary code review", State: "pending"},
				},
			},
		},
	}

	foldStreamEvents(&pendingDetail, []StreamRecord{
		{
			Cursor: "1",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:          cockpit.EventLedgerStep,
				WorkflowRunID: "run-build-pending",
				Phase:         "build",
				Timestamp:     now,
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:  "build",
					StepID: "implement",
					Title:  "Implement change",
					State:  "running",
					Model:  "gemini-4-hydrogen-high",
				},
			}),
		},
		{
			Cursor: "2",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:          cockpit.EventCostUpdate,
				WorkflowRunID: "run-build-pending",
				Phase:         "build",
				Timestamp:     now.Add(time.Second),
				CostUpdate: &cockpit.CostUpdatePayload{
					Phase:       "build",
					StepID:      "implement",
					Model:       "gemini-4-hydrogen-high",
					StepCostUSD: 0.40,
					TotalTokens: 12000,
				},
			}),
		},
	}, now)

	if pendingDetail.ActivePhase != "build" || pendingDetail.Phases[2].Status != "done" || pendingDetail.Phases[3].Status != "active" {
		t.Fatalf("unexpected phase statuses: active=%q specs=%q build=%q",
			pendingDetail.ActivePhase, pendingDetail.Phases[2].Status, pendingDetail.Phases[3].Status)
	}
	if len(pendingDetail.Phases[3].Steps) != 1 {
		t.Fatalf("build steps = %+v, want only 1 active implement step", pendingDetail.Phases[3].Steps)
	}
	gotStep := pendingDetail.Phases[3].Steps[0]
	if gotStep.ID != "implement" || gotStep.Title != "Implement change" || gotStep.State != "active" || gotStep.CostUSD != 0.40 {
		t.Fatalf("unexpected implement step: %+v", gotStep)
	}

	// Case 2: Page reload mid-BUILD preserves completed Opened WIP Draft PR,
	// replaces completed Implemented changes / Passed CI verification wrappers,
	// and preserves streamed Adversary code review when demo-run arrives.
	reloadDetail := cockpit.RunDetail{
		RunID:       "run-build-reload",
		ActivePhase: "build",
		Phases: []cockpit.PhaseDetail{
			{
				Key:    "build",
				Label:  "BUILD",
				Status: "active",
				Steps: []cockpit.LedgerStepView{
					{ID: "t-wip", Title: "Opened WIP Draft PR", State: "done"},
					{ID: "t-apply", Title: "Implemented changes", State: "done"},
					{ID: "t-ci", Title: "Passed CI verification", State: "done"},
					{ID: "t-review", Title: "Adversary code review", State: "active"},
				},
			},
		},
	}

	foldStreamEvents(&reloadDetail, []StreamRecord{
		{
			Cursor: "10",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:          cockpit.EventLedgerStep,
				WorkflowRunID: "run-build-reload",
				Phase:         "build",
				Timestamp:     now,
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:   "build",
					StepID:  "implement",
					Title:   "Implement change",
					State:   "done",
					Model:   "gemini-4-hydrogen-high",
					CostUSD: 0.40,
				},
			}),
		},
		{
			Cursor: "11",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:          cockpit.EventLedgerStep,
				WorkflowRunID: "run-build-reload",
				Phase:         "build",
				Timestamp:     now.Add(time.Minute),
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:  "build",
					StepID: "ci-and-fix",
					Title:  "CI verification",
					State:  "done",
				},
			}),
		},
		{
			Cursor: "12",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:          cockpit.EventLedgerStep,
				WorkflowRunID: "run-build-reload",
				Phase:         "build",
				Timestamp:     now.Add(2 * time.Minute),
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:  "build",
					StepID: "code-review",
					Title:  "Adversary code review",
					State:  "running",
					Model:  "melious/glm-5.3",
				},
			}),
		},
		{
			Cursor: "13",
			Payload: mustJSON(cockpit.StreamEnvelope{
				Type:          cockpit.EventLedgerStep,
				WorkflowRunID: "run-build-reload",
				Phase:         "build",
				Timestamp:     now.Add(3 * time.Minute),
				LedgerStep: &cockpit.LedgerStepPayload{
					Phase:  "build",
					StepID: "demo-run",
					Title:  "Replay visual demo",
					State:  "running",
				},
			}),
		},
	}, now)

	wantTitles := []string{
		"Opened WIP Draft PR",
		"Implement change",
		"CI verification",
		"Adversary code review",
		"Replay visual demo",
	}
	if len(reloadDetail.Phases[0].Steps) != len(wantTitles) {
		t.Fatalf("reload build steps = %+v, want titles %v", reloadDetail.Phases[0].Steps, wantTitles)
	}
	for i, want := range wantTitles {
		if reloadDetail.Phases[0].Steps[i].Title != want {
			t.Fatalf("step[%d].Title = %q, want %q (all=%+v)", i, reloadDetail.Phases[0].Steps[i].Title, want, reloadDetail.Phases[0].Steps)
		}
	}
}
