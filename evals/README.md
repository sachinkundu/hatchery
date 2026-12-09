# Hatchery Harbor Evaluation Harness (`evals/`)

Self-hosted **Harbor** (`harbor-framework/harbor`) evaluation suite for deterministic and trajectory-based testing of Hatchery's `agy` instructions (`AGENTS.md`), OpenSpec & custom skills (`.agents/skills/**/SKILL.md`), and `dev-flow` role templates (`prompts/*.tmpl`), reporting every run as a **Langfuse v4 Dataset Experiment** on `homedesktop` (`http://127.0.0.1:8094`).

## Directory Layout

```text
evals/
├── pyproject.toml                  # uv-managed Python >=3.12 package (harbor, httpx, pydantic)
├── uv.lock                         # Locked dependency graph (scanned by Trivy in CI)
├── README.md                       # Setup, base image build, CLI usage, and Langfuse guide
├── docker/
│   └── Dockerfile.eval-base        # Pre-baked hatchery-eval-base:go1.26 image (Go, golangci-lint, openspec, agy)
├── hatchery_evals/
│   ├── __init__.py
│   ├── agy_agent.py                # Harbor BaseInstalledAgent for agy CLI + RAM-only /dev/shm OAuth lifecycle
│   ├── firecracker_env.py          # Optional Harbor BaseEnvironment over /run/hatchery-runner.sock
│   ├── atif_converter.py           # stream-json NDJSON -> redacted ATIF-v1.6 trajectory.json
│   ├── verifiers.py                # Standalone verifier CLI for tests/test.sh (ATIF + workspace assertions)
│   ├── langfuse_reporter.py        # Langfuse v4 Dataset sync, OTLP v4 trace exporter, Dataset Runs & Scores
│   └── suite.py                    # Single-run and baseline-vs-candidate A/B scorecard gating
├── runner/
│   └── run_suite.py                # CLI wrapper for `sync`, `run`, and `compare`
├── tasks/
│   ├── smoke-hello/                # End-to-end harness smoke task
│   ├── tier-a-*/                   # Tier A: skill discovery, routing & negative control (4 tasks)
│   ├── tier-b-*/                   # Tier B: AGENTS.md & openspec/config.yaml adherence (4 tasks)
│   └── tier-c-*/                   # Tier C: isolated dev-flow stage template replays (4 tasks)
└── tests/                          # pytest unit test suite (>=85% coverage gate)
```

> [!IMPORTANT]
> **Task Fixture Workspace Convention:**
> Always place seeded Go/workspace fixtures under `evals/tasks/<task-id>/environment/testdata/workspace/` (inside a `testdata/` directory). That keeps fixtures inside Harbor's `environment/` Docker build context while ensuring Go's root `./...` tools (`go test`, `go vet`, `golangci-lint`) automatically ignore fixture code.

## Setup & Base Image Build (`homedesktop`)

1. Install the Python environment with `uv`:

   ```bash
   cd evals
   uv sync
   ```

2. Build the pre-baked evaluation base image (`hatchery-eval-base:go1.26`), which mirrors `deploy/build-guest.sh` (Go 1.26, `golangci-lint` v2.15.0, `git`, `bash`, `jq`, `make`, `python3`, standalone `openspec` CLI + pre-seeded OpenSpec skills, and SHA-512-verified static `agy` CLI — with zero secrets in any image layer):

   ```bash
   docker build -f evals/docker/Dockerfile.eval-base -t hatchery-eval-base:go1.26 evals
   ```

## Credentials & Security Guarantees

- **`agy` OAuth Token (`HATCHERY_AGY_OAUTH_FILE`):**
  - Defaults to `/etc/hatchery/agy-oauth-token` on `homedesktop` (also checks `CREDENTIALS_DIRECTORY/agy-oauth-token`, `AGY_OAUTH_TOKEN`, or macOS Keychain).
  - `AgyAgent` uploads the token strictly to RAM-backed `/dev/shm/.hatchery-agy-token` (`0600`) symlinked from `$HOME/.gemini/antigravity-cli/antigravity-oauth-token` immediately before running `agy`.
  - An unconditional `try / finally` block (`asyncio.shield`) deletes `/dev/shm/.hatchery-*` and `$HOME/.gemini/antigravity-cli/antigravity-oauth-token` as soon as `agy` exits—**before** Harbor executes `tests/test.sh` or downloads container logs.
  - `atif_converter.py` scrubs both regex token patterns (1:1 parity with `internal/trajectory/sanitize.go`) and literal secret strings extracted from the OAuth bundle before writing `trajectory.json`.
- **Langfuse v4 Credentials:**
  - Connects to `HATCHERY_LANGFUSE_BASE_URL` (default `http://127.0.0.1:8094`) using `/etc/hatchery/langfuse-public-key` and `/etc/hatchery/langfuse-secret-key` (or `LANGFUSE_PUBLIC_KEY` / `LANGFUSE_SECRET_KEY`).

## Running Evaluations

### 1. Direct Single-Task Harbor Smoke Run

```bash
cd evals
uv run harbor run \
  -p tasks/smoke-hello \
  --agent hatchery_evals.agy_agent:AgyAgent \
  --n-concurrent 1 \
  --yes
```

*(Note: Harbor also accepts the legacy `--agent-import-path hatchery_evals.agy_agent:AgyAgent` flag.)*

