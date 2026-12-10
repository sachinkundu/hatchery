#!/usr/bin/env bash
set -euo pipefail

host="${1:-homedesktop}"

umask 077
tmp_dir=$(mktemp -d)
trap 'rm -rf -- "$tmp_dir"' EXIT
payload_file="$tmp_dir/mobbin-oauth.json"

# Extract the Mobbin MCP OAuth bundle from macOS Keychain (service
# "antigravity.plugins"), proactively refresh if expired or within 5 minutes of
# expiry (updating macOS Keychain on success so both hosts stay aligned), attach
# account_key, and validate JSON structure without printing any secret bytes.
python3 - "$payload_file" <<'PY'
import base64
import json
import re
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timedelta, timezone

SERVICE = "antigravity.plugins"
ACCOUNT_SUFFIX = "mcp-oauth:mobbin:https://api.mobbin.com/mcp"
KEYRING_B64_PREFIX = "go-keyring-base64:"
REFRESH_LEEWAY = timedelta(minutes=5)
EXPIRED_MSG = (
    "Mobbin OAuth token in macOS Keychain is expired/already rotated — "
    "click Reconnect on Mobbin in Antigravity Plugins Manager and re-run "
    "./deploy/sync-mobbin-oauth.sh"
)


def parse_attr_value(raw: str) -> str:
    val = raw.strip()
    if len(val) >= 2 and val[0] == '"' and val[-1] == '"':
        return val[1:-1]
    if val.startswith("0x"):
        hex_part, _, rest = val.partition(" ")
        rest = rest.strip()
        if len(rest) >= 2 and rest[0] == '"' and rest[-1] == '"':
            return rest[1:-1]
        try:
            return bytes.fromhex(hex_part[2:]).decode("utf-8")
        except (ValueError, UnicodeDecodeError):
            return ""
    return ""


def parse_keychain_accounts(dump: str, service: str) -> list[str]:
    accounts: list[str] = []
    item_class = ""
    svce = ""
    acct = ""

    def flush() -> None:
        nonlocal item_class, svce, acct
        if item_class == "genp" and svce == service and acct and acct not in accounts:
            accounts.append(acct)
        item_class = ""
        svce = ""
        acct = ""

    for line in dump.splitlines():
        trimmed = line.strip()
        if trimmed.startswith("keychain:"):
            flush()
        elif trimmed.startswith("class:"):
            if item_class:
                flush()
            item_class = parse_attr_value(trimmed[len("class:"):])
        elif trimmed.startswith('"svce"<blob>='):
            svce = parse_attr_value(trimmed[len('"svce"<blob>='):])
        elif trimmed.startswith('"acct"<blob>='):
            acct = parse_attr_value(trimmed[len('"acct"<blob>='):])
    flush()
    return accounts


def is_mobbin_account(acct: str) -> bool:
    return acct == ACCOUNT_SUFFIX or acct.endswith("/" + ACCOUNT_SUFFIX)


def discover_mobbin_accounts() -> list[str]:
    candidates: list[str] = []
    try:
        dump = subprocess.check_output(
            ["security", "dump-keychain"],
            text=True,
            stderr=subprocess.DEVNULL,
        )
        for acct in parse_keychain_accounts(dump, SERVICE):
            if is_mobbin_account(acct) and acct not in candidates:
                candidates.append(acct)
    except subprocess.CalledProcessError:
        pass
    if ACCOUNT_SUFFIX not in candidates:
        candidates.append(ACCOUNT_SUFFIX)
    return candidates


def read_keychain_secret(acct: str) -> str | None:
    proc = subprocess.run(
        ["security", "find-generic-password", "-s", SERVICE, "-a", acct, "-w"],
        capture_output=True,
        text=True,
    )
    if proc.returncode != 0:
        return None
    val = proc.stdout.strip()
    return val if val else None


def decode_keychain_value(raw: str) -> tuple[bytes, bool]:
    val = raw.strip()
    if not val:
        raise SystemExit("Mobbin OAuth Keychain entry is empty")
    if (
        not val.startswith("{")
        and not val.startswith(KEYRING_B64_PREFIX)
        and len(val) % 2 == 0
    ):
        try:
            hex_decoded = bytes.fromhex(val).decode("utf-8").strip()
            if hex_decoded.startswith("{") or hex_decoded.startswith(KEYRING_B64_PREFIX):
                val = hex_decoded
        except (ValueError, UnicodeDecodeError):
            pass

    had_b64_prefix = val.startswith(KEYRING_B64_PREFIX)
    if had_b64_prefix:
        b64_payload = val[len(KEYRING_B64_PREFIX):]
        pad = (-len(b64_payload)) % 4
        try:
            decoded = base64.b64decode(b64_payload + ("=" * pad))
        except Exception as exc:
            raise SystemExit(f"failed to base64-decode Mobbin OAuth Keychain entry: {type(exc).__name__}")
        return decoded, True
    return val.encode("utf-8"), False


def parse_rfc3339(value: str) -> datetime | None:
    raw = value.strip()
    if not raw:
        return None
    if raw.endswith("Z"):
        raw = raw[:-1] + "+00:00"
    raw = re.sub(r"\.(\d{6})\d+", r".\1", raw)
    try:
        dt = datetime.fromisoformat(raw)
    except ValueError:
        return None
    if dt.tzinfo is None:
        return dt.replace(tzinfo=timezone.utc)
    return dt.astimezone(timezone.utc)


