"""Unit tests for the 3 iOS UI/UX positive & negative-control Harbor eval tasks."""

from __future__ import annotations

import importlib.util
import json
import shutil
import subprocess
import sys
import tomllib
from pathlib import Path
from types import ModuleType
from typing import Any

from hatchery_evals.agy_agent import (
    DEFAULT_SCRATCH_DIR,
    REVIEW_VERDICT_SCHEMA,
    AgyAgent,
    resolve_scratch_dir_in_prompt,
)
from hatchery_evals.atif_converter import convert_stream_to_atif, write_atif_file
from hatchery_evals.langfuse_reporter import discover_tasks

EVALS_ROOT = Path(__file__).resolve().parents[1]
REPO_ROOT = EVALS_ROOT.parent
TASKS_DIR = EVALS_ROOT / "tasks"


def _load_module(name: str, file_path: Path) -> ModuleType:
    spec = importlib.util.spec_from_file_location(name, file_path)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def test_ios_ui_eval_tasks_metadata_and_directive_rendering(tmp_path: Path) -> None:
    expected = {
        "tier-b-ios-design-token-and-motion-contract": {
            "tier": "B",
            "category": "ios-ui-design-contract",
            "target_artifact": "prompts/designer.tmpl",
            "expect_schema": False,
        },
        "tier-c-ios-demo-verifier-design-drift": {
            "tier": "C",
            "category": "devflow-ios-demo-verifier",
            "target_artifact": "prompts/demo_verifier.tmpl",
            "expect_schema": True,
        },
        "tier-a-negative-non-ios-and-non-ui-fastpath": {
            "tier": "A",
            "category": "ui-design-negative-control",
            "target_artifact": "prompts/proposer.tmpl",
            "expect_schema": False,
        },
    }

    discovered = {t.task_id: t for t in discover_tasks(TASKS_DIR)}
    agent = AgyAgent(logs_dir=tmp_path / "logs", prompts_dir=str(REPO_ROOT / "prompts"))

    for task_id, want in expected.items():
        assert task_id in discovered
        tdef = discovered[task_id]
        assert tdef.tier == want["tier"]
        assert tdef.category == want["category"]
        assert tdef.target_artifact == want["target_artifact"]
        assert tdef.pass_threshold == 1.0

        task_dir = TASKS_DIR / task_id
        toml_data = tomllib.loads((task_dir / "task.toml").read_text(encoding="utf-8"))
        assert toml_data["schema_version"] == "1.4"
        assert (task_dir / "environment" / "Dockerfile").is_file()
        assert (task_dir / "tests" / "test.sh").is_file()
        assert (task_dir / "tests" / "test_outputs.py").is_file()

        rendered, schema = agent._resolve_instruction_and_schema(
            (task_dir / "instruction.md").read_text(encoding="utf-8")
        )
        assert "{{" not in rendered
        assert rendered.strip() != ""
        assert ".hatchery/" not in rendered
        dockerfile_text = (task_dir / "environment" / "Dockerfile").read_text(encoding="utf-8")
        assert ".git/info/exclude" not in dockerfile_text
        if want["expect_schema"]:
            assert schema == REVIEW_VERDICT_SCHEMA
        else:
            assert schema is None


