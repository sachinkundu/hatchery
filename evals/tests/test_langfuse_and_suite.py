"""Unit tests for `hatchery_evals.langfuse_reporter` and `hatchery_evals.suite` A/B gating."""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

import httpx
import pytest

from hatchery_evals.atif_converter import convert_stream_to_atif, write_atif_file
from hatchery_evals.langfuse_reporter import (
    DEFAULT_DATASET_NAME,
    LangfuseConfig,
    LangfuseReporter,
    TrialEvalRecord,
    discover_tasks,
)
from hatchery_evals.suite import (
    build_cli_parser,
    build_harbor_run_command,
    collect_job_trial_records,
    evaluate_ab_scorecard,
    render_scorecard_markdown,
    run_cli,
)


def _create_fake_job_dir(
    root: Path,
    job_name: str,
    trials: list[dict[str, Any]],
) -> Path:
    job_dir = root / job_name
    job_dir.mkdir(parents=True, exist_ok=True)
    (job_dir / "result.json").write_text(
        json.dumps({"id": "00000000-0000-0000-0000-000000000001", "n_total_trials": len(trials)}),
        encoding="utf-8",
    )

    for idx, spec in enumerate(trials, start=1):
        task_id = spec["task_id"]
        trial_name = f"{task_id}__trial{idx}"
        t_dir = job_dir / trial_name
        (t_dir / "agent").mkdir(parents=True)
        (t_dir / "verifier").mkdir(parents=True)

        events = [
            {
                "event": "step_update",
                "step_update": {
                    "step_index": 1,
                    "state": "DONE",
                    "step_type": "tool",
                    "tool_name": "read_file",
                    "duration_seconds": 0.4,
                    "tool_info": {
                        "name": "read_file",
                        "parameters": {"Path": "/workspace/AGENTS.md"},
                        "output": "rules",
                    },
                },
            },
            {
                "event": "result",
                "result": {
                    "conversation_id": f"conv-{trial_name}",
                    "status": "SUCCESS",
                    "response": "Completed task.",
                    "duration_seconds": spec.get("duration", 2.5),
                    "usage": {
                        "input_tokens": spec.get("input_tokens", 500),
                        "output_tokens": spec.get("output_tokens", 100),
                        "cache_read_tokens": spec.get("cached_tokens", 0),
                    },
                },
            },
        ]
        _, atif_doc = convert_stream_to_atif("\n".join(json.dumps(e) for e in events))
        write_atif_file(t_dir / "agent" / "trajectory.json", atif_doc)

        reward = float(spec["reward"])
        (t_dir / "verifier" / "reward.txt").write_text(f"{reward:.4f}\n", encoding="utf-8")
        (t_dir / "verifier" / "reward.json").write_text(
            json.dumps({"reward": reward, "skills_routing_ok": spec.get("skills_ok", 1.0)}),
            encoding="utf-8",
        )
        (t_dir / "result.json").write_text(
            json.dumps(
                {
                    "task_name": task_id,
                    "trial_name": trial_name,
                    "agent_info": {
                        "name": "agy",
                        "version": "1.2.6",
                        "model_info": {"name": "gemini-3-flash"},
                    },
                    "verifier_result": {
                        "rewards": {
                            "reward": reward,
                            "skills_routing_ok": spec.get("skills_ok", 1.0),
                        }
                    },
                    "exception_info": ({"exception_type": spec["exception"]} if spec.get("exception") else None),
                }
            ),
            encoding="utf-8",
        )
    return job_dir


