package cockpit

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/openapi"
	"github.com/hatchet-dev/hatchet/pkg/client/rest"
	"github.com/hatchet-dev/hatchet/pkg/enums"

	"hatchery/internal/linear"
)

type fakeTenantClient struct {
	runs      []RawRun
	byID      map[string]RawRun
	listErr   error
	getErr    error
	lastSince time.Time
}

func (f *fakeTenantClient) ListRuns(_ context.Context, since time.Time) ([]RawRun, error) {
	f.lastSince = since
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.runs, nil
}

func (f *fakeTenantClient) GetRun(_ context.Context, runID string) (RawRun, error) {
	if f.getErr != nil {
		return RawRun{}, f.getErr
	}
	run, ok := f.byID[runID]
	if !ok {
		return RawRun{}, fmt.Errorf("not found: %s", runID)
	}
	return run, nil
}

type fakeHatchetRunsAPI struct {
	listResp *rest.V1TaskSummaryList
	listFn   func(opts rest.V1WorkflowRunListParams) (*rest.V1TaskSummaryList, error)
	listErr  error
	getResp  *rest.V1WorkflowRunDetails
	getErr   error
	lastOpts rest.V1WorkflowRunListParams
	lastID   string
}

func (f *fakeHatchetRunsAPI) List(_ context.Context, opts rest.V1WorkflowRunListParams) (*rest.V1TaskSummaryList, error) {
	f.lastOpts = opts
	if f.listFn != nil {
		return f.listFn(opts)
	}
	return f.listResp, f.listErr
}

func (f *fakeHatchetRunsAPI) Get(_ context.Context, runID string) (*rest.V1WorkflowRunDetails, error) {
	f.lastID = runID
	return f.getResp, f.getErr
}

type fakeHatchetWorkflowsAPI struct {
	resp  *rest.WorkflowList
	err   error
	calls int
}

func (f *fakeHatchetWorkflowsAPI) List(_ context.Context, _ *rest.WorkflowListParams) (*rest.WorkflowList, error) {
	f.calls++
	return f.resp, f.err
}

