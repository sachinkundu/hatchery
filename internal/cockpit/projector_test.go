package cockpit

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestStripRoundClutter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "approved in N rounds", input: "Approved in 2 rounds", want: ""},
		{name: "uppercase N ROUNDS", input: "2 ROUNDS", want: ""},
		{name: "adv review fraction", input: "ADV. REVIEW 2/3", want: "ADV. REVIEW"},
		{name: "round prefix with revisions", input: "Round 1: 2 revisions", want: "2 revisions"},
		{name: "inline parenthesized round and fraction", input: "Reviewing design.md (Round 2 · 2/3)", want: "Reviewing design.md"},
		{name: "preserves repo and file paths", input: "Drafted openspec/changes/sac-345/design.md in sachinkundu/hatchery", want: "Drafted openspec/changes/sac-345/design.md in sachinkundu/hatchery"},
		{name: "strips cycle and attempt", input: "Fix attempt 2 · Cycle 1/3 · Checking tests", want: "Fix · Checking tests"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := StripRoundClutter(tc.input); got != tc.want {
				t.Errorf("StripRoundClutter(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestProjectRunDetail_DevFlowPhasesArtifactsAndCosts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-15*time.Minute - 42*time.Second)
	hb := now.Add(-2 * time.Second)
	exitZero := 0

	run := RawRun{
		RunID:     "run-sac-345",
		Env:       "prod",
		Workflow:  workflowDevFlow,
		Status:    statusRunning,
		CreatedAt: started,
		StartedAt: &started,
		Input: map[string]any{
			"issue_id": "SAC-345",
			"title":    "Per-project Firecracker rootfs overlay & image cache",
			"repo":     "sachinkundu/hatchery",
		},
		Metadata: map[string]any{
			"issue_url": "https://linear.app/sachinkundu/issue/SAC-345",
		},
		Tasks: []RawTaskRun{
			{
				TaskID:    "t-intake",
				TaskName:  "intake",
				Status:    statusCompleted,
				CreatedAt: started,
				Output: map[string]any{
					"issue_id":   "SAC-345",
					"issue_url":  "https://linear.app/sachinkundu/issue/SAC-345",
					"change_dir": "openspec/changes/sac-345",
				},
			},
			{
				TaskID:    "t-prop",
				TaskName:  "propose-and-review",
				Status:    statusCompleted,
				CreatedAt: started.Add(time.Minute),
				Output: map[string]any{
					"proposal_pr_number": 41,
					"proposal_pr_url":    "https://forgejo.example.com/sachinkundu/hatchery/pulls/41",
					"steps": []any{
						map[string]any{
							"id":               "prop-1",
							"title":            "Drafted proposal.md (Approved in 2 rounds)",
							"state":            "done",
							"duration_seconds": 180.0,
							"path":             "openspec/changes/sac-345/proposal.md",
							"model":            "ultra/gemini-4-carbon-high",
							"cost_usd":         0.10,
							"total_tokens":     42000,
						},
					},
				},
			},
			{
				TaskID:    "t-sync",
				TaskName:  "design-sync-base",
				Status:    statusCompleted,
				CreatedAt: started.Add(4 * time.Minute),
			},
			{
				TaskID:    "t-design",
				TaskName:  "design-and-review",
				Status:    statusRunning,
				CreatedAt: started.Add(5 * time.Minute),
				Output: map[string]any{
					"steps": []any{
						map[string]any{
							"id":               "des-1",
							"title":            "Drafted design.md",
							"state":            "done",
							"duration_seconds": 252.0,
							"path":             "openspec/changes/sac-345/design.md",
							"model":            "ultra/gemini-4-carbon-high",
							"cost_usd":         0.12,
							"total_tokens":     50000,
						},
						map[string]any{
							"id":               "des-2",
							"title":            "Adversary Feedback · Round 1 (2/3)",
							"state":            "done",
							"duration_seconds": 75.0,
							"model":            "melious/glm-5.3",
							"cost_usd":         0.05,
							"total_tokens":     20000,
							"findings": []any{
								map[string]any{
									"severity": "high",
									"path":     "internal/rootfs/overlay.go",
									"line":     44,
									"message":  "Rollback behaviour unspecified if ext4 swap fails.",
								},
							},
						},
						map[string]any{
							"id":               "des-3",
							"title":            "Revised design.md",
							"state":            "active",
							"duration_seconds": 90.0,
							"lines_added":      92,
							"lines_deleted":    18,
							"model":            "ultra/gemini-4-carbon-high",
							"cost_usd":         0.11,
							"total_tokens":     30000,
						},
					},
				},
			},
		},
		LiveActivity: []ActivityEntry{
			{
				Timestamp: hb,
				Kind:      "VERIFY",
				Summary:   "openspec validate sac-345 --strict (Round 2)",
				Command:   "openspec validate sac-345 --strict",
				ExitCode:  &exitZero,
			},
		},
		LatestCursor:    "42",
		LastHeartbeatAt: &hb,
	}

	detail := ProjectRunDetail(run, "prod", ProjectMeta{Name: "hatchery", Repo: "sachinkundu/hatchery"}, now)

	// Verify 5 unnumbered dev-flow phases with plumbing tasks hidden.
	wantPhaseKeys := []string{"proposal", "design", "specs", "build", "final_pr"}
	wantPhaseLabels := []string{"PROPOSAL", "DESIGN", "SPECS", "BUILD", "FINAL PR"}
	if len(detail.Phases) != len(wantPhaseKeys) {
		t.Fatalf("len(Phases) = %d, want %d", len(detail.Phases), len(wantPhaseKeys))
	}
	for i, p := range detail.Phases {
		if p.Key != wantPhaseKeys[i] || p.Label != wantPhaseLabels[i] {
			t.Errorf("phase[%d] = (%q, %q), want (%q, %q)", i, p.Key, p.Label, wantPhaseKeys[i], wantPhaseLabels[i])
		}
		for _, step := range p.Steps {
			if strings.Contains(step.ID, "intake") || strings.Contains(step.ID, "sync") {
				t.Errorf("plumbing step %q leaked into phase %s", step.ID, p.Key)
			}
		}
	}

	if detail.ActivePhase != "design" {
		t.Errorf("ActivePhase = %q, want design", detail.ActivePhase)
	}
	if detail.Phases[0].Status != stateDone || detail.Phases[1].Status != stateActive || detail.Phases[2].Status != statePending {
		t.Errorf("unexpected phase statuses: proposal=%s design=%s specs=%s", detail.Phases[0].Status, detail.Phases[1].Status, detail.Phases[2].Status)
	}

	// Verify overview cost and token aggregation + per-step details.
	if detail.TotalCostUSD != 0.38 {
		t.Errorf("TotalCostUSD = %v, want 0.38", detail.TotalCostUSD)
	}
	if detail.TotalTokens != 142000 || detail.TotalTokensLabel != "142K TOK" {
		t.Errorf("tokens = (%d, %q), want (142000, 142K TOK)", detail.TotalTokens, detail.TotalTokensLabel)
	}
	if detail.HeartbeatState != hbLive {
		t.Errorf("HeartbeatState = %q, want %q", detail.HeartbeatState, hbLive)
	}

	// Verify round-count clutter stripped from step titles and activity.
	if strings.Contains(strings.ToLower(detail.Phases[0].Steps[0].Title), "round") {
		t.Errorf("round clutter leaked in proposal title: %q", detail.Phases[0].Steps[0].Title)
	}
	if strings.Contains(detail.Phases[1].Steps[1].Title, "2/3") || strings.Contains(strings.ToLower(detail.Phases[1].Steps[1].Title), "round") {
		t.Errorf("round clutter leaked in adversary step title: %q", detail.Phases[1].Steps[1].Title)
	}
	if len(detail.Phases[1].Steps[1].Findings) != 1 || detail.Phases[1].Steps[1].Findings[0].Line != 44 {
		t.Errorf("unexpected findings: %+v", detail.Phases[1].Steps[1].Findings)
	}
	if detail.Phases[1].Steps[2].LinesAdded != 92 || detail.Phases[1].Steps[2].LinesDeleted != 18 {
		t.Errorf("unexpected diff counts: +%d -%d", detail.Phases[1].Steps[2].LinesAdded, detail.Phases[1].Steps[2].LinesDeleted)
	}
	if strings.Contains(strings.ToLower(detail.LiveActivity[0].Summary), "round") {
		t.Errorf("round clutter leaked in activity summary: %q", detail.LiveActivity[0].Summary)
	}

	// Verify 4 product-surface artifact chips.
	if len(detail.Artifacts) != 4 {
		t.Fatalf("len(Artifacts) = %d, want 4", len(detail.Artifacts))
	}
	wantArt := []ArtifactMicro{
		{Kind: "linear", Label: "Linear", URL: "https://linear.app/sachinkundu/issue/SAC-345", Available: true},
		{Kind: "proposal", Label: "Proposal #41", URL: "https://forgejo.example.com/sachinkundu/hatchery/pulls/41", Available: true},
		{Kind: "design", Label: "Design —", Available: false},
		{Kind: "code", Label: "Code —", Available: false},
	}
	for i, w := range wantArt {
		if detail.Artifacts[i] != w {
			t.Errorf("artifact[%d] = %+v, want %+v", i, detail.Artifacts[i], w)
		}
	}
}

func TestProjectRunDetail_BugExploratoryAndCompoundPhases(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-10 * time.Minute)
	finished := now.Add(-2 * time.Minute)

	tests := []struct {
		name           string
		run            RawRun
		wantPhaseKeys  []string
		wantPhaseLabel []string
		wantActive     string
	}{
		{
			name: "bug-flow maps to 4 phases hiding intake and conclude",
			run: RawRun{
				RunID:      "bug-1",
				Workflow:   workflowBugFlow,
				Status:     statusCompleted,
				CreatedAt:  started,
				StartedAt:  &started,
				FinishedAt: &finished,
				Output: map[string]any{
					"issue_id":    "SAC-341",
					"repo":        "sachinkundu/hatchery-test",
					"pr_number":   29,
					"pr_url":      "https://forgejo.example.com/sachinkundu/hatchery-test/pulls/29",
					"auto_merged": true,
					"final_state": "Testing",
				},
				Tasks: []RawTaskRun{
					{TaskID: "b0", TaskName: "intake", Status: statusCompleted, CreatedAt: started},
					{TaskID: "b1", TaskName: "reproduce", Status: statusCompleted, CreatedAt: started.Add(time.Minute)},
					{TaskID: "b2", TaskName: "fix-bug", Status: statusCompleted, CreatedAt: started.Add(2 * time.Minute)},
					{TaskID: "b3", TaskName: "open-pr", Status: statusCompleted, CreatedAt: started.Add(3 * time.Minute)},
					{TaskID: "b4", TaskName: "code-review", Status: statusCompleted, CreatedAt: started.Add(4 * time.Minute)},
					{TaskID: "b5", TaskName: "ci-and-fix", Status: statusCompleted, CreatedAt: started.Add(5 * time.Minute)},
					{TaskID: "b6", TaskName: "merge-pr", Status: statusCompleted, CreatedAt: started.Add(6 * time.Minute)},
					{TaskID: "b7", TaskName: "conclude", Status: statusCompleted, CreatedAt: started.Add(7 * time.Minute)},
				},
			},
			wantPhaseKeys:  []string{"reproduce", "fix", "ci_merge", "testing"},
			wantPhaseLabel: []string{"REPRODUCE", "FIX", "CI & MERGE", "TESTING"},
			wantActive:     "testing",
		},
		{
			name: "exploratory-flow maps cleanly to EXPLORATORY QA",
			run: RawRun{
				RunID:     "exp-1",
				Workflow:  workflowExploratoryFlow,
				Status:    statusRunning,
				CreatedAt: started,
				Tasks: []RawTaskRun{
					{TaskID: "e1", TaskName: "verify-testing", Status: statusCompleted, CreatedAt: started},
					{TaskID: "e2", TaskName: "explore-and-file", Status: statusRunning, CreatedAt: started.Add(time.Minute)},
				},
			},
			wantPhaseKeys:  []string{"exploratory_qa"},
			wantPhaseLabel: []string{"EXPLORATORY QA"},
			wantActive:     "exploratory_qa",
		},
		{
			name: "compound-flow maps cleanly to COMPOUND",
			run: RawRun{
				RunID:     "cmp-1",
				Workflow:  workflowCompoundFlow,
				Status:    statusRunning,
				CreatedAt: started,
				Tasks: []RawTaskRun{
					{TaskID: "c1", TaskName: "mine-traces", Status: statusCompleted, CreatedAt: started},
					{TaskID: "c2", TaskName: "propose-compound", Status: statusRunning, CreatedAt: started.Add(time.Minute)},
				},
			},
			wantPhaseKeys:  []string{"compound"},
			wantPhaseLabel: []string{"COMPOUND"},
			wantActive:     "compound",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			detail := ProjectRunDetail(tc.run, "prod", ProjectMeta{}, now)
			if len(detail.Phases) != len(tc.wantPhaseKeys) {
				t.Fatalf("len(Phases) = %d, want %d", len(detail.Phases), len(tc.wantPhaseKeys))
			}
			for i, p := range detail.Phases {
				if p.Key != tc.wantPhaseKeys[i] || p.Label != tc.wantPhaseLabel[i] {
					t.Errorf("phase[%d] = (%q, %q), want (%q, %q)", i, p.Key, p.Label, tc.wantPhaseKeys[i], tc.wantPhaseLabel[i])
				}
			}
			if detail.ActivePhase != tc.wantActive {
				t.Errorf("ActivePhase = %q, want %q", detail.ActivePhase, tc.wantActive)
			}
		})
	}
}

