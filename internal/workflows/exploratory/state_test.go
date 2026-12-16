package exploratory

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

type branchCommitForgeProvider struct {
	flowtest.FakeForgeProvider
	commits    []forge.BranchCommit
	commitsErr error
	listCalls  int
}

func (f *branchCommitForgeProvider) ListBranchCommits(_ context.Context, _, _ string, _ int) ([]forge.BranchCommit, error) {
	f.listCalls++
	if f.commitsErr != nil {
		return nil, f.commitsErr
	}
	return f.commits, nil
}

func TestClassifyExploratoryCommitDelta(t *testing.T) {
	t.Parallel()

	t.Run("first run with empty cursor runs with summary", func(t *testing.T) {
		commits := []forge.BranchCommit{
			{SHA: "aaa1111111", Message: "feat(SAC-350): POSA move picker"},
		}
		got := classifyExploratoryCommitDelta(commits, "")
		if got.SkipReason != "" || got.HeadSHA != "aaa1111111" || !strings.Contains(got.ChangesSummary, "POSA move picker") {
			t.Fatalf("got = %+v", got)
		}
	})

	t.Run("unchanged HEAD skips", func(t *testing.T) {
		commits := []forge.BranchCommit{
			{SHA: "aaa1111111", Message: "feat(SAC-350): POSA move picker"},
		}
		got := classifyExploratoryCommitDelta(commits, "aaa1111111")
		if got.SkipReason != "unchanged-head" {
			t.Fatalf("SkipReason = %q, want unchanged-head", got.SkipReason)
		}
	})

	t.Run("only bug-flow and openspec docs commits since last explored skips", func(t *testing.T) {
		commits := []forge.BranchCommit{
			{SHA: "ddd4444444", Message: "Merge pull request '[Design] SAC-351: Foo' (#22) from hatchery/sac-351-design into main"},
			{SHA: "ccc3333333", Message: "docs(SAC-351): add OpenSpec design for Foo"},
			{SHA: "bbb2222222", Message: "Merge pull request '[Bug] SAC-484: Fix decoder' (#21) from hatchery/fix-sac-484 into main"},
			{SHA: "bbb1111111", Message: "fix(SAC-484): guard decoder against overflow"},
			{SHA: "aaa9999999", Message: "chore(openspec): archive sac-350 (SAC-350)"},
			{SHA: "aaa1111111", Message: "feat(SAC-350): POSA move picker"},
		}
		got := classifyExploratoryCommitDelta(commits, "aaa1111111")
		if got.SkipReason != "no-substantive-changes" {
			t.Fatalf("SkipReason = %q, want no-substantive-changes (got=%+v)", got.SkipReason, got)
		}
	})

	t.Run("substantive feature commit triggers exploration with delta", func(t *testing.T) {
		commits := []forge.BranchCommit{
			{SHA: "eee5555555", Message: "chore(openspec): archive sac-351 (SAC-351)"},
			{SHA: "ddd4444444", Message: "Merge pull request 'SAC-351: Routine Timeline' (#23) from hatchery/sac-351 into main"},
			{SHA: "bbb2222222", Message: "fix(SAC-484): guard decoder"},
			{SHA: "aaa1111111", Message: "feat(SAC-350): POSA move picker"},
		}
		got := classifyExploratoryCommitDelta(commits, "aaa1111111")
		if got.SkipReason != "" || got.SinceSHA != "aaa1111111" || !strings.Contains(got.ChangesSummary, "SAC-351") {
			t.Fatalf("got = %+v, want substantive delta", got)
		}
	})

	t.Run("cursor outside commit window fails open", func(t *testing.T) {
		commits := []forge.BranchCommit{
			{SHA: "fff6666666", Message: "fix(SAC-499): small fix"},
		}
		got := classifyExploratoryCommitDelta(commits, "old-sha-not-in-window")
		if got.SkipReason != "" {
			t.Fatalf("SkipReason = %q, want empty (fail-open)", got.SkipReason)
		}
	})
}

