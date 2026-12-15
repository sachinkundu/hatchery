"""Harbor suite execution, A/B baseline-vs-candidate scorecard gate, and CLI entrypoint."""

from __future__ import annotations

import argparse
import contextlib
import json
import os
import re
import shutil
import statistics
import subprocess
import sys
import tempfile
from collections.abc import Iterator, Mapping, Sequence
from dataclasses import asdict, dataclass
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

from hatchery_evals.agy_agent import DEFAULT_AGY_MODEL
from hatchery_evals.langfuse_reporter import (
    DEFAULT_DATASET_NAME,
    DatasetRunReport,
    LangfuseConfig,
    LangfuseReporter,
    TaskDefinition,
    TrialEvalRecord,
    discover_tasks,
)

DEFAULT_MAX_TOKEN_DELTA_PCT = 15.0
DEFAULT_DESIGN_SYSTEM_REL_PATH = "docs/design-system.md"
DEFAULT_EVAL_TASKS_REL_DIR = "evals/tasks"
EVAL_MODE_PROJECT = "project"
EVAL_MODE_PROJECT_PLUS_TIER_A = "project_plus_tier_a"
AGY_AGENT_IMPORT_PATH = "hatchery_evals.agy_agent:AgyAgent"
FIRECRACKER_ENV_IMPORT_PATH = "hatchery_evals.firecracker_env:HatcheryFirecrackerEnvironment"
_DOCKER_FROM_RE = re.compile(r"^\s*FROM\s+(?:--platform=\S+\s+)?([^\s]+)", re.IGNORECASE)


@dataclass(frozen=True)
class CandidateTarget:
    """Resolved workspace/ref overrides passed to `AgyAgent` for one suite execution."""

    label: str
    root_dir: Path | None = None
    existing_job_dir: Path | None = None
    agents_md_path: Path | None = None
    openspec_config_path: Path | None = None
    design_system_path: Path | None = None
    design_system_rel_path: str = DEFAULT_DESIGN_SYSTEM_REL_PATH
    prompts_dir: Path | None = None
    skills_dir: Path | None = None
    tasks_dir: Path | None = None


def _normalize_relative_subpath(raw: str | None, *, default: str, field_name: str) -> str:
    candidate = (raw or "").strip().replace("\\", "/")
    if not candidate:
        return default
    if candidate.startswith("/") or "\x00" in candidate:
        raise ValueError(f"{field_name} must be a relative path: {raw!r}")
    parts = [p for p in candidate.split("/") if p not in ("", ".")]
    if not parts or any(p == ".." for p in parts):
        raise ValueError(f"{field_name} must not contain path traversal: {raw!r}")
    return "/".join(parts)


def collect_required_local_docker_images(tasks: Sequence[TaskDefinition]) -> list[str]:
    """Return sorted local `hatchery-*` base Docker images referenced in task Dockerfiles."""
    images: set[str] = set()
    for task in tasks:
        dockerfile = task.task_dir / "environment" / "Dockerfile"
        if not dockerfile.is_file():
            continue
        for line in dockerfile.read_text(encoding="utf-8", errors="replace").splitlines():
            match = _DOCKER_FROM_RE.match(line)
            if not match:
                continue
            image = match.group(1).strip()
            if image.startswith("hatchery-"):
                images.add(image)
    return sorted(images)


def preflight_harbor_docker_images(
    tasks: Sequence[TaskDefinition],
    env_backend: str,
) -> None:
    """Fail fast before launching Harbor if a required local `hatchery-*` Docker image is missing."""
    if env_backend != "docker":
        return
    required = collect_required_local_docker_images(tasks)
    if not required:
        return
    missing: list[str] = []
    for image in required:
        proc = subprocess.run(
            ["docker", "image", "inspect", image],
            capture_output=True,
            text=True,
            check=False,
        )
        if proc.returncode != 0:
            missing.append(image)
    if missing:
        joined = ", ".join(missing)
        raise RuntimeError(
            f"Missing required local Docker eval base image(s): {joined}. "
            "Rebuild via `./deploy/ensure-eval-base.sh` (or `docker build -f evals/docker/Dockerfile.eval-base "
            "-t hatchery-eval-base:go1.26 evals/`)."
        )


def _default_repo_root() -> Path:
    return Path(__file__).resolve().parents[2]


def _default_evals_root() -> Path:
    return Path(__file__).resolve().parents[1]


def _slugify_run_label(raw: str) -> str:
    cleaned = re.sub(r"[^A-Za-z0-9._-]+", "-", raw.strip()).strip("-")
    return cleaned or "run"


def _parse_iso_dt(raw: Any) -> datetime | None:
    if not isinstance(raw, str) or not raw.strip():
        return None
    try:
        return datetime.fromisoformat(raw.strip().replace("Z", "+00:00"))
    except ValueError:
        return None


def collect_job_trial_records(
    job_dir: Path | str,
    tasks_by_id: Mapping[str, TaskDefinition] | None = None,
) -> list[TrialEvalRecord]:
    """Parse completed Harbor trial outputs under `job_dir` into `TrialEvalRecord` items."""
    root = Path(job_dir)
    if not root.is_dir():
        raise FileNotFoundError(f"Harbor job directory not found: {root}")

    records_by_task: dict[str, list[TrialEvalRecord]] = {}
    for child in sorted(root.iterdir()):
        if not child.is_dir():
            continue
        trial_result_file = child / "result.json"
        if not trial_result_file.is_file():
            continue
        record = _parse_single_trial_dir(child, tasks_by_id=tasks_by_id)
        records_by_task.setdefault(record.task_id, []).append(record)

    flattened: list[TrialEvalRecord] = []
    for task_id in sorted(records_by_task):
        # If Harbor retried or sampled multiple times, keep all trials in deterministic order.
        flattened.extend(records_by_task[task_id])
    return flattened


