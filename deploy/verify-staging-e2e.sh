#!/usr/bin/env bash
set -euo pipefail

# Trigger and poll an autonomous Staging E2E canary dev-flow run (with
# wait_for_human=false, skip_linear=true) against the Staging Hatchet tenant.
#
# Safety guarantee: fail-closed against HATCHERY_STAGING_PROJECTS_FILE
# (/etc/hatchery/projects-staging.json by default), never passes tokens on CLI
# argv, never prints secrets, and bypasses HTTP(S)_PROXY for local API calls.

usage() {
  cat <<'EOF'
Usage: verify-staging-e2e.sh [options]

Resolve a Staging project from HATCHERY_STAGING_PROJECTS_FILE, extract the
Staging tenant ID from HATCHERY_STAGING_TOKEN_FILE, trigger an autonomous
dev-flow canary run (wait_for_human=false, skip_linear=true) on the Staging Hatchet tenant,
and poll until COMPLETED (exit 0) or FAILED/CANCELLED/timeout (exit 1).

Options:
  --project <name>          Staging project key (default: hatchery-test)
  --title <text>            Custom canary title (default: auto-generated additive helper canary)
  --timeout <seconds>       Max seconds to poll before timing out (default: 1800; positive int)
  --poll-interval <seconds> Seconds between status polls (default: 15; positive int)
  --dry-run                 Print Staging tenant, project, VERSION, and sanitized payload
                            without triggering Hatchet
  -h, --help                Show this help message and exit

Environment overrides:
  HATCHERY_STAGING_TOKEN_FILE    Staging Hatchet JWT file (default: /etc/hatchery/hatchet-staging-token)
  HATCHERY_STAGING_PROJECTS_FILE Staging projects registry (default: /etc/hatchery/projects-staging.json)
  HATCHERY_STAGING_DIR           Staging artifact dir for VERSION display (default: /opt/hatchery-staging)
  HATCHERY_HATCHET_API_URL       Hatchet REST API URL (default: http://127.0.0.1:8091)
  HATCHERY_HATCHET_DASHBOARD_URL Hatchet UI base URL (default: https://homedesktop.tailde98db.ts.net:8450)
  HATCHERY_PYTHON                python3 binary (default: python3)
EOF
}

die() {
  printf 'verify-staging-e2e: error: %s\n' "$*" >&2
  exit 1
}

strip_trailing_slashes() {
  local p="$1"
  while [[ "$p" != "/" && "$p" == */ ]]; do
    p="${p%/}"
  done
  printf '%s' "$p"
}

resolve_abs_path() {
  local p="$1"
  if [[ "$p" != /* ]]; then
    p="${PWD}/${p}"
  fi
  strip_trailing_slashes "$p"
}

resolve_cmd_path() {
  local cmd="$1"
  if [[ "$cmd" == */* && "$cmd" != /* ]]; then
    printf '%s/%s' "$PWD" "$cmd"
  else
    printf '%s' "$cmd"
  fi
}

PROJECT="hatchery-test"
TITLE=""
TIMEOUT="1800"
POLL_INTERVAL="15"
DRY_RUN=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --project)
      if [[ $# -lt 2 || -z "$2" || "$2" == -* ]]; then
        die "option --project requires a non-empty project name"
      fi
      PROJECT="$2"
      shift 2
      ;;
    --project=*)
      PROJECT="${1#--project=}"
      if [[ -z "$PROJECT" || "$PROJECT" == -* ]]; then
        die "option --project requires a non-empty project name"
      fi
      shift
      ;;
    --title)
      if [[ $# -lt 2 || -z "$2" ]]; then
        die "option --title requires a non-empty string"
      fi
      TITLE="$2"
      shift 2
      ;;
    --title=*)
      TITLE="${1#--title=}"
      if [[ -z "$TITLE" ]]; then
        die "option --title requires a non-empty string"
      fi
      shift
      ;;
    --timeout)
      if [[ $# -lt 2 || -z "$2" ]]; then
        die "option --timeout requires a positive integer argument"
      fi
      TIMEOUT="$2"
      shift 2
      ;;
    --timeout=*)
      TIMEOUT="${1#--timeout=}"
      if [[ -z "$TIMEOUT" ]]; then
        die "option --timeout requires a positive integer argument"
      fi
      shift
      ;;
    --poll-interval)
      if [[ $# -lt 2 || -z "$2" ]]; then
        die "option --poll-interval requires a positive integer argument"
      fi
      POLL_INTERVAL="$2"
      shift 2
      ;;
    --poll-interval=*)
      POLL_INTERVAL="${1#--poll-interval=}"
      if [[ -z "$POLL_INTERVAL" ]]; then
        die "option --poll-interval requires a positive integer argument"
      fi
      shift
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown argument: $1 (use --help for usage)"
      ;;
  esac
done

if [[ ! "$TIMEOUT" =~ ^[1-9][0-9]*$ ]]; then
  die "--timeout must be a positive integer (got: ${TIMEOUT})"
fi
if [[ ! "$POLL_INTERVAL" =~ ^[1-9][0-9]*$ ]]; then
  die "--poll-interval must be a positive integer (got: ${POLL_INTERVAL})"
fi

STAGING_TOKEN_FILE="$(resolve_abs_path "${HATCHERY_STAGING_TOKEN_FILE:-/etc/hatchery/hatchet-staging-token}")"
STAGING_PROJECTS_FILE="$(resolve_abs_path "${HATCHERY_STAGING_PROJECTS_FILE:-/etc/hatchery/projects-staging.json}")"
STAGING_DIR="$(resolve_abs_path "${HATCHERY_STAGING_DIR:-/opt/hatchery-staging}")"
HATCHET_API_URL="${HATCHERY_HATCHET_API_URL:-http://127.0.0.1:8091}"
HATCHET_DASHBOARD_URL="${HATCHERY_HATCHET_DASHBOARD_URL:-https://homedesktop.tailde98db.ts.net:8450}"
PYTHON_BIN="$(resolve_cmd_path "${HATCHERY_PYTHON:-python3}")"

if [[ ! "$HATCHET_API_URL" =~ ^https?:// ]]; then
  die "HATCHERY_HATCHET_API_URL must start with http:// or https:// (got: ${HATCHET_API_URL})"
fi
if [[ ! "$HATCHET_DASHBOARD_URL" =~ ^https?:// ]]; then
  die "HATCHERY_HATCHET_DASHBOARD_URL must start with http:// or https:// (got: ${HATCHET_DASHBOARD_URL})"
fi
if ! command -v "$PYTHON_BIN" >/dev/null 2>&1; then
  die "python3 is required (HATCHERY_PYTHON=${PYTHON_BIN})"
fi

HATCHERY_VERIFY_PROJECT="$PROJECT" \
HATCHERY_VERIFY_TITLE="$TITLE" \
HATCHERY_VERIFY_TIMEOUT="$TIMEOUT" \
HATCHERY_VERIFY_POLL_INTERVAL="$POLL_INTERVAL" \
HATCHERY_VERIFY_DRY_RUN="$DRY_RUN" \
HATCHERY_STAGING_TOKEN_FILE="$STAGING_TOKEN_FILE" \
HATCHERY_STAGING_PROJECTS_FILE="$STAGING_PROJECTS_FILE" \
HATCHERY_STAGING_DIR="$STAGING_DIR" \
HATCHERY_HATCHET_API_URL="$HATCHET_API_URL" \
HATCHERY_HATCHET_DASHBOARD_URL="$HATCHET_DASHBOARD_URL" \
"$PYTHON_BIN" - <<'PY'
import base64
import datetime
import json
import os
import sys
import time
import urllib.error
import urllib.parse
import urllib.request


def fail(msg: str) -> None:
    print(f"verify-staging-e2e: error: {msg}", file=sys.stderr)
    sys.exit(1)


def read_token_and_tenant(token_file: str) -> tuple[str, str]:
    try:
        with open(token_file, "r", encoding="utf-8") as fh:
            token = fh.read().strip()
    except OSError as exc:
        fail(f"unable to read HATCHERY_STAGING_TOKEN_FILE ({token_file}): {exc.strerror or exc}")

    if not token:
        fail(f"HATCHERY_STAGING_TOKEN_FILE ({token_file}) is empty")

    parts = token.split(".")
    if len(parts) != 3 or not parts[1]:
        fail(f"HATCHERY_STAGING_TOKEN_FILE ({token_file}) does not contain a valid JWT")

    payload_b64 = parts[1] + ("=" * (-len(parts[1]) % 4))
    try:
        payload_raw = base64.urlsafe_b64decode(payload_b64.encode("ascii"))
        payload = json.loads(payload_raw.decode("utf-8"))
    except Exception:
        fail(f"failed to decode JWT payload from HATCHERY_STAGING_TOKEN_FILE ({token_file})")

    if not isinstance(payload, dict):
        fail(f"JWT payload in {token_file} is not a JSON object")

    tenant_id = payload.get("sub")
    if not isinstance(tenant_id, str) or not tenant_id.strip():
        fail(f"JWT payload in {token_file} is missing a non-empty 'sub' (staging_tenant_id)")

    tenant_id = tenant_id.strip()
    if "/" in tenant_id or any(ch.isspace() for ch in tenant_id):
        fail(f"JWT 'sub' claim in {token_file} contains invalid characters")

    return token, tenant_id


def read_staging_version(staging_dir: str) -> str:
    version_path = os.path.join(staging_dir, "VERSION")
    try:
        with open(version_path, "r", encoding="utf-8") as fh:
            line = fh.readline().strip()
            return line or "(empty)"
    except OSError:
        return "(absent)"


def load_and_resolve_project(projects_file: str, project_name: str) -> tuple[str, dict]:
    try:
        with open(projects_file, "r", encoding="utf-8") as fh:
            raw = json.load(fh)
    except OSError as exc:
        fail(f"unable to read HATCHERY_STAGING_PROJECTS_FILE ({projects_file}): {exc.strerror or exc}")
    except Exception as exc:
        fail(f"invalid JSON in HATCHERY_STAGING_PROJECTS_FILE ({projects_file}): {exc}")

    if not isinstance(raw, dict):
        fail(f"HATCHERY_STAGING_PROJECTS_FILE ({projects_file}) root must be a JSON object")

    projects = raw.get("projects")
    if not isinstance(projects, dict) or not projects:
        fail(f"HATCHERY_STAGING_PROJECTS_FILE ({projects_file}) defines no projects")

    hosts = raw.get("hosts")
    if hosts is None:
        hosts = {}
    if not isinstance(hosts, dict):
        fail(f"HATCHERY_STAGING_PROJECTS_FILE ({projects_file}) 'hosts' must be a JSON object")

    target = project_name.strip().lower()
    matched_key = None
    matched_cfg = None
    for key, cfg in projects.items():
        if isinstance(key, str) and key.strip().lower() == target:
            matched_key = key.strip()
            matched_cfg = cfg
            break

    if matched_key is None or not isinstance(matched_cfg, dict):
        available = ", ".join(sorted(str(k) for k in projects.keys()))
        fail(f"project {project_name!r} is not listed in {projects_file} (allowed: {available})")

    repo = str(matched_cfg.get("repo") or "").strip().strip("/")
    if not repo:
        fail(f"project {matched_key!r} is missing required 'repo' field")

    git_provider = str(matched_cfg.get("git_provider") or "").strip()
    git_remote = str(matched_cfg.get("git_remote") or "").strip()
    vm_git_remote = str(matched_cfg.get("vm_git_remote") or "").strip()
    bot_username = str(matched_cfg.get("bot_username") or "").strip()

    proj_author = matched_cfg.get("git_author")
    if not isinstance(proj_author, dict):
        proj_author = {}
    git_author_name = str(proj_author.get("name") or "").strip()
    git_author_email = str(proj_author.get("email") or "").strip()

    host_name = str(matched_cfg.get("host") or "").strip()
    if host_name:
        host_cfg = hosts.get(host_name)
        if not isinstance(host_cfg, dict):
            fail(f"project {matched_key!r} references unknown host {host_name!r} in {projects_file}")
        if not git_provider:
            git_provider = str(host_cfg.get("provider") or "").strip()
        host_url = str(host_cfg.get("url") or "").strip().rstrip("/")
        if not git_remote and host_url:
            git_remote = f"{host_url}/{repo}.git"
        host_vm_url = str(host_cfg.get("vm_url") or "").strip().rstrip("/")
        if not vm_git_remote and host_vm_url:
            vm_git_remote = f"{host_vm_url}/{repo}.git"
        host_auth = host_cfg.get("auth")
        if isinstance(host_auth, dict) and not bot_username:
            bot_username = str(host_auth.get("bot_username") or "").strip()
        host_author = host_cfg.get("git_author")
        if isinstance(host_author, dict):
            if not git_author_name:
                git_author_name = str(host_author.get("name") or "").strip()
            if not git_author_email:
                git_author_email = str(host_author.get("email") or "").strip()

    if not git_remote:
        fail(f"project {matched_key!r} is missing 'git_remote' (and host has no 'url')")

    base_branch = str(matched_cfg.get("base_branch") or "").strip() or "main"
    code_runner = str(matched_cfg.get("code_runner") or "").strip().lower()
    if code_runner and code_runner not in ("firecracker", "macos"):
        fail(f"project {matched_key!r} has unsupported code_runner {code_runner!r}")

    ci_mode = str(matched_cfg.get("ci_mode") or "").strip().lower()
    if ci_mode and ci_mode not in ("forge", "local"):
        fail(f"project {matched_key!r} has unsupported ci_mode {ci_mode!r}")

    resolved = {
        "repo": repo,
        "git_provider": git_provider,
        "git_remote": git_remote,
        "vm_git_remote": vm_git_remote,
        "base_branch": base_branch,
        "bot_username": bot_username,
        "git_author_name": git_author_name,
        "git_author_email": git_author_email,
        "code_runner": code_runner,
        "ci_mode": ci_mode,
        "setup_command": str(matched_cfg.get("setup_command") or "").strip(),
        "verify_command": str(matched_cfg.get("verify_command") or "").strip(),
        "developer_dir": str(matched_cfg.get("developer_dir") or "").strip(),
        "dockerfile": str(matched_cfg.get("dockerfile") or "").strip(),
        "models": matched_cfg.get("models") if isinstance(matched_cfg.get("models"), dict) else None,
    }
    return matched_key, resolved


def build_dev_flow_input(project_cfg: dict, custom_title: str) -> dict:
    stamp = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%d-%H%M%S")
    issue_id = f"STG-E2E-{stamp}"
    title = custom_title.strip() if custom_title.strip() else (
        f"Staging E2E canary ({stamp}): add small pure ClampInt(v, min, max int) int helper "
        "and unit test in calc_test.go without breaking existing tests"
    )

    payload: dict = {
        "issue_id": issue_id,
        "title": title,
        "wait_for_human": False,
        "skip_linear": True,
        "repo": project_cfg["repo"],
        "git_remote": project_cfg["git_remote"],
        "base_branch": project_cfg["base_branch"],
    }
    for key in (
        "git_provider",
        "vm_git_remote",
        "bot_username",
        "git_author_name",
        "git_author_email",
        "code_runner",
        "ci_mode",
        "setup_command",
        "verify_command",
        "developer_dir",
        "dockerfile",
    ):
        val = project_cfg.get(key)
        if val:
            payload[key] = val
    if project_cfg.get("models"):
        payload["models"] = project_cfg["models"]
    return payload


def extract_run_id(data: object) -> str:
    if not isinstance(data, dict):
        return ""
    run_obj = data.get("run")
    if isinstance(run_obj, dict):
        meta = run_obj.get("metadata")
        if isinstance(meta, dict) and meta.get("id"):
            return str(meta["id"]).strip()
        if run_obj.get("id"):
            return str(run_obj["id"]).strip()
    meta = data.get("metadata")
    if isinstance(meta, dict) and meta.get("id"):
        return str(meta["id"]).strip()
    for key in ("workflowRunId", "workflowRunExternalId", "id"):
        if data.get(key):
            return str(data[key]).strip()
    return ""


def extract_status_and_tasks(data: object) -> tuple[str, list[dict], str]:
    if isinstance(data, str):
        return data.strip().upper(), [], ""
    if not isinstance(data, dict):
        return "", [], ""
    run_obj = data.get("run")
    status = ""
    run_error = ""
    if isinstance(run_obj, dict):
        status = str(run_obj.get("status") or "").strip().upper()
        run_error = str(run_obj.get("errorMessage") or run_obj.get("error") or "").strip()
    if not status:
        status = str(data.get("status") or "").strip().upper()
    if not run_error:
        run_error = str(data.get("errorMessage") or data.get("error") or "").strip()

    tasks_raw = data.get("tasks")
    if not isinstance(tasks_raw, list):
        tasks_raw = data.get("stepRuns")
    tasks = [t for t in tasks_raw if isinstance(t, dict)] if isinstance(tasks_raw, list) else []
    return status, tasks, run_error


def format_failing_tasks(tasks: list[dict], run_error: str) -> list[str]:
    lines: list[str] = []
    for task in tasks:
        t_status = str(task.get("status") or "").strip().upper()
        t_err = str(task.get("errorMessage") or task.get("error") or "").strip()
        if t_status in ("FAILED", "CANCELLED") or t_err:
            name = (
                str(task.get("displayName") or "").strip()
                or str(task.get("actionId") or "").strip()
                or str(task.get("stepId") or "").strip()
                or "<unnamed-task>"
            )
            detail = f"  - task={name} status={t_status or 'UNKNOWN'}"
            if t_err:
                detail += f" error={t_err}"
            lines.append(detail)
    if not lines and run_error:
        lines.append(f"  - run error: {run_error}")
    return lines


class TransientPollError(Exception):
    pass


def http_json(
    opener: urllib.request.OpenerDirector,
    method: str,
    url: str,
    token: str,
    body: dict | None = None,
    timeout: float = 15.0,
    raise_on_network_error: bool = False,
) -> tuple[int, object]:
    data_bytes = None
    headers = {
        "Authorization": f"Bearer {token}",
        "Accept": "application/json",
    }
    if body is not None:
        data_bytes = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"

    req = urllib.request.Request(url, data=data_bytes, method=method, headers=headers)
    try:
        with opener.open(req, timeout=timeout) as resp:
            status_code = resp.getcode()
            raw = resp.read()
    except urllib.error.HTTPError as exc:
        err_body = ""
        try:
            err_body = exc.read().decode("utf-8", errors="replace").strip()
        except Exception:
            err_body = ""
        return exc.code, err_body
    except urllib.error.URLError as exc:
        msg = f"Hatchet API request failed ({method} {url}): {exc.reason}"
        if raise_on_network_error:
            raise TransientPollError(msg) from exc
        fail(msg)
    except OSError as exc:
        msg = f"Hatchet API connection error ({method} {url}): {exc}"
        if raise_on_network_error:
            raise TransientPollError(msg) from exc
        fail(msg)

    if not raw:
        return status_code, {}
    try:
        parsed = json.loads(raw.decode("utf-8"))
    except Exception as exc:
        fail(f"Hatchet API returned invalid JSON ({method} {url}): {exc}")
    return status_code, parsed


def main() -> None:
    project_arg = os.environ["HATCHERY_VERIFY_PROJECT"]
    custom_title = os.environ["HATCHERY_VERIFY_TITLE"]
    timeout_s = int(os.environ["HATCHERY_VERIFY_TIMEOUT"])
    poll_interval_s = int(os.environ["HATCHERY_VERIFY_POLL_INTERVAL"])
    dry_run = os.environ["HATCHERY_VERIFY_DRY_RUN"] == "1"

    token_file = os.environ["HATCHERY_STAGING_TOKEN_FILE"]
    projects_file = os.environ["HATCHERY_STAGING_PROJECTS_FILE"]
    staging_dir = os.environ["HATCHERY_STAGING_DIR"]
    api_url = os.environ["HATCHERY_HATCHET_API_URL"].rstrip("/")
    dashboard_url = os.environ["HATCHERY_HATCHET_DASHBOARD_URL"].rstrip("/")

    project_key, project_cfg = load_and_resolve_project(projects_file, project_arg)
    token, tenant_id = read_token_and_tenant(token_file)
    staging_version = read_staging_version(staging_dir)
    flow_input = build_dev_flow_input(project_cfg, custom_title)
    trigger_body = {
        "workflowName": "dev-flow",
        "input": flow_input,
    }

    encoded_tenant = urllib.parse.quote(tenant_id, safe="")
    trigger_url = f"{api_url}/api/v1/stable/tenants/{encoded_tenant}/workflow-runs/trigger"

    if dry_run:
        print("[dry-run] Staging E2E canary verification plan (no workflow triggered):")
        print(f"  staging_tenant_id: {tenant_id}")
        print(f"  project:           {project_key}")
        print(f"  staging_version:   {staging_version}")
        print(f"  trigger_url:       {trigger_url}")
        print(f"  timeout_seconds:   {timeout_s}")
        print(f"  poll_interval_s:   {poll_interval_s}")
        print("  trigger_payload:")
        print(json.dumps(trigger_body, indent=2, sort_keys=True))
        sys.exit(0)

    # Always bypass HTTP(S)_PROXY so local API calls and Bearer tokens never leak through proxies.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    print(
        f"Triggering Staging E2E canary dev-flow for project={project_key} "
        f"(tenant={tenant_id}, staging_version={staging_version})...",
        flush=True,
    )
    code, trigger_resp = http_json(opener, "POST", trigger_url, token, body=trigger_body)
    if code not in (200, 201):
        detail = f": {trigger_resp}" if isinstance(trigger_resp, str) and trigger_resp else ""
        fail(f"failed to trigger dev-flow on Staging Hatchet (HTTP {code}){detail}")

    run_id = extract_run_id(trigger_resp)
    if not run_id or "/" in run_id or any(ch.isspace() for ch in run_id):
        fail("Hatchet trigger response did not contain a valid workflow run ID")

    encoded_run = urllib.parse.quote(run_id, safe="")
    run_dashboard_url = f"{dashboard_url}/tenants/{encoded_tenant}/runs/{encoded_run}"
    print(f"Staging E2E run triggered: run_id={run_id}", flush=True)
    print(f"Dashboard URL: {run_dashboard_url}", flush=True)

    poll_urls = [
        f"{api_url}/api/v1/stable/workflow-runs/{encoded_run}",
        f"{api_url}/api/v1/stable/workflow-runs/{encoded_run}/status",
        f"{api_url}/api/v1/stable/tenants/{encoded_tenant}/workflow-runs/{encoded_run}",
    ]
    active_poll_url: str | None = None
    primary_not_found_polls = 0
    max_primary_not_found_before_pin = 2

    deadline = time.monotonic() + timeout_s
    last_summary = ""
    last_status = "UNKNOWN"
    max_consecutive_transient = 5
    consecutive_transient = 0

    while True:
        candidates = [active_poll_url] if active_poll_url else poll_urls
        poll_code = 0
        poll_resp: object = None
        transient_err: str | None = None
        saw_not_found = False
        primary_status = 0
        for idx, candidate_url in enumerate(candidates):
            try:
                poll_code, poll_resp = http_json(
                    opener,
                    "GET",
                    candidate_url,
                    token,
                    raise_on_network_error=True,
                )
            except TransientPollError as exc:
                transient_err = str(exc)
                break
            if idx == 0:
                primary_status = poll_code
            if poll_code == 200:
                if active_poll_url is None:
                    if (
                        idx == 0
                        or primary_status != 404
                        or primary_not_found_polls >= max_primary_not_found_before_pin
                    ):
                        active_poll_url = candidate_url
                    else:
                        primary_not_found_polls += 1
                break
            if poll_code == 404:
                saw_not_found = True
                if idx + 1 < len(candidates):
                    continue
                if active_poll_url is None:
                    transient_err = f"HTTP 404 (waiting for Hatchet run {run_id} to become visible)"
                    break
            elif poll_code == 403:
                if idx + 1 < len(candidates):
                    continue
                if active_poll_url is None and saw_not_found:
                    transient_err = f"HTTP 404/403 (waiting for Hatchet run {run_id} to become visible)"
                    break
            if 500 <= poll_code <= 599:
                detail = f": {poll_resp}" if isinstance(poll_resp, str) and poll_resp else ""
                transient_err = f"HTTP {poll_code}{detail}"
                break
            detail = f": {poll_resp}" if isinstance(poll_resp, str) and poll_resp else ""
            fail(
                f"failed to poll Staging run {run_id} (HTTP {poll_code}){detail}; "
                f"the canary run may still be active ({run_dashboard_url})"
            )

        if transient_err is not None:
            consecutive_transient += 1
            if consecutive_transient >= max_consecutive_transient:
                fail(
                    f"poll failed {consecutive_transient} consecutive times for Staging run {run_id} "
                    f"(last error: {transient_err}); the canary run may still be active ({run_dashboard_url})"
                )
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                print(
                    f"verify-staging-e2e: error: Staging E2E canary timed out after {timeout_s}s "
                    f"during transient poll errors (run_id={run_id}, last_status={last_status}, "
                    f"last_error={transient_err}, dashboard={run_dashboard_url}); "
                    "the canary run may still be active",
                    file=sys.stderr,
                )
                print(
                    "verify-staging-e2e: HINT: run deploy/rollback-staging.sh to restore the previous Staging snapshot.",
                    file=sys.stderr,
                )
                sys.exit(1)
            print(
                f"[staging-e2e] transient poll error ({consecutive_transient}/{max_consecutive_transient}): "
                f"{transient_err}; retrying...",
                file=sys.stderr,
                flush=True,
            )
            time.sleep(min(poll_interval_s, remaining))
            continue

        consecutive_transient = 0
        status, tasks, run_error = extract_status_and_tasks(poll_resp)
        if not status:
            fail(f"Staging run {run_id} poll response missing 'status' field")
        last_status = status

        completed_tasks = sum(
            1 for t in tasks if str(t.get("status") or "").strip().upper() == "COMPLETED"
        )
        summary = (
            f"status={status} tasks={completed_tasks}/{len(tasks)}"
            if tasks
            else f"status={status}"
        )
        if summary != last_summary:
            print(f"[staging-e2e] run_id={run_id} {summary}", flush=True)
            last_summary = summary

        if status == "COMPLETED":
            print(
                f"Staging E2E canary PASSED (run_id={run_id}, project={project_key}, "
                f"staging_version={staging_version}).",
                flush=True,
            )
            print(
                "Next step: run deploy/promote-prod.sh to promote verified Staging artifacts to Production.",
                flush=True,
            )
            sys.exit(0)

        if status in ("FAILED", "CANCELLED"):
            print(
                f"verify-staging-e2e: error: Staging E2E canary {status} "
                f"(run_id={run_id}, project={project_key}, dashboard={run_dashboard_url})",
                file=sys.stderr,
            )
            for line in format_failing_tasks(tasks, run_error):
                print(line, file=sys.stderr)
            print(
                "verify-staging-e2e: HINT: run deploy/rollback-staging.sh to restore the previous Staging snapshot.",
                file=sys.stderr,
            )
            sys.exit(1)

        remaining = deadline - time.monotonic()
        if remaining <= 0:
            print(
                f"verify-staging-e2e: error: Staging E2E canary timed out after {timeout_s}s "
                f"(run_id={run_id}, last_status={last_status}, dashboard={run_dashboard_url})",
                file=sys.stderr,
            )
            print(
                "verify-staging-e2e: HINT: run deploy/rollback-staging.sh to restore the previous Staging snapshot.",
                file=sys.stderr,
            )
            sys.exit(1)

        time.sleep(min(poll_interval_s, remaining))


if __name__ == "__main__":
    main()
PY
