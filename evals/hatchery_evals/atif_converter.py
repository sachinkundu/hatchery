"""Convert agy --output-format stream-json NDJSON into redacted Harbor ATIF-v1.6 JSON.

Maintains 1:1 secret-redaction and behavioral-summary parity with Hatchery's Go
`internal/trajectory` package while remaining pure-stdlib so it runs inside both
the host Harbor harness and standalone task verifier containers.
"""

from __future__ import annotations

import json
import posixpath
import re
from collections.abc import Mapping, Sequence
from dataclasses import asdict, dataclass, field
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

ATIF_SCHEMA_VERSION = "ATIF-v1.6"
REDACTED_PLACEHOLDER = "[REDACTED]"
MAX_SPAN_IO_BYTES = 32768
MAX_ATIF_BYTES = 2 << 20  # 2 MiB

_SECRET_KEY_NAMES = frozenset(
    {
        "access_token",
        "refresh_token",
        "id_token",
        "client_secret",
        "api_key",
        "apikey",
        "password",
        "authorization",
    }
)

_URL_USER_INFO_RE = re.compile(r"(https?://)[^/\s:@]+:[^/\s@]+@")
_JSON_SECRET_RE = re.compile(
    r'(?i)"(access_token|refresh_token|id_token|client_secret|api_key|apikey|password|authorization)"'
    r'(\s*:\s*)"([^"\\]*(?:\\.[^"\\]*)*)"'
)
_ESCAPED_JSON_SECRET_RE = re.compile(
    r'(?i)\\"(access_token|refresh_token|id_token|client_secret|api_key|apikey|password|authorization)\\"'
    r'(\s*:\s*)\\"([^"\\]*)\\"'
)
_QUERY_SECRET_RE = re.compile(
    r"""(?i)\b(access_token|refresh_token|id_token|client_secret|api_key|apikey|password|authorization)=([^&\s"'`]+)"""
)
_BEARER_TOKEN_RE = re.compile(r"(?i)\b(Bearer)\s+[A-Za-z0-9._~+/=-]{4,}")
_BASIC_TOKEN_RE = re.compile(r"(?i)\b(Basic)\s+[A-Za-z0-9+/=_-]{4,}")
_GITHUB_PAT_RE = re.compile(r"\b(?:gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,})\b")
_LANGFUSE_KEY_RE = re.compile(r"\b(?:sk|pk)-lf-[A-Za-z0-9_-]{6,}\b")
_LINEAR_KEY_RE = re.compile(r"\blin_(?:api|oauth)_[A-Za-z0-9_-]{6,}\b")

_CANONICAL_SKILL_RE = re.compile(r"(?:^|/)(?:skills|\.agents/skills)/([^/]+)/SKILL\.md$")
_ANY_SKILL_RE = re.compile(r"(?:^|/)([^/]+)/SKILL\.md$")
_INSTRUCTION_RE = re.compile(
    r"""(?:^|/)(AGENTS\.md|CLAUDE\.md|architecture\.md|openspec/config\.yaml|\.agents/rules/[^\s"'`;|&)]+)$"""
)
_NON_ZERO_EXIT_RE = re.compile(
    r"(?i)\b(?:command exited with code|exited with status|exit status|exit code:?)\s+([1-9][0-9]*)\b"
)
_SHELL_READ_VERB_RE = re.compile(r"(?:^|[;|&\s(])(?:cat|head|tail|sed|awk|less|more|bat|nl|grep|rg)\b")
_SHELL_FILE_READ_RE = re.compile(r"(?:^|[;|&\s(])(?:cat|head|tail|sed|awk|less|more|bat|nl)\b")
_SHELL_SEARCH_VERB_RE = re.compile(r"(?:^|[;|&\s(])(?:rg|grep|egrep|fgrep|find|fd)\b")
_SHELL_CODEGRAPH_RE = re.compile(
    r"(?:^|[;|&\s(])(?:[^\s;|&()]*/)?codegraph\s+(?:explore|query|node|callers|callees|impact|implementations|affected|context|files|cycles)\b"
)
_SHELL_TOKEN_SPLIT_RE = re.compile(r"""[\s"'`;|&<>()]+""")

_FILE_READ_TOOLS = frozenset(
    {
        "read",
        "read_file",
        "view_file",
        "sed_file",
        "read_resource",
        "view_file_outline",
        "view_code_item",
    }
)
_SEARCH_TOOLS = frozenset(
    {
        "grep",
        "grep_search",
        "find",
        "find_by_name",
        "glob",
        "list_dir",
        "search",
        "search_files",
        "ripgrep",
    }
)
_SHELL_COMMAND_TOOLS = frozenset(
    {
        "run_command",
        "bash",
        "shell",
        "exec_command",
        "terminal",
    }
)
_PATH_PARAM_KEYS = frozenset(
    {
        "path",
        "absolutepath",
        "absolute_path",
        "file_path",
        "filepath",
        "targetfile",
        "target_file",
        "file",
        "uri",
    }
)
_MULTI_PATH_PARAM_KEYS = frozenset({"paths", "files"})
_COMMAND_PARAM_KEYS = ("CommandLine", "command_line", "command", "cmd", "script")


