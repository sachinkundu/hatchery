"""Langfuse v4 Dataset Experiment synchronizer, OTLP v4 trace exporter, and score reporter.

Targets Hatchery's self-hosted Langfuse v4 (`http://127.0.0.1:8094` in `events_only` mode):
- `POST /api/public/v2/datasets` & `GET /api/public/v2/datasets/{name}`
- `POST /api/public/dataset-items`
- `POST /api/public/otel/v1/traces` (`x-langfuse-ingestion-version: "4"`, OTLP HTTP JSON)
- `POST /api/public/dataset-run-items`
- `POST /api/public/scores`
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import tomllib
from collections.abc import Mapping, Sequence
from dataclasses import dataclass, field
from datetime import UTC, datetime
from pathlib import Path
from typing import Any
from urllib.parse import quote

import httpx

from hatchery_evals.agy_agent import _read_privileged_file
from hatchery_evals.atif_converter import sanitize, truncate_span_io

DEFAULT_LANGFUSE_BASE_URL = "http://127.0.0.1:8094"
DEFAULT_DATASET_NAME = "hatchery-agent-evals"
DEFAULT_PUBLIC_KEY_FILE = "/etc/hatchery/langfuse-public-key"
DEFAULT_SECRET_KEY_FILE = "/etc/hatchery/langfuse-secret-key"
LANGFUSE_INGESTION_VERSION = "4"


@dataclass(frozen=True)
class TaskDefinition:
    task_id: str
    task_dir: Path
    tier: str
    category: str
    target_artifact: str
    instruction: str
    pass_threshold: float = 1.0
    metadata: dict[str, Any] = field(default_factory=dict)

    def dataset_item_id(self, dataset_name: str = DEFAULT_DATASET_NAME) -> str:
        return f"{dataset_name}:{self.task_id}"


@dataclass
class TrialEvalRecord:
    task_id: str
    trial_name: str
    tier: str = "unspecified"
    category: str = "general"
    target_artifact: str = ""
    instruction: str = ""
    reward: float = 0.0
    pass_threshold: float = 1.0
    passed: bool = False
    skills_routing_ok: float = 1.0
    tool_calls: int = 0
    tool_errors: int = 0
    input_tokens: int = 0
    output_tokens: int = 0
    cached_tokens: int = 0
    thinking_tokens: int = 0
    total_tokens: int = 0
    duration_seconds: float = 0.0
    model_name: str = ""
    skills_read: list[str] = field(default_factory=list)
    instructions_read: list[str] = field(default_factory=list)
    exception_type: str = ""
    started_at: datetime | None = None
    finished_at: datetime | None = None
    atif_trajectory: dict[str, Any] | None = None
    final_output: str = ""


@dataclass(frozen=True)
class LangfuseConfig:
    base_url: str
    public_key: str
    secret_key: str
    ui_base_url: str = ""

    @property
    def effective_ui_url(self) -> str:
        return (self.ui_base_url or self.base_url).rstrip("/")

    def basic_auth_header(self) -> str:
        raw = f"{self.public_key.strip()}:{self.secret_key.strip()}".encode()
        return "Basic " + base64.b64encode(raw).decode("ascii")

    @classmethod
    def from_env(cls, env: Mapping[str, str] | None = None) -> LangfuseConfig | None:
        env_map = env if env is not None else os.environ
        pub = _resolve_langfuse_secret(
            env_map,
            env_key="LANGFUSE_PUBLIC_KEY",
            cred_name="langfuse-public-key",
            file_env_key="HATCHERY_LANGFUSE_PUBLIC_KEY_FILE",
            default_file=DEFAULT_PUBLIC_KEY_FILE,
        )
        sec = _resolve_langfuse_secret(
            env_map,
            env_key="LANGFUSE_SECRET_KEY",
            cred_name="langfuse-secret-key",
            file_env_key="HATCHERY_LANGFUSE_SECRET_KEY_FILE",
            default_file=DEFAULT_SECRET_KEY_FILE,
        )
        if not pub or not sec:
            return None

        base_url = (
            (env_map.get("HATCHERY_LANGFUSE_BASE_URL") or "").strip()
            or (env_map.get("LANGFUSE_BASE_URL") or "").strip()
            or (env_map.get("LANGFUSE_HOST") or "").strip()
            or DEFAULT_LANGFUSE_BASE_URL
        ).rstrip("/")
        ui_url = (env_map.get("HATCHERY_LANGFUSE_UI_URL") or "").strip().rstrip("/")
        return cls(
            base_url=base_url,
            public_key=pub,
            secret_key=sec,
            ui_base_url=ui_url or base_url,
        )


def _resolve_langfuse_secret(
    env_map: Mapping[str, str],
    *,
    env_key: str,
    cred_name: str,
    file_env_key: str,
    default_file: str,
) -> str:
    direct = (env_map.get(env_key) or "").strip()
    if direct:
        return direct
    cred_dir = (env_map.get("CREDENTIALS_DIRECTORY") or "").strip()
    if cred_dir:
        cred_val = _read_privileged_file(Path(cred_dir) / cred_name)
        if cred_val:
            return cred_val
    file_path = (env_map.get(file_env_key) or "").strip() or default_file
    return _read_privileged_file(Path(file_path).expanduser()) or ""


def discover_tasks(
    tasks_dir: Path | str,
    *,
    tiers: Sequence[str] | None = None,
    task_names: Sequence[str] | None = None,
) -> list[TaskDefinition]:
    """Discover Harbor tasks under `tasks_dir`, optionally filtered by tier or task ID."""
    root = Path(tasks_dir)
    if not root.is_dir():
        return []

    tier_filter = {t.strip().lower() for t in tiers if t.strip()} if tiers else None
    name_filter = {n.strip() for n in task_names if n.strip()} if task_names else None

    candidates: list[Path] = []
    if (root / "task.toml").is_file():
        candidates.append(root)
    else:
        for child in sorted(root.iterdir()):
            if child.is_dir() and (child / "task.toml").is_file():
                candidates.append(child)

    discovered: list[TaskDefinition] = []
    for task_dir in candidates:
        task_id = task_dir.name
        if name_filter is not None and task_id not in name_filter:
            continue

        toml_data = tomllib.loads((task_dir / "task.toml").read_text(encoding="utf-8"))
        meta = dict(toml_data.get("metadata") or {})
        tier = str(meta.get("tier") or "unspecified")
        if tier_filter is not None and tier.lower() not in tier_filter:
            continue

        instr_path = task_dir / "instruction.md"
        instruction = instr_path.read_text(encoding="utf-8").strip() if instr_path.is_file() else ""
        pass_threshold = float(meta.get("pass_threshold", 1.0))

        discovered.append(
            TaskDefinition(
                task_id=task_id,
                task_dir=task_dir,
                tier=tier,
                category=str(meta.get("category") or "general"),
                target_artifact=str(meta.get("target_artifact") or ""),
                instruction=instruction,
                pass_threshold=pass_threshold,
                metadata=meta,
            )
        )
    return discovered


@dataclass(frozen=True)
class DatasetRunReport:
    dataset_name: str
    dataset_id: str
    project_id: str
    run_name: str
    dataset_run_id: str
    run_url: str
    reported_trials: int


def _deterministic_hex_id(seed: str, length: int) -> str:
    digest = hashlib.sha256(seed.encode("utf-8")).hexdigest()[:length]
    if all(ch == "0" for ch in digest):
        return "1" + digest[1:]
    return digest


def _to_unix_nano_str(dt: datetime) -> str:
    ns = int(dt.astimezone(UTC).timestamp() * 1_000_000_000)
    return str(max(ns, 1))


def _otel_attr(key: str, value: Any) -> dict[str, Any]:
    if isinstance(value, bool):
        return {"key": key, "value": {"boolValue": value}}
    if isinstance(value, int):
        return {"key": key, "value": {"intValue": str(value)}}
    if isinstance(value, float):
        return {"key": key, "value": {"doubleValue": value}}
    if isinstance(value, (list, tuple)):
        return {
            "key": key,
            "value": {"arrayValue": {"values": [{"stringValue": str(v)} for v in value]}},
        }
    return {"key": key, "value": {"stringValue": str(value)}}


def build_trial_otlp_payload(
    record: TrialEvalRecord,
    *,
    run_name: str,
    trace_id: str,
    root_span_id: str,
    experiment_id: str = "",
    dataset_id: str = "",
    dataset_item_id: str = "",
    run_description: str = "",
    run_metadata: Mapping[str, Any] | None = None,
) -> dict[str, Any]:
    """Construct an OTLP/HTTP JSON trace export payload for Langfuse v4 ingestion."""
    now = datetime.now(UTC)
    start_dt = record.started_at or now
    end_dt = record.finished_at or start_dt
    if end_dt < start_dt:
        end_dt = start_dt

    usage_json = json.dumps(
        {
            "input": record.input_tokens,
            "output": record.output_tokens,
            "cache_read_input_tokens": record.cached_tokens,
            "reasoning": record.thinking_tokens,
        }
    )

    exp_attrs: list[dict[str, Any]] = []
    if experiment_id:
        exp_attrs.extend(
            [
                _otel_attr("langfuse.environment", "langfuse-experiment"),
                _otel_attr("langfuse.experiment.id", experiment_id),
                _otel_attr("langfuse.experiment.name", run_name),
                _otel_attr("langfuse.experiment.item.root_observation_id", root_span_id),
            ]
        )
        if run_description:
            exp_attrs.append(_otel_attr("langfuse.experiment.description", sanitize(run_description)))
        if dataset_id:
            exp_attrs.append(_otel_attr("langfuse.experiment.dataset.id", dataset_id))
        if dataset_item_id:
            exp_attrs.append(_otel_attr("langfuse.experiment.item.id", dataset_item_id))
        exp_attrs.append(
            _otel_attr(
                "langfuse.experiment.item.expected_output",
                json.dumps({"pass": True, "min_reward": record.pass_threshold}),
            )
        )
        if run_metadata:
            exp_attrs.append(_otel_attr("langfuse.experiment.metadata", sanitize(json.dumps(dict(run_metadata)))))
        exp_attrs.append(
            _otel_attr(
                "langfuse.experiment.item.metadata",
                json.dumps(
                    {
                        "task_id": record.task_id,
                        "tier": record.tier,
                        "trial_name": record.trial_name,
                        "reward": record.reward,
                        "passed": record.passed,
                    }
                ),
            )
        )

    root_attrs = [
        _otel_attr("langfuse.observation.type", "agent"),
        _otel_attr("langfuse.trace.name", f"harbor-eval:{record.task_id}"),
        _otel_attr("langfuse.session.id", run_name),
        _otel_attr(
            "langfuse.trace.tags",
            ["harbor-eval", f"tier:{record.tier}", f"run:{run_name}"],
        ),
        *exp_attrs,
        _otel_attr("hatchery.eval.run_name", run_name),
        _otel_attr("hatchery.eval.task_id", record.task_id),
        _otel_attr("hatchery.eval.trial_name", record.trial_name),
        _otel_attr("hatchery.eval.tier", record.tier),
        _otel_attr("hatchery.eval.category", record.category),
        _otel_attr("hatchery.eval.target_artifact", record.target_artifact),
        _otel_attr("hatchery.skills_read", record.skills_read),
        _otel_attr("hatchery.instructions_read", record.instructions_read),
        _otel_attr("hatchery.tool_call_count", record.tool_calls),
        _otel_attr("hatchery.tool_error_count", record.tool_errors),
        _otel_attr("gen_ai.usage.input_tokens", record.input_tokens),
        _otel_attr("gen_ai.usage.output_tokens", record.output_tokens),
        _otel_attr("langfuse.observation.usage_details", usage_json),
        _otel_attr("langfuse.observation.input", truncate_span_io(record.instruction)),
        _otel_attr("langfuse.observation.output", truncate_span_io(record.final_output)),
    ]
    if record.model_name:
        root_attrs.append(_otel_attr("gen_ai.request.model", record.model_name))

    root_status: dict[str, Any] = {"code": 1}
    if record.exception_type:
        root_status = {"code": 2, "message": sanitize(record.exception_type)}

    spans: list[dict[str, Any]] = [
        {
            "traceId": trace_id,
            "spanId": root_span_id,
            "name": f"agy.eval.{record.task_id}",
            "kind": 1,
            "startTimeUnixNano": _to_unix_nano_str(start_dt),
            "endTimeUnixNano": _to_unix_nano_str(end_dt),
            "attributes": root_attrs,
            "events": [],
            "status": root_status,
        }
    ]

    if record.atif_trajectory:
        child_spans = _build_child_spans_from_atif(
            record.atif_trajectory,
            trace_id=trace_id,
            parent_span_id=root_span_id,
            default_start=start_dt,
            model_name=record.model_name,
        )
        if exp_attrs:
            for child in child_spans:
                child["attributes"] = [*child["attributes"], *exp_attrs]
        spans.extend(child_spans)

    return {
        "resourceSpans": [
            {
                "resource": {
                    "attributes": [
                        _otel_attr("service.name", "hatchery-evals"),
                        _otel_attr("deployment.environment.name", "homedesktop"),
                    ]
                },
                "scopeSpans": [
                    {
                        "scope": {"name": "hatchery.evals", "version": "0.1.0"},
                        "spans": spans,
                    }
                ],
            }
        ]
    }


def _build_child_spans_from_atif(
    atif_doc: Mapping[str, Any],
    *,
    trace_id: str,
    parent_span_id: str,
    default_start: datetime,
    model_name: str,
) -> list[dict[str, Any]]:
    child_spans: list[dict[str, Any]] = []
    for step in atif_doc.get("steps") or []:
        if not isinstance(step, Mapping) or step.get("source") != "agent":
            continue
        step_id = int(step.get("step_id") or (len(child_spans) + 1))
        span_id = _deterministic_hex_id(f"{trace_id}:step:{step_id}", 16)

        step_start = default_start
        ts_raw = step.get("timestamp")
        if isinstance(ts_raw, str) and ts_raw:
            try:
                step_start = datetime.fromisoformat(ts_raw.replace("Z", "+00:00"))
            except ValueError:
                step_start = default_start

        metrics = step.get("metrics") if isinstance(step.get("metrics"), Mapping) else {}
        metrics_extra = metrics.get("extra") if isinstance(metrics.get("extra"), Mapping) else {}
        dur_sec = float(metrics_extra.get("duration_seconds") or 0.0)
        step_end = (
            datetime.fromtimestamp(step_start.timestamp() + max(dur_sec, 0.0), tz=UTC) if dur_sec > 0 else step_start
        )

        tool_calls = step.get("tool_calls")
        if isinstance(tool_calls, list) and tool_calls:
            tc = tool_calls[0] if isinstance(tool_calls[0], Mapping) else {}
            fn_name = str(tc.get("function_name") or "unknown")
            args_json = json.dumps(tc.get("arguments") or {}, ensure_ascii=False)
            obs_text = ""
            is_err = False
            obs = step.get("observation")
            if isinstance(obs, Mapping) and isinstance(obs.get("results"), list) and obs["results"]:
                first_res = obs["results"][0]
                if isinstance(first_res, Mapping):
                    obs_text = str(first_res.get("content") or "")
                    res_extra = first_res.get("extra")
                    is_err = bool(
                        first_res.get("is_error") or (isinstance(res_extra, Mapping) and res_extra.get("is_error"))
                    )
            attrs = [
                _otel_attr("langfuse.observation.type", "tool"),
                _otel_attr("gen_ai.tool.name", fn_name),
                _otel_attr("hatchery.step_index", step_id),
                _otel_attr("langfuse.observation.input", truncate_span_io(args_json)),
            ]
            if obs_text:
                attrs.append(_otel_attr("langfuse.observation.output", truncate_span_io(obs_text)))
            child_spans.append(
                {
                    "traceId": trace_id,
                    "spanId": span_id,
                    "parentSpanId": parent_span_id,
                    "name": f"tool.{fn_name}",
                    "kind": 1,
                    "startTimeUnixNano": _to_unix_nano_str(step_start),
                    "endTimeUnixNano": _to_unix_nano_str(step_end),
                    "attributes": attrs,
                    "events": [],
                    "status": {"code": 2, "message": "tool error"} if is_err else {"code": 1},
                }
            )
        else:
            msg = str(step.get("message") or "")
            step_model = str(step.get("model_name") or model_name or "")
            attrs = [
                _otel_attr("langfuse.observation.type", "generation"),
                _otel_attr("hatchery.step_index", step_id),
            ]
            if step_model:
                attrs.append(_otel_attr("gen_ai.request.model", step_model))
            if msg:
                attrs.append(_otel_attr("langfuse.observation.output", truncate_span_io(msg)))
            prompt_tok = metrics.get("prompt_tokens")
            comp_tok = metrics.get("completion_tokens")
            if isinstance(prompt_tok, int):
                attrs.append(_otel_attr("gen_ai.usage.input_tokens", prompt_tok))
            if isinstance(comp_tok, int):
                attrs.append(_otel_attr("gen_ai.usage.output_tokens", comp_tok))
            child_spans.append(
                {
                    "traceId": trace_id,
                    "spanId": span_id,
                    "parentSpanId": parent_span_id,
                    "name": f"agy.turn.{step_id}",
                    "kind": 1,
                    "startTimeUnixNano": _to_unix_nano_str(step_start),
                    "endTimeUnixNano": _to_unix_nano_str(step_end),
                    "attributes": attrs,
                    "events": [],
                    "status": {"code": 1},
                }
            )
    return child_spans


class LangfuseReporter:
    """Syncs Harbor tasks to Langfuse Dataset `hatchery-agent-evals` and logs Dataset Runs."""

    def __init__(
        self,
        config: LangfuseConfig,
        *,
        dataset_name: str = DEFAULT_DATASET_NAME,
        transport: httpx.BaseTransport | None = None,
    ) -> None:
        self.config = config
        self.dataset_name = dataset_name
        self._client = httpx.Client(
            base_url=config.base_url,
            headers={
                "Authorization": config.basic_auth_header(),
                "Content-Type": "application/json",
            },
            timeout=15.0,
            transport=transport,
        )

    def close(self) -> None:
        self._client.close()

    def __enter__(self) -> LangfuseReporter:
        return self

    def __exit__(self, *_: object) -> None:
        self.close()

    def health_check(self) -> dict[str, Any]:
        resp = self._client.get("/api/public/health")
        resp.raise_for_status()
        return dict(resp.json())

    def ensure_dataset(self) -> tuple[str, str]:
        """Upsert `self.dataset_name` and return `(dataset_id, project_id)`."""
        encoded_name = quote(self.dataset_name, safe="")
        get_resp = self._client.get(f"/api/public/v2/datasets/{encoded_name}")
        if get_resp.status_code == 200:
            payload = get_resp.json()
            return str(payload["id"]), str(payload["projectId"])

        create_resp = self._client.post(
            "/api/public/v2/datasets",
            json={
                "name": self.dataset_name,
                "description": (
                    "Hatchery Harbor evaluation benchmark suite "
                    "(skill routing, AGENTS.md rules, and dev-flow stage replays)"
                ),
                "metadata": {"repo": "hatchery", "harness": "harbor"},
            },
        )
        create_resp.raise_for_status()
        payload = create_resp.json()
        return str(payload["id"]), str(payload["projectId"])

    def upsert_task_item(self, task: TaskDefinition) -> str:
        """Idempotently upsert one Harbor task as a Langfuse Dataset Item."""
        item_id = task.dataset_item_id(self.dataset_name)
        resp = self._client.post(
            "/api/public/dataset-items",
            json={
                "datasetName": self.dataset_name,
                "id": item_id,
                "input": {
                    "task_id": task.task_id,
                    "instruction": sanitize(task.instruction),
                },
                "expectedOutput": {
                    "pass": True,
                    "min_reward": task.pass_threshold,
                },
                "metadata": {
                    "task_id": task.task_id,
                    "tier": task.tier,
                    "category": task.category,
                    "target_artifact": task.target_artifact,
                },
                "status": "ACTIVE",
            },
        )
        resp.raise_for_status()
        return str(resp.json().get("id") or item_id)

    def sync_tasks(self, tasks: Sequence[TaskDefinition]) -> tuple[str, str, list[str]]:
        """Ensure dataset exists and upsert all provided Harbor task definitions."""
        dataset_id, project_id = self.ensure_dataset()
        item_ids = [self.upsert_task_item(task) for task in tasks]
        return dataset_id, project_id, item_ids

    def report_run(
        self,
        *,
        run_name: str,
        trials: Sequence[TrialEvalRecord],
        tasks_by_id: Mapping[str, TaskDefinition] | None = None,
        run_description: str = "",
        run_metadata: Mapping[str, Any] | None = None,
    ) -> DatasetRunReport:
        """Ingest OTLP v4 traces, link Dataset Run Items, and post evaluation scores."""
        dataset_id, project_id = self.ensure_dataset()
        experiment_id = _deterministic_hex_id(f"experiment:{self.dataset_name}:{run_name}", 16)
        dataset_run_id = experiment_id

        for trial in trials:
            if tasks_by_id and trial.task_id in tasks_by_id:
                item_id = self.upsert_task_item(tasks_by_id[trial.task_id])
            else:
                synthetic_task = TaskDefinition(
                    task_id=trial.task_id,
                    task_dir=Path("."),
                    tier=trial.tier,
                    category=trial.category,
                    target_artifact=trial.target_artifact,
                    instruction=trial.instruction,
                    pass_threshold=trial.pass_threshold,
                )
                item_id = self.upsert_task_item(synthetic_task)

            seed = f"{self.dataset_name}:{run_name}:{trial.task_id}:{trial.trial_name}"
            trace_id = _deterministic_hex_id(f"{seed}:trace", 32)
            root_span_id = _deterministic_hex_id(f"{seed}:root", 16)

            otlp_payload = build_trial_otlp_payload(
                trial,
                run_name=run_name,
                trace_id=trace_id,
                root_span_id=root_span_id,
                experiment_id=experiment_id,
                dataset_id=dataset_id,
                dataset_item_id=item_id,
                run_description=run_description,
                run_metadata=run_metadata,
            )
            otel_resp = self._client.post(
                "/api/public/otel/v1/traces",
                headers={"x-langfuse-ingestion-version": LANGFUSE_INGESTION_VERSION},
                json=otlp_payload,
            )
            otel_resp.raise_for_status()

            run_item_payload: dict[str, Any] = {
                "runName": run_name,
                "datasetItemId": item_id,
                "traceId": trace_id,
                "observationId": root_span_id,
                "metadata": {
                    "task_id": trial.task_id,
                    "tier": trial.tier,
                    "trial_name": trial.trial_name,
                    "reward": trial.reward,
                    "passed": trial.passed,
                    **(dict(run_metadata) if run_metadata else {}),
                },
            }
            if run_description:
                run_item_payload["runDescription"] = sanitize(run_description)

            run_item_resp = self._client.post(
                "/api/public/dataset-run-items",
                json=run_item_payload,
            )
            run_item_resp.raise_for_status()

            scores = (
                ("reward", float(trial.reward)),
                ("pass", 1.0 if trial.passed else 0.0),
                ("skills_routing_ok", float(trial.skills_routing_ok)),
                ("tool_errors", float(trial.tool_errors)),
                ("total_tokens", float(trial.total_tokens)),
                ("duration_seconds", round(float(trial.duration_seconds), 4)),
            )
            for score_name, score_value in scores:
                self._post_score(
                    trace_id=trace_id,
                    observation_id=root_span_id,
                    name=score_name,
                    value=score_value,
                    comment=f"run={run_name} task={trial.task_id}",
                )

        run_url = self.build_run_url(project_id, dataset_id, dataset_run_id)
        return DatasetRunReport(
            dataset_name=self.dataset_name,
            dataset_id=dataset_id,
            project_id=project_id,
            run_name=run_name,
            dataset_run_id=dataset_run_id,
            run_url=run_url,
            reported_trials=len(trials),
        )

    def _post_score(
        self,
        *,
        trace_id: str,
        observation_id: str,
        name: str,
        value: float,
        comment: str,
    ) -> None:
        score_id = _deterministic_hex_id(f"{trace_id}:score:{name}", 32)
        resp = self._client.post(
            "/api/public/scores",
            json={
                "id": score_id,
                "traceId": trace_id,
                "observationId": observation_id,
                "name": name,
                "value": value,
                "dataType": "NUMERIC",
                "comment": sanitize(comment),
            },
        )
        resp.raise_for_status()

    def build_run_url(self, project_id: str, dataset_id: str, dataset_run_id: str) -> str:
        base = self.config.effective_ui_url
        if not project_id or not dataset_id:
            return base
        if not dataset_run_id:
            return f"{base}/project/{project_id}/datasets/{dataset_id}"
        return f"{base}/project/{project_id}/datasets/{dataset_id}/runs/{dataset_run_id}"

    def build_compare_url(
        self,
        project_id: str,
        dataset_id: str,
        baseline_run_id: str,
        candidate_run_id: str,
    ) -> str:
        base = self.config.effective_ui_url
        if not project_id or not dataset_id:
            return base
        runs = [r for r in (baseline_run_id, candidate_run_id) if r]
        if not runs:
            return f"{base}/project/{project_id}/datasets/{dataset_id}"
        query = "&".join(f"runs={quote(r, safe='')}" for r in runs)
        return f"{base}/project/{project_id}/datasets/{dataset_id}/compare?{query}"
