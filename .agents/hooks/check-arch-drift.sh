#!/usr/bin/env bash
set -euo pipefail

# Antigravity Stop hook: prevent architecture docs and Excalidraw diagram drift.
# Reads the Stop hook JSON payload from stdin and writes JSON to stdout.

payload="$(cat)"

python3 - "$payload" <<'PY'
import json
import os
import subprocess
import sys

try:
    data = json.loads(sys.argv[1] or "{}")
except json.JSONDecodeError:
    print("{}")
    sys.exit(0)

# Never loop if we already asked the agent to continue this turn, or on abnormal stop.
if data.get("continuationActive") or data.get("terminationReason") not in ("NO_TOOL_CALL", None, ""):
    print("{}")
    sys.exit(0)

cwd = data.get("cwd") or os.getcwd()
if not os.path.isdir(os.path.join(cwd, ".git")):
    print("{}")
    sys.exit(0)

def git_lines(*args):
    res = subprocess.run(
        ["git", "-C", cwd, *args],
        capture_output=True,
        text=True,
        check=False,
    )
    if res.returncode != 0:
        return []
    return [line.strip() for line in res.stdout.splitlines() if line.strip()]

# Collect modified/untracked files in working tree, or the latest commit if tree is clean.
changed = set()
changed.update(git_lines("diff", "--name-only"))
changed.update(git_lines("diff", "--cached", "--name-only"))
changed.update(git_lines("ls-files", "--others", "--exclude-standard"))

if not changed:
    # Tree is clean; inspect the most recent commit only if it was authored in the last 30 minutes.
    age = git_lines("log", "-1", "--format=%ct")
    if age:
        import time
        try:
            if time.time() - int(age[0]) <= 1800:
                changed.update(git_lines("diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"))
        except ValueError:
            pass

if not changed:
    print("{}")
    sys.exit(0)

arch_code_prefixes = ("cmd/", "internal/", "deploy/", ".forgejo/")
arch_code_files = {"main.go", "devflow.go", "sandbox.go", "Makefile"}
arch_doc_files = {"architecture.md", "docs/hatchery-architecture.png", "docs/dev-flow.md", "README.md", "AGENTS.md"}

code_touched = sorted(
    f for f in changed
    if (f in arch_code_files or f.startswith(arch_code_prefixes)) and not f.endswith("_test.go")
)
docs_touched = sorted(f for f in changed if f in arch_doc_files)

if code_touched and "architecture.md" not in docs_touched:
    sample = ", ".join(code_touched[:5])
    if len(code_touched) > 5:
        sample += f" (+{len(code_touched) - 5} more)"
    reason = (
        f"Architecture drift check: structural files changed ({sample}) without updating "
        "architecture.md / docs/hatchery-architecture.png (Excalidraw snapshot 'hatchery-architecture'). "
        "Review whether architecture.md, README.md, AGENTS.md, docs/dev-flow.md, or the Excalidraw "
        "diagram need updating before finishing; if no architectural change occurred, confirm and conclude."
    )
    print(json.dumps({"decision": "continue", "reason": reason}))
else:
    print("{}")
PY
