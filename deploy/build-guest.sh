#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

usage() {
    echo "usage: deploy/build-guest.sh [--export-harness /path/to/harness-dir] [/path/to/new-rootfs.ext4]" >&2
    exit 1
}

harness_dir="${HATCHERY_EXPORT_HARNESS_DIR:-}"
image=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --export-harness)
            [[ $# -ge 2 ]] || usage
            harness_dir="$2"
            shift 2
            ;;
        --export-harness=*)
            harness_dir="${1#*=}"
            shift
            ;;
        -h|--help)
            usage
            ;;
        -*)
            echo "unknown option: $1" >&2
            usage
            ;;
        *)
            [[ -z "$image" ]] || usage
            image="$1"
            shift
            ;;
    esac
done

if [[ -z "$image" && -z "$harness_dir" ]]; then
    usage
fi
if [[ -n "$image" ]]; then
    image=$(realpath -m "$image")
    if [[ -e "$image" ]]; then
        echo "image already exists: $image" >&2
        exit 1
    fi
fi
if [[ -n "$harness_dir" ]]; then
    harness_dir=$(realpath -m "$harness_dir")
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

install_opencode() {
    local dst="$root/usr/bin/opencode"
    if [[ -n "${HATCHERY_OPENCODE:-}" ]]; then
        install -m 0755 "$HATCHERY_OPENCODE" "$dst"
        if [[ -n "$image" ]]; then
            copy_elf_deps "$HATCHERY_OPENCODE"
        fi
        return
    fi

    local meta_url="${HATCHERY_OPENCODE_METADATA_URL:-https://opencode.ai/update/api/latest/cli/npm}"
    local meta
    meta=$(curl -fsSL "$meta_url")
    local version pkg package_scope
    version=$(sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' <<<"$meta" | head -n 1)
    pkg=$(sed -n 's/.*"package"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' <<<"$meta" | head -n 1)
    if [[ -z "$version" ]]; then
        echo "failed to parse opencode CLI version from $meta_url" >&2
        exit 1
    fi
    if [[ "$pkg" == @*/* ]]; then
        package_scope="${pkg%%/*}"
    else
        package_scope="@opencode"
    fi

    local target="linux-x64"
    if [[ -r /proc/cpuinfo ]] && ! grep -qw avx2 /proc/cpuinfo; then
        target="linux-x64-baseline"
    fi

    local registry="${HATCHERY_NPM_REGISTRY:-https://registry.npmjs.org}"
    local archive="$stage/opencode.tgz"
    local primary_url="${registry}/${package_scope}/cli-${target}/-/cli-${target}-${version}.tgz"
    local fallback_url="${registry}/@opencode-ai/cli-${target}/-/cli-${target}-${version}.tgz"
    if ! curl -fsSL -o "$archive" "$primary_url"; then
        curl -fsSL -o "$archive" "$fallback_url"
    fi

    mkdir -p "$stage/opencode-unpack"
    tar -xzf "$archive" -C "$stage/opencode-unpack" package/bin/opencode
    local bin="$stage/opencode-unpack/package/bin/opencode"
    if [[ ! -f "$bin" ]]; then
        echo "opencode binary not found in downloaded archive" >&2
        exit 1
    fi
    install -m 0755 "$bin" "$dst"
    if [[ -n "$image" ]]; then
        copy_elf_deps "$dst"
    fi
    "$dst" --version >/dev/null
}

install -m 0755 "${HATCHERY_BUSYBOX:-/bin/busybox}" "$root/bin/busybox"
if [[ -n "$image" ]]; then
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

    # Install bash (required by agy CLI's shell tool) and its shared libraries.
    bash_bin="${HATCHERY_BASH:-/bin/bash}"
    install -m 0755 "$bash_bin" "$root/bin/bash"
    copy_elf_deps "$bash_bin"

    # Install file(1) and its compiled magic database for asset/binary inspection.
    file_bin="${HATCHERY_FILE:-/usr/bin/file}"
    if [[ ! -x "$file_bin" ]]; then
        echo "file binary not found: $file_bin" >&2
        exit 1
    fi
    install -m 0755 "$file_bin" "$root/usr/bin/file"
    copy_elf_deps "$file_bin"
    magic_src=""
    for candidate in /usr/lib/file/magic.mgc /usr/share/misc/magic.mgc /usr/share/file/magic.mgc; do
        if [[ -f "$candidate" ]]; then
            magic_src="$candidate"
            break
        fi
    done
    if [[ -z "$magic_src" ]]; then
        echo "magic.mgc database not found for file(1)" >&2
        exit 1
    fi
    mkdir -p "$root/usr/lib/file" "$root/usr/share/file" "$root/usr/share/misc"
    cp -L --preserve=mode "$magic_src" "$root/usr/lib/file/magic.mgc"
    ln -sf ../../lib/file/magic.mgc "$root/usr/share/file/magic.mgc"
    ln -sf ../../lib/file/magic.mgc "$root/usr/share/misc/magic.mgc"

    # Install python3 and its standard library for JSON/script inspection.
    python_bin="${HATCHERY_PYTHON3:-/usr/bin/python3}"
    if [[ ! -x "$python_bin" ]]; then
        echo "python3 binary not found: $python_bin" >&2
        exit 1
    fi
    python_real=$(readlink -f "$python_bin")
    python_name=$(basename "$python_real")
    install -m 0755 "$python_real" "$root/usr/bin/$python_name"
    if [[ "$python_name" != "python3" ]]; then
        ln -sf "$python_name" "$root/usr/bin/python3"
    fi
    copy_elf_deps "$python_real"
    python_stdlib=$("$python_real" -c 'import sysconfig; print(sysconfig.get_path("stdlib"))')
    if [[ -z "$python_stdlib" || ! -d "$python_stdlib" ]]; then
        echo "python3 stdlib directory not found: $python_stdlib" >&2
        exit 1
    fi
    mkdir -p "$root$(dirname "$python_stdlib")"
    cp -a "$python_stdlib" "$root$python_stdlib"
    if [[ -d "$python_stdlib/lib-dynload" ]]; then
        for dynlib in "$python_stdlib"/lib-dynload/*.so; do
            [[ -f "$dynlib" ]] || continue
            copy_elf_deps "$dynlib"
        done
    fi
fi

install_openspec() {
    local dst="$root/usr/bin/openspec"
    if [[ -n "${HATCHERY_OPENSPEC:-}" ]]; then
        install -m 0755 "$HATCHERY_OPENSPEC" "$dst"
    else
        local installer_url="${HATCHERY_OPENSPEC_INSTALLER:-https://raw.githubusercontent.com/Fission-AI/OpenSpec/main/scripts/binary/install.sh}"
        curl -fsSL -o "$stage/install-openspec.sh" "$installer_url"
        OPENSPEC_INSTALL_DIR="$root/usr/bin" sh "$stage/install-openspec.sh"
    fi
    if [[ -n "$image" ]]; then
        copy_elf_deps "$dst"
        for cpp_lib in /usr/lib/x86_64-linux-gnu/libstdc++.so.6 /usr/lib/x86_64-linux-gnu/libgcc_s.so.1; do
            if [[ -e "$cpp_lib" ]]; then
                copy_file_to_root "$cpp_lib"
            fi
        done
    fi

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

install_mobbin_plugin() {
    local dst="$root/usr/share/hatchery/mobbin-plugin"
    local src_dir=""
    if [[ -n "${HATCHERY_MOBBIN_PLUGIN_DIR:-}" ]]; then
        if [[ ! -d "$HATCHERY_MOBBIN_PLUGIN_DIR" ]]; then
            echo "HATCHERY_MOBBIN_PLUGIN_DIR does not exist: $HATCHERY_MOBBIN_PLUGIN_DIR" >&2
            exit 1
        fi
        src_dir="$HATCHERY_MOBBIN_PLUGIN_DIR"
    else
        local commit="29833bd81a9d40dc35b95f5a591b4561787f040a"
        local url="https://github.com/mobbin/skills/archive/${commit}.tar.gz"
        local expected_sha256="499a75845b61a779acd884aeb170719afd9ebc6f1c256969f265c6fba939bd3a"
        local archive="$stage/mobbin-skills.tar.gz"
        curl -fsSL -o "$archive" "$url"
        if command -v sha256sum >/dev/null 2>&1; then
            printf '%s  %s\n' "$expected_sha256" "$archive" | sha256sum -c - >/dev/null
        else
            printf '%s  %s\n' "$expected_sha256" "$archive" | shasum -a 256 -c - >/dev/null
        fi
        mkdir -p "$stage/mobbin-unpack"
        tar -xzf "$archive" -C "$stage/mobbin-unpack"
        src_dir="$stage/mobbin-unpack/skills-${commit}"
        if [[ ! -d "$src_dir" ]]; then
            echo "expected unpacked directory not found: $src_dir" >&2
            exit 1
        fi
    fi

    for required_file in plugin.json mcp_config.json; do
        if [[ ! -f "$src_dir/$required_file" ]]; then
            echo "mobbin plugin source missing $required_file: $src_dir" >&2
            exit 1
        fi
    done

    rm -rf -- "$dst"
    mkdir -p "$dst/skills"
    install -m 0644 "$src_dir/plugin.json" "$dst/plugin.json"
    install -m 0644 "$src_dir/mcp_config.json" "$dst/mcp_config.json"
    for skill in best-practices search redesign-screen plain-writing; do
        if [[ ! -d "$src_dir/skills/$skill" ]]; then
            echo "mobbin plugin source missing skill directory skills/$skill: $src_dir" >&2
            exit 1
        fi
        cp -a "$src_dir/skills/$skill" "$dst/skills/$skill"
    done
    find "$dst" -type d -exec chmod 0755 {} +
    find "$dst" -type f -exec chmod 0644 {} +
}

verify_sha256() {
    local label="$1"
    local expected="$2"
    local file="$3"
    local url="$4"
    local skip_flag="$5"
    local skip_var="$6"
    local sha_var="$7"
    if [[ "$skip_flag" == "1" ]]; then
        echo "WARNING: skipping ${label} SHA-256 verification (${skip_var}=1)" >&2
        return 0
    fi
    local verify_ok=0
    if command -v sha256sum >/dev/null 2>&1; then
        if printf '%s  %s\n' "$expected" "$file" | sha256sum -c - >/dev/null; then
            verify_ok=1
        fi
    else
        if printf '%s  %s\n' "$expected" "$file" | shasum -a 256 -c - >/dev/null; then
            verify_ok=1
        fi
    fi
    if [[ "$verify_ok" -ne 1 ]]; then
        echo "${label} SHA-256 verification failed for $url (expected $expected; update ${sha_var} when overriding version or URL)" >&2
        exit 1
    fi
}

install_shellcheck() {
    local dst="$root/usr/bin/shellcheck"
    if [[ -n "${HATCHERY_SHELLCHECK:-}" ]]; then
        install -m 0755 "$HATCHERY_SHELLCHECK" "$dst"
        if [[ -n "$image" ]]; then
            copy_elf_deps "$HATCHERY_SHELLCHECK"
        fi
        return
    fi

    local version="${HATCHERY_SHELLCHECK_VERSION:-v0.10.0}"
    local url="${HATCHERY_SHELLCHECK_URL:-https://github.com/koalaman/shellcheck/releases/download/${version}/shellcheck-${version}.linux.x86_64.tar.xz}"
    local expected_sha256="${HATCHERY_SHELLCHECK_SHA256:-6c881ab0698e4e6ea235245f22832860544f17ba386442fe7e9d629f8cbedf87}"
    local archive="$stage/shellcheck.tar.xz"
    curl -fsSL --proto '=https' --tlsv1.2 -o "$archive" "$url"
    verify_sha256 "shellcheck" "$expected_sha256" "$archive" "$url" "${HATCHERY_SHELLCHECK_INSECURE_SKIP_SHA256:-0}" "HATCHERY_SHELLCHECK_INSECURE_SKIP_SHA256" "HATCHERY_SHELLCHECK_SHA256"
    mkdir -p "$stage/shellcheck-unpack"
    tar -xJf "$archive" -C "$stage/shellcheck-unpack"
    local bin="$stage/shellcheck-unpack/shellcheck-${version}/shellcheck"
    if [[ ! -f "$bin" ]]; then
        bin=$(find "$stage/shellcheck-unpack" -maxdepth 2 -type f -name shellcheck | head -n 1)
    fi
    if [[ -z "$bin" || ! -f "$bin" ]]; then
        echo "shellcheck binary not found in downloaded archive" >&2
        exit 1
    fi
    install -m 0755 "$bin" "$dst"
}

install_ripgrep() {
    local dst="$root/usr/bin/rg"
    if [[ -n "${HATCHERY_RG:-}" ]]; then
        install -m 0755 "$HATCHERY_RG" "$dst"
        if [[ -n "$image" ]]; then
            copy_elf_deps "$HATCHERY_RG"
        fi
        return
    fi

    local version="${HATCHERY_RG_VERSION:-16.0.0}"
    local url="${HATCHERY_RG_URL:-https://github.com/BurntSushi/ripgrep/releases/download/${version}/ripgrep-${version}-x86_64-unknown-linux-musl.tar.gz}"
    local expected_sha256="${HATCHERY_RG_SHA256:-54268ab4643c00a290a29b0086066d64b3f56236dd805ec64629a86f9bd29fd0}"
    local archive="$stage/ripgrep.tar.gz"
    curl -fsSL --proto '=https' --tlsv1.2 -o "$archive" "$url"
    verify_sha256 "ripgrep" "$expected_sha256" "$archive" "$url" "${HATCHERY_RG_INSECURE_SKIP_SHA256:-0}" "HATCHERY_RG_INSECURE_SKIP_SHA256" "HATCHERY_RG_SHA256"
    mkdir -p "$stage/ripgrep-unpack"
    tar -xzf "$archive" -C "$stage/ripgrep-unpack"
    local bin="$stage/ripgrep-unpack/ripgrep-${version}-x86_64-unknown-linux-musl/rg"
    if [[ ! -f "$bin" ]]; then
        bin=$(find "$stage/ripgrep-unpack" -maxdepth 2 -type f -name rg | head -n 1)
    fi
    if [[ -z "$bin" || ! -f "$bin" ]]; then
        echo "rg binary not found in downloaded archive" >&2
        exit 1
    fi
    install -m 0755 "$bin" "$dst"
}

install_jq() {
    local dst="$root/usr/bin/jq"
    if [[ -n "${HATCHERY_JQ:-}" ]]; then
        install -m 0755 "$HATCHERY_JQ" "$dst"
        if [[ -n "$image" ]]; then
            copy_elf_deps "$HATCHERY_JQ"
        fi
        return
    fi

    local version="${HATCHERY_JQ_VERSION:-jq-1.8.2}"
    local url="${HATCHERY_JQ_URL:-https://github.com/jqlang/jq/releases/download/${version}/jq-linux-amd64}"
    local expected_sha256="${HATCHERY_JQ_SHA256:-b1c22172dd303f3be49e935aa56aa48a8b7a46e0bc838b4997d3bb451495870f}"
    local bin="$stage/jq-linux-amd64"
    curl -fsSL --proto '=https' --tlsv1.2 -o "$bin" "$url"
    verify_sha256 "jq" "$expected_sha256" "$bin" "$url" "${HATCHERY_JQ_INSECURE_SKIP_SHA256:-0}" "HATCHERY_JQ_INSECURE_SKIP_SHA256" "HATCHERY_JQ_SHA256"
    install -m 0755 "$bin" "$dst"
}

install_codegraph() {
    local dst="$root/usr/share/hatchery/codegraph"
    local src_dir=""
    if [[ -n "${HATCHERY_CODEGRAPH_DIR:-}" ]]; then
        if [[ ! -d "$HATCHERY_CODEGRAPH_DIR" ]]; then
            echo "HATCHERY_CODEGRAPH_DIR does not exist: $HATCHERY_CODEGRAPH_DIR" >&2
            exit 1
        fi
        src_dir="$HATCHERY_CODEGRAPH_DIR"
    else
        local version="${HATCHERY_CODEGRAPH_VERSION:-v1.6.7}"
        local url="${HATCHERY_CODEGRAPH_URL:-https://github.com/colbymchenry/codegraph/releases/download/${version}/codegraph-linux-x64.tar.gz}"
        local expected_sha256="${HATCHERY_CODEGRAPH_SHA256:-55910bef8053997c5ffd0224e87d6543a498f0ad7ac320458fb33df662217a16}"
        local archive="$stage/codegraph.tar.gz"
        curl -fsSL --proto '=https' --tlsv1.2 -o "$archive" "$url"
        verify_sha256 "codegraph" "$expected_sha256" "$archive" "$url" "${HATCHERY_CODEGRAPH_INSECURE_SKIP_SHA256:-0}" "HATCHERY_CODEGRAPH_INSECURE_SKIP_SHA256" "HATCHERY_CODEGRAPH_SHA256"
        mkdir -p "$stage/codegraph-unpack"
        tar -xzf "$archive" -C "$stage/codegraph-unpack"
        src_dir="$stage/codegraph-unpack/codegraph-linux-x64"
        if [[ ! -d "$src_dir" ]]; then
            local bin_found
            bin_found=$(find "$stage/codegraph-unpack" -maxdepth 3 -type f -path '*/bin/codegraph' | head -n 1)
            if [[ -n "$bin_found" ]]; then
                src_dir=$(dirname "$(dirname "$bin_found")")
            fi
        fi
    fi
    if [[ ! -f "$src_dir/bin/codegraph" ]]; then
        echo "codegraph bundle missing bin/codegraph: $src_dir" >&2
        exit 1
    fi
    rm -rf -- "$dst"
    mkdir -p "$dst"
    cp -a "$src_dir/." "$dst/"
    chmod 0755 "$dst/bin/codegraph"
    if [[ -f "$dst/node" ]]; then
        chmod 0755 "$dst/node"
    fi
    ln -sf ../share/hatchery/codegraph/bin/codegraph "$root/usr/bin/codegraph"
    if [[ -n "$image" ]]; then
        if [[ -f "$dst/node" ]]; then
            copy_elf_deps "$dst/node"
        fi
        while IFS= read -r native_addon; do
            [[ -f "$native_addon" ]] || continue
            copy_elf_deps "$native_addon"
        done < <(find "$dst/lib" -maxdepth 4 -type f -name '*.node' 2>/dev/null || true)
    fi
}

export_harness() {
    local dst_dir="$1"
    mkdir -p "$dst_dir"
    chmod 0755 "$dst_dir"

    install -m 0755 "$root/init" "$dst_dir/init.next"
    mv -f "$dst_dir/init.next" "$dst_dir/init"

    install -m 0755 "$root/usr/bin/agy" "$dst_dir/agy.next"
    mv -f "$dst_dir/agy.next" "$dst_dir/agy"

    install -m 0755 "$root/usr/bin/opencode" "$dst_dir/opencode.next"
    mv -f "$dst_dir/opencode.next" "$dst_dir/opencode"

    install -m 0755 "$root/usr/bin/openspec" "$dst_dir/openspec.next"
    mv -f "$dst_dir/openspec.next" "$dst_dir/openspec"

    install -m 0755 "$root/usr/bin/termshot" "$dst_dir/termshot.next"
    mv -f "$dst_dir/termshot.next" "$dst_dir/termshot"

    install -m 0755 "$root/usr/bin/hatchery-mockup" "$dst_dir/hatchery-mockup.next"
    mv -f "$dst_dir/hatchery-mockup.next" "$dst_dir/hatchery-mockup"

    install -m 0755 "$root/usr/bin/shellcheck" "$dst_dir/shellcheck.next"
    mv -f "$dst_dir/shellcheck.next" "$dst_dir/shellcheck"

    install -m 0755 "$root/usr/bin/rg" "$dst_dir/rg.next"
    mv -f "$dst_dir/rg.next" "$dst_dir/rg"

    install -m 0755 "$root/usr/bin/jq" "$dst_dir/jq.next"
    mv -f "$dst_dir/jq.next" "$dst_dir/jq"

    install -m 0755 "$root/bin/busybox" "$dst_dir/busybox.next"
    mv -f "$dst_dir/busybox.next" "$dst_dir/busybox"

    if [[ -d "$root/usr/share/hatchery/openspec-skills" ]]; then
        rm -rf -- "$dst_dir/openspec-skills.next"
        mkdir -p "$dst_dir/openspec-skills.next"
        cp -a "$root/usr/share/hatchery/openspec-skills/." "$dst_dir/openspec-skills.next/"
        find "$dst_dir/openspec-skills.next" -type d -exec chmod 0755 {} +
        find "$dst_dir/openspec-skills.next" -type f -exec chmod 0644 {} +
        rm -rf -- "$dst_dir/openspec-skills"
        mv "$dst_dir/openspec-skills.next" "$dst_dir/openspec-skills"
    fi

    if [[ -d "$root/usr/share/hatchery/mobbin-plugin" ]]; then
        rm -rf -- "$dst_dir/mobbin-plugin.next"
        mkdir -p "$dst_dir/mobbin-plugin.next"
        cp -a "$root/usr/share/hatchery/mobbin-plugin/." "$dst_dir/mobbin-plugin.next/"
        find "$dst_dir/mobbin-plugin.next" -type d -exec chmod 0755 {} +
        find "$dst_dir/mobbin-plugin.next" -type f -exec chmod 0644 {} +
        rm -rf -- "$dst_dir/mobbin-plugin"
        mv "$dst_dir/mobbin-plugin.next" "$dst_dir/mobbin-plugin"
    fi

    if [[ -d "$root/usr/share/hatchery/mockup-kit" ]]; then
        rm -rf -- "$dst_dir/mockup-kit.next"
        mkdir -p "$dst_dir/mockup-kit.next"
        cp -a "$root/usr/share/hatchery/mockup-kit/." "$dst_dir/mockup-kit.next/"
        find "$dst_dir/mockup-kit.next" -type d -exec chmod 0755 {} +
        find "$dst_dir/mockup-kit.next" -type f -exec chmod 0644 {} +
        rm -rf -- "$dst_dir/mockup-kit"
        mv "$dst_dir/mockup-kit.next" "$dst_dir/mockup-kit"
    fi

    if [[ -d "$root/usr/share/hatchery/codegraph" ]]; then
        rm -rf -- "$dst_dir/codegraph.next"
        mkdir -p "$dst_dir/codegraph.next"
        cp -a "$root/usr/share/hatchery/codegraph/." "$dst_dir/codegraph.next/"
        find "$dst_dir/codegraph.next" -type d -exec chmod 0755 {} +
        chmod 0755 "$dst_dir/codegraph.next/bin/codegraph"
        if [[ -f "$dst_dir/codegraph.next/node" ]]; then
            chmod 0755 "$dst_dir/codegraph.next/node"
        fi
        rm -rf -- "$dst_dir/codegraph"
        mv "$dst_dir/codegraph.next" "$dst_dir/codegraph"
    fi
}

# Install agy CLI (static musl build by default, or HATCHERY_AGY override).
install_agy

# Install OpenCode v2 CLI (glibc npm build by default, or HATCHERY_OPENCODE override).
install_opencode

# Install OpenSpec CLI standalone binary and pre-generated agent skills.
install_openspec

# Install pinned Mobbin plugin metadata and skills bundle.
install_mobbin_plugin

# Install static Linux shellcheck, ripgrep (rg), jq, and CodeGraph bundles for guest agents.
install_shellcheck
install_ripgrep
install_jq
install_codegraph

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$root/usr/bin/termshot" ./cmd/hatchery-termshot
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o "$root/usr/bin/hatchery-mockup" ./cmd/hatchery-mockup
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$root/init" ./cmd/hatchery-guest
chmod 0755 "$root/usr/bin/termshot" "$root/usr/bin/hatchery-mockup" "$root/init"

if [[ -d deploy/mockup-kit ]]; then
    mkdir -p "$root/usr/share/hatchery/mockup-kit"
    cp -a deploy/mockup-kit/. "$root/usr/share/hatchery/mockup-kit/"
    find "$root/usr/share/hatchery/mockup-kit" -type d -exec chmod 0755 {} +
    find "$root/usr/share/hatchery/mockup-kit" -type f -exec chmod 0644 {} +
fi

if [[ -n "$harness_dir" ]]; then
    export_harness "$harness_dir"
fi

if [[ -n "$image" ]]; then
    go_root=$(go env GOROOT)
    cp -a "$go_root" "$root/go"
    chmod 0755 "$root" "$root/go"
    chmod 1777 "$root/tmp"
    truncate -s "${HATCHERY_ROOTFS_SIZE:-2048M}" "$stage/rootfs.ext4"
    mkfs.ext4 -q -F -d "$root" "$stage/rootfs.ext4"
    mv --no-clobber "$stage/rootfs.ext4" "$image"
fi
