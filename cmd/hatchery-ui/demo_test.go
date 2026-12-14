package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hatchery/internal/cockpit"
	"hatchery/internal/models"
)

func TestDemoMode_EndToEndSmoke(t *testing.T) {
	t.Parallel()

	demo, err := newDemoBackend("", 25*time.Millisecond)
	if err != nil {
		t.Fatalf("newDemoBackend: %v", err)
	}
	defer demo.cleanup()

	srv := newCockpitServer(cockpitServerOptions{
		Store:             demo.store,
		Streams:           demo.streams,
		Auth:              newAuthenticator(nil, nil, true, false),
		ModelsFile:        demo.modelsFile,
		FloorPollInterval: 50 * time.Millisecond,
		HeartbeatInterval: 10 * time.Second,
	})
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	// 1. Prod floor matches blueprint fixtures and 104 projects.
	prodFloor := fetchJSON[cockpit.FloorResponse](t, ts.URL+"/api/v1/floor?env=prod")
	if prodFloor.TotalProjects != 104 || len(prodFloor.Projects) != 104 || !prodFloor.HasStaging {
		t.Fatalf("prod projects = %d/%d hasStaging=%v", prodFloor.TotalProjects, len(prodFloor.Projects), prodFloor.HasStaging)
	}
	if len(prodFloor.NeedsYou) != 2 {
		t.Fatalf("NeedsYou = %+v, want 2 cards", prodFloor.NeedsYou)
	}
	if len(prodFloor.ActiveQueued) != 3 {
		t.Fatalf("ActiveQueued = %+v, want 3 rows", prodFloor.ActiveQueued)
	}
	if prodFloor.ActiveQueued[0].IssueID != "SAC-345" || prodFloor.ActiveQueued[0].CurrentStatus != "Reviewing design.md" {
		t.Errorf("active row = %+v", prodFloor.ActiveQueued[0])
	}
	if prodFloor.ActiveQueued[1].IssueID != "SAC-346" || prodFloor.ActiveQueued[1].QueueBadge != "QUEUED #1 · BEHIND SAC-345" {
		t.Errorf("queued #1 = %+v", prodFloor.ActiveQueued[1])
	}
	if prodFloor.ActiveQueued[2].IssueID != "QA SWEEP" || prodFloor.ActiveQueued[2].QueueBadge != "QUEUED #2 · VERIFYING SAC-341" {
		t.Errorf("queued #2 = %+v", prodFloor.ActiveQueued[2])
	}
	if len(prodFloor.InTesting) != 1 {
		t.Fatalf("in testing len = %d (%+v), want 1", len(prodFloor.InTesting), prodFloor.InTesting)
	}
	if prodFloor.InTesting[0].IssueID != "SAC-341" || prodFloor.InTesting[0].CurrentStatus != "PR #29 auto-merged" {
		t.Errorf("in testing[0] = %+v", prodFloor.InTesting[0])
	}
	if len(prodFloor.RecentlyMoved) != 1 {
		t.Fatalf("recently moved len = %d (%+v), want 1", len(prodFloor.RecentlyMoved), prodFloor.RecentlyMoved)
	}
	if prodFloor.RecentlyMoved[0].IssueID != "SAC-472" || prodFloor.RecentlyMoved[0].Workflow != "feedback-flow" || prodFloor.RecentlyMoved[0].CurrentStatus != "Filed to Backlog" || prodFloor.RecentlyMoved[0].Slot != cockpit.SlotLinuxVM {
		t.Errorf("recently moved[0] feedback-flow = %+v", prodFloor.RecentlyMoved[0])
	}

	// 2. Staging floor has distinct canary runs.
	stgFloor := fetchJSON[cockpit.FloorResponse](t, ts.URL+"/api/v1/floor?env=staging")
	if stgFloor.Env != "staging" || len(stgFloor.ActiveQueued) != 1 || stgFloor.ActiveQueued[0].IssueID != "SAC-450" {
		t.Fatalf("staging floor active = %+v", stgFloor.ActiveQueued)
	}
	if len(stgFloor.InTesting) != 1 || stgFloor.InTesting[0].IssueID != "SAC-448" {
		t.Errorf("staging in testing = %+v", stgFloor.InTesting)
	}
	if len(stgFloor.RecentlyMoved) != 0 {
		t.Errorf("staging recently moved = %+v, want empty", stgFloor.RecentlyMoved)
	}

	// 3. SAC-345 run detail matches 5-phase history, 5 design steps, 6 adversary findings, $0.38 / 142K TOK, 3 initial activity items.
	detail := fetchJSON[cockpit.RunDetail](t, ts.URL+"/api/v1/runs/"+demoRunSAC345+"?env=prod")
	if len(detail.Phases) != 5 || detail.ActivePhase != "design" {
		t.Fatalf("SAC-345 phases=%d active=%q", len(detail.Phases), detail.ActivePhase)
	}
	if len(detail.Phases[1].Steps) != 5 || len(detail.Phases[1].Steps[1].Findings) != 6 {
		t.Fatalf("SAC-345 design steps=%d findings=%d", len(detail.Phases[1].Steps), len(detail.Phases[1].Steps[1].Findings))
	}
	if detail.TotalCostUSD != 0.38 || detail.TotalTokens != 142000 || detail.TotalTokensLabel != "142K TOK" {
		t.Errorf("SAC-345 cost/tokens = %.2f / %d (%s)", detail.TotalCostUSD, detail.TotalTokens, detail.TotalTokensLabel)
	}
	if len(detail.LiveActivity) != 3 || detail.LatestCursor != "3" {
		t.Errorf("SAC-345 initial live activity=%d cursor=%q", len(detail.LiveActivity), detail.LatestCursor)
	}

	// 4. SAC-341 bug-flow run detail has 4-phase history and SAC-472 feedback-flow has 3-phase history + Linear link.
	bugDetail := fetchJSON[cockpit.RunDetail](t, ts.URL+"/api/v1/runs/"+demoRunSAC341+"?env=prod")
	if len(bugDetail.Phases) != 4 || bugDetail.Phases[3].Key != "testing" {
		t.Errorf("SAC-341 phases = %+v", bugDetail.Phases)
	}
	fbDetail := fetchJSON[cockpit.RunDetail](t, ts.URL+"/api/v1/runs/"+demoRunFeedbackSAC472+"?env=prod")
	if len(fbDetail.Phases) != 3 || fbDetail.Phases[0].Key != "ingest" || fbDetail.Phases[1].Key != "triage" || fbDetail.Phases[2].Key != "record" {
		t.Fatalf("SAC-472 phases = %+v", fbDetail.Phases)
	}
	if fbDetail.Slot != cockpit.SlotLinuxVM || len(fbDetail.Artifacts) != 1 || !fbDetail.Artifacts[0].Available || fbDetail.Artifacts[0].Kind != "linear" {
		t.Errorf("SAC-472 slot=%q artifacts=%+v", fbDetail.Slot, fbDetail.Artifacts)
	}
	if len(fbDetail.Phases[1].Steps) != 1 || fbDetail.Phases[1].Steps[0].Model != "melious/glm-5.3-flash" {
		t.Errorf("SAC-472 triage step = %+v", fbDetail.Phases[1].Steps)
	}

	// 5. Simulated SSE streams new events after cursor 3.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/stream/runs/"+demoRunSAC345+"?env=prod&cursor=3", http.NoBody)
	if err != nil {
		t.Fatalf("new demo SSE req: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("demo SSE: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	frame := readNextSSEFrame(t, bufio.NewReader(resp.Body))
	if frame.id != "4" || frame.event != "cockpit" {
		t.Fatalf("expected simulated demo SSE frame id=4 event=cockpit, got %+v", frame)
	}
	cancel()

	// 6. Demo models.json persists admin writes live.
	modelsResp := fetchJSON[modelsResponse](t, ts.URL+"/api/v1/models?env=prod")
	if !modelsResp.FileExists || modelsResp.Version != 1 || !modelsResp.IsAdmin {
		t.Fatalf("demo models GET = exists:%v version:%d admin:%v", modelsResp.FileExists, modelsResp.Version, modelsResp.IsAdmin)
	}
	putBody := `{"expected_version":1,"active_profile":"all-ultra","role_overrides":{},"project_overrides":{}}`
	putReq, err := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/admin/models?env=prod", strings.NewReader(putBody))
	if err != nil {
		t.Fatalf("new PUT req: %v", err)
	}
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatalf("demo PUT models: %v", err)
	}
	defer func() { _ = putResp.Body.Close() }()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("demo PUT models status = %d, want 200", putResp.StatusCode)
	}
	var updated modelsResponse
	if err := json.NewDecoder(putResp.Body).Decode(&updated); err != nil {
		t.Fatalf("decode demo PUT models: %v", err)
	}
	if updated.Version != 2 || updated.ActiveProfile != models.ProfileAllUltra {
		t.Errorf("demo PUT updated = version:%d profile:%q", updated.Version, updated.ActiveProfile)
	}

	// 7. Unknown demo run ID returns 404.
	notFoundResp, err := http.Get(ts.URL + "/api/v1/runs/does-not-exist?env=prod")
	if err != nil {
		t.Fatalf("GET unknown demo run: %v", err)
	}
	_ = notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown demo run status = %d, want 404", notFoundResp.StatusCode)
	}
}

