package cockpit

import (
	"cmp"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"hatchery/internal/trajectory"
)

const (
	workflowDevFlow         = "dev-flow"
	workflowBugFlow         = "bug-flow"
	workflowExploratoryFlow = "exploratory-flow"
	workflowCompoundFlow    = "compound-flow"
	workflowCompoundRevise  = "compound-revise"
	workflowFeedbackFlow    = "feedback-flow"

	statusQueued    = "QUEUED"
	statusRunning   = "RUNNING"
	statusCompleted = "COMPLETED"
	statusFailed    = "FAILED"
	statusCancelled = "CANCELLED"

	stateDone    = "done"
	stateActive  = "active"
	statePending = "pending"
	stateFailed  = "failed"

	rowStateActive    = "active"
	rowStateQueued    = "queued"
	rowStateTesting   = "testing"
	rowStateDone      = "done"
	rowStateCancelled = "cancelled"
	rowStateFailed    = "failed"

	hbLive     = "live"
	hbThinking = "thinking"
	hbStalled  = "stalled"
	hbIdle     = "idle"

	ctaKindPR     = "pr"
	ctaKindLinear = "linear"
)

// ProjectMeta describes a configured repository/project for slot and catalog projection.
type ProjectMeta struct {
	Name        string `json:"name"`
	Repo        string `json:"repo"`
	Env         string `json:"env"`
	CodeRunner  string `json:"code_runner"`
	GitProvider string `json:"git_provider,omitempty"`
	GitRemote   string `json:"git_remote,omitempty"`
}

