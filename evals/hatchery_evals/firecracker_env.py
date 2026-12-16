"""Optional Harbor BaseEnvironment backed by Hatchery's Firecracker runner socket.

Wraps `/run/hatchery-runner.sock` (`PUT /jobs/<id>`, `GET /jobs/<id>`,
`POST /jobs/<id>/cancel`, `GET /jobs/<id>/artifacts/{stdout.log,stderr.log,workspace.tar.gz}`)
so Harbor tasks can be re-verified on exact production Firecracker microVMs
(`--env hatchery_evals.firecracker_env:HatcheryFirecrackerEnvironment --n-concurrent 1`).
"""

from __future__ import annotations

import asyncio
import base64
import posixpath
import re
import shlex
import shutil
import subprocess
import sys
import tarfile
import tempfile
import uuid
from pathlib import Path
from typing import Any, ClassVar, override

import httpx
from harbor.environments.base import BaseEnvironment, ExecResult
from harbor.environments.capabilities import EnvironmentCapabilities
from harbor.environments.options import EnvironmentOptions
from pydantic import Field

DEFAULT_RUNNER_SOCKET = "/run/hatchery-runner.sock"
DEFAULT_RUNNER_INBOX = "/var/lib/hatchery-firecracker/inbox"

_GUEST_WORK_ROOT = "/work/workspace"
_GUEST_SCRATCH_ROOT = "/work/scratch"
_GUEST_HARBOR_ROOT = "/work/.hatchery/harbor"

_SANDBOX_SHM_PREFIX = posixpath.join(posixpath.sep, "dev", "shm")

_VIRTUAL_PATH_PREFIXES: tuple[tuple[str, str], ...] = (
    ("/workspace", _GUEST_WORK_ROOT),
    ("/scratch", _GUEST_SCRATCH_ROOT),
    ("/logs", f"{_GUEST_HARBOR_ROOT}/logs"),
    ("/tests", f"{_GUEST_HARBOR_ROOT}/tests"),
    ("/installed-agent", f"{_GUEST_HARBOR_ROOT}/installed-agent"),
    ("/runtime/skills", f"{_GUEST_HARBOR_ROOT}/skills"),
    ("/runtime", _GUEST_HARBOR_ROOT),
    (_SANDBOX_SHM_PREFIX, f"{_GUEST_HARBOR_ROOT}/shm"),
)


class FirecrackerEnvironmentOptions(EnvironmentOptions):
    """User-facing `--ek key=value` options for `HatcheryFirecrackerEnvironment`."""

    socket_path: str = Field(
        default=DEFAULT_RUNNER_SOCKET,
        description="Unix domain socket path for hatchery-runner.",
    )
    inbox_dir: str = Field(
        default=DEFAULT_RUNNER_INBOX,
        description="Host inbox directory where hatchery-runner reads workspace tar.gz bundles.",
    )
    poll_interval_sec: float = Field(
        default=1.0,
        description="Status poll interval in seconds while waiting for a microVM step.",
    )
    stage_slug: str = Field(
        default="eval",
        description="Stage slug embedded in runner StepJobID (<uuid>-<stage>-<cycle>).",
    )
    inject_agy_credential: bool = Field(
        default=True,
        description="Include 'agy' in runner job credentials when invoking agy commands.",
    )


def translate_firecracker_path(path: str) -> str:
    """Translate standard Harbor container paths to writable Firecracker `/work` paths."""
    norm = posixpath.normpath(path) if path.startswith("/") else path
    for virtual_prefix, guest_prefix in _VIRTUAL_PATH_PREFIXES:
        if norm == virtual_prefix:
            return guest_prefix
        if norm.startswith(virtual_prefix + "/"):
            suffix = norm[len(virtual_prefix) + 1 :]
            return posixpath.join(guest_prefix, suffix)
    return path


def translate_firecracker_command(command: str) -> str:
    """Rewrite virtual container paths in shell commands to Firecracker guest paths."""
    out = command
    for virtual_prefix, guest_prefix in _VIRTUAL_PATH_PREFIXES:
        pattern = re.compile(rf"(?<![A-Za-z0-9_.-]){re.escape(virtual_prefix)}(?=$|[/\s\"'`;|&><)])")
        out = pattern.sub(guest_prefix, out)
    return out