func TestProjectFloor_ThreeSectionsAndZeroTelemetryURLs(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	t15m := now.Add(-15 * time.Minute)
	t24m := now.Add(-24 * time.Minute)
	t4m := now.Add(-4 * time.Minute)
	t1m := now.Add(-1 * time.Minute)
	t18m := now.Add(-18 * time.Minute)
	tsThinking := now.Add(-34 * time.Second)
	tsStalled := now.Add(-75 * time.Second)

	projects := []ProjectMeta{
		{Name: "hatchery", Repo: "sachinkundu/hatchery", Env: "prod", CodeRunner: "firecracker"},
		{Name: "polestr", Repo: "sachinkundu/polestr", Env: "prod", CodeRunner: "macos"},
		{Name: "hatchery-test", Repo: "sachinkundu/hatchery-test", Env: "prod", CodeRunner: "firecracker"},
		{Name: "hatchery-ios-test", Repo: "sachinkundu/hatchery-ios-test", Env: "prod", CodeRunner: "macos"},
	}

	runs := []RawRun{
		// NeedsYou 1: Design PR awaiting human approval
		{
			RunID:     "run-design-gate",
			Workflow:  workflowDevFlow,
			Status:    statusRunning,
			CreatedAt: t24m,
			Input: map[string]any{
				"issue_id": "SAC-342",
				"title":    "Implement OAuth refresh token rotation",
				"repo":     "sachinkundu/polestr",
			},
			Tasks: []RawTaskRun{
				{
					TaskID:   "d1",
					TaskName: "design-and-review",
					Status:   statusRunning,
					Output: map[string]any{
						"design_pr_number": 18,
						"design_pr_url":    "https://github.com/sachinkundu/polestr/pull/18",
						"pr_opened_at":     t24m.Format(time.RFC3339),
					},
				},
			},
		},
		// NeedsYou 2: Needs Human escalation (with poisoned Hatchet URL that MUST be stripped)
		{
			RunID:     "run-needs-human",
			Workflow:  workflowBugFlow,
			Status:    statusRunning,
			CreatedAt: t15m,
			Input: map[string]any{
				"issue_id": "SAC-339",
				"title":    "Crash on malformed JWT payload",
				"repo":     "sachinkundu/hatchery-ios-test",
			},
			Metadata: map[string]any{
				"needs_human":        true,
				"needs_human_reason": "OAuth Expired (Round 2)",
				"issue_url":          "https://homedesktop.tailde98db.ts.net:8450/workflow-runs/abc",
			},
			Tasks: []RawTaskRun{
				{TaskID: "f1", TaskName: "fix-bug", Status: statusRunning, CreatedAt: t15m},
			},
		},
		// Active Linux VM run (thinking heartbeat)
		{
			RunID:           "run-linux-active",
			Workflow:        workflowDevFlow,
			Status:          statusRunning,
			CreatedAt:       t15m,
			StartedAt:       &t15m,
			LastHeartbeatAt: &tsThinking,
			Input: map[string]any{
				"issue_id": "SAC-345",
				"title":    "Per-project Firecracker rootfs overlay",
				"repo":     "sachinkundu/hatchery",
			},
			Tasks: []RawTaskRun{
				{TaskID: "a1", TaskName: "propose-and-review", Status: statusCompleted, CreatedAt: t15m},
				{TaskID: "a2", TaskName: "design-and-review", Status: statusRunning, CreatedAt: t4m},
			},
		},
		// Queued Linux VM run #1
		{
			RunID:     "run-linux-q1",
			Workflow:  workflowDevFlow,
			Status:    statusQueued,
			CreatedAt: t4m,
			Input: map[string]any{
				"issue_id": "SAC-346",
				"title":    "Multi-currency VAT export CSV",
				"repo":     "sachinkundu/hatchery-test",
			},
		},
		// Queued Linux VM run #2 (exploratory QA verifying SAC-341)
		{
			RunID:     "run-linux-q2",
			Workflow:  workflowExploratoryFlow,
			Status:    statusQueued,
			CreatedAt: t1m,
			Input: map[string]any{
				"issue_id":           "SAC-348",
				"repo":               "sachinkundu/hatchery-test",
				"verifying_issue_id": "SAC-341",
			},
		},
		// Active macOS run (stalled heartbeat)
		{
			RunID:           "run-mac-active",
			Workflow:        workflowDevFlow,
			Status:          statusRunning,
			CreatedAt:       t15m,
			StartedAt:       &t15m,
			LastHeartbeatAt: &tsStalled,
			Input: map[string]any{
				"issue_id": "SAC-350",
				"title":    "SwiftUI spring transition tuning",
				"repo":     "sachinkundu/polestr",
			},
			Tasks: []RawTaskRun{
				{TaskID: "m1", TaskName: "apply-change", Status: statusRunning, CreatedAt: t4m},
			},
		},
		// Recently Moved: bug-flow auto-merged -> testing
		{
			RunID:      "run-recent-bug",
			Workflow:   workflowBugFlow,
			Status:     statusCompleted,
			CreatedAt:  t24m,
			StartedAt:  &t24m,
			FinishedAt: &t18m,
			Output: map[string]any{
				"issue_id":    "SAC-341",
				"title":       "Prevent duplicate webhook dispatch",
				"repo":        "sachinkundu/hatchery-test",
				"pr_number":   29,
				"auto_merged": true,
				"final_state": "Testing",
			},
		},
	}

	floor := ProjectFloor(runs, "prod", true, projects, FloorFilter{}, now)

	if floor.Env != "prod" || !floor.HasStaging {
		t.Fatalf("unexpected env/staging: env=%q hasStaging=%v", floor.Env, floor.HasStaging)
	}
	if floor.TotalProjects != 4 || len(floor.Projects) != 4 {
		t.Fatalf("projects count = %d/%d, want 4", floor.TotalProjects, len(floor.Projects))
	}

	// Verify NeedsYou cards.
	if len(floor.NeedsYou) != 2 {
		t.Fatalf("len(NeedsYou) = %d, want 2", len(floor.NeedsYou))
	}
	if floor.NeedsYou[0].IssueID != "SAC-342" || floor.NeedsYou[0].CTAKind != ctaKindPR || floor.NeedsYou[0].CTALabel != "Review PR #18" {
		t.Errorf("NeedsYou[0] = %+v", floor.NeedsYou[0])
	}
	if floor.NeedsYou[1].IssueID != "SAC-339" || floor.NeedsYou[1].CTAKind != ctaKindLinear || floor.NeedsYou[1].CTAURL != "" {
		t.Errorf("NeedsYou[1] = %+v (expected poisoned Hatchet URL stripped to empty)", floor.NeedsYou[1])
	}
	if strings.Contains(strings.ToLower(floor.NeedsYou[1].Badge), "round") {
		t.Errorf("round clutter leaked into NeedsYou badge: %q", floor.NeedsYou[1].Badge)
	}

	// Verify Slot occupancy.
	if !floor.Slots.LinuxVM.Busy || floor.Slots.LinuxVM.ActiveIssueID != "SAC-345" || floor.Slots.LinuxVM.QueueDepth != 2 {
		t.Errorf("LinuxVM slot = %+v", floor.Slots.LinuxVM)
	}
	if !floor.Slots.MacOSIOS.Busy || floor.Slots.MacOSIOS.ActiveIssueID != "SAC-350" || floor.Slots.MacOSIOS.QueueDepth != 0 {
		t.Errorf("MacOSIOS slot = %+v", floor.Slots.MacOSIOS)
	}

	// Verify ActiveQueued rows (2 active first, then 2 queued in FIFO order).
	if len(floor.ActiveQueued) != 4 {
		t.Fatalf("len(ActiveQueued) = %d, want 4", len(floor.ActiveQueued))
	}
	if floor.ActiveQueued[0].IssueID != "SAC-345" || floor.ActiveQueued[0].HeartbeatState != hbThinking {
		t.Errorf("ActiveQueued[0] = %+v", floor.ActiveQueued[0])
	}
	if floor.ActiveQueued[1].IssueID != "SAC-350" || floor.ActiveQueued[1].HeartbeatState != hbStalled {
		t.Errorf("ActiveQueued[1] = %+v", floor.ActiveQueued[1])
	}
	if floor.ActiveQueued[2].QueueBadge != "QUEUED #1 · BEHIND SAC-345" || floor.ActiveQueued[2].RowState != rowStateQueued {
		t.Errorf("ActiveQueued[2] = %+v", floor.ActiveQueued[2])
	}
	if floor.ActiveQueued[3].QueueBadge != "QUEUED #2 · VERIFYING SAC-341" || floor.ActiveQueued[3].RowState != rowStateQueued {
		t.Errorf("ActiveQueued[3] = %+v", floor.ActiveQueued[3])
	}

	// Verify InTesting and RecentlyMoved.
	if len(floor.InTesting) != 1 || floor.InTesting[0].RowState != rowStateTesting || floor.InTesting[0].CurrentStatus != "PR #29 auto-merged" {
		t.Errorf("InTesting = %+v", floor.InTesting)
	}
	if len(floor.RecentlyMoved) != 0 {
		t.Errorf("RecentlyMoved = %+v, want empty", floor.RecentlyMoved)
	}

	// Ensure serialized JSON contains zero Hatchet or Langfuse URLs and uses expected snake_case keys.
	rawJSON, err := json.Marshal(floor)
	if err != nil {
		t.Fatalf("json.Marshal(floor): %v", err)
	}
	encoded := strings.ToLower(string(rawJSON))
	for _, forbidden := range []string{"hatchet", "langfuse", ":8450", ":8094"} {
		if strings.Contains(encoded, forbidden) {
			t.Errorf("serialized FloorResponse contains forbidden telemetry substring %q", forbidden)
		}
	}
	for _, wantKey := range []string{`"active_and_queued"`, `"needs_you"`, `"failed"`, `"in_testing"`, `"recently_moved"`, `"linux_vm"`, `"macos_ios"`, `"total_projects"`} {
		if !strings.Contains(string(rawJSON), wantKey) {
			t.Errorf("serialized FloorResponse missing JSON key %s", wantKey)
		}
	}
}

