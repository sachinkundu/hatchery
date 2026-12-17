package simpool

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// RunCLI executes the `hatchery-sim` / `hatchery-macos sim` CLI and returns the process exit code.
func RunCLI(ctx context.Context, args []string, sim Simctl, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	switch args[0] {
	case "init":
		return runInitCLI(ctx, args[1:], sim, stdout, stderr)
	case "status":
		return runStatusCLI(ctx, args[1:], sim, stdout, stderr)
	case "run":
		return runExecCLI(ctx, args[1:], sim, false, stdin, stdout, stderr)
	case "sh":
		return runExecCLI(ctx, args[1:], sim, true, stdin, stdout, stderr)
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "hatchery-sim: unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage:
  hatchery-sim init   [--size N] [--device-type NAME]
  hatchery-sim status [--json]
  hatchery-sim run    [-t SECONDS] [--boot] -- <command> [args...]
  hatchery-sim sh     [-t SECONDS] [--boot] [--] [args...]   (reads bash script from stdin via bash -euo pipefail -s --)

Environment:
  HATCHERY_IOS_SIM_POOL_SIZE    Number of pool Simulators (default 2, max 8)
  HATCHERY_IOS_SIM_POOL_DIR     Host lock directory (default /tmp/hatchery-ios-sim-pool)
  HATCHERY_IOS_SIM_PREFIX       Managed Simulator name prefix (default Hatchery-iPhone-)
  HATCHERY_IOS_SIM_DEVICE_TYPE  Managed Simulator model (default "iPhone 16")
  HATCHERY_IOS_SIM_UDIDS        Optional comma-separated explicit Simulator UDIDs
`)
}

func runInitCLI(ctx context.Context, args []string, sim Simctl, stdout, stderr io.Writer) int {
	cfg, err := ResolveConfigFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hatchery-sim init: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	size := fs.Int("size", cfg.PoolSize, "number of Simulators in pool")
	devType := fs.String("device-type", cfg.DeviceType, "Simulator device type")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg.PoolSize = *size
	cfg.DeviceType = *devType

	slots, err := EnsurePool(ctx, cfg, sim)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hatchery-sim init: %v\n", err)
		return 1
	}
	for _, s := range slots {
		_, _ = fmt.Fprintf(stdout, "slot=%d name=%s udid=%s state=%s lock=%s\n", s.Index, s.Name, s.UDID, s.State, s.LockPath)
	}
	return 0
}

func runStatusCLI(ctx context.Context, args []string, sim Simctl, stdout, stderr io.Writer) int {
	cfg, err := ResolveConfigFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hatchery-sim status: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	statuses, err := Status(ctx, cfg, sim)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hatchery-sim status: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(statuses); err != nil {
			_, _ = fmt.Fprintf(stderr, "hatchery-sim status: encode json: %v\n", err)
			return 1
		}
		return 0
	}
	for _, st := range statuses {
		lockState := "FREE"
		if st.Locked {
			lockState = "LOCKED"
			if st.Holder != "" {
				lockState += " (" + st.Holder + ")"
			}
		}
		_, _ = fmt.Fprintf(stdout, "slot=%d name=%s udid=%s sim=%s lock=%s\n", st.Index, st.Name, st.UDID, st.State, lockState)
	}
	return 0
}

func runExecCLI(ctx context.Context, args []string, sim Simctl, shellMode bool, stdin io.Reader, stdout, stderr io.Writer) int {
	cfg, err := ResolveConfigFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hatchery-sim: %v\n", err)
		return 1
	}

	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	timeoutSec := fs.Int("t", int(DefaultWaitTimeout/time.Second), "seconds to wait for a free Simulator slot")
	boot := fs.Bool("boot", false, "boot the leased Simulator before running the command")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cmdArgs, holder, err := resolveExecArgs(fs.Args(), shellMode)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hatchery-sim: %v\n", err)
		return 2
	}

	waitCtx := ctx
	var cancelWait context.CancelFunc
	if *timeoutSec > 0 {
		waitCtx, cancelWait = context.WithTimeout(ctx, time.Duration(*timeoutSec)*time.Second)
		defer cancelWait()
	}

	lease, err := Acquire(waitCtx, cfg, sim, holder)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hatchery-sim: %v\n", err)
		return 75 // EX_TEMPFAIL (same convention as lockf timeout)
	}
	defer func() { _ = lease.Release() }()

	if *boot {
		if sim == nil {
			sim = ExecSimctl{}
		}
		if err := sim.BootDevice(ctx, lease.Slot.UDID); err != nil {
			_, _ = fmt.Fprintf(stderr, "hatchery-sim: boot %s (%s): %v\n", lease.Slot.Name, lease.Slot.UDID, err)
			return 1
		}
	}

	return execLeasedChild(ctx, cmdArgs, LeaseEnv(os.Environ(), lease), stdin, stdout, stderr)
}

func resolveExecArgs(rest []string, shellMode bool) ([]string, string, error) {
	if shellMode {
		argv := append([]string{"/bin/bash", "-euo", "pipefail", "-s", "--"}, rest...)
		return argv, "sh " + strings.Join(rest, " "), nil
	}
	if len(rest) == 0 {
		return nil, "", errors.New("command is required after --")
	}
	return rest, strings.Join(rest, " "), nil
}

func execLeasedChild(ctx context.Context, argv, env []string, stdin io.Reader, stdout, stderr io.Writer) int {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // simulator lease wrapper intentionally executes caller command
	cmd.Env = env
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
		return nil
	}
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(stderr, "hatchery-sim: start %s: %v\n", argv[0], err)
		return 127
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for sig := range sigCh {
			if cmd.Process != nil {
				if sysSig, ok := sig.(syscall.Signal); ok {
					_ = syscall.Kill(-cmd.Process.Pid, sysSig)
				}
			}
		}
	}()

	err := cmd.Wait()
	signal.Stop(sigCh)
	close(sigCh)
	<-done

	if err == nil {
		return 0
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	_, _ = fmt.Fprintf(stderr, "hatchery-sim: %v\n", err)
	return 1
}
