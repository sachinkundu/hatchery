package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"hatchery/internal/doctor"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/trajectory"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

type rewriteHostTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (r *rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = r.target.Scheme
	clone.URL.Host = r.target.Host
	return r.base.RoundTrip(clone)
}

func TestNewDevFlowRuntimeModelsAndEnvWiring(t *testing.T) {
	t.Setenv("HATCHERY_PROJECTS_FILE", "")
	t.Setenv("LINEAR_CLIENT_ID", "")
	t.Setenv("LINEAR_CLIENT_SECRET", "")
	t.Setenv("FORGEJO_TOKEN", "test-token")

	t.Run("defaults to prod and DefaultModelsFile when env unset", func(t *testing.T) {
		t.Setenv("HATCHERY_ENV", "")
		t.Setenv(models.EnvModelsFile, "")

		rt, err := newWorkerRuntime(nil, &http.Client{}, nil)
		if err != nil {
			t.Fatalf("newWorkerRuntime: %v", err)
		}
		if rt.WorkerEnv != linear.EnvProd {
			t.Fatalf("WorkerEnv = %q, want %q", rt.WorkerEnv, linear.EnvProd)
		}
		if rt.ModelsFile != models.DefaultModelsFile {
			t.Fatalf("ModelsFile = %q, want %q", rt.ModelsFile, models.DefaultModelsFile)
		}
		if rt.EvalGate == nil {
			t.Fatal("expected EvalGate to be wired")
		}
	})

	t.Run("honors HATCHERY_ENV=staging and custom HATCHERY_MODELS_FILE", func(t *testing.T) {
		customPath := filepath.Join(t.TempDir(), "custom-models.json")
		t.Setenv("HATCHERY_ENV", "staging")
		t.Setenv(models.EnvModelsFile, "  "+customPath+"  ")

		rt, err := newWorkerRuntime(nil, &http.Client{}, nil)
		if err != nil {
			t.Fatalf("newWorkerRuntime: %v", err)
		}
		if rt.WorkerEnv != linear.EnvStaging {
			t.Fatalf("WorkerEnv = %q, want %q", rt.WorkerEnv, linear.EnvStaging)
		}
		if rt.ModelsFile != customPath {
			t.Fatalf("ModelsFile = %q, want %q", rt.ModelsFile, customPath)
		}
	})

	t.Run("zero-value Runtime stays deterministic on built-in all-ultra fallback", func(t *testing.T) {
		t.Setenv(models.EnvModelsFile, "")
		var rt workflowrt.Runtime
		cfg, err := rt.LoadModelsConfig()
		if err != nil {
			t.Fatalf("LoadModelsConfig: %v", err)
		}
		if got := cfg.Envs[models.EnvProd].ActiveProfile; got != models.ProfileAllUltra {
			t.Fatalf("zero-value active_profile = %q, want %q", got, models.ProfileAllUltra)
		}
	})
}