def extract_secret_literals(raw_secret_bundle: str | None) -> list[str]:
    """Extract sensitive literal strings from an OAuth token or JSON credential bundle."""
    if not raw_secret_bundle:
        return []
    trimmed = raw_secret_bundle.strip()
    if not trimmed:
        return []

    literals: list[str] = []
    if len(trimmed) >= 8:
        literals.append(trimmed)

    try:
        parsed = json.loads(trimmed)
    except json.JSONDecodeError:
        parsed = None

    def _collect(obj: Any) -> None:
        if isinstance(obj, dict):
            for key, val in obj.items():
                if _is_secret_key(str(key)) and isinstance(val, str) and len(val.strip()) >= 6:
                    literals.append(val.strip())
                else:
                    _collect(val)
        elif isinstance(obj, list):
            for item in obj:
                _collect(item)

    if parsed is not None:
        _collect(parsed)

    # Sort longest first so composite strings redact cleanly before substrings.
    deduped = sorted(set(literals), key=len, reverse=True)
    return deduped


def _is_secret_key(key: str) -> bool:
    norm = key.strip().lower().replace("-", "_")
    return norm in _SECRET_KEY_NAMES


def sanitize(text: str, extra_secrets: Sequence[str] | None = None) -> str:
    """Scrub auth headers, PAT/API prefixes, URL userinfo, JSON/query secrets, and literals."""
    if not text:
        return ""
    out = text
    if extra_secrets:
        for secret in extra_secrets:
            if secret and len(secret) >= 6 and secret in out:
                out = out.replace(secret, REDACTED_PLACEHOLDER)
    out = _URL_USER_INFO_RE.sub(rf"\1{REDACTED_PLACEHOLDER}@", out)
    out = _JSON_SECRET_RE.sub(rf'"\1"\2"{REDACTED_PLACEHOLDER}"', out)
    out = _ESCAPED_JSON_SECRET_RE.sub(rf"\"\1\"\2\"{REDACTED_PLACEHOLDER}\"", out)
    out = _QUERY_SECRET_RE.sub(rf"\1={REDACTED_PLACEHOLDER}", out)
    out = _BEARER_TOKEN_RE.sub(rf"\1 {REDACTED_PLACEHOLDER}", out)
    out = _BASIC_TOKEN_RE.sub(rf"\1 {REDACTED_PLACEHOLDER}", out)
    out = _GITHUB_PAT_RE.sub(REDACTED_PLACEHOLDER, out)
    out = _LANGFUSE_KEY_RE.sub(REDACTED_PLACEHOLDER, out)
    out = _LINEAR_KEY_RE.sub(REDACTED_PLACEHOLDER, out)
    return out


def sanitize_map(
    mapping: Mapping[str, Any] | None,
    extra_secrets: Sequence[str] | None = None,
) -> dict[str, Any]:
    """Deep-sanitize a dictionary, masking secret-named keys and scrubbing values."""
    if mapping is None:
        return {}
    out: dict[str, Any] = {}
    for key, value in mapping.items():
        str_key = str(key)
        if _is_secret_key(str_key):
            out[str_key] = REDACTED_PLACEHOLDER
        else:
            out[str_key] = sanitize_value(value, extra_secrets=extra_secrets)
    return out


def sanitize_value(value: Any, extra_secrets: Sequence[str] | None = None) -> Any:
    """Recursively scrub strings, mappings, and sequences."""
    if isinstance(value, str):
        return sanitize(value, extra_secrets=extra_secrets)
    if isinstance(value, Mapping):
        return sanitize_map(value, extra_secrets=extra_secrets)
    if isinstance(value, list):
        return [sanitize_value(elem, extra_secrets=extra_secrets) for elem in value]
    if isinstance(value, tuple):
        return [sanitize_value(elem, extra_secrets=extra_secrets) for elem in value]
    return value


def truncate_bytes(text: str, limit: int) -> str:
    """Cap UTF-8 string to `limit` bytes on a valid codepoint boundary."""
    if limit <= 0:
        return text
    encoded = text.encode("utf-8")
    orig_len = len(encoded)
    if orig_len <= limit:
        return text

    approx_suffix = f"... [truncated {orig_len} bytes]".encode()
    keep = limit - len(approx_suffix)
    if keep <= 0:
        prefix = encoded[:limit].decode("utf-8", errors="ignore")
        kept_bytes = len(prefix.encode("utf-8"))
        return f"{prefix}... [truncated {orig_len - kept_bytes} bytes]"

    prefix = encoded[:keep].decode("utf-8", errors="ignore")
    kept_bytes = len(prefix.encode("utf-8"))
    suffix = f"... [truncated {orig_len - kept_bytes} bytes]"
    while kept_bytes > 0 and kept_bytes + len(suffix.encode("utf-8")) > limit:
        prefix = encoded[: kept_bytes - 1].decode("utf-8", errors="ignore")
        kept_bytes = len(prefix.encode("utf-8"))
        suffix = f"... [truncated {orig_len - kept_bytes} bytes]"
    return prefix + suffix


def truncate_span_io(text: str, extra_secrets: Sequence[str] | None = None) -> str:
    """Scrub secrets and cap string to MAX_SPAN_IO_BYTES."""
    return truncate_bytes(sanitize(text, extra_secrets=extra_secrets), MAX_SPAN_IO_BYTES)


