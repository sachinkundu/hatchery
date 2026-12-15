# models — Dual-Runner Model Catalog & Hot-Reload Store

## Purpose
Loads and validates `/var/lib/hatchery-config/models.json`, resolves per-role model routing (`ResolveRole`) across `agy` (`ultra/*`) and `opencode` (`melious/*`), and provides atomic config updates.

## Key Files & Symbols
- config.go / resolve.go / store.go

## Boundaries & Invariants
- Must preserve deterministic built-in `all-ultra` fallback when `models.json` is absent.
