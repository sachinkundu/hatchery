package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"hatchery/internal/microvm"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	hatchetotel "github.com/hatchet-dev/hatchet/sdks/go/opentelemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := runWorker(ctx)
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

func newInstrumentor(ctx context.Context) (*hatchetotel.Instrumentor, error) {
	var traceOptions []hatchetotel.InstrumentorOption
	if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"); endpoint != "" {
		exporter, err := otlptracegrpc.New(ctx, otlptracegrpc.WithEndpointURL(endpoint))
		if err != nil {
			return nil, fmt.Errorf("create external OpenTelemetry exporter: %w", err)
		}
		provider := sdktrace.NewTracerProvider(
			sdktrace.WithResource(resource.NewSchemaless(
				attribute.String("service.name", "hatchery"),
				attribute.String("deployment.environment.name", "homedesktop"),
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

func runWorker(ctx context.Context) error {
	client, err := hatchet.NewClient()
	if err != nil {
		return fmt.Errorf("create Hatchet client: %w", err)
	}

	instrumentor, err := newInstrumentor(ctx)
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := instrumentor.Shutdown(flushCtx); err != nil {
			log.Printf("flush Hatchet traces: %v", err)
		}
	}()

	sandbox := newSandboxClient()
	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	sandboxConcurrency := hatchet.WithConcurrency(&hatchet.Concurrency{
		Expression:    "'firecracker'",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	})

	workspace := client.NewStandaloneTask("sandbox-job", func(ctx hatchet.Context, input workspaceInput) (microvm.Result, error) {
		req := microvm.Request{
			Command:     input.Command,
			Bundle:      input.Bundle,
			ResumeFrom:  input.ResumeFrom,
			Model:       input.Model,
			Credentials: input.Credentials,
		}
		if input.Stage != "" || input.Cycle != 0 {
			cycle := input.Cycle
			if cycle == 0 {
				cycle = 1
			}
			return executeSandboxStep(ctx, sandbox, input.Stage, cycle, req)
		}
		return executeSandbox(ctx, sandbox, req)
	}, hatchet.WithExecutionTimeout(sandboxTaskLimit), hatchet.WithScheduleTimeout(sandboxScheduleLimit),
		hatchet.WithMaxReassignmentsAllowed(3), sandboxConcurrency,
	)

	devFlow := registerDevFlow(client)
	worker, err := client.NewWorker("software-factory-worker", hatchet.WithWorkflows(workspace, devFlow))
	if err != nil {
		return fmt.Errorf("create Hatchet worker: %w", err)
	}
	worker.Use(instrumentor.Middleware())
	if err := worker.StartBlocking(ctx); err != nil {
		return fmt.Errorf("run Hatchet worker: %w", err)
	}
	return nil
}
