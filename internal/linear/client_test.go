package linear

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type rotatingTokenSource struct {
	tokens      []string
	idx         int
	invalidated int
}

func (r *rotatingTokenSource) Token(_ context.Context) (string, error) {
	if r.idx >= len(r.tokens) {
		return r.tokens[len(r.tokens)-1], nil
	}
	return r.tokens[r.idx], nil
}

func (r *rotatingTokenSource) Invalidate() {
	r.invalidated++
	if r.idx+1 < len(r.tokens) {
		r.idx++
	}
}

func TestNewClient_RequiresTokenSource(t *testing.T) {
	if _, err := NewClient(ClientConfig{}); err == nil {
		t.Fatal("expected error when TokenSource is nil")
	}
}

func TestClient_ViewerCachesAndRetriesOn401(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") == "Bearer expired" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"errors":[{"message":"unauthorized"}]}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer fresh" {
			t.Fatalf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"app-1","name":"Hatchery"}}}`))
	}))
	defer srv.Close()

	ts := &rotatingTokenSource{tokens: []string{"expired", "fresh"}}
	client, err := NewClient(ClientConfig{
		Endpoint:    srv.URL,
		TokenSource: ts,
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	v1, err := client.Viewer(context.Background())
	if err != nil {
		t.Fatalf("Viewer: %v", err)
	}
	if v1.ID != "app-1" || v1.Name != "Hatchery" {
		t.Fatalf("unexpected viewer: %+v", v1)
	}
	if ts.invalidated != 1 {
		t.Fatalf("invalidated = %d, want 1", ts.invalidated)
	}

	// Second call hits cache.
	v2, err := client.Viewer(context.Background())
	if err != nil || v2 != v1 {
		t.Fatalf("cached Viewer = (%+v, %v), want %+v", v2, err, v1)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 (1 failed + 1 succeeded)", calls.Load())
	}
}

func TestClient_MoveAndCommentWithPersona(t *testing.T) {
	var seenCreateAsUser string
	var seenDisplayIconURL string
	var seenUpdatedStateID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}

		switch {
		case strings.Contains(req.Query, "query GetIssue"):
			_, _ = w.Write([]byte(`{"data":{"issue":{
				"id":"issue-uuid-1",
				"identifier":"SAC-297",
				"title":"Linear bridge",
				"description":"desc",
				"url":"https://linear.app/x/SAC-297",
				"state":{"id":"st-todo","name":"Todo","type":"unstarted"},
				"team":{"id":"team-1","key":"SAC","name":"Sachin"},
				"project":{"id":"proj-1","name":"hatchery"}
			}}}`))
		case strings.Contains(req.Query, "query TeamStates"):
			_, _ = w.Write([]byte(`{"data":{"team":{"states":{"nodes":[
				{"id":"st-todo","name":"Todo","type":"unstarted"},
				{"id":"st-prog","name":"In Progress","type":"started"}
			]}}}}`))
		case strings.Contains(req.Query, "mutation UpdateIssueState"):
			seenUpdatedStateID, _ = req.Variables["stateId"].(string)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true}}}`))
		case strings.Contains(req.Query, "mutation CreateComment"):
			input, _ := req.Variables["input"].(map[string]any)
			seenCreateAsUser, _ = input["createAsUser"].(string)
			seenDisplayIconURL, _ = input["displayIconUrl"].(string)
			_, _ = w.Write([]byte(`{"data":{"commentCreate":{"success":true,"comment":{"id":"c-1","body":"plan ready","url":"https://linear.app/c/1","createdAt":"2026-12-06T12:00:00Z"}}}}`))
		default:
			t.Fatalf("unexpected query: %s", req.Query)
		}
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Endpoint:    srv.URL,
		TokenSource: StaticTokenSource{AccessToken: "tok"},
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	err = client.MoveAndComment(context.Background(), "SAC-297", "in progress", CommentInput{
		Body:           "plan ready",
		CreateAsUser:   "Hatchery Planner",
		DisplayIconURL: "https://example.com/planner.png",
	})
	if err != nil {
		t.Fatalf("MoveAndComment: %v", err)
	}
	if seenUpdatedStateID != "st-prog" {
		t.Fatalf("stateId = %q, want st-prog", seenUpdatedStateID)
	}
	if seenCreateAsUser != "Hatchery Planner" {
		t.Fatalf("createAsUser = %q, want Hatchery Planner", seenCreateAsUser)
	}
	if seenDisplayIconURL != "https://example.com/planner.png" {
		t.Fatalf("displayIconUrl = %q, want https://example.com/planner.png", seenDisplayIconURL)
	}
}

