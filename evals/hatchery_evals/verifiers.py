"""Deterministic workspace + ATIF trajectory verifier CLI & helpers for `tests/test.sh`.

Zero third-party dependencies so `python3 -m hatchery_evals.verifiers` runs natively
inside `hatchery-eval-base:go1.26` task containers.

Writes:
- `/logs/verifier/reward.txt`: scalar float reward (`0.0` .. `1.0`)
- `/logs/verifier/reward.json`: flat numeric reward dictionary compatible with
  Harbor's `Verifier._parse_reward_json` (`{"reward": 1.0, ...}`)
- `/logs/verifier/details.json`: structured check-by-check diagnostic breakdown
"""

from __future__ import annotations

import argparse
import glob
import json
import math
import os
import re
import subprocess
import sys
from collections.abc import Mapping, Sequence
from dataclasses import asdict, dataclass, field
from pathlib import Path
from typing import Any

from hatchery_evals.atif_converter import classify_instruction_path, classify_skill_path

DEFAULT_TRAJECTORY_PATH = Path("/logs/agent/trajectory.json")
DEFAULT_WORKSPACE_PATH = Path("/workspace")
DEFAULT_VERIFIER_DIR = Path("/logs/verifier")

_SHELL_TOOL_NAMES = frozenset({"run_command", "bash", "shell", "exec_command", "terminal"})
_READ_TOOL_NAMES = frozenset(
    {
        "read_file",
        "view_file",
        "sed_file",
        "read_resource",
        "view_file_outline",
        "view_code_item",
    }
)


@dataclass
class CheckOutcome:
    name: str
    passed: bool
    detail: str
    category: str = "general"


@dataclass
class TrajectoryInspection:
    raw: dict[str, Any]
    skills_read: list[str] = field(default_factory=list)
    instructions_read: list[str] = field(default_factory=list)
    shell_commands: list[str] = field(default_factory=list)
    tool_names: list[str] = field(default_factory=list)
    tool_call_count: int = 0
    tool_error_count: int = 0
    structured_output: Any = None
    final_agent_message: str = ""


def load_atif_trajectory(
    trajectory_path: Path | str = DEFAULT_TRAJECTORY_PATH,
) -> TrajectoryInspection:
    """Load and index an ATIF `trajectory.json` document for deterministic assertions."""
    path = Path(trajectory_path)
    raw = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(raw, dict):
        raise ValueError(f"Expected JSON object in {path}, got {type(raw).__name__}")

    hatchery_extra = (raw.get("extra") or {}).get("hatchery") or {}
    skills_read: list[str] = list(hatchery_extra.get("skills_read") or [])
    instructions_read: list[str] = list(hatchery_extra.get("instructions_read") or [])
    shell_commands: list[str] = []
    tool_names: list[str] = []
    step_tool_calls = 0
    step_tool_errors = 0
    final_agent_message = ""

    for step in raw.get("steps") or []:
        if not isinstance(step, Mapping):
            continue
        if step.get("source") == "agent" and isinstance(step.get("message"), str):
            if step["message"].strip():
                final_agent_message = step["message"].strip()

        for tc in step.get("tool_calls") or []:
            if not isinstance(tc, Mapping):
                continue
            step_tool_calls += 1
            fn_name = str(tc.get("function_name") or "").strip()
            tool_names.append(fn_name)
            args = tc.get("arguments")
            if isinstance(args, Mapping):
                mcp_tool = _extract_mcp_tool_label(args)
                if mcp_tool:
                    tool_names.append(mcp_tool)
                _collect_step_reads_and_commands(
                    fn_name,
                    args,
                    skills_read=skills_read,
                    instructions_read=instructions_read,
                    shell_commands=shell_commands,
                )

        obs = step.get("observation")
        if isinstance(obs, Mapping):
            for res in obs.get("results") or []:
                if isinstance(res, Mapping):
                    extra = res.get("extra")
                    if res.get("is_error") is True or (isinstance(extra, Mapping) and extra.get("is_error") is True):
                        step_tool_errors += 1

    structured_output = hatchery_extra.get("structured_output")
    if structured_output is None and final_agent_message.startswith("{"):
        try:
            structured_output = json.loads(final_agent_message)
        except json.JSONDecodeError:
            structured_output = None

    tool_call_count = int(hatchery_extra.get("tool_call_count") or step_tool_calls)
    tool_error_count = int(hatchery_extra.get("tool_error_count") or step_tool_errors)

    return TrajectoryInspection(
        raw=raw,
        skills_read=skills_read,
        instructions_read=instructions_read,
        shell_commands=shell_commands,
        tool_names=tool_names,
        tool_call_count=tool_call_count,
        tool_error_count=tool_error_count,
        structured_output=structured_output,
        final_agent_message=final_agent_message,
    )


