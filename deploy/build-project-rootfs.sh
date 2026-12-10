#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"

usage() {
    cat >&2 <<'USAGE'
usage: deploy/build-project-rootfs.sh --repo <owner/repo> [options]

Build or warm a content-addressed Firecracker rootfs (.ext4) image from a project Dockerfile.

Options:
  --repo <owner/repo>        Repository name used for the image slug (required)
  --context <dir>            Docker build context directory (default: current directory)
  --dockerfile <rel>         Relative path to Dockerfile inside context (default: .hatchery/Dockerfile)
  --harness-dir <dir>        Hatchery guest harness directory (default: /var/lib/hatchery-firecracker/harness)
  --images-dir <dir>         Cached ext4 image directory (default: /var/lib/hatchery-firecracker/images)
  --ca-bundle <path>         Host CA bundle path (default: /etc/ssl/certs/ca-certificates.crt)
  --dns-server <ip>          Guest DNS resolver IP (default: 10.200.0.1)
  --docker-builder <name>    Optional Buildx builder for isolated builds (default: $HATCHERY_DOCKER_BUILDER)
  --build-arg <KEY=VALUE>    Docker build argument (repeatable)
USAGE
    exit 1
}

context_dir="$(pwd)"
dockerfile=".hatchery/Dockerfile"
repo=""
harness_dir="${HATCHERY_HARNESS_DIR:-/var/lib/hatchery-firecracker/harness}"
images_dir="${HATCHERY_IMAGES_DIR:-/var/lib/hatchery-firecracker/images}"
ca_bundle="${HATCHERY_CA_BUNDLE:-/etc/ssl/certs/ca-certificates.crt}"
dns_server="${HATCHERY_DNS_SERVER:-10.200.0.1}"
docker_builder="${HATCHERY_DOCKER_BUILDER:-}"
build_args=()

while [[ $# -gt 0 ]]; do
    case "$1" in
        --context)
            [[ $# -ge 2 ]] || usage
            context_dir="$2"
            shift 2
            ;;
        --dockerfile)
            [[ $# -ge 2 ]] || usage
            dockerfile="$2"
            shift 2
            ;;
        --repo)
            [[ $# -ge 2 ]] || usage
            repo="$2"
            shift 2
            ;;
        --harness-dir)
            [[ $# -ge 2 ]] || usage
            harness_dir="$2"
            shift 2
            ;;
        --images-dir)
            [[ $# -ge 2 ]] || usage
            images_dir="$2"
            shift 2
            ;;
        --ca-bundle)
            [[ $# -ge 2 ]] || usage
            ca_bundle="$2"
            shift 2
            ;;
        --dns-server)
            [[ $# -ge 2 ]] || usage
            dns_server="$2"
            shift 2
            ;;
        --docker-builder)
            [[ $# -ge 2 ]] || usage
            docker_builder="$2"
            shift 2
            ;;
        --build-arg)
            [[ $# -ge 2 ]] || usage
            build_args+=(--build-arg "$2")
            shift 2
            ;;
        -h|--help)
            usage
            ;;
        *)
            echo "unknown option: $1" >&2
            usage
            ;;
    esac
done

if [[ -z "$repo" ]]; then
    echo "--repo is required" >&2
    usage
fi

context_dir="$(cd "$context_dir" && pwd)"

cmd_args=(
    --build-image
    --context "$context_dir"
    --dockerfile "$dockerfile"
    --repo "$repo"
    --harness-dir "$harness_dir"
    --images-dir "$images_dir"
    --ca-bundle "$ca_bundle"
    --dns-server "$dns_server"
)
if [[ -n "$docker_builder" ]]; then
    cmd_args+=(--docker-builder "$docker_builder")
fi
if [[ ${#build_args[@]} -gt 0 ]]; then
    cmd_args+=("${build_args[@]}")
fi

runner_bin="${HATCHERY_RUNNER_BIN:-/usr/local/libexec/hatchery/hatchery-runner}"
if [[ -x "$runner_bin" ]]; then
    exec "$runner_bin" "${cmd_args[@]}"
fi

cd "$repo_root"
exec go run ./cmd/hatchery-runner "${cmd_args[@]}"
