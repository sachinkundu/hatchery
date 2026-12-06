//go:build darwin

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	hatchetotel "github.com/hatchet-dev/hatchet/sdks/go/opentelemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const (
	workerName          = "software-factory-worker-ios"
	defaultServerURL    = "https://homedesktop.tailde98db.ts.net:8450"
	defaultGRPCHostPort = "homedesktop.tailde98db.ts.net:8451"
	defaultTLSStrategy  = "tls"
	defaultProfile      = "default"
	iosScheduleTimeout  = 48 * time.Hour
	iosExecutionTimeout = 2 * time.Hour
	maxCapturedLogBytes = 8 << 20
	previewBytes        = 4096
	defaultCommandLimit = 1 * time.Hour
)

type iosFactoryInput struct {
	Message string `json:"message,omitempty"`
}

type iosPackageArtifact struct {
	Message string `json:"message"`
	Source  string `json:"source"`
}

type iosJobInput struct {
	Command    string `json:"command"`
	WorkingDir string `json:"working_dir,omitempty"`
}

type iosJobResult struct {
	JobID           string    `json:"job_id"`
	State           string    `json:"state"`
	Stage           string    `json:"stage"`
	Stdout          string    `json:"stdout"`
	Stderr          string    `json:"stderr"`
	StdoutBytes     int64     `json:"stdout_bytes"`
	StderrBytes     int64     `json:"stderr_bytes"`
	ExitStatus      *int      `json:"exit_status"`
	OutputTruncated bool      `json:"output_truncated"`
	Error           string    `json:"error,omitempty"`
	ArtifactDir     string    `json:"artifact_dir"`
	XcodeVersion    string    `json:"xcode_version,omitempty"`
	FinishedAt      time.Time `json:"finished_at"`
}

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

