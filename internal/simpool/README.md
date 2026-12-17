# internal/simpool

`internal/simpool` implements the host-wide iOS Simulator lease pool (`hatchery-sim` / `hatchery-macos sim`), allowing Hatchery Prod/Staging workers, Forgejo macOS CI runners, NoMac cloud workers, and local developer commands to share a pool of `N` (default `2`) iOS Simulators safely via OS kernel `flock` locks.
