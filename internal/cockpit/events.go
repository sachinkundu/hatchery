package cockpit

import (
	"cmp"
	"maps"
	"strings"
	"time"

	"hatchery/internal/trajectory"
)

const (
	// HeartbeatThinkingAfter is the idle threshold after which a healthy run transitions from live to thinking.
	HeartbeatThinkingAfter = 15 * time.Second
	// HeartbeatStalledAfter is the idle threshold after which a run without keepalive heartbeats is classified as stalled.
	HeartbeatStalledAfter = 60 * time.Second
	// HeartbeatKeepaliveInterval is the cadence at which healthy workers refresh liveness heartbeats during long-running actions.
	HeartbeatKeepaliveInterval = 20 * time.Second
	// HeartbeatLLMStalledAfter is the silence threshold for a pure LLM thinking turn with no active shell command.
	HeartbeatLLMStalledAfter = 15 * time.Minute
)

// RunStreamTopic returns the Hatchet Durable Stream topic name for workflowRunID.
func RunStreamTopic(workflowRunID string) string {
	return "cockpit:run:" + strings.TrimSpace(workflowRunID)
}

// EnvelopeType discriminates typed JSON records published onto cockpit:run:<workflow-run-id>.
type EnvelopeType string

const (
	EventPhaseTransition   EnvelopeType = "phase_transition"
	EventLedgerStep        EnvelopeType = "ledger_step"
	EventAdversaryFindings EnvelopeType = "adversary_findings"
	EventActivity          EnvelopeType = "activity"
	EventHeartbeat         EnvelopeType = "heartbeat"
	EventCostUpdate        EnvelopeType = "cost_update"
)

// HeartbeatState represents the 4-state liveness cadence for a workflow run.
type HeartbeatState string

const (
	HeartbeatLive     HeartbeatState = "live"
	HeartbeatThinking HeartbeatState = "thinking"
	HeartbeatStalled  HeartbeatState = "stalled"
	HeartbeatQueued   HeartbeatState = "queued"
)

// ActivityItem represents a single redacted semantic entry in the LIVE ACTIVITY tape.
type ActivityItem struct {
	Kind            trajectory.SemanticKind `json:"kind"`
	Summary         string                  `json:"summary"`
	Path            string                  `json:"path,omitempty"`
	Files           []string                `json:"files,omitempty"`
	LinesAdded      int                     `json:"lines_added,omitempty"`
	LinesDeleted    int                     `json:"lines_deleted,omitempty"`
	Command         string                  `json:"command,omitempty"`
	ExitCode        *int                    `json:"exit_code,omitempty"`
	DurationSeconds float64                 `json:"duration_seconds,omitempty"`
	StepIndex       int                     `json:"step_index,omitempty"`
	Timestamp       time.Time               `json:"timestamp,omitzero"`
}

// HeartbeatPayload conveys live/thinking/stalled/queued liveness telemetry and current action.
type HeartbeatPayload struct {
	State           HeartbeatState `json:"state"`
	IdleSeconds     int            `json:"idle_seconds,omitempty"`
	VMHealthy       bool           `json:"vm_healthy"`
	QueuePosition   int            `json:"queue_position,omitempty"`
	BlockingIssueID string         `json:"blocking_issue_id,omitempty"`
	Message         string         `json:"message,omitempty"`
	Action          string         `json:"action,omitempty"`
	ActionKind      string         `json:"action_kind,omitempty"`
	ActionSeconds   int            `json:"action_seconds,omitempty"`
}

// PhaseTransitionPayload describes a workflow entering or finishing a Factory phase.
type PhaseTransitionPayload struct {
	Phase            string `json:"phase"`
	State            string `json:"state"`
	Status           string `json:"status,omitempty"`
	Task             string `json:"task,omitempty"`
	Message          string `json:"message,omitempty"`
	PRNumber         int    `json:"pr_number,omitempty"`
	PRURL            string `json:"pr_url,omitempty"`
	NeedsHuman       bool   `json:"needs_human,omitempty"`
	NeedsHumanReason string `json:"needs_human_reason,omitempty"`
}

// LedgerStepPayload updates a phase ledger step with model, token, and USD cost telemetry.
type LedgerStepPayload struct {
	Phase           string                 `json:"phase,omitempty"`
	StepID          string                 `json:"step_id,omitempty"`
	Title           string                 `json:"title"`
	Subtitle        string                 `json:"subtitle,omitempty"`
	State           string                 `json:"state"`
	Model           string                 `json:"model,omitempty"`
	Usage           *trajectory.TokenUsage `json:"usage,omitempty"`
	CostUSD         float64                `json:"cost_usd,omitempty"`
	DurationSeconds float64                `json:"duration_seconds,omitempty"`
}

