# rootfs — Per-Project Firecracker Rootfs Builder

## Purpose
Builds and caches per-project ext4 Firecracker rootfs images from `.hatchery/Dockerfile` overlays layered with the 5-binary Hatchery guest harness.

## Key Files & Symbols
- builder.go / cache.go / dockerfile.go / overlay.go / tar.go

## Boundaries & Invariants
- Validates Dockerfile paths and image names strictly before invoking container/ext4 builds.
