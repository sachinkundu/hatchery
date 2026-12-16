#!/usr/bin/env bash
set -euo pipefail

# Build and deploy a candidate Hatchery revision to Staging
# (/opt/hatchery-staging by default), snapshot the previous known-good Staging
# artifacts into /opt/hatchery-staging-prev, and restart hatchery-staging.service.
#
# Safety guarantee: never writes to Production binaries/prompts and never
# restarts hatchery.service or hatchery-linear.service.

readonly STAGING_SERVICE="hatchery-staging.service"
readonly PROD_DIR_DENY="/opt/hatchery"

usage() {
  cat <<'EOF'
Usage: deploy-staging.sh [--ref <git-ref>] [--force] [--dry-run] [-h|--help]

Build hatchery and hatchery-linear from a detached git worktree at <git-ref>,
snapshot the previous known-good Staging installation into
HATCHERY_STAGING_PREV_DIR, sync prompts/ (and packs/, evals/ if present), stamp
VERSION with "<sha> <utc-timestamp>", atomically swap binaries and VERSION into
HATCHERY_STAGING_DIR, and restart hatchery-staging.service.

If Staging is already running and active at the resolved commit SHA (and
--force is not passed), exits 0 immediately without rebuilding or restarting.

Options:
  --ref <git-ref>   Git ref or commit SHA to deploy (default: origin/main)
  --force           Bypass idempotent same-SHA fast-path and rebuild/restart
                    (also clears a matching .rolled-back-sha pin on success)
  --dry-run         Resolve ref locally and print planned actions without writing or restarting
  -h, --help        Show this help message and exit

Environment overrides:
  HATCHERY_SRC_DIR          Source git repo (default: /opt/hatchery/src)
  HATCHERY_STAGING_DIR      Staging target dir (default: /opt/hatchery-staging)
  HATCHERY_STAGING_PREV_DIR Staging rollback snapshot dir (default: /opt/hatchery-staging-prev)
  HATCHERY_SYSTEMCTL        systemctl binary (default: systemctl)
  HATCHERY_GO               go binary (default: go from PATH, else /usr/local/go/bin/go)
  HATCHERY_LOCK_FILE        flock path (default: /var/lock/hatchery-deploy.lock)
  HATCHERY_NO_FETCH         Set to 1 to skip git fetch (default: 0)
  HATCHERY_SETTLE_SECONDS   Seconds to wait after restart before is-active check (default: 2)
  HATCHERY_EVAL_BASE_SCRIPT Override path to ensure-eval-base.sh (default: <worktree>/deploy/ensure-eval-base.sh)
  HATCHERY_SKIP_EVAL_BASE   Set to 1 to skip ensure-eval-base.sh Harbor image sync (default: 0)
EOF
}

die() {
  printf 'deploy-staging: error: %s\n' "$*" >&2
  exit 1
}

die_post_swap() {
  printf 'deploy-staging: error: %s\n' "$*" >&2
  if [[ "${HAS_ROLLBACK_SNAPSHOT:-0}" -eq 1 ]] || has_valid_staging_layout "$STAGING_PREV_DIR"; then
    printf 'deploy-staging: HINT: run deploy/rollback-staging.sh to restore %s\n' "$STAGING_PREV_DIR" >&2
  fi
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

REF="origin/main"
DRY_RUN=0
FORCE=0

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

SRC_DIR_RAW="${HATCHERY_SRC_DIR:-/opt/hatchery/src}"
STAGING_DIR_RAW="${HATCHERY_STAGING_DIR:-/opt/hatchery-staging}"
STAGING_PREV_DIR_RAW="${HATCHERY_STAGING_PREV_DIR:-/opt/hatchery-staging-prev}"
SYSTEMCTL_BIN="$(resolve_cmd_path "${HATCHERY_SYSTEMCTL:-systemctl}")"
GO_BIN="$(resolve_go_bin)"
LOCK_FILE="$(resolve_abs_path "${HATCHERY_LOCK_FILE:-/var/lock/hatchery-deploy.lock}")"
NO_FETCH="${HATCHERY_NO_FETCH:-0}"
SETTLE_SECONDS="${HATCHERY_SETTLE_SECONDS:-2}"
SKIP_EVAL_BASE="${HATCHERY_SKIP_EVAL_BASE:-0}"
EVAL_BASE_SCRIPT_RAW="${HATCHERY_EVAL_BASE_SCRIPT:-}"

case "$NO_FETCH" in
  0|1) ;;
  *) die "HATCHERY_NO_FETCH must be 0 or 1 (got: ${NO_FETCH})" ;;
