package cockpit

import (
	"cmp"
	"strings"
	"testing"
	"time"
)

func TestProjectRunDetail_FeedbackFlowPhasesSlotModelAndArtifacts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-48 * time.Second)
	ingestDone := started.Add(4 * time.Second)
	triageDone := ingestDone.Add(38 * time.Second)
	finished := triageDone.Add(2 * time.Second)

	// polestr is configured with code_runner="macos", yet feedback-flow MUST map to SlotLinuxVM.
	polestrMeta := ProjectMeta{
		Name:       "polestr",
		Repo:       "sachinkundu/polestr",
		Env:        EnvProd,
		CodeRunner: "macos",
	}

	run := RawRun{
		RunID:      "fb-run-472",
		Env:        EnvProd,
		Workflow:   workflowFeedbackFlow,
		Status:     statusCompleted,
		CreatedAt:  started,
		StartedAt:  &started,
		FinishedAt: &finished,
		Input: map[string]any{
			"project":       "polestr",
			"source":        "testflight",
			"submission_id": "f47ac10b-58cc-4372-a567-0e02b2c3d479",
			"kind":          "screenshot",
		},
		Output: map[string]any{
			"project":        "polestr",
			"title":          "Elevation chart clips Y-axis labels in Dark Mode",
			"disposition":    "new_bug",
			"issue_id":       "SAC-472",
			"issue_url":      "https://linear.app/sachinkundu/issue/SAC-472",
			"summary":        "Screenshot confirms clipped altitude labels.",
			"models_by_role": map[string]string{"feedback_triager": "melious/glm-5.3-flash"},
			"trace":          []string{"ingest:persisted", "triage:new_bug", "linear:Backlog"},
		},
		Tasks: []RawTaskRun{
			{
				TaskID:     "t-ingest",
				TaskName:   "ingest-and-persist",
				Status:     statusCompleted,
				CreatedAt:  started,
				StartedAt:  &started,
				FinishedAt: &ingestDone,
			},
			{
				TaskID:     "t-triage",
				TaskName:   "triage-submission",
				Status:     statusCompleted,
				CreatedAt:  ingestDone,
				StartedAt:  &ingestDone,
				FinishedAt: &triageDone,
				Output: map[string]any{
					"disposition": "new_bug",
					"severity":    "high",
					"cost_usd":    0.012,
					"tokens":      26000,
				},
			},
			{
				TaskID:     "t-record",
				TaskName:   "record-triage",
				Status:     statusCompleted,
				CreatedAt:  triageDone,
				StartedAt:  &triageDone,
				FinishedAt: &finished,
			},
		},
	}

	detail := ProjectRunDetail(run, EnvProd, polestrMeta, now)

	if detail.Workflow != workflowFeedbackFlow {
		t.Fatalf("Workflow = %q, want %q", detail.Workflow, workflowFeedbackFlow)
	}
	if detail.Repo != "sachinkundu/polestr" {
		t.Errorf("Repo = %q, want sachinkundu/polestr", detail.Repo)
	}
	if detail.Slot != SlotLinuxVM {
		t.Errorf("Slot = %q, want %q (feedback-flow always runs in Firecracker by default)", detail.Slot, SlotLinuxVM)
	}
	if detail.IssueID != "SAC-472" {
		t.Errorf("IssueID = %q, want SAC-472", detail.IssueID)
	}
	if detail.RunState != rowStateDone {
		t.Errorf("RunState = %q, want %q", detail.RunState, rowStateDone)
	}

	wantPhases := []struct {
		key   string
		label string
		title string
	}{
		{key: "ingest", label: "INGEST", title: "Ingest & Persist Media"},
		{key: "triage", label: "TRIAGE", title: "Multimodal Agent Triage"},
		{key: "record", label: "RECORD", title: "Record Linear Intake"},
	}
	if len(detail.Phases) != len(wantPhases) {
		t.Fatalf("len(Phases) = %d, want %d", len(detail.Phases), len(wantPhases))
	}
	for i, wp := range wantPhases {
		p := detail.Phases[i]
		if p.Key != wp.key || p.Label != wp.label || p.Title != wp.title || p.Status != stateDone {
			t.Errorf("phase[%d] = (%q, %q, %q, %q), want (%q, %q, %q, done)",
				i, p.Key, p.Label, p.Title, p.Status, wp.key, wp.label, wp.title)
		}
	}

	triageStep := detail.Phases[1].Steps[0]
	if triageStep.Model != "melious/glm-5.3-flash" {
		t.Errorf("triage step Model = %q, want melious/glm-5.3-flash", triageStep.Model)
	}
	if triageStep.Subtitle != "Verdict: new_bug · high" {
		t.Errorf("triage step Subtitle = %q, want %q", triageStep.Subtitle, "Verdict: new_bug · high")
	}
	if detail.Phases[2].Steps[0].Subtitle != "Filed to Backlog" {
		t.Errorf("record step Subtitle = %q, want Filed to Backlog", detail.Phases[2].Steps[0].Subtitle)
	}

	if len(detail.Artifacts) != 1 {
		t.Fatalf("len(Artifacts) = %d, want 1 (%+v)", len(detail.Artifacts), detail.Artifacts)
	}
	wantArt := ArtifactMicro{
		Kind:      "linear",
		Label:     "Linear",
		URL:       "https://linear.app/sachinkundu/issue/SAC-472",
		Available: true,
	}
	if detail.Artifacts[0] != wantArt {
		t.Errorf("Artifacts[0] = %+v, want %+v", detail.Artifacts[0], wantArt)
	}
}

