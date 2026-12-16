#!/usr/bin/env bash
set -euo pipefail

# Instant atomic rollback of Staging Hatchery (/opt/hatchery-staging by default)
# from the previous known-good snapshot (/opt/hatchery-staging-prev by default).
#
# Safety guarantee: never writes to Production (/opt/hatchery) and never
# restarts hatchery.service or hatchery-linear.service.

readonly STAGING_SERVICE="hatchery-staging.service"
readonly PROD_DIR_DENY="/opt/hatchery"

usage() {
  cat <<'EOF'
Usage: rollback-staging.sh [--dry-run] [-h|--help]

Atomically restore hatchery, hatchery-linear, prompts/, optional packs/,
optional evals/, and VERSION from HATCHERY_STAGING_PREV_DIR into
HATCHERY_STAGING_DIR via .next + atomic mv, pin the rolled-back bad SHA in
HATCHERY_STAGING_DIR/.rolled-back-sha so background auto-CD does not redeploy
it, restart hatchery-staging.service, and verify the unit is active.

Options:
  --dry-run   Validate rollback snapshot and print planned actions without
              mutating files or restarting services
  -h, --help  Show this help message and exit

Environment overrides:
  HATCHERY_STAGING_DIR      Staging target dir (default: /opt/hatchery-staging)
  HATCHERY_STAGING_PREV_DIR Staging rollback snapshot dir (default: /opt/hatchery-staging-prev)
  HATCHERY_SETTLE_SECONDS   Seconds to wait after restart before is-active check (default: 2)
  HATCHERY_SYSTEMCTL        systemctl binary (default: systemctl)
  HATCHERY_LOCK_FILE        flock path (default: /var/lock/hatchery-deploy.lock)
EOF
}

