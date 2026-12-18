# Dedicated Firecracker planning rootfs image for iOS Mobbin UI/UX mockup rendering.
# Built and pinned as a hard-link alias (never a symlink) via:
#   deploy/build-project-rootfs.sh \
#     --repo hatchery/ios-planning \
#     --context . \
#     --dockerfile deploy/ios-planning.Dockerfile \
#     --alias ios-planning.ext4
FROM debian:bookworm-slim

RUN DEBIAN_FRONTEND=noninteractive apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        ca-certificates \
        chromium \
        ffmpeg \
        file \
        fonts-inter \
        fonts-jetbrains-mono \
        fonts-noto-color-emoji \
        git \
        jq \
        python3 \
        ripgrep \
        webp \
    && fc-cache -f \
    && rm -rf /var/lib/apt/lists/*

ENV CHROMIUM_FLAGS="--no-sandbox --disable-gpu --disable-dev-shm-usage"
