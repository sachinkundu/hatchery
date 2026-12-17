# simpool — Cross-Process iOS Simulator Lease Pool (`hatchery-sim`)

## Architecture & Invariants
- `simctl.go`: `Simctl` interface, `ExecSimctl` (`xcrun simctl`), JSON parsing, and idempotent `EnsurePool` provisioning (`Hatchery-iPhone-0..N-1`) serialized by `provision.lock`.
- `pool.go`: `Config`, `Lease`, `Acquire`, `Status`, `ShutdownUnlockedPoolSimulators`, and `LeaseEnv` backed by OS kernel `syscall.Flock` locks in `/tmp/hatchery-ios-sim-pool/slot-<N>.lock`.
- `cli.go`: `RunCLI` multicall entry point (`hatchery-sim` / `hatchery-macos sim`) supporting `init`, `status`, `run`, and `sh`.
- All `xcrun simctl` calls stay behind the `Simctl` interface so `pool_test.go` runs hermetically with `-race` on both Linux and macOS.
- Re-entrant leases (`HATCHERY_IOS_SIM_LEASE_ACTIVE=1` + `HATCHERY_IOS_SIM_UDID`) reuse the inherited simulator without acquiring a second slot.
- Timeout/cancellation cleanup (`ShutdownUnlockedPoolSimulators`) only shuts down pool simulators whose `flock` is currently unheld, never killing another process's leased simulator.
