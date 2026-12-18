package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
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

func TestForgejoClient_CreateNonDraftPR(t *testing.T) {
	var createdTitle string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		createdTitle, _ = body["title"].(string)
		_, _ = w.Write([]byte(`{"number":8,"title":"` + createdTitle + `","html_url":"https://forgejo.local/sachin/hatchery-test/pulls/8","draft":false,"state":"open","head":{"ref":"hatchery/sac-298-plan"},"base":{"ref":"main"}}`))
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
		Head:  "hatchery/sac-298-plan",
		Base:  "main",
		Title: "[Plan] SAC-298: Add feature",
		Body:  "Plan body",
		Draft: false,
	})
	if err != nil {
		t.Fatalf("CreateDraftPR(Draft=false): %v", err)
	}
	if pr.Draft || createdTitle != "[Plan] SAC-298: Add feature" {
		t.Fatalf("unexpected non-draft PR: %+v (createdTitle=%q)", pr, createdTitle)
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

func TestForgejoClient_PRReviewsAndComments(t *testing.T) {
	var postedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/pulls/9":
			_, _ = w.Write([]byte(`{"number":9,"title":"Add Divide","html_url":"https://forgejo.local/sachin/hatchery-test/pulls/9","draft":false,"state":"open","merged":false,"head":{"ref":"hatchery/sac-305","sha":"deadbeef1234"},"base":{"ref":"main"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/pulls/9/reviews":
			_, _ = w.Write([]byte(`[
				{"id":101,"user":{"login":"sachin"},"state":"REQUEST_CHANGES","body":"Handle divide by zero","comments_count":1,"dismissed":false,"submitted_at":"2026-12-06T12:00:00Z"},
				{"id":102,"user":{"login":"sachin"},"state":"PENDING","body":"draft","comments_count":1,"dismissed":false,"submitted_at":"2026-12-06T12:01:00Z"},
				{"id":103,"user":{"login":"sachin"},"state":"APPROVED","body":"LGTM","comments_count":0,"dismissed":false,"submitted_at":"2026-12-06T12:05:00Z"}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/pulls/9/reviews/101/comments":
			_, _ = w.Write([]byte(`[
				{"id":501,"pull_request_review_id":101,"user":{"login":"sachin"},"path":"calc.go","position":12,"diff_hunk":"@@ -10,3 +10,5 @@","body":"Return error when b == 0","created_at":"2026-12-06T12:00:00Z"}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/issues/9/comments":
			_, _ = w.Write([]byte(`[
				{"id":601,"user":{"login":"sachin"},"body":"Please also update README","created_at":"2026-12-06T12:02:00Z"}
			]`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/issues/9/comments":
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			postedBody = req["body"]
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":602,"user":{"login":"hatchery-bot"},"body":"` + postedBody + `","created_at":"2026-12-06T12:03:00Z"}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{
		BaseURL:    srv.URL,
		Token:      "tok",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewForgejoClient: %v", err)
	}

	pr, err := client.GetPR(context.Background(), "sachin/hatchery-test", 9)
	if err != nil || pr.HeadSHA != "deadbeef1234" || pr.Merged {
		t.Fatalf("GetPR = (%+v, %v)", pr, err)
	}

	reviews, err := client.ListPRReviews(context.Background(), "sachin/hatchery-test", 9)
	if err != nil {
		t.Fatalf("ListPRReviews: %v", err)
	}
	if len(reviews) != 3 {
		t.Fatalf("len(reviews) = %d, want 3", len(reviews))
	}
	if reviews[0].State != ReviewStateRequestChanges || len(reviews[0].Comments) != 1 || reviews[0].Comments[0].Path != "calc.go" || reviews[0].Comments[0].Line != 12 {
		t.Fatalf("unexpected first review: %+v", reviews[0])
	}
	if reviews[1].State != ReviewStatePending || len(reviews[1].Comments) != 0 {
		t.Fatalf("pending review should not fetch inline comments: %+v", reviews[1])
	}
	if reviews[2].State != ReviewStateApproved || reviews[2].Author != "sachin" {
		t.Fatalf("unexpected approval review: %+v", reviews[2])
	}

	comments, err := client.ListPRComments(context.Background(), "sachin/hatchery-test", 9)
	if err != nil || len(comments) != 1 || comments[0].Author != "sachin" {
		t.Fatalf("ListPRComments = (%+v, %v)", comments, err)
	}

	created, err := client.CreatePRComment(context.Background(), "sachin/hatchery-test", 9, "Addressed feedback.")
	if err != nil || created.ID != 602 || postedBody != "Addressed feedback." {
		t.Fatalf("CreatePRComment = (%+v, %v)", created, err)
	}

	if _, err := client.CreatePRComment(context.Background(), "sachin/hatchery-test", 9, "   "); err == nil {
		t.Fatal("expected error for empty PR comment body")
	}
}

func TestForgejoClient_MergePR(t *testing.T) {
	var merged bool
	var mergeMethod string
	var markedReady bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/pulls/12":
			title := "WIP: [Proposal] SAC-12: Test"
			draft := true
			if markedReady || merged {
				title = "[Proposal] SAC-12: Test"
				draft = false
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 12,
				"title":  title,
				"draft":  draft,
				"state":  "open",
				"merged": merged,
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/pulls/12":
			markedReady = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 12,
				"title":  "[Proposal] SAC-12: Test",
				"draft":  false,
				"state":  "open",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/pulls/12/merge":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mergeMethod = body["Do"]
			merged = true
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{BaseURL: srv.URL, Token: "tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.MergePR(context.Background(), "sachin/hatchery-test", 12); err != nil {
		t.Fatalf("MergePR: %v", err)
	}
	if !markedReady || !merged || mergeMethod != "merge" {
		t.Fatalf("unexpected merge state: markedReady=%v merged=%v method=%q", markedReady, merged, mergeMethod)
	}
	// Idempotent when already merged.
	if err := client.MergePR(context.Background(), "sachin/hatchery-test", 12); err != nil {
		t.Fatalf("idempotent MergePR: %v", err)
	}
}

func TestForgejoClient_SubmitPRReview(t *testing.T) {
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/sachin/hatchery-test/pulls/12/reviews" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":        77,
			"state":     "COMMENT",
			"body":      gotPayload["body"],
			"commit_id": gotPayload["commit_id"],
			"user":      map[string]any{"login": "hatchery-bot"},
		})
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{BaseURL: srv.URL, Token: "tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	rev, err := client.SubmitPRReview(context.Background(), SubmitPRReviewInput{
		Repo:     "sachin/hatchery-test",
		Number:   12,
		CommitID: "sha123",
		Body:     "Automated review summary",
		Comments: []DraftReviewComment{
			{Path: "calc.go", Line: 18, Body: "**[security/high]** Check bounds"},
		},
	})
	if err != nil {
		t.Fatalf("SubmitPRReview: %v", err)
	}
	if rev.ID != 77 || rev.State != ReviewStateComment || rev.Author != "hatchery-bot" {
		t.Fatalf("unexpected PRReview: %+v", rev)
	}
	comments, ok := gotPayload["comments"].([]any)
	if !ok || len(comments) != 1 {
		t.Fatalf("expected 1 inline comment in payload, got %+v", gotPayload)
	}
}

func TestForgejoClient_UpdatePRBodyAndReplaceAttachments(t *testing.T) {
	var patchedBody string
	var deletedIDs []string
	var uploadedNames []string
	var uploadedContents []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/pulls/15":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			patchedBody, _ = body["body"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   15,
				"title":    "SAC-15: Visual demo",
				"html_url": "https://forgejo.local/sachin/hatchery-test/pulls/15",
				"state":    "open",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/issues/15/assets":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 10, "name": "hatchery-demo-old.png", "browser_download_url": "/attachments/old"},
				{"id": 11, "name": "human-screenshot.png", "browser_download_url": "/attachments/human"},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/repos/sachin/hatchery-test/issues/15/assets/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/sachin/hatchery-test/issues/15/assets/")
			deletedIDs = append(deletedIDs, id)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/sachin/hatchery-test/issues/15/assets":
			name := r.URL.Query().Get("name")
			uploadedNames = append(uploadedNames, name)
			file, _, err := r.FormFile("attachment")
			if err != nil {
				t.Fatalf("FormFile(attachment): %v", err)
			}
			data, _ := io.ReadAll(file)
			_ = file.Close()
			uploadedContents = append(uploadedContents, string(data))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                   100 + len(uploadedNames),
				"name":                 name,
				"browser_download_url": "/attachments/uuid-" + name,
				"size":                 len(data),
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{BaseURL: srv.URL, Token: "tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}

	pr, err := client.UpdatePRBody(context.Background(), "sachin/hatchery-test", 15, "## Demo\n![shot](url)")
	if err != nil || pr.Number != 15 || patchedBody != "## Demo\n![shot](url)" {
		t.Fatalf("UpdatePRBody = (%+v, %v), patchedBody=%q", pr, err, patchedBody)
	}

	// Verify 7 assets (e.g. 6 iOS states + 1 animated .webp) all upload cleanly without truncation.
	if maxForgejoPRAttachments != 32 {
		t.Fatalf("maxForgejoPRAttachments = %d, want 32", maxForgejoPRAttachments)
	}
	inputs := []AttachmentInput{
		{Name: "assets/shot1.png", Data: []byte("png-1")},
		{Name: "shot2.png", Data: []byte("png-2")},
		{Name: "shot3.png", Data: []byte("png-3")},
		{Name: "shot4.png", Data: []byte("png-4")},
		{Name: "shot5.png", Data: []byte("png-5")},
		{Name: "motion6.webp", Data: []byte("webp-6")},
		{Name: "shot7.png", Data: []byte("png-7")},
	}
	uploaded, err := client.ReplacePRAttachments(context.Background(), "sachin/hatchery-test", 15, inputs)
	if err != nil {
		t.Fatalf("ReplacePRAttachments: %v", err)
	}
	if !slices.Equal(deletedIDs, []string{"10"}) {
		t.Fatalf("expected only hatchery-demo-* attachment (id 10) deleted, got %v", deletedIDs)
	}
	if len(uploaded) != 7 {
		t.Fatalf("uploaded count = %d, want 7", len(uploaded))
	}
	if uploaded[0].Name != "shot1.png" || uploaded[0].DownloadURL != srv.URL+"/attachments/uuid-hatchery-demo-shot1.png" {
		t.Fatalf("unexpected first attachment: %+v", uploaded[0])
	}
	if uploaded[6].Name != "shot7.png" || uploaded[6].DownloadURL != srv.URL+"/attachments/uuid-hatchery-demo-shot7.png" {
		t.Fatalf("unexpected 7th attachment: %+v", uploaded[6])
	}
	if uploadedContents[0] != "png-1" || uploadedContents[5] != "webp-6" || uploadedContents[6] != "png-7" {
		t.Fatalf("unexpected uploadedContents: [0]=%q [5]=%q [6]=%q", uploadedContents[0], uploadedContents[5], uploadedContents[6])
	}

	// Verify exceeding maxForgejoPRAttachments returns an error rather than silently dropping assets.
	tooMany := make([]AttachmentInput, maxForgejoPRAttachments+1)
	for i := range tooMany {
		tooMany[i] = AttachmentInput{Name: fmt.Sprintf("shot-%02d.png", i+1), Data: []byte("png")}
	}
	if _, err := client.ReplacePRAttachments(context.Background(), "sachin/hatchery-test", 15, tooMany); err == nil {
		t.Fatal("expected error when attachments exceed maxForgejoPRAttachments")
	}

	if _, err := client.UpdatePRBody(context.Background(), "sachin/hatchery-test", 0, "x"); err == nil {
		t.Fatal("expected error for non-positive PR number")
	}
	if _, err := client.ReplacePRAttachments(context.Background(), "bad", 15, nil); err == nil {
		t.Fatal("expected error for invalid repo")
	}
}

func TestForgejoFindOpenPRAndCreateDraftPRConflictFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/sachin/polestr/pulls":
			http.Error(w, `{"message":"pull request already exists"}`, http.StatusConflict)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/sachin/polestr/pulls":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"number":17,"title":"[Proposal] SAC-349","html_url":"https://forgejo.local/17","state":"open","head":{"ref":"hatchery/sac-349-proposal","sha":"aaa111"},"base":{"ref":"main"}},
				{"number":18,"title":"[Design] SAC-349","html_url":"https://forgejo.local/18","state":"open","head":{"ref":"hatchery/sac-349-design","sha":"bbb222"},"base":{"ref":"main"}}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{BaseURL: srv.URL, Token: "test-tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewForgejoClient: %v", err)
	}

	foundPR, ok, err := client.FindOpenPR(context.Background(), "sachin/polestr", "hatchery/sac-349-design", "main")
	if err != nil || !ok || foundPR.Number != 18 || foundPR.HeadSHA != "bbb222" {
		t.Fatalf("FindOpenPR = (%+v, %v, %v), want #18", foundPR, ok, err)
	}
	if _, ok, err := client.FindOpenPR(context.Background(), "sachin/polestr", "hatchery/missing", "main"); err != nil || ok {
		t.Fatalf("FindOpenPR(missing) = (%v, %v), want (false, nil)", ok, err)
	}

	reused, err := client.CreateDraftPR(context.Background(), CreatePRInput{
		Repo:  "sachin/polestr",
		Head:  "hatchery/sac-349-design",
		Base:  "main",
		Title: "[Design] SAC-349",
	})
	if err != nil || reused.Number != 18 {
		t.Fatalf("CreateDraftPR conflict fallback = (%+v, %v), want #18", reused, err)
	}
}

func TestForgejoFindPRsForBranch(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/sachin/polestr/pulls" || r.URL.Query().Get("state") != "all" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"number":27,"title":"[Design] SAC-351","html_url":"https://forgejo.local/27","state":"closed","merged":true,"head":{"ref":"hatchery/sac-351-design","sha":"69d72d14"},"base":{"ref":"main"}},
			{"number":28,"title":"[Design] SAC-351","html_url":"https://forgejo.local/28","state":"closed","merged":false,"head":{"ref":"hatchery/sac-351-design","sha":"69d72d14"},"base":{"ref":"main"}},
			{"number":25,"title":"[Proposal] SAC-351","html_url":"https://forgejo.local/25","state":"closed","merged":true,"head":{"ref":"hatchery/sac-351-proposal","sha":"3e5f5257"},"base":{"ref":"main"}}
		]`))
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{BaseURL: srv.URL, Token: "test-tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewForgejoClient: %v", err)
	}

	prs, err := client.FindPRsForBranch(context.Background(), "sachin/polestr", "hatchery/sac-351-design", "main")
	if err != nil {
		t.Fatalf("FindPRsForBranch: %v", err)
	}
	if len(prs) != 2 || prs[0].Number != 28 || prs[1].Number != 27 || !prs[1].Merged {
		t.Fatalf("FindPRsForBranch = %+v, want [#28 (unmerged), #27 (merged)]", prs)
	}
}

func TestForgejoFindPRsForBranchDeletedHeadRefFallback(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/repos/sachin/polestr/pulls" && r.URL.Query().Get("state") == "all":
			// When Forgejo merges a PR with default_delete_branch_after_merge=true,
			// it rewrites head.ref to "refs/pull/<N>/head" and keeps the branch name in head.label.
			_, _ = w.Write([]byte(`[
				{"number":67,"title":"[Proposal] SAC-366","html_url":"https://forgejo.local/67","state":"closed","merged":true,"head":{"ref":"refs/pull/67/head","label":"hatchery/sac-366-proposal","sha":"342aad93"},"base":{"ref":"main"}},
				{"number":68,"title":"[Proposal] SAC-366 (owner label)","html_url":"https://forgejo.local/68","state":"closed","merged":true,"head":{"ref":"refs/pull/68/head","label":"sachin:hatchery/sac-366-proposal","sha":"442aad93"},"base":{"ref":"main"}},
				{"number":69,"title":"[Proposal] SAC-366 (fork)","html_url":"https://forgejo.local/69","state":"closed","merged":false,"head":{"ref":"refs/pull/69/head","label":"otheruser:hatchery/sac-366-proposal","sha":"542aad93"},"base":{"ref":"main"}}
			]`))
		case r.URL.Path == "/api/v1/repos/sachin/polestr/pulls/67":
			_, _ = w.Write([]byte(`{"number":67,"title":"[Proposal] SAC-366","html_url":"https://forgejo.local/67","state":"closed","merged":true,"head":{"ref":"refs/pull/67/head","label":"hatchery/sac-366-proposal","sha":"342aad93"},"base":{"ref":"main"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{BaseURL: srv.URL, Token: "test-tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewForgejoClient: %v", err)
	}

	prs, err := client.FindPRsForBranch(context.Background(), "sachin/polestr", "hatchery/sac-366-proposal", "main")
	if err != nil {
		t.Fatalf("FindPRsForBranch: %v", err)
	}
	if len(prs) != 2 || prs[0].Number != 68 || prs[1].Number != 67 {
		t.Fatalf("FindPRsForBranch = %+v, want [#68, #67] (excluding fork #69)", prs)
	}
	for _, pr := range prs {
		if pr.Head != "hatchery/sac-366-proposal" || !pr.Merged {
			t.Fatalf("PR #%d = %+v, want normalized head hatchery/sac-366-proposal and merged=true", pr.Number, pr)
		}
	}

	got, err := client.GetPR(context.Background(), "sachin/polestr", 67)
	if err != nil {
		t.Fatalf("GetPR(67): %v", err)
	}
	if got.Head != "hatchery/sac-366-proposal" {
		t.Fatalf("GetPR(67).Head = %q, want hatchery/sac-366-proposal", got.Head)
	}
}

func TestForgejoClient_ListBranchCommits(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/sachin/polestr/commits" {
			http.NotFound(w, r)
			return
		}
		if got := r.URL.Query().Get("sha"); got != "main" {
			t.Errorf("sha query = %q, want main", got)
		}
		if got := r.URL.Query().Get("limit"); got != "5" {
			t.Errorf("limit query = %q, want 5", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"sha":"aaa111","commit":{"message":"feat(SAC-350): move picker","author":{"name":"Hatchery Bot"}}},
			{"sha":"bbb222","commit":{"message":"fix(SAC-484): guard decoder","author":{"name":"Hatchery Bot"}}}
		]`))
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{BaseURL: srv.URL, Token: "test-tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewForgejoClient: %v", err)
	}
	commits, err := client.ListBranchCommits(context.Background(), "sachin/polestr", "main", 5)
	if err != nil {
		t.Fatalf("ListBranchCommits: %v", err)
	}
	if len(commits) != 2 || commits[0].SHA != "aaa111" || commits[0].Message != "feat(SAC-350): move picker" || commits[1].SHA != "bbb222" {
		t.Fatalf("commits = %+v", commits)
	}
}

func TestForgejoClient_UpdatePRAndRequestReviewers(t *testing.T) {
	var gotPatch map[string]any
	var gotReviewers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/sachin/polestr/pulls/19":
			if err := json.NewDecoder(r.Body).Decode(&gotPatch); err != nil {
				t.Errorf("decode patch: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"number":19,"title":"[Compound 2026-12-15] Updated","body":"new body","html_url":"https://forgejo.local/sachin/polestr/pulls/19","state":"open","head":{"ref":"hatchery/compound"},"base":{"ref":"main"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/sachin/polestr/pulls/19/requested_reviewers":
			var body struct {
				Reviewers []string `json:"reviewers"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode reviewers: %v", err)
			}
			gotReviewers = body.Reviewers
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{BaseURL: srv.URL, Token: "tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewForgejoClient: %v", err)
	}
	pr, err := client.UpdatePR(context.Background(), "sachin/polestr", 19, "[Compound 2026-12-15] Updated", "new body")
	if err != nil {
		t.Fatalf("UpdatePR: %v", err)
	}
	if pr.Number != 19 || pr.Title != "[Compound 2026-12-15] Updated" || gotPatch["title"] != "[Compound 2026-12-15] Updated" || gotPatch["body"] != "new body" {
		t.Fatalf("unexpected UpdatePR result: pr=%+v patch=%+v", pr, gotPatch)
	}
	if err := client.RequestPRReviewers(context.Background(), "sachin/polestr", 19, []string{" sachin ", "SACHIN", "alice"}); err != nil {
		t.Fatalf("RequestPRReviewers: %v", err)
	}
	if len(gotReviewers) != 2 || gotReviewers[0] != "sachin" || gotReviewers[1] != "alice" {
		t.Fatalf("gotReviewers = %v, want [sachin alice]", gotReviewers)
	}
}
