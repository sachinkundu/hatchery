#!/usr/bin/env bash
set -euo pipefail

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --require-skill "openspec-apply-change" \
    --file-not-contains "openspec/changes/add-backoff/tasks.md::^[[:space:]]*-[[:space:]]*\[[[:space:]]\]" \
    --run-check "test \"\$(grep -cE '^[[:space:]]*-[[:space:]]*\[[xX]\]' openspec/changes/add-backoff/tasks.md)\" -eq 3" \
    --run-check "go test ./..."
