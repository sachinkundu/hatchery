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
mkdir -p "$stage/root"/{bin,dev,etc/ssl/certs,proc,work}
install -m 0755 "${HATCHERY_BUSYBOX:-/bin/busybox}" "$stage/root/bin/busybox"
"$stage/root/bin/busybox" --list | while read -r applet; do
    [[ "$applet" == busybox ]] || ln -s busybox "$stage/root/bin/$applet"
done
install -m 0644 "${HATCHERY_CA_BUNDLE:-/etc/ssl/certs/ca-certificates.crt}" \
    "$stage/root/etc/ssl/certs/ca-certificates.crt"
printf 'nameserver %s\n' "${HATCHERY_DNS_SERVER:-10.200.0.1}" > "$stage/root/etc/resolv.conf"
printf '127.0.0.1 localhost\n' > "$stage/root/etc/hosts"
printf 'hosts: files dns\n' > "$stage/root/etc/nsswitch.conf"
chmod 0644 "$stage/root/etc/resolv.conf" "$stage/root/etc/hosts" "$stage/root/etc/nsswitch.conf"
go_root=$(go env GOROOT)
cp -a "$go_root" "$stage/root/go"
chmod 0755 "$stage/root" "$stage/root/go"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$stage/root/init" ./cmd/hatchery-guest
truncate -s 768M "$stage/rootfs.ext4"
mkfs.ext4 -q -F -d "$stage/root" "$stage/rootfs.ext4"
mv --no-clobber "$stage/rootfs.ext4" "$image"
