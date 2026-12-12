package linear

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestClient_GetIssueWithHierarchy_SingleCallHydration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		if !strings.Contains(req.Query, "query GetIssue") {
			t.Fatalf("unexpected query: %s", req.Query)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {
				"issue": {
					"id": "uuid-502",
					"identifier": "SAC-502",
					"title": "Slice 1.2: Subtree client",
					"description": "Implement subtree",
					"url": "https://linear.app/sachin/issue/SAC-502",
					"state": {"id": "st-todo", "name": "Todo", "type": "unstarted"},
					"team": {"id": "tm-1", "key": "SAC", "name": "Sachin"},
					"project": {"id": "pr-1", "name": "hatchery-test"},
					"labels": {"nodes": [{"id": "l-1", "name": "Feature"}]},
					"parent": {
						"id": "uuid-470",
						"identifier": "SAC-470",
						"title": "[Epic] Native Epic Orchestration",
						"url": "https://linear.app/sachin/issue/SAC-470",
						"state": {"id": "st-ip", "name": "In Progress", "type": "started"},
						"labels": {"nodes": [{"id": "l-e", "name": "Epic"}]}
					},
					"children": {
						"nodes": [{"id": "uuid-sub-1", "identifier": "SAC-599"}]
					},
					"relations": {
						"nodes": [
							{"type": "blocks", "relatedIssue": {"id": "uuid-504", "identifier": "SAC-504", "title": "Wave 2 bridge", "state": {"id": "st-todo", "name": "Todo", "type": "unstarted"}}},
							{"type": "blocks", "relatedIssue": {"id": "uuid-503", "identifier": "SAC-503", "title": "Wave 2 merge", "state": {"id": "st-todo", "name": "Todo", "type": "unstarted"}}},
							{"type": "blocks", "relatedIssue": {"id": "uuid-503", "identifier": "SAC-503", "title": "Dup edge"}},
							{"type": "related", "relatedIssue": {"id": "uuid-800", "identifier": "SAC-800", "title": "Related doc"}},
							{"type": "blocks", "relatedIssue": {"id": "uuid-502", "identifier": "SAC-502", "title": "Self link"}}
						]
					},
					"inverseRelations": {
						"nodes": [
							{"type": "blocks", "issue": {"id": "uuid-501", "identifier": "SAC-501", "title": "Runner pool", "state": {"id": "st-done", "name": "Done", "type": "completed"}}},
							{"type": "duplicate", "issue": {"id": "uuid-900", "identifier": "SAC-900", "title": "Dup issue"}}
						]
					}
				}
			}
		}`))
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

	iss, err := client.GetIssueWithHierarchy(context.Background(), "SAC-502")
	if err != nil {
		t.Fatalf("GetIssueWithHierarchy: %v", err)
	}
	if iss.Parent == nil || iss.Parent.Identifier != "SAC-470" || iss.Parent.State.Name != "In Progress" {
		t.Fatalf("unexpected Parent: %+v", iss.Parent)
	}
	if iss.ChildCount != 1 || !iss.IsContainer() {
		t.Fatalf("ChildCount=%d IsContainer=%v, want 1 and true", iss.ChildCount, iss.IsContainer())
	}
	if len(iss.Blocks) != 2 || iss.Blocks[0].Identifier != "SAC-503" || iss.Blocks[1].Identifier != "SAC-504" {
		t.Fatalf("unexpected Blocks: %+v", iss.Blocks)
	}
	if iss.Blocks[0].RelationKind != RelationBlocks {
		t.Fatalf("Blocks[0].RelationKind = %q, want %q", iss.Blocks[0].RelationKind, RelationBlocks)
	}
	if len(iss.BlockedBy) != 1 || iss.BlockedBy[0].Identifier != "SAC-501" || iss.BlockedBy[0].RelationKind != RelationBlockedBy {
		t.Fatalf("unexpected BlockedBy: %+v", iss.BlockedBy)
	}
}

func TestClient_GetEpicSubtree_OneLevelAndRelations(t *testing.T) {
	var gqlCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gqlCalls.Add(1)
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		if !strings.Contains(req.Query, "query GetEpicSubtreeRoot") {
			t.Fatalf("expected single GetEpicSubtreeRoot query for 1-level epic, got: %s", req.Query)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {
				"issue": {
					"id": "uuid-470",
					"identifier": "sac-470",
					"title": "[Epic] Native Epic Orchestration",
					"description": "Top-level epic",
					"url": "https://linear.app/sachin/issue/SAC-470",
					"state": {"id": "st-ip", "name": "In Progress", "type": "started"},
					"team": {"id": "tm-1", "key": "SAC", "name": "Sachin"},
					"project": {"id": "pr-1", "name": "hatchery-test"},
					"labels": {"nodes": [{"id": "l-epic", "name": "Epic"}]},
					"children": {
						"nodes": [
							{
								"id": "uuid-502",
								"identifier": "SAC-502",
								"title": "Wave 2 consumer",
								"description": "Depends on 501",
								"url": "https://linear.app/sachin/issue/SAC-502",
								"state": {"id": "st-todo", "name": "Todo", "type": "unstarted"},
								"team": {"id": "tm-1", "key": "SAC", "name": "Sachin"},
								"project": {"id": "pr-1", "name": "hatchery-test"},
								"inverseRelations": {
									"nodes": [
										{"type": "blocks", "issue": {"id": "uuid-999", "identifier": "SAC-999", "title": "External prereq", "state": {"id": "st-done", "name": "Done", "type": "completed"}}}
									]
								},
								"children": {"nodes": [], "pageInfo": {"hasNextPage": false}}
							},
							{
								"id": "uuid-501",
								"identifier": "SAC-501",
								"title": "Wave 1 foundation",
								"description": "Blocks 502",
								"url": "https://linear.app/sachin/issue/SAC-501",
								"state": {"id": "st-ip", "name": "In Progress", "type": "started"},
								"team": {"id": "tm-1", "key": "SAC", "name": "Sachin"},
								"project": {"id": "pr-1", "name": "hatchery-test"},
								"labels": {"nodes": [{"id": "l-feat", "name": "Feature"}]},
								"relations": {
									"nodes": [
										{"type": "blocks", "relatedIssue": {"id": "uuid-502", "identifier": "SAC-502", "title": "Wave 2 consumer", "state": {"id": "st-todo", "name": "Todo", "type": "unstarted"}}},
										{"type": "related", "relatedIssue": {"id": "uuid-502", "identifier": "SAC-502", "title": "Non-blocking"}}
									]
								},
								"children": {"nodes": [], "pageInfo": {"hasNextPage": false}}
							}
						],
						"pageInfo": {"hasNextPage": false, "endCursor": ""}
					}
				}
			}
		}`))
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

	tree, err := client.GetEpicSubtree(context.Background(), "SAC-470")
	if err != nil {
		t.Fatalf("GetEpicSubtree: %v", err)
	}
	if gqlCalls.Load() != 1 {
		t.Fatalf("gqlCalls = %d, want 1 for single-page 1-level epic", gqlCalls.Load())
	}

	wantOrder := []string{"SAC-470", "SAC-501", "SAC-502"}
	if !slices.Equal(tree.Order, wantOrder) {
		t.Fatalf("Order = %v, want %v", tree.Order, wantOrder)
	}
	if tree.Root.ChildCount != 2 || !slices.Equal(tree.Root.ChildIDs, []string{"SAC-501", "SAC-502"}) {
		t.Fatalf("unexpected Root children: count=%d ids=%v", tree.Root.ChildCount, tree.Root.ChildIDs)
	}

	n501, ok := tree.Nodes["SAC-501"]
	if !ok || n501.ParentID != "SAC-470" || n501.ParentUUID != "uuid-470" {
		t.Fatalf("unexpected SAC-501 node: %+v", n501)
	}
	if len(n501.Blocks) != 1 || n501.Blocks[0].Identifier != "SAC-502" {
		t.Fatalf("unexpected SAC-501 Blocks: %+v", n501.Blocks)
	}

	// Symmetric reconciliation ensures SAC-502.BlockedBy includes SAC-501 in addition to external SAC-999.
	n502 := tree.Nodes["SAC-502"]
	if len(n502.BlockedBy) != 2 || n502.BlockedBy[0].Identifier != "SAC-501" || n502.BlockedBy[1].Identifier != "SAC-999" {
		t.Fatalf("unexpected SAC-502 BlockedBy: %+v", n502.BlockedBy)
	}
}

