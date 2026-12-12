package main

import (
	"context"
	"encoding/json"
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

	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/trajectory"
)

func TestNewDevFlowRuntimeModelsAndEnvWiring(t *testing.T) {
	t.Setenv("HATCHERY_PROJECTS_FILE", "")
	t.Setenv("LINEAR_CLIENT_ID", "")
	t.Setenv("LINEAR_CLIENT_SECRET", "")
	t.Setenv("FORGEJO_TOKEN", "test-token")

	t.Run("defaults to prod and DefaultModelsFile when env unset", func(t *testing.T) {
		t.Setenv("HATCHERY_ENV", "")
		t.Setenv(models.EnvModelsFile, "")

		rt, err := newDevFlowRuntime(nil, &http.Client{}, nil)
		if err != nil {
			t.Fatalf("newDevFlowRuntime: %v", err)
		}
		if rt.workerEnv != linear.EnvProd {
			t.Fatalf("workerEnv = %q, want %q", rt.workerEnv, linear.EnvProd)
		}
		if rt.modelsFile != models.DefaultModelsFile {
			t.Fatalf("modelsFile = %q, want %q", rt.modelsFile, models.DefaultModelsFile)
		}
	})

	t.Run("honors HATCHERY_ENV=staging and custom HATCHERY_MODELS_FILE", func(t *testing.T) {
		customPath := filepath.Join(t.TempDir(), "custom-models.json")
		t.Setenv("HATCHERY_ENV", "staging")
		t.Setenv(models.EnvModelsFile, "  "+customPath+"  ")

		rt, err := newDevFlowRuntime(nil, &http.Client{}, nil)
		if err != nil {
			t.Fatalf("newDevFlowRuntime: %v", err)
		}
		if rt.workerEnv != linear.EnvStaging {
			t.Fatalf("workerEnv = %q, want %q", rt.workerEnv, linear.EnvStaging)
		}
		if rt.modelsFile != customPath {
			t.Fatalf("modelsFile = %q, want %q", rt.modelsFile, customPath)
		}
	})

	t.Run("zero-value devFlowRuntime stays deterministic on built-in all-ultra fallback", func(t *testing.T) {
		t.Setenv(models.EnvModelsFile, "")
		var rt devFlowRuntime
		cfg, err := rt.loadModelsConfig()
		if err != nil {
			t.Fatalf("loadModelsConfig: %v", err)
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
	rt := devFlowRuntime{
		sandbox:       httpSandboxRunner{client: sandboxHTTP},
		tracer:        tp.Tracer("hatchery-test"),
		trajectoryDir: trajDir,
	}

	hctx := newFakeHatchetContext(context.Background(), runID)
	res, err := runStandaloneSandboxJob(hctx, sandboxHTTP, rt, workspaceInput{
		Command:     `opencode run --standalone --format json --auto --archived --model "$HATCHERY_MODEL" "hello"`,
		Stage:       "mel-smoke",
		Cycle:       1,
		Model:       "melious/glm-5.3",
		Credentials: []string{microvm.CredentialMelious},
	})
	if err != nil || res.State != "completed" {
		t.Fatalf("runStandaloneSandboxJob(melious) = (%+v, %v)", res, err)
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

	if !looksLikeAgentTrajectoryStream(`{"type":"step_start","sessionID":"ses_partial"}`) {
		t.Fatal("expected OpenCode JSONL line with sessionID+type to be detected")
	}
	if looksLikeAgentTrajectoryStream("plain text output without json") {
		t.Fatal("plain text output must not be detected as trajectory stream")
	}
}

func TestRuntimeTriggerConstructorsAndExtractWorkflowRunID(t *testing.T) {
	if id, err := extractWorkflowRunID(nil, nil); err != nil || id != "" {
		t.Fatalf("extractWorkflowRunID(nil, nil) = (%q, %v), want (\"\", nil)", id, err)
	}

	if newDevFlowTrigger(nil) != nil ||
		newBugFlowTrigger(nil) != nil ||
		newEpicReconcileTrigger(nil) != nil ||
		newExploratoryFlowTrigger(nil) != nil {
		t.Fatal("expected nil triggers when Hatchet client is nil")
	}

	client := newTestHatchetClient(t)
	t.Setenv("HATCHERY_PROJECTS_FILE", "")
	t.Setenv("LINEAR_CLIENT_ID", "")
	t.Setenv("LINEAR_CLIENT_SECRET", "")
	t.Setenv("FORGEJO_TOKEN", "test-token")
	t.Setenv("HATCHERY_ENV", "staging")

	rt, err := newDevFlowRuntime(client, &http.Client{}, nil)
	if err != nil {
		t.Fatalf("newDevFlowRuntime(non-nil client): %v", err)
	}
	if rt.triggerDevFlow == nil || rt.triggerBugFlow == nil || rt.triggerEpicReconcile == nil || rt.triggerExploratoryFlow == nil {
		t.Fatal("expected all workflow triggers to be wired when Hatchet client is non-nil")
	}
	sr, ok := rt.sandbox.(httpSandboxRunner)
	if !ok || sr.tenantEnv != linear.EnvStaging {
		t.Fatalf("expected httpSandboxRunner with tenantEnv=%q, got %#v", linear.EnvStaging, rt.sandbox)
	}
}
