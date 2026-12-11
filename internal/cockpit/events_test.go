package cockpit

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hatchery/internal/trajectory"
)

func TestRunStreamTopic(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "run-abc-123", want: "cockpit:run:run-abc-123"},
		{in: "  run-xyz  ", want: "cockpit:run:run-xyz"},
		{in: "", want: "cockpit:run:"},
	}
	for _, tc := range tests {
		if got := RunStreamTopic(tc.in); got != tc.want {
			t.Errorf("RunStreamTopic(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestClassifyHeartbeat(t *testing.T) {
	tests := []struct {
		name      string
		idleFor   time.Duration
		vmHealthy bool
		queued    bool
		want      HeartbeatState
	}{
		{name: "queued overrides healthy and live", idleFor: 0, vmHealthy: true, queued: true, want: HeartbeatQueued},
		{name: "queued overrides unhealthy and long idle", idleFor: 5 * time.Minute, vmHealthy: false, queued: true, want: HeartbeatQueued},
		{name: "unhealthy vm stalls immediately", idleFor: 0, vmHealthy: false, queued: false, want: HeartbeatStalled},
		{name: "unhealthy vm at 10s stalls", idleFor: 10 * time.Second, vmHealthy: false, queued: false, want: HeartbeatStalled},
		{name: "negative idle healthy is live", idleFor: -2 * time.Second, vmHealthy: true, queued: false, want: HeartbeatLive},
		{name: "zero idle healthy is live", idleFor: 0, vmHealthy: true, queued: false, want: HeartbeatLive},
		{name: "under 15s healthy is live", idleFor: 14*time.Second + 999*time.Millisecond, vmHealthy: true, queued: false, want: HeartbeatLive},
		{name: "exactly 15s healthy is thinking", idleFor: 15 * time.Second, vmHealthy: true, queued: false, want: HeartbeatThinking},
		{name: "34s healthy is thinking", idleFor: 34 * time.Second, vmHealthy: true, queued: false, want: HeartbeatThinking},
		{name: "under 60s healthy is thinking", idleFor: 59*time.Second + 999*time.Millisecond, vmHealthy: true, queued: false, want: HeartbeatThinking},
		{name: "exactly 60s healthy is stalled", idleFor: 60 * time.Second, vmHealthy: true, queued: false, want: HeartbeatStalled},
		{name: "over 60s healthy is stalled", idleFor: 68 * time.Second, vmHealthy: true, queued: false, want: HeartbeatStalled},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyHeartbeat(tc.idleFor, tc.vmHealthy, tc.queued); got != tc.want {
				t.Fatalf("ClassifyHeartbeat(%v, vmHealthy=%v, queued=%v) = %q, want %q",
					tc.idleFor, tc.vmHealthy, tc.queued, got, tc.want)
			}
		})
	}
}

func TestStreamEnvelopeJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 11, 14, 30, 0, 0, time.UTC)
	exitZero := 0

	envelopes := []struct {
		name      string
		env       StreamEnvelope
		wantField string
	}{
		{
			name: "phase_transition",
			env: StreamEnvelope{
				Cursor:        1,
				Type:          EventPhaseTransition,
				WorkflowRunID: "wf-1",
				IssueID:       "SAC-424",
				Phase:         "design",
				Timestamp:     now,
				PhaseTransition: &PhaseTransitionPayload{
					Phase:  "design",
					State:  "running",
					Status: "Reviewing design.md",
				},
			},
			wantField: `"phase_transition"`,
		},
		{
			name: "ledger_step",
			env: StreamEnvelope{
				Cursor:        2,
				Type:          EventLedgerStep,
				WorkflowRunID: "wf-1",
				IssueID:       "SAC-424",
				Phase:         "build",
				Timestamp:     now,
				LedgerStep: &LedgerStepPayload{
					Phase:   "build",
					StepID:  "apply-change",
					Title:   "Implement stream accumulator",
					State:   "running",
					Model:   "ultra/gemini-4-neon-high",
					CostUSD: 0.14,
					Usage:   &trajectory.TokenUsage{InputTokens: 12000, OutputTokens: 2000, TotalTokens: 14000},
				},
			},
			wantField: `"ledger_step"`,
		},
		{
			name: "adversary_findings",
			env: StreamEnvelope{
				Cursor:        3,
				Type:          EventAdversaryFindings,
				WorkflowRunID: "wf-1",
				IssueID:       "SAC-424",
				Phase:         "design",
				Timestamp:     now,
				AdversaryFindings: &AdversaryFindingsPayload{
					Phase:   "design",
					Model:   "melious/glm-5.3",
					Verdict: "revise",
					Summary: "Clarify SSE cursor replay",
					Findings: []trajectory.VerdictFinding{
						{Severity: "high", Path: "docs/design.md", Line: 48, Message: "Handle Last-Event-ID"},
					},
					CostUSD: 0.02,
				},
			},
			wantField: `"adversary_findings"`,
		},
		{
			name: "activity",
			env: StreamEnvelope{
				Cursor:        4,
				Type:          EventActivity,
				WorkflowRunID: "wf-1",
				IssueID:       "SAC-424",
				Phase:         "build",
				Timestamp:     now,
				Activity: &ActivityItem{
					Kind:            trajectory.SemanticVerify,
					Summary:         "go test ./...",
					Command:         "go test ./...",
					ExitCode:        &exitZero,
					DurationSeconds: 1.4,
					StepIndex:       7,
					Timestamp:       now,
				},
			},
			wantField: `"activity"`,
		},
		{
			name: "heartbeat",
			env: StreamEnvelope{
				Cursor:        5,
				Type:          EventHeartbeat,
				WorkflowRunID: "wf-1",
				IssueID:       "SAC-424",
				Timestamp:     now,
				Heartbeat: &HeartbeatPayload{
					State:           HeartbeatQueued,
					IdleSeconds:     18,
					VMHealthy:       true,
					QueuePosition:   1,
					BlockingIssueID: "SAC-345",
				},
			},
			wantField: `"heartbeat"`,
		},
		{
			name: "cost_update",
			env: StreamEnvelope{
				Cursor:        6,
				Type:          EventCostUpdate,
				WorkflowRunID: "wf-1",
				IssueID:       "SAC-424",
				Phase:         "build",
				Timestamp:     now,
				CostUpdate: &CostUpdatePayload{
					Model:        "melious/glm-5.3-flash",
					StepCostUSD:  0.004,
					TotalCostUSD: 0.38,
					TotalTokens:  142400,
				},
			},
			wantField: `"cost_update"`,
		},
	}

	for _, tc := range envelopes {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.env)
			if err != nil {
				t.Fatalf("marshal %s: %v", tc.name, err)
			}
			if !strings.Contains(string(raw), tc.wantField) {
				t.Fatalf("expected snake_case field %s in JSON: %s", tc.wantField, string(raw))
			}
			var decoded StreamEnvelope
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.name, err)
			}
			if decoded.Type != tc.env.Type || decoded.Cursor != tc.env.Cursor || decoded.WorkflowRunID != tc.env.WorkflowRunID {
				t.Fatalf("round-trip header mismatch: got %+v, want %+v", decoded, tc.env)
			}
		})
	}
}
