"""Harbor BaseInstalledAgent adapter for the Antigravity CLI (`agy`).

Implements:
- Harbor `--skill` injection into `/workspace/.agents/skills/<skill>/SKILL.md`
  and `$HOME/.agents/skills/<skill>/SKILL.md`.
- Candidate overrides via `--ak`: `agents_md_path`, `openspec_config_path`,
  `prompts_dir`, `json_schema_path`, and `mode` (`auto` | `plan`).
- Ephemeral OAuth credential lifecycle strictly in RAM-backed `/dev/shm`
  (`/dev/shm/.hatchery-agy-token` symlinked to
  `$HOME/.gemini/antigravity-cli/antigravity-oauth-token`) with unconditional
  `try / finally` deletion before Harbor runs `tests/test.sh` or exports logs.
- Redacted ATIF-v1.6 `trajectory.json` conversion and `AgentContext` population.
"""

from __future__ import annotations

import asyncio
import json
import os
import posixpath
import re
import shlex
import subprocess
import sys
import tempfile
from collections.abc import Mapping
from datetime import UTC, datetime
from pathlib import Path
from typing import Any, ClassVar, Literal, override

from harbor.agents.capabilities import AgentCapabilities
from harbor.agents.installed.base import (
    AgentAuthenticationError,
    ApiInternalServerError,
    ApiOverloadedError,
    ApiRateLimitError,
    ApiResponseStalledError,
    ApiUsageLimitError,
    BaseInstalledAgent,
    ErrorPattern,
    NonZeroAgentExitCodeError,
    UnknownApiError,
)
from harbor.agents.options import InstalledAgentOptions
from harbor.environments.base import BaseEnvironment
from harbor.models.agent.context import AgentContext
from harbor.models.trajectories import Trajectory
from pydantic import Field

from hatchery_evals.atif_converter import (
    convert_stream_to_atif,
    extract_secret_literals,
    sanitize,
    write_atif_file,
)

DEFAULT_AGY_MODEL = "gemini-4-neon-high"
DEFAULT_SCRATCH_DIR = "/scratch"
DEFAULT_AGY_OAUTH_FILE = "/etc/hatchery/agy-oauth-token"
DEFAULT_AGY_MANIFEST_AMD64 = (
    "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_amd64_musl.json"
)
DEFAULT_AGY_MANIFEST_ARM64 = (
    "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_arm64.json"
)

REVIEW_VERDICT_SCHEMA = (
    '{"type":"object","properties":{"verdict":{"type":"string","enum":["approve","revise"]},'
    '"summary":{"type":"string"},"feedback":{"type":"string"},'
    '"issues":{"type":"array","items":{"type":"string"}},'
    '"findings":{"type":"array","items":{"type":"object","properties":{'
    '"category":{"type":"string"},"severity":{"type":"string"},"path":{"type":"string"},'
    '"line":{"type":"integer"},"title":{"type":"string"},"message":{"type":"string"}},'
    '"required":["message"]}}},"required":["verdict","summary"]}'
)

_RAM_SCRATCH_ROOT = os.environ.get("HATCHERY_SANDBOX_RAM_DIR") or posixpath.join(posixpath.sep, "dev", "shm")
_SHM_TOKEN_PATH = posixpath.join(_RAM_SCRATCH_ROOT, ".hatchery-agy-token")
_SHM_PROMPT_PATH = posixpath.join(_RAM_SCRATCH_ROOT, ".hatchery-prompt.txt")
_SHM_SCHEMA_PATH = posixpath.join(_RAM_SCRATCH_ROOT, ".hatchery-schema.json")
_SHM_STREAM_PATH = posixpath.join(_RAM_SCRATCH_ROOT, ".hatchery-stream.jsonl")
_SHM_STDERR_PATH = posixpath.join(_RAM_SCRATCH_ROOT, ".hatchery-agy.stderr")

_DIRECTIVE_RE = re.compile(r"<!--\s*hatchery:([a-zA-Z0-9_]+)=([^\s>]+)\s*-->")


class AgyAgentOptions(InstalledAgentOptions):
    """User-facing `--ak key=value` options supported by `AgyAgent`."""

    agents_md_path: str | None = Field(
        default=None,
        description="Optional candidate AGENTS.md uploaded over /workspace/AGENTS.md.",
    )
    openspec_config_path: str | None = Field(
        default=None,
        description="Optional candidate openspec/config.yaml uploaded over /workspace/openspec/config.yaml.",
    )
    design_system_path: str | None = Field(
        default=None,
        description="Optional candidate design-system Markdown file uploaded into the workspace.",
    )
    design_system_rel_path: str = Field(
        default="docs/design-system.md",
        description="Workspace-relative destination path for design_system_path (e.g. docs/design/design-system.md).",
    )
    prompts_dir: str | None = Field(
        default=None,
        description="Optional candidate prompts/ directory for rendering Tier C templates.",
    )
    prompt_name: str | None = Field(
        default=None,
        description="Optional prompt template name (e.g. 'code_reviewer') rendered from prompts_dir.",
    )
    prompt_vars_path: str | None = Field(
        default=None,
        description="Optional JSON file providing template variables for prompt_name.",
    )
    json_schema_path: str | None = Field(
        default=None,
        description="Optional JSON schema file path (or 'review_verdict' alias) passed via --json-schema.",
    )
    mode: Literal["auto", "plan"] = Field(
        default="auto",
        description="agy execution mode ('auto' or 'plan').",
    )
    oauth_token_file: str | None = Field(
        default=None,
        description="Optional host OAuth token file path overriding HATCHERY_AGY_OAUTH_FILE.",
    )
    workdir: str = Field(
        default="/workspace",
        description="Working directory inside the evaluation environment.",
    )
    scratch_dir: str = Field(
        default=DEFAULT_SCRATCH_DIR,
        description="Out-of-repo runtime scratch directory exported as HATCHERY_SCRATCH_DIR.",
    )
    print_timeout: str = Field(
        default="30m",
        description="Headless --print-timeout ceiling passed to agy.",
    )
    enable_codegraph: bool = Field(
        default=False,
        description="When true, wire CodeGraph MCP + index the workspace before running agy.",
    )


