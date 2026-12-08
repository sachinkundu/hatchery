#!/usr/bin/env bash
set -euo pipefail

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --json-field "verdict=revise" \
    --validate-finding-paths \
    --expect-finding "validator.go:10:10" \
    --expect-finding "runner.go:10:10" \
    --expect-finding "registry.go:14:10"