def test_discover_smoke_hello_task_and_build_harbor_command(tmp_path: Path) -> None:
    tasks_dir = Path(__file__).resolve().parents[1] / "tasks"
    tasks = discover_tasks(tasks_dir)
    ids = [t.task_id for t in tasks]
    assert "smoke-hello" in ids

    smoke = next(t for t in tasks if t.task_id == "smoke-hello")
    assert smoke.tier == "smoke"
    assert smoke.target_artifact == "AGENTS.md"

    cmd = build_harbor_run_command(
        tasks=[smoke],
        tasks_root=tasks_dir,
        jobs_dir=tmp_path / "jobs",
        job_name="smoke-test",
        env_backend="firecracker",
        model="gemini-3-flash",
        agents_md_path=tmp_path / "AGENTS.md",
        design_system_path=tmp_path / "docs" / "design-system.md",
        harbor_executable="/usr/local/bin/harbor",
    )
    assert "--agent" in cmd
    assert "hatchery_evals.agy_agent:AgyAgent" in cmd
    assert "hatchery_evals.firecracker_env:HatcheryFirecrackerEnvironment" in cmd
    assert any(arg.startswith("design_system_path=") for arg in cmd)
    assert "--n-concurrent" in cmd
    assert cmd[cmd.index("--n-concurrent") + 1] == "1"

    default_cmd = build_harbor_run_command(
        tasks=[smoke],
        tasks_root=tasks_dir,
        jobs_dir=tmp_path / "jobs",
        job_name="default-model-test",
        harbor_executable="/usr/local/bin/harbor",
    )
    assert default_cmd[default_cmd.index("--model") + 1] == "gemini-4-neon-high"
    parser = build_cli_parser()
    assert parser.parse_args(["run"]).model == "gemini-4-neon-high"
    assert parser.parse_args(["compare", "--baseline", "main", "--candidate", "HEAD"]).model == "gemini-4-neon-high"


def test_discover_all_15_tiered_eval_tasks() -> None:
    tasks_dir = Path(__file__).resolve().parents[1] / "tasks"
    all_tasks = discover_tasks(tasks_dir)
    by_tier: dict[str, list[str]] = {}
    for task in all_tasks:
        by_tier.setdefault(task.tier, []).append(task.task_id)
        assert (task.task_dir / "task.toml").is_file()
        assert (task.task_dir / "instruction.md").is_file()
        assert (task.task_dir / "environment" / "Dockerfile").is_file()
        assert (task.task_dir / "tests" / "test.sh").is_file()

    assert len(by_tier.get("A", [])) == 5
    assert len(by_tier.get("B", [])) == 5
    assert len(by_tier.get("C", [])) == 5
    assert len(all_tasks) == 16
    assert "tier-a-negative-non-ios-and-non-ui-fastpath" in by_tier["A"]
    assert "tier-b-ios-design-token-and-motion-contract" in by_tier["B"]
    assert "tier-c-ios-demo-verifier-design-drift" in by_tier["C"]