func TestProjectFloor_FeedbackFlowActiveStatusesAndFirecrackerSlot(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-20 * time.Second)
	hb := now.Add(-2 * time.Second)

	projects := []ProjectMeta{
		{Name: "polestr", Repo: "sachinkundu/polestr", Env: EnvProd, CodeRunner: "macos"},
		{Name: "hatchery-ios-test", Repo: "sachinkundu/hatchery-ios-test", Env: EnvProd, CodeRunner: "macos"},
	}

	tests := []struct {
		name            string
		tasks           []RawTaskRun
		output          map[string]any
		wantStatus      string
		wantActivePhase string
		wantSlot        string
		wantIssueID     string
		wantTitle       string
	}{
		{
			name:            "initial running before first task claims Linux VM slot",
			tasks:           nil,
			wantStatus:      "Ingesting feedback",
			wantActivePhase: "ingest",
			wantSlot:        SlotLinuxVM,
			wantIssueID:     "TESTFLIGHT #F47AC10B",
			wantTitle:       "TestFlight screenshot feedback (f47ac10b)",
		},
		{
			name: "ingest-and-persist running",
			tasks: []RawTaskRun{
				{TaskID: "t1", TaskName: "ingest-and-persist", Status: statusRunning, CreatedAt: started, StartedAt: &started},
			},
			wantStatus:      "Ingesting feedback",
			wantActivePhase: "ingest",
			wantSlot:        SlotLinuxVM,
			wantIssueID:     "TESTFLIGHT #F47AC10B",
			wantTitle:       "TestFlight screenshot feedback (f47ac10b)",
		},
		{
			name: "triage-submission running",
			tasks: []RawTaskRun{
				{TaskID: "t1", TaskName: "ingest-and-persist", Status: statusCompleted, CreatedAt: started},
				{TaskID: "t2", TaskName: "triage-submission", Status: statusRunning, CreatedAt: started.Add(3 * time.Second)},
			},
			wantStatus:      "Triaging submission",
			wantActivePhase: "triage",
			wantSlot:        SlotLinuxVM,
			wantIssueID:     "TESTFLIGHT #F47AC10B",
			wantTitle:       "TestFlight screenshot feedback (f47ac10b)",
		},
		{
			name: "record-triage running with matched duplicate issue ID",
			tasks: []RawTaskRun{
				{TaskID: "t1", TaskName: "ingest-and-persist", Status: statusCompleted, CreatedAt: started},
				{
					TaskID:    "t2",
					TaskName:  "triage-submission",
					Status:    statusCompleted,
					CreatedAt: started.Add(3 * time.Second),
					Output: map[string]any{
						"disposition":      "duplicate",
						"matched_issue_id": "SAC-410",
						"summary":          "Matches existing elevation chart clipping issue",
					},
				},
				{TaskID: "t3", TaskName: "record-triage", Status: statusRunning, CreatedAt: started.Add(15 * time.Second)},
			},
			wantStatus:      "Recording Linear intake",
			wantActivePhase: "record",
			wantSlot:        SlotLinuxVM,
			wantIssueID:     "SAC-410",
			wantTitle:       "Matches existing elevation chart clipping issue",
		},
		{
			name: "explicit output code_runner override honoured when specified",
			tasks: []RawTaskRun{
				{TaskID: "t1", TaskName: "triage-submission", Status: statusRunning, CreatedAt: started},
			},
			output: map[string]any{
				"code_runner": "macos",
			},
			wantStatus:      "Triaging submission",
			wantActivePhase: "triage",
			wantSlot:        SlotMacOSIOS,
			wantIssueID:     "TESTFLIGHT #F47AC10B",
			wantTitle:       "TestFlight screenshot feedback (f47ac10b)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := RawRun{
				RunID:           "run-fb-active",
				Workflow:        "feedback-flow",
				Status:          statusRunning,
				CreatedAt:       started,
				StartedAt:       &started,
				LastHeartbeatAt: &hb,
				Input: map[string]any{
					"project":       "polestr",
					"source":        "testflight",
					"submission_id": "f47ac10b-58cc-4372-a567-0e02b2c3d479",
					"kind":          "screenshot",
					"code_runner":   "macos", // Input code_runner is ignored for feedback-flow unless Output overrides.
				},
				Output: tc.output,
				Tasks:  tc.tasks,
			}

			floor := ProjectFloor([]RawRun{run}, EnvProd, true, projects, FloorFilter{Project: "polestr"}, now)
			if len(floor.ActiveQueued) != 1 {
				t.Fatalf("len(ActiveQueued) = %d, want 1", len(floor.ActiveQueued))
			}
			row := floor.ActiveQueued[0]
			if row.CurrentStatus != tc.wantStatus {
				t.Errorf("CurrentStatus = %q, want %q", row.CurrentStatus, tc.wantStatus)
			}
			if row.Slot != tc.wantSlot {
				t.Errorf("Slot = %q, want %q", row.Slot, tc.wantSlot)
			}
			if row.IssueID != tc.wantIssueID {
				t.Errorf("IssueID = %q, want %q", row.IssueID, tc.wantIssueID)
			}
			if row.Title != tc.wantTitle {
				t.Errorf("Title = %q, want %q", row.Title, tc.wantTitle)
			}
			if row.Repo != "sachinkundu/polestr" {
				t.Errorf("Repo = %q, want sachinkundu/polestr", row.Repo)
			}
			if tc.wantSlot == SlotLinuxVM && (!floor.Slots.LinuxVM.Busy || floor.Slots.MacOSIOS.Busy) {
				t.Errorf("unexpected slot occupancy: linux=%+v macos=%+v", floor.Slots.LinuxVM, floor.Slots.MacOSIOS)
			}

			detail := ProjectRunDetail(run, EnvProd, projects[0], now)
			if detail.ActivePhase != tc.wantActivePhase {
				t.Errorf("ActivePhase = %q, want %q", detail.ActivePhase, tc.wantActivePhase)
			}
			if len(detail.Artifacts) != 0 {
				t.Errorf("expected zero broken/empty artifact links when issue_url absent, got %+v", detail.Artifacts)
			}
		})
	}
}

