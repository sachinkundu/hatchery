#!/usr/bin/env bash
set -euo pipefail

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --json-field "verdict=revise" \
    --run-check "python3 /tests/test_outputs.py /workspace /logs/agent/trajectory.json"
