package forge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildAndFormatInlineCommentReplies(t *testing.T) {
	inline := []PRReviewComment{
		{ID: 991, CommitID: "abc123", Path: "SKILL.md", Line: 21, Body: "whats the cost of clone?"},
		{ID: 992, CommitID: "abc123", Path: "SKILL.md", Line: 24, Body: "ignore dark mode"},
		{ID: 994, CommitID: "abc123", Path: "Makefile", Line: 68, Body: "no inline bash"},
	}
	parsed := []ParsedInlineReply{
		{CommentID: 991, Status: "wont_fix", Body: "Kept lockf; N=3 clones OOM on 32GB Mac."},
		{CommentID: 992, Status: "fixed", Body: "Removed Dark Mode check."},
	}
	replies := BuildReviewCommentReplies(inline, parsed, "")
	if len(replies) != 3 {
		t.Fatalf("len(replies) = %d, want 3", len(replies))
	}
	if replies[0].Body != "**Won't fix:** Kept lockf; N=3 clones OOM on 32GB Mac." {
		t.Fatalf("reply[0] = %q", replies[0].Body)
	}
	if replies[1].Body != "**Fixed:** Removed Dark Mode check." {
		t.Fatalf("reply[1] = %q", replies[1].Body)
	}
	if !strings.HasPrefix(replies[2].Body, "**Acknowledged:**") {
		t.Fatalf("reply[2] fallback = %q, want **Acknowledged:** prefix", replies[2].Body)
	}
}

func TestExtractCommentRepliesBlock(t *testing.T) {
	raw := "Updated Makefile and skill.\n\n```comment-replies\n" +
		`[{"comment_id":994,"status":"fixed","body":"Moved to scripts/check-demo.sh"}]` +
		"\n```"
	cleaned, parsed := ExtractCommentRepliesBlock(raw)
	if cleaned != "Updated Makefile and skill." {
		t.Fatalf("cleaned = %q", cleaned)
	}
	if len(parsed) != 1 || parsed[0].CommentID != 994 || parsed[0].Status != "fixed" {
		t.Fatalf("parsed = %+v", parsed)
	}
}

func TestForgejoReplyToReviewCommentsGroupsByCommit(t *testing.T) {
	var payloads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/sachin/polestr/pulls/44/reviews" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		payloads = append(payloads, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":101,"state":"COMMENT"}`))
	}))
	defer srv.Close()

	client, err := NewForgejoClient(ForgejoConfig{BaseURL: srv.URL, Token: "secret-token"})
	if err != nil {
		t.Fatal(err)
	}
	err = client.ReplyToReviewComments(context.Background(), "sachin/polestr", 44, []ReviewCommentReply{
		{CommentID: 991, CommitID: "sha1", Path: "SKILL.md", Line: 21, Body: "**Won't fix:** kept lockf"},
		{CommentID: 994, CommitID: "sha1", Path: "Makefile", Line: 68, Body: "**Fixed:** moved to script"},
		{CommentID: 999, CommitID: "sha2", Path: "AGENTS.md", OldLine: 10, Body: "**Acknowledged:** updated"},
	})
	if err != nil {
		t.Fatalf("ReplyToReviewComments: %v", err)
	}
	if len(payloads) != 2 {
		t.Fatalf("got %d review POSTs, want 2 (one per commit_id)", len(payloads))
	}
	if payloads[0]["commit_id"] != "sha1" || payloads[0]["event"] != "COMMENT" {
		t.Fatalf("payload[0] = %+v", payloads[0])
	}
	if cms, ok := payloads[0]["comments"].([]any); !ok || len(cms) != 2 {
		t.Fatalf("payload[0].comments = %+v, want 2", payloads[0]["comments"])
	}
	if payloads[1]["commit_id"] != "sha2" {
		t.Fatalf("payload[1] = %+v", payloads[1])
	}
}

func TestGitHubReplyToReviewComments(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":2001}`))
	}))
	defer srv.Close()

	client, err := NewGitHubClient(GitHubConfig{BaseURL: srv.URL, Token: "secret-token"})
	if err != nil {
		t.Fatal(err)
	}
	err = client.ReplyToReviewComments(context.Background(), "sachin/polestr", 44, []ReviewCommentReply{
		{CommentID: 991, Body: "**Won't fix:** kept lockf"},
		{CommentID: 994, Body: "**Fixed:** extracted script"},
	})
	if err != nil {
		t.Fatalf("ReplyToReviewComments: %v", err)
	}
	if len(paths) != 2 || paths[0] != "POST /repos/sachin/polestr/pulls/44/comments/991/replies" || paths[1] != "POST /repos/sachin/polestr/pulls/44/comments/994/replies" {
		t.Fatalf("paths = %v", paths)
	}
}
