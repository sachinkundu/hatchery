package main

import (
	"net/http"
	"path/filepath"
	"testing"

	"hatchery/internal/linear"
	"hatchery/internal/models"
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