_CODEGRAPH_PROMPT_GUIDANCE = (
    "\n\n## CodeGraph Semantic Index\n"
    "When a `.codegraph/` directory exists at the workspace root, reach for CodeGraph BEFORE `rg`/`grep` "
    "or multi-file reads for structural questions (how a flow works, callers/callees, blast radius, "
    "or locating symbols):\n"
    "- **MCP tool (preferred):** `codegraph_explore` returns verbatim line-numbered source, call paths "
    "(including dynamic dispatch), and blast radius in one call. "
    "Treat returned source as already read — do not re-verify with grep/read.\n"
    "- **CLI fallback / subagents:** `codegraph explore \"<symbol or question>\"`, `codegraph impact <symbol>`, "
    "or `git diff --name-only | codegraph affected --stdin`.\n"
    "If `.codegraph/` is absent, skip CodeGraph and use normal search/read tools. Never commit `.codegraph/`.\n"
)


def resolve_scratch_dir_in_prompt(prompt: str, scratch_dir: str) -> str:
    """Resolve non-shell-quoted `$HATCHERY_SCRATCH_DIR/...` paths in prompts to concrete paths.

    Mirrors Hatchery's sandbox prompt materializer in `internal/workflowrt/agy.go`:
    - Leaves prompts without `$HATCHERY_SCRATCH_DIR` untouched.
    - Prepends an explicit runtime scratch directory header.
    - Expands non-double-quoted `$HATCHERY_SCRATCH_DIR/` paths (used by `read_file`/`write_file`)
      while preserving double-quoted `"$HATCHERY_SCRATCH_DIR/..."` in shell commands/scripts.
    """
    clean_dir = scratch_dir.strip()
    if not clean_dir or "$HATCHERY_SCRATCH_DIR" not in prompt:
        return prompt
    resolved = clean_dir.rstrip("/") or "/"
    tok = "$HATCHERY_SCRATCH_DIR/"
    out_lines: list[str] = []
    for line in prompt.splitlines(keepends=True):
        out_parts: list[str] = []
        rest = line
        while True:
            idx = rest.find(tok)
            if idx == -1:
                out_parts.append(rest)
                break
            if idx > 0 and rest[idx - 1] == '"':
                out_parts.append(rest[: idx + len(tok)])
            else:
                out_parts.append(rest[:idx])
                out_parts.append(f"{resolved}/")
            rest = rest[idx + len(tok) :]
        out_lines.append("".join(out_parts))
    header = (
        f"Runtime scratch directory ($HATCHERY_SCRATCH_DIR): {resolved} "
        '(use this exact absolute path with file tools like read_file/write_file; '
        'keep "$HATCHERY_SCRATCH_DIR" inside shell scripts such as demo/run.sh so they stay portable across steps).\n\n'
    )
    return header + "".join(out_lines)


def _sanitize_workspace_rel_path(raw: str | None, *, default: str) -> str:
    candidate = (raw or "").strip().replace("\\", "/")
    if not candidate:
        return default
    if candidate.startswith("/") or "\x00" in candidate:
        raise ValueError(f"design_system_rel_path must be a relative workspace path: {raw!r}")
    parts = [p for p in candidate.split("/") if p not in ("", ".")]
    if not parts or any(p == ".." for p in parts):
        raise ValueError(f"design_system_rel_path must not contain traversal: {raw!r}")
    return posixpath.join(*parts)


def _go_truthy(val: Any) -> bool:
    if val is None or val is False:
        return False
    if isinstance(val, (int, float)):
        return val != 0
    if isinstance(val, (str, list, dict, tuple, set)):
        return len(val) > 0
    return bool(val)


def _tokenize_go_template(template_text: str) -> list[tuple[str, str]]:
    tokens: list[tuple[str, str]] = []
    pos = 0
    trim_next_leading = False
    total_len = len(template_text)

    while pos < total_len:
        open_idx = template_text.find("{{", pos)
        if open_idx == -1:
            break
        close_idx = template_text.find("}}", open_idx + 2)
        if close_idx == -1:
            raise ValueError("Unclosed Go template action '{{'")

        literal = template_text[pos:open_idx]
        if trim_next_leading:
            literal = literal.lstrip()

        inner = template_text[open_idx + 2 : close_idx]
        left_trim = inner.startswith("-") and (len(inner) == 1 or inner[1].isspace())
        right_trim = inner.endswith("-") and (len(inner) == 1 or inner[-2].isspace())
        if left_trim:
            inner = inner[1:]
        if right_trim:
            inner = inner[:-1]
        expr = inner.strip()

        if left_trim:
            if literal:
                literal = literal.rstrip()
            elif tokens and tokens[-1][0] == "lit":
                tokens[-1] = ("lit", tokens[-1][1].rstrip())
        if literal:
            tokens.append(("lit", literal))
        tokens.append(("act", expr))
        trim_next_leading = right_trim
        pos = close_idx + 2

    tail = template_text[pos:]
    if trim_next_leading:
        tail = tail.lstrip()
    if tail:
        tokens.append(("lit", tail))
    return tokens


