package cockpit

import (
	"strings"
	"time"

	"hatchery/internal/trajectory"
)

const (
	// HeartbeatThinkingAfter is the idle threshold after which a healthy run transitions from live to thinking.
	HeartbeatThinkingAfter = 15 * time.Second
	// HeartbeatStalledAfter is the idle threshold after which a run is classified as stalled.
	HeartbeatStalledAfter = 60 * time.Second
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

// HeartbeatPayload conveys live/thinking/stalled/queued liveness telemetry.
type HeartbeatPayload struct {
	State           HeartbeatState `json:"state"`
	IdleSeconds     int            `json:"idle_seconds,omitempty"`
	VMHealthy       bool           `json:"vm_healthy"`
	QueuePosition   int            `json:"queue_position,omitempty"`
	BlockingIssueID string         `json:"blocking_issue_id,omitempty"`
	Message         string         `json:"message,omitempty"`
}

// PhaseTransitionPayload describes a workflow entering or finishing a Factory phase.
type PhaseTransitionPayload struct {
	Phase   string `json:"phase"`
	State   string `json:"state"`
	Status  string `json:"status,omitempty"`
	Task    string `json:"task,omitempty"`
	Message string `json:"message,omitempty"`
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

// AdversaryFindingsPayload carries structured reviewer verdict outcomes and findings.
type AdversaryFindingsPayload struct {
	Phase    string                      `json:"phase,omitempty"`
	StepID   string                      `json:"step_id,omitempty"`
	Model    string                      `json:"model,omitempty"`
	Verdict  string                      `json:"verdict"`
	Summary  string                      `json:"summary,omitempty"`
	Findings []trajectory.VerdictFinding `json:"findings,omitempty"`
	CostUSD  float64                     `json:"cost_usd,omitempty"`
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
