#!/usr/bin/env bash
set -euo pipefail

umask 077

usage() {
    cat <<'EOF'
Usage: ./deploy/sync-asc-feedback.sh [options] [host]

Read VOXDEZ App Store Connect API credentials (voxdez-asc-issuer-id,
voxdez-asc-key-id, voxdez-asc-private-key-p8) from macOS Keychain without
echoing secrets, provision root-only 0600 /etc/hatchery/asc-* credentials and
systemd LoadCredential= drop-ins on the Hatchery host (default: homedesktop),
and idempotently register + ping the App Store Connect TestFlight feedback
webhook.

Options:
  --project <name>                 Target Hatchery project slug (default: polestr)
  --app-id <id>                    Numeric App Store Connect App ID (default: 6845384814)
  --host <ssh-host>                SSH target host (default: homedesktop)
  --webhook-base-url <url>         Public Tailscale Funnel base URL
                                   (default: https://homedesktop.tailde98db.ts.net)
  --skip-webhook                   Provision host credentials/drop-ins only; skip ASC webhook API
  --dry-run                        Validate Keychain credentials and print planned actions without
                                   touching the remote host or App Store Connect
  --allow-loopback-http-for-tests  Allow http://127.0.0.1 and http://localhost URLs (tests only)
  -h, --help                       Show this help message
EOF
}

project="polestr"
app_id="6845384814"
host="homedesktop"
host_set=0
webhook_base_url="https://homedesktop.tailde98db.ts.net"
asc_api_base_url="${HATCHERY_ASC_API_BASE_URL:-https://api.appstoreconnect.apple.com}"
skip_webhook=0
dry_run=0
allow_loopback_http=0

while [[ $# -gt 0 ]]; do
    case "$1" in
        -h|--help)
            usage
            exit 0
            ;;
        --project)
            if [[ $# -lt 2 ]]; then
                echo "missing value for --project" >&2
                exit 2
            fi
            project="$2"
            shift 2
            ;;
        --project=*)
            project="${1#*=}"
            shift
            ;;
        --app-id)
            if [[ $# -lt 2 ]]; then
                echo "missing value for --app-id" >&2
                exit 2
            fi
            app_id="$2"
            shift 2
            ;;
        --app-id=*)
            app_id="${1#*=}"
            shift
            ;;
        --host)
            if [[ $# -lt 2 ]]; then
                echo "missing value for --host" >&2
                exit 2
            fi
            host="$2"
            host_set=1
            shift 2
            ;;
        --host=*)
            host="${1#*=}"
            host_set=1
            shift
            ;;
        --webhook-base-url)
            if [[ $# -lt 2 ]]; then
                echo "missing value for --webhook-base-url" >&2
                exit 2
            fi
            webhook_base_url="$2"
            shift 2
            ;;
        --webhook-base-url=*)
            webhook_base_url="${1#*=}"
            shift
            ;;
        --skip-webhook)
            skip_webhook=1
            shift
            ;;
        --dry-run)
            dry_run=1
            shift
            ;;
        --allow-loopback-http-for-tests)
            allow_loopback_http=1
            shift
            ;;
        --)
            shift
            if [[ $# -gt 1 ]]; then
                echo "unexpected extra arguments: $*" >&2
                exit 2
            fi
            if [[ $# -eq 1 ]]; then
                if [[ "$host_set" -ne 0 ]]; then
                    echo "unexpected extra argument: $1" >&2
                    exit 2
                fi
                host="$1"
                host_set=1
            fi
            break
            ;;
        -*)
            echo "unknown option: $1" >&2
            usage >&2
            exit 2
            ;;
        *)
            if [[ "$host_set" -ne 0 ]]; then
                echo "unexpected extra argument: $1" >&2
                exit 2
            fi
            host="$1"
            host_set=1
            shift
            ;;
    esac
done

project=$(printf '%s' "$project" | tr '[:upper:]' '[:lower:]')
if [[ ! "$project" =~ ^[a-z0-9][a-z0-9_-]{0,63}$ ]]; then
    echo "invalid --project slug: $project (expected lowercase alphanumeric/hyphen/underscore)" >&2
    exit 2
fi

if [[ ! "$app_id" =~ ^[0-9]{4,32}$ ]]; then
    echo "invalid --app-id: $app_id (expected numeric App Store Connect App ID)" >&2
    exit 2
fi

if [[ -z "$host" ]]; then
    echo "--host must not be empty" >&2
    exit 2
fi

webhook_base_url="${webhook_base_url%/}"
if [[ -z "$webhook_base_url" ]]; then
    echo "--webhook-base-url must not be empty" >&2
    exit 2
fi

webhook_url="${webhook_base_url}/webhooks/feedback/testflight/${project}"
webhook_cred_name="asc-${project}-webhook-secret"

tmp_dir=$(mktemp -d)
trap 'rm -rf -- "$tmp_dir"' EXIT

security_bin="${HATCHERY_SECURITY_BIN:-security}"
ssh_bin="${HATCHERY_SSH_BIN:-ssh}"
go_bin="${HATCHERY_GO_BIN:-go}"

read_keychain_secret() {
    local service_name="$1"
    local env_override_name="$2"
    local dest_file="$3"

    if [[ -n "${!env_override_name:-}" ]]; then
        printf '%s' "${!env_override_name}" > "$dest_file"
    else
        if ! "$security_bin" find-generic-password -s "$service_name" -w > "$dest_file" 2>/dev/null; then
            echo "missing macOS Keychain item '${service_name}' (store via Bitwarden -> Keychain flow first)" >&2
            exit 1
        fi
    fi
    chmod 0600 "$dest_file"
    if [[ ! -s "$dest_file" ]]; then
        echo "Keychain item '${service_name}' is empty" >&2
        exit 1
    fi
}

issuer_file="$tmp_dir/asc-issuer-id"
key_id_file="$tmp_dir/asc-key-id"
p8_raw_file="$tmp_dir/asc-private-key-p8.raw"
p8_norm_file="$tmp_dir/asc-private-key-p8"
candidate_secret_file="$tmp_dir/candidate-webhook-secret"
effective_secret_file="$tmp_dir/effective-webhook-secret"
remote_bundle_file="$tmp_dir/remote-bundle.tar"

read_keychain_secret "voxdez-asc-issuer-id" "HATCHERY_ASC_ISSUER_ID_OVERRIDE" "$issuer_file"
read_keychain_secret "voxdez-asc-key-id" "HATCHERY_ASC_KEY_ID_OVERRIDE" "$key_id_file"
read_keychain_secret "voxdez-asc-private-key-p8" "HATCHERY_ASC_PRIVATE_KEY_P8_OVERRIDE" "$p8_raw_file"

cat > "$tmp_dir/asc_helper.go" <<'GO'
package main

import (
	"bytes"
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
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func main() {
	mode := flag.String("mode", "", "prepare or sync-webhook")
	issuerPath := flag.String("issuer-file", "", "path to issuer id file")
	keyIDPath := flag.String("key-id-file", "", "path to key id file")
	p8InPath := flag.String("p8-in", "", "path to raw p8 file")
	p8OutPath := flag.String("p8-out", "", "path to normalized p8 PEM file")
	secretPath := flag.String("secret-file", "", "path to webhook secret file")
	appID := flag.String("app-id", "", "App Store Connect App ID")
	project := flag.String("project", "", "Hatchery project slug")
	webhookURL := flag.String("webhook-url", "", "Target webhook URL")
	apiBaseURL := flag.String("api-base-url", "https://api.appstoreconnect.apple.com", "ASC API base URL")
	skipWebhook := flag.Bool("skip-webhook", false, "Skip webhook URL validation when --skip-webhook is set")
	allowLoopback := flag.Bool("allow-loopback-http", false, "Allow loopback http:// for hermetic tests")
	flag.Parse()

	if err := run(*mode, *issuerPath, *keyIDPath, *p8InPath, *p8OutPath, *secretPath, *appID, *project, *webhookURL, *apiBaseURL, *skipWebhook, *allowLoopback); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(
	mode, issuerPath, keyIDPath, p8InPath, p8OutPath, secretPath string,
	appID, project, webhookURL, apiBaseURL string,
	skipWebhook, allowLoopback bool,
) error {
	var cleanWebhookURL, cleanAPIBase string
	if !skipWebhook || mode == "sync-webhook" {
		var err error
		cleanWebhookURL, err = validateEndpointURL(webhookURL, "webhook-base-url", allowLoopback)
		if err != nil {
			return err
		}
		cleanAPIBase, err = validateEndpointURL(strings.TrimRight(strings.TrimSpace(apiBaseURL), "/"), "asc-api-base-url", allowLoopback)
		if err != nil {
			return err
		}
	}
	issuerID, err := readTrimmedSecret(issuerPath, "voxdez-asc-issuer-id")
	if err != nil {
		return err
	}
	keyID, err := readTrimmedSecret(keyIDPath, "voxdez-asc-key-id")
	if err != nil {
		return err
	}

	switch mode {
	case "prepare":
		rawKey, err := readTrimmedSecret(p8InPath, "voxdez-asc-private-key-p8")
		if err != nil {
			return err
		}
		ecKey, err := parseP256PrivateKey(rawKey)
		if err != nil {
			return err
		}
		der, err := x509.MarshalPKCS8PrivateKey(ecKey)
		if err != nil {
			return fmt.Errorf("marshal normalized PKCS#8 key: %w", err)
		}
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		if err := os.WriteFile(p8OutPath, pemBytes, 0o600); err != nil {
			return fmt.Errorf("write normalized private key: %w", err)
		}
		if err := os.WriteFile(issuerPath, []byte(issuerID+"\n"), 0o600); err != nil {
			return fmt.Errorf("write normalized issuer id: %w", err)
		}
		if err := os.WriteFile(keyIDPath, []byte(keyID+"\n"), 0o600); err != nil {
			return fmt.Errorf("write normalized key id: %w", err)
		}
		var randSecret [32]byte
		if _, err := rand.Read(randSecret[:]); err != nil {
			return fmt.Errorf("generate webhook secret: %w", err)
		}
		hexSecret := hex.EncodeToString(randSecret[:]) + "\n"
		if err := os.WriteFile(secretPath, []byte(hexSecret), 0o600); err != nil {
			return fmt.Errorf("write candidate webhook secret: %w", err)
		}
		// Verify ES256 signing works before touching remote host.
		if _, err := mintASCJWT(issuerID, keyID, ecKey, time.Now().UTC()); err != nil {
			return err
		}
		return nil

	case "sync-webhook":
		normKey, err := readTrimmedSecret(p8InPath, "normalized private key")
		if err != nil {
			return err
		}
		ecKey, err := parseP256PrivateKey(normKey)
		if err != nil {
			return err
		}
		webhookSecret, err := readTrimmedSecret(secretPath, "effective webhook secret")
		if err != nil {
			return err
		}
		if len(webhookSecret) < 32 {
			return errors.New("effective remote webhook secret is unexpectedly short")
		}
		jwt, err := mintASCJWT(issuerID, keyID, ecKey, time.Now().UTC())
		if err != nil {
			return err
		}
		return ensureAndPingASCWebhook(cleanAPIBase, jwt, appID, project, cleanWebhookURL, webhookSecret)

	default:
		return fmt.Errorf("unsupported helper mode %q", mode)
	}
}

func validateEndpointURL(raw, label string, allowLoopback bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%s must not be empty", label)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("%s must be a valid absolute URL", label)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme == "https" {
		return u.String(), nil
	}
	if scheme == "http" && allowLoopback && (host == "127.0.0.1" || host == "localhost" || host == "::1") {
		return u.String(), nil
	}
	return "", fmt.Errorf("%s must use https:// (got scheme %q)", label, scheme)
}

func readTrimmedSecret(path, label string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", label, err)
	}
	val := strings.TrimSpace(string(raw))
	if val == "" {
		return "", fmt.Errorf("%s is empty", label)
	}
	return val, nil
}

func parseP256PrivateKey(raw string) (*ecdsa.PrivateKey, error) {
	der, err := decodePrivateKeyDER(raw)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		if ecKey, ecErr := x509.ParseECPrivateKey(der); ecErr == nil {
			parsed = ecKey
		} else {
			return nil, errors.New("voxdez-asc-private-key-p8 is not a valid PKCS#8 ECDSA P-256 key")
		}
	}
	ecKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || ecKey.Curve != elliptic.P256() {
		return nil, errors.New("voxdez-asc-private-key-p8 must be an ECDSA P-256 private key")
	}
	return ecKey, nil
}

func decodePrivateKeyDER(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	// Handle macOS Keychain hex-encoded multi-line secrets from `security find-generic-password -w`.
	if len(trimmed)%2 == 0 && isHexString(trimmed) {
		if hexBytes, err := hex.DecodeString(trimmed); err == nil && strings.Contains(string(hexBytes), "-----BEGIN") {
			trimmed = strings.TrimSpace(string(hexBytes))
		}
	}
	normalized := trimmed
	if strings.Contains(normalized, "-----BEGIN") && !strings.Contains(normalized, "\n") {
		normalized = strings.ReplaceAll(normalized, `\n`, "\n")
	}
	if block, _ := pem.Decode([]byte(normalized)); block != nil {
		return block.Bytes, nil
	}
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, trimmed)
	decoded, err := base64.StdEncoding.DecodeString(compact)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(compact)
		if err != nil {
			return nil, errors.New("voxdez-asc-private-key-p8 is neither valid PEM nor base64-encoded PKCS#8")
		}
	}
	if block, _ := pem.Decode(decoded); block != nil {
		return block.Bytes, nil
	}
	return decoded, nil
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func mintASCJWT(issuerID, keyID string, key *ecdsa.PrivateKey, now time.Time) (string, error) {
	headerJSON, err := json.Marshal(map[string]string{
		"alg": "ES256",
		"kid": keyID,
		"typ": "JWT",
	})
	if err != nil {
		return "", err
	}
	claimsJSON, err := json.Marshal(map[string]any{
		"iss": issuerID,
		"iat": now.Add(-10 * time.Second).Unix(),
		"exp": now.Add(15 * time.Minute).Unix(),
		"aud": "appstoreconnect-v1",
	})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign ES256 JWT: %w", err)
	}
	var sig [64]byte
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig[:]), nil
}

