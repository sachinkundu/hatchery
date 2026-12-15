#!/usr/bin/env bash
# Build or verify the pre-baked Harbor evaluation base image (hatchery-eval-base:go1.26)
# and keep a stopped (0-CPU, 0-RAM) anchor container referencing it so Coolify / Docker
# image pruning (`docker image prune -a`) never evicts the eval base image.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
EVALS_DIR="${HATCHERY_EVALS_DIR:-${REPO_ROOT}/evals}"
IMAGE_TAG="${HATCHERY_EVAL_BASE_IMAGE:-hatchery-eval-base:go1.26}"
ANCHOR_NAME="${HATCHERY_EVAL_BASE_ANCHOR:-hatchery-eval-base-anchor}"
FORCE_REBUILD=0

usage() {
	cat <<'EOF'
Usage: ensure-eval-base.sh [--rebuild] [--evals-dir DIR] [--image TAG]

Ensures the Harbor evaluation base Docker image exists locally and is pinned by
a stopped anchor container (`hatchery-eval-base-anchor`) so `docker image prune -a`
cannot evict it.
EOF
}

while [[ $# -gt 0 ]]; do
	case "$1" in
		--rebuild)
			FORCE_REBUILD=1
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

need_build=0
if [[ "${FORCE_REBUILD}" -eq 1 ]]; then
	need_build=1
elif ! docker image inspect "${IMAGE_TAG}" >/dev/null 2>&1; then
	need_build=1
fi

if [[ "${need_build}" -eq 1 ]]; then
	echo "[eval-base] Building ${IMAGE_TAG} from ${EVALS_DIR} ..."
	docker build \
		--label "hatchery.eval.keep=true" \
		-f "${EVALS_DIR}/docker/Dockerfile.eval-base" \
		-t "${IMAGE_TAG}" \
		"${EVALS_DIR}"
else
	echo "[eval-base] Image ${IMAGE_TAG} already present."
fi

# Refresh anchor container so it always points to the current image digest.
want_image_id="$(docker image inspect -f '{{.Id}}' "${IMAGE_TAG}")"
cur_anchor_image="$(docker container inspect -f '{{.Image}}' "${ANCHOR_NAME}" 2>/dev/null || true)"

if [[ "${cur_anchor_image}" != "${want_image_id}" ]]; then
	docker rm -f "${ANCHOR_NAME}" >/dev/null 2>&1 || true
	docker create \
		--name "${ANCHOR_NAME}" \
		--label "hatchery.eval.keep=true" \
		"${IMAGE_TAG}" \
		/bin/true >/dev/null
	echo "[eval-base] Anchored ${IMAGE_TAG} via stopped container ${ANCHOR_NAME}."
else
	echo "[eval-base] Anchor container ${ANCHOR_NAME} already pins ${IMAGE_TAG}."
fi
