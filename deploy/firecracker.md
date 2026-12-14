# Hatchery Firecracker setup on homedesktop

`sandbox-job` runs a command in a fresh workspace or a copy of a saved workspace. The worker uses its systemd dynamic user and the `hatchery-vm` group to reach the runner over `/run/hatchery-runner.sock`. Firecracker runs under its own `hatchery-vmm` account through the jailer. The guests boot a read-only image with Go, BusyBox, `git`, `agy` CLI, `opencode` CLI, `openspec`, `termshot`, and the host CA bundle, and attach to a NAT-isolated TAP interface (`hatchery-tap0`) for controlled outbound internet access. [Firecracker host guide](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md) · [Jailer reference](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md)

## Server defaults

| Setting | Default |
| --- | --- |
| Concurrent VMs | 1 |
| Guest resources | 2 vCPUs, 4 GiB RAM, 8 GiB sparse workspace disk |
| Guest networking | `eth0` (`10.200.0.2/30`) via `hatchery-tap0` (`10.200.0.1/30`), NAT masquerade outbound, DNS via `10.200.0.1:53`, host/LAN/Docker/Tailscale blocked |
| Runner service resources | 2 CPUs, 6 GiB RAM, 256 tasks, zero swap |
| VM lifetime | 24 hours including setup, boot, execution, and export |
| Guest heartbeat | Every 2 seconds, with a 60-second watchdog |
| Logs | First 8 MiB per stream, saved incrementally on the server |
| Workspace transfer | 256 MiB input bundle, 128 MiB compressed output archive, 8 GiB sparse saved workspace disk (legacy 2 GiB saved workspaces remain resumable) |

The guest supervisor sends heartbeats while a command runs, including periods with silent output. It syncs the workspace every 10 seconds and at completion. A worker restart leaves the VM running, and a reassigned Hatchet task reconnects using the same run ID. The runner cleans up the VM and jail after the job finishes or is cancelled. A runner or host restart ends the live process. The runner marks the job interrupted at startup and keeps saved workspace files and logs for recovery.

Hatchet allows up to 48 hours for scheduling and allows time for a running task to wait for the local VM slot. The runner starts its 24-hour clock once it accepts the job. Hatchet receives the job ID, exit status, byte counts, short text previews, and artifact location. The saved logs retain the original bytes, including binary output. Job artifacts stay on homedesktop until an operator removes them (each retained sparse `workspace.ext4` is up to 8 GiB worst-case). The runner rejects new jobs when disk space falls below 12 GiB (leaving ~4 GiB host headroom even if a single 8 GiB workspace fills completely).

## Install

