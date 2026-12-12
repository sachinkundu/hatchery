package feedback

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGenericWebhookSignatureAndParser(t *testing.T) {
	t.Parallel()

	secret := []byte("generic-webhook-secret")
	pingBody := []byte(`{"action":"ping"}`)
	if !VerifyGenericWebhookSignature(pingBody, computeHMACHeader("sha256=", pingBody, secret), secret) {
		t.Fatal("expected sha256= signature to verify")
	}
	if !VerifyGenericWebhookSignature(pingBody, computeHMACHeader("hmacsha256=", pingBody, secret), secret) {
		t.Fatal("expected hmacsha256= signature to verify")
	}
	if VerifyGenericWebhookSignature(pingBody, "sha256=deadbeef", secret) {
		t.Fatal("expected bad generic signature to fail")
	}

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	pingRes, err := ParseGenericWebhook("polestr", pingBody, now)
	if err != nil {
		t.Fatalf("ParseGenericWebhook ping failed: %v", err)
	}
	if pingRes.Action != ActionPing {
		t.Fatalf("got %+v, want ActionPing", pingRes)
	}

	subBody := []byte(`{
		"submission_id": "gen-42",
		"comment": "Dark mode contrast issue on settings screen",
		"app_version": "2.4.0",
		"build_number": "412",
		"device_model": "Pixel 9",
		"os_version": "Android 16",
		"locale": "fi-FI",
		"timezone": "Europe/Helsinki",
		"tester_email": "user@example.com",
		"tester_name": "Matti Meikalainen",
		"metadata": {"channel": "email"},
		"screenshots": [
			{"filename": "settings.png", "data_base64": "` + base64.StdEncoding.EncodeToString(samplePNGBytes()) + `"}
		]
	}`)

	classified, err := ParseGenericWebhook("polestr", subBody, now)
	if err != nil {
		t.Fatalf("ParseGenericWebhook submission failed: %v", err)
	}
	if classified.Action != ActionTrigger || classified.Trigger == nil || classified.Trigger.Inline == nil {
		t.Fatalf("expected ActionTrigger with Inline populated, got %+v", classified)
	}
	if classified.Trigger.Kind != KindReport {
		t.Fatalf("Kind = %q, want default %q", classified.Trigger.Kind, KindReport)
	}
	if classified.Trigger.SubmissionID != "gen-42" || classified.Trigger.Inline.Metadata["channel"] != "email" {
		t.Fatalf("unexpected TriggerPayload: %+v", *classified.Trigger)
	}

	if _, err := ParseGenericWebhook("polestr", []byte(`{"comment":"no id"}`), now); err == nil {
		t.Fatal("expected error when submission_id is missing")
	}
	if _, err := ParseGenericWebhook("polestr", []byte(`{invalid`), now); err == nil {
		t.Fatal("expected error on invalid JSON")
	}
}

