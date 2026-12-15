package forge

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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

func TestGitHubAppTokenSourceSigningCachingAndRefresh(t *testing.T) {
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privKey),
	})

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/98765/access_tokens" {
			http.NotFound(w, r)
			return
		}
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(auth, ".")
		if len(parts) != 3 {
			t.Errorf("invalid JWT parts: %q", auth)
			http.Error(w, "bad jwt", http.StatusUnauthorized)
			return
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			t.Errorf("decode jwt sig: %v", err)
			http.Error(w, "bad sig", http.StatusUnauthorized)
			return
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&privKey.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
			t.Errorf("verify RS256 signature failed: %v", err)
			http.Error(w, "invalid sig", http.StatusUnauthorized)
			return
		}
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs_install_token_" + string(rune('0'+calls)),
			"expires_at": now.Add(time.Hour).Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	ts, err := NewGitHubAppTokenSource(GitHubAppConfig{
		AppID:          "123456",
		InstallationID: "98765",
		PrivateKeyPEM:  pemBytes,
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewGitHubAppTokenSource error = %v", err)
	}

	ctx := context.Background()
	tok1, err := ts.Token(ctx)
	if err != nil || tok1 != "ghs_install_token_1" {
		t.Fatalf("first Token = (%q, %v)", tok1, err)
	}
	// Cached hit within lifetime
	now = now.Add(30 * time.Minute)
	tok2, err := ts.Token(ctx)
	if err != nil || tok2 != tok1 || calls != 1 {
		t.Fatalf("cached Token = (%q, %v, calls=%d)", tok2, err, calls)
	}
	// Refresh within 5 minutes of expiry
	now = now.Add(26 * time.Minute)
	tok3, err := ts.Token(ctx)
	if err != nil || tok3 != "ghs_install_token_2" || calls != 2 {
		t.Fatalf("refreshed Token = (%q, %v, calls=%d)", tok3, err, calls)
	}
}

func TestGitHubClient_MergePR(t *testing.T) {
	merged := false
	var method string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/5":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 5,
				"title":  "[Design] SAC-5",
				"draft":  false,
				"state":  "open",
				"merged": merged,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/repos/acme/app/pulls/5/merge":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			method = body["merge_method"]
			merged = true
			_ = json.NewEncoder(w).Encode(map[string]any{"merged": true})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client, err := NewGitHubClient(GitHubConfig{BaseURL: srv.URL, Token: "tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.MergePR(context.Background(), "acme/app", 5); err != nil {
		t.Fatalf("MergePR: %v", err)
	}
	if !merged || method != "merge" {
		t.Fatalf("unexpected merge state: merged=%v method=%q", merged, method)
	}
	if err := client.MergePR(context.Background(), "acme/app", 5); err != nil {
		t.Fatalf("idempotent MergePR: %v", err)
	}
}

func TestGitHubClient_SubmitPRReview(t *testing.T) {
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/acme/app/pulls/5/reviews" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":        88,
			"state":     "COMMENTED",
			"body":      gotPayload["body"],
			"commit_id": gotPayload["commit_id"],
			"user":      map[string]any{"login": "hatchery[bot]"},
		})
	}))
	defer srv.Close()

	client, err := NewGitHubClient(GitHubConfig{BaseURL: srv.URL, Token: "tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	rev, err := client.SubmitPRReview(context.Background(), SubmitPRReviewInput{
		Repo:     "acme/app",
		Number:   5,
		CommitID: "sha999",
		Body:     "GitHub review summary",
		Comments: []DraftReviewComment{
			{Path: "main.go", Line: 42, Body: "Check nil"},
		},
	})
	if err != nil {
		t.Fatalf("SubmitPRReview: %v", err)
	}
	if rev.ID != 88 || rev.State != ReviewStateComment || rev.Author != "hatchery[bot]" {
		t.Fatalf("unexpected PRReview: %+v", rev)
	}
	comments, ok := gotPayload["comments"].([]any)
	if !ok || len(comments) != 1 {
		t.Fatalf("expected 1 inline comment in payload, got %+v", gotPayload)
	}
}

