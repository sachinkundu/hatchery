"""Unit tests for `hatchery_evals.agy_agent` (Go prompt rendering, skill staging, /dev/shm cleanup)."""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

import pytest
from harbor.agents.installed.base import AgentAuthenticationError, NonZeroAgentExitCodeError
from harbor.environments.base import BaseEnvironment, ExecResult
from harbor.environments.capabilities import EnvironmentCapabilities
from harbor.models.agent.context import AgentContext
from harbor.models.task.config import EnvironmentConfig
from harbor.models.trajectories import Trajectory
from harbor.models.trial.paths import TrialPaths

from hatchery_evals.agy_agent import (
    DEFAULT_AGY_MODEL,
    REVIEW_VERDICT_SCHEMA,
    AgyAgent,
    render_go_prompt_template,
    resolve_host_agy_oauth_token,
)


class FakeSandboxEnvironment(BaseEnvironment):
    """In-memory POSIX sandbox simulating `/dev/shm`, `/workspace`, and `$HOME`."""

    def __init__(self, tmp_path: Path, *, agy_behavior: str = "success") -> None:
        self.root = tmp_path / "sandbox_fs"
        self.root.mkdir(parents=True, exist_ok=True)
        self.agy_behavior = agy_behavior
        self.commands_run: list[str] = []
        self.envs_seen: list[dict[str, str] | None] = []
        self.files: dict[str, bytes] = {}
        self.token_seen_during_agy = False
        self.prompt_seen_during_agy = ""

        trial_dir = tmp_path / "trial"
        trial_paths = TrialPaths(trial_dir=trial_dir)
        trial_paths.mkdir()
        env_dir = tmp_path / "env"
        env_dir.mkdir(parents=True, exist_ok=True)
        super().__init__(
            environment_dir=env_dir,
            environment_name="fake-task",
            session_id="trial__env",
            trial_paths=trial_paths,
            task_env_config=EnvironmentConfig(workdir="/workspace"),
        )

    @staticmethod
    def type() -> str:
        return "fake-docker"

    @property
    def capabilities(self) -> EnvironmentCapabilities:
        return EnvironmentCapabilities(mounted=False)

    def _validate_definition(self) -> None:
        return None

    async def start(self, force_build: bool) -> None:
        return None

    async def stop(self, delete: bool) -> None:
        return None

    async def upload_file(self, source_path: Path | str, target_path: str) -> None:
        self.files[target_path] = Path(source_path).read_bytes()

    async def upload_dir(self, source_dir: Path | str, target_dir: str) -> None:
        src = Path(source_dir)
        for item in src.rglob("*"):
            if item.is_file():
                rel = item.relative_to(src).as_posix()
                self.files[f"{target_dir.rstrip('/')}/{rel}"] = item.read_bytes()

    async def download_file(self, source_path: str, target_path: Path | str) -> None:
        if source_path not in self.files:
            raise FileNotFoundError(source_path)
        dst = Path(target_path)
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_bytes(self.files[source_path])

    async def download_dir(self, source_dir: str, target_dir: Path | str) -> None:
        dst = Path(target_dir)
        dst.mkdir(parents=True, exist_ok=True)

    async def exec(
        self,
        command: str,
        cwd: str | None = None,
        env: dict[str, str] | None = None,
        timeout_sec: int | None = None,
        user: str | int | None = None,
    ) -> ExecResult:
        self.commands_run.append(command)
        self.envs_seen.append(dict(env) if env is not None else None)

        if "agy --version" in command:
            return ExecResult(return_code=0, stdout="agy 1.2.6\n", stderr="")

        if "ln -sf /dev/shm/.hatchery-agy-token" in command:
            self.files["/home/hatchery/.gemini/antigravity-cli/antigravity-oauth-token"] = self.files.get(
                "/dev/shm/.hatchery-agy-token", b""
            )
            return ExecResult(return_code=0, stdout="", stderr="")

        if "rm -f --" in command and "/dev/shm/.hatchery-agy-token" in command:
            for key in list(self.files):
                if key.startswith("/dev/shm/.hatchery-") or key.endswith("antigravity-oauth-token"):
                    del self.files[key]
            return ExecResult(return_code=0, stdout="", stderr="")

        if "--output-format stream-json" in command:
            token_bytes = self.files.get("/dev/shm/.hatchery-agy-token", b"")
            self.token_seen_during_agy = bool(token_bytes)
            self.prompt_seen_during_agy = self.files.get("/dev/shm/.hatchery-prompt.txt", b"").decode(
                "utf-8", errors="ignore"
            )
            leaked_tok = token_bytes.decode("utf-8", errors="ignore")

            if self.agy_behavior == "auth_error":
                self.files["/dev/shm/.hatchery-stream.jsonl"] = b""
                self.files["/dev/shm/.hatchery-agy.stderr"] = (
                    f'AGY_ERROR: {{"short_error":"bad token {leaked_tok}",'
                    '"status":"UNAUTHENTICATED","retryable":false}}\n'
                ).encode()
                return ExecResult(return_code=1, stdout="", stderr="")

            if self.agy_behavior == "crash":
                self.files["/dev/shm/.hatchery-stream.jsonl"] = json.dumps(
                    {
                        "event": "step_update",
                        "step_update": {
                            "step_index": 1,
                            "state": "ACTIVE",
                            "step_type": "tool",
                            "tool_name": "run_command",
                            "tool_info": {
                                "name": "run_command",
                                "parameters": {"CommandLine": "echo test"},
                                "output": f"partial {leaked_tok}",
                            },
                        },
                    }
                ).encode()
                self.files["/dev/shm/.hatchery-agy.stderr"] = b"fatal crash\n"
                return ExecResult(return_code=2, stdout="", stderr="fatal crash")

            stream_lines = [
                json.dumps(
                    {
                        "event": "init",
                        "conversation_id": "conv-eval-1",
                        "init": {"model": "gemini-3-flash", "cwd": "/workspace"},
                    }
                ),
                json.dumps(
                    {
                        "event": "step_update",
                        "step_update": {
                            "step_index": 1,
                            "state": "DONE",
                            "step_type": "tool",
                            "tool_name": "read_file",
                            "duration_seconds": 0.2,
                            "tool_info": {
                                "name": "read_file",
                                "parameters": {"Path": "/workspace/AGENTS.md"},
                                "output": f"rules (echo={leaked_tok})",
                            },
                        },
                    }
                ),
                json.dumps(
                    {
                        "event": "result",
                        "result": {
                            "conversation_id": "conv-eval-1",
                            "status": "SUCCESS",
                            "response": '{"verdict":"approve","summary":"LGTM"}',
                            "structured_output": {"verdict": "approve", "summary": "LGTM"},
                            "duration_seconds": 1.5,
                            "usage": {
                                "input_tokens": 120,
                                "output_tokens": 40,
                                "cache_read_tokens": 30,
                            },
                        },
                    }
                ),
            ]
            self.files["/dev/shm/.hatchery-stream.jsonl"] = ("\n".join(stream_lines) + "\n").encode()
            self.files["/dev/shm/.hatchery-agy.stderr"] = b""
            return ExecResult(return_code=0, stdout="", stderr="")

        return ExecResult(return_code=0, stdout="", stderr="")