func TestProjectRunDetail_BlocksTelemetryURLsAndSurfacesPlumbingFailure(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	run := RawRun{
		RunID:     "run-fail",
		Workflow:  workflowDevFlow,
		Status:    statusFailed,
		CreatedAt: now.Add(-5 * time.Minute),
		Output: map[string]any{
			"issue_id":        "SAC-999",
			"issue_url":       "http://127.0.0.1:8094/project/trace/123",
			"proposal_pr_url": "https://hatchet.internal/workflow-runs/123",
			"design_pr_url":   "https://langfuse.example.com/traces/abc",
			"pr_url":          "javascript:alert(1)",
		},
		Tasks: []RawTaskRun{
			{
				TaskID:       "t-intake",
				TaskName:     "setup-workspace",
				Status:       statusFailed,
				ErrorMessage: "clone failed (Attempt 2/3): remote auth rejected",
				CreatedAt:    now.Add(-5 * time.Minute),
			},
		},
	}

	detail := ProjectRunDetail(run, "staging", ProjectMeta{}, now)
	for _, art := range detail.Artifacts {
		if art.Available || art.URL != "" {
			t.Errorf("expected forbidden/non-http artifact URL to be rejected, got %+v", art)
		}
	}
	if detail.Phases[0].Status != stateFailed {
		t.Fatalf("expected plumbing failure to surface in first phase, got status %q", detail.Phases[0].Status)
	}
	foundFailure := false
	for _, s := range detail.Phases[0].Steps {
		if s.State == stateFailed && strings.Contains(s.FailureSummary, "remote auth rejected") && !strings.Contains(s.FailureSummary, "2/3") {
			foundFailure = true
		}
	}
	if !foundFailure {
		t.Errorf("expected sanitized failure summary in first phase steps, got %+v", detail.Phases[0].Steps)
	}
}

func TestFormatCompactTokens(t *testing.T) {
	t.Parallel()

	tests := []struct {
		tokens int
		want   string
	}{
		{tokens: 0, want: "0 TOK"},
		{tokens: -10, want: "0 TOK"},
		{tokens: 850, want: "850 TOK"},
		{tokens: 1500, want: "1.5K TOK"},
		{tokens: 2000, want: "2K TOK"},
		{tokens: 142000, want: "142K TOK"},
		{tokens: 1250000, want: "1.2M TOK"},
		{tokens: 2000000, want: "2M TOK"},
	}

	for _, tc := range tests {
		if got := formatCompactTokens(tc.tokens); got != tc.want {
			t.Errorf("formatCompactTokens(%d) = %q, want %q", tc.tokens, got, tc.want)
		}
	}
}

func TestProjectRunDetail_SynthesizedStepsGatesAndModels(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-20 * time.Minute)
	done1 := now.Add(-15 * time.Minute)
	done2 := now.Add(-10 * time.Minute)

	run := RawRun{
		RunID:     "run-synth",
		Workflow:  workflowDevFlow,
		Status:    statusRunning,
		CreatedAt: started,
		StartedAt: &started,
		Input: map[string]any{
			"issue_id": "SAC-801",
			"title":    "Synthesized ledger steps test",
			"repo":     "sachinkundu/hatchery",
			"models": map[string]any{
				"proposer":      "ultra/gemini-4-carbon-high",
				"code_reviewer": "melious/glm-5.3",
				"ci_fixer":      "ultra/gemini-4-neon-high",
			},
		},
		Tasks: []RawTaskRun{
			{
				TaskID:     "t-prop",
				TaskName:   "propose-and-review",
				Status:     statusCompleted,
				CreatedAt:  started,
				StartedAt:  &started,
				FinishedAt: &done1,
				Output: map[string]any{
					"proposal_pr_number": 7,
					"proposal_pr_url":    "https://forgejo.example.com/sachinkundu/hatchery/pulls/7",
					"cost_usd":           0.08,
					"input_tokens":       10000,
					"output_tokens":      2500,
				},
			},
			{
				TaskID:     "t-cr",
				TaskName:   "code-review",
				Status:     statusCompleted,
				CreatedAt:  done1,
				DurationMs: 45000,
				Output: map[string]any{
					"review_feedback": "Check error wrapping in handler (Round 2)",
					"cost_usd":        0.04,
					"tokens":          15000,
				},
			},
			{
				TaskID:     "t-ci",
				TaskName:   "ci-and-fix",
				Status:     statusCompleted,
				CreatedAt:  done2,
				DurationMs: 60000,
				Output: map[string]any{
					"ci_passed": true,
					"pr_number": 9,
					"pr_url":    "https://forgejo.example.com/sachinkundu/hatchery/pulls/9",
				},
			},
			{
				TaskID:    "t-pr",
				TaskName:  "pr-review",
				Status:    statusRunning,
				CreatedAt: done2.Add(time.Minute),
			},
		},
	}

	detail := ProjectRunDetail(run, "prod", ProjectMeta{}, now)
	if detail.ActivePhase != "final_pr" {
		t.Fatalf("ActivePhase = %q, want final_pr", detail.ActivePhase)
	}
	if detail.TotalCostUSD != 0.12 {
		t.Errorf("TotalCostUSD = %v, want 0.12", detail.TotalCostUSD)
	}
	if detail.TotalTokens != 27500 || detail.TotalTokensLabel != "28K TOK" {
		t.Errorf("tokens = (%d, %q), want (27500, 28K TOK)", detail.TotalTokens, detail.TotalTokensLabel)
	}
	propStep := detail.Phases[0].Steps[0]
	if propStep.Model != "ultra/gemini-4-carbon-high" || propStep.Path != "openspec/changes/sac-801/proposal.md" {
		t.Errorf("propStep = %+v", propStep)
	}
	buildSteps := detail.Phases[3].Steps
	if len(buildSteps) != 4 {
		t.Fatalf("len(buildSteps) = %d, want 4", len(buildSteps))
	}
	if buildSteps[2].Subtitle != "CI checks green" {
		t.Errorf("ci-and-fix subtitle = %q, want CI checks green", buildSteps[2].Subtitle)
	}
	if buildSteps[3].Model != "melious/glm-5.3" || len(buildSteps[3].Findings) != 1 || strings.Contains(buildSteps[3].Findings[0].Message, "Round") {
		t.Errorf("code-review step = %+v", buildSteps[3])
	}

	// Verify this run appears in NeedsYou as an Awaiting PR Approval gate.
	floor := ProjectFloor([]RawRun{run}, "prod", false, nil, FloorFilter{}, now)
	if len(floor.NeedsYou) != 1 || floor.NeedsYou[0].Badge != "Awaiting PR Approval" || floor.NeedsYou[0].CTALabel != "Review PR #9" {
		t.Errorf("NeedsYou = %+v", floor.NeedsYou)
	}
}

