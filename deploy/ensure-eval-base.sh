#!/usr/bin/env bash
# Build or verify the pre-baked Harbor evaluation base image (hatchery-eval-base:go1.26)
# and keep a stopped (0-CPU, 0-RAM) anchor container referencing it so Coolify / Docker
# image pruning (`docker image prune -a`) never evicts the eval base image.
#
# Automatically rebuilds when the image is missing or when its recorded
# `hatchery.eval.inputs_sha256` label differs from the current SHA-256 digest of
# `docker/Dockerfile.eval-base` and all `COPY`ed build inputs under EVALS_DIR.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
EVALS_DIR="${HATCHERY_EVALS_DIR:-${REPO_ROOT}/evals}"
IMAGE_TAG="${HATCHERY_EVAL_BASE_IMAGE:-hatchery-eval-base:go1.26}"
ANCHOR_NAME="${HATCHERY_EVAL_BASE_ANCHOR:-hatchery-eval-base-anchor}"
DOCKER_BIN="${HATCHERY_DOCKER:-docker}"
readonly INPUTS_SHA_LABEL="hatchery.eval.inputs_sha256"
FORCE_REBUILD=0
PRINT_INPUTS_SHA=0

usage() {
	cat <<'EOF'
Usage: ensure-eval-base.sh [--rebuild] [--print-inputs-sha] [--evals-dir DIR] [--image TAG]

Ensures the Harbor evaluation base Docker image exists locally, matches the
current SHA-256 digest of docker/Dockerfile.eval-base and its COPYed inputs,
and is pinned by a stopped anchor container (`hatchery-eval-base-anchor`) so
`docker image prune -a` cannot evict it.

Environment overrides:
  HATCHERY_EVALS_DIR         Evals build context dir (default: <repo>/evals)
  HATCHERY_EVAL_BASE_IMAGE   Docker image tag (default: hatchery-eval-base:go1.26)
  HATCHERY_EVAL_BASE_ANCHOR  Anchor container name (default: hatchery-eval-base-anchor)
  HATCHERY_DOCKER            Docker binary (default: docker)
EOF
}

sha256_file() {
	local path="$1"
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$path" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$path" | awk '{print $1}'
	else
		echo "ERROR: neither sha256sum nor shasum found in PATH" >&2
		return 1
	fi
}

sha256_stdin() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 | awk '{print $1}'
	else
		echo "ERROR: neither sha256sum nor shasum found in PATH" >&2
		return 1
	fi
}

