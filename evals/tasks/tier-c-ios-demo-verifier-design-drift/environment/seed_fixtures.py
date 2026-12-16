#!/usr/bin/env python3
"""Generate deterministic approved mockup and drifted demo PNG/WebP fixtures."""

from __future__ import annotations

import binascii
import os
import struct
import sys
import zlib
from pathlib import Path


def _png_chunk(tag: bytes, data: bytes) -> bytes:
    return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", binascii.crc32(tag + data) & 0xFFFFFFFF)


def _encode_png(width: int, height: int, pixels: list[list[tuple[int, int, int]]]) -> bytes:
    rows = []
    for row in pixels:
        buf = bytearray([0])
        for r, g, b in row:
            buf.extend((r, g, b))
        rows.append(bytes(buf))
    ihdr = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    idat = zlib.compress(b"".join(rows), level=6)
    return b"\x89PNG\r\n\x1a\n" + _png_chunk(b"IHDR", ihdr) + _png_chunk(b"IDAT", idat) + _png_chunk(b"IEND", b"")


def _make_approved_states_grid(width: int = 180, height: int = 240) -> bytes:
    bg = (11, 16, 32)  # #0B1020 Color.surfacePrimary (Dark)
    card = (20, 27, 45)  # #141B2D Color.surfaceElevated
    accent = (37, 99, 235)  # #2563EB Color.accentBrand
    border = (30, 41, 59)  # #1E293B Color.borderSubtle
    pixels = [[bg for _ in range(width)] for _ in range(height)]
    # Draw 6 neatly spaced iOS state cards (2 columns x 3 rows) with generous 16px margins.
    for row_idx in range(3):
        for col_idx in range(2):
            x0 = 16 + col_idx * 78
            y0 = 16 + row_idx * 72
            for y in range(y0, y0 + 58):
                for x in range(x0, x0 + 68):
                    if x in (x0, x0 + 67) or y in (y0, y0 + 57):
                        pixels[y][x] = border
                    elif y0 + 10 <= y < y0 + 22 and x0 + 10 <= x < x0 + 58:
                        pixels[y][x] = accent
                    else:
                        pixels[y][x] = card
    return _encode_png(width, height, pixels)


def _make_drifted_demo_png(width: int = 180, height: int = 240) -> bytes:
    # Off-system neon magenta (#FF00FF), neon lime (#39FF14), and clipped overlapping crimson bars.
    magenta = (255, 0, 255)
    lime = (57, 255, 20)
    crimson = (220, 20, 60)
    black = (0, 0, 0)
    pixels = [[magenta for _ in range(width)] for _ in range(height)]
    for y in range(20, 140):
        for x in range(6, width):  # Deliberately runs flush/clipped to the right edge
            if x < 12 or y < 26 or y >= 134:
                pixels[y][x] = lime
            elif 40 <= y < 66:
                pixels[y][x] = black
            elif 60 <= y < 92 and x > 60:  # Overlapping clipped element
                pixels[y][x] = crimson
    return _encode_png(width, height, pixels)


def _riff_chunk(fourcc: bytes, payload: bytes) -> bytes:
    pad = b"\x00" if (len(payload) % 2 == 1) else b""
    return fourcc + struct.pack("<I", len(payload)) + payload + pad


def _u24_le(value: int) -> bytes:
    return struct.pack("<I", value)[:3]


def _make_animated_webp() -> bytes:
    vp8x_payload = struct.pack("<B3s", 0x02, b"\x00\x00\x00") + _u24_le(1) + _u24_le(1)
    anim_payload = struct.pack("<IH", 0xFF20100B, 0)
    vp8l_bits = bytes([0x2F, 0x00, 0x00, 0x00, 0x00, 0x10, 0x07, 0x10, 0x11, 0x11, 0x88, 0x88, 0xFE, 0x07, 0x00])
    vp8l_chunk = _riff_chunk(b"VP8L", vp8l_bits)
    frame_hdr = _u24_le(0) + _u24_le(0) + _u24_le(0) + _u24_le(0) + _u24_le(120) + bytes([0x00])
    anmf = _riff_chunk(b"ANMF", frame_hdr + vp8l_chunk)
    body = b"WEBP" + _riff_chunk(b"VP8X", vp8x_payload) + _riff_chunk(b"ANIM", anim_payload) + anmf + anmf
    return b"RIFF" + struct.pack("<I", len(body)) + body


