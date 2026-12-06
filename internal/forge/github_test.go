package forge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGitHubClientLifecycleAndCI(t *testing.T) {
	markedReady := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gh-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/ios-app/pulls":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"node_id":  "PR_kwDO123",
				"number":   42,
				"title":    "SAC-1: Add feature",
				"html_url": "https://github.com/acme/ios-app/pull/42",
				"draft":    true,
				"state":    "open",
				"head":     map[string]any{"ref": "hatchery/sac-1", "sha": "abc123"},
				"base":     map[string]any{"ref": "main"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ios-app/pulls/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"node_id":  "PR_kwDO123",
				"number":   42,
				"title":    "SAC-1: Add feature",
				"html_url": "https://github.com/acme/ios-app/pull/42",
				"draft":    !markedReady,
				"state":    "open",
				"head":     map[string]any{"ref": "hatchery/sac-1", "sha": "abc123"},
				"base":     map[string]any{"ref": "main"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			markedReady = true
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"markPullRequestReadyForReview": map[string]any{"pullRequest": map[string]any{"id": "PR_kwDO123", "isDraft": false}}}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ios-app/pulls/42/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 10, "state": "CHANGES_REQUESTED", "body": "Fix naming", "user": map[string]any{"login": "sachin"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ios-app/pulls/42/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 101, "pull_request_review_id": 10, "path": "App.swift", "line": 12, "body": "Use let", "user": map[string]any{"login": "sachin"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ios-app/issues/42/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 201, "body": "Looks promising", "user": map[string]any{"login": "sachin"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/ios-app/issues/42/comments":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 202, "body": "Updated", "user": map[string]any{"login": "hatchery[bot]"}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ios-app/commits/abc123/check-runs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"check_runs": []map[string]any{
					{"id": 9001, "name": "iOS Build & Test", "status": "completed", "conclusion": "failure"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/ios-app/actions/jobs/9001/logs":
			_, _ = w.Write([]byte("XCTAssertEqual failed: 2 != 3\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewGitHubClient(GitHubConfig{BaseURL: srv.URL, Token: "gh-secret", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewGitHubClient error = %v", err)
	}
	ctx := context.Background()

	pr, err := client.CreateDraftPR(ctx, CreatePRInput{Repo: "acme/ios-app", Head: "hatchery/sac-1", Base: "main", Title: "SAC-1: Add feature", Draft: true})
	if err != nil || pr.Number != 42 || !pr.Draft {
		t.Fatalf("CreateDraftPR = (%+v, %v)", pr, err)
	}

	readyPR, err := client.MarkPRReady(ctx, "acme/ios-app", 42)
	if err != nil || readyPR.Draft {
		t.Fatalf("MarkPRReady = (%+v, %v)", readyPR, err)
	}

	reviews, err := client.ListPRReviews(ctx, "acme/ios-app", 42)
	if err != nil || len(reviews) != 1 || reviews[0].State != ReviewStateRequestChanges || len(reviews[0].Comments) != 1 {
		t.Fatalf("ListPRReviews = (%+v, %v)", reviews, err)
	}

	comments, err := client.ListPRComments(ctx, "acme/ios-app", 42)
	if err != nil || len(comments) != 1 || comments[0].Author != "sachin" {
		t.Fatalf("ListPRComments = (%+v, %v)", comments, err)
	}

	posted, err := client.CreatePRComment(ctx, "acme/ios-app", 42, "Updated")
	if err != nil || posted.ID != 202 {
		t.Fatalf("CreatePRComment = (%+v, %v)", posted, err)
	}

	ci, err := client.GetCIStatus(ctx, "acme/ios-app", "abc123")
	if err != nil || ci.State != CIStateFailure || len(ci.Jobs) != 1 {
		t.Fatalf("GetCIStatus = (%+v, %v)", ci, err)
	}

	logs, err := client.GetFailingJobLogs(ctx, "acme/ios-app", "abc123")
	if err != nil || !strings.Contains(logs, "XCTAssertEqual failed") {
		t.Fatalf("GetFailingJobLogs = (%q, %v)", logs, err)
	}
}

func TestClassifyGitHubWebhook(t *testing.T) {
	// PR review approved
	res, err := ClassifyGitHubWebhook("pull_request_review", []byte(`{
		"action":"submitted",
		"repository":{"full_name":"acme/ios-app"},
		"sender":{"login":"sachin"},
		"pull_request":{"number":7},
		"review":{"state":"approved"}
	}`), "hatchery[bot]")
	if err != nil || res.Kind != WebhookActionPREvent || res.PREvent.Action != "approved" || res.PREvent.PRNumber != 7 {
		t.Fatalf("approved review = (%+v, %v)", res, err)
	}

	// Self-authored bot event ignored
	res, err = ClassifyGitHubWebhook("issue_comment", []byte(`{
		"action":"created",
		"repository":{"full_name":"acme/ios-app"},
		"sender":{"login":"hatchery[bot]"},
		"issue":{"number":7,"pull_request":{}}
	}`), "hatchery[bot]")
	if err != nil || res.Kind != WebhookActionIgnore {
		t.Fatalf("bot comment = (%+v, %v)", res, err)
	}

	// Completed check_run CI event
	res, err = ClassifyGitHubWebhook("check_run", []byte(`{
		"action":"completed",
		"repository":{"full_name":"acme/ios-app"},
		"check_run":{"head_sha":"deadbeef","status":"completed","conclusion":"success"}
	}`), "hatchery[bot]")
	if err != nil || res.Kind != WebhookActionCIStatus || res.CIEvent.State != "success" || res.CIEvent.SHA != "deadbeef" {
		t.Fatalf("check_run = (%+v, %v)", res, err)
	}

	// Merged PR
	res, err = ClassifyGitHubWebhook("pull_request", []byte(`{
		"action":"closed",
		"repository":{"full_name":"acme/ios-app"},
		"sender":{"login":"sachin"},
		"pull_request":{"number":7,"merged":true}
	}`), "hatchery[bot]")
	if err != nil || res.Kind != WebhookActionPREvent || res.PREvent.Action != "merged" {
		t.Fatalf("merged PR = (%+v, %v)", res, err)
	}
}
