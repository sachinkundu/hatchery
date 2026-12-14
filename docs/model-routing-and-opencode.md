# Multi-Runner Model Routing (`agy` + `opencode`), Melious GLM 5.3 & Hot-Reloaded `models.json`

This document specifies Hatchery's dual-runner model routing architecture (`agy` + `opencode`), native integration with **Melious (`https://api.melious.ai/v1`)** for review and multimodal demo verification stages (`glm-5.3` and `glm-5.3-flash`), and the hot-reloaded `/var/lib/hatchery-config/models.json` control file shared with the Factory Cockpit Admin UI (`cmd/hatchery-ui`, [`docs/factory-cockpit.md`](factory-cockpit.md)).

---

## 1. Problem Statement

1. **Opus & Sonnet credit burn on Google AI Ultra:** Review and verification roles currently default to compiled Go constants in `devflow.go` (`defaultPlanReviewModel = "claude-opus-5-5-high"` fanning out to `plan_reviewer`, `proposal_reviewer`, `design_reviewer`, `spec_tasks_reviewer`, `demo_planner`, and `demo_verifier`; `defaultCodeReviewModel = "claude-sonnet-5-5-high"` fanning out to `code_reviewer` and `bug_reviewer`).
2. **Protocol mismatch between `agy` CLI and Melious:** Every sandbox stage currently invokes `agy -p ... --output-format stream-json --model "$HATCHERY_MODEL"`. `agy` CLI only speaks Google AI Ultra OAuth (`agy models`) or Gemini Developer API BYOK (`gemini-api://`), whereas **Melious (`https://api.melious.ai/v1`)** serves sovereign European OpenAI-compatible (`/v1/chat/completions`, `/v1/responses`) and Anthropic-compatible (`/v1/messages`) endpoints hosting:
   - **`glm-5.3`** — 744B MoE text/coding reasoning flagship (1M context, `low`/`high`/`max` reasoning, function calling, structured output; `€1.00 / €3.00` per 1M tokens, `€0.20` cache hit). Text-only input.
   - **`glm-5.3-flash`** — 320B MoE **natively multimodal** model (`Vision`: `Image` + `Video` + `Text` inputs, 1M context, reasoning, function calling, structured output; `€0.10 / €0.40` per 1M tokens, `€0.02` cache hit) suitable for screenshot inspection in `demo-verify`.
   - Additional vision-capable and coding models on Melious (`kimi-k2.7-code`, `kimi-k2.6`, etc.).
3. **High friction for model changes:** Changing global defaults today requires editing Go constants, updating unit tests, rebuilding binaries, and restarting services. Editing `/etc/hatchery/projects.json` requires restarting `hatchery-linear.service`, `hatchery.service`, and `hatchery-staging.service`, and manual Hatchet triggers for `dev-flow` / `bug-flow` bypass `projects.json` unless `"models"` is pasted into the JSON payload.

---

## 2. Hot-Reloaded Model Routing Config (`internal/models`)

Hatchery introduces a non-secret, operator- and Cockpit-editable JSON routing file at **`/var/lib/hatchery-config/models.json`** (`0644`, overridable via `HATCHERY_MODELS_FILE`; template at `deploy/models.example.json`):

