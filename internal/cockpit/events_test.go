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

func TestFoldStreamEnvelopesIntoRun_PostGateLedgerStepLifecycle(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 12, 14, 53, 43, 0, time.UTC)
	prURL := "https://forgejo.example.com/sachin/polestr/pulls/18"

	makeBaseRun := func() RawRun {
		return RawRun{
			RunID:     "0b720e10-4d97-430a-b7e7-9b3aa5fbbb4e",
			Workflow:  "dev-flow",
			Status:    "RUNNING",
			CreatedAt: t0.Add(-20 * time.Minute),
		}
	}

	waitEnv := StreamEnvelope{
		Type:      EventPhaseTransition,
		Phase:     "design",
		Timestamp: t0,
		PhaseTransition: &PhaseTransitionPayload{
			Phase:    "design",
			State:    "waiting",
			Status:   "Awaiting Design Approval",
			Task:     "design-and-review",
			PRNumber: 18,
			PRURL:    prURL,
		},
	}

	// 1. Post-gate running ledger_step unlatches waiting gate and sets Revising design.md.
	runRevising := makeBaseRun()
	FoldStreamEnvelopesIntoRun(&runRevising, []StreamEnvelope{
		// Untracked done step before waiting gate is ignored cleanly.
		{
			Type:      EventLedgerStep,
			Phase:     "design",
			Timestamp: t0.Add(-time.Minute),
			LedgerStep: &LedgerStepPayload{
				Phase:  "design",
				StepID: "design",
				Title:  "Draft design",
				State:  "done",
			},
		},
		waitEnv,
		{
			Type:      EventLedgerStep,
			Phase:     "design",
			Timestamp: t0.Add(22 * time.Minute),
			LedgerStep: &LedgerStepPayload{
				Phase:  "design",
				StepID: "design",
				Title:  "Draft design",
				State:  "running",
			},
		},
	})
	if got := runRevising.Metadata["awaiting_approval"]; got != "none" {
		t.Fatalf("awaiting_approval while design-2 running = %v, want \"none\"", got)
	}
	if got := runRevising.Metadata["current_status"]; got != "Revising design.md" {
		t.Fatalf("current_status while design-2 running = %v, want \"Revising design.md\"", got)
	}
	if got := runRevising.Metadata["design_pr_number"]; got != 18 {
		t.Fatalf("design_pr_number = %v, want 18", got)
	}

	// 2. Sequential design -> design-review stays active while design-review runs, then re-latches waiting when done.
	doneAt := t0.Add(40 * time.Minute)
	runRoundDone := makeBaseRun()
	FoldStreamEnvelopesIntoRun(&runRoundDone, []StreamEnvelope{
		waitEnv,
		{
			Type:      EventLedgerStep,
			Phase:     "design",
			Timestamp: t0.Add(22 * time.Minute),
			LedgerStep: &LedgerStepPayload{
				Phase:  "design",
				StepID: "design",
				Title:  "Draft design",
				State:  "running",
			},
		},
		{
			Type:      EventLedgerStep,
			Phase:     "design",
			Timestamp: t0.Add(37 * time.Minute),
			LedgerStep: &LedgerStepPayload{
				Phase:  "design",
				StepID: "design-review",
				Title:  "Review design",
				State:  "running",
			},
		},
		{
			Type:      EventLedgerStep,
			Phase:     "design",
			Timestamp: t0.Add(37*time.Minute + time.Second),
			LedgerStep: &LedgerStepPayload{
				Phase:  "design",
				StepID: "design",
				Title:  "Draft design",
				State:  "done",
			},
		},
		{
			Type:      EventLedgerStep,
			Phase:     "design",
			Timestamp: doneAt,
			LedgerStep: &LedgerStepPayload{
				Phase:  "design",
				StepID: "design-review",
				Title:  "Review design",
				State:  "done",
			},
		},
	})
	if got := runRoundDone.Metadata["awaiting_approval"]; got != "design" {
		t.Fatalf("awaiting_approval after post-gate steps finish = %v, want \"design\"", got)
	}
	if got := runRoundDone.Metadata["pr_opened_at"]; got != doneAt.UTC().Format(time.RFC3339) {
		t.Fatalf("pr_opened_at = %v, want %q", got, doneAt.UTC().Format(time.RFC3339))
	}

	// 3. Proposal phase post-gate step maps "propose" -> "Revising proposal.md" and closes cleanly on phase_transition done.
	runProposal := makeBaseRun()
	FoldStreamEnvelopesIntoRun(&runProposal, []StreamEnvelope{
		{
			Type:      EventPhaseTransition,
			Phase:     "proposal",
			Timestamp: t0,
			PhaseTransition: &PhaseTransitionPayload{
				Phase:  "proposal",
				State:  "waiting",
				Status: "Awaiting Proposal Approval",
			},
		},
		{
			Type:      EventLedgerStep,
			Phase:     "proposal",
			Timestamp: t0.Add(5 * time.Minute),
			LedgerStep: &LedgerStepPayload{
				Phase:  "proposal",
				StepID: "propose",
				Title:  "Draft proposal",
				State:  "running",
			},
		},
	})
	if got := runProposal.Metadata["current_status"]; got != "Revising proposal.md" {
		t.Fatalf("proposal post-gate status = %v, want \"Revising proposal.md\"", got)
	}
	FoldStreamEnvelopesIntoRun(&runProposal, []StreamEnvelope{
		{
			Type:      EventPhaseTransition,
			Phase:     "proposal",
			Timestamp: t0.Add(10 * time.Minute),
			PhaseTransition: &PhaseTransitionPayload{
				Phase:  "proposal",
				State:  "done",
				Status: "Proposal approved",
			},
		},
	})
	if _, exists := runProposal.Metadata["awaiting_approval"]; exists {
		t.Fatalf("expected awaiting_approval cleared on done, got %v", runProposal.Metadata["awaiting_approval"])
	}
}