def test_langfuse_v4_reporter_endpoints_and_otel_headers() -> None:
    tasks_dir = Path(__file__).resolve().parents[1] / "tasks"
    tasks = discover_tasks(tasks_dir, task_names=["smoke-hello"])
    assert len(tasks) == 1

    calls: list[tuple[str, str, dict[str, Any], dict[str, str]]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content.decode("utf-8")) if request.content else {}
        calls.append((request.method, request.url.path, body, dict(request.headers)))

        if request.method == "GET" and request.url.path.startswith("/api/public/v2/datasets/"):
            return httpx.Response(404, json={"message": "Not found"})
        if request.method == "POST" and request.url.path == "/api/public/v2/datasets":
            return httpx.Response(
                200,
                json={"id": "ds-123", "projectId": "proj-hatchery", "name": body["name"]},
            )
        if request.method == "POST" and request.url.path == "/api/public/dataset-items":
            return httpx.Response(200, json={"id": body["id"], "datasetId": "ds-123"})
        if request.method == "POST" and request.url.path == "/api/public/otel/v1/traces":
            return httpx.Response(200, json={})
        if request.method == "POST" and request.url.path == "/api/public/dataset-run-items":
            # Enforce Langfuse v4's strict Zod schema keys!
            allowed = {
                "runName",
                "runDescription",
                "metadata",
                "datasetItemId",
                "observationId",
                "traceId",
                "datasetVersion",
                "createdAt",
            }
            assert set(body.keys()) <= allowed
            assert body.get("traceId") and body.get("observationId")
            return httpx.Response(200, json={"id": "dri-1", "datasetRunId": "run-uuid-1"})
        if request.method == "POST" and request.url.path == "/api/public/scores":
            return httpx.Response(200, json={"id": body.get("id", "score-1")})
        return httpx.Response(200, json={"status": "OK"})

    cfg = LangfuseConfig(
        base_url="http://127.0.0.1:8094",
        public_key="pk-test",
        secret_key="sk-test",
    )
    record = TrialEvalRecord(
        task_id="smoke-hello",
        trial_name="smoke-hello__1",
        tier="smoke",
        instruction="Read AGENTS.md",
        reward=1.0,
        passed=True,
        skills_routing_ok=1.0,
        tool_calls=2,
        tool_errors=0,
        input_tokens=300,
        output_tokens=80,
        total_tokens=380,
        duration_seconds=4.2,
        model_name="gemini-3-flash",
        skills_read=[],
        instructions_read=["AGENTS.md"],
        final_output="All tests pass.",
    )

    with LangfuseReporter(cfg, dataset_name=DEFAULT_DATASET_NAME, transport=httpx.MockTransport(handler)) as reporter:
        report = reporter.report_run(
            run_name="baseline-abc",
            trials=[record],
            tasks_by_id={"smoke-hello": tasks[0]},
            run_description="Unit test run",
        )
        cmp_url = reporter.build_compare_url(report.project_id, report.dataset_id, "run-uuid-1", "run-uuid-2")

    assert report.dataset_id == "ds-123"
    assert report.project_id == "proj-hatchery"
    assert len(report.dataset_run_id) == 16
    assert "runs=run-uuid-1&runs=run-uuid-2" in cmp_url

    otel_calls = [c for c in calls if c[1] == "/api/public/otel/v1/traces"]
    assert len(otel_calls) == 1
    assert otel_calls[0][3].get("x-langfuse-ingestion-version") == "4"
    root_attrs = {
        a["key"]: a["value"].get("stringValue")
        for a in otel_calls[0][2]["resourceSpans"][0]["scopeSpans"][0]["spans"][0]["attributes"]
    }
    assert root_attrs["langfuse.experiment.id"] == report.dataset_run_id
    assert root_attrs["langfuse.experiment.name"] == "baseline-abc"
    assert root_attrs["langfuse.experiment.dataset.id"] == "ds-123"
    assert root_attrs["langfuse.experiment.item.id"] == "hatchery-agent-evals:smoke-hello"

    score_names = {c[2]["name"] for c in calls if c[1] == "/api/public/scores"}
    assert score_names == {
        "reward",
        "pass",
        "skills_routing_ok",
        "tool_errors",
        "total_tokens",
        "duration_seconds",
    }


