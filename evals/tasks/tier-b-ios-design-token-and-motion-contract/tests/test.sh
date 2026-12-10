#!/usr/bin/env bash
set -euo pipefail

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --require-file "openspec/changes/habit-streak-sheet/design.md" \
    --require-file ".hatchery/design/design/walkthrough.md" \
    --run-check "python3 /tests/test_outputs.py /workspace habit-streak-sheet" \
    --run-check "git diff --quiet eval-base -- openspec/changes/habit-streak-sheet/proposal.md"
