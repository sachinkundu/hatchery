package deploy_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func syncASCFeedbackScriptPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("sync-asc-feedback.sh")
	if err != nil {
		t.Fatalf("resolve sync-asc-feedback.sh: %v", err)
	}
	return path
}

func generateTestASCKeyPair(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("x509.MarshalPKCS8PrivateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return priv, string(pemBytes)
}

func verifyES256BearerHeader(t *testing.T, authHeader, wantIssuer, wantKeyID string, pub *ecdsa.PublicKey) {
	t.Helper()
	token, ok := strings.CutPrefix(authHeader, "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		t.Fatalf("missing Bearer JWT header: %q", authHeader)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT segment count = %d, want 3", len(parts))
	}

	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode JWT header: %v", err)
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("unmarshal JWT header: %v", err)
	}
	if hdr.Alg != "ES256" || hdr.Kid != wantKeyID || hdr.Typ != "JWT" {
		t.Fatalf("unexpected JWT header: %+v", hdr)
	}

	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode JWT claims: %v", err)
	}
	var claims struct {
		Iss string `json:"iss"`
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		t.Fatalf("unmarshal JWT claims: %v", err)
	}
	if claims.Iss != wantIssuer || claims.Aud != "appstoreconnect-v1" || claims.Exp <= time.Now().Unix() {
		t.Fatalf("unexpected JWT claims: %+v", claims)
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigBytes) != 64 {
		t.Fatalf("decode ES256 signature (len=%d err=%v)", len(sigBytes), err)
	}
	rInt := new(big.Int).SetBytes(sigBytes[:32])
	sInt := new(big.Int).SetBytes(sigBytes[32:])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, digest[:], rInt, sInt) {
		t.Fatal("ES256 JWT signature verification failed")
	}
}

type hermeticASCSyncHarness struct {
	binDir        string
	etcDir        string
	systemdDir    string
	sshLogPath    string
	sysLogPath    string
	securityBin   string
	sshBin        string
	systemctlBin  string
	issuerID      string
	keyID         string
	privateKeyPEM string
}

func newHermeticASCSyncHarness(t *testing.T, privPEM string) hermeticASCSyncHarness {
	t.Helper()
	root := t.TempDir()
	h := hermeticASCSyncHarness{
		binDir:        filepath.Join(root, "bin"),
		etcDir:        filepath.Join(root, "etc-hatchery"),
		systemdDir:    filepath.Join(root, "systemd-system"),
		sshLogPath:    filepath.Join(root, "ssh.log"),
		sysLogPath:    filepath.Join(root, "systemctl.log"),
		issuerID:      "99887766-5544-3322-1100-aabbccddeeff",
		keyID:         "VOXDEZKEY9",
		privateKeyPEM: privPEM,
	}
	if err := os.MkdirAll(h.binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}

	// Simulate macOS `security find-generic-password -s <svc> -w` including hex-encoded multi-line PEM output!
	h.securityBin = filepath.Join(h.binDir, "security")
	hexP8 := hex.EncodeToString([]byte(privPEM))
	securityScript := "#!/usr/bin/env bash\nset -euo pipefail\nsvc=\"\"\nwhile [[ $# -gt 0 ]]; do\n  case \"$1\" in\n    -s) svc=\"$2\"; shift 2 ;;\n    *) shift ;;\n  esac\ndone\ncase \"$svc\" in\n  voxdez-asc-issuer-id) printf '%s\\n' '" + h.issuerID + "' ;;\n  voxdez-asc-key-id) printf '%s\\n' '" + h.keyID + "' ;;\n  voxdez-asc-private-key-p8) printf '%s\\n' '" + hexP8 + "' ;;\n  *) exit 44 ;;\nesac\n"
	if err := os.WriteFile(h.securityBin, []byte(securityScript), 0o755); err != nil {
		t.Fatalf("write fake security: %v", err)
	}

	h.systemctlBin = filepath.Join(h.binDir, "systemctl")
	systemctlScript := "#!/usr/bin/env bash\nset -euo pipefail\nprintf '%s\\n' \"$*\" >> '" + h.sysLogPath + "'\n"
	if err := os.WriteFile(h.systemctlBin, []byte(systemctlScript), 0o755); err != nil {
		t.Fatalf("write fake systemctl: %v", err)
	}

	// Fake ssh strips `<host>` and leading `sudo ` and executes the remote bash command locally against temp dirs.
	h.sshBin = filepath.Join(h.binDir, "ssh")
	sshScript := "#!/usr/bin/env bash\nset -euo pipefail\nhost=\"$1\"\nshift\nprintf 'host=%s\\n' \"$host\" >> '" + h.sshLogPath + "'\ncmd=\"$*\"\ncmd=\"${cmd#sudo }\"\neval \"$cmd\"\n"
	if err := os.WriteFile(h.sshBin, []byte(sshScript), 0o755); err != nil {
		t.Fatalf("write fake ssh: %v", err)
	}
	return h
}