func TestExploratoryFlow_SkipGuardAndForceExplore(t *testing.T) {
	trajDir := t.TempDir()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	if err := saveExploratoryProjectCursor(trajDir, "polestr", "sha-base-1", now); err != nil {
		t.Fatalf("saveExploratoryProjectCursor: %v", err)
	}

	lin := &flowtest.FakeLinearClient{
		ProjectTargets: map[string]linear.ProjectTarget{
			"polestr": {TeamID: "team-sac", ProjectID: "proj-polestr"},
		},
	}
	var capturedExplorePrompt string
	macSandbox := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "exploratory-checkout":
				return microvm.Result{ID: "job-clone", State: "completed", Stdout: "HEAD_SHA=sha-bugfix-2\n"}, nil
			case "explore":
				capturedExplorePrompt = flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
				rep := exploratoryReport{Summary: "clean", AreasTested: []string{"tabs"}, Bugs: []exploratoryCandidateBug{}}
				return microvm.Result{
					ID:     "job-explore",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, rep))}),
				}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	fg := &branchCommitForgeProvider{
		commits: []forge.BranchCommit{
			{SHA: "sha-bugfix-2", Message: "Merge pull request '[Bug] SAC-484: Fix decoder' (#24) from hatchery/fix-sac-484 into main"},
			{SHA: "sha-bugfix-1", Message: "fix(SAC-484): guard decoder"},
			{SHA: "sha-base-1", Message: "feat(SAC-350): POSA move picker"},
		},
	}

	rt := workflowrt.Runtime{
		Sandbox:       macSandbox,
		MacOSSandbox:  macSandbox,
		Linear:        lin,
		Prompts:       flowtest.MustTestPrompts(t),
		TrajectoryDir: trajDir,
		Forge:         func(_, _ string) (forge.Provider, error) { return fg, nil },
		NowFn:         func() time.Time { return now },
		Projects: map[string]linear.ProjectConfig{
			"polestr": {
				Repo:        "sachin/polestr",
				BaseBranch:  "main",
				GitProvider: "forgejo",
				GitRemote:   "http://forgejo.test/sachin/polestr.git",
				CodeRunner:  "macos",
				UIDesign: linear.UIDesignConfig{
					Enabled:     true,
					Platform:    "ios",
					ScreensPath: "docs/design/ui-design-and-interactions.md",
				},
				Exploratory: linear.ExploratoryConfig{Enabled: true},
			},
		},
	}

	// Normal run skips with zero macOS jobs because only bug-flow commits landed.
	ctx := &flowtest.FakeDurableContext{}
	skipped, err := runTestExploratoryDAG(ctx, workflowrt.ExploratoryFlowInput{}, rt)
	if err != nil {
		t.Fatalf("runTestExploratoryDAG (skip): %v", err)
	}
	if len(macSandbox.Calls) != 0 {
		t.Fatalf("expected 0 sandbox calls when skipped, got %d", len(macSandbox.Calls))
	}
	if !strings.Contains(strings.Join(skipped.Trace, ","), "explore:polestr:no-substantive-changes") {
		t.Fatalf("Trace = %v, want explore:polestr:no-substantive-changes", skipped.Trace)
	}
	if got := loadExploratoryProjectCursor(trajDir, "polestr").LastExploredSHA; got != "sha-base-1" {
		t.Fatalf("cursor changed on skip: got %q, want sha-base-1", got)
	}

	// ForceExplore=true bypasses skip guard, injects iOS Simulator prompt instructions, and advances cursor.
	forced, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{ForceExplore: true}, rt)
	if err != nil {
		t.Fatalf("runTestExploratoryDAG (force): %v", err)
	}
	if len(macSandbox.Calls) != 2 {
		t.Fatalf("expected 2 sandbox calls on ForceExplore, got %d", len(macSandbox.Calls))
	}
	if !strings.Contains(capturedExplorePrompt, "platform pack live-driving and visual inspection guidance") ||
		!strings.Contains(capturedExplorePrompt, "openspec/capabilities.md") ||
		!strings.Contains(capturedExplorePrompt, "docs/design/ui-design-and-interactions.md") {
		t.Fatalf("explore prompt missing capabilities/platform-pack instructions:\n%s", capturedExplorePrompt)
	}
	if got := loadExploratoryProjectCursor(trajDir, "polestr").LastExploredSHA; got != "sha-bugfix-2" {
		t.Fatalf("cursor after forced run = %q, want sha-bugfix-2", got)
	}
	if len(forced.Projects) != 1 || forced.Projects[0].ExploreSummary != "clean" {
		t.Fatalf("forced state = %+v", forced)
	}
}