esac

case "$SKIP_EVAL_BASE" in
  0|1) ;;
  *) die "HATCHERY_SKIP_EVAL_BASE must be 0 or 1 (got: ${SKIP_EVAL_BASE})" ;;
esac

EVAL_BASE_SCRIPT=""
if [[ -n "$EVAL_BASE_SCRIPT_RAW" ]]; then
  EVAL_BASE_SCRIPT="$(resolve_cmd_path "$EVAL_BASE_SCRIPT_RAW")"
fi

if [[ ! "$SETTLE_SECONDS" =~ ^[0-9]+$ ]]; then
  die "HATCHERY_SETTLE_SECONDS must be a non-negative integer (got: ${SETTLE_SECONDS})"
fi

if [[ -z "$SRC_DIR_RAW" ]]; then
  die "HATCHERY_SRC_DIR must not be empty"
fi
if [[ -z "$STAGING_DIR_RAW" ]]; then
  die "HATCHERY_STAGING_DIR must not be empty"
fi
if [[ -z "$STAGING_PREV_DIR_RAW" ]]; then
  die "HATCHERY_STAGING_PREV_DIR must not be empty"
fi

SRC_DIR="$(resolve_abs_path "$SRC_DIR_RAW")"
STAGING_DIR="$(resolve_abs_path "$STAGING_DIR_RAW")"
STAGING_PREV_DIR="$(resolve_abs_path "$STAGING_PREV_DIR_RAW")"

if [[ "/${STAGING_DIR}/" == *"/../"* || "/${STAGING_DIR}/" == *"/./"* ]]; then
  die "refusing unsafe HATCHERY_STAGING_DIR containing relative traversal segments: ${STAGING_DIR}"
fi
if [[ "/${STAGING_PREV_DIR}/" == *"/../"* || "/${STAGING_PREV_DIR}/" == *"/./"* ]]; then
  die "refusing unsafe HATCHERY_STAGING_PREV_DIR containing relative traversal segments: ${STAGING_PREV_DIR}"
fi

if [[ ! -d "$SRC_DIR" ]] || ! git -C "$SRC_DIR" rev-parse --git-dir >/dev/null 2>&1; then
  die "HATCHERY_SRC_DIR is not a git repository: ${SRC_DIR}"
fi

SRC_CANON="$(canonical_path "$SRC_DIR")"
STAGING_CANON="$(canonical_path "$STAGING_DIR")"
STAGING_PREV_CANON="$(canonical_path "$STAGING_PREV_DIR")"
PROD_CANON="$(canonical_path "$PROD_DIR_DENY")"

if [[ "$STAGING_CANON" == "/" ]] \
  || paths_overlap "$STAGING_CANON" "$PROD_CANON" \
  || paths_overlap "$STAGING_CANON" "$SRC_CANON"; then
  die "refusing unsafe HATCHERY_STAGING_DIR: ${STAGING_DIR}"
fi

if [[ "$STAGING_PREV_CANON" == "/" ]] \
  || paths_overlap "$STAGING_PREV_CANON" "$PROD_CANON" \
  || paths_overlap "$STAGING_PREV_CANON" "$SRC_CANON" \
  || paths_overlap "$STAGING_PREV_CANON" "$STAGING_CANON"; then
  die "refusing unsafe HATCHERY_STAGING_PREV_DIR: ${STAGING_PREV_DIR}"
fi

TMP_WT=""
STAGING_TOUCHED=0
LOCK_DIR_HELD=""
SYNC_STAGE_DST=""
SYNC_STAGE_NEXT=""
SYNC_STAGE_OLD=""
PREV_STAGE_NEXT=""
PREV_STAGE_OLD=""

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
  if [[ -n "$PREV_STAGE_OLD" && ! -e "$STAGING_PREV_DIR" && -e "$PREV_STAGE_OLD" ]]; then
    mv "$PREV_STAGE_OLD" "$STAGING_PREV_DIR" >/dev/null 2>&1 || true
  fi
  if [[ -n "$PREV_STAGE_NEXT" ]]; then
    rm -rf "$PREV_STAGE_NEXT" >/dev/null 2>&1 || true
  fi
  if [[ -n "$PREV_STAGE_OLD" ]]; then
    rm -rf "$PREV_STAGE_OLD" >/dev/null 2>&1 || true
  fi
  if [[ "$DRY_RUN" -eq 0 && "$STAGING_TOUCHED" -eq 1 ]]; then
    rm -rf \
      "${STAGING_DIR}/hatchery.next" \
      "${STAGING_DIR}/hatchery-linear.next" \
      "${STAGING_DIR}/VERSION.next" \
      "${STAGING_DIR}/prompts.next" \
      "${STAGING_DIR}/packs.next" \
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
    printf 'deploy-staging: error: refusing to overwrite directory target: %s\n' "$dst" >&2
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

  # Fallback when rsync is unavailable (e.g., minimal CI container images):
  # stage via tar into a sibling .next directory, swap atomically, and carry
  # over any anchored top-level excluded runtime directories (e.g. /.venv/)
  # from the previous destination in O(1).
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