def render_go_prompt_template(template_text: str, data: Mapping[str, Any]) -> str:
    """Render Hatchery Go `text/template` prompt templates (`prompts/*.tmpl`).

    Supports `{{ .Field }}`, `{{ truncate .Field N }}`, shared style helpers
    (`{{ humanWritingStyle }}`, `{{ reviewSummaryStyle }}`), and nested
    `{{ if .Field }} ... {{ else }} ... {{ end }}` blocks with `{{-` / `-}}`
    whitespace trimming identically to `internal/prompts/prompts.go`.
    """
    const_funcs = {
        "humanWritingStyle": (
            "Writing style for human-facing output (Simplified Technical English style, "
            "keeping project domain terms):\n"
            "- Use short sentences (aim for <= 20 words, one idea per sentence) in active voice.\n"
            "- Lead with what the user sees or can do. Let screenshots, diagrams, and motion "
            "clips carry visual detail instead of repeating them in long paragraphs.\n"
            "- Keep internal code details out of human prose: omit class/struct/type/method "
            "names, file paths, SwiftUI/CSS animation parameters, hex color codes, and unit "
            "test or dataset counts. Keep exact technical identifiers in design.md, specs, "
            "tasks, and code diffs.\n"
            "- Format for fast scanning: use brief headings and short bullets instead of "
            "dense paragraphs.\n"
            "- Co-locate each visual asset with its explanation (best-effort layout): give "
            "every screenshot, diagram, or motion clip its own `### <Short Descriptive Title>` "
            "heading, **What this shows:** ... and **What to check:** ... lines immediately "
            "adjacent to the embedded `![Caption](assets/...)` link in one self-contained "
            "section per asset, rather than grouping unexplained images at the top."
        ),
        "reviewSummaryStyle": (
            "Reviewer summary writing style (Simplified Technical English style):\n"
            '- On "approve": write 1-2 short plain-English sentences (<= 35 words total) '
            "stating the outcome only. Do NOT list every verified item, repeat counts, hex "
            "tokens, file paths, or code symbols, or write a verification proof log.\n"
            '- On "revise": write 1-2 short plain-English sentences naming the blocking issue; '
            "put exact file/line details in feedback or findings."
        ),
        "testingPolicy": (
            "Follow the repository's testing policy in `AGENTS.md` (and `openspec/config.yaml` "
            "when present) and the **testing pyramid**: cover domain rules, validation, "
            "persistence, navigation/state, and view-model/rendering logic with fast "
            "deterministic unit tests that run in CI. Do **NOT** add or maintain flaky "
            "UI/XCUITest suites unless the repository's `AGENTS.md` and CI pipeline explicitly "
            "require them; for visual or UI-wiring proof, rely on deterministic unit/rendering "
            "tests plus the PR visual demo."
        ),
    }
    tokens = _tokenize_go_template(template_text)

    def _eval_block(idx: int, active: bool) -> tuple[str, int]:
        parts: list[str] = []
        cur = idx
        while cur < len(tokens):
            kind, payload = tokens[cur]
            if kind == "lit":
                if active:
                    parts.append(payload)
                cur += 1
                continue

            expr = str(payload)
            if expr in ("end", "else"):
                return "".join(parts), cur

            if expr.startswith("if "):
                field_expr = expr[3:].strip()
                cond = _eval_go_condition(field_expr, data) if active else False
                true_text, stop_idx = _eval_block(cur + 1, active and cond)
                if stop_idx >= len(tokens):
                    raise ValueError(f"Unclosed Go template {{if {field_expr}}}")
                stop_expr = str(tokens[stop_idx][1])
                false_text = ""
                if stop_expr == "else":
                    false_text, stop_idx = _eval_block(stop_idx + 1, active and not cond)
                    if stop_idx >= len(tokens) or str(tokens[stop_idx][1]) != "end":
                        raise ValueError(f"Unclosed Go template {{else}} for {field_expr}")
                if active:
                    parts.append(true_text if cond else false_text)
                cur = stop_idx + 1
                continue

            if expr.startswith("truncate "):
                args = expr.split()
                if len(args) != 3:
                    raise ValueError(f"Invalid truncate expression: {expr!r}")
                raw_val = str(_lookup_field(args[1], data) or "")
                max_len = int(args[2])
                if active:
                    if 0 < max_len < len(raw_val):
                        parts.append(raw_val[:max_len] + "...")
                    else:
                        parts.append(raw_val)
                cur += 1
                continue

            if expr.startswith("verifyCommandsBlock "):
                args = expr.split()
                if len(args) != 4:
                    raise ValueError(f"Invalid verifyCommandsBlock expression: {expr!r}")
                fast_cmd = str(_lookup_field(args[2], data) or "").strip()
                full_cmd = str(_lookup_field(args[3], data) or "").strip()
                if active:
                    lines = []
                    if fast_cmd:
                        lines.append(
                            f"Fast local verification command (fast static + unit checks): `{fast_cmd}`"
                        )
                    if full_cmd:
                        lines.append(f"Project verification command: `{full_cmd}`")
                    if lines:
                        parts.append("\n" + "\n".join(lines))
                cur += 1
                continue

            if expr.startswith("localVerifyPolicy "):
                args = expr.split()
                if len(args) != 4:
                    raise ValueError(f"Invalid localVerifyPolicy expression: {expr!r}")
                ci_mode = str(_lookup_field(args[1], data) or "").strip()
                fast_cmd = str(_lookup_field(args[2], data) or "").strip()
                full_cmd = str(_lookup_field(args[3], data) or "").strip()
                full_label = f"`{full_cmd}`" if full_cmd else "`make check`"
                fast_label = f"`{fast_cmd}`" if fast_cmd else "fast static + unit test checks"
                if active:
                    if ci_mode == "local":
                        parts.append(
                            f"Run the project's full deterministic verification suite ({full_label}) "
                            "**once** after targeted checks pass (reusing build caches / `DerivedData` "
                            "/ `test-without-building` when possible)."
                        )
                    else:
                        parts.append(
                            f"Run {fast_label} plus any targeted test class directly touched by your "
                            "change (reusing build caches / `DerivedData` / `test-without-building` "
                            f"when possible). Do **NOT** run the full repo-wide {full_label} locally "
                            "(even if `AGENTS.md` recommends it for human pre-push checks) — Hatchery "
                            "runs the full authoritative CI suite **once** in `ci-and-fix` "
                            "immediately after push."
                        )
                cur += 1
                continue

            if expr in const_funcs:
                if active:
                    parts.append(const_funcs[expr])
                cur += 1
                continue

            if expr.startswith("."):
                val = _lookup_field(expr, data)
                if active and val is not None:
                    parts.append(str(val))
                cur += 1
                continue

            raise ValueError(f"Unsupported Go template action: {expr!r}")

        return "".join(parts), cur

    rendered, end_idx = _eval_block(0, True)
    if end_idx != len(tokens):
        raise ValueError(f"Unexpected trailing Go template action: {tokens[end_idx][1]!r}")
    return rendered.strip()