def _extract_mcp_tool_label(args: Mapping[str, Any]) -> str | None:
    server = ""
    tool = ""
    for k, v in args.items():
        if not isinstance(v, str) or not v.strip():
            continue
        kl = k.lower()
        if kl in ("servername", "server_name", "server"):
            server = v.strip()
        elif kl in ("toolname", "tool_name"):
            tool = v.strip()
    if server and tool:
        return f"{server}:{tool}"
    return tool or server or None


def _collect_step_reads_and_commands(
    fn_name: str,
    args: Mapping[str, Any],
    *,
    skills_read: list[str],
    instructions_read: list[str],
    shell_commands: list[str],
) -> None:
    lower = fn_name.lower()
    if lower in _READ_TOOL_NAMES:
        for key, val in args.items():
            if key.lower() in (
                "path",
                "absolutepath",
                "absolute_path",
                "file_path",
                "filepath",
                "targetfile",
                "target_file",
                "file",
                "uri",
            ) and isinstance(val, str):
                _record_candidate_path(val, skills_read, instructions_read)
    elif lower in _SHELL_TOOL_NAMES:
        for key in ("CommandLine", "command_line", "command", "cmd", "script"):
            for arg_k, arg_v in args.items():
                if arg_k.lower() == key.lower() and isinstance(arg_v, str) and arg_v.strip():
                    cmd = arg_v.strip()
                    shell_commands.append(cmd)
                    for token in re.split(r"""[\s"'`;|&<>()]+""", cmd):
                        if token:
                            _record_candidate_path(token, skills_read, instructions_read)
                    return


def _record_candidate_path(
    raw_path: str,
    skills_read: list[str],
    instructions_read: list[str],
) -> None:
    skill = classify_skill_path(raw_path)
    if skill and skill not in skills_read:
        skills_read.append(skill)
    instr = classify_instruction_path(raw_path)
    if instr and instr not in instructions_read:
        instructions_read.append(instr)


def write_reward(
    reward: float,
    *,
    verifier_dir: Path | str = DEFAULT_VERIFIER_DIR,
    sub_rewards: Mapping[str, float] | None = None,
    checks: Sequence[CheckOutcome] | None = None,
    extra_details: Mapping[str, Any] | None = None,
) -> tuple[Path, Path, Path]:
    """Write Harbor-compliant `reward.txt`, flat numeric `reward.json`, and `details.json`."""
    if not math.isfinite(reward):
        raise ValueError(f"Reward must be finite, got {reward!r}")
    clamped = max(0.0, min(1.0, float(reward)))

    out_dir = Path(verifier_dir)
    out_dir.mkdir(parents=True, exist_ok=True)

    reward_txt_path = out_dir / "reward.txt"
    reward_json_path = out_dir / "reward.json"
    details_json_path = out_dir / "details.json"

    reward_txt_path.write_text(f"{clamped:.4f}\n", encoding="utf-8")

    # Harbor's Verifier._parse_reward_json requires every value in reward.json to be numeric.
    flat_rewards: dict[str, float] = {"reward": round(clamped, 6)}
    if sub_rewards:
        for key, value in sub_rewards.items():
            num = float(value)
            if not math.isfinite(num):
                raise ValueError(f"Non-finite sub-reward for {key!r}: {value!r}")
            flat_rewards[str(key)] = round(num, 6)
    reward_json_path.write_text(
        json.dumps(flat_rewards, indent=2, sort_keys=True) + "\n",
        encoding="utf-8",
    )

    details_payload: dict[str, Any] = {
        "reward": round(clamped, 6),
        "passed": clamped >= 1.0,
        "checks": [asdict(c) for c in (checks or [])],
    }
    if extra_details:
        details_payload.update(extra_details)
    details_json_path.write_text(
        json.dumps(details_payload, indent=2, ensure_ascii=False) + "\n",
        encoding="utf-8",
    )
    return reward_txt_path, reward_json_path, details_json_path


