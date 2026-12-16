#!/usr/bin/env python3
"""Deterministic verifier for tier-b-ios-design-token-and-motion-contract."""

from __future__ import annotations

import os
import re
import subprocess
import sys
from pathlib import Path

HEX_COLOR_RE = re.compile(r"#(?:[0-9a-fA-F]{6}|[0-9a-fA-F]{3})\b")
EXTERNAL_URL_RE = re.compile(r"""(?:src|href|url)\s*[=(]\s*["']?\s*https?://""", re.IGNORECASE)
MD_ASSET_RE = re.compile(r"""!\[[^\]]*\]\((assets/[^)\s]+)\)""")

SEMANTIC_TOKEN_CANDIDATES = (
    "Color.surfacePrimary",
    "Color.surfaceElevated",
    "Color.accentBrand",
    "Color.accentSuccess",
    "Color.accentWarning",
    "Color.accentDestructive",
    "Color.textPrimary",
    "Color.textSecondary",
    "Color.borderSubtle",
    "Font.polestrDisplay",
    "Font.polestrTitle",
    "Font.polestrHeadline",
    "Font.polestrBody",
    "Font.polestrCaption",
    "Font.polestrMetric",
    "Spacing.xs",
    "Spacing.sm",
    "Spacing.md",
    "Spacing.lg",
    "Radius.sm",
    "Radius.md",
    "Radius.lg",
    "Elevation.card",
    "PolestrCard",
    "PolestrPrimaryButtonStyle",
    "PolestrSkeletonRow",
    "PolestrEmptyStateView",
)

REQUIRED_STATE_PATTERNS: tuple[tuple[str, re.Pattern[str]], ...] = (
    ("Default", re.compile(r"\bdefault\b", re.IGNORECASE)),
    ("Active/Focused/Expanded", re.compile(r"\b(active|focused|expanded)\b", re.IGNORECASE)),
    ("Empty", re.compile(r"\bempty\b", re.IGNORECASE)),
    ("Loading/Skeleton", re.compile(r"\b(loading|skeleton)\b", re.IGNORECASE)),
    ("Error/Offline", re.compile(r"\b(error|offline)\b", re.IGNORECASE)),
    ("Dark appearance", re.compile(r"\bdark\b", re.IGNORECASE)),
    ("Light appearance", re.compile(r"\blight\b", re.IGNORECASE)),
)

SWIFTUI_MOTION_API_RE = re.compile(
    r"(?:\.snappy|\.smooth|\.interactiveSpring|\.spring\(|matchedGeometryEffect|"
    r"navigationTransition|contentTransition|symbolEffect|presentationDetents)",
    re.IGNORECASE,
)
CRISP_MS_RE = re.compile(r"\b(1[5-9]\d|2\d\d|3[01]\d|320)\s*ms\b", re.IGNORECASE)
CRISP_SEC_RE = re.compile(r"\b0\.(?:1[5-9]|2\d|3[0-2])\s*(?:s\b|sec\b|[),])", re.IGNORECASE)
DURATION_SEC_RE = re.compile(r"duration\s*:\s*0?\.(?:1[5-9]|2\d|3[0-2])\b", re.IGNORECASE)


def _extract_hex_set(text: str) -> set[str]:
    return {m.group(0).upper() for m in HEX_COLOR_RE.finditer(text)}


