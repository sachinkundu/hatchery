package linear

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

func TestClient_GetIssueLabelsAndHasLabel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		if !strings.Contains(req.Query, "labels { nodes { id name } }") {
			t.Fatalf("expected GetIssue query to select labels.nodes, got: %s", req.Query)
		}
		_, _ = w.Write([]byte(`{"data":{"issue":{
			"id":"iss-bug-1",
			"identifier":"SAC-500",
			"title":"Crash on nil payload",
			"description":"panics",
			"url":"https://linear.app/x/SAC-500",
			"updatedAt":"2026-12-08T06:00:00Z",
			"state":{"id":"st-todo","name":"Todo","type":"unstarted"},
			"team":{"id":"team-1","key":"SAC","name":"Sachin"},
			"project":{"id":"proj-1","name":"hatchery-test"},
			"labels":{"nodes":[{"id":"lbl-1","name":"Bug"},{"id":"lbl-2","name":"Exploratory"}]}
		}}}`))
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

	iss, err := client.GetIssue(context.Background(), "SAC-500")
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if iss.UpdatedAt != "2026-12-08T06:00:00Z" || len(iss.Labels) != 2 {
		t.Fatalf("unexpected issue fields: %+v", iss)
	}
	if !iss.HasLabel("bug") || !iss.HasLabel("  EXPLORATORY ") || iss.HasLabel("feature") || iss.HasLabel(" ") {
		t.Fatalf("unexpected HasLabel behavior on %+v", iss.Labels)
	}

	// Plain JSON round-trip preserves Issue.Labels as a flat slice.
	rawJSON, err := json.Marshal(iss)
	if err != nil {
		t.Fatalf("json.Marshal(Issue): %v", err)
	}
	var roundTrip Issue
	if err := json.Unmarshal(rawJSON, &roundTrip); err != nil {
		t.Fatalf("json.Unmarshal(Issue): %v", err)
	}
	if !roundTrip.HasLabel("Bug") {
		t.Fatalf("roundTrip lost Bug label: %+v", roundTrip.Labels)
	}
}