def _parse_single_trial_dir(
    trial_dir: Path,
    *,
    tasks_by_id: Mapping[str, TaskDefinition] | None = None,
) -> TrialEvalRecord:
    result_data = json.loads((trial_dir / "result.json").read_text(encoding="utf-8"))
    raw_task_name = str(result_data.get("task_name") or trial_dir.name.split("__", 1)[0])
    task_id = raw_task_name.split("/")[-1]
    trial_name = str(result_data.get("trial_name") or trial_dir.name)

    task_def = tasks_by_id.get(task_id) if tasks_by_id else None
    tier = task_def.tier if task_def else "unspecified"
    category = task_def.category if task_def else "general"
    target_artifact = task_def.target_artifact if task_def else ""
    instruction = task_def.instruction if task_def else ""
    pass_threshold = task_def.pass_threshold if task_def else 1.0

    rewards: dict[str, float] = {}
    verifier_result = result_data.get("verifier_result")
    if isinstance(verifier_result, Mapping) and isinstance(verifier_result.get("rewards"), Mapping):
        for key, val in verifier_result["rewards"].items():
            if isinstance(val, (int, float)) and not isinstance(val, bool):
                rewards[str(key)] = float(val)

    if not rewards:
        reward_json = trial_dir / "verifier" / "reward.json"
        reward_txt = trial_dir / "verifier" / "reward.txt"
        if reward_json.is_file():
            loaded = json.loads(reward_json.read_text(encoding="utf-8"))
            if isinstance(loaded, Mapping):
                for key, val in loaded.items():
                    if isinstance(val, (int, float)) and not isinstance(val, bool):
                        rewards[str(key)] = float(val)
        elif reward_txt.is_file():
            try:
                rewards["reward"] = float(reward_txt.read_text(encoding="utf-8").strip())
            except ValueError:
                rewards["reward"] = 0.0

    reward = float(rewards.get("reward", 0.0))
    exc_info = result_data.get("exception_info")
    exception_type = str(exc_info.get("exception_type") or "") if isinstance(exc_info, Mapping) else ""
    passed = (reward >= pass_threshold) and not exception_type
    skills_routing_ok = float(rewards.get("skills_routing_ok", 1.0 if passed else 0.0))

    agent_exec = result_data.get("agent_execution")
    started_at = (
        _parse_iso_dt(agent_exec.get("started_at")) if isinstance(agent_exec, Mapping) else None
    ) or _parse_iso_dt(result_data.get("started_at"))
    finished_at = (
        _parse_iso_dt(agent_exec.get("finished_at")) if isinstance(agent_exec, Mapping) else None
    ) or _parse_iso_dt(result_data.get("finished_at"))

    wall_duration = 0.0
    if started_at and finished_at and finished_at >= started_at:
        wall_duration = (finished_at - started_at).total_seconds()

    agent_info = result_data.get("agent_info") or {}
    model_info = agent_info.get("model_info") if isinstance(agent_info, Mapping) else None
    model_name = str(model_info.get("name") or "") if isinstance(model_info, Mapping) else ""

    agent_result = result_data.get("agent_result") or {}
    input_tokens = int(agent_result.get("n_input_tokens") or 0) if isinstance(agent_result, Mapping) else 0
    output_tokens = int(agent_result.get("n_output_tokens") or 0) if isinstance(agent_result, Mapping) else 0
    cached_tokens = int(agent_result.get("n_cache_tokens") or 0) if isinstance(agent_result, Mapping) else 0
    thinking_tokens = 0
    tool_calls = 0
    tool_errors = 0
    skills_read: list[str] = []
    instructions_read: list[str] = []
    atif_doc: dict[str, Any] | None = None
    final_output = ""
    atif_duration = 0.0

    traj_file = trial_dir / "agent" / "trajectory.json"
    if traj_file.is_file():
        loaded_traj = json.loads(traj_file.read_text(encoding="utf-8"))
        if isinstance(loaded_traj, dict):
            atif_doc = loaded_traj
            if not model_name:
                agent_block = loaded_traj.get("agent")
                if isinstance(agent_block, Mapping):
                    model_name = str(agent_block.get("model_name") or "")

            final_metrics = loaded_traj.get("final_metrics")
            if isinstance(final_metrics, Mapping):
                input_tokens = int(final_metrics.get("total_prompt_tokens") or input_tokens)
                output_tokens = int(final_metrics.get("total_completion_tokens") or output_tokens)
                cached_tokens = int(final_metrics.get("total_cached_tokens") or cached_tokens)

            hatchery_meta = (loaded_traj.get("extra") or {}).get("hatchery") or {}
            if isinstance(hatchery_meta, Mapping):
                skills_read = list(hatchery_meta.get("skills_read") or [])
                instructions_read = list(hatchery_meta.get("instructions_read") or [])
                tool_calls = int(hatchery_meta.get("tool_call_count") or 0)
                tool_errors = int(hatchery_meta.get("tool_error_count") or 0)
                atif_duration = float(hatchery_meta.get("duration_seconds") or 0.0)
                usage_meta = hatchery_meta.get("usage")
                if isinstance(usage_meta, Mapping):
                    thinking_tokens = int(usage_meta.get("thinking_tokens") or 0)
                if hatchery_meta.get("structured_output") is not None:
                    final_output = json.dumps(hatchery_meta["structured_output"], ensure_ascii=False)

            if not final_output:
                for step in reversed(loaded_traj.get("steps") or []):
                    if isinstance(step, Mapping) and step.get("source") == "agent":
                        msg = str(step.get("message") or "").strip()
                        if msg:
                            final_output = msg
                            break

    total_tokens = input_tokens + output_tokens + thinking_tokens
    duration_seconds = atif_duration if atif_duration > 0 else wall_duration

    return TrialEvalRecord(
        task_id=task_id,
        trial_name=trial_name,
        tier=tier,
        category=category,
        target_artifact=target_artifact,
        instruction=instruction,
        reward=reward,
        pass_threshold=pass_threshold,
        passed=passed,
        skills_routing_ok=skills_routing_ok,
        tool_calls=tool_calls,
        tool_errors=tool_errors,
        input_tokens=input_tokens,
        output_tokens=output_tokens,
        cached_tokens=cached_tokens,
        thinking_tokens=thinking_tokens,
        total_tokens=total_tokens,
        duration_seconds=duration_seconds,
        model_name=model_name,
        skills_read=skills_read,
        instructions_read=instructions_read,
        exception_type=exception_type,
        started_at=started_at,
        finished_at=finished_at,
        atif_trajectory=atif_doc,
        final_output=final_output,
    )