func TestDemoSimulatedEnvelopesAndRunEntrypoint(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for step := range 6 {
		env := buildSimulatedEnvelope(demoRunStagingSAC450, step+1, step, now)
		if env.IssueID != "SAC-450" || env.Phase != "build" || env.Type == "" {
			t.Fatalf("step %d envelope = %+v", step, env)
		}
	}

	opts, err := parseFlags([]string{"--listen", "127.0.0.1:0", "--dev-local", "--demo"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if err := run(ctx, opts); err != nil {
		t.Fatalf("run(--dev-local --demo): %v", err)
	}
}

func TestDemoStreamHub_QueuedRunEmitsZeroSimulatedTicks(t *testing.T) {
	t.Parallel()

	hub := newDemoStreamHub(func() time.Time { return time.Now().UTC() }, 15*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Millisecond)
	defer cancel()

	var emitted int
	for _, err := range hub.SubscribeRun(ctx, cockpit.EnvProd, demoRunSAC346, "") {
		if err != nil {
			t.Fatalf("SubscribeRun(%s) error: %v", demoRunSAC346, err)
		}
		emitted++
	}
	if emitted != 0 {
		t.Fatalf("queued demo run %s emitted %d simulated ticks, want 0", demoRunSAC346, emitted)
	}
}

func fetchJSON[T any](t *testing.T, url string) T {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", url, resp.StatusCode)
	}
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	return out
}
