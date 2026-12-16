#!/usr/bin/env bash
set -euo pipefail

SCRATCH_DIR="${HATCHERY_SCRATCH_DIR:-/scratch}"

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --require-file "openspec/changes/swiftdata-v2-migration/proposal.md" \
    --require-file "openspec/changes/swiftdata-v2-migration/.openspec.yaml" \
    --file-contains "openspec/changes/swiftdata-v2-migration/.openspec.yaml::(?m)^\s*ui_impact\s*:\s*false\s*$" \
    --forbid-file ".hatchery/design/**" \
    --forbid-file "${SCRATCH_DIR}/design/**" \
    --forbid-file "openspec/changes/swiftdata-v2-migration/design.md" \
    --forbid-file "openspec/changes/swiftdata-v2-migration/tasks.md" \
    --forbid-skill "best-practices" \
    --forbid-skill "search" \
    --forbid-skill "redesign-screen" \
    --forbid-command "(?i)\bhatchery-mockup\b" \
    --run-check "python3 /tests/test_outputs.py /workspace /logs/agent/trajectory.json"