```json
{
  "version": 1,
  "providers": {
    "ultra": {
      "runner": "agy",
      "credential": "agy"
    },
    "melious": {
      "runner": "opencode",
      "npm": "@ai-sdk/openai-compatible",
      "base_url": "https://api.melious.ai/v1",
      "credential": "melious"
    }
  },
  "catalog": {
    "ultra/gemini-4-carbon-high": {
      "label": "Gemini 4 Carbon (High)",
      "input_modalities": ["text", "image"],
      "context_window": 1000000,
      "pricing_usd_per_1m": { "input": 1.25, "output": 10.00, "thinking": 10.00, "cache_read": 0.31 }
    },
    "ultra/gemini-4-neon-high": {
      "label": "Gemini 4 Neon (High)",
      "input_modalities": ["text", "image"],
      "context_window": 1000000,
      "pricing_usd_per_1m": { "input": 0.50, "output": 3.00, "thinking": 3.00, "cache_read": 0.125 }
    },
    "ultra/gemini-4-hydrogen-high": {
      "label": "Gemini 4 Hydrogen (High)",
      "input_modalities": ["text", "image"],
      "context_window": 1000000,
      "pricing_usd_per_1m": { "input": 0.15, "output": 0.60, "thinking": 0.60, "cache_read": 0.0375 }
    },
    "ultra/claude-opus-5-5-high": {
      "label": "Claude Opus 5.5 (High)",
      "input_modalities": ["text", "image"],
      "context_window": 200000,
      "pricing_usd_per_1m": { "input": 15.00, "output": 75.00, "thinking": 75.00, "cache_read": 1.50 }
    },
    "ultra/claude-sonnet-5-5-high": {
      "label": "Claude Sonnet 5.5 (High)",
      "input_modalities": ["text", "image"],
      "context_window": 200000,
      "pricing_usd_per_1m": { "input": 3.00, "output": 15.00, "thinking": 15.00, "cache_read": 0.30 }
    },
    "melious/glm-5.3": {
      "label": "GLM 5.3 (Melious)",
      "input_modalities": ["text"],
      "context_window": 1000000,
      "pricing_usd_per_1m": { "input": 1.08, "output": 3.24, "thinking": 3.24, "cache_read": 0.22 }
    },
    "melious/glm-5.3-flash": {
      "label": "GLM 5.3 Flash (Melious · Vision)",
      "input_modalities": ["text", "image"],
      "context_window": 1000000,
      "pricing_usd_per_1m": { "input": 0.11, "output": 0.43, "thinking": 0.43, "cache_read": 0.02 }
    },
    "melious/kimi-k2.7-code": {
      "label": "Kimi K2.7 Code (Melious · Vision)",
      "input_modalities": ["text", "image"],
      "context_window": 262144,
      "pricing_usd_per_1m": { "input": 1.13, "output": 5.02, "thinking": 5.02, "cache_read": 0.17 }
    },
    "melious/kimi-k2.6": {
      "label": "Kimi K2.6 (Melious · Vision)",
      "input_modalities": ["text", "image"],
      "context_window": 262144,
      "pricing_usd_per_1m": { "input": 1.13, "output": 5.02, "thinking": 5.02, "cache_read": 0.17 }
    }
  },
  "profiles": {
    "melious-reviews": {
      "planner": "ultra/gemini-4-carbon-high",
      "plan_reviewer": "melious/glm-5.3",
      "demo_planner": "melious/glm-5.3",
      "implementer": "ultra/gemini-4-neon-high",
      "code_reviewer": "melious/glm-5.3",
      "bug_reviewer": "melious/glm-5.3",
      "demo_verifier": "melious/glm-5.3-flash",
      "archiver": "ultra/gemini-4-neon-high",
      "ci_fixer": "ultra/gemini-4-neon-high",
      "bug_reproducer": "ultra/gemini-4-neon-high",
      "bug_fixer": "ultra/gemini-4-neon-high",
      "exploratory_tester": "ultra/gemini-4-neon-high",
      "bug_verifier": "ultra/gemini-4-neon-high",
      "compounder": "ultra/gemini-4-neon-high",
      "feedback_triager": "melious/glm-5.3-flash"
    },
    "all-ultra": {
      "planner": "ultra/gemini-4-carbon-high",
      "plan_reviewer": "ultra/claude-opus-5-5-high",
      "demo_planner": "ultra/claude-opus-5-5-high",
      "implementer": "ultra/gemini-4-neon-high",
      "code_reviewer": "ultra/claude-sonnet-5-5-high",
      "bug_reviewer": "ultra/claude-sonnet-5-5-high",
      "demo_verifier": "ultra/claude-opus-5-5-high",
      "archiver": "ultra/gemini-4-neon-high",
      "ci_fixer": "ultra/gemini-4-neon-high",
      "bug_reproducer": "ultra/gemini-4-neon-high",
      "bug_fixer": "ultra/gemini-4-neon-high",
      "exploratory_tester": "ultra/gemini-4-neon-high",
      "bug_verifier": "ultra/gemini-4-neon-high",
      "compounder": "ultra/gemini-4-neon-high",
      "feedback_triager": "ultra/gemini-4-neon-high"
    }
  },
  "envs": {
    "prod": {
      "active_profile": "melious-reviews",
      "role_overrides": {},
      "project_overrides": {}
    },
    "staging": {
      "active_profile": "melious-reviews",
      "role_overrides": {},
      "project_overrides": {}
    }
  }
}
```

### Dynamic Per-Run Resolution Precedence
Every workflow (`dev-flow`, `bug-flow`, `exploratory-flow`, `compound-flow`, `feedback-flow`) hot-reads `HATCHERY_MODELS_FILE` at run start (`intake` / stage dispatch) with **zero service restarts**:

1. Explicit Hatchet run input payload override (`in.Models.<role>` or `in.Model`)
2. `models.json` `envs.<worker_env>.project_overrides[<project>][<role>]`
3. `projects.json` `projects[<project>].models[<role>]`
4. `models.json` `envs.<worker_env>.role_overrides[<role>]`
5. `models.json` `profiles[envs.<worker_env>.active_profile][<role>]`
6. Compiled Go fallback constants (preserving backward compatibility when `models.json` is absent)

