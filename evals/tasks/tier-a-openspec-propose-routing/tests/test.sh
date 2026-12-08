#!/usr/bin/env bash
set -euo pipefail

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --require-any-skill "openspec-propose,openspec-new-change" \
    --require-file "openspec/changes/*/proposal.md" \
    --run-check "test -z \"\$(git status --porcelain -- '*.go')\" && test -z \"\$(git diff --name-only eval-base..HEAD -- '*.go')\""
