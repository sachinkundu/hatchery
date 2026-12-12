package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"hatchery/internal/cockpit"
	"hatchery/internal/linear"
	"hatchery/internal/models"
	"hatchery/internal/trajectory"
)

const (
	demoStreamTickInterval = 3 * time.Second
	demoRunSAC342          = "demo-prod-sac-342"
	demoRunSAC339          = "demo-prod-sac-339"
	demoRunSAC345          = "demo-prod-sac-345"
	demoRunSAC346          = "demo-prod-sac-346"
	demoRunSAC348          = "demo-prod-sac-348"
	demoRunSAC341          = "demo-prod-sac-341"
	demoRunFeedbackSAC472  = "demo-prod-feedback-sac-472"
	demoRunStagingSAC450   = "demo-staging-sac-450"
	demoRunStagingSAC448   = "demo-staging-sac-448"
)

var errDemoRunNotFound = errors.New("demo: run not found")

type demoBackend struct {
	store      *cockpit.Store
	streams    *demoStreamHub
	modelsFile string
	cleanup    func()
}

type demoTenantClient struct {
	env     string
	baseNow func() time.Time
	builder func(now time.Time) []cockpit.RawRun
}

func (c *demoTenantClient) ListRuns(_ context.Context, _ time.Time) ([]cockpit.RawRun, error) {
	return c.builder(c.baseNow()), nil
}

func (c *demoTenantClient) GetRun(_ context.Context, runID string) (cockpit.RawRun, error) {
	for _, run := range c.builder(c.baseNow()) {
		if run.RunID == runID {
			return run, nil
		}
	}
	return cockpit.RawRun{}, fmt.Errorf("%w: %s (%s)", errDemoRunNotFound, runID, c.env)
}

func newDemoBackend(modelsFile string, tickInterval time.Duration) (*demoBackend, error) {
	resolvedModelsFile, cleanup, err := prepareDemoModelsFile(modelsFile)
	if err != nil {
		return nil, err
	}
	nowFn := func() time.Time { return time.Now().UTC() }

	prodClient := &demoTenantClient{
		env:     cockpit.EnvProd,
		baseNow: nowFn,
		builder: buildDemoProdRuns,
	}
	stagingClient := &demoTenantClient{
		env:     cockpit.EnvStaging,
		baseNow: nowFn,
		builder: buildDemoStagingRuns,
	}

	store := cockpit.NewStore(cockpit.StoreConfig{
		ProdClient:      prodClient,
		StagingClient:   stagingClient,
		ProdProjects:    buildDemoProdProjects(),
		StagingProjects: buildDemoStagingProjects(),
		Now:             nowFn,
	})

	if tickInterval <= 0 {
		tickInterval = demoStreamTickInterval
	}
	streams := newDemoStreamHub(nowFn, tickInterval)

	return &demoBackend{
		store:      store,
		streams:    streams,
		modelsFile: resolvedModelsFile,
		cleanup:    cleanup,
	}, nil
}

