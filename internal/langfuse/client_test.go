package langfuse

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigFromEnvAndHelpers(t *testing.T) {
	t.Setenv("LANGFUSE_PUBLIC_KEY", "")
	t.Setenv("LANGFUSE_SECRET_KEY", "")
	t.Setenv("HATCHERY_LANGFUSE_BASE_URL", "")
	t.Setenv("LANGFUSE_BASE_URL", "")
	t.Setenv("LANGFUSE_HOST", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")

	if _, ok := ConfigFromEnv(); ok {
		t.Fatal("expected ConfigFromEnv() = false when unset")
	}

	credDir := t.TempDir()
	pk := "pk-lf-" + "unitPub001"
	sk := "sk-lf-" + "unitSec001"
	if err := os.WriteFile(filepath.Join(credDir, "langfuse-public-key"), []byte(pk+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "langfuse-secret-key"), []byte(sk+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", credDir)

	cfg, ok := ConfigFromEnv()
	if !ok {
		t.Fatal("expected ConfigFromEnv() = true from CREDENTIALS_DIRECTORY")
	}
	if cfg.PublicKey != pk || cfg.SecretKey != sk || cfg.BaseURL != DefaultBaseURL {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}

	if got := OTLPTracesURL(""); got != DefaultBaseURL+"/api/public/otel/v1/traces" {
		t.Fatalf("OTLPTracesURL empty = %q", got)
	}
	if got := OTLPTracesURL("http://127.0.0.1:8094/api/public/otel/"); got != "http://127.0.0.1:8094/api/public/otel/v1/traces" {
		t.Fatalf("OTLPTracesURL /otel = %q", got)
	}
	if got := OTLPTracesURL("http://127.0.0.1:8094/api/public/otel/v1/traces"); got != "http://127.0.0.1:8094/api/public/otel/v1/traces" {
		t.Fatalf("OTLPTracesURL idempotent = %q", got)
	}

	hdrs := OTLPHeaders(pk, sk)
	if hdrs["x-langfuse-ingestion-version"] != "4" || !strings.HasPrefix(hdrs["Authorization"], "Basic ") {
		t.Fatalf("unexpected OTLPHeaders: %+v", hdrs)
	}
}

func TestClientPostScoreAndHealthCheck(t *testing.T) {
	pk := "pk-lf-" + "srvPub"
	sk := "sk-lf-" + "srvSec"
	wantAuth := BasicAuthHeader(pk, sk)

	var recorded []map[string]any
	statusToReturn := http.StatusCreated
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		switch r.URL.Path {
		case "/api/public/scores":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			recorded = append(recorded, body)
			w.WriteHeader(statusToReturn)
			_, _ = w.Write([]byte(`{"id":"score-1"}`))
		case "/api/public/health":
			w.WriteHeader(statusToReturn)
			_, _ = w.Write([]byte(`{"status":"OK"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		BaseURL:   srv.URL,
		PublicKey: pk,
		SecretKey: sk,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	statusToReturn = http.StatusOK
	if err := client.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}

	statusToReturn = http.StatusCreated
	// Trace-scoped score omits sessionId on wire so Langfuse Zod union succeeds.
	leakedTok := "ghp_" + strings.Repeat("z8x7", 6)
	err = client.PostScore(context.Background(), ScoreInput{
		TraceID:   "trace-abc",
		SessionID: "sess-xyz",
		Name:      ScoreStageFirstPass,
		Value:     1.0,
		Comment:   "approved cycle 1 with " + leakedTok,
	})
	if err != nil {
		t.Fatalf("PostScore trace-scoped: %v", err)
	}
	if len(recorded) != 1 {
		t.Fatalf("recorded = %d, want 1", len(recorded))
	}
	if recorded[0]["traceId"] != "trace-abc" {
		t.Fatalf("traceId = %v, want trace-abc", recorded[0]["traceId"])
	}
	if _, hasSession := recorded[0]["sessionId"]; hasSession {
		t.Fatalf("expected sessionId omitted when traceId is present: %+v", recorded[0])
	}
	if strings.Contains(recorded[0]["comment"].(string), leakedTok) {
		t.Fatalf("expected comment sanitized, got %q", recorded[0]["comment"])
	}

	// Session-scoped score when TraceID is empty.
	err = client.PostScore(context.Background(), ScoreInput{
		SessionID: "sess-xyz",
		Name:      ScoreCIFirstPass,
		Value:     0.0,
	})
	if err != nil {
		t.Fatalf("PostScore session-scoped: %v", err)
	}
	if recorded[1]["sessionId"] != "sess-xyz" {
		t.Fatalf("sessionId = %v, want sess-xyz", recorded[1]["sessionId"])
	}

	// Validation & HTTP error branches
	statusToReturn = http.StatusInternalServerError
	if err := client.PostScore(context.Background(), ScoreInput{TraceID: "t1", Name: "x", Value: 1}); err == nil {
		t.Fatal("expected HTTP 500 error from PostScore")
	}
	if err := client.HealthCheck(context.Background()); err == nil {
		t.Fatal("expected HTTP 500 error from HealthCheck")
	}
	if err := client.PostScore(context.Background(), ScoreInput{Name: "x"}); err == nil {
		t.Fatal("expected missing traceId/sessionId error")
	}
	if err := client.PostScore(context.Background(), ScoreInput{TraceID: "t1"}); err == nil {
		t.Fatal("expected missing score name error")
	}
	var nilClient *Client
	if err := nilClient.PostScore(context.Background(), ScoreInput{TraceID: "t1", Name: "x"}); err == nil {
		t.Fatal("expected nil client error")
	}
	if err := nilClient.HealthCheck(context.Background()); err == nil {
		t.Fatal("expected nil client health error")
	}
	if _, err := NewClient(Config{}); err == nil {
		t.Fatal("expected missing credentials error")
	}
	if _, err := NewClient(Config{PublicKey: pk, SecretKey: sk, BaseURL: "://bad"}); err == nil {
		t.Fatal("expected invalid base URL error")
	}
}
