package cockpit

import (
	"testing"
	"time"
)

func TestSlotForCodeRunner(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		codeRunner string
		want       string
	}{
		{name: "empty defaults to linux", codeRunner: "", want: SlotLinuxVM},
		{name: "firecracker maps to linux", codeRunner: "firecracker", want: SlotLinuxVM},
		{name: "macos maps to macos_ios", codeRunner: "macos", want: SlotMacOSIOS},
		{name: "macos case insensitive", codeRunner: "  MacOS ", want: SlotMacOSIOS},
		{name: "unknown defaults to linux", codeRunner: "docker", want: SlotLinuxVM},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := SlotForCodeRunner(tc.codeRunner); got != tc.want {
				t.Fatalf("SlotForCodeRunner(%q) = %q, want %q", tc.codeRunner, got, tc.want)
			}
		})
	}
}

func TestResolveSlots(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name            string
		candidates      []SlotCandidate
		wantLinux       SlotState
		wantMac         SlotState
		wantAssignments map[string]SlotAssignment
	}{
		{
			name:       "empty candidates keeps both slots idle",
			candidates: nil,
			wantLinux:  SlotState{Slot: SlotLinuxVM},
			wantMac:    SlotState{Slot: SlotMacOSIOS},
		},
		{
			name: "linux active with fifo queued dev-flow and exploratory qa",
			candidates: []SlotCandidate{
				{
					RunID:            "run-exp",
					IssueID:          "SAC-348",
					Workflow:         workflowExploratoryFlow,
					Slot:             SlotLinuxVM,
					VerifyingIssueID: "SAC-341",
					Executing:        false,
					EnqueuedAt:       now.Add(-65 * time.Second),
				},
				{
					RunID:      "run-active",
					IssueID:    "SAC-345",
					Workflow:   workflowDevFlow,
					Slot:       SlotLinuxVM,
					Executing:  true,
					EnqueuedAt: now.Add(-15 * time.Minute),
					StartedAt:  now.Add(-14 * time.Minute),
				},
				{
					RunID:      "run-q1",
					IssueID:    "SAC-346",
					Workflow:   workflowDevFlow,
					Slot:       SlotLinuxVM,
					Executing:  false,
					EnqueuedAt: now.Add(-252 * time.Second),
				},
			},
			wantLinux: SlotState{
				Slot:          SlotLinuxVM,
				Busy:          true,
				ActiveIssueID: "SAC-345",
				ActiveRunID:   "run-active",
				QueueDepth:    2,
			},
			wantMac: SlotState{Slot: SlotMacOSIOS},
			wantAssignments: map[string]SlotAssignment{
				"run-active": {Slot: SlotLinuxVM, Active: true},
				"run-q1": {
					Slot:            SlotLinuxVM,
					Active:          false,
					QueuePosition:   1,
					BlockingIssueID: "SAC-345",
					QueueBadge:      "QUEUED #1 · BEHIND SAC-345",
					WaitSeconds:     252,
				},
				"run-exp": {
					Slot:            SlotLinuxVM,
					Active:          false,
					QueuePosition:   2,
					BlockingIssueID: "SAC-345",
					QueueBadge:      "QUEUED #2 · VERIFYING SAC-341",
					WaitSeconds:     65,
				},
			},
		},
		{
			name: "contending executing runs demote later start to fifo queue per slot independently",
			candidates: []SlotCandidate{
				{
					RunID:      "linux-2",
					IssueID:    "SAC-502",
					Workflow:   workflowDevFlow,
					Slot:       SlotLinuxVM,
					Executing:  true,
					EnqueuedAt: now.Add(-2 * time.Minute),
					StartedAt:  now.Add(-90 * time.Second),
				},
				{
					RunID:      "linux-1",
					IssueID:    "SAC-501",
					Workflow:   workflowDevFlow,
					Slot:       SlotLinuxVM,
					Executing:  true,
					EnqueuedAt: now.Add(-5 * time.Minute),
					StartedAt:  now.Add(-4 * time.Minute),
				},
				{
					RunID:      "mac-1",
					IssueID:    "SAC-601",
					Workflow:   workflowDevFlow,
					Slot:       SlotMacOSIOS,
					Executing:  true,
					EnqueuedAt: now.Add(-3 * time.Minute),
					StartedAt:  now.Add(-2 * time.Minute),
				},
				{
					RunID:      "mac-2",
					IssueID:    "SAC-602",
					Workflow:   workflowBugFlow,
					Slot:       SlotMacOSIOS,
					Executing:  false,
					EnqueuedAt: now.Add(-30 * time.Second),
				},
			},
			wantLinux: SlotState{
				Slot:          SlotLinuxVM,
				Busy:          true,
				ActiveIssueID: "SAC-501",
				ActiveRunID:   "linux-1",
				QueueDepth:    1,
			},
			wantMac: SlotState{
				Slot:          SlotMacOSIOS,
				Busy:          true,
				ActiveIssueID: "SAC-601",
				ActiveRunID:   "mac-1",
				QueueDepth:    1,
			},
			wantAssignments: map[string]SlotAssignment{
				"linux-1": {Slot: SlotLinuxVM, Active: true},
				"linux-2": {
					Slot:            SlotLinuxVM,
					Active:          false,
					QueuePosition:   1,
					BlockingIssueID: "SAC-501",
					QueueBadge:      "QUEUED #1 · BEHIND SAC-501",
					WaitSeconds:     120,
				},
				"mac-1": {Slot: SlotMacOSIOS, Active: true},
				"mac-2": {
					Slot:            SlotMacOSIOS,
					Active:          false,
					QueuePosition:   1,
					BlockingIssueID: "SAC-601",
					QueueBadge:      "QUEUED #1 · BEHIND SAC-601",
					WaitSeconds:     30,
				},
			},
		},
		{
			name: "queued without active blocker uses tie-breaker and clamps negative wait",
			candidates: []SlotCandidate{
				{
					RunID:      "run-b",
					IssueID:    "SAC-702",
					Workflow:   workflowDevFlow,
					Slot:       SlotLinuxVM,
					Executing:  false,
					EnqueuedAt: now.Add(10 * time.Second),
				},
				{
					RunID:      "run-a",
					IssueID:    "SAC-701",
					Workflow:   workflowDevFlow,
					Slot:       SlotLinuxVM,
					Executing:  false,
					EnqueuedAt: now.Add(10 * time.Second),
				},
			},
			wantLinux: SlotState{
				Slot:       SlotLinuxVM,
				Busy:       false,
				QueueDepth: 2,
			},
			wantMac: SlotState{Slot: SlotMacOSIOS},
			wantAssignments: map[string]SlotAssignment{
				"run-a": {
					Slot:          SlotLinuxVM,
					Active:        false,
					QueuePosition: 1,
					QueueBadge:    "QUEUED #1",
					WaitSeconds:   0,
				},
				"run-b": {
					Slot:          SlotLinuxVM,
					Active:        false,
					QueuePosition: 2,
					QueueBadge:    "QUEUED #2",
					WaitSeconds:   0,
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			occ, assigns := ResolveSlots(tc.candidates, now)
			if occ.LinuxVM != tc.wantLinux {
				t.Errorf("LinuxVM = %+v, want %+v", occ.LinuxVM, tc.wantLinux)
			}
			if occ.MacOSIOS != tc.wantMac {
				t.Errorf("MacOSIOS = %+v, want %+v", occ.MacOSIOS, tc.wantMac)
			}
			for id, want := range tc.wantAssignments {
				got, ok := assigns[id]
				if !ok {
					t.Errorf("missing assignment for %s", id)
					continue
				}
				if got != want {
					t.Errorf("assignment[%s] = %+v, want %+v", id, got, want)
				}
			}
		})
	}
}