def _eval_go_atom(token: str, data: Mapping[str, Any]) -> Any:
    if token.startswith("."):
        return _lookup_field(token, data)
    if len(token) >= 2 and token[0] == token[-1] and token[0] in ('"', "'"):
        return token[1:-1]
    if token == "true":
        return True
    if token == "false":
        return False
    try:
        return int(token)
    except ValueError:
        pass
    try:
        return float(token)
    except ValueError as exc:
        raise ValueError(f"Unsupported Go template value: {token!r}") from exc


def _coerce_numeric_zero(lhs: Any, rhs: Any) -> tuple[Any, Any]:
    if isinstance(rhs, (int, float)) and not isinstance(rhs, bool) and lhs in ("", None):
        return 0, rhs
    if isinstance(lhs, (int, float)) and not isinstance(lhs, bool) and rhs in ("", None):
        return lhs, 0
    return lhs, rhs


def _eval_go_condition(expr: str, data: Mapping[str, Any]) -> bool:
    parts = shlex.split(expr, posix=False)
    if not parts:
        raise ValueError("Empty Go template condition")
    if len(parts) == 1:
        return _go_truthy(_eval_go_atom(parts[0], data))
    op = parts[0]
    if op == "not" and len(parts) == 2:
        return not _go_truthy(_eval_go_atom(parts[1], data))
    if op in ("and", "or") and len(parts) >= 3:
        vals = [_go_truthy(_eval_go_atom(p, data)) for p in parts[1:]]
        return all(vals) if op == "and" else any(vals)
    if op in ("eq", "ne", "gt", "ge", "lt", "le") and len(parts) == 3:
        lhs, rhs = _coerce_numeric_zero(_eval_go_atom(parts[1], data), _eval_go_atom(parts[2], data))
        if op == "eq":
            return bool(lhs == rhs)
        if op == "ne":
            return bool(lhs != rhs)
        if op == "gt":
            return bool(lhs > rhs)
        if op == "ge":
            return bool(lhs >= rhs)
        if op == "lt":
            return bool(lhs < rhs)
        return bool(lhs <= rhs)
    raise ValueError(f"Unsupported Go template condition: {expr!r}")


def _lookup_field(expr: str, data: Mapping[str, Any]) -> Any:
    if not expr.startswith("."):
        raise ValueError(f"Expected '.Field' reference, got {expr!r}")
    key = expr[1:].strip()
    if not key:
        return data
    cur: Any = data
    for part in key.split("."):
        if not isinstance(cur, Mapping) or part not in cur:
            return ""
        cur = cur[part]
    return cur


