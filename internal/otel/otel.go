package otel

import (
	"context"
	"fmt"
	"os"
	"strings"

	hatchetotel "github.com/hatchet-dev/hatchet/sdks/go/opentelemetry"
	globalotel "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"hatchery/internal/langfuse"
)

// NewLangfuseExporter constructs a direct OTLP HTTP trace exporter targeting
// Langfuse v4 (/api/public/otel/v1/traces) with Basic Auth and ingestion-version 4.
func NewLangfuseExporter(ctx context.Context, cfg langfuse.Config) (*otlptrace.Exporter, error) {
	if strings.TrimSpace(cfg.PublicKey) == "" || strings.TrimSpace(cfg.SecretKey) == "" {
		return nil, fmt.Errorf("langfuse public and secret keys are required for OTLP exporter")
	}
	endpointURL := langfuse.OTLPTracesURL(cfg.BaseURL)
	exporter, err := otlptracehttp.New(
		ctx,
		otlptracehttp.WithEndpointURL(endpointURL),
		otlptracehttp.WithHeaders(langfuse.OTLPHeaders(cfg.PublicKey, cfg.SecretKey)),
	)
	if err != nil {
		return nil, fmt.Errorf("create Langfuse OTLP HTTP exporter: %w", err)
	}
	return exporter, nil
}

// NewInstrumentor constructs a Hatchet OpenTelemetry instrumentor, optionally
// exporting spans directly to Langfuse v4 over OTLP HTTP (when Langfuse keys
// are configured) and/or to OTEL_EXPORTER_OTLP_TRACES_ENDPOINT over OTLP gRPC.
func NewInstrumentor(ctx context.Context, serviceName, envName string) (*hatchetotel.Instrumentor, error) {
	providerOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(resource.NewSchemaless(
			attribute.String("service.name", serviceName),
			attribute.String("deployment.environment.name", envName),
		)),
	}
	hasExternalExporter := false

	if endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")); endpoint != "" {
		grpcExporter, err := otlptracegrpc.New(ctx, otlptracegrpc.WithEndpointURL(endpoint))
		if err != nil {
			return nil, fmt.Errorf("create external OpenTelemetry gRPC exporter: %w", err)
		}
		providerOpts = append(providerOpts, sdktrace.WithBatcher(grpcExporter))
		hasExternalExporter = true
	}

	if lfCfg, ok := langfuse.ConfigFromEnv(); ok {
		lfExporter, err := NewLangfuseExporter(ctx, lfCfg)
		if err != nil {
			return nil, err
		}
		providerOpts = append(providerOpts, sdktrace.WithBatcher(lfExporter))
		hasExternalExporter = true
	}

	var traceOptions []hatchetotel.InstrumentorOption
	var customProvider *sdktrace.TracerProvider
	if hasExternalExporter {
		customProvider = sdktrace.NewTracerProvider(providerOpts...)
		traceOptions = append(traceOptions, hatchetotel.WithTracerProvider(customProvider))
	}

	instrumentor, err := hatchetotel.NewInstrumentor(traceOptions...)
	if err != nil {
		if customProvider != nil {
			_ = customProvider.Shutdown(ctx)
		}
		return nil, fmt.Errorf("create Hatchet OpenTelemetry instrumentor: %w", err)
	}
	globalotel.SetTracerProvider(instrumentor.TracerProvider())
	return instrumentor, nil
}