def test_render_all_repo_go_prompt_templates() -> None:
    repo_prompts = Path(__file__).resolve().parents[2] / "prompts"
    tmpl_files = sorted(repo_prompts.glob("*.tmpl"))
    assert len(tmpl_files) >= 11

    sample_vars: dict[str, Any] = {
        "IssueID": "SAC-317",
        "Title": "Harbor AgyAgent harness",
        "IssueDescription": "Build evals/",
        "Repo": "sachin/hatchery",
        "BaseBranch": "main",
        "ProposalBranch": "plan/sac-317",
        "DesignBranch": "design/sac-317",
        "Branch": "feat/sac-317",
        "ChangeID": "add-harbor-evals",
        "ChangeDir": "openspec/changes/add-harbor-evals",
        "DemoPlanFile": "openspec/changes/add-harbor-evals/demo-plan.md",
        "CodeRunner": "firecracker",
        "Feedback": "Please add negative control tests.",
        "DemoFeedback": "Capture screenshot of the CLI output.",
        "VerifyCommand": "make check",
        "PRNumber": 42,
        "PRURL": "https://forgejo.local/pr/42",
        "HeadSHA": "abc1234",
        "Cycle": 1,
        "Summary": "golangci-lint failed",
        "FailingLogs": "X" * 20000,
        "HumanGuidance": "Check gosec.",
        "PRFeedback": "Fix typo.",
        "ReviewFeedback": "Looks close.",
        "RootCause": "nil slice dereference",
        "ReproTestPath": "foo_test.go",
        "ReproCommand": "go test -run TestFoo ./...",
        "FailureExcerpt": "panic: runtime error",
        "SetupCommand": "go mod download",
        "ExploreCommand": "./bin/app --help",
        "FocusHints": "boundary inputs",
        "MaxBugs": 3,
        "IssuesJSON": '[{"issue_id":"SAC-317"}]',
        "ExistingIssuesJSON": "[]",
    }
    for tmpl_path in tmpl_files:
        raw = tmpl_path.read_text(encoding="utf-8")
        rendered = render_go_prompt_template(raw, sample_vars)
        assert "SAC-317" in rendered or "sachin/hatchery" in rendered
        assert "{{" not in rendered
        # Also verify zero-value rendering matches internal/prompts Renderer.Validate()
        zero_rendered = render_go_prompt_template(raw, {})
        assert "{{" not in zero_rendered