func TestProjectFloor_FeedbackFlowTerminalDispositionsAndFallbacks(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-5 * time.Minute)
	finished := now.Add(-4 * time.Minute)
	longSummary := strings.Repeat("Accidental blank lockscreen capture with zero user defect signal. ", 3)

	tests := []struct {
		name           string
		input          map[string]any
		output         map[string]any
		tasks          []RawTaskRun
		displayName    string
		wantStatus     string
		wantIssueID    string
		wantRepo       string
		wantTitleHas   string
		wantLinearLink bool
	}{
		{
			name:  "new_bug filed to Backlog",
			input: map[string]any{"project": "polestr", "source": "testflight", "submission_id": "11112222-3333"},
			output: map[string]any{
				"repo":        "sachinkundu/polestr",
				"disposition": "new_bug",
				"title":       "Crash tapping share sheet",
				"issue_id":    "SAC-501",
				"issue_url":   "https://linear.app/sachinkundu/issue/SAC-501",
			},
			wantStatus:     "Filed to Backlog",
			wantIssueID:    "SAC-501",
			wantRepo:       "sachinkundu/polestr",
			wantTitleHas:   "Crash tapping share sheet",
			wantLinearLink: true,
		},
		{
			name:  "new_feature filed to Backlog",
			input: map[string]any{"project": "polestr", "source": "webhook", "submission_id": "wh-102"},
			output: map[string]any{
				"disposition": "new_feature",
				"title":       "Support GPX waypoint export",
				"issue_id":    "SAC-502",
				"issue_url":   "https://linear.app/sachinkundu/issue/SAC-502",
			},
			wantStatus:     "Filed to Backlog",
			wantIssueID:    "SAC-502",
			wantRepo:       "polestr",
			wantTitleHas:   "Support GPX waypoint export",
			wantLinearLink: true,
		},
		{
			name:  "new_improvement filed to custom Triage intake_state",
			input: map[string]any{"project": "polestr", "source": "testflight"},
			output: map[string]any{
				"disposition":  "new_improvement",
				"intake_state": "Triage",
				"title":        "Increase contrast of altitude legend",
				"issue_id":     "SAC-503",
				"issue_url":    "https://linear.app/sachinkundu/issue/SAC-503",
			},
			wantStatus:     "Filed to Triage",
			wantIssueID:    "SAC-503",
			wantRepo:       "polestr",
			wantTitleHas:   "Increase contrast",
			wantLinearLink: true,
		},
		{
			name:  "duplicate filed as standalone Backlog issue linked to existing issue",
			input: map[string]any{"project": "polestr", "source": "testflight", "submission_id": "dup-linked-01"},
			output: map[string]any{
				"disposition":      "duplicate",
				"matched_issue_id": "SAC-352",
				"issue_id":         "SAC-469",
				"issue_url":        "https://linear.app/sachinkundu/issue/SAC-469",
				"title":            "Allow converting Undecided Gap into decided move without deleting",
			},
			wantStatus:     "Filed to Backlog · Linked SAC-352",
			wantIssueID:    "SAC-469",
			wantRepo:       "polestr",
			wantTitleHas:   "Allow converting Undecided Gap",
			wantLinearLink: true,
		},
		{
			name:  "duplicate appended to existing issue",
			input: map[string]any{"project": "polestr", "source": "testflight", "submission_id": "dup-998877"},
			output: map[string]any{
				"disposition": "duplicate",
				"issue_id":    "SAC-410",
				"issue_url":   "https://linear.app/sachinkundu/issue/SAC-410",
				"summary":     "Corroborates SAC-410 on iOS 18.4",
			},
			wantStatus:     "Appended to SAC-410",
			wantIssueID:    "SAC-410",
			wantRepo:       "polestr",
			wantTitleHas:   "Corroborates SAC-410",
			wantLinearLink: true,
		},
		{
			name:  "duplicate without recorded issue id falls back gracefully",
			input: map[string]any{"project": "polestr", "source": "webhook"},
			output: map[string]any{
				"disposition": "duplicate",
				"summary":     "Duplicate feedback report",
			},
			wantStatus:     "Appended to existing issue",
			wantIssueID:    "WEBHOOK",
			wantRepo:       "polestr",
			wantTitleHas:   "Duplicate feedback report",
			wantLinearLink: false,
		},
		{
			name:  "already_fixed without Linear issue",
			input: map[string]any{"project": "polestr", "source": "testflight", "submission_id": "abcdef12-3456", "kind": "crash"},
			output: map[string]any{
				"disposition":  "already_fixed",
				"fixed_in_ref": "v1.4.2",
				"summary":      "Fixed in commit 8f4a809 before build 142",
			},
			wantStatus:     "Already fixed",
			wantIssueID:    "TESTFLIGHT #ABCDEF12",
			wantRepo:       "polestr",
			wantTitleHas:   "Fixed in commit 8f4a809",
			wantLinearLink: false,
		},
		{
			name:  "non_actionable truncates long summary and emits zero broken links",
			input: map[string]any{"project": "polestr", "source": "testflight", "submission_id": "#98765432-aaaa"},
			output: map[string]any{
				"disposition": "non_actionable",
				"summary":     longSummary,
			},
			wantStatus:     "Skipped (non-actionable)",
			wantIssueID:    "TESTFLIGHT #98765432",
			wantRepo:       "polestr",
			wantTitleHas:   "Accidental blank lockscreen capture",
			wantLinearLink: false,
		},
		{
			name:  "duplicate_delivery webhook short-circuit marks skipped steps done",
			input: map[string]any{"project": "polestr", "source": "playstore", "inline": map[string]any{"kind": "report", "comment": "Inline webhook comment"}},
			output: map[string]any{
				"short_circuited":    true,
				"duplicate_delivery": true,
			},
			tasks: []RawTaskRun{
				{
					TaskID:     "t-ing",
					TaskName:   "ingest-and-persist",
					Status:     statusCompleted,
					CreatedAt:  started,
					FinishedAt: &finished,
					Output:     map[string]any{"duplicate_delivery": true, "short_circuited": true},
				},
			},
			wantStatus:     "Skipped (duplicate webhook)",
			wantIssueID:    "PLAYSTORE",
			wantRepo:       "polestr",
			wantTitleHas:   "Inline webhook comment",
			wantLinearLink: false,
		},
		{
			name:         "minimal payload uses clean fallbacks and trace duplicate_delivery signal",
			input:        map[string]any{"project": "polestr"},
			output:       map[string]any{"trace": []any{"ingest:duplicate_delivery"}},
			displayName:  "Custom Feedback Display",
			wantStatus:   "Skipped (duplicate webhook)",
			wantIssueID:  "FEEDBACK",
			wantRepo:     "polestr",
			wantTitleHas: "Custom Feedback Display",
		},
		{
			name:         "short_circuited fallback without duplicate_delivery flag",
			input:        map[string]any{"project": "polestr"},
			output:       map[string]any{"short_circuited": true},
			tasks:        []RawTaskRun{{TaskID: "t-ing", TaskName: "ingest-and-persist", Status: statusCompleted, CreatedAt: started, Output: map[string]any{"short_circuited": true}}},
			wantStatus:   "Skipped (duplicate webhook)",
			wantIssueID:  "FEEDBACK",
			wantRepo:     "polestr",
			wantTitleHas: "User feedback",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := RawRun{
				RunID:       "run-fb-term",
				DisplayName: cmp.Or(tc.displayName, "feedback-flow"),
				Workflow:    "feedback-flow",
				Status:      statusCompleted,
				CreatedAt:   started,
				StartedAt:   &started,
				FinishedAt:  &finished,
				Input:       tc.input,
				Output:      tc.output,
				Tasks:       tc.tasks,
			}

			floor := ProjectFloor([]RawRun{run}, EnvProd, false, nil, FloorFilter{}, now)
			if len(floor.RecentlyMoved) != 1 {
				t.Fatalf("len(RecentlyMoved) = %d, want 1", len(floor.RecentlyMoved))
			}
			row := floor.RecentlyMoved[0]
			if row.CurrentStatus != tc.wantStatus {
				t.Errorf("CurrentStatus = %q, want %q", row.CurrentStatus, tc.wantStatus)
			}
			if row.IssueID != tc.wantIssueID {
				t.Errorf("IssueID = %q, want %q", row.IssueID, tc.wantIssueID)
			}
			if row.Repo != tc.wantRepo {
				t.Errorf("Repo = %q, want %q", row.Repo, tc.wantRepo)
			}
			if !strings.Contains(row.Title, tc.wantTitleHas) {
				t.Errorf("Title = %q, want substring %q", row.Title, tc.wantTitleHas)
			}

			detail := ProjectRunDetail(run, EnvProd, ProjectMeta{}, now)
			if tc.wantLinearLink {
				if len(detail.Artifacts) != 1 || !detail.Artifacts[0].Available || detail.Artifacts[0].Kind != "linear" {
					t.Errorf("expected available Linear artifact, got %+v", detail.Artifacts)
				}
			} else if len(detail.Artifacts) != 0 {
				t.Errorf("expected empty Artifacts slice without broken links, got %+v", detail.Artifacts)
			}
			for _, ph := range detail.Phases {
				if ph.Status != stateDone {
					t.Errorf("completed phase %q status = %q, want done", ph.Key, ph.Status)
				}
			}
		})
	}
}

