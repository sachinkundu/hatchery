package linear

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	linearUploadsHost                   = "uploads.linear.app"
	maxUploadDownloadRedirects          = 5
	defaultUploadDownloadTimeout        = 60 * time.Second
	defaultUploadAuthInvalidateCooldown = 30 * time.Second
)

var (
	// ErrUploadTooLarge indicates a Linear upload exceeded the caller's maxBytes limit.
	ErrUploadTooLarge = errors.New("linear: upload exceeds byte limit")
	// ErrUploadUnauthorized indicates Linear rejected an upload download with HTTP 401.
	ErrUploadUnauthorized = errors.New("linear: upload download unauthorized")
)

// ValidateLinearUploadURL validates that rawURL is an HTTPS URL hosted strictly on
// uploads.linear.app (default/443 port only, no embedded userinfo, non-empty path).
func ValidateLinearUploadURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("linear: upload url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("linear: invalid upload url: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("linear: upload url must use https scheme (got %q)", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("linear: upload url must not contain userinfo")
	}
	if !strings.EqualFold(u.Hostname(), linearUploadsHost) {
		return nil, fmt.Errorf("linear: upload url host %q is not allowed (must be %s)", u.Hostname(), linearUploadsHost)
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, fmt.Errorf("linear: upload url port %q is not allowed", port)
	}
	if u.Path == "" || u.Path == "/" {
		return nil, errors.New("linear: upload url path is required")
	}
	return u, nil
}

// IsLinearUploadURL reports whether rawURL satisfies ValidateLinearUploadURL.
func IsLinearUploadURL(rawURL string) bool {
	_, err := ValidateLinearUploadURL(rawURL)
	return err == nil
}

// DownloadUpload fetches a private Linear-hosted file from https://uploads.linear.app/...
// using the client's authenticated actor=app TokenSource (with cooldown-bounded 401 token
// invalidation retry), strict HTTPS/same-host redirect checks to prevent SSRF and Bearer
// token leakage, early Content-Length checks, and a bounded per-file byte limit.
func (c *Client) DownloadUpload(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, error) {
	parsed, err := ValidateLinearUploadURL(rawURL)
	if err != nil {
		return nil, "", err
	}
	if maxBytes <= 0 {
		return nil, "", errors.New("linear: download maxBytes must be positive")
	}

	downloadClient := c.uploadDownloadHTTPClient()
	status, data, contentType, err := c.executeUploadDownload(ctx, downloadClient, parsed.String(), maxBytes)
	if err != nil {
		return nil, "", err
	}
	if status == http.StatusUnauthorized {
		if inv, ok := c.tokenSource.(InvalidatableTokenSource); ok && c.allowUploadAuthInvalidate() {
			inv.Invalidate()
			status, data, contentType, err = c.executeUploadDownload(ctx, downloadClient, parsed.String(), maxBytes)
			if err != nil {
				return nil, "", err
			}
		}
	}
	if status == http.StatusUnauthorized {
		return nil, "", fmt.Errorf("%w (HTTP 401)", ErrUploadUnauthorized)
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, "", fmt.Errorf("linear: upload download returned HTTP %d", status)
	}
	return data, contentType, nil
}

func (c *Client) allowUploadAuthInvalidate() bool {
	cooldown := c.uploadAuthInvalidateCooldown
	if cooldown <= 0 {
		cooldown = defaultUploadAuthInvalidateCooldown
	}
	now := time.Now()
	c.uploadAuthMu.Lock()
	defer c.uploadAuthMu.Unlock()
	if !c.lastUploadAuthInvalidate.IsZero() && now.Sub(c.lastUploadAuthInvalidate) < cooldown {
		return false
	}
	c.lastUploadAuthInvalidate = now
	return true
}

func (c *Client) uploadDownloadHTTPClient() *http.Client {
	base := c.httpClient
	if base == nil {
		base = &http.Client{Timeout: defaultUploadDownloadTimeout}
	}
	cloned := *base
	if cloned.Timeout == 0 {
		cloned.Timeout = defaultUploadDownloadTimeout
	}
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxUploadDownloadRedirects {
			return fmt.Errorf("linear: upload download exceeded %d redirects", maxUploadDownloadRedirects)
		}
		if _, err := ValidateLinearUploadURL(req.URL.String()); err != nil {
			return fmt.Errorf("linear: upload redirect rejected: %w", err)
		}
		return nil
	}
	return &cloned
}

func (c *Client) executeUploadDownload(
	ctx context.Context,
	client *http.Client,
	targetURL string,
	maxBytes int64,
) (int, []byte, string, error) {
	token, err := c.tokenSource.Token(ctx)
	if err != nil {
		return 0, nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, http.NoBody)
	if err != nil {
		return 0, nil, "", fmt.Errorf("linear: build upload download request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, "", fmt.Errorf("linear: upload download failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, nil, "", nil
	}
	if resp.ContentLength > maxBytes {
		return resp.StatusCode, nil, "", fmt.Errorf("%w (%d > %d bytes)", ErrUploadTooLarge, resp.ContentLength, maxBytes)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return resp.StatusCode, nil, "", fmt.Errorf("linear: read upload download body: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return resp.StatusCode, nil, "", fmt.Errorf("%w (%d byte limit)", ErrUploadTooLarge, maxBytes)
	}
	return resp.StatusCode, data, strings.TrimSpace(resp.Header.Get("Content-Type")), nil
}