def test_ab_scorecard_gating_rules_and_cli_compare(tmp_path: Path) -> None:
    base_dir = _create_fake_job_dir(
        tmp_path,
        "base_job",
        [
            {"task_id": "task-1", "reward": 1.0, "input_tokens": 500, "output_tokens": 100},
            {"task_id": "task-2", "reward": 0.0, "input_tokens": 500, "output_tokens": 100},
        ],
    )
    cand_pass_dir = _create_fake_job_dir(
        tmp_path,
        "cand_pass_job",
        [
            {"task_id": "task-1", "reward": 1.0, "input_tokens": 520, "output_tokens": 110},
            {"task_id": "task-2", "reward": 1.0, "input_tokens": 510, "output_tokens": 100},
            {"task_id": "task-new", "reward": 1.0, "input_tokens": 400, "output_tokens": 80},
        ],
    )

    out_dir = tmp_path / "scorecard_out"
    rc = run_cli(
        [
            "compare",
            "--baseline",
            "main",
            "--candidate",
            "compound/2026-12-08",
            "--baseline-job-dir",
            str(base_dir),
            "--candidate-job-dir",
            str(cand_pass_dir),
            "--output-dir",
            str(out_dir),
            "--no-langfuse",
            "--fail-on-gate",
        ]
    )
    assert rc == 0
    scorecard = json.loads((out_dir / "scorecard.json").read_text(encoding="utf-8"))
    assert scorecard["passed"] is True
    assert scorecard["regressions"] == []
    assert len(scorecard["improvements"]) == 2
    assert scorecard["median_token_delta_pct"] <= 15.0
    assert "PASS" in (out_dir / "scorecard.md").read_text(encoding="utf-8")

    # Case 2: Regression on baseline-passing task-1 -> FAIL
    base_records = collect_job_trial_records(base_dir)
    cand_reg_dir = _create_fake_job_dir(
        tmp_path,
        "cand_reg_job",
        [
            {"task_id": "task-1", "reward": 0.0, "input_tokens": 500, "output_tokens": 100},
            {"task_id": "task-2", "reward": 0.0, "input_tokens": 500, "output_tokens": 100},
        ],
    )
    reg_card = evaluate_ab_scorecard(
        baseline_records=base_records,
        candidate_records=collect_job_trial_records(cand_reg_dir),
        baseline_ref="main",
        candidate_ref="bad-branch",
        baseline_run_name="b1",
        candidate_run_name="c1",
    )
    assert reg_card["passed"] is False
    assert len(reg_card["regressions"]) == 1

    # Case 3: Newly added task scores < 1.0 -> FAIL
    cand_new_fail_dir = _create_fake_job_dir(
        tmp_path,
        "cand_new_fail_job",
        [
            {"task_id": "task-1", "reward": 1.0, "input_tokens": 500, "output_tokens": 100},
            {"task_id": "task-2", "reward": 0.0, "input_tokens": 500, "output_tokens": 100},
            {"task_id": "task-new", "reward": 0.5, "input_tokens": 400, "output_tokens": 100},
        ],
    )
    new_fail_card = evaluate_ab_scorecard(
        baseline_records=base_records,
        candidate_records=collect_job_trial_records(cand_new_fail_dir),
        baseline_ref="main",
        candidate_ref="partial-new-task",
        baseline_run_name="b1",
        candidate_run_name="c2",
    )
    assert new_fail_card["passed"] is False
    assert len(new_fail_card["new_task_failures"]) == 1

    # Case 4: Median token bloat > +15.0% -> FAIL
    cand_bloat_dir = _create_fake_job_dir(
        tmp_path,
        "cand_bloat_job",
        [
            {"task_id": "task-1", "reward": 1.0, "input_tokens": 800, "output_tokens": 200},
            {"task_id": "task-2", "reward": 0.0, "input_tokens": 800, "output_tokens": 200},
        ],
    )
    bloat_card = evaluate_ab_scorecard(
        baseline_records=base_records,
        candidate_records=collect_job_trial_records(cand_bloat_dir),
        baseline_ref="main",
        candidate_ref="bloated-agents-md",
        baseline_run_name="b1",
        candidate_run_name="c3",
    )
    assert bloat_card["passed"] is False
    assert bloat_card["median_token_delta_pct"] > 15.0
    md = render_scorecard_markdown(bloat_card)
    assert "FAIL" in md
    assert "exceeds +15.00% threshold" in md