Run these commands over SSH on `homedesktop` from `/opt/hatchery/src` when the runner is idle. The server needs x86-64 Linux with `/dev/kvm`, systemd, Go, curl, e2fsprogs, and a static BusyBox at `/bin/busybox`. To use a different static BusyBox, set `HATCHERY_BUSYBOX` when building the guest. The pinned kernel has virtio block, ext4, and automatic devtmpfs mounting built in. [Firecracker getting started](https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md) · [Firecracker v1.18.0 release](https://github.com/firecracker-microvm/firecracker/releases/tag/v1.18.0)

```bash
set -euo pipefail
cd /opt/hatchery/src
export PATH=/usr/local/go/bin:$PATH
test "$(uname -m)" = x86_64
test -c /dev/kvm

stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
(
  cd "$stage"
  curl -fsSLO https://github.com/firecracker-microvm/firecracker/releases/download/v1.18.0/firecracker-v1.18.0-x86_64.tgz
  curl -fsSLO https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/20261125-454a9e84e707-0/x86_64/vmlinux-6.18.62
  sha256sum -c <<'SUMS'
1ac8eec866dd5eea14efecf6323e22b23eea24054545338a5b34bc5bca6623cd  firecracker-v1.18.0-x86_64.tgz
a05918a04e7e6a62b09d7ba6a5cc5c192c6b6cf3bbc8a7278906dc93bf066ddc  vmlinux-6.18.62
SUMS
  tar -xzf firecracker-v1.18.0-x86_64.tgz
)

go test ./...
go vet ./...
deploy/build-guest.sh "$stage/rootfs.ext4"
truncate -s 8G "$stage/workspace.ext4"
mkfs.ext4 -q -F -m 0 "$stage/workspace.ext4"
CGO_ENABLED=0 go build -trimpath -o "$stage/hatchery-runner" ./cmd/hatchery-runner
go build -trimpath -o "$stage/hatchery" .

getent group hatchery-vm >/dev/null || sudo groupadd --system hatchery-vm
getent passwd hatchery-vmm >/dev/null || sudo useradd --system --user-group \
  --no-create-home --shell /usr/sbin/nologin hatchery-vmm
sudo install -d -m 0755 /usr/local/libexec/hatchery
sudo install -d -m 0700 /var/lib/hatchery-firecracker
sudo install -m 0755 "$stage/release-v1.18.0-x86_64/firecracker-v1.18.0-x86_64" /usr/local/libexec/hatchery/firecracker
sudo install -m 0755 "$stage/release-v1.18.0-x86_64/jailer-v1.18.0-x86_64" /usr/local/libexec/hatchery/jailer
sudo install -m 0755 "$stage/hatchery-runner" /usr/local/libexec/hatchery/hatchery-runner
sudo install -m 0755 deploy/hatchery-net.sh /usr/local/libexec/hatchery/hatchery-net.sh
sudo install -d -m 0755 /etc/systemd/resolved.conf.d
sudo install -m 0644 deploy/hatchery-dns.conf /etc/systemd/resolved.conf.d/hatchery-dns.conf
sudo systemctl restart systemd-resolved
sudo install -m 0444 "$stage/vmlinux-6.18.62" /var/lib/hatchery-firecracker/vmlinux.next
sudo cp --sparse=always "$stage/rootfs.ext4" /var/lib/hatchery-firecracker/rootfs.next
sudo cp --sparse=always "$stage/workspace.ext4" /var/lib/hatchery-firecracker/workspace.next
sudo chmod 0444 /var/lib/hatchery-firecracker/{rootfs.next,workspace.next}
sudo mv -T /var/lib/hatchery-firecracker/vmlinux.next /var/lib/hatchery-firecracker/vmlinux
sudo mv -T /var/lib/hatchery-firecracker/rootfs.next /var/lib/hatchery-firecracker/rootfs.ext4
sudo mv -T /var/lib/hatchery-firecracker/workspace.next /var/lib/hatchery-firecracker/workspace.ext4
sudo install -m 0755 "$stage/hatchery" /opt/hatchery/hatchery.next
sudo mv -T /opt/hatchery/hatchery.next /opt/hatchery/hatchery
sudo install -d -m 0700 /etc/hatchery
for cred in agy-oauth-token melious-api-key forgejo-token; do
  sudo test -f "/etc/hatchery/$cred" || sudo install -m 0600 /dev/null "/etc/hatchery/$cred"
done
sudo install -d -m 0755 /var/lib/hatchery-config
sudo test -f /var/lib/hatchery-config/models.json || sudo install -m 0644 deploy/models.example.json /var/lib/hatchery-config/models.json
sudo install -m 0644 deploy/hatchery{,-net,-runner}.service deploy/hatchery-runner.socket /etc/systemd/system/
sudo systemd-analyze verify /etc/systemd/system/hatchery{,-net,-runner}.service /etc/systemd/system/hatchery-runner.socket
sudo systemctl daemon-reload
sudo systemctl enable --now hatchery-net.service hatchery-runner.socket
sudo systemctl restart hatchery-runner.service hatchery.service
```

### Upgrading an existing 2 GiB workspace template

Hosts provisioned before the 8 GiB workspace change still carry a 2 GiB `/var/lib/hatchery-firecracker/workspace.ext4` template (`hatchery-runner` logs a startup warning if the template is not 8 GiB). Confirm the runner is idle (`GET /status` -> `"busy": false`), rebuild the sparse 8 GiB template, swap it atomically, and restart the runner:

```bash
stage=$(mktemp -d)
truncate -s 8G "$stage/workspace.ext4"
mkfs.ext4 -q -F -m 0 "$stage/workspace.ext4"
sudo cp --sparse=always "$stage/workspace.ext4" /var/lib/hatchery-firecracker/workspace.next
sudo chmod 0444 /var/lib/hatchery-firecracker/workspace.next
sudo mv -T /var/lib/hatchery-firecracker/workspace.next /var/lib/hatchery-firecracker/workspace.ext4
rm -rf "$stage"
sudo systemctl restart hatchery-runner.service
```

Existing saved 2 GiB job workspaces remain valid for `resume_from` and artifact inspection.

## Run a workspace job

Create a tar or gzip-compressed tar archive of the working tree, with the files at the archive root. Stage it on homedesktop with a unique name. The worker resolves that name in the runner's inbox.

```bash
tar -czf issue-42.tar.gz -C /path/to/project .
sudo install -m 0600 issue-42.tar.gz /var/lib/hatchery-firecracker/inbox/
```

In the Hatchet dashboard, trigger `sandbox-job` with the bundle name and the shell command to run in the workspace. Omitting the bundle starts with an empty workspace.

```json
{
  "bundle": "issue-42.tar.gz",
  "command": "set -eu; go test ./...; go build ./..."
}
```

The Hatchet run ID is the sandbox job ID by default. Multi-step workflows (or `sandbox-job` with `stage` and `cycle`) use per-step IDs of the form `<workflow-run-id>-<stage>-<cycle>`, chaining workspaces across steps via `resume_from`. The new VM uses a copy of the saved disk. To rerun a command from scratch, trigger a new Hatchet run. Reattaching to the same job ID returns the existing job.

### Runtime credentials and model selection

`hatchery-runner.service` loads root-only host credentials via systemd `LoadCredential=`:

- `/etc/hatchery/agy-oauth-token` (`0600`, root-only) — injected as `AGY_OAUTH_TOKEN` and materialized in RAM-only `tmpfs` at `$HOME/.gemini/antigravity-cli/antigravity-oauth-token` (`0600`) when `"credentials": ["agy"]` is requested. To seed or rotate it from an authenticated macOS Antigravity session (decoding the `go-keyring-base64:` Keychain prefix without printing any secret bytes), run:

```bash
./deploy/sync-agy-oauth.sh
```

- `/etc/hatchery/melious-api-key` (`0600`, root-only; loaded exclusively by `hatchery-runner.service`, never by `hatchery.service` or `hatchery-staging.service`) — injected as `MELIOUS_API_KEY` when `"credentials": ["melious"]` (`CredentialMelious`) is requested, writing an ephemeral `0600` OpenCode config on RAM-only `tmpfs` at `/run/hatchery/home/.config/opencode/opencode.json` referencing `{env:MELIOUS_API_KEY}`, pre-selecting `"websearch": {"provider": "exa"}`, and symlinking OpenSpec skills into `.agents/skills` and `.config/opencode/skills`.
- `/etc/hatchery/exa-api-key` (`0600`, root-only, optional; may be empty to fall back to keyless Exa MCP search) — when non-empty, injected as `EXA_API_KEY` alongside `CredentialMelious` so OpenCode's Exa websearch provider uses your authenticated Exa quota, and scrubbed (`[REDACTED]`, including `exaApiKey` URL query parameters) from logs and trajectories.
- `/etc/hatchery/forgejo-token` (`0600`, root-only) — injected as `FORGEJO_TOKEN` with an ephemeral `tmpfs` `GIT_ASKPASS` helper (`/run/hatchery/git-askpass`) when `"credentials": ["forgejo"]` is requested.

Secrets are written only to the per-VM `0600` `source.img` (deleted on VM exit), never baked into `rootfs.ext4`, never stored in `/var/lib/hatchery-config`, never written to `/work` (`workspace.ext4` / `workspace.tar.gz`), never stored in `job.json`, and redacted (`[REDACTED]`, including nested JSON `access_token`, `refresh_token`, `id_token` fields and `MELIOUS_API_KEY` / `sk-mel-*` tokens) from guest logs and error strings. Pass `"model": "<model-id>"` in a sandbox request to expose `HATCHERY_MODEL` and `AGY_MODEL` for that step (workflow stages hot-resolve provider, runner `agy`/`opencode`, and model per run from `/var/lib/hatchery-config/models.json`). If the OAuth token expires or is revoked, re-run `./deploy/sync-agy-oauth.sh` on Mac and resume any paused **Needs Human** workflow in Linear.

On homedesktop, retrieve artifacts by run ID. Log downloads work while the job is running. The compressed workspace archive becomes available after the command exits, when it fits within the archive limit. If the process was interrupted or the archive exceeds its cap, use the saved workspace disk through `resume_from`.

```bash
job='replace-with-hatchet-run-id'
sudo curl --fail --silent --show-error --unix-socket /run/hatchery-runner.sock \
  "http://runner/jobs/$job"
sudo curl --fail --silent --show-error --unix-socket /run/hatchery-runner.sock \
  "http://runner/jobs/$job/artifacts/stdout.log" -o - > stdout.log
sudo curl --fail --silent --show-error --unix-socket /run/hatchery-runner.sock \
  "http://runner/jobs/$job/artifacts/workspace.tar.gz" -o - > workspace.tar.gz
```

Cancel the run from the Hatchet dashboard to stop an active job. The runner also exposes `POST /jobs/<id>/cancel` on the local socket for direct submissions.

### Custom rootfs images and runner status

To boot a Firecracker `sandbox-job` (or `PUT /jobs/<id>`) with an alternate read-only rootfs instead of the default `/var/lib/hatchery-firecracker/rootfs.ext4`, install the `.ext4` image under `/var/lib/hatchery-firecracker/images/` readable by `hatchery-vmm` (`0444`, atomically via `mv -T`):

```bash
sudo cp --sparse=always /path/to/custom-go.ext4 /var/lib/hatchery-firecracker/images/custom-go.ext4.next
sudo chmod 0444 /var/lib/hatchery-firecracker/images/custom-go.ext4.next
sudo mv -T /var/lib/hatchery-firecracker/images/custom-go.ext4.next /var/lib/hatchery-firecracker/images/custom-go.ext4
```

Then pass `"image": "custom-go.ext4"` alongside `"command"` in the `sandbox-job` input or `PUT /jobs/<id>` payload. Image names must match `^[a-z0-9][a-z0-9._-]{0,127}\.ext4$` with no `..` or `/` segments (invalid names return HTTP `400`; missing, empty, or non-regular files return HTTP `404`). The runner hard-links the selected image into the per-VM jail as read-only `rootfs.ext4`.

Query the runner's live busy state and active image over the local socket with `GET /status`:

```bash
sudo curl --fail --silent --show-error --unix-socket /run/hatchery-runner.sock \
  http://runner/status
# {"status":"ok","busy":false,"active_job_id":"","active_image":""}
```

### Per-project Dockerfile rootfs builder & LRU cache

`hatchery-runner` builds content-addressed `<repo-slug>-<hash16>.ext4` rootfs images (schema `hatchery-rootfs-v2`) from a project's Dockerfile (`.hatchery/Dockerfile` by convention, or an explicit relative path such as `deploy/ci.Dockerfile`), overlaying Hatchery's 5-binary guest harness (`init`, `agy`, `opencode`, `openspec` + `openspec-skills/`, `termshot`, plus optional `busybox`), `/etc/hatchery/image.env`, UID/GID `1000` `hatchery`, host CA bundle, and `/etc/resolv.conf`.

1. **Stage the 5-binary guest harness on `homedesktop`** (requires Docker daemon for project builds and `e2fsprogs`/`mkfs.ext4`):

```bash
sudo deploy/build-guest.sh --export-harness /var/lib/hatchery-firecracker/harness
```

2. **Pre-warm or build a project rootfs from a trusted local checkout:**

```bash
sudo deploy/build-project-rootfs.sh \
  --repo sachin/hatchery \
  --context /opt/hatchery/src \
  --dockerfile deploy/ci.Dockerfile
```

3. **On-demand build via `POST /images/ensure` over `/run/hatchery-runner.sock`:**
   - Accepts `{"job_id":"<uuid>","repo":"owner/repo","dockerfile":"deploy/ci.Dockerfile"}` (omitting `dockerfile` auto-detects `.hatchery/Dockerfile` and returns `{"image":"","cache_hit":false}` if absent; specifying a missing explicit `dockerfile` fails closed with HTTP `400`).
   - **Cache & LRU eviction:** Cached images (`0444`) live in `/var/lib/hatchery-firecracker/images/`. Cache hits touch `mtime` and return immediately with zero Docker/mkfs calls; concurrent builds for the same image serialize via a single-flight lock; LRU pruning protects the active VM image and in-flight builds and fails with HTTP `507` if free disk space cannot meet the `16 GiB` build target. Stale `.stage-*`/`.ctx-*`/`.next` scratch entries are swept on runner startup.
   - **Trust & network boundary:** `POST /images/ensure` is exposed only on the local Unix socket and runs Docker builds via the host Docker daemon. Callers must only supply a `job_id` produced by a trusted clean checkout of the repository's base branch (never an archive mutated by untrusted agent code). To isolate build `RUN` steps onto an egress-firewalled Docker network (BuildKit does not allow custom networks via `docker build --network`), create a dedicated Buildx `docker-container` builder attached to that network (`docker buildx create --name hatchery-builder --driver docker-container --driver-opt network=<egress-filtered-net>`) and configure `HATCHERY_DOCKER_BUILDER=hatchery-builder` (or `--docker-builder hatchery-builder`), which runs `docker buildx build --builder hatchery-builder --load`.

## Verify

Run a known program through the runner from homedesktop to check image boot, compilation, and result transport.

```bash
sudo curl --fail --silent --show-error --max-time 35 \
  --unix-socket /run/hatchery-runner.sock --data-binary @- http://runner/run <<'GO'
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Println("Hello from Firecracker!")
	fmt.Fprintln(os.Stderr, "guest stderr")
}
GO
```

Expect `stage: "run"`, `exit_status: 0`, and both output strings. With the Hatchet CLI configured for the existing `default` profile on homedesktop, trigger `dev-flow` with `deploy/dev-flow-input.json` or `sandbox-job` with a shell command:

```bash
cd /opt/hatchery/src
export PATH="$HOME/.local/bin:$PATH"
hatchet trigger manual --profile default --workflow dev-flow --json deploy/dev-flow-input.json -o json
```

On an idle runner, the journal shows the same VM ID in the start and removal messages for each run. The timeout job summary shows `timed_out=true`. The directory check prints nothing and the cgroup contains only the runner.

```bash
sudo journalctl -u hatchery-runner.service -n 30 --no-pager
sudo find /var/lib/hatchery-firecracker/jails/firecracker -mindepth 1 -maxdepth 1 -print
sudo systemd-cgls --unit hatchery-runner.service
```

### Verify outbound HTTPS and host isolation

Submit a `sandbox-job` (or direct `PUT /jobs/<id>` to `/run/hatchery-runner.sock`) that makes an HTTPS request to a public endpoint and confirms host/LAN ports are unreachable:

```bash
job=$(cat /proc/sys/kernel/random/uuid)
sudo curl --fail --silent --show-error --unix-socket /run/hatchery-runner.sock \
  -X PUT -H 'Content-Type: application/json' \
  -d '{"command":"set -e; cat > main.go <<\"EOF\"\npackage main\nimport (\"fmt\"; \"io\"; \"net/http\"; \"os\"; \"time\")\nfunc main() {\n\tresp, err := (&http.Client{Timeout: 10 * time.Second}).Get(\"https://api.github.com/zen\")\n\tif err != nil { fmt.Fprintln(os.Stderr, err); os.Exit(1) }\n\tdefer resp.Body.Close()\n\tb, _ := io.ReadAll(resp.Body)\n\tfmt.Printf(\"status=%d body=%s\\n\", resp.StatusCode, b)\n}\nEOF\ngo run main.go && ! nc -w 2 10.200.0.1 22 </dev/null && ! nc -w 2 192.168.50.1 80 </dev/null"}' \
  "http://runner/jobs/$job"
```

Expect `exit_status: 0` with a line of text from `https://api.github.com/zen` in `stdout.log`, confirming DNS resolution, TLS verification against `/etc/ssl/certs/ca-certificates.crt`, outbound NAT, and host/LAN isolation.