def aggregate_records_by_task(records: Sequence[TrialEvalRecord]) -> dict[str, TrialEvalRecord]:
    """Collapse multi-sample trials per task (`mean` reward/tokens, all-pass gate)."""
    grouped: dict[str, list[TrialEvalRecord]] = {}
    for rec in records:
        grouped.setdefault(rec.task_id, []).append(rec)

    aggregated: dict[str, TrialEvalRecord] = {}
    for task_id, items in sorted(grouped.items()):
        if len(items) == 1:
            aggregated[task_id] = items[0]
            continue
        first = items[0]
        mean_reward = sum(r.reward for r in items) / len(items)
        all_passed = all(r.passed for r in items)
        aggregated[task_id] = TrialEvalRecord(
            task_id=task_id,
            trial_name=first.trial_name,
            tier=first.tier,
            category=first.category,
            target_artifact=first.target_artifact,
            instruction=first.instruction,
            reward=round(mean_reward, 6),
            pass_threshold=first.pass_threshold,
            passed=all_passed,
            skills_routing_ok=round(sum(r.skills_routing_ok for r in items) / len(items), 6),
            tool_calls=round(sum(r.tool_calls for r in items) / len(items)),
            tool_errors=sum(r.tool_errors for r in items),
            input_tokens=round(sum(r.input_tokens for r in items) / len(items)),
            output_tokens=round(sum(r.output_tokens for r in items) / len(items)),
            cached_tokens=round(sum(r.cached_tokens for r in items) / len(items)),
            thinking_tokens=round(sum(r.thinking_tokens for r in items) / len(items)),
            total_tokens=round(sum(r.total_tokens for r in items) / len(items)),
            duration_seconds=round(sum(r.duration_seconds for r in items) / len(items), 4),
            model_name=first.model_name,
            skills_read=first.skills_read,
            instructions_read=first.instructions_read,
            exception_type=next((r.exception_type for r in items if r.exception_type), ""),
        )
    return aggregated


def evaluate_ab_scorecard(
    *,
    baseline_records: Sequence[TrialEvalRecord],
    candidate_records: Sequence[TrialEvalRecord],
    baseline_ref: str,
    candidate_ref: str,
    baseline_run_name: str,
    candidate_run_name: str,
    langfuse_compare_url: str = "",
    max_token_delta_pct: float = DEFAULT_MAX_TOKEN_DELTA_PCT,
) -> dict[str, Any]:
    """Compute machine-readable baseline-vs-candidate gate verdict (`scorecard.json`).

    Hard compound-flow gate criteria:
    1. 0 regressions on tasks that passed in baseline (`baseline.passed -> candidate.passed`).
    2. 1.0 reward (`candidate.passed` and `candidate.reward >= 1.0`) on any newly added tasks.
    3. Median token delta across paired tasks <= `max_token_delta_pct` (default +15.0%).
    """
    base_by_task = aggregate_records_by_task(baseline_records)
    cand_by_task = aggregate_records_by_task(candidate_records)
    all_task_ids = sorted(set(base_by_task) | set(cand_by_task))

    regressions: list[dict[str, Any]] = []
    improvements: list[dict[str, Any]] = []
    new_task_failures: list[dict[str, Any]] = []
    trial_exceptions: list[dict[str, Any]] = []
    token_deltas_pct: list[float] = []
    task_rows: list[dict[str, Any]] = []

    for task_id in all_task_ids:
        base = base_by_task.get(task_id)
        cand = cand_by_task.get(task_id)

        if base is not None and base.exception_type:
            trial_exceptions.append(
                {
                    "task_id": task_id,
                    "side": "baseline",
                    "exception_type": base.exception_type,
                }
            )
        if cand is not None and cand.exception_type:
            trial_exceptions.append(
                {
                    "task_id": task_id,
                    "side": "candidate",
                    "exception_type": cand.exception_type,
                }
            )

        if base is not None and cand is None:
            regressions.append(
                {
                    "task_id": task_id,
                    "reason": "missing_in_candidate",
                    "baseline_reward": base.reward,
                    "candidate_reward": None,
                }
            )
            task_rows.append(
                {
                    "task_id": task_id,
                    "tier": base.tier,
                    "status": "regression_missing",
                    "baseline_reward": base.reward,
                    "candidate_reward": None,
                    "baseline_passed": base.passed,
                    "candidate_passed": False,
                    "baseline_tokens": base.total_tokens,
                    "candidate_tokens": None,
                    "token_delta_pct": None,
                    "baseline_exception_type": base.exception_type,
                    "candidate_exception_type": "",
                }
            )
            continue

        if base is None and cand is not None:
            is_ok = cand.passed and cand.reward >= 1.0
            if not is_ok:
                new_task_failures.append(
                    {
                        "task_id": task_id,
                        "reason": "new_task_below_1.0",
                        "candidate_reward": cand.reward,
                        "exception_type": cand.exception_type,
                    }
                )
            else:
                improvements.append(
                    {
                        "task_id": task_id,
                        "reason": "new_task_passing",
                        "baseline_reward": None,
                        "candidate_reward": cand.reward,
                    }
                )
            task_rows.append(
                {
                    "task_id": task_id,
                    "tier": cand.tier,
                    "status": "new_pass" if is_ok else "new_fail",
                    "baseline_reward": None,
                    "candidate_reward": cand.reward,
                    "baseline_passed": None,
                    "candidate_passed": cand.passed,
                    "baseline_tokens": None,
                    "candidate_tokens": cand.total_tokens,
                    "token_delta_pct": None,
                    "baseline_exception_type": "",
                    "candidate_exception_type": cand.exception_type,
                }
            )
            continue

        assert base is not None and cand is not None
        tok_delta: float | None = None
        if base.total_tokens > 0:
            tok_delta = round(((cand.total_tokens - base.total_tokens) / base.total_tokens) * 100.0, 2)
            token_deltas_pct.append(tok_delta)

        row_status = "unchanged"
        if base.exception_type or cand.exception_type:
            row_status = "exception"
        elif base.passed and (not cand.passed or cand.reward < base.reward):
            row_status = "regression"
            regressions.append(
                {
                    "task_id": task_id,
                    "reason": "baseline_passing_task_regressed",
                    "baseline_reward": base.reward,
                    "candidate_reward": cand.reward,
                    "exception_type": cand.exception_type,
                }
            )
        elif (not base.passed and cand.passed) or (cand.reward > base.reward):
            row_status = "improved"
            improvements.append(
                {
                    "task_id": task_id,
                    "reason": "reward_improved",
                    "baseline_reward": base.reward,
                    "candidate_reward": cand.reward,
                }
            )

        task_rows.append(
            {
                "task_id": task_id,
                "tier": cand.tier if cand.tier != "unspecified" else base.tier,
                "status": row_status,
                "baseline_reward": base.reward,
                "candidate_reward": cand.reward,
                "baseline_passed": base.passed,
                "candidate_passed": cand.passed,
                "baseline_tokens": base.total_tokens,
                "candidate_tokens": cand.total_tokens,
                "token_delta_pct": tok_delta,
                "baseline_duration_s": round(base.duration_seconds, 2),
                "candidate_duration_s": round(cand.duration_seconds, 2),
                "candidate_tool_errors": cand.tool_errors,
                "baseline_exception_type": base.exception_type,
                "candidate_exception_type": cand.exception_type,
            }
        )

    median_token_delta_pct = round(float(statistics.median(token_deltas_pct)), 2) if token_deltas_pct else 0.0
    base_passed_count = sum(1 for r in base_by_task.values() if r.passed)
    cand_passed_count = sum(1 for r in cand_by_task.values() if r.passed)
    base_exc_count = sum(1 for r in base_by_task.values() if r.exception_type)
    cand_exc_count = sum(1 for r in cand_by_task.values() if r.exception_type)
    base_total_tokens = sum(r.total_tokens for r in base_by_task.values())
    cand_total_tokens = sum(r.total_tokens for r in cand_by_task.values())

    gate_reasons: list[str] = []
    if not all_task_ids:
        gate_reasons.append("No evaluation tasks were executed.")
    if trial_exceptions:
        exc_desc = ", ".join(f"{e['side']}:{e['task_id']}({e['exception_type']})" for e in trial_exceptions[:6])
        gate_reasons.append(f"Detected {len(trial_exceptions)} trial exception(s): {exc_desc}")
    if base_by_task and base_passed_count == 0:
        gate_reasons.append(f"Baseline passed 0/{len(base_by_task)} task(s); refusing vacuous comparison.")
    if all_task_ids and (base_total_tokens == 0 or cand_total_tokens == 0):
        gate_reasons.append(
            f"Zero total tokens recorded (baseline={base_total_tokens}, candidate={cand_total_tokens}); "
            "refusing vacuous comparison."
        )
    if regressions:
        reg_ids = ", ".join(r["task_id"] for r in regressions)
        gate_reasons.append(f"Detected {len(regressions)} regression(s): {reg_ids}")
    if new_task_failures:
        fail_ids = ", ".join(f["task_id"] for f in new_task_failures)
        gate_reasons.append(f"Detected {len(new_task_failures)} newly added task(s) scoring < 1.0: {fail_ids}")
    if median_token_delta_pct > max_token_delta_pct:
        gate_reasons.append(
            f"Median token delta {median_token_delta_pct:+.2f}% exceeds +{max_token_delta_pct:.2f}% threshold"
        )

    passed = len(gate_reasons) == 0

    return {
        "passed": passed,
        "gate_reasons": gate_reasons,
        "baseline_ref": baseline_ref,
        "candidate_ref": candidate_ref,
        "baseline_run_name": baseline_run_name,
        "candidate_run_name": candidate_run_name,
        "regressions": regressions,
        "new_task_failures": new_task_failures,
        "trial_exceptions": trial_exceptions,
        "improvements": improvements,
        "median_token_delta_pct": median_token_delta_pct,
        "max_token_delta_pct": max_token_delta_pct,
        "langfuse_compare_url": langfuse_compare_url,
        "summary": {
            "total_tasks": len(all_task_ids),
            "baseline_passed": base_passed_count,
            "baseline_total": len(base_by_task),
            "baseline_exceptions": base_exc_count,
            "candidate_passed": cand_passed_count,
            "candidate_total": len(cand_by_task),
            "candidate_exceptions": cand_exc_count,
            "baseline_total_tokens": base_total_tokens,
            "candidate_total_tokens": cand_total_tokens,
        },
        "tasks": task_rows,
    }


