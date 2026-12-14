//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hatchery/internal/microvm"
)

func TestLoadCredentials(t *testing.T) {
	t.Run("no credentials requested", func(t *testing.T) {
		srv := &jobServer{}
		secrets, err := srv.loadCredentials(nil)
		if err != nil || len(secrets) != 0 {
			t.Fatalf("loadCredentials(nil) = (%v, %v), want (empty, nil)", secrets, err)
		}
	})

	t.Run("missing CREDENTIALS_DIRECTORY", func(t *testing.T) {
		t.Setenv("CREDENTIALS_DIRECTORY", "")
		srv := &jobServer{}
		if _, err := srv.loadCredentials([]string{microvm.CredentialAgy}); !errors.Is(err, errCredential) {
			t.Fatalf("err = %v, want errCredential", err)
		}
	})

	t.Run("loads agy, melious, and forgejo credentials", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, credFileAgyOAuthToken), []byte("oauth-secret-123\n"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileGeminiAPIKey), []byte("gem-key-456\n"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileMeliousAPIKey), []byte("sk-mel-secret-999\n"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileExaAPIKey), []byte("exa-key-secret-321\n"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileForgejoToken), []byte("forgejo-pat-789\n"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileForgejoUser), []byte("hatchery-bot\n"), 0600)

		srv := &jobServer{credentialsDir: dir}
		secrets, err := srv.loadCredentials([]string{microvm.CredentialAgy, microvm.CredentialMelious, microvm.CredentialForgejo})
		if err != nil {
			t.Fatalf("loadCredentials: %v", err)
		}
		if secrets["AGY_OAUTH_TOKEN"] != "oauth-secret-123" ||
			secrets["GEMINI_API_KEY"] != "gem-key-456" ||
			secrets["MELIOUS_API_KEY"] != "sk-mel-secret-999" ||
			secrets["EXA_API_KEY"] != "exa-key-secret-321" ||
			secrets["FORGEJO_TOKEN"] != "forgejo-pat-789" ||
			secrets["FORGEJO_USER"] != "hatchery-bot" {
			t.Fatalf("unexpected secrets map: %+v", secrets)
		}

		// Redaction list must include MELIOUS_API_KEY and EXA_API_KEY and exclude FORGEJO_USER.
		redact := secretValuesForRedaction(secrets)
		if len(redact) != 5 {
			t.Fatalf("secretValuesForRedaction len = %d (%v), want 5", len(redact), redact)
		}
		if !slices.Contains(redact, "sk-mel-secret-999") || !slices.Contains(redact, "exa-key-secret-321") {
			t.Fatalf("MELIOUS_API_KEY or EXA_API_KEY missing from redaction values: %v", redact)
		}
		if slices.Contains(redact, "hatchery-bot") {
			t.Fatal("FORGEJO_USER must not be included in redaction values")
		}
	})

	t.Run("melious succeeds without optional exa-api-key", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, credFileMeliousAPIKey), []byte("sk-mel-only\n"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileExaAPIKey), []byte("   \n"), 0600)

		srv := &jobServer{credentialsDir: dir}
		secrets, err := srv.loadCredentials([]string{microvm.CredentialMelious})
		if err != nil {
			t.Fatalf("loadCredentials: %v", err)
		}
		if secrets["MELIOUS_API_KEY"] != "sk-mel-only" {
			t.Fatalf("MELIOUS_API_KEY = %q, want sk-mel-only", secrets["MELIOUS_API_KEY"])
		}
		if _, exists := secrets["EXA_API_KEY"]; exists {
			t.Fatalf("blank exa-api-key should not populate EXA_API_KEY: %+v", secrets)
		}
	})

	t.Run("forgejo defaults user when forgejo-user missing or blank", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, credFileForgejoToken), []byte("forgejo-pat-only"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileForgejoUser), []byte("   \n"), 0600)

		t.Setenv("CREDENTIALS_DIRECTORY", dir)
		srv := &jobServer{}
		secrets, err := srv.loadCredentials([]string{microvm.CredentialForgejo})
		if err != nil {
			t.Fatalf("loadCredentials: %v", err)
		}
		if secrets["FORGEJO_USER"] != defaultForgejoUser {
			t.Fatalf("FORGEJO_USER = %q, want %q", secrets["FORGEJO_USER"], defaultForgejoUser)
		}
		if got := secretValuesForRedaction(nil); got != nil {
			t.Fatalf("secretValuesForRedaction(nil) = %v, want nil", got)
		}
	})

	t.Run("empty or missing required credential fails", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, credFileAgyOAuthToken), []byte("   \n"), 0600)

		srv := &jobServer{credentialsDir: dir}
		if _, err := srv.loadCredentials([]string{microvm.CredentialAgy}); !errors.Is(err, errCredential) {
			t.Fatalf("empty agy token err = %v, want errCredential", err)
		}
		if _, err := srv.loadCredentials([]string{microvm.CredentialForgejo}); !errors.Is(err, errCredential) {
			t.Fatalf("missing forgejo token err = %v, want errCredential", err)
		}
		if _, err := srv.loadCredentials([]string{microvm.CredentialMelious}); !errors.Is(err, errCredential) {
			t.Fatalf("missing melious api key err = %v, want errCredential", err)
		}
		_ = os.WriteFile(filepath.Join(dir, credFileMeliousAPIKey), []byte("   \n"), 0600)
		if _, err := srv.loadCredentials([]string{microvm.CredentialMelious}); !errors.Is(err, errCredential) {
			t.Fatalf("empty melious api key err = %v, want errCredential", err)
		}
		if _, err := srv.loadCredentials([]string{microvm.CredentialMobbin}); !errors.Is(err, errCredential) {
			t.Fatalf("missing mobbin oauth token err = %v, want errCredential", err)
		}
		_ = os.WriteFile(filepath.Join(dir, credFileMobbinOAuthToken), []byte("   \n"), 0600)
		if _, err := srv.loadCredentials([]string{microvm.CredentialMobbin}); !errors.Is(err, errCredential) {
			t.Fatalf("empty mobbin oauth token err = %v, want errCredential", err)
		}
		if _, err := srv.loadCredentials([]string{"unknown"}); !errors.Is(err, errCredential) {
			t.Fatalf("unknown profile err = %v, want errCredential", err)
		}
	})
}

