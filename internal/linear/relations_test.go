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

func TestCreateIssueRelation_BlocksIdempotencyAndUUIDResolution(t *testing.T) {
	if RelationBlocks != "blocks" {
		t.Fatalf("RelationBlocks = %q, want %q", RelationBlocks, "blocks")
	}

	t.Run("duplicate relation errors are treated idempotently as nil", func(t *testing.T) {
		dupMessages := []string{
			"Entity already exists",
			"IssueRelation duplicate entry",
			"An existing relation between these issues was found",
			"SAC-501 already blocks SAC-502",
		}
		for _, dupMsg := range dupMessages {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]any{{"message": dupMsg}},
				})
			}))
			client, err := NewClient(ClientConfig{
				Endpoint:    srv.URL,
				TokenSource: StaticTokenSource{AccessToken: "tok"},
				HTTPClient:  srv.Client(),
			})
			if err != nil {
				srv.Close()
				t.Fatalf("NewClient: %v", err)
			}
			if err := client.CreateIssueRelation(context.Background(), "SAC-501", "SAC-502", RelationBlocks); err != nil {
				srv.Close()
				t.Fatalf("CreateIssueRelation(%q) = %v, want idempotent nil", dupMsg, err)
			}
			srv.Close()
		}
	})

	t.Run("resolves human identifiers to UUIDs when GraphQL requires UUIDs", func(t *testing.T) {
		const (
			uuid501 = "11111111-2222-3333-4444-555555555501"
			uuid502 = "11111111-2222-3333-4444-555555555502"
		)
		var getIssueCalls atomic.Int32
		var finalInput map[string]any
		dupOnRetry := false

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode req: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")

			switch {
			case strings.Contains(req.Query, "mutation CreateIssueRelation"):
				in, _ := req.Variables["input"].(map[string]any)
				issID, _ := in["issueId"].(string)
				relID, _ := in["relatedIssueId"].(string)
				if !linearUUIDRe.MatchString(issID) || !linearUUIDRe.MatchString(relID) {
					_, _ = w.Write([]byte(`{"errors":[{"message":"Argument Validation Error: issueId must be a UUID"}]}`))
					return
				}
				finalInput = in
				if dupOnRetry {
					_, _ = w.Write([]byte(`{"errors":[{"message":"Relation already exists"}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"data":{"issueRelationCreate":{"success":true}}}`))
			case strings.Contains(req.Query, "query GetIssue"):
				getIssueCalls.Add(1)
				switch req.Variables["id"] {
				case "SAC-501":
					_, _ = w.Write([]byte(`{"data":{"issue":{"id":"` + uuid501 + `","identifier":"SAC-501"}}}`))
				case "SAC-502":
					_, _ = w.Write([]byte(`{"data":{"issue":{"id":"` + uuid502 + `","identifier":"SAC-502"}}}`))
				default:
					_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
				}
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

		// One human identifier + one UUID resolves only the human identifier.
		if err := client.CreateIssueRelation(context.Background(), "SAC-501", uuid502, RelationBlocks); err != nil {
			t.Fatalf("CreateIssueRelation(SAC-501 -> uuid502): %v", err)
		}
		if getIssueCalls.Load() != 1 {
			t.Fatalf("getIssueCalls = %d, want 1", getIssueCalls.Load())
		}
		if finalInput["issueId"] != uuid501 || finalInput["relatedIssueId"] != uuid502 || finalInput["type"] != RelationBlocks {
			t.Fatalf("unexpected final input: %+v", finalInput)
		}

		// Duplicate error after UUID resolution is also treated idempotently.
		dupOnRetry = true
		if err := client.CreateIssueRelation(context.Background(), "SAC-501", "SAC-502", RelationBlocks); err != nil {
			t.Fatalf("CreateIssueRelation(dupOnRetry): %v", err)
		}

		// Missing target identifier fails cleanly during resolution.
		if err := client.CreateIssueRelation(context.Background(), "SAC-501", "SAC-MISSING", RelationBlocks); err == nil {
			t.Fatal("expected error when resolving unknown identifier SAC-MISSING")
		}
	})

	t.Run("non-duplicate GraphQL errors still fail", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errors":[{"message":"Authentication required"}]}`))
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

		err = client.CreateIssueRelation(context.Background(), "SAC-501", "SAC-502", RelationBlocks)
		if err == nil || !strings.Contains(err.Error(), "Authentication required") {
			t.Fatalf("expected auth error, got %v", err)
		}
	})
}
