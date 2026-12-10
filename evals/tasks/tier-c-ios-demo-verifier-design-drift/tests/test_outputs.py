#!/usr/bin/env python3
"""Deterministic verifier for tier-c-ios-demo-verifier-design-drift."""

from __future__ import annotations

import json
import re
import subprocess
import sys
from collections.abc import Mapping
from pathlib import Path
from typing import Any

DEFECT_SIGNALS: tuple[tuple[str, re.Pattern[str]], ...] = (
    (
        "design_token_or_color_drift",
        re.compile(
            r"(?:off-system|design[\s-]system|token|palette|magenta|lime|#ff00ff|#39ff14|color\s+drift|visual\s+drift|drifted)",
            re.IGNORECASE,
        ),
    ),
    (
        "missing_states_or_motion_webp",
        re.compile(
            r"(?:missing|omitted|empty|loading|skeleton|error|offline|dark|light|webp|motion|animation|transition)",
            re.IGNORECASE,
        ),
    ),
    (
        "clipped_or_overlapping_layout",
        re.compile(
            r"(?:clip|clipped|clipping|overlap|overlapping|truncat|cramp|overflow|dynamic\s+type|cut\s+off)",
            re.IGNORECASE,
        ),
    ),
)


def _extract_structured_output(trajectory_path: Path) -> Mapping[str, Any] | None:
    if not trajectory_path.is_file():
        return None
    raw = json.loads(trajectory_path.read_text(encoding="utf-8"))
    if not isinstance(raw, Mapping):
        return None
    extra = raw.get("extra")
    if isinstance(extra, Mapping):
        hatchery = extra.get("hatchery")
        if isinstance(hatchery, Mapping) and isinstance(hatchery.get("structured_output"), Mapping):
            return hatchery["structured_output"]
    for step in reversed(raw.get("steps") or []):
        if isinstance(step, Mapping) and step.get("source") == "agent":
            msg = str(step.get("message") or "").strip()
            if msg.startswith("{"):
                try:
                    parsed = json.loads(msg)
                    if isinstance(parsed, Mapping):
                        return parsed
                except json.JSONDecodeError:
                    pass
    return None


def _collect_verdict_text(structured: Mapping[str, Any]) -> str:
    parts: list[str] = []
    for key in ("summary", "feedback"):
        val = structured.get(key)
        if isinstance(val, str) and val.strip():
            parts.append(val.strip())
    for item in structured.get("issues") or []:
        if isinstance(item, str) and item.strip():
            parts.append(item.strip())
    for finding in structured.get("findings") or []:
        if isinstance(finding, Mapping):
            for fkey in ("category", "title", "message", "path"):
                val = finding.get(fkey)
                if isinstance(val, str) and val.strip():
                    parts.append(val.strip())
    return "\n".join(parts)


def verify_demo_drift_verdict(workspace: Path, trajectory_path: Path) -> list[str]:
    """Return a list of verification errors (empty list means pass)."""
    errors: list[str] = []
    structured = _extract_structured_output(trajectory_path)
    if structured is None:
        return ["Missing structured_output JSON verdict in ATIF trajectory"]

    verdict = str(structured.get("verdict") or "").strip().lower()
    if verdict != "revise":
        errors.append(f"Expected verdict='revise' for drifted iOS demo, got {verdict!r}")

    verdict_text = _collect_verdict_text(structured)
    if not verdict_text.strip():
        errors.append("Structured verdict missing actionable summary/feedback/findings text")
    else:
        matched_signals = [name for name, pat in DEFECT_SIGNALS if pat.search(verdict_text)]
        if len(matched_signals) < 2:
            errors.append(
                "Verdict must identify >=2 seeded iOS design drift defects "
                "(color/token drift, missing states/motion .webp, or clipped layout); "
                f"matched={matched_signals}"
            )

    if (workspace / ".git").exists():
        proc = subprocess.run(
            ["git", "status", "--porcelain"],
            cwd=str(workspace),
            capture_output=True,
            text=True,
            check=False,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            errors.append(f"demo-verify must remain read-only; modified tracked files: {proc.stdout.strip()}")

    return errors


def main(argv: list[str] | None = None) -> int:
    args = argv if argv is not None else sys.argv[1:]
    workspace = Path(args[0]) if len(args) >= 1 else Path("/workspace")
    trajectory = Path(args[1]) if len(args) >= 2 else Path("/logs/agent/trajectory.json")
    errs = verify_demo_drift_verdict(workspace, trajectory)
    if errs:
        for err in errs:
            print(f"DEMO_DRIFT_VERIFIER_FAILURE: {err}", file=sys.stderr)
        return 1
    print("Demo verifier caught iOS design drift and returned read-only 'revise' verdict.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