func TestExploratoryFlow_AutoFixVsTriageDispositionRouting(t *testing.T) {
	trajDir := t.TempDir()
	lin := &flowtest.FakeLinearClient{
		ProjectTargets: map[string]linear.ProjectTarget{
			"polestr": {TeamID: "team-sac", ProjectID: "proj-polestr"},
		},
	}
	report := exploratoryReport{
		Summary:     "Found 1 major crash, 1 critical ambiguous seam, 1 minor quirk, and 1 trivial triage item",
		AreasTested: []string{"Routine tab", "Move picker"},
		Bugs: []exploratoryCandidateBug{
			{
				Title:       "Unclear if deleting active routine should auto-archive or warn",
				Severity:    "critical",
				Disposition: "triage",
				Area:        "Routine",
				ReproSteps:  "Delete active routine from drawer",
				Expected:    "Product decision needed on archive vs confirm",
				Actual:      "Deletes immediately",
				Evidence:    "screenshot x2",
			},
			{
				Title:       "Move picker crashes when tapping custom move save twice",
				Severity:    "high", // legacy alias normalizes to major and still auto-fixes
				Disposition: "auto_fix",
				Area:        "Move Picker",
				ReproSteps:  "Tap save twice quickly",
				Expected:    "Saves once",
				Actual:      "Crashes",
				Evidence:    "SIGABRT x2",
			},
			{
				Title:       "Quick vertical swipe on drag handle pauses ScrollView momentarily",
				Severity:    "minor",
				Disposition: "auto_fix",
				Area:        "Routine",
				ReproSteps:  "Swipe vertically starting on drag handle",
				Expected:    "Scrolls smoothly",
				Actual:      "Requires starting swipe off the handle",
				Evidence:    "video x2",
			},
			{
				Title:       "Header date picker stays expanded after switching tabs",
				Severity:    "trivial",
				Disposition: "triage",
				Area:        "Quick Frame",
				ReproSteps:  "Open date picker, switch to Catalog, switch back",
				Expected:    "Unclear if should collapse or preserve open state",
				Actual:      "Remains expanded",
				Evidence:    "screenshot /tmp/explore-tabs.png x2",
			},
		},
	}

	macSandbox := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "exploratory-checkout":
				return microvm.Result{ID: "job-clone", State: "completed", Stdout: "HEAD_SHA=sha-new-99\n"}, nil
			case "explore":
				return microvm.Result{
					ID:     "job-explore",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, report))}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	var triggered []linear.TriggerPayload
	rt := workflowrt.Runtime{
		Sandbox:       macSandbox,
		MacOSSandbox:  macSandbox,
		Linear:        lin,
		Prompts:       flowtest.MustTestPrompts(t),
		TrajectoryDir: trajDir,
		TriggerBugFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
			triggered = append(triggered, payload)
			return "bug-run-1", nil
		},
		Projects: map[string]linear.ProjectConfig{
			"polestr": {
				Repo:        "sachin/polestr",
				BaseBranch:  "main",
				GitRemote:   "http://forgejo.test/sachin/polestr.git",
				CodeRunner:  "macos",
				Exploratory: linear.ExploratoryConfig{Enabled: true, MaxBugsPerRun: 5},
			},
		},
	}

	out, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{}, rt)
	if err != nil {
		t.Fatalf("runTestExploratoryDAG: %v", err)
	}
	if len(lin.CreatedIssues) != 4 {
		t.Fatalf("createdIssues len = %d, want 4: %+v", len(lin.CreatedIssues), lin.CreatedIssues)
	}
	// Sorted by severity: critical (triage) -> major (auto_fix) -> minor (noted) -> trivial (triage)
	if lin.CreatedIssues[0].StateName != "Backlog" || !strings.Contains(lin.CreatedIssues[0].Description, "`triage`") || !slices.Equal(lin.CreatedIssues[0].LabelNames, []string{"Bug", "Critical"}) || lin.CreatedIssues[0].Priority != 1 {
		t.Fatalf("critical triage issue = %+v", lin.CreatedIssues[0])
	}
	if lin.CreatedIssues[1].StateName != "Todo" || !slices.Equal(lin.CreatedIssues[1].LabelNames, []string{"Bug", "Major"}) || lin.CreatedIssues[1].Priority != 2 {
		t.Fatalf("major auto_fix issue = %+v", lin.CreatedIssues[1])
	}
	if lin.CreatedIssues[2].StateName != "Backlog" || !strings.Contains(lin.CreatedIssues[2].Description, "`noted`") || !slices.Equal(lin.CreatedIssues[2].LabelNames, []string{"Bug", "Minor"}) || lin.CreatedIssues[2].Priority != 3 {
		t.Fatalf("minor noted issue = %+v", lin.CreatedIssues[2])
	}
	if lin.CreatedIssues[3].StateName != "Backlog" || !strings.Contains(lin.CreatedIssues[3].Description, "`triage`") || !slices.Equal(lin.CreatedIssues[3].LabelNames, []string{"Bug", "Trivial"}) || lin.CreatedIssues[3].Priority != 4 {
		t.Fatalf("trivial triage issue = %+v", lin.CreatedIssues[3])
	}
	if len(triggered) != 1 || !strings.Contains(triggered[0].Title, "Move picker crashes") {
		t.Fatalf("triggered bug-flow = %+v, want only major auto_fix bug", triggered)
	}
	traceJoined := strings.Join(out.Trace, ",")
	for _, want := range []string{"filed:polestr:", "triaged:polestr:", "noted:polestr:"} {
		if !strings.Contains(traceJoined, want) {
			t.Fatalf("Trace = %v, want %q", out.Trace, want)
		}
	}
	if got := loadExploratoryProjectCursor(trajDir, "polestr").LastExploredSHA; got != "sha-new-99" {
		t.Fatalf("cursor = %q, want sha-new-99", got)
	}
}