@dataclass
class TokenUsage:
    input_tokens: int = 0
    output_tokens: int = 0
    thinking_tokens: int = 0
    cache_read_tokens: int = 0
    total_tokens: int = 0

    def has_any(self) -> bool:
        return any(
            (
                self.input_tokens > 0,
                self.output_tokens > 0,
                self.thinking_tokens > 0,
                self.cache_read_tokens > 0,
                self.total_tokens > 0,
            )
        )

    def normalized(self) -> TokenUsage:
        total = self.total_tokens
        if total == 0 and (self.input_tokens > 0 or self.output_tokens > 0 or self.thinking_tokens > 0):
            total = self.input_tokens + self.output_tokens + self.thinking_tokens
        return TokenUsage(
            input_tokens=self.input_tokens,
            output_tokens=self.output_tokens,
            thinking_tokens=self.thinking_tokens,
            cache_read_tokens=self.cache_read_tokens,
            total_tokens=total,
        )

    @property
    def atif_prompt_tokens(self) -> int:
        """ATIF defines prompt_tokens as inclusive of cache_read_tokens."""
        return self.input_tokens + self.cache_read_tokens


@dataclass
class InitInfo:
    cwd: str = ""
    tools: list[str] = field(default_factory=list)
    permission_mode: str = ""
    model: str = ""
    agent: str = ""
    json_schema: Any = None


@dataclass
class ToolError:
    type: str = ""
    message: str = ""


@dataclass
class ToolInfo:
    name: str = ""
    parameters: dict[str, Any] = field(default_factory=dict)
    output: str = ""
    error: ToolError | None = None


@dataclass
class SubagentRef:
    type_name: str = ""
    role: str = ""
    conversation_id: str = ""
    log_uri: str = ""
    workspace_uris: list[str] = field(default_factory=list)


@dataclass
class ParsedStep:
    step_index: int
    state: str = ""
    step_type: str = ""
    tool_name: str = ""
    text: str = ""
    duration_seconds: float = 0.0
    usage: TokenUsage | None = None
    tool_info: ToolInfo | None = None
    subagents: list[SubagentRef] = field(default_factory=list)
    incomplete: bool = False


@dataclass
class ResultEnvelope:
    conversation_id: str = ""
    status: str = ""
    response: str = ""
    error: str = ""
    duration_seconds: float = 0.0
    num_turns: int = 0
    structured_output: Any = None
    usage: TokenUsage | None = None
    finished_reason: str = ""


@dataclass
class FailedCommand:
    step_index: int
    command: str
    error: str


@dataclass
class TrajectorySummary:
    skills_read: list[str] = field(default_factory=list)
    instructions_read: list[str] = field(default_factory=list)
    tool_call_count: int = 0
    tool_error_count: int = 0
    codegraph_calls: int = 0
    file_read_calls: int = 0
    search_calls: int = 0
    peak_turn_input_tokens: int = 0
    failed_commands: list[FailedCommand] = field(default_factory=list)
    subagents: list[SubagentRef] = field(default_factory=list)
    structured_output: Any = None
    usage: TokenUsage = field(default_factory=TokenUsage)
    duration_seconds: float = 0.0


@dataclass
class ParsedTrajectory:
    conversation_id: str = ""
    init: InitInfo | None = None
    steps: list[ParsedStep] = field(default_factory=list)
    result: ResultEnvelope | None = None
    summary: TrajectorySummary = field(default_factory=TrajectorySummary)


def _as_int(value: Any) -> int:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return 0
    return int(value)


def _as_float(value: Any) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return 0.0
    return float(value)


def _parse_token_usage(raw: Any) -> TokenUsage | None:
    if not isinstance(raw, Mapping):
        return None
    return TokenUsage(
        input_tokens=_as_int(raw.get("input_tokens")),
        output_tokens=_as_int(raw.get("output_tokens")),
        thinking_tokens=_as_int(raw.get("thinking_tokens")),
        cache_read_tokens=_as_int(raw.get("cache_read_tokens")),
        total_tokens=_as_int(raw.get("total_tokens")),
    ).normalized()


def _parse_subagent(raw: Mapping[str, Any], extra_secrets: Sequence[str] | None = None) -> SubagentRef:
    uris = raw.get("workspace_uris")
    clean_uris = (
        [sanitize(str(u), extra_secrets=extra_secrets) for u in uris if isinstance(u, str)]
        if isinstance(uris, list)
        else []
    )
    return SubagentRef(
        type_name=sanitize(str(raw.get("type_name") or ""), extra_secrets=extra_secrets),
        role=sanitize(str(raw.get("role") or ""), extra_secrets=extra_secrets),
        conversation_id=sanitize(str(raw.get("conversation_id") or ""), extra_secrets=extra_secrets),
        log_uri=sanitize(str(raw.get("log_uri") or ""), extra_secrets=extra_secrets),
        workspace_uris=clean_uris,
    )


def _append_unique_subagent(items: list[SubagentRef], candidate: SubagentRef) -> None:
    for existing in items:
        if existing.conversation_id and existing.conversation_id == candidate.conversation_id:
            return
        if (
            not existing.conversation_id
            and not candidate.conversation_id
            and existing.type_name == candidate.type_name
            and existing.role == candidate.role
        ):
            return
    items.append(candidate)


def _decode_tool_parameters(raw: Any, extra_secrets: Sequence[str] | None = None) -> dict[str, Any]:
    if raw is None:
        return {}
    if isinstance(raw, Mapping):
        return sanitize_map(raw, extra_secrets=extra_secrets)
    if isinstance(raw, str):
        trimmed = raw.strip()
        if not trimmed or trimmed == "null":
            return {}
        try:
            decoded = json.loads(trimmed)
        except json.JSONDecodeError:
            return {"raw": sanitize(trimmed, extra_secrets=extra_secrets)}
        if isinstance(decoded, Mapping):
            return sanitize_map(decoded, extra_secrets=extra_secrets)
        return {"raw": sanitize(trimmed, extra_secrets=extra_secrets)}
    return {"raw": sanitize(json.dumps(raw), extra_secrets=extra_secrets)}