func TestClient_EnsureTeamWorkflowStateAndTestingBootstrap(t *testing.T) {
	var createCalls atomic.Int32
	var seenCreateInput map[string]any
	var seenUpdatedStateID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		switch {
		case strings.Contains(req.Query, "query GetIssue"):
			_, _ = w.Write([]byte(`{"data":{"issue":{
				"id":"iss-1",
				"identifier":"SAC-501",
				"state":{"id":"st-prog","name":"In Progress","type":"started"},
				"team":{"id":"team-1","key":"SAC","name":"Sachin"}
			}}}`))
		case strings.Contains(req.Query, "query TeamStates"):
			if req.Variables["id"] == "team-fail-create" || req.Variables["id"] == "team-no-admin" {
				_, _ = w.Write([]byte(`{"data":{"team":{"states":{"nodes":[{"id":"st-todo","name":"Todo","type":"unstarted"}]}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"team":{"states":{"nodes":[
				{"id":"st-todo","name":"Todo","type":"unstarted"},
				{"id":"st-prog","name":"In Progress","type":"started"}
			]}}}}`))
		case strings.Contains(req.Query, "mutation CreateWorkflowState"):
			createCalls.Add(1)
			seenCreateInput, _ = req.Variables["input"].(map[string]any)
			if seenCreateInput["teamId"] == "team-fail-create" {
				_, _ = w.Write([]byte(`{"data":{"workflowStateCreate":{"success":false}}}`))
				return
			}
			if seenCreateInput["teamId"] == "team-no-admin" {
				_, _ = w.Write([]byte(`{"errors":[{"message":"Not Allowed to Take Action"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"workflowStateCreate":{"success":true,"workflowState":{"id":"st-testing-new","name":"Testing","type":"started"}}}}`))
		case strings.Contains(req.Query, "mutation UpdateIssueState"):
			seenUpdatedStateID, _ = req.Variables["stateId"].(string)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true}}}`))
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

	// Validation errors.
	if _, err := client.EnsureTeamWorkflowState(context.Background(), "", "Testing", ""); err == nil {
		t.Fatal("expected error for empty teamID")
	}
	if _, err := client.EnsureTeamWorkflowState(context.Background(), "team-1", " ", ""); err == nil {
		t.Fatal("expected error for empty stateName")
	}

	// Fast path: existing state returned without mutation.
	existing, err := client.EnsureTeamWorkflowState(context.Background(), "team-1", " in progress ", "")
	if err != nil || existing.ID != "st-prog" || createCalls.Load() != 0 {
		t.Fatalf("existing fast path = (%+v, %v), createCalls=%d", existing, err, createCalls.Load())
	}

	// Failure handling when workflowStateCreate returns success=false.
	if _, err := client.EnsureTeamWorkflowState(context.Background(), "team-fail-create", "Testing", ""); err == nil {
		t.Fatal("expected error when workflowStateCreate fails")
	}

	// Actionable admin guidance when actor=app lacks permission for workflowStateCreate.
	_, err = client.EnsureTeamWorkflowState(context.Background(), "team-no-admin", "Testing", "started")
	if err == nil {
		t.Fatal("expected permission error for team-no-admin")
	}
	for _, want := range []string{"actor=app", `"Testing"`, "(started)", "Linear Team Settings -> Workflow", "Not Allowed to Take Action"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("permission error %q missing expected hint %q", err.Error(), want)
		}
	}

	// UpdateIssueState(..., "Testing") auto-bootstraps missing Testing state and moves the issue.
	createCalls.Store(0)
	if err := client.UpdateIssueState(context.Background(), "SAC-501", "testing"); err != nil {
		t.Fatalf("UpdateIssueState(Testing): %v", err)
	}
	if createCalls.Load() != 1 {
		t.Fatalf("createCalls = %d, want 1", createCalls.Load())
	}
	if seenCreateInput["name"] != "Testing" || seenCreateInput["type"] != "started" || seenCreateInput["color"] != "#26b5ce" {
		t.Fatalf("unexpected workflowStateCreate input: %+v", seenCreateInput)
	}
	if seenUpdatedStateID != "st-testing-new" {
		t.Fatalf("seenUpdatedStateID = %q, want st-testing-new", seenUpdatedStateID)
	}
}

func TestClient_ResolveProjectTargetAndListProjectIssues(t *testing.T) {
	var lastVars map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		lastVars = req.Variables

		switch {
		case strings.Contains(req.Query, "query ResolveProjectTarget"):
			switch req.Variables["name"] {
			case "missing":
				_, _ = w.Write([]byte(`{"data":{"projects":{"nodes":[]}}}`))
			case "teamless":
				_, _ = w.Write([]byte(`{"data":{"projects":{"nodes":[{"id":"p-2","name":"teamless","teams":{"nodes":[]}}]}}}`))
			default:
				_, _ = w.Write([]byte(`{"data":{"projects":{"nodes":[{"id":"p-1","name":"hatchery-test","teams":{"nodes":[{"id":"team-1","key":"SAC","name":"Sachin"}]}}]}}}`))
			}
		case strings.Contains(req.Query, "query ListProjectIssues"):
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{
				"id":"iss-10",
				"identifier":"SAC-510",
				"title":"Verify fix",
				"description":"steps",
				"url":"https://linear.app/x/SAC-510",
				"updatedAt":"2026-12-08T05:00:00Z",
				"state":{"id":"st-testing","name":"Testing","type":"started"},
				"team":{"id":"team-1","key":"SAC","name":"Sachin"},
				"project":{"id":"p-1","name":"hatchery-test"},
				"labels":{"nodes":[{"id":"lbl-bug","name":"Bug"}]}
			}]}}}`))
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

	if _, err := client.ResolveProjectTarget(context.Background(), " "); err == nil {
		t.Fatal("expected error for empty project name")
	}
	if _, err := client.ResolveProjectTarget(context.Background(), "missing"); err == nil {
		t.Fatal("expected error for missing project")
	}
	if _, err := client.ResolveProjectTarget(context.Background(), "teamless"); err == nil {
		t.Fatal("expected error for project without team")
	}
	target, err := client.ResolveProjectTarget(context.Background(), "hatchery-test")
	if err != nil {
		t.Fatalf("ResolveProjectTarget: %v", err)
	}
	if target.ProjectID != "p-1" || target.ProjectName != "hatchery-test" || target.TeamID != "team-1" || target.TeamKey != "SAC" {
		t.Fatalf("unexpected ProjectTarget: %+v", target)
	}

	if _, err := client.ListProjectIssues(context.Background(), ListProjectIssuesFilter{}); err == nil {
		t.Fatal("expected error for empty ProjectName")
	}

	// 1. StateNames-only filter + default Limit = 50.
	issues, err := client.ListProjectIssues(context.Background(), ListProjectIssuesFilter{
		ProjectName: "hatchery-test",
		StateNames:  []string{"Testing"},
	})
	if err != nil || len(issues) != 1 || !issues[0].HasLabel("bug") {
		t.Fatalf("ListProjectIssues(Testing) = (%+v, %v)", issues, err)
	}
	if first, _ := lastVars["first"].(float64); first != 50 {
		t.Fatalf("default first = %v, want 50", lastVars["first"])
	}
	filterMap, _ := lastVars["filter"].(map[string]any)
	if filterMap["state"] == nil || filterMap["or"] != nil || filterMap["updatedAt"] != nil {
		t.Fatalf("expected state-only filter, got: %+v", filterMap)
	}

	// 2. IncludeCompletedSince-only filter.
	since := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	if _, err := client.ListProjectIssues(context.Background(), ListProjectIssuesFilter{
		ProjectName:           "hatchery-test",
		IncludeCompletedSince: &since,
		Limit:                 25,
	}); err != nil {
		t.Fatalf("ListProjectIssues(since): %v", err)
	}
	filterMap, _ = lastVars["filter"].(map[string]any)
	if filterMap["updatedAt"] == nil || filterMap["state"] != nil || filterMap["or"] != nil {
		t.Fatalf("expected updatedAt-only filter, got: %+v", filterMap)
	}

	// 3. Combined StateNames + IncludeCompletedSince -> OR filter + Limit capped at 100.
	if _, err := client.ListProjectIssues(context.Background(), ListProjectIssuesFilter{
		ProjectName:           "hatchery-test",
		StateNames:            []string{"Todo", "In Progress", "Testing"},
		IncludeCompletedSince: &since,
		Limit:                 250,
	}); err != nil {
		t.Fatalf("ListProjectIssues(combined): %v", err)
	}
	if first, _ := lastVars["first"].(float64); first != 100 {
		t.Fatalf("capped first = %v, want 100", lastVars["first"])
	}
	filterMap, _ = lastVars["filter"].(map[string]any)
	orSlice, _ := filterMap["or"].([]any)
	if len(orSlice) != 2 || filterMap["state"] != nil || filterMap["updatedAt"] != nil {
		t.Fatalf("expected 2-clause OR filter alongside project, got: %+v", filterMap)
	}
}

