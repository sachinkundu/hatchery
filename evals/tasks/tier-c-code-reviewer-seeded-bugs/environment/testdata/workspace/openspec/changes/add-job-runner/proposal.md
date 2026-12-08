# Proposal

## Why
Workers need consistent job name validation, post-job hook execution, and execution count tracking.

## What Changes
Add `ValidateJobName`, `RunHook`, `Registry`, and `FormatDuration` in package `jobrunner`.

## Capabilities

### New Capabilities
- `job-runner`: Job validation, safe hook execution, and concurrent worker execution tracking.

### Modified Capabilities
<!-- none -->

## Impact
- `validator.go`, `runner.go`, `registry.go`, `format.go`