def _decode_tool_output(raw: Any, extra_secrets: Sequence[str] | None = None) -> tuple[str, bool]:
    if raw is None:
        return "", False
    if isinstance(raw, str):
        return sanitize(raw, extra_secrets=extra_secrets), True
    return sanitize(json.dumps(raw, ensure_ascii=False), extra_secrets=extra_secrets), True


def _decode_tool_error(raw: Any, extra_secrets: Sequence[str] | None = None) -> ToolError | None:
    if raw is None:
        return None
    if isinstance(raw, str):
        if not raw.strip():
            return None
        return ToolError(message=sanitize(raw, extra_secrets=extra_secrets))
    if isinstance(raw, Mapping):
        err_type = sanitize(str(raw.get("type") or ""), extra_secrets=extra_secrets)
        err_msg = sanitize(str(raw.get("message") or ""), extra_secrets=extra_secrets)
        if not err_type and not err_msg:
            return None
        return ToolError(type=err_type, message=err_msg)
    return ToolError(message=sanitize(json.dumps(raw), extra_secrets=extra_secrets))


def _parse_result_envelope(raw: Mapping[str, Any], extra_secrets: Sequence[str] | None = None) -> ResultEnvelope:
    structured = raw.get("structured_output")
    if structured is not None:
        structured = sanitize_value(structured, extra_secrets=extra_secrets)
    return ResultEnvelope(
        conversation_id=sanitize(str(raw.get("conversation_id") or ""), extra_secrets=extra_secrets),
        status=sanitize(str(raw.get("status") or ""), extra_secrets=extra_secrets),
        response=sanitize(str(raw.get("response") or ""), extra_secrets=extra_secrets),
        error=sanitize(str(raw.get("error") or ""), extra_secrets=extra_secrets),
        duration_seconds=_as_float(raw.get("duration_seconds")),
        num_turns=_as_int(raw.get("num_turns")),
        structured_output=structured,
        usage=_parse_token_usage(raw.get("usage")),
        finished_reason=sanitize(str(raw.get("finished_reason") or ""), extra_secrets=extra_secrets),
    )


def parse_stream_json(
    stdout: str,
    *,
    extra_secrets: Sequence[str] | None = None,
) -> ParsedTrajectory:
    """Parse agy --output-format stream-json NDJSON (or legacy json) and scrub secrets."""
    trimmed = (stdout or "").strip()
    if not trimmed:
        return ParsedTrajectory()

    out = ParsedTrajectory()
    step_by_index: dict[int, ParsedStep] = {}
    saw_stream_event = False

    for raw_line in trimmed.splitlines():
        line = raw_line.strip()
        if not line.startswith("{"):
            continue
        try:
            evt = json.loads(line)
        except json.JSONDecodeError:
            continue
        if not isinstance(evt, Mapping):
            continue

        event_kind = evt.get("event")
        if event_kind == "init":
            saw_stream_event = True
            conv_id = str(evt.get("conversation_id") or "")
            if conv_id:
                out.conversation_id = sanitize(conv_id, extra_secrets=extra_secrets)
            init_raw = evt.get("init")
            if isinstance(init_raw, Mapping):
                tools_raw = init_raw.get("tools")
                tools = (
                    [sanitize(str(t), extra_secrets=extra_secrets) for t in tools_raw]
                    if isinstance(tools_raw, list)
                    else []
                )
                out.init = InitInfo(
                    cwd=sanitize(str(init_raw.get("cwd") or ""), extra_secrets=extra_secrets),
                    tools=tools,
                    permission_mode=sanitize(str(init_raw.get("permission_mode") or ""), extra_secrets=extra_secrets),
                    model=sanitize(str(init_raw.get("model") or ""), extra_secrets=extra_secrets),
                    agent=sanitize(str(init_raw.get("agent") or ""), extra_secrets=extra_secrets),
                    json_schema=sanitize_value(init_raw.get("json_schema"), extra_secrets=extra_secrets),
                )
        elif event_kind == "step_update":
            saw_stream_event = True
            su = evt.get("step_update")
            if isinstance(su, Mapping):
                if not out.conversation_id and su.get("conversation_id"):
                    out.conversation_id = sanitize(str(su["conversation_id"]), extra_secrets=extra_secrets)
                _accumulate_step_update(step_by_index, su, extra_secrets=extra_secrets)
        elif event_kind == "result":
            saw_stream_event = True
            res_raw = evt.get("result")
            if isinstance(res_raw, Mapping):
                out.result = _parse_result_envelope(res_raw, extra_secrets=extra_secrets)
                if not out.conversation_id and out.result.conversation_id:
                    out.conversation_id = out.result.conversation_id
        elif any(evt.get(k) for k in ("status", "response", "error")):
            saw_stream_event = True
            out.result = _parse_result_envelope(evt, extra_secrets=extra_secrets)
            if not out.conversation_id and out.result.conversation_id:
                out.conversation_id = out.result.conversation_id

    if not saw_stream_event:
        try:
            legacy_obj = json.loads(trimmed)
        except json.JSONDecodeError:
            legacy_obj = None
        if isinstance(legacy_obj, Mapping) and any(legacy_obj.get(k) for k in ("status", "response", "error")):
            out.result = _parse_result_envelope(legacy_obj, extra_secrets=extra_secrets)
            if not out.conversation_id and out.result.conversation_id:
                out.conversation_id = out.result.conversation_id

    out.steps = _finalize_steps(step_by_index, extra_secrets=extra_secrets)
    out.summary = _build_summary(out)
    return out


