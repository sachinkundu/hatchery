package feedback

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const notificationRequestTimeout = 10 * time.Second

// NotificationPayload is sent to a project's optional notify_webhook_url after triage concludes.
type NotificationPayload struct {
	Project      string `json:"project"`
	Source       string `json:"source"`
	SubmissionID string `json:"submission_id"`
	Disposition  string `json:"disposition"`
	IssueID      string `json:"issue_id,omitempty"`
	IssueURL     string `json:"issue_url,omitempty"`
	Title        string `json:"title,omitempty"`
	Severity     string `json:"severity,omitempty"`
	AppVersion   string `json:"app_version,omitempty"`
	BuildNumber  string `json:"build_number,omitempty"`
}

// PostWebhookNotification posts payload as JSON to webhookURL with a 10s timeout.
// When webhookURL is empty, PostWebhookNotification is a no-op.
func PostWebhookNotification(
	ctx context.Context,
	httpClient *http.Client,
	webhookURL string,
	payload NotificationPayload,
) error {
	if strings.TrimSpace(webhookURL) == "" {
		return nil
	}
	parsedURL, err := validateHTTPURL(webhookURL)
	if err != nil {
		return fmt.Errorf("feedback: invalid notify webhook url: %w", err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("feedback: marshal notification payload: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, notificationRequestTimeout)
	defer cancel()

	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: notificationRequestTimeout}
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, parsedURL.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("feedback: build notification request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "hatchery-feedback/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("feedback: post notification webhook: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		snippet := strings.TrimSpace(string(respBody))
		if snippet == "" {
			return fmt.Errorf("feedback: notification webhook returned HTTP %d", resp.StatusCode)
		}
		return fmt.Errorf("feedback: notification webhook returned HTTP %d: %s", resp.StatusCode, snippet)
	}
	return nil
}
