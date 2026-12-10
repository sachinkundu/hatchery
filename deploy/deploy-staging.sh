#!/usr/bin/env bash
set -euo pipefail

# Build and deploy a candidate Hatchery revision to Staging
# (/opt/hatchery-staging by default) and restart hatchery-staging.service.
#
# Safety guarantee: never writes to Production binaries/prompts and never
# restarts hatchery.service or hatchery-linear.service.

readonly STAGING_SERVICE="hatchery-staging.service"
readonly PROD_DIR_DENY="/opt/hatchery"

usage() {
  cat <<'EOF'
Usage: deploy-staging.sh [--ref <git-ref>] [--dry-run] [-h|--help]

Build hatchery and hatchery-linear from a detached git worktree at <git-ref>,
sync prompts/ (and evals/ if present), stamp VERSION with "<sha> <utc-timestamp>",
atomically swap binaries and VERSION into HATCHERY_STAGING_DIR, and restart
hatchery-staging.service.

Options:
  --ref <git-ref>   Git ref or commit SHA to deploy (default: origin/main)
  --dry-run         Resolve ref locally and print planned actions without writing or restarting
  -h, --help        Show this help message and exit

Environment overrides:
  HATCHERY_SRC_DIR        Source git repo (default: /opt/hatchery/src)
  HATCHERY_STAGING_DIR    Staging target dir (default: /opt/hatchery-staging)
  HATCHERY_SYSTEMCTL      systemctl binary (default: systemctl)
  HATCHERY_GO             go binary (default: go from PATH, else /usr/local/go/bin/go)
  HATCHERY_LOCK_FILE      flock path (default: /var/lock/hatchery-deploy.lock)
  HATCHERY_NO_FETCH       Set to 1 to skip git fetch (default: 0)
  HATCHERY_SETTLE_SECONDS Seconds to wait after restart before is-active check (default: 2)
EOF
}

die() {
  printf 'deploy-staging: error: %s\n' "$*" >&2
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

paths_overlap() {
  local a="$1"
  local b="$2"
  [[ "$a" == "$b" || "$a/" == "$b/"* || "$b/" == "$a/"* ]]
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
STAGING_DIR_RAW="${HATCHERY_STAGING_DIR:-/opt/hatchery-staging}"
SYSTEMCTL_BIN="$(resolve_cmd_path "${HATCHERY_SYSTEMCTL:-systemctl}")"
GO_BIN="$(resolve_go_bin)"
LOCK_FILE="$(resolve_abs_path "${HATCHERY_LOCK_FILE:-/var/lock/hatchery-deploy.lock}")"
NO_FETCH="${HATCHERY_NO_FETCH:-0}"
SETTLE_SECONDS="${HATCHERY_SETTLE_SECONDS:-2}"

case "$NO_FETCH" in
  0|1) ;;
  *) die "HATCHERY_NO_FETCH must be 0 or 1 (got: ${NO_FETCH})" ;;
esac

if [[ ! "$SETTLE_SECONDS" =~ ^[0-9]+$ ]]; then
  die "HATCHERY_SETTLE_SECONDS must be a non-negative integer (got: ${SETTLE_SECONDS})"
fi

if [[ -z "$SRC_DIR_RAW" ]]; then
  die "HATCHERY_SRC_DIR must not be empty"
fi
if [[ -z "$STAGING_DIR_RAW" ]]; then
  die "HATCHERY_STAGING_DIR must not be empty"
fi

SRC_DIR="$(resolve_abs_path "$SRC_DIR_RAW")"
STAGING_DIR="$(resolve_abs_path "$STAGING_DIR_RAW")"

if [[ "/${STAGING_DIR}/" == *"/../"* || "/${STAGING_DIR}/" == *"/./"* ]]; then
  die "refusing unsafe HATCHERY_STAGING_DIR containing relative traversal segments: ${STAGING_DIR}"
fi

if [[ ! -d "$SRC_DIR" ]] || ! git -C "$SRC_DIR" rev-parse --git-dir >/dev/null 2>&1; then
  die "HATCHERY_SRC_DIR is not a git repository: ${SRC_DIR}"
fi

SRC_CANON="$(canonical_path "$SRC_DIR")"
STAGING_CANON="$(canonical_path "$STAGING_DIR")"
PROD_CANON="$(canonical_path "$PROD_DIR_DENY")"

if [[ "$STAGING_CANON" == "/" ]] \
  || paths_overlap "$STAGING_CANON" "$PROD_CANON" \
  || paths_overlap "$STAGING_CANON" "$SRC_CANON"; then
  die "refusing unsafe HATCHERY_STAGING_DIR: ${STAGING_DIR}"
fi

TMP_WT=""
STAGING_TOUCHED=0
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
  if [[ "$DRY_RUN" -eq 0 && "$STAGING_TOUCHED" -eq 1 ]]; then
    rm -rf \
      "${STAGING_DIR}/hatchery.next" \
      "${STAGING_DIR}/hatchery-linear.next" \
      "${STAGING_DIR}/VERSION.next" \
      "${STAGING_DIR}/prompts.next" \
      "${STAGING_DIR}/evals.next"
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
    local -a rsync_args=(-a --delete)
    local excl
    for excl in "$@"; do
      rsync_args+=("--exclude=${excl}")
    done
    rsync "${rsync_args[@]}" "${src%/}/" "${dst%/}/"
    return 0
  fi

  # Fallback when rsync is unavailable (e.g., minimal CI container images):
  # stage via tar into a sibling .next directory and replace cleanly.
  SYNC_STAGE_DST="$dst"
  SYNC_STAGE_NEXT="${dst%/}.next"
  SYNC_STAGE_OLD="${dst%/}.old.$$"
  rm -rf "$SYNC_STAGE_NEXT" "$SYNC_STAGE_OLD"
  mkdir -p "$SYNC_STAGE_NEXT"

  local -a tar_args=()
  local excl
  for excl in "$@"; do
    tar_args+=("--exclude=${excl%/}")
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
  rm -rf "$SYNC_STAGE_OLD"
  SYNC_STAGE_DST=""
  SYNC_STAGE_NEXT=""
  SYNC_STAGE_OLD=""
}

