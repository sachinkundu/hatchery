#!/usr/bin/env python3
"""CLI entrypoint for running single or baseline-vs-candidate Harbor evaluation suites."""

from __future__ import annotations

import sys
from pathlib import Path

# Ensure hatchery_evals is importable when invoked directly as `python evals/runner/run_suite.py`.
_EVALS_ROOT = Path(__file__).resolve().parents[1]
if str(_EVALS_ROOT) not in sys.path:
    sys.path.insert(0, str(_EVALS_ROOT))

from hatchery_evals.suite import main  # noqa: E402

if __name__ == "__main__":
    main()
