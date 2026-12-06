package linear

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultTokenURL is Linear's OAuth 2.0 token endpoint for client_credentials grants.
	DefaultTokenURL = "https://api.linear.app/oauth/token" //nolint:gosec // public OAuth token endpoint URL, not a secret
	// DefaultOAuthScope requests read and write access for the app actor.
	DefaultOAuthScope = "read,write"

	defaultTokenRefreshSkew = 5 * time.Minute
	maxTokenResponseBytes   = 64 * 1024
)

// TokenSource returns a valid Bearer access token for Linear API calls.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// InvalidatableTokenSource can discard a cached token (e.g. after a 401 response).
type InvalidatableTokenSource interface {
	TokenSource
	Invalidate()
}

// StaticTokenSource always returns a fixed token (useful for tests or static tokens).
type StaticTokenSource struct {
	AccessToken string
}

// Token returns the configured static access token.
func (s StaticTokenSource) Token(_ context.Context) (string, error) {
	tok := strings.TrimSpace(s.AccessToken)
	if tok == "" {
		return "", errors.New("linear: empty static access token")
	}
	return tok, nil
}

// OAuthAppConfig configures server-to-server authentication as a Linear OAuth Application
// (actor=app) using the client_credentials grant.
type OAuthAppConfig struct {
	ClientID     string
	ClientSecret string
	TokenURL     string
	Scope        string
	HTTPClient   *http.Client
	RefreshSkew  time.Duration
	Now          func() time.Time
}

// OAuthAppTokenSource mints and caches 30-day actor=app tokens via client_credentials.
type OAuthAppTokenSource struct {
	clientID     string
	clientSecret string
	tokenURL     string
	scope        string
	httpClient   *http.Client
	refreshSkew  time.Duration
	now          func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

// NewOAuthAppTokenSource creates a token source for a Linear OAuth Application.
func NewOAuthAppTokenSource(cfg OAuthAppConfig) (*OAuthAppTokenSource, error) {
	clientID := strings.TrimSpace(cfg.ClientID)
	clientSecret := strings.TrimSpace(cfg.ClientSecret)
	if clientID == "" || clientSecret == "" {
		return nil, errors.New("linear: oauth client_id and client_secret are required")
	}

	tokenURL := strings.TrimSpace(cfg.TokenURL)
	if tokenURL == "" {
		tokenURL = DefaultTokenURL
	}
	scope := strings.TrimSpace(cfg.Scope)
	if scope == "" {
		scope = DefaultOAuthScope
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	skew := cfg.RefreshSkew
	if skew <= 0 {
		skew = defaultTokenRefreshSkew
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &OAuthAppTokenSource{
		clientID:     clientID,
		clientSecret: clientSecret,
		tokenURL:     tokenURL,
		scope:        scope,
		httpClient:   httpClient,
		refreshSkew:  skew,
		now:          nowFn,
	}, nil
}

type oauthTokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
	Scope       string `json:"scope"`
	Error       string `json:"error"`
	ErrorDesc   string `json:"error_description"`
}

// Token returns a cached actor=app access token, requesting a new one when absent or near expiry.
func (s *OAuthAppTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.token != "" && s.now().Add(s.refreshSkew).Before(s.expiresAt) {
		return s.token, nil
	}

	tok, expiresAt, err := s.fetchToken(ctx)
	if err != nil {
		return "", err
	}
	s.token = tok
	s.expiresAt = expiresAt
	return tok, nil
}

// Invalidate clears any cached token so the next Token call fetches a fresh one.
func (s *OAuthAppTokenSource) Invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = ""
	s.expiresAt = time.Time{}
}

func (s *OAuthAppTokenSource) fetchToken(ctx context.Context) (string, time.Time, error) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {s.clientID},
		"client_secret": {s.clientSecret},
		"scope":         {s.scope},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("linear: build oauth token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("linear: request oauth token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("linear: read oauth token response: %w", err)
	}

	var parsed oauthTokenResponse
	if jsonErr := json.Unmarshal(body, &parsed); jsonErr != nil && resp.StatusCode == http.StatusOK {
		return "", time.Time{}, fmt.Errorf("linear: decode oauth token response: %w", jsonErr)
	}

	if resp.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(parsed.ErrorDesc)
		if detail == "" {
			detail = strings.TrimSpace(parsed.Error)
		}
		if detail == "" {
			detail = strings.TrimSpace(string(body))
		}
		return "", time.Time{}, fmt.Errorf("linear: oauth token endpoint returned %d: %s", resp.StatusCode, detail)
	}

	if strings.TrimSpace(parsed.AccessToken) == "" {
		return "", time.Time{}, errors.New("linear: oauth token response missing access_token")
	}

	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return parsed.AccessToken, s.now().Add(ttl), nil
}
