package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hatchet-dev/hatchet/pkg/client/rest"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	"github.com/hatchet-dev/hatchet/sdks/go/features"

	"hatchery/internal/cockpit"
)

const (
	defaultRunnerSock          = "/run/hatchery-runner.sock"
	defaultLinearInternalURL   = "http://127.0.0.1:8100"
	defaultSafePointPollPeriod = 3 * time.Second
	promoteScriptTimeout       = 5 * time.Minute
	gateSettleDuration         = 5 * time.Second
	safePointStreamMetaTimeout = 1500 * time.Millisecond
	safePointStreamReadTimeout = 2 * time.Second
	maxSafePointStreamEvents   = 500
	maxPinnedGateEvents        = 256
)

// PromoteState represents the lifecycle state of a Staging -> Production promotion.
type PromoteState string

const (
	PromoteStateIdle      PromoteState = "idle"
	PromoteStateDraining  PromoteState = "draining"
	PromoteStatePromoting PromoteState = "promoting"
	PromoteStateFailed    PromoteState = "failed"
)

// SafePointResult reports whether Production is currently at a zero-lost-work upgrade safe point.
type SafePointResult struct {
	Status       string   `json:"status"`
	Safe         bool     `json:"safe"`
	Kind         string   `json:"kind,omitempty"` // "drained" | "pr_gate_quiescent"
	Reason       string   `json:"reason,omitempty"`
	ActiveRuns   int      `json:"active_runs"`
	ParkedGates  []string `json:"parked_gates,omitempty"`
	BlockingRuns []string `json:"blocking_runs,omitempty"`
}

type promoteProdResponse struct {
	Status          string       `json:"status"`
	State           PromoteState `json:"state"`
	AlreadyPromoted bool         `json:"already_promoted,omitempty"`
	StagingVersion  string       `json:"staging_version,omitempty"`
	ProdVersion     string       `json:"prod_version,omitempty"`
	Reason          string       `json:"reason,omitempty"`
}

type linearDrainBridgeStatus struct {
	Draining  bool     `json:"draining"`
	Reason    string   `json:"reason"`
	HeldCount int      `json:"held_count"`
	HeldKeys  []string `json:"held_keys"`
}

type safePointEvaluator interface {
	Evaluate(ctx context.Context) (SafePointResult, error)
}

type linearDrainClient interface {
	GetDrainStatus(ctx context.Context) (linearDrainBridgeStatus, bool)
	ArmDrain(ctx context.Context, reason string) error
	ReleaseDrain(ctx context.Context) error
}

type httpLinearDrainClient struct {
	baseURL string
	client  *http.Client
}

func newHTTPLinearDrainClient(baseURL string) linearDrainClient {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		trimmed = defaultLinearInternalURL
	}
	return httpLinearDrainClient{
		baseURL: trimmed,
		client: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				Proxy: nil, // Never proxy loopback calls.
			},
		},
	}
}

func (c httpLinearDrainClient) GetDrainStatus(ctx context.Context) (linearDrainBridgeStatus, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/internal/drain", http.NoBody)
	if err != nil {
		return linearDrainBridgeStatus{}, false
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return linearDrainBridgeStatus{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return linearDrainBridgeStatus{}, false
	}
	var st linearDrainBridgeStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&st); err != nil {
		return linearDrainBridgeStatus{}, false
	}
	return st, true
}

