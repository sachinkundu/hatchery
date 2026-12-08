package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
)

type fakeDispatcher struct {
	triggered     []linear.TriggerPayload
	triggeredBugs []linear.TriggerPayload
	pushed        []linear.HumanResponsePayload
	forgePREvts   []forge.PRWebhookEvent
	forgeCIEvts   []forge.CIWebhookEvent
	runID         string
	err           error
}

func (f *fakeDispatcher) TriggerDevFlow(_ context.Context, payload linear.TriggerPayload) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.triggered = append(f.triggered, payload)
	return f.runID, nil
}

func (f *fakeDispatcher) TriggerBugFlow(_ context.Context, payload linear.TriggerPayload) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.triggeredBugs = append(f.triggeredBugs, payload)
	return f.runID, nil
}

func (f *fakeDispatcher) PushHumanResponse(_ context.Context, payload linear.HumanResponsePayload) error {
	if f.err != nil {
		return f.err
	}
	f.pushed = append(f.pushed, payload)
	return nil
}

func (f *fakeDispatcher) PushForgePREvent(_ context.Context, payload forge.PRWebhookEvent) error {
	if f.err != nil {
		return f.err
	}
	f.forgePREvts = append(f.forgePREvts, payload)
	return nil
}

func (f *fakeDispatcher) PushForgeCIEvent(_ context.Context, payload forge.CIWebhookEvent) error {
	if f.err != nil {
		return f.err
	}
	f.forgeCIEvts = append(f.forgeCIEvts, payload)
	return nil
}

type fakeIssueFetcher struct {
	issue linear.Issue
	err   error
}

func (f *fakeIssueFetcher) GetIssue(_ context.Context, _ string) (linear.Issue, error) {
	if f.err != nil {
		return linear.Issue{}, f.err
	}
	return f.issue, nil
}

func sign(body, secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestBridge_HealthAndAuth(t *testing.T) {
	b := &bridge{
		webhookSecret: []byte("secret"),
		dispatcher:    &fakeDispatcher{},
	}
	h := b.handler()

	// Health check.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", rec.Code)
	}

	// Bad signature rejected.
	req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewBufferString(`{"action":"update","type":"Issue"}`))
	req.Header.Set(linear.SignatureHeader, "deadbeef")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad sig status = %d, want 401", rec.Code)
	}

	// Stale timestamp rejected.
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }
	body := []byte(`{"action":"update","type":"Issue","webhookTimestamp":1000,"data":{}}`)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(body))
	req.Header.Set(linear.SignatureHeader, sign(body, b.webhookSecret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale timestamp status = %d, want 401", rec.Code)
	}
}

func TestBridge_TriggersDevFlowOnIssueMove(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	disp := &fakeDispatcher{runID: "run-123"}
	fetcher := &fakeIssueFetcher{
		issue: linear.Issue{
			ID:         "uuid-1",
			Identifier: "SAC-299",
			Title:      "Wire dev-flow",
			State:      linear.WorkflowState{ID: "st-todo", Name: "Todo"},
			Team:       linear.Team{ID: "t1", Key: "SAC"},
			Project:    &linear.Project{ID: "p1", Name: "hatchery"},
		},
	}
	b := &bridge{
		webhookSecret: []byte("secret"),
		router: linear.RouterConfig{
			AppActorID:    "app-1",
			TriggerStates: []string{"Ready", "Todo"},
			ProjectNames:  []string{"hatchery"},
			DefaultRepo:   "sachin/hatchery",
		},
		issues:     fetcher,
		dispatcher: disp,
		now:        func() time.Time { return now },
	}

	payload := map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "human-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data": map[string]any{
			"id":         "uuid-1",
			"identifier": "SAC-299",
			"title":      "Wire dev-flow",
			"state":      map[string]any{"id": "st-todo", "name": "Todo"},
		},
	}
	body, _ := json.Marshal(payload)

	req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(body))
	req.Header.Set(linear.SignatureHeader, sign(body, b.webhookSecret))
	rec := httptest.NewRecorder()
	b.handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(disp.triggered) != 1 || disp.triggered[0].IssueID != "SAC-299" {
		t.Fatalf("triggered = %+v, want SAC-299", disp.triggered)
	}
}

