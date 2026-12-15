# otel — OpenTelemetry & Langfuse v4 OTLP Exporter

## Purpose
Configures Hatchet OpenTelemetry instrumentation (`NewInstrumentor`) and direct OTLP HTTP trace export (`NewLangfuseExporter`) to Langfuse v4.

## Key Files & Symbols
- otel.go

## Boundaries & Invariants
- Bypasses the shared workstation collector so prompt and tool attributes are preserved for Langfuse.
