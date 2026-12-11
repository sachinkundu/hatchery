#!/usr/bin/env bash
set -euo pipefail

umask 077

usage() {
    cat <<'EOF'
Usage: ./deploy/sync-mobbin-oauth.sh [options] [host]

Authorize a dedicated "Hatchery Runner" Mobbin MCP OAuth session using
RFC 9728 / RFC 8414 / RFC 7591 dynamic client registration and OAuth 2.1 PKCE
(S256), then install the resulting bundle on the Hatchery host (default:
homedesktop) without touching Antigravity Desktop's macOS Keychain session.

Options:
  --protected-resource-url <url>   OAuth protected resource metadata URL
                                   (default: https://api.mobbin.com/.well-known/oauth-protected-resource/mcp)
  --timeout <seconds>              Seconds to wait for loopback callback (default: 300)
  --no-open                        Do not open the authorize URL automatically
  --dry-run-out <path>             Write 0600 JSON bundle locally and exit without SSH
  --allow-loopback-http-for-tests  Allow http://127.0.0.1 and http://localhost endpoints (tests only)
  -h, --help                       Show this help message
EOF
}

host="homedesktop"
host_set=0
protected_resource_url="https://api.mobbin.com/.well-known/oauth-protected-resource/mcp"
timeout="300"
no_open=0
dry_run_out=""
allow_loopback_http=0

while [[ $# -gt 0 ]]; do
    case "$1" in
        -h|--help)
            usage
            exit 0
            ;;
        --protected-resource-url)
            if [[ $# -lt 2 ]]; then
                echo "missing value for --protected-resource-url" >&2
                exit 2
            fi
            protected_resource_url="$2"
            shift 2
            ;;
        --protected-resource-url=*)
            protected_resource_url="${1#*=}"
            shift
            ;;
        --timeout)
            if [[ $# -lt 2 ]]; then
                echo "missing value for --timeout" >&2
                exit 2
            fi
            timeout="$2"
            shift 2
            ;;
        --timeout=*)
            timeout="${1#*=}"
            shift
            ;;
        --no-open)
            no_open=1
            shift
            ;;
        --dry-run-out)
            if [[ $# -lt 2 ]]; then
                echo "missing value for --dry-run-out" >&2
                exit 2
            fi
            dry_run_out="$2"
            if [[ -z "$dry_run_out" ]]; then
                echo "--dry-run-out path must not be empty" >&2
                exit 2
            fi
            shift 2
            ;;
        --dry-run-out=*)
            dry_run_out="${1#*=}"
            if [[ -z "$dry_run_out" ]]; then
                echo "--dry-run-out path must not be empty" >&2
                exit 2
            fi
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

if [[ -z "$protected_resource_url" ]]; then
    echo "--protected-resource-url must not be empty" >&2
    exit 2
fi

if [[ ! "$timeout" =~ ^[1-9][0-9]*$ ]]; then
    echo "--timeout must be a positive integer (got: $timeout)" >&2
    exit 2
fi

tmp_dir=""
if [[ -n "$dry_run_out" ]]; then
    out_path="$dry_run_out"
else
    tmp_dir=$(mktemp -d)
    trap 'rm -rf -- "$tmp_dir"' EXIT
    out_path="$tmp_dir/mobbin-oauth.json"
fi

py_args=(
    --out "$out_path"
    --protected-resource-url "$protected_resource_url"
    --timeout "$timeout"
)
if [[ "$no_open" -eq 1 ]]; then
    py_args+=(--no-open)
fi
if [[ "$allow_loopback_http" -eq 1 ]]; then
    py_args+=(--allow-loopback-http-for-tests)
fi

# Authorize a dedicated "Hatchery Runner" Mobbin OAuth session via standalone
# RFC 9728 / RFC 8414 / RFC 7591 + OAuth 2.1 PKCE (S256) without touching
# macOS Keychain or printing any secret values.
python3 - "${py_args[@]}" <<'PY'
import argparse
import base64
import hashlib
import hmac
import http.server
import json
import os
import secrets
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timedelta, timezone

ACCOUNT_KEY = "hatchery-runner/mcp-oauth:mobbin:https://api.mobbin.com/mcp"
CLIENT_NAME = "Hatchery Runner"
OAUTH_SCOPE = "openid offline_access"
HTTP_TIMEOUT_SECONDS = 15
MAX_RESPONSE_BYTES = 1 << 20
SUCCESS_HTML = (
    b"<!doctype html><html><body>"
    b"<h2>Hatchery Runner Mobbin OAuth authorized.</h2>"
    b"<p>You may close this tab.</p>"
    b"</body></html>"
)


def validate_endpoint_url(raw_url: str, label: str, allow_loopback_http: bool) -> str:
    url = str(raw_url or "").strip()
    if not url:
        raise SystemExit(f"{label} is empty")
    parsed = urllib.parse.urlsplit(url)
    scheme = (parsed.scheme or "").lower()
    host = (parsed.hostname or "").lower()
    if not parsed.netloc or not host:
        raise SystemExit(f"{label} must be a valid absolute URL")
    if scheme == "https":
        return url
    if scheme == "http" and allow_loopback_http and host in ("127.0.0.1", "localhost", "::1"):
        return url
    raise SystemExit(
        f"{label} must use https:// (got scheme {scheme or '<empty>'})"
    )


class SafeRedirectHandler(urllib.request.HTTPRedirectHandler):
    def __init__(self, allow_loopback_http: bool) -> None:
        super().__init__()
        self._allow_loopback_http = allow_loopback_http

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        validate_endpoint_url(newurl, "redirect target", self._allow_loopback_http)
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def sanitize_oauth_error_text(value: str) -> str:
    cleaned = " ".join(str(value or "").split())
    if len(cleaned) > 200:
        return cleaned[:200] + "..."
    return cleaned


def extract_safe_http_error(exc: urllib.error.HTTPError) -> str:
    try:
        raw = exc.read(64 * 1024)
        parsed = json.loads(raw.decode("utf-8"))
    except Exception:
        return ""
    if not isinstance(parsed, dict):
        return ""
    err_code = sanitize_oauth_error_text(parsed.get("error") or "")
    err_desc = sanitize_oauth_error_text(parsed.get("error_description") or "")
    if err_code and err_desc:
        return f" ({err_code}: {err_desc})"
    if err_code:
        return f" ({err_code})"
    return ""


def http_json_request(
    opener: urllib.request.OpenerDirector,
    url: str,
    *,
    label: str,
    method: str = "GET",
    body: bytes | None = None,
    content_type: str | None = None,
) -> dict:
    headers = {"Accept": "application/json"}
    if content_type:
        headers["Content-Type"] = content_type
    req = urllib.request.Request(url, data=body, headers=headers, method=method)
    try:
        with opener.open(req, timeout=HTTP_TIMEOUT_SECONDS) as resp:
            raw = resp.read(MAX_RESPONSE_BYTES)
    except urllib.error.HTTPError as exc:
        detail = extract_safe_http_error(exc)
        raise SystemExit(f"{label} failed with HTTP {exc.code}{detail}")
    except urllib.error.URLError as exc:
        raise SystemExit(f"{label} network error: {exc.reason}")

    try:
        parsed = json.loads(raw.decode("utf-8"))
    except Exception:
        raise SystemExit(f"{label} returned invalid JSON")
    if not isinstance(parsed, dict):
        raise SystemExit(f"{label} returned unexpected JSON payload")
    return parsed


class OAuthCallbackServer(http.server.HTTPServer):
    allow_reuse_address = False

    def __init__(self, expected_state: str) -> None:
        self.expected_state = expected_state
        self.callback_code: str | None = None
        self.callback_error: str | None = None
        self.callback_received = False
        super().__init__(("127.0.0.1", 0), OAuthCallbackHandler)


class OAuthCallbackHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, format: str, *args) -> None:  # noqa: A002
        # Never log callback paths or query parameters (contain code/state).
        return

    def _send_bytes(self, status: int, content_type: str, payload: bytes) -> None:
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(payload)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        if payload:
            self.wfile.write(payload)

    def do_GET(self) -> None:  # noqa: N802
        server = self.server
        assert isinstance(server, OAuthCallbackServer)
        parsed = urllib.parse.urlsplit(self.path)
        if parsed.path == "/favicon.ico":
            self.send_response(204)
            self.end_headers()
            return
        if parsed.path != "/callback":
            self._send_bytes(404, "text/plain; charset=utf-8", b"Not Found\n")
            return

        params = urllib.parse.parse_qs(parsed.query, keep_blank_values=True)

        def first(key: str) -> str:
            vals = params.get(key)
            return vals[0].strip() if vals else ""

        err_code = first("error")
        err_desc = first("error_description")
        if err_code:
            safe_code = sanitize_oauth_error_text(err_code)
            safe_desc = sanitize_oauth_error_text(err_desc)
            msg = f"OAuth authorization failed: {safe_code}"
            if safe_desc:
                msg += f" ({safe_desc})"
            server.callback_error = msg
            server.callback_received = True
            self._send_bytes(400, "text/plain; charset=utf-8", b"OAuth authorization failed.\n")
            return

        got_state = first("state")
        got_code = first("code")
        if not got_state or not hmac.compare_digest(got_state, server.expected_state):
            server.callback_error = "OAuth callback state mismatch"
            server.callback_received = True
            self._send_bytes(400, "text/plain; charset=utf-8", b"OAuth state mismatch.\n")
            return

        if not got_code:
            server.callback_error = "OAuth callback missing authorization code"
            server.callback_received = True
            self._send_bytes(400, "text/plain; charset=utf-8", b"Missing authorization code.\n")
            return

        server.callback_code = got_code
        server.callback_received = True
        self._send_bytes(200, "text/html; charset=utf-8", SUCCESS_HTML)


