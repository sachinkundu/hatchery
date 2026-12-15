# hatchery-termshot — Terminal Screenshot CLI

## Purpose
Thin CLI wrapper around `internal/termshot` bundled into Firecracker guest rootfs images as `/usr/bin/termshot`.

## Key Files & Symbols
- main.go

## Boundaries & Invariants
- Built statically with `CGO_ENABLED=0 GOOS=linux GOARCH=amd64`.
