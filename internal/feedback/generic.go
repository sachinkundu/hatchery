package feedback

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

// VerifyGenericWebhookSignature verifies Hatchery's X-Hatchery-Signature HMAC-SHA256 header
// (sha256=<hex> or hmacsha256=<hex>) in constant time.
func VerifyGenericWebhookSignature(body []byte, sigHeader string, secret []byte) bool {
	return verifyHMACSHA256(body, sigHeader, secret)
}

type genericWebhookPayload struct {
	Action       string             `json:"action,omitempty"`
	SubmissionID string             `json:"submission_id,omitempty"`
	EventID      string             `json:"event_id,omitempty"`
	EventType    string             `json:"event_type,omitempty"`
	Kind         string             `json:"kind,omitempty"`
	SubmittedAt  string             `json:"submitted_at,omitempty"`
	Comment      string             `json:"comment,omitempty"`
	AppVersion   string             `json:"app_version,omitempty"`
	BuildNumber  string             `json:"build_number,omitempty"`
	DeviceModel  string             `json:"device_model,omitempty"`
	OSVersion    string             `json:"os_version,omitempty"`
	Locale       string             `json:"locale,omitempty"`
	Timezone     string             `json:"timezone,omitempty"`
	TesterEmail  string             `json:"tester_email,omitempty"`
	TesterName   string             `json:"tester_name,omitempty"`
	CrashLog     string             `json:"crash_log,omitempty"`
	Screenshots  []InlineScreenshot `json:"screenshots,omitempty"`
	Metadata     map[string]string  `json:"metadata,omitempty"`
	DryRun       bool               `json:"dry_run,omitempty"`
	Model        string             `json:"model,omitempty"`
}

// ParseGenericWebhook classifies and parses a generic signed feedback webhook JSON body.
func ParseGenericWebhook(project string, body []byte, now time.Time) (ClassifiedWebhook, error) {
	var parsed genericWebhookPayload
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ClassifiedWebhook{}, fmt.Errorf("feedback: decode generic webhook: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(parsed.Action), ActionPing) {
		return ClassifiedWebhook{
			Action: ActionPing,
			Reason: "generic webhook ping",
		}, nil
	}
	subID := strings.TrimSpace(parsed.SubmissionID)
	if subID == "" {
		return ClassifiedWebhook{}, errors.New("feedback: generic webhook missing submission_id")
	}
	if now.IsZero() {
		now = time.Now()
	}
	receivedAt := now.UTC().Format(time.RFC3339)

	kind := strings.ToLower(strings.TrimSpace(parsed.Kind))
	if kind == "" {
		kind = KindReport
	}
	submittedAt := strings.TrimSpace(parsed.SubmittedAt)
	if submittedAt == "" {
		submittedAt = receivedAt
	}
	eventType := strings.TrimSpace(parsed.EventType)
	if eventType == "" {
		eventType = "generic_feedback_" + kind
	}

	inline := &InlineSubmission{
		Kind:        kind,
		SubmittedAt: submittedAt,
		Comment:     parsed.Comment,
		AppVersion:  strings.TrimSpace(parsed.AppVersion),
		BuildNumber: strings.TrimSpace(parsed.BuildNumber),
		DeviceModel: strings.TrimSpace(parsed.DeviceModel),
		OSVersion:   strings.TrimSpace(parsed.OSVersion),
		Locale:      strings.TrimSpace(parsed.Locale),
		Timezone:    strings.TrimSpace(parsed.Timezone),
		TesterEmail: strings.TrimSpace(parsed.TesterEmail),
		TesterName:  strings.TrimSpace(parsed.TesterName),
		CrashLog:    parsed.CrashLog,
		Screenshots: slices.Clone(parsed.Screenshots),
		Metadata:    maps.Clone(parsed.Metadata),
	}

	return ClassifiedWebhook{
		Action: ActionTrigger,
		Reason: "generic feedback submission",
		Trigger: &TriggerPayload{
			Project:      strings.TrimSpace(project),
			Source:       SourceWebhook,
			SubmissionID: subID,
			EventID:      strings.TrimSpace(parsed.EventID),
			EventType:    eventType,
			Kind:         kind,
			ReceivedAt:   receivedAt,
			DryRun:       parsed.DryRun,
			Model:        strings.TrimSpace(parsed.Model),
			Inline:       inline,
		},
	}, nil
}

// GenericWebhookSource hydrates feedback Submissions from inline generic webhook TriggerPayloads.
type GenericWebhookSource struct {
	httpClient         *http.Client
	maxScreenshots     int
	maxScreenshotBytes int64
}

// NewGenericWebhookSource returns a Source adapter for generic signed JSON webhooks.
func NewGenericWebhookSource(httpClient *http.Client) *GenericWebhookSource {
	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	return &GenericWebhookSource{
		httpClient:         client,
		maxScreenshots:     DefaultMaxScreenshots,
		maxScreenshotBytes: DefaultMaxScreenshotBytes,
	}
}

// Name returns SourceWebhook ("webhook").
func (s *GenericWebhookSource) Name() string {
	return SourceWebhook
}

