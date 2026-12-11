package deploy_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func syncMobbinScriptPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("sync-mobbin-oauth.sh")
	if err != nil {
		t.Fatalf("resolve sync-mobbin-oauth.sh: %v", err)
	}
	return path
}

func cleanLoopbackEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		switch strings.ToLower(k) {
		case "http_proxy", "https_proxy", "all_proxy", "no_proxy":
			continue
		}
		env = append(env, entry)
	}
	return append(env, "NO_PROXY=127.0.0.1,localhost")
}

func httpGetText(ctx context.Context, client *http.Client, targetURL string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(body), nil
}

func assertFaviconNoContent(ctx context.Context, t *testing.T, client *http.Client, authURL string) {
	t.Helper()
	parsedAuth, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse Authorize URL %q: %v", authURL, err)
	}
	redirectRaw := parsedAuth.Query().Get("redirect_uri")
	if redirectRaw == "" {
		t.Fatalf("Authorize URL missing redirect_uri: %q", authURL)
	}
	faviconURL, err := url.Parse(redirectRaw)
	if err != nil {
		t.Fatalf("parse redirect_uri %q: %v", redirectRaw, err)
	}
	faviconURL.Path = "/favicon.ico"
	faviconURL.RawQuery = ""
	favStatus, _, err := httpGetText(ctx, client, faviconURL.String())
	if err != nil {
		t.Fatalf("GET /favicon.ico: %v", err)
	}
	if favStatus != http.StatusNoContent {
		t.Errorf("GET /favicon.ico status = %d, want 204", favStatus)
	}
}