func TestProjectFloor_ProposalGateBugShortCircuitAndCompoundRecent(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	t10m := now.Add(-10 * time.Minute)
	t5m := now.Add(-5 * time.Minute)
	t2m := now.Add(-2 * time.Minute)

	runs := []RawRun{
		{
			RunID:     "run-prop-gate",
			Workflow:  workflowDevFlow,
			Status:    statusRunning,
			CreatedAt: t10m,
			Input: map[string]any{
				"issue_id": "SAC-810",
				"title":    "Proposal gate test",
				"repo":     "sachinkundu/hatchery",
			},
			Tasks: []RawTaskRun{
				{
					TaskID:   "p1",
					TaskName: "propose-and-review",
					Status:   statusRunning,
					Output: map[string]any{
						"proposal_pr_number": 55,
						"proposal_pr_url":    "https://forgejo.example.com/sachinkundu/hatchery/pulls/55",
					},
				},
			},
		},
		{
			RunID:      "run-bug-done",
			Workflow:   workflowBugFlow,
			Status:     statusCompleted,
			CreatedAt:  t10m,
			FinishedAt: &t2m,
			Output: map[string]any{
				"issue_id":        "SAC-811",
				"title":           "Already fixed bug",
				"repo":            "sachinkundu/hatchery-test",
				"short_circuited": true,
				"trace":           []string{"reproduce:already_fixed", "linear:Done"},
			},
		},
		{
			RunID:      "run-compound-done",
			Workflow:   workflowCompoundFlow,
			Status:     statusCompleted,
			CreatedAt:  t10m,
			FinishedAt: &now,
			Output: map[string]any{
				"targets": []any{
					map[string]any{
						"project":   "hatchery",
						"repo":      "sachinkundu/hatchery",
						"pr_number": 77,
						"pr_url":    "https://forgejo.example.com/sachinkundu/hatchery/pulls/77",
					},
				},
			},
		},
		{
			RunID:        "run-failed-recent",
			Workflow:     workflowDevFlow,
			Status:       statusFailed,
			CreatedAt:    t10m,
			FinishedAt:   &t10m,
			ErrorMessage: "CI timed out (Round 3 · 3/3)",
			Input: map[string]any{
				"issue_id": "SAC-812",
				"title":    "Failed run test",
				"repo":     "sachinkundu/hatchery",
			},
		},
		{
			RunID:      "run-cancelled-recent",
			Workflow:   workflowDevFlow,
			Status:     statusCancelled,
			CreatedAt:  t10m,
			FinishedAt: &t5m,
			Input: map[string]any{
				"issue_id": "SAC-813",
				"title":    "Cancelled run test",
				"repo":     "sachinkundu/hatchery",
			},
		},
	}

	floor := ProjectFloor(runs, "prod", false, nil, FloorFilter{}, now)
	if len(floor.NeedsYou) != 1 || floor.NeedsYou[0].Badge != "Awaiting Proposal Approval" || floor.NeedsYou[0].CTALabel != "Review PR #55" {
		t.Errorf("NeedsYou = %+v", floor.NeedsYou)
	}
	if len(floor.Failed) != 1 {
		t.Fatalf("len(Failed) = %d, want 1", len(floor.Failed))
	}
	if floor.Failed[0].RunID != "run-failed-recent" || floor.Failed[0].RowState != rowStateFailed || floor.Failed[0].CurrentStatus != "CI timed out" {
		t.Errorf("Failed[0] = %+v", floor.Failed[0])
	}
	if len(floor.RecentlyMoved) != 3 {
		t.Fatalf("len(RecentlyMoved) = %d, want 3 (completed + cancelled only, never failed)", len(floor.RecentlyMoved))
	}
	if floor.RecentlyMoved[0].CurrentStatus != "Compound PR #77 opened" || floor.RecentlyMoved[0].RowState != rowStateDone {
		t.Errorf("RecentlyMoved[0] = %+v", floor.RecentlyMoved[0])
	}
	if floor.RecentlyMoved[1].RowState != rowStateDone || floor.RecentlyMoved[1].IssueID != "SAC-811" {
		t.Errorf("RecentlyMoved[1] = %+v", floor.RecentlyMoved[1])
	}
	if floor.RecentlyMoved[2].RowState != rowStateCancelled || floor.RecentlyMoved[2].IssueID != "SAC-813" || floor.RecentlyMoved[2].CurrentStatus != "Cancelled" {
		t.Errorf("RecentlyMoved[2] = %+v", floor.RecentlyMoved[2])
	}
}

func TestProjectFloor_SuppressesSupersededFailedRuns(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC)
	t40m := now.Add(-40 * time.Minute)
	t30m := now.Add(-30 * time.Minute)
	t20m := now.Add(-20 * time.Minute)
	t10m := now.Add(-10 * time.Minute)
	t5m := now.Add(-5 * time.Minute)

	runs := []RawRun{
		// SAC-485: older failed bug-flow superseded by a newer completed bug-flow -> must NOT appear in Failed.
		{
			RunID:        "sac-485-old-fail",
			Workflow:     workflowBugFlow,
			Status:       statusFailed,
			ErrorMessage: "fix-bug cancelled",
			CreatedAt:    t40m,
			FinishedAt:   &t30m,
			Input:        map[string]any{"issue_id": "SAC-485", "repo": "sachin/polestr", "title": "Header sync bug"},
		},
		{
			RunID:      "sac-485-new-ok",
			Workflow:   workflowBugFlow,
			Status:     statusCompleted,
			CreatedAt:  t20m,
			FinishedAt: &t10m,
			Input:      map[string]any{"issue_id": "SAC-485", "repo": "sachin/polestr", "title": "Header sync bug"},
			Output:     map[string]any{"final_state": "Testing", "pr_number": 26},
		},
		// SAC-351: older failed dev-flow superseded by a newer running retry -> must NOT appear in Failed.
		{
			RunID:        "sac-351-old-fail",
			Workflow:     workflowDevFlow,
			Status:       statusFailed,
			ErrorMessage: "non-determinism",
			CreatedAt:    t30m,
			FinishedAt:   &t20m,
			Input:        map[string]any{"issue_id": "SAC-351", "repo": "sachin/polestr", "title": "Slice 2.3"},
		},
		{
			RunID:     "sac-351-active",
			Workflow:  workflowDevFlow,
			Status:    statusRunning,
			CreatedAt: t10m,
			Input:     map[string]any{"issue_id": "SAC-351", "repo": "sachin/polestr", "title": "Slice 2.3"},
			Tasks:     []RawTaskRun{{TaskID: "t1", TaskName: "specs-and-tasks", Status: statusRunning, CreatedAt: t10m}},
		},
		// SAC-352: two consecutive failures -> only the newer failure stays in Failed.
		{
			RunID:        "sac-352-fail-1",
			Workflow:     workflowDevFlow,
			Status:       statusFailed,
			ErrorMessage: "first failure",
			CreatedAt:    t40m,
			FinishedAt:   &t30m,
			Input:        map[string]any{"issue_id": "SAC-352", "repo": "sachin/polestr", "title": "Slice 2.4"},
		},
		{
			RunID:        "sac-352-fail-2",
			Workflow:     workflowDevFlow,
			Status:       statusFailed,
			ErrorMessage: "second failure",
			CreatedAt:    t20m,
			FinishedAt:   &t10m,
			Input:        map[string]any{"issue_id": "SAC-352", "repo": "sachin/polestr", "title": "Slice 2.4"},
		},
		// SAC-353: failure followed only by a cancelled run -> failure MUST remain visible!
		{
			RunID:        "sac-353-fail",
			Workflow:     workflowDevFlow,
			Status:       statusFailed,
			ErrorMessage: "still broken",
			CreatedAt:    t30m,
			FinishedAt:   &t20m,
			Input:        map[string]any{"issue_id": "SAC-353", "repo": "sachin/polestr", "title": "Slice 2.5"},
		},
		{
			RunID:      "sac-353-cancelled",
			Workflow:   workflowDevFlow,
			Status:     statusCancelled,
			CreatedAt:  t10m,
			FinishedAt: &t5m,
			Input:      map[string]any{"issue_id": "SAC-353", "repo": "sachin/polestr", "title": "Slice 2.5"},
		},
	}

	floor := ProjectFloor(runs, "prod", false, nil, FloorFilter{}, now)
	if len(floor.Failed) != 2 {
		t.Fatalf("len(Failed) = %d (%+v), want 2 (sac-352-fail-2 and sac-353-fail)", len(floor.Failed), floor.Failed)
	}
	if floor.Failed[0].RunID != "sac-352-fail-2" || floor.Failed[1].RunID != "sac-353-fail" {
		t.Fatalf("Failed = [%s, %s], want [sac-352-fail-2, sac-353-fail]", floor.Failed[0].RunID, floor.Failed[1].RunID)
	}
	if len(floor.ActiveQueued) != 1 || floor.ActiveQueued[0].RunID != "sac-351-active" {
		t.Fatalf("ActiveQueued = %+v, want sac-351-active", floor.ActiveQueued)
	}
	if len(floor.InTesting) != 1 || floor.InTesting[0].RunID != "sac-485-new-ok" {
		t.Fatalf("InTesting = %+v, want [sac-485-new-ok]", floor.InTesting)
	}
	if len(floor.RecentlyMoved) != 1 || floor.RecentlyMoved[0].RunID != "sac-353-cancelled" {
		t.Fatalf("RecentlyMoved = %+v, want [sac-353-cancelled]", floor.RecentlyMoved)
	}
}