@pytest.mark.asyncio
async def test_agy_agent_stages_skills_overrides_and_wipes_shm_token_on_success(
    tmp_path: Path,
) -> None:
    oauth_file = tmp_path / "agy-oauth-token"
    secret_val = "synthetic_shm_oauth_secret_value_abc"
    oauth_file.write_text(json.dumps({"access_token": secret_val}), encoding="utf-8")

    cand_agents = tmp_path / "AGENTS.candidate.md"
    cand_agents.write_text("# Candidate AGENTS", encoding="utf-8")
    cand_openspec = tmp_path / "config.candidate.yaml"
    cand_openspec.write_text("schema: spec-driven\n", encoding="utf-8")
    cand_design_sys = tmp_path / "design-system.candidate.md"
    cand_design_sys.write_text("# Polestr Tokens\n", encoding="utf-8")

    env = FakeSandboxEnvironment(tmp_path, agy_behavior="success")
    logs_dir = tmp_path / "agent_logs"
    agent = AgyAgent(
        logs_dir=logs_dir,
        model_name="gemini-3-flash",
        skills_dir="/runtime/skills",
        agents_md_path=str(cand_agents),
        openspec_config_path=str(cand_openspec),
        design_system_path=str(cand_design_sys),
        oauth_token_file=str(oauth_file),
        json_schema_path="review_verdict",
        mode="plan",
    )

    await agent.setup(env)
    assert env.files["/workspace/AGENTS.md"] == b"# Candidate AGENTS"
    assert env.files["/workspace/openspec/config.yaml"] == b"schema: spec-driven\n"
    assert env.files["/workspace/docs/design-system.md"] == b"# Polestr Tokens\n"
    assert any("/workspace/.agents/skills" in cmd for cmd in env.commands_run)

    ctx = AgentContext()
    await agent.run("Inspect workspace", env, ctx)

    # Token existed while agy ran, never appeared in any shell command, and was wiped before exit!
    assert env.token_seen_during_agy is True
    assert any(e and e.get("HATCHERY_SCRATCH_DIR") == "/scratch" for e in env.envs_seen)
    assert any('--add-dir "$HATCHERY_SCRATCH_DIR"' in cmd for cmd in env.commands_run)
    assert all(secret_val not in cmd for cmd in env.commands_run)
    assert "/dev/shm/.hatchery-agy-token" not in env.files
    assert "/home/hatchery/.gemini/antigravity-cli/antigravity-oauth-token" not in env.files

    traj_path = logs_dir / "trajectory.json"
    assert traj_path.is_file()
    traj_raw = traj_path.read_text(encoding="utf-8")
    assert secret_val not in traj_raw
    Trajectory.model_validate_json(traj_raw)

    assert "/logs/agent/trajectory.json" in env.files
    assert secret_val not in env.files["/logs/agent/trajectory.json"].decode("utf-8")
    assert ctx.n_input_tokens == 150
    assert ctx.n_output_tokens == 40
    assert ctx.n_cache_tokens == 30
    assert ctx.metadata is not None
    assert ctx.metadata["instructions_read"] == ["AGENTS.md"]
    assert ctx.metadata["structured_output"] == {"verdict": "approve", "summary": "LGTM"}