die() {
  printf 'rollback-staging: error: %s\n' "$*" >&2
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

read_first_line() {
  local f="$1"
  local line=""
  if [[ -f "$f" ]]; then
    IFS= read -r line < "$f" || true
    line="${line%$'\r'}"
  fi
  printf '%s' "$line"
}

extract_version_sha() {
  local f="$1"
  local line token
  line="$(read_first_line "$f")"
  token="${line%%[[:space:]]*}"
  if [[ "$token" =~ ^[0-9a-f]{40}$ ]]; then
    printf '%s' "$token"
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

STAGING_DIR="$(validate_dir_var "HATCHERY_STAGING_DIR" "${HATCHERY_STAGING_DIR:-/opt/hatchery-staging}")"
STAGING_PREV_DIR="$(validate_dir_var "HATCHERY_STAGING_PREV_DIR" "${HATCHERY_STAGING_PREV_DIR:-/opt/hatchery-staging-prev}")"
SETTLE_SECONDS="${HATCHERY_SETTLE_SECONDS:-2}"
SYSTEMCTL_BIN="$(resolve_cmd_path "${HATCHERY_SYSTEMCTL:-systemctl}")"
LOCK_FILE="$(resolve_abs_path "${HATCHERY_LOCK_FILE:-/var/lock/hatchery-deploy.lock}")"

if [[ ! "$SETTLE_SECONDS" =~ ^[0-9]+$ ]]; then
  die "HATCHERY_SETTLE_SECONDS must be a non-negative integer (got: ${SETTLE_SECONDS})"
fi

STAGING_CANON="$(canonical_path "$STAGING_DIR")"
STAGING_PREV_CANON="$(canonical_path "$STAGING_PREV_DIR")"
PROD_CANON="$(canonical_path "$PROD_DIR_DENY")"

if [[ "$STAGING_CANON" == "/" ]] || paths_overlap "$STAGING_CANON" "$PROD_CANON"; then
  die "refusing unsafe HATCHERY_STAGING_DIR: ${STAGING_DIR}"
fi
if [[ "$STAGING_PREV_CANON" == "/" ]] || paths_overlap "$STAGING_PREV_CANON" "$PROD_CANON"; then
  die "refusing unsafe HATCHERY_STAGING_PREV_DIR: ${STAGING_PREV_DIR}"
fi
if paths_overlap "$STAGING_CANON" "$STAGING_PREV_CANON"; then
  die "HATCHERY_STAGING_DIR (${STAGING_DIR}) and HATCHERY_STAGING_PREV_DIR (${STAGING_PREV_DIR}) must not overlap"
fi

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
    rm -f \
      "${STAGING_DIR}/hatchery.next" \
      "${STAGING_DIR}/hatchery-linear.next" \
      "${STAGING_DIR}/VERSION.next" \
      "${STAGING_DIR}/.rolled-back-sha.next"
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
    printf 'rollback-staging: error: refusing to overwrite directory target: %s\n' "$dst" >&2
    return 1
  fi
  if [[ "$MV_SUPPORTS_T" -eq 1 ]]; then
    mv -f -T "$src" "$dst" || return 1
  else
    mv -f "$src" "$dst" || return 1
  fi
}

sync_dir() {
  local src="$1"
  local dst="$2"
  shift 2

  if command -v rsync >/dev/null 2>&1; then
    mkdir -p "$dst" || return 1
    local -a rsync_args=(-a -c --delete)
    local excl
    for excl in "$@"; do
      rsync_args+=("--exclude=${excl}")
    done
    rsync "${rsync_args[@]}" "${src%/}/" "${dst%/}/" || return 1
    return 0
  fi

  SYNC_STAGE_DST="$dst"
  SYNC_STAGE_NEXT="${dst%/}.next.$$"
  SYNC_STAGE_OLD="${dst%/}.old.$$"
  rm -rf "$SYNC_STAGE_NEXT" "$SYNC_STAGE_OLD" || return 1
  mkdir -p "$SYNC_STAGE_NEXT" || return 1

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
    tar -C "$src" "${tar_args[@]}" -cf - . | tar -C "$SYNC_STAGE_NEXT" -xf - || return 1
  else
    tar -C "$src" -cf - . | tar -C "$SYNC_STAGE_NEXT" -xf - || return 1
  fi

  if [[ -e "$dst" ]]; then
    mv "$dst" "$SYNC_STAGE_OLD" || return 1
  fi
  mv "$SYNC_STAGE_NEXT" "$dst" || return 1

  if [[ -d "$SYNC_STAGE_OLD" && "${#preserve_top[@]}" -gt 0 ]]; then
    local rel
    for rel in "${preserve_top[@]}"; do
      if [[ -e "${SYNC_STAGE_OLD}/${rel}" && ! -e "${dst}/${rel}" ]]; then
        mv "${SYNC_STAGE_OLD}/${rel}" "${dst}/${rel}" || return 1
      fi
    done
  fi

  rm -rf "$SYNC_STAGE_OLD" || return 1
  SYNC_STAGE_DST=""
  SYNC_STAGE_NEXT=""
  SYNC_STAGE_OLD=""
}

validate_prev_snapshot() {
  if [[ ! -d "$STAGING_PREV_DIR" ]]; then
    die "staging rollback snapshot directory does not exist: ${STAGING_PREV_DIR}"
  fi
  local f
  for f in hatchery hatchery-linear; do
    if [[ ! -f "${STAGING_PREV_DIR}/${f}" || ! -s "${STAGING_PREV_DIR}/${f}" ]]; then
      die "required staging rollback snapshot artifact missing or empty: ${STAGING_PREV_DIR}/${f}"
    fi
  done
  if [[ ! -d "${STAGING_PREV_DIR}/prompts" ]]; then
    die "required staging rollback snapshot prompts directory missing: ${STAGING_PREV_DIR}/prompts"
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

BAD_SHA="$(extract_version_sha "${STAGING_DIR}/VERSION")"
RESTORED_SHA="$(extract_version_sha "${STAGING_PREV_DIR}/VERSION")"

PREV_VERSION="(none in snapshot)"
HAS_PREV_VERSION=0
if [[ -f "${STAGING_PREV_DIR}/VERSION" ]]; then
  HAS_PREV_VERSION=1
  PREV_VERSION="$(read_first_line "${STAGING_PREV_DIR}/VERSION")"
fi

SHOULD_PIN_BAD_SHA=0
if [[ "$BAD_SHA" =~ ^[0-9a-f]{40}$ && "$BAD_SHA" != "$RESTORED_SHA" ]]; then
  SHOULD_PIN_BAD_SHA=1
fi

if [[ "$DRY_RUN" -eq 1 ]]; then
  packs_plan="remove ${STAGING_DIR}/packs (absent in snapshot)"
  if [[ -d "${STAGING_PREV_DIR}/packs" ]]; then
    packs_plan="${STAGING_PREV_DIR}/packs/ -> ${STAGING_DIR}/packs/"
  elif [[ ! -e "${STAGING_DIR}/packs" ]]; then
    packs_plan="skipped (absent in snapshot and staging)"
  fi
  evals_plan="skipped (absent in snapshot)"
  if [[ -d "${STAGING_PREV_DIR}/evals" ]]; then
    evals_plan="${STAGING_PREV_DIR}/evals/ -> ${STAGING_DIR}/evals/ (preserving runtime caches)"
  fi
  version_plan="remove ${STAGING_DIR}/VERSION (absent in snapshot)"
  if [[ "$HAS_PREV_VERSION" -eq 1 ]]; then
    version_plan="${STAGING_PREV_DIR}/VERSION -> ${STAGING_DIR}/VERSION.next -> ${STAGING_DIR}/VERSION"
  fi
  pin_plan="none (current staging SHA absent or matches snapshot)"
  if [[ "$SHOULD_PIN_BAD_SHA" -eq 1 ]]; then
    pin_plan="write ${BAD_SHA} -> ${STAGING_DIR}/.rolled-back-sha"
  fi
  cat <<EOF
[dry-run] Staging rollback plan (no files written, no services restarted):
  staging_prev_dir: ${STAGING_PREV_DIR}
  prev_version:     ${PREV_VERSION}
  staging_dir:      ${STAGING_DIR}
  rolled_back_pin:  ${pin_plan}
  prompts_sync:     ${STAGING_PREV_DIR}/prompts/ -> ${STAGING_DIR}/prompts/
  packs_sync:       ${packs_plan}
  evals_sync:       ${evals_plan}
  hatchery:         ${STAGING_PREV_DIR}/hatchery -> ${STAGING_DIR}/hatchery.next -> ${STAGING_DIR}/hatchery
  hatchery-linear:  ${STAGING_PREV_DIR}/hatchery-linear -> ${STAGING_DIR}/hatchery-linear.next -> ${STAGING_DIR}/hatchery-linear
  version_file:     ${version_plan}
  restart:          ${SYSTEMCTL_BIN} restart ${STAGING_SERVICE}
  verify:           ${SYSTEMCTL_BIN} is-active --quiet ${STAGING_SERVICE} (after ${SETTLE_SECONDS}s settle)
EOF
  exit 0
fi

mkdir -p "$STAGING_DIR"
STAGING_TOUCHED=1

printf 'Restoring prompts/ from %s to %s...\n' "$STAGING_PREV_DIR" "$STAGING_DIR"
sync_dir "${STAGING_PREV_DIR}/prompts" "${STAGING_DIR}/prompts"

if [[ -d "${STAGING_PREV_DIR}/packs" ]]; then
  printf 'Restoring packs/ from %s to %s...\n' "$STAGING_PREV_DIR" "$STAGING_DIR"
  sync_dir "${STAGING_PREV_DIR}/packs" "${STAGING_DIR}/packs"
elif [[ -e "${STAGING_DIR}/packs" ]]; then
  printf 'Removing %s/packs/ (absent in snapshot)...\n' "$STAGING_DIR"
  rm -rf "${STAGING_DIR}/packs"
fi

if [[ -d "${STAGING_PREV_DIR}/evals" ]]; then
  printf 'Restoring evals/ from %s to %s...\n' "$STAGING_PREV_DIR" "$STAGING_DIR"
  sync_dir "${STAGING_PREV_DIR}/evals" "${STAGING_DIR}/evals" \
    "/.venv/" \
    "/.pytest_cache/" \
    "/.ruff_cache/" \
    "/jobs/" \
    "__pycache__/"
fi

printf 'Atomically restoring binaries and VERSION from %s to %s...\n' "$STAGING_PREV_DIR" "$STAGING_DIR"
copy_file_mode "${STAGING_PREV_DIR}/hatchery" "${STAGING_DIR}/hatchery.next" 0755
copy_file_mode "${STAGING_PREV_DIR}/hatchery-linear" "${STAGING_DIR}/hatchery-linear.next" 0755
if [[ "$HAS_PREV_VERSION" -eq 1 ]]; then
  copy_file_mode "${STAGING_PREV_DIR}/VERSION" "${STAGING_DIR}/VERSION.next" 0644
fi

atomic_mv "${STAGING_DIR}/hatchery.next" "${STAGING_DIR}/hatchery"
atomic_mv "${STAGING_DIR}/hatchery-linear.next" "${STAGING_DIR}/hatchery-linear"
if [[ "$HAS_PREV_VERSION" -eq 1 ]]; then
  atomic_mv "${STAGING_DIR}/VERSION.next" "${STAGING_DIR}/VERSION"
else
  rm -f "${STAGING_DIR}/VERSION"
fi

if [[ "$SHOULD_PIN_BAD_SHA" -eq 1 ]]; then
  printf '%s\n' "$BAD_SHA" > "${STAGING_DIR}/.rolled-back-sha.next"
  chmod 0644 "${STAGING_DIR}/.rolled-back-sha.next"
  atomic_mv "${STAGING_DIR}/.rolled-back-sha.next" "${STAGING_DIR}/.rolled-back-sha"
fi

printf 'Restarting %s...\n' "$STAGING_SERVICE"
"$SYSTEMCTL_BIN" restart "$STAGING_SERVICE"

if [[ "$SETTLE_SECONDS" -gt 0 ]]; then
  sleep "$SETTLE_SECONDS"
fi

if ! "$SYSTEMCTL_BIN" is-active --quiet "$STAGING_SERVICE"; then
  die "${STAGING_SERVICE} is not active after restart"
fi

rm -f "${STAGING_PREV_DIR}/.deploy-unverified"

if [[ "$SHOULD_PIN_BAD_SHA" -eq 1 ]]; then
  printf 'Rolled back Staging to %s (%s); pinned rolled-back SHA %s in %s/.rolled-back-sha\n' \
    "$PREV_VERSION" "$STAGING_DIR" "$BAD_SHA" "$STAGING_DIR"
else
  printf 'Rolled back Staging to %s (%s)\n' "$PREV_VERSION" "$STAGING_DIR"
fi