func TestProjectRunDetail_RunStateSlotAndExploratoryFallback(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-5 * time.Minute)
	finished := now.Add(-1 * time.Minute)

	tests := []struct {
		name        string
		run         RawRun
		project     ProjectMeta
		wantState   string
		wantSlot    string
		wantIssueID string
	}{
		{
			name: "active linux run",
			run: RawRun{
				RunID:     "r-active",
				Workflow:  workflowDevFlow,
				Status:    statusRunning,
				CreatedAt: started,
				StartedAt: &started,
				Input:     map[string]any{"issue_id": "SAC-1", "repo": "hatchery"},
				Tasks:     []RawTaskRun{{TaskID: "t1", TaskName: "design-and-review", Status: statusRunning, CreatedAt: started}},
			},
			project:     ProjectMeta{Name: "hatchery", Repo: "hatchery", CodeRunner: "firecracker"},
			wantState:   rowStateActive,
			wantSlot:    SlotLinuxVM,
			wantIssueID: "SAC-1",
		},
		{
			name: "queued exploratory sweep uses QA SWEEP fallback",
			run: RawRun{
				RunID:     "r-queued-qa",
				Workflow:  workflowExploratoryFlow,
				Status:    statusQueued,
				CreatedAt: started,
				Input:     map[string]any{"repo": "hatchery-test", "code_runner": "firecracker"},
				Tasks:     []RawTaskRun{{TaskID: "t1", TaskName: "verify-testing", Status: statusQueued, CreatedAt: started}},
			},
			wantState:   rowStateQueued,
			wantSlot:    SlotLinuxVM,
			wantIssueID: "QA SWEEP",
		},
		{
			name: "needs_you PR approval gate on macos",
			run: RawRun{
				RunID:     "r-needs-pr",
				Workflow:  workflowDevFlow,
				Status:    statusRunning,
				CreatedAt: started,
				Input:     map[string]any{"issue_id": "SAC-2", "repo": "polestr", "code_runner": "macos"},
				Metadata:  map[string]any{"awaiting_approval": "design", "design_pr_number": 18},
				Tasks:     []RawTaskRun{{TaskID: "t1", TaskName: "design-and-review", Status: statusRunning, CreatedAt: started}},
			},
			wantState:   "needs_you",
			wantSlot:    SlotMacOSIOS,
			wantIssueID: "SAC-2",
		},
		{
			name: "needs_you human escalation",
			run: RawRun{
				RunID:     "r-needs-human",
				Workflow:  workflowBugFlow,
				Status:    statusRunning,
				CreatedAt: started,
				Input:     map[string]any{"issue_id": "SAC-3", "repo": "polestr", "code_runner": "macos"},
				Metadata:  map[string]any{"needs_human": true},
			},
			wantState:   "needs_you",
			wantSlot:    SlotMacOSIOS,
			wantIssueID: "SAC-3",
		},
		{
			name: "completed bug-flow in testing",
			run: RawRun{
				RunID:      "r-testing",
				Workflow:   workflowBugFlow,
				Status:     statusCompleted,
				CreatedAt:  started,
				FinishedAt: &finished,
				Input:      map[string]any{"issue_id": "SAC-4", "repo": "hatchery-test"},
				Output:     map[string]any{"auto_merged": true, "final_state": "Testing"},
			},
			wantState:   rowStateTesting,
			wantSlot:    SlotLinuxVM,
			wantIssueID: "SAC-4",
		},
		{
			name: "completed dev-flow done",
			run: RawRun{
				RunID:      "r-done",
				Workflow:   workflowDevFlow,
				Status:     statusCompleted,
				CreatedAt:  started,
				FinishedAt: &finished,
				Input:      map[string]any{"issue_id": "SAC-5", "repo": "hatchery"},
			},
			wantState:   rowStateDone,
			wantSlot:    SlotLinuxVM,
			wantIssueID: "SAC-5",
		},
		{
			name: "failed run",
			run: RawRun{
				RunID:      "r-failed",
				Workflow:   workflowDevFlow,
				Status:     statusFailed,
				CreatedAt:  started,
				FinishedAt: &finished,
				Input:      map[string]any{"issue_id": "SAC-6", "repo": "hatchery"},
			},
			wantState:   rowStateFailed,
			wantSlot:    SlotLinuxVM,
			wantIssueID: "SAC-6",
		},
		{
			name: "cancelled run",
			run: RawRun{
				RunID:      "r-cancelled",
				Workflow:   workflowDevFlow,
				Status:     statusCancelled,
				CreatedAt:  started,
				FinishedAt: &finished,
				Input:      map[string]any{"issue_id": "SAC-7", "repo": "hatchery"},
			},
			wantState:   rowStateCancelled,
			wantSlot:    SlotLinuxVM,
			wantIssueID: "SAC-7",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			detail := ProjectRunDetail(tc.run, EnvProd, tc.project, now)
			if detail.RunState != tc.wantState {
				t.Errorf("RunState = %q, want %q", detail.RunState, tc.wantState)
			}
			if detail.Slot != tc.wantSlot {
				t.Errorf("Slot = %q, want %q", detail.Slot, tc.wantSlot)
			}
			if detail.IssueID != tc.wantIssueID {
				t.Errorf("IssueID = %q, want %q", detail.IssueID, tc.wantIssueID)
			}
		})
	}
}

func TestProjectFloor_MultiSlotLinuxPoolProdVsStaging(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	projects := []ProjectMeta{
		{Name: "hatchery-test", Repo: "sachinkundu/hatchery-test", Env: "prod", CodeRunner: "firecracker"},
	}

	makeExecRun := func(id, issue string, offset time.Duration) RawRun {
		ts := now.Add(-offset)
		return RawRun{
			RunID:     id,
			Workflow:  workflowDevFlow,
			Status:    statusRunning,
			CreatedAt: ts,
			StartedAt: &ts,
			Input:     map[string]any{"issue_id": issue, "repo": "sachinkundu/hatchery-test", "title": "Slice " + issue},
			Tasks:     []RawTaskRun{{TaskID: id + "-t", TaskName: "apply-change", Status: statusRunning, CreatedAt: ts, StartedAt: &ts}},
		}
	}

	runs := []RawRun{
		makeExecRun("run-1", "SAC-501", 6*time.Minute),
		makeExecRun("run-2", "SAC-502", 5*time.Minute),
		makeExecRun("run-3", "SAC-503", 4*time.Minute),
		{
			RunID:     "run-4",
			Workflow:  workflowDevFlow,
			Status:    statusQueued,
			CreatedAt: now.Add(-1 * time.Minute),
			Input:     map[string]any{"issue_id": "SAC-504", "repo": "sachinkundu/hatchery-test", "title": "Slice SAC-504"},
		},
	}

	prodFloor := ProjectFloor(runs, "prod", true, projects, FloorFilter{}, now)
	if prodFloor.Slots.LinuxVM.Capacity != 3 || prodFloor.Slots.LinuxVM.ActiveCount != 3 || prodFloor.Slots.LinuxVM.QueueDepth != 1 {
		t.Fatalf("prod LinuxVM = %+v", prodFloor.Slots.LinuxVM)
	}
	if len(prodFloor.ActiveQueued) != 4 {
		t.Fatalf("prod ActiveQueued len = %d, want 4", len(prodFloor.ActiveQueued))
	}
	for i := range 3 {
		if prodFloor.ActiveQueued[i].RowState != rowStateActive {
			t.Errorf("prod ActiveQueued[%d] = %+v, want active", i, prodFloor.ActiveQueued[i])
		}
	}
	if prodFloor.ActiveQueued[3].RowState != rowStateQueued ||
		prodFloor.ActiveQueued[3].QueueBadge != "QUEUED #1 · BEHIND SAC-501 +2" ||
		prodFloor.ActiveQueued[3].CurrentStatus != "Queued #1 · Behind SAC-501 +2" {
		t.Errorf("prod ActiveQueued[3] = %+v", prodFloor.ActiveQueued[3])
	}

	// Staging projects the same runs under staging <= 1 capacity.
	stgFloor := ProjectFloor(runs, "staging", true, projects, FloorFilter{}, now)
	if stgFloor.Slots.LinuxVM.Capacity != 1 || stgFloor.Slots.LinuxVM.ActiveCount != 1 || stgFloor.Slots.LinuxVM.QueueDepth != 3 {
		t.Fatalf("staging LinuxVM = %+v", stgFloor.Slots.LinuxVM)
	}
	if stgFloor.ActiveQueued[0].RowState != rowStateActive || stgFloor.ActiveQueued[1].RowState != rowStateQueued {
		t.Errorf("staging ActiveQueued = %+v", stgFloor.ActiveQueued)
	}
}

