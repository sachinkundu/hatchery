//go:build linux

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
)

//nolint:gosec // systemd LoadCredential filenames, not secret values
const (
	credFileAgyOAuthToken        = "agy-oauth-token"
	credFileGeminiAPIKey         = "gemini-api-key"
	credFileMeliousAPIKey        = "melious-api-key"
	credFileExaAPIKey            = "exa-api-key"
	credFileMobbinOAuthToken     = "mobbin-oauth-token"
	credFileForgejoToken         = "forgejo-token"
	credFileForgejoUser          = "forgejo-user"
	credFileGitHubToken          = "github-token"
	credFileGitHubUser           = "github-user"
	credFileGitHubAppID          = "github-app-id"
	credFileGitHubInstallationID = "github-installation-id"
	credFileGitHubAppPrivateKey  = "github-app-private-key"
	defaultForgejoUser           = "x-access-token"
	defaultGitHubUser            = "x-access-token"

	mobbinOAuthCacheFile = "mobbin-oauth-cache.json"
	mobbinRefreshLeeway  = 5 * time.Minute
	mobbinRefreshTimeout = 15 * time.Second
	maxOAuthResponseSize = 1 << 20
)

var errCredential = errors.New("requested sandbox credential is not configured")

// mobbinTokenCache serializes host-side Supabase OAuth2 token refreshes so
// ephemeral Firecracker VMs never burn Mobbin's single-use refresh_token inside
// disposable tmpfs.
type mobbinTokenCache struct {
	mu         sync.Mutex
	cacheDir   func() string
	httpClient *http.Client
	now        func() time.Time
}

var defaultMobbinCache = &mobbinTokenCache{
	cacheDir:   func() string { return stateDir },
	httpClient: &http.Client{Timeout: mobbinRefreshTimeout},
	now:        time.Now,
}

type mobbinCacheRecord struct {
	SeedSHA256 string         `json:"seed_sha256"`
	UpdatedAt  time.Time      `json:"updated_at"`
	Bundle     map[string]any `json:"bundle"`
}

type mobbinTokenFields struct {
	accessToken  string
	refreshToken string
	expiry       time.Time
	hasExpiry    bool
	tokenURL     string
	clientID     string
	clientSecret string
}

type oauthRefreshResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	ExpiresAt    int64  `json:"expires_at"`
}

func (s *jobServer) credDir() string {
	if s.credentialsDir != "" {
		return s.credentialsDir
	}
	return os.Getenv("CREDENTIALS_DIRECTORY")
}

// loadCredentials reads the requested host systemd credentials from
// CREDENTIALS_DIRECTORY and returns the key/value pairs to inject into the
// ephemeral guest input disk. It returns errCredential when a requested
// credential is missing or empty.
func (s *jobServer) loadCredentials(names []string) (map[string]string, error) {
	if len(names) == 0 {
		return map[string]string{}, nil
	}
	dir := s.credDir()
	if dir == "" {
		return nil, fmt.Errorf("%w: CREDENTIALS_DIRECTORY is unset", errCredential)
	}
	secrets := make(map[string]string, len(names)*2)
	for _, name := range names {
		if err := loadCredentialProfile(dir, name, secrets); err != nil {
			return nil, err
		}
	}
	return secrets, nil
}

func loadMeliousCredentialProfile(dir string, dst map[string]string) error {
	key, err := readRequiredCredential(dir, credFileMeliousAPIKey)
	if err != nil {
		return err
	}
	dst["MELIOUS_API_KEY"] = key
	if exaKey, ok := readOptionalCredential(dir, credFileExaAPIKey); ok {
		dst["EXA_API_KEY"] = exaKey
	}
	return nil
}