func TestStore_DualTenantAnd100PlusProjectFiltering(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-10 * time.Minute)

	// Build 104 configured production projects to verify scalable combobox catalog and filtering.
	prodProjects := make(map[string]linear.ProjectConfig, 104)
	for i := 1; i <= 102; i++ {
		name := fmt.Sprintf("svc-%03d", i)
		prodProjects[name] = linear.ProjectConfig{
			Repo:       "org/" + name,
			CodeRunner: "firecracker",
			Env:        "prod",
		}
	}
	prodProjects["polestr"] = linear.ProjectConfig{
		Repo:       "sachinkundu/polestr",
		CodeRunner: "macos",
		Env:        "prod",
	}
	prodProjects["hatchery-test"] = linear.ProjectConfig{
		Repo:       "sachinkundu/hatchery-test",
		CodeRunner: "firecracker",
		Env:        "prod",
	}

	stagingProjects := map[string]linear.ProjectConfig{
		"hatchery-ios-test": {
			Repo:       "sachinkundu/hatchery-ios-test",
			CodeRunner: "macos",
			Env:        "staging",
		},
	}

	prodRuns := []RawRun{
		{
			RunID:     "prod-linux-1",
			Workflow:  workflowDevFlow,
			Status:    statusRunning,
			CreatedAt: started,
			StartedAt: &started,
			Input: map[string]any{
				"issue_id": "SAC-345",
				"title":    "Rootfs overlay caching",
				"repo":     "sachinkundu/hatchery-test",
			},
			Tasks: []RawTaskRun{
				{TaskID: "t1", TaskName: "design-and-review", Status: statusRunning, CreatedAt: started},
			},
		},
		{
			RunID:     "prod-mac-1",
			Workflow:  workflowDevFlow,
			Status:    statusRunning,
			CreatedAt: started.Add(time.Minute),
			StartedAt: &started,
			Input: map[string]any{
				"issue_id": "SAC-346",
				"title":    "iOS OAuth rotation",
				"repo":     "sachinkundu/polestr",
			},
			Tasks: []RawTaskRun{
				{TaskID: "t2", TaskName: "apply-change", Status: statusRunning, CreatedAt: started},
			},
		},
		{
			RunID:     "prod-svc-50",
			Workflow:  workflowBugFlow,
			Status:    statusQueued,
			CreatedAt: now.Add(-2 * time.Minute),
			Input: map[string]any{
				"issue_id": "SAC-390",
				"title":    "Fix VAT rounding edge case",
				"repo":     "org/svc-050",
			},
		},
	}

	stagingRuns := []RawRun{
		{
			RunID:     "stg-ios-1",
			Workflow:  workflowDevFlow,
			Status:    statusRunning,
			CreatedAt: started,
			StartedAt: &started,
			Input: map[string]any{
				"issue_id": "SAC-401",
				"title":    "Staging iOS demo check",
				"repo":     "sachinkundu/hatchery-ios-test",
			},
		},
	}

	prodClient := &fakeTenantClient{
		runs: prodRuns,
		byID: map[string]RawRun{"prod-mac-1": prodRuns[1]},
	}
	stagingClient := &fakeTenantClient{
		runs: stagingRuns,
		byID: map[string]RawRun{"stg-ios-1": stagingRuns[0]},
	}

	store := NewStore(StoreConfig{
		ProdClient:      prodClient,
		StagingClient:   stagingClient,
		ProdProjects:    prodProjects,
		StagingProjects: stagingProjects,
		Lookback:        12 * time.Hour,
		Now:             func() time.Time { return now },
	})

	if !store.HasStaging() {
		t.Fatal("expected HasStaging() == true")
	}
	if got := len(store.ProjectsForEnv("prod")); got != 104 {
		t.Fatalf("ProjectsForEnv(prod) = %d, want 104", got)
	}
	if got := len(store.ProjectsForEnv("staging")); got != 1 {
		t.Fatalf("ProjectsForEnv(staging) = %d, want 1", got)
	}

	// Filter by case-insensitive project name; catalog stays 104 and global slots remain accurate.
	resp, err := store.Floor(context.Background(), FloorFilter{
		Env:     "prod",
		Project: "POLESTR",
	})
	if err != nil {
		t.Fatalf("Floor(prod, POLESTR): %v", err)
	}
	if !prodClient.lastSince.Equal(now.Add(-12 * time.Hour)) {
		t.Errorf("lastSince = %v, want %v", prodClient.lastSince, now.Add(-12*time.Hour))
	}
	if resp.TotalProjects != 104 || len(resp.Projects) != 104 {
		t.Errorf("TotalProjects = %d/%d, want 104", resp.TotalProjects, len(resp.Projects))
	}
	if len(resp.ActiveQueued) != 1 || resp.ActiveQueued[0].IssueID != "SAC-346" {
		t.Errorf("filtered ActiveQueued = %+v, want only SAC-346", resp.ActiveQueued)
	}
	if !resp.Slots.LinuxVM.Busy || resp.Slots.LinuxVM.ActiveIssueID != "SAC-345" || resp.Slots.LinuxVM.QueueDepth != 1 {
		t.Errorf("global LinuxVM slot should remain unaffected by filter: %+v", resp.Slots.LinuxVM)
	}
	if !resp.Slots.MacOSIOS.Busy || resp.Slots.MacOSIOS.ActiveIssueID != "SAC-346" {
		t.Errorf("global MacOSIOS slot = %+v", resp.Slots.MacOSIOS)
	}

	// Free-text query matches queued status/title across 104 projects.
	qResp, err := store.Floor(context.Background(), FloorFilter{
		Env:   "prod",
		Query: "vat rounding",
	})
	if err != nil {
		t.Fatalf("Floor(query): %v", err)
	}
	if len(qResp.ActiveQueued) != 1 || qResp.ActiveQueued[0].IssueID != "SAC-390" || qResp.ActiveQueued[0].QueueBadge != "QUEUED #1 · BEHIND SAC-345" {
		t.Errorf("query ActiveQueued = %+v", qResp.ActiveQueued)
	}

	// Staging Floor routes cleanly to staging client.
	stgResp, err := store.Floor(context.Background(), FloorFilter{Env: "staging"})
	if err != nil {
		t.Fatalf("Floor(staging): %v", err)
	}
	if stgResp.Env != "staging" || len(stgResp.ActiveQueued) != 1 || stgResp.ActiveQueued[0].IssueID != "SAC-401" {
		t.Errorf("staging Floor = %+v", stgResp)
	}

	// Store.Run returns full multi-phase detail for both prod and staging.
	detail, err := store.Run(context.Background(), "prod", "prod-mac-1")
	if err != nil {
		t.Fatalf("Run(prod): %v", err)
	}
	if detail.IssueID != "SAC-346" || detail.ActivePhase != "build" || len(detail.Phases) != 5 {
		t.Errorf("RunDetail(prod) = %+v", detail)
	}
	stgDetail, err := store.Run(context.Background(), "staging", "stg-ios-1")
	if err != nil {
		t.Fatalf("Run(staging): %v", err)
	}
	if stgDetail.Env != "staging" || stgDetail.IssueID != "SAC-401" {
		t.Errorf("RunDetail(staging) = %+v", stgDetail)
	}
}