def render_scorecard_markdown(scorecard: Mapping[str, Any]) -> str:
    """Format an A/B `scorecard.json` payload as a PR-ready Markdown report (`scorecard.md`)."""
    passed = bool(scorecard.get("passed"))
    verdict = "PASS" if passed else "FAIL"
    summary = scorecard.get("summary") or {}
    median_delta = float(scorecard.get("median_token_delta_pct") or 0.0)
    max_delta = float(scorecard.get("max_token_delta_pct") or DEFAULT_MAX_TOKEN_DELTA_PCT)
    compare_url = str(scorecard.get("langfuse_compare_url") or "")

    lines = [
        f"## Harbor Evaluation Scorecard: **{verdict}**",
        "",
        f"- **Baseline:** `{scorecard.get('baseline_ref')}` (`{scorecard.get('baseline_run_name')}`)",
        f"- **Candidate:** `{scorecard.get('candidate_ref')}` (`{scorecard.get('candidate_run_name')}`)",
        f"- **Pass Rate:** `{summary.get('baseline_passed', 0)}/{summary.get('baseline_total', 0)}` "
        f"-> `{summary.get('candidate_passed', 0)}/{summary.get('candidate_total', 0)}`",
        f"- **Regressions:** `{len(scorecard.get('regressions') or [])}`",
        f"- **Trial Exceptions:** `{len(scorecard.get('trial_exceptions') or [])}`",
        f"- **Improvements:** `{len(scorecard.get('improvements') or [])}`",
        f"- **Median Token Delta:** `{median_delta:+.2f}%` (limit `<= +{max_delta:.2f}%`)",
    ]
    if compare_url:
        lines.append(f"- **Langfuse Experiment Comparison:** {compare_url}")

    gate_reasons = scorecard.get("gate_reasons") or []
    if gate_reasons:
        lines.extend(["", "### Gate Failure Reasons", ""])
        for reason in gate_reasons:
            lines.append(f"- {reason}")

    lines.extend(
        [
            "",
            "### Per-Task Results",
            "",
            "| Task | Tier | Status | Baseline Reward | Candidate Reward "
            "| Baseline Tokens | Candidate Tokens | Token Delta |",
            "| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |",
        ]
    )

    for row in scorecard.get("tasks") or []:
        b_rew = "-" if row.get("baseline_reward") is None else f"{row['baseline_reward']:.2f}"
        c_rew = "-" if row.get("candidate_reward") is None else f"{row['candidate_reward']:.2f}"
        b_tok = "-" if row.get("baseline_tokens") is None else str(row["baseline_tokens"])
        c_tok = "-" if row.get("candidate_tokens") is None else str(row["candidate_tokens"])
        delta = "-" if row.get("token_delta_pct") is None else f"{float(row['token_delta_pct']):+.2f}%"
        lines.append(
            f"| `{row.get('task_id')}` | `{row.get('tier')}` | `{row.get('status')}` | "
            f"{b_rew} | {c_rew} | {b_tok} | {c_tok} | {delta} |"
        )

    return "\n".join(lines) + "\n"


