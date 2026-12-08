# Spec Delta

## Purpose
Provide validated job naming, safe hook execution, and concurrent execution count tracking for worker jobs.

## ADDED Requirements

### Requirement: Job name length and emptiness validation
`ValidateJobName` SHALL reject empty or whitespace-only job names and names longer than 64 characters.

#### Scenario: Empty name rejected
- **WHEN** `ValidateJobName("   ")` is called
- **THEN** it returns a non-nil validation error

#### Scenario: Name exceeding 64 characters rejected
- **WHEN** `ValidateJobName` is called with a 65-character string
- **THEN** it returns a non-nil validation error

#### Scenario: Valid job name accepted
- **WHEN** `ValidateJobName("build-worker-1")` is called
- **THEN** it returns `nil`
