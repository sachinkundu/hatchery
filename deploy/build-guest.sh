#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
image=$(realpath -m "${1:?usage: deploy/build-guest.sh /path/to/new-rootfs.ext4}")
if [[ -e "$image" ]]; then
    echo "image already exists: $image" >&2
    exit 1
fi

stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
mkdir -p "$stage/root"/{bin,dev,proc,work}
install -m 0755 "${HATCHERY_BUSYBOX:-/bin/busybox}" "$stage/root/bin/busybox"
"$stage/root/bin/busybox" --list | while read -r applet; do
    [[ "$applet" == busybox ]] || ln -s busybox "$stage/root/bin/$applet"
done
go_root=$(go env GOROOT)
cp -a "$go_root" "$stage/root/go"
chmod 0755 "$stage/root" "$stage/root/go"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$stage/root/init" ./cmd/hatchery-guest
truncate -s 768M "$stage/rootfs.ext4"
mkfs.ext4 -q -F -d "$stage/root" "$stage/rootfs.ext4"
mv --no-clobber "$stage/rootfs.ext4" "$image"