func loadCredentialProfile(dir, name string, dst map[string]string) error {
	switch name {
	case microvm.CredentialAgy:
		token, err := readRequiredCredential(dir, credFileAgyOAuthToken)
		if err != nil {
			return err
		}
		dst["AGY_OAUTH_TOKEN"] = token
		if apiKey, ok := readOptionalCredential(dir, credFileGeminiAPIKey); ok {
			dst["GEMINI_API_KEY"] = apiKey
		}
		return nil
	case microvm.CredentialMelious:
		return loadMeliousCredentialProfile(dir, dst)
	case microvm.CredentialMobbin:
		raw, err := readRequiredCredential(dir, credFileMobbinOAuthToken)
		if err != nil {
			return err
		}
		guestPayload, err := defaultMobbinCache.resolve(raw)
		if err != nil {
			return err
		}
		dst["MOBBIN_OAUTH_TOKEN"] = guestPayload
		return nil
	case microvm.CredentialForgejo:
		token, err := readRequiredCredential(dir, credFileForgejoToken)
		if err != nil {
			return err
		}
		dst["FORGEJO_TOKEN"] = token
		user := defaultForgejoUser
		if customUser, ok := readOptionalCredential(dir, credFileForgejoUser); ok {
			user = customUser
		}
		dst["FORGEJO_USER"] = user
		dst["GIT_AUTHOR_NAME"] = "Hatchery"
		dst["GIT_AUTHOR_EMAIL"] = user + "@local"
		dst["GIT_COMMITTER_NAME"] = "Hatchery"
		dst["GIT_COMMITTER_EMAIL"] = user + "@local"
		return nil
	case microvm.CredentialGitHub:
		token, err := loadGitHubToken(dir)
		if err != nil {
			return err
		}
		dst["GIT_TOKEN"] = token
		user := defaultGitHubUser
		if customUser, ok := readOptionalCredential(dir, credFileGitHubUser); ok {
			user = customUser
		}
		dst["GIT_USER"] = user
		dst["GIT_AUTHOR_NAME"] = "Hatchery"
		dst["GIT_AUTHOR_EMAIL"] = "hatchery[bot]@users.noreply.github.com"
		dst["GIT_COMMITTER_NAME"] = "Hatchery"
		dst["GIT_COMMITTER_EMAIL"] = "hatchery[bot]@users.noreply.github.com"
		return nil
	default:
		return fmt.Errorf("%w: unknown profile %q", errCredential, name)
	}
}

func (c *mobbinTokenCache) resolve(raw string) (string, error) {
	seedBundle, ok := parseMobbinOAuthBundle(raw)
	if !ok {
		return raw, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	seedHash := sha256Hex(raw)
	cacheDir := c.effectiveCacheDir()
	active := seedBundle
	if cached, hit := readMobbinCache(cacheDir, seedHash); hit {
		active = cached
	}

	now := c.currentTime()
	fields := extractMobbinTokenFields(active)
	fresh := fields.accessToken != "" && fields.hasExpiry && fields.expiry.After(now.Add(mobbinRefreshLeeway))

	if !fresh && fields.refreshToken != "" && strings.HasPrefix(fields.tokenURL, "https://") {
		refreshed, err := c.refreshOAuthToken(fields)
		if err != nil {
			return "", fmt.Errorf("%w: refresh mobbin-oauth-token: %w", errCredential, err)
		}
		applyMobbinRefresh(active, refreshed, now)
		if err := writeMobbinCacheAtomic(cacheDir, mobbinCacheRecord{
			SeedSHA256: seedHash,
			UpdatedAt:  now.UTC(),
			Bundle:     active,
		}); err != nil {
			return "", fmt.Errorf("%w: save mobbin-oauth-cache: %w", errCredential, err)
		}
		fresh = true
	}

	guestBundle := cloneMobbinBundleForGuest(active, fresh)
	encoded, err := json.Marshal(guestBundle)
	if err != nil {
		return "", fmt.Errorf("%w: marshal mobbin-oauth-token: %w", errCredential, err)
	}
	return string(encoded), nil
}

func (c *mobbinTokenCache) effectiveCacheDir() string {
	if c.cacheDir != nil {
		if dir := c.cacheDir(); dir != "" {
			return dir
		}
	}
	return stateDir
}

func (c *mobbinTokenCache) effectiveHTTPClient() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return &http.Client{Timeout: mobbinRefreshTimeout}
}