if [[ "$DRY_RUN" -eq 0 ]]; then
  mkdir -p "$(dirname "$LOCK_FILE")"
  if command -v flock >/dev/null 2>&1; then
    exec 9>"$LOCK_FILE"
    if ! flock -n 9; then
      die "another staging deploy is already in progress (lock: ${LOCK_FILE})"
    fi
  else
    lock_dir="${LOCK_FILE}.d"
    if ! mkdir "$lock_dir" 2>/dev/null; then
      die "another staging deploy is already in progress (lock: ${lock_dir}; if a prior deploy was killed, remove this stale directory)"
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
  evals_plan="evals/ -> ${STAGING_DIR}/evals/ (skipped: evals/ absent in commit)"
  if git -C "$SRC_DIR" cat-file -e "${SHA}:evals" 2>/dev/null; then
    evals_plan="evals/ -> ${STAGING_DIR}/evals/ (excluding .venv/, .pytest_cache/, .ruff_cache/, jobs/, __pycache__/)"
  fi

  cat <<EOF
[dry-run] Staging deployment plan (no files written, no services restarted):
  ref:             ${REF}
  fetch:           ${fetch_note}
  sha (local):     ${SHA}
  src_dir:         ${SRC_DIR}
  staging_dir:     ${STAGING_DIR}
  hatchery:        ${STAGING_DIR}/hatchery.next -> ${STAGING_DIR}/hatchery
  hatchery-linear: ${STAGING_DIR}/hatchery-linear.next -> ${STAGING_DIR}/hatchery-linear
  prompts_sync:    prompts/ -> ${STAGING_DIR}/prompts/
  evals_sync:      ${evals_plan}
  version_file:    ${STAGING_DIR}/VERSION.next -> ${STAGING_DIR}/VERSION
  version_value:   ${VERSION_CONTENT}
  restart:         ${SYSTEMCTL_BIN} restart ${STAGING_SERVICE}
  verify:          ${SYSTEMCTL_BIN} is-active --quiet ${STAGING_SERVICE} (after ${SETTLE_SECONDS}s settle)
EOF
  exit 0
fi

TMP_WT="$(mktemp -d "${TMPDIR:-/tmp}/hatchery-deploy-wt.XXXXXX")"
git -C "$SRC_DIR" worktree add --detach --quiet "$TMP_WT" "$SHA"

if [[ ! -d "${TMP_WT}/prompts" ]]; then
  die "expected prompts/ directory not found in ${SHA}"
fi

mkdir -p "$STAGING_DIR"
STAGING_TOUCHED=1

printf 'Building staging binaries at %s (ref: %s)...\n' "$SHA" "$REF"
(
  cd "$TMP_WT"
  CGO_ENABLED=0 "$GO_BIN" build -trimpath -o "${STAGING_DIR}/hatchery.next" ./
)
chmod 0755 "${STAGING_DIR}/hatchery.next"

(
  cd "$TMP_WT"
  CGO_ENABLED=0 "$GO_BIN" build -trimpath -o "${STAGING_DIR}/hatchery-linear.next" ./cmd/hatchery-linear
)
chmod 0755 "${STAGING_DIR}/hatchery-linear.next"

printf '%s\n' "$VERSION_CONTENT" > "${STAGING_DIR}/VERSION.next"
chmod 0644 "${STAGING_DIR}/VERSION.next"

printf 'Syncing prompts/ into %s/prompts/...\n' "$STAGING_DIR"
sync_dir "${TMP_WT}/prompts" "${STAGING_DIR}/prompts"

if [[ -d "${TMP_WT}/evals" ]]; then
  printf 'Syncing evals/ into %s/evals/...\n' "$STAGING_DIR"
  sync_dir "${TMP_WT}/evals" "${STAGING_DIR}/evals" \
    ".venv/" \
    ".pytest_cache/" \
    ".ruff_cache/" \
    "jobs/" \
    "__pycache__/"
fi

printf 'Atomically swapping staging binaries and VERSION...\n'
atomic_mv "${STAGING_DIR}/hatchery.next" "${STAGING_DIR}/hatchery"
atomic_mv "${STAGING_DIR}/hatchery-linear.next" "${STAGING_DIR}/hatchery-linear"
atomic_mv "${STAGING_DIR}/VERSION.next" "${STAGING_DIR}/VERSION"

printf 'Restarting %s...\n' "$STAGING_SERVICE"
"$SYSTEMCTL_BIN" restart "$STAGING_SERVICE"
if [[ "$SETTLE_SECONDS" -gt 0 ]]; then
  sleep "$SETTLE_SECONDS"
fi
if ! "$SYSTEMCTL_BIN" is-active --quiet "$STAGING_SERVICE"; then
  die "${STAGING_SERVICE} is not active after restart"
fi

printf 'Deployed staging %s (%s) to %s\n' "$SHA" "$DEPLOY_TS" "$STAGING_DIR"