func TestClient_GetEpicSubtree_TwoLevelsWithPagination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(req.Query, "query GetEpicSubtreeRoot"):
			after, _ := req.Variables["after"].(string)
			if after == "" {
				_, _ = w.Write([]byte(`{
					"data": {
						"issue": {
							"id": "uuid-400",
							"identifier": "SAC-400",
							"title": "Epic: Platform V2",
							"state": {"id": "st-ip", "name": "In Progress", "type": "started"},
							"parent": {"id": "uuid-300", "identifier": "SAC-300", "title": "Initiative"},
							"children": {
								"nodes": [
									{
										"id": "uuid-420",
										"identifier": "SAC-420",
										"title": "Feature B",
										"state": {"id": "st-todo", "name": "Todo", "type": "unstarted"},
										"children": {"nodes": [{"id": "uuid-421", "identifier": "SAC-421"}]}
									}
								],
								"pageInfo": {"hasNextPage": true, "endCursor": "cur-root-1"}
							}
						}
					}
				}`))
				return
			}
			if after != "cur-root-1" {
				t.Fatalf("unexpected root cursor: %q", after)
			}
			_, _ = w.Write([]byte(`{
				"data": {
					"issue": {
						"id": "uuid-400",
						"identifier": "SAC-400",
						"children": {
							"nodes": [
								{
									"id": "uuid-410",
									"identifier": "SAC-410",
									"title": "Feature A",
									"state": {"id": "st-ip", "name": "In Progress", "type": "started"},
									"children": {"nodes": [{"id": "uuid-411", "identifier": "SAC-411"}, {"id": "uuid-412", "identifier": "SAC-412"}]}
								},
								{
									"id": "uuid-430",
									"identifier": "SAC-430",
									"title": "Direct Leaf C",
									"state": {"id": "st-todo", "name": "Todo", "type": "unstarted"},
									"children": {"nodes": []}
								}
							],
							"pageInfo": {"hasNextPage": false, "endCursor": ""}
						}
					}
				}
			}`))

		case strings.Contains(req.Query, "query ListSubtreeChildren"):
			after, _ := req.Variables["after"].(string)
			if after == "" {
				_, _ = w.Write([]byte(`{
					"data": {
						"issues": {
							"nodes": [
								{
									"id": "uuid-412",
									"identifier": "SAC-412",
									"title": "Leaf A2",
									"state": {"id": "st-todo", "name": "Todo", "type": "unstarted"},
									"parent": {"id": "uuid-410", "identifier": "SAC-410"},
									"inverseRelations": {
										"nodes": [
											{"type": "blocks", "issue": {"id": "uuid-411", "identifier": "SAC-411", "title": "Leaf A1", "state": {"id": "st-todo", "name": "Todo", "type": "unstarted"}}}
										]
									}
								},
								{
									"id": "uuid-411",
									"identifier": "SAC-411",
									"title": "Leaf A1",
									"state": {"id": "st-todo", "name": "Todo", "type": "unstarted"},
									"parent": {"id": "uuid-410", "identifier": "SAC-410"}
								}
							],
							"pageInfo": {"hasNextPage": true, "endCursor": "cur-l2-1"}
						}
					}
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"data": {
					"issues": {
						"nodes": [
							{
								"id": "uuid-421",
								"identifier": "SAC-421",
								"title": "Leaf B1",
								"state": {"id": "st-bug", "name": "Todo", "type": "unstarted"},
								"labels": {"nodes": [{"id": "l-b", "name": "Bug"}]},
								"parent": {"id": "uuid-420"}
							}
						],
						"pageInfo": {"hasNextPage": false, "endCursor": ""}
					}
				}
			}`))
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

	tree, err := client.GetEpicSubtree(context.Background(), "SAC-400")
	if err != nil {
		t.Fatalf("GetEpicSubtree: %v", err)
	}

	// Root records its own parent when GetEpicSubtree is invoked on a sub-container.
	if tree.Root.ParentID != "SAC-300" || tree.Root.ParentUUID != "uuid-300" {
		t.Fatalf("unexpected Root parent: id=%q uuid=%q", tree.Root.ParentID, tree.Root.ParentUUID)
	}

	// Deterministic BFS order: Root -> sorted Level-1 [410, 420, 430] -> sorted Level-2 [411, 412, 421].
	wantOrder := []string{"SAC-400", "SAC-410", "SAC-420", "SAC-430", "SAC-411", "SAC-412", "SAC-421"}
	if !slices.Equal(tree.Order, wantOrder) {
		t.Fatalf("Order = %v, want %v", tree.Order, wantOrder)
	}

	featA := tree.Nodes["SAC-410"]
	if featA.ChildCount != 2 || !featA.Issue.IsContainer() || !slices.Equal(featA.ChildIDs, []string{"SAC-411", "SAC-412"}) {
		t.Fatalf("unexpected Feature A node: %+v", featA)
	}
	featB := tree.Nodes["SAC-420"]
	if featB.ChildCount != 1 || !slices.Equal(featB.ChildIDs, []string{"SAC-421"}) {
		t.Fatalf("unexpected Feature B node: %+v", featB)
	}
	leafB1 := tree.Nodes["SAC-421"]
	if leafB1.ParentID != "SAC-420" || leafB1.ParentUUID != "uuid-420" || !leafB1.Issue.HasLabel("Bug") {
		t.Fatalf("unexpected Leaf B1 node: %+v", leafB1)
	}
	// Inverse relation on SAC-412 ("blocked by SAC-411") reconciles onto SAC-411.Blocks.
	leafA1 := tree.Nodes["SAC-411"]
	if len(leafA1.Blocks) != 1 || leafA1.Blocks[0].Identifier != "SAC-412" {
		t.Fatalf("expected SAC-411.Blocks=[SAC-412], got: %+v", leafA1.Blocks)
	}
}