func TestClient_ErrorCases(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch {
		case strings.Contains(req.Query, "query GetIssue") && req.Variables["id"] == "MISSING":
			_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
		case strings.Contains(req.Query, "query GetIssue") && req.Variables["id"] == "GQLERR":
			_, _ = w.Write([]byte(`{"errors":[{"message":"boom"}]}`))
		case strings.Contains(req.Query, "query GetIssue") && req.Variables["id"] == "SAME":
			_, _ = w.Write([]byte(`{"data":{"issue":{"id":"id-1","identifier":"SAME","state":{"id":"s1","name":"Done"},"team":{"id":"t1","key":"SAC"}}}}`))
		case strings.Contains(req.Query, "query GetIssue"):
			_, _ = w.Write([]byte(`{"data":{"issue":{"id":"id-1","identifier":"SAC-1","state":{"id":"s1","name":"Todo"},"team":{"id":"t1","key":"SAC"}}}}`))
		case strings.Contains(req.Query, "query TeamStates"):
			_, _ = w.Write([]byte(`{"data":{"team":{"states":{"nodes":[{"id":"s1","name":"Todo"}]}}}}`))
		case strings.Contains(req.Query, "mutation CreateComment"):
			_, _ = w.Write([]byte(`{"data":{"commentCreate":{"success":false}}}`))
		}
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Endpoint:    srv.URL,
		TokenSource: StaticTokenSource{AccessToken: "tok"},
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := client.GetIssue(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty issue id")
	}
	if _, err := client.GetIssue(context.Background(), "MISSING"); err == nil {
		t.Fatal("expected error for missing issue")
	}
	if _, err := client.GetIssue(context.Background(), "GQLERR"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected graphql error, got %v", err)
	}
	// No-op transition when already in target state.
	if err := client.UpdateIssueState(context.Background(), "SAME", "Done"); err != nil {
		t.Fatalf("expected no-op for same state, got %v", err)
	}
	if err := client.UpdateIssueState(context.Background(), "SAC-1", "NonExistent"); err == nil {
		t.Fatal("expected error for unknown state")
	}
	if _, err := client.CreateComment(context.Background(), CommentInput{IssueID: "id-1", Body: "hi"}); err == nil {
		t.Fatal("expected error when commentCreate returns success=false")
	}
	if _, err := client.CreateComment(context.Background(), CommentInput{}); err == nil {
		t.Fatal("expected error for empty comment input")
	}
}

func TestClientListIssueComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"issue":{"comments":{"nodes":[{"id":"c1","body":"Plan text","createdAt":"2026-12-06T12:00:00Z","botActor":{"id":"app-1","name":"Hatchery"}},{"id":"c2","body":"Please add edge cases","createdAt":"2026-12-06T12:05:00Z","user":{"id":"u1","name":"Sachin"}}]}}}}`))
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Endpoint:    srv.URL,
		TokenSource: StaticTokenSource{AccessToken: "tok"},
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	comments, err := client.ListIssueComments(context.Background(), "SAC-303")
	if err != nil {
		t.Fatalf("ListIssueComments: %v", err)
	}
	if len(comments) != 2 || comments[0].BotActor == nil || comments[1].User == nil || comments[1].Body != "Please add edge cases" {
		t.Fatalf("unexpected comments: %+v", comments)
	}
}
