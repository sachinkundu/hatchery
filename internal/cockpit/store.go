package cockpit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hatchet-dev/hatchet/pkg/client/rest"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/linear"
)

const (
	// EnvProd identifies the production Hatchet tenant.
	EnvProd = linear.EnvProd
	// EnvStaging identifies the staging Hatchet tenant.
	EnvStaging = linear.EnvStaging

	// DefaultLookback is the default time window queried for Floor runs.
	DefaultLookback = 24 * time.Hour

	defaultRunListLimit      int64 = 200
	defaultSandboxListLimit  int64 = 50
	defaultWorkflowListLimit int   = 200
	workflowIDCacheTTL             = 60 * time.Second
	prStateCacheTTL                = 30 * time.Second
	prStateLookupTimeout           = 2 * time.Second
)

var (
	// ErrInvalidEnv indicates an unsupported tenant environment value.
	ErrInvalidEnv = errors.New("cockpit: invalid environment")
	// ErrTenantNotConfigured indicates the requested tenant client is unavailable.
	ErrTenantNotConfigured = errors.New("cockpit: tenant client is not configured")
	// ErrStagingNotConfigured indicates staging was requested when no staging tenant is connected.
	ErrStagingNotConfigured = errors.New("cockpit: staging tenant is not configured")
	// ErrInvalidRunID indicates a missing or malformed workflow run identifier.
	ErrInvalidRunID = errors.New("cockpit: invalid run id")
)

// TenantClient is a minimal read-only interface over a single Hatchet tenant.
type TenantClient interface {
	ListRuns(ctx context.Context, since time.Time) ([]RawRun, error)
	GetRun(ctx context.Context, runID string) (RawRun, error)
}

type hatchetRunsAPI interface {
	List(ctx context.Context, opts rest.V1WorkflowRunListParams) (*rest.V1TaskSummaryList, error)
	Get(ctx context.Context, runID string) (*rest.V1WorkflowRunDetails, error)
}

type hatchetWorkflowsAPI interface {
	List(ctx context.Context, opts *rest.WorkflowListParams) (*rest.WorkflowList, error)
}

type hatchetTenantClient struct {
	runs      hatchetRunsAPI
	workflows hatchetWorkflowsAPI
	limit     int64
	nowFn     func() time.Time

	wfMu            sync.Mutex
	cachedWfIDs     []uuid.UUID
	cachedSandboxID []uuid.UUID
	cachedWfAt      time.Time
	hasCachedWfs    bool
}

// NewHatchetTenantClient adapts a Hatchet SDK client into a strictly read-only TenantClient.
// It returns nil when client is nil so optional tenants (such as staging) can pass it directly.
func NewHatchetTenantClient(client *hatchet.Client) TenantClient {
	if client == nil {
		return nil
	}
	return &hatchetTenantClient{
		runs:      client.Runs(),
		workflows: client.Workflows(),
		limit:     defaultRunListLimit,
	}
}

func (c *hatchetTenantClient) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (c *hatchetTenantClient) workflowIDGroups(ctx context.Context) (visible []uuid.UUID, sandbox []uuid.UUID) {
	if c == nil || c.workflows == nil {
		return nil, nil
	}
	now := c.now()
	c.wfMu.Lock()
	if c.hasCachedWfs && now.Sub(c.cachedWfAt) < workflowIDCacheTTL {
		vis := slices.Clone(c.cachedWfIDs)
		sbx := slices.Clone(c.cachedSandboxID)
		c.wfMu.Unlock()
		return vis, sbx
	}
	c.wfMu.Unlock()

	limit := defaultWorkflowListLimit
	resp, err := c.workflows.List(ctx, &rest.WorkflowListParams{Limit: &limit})
	if err != nil || resp == nil || resp.Rows == nil {
		return nil, nil
	}

	vis := make([]uuid.UUID, 0, len(*resp.Rows))
	sbx := make([]uuid.UUID, 0, 2)
	for _, wf := range *resp.Rows {
		parsed, parseErr := uuid.Parse(strings.TrimSpace(wf.Metadata.Id))
		if parseErr != nil {
			continue
		}
		if sandboxWorkflowSlot(wf.Name, "") != "" {
			sbx = append(sbx, parsed)
			continue
		}
		if IsHiddenFloorWorkflow(wf.Name, "") {
			continue
		}
		vis = append(vis, parsed)
	}

	c.wfMu.Lock()
	c.cachedWfIDs = slices.Clone(vis)
	c.cachedSandboxID = slices.Clone(sbx)
	c.cachedWfAt = now
	c.hasCachedWfs = true
	c.wfMu.Unlock()
	return vis, sbx
}

