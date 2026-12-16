package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	"go.opentelemetry.io/otel/trace"

	"hatchery/internal/doctor"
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
	code := runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr, shouldUseColor(os.Stdout), runWorker, doctor.Deps{})
	stop()
	if code != 0 {
		os.Exit(code)
	}
}

func runCLI(
	ctx context.Context,
	args []string,
	stdout, stderr io.Writer,
	useColor bool,
	startWorker func(context.Context) error,
	doctorDeps doctor.Deps,
) int {
	if len(args) > 0 && args[0] == "doctor" {
		return runDoctorCLI(ctx, args[1:], stdout, stderr, useColor, doctorDeps)
	}
	if len(args) > 0 {
		_, _ = fmt.Fprintf(stderr, "unknown subcommand %q (usage: hatchery [doctor <project> [flags]])\n", args[0])
		return 1
	}
	if err := startWorker(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	return 0
}

func runDoctorCLI(
	ctx context.Context,
	args []string,
	stdout, stderr io.Writer,
	useColor bool,
	deps doctor.Deps,
) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		jsonOut bool
		opts    doctor.Options
	)
	fs.BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON report")
	fs.StringVar(&opts.ProjectsFile, "projects-file", "", "Path to projects.json registry (default: $HATCHERY_PROJECTS_FILE or /etc/hatchery/projects.json)")
	fs.StringVar(&opts.PacksDir, "packs-dir", "", "Optional directory of platform packs on disk (default: $HATCHERY_PACKS_DIR or embedded packs)")
	fs.StringVar(&opts.RepoDir, "repo-dir", "", "Inspect a local repository checkout instead of shallow-cloning base_branch")
	fs.BoolVar(&opts.RunSetup, "run-setup", false, "Execute repository setup_command locally on this host (with a scrubbed minimal env) and verify git status --porcelain stays clean")
	fs.BoolVar(&opts.SkipControlPlane, "skip-control-plane", false, "Skip live Git host and Linear API probes")
	fs.BoolVar(&opts.SkipWorker, "skip-worker", false, "Skip worker capability (requires_tools) checks")
	fs.BoolVar(&opts.LocalTools, "local-tools", false, "Force probing requires_tools against the local host PATH")
	fs.StringVar(&opts.WorkerSSH, "worker-ssh", "", "Probe requires_tools on a remote worker host over SSH")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage: hatchery doctor <project> [flags]")
		_, _ = fmt.Fprintln(stderr, "\nRun onboarding preflight checks across control-plane, repository, and worker seams.")
		_, _ = fmt.Fprintln(stderr, "\nFlags:")
		fs.PrintDefaults()
	}

	reordered := reorderDoctorArgs(args, map[string]bool{
		"projects-file": true,
		"packs-dir":     true,
		"repo-dir":      true,
		"worker-ssh":    true,
	})
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}

	pos := fs.Args()
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		_, _ = fmt.Fprintln(stderr, "error: expected exactly one <project> argument")
		fs.Usage()
		return 1
	}
	opts.Project = strings.TrimSpace(pos[0])

	report := doctor.Run(ctx, opts, deps)
	var fmtErr error
	if jsonOut {
		fmtErr = doctor.FormatJSON(stdout, report)
	} else {
		fmtErr = doctor.FormatText(stdout, report, useColor)
	}
	if fmtErr != nil {
		_, _ = fmt.Fprintf(stderr, "format doctor report: %v\n", fmtErr)
		return 1
	}
	if !report.Passed {
		return 1
	}
	return 0
}

// reorderDoctorArgs moves flags appearing after positional arguments ahead of
// them so both `hatchery doctor polestr --json` and `hatchery doctor --json polestr`
// parse identically with Go's standard flag.FlagSet.
func reorderDoctorArgs(args []string, valueFlags map[string]bool) []string {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
			name := strings.TrimLeft(arg, "-")
			if !strings.Contains(name, "=") && valueFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		positional = append(positional, arg)
	}
	return append(flags, positional...)
}

func shouldUseColor(f *os.File) bool {
	if f == nil || os.Getenv("NO_COLOR") != "" {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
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