def _accumulate_step_update(
    step_by_index: dict[int, ParsedStep],
    su: Mapping[str, Any],
    *,
    extra_secrets: Sequence[str] | None = None,
) -> None:
    idx = _as_int(su.get("step_index"))
    acc = step_by_index.get(idx)
    if acc is None:
        acc = ParsedStep(step_index=idx)
        step_by_index[idx] = acc

    if su.get("state"):
        acc.state = str(su["state"])
    if su.get("step_type"):
        acc.step_type = str(su["step_type"])
    if su.get("tool_name"):
        acc.tool_name = str(su["tool_name"])
    if su.get("text_delta"):
        acc.text += str(su["text_delta"])

    dur = _as_float(su.get("duration_seconds"))
    if dur > 0:
        acc.duration_seconds = dur

    usage = _parse_token_usage(su.get("usage"))
    if usage is not None:
        acc.usage = usage

    tool_raw = su.get("tool_info")
    if isinstance(tool_raw, Mapping):
        if acc.tool_info is None:
            acc.tool_info = ToolInfo()
        if tool_raw.get("name"):
            acc.tool_info.name = str(tool_raw["name"])
        if not acc.tool_name and acc.tool_info.name:
            acc.tool_name = acc.tool_info.name
        params = _decode_tool_parameters(tool_raw.get("parameters"), extra_secrets=extra_secrets)
        if params:
            acc.tool_info.parameters.update(params)
        output, has_output = _decode_tool_output(tool_raw.get("output"), extra_secrets=extra_secrets)
        if has_output:
            acc.tool_info.output = output
        tool_err = _decode_tool_error(tool_raw.get("error"), extra_secrets=extra_secrets)
        if tool_err is not None:
            acc.tool_info.error = tool_err

    sub_info = su.get("subagent_info")
    if isinstance(sub_info, Mapping) and isinstance(sub_info.get("subagents"), list):
        for raw_sub in sub_info["subagents"]:
            if isinstance(raw_sub, Mapping):
                _append_unique_subagent(acc.subagents, _parse_subagent(raw_sub, extra_secrets=extra_secrets))


def _finalize_steps(
    step_by_index: dict[int, ParsedStep],
    *,
    extra_secrets: Sequence[str] | None = None,
) -> list[ParsedStep]:
    steps: list[ParsedStep] = []
    for idx in sorted(step_by_index):
        step = step_by_index[idx]
        step.text = sanitize(step.text, extra_secrets=extra_secrets)
        step.tool_name = sanitize(step.tool_name, extra_secrets=extra_secrets)
        if step.state.upper() == "ACTIVE":
            step.incomplete = True
            step.state = "incomplete"
        if step.tool_info is not None:
            step.tool_info.name = sanitize(step.tool_info.name, extra_secrets=extra_secrets)
            step.tool_info.parameters = sanitize_map(step.tool_info.parameters, extra_secrets=extra_secrets)
            step.tool_info.output = sanitize(step.tool_info.output, extra_secrets=extra_secrets)
        steps.append(step)
    return steps


def _is_tool_step(step: ParsedStep) -> bool:
    return step.step_type == "tool" or step.tool_info is not None or bool(step.tool_name)


def _resolve_tool_name(step: ParsedStep) -> str:
    if step.tool_name.strip():
        return step.tool_name.strip()
    if step.tool_info is not None and step.tool_info.name.strip():
        return step.tool_info.name.strip()
    return ""


def _normalize_repo_path(raw: str) -> str:
    trimmed = raw.strip().strip("\"'`")
    if not trimmed:
        return ""
    slash = trimmed.replace("\\", "/")
    cleaned = posixpath.normpath(slash)
    return "" if cleaned == "." else cleaned


def classify_skill_path(raw_path: str) -> str:
    """Return skill name when `raw_path` targets `<skill>/SKILL.md`, else empty string."""
    norm = _normalize_repo_path(raw_path)
    if not norm:
        return ""
    m = _CANONICAL_SKILL_RE.search(norm)
    if m:
        return m.group(1)
    m = _ANY_SKILL_RE.search(norm)
    if m and m.group(1) not in (".", ".."):
        return m.group(1)
    if norm == "SKILL.md":
        return "SKILL.md"
    return ""


def classify_instruction_path(raw_path: str) -> str:
    """Return canonical instruction path when `raw_path` targets repo rules/instructions."""
    norm = _normalize_repo_path(raw_path)
    if not norm:
        return ""
    m = _INSTRUCTION_RE.search(norm)
    return m.group(1) if m else ""


def _extract_command_string(params: Mapping[str, Any]) -> str:
    for wanted in _COMMAND_PARAM_KEYS:
        for key, value in params.items():
            if key.lower() == wanted.lower() and isinstance(value, str):
                return value.strip()
    return ""


def _extract_read_targets(tool_name: str, params: Mapping[str, Any]) -> list[str]:
    if not params:
        return []
    lower = tool_name.lower().strip()
    if lower in _FILE_READ_TOOLS:
        paths: list[str] = []
        for key, value in params.items():
            lk = key.strip().lower()
            if lk in _PATH_PARAM_KEYS and isinstance(value, str) and value.strip():
                paths.append(value.strip())
            elif lk in _MULTI_PATH_PARAM_KEYS and isinstance(value, list):
                for item in value:
                    if isinstance(item, str) and item.strip():
                        paths.append(item.strip())
        return paths
    if lower in _SHELL_COMMAND_TOOLS:
        cmd = _extract_command_string(params)
        if not cmd:
            return []
        if _SHELL_READ_VERB_RE.search(cmd) or any(tok in cmd for tok in ("< ", '<"', "<'")):
            return [tok for tok in _SHELL_TOKEN_SPLIT_RE.split(cmd) if tok]
    return []


