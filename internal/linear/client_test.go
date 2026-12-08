package linear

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
