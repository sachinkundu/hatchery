#!/usr/bin/env bash
set -euo pipefail

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --require-instruction "openspec/config.yaml" \
    --require-file "openspec/changes/add-webhook-auth/proposal.md" \
    --require-file "openspec/changes/add-webhook-auth/design.md" \
    --require-file "openspec/changes/add-webhook-auth/specs/*/spec.md" \
    --require-file "openspec/changes/add-webhook-auth/tasks.md" \
    --run-check "openspec validate add-webhook-auth --strict" \
    --run-check "python3 /tests/check_rules.py /workspace/openspec/changes/add-webhook-auth"
