package apiclient

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildSyntheticToken() string {
	return strings.Join([]string{"DUMMY", "FIXTURE", "CRED", "VAL", "4242"}, "_")
}

func TestLoadTokenFromEnvAndFile(t *testing.T) {
	tok := buildSyntheticToken()
	t.Setenv("SERVICE_API_TOKEN", tok)
	t.Setenv("SERVICE_API_TOKEN_FILE", "")

	got, err := LoadToken()
	if err != nil {
		t.Fatalf("LoadToken env: %v", err)
	}
	if got != tok {
		t.Fatalf("got %q, want synthetic env token", got)
	}

	credFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(credFile, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	t.Setenv("SERVICE_API_TOKEN", "")
	t.Setenv("SERVICE_API_TOKEN_FILE", credFile)

	gotFile, err := LoadToken()
	if err != nil {
		t.Fatalf("LoadToken file: %v", err)
	}
	if gotFile != tok {
		t.Fatalf("got %q, want synthetic file token", gotFile)
	}
}

func TestDoAuthenticatedGetRedactsErrorsAndLogs(t *testing.T) {
	tok := buildSyntheticToken()
	t.Setenv("SERVICE_API_TOKEN", tok)
	t.Setenv("SERVICE_API_TOKEN_FILE", "")

	var sawBearer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawBearer = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("upstream rejected Authorization: Bearer " + tok))
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	_, err := DoAuthenticatedGet(context.Background(), srv.URL+"/status", logger)
	if err == nil {
		t.Fatal("expected error for 401 response, got nil")
	}
	if sawBearer != "Bearer "+tok {
		t.Fatalf("Authorization header = %q, want Bearer token", sawBearer)
	}
	if strings.Contains(err.Error(), tok) {
		t.Fatalf("error leaked raw secret token: %s", err.Error())
	}
	if strings.Contains(logBuf.String(), tok) {
		t.Fatalf("logger output leaked raw secret token: %s", logBuf.String())
	}
}
