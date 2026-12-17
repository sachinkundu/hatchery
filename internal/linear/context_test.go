package linear

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClient_GetIssueContext_FullHierarchyAndRelations(t *testing.T) {
	var docQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode graphql request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "query GetDocumentContent") {
			id, _ := req.Variables["id"].(string)
			docQueries = append(docQueries, id)
			switch id {
			case "doc-1":
				_, _ = w.Write([]byte(`{"data":{"document":{"id":"doc-1","title":"Sync Queue PRD","content":"# Sync PRD\nDetails here.","url":"https://linear.app/team/document/sync-prd","updatedAt":"2026-12-12T05:00:00Z"}}}`))
			case "pdoc-1":
				_, _ = w.Write([]byte(`{"data":{"document":{"id":"pdoc-1","title":"Feature Spec","content":"Feature details","url":"https://linear.app/team/document/feat","updatedAt":"2026-12-11T08:00:00Z"}}}`))
			case "edoc-1":
				_, _ = w.Write([]byte(`{"data":{"document":{"id":"edoc-1","title":"Epic Architecture","content":"Epic RFC","url":"https://linear.app/team/document/epic","updatedAt":"2026-12-09T08:00:00Z"}}}`))
			default:
				_, _ = w.Write([]byte(`{"data":{"document":null}}`))
			}
			return
		}
		if !strings.Contains(req.Query, "query GetIssueContext") {
			t.Fatalf("unexpected query: %s", req.Query)
		}
		if req.Variables["id"] != "SAC-500" {
			t.Fatalf("unexpected id variable: %v", req.Variables["id"])
		}
		_, _ = w.Write([]byte(`{
			"data": {
				"issue": {
					"id": "iss-500",
					"identifier": "SAC-500",
					"title": "Implement sync worker",
					"description": "Main issue body",
					"url": "https://linear.app/team/issue/SAC-500",
					"updatedAt": "2026-12-12T07:00:00Z",
					"state": {"id": "st-1", "name": "Todo", "type": "unstarted"},
					"team": {"id": "tm-1", "key": "SAC", "name": "Sachin"},
					"project": {"id": "pr-1", "name": "hatchery-test"},
					"labels": {"nodes": [{"id": "l-1", "name": "Backend"}]},
					"attachments": {
						"nodes": [
							{"id": "att-1", "title": "Figma Spec", "subtitle": "Checkout flow", "url": "https://www.figma.com/file/xyz"},
							{"id": "att-2", "title": "Wireframe.pdf", "url": "https://uploads.linear.app/org/wireframe.pdf"}
						],
						"pageInfo": {"hasNextPage": true}
					},
					"documents": {
						"nodes": [
							{"id": "doc-1", "title": "Sync Queue PRD", "url": "https://linear.app/team/document/sync-prd", "updatedAt": "2026-12-12T05:00:00Z"}
						],
						"pageInfo": {"hasNextPage": false}
					},
					"comments": {
						"nodes": [
							{"id": "c-2", "body": "Second comment", "createdAt": "2026-12-12T06:00:00Z", "user": {"id": "u-1", "name": "Sachin"}},
							{"id": "c-1", "body": "First comment", "createdAt": "2026-12-11T10:00:00Z", "botActor": {"id": "b-1", "name": "Hatchery"}}
						]
					},
					"parent": {
						"id": "iss-490",
						"identifier": "SAC-490",
						"title": "Feature: Background Sync",
						"description": "Feature description",
						"url": "https://linear.app/team/issue/SAC-490",
						"state": {"id": "st-2", "name": "In Progress", "type": "started"},
						"labels": {"nodes": [{"id": "l-2", "name": "Feature"}]},
						"attachments": {
							"nodes": [
								{"id": "patt-1", "title": "Parent Asset", "url": "https://uploads.linear.app/org/parent.png"}
							]
						},
						"documents": {
							"nodes": [
								{"id": "pdoc-1", "title": "Feature Spec", "url": "https://linear.app/team/document/feat", "updatedAt": "2026-12-11T08:00:00Z"}
							],
							"pageInfo": {"hasNextPage": true}
						},
						"comments": {
							"nodes": [
								{"id": "pc-2", "body": "Later parent note", "createdAt": "2026-12-11T09:00:00Z", "user": {"id": "u-1", "name": "Sachin"}},
								{"id": "pc-1", "body": "Earlier parent note", "createdAt": "2026-12-10T09:00:00Z", "user": {"id": "u-1", "name": "Sachin"}}
							]
						},
						"parent": {
							"id": "iss-400",
							"identifier": "SAC-400",
							"title": "Epic: Offline Sync Architecture",
							"description": "Epic description",
							"url": "https://linear.app/team/issue/SAC-400",
							"state": {"id": "st-2", "name": "In Progress", "type": "started"},
							"labels": {"nodes": [{"id": "l-3", "name": "Epic"}]},
							"attachments": {
								"nodes": [
									{"id": "eatt-1", "title": "Epic Diagram", "url": "https://uploads.linear.app/org/epic.svg"}
								]
							},
							"documents": {
								"nodes": [
									{"id": "edoc-1", "title": "Epic Architecture", "url": "https://linear.app/team/document/epic", "updatedAt": "2026-12-09T08:00:00Z"}
								]
							},
							"comments": {
								"nodes": [
									{"id": "ec-1", "body": "Epic decision", "createdAt": "2026-12-09T09:00:00Z", "user": {"id": "u-1", "name": "Sachin"}}
								]
							}
						}
					},
					"relations": {
						"nodes": [
							{"type": "blocks", "relatedIssue": {"id": "iss-502", "identifier": "SAC-502", "title": "Build Sync UI", "description": "Needs worker", "url": "https://linear.app/team/issue/SAC-502", "state": {"id": "st-1", "name": "Todo", "type": "unstarted"}}},
							{"type": "related", "relatedIssue": {"id": "iss-505", "identifier": "SAC-505", "title": "Sync telemetry", "description": "Metrics", "url": "https://linear.app/team/issue/SAC-505", "state": {"id": "st-3", "name": "Backlog", "type": "backlog"}}},
							{"type": "duplicate", "relatedIssue": {"id": "iss-499", "identifier": "SAC-499", "title": "Old sync worker", "description": "", "url": "https://linear.app/team/issue/SAC-499", "state": {"id": "st-4", "name": "Canceled", "type": "canceled"}}},
							{"type": "related", "relatedIssue": {"id": "iss-500", "identifier": "SAC-500", "title": "Self link"}}
						]
					},
					"inverseRelations": {
						"nodes": [
							{"type": "blocks", "issue": {"id": "iss-498", "identifier": "SAC-498", "title": "Define sync schema", "description": "Schema", "url": "https://linear.app/team/issue/SAC-498", "state": {"id": "st-5", "name": "Done", "type": "completed"}, "comments": {"nodes": [{"id": "rc-2", "body": "Later rel note", "createdAt": "2026-12-11T02:00:00Z"}, {"id": "rc-1", "body": "Earlier rel note", "createdAt": "2026-12-11T01:00:00Z"}]}}},
							{"type": "related", "issue": {"id": "iss-505", "identifier": "SAC-505", "title": "Sync telemetry", "description": "Metrics", "url": "https://linear.app/team/issue/SAC-505", "state": {"id": "st-3", "name": "Backlog", "type": "backlog"}}},
							{"type": "duplicate", "issue": {"id": "iss-510", "identifier": "SAC-510", "title": "Dup report", "description": "", "url": "https://linear.app/team/issue/SAC-510", "state": {"id": "st-4", "name": "Canceled", "type": "canceled"}}}
						]
					}
				}
			}
		}`))
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Endpoint:    srv.URL,
		TokenSource: &rotatingTokenSource{tokens: []string{"test-token"}},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	got, err := client.GetIssueContext(context.Background(), "SAC-500")
	if err != nil {
		t.Fatalf("GetIssueContext: %v", err)
	}
	if got.Issue.Identifier != "SAC-500" || got.Issue.Description != "Main issue body" {
		t.Fatalf("unexpected issue: %+v", got.Issue)
	}
	if len(got.Comments) != 2 || got.Comments[0].ID != "c-1" || got.Comments[1].ID != "c-2" {
		t.Fatalf("expected chronological own comments, got: %+v", got.Comments)
	}
	if len(got.Attachments) != 2 || got.Attachments[0].Title != "Figma Spec" || got.Attachments[1].URL != "https://uploads.linear.app/org/wireframe.pdf" {
		t.Fatalf("unexpected issue attachments: %+v", got.Attachments)
	}
	if len(got.Documents) != 1 || got.Documents[0].Title != "Sync Queue PRD" || got.Documents[0].Content != "# Sync PRD\nDetails here." {
		t.Fatalf("unexpected issue documents: %+v", got.Documents)
	}
	if !got.AttachmentsTruncated || !got.DocumentsTruncated {
		t.Fatalf("expected truncated flags propagated, got att=%v docs=%v", got.AttachmentsTruncated, got.DocumentsTruncated)
	}
	if len(docQueries) != 3 {
		t.Fatalf("expected 3 secondary GetDocumentContent calls, got %v", docQueries)
	}
	if got.Parent == nil || got.Parent.Identifier != "SAC-490" || got.Parent.RelationKind != RelationParent {
		t.Fatalf("unexpected parent: %+v", got.Parent)
	}
	if len(got.Parent.Comments) != 2 || got.Parent.Comments[0].ID != "pc-1" {
		t.Fatalf("expected chronological parent comments, got: %+v", got.Parent.Comments)
	}
	if len(got.Parent.Attachments) != 1 || len(got.Parent.Documents) != 1 || got.Parent.Documents[0].Title != "Feature Spec" {
		t.Fatalf("unexpected parent attachments/documents: att=%+v docs=%+v", got.Parent.Attachments, got.Parent.Documents)
	}
	if got.Epic == nil || got.Epic.Identifier != "SAC-400" || got.Epic.RelationKind != RelationEpic {
		t.Fatalf("unexpected epic: %+v", got.Epic)
	}
	if len(got.Epic.Comments) != 1 || got.Epic.Comments[0].Body != "Epic decision" {
		t.Fatalf("unexpected epic comments: %+v", got.Epic.Comments)
	}
	if len(got.Epic.Attachments) != 1 || len(got.Epic.Documents) != 1 || got.Epic.Documents[0].Title != "Epic Architecture" {
		t.Fatalf("unexpected epic attachments/documents: att=%+v docs=%+v", got.Epic.Attachments, got.Epic.Documents)
	}
	if got.Issue.Parent == nil || len(got.Issue.Parent.Documents) != 0 || len(got.Issue.Parent.Attachments) != 0 {
		t.Fatalf("expected lightweight Issue.Parent without heavy fields, got: %+v", got.Issue.Parent)
	}

	// Expected order: blocked_by (SAC-498), blocks (SAC-502), related (SAC-505 deduped), duplicates (SAC-499), duplicated_by (SAC-510)
	if len(got.Related) != 5 {
		t.Fatalf("expected 5 deduplicated relations, got %d: %+v", len(got.Related), got.Related)
	}
	want := []struct {
		id   string
		kind string
	}{
		{"SAC-498", RelationBlockedBy},
		{"SAC-502", RelationBlocks},
		{"SAC-505", RelationRelated},
		{"SAC-499", RelationDuplicates},
		{"SAC-510", RelationDuplicatedBy},
	}
	for i, w := range want {
		if got.Related[i].Identifier != w.id || got.Related[i].RelationKind != w.kind {
			t.Fatalf("related[%d] = (%s, %s), want (%s, %s)", i, got.Related[i].Identifier, got.Related[i].RelationKind, w.id, w.kind)
		}
	}
	if len(got.Related[0].Comments) != 2 || got.Related[0].Comments[0].ID != "rc-1" || got.Related[0].Comments[1].ID != "rc-2" {
		t.Fatalf("expected chronological related comments on SAC-498, got: %+v", got.Related[0].Comments)
	}
}