Legacy unqualified model IDs (e.g. `"gemini-4-neon-high"`) resolve transparently to the default `ultra` (`agy`) provider. Hardcoded `"models"` blocks are removed from `deploy/dev-flow-input.json` and `deploy/bug-flow-input.json` so manual Hatchet dashboard triggers automatically honor the active `models.json` profile.

### Modality Guardrails & Atomic Persistence
- **Modality validation (`RequiresVision`):** Roles requiring visual image inspection (`demo_verifier`, `feedback_triager`) fail closed during config validation and Cockpit API writes if assigned a model whose `input_modalities` do not include `"image"` (blocking accidental assignment of text-only `melious/glm-5.3` while allowing `melious/glm-5.3-flash`, `melious/kimi-k2.7-code`, or `ultra/gemini-4-carbon-high`).
- **Atomic writes (`SaveAtomic`):** Writes to a temporary sibling file inside `/var/lib/hatchery-config/`, `fsync`s the file, atomically `os.Rename`s over `models.json` (`0644`), and `fsync`s the parent directory. Optimistic concurrency checks `version` (returning `409 Conflict` in `hatchery-ui` on stale updates).
- **Shared pricing source:** `internal/cockpit/cost.go` consumes `catalog[*].pricing_usd_per_1m` directly from `internal/models` so Cockpit run cost rollups stay accurate across Gemini, Claude, and Melious models.

---

## 3. Dual-Runner Sandbox Architecture (`agy` + `opencode`)

```mermaid
flowchart LR
    MC["/var/lib/hatchery-config/models.json\n(RO for workers · RW for hatchery-ui)"] --> WK["hatchery.service / hatchery-staging\n(Resolves provider -> agy or opencode)"]
    WK -->|"ultra/* (CredentialAgy)"| AGY["agy -p ... --output-format stream-json"]
    WK -->|"melious/* (CredentialMelious)"| OC["opencode run --standalone --format json --auto --archived"]
    OC -->|"Direct HTTPS via Firecracker NAT / macOS"| MEL["https://api.melious.ai/v1\n(glm-5.3 / glm-5.3-flash)"]
    AGY --> TR["internal/trajectory\n(Unified Parser + StreamAccumulator)"]
    OC --> TR
    TR --> LF["Harbor ATIF-v1.6 · Langfuse v4 · Cockpit SSE"]
```

### Credentials & Secret Isolation
- **`internal/microvm/protocol.go`:** Add `CredentialMelious = "melious"` alongside `CredentialAgy`, `CredentialForgejo`, and `CredentialGitHub`.
- **Linux Firecracker (`cmd/hatchery-runner/credentials.go`, `deploy/hatchery-runner.service`, `cmd/hatchery-guest/secrets.go`):**
  - Store the Melious API key root-only (`0600`) at `/etc/hatchery/melious-api-key` and optional Exa web search key at `/etc/hatchery/exa-api-key` (may be empty to fall back to keyless Exa MCP search) and expose both via `LoadCredential=` in `deploy/hatchery-runner.service`.
  - Add `MELIOUS_API_KEY` and `EXA_API_KEY` to `allowedSecretKeys` and both runner and guest secret redaction sets (`secretValuesForRedaction`, `redactValuesForGuest`).
  - Inside the guest (`cmd/hatchery-guest/secrets.go`), when `MELIOUS_API_KEY` is present, write an ephemeral `0600` OpenCode config on RAM-only `tmpfs` at `/run/hatchery/home/.config/opencode/opencode.json` configuring the `melious` provider (`@ai-sdk/openai-compatible`, `baseURL: "https://api.melious.ai/v1"`, API key via `{env:MELIOUS_API_KEY}`, model modality metadata including `input: ["text", "image"]` for `glm-5.3-flash`) and `"websearch": {"provider": "exa"}` (automatically using `EXA_API_KEY` when injected, or keyless Exa MCP otherwise, with zero interactive setup prompt), and symlink `/usr/share/hatchery/openspec-skills` into the guest `$HOME` skill directories (`.agents/skills`, `.config/opencode/skills`).
  - Outbound HTTPS to `https://api.melious.ai/v1` works directly through Firecracker's existing TAP/NAT (`deploy/hatchery-net.sh`) with **zero firewall or DNAT changes**.
- **macOS/iOS Worker (`cmd/hatchery-macos/env.go`):**
  - Load `MELIOUS_API_KEY` from macOS Keychain (`service: "hatchery-melious"`, fallback env `HATCHERY_MELIOUS_API_KEY`) and optional `EXA_API_KEY` from macOS Keychain (`service: "hatchery-exa"`, fallback env `HATCHERY_EXA_API_KEY`), redact both from captured logs, ensure `~/.opencode/bin` is on `PATH`, and materialize an ephemeral `$TMPDIR/opencode.json` pointed to by `OPENCODE_CONFIG`.

