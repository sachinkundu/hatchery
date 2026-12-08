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
root="$stage/root"
mkdir -p "$root"/{bin,dev,etc/ssl/certs,proc,run,tmp,usr/bin,usr/lib/git-core,usr/share/git-core,work}

copy_file_to_root() {
    local src="$1"
    local dst="${root}${src}"
    if [[ -e "$dst" ]]; then
        return
    fi
    mkdir -p "$(dirname "$dst")"
    cp -L --preserve=mode "$src" "$dst"
}

copy_elf_deps() {
    local bin="$1"
    local deps
    deps=$(ldd "$bin" 2>/dev/null || true)
    while IFS= read -r line; do
        local path=""
        if [[ "$line" == *"=>"* ]]; then
            path=$(awk '{print $3}' <<<"$line")
        else
            path=$(awk '{print $1}' <<<"$line")
        fi
        if [[ "$path" == /* && -e "$path" ]]; then
            copy_file_to_root "$path"
        fi
    done <<<"$deps"
}

install_agy() {
    local dst="$root/usr/bin/agy"
    if [[ -n "${HATCHERY_AGY:-}" ]]; then
        install -m 0755 "$HATCHERY_AGY" "$dst"
        copy_elf_deps "$HATCHERY_AGY"
        return
    fi

    local manifest_url="${HATCHERY_AGY_MANIFEST:-https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_amd64_musl.json}"
    local manifest
    manifest=$(curl -fsSL "$manifest_url")
    local url sha512
    url=$(sed -n 's/.*"url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' <<<"$manifest" | head -n 1)
    sha512=$(sed -n 's/.*"sha512"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' <<<"$manifest" | head -n 1)
    if [[ -z "$url" || -z "$sha512" ]]; then
        echo "failed to parse agy CLI manifest from $manifest_url" >&2
        exit 1
    fi

    local archive="$stage/agy.tar.gz"
    curl -fsSL -o "$archive" "$url"
    printf '%s  %s\n' "$sha512" "$archive" | sha512sum -c - >/dev/null
    mkdir -p "$stage/agy-unpack"
    tar -xzf "$archive" -C "$stage/agy-unpack"
    local bin
    bin=$(find "$stage/agy-unpack" -maxdepth 2 -type f \( -name antigravity -o -name agy \) | head -n 1)
    if [[ -z "$bin" ]]; then
        echo "agy binary not found in downloaded archive" >&2
        exit 1
    fi
    install -m 0755 "$bin" "$dst"
}

install -m 0755 "${HATCHERY_BUSYBOX:-/bin/busybox}" "$root/bin/busybox"
"$root/bin/busybox" --list | while read -r applet; do
    [[ "$applet" == busybox ]] || ln -s busybox "$root/bin/$applet"
done

install -m 0644 "${HATCHERY_CA_BUNDLE:-/etc/ssl/certs/ca-certificates.crt}" \
    "$root/etc/ssl/certs/ca-certificates.crt"
printf 'nameserver %s\n' "${HATCHERY_DNS_SERVER:-10.200.0.1}" > "$root/etc/resolv.conf"
printf '127.0.0.1 localhost\n' > "$root/etc/hosts"
printf 'hosts: files dns\n' > "$root/etc/nsswitch.conf"
printf 'root:x:0:0:root:/root:/bin/sh\nhatchery:x:1000:1000:hatchery:/work/.hatchery:/bin/sh\n' > "$root/etc/passwd"
printf 'root:x:0:\nhatchery:x:1000:\n' > "$root/etc/group"
chmod 0644 "$root/etc/resolv.conf" "$root/etc/hosts" "$root/etc/nsswitch.conf" "$root/etc/passwd" "$root/etc/group"

# Install git and its HTTPS remote helpers along with required shared libraries.
git_bin="${HATCHERY_GIT:-/usr/bin/git}"
git_core="${HATCHERY_GIT_CORE:-/usr/lib/git-core}"
install -m 0755 "$git_bin" "$root/usr/bin/git"
copy_elf_deps "$git_bin"
if [[ -x "$git_core/git-remote-http" ]]; then
    install -m 0755 "$git_core/git-remote-http" "$root/usr/lib/git-core/git-remote-http"
    ln -sf git-remote-http "$root/usr/lib/git-core/git-remote-https"
    copy_elf_deps "$git_core/git-remote-http"
fi
if [[ -x "$git_core/git-http-fetch" ]]; then
    install -m 0755 "$git_core/git-http-fetch" "$root/usr/lib/git-core/git-http-fetch"
    copy_elf_deps "$git_core/git-http-fetch"
fi
if [[ -d /usr/share/git-core/templates ]]; then
    cp -a /usr/share/git-core/templates "$root/usr/share/git-core/templates"
fi
for nss_lib in /usr/lib/x86_64-linux-gnu/libnss_files.so.2 /usr/lib/x86_64-linux-gnu/libnss_dns.so.2 /usr/lib/x86_64-linux-gnu/libresolv.so.2; do
    if [[ -e "$nss_lib" ]]; then
        copy_file_to_root "$nss_lib"
    fi
done

install_openspec() {
    local dst="$root/usr/bin/openspec"
    if [[ -n "${HATCHERY_OPENSPEC:-}" ]]; then
        install -m 0755 "$HATCHERY_OPENSPEC" "$dst"
    else
        local installer_url="${HATCHERY_OPENSPEC_INSTALLER:-https://raw.githubusercontent.com/Fission-AI/OpenSpec/main/scripts/binary/install.sh}"
        curl -fsSL -o "$stage/install-openspec.sh" "$installer_url"
        OPENSPEC_INSTALL_DIR="$root/usr/bin" sh "$stage/install-openspec.sh"
    fi
    copy_elf_deps "$dst"
    for cpp_lib in /usr/lib/x86_64-linux-gnu/libstdc++.so.6 /usr/lib/x86_64-linux-gnu/libgcc_s.so.1; do
        if [[ -e "$cpp_lib" ]]; then
            copy_file_to_root "$cpp_lib"
        fi
    done

    local seed_home="$stage/openspec-home"
    local seed_proj="$stage/openspec-seed"
    mkdir -p "$seed_home/.config/openspec" "$seed_proj" "$root/usr/share/hatchery/openspec-skills"
    cat > "$seed_home/.config/openspec/config.json" <<'JSON'
{
  "featureFlags": {},
  "profile": "custom",
  "delivery": "skills",
  "workflows": [
    "propose",
    "explore",
    "new",
    "continue",
    "ff",
    "apply",
    "verify",
    "sync",
    "archive",
    "bulk-archive",
    "update"
  ],
  "telemetry": { "enabled": false }
}
JSON
    XDG_CONFIG_HOME="$seed_home/.config" HOME="$seed_home" OPENSPEC_TELEMETRY=0 OPENSPEC_NO_COMPLETIONS=1 OPENSPEC_NO_UPDATE_CHECK=1 NO_COLOR=1 \
        "$dst" init "$seed_proj" --tools agents --profile custom --force >/dev/null
    for skills_src in "$seed_home/.agents/skills" "$seed_proj/.agents/skills"; do
        if [[ -d "$skills_src" ]]; then
            cp -a "$skills_src/." "$root/usr/share/hatchery/openspec-skills/"
        fi
    done
}

# Install bash (required by agy CLI's shell tool) and its shared libraries.
bash_bin="${HATCHERY_BASH:-/bin/bash}"
install -m 0755 "$bash_bin" "$root/bin/bash"
copy_elf_deps "$bash_bin"

# Install agy CLI (static musl build by default, or HATCHERY_AGY override).
install_agy

# Install OpenSpec CLI standalone binary and pre-generated agent skills.
install_openspec

go_root=$(go env GOROOT)
cp -a "$go_root" "$root/go"
chmod 0755 "$root" "$root/go"
chmod 1777 "$root/tmp"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$root/usr/bin/termshot" ./cmd/hatchery-termshot
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$root/init" ./cmd/hatchery-guest
truncate -s "${HATCHERY_ROOTFS_SIZE:-1536M}" "$stage/rootfs.ext4"
mkfs.ext4 -q -F -d "$root" "$stage/rootfs.ext4"
mv --no-clobber "$stage/rootfs.ext4" "$image"
