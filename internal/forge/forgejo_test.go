package forge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewForgejoClient_Validation(t *testing.T) {
	if _, err := NewForgejoClient(ForgejoConfig{}); err == nil {
		t.Fatal("expected error for missing base_url")
	}
	if _, err := NewForgejoClient(ForgejoConfig{BaseURL: "://bad"}); err == nil {
		t.Fatal("expected error for invalid base_url")
	}
	if _, err := NewForgejoClient(ForgejoConfig{BaseURL: "https://forgejo.local"}); err == nil {
		t.Fatal("expected error for missing token")
	}
}

func TestForgejoClient_DraftPRAndReadyToggle(t *testing.T) {
	var createdTitle string
	var patchedTitle string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token sec-tok" {
			t.Fatalf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/pulls":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdTitle, _ = body["title"].(string)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number":7,"title":"` + createdTitle + `","html_url":"https://forgejo.local/sachin/hatchery-test/pulls/7","draft":true,"state":"open","head":{"ref":"hatchery/sac-298"},"base":{"ref":"main"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/pulls/7":
			_, _ = w.Write([]byte(`{"number":7,"title":"WIP: Add feature","html_url":"https://forgejo.local/sachin/hatchery-test/pulls/7","draft":true,"state":"open"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/pulls/7":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			patchedTitle, _ = body["title"].(string)
			_, _ = w.Write([]byte(`{"number":7,"title":"` + patchedTitle + `","html_url":"https://forgejo.local/sachin/hatchery-test/pulls/7","draft":false,"state":"open"}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{
		BaseURL:    srv.URL,
		Token:      "sec-tok",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewForgejoClient: %v", err)
	}

	pr, err := client.CreateDraftPR(context.Background(), CreatePRInput{
		Repo:  "sachin/hatchery-test",
		Head:  "hatchery/sac-298",
		Base:  "main",
		Title: "Add feature",
		Body:  "Plan summary",
		Draft: true,
	})
	if err != nil {
		t.Fatalf("CreateDraftPR: %v", err)
	}
	if !pr.Draft || pr.Number != 7 || createdTitle != "WIP: Add feature" {
		t.Fatalf("unexpected draft PR: %+v (createdTitle=%q)", pr, createdTitle)
	}

	ready, err := client.MarkPRReady(context.Background(), "sachin/hatchery-test", 7)
	if err != nil {
		t.Fatalf("MarkPRReady: %v", err)
	}
	if ready.Draft || patchedTitle != "Add feature" {
		t.Fatalf("unexpected ready PR: %+v (patchedTitle=%q)", ready, patchedTitle)
	}
}

func TestForgejoClient_WaitForCIAndFailingLogs(t *testing.T) {
	var pollCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/sachin/hatchery-test/commits/abc1234/status":
			_, _ = w.Write([]byte(`{"state":"pending","sha":"abc1234","statuses":[]}`))
		case "/api/v1/repos/sachin/hatchery-test/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":31,"title":"ci","status":"running","commit_sha":"abc1234567890"}]}`))
		case "/api/v1/repos/sachin/hatchery-test/actions/runs/31/jobs":
			n := pollCount.Add(1)
			status := "running"
			if n >= 2 {
				status = "failure"
			}
			_, _ = w.Write([]byte(`[{"id":42,"run_id":31,"name":"quality","status":"` + status + `"}]`))
		case "/api/v1/repos/sachin/hatchery-test/actions/jobs/42/logs":
			_, _ = w.Write([]byte("line1\nFAIL\thatchery-test\t0.01s\nSonarQube Quality Gate FAILED"))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{
		BaseURL:     srv.URL,
		Token:       "tok",
		HTTPClient:  srv.Client(),
		MaxLogBytes: 1024,
	})
	if err != nil {
		t.Fatalf("NewForgejoClient: %v", err)
	}

	ci, err := client.WaitForCI(context.Background(), "sachin/hatchery-test", "abc1234", WaitCIOptions{
		PollInterval: 5 * time.Millisecond,
		Timeout:      2 * time.Second,
	})
	if err != nil {
		t.Fatalf("WaitForCI: %v", err)
	}
	if ci.State != CIStateFailure || len(ci.Jobs) != 1 {
		t.Fatalf("unexpected CI status: %+v", ci)
	}

	logs, err := client.GetFailingJobLogs(context.Background(), "sachin/hatchery-test", "abc1234")
	if err != nil {
		t.Fatalf("GetFailingJobLogs: %v", err)
	}
	if !strings.Contains(logs, "FAIL\thatchery-test") || !strings.Contains(logs, "SonarQube Quality Gate FAILED") {
		t.Fatalf("unexpected failing logs: %q", logs)
	}
}

func TestForgejoClient_StatusFallbackAndHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/sachin/hatchery-test/commits/def5678/status":
			_, _ = w.Write([]byte(`{"state":"failure","sha":"def5678","statuses":[{"id":1,"context":"ci/lint","status":"failure","description":"lint failed on main.go:10"}]}`))
		case "/api/v1/repos/sachin/hatchery-test/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{
		BaseURL:     srv.URL,
		Token:       "tok",
		HTTPClient:  srv.Client(),
		MaxLogBytes: 30,
	})
	if err != nil {
		t.Fatalf("NewForgejoClient: %v", err)
	}

	logs, err := client.GetFailingJobLogs(context.Background(), "sachin/hatchery-test", "def5678")
	if err != nil {
		t.Fatalf("GetFailingJobLogs fallback: %v", err)
	}
	if !strings.Contains(logs, "truncated") || !strings.Contains(logs, "main.go:10") {
		t.Fatalf("unexpected truncated fallback logs: %q", logs)
	}

	if _, err := client.CreateDraftPR(context.Background(), CreatePRInput{Repo: "bad"}); err == nil {
		t.Fatal("expected error for invalid repo")
	}
	if _, err := client.MarkPRReady(context.Background(), "sachin/hatchery-test", 0); err == nil {
		t.Fatal("expected error for non-positive PR number")
	}
	if got := stripWIPPrefix("Draft: My PR"); got != "My PR" {
		t.Fatalf("stripWIPPrefix = %q, want My PR", got)
	}
}

func TestForgejoClient_WaitForCISuccessAndTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/sachin/hatchery-test/commits/ok12345/status":
			_, _ = w.Write([]byte(`{"state":"success","sha":"ok12345","statuses":[{"id":1,"context":"ci","status":"success"}]}`))
		case "/api/v1/repos/sachin/hatchery-test/commits/none123/status":
			_, _ = w.Write([]byte(`{"state":"","sha":"none123","statuses":[]}`))
		case "/api/v1/repos/sachin/hatchery-test/commits/hang123/status":
			_, _ = w.Write([]byte(`{"state":"pending","sha":"hang123","statuses":[{"id":2,"context":"ci","status":"pending"}]}`))
		case "/api/v1/repos/sachin/hatchery-test/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":55,"title":"ci","status":"success","commit_sha":"ok1234567890"}]}`))
		case "/api/v1/repos/sachin/hatchery-test/actions/runs/55/jobs":
			_, _ = w.Write([]byte(`[{"id":99,"run_id":55,"name":"build","status":"success"}]`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{BaseURL: srv.URL, Token: "tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewForgejoClient: %v", err)
	}

	ci, err := client.WaitForCI(context.Background(), "sachin/hatchery-test", "ok12345", WaitCIOptions{PollInterval: time.Millisecond, Timeout: time.Second})
	if err != nil || ci.State != CIStateSuccess {
		t.Fatalf("WaitForCI success = (%+v, %v), want success", ci, err)
	}

	// No checks reported past grace period.
	if _, err := client.WaitForCI(context.Background(), "sachin/hatchery-test", "none123", WaitCIOptions{
		PollInterval:       time.Millisecond,
		InitialGracePeriod: time.Nanosecond,
		Timeout:            time.Second,
	}); err == nil {
		t.Fatal("expected error when no checks reported past grace period")
	}

	// Timeout while pending.
	if _, err := client.WaitForCI(context.Background(), "sachin/hatchery-test", "hang123", WaitCIOptions{
		PollInterval: 5 * time.Millisecond,
		Timeout:      10 * time.Millisecond,
	}); err == nil {
		t.Fatal("expected timeout error")
	}

	// Context cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.WaitForCI(ctx, "sachin/hatchery-test", "hang123", WaitCIOptions{PollInterval: time.Second, Timeout: time.Minute}); err == nil {
		t.Fatal("expected context canceled error")
	}
}