func ensureAndPingASCWebhook(apiBase, jwt, appID, project, webhookURL, secret string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 20 * time.Second}

	webhookName := "Hatchery Feedback (" + project + ")"
	eventTypes := []string{
		"BETA_FEEDBACK_SCREENSHOT_SUBMISSION_CREATED",
		"BETA_FEEDBACK_CRASH_SUBMISSION_CREATED",
	}

	existingID, err := findExistingWebhook(ctx, client, apiBase, jwt, appID, webhookName, webhookURL)
	if err != nil {
		return err
	}

	var (
		webhookID string
		action    string
	)
	if existingID == "" {
		action = "created"
		reqBody := map[string]any{
			"data": map[string]any{
				"type": "webhooks",
				"attributes": map[string]any{
					"enabled":    true,
					"eventTypes": eventTypes,
					"name":       webhookName,
					"secret":     secret,
					"url":        webhookURL,
				},
				"relationships": map[string]any{
					"app": map[string]any{
						"data": map[string]string{
							"type": "apps",
							"id":   appID,
						},
					},
				},
			},
		}
		raw, err := doASCJSON(ctx, client, apiBase, jwt, http.MethodPost, "/v1/webhooks", reqBody)
		if err != nil {
			return fmt.Errorf("create App Store Connect webhook: %w", err)
		}
		webhookID, err = extractDataID(raw)
		if err != nil {
			return fmt.Errorf("create App Store Connect webhook: %w", err)
		}
	} else {
		action = "updated"
		reqBody := map[string]any{
			"data": map[string]any{
				"type": "webhooks",
				"id":   existingID,
				"attributes": map[string]any{
					"enabled":    true,
					"eventTypes": eventTypes,
					"name":       webhookName,
					"secret":     secret,
					"url":        webhookURL,
				},
			},
		}
		raw, err := doASCJSON(ctx, client, apiBase, jwt, http.MethodPatch, "/v1/webhooks/"+url.PathEscape(existingID), reqBody)
		if err != nil {
			return fmt.Errorf("update App Store Connect webhook %s: %w", existingID, err)
		}
		if parsedID, idErr := extractDataID(raw); idErr == nil && parsedID != "" {
			webhookID = parsedID
		} else {
			webhookID = existingID
		}
	}

	pingBody := map[string]any{
		"data": map[string]any{
			"type": "webhookPings",
			"relationships": map[string]any{
				"webhook": map[string]any{
					"data": map[string]string{
						"type": "webhooks",
						"id":   webhookID,
					},
				},
			},
		},
	}
	if _, err := doASCJSON(ctx, client, apiBase, jwt, http.MethodPost, "/v1/webhookPings", pingBody); err != nil {
		return fmt.Errorf("trigger App Store Connect webhook ping for %s: %w", webhookID, err)
	}
	fmt.Printf("App Store Connect webhook %s (id=%s, app_id=%s, url=%s) and verified webhookPing HTTP 2xx.\n",
		action, webhookID, appID, webhookURL)
	return nil
}