has_valid_staging_layout() {
  local dir="$1"
  [[ -f "${dir}/hatchery" && -s "${dir}/hatchery" \
    && -f "${dir}/hatchery-linear" && -s "${dir}/hatchery-linear" \
    && -d "${dir}/prompts" ]]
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

# Idempotent same-SHA fast-path: skip rebuild & restart when Staging is already
# healthy and active at the exact target commit SHA (unless --force is set).
if [[ "$DRY_RUN" -eq 0 && "$FORCE" -eq 0 ]]; then
  if [[ -f "${STAGING_DIR}/VERSION" ]] && has_valid_staging_layout "$STAGING_DIR"; then
    CURRENT_VERSION_LINE="$(read_first_line "${STAGING_DIR}/VERSION")"
    if [[ "$CURRENT_VERSION_LINE" == "${SHA} "* ]] && "$SYSTEMCTL_BIN" is-active --quiet "$STAGING_SERVICE"; then
      printf 'Staging already at %s; nothing to deploy\n' "$SHA"
      exit 0
    fi
  fi
fi

DEPLOY_TS="$(date -u '+%Y-%m-%dT%H:%M:%SZ')"
VERSION_CONTENT="${SHA} ${DEPLOY_TS}"

if [[ "$DRY_RUN" -eq 1 ]]; then
  fetch_note="skipped (HATCHERY_NO_FETCH=1)"
  if [[ "$NO_FETCH" -eq 0 ]]; then
    fetch_note="skipped in --dry-run (resolved against local repo; real deploy fetches origin first)"
  fi
  packs_plan="packs/ -> ${STAGING_DIR}/packs/ (skipped: packs/ absent in commit)"
  if git -C "$SRC_DIR" cat-file -e "${SHA}:packs" 2>/dev/null; then
    packs_plan="packs/ -> ${STAGING_DIR}/packs/"
  fi
  evals_plan="evals/ -> ${STAGING_DIR}/evals/ (skipped: evals/ absent in commit)"
  if git -C "$SRC_DIR" cat-file -e "${SHA}:evals" 2>/dev/null; then
    evals_plan="evals/ -> ${STAGING_DIR}/evals/ (excluding /.venv/, /.pytest_cache/, /.ruff_cache/, /jobs/, __pycache__/)"
  fi
  eval_base_plan="skipped (evals/docker/Dockerfile.eval-base absent in commit)"
  if [[ "$SKIP_EVAL_BASE" -eq 1 ]]; then
    eval_base_plan="skipped (HATCHERY_SKIP_EVAL_BASE=1)"
  elif git -C "$SRC_DIR" cat-file -e "${SHA}:evals/docker/Dockerfile.eval-base" 2>/dev/null; then
    eval_base_plan="${EVAL_BASE_SCRIPT:-<worktree>/deploy/ensure-eval-base.sh} --evals-dir <worktree>/evals (rebuild only if inputs changed)"
  fi
  force_label="false"
  if [[ "$FORCE" -eq 1 ]]; then
    force_label="true (--force)"
  fi

  cat <<EOF
[dry-run] Staging deployment plan (no files written, no services restarted):
  ref:              ${REF}
  force:            ${force_label}
  fetch:            ${fetch_note}
  sha (local):      ${SHA}
  src_dir:          ${SRC_DIR}
  staging_dir:      ${STAGING_DIR}
  staging_prev_dir: ${STAGING_PREV_DIR}
  snapshot:         ${STAGING_DIR}/{hatchery,hatchery-linear,prompts,packs,VERSION} -> ${STAGING_PREV_DIR}/ (when existing staging is present)
  hatchery:         ${STAGING_DIR}/hatchery.next -> ${STAGING_DIR}/hatchery
  hatchery-linear:  ${STAGING_DIR}/hatchery-linear.next -> ${STAGING_DIR}/hatchery-linear
  prompts_sync:     prompts/ -> ${STAGING_DIR}/prompts/
  packs_sync:       ${packs_plan}
  evals_sync:       ${evals_plan}
  eval_base_image:  ${eval_base_plan}
  version_file:     ${STAGING_DIR}/VERSION.next -> ${STAGING_DIR}/VERSION
  version_value:    ${VERSION_CONTENT}
  restart:          ${SYSTEMCTL_BIN} restart ${STAGING_SERVICE}
  verify:           ${SYSTEMCTL_BIN} is-active --quiet ${STAGING_SERVICE} (after ${SETTLE_SECONDS}s settle)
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

# Ensure the local Harbor eval base image matches the candidate commit's
# Dockerfile.eval-base and COPYed inputs before mutating live Staging files.
if [[ "$SKIP_EVAL_BASE" -eq 0 && -f "${TMP_WT}/evals/docker/Dockerfile.eval-base" ]]; then
  eval_base_helper="${EVAL_BASE_SCRIPT:-${TMP_WT}/deploy/ensure-eval-base.sh}"
  if [[ -n "$EVAL_BASE_SCRIPT" && ! -f "$eval_base_helper" ]]; then
    die "HATCHERY_EVAL_BASE_SCRIPT not found: ${eval_base_helper}"
  fi
  if [[ -f "$eval_base_helper" ]]; then
    printf 'Ensuring Harbor eval base image from %s/evals...\n' "$TMP_WT"
    if ! bash "$eval_base_helper" --evals-dir "${TMP_WT}/evals"; then
      die "failed to ensure Harbor eval base image (${eval_base_helper})"
    fi
  fi
fi

# Snapshot current known-good Staging installation before mutating live files.
PREV_UNVERIFIED_MARKER="${STAGING_PREV_DIR}/.deploy-unverified"
HAS_ROLLBACK_SNAPSHOT=0
if has_valid_staging_layout "$STAGING_DIR"; then
  SKIP_SNAPSHOT=0
  if [[ -f "$PREV_UNVERIFIED_MARKER" ]] && has_valid_staging_layout "$STAGING_PREV_DIR"; then
    printf 'deploy-staging: WARNING: preserving existing rollback snapshot in %s (previous staging deploy did not pass verification)\n' "$STAGING_PREV_DIR" >&2
    SKIP_SNAPSHOT=1
  elif has_valid_staging_layout "$STAGING_PREV_DIR"; then
    CURRENT_STAGING_SHA="$(extract_version_sha "${STAGING_DIR}/VERSION")"
    EXISTING_PREV_SHA="$(extract_version_sha "${STAGING_PREV_DIR}/VERSION")"
    if [[ -n "$CURRENT_STAGING_SHA" && -n "$EXISTING_PREV_SHA" && "$CURRENT_STAGING_SHA" == "$EXISTING_PREV_SHA" ]]; then
      printf 'Note: Staging SHA (%s) already matches snapshot in %s; preserving existing rollback snapshot.\n' "$CURRENT_STAGING_SHA" "$STAGING_PREV_DIR"
      SKIP_SNAPSHOT=1
    fi
  fi

  if [[ "$SKIP_SNAPSHOT" -eq 0 ]]; then
    printf 'Snapshotting current Staging (%s) into %s...\n' "$STAGING_DIR" "$STAGING_PREV_DIR"
    mkdir -p "$(dirname "$STAGING_PREV_DIR")"
    PREV_STAGE_NEXT="${STAGING_PREV_DIR}.next.$$"
    PREV_STAGE_OLD="${STAGING_PREV_DIR}.old.$$"
    rm -rf "$PREV_STAGE_NEXT" "$PREV_STAGE_OLD"
    mkdir -p "$PREV_STAGE_NEXT"

    copy_file_mode "${STAGING_DIR}/hatchery" "${PREV_STAGE_NEXT}/hatchery" 0755
    copy_file_mode "${STAGING_DIR}/hatchery-linear" "${PREV_STAGE_NEXT}/hatchery-linear" 0755
    if [[ -f "${STAGING_DIR}/VERSION" ]]; then
      copy_file_mode "${STAGING_DIR}/VERSION" "${PREV_STAGE_NEXT}/VERSION" 0644
    fi
    sync_dir "${STAGING_DIR}/prompts" "${PREV_STAGE_NEXT}/prompts"
    if [[ -d "${STAGING_DIR}/packs" ]]; then
      sync_dir "${STAGING_DIR}/packs" "${PREV_STAGE_NEXT}/packs"
    fi
    if [[ -d "${STAGING_DIR}/evals" ]]; then
      sync_dir "${STAGING_DIR}/evals" "${PREV_STAGE_NEXT}/evals" \
        "/.venv/" \
        "/.pytest_cache/" \
        "/.ruff_cache/" \
        "/jobs/" \
        "__pycache__/"
    fi

    if [[ -e "$STAGING_PREV_DIR" ]]; then
      mv "$STAGING_PREV_DIR" "$PREV_STAGE_OLD"
    fi
    mv "$PREV_STAGE_NEXT" "$STAGING_PREV_DIR"
    rm -rf "$PREV_STAGE_OLD"
    PREV_STAGE_NEXT=""
    PREV_STAGE_OLD=""
  fi

  # Guard the rollback snapshot until the new Staging unit passes is-active.
  : > "$PREV_UNVERIFIED_MARKER"
  HAS_ROLLBACK_SNAPSHOT=1
elif [[ -f "$PREV_UNVERIFIED_MARKER" ]]; then
  HAS_ROLLBACK_SNAPSHOT=1
fi

printf 'Syncing prompts/ into %s/prompts/...\n' "$STAGING_DIR"
if ! sync_dir "${TMP_WT}/prompts" "${STAGING_DIR}/prompts"; then
  die_post_swap "failed to sync prompts/"
fi

if [[ -d "${TMP_WT}/packs" ]]; then
  printf 'Syncing packs/ into %s/packs/...\n' "$STAGING_DIR"
  if ! sync_dir "${TMP_WT}/packs" "${STAGING_DIR}/packs"; then
    die_post_swap "failed to sync packs/"
  fi
fi

if [[ -d "${TMP_WT}/evals" ]]; then
  printf 'Syncing evals/ into %s/evals/...\n' "$STAGING_DIR"
  if ! sync_dir "${TMP_WT}/evals" "${STAGING_DIR}/evals" \
    "/.venv/" \
    "/.pytest_cache/" \
    "/.ruff_cache/" \
    "/jobs/" \
    "__pycache__/"; then
    die_post_swap "failed to sync evals/"
  fi
fi

printf 'Atomically swapping staging binaries and VERSION...\n'
atomic_mv "${STAGING_DIR}/hatchery.next" "${STAGING_DIR}/hatchery" || die_post_swap "failed to swap hatchery binary"
atomic_mv "${STAGING_DIR}/hatchery-linear.next" "${STAGING_DIR}/hatchery-linear" || die_post_swap "failed to swap hatchery-linear binary"
atomic_mv "${STAGING_DIR}/VERSION.next" "${STAGING_DIR}/VERSION" || die_post_swap "failed to swap VERSION"

printf 'Restarting %s...\n' "$STAGING_SERVICE"
if ! "$SYSTEMCTL_BIN" restart "$STAGING_SERVICE"; then
  die_post_swap "systemctl restart ${STAGING_SERVICE} failed"
fi
if [[ "$SETTLE_SECONDS" -gt 0 ]]; then
  sleep "$SETTLE_SECONDS"
fi
if ! "$SYSTEMCTL_BIN" is-active --quiet "$STAGING_SERVICE"; then
  die_post_swap "${STAGING_SERVICE} is not active after restart"
fi

if [[ "$HAS_ROLLBACK_SNAPSHOT" -eq 1 && -e "$PREV_UNVERIFIED_MARKER" ]]; then
  rm -f "$PREV_UNVERIFIED_MARKER"
fi

ROLLED_BACK_PIN="${STAGING_DIR}/.rolled-back-sha"
if [[ -f "$ROLLED_BACK_PIN" ]]; then
  PINNED_SHA="$(read_first_line "$ROLLED_BACK_PIN")"
  PINNED_SHA="${PINNED_SHA//[[:space:]]/}"
  if [[ "$FORCE" -eq 1 || "$PINNED_SHA" != "$SHA" ]]; then
    rm -f "$ROLLED_BACK_PIN"
  fi
fi

printf 'Deployed staging %s (%s) to %s\n' "$SHA" "$DEPLOY_TS" "$STAGING_DIR"