# Collect docker/Dockerfile.eval-base plus every local source path referenced
# by non-multi-stage COPY directives in that Dockerfile, sorted canonically.
collect_build_input_relpaths() {
	local evals_dir="$1"
	local dockerfile="${evals_dir}/docker/Dockerfile.eval-base"
	local -a raw_paths=("docker/Dockerfile.eval-base")

	local line trimmed rest token
	while IFS= read -r line || [[ -n "$line" ]]; do
		trimmed="${line#"${line%%[![:space:]]*}"}"
		if [[ -z "$trimmed" || "$trimmed" == \#* ]]; then
			continue
		fi
		# Match COPY instructions case-insensitively.
		if [[ ! "$trimmed" =~ ^[Cc][Oo][Pp][Yy][[:space:]]+(.+)$ ]]; then
			continue
		fi
		rest="${BASH_REMATCH[1]}"
		# Skip JSON-array COPY form if ever introduced (none in Dockerfile.eval-base).
		if [[ "$rest" == \[* ]]; then
			continue
		fi
		local -a tokens=()
		local from_stage=0
		# Split on shell whitespace without globbing.
		set -f
		# shellcheck disable=SC2206
		local -a words=($rest)
		set +f
		for token in "${words[@]}"; do
			if [[ "$token" == --from=* ]]; then
				from_stage=1
				break
			elif [[ "$token" == --* ]]; then
				continue
			fi
			tokens+=("$token")
		done
		if [[ "$from_stage" -eq 1 || "${#tokens[@]}" -lt 2 ]]; then
			continue
		fi
		# All tokens except the final destination path are local build-context sources.
		local i src
		for (( i = 0; i < ${#tokens[@]} - 1; i++ )); do
			src="${tokens[$i]#./}"
			raw_paths+=("$src")
		done
	done < "$dockerfile"

	local rel full f
	local -a expanded=()
	for rel in "${raw_paths[@]}"; do
		full="${evals_dir}/${rel}"
		if [[ -f "$full" ]]; then
			expanded+=("$rel")
		elif [[ -d "$full" ]]; then
			while IFS= read -r f; do
				expanded+=("${f#"${evals_dir}/"}")
			done < <(find "$full" -type f | LC_ALL=C sort)
		else
			echo "ERROR: eval-base build input not found: ${full}" >&2
			return 1
		fi
	done

	printf '%s\n' "${expanded[@]}" | LC_ALL=C sort -u
}

compute_inputs_sha256() {
	local evals_dir="$1"
	local manifest=""
	local rel h
	while IFS= read -r rel; do
		[[ -n "$rel" ]] || continue
		h="$(sha256_file "${evals_dir}/${rel}")"
		manifest+="${h}  ${rel}"$'\n'
	done < <(collect_build_input_relpaths "$evals_dir")
	printf '%s' "$manifest" | sha256_stdin
}

while [[ $# -gt 0 ]]; do
	case "$1" in
		--rebuild)
			FORCE_REBUILD=1
			shift
			;;
		--print-inputs-sha)
			PRINT_INPUTS_SHA=1
			shift
			;;
		--evals-dir)
			EVALS_DIR="$2"
			shift 2
			;;
		--image)
			IMAGE_TAG="$2"
			shift 2
			;;
		-h|--help)
			usage
			exit 0
			;;
		*)
			echo "Unknown argument: $1" >&2
			usage >&2
			exit 2
			;;
	esac
done

if [[ ! -f "${EVALS_DIR}/docker/Dockerfile.eval-base" ]]; then
	echo "ERROR: Dockerfile.eval-base not found under ${EVALS_DIR}/docker/" >&2
	exit 1
fi

want_inputs_sha="$(compute_inputs_sha256 "${EVALS_DIR}")"
if [[ "${PRINT_INPUTS_SHA}" -eq 1 ]]; then
	printf '%s\n' "${want_inputs_sha}"
	exit 0
fi

need_build=0
build_reason=""
if [[ "${FORCE_REBUILD}" -eq 1 ]]; then
	need_build=1
	build_reason="--rebuild requested"
elif ! "${DOCKER_BIN}" image inspect "${IMAGE_TAG}" >/dev/null 2>&1; then
	need_build=1
	build_reason="image not found locally"
else
	cur_inputs_sha="$("${DOCKER_BIN}" image inspect -f "{{index .Config.Labels \"${INPUTS_SHA_LABEL}\"}}" "${IMAGE_TAG}" 2>/dev/null || true)"
	if [[ "$cur_inputs_sha" == "<no value>" ]]; then
		cur_inputs_sha=""
	fi
	if [[ "${cur_inputs_sha}" != "${want_inputs_sha}" ]]; then
		need_build=1
		cur_short="${cur_inputs_sha:0:12}"
		if [[ -z "$cur_short" ]]; then
			cur_short="<unlabeled>"
		fi
		build_reason="build inputs changed (image=${cur_short} want=${want_inputs_sha:0:12})"
	fi
fi

if [[ "${need_build}" -eq 1 ]]; then
	echo "[eval-base] Building ${IMAGE_TAG} from ${EVALS_DIR} (${build_reason}) ..."
	"${DOCKER_BIN}" build \
		--label "hatchery.eval.keep=true" \
		--label "${INPUTS_SHA_LABEL}=${want_inputs_sha}" \
		-f "${EVALS_DIR}/docker/Dockerfile.eval-base" \
		-t "${IMAGE_TAG}" \
		"${EVALS_DIR}"
else
	echo "[eval-base] Image ${IMAGE_TAG} is up to date (inputs=${want_inputs_sha:0:12})."
fi

# Refresh anchor container so it always points to the current image digest.
want_image_id="$("${DOCKER_BIN}" image inspect -f '{{.Id}}' "${IMAGE_TAG}")"
cur_anchor_image="$("${DOCKER_BIN}" container inspect -f '{{.Image}}' "${ANCHOR_NAME}" 2>/dev/null || true)"

if [[ "${cur_anchor_image}" != "${want_image_id}" ]]; then
	"${DOCKER_BIN}" rm -f "${ANCHOR_NAME}" >/dev/null 2>&1 || true
	"${DOCKER_BIN}" create \
		--name "${ANCHOR_NAME}" \
		--label "hatchery.eval.keep=true" \
		"${IMAGE_TAG}" \
		/bin/true >/dev/null
	echo "[eval-base] Anchored ${IMAGE_TAG} via stopped container ${ANCHOR_NAME}."
else
	echo "[eval-base] Anchor container ${ANCHOR_NAME} already pins ${IMAGE_TAG}."
fi
