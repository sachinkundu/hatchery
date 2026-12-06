//go:build darwin

package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/executil"
	"hatchery/internal/microvm"
	"hatchery/internal/otel"
)

const (
	workerName          = "software-factory-worker-ios"
	defaultServerURL    = "https://homedesktop.tailde98db.ts.net:8450"
	defaultGRPCHostPort = "homedesktop.tailde98db.ts.net:8451"
	defaultTLSStrategy  = "tls"
	defaultProfile      = "default"
	iosScheduleTimeout  = 48 * time.Hour
	iosExecutionTimeout = 2 * time.Hour
	defaultCommandLimit = 1 * time.Hour
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := runWorker(ctx)
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

func configureHatchetEnv() error {
	if os.Getenv("HATCHET_CLIENT_SERVER_URL") == "" {
		_ = os.Setenv("HATCHET_CLIENT_SERVER_URL", defaultServerURL)
	}
	if os.Getenv("HATCHET_CLIENT_HOST_PORT") == "" {
		_ = os.Setenv("HATCHET_CLIENT_HOST_PORT", defaultGRPCHostPort)
	}
	if os.Getenv("HATCHET_CLIENT_TLS_STRATEGY") == "" {
		_ = os.Setenv("HATCHET_CLIENT_TLS_STRATEGY", defaultTLSStrategy)
	}
	if os.Getenv("HATCHET_CLIENT_TOKEN") != "" {
		return nil
	}
	profile := os.Getenv("HATCHET_PROFILE")
	if profile == "" {
		profile = defaultProfile
	}
	account := "profiles.yaml:" + strings.ToLower(profile)
	out, err := exec.Command("/usr/bin/security", "find-generic-password", "-s", "hatchet", "-a", account, "-w").Output() //nolint:gosec // fixed /usr/bin/security binary reading configured keychain account
	if err != nil {
		return fmt.Errorf("load Hatchet token from macOS Keychain (service=hatchet account=%s): %w", account, err)
	}
	token, err := decodeKeychainToken(string(out))
	if err != nil {
		return fmt.Errorf("decode Hatchet token from macOS Keychain for %s: %w", account, err)
	}
	return os.Setenv("HATCHET_CLIENT_TOKEN", token)
}

func decodeKeychainToken(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if token == "" {
		return "", errors.New("empty token")
	}
	// macOS `security -w` prints hex when the keychain item contains non-ASCII or long binary data.
	if !strings.Contains(token, ".") && !strings.HasPrefix(token, "go-keyring-base64:") && len(token)%2 == 0 {
		if decoded, err := hex.DecodeString(token); err == nil {
			token = strings.TrimSpace(string(decoded))
		}
	}
	// zalando/go-keyring encodes some values with a "go-keyring-base64:" prefix.
	if b64, ok := strings.CutPrefix(token, "go-keyring-base64:"); ok {
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return "", fmt.Errorf("base64 decode: %w", err)
		}
		token = strings.TrimSpace(string(decoded))
	}
	if strings.Count(token, ".") != 2 {
		return "", errors.New("decoded value is not a JWT")
	}
	return token, nil
}

func runWorker(ctx context.Context) error {
	if err := configureHatchetEnv(); err != nil {
		return err
	}

	client, err := hatchet.NewClient()
	if err != nil {
		return fmt.Errorf("create Hatchet client: %w", err)
	}

	instrumentor, err := otel.NewInstrumentor(ctx, "hatchery-ios", "mac")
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

	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	iosConcurrency := hatchet.WithConcurrency(&hatchet.Concurrency{
		Expression:    "'macos-ios'",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	})

	sandbox := client.NewStandaloneTask("ios-sandbox-job", func(ctx hatchet.Context, input microvm.StepInput) (microvm.Result, error) {
		if strings.TrimSpace(input.Command) == "" {
			return microvm.Result{}, errors.New("command is required")
		}
		return runIOSCommand(ctx, input)
	}, hatchet.WithScheduleTimeout(iosScheduleTimeout),
		hatchet.WithExecutionTimeout(iosExecutionTimeout),
		iosConcurrency,
	)

	worker, err := client.NewWorker(workerName, hatchet.WithWorkflows(sandbox))
	if err != nil {
		return fmt.Errorf("create Hatchet worker: %w", err)
	}
	worker.Use(instrumentor.Middleware())
	log.Printf("starting %s against %q", workerName, os.Getenv("HATCHET_CLIENT_SERVER_URL")) //nolint:gosec // quoted server URL from local worker environment
	if err := worker.StartBlocking(ctx); err != nil {
		return fmt.Errorf("run Hatchet worker: %w", err)
	}
	return nil
}

func jobsBaseDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, "Library", "Application Support", "hatchery-ios", "jobs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return dir, nil
}