func (c *mobbinTokenCache) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *mobbinTokenCache) refreshOAuthToken(fields mobbinTokenFields) (oauthRefreshResponse, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {fields.refreshToken},
	}
	if fields.clientID != "" {
		form.Set("client_id", fields.clientID)
	}
	if fields.clientSecret != "" {
		form.Set("client_secret", fields.clientSecret)
	}

	ctx, cancel := context.WithTimeout(context.Background(), mobbinRefreshTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fields.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return oauthRefreshResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.effectiveHTTPClient().Do(req)
	if err != nil {
		return oauthRefreshResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseSize))
	if err != nil {
		return oauthRefreshResponse{}, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errBody) == nil && strings.TrimSpace(errBody.Error) != "" {
			return oauthRefreshResponse{}, fmt.Errorf("token endpoint returned HTTP %d (%s)", resp.StatusCode, strings.TrimSpace(errBody.Error))
		}
		return oauthRefreshResponse{}, fmt.Errorf("token endpoint returned HTTP %d", resp.StatusCode)
	}

	var parsed oauthRefreshResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return oauthRefreshResponse{}, fmt.Errorf("decode token response: %w", err)
	}
	parsed.AccessToken = strings.TrimSpace(parsed.AccessToken)
	parsed.RefreshToken = strings.TrimSpace(parsed.RefreshToken)
	parsed.TokenType = strings.TrimSpace(parsed.TokenType)
	if parsed.AccessToken == "" {
		return oauthRefreshResponse{}, errors.New("token response missing access_token")
	}
	return parsed, nil
}

func parseMobbinOAuthBundle(raw string) (map[string]any, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return nil, false
	}
	var bundle map[string]any
	if err := json.Unmarshal([]byte(trimmed), &bundle); err != nil {
		return nil, false
	}
	tok, ok := bundle["token"].(map[string]any)
	if !ok {
		return nil, false
	}
	_, hasAccess := stringField(tok, "access_token")
	_, hasRefresh := stringField(tok, "refresh_token")
	_, hasExpiry := stringField(tok, "expiry")
	_, hasURL := stringField(bundle, "token_url")
	_, hasClient := stringField(bundle, "client_id")
	if !hasAccess && !hasRefresh && !hasExpiry && !hasURL && !hasClient {
		return nil, false
	}
	return bundle, true
}

func extractMobbinTokenFields(bundle map[string]any) mobbinTokenFields {
	tok, _ := bundle["token"].(map[string]any)
	var fields mobbinTokenFields
	fields.accessToken, _ = stringField(tok, "access_token")
	fields.refreshToken, _ = stringField(tok, "refresh_token")
	if expiryRaw, ok := stringField(tok, "expiry"); ok {
		if parsed, err := time.Parse(time.RFC3339Nano, expiryRaw); err == nil {
			fields.expiry = parsed
			fields.hasExpiry = true
		}
	}
	fields.tokenURL, _ = stringField(bundle, "token_url")
	fields.clientID, _ = stringField(bundle, "client_id")
	fields.clientSecret, _ = stringField(bundle, "client_secret")
	return fields
}

func applyMobbinRefresh(bundle map[string]any, refreshed oauthRefreshResponse, now time.Time) {
	tok, ok := bundle["token"].(map[string]any)
	if !ok {
		tok = make(map[string]any)
		bundle["token"] = tok
	}
	tok["access_token"] = refreshed.AccessToken
	if refreshed.RefreshToken != "" {
		tok["refresh_token"] = refreshed.RefreshToken
	}
	if refreshed.TokenType != "" {
		tok["token_type"] = refreshed.TokenType
	}
	var expiry time.Time
	switch {
	case refreshed.ExpiresIn > 0:
		expiry = now.Add(time.Duration(refreshed.ExpiresIn) * time.Second)
	case refreshed.ExpiresAt > 0:
		expiry = time.Unix(refreshed.ExpiresAt, 0)
	default:
		expiry = now.Add(time.Hour)
	}
	tok["expiry"] = expiry.UTC().Format(time.RFC3339)
}