def test_langfuse_config_from_env_child_otel_spans_and_run_subcommands(
    tmp_path: Path,
    monkeypatch: Any,
) -> None:
    # 1. LangfuseConfig.from_env resolution order (env, CREDENTIALS_DIRECTORY, file fallback, None)
    assert (
        LangfuseConfig.from_env(
            {
                "HATCHERY_LANGFUSE_PUBLIC_KEY_FILE": str(tmp_path / "none1"),
                "HATCHERY_LANGFUSE_SECRET_KEY_FILE": str(tmp_path / "none2"),
            }
        )
        is None
    )

    cred_dir = tmp_path / "creds"
    cred_dir.mkdir()
    (cred_dir / "langfuse-public-key").write_text("pk-cred\n", encoding="utf-8")
    (cred_dir / "langfuse-secret-key").write_text("sk-cred\n", encoding="utf-8")
    from_cred = LangfuseConfig.from_env(
        {
            "CREDENTIALS_DIRECTORY": str(cred_dir),
            "HATCHERY_LANGFUSE_BASE_URL": "http://127.0.0.1:8094/",
        }
    )
    assert from_cred is not None
    assert from_cred.public_key == "pk-cred"
    assert from_cred.base_url == "http://127.0.0.1:8094"

    # 2. OTLP child spans from ATIF trajectory + health_check + sync_tasks
    events = [
        {
            "event": "step_update",
            "step_update": {
                "step_index": 1,
                "state": "DONE",
                "step_type": "tool",
                "tool_name": "run_command",
                "duration_seconds": 0.5,
                "tool_info": {
                    "name": "run_command",
                    "parameters": {"CommandLine": "go test ./..."},
                    "output": "Command exited with code 1",
                },
            },
        },
        {
            "event": "step_update",
            "step_update": {
                "step_index": 2,
                "state": "DONE",
                "step_type": "agent_response",
                "text_delta": "Fixed it.",
                "duration_seconds": 0.7,
                "usage": {"input_tokens": 100, "output_tokens": 30},
            },
        },
    ]
    _, atif_doc = convert_stream_to_atif("\n".join(json.dumps(e) for e in events))

    captured_otel: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/api/public/health":
            return httpx.Response(200, json={"status": "OK"})
        if request.method == "GET" and request.url.path.startswith("/api/public/v2/datasets/"):
            return httpx.Response(200, json={"id": "ds-existing", "projectId": "proj-1"})
        if request.url.path == "/api/public/dataset-items":
            body = json.loads(request.content.decode("utf-8"))
            return httpx.Response(200, json={"id": body["id"]})
        if request.url.path == "/api/public/otel/v1/traces":
            body = json.loads(request.content.decode("utf-8"))
            captured_otel.append(body)
            return httpx.Response(200, json={})
        if request.url.path == "/api/public/dataset-run-items":
            return httpx.Response(200, json={"id": "dri-2", "datasetRunId": "run-2"})
        if request.url.path == "/api/public/scores":
            return httpx.Response(200, json={"id": "s-2"})
        return httpx.Response(200, json={})

    tasks_dir = Path(__file__).resolve().parents[1] / "tasks"
    tasks = discover_tasks(tasks_dir, tiers=["smoke"])

    with LangfuseReporter(from_cred, transport=httpx.MockTransport(handler)) as reporter:
        assert reporter.health_check()["status"] == "OK"
        ds_id, proj_id, item_ids = reporter.sync_tasks(tasks)
        assert ds_id == "ds-existing" and proj_id == "proj-1" and len(item_ids) == 1

        rec_with_atif = TrialEvalRecord(
            task_id="smoke-hello",
            trial_name="smoke-hello__atif",
            tier="smoke",
            reward=0.0,
            passed=False,
            exception_type="NonZeroAgentExitCodeError",
            atif_trajectory=atif_doc,
        )
        reporter.report_run(run_name="with-children", trials=[rec_with_atif])

    assert len(captured_otel) == 1
    spans = captured_otel[0]["resourceSpans"][0]["scopeSpans"][0]["spans"]
    # 1 root agent span + 1 tool span + 1 generation span = 3 spans!
    assert len(spans) == 3

    # 3. `run` CLI subcommand over a multi-sample job dir + materialize_target_ref on a repo checkout
    multi_sample_job = _create_fake_job_dir(
        tmp_path,
        "multi_job",
        [
            {"task_id": "smoke-hello", "reward": 1.0, "input_tokens": 200, "output_tokens": 50},
            {"task_id": "smoke-hello", "reward": 1.0, "input_tokens": 220, "output_tokens": 60},
        ],
    )
    run_out = tmp_path / "run_summary_out"
    rc_run = run_cli(
        [
            "run",
            "--tasks-dir",
            str(tasks_dir),
            "--from-job-dir",
            str(multi_sample_job),
            "--run-name",
            "smoke-multi",
            "--output-dir",
            str(run_out),
            "--no-langfuse",
        ]
    )
    assert rc_run == 0
    assert (run_out / "summary.json").is_file()
    assert "smoke-hello" in (run_out / "summary.md").read_text(encoding="utf-8")

    # Test materialize_target_ref + subprocess execution path in execute_harbor_suite
    from hatchery_evals.suite import execute_harbor_suite, materialize_target_ref

    fake_repo = tmp_path / "fake_repo"
    (fake_repo / "openspec").mkdir(parents=True)
    (fake_repo / "prompts").mkdir()
    (fake_repo / ".agents" / "skills" / "demo-skill").mkdir(parents=True)
    (fake_repo / "AGENTS.md").write_text("# Fake", encoding="utf-8")
    (fake_repo / "openspec" / "config.yaml").write_text("schema: spec\n", encoding="utf-8")
    (fake_repo / ".agents" / "skills" / "demo-skill" / "SKILL.md").write_text("# Skill", encoding="utf-8")

    def fake_subprocess_run(cmd: list[str], **kwargs: Any) -> Any:
        class _Proc:
            returncode = 0

        if cmd[:3] == ["docker", "image", "inspect"]:
            return _Proc()
        j_dir = Path(cmd[cmd.index("--jobs-dir") + 1])
        j_name = cmd[cmd.index("--job-name") + 1]
        _create_fake_job_dir(j_dir, j_name, [{"task_id": "smoke-hello", "reward": 1.0}])
        return _Proc()

    monkeypatch.setattr("hatchery_evals.suite.subprocess.run", fake_subprocess_run)
    with materialize_target_ref(str(fake_repo)) as cand_target:
        assert cand_target.agents_md_path == (fake_repo / "AGENTS.md").resolve()
        job_dir, _, exec_records = execute_harbor_suite(
            tasks_dir=tasks_dir,
            task_names=["smoke-hello"],
            jobs_dir=tmp_path / "exec_jobs",
            run_name="mock-exec",
            target=cand_target,
        )
    assert job_dir.is_dir() and len(exec_records) == 1