func TestFoldStreamEnvelopesIntoRun_InFlightProposalGateSlotAndElapsed(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 14, 4, 0, 0, time.UTC)
	started := time.Date(2026, 12, 12, 13, 44, 51, 0, time.UTC)
	intakeFinished := started.Add(8 * time.Second)
	waitingAt := time.Date(2026, 12, 12, 13, 58, 17, 0, time.UTC)

	projects := []ProjectMeta{
		{
			Name:        "polestr",
			Repo:        "sachin/polestr",
			Env:         "prod",
			CodeRunner:  "macos",
			GitProvider: "forgejo",
			GitRemote:   "https://token@homedesktop.tailde98db.ts.net:8460/sachin/polestr.git",
		},
	}

	// Mirrors SAC-349: Hatchet sets run.FinishedAt to completed intake's finishedAt even while
	// run.Status == RUNNING and propose-and-review is RUNNING (durably waiting on waitForgePREvent)
	// with Output == nil.
	makeBaseRun := func() RawRun {
		return RawRun{
			RunID:      "0b720e10-4d97-430a-b7e7-9b3aa5fbbb4e",
			Workflow:   workflowDevFlow,
			Status:     statusRunning,
			CreatedAt:  started,
			StartedAt:  &started,
			FinishedAt: &intakeFinished,
			Input: map[string]any{
				"issue_id": "SAC-349",
				"title":    "Slice 2.1: Bundled POSA 2026 Move Catalog",
				"repo":     "sachin/polestr",
			},
			Tasks: []RawTaskRun{
				{
					TaskID:     "t-intake",
					TaskName:   "intake",
					Status:     statusCompleted,
					CreatedAt:  started,
					StartedAt:  &started,
					FinishedAt: &intakeFinished,
					Output: map[string]any{
						"issue_id":     "SAC-349",
						"issue_url":    "https://linear.app/sachinkundu/issue/SAC-349",
						"repo":         "sachin/polestr",
						"code_runner":  "macos",
						"git_provider": "forgejo",
						"git_remote":   "https://token@homedesktop.tailde98db.ts.net:8460/sachin/polestr.git",
					},
				},
				{
					TaskID:    "t-prop",
					TaskName:  "propose-and-review",
					Status:    statusRunning,
					CreatedAt: intakeFinished,
					StartedAt: &intakeFinished,
				},
			},
		}
	}

	t.Run("active planning on macos project occupies linux_vm and reports true elapsed time", func(t *testing.T) {
		t.Parallel()
		run := makeBaseRun()
		floor := ProjectFloor([]RawRun{run}, "prod", true, projects, FloorFilter{}, now)
		if floor.Slots.MacOSIOS.Busy {
			t.Fatalf("expected MacOSIOS slot idle during Linux planning, got %+v", floor.Slots.MacOSIOS)
		}
		if !floor.Slots.LinuxVM.Busy || floor.Slots.LinuxVM.ActiveIssueID != "SAC-349" {
			t.Fatalf("expected LinuxVM slot busy with SAC-349 during planning, got %+v", floor.Slots.LinuxVM)
		}
		if len(floor.ActiveQueued) != 1 || floor.ActiveQueued[0].ElapsedSeconds < 1100 {
			t.Fatalf("expected true elapsed >1100s (not frozen at intake 8s), got %+v", floor.ActiveQueued)
		}
	})

	t.Run("legacy waiting phase_transition without PR fields routes to NeedsYou with stripped-cred fallback pulls URL", func(t *testing.T) {
		t.Parallel()
		run := makeBaseRun()
		FoldStreamEnvelopesIntoRun(&run, []StreamEnvelope{
			{
				Type:      EventPhaseTransition,
				IssueID:   "SAC-349",
				Phase:     "proposal",
				Timestamp: waitingAt,
				PhaseTransition: &PhaseTransitionPayload{
					Phase:  "proposal",
					State:  "waiting",
					Status: "Awaiting Proposal Approval",
					Task:   "proposal-and-review",
				},
			},
		})

		floor := ProjectFloor([]RawRun{run}, "prod", true, projects, FloorFilter{}, now)
		if len(floor.ActiveQueued) != 0 || floor.Slots.MacOSIOS.Busy || floor.Slots.LinuxVM.Busy {
			t.Fatalf("expected zero active rows and zero busy slots while awaiting approval, got rows=%+v slots=%+v", floor.ActiveQueued, floor.Slots)
		}
		if len(floor.NeedsYou) != 1 {
			t.Fatalf("len(NeedsYou) = %d, want 1", len(floor.NeedsYou))
		}
		card := floor.NeedsYou[0]
		if card.Badge != "Awaiting Proposal Approval" || card.CTAURL != "https://homedesktop.tailde98db.ts.net:8460/sachin/polestr/pulls" {
			t.Fatalf("unexpected legacy NeedsYou card: %+v", card)
		}

		detail := ProjectRunDetail(run, "prod", projects[0], now)
		if detail.RunState != "needs_you" || detail.HeartbeatState != hbIdle || detail.ElapsedSeconds < 1100 {
			t.Fatalf("unexpected RunDetail state/hb/elapsed: state=%q hb=%q elapsed=%.1f", detail.RunState, detail.HeartbeatState, detail.ElapsedSeconds)
		}
		if len(detail.Artifacts) < 2 || !detail.Artifacts[1].Available || detail.Artifacts[1].URL != "https://homedesktop.tailde98db.ts.net:8460/sachin/polestr/pulls" {
			t.Fatalf("expected Proposal fallback pulls link in Artifacts, got %+v", detail.Artifacts)
		}
	})

	t.Run("enriched waiting, feedback running, Needs Human, and done lifecycle", func(t *testing.T) {
		t.Parallel()
		run := makeBaseRun()
		prURL := "https://homedesktop.tailde98db.ts.net:8460/sachin/polestr/pulls/17"

		// 1. Enriched Proposal PR gate.
		FoldStreamEnvelopesIntoRun(&run, []StreamEnvelope{
			{
				Type:      EventPhaseTransition,
				Phase:     "proposal",
				Timestamp: waitingAt,
				PhaseTransition: &PhaseTransitionPayload{
					Phase:    "proposal",
					State:    "waiting",
					Status:   "Awaiting Proposal Approval",
					Task:     "propose-and-review",
					PRNumber: 17,
					PRURL:    prURL,
				},
			},
		})
		floor := ProjectFloor([]RawRun{run}, "prod", true, projects, FloorFilter{}, now)
		if len(floor.NeedsYou) != 1 || floor.NeedsYou[0].CTALabel != "Review PR #17" || floor.NeedsYou[0].CTAURL != prURL {
			t.Fatalf("enriched NeedsYou = %+v", floor.NeedsYou)
		}
		detail := ProjectRunDetail(run, "prod", projects[0], now)
		if detail.Artifacts[1].Label != "Proposal #17" || detail.Artifacts[1].URL != prURL {
			t.Fatalf("enriched Proposal artifact = %+v", detail.Artifacts[1])
		}

		// 2. Feedback round transitions back to running on linux_vm while preserving Proposal #17 link.
		FoldStreamEnvelopesIntoRun(&run, []StreamEnvelope{
			{
				Type:      EventPhaseTransition,
				Phase:     "proposal",
				Timestamp: now.Add(-5 * time.Second),
				PhaseTransition: &PhaseTransitionPayload{
					Phase:  "proposal",
					State:  "running",
					Status: "Revising proposal.md",
					Task:   "propose-and-review",
				},
			},
		})
		floor = ProjectFloor([]RawRun{run}, "prod", true, projects, FloorFilter{}, now)
		if len(floor.NeedsYou) != 0 || len(floor.ActiveQueued) != 1 || floor.ActiveQueued[0].CurrentStatus != "Revising proposal.md" {
			t.Fatalf("feedback running floor = needs:%+v active:%+v", floor.NeedsYou, floor.ActiveQueued)
		}

		// 3. Mid-task Needs Human escalation (e.g., Mobbin OAuth expired).
		FoldStreamEnvelopesIntoRun(&run, []StreamEnvelope{
			{
				Type:      EventPhaseTransition,
				Phase:     "proposal",
				Timestamp: now.Add(-3 * time.Second),
				PhaseTransition: &PhaseTransitionPayload{
					Phase:            "proposal",
					State:            "waiting",
					Status:           "Needs Human",
					NeedsHuman:       true,
					NeedsHumanReason: "Mobbin OAuth Expired",
				},
			},
		})
		floor = ProjectFloor([]RawRun{run}, "prod", true, projects, FloorFilter{}, now)
		if len(floor.NeedsYou) != 1 || floor.NeedsYou[0].Badge != "Needs Human · Mobbin OAuth Expired" || floor.NeedsYou[0].CTAKind != ctaKindLinear {
			t.Fatalf("NeedsHuman floor = %+v", floor.NeedsYou)
		}

		// 4. Design and Code PR gates + GitLab fallback URL + terminal no-op guard.
		FoldStreamEnvelopesIntoRun(&run, []StreamEnvelope{
			{
				Type:      EventPhaseTransition,
				Phase:     "design",
				Timestamp: now.Add(-2 * time.Second),
				PhaseTransition: &PhaseTransitionPayload{
					Phase:    "design",
					State:    "waiting",
					Status:   "Awaiting Design Approval",
					PRNumber: 18,
					PRURL:    "https://homedesktop.tailde98db.ts.net:8460/sachin/polestr/pulls/18",
				},
			},
			{
				Type:      EventPhaseTransition,
				Phase:     "design",
				Timestamp: now.Add(-time.Second),
				PhaseTransition: &PhaseTransitionPayload{
					Phase:  "design",
					State:  "done",
					Status: "Design approved",
				},
			},
			{
				Type:      EventPhaseTransition,
				Phase:     "final_pr",
				Timestamp: now,
				PhaseTransition: &PhaseTransitionPayload{
					Phase:    "final_pr",
					State:    "waiting",
					Status:   "Awaiting PR Approval",
					PRNumber: 19,
					PRURL:    "https://homedesktop.tailde98db.ts.net:8460/sachin/polestr/pulls/19",
				},
			},
		})
		detail = ProjectRunDetail(run, "prod", projects[0], now)
		if detail.Artifacts[2].Label != "Design #18" || detail.Artifacts[3].Label != "Code #19" || detail.RunState != "needs_you" {
			t.Fatalf("multi-gate artifacts = %+v state=%q", detail.Artifacts, detail.RunState)
		}

		glURL := deriveRepoPullsURL(runContext{gitProvider: "gitlab", gitRemote: "https://gitlab.example.com/team/app.git", repo: "team/app"})
		if glURL != "https://gitlab.example.com/team/app/-/merge_requests" {
			t.Errorf("gitlab pulls URL = %q", glURL)
		}
		if got := deriveRepoPullsURL(runContext{gitRemote: "git@github.com:team/app.git"}); got != "" {
			t.Errorf("expected SSH remote to return empty URL, got %q", got)
		}

		termRun := RawRun{RunID: "done-1", Status: statusCompleted}
		FoldStreamEnvelopesIntoRun(&termRun, []StreamEnvelope{{Type: EventPhaseTransition, PhaseTransition: &PhaseTransitionPayload{Phase: "proposal", State: "waiting"}}})
		if len(termRun.Metadata) != 0 {
			t.Errorf("expected terminal run metadata untouched, got %+v", termRun.Metadata)
		}
	})
}