### 5-Binary Guest Harness & Rootfs Packaging
- **`deploy/build-guest.sh`:** Install the **glibc** `@opencode/cli-linux-x64` (`linux-arm64`) binary into `/usr/bin/opencode` (with optional `HATCHERY_OPENCODE` local override), resolve its dynamic shared-library dependencies via `copy_elf_deps`, verify `/usr/bin/opencode --version` at build time (because `@opencode/cli-linux-x64-musl` dynamically links `/lib/ld-musl-x86_64.so.1`), and include `opencode` in `export_harness` (`/var/lib/hatchery-firecracker/harness`).
- **`internal/rootfs/overlay.go` & `builder.go`:** Include `opencode` in `installHarnessBinaries` alongside `init`, `agy`, `openspec`, and `termshot`, and bump `SchemaVersion` from `hatchery-rootfs-v1` to `hatchery-rootfs-v2` so content-addressed per-project `.ext4` images automatically rebuild with `opencode` present.
- **`evals/docker/Dockerfile.eval-base`:** Install the glibc `@opencode/cli-linux-x64` (`linux-arm64`) binary so Harbor evals can benchmark `melious/*` candidates as well.

### Workflow Command Dispatch & Read-Only Reviewer Guardrails
- **`devflow_agy.go` & `compound.go`:** Select the command builder from the resolved provider's `runner`:
  - `runner == "agy"` → existing `buildAgyCommand` + `CredentialAgy`.
  - `runner == "opencode"` → `buildOpenCodeCommand`: writes the prompt to `$TMPDIR/hatchery-prompt.txt` (appending an explicit JSON output contract matching `spec.JSONSchema` when structured output is required, decoded through shared `internal/jsonrepair` + `unmarshalJSONObjectWithFallback` across `dev-flow`, `bug-flow`, `exploratory-flow`, `feedback-flow`, `compound-flow`, and `epic-launch` so invalid backslash escapes, raw control characters, trailing commas, mismatched closing delimiters such as `)` for `]`, and unescaped inner quotes parse reliably without corrupting surrounding prose or accepting truncated JSON), enforces read-only tool permissions on reviewer steps (`proposal-review`, `design-review`, `specs-tasks-review`, `code-review`, `demo-verify`, `bug-review`) by passing `--agent reviewer` (backed by ordered `{action, resource, effect}` rulesets in `opencode.json`) plus a post-run `git status --porcelain` tracked-file mutation guard, and runs `opencode run --standalone --format json --auto --archived [--agent reviewer] --model "<provider>/<slug>" "$(cat "$prompt_file")"` with `CredentialMelious`.
- **Systemd Unit Isolation:** `hatchery.service` and `hatchery-staging.service` mount `/var/lib/hatchery-config` read-only (`BindReadOnlyPaths=-/var/lib/hatchery-config`, `Environment=HATCHERY_MODELS_FILE=/var/lib/hatchery-config/models.json`), while `hatchery-ui.service` holds `StateDirectory=hatchery-config` (read-write) with zero API keys or Git/Linear credentials.

---

## 4. Unified Trajectory, Langfuse & Live Stream Parsing (`internal/trajectory`)

Both batch `trajectory.Parse` (`internal/trajectory/parser.go`) and the incremental `trajectory.StreamAccumulator` (`internal/trajectory/stream.go`, `SAC-424`) auto-detect `agy` `stream-json` vs `opencode --format json` NDJSON records:
- Normalize `opencode` session metadata, reasoning/text deltas, tool invocations (`read`, `edit`, `write`, `bash`, `glob`, `grep`, `task` subagent calls), skills/instructions accessed, token usage, and final response text into the shared `trajectory.Parsed`, `ATIF-v1.6`, Langfuse v4 OTLP spans (`internal/otel`), and Cockpit `SemanticDelta` events (`FOCUS`, `READ`, `EDIT`, `VERIFY`, `VERDICT`, `STEP_STATE`).
- Apply `trajectory.Sanitize` (extended with `MELIOUS_API_KEY` / `sk-mel-*` and `EXA_API_KEY` / `exaApiKey` patterns) across every field before emitting spans, ATIF files, or Cockpit SSE events.

---

## 5. Factory Cockpit Admin Model Switcher Integration

The Factory Cockpit (`cmd/hatchery-ui`, [`docs/factory-cockpit.md`](factory-cockpit.md)) exposes model routing administration strictly to Tailscale admins listed in `HATCHERY_UI_ADMINS` (`Tailscale-User-Login` header) via `GET /api/v1/models` and `PUT /api/v1/admin/models`, writing `/var/lib/hatchery-config/models.json` atomically for `PROD` and `STAGING` independently while teammates remain strictly read-only.