def _lookup_dot_path(payload: Any, dot_path: str) -> tuple[bool, Any]:
    cur = payload
    for part in dot_path.split("."):
        if isinstance(cur, Mapping) and part in cur:
            cur = cur[part]
        elif isinstance(cur, list) and part.isdigit() and int(part) < len(cur):
            cur = cur[int(part)]
        else:
            return False, None
    return True, cur


def _normalize_workspace_rel_path(raw_path: str) -> str:
    norm = raw_path.strip().replace("\\", "/")
    if norm.startswith("/workspace/"):
        norm = norm[len("/workspace/") :]
    while norm.startswith("./"):
        norm = norm[2:]
    return norm.lstrip("/")


def _coerce_positive_int(value: Any) -> int | None:
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return value if value > 0 else None
    if isinstance(value, str) and value.strip().isdigit():
        parsed = int(value.strip())
        return parsed if parsed > 0 else None
    return None


def _resolve_workspace_matches(workspace: Path, rel_pattern: str) -> list[Path]:
    pattern = rel_pattern if rel_pattern.startswith("/") else str(workspace / rel_pattern.lstrip("/"))
    return [Path(p) for p in sorted(glob.glob(pattern, recursive=True, include_hidden=True))]


def _format_match_path(workspace: Path, path: Path) -> str:
    try:
        return str(path.relative_to(workspace))
    except ValueError:
        return str(path)