func TestStore_ErrorHandling(t *testing.T) {
	t.Parallel()

	prodOnly := NewStore(StoreConfig{
		ProdClient: &fakeTenantClient{},
	})
	if prodOnly.HasStaging() {
		t.Fatal("expected HasStaging() == false when staging client is nil")
	}

	if _, err := prodOnly.Floor(context.Background(), FloorFilter{Env: "staging"}); !errors.Is(err, ErrStagingNotConfigured) {
		t.Errorf("staging Floor err = %v, want ErrStagingNotConfigured", err)
	}
	if _, err := prodOnly.Floor(context.Background(), FloorFilter{Env: "qa"}); !errors.Is(err, ErrInvalidEnv) {
		t.Errorf("invalid env Floor err = %v, want ErrInvalidEnv", err)
	}
	if _, err := prodOnly.Run(context.Background(), "prod", "   "); !errors.Is(err, ErrInvalidRunID) {
		t.Errorf("empty runID err = %v, want ErrInvalidRunID", err)
	}

	emptyStore := NewStore(StoreConfig{})
	if _, err := emptyStore.Floor(context.Background(), FloorFilter{}); !errors.Is(err, ErrTenantNotConfigured) {
		t.Errorf("unconfigured prod err = %v, want ErrTenantNotConfigured", err)
	}
}