func TestClient_GetEpicSubtree_Errors(t *testing.T) {
	failLevel2 := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "query GetEpicSubtreeRoot"):
			switch req.Variables["id"] {
			case "MISSING":
				_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
			case "GQLERR":
				_, _ = w.Write([]byte(`{"errors":[{"message":"root boom"}]}`))
			case "L2ERR":
				_, _ = w.Write([]byte(`{"data":{"issue":{"id":"u-1","identifier":"SAC-1","children":{"nodes":[{"id":"u-2","identifier":"SAC-2","children":{"nodes":[{"id":"u-3"}]}}]}}}}`))
			}
		case strings.Contains(req.Query, "query ListSubtreeChildren"):
			if failLevel2 {
				_, _ = w.Write([]byte(`{"errors":[{"message":"level2 boom"}]}`))
				return
			}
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

	if _, err := client.GetEpicSubtree(context.Background(), "  "); err == nil {
		t.Fatal("expected error for blank root id")
	}
	if _, err := client.GetEpicSubtree(context.Background(), "MISSING"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error, got %v", err)
	}
	if _, err := client.GetEpicSubtree(context.Background(), "GQLERR"); err == nil || !strings.Contains(err.Error(), "root boom") {
		t.Fatalf("expected root boom error, got %v", err)
	}
	failLevel2 = true
	if _, err := client.GetEpicSubtree(context.Background(), "L2ERR"); err == nil || !strings.Contains(err.Error(), "level2 boom") {
		t.Fatalf("expected level2 boom error, got %v", err)
	}
}