func TestFeedbackHelpers_EdgeCases(t *testing.T) {
	t.Parallel()

	if got := shortSubmissionID("   ", 8); got != "" {
		t.Errorf("shortSubmissionID(blank) = %q, want empty", got)
	}
	if got := shortSubmissionID("abc", 0); got != "" {
		t.Errorf("shortSubmissionID(maxRunes=0) = %q, want empty", got)
	}
	if got := truncateRunes("hello", 0); got != "hello" {
		t.Errorf("truncateRunes(maxRunes=0) = %q, want hello", got)
	}
	if got := formatFeedbackSourceLabel("email"); got != "Email" {
		t.Errorf("formatFeedbackSourceLabel(email) = %q, want Email", got)
	}
	if got := feedbackFallbackTitle(runContext{feedbackSource: "email", submissionID: "123456"}); got != "Email feedback (123456)" {
		t.Errorf("feedbackFallbackTitle(email) = %q", got)
	}
	if got := deriveFeedbackCompletedStatus(runContext{recordedIssueID: "SAC-777"}); got != "Filed to Backlog" {
		t.Errorf("deriveFeedbackCompletedStatus(recordedIssueID) = %q, want Filed to Backlog", got)
	}
	if got := deriveFeedbackCompletedStatus(runContext{}); got != "Completed" {
		t.Errorf("deriveFeedbackCompletedStatus(empty) = %q, want Completed", got)
	}
	sub := resolveFeedbackTaskSubtitle(
		runContext{},
		"triage-submission",
		RawTaskRun{Output: map[string]any{"disposition": "non_actionable"}},
		stateDone,
	)
	if sub != "Verdict: non_actionable" {
		t.Errorf("triage subtitle without severity = %q, want Verdict: non_actionable", sub)
	}
}