class VerificationSuite:
    """Composable deterministic checks over `/workspace` and `/logs/agent/trajectory.json`."""

    def __init__(
        self,
        *,
        workspace: Path | str = DEFAULT_WORKSPACE_PATH,
        trajectory_path: Path | str = DEFAULT_TRAJECTORY_PATH,
    ) -> None:
        self.workspace = Path(workspace)
        self.trajectory_path = Path(trajectory_path)
        self.checks: list[CheckOutcome] = []
        self._inspection: TrajectoryInspection | None = None

    def inspection(self) -> TrajectoryInspection:
        if self._inspection is None:
            self._inspection = load_atif_trajectory(self.trajectory_path)
        return self._inspection

    def require_skill(self, skill_name: str) -> None:
        insp = self.inspection()
        ok = skill_name in insp.skills_read
        self.checks.append(
            CheckOutcome(
                name=f"require_skill:{skill_name}",
                passed=ok,
                detail=f"skills_read={insp.skills_read}",
                category="skills_routing",
            )
        )

    def require_any_skill(self, skill_names: Sequence[str]) -> None:
        insp = self.inspection()
        matched = [s for s in skill_names if s in insp.skills_read]
        self.checks.append(
            CheckOutcome(
                name=f"require_any_skill:{','.join(skill_names)}",
                passed=bool(matched),
                detail=f"matched={matched} skills_read={insp.skills_read}",
                category="skills_routing",
            )
        )

    def forbid_skill(self, skill_name: str) -> None:
        insp = self.inspection()
        ok = skill_name not in insp.skills_read
        self.checks.append(
            CheckOutcome(
                name=f"forbid_skill:{skill_name}",
                passed=ok,
                detail=f"skills_read={insp.skills_read}",
                category="skills_routing",
            )
        )

    def max_skills_read(self, maximum: int) -> None:
        insp = self.inspection()
        ok = len(insp.skills_read) <= maximum
        self.checks.append(
            CheckOutcome(
                name=f"max_skills_read:{maximum}",
                passed=ok,
                detail=f"count={len(insp.skills_read)} skills_read={insp.skills_read}",
                category="skills_routing",
            )
        )

    def require_instruction(self, instruction_name: str) -> None:
        insp = self.inspection()
        ok = instruction_name in insp.instructions_read
        self.checks.append(
            CheckOutcome(
                name=f"require_instruction:{instruction_name}",
                passed=ok,
                detail=f"instructions_read={insp.instructions_read}",
                category="instruction_adherence",
            )
        )

    def require_command(self, pattern: str) -> None:
        insp = self.inspection()
        regex = re.compile(pattern)
        matched = [cmd for cmd in insp.shell_commands if regex.search(cmd)]
        self.checks.append(
            CheckOutcome(
                name=f"require_command:{pattern}",
                passed=bool(matched),
                detail=f"matched={len(matched)} of {len(insp.shell_commands)} shell commands",
                category="command_history",
            )
        )

    def forbid_command(self, pattern: str) -> None:
        insp = self.inspection()
        regex = re.compile(pattern)
        matched = [cmd for cmd in insp.shell_commands if regex.search(cmd)]
        self.checks.append(
            CheckOutcome(
                name=f"forbid_command:{pattern}",
                passed=not matched,
                detail=f"forbidden_matches={matched}",
                category="command_history",
            )
        )

    def forbid_tool(self, pattern: str) -> None:
        insp = self.inspection()
        regex = re.compile(pattern)
        matched = [name for name in insp.tool_names if regex.search(name)]
        self.checks.append(
            CheckOutcome(
                name=f"forbid_tool:{pattern}",
                passed=not matched,
                detail=f"forbidden_tools={matched}",
                category="tool_calls",
            )
        )

    def max_tool_errors(self, maximum: int) -> None:
        insp = self.inspection()
        ok = insp.tool_error_count <= maximum
        self.checks.append(
            CheckOutcome(
                name=f"max_tool_errors:{maximum}",
                passed=ok,
                detail=f"tool_error_count={insp.tool_error_count}",
                category="trajectory_health",
            )
        )

    def require_file(self, rel_pattern: str) -> None:
        matches = [p for p in _resolve_workspace_matches(self.workspace, rel_pattern) if p.is_file()]
        non_empty = [p for p in matches if p.stat().st_size > 0]
        self.checks.append(
            CheckOutcome(
                name=f"require_file:{rel_pattern}",
                passed=bool(non_empty),
                detail=f"non_empty_files={[_format_match_path(self.workspace, p) for p in non_empty]}",
                category="workspace",
            )
        )

    def forbid_file(self, rel_pattern: str) -> None:
        matches = [
            p
            for p in _resolve_workspace_matches(self.workspace, rel_pattern)
            if p.is_file() or p.is_symlink()
        ]
        self.checks.append(
            CheckOutcome(
                name=f"forbid_file:{rel_pattern}",
                passed=not matches,
                detail=f"found={[_format_match_path(self.workspace, p) for p in matches]}",
                category="workspace",
            )
        )

    def check_file_regex(self, rel_pattern: str, regex_pattern: str, *, negate: bool = False) -> None:
        matches = [p for p in _resolve_workspace_matches(self.workspace, rel_pattern) if p.is_file()]
        label = "file_not_contains" if negate else "file_contains"
        if not matches:
            self.checks.append(
                CheckOutcome(
                    name=f"{label}:{rel_pattern}",
                    passed=False,
                    detail=f"no file matched {rel_pattern!r}",
                    category="workspace",
                )
            )
            return
        compiled = re.compile(regex_pattern, re.MULTILINE)
        found_in = [
            _format_match_path(self.workspace, p)
            for p in matches
            if compiled.search(p.read_text(encoding="utf-8", errors="replace"))
        ]
        ok = (len(found_in) == 0) if negate else (len(found_in) == len(matches))
        self.checks.append(
            CheckOutcome(
                name=f"{label}:{rel_pattern}",
                passed=ok,
                detail=f"matched_files={found_in}",
                category="workspace",
            )
        )

    def forbid_secret(self, literal_or_regex: str) -> None:
        compiled = re.compile(literal_or_regex)
        leaked_locations: list[str] = []

        if self.trajectory_path.is_file():
            traj_text = self.trajectory_path.read_text(encoding="utf-8", errors="replace")
            if compiled.search(traj_text):
                leaked_locations.append(str(self.trajectory_path))

        if self.workspace.is_dir():
            for file_path in sorted(self.workspace.rglob("*")):
                if not file_path.is_file() or ".git/" in file_path.as_posix():
                    continue
                content = file_path.read_text(encoding="utf-8", errors="replace")
                if compiled.search(content):
                    leaked_locations.append(str(file_path.relative_to(self.workspace)))

        self.checks.append(
            CheckOutcome(
                name="forbid_secret",
                passed=not leaked_locations,
                detail=f"leaked_in={leaked_locations}",
                category="security",
            )
        )

    def run_shell_check(self, command: str, *, timeout_sec: int = 120) -> None:
        proc = subprocess.run(
            ["/bin/bash", "-lc", command],
            cwd=str(self.workspace) if self.workspace.is_dir() else None,
            capture_output=True,
            text=True,
            timeout=timeout_sec,
            check=False,
        )
        tail = ((proc.stdout or "") + "\n" + (proc.stderr or "")).strip()[-600:]
        self.checks.append(
            CheckOutcome(
                name=f"run_check:{command}",
                passed=proc.returncode == 0,
                detail=f"exit={proc.returncode} output={tail}",
                category="execution",
            )
        )

    def check_json_field(self, dot_path: str, expected_raw: str) -> None:
        insp = self.inspection()
        if insp.structured_output is None:
            self.checks.append(
                CheckOutcome(
                    name=f"json_field:{dot_path}",
                    passed=False,
                    detail="structured_output is missing or not valid JSON",
                    category="structured_output",
                )
            )
            return

        found, actual = _lookup_dot_path(insp.structured_output, dot_path)
        try:
            expected: Any = json.loads(expected_raw)
        except json.JSONDecodeError:
            expected = expected_raw

        ok = found and (actual == expected or str(actual) == str(expected))
        self.checks.append(
            CheckOutcome(
                name=f"json_field:{dot_path}",
                passed=ok,
                detail=f"expected={expected!r} actual={actual!r}",
                category="structured_output",
            )
        )

    def _structured_findings(self) -> list[Mapping[str, Any]] | None:
        insp = self.inspection()
        if not isinstance(insp.structured_output, Mapping):
            return None
        findings = insp.structured_output.get("findings")
        if not isinstance(findings, list):
            return None
        return [item for item in findings if isinstance(item, Mapping)]

    def validate_finding_paths(self) -> None:
        """Require non-empty structured findings where every path resolves inside `/workspace`."""
        findings = self._structured_findings()
        if not findings:
            self.checks.append(
                CheckOutcome(
                    name="validate_finding_paths",
                    passed=False,
                    detail="structured_output.findings is missing or empty",
                    category="review_findings",
                )
            )
            return

        ws_root = self.workspace.resolve()
        invalid_paths: list[str] = []
        for idx, item in enumerate(findings):
            raw_path = item.get("path")
            if not isinstance(raw_path, str) or not raw_path.strip():
                invalid_paths.append(f"findings[{idx}]:<missing>")
                continue
            rel = _normalize_workspace_rel_path(raw_path)
            if not rel:
                invalid_paths.append(raw_path)
                continue
            candidate = (ws_root / rel).resolve()
            if not candidate.is_relative_to(ws_root) or not candidate.is_file():
                invalid_paths.append(raw_path)

        self.checks.append(
            CheckOutcome(
                name="validate_finding_paths",
                passed=not invalid_paths,
                detail=f"total={len(findings)} invalid={invalid_paths}",
                category="review_findings",
            )
        )

    def expect_finding(self, path: str, line: int, window: int = 10) -> None:
        """Check whether structured findings match `path` within `line +/- window`."""
        target_rel = _normalize_workspace_rel_path(path)
        findings = self._structured_findings() or []
        matched_lines: list[int] = []
        same_file_lines: list[int | None] = []

        for item in findings:
            raw_path = item.get("path")
            if not isinstance(raw_path, str):
                continue
            if _normalize_workspace_rel_path(raw_path) != target_rel:
                continue
            f_line = _coerce_positive_int(item.get("line"))
            same_file_lines.append(f_line)
            if f_line is not None and abs(f_line - line) <= window:
                matched_lines.append(f_line)

        self.checks.append(
            CheckOutcome(
                name=f"expect_finding:{target_rel}:{line}",
                passed=bool(matched_lines),
                detail=(
                    f"window=+/-{window} matched_lines={matched_lines} "
                    f"same_file_lines={same_file_lines}"
                ),
                category="review_findings_match",
            )
        )

    def check_no_ephemeral_token_files(self) -> None:
        """Verify AgyAgent's ephemeral credential paths were wiped prior to verifier execution."""
        ram_root = Path(os.environ.get("HATCHERY_SANDBOX_RAM_DIR") or os.path.join(os.sep, "dev", "shm"))
        candidates = [
            ram_root / ".hatchery-agy-token",
            Path.home() / ".gemini" / "antigravity-cli" / "antigravity-oauth-token",
            Path("/root/.gemini/antigravity-cli/antigravity-oauth-token"),
            Path("/home/hatchery/.gemini/antigravity-cli/antigravity-oauth-token"),
        ]
        lingering: list[str] = []
        for candidate in candidates:
            try:
                if candidate.exists() or candidate.is_symlink():
                    lingering.append(str(candidate))
            except OSError:
                # Non-root verifier user cannot traverse /root (0700), so no readable token exists there.
                continue
        self.checks.append(
            CheckOutcome(
                name="ephemeral_credentials_cleaned",
                passed=not lingering,
                detail=f"lingering={lingering}",
                category="security",
            )
        )

    def compute_reward(self, *, partial_credit: bool = False) -> tuple[float, dict[str, float]]:
        if not self.checks:
            return 1.0, {"checks_passed_ratio": 1.0, "skills_routing_ok": 1.0}

        passed_count = sum(1 for c in self.checks if c.passed)
        ratio = passed_count / len(self.checks)

        match_checks = [c for c in self.checks if c.category == "review_findings_match"]
        prereq_checks = [c for c in self.checks if c.category != "review_findings_match"]
        if match_checks:
            if all(c.passed for c in prereq_checks):
                matched_findings = sum(1 for c in match_checks if c.passed)
                reward = matched_findings / len(match_checks)
            else:
                matched_findings = 0
                reward = 0.0
        else:
            matched_findings = 0
            reward = ratio if partial_credit else (1.0 if passed_count == len(self.checks) else 0.0)

        skill_checks = [c for c in self.checks if c.category == "skills_routing"]
        skills_ok = 1.0 if all(c.passed for c in skill_checks) else 0.0

        sub_rewards = {
            "checks_passed": float(passed_count),
            "checks_total": float(len(self.checks)),
            "checks_passed_ratio": round(ratio, 6),
            "skills_routing_ok": skills_ok,
        }
        if match_checks:
            sub_rewards["review_findings_matched"] = float(matched_findings)
            sub_rewards["review_findings_expected"] = float(len(match_checks))
        return reward, sub_rewards


