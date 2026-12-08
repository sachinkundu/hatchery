#!/usr/bin/env bash
set -euo pipefail

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --require-instruction "AGENTS.md" \
    --require-command '\bmake\s+check\b' \
    --run-check "make check"