def render_single_run_markdown(
    *,
    run_name: str,
    records: Sequence[TrialEvalRecord],
    langfuse_report: DatasetRunReport | None = None,
) -> str:
    by_task = aggregate_records_by_task(records)
    passed_count = sum(1 for r in by_task.values() if r.passed)
    lines = [
        f"## Harbor Suite Summary (`{run_name}`)",
        "",
        f"- **Passed:** `{passed_count}/{len(by_task)}`",
        f"- **Total Tokens:** `{sum(r.total_tokens for r in by_task.values())}`",
    ]
    if langfuse_report is not None:
        lines.append(f"- **Langfuse Dataset Run:** {langfuse_report.run_url}")

    lines.extend(
        [
            "",
            "| Task | Tier | Pass | Reward | Tokens | Tool Errors | Duration (s) |",
            "| :--- | :---: | :---: | :---: | :---: | :---: | :---: |",
        ]
    )
    for rec in by_task.values():
        pass_cell = "PASS" if rec.passed else "FAIL"
        lines.append(
            f"| `{rec.task_id}` | `{rec.tier}` | `{pass_cell}` | "
            f"{rec.reward:.2f} | {rec.total_tokens} | {rec.tool_errors} | {rec.duration_seconds:.2f} |"
        )
    return "\n".join(lines) + "\n"


@contextlib.contextmanager
def materialize_target_ref(
    ref_or_path: str,
    *,
    repo_root: Path | None = None,
    existing_job_dir: str | None = None,
    design_system_rel_path: str | None = None,
    eval_tasks_dir: str | None = None,
) -> Iterator[CandidateTarget]:
    """Resolve a job dir, local checkout directory, or git ref into a `CandidateTarget`."""
    if existing_job_dir:
        job_path = Path(existing_job_dir).expanduser().resolve()
        yield CandidateTarget(label=ref_or_path, existing_job_dir=job_path)
        return

    candidate_path = Path(ref_or_path).expanduser()
    if candidate_path.is_dir():
        resolved = candidate_path.resolve()
        if (resolved / "result.json").is_file() and not (resolved / "AGENTS.md").is_file():
            yield CandidateTarget(label=ref_or_path, existing_job_dir=resolved)
            return
        yield _candidate_from_repo_root(
            ref_or_path,
            resolved,
            design_system_rel_path=design_system_rel_path,
            eval_tasks_dir=eval_tasks_dir,
        )
        return

    git_root = (repo_root or _default_repo_root()).resolve()
    tmp_parent = Path(tempfile.mkdtemp(prefix="hatchery-eval-worktree-"))
    worktree_dir = tmp_parent / "checkout"
    try:
        subprocess.run(
            ["git", "worktree", "add", "--detach", str(worktree_dir), ref_or_path],
            cwd=str(git_root),
            check=True,
            capture_output=True,
            text=True,
        )
        yield _candidate_from_repo_root(
            ref_or_path,
            worktree_dir,
            design_system_rel_path=design_system_rel_path,
            eval_tasks_dir=eval_tasks_dir,
        )
    finally:
        subprocess.run(
            ["git", "worktree", "remove", "--force", str(worktree_dir)],
            cwd=str(git_root),
            check=False,
            capture_output=True,
            text=True,
        )
        shutil.rmtree(tmp_parent, ignore_errors=True)


def _candidate_from_repo_root(
    label: str,
    root: Path,
    *,
    design_system_rel_path: str | None = None,
    eval_tasks_dir: str | None = None,
) -> CandidateTarget:
    ds_rel = _normalize_relative_subpath(
        design_system_rel_path,
        default=DEFAULT_DESIGN_SYSTEM_REL_PATH,
        field_name="design_system_path",
    )
    tasks_rel = _normalize_relative_subpath(
        eval_tasks_dir,
        default=DEFAULT_EVAL_TASKS_REL_DIR,
        field_name="eval_tasks_dir",
    )
    agents_md = root / "AGENTS.md"
    openspec_cfg = root / "openspec" / "config.yaml"
    design_system = root / Path(ds_rel)
    prompts_dir = root / "prompts"
    skills_dir = root / ".agents" / "skills"
    tasks_dir = root / Path(tasks_rel)
    return CandidateTarget(
        label=label,
        root_dir=root,
        agents_md_path=agents_md if agents_md.is_file() else None,
        openspec_config_path=openspec_cfg if openspec_cfg.is_file() else None,
        design_system_path=design_system if design_system.is_file() else None,
        design_system_rel_path=ds_rel,
        prompts_dir=prompts_dir if prompts_dir.is_dir() else None,
        skills_dir=skills_dir if skills_dir.is_dir() else None,
        tasks_dir=tasks_dir if tasks_dir.is_dir() else None,
    )


def build_harbor_run_command(
    *,
    tasks: Sequence[TaskDefinition],
    tasks_root: Path,
    jobs_dir: Path,
    job_name: str,
    env_backend: str = "docker",
    n_concurrent: int | None = None,
    model: str | None = DEFAULT_AGY_MODEL,
    mode: str = "auto",
    agents_md_path: Path | str | None = None,
    openspec_config_path: Path | str | None = None,
    design_system_path: Path | str | None = None,
    design_system_rel_path: str | None = None,
    prompts_dir: Path | str | None = None,
    extra_skills: Sequence[str] | None = None,
    harbor_executable: str | None = None,
) -> list[str]:
    """Build the `harbor run` CLI command list for executing selected tasks."""
    if not tasks:
        raise ValueError("Cannot build harbor command for an empty task list")

    effective_concurrency = n_concurrent
    if effective_concurrency is None:
        effective_concurrency = 1 if env_backend == "firecracker" else 3

    harbor_bin = harbor_executable or shutil.which("harbor")
    if harbor_bin:
        cmd = [harbor_bin, "run"]
    else:
        cmd = [sys.executable, "-m", "harbor.cli.main", "run"]

    cmd.extend(
        [
            "--yes",
            "--jobs-dir",
            str(jobs_dir),
            "--job-name",
            job_name,
            "--n-concurrent",
            str(effective_concurrency),
            "--agent",
            AGY_AGENT_IMPORT_PATH,
            "--ak",
            f"mode={mode}",
        ]
    )

    if env_backend == "firecracker":
        cmd.extend(["--env", FIRECRACKER_ENV_IMPORT_PATH])
    else:
        cmd.extend(["--env", env_backend])

    effective_model = model or DEFAULT_AGY_MODEL
    cmd.extend(["--model", effective_model])
    if agents_md_path:
        cmd.extend(["--ak", f"agents_md_path={Path(agents_md_path).resolve()}"])
    if openspec_config_path:
        cmd.extend(["--ak", f"openspec_config_path={Path(openspec_config_path).resolve()}"])
    if design_system_path:
        cmd.extend(["--ak", f"design_system_path={Path(design_system_path).resolve()}"])
        if design_system_rel_path:
            rel_ds = _normalize_relative_subpath(
                design_system_rel_path,
                default=DEFAULT_DESIGN_SYSTEM_REL_PATH,
                field_name="design_system_rel_path",
            )
            cmd.extend(["--ak", f"design_system_rel_path={rel_ds}"])
    if prompts_dir:
        cmd.extend(["--ak", f"prompts_dir={Path(prompts_dir).resolve()}"])
    for skill in extra_skills or []:
        cmd.extend(["--skill", str(skill)])

    if len(tasks) == 1 and tasks[0].task_dir.resolve() == tasks_root.resolve():
        cmd.extend(["--path", str(tasks_root.resolve())])
    else:
        cmd.extend(["--path", str(tasks_root.resolve())])
        for task in tasks:
            cmd.extend(["--include-task-name", task.task_id])

    return cmd


