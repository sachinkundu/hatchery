package forge

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	githubAppJWTLeadTime      = 60 * time.Second
	githubAppJWTDuration      = 9 * time.Minute
	githubAppTokenRefreshLead = 5 * time.Minute
)

// TokenSource supplies a Bearer token for GitHub API and Git HTTPS operations.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

type staticTokenSource string

func (s staticTokenSource) Token(context.Context) (string, error) {
	return string(s), nil
}

// StaticTokenSource returns a TokenSource that always yields token.
func StaticTokenSource(token string) TokenSource {
	return staticTokenSource(strings.TrimSpace(token))
}

// GitHubAppConfig configures GitHub App installation token minting.
type GitHubAppConfig struct {
	AppID          string
	InstallationID string
	PrivateKeyPEM  []byte
	BaseURL        string
	HTTPClient     *http.Client
	Now            func() time.Time
}

// GitHubAppTokenSource signs RS256 App JWTs and caches short-lived installation
// access tokens (1-hour lifetime), refreshing automatically before expiry.
type GitHubAppTokenSource struct {
	appID          string
	installationID string
	privateKey     *rsa.PrivateKey
	baseURL        string
	httpClient     *http.Client
	now            func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

// NewGitHubAppTokenSource validates cfg, parses the RSA private key, and returns
// a thread-safe TokenSource for GitHub App installation tokens.
func NewGitHubAppTokenSource(cfg GitHubAppConfig) (*GitHubAppTokenSource, error) {
	appID := strings.TrimSpace(cfg.AppID)
	if appID == "" {
		return nil, errors.New("forge: github app_id is required")
	}
	instID := strings.TrimSpace(cfg.InstallationID)
	if instID == "" {
		return nil, errors.New("forge: github installation_id is required")
	}
	key, err := parseRSAPrivateKey(cfg.PrivateKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("forge: parse github app private key: %w", err)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultGitHubBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &GitHubAppTokenSource{
		appID:          appID,
		installationID: instID,
		privateKey:     key,
		baseURL:        baseURL,
		httpClient:     client,
		now:            nowFn,
	}, nil
}

// Token returns a cached installation access token or mints a fresh one.
func (s *GitHubAppTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if s.token != "" && now.Add(githubAppTokenRefreshLead).Before(s.expiresAt) {
		return s.token, nil
	}

	jwtToken, err := s.signJWT(now)
	if err != nil {
		return "", fmt.Errorf("forge: sign github app JWT: %w", err)
	}
	token, expiresAt, err := s.exchangeInstallationToken(ctx, jwtToken)
	if err != nil {
		return "", err
	}
	s.token = token
	s.expiresAt = expiresAt
	return s.token, nil
}

func (s *GitHubAppTokenSource) signJWT(now time.Time) (string, error) {
	headerJSON := `{"alg":"RS256","typ":"JWT"}`
	payloadBytes, err := json.Marshal(map[string]any{
		"iat": now.Add(-githubAppJWTLeadTime).Unix(),
		"exp": now.Add(githubAppJWTDuration).Unix(),
		"iss": s.appID,
	})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString([]byte(headerJSON)) + "." +
		base64.RawURLEncoding.EncodeToString(payloadBytes)

	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.privateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (s *GitHubAppTokenSource) exchangeInstallationToken(ctx context.Context, jwtToken string) (string, time.Time, error) {
	endpoint := fmt.Sprintf("%s/app/installations/%s/access_tokens", s.baseURL, s.installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, http.NoBody)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("forge: request github installation token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", time.Time{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", time.Time{}, fmt.Errorf("forge: github installation token HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("forge: decode github installation token: %w", err)
	}
	if strings.TrimSpace(out.Token) == "" {
		return "", time.Time{}, errors.New("forge: github installation token response missing token")
	}
	expiresAt := out.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = s.now().Add(time.Hour)
	}
	return strings.TrimSpace(out.Token), expiresAt, nil
}

func parseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return rsaKey, nil
}
