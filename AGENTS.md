# Hatchery

Hatchery is a Go project for building a software factory on Hatchet. The `dev-flow` workflow defines the unified 11-node Linear/Forgejo software development DAG (`docs/dev-flow.md`, example payload in `deploy/dev-flow-input.json`). The `sandbox-job` workflow runs a shell command in an isolated workspace, saves its logs and files on the server, and returns the result and artifact location to Hatchet.

## Execution host

**Hatchery runs entirely on the Hatchet server, currently `homedesktop`.** The control plane, worker, and workflow tasks run there and continue while the Mac is offline. For normal use, the Mac only needs a browser and tailnet access to the dashboard.

- Use `ssh homedesktop` for worker builds, deployment, service management, and workflow smoke tests. Keep workers, scheduled triggers, and other runtime services on the Hatchet server.
- Code runs in fresh Firecracker microVMs with controlled outbound TAP/NAT networking (`hatchery-net.service`, blocking host/LAN/Docker/Tailscale ranges). The runner keeps the job alive independently of the worker and saves workspace files on the server. See the [Firecracker setup and workspace guide](deploy/firecracker.md).

## Hatchet deployment

- Coolify manages the Hatchet control plane. The [systemd unit](deploy/hatchery.service) runs the worker at boot and restarts it after a failure. The worker connects to the Hatchet API at `127.0.0.1:8091` and gRPC at `127.0.0.1:8092` on `homedesktop`.
- On `homedesktop`, binaries live under `/opt/hatchery/` (`hatchery`, `hatchery-linear`) and the build source is `/opt/hatchery/src`. Systemd loads root-only (`0600`) credentials from `/etc/hatchery/` (`hatchet-token`, `agy-oauth-token`, `forgejo-token`, `linear-client-id`, `linear-client-secret`, `linear-webhook-secret`, `langfuse-public-key`, `langfuse-secret-key`). Keep tokens out of project files and command output.
- The [Linear webhook bridge](deploy/hatchery-linear.service) listens on `127.0.0.1:8100` behind Tailscale Funnel (`https://homedesktop.tailde98db.ts.net/webhooks/linear`), authenticates as the **Hatchery** OAuth app (`actor=app`), and enforces a fail-closed project allowlist (`HATCHERY_LINEAR_PROJECTS`, currently `hatchery-test`).
- The [Hatchet service in Coolify](http://100.117.123.66:8000/project/jddx7bgixifplloydbuifuto/environment/x0mmwj0y6kfyx6uyvucbezxi/service/dig08xpijdbzu8sd3psnuncg) has separate `hatchet-engine` and `hatchet` (dashboard/API) containers. See the [Coolify management guide](../coolify-mgt/guides/coolify.md) for deployment access.

## Run the workflow

Open the [Hatchet dashboard](https://homedesktop.tailde98db.ts.net:8450/) over Tailscale. Open **Workflows**, select `dev-flow`, choose **Trigger Workflow**, and use the payload in `deploy/dev-flow-input.json`. Open the new run to see the task outputs, **Traces**, and **Logs**.

On `homedesktop`, use `systemctl status hatchery.service hatchery-linear.service` to check the services and `sudo journalctl -u hatchery.service` / `sudo journalctl -u hatchery-linear.service` to read logs. Moving an issue in the configured Linear project (`hatchery-test`) to `Todo` triggers `dev-flow` automatically; planning runs directly on `dev-flow` (`propose-and-review` and `design-and-review` opening separate `[Proposal]` and `[Design]` PRs for `openspec/changes/<change-id>/proposal.md` and `design.md`, auto-merged on approval, followed by `specs-and-tasks` with `openspec validate --strict`), implementation runs via `apply-change` (pushing the initial patch while keeping `openspec/changes/<change-id>/` active on the Code PR) followed by `code-review` (sandboxed multi-agent review over the PR patch posting consolidated + inline `path:line` comments to the PR and looping `implement → push → code-review` if revisions are needed), **PR Review** happens natively on the Git host PR (auto-merging on approval), `archive-change` runs post-approval on `BaseBranch` (`openspec/specs/` sync + `openspec archive`), `conclude` runs as a zero-VM pure-Go completion node posting the structured delivery report and moving Linear to `Done` (repository compounding is decoupled to `compound-flow`), and Linear mirrors issue status while handling `Needs Human` escalations (`/resume`, `/abort`).

## Observability

- Tasks write to the Logs tab with `ctx.Log(...)`. The Go worker registers Hatchet's OpenTelemetry middleware with `worker.Use(instrumentor.Middleware())` to emit a span for each task. The exporter uses the worker's local gRPC connection settings. See the [Go context reference](https://docs.hatchet.run/reference/go/context) and [OpenTelemetry guide](https://docs.hatchet.run/v1/opentelemetry).
- Sandboxed `agy` steps run with `--output-format stream-json`. `internal/trajectory` parses NDJSON turns (`init`, `step_update`, `result`), scrubs secrets (`Bearer`/`Basic` tokens, GitHub/Langfuse/Linear keys, and JSON/query secret fields), extracts behavioral metadata (`skills_read`, `instructions_read`, tool call/error counts, failed commands, subagents, token usage), and persists redacted Harbor `ATIF-v1.6` files to `HATCHERY_TRAJECTORY_DIR` (`/var/lib/hatchery-trajectories/<job-id>.atif.json`, `0600`).
- `internal/otel` exports redacted parent (`agy.<stage>`) and child (`generation`, `tool`, `agent` subagent) spans directly over OTLP HTTP to Langfuse v4 (`http://127.0.0.1:8094/api/public/otel/v1/traces`, `x-langfuse-ingestion-version: "4"`) using project credentials loaded via `LoadCredential=langfuse-{public,secret}-key` (deliberately bypassing the shared workstation collector on `127.0.0.1:4317`, which strips prompt and tool attributes), and `internal/langfuse` posts stage/workflow outcome scores (`stage_first_pass`, `ci_first_pass`, `human_pr_revisions`, `tool_error_rate`) to `/api/public/scores`.
- The Coolify Compose definition sets `SERVER_OBSERVABILITY_ENABLED: "true"` on both the engine and dashboard/API. This enables the engine's trace collector and the API's trace endpoint. Confirm the API reports `observabilityEnabled: true` at [instance metadata](https://homedesktop.tailde98db.ts.net:8450/api/v1/meta). See [Hatchet server configuration](https://docs.hatchet.run/self-hosting/configuration-options#opentelemetry-configuration).

## Quality & CI fix loop

- **Fix locally before pushing:** Run `make check` (formatting, `golangci-lint` with complexity + `gosec`, `go vet`, cross-OS build, tests with race detector, and `go mod tidy -diff`) and fix every issue locally. Run `make security` (`govulncheck ./...`) when changing dependencies.
- **CI backstop:** Pushing triggers Forgejo CI (`.forgejo/workflows/ci.yml`) in two stages: `quality` (fmt, lint + `gosec`, vet, build, tests, SonarQube Quality Gate with `-Dsonar.qualitygate.wait=true`) → `security` (`govulncheck`, `gitleaks`, `trivy`).
- **Watch and iterate:** After pushing, watch the CI run. If any stage or the SonarQube Quality Gate fails, read the failing job's stdout (which lists exact failing gate conditions and `file:line [rule] message` findings), fix them locally, re-run `make check`, and push again until green.