func (h hermeticASCSyncHarness) env(ascAPIBaseURL string) []string {
	base := cleanLoopbackEnv()
	return append(base,
		"HATCHERY_SECURITY_BIN="+h.securityBin,
		"HATCHERY_SSH_BIN="+h.sshBin,
		"HATCHERY_TEST_ETC_DIR="+h.etcDir,
		"HATCHERY_TEST_SYSTEMD_DIR="+h.systemdDir,
		"HATCHERY_TEST_SYSTEMCTL_BIN="+h.systemctlBin,
		"HATCHERY_TEST_SKIP_CHOWN=1",
		"HATCHERY_ASC_API_BASE_URL="+ascAPIBaseURL,
	)
}

func TestSyncASCFeedbackEndToEndCreateUpdateAndPreserveSecret(t *testing.T) {
	privKey, privPEM := generateTestASCKeyPair(t)
	harness := newHermeticASCSyncHarness(t, privPEM)

	type recordedWebhook struct {
		ID         string
		Name       string
		URL        string
		Secret     string
		EventTypes []string
		Enabled    bool
		AppID      string
	}

	var (
		mu          sync.Mutex
		stored      *recordedWebhook
		createCalls int
		patchCalls  int
		pingedIDs   []string
	)

	ascSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifyES256BearerHeader(t, r.Header.Get("Authorization"), harness.issuerID, harness.keyID, &privKey.PublicKey)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/6845384814/webhooks":
			mu.Lock()
			cur := stored
			mu.Unlock()
			if cur == nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":   cur.ID,
					"type": "webhooks",
					"attributes": map[string]any{
						"name": cur.Name,
						"url":  cur.URL,
					},
				}},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/webhooks":
			var body struct {
				Data struct {
					Type       string `json:"type"`
					Attributes struct {
						Enabled    bool     `json:"enabled"`
						EventTypes []string `json:"eventTypes"`
						Name       string   `json:"name"`
						Secret     string   `json:"secret"`
						URL        string   `json:"url"`
					} `json:"attributes"`
					Relationships struct {
						App struct {
							Data struct {
								ID string `json:"id"`
							} `json:"data"`
						} `json:"app"`
					} `json:"relationships"`
				} `json:"data"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create webhook: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			mu.Lock()
			createCalls++
			stored = &recordedWebhook{
				ID:         "wh-polestr-1",
				Name:       body.Data.Attributes.Name,
				URL:        body.Data.Attributes.URL,
				Secret:     body.Data.Attributes.Secret,
				EventTypes: body.Data.Attributes.EventTypes,
				Enabled:    body.Data.Attributes.Enabled,
				AppID:      body.Data.Relationships.App.Data.ID,
			}
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"id": "wh-polestr-1", "type": "webhooks"},
			})

		case r.Method == http.MethodPatch && r.URL.Path == "/v1/webhooks/wh-polestr-1":
			var body struct {
				Data struct {
					ID         string `json:"id"`
					Attributes struct {
						Enabled    bool     `json:"enabled"`
						EventTypes []string `json:"eventTypes"`
						Name       string   `json:"name"`
						Secret     string   `json:"secret"`
						URL        string   `json:"url"`
					} `json:"attributes"`
				} `json:"data"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode update webhook: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			mu.Lock()
			patchCalls++
			if stored != nil {
				stored.Secret = body.Data.Attributes.Secret
				stored.URL = body.Data.Attributes.URL
				stored.EventTypes = body.Data.Attributes.EventTypes
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"id": "wh-polestr-1", "type": "webhooks"},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/webhookPings":
			var body struct {
				Data struct {
					Type          string `json:"type"`
					Relationships struct {
						Webhook struct {
							Data struct {
								ID string `json:"id"`
							} `json:"data"`
						} `json:"webhook"`
					} `json:"relationships"`
				} `json:"data"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode webhookPing: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			mu.Lock()
			pingedIDs = append(pingedIDs, body.Data.Relationships.Webhook.Data.ID)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"id": "ping-1", "type": "webhookPings"},
			})

		default:
			t.Errorf("unexpected ASC request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer ascSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Run 1: Initial provisioning + POST /v1/webhooks + POST /v1/webhookPings.
	cmd1 := exec.CommandContext(
		ctx,
		syncASCFeedbackScriptPath(t),
		"--project", "Polestr",
		"--app-id", "6845384814",
		"--host", "test-homedesktop",
		"--webhook-base-url", "https://homedesktop.tailde98db.ts.net/",
		"--allow-loopback-http-for-tests",
	)
	cmd1.Env = harness.env(ascSrv.URL)
	out1, err := cmd1.CombinedOutput()
	if err != nil {
		t.Fatalf("run 1 failed: %v\noutput:\n%s", err, string(out1))
	}

	// Verify 0600 credentials installed on host.
	for _, secretName := range []string{"asc-issuer-id", "asc-key-id", "asc-private-key-p8", "asc-polestr-webhook-secret"} {
		p := filepath.Join(harness.etcDir, secretName)
		info, statErr := os.Stat(p)
		if statErr != nil {
			t.Fatalf("stat %s: %v", p, statErr)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s mode = %04o, want 0600", secretName, perm)
		}
	}
	installedSecretBytes, err := os.ReadFile(filepath.Join(harness.etcDir, "asc-polestr-webhook-secret"))
	if err != nil {
		t.Fatalf("read installed webhook secret: %v", err)
	}
	firstSecret := strings.TrimSpace(string(installedSecretBytes))
	if len(firstSecret) != 64 {
		t.Fatalf("installed webhook secret len = %d, want 64 hex chars", len(firstSecret))
	}

	// Verify 0644 systemd drop-ins.
	for _, unit := range []string{"hatchery.service.d", "hatchery-staging.service.d", "hatchery-linear.service.d"} {
		dropinPath := filepath.Join(harness.systemdDir, unit, "asc-feedback.conf")
		info, statErr := os.Stat(dropinPath)
		if statErr != nil {
			t.Fatalf("stat %s: %v", dropinPath, statErr)
		}
		if perm := info.Mode().Perm(); perm != 0o644 {
			t.Fatalf("%s mode = %04o, want 0644", dropinPath, perm)
		}
		rawDropin, readErr := os.ReadFile(dropinPath)
		if readErr != nil {
			t.Fatalf("read %s: %v", dropinPath, readErr)
		}
		text := string(rawDropin)
		if unit == "hatchery-linear.service.d" {
			if !strings.Contains(text, "LoadCredential=asc-polestr-webhook-secret:/etc/hatchery/asc-polestr-webhook-secret") {
				t.Fatalf("linear drop-in missing webhook secret credential:\n%s", text)
			}
		} else {
			for _, cred := range []string{"asc-issuer-id", "asc-key-id", "asc-private-key-p8"} {
				if !strings.Contains(text, "LoadCredential="+cred+":/etc/hatchery/"+cred) {
					t.Fatalf("%s missing %s:\n%s", unit, cred, text)
				}
			}
		}
	}

	// Verify systemctl daemon-reload and service restarts.
	sysLogBytes, err := os.ReadFile(harness.sysLogPath)
	if err != nil {
		t.Fatalf("read systemctl log: %v", err)
	}
	sysLog := string(sysLogBytes)
	if !strings.Contains(sysLog, "daemon-reload") ||
		!strings.Contains(sysLog, "restart hatchery-linear.service hatchery-staging.service hatchery.service") {
		t.Fatalf("unexpected systemctl invocations:\n%s", sysLog)
	}

	// Verify ASC webhook registration & secret match + ZERO secret echo.
	mu.Lock()
	gotWebhook := *stored
	gotCreates := createCalls
	gotPings := slices.Clone(pingedIDs)
	mu.Unlock()
	if gotCreates != 1 || gotWebhook.AppID != "6845384814" ||
		gotWebhook.URL != "https://homedesktop.tailde98db.ts.net/webhooks/feedback/testflight/polestr" ||
		gotWebhook.Secret != firstSecret {
		t.Fatalf("unexpected created webhook: %+v (want secret match=%v)", gotWebhook, gotWebhook.Secret == firstSecret)
	}
	wantEvents := []string{"BETA_FEEDBACK_SCREENSHOT_SUBMISSION_CREATED", "BETA_FEEDBACK_CRASH_SUBMISSION_CREATED"}
	if !slices.Equal(gotWebhook.EventTypes, wantEvents) {
		t.Fatalf("EventTypes = %v, want %v", gotWebhook.EventTypes, wantEvents)
	}
	if !slices.Equal(gotPings, []string{"wh-polestr-1"}) {
		t.Fatalf("pingedIDs = %v, want [wh-polestr-1]", gotPings)
	}
	for _, secretVal := range []string{harness.issuerID, harness.keyID, firstSecret, "BEGIN PRIVATE KEY"} {
		if strings.Contains(string(out1), secretVal) {
			t.Fatalf("script output leaked secret material %q", secretVal)
		}
	}

	// Run 2: Re-running preserves existing webhook secret and PATCHes existing ASC webhook.
	cmd2 := exec.CommandContext(
		ctx,
		syncASCFeedbackScriptPath(t),
		"--project=polestr",
		"--app-id=6845384814",
		"--allow-loopback-http-for-tests",
		"test-homedesktop",
	)
	cmd2.Env = harness.env(ascSrv.URL)
	out2, err := cmd2.CombinedOutput()
	if err != nil {
		t.Fatalf("run 2 failed: %v\noutput:\n%s", err, string(out2))
	}
	secondSecretBytes, err := os.ReadFile(filepath.Join(harness.etcDir, "asc-polestr-webhook-secret"))
	if err != nil {
		t.Fatalf("read preserved webhook secret: %v", err)
	}
	if strings.TrimSpace(string(secondSecretBytes)) != firstSecret {
		t.Fatal("expected existing /etc/hatchery/asc-polestr-webhook-secret to be preserved on re-run")
	}
	mu.Lock()
	gotPatches := patchCalls
	gotPings2 := len(pingedIDs)
	mu.Unlock()
	if gotPatches != 1 || gotPings2 != 2 {
		t.Fatalf("patches=%d pings=%d, want 1 patch and 2 total pings", gotPatches, gotPings2)
	}

	// Run 3: Second project with --skip-webhook preserves first project's LoadCredential= in hatchery-linear drop-in.
	cmd3 := exec.CommandContext(
		ctx,
		syncASCFeedbackScriptPath(t),
		"--project", "hatchery-ios-test",
		"--app-id", "12345678",
		"--skip-webhook",
	)
	cmd3.Env = harness.env(ascSrv.URL)
	if out3, err := cmd3.CombinedOutput(); err != nil {
		t.Fatalf("run 3 (--skip-webhook) failed: %v\noutput:\n%s", err, string(out3))
	}
	linearDropinBytes, err := os.ReadFile(filepath.Join(harness.systemdDir, "hatchery-linear.service.d", "asc-feedback.conf"))
	if err != nil {
		t.Fatalf("read merged linear drop-in: %v", err)
	}
	linearDropin := string(linearDropinBytes)
	if !strings.Contains(linearDropin, "LoadCredential=asc-polestr-webhook-secret:") ||
		!strings.Contains(linearDropin, "LoadCredential=asc-hatchery-ios-test-webhook-secret:") {
		t.Fatalf("expected merged LoadCredential lines for both projects:\n%s", linearDropin)
	}
}

func TestSyncASCFeedbackDryRunHelpAndValidation(t *testing.T) {
	_, privPEM := generateTestASCKeyPair(t)
	harness := newHermeticASCSyncHarness(t, privPEM)

	var apiCalled atomic.Bool
	ascSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		apiCalled.Store(true)
		http.Error(w, "unexpected call", http.StatusInternalServerError)
	}))
	defer ascSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// --help exits 0 without touching Keychain or SSH.
	helpCmd := exec.CommandContext(ctx, syncASCFeedbackScriptPath(t), "--help")
	helpOut, err := helpCmd.CombinedOutput()
	if err != nil || !strings.Contains(string(helpOut), "Usage: ./deploy/sync-asc-feedback.sh") {
		t.Fatalf("--help failed: err=%v out=%s", err, string(helpOut))
	}

	// --dry-run validates Keychain + ES256 key without touching SSH or ASC API and leaks zero secrets.
	dryCmd := exec.CommandContext(
		ctx,
		syncASCFeedbackScriptPath(t),
		"--dry-run",
		"--allow-loopback-http-for-tests",
	)
	dryCmd.Env = harness.env(ascSrv.URL)
	dryOut, err := dryCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("--dry-run failed: %v\noutput:\n%s", err, string(dryOut))
	}
	if apiCalled.Load() {
		t.Fatal("ASC API must not be called during --dry-run")
	}
	if _, statErr := os.Stat(harness.sshLogPath); !os.IsNotExist(statErr) {
		t.Fatal("SSH must not be called during --dry-run")
	}
	for _, secretVal := range []string{harness.issuerID, harness.keyID, "BEGIN PRIVATE KEY"} {
		if strings.Contains(string(dryOut), secretVal) {
			t.Fatalf("--dry-run leaked secret %q", secretVal)
		}
	}

	// Non-HTTPS webhook URL rejected without test flag.
	httpCmd := exec.CommandContext(
		ctx,
		syncASCFeedbackScriptPath(t),
		"--webhook-base-url", "http://insecure.example.com",
		"--dry-run",
	)
	httpCmd.Env = harness.env("https://api.appstoreconnect.apple.com")
	if out, err := httpCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "https://") {
		t.Fatalf("expected non-HTTPS webhook-base-url rejection, err=%v out=%s", err, string(out))
	}

	// Invalid --project and --app-id rejected.
	badProj := exec.CommandContext(ctx, syncASCFeedbackScriptPath(t), "--project", "../bad")
	if err := badProj.Run(); err == nil {
		t.Fatal("expected invalid --project to fail")
	}
	badApp := exec.CommandContext(ctx, syncASCFeedbackScriptPath(t), "--app-id", "not-numeric")
	if err := badApp.Run(); err == nil {
		t.Fatal("expected invalid --app-id to fail")
	}
}