func (c httpLinearDrainClient) ArmDrain(ctx context.Context, reason string) error {
	payload, _ := json.Marshal(map[string]string{"reason": strings.TrimSpace(reason)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/internal/drain", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		// Pre-drain hatchery-linear binary: log and proceed with safe-point polling.
		log.Printf("hatchery-cd: legacy hatchery-linear returned 404 on /internal/drain; continuing without webhook hold queue")
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("arm linear drain returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (c httpLinearDrainClient) ReleaseDrain(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/internal/drain/release", http.NoBody)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusOK {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("release linear drain returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

type prodHatchetInspector interface {
	ListActiveTasks(ctx context.Context) ([]rest.V1TaskSummary, error)
	ListActiveWorkflowRuns(ctx context.Context) ([]rest.V1TaskSummary, error)
	GetWorkflowRun(ctx context.Context, runID string) (*rest.V1WorkflowRunDetails, error)
	ReadRunEnvelopes(ctx context.Context, runID string) ([]cockpit.StreamEnvelope, error)
}

type hatchetProdInspector struct {
	runs    hatchetRunsClient
	streams hatchetStreamsClient
	nowFn   func() time.Time
}

type hatchetRunsClient interface {
	List(ctx context.Context, opts rest.V1WorkflowRunListParams) (*rest.V1TaskSummaryList, error)
	Get(ctx context.Context, runID string) (*rest.V1WorkflowRunDetails, error)
}

type hatchetStreamsClient interface {
	Subscribe(ctx context.Context, topic string, opts ...features.StreamCallOpt) iter.Seq2[features.StreamEvent, error]
	TopicMetadata(ctx context.Context, topic string, opts ...features.StreamCallOpt) (*features.StreamTopicMetadata, error)
}

func newHatchetProdInspector(client *hatchet.Client) prodHatchetInspector {
	if client == nil {
		return nil
	}
	return &hatchetProdInspector{
		runs:    client.Runs(),
		streams: client.Streams(),
	}
}

func (h *hatchetProdInspector) now() time.Time {
	if h.nowFn != nil {
		return h.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (h *hatchetProdInspector) listActive(ctx context.Context, onlyTasks bool) ([]rest.V1TaskSummary, error) {
	since := h.now().Add(-30 * 24 * time.Hour)
	limit := int64(200)
	statuses := []rest.V1TaskStatus{enums.V1TaskStatusRUNNING, enums.V1TaskStatusQUEUED}
	resp, err := h.runs.List(ctx, rest.V1WorkflowRunListParams{
		Since:     since,
		Limit:     &limit,
		Statuses:  &statuses,
		OnlyTasks: onlyTasks,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	return resp.Rows, nil
}

func (h *hatchetProdInspector) ListActiveTasks(ctx context.Context) ([]rest.V1TaskSummary, error) {
	return h.listActive(ctx, true)
}

func (h *hatchetProdInspector) ListActiveWorkflowRuns(ctx context.Context) ([]rest.V1TaskSummary, error) {
	return h.listActive(ctx, false)
}

func (h *hatchetProdInspector) GetWorkflowRun(ctx context.Context, runID string) (*rest.V1WorkflowRunDetails, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(runID))
	if err != nil {
		return nil, fmt.Errorf("invalid workflow run id %q: %w", runID, err)
	}
	return h.runs.Get(ctx, parsed.String())
}

func (h *hatchetProdInspector) ReadRunEnvelopes(ctx context.Context, runID string) ([]cockpit.StreamEnvelope, error) {
	if h.streams == nil {
		return nil, nil
	}
	topic := cockpit.RunStreamTopic(runID)
	metaCtx, cancelMeta := context.WithTimeout(ctx, safePointStreamMetaTimeout)
	meta, metaErr := h.streams.TopicMetadata(metaCtx, topic)
	cancelMeta()
	if metaErr != nil || meta == nil || meta.MessageCount <= 0 || meta.LatestCursor == nil {
		return nil, metaErr
	}

	target := *meta.LatestCursor
	readCtx, cancelRead := context.WithTimeout(ctx, safePointStreamReadTimeout)
	defer cancelRead()

	var pinned, tail []cockpit.StreamEnvelope
	for ev, subErr := range h.streams.Subscribe(readCtx, topic) {
		if subErr != nil {
			break
		}
		var env cockpit.StreamEnvelope
		if json.Unmarshal(ev.Payload, &env) == nil {
			if env.Timestamp.IsZero() && !ev.CreatedAt.IsZero() {
				env.Timestamp = ev.CreatedAt
			}
			if env.Type == cockpit.EventPhaseTransition || env.Type == cockpit.EventLedgerStep {
				pinned = appendBoundedEnvelope(pinned, env, maxPinnedGateEvents)
			} else {
				tail = appendBoundedEnvelope(tail, env, maxSafePointStreamEvents)
			}
		}
		if ev.Cursor == target {
			break
		}
	}
	// Preserve chronological ordering by sorting merged envelopes on Timestamp.
	merged := make([]cockpit.StreamEnvelope, 0, len(pinned)+len(tail))
	merged = append(merged, pinned...)
	merged = append(merged, tail...)
	slices.SortStableFunc(merged, func(a, b cockpit.StreamEnvelope) int {
		return a.Timestamp.Compare(b.Timestamp)
	})
	return merged, nil
}

func appendBoundedEnvelope(list []cockpit.StreamEnvelope, item cockpit.StreamEnvelope, limit int) []cockpit.StreamEnvelope {
	list = append(list, item)
	if limit > 0 && len(list) > limit {
		return list[len(list)-limit:]
	}
	return list
}

type prodSafePointChecker struct {
	runnerSock string
	hatchet    prodHatchetInspector
	nowFn      func() time.Time
}

func (c *prodSafePointChecker) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (c *prodSafePointChecker) Evaluate(ctx context.Context) (SafePointResult, error) {
	if c.hatchet == nil {
		return SafePointResult{}, errors.New("production Hatchet inspector is not configured")
	}
	vmBusy, vmDesc, err := c.checkRunnerProdVMs(ctx)
	if err != nil {
		return SafePointResult{}, err
	}
	if vmBusy {
		return SafePointResult{
			Status:       "ok",
			Safe:         false,
			Reason:       "Firecracker VM active: " + vmDesc,
			ActiveRuns:   1,
			BlockingRuns: []string{vmDesc},
		}, nil
	}

	tasks, err := c.hatchet.ListActiveTasks(ctx)
	if err != nil {
		return SafePointResult{}, fmt.Errorf("list active Hatchet tasks: %w", err)
	}
	runs, err := c.hatchet.ListActiveWorkflowRuns(ctx)
	if err != nil {
		return SafePointResult{}, fmt.Errorf("list active Hatchet workflow runs: %w", err)
	}

	if len(tasks) == 0 && len(runs) == 0 {
		return SafePointResult{
			Status:     "ok",
			Safe:       true,
			Kind:       "drained",
			Reason:     "0 active Production runs and 0 active VMs",
			ActiveRuns: 0,
		}, nil
	}

	if blockers := findNonGateTaskBlockers(tasks); len(blockers) > 0 {
		return SafePointResult{
			Status:       "ok",
			Safe:         false,
			Reason:       "Waiting for active task(s): " + strings.Join(blockers, ", "),
			ActiveRuns:   max(len(runs), len(blockers)),
			BlockingRuns: blockers,
		}, nil
	}

	if len(runs) == 0 {
		// Tasks existed without parent workflow runs (e.g. transient task summary).
		return SafePointResult{
			Status:     "ok",
			Safe:       false,
			Reason:     "Waiting for active standalone task(s) to settle",
			ActiveRuns: len(tasks),
		}, nil
	}

	return c.verifyAllRunsParkedAtPRGates(ctx, runs)
}

func (c *prodSafePointChecker) checkRunnerProdVMs(ctx context.Context) (bool, string, error) {
	sock := strings.TrimSpace(c.runnerSock)
	if sock == "" {
		sock = defaultRunnerSock
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dialCtx, "unix", sock)
			},
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://runner/status", http.NoBody)
	if err != nil {
		return false, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, "", fmt.Errorf("reach Firecracker runner socket %s: %w", sock, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, "", fmt.Errorf("firecracker runner GET /status returned HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Status          string            `json:"status"`
		Busy            bool              `json:"busy"`
		ProdActiveCount *int              `json:"prod_active_count"`
		ActiveJobID     string            `json:"active_job_id"`
		ActiveJobs      []runnerActiveJob `json:"active_jobs"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&payload); err != nil {
		return false, "", fmt.Errorf("decode runner status: %w", err)
	}
	if payload.Status != "ok" {
		return false, "", fmt.Errorf("firecracker runner unhealthy: %q", payload.Status)
	}
	if payload.ProdActiveCount != nil {
		if *payload.ProdActiveCount <= 0 {
			return false, "", nil
		}
	} else if !payload.Busy && strings.TrimSpace(payload.ActiveJobID) == "" && firstProdActiveJobID(payload.ActiveJobs) == "" {
		return false, "", nil
	}
	jobDesc := cmp.Or(firstProdActiveJobID(payload.ActiveJobs), strings.TrimSpace(payload.ActiveJobID), "active-vm")
	return true, jobDesc, nil
}

type runnerActiveJob struct {
	Slot      int    `json:"slot,omitempty"`
	JobID     string `json:"job_id,omitempty"`
	TenantEnv string `json:"tenant_env,omitempty"`
	Image     string `json:"image,omitempty"`
}

func (j *runnerActiveJob) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var id string
		if err := json.Unmarshal(trimmed, &id); err != nil {
			return err
		}
		j.JobID = strings.TrimSpace(id)
		return nil
	}
	type alias runnerActiveJob
	var decoded alias
	if err := json.Unmarshal(trimmed, &decoded); err != nil {
		return err
	}
	*j = runnerActiveJob(decoded)
	j.JobID = strings.TrimSpace(j.JobID)
	j.TenantEnv = strings.ToLower(strings.TrimSpace(j.TenantEnv))
	return nil
}

func firstProdActiveJobID(items []runnerActiveJob) string {
	var fallback string
	for _, item := range items {
		id := strings.TrimSpace(item.JobID)
		if id == "" {
			continue
		}
		if fallback == "" {
			fallback = id
		}
		if item.TenantEnv == "" || item.TenantEnv == "prod" {
			return id
		}
	}
	return fallback
}

func isPRGateTaskName(raw string) bool {
	name := strings.ToLower(strings.TrimSpace(raw))
	if _, after, ok := strings.Cut(name, ":"); ok && strings.TrimSpace(after) != "" {
		name = strings.TrimSpace(after)
	}
	switch name {
	case "propose-and-review", "design-and-review", "pr-review":
		return true
	default:
		return false
	}
}

func findNonGateTaskBlockers(tasks []rest.V1TaskSummary) []string {
	var blockers []string
	for _, t := range tasks {
		name := cmp.Or(strings.TrimSpace(derefString(t.ActionId)), strings.TrimSpace(t.DisplayName))
		if t.Status == enums.V1TaskStatusQUEUED {
			blockers = appendUniqueString(blockers, fmt.Sprintf("%s (queued)", cmp.Or(name, t.Metadata.Id)))
			continue
		}
		if !isPRGateTaskName(name) {
			blockers = appendUniqueString(blockers, cmp.Or(name, t.Metadata.Id))
		}
	}
	return blockers
}

func (c *prodSafePointChecker) verifyAllRunsParkedAtPRGates(
	ctx context.Context,
	runs []rest.V1TaskSummary,
) (SafePointResult, error) {
	now := c.now()
	var parked []string
	var blockers []string

	for _, summary := range runs {
		runID := strings.TrimSpace(cmp.Or(summary.WorkflowRunExternalId.String(), summary.Metadata.Id))
		if summary.Status == enums.V1TaskStatusQUEUED {
			blockers = appendUniqueString(blockers, runID+" (queued)")
			continue
		}
		gateLabel, blockReason, err := c.inspectSingleRunPRGate(ctx, runID, summary.DisplayName, now)
		if err != nil {
			return SafePointResult{}, err
		}
		if blockReason != "" {
			blockers = appendUniqueString(blockers, blockReason)
			continue
		}
		parked = appendUniqueString(parked, gateLabel)
	}

	if len(blockers) > 0 {
		return SafePointResult{
			Status:       "ok",
			Safe:         false,
			Reason:       "Waiting for safe point: " + strings.Join(blockers, "; "),
			ActiveRuns:   len(runs),
			ParkedGates:  parked,
			BlockingRuns: blockers,
		}, nil
	}

	return SafePointResult{
		Status:      "ok",
		Safe:        true,
		Kind:        "pr_gate_quiescent",
		Reason:      "All active runs parked at human PR review gate (" + strings.Join(parked, ", ") + ")",
		ActiveRuns:  len(runs),
		ParkedGates: parked,
	}, nil
}

func (c *prodSafePointChecker) inspectSingleRunPRGate(
	ctx context.Context,
	runID, fallbackName string,
	now time.Time,
) (gateLabel, blockReason string, err error) {
	details, err := c.hatchet.GetWorkflowRun(ctx, runID)
	if err != nil {
		return "", "", fmt.Errorf("inspect workflow run %s: %w", runID, err)
	}
	issueID := extractIssueIDFromRunDetails(details, fallbackName, runID)

	for _, t := range details.Tasks {
		switch t.Status {
		case enums.V1TaskStatusQUEUED:
			return "", fmt.Sprintf("%s (%s queued)", issueID, cmp.Or(derefString(t.ActionId), t.DisplayName)), nil
		case enums.V1TaskStatusRUNNING:
			taskName := cmp.Or(derefString(t.ActionId), t.DisplayName)
			if !isPRGateTaskName(taskName) {
				return "", fmt.Sprintf("%s (%s running)", issueID, shortTaskLabel(taskName)), nil
			}
		}
	}

	gateLabel, blockReason = c.inspectRunStreamGate(ctx, runID, issueID, now)
	return gateLabel, blockReason, nil
}

func (c *prodSafePointChecker) inspectRunStreamGate(
	ctx context.Context,
	runID, issueID string,
	now time.Time,
) (gateLabel, blockReason string) {
	envelopes, err := c.hatchet.ReadRunEnvelopes(ctx, runID)
	if err != nil {
		return "", fmt.Sprintf("%s (stream unavailable)", issueID)
	}
	raw := cockpit.RawRun{RunID: runID, Status: "RUNNING"}
	cockpit.FoldStreamEnvelopesIntoRun(&raw, envelopes)

	gate, _ := raw.Metadata["awaiting_approval"].(string)
	needsHuman, _ := raw.Metadata["needs_human"].(bool)
	if needsHuman {
		return "", fmt.Sprintf("%s (Needs Human escalation)", issueID)
	}
	if gate != "proposal" && gate != "design" && gate != "code" {
		status, _ := raw.Metadata["current_status"].(string)
		return "", fmt.Sprintf("%s (%s)", issueID, cmp.Or(strings.TrimSpace(status), "revising PR"))
	}
	if openedRaw, _ := raw.Metadata["pr_opened_at"].(string); openedRaw != "" {
		if openedAt, parseErr := time.Parse(time.RFC3339, openedRaw); parseErr == nil && now.Sub(openedAt) < gateSettleDuration {
			return "", fmt.Sprintf("%s (%s PR gate settling)", issueID, gate)
		}
	}
	return fmt.Sprintf("%s (%s PR)", issueID, gate), ""
}

func extractIssueIDFromRunDetails(details *rest.V1WorkflowRunDetails, fallbackName, runID string) string {
	if details != nil {
		if m, ok := details.Run.Input["issue_id"].(string); ok && strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m)
		}
	}
	if trimmed := strings.TrimSpace(fallbackName); trimmed != "" {
		return trimmed
	}
	if len(runID) >= 8 {
		return runID[:8]
	}
	return runID
}

func shortTaskLabel(raw string) string {
	s := strings.TrimSpace(raw)
	if _, after, ok := strings.Cut(s, ":"); ok && strings.TrimSpace(after) != "" {
		return strings.TrimSpace(after)
	}
	return s
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func appendUniqueString(list []string, item string) []string {
	if item == "" || slices.Contains(list, item) {
		return list
	}
	return append(list, item)
}
