# maccloud — On-Demand Cloud macOS Failover

## Purpose
Implements the `MacHostProvider` abstraction, NoMac cloud provider, ephemeral Tailscale bootstrapper, and Hatchet queue-driven autoscaler for iOS/macOS failover.

## Key Files & Symbols
- provider.go / nomac.go / bootstrap.go / scaler.go

## Boundaries & Invariants
- Keep secrets out of argv during cloud host bootstrap; stops idle cloud hosts after `5m`.