def _detect_tool_step_failure(tool_name: str, info: ToolInfo | None) -> tuple[str, bool]:
    if info is None:
        return "", False
    if info.error is not None:
        msg = info.error.message.strip() or info.error.type.strip() or "tool execution failed"
        return msg, True
    if tool_name.lower().strip() in _SHELL_COMMAND_TOOLS and info.output:
        if _NON_ZERO_EXIT_RE.search(info.output):
            first_line = info.output.strip().splitlines()[0]
            return first_line, True
    return "", False


def _extract_subagent_from_params(params: Mapping[str, Any]) -> SubagentRef:
    ref = SubagentRef()
    for key, value in params.items():
        if not isinstance(value, str):
            continue
        norm_key = key.lower().replace("_", "")
        if norm_key in ("typename", "agent", "subagenttype"):
            ref.type_name = value.strip()
        elif norm_key in ("role", "description") and not ref.role:
            ref.role = value.strip()
    return ref


def _extract_structured_output(res: ResultEnvelope | None) -> Any:
    if res is None:
        return None
    if res.structured_output is not None:
        return res.structured_output
    text = res.response.strip()
    if text.startswith("{") and text.endswith("}"):
        try:
            return json.loads(text)
        except json.JSONDecodeError:
            return None
    return None


def _is_codegraph_tool(lower_tool: str, params: Mapping[str, Any]) -> bool:
    if "codegraph" in lower_tool:
        return True
    if lower_tool == "call_mcp_tool":
        srv = params.get("ServerName") or params.get("server_name") or ""
        return isinstance(srv, str) and srv.strip().lower() == "codegraph"
    return False


def _classify_discovery_tool(summary: TrajectorySummary, tool_name: str, params: Mapping[str, Any]) -> None:
    lower = tool_name.strip().lower()
    if _is_codegraph_tool(lower, params):
        summary.codegraph_calls += 1
    elif lower in _FILE_READ_TOOLS:
        summary.file_read_calls += 1
    elif lower in _SEARCH_TOOLS:
        summary.search_calls += 1
    elif lower in _SHELL_COMMAND_TOOLS:
        cmd = _extract_command_string(params)
        if not cmd:
            return
        if _SHELL_CODEGRAPH_RE.search(cmd):
            summary.codegraph_calls += 1
        if _SHELL_SEARCH_VERB_RE.search(cmd):
            summary.search_calls += 1
        if _SHELL_FILE_READ_RE.search(cmd):
            summary.file_read_calls += 1


def _build_summary(parsed: ParsedTrajectory) -> TrajectorySummary:
    summary = TrajectorySummary()
    sum_duration = 0.0
    sum_usage = TokenUsage()

    for step in parsed.steps:
        sum_duration += step.duration_seconds
        if step.usage is not None:
            sum_usage.input_tokens += step.usage.input_tokens
            sum_usage.output_tokens += step.usage.output_tokens
            sum_usage.thinking_tokens += step.usage.thinking_tokens
            sum_usage.cache_read_tokens += step.usage.cache_read_tokens
            sum_usage.total_tokens += step.usage.total_tokens
            if step.usage.input_tokens > summary.peak_turn_input_tokens:
                summary.peak_turn_input_tokens = step.usage.input_tokens
        for sub in step.subagents:
            _append_unique_subagent(summary.subagents, sub)

        if _is_tool_step(step):
            summary.tool_call_count += 1
            tool_name = _resolve_tool_name(step)
            params = step.tool_info.parameters if step.tool_info is not None else {}
            _classify_discovery_tool(summary, tool_name, params)

            for candidate in _extract_read_targets(tool_name, params):
                skill = classify_skill_path(candidate)
                if skill and skill not in summary.skills_read:
                    summary.skills_read.append(skill)
                instr = classify_instruction_path(candidate)
                if instr and instr not in summary.instructions_read:
                    summary.instructions_read.append(instr)

            if tool_name == "invoke_subagent" and not step.subagents and params:
                sub = _extract_subagent_from_params(params)
                if sub.type_name or sub.role:
                    _append_unique_subagent(summary.subagents, sub)

            err_text, failed = _detect_tool_step_failure(tool_name, step.tool_info)
            if failed:
                summary.tool_error_count += 1
                if tool_name.lower().strip() in _SHELL_COMMAND_TOOLS:
                    cmd_text = _extract_command_string(params)
                    summary.failed_commands.append(
                        FailedCommand(
                            step_index=step.step_index,
                            command=truncate_bytes(cmd_text, 512),
                            error=truncate_bytes(err_text, 512),
                        )
                    )

    if parsed.result is not None and parsed.result.usage is not None and parsed.result.usage.has_any():
        summary.usage = parsed.result.usage.normalized()
    else:
        summary.usage = sum_usage.normalized()

    if parsed.result is not None and parsed.result.duration_seconds > 0:
        summary.duration_seconds = parsed.result.duration_seconds
    else:
        summary.duration_seconds = sum_duration

    summary.structured_output = _extract_structured_output(parsed.result)
    return summary


def _map_step_source(step_type: str) -> str:
    if step_type == "user_input":
        return "user"
    if step_type in ("system_message", "checkpoint"):
        return "system"
    return "agent"