// SandboxSlotHint captures authoritative child sandbox-job / ios-sandbox-job
// execution state for a parent workflow run when observed from the engine.
type SandboxSlotHint struct {
	Slot       string     `json:"slot,omitempty"`
	State      string     `json:"state,omitempty"`
	EnqueuedAt time.Time  `json:"enqueued_at,omitzero"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
}

// RawRun is a workflow-engine-agnostic representation of a single workflow execution.
type RawRun struct {
	RunID           string           `json:"run_id"`
	Env             string           `json:"env,omitempty"`
	Workflow        string           `json:"workflow"`
	Status          string           `json:"status"`
	DisplayName     string           `json:"display_name,omitempty"`
	CreatedAt       time.Time        `json:"created_at"`
	StartedAt       *time.Time       `json:"started_at,omitempty"`
	FinishedAt      *time.Time       `json:"finished_at,omitempty"`
	UpdatedAt       *time.Time       `json:"updated_at,omitempty"`
	ErrorMessage    string           `json:"error_message,omitempty"`
	Input           map[string]any   `json:"input,omitempty"`
	Output          map[string]any   `json:"output,omitempty"`
	Metadata        map[string]any   `json:"metadata,omitempty"`
	Tasks           []RawTaskRun     `json:"tasks,omitempty"`
	LiveActivity    []ActivityEntry  `json:"live_activity,omitempty"`
	LatestCursor    string           `json:"latest_cursor,omitempty"`
	LastHeartbeatAt *time.Time       `json:"last_heartbeat_at,omitempty"`
	SandboxHint     *SandboxSlotHint `json:"sandbox_hint,omitempty"`
	CompoundPRState string           `json:"compound_pr_state,omitempty"`
}

// RawTaskRun is a workflow-engine-agnostic representation of one DAG task inside a RawRun.
type RawTaskRun struct {
	TaskID       string         `json:"task_id"`
	TaskName     string         `json:"task_name"`
	DisplayName  string         `json:"display_name,omitempty"`
	Status       string         `json:"status"`
	Attempt      int            `json:"attempt,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	StartedAt    *time.Time     `json:"started_at,omitempty"`
	FinishedAt   *time.Time     `json:"finished_at,omitempty"`
	DurationMs   int            `json:"duration_ms,omitempty"`
	ErrorMessage string         `json:"error_message,omitempty"`
	Input        map[string]any `json:"input,omitempty"`
	Output       map[string]any `json:"output,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

type phaseSpec struct {
	key       string
	label     string
	title     string
	tasks     []string
	isVirtual bool
}

type runContext struct {
	run                    RawRun
	workflow               string
	issueID                string
	issueURL               string
	repo                   string
	gitProvider            string
	gitRemote              string
	title                  string
	codeRunner             string
	changeDir              string
	proposalPRNumber       int
	proposalPRURL          string
	designPRNumber         int
	designPRURL            string
	codePRNumber           int
	codePRURL              string
	finalState             string
	autoMerged             bool
	shortCircuited         bool
	prApproved             bool
	verifyingIssueID       string
	explicitStatus         string
	needsHuman             bool
	needsHumanReason       string
	awaitingApproval       string
	prOpenedAt             time.Time
	trace                  []string
	modelsByRole           map[string]string
	tasksByName            map[string]RawTaskRun
	projectName            string
	recordedIssueID        string
	outputCodeRunner       string
	feedbackSource         string
	submissionID           string
	feedbackKind           string
	disposition            string
	matchedIssueID         string
	duplicateDelivery      bool
	feedbackSummary        string
	intakeState            string
	currentAction          string
	currentActionKind      string
	actionStartedAt        time.Time
	foldedHeartbeatState   string
	foldedHeartbeatHealthy bool
	hasFoldedHeartbeat     bool
	foldedHeartbeatAt      time.Time
	compoundPRState        string
	compoundSummary        string
}

var (
	reApprovedInRounds = regexp.MustCompile(`(?i)\bapproved\s+in\s+\d+\s+rounds?\b`)
	reNRounds          = regexp.MustCompile(`(?i)\b\d+\s+rounds?\b`)
	reRoundN           = regexp.MustCompile(`(?i)\bround\s+\d+\b(?:\s*[:·-]\s*)?`)
	reCycleAttempt     = regexp.MustCompile(`(?i)\b(?:cycle|attempt|pass|rev(?:ision)?)\s+\d+(?:\s*/\s*\d+)?\b`)
	reNumericFraction  = regexp.MustCompile(`(^|[\s(·:-])\d+\s*/\s*\d+($|[\s)·,:;-])`)
	reEmptyParens      = regexp.MustCompile(`\(\s*\)`)
	reMultiSpace       = regexp.MustCompile(`\s{2,}`)
	reMultiSep         = regexp.MustCompile(`(?:\s*[·|]\s*){2,}`)
)

// StripRoundClutter removes round/cycle/fraction counters ("Approved in 2 rounds",
// "2/3", "Round 1", "2 ROUNDS") while preserving meaningful present-tense text.
func StripRoundClutter(text string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	s = reApprovedInRounds.ReplaceAllString(s, "")
	s = reNRounds.ReplaceAllString(s, "")
	s = reRoundN.ReplaceAllString(s, "")
	s = reCycleAttempt.ReplaceAllString(s, "")
	for {
		next := reNumericFraction.ReplaceAllString(s, "$1$2")
		if next == s {
			break
		}
		s = next
	}
	s = reEmptyParens.ReplaceAllString(s, "")
	s = reMultiSep.ReplaceAllString(s, " · ")
	s = reMultiSpace.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "·|-:;,")
	return strings.TrimSpace(s)
}

// ProjectFloor projects raw workflow runs and configured projects into the Factory Floor response.
func ProjectFloor(
	runs []RawRun,
	env string,
	hasStaging bool,
	projects []ProjectMeta,
	filter FloorFilter,
	now time.Time,
) FloorResponse {
	if now.IsZero() {
		now = time.Now().UTC()
	}

	projIndex := buildProjectIndex(projects)
	projectItems := buildProjectItems(projects, env)
	activeCountByRepo := make(map[string]int)

	type pendingActive struct {
		rc        runContext
		phases    []PhaseDetail
		candidate SlotCandidate
	}

	var needsYouCards []needsYouItem
	var failedItems []recentRowItem
	var activeCandidates []pendingActive
	var slotCandidates []SlotCandidate
	var testingItems []recentRowItem
	var recentItems []recentRowItem
	sandboxHints := extractSandboxSlotHints(runs)

	for _, run := range runs {
		if IsHiddenFloorWorkflow(run.Workflow, run.DisplayName) {
			continue
		}
		if run.SandboxHint == nil {
			if hint, ok := sandboxHints[strings.TrimSpace(run.RunID)]; ok {
				h := hint
				run.SandboxHint = &h
			}
		}
		reconcileActiveTasksIntoRun(&run)
		rc := extractRunContext(run, projIndex)
		phases := buildPhaseDetails(rc, now)

		if isTerminalStatus(run.Status) {
			if isOpenCompoundPRNeedsReview(rc) {
				needsYouCards = append(needsYouCards, needsYouItem{card: buildCompoundNeedsYouCard(rc, now), workKeyID: floorWorkItemIdentity(rc), createdAt: run.CreatedAt})
				continue
			}
			row, finishedAt := buildRecentFloorRow(rc, phases, now)
			appendTerminalFloorRow(recentRowItem{row: row, workKeyID: floorWorkItemIdentity(rc), createdAt: run.CreatedAt, finishedAt: finishedAt}, &failedItems, &testingItems, &recentItems)
			continue
		}

		incrementActiveCount(activeCountByRepo, rc)

		if card, ok := buildNeedsYouCard(rc, phases, now); ok {
			needsYouCards = append(needsYouCards, needsYouItem{card: card, workKeyID: floorWorkItemIdentity(rc), createdAt: run.CreatedAt})
			continue
		}

		slot := effectiveExecutionSlot(rc)
		cand := buildSlotCandidate(rc, slot)
		activeCandidates = append(activeCandidates, pendingActive{rc: rc, phases: phases, candidate: cand})
		slotCandidates = append(slotCandidates, cand)
	}

	slots, assignments := ResolveSlotsForEnv(env, slotCandidates, now)
	applyActiveCounts(projectItems, activeCountByRepo)

	activeRows := make([]activeRowItem, 0, len(activeCandidates))
	for _, item := range activeCandidates {
		assign := assignments[item.rc.run.RunID]
		row := buildActiveFloorRow(item.rc, item.phases, assign, now)
		activeRows = append(activeRows, activeRowItem{row: row, workKeyID: floorWorkItemIdentity(item.rc), createdAt: item.rc.run.CreatedAt})
	}
	needsYouCards = deduplicateCompoundNeedsYou(needsYouCards)
	failedItems = filterSupersededFailedItems(failedItems, needsYouCards, activeRows, slices.Concat(recentItems, testingItems))

	needsYou := sortAndFilterNeedsYou(needsYouCards, filter, projIndex)
	failedRows := sortAndFilterRecentRows(failedItems, filter, projIndex)
	activeQueued := sortAndFilterActiveRows(activeRows, filter, projIndex)
	inTesting := sortAndFilterRecentRows(testingItems, filter, projIndex)
	recentlyMoved := sortAndFilterRecentRows(recentItems, filter, projIndex)

	return FloorResponse{
		Env:           env,
		HasStaging:    hasStaging,
		UpdatedAt:     now.UTC(),
		Slots:         slots,
		Projects:      projectItems,
		TotalProjects: len(projectItems),
		NeedsYou:      needsYou,
		Failed:        failedRows,
		ActiveQueued:  activeQueued,
		InTesting:     inTesting,
		RecentlyMoved: recentlyMoved,
	}
}

func appendTerminalFloorRow(item recentRowItem, failedItems, testingItems, recentItems *[]recentRowItem) {
	switch item.row.RowState {
	case rowStateFailed:
		*failedItems = append(*failedItems, item)
	case rowStateTesting:
		*testingItems = append(*testingItems, item)
	default:
		*recentItems = append(*recentItems, item)
	}
}

// ProjectRunDetail projects a single workflow run into the full clickable multi-phase inspection sheet.
func ProjectRunDetail(run RawRun, env string, project ProjectMeta, now time.Time) RunDetail {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	reconcileActiveTasksIntoRun(&run)
	var projList []ProjectMeta
	if project.Name != "" || project.Repo != "" {
		projList = []ProjectMeta{project}
	}
	rc := extractRunContext(run, buildProjectIndex(projList))
	phases, totalCost, totalTokens := buildPhaseDetailsWithMetrics(rc, now)

	activePhase := resolveActivePhaseKey(phases)
	executing := isActivelyExecuting(rc) && !isNeedsHumanGate(rc) && !isAwaitingPRApproval(rc)
	hb := resolveRunHeartbeat(executing, rc, now)
	elapsed := computeRunElapsed(run, now)

	activity := sanitizeActivityEntries(run.LiveActivity)
	artifacts := buildArtifacts(rc)

	runEnv := cmp.Or(strings.TrimSpace(env), strings.TrimSpace(run.Env), "prod")

	return RunDetail{
		RunID:               run.RunID,
		Env:                 runEnv,
		Workflow:            rc.workflow,
		IssueID:             rc.issueID,
		Repo:                rc.repo,
		Title:               rc.title,
		RunState:            deriveRunDetailState(rc),
		Slot:                SlotForCodeRunner(rc.codeRunner),
		ActivePhase:         activePhase,
		HeartbeatState:      hb.state,
		HeartbeatAgeSeconds: hb.ageSeconds,
		CurrentAction:       hb.action,
		CurrentActionKind:   hb.actionKind,
		ActionAgeSeconds:    hb.actionAgeSeconds,
		ElapsedSeconds:      elapsed,
		TotalCostUSD:        roundUSD(totalCost),
		TotalTokens:         totalTokens,
		TotalTokensLabel:    formatCompactTokens(totalTokens),
		Artifacts:           artifacts,
		Phases:              phases,
		LiveActivity:        activity,
		LatestCursor:        strings.TrimSpace(run.LatestCursor),
	}
}

func deriveRunDetailState(rc runContext) string {
	if isOpenCompoundPRNeedsReview(rc) {
		return "needs_you"
	}
	if isTerminalStatus(rc.run.Status) {
		return deriveRecentRowState(rc)
	}
	if isNeedsHumanGate(rc) || isAwaitingPRApproval(rc) {
		return "needs_you"
	}
	if rc.run.SandboxHint != nil && strings.EqualFold(strings.TrimSpace(rc.run.SandboxHint.State), rowStateQueued) {
		return rowStateQueued
	}
	if isActivelyExecuting(rc) {
		return rowStateActive
	}
	return rowStateQueued
}

type projectIndex struct {
	byRepo map[string]ProjectMeta
	byName map[string]ProjectMeta
}

func buildProjectIndex(projects []ProjectMeta) projectIndex {
	idx := projectIndex{
		byRepo: make(map[string]ProjectMeta, len(projects)),
		byName: make(map[string]ProjectMeta, len(projects)),
	}
	for _, p := range projects {
		if repo := normalizeRepoKey(p.Repo); repo != "" {
			idx.byRepo[repo] = p
		}
		if name := strings.ToLower(strings.TrimSpace(p.Name)); name != "" {
			idx.byName[name] = p
		}
	}
	return idx
}

func (idx projectIndex) lookup(repoOrName string) (ProjectMeta, bool) {
	key := normalizeRepoKey(repoOrName)
	if key == "" {
		return ProjectMeta{}, false
	}
	if p, ok := idx.byRepo[key]; ok {
		return p, true
	}
	if p, ok := idx.byName[key]; ok {
		return p, true
	}
	short := repoShortName(key)
	for _, p := range idx.byRepo {
		if strings.EqualFold(repoShortName(p.Repo), short) {
			return p, true
		}
	}
	return ProjectMeta{}, false
}

func buildProjectItems(projects []ProjectMeta, env string) []ProjectItem {
	items := make([]ProjectItem, 0, len(projects))
	for _, p := range projects {
		runner := strings.ToLower(strings.TrimSpace(p.CodeRunner))
		if runner == "" {
			runner = "firecracker"
		}
		pEnv := cmp.Or(strings.ToLower(strings.TrimSpace(p.Env)), env, "prod")
		items = append(items, ProjectItem{
			Name:       strings.TrimSpace(p.Name),
			Repo:       strings.Trim(strings.TrimSpace(p.Repo), "/"),
			Env:        pEnv,
			CodeRunner: runner,
		})
	}
	slices.SortFunc(items, func(a, b ProjectItem) int {
		if c := cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return cmp.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo))
	})
	return items
}

func incrementActiveCount(counts map[string]int, rc runContext) {
	if key := normalizeRepoKey(rc.repo); key != "" {
		counts[key]++
	}
	if key := strings.ToLower(strings.TrimSpace(rc.projectName)); key != "" {
		counts["name:"+key]++
	}
}

func applyActiveCounts(items []ProjectItem, counts map[string]int) {
	for i := range items {
		repoKey := normalizeRepoKey(items[i].Repo)
		nameKey := "name:" + strings.ToLower(strings.TrimSpace(items[i].Name))
		items[i].ActiveCount = max(counts[repoKey], counts[nameKey])
	}
}

func extractRunContext(run RawRun, idx projectIndex) runContext {
	rc := runContext{
		run:             run,
		workflow:        normalizeWorkflowName(run.Workflow, run.DisplayName),
		modelsByRole:    make(map[string]string),
		tasksByName:     make(map[string]RawTaskRun, len(run.Tasks)),
		compoundPRState: strings.ToLower(strings.TrimSpace(run.CompoundPRState)),
	}

	applyPayloadToContext(&rc, run.Input)
	applyPayloadToContext(&rc, run.Metadata)
	applyOutputPayloadToContext(&rc, run.Output)

	sortedTasks := slices.Clone(run.Tasks)
	slices.SortFunc(sortedTasks, compareTaskChrono)
	for _, t := range sortedTasks {
		name := normalizeTaskName(t.TaskName, t.DisplayName)
		if name != "" {
			rc.tasksByName[name] = t
		}
		applyPayloadToContext(&rc, t.Input)
		applyPayloadToContext(&rc, t.Metadata)
		applyOutputPayloadToContext(&rc, t.Output)
	}

	applyContextFallbacks(&rc, idx)
	return rc
}

func applyContextFallbacks(rc *runContext, idx projectIndex) {
	if p, ok := idx.lookup(cmp.Or(rc.repo, rc.projectName)); ok {
		applyProjectMetaFallback(rc, p)
	}
	applyFeedbackContextFallbacks(rc)
	if rc.issueID == "" {
		rc.issueID = fallbackIssueID(*rc)
	}
	if rc.title == "" {
		rc.title = fallbackRunTitle(*rc)
	}
	if rc.changeDir == "" && rc.issueID != "" {
		rc.changeDir = "openspec/changes/" + strings.ToLower(rc.issueID)
	}
	detectTraceSignals(rc)
}

func applyProjectMetaFallback(rc *runContext, p ProjectMeta) {
	if p.Name != "" {
		rc.projectName = p.Name
	}
	rc.repo = cmp.Or(rc.repo, p.Repo)
	rc.gitProvider = cmp.Or(rc.gitProvider, p.GitProvider)
	rc.gitRemote = cmp.Or(rc.gitRemote, p.GitRemote)
	if rc.codeRunner == "" && rc.workflow != workflowFeedbackFlow {
		rc.codeRunner = p.CodeRunner
	}
}

func applyPayloadToContext(rc *runContext, m map[string]any) {
	if len(m) == 0 {
		return
	}
	applyIdentityFields(rc, m)
	applyPRFields(rc, m)
	applyStatusFields(rc, m)
	applyHeartbeatFields(rc, m)
	applyWorkflowSpecificFields(rc, m)
}

func applyHeartbeatFields(rc *runContext, m map[string]any) {
	if v := getString(m, "current_action"); v != "" {
		rc.currentAction = v
	}
	if v := getString(m, "current_action_kind"); v != "" {
		rc.currentActionKind = strings.ToLower(v)
	}
	if v := getString(m, "action_started_at"); v != "" {
		if t, err := parseFlexibleRFC3339(v); err == nil {
			rc.actionStartedAt = t
		}
	}
	if v := getString(m, "heartbeat_state"); v != "" {
		rc.foldedHeartbeatState = strings.ToLower(v)
		rc.hasFoldedHeartbeat = true
	}
	if raw, ok := m["heartbeat_vm_healthy"]; ok {
		if b, ok := raw.(bool); ok {
			rc.foldedHeartbeatHealthy = b
			rc.hasFoldedHeartbeat = true
		}
	}
	if v := getString(m, "heartbeat_at"); v != "" {
		if t, err := parseFlexibleRFC3339(v); err == nil {
			rc.foldedHeartbeatAt = t
			rc.hasFoldedHeartbeat = true
		}
	}
}

func parseFlexibleRFC3339(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, raw)
}

func applyIdentityFields(rc *runContext, m map[string]any) {
	if v := getString(m, "issue_id"); v != "" {
		rc.issueID = v
	}
	if v := getString(m, "issue_url"); v != "" {
		rc.issueURL = v
	}
	if v := getString(m, "repo"); v != "" {
		rc.repo = strings.Trim(v, "/")
	}
	if v := getString(m, "git_provider"); v != "" {
		rc.gitProvider = strings.ToLower(v)
	}
	if v := getString(m, "git_remote"); v != "" {
		rc.gitRemote = v
	}
	if v := getString(m, "project"); v != "" && rc.projectName == "" {
		rc.projectName = v
	}
	if v := getString(m, "title"); v != "" {
		rc.title = v
	}
	if v := getString(m, "code_runner"); v != "" {
		rc.codeRunner = strings.ToLower(v)
	}
	if v := getString(m, "change_dir"); v != "" {
		rc.changeDir = v
	}
	applyModelsMap(rc, m["models"])
	applyModelsMap(rc, m["models_by_role"])
}

func applyPRFields(rc *runContext, m map[string]any) {
	if n := getInt(m, "proposal_pr_number"); n > 0 {
		rc.proposalPRNumber = n
	}
	if v := getString(m, "proposal_pr_url"); v != "" {
		rc.proposalPRURL = v
	}
	if n := getInt(m, "design_pr_number"); n > 0 {
		rc.designPRNumber = n
	}
	if v := getString(m, "design_pr_url"); v != "" {
		rc.designPRURL = v
	}
	if n := getInt(m, "pr_number"); n > 0 {
		rc.codePRNumber = n
	}
	if v := getString(m, "pr_url"); v != "" {
		rc.codePRURL = v
	}
	if v := getString(m, "pr_opened_at"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			rc.prOpenedAt = t
		}
	}
}

func applyStatusFields(rc *runContext, m map[string]any) {
	if v := getString(m, "final_state"); v != "" {
		rc.finalState = v
	}
	if b, ok := getBool(m, "auto_merged"); ok && b {
		rc.autoMerged = true
	}
	if b, ok := getBool(m, "short_circuited"); ok && b {
		rc.shortCircuited = true
	}
	if b, ok := getBool(m, "pr_approved"); ok && b {
		rc.prApproved = true
	}
	if v := getString(m, "verifying_issue_id"); v != "" {
		rc.verifyingIssueID = v
	}
	if v := getString(m, "current_status"); v != "" {
		rc.explicitStatus = v
	}
	if b, ok := getBool(m, "needs_human"); ok {
		rc.needsHuman = b
	}
	if v := getString(m, "needs_human_reason"); v != "" {
		rc.needsHumanReason = v
	}
	if v := getString(m, "awaiting_approval"); v != "" {
		rc.awaitingApproval = strings.ToLower(v)
	}
	applyTraceField(rc, m)
}

func applyTraceField(rc *runContext, m map[string]any) {
	if rawTrace, ok := m["trace"].([]any); ok && len(rawTrace) > 0 {
		rc.trace = rc.trace[:0]
		for _, item := range rawTrace {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				rc.trace = append(rc.trace, strings.TrimSpace(s))
			}
		}
		return
	}
	if rawTrace, ok := m["trace"].([]string); ok && len(rawTrace) > 0 {
		rc.trace = slices.Clone(rawTrace)
	}
}

func applyWorkflowSpecificFields(rc *runContext, m map[string]any) {
	applyFeedbackFields(rc, m)
	if rawProjects, ok := m["projects"].([]any); ok && len(rawProjects) > 0 {
		applyExploratoryProjects(rc, rawProjects)
	}
	if rawTargets, ok := m["targets"].([]any); ok && len(rawTargets) > 0 {
		applyCompoundTargets(rc, rawTargets)
	}
	if rawRepos, ok := m["repos"].([]any); ok && len(rawRepos) > 0 && rc.repo == "" {
		if first, ok := rawRepos[0].(string); ok && strings.TrimSpace(first) != "" {
			rc.repo = strings.Trim(strings.TrimSpace(first), "/")
		}
	}
}

func applyExploratoryProjects(rc *runContext, rawProjects []any) {
	first := rawProjects[0]
	if name, ok := first.(string); ok && strings.TrimSpace(name) != "" {
		if rc.projectName == "" {
			rc.projectName = strings.TrimSpace(name)
		}
		if rc.repo == "" {
			rc.repo = strings.TrimSpace(name)
		}
		return
	}
	pm, ok := first.(map[string]any)
	if !ok {
		return
	}
	if v := getString(pm, "repo"); v != "" && rc.repo == "" {
		rc.repo = strings.Trim(v, "/")
	}
	if v := getString(pm, "project"); v != "" && rc.projectName == "" {
		rc.projectName = v
	}
	if v := getString(pm, "code_runner"); v != "" && rc.codeRunner == "" {
		rc.codeRunner = strings.ToLower(v)
	}
	if rc.verifyingIssueID == "" {
		rc.verifyingIssueID = firstStringInSlice(pm["verified_issues"])
	}
}

func applyCompoundTargets(rc *runContext, rawTargets []any) {
	tm, ok := rawTargets[0].(map[string]any)
	if !ok {
		return
	}
	if v := getString(tm, "repo"); v != "" && rc.repo == "" {
		rc.repo = strings.Trim(v, "/")
	}
	if v := getString(tm, "project"); v != "" && rc.projectName == "" {
		rc.projectName = v
	}
	if n := getInt(tm, "pr_number"); n > 0 && rc.codePRNumber == 0 {
		rc.codePRNumber = n
	}
	if v := getString(tm, "pr_url"); v != "" && rc.codePRURL == "" {
		rc.codePRURL = v
	}
	if v := getString(tm, "pr_state"); v != "" && rc.compoundPRState == "" {
		rc.compoundPRState = strings.ToLower(v)
	}
	if prop, ok := tm["proposal"].(map[string]any); ok {
		if s := getString(prop, "summary"); s != "" && rc.compoundSummary == "" {
			rc.compoundSummary = s
		}
	}
}

func detectTraceSignals(rc *runContext) {
	lastLinearState := ""
	for _, entry := range rc.trace {
		if state, ok := strings.CutPrefix(entry, "linear:"); ok {
			lastLinearState = strings.TrimSpace(state)
		}
		if rc.workflow == workflowFeedbackFlow && strings.Contains(strings.ToLower(entry), "duplicate_delivery") {
			rc.duplicateDelivery = true
		}
	}
	if strings.EqualFold(lastLinearState, "Needs Human") {
		rc.needsHuman = true
	}
	if rc.finalState == "" && (strings.EqualFold(lastLinearState, "Testing") || strings.EqualFold(lastLinearState, "Done")) {
		rc.finalState = lastLinearState
	}
}

func fallbackIssueID(rc runContext) string {
	switch rc.workflow {
	case workflowExploratoryFlow:
		return "QA SWEEP"
	case workflowCompoundFlow, workflowCompoundRevise:
		return "COMPOUND"
	case workflowFeedbackFlow:
		return feedbackFallbackIssueID(rc)
	default:
		if len(rc.run.RunID) >= 8 {
			return strings.ToUpper(rc.run.RunID[:8])
		}
		return strings.ToUpper(rc.run.RunID)
	}
}

func fallbackRunTitle(rc runContext) string {
	switch rc.workflow {
	case workflowExploratoryFlow:
		return "Verify Testing queue & adversarial QA pass"
	case workflowCompoundFlow:
		return "Daily trace friction mining & instruction compounding"
	case workflowCompoundRevise:
		return "Address compound PR review feedback"
	case workflowFeedbackFlow:
		return feedbackFallbackTitle(rc)
	default:
		return cmp.Or(StripRoundClutter(rc.run.DisplayName), rc.workflow)
	}
}

// IsHiddenFloorWorkflow reports whether a Hatchet workflow represents internal
// execution or orchestration plumbing that should not appear on the Factory Floor.
func IsHiddenFloorWorkflow(workflow, displayName string) bool {
	if isHiddenWorkflowToken(workflow) {
		return true
	}
	if strings.TrimSpace(workflow) != "" {
		return false
	}
	return isHiddenDisplayName(displayName)
}

func isHiddenWorkflowToken(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ios-sandbox-job", "ios-read-log", "sandbox-job", "epic-reconcile":
		return true
	default:
		return false
	}
}

func isHiddenDisplayName(displayName string) bool {
	lower := strings.ToLower(strings.TrimSpace(displayName))
	if lower == "" {
		return false
	}
	for _, prefix := range []string{"ios-sandbox-job", "ios-read-log", "sandbox-job", "epic-reconcile", "reconcile"} {
		if lower == prefix || strings.HasPrefix(lower, prefix+"-") {
			return true
		}
	}
	return false
}

func sandboxWorkflowSlot(workflow, displayName string) string {
	for _, candidate := range []string{workflow, displayName} {
		lower := strings.ToLower(strings.TrimSpace(candidate))
		switch {
		case lower == "ios-sandbox-job" || strings.HasPrefix(lower, "ios-sandbox-job-"):
			return SlotMacOSIOS
		case lower == "sandbox-job" || strings.HasPrefix(lower, "sandbox-job-"):
			return SlotLinuxVM
		}
	}
	return ""
}

func extractParentRunID(m map[string]any) string {
	if id := getString(m, "parent_run_id"); id != "" {
		return id
	}
	if nested, ok := m["input"].(map[string]any); ok {
		return getString(nested, "parent_run_id")
	}
	return ""
}

func extractSandboxSlotHints(runs []RawRun) map[string]SandboxSlotHint {
	var hints map[string]SandboxSlotHint
	for _, run := range runs {
		slot := sandboxWorkflowSlot(run.Workflow, run.DisplayName)
		if slot == "" {
			continue
		}
		state := normalizeSandboxHintState(run.Status)
		if state == "" {
			continue
		}
		parentID := extractParentRunID(run.Input)
		if parentID == "" {
			continue
		}
		candidate := SandboxSlotHint{
			Slot:       slot,
			State:      state,
			EnqueuedAt: run.CreatedAt,
			StartedAt:  run.StartedAt,
		}
		if hints == nil {
			hints = make(map[string]SandboxSlotHint)
		}
		if existing, ok := hints[parentID]; ok && !shouldReplaceSandboxHint(existing, candidate) {
			continue
		}
		hints[parentID] = candidate
	}
	return hints
}

func normalizeSandboxHintState(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case statusRunning:
		return "running"
	case statusQueued:
		return rowStateQueued
	default:
		return ""
	}
}

func shouldReplaceSandboxHint(existing, candidate SandboxSlotHint) bool {
	if existing.State == "running" && candidate.State != "running" {
		return false
	}
	if candidate.State == "running" && existing.State != "running" {
		return true
	}
	if candidate.State == "running" {
		if candidate.StartedAt != nil && (existing.StartedAt == nil || candidate.StartedAt.Before(*existing.StartedAt)) {
			return true
		}
		return false
	}
	return !candidate.EnqueuedAt.IsZero() && (existing.EnqueuedAt.IsZero() || candidate.EnqueuedAt.Before(existing.EnqueuedAt))
}

func attachSandboxSlotHints(runs []RawRun, hints map[string]SandboxSlotHint) {
	if len(runs) == 0 || len(hints) == 0 {
		return
	}
	for i := range runs {
		hint, ok := hints[strings.TrimSpace(runs[i].RunID)]
		if !ok {
			continue
		}
		if runs[i].SandboxHint != nil && !shouldReplaceSandboxHint(*runs[i].SandboxHint, hint) {
			continue
		}
		h := hint
		runs[i].SandboxHint = &h
	}
}

func normalizeWorkflowName(raw, displayName string) string {
	for _, candidate := range []string{raw, displayName} {
		lower := strings.ToLower(strings.TrimSpace(candidate))
		switch {
		case strings.Contains(lower, workflowDevFlow):
			return workflowDevFlow
		case strings.Contains(lower, workflowBugFlow):
			return workflowBugFlow
		case strings.Contains(lower, workflowExploratoryFlow):
			return workflowExploratoryFlow
		case strings.Contains(lower, workflowCompoundFlow):
			return workflowCompoundFlow
		case strings.Contains(lower, workflowCompoundRevise):
			return workflowCompoundRevise
		case strings.Contains(lower, workflowFeedbackFlow):
			return workflowFeedbackFlow
		}
	}
	return cmp.Or(strings.ToLower(strings.TrimSpace(raw)), "run")
}

func normalizeTaskName(taskName, displayName string) string {
	for _, candidate := range []string{taskName, displayName} {
		s := strings.TrimSpace(candidate)
		if s == "" {
			continue
		}
		if _, after, ok := strings.Cut(s, ":"); ok && strings.TrimSpace(after) != "" {
			s = strings.TrimSpace(after)
		}
		return strings.ToLower(s)
	}
	return ""
}

func phaseSpecsForWorkflow(workflow string) []phaseSpec {
	switch workflow {
	case workflowDevFlow:
		return []phaseSpec{
			{key: "proposal", label: "PROPOSAL", title: "Proposal Phase Ledger", tasks: []string{"propose-and-review"}},
			{key: "design", label: "DESIGN", title: "Design Phase Ledger", tasks: []string{"design-and-review"}},
			{key: "specs", label: "SPECS", title: "Specs Phase Ledger", tasks: []string{"specs-and-tasks", "plan-demo"}},
			{key: "build", label: "BUILD", title: "Build Phase Ledger", tasks: []string{"open-wip-pr", "apply-change", "ci-and-fix", "code-review"}},
			{key: "final_pr", label: "FINAL PR", title: "Final PR Phase Ledger", tasks: []string{"pr-review"}},
		}
	case workflowBugFlow:
		return []phaseSpec{
			{key: "reproduce", label: "REPRODUCE", title: "Reproduce Phase Ledger", tasks: []string{"reproduce"}},
			{key: "fix", label: "FIX", title: "Fix Phase Ledger", tasks: []string{"fix-bug", "open-pr", "code-review"}},
			{key: "ci_merge", label: "CI & MERGE", title: "CI & Merge Phase Ledger", tasks: []string{"ci-and-fix", "merge-pr"}},
			{key: "testing", label: "TESTING", title: "Testing Phase Ledger", isVirtual: true},
		}
	case workflowExploratoryFlow:
		return []phaseSpec{
			{key: "exploratory_qa", label: "EXPLORATORY QA", title: "Exploratory QA Phase Ledger", tasks: []string{"verify-testing", "explore-and-file"}},
		}
	case workflowCompoundFlow:
		return []phaseSpec{
			{key: "compound", label: "COMPOUND", title: "Compound Phase Ledger", tasks: []string{"mine-traces", "propose-compound", "eval-gate", "open-compound-pr", "ci-and-fix"}},
		}
	case workflowCompoundRevise:
		return []phaseSpec{
			{key: "compound", label: "COMPOUND", title: "Compound PR Revision Ledger", tasks: []string{"triage-compound-pr", "revise-compound", "eval-and-update-pr", "ci-and-fix"}},
		}
	case workflowFeedbackFlow:
		return []phaseSpec{
			{key: "ingest", label: "INGEST", title: "Ingest & Persist Media", tasks: []string{"ingest-and-persist"}},
			{key: "triage", label: "TRIAGE", title: "Multimodal Agent Triage", tasks: []string{"triage-submission"}},
			{key: "record", label: "RECORD", title: "Record Linear Intake", tasks: []string{"record-triage"}},
		}
	default:
		return []phaseSpec{
			{key: "run", label: "RUN", title: "Run Phase Ledger"},
		}
	}
}

func isPlumbingTask(name string) bool {
	switch name {
	case "intake", "setup-workspace", "design-sync-base", "specs-sync-base",
		"openspec-bootstrap", "macos-checkout", "archive-change", "conclude":
		return true
	default:
		return false
	}
}

func plumbingFailurePhase(workflow, taskName string) string {
	switch workflow {
	case workflowDevFlow:
		switch taskName {
		case "design-sync-base":
			return "design"
		case "specs-sync-base":
			return "specs"
		case "archive-change", "conclude":
			return "final_pr"
		default:
			return "proposal"
		}
	case workflowBugFlow:
		if taskName == "conclude" {
			return "testing"
		}
		return "reproduce"
	default:
		return ""
	}
}

func buildPhaseDetails(rc runContext, now time.Time) []PhaseDetail {
	phases, _, _ := buildPhaseDetailsWithMetrics(rc, now)
	return phases
}

func buildPhaseDetailsWithMetrics(rc runContext, now time.Time) ([]PhaseDetail, float64, int) {
	specs := phaseSpecsForWorkflow(rc.workflow)
	phases := make([]PhaseDetail, 0, len(specs))
	var totalCost float64
	var totalTokens int

	plumbingFailures := collectPlumbingFailures(rc)

	for _, spec := range specs {
		var pd PhaseDetail
		var cost float64
		var tokens int
		if spec.isVirtual && rc.workflow == workflowBugFlow {
			pd = buildBugTestingPhase(rc, spec)
		} else {
			pd, cost, tokens = buildConcretePhase(rc, spec, now)
		}
		if failSteps, ok := plumbingFailures[spec.key]; ok {
			pd.Steps = append(pd.Steps, failSteps...)
			pd.Status = stateFailed
		}
		totalCost += cost
		totalTokens += tokens
		phases = append(phases, pd)
	}

	if totalCost == 0 {
		totalCost = extractCostFromMaps(rc.run.Output, rc.run.Metadata)
	}
	if totalTokens == 0 {
		totalTokens = extractTokensFromMaps(rc.run.Output, rc.run.Metadata)
	}

	reconcilePhaseStatuses(rc, phases)
	return phases, totalCost, totalTokens
}

func collectPlumbingFailures(rc runContext) map[string][]LedgerStepView {
	out := make(map[string][]LedgerStepView)
	for _, t := range rc.run.Tasks {
		name := normalizeTaskName(t.TaskName, t.DisplayName)
		if !isPlumbingTask(name) || !isFailedStatus(t.Status) {
			continue
		}
		phaseKey := plumbingFailurePhase(rc.workflow, name)
		if phaseKey == "" {
			continue
		}
		out[phaseKey] = append(out[phaseKey], LedgerStepView{
			ID:             cmp.Or(t.TaskID, name),
			Title:          taskDisplayTitle(name, stateFailed),
			State:          stateFailed,
			FailureSummary: cmp.Or(StripRoundClutter(t.ErrorMessage), "Task failed"),
		})
	}
	return out
}

func buildConcretePhase(rc runContext, spec phaseSpec, now time.Time) (PhaseDetail, float64, int) {
	pd := PhaseDetail{
		Key:    spec.key,
		Label:  spec.label,
		Title:  spec.title,
		Status: statePending,
		Steps:  []LedgerStepView{},
	}

	taskNames := spec.tasks
	if len(taskNames) == 0 {
		taskNames = collectUnknownWorkflowTaskNames(rc.run.Tasks)
	}

	var phaseCost float64
	var phaseTokens int
	hasDone := false
	hasActive := false
	hasFailed := false
	hasPending := false

	for _, name := range taskNames {
		task, exists := rc.tasksByName[name]
		if !exists {
			if isFeedbackShortCircuited(rc) {
				hasDone = true
				pd.Steps = append(pd.Steps, LedgerStepView{
					ID:       name,
					Title:    taskDisplayTitle(name, statePending),
					State:    stateDone,
					Subtitle: "Skipped (duplicate webhook)",
				})
				continue
			}
			hasPending = true
			pd.Steps = append(pd.Steps, LedgerStepView{
				ID:    name,
				Title: taskDisplayTitle(name, statePending),
				State: statePending,
			})
			continue
		}
		steps, cost, tokens := projectTaskSteps(rc, name, task, now)
		phaseCost += cost
		phaseTokens += tokens
		pd.Steps = append(pd.Steps, steps...)

		switch taskStateToLedgerState(task.Status) {
		case stateFailed:
			hasFailed = true
		case stateActive:
			hasActive = true
		case stateDone:
			hasDone = true
		default:
			hasPending = true
		}
	}

	pd.Status = resolveAggregatePhaseStatus(hasFailed, hasActive, hasDone, hasPending)
	return pd, phaseCost, phaseTokens
}

func collectUnknownWorkflowTaskNames(tasks []RawTaskRun) []string {
	var names []string
	seen := make(map[string]bool)
	for _, t := range tasks {
		name := normalizeTaskName(t.TaskName, t.DisplayName)
		if name == "" || isPlumbingTask(name) || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

func buildBugTestingPhase(rc runContext, spec phaseSpec) PhaseDetail {
	pd := PhaseDetail{
		Key:    spec.key,
		Label:  spec.label,
		Title:  spec.title,
		Status: statePending,
		Steps:  []LedgerStepView{},
	}

	switch {
	case strings.EqualFold(rc.finalState, "Done") || rc.shortCircuited:
		pd.Status = stateDone
		title := "Verified in Testing and moved to Done"
		if rc.shortCircuited {
			title = "Already fixed — skipped to Done"
		}
		pd.Steps = append(pd.Steps, LedgerStepView{
			ID:    "testing-verified",
			Title: title,
			State: stateDone,
		})
	case isCompletedStatus(rc.run.Status) && (strings.EqualFold(rc.finalState, "Testing") || rc.autoMerged):
		pd.Status = stateActive
		subtitle := "Awaiting exploratory QA verification"
		if rc.codePRNumber > 0 {
			subtitle = fmt.Sprintf("PR #%d auto-merged · Awaiting QA verification", rc.codePRNumber)
		}
		pd.Steps = append(pd.Steps, LedgerStepView{
			ID:       "testing-awaiting-qa",
			Title:    "In Testing",
			State:    stateActive,
			Subtitle: subtitle,
		})
	default:
		pd.Steps = append(pd.Steps, LedgerStepView{
			ID:    "testing-pending",
			Title: "Verify fix in Testing",
			State: statePending,
		})
	}
	return pd
}

func reconcilePhaseStatuses(rc runContext, phases []PhaseDetail) {
	if len(phases) == 0 {
		return
	}
	switch {
	case isCompletedStatus(rc.run.Status):
		reconcileCompletedPhases(rc, phases)
	case isFailedStatus(rc.run.Status):
		reconcileFailedPhases(rc, phases)
	case isRunningStatus(rc.run.Status) && !anyPhaseActiveOrFailed(phases):
		reconcileInitialActivePhase(phases)
	}
	promotePriorPhasesDone(phases)
}

func promotePriorPhasesDone(phases []PhaseDetail) {
	furthest := -1
	for i, p := range slices.Backward(phases) {
		if p.Status == stateActive || p.Status == stateFailed || p.Status == stateDone {
			furthest = i
			break
		}
	}
	for i := range furthest {
		if phases[i].Status != stateFailed {
			phases[i].Status = stateDone
		}
	}
}

func reconcileCompletedPhases(rc runContext, phases []PhaseDetail) {
	for i := range phases {
		isBugTesting := rc.workflow == workflowBugFlow && phases[i].Key == "testing"
		if phases[i].Status == statePending && !isBugTesting {
			phases[i].Status = stateDone
		}
	}
}

func reconcileFailedPhases(rc runContext, phases []PhaseDetail) {
	for i := range phases {
		if phases[i].Status == stateFailed {
			return
		}
	}
	if strings.TrimSpace(rc.run.ErrorMessage) == "" {
		return
	}
	idx := lastNonPendingPhaseIndex(phases)
	phases[idx].Status = stateFailed
	phases[idx].Steps = append(phases[idx].Steps, LedgerStepView{
		ID:             "run-failure",
		Title:          "Run Failed",
		State:          stateFailed,
		FailureSummary: StripRoundClutter(rc.run.ErrorMessage),
	})
}

func reconcileInitialActivePhase(phases []PhaseDetail) {
	for i := range phases {
		if phases[i].Status == statePending {
			phases[i].Status = stateActive
			return
		}
	}
}

func anyPhaseActiveOrFailed(phases []PhaseDetail) bool {
	for _, p := range phases {
		if p.Status == stateActive || p.Status == stateFailed {
			return true
		}
	}
	return false
}

func lastNonPendingPhaseIndex(phases []PhaseDetail) int {
	for i, p := range slices.Backward(phases) {
		if p.Status != statePending {
			return i
		}
	}
	return 0
}

func resolveAggregatePhaseStatus(hasFailed, hasActive, hasDone, hasPending bool) string {
	switch {
	case hasFailed:
		return stateFailed
	case hasActive:
		return stateActive
	case hasDone && !hasPending:
		return stateDone
	case hasDone && hasPending:
		return stateActive
	default:
		return statePending
	}
}

func projectTaskSteps(rc runContext, taskName string, task RawTaskRun, now time.Time) ([]LedgerStepView, float64, int) {
	rawSteps := extractRawStepSlice(task.Output, task.Metadata)
	if len(rawSteps) > 0 {
		return projectRichTaskSteps(taskName, task, rawSteps)
	}
	step, cost, tokens := synthesizeSingleTaskStep(rc, taskName, task, now)
	return []LedgerStepView{step}, cost, tokens
}

func projectRichTaskSteps(taskName string, task RawTaskRun, rawSteps []any) ([]LedgerStepView, float64, int) {
	steps := make([]LedgerStepView, 0, len(rawSteps))
	var sumCost float64
	var sumTokens int

	for idx, item := range rawSteps {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		state := normalizeStepState(getString(m, "state"))
		cost := getFloat(m, "cost_usd")
		tokens := extractTokensFromMap(m)
		sumCost += cost
		sumTokens += tokens

		title := StripRoundClutter(getString(m, "title"))
		if title == "" {
			title = taskDisplayTitle(taskName, state)
		}
		steps = append(steps, LedgerStepView{
			ID:              cmp.Or(getString(m, "id"), fmt.Sprintf("%s-%d", taskName, idx+1)),
			Title:           title,
			State:           state,
			DurationSeconds: getFloat(m, "duration_seconds"),
			Subtitle:        StripRoundClutter(getString(m, "subtitle")),
			Path:            getString(m, "path"),
			LinesAdded:      getInt(m, "lines_added"),
			LinesDeleted:    getInt(m, "lines_deleted"),
			Model:           getString(m, "model"),
			CostUSD:         roundUSD(cost),
			Resolution:      getString(m, "resolution"),
			Findings:        extractFindingsFromMap(m),
			FailureSummary:  StripRoundClutter(getString(m, "failure_summary")),
		})
	}

	if sumCost == 0 {
		sumCost = extractCostFromMaps(task.Output, task.Metadata)
	}
	if sumTokens == 0 {
		sumTokens = extractTokensFromMaps(task.Output, task.Metadata)
	}
	return steps, sumCost, sumTokens
}

func synthesizeSingleTaskStep(rc runContext, taskName string, task RawTaskRun, now time.Time) (LedgerStepView, float64, int) {
	state := taskStateToLedgerState(task.Status)
	cost := extractCostFromMaps(task.Output, task.Metadata)
	tokens := extractTokensFromMaps(task.Output, task.Metadata)
	model := resolveTaskModel(rc, taskName, task)
	findings := extractTaskFindings(task)
	failure := resolveTaskFailure(task)
	path := resolveTaskArtifactPath(rc, taskName, task)

	step := LedgerStepView{
		ID:              cmp.Or(task.TaskID, taskName),
		Title:           taskDisplayTitle(taskName, state),
		State:           state,
		DurationSeconds: computeTaskDurationSeconds(task, now),
		Subtitle:        resolveTaskSubtitle(rc, taskName, task, state),
		Path:            path,
		LinesAdded:      max(getInt(task.Metadata, "lines_added"), getInt(task.Output, "lines_added")),
		LinesDeleted:    max(getInt(task.Metadata, "lines_deleted"), getInt(task.Output, "lines_deleted")),
		Model:           model,
		CostUSD:         roundUSD(cost),
		Resolution:      cmp.Or(getString(task.Metadata, "resolution"), getString(task.Output, "resolution")),
		Findings:        findings,
		FailureSummary:  failure,
	}
	return step, cost, tokens
}

func resolveTaskModel(rc runContext, taskName string, task RawTaskRun) string {
	if m := getString(task.Metadata, "model"); m != "" {
		return m
	}
	if m := getString(task.Output, "model"); m != "" {
		return m
	}
	role := defaultRoleForTask(rc.workflow, taskName)
	if role != "" {
		return rc.modelsByRole[role]
	}
	return ""
}

func defaultRoleForTask(workflow, taskName string) string {
	switch taskName {
	case "propose-and-review":
		return "proposer"
	case "design-and-review":
		return "designer"
	case "specs-and-tasks":
		return "spec_tasks"
	case "plan-demo":
		return "demo_planner"
	case "apply-change":
		return "implementer"
	case "code-review":
		if workflow == workflowBugFlow {
			return "bug_reviewer"
		}
		return "code_reviewer"
	case "ci-and-fix":
		return "ci_fixer"
	case "reproduce":
		return "bug_reproducer"
	case "fix-bug":
		return "bug_fixer"
	case "triage-submission":
		return "feedback_triager"
	default:
		return ""
	}
}

func resolveTaskArtifactPath(rc runContext, taskName string, task RawTaskRun) string {
	if p := cmp.Or(getString(task.Metadata, "path"), getString(task.Output, "path")); p != "" {
		return p
	}
	switch taskName {
	case "propose-and-review":
		return rc.changeDir + "/proposal.md"
	case "design-and-review":
		return rc.changeDir + "/design.md"
	case "specs-and-tasks":
		return rc.changeDir + "/tasks.md"
	case "plan-demo":
		return rc.changeDir + "/demo-plan.md"
	case "reproduce":
		return getString(task.Output, "repro_test_path")
	default:
		return ""
	}
}

func resolveTaskSubtitle(rc runContext, taskName string, task RawTaskRun, state string) string {
	if sub := StripRoundClutter(cmp.Or(getString(task.Metadata, "subtitle"), getString(task.Output, "subtitle"))); sub != "" {
		return sub
	}
	if taskName == "ci-and-fix" && state == stateDone {
		if passed, ok := getBool(task.Output, "ci_passed"); ok && passed {
			return "CI checks green"
		}
	}
	if taskName == "reproduce" && state == stateDone {
		if rootCause := StripRoundClutter(getString(task.Output, "root_cause")); rootCause != "" {
			return rootCause
		}
	}
	return resolveFeedbackTaskSubtitle(rc, taskName, task, state)
}

func resolveTaskFailure(task RawTaskRun) string {
	raw := cmp.Or(
		task.ErrorMessage,
		getString(task.Metadata, "failure_summary"),
		getString(task.Output, "failure_summary"),
		getString(task.Output, "failure_excerpt"),
	)
	return StripRoundClutter(raw)
}

func extractTaskFindings(task RawTaskRun) []AdversaryFindingView {
	if findings := extractFindingsFromMap(task.Metadata); len(findings) > 0 {
		return findings
	}
	if findings := extractFindingsFromMap(task.Output); len(findings) > 0 {
		return findings
	}
	feedback := cmp.Or(getString(task.Output, "review_feedback"), getString(task.Output, "demo_feedback"))
	feedback = StripRoundClutter(feedback)
	if feedback == "" {
		return nil
	}
	return []AdversaryFindingView{{Message: feedback}}
}

func extractFindingsFromMap(m map[string]any) []AdversaryFindingView {
	raw, ok := m["findings"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]AdversaryFindingView, 0, len(raw))
	for _, item := range raw {
		fm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		msg := StripRoundClutter(getString(fm, "message"))
		if msg == "" {
			continue
		}
		out = append(out, AdversaryFindingView{
			Severity: strings.ToLower(getString(fm, "severity")),
			Path:     getString(fm, "path"),
			Line:     getInt(fm, "line"),
			Message:  msg,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

var taskDisplayTitles = map[string][2]string{
	"propose-and-review": {"Drafted proposal.md", "Proposal & adversary review"},
	"design-and-review":  {"Drafted design.md", "Design & adversary review"},
	"specs-and-tasks":    {"Authored specs & tasks", "Author specs & tasks"},
	"plan-demo":          {"Authored demo-plan.md", "Author demo plan"},
	"open-wip-pr":        {"Opened WIP Draft PR", "Open WIP Draft PR"},
	"apply-change":       {"Implemented changes", "Implement changes"},
	"code-review":        {"Completed adversary code review", "Adversary code review"},
	"ci-and-fix":         {"Passed CI verification", "Verify CI"},
	"pr-review":          {"Approved final PR", "Final PR review"},
	"reproduce":          {"Reproduced bug with failing test", "Reproduce bug"},
	"fix-bug":            {"Implemented bug fix", "Implement bug fix"},
	"open-pr":            {"Opened bug fix PR", "Open bug fix PR"},
	"merge-pr":           {"Auto-merged PR", "Auto-merge PR"},
	"verify-testing":     {"Verified Testing queue", "Verify Testing queue"},
	"explore-and-file":   {"Explored repository & filed issues", "Explore repository"},
	"mine-traces":        {"Mined friction digests", "Mine friction digests"},
	"propose-compound":   {"Proposed instruction improvements", "Propose improvements"},
	"eval-gate":          {"Evaluated Harbor candidate gate", "Run Harbor eval gate"},
	"open-compound-pr":   {"Opened Compound PR", "Open Compound PR"},
	"triage-compound-pr": {"Triaged Compound PR feedback", "Triage Compound PR feedback"},
	"revise-compound":    {"Revised Compound PR changes", "Revise Compound PR"},
	"eval-and-update-pr": {"Evaluated & pushed Compound revision", "Evaluate & push Compound revision"},
	"ingest-and-persist": {"Ingested feedback & persisted media", "Ingest feedback & persist media"},
	"triage-submission":  {"Completed multimodal triage", "Multimodal agent triage"},
	"record-triage":      {"Recorded Linear intake", "Record Linear intake"},
}

func taskDisplayTitle(taskName, state string) string {
	if pair, ok := taskDisplayTitles[taskName]; ok {
		if state == stateDone {
			return pair[0]
		}
		return pair[1]
	}
	return strings.ReplaceAll(taskName, "-", " ")
}

func buildArtifacts(rc runContext) []ArtifactMicro {
	linearURL := sanitizeProductURL(rc.issueURL)
	propURL := sanitizeProductURL(rc.proposalPRURL)
	designURL := sanitizeProductURL(rc.designPRURL)
	codeURL := sanitizeProductURL(rc.codePRURL)
	fallbackPulls := deriveRepoPullsURL(rc)
	switch rc.awaitingApproval {
	case "proposal":
		propURL = cmp.Or(propURL, fallbackPulls)
	case "design":
		designURL = cmp.Or(designURL, fallbackPulls)
	case "pr", "code", "final_pr":
		codeURL = cmp.Or(codeURL, fallbackPulls)
	}

	switch rc.workflow {
	case workflowDevFlow:
		return []ArtifactMicro{
			makeLinearArtifact(linearURL),
			makePRArtifact("proposal", "Proposal", rc.proposalPRNumber, propURL),
			makePRArtifact("design", "Design", rc.designPRNumber, designURL),
			makePRArtifact("code", "Code", rc.codePRNumber, codeURL),
		}
	case workflowBugFlow:
		return []ArtifactMicro{
			makeLinearArtifact(linearURL),
			makePRArtifact("code", "Code", rc.codePRNumber, codeURL),
		}
	case workflowCompoundFlow, workflowCompoundRevise:
		return []ArtifactMicro{
			makePRArtifact("code", "Code", rc.codePRNumber, codeURL),
		}
	case workflowFeedbackFlow:
		if linearURL != "" {
			return []ArtifactMicro{makeLinearArtifact(linearURL)}
		}
		return []ArtifactMicro{}
	default:
		if linearURL != "" {
			return []ArtifactMicro{makeLinearArtifact(linearURL)}
		}
		return []ArtifactMicro{}
	}
}

func makeLinearArtifact(linearURL string) ArtifactMicro {
	if linearURL != "" {
		return ArtifactMicro{
			Kind:      "linear",
			Label:     "Linear",
			URL:       linearURL,
			Available: true,
		}
	}
	return ArtifactMicro{
		Kind:      "linear",
		Label:     "Linear —",
		Available: false,
	}
}

func makePRArtifact(kind, prefix string, num int, prURL string) ArtifactMicro {
	if prURL != "" {
		label := prefix
		if num > 0 {
			label = fmt.Sprintf("%s #%d", prefix, num)
		}
		return ArtifactMicro{
			Kind:      kind,
			Label:     label,
			URL:       prURL,
			Available: true,
		}
	}
	return ArtifactMicro{
		Kind:      kind,
		Label:     prefix + " —",
		Available: false,
	}
}

// sanitizeProductURL ensures only http/https product-surface URLs (Linear, Forgejo, GitHub)
// are emitted, strictly blocking any Hatchet or Langfuse links.
func sanitizeProductURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	if u.Host == "" || isForbiddenTelemetryURL(u) {
		return ""
	}
	return trimmed
}

func isForbiddenTelemetryURL(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	pathLower := strings.ToLower(u.Path)

	if strings.Contains(host, "hatchet") || strings.Contains(host, "langfuse") {
		return true
	}
	switch port {
	case "8450", "8091", "8092", "8094":
		return true
	}
	if strings.Contains(pathLower, "/hatchet") || strings.Contains(pathLower, "/langfuse") {
		return true
	}
	if strings.Contains(pathLower, "/api/public/otel") || strings.Contains(pathLower, "/workflow-runs/") {
		return true
	}
	return false
}

func isNeedsHumanGate(rc runContext) bool {
	return rc.needsHuman
}

func isAwaitingPRApproval(rc runContext) bool {
	_, _, _, ok := detectPRApprovalGate(rc)
	return ok
}

func detectPRApprovalGate(rc runContext) (gateKind string, prNumber int, prURL string, ok bool) {
	if rc.awaitingApproval == "none" {
		return "", 0, "", false
	}
	if kind, num, link, found := detectExplicitPRGate(rc); found {
		return kind, num, link, true
	}
	return detectRunningTaskPRGate(rc)
}

func detectExplicitPRGate(rc runContext) (gateKind string, prNumber int, prURL string, ok bool) {
	fallbackPulls := deriveRepoPullsURL(rc)
	switch rc.awaitingApproval {
	case "proposal":
		return "proposal", rc.proposalPRNumber, cmp.Or(sanitizeProductURL(rc.proposalPRURL), fallbackPulls), true
	case "design":
		return "design", rc.designPRNumber, cmp.Or(sanitizeProductURL(rc.designPRURL), fallbackPulls), true
	case "pr", "code", "final_pr":
		return "code", rc.codePRNumber, cmp.Or(sanitizeProductURL(rc.codePRURL), fallbackPulls), true
	default:
		return "", 0, "", false
	}
}

func deriveRepoPullsURL(rc runContext) string {
	raw := strings.TrimSpace(rc.gitRemote)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	cleanPath := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
	cleanPath = strings.TrimRight(cleanPath, "/")
	if cleanPath == "" && rc.repo != "" {
		cleanPath = "/" + strings.Trim(rc.repo, "/")
	}
	if cleanPath == "" {
		return ""
	}
	suffix := "/pulls"
	if strings.EqualFold(rc.gitProvider, "gitlab") {
		suffix = "/-/merge_requests"
	}
	u.Path = cleanPath + suffix
	return sanitizeProductURL(u.String())
}

func effectiveExecutionSlot(rc runContext) string {
	switch rc.workflow {
	case "epic-launch", "epic-reconcile", workflowCompoundFlow, workflowCompoundRevise:
		return SlotLinuxVM
	}
	baseSlot := SlotForCodeRunner(rc.codeRunner)
	if baseSlot != SlotMacOSIOS {
		return baseSlot
	}
	if rc.workflow == workflowDevFlow && isLinuxHostedDevFlowTask(activeRunningTaskName(rc.run.Tasks)) {
		return SlotLinuxVM
	}
	return baseSlot
}

func isLinuxHostedDevFlowTask(taskName string) bool {
	switch taskName {
	case "intake", "setup-workspace", "openspec-bootstrap", "propose-and-review",
		"design-sync-base", "design-and-review", "specs-sync-base", "specs-and-tasks",
		"plan-demo", "open-wip-pr", "archive-change", "conclude":
		return true
	default:
		return false
	}
}

func detectRunningTaskPRGate(rc runContext) (gateKind string, prNumber int, prURL string, ok bool) {
	if taskRunning(rc, "propose-and-review") && (rc.proposalPRNumber > 0 || rc.proposalPRURL != "") {
		return "proposal", rc.proposalPRNumber, sanitizeProductURL(rc.proposalPRURL), true
	}
	if taskRunning(rc, "design-and-review") && (rc.designPRNumber > 0 || rc.designPRURL != "") {
		return "design", rc.designPRNumber, sanitizeProductURL(rc.designPRURL), true
	}
	if taskRunning(rc, "pr-review") && !rc.prApproved {
		return "code", rc.codePRNumber, sanitizeProductURL(rc.codePRURL), true
	}
	return "", 0, "", false
}

func taskRunning(rc runContext, name string) bool {
	task, exists := rc.tasksByName[name]
	return exists && isRunningStatus(task.Status)
}

func isOpenCompoundPRNeedsReview(rc runContext) bool {
	return rc.workflow == workflowCompoundFlow &&
		strings.EqualFold(strings.TrimSpace(rc.run.Status), statusCompleted) &&
		rc.codePRNumber > 0 &&
		rc.compoundPRState == "open"
}

func buildCompoundNeedsYouCard(rc runContext, now time.Time) FloorCard {
	openedAt := rc.prOpenedAt
	if openedAt.IsZero() && rc.run.FinishedAt != nil {
		openedAt = *rc.run.FinishedAt
	}
	if openedAt.IsZero() {
		openedAt = rc.run.CreatedAt
	}
	ctaURL := sanitizeProductURL(rc.codePRURL)
	if ctaURL == "" {
		ctaURL = deriveRepoPullsURL(rc)
	}
	title := cmp.Or(strings.TrimSpace(rc.compoundSummary), rc.title)
	return FloorCard{
		RunID:    rc.run.RunID,
		IssueID:  rc.issueID,
		Repo:     rc.repo,
		Workflow: rc.workflow,
		Title:    title,
		Badge:    "Awaiting Compound PR Review",
		Subtitle: formatPRGateSubtitle("Compound", rc.codePRNumber, openedAt, now),
		CTALabel: fmt.Sprintf("Review PR #%d", rc.codePRNumber),
		CTAURL:   ctaURL,
		CTAKind:  ctaKindPR,
	}
}

func deduplicateCompoundNeedsYou(items []needsYouItem) []needsYouItem {
	if len(items) <= 1 {
		return items
	}
	latestIdxByKey := make(map[string]int, len(items))
	for i, item := range items {
		if item.card.Workflow != workflowCompoundFlow {
			continue
		}
		key := normalizeRepoKey(item.card.Repo) + "|" + strings.ToLower(strings.TrimSpace(item.card.CTALabel))
		if prevIdx, exists := latestIdxByKey[key]; !exists || item.createdAt.After(items[prevIdx].createdAt) {
			latestIdxByKey[key] = i
		}
	}
	out := make([]needsYouItem, 0, len(items))
	for i, item := range items {
		if item.card.Workflow != workflowCompoundFlow {
			out = append(out, item)
			continue
		}
		key := normalizeRepoKey(item.card.Repo) + "|" + strings.ToLower(strings.TrimSpace(item.card.CTALabel))
		if latestIdxByKey[key] == i {
			out = append(out, item)
		}
	}
	return out
}

func buildNeedsYouCard(rc runContext, phases []PhaseDetail, now time.Time) (FloorCard, bool) {
	if isNeedsHumanGate(rc) {
		badge := "Needs Human"
		if reason := StripRoundClutter(rc.needsHumanReason); reason != "" {
			badge = "Needs Human · " + reason
		}
		phaseLabel := activePhaseLabel(phases)
		subtitle := "Paused · Workspace preserved"
		if phaseLabel != "" {
			subtitle = fmt.Sprintf("Paused in %s · Workspace preserved", phaseLabel)
		}
		return FloorCard{
			RunID:    rc.run.RunID,
			IssueID:  rc.issueID,
			Repo:     rc.repo,
			Workflow: rc.workflow,
			Title:    rc.title,
			Badge:    badge,
			Subtitle: subtitle,
			CTALabel: "Open in Linear",
			CTAURL:   sanitizeProductURL(rc.issueURL),
			CTAKind:  ctaKindLinear,
		}, true
	}

	gateKind, prNum, prURL, ok := detectPRApprovalGate(rc)
	if !ok {
		return FloorCard{}, false
	}

	badge, prefix := prGateLabels(gateKind)
	subtitle := formatPRGateSubtitle(prefix, prNum, rc.prOpenedAt, now)
	ctaLabel := "Review PR"
	if prNum > 0 {
		ctaLabel = fmt.Sprintf("Review PR #%d", prNum)
	}

	return FloorCard{
		RunID:    rc.run.RunID,
		IssueID:  rc.issueID,
		Repo:     rc.repo,
		Workflow: rc.workflow,
		Title:    rc.title,
		Badge:    badge,
		Subtitle: subtitle,
		CTALabel: ctaLabel,
		CTAURL:   prURL,
		CTAKind:  ctaKindPR,
	}, true
}

func prGateLabels(gateKind string) (badge, prefix string) {
	switch gateKind {
	case "proposal":
		return "Awaiting Proposal Approval", "[Proposal]"
	case "design":
		return "Awaiting Design Approval", "[Design]"
	default:
		return "Awaiting PR Approval", "Code"
	}
}

func formatPRGateSubtitle(prefix string, prNum int, openedAt, now time.Time) string {
	base := prefix + " PR"
	if prNum > 0 {
		base = fmt.Sprintf("%s PR #%d", prefix, prNum)
	}
	if !openedAt.IsZero() && now.After(openedAt) {
		return fmt.Sprintf("%s open %s", base, formatShortDuration(now.Sub(openedAt)))
	}
	return base + " ready for review"
}

func buildSlotCandidate(rc runContext, slot string) SlotCandidate {
	enqueuedAt := rc.run.CreatedAt
	var startedAt time.Time
	if rc.run.StartedAt != nil {
		startedAt = *rc.run.StartedAt
	}
	for _, t := range rc.run.Tasks {
		if isRunningStatus(t.Status) && t.StartedAt != nil && (startedAt.IsZero() || t.StartedAt.Before(startedAt)) {
			startedAt = *t.StartedAt
		}
		if strings.EqualFold(t.Status, statusQueued) && !t.CreatedAt.IsZero() {
			enqueuedAt = t.CreatedAt
		}
	}
	cand := SlotCandidate{
		RunID:            rc.run.RunID,
		IssueID:          rc.issueID,
		Workflow:         rc.workflow,
		Slot:             slot,
		VerifyingIssueID: rc.verifyingIssueID,
		Executing:        isActivelyExecuting(rc),
		EnqueuedAt:       enqueuedAt,
		StartedAt:        startedAt,
	}
	applySandboxSlotHint(rc.run.SandboxHint, slot, &cand)
	return cand
}

func applySandboxSlotHint(hint *SandboxSlotHint, slot string, cand *SlotCandidate) {
	if hint == nil || normalizeSlot(hint.Slot) != normalizeSlot(slot) {
		return
	}
	switch strings.ToLower(strings.TrimSpace(hint.State)) {
	case rowStateActive, "running":
		cand.Executing = true
		cand.SlotConfirmed = true
		if hint.StartedAt != nil && !hint.StartedAt.IsZero() {
			cand.StartedAt = *hint.StartedAt
		}
		if !hint.EnqueuedAt.IsZero() {
			cand.EnqueuedAt = hint.EnqueuedAt
		}
	case rowStateQueued:
		cand.Executing = false
		if !hint.EnqueuedAt.IsZero() {
			cand.EnqueuedAt = hint.EnqueuedAt
		}
	}
}

func isActivelyExecuting(rc runContext) bool {
	if isTerminalStatus(rc.run.Status) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(rc.run.Status), statusQueued) {
		return false
	}
	for _, t := range rc.run.Tasks {
		if isRunningStatus(t.Status) {
			return true
		}
	}
	return isRunningStatus(rc.run.Status)
}

func buildActiveFloorRow(rc runContext, phases []PhaseDetail, assign SlotAssignment, now time.Time) FloorRow {
	trail := buildPhaseTrail(phases)
	elapsed := computeRunElapsed(rc.run, now)

	if !assign.Active {
		status := formatQueuedCurrentStatus(assign.QueuePosition, rc.workflow, rc.verifyingIssueID, assign.BlockingIssueID, assign.AdditionalBlockers)
		return FloorRow{
			RunID:           rc.run.RunID,
			IssueID:         rc.issueID,
			Repo:            rc.repo,
			Workflow:        rc.workflow,
			Title:           rc.title,
			RowState:        rowStateQueued,
			PhaseTrail:      trail,
			CurrentStatus:   status,
			QueueBadge:      assign.QueueBadge,
			Slot:            assign.Slot,
			QueuePosition:   assign.QueuePosition,
			BlockingIssueID: assign.BlockingIssueID,
			HeartbeatState:  hbIdle,
			ElapsedSeconds:  elapsed,
			WaitSeconds:     assign.WaitSeconds,
		}
	}

	hb := resolveRunHeartbeat(true, rc, now)
	return FloorRow{
		RunID:               rc.run.RunID,
		IssueID:             rc.issueID,
		Repo:                rc.repo,
		Workflow:            rc.workflow,
		Title:               rc.title,
		RowState:            rowStateActive,
		PhaseTrail:          trail,
		CurrentStatus:       deriveActiveCurrentStatus(rc),
		Slot:                assign.Slot,
		HeartbeatState:      hb.state,
		HeartbeatAgeSeconds: hb.ageSeconds,
		CurrentAction:       hb.action,
		CurrentActionKind:   hb.actionKind,
		ActionAgeSeconds:    hb.actionAgeSeconds,
		ElapsedSeconds:      elapsed,
	}
}

func buildRecentFloorRow(rc runContext, phases []PhaseDetail, now time.Time) (FloorRow, time.Time) {
	finishedAt := resolveFinishedTime(rc.run, now)
	movedAgo := max(now.Sub(finishedAt).Seconds(), 0)
	elapsed := computeRunElapsed(rc.run, finishedAt)

	rowState := deriveRecentRowState(rc)
	status := deriveRecentStatus(rc, rowState, phases)

	return FloorRow{
		RunID:           rc.run.RunID,
		IssueID:         rc.issueID,
		Repo:            rc.repo,
		Workflow:        rc.workflow,
		Title:           rc.title,
		RowState:        rowState,
		PhaseTrail:      buildPhaseTrail(phases),
		CurrentStatus:   status,
		Slot:            SlotForCodeRunner(rc.codeRunner),
		HeartbeatState:  hbIdle,
		ElapsedSeconds:  elapsed,
		MovedAgoSeconds: movedAgo,
	}, finishedAt
}

func deriveRecentRowState(rc runContext) string {
	if isFailedStatus(rc.run.Status) {
		return rowStateFailed
	}
	if isCancelledStatus(rc.run.Status) {
		return rowStateCancelled
	}
	if strings.EqualFold(rc.finalState, "Testing") {
		return rowStateTesting
	}
	if rc.workflow == workflowBugFlow && rc.autoMerged && !strings.EqualFold(rc.finalState, "Done") && !rc.shortCircuited {
		return rowStateTesting
	}
	return rowStateDone
}

func deriveRecentStatus(rc runContext, rowState string, phases []PhaseDetail) string {
	if explicit := StripRoundClutter(rc.explicitStatus); explicit != "" {
		return explicit
	}
	switch rowState {
	case rowStateFailed:
		if msg := StripRoundClutter(rc.run.ErrorMessage); msg != "" {
			return msg
		}
		for _, p := range phases {
			if p.Status == stateFailed {
				return "Failed in " + p.Label
			}
		}
		return "Run failed"
	case rowStateCancelled:
		if msg := StripRoundClutter(rc.run.ErrorMessage); msg != "" {
			return msg
		}
		return "Cancelled"
	case rowStateTesting:
		if rc.codePRNumber > 0 {
			return fmt.Sprintf("PR #%d auto-merged", rc.codePRNumber)
		}
		return "Moved to Testing"
	default:
		if rc.workflow == workflowFeedbackFlow {
			return deriveFeedbackCompletedStatus(rc)
		}
		if rc.workflow == workflowCompoundFlow && rc.codePRNumber > 0 {
			return deriveCompoundRecentStatus(rc)
		}
		if rc.codePRNumber > 0 {
			return fmt.Sprintf("PR #%d merged", rc.codePRNumber)
		}
		return "Completed"
	}
}

func deriveCompoundRecentStatus(rc runContext) string {
	switch rc.compoundPRState {
	case "merged":
		return fmt.Sprintf("Compound PR #%d merged", rc.codePRNumber)
	case "closed":
		return fmt.Sprintf("Compound PR #%d closed", rc.codePRNumber)
	default:
		return fmt.Sprintf("Compound PR #%d opened", rc.codePRNumber)
	}
}

func deriveActiveCurrentStatus(rc runContext) string {
	if explicit := StripRoundClutter(rc.explicitStatus); explicit != "" {
		return explicit
	}
	if running := activeRunningTaskName(rc.run.Tasks); running != "" {
		return presentTenseStatusForTask(running)
	}
	switch rc.workflow {
	case workflowExploratoryFlow:
		return "Running exploratory QA"
	case workflowCompoundFlow:
		return "Mining trace friction"
	case workflowCompoundRevise:
		return "Revising compound PR"
	case workflowFeedbackFlow:
		return "Ingesting feedback"
	default:
		return "Executing workflow"
	}
}

func activeRunningTaskName(tasks []RawTaskRun) string {
	for _, t := range slices.Backward(tasks) {
		if isRunningStatus(t.Status) {
			return normalizeTaskName(t.TaskName, t.DisplayName)
		}
	}
	return ""
}

var taskPresentTenseStatus = map[string]string{
	"intake":             "Preparing workspace",
	"setup-workspace":    "Preparing workspace",
	"propose-and-review": "Reviewing proposal.md",
	"design-sync-base":   "Syncing design branch",
	"design-and-review":  "Reviewing design.md",
	"specs-and-tasks":    "Authoring specs & tasks",
	"plan-demo":          "Planning live demo",
	"open-wip-pr":        "Opening WIP Draft PR",
	"apply-change":       "Implementing changes",
	"code-review":        "Running code review",
	"ci-and-fix":         "Verifying CI",
	"pr-review":          "Awaiting PR approval",
	"archive-change":     "Finalizing merge",
	"conclude":           "Finalizing merge",
	"reproduce":          "Reproducing bug",
	"fix-bug":            "Implementing bug fix",
	"open-pr":            "Opening bug PR",
	"merge-pr":           "Auto-merging PR",
	"verify-testing":     "Verifying Testing queue",
	"explore-and-file":   "Exploring repository",
	"mine-traces":        "Mining trace friction",
	"propose-compound":   "Proposing improvements",
	"eval-gate":          "Running Harbor eval gate",
	"open-compound-pr":   "Opening Compound PR",
	"triage-compound-pr": "Triaging Compound PR feedback",
	"revise-compound":    "Revising Compound PR",
	"eval-and-update-pr": "Evaluating & pushing Compound PR",
	"ingest-and-persist": "Ingesting feedback",
	"triage-submission":  "Triaging submission",
	"record-triage":      "Recording Linear intake",
}

func presentTenseStatusForTask(taskName string) string {
	if status, ok := taskPresentTenseStatus[taskName]; ok {
		return status
	}
	return "Running " + strings.ReplaceAll(taskName, "-", " ")
}

func formatQueuedCurrentStatus(pos int, workflow, verifyingIssueID, blockingIssueID string, additionalBlockers int) string {
	if workflow == workflowExploratoryFlow && strings.TrimSpace(verifyingIssueID) != "" {
		return fmt.Sprintf("Queued #%d · Verifying %s", pos, strings.TrimSpace(verifyingIssueID))
	}
	if blocker := strings.TrimSpace(blockingIssueID); blocker != "" {
		if additionalBlockers > 0 {
			return fmt.Sprintf("Queued #%d · Behind %s +%d", pos, blocker, additionalBlockers)
		}
		return fmt.Sprintf("Queued #%d · Behind %s", pos, blocker)
	}
	return fmt.Sprintf("Queued #%d", pos)
}

func buildPhaseTrail(phases []PhaseDetail) []PhasePill {
	trail := make([]PhasePill, 0, len(phases))
	for _, p := range phases {
		trail = append(trail, PhasePill{
			Key:    p.Key,
			Label:  p.Label,
			Done:   p.Status == stateDone,
			Active: p.Status == stateActive,
		})
	}
	return trail
}

func resolveActivePhaseKey(phases []PhaseDetail) string {
	for _, p := range slices.Backward(phases) {
		if p.Status == stateActive || p.Status == stateFailed {
			return p.Key
		}
	}
	for _, p := range slices.Backward(phases) {
		if p.Status == stateDone {
			return p.Key
		}
	}
	if len(phases) > 0 {
		return phases[0].Key
	}
	return ""
}

func activePhaseLabel(phases []PhaseDetail) string {
	for _, p := range phases {
		if p.Status == stateActive || p.Status == stateFailed {
			return p.Label
		}
	}
	return ""
}

type resolvedHeartbeat struct {
	state            string
	ageSeconds       float64
	action           string
	actionKind       string
	actionAgeSeconds float64
}

func resolveRunHeartbeat(active bool, rc runContext, now time.Time) resolvedHeartbeat {
	if !active {
		return resolvedHeartbeat{state: hbIdle}
	}
	if !rc.hasFoldedHeartbeat {
		state, age := classifyRunHeartbeat(true, latestRunEventTime(rc.run), now)
		return resolvedHeartbeat{state: state, ageSeconds: age}
	}

	hbAt := rc.foldedHeartbeatAt
	if hbAt.IsZero() {
		hbAt = latestRunEventTime(rc.run)
	}
	var hbAge float64
	if !hbAt.IsZero() {
		hbAge = max(now.Sub(hbAt).Seconds(), 0)
	}
	var actionAge float64
	if !rc.actionStartedAt.IsZero() {
		actionAge = max(now.Sub(rc.actionStartedAt).Seconds(), 0)
	} else if rc.currentAction != "" {
		actionAge = hbAge
	}

	var state string
	switch {
	case !rc.foldedHeartbeatHealthy:
		state = hbStalled
	case rc.currentActionKind == trajectory.ActionKindCIWait:
		state = hbThinking
	case hbAge > HeartbeatStalledAfter.Seconds():
		state = hbStalled
	case rc.foldedHeartbeatState == hbLive || rc.foldedHeartbeatState == hbThinking || rc.foldedHeartbeatState == hbStalled:
		state = rc.foldedHeartbeatState
	default:
		state, _ = classifyRunHeartbeat(true, hbAt, now)
	}

	return resolvedHeartbeat{
		state:            state,
		ageSeconds:       hbAge,
		action:           rc.currentAction,
		actionKind:       rc.currentActionKind,
		actionAgeSeconds: actionAge,
	}
}

func classifyRunHeartbeat(active bool, lastEventAt, now time.Time) (string, float64) {
	if !active {
		return hbIdle, 0
	}
	if lastEventAt.IsZero() {
		return hbLive, 0
	}
	age := max(now.Sub(lastEventAt).Seconds(), 0)
	switch {
	case age < 15:
		return hbLive, age
	case age <= 60:
		return hbThinking, age
	default:
		return hbStalled, age
	}
}

func latestRunEventTime(run RawRun) time.Time {
	if run.LastHeartbeatAt != nil && !run.LastHeartbeatAt.IsZero() {
		return *run.LastHeartbeatAt
	}
	var latest time.Time
	for _, entry := range run.LiveActivity {
		if entry.Timestamp.After(latest) {
			latest = entry.Timestamp
		}
	}
	if !latest.IsZero() {
		return latest
	}
	for _, t := range run.Tasks {
		for _, candidate := range []*time.Time{t.FinishedAt, t.StartedAt} {
			if candidate != nil && candidate.After(latest) {
				latest = *candidate
			}
		}
		if t.CreatedAt.After(latest) {
			latest = t.CreatedAt
		}
	}
	for _, candidate := range []*time.Time{run.UpdatedAt, run.StartedAt} {
		if candidate != nil && candidate.After(latest) {
			latest = *candidate
		}
	}
	if run.CreatedAt.After(latest) {
		latest = run.CreatedAt
	}
	return latest
}

func computeRunElapsed(run RawRun, ref time.Time) float64 {
	start := run.CreatedAt
	if run.StartedAt != nil && !run.StartedAt.IsZero() {
		start = *run.StartedAt
	}
	if start.IsZero() {
		return 0
	}
	end := ref
	if (isTerminalStatus(run.Status) || strings.TrimSpace(run.Status) == "") && run.FinishedAt != nil && !run.FinishedAt.IsZero() {
		end = *run.FinishedAt
	}
	return max(end.Sub(start).Seconds(), 0)
}

func computeTaskDurationSeconds(task RawTaskRun, now time.Time) float64 {
	if task.DurationMs > 0 {
		return float64(task.DurationMs) / 1000.0
	}
	if task.StartedAt == nil || task.StartedAt.IsZero() {
		return 0
	}
	end := now
	if task.FinishedAt != nil && !task.FinishedAt.IsZero() {
		end = *task.FinishedAt
	}
	return max(end.Sub(*task.StartedAt).Seconds(), 0)
}

func resolveFinishedTime(run RawRun, fallback time.Time) time.Time {
	if run.FinishedAt != nil && !run.FinishedAt.IsZero() {
		return *run.FinishedAt
	}
	if run.UpdatedAt != nil && !run.UpdatedAt.IsZero() {
		return *run.UpdatedAt
	}
	if !run.CreatedAt.IsZero() {
		return run.CreatedAt
	}
	return fallback
}

func sanitizeActivityEntries(entries []ActivityEntry) []ActivityEntry {
	out := make([]ActivityEntry, 0, len(entries))
	for _, e := range entries {
		e.Summary = StripRoundClutter(e.Summary)
		out = append(out, e)
	}
	return out
}

func formatCompactTokens(tokens int) string {
	if tokens <= 0 {
		return "0 TOK"
	}
	if tokens < 1000 {
		return fmt.Sprintf("%d TOK", tokens)
	}
	if tokens < 1_000_000 {
		if tokens < 10_000 {
			val := float64(tokens) / 1000.0
			return strings.TrimSuffix(fmt.Sprintf("%.1f", val), ".0") + "K TOK"
		}
		return fmt.Sprintf("%dK TOK", (tokens+500)/1000)
	}
	val := float64(tokens) / 1_000_000.0
	return strings.TrimSuffix(fmt.Sprintf("%.1f", val), ".0") + "M TOK"
}

func formatShortDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", max(int(d.Seconds()), 0))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}

func roundUSD(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

type needsYouItem struct {
	card      FloorCard
	workKeyID string
	createdAt time.Time
}

type activeRowItem struct {
	row       FloorRow
	workKeyID string
	createdAt time.Time
}

type recentRowItem struct {
	row        FloorRow
	workKeyID  string
	createdAt  time.Time
	finishedAt time.Time
}

func floorWorkItemIdentity(rc runContext) string {
	if rc.workflow == workflowFeedbackFlow && strings.TrimSpace(rc.submissionID) != "" {
		return strings.TrimSpace(rc.submissionID)
	}
	return strings.TrimSpace(rc.issueID)
}

type floorWorkItemKey struct {
	repo     string
	issueID  string
	workflow string
}

type floorRunStamp struct {
	createdAt  time.Time
	finishedAt time.Time
	runID      string
}

func (s floorRunStamp) isNewerThan(other floorRunStamp) bool {
	if c := s.createdAt.Compare(other.createdAt); c != 0 {
		return c > 0
	}
	if c := s.finishedAt.Compare(other.finishedAt); c != 0 {
		return c > 0
	}
	return s.runID > other.runID
}

func floorWorkItemKeyFor(repo, issueID, workflow string) (floorWorkItemKey, bool) {
	issue := strings.ToUpper(strings.TrimSpace(issueID))
	if issue == "" {
		return floorWorkItemKey{}, false
	}
	return floorWorkItemKey{
		repo:     strings.ToLower(strings.TrimSpace(repo)),
		issueID:  issue,
		workflow: strings.ToLower(strings.TrimSpace(workflow)),
	}, true
}

// filterSupersededFailedItems drops older failed runs from the top-level Failed section
// when a newer non-cancelled run (completed, active, waiting, or newer failure) exists for
// the same (repo, issue_id, workflow).
func filterSupersededFailedItems(
	failed []recentRowItem,
	needsYou []needsYouItem,
	active []activeRowItem,
	recent []recentRowItem,
) []recentRowItem {
	if len(failed) == 0 {
		return failed
	}
	latest := make(map[floorWorkItemKey]floorRunStamp)
	record := func(repo, issueID, workflow string, stamp floorRunStamp) {
		key, ok := floorWorkItemKeyFor(repo, issueID, workflow)
		if !ok {
			return
		}
		if cur, exists := latest[key]; !exists || stamp.isNewerThan(cur) {
			latest[key] = stamp
		}
	}
	for _, it := range needsYou {
		record(it.card.Repo, cmp.Or(it.workKeyID, it.card.IssueID), it.card.Workflow, floorRunStamp{createdAt: it.createdAt, runID: it.card.RunID})
	}
	for _, it := range active {
		record(it.row.Repo, cmp.Or(it.workKeyID, it.row.IssueID), it.row.Workflow, floorRunStamp{createdAt: it.createdAt, runID: it.row.RunID})
	}
	for _, it := range recent {
		if it.row.RowState == rowStateCancelled {
			continue
		}
		record(it.row.Repo, cmp.Or(it.workKeyID, it.row.IssueID), it.row.Workflow, floorRunStamp{createdAt: it.createdAt, finishedAt: it.finishedAt, runID: it.row.RunID})
	}
	for _, it := range failed {
		record(it.row.Repo, cmp.Or(it.workKeyID, it.row.IssueID), it.row.Workflow, floorRunStamp{createdAt: it.createdAt, finishedAt: it.finishedAt, runID: it.row.RunID})
	}

	out := make([]recentRowItem, 0, len(failed))
	for _, it := range failed {
		key, ok := floorWorkItemKeyFor(it.row.Repo, cmp.Or(it.workKeyID, it.row.IssueID), it.row.Workflow)
		if !ok {
			out = append(out, it)
			continue
		}
		stamp := floorRunStamp{createdAt: it.createdAt, finishedAt: it.finishedAt, runID: it.row.RunID}
		if newest, exists := latest[key]; exists && newest.isNewerThan(stamp) {
			continue
		}
		out = append(out, it)
	}
	return out
}

func sortAndFilterNeedsYou(items []needsYouItem, filter FloorFilter, idx projectIndex) []FloorCard {
	slices.SortFunc(items, func(a, b needsYouItem) int {
		if c := a.createdAt.Compare(b.createdAt); c != 0 {
			return c
		}
		return cmp.Compare(a.card.RunID, b.card.RunID)
	})
	out := make([]FloorCard, 0, len(items))
	for _, it := range items {
		if !matchesProjectFilter(filter.Project, it.card.Repo, idx) {
			continue
		}
		if !matchesQueryFilter(filter.Query, it.card.IssueID, it.card.Title, it.card.Repo, it.card.Badge, it.card.Subtitle, it.card.Workflow) {
			continue
		}
		out = append(out, it.card)
	}
	return out
}

func sortAndFilterActiveRows(items []activeRowItem, filter FloorFilter, idx projectIndex) []FloorRow {
	slices.SortFunc(items, func(a, b activeRowItem) int {
		aQueued := a.row.RowState == rowStateQueued
		bQueued := b.row.RowState == rowStateQueued
		if aQueued != bQueued {
			if !aQueued {
				return -1
			}
			return 1
		}
		if aQueued {
			if c := cmp.Compare(a.row.QueuePosition, b.row.QueuePosition); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(a.row.Slot, b.row.Slot); c != 0 {
			return c
		}
		if c := a.createdAt.Compare(b.createdAt); c != 0 {
			return c
		}
		return cmp.Compare(a.row.RunID, b.row.RunID)
	})
	out := make([]FloorRow, 0, len(items))
	for _, it := range items {
		if !matchesProjectFilter(filter.Project, it.row.Repo, idx) {
			continue
		}
		if !matchesQueryFilter(filter.Query, it.row.IssueID, it.row.Title, it.row.Repo, it.row.CurrentStatus, it.row.QueueBadge, it.row.Workflow) {
			continue
		}
		out = append(out, it.row)
	}
	return out
}

func sortAndFilterRecentRows(items []recentRowItem, filter FloorFilter, idx projectIndex) []FloorRow {
	slices.SortFunc(items, func(a, b recentRowItem) int {
		if c := b.finishedAt.Compare(a.finishedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.row.RunID, b.row.RunID)
	})
	out := make([]FloorRow, 0, len(items))
	for _, it := range items {
		if !matchesProjectFilter(filter.Project, it.row.Repo, idx) {
			continue
		}
		if !matchesQueryFilter(filter.Query, it.row.IssueID, it.row.Title, it.row.Repo, it.row.CurrentStatus, it.row.Workflow) {
			continue
		}
		out = append(out, it.row)
	}
	return out
}

func matchesProjectFilter(projectFilter, repo string, idx projectIndex) bool {
	target := strings.ToLower(strings.Trim(strings.TrimSpace(projectFilter), "/"))
	if target == "" || target == "all" {
		return true
	}
	repoNorm := normalizeRepoKey(repo)
	if repoNorm == target || repoShortName(repoNorm) == target {
		return true
	}
	if p, ok := idx.lookup(repo); ok {
		if strings.EqualFold(strings.TrimSpace(p.Name), target) {
			return true
		}
		if normalizeRepoKey(p.Repo) == target || repoShortName(p.Repo) == target {
			return true
		}
	}
	if p, ok := idx.lookup(target); ok {
		if normalizeRepoKey(p.Repo) == repoNorm {
			return true
		}
	}
	return false
}

func matchesQueryFilter(query string, fields ...string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return true
	}
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), q) {
			return true
		}
	}
	return false
}

func normalizeRepoKey(repo string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(repo), "/"))
}

func repoShortName(repo string) string {
	norm := normalizeRepoKey(repo)
	if idx := strings.LastIndex(norm, "/"); idx >= 0 {
		return norm[idx+1:]
	}
	return norm
}

func compareTaskChrono(a, b RawTaskRun) int {
	if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.TaskID, b.TaskID)
}

func reconcileActiveTasksIntoRun(raw *RawRun) {
	if raw == nil {
		return
	}
	hasRunning, hasQueued := hasActiveRawExecution(*raw)
	if isTerminalStatus(raw.Status) && (hasRunning || hasQueued) {
		if hasRunning {
			raw.Status = statusRunning
		} else {
			raw.Status = statusQueued
		}
		raw.FinishedAt = nil
		raw.ErrorMessage = ""
	}
	if !isTerminalStatus(raw.Status) {
		scrubUnstartedCancelledTasks(raw.Tasks)
	}
}

func hasActiveRawExecution(raw RawRun) (running, queued bool) {
	for _, t := range raw.Tasks {
		switch strings.ToUpper(strings.TrimSpace(t.Status)) {
		case statusRunning:
			running = true
		case statusQueued:
			queued = true
		}
	}
	if raw.SandboxHint != nil {
		switch strings.ToLower(strings.TrimSpace(raw.SandboxHint.State)) {
		case "running":
			running = true
		case rowStateQueued:
			queued = true
		}
	}
	return running, queued
}

func scrubUnstartedCancelledTasks(tasks []RawTaskRun) {
	for i := range tasks {
		if strings.EqualFold(strings.TrimSpace(tasks[i].Status), statusCancelled) && tasks[i].StartedAt == nil {
			tasks[i].Status = ""
			tasks[i].FinishedAt = nil
			tasks[i].ErrorMessage = ""
		}
	}
}

func isTerminalStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case statusCompleted, statusFailed, statusCancelled:
		return true
	default:
		return false
	}
}

func isCompletedStatus(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), statusCompleted)
}

func isFailedStatus(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), statusFailed)
}

func isCancelledStatus(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), statusCancelled)
}

func isRunningStatus(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), statusRunning)
}

func taskStateToLedgerState(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case statusCompleted:
		return stateDone
	case statusRunning:
		return stateActive
	case statusFailed:
		return stateFailed
	default:
		return statePending
	}
}

func normalizeStepState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case stateDone, "completed":
		return stateDone
	case stateActive, "running":
		return stateActive
	case stateFailed, "error":
		return stateFailed
	default:
		return statePending
	}
}

func extractRawStepSlice(mapsList ...map[string]any) []any {
	for _, m := range mapsList {
		if len(m) == 0 {
			continue
		}
		if steps, ok := m["steps"].([]any); ok && len(steps) > 0 {
			return steps
		}
		if cockpitMap, ok := m["cockpit"].(map[string]any); ok {
			if steps, ok := cockpitMap["steps"].([]any); ok && len(steps) > 0 {
				return steps
			}
		}
	}
	return nil
}

func extractCostFromMaps(mapsList ...map[string]any) float64 {
	for _, m := range mapsList {
		if v := getFloat(m, "cost_usd"); v > 0 {
			return v
		}
		if cockpitMap, ok := m["cockpit"].(map[string]any); ok {
			if v := getFloat(cockpitMap, "cost_usd"); v > 0 {
				return v
			}
		}
	}
	return 0
}

func extractTokensFromMaps(mapsList ...map[string]any) int {
	for _, m := range mapsList {
		if t := extractTokensFromMap(m); t > 0 {
			return t
		}
		if cockpitMap, ok := m["cockpit"].(map[string]any); ok {
			if t := extractTokensFromMap(cockpitMap); t > 0 {
				return t
			}
		}
	}
	return 0
}

func extractTokensFromMap(m map[string]any) int {
	if len(m) == 0 {
		return 0
	}
	if n := getInt(m, "total_tokens"); n > 0 {
		return n
	}
	if n := getInt(m, "tokens"); n > 0 {
		return n
	}
	sum := getInt(m, "input_tokens") + getInt(m, "output_tokens") +
		getInt(m, "thinking_tokens") + getInt(m, "cache_read_tokens")
	return max(sum, 0)
}

func getString(m map[string]any, key string) string {
	if len(m) == 0 {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func getInt(m map[string]any, key string) int {
	if len(m) == 0 {
		return 0
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		if err == nil {
			return parsed
		}
	}
	return 0
}

func getFloat(m map[string]any, key string) float64 {
	if len(m) == 0 {
		return 0
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err == nil {
			return parsed
		}
	}
	return 0
}

func getBool(m map[string]any, key string) (bool, bool) {
	if len(m) == 0 {
		return false, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return false, false
	}
	b, ok := v.(bool)
	return b, ok
}

func firstStringInSlice(v any) string {
	switch s := v.(type) {
	case []string:
		if len(s) > 0 {
			return strings.TrimSpace(s[0])
		}
	case []any:
		if len(s) > 0 {
			if str, ok := s[0].(string); ok {
				return strings.TrimSpace(str)
			}
		}
	}
	return ""
}