func TestHatchetTenantClientAdapter(t *testing.T) {
	t.Parallel()

	if got := NewHatchetTenantClient(nil); got != nil {
		t.Fatalf("NewHatchetTenantClient(nil) = %v, want nil", got)
	}

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	runUUID := uuid.New()
	taskUUID := uuid.New()
	stepUUID := uuid.New()
	wfName := workflowDevFlow
	actionID := "dev-flow:design-and-review"
	durMs := 125000
	attempt := 1

	api := &fakeHatchetRunsAPI{
		listResp: &rest.V1TaskSummaryList{
			Rows: []rest.V1TaskSummary{
				{
					WorkflowRunExternalId: runUUID,
					WorkflowName:          &wfName,
					DisplayName:           "dev-flow-123",
					Status:                enums.V1TaskStatusRUNNING,
					CreatedAt:             now.Add(-5 * time.Minute),
					Input:                 openapi.NonNullableJSON{"issue_id": "SAC-345", "repo": "sachinkundu/hatchery"},
					Children: &[]rest.V1TaskSummary{
						{
							TaskExternalId: taskUUID,
							ActionId:       &actionID,
							DisplayName:    "design-and-review-1",
							Status:         enums.V1TaskStatusRUNNING,
							CreatedAt:      now.Add(-2 * time.Minute),
						},
					},
				},
			},
		},
		getResp: &rest.V1WorkflowRunDetails{
			Run: rest.V1WorkflowRun{
				Metadata:    rest.APIResourceMeta{Id: runUUID.String(), CreatedAt: now.Add(-5 * time.Minute), UpdatedAt: now},
				DisplayName: "dev-flow-123",
				Status:      enums.V1TaskStatusRUNNING,
				Input:       openapi.NonNullableJSON{"issue_id": "SAC-345"},
			},
			Shape: rest.WorkflowRunShapeForWorkflowRunDetails{
				{
					TaskExternalId: taskUUID,
					StepId:         stepUUID,
					TaskName:       "design-and-review",
				},
			},
			Tasks: []rest.V1TaskSummary{
				{
					TaskExternalId: taskUUID,
					StepId:         &stepUUID,
					WorkflowName:   &wfName,
					DisplayName:    "design-and-review-1",
					Status:         enums.V1TaskStatusRUNNING,
					Attempt:        &attempt,
					Duration:       &durMs,
					CreatedAt:      now.Add(-2 * time.Minute),
					Output:         openapi.NonNullableJSON{"design_pr_number": 44},
				},
			},
		},
	}

	client := &hatchetTenantClient{runs: api}

	// ListRuns maps rows and child tasks.
	runs, err := client.ListRuns(context.Background(), now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].RunID != runUUID.String() || runs[0].Workflow != workflowDevFlow {
		t.Fatalf("ListRuns = %+v", runs)
	}
	if len(runs[0].Tasks) != 1 || runs[0].Tasks[0].TaskName != "design-and-review" {
		t.Errorf("child tasks = %+v", runs[0].Tasks)
	}

	// GetRun rejects invalid non-UUID IDs cleanly without panicking.
	if _, err := client.GetRun(context.Background(), "not-a-uuid"); !errors.Is(err, ErrInvalidRunID) {
		t.Errorf("GetRun(invalid) = %v, want ErrInvalidRunID", err)
	}

	// GetRun resolves shape task names and workflow name.
	got, err := client.GetRun(context.Background(), runUUID.String())
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.RunID != runUUID.String() || got.Workflow != workflowDevFlow || len(got.Tasks) != 1 {
		t.Fatalf("GetRun = %+v", got)
	}
	if got.Tasks[0].TaskName != "design-and-review" || got.Tasks[0].DurationMs != durMs {
		t.Errorf("task = %+v", got.Tasks[0])
	}
}