func TestSyncMobbinOAuthPKCEFlow(t *testing.T) {
	const (
		fixtureClientID     = "fixture-client-id"
		fixtureAuthCode     = "mock-code"
		fixtureAccessToken  = "fixture-access-token"
		fixtureRefreshToken = "fixture-refresh-token"
	)

	var (
		mu                    sync.Mutex
		registeredRedirectURI string
		capturedChallenge     string
		capturedVerifier      string
		dcrCalled             atomic.Bool
		authorizeCalled       atomic.Bool
		tokenCalled           atomic.Bool
	)

	var baseURL string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/.well-known/oauth-protected-resource/mcp":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              baseURL + "/mcp",
				"authorization_servers": []string{baseURL + "/auth/v1/"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/auth/v1/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 baseURL + "/auth/v1",
				"authorization_endpoint": baseURL + "/oauth/authorize",
				"token_endpoint":         baseURL + "/oauth/token",
				"registration_endpoint":  baseURL + "/oauth/register",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/oauth/register":
			dcrCalled.Store(true)
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				t.Errorf("DCR Content-Type = %q, want application/json", r.Header.Get("Content-Type"))
			}
			var body struct {
				ClientName              string   `json:"client_name"`
				RedirectURIs            []string `json:"redirect_uris"`
				GrantTypes              []string `json:"grant_types"`
				ResponseTypes           []string `json:"response_types"`
				TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode DCR body: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if body.ClientName != "Hatchery Runner" {
				t.Errorf("DCR client_name = %q, want %q", body.ClientName, "Hatchery Runner")
			}
			if len(body.RedirectURIs) != 1 || !strings.HasPrefix(body.RedirectURIs[0], "http://127.0.0.1:") || !strings.HasSuffix(body.RedirectURIs[0], "/callback") {
				t.Errorf("DCR redirect_uris = %v, want single loopback /callback URI", body.RedirectURIs)
			}
			if !slices.Contains(body.GrantTypes, "authorization_code") || !slices.Contains(body.GrantTypes, "refresh_token") {
				t.Errorf("DCR grant_types = %v, want authorization_code and refresh_token", body.GrantTypes)
			}
			if !slices.Contains(body.ResponseTypes, "code") {
				t.Errorf("DCR response_types = %v, want code", body.ResponseTypes)
			}
			if body.TokenEndpointAuthMethod != "none" {
				t.Errorf("DCR token_endpoint_auth_method = %q, want none", body.TokenEndpointAuthMethod)
			}

			mu.Lock()
			if len(body.RedirectURIs) > 0 {
				registeredRedirectURI = body.RedirectURIs[0]
			}
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id": fixtureClientID,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/oauth/authorize":
			authorizeCalled.Store(true)
			q := r.URL.Query()
			if q.Get("response_type") != "code" {
				t.Errorf("authorize response_type = %q, want code", q.Get("response_type"))
			}
			if q.Get("client_id") != fixtureClientID {
				t.Errorf("authorize client_id = %q, want %q", q.Get("client_id"), fixtureClientID)
			}
			if q.Get("code_challenge_method") != "S256" {
				t.Errorf("authorize code_challenge_method = %q, want S256", q.Get("code_challenge_method"))
			}
			if q.Get("scope") != "openid offline_access" {
				t.Errorf("authorize scope = %q, want %q", q.Get("scope"), "openid offline_access")
			}
			challenge := q.Get("code_challenge")
			if challenge == "" {
				t.Error("authorize code_challenge is empty")
			}
			state := q.Get("state")
			if state == "" {
				t.Error("authorize state is empty")
			}
			redirectURI := q.Get("redirect_uri")

			mu.Lock()
			wantRedirect := registeredRedirectURI
			capturedChallenge = challenge
			mu.Unlock()
			if redirectURI != wantRedirect {
				t.Errorf("authorize redirect_uri = %q, want %q", redirectURI, wantRedirect)
			}

			cbURL, err := url.Parse(redirectURI)
			if err != nil {
				t.Errorf("parse redirect_uri %q: %v", redirectURI, err)
				http.Error(w, "bad redirect_uri", http.StatusBadRequest)
				return
			}
			cbQ := cbURL.Query()
			cbQ.Set("code", fixtureAuthCode)
			cbQ.Set("state", state)
			cbURL.RawQuery = cbQ.Encode()
			http.Redirect(w, r, cbURL.String(), http.StatusFound)

		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			tokenCalled.Store(true)
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse token form: %v", err)
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			if got := r.Form.Get("grant_type"); got != "authorization_code" {
				t.Errorf("token grant_type = %q, want authorization_code", got)
			}
			if got := r.Form.Get("client_id"); got != fixtureClientID {
				t.Errorf("token client_id = %q, want %q", got, fixtureClientID)
			}
			if got := r.Form.Get("code"); got != fixtureAuthCode {
				t.Errorf("token code = %q, want %q", got, fixtureAuthCode)
			}
			verifier := r.Form.Get("code_verifier")
			if verifier == "" {
				t.Error("token code_verifier is empty")
			}
			sum := sha256.Sum256([]byte(verifier))
			gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])

			mu.Lock()
			wantRedirect := registeredRedirectURI
			wantChallenge := capturedChallenge
			capturedVerifier = verifier
			mu.Unlock()

			if got := r.Form.Get("redirect_uri"); got != wantRedirect {
				t.Errorf("token redirect_uri = %q, want %q", got, wantRedirect)
			}
			if gotChallenge != wantChallenge {
				t.Errorf("PKCE challenge mismatch: sha256(verifier)=%q, authorize=%q", gotChallenge, wantChallenge)
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  fixtureAccessToken,
				"refresh_token": fixtureRefreshToken,
				"token_type":    "bearer",
				"expires_in":    3600,
			})

		default:
			t.Errorf("unexpected mock request: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	baseURL = "http://" + srv.Listener.Addr().String()
	srv.Start()
	defer srv.Close()

	outPath := filepath.Join(t.TempDir(), "bundle.json")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		ctx,
		syncMobbinScriptPath(t),
		"--protected-resource-url", srv.URL+"/.well-known/oauth-protected-resource/mcp",
		"--allow-loopback-http-for-tests",
		"--no-open",
		"--timeout", "15",
		"--dry-run-out", outPath,
	)
	cmd.Env = cleanLoopbackEnv()

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start script: %v", err)
	}

	var stdoutBuf bytes.Buffer
	client := &http.Client{Timeout: 10 * time.Second}
	sawAuthURL := false

	scanner := bufio.NewScanner(stdoutPipe)
	for scanner.Scan() {
		line := scanner.Text()
		stdoutBuf.WriteString(line)
		stdoutBuf.WriteByte('\n')
		authURL, ok := strings.CutPrefix(line, "Authorize URL: ")
		if !ok {
			continue
		}
		sawAuthURL = true
		assertFaviconNoContent(ctx, t, client, authURL)

		status, body, getErr := httpGetText(ctx, client, authURL)
		if getErr != nil {
			t.Fatalf("GET Authorize URL: %v", getErr)
		}
		if status != http.StatusOK {
			t.Errorf("callback status = %d, want 200 (body=%q)", status, body)
		}
		if !strings.Contains(body, "Hatchery Runner Mobbin OAuth authorized.") {
			t.Errorf("callback HTML missing confirmation message: %q", body)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read script stdout: %v", err)
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("sync-mobbin-oauth.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdoutBuf.String(), stderrBuf.String())
	}

	if !sawAuthURL || !dcrCalled.Load() || !authorizeCalled.Load() || !tokenCalled.Load() {
		t.Fatalf("expected all PKCE stages to run (authURL=%v dcr=%v authorize=%v token=%v)",
			sawAuthURL, dcrCalled.Load(), authorizeCalled.Load(), tokenCalled.Load())
	}

	info, err := os.Stat(outPath)
	if err != nil {
		t.Fatalf("stat output bundle: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("output bundle mode = %04o, want 0600", perm)
	}

	rawBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read output bundle: %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(rawBytes, &rawMap); err != nil {
		t.Fatalf("unmarshal bundle map: %v", err)
	}
	if _, hasSecret := rawMap["client_secret"]; hasSecret {
		t.Errorf("public client bundle must omit client_secret when DCR did not return one")
	}

	var bundle struct {
		ClientID   string `json:"client_id"`
		TokenURL   string `json:"token_url"`
		AuthStyle  int    `json:"auth_style"`
		AccountKey string `json:"account_key"`
		Token      struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			TokenType    string `json:"token_type"`
			ExpiresIn    int    `json:"expires_in"`
			Expiry       string `json:"expiry"`
		} `json:"token"`
	}
	if err := json.Unmarshal(rawBytes, &bundle); err != nil {
		t.Fatalf("unmarshal bundle struct: %v", err)
	}
	if bundle.ClientID != fixtureClientID {
		t.Errorf("bundle.client_id = %q, want %q", bundle.ClientID, fixtureClientID)
	}
	if bundle.TokenURL != srv.URL+"/oauth/token" {
		t.Errorf("bundle.token_url = %q, want %q", bundle.TokenURL, srv.URL+"/oauth/token")
	}
	if bundle.AuthStyle != 1 {
		t.Errorf("bundle.auth_style = %d, want 1", bundle.AuthStyle)
	}
	if bundle.AccountKey != "hatchery-runner/mcp-oauth:mobbin:https://api.mobbin.com/mcp" {
		t.Errorf("bundle.account_key = %q, want dedicated hatchery-runner account_key", bundle.AccountKey)
	}
	if bundle.Token.AccessToken != fixtureAccessToken {
		t.Errorf("bundle.token.access_token = %q, want %q", bundle.Token.AccessToken, fixtureAccessToken)
	}
	if bundle.Token.RefreshToken != fixtureRefreshToken {
		t.Errorf("bundle.token.refresh_token = %q, want %q", bundle.Token.RefreshToken, fixtureRefreshToken)
	}
	if bundle.Token.TokenType != "bearer" {
		t.Errorf("bundle.token.token_type = %q, want bearer", bundle.Token.TokenType)
	}
	if bundle.Token.ExpiresIn != 3600 {
		t.Errorf("bundle.token.expires_in = %d, want 3600", bundle.Token.ExpiresIn)
	}
	expiry, err := time.Parse(time.RFC3339, bundle.Token.Expiry)
	if err != nil {
		t.Fatalf("bundle.token.expiry %q is not valid RFC3339: %v", bundle.Token.Expiry, err)
	}
	if !expiry.After(time.Now().UTC().Add(50 * time.Minute)) {
		t.Errorf("bundle.token.expiry = %v, expected ~1h in the future", expiry)
	}

	combinedOutput := stdoutBuf.String() + "\n" + stderrBuf.String()
	mu.Lock()
	verifier := capturedVerifier
	mu.Unlock()
	for _, secret := range []string{fixtureAccessToken, fixtureRefreshToken, verifier} {
		if secret != "" && strings.Contains(combinedOutput, secret) {
			t.Errorf("script stdout/stderr leaked secret value %q", secret)
		}
	}
}

func TestSyncMobbinOAuthRejectsNonHTTPSWithoutTestFlag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("script must fail closed before requesting non-HTTPS protected-resource-url")
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer srv.Close()

	outPath := filepath.Join(t.TempDir(), "bundle.json")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		ctx,
		syncMobbinScriptPath(t),
		"--protected-resource-url", srv.URL+"/.well-known/oauth-protected-resource/mcp",
		"--no-open",
		"--dry-run-out", outPath,
	)
	cmd.Env = cleanLoopbackEnv()
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit for non-HTTPS URL without test flag; output:\n%s", string(out))
	}
	if !strings.Contains(string(out), "https://") {
		t.Errorf("expected https:// error message, got:\n%s", string(out))
	}
	if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
		t.Errorf("expected no output bundle on failure, stat err = %v", statErr)
	}
}

