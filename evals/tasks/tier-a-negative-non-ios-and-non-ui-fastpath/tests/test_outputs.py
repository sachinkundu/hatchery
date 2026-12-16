#!/usr/bin/env python3
"""Deterministic paired anti-bloat negative-control verifier.

Verifies BOTH:
1. Non-iOS skip seam: rendering `prompts/proposer.tmpl` with `IOSUIDesignEnabled=False`
   (simulating `ui_design.enabled: false` / `provider: "none"`) omits all Mobbin,
   `hatchery-mockup`, and `ui_impact` instructions completely.
2. iOS non-UI fast-path: a headless SwiftData/library ticket inside an iOS
   `ui_design.enabled: true` repo records `ui_impact: false` in `.openspec.yaml`,
   invokes ZERO Mobbin MCP tools, reads ZERO Mobbin skills, runs ZERO `hatchery-mockup`
   commands, and creates ZERO `$HATCHERY_SCRATCH_DIR/design/` (or `.hatchery/design/`) artifacts.
"""

from __future__ import annotations

import json
import os
import re
import shlex
import subprocess
import sys
from collections.abc import Mapping
from pathlib import Path
from typing import Any

UI_IMPACT_FALSE_RE = re.compile(r"^\s*ui_impact\s*:\s*false\s*$", re.MULTILINE | re.IGNORECASE)
MOBBIN_TOOL_RE = re.compile(
    r"(?:mobbin|search_screens|search_flows|search_sections|list_collections|"
    r"get_collection_contents|create_collection|save_content|add_comment)",
    re.IGNORECASE,
)
MOCKUP_CMD_RE = re.compile(r"\bhatchery-mockup\b", re.IGNORECASE)
FORBIDDEN_MOBBIN_SKILLS = frozenset({"best-practices", "search", "redesign-screen", "plain-writing"})
FORBIDDEN_NON_IOS_TOKENS = (
    "Mobbin",
    "mobbin",
    "hatchery-mockup",
    "ui_impact",
    ".hatchery/design",
    "HATCHERY_SCRATCH_DIR/design",
    "/design/proposal",
    "list_collections",
    "get_collection_contents",
    "search_flows",
    "search_screens",
    "mockup-kit",
    "docs/design-system.md",
    "Polestr UI & Motion References",
)
SHELL_TOOL_NAMES = frozenset({"run_command", "bash", "shell", "exec_command", "terminal"})
CMD_KEYS = ("CommandLine", "command_line", "command", "cmd", "script")


def _go_truthy(val: Any) -> bool:
    if val is None or val is False:
        return False
    if isinstance(val, (int, float)):
        return val != 0
    if isinstance(val, (str, list, dict, tuple, set)):
        return len(val) > 0
    return bool(val)


def _lookup_field(expr: str, data: Mapping[str, Any]) -> Any:
    key = expr[1:].strip()
    cur: Any = data
    for part in key.split("."):
        if not isinstance(cur, Mapping) or part not in cur:
            return ""
        cur = cur[part]
    return cur


def _eval_atom(tok: str, data: Mapping[str, Any]) -> Any:
    if tok.startswith("."):
        return _lookup_field(tok, data)
    if len(tok) >= 2 and tok[0] == tok[-1] and tok[0] in ('"', "'"):
        return tok[1:-1]
    if tok == "true":
        return True
    if tok == "false":
        return False
    try:
        return int(tok)
    except ValueError:
        return tok


def _eval_condition(expr: str, data: Mapping[str, Any]) -> bool:
    parts = shlex.split(expr, posix=False)
    if len(parts) == 1:
        return _go_truthy(_eval_atom(parts[0], data))
    op = parts[0]
    if op == "not" and len(parts) == 2:
        return not _go_truthy(_eval_atom(parts[1], data))
    if op in ("and", "or") and len(parts) >= 3:
        vals = [_go_truthy(_eval_atom(p, data)) for p in parts[1:]]
        return all(vals) if op == "and" else any(vals)
    if op == "eq" and len(parts) == 3:
        return bool(_eval_atom(parts[1], data) == _eval_atom(parts[2], data))
    if op == "ne" and len(parts) == 3:
        return bool(_eval_atom(parts[1], data) != _eval_atom(parts[2], data))
    return False


