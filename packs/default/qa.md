## Default Platform Pack — QA Guide (Linux / Firecracker)

- **Live execution over static reading:** Build and exercise the real compiled binaries, CLI commands, HTTP/API handlers, or stateful workflows inside the Linux Firecracker sandbox rather than relying on code reading alone.
- **Deterministic reproduction:** Reproduce every reported defect at least twice via a concrete command or focused test harness, capturing exact commands, expected vs. actual output, and suspected files.
- **Bounded probing:** Keep probe loops, network/process waits, and retries strictly bounded so QA runs fail fast instead of hanging.
- **Cleanup:** Terminate any temporary background servers/processes, delete temporary probe files, and restore a clean Git working tree before finishing.