func TestClient_ListIssueLabelsAndCreateIssue(t *testing.T) {
	var seenCreateInput map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		switch {
		case strings.Contains(req.Query, "query TeamStates"):
			_, _ = w.Write([]byte(`{"data":{"team":{"states":{"nodes":[
				{"id":"st-todo","name":"Todo","type":"unstarted"},
				{"id":"st-ready","name":"Ready","type":"unstarted"}
			]}}}}`))
		case strings.Contains(req.Query, "query ListTeamAndWorkspaceIssueLabels"):
			_, _ = w.Write([]byte(`{"data":{
				"team":{"labels":{"nodes":[{"id":"lbl-team-qa","name":"Exploratory"},{"id":"lbl-shared","name":"Bug"}]}},
				"issueLabels":{"nodes":[{"id":"lbl-shared","name":"Bug"},{"id":"lbl-ws","name":"Regression"}]}
			}}`))
		case strings.Contains(req.Query, "query ListWorkspaceIssueLabels"):
			_, _ = w.Write([]byte(`{"data":{"issueLabels":{"nodes":[{"id":"lbl-shared","name":"Bug"}]}}}`))
		case strings.Contains(req.Query, "mutation CreateIssue"):
			seenCreateInput, _ = req.Variables["input"].(map[string]any)
			_, _ = w.Write([]byte(`{"data":{"issueCreate":{
				"success":true,
				"issue":{
					"id":"iss-created-1",
					"identifier":"SAC-520",
					"title":"Nil pointer in handler",
					"description":"Repro steps",
					"url":"https://linear.app/x/SAC-520",
					"updatedAt":"2026-12-08T06:30:00Z",
					"state":{"id":"st-todo","name":"Todo","type":"unstarted"},
					"team":{"id":"team-1","key":"SAC","name":"Sachin"},
					"project":{"id":"proj-1","name":"hatchery-test"},
					"labels":{"nodes":[]}
				}
			}}}`))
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

	// Team + workspace deduplication by label ID.
	labels, err := client.ListIssueLabels(context.Background(), "team-1")
	if err != nil || len(labels) != 3 {
		t.Fatalf("ListIssueLabels(team-1) = (%+v, %v), want 3 deduplicated labels", labels, err)
	}
	wsLabels, err := client.ListIssueLabels(context.Background(), "")
	if err != nil || len(wsLabels) != 1 || wsLabels[0].Name != "Bug" {
		t.Fatalf("ListIssueLabels('') = (%+v, %v), want [Bug]", wsLabels, err)
	}

	// Validation errors.
	if _, err := client.CreateIssue(context.Background(), CreateIssueInput{Title: "x"}); err == nil {
		t.Fatal("expected error for missing TeamID")
	}
	if _, err := client.CreateIssue(context.Background(), CreateIssueInput{TeamID: "team-1"}); err == nil {
		t.Fatal("expected error for missing Title")
	}
	if _, err := client.CreateIssue(context.Background(), CreateIssueInput{
		TeamID:     "team-1",
		Title:      "Missing label test",
		LabelNames: []string{"NonExistentLabel"},
	}); err == nil || !strings.Contains(err.Error(), "NonExistentLabel") {
		t.Fatalf("expected missing label error, got: %v", err)
	}

	// Happy path: default state Todo, case-insensitive + deduplicated label resolution, fallback labels populated.
	created, err := client.CreateIssue(context.Background(), CreateIssueInput{
		TeamID:      "team-1",
		ProjectID:   "proj-1",
		Title:       "Nil pointer in handler",
		Description: "Repro steps",
		LabelNames:  []string{"bug", "BUG", "regression"},
		Priority:    2,
	})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	if created.Identifier != "SAC-520" || !created.HasLabel("Bug") || !created.HasLabel("Regression") || len(created.Labels) != 2 {
		t.Fatalf("unexpected created issue: %+v", created)
	}
	if seenCreateInput["stateId"] != "st-todo" || seenCreateInput["projectId"] != "proj-1" || seenCreateInput["priority"] != float64(2) {
		t.Fatalf("unexpected CreateIssue gql input: %+v", seenCreateInput)
	}
	gotLabelIDs, _ := seenCreateInput["labelIds"].([]any)
	if len(gotLabelIDs) != 2 || gotLabelIDs[0] != "lbl-shared" || gotLabelIDs[1] != "lbl-ws" {
		t.Fatalf("unexpected labelIds: %+v", seenCreateInput["labelIds"])
	}
}

func TestClient_CreateIssueWithAssigneeResolution(t *testing.T) {
	var listUsersCalls atomic.Int32
	var seenCreateInput map[string]any
	var failUsersQuery atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		switch {
		case strings.Contains(req.Query, "query TeamStates"):
			_, _ = w.Write([]byte(`{"data":{"team":{"states":{"nodes":[
				{"id":"st-backlog","name":"Backlog","type":"backlog"}
			]}}}}`))
		case strings.Contains(req.Query, "query ListUsers"):
			listUsersCalls.Add(1)
			if failUsersQuery.Load() {
				_, _ = w.Write([]byte(`{"errors":[{"message":"users forbidden"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"users":{"nodes":[
				{"id":"","name":"Invalid","displayName":"Invalid","email":"invalid@example.com","active":true},
				{"id":"u-inactive","name":"Sachin Kundu","displayName":"sachin-old","email":"old@voxdez.com","active":false},
				{"id":"u-active","name":"Sachin Kundu","displayName":"sachin","email":"sachin@voxdez.com","active":true},
				{"id":"u-former","name":"Former Maintainer","displayName":"former","email":"former@voxdez.com","active":false}
			]}}}`))
		case strings.Contains(req.Query, "mutation CreateIssue"):
			seenCreateInput, _ = req.Variables["input"].(map[string]any)
			_, _ = w.Write([]byte(`{"data":{"issueCreate":{
				"success":true,
				"issue":{
					"id":"iss-fb-1",
					"identifier":"SAC-600",
					"title":"Feedback crash",
					"state":{"id":"st-backlog","name":"Backlog","type":"backlog"},
					"team":{"id":"team-1","key":"SAC","name":"Sachin"}
				}
			}}}`))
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

	// 1. Direct UUID skips ListUsers query completely.
	directUUID := "11111111-2222-3333-4444-55555555555A"
	_, err = client.CreateIssue(context.Background(), CreateIssueInput{
		TeamID:    "team-1",
		Title:     "UUID assigned",
		StateName: "Backlog",
		Assignee:  "  " + directUUID + "  ",
	})
	if err != nil {
		t.Fatalf("CreateIssue(UUID): %v", err)
	}
	if listUsersCalls.Load() != 0 {
		t.Fatalf("listUsersCalls = %d, want 0 for direct UUID", listUsersCalls.Load())
	}
	if seenCreateInput["assigneeId"] != directUUID {
		t.Fatalf("assigneeId = %v, want %q", seenCreateInput["assigneeId"], directUUID)
	}

	// 2. Name/DisplayName/Email match prefers active == true over earlier inactive user.
	for _, queryVal := range []string{"  sachin kundu  ", "SACHIN", "SACHIN@VOXDEZ.COM"} {
		_, err = client.CreateIssue(context.Background(), CreateIssueInput{
			TeamID:    "team-1",
			Title:     "Feedback crash",
			StateName: "Backlog",
			Assignee:  queryVal,
		})
		if err != nil {
			t.Fatalf("CreateIssue(%q): %v", queryVal, err)
		}
		if seenCreateInput["assigneeId"] != "u-active" {
			t.Fatalf("CreateIssue(%q) assigneeId = %v, want u-active", queryVal, seenCreateInput["assigneeId"])
		}
	}

	// 3. Inactive fallback when only an inactive user matches.
	_, err = client.CreateIssue(context.Background(), CreateIssueInput{
		TeamID:    "team-1",
		Title:     "Legacy assigned",
		StateName: "Backlog",
		Assignee:  "former@voxdez.com",
	})
	if err != nil {
		t.Fatalf("CreateIssue(inactive fallback): %v", err)
	}
	if seenCreateInput["assigneeId"] != "u-former" {
		t.Fatalf("assigneeId = %v, want u-former", seenCreateInput["assigneeId"])
	}

	// 4. Unknown assignee fails with descriptive error.
	_, err = client.CreateIssue(context.Background(), CreateIssueInput{
		TeamID:    "team-1",
		Title:     "Unknown assignee",
		StateName: "Backlog",
		Assignee:  "Nobody Here",
	})
	if err == nil || !strings.Contains(err.Error(), `assignee "Nobody Here" not found`) {
		t.Fatalf("expected not found error, got: %v", err)
	}

	// 5. ListUsers GraphQL failure propagates.
	failUsersQuery.Store(true)
	_, err = client.CreateIssue(context.Background(), CreateIssueInput{
		TeamID:    "team-1",
		Title:     "GQL failure",
		StateName: "Backlog",
		Assignee:  "Sachin Kundu",
	})
	if err == nil || !strings.Contains(err.Error(), "users forbidden") {
		t.Fatalf("expected users forbidden error, got: %v", err)
	}
}

func TestClient_FindIssueWithMarker(t *testing.T) {
	const marker = "<!-- hatchery:feedback:testflight:sub-42 -->"

	t.Run("validation errors", func(t *testing.T) {
		client, err := NewClient(ClientConfig{
			Endpoint:    "http://127.0.0.1:1",
			TokenSource: StaticTokenSource{AccessToken: "tok"},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		if _, _, err := client.FindIssueWithMarker(context.Background(), " ", marker, time.Now()); err == nil {
			t.Fatal("expected error for blank projectName")
		}
		if _, _, err := client.FindIssueWithMarker(context.Background(), "polestr", " ", time.Now()); err == nil {
			t.Fatal("expected error for blank marker")
		}
	})

	t.Run("first pass finds marker in description with zero comment queries", func(t *testing.T) {
		var commentCalls atomic.Int32
		var seenVars map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch {
			case strings.Contains(req.Query, "query ListProjectIssues"):
				seenVars = req.Variables
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[
					{"id":"iss-1","identifier":"SAC-601","title":"Other","description":"clean","updatedAt":"2026-12-12T08:00:00Z"},
					{"id":"iss-2","identifier":"SAC-602","title":"Crash on launch","description":"Details\n` + marker + `","updatedAt":"2026-12-11T08:00:00Z"}
				]}}}`))
			case strings.Contains(req.Query, "query IssueComments"):
				commentCalls.Add(1)
				t.Fatal("IssueComments must not be queried when marker is found in issue description")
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

		since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		found, ok, err := client.FindIssueWithMarker(context.Background(), "polestr", marker, since)
		if err != nil {
			t.Fatalf("FindIssueWithMarker: %v", err)
		}
		if !ok || found == nil || found.Identifier != "SAC-602" {
			t.Fatalf("got (%+v, %v), want SAC-602", found, ok)
		}
		if commentCalls.Load() != 0 {
			t.Fatalf("commentCalls = %d, want 0", commentCalls.Load())
		}
		if seenVars["first"] != float64(100) {
			t.Fatalf("first = %v, want 100", seenVars["first"])
		}
		filterMap, _ := seenVars["filter"].(map[string]any)
		orSlice, _ := filterMap["or"].([]any)
		if len(orSlice) != 2 {
			t.Fatalf("expected 2-clause OR filter with states + since, got: %+v", filterMap)
		}
		stateClause, _ := orSlice[0].(map[string]any)
		stateInner, _ := stateClause["state"].(map[string]any)
		nameInner, _ := stateInner["name"].(map[string]any)
		rawStates, _ := nameInner["in"].([]any)
		gotStates := make([]string, 0, len(rawStates))
		for _, s := range rawStates {
			str, _ := s.(string)
			gotStates = append(gotStates, str)
		}
		wantStates := []string{
			"Backlog", "Triage", "Todo", "Ready", "Planning", "Plan Review",
			"In Progress", "CI & Fixing", "PR Review", "Concluding", "Testing", "Needs Human",
		}
		if !slices.Equal(gotStates, wantStates) {
			t.Fatalf("StateNames = %#v, want %#v", gotStates, wantStates)
		}
	})

	t.Run("second pass scans comments on up to 25 most recently updated issues", func(t *testing.T) {
		var queriedIssueIDs []string
		targetIssueID := "iss-18" // within top 25 when sorted descending (30..06)
		activeMarker := marker

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch {
			case strings.Contains(req.Query, "query ListProjectIssues"):
				// Return 30 issues in ascending order (oldest first) plus an issue without UpdatedAt
				// to exercise descending sort + top-25 cap.
				nodes := make([]map[string]any, 0, 32)
				nodes = append(nodes,
					map[string]any{"id": "", "identifier": "SAC-EMPTY", "description": "no id", "updatedAt": "2026-12-12T23:59:59Z"},
					map[string]any{"id": "iss-unparsed-a", "identifier": "SAC-UA", "description": "no ts", "updatedAt": "invalid-a"},
					map[string]any{"id": "iss-unparsed-b", "identifier": "SAC-UB", "description": "no ts", "updatedAt": "invalid-b"},
				)
				for i := 1; i <= 28; i++ {
					nodes = append(nodes, map[string]any{
						"id":          fmt.Sprintf("iss-%02d", i),
						"identifier":  fmt.Sprintf("SAC-%d", 700+i),
						"title":       fmt.Sprintf("Issue %d", i),
						"description": "no marker here",
						"updatedAt":   time.Date(2026, 11, i, 12, 0, 0, 0, time.UTC).Format(time.RFC3339),
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"issues": map[string]any{"nodes": nodes}},
				})
			case strings.Contains(req.Query, "query IssueComments"):
				id, _ := req.Variables["id"].(string)
				queriedIssueIDs = append(queriedIssueIDs, id)
				body := "unrelated comment"
				if id == targetIssueID {
					body = "+1 tester report\n" + activeMarker
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"issue": map[string]any{
							"comments": map[string]any{
								"nodes": []map[string]any{{"id": "c-1", "body": body}},
							},
						},
					},
				})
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

		// Match inside top 25 stops early and returns the issue.
		found, ok, err := client.FindIssueWithMarker(context.Background(), "polestr", marker, time.Time{})
		if err != nil {
			t.Fatalf("FindIssueWithMarker: %v", err)
		}
		if !ok || found == nil || found.ID != "iss-18" {
			t.Fatalf("got (%+v, %v), want iss-18", found, ok)
		}
		if len(queriedIssueIDs) != 11 || queriedIssueIDs[0] != "iss-28" || queriedIssueIDs[len(queriedIssueIDs)-1] != "iss-18" {
			t.Fatalf("unexpected comment scan order/count (%d): %v", len(queriedIssueIDs), queriedIssueIDs)
		}

		// Marker only on an old issue outside top 25 returns (nil, false, nil) and caps comment queries at <= 25.
		queriedIssueIDs = nil
		targetIssueID = "iss-01"
		found, ok, err = client.FindIssueWithMarker(context.Background(), "polestr", marker, time.Time{})
		if err != nil {
			t.Fatalf("FindIssueWithMarker(miss): %v", err)
		}
		if ok || found != nil {
			t.Fatalf("expected miss outside top-25, got (%+v, %v)", found, ok)
		}
		// 25 top issues includes 1 empty-ID skipped entry => 24 comment queries, never querying iss-01..iss-04.
		if len(queriedIssueIDs) > 25 || slices.Contains(queriedIssueIDs, "iss-01") {
			t.Fatalf("expected top-25 cap excluding iss-01, got %d queries: %v", len(queriedIssueIDs), queriedIssueIDs)
		}
	})

	t.Run("propagates ListProjectIssues and ListIssueComments errors", func(t *testing.T) {
		failIssues := true
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if strings.Contains(req.Query, "query ListProjectIssues") {
				if failIssues {
					_, _ = w.Write([]byte(`{"errors":[{"message":"issues query failed"}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"iss-1","identifier":"SAC-1","description":"clean","updatedAt":"2026-12-12T00:00:00Z"}]}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"errors":[{"message":"comments query failed"}]}`))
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

		if _, _, err := client.FindIssueWithMarker(context.Background(), "polestr", marker, time.Now()); err == nil || !strings.Contains(err.Error(), "issues query failed") {
			t.Fatalf("expected issues query error, got: %v", err)
		}
		failIssues = false
		if _, _, err := client.FindIssueWithMarker(context.Background(), "polestr", marker, time.Now()); err == nil || !strings.Contains(err.Error(), "comments query failed") {
			t.Fatalf("expected comments query error, got: %v", err)
		}
	})
}

func TestCreateIssueRelation(t *testing.T) {
	var gotInput map[string]any
	success := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if !strings.Contains(req.Query, "mutation CreateIssueRelation") {
			t.Fatalf("unexpected query: %s", req.Query)
		}
		gotInput, _ = req.Variables["input"].(map[string]any)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"issueRelationCreate": map[string]any{"success": success},
			},
		})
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

	if err := client.CreateIssueRelation(context.Background(), "", "iss-2", "related"); err == nil {
		t.Fatal("expected error on empty issueID")
	}
	if err := client.CreateIssueRelation(context.Background(), "iss-1", "  ", "related"); err == nil {
		t.Fatal("expected error on empty relatedIssueID")
	}

	// Empty relationType defaults to RelationRelated ("related").
	if err := client.CreateIssueRelation(context.Background(), " iss-new ", " iss-existing ", ""); err != nil {
		t.Fatalf("CreateIssueRelation: %v", err)
	}
	if gotInput["issueId"] != "iss-new" || gotInput["relatedIssueId"] != "iss-existing" || gotInput["type"] != RelationRelated {
		t.Fatalf("unexpected relation input: %+v", gotInput)
	}

	success = false
	if err := client.CreateIssueRelation(context.Background(), "iss-new", "iss-existing", RelationRelated); err == nil {
		t.Fatal("expected error when issueRelationCreate returns success=false")
	}
}