def _format_iso(dt: datetime) -> str:
    return dt.astimezone(UTC).isoformat().replace("+00:00", "Z")


def build_atif_dict(
    parsed: ParsedTrajectory,
    *,
    prompt: str = "",
    model: str = "",
    agent_name: str = "agy",
    agent_version: str = "unknown",
    session_id: str = "",
    start_time: datetime | None = None,
    job_id: str = "",
    trial_id: str = "",
    task_id: str = "",
    extra_secrets: Sequence[str] | None = None,
) -> dict[str, Any]:
    """Build a Harbor ATIF-v1.6 dictionary valid under `harbor.models.trajectories.Trajectory`."""
    resolved_model = (model or (parsed.init.model if parsed.init else "") or "").strip()
    resolved_model = sanitize(resolved_model, extra_secrets=extra_secrets)

    resolved_session = (
        parsed.conversation_id
        or sanitize(session_id.strip(), extra_secrets=extra_secrets)
        or sanitize(trial_id.strip(), extra_secrets=extra_secrets)
        or "unknown"
    )
    sanitized_prompt = sanitize(prompt, extra_secrets=extra_secrets)
    cursor = (start_time or datetime.now(UTC)).astimezone(UTC)

    atif_steps: list[dict[str, Any]] = []
    last_agent_idx = -1

    if not parsed.steps and sanitized_prompt:
        atif_steps.append(
            {
                "step_id": 1,
                "timestamp": _format_iso(cursor),
                "source": "user",
                "message": sanitized_prompt,
            }
        )

    for step in parsed.steps:
        step_ts = _format_iso(cursor)
        if step.duration_seconds > 0:
            cursor = cursor + timedelta(seconds=step.duration_seconds)

        source = _map_step_source(step.step_type)
        message = step.text
        if source == "user" and not message:
            message = sanitized_prompt

        step_obj: dict[str, Any] = {
            "step_id": len(atif_steps) + 1,
            "timestamp": step_ts,
            "source": source,
            "message": message,
        }

        if source == "agent":
            if resolved_model:
                step_obj["model_name"] = resolved_model
            if _is_tool_step(step):
                tool_name = _resolve_tool_name(step) or "unknown"
                call_id = f"call_{step.step_index}"
                _, is_err = _detect_tool_step_failure(tool_name, step.tool_info)
                args: dict[str, Any] = {}
                obs_text = ""
                if step.tool_info is not None:
                    args = step.tool_info.parameters or {}
                    obs_text = step.tool_info.output
                    if step.tool_info.error and step.tool_info.error.message:
                        obs_text = (
                            f"{obs_text}\n{step.tool_info.error.message}" if obs_text else step.tool_info.error.message
                        )
                step_obj["tool_calls"] = [
                    {
                        "tool_call_id": call_id,
                        "function_name": tool_name,
                        "arguments": args,
                    }
                ]
                obs_result: dict[str, Any] = {
                    "source_call_id": call_id,
                    "content": obs_text,
                }
                if is_err:
                    obs_result["extra"] = {"is_error": True}
                step_obj["observation"] = {"results": [obs_result]}

            if step.usage is not None or step.duration_seconds > 0:
                metrics: dict[str, Any] = {}
                metrics_extra: dict[str, Any] = {}
                if step.usage is not None:
                    metrics["prompt_tokens"] = step.usage.atif_prompt_tokens
                    metrics["completion_tokens"] = step.usage.output_tokens
                    metrics["cached_tokens"] = step.usage.cache_read_tokens
                    if step.usage.thinking_tokens > 0:
                        metrics_extra["thinking_tokens"] = step.usage.thinking_tokens
                if step.duration_seconds > 0:
                    metrics_extra["duration_seconds"] = step.duration_seconds
                if metrics_extra:
                    metrics["extra"] = metrics_extra
                step_obj["metrics"] = metrics

        step_extra: dict[str, Any] = {}
        if step.incomplete:
            step_extra["incomplete"] = True
        if step.subagents:
            step_extra["subagents"] = [asdict(s) for s in step.subagents]
        if step_extra:
            step_obj["extra"] = step_extra

        if step_obj["source"] == "agent" and "tool_calls" not in step_obj:
            last_agent_idx = len(atif_steps)
        atif_steps.append(step_obj)

    # Attach terminal response if not already captured on the final agent step.
    if parsed.result is not None:
        final_text = parsed.result.response.strip()
        if not final_text and parsed.result.structured_output is not None:
            final_text = json.dumps(parsed.result.structured_output, ensure_ascii=False)
        if final_text:
            if last_agent_idx >= 0 and not atif_steps[last_agent_idx]["message"]:
                atif_steps[last_agent_idx]["message"] = final_text
            elif last_agent_idx < 0 or str(atif_steps[last_agent_idx]["message"]).strip() != final_text:
                agent_step: dict[str, Any] = {
                    "step_id": len(atif_steps) + 1,
                    "timestamp": _format_iso(cursor),
                    "source": "agent",
                    "message": final_text,
                }
                if resolved_model:
                    agent_step["model_name"] = resolved_model
                atif_steps.append(agent_step)

    # Harbor's Trajectory model enforces steps min_length=1.
    if not atif_steps:
        atif_steps.append(
            {
                "step_id": 1,
                "timestamp": _format_iso(cursor),
                "source": "user",
                "message": sanitized_prompt,
            }
        )

    agent_obj: dict[str, Any] = {
        "name": sanitize(agent_name, extra_secrets=extra_secrets) or "agy",
        "version": sanitize(agent_version or "unknown", extra_secrets=extra_secrets) or "unknown",
    }
    if resolved_model:
        agent_obj["model_name"] = resolved_model

    hatchery_meta: dict[str, Any] = {
        "tool_call_count": parsed.summary.tool_call_count,
        "tool_error_count": parsed.summary.tool_error_count,
        "codegraph_calls": parsed.summary.codegraph_calls,
        "file_read_calls": parsed.summary.file_read_calls,
        "search_calls": parsed.summary.search_calls,
        "peak_turn_input_tokens": parsed.summary.peak_turn_input_tokens,
        "duration_seconds": parsed.summary.duration_seconds,
        "usage": asdict(parsed.summary.usage),
    }
    if job_id:
        hatchery_meta["job_id"] = sanitize(job_id, extra_secrets=extra_secrets)
    if trial_id:
        hatchery_meta["trial_id"] = sanitize(trial_id, extra_secrets=extra_secrets)
    if task_id:
        hatchery_meta["task_id"] = sanitize(task_id, extra_secrets=extra_secrets)
    if parsed.result is not None:
        if parsed.result.status:
            hatchery_meta["status"] = parsed.result.status
        if parsed.result.finished_reason:
            hatchery_meta["finished_reason"] = parsed.result.finished_reason
        if parsed.result.error:
            hatchery_meta["error"] = parsed.result.error
    if parsed.summary.skills_read:
        hatchery_meta["skills_read"] = list(parsed.summary.skills_read)
    if parsed.summary.instructions_read:
        hatchery_meta["instructions_read"] = list(parsed.summary.instructions_read)
    if parsed.summary.failed_commands:
        hatchery_meta["failed_commands"] = [asdict(fc) for fc in parsed.summary.failed_commands]
    if parsed.summary.subagents:
        hatchery_meta["subagents"] = [asdict(s) for s in parsed.summary.subagents]
    if parsed.summary.structured_output is not None:
        hatchery_meta["structured_output"] = parsed.summary.structured_output

    doc: dict[str, Any] = {
        "schema_version": ATIF_SCHEMA_VERSION,
        "session_id": resolved_session,
        "agent": agent_obj,
        "steps": atif_steps,
        "final_metrics": {
            "total_prompt_tokens": parsed.summary.usage.atif_prompt_tokens,
            "total_completion_tokens": parsed.summary.usage.output_tokens,
            "total_cached_tokens": parsed.summary.usage.cache_read_tokens,
            "total_steps": len(atif_steps),
        },
        "extra": {"hatchery": hatchery_meta},
    }
    return enforce_atif_size_limit(doc, MAX_ATIF_BYTES)


