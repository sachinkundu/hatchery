"""Unit tests for `hatchery_evals.atif_converter` (redaction + Harbor ATIF-v1.6 parity)."""

from __future__ import annotations

import json
from datetime import UTC, datetime
from pathlib import Path

from harbor.models.trajectories import Trajectory

from hatchery_evals.atif_converter import (
    ATIF_SCHEMA_VERSION,
    REDACTED_PLACEHOLDER,
    classify_instruction_path,
    classify_skill_path,
    convert_stream_to_atif,
    enforce_atif_size_limit,
    extract_secret_literals,
    marshal_atif_json,
    parse_stream_json,
    sanitize,
    sanitize_map,
    truncate_bytes,
    truncate_span_io,
    write_atif_file,
)


def test_sanitize_scrubs_all_credential_patterns_and_extra_literals() -> None:
    # Build synthetic low-entropy test tokens dynamically so secret scanners never false-positive.
    bearer = "Bearer " + "synthetic_oauth_val_99"
    basic = "Basic " + "dXNlcjpwYXNz"
    gh_pat = "ghp_" + "syntheticpat12345"
    lf_sec = "sk-lf-" + "syntheticlf123"
    lf_pub = "pk-lf-" + "syntheticlf456"
    lin_key = "lin_api_" + "syntheticlin123"
    custom_bundle = json.dumps(
        {
            "access_token": "custom_oauth_access_value",
            "refresh_token": "custom_oauth_refresh_value",
        }
    )
    literals = extract_secret_literals(custom_bundle)
    assert "custom_oauth_access_value" in literals
    assert "custom_oauth_refresh_value" in literals

    sample = (
        f"Auth: {bearer} / {basic} / {gh_pat} / {lf_sec} / {lf_pub} / {lin_key} "
        "url=https://gituser:gitpass@forgejo.local/repo.git "
        'json={"access_token": "inline_tok"} '
        "query=https://api.local/cb?refresh_token=q_refresh&ok=1 "
        "leaked=custom_oauth_access_value"
    )
    scrubbed = sanitize(sample, extra_secrets=literals)

    for forbidden in (
        "synthetic_oauth_val_99",
        "dXNlcjpwYXNz",
        gh_pat,
        lf_sec,
        lf_pub,
        lin_key,
        "gituser:gitpass",
        "inline_tok",
        "q_refresh",
        "custom_oauth_access_value",
    ):
        assert forbidden not in scrubbed
    assert REDACTED_PLACEHOLDER in scrubbed


def test_sanitize_map_and_truncate_utf8_boundaries() -> None:
    nested = {
        "access-token": "should_hide",
        "nested": {"apiKey": "hide_too", "safe": "hello", "items": ["Bearer " + "tok12345"]},
    }
    clean = sanitize_map(nested)
    assert clean["access-token"] == REDACTED_PLACEHOLDER
    assert clean["nested"]["apiKey"] == REDACTED_PLACEHOLDER
    assert clean["nested"]["safe"] == "hello"
    assert clean["nested"]["items"] == [f"Bearer {REDACTED_PLACEHOLDER}"]

    unicode_str = "héllo🚀" * 30
    truncated = truncate_bytes(unicode_str, 80)
    assert len(truncated.encode("utf-8")) <= 80
    assert "[truncated " in truncated
    assert truncate_span_io("Bearer " + "tok12345") == f"Bearer {REDACTED_PLACEHOLDER}"


def test_classify_skill_and_instruction_paths() -> None:
    assert classify_skill_path("/workspace/.agents/skills/openspec-propose/SKILL.md") == "openspec-propose"
    assert classify_skill_path("skills/gcalendar/SKILL.md") == "gcalendar"
    assert classify_skill_path("/home/hatchery/.agents/skills/run-e2e/SKILL.md") == "run-e2e"
    assert classify_skill_path("SKILL.md") == "SKILL.md"
    assert classify_skill_path("internal/foo/bar.go") == ""

    assert classify_instruction_path("/workspace/AGENTS.md") == "AGENTS.md"
    assert classify_instruction_path("openspec/config.yaml") == "openspec/config.yaml"
    assert classify_instruction_path("/workspace/.agents/rules/go.md") == ".agents/rules/go.md"
    assert classify_instruction_path("README.md") == ""


