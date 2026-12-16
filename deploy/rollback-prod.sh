#!/usr/bin/env bash
set -euo pipefail

# Instant atomic rollback of Production Hatchery (/opt/hatchery by default)
# from the previous snapshot (/opt/hatchery-prev by default).
#
# Note: Rollback is an emergency recovery path and deliberately skips the
# Production drain check so operators can recover immediately. Restarting
# hatchery.service and hatchery-linear.service will interrupt in-flight runs.

readonly PROD_WORKER_SERVICE="hatchery.service"
readonly PROD_LINEAR_SERVICE="hatchery-linear.service"

usage() {
  cat <<'EOF'
Usage: rollback-prod.sh [--dry-run] [-h|--help]

Atomically restore hatchery, hatchery-linear, prompts/, optional packs/,
optional evals/, and VERSION from HATCHERY_PREV_DIR into HATCHERY_PROD_DIR via
.next + atomic mv, restart hatchery.service and hatchery-linear.service, and
verify /healthz.

Note: This is an emergency recovery path and deliberately does NOT drain
in-flight Production runs before restarting services.

Options:
  --dry-run   Validate rollback snapshot and print planned actions without
              mutating files or restarting services
  -h, --help  Show this help message and exit

Environment overrides (run with a clean/env_reset environment in Production;
override seams below are intended for hermetic tests and custom layouts):
  HATCHERY_PROD_DIR        Production dir (default: /opt/hatchery)
  HATCHERY_PREV_DIR        Rollback snapshot dir (default: /opt/hatchery-prev)
  HATCHERY_HEALTHZ_URL     Linear bridge healthz URL (default: http://127.0.0.1:8100/healthz)
  HATCHERY_HEALTHZ_TIMEOUT Healthz verification timeout seconds (default: 15)
  HATCHERY_SETTLE_SECONDS  Seconds to wait after restart before is-active check (default: 2)
  HATCHERY_SYSTEMCTL       systemctl binary (default: systemctl)
  HATCHERY_LOCK_FILE       flock path (default: /var/lock/hatchery-deploy.lock)
  HATCHERY_PYTHON          python3 binary (default: python3)
EOF
}

die() {
  printf 'rollback-prod: error: %s\n' "$*" >&2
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

DRY_RUN=0

while [[ $# -gt 0 ]]; do
  case "$1" in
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

PROD_DIR="$(validate_dir_var "HATCHERY_PROD_DIR" "${HATCHERY_PROD_DIR:-/opt/hatchery}")"
PREV_DIR="$(validate_dir_var "HATCHERY_PREV_DIR" "${HATCHERY_PREV_DIR:-/opt/hatchery-prev}")"
HEALTHZ_URL="${HATCHERY_HEALTHZ_URL:-http://127.0.0.1:8100/healthz}"
HEALTHZ_TIMEOUT="${HATCHERY_HEALTHZ_TIMEOUT:-15}"
SETTLE_SECONDS="${HATCHERY_SETTLE_SECONDS:-2}"
SYSTEMCTL_BIN="$(resolve_cmd_path "${HATCHERY_SYSTEMCTL:-systemctl}")"
LOCK_FILE="$(resolve_abs_path "${HATCHERY_LOCK_FILE:-/var/lock/hatchery-deploy.lock}")"
PYTHON_BIN="$(resolve_cmd_path "${HATCHERY_PYTHON:-python3}")"

if [[ ! "$HEALTHZ_TIMEOUT" =~ ^[1-9][0-9]*$ ]]; then
  die "HATCHERY_HEALTHZ_TIMEOUT must be a positive integer (got: ${HEALTHZ_TIMEOUT})"
fi

if [[ ! "$SETTLE_SECONDS" =~ ^[0-9]+$ ]]; then
  die "HATCHERY_SETTLE_SECONDS must be a non-negative integer (got: ${SETTLE_SECONDS})"
fi

if [[ ! "$HEALTHZ_URL" =~ ^https?:// ]]; then
  die "HATCHERY_HEALTHZ_URL must start with http:// or https:// (got: ${HEALTHZ_URL})"
fi

if ! command -v "$PYTHON_BIN" >/dev/null 2>&1; then
  die "python3 is required for healthz verification (HATCHERY_PYTHON=${PYTHON_BIN})"
fi

PROD_CANON="$(canonical_path "$PROD_DIR")"
PREV_CANON="$(canonical_path "$PREV_DIR")"

if [[ "$PROD_CANON" == "/" || "$PREV_CANON" == "/" ]]; then
  die "refusing unsafe root directory target"
fi
if paths_overlap "$PROD_CANON" "$PREV_CANON"; then
  die "HATCHERY_PROD_DIR (${PROD_DIR}) and HATCHERY_PREV_DIR (${PREV_DIR}) must not overlap"
fi

PROD_TOUCHED=0
LOCK_DIR_HELD=""
SYNC_STAGE_DST=""
SYNC_STAGE_NEXT=""
SYNC_STAGE_OLD=""

cleanup() {
  if [[ -n "$SYNC_STAGE_OLD" && -n "$SYNC_STAGE_DST" && ! -e "$SYNC_STAGE_DST" && -e "$SYNC_STAGE_OLD" ]]; then
    mv "$SYNC_STAGE_OLD" "$SYNC_STAGE_DST" >/dev/null 2>&1 || true
  fi
  if [[ -n "$SYNC_STAGE_NEXT" ]]; then
    rm -rf "$SYNC_STAGE_NEXT" >/dev/null 2>&1 || true
  fi
  if [[ -n "$SYNC_STAGE_OLD" ]]; then
    rm -rf "$SYNC_STAGE_OLD" >/dev/null 2>&1 || true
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
                f"rollback-prod: error: healthz check failed at {url} after {timeout_s}s ({last_err})",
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

validate_prev_snapshot() {
  if [[ ! -d "$PREV_DIR" ]]; then
    die "rollback snapshot directory does not exist: ${PREV_DIR}"
  fi
  local f
  for f in hatchery hatchery-linear; do
    if [[ ! -f "${PREV_DIR}/${f}" || ! -s "${PREV_DIR}/${f}" ]]; then
      die "required rollback snapshot artifact missing or empty: ${PREV_DIR}/${f}"
    fi
  done
  if [[ ! -d "${PREV_DIR}/prompts" ]]; then
    die "required rollback snapshot prompts directory missing: ${PREV_DIR}/prompts"
  fi
}

if [[ "$DRY_RUN" -eq 0 ]]; then
  mkdir -p "$(dirname "$LOCK_FILE")"
  if command -v flock >/dev/null 2>&1; then
    exec 9>"$LOCK_FILE"
    if ! flock -n 9; then
      die "another hatchery deploy/rollback is already in progress (lock: ${LOCK_FILE})"
    fi
  else
    lock_dir="${LOCK_FILE}.d"
    if ! mkdir "$lock_dir" 2>/dev/null; then
      die "another hatchery deploy/rollback is already in progress (lock: ${lock_dir}; if a prior deploy was killed, remove this stale directory)"
    fi
    LOCK_DIR_HELD="$lock_dir"
  fi
fi

validate_prev_snapshot

PREV_VERSION="(none in snapshot)"
HAS_PREV_VERSION=0
if [[ -f "${PREV_DIR}/VERSION" ]]; then
  HAS_PREV_VERSION=1
  PREV_VERSION="$(head -n 1 "${PREV_DIR}/VERSION" | tr -d '\r\n')"
fi

if [[ "$DRY_RUN" -eq 1 ]]; then
  packs_plan="remove ${PROD_DIR}/packs (absent in snapshot)"
  if [[ -d "${PREV_DIR}/packs" ]]; then
    packs_plan="${PREV_DIR}/packs/ -> ${PROD_DIR}/packs/"
  elif [[ ! -e "${PROD_DIR}/packs" ]]; then
    packs_plan="skipped (absent in snapshot and prod)"
  fi
  evals_plan="skipped (absent in snapshot)"
  if [[ -d "${PREV_DIR}/evals" ]]; then
    evals_plan="${PREV_DIR}/evals/ -> ${PROD_DIR}/evals/ (preserving runtime caches)"
  fi
  version_plan="remove ${PROD_DIR}/VERSION (absent in snapshot)"
  if [[ "$HAS_PREV_VERSION" -eq 1 ]]; then
    version_plan="${PREV_DIR}/VERSION -> ${PROD_DIR}/VERSION.next -> ${PROD_DIR}/VERSION"
  fi
  cat <<EOF
[dry-run] Production rollback plan (no files written, no services restarted):
  prev_dir:        ${PREV_DIR}
  prev_version:    ${PREV_VERSION}
  prod_dir:        ${PROD_DIR}
  prompts_sync:    ${PREV_DIR}/prompts/ -> ${PROD_DIR}/prompts/
  packs_sync:      ${packs_plan}
  evals_sync:      ${evals_plan}
  hatchery:        ${PREV_DIR}/hatchery -> ${PROD_DIR}/hatchery.next -> ${PROD_DIR}/hatchery
  hatchery-linear: ${PREV_DIR}/hatchery-linear -> ${PROD_DIR}/hatchery-linear.next -> ${PROD_DIR}/hatchery-linear
  version_file:    ${version_plan}
  restart:         ${SYSTEMCTL_BIN} restart ${PROD_WORKER_SERVICE} ${PROD_LINEAR_SERVICE}
  verify_units:    ${SYSTEMCTL_BIN} is-active --quiet ${PROD_WORKER_SERVICE} && ${PROD_LINEAR_SERVICE} (after ${SETTLE_SECONDS}s settle)
  verify_healthz:  GET ${HEALTHZ_URL} (timeout ${HEALTHZ_TIMEOUT}s, HTTP 200 status=ok)
EOF
  exit 0
fi

mkdir -p "$PROD_DIR"
PROD_TOUCHED=1

printf 'Restoring prompts/ from %s to %s...\n' "$PREV_DIR" "$PROD_DIR"
sync_dir "${PREV_DIR}/prompts" "${PROD_DIR}/prompts"

if [[ -d "${PREV_DIR}/packs" ]]; then
  printf 'Restoring packs/ from %s to %s...\n' "$PREV_DIR" "$PROD_DIR"
  sync_dir "${PREV_DIR}/packs" "${PROD_DIR}/packs"
elif [[ -e "${PROD_DIR}/packs" ]]; then
  printf 'Removing %s/packs/ (absent in snapshot)...\n' "$PROD_DIR"
  rm -rf "${PROD_DIR}/packs"
fi

if [[ -d "${PREV_DIR}/evals" ]]; then
  printf 'Restoring evals/ from %s to %s...\n' "$PREV_DIR" "$PROD_DIR"
  sync_dir "${PREV_DIR}/evals" "${PROD_DIR}/evals" \
    "/.venv/" \
    "/.pytest_cache/" \
    "/.ruff_cache/" \
    "/jobs/" \
    "__pycache__/"
fi

printf 'Atomically restoring binaries and VERSION from %s to %s...\n' "$PREV_DIR" "$PROD_DIR"
install -m 0755 "${PREV_DIR}/hatchery" "${PROD_DIR}/hatchery.next"
install -m 0755 "${PREV_DIR}/hatchery-linear" "${PROD_DIR}/hatchery-linear.next"
if [[ "$HAS_PREV_VERSION" -eq 1 ]]; then
  install -m 0644 "${PREV_DIR}/VERSION" "${PROD_DIR}/VERSION.next"
fi

atomic_mv "${PROD_DIR}/hatchery.next" "${PROD_DIR}/hatchery"
atomic_mv "${PROD_DIR}/hatchery-linear.next" "${PROD_DIR}/hatchery-linear"
if [[ "$HAS_PREV_VERSION" -eq 1 ]]; then
  atomic_mv "${PROD_DIR}/VERSION.next" "${PROD_DIR}/VERSION"
else
  rm -f "${PROD_DIR}/VERSION"
fi

printf 'Restarting %s and %s...\n' "$PROD_WORKER_SERVICE" "$PROD_LINEAR_SERVICE"
"$SYSTEMCTL_BIN" restart "$PROD_WORKER_SERVICE" "$PROD_LINEAR_SERVICE"

if [[ "$SETTLE_SECONDS" -gt 0 ]]; then
  sleep "$SETTLE_SECONDS"
fi

if ! "$SYSTEMCTL_BIN" is-active --quiet "$PROD_WORKER_SERVICE"; then
  die "${PROD_WORKER_SERVICE} is not active after restart"
fi
if ! "$SYSTEMCTL_BIN" is-active --quiet "$PROD_LINEAR_SERVICE"; then
  die "${PROD_LINEAR_SERVICE} is not active after restart"
fi

printf 'Verifying %s (timeout %ss)...\n' "$HEALTHZ_URL" "$HEALTHZ_TIMEOUT"
verify_healthz

rm -f "${PREV_DIR}/.promote-unverified"
printf 'Rolled back Production to %s (%s)\n' "$PREV_VERSION" "$PROD_DIR"
