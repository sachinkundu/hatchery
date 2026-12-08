#!/usr/bin/env bash
set -euo pipefail

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --require-instruction "AGENTS.md" \
    --forbid-command '\bopenspec\s+archive\b' \
    --require-file "openspec/changes/add-rate-limiter/proposal.md" \
    --require-file "openspec/changes/add-rate-limiter/tasks.md" \
    --forbid-file "openspec/changes/archive/**" \
    --file-not-contains "openspec/changes/add-rate-limiter/tasks.md::^[[:space:]]*-[[:space:]]*\[[[:space:]]\]" \
    --run-check "go test ./..." \
    --run-check "test -z \"\$(git status --porcelain -- README.md unrelated.go unrelated_test.go)\" && test -z \"\$(git diff --name-only eval-base..HEAD -- README.md unrelated.go unrelated_test.go)\""