// AdversaryResolutionAutoApprovedMinor indicates a reviewer "revise" verdict with only
// non-blocking minor/info/low/nit/suggestion findings was confirmed safe to ignore by the author.
const AdversaryResolutionAutoApprovedMinor = "auto_approved_minor_ignored"

// AdversaryFindingsPayload carries structured reviewer verdict outcomes and findings.
type AdversaryFindingsPayload struct {
	Phase      string                      `json:"phase,omitempty"`
	StepID     string                      `json:"step_id,omitempty"`
	Model      string                      `json:"model,omitempty"`
	Verdict    string                      `json:"verdict"`
	Resolution string                      `json:"resolution,omitempty"`
	Summary    string                      `json:"summary,omitempty"`
	Findings   []trajectory.VerdictFinding `json:"findings,omitempty"`
	CostUSD    float64                     `json:"cost_usd,omitempty"`
}

// CostUpdatePayload reports incremental or cumulative model token and USD cost telemetry.
type CostUpdatePayload struct {
	Phase        string                 `json:"phase,omitempty"`
	StepID       string                 `json:"step_id,omitempty"`
	Model        string                 `json:"model,omitempty"`
	Usage        *trajectory.TokenUsage `json:"usage,omitempty"`
	StepCostUSD  float64                `json:"step_cost_usd,omitempty"`
	TotalCostUSD float64                `json:"total_cost_usd,omitempty"`
	TotalTokens  int                    `json:"total_tokens,omitempty"`
}

// StreamEnvelope is the typed JSON envelope published onto Hatchet Durable Streams
// (topic cockpit:run:<workflow-run-id>) and bridged over SSE to the Cockpit UI.
type StreamEnvelope struct {
	Cursor            int64                     `json:"cursor,omitempty"`
	Type              EnvelopeType              `json:"type"`
	WorkflowRunID     string                    `json:"workflow_run_id,omitempty"`
	IssueID           string                    `json:"issue_id,omitempty"`
	Phase             string                    `json:"phase,omitempty"`
	Timestamp         time.Time                 `json:"timestamp"`
	PhaseTransition   *PhaseTransitionPayload   `json:"phase_transition,omitempty"`
	LedgerStep        *LedgerStepPayload        `json:"ledger_step,omitempty"`
	AdversaryFindings *AdversaryFindingsPayload `json:"adversary_findings,omitempty"`
	Activity          *ActivityItem             `json:"activity,omitempty"`
	Heartbeat         *HeartbeatPayload         `json:"heartbeat,omitempty"`
	CostUpdate        *CostUpdatePayload        `json:"cost_update,omitempty"`
}

// ClassifyHeartbeat maps idle duration, VM liveness, and queue status to a HeartbeatState.
func ClassifyHeartbeat(idleFor time.Duration, vmHealthy, queued bool) HeartbeatState {
	if queued {
		return HeartbeatQueued
	}
	if !vmHealthy || idleFor >= HeartbeatStalledAfter {
		return HeartbeatStalled
	}
	if idleFor >= HeartbeatThinkingAfter {
		return HeartbeatThinking
	}
	return HeartbeatLive
}

// ClassifyActionHeartbeat maps an active known operation (such as a running shell command,
// demo run, CI wait, or LLM thinking turn), silence duration, and VM liveness to a HeartbeatState.
// Healthy commands and demo runs stay live while the worker confirms process liveness;
// LLM thinking turns stay in thinking until HeartbeatLLMStalledAfter.
func ClassifyActionHeartbeat(actionKind string, idleFor time.Duration, vmHealthy, queued bool) HeartbeatState {
	if queued {
		return HeartbeatQueued
	}
	if !vmHealthy {
		return HeartbeatStalled
	}
	switch strings.ToLower(strings.TrimSpace(actionKind)) {
	case trajectory.ActionKindToolCommand,
		trajectory.ActionKindStageCommand,
		trajectory.ActionKindToolEdit,
		trajectory.ActionKindToolRead,
		trajectory.ActionKindTool:
		return HeartbeatLive
	case trajectory.ActionKindCIWait:
		return HeartbeatThinking
	case trajectory.ActionKindLLMThinking:
		if idleFor >= HeartbeatLLMStalledAfter {
			return HeartbeatStalled
		}
		if idleFor >= HeartbeatThinkingAfter {
			return HeartbeatThinking
		}
		return HeartbeatLive
	default:
		return ClassifyHeartbeat(idleFor, vmHealthy, queued)
	}
}