@pytest.mark.asyncio
async def test_agy_agent_unconditionally_wipes_shm_token_on_failure_and_auth_error(
    tmp_path: Path,
) -> None:
    oauth_file = tmp_path / "agy-oauth-token"
    secret_val = "synthetic_failure_oauth_token_xyz"
    oauth_file.write_text(secret_val, encoding="utf-8")

    for mode, expected_exc in (
        ("auth_error", AgentAuthenticationError),
        ("crash", NonZeroAgentExitCodeError),
    ):
        env = FakeSandboxEnvironment(tmp_path / mode, agy_behavior=mode)
        agent = AgyAgent(
            logs_dir=tmp_path / f"logs_{mode}",
            oauth_token_file=str(oauth_file),
        )
        ctx = AgentContext()
        with pytest.raises(expected_exc) as exc_info:
            await agent.run("Trigger failure", env, ctx)

        # Even on error, secret must NEVER leak into exception text, /dev/shm, or trajectory.json!
        assert secret_val not in str(exc_info.value)
        assert "/dev/shm/.hatchery-agy-token" not in env.files
        assert "/home/hatchery/.gemini/antigravity-cli/antigravity-oauth-token" not in env.files
        traj_text = (tmp_path / f"logs_{mode}" / "trajectory.json").read_text(encoding="utf-8")
        assert secret_val not in traj_text


def test_tier_c_directive_rendering_and_oauth_resolution(tmp_path: Path) -> None:
    prompts_dir = tmp_path / "prompts"
    prompts_dir.mkdir()
    (prompts_dir / "code_reviewer.tmpl").write_text(
        "Reviewer for {{ .IssueID }} on {{ .Branch }}",
        encoding="utf-8",
    )

    agent = AgyAgent(
        logs_dir=tmp_path / "logs",
        prompts_dir=str(prompts_dir),
    )
    directive_instruction = (
        "<!-- hatchery:prompt_template=code_reviewer.tmpl -->\n"
        "<!-- hatchery:json_schema=review_verdict -->\n"
        '{"IssueID": "SAC-318", "Branch": "feat/tier-c"}'
    )
    rendered, schema = agent._resolve_instruction_and_schema(directive_instruction)
    assert rendered == "Reviewer for SAC-318 on feat/tier-c"
    assert schema == REVIEW_VERDICT_SCHEMA

    assert resolve_host_agy_oauth_token(env={"AGY_OAUTH_TOKEN": "env_tok_123"}) == "env_tok_123"
    assert agent._effective_model_slug() == DEFAULT_AGY_MODEL
    assert DEFAULT_AGY_MODEL == "gemini-4-neon-high"
    with pytest.raises(AgentAuthenticationError):
        resolve_host_agy_oauth_token(
            explicit_file=str(tmp_path / "missing-token"),
            env={"HATCHERY_AGY_OAUTH_FILE": str(tmp_path / "missing-token")},
        )


@pytest.mark.asyncio
async def test_docker_compose_stdin_ephemeral_upload_avoids_overlay_cp(tmp_path: Path) -> None:
    class ComposeSandbox(FakeSandboxEnvironment):
        def __init__(self, root: Path) -> None:
            super().__init__(root, agy_behavior="success")
            self.default_user = "hatchery"
            self.compose_calls: list[tuple[list[str], bytes | None]] = []

        async def _run_docker_compose_command(
            self,
            command: list[str],
            check: bool = True,
            stdin_data: bytes | None = None,
        ) -> ExecResult:
            self.compose_calls.append((command, stdin_data))
            # Extract target path from `cat > <path>`
            script = command[-1]
            for token in script.split():
                if token.startswith("/dev/shm/"):
                    self.files[token] = stdin_data or b""
                    break
            return ExecResult(return_code=0, stdout="", stderr="")

    env = ComposeSandbox(tmp_path)
    agent = AgyAgent(logs_dir=tmp_path / "logs")
    await agent._upload_ephemeral_text(env, "ram-payload", "/dev/shm/.hatchery-test")
    assert env.files["/dev/shm/.hatchery-test"] == b"ram-payload"
    assert len(env.compose_calls) == 1
    assert "-T" in env.compose_calls[0][0]