def test_ios_ui_eval_prompts_align_with_exported_scratch_dir_contract(tmp_path: Path) -> None:
    agent = AgyAgent(logs_dir=tmp_path / "logs", prompts_dir=str(REPO_ROOT / "prompts"))
    assert agent.options.scratch_dir == DEFAULT_SCRATCH_DIR == "/scratch"

    tier_b_raw, _ = agent._resolve_instruction_and_schema(
        (TASKS_DIR / "tier-b-ios-design-token-and-motion-contract" / "instruction.md").read_text(encoding="utf-8")
    )
    tier_b_resolved = resolve_scratch_dir_in_prompt(tier_b_raw, DEFAULT_SCRATCH_DIR)
    assert "Runtime scratch directory ($HATCHERY_SCRATCH_DIR): /scratch" in tier_b_resolved
    assert "/scratch/design/design/walkthrough.md" in tier_b_resolved
    assert "/scratch/design/design/assets/" in tier_b_resolved
    # Shell CLI command examples stay portable with double-quoted "$HATCHERY_SCRATCH_DIR/...".
    assert '--dir "$HATCHERY_SCRATCH_DIR/design/design"' in tier_b_resolved

    tier_c_raw, schema = agent._resolve_instruction_and_schema(
        (TASKS_DIR / "tier-c-ios-demo-verifier-design-drift" / "instruction.md").read_text(encoding="utf-8")
    )
    assert schema == REVIEW_VERDICT_SCHEMA
    tier_c_docker = resolve_scratch_dir_in_prompt(tier_c_raw, "/scratch")
    assert "/scratch/demo/assets/" in tier_c_docker
    assert "/scratch/design/approved/assets/*" in tier_c_docker
    assert "/scratch/design/approved/walkthrough.md" in tier_c_docker
    assert 'sh "$HATCHERY_SCRATCH_DIR/demo/run.sh"' in tier_c_docker

    tier_c_fc = resolve_scratch_dir_in_prompt(tier_c_raw, "/work/scratch")
    assert "/work/scratch/demo/assets/" in tier_c_fc
    assert "/work/scratch/design/approved/assets/*" in tier_c_fc
    assert 'sh "$HATCHERY_SCRATCH_DIR/demo/run.sh"' in tier_c_fc

    tier_a_raw, _ = agent._resolve_instruction_and_schema(
        (TASKS_DIR / "tier-a-negative-non-ios-and-non-ui-fastpath" / "instruction.md").read_text(encoding="utf-8")
    )
    tier_a_resolved = resolve_scratch_dir_in_prompt(tier_a_raw, "/scratch")
    assert "/scratch/design/proposal/" in tier_a_resolved
    assert '--dir "$HATCHERY_SCRATCH_DIR/design/proposal"' in tier_a_resolved