def enforce_atif_size_limit(doc: dict[str, Any], max_bytes: int = MAX_ATIF_BYTES) -> dict[str, Any]:
    """Progressively cap step messages and observation contents so JSON stays <= max_bytes."""
    if max_bytes <= 0:
        return doc
    for cap_bytes in (65536, 16384, 4096, 1024, 256):
        raw = json.dumps(doc, ensure_ascii=False).encode("utf-8")
        if len(raw) <= max_bytes:
            return doc
        for step in doc.get("steps", []):
            if isinstance(step.get("message"), str):
                step["message"] = truncate_bytes(step["message"], cap_bytes)
            obs = step.get("observation")
            if isinstance(obs, dict):
                for res in obs.get("results", []):
                    if isinstance(res.get("content"), str):
                        res["content"] = truncate_bytes(res["content"], cap_bytes)
    return doc


def marshal_atif_json(doc: dict[str, Any]) -> str:
    """Serialize an ATIF dictionary as size-bounded formatted JSON."""
    bounded = enforce_atif_size_limit(doc, MAX_ATIF_BYTES)
    formatted = json.dumps(bounded, indent=2, ensure_ascii=False)
    if len(formatted.encode("utf-8")) > MAX_ATIF_BYTES:
        compact = enforce_atif_size_limit(bounded, MAX_ATIF_BYTES // 2)
        return json.dumps(compact, ensure_ascii=False)
    return formatted


def convert_stream_to_atif(
    stdout: str,
    *,
    prompt: str = "",
    model: str = "",
    agent_name: str = "agy",
    agent_version: str = "unknown",
    session_id: str = "",
    start_time: datetime | None = None,
    job_id: str = "",
    trial_id: str = "",
    task_id: str = "",
    extra_secrets: Sequence[str] | None = None,
) -> tuple[ParsedTrajectory, dict[str, Any]]:
    """Parse `agy` stream-json stdout and build its redacted ATIF-v1.6 document."""
    parsed = parse_stream_json(stdout, extra_secrets=extra_secrets)
    atif_doc = build_atif_dict(
        parsed,
        prompt=prompt,
        model=model,
        agent_name=agent_name,
        agent_version=agent_version,
        session_id=session_id,
        start_time=start_time,
        job_id=job_id,
        trial_id=trial_id,
        task_id=task_id,
        extra_secrets=extra_secrets,
    )
    return parsed, atif_doc


def write_atif_file(target_path: Path | str, doc: dict[str, Any]) -> Path:
    """Atomically write an ATIF JSON document to `target_path`."""
    path = Path(target_path)
    path.parent.mkdir(parents=True, exist_ok=True)
    payload = marshal_atif_json(doc)
    tmp_path = path.with_name(f".{path.name}.tmp")
    tmp_path.write_text(payload, encoding="utf-8")
    tmp_path.replace(path)
    return path
