package linear

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStaticTokenSource(t *testing.T) {
	tok, err := (StaticTokenSource{AccessToken: " tok-123 "}).Token(context.Background())
	if err != nil || tok != "tok-123" {
		t.Fatalf("got (%q, %v), want (tok-123, nil)", tok, err)
	}
	if _, err := (StaticTokenSource{}).Token(context.Background()); err == nil {
		t.Fatal("expected error for empty static token")
	}
}

func TestOAuthAppTokenSource_Validation(t *testing.T) {
	if _, err := NewOAuthAppTokenSource(OAuthAppConfig{}); err == nil {
		t.Fatal("expected error when credentials are missing")
	}
	if _, err := NewOAuthAppTokenSource(OAuthAppConfig{ClientID: "id"}); err == nil {
		t.Fatal("expected error when client_secret is missing")
	}
}

func TestOAuthAppTokenSource_CacheRefreshAndInvalidate(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		if got := r.Form.Get("grant_type"); got != "client_credentials" {
			t.Errorf("grant_type = %q, want client_credentials", got)
		}
		if got := r.Form.Get("client_id"); got != "cid" {
			t.Errorf("client_id = %q, want cid", got)
		}
		if got := r.Form.Get("client_secret"); got != "csec" {
			t.Errorf("client_secret = %q, want csec", got)
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok-` + strconv.Itoa(int(n)) + `","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	ts, err := NewOAuthAppTokenSource(OAuthAppConfig{
		ClientID:     "cid",
		ClientSecret: "csec",
		TokenURL:     srv.URL,
		HTTPClient:   srv.Client(),
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOAuthAppTokenSource: %v", err)
	}

	tok1, err := ts.Token(context.Background())
	if err != nil || tok1 != "tok-1" {
		t.Fatalf("first Token() = (%q, %v), want (tok-1, nil)", tok1, err)
	}

	// Cached hit within TTL.
	now = now.Add(30 * time.Minute)
	tokCached, err := ts.Token(context.Background())
	if err != nil || tokCached != "tok-1" {
		t.Fatalf("cached Token() = (%q, %v), want (tok-1, nil)", tokCached, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call, got %d", calls.Load())
	}

	// Within refresh skew window -> refreshes.
	now = now.Add(26 * time.Minute)
	tok2, err := ts.Token(context.Background())
	if err != nil || tok2 != "tok-2" {
		t.Fatalf("refreshed Token() = (%q, %v), want (tok-2, nil)", tok2, err)
	}

	// Explicit invalidation -> fetches again.
	ts.Invalidate()
	tok3, err := ts.Token(context.Background())
	if err != nil || tok3 != "tok-3" {
		t.Fatalf("invalidated Token() = (%q, %v), want (tok-3, nil)", tok3, err)
	}
}

func TestOAuthAppTokenSource_Errors(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantSubstr string
	}{
		{
			name:       "oauth error_description",
			status:     http.StatusUnauthorized,
			body:       `{"error":"invalid_client","error_description":"bad client secret"}`,
			wantSubstr: "bad client secret",
		},
		{
			name:       "oauth error fallback",
			status:     http.StatusBadRequest,
			body:       `{"error":"invalid_scope"}`,
			wantSubstr: "invalid_scope",
		},
		{
			name:       "plain text error",
			status:     http.StatusInternalServerError,
			body:       "upstream down",
			wantSubstr: "upstream down",
		},
		{
			name:       "missing access token",
			status:     http.StatusOK,
			body:       `{"token_type":"Bearer"}`,
			wantSubstr: "missing access_token",
		},
		{
			name:       "invalid json on 200",
			status:     http.StatusOK,
			body:       `not-json`,
			wantSubstr: "decode oauth token response",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			ts, err := NewOAuthAppTokenSource(OAuthAppConfig{
				ClientID:     "cid",
				ClientSecret: "csec",
				TokenURL:     srv.URL,
				HTTPClient:   srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewOAuthAppTokenSource: %v", err)
			}
			_, err = ts.Token(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantSubstr)
			}
		})
	}
}