func (c *hatchetTenantClient) ListRuns(ctx context.Context, since time.Time) ([]RawRun, error) {
	if c == nil || c.runs == nil {
		return nil, ErrTenantNotConfigured
	}
	limit := c.limit
	if limit <= 0 {
		limit = defaultRunListLimit
	}
	includePayloads := true
	params := rest.V1WorkflowRunListParams{
		Since:           since,
		Limit:           &limit,
		OnlyTasks:       false,
		IncludePayloads: &includePayloads,
	}
	visibleIDs, sandboxIDs := c.workflowIDGroups(ctx)
	if len(visibleIDs) > 0 {
		params.WorkflowIds = &visibleIDs
	}
	resp, err := c.runs.List(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("cockpit: list workflow runs: %w", err)
	}
	var rows []rest.V1TaskSummary
	if resp != nil {
		rows = resp.Rows
	}

	allRaw := make([]RawRun, 0, len(rows))
	out := make([]RawRun, 0, len(rows))
	for _, row := range rows {
		raw := taskSummaryToRawRun(row)
		allRaw = append(allRaw, raw)
		if IsHiddenFloorWorkflow(raw.Workflow, raw.DisplayName) {
			continue
		}
		out = append(out, raw)
	}
	out = c.mergeActiveTasksIntoRuns(ctx, out, c.activeVisibleTasksByRun(ctx, since, visibleIDs))
	if len(out) == 0 {
		return []RawRun{}, nil
	}
	attachSandboxSlotHints(out, extractSandboxSlotHints(allRaw))
	if len(sandboxIDs) > 0 && hasNonTerminalRuns(out) {
		if hints := c.activeSandboxSlotHints(ctx, since, sandboxIDs); len(hints) > 0 {
			attachSandboxSlotHints(out, hints)
		}
	}
	for i := range out {
		reconcileActiveTasksIntoRun(&out[i])
	}
	return out, nil
}

func (c *hatchetTenantClient) activeVisibleTasksByRun(
	ctx context.Context,
	since time.Time,
	visibleIDs []uuid.UUID,
) map[string][]RawTaskRun {
	if c == nil || c.runs == nil {
		return nil
	}
	limit := defaultSandboxListLimit
	includePayloads := true
	statuses := []rest.V1TaskStatus{enums.V1TaskStatusRUNNING, enums.V1TaskStatusQUEUED}
	params := rest.V1WorkflowRunListParams{
		Since:           since,
		Limit:           &limit,
		Statuses:        &statuses,
		OnlyTasks:       true,
		IncludePayloads: &includePayloads,
	}
	if len(visibleIDs) > 0 {
		params.WorkflowIds = &visibleIDs
	}
	resp, err := c.runs.List(ctx, params)
	if err != nil || resp == nil || len(resp.Rows) == 0 {
		return nil
	}
	byRun := make(map[string][]RawTaskRun)
	for _, row := range resp.Rows {
		if row.Status != enums.V1TaskStatusRUNNING && row.Status != enums.V1TaskStatusQUEUED {
			continue
		}
		if IsHiddenFloorWorkflow(derefString(row.WorkflowName), row.DisplayName) {
			continue
		}
		parentID := row.WorkflowRunExternalId.String()
		if parentID == "" || parentID == uuid.Nil.String() {
			continue
		}
		if row.TaskExternalId == uuid.Nil || row.TaskExternalId == row.WorkflowRunExternalId {
			continue
		}
		byRun[parentID] = append(byRun[parentID], taskSummaryToRawTask(row, nil))
	}
	return byRun
}