func TestStandaloneSandboxJobMeliousTelemetry(t *testing.T) {
	runID := "44444444-4444-4444-4444-444444444444"
	openCodeOut := strings.Join([]string{
		`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_sb_mel_1"}`,
		`{"type":"text","timestamp":1710000001000,"sessionID":"ses_sb_mel_1","part":{"id":"p1","type":"text","text":"standalone ok"}}`,
		`{"type":"step_finish","timestamp":1710000001500,"sessionID":"ses_sb_mel_1","part":{"id":"p2","type":"step-finish","reason":"stop","tokens":{"input":120,"output":18}}}`,
	}, "\n")

	runnerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/artifacts/stdout.log") {
			_, _ = w.Write([]byte(openCodeOut))
			return
		}
		code := 0
		now := time.Now().UTC()
		_ = json.NewEncoder(w).Encode(microvm.Result{
			ID:          runID + "-mel-smoke-1",
			State:       "completed",
			Stage:       "mel-smoke",
			Stdout:      "preview",
			StdoutBytes: int64(len(openCodeOut)),
			ExitStatus:  &code,
			ArtifactDir: "/var/lib/jobs/mel",
			CreatedAt:   now,
			FinishedAt:  &now,
		})
	}))
	defer runnerSrv.Close()
	targetURL, _ := url.Parse(runnerSrv.URL)
	sandboxHTTP := &http.Client{
		Transport: &rewriteHostTransport{target: targetURL, base: http.DefaultTransport},
	}

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	trajDir := t.TempDir()
	rt := workflowrt.Runtime{
		Sandbox:       workflowrt.HTTPSandboxRunner{Client: sandboxHTTP},
		Tracer:        tp.Tracer("hatchery-test"),
		TrajectoryDir: trajDir,
	}

	hctx := flowtest.NewFakeHatchetContext(context.Background(), runID)
	res, err := workflowrt.RunStandaloneSandboxJob(hctx, sandboxHTTP, rt, workflowrt.WorkspaceInput{
		Command:     `opencode run --standalone --format json --auto --archived --model "$HATCHERY_MODEL" "hello"`,
		Stage:       "mel-smoke",
		Cycle:       1,
		Model:       "melious/glm-5.3",
		Credentials: []string{microvm.CredentialMelious},
	})
	if err != nil || res.State != "completed" {
		t.Fatalf("RunStandaloneSandboxJob(melious) = (%+v, %v)", res, err)
	}

	rawATIF, err := os.ReadFile(filepath.Join(trajDir, runID+"-mel-smoke-1.atif.json"))
	if err != nil {
		t.Fatalf("read ATIF file: %v", err)
	}
	var doc trajectory.ATIF
	if err := json.Unmarshal(rawATIF, &doc); err != nil {
		t.Fatalf("unmarshal ATIF: %v", err)
	}
	if doc.Agent.Name != "opencode" || doc.Agent.ModelName != "melious/glm-5.3" {
		t.Fatalf("unexpected standalone ATIF Agent: %+v", doc.Agent)
	}

	var foundOpenCodeSpan bool
	for _, sp := range memExp.GetSpans() {
		if sp.Name == "opencode.mel-smoke" {
			foundOpenCodeSpan = true
		}
	}
	if !foundOpenCodeSpan {
		t.Fatalf("missing opencode.mel-smoke span in %d spans", len(memExp.GetSpans()))
	}

	if !workflowrt.LooksLikeAgentTrajectoryStream(`{"type":"step_start","sessionID":"ses_partial"}`) {
		t.Fatal("expected OpenCode JSONL line with sessionID+type to be detected")
	}
	if workflowrt.LooksLikeAgentTrajectoryStream("plain text output without json") {
		t.Fatal("plain text output must not be detected as trajectory stream")
	}
}

func TestRuntimeTriggerConstructorsAndRegisterAllWorkflows(t *testing.T) {
	if id, err := workflowrt.ExtractWorkflowRunID(nil, nil); err != nil || id != "" {
		t.Fatalf("ExtractWorkflowRunID(nil, nil) = (%q, %v), want (\"\", nil)", id, err)
	}

	if workflowrt.NewDevFlowTrigger(nil) != nil ||
		workflowrt.NewBugFlowTrigger(nil) != nil ||
		workflowrt.NewEpicReconcileTrigger(nil) != nil ||
		workflowrt.NewExploratoryFlowTrigger(nil) != nil {
		t.Fatal("expected nil triggers when Hatchet client is nil")
	}

	client := flowtest.NewTestHatchetClient(t)
	t.Setenv("HATCHERY_PROJECTS_FILE", "")
	t.Setenv("LINEAR_CLIENT_ID", "")
	t.Setenv("LINEAR_CLIENT_SECRET", "")
	t.Setenv("FORGEJO_TOKEN", "test-token")
	t.Setenv("HATCHERY_ENV", "staging")

	rt, err := newWorkerRuntime(client, &http.Client{}, nil)
	if err != nil {
		t.Fatalf("newWorkerRuntime(non-nil client): %v", err)
	}
	if rt.TriggerDevFlow == nil || rt.TriggerBugFlow == nil || rt.TriggerEpicReconcile == nil || rt.TriggerExploratoryFlow == nil {
		t.Fatal("expected all workflow triggers to be wired when Hatchet client is non-nil")
	}
	sr, ok := rt.Sandbox.(workflowrt.HTTPSandboxRunner)
	if !ok || sr.TenantEnv != linear.EnvStaging {
		t.Fatalf("expected HTTPSandboxRunner with TenantEnv=%q, got %#v", linear.EnvStaging, rt.Sandbox)
	}

	all := registerAllWorkflows(client, rt)
	if len(all) != 8 {
		t.Fatalf("registerAllWorkflows count = %d, want 8", len(all))
	}
}