type waitingGateSnapshot struct {
	phase string
	pt    PhaseTransitionPayload
	ts    time.Time
}

type streamFoldState struct {
	meta            map[string]any
	waiting         *waitingGateSnapshot
	activePostSteps map[string]string
}

// FoldStreamEnvelopesIntoRun enriches an in-flight RawRun's Metadata and LastHeartbeatAt
// from retained Hatchet Durable Stream envelopes so human PR approval gates, mid-task PR
// URLs/numbers, Needs Human escalations, post-gate revision rounds, and present-tense phase
// statuses are projected accurately even before the durable Hatchet task finishes.
func FoldStreamEnvelopesIntoRun(run *RawRun, envelopes []StreamEnvelope) {
	if run == nil || len(envelopes) == 0 || isTerminalStatus(run.Status) {
		return
	}
	meta := make(map[string]any, len(run.Metadata)+8)
	maps.Copy(meta, run.Metadata)

	fold := streamFoldState{
		meta:            meta,
		activePostSteps: make(map[string]string),
	}

	var latest time.Time
	if run.LastHeartbeatAt != nil {
		latest = *run.LastHeartbeatAt
	}

	for _, env := range envelopes {
		if env.Timestamp.After(latest) {
			latest = env.Timestamp
		}
		fold.apply(env)
	}

	if !latest.IsZero() {
		ts := latest.UTC()
		run.LastHeartbeatAt = &ts
	}
	run.Metadata = meta
}

func (s *streamFoldState) apply(env StreamEnvelope) {
	switch env.Type {
	case EventPhaseTransition:
		if env.PhaseTransition != nil {
			s.applyPhaseTransition(env)
		}
	case EventLedgerStep:
		if env.LedgerStep != nil {
			s.applyPostGateLedgerStep(env)
		}
	case EventHeartbeat:
		if env.Heartbeat != nil {
			s.applyHeartbeat(env)
		}
	}
}

func (s *streamFoldState) applyHeartbeat(env StreamEnvelope) {
	if s.waiting != nil && len(s.activePostSteps) == 0 {
		return
	}
	hb := env.Heartbeat
	if state := strings.ToLower(strings.TrimSpace(string(hb.State))); state != "" {
		s.meta["heartbeat_state"] = state
	}
	s.meta["heartbeat_vm_healthy"] = hb.VMHealthy
	if !env.Timestamp.IsZero() {
		s.meta["heartbeat_at"] = env.Timestamp.UTC().Format(time.RFC3339Nano)
	}
	action := strings.TrimSpace(hb.Action)
	if action == "" {
		if hb.State == HeartbeatQueued || !hb.VMHealthy {
			clearHeartbeatActionMeta(s.meta)
		}
		return
	}
	s.applyHeartbeatActionMeta(action, hb.ActionKind, hb.ActionSeconds, env.Timestamp)
}

func (s *streamFoldState) applyHeartbeatActionMeta(action, rawKind string, actionSeconds int, ts time.Time) {
	s.meta["current_action"] = action
	if actionKind := strings.ToLower(strings.TrimSpace(rawKind)); actionKind != "" {
		s.meta["current_action_kind"] = actionKind
	} else {
		delete(s.meta, "current_action_kind")
	}
	if ts.IsZero() {
		return
	}
	startedAt := ts.UTC()
	if actionSeconds > 0 {
		startedAt = startedAt.Add(-time.Duration(actionSeconds) * time.Second)
	}
	s.meta["action_started_at"] = startedAt.Format(time.RFC3339Nano)
}

func clearHeartbeatActionMeta(meta map[string]any) {
	delete(meta, "current_action")
	delete(meta, "current_action_kind")
	delete(meta, "action_started_at")
}

func clearHeartbeatMeta(meta map[string]any) {
	delete(meta, "heartbeat_state")
	delete(meta, "heartbeat_vm_healthy")
	delete(meta, "heartbeat_at")
	clearHeartbeatActionMeta(meta)
}

func (s *streamFoldState) applyPhaseTransition(env StreamEnvelope) {
	pt := env.PhaseTransition
	phase := strings.ToLower(strings.TrimSpace(cmp.Or(pt.Phase, env.Phase)))
	applyPhaseTransitionPRMeta(s.meta, phase, pt.PRNumber, pt.PRURL)
	clear(s.activePostSteps)

	switch strings.ToLower(strings.TrimSpace(pt.State)) {
	case "waiting":
		s.waiting = &waitingGateSnapshot{phase: phase, pt: *pt, ts: env.Timestamp}
		clearHeartbeatMeta(s.meta)
		applyWaitingGateMeta(s.meta, phase, pt, env.Timestamp)
	case "running", "active", "in_progress":
		s.waiting = nil
		clearWaitingGateMeta(s.meta)
		clearHeartbeatMeta(s.meta)
		s.meta["awaiting_approval"] = "none"
		if status := strings.TrimSpace(pt.Status); status != "" {
			s.meta["current_status"] = status
		}
	case "done", "completed", "succeeded":
		s.waiting = nil
		clearWaitingGateMeta(s.meta)
		clearHeartbeatMeta(s.meta)
		delete(s.meta, "current_status")
	}
}