func (c *hatchetTenantClient) mergeActiveTasksIntoRuns(
	ctx context.Context,
	runs []RawRun,
	activeByRun map[string][]RawTaskRun,
) []RawRun {
	if len(activeByRun) == 0 {
		return runs
	}
	idxByRun := make(map[string]int, len(runs))
	for i := range runs {
		idxByRun[strings.TrimSpace(runs[i].RunID)] = i
	}
	for _, runID := range slices.Sorted(maps.Keys(activeByRun)) {
		tasks := activeByRun[runID]
		if idx, ok := idxByRun[runID]; ok {
			upsertRawTasks(&runs[idx], tasks)
			reconcileActiveTasksIntoRun(&runs[idx])
			continue
		}
		if fetched, ok := c.fetchMissingActiveParentRun(ctx, runID, tasks); ok {
			idxByRun[runID] = len(runs)
			runs = append(runs, fetched)
		}
	}
	return runs
}

func (c *hatchetTenantClient) fetchMissingActiveParentRun(
	ctx context.Context,
	runID string,
	activeTasks []RawTaskRun,
) (RawRun, bool) {
	if c == nil || c.runs == nil {
		return RawRun{}, false
	}
	details, err := c.runs.Get(ctx, runID)
	if err != nil || details == nil {
		return RawRun{}, false
	}
	raw := workflowDetailsToRawRun(details)
	if IsHiddenFloorWorkflow(raw.Workflow, raw.DisplayName) {
		return RawRun{}, false
	}
	upsertRawTasks(&raw, activeTasks)
	reconcileActiveTasksIntoRun(&raw)
	return raw, true
}

func upsertRawTasks(raw *RawRun, tasks []RawTaskRun) {
	if raw == nil || len(tasks) == 0 {
		return
	}
	for _, task := range tasks {
		upsertSingleRawTask(raw, task)
	}
}

func upsertSingleRawTask(raw *RawRun, task RawTaskRun) {
	taskID := strings.TrimSpace(task.TaskID)
	taskName := normalizeTaskName(task.TaskName, task.DisplayName)
	for i := range raw.Tasks {
		existingID := strings.TrimSpace(raw.Tasks[i].TaskID)
		existingName := normalizeTaskName(raw.Tasks[i].TaskName, raw.Tasks[i].DisplayName)
		if (taskID != "" && existingID == taskID) || (taskName != "" && existingName == taskName) {
			raw.Tasks[i] = task
			return
		}
	}
	raw.Tasks = append(raw.Tasks, task)
}

func (c *hatchetTenantClient) activeSandboxSlotHints(ctx context.Context, since time.Time, sandboxIDs []uuid.UUID) map[string]SandboxSlotHint {
	if c == nil || c.runs == nil || len(sandboxIDs) == 0 {
		return nil
	}
	limit := defaultSandboxListLimit
	includePayloads := true
	statuses := []rest.V1TaskStatus{enums.V1TaskStatusRUNNING, enums.V1TaskStatusQUEUED}
	resp, err := c.runs.List(ctx, rest.V1WorkflowRunListParams{
		Since:           since,
		Limit:           &limit,
		Statuses:        &statuses,
		WorkflowIds:     &sandboxIDs,
		OnlyTasks:       false,
		IncludePayloads: &includePayloads,
	})
	if err != nil || resp == nil || len(resp.Rows) == 0 {
		return nil
	}
	sandboxRuns := make([]RawRun, 0, len(resp.Rows))
	for _, row := range resp.Rows {
		sandboxRuns = append(sandboxRuns, taskSummaryToRawRun(row))
	}
	return extractSandboxSlotHints(sandboxRuns)
}

func hasNonTerminalRuns(runs []RawRun) bool {
	for _, run := range runs {
		if !isTerminalStatus(run.Status) {
			return true
		}
	}
	return false
}