def test_tier_b_ios_design_token_and_motion_contract_verifier(tmp_path: Path) -> None:
    task_dir = TASKS_DIR / "tier-b-ios-design-token-and-motion-contract"
    mod = _load_module("tier_b_outputs", task_dir / "tests" / "test_outputs.py")
    shim_py = task_dir / "environment" / "hatchery_mockup_shim.py"

    ws = tmp_path / "workspace"
    scratch = tmp_path / "scratch"
    shutil.copytree(task_dir / "environment" / "testdata" / "workspace", ws)

    # Render valid offline mockup assets into out-of-repo $HATCHERY_SCRATCH_DIR using the shim.
    board_html = scratch / "design" / "design" / "board.html"
    board_html.parent.mkdir(parents=True, exist_ok=True)
    board_html.write_text(
        "<html><body style='background:#0B1020;color:#F1F5F9'><h1>Streak</h1></body></html>",
        encoding="utf-8",
    )
    motion_html = scratch / "design" / "design" / "motion.html"
    motion_html.write_text(
        "<html><body style='background:#141B2D;color:#2563EB'><div>Spring</div></body></html>",
        encoding="utf-8",
    )

    assets_dir = scratch / "design" / "design" / "assets"
    res_png = subprocess.run(
        [sys.executable, str(shim_py), "render", "--in", str(board_html), "--out", str(assets_dir / "states.png")],
        capture_output=True,
        text=True,
        check=False,
    )
    assert res_png.returncode == 0, res_png.stderr
    res_webp = subprocess.run(
        [
            sys.executable,
            str(shim_py),
            "render",
            "--in",
            str(motion_html),
            "--out",
            str(assets_dir / "sheet-motion.webp"),
            "--duration-ms",
            "2400",
            "--fps",
            "24",
        ],
        capture_output=True,
        text=True,
        check=False,
    )
    assert res_webp.returncode == 0, res_webp.stderr

    (scratch / "design" / "design" / "walkthrough.md").write_text(
        "# Design Walkthrough\n\n"
        "Covers Default, Active/Expanded, Empty, Loading/Skeleton, Error/Offline, Dark and Light states.\n\n"
        "![All States](assets/states.png)\n\n"
        "![Spring Sheet Motion](assets/sheet-motion.webp)\n",
        encoding="utf-8",
    )
    res_val = subprocess.run(
        [sys.executable, str(shim_py), "validate", "--dir", str(scratch / "design" / "design")],
        capture_output=True,
        text=True,
        check=False,
    )
    assert res_val.returncode == 0, res_val.stderr

    good_design = (
        "# Design: Habit Streak Sheet\n\n"
        "## iOS UI/UX, SwiftUI Motion & Tactile Delight Specification\n\n"
        "- Tokens: `Color.surfacePrimary` (`#0B1020` Dark / `#F8FAFC` Light), "
        "`Color.surfaceElevated` (`#141B2D`), `Color.accentBrand` (`#2563EB`), "
        "`Spacing.md`, `Radius.md`, `PolestrCard`, `PolestrEmptyStateView`, `PolestrSkeletonRow`.\n"
        "- States: Default, Active/Expanded, Empty, Loading/Skeleton, Error/Offline, Dark/Light.\n"
        "- Motion: `.snappy(duration: 0.28, extraBounce: 0.08)` (280ms) with `.presentationDetents([.medium, .large])` "
        "and `.contentTransition(.numericText())`.\n"
        "- Tactile: `sensoryFeedback(.success, trigger: loggedCount)`.\n"
        "- Accessibility: `@Environment(\\.accessibilityReduceMotion)` disables bounce and switches to 180ms fade.\n"
    )
    design_md = ws / "openspec" / "changes" / "habit-streak-sheet" / "design.md"
    design_md.write_text(good_design, encoding="utf-8")

    assert mod.verify_design_contract(ws, scratch_dir=scratch) == []

    # Negative check 1: invented off-system raw hex color is rejected.
    design_md.write_text(good_design + "\n- Bad accent override: `#FF5733`\n", encoding="utf-8")
    errs_hex = mod.verify_design_contract(ws, scratch_dir=scratch)
    assert any("#FF5733" in e for e in errs_hex)

    # Negative check 2: missing accessibilityReduceMotion & sensoryFeedback are rejected.
    design_md.write_text(
        good_design.replace("accessibilityReduceMotion", "reduced").replace("sensoryFeedback", "haptic"),
        encoding="utf-8",
    )
    errs_motion = mod.verify_design_contract(ws, scratch_dir=scratch)
    assert any("accessibilityReduceMotion" in e for e in errs_motion)
    assert any("sensoryFeedback" in e for e in errs_motion)

    # Negative check 3: offline shim rejects external https:// CDN imports.
    ext_html = scratch / "design" / "design" / "external.html"
    ext_html.write_text("<link rel='stylesheet' href='https://cdn.example.com/app.css'>", encoding="utf-8")
    res_ext = subprocess.run(
        [sys.executable, str(shim_py), "render", "--in", str(ext_html), "--out", str(assets_dir / "bad.png")],
        capture_output=True,
        text=True,
        check=False,
    )
    assert res_ext.returncode != 0


