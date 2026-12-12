package feedback

import (
	"context"
	"fmt"
	"strings"
	"unicode"
)

const (
	// WorkflowName is the Hatchet workflow registered for user feedback capture and triage.
	WorkflowName = "feedback-flow"

	// SourceTestFlight identifies Apple App Store Connect TestFlight feedback webhooks.
	SourceTestFlight = "testflight"
	// SourceWebhook identifies generic signed JSON feedback webhooks.
	SourceWebhook = "webhook"

	// KindScreenshot identifies a screenshot-annotated feedback submission.
	KindScreenshot = "screenshot"
	// KindCrash identifies a crash-report feedback submission.
	KindCrash = "crash"
	// KindReport identifies a general text/report feedback submission.
	KindReport = "report"

	// ActionTrigger dispatches a new feedback-flow run in Hatchet.
	ActionTrigger = "trigger_feedback_flow"
	// ActionPing acknowledges a source webhook connectivity ping without running a workflow.
	ActionPing = "ping"
	// ActionIgnore skips an unsupported or non-feedback source webhook event.
	ActionIgnore = "ignore"

	// AppleSignatureHeader carries Apple's HMAC-SHA256 webhook signature (hmacsha256=<hex>).
	AppleSignatureHeader = "X-Apple-Signature"
	// HatcherySignatureHeader carries Hatchery's generic webhook HMAC-SHA256 signature (sha256=<hex>).
	HatcherySignatureHeader = "X-Hatchery-Signature"

	// DefaultMaxScreenshots bounds how many screenshots are downloaded/decoded per submission.
	DefaultMaxScreenshots = 5
	// DefaultMaxScreenshotBytes bounds each downloaded/decoded screenshot asset to 15 MiB.
	DefaultMaxScreenshotBytes int64 = 15 << 20
	// DefaultMaxCrashLogBytes bounds extracted crash log text to 256 KiB.
	DefaultMaxCrashLogBytes = 256 << 10
)

// InlineScreenshot represents an inline or URL-referenced screenshot in a generic webhook payload.
type InlineScreenshot struct {
	Filename    string `json:"filename,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	DataBase64  string `json:"data_base64,omitempty"`
	URL         string `json:"url,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
}

// InlineSubmission carries an inline feedback report supplied directly in a generic webhook trigger.
type InlineSubmission struct {
	Kind        string             `json:"kind,omitempty"`
	SubmittedAt string             `json:"submitted_at,omitempty"`
	Comment     string             `json:"comment,omitempty"`
	AppVersion  string             `json:"app_version,omitempty"`
	BuildNumber string             `json:"build_number,omitempty"`
	DeviceModel string             `json:"device_model,omitempty"`
	OSVersion   string             `json:"os_version,omitempty"`
	Locale      string             `json:"locale,omitempty"`
	Timezone    string             `json:"timezone,omitempty"`
	TesterEmail string             `json:"tester_email,omitempty"`
	TesterName  string             `json:"tester_name,omitempty"`
	CrashLog    string             `json:"crash_log,omitempty"`
	Screenshots []InlineScreenshot `json:"screenshots,omitempty"`
	Metadata    map[string]string  `json:"metadata,omitempty"`
}

// TriggerPayload is the input dispatched to Hatchet when triggering feedback-flow.
type TriggerPayload struct {
	Project      string            `json:"project"`
	Source       string            `json:"source"`
	SubmissionID string            `json:"submission_id"`
	EventID      string            `json:"event_id,omitempty"`
	EventType    string            `json:"event_type,omitempty"`
	Kind         string            `json:"kind"`
	ReceivedAt   string            `json:"received_at,omitempty"`
	DryRun       bool              `json:"dry_run,omitempty"`
	Model        string            `json:"model,omitempty"`
	Inline       *InlineSubmission `json:"inline,omitempty"`
}

// ClassifiedWebhook describes how the HTTP webhook bridge should handle a verified feedback request.
type ClassifiedWebhook struct {
	Action  string
	Reason  string
	Trigger *TriggerPayload
}

// ScreenshotAsset holds a hydrated screenshot ready for Linear storage upload and vision triage.
type ScreenshotAsset struct {
	Filename       string `json:"filename"`
	ContentType    string `json:"content_type"`
	Width          int    `json:"width,omitempty"`
	Height         int    `json:"height,omitempty"`
	Data           []byte `json:"-"`
	LinearAssetURL string `json:"linear_asset_url,omitempty"`
}

// Submission is the normalized, source-agnostic user feedback record hydrated by a Source adapter.
type Submission struct {
	Source         string            `json:"source"`
	SubmissionID   string            `json:"submission_id"`
	Kind           string            `json:"kind"`
	SubmittedAt    string            `json:"submitted_at,omitempty"`
	Comment        string            `json:"comment,omitempty"`
	AppVersion     string            `json:"app_version,omitempty"`
	BuildNumber    string            `json:"build_number,omitempty"`
	BuildUploaded  string            `json:"build_uploaded_at,omitempty"`
	DeviceModel    string            `json:"device_model,omitempty"`
	OSVersion      string            `json:"os_version,omitempty"`
	Locale         string            `json:"locale,omitempty"`
	Timezone       string            `json:"timezone,omitempty"`
	ConnectionType string            `json:"connection_type,omitempty"`
	BatteryPct     *int              `json:"battery_percentage,omitempty"`
	AppUptimeMs    *int64            `json:"app_uptime_ms,omitempty"`
	DiskBytesLeft  *int64            `json:"disk_bytes_available,omitempty"`
	ScreenWidth    *int              `json:"screen_width,omitempty"`
	ScreenHeight   *int              `json:"screen_height,omitempty"`
	TesterEmail    string            `json:"tester_email,omitempty"`
	TesterName     string            `json:"tester_name,omitempty"`
	CrashLog       string            `json:"crash_log,omitempty"`
	Screenshots    []ScreenshotAsset `json:"screenshots,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

// Source hydrates a normalized Submission from a webhook TriggerPayload.
type Source interface {
	Name() string
	FetchSubmission(ctx context.Context, trig TriggerPayload) (Submission, error)
}

// DedupeMarker returns a deterministic HTML comment marker used in Linear issues and comments
// to guarantee idempotent at-most-once processing across webhook retries.
func DedupeMarker(source, submissionID string) string {
	cleanSource := sanitizeHTMLCommentToken(strings.ToLower(strings.TrimSpace(source)))
	cleanID := sanitizeHTMLCommentToken(strings.TrimSpace(submissionID))
	return fmt.Sprintf("<!-- hatchery:feedback:%s:%s -->", cleanSource, cleanID)
}

func sanitizeHTMLCommentToken(raw string) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case unicode.IsSpace(r) || unicode.IsControl(r) || r == '<' || r == '>':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	out := b.String()
	for strings.Contains(out, "--") {
		out = strings.ReplaceAll(out, "--", "_")
	}
	return out
}