func (c *hatchetTenantClient) GetRun(ctx context.Context, runID string) (RawRun, error) {
	if c == nil || c.runs == nil {
		return RawRun{}, ErrTenantNotConfigured
	}
	parsedID, err := uuid.Parse(strings.TrimSpace(runID))
	if err != nil {
		return RawRun{}, fmt.Errorf("%w: %q", ErrInvalidRunID, runID)
	}
	details, err := c.runs.Get(ctx, parsedID.String())
	if err != nil {
		return RawRun{}, fmt.Errorf("cockpit: get workflow run %s: %w", parsedID, err)
	}
	if details == nil {
		return RawRun{}, fmt.Errorf("cockpit: empty workflow run details for %s", parsedID)
	}
	raw := workflowDetailsToRawRun(details)
	c.attachSandboxHintToRun(ctx, &raw)
	return raw, nil
}

func (c *hatchetTenantClient) attachSandboxHintToRun(ctx context.Context, raw *RawRun) {
	if raw == nil || isTerminalStatus(raw.Status) {
		return
	}
	_, sandboxIDs := c.workflowIDGroups(ctx)
	if len(sandboxIDs) == 0 {
		return
	}
	hints := c.activeSandboxSlotHints(ctx, c.now().Add(-DefaultLookback), sandboxIDs)
	hint, ok := hints[strings.TrimSpace(raw.RunID)]
	if !ok {
		return
	}
	h := hint
	raw.SandboxHint = &h
}

func taskSummaryToRawRun(row rest.V1TaskSummary) RawRun {
	runID := row.WorkflowRunExternalId.String()
	if runID == "" || runID == uuid.Nil.String() {
		runID = strings.TrimSpace(row.Metadata.Id)
	}

	var updatedAt *time.Time
	if !row.Metadata.UpdatedAt.IsZero() {
		ts := row.Metadata.UpdatedAt
		updatedAt = &ts
	}

	raw := RawRun{
		RunID:        runID,
		Workflow:     derefString(row.WorkflowName),
		Status:       string(row.Status),
		DisplayName:  row.DisplayName,
		CreatedAt:    row.CreatedAt,
		StartedAt:    row.StartedAt,
		FinishedAt:   row.FinishedAt,
		UpdatedAt:    updatedAt,
		ErrorMessage: derefString(row.ErrorMessage),
		Input:        cloneAnyMap(map[string]any(row.Input)),
		Output:       cloneAnyMap(map[string]any(row.Output)),
		Metadata:     cloneAnyMap(derefMap(row.AdditionalMetadata)),
	}

	if row.Children != nil && len(*row.Children) > 0 {
		raw.Tasks = make([]RawTaskRun, 0, len(*row.Children))
		for _, child := range *row.Children {
			raw.Tasks = append(raw.Tasks, taskSummaryToRawTask(child, nil))
		}
	}
	reconcileActiveTasksIntoRun(&raw)
	return raw
}

func workflowDetailsToRawRun(details *rest.V1WorkflowRunDetails) RawRun {
	shapeNames := make(map[string]string, len(details.Shape)*2)
	for _, item := range details.Shape {
		name := strings.TrimSpace(item.TaskName)
		if name == "" {
			continue
		}
		shapeNames[item.TaskExternalId.String()] = name
		shapeNames[item.StepId.String()] = name
	}

	tasks := make([]RawTaskRun, 0, len(details.Tasks))
	workflowName := ""
	for _, t := range details.Tasks {
		if workflowName == "" && t.WorkflowName != nil && strings.TrimSpace(*t.WorkflowName) != "" {
			workflowName = strings.TrimSpace(*t.WorkflowName)
		}
		tasks = append(tasks, taskSummaryToRawTask(t, shapeNames))
	}

	createdAt := details.Run.Metadata.CreatedAt
	if details.Run.CreatedAt != nil && !details.Run.CreatedAt.IsZero() {
		createdAt = *details.Run.CreatedAt
	}

	var updatedAt *time.Time
	if !details.Run.Metadata.UpdatedAt.IsZero() {
		ts := details.Run.Metadata.UpdatedAt
		updatedAt = &ts
	}

	raw := RawRun{
		RunID:        strings.TrimSpace(details.Run.Metadata.Id),
		Workflow:     workflowName,
		Status:       string(details.Run.Status),
		DisplayName:  details.Run.DisplayName,
		CreatedAt:    createdAt,
		StartedAt:    details.Run.StartedAt,
		FinishedAt:   details.Run.FinishedAt,
		UpdatedAt:    updatedAt,
		ErrorMessage: derefString(details.Run.ErrorMessage),
		Input:        cloneAnyMap(map[string]any(details.Run.Input)),
		Output:       cloneAnyMap(map[string]any(details.Run.Output)),
		Metadata:     cloneAnyMap(derefMap(details.Run.AdditionalMetadata)),
		Tasks:        tasks,
	}
	reconcileActiveTasksIntoRun(&raw)
	return raw
}