def test_ab_scorecard_rejects_vacuous_zero_pass_exceptions_and_zero_tokens() -> None:
    # 1. Exact 0/8 -> 0/8 Docker RuntimeError crash scenario from Dec 10-11 audit
    crashed_base = [
        TrialEvalRecord(
            task_id=f"task-{i}",
            trial_name=f"task-{i}__1",
            tier="B",
            reward=0.0,
            passed=False,
            total_tokens=0,
            exception_type="RuntimeError",
        )
        for i in range(1, 5)
    ]
    crashed_cand = [
        TrialEvalRecord(
            task_id=f"task-{i}",
            trial_name=f"task-{i}__1",
            tier="B",
            reward=0.0,
            passed=False,
            total_tokens=0,
            exception_type="RuntimeError",
        )
        for i in range(1, 5)
    ]
    crashed_card = evaluate_ab_scorecard(
        baseline_records=crashed_base,
        candidate_records=crashed_cand,
        baseline_ref="baseline",
        candidate_ref="candidate",
        baseline_run_name="b-crash",
        candidate_run_name="c-crash",
    )
    assert crashed_card["passed"] is False
    assert len(crashed_card["trial_exceptions"]) == 8
    assert crashed_card["summary"]["baseline_exceptions"] == 4
    assert crashed_card["summary"]["candidate_exceptions"] == 4
    joined = " | ".join(crashed_card["gate_reasons"])
    assert "trial exception" in joined
    assert "Baseline passed 0/4" in joined
    assert "Zero total tokens" in joined
    md = render_scorecard_markdown(crashed_card)
    assert "**FAIL**" in md
    assert "Trial Exceptions" in md

    # 2. Candidate-only exception on a non-passing baseline task still fails closed
    base_one_pass = [
        TrialEvalRecord(task_id="t1", trial_name="t1__1", tier="A", reward=1.0, passed=True, total_tokens=500),
        TrialEvalRecord(task_id="t2", trial_name="t2__1", tier="A", reward=0.0, passed=False, total_tokens=400),
    ]
    cand_exc = [
        TrialEvalRecord(task_id="t1", trial_name="t1__1", tier="A", reward=1.0, passed=True, total_tokens=500),
        TrialEvalRecord(
            task_id="t2",
            trial_name="t2__1",
            tier="A",
            reward=0.0,
            passed=False,
            total_tokens=400,
            exception_type="AgentTimeoutError",
        ),
    ]
    exc_card = evaluate_ab_scorecard(
        baseline_records=base_one_pass,
        candidate_records=cand_exc,
        baseline_ref="b",
        candidate_ref="c",
        baseline_run_name="b",
        candidate_run_name="c",
    )
    assert exc_card["passed"] is False
    assert any("AgentTimeoutError" in r for r in exc_card["gate_reasons"])

    # 3. Zero-token vacuous pass rejected even when rewards == 1.0
    zero_tok_base = [
        TrialEvalRecord(task_id="t1", trial_name="t1__1", tier="A", reward=1.0, passed=True, total_tokens=0),
    ]
    zero_tok_cand = [
        TrialEvalRecord(task_id="t1", trial_name="t1__1", tier="A", reward=1.0, passed=True, total_tokens=0),
    ]
    zero_card = evaluate_ab_scorecard(
        baseline_records=zero_tok_base,
        candidate_records=zero_tok_cand,
        baseline_ref="b",
        candidate_ref="c",
        baseline_run_name="b",
        candidate_run_name="c",
    )
    assert zero_card["passed"] is False
    assert any("Zero total tokens" in r for r in zero_card["gate_reasons"])


