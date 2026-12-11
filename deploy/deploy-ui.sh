#!/usr/bin/env bash
set -euo pipefail

# Build and atomically deploy the Hatchery Factory Cockpit UI binary
# (/opt/hatchery/hatchery-ui by default) without draining or restarting any
# Hatchet worker or webhook bridge service.
#
# Safety guarantee: never touches worker binaries, prompts, runtime config
# files, or worker/webhook systemd units; automatically rolls back to
# hatchery-ui.prev if restart, is-active, or /healthz verification fails.

usage() {
  cat <<'EOF'
Usage: deploy-ui.sh [--ref <git-ref>] [--dry-run] [-h|--help]

Build ./cmd/hatchery-ui from a detached git worktree at <git-ref>, back up the
previous binary to HATCHERY_PROD_DIR/hatchery-ui.prev, atomically swap the new
binary and UI_VERSION into HATCHERY_PROD_DIR, restart HATCHERY_UI_SERVICE, and
verify both systemd is-active and HTTP 200 on HATCHERY_UI_HEALTHZ_URL.

If restart, is-active, or /healthz fails and hatchery-ui.prev exists, restores
the previous binary (and previous UI_VERSION if backed up), restarts
HATCHERY_UI_SERVICE, and exits non-zero.

Options:
  --ref <git-ref>   Git ref or commit SHA to deploy (default: origin/main)
  --dry-run         Resolve ref locally and print planned actions without writing or restarting
  -h, --help        Show this help message and exit

Environment overrides:
  HATCHERY_SRC_DIR             Source git repo (default: /opt/hatchery/src)
  HATCHERY_PROD_DIR            Production target dir (default: /opt/hatchery)
  HATCHERY_UI_SERVICE          UI systemd unit (default: hatchery-ui.service)
  HATCHERY_SYSTEMCTL           systemctl binary (default: systemctl)
  HATCHERY_GO                  go binary (default: go from PATH, else /usr/local/go/bin/go)
  HATCHERY_UI_LOCK_FILE        flock path (default: /var/lock/hatchery-ui-deploy.lock)
  HATCHERY_NO_FETCH            Set to 1 to skip git fetch (default: 0)
  HATCHERY_UI_HEALTHZ_URL      Healthz URL (default: http://127.0.0.1:8110/healthz)
  HATCHERY_UI_HEALTHZ_TIMEOUT  Healthz poll timeout seconds (default: 15)
  HATCHERY_SETTLE_SECONDS      Seconds to wait after restart before is-active check (default: 1)
EOF
}

die() {
  printf 'deploy-ui: error: %s\n' "$*" >&2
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

resolve_go_bin() {
  if [[ -n "${HATCHERY_GO:-}" ]]; then
    resolve_cmd_path "$HATCHERY_GO"
    return 0
  fi
  local found
  if found="$(command -v go 2>/dev/null)"; then
    resolve_cmd_path "$found"
    return 0
  fi
  local fallback
  fallback="$(resolve_cmd_path "${HATCHERY_GO_FALLBACK:-/usr/local/go/bin/go}")"
  if [[ -f "$fallback" && -x "$fallback" ]]; then
    printf '%s' "$fallback"
    return 0
  fi
  printf '%s' "go"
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

copy_file_mode() {
  local src="$1"
  local dst="$2"
  local mode="$3"
  if command -v install >/dev/null 2>&1; then
    install -m "$mode" "$src" "$dst"
  else
    cat "$src" > "$dst"
    chmod "$mode" "$dst"
  fi
}

REF="origin/main"
DRY_RUN=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --ref)
      if [[ $# -lt 2 || -z "$2" || "$2" == -* ]]; then
        die "option --ref requires a non-empty git ref argument"
      fi
      REF="$2"
      shift 2
      ;;
    --ref=*)
      REF="${1#--ref=}"
      if [[ -z "$REF" || "$REF" == -* ]]; then
        die "option --ref requires a non-empty git ref argument"
      fi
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

SRC_DIR_RAW="${HATCHERY_SRC_DIR:-/opt/hatchery/src}"
PROD_DIR_RAW="${HATCHERY_PROD_DIR:-/opt/hatchery}"
UI_SERVICE="${HATCHERY_UI_SERVICE:-hatchery-ui.service}"
SYSTEMCTL_BIN="$(resolve_cmd_path "${HATCHERY_SYSTEMCTL:-systemctl}")"
GO_BIN="$(resolve_go_bin)"
LOCK_FILE="$(resolve_abs_path "${HATCHERY_UI_LOCK_FILE:-/var/lock/hatchery-ui-deploy.lock}")"
NO_FETCH="${HATCHERY_NO_FETCH:-0}"
HEALTHZ_URL="${HATCHERY_UI_HEALTHZ_URL:-http://127.0.0.1:8110/healthz}"
HEALTHZ_TIMEOUT="${HATCHERY_UI_HEALTHZ_TIMEOUT:-15}"
SETTLE_SECONDS="${HATCHERY_SETTLE_SECONDS:-1}"

case "$NO_FETCH" in
  0|1) ;;
  *) die "HATCHERY_NO_FETCH must be 0 or 1 (got: ${NO_FETCH})" ;;
esac

if [[ ! "$SETTLE_SECONDS" =~ ^[0-9]+$ ]]; then
  die "HATCHERY_SETTLE_SECONDS must be a non-negative integer (got: ${SETTLE_SECONDS})"
fi

if [[ ! "$HEALTHZ_TIMEOUT" =~ ^[1-9][0-9]*$ ]]; then
  die "HATCHERY_UI_HEALTHZ_TIMEOUT must be a positive integer (got: ${HEALTHZ_TIMEOUT})"
fi

if [[ ! "$HEALTHZ_URL" =~ ^https?:// ]]; then
  die "HATCHERY_UI_HEALTHZ_URL must start with http:// or https:// (got: ${HEALTHZ_URL})"
fi

if [[ -z "$UI_SERVICE" ]]; then
  die "HATCHERY_UI_SERVICE must not be empty"
fi

case "$UI_SERVICE" in
  hatchery.service|hatchery-staging.service|hatchery-linear.service)
    die "refusing to restart non-UI service: ${UI_SERVICE}"
    ;;
esac

if [[ -z "$SRC_DIR_RAW" ]]; then
  die "HATCHERY_SRC_DIR must not be empty"
fi
if [[ -z "$PROD_DIR_RAW" ]]; then
  die "HATCHERY_PROD_DIR must not be empty"
fi

SRC_DIR="$(resolve_abs_path "$SRC_DIR_RAW")"
PROD_DIR="$(resolve_abs_path "$PROD_DIR_RAW")"

if [[ "/${PROD_DIR}/" == *"/../"* || "/${PROD_DIR}/" == *"/./"* ]]; then
  die "refusing unsafe HATCHERY_PROD_DIR containing relative traversal segments: ${PROD_DIR}"
fi

if [[ ! -d "$SRC_DIR" ]] || ! git -C "$SRC_DIR" rev-parse --git-dir >/dev/null 2>&1; then
  die "HATCHERY_SRC_DIR is not a git repository: ${SRC_DIR}"
fi

SRC_CANON="$(canonical_path "$SRC_DIR")"
PROD_CANON="$(canonical_path "$PROD_DIR")"

if [[ "$PROD_CANON" == "/" || "$PROD_CANON" == "$SRC_CANON" || "$PROD_CANON/" == "$SRC_CANON/"* ]]; then
  die "refusing unsafe HATCHERY_PROD_DIR: ${PROD_DIR}"
fi

TMP_WT=""
PROD_TOUCHED=0
LOCK_DIR_HELD=""
HAS_PREV_BIN=0
HAS_PREV_VERSION=0

cleanup() {
  if [[ "$DRY_RUN" -eq 0 && "$PROD_TOUCHED" -eq 1 ]]; then
    rm -f \
      "${PROD_DIR}/hatchery-ui.next" \
      "${PROD_DIR}/hatchery-ui.prev.tmp" \
      "${PROD_DIR}/UI_VERSION.next" \
      "${PROD_DIR}/UI_VERSION.prev.tmp"
  fi
  if [[ -n "$TMP_WT" ]]; then
    git -C "$SRC_DIR" worktree remove --force "$TMP_WT" >/dev/null 2>&1 || true
    rm -rf "$TMP_WT"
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
    printf 'deploy-ui: error: refusing to overwrite directory target: %s\n' "$dst" >&2
    return 1
  fi
  if [[ "$MV_SUPPORTS_T" -eq 1 ]]; then
    mv -Tf "$src" "$dst" || return 1
  else
    mv -f "$src" "$dst" || return 1
  fi
}

wait_for_healthz() {
  local start_ts now_ts elapsed
  start_ts="$(date +%s)"
  while true; do
    if curl --noproxy '*' -fsS --connect-timeout 2 --max-time 2 "$HEALTHZ_URL" >/dev/null 2>&1; then
      return 0
    fi
    now_ts="$(date +%s)"
    elapsed=$(( now_ts - start_ts ))
    if [[ "$elapsed" -ge "$HEALTHZ_TIMEOUT" ]]; then
      return 1
    fi
    sleep 0.25
  done
}

rollback_and_die() {
  local reason="$1"
  printf 'deploy-ui: error: %s\n' "$reason" >&2
  if [[ "$HAS_PREV_BIN" -eq 1 && -f "${PROD_DIR}/hatchery-ui.prev" && -s "${PROD_DIR}/hatchery-ui.prev" ]]; then
    printf 'deploy-ui: rolling back %s/hatchery-ui from %s/hatchery-ui.prev...\n' "$PROD_DIR" "$PROD_DIR" >&2
    atomic_mv "${PROD_DIR}/hatchery-ui.prev" "${PROD_DIR}/hatchery-ui" || true
    if [[ "$HAS_PREV_VERSION" -eq 1 && -f "${PROD_DIR}/UI_VERSION.prev" ]]; then
      atomic_mv "${PROD_DIR}/UI_VERSION.prev" "${PROD_DIR}/UI_VERSION" || true
    elif [[ "$HAS_PREV_VERSION" -eq 0 ]]; then
      rm -f "${PROD_DIR}/UI_VERSION" || true
    fi
    "$SYSTEMCTL_BIN" restart "$UI_SERVICE" || true
  fi
  exit 1
}

if [[ "$DRY_RUN" -eq 0 ]]; then
  if ! command -v curl >/dev/null 2>&1; then
    die "curl is required for /healthz verification"
  fi
  mkdir -p "$(dirname "$LOCK_FILE")"
  if command -v flock >/dev/null 2>&1; then
    exec 9>"$LOCK_FILE"
    if ! flock -n 9; then
      die "another UI deploy is already in progress (lock: ${LOCK_FILE})"
    fi
  else
    lock_dir="${LOCK_FILE}.d"
    if ! mkdir "$lock_dir" 2>/dev/null; then
      die "another UI deploy is already in progress (lock: ${lock_dir}; if a prior deploy was killed, remove this stale directory)"
    fi
    LOCK_DIR_HELD="$lock_dir"
  fi
fi

if [[ "$DRY_RUN" -eq 0 && "$NO_FETCH" -eq 0 ]]; then
  git -C "$SRC_DIR" fetch --prune origin
  if ! git -C "$SRC_DIR" rev-parse --verify --quiet "${REF}^{commit}" >/dev/null 2>&1; then
    git -C "$SRC_DIR" fetch origin -- "$REF" >/dev/null 2>&1 || true
  fi
fi

SHA="$(git -C "$SRC_DIR" rev-parse --verify --quiet "${REF}^{commit}" || true)"
if [[ ! "$SHA" =~ ^[0-9a-f]{40}$ ]]; then
  die "failed to resolve git ref '${REF}' to a 40-character commit SHA in ${SRC_DIR}"
fi

DEPLOY_TS="$(date -u '+%Y-%m-%dT%H:%M:%SZ')"
VERSION_CONTENT="${SHA} ${DEPLOY_TS}"

if [[ "$DRY_RUN" -eq 1 ]]; then
  fetch_note="skipped (HATCHERY_NO_FETCH=1)"
  if [[ "$NO_FETCH" -eq 0 ]]; then
    fetch_note="skipped in --dry-run (resolved against local repo; real deploy fetches origin first)"
  fi
  cat <<EOF
[dry-run] Zero-drain Factory Cockpit UI deployment plan (no files written, no services restarted):
  ref:           ${REF}
  fetch:         ${fetch_note}
  sha (local):   ${SHA}
  src_dir:       ${SRC_DIR}
  prod_dir:      ${PROD_DIR}
  backup:        ${PROD_DIR}/hatchery-ui -> ${PROD_DIR}/hatchery-ui.prev (when present)
  binary:        ${PROD_DIR}/hatchery-ui.next -> ${PROD_DIR}/hatchery-ui
  version_file:  ${PROD_DIR}/UI_VERSION.next -> ${PROD_DIR}/UI_VERSION
  version_value: ${VERSION_CONTENT}
  restart:       ${SYSTEMCTL_BIN} restart ${UI_SERVICE}
  verify_unit:   ${SYSTEMCTL_BIN} is-active --quiet ${UI_SERVICE} (after ${SETTLE_SECONDS}s settle)
  verify_http:   curl --noproxy '*' -fsS ${HEALTHZ_URL} (timeout ${HEALTHZ_TIMEOUT}s)
EOF
  exit 0
fi

TMP_WT="$(mktemp -d "${TMPDIR:-/tmp}/hatchery-ui-deploy-wt.XXXXXX")"
git -C "$SRC_DIR" worktree add --detach --quiet "$TMP_WT" "$SHA"

mkdir -p "$PROD_DIR"
PROD_TOUCHED=1

printf 'Building hatchery-ui at %s (ref: %s)...\n' "$SHA" "$REF"
(
  cd "$TMP_WT"
  CGO_ENABLED=0 "$GO_BIN" build -trimpath -o "${PROD_DIR}/hatchery-ui.next" ./cmd/hatchery-ui
)
chmod 0755 "${PROD_DIR}/hatchery-ui.next"

printf '%s\n' "$VERSION_CONTENT" > "${PROD_DIR}/UI_VERSION.next"
chmod 0644 "${PROD_DIR}/UI_VERSION.next"

if [[ -f "${PROD_DIR}/hatchery-ui" && -s "${PROD_DIR}/hatchery-ui" ]]; then
  copy_file_mode "${PROD_DIR}/hatchery-ui" "${PROD_DIR}/hatchery-ui.prev.tmp" 0755
  atomic_mv "${PROD_DIR}/hatchery-ui.prev.tmp" "${PROD_DIR}/hatchery-ui.prev"
  HAS_PREV_BIN=1
fi

if [[ -f "${PROD_DIR}/UI_VERSION" ]]; then
  copy_file_mode "${PROD_DIR}/UI_VERSION" "${PROD_DIR}/UI_VERSION.prev.tmp" 0644
  atomic_mv "${PROD_DIR}/UI_VERSION.prev.tmp" "${PROD_DIR}/UI_VERSION.prev"
  HAS_PREV_VERSION=1
fi

printf 'Atomically swapping hatchery-ui and UI_VERSION into %s...\n' "$PROD_DIR"
atomic_mv "${PROD_DIR}/hatchery-ui.next" "${PROD_DIR}/hatchery-ui" || rollback_and_die "failed to swap hatchery-ui binary"
atomic_mv "${PROD_DIR}/UI_VERSION.next" "${PROD_DIR}/UI_VERSION" || rollback_and_die "failed to swap UI_VERSION"

printf 'Restarting %s...\n' "$UI_SERVICE"
if ! "$SYSTEMCTL_BIN" restart "$UI_SERVICE"; then
  rollback_and_die "systemctl restart ${UI_SERVICE} failed"
fi

if [[ "$SETTLE_SECONDS" -gt 0 ]]; then
  sleep "$SETTLE_SECONDS"
fi

if ! "$SYSTEMCTL_BIN" is-active --quiet "$UI_SERVICE"; then
  rollback_and_die "${UI_SERVICE} is not active after restart"
fi

if ! wait_for_healthz; then
  rollback_and_die "healthz check failed at ${HEALTHZ_URL} after ${HEALTHZ_TIMEOUT}s"
fi

printf 'Deployed hatchery-ui %s (%s) to %s\n' "$SHA" "$DEPLOY_TS" "$PROD_DIR"