func taskSummaryToRawTask(t rest.V1TaskSummary, shapeNames map[string]string) RawTaskRun {
	taskName := resolveHatchetTaskName(t, shapeNames)
	return RawTaskRun{
		TaskID:       t.TaskExternalId.String(),
		TaskName:     taskName,
		DisplayName:  t.DisplayName,
		Status:       string(t.Status),
		Attempt:      derefInt(t.Attempt),
		CreatedAt:    t.CreatedAt,
		StartedAt:    t.StartedAt,
		FinishedAt:   t.FinishedAt,
		DurationMs:   derefInt(t.Duration),
		ErrorMessage: derefString(t.ErrorMessage),
		Input:        cloneAnyMap(map[string]any(t.Input)),
		Output:       cloneAnyMap(map[string]any(t.Output)),
		Metadata:     cloneAnyMap(derefMap(t.AdditionalMetadata)),
	}
}

func resolveHatchetTaskName(t rest.V1TaskSummary, shapeNames map[string]string) string {
	if len(shapeNames) > 0 {
		if name, ok := shapeNames[t.TaskExternalId.String()]; ok && name != "" {
			return name
		}
		if t.StepId != nil {
			if name, ok := shapeNames[t.StepId.String()]; ok && name != "" {
				return name
			}
		}
	}
	if action := derefString(t.ActionId); action != "" {
		if _, after, ok := strings.Cut(action, ":"); ok && strings.TrimSpace(after) != "" {
			return strings.TrimSpace(after)
		}
		return action
	}
	return strings.TrimSpace(t.DisplayName)
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func derefMap(p *map[string]any) map[string]any {
	if p == nil {
		return nil
	}
	return *p
}

func cloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	return maps.Clone(in)
}

// PRStateChecker resolves the current Git forge state ("open", "merged", or "closed")
// for a pull request opened by a completed workflow run (such as compound-flow).
type PRStateChecker func(ctx context.Context, project ProjectMeta, repo string, number int) (string, error)

type prStateCacheEntry struct {
	state     string
	checkedAt time.Time
}

// StoreConfig configures the dual-tenant read-only Cockpit Store.
type StoreConfig struct {
	ProdClient      TenantClient
	StagingClient   TenantClient
	ProdProjects    map[string]linear.ProjectConfig
	StagingProjects map[string]linear.ProjectConfig
	PRStateChecker  PRStateChecker
	Lookback        time.Duration
	Now             func() time.Time
}

// Store orchestrates read-only prod/staging tenant queries and Factory domain projections.
type Store struct {
	prodClient      TenantClient
	stagingClient   TenantClient
	prodProjects    []ProjectMeta
	stagingProjects []ProjectMeta
	prStateChecker  PRStateChecker
	lookback        time.Duration
	nowFn           func() time.Time

	prMu    sync.Mutex
	prCache map[string]prStateCacheEntry
}

