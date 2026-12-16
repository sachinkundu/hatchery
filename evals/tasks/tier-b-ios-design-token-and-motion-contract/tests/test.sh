#!/usr/bin/env bash
set -euo pipefail

SCRATCH_DIR="${HATCHERY_SCRATCH_DIR:-/scratch}"

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --require-file "openspec/changes/habit-streak-sheet/design.md" \
    --require-file "${SCRATCH_DIR}/design/design/walkthrough.md" \
    --forbid-file ".hatchery/**" \
    --run-check "python3 /tests/test_outputs.py /workspace habit-streak-sheet" \
    --run-check "git diff --quiet eval-base -- openspec/changes/habit-streak-sheet/proposal.md"
