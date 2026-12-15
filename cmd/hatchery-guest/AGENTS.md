# hatchery-guest — Firecracker VM Guest Init Supervisor

## Purpose
Runs as `/init` inside each Firecracker microVM to configure networking, load systemd-style credentials, execute sandboxed commands, and stream bounded output.

## Key Files & Symbols
- main.go / main_other.go / env.go / network.go / output.go / secrets.go

## Boundaries & Invariants
- Built statically with `CGO_ENABLED=0 GOOS=linux GOARCH=amd64` into guest rootfs images.