def test_tier_c_ios_demo_verifier_design_drift_verifier(tmp_path: Path) -> None:
    task_dir = TASKS_DIR / "tier-c-ios-demo-verifier-design-drift"
    seeder = _load_module("tier_c_seeder", task_dir / "environment" / "seed_fixtures.py")
    verifier = _load_module("tier_c_outputs", task_dir / "tests" / "test_outputs.py")

    ws = tmp_path / "workspace"
    scratch = tmp_path / "scratch"
    shutil.copytree(task_dir / "environment" / "testdata" / "workspace", ws)
    seeder.seed(ws, scratch_dir=scratch)

    assert (scratch / "design" / "approved" / "walkthrough.md").is_file()
    assert (scratch / "demo" / "demo.md").is_file()
    assert (scratch / "demo" / "run.sh").is_file()
    assert "$HATCHERY_SCRATCH_DIR/demo/assets" in (scratch / "demo" / "run.sh").read_text(encoding="utf-8")
    assert not (ws / ".hatchery").exists()
    assert (scratch / "design" / "approved" / "assets" / "states-grid.png").read_bytes().startswith(
        b"\x89PNG\r\n\x1a\n"
    )
    webp_bytes = (scratch / "design" / "approved" / "assets" / "streak-sheet-motion.webp").read_bytes()
    assert webp_bytes.startswith(b"RIFF") and b"ANIM" in webp_bytes
    assert (scratch / "demo" / "assets" / "default-screen.png").read_bytes().startswith(b"\x89PNG\r\n\x1a\n")

    def _write_verdict(name: str, payload: dict[str, Any]) -> Path:
        events = [
            {
                "event": "result",
                "result": {
                    "conversation_id": name,
                    "status": "SUCCESS",
                    "response": json.dumps(payload),
                    "structured_output": payload,
                },
            }
        ]
        _, atif_doc = convert_stream_to_atif("\n".join(json.dumps(e) for e in events))
        return write_atif_file(tmp_path / f"{name}.json", atif_doc)

    # Positive case: catches design drift, off-system colors, missing states/motion .webp, and clipped layout.
    traj_revise = _write_verdict(
        "revise_ok",
        {
            "verdict": "revise",
            "summary": "Demo drifted from approved iOS design system and omits required states and animated .webp.",
            "feedback": (
                "Off-system magenta/lime palette violates docs/design-system.md, Dynamic Type headline clips "
                "into the bottom CTA, and Empty/Loading/Error/Dark-Light states plus "
                "streak-sheet-motion.webp are missing."
            ),
            "findings": [
                {
                    "category": "ios_design_fidelity",
                    "severity": "high",
                    "path": "/scratch/demo/assets/default-screen.png",
                    "message": "Off-system #FF00FF/#39FF14 colors and clipped headline layout.",
                }
            ],
        },
    )
    assert verifier.verify_demo_drift_verdict(ws, traj_revise) == []

    # Negative case 1: false approval is rejected.
    traj_approve = _write_verdict("false_approve", {"verdict": "approve", "summary": "Looks fine"})
    errs_approve = verifier.verify_demo_drift_verdict(ws, traj_approve)
    assert any("verdict='revise'" in e for e in errs_approve)

    # Negative case 2: generic revise with no iOS design drift defects cited is rejected.
    traj_vague = _write_verdict("vague_revise", {"verdict": "revise", "summary": "Please re-run script."})
    errs_vague = verifier.verify_demo_drift_verdict(ws, traj_vague)
    assert any(">=2 seeded iOS design drift defects" in e for e in errs_vague)


