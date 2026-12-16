package compound

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"hatchery/internal/workflowrt"
)

func TestComputeEvalBaseInputsSHA256MatchesShellScript(t *testing.T) {
	evalsDir, err := filepath.Abs("../../../evals")
	if err != nil {
		t.Fatal(err)
	}
	scriptPath, err := filepath.Abs("../../../deploy/ensure-eval-base.sh")
	if err != nil {
		t.Fatal(err)
	}

	goSHA, err := computeEvalBaseInputsSHA256(evalsDir)
	if err != nil {
		t.Fatalf("computeEvalBaseInputsSHA256: %v", err)
	}
	out, err := exec.Command(scriptPath, "--print-inputs-sha", "--evals-dir", evalsDir).CombinedOutput()
	if err != nil {
		t.Fatalf("ensure-eval-base.sh --print-inputs-sha failed: %v\n%s", err, out)
	}
	shellSHA := strings.TrimSpace(string(out))
	if goSHA != shellSHA {
		t.Fatalf("Go inputs sha256 (%s) != ensure-eval-base.sh (%s)", goSHA, shellSHA)
	}
}

func TestPreflightLocalHarborCompareRejectsStaleEvalBaseImage(t *testing.T) {
	baseDir := t.TempDir()
	candDir := t.TempDir()
	for _, root := range []string{baseDir, candDir} {
		taskDir := filepath.Join(root, "evals", "tasks", "task-1")
		if err := os.MkdirAll(filepath.Join(taskDir, "environment"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "task.toml"), []byte("version = \"1.0\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "environment", "Dockerfile"), []byte("FROM hatchery-eval-base:go1.26\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	evalsRoot := t.TempDir()
	py := filepath.Join(evalsRoot, ".venv", "bin", "python")
	runPy := filepath.Join(evalsRoot, "runner", "run_suite.py")
	dockerfile := filepath.Join(evalsRoot, "docker", "Dockerfile.eval-base")
	helper := filepath.Join(evalsRoot, "hatchery_evals", "verifiers.py")
	for _, p := range []string{py, runPy, dockerfile, helper} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(py, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runPy, []byte("# stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dockerfile, []byte("FROM golang:1.26-bookworm\nCOPY hatchery_evals/verifiers.py /opt/hatchery-evals/hatchery_evals/verifiers.py\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helper, []byte("OK = True\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wantSHA, err := computeEvalBaseInputsSHA256(evalsRoot)
	if err != nil {
		t.Fatalf("computeEvalBaseInputsSHA256: %v", err)
	}

	origInspect := harborDockerInspectFn
	origLabel := harborDockerLabelFn
	t.Cleanup(func() {
		harborDockerInspectFn = origInspect
		harborDockerLabelFn = origLabel
	})
	harborDockerInspectFn = func(_ context.Context, _ string) error { return nil }

	req := workflowrt.HarborEvalGateRequest{
		Repo:               "sachin/polestr",
		EvalTasksDir:       "evals/tasks",
		RequireTargetTasks: true,
	}

	// Missing label (<unlabeled>) must fail fast.
	harborDockerLabelFn = func(_ context.Context, _, _ string) (string, error) { return "", nil }
	err = preflightLocalHarborCompare(context.Background(), py, runPy, baseDir, candDir, "", req)
	if err == nil || !strings.Contains(err.Error(), "is stale") || !strings.Contains(err.Error(), "<unlabeled>") {
		t.Fatalf("expected stale unlabeled preflight error, got %v", err)
	}

	// Mismatched label must fail fast.
	harborDockerLabelFn = func(_ context.Context, _, _ string) (string, error) { return "000000000000deadbeef", nil }
	err = preflightLocalHarborCompare(context.Background(), py, runPy, baseDir, candDir, "", req)
	if err == nil || !strings.Contains(err.Error(), "is stale") || !strings.Contains(err.Error(), "000000000000") {
		t.Fatalf("expected stale mismatch preflight error, got %v", err)
	}

	// Matching label passes preflight.
	harborDockerLabelFn = func(_ context.Context, _, _ string) (string, error) { return wantSHA, nil }
	if err := preflightLocalHarborCompare(context.Background(), py, runPy, baseDir, candDir, "", req); err != nil {
		t.Fatalf("expected preflight success with matching inputs label, got %v", err)
	}
}