func newInstrumentor(ctx context.Context) (*hatchetotel.Instrumentor, error) {
	var traceOptions []hatchetotel.InstrumentorOption
	if endpoint := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"); endpoint != "" {
		exporter, err := otlptracegrpc.New(ctx, otlptracegrpc.WithEndpointURL(endpoint))
		if err != nil {
			return nil, fmt.Errorf("create external OpenTelemetry exporter: %w", err)
		}
		provider := sdktrace.NewTracerProvider(
			sdktrace.WithResource(resource.NewSchemaless(
				attribute.String("service.name", "hatchery-ios"),
				attribute.String("deployment.environment.name", "mac"),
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
	if err := configureHatchetEnv(); err != nil {
		return err
	}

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

	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	iosConcurrency := hatchet.WithConcurrency(&hatchet.Concurrency{
		Expression:    "'macos-ios'",
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	})

	smoke := client.NewWorkflow("ios-software-factory")
	generate := smoke.NewTask("generate", func(ctx hatchet.Context, input iosFactoryInput) (iosPackageArtifact, error) {
		msg := strings.TrimSpace(input.Message)
		if msg == "" {
			msg = "Hello from the macOS iOS software factory!"
		}
		ctx.Log("Generating SwiftUI iOS package source")
		source := fmt.Sprintf(`import SwiftUI

public struct FactoryBannerView: View {
    public let message: String = %q

    public init() {}

    public var body: some View {
        Text(message)
            .font(.headline)
            .padding()
    }
}
`, msg)
		ctx.Log("Generated SwiftUI iOS source")
		return iosPackageArtifact{Message: msg, Source: source}, nil
	}, hatchet.WithScheduleTimeout(iosScheduleTimeout))

	smoke.NewTask("xcode-build", func(ctx hatchet.Context, _ iosFactoryInput) (iosJobResult, error) {
		var pkg iosPackageArtifact
		if err := ctx.ParentOutput(generate, &pkg); err != nil {
			return iosJobResult{}, fmt.Errorf("read generate output: %w", err)
		}
		return runIOSSmokeBuild(ctx, pkg)
	}, hatchet.WithParents(generate),
		hatchet.WithScheduleTimeout(iosScheduleTimeout),
		hatchet.WithExecutionTimeout(iosExecutionTimeout),
		iosConcurrency,
	)

	sandbox := client.NewStandaloneTask("ios-sandbox-job", func(ctx hatchet.Context, input iosJobInput) (iosJobResult, error) {
		if strings.TrimSpace(input.Command) == "" {
			return iosJobResult{}, errors.New("command is required")
		}
		return runIOSCommand(ctx, input)
	}, hatchet.WithScheduleTimeout(iosScheduleTimeout),
		hatchet.WithExecutionTimeout(iosExecutionTimeout),
		iosConcurrency,
	)

	worker, err := client.NewWorker(workerName, hatchet.WithWorkflows(smoke, sandbox))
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

func runIOSSmokeBuild(ctx hatchet.Context, pkg iosPackageArtifact) (iosJobResult, error) {
	base, err := jobsBaseDir()
	if err != nil {
		return iosJobResult{}, err
	}
	jobID := ctx.WorkflowRunId()
	jobDir := filepath.Join(base, jobID)
	srcDir := filepath.Join(jobDir, "workspace", "HelloIOS")
	if err := os.MkdirAll(filepath.Join(srcDir, "Sources", "HelloIOS"), 0750); err != nil {
		return iosJobResult{}, err
	}

	packageSwift := `// swift-tools-version: 5.9
import PackageDescription

let package = Package(
    name: "HelloIOS",
    platforms: [.iOS(.v17)],
    products: [
        .library(name: "HelloIOS", targets: ["HelloIOS"])
    ],
    targets: [
        .target(name: "HelloIOS")
    ]
)
`
	if err := os.WriteFile(filepath.Join(srcDir, "Package.swift"), []byte(packageSwift), 0600); err != nil {
		return iosJobResult{}, err
	}
	if err := os.WriteFile(filepath.Join(srcDir, "Sources", "HelloIOS", "FactoryBannerView.swift"), []byte(pkg.Source), 0600); err != nil {
		return iosJobResult{}, err
	}

	derivedData := filepath.Join(jobDir, "DerivedData")
	cmd := fmt.Sprintf(
		"xcodebuild build -scheme HelloIOS -destination 'generic/platform=iOS Simulator' -derivedDataPath %q CODE_SIGNING_ALLOWED=NO",
		derivedData,
	)
	ctx.Log(fmt.Sprintf("Building HelloIOS for iOS Simulator in %s", srcDir))
	return executeMacCommand(ctx, jobID, jobDir, srcDir, "xcode-build", cmd)
}

func runIOSCommand(ctx hatchet.Context, input iosJobInput) (iosJobResult, error) {
	base, err := jobsBaseDir()
	if err != nil {
		return iosJobResult{}, err
	}
	jobID := ctx.WorkflowRunId()
	jobDir := filepath.Join(base, jobID)
	workDir := filepath.Join(jobDir, "workspace")
	if err := os.MkdirAll(workDir, 0750); err != nil {
		return iosJobResult{}, err
	}
	if input.WorkingDir != "" {
		resolved, err := validateWorkingDir(input.WorkingDir)
		if err != nil {
			return iosJobResult{}, err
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

func executeMacCommand(ctx hatchet.Context, jobID, jobDir, workDir, stage, command string) (iosJobResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, defaultCommandLimit)
	defer cancel()

	stdoutFile, err := os.OpenFile(filepath.Join(jobDir, "stdout.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600) //nolint:gosec // jobDir is created under jobsBaseDir with validated run ID
	if err != nil {
		return iosJobResult{}, err
	}
	defer func() { _ = stdoutFile.Close() }()

	stderrFile, err := os.OpenFile(filepath.Join(jobDir, "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600) //nolint:gosec // jobDir is created under jobsBaseDir with validated run ID
	if err != nil {
		return iosJobResult{}, err
	}
	defer func() { _ = stderrFile.Close() }()

	outCapture := &boundedLogWriter{file: stdoutFile, limit: maxCapturedLogBytes}
	errCapture := &boundedLogWriter{file: stderrFile, limit: maxCapturedLogBytes}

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

	result := iosJobResult{
		JobID:           jobID,
		State:           "completed",
		Stage:           stage,
		Stdout:          hatchetPreview(outCapture.preview()),
		Stderr:          hatchetPreview(errCapture.preview()),
		StdoutBytes:     outCapture.written,
		StderrBytes:     errCapture.written,
		OutputTruncated: outCapture.truncated || errCapture.truncated,
		ArtifactDir:     jobDir,
		XcodeVersion:    detectXcodeVersion(),
		FinishedAt:      time.Now().UTC(),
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

func applyRunError(runCtx context.Context, runErr error, result *iosJobResult) {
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
		result.Error = fmt.Sprintf("command exceeded %s time limit", defaultCommandLimit)
	case errors.Is(runCtx.Err(), context.Canceled):
		result.State = "cancelled"
		result.Error = "job was cancelled"
	default:
		result.State = "failed"
		result.Error = runErr.Error()
	}
}

type boundedLogWriter struct {
	file      *os.File
	limit     int64
	written   int64
	truncated bool
	tailBuf   bytes.Buffer
}

func (w *boundedLogWriter) Write(p []byte) (int, error) {
	if w.written < w.limit {
		keep := min(int64(len(p)), w.limit-w.written)
		if _, err := w.file.Write(p[:keep]); err != nil {
			return 0, err
		}
		w.written += keep
		if keep < int64(len(p)) {
			w.truncated = true
		}
	} else {
		w.truncated = true
	}

	// Keep the last previewBytes for Hatchet dashboard previews.
	if len(p) >= previewBytes {
		w.tailBuf.Reset()
		w.tailBuf.Write(p[len(p)-previewBytes:])
	} else {
		if overflow := w.tailBuf.Len() + len(p) - previewBytes; overflow > 0 {
			w.tailBuf.Next(overflow)
		}
		w.tailBuf.Write(p)
	}
	return len(p), nil
}

func (w *boundedLogWriter) preview() string {
	return w.tailBuf.String()
}

func hatchetPreview(output string) string {
	if strings.ContainsRune(output, 0) {
		return "[Binary output in the saved log]"
	}
	return output
}

var _ io.Writer = (*boundedLogWriter)(nil)