func TestBridge_PushesHumanGateEventOnComment(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	disp := &fakeDispatcher{}
	fetcher := &fakeIssueFetcher{
		issue: linear.Issue{
			ID:         "uuid-1",
			Identifier: "SAC-299",
			State:      linear.WorkflowState{ID: "st-pr", Name: "PR Review"},
			Team:       linear.Team{ID: "t1", Key: "SAC"},
			Project:    &linear.Project{ID: "p1", Name: "hatchery"},
		},
	}
	b := &bridge{
		webhookSecret: []byte("secret"),
		router: linear.RouterConfig{
			AppActorID:   "app-1",
			ProjectNames: []string{"hatchery"},
		},
		issues:     fetcher,
		dispatcher: disp,
		now:        func() time.Time { return now },
	}

	payload := map[string]any{
		"action":           "create",
		"type":             "Comment",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "human-1", "type": "user"},
		"data": map[string]any{
			"id":      "c-1",
			"issueId": "uuid-1",
			"userId":  "human-1",
			"body":    "/approve ship it",
		},
	}
	body, _ := json.Marshal(payload)

	req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(body))
	req.Header.Set(linear.SignatureHeader, sign(body, b.webhookSecret))
	rec := httptest.NewRecorder()
	b.handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(disp.pushed) != 1 || disp.pushed[0].Gate != "pr" || disp.pushed[0].Action != "approve" {
		t.Fatalf("pushed = %+v, want pr/approve", disp.pushed)
	}
}

func TestBridge_DispatchErrorsReturn502(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	b := &bridge{
		webhookSecret: []byte("secret"),
		router:        linear.RouterConfig{TriggerStates: []string{"Todo"}, ProjectNames: []string{"hatchery-test"}},
		dispatcher:    &fakeDispatcher{err: errors.New("hatchet down")},
		now:           func() time.Time { return now },
	}
	payload := map[string]any{
		"action":           "create",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"data": map[string]any{
			"id":         "uuid-1",
			"identifier": "SAC-300",
			"title":      "Test",
			"state":      map[string]any{"id": "st-todo", "name": "Todo"},
			"project":    map[string]any{"id": "p-test", "name": "hatchery-test"},
		},
	}
	body, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(body))
	req.Header.Set(linear.SignatureHeader, sign(body, b.webhookSecret))
	rec := httptest.NewRecorder()
	b.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