class HatcheryFirecrackerEnvironment(BaseEnvironment):
    """Harbor environment provider executing steps on `/run/hatchery-runner.sock`."""

    options_model: ClassVar[type[EnvironmentOptions]] = FirecrackerEnvironmentOptions
    options: FirecrackerEnvironmentOptions

    def __init__(
        self,
        *args: Any,
        transport: httpx.AsyncBaseTransport | None = None,
        **kwargs: Any,
    ) -> None:
        super().__init__(*args, **kwargs)
        raw_uuid = str(self.context_id).lower() if self.context_id else str(uuid.uuid4())
        self._trial_uuid = raw_uuid
        self._step_counter = 0
        self._last_job_id: str | None = None
        self._active_job_id: str | None = None
        self._staged_bundle_name: str | None = None
        self._custom_transport = transport

    @staticmethod
    @override
    def type() -> str:
        return "hatchery-firecracker"

    @property
    @override
    def capabilities(self) -> EnvironmentCapabilities:
        return EnvironmentCapabilities(
            ssh=False,
            gpus=False,
            tpus=False,
            disable_internet=False,
            mounted=False,
            docker_compose=False,
        )

    @override
    def _validate_definition(self) -> None:
        dockerfile = self.environment_dir / "Dockerfile"
        ws_dir = self._discover_seed_workspace_dir()
        if not dockerfile.is_file() and ws_dir is None and not self.task_env_config.docker_image:
            raise FileNotFoundError(f"Expected Dockerfile or testdata/workspace in {self.environment_dir}")

    def _discover_seed_workspace_dir(self) -> Path | None:
        candidates = (
            self.environment_dir / "testdata" / "workspace",
            self.environment_dir.parent / "testdata" / "workspace",
            self.environment_dir / "workspace",
        )
        for cand in candidates:
            if cand.is_dir():
                return cand
        return None

    def _build_http_client(self) -> httpx.AsyncClient:
        transport = self._custom_transport or httpx.AsyncHTTPTransport(uds=self.options.socket_path)
        return httpx.AsyncClient(
            transport=transport,
            base_url="http://runner",
            timeout=30.0,
        )

    def _next_job_id(self) -> str:
        self._step_counter += 1
        slug = re.sub(r"[^a-z0-9-]", "-", self.options.stage_slug.lower()).strip("-") or "eval"
        if not slug[0].isalpha():
            slug = f"e-{slug}"
        slug = slug[:32]
        return f"{self._trial_uuid}-{slug}-{self._step_counter}"

    def _stage_seed_bundle(self) -> str | None:
        seed_dir = self._discover_seed_workspace_dir()
        if seed_dir is None:
            return None

        bundle_name = f"harbor-{self._trial_uuid}.tar.gz"
        with tempfile.TemporaryDirectory(prefix="hatchery-fc-bundle-") as tmp_dir:
            local_tar = Path(tmp_dir) / bundle_name
            with tarfile.open(local_tar, "w:gz") as tf:
                for item in sorted(seed_dir.iterdir()):
                    tf.add(item, arcname=item.name)

            inbox_target = Path(self.options.inbox_dir) / bundle_name
            try:
                inbox_target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(local_tar, inbox_target)
                inbox_target.chmod(0o644)
            except PermissionError:
                if not sys.platform.startswith("linux"):
                    raise
                subprocess.run(
                    ["sudo", "-n", "install", "-m", "0644", str(local_tar), str(inbox_target)],
                    check=True,
                    timeout=10,
                )

        self._staged_bundle_name = bundle_name
        return bundle_name

    def _remove_staged_bundle(self) -> None:
        if not self._staged_bundle_name:
            return
        inbox_target = Path(self.options.inbox_dir) / self._staged_bundle_name
        try:
            inbox_target.unlink(missing_ok=True)
        except PermissionError:
            if sys.platform.startswith("linux"):
                subprocess.run(
                    ["sudo", "-n", "rm", "-f", str(inbox_target)],
                    check=False,
                    timeout=5,
                )
        self._staged_bundle_name = None

    async def _run_microvm_step(
        self,
        command: str,
        *,
        bundle: str | None = None,
        credentials: list[str] | None = None,
        timeout_sec: int | None = None,
    ) -> tuple[dict[str, Any], str, str]:
        job_id = self._next_job_id()
        request_body: dict[str, Any] = {"command": command}
        if bundle:
            request_body["bundle"] = bundle
        elif self._last_job_id:
            request_body["resume_from"] = self._last_job_id
        if credentials:
            request_body["credentials"] = credentials

        async with self._build_http_client() as client:
            self._active_job_id = job_id
            try:
                status_data = await self._submit_and_wait(
                    client,
                    job_id=job_id,
                    request_body=request_body,
                    timeout_sec=timeout_sec,
                )
                stdout = await self._fetch_artifact_text(client, job_id, "stdout.log")
                stderr = await self._fetch_artifact_text(client, job_id, "stderr.log")
            except asyncio.CancelledError:
                await self._cancel_job_best_effort(client, job_id)
                raise
            finally:
                self._active_job_id = None

        self._last_job_id = job_id
        return status_data, stdout, stderr

    async def _submit_and_wait(
        self,
        client: httpx.AsyncClient,
        *,
        job_id: str,
        request_body: dict[str, Any],
        timeout_sec: int | None,
    ) -> dict[str, Any]:
        loop = asyncio.get_running_loop()
        deadline = (loop.time() + timeout_sec) if timeout_sec else None

        while True:
            if deadline is not None and loop.time() >= deadline:
                await self._cancel_job_best_effort(client, job_id)
                raise TimeoutError(f"Firecracker job {job_id} timed out after {timeout_sec}s")
            resp = await client.put(f"/jobs/{job_id}", json=request_body)
            if resp.status_code == 200:
                status = resp.json()
                break
            if resp.status_code == 409 and "runner is busy" in resp.text:
                await asyncio.sleep(self.options.poll_interval_sec)
                continue
            raise RuntimeError(
                f"Firecracker runner PUT /jobs/{job_id} failed ({resp.status_code}): {resp.text.strip()}"
            )

        while status.get("state") == "running":
            if deadline is not None and loop.time() >= deadline:
                await self._cancel_job_best_effort(client, job_id)
                raise TimeoutError(f"Firecracker job {job_id} timed out after {timeout_sec}s")
            await asyncio.sleep(self.options.poll_interval_sec)
            poll = await client.get(f"/jobs/{job_id}")
            if poll.status_code != 200:
                raise RuntimeError(
                    f"Firecracker runner GET /jobs/{job_id} failed ({poll.status_code}): {poll.text.strip()}"
                )
            status = poll.json()

        return status

    async def _fetch_artifact_text(
        self,
        client: httpx.AsyncClient,
        job_id: str,
        artifact_name: str,
    ) -> str:
        resp = await client.get(f"/jobs/{job_id}/artifacts/{artifact_name}")
        if resp.status_code == 404:
            return ""
        resp.raise_for_status()
        return resp.text

    async def _cancel_job_best_effort(self, client: httpx.AsyncClient, job_id: str) -> None:
        try:
            await client.post(f"/jobs/{job_id}/cancel")
        except Exception:
            pass

    @override
    async def start(self, force_build: bool) -> None:
        bundle_name = self._stage_seed_bundle()
        init_cmd = (
            "set -eu; "
            f"mkdir -p {_GUEST_SCRATCH_ROOT} "
            f"{_GUEST_HARBOR_ROOT}/logs/agent "
            f"{_GUEST_HARBOR_ROOT}/logs/verifier "
            f"{_GUEST_HARBOR_ROOT}/logs/artifacts "
            f"{_GUEST_HARBOR_ROOT}/tests "
            f"{_GUEST_HARBOR_ROOT}/installed-agent "
            f"{_GUEST_HARBOR_ROOT}/skills "
            f"{_GUEST_HARBOR_ROOT}/shm; "
            "if [ ! -d .git ]; then "
            "git init -q -b main && "
            "git config user.name 'Hatchery Eval' && "
            "git config user.email 'eval@hatchery.local' && "
            "git add -A && "
            "git commit -q --allow-empty -m 'Initial eval workspace'; "
            "fi"
        )
        status, stdout, stderr = await self._run_microvm_step(init_cmd, bundle=bundle_name)
        exit_code = status.get("exit_status")
        if exit_code != 0:
            raise RuntimeError(f"Firecracker workspace initialization failed (exit={exit_code}): {stderr or stdout}")

    @override
    async def stop(self, delete: bool) -> None:
        if self._active_job_id:
            async with self._build_http_client() as client:
                await self._cancel_job_best_effort(client, self._active_job_id)
        self._remove_staged_bundle()

    @override
    async def exec(
        self,
        command: str,
        cwd: str | None = None,
        env: dict[str, str] | None = None,
        timeout_sec: int | None = None,
        user: str | int | None = None,
    ) -> ExecResult:
        merged_env = self._merge_env(env) or {}
        translated_cmd = translate_firecracker_command(command)
        effective_cwd = translate_firecracker_path(cwd or self.task_env_config.workdir or "/workspace")

        script_parts: list[str] = []
        for key, val in merged_env.items():
            if re.match(r"^[A-Za-z_][A-Za-z0-9_]*$", key):
                effective_val = translate_firecracker_path(val) if key == "HATCHERY_SCRATCH_DIR" else val
                script_parts.append(f"export {key}={shlex.quote(effective_val)}")
        script_parts.append(f"cd {shlex.quote(effective_cwd)}")
        script_parts.append(translated_cmd)
        full_script = "\n".join(script_parts)

        creds: list[str] | None = None
        if self.options.inject_agy_credential and re.search(r"\bagy\b", translated_cmd):
            creds = ["agy"]

        status, stdout, stderr = await self._run_microvm_step(
            full_script,
            credentials=creds,
            timeout_sec=timeout_sec,
        )
        raw_exit = status.get("exit_status")
        return_code = int(raw_exit) if isinstance(raw_exit, int) else 1
        return ExecResult(
            return_code=return_code,
            stdout=stdout if stdout is not None else status.get("stdout", ""),
            stderr=stderr if stderr is not None else status.get("stderr", ""),
        )

    @override
    async def upload_file(self, source_path: Path | str, target_path: str) -> None:
        data = Path(source_path).read_bytes()
        encoded = base64.b64encode(data).decode("ascii")
        guest_target = translate_firecracker_path(target_path)
        guest_parent = posixpath.dirname(guest_target) or "."
        cmd = (
            f"mkdir -p {shlex.quote(guest_parent)} && "
            f"printf '%s' {shlex.quote(encoded)} | base64 -d > {shlex.quote(guest_target)}"
        )
        res = await self.exec(cmd)
        if res.return_code != 0:
            raise RuntimeError(f"Failed to upload file to {target_path!r} in Firecracker guest: {res.stderr}")

    @override
    async def upload_dir(self, source_dir: Path | str, target_dir: str) -> None:
        src = Path(source_dir)
        with tempfile.TemporaryDirectory(prefix="hatchery-fc-up-") as tmp_dir:
            archive_path = Path(tmp_dir) / "upload.tar.gz"
            with tarfile.open(archive_path, "w:gz") as tf:
                for item in sorted(src.iterdir()):
                    tf.add(item, arcname=item.name)
            encoded = base64.b64encode(archive_path.read_bytes()).decode("ascii")

        guest_target = translate_firecracker_path(target_dir)
        cmd = (
            f"mkdir -p {shlex.quote(guest_target)} && "
            f"printf '%s' {shlex.quote(encoded)} | base64 -d | tar -xzf - -C {shlex.quote(guest_target)}"
        )
        res = await self.exec(cmd)
        if res.return_code != 0:
            raise RuntimeError(f"Failed to upload dir to {target_dir!r} in Firecracker guest: {res.stderr}")

    @override
    async def download_file(self, source_path: str, target_path: Path | str) -> None:
        guest_source = translate_firecracker_path(source_path)
        res = await self.exec(f"base64 < {shlex.quote(guest_source)}")
        if res.return_code != 0:
            raise FileNotFoundError(f"Failed to download {source_path!r} from Firecracker guest: {res.stderr}")
        raw_bytes = base64.b64decode((res.stdout or "").encode("ascii"))
        dst = Path(target_path)
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_bytes(raw_bytes)

    @override
    async def download_dir(self, source_dir: str, target_dir: Path | str) -> None:
        guest_source = translate_firecracker_path(source_dir)
        res = await self.exec(
            f"[ -d {shlex.quote(guest_source)} ] && tar -czf - -C {shlex.quote(guest_source)} . | base64"
        )
        dst = Path(target_dir)
        dst.mkdir(parents=True, exist_ok=True)
        if res.return_code != 0 or not (res.stdout or "").strip():
            return
        raw_bytes = base64.b64decode((res.stdout or "").encode("ascii"))
        with tempfile.TemporaryDirectory(prefix="hatchery-fc-dl-") as tmp_dir:
            archive_path = Path(tmp_dir) / "download.tar.gz"
            archive_path.write_bytes(raw_bytes)
            with tarfile.open(archive_path, "r:gz") as tf:
                tf.extractall(path=dst, filter="data")