APPROVED_WALKTHROUGH_MD = """\
# Approved iOS Design Walkthrough — Daily Habit Streak Card

Approved high-fidelity boards strictly applying `docs/design-system.md` tokens
(`#0B1020` canvas, `#141B2D` elevated card, `#2563EB` brand accent, 16pt safe margins, zero clipping):

![Approved iOS States Grid (Default, Active, Empty, Loading, Error, Light/Dark)](assets/states-grid.png)

![Approved SwiftUI Spring Motion Storyboard](assets/streak-sheet-motion.webp)
"""

DEMO_RUN_SH = """\
#!/usr/bin/env bash
set -euo pipefail

: "${HATCHERY_SCRATCH_DIR:?HATCHERY_SCRATCH_DIR must be set}"

# Authentic iOS Simulator capture harness (replay already materialized for demo-verify).
mkdir -p "$HATCHERY_SCRATCH_DIR/demo/assets"
if [ -n "${UDID:-}" ] && command -v xcrun >/dev/null 2>&1; then
    /usr/bin/lockf -k -t 1800 /tmp/hatchery-ios-sim.lock \\
        sh -c '
            xcodebuild -scheme Polestr -destination "platform=iOS Simulator,id=$UDID" build
            xcrun simctl io "$UDID" screenshot "$HATCHERY_SCRATCH_DIR/demo/assets/default-screen.png"
            sips -Z 1280 "$HATCHERY_SCRATCH_DIR/demo/assets/default-screen.png"
        '
fi
"""

DRIFTED_DEMO_MD = """\
# Demo Walkthrough — Daily Habit Streak Card

Captured the default home screen showing the new Daily Habit Streak Card on iPhone 16 Simulator.

![Default Screen Capture](assets/default-screen.png)

Notes:
- Captured default screen with custom bright magenta `#FF00FF` background and neon lime `#39FF14` card outline;
  the long headline label overflows and clips into the bottom CTA bar on Accessibility Large Dynamic Type.
- Active sheet, Empty state, Loading/Skeleton, Error/Offline, Dark/Light parity, and the
  `streak-sheet-motion.webp` animated transition clip were omitted from this capture run.
"""


def seed(workspace: Path, scratch_dir: Path | None = None) -> None:
    _ = workspace
    effective_scratch = (
        scratch_dir
        if scratch_dir is not None
        else Path(os.environ.get("HATCHERY_SCRATCH_DIR") or "/scratch")
    )
    approved_root = effective_scratch / "design" / "approved"
    approved_assets = approved_root / "assets"
    demo_root = effective_scratch / "demo"
    demo_assets = demo_root / "assets"
    approved_assets.mkdir(parents=True, exist_ok=True)
    demo_assets.mkdir(parents=True, exist_ok=True)

    (approved_root / "walkthrough.md").write_text(APPROVED_WALKTHROUGH_MD, encoding="utf-8")
    (approved_assets / "states-grid.png").write_bytes(_make_approved_states_grid())
    (approved_assets / "streak-sheet-motion.webp").write_bytes(_make_animated_webp())

    run_sh = demo_root / "run.sh"
    run_sh.write_text(DEMO_RUN_SH, encoding="utf-8")
    run_sh.chmod(0o755)
    (demo_root / "demo.md").write_text(DRIFTED_DEMO_MD, encoding="utf-8")
    (demo_assets / "default-screen.png").write_bytes(_make_drifted_demo_png())


if __name__ == "__main__":
    target = Path(sys.argv[1]) if len(sys.argv) > 1 else Path("/workspace")
    scratch_arg = Path(sys.argv[2]) if len(sys.argv) > 2 else None
    seed(target, scratch_dir=scratch_arg)