// FetchSubmission hydrates a Submission from trig.Inline, decoding base64 screenshots or
// downloading http(s) screenshot URLs bounded to 5 screenshots of at most 15 MiB each.
func (s *GenericWebhookSource) FetchSubmission(ctx context.Context, trig TriggerPayload) (Submission, error) {
	subID := strings.TrimSpace(trig.SubmissionID)
	if subID == "" {
		return Submission{}, errors.New("feedback: generic webhook submission_id is required")
	}
	if trig.Inline == nil {
		return Submission{}, errors.New("feedback: generic webhook trigger missing inline submission")
	}
	in := trig.Inline
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = strings.ToLower(strings.TrimSpace(trig.Kind))
	}
	if kind == "" {
		kind = KindReport
	}
	submittedAt := strings.TrimSpace(in.SubmittedAt)
	if submittedAt == "" {
		submittedAt = strings.TrimSpace(trig.ReceivedAt)
	}

	shots, err := s.hydrateInlineScreenshots(ctx, in.Screenshots)
	if err != nil {
		return Submission{}, err
	}

	return Submission{
		Source:       SourceWebhook,
		SubmissionID: subID,
		Kind:         kind,
		SubmittedAt:  submittedAt,
		Comment:      in.Comment,
		AppVersion:   strings.TrimSpace(in.AppVersion),
		BuildNumber:  strings.TrimSpace(in.BuildNumber),
		DeviceModel:  strings.TrimSpace(in.DeviceModel),
		OSVersion:    strings.TrimSpace(in.OSVersion),
		Locale:       strings.TrimSpace(in.Locale),
		Timezone:     strings.TrimSpace(in.Timezone),
		TesterEmail:  strings.TrimSpace(in.TesterEmail),
		TesterName:   strings.TrimSpace(in.TesterName),
		CrashLog:     truncateUTF8Bytes(in.CrashLog, DefaultMaxCrashLogBytes),
		Screenshots:  shots,
		Metadata:     maps.Clone(in.Metadata),
	}, nil
}

func (s *GenericWebhookSource) hydrateInlineScreenshots(
	ctx context.Context,
	items []InlineScreenshot,
) ([]ScreenshotAsset, error) {
	if len(items) == 0 {
		return nil, nil
	}
	limit := min(len(items), s.maxScreenshots)
	out := make([]ScreenshotAsset, 0, limit)
	for i := range limit {
		asset, err := s.hydrateSingleInlineScreenshot(ctx, items[i], i)
		if err != nil {
			return nil, err
		}
		out = append(out, asset)
	}
	return out, nil
}

func (s *GenericWebhookSource) hydrateSingleInlineScreenshot(
	ctx context.Context,
	item InlineScreenshot,
	index int,
) (ScreenshotAsset, error) {
	var (
		data     []byte
		headerCT string
		nameHint = item.Filename
	)

	switch {
	case strings.TrimSpace(item.DataBase64) != "":
		decoded, dataURICT, err := decodeInlineBase64Screenshot(item.DataBase64, s.maxScreenshotBytes)
		if err != nil {
			return ScreenshotAsset{}, err
		}
		data = decoded
		headerCT = dataURICT
	case strings.TrimSpace(item.URL) != "":
		dlData, dlCT, urlPath, err := downloadScreenshotURL(ctx, s.httpClient, item.URL, s.maxScreenshotBytes)
		if err != nil {
			return ScreenshotAsset{}, err
		}
		data = dlData
		headerCT = dlCT
		if strings.TrimSpace(nameHint) == "" {
			nameHint = urlPath
		}
	default:
		return ScreenshotAsset{}, fmt.Errorf("feedback: inline screenshot %d missing data_base64 and url", index+1)
	}

	contentType, ext := inferImageContentTypeAndExt(item.ContentType, headerCT, nameHint, data)
	filename := sanitizeScreenshotFilename(item.Filename, index, ext)
	return ScreenshotAsset{
		Filename:    filename,
		ContentType: contentType,
		Width:       item.Width,
		Height:      item.Height,
		Data:        data,
	}, nil
}

func decodeInlineBase64Screenshot(raw string, maxBytes int64) ([]byte, string, error) {
	trimmed := strings.TrimSpace(raw)
	var dataURIMediaType string
	if strings.HasPrefix(strings.ToLower(trimmed), "data:") {
		meta, payload, ok := strings.Cut(trimmed[len("data:"):], ",")
		if !ok {
			return nil, "", errors.New("feedback: invalid data URI in inline screenshot")
		}
		parts := strings.Split(meta, ";")
		if len(parts) > 0 {
			dataURIMediaType = strings.TrimSpace(parts[0])
		}
		trimmed = payload
	}
	compact := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		default:
			return r
		}
	}, trimmed)
	if int64(base64.StdEncoding.DecodedLen(len(compact))) > maxBytes+4 {
		return nil, "", fmt.Errorf("feedback: decoded screenshot exceeds max size of %d bytes", maxBytes)
	}
	decoded, err := base64.StdEncoding.DecodeString(compact)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(compact)
		if err != nil {
			return nil, "", fmt.Errorf("feedback: decode base64 screenshot: %w", err)
		}
	}
	if int64(len(decoded)) > maxBytes {
		return nil, "", fmt.Errorf("feedback: decoded screenshot exceeds max size of %d bytes", maxBytes)
	}
	return decoded, dataURIMediaType, nil
}
