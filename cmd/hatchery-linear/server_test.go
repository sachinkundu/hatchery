package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hatchery/internal/feedback"
	"hatchery/internal/forge"
	"hatchery/internal/linear"
)

type fakeDispatcher struct {
	triggered               []linear.TriggerPayload
	triggeredBugs           []linear.TriggerPayload
	triggeredEpicLaunches   []linear.TriggerPayload
	triggeredEpicReconciles []linear.EpicReconcilePayload
	triggeredFeedback       []feedback.TriggerPayload
	triggeredCompoundRevise []forge.CompoundRevisePayload
	pushed                  []linear.HumanResponsePayload
	forgePREvts             []forge.PRWebhookEvent
	forgeCIEvts             []forge.CIWebhookEvent
	runID                   string
	err                     error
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

func (f *fakeDispatcher) TriggerEpicLaunch(_ context.Context, payload linear.TriggerPayload) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.triggeredEpicLaunches = append(f.triggeredEpicLaunches, payload)
	return f.runID, nil
}

func (f *fakeDispatcher) TriggerEpicReconcile(_ context.Context, payload linear.EpicReconcilePayload) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.triggeredEpicReconciles = append(f.triggeredEpicReconciles, payload)
	return f.runID, nil
}

func (f *fakeDispatcher) TriggerFeedbackFlow(_ context.Context, payload feedback.TriggerPayload) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.triggeredFeedback = append(f.triggeredFeedback, payload)
	return f.runID, nil
}

