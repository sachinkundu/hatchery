package feedback

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func computeHMACHeader(prefix string, body, secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	return prefix + hex.EncodeToString(mac.Sum(nil))
}

func generateTestP256KeyPEM(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate p256 key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return priv, string(pemBytes)
}

func samplePNGBytes() []byte {
	return []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}
}

func sampleJPEGBytes() []byte {
	return []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
}

func sampleWEBPBytes() []byte {
	return []byte{'R', 'I', 'F', 'F', 0x14, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
}

func TestVerifyAppStoreConnectSignature(t *testing.T) {
	t.Parallel()

	body := []byte(`{"data":{"type":"webhookPingCreated","id":"ping-1"}}`)
	secret := []byte("super-secret-asc-key")

	if !VerifyAppStoreConnectSignature(body, computeHMACHeader("hmacsha256=", body, secret), secret) {
		t.Fatal("expected valid hmacsha256= signature to pass")
	}
	if !VerifyAppStoreConnectSignature(body, computeHMACHeader("HMACSHA256=", body, secret), secret) {
		t.Fatal("expected case-insensitive HMACSHA256= signature to pass")
	}
	if !VerifyAppStoreConnectSignature(body, computeHMACHeader("sha256=", body, secret), secret) {
		t.Fatal("expected sha256= fallback prefix to pass")
	}

	// Fail-closed checks.
	if VerifyAppStoreConnectSignature(nil, computeHMACHeader("hmacsha256=", body, secret), secret) {
		t.Fatal("expected empty body to fail closed")
	}
	if VerifyAppStoreConnectSignature(body, "", secret) {
		t.Fatal("expected empty signature header to fail closed")
	}
	if VerifyAppStoreConnectSignature(body, "hmacsha256=", secret) {
		t.Fatal("expected empty hex digest to fail closed")
	}
	if VerifyAppStoreConnectSignature(body, computeHMACHeader("hmacsha256=", body, secret), nil) {
		t.Fatal("expected empty secret to fail closed")
	}
	if VerifyAppStoreConnectSignature(body, computeHMACHeader("sha1=", body, secret), secret) {
		t.Fatal("expected unsupported scheme prefix to fail closed")
	}
	if VerifyAppStoreConnectSignature(body, "hmacsha256=not-hex!", secret) {
		t.Fatal("expected invalid hex to fail closed")
	}
	if VerifyAppStoreConnectSignature(body, computeHMACHeader("hmacsha256=", body, []byte("wrong")), secret) {
		t.Fatal("expected wrong secret to fail closed")
	}
}

func TestParseAppStoreConnectWebhook(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 8, 30, 0, 0, time.UTC)

	t.Run("ping variants", func(t *testing.T) {
		t.Parallel()
		payloads := []string{
			`{"data":{"type":"webhookPingCreated","id":"p1"}}`,
			`{"data":{"type":"webhookPings","id":"p2"}}`,
			`{"data":{"type":"webhookEvents","id":"p3","attributes":{"eventType":"WEBHOOK_PING_CREATED"}}}`,
		}
		for _, raw := range payloads {
			got, err := ParseAppStoreConnectWebhook("polestr", []byte(raw), now)
			if err != nil {
				t.Fatalf("ParseAppStoreConnectWebhook(%s) unexpected error: %v", raw, err)
			}
			if got.Action != ActionPing || got.Trigger != nil {
				t.Fatalf("got %+v, want ActionPing", got)
			}
		}
	})

	t.Run("screenshot feedback via instance relationship", func(t *testing.T) {
		t.Parallel()
		raw := `{
			"data": {
				"type": "betaFeedbackScreenshotSubmissionCreated",
				"id": "evt-shot-1",
				"relationships": {
					"instance": {
						"data": {"type": "betaFeedbackScreenshotSubmissions", "id": "sub-shot-99"}
					}
				}
			}
		}`
		got, err := ParseAppStoreConnectWebhook("polestr", []byte(raw), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Action != ActionTrigger || got.Trigger == nil {
			t.Fatalf("expected ActionTrigger, got %+v", got)
		}
		if got.Trigger.Project != "polestr" ||
			got.Trigger.Source != SourceTestFlight ||
			got.Trigger.SubmissionID != "sub-shot-99" ||
			got.Trigger.EventID != "evt-shot-1" ||
			got.Trigger.Kind != KindScreenshot ||
			got.Trigger.ReceivedAt != "2026-12-12T08:30:00Z" {
			t.Fatalf("unexpected TriggerPayload: %+v", *got.Trigger)
		}
	})

	t.Run("crash feedback via eventType and resource relationship fallback", func(t *testing.T) {
		t.Parallel()
		raw := `{
			"data": {
				"type": "webhookEvents",
				"id": "evt-crash-2",
				"attributes": {"eventType": "BETA_FEEDBACK_CRASH_SUBMISSION_CREATED"},
				"relationships": {
					"resource": {
						"data": {"type": "betaFeedbackCrashSubmissions", "id": "sub-crash-42"}
					}
				}
			}
		}`
		got, err := ParseAppStoreConnectWebhook("polestr", []byte(raw), time.Time{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Action != ActionTrigger || got.Trigger == nil {
			t.Fatalf("expected ActionTrigger, got %+v", got)
		}
		if got.Trigger.Kind != KindCrash || got.Trigger.SubmissionID != "sub-crash-42" || got.Trigger.EventType != ASCEventCrashCreated {
			t.Fatalf("unexpected crash TriggerPayload: %+v", *got.Trigger)
		}
		if got.Trigger.ReceivedAt == "" {
			t.Fatal("expected non-empty ReceivedAt when zero time passed")
		}
	})

	t.Run("direct resource data.id fallback", func(t *testing.T) {
		t.Parallel()
		raw := `{"data":{"type":"betaFeedbackScreenshotSubmissions","id":"direct-sub-7"}}`
		got, err := ParseAppStoreConnectWebhook("polestr", []byte(raw), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Action != ActionTrigger || got.Trigger.SubmissionID != "direct-sub-7" {
			t.Fatalf("unexpected direct fallback result: %+v", got)
		}
	})

	t.Run("other valid asc event ignored", func(t *testing.T) {
		t.Parallel()
		raw := `{"data":{"type":"buildUploadStateUpdated","id":"evt-other-1"}}`
		got, err := ParseAppStoreConnectWebhook("polestr", []byte(raw), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Action != ActionIgnore {
			t.Fatalf("got %+v, want ActionIgnore", got)
		}
	})

	t.Run("malformed payloads fail", func(t *testing.T) {
		t.Parallel()
		badInputs := []string{
			`not-json`,
			`{}`,
			`{"data":{}}`,
			`{"data":{"type":"betaFeedbackScreenshotSubmissionCreated","id":"evt-no-rel"}}`,
		}
		for _, raw := range badInputs {
			if _, err := ParseAppStoreConnectWebhook("polestr", []byte(raw), now); err == nil {
				t.Fatalf("expected error for malformed payload %s", raw)
			}
		}
	})
}

func TestASCTokenSourceES256SignatureAndCaching(t *testing.T) {
	t.Parallel()

	privKey, pemStr := generateTestP256KeyPEM(t)
	singleLineBase64 := base64.StdEncoding.EncodeToString([]byte(pemStr))

	var clockMu sync.Mutex
	current := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}

	// Verify both raw PEM (with escaped newlines) and single-line base64 PEM parse cleanly.
	escapedPEM := strings.ReplaceAll(strings.TrimSpace(pemStr), "\n", `\n`)
	if _, err := NewASCTokenSource(ASCAuthConfig{
		IssuerID:   "issuer-123",
		KeyID:      "KEY1234567",
		PrivateKey: escapedPEM,
	}); err != nil {
		t.Fatalf("NewASCTokenSource escaped PEM failed: %v", err)
	}

	// Also verify EC PRIVATE KEY (SEC1) fallback works.
	sec1DER, err := x509.MarshalECPrivateKey(privKey)
	if err != nil {
		t.Fatalf("marshal sec1: %v", err)
	}
	sec1PEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: sec1DER}))
	if _, err := NewASCTokenSource(ASCAuthConfig{
		IssuerID:   "issuer-123",
		KeyID:      "KEY1234567",
		PrivateKey: sec1PEM,
	}); err != nil {
		t.Fatalf("NewASCTokenSource SEC1 PEM failed: %v", err)
	}

	ts, err := NewASCTokenSource(ASCAuthConfig{
		IssuerID:   "69a6de70-0000-47e3-e053-5b8c7c11a4d1",
		KeyID:      "2X9R4HXF34",
		PrivateKey: singleLineBase64,
		Now:        nowFn,
	})
	if err != nil {
		t.Fatalf("NewASCTokenSource base64 failed: %v", err)
	}

	tok1, err := ts.Token()
	if err != nil {
		t.Fatalf("Token() failed: %v", err)
	}

	parts := strings.Split(tok1, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT segments, got %d", len(parts))
	}
	hdrJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode jwt header: %v", err)
	}
	var hdr ascJWTHeader
	if err := json.Unmarshal(hdrJSON, &hdr); err != nil {
		t.Fatalf("unmarshal jwt header: %v", err)
	}
	if hdr.Alg != "ES256" || hdr.Kid != "2X9R4HXF34" || hdr.Typ != "JWT" {
		t.Fatalf("unexpected JWT header: %+v", hdr)
	}

	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode jwt claims: %v", err)
	}
	var claims ascJWTClaims
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		t.Fatalf("unmarshal jwt claims: %v", err)
	}
	if claims.Iss != "69a6de70-0000-47e3-e053-5b8c7c11a4d1" ||
		claims.Aud != "appstoreconnect-v1" ||
		claims.Iat != current.Unix()-10 ||
		claims.Exp != current.Unix()+900 {
		t.Fatalf("unexpected JWT claims: %+v", claims)
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode jwt signature: %v", err)
	}
	if len(sigBytes) != 64 {
		t.Fatalf("ES256 signature length = %d, want 64 raw R||S bytes", len(sigBytes))
	}
	r := new(big.Int).SetBytes(sigBytes[:32])
	s := new(big.Int).SetBytes(sigBytes[32:])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&privKey.PublicKey, digest[:], r, s) {
		t.Fatal("ES256 R||S signature failed cryptographic verification")
	}

	// Concurrent Token() calls before refresh threshold (t + 779s) return cached token.
	clockMu.Lock()
	current = current.Add(779 * time.Second)
	clockMu.Unlock()

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			got, tokErr := ts.Token()
			if tokErr != nil || got != tok1 {
				t.Errorf("expected cached token, got err=%v match=%v", tokErr, got == tok1)
			}
		})
	}
	wg.Wait()

	// Advancing to 120s before expiry (t + 780s) triggers refresh.
	clockMu.Lock()
	current = current.Add(1 * time.Second)
	clockMu.Unlock()

	tok2, err := ts.Token()
	if err != nil {
		t.Fatalf("Token() refresh failed: %v", err)
	}
	if tok2 == tok1 {
		t.Fatal("expected refreshed JWT at 120s lead window")
	}
}

