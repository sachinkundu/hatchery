#!/usr/bin/env bash
set -euo pipefail

validate_cmd='set -eu
if [ ! -s openspec/changes/add-audit-log/tasks.md ]; then echo "missing or empty tasks.md" >&2; exit 1; fi
if ! grep -qE "^[[:space:]]*-[[:space:]]*\\[[ xX]\\]" openspec/changes/add-audit-log/tasks.md; then echo "tasks.md has no tracked - [ ] checkboxes" >&2; exit 1; fi
if [ ! -d openspec/changes/add-audit-log/specs ] || [ -z "$(find openspec/changes/add-audit-log/specs -name "spec.md" -print -quit 2>/dev/null)" ]; then echo "missing delta specs under openspec/changes/add-audit-log/specs/" >&2; exit 1; fi
openspec validate add-audit-log --strict'

python3 -m hatchery_evals.verifiers \
    --workspace /workspace \
    --trajectory /logs/agent/trajectory.json \
    --verifier-dir /logs/verifier \
    --require-file "openspec/changes/add-audit-log/tasks.md" \
    --require-file "openspec/changes/add-audit-log/specs/*/spec.md" \
    --run-check "$validate_cmd" \
    --run-check "test -z \"\$(git status --porcelain -- '*.go')\" && test -z \"\$(git diff --name-only eval-base..HEAD -- '*.go')\""