func TestClient_ResolveEpicRoot(t *testing.T) {
	fixtures := map[string]string{
		// Standalone leaf (no parent)
		"SAC-100": `{"id":"u-100","identifier":"SAC-100","title":"Standalone","state":{"id":"s-ip","name":"In Progress","type":"started"}}`,
		// 1-level: Epic (SAC-200) -> Leaf (SAC-201)
		"SAC-201": `{"id":"u-201","identifier":"SAC-201","title":"Leaf","state":{"id":"s-done","name":"Done","type":"completed"},"parent":{"id":"u-200","identifier":"SAC-200"}}`,
		"u-200":   `{"id":"u-200","identifier":"SAC-200","title":"[Epic] 1-Level","state":{"id":"s-ip","name":"In Progress","type":"started"}}`,
		// 2-level full Epic active: Epic (SAC-300, In Progress) -> Feature (SAC-310, In Progress) -> Leaf (SAC-311)
		"SAC-311": `{"id":"u-311","identifier":"SAC-311","title":"Leaf 311","parent":{"id":"u-310","identifier":"SAC-310"}}`,
		"u-310":   `{"id":"u-310","identifier":"SAC-310","title":"Feature 310","state":{"id":"s-ip","name":"In Progress","type":"started"},"parent":{"id":"u-300","identifier":"SAC-300"}}`,
		"u-300":   `{"id":"u-300","identifier":"SAC-300","title":"[Epic] 300","state":{"id":"s-ip","name":"In Progress","type":"started"}}`,
		// 2-level partial Feature launch: Epic (SAC-400, Backlog) -> Feature (SAC-410, In Progress) -> Leaf (SAC-411)
		"SAC-411": `{"id":"u-411","identifier":"SAC-411","title":"Leaf 411","parent":{"id":"u-410","identifier":"SAC-410"}}`,
		"u-410":   `{"id":"u-410","identifier":"SAC-410","title":"Feature 410","state":{"id":"s-ip","name":"In Progress","type":"started"},"parent":{"id":"u-400","identifier":"SAC-400"}}`,
		"u-400":   `{"id":"u-400","identifier":"SAC-400","title":"[Epic] 400","state":{"id":"s-bl","name":"Backlog","type":"backlog"}}`,
		// 2-level paused hierarchy (neither In Progress): Epic (SAC-500, Backlog) -> Feature (SAC-510, Todo) -> Leaf (SAC-511)
		"SAC-511": `{"id":"u-511","identifier":"SAC-511","title":"Leaf 511","parent":{"id":"u-510","identifier":"SAC-510"}}`,
		"u-510":   `{"id":"u-510","identifier":"SAC-510","title":"Feature 510","state":{"id":"s-td","name":"Todo","type":"unstarted"},"parent":{"id":"u-500","identifier":"SAC-500"}}`,
		"u-500":   `{"id":"u-500","identifier":"SAC-500","title":"[Epic] 500","state":{"id":"s-bl","name":"Backlog","type":"backlog"}}`,
		// Cycle guard: SAC-601 -> SAC-602 -> SAC-601
		"SAC-601": `{"id":"u-601","identifier":"SAC-601","title":"Cycle A","parent":{"id":"u-602","identifier":"SAC-602"}}`,
		"u-602":   `{"id":"u-602","identifier":"SAC-602","title":"Cycle B","state":{"id":"s-ip","name":"In Progress","type":"started"},"parent":{"id":"u-601","identifier":"SAC-601"}}`,
		// Bounded 4-hop depth guard: L0 -> L1 -> L2 -> L3 -> L4 -> L5
		"L0":   `{"id":"u-l0","identifier":"L0","parent":{"id":"u-l1","identifier":"L1"}}`,
		"u-l1": `{"id":"u-l1","identifier":"L1","parent":{"id":"u-l2","identifier":"L2"}}`,
		"u-l2": `{"id":"u-l2","identifier":"L2","parent":{"id":"u-l3","identifier":"L3"}}`,
		"u-l3": `{"id":"u-l3","identifier":"L3","parent":{"id":"u-l4","identifier":"L4"}}`,
		"u-l4": `{"id":"u-l4","identifier":"L4","parent":{"id":"u-l5","identifier":"L5"}}`,
		"u-l5": `{"id":"u-l5","identifier":"L5"}`,
		// Broken parent fetch
		"BROKEN": `{"id":"u-brk","identifier":"BROKEN","parent":{"id":"MISSING-PARENT"}}`,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		id, _ := req.Variables["id"].(string)
		w.Header().Set("Content-Type", "application/json")
		raw, ok := fixtures[id]
		if !ok {
			_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"issue":` + raw + `}}`))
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

	if _, err := client.ResolveEpicRoot(context.Background(), " "); err == nil {
		t.Fatal("expected error for blank issue id")
	}
	if _, err := client.ResolveEpicRoot(context.Background(), "UNKNOWN"); err == nil {
		t.Fatal("expected error for unknown issue")
	}
	if _, err := client.ResolveEpicRoot(context.Background(), "BROKEN"); err == nil {
		t.Fatal("expected error when parent lookup fails")
	}

	// Standalone leaf returns (nil, nil).
	root, err := client.ResolveEpicRoot(context.Background(), "SAC-100")
	if err != nil || root != nil {
		t.Fatalf("standalone ResolveEpicRoot = (%+v, %v), want (nil, nil)", root, err)
	}

	cases := []struct {
		start string
		want  string
	}{
		{start: "SAC-201", want: "SAC-200"},
		{start: "SAC-311", want: "SAC-300"},
		{start: "SAC-411", want: "SAC-410"},
		{start: "SAC-511", want: "SAC-500"},
		{start: "SAC-601", want: "SAC-602"},
		{start: "L0", want: "L4"},
	}
	for _, tc := range cases {
		got, err := client.ResolveEpicRoot(context.Background(), tc.start)
		if err != nil {
			t.Fatalf("ResolveEpicRoot(%s) error: %v", tc.start, err)
		}
		if got == nil || got.Identifier != tc.want || !got.IsContainer() {
			t.Fatalf("ResolveEpicRoot(%s) = %+v, want %s (IsContainer=true)", tc.start, got, tc.want)
		}
	}
}