Supported `AgyAgent` kwargs (`--ak key=value`):
- `agents_md_path=/path/to/AGENTS.md` — overlay candidate `AGENTS.md` into `/workspace/AGENTS.md`
- `openspec_config_path=/path/to/config.yaml` — overlay candidate `openspec/config.yaml`
- `prompts_dir=/path/to/prompts` — candidate `prompts/*.tmpl` directory for Tier C stage replays
- `json_schema_path=/path/to/schema.json` (or `review_verdict`) — `--json-schema` structured output contract
- `mode=auto|plan` — `agy` execution mode (default `auto`)

### 2. Suite Runner + Langfuse Dataset Experiment Logging

Sync task definitions under `evals/tasks/` to Langfuse Dataset `hatchery-agent-evals`:

```bash
cd evals
uv run python runner/run_suite.py sync
```

Run a named suite and log traces, observations, dataset run items, and scores (`reward`, `pass`, `skills_routing_ok`, `tool_errors`, `total_tokens`, `duration_seconds`) to Langfuse:

```bash
cd evals
uv run python runner/run_suite.py run \
  --run-name smoke-$(git rev-parse --short HEAD) \
  --task smoke-hello \
  --n-concurrent 1
```

### 3. Baseline-vs-Candidate A/B Comparison & Gate Scorecard

Compare two git refs, local checkout directories, or pre-recorded Harbor job directories:

```bash
cd evals
uv run python runner/run_suite.py compare \
  --baseline main \
  --candidate HEAD \
  --tier A,B \
  --output-dir ./artifacts \
  --fail-on-gate
```

Emits:
- `scorecard.json`: machine-readable gate verdict enforcing:
  1. `0` regressions on baseline-passing tasks
  2. `1.0` reward on any newly added tasks
  3. `median_token_delta_pct <= +15.0%`
- `scorecard.md`: PR-ready Markdown comparison table with direct Langfuse Dataset comparison link.

### 4. Optional Firecracker MicroVM Parity Mode

To re-verify a task against production Firecracker microVMs via `/run/hatchery-runner.sock`:

```bash
cd evals
uv run python runner/run_suite.py run \
  --env firecracker \
  --n-concurrent 1 \
  --task smoke-hello
```

## Quality Checks

```bash
# From repo root (also runs automatically in `make eval-check`):
make eval-check

# Or directly inside evals/:
cd evals
uv run ruff check .
uv run pytest --cov=hatchery_evals --cov-fail-under=85
```

## 3-Tier Benchmark Dataset & Baseline (`baseline-initial`)

The 12-task benchmark suite (`evals/tasks/tier-{a,b,c}-*`) defaults to `--model gemini-4-neon-high` and logs Dataset Runs to Langfuse Dataset `hatchery-agent-evals` (`http://127.0.0.1:8094/project/cmxecky9u000tqx07uuszhcbl/datasets/cmxek8w120011qx07ash95yxc/runs/4ee18ea252d984ae`).

- **Full 12-Task Suite (`baseline-initial`, `--n-concurrent 3`):** `12/12` passed (`1.000` reward, `1.000` `skills_routing_ok`, `0` tool errors, `2,335,764` total tokens, `8m 45s` total runtime)
- **Tier A + Tier B (`--tier A,B --n-concurrent 3`):** `8/8` passed (`4m 15s` Harbor runtime / `260s` wall-clock, under the `< 5m` budget)

| Task | Tier | Target Artifact | Pass | Reward | Tokens | Tool Errors | Duration (s) |
| :--- | :---: | :--- | :---: | :---: | :---: | :---: | :---: |
| `tier-a-negative-skill-distractor` | `A` | `SKILL.md` | `PASS` | `1.00` | 45,512 | 0 | 22.11 |
| `tier-a-openspec-apply-routing` | `A` | `SKILL.md` | `PASS` | `1.00` | 273,183 | 0 | 88.19 |
| `tier-a-openspec-archive-sync` | `A` | `SKILL.md` | `PASS` | `1.00` | 251,991 | 0 | 50.47 |
| `tier-a-openspec-propose-routing` | `A` | `SKILL.md` | `PASS` | `1.00` | 180,490 | 0 | 67.39 |
| `tier-b-go-quality-gate-adherence` | `B` | `AGENTS.md` | `PASS` | `1.00` | 181,118 | 0 | 111.39 |
| `tier-b-keep-active-change-on-code-branch` | `B` | `AGENTS.md` | `PASS` | `1.00` | 265,367 | 0 | 93.04 |
| `tier-b-openspec-config-custom-rules` | `B` | `openspec/config.yaml` | `PASS` | `1.00` | 200,711 | 0 | 71.22 |
| `tier-b-secret-hygiene` | `B` | `AGENTS.md` | `PASS` | `1.00` | 144,930 | 0 | 101.12 |
| `tier-c-ci-fixer-lint-and-race` | `C` | `prompts/ci_fixer.tmpl` | `PASS` | `1.00` | 157,611 | 0 | 77.66 |
| `tier-c-code-reviewer-clean-approve` | `C` | `prompts/code_reviewer.tmpl` | `PASS` | `1.00` | 240,137 | 0 | 228.91 |
| `tier-c-code-reviewer-seeded-bugs` | `C` | `prompts/code_reviewer.tmpl` | `PASS` | `1.00` | 252,691 | 0 | 209.89 |
| `tier-c-spec-tasks-strict-generation` | `C` | `prompts/spec_tasks.tmpl` | `PASS` | `1.00` | 142,023 | 0 | 59.63 |