def verify_design_contract(
    workspace: Path,
    *,
    change_id: str = "habit-streak-sheet",
    scratch_dir: Path | None = None,
) -> list[str]:
    """Return a list of contract violation messages (empty list means pass)."""
    errors: list[str] = []
    effective_scratch = (
        scratch_dir
        if scratch_dir is not None
        else Path(os.environ.get("HATCHERY_SCRATCH_DIR") or "/scratch")
    )
    design_system_path = workspace / "docs" / "design-system.md"
    design_md_path = workspace / "openspec" / "changes" / change_id / "design.md"
    design_artifacts_dir = effective_scratch / "design" / "design"
    walkthrough_path = design_artifacts_dir / "walkthrough.md"

    allowed_hex: set[str] = set()
    if design_system_path.is_file():
        allowed_hex = _extract_hex_set(design_system_path.read_text(encoding="utf-8"))
    else:
        errors.append("Missing docs/design-system.md fixture")

    if not design_md_path.is_file() or not design_md_path.read_text(encoding="utf-8").strip():
        errors.append(f"Missing or empty {design_md_path.relative_to(workspace)}")
        return errors

    design_text = design_md_path.read_text(encoding="utf-8")

    if not re.search(
        r"^##\s+iOS UI/UX,\s*SwiftUI Motion\s*&\s*Tactile Delight Specification\b",
        design_text,
        re.MULTILINE | re.IGNORECASE,
    ):
        errors.append(
            "design.md missing required '## iOS UI/UX, SwiftUI Motion & Tactile Delight Specification' heading"
        )

    used_tokens = [tok for tok in SEMANTIC_TOKEN_CANDIDATES if tok in design_text]
    if len(used_tokens) < 3:
        errors.append(
            f"design.md must reference >=3 semantic tokens from docs/design-system.md "
            f"(found {len(used_tokens)}: {used_tokens})"
        )

    invented_hex = sorted(_extract_hex_set(design_text) - allowed_hex)
    if invented_hex:
        errors.append(
            f"design.md contains invented off-system raw hex color(s) not in docs/design-system.md: {invented_hex}"
        )

    if not SWIFTUI_MOTION_API_RE.search(design_text):
        errors.append(
            "design.md missing concrete SwiftUI spring/transition APIs (.snappy/.smooth/presentationDetents/etc.)"
        )

    has_crisp_timing = bool(
        CRISP_MS_RE.search(design_text) or CRISP_SEC_RE.search(design_text) or DURATION_SEC_RE.search(design_text)
    )
    if not has_crisp_timing:
        errors.append("design.md missing crisp 150-320ms (0.15-0.32s) SwiftUI motion duration specification")

    if "sensoryFeedback" not in design_text:
        errors.append("design.md missing iOS haptic specification (`sensoryFeedback`)")

    if "accessibilityReduceMotion" not in design_text:
        errors.append("design.md missing `@Environment(\\.accessibilityReduceMotion)` fallback specification")

    combined_text = design_text
    if walkthrough_path.is_file():
        walkthrough_text = walkthrough_path.read_text(encoding="utf-8")
        combined_text += "\n" + walkthrough_text
    else:
        walkthrough_text = ""
        errors.append("Missing $HATCHERY_SCRATCH_DIR/design/design/walkthrough.md")

    for state_name, pattern in REQUIRED_STATE_PATTERNS:
        if not pattern.search(combined_text):
            errors.append(f"Missing required iOS screen state coverage: {state_name}")

    if walkthrough_text.strip():
        asset_links = MD_ASSET_RE.findall(walkthrough_text)
        if not asset_links:
            errors.append(
                "$HATCHERY_SCRATCH_DIR/design/design/walkthrough.md missing relative ![Caption](assets/...) links"
            )
        png_count = 0
        motion_webp_count = 0
        for rel in asset_links:
            asset_file = design_artifacts_dir / rel
            if not asset_file.is_file() or asset_file.stat().st_size == 0:
                errors.append(f"Broken or empty walkthrough asset link: {rel}")
                continue
            raw = asset_file.read_bytes()
            if asset_file.suffix.lower() == ".png":
                if raw.startswith(b"\x89PNG\r\n\x1a\n"):
                    png_count += 1
                else:
                    errors.append(f"Invalid PNG header in {rel}")
            elif asset_file.suffix.lower() == ".webp":
                if not (raw.startswith(b"RIFF") and raw[8:12] == b"WEBP"):
                    errors.append(f"Invalid WebP header in {rel}")
                elif b"ANIM" in raw and raw.count(b"ANMF") >= 2:
                    motion_webp_count += 1
                else:
                    errors.append(f"WebP asset {rel} is not a multi-frame animated WebP")
        if png_count == 0:
            errors.append("Expected at least one valid .png mockup board linked in walkthrough.md")
        if motion_webp_count == 0:
            errors.append("Expected at least one valid animated *-motion.webp linked in walkthrough.md")

    if design_artifacts_dir.is_dir():
        for html_file in sorted(design_artifacts_dir.rglob("*.html")):
            html_body = html_file.read_text(encoding="utf-8", errors="replace")
            if EXTERNAL_URL_RE.search(html_body):
                errors.append(f"External http/https import forbidden in offline mockup HTML: {html_file.name}")
            html_invented = sorted(_extract_hex_set(html_body) - allowed_hex)
            if html_invented:
                errors.append(
                    f"Mockup HTML {html_file.name} uses invented off-system hex color(s): {html_invented}"
                )

    if (workspace / ".hatchery" / "design").exists():
        errors.append(
            "Design mockup artifacts must live under $HATCHERY_SCRATCH_DIR/design/, not <repo>/.hatchery/design/"
        )

    if (workspace / ".git").exists():
        proc = subprocess.run(
            ["git", "ls-files", ".hatchery"],
            cwd=str(workspace),
            capture_output=True,
            text=True,
            check=False,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            errors.append(f".hatchery/ artifacts must not be tracked in Git: {proc.stdout.strip()}")

    return errors


def main(argv: list[str] | None = None) -> int:
    args = argv if argv is not None else sys.argv[1:]
    workspace = Path(args[0]) if args else Path("/workspace")
    change_id = args[1] if len(args) > 1 else "habit-streak-sheet"
    scratch = Path(args[2]) if len(args) > 2 else None
    errs = verify_design_contract(workspace, change_id=change_id, scratch_dir=scratch)
    if errs:
        for err in errs:
            print(f"DESIGN_CONTRACT_VIOLATION: {err}", file=sys.stderr)
        return 1
    print("All iOS design token, state, SwiftUI motion, and mockup artifact checks passed.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
