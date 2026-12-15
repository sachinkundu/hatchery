# termshot — ANSI Terminal Screenshot Renderer

## Purpose
Parses ANSI terminal output (`ParseANSI`) and renders clean PNG/SVG snapshots (`RenderPNG`, `RenderSVG`) for CLI visual demos.

## Key Files & Symbols
- ansi.go / render_png.go / render_svg.go

## Boundaries & Invariants
- Used by `cmd/hatchery-termshot` inside Firecracker sandboxes.