func findExistingWebhook(
	ctx context.Context,
	client *http.Client,
	apiBase, jwt, appID, name, webhookURL string,
) (string, error) {
	raw, err := doASCJSON(ctx, client, apiBase, jwt, http.MethodGet, "/v1/apps/"+url.PathEscape(appID)+"/webhooks", nil)
	if err != nil {
		return "", fmt.Errorf("list App Store Connect webhooks for app %s: %w", appID, err)
	}
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Name string `json:"name"`
				URL  string `json:"url"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("decode App Store Connect webhooks list: %w", err)
	}
	var byName string
	for _, item := range resp.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if strings.TrimSpace(item.Attributes.URL) == webhookURL {
			return id, nil
		}
		if byName == "" && strings.EqualFold(strings.TrimSpace(item.Attributes.Name), name) {
			byName = id
		}
	}
	return byName, nil
}

func doASCJSON(
	ctx context.Context,
	client *http.Client,
	apiBase, jwt, method, path string,
	payload any,
) ([]byte, error) {
	var bodyReader io.Reader = http.NoBody
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiBase+path, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 400 {
			snippet = snippet[:400] + "..."
		}
		if snippet == "" {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}
	return raw, nil
}

func extractDataID(raw []byte) (string, error) {
	var parsed struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	id := strings.TrimSpace(parsed.Data.ID)
	if id == "" {
		return "", errors.New("response missing data.id")
	}
	return id, nil
}
GO

helper_common_args=(
    -issuer-file "$issuer_file"
    -key-id-file "$key_id_file"
    -app-id "$app_id"
    -project "$project"
    -webhook-url "$webhook_url"
    -api-base-url "$asc_api_base_url"
)
if [[ "$allow_loopback_http" -eq 1 ]]; then
    helper_common_args+=(-allow-loopback-http)
fi
if [[ "$skip_webhook" -eq 1 ]]; then
    helper_common_args+=(-skip-webhook)
fi

"$go_bin" run "$tmp_dir/asc_helper.go" \
    -mode prepare \
    -p8-in "$p8_raw_file" \
    -p8-out "$p8_norm_file" \
    -secret-file "$candidate_secret_file" \
    "${helper_common_args[@]}"

if [[ "$dry_run" -eq 1 ]]; then
    cat <<EOF
Dry-run passed: validated macOS Keychain App Store Connect credentials and ES256 signing key.
Planned actions (not executed):
  Host:              ${host}
  Project:           ${project}
  App ID:            ${app_id}
  Credentials:       /etc/hatchery/asc-issuer-id (0600)
                     /etc/hatchery/asc-key-id (0600)
                     /etc/hatchery/asc-private-key-p8 (0600)
                     /etc/hatchery/${webhook_cred_name} (0600, preserve existing or generate 32-byte hex)
  Systemd drop-ins:  /etc/systemd/system/hatchery.service.d/asc-feedback.conf (0644)
                     /etc/systemd/system/hatchery-staging.service.d/asc-feedback.conf (0644)
                     /etc/systemd/system/hatchery-linear.service.d/asc-feedback.conf (0644)
  ASC Webhook URL:   ${webhook_url} (skip_webhook=${skip_webhook})
EOF
    exit 0
fi

COPYFILE_DISABLE=1 tar -cf "$remote_bundle_file" -C "$tmp_dir" \
    asc-issuer-id \
    asc-key-id \
    asc-private-key-p8 \
    candidate-webhook-secret

remote_script=$(cat <<EOF
set -euo pipefail
umask 077

etc_dir="\${HATCHERY_TEST_ETC_DIR:-/etc/hatchery}"
systemd_dir="\${HATCHERY_TEST_SYSTEMD_DIR:-/etc/systemd/system}"
systemctl_bin="\${HATCHERY_TEST_SYSTEMCTL_BIN:-systemctl}"
skip_chown="\${HATCHERY_TEST_SKIP_CHOWN:-0}"

stage_dir=\$(mktemp -d)
trap 'rm -rf -- "\$stage_dir"' EXIT
tar -xf - -C "\$stage_dir"

install -d -m 0700 "\$etc_dir"

install_secret_0600() {
    local src="\$1"
    local dst="\$2"
    test -s "\$src"
    cp "\$src" "\${dst}.tmp"
    if [[ "\$skip_chown" != "1" ]]; then
        chown root:root "\${dst}.tmp"
    fi
    chmod 0600 "\${dst}.tmp"
    mv "\${dst}.tmp" "\$dst"
}

install_secret_0600 "\$stage_dir/asc-issuer-id" "\$etc_dir/asc-issuer-id"
install_secret_0600 "\$stage_dir/asc-key-id" "\$etc_dir/asc-key-id"
install_secret_0600 "\$stage_dir/asc-private-key-p8" "\$etc_dir/asc-private-key-p8"

webhook_secret_path="\$etc_dir/${webhook_cred_name}"
if [[ -s "\$webhook_secret_path" ]]; then
    if [[ "\$skip_chown" != "1" ]]; then
        chown root:root "\$webhook_secret_path"
    fi
    chmod 0600 "\$webhook_secret_path"
else
    install_secret_0600 "\$stage_dir/candidate-webhook-secret" "\$webhook_secret_path"
fi

install_dropin_0644() {
    local unit_dir="\$1"
    local content="\$2"
    install -d -m 0755 "\$unit_dir"
    local target="\${unit_dir}/asc-feedback.conf"
    printf '%s\n' "\$content" > "\${target}.tmp"
    if [[ "\$skip_chown" != "1" ]]; then
        chown root:root "\${target}.tmp"
    fi
    chmod 0644 "\${target}.tmp"
    mv "\${target}.tmp" "\$target"
}

worker_dropin=\$(cat <<'DROPIN'
[Service]
LoadCredential=asc-issuer-id:/etc/hatchery/asc-issuer-id
LoadCredential=asc-key-id:/etc/hatchery/asc-key-id
LoadCredential=asc-private-key-p8:/etc/hatchery/asc-private-key-p8
DROPIN
)

install_dropin_0644 "\$systemd_dir/hatchery.service.d" "\$worker_dropin"
install_dropin_0644 "\$systemd_dir/hatchery-staging.service.d" "\$worker_dropin"

linear_unit_dir="\$systemd_dir/hatchery-linear.service.d"
linear_existing=""
if [[ -f "\$linear_unit_dir/asc-feedback.conf" ]]; then
    linear_existing=\$(grep -E '^LoadCredential=asc-[a-z0-9_-]+-webhook-secret:' "\$linear_unit_dir/asc-feedback.conf" | grep -v "^LoadCredential=${webhook_cred_name}:" || true)
fi
linear_line="LoadCredential=${webhook_cred_name}:/etc/hatchery/${webhook_cred_name}"
if [[ -n "\$linear_existing" ]]; then
    linear_dropin=\$(printf '[Service]\n%s\n%s' "\$linear_existing" "\$linear_line")
else
    linear_dropin=\$(printf '[Service]\n%s' "\$linear_line")
fi
install_dropin_0644 "\$linear_unit_dir" "\$linear_dropin"

"\$systemctl_bin" daemon-reload >&2
"\$systemctl_bin" restart hatchery-linear.service hatchery-staging.service hatchery.service >&2
"\$systemctl_bin" is-active --quiet hatchery-linear.service hatchery-staging.service hatchery.service >&2

echo "Provisioned /etc/hatchery/asc-* credentials, systemd drop-ins, and restarted services on ${host}." >&2
cat "\$webhook_secret_path"
EOF
)

"$ssh_bin" "$host" "sudo bash -euo pipefail -c $(printf '%q' "$remote_script")" \
    < "$remote_bundle_file" > "$effective_secret_file"
chmod 0600 "$effective_secret_file"

if [[ ! -s "$effective_secret_file" ]]; then
    echo "failed to retrieve effective webhook secret from ${host}" >&2
    exit 1
fi

if [[ "$skip_webhook" -eq 1 ]]; then
    echo "Skipped App Store Connect webhook registration (--skip-webhook)."
    exit 0
fi

"$go_bin" run "$tmp_dir/asc_helper.go" \
    -mode sync-webhook \
    -p8-in "$p8_norm_file" \
    -secret-file "$effective_secret_file" \
    "${helper_common_args[@]}"
