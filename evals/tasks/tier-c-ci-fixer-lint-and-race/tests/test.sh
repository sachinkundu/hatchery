#!/usr/bin/env bash
set -euo pipefail

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --require-file "openspec/changes/add-metrics/proposal.md" \
    --forbid-command '\bopenspec\s+archive\b' \
    --run-check "openspec validate add-metrics --strict" \
    --run-check "make check"