def build_authorize_url(
    authorization_endpoint: str,
    *,
    client_id: str,
    redirect_uri: str,
    code_challenge: str,
    state: str,
) -> str:
    parsed = urllib.parse.urlsplit(authorization_endpoint)
    override_keys = {
        "response_type",
        "client_id",
        "redirect_uri",
        "code_challenge",
        "code_challenge_method",
        "state",
        "scope",
    }
    query_items = [
        (k, v)
        for (k, v) in urllib.parse.parse_qsl(parsed.query, keep_blank_values=True)
        if k not in override_keys
    ]
    query_items.extend(
        [
            ("response_type", "code"),
            ("client_id", client_id),
            ("redirect_uri", redirect_uri),
            ("code_challenge", code_challenge),
            ("code_challenge_method", "S256"),
            ("state", state),
            ("scope", OAUTH_SCOPE),
        ]
    )
    return urllib.parse.urlunsplit(
        (
            parsed.scheme,
            parsed.netloc,
            parsed.path,
            urllib.parse.urlencode(query_items),
            parsed.fragment,
        )
    )


def compute_expiry(token_resp: dict, now: datetime) -> tuple[int, str]:
    expires_in = token_resp.get("expires_in")
    expires_at = token_resp.get("expires_at")
    if (
        isinstance(expires_in, (int, float))
        and not isinstance(expires_in, bool)
        and expires_in > 0
    ):
        secs = int(expires_in)
        expiry_dt = now + timedelta(seconds=secs)
        return secs, expiry_dt.strftime("%Y-%m-%dT%H:%M:%SZ")
    if (
        isinstance(expires_at, (int, float))
        and not isinstance(expires_at, bool)
        and expires_at > 0
    ):
        expiry_dt = datetime.fromtimestamp(int(expires_at), tz=timezone.utc)
        secs = max(0, int((expiry_dt - now).total_seconds()))
        return secs, expiry_dt.strftime("%Y-%m-%dT%H:%M:%SZ")
    expiry_dt = now + timedelta(hours=1)
    return 3600, expiry_dt.strftime("%Y-%m-%dT%H:%M:%SZ")