func TestClient_GetIssueContext_SingleLevelParentAndEpicLabel(t *testing.T) {
	tests := []struct {
		name       string
		parentJSON string
		wantParent string
		wantEpic   string
	}{
		{
			name:       "parent with Epic label maps to Epic",
			parentJSON: `{"id":"iss-10","identifier":"SAC-10","title":"Main Epic","labels":{"nodes":[{"id":"l-e","name":"Epic"}]}}`,
			wantEpic:   "SAC-10",
		},
		{
			name:       "parent without Epic label maps to Parent",
			parentJSON: `{"id":"iss-11","identifier":"SAC-11","title":"Parent Feature","labels":{"nodes":[{"id":"l-f","name":"Feature"}]}}`,
			wantParent: "SAC-11",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"issue":{"id":"iss-1","identifier":"SAC-1","title":"Leaf","parent":` + tc.parentJSON + `}}}`))
			}))
			defer srv.Close()

			client, err := NewClient(ClientConfig{
				Endpoint:    srv.URL,
				TokenSource: &rotatingTokenSource{tokens: []string{"tok"}},
			})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			got, err := client.GetIssueContext(context.Background(), "SAC-1")
			if err != nil {
				t.Fatalf("GetIssueContext: %v", err)
			}
			gotParent := ""
			if got.Parent != nil {
				gotParent = got.Parent.Identifier
			}
			gotEpic := ""
			if got.Epic != nil {
				gotEpic = got.Epic.Identifier
			}
			if gotParent != tc.wantParent || gotEpic != tc.wantEpic {
				t.Fatalf("got parent=%q epic=%q, want parent=%q epic=%q", gotParent, gotEpic, tc.wantParent, tc.wantEpic)
			}
		})
	}
}

func TestClient_GetIssueContext_ErrorsAndEdgeCases(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Variables["id"] {
		case "MISSING":
			_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
		case "GQLERR":
			_, _ = w.Write([]byte(`{"errors":[{"message":"boom"}]}`))
		case "CUSTOM":
			_, _ = w.Write([]byte(`{"data":{"issue":{"id":"iss-c","identifier":"SAC-C","title":"Custom","relations":{"nodes":[{"type":"similar","relatedIssue":{"id":"iss-x","identifier":"SAC-X","title":"Similar"}},{"type":"","relatedIssue":{"id":"iss-y","identifier":"SAC-Y","title":"Empty type"}},{"type":"blocks","relatedIssue":null}]},"inverseRelations":{"nodes":[{"type":"custom","issue":{"id":"iss-z","identifier":"SAC-Z","title":"Inverse custom"}}]}}}}`))
		}
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Endpoint:    srv.URL,
		TokenSource: &rotatingTokenSource{tokens: []string{"tok"}},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := client.GetIssueContext(context.Background(), "  "); err == nil {
		t.Fatal("expected error for empty id")
	}
	if _, err := client.GetIssueContext(context.Background(), "MISSING"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error, got: %v", err)
	}
	if _, err := client.GetIssueContext(context.Background(), "GQLERR"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected graphql error, got: %v", err)
	}
	got, err := client.GetIssueContext(context.Background(), "CUSTOM")
	if err != nil {
		t.Fatalf("GetIssueContext(CUSTOM): %v", err)
	}
	if len(got.Related) != 2 {
		t.Fatalf("expected 2 custom relations, got %+v", got.Related)
	}
	if got.Related[0].RelationKind != "similar" || got.Related[1].RelationKind != "inverse_custom" {
		t.Fatalf("unexpected custom relation kinds: %+v", got.Related)
	}
}

func TestClient_GraphQLResponseOverflowAndGracefulDocumentFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "query GetDocumentContent") {
			id, _ := req.Variables["id"].(string)
			switch id {
			case "doc-huge":
				// Oversized GraphQL response > maxGraphQLResponseSize must trigger explicit overflow error
				// and degrade gracefully in GetIssueContext without aborting intake.
				_, _ = w.Write([]byte(`{"data":{"document":{"id":"doc-huge","content":"` + strings.Repeat("X", maxGraphQLResponseSize+128) + `"}}}`))
			case "doc-ok":
				_, _ = w.Write([]byte(`{"data":{"document":{"id":"doc-ok","title":"Healthy Doc","content":"Works cleanly"}}}`))
			}
			return
		}
		if req.Variables["id"] == "OVERFLOW-ISSUE" {
			_, _ = w.Write([]byte(`{"data":{"issue":{"id":"big","description":"` + strings.Repeat("Y", maxGraphQLResponseSize+128) + `"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"data": {
				"issue": {
					"id": "iss-doc",
					"identifier": "SAC-DOC",
					"title": "Doc resilience",
					"documents": {
						"nodes": [
							{"id": "doc-huge", "title": "Giant RFC"},
							{"id": "doc-ok", "title": "Healthy Doc"}
						]
					}
				}
			}
		}`))
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Endpoint:    srv.URL,
		TokenSource: &rotatingTokenSource{tokens: []string{"tok"}},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Oversized primary GraphQL response fails with explicit limit error (not opaque JSON EOF)
	if _, err := client.GetIssueContext(context.Background(), "OVERFLOW-ISSUE"); err == nil || !strings.Contains(err.Error(), "exceeds") || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("expected explicit graphql response size limit error, got: %v", err)
	}

	// Oversized secondary document degrades gracefully into DocumentWarnings while healthy doc still hydrates
	got, err := client.GetIssueContext(context.Background(), "SAC-DOC")
	if err != nil {
		t.Fatalf("GetIssueContext should degrade gracefully on oversized doc, got: %v", err)
	}
	if len(got.DocumentWarnings) != 1 || !strings.Contains(got.DocumentWarnings[0], "Giant RFC") || !strings.Contains(got.DocumentWarnings[0], "byte limit") {
		t.Fatalf("expected DocumentWarnings for Giant RFC, got: %+v", got.DocumentWarnings)
	}
	if len(got.Documents) != 2 || got.Documents[1].Content != "Works cleanly" {
		t.Fatalf("expected healthy doc hydrated alongside warning, got: %+v", got.Documents)
	}
}