func TestProjectFloor_FiltersInternalPlumbingWorkflows(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	started := now.Add(-5 * time.Minute)
	finished := now.Add(-1 * time.Minute)

	projects := []ProjectMeta{
		{Name: "polestr", Repo: "sachin/polestr", Env: "prod", CodeRunner: "macos"},
	}

	runs := []RawRun{
		{
			RunID:     "dev-sac-349",
			Workflow:  workflowDevFlow,
			Status:    statusRunning,
			CreatedAt: started,
			StartedAt: &started,
			Input: map[string]any{
				"issue_id": "SAC-349",
				"title":    "POSA 2026 Move Catalog",
				"repo":     "sachin/polestr",
			},
			Tasks: []RawTaskRun{
				{TaskID: "t1", TaskName: "apply-change", Status: statusRunning, CreatedAt: started, StartedAt: &started},
			},
		},
		{
			RunID:       "ios-job-running",
			Workflow:    "ios-sandbox-job",
			DisplayName: "ios-sandbox-job-1797090785367",
			Status:      statusRunning,
			CreatedAt:   started.Add(time.Second),
			StartedAt:   &started,
			Input: map[string]any{
				"repo": "sachin/polestr",
			},
		},
		{
			RunID:       "ios-job-done",
			Workflow:    "ios-sandbox-job",
			DisplayName: "ios-sandbox-job-1797090776303",
			Status:      statusCompleted,
			CreatedAt:   started,
			FinishedAt:  &finished,
		},
		{
			RunID:       "ios-log-done",
			Workflow:    "ios-read-log",
			DisplayName: "ios-read-log-1797094228446",
			Status:      statusCompleted,
			CreatedAt:   started,
			FinishedAt:  &finished,
		},
		{
			RunID:       "sandbox-done",
			Workflow:    "sandbox-job",
			DisplayName: "sandbox-job-123",
			Status:      statusCompleted,
			CreatedAt:   started,
			FinishedAt:  &finished,
		},
		{
			RunID:       "reconcile-done",
			Workflow:    "epic-reconcile",
			DisplayName: "reconcile-1797095025290",
			Status:      statusCompleted,
			CreatedAt:   started,
			FinishedAt:  &finished,
		},
		{
			RunID:       "unnamed-reconcile",
			Workflow:    "",
			DisplayName: "reconcile-1797095099999",
			Status:      statusCompleted,
			CreatedAt:   started,
			FinishedAt:  &finished,
		},
		{
			RunID:       "epic-launch-done",
			Workflow:    "epic-launch",
			DisplayName: "epic-launch-1",
			Status:      statusCompleted,
			CreatedAt:   started,
			FinishedAt:  &finished,
			Input: map[string]any{
				"issue_id": "SAC-331",
				"title":    "[Epic] Slice 2: Visual POSA Move Library",
				"repo":     "sachin/polestr",
			},
		},
	}

	floor := ProjectFloor(runs, "prod", true, projects, FloorFilter{}, now)

	if len(floor.ActiveQueued) != 1 || floor.ActiveQueued[0].RunID != "dev-sac-349" {
		t.Fatalf("ActiveQueued = %+v, want only dev-sac-349", floor.ActiveQueued)
	}
	if floor.Slots.MacOSIOS.QueueDepth != 0 || floor.Slots.MacOSIOS.ActiveCount != 1 || floor.Slots.MacOSIOS.ActiveRunID != "dev-sac-349" {
		t.Fatalf("MacOSIOS slot distorted by ios-sandbox-job: %+v", floor.Slots.MacOSIOS)
	}
	if floor.Slots.LinuxVM.Busy || floor.Slots.LinuxVM.QueueDepth != 0 {
		t.Fatalf("LinuxVM slot should be idle: %+v", floor.Slots.LinuxVM)
	}
	if len(floor.Projects) != 1 || floor.Projects[0].ActiveCount != 1 {
		t.Fatalf("polestr ActiveCount = %+v, want 1", floor.Projects)
	}
	if len(floor.RecentlyMoved) != 1 || floor.RecentlyMoved[0].RunID != "epic-launch-done" {
		t.Fatalf("RecentlyMoved = %+v, want only epic-launch-done", floor.RecentlyMoved)
	}
}

func TestIsHiddenFloorWorkflow(t *testing.T) {
	t.Parallel()

	cases := []struct {
		workflow string
		display  string
		want     bool
	}{
		{"ios-sandbox-job", "", true},
		{"IOS-READ-LOG", "", true},
		{"sandbox-job", "", true},
		{"epic-reconcile", "", true},
		{"", "ios-sandbox-job-1234", true},
		{"", "ios-read-log-1234", true},
		{"", "sandbox-job-1234", true},
		{"", "reconcile-1234", true},
		{"", "epic-reconcile", true},
		{"", "", false},
		{"dev-flow", "reconcile-something", false},
		{"epic-launch", "epic-launch-123", false},
		{"bug-flow", "", false},
		{"feedback-flow", "", false},
	}
	for _, tc := range cases {
		if got := IsHiddenFloorWorkflow(tc.workflow, tc.display); got != tc.want {
			t.Errorf("IsHiddenFloorWorkflow(%q, %q) = %v, want %v", tc.workflow, tc.display, got, tc.want)
		}
	}
}

