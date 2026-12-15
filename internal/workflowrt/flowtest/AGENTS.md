# flowtest — Shared Workflow Test Doubles

## Purpose
Test doubles and fixture helpers (`FakeDurableContext`, `FakeLinearClient`, `FakeForgeProvider`, `FakeSandboxRunner`, `FakeCockpitPublisher`, `FakeStagingCDDeployer`, `MustTestPrompts`, `NewTestHatchetClient`) shared across `workflowrt` and `internal/workflows/*` tests.

## Key Files & Symbols
- flowtest.go: Hatchet durable context fake, Linear/Forge/Sandbox/Cockpit/CD fakes, prompt-loader walking up to repo `prompts/`, and shell/repo fixture helpers

## Boundaries & Invariants
- `flowtest` MUST NOT import `internal/workflowrt` or `internal/workflows/*` so both `workflowrt` internal tests and workflow package tests can import it without cycles.