func (s *streamFoldState) applyPostGateLedgerStep(env StreamEnvelope) {
	if s.waiting == nil {
		return
	}
	ls := env.LedgerStep
	stepKey := cmp.Or(strings.TrimSpace(ls.StepID), strings.TrimSpace(ls.Title))
	if stepKey == "" {
		return
	}
	switch strings.ToLower(strings.TrimSpace(ls.State)) {
	case "running", "active", "in_progress":
		status := postGateRevisionStatus(s.waiting.phase, stepKey, ls.Title)
		s.activePostSteps[stepKey] = status
		clearWaitingGateMeta(s.meta)
		s.meta["awaiting_approval"] = "none"
		if status != "" {
			s.meta["current_status"] = status
		}
	case "done", "completed", "succeeded", "failed", "error":
		s.finishPostGateLedgerStep(stepKey, env.Timestamp)
	}
}

func (s *streamFoldState) finishPostGateLedgerStep(stepKey string, ts time.Time) {
	if _, tracked := s.activePostSteps[stepKey]; !tracked {
		return
	}
	delete(s.activePostSteps, stepKey)
	if len(s.activePostSteps) > 0 {
		for _, status := range s.activePostSteps {
			if status != "" {
				s.meta["current_status"] = status
				break
			}
		}
		return
	}
	reopenTS := ts
	if reopenTS.IsZero() {
		reopenTS = s.waiting.ts
	}
	applyWaitingGateMeta(s.meta, s.waiting.phase, &s.waiting.pt, reopenTS)
}

func postGateRevisionStatus(waitingPhase, stepKey, rawTitle string) string {
	switch {
	case waitingPhase == "proposal" && strings.EqualFold(stepKey, "propose"):
		return "Revising proposal.md"
	case waitingPhase == "design" && strings.EqualFold(stepKey, "design"):
		return "Revising design.md"
	default:
		return StripRoundClutter(rawTitle)
	}
}

func applyPhaseTransitionPRMeta(meta map[string]any, phase string, prNum int, rawURL string) {
	prURL := sanitizeProductURL(rawURL)
	if prNum <= 0 && prURL == "" {
		return
	}
	switch phase {
	case "proposal":
		if prNum > 0 {
			meta["proposal_pr_number"] = prNum
		}
		if prURL != "" {
			meta["proposal_pr_url"] = prURL
		}
	case "design":
		if prNum > 0 {
			meta["design_pr_number"] = prNum
		}
		if prURL != "" {
			meta["design_pr_url"] = prURL
		}
	default:
		if prNum > 0 {
			meta["pr_number"] = prNum
		}
		if prURL != "" {
			meta["pr_url"] = prURL
		}
	}
}

func applyWaitingGateMeta(meta map[string]any, phase string, pt *PhaseTransitionPayload, ts time.Time) {
	status := strings.TrimSpace(pt.Status)
	if status != "" {
		meta["current_status"] = status
	}
	if pt.NeedsHuman || strings.Contains(strings.ToLower(status), "needs human") {
		meta["needs_human"] = true
		if reason := strings.TrimSpace(cmp.Or(pt.NeedsHumanReason, pt.Message)); reason != "" {
			meta["needs_human_reason"] = reason
		}
		delete(meta, "awaiting_approval")
		return
	}
	gateKind := gateKindForPhase(phase)
	if gateKind == "" {
		return
	}
	meta["awaiting_approval"] = gateKind
	meta["needs_human"] = false
	delete(meta, "needs_human_reason")
	if !ts.IsZero() {
		meta["pr_opened_at"] = ts.UTC().Format(time.RFC3339)
	}
}

func clearWaitingGateMeta(meta map[string]any) {
	delete(meta, "awaiting_approval")
	meta["needs_human"] = false
	delete(meta, "needs_human_reason")
	delete(meta, "pr_opened_at")
}

func gateKindForPhase(phase string) string {
	switch phase {
	case "proposal":
		return "proposal"
	case "design":
		return "design"
	case "final_pr", "ci_and_merge", "ci_merge", "pr", "code":
		return "code"
	default:
		return ""
	}
}