def test_stream_json_to_valid_harbor_atif_and_behavioral_summary(tmp_path: Path) -> None:
    custom_secret = "ephemeral_shm_secret_token_value"
    events = [
        {
            "event": "init",
            "conversation_id": "conv-123",
            "init": {
                "cwd": "/workspace",
                "model": "gemini-3-flash",
                "permission_mode": "auto",
                "tools": ["read_file", "run_command", "invoke_subagent"],
            },
        },
        {
            "event": "step_update",
            "step_update": {
                "step_index": 1,
                "state": "DONE",
                "step_type": "tool",
                "tool_name": "read_file",
                "duration_seconds": 0.25,
                "tool_info": {
                    "name": "read_file",
                    "parameters": {"Path": "/workspace/AGENTS.md"},
                    "output": "# Repo Rules",
                },
            },
        },
        {
            "event": "step_update",
            "step_update": {
                "step_index": 2,
                "state": "DONE",
                "step_type": "tool",
                "tool_name": "read_file",
                "duration_seconds": 0.3,
                "tool_info": {
                    "name": "read_file",
                    "parameters": {"Path": "/workspace/.agents/skills/openspec-apply-change/SKILL.md"},
                    "output": "# Apply Skill",
                },
            },
        },
        {
            "event": "step_update",
            "step_update": {
                "step_index": 3,
                "state": "DONE",
                "step_type": "tool",
                "tool_name": "run_command",
                "duration_seconds": 1.2,
                "tool_info": {
                    "name": "run_command",
                    "parameters": {"CommandLine": "cat openspec/config.yaml && go test ./..."},
                    "output": f"Command exited with code 1\nleaked={custom_secret}",
                },
            },
        },
        {
            "event": "step_update",
            "step_update": {
                "step_index": 4,
                "state": "DONE",
                "step_type": "tool",
                "tool_name": "invoke_subagent",
                "duration_seconds": 0.5,
                "tool_info": {
                    "name": "invoke_subagent",
                    "parameters": {"TypeName": "research", "Role": "Spec Checker"},
                    "output": "ok",
                },
            },
        },
        {
            "event": "step_update",
            "step_update": {
                "step_index": 5,
                "state": "ACTIVE",
                "step_type": "agent_response",
                "text_delta": "Working on ",
            },
        },
        {
            "event": "step_update",
            "step_update": {
                "step_index": 5,
                "state": "DONE",
                "step_type": "agent_response",
                "text_delta": "the fix.",
                "duration_seconds": 0.8,
                "usage": {
                    "input_tokens": 200,
                    "output_tokens": 50,
                    "thinking_tokens": 20,
                    "cache_read_tokens": 100,
                },
            },
        },
        {
            "event": "result",
            "result": {
                "conversation_id": "conv-123",
                "status": "SUCCESS",
                "response": '{"verdict":"approve","summary":"Clean PR"}',
                "structured_output": {"verdict": "approve", "summary": "Clean PR"},
                "duration_seconds": 3.05,
                "finished_reason": "STOP",
                "usage": {
                    "input_tokens": 250,
                    "output_tokens": 75,
                    "thinking_tokens": 25,
                    "cache_read_tokens": 100,
                },
            },
        },
    ]
    ndjson = "\n".join(json.dumps(e) for e in events)
    parsed, atif_doc = convert_stream_to_atif(
        ndjson,
        prompt="Review the workspace",
        agent_version="1.2.6",
        start_time=datetime(2026, 12, 8, 7, 0, 0, tzinfo=UTC),
        job_id="job-1",
        trial_id="trial-1",
        task_id="smoke-hello",
        extra_secrets=[custom_secret],
    )

    assert parsed.conversation_id == "conv-123"
    assert parsed.summary.skills_read == ["openspec-apply-change"]
    assert parsed.summary.instructions_read == ["AGENTS.md", "openspec/config.yaml"]
    assert parsed.summary.tool_call_count == 4
    assert parsed.summary.tool_error_count == 1
    assert len(parsed.summary.failed_commands) == 1
    assert len(parsed.summary.subagents) == 1
    assert parsed.summary.structured_output == {"verdict": "approve", "summary": "Clean PR"}
    assert parsed.summary.usage.total_tokens == 350
    assert parsed.summary.usage.atif_prompt_tokens == 350

    # Validate directly against Harbor's official Pydantic Trajectory schema!
    validated = Trajectory.model_validate(atif_doc)
    assert validated.schema_version == ATIF_SCHEMA_VERSION
    assert validated.session_id == "conv-123"
    assert validated.final_metrics is not None
    assert validated.final_metrics.total_prompt_tokens == 350
    assert validated.final_metrics.total_completion_tokens == 75
    assert validated.final_metrics.total_cached_tokens == 100

    out_file = write_atif_file(tmp_path / "trajectory.json", atif_doc)
    serialized = out_file.read_text(encoding="utf-8")
    assert custom_secret not in serialized
    assert Trajectory.model_validate_json(serialized).session_id == "conv-123"