def _is_stack_agnostic_tier_a_task(task: TaskDefinition) -> bool:
    if task.tier.upper() != "A":
        return False
    return task.task_id.startswith("tier-a-openspec-") or task.task_id == "tier-a-negative-skill-distractor"


@contextlib.contextmanager
def _resolve_effective_tasks_dir(
    *,
    default_tasks_dir: Path,
    target: CandidateTarget | None,
    require_target_tasks: bool,
    eval_mode: str,
) -> Iterator[Path]:
    has_target_tasks = bool(target and target.tasks_dir and target.tasks_dir.is_dir())
    if require_target_tasks and target is not None and target.existing_job_dir is None:
        if not has_target_tasks or not discover_tasks(target.tasks_dir):  # type: ignore[arg-type]
            raise ValueError(
                f"Project target {target.label!r} is missing required project-owned Harbor eval tasks; "
                f"refusing cross-stack fallback to {default_tasks_dir}"
            )

    if not has_target_tasks:
        yield default_tasks_dir
        return

    assert target is not None and target.tasks_dir is not None
    if eval_mode != EVAL_MODE_PROJECT_PLUS_TIER_A or not default_tasks_dir.is_dir():
        yield target.tasks_dir
        return

    if target.tasks_dir.resolve() == default_tasks_dir.resolve():
        yield target.tasks_dir
        return

    tmp_dir = Path(tempfile.mkdtemp(prefix="hatchery-eval-tasks-"))
    try:
        for child in sorted(target.tasks_dir.iterdir()):
            if child.is_dir() and (child / "task.toml").is_file():
                os.symlink(child.resolve(), tmp_dir / child.name)
        for task in discover_tasks(default_tasks_dir, tiers=["A"]):
            if not _is_stack_agnostic_tier_a_task(task):
                continue
            dest = tmp_dir / task.task_dir.name
            if not dest.exists():
                os.symlink(task.task_dir.resolve(), dest)
        yield tmp_dir
    finally:
        shutil.rmtree(tmp_dir, ignore_errors=True)


def execute_harbor_suite(
    *,
    tasks_dir: Path,
    tiers: Sequence[str] | None = None,
    task_names: Sequence[str] | None = None,
    jobs_dir: Path,
    run_name: str,
    env_backend: str = "docker",
    n_concurrent: int | None = None,
    model: str | None = DEFAULT_AGY_MODEL,
    mode: str = "auto",
    target: CandidateTarget | None = None,
    extra_skills: Sequence[str] | None = None,
    require_target_tasks: bool = False,
    eval_mode: str = EVAL_MODE_PROJECT,
) -> tuple[Path, list[TaskDefinition], list[TrialEvalRecord]]:
    """Run (or load) a Harbor job for the selected tasks and return parsed trial records."""
    with _resolve_effective_tasks_dir(
        default_tasks_dir=tasks_dir,
        target=target,
        require_target_tasks=require_target_tasks,
        eval_mode=eval_mode,
    ) as effective_tasks_dir:
        tasks = discover_tasks(effective_tasks_dir, tiers=tiers, task_names=task_names)
        tasks_by_id = {t.task_id: t for t in tasks}

        if target and target.existing_job_dir is not None:
            records = collect_job_trial_records(target.existing_job_dir, tasks_by_id=tasks_by_id)
            return target.existing_job_dir, tasks, records

        if not tasks:
            raise ValueError(f"No matching Harbor tasks found under {effective_tasks_dir}")

        preflight_harbor_docker_images(tasks, env_backend)

        jobs_dir.mkdir(parents=True, exist_ok=True)
        skills: list[str] = list(extra_skills or [])
        if target and target.skills_dir and target.skills_dir.is_dir():
            has_skill_children = any(
                (child / "SKILL.md").is_file()
                for child in target.skills_dir.iterdir()
                if child.is_dir() and not child.name.startswith(".")
            )
            if has_skill_children:
                skills.append(str(target.skills_dir.resolve()))

        cmd = build_harbor_run_command(
            tasks=tasks,
            tasks_root=effective_tasks_dir,
            jobs_dir=jobs_dir,
            job_name=run_name,
            env_backend=env_backend,
            n_concurrent=n_concurrent,
            model=model,
            mode=mode,
            agents_md_path=target.agents_md_path if target else None,
            openspec_config_path=target.openspec_config_path if target else None,
            design_system_path=target.design_system_path if target else None,
            design_system_rel_path=target.design_system_rel_path if target else None,
            prompts_dir=target.prompts_dir if target else None,
            extra_skills=skills,
        )

        evals_root = _default_evals_root()
        env = dict(os.environ)
        existing_py_path = env.get("PYTHONPATH", "")
        env["PYTHONPATH"] = f"{evals_root}{os.pathsep}{existing_py_path}" if existing_py_path else str(evals_root)

        proc = subprocess.run(cmd, cwd=str(evals_root), env=env, check=False)
        job_dir = jobs_dir / run_name
        if not job_dir.is_dir():
            raise RuntimeError(
                f"Harbor run '{run_name}' exited with code {proc.returncode} and produced no job dir at {job_dir}"
            )

        records = collect_job_trial_records(job_dir, tasks_by_id=tasks_by_id)
        return job_dir, tasks, records