func TestExploratoryFlow_MinorOnlyBugsSkipTriggerAndTestingEnsure(t *testing.T) {
	lin := &flowtest.FakeLinearClient{
		ProjectTargets: map[string]linear.ProjectTarget{
			"polestr": {TeamID: "team-sac", ProjectID: "proj-polestr"},
		},
	}
	report := exploratoryReport{
		Summary:     "Found only a minor polish issue",
		AreasTested: []string{"Routine tab"},
		Bugs: []exploratoryCandidateBug{
			{
				Title:       "Minor spacing quirk in empty routine banner",
				Severity:    "minor",
				Disposition: "auto_fix",
				Area:        "Routine",
				ReproSteps:  "Delete last move",
				Expected:    "12pt gap",
				Actual:      "8pt gap",
				Evidence:    "screenshot x2",
			},
		},
	}
	macSandbox := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage == "exploratory-checkout" {
				return microvm.Result{ID: "job-clone", State: "completed", Stdout: "HEAD_SHA=sha-minor-1\n"}, nil
			}
			return microvm.Result{
				ID:     "job-explore",
				State:  "completed",
				Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, report))}),
			}, nil
		},
	}
	rt := workflowrt.Runtime{
		Sandbox:       macSandbox,
		MacOSSandbox:  macSandbox,
		Linear:        lin,
		Prompts:       flowtest.MustTestPrompts(t),
		TrajectoryDir: t.TempDir(),
		Projects: map[string]linear.ProjectConfig{
			"polestr": {
				Repo:        "sachin/polestr",
				BaseBranch:  "main",
				GitRemote:   "http://forgejo.test/sachin/polestr.git",
				CodeRunner:  "macos",
				Exploratory: linear.ExploratoryConfig{Enabled: true},
			},
		},
	}

	out, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{}, rt)
	if err != nil {
		t.Fatalf("minor-only run should succeed without TriggerBugFlow: %v", err)
	}
	if len(lin.EnsuredStates) != 0 {
		t.Fatalf("expected 0 EnsureTeamWorkflowState calls for minor-only bugs, got %+v", lin.EnsuredStates)
	}
	if len(lin.CreatedIssues) != 1 || lin.CreatedIssues[0].StateName != "Backlog" || !slices.Equal(lin.CreatedIssues[0].LabelNames, []string{"Bug", "Minor"}) {
		t.Fatalf("unexpected created issues: %+v", lin.CreatedIssues)
	}
	if len(out.Projects[0].FiledIssues) != 1 || out.Projects[0].FiledIssues[0].Disposition != "noted" || out.Projects[0].FiledIssues[0].BugFlowRunID != "" {
		t.Fatalf("unexpected FiledIssues: %+v", out.Projects[0].FiledIssues)
	}
}