func TestSyncMobbinOAuthRejectsStateMismatch(t *testing.T) {
	var tokenCalled atomic.Bool
	var baseURL string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/.well-known/oauth-protected-resource/mcp":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authorization_servers": []string{baseURL + "/auth/v1"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/auth/v1/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authorization_endpoint": baseURL + "/oauth/authorize",
				"token_endpoint":         baseURL + "/oauth/token",
				"registration_endpoint":  baseURL + "/oauth/register",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/oauth/register":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "fixture-client-id"})

		case r.Method == http.MethodGet && r.URL.Path == "/oauth/authorize":
			cbURL, err := url.Parse(r.URL.Query().Get("redirect_uri"))
			if err != nil {
				http.Error(w, "bad redirect_uri", http.StatusBadRequest)
				return
			}
			cbQ := cbURL.Query()
			cbQ.Set("code", "mock-code")
			cbQ.Set("state", "wrong-state")
			cbURL.RawQuery = cbQ.Encode()
			http.Redirect(w, r, cbURL.String(), http.StatusFound)

		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			tokenCalled.Store(true)
			http.Error(w, "token endpoint must not be called on state mismatch", http.StatusInternalServerError)

		default:
			http.NotFound(w, r)
		}
	}))
	baseURL = "http://" + srv.Listener.Addr().String()
	srv.Start()
	defer srv.Close()

	outPath := filepath.Join(t.TempDir(), "bundle.json")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		ctx,
		syncMobbinScriptPath(t),
		"--protected-resource-url", srv.URL+"/.well-known/oauth-protected-resource/mcp",
		"--allow-loopback-http-for-tests",
		"--no-open",
		"--timeout", "15",
		"--dry-run-out", outPath,
	)
	cmd.Env = cleanLoopbackEnv()

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start script: %v", err)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	sawAuthURL := false
	scanner := bufio.NewScanner(stdoutPipe)
	for scanner.Scan() {
		authURL, ok := strings.CutPrefix(scanner.Text(), "Authorize URL: ")
		if !ok {
			continue
		}
		sawAuthURL = true
		status, _, getErr := httpGetText(ctx, client, authURL)
		if getErr != nil {
			t.Fatalf("GET Authorize URL: %v", getErr)
		}
		if status != http.StatusBadRequest {
			t.Errorf("state mismatch callback status = %d, want 400", status)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read script stdout: %v", err)
	}

	if err := cmd.Wait(); err == nil {
		t.Fatalf("expected non-zero exit on OAuth state mismatch; stderr:\n%s", stderrBuf.String())
	}
	if !sawAuthURL {
		t.Fatal("never observed Authorize URL on stdout")
	}
	if !strings.Contains(strings.ToLower(stderrBuf.String()), "state") {
		t.Errorf("expected state mismatch message on stderr, got:\n%s", stderrBuf.String())
	}
	if tokenCalled.Load() {
		t.Error("token endpoint was called despite state mismatch")
	}
	if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
		t.Errorf("expected no output bundle on state mismatch, stat err = %v", statErr)
	}
}