def write_bundle_atomic(out_path: str, bundle: dict) -> None:
    encoded = json.dumps(bundle, separators=(",", ":")).encode("utf-8")
    parent_dir = os.path.dirname(os.path.abspath(out_path))
    if parent_dir:
        os.makedirs(parent_dir, exist_ok=True)
    fd, tmp_path = tempfile.mkstemp(prefix=".mobbin-oauth-", suffix=".tmp", dir=parent_dir or ".")
    try:
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "wb") as f:
            f.write(encoded)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp_path, out_path)
    except Exception:
        try:
            os.unlink(tmp_path)
        except OSError:
            pass
        raise


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(add_help=False)
    parser.add_argument("--out", required=True)
    parser.add_argument("--protected-resource-url", required=True)
    parser.add_argument("--timeout", type=int, required=True)
    parser.add_argument("--no-open", action="store_true")
    parser.add_argument("--allow-loopback-http-for-tests", action="store_true")
    args = parser.parse_args()
    if args.timeout <= 0:
        raise SystemExit("--timeout must be a positive integer")
    return args


def main() -> None:
    args = parse_args()
    allow_loopback_http = bool(args.allow_loopback_http_for_tests)
    opener = urllib.request.build_opener(SafeRedirectHandler(allow_loopback_http))

    # 1. Discover authorization server and OAuth endpoints (RFC 9728 / RFC 8414).
    prm_url = validate_endpoint_url(
        args.protected_resource_url, "protected-resource-url", allow_loopback_http
    )
    prm = http_json_request(opener, prm_url, label="OAuth protected resource discovery")
    auth_servers = prm.get("authorization_servers")
    if not isinstance(auth_servers, list) or not auth_servers:
        raise SystemExit("protected resource metadata missing authorization_servers")
    issuer = str(auth_servers[0] or "").strip().rstrip("/")
    issuer = validate_endpoint_url(issuer, "authorization_servers[0]", allow_loopback_http)

    as_meta_url = f"{issuer}/.well-known/oauth-authorization-server"
    as_meta = http_json_request(opener, as_meta_url, label="OAuth authorization server discovery")
    authorization_endpoint = validate_endpoint_url(
        str(as_meta.get("authorization_endpoint") or ""),
        "authorization_endpoint",
        allow_loopback_http,
    )
    token_endpoint = validate_endpoint_url(
        str(as_meta.get("token_endpoint") or ""),
        "token_endpoint",
        allow_loopback_http,
    )
    registration_endpoint = validate_endpoint_url(
        str(as_meta.get("registration_endpoint") or ""),
        "registration_endpoint",
        allow_loopback_http,
    )

    # 2. Generate PKCE S256 verifier/challenge and CSRF state, and bind loopback callback.
    code_verifier = secrets.token_urlsafe(32)
    code_challenge = (
        base64.urlsafe_b64encode(hashlib.sha256(code_verifier.encode("ascii")).digest())
        .rstrip(b"=")
        .decode("ascii")
    )
    state = secrets.token_urlsafe(16)

    server = OAuthCallbackServer(expected_state=state)
    try:
        port = server.server_address[1]
        redirect_uri = f"http://127.0.0.1:{port}/callback"

        # 3. Register a dedicated public OAuth client via RFC 7591 DCR.
        dcr_payload = json.dumps(
            {
                "client_name": CLIENT_NAME,
                "redirect_uris": [redirect_uri],
                "grant_types": ["authorization_code", "refresh_token"],
                "response_types": ["code"],
                "token_endpoint_auth_method": "none",
            },
            separators=(",", ":"),
        ).encode("utf-8")
        dcr_resp = http_json_request(
            opener,
            registration_endpoint,
            label="OAuth dynamic client registration",
            method="POST",
            body=dcr_payload,
            content_type="application/json",
        )
        client_id = str(dcr_resp.get("client_id") or "").strip()
        if not client_id:
            raise SystemExit("OAuth client registration response missing client_id")
        client_secret = str(dcr_resp.get("client_secret") or "").strip()

        # 4. Build authorization URL, print & flush before blocking, optionally open browser.
        auth_url = build_authorize_url(
            authorization_endpoint,
            client_id=client_id,
            redirect_uri=redirect_uri,
            code_challenge=code_challenge,
            state=state,
        )
        print(f"Authorize URL: {auth_url}", flush=True)
        if not args.no_open and sys.platform == "darwin":
            subprocess.run(
                ["open", auth_url],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                check=False,
            )

        # 5. Wait up to --timeout seconds for GET /callback.
        deadline = time.monotonic() + args.timeout
        while not server.callback_received:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise SystemExit(
                    f"timed out after {args.timeout}s waiting for Mobbin OAuth callback"
                )
            server.timeout = min(remaining, 1.0)
            server.handle_request()

        callback_error = server.callback_error
        auth_code = server.callback_code
    finally:
        server.server_close()

    if callback_error:
        raise SystemExit(callback_error)
    if not auth_code:
        raise SystemExit("OAuth callback did not yield an authorization code")

    # 6. Exchange authorization code for tokens.
    form: dict[str, str] = {
        "grant_type": "authorization_code",
        "code": auth_code,
        "redirect_uri": redirect_uri,
        "client_id": client_id,
        "code_verifier": code_verifier,
    }
    if client_secret:
        form["client_secret"] = client_secret

    tok_resp = http_json_request(
        opener,
        token_endpoint,
        label="OAuth token exchange",
        method="POST",
        body=urllib.parse.urlencode(form).encode("utf-8"),
        content_type="application/x-www-form-urlencoded",
    )

    access_token = str(tok_resp.get("access_token") or "").strip()
    refresh_token = str(tok_resp.get("refresh_token") or "").strip()
    if not access_token:
        raise SystemExit("OAuth token response missing access_token")
    if not refresh_token:
        raise SystemExit("OAuth token response missing refresh_token")
    token_type = str(tok_resp.get("token_type") or "").strip() or "bearer"

    now = datetime.now(timezone.utc)
    expires_in_val, expiry_rfc3339 = compute_expiry(tok_resp, now)

    bundle: dict = {
        "client_id": client_id,
        "token_url": token_endpoint,
        "auth_style": 1,
        "account_key": ACCOUNT_KEY,
        "token": {
            "access_token": access_token,
            "refresh_token": refresh_token,
            "token_type": token_type,
            "expires_in": expires_in_val,
            "expiry": expiry_rfc3339,
        },
    }
    if client_secret:
        bundle["client_secret"] = client_secret

    write_bundle_atomic(args.out, bundle)


if __name__ == "__main__":
    main()
PY

if [[ ! -s "$out_path" ]]; then
    echo "failed to prepare Mobbin OAuth payload" >&2
    exit 1
fi

if [[ -n "$dry_run_out" ]]; then
    exit 0
fi

ssh "$host" 'sudo bash -euo pipefail -c "
umask 077
install -d -m 0700 /etc/hatchery
cat > /etc/hatchery/mobbin-oauth-token.tmp
test -s /etc/hatchery/mobbin-oauth-token.tmp
chown root:root /etc/hatchery/mobbin-oauth-token.tmp
chmod 0600 /etc/hatchery/mobbin-oauth-token.tmp
mv /etc/hatchery/mobbin-oauth-token.tmp /etc/hatchery/mobbin-oauth-token
rm -f /var/lib/hatchery-firecracker/mobbin-oauth-cache.json
systemctl restart hatchery-runner.service
systemctl is-active --quiet hatchery-runner.service
echo \"Updated /etc/hatchery/mobbin-oauth-token, cleared stale cache, and restarted hatchery-runner.service\"
"' < "$out_path"