func TestMobbinCredentialRefreshCacheAndRedaction(t *testing.T) {
	t.Run("raw bearer and simple access_token pass through and are redacted", func(t *testing.T) {
		origCache := defaultMobbinCache
		t.Cleanup(func() { defaultMobbinCache = origCache })
		cacheDir := t.TempDir()
		defaultMobbinCache = &mobbinTokenCache{
			cacheDir: func() string { return cacheDir },
			now:      func() time.Time { return time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC) },
		}

		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, credFileMobbinOAuthToken), []byte("raw-mobbin-bearer-123\n"), 0600)
		srv := &jobServer{credentialsDir: dir}
		secrets, err := srv.loadCredentials([]string{microvm.CredentialMobbin})
		if err != nil {
			t.Fatalf("loadCredentials raw bearer: %v", err)
		}
		if secrets["MOBBIN_OAUTH_TOKEN"] != "raw-mobbin-bearer-123" {
			t.Fatalf("MOBBIN_OAUTH_TOKEN = %q, want raw-mobbin-bearer-123", secrets["MOBBIN_OAUTH_TOKEN"])
		}
		redact := secretValuesForRedaction(secrets)
		if !slices.Contains(redact, "raw-mobbin-bearer-123") {
			t.Fatalf("redact = %v, missing raw bearer", redact)
		}

		simpleJSON := `{"access_token":"simple-mobbin-acc","refresh_token":"simple-mobbin-ref"}`
		_ = os.WriteFile(filepath.Join(dir, credFileMobbinOAuthToken), []byte(simpleJSON), 0600)
		secrets, err = srv.loadCredentials([]string{microvm.CredentialMobbin})
		if err != nil {
			t.Fatalf("loadCredentials simple json: %v", err)
		}
		if secrets["MOBBIN_OAUTH_TOKEN"] != simpleJSON {
			t.Fatalf("MOBBIN_OAUTH_TOKEN = %q, want %q", secrets["MOBBIN_OAUTH_TOKEN"], simpleJSON)
		}
		redact = secretValuesForRedaction(secrets)
		for _, want := range []string{simpleJSON, "simple-mobbin-acc", "simple-mobbin-ref"} {
			if !slices.Contains(redact, want) {
				t.Fatalf("redact = %v, missing %q", redact, want)
			}
		}
	})

	t.Run("fresh oauth bundle skips refresh and strips refresh_token for guest", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
		var hits atomic.Int32
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer ts.Close()

		cacheDir := t.TempDir()
		cache := &mobbinTokenCache{
			cacheDir:   func() string { return cacheDir },
			httpClient: ts.Client(),
			now:        func() time.Time { return now },
		}

		raw := `{"client_id":"mobbin-cid","account_key":"user1/mcp-oauth:mobbin:https://api.mobbin.com/mcp","token_url":"` + ts.URL + `","token":{"access_token":"fresh-access-1","refresh_token":"single-use-refresh-1","token_type":"Bearer","expiry":"2026-12-10T21:00:00Z"}}`
		guestPayload, err := cache.resolve(raw)
		if err != nil {
			t.Fatalf("resolve fresh bundle: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP refresh calls for fresh token, got %d", hits.Load())
		}
		if strings.Contains(guestPayload, "single-use-refresh-1") {
			t.Fatalf("guest payload leaked refresh_token: %s", guestPayload)
		}
		var parsed struct {
			ClientID   string `json:"client_id"`
			AccountKey string `json:"account_key"`
			Token      struct {
				AccessToken  string `json:"access_token"`
				RefreshToken string `json:"refresh_token"`
				Expiry       string `json:"expiry"`
			} `json:"token"`
		}
		if err := json.Unmarshal([]byte(guestPayload), &parsed); err != nil {
			t.Fatalf("unmarshal guestPayload: %v", err)
		}
		if parsed.ClientID != "mobbin-cid" || parsed.AccountKey != "user1/mcp-oauth:mobbin:https://api.mobbin.com/mcp" ||
			parsed.Token.AccessToken != "fresh-access-1" || parsed.Token.RefreshToken != "" {
			t.Fatalf("unexpected guest payload: %+v", parsed)
		}
	})

	t.Run("rotates single-use refresh token, persists 0600 cache, reuses cache, and invalidates on seed change", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		var gotRefreshTokens []string
		var gotClientIDs []string
		var gotGrantTypes []string
		refreshRound := 0

		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			refreshRound++
			round := refreshRound
			gotGrantTypes = append(gotGrantTypes, r.FormValue("grant_type"))
			gotClientIDs = append(gotClientIDs, r.FormValue("client_id"))
			gotRefreshTokens = append(gotRefreshTokens, r.FormValue("refresh_token"))
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			switch round {
			case 1:
				_, _ = w.Write([]byte(`{"access_token":"rotated-access-1","refresh_token":"rotated-refresh-2","token_type":"Bearer","expires_in":3600}`))
			case 2:
				_, _ = w.Write([]byte(`{"access_token":"rotated-access-2","refresh_token":"rotated-refresh-3","token_type":"Bearer","expires_in":3600}`))
			default:
				_, _ = w.Write([]byte(`{"access_token":"reseeded-access-3","refresh_token":"reseeded-refresh-4","token_type":"Bearer","expires_in":3600}`))
			}
		}))
		defer ts.Close()

		cacheDir := t.TempDir()
		cache := &mobbinTokenCache{
			cacheDir:   func() string { return cacheDir },
			httpClient: ts.Client(),
			now:        func() time.Time { return now },
		}

		// Seed token expires in 3 minutes (within 5m leeway -> triggers refresh 1).
		seed1 := `{"client_id":"cid-1","token_url":"` + ts.URL + `","token":{"access_token":"stale-access-0","refresh_token":"seed-refresh-1","expiry":"2026-12-10T20:03:00Z"}}`
		guest1, err := cache.resolve(seed1)
		if err != nil {
			t.Fatalf("resolve 1: %v", err)
		}
		if !strings.Contains(guest1, "rotated-access-1") || strings.Contains(guest1, "rotated-refresh-2") || strings.Contains(guest1, "seed-refresh-1") {
			t.Fatalf("unexpected guest1 payload: %s", guest1)
		}

		// Verify 0600 cache file on disk preserves rotated-refresh-2.
		cachePath := filepath.Join(cacheDir, mobbinOAuthCacheFile)
		info, err := os.Stat(cachePath)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("cache file stat = (%v, %v), want 0600", info, err)
		}
		cacheBytes, err := os.ReadFile(cachePath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(cacheBytes), "rotated-refresh-2") {
			t.Fatalf("cache file missing rotated refresh_token: %s", cacheBytes)
		}

		// Second call 10 minutes later hits cache with ZERO additional HTTP calls.
		now = now.Add(10 * time.Minute)
		guest2, err := cache.resolve(seed1)
		if err != nil {
			t.Fatalf("resolve 2 (cached): %v", err)
		}
		if !strings.Contains(guest2, "rotated-access-1") || strings.Contains(guest2, "rotated-refresh-2") {
			t.Fatalf("unexpected cached guest2 payload: %s", guest2)
		}
		if refreshRound != 1 {
			t.Fatalf("refreshRound = %d after cache hit, want 1", refreshRound)
		}

		// Advance clock to 56 minutes after round 1 (4m remaining -> within 5m leeway).
		// Must refresh using rotated-refresh-2 from cache, NOT seed-refresh-1!
		now = time.Date(2026, 12, 10, 20, 56, 0, 0, time.UTC)
		guest3, err := cache.resolve(seed1)
		if err != nil {
			t.Fatalf("resolve 3 (rotated refresh): %v", err)
		}
		if !strings.Contains(guest3, "rotated-access-2") || strings.Contains(guest3, "rotated-refresh-3") {
			t.Fatalf("unexpected guest3 payload: %s", guest3)
		}

		// Re-seeding with a new raw credential invalidates the old cache (seed_sha256 mismatch).
		seed2 := `{"client_id":"cid-1","token_url":"` + ts.URL + `","token":{"access_token":"old-seed2","refresh_token":"new-seed-refresh","expiry":"2026-12-10T20:00:00Z"}}`
		guest4, err := cache.resolve(seed2)
		if err != nil {
			t.Fatalf("resolve 4 (reseeded): %v", err)
		}
		if !strings.Contains(guest4, "reseeded-access-3") || strings.Contains(guest4, "reseeded-refresh-4") {
			t.Fatalf("unexpected guest4 payload: %s", guest4)
		}

		wantRefreshes := []string{"seed-refresh-1", "rotated-refresh-2", "new-seed-refresh"}
		if !slices.Equal(gotRefreshTokens, wantRefreshes) {
			t.Fatalf("refresh tokens sent = %v, want %v", gotRefreshTokens, wantRefreshes)
		}
		if !slices.Equal(gotGrantTypes, []string{"refresh_token", "refresh_token", "refresh_token"}) {
			t.Fatalf("grant types = %v", gotGrantTypes)
		}
		if !slices.Equal(gotClientIDs, []string{"cid-1", "cid-1", "cid-1"}) {
			t.Fatalf("client IDs = %v", gotClientIDs)
		}
	})

	t.Run("refresh failure returns errCredential and non-HTTPS token_url is never contacted", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
		failSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		}))
		defer failSrv.Close()

		cache := &mobbinTokenCache{
			cacheDir:   func() string { return t.TempDir() },
			httpClient: failSrv.Client(),
			now:        func() time.Time { return now },
		}
		expired := `{"client_id":"cid","token_url":"` + failSrv.URL + `","token":{"access_token":"old","refresh_token":"burned-ref","expiry":"2026-12-10T19:00:00Z"}}`
		_, err := cache.resolve(expired)
		if !errors.Is(err, errCredential) || !strings.Contains(err.Error(), "refresh mobbin-oauth-token") {
			t.Fatalf("err = %v, want errCredential wrapping refresh mobbin-oauth-token", err)
		}

		// Invalid JSON / missing access_token from token endpoint also fails with errCredential.
		badBodySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"token_type":"Bearer"}`))
		}))
		defer badBodySrv.Close()
		cache.httpClient = badBodySrv.Client()
		expiredBad := `{"client_id":"cid","token_url":"` + badBodySrv.URL + `","token":{"access_token":"old","refresh_token":"ref","expiry":"2026-12-10T19:00:00Z"}}`
		if _, err := cache.resolve(expiredBad); !errors.Is(err, errCredential) {
			t.Fatalf("missing access_token err = %v, want errCredential", err)
		}

		// Plain HTTP (non-HTTPS) token_url must never be called.
		var httpHits atomic.Int32
		plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			httpHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer plainSrv.Close()
		cache.httpClient = plainSrv.Client()
		nonHTTPS := `{"client_id":"cid","token_url":"` + plainSrv.URL + `","token":{"access_token":"old","refresh_token":"ref","expiry":"2026-12-10T19:00:00Z"}}`
		if _, err := cache.resolve(nonHTTPS); err != nil {
			t.Fatalf("non-HTTPS bundle unexpectedly errored: %v", err)
		}
		if httpHits.Load() != 0 {
			t.Fatalf("non-HTTPS token_url was contacted %d times, want 0", httpHits.Load())
		}
	})

	t.Run("concurrent resolves serialize single refresh safely", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
		var hits atomic.Int32
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"concurrent-access","refresh_token":"concurrent-refresh","expires_in":3600}`))
		}))
		defer ts.Close()

		cacheDir := t.TempDir()
		cache := &mobbinTokenCache{
			cacheDir:   func() string { return cacheDir },
			httpClient: ts.Client(),
			now:        func() time.Time { return now },
		}
		raw := `{"client_id":"cid","token_url":"` + ts.URL + `","token":{"access_token":"old","refresh_token":"ref","expiry":"2026-12-10T19:00:00Z"}}`

		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Go(func() {
				out, err := cache.resolve(raw)
				if err != nil {
					errs <- err
					return
				}
				if !strings.Contains(out, "concurrent-access") || strings.Contains(out, "concurrent-refresh") {
					errs <- errors.New("unexpected output: " + out)
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent resolve error: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected exactly 1 refresh across concurrent callers, got %d", hits.Load())
		}
	})
}