func TestRunCLINoArgsRunsWorker(t *testing.T) {
	called := false
	var stdout, stderr bytes.Buffer
	code := runCLI(context.Background(), nil, &stdout, &stderr, false, func(context.Context) error {
		called = true
		return nil
	}, doctor.Deps{})
	if code != 0 || !called {
		t.Fatalf("code=%d called=%t, want 0 and true", code, called)
	}

	stderr.Reset()
	code = runCLI(context.Background(), nil, &stdout, &stderr, false, func(context.Context) error {
		return errors.New("boom")
	}, doctor.Deps{})
	if code != 1 || !strings.Contains(stderr.String(), "boom") {
		t.Fatalf("code=%d stderr=%q, want 1 and boom", code, stderr.String())
	}
}

func TestRunCLIUnknownSubcommand(t *testing.T) {
	workerCalled := false
	var stdout, stderr bytes.Buffer
	code := runCLI(context.Background(), []string{"unknown"}, &stdout, &stderr, false, func(context.Context) error {
		workerCalled = true
		return nil
	}, doctor.Deps{})
	if code != 1 || workerCalled || !strings.Contains(stderr.String(), "unknown subcommand") {
		t.Fatalf("code=%d workerCalled=%t stderr=%q", code, workerCalled, stderr.String())
	}
}

func TestRunCLIDoctorHelpAndMissingProject(t *testing.T) {
	neverWorker := func(context.Context) error {
		t.Fatal("worker must not be started for doctor subcommand")
		return nil
	}

	t.Run("help exits 0", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI(context.Background(), []string{"doctor", "--help"}, &stdout, &stderr, false, neverWorker, doctor.Deps{})
		if code != 0 || !strings.Contains(stderr.String(), "Usage: hatchery doctor <project>") {
			t.Fatalf("code=%d stderr=%q, want 0 with usage", code, stderr.String())
		}
	})

	t.Run("missing project arg exits 1", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI(context.Background(), []string{"doctor", "--json"}, &stdout, &stderr, false, neverWorker, doctor.Deps{})
		if code != 1 || !strings.Contains(stderr.String(), "expected exactly one <project>") {
			t.Fatalf("code=%d stderr=%q, want 1 with missing project error", code, stderr.String())
		}
	})
}

func TestRunCLIDoctorExitCodesAndFlagOrder(t *testing.T) {
	neverWorker := func(context.Context) error {
		t.Fatal("worker must not be started for doctor subcommand")
		return nil
	}

	projects := map[string]linear.ProjectConfig{
		"demo": {
			GitProvider: "forgejo",
			GitRemote:   "https://forgejo.example/sachin/demo.git",
			Repo:        "sachin/demo",
			BaseBranch:  "main",
		},
	}
	deps := doctor.Deps{
		LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return projects, nil },
	}

	t.Run("passing run with flags after project returns 0 and valid JSON", func(t *testing.T) {
		repoDir := t.TempDir()
		var stdout, stderr bytes.Buffer
		code := runCLI(
			context.Background(),
			[]string{"doctor", "demo", "--json", "--repo-dir", repoDir, "--skip-control-plane", "--skip-worker"},
			&stdout, &stderr, false, neverWorker, deps,
		)
		if code != 0 {
			t.Fatalf("code=%d stderr=%q stdout=%q, want 0", code, stderr.String(), stdout.String())
		}
		var rep doctor.Report
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
		}
		if !rep.Passed || rep.Project != "demo" || rep.Platform != "default" {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("failing run with flags before project returns 1", func(t *testing.T) {
		repoDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repoDir, ".hatchery"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, ".hatchery", "config.yaml"), []byte("bad_key: 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := runCLI(
			context.Background(),
			[]string{"doctor", "--repo-dir", repoDir, "--skip-control-plane", "--skip-worker", "demo"},
			&stdout, &stderr, false, neverWorker, deps,
		)
		if code != 1 {
			t.Fatalf("code=%d, want 1\nstdout=%s\nstderr=%s", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "[FAIL]") || !strings.Contains(stdout.String(), "Result: FAILED") {
			t.Fatalf("expected [FAIL] summary in stdout:\n%s", stdout.String())
		}
	})
}