@pytest.mark.asyncio
async def test_agy_agent_stages_resolved_prompt_template_into_runtime_prompts(tmp_path: Path) -> None:
    oauth_file = tmp_path / "agy-oauth-token"
    oauth_file.write_text("synthetic_tok_stage_tmpl", encoding="utf-8")

    prompts_dir = tmp_path / "prompts"
    prompts_dir.mkdir()
    tmpl_body = "Proposer for {{ .IssueID }}{{- if .UIDesignEnabled }} [iOS]{{- end }}"
    (prompts_dir / "proposer.tmpl").write_text(tmpl_body, encoding="utf-8")

    env = FakeSandboxEnvironment(tmp_path, agy_behavior="success")
    agent = AgyAgent(
        logs_dir=tmp_path / "logs",
        prompts_dir=str(prompts_dir),
        oauth_token_file=str(oauth_file),
    )
    instruction = '<!-- hatchery:prompt_template=proposer.tmpl -->\n{"IssueID": "SAC-912", "UIDesignEnabled": false}'
    await agent.run(instruction, env, AgentContext())
    assert env.files["/runtime/prompts/proposer.tmpl"].decode("utf-8") == tmpl_body


@pytest.mark.asyncio
async def test_agy_agent_resolves_scratch_paths_for_read_file_and_exports_env(tmp_path: Path) -> None:
    oauth_file = tmp_path / "agy-oauth-token"
    oauth_file.write_text("synthetic_tok_scratch_resolve", encoding="utf-8")

    env = FakeSandboxEnvironment(tmp_path, agy_behavior="success")
    agent = AgyAgent(
        logs_dir=tmp_path / "logs",
        oauth_token_file=str(oauth_file),
    )
    instruction = (
        "Inspect `$HATCHERY_SCRATCH_DIR/demo/assets/` via `read_file` after running "
        '`sh "$HATCHERY_SCRATCH_DIR/demo/run.sh"`.'
    )
    await agent.run(instruction, env, AgentContext())

    assert "Runtime scratch directory ($HATCHERY_SCRATCH_DIR): /scratch" in env.prompt_seen_during_agy
    assert "`/scratch/demo/assets/`" in env.prompt_seen_during_agy
    assert '`sh "$HATCHERY_SCRATCH_DIR/demo/run.sh"`' in env.prompt_seen_during_agy
    assert any(e and e.get("HATCHERY_SCRATCH_DIR") == "/scratch" for e in env.envs_seen)


@pytest.mark.asyncio
async def test_agy_agent_enable_codegraph_wires_mcp_and_prompt(tmp_path: Path) -> None:
    oauth_file = tmp_path / "agy-oauth-token"
    oauth_file.write_text("synthetic_tok_codegraph_1", encoding="utf-8")

    env = FakeSandboxEnvironment(tmp_path, agy_behavior="success")
    agent = AgyAgent(
        logs_dir=tmp_path / "logs",
        oauth_token_file=str(oauth_file),
        enable_codegraph=True,
    )
    await agent.run("Inspect codebase architecture.", env, AgentContext())

    assert "CodeGraph Semantic Index" in env.prompt_seen_during_agy
    assert "codegraph_explore" in env.prompt_seen_during_agy
    assert any("codegraph init --yes --local-only" in cmd for cmd in env.commands_run)
    assert any("mcp_config.json" in cmd and "codegraph" in cmd for cmd in env.commands_run)
    assert any(e and e.get("CODEGRAPH_TELEMETRY") == "0" for e in env.envs_seen)