def test_empty_or_legacy_stdout_and_size_limit() -> None:
    legacy = json.dumps({"conversation_id": "legacy-1", "status": "SUCCESS", "response": "Done!"})
    parsed = parse_stream_json(legacy)
    assert parsed.conversation_id == "legacy-1"
    assert parsed.result is not None and parsed.result.response == "Done!"

    _, empty_atif = convert_stream_to_atif("", prompt="Fallback user prompt")
    validated = Trajectory.model_validate(empty_atif)
    assert len(validated.steps) == 1
    assert validated.steps[0].source == "user"

    huge_doc = dict(empty_atif)
    huge_doc["steps"] = [
        {
            "step_id": 1,
            "source": "agent",
            "message": "A" * 120_000,
        }
    ]
    shrunk = enforce_atif_size_limit(huge_doc, max_bytes=8192)
    assert len(json.dumps(shrunk).encode("utf-8")) <= 8192
    assert len(marshal_atif_json(shrunk).encode("utf-8")) <= 16384


def test_discovery_and_codegraph_metrics_in_atif() -> None:
    stream = "\n".join(
        [
            json.dumps({"event": "init", "conversation_id": "cg-1", "init": {"model": "gemini-4-neon-high"}}),
            json.dumps(
                {
                    "event": "step_update",
                    "step_update": {
                        "step_index": 1,
                        "state": "DONE",
                        "step_type": "tool",
                        "tool_name": "codegraph_explore",
                        "tool_info": {"name": "codegraph_explore", "parameters": {"query": "RunStep"}, "output": "ok"},
                    },
                }
            ),
            json.dumps(
                {
                    "event": "step_update",
                    "step_update": {
                        "step_index": 2,
                        "state": "DONE",
                        "step_type": "tool",
                        "tool_name": "call_mcp_tool",
                        "tool_info": {
                            "name": "call_mcp_tool",
                            "parameters": {"ServerName": "codegraph", "ToolName": "codegraph_explore"},
                            "output": "ok",
                        },
                    },
                }
            ),
            json.dumps(
                {
                    "event": "step_update",
                    "step_update": {
                        "step_index": 3,
                        "state": "DONE",
                        "step_type": "tool",
                        "tool_name": "read_file",
                        "tool_info": {
                            "name": "read_file",
                            "parameters": {"Path": "/workspace/main.go"},
                            "output": "ok",
                        },
                    },
                }
            ),
            json.dumps(
                {
                    "event": "step_update",
                    "step_update": {
                        "step_index": 4,
                        "state": "DONE",
                        "step_type": "tool",
                        "tool_name": "run_command",
                        "tool_info": {
                            "name": "run_command",
                            "parameters": {"command": "rg foo . && cat go.mod && codegraph affected --stdin"},
                            "output": "ok",
                        },
                    },
                }
            ),
            json.dumps(
                {
                    "event": "step_update",
                    "step_update": {
                        "step_index": 5,
                        "state": "DONE",
                        "step_type": "agent_response",
                        "text_delta": "done",
                        "usage": {"input_tokens": 1100, "output_tokens": 40},
                    },
                }
            ),
            json.dumps(
                {
                    "event": "step_update",
                    "step_update": {
                        "step_index": 6,
                        "state": "DONE",
                        "step_type": "agent_response",
                        "text_delta": "done2",
                        "usage": {"input_tokens": 3900, "output_tokens": 60},
                    },
                }
            ),
            json.dumps(
                {
                    "event": "result",
                    "result": {"conversation_id": "cg-1", "status": "SUCCESS", "response": "ok"},
                }
            ),
        ]
    )
    parsed, atif_doc = convert_stream_to_atif(stream, prompt="explore")
    assert parsed.summary.codegraph_calls == 3
    assert parsed.summary.file_read_calls == 2
    assert parsed.summary.search_calls == 1
    assert parsed.summary.peak_turn_input_tokens == 3900
    meta = atif_doc["extra"]["hatchery"]
    assert meta["codegraph_calls"] == 3
    assert meta["file_read_calls"] == 2
    assert meta["search_calls"] == 1
    assert meta["peak_turn_input_tokens"] == 3900
