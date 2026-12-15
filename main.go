package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	"go.opentelemetry.io/otel/trace"

	"hatchery/internal/microvm"
	"hatchery/internal/otel"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflows/bugflow"
	"hatchery/internal/workflows/compound"
	"hatchery/internal/workflows/devflow"
	"hatchery/internal/workflows/epicflow"
	"hatchery/internal/workflows/exploratory"
	"hatchery/internal/workflows/feedback"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := runWorker(ctx)
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

func newWorkerRuntime(client *hatchet.Client, sandbox *http.Client, tracer trace.Tracer) (workflowrt.Runtime, error) {
	rt, err := workflowrt.NewDevFlowRuntime(client, sandbox, tracer)
	if err != nil {
		return workflowrt.Runtime{}, err
	}
	rt.EvalGate = compound.RunLocalHarborCompare
	rt.FeedbackSources = feedback.BuildRuntimeFeedbackSources(rt.Projects, rt.FeedbackHTTPClient)
	return rt, nil
}

func registerAllWorkflows(client *hatchet.Client, rt workflowrt.Runtime) []hatchet.WorkflowBase {
	return []hatchet.WorkflowBase{
		devflow.Register(client, rt),
		bugflow.Register(client, rt),
		exploratory.Register(client, rt),
		compound.Register(client, rt),
		compound.RegisterRevise(client, rt),
		feedback.Register(client, rt),
		epicflow.RegisterLaunch(client, rt),
		epicflow.RegisterReconcile(client, rt),
	}
}

func runWorker(ctx context.Context) error {
	client, err := hatchet.NewClient()
	if err != nil {
		return fmt.Errorf("create Hatchet client: %w", err)
	}

	instrumentor, err := otel.NewInstrumentor(ctx, "hatchery", "homedesktop")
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

	sandbox := workflowrt.NewSandboxClient()
	devFlowRT, err := newWorkerRuntime(client, sandbox, instrumentor.TracerProvider().Tracer("hatchery"))
	if err != nil {
		return fmt.Errorf("initialize dev-flow runtime: %w", err)
	}

	workerEnv := devFlowRT.EffectiveWorkerEnv()
	workflowrt.UpsertTenantRateLimits(client.RateLimits(), workerEnv)

	maxRuns := workflowrt.SandboxMaxRunsForEnv(workerEnv)
	strategy := hatchet.GroupRoundRobin
	sandboxConcurrency := hatchet.WithConcurrency(&hatchet.Concurrency{
		Expression:    "'firecracker'",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	})

	workspace := client.NewStandaloneTask("sandbox-job", func(ctx hatchet.Context, input workflowrt.WorkspaceInput) (microvm.Result, error) {
		return workflowrt.RunStandaloneSandboxJob(ctx, sandbox, devFlowRT, input)
	}, hatchet.WithExecutionTimeout(workflowrt.SandboxTaskLimit), hatchet.WithScheduleTimeout(workflowrt.SandboxScheduleLimit),
		hatchet.WithMaxReassignmentsAllowed(3), sandboxConcurrency,
	)

	slots, durableSlots := workflowrt.WorkerSlotSizing(workerEnv)
	workflows := append([]hatchet.WorkflowBase{workspace}, registerAllWorkflows(client, devFlowRT)...)
	worker, err := client.NewWorker(
		"software-factory-worker",
		hatchet.WithWorkflows(workflows...),
		hatchet.WithSlots(slots),
		hatchet.WithDurableSlots(durableSlots),
	)
	if err != nil {
		return fmt.Errorf("create Hatchet worker: %w", err)
	}
	worker.Use(instrumentor.Middleware())
	if err := workflowrt.StartMacCloudScaler(ctx, client); err != nil {
		return fmt.Errorf("start mac cloud failover scaler: %w", err)
	}
	if err := worker.StartBlocking(ctx); err != nil {
		return fmt.Errorf("run Hatchet worker: %w", err)
	}
	return nil
}