func cloneMobbinBundleForGuest(bundle map[string]any, stripRefresh bool) map[string]any {
	guest := maps.Clone(bundle)
	if tok, ok := bundle["token"].(map[string]any); ok {
		guestTok := maps.Clone(tok)
		if stripRefresh {
			delete(guestTok, "refresh_token")
		}
		guest["token"] = guestTok
	}
	return guest
}

func readMobbinCache(cacheDir, seedSHA256 string) (map[string]any, bool) {
	cachePath := filepath.Join(cacheDir, mobbinOAuthCacheFile)
	data, err := os.ReadFile(cachePath) //nolint:gosec // fixed cache filename under runner stateDir
	if err != nil {
		return nil, false
	}
	var rec mobbinCacheRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, false
	}
	if rec.SeedSHA256 != seedSHA256 || rec.Bundle == nil {
		return nil, false
	}
	if _, ok := rec.Bundle["token"].(map[string]any); !ok {
		return nil, false
	}
	return rec.Bundle, true
}

func writeMobbinCacheAtomic(cacheDir string, rec mobbinCacheRecord) error {
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(cacheDir, ".mobbin-oauth-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(cacheDir, mobbinOAuthCacheFile)); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func stringField(m map[string]any, key string) (string, bool) {
	if m == nil {
		return "", false
	}
	raw, ok := m[key].(string)
	if !ok {
		return "", false
	}
	trimmed := strings.TrimSpace(raw)
	return trimmed, trimmed != ""
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func loadGitHubToken(dir string) (string, error) {
	appID, hasApp := readOptionalCredential(dir, credFileGitHubAppID)
	instID, hasInst := readOptionalCredential(dir, credFileGitHubInstallationID)
	privKey, hasKey := readOptionalCredential(dir, credFileGitHubAppPrivateKey)
	if hasApp || hasInst || hasKey {
		ts, err := forge.NewGitHubAppTokenSource(forge.GitHubAppConfig{
			AppID:          appID,
			InstallationID: instID,
			PrivateKeyPEM:  []byte(privKey),
			BaseURL:        strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_API_URL")),
		})
		if err != nil {
			return "", fmt.Errorf("%w: %w", errCredential, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		token, err := ts.Token(ctx)
		if err != nil {
			return "", fmt.Errorf("%w: mint github installation token: %w", errCredential, err)
		}
		return token, nil
	}
	return readRequiredCredential(dir, credFileGitHubToken)
}

func readRequiredCredential(dir, filename string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, filename)) //nolint:gosec // filename is a fixed constant under systemd CREDENTIALS_DIRECTORY
	if err != nil {
		return "", fmt.Errorf("%w: %s", errCredential, filename)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", fmt.Errorf("%w: %s is empty", errCredential, filename)
	}
	return value, nil
}

func readOptionalCredential(dir, filename string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(dir, filename)) //nolint:gosec // filename is a fixed constant under systemd CREDENTIALS_DIRECTORY
	if err != nil {
		return "", false
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", false
	}
	return value, true
}

// secretValuesForRedaction returns only actual secret token values (excluding
// non-secret metadata like FORGEJO_USER) for log and error redaction.
// JSON-encoded OAuth bundles (such as AGY_OAUTH_TOKEN and MOBBIN_OAUTH_TOKEN)
// also have nested/top-level access_token and refresh_token values extracted.
func secretValuesForRedaction(secrets map[string]string) []string {
	if len(secrets) == 0 {
		return nil
	}
	sensitive := make(map[string]string, 7)
	for _, key := range []string{
		"AGY_OAUTH_TOKEN",
		"GEMINI_API_KEY",
		"MELIOUS_API_KEY",
		"EXA_API_KEY",
		"MOBBIN_OAUTH_TOKEN",
		"FORGEJO_TOKEN",
		"GIT_TOKEN",
	} {
		if v := secrets[key]; v != "" {
			sensitive[key] = v
		}
	}
	return microvm.RedactValues(sensitive)
}