func (f *fakeDispatcher) TriggerCompoundRevise(_ context.Context, payload forge.CompoundRevisePayload) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.triggeredCompoundRevise = append(f.triggeredCompoundRevise, payload)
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
	t.Setenv("HATCHET_CLIENT_TOKEN", "")
	t.Setenv("HATCHET_STAGING_CLIENT_TOKEN", "")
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
	if _, err := loadBridgeConfig(); err == nil {
		t.Fatal("expected error when HATCHET_CLIENT_TOKEN missing")
	}
	t.Setenv("HATCHET_CLIENT_TOKEN", "test-prod-token")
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
	if cfg.listenAddr != defaultListenAddr || len(cfg.triggerStates) != 2 || len(cfg.projects) != 1 || cfg.prodHatchetToken != "test-prod-token" {
		t.Fatalf("unexpected default cfg: %+v", cfg)
	}

	// Staging project in registry without staging token fails closed during loadBridgeConfig.
	stagingProjFile := filepath.Join(t.TempDir(), "projects-staging.json")
	if err := os.WriteFile(stagingProjFile, []byte(`{"projects":{"hatchery-test":{"git_provider":"forgejo","git_remote":"https://forgejo.local/sachin/hatchery-test.git","repo":"sachin/hatchery-test","env":"staging"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHERY_PROJECTS_FILE", stagingProjFile)
	if _, err := loadBridgeConfig(); err == nil {
		t.Fatal("expected fail-closed error when staging project is configured without staging token")
	}
	t.Setenv("HATCHET_STAGING_CLIENT_TOKEN", "test-stg-token")
	cfg, err = loadBridgeConfig()
	if err != nil {
		t.Fatalf("loadBridgeConfig with staging token: %v", err)
	}
	if cfg.stagingHatchetToken != "test-stg-token" || !cfg.hasStaging {
		t.Fatalf("staging config = (token=%q, hasStaging=%v), want (test-stg-token, true)", cfg.stagingHatchetToken, cfg.hasStaging)
	}

	// Conflicting envs for the same repository fail closed during loadBridgeConfig.
	conflictProjFile := filepath.Join(t.TempDir(), "projects-conflict.json")
	if err := os.WriteFile(conflictProjFile, []byte(`{"projects":{"p-prod":{"git_provider":"forgejo","git_remote":"https://forgejo.local/sachin/shared.git","repo":"sachin/shared","env":"prod"},"p-stg":{"git_provider":"forgejo","git_remote":"https://forgejo.local/sachin/shared.git","repo":"SACHIN/SHARED","env":"staging"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHERY_PROJECTS_FILE", conflictProjFile)
	if _, err := loadBridgeConfig(); err == nil {
		t.Fatal("expected fail-closed error when one repository maps to conflicting envs")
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

func (f *fakeDispatcher) totalCalls() int {
	return len(f.triggered) + len(f.triggeredBugs) + len(f.triggeredEpicLaunches) + len(f.triggeredEpicReconciles) +
		len(f.triggeredFeedback) + len(f.pushed) + len(f.forgePREvts) + len(f.forgeCIEvts)
}

func TestValidateStagingConfigAndLoadOptionalSecret(t *testing.T) {
	prodOnly := map[string]linear.ProjectConfig{
		"polestr": {Repo: "sachin/polestr", Env: linear.EnvProd},
	}
	mixed := map[string]linear.ProjectConfig{
		"polestr":       {Repo: "sachin/polestr", Env: linear.EnvProd},
		"hatchery-test": {Repo: "sachin/hatchery-test", Env: linear.EnvStaging},
	}

	// Staging project without token -> fail-closed error.
	if has, err := validateStagingConfig(mixed, ""); err == nil || has {
		t.Fatalf("validateStagingConfig(mixed, empty) = (%v, %v), want (false, err)", has, err)
	}
	// Staging project with token -> enabled.
	if has, err := validateStagingConfig(mixed, "test-stg-token"); err != nil || !has {
		t.Fatalf("validateStagingConfig(mixed, token) = (%v, %v), want (true, nil)", has, err)
	}
	// Prod-only projects without token -> disabled without error.
	if has, err := validateStagingConfig(prodOnly, ""); err != nil || has {
		t.Fatalf("validateStagingConfig(prodOnly, empty) = (%v, %v), want (false, nil)", has, err)
	}
	// Prod-only projects with token -> enabled without error.
	if has, err := validateStagingConfig(prodOnly, "test-stg-token"); err != nil || !has {
		t.Fatalf("validateStagingConfig(prodOnly, token) = (%v, %v), want (true, nil)", has, err)
	}

	// loadOptionalSecret returns empty without error when credential file does not exist.
	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	t.Setenv("HATCHET_STAGING_CLIENT_TOKEN", "")
	got, err := loadOptionalSecret("HATCHET_STAGING_CLIENT_TOKEN", "hatchet-staging-token")
	if err != nil || got != "" {
		t.Fatalf("loadOptionalSecret(missing) = (%q, %v), want (\"\", nil)", got, err)
	}
	// Present credential file is loaded.
	if err := os.WriteFile(filepath.Join(dir, "hatchet-staging-token"), []byte("test-stg-cred\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = loadOptionalSecret("HATCHET_STAGING_CLIENT_TOKEN", "hatchet-staging-token")
	if err != nil || got != "test-stg-cred" {
		t.Fatalf("loadOptionalSecret(file) = (%q, %v), want (test-stg-cred, nil)", got, err)
	}
	// Environment variable takes precedence over credential file.
	t.Setenv("HATCHET_STAGING_CLIENT_TOKEN", "test-stg-env")
	got, err = loadOptionalSecret("HATCHET_STAGING_CLIENT_TOKEN", "hatchet-staging-token")
	if err != nil || got != "test-stg-env" {
		t.Fatalf("loadOptionalSecret(env) = (%q, %v), want (test-stg-env, nil)", got, err)
	}
}

func TestBridge_DualTenantIsolation(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 30, 0, 0, time.UTC)
	linearSecret := []byte("linear-secret")
	forgeSecret := []byte("forge-secret")
	ghSecret := []byte("gh-secret")

	prodDisp := &fakeDispatcher{runID: "prod-run"}
	stagingDisp := &fakeDispatcher{runID: "stg-run"}

	fetcher := &fakeRichIssueFetcher{
		states: []linear.WorkflowState{
			{ID: "st-plan-review", Name: "Plan Review", Type: "started"},
			{ID: "st-in-progress", Name: "In Progress", Type: "started"},
		},
	}

	b := &bridge{
		webhookSecret:       linearSecret,
		forgeWebhookSecret:  forgeSecret,
		githubWebhookSecret: ghSecret,
		router: linear.RouterConfig{
			AppActorID:    "app-1",
			TriggerStates: []string{"Ready", "Todo"},
			Projects: map[string]linear.ProjectConfig{
				"polestr": {
					Repo:        "sachin/polestr",
					BotUsername: "hatchery[bot]",
					Env:         linear.EnvProd,
				},
				"hatchery": {
					Repo:        "sachin/hatchery",
					BotUsername: "hatchery-bot",
					Env:         linear.EnvProd,
				},
				"hatchery-test": {
					Repo:        "sachin/hatchery-test",
					BotUsername: "hatchery-bot",
					Env:         linear.EnvStaging,
				},
				"hatchery-ios-test": {
					Repo:        "sachin/hatchery-ios-test",
					BotUsername: "hatchery[bot]",
					Env:         linear.EnvStaging,
				},
			},
		},
		issues:            fetcher,
		dispatcher:        prodDisp,
		stagingDispatcher: stagingDisp,
		now:               func() time.Time { return now },
	}
	h := b.handler()

	postLinear := func(payload map[string]any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(body))
		req.Header.Set(linear.SignatureHeader, sign(body, linearSecret))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Linear dev-flow trigger: prod vs staging.
	for _, tc := range []struct {
		project string
		issueID string
	}{
		{project: "hatchery", issueID: "SAC-801"},
		{project: "hatchery-test", issueID: "SAC-802"},
	} {
		rec := postLinear(map[string]any{
			"action":           "update",
			"type":             "Issue",
			"webhookTimestamp": now.UnixMilli(),
			"actor":            map[string]any{"id": "human-1", "type": "user"},
			"updatedFrom":      map[string]any{"stateId": "st-backlog"},
			"data": map[string]any{
				"id":         "uuid-" + tc.issueID,
				"identifier": tc.issueID,
				"title":      "Dev feature",
				"state":      map[string]any{"id": "st-todo", "name": "Todo"},
				"team":       map[string]any{"id": "t1", "key": "SAC"},
				"project":    map[string]any{"id": "p-" + tc.project, "name": tc.project},
				"labels":     []map[string]any{},
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("dev-flow %s status=%d body=%s", tc.project, rec.Code, rec.Body.String())
		}
	}
	if len(prodDisp.triggered) != 1 || prodDisp.triggered[0].IssueID != "SAC-801" {
		t.Fatalf("prod triggered = %+v, want [SAC-801]", prodDisp.triggered)
	}
	if len(stagingDisp.triggered) != 1 || stagingDisp.triggered[0].IssueID != "SAC-802" {
		t.Fatalf("staging triggered = %+v, want [SAC-802]", stagingDisp.triggered)
	}

	// 2. Linear bug-flow trigger: prod vs staging.
	for _, tc := range []struct {
		project string
		issueID string
	}{
		{project: "hatchery", issueID: "SAC-803"},
		{project: "hatchery-test", issueID: "SAC-804"},
	} {
		rec := postLinear(map[string]any{
			"action":           "update",
			"type":             "Issue",
			"webhookTimestamp": now.UnixMilli(),
			"actor":            map[string]any{"id": "human-1", "type": "user"},
			"updatedFrom":      map[string]any{"stateId": "st-backlog"},
			"data": map[string]any{
				"id":         "uuid-" + tc.issueID,
				"identifier": tc.issueID,
				"title":      "Bug fix",
				"state":      map[string]any{"id": "st-todo", "name": "Todo"},
				"team":       map[string]any{"id": "t1", "key": "SAC"},
				"project":    map[string]any{"id": "p-" + tc.project, "name": tc.project},
				"labels":     []map[string]any{{"id": "l-bug", "name": "Bug"}},
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("bug-flow %s status=%d body=%s", tc.project, rec.Code, rec.Body.String())
		}
	}
	if len(prodDisp.triggeredBugs) != 1 || prodDisp.triggeredBugs[0].IssueID != "SAC-803" {
		t.Fatalf("prod triggeredBugs = %+v, want [SAC-803]", prodDisp.triggeredBugs)
	}
	if len(stagingDisp.triggeredBugs) != 1 || stagingDisp.triggeredBugs[0].IssueID != "SAC-804" {
		t.Fatalf("staging triggeredBugs = %+v, want [SAC-804]", stagingDisp.triggeredBugs)
	}

	// 3. Linear comment command (/resume auth): prod vs staging.
	for _, tc := range []struct {
		project string
		issueID string
	}{
		{project: "hatchery", issueID: "SAC-805"},
		{project: "hatchery-test", issueID: "SAC-806"},
	} {
		fetcher.issue = linear.Issue{
			ID:         "uuid-" + tc.issueID,
			Identifier: tc.issueID,
			State:      linear.WorkflowState{ID: "st-nh", Name: "Needs Human"},
			Team:       linear.Team{ID: "t1", Key: "SAC"},
			Project:    &linear.Project{ID: "p-" + tc.project, Name: tc.project},
		}
		rec := postLinear(map[string]any{
			"action":           "create",
			"type":             "Comment",
			"webhookTimestamp": now.UnixMilli(),
			"actor":            map[string]any{"id": "human-1", "type": "user"},
			"data": map[string]any{
				"id":      "c-" + tc.issueID,
				"issueId": "uuid-" + tc.issueID,
				"userId":  "human-1",
				"body":    "/resume auth",
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("comment %s status=%d body=%s", tc.project, rec.Code, rec.Body.String())
		}
	}

	// 4. Linear Plan Review board drag -> In Progress (approve): prod vs staging.
	for _, tc := range []struct {
		project string
		issueID string
	}{
		{project: "hatchery", issueID: "SAC-807"},
		{project: "hatchery-test", issueID: "SAC-808"},
	} {
		rec := postLinear(map[string]any{
			"action":           "update",
			"type":             "Issue",
			"webhookTimestamp": now.UnixMilli(),
			"actor":            map[string]any{"id": "human-1", "type": "user"},
			"updatedFrom":      map[string]any{"stateId": "st-plan-review"},
			"data": map[string]any{
				"id":         "uuid-" + tc.issueID,
				"identifier": tc.issueID,
				"title":      "Plan approval",
				"state":      map[string]any{"id": "st-in-progress", "name": "In Progress"},
				"team":       map[string]any{"id": "t1", "key": "SAC"},
				"project":    map[string]any{"id": "p-" + tc.project, "name": tc.project},
				"labels":     []map[string]any{},
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("plan drag %s status=%d body=%s", tc.project, rec.Code, rec.Body.String())
		}
	}
	if len(prodDisp.pushed) != 2 || prodDisp.pushed[0].IssueID != "SAC-805" || prodDisp.pushed[1].IssueID != "SAC-807" {
		t.Fatalf("prod pushed = %+v, want [SAC-805, SAC-807]", prodDisp.pushed)
	}
	if len(stagingDisp.pushed) != 2 || stagingDisp.pushed[0].IssueID != "SAC-806" || stagingDisp.pushed[1].IssueID != "SAC-808" {
		t.Fatalf("staging pushed = %+v, want [SAC-806, SAC-808]", stagingDisp.pushed)
	}

	// 5. Forgejo PR & CI webhooks: prod vs staging.
	postForgejo := func(event, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", bytes.NewBufferString(body))
		req.Header.Set(forge.ForgejoSignatureHeader, sign([]byte(body), forgeSecret))
		req.Header.Set(forge.ForgejoEventHeader, event)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, repo := range []string{"sachin/hatchery", "sachin/hatchery-test"} {
		rec := postForgejo("pull_request_approved", `{"repository":{"full_name":"`+repo+`"},"sender":{"login":"sachin"},"pull_request":{"number":11}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("forgejo pr %s status=%d body=%s", repo, rec.Code, rec.Body.String())
		}
		rec = postForgejo("status", `{"repository":{"full_name":"`+repo+`"},"sha":"abc123","state":"success"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("forgejo ci %s status=%d body=%s", repo, rec.Code, rec.Body.String())
		}
	}

	// 6. GitHub PR & CI webhooks: prod vs staging.
	postGitHub := func(event, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewBufferString(body))
		req.Header.Set(forge.HubSignature256Header, "sha256="+sign([]byte(body), ghSecret))
		req.Header.Set(forge.GitHubEventHeader, event)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, repo := range []string{"sachin/polestr", "sachin/hatchery-ios-test"} {
		rec := postGitHub("pull_request_review", `{"action":"submitted","repository":{"full_name":"`+repo+`"},"sender":{"login":"sachin"},"pull_request":{"number":12},"review":{"state":"approved"}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("github pr %s status=%d body=%s", repo, rec.Code, rec.Body.String())
		}
		rec = postGitHub("check_run", `{"action":"completed","repository":{"full_name":"`+repo+`"},"check_run":{"head_sha":"def456","status":"completed","conclusion":"success"}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("github ci %s status=%d body=%s", repo, rec.Code, rec.Body.String())
		}
	}

	if len(prodDisp.forgePREvts) != 2 || prodDisp.forgePREvts[0].Repo != "sachin/hatchery" || prodDisp.forgePREvts[1].Repo != "sachin/polestr" {
		t.Fatalf("prod forgePREvts = %+v", prodDisp.forgePREvts)
	}
	if len(stagingDisp.forgePREvts) != 2 || stagingDisp.forgePREvts[0].Repo != "sachin/hatchery-test" || stagingDisp.forgePREvts[1].Repo != "sachin/hatchery-ios-test" {
		t.Fatalf("staging forgePREvts = %+v", stagingDisp.forgePREvts)
	}
	if len(prodDisp.forgeCIEvts) != 2 || prodDisp.forgeCIEvts[0].Repo != "sachin/hatchery" || prodDisp.forgeCIEvts[1].Repo != "sachin/polestr" {
		t.Fatalf("prod forgeCIEvts = %+v", prodDisp.forgeCIEvts)
	}
	if len(stagingDisp.forgeCIEvts) != 2 || stagingDisp.forgeCIEvts[0].Repo != "sachin/hatchery-test" || stagingDisp.forgeCIEvts[1].Repo != "sachin/hatchery-ios-test" {
		t.Fatalf("staging forgeCIEvts = %+v", stagingDisp.forgeCIEvts)
	}
}

func TestBridge_StagingFailsClosedWithoutStagingDispatcher(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 30, 0, 0, time.UTC)
	linearSecret := []byte("linear-secret")
	forgeSecret := []byte("forge-secret")
	ghSecret := []byte("gh-secret")

	prodDisp := &fakeDispatcher{runID: "prod-run"}
	fetcher := &fakeRichIssueFetcher{
		fakeIssueFetcher: fakeIssueFetcher{
			issue: linear.Issue{
				ID:         "uuid-stg",
				Identifier: "SAC-900",
				State:      linear.WorkflowState{ID: "st-nh", Name: "Needs Human"},
				Team:       linear.Team{ID: "t1", Key: "SAC"},
				Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
			},
		},
		states: []linear.WorkflowState{
			{ID: "st-plan-review", Name: "Plan Review", Type: "started"},
			{ID: "st-in-progress", Name: "In Progress", Type: "started"},
		},
	}

	b := &bridge{
		webhookSecret:       linearSecret,
		forgeWebhookSecret:  forgeSecret,
		githubWebhookSecret: ghSecret,
		router: linear.RouterConfig{
			AppActorID:    "app-1",
			TriggerStates: []string{"Todo"},
			Projects: map[string]linear.ProjectConfig{
				"hatchery-test": {
					Repo:        "sachin/hatchery-test",
					BotUsername: "hatchery-bot",
					Env:         linear.EnvStaging,
				},
				"hatchery-ios-test": {
					Repo:        "sachin/hatchery-ios-test",
					BotUsername: "hatchery[bot]",
					Env:         linear.EnvStaging,
				},
			},
		},
		issues:            fetcher,
		dispatcher:        prodDisp,
		stagingDispatcher: nil, // intentionally omitted
		now:               func() time.Time { return now },
	}
	h := b.handler()

	postLinear := func(name string, payload map[string]any) {
		t.Helper()
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(body))
		req.Header.Set(linear.SignatureHeader, sign(body, linearSecret))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("%s: status=%d, want 502; body=%s", name, rec.Code, rec.Body.String())
		}
	}

	// Staging Linear dev-flow trigger -> 502.
	postLinear("staging dev-flow", map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "human-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data": map[string]any{
			"id":         "uuid-stg-1",
			"identifier": "SAC-901",
			"title":      "Staging dev",
			"state":      map[string]any{"id": "st-todo", "name": "Todo"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
			"labels":     []map[string]any{},
		},
	})

	// Staging Linear bug-flow trigger -> 502.
	postLinear("staging bug-flow", map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "human-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data": map[string]any{
			"id":         "uuid-stg-2",
			"identifier": "SAC-902",
			"title":      "Staging bug",
			"state":      map[string]any{"id": "st-todo", "name": "Todo"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
			"labels":     []map[string]any{{"id": "l-bug", "name": "Bug"}},
		},
	})

	// Staging Linear comment command -> 502.
	postLinear("staging comment", map[string]any{
		"action":           "create",
		"type":             "Comment",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "human-1", "type": "user"},
		"data": map[string]any{
			"id":      "c-stg",
			"issueId": "uuid-stg",
			"userId":  "human-1",
			"body":    "/resume auth",
		},
	})

	// Staging Linear Plan Review drag -> 502.
	postLinear("staging plan drag", map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "human-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-plan-review"},
		"data": map[string]any{
			"id":         "uuid-stg-3",
			"identifier": "SAC-903",
			"title":      "Staging drag",
			"state":      map[string]any{"id": "st-in-progress", "name": "In Progress"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
			"labels":     []map[string]any{},
		},
	})

	// Staging Forgejo PR & CI webhooks -> 502.
	for _, tc := range []struct {
		event string
		body  string
	}{
		{event: "pull_request_approved", body: `{"repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"sachin"},"pull_request":{"number":5}}`},
		{event: "status", body: `{"repository":{"full_name":"sachin/hatchery-test"},"sha":"abc123","state":"success"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", bytes.NewBufferString(tc.body))
		req.Header.Set(forge.ForgejoSignatureHeader, sign([]byte(tc.body), forgeSecret))
		req.Header.Set(forge.ForgejoEventHeader, tc.event)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("staging forgejo %s: status=%d, want 502", tc.event, rec.Code)
		}
	}

	// Staging GitHub PR & CI webhooks -> 502.
	for _, tc := range []struct {
		event string
		body  string
	}{
		{event: "pull_request_review", body: `{"action":"submitted","repository":{"full_name":"sachin/hatchery-ios-test"},"sender":{"login":"sachin"},"pull_request":{"number":6},"review":{"state":"approved"}}`},
		{event: "check_run", body: `{"action":"completed","repository":{"full_name":"sachin/hatchery-ios-test"},"check_run":{"head_sha":"def456","status":"completed","conclusion":"success"}}`},
	} {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewBufferString(tc.body))
		req.Header.Set(forge.HubSignature256Header, "sha256="+sign([]byte(tc.body), ghSecret))
		req.Header.Set(forge.GitHubEventHeader, tc.event)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("staging github %s: status=%d, want 502", tc.event, rec.Code)
		}
	}

	// Critical invariant: ZERO calls ever leaked to production dispatcher!
	if prodDisp.totalCalls() != 0 {
		t.Fatalf("prod dispatcher received %d calls on staging fail-closed events, want 0", prodDisp.totalCalls())
	}
}

func TestBridge_ForgePRMergedNudgesCDSyncOnlyForStagingCDRepos(t *testing.T) {
	forgeSecret := []byte("forge-secret")
	disp := &fakeDispatcher{}
	syncCh := make(chan struct{}, 4)

	b := &bridge{
		forgeWebhookSecret: forgeSecret,
		router: linear.RouterConfig{
			Projects: map[string]linear.ProjectConfig{
				"hatchery": {
					Repo:        "sachin/hatchery",
					BotUsername: "hatchery-bot",
					Env:         linear.EnvProd,
					StagingCD:   true,
				},
				"polestr": {
					Repo:        "sachin/polestr",
					BotUsername: "hatchery-bot",
					Env:         linear.EnvProd,
					StagingCD:   false,
				},
			},
		},
		dispatcher: disp,
		cdSyncer: func(_ context.Context) {
			syncCh <- struct{}{}
		},
	}
	h := b.handler()

	sendForgejo := func(event, body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", bytes.NewBufferString(body))
		req.Header.Set(forge.ForgejoSignatureHeader, sign([]byte(body), forgeSecret))
		req.Header.Set(forge.ForgejoEventHeader, event)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body = %s", event, rec.Code, rec.Body.String())
		}
	}

	// 1. Merged PR on staging_cd=false repo must NOT trigger cdSyncer.
	sendForgejo("pull_request", `{"action":"closed","repository":{"full_name":"sachin/polestr"},"sender":{"login":"sachin"},"pull_request":{"number":10,"merged":true}}`)
	// 2. Closed (unmerged) PR on staging_cd=true repo must NOT trigger cdSyncer.
	sendForgejo("pull_request", `{"action":"closed","repository":{"full_name":"sachin/hatchery"},"sender":{"login":"sachin"},"pull_request":{"number":11,"merged":false}}`)
	// 3. Approved (not yet merged) PR on staging_cd=true repo must NOT trigger cdSyncer.
	sendForgejo("pull_request_approved", `{"repository":{"full_name":"sachin/hatchery"},"sender":{"login":"sachin"},"pull_request":{"number":12}}`)

	select {
	case <-syncCh:
		t.Fatal("unexpected cdSyncer call before merged PR on staging_cd=true repo")
	case <-time.After(50 * time.Millisecond):
	}

	// 4. Merged PR on staging_cd=true repo triggers cdSyncer asynchronously.
	sendForgejo("pull_request", `{"action":"closed","repository":{"full_name":"sachin/hatchery"},"sender":{"login":"sachin"},"pull_request":{"number":12,"merged":true}}`)

	select {
	case <-syncCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cdSyncer nudge on merged PR for staging_cd=true repo")
	}

	// Verify hasStagingCDProject and newCDSyncer against a real unix socket.
	if !hasStagingCDProject(b.router.Projects) {
		t.Fatal("expected hasStagingCDProject = true")
	}
	if hasStagingCDProject(map[string]linear.ProjectConfig{"polestr": {Repo: "sachin/polestr"}}) {
		t.Fatal("expected hasStagingCDProject = false")
	}

	sockDir, err := os.MkdirTemp("/tmp", "hcd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "cd.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	hitCh := make(chan string, 1)
	unixSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitCh <- r.Method + " " + r.URL.Path
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok","action":"pending_ci"}`))
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = unixSrv.Serve(ln) }()
	defer func() { _ = unixSrv.Close() }()

	syncer := newCDSyncer(sockPath)
	syncer(context.Background())

	select {
	case got := <-hitCh:
		if got != "POST /sync-main" {
			t.Fatalf("cdSyncer request = %q, want POST /sync-main", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for newCDSyncer POST /sync-main")
	}
}

func TestForgejoWebhookTriggersCompoundRevise(t *testing.T) {
	const secret = "forgejo-secret"
	disp := &fakeDispatcher{runID: "revise-run-1"}
	prStore, err := newPRStateStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &bridge{
		forgeWebhookSecret: []byte(secret),
		dispatcher:         disp,
		prStates:           prStore,
		router: linear.RouterConfig{
			Projects: map[string]linear.ProjectConfig{
				"polestr": {
					Repo:        "sachin/polestr",
					BotUsername: "hatchery-bot",
					Compound:    linear.CompoundConfig{Enabled: true},
				},
				"other": {
					Repo:        "sachin/other",
					BotUsername: "hatchery-bot",
					Compound:    linear.CompoundConfig{Enabled: false},
				},
			},
		},
	}

	postForgejo := func(event, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/forgejo", bytes.NewBufferString(body))
		req.Header.Set(forge.ForgejoEventTypeHeader, event)
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(body))
		req.Header.Set(forge.ForgejoSignatureHeader, hex.EncodeToString(mac.Sum(nil)))
		rec := httptest.NewRecorder()
		b.handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Compound PR review REQUEST_CHANGES triggers compound-revise.
	rec := postForgejo("pull_request_review_rejected", `{
		"repository":{"full_name":"sachin/polestr"},
		"sender":{"login":"sachin"},
		"pull_request":{"number":44,"title":"[Compound 2026-12-15] Fix demo","state":"open","head":{"ref":"hatchery/compound"}}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(disp.triggeredCompoundRevise) != 1 {
		t.Fatalf("triggeredCompoundRevise = %+v, want 1", disp.triggeredCompoundRevise)
	}
	if got := disp.triggeredCompoundRevise[0]; got.Repo != "sachin/polestr" || got.PRNumber != 44 || got.EventAction != "request_changes" {
		t.Fatalf("payload[0] = %+v", got)
	}

	// 2. Follow-up issue_comment without pull_request object still matches via prStateStore.
	rec = postForgejo("issue_comment", `{
		"action":"created",
		"is_pull":true,
		"repository":{"full_name":"sachin/polestr"},
		"sender":{"login":"sachin"},
		"issue":{"number":44,"pull_request":{}}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if len(disp.triggeredCompoundRevise) != 2 || disp.triggeredCompoundRevise[1].EventAction != "comment" {
		t.Fatalf("expected issue_comment to trigger compound-revise via stored PR meta, got %+v", disp.triggeredCompoundRevise)
	}

	// 3. Approval triggers compound-revise for auto-merge.
	rec = postForgejo("pull_request_review_approved", `{
		"repository":{"full_name":"sachin/polestr"},
		"sender":{"login":"sachin"},
		"pull_request":{"number":44,"title":"[Compound 2026-12-15] Fix demo","state":"open","head":{"ref":"hatchery/compound"}}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if len(disp.triggeredCompoundRevise) != 3 || disp.triggeredCompoundRevise[2].EventAction != "approved" {
		t.Fatalf("expected approval to trigger compound-revise, got %+v", disp.triggeredCompoundRevise)
	}

	// 4. Non-compound PR does NOT trigger compound-revise.
	rec = postForgejo("pull_request_review_rejected", `{
		"repository":{"full_name":"sachin/polestr"},
		"sender":{"login":"sachin"},
		"pull_request":{"number":45,"title":"feat: normal PR","state":"open","head":{"ref":"feat/sac-123"}}
	}`)
	if rec.Code != http.StatusOK || len(disp.triggeredCompoundRevise) != 3 {
		t.Fatalf("non-compound PR should not trigger compound-revise, got %+v", disp.triggeredCompoundRevise)
	}

	// 5. Repo with compound.enabled=false does NOT trigger compound-revise.
	rec = postForgejo("pull_request_review_rejected", `{
		"repository":{"full_name":"sachin/other"},
		"sender":{"login":"sachin"},
		"pull_request":{"number":9,"title":"[Compound 2026-12-15] Opted out","state":"open","head":{"ref":"hatchery/compound"}}
	}`)
	if rec.Code != http.StatusOK || len(disp.triggeredCompoundRevise) != 3 {
		t.Fatalf("compound.enabled=false repo should not trigger compound-revise, got %+v", disp.triggeredCompoundRevise)
	}
}

func TestBridge_ImprovementFastTrackCommentOverride(t *testing.T) {
	secret := []byte("test-secret")
	now := time.Date(2026, 12, 15, 18, 20, 26, 0, time.UTC)

	sendTodoWebhook := func(t *testing.T, labels []linear.IssueLabel, comments []linear.Comment) (linear.TriggerPayload, webhookResponse) {
		t.Helper()
		disp := &fakeDispatcher{}
		fetcher := &fakeRichIssueFetcher{
			fakeIssueFetcher: fakeIssueFetcher{
				issue: linear.Issue{
					ID:         "iss-524",
					Identifier: "SAC-524",
					Title:      "Collapse Quick Frame header",
					State:      linear.WorkflowState{ID: "st-todo", Name: "Todo", Type: "unstarted"},
					Team:       linear.Team{ID: "t1", Key: "SAC"},
					Project:    &linear.Project{ID: "p1", Name: "polestr"},
					Labels:     labels,
				},
			},
			comments: comments,
		}
		b := &bridge{
			webhookSecret: secret,
			router: linear.RouterConfig{
				AppActorID:   "app-1",
				ProjectNames: []string{"polestr"},
			},
			issues:     fetcher,
			dispatcher: disp,
			now:        func() time.Time { return now },
		}
		payload := `{"action":"update","type":"Issue","webhookTimestamp":1797358825000,"actor":{"id":"u1","type":"user","name":"Sachin"},"updatedFrom":{"stateId":"st-backlog"},"data":{"id":"iss-524","identifier":"SAC-524","title":"Collapse Quick Frame header","state":{"id":"st-todo","name":"Todo"},"team":{"id":"t1","key":"SAC"},"project":{"id":"p1","name":"polestr"}}}`
		req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewBufferString(payload))
		req.Header.Set(linear.SignatureHeader, sign([]byte(payload), secret))
		rec := httptest.NewRecorder()
		b.handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		if len(disp.triggered) != 1 {
			t.Fatalf("triggered = %d, want 1", len(disp.triggered))
		}
		var resp webhookResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return disp.triggered[0], resp
	}

	t.Run("human comment overrides Improvement fast-track to full dev-flow", func(t *testing.T) {
		trig, resp := sendTodoWebhook(t,
			[]linear.IssueLabel{{Name: "User Feedback"}, {Name: "Improvement"}},
			[]linear.Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:19:52Z", User: &linear.Actor{ID: "u1", Name: "Sachin"}, Body: "Put the details behind an edit button."},
				{ID: "c2", CreatedAt: "2026-12-15T18:20:16Z", User: &linear.Actor{ID: "u1", Name: "Sachin"}, Body: "This issue needs full dev flow cycle"},
			},
		)
		if trig.FastTrack {
			t.Fatalf("expected FastTrack=false when human comment requested full dev flow, got %+v", trig)
		}
		if !strings.Contains(trig.FastTrackReason, "human comment") {
			t.Fatalf("expected FastTrackReason to mention human comment, got %q", trig.FastTrackReason)
		}
		if !strings.Contains(resp.Reason, "overridden to full dev-flow by human comment") {
			t.Fatalf("unexpected webhook reason: %q", resp.Reason)
		}
	})

	t.Run("ordinary comments keep Improvement fast-track", func(t *testing.T) {
		trig, resp := sendTodoWebhook(t,
			[]linear.IssueLabel{{Name: "User Feedback"}, {Name: "Improvement"}},
			[]linear.Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:19:52Z", User: &linear.Actor{ID: "u1", Name: "Sachin"}, Body: "Put the details behind an edit button."},
				{ID: "c2", CreatedAt: "2026-12-15T18:19:55Z", BotActor: &linear.Actor{ID: "app-1", Name: "Hatchery"}, Body: "This issue needs full dev flow cycle"},
			},
		)
		if !trig.FastTrack {
			t.Fatalf("expected FastTrack=true, got %+v", trig)
		}
		if trig.FastTrackReason == "" || !strings.Contains(resp.Reason, "(fast-track)") {
			t.Fatalf("unexpected fast-track trigger/reason: trig=%+v resp=%+v", trig, resp)
		}
	})

	t.Run("Feature label forces full dev-flow without fast-track", func(t *testing.T) {
		trig, _ := sendTodoWebhook(t,
			[]linear.IssueLabel{{Name: "Improvement"}, {Name: "Feature"}},
			nil,
		)
		if trig.FastTrack || trig.FastTrackReason != "" {
			t.Fatalf("expected FastTrack=false and empty FastTrackReason for Feature label, got %+v", trig)
		}
	})
}