func TestClassifyActionHeartbeat(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		actionKind string
		idleFor    time.Duration
		vmHealthy  bool
		queued     bool
		want       HeartbeatState
	}{
		{name: "active tool command stays live past 60s", actionKind: trajectory.ActionKindToolCommand, idleFor: 8 * time.Minute, vmHealthy: true, want: HeartbeatLive},
		{name: "direct stage command stays live past 60s", actionKind: trajectory.ActionKindStageCommand, idleFor: 5 * time.Minute, vmHealthy: true, want: HeartbeatLive},
		{name: "ci wait stays thinking", actionKind: trajectory.ActionKindCIWait, idleFor: 10 * time.Minute, vmHealthy: true, want: HeartbeatThinking},
		{name: "llm thinking under 15s is live", actionKind: trajectory.ActionKindLLMThinking, idleFor: 10 * time.Second, vmHealthy: true, want: HeartbeatLive},
		{name: "llm thinking at 90s stays thinking", actionKind: trajectory.ActionKindLLMThinking, idleFor: 90 * time.Second, vmHealthy: true, want: HeartbeatThinking},
		{name: "llm thinking at 15m stalls", actionKind: trajectory.ActionKindLLMThinking, idleFor: 15 * time.Minute, vmHealthy: true, want: HeartbeatStalled},
		{name: "unhealthy vm stalls tool command immediately", actionKind: trajectory.ActionKindToolCommand, idleFor: 2 * time.Second, vmHealthy: false, want: HeartbeatStalled},
		{name: "queued overrides action", actionKind: trajectory.ActionKindToolCommand, idleFor: 0, vmHealthy: true, queued: true, want: HeartbeatQueued},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ClassifyActionHeartbeat(tc.actionKind, tc.idleFor, tc.vmHealthy, tc.queued); got != tc.want {
				t.Fatalf("ClassifyActionHeartbeat(%q, %v, vmHealthy=%v, queued=%v) = %q, want %q",
					tc.actionKind, tc.idleFor, tc.vmHealthy, tc.queued, got, tc.want)
			}
		})
	}
}

func TestFoldStreamEnvelopesIntoRun_HeartbeatActionLifecycle(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
	run := RawRun{RunID: "run-act-1", Workflow: "dev-flow", Status: "RUNNING", CreatedAt: t0.Add(-10 * time.Minute)}

	FoldStreamEnvelopesIntoRun(&run, []StreamEnvelope{
		{
			Type:      EventHeartbeat,
			Phase:     "build",
			Timestamp: t0,
			Heartbeat: &HeartbeatPayload{
				State:         HeartbeatLive,
				VMHealthy:     true,
				Action:        "Running demo",
				ActionKind:    trajectory.ActionKindToolCommand,
				ActionSeconds: 120,
			},
		},
	})
	if got := run.Metadata["current_action"]; got != "Running demo" {
		t.Fatalf("current_action = %v, want Running demo", got)
	}
	if got := run.Metadata["current_action_kind"]; got != trajectory.ActionKindToolCommand {
		t.Fatalf("current_action_kind = %v, want %q", got, trajectory.ActionKindToolCommand)
	}
	if got := run.Metadata["heartbeat_state"]; got != string(HeartbeatLive) {
		t.Fatalf("heartbeat_state = %v, want live", got)
	}

	// Waiting gate clears active action metadata.
	FoldStreamEnvelopesIntoRun(&run, []StreamEnvelope{
		{
			Type:      EventPhaseTransition,
			Phase:     "final_pr",
			Timestamp: t0.Add(time.Minute),
			PhaseTransition: &PhaseTransitionPayload{
				Phase:    "final_pr",
				State:    "waiting",
				Status:   "Awaiting PR Approval",
				PRNumber: 29,
			},
		},
	})
	if _, exists := run.Metadata["current_action"]; exists {
		t.Fatalf("expected current_action cleared on waiting transition, got %v", run.Metadata["current_action"])
	}
}