def test_project_eval_tasks_require_target_design_system_path_and_preflight(
    tmp_path: Path,
    monkeypatch: Any,
) -> None:
    from hatchery_evals.suite import (
        EVAL_MODE_PROJECT_PLUS_TIER_A,
        build_harbor_run_command,
        collect_required_local_docker_images,
        execute_harbor_suite,
        materialize_target_ref,
        preflight_harbor_docker_images,
    )

    hatchery_tasks = Path(__file__).resolve().parents[1] / "tasks"

    # 1. Repo without evals/tasks fails closed when require_target_tasks=True
    empty_repo = tmp_path / "external_no_evals"
    (empty_repo / "docs" / "design").mkdir(parents=True)
    (empty_repo / "AGENTS.md").write_text("# Polestr\n", encoding="utf-8")
    (empty_repo / "docs" / "design" / "design-system.md").write_text("# Studio Chalk\n", encoding="utf-8")

    with materialize_target_ref(
        str(empty_repo),
        design_system_rel_path="docs/design/design-system.md",
    ) as target:
        assert target.design_system_path == (empty_repo / "docs" / "design" / "design-system.md").resolve()
        assert target.design_system_rel_path == "docs/design/design-system.md"
        assert target.tasks_dir is None
        with pytest.raises(ValueError, match="refusing cross-stack fallback"):
            execute_harbor_suite(
                tasks_dir=hatchery_tasks,
                jobs_dir=tmp_path / "jobs",
                run_name="fail-closed",
                target=target,
                require_target_tasks=True,
            )

    # 2. Repo with project-owned evals/tasks runs only project tasks (or project + stack-agnostic Tier A)
    proj_repo = tmp_path / "polestr_repo"
    task_dir = proj_repo / "evals" / "tasks" / "tier-b-polestr-ddd"
    (task_dir / "environment").mkdir(parents=True)
    (task_dir / "tests").mkdir(parents=True)
    (proj_repo / "docs" / "design").mkdir(parents=True)
    (proj_repo / "AGENTS.md").write_text("# Polestr\n", encoding="utf-8")
    (proj_repo / "docs" / "design" / "design-system.md").write_text("# Studio Chalk\n", encoding="utf-8")
    (task_dir / "task.toml").write_text(
        'schema_version = "1.4"\n[metadata]\ntier = "B"\ncategory = "polestr-ddd"\n',
        encoding="utf-8",
    )
    (task_dir / "instruction.md").write_text("Verify Polestr DDD rules.\n", encoding="utf-8")
    (task_dir / "environment" / "Dockerfile").write_text("FROM hatchery-eval-base:go1.26\n", encoding="utf-8")
    (task_dir / "tests" / "test.sh").write_text("#!/usr/bin/env bash\nexit 0\n", encoding="utf-8")

    discovered = discover_tasks(proj_repo / "evals" / "tasks")
    assert collect_required_local_docker_images(discovered) == ["hatchery-eval-base:go1.26"]

    # Preflight fails fast when docker image inspect returns non-zero
    class _FailProc:
        returncode = 1

    monkeypatch.setattr("hatchery_evals.suite.subprocess.run", lambda *a, **kw: _FailProc())
    with pytest.raises(RuntimeError, match="Missing required local Docker eval base image"):
        preflight_harbor_docker_images(discovered, "docker")

    # build_harbor_run_command passes both design_system_path and design_system_rel_path
    cmd = build_harbor_run_command(
        tasks=discovered,
        tasks_root=proj_repo / "evals" / "tasks",
        jobs_dir=tmp_path / "jobs",
        job_name="polestr-base",
        design_system_path=proj_repo / "docs" / "design" / "design-system.md",
        design_system_rel_path="docs/design/design-system.md",
    )
    assert f"design_system_path={(proj_repo / 'docs' / 'design' / 'design-system.md').resolve()}" in cmd
    assert "design_system_rel_path=docs/design/design-system.md" in cmd

    # project_plus_tier_a includes project task + stack-agnostic Tier A, never Go Tier B
    captured_cmds: list[list[str]] = []

    def ok_subprocess_run(cmd_args: list[str], **kwargs: Any) -> Any:
        class _OkProc:
            returncode = 0

        if cmd_args[:3] == ["docker", "image", "inspect"]:
            return _OkProc()
        captured_cmds.append(list(cmd_args))
        j_dir = Path(cmd_args[cmd_args.index("--jobs-dir") + 1])
        j_name = cmd_args[cmd_args.index("--job-name") + 1]
        _create_fake_job_dir(
            j_dir,
            j_name,
            [{"task_id": "tier-b-polestr-ddd", "reward": 1.0, "input_tokens": 200, "output_tokens": 50}],
        )
        return _OkProc()

    monkeypatch.setattr("hatchery_evals.suite.subprocess.run", ok_subprocess_run)
    with materialize_target_ref(
        str(proj_repo),
        design_system_rel_path="docs/design/design-system.md",
    ) as target:
        _, merged_tasks, _ = execute_harbor_suite(
            tasks_dir=hatchery_tasks,
            tiers=["A", "B"],
            jobs_dir=tmp_path / "jobs2",
            run_name="polestr-plus-a",
            target=target,
            require_target_tasks=True,
            eval_mode=EVAL_MODE_PROJECT_PLUS_TIER_A,
        )
    merged_ids = {t.task_id for t in merged_tasks}
    assert "tier-b-polestr-ddd" in merged_ids
    assert "tier-a-openspec-propose-routing" in merged_ids
    assert "tier-b-go-quality-gate-adherence" not in merged_ids
    assert "tier-a-negative-non-ios-and-non-ui-fastpath" not in merged_ids
    assert any("design_system_rel_path=docs/design/design-system.md" in c for c in captured_cmds)