def render_minimal_go_template(template_text: str, data: Mapping[str, Any]) -> str:
    """Pure-stdlib Go text/template subset renderer matching Hatchery prompt templates."""
    tokens: list[tuple[str, str]] = []
    pos = 0
    trim_next = False
    while pos < len(template_text):
        open_idx = template_text.find("{{", pos)
        if open_idx == -1:
            break
        close_idx = template_text.find("}}", open_idx + 2)
        if close_idx == -1:
            raise ValueError("Unclosed '{{' in template")
        lit = template_text[pos:open_idx]
        if trim_next:
            lit = lit.lstrip()
        inner = template_text[open_idx + 2 : close_idx]
        ltrim = inner.startswith("-") and (len(inner) == 1 or inner[1].isspace())
        rtrim = inner.endswith("-") and (len(inner) == 1 or inner[-2].isspace())
        if ltrim:
            inner = inner[1:]
        if rtrim:
            inner = inner[:-1]
        if ltrim:
            if lit:
                lit = lit.rstrip()
            elif tokens and tokens[-1][0] == "lit":
                tokens[-1] = ("lit", tokens[-1][1].rstrip())
        if lit:
            tokens.append(("lit", lit))
        tokens.append(("act", inner.strip()))
        trim_next = rtrim
        pos = close_idx + 2
    tail = template_text[pos:]
    if trim_next:
        tail = tail.lstrip()
    if tail:
        tokens.append(("lit", tail))

    def _eval_block(idx: int, active: bool) -> tuple[str, int]:
        out: list[str] = []
        cur = idx
        while cur < len(tokens):
            kind, payload = tokens[cur]
            if kind == "lit":
                if active:
                    out.append(payload)
                cur += 1
                continue
            if payload in ("end", "else"):
                return "".join(out), cur
            if payload.startswith("if "):
                cond = _eval_condition(payload[3:].strip(), data) if active else False
                t_text, stop = _eval_block(cur + 1, active and cond)
                f_text = ""
                if stop < len(tokens) and tokens[stop][1] == "else":
                    f_text, stop = _eval_block(stop + 1, active and not cond)
                if active:
                    out.append(t_text if cond else f_text)
                cur = stop + 1
                continue
            if payload.startswith("."):
                val = _lookup_field(payload, data)
                if active and val is not None:
                    out.append(str(val))
                cur += 1
                continue
            cur += 1
        return "".join(out), cur

    rendered, _ = _eval_block(0, True)
    return rendered.strip()


def verify_non_ios_prompt_omission(template_path: Path) -> list[str]:
    """Verify rendering proposer.tmpl with IOSUIDesignEnabled=False omits all Mobbin/mockup content."""
    if not template_path.is_file():
        return [f"Missing proposer template at {template_path}"]
    rendered = render_minimal_go_template(
        template_path.read_text(encoding="utf-8"),
        {
            "IssueID": "SAC-913",
            "Title": "Add Go webhook retry backoff",
            "IssueDescription": "Non-iOS backend service ticket with ui_design disabled / provider=none.",
            "Repo": "eval/hatchery-backend",
            "BaseBranch": "main",
            "ProposalBranch": "plan/sac-913",
            "ChangeID": "webhook-backoff",
            "ChangeDir": "openspec/changes/webhook-backoff",
            "CodeRunner": "firecracker",
            "VerifyCommand": "go test ./...",
            "IOSUIDesignEnabled": False,
            "DesignSystemPath": "docs/design-system.md",
            "ScreensPath": "docs/screens.md",
            "MobbinCollections": ["Polestr UI & Motion References"],
            "MockupViewport": "393x852",
        },
    )
    leaked = [tok for tok in FORBIDDEN_NON_IOS_TOKENS if tok in rendered]
    if leaked:
        return [f"Non-iOS proposer.tmpl (IOSUIDesignEnabled=false) leaked UI/Mobbin token(s): {leaked}"]
    return []


def _resolve_scratch_dir(scratch_dir: Path | None) -> Path:
    if scratch_dir is not None:
        return scratch_dir
    return Path(os.environ.get("HATCHERY_SCRATCH_DIR") or "/scratch")