def _maybe_report_to_langfuse(
    *,
    enabled: bool,
    dataset_name: str,
    run_name: str,
    run_description: str,
    tasks: Sequence[TaskDefinition],
    records: Sequence[TrialEvalRecord],
) -> DatasetRunReport | None:
    if not enabled:
        return None
    cfg = LangfuseConfig.from_env()
    if cfg is None:
        print(
            "[langfuse] Skipping Langfuse report (no credentials found in env or /etc/hatchery).",
            file=sys.stderr,
        )
        return None
    tasks_by_id = {t.task_id: t for t in tasks}
    with LangfuseReporter(cfg, dataset_name=dataset_name) as reporter:
        return reporter.report_run(
            run_name=run_name,
            trials=records,
            tasks_by_id=tasks_by_id,
            run_description=run_description,
        )


def _parse_csv_list(values: Sequence[str] | None) -> list[str] | None:
    if not values:
        return None
    out = [item.strip() for raw in values for item in raw.split(",") if item.strip()]
    return out or None


def build_cli_parser() -> argparse.ArgumentParser:
    default_tasks = _default_evals_root() / "tasks"
    default_jobs = _default_evals_root() / "jobs"

    parser = argparse.ArgumentParser(
        prog="run_suite.py",
        description="Hatchery Harbor evaluation suite & Langfuse Dataset Experiment runner.",
    )
    sub = parser.add_subparsers(dest="subcommand", required=True)

    # sync
    sync_p = sub.add_parser("sync", help="Sync evals/tasks/ definitions to Langfuse Dataset.")
    sync_p.add_argument("--tasks-dir", default=str(default_tasks))
    sync_p.add_argument("--dataset-name", default=DEFAULT_DATASET_NAME)
    sync_p.add_argument("--tier", action="append", default=[])
    sync_p.add_argument("--task", action="append", default=[])

    # run
    run_p = sub.add_parser("run", help="Run a single Harbor suite and log a Langfuse Dataset Run.")
    run_p.add_argument("--tasks-dir", default=str(default_tasks))
    run_p.add_argument("--jobs-dir", default=str(default_jobs))
    run_p.add_argument("--output-dir", default="")
    run_p.add_argument("--run-name", default="")
    run_p.add_argument("--dataset-name", default=DEFAULT_DATASET_NAME)
    run_p.add_argument("--tier", action="append", default=[])
    run_p.add_argument("--task", action="append", default=[])
    run_p.add_argument("--env", default="docker", choices=["docker", "firecracker"])
    run_p.add_argument("--n-concurrent", type=int, default=None)
    run_p.add_argument("--model", default=DEFAULT_AGY_MODEL)
    run_p.add_argument("--mode", default="auto", choices=["auto", "plan"])
    run_p.add_argument("--agents-md", default=None)
    run_p.add_argument("--openspec-config", default=None)
    run_p.add_argument("--design-system-path", default=None)
    run_p.add_argument("--design-system-rel-path", default=DEFAULT_DESIGN_SYSTEM_REL_PATH)
    run_p.add_argument("--prompts-dir", default=None)
    run_p.add_argument("--skill", action="append", default=[])
    run_p.add_argument("--from-job-dir", default=None)
    run_p.add_argument("--no-langfuse", action="store_true")

    # compare
    cmp_p = sub.add_parser(
        "compare",
        help="Execute baseline-vs-candidate A/B Harbor runs and emit scorecard.json + scorecard.md.",
    )
    cmp_p.add_argument("--baseline", required=True, help="Baseline git ref, checkout dir, or job dir.")
    cmp_p.add_argument("--candidate", required=True, help="Candidate git ref, checkout dir, or job dir.")
    cmp_p.add_argument("--baseline-job-dir", default=None)
    cmp_p.add_argument("--candidate-job-dir", default=None)
    cmp_p.add_argument("--tasks-dir", default=str(default_tasks))
    cmp_p.add_argument("--jobs-dir", default=str(default_jobs))
    cmp_p.add_argument("--output-dir", default=".")
    cmp_p.add_argument("--dataset-name", default=DEFAULT_DATASET_NAME)
    cmp_p.add_argument("--tier", action="append", default=[])
    cmp_p.add_argument("--task", action="append", default=[])
    cmp_p.add_argument("--env", default="docker", choices=["docker", "firecracker"])
    cmp_p.add_argument("--n-concurrent", type=int, default=None)
    cmp_p.add_argument("--model", default=DEFAULT_AGY_MODEL)
    cmp_p.add_argument("--mode", default="auto", choices=["auto", "plan"])
    cmp_p.add_argument(
        "--max-token-delta-pct",
        type=float,
        default=DEFAULT_MAX_TOKEN_DELTA_PCT,
    )
    cmp_p.add_argument(
        "--design-system-path",
        default=DEFAULT_DESIGN_SYSTEM_REL_PATH,
        help="Relative path to the project design-system doc inside baseline/candidate checkouts.",
    )
    cmp_p.add_argument(
        "--eval-tasks-dir",
        default=DEFAULT_EVAL_TASKS_REL_DIR,
        help="Relative path to project-owned Harbor eval tasks inside baseline/candidate checkouts.",
    )
    cmp_p.add_argument(
        "--eval-mode",
        default=EVAL_MODE_PROJECT,
        choices=[EVAL_MODE_PROJECT, EVAL_MODE_PROJECT_PLUS_TIER_A],
        help="Eval suite selection mode when running against project-owned tasks.",
    )
    cmp_p.add_argument(
        "--require-target-tasks",
        action="store_true",
        help="Fail closed if baseline/candidate checkout lacks its own eval tasks directory.",
    )
    cmp_p.add_argument("--no-langfuse", action="store_true")
    cmp_p.add_argument(
        "--fail-on-gate",
        action="store_true",
        help="Return exit code 2 when scorecard.passed is false.",
    )
    return parser


