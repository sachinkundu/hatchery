package otel

import (
	"context"
	"fmt"
	"os"

	hatchetotel "github.com/hatchet-dev/hatchet/sdks/go/opentelemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// NewInstrumentor constructs a Hatchet OpenTelemetry instrumentor, optionally
// exporting spans to OTEL_EXPORTER_OTLP_TRACES_ENDPOINT when configured.
func NewInstrumentor(ctx context.Context, serviceName, envName string) (*hatchetotel.Instrumentor, error) {
	var traceOptions []hatchetotel.InstrumentorOption
	if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"); endpoint != "" {
		exporter, err := otlptracegrpc.New(ctx, otlptracegrpc.WithEndpointURL(endpoint))
		if err != nil {
			return nil, fmt.Errorf("create external OpenTelemetry exporter: %w", err)
		}
		provider := sdktrace.NewTracerProvider(
			sdktrace.WithResource(resource.NewSchemaless(
				attribute.String("service.name", serviceName),
				attribute.String("deployment.environment.name", envName),
			)),
			sdktrace.WithBatcher(exporter),
		)
		traceOptions = append(traceOptions, hatchetotel.WithTracerProvider(provider))
	}

	instrumentor, err := hatchetotel.NewInstrumentor(traceOptions...)
	if err != nil {
		return nil, fmt.Errorf("create Hatchet OpenTelemetry instrumentor: %w", err)
	}
	return instrumentor, nil
}
