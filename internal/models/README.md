# models — Dual-Runner Model Catalog & Hot-Reload Store

Loads and validates `/var/lib/hatchery-config/models.json`, resolves per-role model routing (`ResolveRole`) across `agy` (`ultra/*`) and `opencode` (`melious/*`), and provides atomic config updates.

## Contents
- config.go / resolve.go / store.go