func TestHatchetTenantClient_FiltersHiddenWorkflowsAndCachesIDs(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	devWfID := uuid.New()
	iosWfID := uuid.New()
	reconcileWfID := uuid.New()
	devRunID := uuid.New()
	iosRunID := uuid.New()
	devName := workflowDevFlow
	iosName := "ios-sandbox-job"

	wfAPI := &fakeHatchetWorkflowsAPI{
		resp: &rest.WorkflowList{
			Rows: &[]rest.Workflow{
				{Name: workflowDevFlow, Metadata: rest.APIResourceMeta{Id: devWfID.String()}},
				{Name: "ios-sandbox-job", Metadata: rest.APIResourceMeta{Id: iosWfID.String()}},
				{Name: "epic-reconcile", Metadata: rest.APIResourceMeta{Id: reconcileWfID.String()}},
				{Name: "broken-uuid-wf", Metadata: rest.APIResourceMeta{Id: "not-a-uuid"}},
			},
		},
	}
	runsAPI := &fakeHatchetRunsAPI{
		listResp: &rest.V1TaskSummaryList{
			Rows: []rest.V1TaskSummary{
				{
					WorkflowRunExternalId: devRunID,
					WorkflowName:          &devName,
					DisplayName:           "dev-flow-1",
					Status:                enums.V1TaskStatusCOMPLETED,
					CreatedAt:             now.Add(-2 * time.Minute),
				},
				{
					WorkflowRunExternalId: iosRunID,
					WorkflowName:          &iosName,
					DisplayName:           "ios-sandbox-job-1",
					Status:                enums.V1TaskStatusCOMPLETED,
					CreatedAt:             now.Add(-1 * time.Minute),
				},
			},
		},
	}

	curTime := now
	client := &hatchetTenantClient{
		runs:      runsAPI,
		workflows: wfAPI,
		nowFn:     func() time.Time { return curTime },
	}

	runs, err := client.ListRuns(context.Background(), now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ListRuns #1: %v", err)
	}
	if len(runs) != 1 || runs[0].RunID != devRunID.String() {
		t.Fatalf("ListRuns #1 = %+v, want only dev-flow run", runs)
	}
	if runsAPI.lastOpts.WorkflowIds == nil || len(*runsAPI.lastOpts.WorkflowIds) != 1 || (*runsAPI.lastOpts.WorkflowIds)[0] != devWfID {
		t.Fatalf("WorkflowIds = %+v, want [%s]", runsAPI.lastOpts.WorkflowIds, devWfID)
	}
	if wfAPI.calls != 1 {
		t.Fatalf("workflows.List calls = %d, want 1", wfAPI.calls)
	}

	// Second call within cache TTL reuses cached workflow IDs.
	curTime = curTime.Add(30 * time.Second)
	if _, err := client.ListRuns(context.Background(), now.Add(-time.Hour)); err != nil {
		t.Fatalf("ListRuns #2: %v", err)
	}
	if wfAPI.calls != 1 {
		t.Fatalf("expected cached workflows.List, got calls = %d", wfAPI.calls)
	}

	// After cache TTL, refreshes workflow IDs; errors gracefully fall back to unfiltered query.
	curTime = curTime.Add(workflowIDCacheTTL)
	wfAPI.err = errors.New("temporary error")
	if _, err := client.ListRuns(context.Background(), now.Add(-time.Hour)); err != nil {
		t.Fatalf("ListRuns #3 fallback: %v", err)
	}
	if wfAPI.calls != 2 {
		t.Fatalf("expected refreshed workflows.List, got calls = %d", wfAPI.calls)
	}
	if runsAPI.lastOpts.WorkflowIds != nil {
		t.Fatalf("expected nil WorkflowIds on fallback, got %+v", runsAPI.lastOpts.WorkflowIds)
	}
}

func TestStore_FloorWithEnricherSkipsHiddenWorkflows(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	store := NewStore(StoreConfig{
		ProdClient: &fakeTenantClient{
			runs: []RawRun{
				{RunID: "dev-1", Workflow: workflowDevFlow, Status: statusRunning, CreatedAt: now},
				{RunID: "ios-1", Workflow: "ios-sandbox-job", Status: statusRunning, CreatedAt: now},
				{RunID: "log-1", Workflow: "ios-read-log", Status: statusCompleted, CreatedAt: now},
			},
		},
		Now: func() time.Time { return now },
	})

	var enrichedIDs []string
	resp, err := store.FloorWithEnricher(context.Background(), FloorFilter{Env: EnvProd}, func(_ context.Context, _ string, runs []RawRun) {
		for _, r := range runs {
			enrichedIDs = append(enrichedIDs, r.RunID)
		}
	})
	if err != nil {
		t.Fatalf("FloorWithEnricher: %v", err)
	}
	if len(enrichedIDs) != 1 || enrichedIDs[0] != "dev-1" {
		t.Fatalf("enrichedIDs = %+v, want [dev-1]", enrichedIDs)
	}
	if len(resp.ActiveQueued) != 1 || resp.ActiveQueued[0].RunID != "dev-1" {
		t.Fatalf("ActiveQueued = %+v, want [dev-1]", resp.ActiveQueued)
	}
}