func detectXcodeVersion() string {
	out, err := exec.Command("/usr/bin/xcodebuild", "-version").Output()
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.Join(lines, " / ")
}

func runIOSCommand(ctx hatchet.Context, input microvm.StepInput) (microvm.Result, error) {
	base, err := jobsBaseDir()
	if err != nil {
		return microvm.Result{}, err
	}
	jobID := ctx.WorkflowRunId()
	jobDir := filepath.Join(base, jobID)
	workDir := filepath.Join(jobDir, "workspace")
	if err := os.MkdirAll(workDir, 0750); err != nil {
		return microvm.Result{}, err
	}
	if input.WorkingDir != "" {
		resolved, err := validateWorkingDir(input.WorkingDir)
		if err != nil {
			return microvm.Result{}, err
		}
		workDir = resolved
	}
	ctx.Log(fmt.Sprintf("Running macOS/iOS job %s in %s (artifacts at %s)", jobID, workDir, jobDir))
	return executeMacCommand(ctx, jobID, jobDir, workDir, "run", input.Command)
}

func validateWorkingDir(dir string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(dir)
	if !filepath.IsAbs(clean) {
		return "", errors.New("working_dir must be an absolute path")
	}
	rel, err := filepath.Rel(home, clean)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("working_dir must be inside %s", home)
	}
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("working_dir does not exist or is not a directory: %s", clean)
	}
	return clean, nil
}

func executeMacCommand(ctx hatchet.Context, jobID, jobDir, workDir, stage, command string) (microvm.Result, error) {
	createdAt := time.Now().UTC()
	runCtx, cancel := context.WithTimeout(ctx, defaultCommandLimit)
	defer cancel()

	stdoutFile, err := os.OpenFile(filepath.Join(jobDir, "stdout.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600) //nolint:gosec // jobDir is created under jobsBaseDir with validated run ID
	if err != nil {
		return microvm.Result{}, err
	}
	defer func() { _ = stdoutFile.Close() }()

	stderrFile, err := os.OpenFile(filepath.Join(jobDir, "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600) //nolint:gosec // jobDir is created under jobsBaseDir with validated run ID
	if err != nil {
		return microvm.Result{}, err
	}
	defer func() { _ = stderrFile.Close() }()

	outCapture := executil.NewBoundedLogWriter(stdoutFile, microvm.MaxLogBytes, microvm.PreviewBytes, nil)
	errCapture := executil.NewBoundedLogWriter(stderrFile, microvm.MaxLogBytes, microvm.PreviewBytes, nil)

	cmd := exec.CommandContext(runCtx, "/bin/zsh", "-lc", command) //nolint:gosec // macOS worker intentionally executes workflow shell commands
	cmd.Dir = workDir
	cmd.Stdout = outCapture
	cmd.Stderr = errCapture
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 5 * time.Second

	runErr := cmd.Run()
	finishedAt := time.Now().UTC()

	result := microvm.Result{
		ID:              jobID,
		State:           "completed",
		Stage:           stage,
		Stdout:          executil.HatchetPreview(outCapture.Preview()),
		Stderr:          executil.HatchetPreview(errCapture.Preview()),
		StdoutBytes:     outCapture.Written(),
		StderrBytes:     errCapture.Written(),
		OutputTruncated: outCapture.Truncated() || errCapture.Truncated(),
		ArtifactDir:     jobDir,
		Workspace:       workDir,
		XcodeVersion:    detectXcodeVersion(),
		CreatedAt:       createdAt,
		FinishedAt:      &finishedAt,
	}

	applyRunError(runCtx, runErr, &result)

	if result.Stdout != "" {
		ctx.Log("macOS stdout (preview)\n" + result.Stdout)
	}
	if result.Stderr != "" {
		ctx.Log("macOS stderr (preview)\n" + result.Stderr)
	}
	if result.State != "completed" {
		ctx.Log(result.Error)
		return result, fmt.Errorf("%s. Artifacts at %s", result.Error, result.ArtifactDir)
	}
	return result, nil
}

func applyRunError(runCtx context.Context, runErr error, result *microvm.Result) {
	if runErr == nil {
		code := 0
		result.ExitStatus = &code
		return
	}
	var exitErr *exec.ExitError
	switch {
	case errors.As(runErr, &exitErr):
		code := exitErr.ExitCode()
		result.ExitStatus = &code
		result.State = "failed"
		result.Error = fmt.Sprintf("command exited with status %d", code)
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		result.State = "failed"
		result.TimedOut = true
		result.Error = fmt.Sprintf("command exceeded %s time limit", defaultCommandLimit)
	case errors.Is(runCtx.Err(), context.Canceled):
		result.State = "cancelled"
		result.Error = "job was cancelled"
	default:
		result.State = "failed"
		result.Error = runErr.Error()
	}
}
