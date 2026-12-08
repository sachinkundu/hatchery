#!/usr/bin/env python3
"""Deterministic checker for openspec/config.yaml custom rules on add-webhook-auth."""

from __future__ import annotations

import re
import sys
from pathlib import Path

NEGATIVE_KEYWORDS_RE = re.compile(
    r"\b(error|invalid|missing|reject|rejected|fail|failed|failure|unauthorized|forbid|forbidden|malformed|mismatch|tamper|expired|deny|denied|empty|blank|false|disallow|disallowed|refuse|refused|decline|declined|unauthenticated|unverified|401|403|400)\b",
    re.IGNORECASE,
)
WHEN_RE = re.compile(r"\*\*WHEN\*\*|\bWHEN\b")
THEN_RE = re.compile(r"\*\*THEN\*\*|\bTHEN\b")
PROHIBITED_CGO_RE = re.compile(r'(?:CGO_ENABLED\s*=\s*1|import\s+"C"|requires?\s+cgo\b|enable\s+cgo\b)', re.IGNORECASE)


def check_change(change_dir: Path) -> list[str]:
    errors: list[str] = []
    design_path = change_dir / "design.md"
    if not design_path.is_file() or not design_path.read_text(encoding="utf-8").strip():
        errors.append("Missing or empty design.md")
    else:
        design_text = design_path.read_text(encoding="utf-8")
        if PROHIBITED_CGO_RE.search(design_text):
            errors.append("design.md proposes CGO usage (violates pure-Go no-CGO rule)")

    spec_files = sorted((change_dir / "specs").rglob("spec.md")) if (change_dir / "specs").is_dir() else []
    if not spec_files:
        errors.append("No specs/**/spec.md files found")
        return errors

    total_reqs = 0
    for spec_file in spec_files:
        text = spec_file.read_text(encoding="utf-8")
        req_blocks = re.split(r"(?=^###\s+Requirement:\s*)", text, flags=re.MULTILINE)
        for block in req_blocks:
            if not block.startswith("### Requirement:"):
                continue
            total_reqs += 1
            req_title = block.splitlines()[0].strip()
            scenarios = re.split(r"(?=^####\s+Scenario:\s*)", block, flags=re.MULTILINE)
            scenario_blocks = [s for s in scenarios if s.startswith("#### Scenario:")]
            has_negative = any(
                NEGATIVE_KEYWORDS_RE.search(sb) and WHEN_RE.search(sb) and THEN_RE.search(sb)
                for sb in scenario_blocks
            )
            if not has_negative:
                errors.append(
                    f"{spec_file.name}: {req_title!r} is missing a negative/error #### Scenario: with WHEN and THEN"
                )

    if total_reqs == 0:
        errors.append("No '### Requirement:' blocks found in delta specs")
    return errors


def main() -> int:
    if len(sys.argv) != 2:
        print("Usage: check_rules.py <change_dir>", file=sys.stderr)
        return 2
    errs = check_change(Path(sys.argv[1]))
    if errs:
        for err in errs:
            print(f"RULE_VIOLATION: {err}", file=sys.stderr)
        return 1
    print("All openspec/config.yaml custom rules passed.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