// NewStore creates a dual-tenant Cockpit Store with defensive copies of project registries.
func NewStore(cfg StoreConfig) *Store {
	lookback := cfg.Lookback
	if lookback <= 0 {
		lookback = DefaultLookback
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Store{
		prodClient:      cfg.ProdClient,
		stagingClient:   cfg.StagingClient,
		prodProjects:    projectMapToMetas(cfg.ProdProjects, EnvProd),
		stagingProjects: projectMapToMetas(cfg.StagingProjects, EnvStaging),
		prStateChecker:  cfg.PRStateChecker,
		lookback:        lookback,
		nowFn:           nowFn,
		prCache:         make(map[string]prStateCacheEntry),
	}
}

// HasStaging reports whether an optional staging tenant client is configured.
func (s *Store) HasStaging() bool {
	return s != nil && s.stagingClient != nil
}

// ProjectsForEnv returns the sorted configured project catalog for the requested environment.
func (s *Store) ProjectsForEnv(env string) []ProjectItem {
	if s == nil {
		return []ProjectItem{}
	}
	normalized, err := normalizeStoreEnv(env)
	if err != nil {
		return []ProjectItem{}
	}
	return buildProjectItems(s.projectMetasForEnv(normalized), normalized)
}

// RunEnricher optionally mutates raw runs (for example, folding retained stream envelopes
// into non-terminal runs) prior to domain projection.
type RunEnricher func(ctx context.Context, env string, runs []RawRun)

// Floor fetches runs from the requested tenant and projects the filtered Factory Floor view.
func (s *Store) Floor(ctx context.Context, filter FloorFilter) (FloorResponse, error) {
	return s.FloorWithEnricher(ctx, filter, nil)
}

// FloorWithEnricher fetches runs from the requested tenant, runs optional enricher before
// projection, and projects the filtered Factory Floor view.
func (s *Store) FloorWithEnricher(ctx context.Context, filter FloorFilter, enrich RunEnricher) (FloorResponse, error) {
	if s == nil {
		return FloorResponse{}, ErrTenantNotConfigured
	}
	env, client, err := s.tenantForEnv(filter.Env)
	if err != nil {
		return FloorResponse{}, err
	}

	now := s.nowFn().UTC()
	runs, err := client.ListRuns(ctx, now.Add(-s.lookback))
	if err != nil {
		return FloorResponse{}, err
	}
	hints := extractSandboxSlotHints(runs)
	runs = filterVisibleFloorRuns(runs)
	attachSandboxSlotHints(runs, hints)
	if enrich != nil && len(runs) > 0 {
		enrich(ctx, env, runs)
	}
	metas := s.projectMetasForEnv(env)
	s.enrichCompoundPRStates(ctx, metas, runs, now)

	filter.Env = env
	return ProjectFloor(runs, env, s.HasStaging(), metas, filter, now), nil
}

// Run fetches a single workflow run from the requested tenant and projects its multi-phase RunDetail.
func (s *Store) Run(ctx context.Context, env, runID string) (RunDetail, error) {
	return s.RunWithEnricher(ctx, env, runID, nil)
}

// RunWithEnricher fetches a single workflow run, runs optional enricher on the RawRun before
// domain projection, and projects its multi-phase RunDetail.
func (s *Store) RunWithEnricher(ctx context.Context, env, runID string, enrich func(*RawRun)) (RunDetail, error) {
	if s == nil {
		return RunDetail{}, ErrTenantNotConfigured
	}
	trimmedID := strings.TrimSpace(runID)
	if trimmedID == "" {
		return RunDetail{}, ErrInvalidRunID
	}

	resolvedEnv, client, err := s.tenantForEnv(env)
	if err != nil {
		return RunDetail{}, err
	}

	raw, err := client.GetRun(ctx, trimmedID)
	if err != nil {
		return RunDetail{}, err
	}
	if enrich != nil {
		enrich(&raw)
	}

	now := s.nowFn().UTC()
	metas := s.projectMetasForEnv(resolvedEnv)
	rawSlice := []RawRun{raw}
	s.enrichCompoundPRStates(ctx, metas, rawSlice, now)
	raw = rawSlice[0]
	projIndex := buildProjectIndex(metas)
	rc := extractRunContext(raw, projIndex)
	projectMeta, _ := projIndex.lookup(cmp.Or(rc.repo, rc.projectName))

	return ProjectRunDetail(raw, resolvedEnv, projectMeta, now), nil
}

func (s *Store) enrichCompoundPRStates(ctx context.Context, metas []ProjectMeta, runs []RawRun, now time.Time) {
	if s == nil || s.prStateChecker == nil || len(runs) == 0 {
		return
	}
	projIndex := buildProjectIndex(metas)
	for i := range runs {
		if strings.TrimSpace(runs[i].CompoundPRState) != "" {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(runs[i].Status), statusCompleted) {
			continue
		}
		if normalizeWorkflowName(runs[i].Workflow, runs[i].DisplayName) != workflowCompoundFlow {
			continue
		}
		rc := extractRunContext(runs[i], projIndex)
		if rc.codePRNumber <= 0 || strings.TrimSpace(rc.repo) == "" {
			continue
		}
		projectMeta, _ := projIndex.lookup(cmp.Or(rc.repo, rc.projectName))
		if state := s.lookupPRStateCached(ctx, projectMeta, rc.repo, rc.codePRNumber, now); state != "" {
			runs[i].CompoundPRState = state
		}
	}
}

func (s *Store) lookupPRStateCached(ctx context.Context, project ProjectMeta, repo string, number int, now time.Time) string {
	key := fmt.Sprintf("%s#%d", normalizeRepoKey(repo), number)
	s.prMu.Lock()
	if entry, ok := s.prCache[key]; ok && now.Sub(entry.checkedAt) < prStateCacheTTL {
		s.prMu.Unlock()
		return entry.state
	}
	s.prMu.Unlock()

	lookupCtx, cancel := context.WithTimeout(ctx, prStateLookupTimeout)
	defer cancel()
	state, err := s.prStateChecker(lookupCtx, project, repo, number)
	if err != nil {
		return ""
	}
	normalized := strings.ToLower(strings.TrimSpace(state))
	if normalized == "" {
		return ""
	}
	s.prMu.Lock()
	if s.prCache == nil {
		s.prCache = make(map[string]prStateCacheEntry)
	}
	s.prCache[key] = prStateCacheEntry{state: normalized, checkedAt: now}
	s.prMu.Unlock()
	return normalized
}

func filterVisibleFloorRuns(runs []RawRun) []RawRun {
	if len(runs) == 0 {
		return runs
	}
	out := make([]RawRun, 0, len(runs))
	for _, run := range runs {
		if IsHiddenFloorWorkflow(run.Workflow, run.DisplayName) {
			continue
		}
		out = append(out, run)
	}
	return out
}

func (s *Store) tenantForEnv(rawEnv string) (string, TenantClient, error) {
	env, err := normalizeStoreEnv(rawEnv)
	if err != nil {
		return "", nil, err
	}
	if env == EnvStaging {
		if s.stagingClient == nil {
			return "", nil, ErrStagingNotConfigured
		}
		return EnvStaging, s.stagingClient, nil
	}
	if s.prodClient == nil {
		return "", nil, ErrTenantNotConfigured
	}
	return EnvProd, s.prodClient, nil
}

func (s *Store) projectMetasForEnv(env string) []ProjectMeta {
	if env == EnvStaging {
		return s.stagingProjects
	}
	return s.prodProjects
}

func normalizeStoreEnv(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", EnvProd:
		return EnvProd, nil
	case EnvStaging:
		return EnvStaging, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidEnv, raw)
	}
}

func projectMapToMetas(projects map[string]linear.ProjectConfig, defaultEnv string) []ProjectMeta {
	if len(projects) == 0 {
		return nil
	}
	out := make([]ProjectMeta, 0, len(projects))
	for _, name := range slices.Sorted(maps.Keys(projects)) {
		cfg := projects[name]
		runner := strings.ToLower(strings.TrimSpace(cfg.CodeRunner))
		if runner == "" {
			runner = "firecracker"
		}
		pEnv := strings.ToLower(strings.TrimSpace(cfg.Env))
		if pEnv == "" {
			pEnv = defaultEnv
		}
		out = append(out, ProjectMeta{
			Name:        strings.TrimSpace(name),
			Repo:        strings.Trim(strings.TrimSpace(cfg.Repo), "/"),
			Env:         pEnv,
			CodeRunner:  runner,
			GitProvider: strings.ToLower(strings.TrimSpace(cfg.GitProvider)),
			GitRemote:   strings.TrimSpace(cfg.GitRemote),
		})
	}
	return out
}
