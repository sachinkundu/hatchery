# jsonrepair — Resilient LLM JSON Repair & Decoding

## Purpose
Repairs common LLM JSON syntax errors (`Repair`, `RepairWithQuotes`, `Unmarshal`, `DecodeLeadingObject`) when parsing structured agent outputs.

## Key Files & Symbols
- repair.go

## Boundaries & Invariants
- Pure string/JSON utility with zero external side effects.