func TestProjectFloor_AuthoritativeChildSandboxSlotOwnership(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 8, 5, 0, 0, time.UTC)
	devStarted := now.Add(-20 * time.Minute)
	expStarted := now.Add(-10 * time.Minute)
	exploreChildStarted := now.Add(-6 * time.Minute)
	reviewChildQueued := now.Add(-5 * time.Minute)

	projects := []ProjectMeta{
		{Name: "polestr", Repo: "sachin/polestr", Env: "prod", CodeRunner: "macos"},
	}
	runs := []RawRun{
		{
			RunID:       "dev-sac-350",
			Workflow:    workflowDevFlow,
			DisplayName: "dev-flow-sac-350",
			Status:      statusRunning,
			CreatedAt:   devStarted,
			StartedAt:   &devStarted,
			Input: map[string]any{
				"issue_id": "SAC-350",
				"title":    "POSA Move Picker",
				"repo":     "sachin/polestr",
			},
			Tasks: []RawTaskRun{
				{TaskID: "t1", TaskName: "code-review", Status: statusRunning, CreatedAt: reviewChildQueued, StartedAt: &reviewChildQueued},
			},
		},
		{
			RunID:       "exp-qa-sweep",
			Workflow:    workflowExploratoryFlow,
			DisplayName: "exploratory-flow-1",
			Status:      statusRunning,
			CreatedAt:   expStarted,
			StartedAt:   &expStarted,
			Input: map[string]any{
				"projects": []any{"polestr"},
				"dry_run":  true,
			},
			Tasks: []RawTaskRun{
				{TaskID: "t2", TaskName: "explore-and-file", Status: statusRunning, CreatedAt: expStarted, StartedAt: &expStarted},
			},
		},
		{
			RunID:       "ios-job-running",
			Workflow:    "ios-sandbox-job",
			DisplayName: "ios-sandbox-job-running",
			Status:      statusRunning,
			CreatedAt:   exploreChildStarted,
			StartedAt:   &exploreChildStarted,
			Input: map[string]any{
				"input": map[string]any{
					"parent_run_id": "exp-qa-sweep",
					"stage":         "explore",
				},
			},
		},
		{
			RunID:       "ios-job-queued",
			Workflow:    "ios-sandbox-job",
			DisplayName: "ios-sandbox-job-queued",
			Status:      statusQueued,
			CreatedAt:   reviewChildQueued,
			Input: map[string]any{
				"input": map[string]any{
					"parent_run_id": "dev-sac-350",
					"stage":         "code-review",
				},
			},
		},
	}

	floor := ProjectFloor(runs, "prod", true, projects, FloorFilter{}, now)
	if floor.Slots.MacOSIOS.ActiveRunID != "exp-qa-sweep" || floor.Slots.MacOSIOS.ActiveIssueID != "QA SWEEP" || floor.Slots.MacOSIOS.QueueDepth != 1 {
		t.Fatalf("MacOSIOS = %+v, want exp-qa-sweep active and QueueDepth=1", floor.Slots.MacOSIOS)
	}
	if len(floor.ActiveQueued) != 2 {
		t.Fatalf("ActiveQueued len = %d, want 2: %+v", len(floor.ActiveQueued), floor.ActiveQueued)
	}
	if floor.ActiveQueued[0].RunID != "exp-qa-sweep" || floor.ActiveQueued[0].RowState != rowStateActive {
		t.Fatalf("row[0] = %+v, want exp-qa-sweep active", floor.ActiveQueued[0])
	}
	if floor.ActiveQueued[1].RunID != "dev-sac-350" || floor.ActiveQueued[1].RowState != rowStateQueued || floor.ActiveQueued[1].QueueBadge != "QUEUED #1 · BEHIND QA SWEEP" {
		t.Fatalf("row[1] = %+v, want dev-sac-350 queued behind QA SWEEP", floor.ActiveQueued[1])
	}
	if floor.ActiveQueued[1].WaitSeconds != 300 {
		t.Fatalf("dev-sac-350 WaitSeconds = %v, want 300 from queued child sandbox job", floor.ActiveQueued[1].WaitSeconds)
	}

	// RunDetail also reflects queued state when SandboxHint is queued.
	queuedDetail := ProjectRunDetail(RawRun{
		RunID:     "dev-sac-350",
		Workflow:  workflowDevFlow,
		Status:    statusRunning,
		CreatedAt: devStarted,
		StartedAt: &devStarted,
		SandboxHint: &SandboxSlotHint{
			Slot:       SlotMacOSIOS,
			State:      rowStateQueued,
			EnqueuedAt: reviewChildQueued,
		},
	}, "prod", projects[0], now)
	if queuedDetail.RunState != rowStateQueued {
		t.Fatalf("RunDetail.RunState = %q, want %q", queuedDetail.RunState, rowStateQueued)
	}
}

func TestProjectFloor_InTestingRoutingAndDoneTransition(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-15 * time.Minute)
	finishedTesting := now.Add(-2 * time.Minute)
	finishedDone := now.Add(-5 * time.Minute)

	projects := []ProjectMeta{
		{Name: "hatchery", Repo: "sachin/hatchery", CodeRunner: "linux", Env: "prod"},
	}

	testingRun := RawRun{
		RunID:      "run-testing-1",
		Workflow:   workflowBugFlow,
		Status:     statusCompleted,
		CreatedAt:  started,
		StartedAt:  &started,
		FinishedAt: &finishedTesting,
		Input:      map[string]any{"issue_id": "SAC-519", "repo": "sachin/hatchery", "title": "Fix Floor testing queue"},
		Output:     map[string]any{"final_state": "Testing", "code_pr_number": 42, "auto_merged": true},
	}
	doneRun := RawRun{
		RunID:      "run-done-1",
		Workflow:   workflowDevFlow,
		Status:     statusCompleted,
		CreatedAt:  started,
		StartedAt:  &started,
		FinishedAt: &finishedDone,
		Input:      map[string]any{"issue_id": "SAC-518", "repo": "sachin/hatchery", "title": "Already verified"},
		Output:     map[string]any{"final_state": "Done", "code_pr_number": 41},
	}

	floor := ProjectFloor([]RawRun{testingRun, doneRun}, "prod", false, projects, FloorFilter{}, now)
	if len(floor.InTesting) != 1 || floor.InTesting[0].RunID != "run-testing-1" || floor.InTesting[0].RowState != rowStateTesting {
		t.Fatalf("InTesting = %+v, want [run-testing-1]", floor.InTesting)
	}
	if len(floor.RecentlyMoved) != 1 || floor.RecentlyMoved[0].RunID != "run-done-1" || floor.RecentlyMoved[0].RowState != rowStateDone {
		t.Fatalf("RecentlyMoved = %+v, want [run-done-1] (excluding testing)", floor.RecentlyMoved)
	}

	// Verify that once verified Done, the run transitions out of InTesting into RecentlyMoved.
	testingRun.Output["final_state"] = "Done"
	floorAfter := ProjectFloor([]RawRun{testingRun, doneRun}, "prod", false, projects, FloorFilter{}, now)
	if len(floorAfter.InTesting) != 0 {
		t.Fatalf("InTesting after Done = %+v, want empty", floorAfter.InTesting)
	}
	if len(floorAfter.RecentlyMoved) != 2 || floorAfter.RecentlyMoved[0].RunID != "run-testing-1" || floorAfter.RecentlyMoved[0].RowState != rowStateDone {
		t.Fatalf("RecentlyMoved after Done = %+v, want run-testing-1 first as rowStateDone", floorAfter.RecentlyMoved)
	}
}

func TestProjectFloor_OpenCompoundPRNeedsYouDeduplicationAndMergeTransition(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	olderFinish := now.Add(-26 * time.Hour)
	newerFinish := now.Add(-3 * time.Hour)
	projects := []ProjectMeta{
		{Name: "polestr", Repo: "sachin/polestr", CodeRunner: "macos", Env: "prod", GitProvider: "forgejo", GitRemote: "https://forgejo.local/sachin/polestr.git"},
	}

	makeCompoundRun := func(runID string, created, finished time.Time, prNum int, summary, prState string) RawRun {
		return RawRun{
			RunID:           runID,
			Workflow:        workflowCompoundFlow,
			Status:          statusCompleted,
			CreatedAt:       created,
			FinishedAt:      &finished,
			CompoundPRState: prState,
			Output: map[string]any{
				"targets": []any{
					map[string]any{
						"project":   "polestr",
						"repo":      "sachin/polestr",
						"pr_number": prNum,
						"pr_url":    fmt.Sprintf("https://forgejo.local/sachin/polestr/pulls/%d", prNum),
						"proposal":  map[string]any{"summary": summary},
					},
				},
			},
		}
	}

	olderRun := makeCompoundRun("run-comp-old", olderFinish.Add(-10*time.Minute), olderFinish, 21, "Older summary", "open")
	newerRun := makeCompoundRun("run-comp-new", newerFinish.Add(-10*time.Minute), newerFinish, 21, "Updated rolling summary", "open")

	floor := ProjectFloor([]RawRun{olderRun, newerRun}, "prod", false, projects, FloorFilter{}, now)
	if len(floor.NeedsYou) != 1 {
		t.Fatalf("NeedsYou = %+v, want 1 deduplicated open compound PR card", floor.NeedsYou)
	}
	card := floor.NeedsYou[0]
	if card.RunID != "run-comp-new" || card.Workflow != workflowCompoundFlow || card.Badge != "Awaiting Compound PR Review" || card.CTALabel != "Review PR #21" || card.Title != "Updated rolling summary" {
		t.Fatalf("unexpected compound NeedsYou card: %+v", card)
	}
	if len(floor.RecentlyMoved) != 0 {
		t.Fatalf("open compound PR runs should not appear in RecentlyMoved, got %+v", floor.RecentlyMoved)
	}

	detail := ProjectRunDetail(newerRun, "prod", projects[0], now)
	if detail.RunState != "needs_you" {
		t.Fatalf("detail.RunState = %q, want needs_you", detail.RunState)
	}

	// Once merged, the run moves from NeedsYou to RecentlyMoved with "Compound PR #21 merged".
	mergedRun := makeCompoundRun("run-comp-new", newerFinish.Add(-10*time.Minute), newerFinish, 21, "Updated rolling summary", "merged")
	floorMerged := ProjectFloor([]RawRun{mergedRun}, "prod", false, projects, FloorFilter{}, now)
	if len(floorMerged.NeedsYou) != 0 {
		t.Fatalf("merged compound PR must leave NeedsYou, got %+v", floorMerged.NeedsYou)
	}
	if len(floorMerged.RecentlyMoved) != 1 || floorMerged.RecentlyMoved[0].CurrentStatus != "Compound PR #21 merged" {
		t.Fatalf("RecentlyMoved after merge = %+v", floorMerged.RecentlyMoved)
	}
}
