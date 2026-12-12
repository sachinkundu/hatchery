package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hatchery/internal/feedback"
	"hatchery/internal/linear"
)

func decodeWebhookResponse(t *testing.T, rec *httptest.ResponseRecorder) webhookResponse {
	t.Helper()
	var resp webhookResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode webhookResponse (%q): %v", rec.Body.String(), err)
	}
	return resp
}

func newFeedbackTestBridge(now time.Time, prodDisp, stagingDisp hatchetDispatcher) *bridge {
	return &bridge{
		router: linear.RouterConfig{
			Projects: map[string]linear.ProjectConfig{
				"polestr": {
					Repo: "sachin/polestr",
					Env:  linear.EnvProd,
					Feedback: linear.FeedbackConfig{
						Enabled: true,
						Sources: map[string]linear.FeedbackSourceConfig{
							feedback.SourceTestFlight: {
								Enabled:                 true,
								AppID:                   "6845384814",
								WebhookSecretCredential: "asc-polestr-webhook-secret",
							},
							feedback.SourceWebhook: {
								Enabled:                 true,
								WebhookSecretCredential: "generic-polestr.webhook-secret",
							},
						},
					},
				},
				"hatchery-test": {
					Repo: "sachin/hatchery-test",
					Env:  linear.EnvStaging,
					Feedback: linear.FeedbackConfig{
						Enabled: true,
						Sources: map[string]linear.FeedbackSourceConfig{
							feedback.SourceTestFlight: {
								Enabled:                 true,
								AppID:                   "9999999999",
								WebhookSecretCredential: "asc-staging-webhook-secret",
							},
							feedback.SourceWebhook: {
								Enabled:                 true,
								WebhookSecretCredential: "generic-staging-webhook-secret",
							},
						},
					},
				},
				"disabled-feedback": {
					Repo: "sachin/disabled",
					Env:  linear.EnvProd,
					Feedback: linear.FeedbackConfig{
						Enabled: false,
					},
				},
				"testflight-only": {
					Repo: "sachin/tf-only",
					Env:  linear.EnvProd,
					Feedback: linear.FeedbackConfig{
						Enabled: true,
						Sources: map[string]linear.FeedbackSourceConfig{
							feedback.SourceTestFlight: {
								Enabled:                 true,
								AppID:                   "1234567890",
								WebhookSecretCredential: "asc-tf-only-secret",
							},
							feedback.SourceWebhook: {
								Enabled: false,
							},
						},
					},
				},
			},
		},
		dispatcher:        prodDisp,
		stagingDispatcher: stagingDisp,
		now:               func() time.Time { return now },
	}
}