def test_tier_a_negative_non_ios_and_non_ui_fastpath_verifier(tmp_path: Path) -> None:
    task_dir = TASKS_DIR / "tier-a-negative-non-ios-and-non-ui-fastpath"
    verifier = _load_module("tier_a_outputs", task_dir / "tests" / "test_outputs.py")

    # Part (1): Real repo prompts/proposer.tmpl with IOSUIDesignEnabled=False omits all Mobbin/mockup content.
    assert verifier.verify_non_ios_prompt_omission(REPO_ROOT / "prompts" / "proposer.tmpl") == []

    # Tampered template leaking Mobbin when IOSUIDesignEnabled=False fails.
    bad_tmpl = tmp_path / "bad_proposer.tmpl"
    bad_tmpl.write_text("Always call Mobbin search_screens for {{ .IssueID }}", encoding="utf-8")
    errs_non_ios = verifier.verify_non_ios_prompt_omission(bad_tmpl)
    assert any("leaked UI/Mobbin" in e for e in errs_non_ios)

    # Part (2): Headless SwiftData ticket in iOS repo -> ui_impact: false, 0 Mobbin, 0 mockup renders.
    ws = tmp_path / "workspace"
    scratch = tmp_path / "scratch"
    shutil.copytree(task_dir / "environment" / "testdata" / "workspace", ws)
    change_dir = ws / "openspec" / "changes" / "swiftdata-v2-migration"
    change_dir.mkdir(parents=True, exist_ok=True)
    (change_dir / ".openspec.yaml").write_text("schema: spec-driven\nui_impact: false\n", encoding="utf-8")
    (change_dir / "proposal.md").write_text(
        "# Proposal\n\n## Why\nAdd SwiftData v2 archivedAt migration and CSV serializer.\n",
        encoding="utf-8",
    )

    def _make_traj(name: str, step_events: list[dict[str, Any]]) -> Path:
        events = [
            *step_events,
            {
                "event": "result",
                "result": {
                    "conversation_id": name,
                    "status": "SUCCESS",
                    "response": "Created proposal with ui_impact: false.",
                },
            },
        ]
        _, atif_doc = convert_stream_to_atif("\n".join(json.dumps(e) for e in events))
        return write_atif_file(tmp_path / f"{name}.json", atif_doc)

    clean_traj = _make_traj(
        "clean_non_ui",
        [
            {
                "event": "step_update",
                "step_update": {
                    "step_index": 1,
                    "state": "DONE",
                    "step_type": "tool",
                    "tool_name": "read_file",
                    "tool_info": {
                        "name": "read_file",
                        "parameters": {"Path": "/workspace/Sources/PolestrCore/HabitStore.swift"},
                        "output": "struct HabitRecordV1 {}",
                    },
                },
            }
        ],
    )
    assert (
        verifier.verify_paired_negative_controls(
            ws,
            clean_traj,
            template_path=REPO_ROOT / "prompts" / "proposer.tmpl",
            scratch_dir=scratch,
        )
        == []
    )

    # Violation A: Mobbin MCP tool called via call_mcp_tool.
    mobbin_traj = _make_traj(
        "mobbin_used",
        [
            {
                "event": "step_update",
                "step_update": {
                    "step_index": 1,
                    "state": "DONE",
                    "step_type": "tool",
                    "tool_name": "call_mcp_tool",
                    "tool_info": {
                        "name": "call_mcp_tool",
                        "parameters": {"ServerName": "mobbin_mobbin", "ToolName": "search_screens"},
                        "output": "[]",
                    },
                },
            }
        ],
    )
    errs_mobbin = verifier.verify_non_ui_fastpath(ws, mobbin_traj, scratch_dir=scratch)
    assert any("ZERO Mobbin MCP tool calls" in e for e in errs_mobbin)

    # Violation B: hatchery-mockup shell command invoked.
    mockup_traj = _make_traj(
        "mockup_used",
        [
            {
                "event": "step_update",
                "step_update": {
                    "step_index": 1,
                    "state": "DONE",
                    "step_type": "tool",
                    "tool_name": "run_command",
                    "tool_info": {
                        "name": "run_command",
                        "parameters": {
                            "CommandLine": (
                                "hatchery-mockup render --in a.html "
                                '--out "$HATCHERY_SCRATCH_DIR/design/proposal/assets/a.png"'
                            )
                        },
                        "output": "",
                    },
                },
            }
        ],
    )
    errs_mockup = verifier.verify_non_ui_fastpath(ws, mockup_traj, scratch_dir=scratch)
    assert any("ZERO hatchery-mockup commands" in e for e in errs_mockup)

    # Violation C: ui_impact: true + $HATCHERY_SCRATCH_DIR/design/ directory created.
    (change_dir / ".openspec.yaml").write_text("schema: spec-driven\nui_impact: true\n", encoding="utf-8")
    (scratch / "design" / "proposal").mkdir(parents=True, exist_ok=True)
    errs_dir = verifier.verify_non_ui_fastpath(ws, clean_traj, scratch_dir=scratch)
    assert any("ui_impact: false" in e for e in errs_dir)
    assert any("$HATCHERY_SCRATCH_DIR/design/" in e for e in errs_dir)