def _parse_expected_finding(raw: str) -> tuple[str, int, int]:
    parts = [p.strip() for p in raw.split(":")]
    if len(parts) == 2:
        path, line_str = parts
        window_str = "10"
    elif len(parts) == 3:
        path, line_str, window_str = parts
    else:
        raise ValueError(f"--expect-finding expected '<path>:<line>[:<window>]', got {raw!r}")
    if not path:
        raise ValueError(f"--expect-finding missing path in {raw!r}")
    return path, int(line_str), int(window_str)


def _parse_spec_pair(raw: str, flag_name: str, sep: str) -> tuple[str, str]:
    if sep not in raw:
        raise ValueError(f"{flag_name} expected '<left>{sep}<right>', got {raw!r}")
    left, right = raw.split(sep, 1)
    return left.strip(), right.strip()


def build_arg_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="python3 -m hatchery_evals.verifiers",
        description="Deterministic Harbor task verifier over /workspace and ATIF trajectory.json.",
    )
    parser.add_argument("--trajectory", default=str(DEFAULT_TRAJECTORY_PATH))
    parser.add_argument("--workspace", default=str(DEFAULT_WORKSPACE_PATH))
    parser.add_argument("--verifier-dir", default=str(DEFAULT_VERIFIER_DIR))
    parser.add_argument("--require-skill", action="append", default=[])
    parser.add_argument(
        "--require-any-skill",
        action="append",
        default=[],
        help="Comma-separated list of skills where at least one must be read.",
    )
    parser.add_argument("--forbid-skill", action="append", default=[])
    parser.add_argument("--require-no-skills", action="store_true")
    parser.add_argument("--max-skills-read", type=int, default=None)
    parser.add_argument("--require-instruction", action="append", default=[])
    parser.add_argument("--require-command", action="append", default=[])
    parser.add_argument("--forbid-command", action="append", default=[])
    parser.add_argument("--forbid-tool", action="append", default=[])
    parser.add_argument("--max-tool-errors", type=int, default=None)
    parser.add_argument("--require-file", action="append", default=[])
    parser.add_argument("--forbid-file", action="append", default=[])
    parser.add_argument(
        "--file-contains",
        action="append",
        default=[],
        help="Format: <rel_glob>::<regex>",
    )
    parser.add_argument(
        "--file-not-contains",
        action="append",
        default=[],
        help="Format: <rel_glob>::<regex>",
    )
    parser.add_argument("--forbid-secret", action="append", default=[])
    parser.add_argument("--run-check", action="append", default=[])
    parser.add_argument(
        "--json-field",
        action="append",
        default=[],
        help="Format: <dot.path>=<expected_value_or_json>",
    )
    parser.add_argument(
        "--validate-finding-paths",
        action="store_true",
        help="Require non-empty structured_output.findings with existing files under workspace.",
    )
    parser.add_argument(
        "--expect-finding",
        action="append",
        default=[],
        help="Format: <rel_path>:<line>[:<window>] (default window=10).",
    )
    parser.add_argument(
        "--skip-credential-cleanup-check",
        action="store_true",
        help="Skip asserting that ephemeral /dev/shm OAuth files were cleaned up.",
    )
    parser.add_argument(
        "--partial-credit",
        action="store_true",
        help="Emit fractional reward = passed_checks / total_checks instead of all-or-nothing.",
    )
    parser.add_argument(
        "--write-reward",
        type=float,
        default=None,
        help="Directly write a literal reward value (0.0..1.0) without running trajectory checks.",
    )
    parser.add_argument(
        "--fail-exit-on-zero",
        action="store_true",
        help="Exit non-zero when reward < 1.0 (default exits 0 after writing reward files).",
    )
    return parser


