# workflowrt — Shared Workflow Runtime

## Purpose
Shared runtime, sandbox execution, agent dispatch (`agy` / `opencode`), telemetry, Linear context hydration, review triage, rate limiting, and macOS cloud failover for all Hatchery Hatchet workflows.

## Key Files & Symbols
- runtime.go / runtime_init.go: `Runtime`, `DevFlowInput`, `DevFlowState`, `DevFlowModels`, `NewDevFlowRuntime`, model resolution, human gate waiting
- sandbox.go: HTTP Firecracker & Hatchet macOS sandbox clients, `RunStandaloneSandboxJob`, log reading, stream context
- agy.go: `RunAgyStep`, `RunAgyStepWithAuthEscalation`, `RunExploratoryAgyStep`, `HTTPSandboxRunner`, `HatchetMacSandboxRunner`, command builders & JSON parsing
- telemetry.go: Cockpit SSE envelope emission, OTel span creation, ATIF persistence, Langfuse score posting
- linear_context.go: Linear issue context hydration, truncation, and `.hatchery/linear/` bundle materialization
- review_triage.go: Automated review finding classification and minor-only triage
- epic_hooks.go: Post-completion `MaybeTriggerEpicReconcileAfterDone` and `MaybeTriggerEpicBugVerification` hooks
- ratelimit.go / mac_cloud_scaler.go / archive_utils.go / exploratory_types.go / compound_types.go

## Boundaries & Invariants
- All workflow packages under `internal/workflows/*` depend on `workflowrt`; `workflowrt` MUST NOT import any `internal/workflows/*` package to avoid dependency cycles.