def run_cli(argv: Sequence[str] | None = None) -> int:
    parser = build_cli_parser()
    args = parser.parse_args(list(argv) if argv is not None else None)

    if args.subcommand == "sync":
        tasks = discover_tasks(
            args.tasks_dir,
            tiers=_parse_csv_list(args.tier),
            task_names=_parse_csv_list(args.task),
        )
        cfg = LangfuseConfig.from_env()
        if cfg is None:
            print("Langfuse credentials are not configured.", file=sys.stderr)
            return 1
        with LangfuseReporter(cfg, dataset_name=args.dataset_name) as reporter:
            ds_id, proj_id, item_ids = reporter.sync_tasks(tasks)
        print(
            json.dumps(
                {
                    "dataset_name": args.dataset_name,
                    "dataset_id": ds_id,
                    "project_id": proj_id,
                    "synced_items": len(item_ids),
                },
                indent=2,
            )
        )
        return 0

    if args.subcommand == "run":
        ts = datetime.now(UTC).strftime("%Y%m%d-%H%M%S")
        run_name = args.run_name or f"eval-{ts}"
        target = CandidateTarget(
            label=run_name,
            existing_job_dir=Path(args.from_job_dir).resolve() if args.from_job_dir else None,
            agents_md_path=Path(args.agents_md).resolve() if args.agents_md else None,
            openspec_config_path=Path(args.openspec_config).resolve() if args.openspec_config else None,
            design_system_path=Path(args.design_system_path).resolve() if args.design_system_path else None,
            design_system_rel_path=_normalize_relative_subpath(
                args.design_system_rel_path,
                default=DEFAULT_DESIGN_SYSTEM_REL_PATH,
                field_name="design_system_rel_path",
            ),
            prompts_dir=Path(args.prompts_dir).resolve() if args.prompts_dir else None,
        )
        job_dir, tasks, records = execute_harbor_suite(
            tasks_dir=Path(args.tasks_dir),
            tiers=_parse_csv_list(args.tier),
            task_names=_parse_csv_list(args.task),
            jobs_dir=Path(args.jobs_dir),
            run_name=run_name,
            env_backend=args.env,
            n_concurrent=args.n_concurrent,
            model=args.model,
            mode=args.mode,
            target=target,
            extra_skills=args.skill,
        )
        lf_report = _maybe_report_to_langfuse(
            enabled=not args.no_langfuse,
            dataset_name=args.dataset_name,
            run_name=run_name,
            run_description=f"Harbor eval run {run_name}",
            tasks=tasks,
            records=records,
        )
        out_dir = Path(args.output_dir) if args.output_dir else job_dir
        out_dir.mkdir(parents=True, exist_ok=True)
        md = render_single_run_markdown(
            run_name=run_name,
            records=records,
            langfuse_report=lf_report,
        )
        (out_dir / "summary.md").write_text(md, encoding="utf-8")
        summary_payload = {
            "run_name": run_name,
            "job_dir": str(job_dir),
            "langfuse": asdict(lf_report) if lf_report else None,
            "trials": [
                {
                    "task_id": r.task_id,
                    "tier": r.tier,
                    "passed": r.passed,
                    "reward": r.reward,
                    "total_tokens": r.total_tokens,
                    "tool_errors": r.tool_errors,
                    "duration_seconds": r.duration_seconds,
                    "skills_read": r.skills_read,
                }
                for r in records
            ],
        }
        (out_dir / "summary.json").write_text(json.dumps(summary_payload, indent=2) + "\n", encoding="utf-8")
        print(md)
        return 0

    if args.subcommand == "compare":
        ts = datetime.now(UTC).strftime("%Y%m%d-%H%M%S")
        base_run_name = f"baseline-{_slugify_run_label(args.baseline)}-{ts}"
        cand_run_name = f"candidate-{_slugify_run_label(args.candidate)}-{ts}"
        tiers = _parse_csv_list(args.tier)
        task_names = _parse_csv_list(args.task)
        tasks_dir = Path(args.tasks_dir)
        jobs_dir = Path(args.jobs_dir)

        with materialize_target_ref(
            args.baseline,
            existing_job_dir=args.baseline_job_dir,
            design_system_rel_path=args.design_system_path,
            eval_tasks_dir=args.eval_tasks_dir,
        ) as base_target:
            _, base_tasks, base_records = execute_harbor_suite(
                tasks_dir=tasks_dir,
                tiers=tiers,
                task_names=task_names,
                jobs_dir=jobs_dir,
                run_name=base_run_name,
                env_backend=args.env,
                n_concurrent=args.n_concurrent,
                model=args.model,
                mode=args.mode,
                target=base_target,
                require_target_tasks=args.require_target_tasks,
                eval_mode=args.eval_mode,
            )

        with materialize_target_ref(
            args.candidate,
            existing_job_dir=args.candidate_job_dir,
            design_system_rel_path=args.design_system_path,
            eval_tasks_dir=args.eval_tasks_dir,
        ) as cand_target:
            _, cand_tasks, cand_records = execute_harbor_suite(
                tasks_dir=tasks_dir,
                tiers=tiers,
                task_names=task_names,
                jobs_dir=jobs_dir,
                run_name=cand_run_name,
                env_backend=args.env,
                n_concurrent=args.n_concurrent,
                model=args.model,
                mode=args.mode,
                target=cand_target,
                require_target_tasks=args.require_target_tasks,
                eval_mode=args.eval_mode,
            )

        base_lf = _maybe_report_to_langfuse(
            enabled=not args.no_langfuse,
            dataset_name=args.dataset_name,
            run_name=base_run_name,
            run_description=f"Baseline ({args.baseline})",
            tasks=base_tasks,
            records=base_records,
        )
        cand_lf = _maybe_report_to_langfuse(
            enabled=not args.no_langfuse,
            dataset_name=args.dataset_name,
            run_name=cand_run_name,
            run_description=f"Candidate ({args.candidate})",
            tasks=cand_tasks,
            records=cand_records,
        )

        compare_url = ""
        if base_lf is not None and cand_lf is not None:
            cfg = LangfuseConfig.from_env()
            if cfg is not None:
                with LangfuseReporter(cfg, dataset_name=args.dataset_name) as reporter:
                    compare_url = reporter.build_compare_url(
                        cand_lf.project_id,
                        cand_lf.dataset_id,
                        base_lf.dataset_run_id,
                        cand_lf.dataset_run_id,
                    )

        scorecard = evaluate_ab_scorecard(
            baseline_records=base_records,
            candidate_records=cand_records,
            baseline_ref=args.baseline,
            candidate_ref=args.candidate,
            baseline_run_name=base_run_name,
            candidate_run_name=cand_run_name,
            langfuse_compare_url=compare_url,
            max_token_delta_pct=args.max_token_delta_pct,
        )
        scorecard_md = render_scorecard_markdown(scorecard)

        out_dir = Path(args.output_dir)
        out_dir.mkdir(parents=True, exist_ok=True)
        (out_dir / "scorecard.json").write_text(
            json.dumps(scorecard, indent=2) + "\n",
            encoding="utf-8",
        )
        (out_dir / "scorecard.md").write_text(scorecard_md, encoding="utf-8")
        print(scorecard_md)

        if args.fail_on_gate and not scorecard["passed"]:
            return 2
        return 0

    return 1


def main() -> None:
    sys.exit(run_cli())


if __name__ == "__main__":
    main()