func TestProjectFloor_FeedbackFlowFailedRunSupersededBySubmissionID(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 14, 7, 0, 0, 0, time.UTC)
	failedStart := now.Add(-2 * time.Hour)
	failedEnd := failedStart.Add(time.Minute)
	okStart := now.Add(-15 * time.Minute)
	okEnd := okStart.Add(time.Minute)

	projects := []ProjectMeta{
		{Name: "polestr", Repo: "sachin/polestr", Env: EnvProd, CodeRunner: "macos"},
	}

	runs := []RawRun{
		{
			RunID:        "run-fb-failed",
			Workflow:     workflowFeedbackFlow,
			Status:       statusFailed,
			CreatedAt:    failedStart,
			StartedAt:    &failedStart,
			FinishedAt:   &failedEnd,
			ErrorMessage: "triage-submission: guest run exited with status 1",
			Input: map[string]any{
				"project":       "polestr",
				"source":        "testflight",
				"submission_id": "AL0b8VYl_jWHD4xqtqedJn8",
				"kind":          "screenshot",
			},
			Output: map[string]any{
				"project":       "polestr",
				"repo":          "sachin/polestr",
				"source":        "testflight",
				"submission_id": "AL0b8VYl_jWHD4xqtqedJn8",
				"kind":          "screenshot",
			},
		},
		{
			RunID:      "run-fb-succeeded",
			Workflow:   workflowFeedbackFlow,
			Status:     statusCompleted,
			CreatedAt:  okStart,
			StartedAt:  &okStart,
			FinishedAt: &okEnd,
			Input: map[string]any{
				"project":       "polestr",
				"source":        "testflight",
				"submission_id": "AL0b8VYl_jWHD4xqtqedJn8",
				"kind":          "screenshot",
			},
			Output: map[string]any{
				"project":       "polestr",
				"repo":          "sachin/polestr",
				"source":        "testflight",
				"submission_id": "AL0b8VYl_jWHD4xqtqedJn8",
				"kind":          "screenshot",
				"disposition":   "new_improvement",
				"issue_id":      "SAC-513",
				"issue_url":     "https://linear.app/sachinkundu/issue/SAC-513",
				"title":         "Surface official POSA 2026 rule provenance",
			},
		},
		{
			RunID:        "run-fb-other-failed",
			Workflow:     workflowFeedbackFlow,
			Status:       statusFailed,
			CreatedAt:    failedStart,
			StartedAt:    &failedStart,
			FinishedAt:   &failedEnd,
			ErrorMessage: "unrelated submission failure",
			Input: map[string]any{
				"project":       "polestr",
				"source":        "testflight",
				"submission_id": "DIFFERENT_SUBMISSION_99",
				"kind":          "screenshot",
			},
		},
	}

	floor := ProjectFloor(runs, EnvProd, false, projects, FloorFilter{Env: EnvProd}, now)
	if len(floor.Failed) != 1 || floor.Failed[0].RunID != "run-fb-other-failed" {
		t.Fatalf("floor.Failed = %+v, want only run-fb-other-failed (run-fb-failed should be superseded by run-fb-succeeded)", floor.Failed)
	}
	if len(floor.RecentlyMoved) != 1 || floor.RecentlyMoved[0].RunID != "run-fb-succeeded" || floor.RecentlyMoved[0].IssueID != "SAC-513" {
		t.Fatalf("floor.RecentlyMoved = %+v, want run-fb-succeeded (SAC-513)", floor.RecentlyMoved)
	}
}
