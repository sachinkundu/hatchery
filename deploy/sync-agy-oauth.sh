#!/usr/bin/env bash
set -euo pipefail

host="${1:-homedesktop}"

# Extract the Antigravity OAuth bundle from macOS Keychain, strip the
# go-keyring-base64: prefix, verify it is valid JSON (without printing any
# secret bytes), and install it atomically as root-only 0600 on the runner host.
python3 - <<'PY' | ssh "$host" 'sudo bash -euo pipefail -c "umask 077; install -d -m 0700 /etc/hatchery; cat > /etc/hatchery/agy-oauth-token.tmp; chmod 0600 /etc/hatchery/agy-oauth-token.tmp; mv /etc/hatchery/agy-oauth-token.tmp /etc/hatchery/agy-oauth-token; systemctl restart hatchery-runner.service; systemctl is-active --quiet hatchery-runner.service; echo \"Updated /etc/hatchery/agy-oauth-token and restarted hatchery-runner.service\""'
import base64
import json
import subprocess
import sys

raw = subprocess.check_output(
    ["security", "find-generic-password", "-s", "gemini", "-a", "antigravity", "-w"],
    text=True,
).strip()
prefix = "go-keyring-base64:"
if raw.startswith(prefix):
    decoded = base64.b64decode(raw[len(prefix):])
else:
    decoded = raw.encode("utf-8")

# Validate JSON structure before shipping to the server (never print token content).
parsed = json.loads(decoded.decode("utf-8"))
if not isinstance(parsed, dict) or "token" not in parsed:
    raise SystemExit("unexpected OAuth payload shape in macOS Keychain")

sys.stdout.buffer.write(decoded)
PY
