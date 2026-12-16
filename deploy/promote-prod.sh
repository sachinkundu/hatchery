#!/usr/bin/env bash
set -euo pipefail

# Fail-closed, drain-gated atomic promotion of Hatchery from Staging
# (/opt/hatchery-staging by default) to Production (/opt/hatchery by default),
# with rollback snapshot capture to /opt/hatchery-prev.
#
# Safety guarantee: never recompiles binaries, never passes tokens on CLI argv,
# bypasses HTTP(S)_PROXY for local API/healthz probes, preserves the last-good
# rollback snapshot if a prior promotion failed verification, and refuses to
# mutate Production while any Production Hatchet workflow run or Firecracker
# microVM is active (unless --force is explicitly passed).

readonly PROD_WORKER_SERVICE="hatchery.service"
readonly PROD_LINEAR_SERVICE="hatchery-linear.service"

usage() {
  cat <<'EOF'
Usage: promote-prod.sh [options]

Verify Production has zero active Hatchet workflow runs and zero active
Firecracker microVMs, snapshot current Production into HATCHERY_PREV_DIR,
atomically swap exact Staging bytes (hatchery, hatchery-linear, prompts/,
optional packs/, optional evals/, VERSION) into HATCHERY_PROD_DIR without recompiling, restart
hatchery.service and hatchery-linear.service, and verify /healthz.

Options:
  --drain                   Arm Production Promotion Drain on hatchery-linear,
                            wait for a zero-lost-work safe point (0 active runs
                            or all active runs parked at human PR review gates
                            with 0 active VMs/macOS jobs), promote atomically,
                            and release/flush held Epic & leaf triggers
  --at-safe-point           Allow promotion when hatchery-cd confirms a PR-gate
                            safe point (0 VMs/macOS jobs, all runs at PR gates)
  --wait                    Poll until Production Hatchet and hatchery-runner
                            report 0 active runs/VMs
  --poll-interval <seconds> Seconds between --wait polls (default: 5; positive int)
  --timeout <seconds>       Max seconds to wait with --wait (default: 600; 0 = no timeout)
  --force                   Bypass active-run refusal with an explicit warning
                            (emergency DAG-compatible hotfixes only; still
                            validates Staging artifacts)
  --dry-run                 Run drain check and Staging validation, then print
                            planned actions without mutating files or restarting
  -h, --help                Show this help message and exit

Environment overrides (run with a clean/env_reset environment in Production;
override seams below are intended for hermetic tests and custom layouts):
  HATCHERY_STAGING_DIR          Staging artifact dir (default: /opt/hatchery-staging)
  HATCHERY_PROD_DIR             Production dir (default: /opt/hatchery)
  HATCHERY_PREV_DIR             Rollback snapshot dir (default: /opt/hatchery-prev)
  HATCHERY_PROD_TOKEN_FILE      Prod Hatchet JWT file (default: /etc/hatchery/hatchet-token)
  HATCHERY_HATCHET_API_URL      Hatchet REST API URL (default: http://127.0.0.1:8091)
  HATCHERY_RUNNER_SOCK          Firecracker runner Unix socket (default: /run/hatchery-runner.sock)
  HATCHERY_HEALTHZ_URL          Linear bridge healthz URL (default: http://127.0.0.1:8100/healthz)
  HATCHERY_HEALTHZ_TIMEOUT      Healthz verification timeout seconds (default: 15)
  HATCHERY_SETTLE_SECONDS       Seconds to wait after restart before is-active check (default: 2)
  HATCHERY_SYSTEMCTL            systemctl binary (default: systemctl)
  HATCHERY_LOCK_FILE            flock path (default: /var/lock/hatchery-deploy.lock)
  HATCHERY_FIRECRACKER_JAIL_DIR Fallback jail dir when runner /status returns 404
                                (default: /var/lib/hatchery-firecracker/jails/firecracker)
  HATCHERY_PYTHON               python3 binary (default: python3)
EOF
}

die() {
  printf 'promote-prod: error: %s\n' "$*" >&2
  exit 1
}

die_post_swap() {
  printf 'promote-prod: error: %s\n' "$*" >&2
  printf 'promote-prod: HINT: Production binaries were swapped; run deploy/rollback-prod.sh to restore %s immediately.\n' "$PREV_DIR" >&2
  exit 1
}

strip_trailing_slashes() {
  local p="$1"
  while [[ "$p" != "/" && "$p" == */ ]]; do
    p="${p%/}"
  done
  printf '%s' "$p"
}

resolve_abs_path() {
  local p="$1"
  if [[ "$p" != /* ]]; then
    p="${PWD}/${p}"
  fi
  strip_trailing_slashes "$p"
}

resolve_cmd_path() {
  local cmd="$1"
  if [[ "$cmd" == */* && "$cmd" != /* ]]; then
    printf '%s/%s' "$PWD" "$cmd"
  else
    printf '%s' "$cmd"
  fi
}

canonical_path() {
  local p="$1"
  if [[ -d "$p" ]]; then
    (cd "$p" && pwd -P)
    return 0
  fi
  local parent base
  parent="$(dirname "$p")"
  base="$(basename "$p")"
  if [[ "$parent" == "$p" ]]; then
    printf '%s' "$p"
    return 0
  fi
  parent="$(canonical_path "$parent")"
  if [[ "$parent" == "/" ]]; then
    printf '/%s' "$base"
  else
    printf '%s/%s' "$parent" "$base"
  fi
}

paths_overlap() {
  local a="$1"
  local b="$2"
  [[ "$a" == "$b" || "$a/" == "$b/"* || "$b/" == "$a/"* ]]
}

validate_dir_var() {
  local name="$1"
  local raw="$2"
  if [[ -z "$raw" ]]; then
    die "${name} must not be empty"
  fi
  local abs
  abs="$(resolve_abs_path "$raw")"
  if [[ "/${abs}/" == *"/../"* || "/${abs}/" == *"/./"* ]]; then
    die "refusing unsafe ${name} containing relative traversal segments: ${abs}"
  fi
  if [[ "$abs" == "/" ]]; then
    die "refusing unsafe ${name}: /"
  fi
  printf '%s' "$abs"
}

WAIT_FOR_DRAIN=0
DRAIN_MODE=0
ALLOW_SAFE_POINT=0
TIMEOUT_EXPLICIT=0
POLL_INTERVAL="5"
TIMEOUT="600"
FORCE=0
DRY_RUN=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --drain)
      DRAIN_MODE=1
      WAIT_FOR_DRAIN=1
      ALLOW_SAFE_POINT=1
      shift
      ;;
    --at-safe-point)
      ALLOW_SAFE_POINT=1
      shift
      ;;
    --wait)
      WAIT_FOR_DRAIN=1
      shift
      ;;
    --poll-interval)
      if [[ $# -lt 2 || -z "$2" ]]; then
        die "option --poll-interval requires a positive integer argument"
      fi
      POLL_INTERVAL="$2"
      shift 2
      ;;
    --poll-interval=*)
      POLL_INTERVAL="${1#--poll-interval=}"
      if [[ -z "$POLL_INTERVAL" ]]; then
        die "option --poll-interval requires a positive integer argument"
      fi
      shift
      ;;
    --timeout)
      if [[ $# -lt 2 || -z "$2" ]]; then
        die "option --timeout requires a non-negative integer argument"
      fi
      TIMEOUT="$2"
      TIMEOUT_EXPLICIT=1
      shift 2
      ;;
    --timeout=*)
      TIMEOUT="${1#--timeout=}"
      if [[ -z "$TIMEOUT" ]]; then
        die "option --timeout requires a non-negative integer argument"
      fi
      TIMEOUT_EXPLICIT=1
      shift
      ;;
    --force)
      FORCE=1
      shift
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown argument: $1 (use --help for usage)"
      ;;
  esac
done

if [[ "$DRAIN_MODE" -eq 1 && "$TIMEOUT_EXPLICIT" -eq 0 ]]; then
  TIMEOUT="0"
fi

if [[ ! "$POLL_INTERVAL" =~ ^[1-9][0-9]*$ ]]; then
  die "--poll-interval must be a positive integer (got: ${POLL_INTERVAL})"
fi

if [[ ! "$TIMEOUT" =~ ^[0-9]+$ ]]; then
  die "--timeout must be a non-negative integer (got: ${TIMEOUT})"
fi

STAGING_DIR="$(validate_dir_var "HATCHERY_STAGING_DIR" "${HATCHERY_STAGING_DIR:-/opt/hatchery-staging}")"
PROD_DIR="$(validate_dir_var "HATCHERY_PROD_DIR" "${HATCHERY_PROD_DIR:-/opt/hatchery}")"
PREV_DIR="$(validate_dir_var "HATCHERY_PREV_DIR" "${HATCHERY_PREV_DIR:-/opt/hatchery-prev}")"

PROD_TOKEN_FILE="$(resolve_abs_path "${HATCHERY_PROD_TOKEN_FILE:-/etc/hatchery/hatchet-token}")"
HATCHET_API_URL="${HATCHERY_HATCHET_API_URL:-http://127.0.0.1:8091}"
RUNNER_SOCK="$(resolve_abs_path "${HATCHERY_RUNNER_SOCK:-/run/hatchery-runner.sock}")"
CD_SOCK="$(resolve_abs_path "${HATCHERY_CD_SOCK:-/run/hatchery-cd.sock}")"
LINEAR_DRAIN_URL="${HATCHERY_LINEAR_DRAIN_URL:-http://127.0.0.1:8100/internal/drain}"
HEALTHZ_URL="${HATCHERY_HEALTHZ_URL:-http://127.0.0.1:8100/healthz}"
HEALTHZ_TIMEOUT="${HATCHERY_HEALTHZ_TIMEOUT:-15}"
SETTLE_SECONDS="${HATCHERY_SETTLE_SECONDS:-2}"
SYSTEMCTL_BIN="$(resolve_cmd_path "${HATCHERY_SYSTEMCTL:-systemctl}")"
LOCK_FILE="$(resolve_abs_path "${HATCHERY_LOCK_FILE:-/var/lock/hatchery-deploy.lock}")"
FIRECRACKER_JAIL_DIR="$(resolve_abs_path "${HATCHERY_FIRECRACKER_JAIL_DIR:-/var/lib/hatchery-firecracker/jails/firecracker}")"
PYTHON_BIN="$(resolve_cmd_path "${HATCHERY_PYTHON:-python3}")"

if [[ ! "$HEALTHZ_TIMEOUT" =~ ^[1-9][0-9]*$ ]]; then
  die "HATCHERY_HEALTHZ_TIMEOUT must be a positive integer (got: ${HEALTHZ_TIMEOUT})"
fi

if [[ ! "$SETTLE_SECONDS" =~ ^[0-9]+$ ]]; then
  die "HATCHERY_SETTLE_SECONDS must be a non-negative integer (got: ${SETTLE_SECONDS})"
fi

if [[ ! "$HATCHET_API_URL" =~ ^https?:// ]]; then
  die "HATCHERY_HATCHET_API_URL must start with http:// or https:// (got: ${HATCHET_API_URL})"
fi

if [[ ! "$HEALTHZ_URL" =~ ^https?:// ]]; then
  die "HATCHERY_HEALTHZ_URL must start with http:// or https:// (got: ${HEALTHZ_URL})"
fi

if ! command -v "$PYTHON_BIN" >/dev/null 2>&1; then
  die "python3 is required for fail-closed API/healthz checks (HATCHERY_PYTHON=${PYTHON_BIN})"
fi

STAGING_CANON="$(canonical_path "$STAGING_DIR")"
PROD_CANON="$(canonical_path "$PROD_DIR")"
PREV_CANON="$(canonical_path "$PREV_DIR")"

if [[ "$STAGING_CANON" == "/" || "$PROD_CANON" == "/" || "$PREV_CANON" == "/" ]]; then
  die "refusing unsafe root directory target"
fi
if paths_overlap "$STAGING_CANON" "$PROD_CANON"; then
  die "HATCHERY_STAGING_DIR (${STAGING_DIR}) and HATCHERY_PROD_DIR (${PROD_DIR}) must not overlap"
fi
if paths_overlap "$STAGING_CANON" "$PREV_CANON"; then
  die "HATCHERY_STAGING_DIR (${STAGING_DIR}) and HATCHERY_PREV_DIR (${PREV_DIR}) must not overlap"
fi
if paths_overlap "$PROD_CANON" "$PREV_CANON"; then
  die "HATCHERY_PROD_DIR (${PROD_DIR}) and HATCHERY_PREV_DIR (${PREV_DIR}) must not overlap"
fi

PROD_TOUCHED=0
LINEAR_DRAIN_ARMED=0
LOCK_DIR_HELD=""
SYNC_STAGE_DST=""
SYNC_STAGE_NEXT=""
SYNC_STAGE_OLD=""
PREV_STAGE_NEXT=""
PREV_STAGE_OLD=""

arm_linear_drain() {
  HATCHERY_LINEAR_DRAIN_URL="$LINEAR_DRAIN_URL" \
  "$PYTHON_BIN" - <<'PY'
import json
import os
import sys
import urllib.error
import urllib.request

url = os.environ["HATCHERY_LINEAR_DRAIN_URL"].rstrip("/")
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
body = json.dumps({"reason": "promote-prod --drain"}).encode("utf-8")
req = urllib.request.Request(url, data=body, method="POST", headers={"Content-Type": "application/json", "Accept": "application/json"})
try:
    with opener.open(req, timeout=5) as resp:
        code = resp.getcode()
        if code == 200:
            print("Armed Production Promotion Drain on hatchery-linear.")
            sys.exit(0)
except urllib.error.HTTPError as exc:
    if exc.code == 404:
        print("promote-prod: note: hatchery-linear has no /internal/drain endpoint yet; polling safe point directly.", file=sys.stderr)
        sys.exit(0)
    print(f"promote-prod: error: arm drain returned HTTP {exc.code}", file=sys.stderr)
    sys.exit(1)
except Exception as exc:
    print(f"promote-prod: warning: unable to contact {url} ({exc}); polling safe point directly.", file=sys.stderr)
    sys.exit(0)
PY
}

release_linear_drain() {
  HATCHERY_LINEAR_DRAIN_URL="$LINEAR_DRAIN_URL" \
  "$PYTHON_BIN" - <<'PY'
import json
import os
import sys
import time
import urllib.error
import urllib.request

url = os.environ["HATCHERY_LINEAR_DRAIN_URL"].rstrip("/") + "/release"
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
for attempt in range(5):
    req = urllib.request.Request(url, data=b"", method="POST", headers={"Accept": "application/json"})
    try:
        with opener.open(req, timeout=5) as resp:
            raw = resp.read()
            if resp.getcode() == 200:
                try:
                    data = json.loads(raw.decode("utf-8"))
                    flushed = int(data.get("flushed") or 0)
                    if flushed > 0:
                        print(f"Released Production Promotion Drain and flushed {flushed} held trigger(s).")
                except Exception:
                    pass
                sys.exit(0)
    except urllib.error.HTTPError as exc:
        if exc.code == 404:
            sys.exit(0)
    except Exception:
        pass
    time.sleep(0.3)
PY
}

check_cd_safe_point() {
  # Exit codes:
  #   0  -> hatchery-cd confirmed safe=true (0 active runs OR PR-gate quiescent with 0 active VMs/macOS jobs)
  #   10 -> hatchery-cd confirmed safe=false (active execution)
  #   20 -> hatchery-cd /safe-point unavailable; caller should fall back to check_drain_once
  HATCHERY_CD_SOCK="$CD_SOCK" \
  "$PYTHON_BIN" - <<'PY'
import http.client
import json
import os
import socket
import sys

sock_path = os.environ["HATCHERY_CD_SOCK"]
if not os.path.exists(sock_path):
    sys.exit(20)

class UnixConn(http.client.HTTPConnection):
    def __init__(self, path: str) -> None:
        super().__init__("cd", timeout=5.0)
        self._path = path
    def connect(self) -> None:
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        s.settimeout(self.timeout)
        s.connect(self._path)
        self.sock = s

conn = UnixConn(sock_path)
try:
    conn.request("GET", "/safe-point", headers={"Host": "cd", "Accept": "application/json"})
    resp = conn.getresponse()
    code = resp.status
    raw = resp.read()
except Exception:
    sys.exit(20)
finally:
    conn.close()

if code != 200:
    sys.exit(20)

try:
    data = json.loads(raw.decode("utf-8"))
except Exception:
    sys.exit(20)

if not isinstance(data, dict) or "safe" not in data:
    sys.exit(20)

if data.get("safe") is True:
    reason = str(data.get("reason") or "safe point reached")
    print(f"Production safe-point check passed: {reason}")
    sys.exit(0)

reason = str(data.get("reason") or "active execution in progress")
print(f"promote-prod: Production is NOT at a safe point ({reason})", file=sys.stderr)
sys.exit(10)
PY
}

check_promotion_ready_once() {
  if [[ "$ALLOW_SAFE_POINT" -eq 1 ]]; then
    local sp_rc=0
    check_cd_safe_point || sp_rc=$?
    if [[ "$sp_rc" -eq 0 || "$sp_rc" -eq 10 ]]; then
      return "$sp_rc"
    fi
  fi
  check_drain_once
}

cleanup() {
  if [[ "$LINEAR_DRAIN_ARMED" -eq 1 ]]; then
    release_linear_drain || true
    LINEAR_DRAIN_ARMED=0
  fi
  if [[ -n "$SYNC_STAGE_OLD" && -n "$SYNC_STAGE_DST" && ! -e "$SYNC_STAGE_DST" && -e "$SYNC_STAGE_OLD" ]]; then
    mv "$SYNC_STAGE_OLD" "$SYNC_STAGE_DST" >/dev/null 2>&1 || true
  fi
  if [[ -n "$SYNC_STAGE_NEXT" ]]; then
    rm -rf "$SYNC_STAGE_NEXT" >/dev/null 2>&1 || true
  fi
  if [[ -n "$SYNC_STAGE_OLD" ]]; then
    rm -rf "$SYNC_STAGE_OLD" >/dev/null 2>&1 || true
  fi
  if [[ -n "$PREV_STAGE_OLD" && ! -e "$PREV_DIR" && -e "$PREV_STAGE_OLD" ]]; then
    mv "$PREV_STAGE_OLD" "$PREV_DIR" >/dev/null 2>&1 || true
  fi
  if [[ -n "$PREV_STAGE_NEXT" ]]; then
    rm -rf "$PREV_STAGE_NEXT" >/dev/null 2>&1 || true
  fi
  if [[ -n "$PREV_STAGE_OLD" ]]; then
    rm -rf "$PREV_STAGE_OLD" >/dev/null 2>&1 || true
  fi
  if [[ "$DRY_RUN" -eq 0 && "$PROD_TOUCHED" -eq 1 ]]; then
    rm -f \
      "${PROD_DIR}/hatchery.next" \
      "${PROD_DIR}/hatchery-linear.next" \
      "${PROD_DIR}/VERSION.next"
  fi
  if [[ -n "$LOCK_DIR_HELD" ]]; then
    rmdir "$LOCK_DIR_HELD" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

MV_SUPPORTS_T=0
mv_help_out="$(mv --help 2>&1 || true)"
if [[ "$mv_help_out" == *"--no-target-directory"* ]]; then
  MV_SUPPORTS_T=1
fi

atomic_mv() {
  local src="$1"
  local dst="$2"
  if [[ -d "$dst" && ! -L "$dst" ]]; then
    die "refusing to overwrite directory target: ${dst}"
  fi
  if [[ "$MV_SUPPORTS_T" -eq 1 ]]; then
    mv -f -T "$src" "$dst"
  else
    mv -f "$src" "$dst"
  fi
}

sync_dir() {
  local src="$1"
  local dst="$2"
  shift 2

  if command -v rsync >/dev/null 2>&1; then
    mkdir -p "$dst"
    local -a rsync_args=(-a -c --delete)
    local excl
    for excl in "$@"; do
      rsync_args+=("--exclude=${excl}")
    done
    rsync "${rsync_args[@]}" "${src%/}/" "${dst%/}/"
    return 0
  fi

  # Fallback when rsync is unavailable (e.g., minimal CI container images):
  # stage via tar into a sibling .next directory, swap atomically, and carry
  # over any anchored top-level excluded runtime directories (e.g. /.venv/)
  # from the previous destination in O(1).
  SYNC_STAGE_DST="$dst"
  SYNC_STAGE_NEXT="${dst%/}.next.$$"
  SYNC_STAGE_OLD="${dst%/}.old.$$"
  rm -rf "$SYNC_STAGE_NEXT" "$SYNC_STAGE_OLD"
  mkdir -p "$SYNC_STAGE_NEXT"

  local -a tar_args=()
  local -a preserve_top=()
  local excl clean_excl
  for excl in "$@"; do
    if [[ "$excl" == /* ]]; then
      clean_excl="${excl#/}"
      clean_excl="${clean_excl%/}"
      tar_args+=("--exclude=./${clean_excl}")
      preserve_top+=("$clean_excl")
    else
      clean_excl="${excl%/}"
      tar_args+=("--exclude=${clean_excl}")
    fi
  done
  if [[ "${#tar_args[@]}" -gt 0 ]]; then
    tar -C "$src" "${tar_args[@]}" -cf - . | tar -C "$SYNC_STAGE_NEXT" -xf -
  else
    tar -C "$src" -cf - . | tar -C "$SYNC_STAGE_NEXT" -xf -
  fi

  if [[ -e "$dst" ]]; then
    mv "$dst" "$SYNC_STAGE_OLD"
  fi
  mv "$SYNC_STAGE_NEXT" "$dst"

  if [[ -d "$SYNC_STAGE_OLD" && "${#preserve_top[@]}" -gt 0 ]]; then
    local rel
    for rel in "${preserve_top[@]}"; do
      if [[ -e "${SYNC_STAGE_OLD}/${rel}" && ! -e "${dst}/${rel}" ]]; then
        mv "${SYNC_STAGE_OLD}/${rel}" "${dst}/${rel}"
      fi
    done
  fi

  rm -rf "$SYNC_STAGE_OLD"
  SYNC_STAGE_DST=""
  SYNC_STAGE_NEXT=""
  SYNC_STAGE_OLD=""
}

check_drain_once() {
  # Exit codes:
  #   0  -> Production is completely drained (0 active Hatchet runs, 0 active Firecracker VMs)
  #   10 -> Active Production runs and/or Firecracker VMs detected
  #   1  -> Hard check error (fail-closed: missing/invalid token, API failure, missing/broken runner socket)
  HATCHERY_PROD_TOKEN_FILE="$PROD_TOKEN_FILE" \
  HATCHERY_HATCHET_API_URL="$HATCHET_API_URL" \
  HATCHERY_RUNNER_SOCK="$RUNNER_SOCK" \
  HATCHERY_FIRECRACKER_JAIL_DIR="$FIRECRACKER_JAIL_DIR" \
  "$PYTHON_BIN" - <<'PY'
import base64
import datetime
import glob
import http.client
import json
import os
import socket
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request


def fail_hard(msg: str) -> None:
    print(f"promote-prod: drain check error: {msg}", file=sys.stderr)
    sys.exit(1)


def read_token_and_tenant(token_file: str) -> tuple[str, str]:
    try:
        with open(token_file, "r", encoding="utf-8") as fh:
            token = fh.read().strip()
    except OSError as exc:
        fail_hard(f"unable to read HATCHERY_PROD_TOKEN_FILE ({token_file}): {exc.strerror or exc}")

    if not token:
        fail_hard(f"HATCHERY_PROD_TOKEN_FILE ({token_file}) is empty")

    parts = token.split(".")
    if len(parts) != 3 or not parts[1]:
        fail_hard(f"HATCHERY_PROD_TOKEN_FILE ({token_file}) does not contain a valid JWT")

    payload_b64 = parts[1] + ("=" * (-len(parts[1]) % 4))
    try:
        payload_raw = base64.urlsafe_b64decode(payload_b64.encode("ascii"))
        payload = json.loads(payload_raw.decode("utf-8"))
    except Exception:
        fail_hard(f"failed to decode JWT payload from HATCHERY_PROD_TOKEN_FILE ({token_file})")

    if not isinstance(payload, dict):
        fail_hard(f"JWT payload in {token_file} is not a JSON object")

    tenant_id = payload.get("sub")
    if not isinstance(tenant_id, str) or not tenant_id.strip():
        fail_hard(f"JWT payload in {token_file} is missing a non-empty 'sub' (tenant_id)")

    tenant_id = tenant_id.strip()
    if "/" in tenant_id or any(ch.isspace() for ch in tenant_id):
        fail_hard(f"JWT 'sub' claim in {token_file} contains invalid characters")

    return token, tenant_id


def extract_run_info(row: object) -> tuple[str, str, str]:
    if not isinstance(row, dict):
        fail_hard("Hatchet workflow-runs response contained a non-object row")

    meta = row.get("metadata")
    meta_id = meta.get("id") if isinstance(meta, dict) else None
    run_id = (
        meta_id
        or row.get("workflowRunExternalId")
        or row.get("taskExternalId")
        or row.get("id")
        or ""
    )
    run_id = str(run_id).strip()
    display_name = (
        row.get("displayName")
        or row.get("display_name")
        or row.get("workflowName")
        or row.get("name")
        or "<unnamed>"
    )
    status = row.get("status") or "ACTIVE"
    return run_id, str(display_name), str(status)


def query_hatchet_active_runs(api_url: str, tenant_id: str, token: str) -> list[tuple[str, str, str]]:
    base = api_url.rstrip("/")
    since = (
        datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(days=30)
    ).strftime("%Y-%m-%dT%H:%M:%SZ")
    encoded_tenant = urllib.parse.quote(tenant_id, safe="")
    # Always bypass HTTP(S)_PROXY so local API calls and Bearer tokens never leak through proxies.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    seen_ids: set[str] = set()
    active_runs: list[tuple[str, str, str]] = []

    for only_tasks in ("false", "true"):
        query = urllib.parse.urlencode(
            [
                ("since", since),
                ("statuses", "RUNNING"),
                ("statuses", "QUEUED"),
                ("only_tasks", only_tasks),
            ]
        )
        url = f"{base}/api/v1/stable/tenants/{encoded_tenant}/workflow-runs?{query}"
        req = urllib.request.Request(
            url,
            method="GET",
            headers={
                "Authorization": f"Bearer {token}",
                "Accept": "application/json",
            },
        )
        try:
            with opener.open(req, timeout=10) as resp:
                status_code = resp.getcode()
                raw_body = resp.read()
        except urllib.error.HTTPError as exc:
            fail_hard(f"Hatchet API returned HTTP {exc.code} for only_tasks={only_tasks}")
        except urllib.error.URLError as exc:
            fail_hard(f"Hatchet API request failed ({api_url}): {exc.reason}")
        except OSError as exc:
            fail_hard(f"Hatchet API connection error ({api_url}): {exc}")

        if status_code != 200:
            fail_hard(f"Hatchet API returned unexpected HTTP {status_code} for only_tasks={only_tasks}")

        try:
            data = json.loads(raw_body.decode("utf-8"))
        except Exception as exc:
            fail_hard(f"Hatchet API returned invalid JSON for only_tasks={only_tasks}: {exc}")

        if not isinstance(data, dict) or "rows" not in data:
            fail_hard(f"Hatchet API response missing 'rows' field for only_tasks={only_tasks}")

        rows = data["rows"]
        if rows is None:
            rows = []
        if not isinstance(rows, list):
            fail_hard(f"Hatchet API 'rows' field is not a list for only_tasks={only_tasks}")

        for row in rows:
            run_id, display_name, status = extract_run_info(row)
            dedup_key = run_id if run_id else f"anon:{len(active_runs)}:{display_name}:{status}"
            if dedup_key not in seen_ids:
                seen_ids.add(dedup_key)
                active_runs.append((run_id or "<unknown-id>", display_name, status))

    return active_runs


class UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, socket_path: str, timeout: float = 10.0) -> None:
        super().__init__("runner", timeout=timeout)
        self._socket_path = socket_path

    def connect(self) -> None:
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        sock.settimeout(self.timeout)
        sock.connect(self._socket_path)
        self.sock = sock


def fallback_firecracker_check(jail_dir: str) -> list[str]:
    active: list[str] = []
    if os.path.isdir(jail_dir):
        for entry in sorted(glob.glob(os.path.join(jail_dir, "run-*"))):
            active.append(f"jail:{os.path.basename(entry)}")
    try:
        proc = subprocess.run(
            ["pgrep", "-x", "firecracker"],
            capture_output=True,
            text=True,
            check=False,
            timeout=5,
        )
    except FileNotFoundError:
        proc = None
    except Exception as exc:
        fail_hard(f"fallback pgrep firecracker check failed: {exc}")

    if proc is not None:
        if proc.returncode == 0:
            pids = [line.strip() for line in proc.stdout.splitlines() if line.strip()]
            for pid in pids:
                active.append(f"pid:{pid}")
        elif proc.returncode != 1:
            fail_hard(f"fallback pgrep firecracker exited with status {proc.returncode}")

    return active


def query_runner_active_vms(sock_path: str, jail_dir: str) -> list[str]:
    if not os.path.exists(sock_path):
        fail_hard(f"Firecracker runner socket not found: {sock_path}")

    conn = UnixHTTPConnection(sock_path, timeout=10.0)
    try:
        conn.request("GET", "/status", headers={"Host": "runner", "Accept": "application/json"})
        resp = conn.getresponse()
        status_code = resp.status
        raw_body = resp.read()
    except OSError as exc:
        fail_hard(f"unable to reach Firecracker runner socket ({sock_path}): {exc}")
    except http.client.HTTPException as exc:
        fail_hard(f"HTTP error talking to Firecracker runner ({sock_path}): {exc}")
    finally:
        conn.close()

    if status_code == 404:
        return fallback_firecracker_check(jail_dir)

    if status_code != 200:
        fail_hard(f"Firecracker runner GET /status returned HTTP {status_code}")

    try:
        data = json.loads(raw_body.decode("utf-8"))
    except Exception as exc:
        fail_hard(f"Firecracker runner GET /status returned invalid JSON: {exc}")

    if not isinstance(data, dict):
        fail_hard("Firecracker runner GET /status JSON is not an object")

    if data.get("status") != "ok":
        fail_hard(f"Firecracker runner reported unhealthy status: {data.get('status')!r}")

    busy = data.get("busy")
    if not isinstance(busy, bool):
        fail_hard("Firecracker runner GET /status missing boolean 'busy' field")

    active_job_id = data.get("active_job_id", "")
    if active_job_id is None:
        active_job_id = ""
    if not isinstance(active_job_id, str):
        fail_hard("Firecracker runner GET /status 'active_job_id' is not a string")

    active_job_id = active_job_id.strip()
    if busy or active_job_id:
        return [active_job_id or "<active-vm-unknown-job>"]

    return []


def main() -> None:
    token_file = os.environ["HATCHERY_PROD_TOKEN_FILE"]
    api_url = os.environ["HATCHERY_HATCHET_API_URL"]
    sock_path = os.environ["HATCHERY_RUNNER_SOCK"]
    jail_dir = os.environ["HATCHERY_FIRECRACKER_JAIL_DIR"]

    token, tenant_id = read_token_and_tenant(token_file)
    active_runs = query_hatchet_active_runs(api_url, tenant_id, token)
    active_vms = query_runner_active_vms(sock_path, jail_dir)

    if active_runs or active_vms:
        print(
            f"promote-prod: Production is NOT drained "
            f"({len(active_runs)} active Hatchet run(s), {len(active_vms)} active Firecracker VM(s)):",
            file=sys.stderr,
        )
        for run_id, display_name, status in active_runs:
            print(f"  - Hatchet run: id={run_id} status={status} name={display_name}", file=sys.stderr)
        for vm_id in active_vms:
            print(f"  - Firecracker VM: job={vm_id}", file=sys.stderr)
        sys.exit(10)

    sys.exit(0)


if __name__ == "__main__":
    main()
PY
}

verify_healthz() {
  HATCHERY_HEALTHZ_URL="$HEALTHZ_URL" \
  HATCHERY_HEALTHZ_TIMEOUT="$HEALTHZ_TIMEOUT" \
  "$PYTHON_BIN" - <<'PY'
import json
import os
import sys
import time
import urllib.error
import urllib.request


def main() -> None:
    url = os.environ["HATCHERY_HEALTHZ_URL"]
    timeout_s = int(os.environ["HATCHERY_HEALTHZ_TIMEOUT"])
    deadline = time.monotonic() + timeout_s
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    last_err = "no response"

    while True:
        remaining = deadline - time.monotonic()
        req_timeout = max(0.5, min(2.0, remaining if remaining > 0 else 0.5))
        req = urllib.request.Request(url, method="GET", headers={"Accept": "application/json"})
        try:
            with opener.open(req, timeout=req_timeout) as resp:
                code = resp.getcode()
                raw = resp.read()
            if code == 200:
                try:
                    data = json.loads(raw.decode("utf-8"))
                except Exception as exc:
                    last_err = f"HTTP 200 with invalid JSON: {exc}"
                else:
                    if isinstance(data, dict) and data.get("status") == "ok":
                        sys.exit(0)
                    last_err = f"HTTP 200 with unexpected payload status={data.get('status') if isinstance(data, dict) else type(data).__name__!r}"
            else:
                last_err = f"HTTP {code}"
        except urllib.error.HTTPError as exc:
            last_err = f"HTTP {exc.code}"
        except urllib.error.URLError as exc:
            last_err = f"connection error: {exc.reason}"
        except OSError as exc:
            last_err = f"socket error: {exc}"

        if time.monotonic() >= deadline:
            print(
                f"promote-prod: error: healthz check failed at {url} after {timeout_s}s ({last_err})",
                file=sys.stderr,
            )
            sys.exit(1)

        sleep_s = min(0.25, max(0.0, deadline - time.monotonic()))
        if sleep_s > 0:
            time.sleep(sleep_s)


if __name__ == "__main__":
    main()
PY
}

validate_staging_artifacts() {
  if [[ ! -d "$STAGING_DIR" ]]; then
    die "staging directory does not exist: ${STAGING_DIR}"
  fi
  local f
  for f in hatchery hatchery-linear VERSION; do
    if [[ ! -f "${STAGING_DIR}/${f}" || ! -s "${STAGING_DIR}/${f}" ]]; then
      die "required staging artifact missing or empty: ${STAGING_DIR}/${f}"
    fi
  done
  if [[ ! -d "${STAGING_DIR}/prompts" ]]; then
    die "required staging prompts directory missing: ${STAGING_DIR}/prompts"
  fi
}

if [[ "$DRY_RUN" -eq 0 ]]; then
  mkdir -p "$(dirname "$LOCK_FILE")"
  if command -v flock >/dev/null 2>&1; then
    exec 9>"$LOCK_FILE"
    if ! flock -n 9; then
      die "another hatchery deploy/promotion is already in progress (lock: ${LOCK_FILE})"
    fi
  else
    lock_dir="${LOCK_FILE}.d"
    if ! mkdir "$lock_dir" 2>/dev/null; then
      die "another hatchery deploy/promotion is already in progress (lock: ${lock_dir}; if a prior deploy was killed, remove this stale directory)"
    fi
    LOCK_DIR_HELD="$lock_dir"
  fi
fi

# Step 1: Fail-closed Production drain / safe-point check.
if [[ "$FORCE" -eq 1 ]]; then
  printf 'promote-prod: WARNING: --force specified; skipping Production active-run drain refusal (emergency DAG-compatible hotfix use only)\n' >&2
else
  if [[ "$DRAIN_MODE" -eq 1 && "$DRY_RUN" -eq 0 ]]; then
    arm_linear_drain
    LINEAR_DRAIN_ARMED=1
  fi
  start_ts="$(date +%s)"
  while true; do
    rc=0
    check_promotion_ready_once || rc=$?
    if [[ "$rc" -eq 0 ]]; then
      if [[ "$ALLOW_SAFE_POINT" -eq 0 ]]; then
        printf 'Production drain check passed (0 active Hatchet runs, 0 active Firecracker VMs).\n'
      fi
      break
    elif [[ "$rc" -eq 10 ]]; then
      if [[ "$WAIT_FOR_DRAIN" -eq 0 ]]; then
        die "refusing to promote while Production has active runs or Firecracker VMs (re-run with --drain or --wait)"
      fi
      now_ts="$(date +%s)"
      elapsed=$(( now_ts - start_ts ))
      if [[ "$TIMEOUT" -gt 0 && "$elapsed" -ge "$TIMEOUT" ]]; then
        die "timed out after ${TIMEOUT}s waiting for Production to drain"
      fi
      sleep_for="$POLL_INTERVAL"
      if [[ "$TIMEOUT" -gt 0 ]]; then
        remaining=$(( TIMEOUT - elapsed ))
        if [[ "$sleep_for" -gt "$remaining" ]]; then
          sleep_for="$remaining"
        fi
        printf 'Waiting %ss for Production to drain (%ss/%ss elapsed)...\n' "$sleep_for" "$elapsed" "$TIMEOUT" >&2
      else
        printf 'Waiting %ss for Production to drain (%ss elapsed)...\n' "$sleep_for" "$elapsed" >&2
      fi
      if [[ "$sleep_for" -gt 0 ]]; then
        sleep "$sleep_for"
      fi
    else
      exit "$rc"
    fi
  done
fi

# Step 2: Validate Staging artifacts.
validate_staging_artifacts
STAGING_VERSION="$(head -n 1 "${STAGING_DIR}/VERSION" | tr -d '\r\n')"

if [[ "$DRY_RUN" -eq 1 ]]; then
  packs_plan="skipped (absent in staging)"
  if [[ -d "${STAGING_DIR}/packs" ]]; then
    packs_plan="${STAGING_DIR}/packs/ -> ${PROD_DIR}/packs/"
  fi
  evals_plan="skipped (absent in staging)"
  if [[ -d "${STAGING_DIR}/evals" ]]; then
    evals_plan="${STAGING_DIR}/evals/ -> ${PROD_DIR}/evals/ (preserving runtime caches)"
  fi
  cat <<EOF
[dry-run] Production promotion plan (no files written, no services restarted):
  staging_dir:     ${STAGING_DIR}
  staging_version: ${STAGING_VERSION}
  prod_dir:        ${PROD_DIR}
  prev_dir:        ${PREV_DIR}
  snapshot:        ${PROD_DIR}/{hatchery,hatchery-linear,prompts,packs,VERSION} -> ${PREV_DIR}/
  prompts_sync:    ${STAGING_DIR}/prompts/ -> ${PROD_DIR}/prompts/
  packs_sync:      ${packs_plan}
  evals_sync:      ${evals_plan}
  hatchery:        ${STAGING_DIR}/hatchery -> ${PROD_DIR}/hatchery.next -> ${PROD_DIR}/hatchery
  hatchery-linear: ${STAGING_DIR}/hatchery-linear -> ${PROD_DIR}/hatchery-linear.next -> ${PROD_DIR}/hatchery-linear
  version_file:    ${STAGING_DIR}/VERSION -> ${PROD_DIR}/VERSION.next -> ${PROD_DIR}/VERSION
  restart:         ${SYSTEMCTL_BIN} restart ${PROD_WORKER_SERVICE} ${PROD_LINEAR_SERVICE}
  verify_units:    ${SYSTEMCTL_BIN} is-active --quiet ${PROD_WORKER_SERVICE} && ${PROD_LINEAR_SERVICE} (after ${SETTLE_SECONDS}s settle)
  verify_healthz:  GET ${HEALTHZ_URL} (timeout ${HEALTHZ_TIMEOUT}s, HTTP 200 status=ok)
EOF
  exit 0
fi

# Step 2b: Snapshot current Production into HATCHERY_PREV_DIR atomically,
# unless HATCHERY_PREV_DIR holds an unverified rollback target from a prior
# failed promote or Production is already at the exact same Staging VERSION.
PREV_UNVERIFIED_MARKER="${PREV_DIR}/.promote-unverified"
SKIP_SNAPSHOT=0
if [[ -f "$PREV_UNVERIFIED_MARKER" && -f "${PREV_DIR}/hatchery" && -f "${PREV_DIR}/hatchery-linear" && -d "${PREV_DIR}/prompts" ]]; then
  printf 'promote-prod: WARNING: preserving existing rollback snapshot in %s (previous promotion did not pass verification)\n' "$PREV_DIR" >&2
  SKIP_SNAPSHOT=1
elif [[ -f "${PROD_DIR}/VERSION" && -f "${PREV_DIR}/hatchery" && -f "${PREV_DIR}/hatchery-linear" && -d "${PREV_DIR}/prompts" ]] \
  && cmp -s "${PROD_DIR}/VERSION" "${STAGING_DIR}/VERSION"; then
  printf 'Note: Production VERSION matches Staging (%s); preserving existing rollback snapshot in %s.\n' "$STAGING_VERSION" "$PREV_DIR"
  SKIP_SNAPSHOT=1
fi

if [[ "$SKIP_SNAPSHOT" -eq 0 ]]; then
  printf 'Snapshotting current Production (%s) into %s...\n' "$PROD_DIR" "$PREV_DIR"
  mkdir -p "$(dirname "$PREV_DIR")"
  PREV_STAGE_NEXT="${PREV_DIR}.next.$$"
  PREV_STAGE_OLD="${PREV_DIR}.old.$$"
  rm -rf "$PREV_STAGE_NEXT" "$PREV_STAGE_OLD"
  mkdir -p "$PREV_STAGE_NEXT"

  if [[ -f "${PROD_DIR}/hatchery" ]]; then
    install -m 0755 "${PROD_DIR}/hatchery" "${PREV_STAGE_NEXT}/hatchery"
  fi
  if [[ -f "${PROD_DIR}/hatchery-linear" ]]; then
    install -m 0755 "${PROD_DIR}/hatchery-linear" "${PREV_STAGE_NEXT}/hatchery-linear"
  fi
  if [[ -f "${PROD_DIR}/VERSION" ]]; then
    install -m 0644 "${PROD_DIR}/VERSION" "${PREV_STAGE_NEXT}/VERSION"
  else
    printf 'Note: %s/VERSION not found (first-time promotion snapshot).\n' "$PROD_DIR"
  fi
  if [[ -d "${PROD_DIR}/prompts" ]]; then
    sync_dir "${PROD_DIR}/prompts" "${PREV_STAGE_NEXT}/prompts"
  fi
  if [[ -d "${PROD_DIR}/packs" ]]; then
    sync_dir "${PROD_DIR}/packs" "${PREV_STAGE_NEXT}/packs"
  fi
  if [[ -d "${PROD_DIR}/evals" ]]; then
    sync_dir "${PROD_DIR}/evals" "${PREV_STAGE_NEXT}/evals" \
      "/.venv/" \
      "/.pytest_cache/" \
      "/.ruff_cache/" \
      "/jobs/" \
      "__pycache__/"
  fi

  if [[ -e "$PREV_DIR" ]]; then
    mv "$PREV_DIR" "$PREV_STAGE_OLD"
  fi
  mv "$PREV_STAGE_NEXT" "$PREV_DIR"
  rm -rf "$PREV_STAGE_OLD"
  PREV_STAGE_NEXT=""
  PREV_STAGE_OLD=""
fi

# Step 3: Stage exact Staging bytes into .next files, re-verify drain right
# before mutating live Production files, then atomically swap.
mkdir -p "$PROD_DIR"
PROD_TOUCHED=1

install -m 0755 "${STAGING_DIR}/hatchery" "${PROD_DIR}/hatchery.next"
install -m 0755 "${STAGING_DIR}/hatchery-linear" "${PROD_DIR}/hatchery-linear.next"
install -m 0644 "${STAGING_DIR}/VERSION" "${PROD_DIR}/VERSION.next"

if [[ "$FORCE" -eq 0 ]]; then
  recheck_rc=0
  check_promotion_ready_once || recheck_rc=$?
  if [[ "$recheck_rc" -eq 10 ]]; then
    die "a new Production run or Firecracker VM started before swap; aborting without mutating live Production"
  elif [[ "$recheck_rc" -ne 0 ]]; then
    exit "$recheck_rc"
  fi
fi

# Mark the rollback snapshot as guarding an in-flight promotion until health
# verification succeeds.
if [[ -d "$PREV_DIR" ]]; then
  : > "$PREV_UNVERIFIED_MARKER"
fi

printf 'Syncing prompts/ from %s to %s...\n' "$STAGING_DIR" "$PROD_DIR"
sync_dir "${STAGING_DIR}/prompts" "${PROD_DIR}/prompts" || die_post_swap "failed to sync prompts/"

if [[ -d "${STAGING_DIR}/packs" ]]; then
  printf 'Syncing packs/ from %s to %s...\n' "$STAGING_DIR" "$PROD_DIR"
  sync_dir "${STAGING_DIR}/packs" "${PROD_DIR}/packs" || die_post_swap "failed to sync packs/"
fi

if [[ -d "${STAGING_DIR}/evals" ]]; then
  printf 'Syncing evals/ from %s to %s...\n' "$STAGING_DIR" "$PROD_DIR"
  sync_dir "${STAGING_DIR}/evals" "${PROD_DIR}/evals" \
    "/.venv/" \
    "/.pytest_cache/" \
    "/.ruff_cache/" \
    "/jobs/" \
    "__pycache__/" || die_post_swap "failed to sync evals/"
fi

printf 'Atomically swapping exact Staging binaries and VERSION into %s...\n' "$PROD_DIR"
atomic_mv "${PROD_DIR}/hatchery.next" "${PROD_DIR}/hatchery" || die_post_swap "failed to swap hatchery binary"
atomic_mv "${PROD_DIR}/hatchery-linear.next" "${PROD_DIR}/hatchery-linear" || die_post_swap "failed to swap hatchery-linear binary"
atomic_mv "${PROD_DIR}/VERSION.next" "${PROD_DIR}/VERSION" || die_post_swap "failed to swap VERSION"

# Step 4: Restart Production services and verify unit stability + /healthz.
printf 'Restarting %s and %s...\n' "$PROD_WORKER_SERVICE" "$PROD_LINEAR_SERVICE"
if ! "$SYSTEMCTL_BIN" restart "$PROD_WORKER_SERVICE" "$PROD_LINEAR_SERVICE"; then
  die_post_swap "systemctl restart failed"
fi

if [[ "$SETTLE_SECONDS" -gt 0 ]]; then
  sleep "$SETTLE_SECONDS"
fi

if ! "$SYSTEMCTL_BIN" is-active --quiet "$PROD_WORKER_SERVICE"; then
  die_post_swap "${PROD_WORKER_SERVICE} is not active after restart"
fi
if ! "$SYSTEMCTL_BIN" is-active --quiet "$PROD_LINEAR_SERVICE"; then
  die_post_swap "${PROD_LINEAR_SERVICE} is not active after restart"
fi

printf 'Verifying %s (timeout %ss)...\n' "$HEALTHZ_URL" "$HEALTHZ_TIMEOUT"
if ! verify_healthz; then
  die_post_swap "healthz verification failed after restart"
fi

rm -f "$PREV_UNVERIFIED_MARKER"
if [[ "$LINEAR_DRAIN_ARMED" -eq 1 ]]; then
  release_linear_drain || true
  LINEAR_DRAIN_ARMED=0
fi
printf 'Promoted Production to %s (%s)\n' "$STAGING_VERSION" "$PROD_DIR"