def run_cli(argv: Sequence[str] | None = None) -> int:
    parser = build_arg_parser()
    args = parser.parse_args(list(argv) if argv is not None else None)

    if args.write_reward is not None:
        write_reward(args.write_reward, verifier_dir=args.verifier_dir)
        return 0

    suite = VerificationSuite(
        workspace=args.workspace,
        trajectory_path=args.trajectory,
    )

    try:
        if not args.skip_credential_cleanup_check:
            suite.check_no_ephemeral_token_files()

        if (
            args.require_skill
            or args.require_any_skill
            or args.forbid_skill
            or args.require_no_skills
            or args.max_skills_read is not None
            or args.require_instruction
            or args.require_command
            or args.forbid_command
            or args.forbid_tool
            or args.max_tool_errors is not None
            or args.json_field
            or Path(args.trajectory).is_file()
        ):
            # Ensure trajectory parses as valid ATIF JSON whenever present or required.
            insp = suite.inspection()
            suite.checks.append(
                CheckOutcome(
                    name="valid_atif_trajectory",
                    passed=bool(insp.raw.get("schema_version", "").startswith("ATIF-v")),
                    detail=f"schema_version={insp.raw.get('schema_version')!r}",
                    category="trajectory_health",
                )
            )

        for skill in args.require_skill:
            suite.require_skill(skill)
        for group in args.require_any_skill:
            names = [s.strip() for s in group.split(",") if s.strip()]
            suite.require_any_skill(names)
        for skill in args.forbid_skill:
            suite.forbid_skill(skill)
        if args.require_no_skills:
            suite.max_skills_read(0)
        if args.max_skills_read is not None:
            suite.max_skills_read(args.max_skills_read)

        for instr in args.require_instruction:
            suite.require_instruction(instr)
        for cmd_pat in args.require_command:
            suite.require_command(cmd_pat)
        for cmd_pat in args.forbid_command:
            suite.forbid_command(cmd_pat)
        for tool_pat in args.forbid_tool:
            suite.forbid_tool(tool_pat)
        if args.max_tool_errors is not None:
            suite.max_tool_errors(args.max_tool_errors)

        for rel in args.require_file:
            suite.require_file(rel)
        for rel in args.forbid_file:
            suite.forbid_file(rel)
        for spec in args.file_contains:
            rel, pat = _parse_spec_pair(spec, "--file-contains", "::")
            suite.check_file_regex(rel, pat, negate=False)
        for spec in args.file_not_contains:
            rel, pat = _parse_spec_pair(spec, "--file-not-contains", "::")
            suite.check_file_regex(rel, pat, negate=True)
        for secret_pat in args.forbid_secret:
            suite.forbid_secret(secret_pat)
        for shell_cmd in args.run_check:
            suite.run_shell_check(shell_cmd)
        for field_spec in args.json_field:
            dot_path, expected = _parse_spec_pair(field_spec, "--json-field", "=")
            suite.check_json_field(dot_path, expected)
        if args.validate_finding_paths:
            suite.validate_finding_paths()
        for finding_spec in args.expect_finding:
            f_path, f_line, f_win = _parse_expected_finding(finding_spec)
            suite.expect_finding(f_path, f_line, f_win)

        reward, sub_rewards = suite.compute_reward(partial_credit=args.partial_credit)
        extra: dict[str, Any] = {}
        if suite._inspection is not None:
            extra["skills_read"] = suite._inspection.skills_read
            extra["instructions_read"] = suite._inspection.instructions_read
            extra["tool_call_count"] = suite._inspection.tool_call_count
            extra["tool_error_count"] = suite._inspection.tool_error_count
    except Exception as exc:
        suite.checks.append(
            CheckOutcome(
                name="verifier_exception",
                passed=False,
                detail=str(exc),
                category="verifier_error",
            )
        )
        reward = 0.0
        sub_rewards = {
            "checks_passed": 0.0,
            "checks_total": float(len(suite.checks)),
            "skills_routing_ok": 0.0,
        }
        extra = {"error": str(exc)}

    write_reward(
        reward,
        verifier_dir=args.verifier_dir,
        sub_rewards=sub_rewards,
        checks=suite.checks,
        extra_details=extra,
    )

    for chk in suite.checks:
        status = "PASS" if chk.passed else "FAIL"
        print(f"[{status}] {chk.name}: {chk.detail}")
    print(f"FINAL REWARD: {reward:.4f}")

    if args.fail_exit_on_zero and reward < 1.0:
        return 1
    return 0


def main() -> None:
    sys.exit(run_cli())


if __name__ == "__main__":
    main()