func TestHelpers_LoadSecretAndSplitCSV(t *testing.T) {
	dir := t.TempDir()
	credFile := filepath.Join(dir, "linear-client-id")
	if err := os.WriteFile(credFile, []byte("cid-from-file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	t.Setenv("TEST_LINEAR_CRED", "")

	got, err := loadSecret("TEST_LINEAR_CRED", "linear-client-id")
	if err != nil || got != "cid-from-file" {
		t.Fatalf("loadSecret(file) = (%q, %v), want cid-from-file", got, err)
	}

	t.Setenv("TEST_LINEAR_CRED", "cid-from-env")
	got, err = loadSecret("TEST_LINEAR_CRED", "linear-client-id")
	if err != nil || got != "cid-from-env" {
		t.Fatalf("loadSecret(env) = (%q, %v), want cid-from-env", got, err)
	}

	parts := splitCSV(" Ready, Todo , , ")
	if len(parts) != 2 || parts[0] != "Ready" || parts[1] != "Todo" {
		t.Fatalf("splitCSV = %v, want [Ready Todo]", parts)
	}
}

func TestBridge_AdditionalBranches(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	secret := []byte("secret")

	// Empty body -> 413/400 error path.
	b := &bridge{webhookSecret: secret, dispatcher: &fakeDispatcher{}, now: func() time.Time { return now }}
	h := b.handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/linear", http.NoBody))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("empty body status = %d, want 413", rec.Code)
	}

	// Malformed JSON -> 400.
	badJSON := []byte(`{not json}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(badJSON))
	req.Header.Set(linear.SignatureHeader, sign(badJSON, secret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json status = %d, want 400", rec.Code)
	}

	// Unhandled type -> 200 ignored.
	otherType := []byte(`{"action":"create","type":"Project","data":{}}`)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(otherType))
	req.Header.Set(linear.SignatureHeader, sign(otherType, secret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("other type status = %d, want 200", rec.Code)
	}

	// Comment with embedded issue (no issueFetcher) + PushHumanResponse failure -> 502.
	bErr := &bridge{
		webhookSecret: secret,
		router:        linear.RouterConfig{ProjectNames: []string{"hatchery-test"}},
		dispatcher:    &fakeDispatcher{err: errors.New("push failed")},
		now:           func() time.Time { return now },
	}
	commentBody, _ := json.Marshal(map[string]any{
		"action":           "create",
		"type":             "Comment",
		"webhookTimestamp": now.UnixMilli(),
		"data": map[string]any{
			"id":      "c-2",
			"issueId": "uuid-2",
			"userId":  "human-1",
			"body":    "/approve",
			"issue": map[string]any{
				"id":         "uuid-2",
				"identifier": "SAC-301",
				"title":      "Smoke test",
				"state":      map[string]any{"id": "st-1", "name": "Plan Review"},
				"team":       map[string]any{"id": "t-1", "key": "SAC"},
				"project":    map[string]any{"id": "p-test", "name": "hatchery-test"},
			},
		},
	})
	req = httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(commentBody))
	req.Header.Set(linear.SignatureHeader, sign(commentBody, secret))
	rec = httptest.NewRecorder()
	bErr.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("push failure status = %d, want 502", rec.Code)
	}

	// Issue fetch failure -> 502.
	bFetchErr := &bridge{
		webhookSecret: secret,
		router:        linear.RouterConfig{ProjectNames: []string{"hatchery"}},
		issues:        &fakeIssueFetcher{err: errors.New("linear api down")},
		dispatcher:    &fakeDispatcher{},
		now:           func() time.Time { return now },
	}
	issueBody, _ := json.Marshal(map[string]any{
		"action":           "create",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"data":             map[string]any{"id": "uuid-3"},
	})
	req = httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(issueBody))
	req.Header.Set(linear.SignatureHeader, sign(issueBody, secret))
	rec = httptest.NewRecorder()
	bFetchErr.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("issue fetch error status = %d, want 502", rec.Code)
	}

	// Comment fetch failure -> 502.
	req = httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(commentBody))
	req.Header.Set(linear.SignatureHeader, sign(commentBody, secret))
	rec = httptest.NewRecorder()
	bFetchErr.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("comment fetch error status = %d, want 502", rec.Code)
	}

	// Missing secret error.
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("MISSING_SECRET_ENV", "")
	if _, err := loadSecret("MISSING_SECRET_ENV", "nope"); err == nil {
		t.Fatal("expected error for missing secret")
	}

	// loadBridgeConfig validation + defaults.
	t.Setenv("LINEAR_WEBHOOK_SECRET", "")
	t.Setenv("LINEAR_CLIENT_ID", "")
	t.Setenv("LINEAR_CLIENT_SECRET", "")
	if _, err := loadBridgeConfig(); err == nil {
		t.Fatal("expected error when webhook secret missing")
	}
	t.Setenv("LINEAR_WEBHOOK_SECRET", "whsec")
	if _, err := loadBridgeConfig(); err == nil {
		t.Fatal("expected error when client id missing")
	}
	t.Setenv("LINEAR_CLIENT_ID", "cid")
	if _, err := loadBridgeConfig(); err == nil {
		t.Fatal("expected error when client secret missing")
	}
	t.Setenv("LINEAR_CLIENT_SECRET", "csec")
	t.Setenv("HATCHERY_PROJECTS_FILE", "")
	t.Setenv("HATCHERY_LINEAR_PROJECTS", "")
	if _, err := loadBridgeConfig(); err == nil {
		t.Fatal("expected error when both HATCHERY_PROJECTS_FILE and HATCHERY_LINEAR_PROJECTS are empty")
	}

	projFile := filepath.Join(t.TempDir(), "projects.json")
	if err := os.WriteFile(projFile, []byte(`{"projects":{"hatchery-test":{"git_provider":"forgejo","git_remote":"https://forgejo.local/sachin/hatchery-test.git","repo":"sachin/hatchery-test"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHERY_PROJECTS_FILE", projFile)
	t.Setenv("HATCHERY_TRIGGER_STATES", "")
	t.Setenv("HATCHERY_LINEAR_LISTEN", "")
	cfg, err := loadBridgeConfig()
	if err != nil {
		t.Fatalf("loadBridgeConfig: %v", err)
	}
	if cfg.listenAddr != defaultListenAddr || len(cfg.triggerStates) != 2 || len(cfg.projects) != 1 {
		t.Fatalf("unexpected default cfg: %+v", cfg)
	}
}

type fakeRichIssueFetcher struct {
	fakeIssueFetcher
	states   []linear.WorkflowState
	comments []linear.Comment
}

func (f *fakeRichIssueFetcher) ListTeamStates(_ context.Context, _ string) ([]linear.WorkflowState, error) {
	return f.states, f.err
}

func (f *fakeRichIssueFetcher) ListIssueComments(_ context.Context, _ string) ([]linear.Comment, error) {
	return f.comments, f.err
}

func TestBridge_PlanReviewBoardDragToPlanningAndInProgress(t *testing.T) {
	secret := []byte("test-secret")
	now := time.Date(2026, 12, 6, 12, 30, 0, 0, time.UTC)
	disp := &fakeDispatcher{}
	fetcher := &fakeRichIssueFetcher{
		states: []linear.WorkflowState{
			{ID: "st-plan-review", Name: "Plan Review", Type: "started"},
			{ID: "st-planning", Name: "Planning", Type: "started"},
			{ID: "st-in-progress", Name: "In Progress", Type: "started"},
		},
		comments: []linear.Comment{
			{ID: "c1", Body: "## Implementation Plan", CreatedAt: "2026-12-06T12:00:00Z", BotActor: &linear.Actor{ID: "app-1", Name: "Hatchery"}},
			{ID: "c2", Body: "Please also handle zero values", CreatedAt: "2026-12-06T12:05:00Z", User: &linear.Actor{ID: "u1", Name: "Sachin"}},
		},
	}

	b := &bridge{
		webhookSecret: secret,
		router: linear.RouterConfig{
			AppActorID:   "app-1",
			ProjectNames: []string{"hatchery-test"},
		},
		issues:     fetcher,
		dispatcher: disp,
		now:        func() time.Time { return now },
	}
	h := b.handler()

	// Drag Plan Review -> Planning: emits plan/revise with human comment feedback.
	revisePayload := `{"action":"update","type":"Issue","webhookTimestamp":1796560200000,"actor":{"id":"u1","type":"user","name":"Sachin"},"updatedFrom":{"stateId":"st-plan-review"},"data":{"id":"iss-1","identifier":"SAC-303","title":"Add Multiply","state":{"id":"st-planning","name":"Planning"},"team":{"id":"t1","key":"SAC"},"project":{"id":"p1","name":"hatchery-test"}}}`
	req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewBufferString(revisePayload))
	req.Header.Set(linear.SignatureHeader, sign([]byte(revisePayload), secret))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("revise drag status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(disp.pushed) != 1 || disp.pushed[0].Gate != "plan" || disp.pushed[0].Action != "revise" || disp.pushed[0].Feedback != "Please also handle zero values" {
		t.Fatalf("unexpected pushed revise event: %+v", disp.pushed)
	}

	// Drag Plan Review -> In Progress: emits plan/approve.
	approvePayload := `{"action":"update","type":"Issue","webhookTimestamp":1796560200000,"actor":{"id":"u1","type":"user","name":"Sachin"},"updatedFrom":{"stateId":"st-plan-review"},"data":{"id":"iss-1","identifier":"SAC-303","title":"Add Multiply","state":{"id":"st-in-progress","name":"In Progress"},"team":{"id":"t1","key":"SAC"},"project":{"id":"p1","name":"hatchery-test"}}}`
	req = httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewBufferString(approvePayload))
	req.Header.Set(linear.SignatureHeader, sign([]byte(approvePayload), secret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve drag status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(disp.pushed) != 2 || disp.pushed[1].Gate != "plan" || disp.pushed[1].Action != "approve" {
		t.Fatalf("unexpected pushed approve event: %+v", disp.pushed)
	}
}

func TestBridge_ForgejoWebhooks(t *testing.T) {
	forgeSecret := []byte("forge-secret")
	disp := &fakeDispatcher{}
	b := &bridge{
		webhookSecret:      []byte("linear-secret"),
		forgeWebhookSecret: forgeSecret,
		router: linear.RouterConfig{
			Projects: map[string]linear.ProjectConfig{
				"hatchery-test": {
					Repo:        "sachin/hatchery-test",
					BotUsername: "hatchery-bot",
				},
			},
		},
		dispatcher: disp,
	}
	h := b.handler()

	// Bad signature rejected.
	req := httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", bytes.NewBufferString(`{}`))
	req.Header.Set(forge.ForgejoSignatureHeader, "bad")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad sig status = %d, want 401", rec.Code)
	}

	// Untracked repo ignored.
	untracked := `{"repository":{"full_name":"other/repo"},"sha":"abc123","state":"success"}`
	req = httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", bytes.NewBufferString(untracked))
	req.Header.Set(forge.ForgejoSignatureHeader, sign([]byte(untracked), forgeSecret))
	req.Header.Set(forge.ForgejoEventHeader, "status")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(disp.forgeCIEvts) != 0 {
		t.Fatalf("untracked repo: code=%d events=%+v", rec.Code, disp.forgeCIEvts)
	}

	// CI status event pushed.
	ciPayload := `{"repository":{"full_name":"sachin/hatchery-test"},"sha":"abc1234567","state":"failure"}`
	req = httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", bytes.NewBufferString(ciPayload))
	req.Header.Set(forge.ForgejoSignatureHeader, sign([]byte(ciPayload), forgeSecret))
	req.Header.Set(forge.ForgejoEventHeader, "status")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(disp.forgeCIEvts) != 1 || disp.forgeCIEvts[0].State != "failure" {
		t.Fatalf("ci webhook: code=%d body=%s events=%+v", rec.Code, rec.Body.String(), disp.forgeCIEvts)
	}

	// PR approved event pushed.
	prPayload := `{"repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"sachin"},"pull_request":{"number":9}}`
	req = httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", bytes.NewBufferString(prPayload))
	req.Header.Set(forge.ForgejoSignatureHeader, sign([]byte(prPayload), forgeSecret))
	req.Header.Set(forge.ForgejoEventHeader, "pull_request_approved")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(disp.forgePREvts) != 1 || disp.forgePREvts[0].Action != "approved" || disp.forgePREvts[0].PRNumber != 9 {
		t.Fatalf("pr webhook: code=%d body=%s events=%+v", rec.Code, rec.Body.String(), disp.forgePREvts)
	}
}

func TestBridge_TriggersBugFlowWithLabelHydrationAndReproGate(t *testing.T) {
	now := time.Date(2026, 12, 8, 6, 30, 0, 0, time.UTC)
	secret := []byte("secret")
	disp := &fakeDispatcher{runID: "bug-run-42"}
	fetcher := &fakeIssueFetcher{
		issue: linear.Issue{
			ID:         "uuid-bug-1",
			Identifier: "SAC-601",
			Title:      "Panic when webhook body truncated",
			State:      linear.WorkflowState{ID: "st-todo", Name: "Todo"},
			Team:       linear.Team{ID: "t1", Key: "SAC"},
			Project:    &linear.Project{ID: "p1", Name: "hatchery-test"},
			Labels:     []linear.IssueLabel{{ID: "lbl-bug", Name: "Bug"}},
		},
	}
	b := &bridge{
		webhookSecret: secret,
		router: linear.RouterConfig{
			AppActorID:    "app-1",
			TriggerStates: []string{"Ready", "Todo"},
			ProjectNames:  []string{"hatchery-test"},
			DefaultRepo:   "sachin/hatchery-test",
		},
		issues:     fetcher,
		dispatcher: disp,
		now:        func() time.Time { return now },
	}
	h := b.handler()

	// 1. Webhook omits data.labels (sending only labelIds) -> hydrated via GetIssue -> TriggerBugFlow.
	hydratedPayload, _ := json.Marshal(map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "human-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data": map[string]any{
			"id":         "uuid-bug-1",
			"identifier": "SAC-601",
			"title":      "Panic when webhook body truncated",
			"state":      map[string]any{"id": "st-todo", "name": "Todo"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p1", "name": "hatchery-test"},
			"labelIds":   []string{"lbl-bug"},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(hydratedPayload))
	req.Header.Set(linear.SignatureHeader, sign(hydratedPayload, secret))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bug webhook status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(disp.triggeredBugs) != 1 || len(disp.triggered) != 0 {
		t.Fatalf("triggeredBugs=%+v triggered=%+v, want 1 bug-flow and 0 dev-flow", disp.triggeredBugs, disp.triggered)
	}
	gotBug := disp.triggeredBugs[0]
	if gotBug.IssueID != "SAC-601" || !gotBug.WaitForHuman || gotBug.AutoMerge == nil || !*gotBug.AutoMerge {
		t.Fatalf("unexpected bug trigger payload: %+v", gotBug)
	}

	// 2. Self-authored application update on Bug issue is ignored.
	selfPayload, _ := json.Marshal(map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "app-1", "type": "application"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data": map[string]any{
			"id":    "uuid-bug-1",
			"state": map[string]any{"id": "st-todo", "name": "Todo"},
		},
	})
	req = httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(selfPayload))
	req.Header.Set(linear.SignatureHeader, sign(selfPayload, secret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(disp.triggeredBugs) != 1 {
		t.Fatalf("self-authored event should be ignored: code=%d bugs=%d", rec.Code, len(disp.triggeredBugs))
	}

	// 3. Repro human gate comment (/resume repro & /abort repro) in Needs Human.
	fetcher.issue.State = linear.WorkflowState{ID: "st-nh", Name: "Needs Human"}
	for _, commentText := range []string{"/resume repro trigger with curl -d '{}'", "/abort repro"} {
		cBody, _ := json.Marshal(map[string]any{
			"action":           "create",
			"type":             "Comment",
			"webhookTimestamp": now.UnixMilli(),
			"actor":            map[string]any{"id": "human-1", "type": "user"},
			"data": map[string]any{
				"id":      "c-repro",
				"issueId": "uuid-bug-1",
				"userId":  "human-1",
				"body":    commentText,
			},
		})
		req = httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(cBody))
		req.Header.Set(linear.SignatureHeader, sign(cBody, secret))
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("comment %q status = %d body=%s", commentText, rec.Code, rec.Body.String())
		}
	}
	if len(disp.pushed) != 2 || disp.pushed[0].Gate != "repro" || disp.pushed[0].Action != "resume" || disp.pushed[1].Gate != "repro" || disp.pushed[1].Action != "abort" {
		t.Fatalf("unexpected repro gate events: %+v", disp.pushed)
	}

	// 4. TriggerBugFlow failure returns 502 Bad Gateway.
	disp.err = errors.New("hatchet unavailable")
	req = httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(hydratedPayload))
	req.Header.Set(linear.SignatureHeader, sign(hydratedPayload, secret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on TriggerBugFlow error, got %d", rec.Code)
	}
}