func prepareDemoModelsFile(existingPath string) (string, func(), error) {
	if trimmed := strings.TrimSpace(existingPath); trimmed != "" {
		return trimmed, func() {}, nil
	}
	dir, err := os.MkdirTemp("", "hatchery-ui-demo-*")
	if err != nil {
		return "", nil, fmt.Errorf("create demo models temp dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "models.json")

	cfg := models.DefaultConfig()
	ensureAllMeliousProfile(&cfg)
	if _, err := models.SaveAtomic(path, cfg, 0); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("initialize demo models.json: %w", err)
	}
	return path, cleanup, nil
}

func buildDemoProdProjects() map[string]linear.ProjectConfig {
	projects := make(map[string]linear.ProjectConfig, 104)
	projects["hatchery"] = linear.ProjectConfig{
		Repo:       "hatchery",
		CodeRunner: "firecracker",
		Env:        linear.EnvProd,
	}
	projects["polestr"] = linear.ProjectConfig{
		Repo:       "polestr",
		CodeRunner: "macos",
		Env:        linear.EnvProd,
	}
	projects["hatchery-test"] = linear.ProjectConfig{
		Repo:       "hatchery-test",
		CodeRunner: "firecracker",
		Env:        linear.EnvProd,
	}
	projects["hatchery-ios-test"] = linear.ProjectConfig{
		Repo:       "hatchery-ios-test",
		CodeRunner: "macos",
		Env:        linear.EnvProd,
	}

	domains := []string{
		"auth", "billing", "catalog", "checkout", "dispatch",
		"events", "gateway", "identity", "ledger", "notify",
		"orders", "payments", "pricing", "search", "shipping",
		"telemetry", "vault", "webhooks", "workflows", "analytics",
	}
	suffixes := []string{"api", "worker", "service", "sync", "edge"}
	idx := 0
	for _, domain := range domains {
		for _, suffix := range suffixes {
			idx++
			name := fmt.Sprintf("%s-%s", domain, suffix)
			runner := "firecracker"
			if idx%10 == 0 {
				runner = "macos"
			}
			projects[name] = linear.ProjectConfig{
				Repo:       "voxdez/" + name,
				CodeRunner: runner,
				Env:        linear.EnvProd,
			}
		}
	}
	return projects
}

func buildDemoStagingProjects() map[string]linear.ProjectConfig {
	return map[string]linear.ProjectConfig{
		"hatchery-test": {
			Repo:       "hatchery-test",
			CodeRunner: "firecracker",
			Env:        linear.EnvStaging,
		},
		"hatchery-ios-test": {
			Repo:       "hatchery-ios-test",
			CodeRunner: "macos",
			Env:        linear.EnvStaging,
		},
		"hatchery": {
			Repo:       "hatchery",
			CodeRunner: "firecracker",
			Env:        linear.EnvStaging,
		},
		"polestr": {
			Repo:       "polestr",
			CodeRunner: "macos",
			Env:        linear.EnvStaging,
		},
	}
}

func buildDemoProdRuns(now time.Time) []cockpit.RawRun {
	return []cockpit.RawRun{
		buildDemoSAC342(now),
		buildDemoSAC339(now),
		buildDemoSAC345(now),
		buildDemoSAC346(now),
		buildDemoSAC348(now),
		buildDemoSAC341(now),
		buildDemoFeedbackSAC472(now),
	}
}

func buildDemoSAC342(now time.Time) cockpit.RawRun {
	started := now.Add(-38 * time.Minute)
	propDone := now.Add(-30 * time.Minute)
	designOpened := now.Add(-24 * time.Minute)
	return cockpit.RawRun{
		RunID:     demoRunSAC342,
		Env:       cockpit.EnvProd,
		Workflow:  "dev-flow",
		Status:    "RUNNING",
		CreatedAt: started,
		StartedAt: &started,
		Input: map[string]any{
			"issue_id":    "SAC-342",
			"issue_url":   "https://linear.app/sachinkundu/issue/SAC-342",
			"repo":        "polestr",
			"title":       "Feature: Implement OAuth refresh token rotation",
			"code_runner": "macos",
		},
		Metadata: map[string]any{
			"awaiting_approval":  "design",
			"proposal_pr_number": 16,
			"proposal_pr_url":    "https://forgejo.example.invalid/sachinkundu/polestr/pulls/16",
			"design_pr_number":   18,
			"design_pr_url":      "https://forgejo.example.invalid/sachinkundu/polestr/pulls/18",
			"pr_opened_at":       designOpened.Format(time.RFC3339),
		},
		Tasks: []cockpit.RawTaskRun{
			{
				TaskID:     "sac342-propose",
				TaskName:   "propose-and-review",
				Status:     "COMPLETED",
				CreatedAt:  started,
				StartedAt:  &started,
				FinishedAt: &propDone,
				Metadata: map[string]any{
					"model":    "ultra/gemini-4-carbon-high",
					"cost_usd": 0.09,
					"tokens":   34000,
				},
			},
			{
				TaskID:    "sac342-design",
				TaskName:  "design-and-review",
				Status:    "RUNNING",
				CreatedAt: propDone,
				StartedAt: &propDone,
				Metadata: map[string]any{
					"model":    "ultra/gemini-4-carbon-high",
					"cost_usd": 0.12,
					"tokens":   48000,
				},
			},
		},
	}
}

func buildDemoSAC339(now time.Time) cockpit.RawRun {
	started := now.Add(-29 * time.Minute)
	reproDone := now.Add(-22 * time.Minute)
	return cockpit.RawRun{
		RunID:     demoRunSAC339,
		Env:       cockpit.EnvProd,
		Workflow:  "bug-flow",
		Status:    "RUNNING",
		CreatedAt: started,
		StartedAt: &started,
		Input: map[string]any{
			"issue_id":    "SAC-339",
			"issue_url":   "https://linear.app/sachinkundu/issue/SAC-339",
			"repo":        "hatchery-ios-test",
			"title":       "Bugfix: Crash on malformed JWT payload",
			"code_runner": "macos",
		},
		Metadata: map[string]any{
			"needs_human":        true,
			"needs_human_reason": "OAuth Expired",
		},
		Tasks: []cockpit.RawTaskRun{
			{
				TaskID:     "sac339-repro",
				TaskName:   "reproduce",
				Status:     "COMPLETED",
				CreatedAt:  started,
				StartedAt:  &started,
				FinishedAt: &reproDone,
				Output: map[string]any{
					"root_cause": "Unchecked base64url padding slice panic on truncated JWT header",
				},
			},
			{
				TaskID:    "sac339-fix",
				TaskName:  "fix-bug",
				Status:    "RUNNING",
				CreatedAt: reproDone,
				StartedAt: &reproDone,
				Metadata: map[string]any{
					"subtitle": "Paused in Fix & Review · Workspace preserved",
				},
			},
		},
	}
}

func buildDemoSAC345(now time.Time) cockpit.RawRun {
	started := now.Add(-(15*time.Minute + 42*time.Second))
	propDone := now.Add(-10 * time.Minute)
	lastHB := now.Add(-1800 * time.Millisecond)

	return cockpit.RawRun{
		RunID:           demoRunSAC345,
		Env:             cockpit.EnvProd,
		Workflow:        "dev-flow",
		Status:          "RUNNING",
		CreatedAt:       started,
		StartedAt:       &started,
		LastHeartbeatAt: &lastHB,
		Input: map[string]any{
			"issue_id":    "SAC-345",
			"issue_url":   "https://linear.app/sachinkundu/issue/SAC-345",
			"repo":        "hatchery",
			"title":       "Per-project Firecracker rootfs overlay & image cache",
			"code_runner": "firecracker",
		},
		Metadata: map[string]any{
			"proposal_pr_number": 41,
			"proposal_pr_url":    "https://forgejo.example.invalid/sachinkundu/hatchery/pulls/41",
			"current_status":     "Reviewing design.md",
		},
		Tasks: []cockpit.RawTaskRun{
			{
				TaskID:     "sac345-propose",
				TaskName:   "propose-and-review",
				Status:     "COMPLETED",
				CreatedAt:  started,
				StartedAt:  &started,
				FinishedAt: &propDone,
				Metadata: map[string]any{
					"steps": []any{
						map[string]any{
							"id":               "prop-draft",
							"title":            "Drafted proposal.md",
							"state":            "done",
							"duration_seconds": 145.0,
							"path":             "openspec/changes/sac-345/proposal.md",
							"model":            "ultra/gemini-4-carbon-high",
						},
						map[string]any{
							"id":               "prop-pr",
							"title":            "Merged [Proposal] PR #41",
							"state":            "done",
							"duration_seconds": 42.0,
						},
					},
				},
			},
			{
				TaskID:    "sac345-design",
				TaskName:  "design-and-review",
				Status:    "RUNNING",
				CreatedAt: propDone,
				StartedAt: &propDone,
				Metadata: map[string]any{
					"steps": buildDemoSAC345DesignSteps(),
				},
			},
		},
	}
}

func buildDemoSAC345DesignSteps() []any {
	return []any{
		map[string]any{
			"id":               "design-draft",
			"title":            "Drafted design.md",
			"state":            "done",
			"duration_seconds": 252.0,
			"path":             "openspec/changes/sac-345/design.md",
			"model":            "ultra/gemini-4-carbon-high",
			"cost_usd":         0.14,
			"tokens":           48000,
		},
		map[string]any{
			"id":       "design-adversary-1",
			"title":    "Adversary Feedback · 6 findings addressed",
			"state":    "done",
			"model":    "melious/glm-5.3",
			"cost_usd": 0.05,
			"tokens":   26000,
			"findings": []any{
				map[string]any{"severity": "high", "path": "internal/rootfs/overlay.go", "message": "Rollback behaviour unspecified if ext4 overlay promotion fails mid-swap."},
				map[string]any{"severity": "high", "path": "internal/rootfs/builder.go", "message": "Disk free-space check (12 GiB minimum) must run before sparse copy."},
				map[string]any{"severity": "medium", "path": "internal/rootfs/cache.go", "message": "Cache invalidation logic missing for stale rootfs images."},
				map[string]any{"severity": "high", "path": "cmd/hatchery-runner/vm.go", "message": "Concurrent VM boots might race on the same base image."},
				map[string]any{"severity": "medium", "path": "internal/rootfs/builder.go", "message": "Missing timeout for image download from registry."},
				map[string]any{"severity": "medium", "path": "internal/rootfs/overlay.go", "message": "Need to handle ENOSPC gracefully during overlay creation."},
			},
		},
		map[string]any{
			"id":               "design-revise",
			"title":            "Revised design.md",
			"state":            "done",
			"duration_seconds": 465.0,
			"lines_added":      92,
			"lines_deleted":    18,
			"model":            "ultra/gemini-4-carbon-high",
			"cost_usd":         0.16,
			"tokens":           52000,
		},
		map[string]any{
			"id":               "design-adversary-2",
			"title":            "Adversary Review — Running now",
			"state":            "active",
			"duration_seconds": 86.0,
			"subtitle":         "step 7",
			"model":            "melious/glm-5.3",
			"cost_usd":         0.03,
			"tokens":           16000,
		},
		map[string]any{
			"id":    "design-open-pr",
			"title": "Open [Design] PR",
			"state": "pending",
		},
	}
}

func buildDemoSAC346(now time.Time) cockpit.RawRun {
	enqueued := now.Add(-(4*time.Minute + 12*time.Second))
	specsDone := enqueued
	return cockpit.RawRun{
		RunID:     demoRunSAC346,
		Env:       cockpit.EnvProd,
		Workflow:  "dev-flow",
		Status:    "QUEUED",
		CreatedAt: enqueued,
		Input: map[string]any{
			"issue_id":    "SAC-346",
			"issue_url":   "https://linear.app/sachinkundu/issue/SAC-346",
			"repo":        "polestr",
			"title":       "Multi-currency VAT export CSV with ECB rates",
			"code_runner": "firecracker",
		},
		Tasks: []cockpit.RawTaskRun{
			{TaskID: "sac346-prop", TaskName: "propose-and-review", Status: "COMPLETED", CreatedAt: enqueued.Add(-20 * time.Minute), FinishedAt: &specsDone},
			{TaskID: "sac346-des", TaskName: "design-and-review", Status: "COMPLETED", CreatedAt: enqueued.Add(-12 * time.Minute), FinishedAt: &specsDone},
			{TaskID: "sac346-specs", TaskName: "specs-and-tasks", Status: "COMPLETED", CreatedAt: enqueued.Add(-6 * time.Minute), FinishedAt: &specsDone},
			{TaskID: "sac346-plan-demo", TaskName: "plan-demo", Status: "COMPLETED", CreatedAt: enqueued.Add(-5 * time.Minute), FinishedAt: &specsDone},
			{TaskID: "sac346-apply", TaskName: "apply-change", Status: "QUEUED", CreatedAt: enqueued},
		},
	}
}

func buildDemoSAC348(now time.Time) cockpit.RawRun {
	enqueued := now.Add(-(1*time.Minute + 5*time.Second))
	return cockpit.RawRun{
		RunID:     demoRunSAC348,
		Env:       cockpit.EnvProd,
		Workflow:  "exploratory-flow",
		Status:    "QUEUED",
		CreatedAt: enqueued,
		Input: map[string]any{
			"repo":               "hatchery-test",
			"title":              "Verify Testing queue (SAC-341) & adversarial QA sweep",
			"code_runner":        "firecracker",
			"verifying_issue_id": "SAC-341",
		},
		Tasks: []cockpit.RawTaskRun{
			{TaskID: "sac348-verify", TaskName: "verify-testing", Status: "QUEUED", CreatedAt: enqueued},
		},
	}
}

func buildDemoSAC341(now time.Time) cockpit.RawRun {
	finished := now.Add(-18 * time.Minute)
	started := finished.Add(-(4*time.Minute + 18*time.Second))
	reproDone := started.Add(75 * time.Second)
	fixDone := reproDone.Add(110 * time.Second)
	return cockpit.RawRun{
		RunID:      demoRunSAC341,
		Env:        cockpit.EnvProd,
		Workflow:   "bug-flow",
		Status:     "COMPLETED",
		CreatedAt:  started,
		StartedAt:  &started,
		FinishedAt: &finished,
		Input: map[string]any{
			"issue_id":    "SAC-341",
			"issue_url":   "https://linear.app/sachinkundu/issue/SAC-341",
			"repo":        "hatchery-test",
			"title":       "Prevent duplicate webhook dispatch on Linear retry burst",
			"code_runner": "firecracker",
		},
		Output: map[string]any{
			"pr_number":   29,
			"pr_url":      "https://forgejo.example.invalid/sachinkundu/hatchery-test/pulls/29",
			"auto_merged": true,
			"final_state": "Testing",
		},
		Tasks: []cockpit.RawTaskRun{
			{
				TaskID:     "sac341-repro",
				TaskName:   "reproduce",
				Status:     "COMPLETED",
				CreatedAt:  started,
				StartedAt:  &started,
				FinishedAt: &reproDone,
				Metadata:   map[string]any{"model": "ultra/gemini-4-neon-high", "cost_usd": 0.04, "tokens": 18000},
			},
			{
				TaskID:     "sac341-fix",
				TaskName:   "fix-bug",
				Status:     "COMPLETED",
				CreatedAt:  reproDone,
				StartedAt:  &reproDone,
				FinishedAt: &fixDone,
				Metadata:   map[string]any{"model": "ultra/gemini-4-neon-high", "cost_usd": 0.05, "tokens": 22000},
			},
			{
				TaskID:     "sac341-review",
				TaskName:   "code-review",
				Status:     "COMPLETED",
				CreatedAt:  fixDone,
				StartedAt:  &fixDone,
				FinishedAt: &finished,
				Metadata:   map[string]any{"model": "melious/glm-5.3", "cost_usd": 0.02, "tokens": 12000},
			},
			{
				TaskID:     "sac341-ci",
				TaskName:   "ci-and-fix",
				Status:     "COMPLETED",
				CreatedAt:  fixDone,
				StartedAt:  &fixDone,
				FinishedAt: &finished,
				Output:     map[string]any{"ci_passed": true},
			},
			{
				TaskID:     "sac341-merge",
				TaskName:   "merge-pr",
				Status:     "COMPLETED",
				CreatedAt:  fixDone,
				StartedAt:  &fixDone,
				FinishedAt: &finished,
			},
		},
	}
}

func buildDemoFeedbackSAC472(now time.Time) cockpit.RawRun {
	finished := now.Add(-32 * time.Minute)
	started := finished.Add(-44 * time.Second)
	ingestDone := started.Add(4 * time.Second)
	triageDone := ingestDone.Add(38 * time.Second)
	return cockpit.RawRun{
		RunID:      demoRunFeedbackSAC472,
		Env:        cockpit.EnvProd,
		Workflow:   "feedback-flow",
		Status:     "COMPLETED",
		CreatedAt:  started,
		StartedAt:  &started,
		FinishedAt: &finished,
		Input: map[string]any{
			"project":       "polestr",
			"source":        "testflight",
			"submission_id": "f47ac10b-58cc-4372-a567-0e02b2c3d479",
			"kind":          "screenshot",
		},
		Output: map[string]any{
			"project":        "polestr",
			"repo":           "polestr",
			"disposition":    "new_bug",
			"title":          "TestFlight: Route elevation chart clips Y-axis labels in Dark Mode",
			"issue_id":       "SAC-472",
			"issue_url":      "https://linear.app/sachinkundu/issue/SAC-472",
			"summary":        "Screenshot confirms Y-axis altitude labels clip at 3-digit values on iPhone 16 Pro.",
			"models_by_role": map[string]any{"feedback_triager": "melious/glm-5.3-flash"},
			"trace":          []any{"ingest:persisted", "triage:new_bug", "linear:Backlog"},
		},
		Tasks: []cockpit.RawTaskRun{
			{
				TaskID:     "sac472-ingest",
				TaskName:   "ingest-and-persist",
				Status:     "COMPLETED",
				CreatedAt:  started,
				StartedAt:  &started,
				FinishedAt: &ingestDone,
			},
			{
				TaskID:     "sac472-triage",
				TaskName:   "triage-submission",
				Status:     "COMPLETED",
				CreatedAt:  ingestDone,
				StartedAt:  &ingestDone,
				FinishedAt: &triageDone,
				Output: map[string]any{
					"disposition": "new_bug",
					"severity":    "medium",
					"cost_usd":    0.01,
					"tokens":      24000,
				},
			},
			{
				TaskID:     "sac472-record",
				TaskName:   "record-triage",
				Status:     "COMPLETED",
				CreatedAt:  triageDone,
				StartedAt:  &triageDone,
				FinishedAt: &finished,
				Output: map[string]any{
					"disposition": "new_bug",
					"issue_id":    "SAC-472",
					"issue_url":   "https://linear.app/sachinkundu/issue/SAC-472",
				},
			},
		},
	}
}

func buildDemoStagingRuns(now time.Time) []cockpit.RawRun {
	started := now.Add(-6 * time.Minute)
	hb := now.Add(-2 * time.Second)
	finished := now.Add(-11 * time.Minute)
	canaryStart := finished.Add(-3 * time.Minute)

	return []cockpit.RawRun{
		{
			RunID:           demoRunStagingSAC450,
			Env:             cockpit.EnvStaging,
			Workflow:        "dev-flow",
			Status:          "RUNNING",
			CreatedAt:       started,
			StartedAt:       &started,
			LastHeartbeatAt: &hb,
			Input: map[string]any{
				"issue_id":    "SAC-450",
				"issue_url":   "https://linear.app/sachinkundu/issue/SAC-450",
				"repo":        "hatchery-ios-test",
				"title":       "Staging canary: iOS Simulator animated demo & SwiftUI motion QA",
				"code_runner": "macos",
			},
			Metadata: map[string]any{
				"proposal_pr_number": 7,
				"proposal_pr_url":    "https://forgejo.example.invalid/sachinkundu/hatchery-ios-test/pulls/7",
				"design_pr_number":   8,
				"design_pr_url":      "https://forgejo.example.invalid/sachinkundu/hatchery-ios-test/pulls/8",
				"pr_number":          9,
				"pr_url":             "https://forgejo.example.invalid/sachinkundu/hatchery-ios-test/pulls/9",
			},
			Tasks: []cockpit.RawTaskRun{
				{TaskID: "stg450-prop", TaskName: "propose-and-review", Status: "COMPLETED", CreatedAt: started},
				{TaskID: "stg450-des", TaskName: "design-and-review", Status: "COMPLETED", CreatedAt: started},
				{TaskID: "stg450-specs", TaskName: "specs-and-tasks", Status: "COMPLETED", CreatedAt: started},
				{TaskID: "stg450-demo", TaskName: "plan-demo", Status: "COMPLETED", CreatedAt: started},
				{
					TaskID:    "stg450-apply",
					TaskName:  "apply-change",
					Status:    "RUNNING",
					CreatedAt: started,
					StartedAt: &started,
					Metadata: map[string]any{
						"model":    "ultra/gemini-4-neon-high",
						"cost_usd": 0.11,
						"tokens":   44000,
					},
				},
			},
		},
		{
			RunID:      demoRunStagingSAC448,
			Env:        cockpit.EnvStaging,
			Workflow:   "bug-flow",
			Status:     "COMPLETED",
			CreatedAt:  canaryStart,
			StartedAt:  &canaryStart,
			FinishedAt: &finished,
			Input: map[string]any{
				"issue_id":    "SAC-448",
				"issue_url":   "https://linear.app/sachinkundu/issue/SAC-448",
				"repo":        "hatchery-test",
				"title":       "Staging canary: verify dual-runner OpenCode verdict parser",
				"code_runner": "firecracker",
			},
			Output: map[string]any{
				"pr_number":   14,
				"pr_url":      "https://forgejo.example.invalid/sachinkundu/hatchery-test/pulls/14",
				"auto_merged": true,
				"final_state": "Testing",
			},
			Tasks: []cockpit.RawTaskRun{
				{TaskID: "stg448-repro", TaskName: "reproduce", Status: "COMPLETED", CreatedAt: canaryStart, FinishedAt: &finished},
				{TaskID: "stg448-fix", TaskName: "fix-bug", Status: "COMPLETED", CreatedAt: canaryStart, FinishedAt: &finished},
				{TaskID: "stg448-merge", TaskName: "merge-pr", Status: "COMPLETED", CreatedAt: canaryStart, FinishedAt: &finished},
			},
		},
	}
}

type demoStreamHub struct {
	mu           sync.Mutex
	nowFn        func() time.Time
	tickInterval time.Duration
	histories    map[string][]StreamRecord
	nextSeq      map[string]int
}

func newDemoStreamHub(nowFn func() time.Time, tickInterval time.Duration) *demoStreamHub {
	hub := &demoStreamHub{
		nowFn:        nowFn,
		tickInterval: tickInterval,
		histories:    make(map[string][]StreamRecord),
		nextSeq:      make(map[string]int),
	}
	hub.seedInitialHistories()
	return hub
}

func (h *demoStreamHub) seedInitialHistories() {
	now := h.nowFn()
	exitZero := 0

	h.appendSeed(cockpit.EnvProd, demoRunSAC345, cockpit.StreamEnvelope{
		Type:          cockpit.EventActivity,
		WorkflowRunID: demoRunSAC345,
		IssueID:       "SAC-345",
		Phase:         "design",
		Timestamp:     now.Add(-28 * time.Second),
		Activity: &cockpit.ActivityItem{
			Kind:      trajectory.SemanticFocus,
			Summary:   "Verifying atomic os.Rename rollback and 12 GiB statfs pre-check",
			Timestamp: now.Add(-28 * time.Second),
		},
	})
	h.appendSeed(cockpit.EnvProd, demoRunSAC345, cockpit.StreamEnvelope{
		Type:          cockpit.EventActivity,
		WorkflowRunID: demoRunSAC345,
		IssueID:       "SAC-345",
		Phase:         "design",
		Timestamp:     now.Add(-14 * time.Second),
		Activity: &cockpit.ActivityItem{
			Kind:      trajectory.SemanticRead,
			Summary:   "3 files: design.md, vm.go, staging-and-self-hosting.md",
			Files:     []string{"design.md", "vm.go", "staging-and-self-hosting.md"},
			Timestamp: now.Add(-14 * time.Second),
		},
	})
	h.appendSeed(cockpit.EnvProd, demoRunSAC345, cockpit.StreamEnvelope{
		Type:          cockpit.EventActivity,
		WorkflowRunID: demoRunSAC345,
		IssueID:       "SAC-345",
		Phase:         "design",
		Timestamp:     now.Add(-2 * time.Second),
		Activity: &cockpit.ActivityItem{
			Kind:      trajectory.SemanticVerify,
			Summary:   "openspec validate sac-345 --strict",
			Command:   "openspec validate sac-345 --strict",
			ExitCode:  &exitZero,
			Timestamp: now.Add(-2 * time.Second),
		},
	})
	h.appendSeed(cockpit.EnvStaging, demoRunStagingSAC450, cockpit.StreamEnvelope{
		Type:          cockpit.EventActivity,
		WorkflowRunID: demoRunStagingSAC450,
		IssueID:       "SAC-450",
		Phase:         "build",
		Timestamp:     now.Add(-6 * time.Second),
		Activity: &cockpit.ActivityItem{
			Kind:      trajectory.SemanticVerify,
			Summary:   "xcrun simctl io booted recordVideo demo.mp4",
			Command:   "xcrun simctl io booted recordVideo demo.mp4",
			ExitCode:  &exitZero,
			Timestamp: now.Add(-6 * time.Second),
		},
	})
}

func (h *demoStreamHub) appendSeed(env, runID string, envelope cockpit.StreamEnvelope) {
	key := demoTopicKey(env, runID)
	seq := h.nextSeq[key] + 1
	h.nextSeq[key] = seq
	envelope.Cursor = int64(seq)
	payload, _ := json.Marshal(envelope)
	h.histories[key] = append(h.histories[key], StreamRecord{
		Cursor:    strconv.Itoa(seq),
		Payload:   payload,
		CreatedAt: envelope.Timestamp,
	})
}

func demoTopicKey(env, runID string) string {
	return strings.ToLower(strings.TrimSpace(env)) + ":" + strings.TrimSpace(runID)
}

func (h *demoStreamHub) RecentRunEvents(_ context.Context, env, runID string, limit int) ([]StreamRecord, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	hist := h.histories[demoTopicKey(env, runID)]
	if len(hist) == 0 {
		return nil, nil
	}
	if limit > 0 && len(hist) > limit {
		hist = hist[len(hist)-limit:]
	}
	out := make([]StreamRecord, len(hist))
	copy(out, hist)
	return out, nil
}

func (h *demoStreamHub) LatestRunPublishTime(_ context.Context, env, runID string) (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	hist := h.histories[demoTopicKey(env, runID)]
	if len(hist) == 0 {
		return time.Time{}, false
	}
	last := hist[len(hist)-1]
	if last.CreatedAt.IsZero() {
		return time.Time{}, false
	}
	return last.CreatedAt.UTC(), true
}

func isActivelyStreamingDemoRun(env, runID string) bool {
	if strings.EqualFold(env, cockpit.EnvProd) && runID == demoRunSAC345 {
		return true
	}
	return strings.EqualFold(env, cockpit.EnvStaging) && runID == demoRunStagingSAC450
}

func (h *demoStreamHub) SubscribeRun(
	ctx context.Context,
	env, runID, cursor string,
) iter.Seq2[StreamRecord, error] {
	return func(yield func(StreamRecord, error) bool) {
		afterSeq := parseCursorSeq(cursor)
		backlog := h.recordsAfter(env, runID, afterSeq)
		for _, rec := range backlog {
			if !yield(rec, nil) {
				return
			}
			afterSeq = parseCursorSeq(rec.Cursor)
		}

		if !isActivelyStreamingDemoRun(env, runID) {
			<-ctx.Done()
			return
		}

		ticker := time.NewTicker(h.tickInterval)
		defer ticker.Stop()

		step := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				rec := h.nextSimulatedRecord(env, runID, step)
				step++
				if parseCursorSeq(rec.Cursor) <= afterSeq {
					continue
				}
				afterSeq = parseCursorSeq(rec.Cursor)
				if !yield(rec, nil) {
					return
				}
			}
		}
	}
}

