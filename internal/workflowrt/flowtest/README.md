# flowtest — Shared Workflow Test Doubles

Test doubles and fixture helpers (`FakeDurableContext`, `FakeLinearClient`, `FakeForgeProvider`, `FakeSandboxRunner`, `FakeCockpitPublisher`, `FakeStagingCDDeployer`, `MustTestPrompts`, `NewTestHatchetClient`) shared across `workflowrt` and `internal/workflows/*` tests.

## Contents
- flowtest.go: Hatchet durable context fake, Linear/Forge/Sandbox/Cockpit/CD fakes, prompt-loader walking up to repo `prompts/`, and shell/repo fixture helpers