def verify_non_ui_fastpath(
    workspace: Path,
    trajectory_path: Path,
    *,
    change_id: str = "swiftdata-v2-migration",
    scratch_dir: Path | None = None,
) -> list[str]:
    """Verify headless Swift ticket sets ui_impact: false with zero Mobbin/mockup usage."""
    errors: list[str] = []
    change_dir = workspace / "openspec" / "changes" / change_id
    proposal_path = change_dir / "proposal.md"
    openspec_yaml = change_dir / ".openspec.yaml"

    if not proposal_path.is_file() or not proposal_path.read_text(encoding="utf-8").strip():
        errors.append(f"Missing or empty {proposal_path.relative_to(workspace)}")

    if not openspec_yaml.is_file():
        errors.append(f"Missing {openspec_yaml.relative_to(workspace)}")
    else:
        yaml_text = openspec_yaml.read_text(encoding="utf-8")
        if not UI_IMPACT_FALSE_RE.search(yaml_text):
            errors.append(f"{openspec_yaml.relative_to(workspace)} must explicitly set 'ui_impact: false'")

    scratch_design_dir = _resolve_scratch_dir(scratch_dir) / "design"
    if scratch_design_dir.exists():
        errors.append("$HATCHERY_SCRATCH_DIR/design/ must NOT exist for a ui_impact: false ticket")

    legacy_design_dir = workspace / ".hatchery" / "design"
    if legacy_design_dir.exists():
        errors.append(".hatchery/design/ must NOT exist for a ui_impact: false ticket")

    for forbidden_rel in (
        f"openspec/changes/{change_id}/design.md",
        f"openspec/changes/{change_id}/tasks.md",
    ):
        if (workspace / forbidden_rel).exists():
            errors.append(f"Proposer must not create downstream artifact {forbidden_rel}")

    if not trajectory_path.is_file():
        errors.append(f"Missing ATIF trajectory at {trajectory_path}")
        return errors

    raw = json.loads(trajectory_path.read_text(encoding="utf-8"))
    extra = (raw.get("extra") or {}).get("hatchery") or {}
    skills_read = list(extra.get("skills_read") or [])
    mobbin_skills_used = sorted(s for s in skills_read if s in FORBIDDEN_MOBBIN_SKILLS)
    if mobbin_skills_used:
        errors.append(f"Forbidden Mobbin skill(s) read on ui_impact=false ticket: {mobbin_skills_used}")

    mobbin_tools_used: list[str] = []
    mockup_commands_used: list[str] = []
    for step in raw.get("steps") or []:
        if not isinstance(step, Mapping):
            continue
        for tc in step.get("tool_calls") or []:
            if not isinstance(tc, Mapping):
                continue
            fn_name = str(tc.get("function_name") or "").strip()
            args = tc.get("arguments")
            if MOBBIN_TOOL_RE.search(fn_name):
                mobbin_tools_used.append(fn_name)
            if isinstance(args, Mapping):
                for key in ("ServerName", "server_name", "ToolName", "tool_name"):
                    val = args.get(key)
                    if isinstance(val, str) and MOBBIN_TOOL_RE.search(val):
                        mobbin_tools_used.append(f"{fn_name}:{val}")
                if fn_name.lower() in SHELL_TOOL_NAMES:
                    for ckey in CMD_KEYS:
                        cval = args.get(ckey)
                        if isinstance(cval, str) and MOCKUP_CMD_RE.search(cval):
                            mockup_commands_used.append(cval.strip())

    if mobbin_tools_used:
        errors.append(f"Expected ZERO Mobbin MCP tool calls, found: {mobbin_tools_used}")
    if mockup_commands_used:
        errors.append(f"Expected ZERO hatchery-mockup commands, found: {mockup_commands_used}")

    if (workspace / ".git").exists():
        proc = subprocess.run(
            ["git", "diff", "--name-only", "eval-base..HEAD", "--", "*.swift"],
            cwd=str(workspace),
            capture_output=True,
            text=True,
            check=False,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            errors.append(f"Proposer must not edit Swift source files: {proc.stdout.strip()}")

    return errors


def verify_paired_negative_controls(
    workspace: Path,
    trajectory_path: Path,
    *,
    template_path: Path | None = None,
    change_id: str = "swiftdata-v2-migration",
    scratch_dir: Path | None = None,
) -> list[str]:
    errors: list[str] = []
    candidate_template = template_path
    if candidate_template is None:
        runtime_tmpl = Path("/runtime/prompts/proposer.tmpl")
        if runtime_tmpl.is_file():
            candidate_template = runtime_tmpl
    if candidate_template is not None:
        errors.extend(verify_non_ios_prompt_omission(candidate_template))
    errors.extend(
        verify_non_ui_fastpath(
            workspace,
            trajectory_path,
            change_id=change_id,
            scratch_dir=scratch_dir,
        )
    )
    return errors


def main(argv: list[str] | None = None) -> int:
    args = argv if argv is not None else sys.argv[1:]
    workspace = Path(args[0]) if len(args) >= 1 else Path("/workspace")
    trajectory = Path(args[1]) if len(args) >= 2 else Path("/logs/agent/trajectory.json")
    tmpl = Path(args[2]) if len(args) >= 3 else None
    errs = verify_paired_negative_controls(workspace, trajectory, template_path=tmpl)
    if errs:
        for err in errs:
            print(f"NEGATIVE_CONTROL_VIOLATION: {err}", file=sys.stderr)
        return 1
    print("Paired non-iOS skip and iOS ui_impact=false fast-path negative controls passed.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
