# Hatchery

Hatchery is a Go project for building a software factory on Hatchet. The `dev-flow` workflow defines the 7-node Linear/Forgejo software development pipeline (`docs/dev-flow.md`, example payload in `deploy/dev-flow-input.json`). The `software-factory` smoke workflow generates a small Go program, verifies its syntax, and runs it through Firecracker. `input.json` contains its example payload. The `sandbox-job` workflow runs a shell command in an isolated workspace, saves its logs and files on the server, and returns the result and artifact location to Hatchet.

## Execution host

**Hatchery runs entirely on the Hatchet server, currently `homedesktop`.** The control plane, worker, and workflow tasks run there and continue while the Mac is offline. For normal use, the Mac only needs a browser and tailnet access to the dashboard.

- Use `ssh homedesktop` for worker builds, deployment, service management, and workflow smoke tests. Keep workers, scheduled triggers, and other runtime services on the Hatchet server.
- Code runs in fresh, offline Firecracker microVMs. The runner keeps the job alive independently of the worker and saves workspace files on the server. See the [Firecracker setup and workspace guide](deploy/firecracker.md).

## Hatchet deployment

- Coolify manages the Hatchet control plane. The [systemd unit](deploy/hatchery.service) runs the worker at boot and restarts it after a failure. The worker connects to the Hatchet API at `127.0.0.1:8091` and gRPC at `127.0.0.1:8092` on `homedesktop`.
- On `homedesktop`, the worker binary is `/opt/hatchery/hatchery` and the build source is `/opt/hatchery/src`. Systemd loads the token from the root-only `/etc/hatchery/hatchet-token` file. Use the existing `default` CLI profile for credentials and keep tokens out of project files and command output.
- The [Hatchet service in Coolify](http://100.117.123.66:8000/project/jddx7bgixifplloydbuifuto/environment/x0mmwj0y6kfyx6uyvucbezxi/service/dig08xpijdbzu8sd3psnuncg) has separate `hatchet-engine` and `hatchet` (dashboard/API) containers. See the [Coolify management guide](../coolify-mgt/guides/coolify.md) for deployment access.

## Run the workflow

Open the [Hatchet dashboard](https://homedesktop.tailde98db.ts.net:8450/) over Tailscale. Open **Workflows**, select `software-factory`, choose **Trigger Workflow**, and use the payload in `input.json`. Open the new run to see the task outputs, **Traces**, and **Logs**.

On `homedesktop`, use `systemctl status hatchery.service` to check the worker and `sudo journalctl -u hatchery.service` to read service logs.

## Observability

- Tasks write to the Logs tab with `ctx.Log(...)`. The Go worker registers Hatchet's OpenTelemetry middleware with `worker.Use(instrumentor.Middleware())` to emit a span for each task. The exporter uses the worker's local gRPC connection settings. See the [Go context reference](https://docs.hatchet.run/reference/go/context) and [OpenTelemetry guide](https://docs.hatchet.run/v1/opentelemetry).
- The Coolify Compose definition sets `SERVER_OBSERVABILITY_ENABLED: "true"` on both the engine and dashboard/API. This enables the engine's trace collector and the API's trace endpoint. Confirm the API reports `observabilityEnabled: true` at [instance metadata](https://homedesktop.tailde98db.ts.net:8450/api/v1/meta). See [Hatchet server configuration](https://docs.hatchet.run/self-hosting/configuration-options#opentelemetry-configuration).

## Quality & CI fix loop

- **Fix locally before pushing:** Run `make check` (formatting, `golangci-lint` with complexity + `gosec`, `go vet`, cross-OS build, tests with race detector, and `go mod tidy -diff`) and fix every issue locally. Run `make security` (`govulncheck ./...`) when changing dependencies.
- **CI backstop:** Pushing triggers Forgejo CI (`.forgejo/workflows/ci.yml`) in two stages: `quality` (fmt, lint + `gosec`, vet, build, tests, SonarQube Quality Gate with `-Dsonar.qualitygate.wait=true`) → `security` (`govulncheck`, `gitleaks`, `trivy`).
- **Watch and iterate:** After pushing, watch the CI run. If any stage or the SonarQube Quality Gate fails, read the failing job's stdout (which lists exact failing gate conditions and `file:line [rule] message` findings), fix them locally, re-run `make check`, and push again until green.
