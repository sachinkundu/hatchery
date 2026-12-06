package main

import (
	"context"
	"fmt"
	"go/format"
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

type factoryInput struct {
	Message        string `json:"message"`
	TimeoutFixture bool   `json:"timeout_fixture,omitempty"`
}

type artifact struct {
	Source string `json:"source"`
}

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

	workflow := client.NewWorkflow("software-factory")
	generate := workflow.NewTask("generate", func(ctx hatchet.Context, input factoryInput) (artifact, error) {
		ctx.Log("Generating Go source")
		source := fmt.Sprintf(`package main
import "fmt"
func main() {
	fmt.Println(%q)
}
`, input.Message)
		if input.TimeoutFixture {
			source = microvm.FixtureSource
		}
		ctx.Log("Generated Go source")
		return artifact{Source: source}, nil
	})
	verify := workflow.NewTask("verify", func(ctx hatchet.Context, _ factoryInput) (artifact, error) {
		ctx.Log("Checking generated Go syntax")
		var generated artifact
		if err := ctx.ParentOutput(generate, &generated); err != nil {
			ctx.Log("Could not read generated Go source")
			return artifact{}, fmt.Errorf("read generate output: %w", err)
		}

		source, err := format.Source([]byte(generated.Source))
		if err != nil {
			ctx.Log("Generated Go source failed the syntax check")
			return artifact{}, fmt.Errorf("check generated Go syntax: %w", err)
		}
		ctx.Log("Verified and formatted generated Go source")
		return artifact{Source: string(source)}, nil
	}, hatchet.WithParents(generate))

	sandbox := newSandboxClient()
	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	sandboxConcurrency := hatchet.WithConcurrency(&hatchet.Concurrency{
		Expression:    "'firecracker'",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	})
	workflow.NewTask("build-and-run", func(ctx hatchet.Context, input factoryInput) (microvm.Result, error) {
		var verified artifact
		if err := ctx.ParentOutput(verify, &verified); err != nil {
			return microvm.Result{}, fmt.Errorf("read verify output: %w", err)
		}
		return executeSandbox(ctx, sandbox, microvm.Request{
			Source:  verified.Source,
			Fixture: input.TimeoutFixture,
		})
	}, hatchet.WithParents(verify), hatchet.WithExecutionTimeout(sandboxTaskLimit),
		hatchet.WithScheduleTimeout(sandboxScheduleLimit), hatchet.WithMaxReassignmentsAllowed(3), sandboxConcurrency,
	)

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
	worker, err := client.NewWorker("software-factory-worker", hatchet.WithWorkflows(workflow, workspace, devFlow))
	if err != nil {
		return fmt.Errorf("create Hatchet worker: %w", err)
	}
	worker.Use(instrumentor.Middleware())
	if err := worker.StartBlocking(ctx); err != nil {
		return fmt.Errorf("run Hatchet worker: %w", err)
	}
	return nil
}
