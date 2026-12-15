# hatchery-guest — Firecracker VM Guest Init Supervisor

Runs as `/init` inside each Firecracker microVM to configure networking, load systemd-style credentials, execute sandboxed commands, and stream bounded output.

## Contents
- main.go / main_other.go / env.go / network.go / output.go / secrets.go