def refresh_oauth_token(bundle: dict, now: datetime) -> bool:
    tok = bundle.get("token")
    if not isinstance(tok, dict):
        raise SystemExit("unexpected Mobbin OAuth payload shape in macOS Keychain")

    access_token = str(tok.get("access_token") or "").strip()
    expiry_raw = str(tok.get("expiry") or "").strip()
    expiry = parse_rfc3339(expiry_raw) if expiry_raw else None

    needs_refresh = (not access_token) or (
        expiry is not None and expiry <= now + REFRESH_LEEWAY
    )
    if not needs_refresh:
        return False

    refresh_token = str(tok.get("refresh_token") or "").strip()
    token_url = str(bundle.get("token_url") or "").strip()
    if not refresh_token or not token_url.startswith("https://"):
        raise SystemExit(EXPIRED_MSG)

    form: dict[str, str] = {
        "grant_type": "refresh_token",
        "refresh_token": refresh_token,
    }
    client_id = str(bundle.get("client_id") or "").strip()
    if client_id:
        form["client_id"] = client_id
    client_secret = str(bundle.get("client_secret") or "").strip()
    if client_secret:
        form["client_secret"] = client_secret

    req = urllib.request.Request(
        token_url,
        data=urllib.parse.urlencode(form).encode("utf-8"),
        headers={
            "Content-Type": "application/x-www-form-urlencoded",
            "Accept": "application/json",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=15) as resp:
            body = resp.read(1 << 20)
    except urllib.error.HTTPError as exc:
        if exc.code in (400, 401):
            raise SystemExit(EXPIRED_MSG)
        raise SystemExit(f"Mobbin OAuth token refresh failed with HTTP {exc.code}")
    except urllib.error.URLError as exc:
        raise SystemExit(f"Mobbin OAuth token refresh network error: {exc.reason}")

    try:
        refreshed = json.loads(body.decode("utf-8"))
    except Exception:
        raise SystemExit("Mobbin OAuth refresh endpoint returned invalid JSON")

    new_access = str(refreshed.get("access_token") or "").strip() if isinstance(refreshed, dict) else ""
    if not new_access:
        raise SystemExit("Mobbin OAuth refresh response missing access_token")

    tok["access_token"] = new_access
    new_refresh = str(refreshed.get("refresh_token") or "").strip()
    if new_refresh:
        tok["refresh_token"] = new_refresh
    new_type = str(refreshed.get("token_type") or "").strip()
    if new_type:
        tok["token_type"] = new_type

    expires_in = refreshed.get("expires_in")
    expires_at = refreshed.get("expires_at")
    if isinstance(expires_in, (int, float)) and expires_in > 0:
        new_expiry = now + timedelta(seconds=int(expires_in))
    elif isinstance(expires_at, (int, float)) and expires_at > 0:
        new_expiry = datetime.fromtimestamp(int(expires_at), tz=timezone.utc)
    else:
        new_expiry = now + timedelta(hours=1)
    tok["expiry"] = new_expiry.strftime("%Y-%m-%dT%H:%M:%SZ")
    return True


def update_keychain_entry(acct: str, bundle: dict, use_b64_prefix: bool) -> None:
    raw_json = json.dumps(bundle, separators=(",", ":")).encode("utf-8")
    if use_b64_prefix:
        stored = KEYRING_B64_PREFIX + base64.b64encode(raw_json).decode("ascii")
    else:
        stored = raw_json.decode("utf-8")
    proc = subprocess.run(
        ["security", "add-generic-password", "-s", SERVICE, "-a", acct, "-w", stored, "-U"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    if proc.returncode != 0:
        raise SystemExit("failed to update refreshed Mobbin OAuth token in macOS Keychain")


def main() -> None:
    out_path = sys.argv[1]
    selected_acct = ""
    raw_secret = None
    for acct in discover_mobbin_accounts():
        raw_secret = read_keychain_secret(acct)
        if raw_secret is not None:
            selected_acct = acct
            break
    if raw_secret is None:
        raise SystemExit(
            f"Mobbin OAuth token not found in macOS Keychain "
            f"(service={SERVICE}, account=*/{ACCOUNT_SUFFIX}). "
            "Sign in to Mobbin in Antigravity Plugins Manager and re-run ./deploy/sync-mobbin-oauth.sh"
        )

    decoded, had_b64_prefix = decode_keychain_value(raw_secret)
    try:
        parsed = json.loads(decoded.decode("utf-8"))
    except Exception:
        raise SystemExit("Mobbin OAuth Keychain entry is not valid JSON")
    if not isinstance(parsed, dict) or not isinstance(parsed.get("token"), dict):
        raise SystemExit("unexpected Mobbin OAuth payload shape in macOS Keychain")

    now = datetime.now(timezone.utc)
    if refresh_oauth_token(parsed, now):
        update_keychain_entry(selected_acct, parsed, had_b64_prefix)

    shipped = dict(parsed)
    shipped["account_key"] = selected_acct
    encoded = json.dumps(shipped, separators=(",", ":")).encode("utf-8")
    with open(out_path, "wb") as f:
        f.write(encoded)


if __name__ == "__main__":
    main()
PY

if [[ ! -s "$payload_file" ]]; then
    echo "failed to prepare Mobbin OAuth payload" >&2
    exit 1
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
"' < "$payload_file"
