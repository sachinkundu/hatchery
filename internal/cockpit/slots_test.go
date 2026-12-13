package cockpit

import (
	"reflect"
	"testing"
	"time"
)

func TestSlotForCodeRunnerAndCapacityForEnv(t *testing.T) {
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

	if got := LinuxVMCapacityForEnv(""); got != DefaultLinuxVMCapacity {
		t.Fatalf("LinuxVMCapacityForEnv(\"\") = %d, want %d", got, DefaultLinuxVMCapacity)
	}
	if got := LinuxVMCapacityForEnv("prod"); got != DefaultLinuxVMCapacity {
		t.Fatalf("LinuxVMCapacityForEnv(\"prod\") = %d, want %d", got, DefaultLinuxVMCapacity)
	}
	if got := LinuxVMCapacityForEnv(" Staging "); got != StagingLinuxVMCapacity {
		t.Fatalf("LinuxVMCapacityForEnv(\"staging\") = %d, want %d", got, StagingLinuxVMCapacity)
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
			name:       "empty candidates keeps both slots idle with default capacities",
			candidates: nil,
			wantLinux:  SlotState{Slot: SlotLinuxVM, Capacity: 3},
			wantMac:    SlotState{Slot: SlotMacOSIOS, Capacity: 1},
		},
		{
			name: "linux single active with fifo queued dev-flow and exploratory qa",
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
				Capacity:      3,
				ActiveCount:   1,
				ActiveIssueID: "SAC-345",
				ActiveRunID:   "run-active",
				ActiveIssues:  []string{"SAC-345"},
				ActiveRunIDs:  []string{"run-active"},
				ActiveSlots: []ActiveSlotRun{
					{SlotIndex: 0, IssueID: "SAC-345", RunID: "run-active"},
				},
				QueueDepth: 2,
			},
			wantMac: SlotState{Slot: SlotMacOSIOS, Capacity: 1},
			wantAssignments: map[string]SlotAssignment{
				"run-active": {Slot: SlotLinuxVM, Active: true, SlotIndex: 0},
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
			name: "linux 3-slot pool runs 3 active concurrently and queues 4th while macos stays single-slot",
			candidates: []SlotCandidate{
				{
					RunID:      "linux-4",
					IssueID:    "SAC-504",
					Workflow:   workflowDevFlow,
					Slot:       SlotLinuxVM,
					Executing:  true,
					EnqueuedAt: now.Add(-45 * time.Second),
					StartedAt:  now.Add(-30 * time.Second),
				},
				{
					RunID:      "linux-2",
					IssueID:    "SAC-502",
					Workflow:   workflowDevFlow,
					Slot:       SlotLinuxVM,
					Executing:  true,
					EnqueuedAt: now.Add(-3 * time.Minute),
					StartedAt:  now.Add(-2 * time.Minute),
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
					RunID:      "linux-3",
					IssueID:    "SAC-503",
					Workflow:   workflowDevFlow,
					Slot:       SlotLinuxVM,
					Executing:  true,
					EnqueuedAt: now.Add(-2 * time.Minute),
					StartedAt:  now.Add(-90 * time.Second),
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
					Executing:  true,
					EnqueuedAt: now.Add(-30 * time.Second),
					StartedAt:  now.Add(-15 * time.Second),
				},
			},
			wantLinux: SlotState{
				Slot:          SlotLinuxVM,
				Busy:          true,
				Capacity:      3,
				ActiveCount:   3,
				ActiveIssueID: "SAC-501",
				ActiveRunID:   "linux-1",
				ActiveIssues:  []string{"SAC-501", "SAC-502", "SAC-503"},
				ActiveRunIDs:  []string{"linux-1", "linux-2", "linux-3"},
				ActiveSlots: []ActiveSlotRun{
					{SlotIndex: 0, IssueID: "SAC-501", RunID: "linux-1"},
					{SlotIndex: 1, IssueID: "SAC-502", RunID: "linux-2"},
					{SlotIndex: 2, IssueID: "SAC-503", RunID: "linux-3"},
				},
				QueueDepth: 1,
			},
			wantMac: SlotState{
				Slot:          SlotMacOSIOS,
				Busy:          true,
				Capacity:      1,
				ActiveCount:   1,
				ActiveIssueID: "SAC-601",
				ActiveRunID:   "mac-1",
				ActiveIssues:  []string{"SAC-601"},
				ActiveRunIDs:  []string{"mac-1"},
				ActiveSlots: []ActiveSlotRun{
					{SlotIndex: 0, IssueID: "SAC-601", RunID: "mac-1"},
				},
				QueueDepth: 1,
			},
			wantAssignments: map[string]SlotAssignment{
				"linux-1": {Slot: SlotLinuxVM, Active: true, SlotIndex: 0},
				"linux-2": {Slot: SlotLinuxVM, Active: true, SlotIndex: 1},
				"linux-3": {Slot: SlotLinuxVM, Active: true, SlotIndex: 2},
				"linux-4": {
					Slot:               SlotLinuxVM,
					Active:             false,
					QueuePosition:      1,
					BlockingIssueID:    "SAC-501",
					AdditionalBlockers: 2,
					QueueBadge:         "QUEUED #1 · BEHIND SAC-501 +2",
					WaitSeconds:        45,
				},
				"mac-1": {Slot: SlotMacOSIOS, Active: true, SlotIndex: 0},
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
				Capacity:   3,
				QueueDepth: 2,
			},
			wantMac: SlotState{Slot: SlotMacOSIOS, Capacity: 1},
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
			if !reflect.DeepEqual(occ.LinuxVM, tc.wantLinux) {
				t.Errorf("LinuxVM = %+v, want %+v", occ.LinuxVM, tc.wantLinux)
			}
			if !reflect.DeepEqual(occ.MacOSIOS, tc.wantMac) {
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

func TestResolveSlotsForEnvAndZeroCapacityFallback(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	candidates := []SlotCandidate{
		{
			RunID:      "stg-1",
			IssueID:    "SAC-901",
			Workflow:   workflowDevFlow,
			Slot:       SlotLinuxVM,
			Executing:  true,
			EnqueuedAt: now.Add(-3 * time.Minute),
		},
		{
			RunID:      "stg-2",
			IssueID:    "SAC-902",
			Workflow:   workflowDevFlow,
			Slot:       SlotLinuxVM,
			Executing:  true,
			EnqueuedAt: now.Add(-1 * time.Minute),
		},
	}

	// Staging enforces linux_vm <= 1: stg-1 is active, stg-2 is queued behind SAC-901.
	stgOcc, stgAssigns := ResolveSlotsForEnv("staging", candidates, now)
	if stgOcc.LinuxVM.Capacity != 1 || stgOcc.LinuxVM.ActiveCount != 1 || stgOcc.LinuxVM.QueueDepth != 1 {
		t.Fatalf("staging LinuxVM = %+v, want capacity=1 active=1 queued=1", stgOcc.LinuxVM)
	}
	if !stgAssigns["stg-1"].Active || stgAssigns["stg-2"].Active || stgAssigns["stg-2"].QueueBadge != "QUEUED #1 · BEHIND SAC-901" {
		t.Fatalf("staging assignments = %+v", stgAssigns)
	}

	// Zero/negative capacity falls back to defaults (3 Linux, 1 macOS).
	fallbackOcc, fallbackAssigns := ResolveSlotsWithCapacity(candidates, 0, -1, now)
	if fallbackOcc.LinuxVM.Capacity != 3 || fallbackOcc.LinuxVM.ActiveCount != 2 || fallbackOcc.MacOSIOS.Capacity != 1 {
		t.Fatalf("fallback occupancy = %+v", fallbackOcc)
	}
	if !fallbackAssigns["stg-1"].Active || !fallbackAssigns["stg-2"].Active {
		t.Fatalf("expected both runs active under 3-slot fallback: %+v", fallbackAssigns)
	}
}

func TestResolveSlots_ConfirmedHolderBeatsOlderUnconfirmedRun(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 8, 5, 0, 0, time.UTC)
	candidates := []SlotCandidate{
		{
			RunID:         "dev-sac-350",
			IssueID:       "SAC-350",
			Workflow:      workflowDevFlow,
			Slot:          SlotMacOSIOS,
			Executing:     true,
			SlotConfirmed: false,
			EnqueuedAt:    now.Add(-20 * time.Minute),
			StartedAt:     now.Add(-20 * time.Minute),
		},
		{
			RunID:         "exp-qa-sweep",
			IssueID:       "QA SWEEP",
			Workflow:      workflowExploratoryFlow,
			Slot:          SlotMacOSIOS,
			Executing:     true,
			SlotConfirmed: true,
			EnqueuedAt:    now.Add(-6 * time.Minute),
			StartedAt:     now.Add(-6 * time.Minute),
		},
	}

	occ, assigns := ResolveSlotsForEnv(EnvProd, candidates, now)
	if occ.MacOSIOS.ActiveRunID != "exp-qa-sweep" || occ.MacOSIOS.ActiveIssueID != "QA SWEEP" || occ.MacOSIOS.QueueDepth != 1 {
		t.Fatalf("MacOSIOS = %+v, want QA SWEEP active with QueueDepth=1", occ.MacOSIOS)
	}
	if !assigns["exp-qa-sweep"].Active || assigns["dev-sac-350"].Active {
		t.Fatalf("assignments = %+v, want QA SWEEP active and SAC-350 queued", assigns)
	}
	if assigns["dev-sac-350"].QueueBadge != "QUEUED #1 · BEHIND QA SWEEP" {
		t.Fatalf("SAC-350 QueueBadge = %q, want %q", assigns["dev-sac-350"].QueueBadge, "QUEUED #1 · BEHIND QA SWEEP")
	}
}