func TestNewASCTokenSourceValidationErrors(t *testing.T) {
	t.Parallel()

	if _, err := NewASCTokenSource(ASCAuthConfig{KeyID: "K", PrivateKey: "P"}); err == nil {
		t.Fatal("expected error when IssuerID is empty")
	}
	if _, err := NewASCTokenSource(ASCAuthConfig{IssuerID: "I", KeyID: "K", PrivateKey: ""}); err == nil {
		t.Fatal("expected error when PrivateKey is empty")
	}
	if _, err := NewASCTokenSource(ASCAuthConfig{IssuerID: "I", KeyID: "K", PrivateKey: "%%%not-base64%%%"}); err == nil {
		t.Fatal("expected error for invalid base64/PEM")
	}

	// RSA key must be rejected because ASC requires ECDSA P-256.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa: %v", err)
	}
	rsaDER, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatalf("marshal rsa pkcs8: %v", err)
	}
	rsaPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rsaDER}))
	if _, err := NewASCTokenSource(ASCAuthConfig{IssuerID: "I", KeyID: "K", PrivateKey: rsaPEM}); err == nil {
		t.Fatal("expected error for non-ECDSA P-256 key")
	}
}

func TestTestFlightSourceFetchScreenshotAndFallback(t *testing.T) {
	t.Parallel()

	_, pemStr := generateTestP256KeyPEM(t)
	ts, err := NewASCTokenSource(ASCAuthConfig{
		IssuerID:   "issuer-1",
		KeyID:      "KEY1",
		PrivateKey: pemStr,
	})
	if err != nil {
		t.Fatalf("NewASCTokenSource: %v", err)
	}

	var mediaAuthLeak atomic.Bool
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			mediaAuthLeak.Store(true)
		}
		switch r.URL.Path {
		case "/cdn/shot1":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(samplePNGBytes())
		case "/cdn/shot2.jpg":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(sampleJPEGBytes())
		case "/cdn/shot3":
			w.Header().Set("Content-Type", "image/webp; charset=binary")
			_, _ = w.Write(sampleWEBPBytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer mediaSrv.Close()

	var primaryIncludeCalls atomic.Int32
	var fallbackIncludeCalls atomic.Int32
	ascSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/v1/betaFeedbackScreenshotSubmissions/sub-shot-1" {
			http.NotFound(w, r)
			return
		}
		inc := r.URL.Query().Get("include")
		if inc == "build,build.preReleaseVersion,tester" {
			primaryIncludeCalls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":[{"status":"400","detail":"invalid nested include"}]}`))
			return
		}
		if inc != "build,tester" {
			http.Error(w, "unexpected include "+inc, http.StatusBadRequest)
			return
		}
		fallbackIncludeCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {
				"type": "betaFeedbackScreenshotSubmissions",
				"id": "sub-shot-1",
				"attributes": {
					"createdDate": "2026-12-12T08:15:00Z",
					"comment": "Map pin overlaps bottom sheet on iPhone 16 Pro",
					"deviceModel": "iPhone17,1",
					"osVersion": "18.2",
					"locale": "en-US",
					"timeZone": "Europe/Helsinki",
					"connectionType": "WIFI",
					"batteryPercentage": 84,
					"appUptimeInMilliseconds": 45200,
					"diskBytesAvailable": 12884901888,
					"screenWidthInPoints": 402,
					"screenHeightInPoints": 874,
					"architecture": "arm64e",
					"appPlatform": "IOS",
					"screenshots": [
						{"url": "` + mediaSrv.URL + `/cdn/shot1", "width": 1206, "height": 2622},
						{"url": "` + mediaSrv.URL + `/cdn/shot2.jpg", "width": 1206, "height": 2622},
						{"url": "` + mediaSrv.URL + `/cdn/shot3", "width": 1206, "height": 2622}
					]
				},
				"relationships": {
					"build": {"data": {"type": "builds", "id": "build-77"}},
					"tester": {"data": {"type": "betaTesters", "id": "tester-9"}}
				}
			},
			"included": [
				{
					"type": "builds",
					"id": "build-77",
					"attributes": {"version": "412", "uploadedDate": "2026-12-11T20:00:00Z"},
					"relationships": {
						"preReleaseVersion": {"data": {"type": "preReleaseVersions", "id": "prv-5"}}
					}
				},
				{
					"type": "preReleaseVersions",
					"id": "prv-5",
					"attributes": {"version": "2.4.0"}
				},
				{
					"type": "betaTesters",
					"id": "tester-9",
					"attributes": {"email": "tester@example.com", "firstName": "Ada", "lastName": "Lovelace"}
				}
			]
		}`))
	}))
	defer ascSrv.Close()

	src, err := NewTestFlightSource(TestFlightConfig{
		BaseURL:         ascSrv.URL,
		TokenSource:     ts,
		HTTPClient:      ascSrv.Client(),
		MediaHTTPClient: mediaSrv.Client(),
		MaxScreenshots:  2, // verify MaxScreenshots cap (3 available, max 2 downloaded)
	})
	if err != nil {
		t.Fatalf("NewTestFlightSource: %v", err)
	}
	if src.Name() != SourceTestFlight {
		t.Fatalf("Name() = %q, want %q", src.Name(), SourceTestFlight)
	}

	sub, err := src.FetchSubmission(context.Background(), TriggerPayload{
		Project:      "polestr",
		Source:       SourceTestFlight,
		SubmissionID: "sub-shot-1",
		Kind:         KindScreenshot,
	})
	if err != nil {
		t.Fatalf("FetchSubmission failed: %v", err)
	}
	if primaryIncludeCalls.Load() != 1 || fallbackIncludeCalls.Load() != 1 {
		t.Fatalf("expected 1 primary + 1 fallback call, got %d / %d", primaryIncludeCalls.Load(), fallbackIncludeCalls.Load())
	}
	if mediaAuthLeak.Load() {
		t.Fatal("ASC Bearer JWT leaked onto CDN MediaHTTPClient request")
	}
	if sub.AppVersion != "2.4.0" || sub.BuildNumber != "412" || sub.BuildUploaded != "2026-12-11T20:00:00Z" {
		t.Fatalf("unexpected build/version fields: %+v", sub)
	}
	if sub.TesterEmail != "tester@example.com" || sub.TesterName != "Ada Lovelace" {
		t.Fatalf("unexpected tester fields: email=%q name=%q", sub.TesterEmail, sub.TesterName)
	}
	if sub.BatteryPct == nil || *sub.BatteryPct != 84 || sub.ScreenWidth == nil || *sub.ScreenWidth != 402 {
		t.Fatalf("unexpected numeric telemetry pointers: %+v", sub)
	}
	if sub.Metadata["architecture"] != "arm64e" || sub.Metadata["app_platform"] != "IOS" {
		t.Fatalf("unexpected metadata: %+v", sub.Metadata)
	}
	if len(sub.Screenshots) != 2 {
		t.Fatalf("len(Screenshots) = %d, want 2", len(sub.Screenshots))
	}
	if sub.Screenshots[0].Filename != "screenshot-1.png" || sub.Screenshots[0].ContentType != "image/png" {
		t.Fatalf("unexpected screenshot 0: %+v", sub.Screenshots[0])
	}
	if sub.Screenshots[1].Filename != "screenshot-2.jpg" || sub.Screenshots[1].ContentType != "image/jpeg" {
		t.Fatalf("unexpected screenshot 1: %+v", sub.Screenshots[1])
	}
}

func TestTestFlightSourceFetchCrashAnd256KiBBounding(t *testing.T) {
	t.Parallel()

	_, pemStr := generateTestP256KeyPEM(t)
	ts, err := NewASCTokenSource(ASCAuthConfig{
		IssuerID:   "issuer-1",
		KeyID:      "KEY1",
		PrivateKey: pemStr,
	})
	if err != nil {
		t.Fatalf("NewASCTokenSource: %v", err)
	}

	// Build a > 256 KiB crash log ending in multi-byte UTF-8 runes ("ä") around the 256 KiB boundary.
	oversizedCrashLog := strings.Repeat("Thread 0 Crashed:ä\n", 16000) // ~320 KiB

	ascSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/betaFeedbackCrashSubmissions/sub-crash-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"data": {
					"type": "betaFeedbackCrashSubmissions",
					"id": "sub-crash-1",
					"attributes": {
						"createdDate": "2026-12-12T08:20:00Z",
						"comment": "Crashed tapping Share Trip",
						"email": "direct-attr@example.com",
						"deviceModel": "iPhone16,2",
						"osVersion": "18.1.1"
					}
				}
			}`))
		case "/v1/betaFeedbackCrashSubmissions/sub-crash-1/crashLog":
			if got := r.URL.Query().Get("fields[betaCrashLogs]"); got != "logText" {
				http.Error(w, "missing fields[betaCrashLogs]=logText", http.StatusBadRequest)
				return
			}
			resp := map[string]any{
				"data": map[string]any{
					"type": "betaCrashLogs",
					"id":   "log-1",
					"attributes": map[string]any{
						"logText": oversizedCrashLog,
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ascSrv.Close()

	src, err := NewTestFlightSource(TestFlightConfig{
		BaseURL:     ascSrv.URL,
		TokenSource: ts,
		HTTPClient:  ascSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewTestFlightSource: %v", err)
	}

	sub, err := src.FetchSubmission(context.Background(), TriggerPayload{
		Project:      "polestr",
		Source:       SourceTestFlight,
		SubmissionID: "sub-crash-1",
		Kind:         KindCrash,
	})
	if err != nil {
		t.Fatalf("FetchSubmission crash failed: %v", err)
	}
	if sub.Kind != KindCrash || sub.TesterEmail != "direct-attr@example.com" {
		t.Fatalf("unexpected crash submission: %+v", sub)
	}
	if len(sub.CrashLog) == 0 || len(sub.CrashLog) > DefaultMaxCrashLogBytes {
		t.Fatalf("CrashLog byte length = %d, want (0, %d]", len(sub.CrashLog), DefaultMaxCrashLogBytes)
	}
}

func TestTestFlightSourceEnsureWebhookAndPing(t *testing.T) {
	t.Parallel()

	_, pemStr := generateTestP256KeyPEM(t)
	ts, err := NewASCTokenSource(ASCAuthConfig{
		IssuerID:   "issuer-1",
		KeyID:      "KEY1",
		PrivateKey: pemStr,
	})
	if err != nil {
		t.Fatalf("NewASCTokenSource: %v", err)
	}

	var (
		mu          sync.Mutex
		existingID  string
		existingURL string
		pingedID    string
	)

	ascSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/6845384814/webhooks":
			if existingID == "" {
				_, _ = w.Write([]byte(`{"data":[]}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"type": "webhooks",
					"id":   existingID,
					"attributes": map[string]any{
						"name": "Hatchery Feedback (polestr)",
						"url":  existingURL,
					},
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/webhooks":
			var body struct {
				Data struct {
					Attributes struct {
						EventTypes []string `json:"eventTypes"`
						Name       string   `json:"name"`
						URL        string   `json:"url"`
						Secret     string   `json:"secret"`
					} `json:"attributes"`
				} `json:"data"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if len(body.Data.Attributes.EventTypes) != 2 {
				http.Error(w, "expected 2 eventTypes", http.StatusBadRequest)
				return
			}
			existingID = "wh-created-1"
			existingURL = body.Data.Attributes.URL
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"data":{"type":"webhooks","id":"wh-created-1"}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/webhooks/wh-created-1":
			_, _ = w.Write([]byte(`{"data":{"type":"webhooks","id":"wh-created-1"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/webhookPings":
			var body struct {
				Data struct {
					Relationships struct {
						Webhook struct {
							Data struct {
								ID string `json:"id"`
							} `json:"data"`
						} `json:"webhook"`
					} `json:"relationships"`
				} `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			pingedID = body.Data.Relationships.Webhook.Data.ID
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"data":{"type":"webhookPings","id":"ping-99"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ascSrv.Close()

	src, err := NewTestFlightSource(TestFlightConfig{
		BaseURL:     ascSrv.URL,
		TokenSource: ts,
		HTTPClient:  ascSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewTestFlightSource: %v", err)
	}

	targetURL := "https://homedesktop.tailde98db.ts.net/webhooks/feedback/testflight/polestr"
	id, created, err := src.EnsureWebhook(context.Background(), "6845384814", "Hatchery Feedback (polestr)", targetURL, "sec-1")
	if err != nil {
		t.Fatalf("EnsureWebhook create failed: %v", err)
	}
	if !created || id != "wh-created-1" {
		t.Fatalf("EnsureWebhook create = (%q, %v), want (wh-created-1, true)", id, created)
	}

	// Second call updates existing webhook via PATCH.
	id2, created2, err := src.EnsureWebhook(context.Background(), "6845384814", "Hatchery Feedback (polestr)", targetURL, "sec-2")
	if err != nil {
		t.Fatalf("EnsureWebhook update failed: %v", err)
	}
	if created2 || id2 != "wh-created-1" {
		t.Fatalf("EnsureWebhook update = (%q, %v), want (wh-created-1, false)", id2, created2)
	}

	if err := src.SendWebhookPing(context.Background(), id2); err != nil {
		t.Fatalf("SendWebhookPing failed: %v", err)
	}
	if pingedID != "wh-created-1" {
		t.Fatalf("pingedID = %q, want wh-created-1", pingedID)
	}

	// Validation error branches.
	if _, err := NewTestFlightSource(TestFlightConfig{}); err == nil {
		t.Fatal("expected error when TokenSource is nil")
	}
	if _, err := NewTestFlightSource(TestFlightConfig{TokenSource: ts, BaseURL: "ftp://bad"}); err == nil {
		t.Fatal("expected error for non-http BaseURL")
	}
	if _, err := src.FetchSubmission(context.Background(), TriggerPayload{SubmissionID: "../escape"}); err == nil {
		t.Fatal("expected error for path-traversal submission_id")
	}
	if _, _, err := src.EnsureWebhook(context.Background(), "6845384814", "", targetURL, "sec"); err == nil {
		t.Fatal("expected error for empty webhook name")
	}
	if err := src.SendWebhookPing(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty webhookID")
	}
}

func TestTestFlightSourceErrorAndFallbackBranches(t *testing.T) {
	t.Parallel()

	_, pemStr := generateTestP256KeyPEM(t)
	// Raw DER base64 (not PEM-wrapped) also parses cleanly.
	block, _ := pem.Decode([]byte(pemStr))
	rawDERBase64 := base64.RawStdEncoding.EncodeToString(block.Bytes)
	ts, err := NewASCTokenSource(ASCAuthConfig{
		IssuerID:   "issuer-raw-der",
		KeyID:      "KEYDER",
		PrivateKey: rawDERBase64,
	})
	if err != nil {
		t.Fatalf("NewASCTokenSource raw DER base64: %v", err)
	}

	var calls atomic.Int32
	ascSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/betaFeedbackScreenshotSubmissions/unauth":
			calls.Add(1)
			http.Error(w, "expired jwt", http.StatusUnauthorized)
		case r.URL.Path == "/v1/betaFeedbackCrashSubmissions/null-log":
			w.Header().Set("Content-Type", "application/json")
			// Included resources without explicit relationships fallback to type matching.
			_, _ = w.Write([]byte(`{
				"data": {"type": "betaFeedbackCrashSubmissions", "id": "null-log", "attributes": {"screenshots": [{"url": ""}]}},
				"included": [
					{"type": "builds", "id": "b1", "attributes": {"version": "99", "uploadedDate": "2026-12-12T00:00:00Z"}},
					{"type": "preReleaseVersions", "id": "p1", "attributes": {"version": "1.0.0"}},
					{"type": "betaTesters", "id": "t1", "attributes": {"email": "fb@example.com", "firstName": "Grace"}}
				]
			}`))
		case r.URL.Path == "/v1/betaFeedbackCrashSubmissions/null-log/crashLog":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":null}`))
		case r.URL.Path == "/v1/apps/999/webhooks":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"wh-by-name","attributes":{"name":"Hatchery Hook","url":"https://old.example.com/hook"}}]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/webhooks/wh-by-name":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/webhookPings":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ascSrv.Close()

	src, err := NewTestFlightSource(TestFlightConfig{
		BaseURL:     ascSrv.URL,
		TokenSource: ts,
	})
	if err != nil {
		t.Fatalf("NewTestFlightSource defaults: %v", err)
	}

	if _, err := src.FetchSubmission(context.Background(), TriggerPayload{SubmissionID: "unauth"}); err == nil {
		t.Fatal("expected error on HTTP 401")
	}

	sub, err := src.FetchSubmission(context.Background(), TriggerPayload{
		SubmissionID: "null-log",
		Kind:         KindCrash,
	})
	if err != nil {
		t.Fatalf("FetchSubmission null-log: %v", err)
	}
	if sub.AppVersion != "1.0.0" || sub.BuildNumber != "99" || sub.TesterName != "Grace" || sub.CrashLog != "" {
		t.Fatalf("unexpected fallback submission: %+v", sub)
	}

	// Name-matched webhook update where PATCH returns empty data.id falls back to existing webhookID.
	whID, created, err := src.EnsureWebhook(context.Background(), "999", "hatchery hook", "https://new.example.com/hook", "sec")
	if err != nil || created || whID != "wh-by-name" {
		t.Fatalf("EnsureWebhook name match = (%q, %v, %v), want (wh-by-name, false, nil)", whID, created, err)
	}

	if err := src.SendWebhookPing(context.Background(), "wh-by-name"); err == nil {
		t.Fatal("expected error on HTTP 500 webhookPing")
	}
}
