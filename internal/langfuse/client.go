package langfuse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hatchery/internal/trajectory"
)

const (
	// DefaultBaseURL is the local Langfuse v4 web endpoint on homedesktop.
	DefaultBaseURL = "http://127.0.0.1:8094"

	// IngestionVersion selects Langfuse v4 OTLP span ingestion semantics.
	IngestionVersion = "4"

	// Score names emitted by dev-flow stages.
	ScoreStageFirstPass      = "stage_first_pass"
	ScoreCIFirstPass         = "ci_first_pass"
	ScoreHumanPRRevisions    = "human_pr_revisions"
	ScoreToolErrorRate       = "tool_error_rate"
	ScoreCodeGraphCalls      = "codegraph_calls"
	ScoreFileReadCalls       = "file_read_calls"
	ScoreSearchCalls         = "search_calls"
	ScorePeakTurnInputTokens = "peak_turn_input_tokens" //nolint:gosec // Langfuse numeric score name, not a credential

	defaultHTTPTimeout = 10 * time.Second
	maxErrorBodyBytes  = 1024
)

// Config configures authentication and endpoint routing for Langfuse v4.
type Config struct {
	BaseURL    string
	PublicKey  string
	SecretKey  string
	HTTPClient *http.Client
}

// ScoreInput describes a numeric or categorical evaluation score posted to Langfuse.
type ScoreInput struct {
	ID            string  `json:"id,omitempty"`
	TraceID       string  `json:"traceId,omitempty"`
	ObservationID string  `json:"observationId,omitempty"`
	SessionID     string  `json:"sessionId,omitempty"`
	Name          string  `json:"name"`
	Value         float64 `json:"value"`
	DataType      string  `json:"dataType,omitempty"`
	Comment       string  `json:"comment,omitempty"`
}

type wireScorePayload struct {
	ID            string  `json:"id,omitempty"`
	TraceID       string  `json:"traceId,omitempty"`
	ObservationID string  `json:"observationId,omitempty"`
	SessionID     string  `json:"sessionId,omitempty"`
	Name          string  `json:"name"`
	Value         float64 `json:"value"`
	DataType      string  `json:"dataType,omitempty"`
	Comment       string  `json:"comment,omitempty"`
}

// Client posts evaluation scores and checks connectivity against Langfuse's public API.
type Client struct {
	baseURL    string
	authHeader string
	httpClient *http.Client
}

// ConfigFromEnv loads Langfuse credentials from environment variables or systemd
// CREDENTIALS_DIRECTORY ("langfuse-public-key", "langfuse-secret-key").
// It returns (_, false) when either key is absent.
func ConfigFromEnv() (Config, bool) {
	pub := loadSecret("LANGFUSE_PUBLIC_KEY", "langfuse-public-key")
	sec := loadSecret("LANGFUSE_SECRET_KEY", "langfuse-secret-key")
	if pub == "" || sec == "" {
		return Config{}, false
	}
	baseURL := firstNonEmpty(
		os.Getenv("HATCHERY_LANGFUSE_BASE_URL"),
		os.Getenv("LANGFUSE_BASE_URL"),
		os.Getenv("LANGFUSE_HOST"),
		DefaultBaseURL,
	)
	return Config{
		BaseURL:   baseURL,
		PublicKey: pub,
		SecretKey: sec,
	}, true
}

func loadSecret(envKey, credName string) string {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v
	}
	credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY"))
	if credDir == "" || credName == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(credDir, credName)) //nolint:gosec // fixed systemd credential filename under CREDENTIALS_DIRECTORY
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// BasicAuthHeader formats the HTTP Basic Authorization header for Langfuse public/secret keys.
func BasicAuthHeader(publicKey, secretKey string) string {
	creds := strings.TrimSpace(publicKey) + ":" + strings.TrimSpace(secretKey)
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(creds))
}

// OTLPTracesURL returns the full Langfuse OTLP HTTP traces ingestion endpoint URL.
func OTLPTracesURL(baseURL string) string {
	base := strings.TrimSpace(baseURL)
	if base == "" {
		base = DefaultBaseURL
	}
	base = strings.TrimRight(base, "/")
	switch {
	case strings.HasSuffix(base, "/api/public/otel/v1/traces"):
		return base
	case strings.HasSuffix(base, "/api/public/otel"):
		return base + "/v1/traces"
	default:
		return base + "/api/public/otel/v1/traces"
	}
}

// OTLPHeaders returns the HTTP headers required for direct Langfuse v4 OTLP trace ingestion.
func OTLPHeaders(publicKey, secretKey string) map[string]string {
	return map[string]string{
		"Authorization":                BasicAuthHeader(publicKey, secretKey),
		"x-langfuse-ingestion-version": IngestionVersion,
	}
}

// NewClient validates cfg and constructs a Langfuse REST client.
func NewClient(cfg Config) (*Client, error) {
	pub := strings.TrimSpace(cfg.PublicKey)
	sec := strings.TrimSpace(cfg.SecretKey)
	if pub == "" || sec == "" {
		return nil, errors.New("langfuse: public_key and secret_key are required")
	}
	rawBase := strings.TrimSpace(cfg.BaseURL)
	if rawBase == "" {
		rawBase = DefaultBaseURL
	}
	parsed, err := url.Parse(rawBase)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("langfuse: invalid base URL %q", cfg.BaseURL)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &Client{
		baseURL:    strings.TrimRight(rawBase, "/"),
		authHeader: BasicAuthHeader(pub, sec),
		httpClient: hc,
	}, nil
}

// PostScore sends an evaluation score to POST /api/public/scores.
func (c *Client) PostScore(ctx context.Context, in ScoreInput) error {
	if c == nil {
		return errors.New("langfuse: client is nil")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return errors.New("langfuse: score name is required")
	}
	traceID := strings.TrimSpace(in.TraceID)
	sessionID := strings.TrimSpace(in.SessionID)
	if traceID == "" && sessionID == "" {
		return errors.New("langfuse: score requires traceId or sessionId")
	}

	dataType := strings.TrimSpace(in.DataType)
	if dataType == "" {
		dataType = "NUMERIC"
	}
	payload := wireScorePayload{
		ID:       strings.TrimSpace(in.ID),
		Name:     name,
		Value:    in.Value,
		DataType: dataType,
		Comment:  trajectory.Sanitize(strings.TrimSpace(in.Comment)),
	}
	if traceID != "" {
		payload.TraceID = traceID
		payload.ObservationID = strings.TrimSpace(in.ObservationID)
	} else {
		payload.SessionID = sessionID
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("langfuse: marshal score: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/public/scores", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("langfuse: build score request: %w", err)
	}
	req.Header.Set("Authorization", c.authHeader)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("langfuse: post score %q: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("langfuse: post score %q returned HTTP %d: %s",
			name, resp.StatusCode, trajectory.Sanitize(strings.TrimSpace(string(respBytes))))
	}
	return nil
}

// HealthCheck verifies connectivity and credentials against GET /api/public/health.
func (c *Client) HealthCheck(ctx context.Context) error {
	if c == nil {
		return errors.New("langfuse: client is nil")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/public/health", http.NoBody)
	if err != nil {
		return fmt.Errorf("langfuse: build health request: %w", err)
	}
	req.Header.Set("Authorization", c.authHeader)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("langfuse: health check: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("langfuse: health check returned HTTP %d: %s",
			resp.StatusCode, trajectory.Sanitize(strings.TrimSpace(string(respBytes))))
	}
	return nil
}
