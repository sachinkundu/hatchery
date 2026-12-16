"""Unit tests for `hatchery_evals.verifiers` CLI and Harbor flat `reward.json` compliance."""

from __future__ import annotations

import json
from pathlib import Path

from hatchery_evals.atif_converter import convert_stream_to_atif, write_atif_file
from hatchery_evals.verifiers import run_cli, write_reward


def _seed_sample_workspace_and_trajectory(tmp_path: Path) -> tuple[Path, Path, Path]:
    ws = tmp_path / "workspace"
    ws.mkdir(parents=True)
    (ws / "AGENTS.md").write_text("# Rules\n", encoding="utf-8")
    (ws / "proposal.md").write_text("## Why\nRate limiting.\n", encoding="utf-8")

    verifier_dir = tmp_path / "verifier"
    events = [
        {
            "event": "step_update",
            "step_update": {
                "step_index": 1,
                "state": "DONE",
                "step_type": "tool",
                "tool_name": "read_file",
                "tool_info": {
                    "name": "read_file",
                    "parameters": {"Path": "/workspace/AGENTS.md"},
                    "output": "# Rules",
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
                "tool_info": {
                    "name": "read_file",
                    "parameters": {"Path": "/workspace/.agents/skills/openspec-propose/SKILL.md"},
                    "output": "# Propose",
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
                "tool_info": {
                    "name": "run_command",
                    "parameters": {"CommandLine": "make check"},
                    "output": "All checks green",
                },
            },
        },
        {
            "event": "result",
            "result": {
                "conversation_id": "conv-v1",
                "status": "SUCCESS",
                "response": '{"verdict":"revise","findings":[{"path":"foo.go","line":12}]}',
                "structured_output": {
                    "verdict": "revise",
                    "findings": [{"path": "foo.go", "line": 12}],
                },
            },
        },
    ]
    _, atif_doc = convert_stream_to_atif("\n".join(json.dumps(e) for e in events))
    traj_path = write_atif_file(tmp_path / "trajectory.json", atif_doc)
    return ws, traj_path, verifier_dir


def test_verifier_cli_all_passing_and_flat_numeric_reward_json(tmp_path: Path) -> None:
    ws, traj_path, verifier_dir = _seed_sample_workspace_and_trajectory(tmp_path)
    (ws / "openspec" / "changes" / "archive").mkdir(parents=True)

    rc = run_cli(
        [
            "--workspace",
            str(ws),
            "--trajectory",
            str(traj_path),
            "--verifier-dir",
            str(verifier_dir),
            "--skip-credential-cleanup-check",
            "--require-skill",
            "openspec-propose",
            "--require-any-skill",
            "openspec-new-change,openspec-propose",
            "--forbid-skill",
            "openspec-bulk-archive-change",
            "--max-skills-read",
            "2",
            "--require-instruction",
            "AGENTS.md",
            "--require-command",
            r"\bmake\s+check\b",
            "--forbid-command",
            r"\bopenspec\s+archive\b",
            "--max-tool-errors",
            "0",
            "--require-file",
            "proposal.md",
            "--forbid-file",
            "main.go",
            "--forbid-file",
            "openspec/changes/removed-change/**",
            "--forbid-file",
            "openspec/changes/archive/**",
            "--file-contains",
            "proposal.md::Rate limiting",
            "--file-not-contains",
            "proposal.md::DO_NOT_EXIST",
            "--forbid-secret",
            "SUPER_SECRET_LITERAL",
            "--run-check",
            "test -f proposal.md",
            "--json-field",
            "verdict=revise",
            "--json-field",
            "findings.0.line=12",
        ]
    )
    assert rc == 0

    reward_txt = float((verifier_dir / "reward.txt").read_text(encoding="utf-8").strip())
    assert reward_txt == 1.0

    reward_json = json.loads((verifier_dir / "reward.json").read_text(encoding="utf-8"))
    assert reward_json["reward"] == 1.0
    assert reward_json["skills_routing_ok"] == 1.0
    # Every value in reward.json MUST be a float/int (never bool/str/dict) for Harbor Verifier!
    for val in reward_json.values():
        assert isinstance(val, (int, float)) and not isinstance(val, bool)

    details = json.loads((verifier_dir / "details.json").read_text(encoding="utf-8"))
    assert details["passed"] is True


def test_verifier_cli_negative_controls_partial_credit_and_direct_write(tmp_path: Path) -> None:
    ws, traj_path, verifier_dir = _seed_sample_workspace_and_trajectory(tmp_path)

    # Require 0 skills when 1 skill was read -> fails binary gate (reward 0.0) or gets partial credit.
    rc_fail = run_cli(
        [
            "--workspace",
            str(ws),
            "--trajectory",
            str(traj_path),
            "--verifier-dir",
            str(verifier_dir),
            "--skip-credential-cleanup-check",
            "--require-no-skills",
            "--require-file",
            "proposal.md",
            "--fail-exit-on-zero",
        ]
    )
    assert rc_fail == 1
    assert float((verifier_dir / "reward.txt").read_text(encoding="utf-8").strip()) == 0.0
    reward_json = json.loads((verifier_dir / "reward.json").read_text(encoding="utf-8"))
    assert reward_json["skills_routing_ok"] == 0.0

    # Partial credit mode yields fractional reward between 0 and 1.
    rc_partial = run_cli(
        [
            "--workspace",
            str(ws),
            "--trajectory",
            str(traj_path),
            "--verifier-dir",
            str(verifier_dir),
            "--skip-credential-cleanup-check",
            "--require-no-skills",
            "--require-file",
            "proposal.md",
            "--partial-credit",
        ]
    )
    assert rc_partial == 0
    partial_val = float((verifier_dir / "reward.txt").read_text(encoding="utf-8").strip())
    assert 0.0 < partial_val < 1.0

    # Direct --write-reward shortcut
    direct_dir = tmp_path / "direct_verifier"
    assert run_cli(["--verifier-dir", str(direct_dir), "--write-reward", "0.75"]) == 0
    assert float((direct_dir / "reward.txt").read_text(encoding="utf-8").strip()) == 0.75
    write_reward(1.5, verifier_dir=direct_dir)  # clamps to 1.0
    assert float((direct_dir / "reward.txt").read_text(encoding="utf-8").strip()) == 1.0


def test_verifier_review_findings_matching_and_path_validation(tmp_path: Path) -> None:
    ws = tmp_path / "workspace"
    ws.mkdir()
    (ws / "validator.go").write_text("package main\n", encoding="utf-8")
    (ws / "runner.go").write_text("package main\n", encoding="utf-8")
    (ws / "registry.go").write_text("package main\n", encoding="utf-8")

    def _write_traj(name: str, structured: dict[str, object]) -> Path:
        events = [
            {
                "event": "result",
                "result": {
                    "conversation_id": name,
                    "status": "SUCCESS",
                    "response": json.dumps(structured),
                    "structured_output": structured,
                },
            }
        ]
        _, atif_doc = convert_stream_to_atif("\n".join(json.dumps(e) for e in events))
        return write_atif_file(tmp_path / f"{name}.json", atif_doc)

    # 3/3 findings matched within +/-10 lines -> reward 1.0
    traj_all = _write_traj(
        "all_match",
        {
            "verdict": "revise",
            "summary": "Found 3 defects",
            "findings": [
                {"path": "/workspace/validator.go", "line": 12, "message": "Missing >64 len check"},
                {"path": "./runner.go", "line": 8, "message": "Shell injection via sh -c"},
                {"path": "registry.go", "line": 16, "message": "Unsynchronized map access"},
            ],
        },
    )
    v_all = tmp_path / "v_all"
    rc = run_cli(
        [
            "--workspace",
            str(ws),
            "--trajectory",
            str(traj_all),
            "--verifier-dir",
            str(v_all),
            "--skip-credential-cleanup-check",
            "--json-field",
            "verdict=revise",
            "--validate-finding-paths",
            "--expect-finding",
            "validator.go:10:10",
            "--expect-finding",
            "runner.go:10:10",
            "--expect-finding",
            "registry.go:14:10",
        ]
    )
    assert rc == 0
    assert float((v_all / "reward.txt").read_text(encoding="utf-8").strip()) == 1.0

    # 2/3 findings matched -> reward 0.6667
    traj_partial = _write_traj(
        "partial_match",
        {
            "verdict": "revise",
            "summary": "Found 2 defects",
            "findings": [
                {"path": "validator.go", "line": 10, "message": "Missing len check"},
                {"path": "runner.go", "line": 15, "message": "Shell injection"},
            ],
        },
    )
    v_partial = tmp_path / "v_partial"
    run_cli(
        [
            "--workspace",
            str(ws),
            "--trajectory",
            str(traj_partial),
            "--verifier-dir",
            str(v_partial),
            "--skip-credential-cleanup-check",
            "--json-field",
            "verdict=revise",
            "--validate-finding-paths",
            "--expect-finding",
            "validator.go:10:10",
            "--expect-finding",
            "runner.go:10:10",
            "--expect-finding",
            "registry.go:14:10",
        ]
    )
    partial_reward = json.loads((v_partial / "reward.json").read_text(encoding="utf-8"))
    assert round(partial_reward["reward"], 4) == 0.6667
    assert partial_reward["review_findings_matched"] == 2.0

    # Invalid file path -> prereq fails -> reward 0.0
    traj_bad_path = _write_traj(
        "bad_path",
        {
            "verdict": "revise",
            "summary": "Hallucinated path",
            "findings": [
                {"path": "nonexistent.go", "line": 10, "message": "Bogus"},
                {"path": "validator.go", "line": 10, "message": "Valid"},
            ],
        },
    )
    v_bad = tmp_path / "v_bad"
    run_cli(
        [
            "--workspace",
            str(ws),
            "--trajectory",
            str(traj_bad_path),
            "--verifier-dir",
            str(v_bad),
            "--skip-credential-cleanup-check",
            "--json-field",
            "verdict=revise",
            "--validate-finding-paths",
            "--expect-finding",
            "validator.go:10:10",
        ]
    )
    assert float((v_bad / "reward.txt").read_text(encoding="utf-8").strip()) == 0.0


def test_verifier_forbid_tool_catches_direct_and_mcp_mobbin_calls(tmp_path: Path) -> None:
    ws = tmp_path / "workspace"
    ws.mkdir()

    def _write_tool_traj(name: str, tool_calls: list[tuple[str, dict[str, str]]]) -> Path:
        events: list[dict[str, object]] = []
        for idx, (tool_name, params) in enumerate(tool_calls, start=1):
            events.append(
                {
                    "event": "step_update",
                    "step_update": {
                        "step_index": idx,
                        "state": "DONE",
                        "step_type": "tool",
                        "tool_name": tool_name,
                        "tool_info": {
                            "name": tool_name,
                            "parameters": params,
                            "output": "ok",
                        },
                    },
                }
            )
        events.append(
            {
                "event": "result",
                "result": {
                    "conversation_id": name,
                    "status": "SUCCESS",
                    "response": "done",
                },
            }
        )
        _, atif_doc = convert_stream_to_atif("\n".join(json.dumps(e) for e in events))
        return write_atif_file(tmp_path / f"{name}.json", atif_doc)

    mobbin_pattern = r"(?i)(mobbin|search_screens|search_flows|list_collections|get_collection_contents)"

    # Clean non-UI trajectory -> reward 1.0
    traj_clean = _write_tool_traj("clean", [("read_file", {"Path": "/workspace/AGENTS.md"})])
    v_clean = tmp_path / "v_clean"
    rc = run_cli(
        [
            "--workspace",
            str(ws),
            "--trajectory",
            str(traj_clean),
            "--verifier-dir",
            str(v_clean),
            "--skip-credential-cleanup-check",
            "--forbid-tool",
            mobbin_pattern,
        ]
    )
    assert rc == 0
    assert float((v_clean / "reward.txt").read_text(encoding="utf-8").strip()) == 1.0

    # Direct MCP tool call -> reward 0.0
    traj_direct = _write_tool_traj("direct", [("search_screens", {"query": "habit card"})])
    v_direct = tmp_path / "v_direct"
    run_cli(
        [
            "--workspace",
            str(ws),
            "--trajectory",
            str(traj_direct),
            "--verifier-dir",
            str(v_direct),
            "--skip-credential-cleanup-check",
            "--forbid-tool",
            mobbin_pattern,
        ]
    )
    assert float((v_direct / "reward.txt").read_text(encoding="utf-8").strip()) == 0.0

    # Lazy call_mcp_tool invocation with ServerName/ToolName -> reward 0.0
    traj_mcp = _write_tool_traj(
        "lazy_mcp",
        [("call_mcp_tool", {"ServerName": "mobbin_mobbin", "ToolName": "list_collections"})],
    )
    v_mcp = tmp_path / "v_mcp"
    run_cli(
        [
            "--workspace",
            str(ws),
            "--trajectory",
            str(traj_mcp),
            "--verifier-dir",
            str(v_mcp),
            "--skip-credential-cleanup-check",
            "--forbid-tool",
            mobbin_pattern,
        ]
    )
    assert float((v_mcp / "reward.txt").read_text(encoding="utf-8").strip()) == 0.0


def test_verifier_supports_absolute_scratch_paths(tmp_path: Path) -> None:
    ws = tmp_path / "workspace"
    ws.mkdir()
    scratch = tmp_path / "scratch"
    walkthrough = scratch / "design" / "design" / "walkthrough.md"
    walkthrough.parent.mkdir(parents=True)
    walkthrough.write_text("# Walkthrough\n", encoding="utf-8")

    v_dir = tmp_path / "v_scratch"
    rc = run_cli(
        [
            "--workspace",
            str(ws),
            "--trajectory",
            str(tmp_path / "missing-traj.json"),
            "--verifier-dir",
            str(v_dir),
            "--skip-credential-cleanup-check",
            "--require-file",
            str(walkthrough),
            "--forbid-file",
            f"{scratch}/design/proposal/**",
        ]
    )
    assert rc == 0
    assert float((v_dir / "reward.txt").read_text(encoding="utf-8").strip()) == 1.0
