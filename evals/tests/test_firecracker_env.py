"""Unit tests for `hatchery_evals.firecracker_env` over a mock `/run/hatchery-runner.sock`."""

from __future__ import annotations

import base64
from pathlib import Path
from typing import Any
from uuid import UUID

import httpx
import pytest
from harbor.models.task.config import EnvironmentConfig
from harbor.models.trial.paths import TrialPaths

from hatchery_evals.firecracker_env import (
    HatcheryFirecrackerEnvironment,
    translate_firecracker_command,
    translate_firecracker_path,
)


def test_firecracker_virtual_path_and_command_translation() -> None:
    assert translate_firecracker_path("/workspace") == "/work/workspace"
    assert translate_firecracker_path("/workspace/foo/bar.go") == "/work/workspace/foo/bar.go"
    assert translate_firecracker_path("/scratch") == "/work/scratch"
    assert translate_firecracker_path("/scratch/demo/demo.md") == "/work/scratch/demo/demo.md"
    assert translate_firecracker_path("/logs/agent/trajectory.json") == (
        "/work/.hatchery/harbor/logs/agent/trajectory.json"
    )
    assert translate_firecracker_path("/dev/shm/.hatchery-agy-token") == (
        "/work/.hatchery/harbor/shm/.hatchery-agy-token"
    )

    cmd = "cat /dev/shm/.hatchery-prompt.txt && ls /workspace /logs/verifier"
    translated = translate_firecracker_command(cmd)
    assert "/work/.hatchery/harbor/shm/.hatchery-prompt.txt" in translated
    assert "/work/workspace" in translated
    assert "/work/.hatchery/harbor/logs/verifier" in translated


@pytest.mark.asyncio
async def test_firecracker_environment_lifecycle_over_runner_api(tmp_path: Path) -> None:
    env_dir = tmp_path / "task" / "environment"
    seed_ws = env_dir / "testdata" / "workspace"
    seed_ws.mkdir(parents=True)
    (seed_ws / "AGENTS.md").write_text("# FC Rules\n", encoding="utf-8")

    inbox_dir = tmp_path / "inbox"
    inbox_dir.mkdir()

    trial_paths = TrialPaths(trial_dir=tmp_path / "trial")
    trial_paths.mkdir()

    submitted_jobs: dict[str, dict[str, Any]] = {}
    poll_counts: dict[str, int] = {}
    busy_once = {"triggered": False}

    def handler(request: httpx.Request) -> httpx.Response:
        path = request.url.path
        if request.method == "PUT" and path.startswith("/jobs/"):
            job_id = path.split("/")[2]
            if not busy_once["triggered"]:
                busy_once["triggered"] = True
                return httpx.Response(409, text="sandbox runner is busy")
            body = httpx.Request(request.method, request.url, content=request.content).read()
            import json

            req_json = json.loads(body.decode("utf-8"))
            submitted_jobs[job_id] = req_json
            poll_counts[job_id] = 0
            return httpx.Response(
                200,
                json={"job_id": job_id, "state": "running", "stage": "run"},
            )

        if request.method == "GET" and "/artifacts/" in path:
            _, _, job_id, _, art_name = path.split("/")
            cmd = submitted_jobs[job_id]["command"]
            if art_name == "stdout.log":
                if "base64 <" in cmd:
                    return httpx.Response(
                        200,
                        text=base64.b64encode(b"downloaded-content").decode("ascii"),
                    )
                return httpx.Response(200, text=f"ok:{job_id}")
            return httpx.Response(200, text="")

        if request.method == "GET" and path.startswith("/jobs/"):
            job_id = path.split("/")[2]
            poll_counts[job_id] = poll_counts.get(job_id, 0) + 1
            return httpx.Response(
                200,
                json={
                    "job_id": job_id,
                    "state": "completed",
                    "stage": "run",
                    "exit_status": 0,
                },
            )

        if request.method == "POST" and path.endswith("/cancel"):
            return httpx.Response(200, json={"state": "cancelled"})

        return httpx.Response(404, text="not found")

    transport = httpx.MockTransport(handler)
    fc_env = HatcheryFirecrackerEnvironment(
        environment_dir=env_dir,
        environment_name="smoke-hello",
        session_id="smoke-hello__env",
        trial_paths=trial_paths,
        task_env_config=EnvironmentConfig(workdir="/workspace"),
        inbox_dir=str(inbox_dir),
        poll_interval_sec=0.01,
        transport=transport,
    )
    fc_env.context_id = UUID("11111111-2222-3333-4444-555555555555")
    fc_env._trial_uuid = str(fc_env.context_id)

    await fc_env.start(force_build=False)
    first_id = "11111111-2222-3333-4444-555555555555-eval-1"
    assert first_id in submitted_jobs
    assert submitted_jobs[first_id]["bundle"].endswith(".tar.gz")

    # Exec with agy automatically injects ["agy"] credentials and chains resume_from!
    res = await fc_env.exec("agy --version", env={"FOO": "bar", "HATCHERY_SCRATCH_DIR": "/scratch"})
    assert res.return_code == 0
    second_id = "11111111-2222-3333-4444-555555555555-eval-2"
    assert submitted_jobs[second_id]["resume_from"] == first_id
    assert submitted_jobs[second_id]["credentials"] == ["agy"]
    assert "export HATCHERY_SCRATCH_DIR=/work/scratch" in submitted_jobs[second_id]["command"]

    local_src = tmp_path / "hello.txt"
    local_src.write_text("hi", encoding="utf-8")
    await fc_env.upload_file(local_src, "/workspace/hello.txt")

    local_dst = tmp_path / "out.txt"
    await fc_env.download_file("/workspace/hello.txt", local_dst)
    assert local_dst.read_bytes() == b"downloaded-content"

    up_dir = tmp_path / "up_dir"
    up_dir.mkdir()
    (up_dir / "nested.txt").write_text("nested", encoding="utf-8")
    await fc_env.upload_dir(up_dir, "/runtime/skills/demo")

    dl_dir = tmp_path / "dl_dir"
    # Non-tar base64 output returns early or let's verify empty download_dir succeeds cleanly.
    fc_env._custom_transport = httpx.MockTransport(
        lambda req: (
            httpx.Response(
                200,
                json={"job_id": "j", "state": "completed", "stage": "run", "exit_status": 0},
            )
            if "/artifacts/" not in req.url.path
            else httpx.Response(200, text="")
        )
    )
    await fc_env.download_dir("/logs/verifier", dl_dir)
    assert dl_dir.is_dir()

    await fc_env.stop(delete=True)
    assert not list(inbox_dir.glob("*.tar.gz"))

    empty_env_dir = tmp_path / "empty_env"
    empty_env_dir.mkdir()
    with pytest.raises(FileNotFoundError):
        HatcheryFirecrackerEnvironment(
            environment_dir=empty_env_dir,
            environment_name="bad",
            session_id="bad__env",
            trial_paths=trial_paths,
            task_env_config=EnvironmentConfig(),
        )