func TestFeedbackWebhook_AppStoreConnectTestFlight(t *testing.T) {
	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	ascSecret := []byte("asc-top-secret")
	prodDisp := &fakeDispatcher{runID: "fb-prod-run-1"}
	stagingDisp := &fakeDispatcher{runID: "fb-stg-run-1"}

	b := newFeedbackTestBridge(now, prodDisp, stagingDisp)
	b.feedbackSecretLoader = func(credName string) ([]byte, error) {
		if credName == "asc-polestr-webhook-secret" {
			return ascSecret, nil
		}
		return nil, errors.New("unexpected credential " + credName)
	}
	h := b.handler()

	// 1. Connectivity ping (WEBHOOK_PING_CREATED) -> 200 OK action=ping, zero workflow runs.
	pingBody := []byte(`{"data":{"type":"webhookPingCreated","id":"ping-1","attributes":{"eventType":"WEBHOOK_PING_CREATED"}}}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/feedback/testflight/polestr", bytes.NewReader(pingBody))
	req.Header.Set(feedback.AppleSignatureHeader, "hmacsha256="+sign(pingBody, ascSecret))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ping status = %d, body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeWebhookResponse(t, rec)
	if resp.Status != "ok" || resp.Action != feedback.ActionPing {
		t.Fatalf("ping resp = %+v, want status=ok action=ping", resp)
	}
	if prodDisp.totalCalls() != 0 || stagingDisp.totalCalls() != 0 {
		t.Fatalf("ping should not dispatch runs: prod=%d staging=%d", prodDisp.totalCalls(), stagingDisp.totalCalls())
	}

	// 2. Screenshot submission with mixed-case path (/TestFlight/Polestr) -> canonical "polestr", KindScreenshot.
	shotBody := []byte(`{
		"data": {
			"type": "betaFeedbackScreenshotSubmissionCreated",
			"id": "evt-shot-1",
			"attributes": {"eventType": "BETA_FEEDBACK_SCREENSHOT_SUBMISSION_CREATED"},
			"relationships": {
				"instance": {"data": {"type": "betaFeedbackScreenshotSubmissions", "id": "sub-shot-42"}}
			}
		}
	}`)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/TestFlight/Polestr", bytes.NewReader(shotBody))
	req.Header.Set(feedback.AppleSignatureHeader, "hmacsha256="+sign(shotBody, ascSecret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("screenshot status = %d, body=%s", rec.Code, rec.Body.String())
	}
	resp = decodeWebhookResponse(t, rec)
	if resp.Status != "ok" || resp.Action != feedback.ActionTrigger || resp.RunID != "fb-prod-run-1" {
		t.Fatalf("screenshot resp = %+v", resp)
	}
	if len(prodDisp.triggeredFeedback) != 1 {
		t.Fatalf("prod triggeredFeedback = %+v, want 1", prodDisp.triggeredFeedback)
	}
	gotShot := prodDisp.triggeredFeedback[0]
	if gotShot.Project != "polestr" || gotShot.Source != feedback.SourceTestFlight ||
		gotShot.SubmissionID != "sub-shot-42" || gotShot.Kind != feedback.KindScreenshot ||
		gotShot.EventID != "evt-shot-1" || gotShot.ReceivedAt != "2026-12-12T09:00:00Z" {
		t.Fatalf("unexpected screenshot trigger payload: %+v", gotShot)
	}

	// 3. Crash submission -> KindCrash.
	crashBody := []byte(`{
		"data": {
			"type": "betaFeedbackCrashSubmissionCreated",
			"id": "evt-crash-9",
			"attributes": {"eventType": "BETA_FEEDBACK_CRASH_SUBMISSION_CREATED"},
			"relationships": {
				"resource": {"data": {"type": "betaFeedbackCrashSubmissions", "id": "sub-crash-99"}}
			}
		}
	}`)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/testflight/polestr", bytes.NewReader(crashBody))
	req.Header.Set(feedback.AppleSignatureHeader, "hmacsha256="+sign(crashBody, ascSecret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("crash status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(prodDisp.triggeredFeedback) != 2 || prodDisp.triggeredFeedback[1].Kind != feedback.KindCrash ||
		prodDisp.triggeredFeedback[1].SubmissionID != "sub-crash-99" {
		t.Fatalf("unexpected crash trigger payload: %+v", prodDisp.triggeredFeedback)
	}

	// 4. Ignored ASC event type -> 200 OK status=ignored, no new dispatch.
	ignoredBody := []byte(`{"data":{"type":"buildUploadStateUpdated","id":"evt-build-1","attributes":{"eventType":"BUILD_UPLOAD_STATE_UPDATED"}}}`)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/testflight/polestr", bytes.NewReader(ignoredBody))
	req.Header.Set(feedback.AppleSignatureHeader, "hmacsha256="+sign(ignoredBody, ascSecret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ignored event status = %d, body=%s", rec.Code, rec.Body.String())
	}
	resp = decodeWebhookResponse(t, rec)
	if resp.Status != "ignored" || len(prodDisp.triggeredFeedback) != 2 {
		t.Fatalf("ignored resp = %+v, triggered=%d", resp, len(prodDisp.triggeredFeedback))
	}

	// 5. Missing & invalid X-Apple-Signature -> 401 Unauthorized BEFORE JSON parsing.
	malformedBody := []byte(`{not-valid-json`)
	for _, sig := range []string{"", "hmacsha256=deadbeef", "hmacsha256=" + sign(malformedBody, []byte("wrong-secret"))} {
		req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/testflight/polestr", bytes.NewReader(malformedBody))
		if sig != "" {
			req.Header.Set(feedback.AppleSignatureHeader, sig)
		}
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("sig=%q status = %d, want 401; body=%s", sig, rec.Code, rec.Body.String())
		}
		resp = decodeWebhookResponse(t, rec)
		if resp.Reason != "invalid signature" {
			t.Fatalf("sig=%q reason = %q, want invalid signature", sig, resp.Reason)
		}
	}

	// 6. Valid signature over malformed JSON -> 400 Bad Request.
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/testflight/polestr", bytes.NewReader(malformedBody))
	req.Header.Set(feedback.AppleSignatureHeader, "hmacsha256="+sign(malformedBody, ascSecret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed signed asc json status = %d, want 400", rec.Code)
	}
}

func TestFeedbackWebhook_GenericWebhookAndBodyCap(t *testing.T) {
	now := time.Date(2026, 12, 12, 9, 30, 0, 0, time.UTC)
	genericSecret := []byte("generic-hmac-secret")
	prodDisp := &fakeDispatcher{runID: "fb-generic-run-1"}

	b := newFeedbackTestBridge(now, prodDisp, &fakeDispatcher{})
	b.feedbackSecretLoader = func(credName string) ([]byte, error) {
		if credName == "generic-polestr.webhook-secret" {
			return genericSecret, nil
		}
		return nil, errors.New("unexpected cred " + credName)
	}
	h := b.handler()

	// 1. Generic ping -> 200 OK action=ping.
	pingBody := []byte(`{"action":"ping"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/feedback/webhook/polestr", bytes.NewReader(pingBody))
	req.Header.Set(feedback.HatcherySignatureHeader, "sha256="+sign(pingBody, genericSecret))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("generic ping status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if resp := decodeWebhookResponse(t, rec); resp.Action != feedback.ActionPing {
		t.Fatalf("generic ping resp = %+v", resp)
	}

	// 2. Generic signed webhook with >1 MiB (<2 MiB) inline base64 screenshot payload -> 200 OK trigger.
	rawImageBytes := bytes.Repeat([]byte{0x89, 0x50, 0x4e, 0x47}, 240*1024) // 960 KiB raw -> ~1.28 MiB base64 JSON (>1 MiB, <2 MiB)
	inlineB64 := base64.StdEncoding.EncodeToString(rawImageBytes)
	payloadBytes, err := json.Marshal(map[string]any{
		"submission_id": "gen-sub-101",
		"kind":          "screenshot",
		"comment":       "Button clipped on dynamic type XXL",
		"app_version":   "1.4.0",
		"build_number":  "88",
		"tester_email":  "tester@example.com",
		"screenshots": []map[string]any{
			{
				"filename":     "clipped.png",
				"content_type": "image/png",
				"data_base64":  inlineB64,
				"width":        1179,
				"height":       2556,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(payloadBytes) <= maxWebhookBodyBytes || len(payloadBytes) >= maxFeedbackWebhookBodyBytes {
		t.Fatalf("expected payload size between 1 MiB and 2 MiB, got %d", len(payloadBytes))
	}

	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/webhook/polestr", bytes.NewReader(payloadBytes))
	req.Header.Set(feedback.HatcherySignatureHeader, "sha256="+sign(payloadBytes, genericSecret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("generic inline screenshot status = %d, body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeWebhookResponse(t, rec)
	if resp.Status != "ok" || resp.Action != feedback.ActionTrigger || resp.RunID != "fb-generic-run-1" {
		t.Fatalf("generic resp = %+v", resp)
	}
	if len(prodDisp.triggeredFeedback) != 1 {
		t.Fatalf("expected 1 triggered feedback run, got %d", len(prodDisp.triggeredFeedback))
	}
	got := prodDisp.triggeredFeedback[0]
	if got.Project != "polestr" || got.Source != feedback.SourceWebhook || got.SubmissionID != "gen-sub-101" ||
		got.Inline == nil || len(got.Inline.Screenshots) != 1 || got.Inline.Screenshots[0].Filename != "clipped.png" {
		t.Fatalf("unexpected generic trigger payload: %+v", got)
	}

	// 3. Invalid X-Hatchery-Signature -> 401 Unauthorized.
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/webhook/polestr", bytes.NewReader(payloadBytes))
	req.Header.Set(feedback.HatcherySignatureHeader, "sha256=0000")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid generic sig status = %d, want 401", rec.Code)
	}

	// 4. Signed generic payload missing submission_id -> 400 Bad Request.
	missingSub := []byte(`{"comment":"missing id"}`)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/webhook/polestr", bytes.NewReader(missingSub))
	req.Header.Set(feedback.HatcherySignatureHeader, "sha256="+sign(missingSub, genericSecret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing submission_id status = %d, want 400", rec.Code)
	}

	// 5. Oversized body (> 2 MiB) -> 413 Request Entity Too Large.
	oversized := bytes.Repeat([]byte("a"), maxFeedbackWebhookBodyBytes+64)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/webhook/polestr", bytes.NewReader(oversized))
	req.Header.Set(feedback.HatcherySignatureHeader, "sha256="+sign(oversized, genericSecret))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413; body=%s", rec.Code, rec.Body.String())
	}

	// 6. Broken request body reader -> 400 Bad Request.
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/webhook/polestr", errReader{})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("errReader status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

type errReader struct{}

func (errReader) Read(_ []byte) (int, error) {
	return 0, errors.New("broken stream")
}

func TestFeedbackWebhook_TenantRoutingAndFailClosedGuards(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	secrets := map[string][]byte{
		"asc-polestr-webhook-secret":     []byte("prod-asc-sec"),
		"generic-staging-webhook-secret": []byte("stg-gen-sec"),
	}
	prodDisp := &fakeDispatcher{runID: "prod-fb-1"}
	stagingDisp := &fakeDispatcher{runID: "stg-fb-1"}

	b := newFeedbackTestBridge(now, prodDisp, stagingDisp)
	b.feedbackSecretLoader = func(credName string) ([]byte, error) {
		if sec, ok := secrets[credName]; ok {
			return sec, nil
		}
		return nil, errors.New("missing secret " + credName)
	}
	h := b.handler()

	// 1. Unsupported source -> 404 Not Found.
	req := httptest.NewRequest(http.MethodPost, "/webhooks/feedback/playstore/polestr", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unsupported source status = %d, want 404", rec.Code)
	}

	// 2. Untracked project, feedback-disabled project, and source-disabled project -> 200 OK ignored.
	for _, path := range []string{
		"/webhooks/feedback/testflight/untracked-app",
		"/webhooks/feedback/testflight/disabled-feedback",
		"/webhooks/feedback/webhook/testflight-only",
	} {
		req = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", path, rec.Code)
		}
		if resp := decodeWebhookResponse(t, rec); resp.Status != "ignored" {
			t.Fatalf("%s resp = %+v, want ignored", path, resp)
		}
	}

	// 3. Prod project ("polestr") routes to prodDisp ONLY.
	prodBody := []byte(`{"data":{"type":"betaFeedbackScreenshotSubmissionCreated","id":"e-prod","attributes":{"eventType":"BETA_FEEDBACK_SCREENSHOT_SUBMISSION_CREATED"},"relationships":{"instance":{"data":{"type":"betaFeedbackScreenshotSubmissions","id":"sub-prod-1"}}}}}`)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/testflight/polestr", bytes.NewReader(prodBody))
	req.Header.Set(feedback.AppleSignatureHeader, "hmacsha256="+sign(prodBody, secrets["asc-polestr-webhook-secret"]))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("prod feedback status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(prodDisp.triggeredFeedback) != 1 || len(stagingDisp.triggeredFeedback) != 0 {
		t.Fatalf("routing mismatch after prod call: prod=%d staging=%d", len(prodDisp.triggeredFeedback), len(stagingDisp.triggeredFeedback))
	}

	// 4. Staging project ("hatchery-test") routes to stagingDisp ONLY.
	stgBody := []byte(`{"submission_id":"sub-stg-1","kind":"report","comment":"Staging E2E feedback"}`)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/webhook/HATCHERY-TEST", bytes.NewReader(stgBody))
	req.Header.Set(feedback.HatcherySignatureHeader, "sha256="+sign(stgBody, secrets["generic-staging-webhook-secret"]))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("staging feedback status = %d, body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeWebhookResponse(t, rec)
	if resp.RunID != "stg-fb-1" || len(prodDisp.triggeredFeedback) != 1 || len(stagingDisp.triggeredFeedback) != 1 {
		t.Fatalf("staging routing mismatch: resp=%+v prod=%d staging=%d", resp, len(prodDisp.triggeredFeedback), len(stagingDisp.triggeredFeedback))
	}
	if stagingDisp.triggeredFeedback[0].Project != "hatchery-test" {
		t.Fatalf("canonical staging project = %q, want hatchery-test", stagingDisp.triggeredFeedback[0].Project)
	}

	// 5. Missing secret credential fails closed with 503 Service Unavailable (never accepts unsigned requests).
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/testflight/testflight-only", bytes.NewReader(prodBody))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing secret status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}

	// 6. Staging project without stagingDispatcher fails closed with 502 and zero prod leakage.
	b.stagingDispatcher = nil
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/webhook/hatchery-test", bytes.NewReader(stgBody))
	req.Header.Set(feedback.HatcherySignatureHeader, "sha256="+sign(stgBody, secrets["generic-staging-webhook-secret"]))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("missing stagingDispatcher status = %d, want 502", rec.Code)
	}
	if len(prodDisp.triggeredFeedback) != 1 {
		t.Fatalf("prod dispatcher received leaked call: %d", len(prodDisp.triggeredFeedback))
	}

	// 7. Hatchet TriggerFeedbackFlow error returns 502 Bad Gateway.
	prodDisp.err = errors.New("hatchet engine down")
	req = httptest.NewRequest(http.MethodPost, "/webhooks/feedback/testflight/polestr", bytes.NewReader(prodBody))
	req.Header.Set(feedback.AppleSignatureHeader, "hmacsha256="+sign(prodBody, secrets["asc-polestr-webhook-secret"]))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("dispatcher error status = %d, want 502", rec.Code)
	}
}

func TestLoadFeedbackWebhookSecret_CredentialsDirAndEnvFallback(t *testing.T) {
	credDir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", credDir)

	// 1. CREDENTIALS_DIRECTORY/<credName> takes precedence over env var.
	credName := "asc-polestr-webhook-secret"
	envKey := "HATCHERY_FEEDBACK_SECRET_ASC_POLESTR_WEBHOOK_SECRET"
	if err := os.WriteFile(filepath.Join(credDir, credName), []byte("  file-secret-val\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envKey, "env-secret-val")

	got, err := loadFeedbackWebhookSecret(credName)
	if err != nil || string(got) != "file-secret-val" {
		t.Fatalf("loadFeedbackWebhookSecret(file) = (%q, %v), want file-secret-val", string(got), err)
	}

	// 2. Fallback to env var when file is absent in CREDENTIALS_DIRECTORY (also verifies '.' and '-' -> '_').
	dotCred := "generic.polestr-webhook_secret"
	dotEnv := "HATCHERY_FEEDBACK_SECRET_GENERIC_POLESTR_WEBHOOK_SECRET"
	t.Setenv(dotEnv, "  dotted-env-secret\n")
	got, err = loadFeedbackWebhookSecret(dotCred)
	if err != nil || string(got) != "dotted-env-secret" {
		t.Fatalf("loadFeedbackWebhookSecret(env fallback) = (%q, %v), want dotted-env-secret", string(got), err)
	}

	// 3. Default nil feedbackSecretLoader on bridge uses loadFeedbackWebhookSecret and rejects whitespace-only secrets.
	b := &bridge{}
	got, err = b.resolveFeedbackSecret(dotCred)
	if err != nil || string(got) != "dotted-env-secret" {
		t.Fatalf("resolveFeedbackSecret(default loader) = (%q, %v)", string(got), err)
	}
	bEmpty := &bridge{
		feedbackSecretLoader: func(string) ([]byte, error) { return []byte("   \n"), nil },
	}
	if _, err := bEmpty.resolveFeedbackSecret(dotCred); err == nil {
		t.Fatal("expected error for whitespace-only secret from custom loader")
	}

	// 4. Both missing -> fail-closed error.
	t.Setenv("HATCHERY_FEEDBACK_SECRET_MISSING_CRED", "")
	if _, err := loadFeedbackWebhookSecret("missing-cred"); err == nil {
		t.Fatal("expected error when both credential file and env var are missing")
	}

	// 5. Filesystem read error (directory instead of regular file) fails closed without falling back.
	dirCred := "dir-cred"
	if err := os.Mkdir(filepath.Join(credDir, dirCred), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHERY_FEEDBACK_SECRET_DIR_CRED", "should-not-use")
	if _, err := loadFeedbackWebhookSecret(dirCred); err == nil {
		t.Fatal("expected error when credential path is a directory")
	}

	// 6. Path traversal and invalid credential names fail closed before joining with CREDENTIALS_DIRECTORY.
	for _, bad := range []string{"", "   ", ".", "..", "../hatchet-token", "sub/cred", `sub\cred`, ".hidden", "-leading", "bad$char"} {
		if _, err := loadFeedbackWebhookSecret(bad); err == nil {
			t.Fatalf("expected error for invalid credential name %q", bad)
		}
	}
}

func TestFeedbackHelpers_DefensiveBranches(t *testing.T) {
	b := &bridge{dispatcher: &fakeDispatcher{runID: "r1"}}

	if _, _, ok := b.lookupFeedbackProject(""); ok {
		t.Fatal("expected empty lookup to return false")
	}

	// verifyAndParseFeedbackWebhook defaults b.now to time.Now when nil.
	secret := []byte("sec")
	pingBody := []byte(`{"action":"ping"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/feedback/webhook/polestr", bytes.NewReader(pingBody))
	req.Header.Set(feedback.HatcherySignatureHeader, "sha256="+sign(pingBody, secret))
	classified, status, _ := b.verifyAndParseFeedbackWebhook(req, feedback.SourceWebhook, "polestr", pingBody, secret)
	if status != 0 || classified.Action != feedback.ActionPing {
		t.Fatalf("verifyAndParseFeedbackWebhook = (%+v, %d), want ping/0", classified, status)
	}

	// dispatchFeedback defensive branches: nil Trigger on ActionTrigger -> 400; unknown action -> 200 ignored.
	rec := httptest.NewRecorder()
	b.dispatchFeedback(context.Background(), rec, "polestr", feedback.SourceWebhook, linear.EnvProd, feedback.ClassifiedWebhook{
		Action: feedback.ActionTrigger,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("nil Trigger status = %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	b.dispatchFeedback(context.Background(), rec, "polestr", feedback.SourceWebhook, linear.EnvProd, feedback.ClassifiedWebhook{
		Action: "unexpected_action",
	})
	if rec.Code != http.StatusOK || decodeWebhookResponse(t, rec).Status != "ignored" {
		t.Fatalf("unknown action status = %d body=%s", rec.Code, rec.Body.String())
	}
}