func TestGitHubClient_UpdatePRBodyAndAttachmentsUnsupported(t *testing.T) {
	var patchedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/repos/acme/app/pulls/5" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		patchedBody = req["body"]
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number":   5,
			"title":    "Demo PR",
			"html_url": "https://github.com/acme/app/pull/5",
			"state":    "open",
		})
	}))
	defer srv.Close()

	client, err := NewGitHubClient(GitHubConfig{BaseURL: srv.URL, Token: "tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	pr, err := client.UpdatePRBody(context.Background(), "acme/app", 5, "## Visual Demo")
	if err != nil || pr.Number != 5 || patchedBody != "## Visual Demo" {
		t.Fatalf("UpdatePRBody = (%+v, %v), body=%q", pr, err, patchedBody)
	}
	if atts, err := client.ReplacePRAttachments(context.Background(), "acme/app", 5, nil); err != nil || len(atts) != 0 {
		t.Fatalf("ReplacePRAttachments(empty) = (%v, %v), want nil", atts, err)
	}
	if _, err := client.ReplacePRAttachments(context.Background(), "acme/app", 5, []AttachmentInput{{Name: "a.png", Data: []byte("x")}}); !errors.Is(err, ErrAttachmentsUnsupported) {
		t.Fatalf("ReplacePRAttachments err = %v, want ErrAttachmentsUnsupported", err)
	}
}

func TestGitHubFindOpenPRAndCreateDraftPRConflictFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/pulls":
			http.Error(w, `{"message":"A pull request already exists"}`, http.StatusUnprocessableEntity)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"number":42,"title":"[Design] SAC-349","html_url":"https://github.com/acme/app/pull/42","state":"open","head":{"ref":"hatchery/sac-349-design","sha":"ccc333"},"base":{"ref":"main"}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewGitHubClient(GitHubConfig{BaseURL: srv.URL, Token: "gh-tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}

	found, ok, err := client.FindOpenPR(context.Background(), "acme/app", "hatchery/sac-349-design", "main")
	if err != nil || !ok || found.Number != 42 {
		t.Fatalf("FindOpenPR = (%+v, %v, %v), want #42", found, ok, err)
	}
	reused, err := client.CreateDraftPR(context.Background(), CreatePRInput{
		Repo:  "acme/app",
		Head:  "hatchery/sac-349-design",
		Base:  "main",
		Title: "[Design] SAC-349",
	})
	if err != nil || reused.Number != 42 {
		t.Fatalf("CreateDraftPR conflict fallback = (%+v, %v), want #42", reused, err)
	}
}

func TestGitHubFindPRsForBranch(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/app/pulls" || r.URL.Query().Get("state") != "all" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// GitHub list pulls omits "merged" bool and returns "merged_at" instead.
		_, _ = w.Write([]byte(`[
			{"number":27,"title":"[Design] SAC-351","html_url":"https://github.com/acme/app/pull/27","state":"closed","merged_at":"2026-12-13T10:21:57Z","head":{"ref":"hatchery/sac-351-design","sha":"69d72d14"},"base":{"ref":"main"}},
			{"number":28,"title":"[Design] SAC-351","html_url":"https://github.com/acme/app/pull/28","state":"closed","merged_at":null,"head":{"ref":"hatchery/sac-351-design","sha":"69d72d14"},"base":{"ref":"main"}}
		]`))
	}))
	defer srv.Close()

	client, err := NewGitHubClient(GitHubConfig{BaseURL: srv.URL, Token: "gh-tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}

	prs, err := client.FindPRsForBranch(context.Background(), "acme/app", "hatchery/sac-351-design", "main")
	if err != nil {
		t.Fatalf("FindPRsForBranch: %v", err)
	}
	if len(prs) != 2 || prs[0].Number != 28 || prs[0].Merged || prs[1].Number != 27 || !prs[1].Merged {
		t.Fatalf("FindPRsForBranch = %+v, want [#28 (unmerged), #27 (merged via merged_at)]", prs)
	}
}

func TestGitHubClient_ListBranchCommits(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/app/commits" {
			http.NotFound(w, r)
			return
		}
		if got := r.URL.Query().Get("sha"); got != "main" {
			t.Errorf("sha query = %q, want main", got)
		}
		if got := r.URL.Query().Get("per_page"); got != "10" {
			t.Errorf("per_page query = %q, want 10", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"sha":"ccc333","commit":{"message":"feat: new screen","author":{"name":"Alice"}}}
		]`))
	}))
	defer srv.Close()

	client, err := NewGitHubClient(GitHubConfig{BaseURL: srv.URL, Token: "gh-tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}
	commits, err := client.ListBranchCommits(context.Background(), "acme/app", "main", 10)
	if err != nil {
		t.Fatalf("ListBranchCommits: %v", err)
	}
	if len(commits) != 1 || commits[0].SHA != "ccc333" || commits[0].Author != "Alice" {
		t.Fatalf("commits = %+v", commits)
	}
}

func TestGitHubClient_UpdatePRAndRequestReviewers(t *testing.T) {
	var gotPatch map[string]any
	var gotReviewers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/app/pulls/12":
			if err := json.NewDecoder(r.Body).Decode(&gotPatch); err != nil {
				t.Errorf("decode patch: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"number":12,"title":"[Compound 2026-12-15] Updated","body":"new body","html_url":"https://github.com/acme/app/pull/12","state":"open","head":{"ref":"hatchery/compound"},"base":{"ref":"main"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/pulls/12/requested_reviewers":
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

	client, err := NewGitHubClient(GitHubConfig{BaseURL: srv.URL, Token: "gh-tok", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}
	pr, err := client.UpdatePR(context.Background(), "acme/app", 12, "[Compound 2026-12-15] Updated", "new body")
	if err != nil {
		t.Fatalf("UpdatePR: %v", err)
	}
	if pr.Number != 12 || pr.Title != "[Compound 2026-12-15] Updated" || gotPatch["title"] != "[Compound 2026-12-15] Updated" {
		t.Fatalf("unexpected UpdatePR result: pr=%+v patch=%+v", pr, gotPatch)
	}
	if err := client.RequestPRReviewers(context.Background(), "acme/app", 12, []string{"alice", "ALICE"}); err != nil {
		t.Fatalf("RequestPRReviewers: %v", err)
	}
	if len(gotReviewers) != 1 || gotReviewers[0] != "alice" {
		t.Fatalf("gotReviewers = %v, want [alice]", gotReviewers)
	}
}
