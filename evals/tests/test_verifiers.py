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