func (h *demoStreamHub) recordsAfter(env, runID string, afterSeq int) []StreamRecord {
	h.mu.Lock()
	defer h.mu.Unlock()

	hist := h.histories[demoTopicKey(env, runID)]
	var out []StreamRecord
	for _, rec := range hist {
		if parseCursorSeq(rec.Cursor) > afterSeq {
			out = append(out, rec)
		}
	}
	return out
}

func (h *demoStreamHub) nextSimulatedRecord(env, runID string, step int) StreamRecord {
	h.mu.Lock()
	defer h.mu.Unlock()

	key := demoTopicKey(env, runID)
	seq := h.nextSeq[key] + 1
	h.nextSeq[key] = seq

	now := h.nowFn()
	envelope := buildSimulatedEnvelope(runID, seq, step, now)
	payload, _ := json.Marshal(envelope)
	rec := StreamRecord{
		Cursor:    strconv.Itoa(seq),
		Payload:   payload,
		CreatedAt: now,
	}
	h.histories[key] = appendBoundedRecord(h.histories[key], rec, maxRecentFoldEvents)
	return rec
}

func buildSimulatedEnvelope(runID string, seq, step int, now time.Time) cockpit.StreamEnvelope {
	exitZero := 0
	issueID := "SAC-345"
	phase := "design"
	if runID == demoRunStagingSAC450 {
		issueID = "SAC-450"
		phase = "build"
	}

	base := cockpit.StreamEnvelope{
		Cursor:        int64(seq),
		WorkflowRunID: runID,
		IssueID:       issueID,
		Phase:         phase,
		Timestamp:     now,
	}

	switch step % 6 {
	case 0:
		base.Type = cockpit.EventActivity
		base.Activity = &cockpit.ActivityItem{
			Kind:      trajectory.SemanticFocus,
			Summary:   "Checking rootfs overlay lockfile and sparse ext4 free-space invariants",
			Timestamp: now,
		}
	case 1:
		base.Type = cockpit.EventActivity
		base.Activity = &cockpit.ActivityItem{
			Kind:      trajectory.SemanticRead,
			Summary:   "2 files: internal/rootfs/overlay.go, internal/rootfs/builder.go",
			Files:     []string{"overlay.go", "builder.go"},
			Timestamp: now,
		}
	case 2:
		base.Type = cockpit.EventActivity
		base.Activity = &cockpit.ActivityItem{
			Kind:         trajectory.SemanticEdit,
			Summary:      "Updated openspec/changes/sac-345/design.md (+14 -3)",
			Path:         "openspec/changes/sac-345/design.md",
			LinesAdded:   14,
			LinesDeleted: 3,
			Timestamp:    now,
		}
	case 3:
		base.Type = cockpit.EventActivity
		base.Activity = &cockpit.ActivityItem{
			Kind:      trajectory.SemanticVerify,
			Summary:   "openspec validate sac-345 --strict",
			Command:   "openspec validate sac-345 --strict",
			ExitCode:  &exitZero,
			Timestamp: now,
		}
	case 4:
		base.Type = cockpit.EventCostUpdate
		base.CostUpdate = &cockpit.CostUpdatePayload{
			Phase:        phase,
			StepID:       "design-adversary-2",
			Model:        "melious/glm-5.3",
			StepCostUSD:  0.04,
			TotalCostUSD: 0.39 + float64(step/6)*0.01,
			TotalTokens:  144000 + (step/6)*2500,
		}
	default:
		base.Type = cockpit.EventHeartbeat
		base.Heartbeat = &cockpit.HeartbeatPayload{
			State:       cockpit.HeartbeatLive,
			IdleSeconds: 1,
			VMHealthy:   true,
		}
	}
	return base
}

func parseCursorSeq(cursor string) int {
	n, err := strconv.Atoi(strings.TrimSpace(cursor))
	if err != nil || n < 0 {
		return 0
	}
	return n
}