func TestGenericWebhookSourceHydrationAndBounds(t *testing.T) {
	t.Parallel()

	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.webp":
			_, _ = w.Write(sampleWEBPBytes())
		case "/huge.png":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strings.Repeat("x", 1024)))
		case "/fail.png":
			http.Error(w, "boom", http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mediaSrv.Close()

	src := NewGenericWebhookSource(mediaSrv.Client())
	if src.Name() != SourceWebhook {
		t.Fatalf("Name() = %q, want %q", src.Name(), SourceWebhook)
	}

	dataURI := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(sampleJPEGBytes())
	rawPNG := base64.RawStdEncoding.EncodeToString(samplePNGBytes())

	// Provide 6 screenshots to verify the 5-screenshot cap.
	inlineShots := []InlineScreenshot{
		{Filename: "../unsafe path/shot one", DataBase64: rawPNG},
		{DataBase64: dataURI, Width: 800, Height: 600},
		{URL: mediaSrv.URL + "/ok.webp"},
		{Filename: "fourth.gif", ContentType: "image/gif", DataBase64: base64.StdEncoding.EncodeToString([]byte("GIF89a"))},
		{Filename: "fifth.heic", DataBase64: base64.StdEncoding.EncodeToString([]byte("heicdata"))},
		{Filename: "sixth-ignored.png", DataBase64: rawPNG},
	}

	sub, err := src.FetchSubmission(context.Background(), TriggerPayload{
		Project:      "polestr",
		Source:       SourceWebhook,
		SubmissionID: "gen-hydrate-1",
		ReceivedAt:   "2026-12-12T10:05:00Z",
		Inline: &InlineSubmission{
			Comment:     "Multiple attachments",
			Screenshots: inlineShots,
		},
	})
	if err != nil {
		t.Fatalf("FetchSubmission failed: %v", err)
	}
	if len(sub.Screenshots) != DefaultMaxScreenshots {
		t.Fatalf("len(Screenshots) = %d, want %d", len(sub.Screenshots), DefaultMaxScreenshots)
	}
	if sub.Screenshots[0].Filename != "shot_one.png" || sub.Screenshots[0].ContentType != "image/png" {
		t.Fatalf("unexpected screenshot[0]: %+v", sub.Screenshots[0])
	}
	if sub.Screenshots[1].Filename != "screenshot-2.jpg" || sub.Screenshots[1].ContentType != "image/jpeg" {
		t.Fatalf("unexpected screenshot[1]: %+v", sub.Screenshots[1])
	}
	if sub.Screenshots[2].Filename != "screenshot-3.webp" || sub.Screenshots[2].ContentType != "image/webp" {
		t.Fatalf("unexpected screenshot[2]: %+v", sub.Screenshots[2])
	}
	if sub.Screenshots[4].ContentType != "image/heic" {
		t.Fatalf("unexpected screenshot[4]: %+v", sub.Screenshots[4])
	}

	// Size limit enforcement on URL download and base64 decode.
	tightSrc := &GenericWebhookSource{
		httpClient:         mediaSrv.Client(),
		maxScreenshots:     5,
		maxScreenshotBytes: 128,
	}
	_, err = tightSrc.FetchSubmission(context.Background(), TriggerPayload{
		SubmissionID: "too-big-url",
		Inline: &InlineSubmission{
			Screenshots: []InlineScreenshot{{URL: mediaSrv.URL + "/huge.png"}},
		},
	})
	if err == nil {
		t.Fatal("expected error for oversized URL screenshot")
	}

	_, err = tightSrc.FetchSubmission(context.Background(), TriggerPayload{
		SubmissionID: "too-big-b64",
		Inline: &InlineSubmission{
			Screenshots: []InlineScreenshot{{DataBase64: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 300)))}},
		},
	})
	if err == nil {
		t.Fatal("expected error for oversized base64 screenshot")
	}

	// Error cases: missing inline, missing submission_id, empty screenshot source, non-http scheme, upstream 502.
	if _, err := src.FetchSubmission(context.Background(), TriggerPayload{}); err == nil {
		t.Fatal("expected error for empty submission_id")
	}
	if _, err := src.FetchSubmission(context.Background(), TriggerPayload{SubmissionID: "s1"}); err == nil {
		t.Fatal("expected error for nil Inline")
	}
	if _, err := src.FetchSubmission(context.Background(), TriggerPayload{
		SubmissionID: "s2",
		Inline:       &InlineSubmission{Screenshots: []InlineScreenshot{{}}},
	}); err == nil {
		t.Fatal("expected error for empty screenshot entry")
	}
	if _, err := src.FetchSubmission(context.Background(), TriggerPayload{
		SubmissionID: "s3",
		Inline:       &InlineSubmission{Screenshots: []InlineScreenshot{{URL: "file:///etc/passwd"}}},
	}); err == nil {
		t.Fatal("expected error for file:// screenshot URL")
	}
	if _, err := src.FetchSubmission(context.Background(), TriggerPayload{
		SubmissionID: "s4",
		Inline:       &InlineSubmission{Screenshots: []InlineScreenshot{{URL: mediaSrv.URL + "/fail.png"}}},
	}); err == nil {
		t.Fatal("expected error for HTTP 502 screenshot URL")
	}
	if _, err := src.FetchSubmission(context.Background(), TriggerPayload{
		SubmissionID: "s5",
		Inline:       &InlineSubmission{Screenshots: []InlineScreenshot{{DataBase64: "data:image/png;base64-missing-comma"}}},
	}); err == nil {
		t.Fatal("expected error for malformed data URI")
	}
	if _, err := src.FetchSubmission(context.Background(), TriggerPayload{
		SubmissionID: "s6",
		Inline:       &InlineSubmission{Screenshots: []InlineScreenshot{{DataBase64: "!!!not-base64!!!"}}},
	}); err == nil {
		t.Fatal("expected error for invalid base64 screenshot")
	}

	// Verify NewGenericWebhookSource(nil) default HTTP client and filename/extension edge cases.
	defaultSrc := NewGenericWebhookSource(nil)
	sub2, err := defaultSrc.FetchSubmission(context.Background(), TriggerPayload{
		SubmissionID: "s7",
		Kind:         KindScreenshot,
		Inline: &InlineSubmission{
			Screenshots: []InlineScreenshot{
				{Filename: "...", ContentType: "image/heif", DataBase64: base64.StdEncoding.EncodeToString([]byte("heif"))},
				{Filename: "pic.jpeg", DataBase64: base64.StdEncoding.EncodeToString([]byte("unknown-magic"))},
			},
		},
	})
	if err != nil {
		t.Fatalf("defaultSrc FetchSubmission failed: %v", err)
	}
	if sub2.Screenshots[0].Filename != "screenshot-1.heif" || sub2.Screenshots[1].ContentType != "image/jpeg" {
		t.Fatalf("unexpected edge-case screenshots: %+v", sub2.Screenshots)
	}
}

func TestPostWebhookNotification(t *testing.T) {
	t.Parallel()

	// Empty URL is a no-op.
	if err := PostWebhookNotification(context.Background(), nil, "   ", NotificationPayload{}); err != nil {
		t.Fatalf("empty webhookURL should be a no-op: %v", err)
	}

	// Non-http(s) URL fails closed.
	if err := PostWebhookNotification(context.Background(), nil, "ftp://example.com/hook", NotificationPayload{}); err == nil {
		t.Fatal("expected error for non-http(s) notify URL")
	}

	var received NotificationPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			http.Error(w, "downstream unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	want := NotificationPayload{
		Project:      "polestr",
		Source:       SourceTestFlight,
		SubmissionID: "sub-88",
		Disposition:  "new_bug",
		IssueID:      "SAC-500",
		IssueURL:     "https://linear.app/voxdez/issue/SAC-500",
		Title:        "Crash tapping Share Trip",
		Severity:     "high",
		AppVersion:   "2.4.0",
		BuildNumber:  "412",
	}
	if err := PostWebhookNotification(context.Background(), srv.Client(), srv.URL+"/ok", want); err != nil {
		t.Fatalf("PostWebhookNotification failed: %v", err)
	}
	if received != want {
		t.Fatalf("received payload = %+v, want %+v", received, want)
	}

	if err := PostWebhookNotification(context.Background(), nil, srv.URL+"/fail", want); err == nil {
		t.Fatal("expected error on HTTP 503 response")
	}
}