func TestHatchetTenantClient_AttachesActiveSandboxSlotHints(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 8, 5, 0, 0, time.UTC)
	devWfID := uuid.New()
	expWfID := uuid.New()
	iosWfID := uuid.New()
	devRunID := uuid.New()
	expRunID := uuid.New()
	iosRunningID := uuid.New()
	iosQueuedID := uuid.New()
	devName := workflowDevFlow
	expName := workflowExploratoryFlow
	iosName := "ios-sandbox-job"
	expStarted := now.Add(-6 * time.Minute)
	devQueued := now.Add(-5 * time.Minute)

	wfAPI := &fakeHatchetWorkflowsAPI{
		resp: &rest.WorkflowList{
			Rows: &[]rest.Workflow{
				{Name: workflowDevFlow, Metadata: rest.APIResourceMeta{Id: devWfID.String()}},
				{Name: workflowExploratoryFlow, Metadata: rest.APIResourceMeta{Id: expWfID.String()}},
				{Name: "ios-sandbox-job", Metadata: rest.APIResourceMeta{Id: iosWfID.String()}},
			},
		},
	}

	var listCalls int
	runsAPI := &fakeHatchetRunsAPI{
		listFn: func(opts rest.V1WorkflowRunListParams) (*rest.V1TaskSummaryList, error) {
			listCalls++
			if opts.Statuses != nil && len(*opts.Statuses) == 2 {
				return &rest.V1TaskSummaryList{
					Rows: []rest.V1TaskSummary{
						{
							WorkflowRunExternalId: iosRunningID,
							WorkflowName:          &iosName,
							DisplayName:           "ios-sandbox-job-running",
							Status:                enums.V1TaskStatusRUNNING,
							CreatedAt:             expStarted,
							StartedAt:             &expStarted,
							Input: map[string]any{
								"input": map[string]any{"parent_run_id": expRunID.String()},
							},
						},
						{
							WorkflowRunExternalId: iosQueuedID,
							WorkflowName:          &iosName,
							DisplayName:           "ios-sandbox-job-queued",
							Status:                enums.V1TaskStatusQUEUED,
							CreatedAt:             devQueued,
							Input: map[string]any{
								"input": map[string]any{"parent_run_id": devRunID.String()},
							},
						},
					},
				}, nil
			}
			return &rest.V1TaskSummaryList{
				Rows: []rest.V1TaskSummary{
					{
						WorkflowRunExternalId: devRunID,
						WorkflowName:          &devName,
						DisplayName:           "dev-flow-1",
						Status:                enums.V1TaskStatusRUNNING,
						CreatedAt:             now.Add(-20 * time.Minute),
					},
					{
						WorkflowRunExternalId: expRunID,
						WorkflowName:          &expName,
						DisplayName:           "exploratory-flow-1",
						Status:                enums.V1TaskStatusRUNNING,
						CreatedAt:             now.Add(-10 * time.Minute),
					},
				},
			}, nil
		},
	}

	client := &hatchetTenantClient{
		runs:      runsAPI,
		workflows: wfAPI,
		nowFn:     func() time.Time { return now },
	}

	runs, err := client.ListRuns(context.Background(), now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if listCalls != 2 {
		t.Fatalf("listCalls = %d, want 2 (visible runs + active sandbox hints)", listCalls)
	}
	if len(runs) != 2 {
		t.Fatalf("len(runs) = %d, want 2 visible runs", len(runs))
	}
	byID := map[string]RawRun{}
	for _, r := range runs {
		byID[r.RunID] = r
	}
	expHint := byID[expRunID.String()].SandboxHint
	if expHint == nil || expHint.Slot != SlotMacOSIOS || expHint.State != "running" {
		t.Fatalf("exp SandboxHint = %+v, want macos_ios running", expHint)
	}
	devHint := byID[devRunID.String()].SandboxHint
	if devHint == nil || devHint.Slot != SlotMacOSIOS || devHint.State != rowStateQueued {
		t.Fatalf("dev SandboxHint = %+v, want macos_ios queued", devHint)
	}
}