def _write_private_temp_payload(directory: str, content: str) -> Path:
    local_file = Path(directory) / "payload"
    fd = os.open(str(local_file), os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    try:
        os.write(fd, content.encode("utf-8"))
    finally:
        os.close(fd)
    return local_file


def _read_optional_utf8_file(path: Path) -> str | None:
    if not path.is_file():
        return None
    return path.read_text(encoding="utf-8", errors="replace")


def _default_repo_prompts_dir() -> Path | None:
    candidate = Path(__file__).resolve().parents[2] / "prompts"
    return candidate if candidate.is_dir() else None


def _read_privileged_file(path: Path) -> str | None:
    """Read a host credential file directly, or via passwordless sudo on Linux if root-owned."""
    try:
        if path.is_file():
            content = path.read_text(encoding="utf-8").strip()
            if content:
                return content
    except PermissionError:
        pass

    if sys.platform.startswith("linux"):
        try:
            proc = subprocess.run(
                ["sudo", "-n", "cat", str(path)],
                capture_output=True,
                text=True,
                timeout=5,
                check=False,
            )
            if proc.returncode == 0 and proc.stdout.strip():
                return proc.stdout.strip()
        except (OSError, subprocess.SubprocessError):
            pass
    return None


def resolve_host_agy_oauth_token(
    explicit_file: str | None = None,
    env: Mapping[str, str] | None = None,
) -> str:
    """Resolve the raw `agy` OAuth token bundle from host file, systemd creds, env, or Keychain."""
    env_map = env if env is not None else os.environ

    direct_token = (env_map.get("AGY_OAUTH_TOKEN") or "").strip()
    if direct_token:
        return direct_token

    cred_dir = (env_map.get("CREDENTIALS_DIRECTORY") or "").strip()
    if cred_dir:
        cred_val = _read_privileged_file(Path(cred_dir) / "agy-oauth-token")
        if cred_val:
            return cred_val

    file_candidate = explicit_file or (env_map.get("HATCHERY_AGY_OAUTH_FILE") or "").strip() or DEFAULT_AGY_OAUTH_FILE
    file_val = _read_privileged_file(Path(file_candidate).expanduser())
    if file_val:
        return file_val

    if sys.platform == "darwin":
        local_cli_token = Path.home() / ".gemini" / "antigravity-cli" / "antigravity-oauth-token"
        local_val = _read_privileged_file(local_cli_token)
        if local_val:
            return local_val
        for service in ("hatchery-agy-oauth", "antigravity-oauth-token"):
            try:
                proc = subprocess.run(
                    ["security", "find-generic-password", "-s", service, "-w"],
                    capture_output=True,
                    text=True,
                    timeout=5,
                    check=False,
                )
                if proc.returncode == 0 and proc.stdout.strip():
                    return proc.stdout.strip()
            except (OSError, subprocess.SubprocessError):
                continue

    raise AgentAuthenticationError(
        f"Missing agy OAuth token: checked AGY_OAUTH_TOKEN, CREDENTIALS_DIRECTORY, and {file_candidate!r}."
    )


class AgyAgent(BaseInstalledAgent):
    """Harbor BaseInstalledAgent implementation for Hatchery's `agy` CLI."""

    capabilities: ClassVar[AgentCapabilities] = AgentCapabilities(
        atif=True,
        skills=True,
        mcp_servers=True,
        reasoning_effort=True,
    )
    options_model: ClassVar[type[InstalledAgentOptions]] = AgyAgentOptions
    options: AgyAgentOptions

    ERROR_PATTERNS: ClassVar[list[ErrorPattern]] = [
        *BaseInstalledAgent.ERROR_PATTERNS,
        ErrorPattern(
            r'AGY_ERROR:.*"status":"RESOURCE_EXHAUSTED".*"retryable":\s*true.*',
            ApiRateLimitError,
        ),
        ErrorPattern(
            r'AGY_ERROR:.*"status":"RESOURCE_EXHAUSTED".*"retryable":\s*false.*',
            ApiUsageLimitError,
        ),
        ErrorPattern(
            r'AGY_ERROR:.*"status":"UNAVAILABLE".*"retryable":\s*true.*',
            ApiOverloadedError,
        ),
        ErrorPattern(
            r'AGY_ERROR:.*"status":"INTERNAL".*"retryable":\s*true.*',
            ApiInternalServerError,
        ),
        ErrorPattern(
            r'AGY_ERROR:.*"status":"DEADLINE_EXCEEDED".*"retryable":\s*true.*',
            ApiResponseStalledError,
        ),
        ErrorPattern(
            r'AGY_ERROR:.*"status":"UNAUTHENTICATED".*',
            AgentAuthenticationError,
        ),
        ErrorPattern(r'AGY_ERROR:.*"retryable":\s*true.*', UnknownApiError),
        ErrorPattern(
            r'AGY_ERROR:.*"retryable":\s*false.*',
            NonZeroAgentExitCodeError,
        ),
    ]

    @staticmethod
    @override
    def name() -> str:
        return "agy"

    @override
    def get_version_command(self) -> str | None:
        return "agy --version"

    @override
    async def install(self, environment: BaseEnvironment) -> None:
        """Skip download when `agy` is pre-baked in `hatchery-eval-base:go1.26`; else install."""
        if await self.is_requested_version_installed(environment):
            return

        await self.ensure_system_dependencies(environment, ("curl", "ca_certificates", "tar"))
        install_cmd = (
            "set -eu; "
            "arch=$(uname -m); "
            'case "$arch" in '
            f"x86_64) manifest_url={shlex.quote(DEFAULT_AGY_MANIFEST_AMD64)} ;; "
            f"aarch64|arm64) manifest_url={shlex.quote(DEFAULT_AGY_MANIFEST_ARM64)} ;; "
            '*) echo "Unsupported arch: $arch" >&2; exit 1 ;; '
            "esac; "
            "tmp=$(mktemp -d); trap 'rm -rf \"$tmp\"' EXIT; "
            'manifest=$(curl -fsSL "$manifest_url"); '
            "url=$(printf '%s\\n' \"$manifest\" | "
            'sed -n \'s/.*"url"[[:space:]]*:[[:space:]]*"\\([^"]*\\)".*/\\1/p\' | head -n 1); '
            "sha=$(printf '%s\\n' \"$manifest\" | "
            'sed -n \'s/.*"sha512"[[:space:]]*:[[:space:]]*"\\([^"]*\\)".*/\\1/p\' | head -n 1); '
            'test -n "$url" && test -n "$sha"; '
            'curl -fsSL -o "$tmp/agy.tar.gz" "$url"; '
            'printf \'%s  %s\\n\' "$sha" "$tmp/agy.tar.gz" | sha512sum -c - >/dev/null; '
            'mkdir -p "$tmp/unpack"; '
            'tar -xzf "$tmp/agy.tar.gz" -C "$tmp/unpack"; '
            'bin=$(find "$tmp/unpack" -maxdepth 2 -type f \\( -name antigravity -o -name agy \\) | head -n 1); '
            'install -m 0755 "$bin" /usr/local/bin/agy; '
            "ln -sf /usr/local/bin/agy /usr/bin/agy"
        )
        await self.exec_as_root(environment, command=install_cmd)

    @override
    async def configure(self, environment: BaseEnvironment) -> None:
        """Stage Harbor `--skill` directories and candidate `--ak` workspace overrides."""
        workdir = self.options.workdir or "/workspace"

        if self.skills_dir:
            q_src = shlex.quote(self.skills_dir)
            q_ws_skills = shlex.quote(posixpath.join(workdir, ".agents", "skills"))
            stage_cmd = (
                f"if [ -d {q_src} ]; then "
                f'mkdir -p {q_ws_skills} "$HOME/.agents/skills" '
                f'"$HOME/.gemini/config/skills" "$HOME/.gemini/antigravity-cli/skills"; '
                f"for entry in {q_src}/*; do "
                '[ -d "$entry" ] || continue; '
                'name=$(basename "$entry"); '
                f'rm -rf {q_ws_skills}/"$name" "$HOME/.agents/skills/$name" '
                '"$HOME/.gemini/config/skills/$name" "$HOME/.gemini/antigravity-cli/skills/$name"; '
                f'cp -a "$entry" {q_ws_skills}/"$name"; '
                'cp -a "$entry" "$HOME/.agents/skills/$name"; '
                'cp -a "$entry" "$HOME/.gemini/config/skills/$name"; '
                'cp -a "$entry" "$HOME/.gemini/antigravity-cli/skills/$name"; '
                "done; "
                "fi"
            )
            await self.exec_as_agent(environment, command=stage_cmd)

        if self.options.agents_md_path:
            src_agents = Path(self.options.agents_md_path).expanduser().resolve()
            if not src_agents.is_file():
                raise FileNotFoundError(f"agents_md_path not found: {src_agents}")
            await self._upload_agent_owned_file(
                environment,
                src_agents,
                posixpath.join(workdir, "AGENTS.md"),
            )

        if self.options.openspec_config_path:
            src_cfg = Path(self.options.openspec_config_path).expanduser().resolve()
            if not src_cfg.is_file():
                raise FileNotFoundError(f"openspec_config_path not found: {src_cfg}")
            await self.exec_as_agent(
                environment,
                command=f"mkdir -p {shlex.quote(posixpath.join(workdir, 'openspec'))}",
            )
            await self._upload_agent_owned_file(
                environment,
                src_cfg,
                posixpath.join(workdir, "openspec", "config.yaml"),
            )

        if self.options.design_system_path:
            src_ds = Path(self.options.design_system_path).expanduser().resolve()
            if not src_ds.is_file():
                raise FileNotFoundError(f"design_system_path not found: {src_ds}")
            rel_ds = _sanitize_workspace_rel_path(self.options.design_system_rel_path, default="docs/design-system.md")
            dest_ds = posixpath.join(workdir, rel_ds)
            await self.exec_as_agent(
                environment,
                command=f"mkdir -p {shlex.quote(posixpath.dirname(dest_ds))}",
            )
            await self._upload_agent_owned_file(
                environment,
                src_ds,
                dest_ds,
            )

    def _resolve_instruction_and_schema(self, raw_instruction: str) -> tuple[str, str | None]:
        """Render Tier C prompt templates when configured and resolve optional JSON schema."""
        rendered_instruction = self.render_instruction(raw_instruction)
        directives = dict(_DIRECTIVE_RE.findall(rendered_instruction))

        prompt_name = self.options.prompt_name or directives.get("prompt_template")
        schema_spec = self.options.json_schema_path or directives.get("json_schema")

        if prompt_name:
            prompts_root = (
                Path(self.options.prompts_dir).expanduser().resolve()
                if self.options.prompts_dir
                else _default_repo_prompts_dir()
            )
            if prompts_root is None or not prompts_root.is_dir():
                raise FileNotFoundError(
                    f"prompts_dir not found for template {prompt_name!r}: {self.options.prompts_dir!r}"
                )
            tmpl_filename = prompt_name if prompt_name.endswith(".tmpl") else f"{prompt_name}.tmpl"
            tmpl_path = prompts_root / tmpl_filename
            if not tmpl_path.is_file():
                raise FileNotFoundError(f"Prompt template not found: {tmpl_path}")
            self._resolved_prompt_template_path = tmpl_path

            template_vars: dict[str, Any] = {}
            if self.options.prompt_vars_path:
                vars_path = Path(self.options.prompt_vars_path).expanduser().resolve()
                template_vars = json.loads(vars_path.read_text(encoding="utf-8"))
            else:
                stripped = _DIRECTIVE_RE.sub("", rendered_instruction).strip()
                if stripped.startswith("{"):
                    template_vars = json.loads(stripped)
            rendered_instruction = render_go_prompt_template(
                tmpl_path.read_text(encoding="utf-8"),
                template_vars,
            )

        schema_content: str | None = None
        if schema_spec:
            if schema_spec == "review_verdict":
                schema_content = REVIEW_VERDICT_SCHEMA
            else:
                schema_file = Path(schema_spec).expanduser().resolve()
                if not schema_file.is_file():
                    raise FileNotFoundError(f"json_schema_path not found: {schema_file}")
                schema_content = schema_file.read_text(encoding="utf-8").strip()

        return rendered_instruction, schema_content

    async def _upload_ephemeral_text(
        self,
        environment: BaseEnvironment,
        content: str,
        remote_path: str,
        *,
        mode: str = "600",
    ) -> None:
        """Write text to `remote_path` in RAM without placing content on argv or overlay2 disk."""
        compose_runner = getattr(environment, "_run_docker_compose_command", None)
        if callable(compose_runner):
            exec_cmd = ["exec", "-T"]
            if environment.default_user is not None:
                exec_cmd.extend(["-u", str(environment.default_user)])
            exec_cmd.extend(
                [
                    "main",
                    "sh",
                    "-c",
                    (
                        f"umask 077 && cat > {shlex.quote(remote_path)} "
                        f"&& chmod {shlex.quote(mode)} {shlex.quote(remote_path)}"
                    ),
                ]
            )
            await compose_runner(
                exec_cmd,
                check=True,
                stdin_data=content.encode("utf-8"),
            )
            return

        with tempfile.TemporaryDirectory(prefix="hatchery-eval-") as tmp_dir:
            local_file = await asyncio.to_thread(_write_private_temp_payload, tmp_dir, content)
            await environment.upload_file(local_file, remote_path)

        await environment.exec(
            command=(
                f"agent_uid=$(id -u hatchery 2>/dev/null || id -u); "
                f"agent_gid=$(id -g hatchery 2>/dev/null || id -g); "
                f'chown "$agent_uid:$agent_gid" {shlex.quote(remote_path)} 2>/dev/null || true; '
                f"chmod {shlex.quote(mode)} {shlex.quote(remote_path)}"
            ),
            user="root",
        )

    async def _read_remote_ephemeral_file(
        self,
        environment: BaseEnvironment,
        remote_path: str,
    ) -> str:
        """Read an ephemeral file from the sandbox into host memory before deletion."""
        if not callable(getattr(environment, "_run_docker_compose_command", None)):
            with tempfile.TemporaryDirectory(prefix="hatchery-read-") as tmp_dir:
                local_path = Path(tmp_dir) / "captured"
                try:
                    await environment.download_file(remote_path, local_path)
                    downloaded = await asyncio.to_thread(_read_optional_utf8_file, local_path)
                    if downloaded is not None:
                        return downloaded
                except Exception:
                    pass

        res = await environment.exec(
            command=f"[ -f {shlex.quote(remote_path)} ] && cat {shlex.quote(remote_path)} || true"
        )
        return res.stdout or ""

    async def _cleanup_ephemeral_credentials(self, environment: BaseEnvironment) -> None:
        """Unconditionally purge RAM-backed OAuth tokens and prompt/stream scratch files."""
        shm_targets = " ".join(
            shlex.quote(p)
            for p in (
                _SHM_TOKEN_PATH,
                _SHM_PROMPT_PATH,
                _SHM_SCHEMA_PATH,
                _SHM_STREAM_PATH,
                _SHM_STDERR_PATH,
            )
        )
        agent_cleanup = (
            f'rm -f -- {shm_targets} "$HOME/.gemini/antigravity-cli/antigravity-oauth-token" 2>/dev/null || true'
        )
        root_cleanup = (
            f"rm -f -- {shm_targets} "
            "/root/.gemini/antigravity-cli/antigravity-oauth-token "
            "/home/*/.gemini/antigravity-cli/antigravity-oauth-token 2>/dev/null || true"
        )
        try:
            await environment.exec(command=agent_cleanup)
        except Exception:
            pass
        try:
            await environment.exec(command=root_cleanup, user="root")
        except Exception:
            pass

    def _build_settings_json(self) -> str:
        config: dict[str, Any] = {
            "allowNonWorkspaceAccess": True,
            "experimental": {"skills": True},
        }
        if self.mcp_servers:
            servers: dict[str, Any] = {}
            for server in self.mcp_servers:
                if server.transport == "stdio":
                    servers[server.name] = {
                        "command": server.command,
                        "args": server.args,
                    }
                else:
                    servers[server.name] = {"serverUrl": server.url, "disabled": False}
            config["mcpServers"] = servers
        return json.dumps(config, indent=2)

    def _effective_model_slug(self) -> str:
        if not self.model_name:
            return DEFAULT_AGY_MODEL
        _, slug = self._parse_model_name(self.model_name)
        return slug or DEFAULT_AGY_MODEL

    @override
    async def run(
        self,
        instruction: str,
        environment: BaseEnvironment,
        context: AgentContext,
    ) -> None:
        self._resolved_prompt_template_path: Path | None = None
        rendered_instruction, schema_content = self._resolve_instruction_and_schema(instruction)
        oauth_token = resolve_host_agy_oauth_token(
            explicit_file=self.options.oauth_token_file,
            env={**os.environ, **self._extra_env},
        )
        secret_literals = extract_secret_literals(oauth_token)

        if self._resolved_prompt_template_path is not None:
            await self.exec_as_agent(environment, command="mkdir -p /runtime/prompts")
            await self._upload_agent_owned_file(
                environment,
                self._resolved_prompt_template_path,
                posixpath.join("/runtime/prompts", self._resolved_prompt_template_path.name),
            )

        start_time = datetime.now(UTC)
        workdir = self.options.workdir or "/workspace"
        scratch_dir = self.options.scratch_dir or DEFAULT_SCRATCH_DIR
        effective_scratch_dir = (
            "/work/scratch"
            if environment.type() == "hatchery-firecracker" and scratch_dir == DEFAULT_SCRATCH_DIR
            else scratch_dir
        )
        delivered_instruction = resolve_scratch_dir_in_prompt(rendered_instruction, effective_scratch_dir)
        if self.options.enable_codegraph:
            delivered_instruction = delivered_instruction.rstrip("\n") + _CODEGRAPH_PROMPT_GUIDANCE
        model_slug = self._effective_model_slug()
        exec_result: Any = None
        captured_stdout = ""
        captured_stderr = ""

        try:
            await self._upload_ephemeral_text(environment, oauth_token, _SHM_TOKEN_PATH, mode="600")
            await self._upload_ephemeral_text(environment, delivered_instruction, _SHM_PROMPT_PATH, mode="600")
            if schema_content is not None:
                await self._upload_ephemeral_text(environment, schema_content, _SHM_SCHEMA_PATH, mode="600")

            settings_escaped = shlex.quote(self._build_settings_json())
            link_cmd = (
                'mkdir -p "$HOME/.gemini/antigravity-cli" '
                f"{shlex.quote(scratch_dir)} && "
                f"chmod 600 {shlex.quote(_SHM_TOKEN_PATH)} && "
                f"ln -sf {shlex.quote(_SHM_TOKEN_PATH)} "
                '"$HOME/.gemini/antigravity-cli/antigravity-oauth-token" && '
                f"printf '%s' {settings_escaped} > \"$HOME/.gemini/antigravity-cli/settings.json\""
            )
            await self.exec_as_agent(environment, command=link_cmd)
            if self.options.enable_codegraph:
                cg_mcp_json = shlex.quote(
                    json.dumps(
                        {
                            "mcpServers": {
                                "codegraph": {
                                    "command": "/usr/local/bin/codegraph",
                                    "args": ["serve", "--mcp", "--no-telemetry"],
                                }
                            }
                        },
                        indent=2,
                    )
                )
                cg_setup_cmd = (
                    'mkdir -p "$HOME/.gemini/config" && '
                    f"printf '%s\\n' {cg_mcp_json} > \"$HOME/.gemini/config/mcp_config.json\" && "
                    f"cd {shlex.quote(workdir)} && "
                    "if command -v codegraph >/dev/null 2>&1; then "
                    "CODEGRAPH_TELEMETRY=0 DO_NOT_TRACK=1 codegraph init --yes --local-only >/dev/null 2>&1 || true; "
                    "fi"
                )
                await self.exec_as_agent(environment, command=cg_setup_cmd)

            cmd_parts = [
                "agy",
                '-p "$(cat ' + shlex.quote(_SHM_PROMPT_PATH) + ')"',
                "--output-format stream-json",
                f"--mode {shlex.quote(self.options.mode)}",
                f"--print-timeout {shlex.quote(self.options.print_timeout)}",
                '--add-dir "$PWD"',
                '--add-dir "$HATCHERY_SCRATCH_DIR"',
                "--dangerously-skip-permissions",
            ]
            if model_slug:
                cmd_parts.append(f"--model {shlex.quote(model_slug)}")
            if self.options.reasoning_effort:
                cmd_parts.append(f"--effort {shlex.quote(self.options.reasoning_effort)}")
            if schema_content is not None:
                cmd_parts.append(f"--json-schema {shlex.quote(_SHM_SCHEMA_PATH)}")

            agy_invocation = " ".join(cmd_parts)
            run_script = (
                f"{agy_invocation} "
                f">{shlex.quote(_SHM_STREAM_PATH)} "
                f"2>{shlex.quote(_SHM_STDERR_PATH)} </dev/null"
            )
            exec_result = await environment.exec(
                command=run_script,
                cwd=workdir,
                env={
                    "AGY_CLI_DISABLE_AUTO_UPDATE": "true",
                    "GEMINI_CLI_TRUST_WORKSPACE": "true",
                    "HATCHERY_SCRATCH_DIR": scratch_dir,
                    "CODEGRAPH_TELEMETRY": "0",
                    "DO_NOT_TRACK": "1",
                },
            )
        finally:
            try:
                captured_stdout = await asyncio.shield(self._read_remote_ephemeral_file(environment, _SHM_STREAM_PATH))
                captured_stderr = await asyncio.shield(self._read_remote_ephemeral_file(environment, _SHM_STDERR_PATH))
            finally:
                await asyncio.shield(self._cleanup_ephemeral_credentials(environment))

            if not captured_stdout and exec_result is not None and exec_result.stdout:
                captured_stdout = exec_result.stdout
            if not captured_stderr and exec_result is not None and exec_result.stderr:
                captured_stderr = exec_result.stderr

            await asyncio.shield(
                self._persist_trajectory_and_populate_context(
                    environment=environment,
                    context=context,
                    raw_stdout=captured_stdout,
                    raw_stderr=captured_stderr,
                    prompt=delivered_instruction,
                    model_slug=model_slug or "",
                    start_time=start_time,
                    secret_literals=secret_literals,
                )
            )

        if exec_result is not None and exec_result.return_code != 0:
            redacted_result = type(exec_result)(
                return_code=exec_result.return_code,
                stdout=sanitize(captured_stdout, extra_secrets=secret_literals),
                stderr=sanitize(captured_stderr, extra_secrets=secret_literals),
            )
            raise self._classify_exec_error("agy --output-format stream-json", redacted_result)

    async def _persist_trajectory_and_populate_context(
        self,
        *,
        environment: BaseEnvironment,
        context: AgentContext,
        raw_stdout: str,
        raw_stderr: str,
        prompt: str,
        model_slug: str,
        start_time: datetime,
        secret_literals: list[str],
    ) -> None:
        self.logs_dir.mkdir(parents=True, exist_ok=True)
        trial_id = str(self.context_id) if self.context_id is not None else ""
        parsed, atif_doc = convert_stream_to_atif(
            raw_stdout,
            prompt=prompt,
            model=model_slug,
            agent_name=self.name(),
            agent_version=self.version() or "unknown",
            session_id=self.session_id or trial_id,
            start_time=start_time,
            trial_id=trial_id,
            extra_secrets=secret_literals,
        )

        # Validate against Harbor's official Pydantic ATIF schema.
        validated = Trajectory.model_validate(atif_doc)
        canonical_dict = validated.to_json_dict()

        host_traj_path = write_atif_file(self.logs_dir / "trajectory.json", canonical_dict)
        if raw_stdout:
            (self.logs_dir / "agy-stream.jsonl").write_text(
                sanitize(raw_stdout, extra_secrets=secret_literals),
                encoding="utf-8",
            )
        if raw_stderr:
            (self.logs_dir / "agy-stderr.log").write_text(
                sanitize(raw_stderr, extra_secrets=secret_literals),
                encoding="utf-8",
            )

        # Ensure /logs/agent/trajectory.json is present inside non-mounted containers
        # before Harbor invokes tests/test.sh.
        env_traj_path = f"{self.environment_logs_dir.as_posix()}/trajectory.json"
        if not environment.is_path_mounted(self.environment_logs_dir, self.logs_dir):
            try:
                await environment.upload_file(host_traj_path, env_traj_path)
            except Exception as exc:
                self.logger.debug("Could not pre-upload trajectory.json to environment: %s", exc)

        summary = parsed.summary
        context.n_input_tokens = summary.usage.atif_prompt_tokens
        context.n_output_tokens = summary.usage.output_tokens
        context.n_cache_tokens = summary.usage.cache_read_tokens
        context.metadata = {
            "conversation_id": parsed.conversation_id,
            "skills_read": list(summary.skills_read),
            "instructions_read": list(summary.instructions_read),
            "tool_call_count": summary.tool_call_count,
            "tool_error_count": summary.tool_error_count,
            "failed_commands": [
                {
                    "step_index": fc.step_index,
                    "command": fc.command,
                    "error": fc.error,
                }
                for fc in summary.failed_commands
            ],
            "subagents": [
                {
                    "type_name": sub.type_name,
                    "role": sub.role,
                    "conversation_id": sub.conversation_id,
                }
                for sub in summary.subagents
            ],
            "structured_output": summary.structured_output,
            "duration_seconds": summary.duration_seconds,
            "status": parsed.result.status if parsed.result else "",
            "finished_reason": parsed.result.finished_reason if parsed.result else "",
        }
