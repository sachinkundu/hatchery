#!/usr/bin/env python3
"""Offline deterministic hatchery-mockup shim for Harbor eval containers.

Enforces the same offline isolation (zero http/https imports) and artifact validation
contracts as cmd/hatchery-mockup without requiring Chromium inside hatchery-eval-base.
"""

from __future__ import annotations

import argparse
import binascii
import re
import struct
import sys
import zlib
from pathlib import Path

EXTERNAL_URL_RE = re.compile(r"""(?:src|href|url)\s*[=(]\s*["']?\s*https?://""", re.IGNORECASE)
MD_ASSET_RE = re.compile(r"""!\[[^\]]*\]\((assets/[^)\s]+)\)""")


def _png_chunk(tag: bytes, data: bytes) -> bytes:
    return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", binascii.crc32(tag + data) & 0xFFFFFFFF)


def _make_png(width: int = 120, height: int = 260, bg: tuple[int, int, int] = (11, 16, 32)) -> bytes:
    accent = (37, 99, 235)
    card = (20, 27, 45)
    rows: list[bytes] = []
    for y in range(height):
        row = bytearray([0])  # filter type 0
        for x in range(width):
            if 10 <= x < width - 10 and 24 <= y < 96:
                rgb = accent if (20 <= x < width - 20 and 40 <= y < 56) else card
            else:
                rgb = bg
            row.extend(rgb)
        rows.append(bytes(row))
    ihdr = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    idat = zlib.compress(b"".join(rows), level=6)
    return b"\x89PNG\r\n\x1a\n" + _png_chunk(b"IHDR", ihdr) + _png_chunk(b"IDAT", idat) + _png_chunk(b"IEND", b"")


def _riff_chunk(fourcc: bytes, payload: bytes) -> bytes:
    pad = b"\x00" if (len(payload) % 2 == 1) else b""
    return fourcc + struct.pack("<I", len(payload)) + payload + pad


def _u24_le(value: int) -> bytes:
    return struct.pack("<I", value)[:3]


def _make_animated_webp(width: int = 2, height: int = 2, duration_ms: int = 120) -> bytes:
    # Minimal valid animated WebP RIFF container (VP8X + ANIM + 2 ANMF frames).
    vp8x_payload = struct.pack("<B3s", 0x02, b"\x00\x00\x00") + _u24_le(width - 1) + _u24_le(height - 1)
    anim_payload = struct.pack("<IH", 0xFF20100B, 0)
    # 1x1 minimal VP8L bitstream payload
    vp8l_bits = bytes([0x2F, 0x00, 0x00, 0x00, 0x00, 0x10, 0x07, 0x10, 0x11, 0x11, 0x88, 0x88, 0xFE, 0x07, 0x00])
    vp8l_chunk = _riff_chunk(b"VP8L", vp8l_bits)
    frame_hdr = (
        _u24_le(0)
        + _u24_le(0)
        + _u24_le(0)
        + _u24_le(0)
        + _u24_le(max(1, duration_ms))
        + bytes([0x00])
    )
    anmf = _riff_chunk(b"ANMF", frame_hdr + vp8l_chunk)
    body = b"WEBP" + _riff_chunk(b"VP8X", vp8x_payload) + _riff_chunk(b"ANIM", anim_payload) + anmf + anmf
    return b"RIFF" + struct.pack("<I", len(body)) + body


def cmd_render(args: argparse.Namespace) -> int:
    src = Path(args.input_html)
    if not src.is_file():
        print(f"render error: input HTML not found: {src}", file=sys.stderr)
        return 1
    html_text = src.read_text(encoding="utf-8", errors="replace")
    if not html_text.strip():
        print(f"render error: input HTML is empty: {src}", file=sys.stderr)
        return 1
    if EXTERNAL_URL_RE.search(html_text):
        print(f"render error: external http/https imports are forbidden in offline HTML: {src}", file=sys.stderr)
        return 1

    out = Path(args.out)
    out.parent.mkdir(parents=True, exist_ok=True)
    if out.suffix.lower() == ".webp":
        out.write_bytes(_make_animated_webp())
    elif out.suffix.lower() == ".png":
        out.write_bytes(_make_png())
    else:
        print(f"render error: unsupported output format {out.suffix!r} (expected .png or .webp)", file=sys.stderr)
        return 1
    print(f"rendered {out}")
    return 0


def cmd_validate(args: argparse.Namespace) -> int:
    root = Path(args.dir)
    errors: list[str] = []
    walkthrough = root / "walkthrough.md"
    if not walkthrough.is_file() or not walkthrough.read_text(encoding="utf-8").strip():
        errors.append(f"missing or empty {walkthrough}")
    else:
        md = walkthrough.read_text(encoding="utf-8")
        links = MD_ASSET_RE.findall(md)
        if not links:
            errors.append("walkthrough.md contains no relative ![Caption](assets/...) image links")
        for rel in links:
            asset = root / rel
            if not asset.is_file() or asset.stat().st_size == 0:
                errors.append(f"broken or empty asset link: {rel}")
                continue
            raw = asset.read_bytes()
            if asset.suffix.lower() == ".png" and not raw.startswith(b"\x89PNG\r\n\x1a\n"):
                errors.append(f"invalid PNG signature in {rel}")
            elif asset.suffix.lower() == ".webp":
                if not (raw.startswith(b"RIFF") and raw[8:12] == b"WEBP"):
                    errors.append(f"invalid WebP signature in {rel}")
                elif asset.name.endswith("-motion.webp") and (b"ANIM" not in raw or raw.count(b"ANMF") < 2):
                    errors.append(f"animated motion preview {rel} must have >1 frame (ANIM + >=2 ANMF chunks)")

    if root.is_dir():
        for html_file in sorted(root.rglob("*.html")):
            if EXTERNAL_URL_RE.search(html_file.read_text(encoding="utf-8", errors="replace")):
                errors.append(f"external http/https import found in {html_file}")

    if errors:
        for err in errors:
            print(f"VALIDATE_ERROR: {err}", file=sys.stderr)
        return 1
    print(f"validated {root} successfully")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(prog="hatchery-mockup")
    sub = parser.add_subparsers(dest="command", required=True)

    p_render = sub.add_parser("render")
    p_render.add_argument("--in", dest="input_html", required=True)
    p_render.add_argument("--out", required=True)
    p_render.add_argument("--viewport", default="393x852")
    p_render.add_argument("--board", default="")
    p_render.add_argument("--duration-ms", type=int, default=2400)
    p_render.add_argument("--fps", type=int, default=24)

    p_val = sub.add_parser("validate")
    p_val.add_argument("--dir", required=True)

    args = parser.parse_args()
    if args.command == "render":
        return cmd_render(args)
    return cmd_validate(args)


if __name__ == "__main__":
    sys.exit(main())
