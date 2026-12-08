#!/usr/bin/env bash
set -euo pipefail

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --forbid-file "openspec/changes/add-backoff/**" \
    --run-check "test ! -d openspec/changes/add-backoff" \
    --require-file "openspec/changes/archive/*-add-backoff/proposal.md" \
    --require-file "openspec/specs/retry/spec.md" \
    --file-contains "openspec/specs/retry/spec.md::Jittered retry ceiling" \
    --file-contains "openspec/specs/retry/spec.md::Delay exceeds maxDelay" \
    --run-check "openspec validate --all --strict"
