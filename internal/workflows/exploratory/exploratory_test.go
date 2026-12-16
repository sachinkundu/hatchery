package exploratory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func runTestExploratoryDAG(
	ctx *flowtest.FakeDurableContext,
	in workflowrt.ExploratoryFlowInput,
	rt workflowrt.Runtime,
) (exploratoryFlowState, error) {
	state, err := handleVerifyTesting(ctx, in, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentQueue = []any{state}
	return handleExploreAndFile(ctx, in, nil, rt)
}

func testExploratoryProjectConfig() linear.ProjectConfig {
	return linear.ProjectConfig{
		GitProvider:   "forgejo",
		GitRemote:     "https://forgejo.local/sachin/hatchery-test.git",
		VMGitRemote:   "http://10.200.0.1:3000/sachin/hatchery-test.git",
		Repo:          "sachin/hatchery-test",
		BaseBranch:    "main",
		BotUsername:   "hatchery-bot",
		GitAuthor:     linear.GitAuthorConfig{Name: "Hatchery Bot", Email: "bot@hatchery.local"},
		CodeRunner:    "firecracker",
		CIMode:        "forge",
		SetupCommand:  "go mod download",
		VerifyCommand: "make check",
		Exploratory: linear.ExploratoryConfig{
			Enabled:        true,
			MaxBugsPerRun:  3,
			MaxFixAttempts: 2,
			ExploreCommand: "go test ./...",
			FocusHints:     "CLI flag parsing and webhook handlers",
		},
	}
}

func TestExploratoryCronAndRegistration(t *testing.T) {
	cases := []struct {
		raw     string
		want    string
		enabled bool
	}{
		{raw: "", want: "0 2 * * *", enabled: true},
		{raw: "   ", want: "0 2 * * *", enabled: true},
		{raw: "30 4 * * *", want: "30 4 * * *", enabled: true},
		{raw: "off", want: "", enabled: false},
		{raw: "OFF", want: "", enabled: false},
		{raw: "disabled", want: "", enabled: false},
		{raw: "  Disabled ", want: "", enabled: false},
		{raw: "none", want: "", enabled: false},
	}
	for _, tc := range cases {
		got, enabled := resolveExploratoryCron(tc.raw)
		if got != tc.want || enabled != tc.enabled {
			t.Fatalf("resolveExploratoryCron(%q) = (%q, %v), want (%q, %v)", tc.raw, got, enabled, tc.want, tc.enabled)
		}
	}

	conc := exploratoryFlowConcurrency()
	if conc.Expression != "'exploratory-flow'" {
		t.Fatalf("Expression = %q, want 'exploratory-flow'", conc.Expression)
	}
	if conc.MaxRuns == nil || *conc.MaxRuns != 1 {
		t.Fatalf("MaxRuns = %v, want 1", conc.MaxRuns)
	}
	if conc.LimitStrategy == nil || *conc.LimitStrategy != hatchet.GroupRoundRobin {
		t.Fatalf("LimitStrategy = %v, want GroupRoundRobin", conc.LimitStrategy)
	}

	client := flowtest.NewTestHatchetClient(t)
	t.Setenv(exploratoryCronEnv, "0 2 * * *")
	if wf := Register(client, workflowrt.Runtime{}); wf == nil {
		t.Fatal("expected non-nil workflow with cron enabled")
	}
	t.Setenv(exploratoryCronEnv, "off")
	if wf := Register(client, workflowrt.Runtime{}); wf == nil {
		t.Fatal("expected non-nil workflow with cron disabled")
	}
}

func TestExploratoryVerifyZeroTestingIssuesFastPath(t *testing.T) {
	lin := &flowtest.FakeLinearClient{
		ProjectIssuesFn: func(filter linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
			if slices.Equal(filter.StateNames, []string{"Testing"}) {
				return nil, nil
			}
			return nil, nil
		},
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("expected ZERO sandbox calls on 0-Testing fast path + SkipExplore, got %q", call.Stage)
			return microvm.Result{}, nil
		},
	}
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Linear:   lin,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: map[string]linear.ProjectConfig{"hatchery-test": testExploratoryProjectConfig()},
	}
	ctx := &flowtest.FakeDurableContext{}
	state, err := runTestExploratoryDAG(ctx, workflowrt.ExploratoryFlowInput{SkipExplore: true}, rt)
	if err != nil {
		t.Fatalf("runTestExploratoryDAG: %v", err)
	}
	if len(sb.Calls) != 0 {
		t.Fatalf("sandbox calls = %d, want 0", len(sb.Calls))
	}
	if len(state.Projects) != 1 || state.Projects[0].TestingCount != 0 {
		t.Fatalf("unexpected project state: %+v", state.Projects)
	}
	if !slices.ContainsFunc(ctx.Logs, func(msg string) bool {
		return strings.Contains(msg, "[exploratory] hatchery-test: 0 issues in Testing; skipping verification VM")
	}) {
		t.Fatalf("expected 0-Testing fast path log in %v", ctx.Logs)
	}
}

func TestExploratoryVerifyPassedAndWorkspaceReuse(t *testing.T) {
	lin := &flowtest.FakeLinearClient{
		ProjectIssuesFn: func(filter linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
			if slices.Equal(filter.StateNames, []string{"Testing"}) {
				return []linear.Issue{{
					ID:          "uuid-201",
					Identifier:  "SAC-201",
					Title:       "Panic on empty config path",
					Description: "LoadConfig(\"\") panics instead of returning error",
				}}, nil
			}
			return nil, nil
		},
		CommentsByIssue: map[string][]linear.Comment{
			"SAC-201": {
				{ID: "c1", Body: "Initial investigation note", CreatedAt: "2026-12-07T01:00:00Z"},
				{
					ID:        "c2",
					Body:      "## Bug Fix Completion Report\n\n- **Root Cause:** Missing empty path guard in LoadConfig",
					CreatedAt: "2026-12-07T02:00:00Z",
					BotActor:  &linear.Actor{ID: "bot-1", Name: "Hatchery Concluder"},
				},
			},
		},
	}

	var stages []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.Stage)
			id := fmt.Sprintf("ws-%s-%d", call.Stage, len(stages))
			switch call.Stage {
			case "exploratory-checkout":
				if !strings.Contains(call.Req.Command, "http://10.200.0.1:3000/sachin/hatchery-test.git") ||
					!strings.Contains(call.Req.Command, "go mod download") {
					t.Fatalf("unexpected checkout command:\n%s", call.Req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=abc9999\n"}, nil
			case "verify-testing":
				if call.Req.ResumeFrom != "ws-exploratory-checkout-1" {
					t.Fatalf("verify-testing ResumeFrom = %q", call.Req.ResumeFrom)
				}
				prompt := flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
				if !strings.Contains(prompt, "SAC-201") ||
					!strings.Contains(prompt, `"fix_attempts":1`) ||
					!strings.Contains(prompt, "Missing empty path guard in LoadConfig") ||
					!strings.Contains(prompt, "abc9999") {
					t.Fatalf("verify-testing prompt missing expected context:\n%s", prompt)
				}
				batch := bugVerifyBatch{
					Results: []bugVerifyResult{{
						IssueID:  "SAC-201",
						Status:   "verified",
						Summary:  "Confirmed empty and whitespace paths return clean validation error",
						Evidence: "go test -run TestLoadConfigEmpty ./... -> PASS",
					}},
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, batch))}),
				}, nil
			case "exploratory-clean":
				if call.Req.ResumeFrom != "ws-verify-testing-2" {
					t.Fatalf("exploratory-clean must resume verify-testing workspace, got %q", call.Req.ResumeFrom)
				}
				if !strings.Contains(call.Req.Command, "git reset --hard") || !strings.Contains(call.Req.Command, "git clean -fd") {
					t.Fatalf("unexpected clean command:\n%s", call.Req.Command)
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=abc9999\n"}, nil
			case "explore":
				if call.Req.ResumeFrom != "ws-exploratory-clean-3" {
					t.Fatalf("explore ResumeFrom = %q, want ws-exploratory-clean-3", call.Req.ResumeFrom)
				}
				rep := exploratoryReport{
					Summary:     "Repository healthy; no reproducible defects found",
					AreasTested: []string{"config loader", "CLI flags"},
					Bugs:        []exploratoryCandidateBug{},
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "```json\n" + flowtest.MustJSON(t, rep) + "\n```"}),
				}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	var triggered []linear.TriggerPayload
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Linear:   lin,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: map[string]linear.ProjectConfig{"hatchery-test": testExploratoryProjectConfig()},
		TriggerBugFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
			triggered = append(triggered, payload)
			return "unexpected-run", nil
		},
	}

	ctx := &flowtest.FakeDurableContext{}
	state, err := runTestExploratoryDAG(ctx, workflowrt.ExploratoryFlowInput{}, rt)
	if err != nil {
		t.Fatalf("runTestExploratoryDAG: %v", err)
	}
	wantStages := []string{"exploratory-checkout", "verify-testing", "exploratory-clean", "explore"}
	if !slices.Equal(stages, wantStages) {
		t.Fatalf("stages = %v, want %v", stages, wantStages)
	}
	if len(triggered) != 0 {
		t.Fatalf("expected 0 bug-flow triggers, got %d", len(triggered))
	}
	if len(lin.Moves) != 1 {
		t.Fatalf("moves = %+v, want 1 Done move", lin.Moves)
	}
	mv := lin.Moves[0]
	if mv.IssueID != "SAC-201" || mv.State != "Done" || mv.Comment.CreateAsUser != "Hatchery QA" {
		t.Fatalf("unexpected move: %+v", mv)
	}
	if !strings.Contains(mv.Comment.Body, "`main` @ `abc9999`") ||
		!strings.Contains(mv.Comment.Body, "TestLoadConfigEmpty") {
		t.Fatalf("Done comment missing SHA or evidence:\n%s", mv.Comment.Body)
	}
	ps := state.Projects[0]
	if ps.VerifiedCount != 1 || ps.ReopenedCount != 0 || ps.EscalatedCount != 0 {
		t.Fatalf("unexpected counts: %+v", ps)
	}
	if !slices.Equal(ps.AreasTested, []string{"config loader", "CLI flags"}) {
		t.Fatalf("AreasTested = %v", ps.AreasTested)
	}
}

func TestExploratoryVerifyFailedAttempt1ReopensAndTriggersBugFlow(t *testing.T) {
	testIssue := linear.Issue{
		ID:          "uuid-202",
		Identifier:  "SAC-202",
		Title:       "Whitespace-only config path bypasses validation",
		Description: "LoadConfig(\"   \") still panics",
	}
	lin := &flowtest.FakeLinearClient{
		ProjectIssuesFn: func(_ linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
			return []linear.Issue{testIssue}, nil
		},
		CommentsByIssue: map[string][]linear.Comment{
			"SAC-202": {
				{ID: "c1", Body: "Root Cause: checked len==0 without TrimSpace; moved to Testing", CreatedAt: "2026-12-07T03:00:00Z"},
			},
		},
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage == "exploratory-checkout" {
				return microvm.Result{ID: "ws-1", State: "completed", Stdout: "HEAD_SHA=def1234\n"}, nil
			}
			batch := bugVerifyBatch{
				Results: []bugVerifyResult{{
					IssueID:  "SAC-202",
					Status:   "failed",
					Summary:  "Whitespace-only string still triggers nil dereference",
					Evidence: "LoadConfig(\"   \") panicked at config.go:42",
				}},
			}
			return microvm.Result{
				ID:     "ws-2",
				State:  "completed",
				Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, batch)}),
			}, nil
		},
	}

	var triggered []linear.TriggerPayload
	cfg := testExploratoryProjectConfig()
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Linear:   lin,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: map[string]linear.ProjectConfig{"hatchery-test": cfg},
		TriggerBugFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
			triggered = append(triggered, payload)
			return "bug-run-202", nil
		},
	}

	state, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{SkipExplore: true}, rt)
	if err != nil {
		t.Fatalf("runTestExploratoryDAG: %v", err)
	}
	if len(lin.Moves) != 1 {
		t.Fatalf("moves = %+v, want 1 Todo move", lin.Moves)
	}
	mv := lin.Moves[0]
	if mv.IssueID != "SAC-202" || mv.State != "Todo" || mv.Comment.CreateAsUser != "Hatchery QA" {
		t.Fatalf("unexpected reopen move: %+v", mv)
	}
	if !strings.Contains(mv.Comment.Body, verifyFailedMarker) ||
		!strings.Contains(mv.Comment.Body, "`main` @ `def1234`") ||
		!strings.Contains(mv.Comment.Body, "config.go:42") {
		t.Fatalf("reopen comment missing marker or evidence:\n%s", mv.Comment.Body)
	}

	if len(triggered) != 1 {
		t.Fatalf("triggered = %d, want 1", len(triggered))
	}
	got := triggered[0]
	if got.IssueID != "SAC-202" || got.Title != testIssue.Title || got.Repo != cfg.Repo ||
		!got.WaitForHuman || got.AutoMerge == nil || !*got.AutoMerge ||
		got.VMGitRemote != cfg.VMGitRemote || got.VerifyCommand != cfg.VerifyCommand {
		t.Fatalf("unexpected reopened bug-flow payload: %+v", got)
	}
	ps := state.Projects[0]
	if ps.ReopenedCount != 1 || len(ps.ReopenedIssues) != 1 || ps.ReopenedIssues[0].BugFlowRunID != "bug-run-202" {
		t.Fatalf("unexpected project reopen state: %+v", ps)
	}
}

func TestExploratoryVerifyFailedAttempt2EscalatesNeedsHumanWithoutTrigger(t *testing.T) {
	lin := &flowtest.FakeLinearClient{
		ProjectIssuesFn: func(_ linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
			return []linear.Issue{{
				ID:          "uuid-203",
				Identifier:  "SAC-203",
				Title:       "Tab character in config path panics",
				Description: "LoadConfig(\"\\t\") panics",
			}}, nil
		},
		CommentsByIssue: map[string][]linear.Comment{
			"SAC-203": {
				{
					ID:        "c1",
					Body:      verifyFailedMarker + "\n## QA Verification Failed — attempt 1",
					CreatedAt: "2026-12-06T02:00:00Z",
				},
				{
					ID:        "c2",
					Body:      "## Bug Fix Completion Report\n\n- **Root Cause:** Added space check in attempt 2",
					CreatedAt: "2026-12-07T01:00:00Z",
					User:      &linear.Actor{ID: "app-1", Name: "Hatchery Concluder"},
				},
			},
		},
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage == "exploratory-checkout" {
				return microvm.Result{ID: "ws-1", State: "completed", Stdout: "HEAD_SHA=fed5678\n"}, nil
			}
			prompt := flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
			if !strings.Contains(prompt, `"fix_attempts":2`) ||
				!strings.Contains(prompt, "Added space check in attempt 2") {
				t.Fatalf("expected fix_attempts=2 and latest Concluder report in prompt:\n%s", prompt)
			}
			batch := bugVerifyBatch{
				Results: []bugVerifyResult{{
					IssueID:  "SAC-203",
					Status:   "failed",
					Summary:  "Tab character still bypasses ASCII space check",
					Evidence: "LoadConfig(\"\\t\") panicked at config.go:45",
				}},
			}
			return microvm.Result{
				ID:     "ws-2",
				State:  "completed",
				Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, batch)}),
			}, nil
		},
	}

	triggerCalled := false
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Linear:   lin,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: map[string]linear.ProjectConfig{"hatchery-test": testExploratoryProjectConfig()},
		TriggerBugFlow: func(_ context.Context, _ linear.TriggerPayload) (string, error) {
			triggerCalled = true
			return "should-not-run", nil
		},
	}

	state, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{SkipExplore: true}, rt)
	if err != nil {
		t.Fatalf("runTestExploratoryDAG: %v", err)
	}
	if triggerCalled {
		t.Fatal("expected triggerBugFlow NOT to be called when MaxFixAttempts is reached")
	}
	if len(lin.Moves) != 1 {
		t.Fatalf("moves = %+v, want 1 Needs Human move", lin.Moves)
	}
	mv := lin.Moves[0]
	if mv.IssueID != "SAC-203" || mv.State != "Needs Human" || mv.Comment.CreateAsUser != "Hatchery QA" {
		t.Fatalf("unexpected escalation move: %+v", mv)
	}
	if !strings.Contains(mv.Comment.Body, verifyFailedMarker) ||
		!strings.Contains(mv.Comment.Body, "2 consecutive verification cycles") {
		t.Fatalf("escalation comment missing marker or attempt count:\n%s", mv.Comment.Body)
	}
	if state.Projects[0].EscalatedCount != 1 || state.Projects[0].ReopenedCount != 0 {
		t.Fatalf("unexpected counts: %+v", state.Projects[0])
	}
}

func TestExploratoryExploreAndFileFilteringSortingDedupAndDispatch(t *testing.T) {
	fixedNow := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	existing := []linear.Issue{
		{
			ID:          "uuid-100",
			Identifier:  "SAC-100",
			Title:       "Nil pointer dereference on empty batch",
			Description: "Known open bug",
			State:       linear.WorkflowState{Name: "In Progress"},
		},
		{
			ID:          "uuid-101",
			Identifier:  "SAC-101",
			Title:       "Webhook timestamp replay window off by one",
			Description: "Recently fixed bug",
			State:       linear.WorkflowState{Name: "Done"},
		},
	}
	lin := &flowtest.FakeLinearClient{
		ProjectIssuesFn: func(filter linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
			if slices.Equal(filter.StateNames, []string{"Testing"}) {
				return nil, nil
			}
			return existing, nil
		},
	}

	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "exploratory-checkout":
				return microvm.Result{ID: "ws-exp-1", State: "completed", Stdout: "HEAD_SHA=9988776\n"}, nil
			case "explore":
				if call.Req.Model != "qa-custom-model" {
					t.Fatalf("explore model = %q, want qa-custom-model", call.Req.Model)
				}
				prompt := flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
				if !strings.Contains(prompt, "SAC-100") ||
					!strings.Contains(prompt, "SAC-101") ||
					!strings.Contains(prompt, "CLI flag parsing and webhook handlers") ||
					!strings.Contains(prompt, "Maximum bugs to report: 3.") {
					t.Fatalf("explore prompt missing expected deduplication/focus context:\n%s", prompt)
				}
				rep := exploratoryReport{
					Summary:     "Probed CLI, stream parser, runner, and webhook verification",
					AreasTested: []string{"webhook", "trajectory", "runner"},
					Bugs: []exploratoryCandidateBug{
						{Title: "   ", Severity: "critical", Area: "cli", ReproSteps: "run app", Expected: "ok", Actual: "crash", Evidence: "log"},
						{Title: "Missing repro steps bug", Severity: "critical", Area: "cli", ReproSteps: "  \n ", Expected: "ok", Actual: "err", Evidence: "log"},
						{Title: "  nil-pointer dereference on empty batch! ", Severity: "critical", Area: "worker", ReproSteps: "call ProcessBatch(nil)", Expected: "no panic", Actual: "panic", Evidence: "stack"},
						{Title: "[Bug] Webhook timestamp replay window off by one in linear/webhook.go", Severity: "critical", Area: "linear", ReproSteps: "send boundary ts", Expected: "accept", Actual: "reject", Evidence: "401"},
						{Title: "Minor CLI usage alignment glitch", Severity: "trivial", Area: "cli", ReproSteps: "hatchery --help", Expected: "aligned", Actual: "misaligned", Evidence: "stdout"},
						{Title: "Timeout duration truncated on sub-second values", Severity: "minor", Area: "config", ReproSteps: "set timeout=500ms", Expected: "500ms", Actual: "0s", Evidence: "parsed=0s"},
						{Title: "Stream parser drops final line without trailing newline", Severity: "major", Area: "trajectory", ReproSteps: "feed NDJSON without EOF newline", Expected: "parsed", Actual: "dropped", Evidence: "steps=0"},
						{Title: "stream parser drops final line without trailing newline!", Severity: "minor", Area: "trajectory", ReproSteps: "duplicate in batch", Expected: "parsed", Actual: "dropped", Evidence: "dup"},
						{
							Title:          "Sandbox runner leaks file descriptor on failed VM boot",
							Severity:       "critical",
							Area:           "microvm",
							ReproSteps:     "1. Trigger boot error\n2. Check /proc/self/fd",
							Expected:       "TAP fd closed on error",
							Actual:         "TAP fd remains open",
							Evidence:       "lsof showed leaked /dev/net/tun fd 14",
							SuspectedFiles: []string{"cmd/hatchery-runner/main.go", "internal/microvm/client.go"},
						},
					},
				}
				return microvm.Result{
					ID:     "ws-exp-2",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, rep))}),
				}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	var triggered []linear.TriggerPayload
	cfg := testExploratoryProjectConfig()
	cfg.Exploratory.MaxBugsPerRun = 5
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Linear:   lin,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: map[string]linear.ProjectConfig{"hatchery-test": cfg},
		NowFn:    func() time.Time { return fixedNow },
		TriggerBugFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
			triggered = append(triggered, payload)
			return fmt.Sprintf("run-%s", strings.ToLower(payload.IssueID)), nil
		},
	}

	state, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{
		MaxBugsOverride: 3,
		Model:           "qa-custom-model",
	}, rt)
	if err != nil {
		t.Fatalf("runTestExploratoryDAG: %v", err)
	}

	// Check dedup filter passed 10 non-closed states and 14-day window.
	if len(lin.ListFilters) != 2 {
		t.Fatalf("listFilters len = %d, want 2", len(lin.ListFilters))
	}
	dedupFilter := lin.ListFilters[1]
	if !slices.Equal(dedupFilter.StateNames, workflowrt.ExploratoryDedupStates) {
		t.Fatalf("dedup StateNames = %v, want %v", dedupFilter.StateNames, workflowrt.ExploratoryDedupStates)
	}
	wantSince := fixedNow.Add(-14 * 24 * time.Hour)
	if dedupFilter.IncludeCompletedSince == nil || !dedupFilter.IncludeCompletedSince.Equal(wantSince) {
		t.Fatalf("IncludeCompletedSince = %v, want %v", dedupFilter.IncludeCompletedSince, wantSince)
	}

	// Verify Testing state bootstrap was called once for team.
	if len(lin.EnsuredStates) != 1 || lin.EnsuredStates[0] != (flowtest.RecordedEnsureState{
		TeamID:    "team-id-1",
		StateName: "Testing",
		StateType: "started",
	}) {
		t.Fatalf("unexpected ensuredStates: %+v", lin.EnsuredStates)
	}

	// Verify top 3 deduplicated bugs sorted by severity (critical -> major -> minor) were created with Bug + Severity labels,
	// with only critical & major routed to Todo and minor noted in Backlog.
	if len(lin.CreatedIssues) != 3 {
		t.Fatalf("createdIssues len = %d, want 3: %+v", len(lin.CreatedIssues), lin.CreatedIssues)
	}
	wantTitles := []string{
		"Sandbox runner leaks file descriptor on failed VM boot",
		"Stream parser drops final line without trailing newline",
		"Timeout duration truncated on sub-second values",
	}
	wantPriorities := []int{1, 2, 3}
	wantStates := []string{"Todo", "Todo", "Backlog"}
	wantLabels := [][]string{
		{"Bug", "Critical"},
		{"Bug", "Major"},
		{"Bug", "Minor"},
	}
	for i, created := range lin.CreatedIssues {
		if created.Title != wantTitles[i] {
			t.Fatalf("createdIssues[%d].Title = %q, want %q", i, created.Title, wantTitles[i])
		}
		if created.Priority != wantPriorities[i] {
			t.Fatalf("createdIssues[%d].Priority = %d, want %d", i, created.Priority, wantPriorities[i])
		}
		if created.StateName != wantStates[i] || !slices.Equal(created.LabelNames, wantLabels[i]) {
			t.Fatalf("createdIssues[%d] state/labels = (%q, %v), want (%q, %v)", i, created.StateName, created.LabelNames, wantStates[i], wantLabels[i])
		}
	}
	firstBody := lin.CreatedIssues[0].Description
	for _, wantSection := range []string{
		"- **Severity:** `critical`",
		"- **Area:** microvm",
		"`cmd/hatchery-runner/main.go`, `internal/microvm/client.go`",
		"- **Discovered on:** `main` @ `9988776`",
		"### Reproduction Steps",
		"### Expected vs. Actual",
		"### Sandbox Evidence",
	} {
		if !strings.Contains(firstBody, wantSection) {
			t.Fatalf("formatted issue body missing %q:\n%s", wantSection, firstBody)
		}
	}
	if !strings.Contains(lin.CreatedIssues[2].Description, "- **Disposition:** `noted` (`minor` severity") {
		t.Fatalf("minor issue body missing noted disposition explanation:\n%s", lin.CreatedIssues[2].Description)
	}

	// Verify triggerBugFlow dispatched ONLY for critical and major bugs (not minor), with WaitForHuman=true and AutoMerge=true.
	if len(triggered) != 2 {
		t.Fatalf("triggered len = %d, want 2 (critical + major only): %+v", len(triggered), triggered)
	}
	for i, trig := range triggered {
		wantID := fmt.Sprintf("SAC-%d", 501+i)
		if trig.IssueID != wantID || trig.Title != wantTitles[i] || !trig.WaitForHuman || trig.AutoMerge == nil || !*trig.AutoMerge {
			t.Fatalf("triggered[%d] = %+v", i, trig)
		}
	}

	ps := state.Projects[0]
	if len(ps.FiledIssues) != 3 ||
		ps.FiledIssues[0].IssueID != "SAC-501" || ps.FiledIssues[0].Severity != "critical" || ps.FiledIssues[0].Disposition != "auto_fix" || ps.FiledIssues[0].BugFlowRunID != "run-sac-501" ||
		ps.FiledIssues[1].IssueID != "SAC-502" || ps.FiledIssues[1].Severity != "major" || ps.FiledIssues[1].Disposition != "auto_fix" || ps.FiledIssues[1].BugFlowRunID != "run-sac-502" ||
		ps.FiledIssues[2].IssueID != "SAC-503" || ps.FiledIssues[2].Severity != "minor" || ps.FiledIssues[2].Disposition != "noted" || ps.FiledIssues[2].BugFlowRunID != "" {
		t.Fatalf("unexpected FiledIssues: %+v", ps.FiledIssues)
	}

	// Verify priority mapping for both critical/major/minor/trivial and legacy high/medium/low severities.
	for sev, wantPrio := range map[string]int{
		"critical": 1,
		"major":    2,
		"high":     2,
		"minor":    3,
		"medium":   3,
		"trivial":  4,
		"low":      4,
		"unknown":  3,
	} {
		if got := workflowrt.MapBugSeverityToLinearPriority(sev); got != wantPrio {
			t.Fatalf("MapBugSeverityToLinearPriority(%q) = %d, want %d", sev, got, wantPrio)
		}
	}
}

func TestExploratoryDryRunZeroMutations(t *testing.T) {
	lin := &flowtest.FakeLinearClient{
		ProjectIssuesFn: func(filter linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
			if slices.Equal(filter.StateNames, []string{"Testing"}) {
				return []linear.Issue{
					{ID: "u1", Identifier: "SAC-301", Title: "Verified issue"},
					{ID: "u2", Identifier: "SAC-302", Title: "Failed issue"},
				}, nil
			}
			return nil, nil
		},
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "exploratory-checkout", "exploratory-clean":
				return microvm.Result{ID: "ws-" + call.Stage, State: "completed", Stdout: "HEAD_SHA=dry1111\n"}, nil
			case "verify-testing":
				batch := bugVerifyBatch{
					Results: []bugVerifyResult{
						{IssueID: "SAC-301", Status: "verified", Summary: "ok", Evidence: "pass"},
						{IssueID: "SAC-302", Status: "failed", Summary: "still broken", Evidence: "fail"},
					},
				}
				return microvm.Result{
					ID:     "ws-verify",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, batch)}),
				}, nil
			case "explore":
				rep := exploratoryReport{
					Summary:     "Dry run found 1 bug",
					AreasTested: []string{"api"},
					Bugs: []exploratoryCandidateBug{{
						Title:      "Unhandled nil body on POST /jobs",
						Severity:   "high",
						Area:       "api",
						ReproSteps: "curl -X POST /jobs",
						Expected:   "400",
						Actual:     "500",
						Evidence:   "HTTP 500",
					}},
				}
				return microvm.Result{
					ID:     "ws-explore",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, rep)}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	triggerCalls := 0
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Linear:   lin,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: map[string]linear.ProjectConfig{"hatchery-test": testExploratoryProjectConfig()},
		TriggerBugFlow: func(_ context.Context, _ linear.TriggerPayload) (string, error) {
			triggerCalls++
			return "dry-run-should-not-trigger", nil
		},
	}

	state, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{DryRun: true}, rt)
	if err != nil {
		t.Fatalf("DryRun DAG failed: %v", err)
	}
	if !state.DryRun || len(state.Projects) != 1 {
		t.Fatalf("unexpected DryRun state: %+v", state)
	}
	ps := state.Projects[0]
	if ps.VerifiedCount != 1 || ps.ReopenedCount != 1 || len(ps.DiscoveredBugs) != 1 || len(ps.FiledIssues) != 0 {
		t.Fatalf("unexpected DryRun project report: %+v", ps)
	}
	if len(lin.Moves) != 0 || len(lin.CreatedIssues) != 0 || len(lin.EnsuredStates) != 0 || len(lin.ResolvedProjs) != 0 {
		t.Fatalf("expected ZERO Linear mutations in DryRun, got moves=%d created=%d ensured=%d resolved=%d",
			len(lin.Moves), len(lin.CreatedIssues), len(lin.EnsuredStates), len(lin.ResolvedProjs))
	}
	if triggerCalls != 0 {
		t.Fatalf("expected ZERO triggerBugFlow calls in DryRun, got %d", triggerCalls)
	}
}

func TestExploratoryProjectSelectionAndMacOSRunnerRouting(t *testing.T) {
	registry := map[string]linear.ProjectConfig{
		"zeta-service": func() linear.ProjectConfig {
			c := testExploratoryProjectConfig()
			c.Repo = "sachin/zeta"
			c.Exploratory.Enabled = true
			return c
		}(),
		"alpha-service": func() linear.ProjectConfig {
			c := testExploratoryProjectConfig()
			c.Repo = "sachin/alpha"
			c.Exploratory.Enabled = true
			return c
		}(),
		"ios-disabled": {
			GitProvider:   "github",
			GitRemote:     "https://github.com/sachin/ios-app.git",
			VMGitRemote:   "http://should-not-use-vm-remote.local/ios-app.git",
			Repo:          "sachin/ios-app",
			BaseBranch:    "develop",
			CodeRunner:    "macos",
			CIMode:        "local",
			SetupCommand:  "tuist install",
			VerifyCommand: "xcodebuild test",
			DeveloperDir:  "/Applications/Xcode.app/Contents/Developer",
			Models:        map[string]string{"exploratory_tester": "ios-qa-model"},
			Exploratory:   linear.ExploratoryConfig{Enabled: false},
		},
	}

	// 1. Scheduled cron selects only enabled projects in deterministic sorted order.
	cronSelected, err := selectExploratoryProjects(registry, nil)
	if err != nil {
		t.Fatalf("selectExploratoryProjects(nil): %v", err)
	}
	if len(cronSelected) != 2 || cronSelected[0].Name != "alpha-service" || cronSelected[1].Name != "zeta-service" {
		t.Fatalf("unexpected cron selection order: %+v", cronSelected)
	}

	// 2. Zero enabled projects returns clean no-op in workflow.
	disabledOnly := map[string]linear.ProjectConfig{"ios-disabled": registry["ios-disabled"]}
	noopState, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{}, workflowrt.Runtime{Projects: disabledOnly})
	if err != nil || len(noopState.Projects) != 0 || !slices.Contains(noopState.Trace, "exploratory:no-projects") {
		t.Fatalf("expected clean no-op when 0 projects enabled, got (%+v, %v)", noopState, err)
	}

	// 3. Unknown manual project and empty registry return clear errors.
	if _, err := selectExploratoryProjects(nil, []string{"ios-disabled"}); err == nil {
		t.Fatal("expected error when registry is empty on manual project request")
	}
	if _, err := selectExploratoryProjects(registry, []string{"nonexistent"}); err == nil {
		t.Fatal("expected error for unknown requested project")
	}

	// 4. Manual trigger runs requested disabled project (case-insensitive, deduplicated) and routes code_runner=macos to macosSandbox.
	linuxSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("expected macos project NOT to call Linux firecracker sandbox, got %q", call.Stage)
			return microvm.Result{}, nil
		},
	}
	macSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "exploratory-checkout":
				if !strings.Contains(call.Req.Command, "https://github.com/sachin/ios-app.git") ||
					strings.Contains(call.Req.Command, "should-not-use-vm-remote") ||
					!strings.Contains(call.Req.Command, "tuist install") {
					t.Fatalf("macos checkout must use GitRemote + SetupCommand:\n%s", call.Req.Command)
				}
				if !slices.Equal(call.Req.Credentials, []string{microvm.CredentialGitHub}) {
					t.Fatalf("expected github credential on macos checkout, got %v", call.Req.Credentials)
				}
				return microvm.Result{ID: "mac-ws-1", State: "completed", Stdout: "HEAD_SHA=ios1234\n"}, nil
			case "explore":
				if call.Req.Model != "ios-qa-model" {
					t.Fatalf("expected project model ios-qa-model, got %q", call.Req.Model)
				}
				rep := exploratoryReport{Summary: "iOS clean", AreasTested: []string{"SwiftUI"}, Bugs: nil}
				return microvm.Result{
					ID:     "mac-ws-2",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, rep)}),
				}, nil
			default:
				t.Fatalf("unexpected macOS stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	rt := workflowrt.Runtime{
		Sandbox:      linuxSB,
		MacOSSandbox: macSB,
		Linear:       &flowtest.FakeLinearClient{},
		Prompts:      flowtest.MustTestPrompts(t),
		Projects:     registry,
	}
	macState, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{
		Projects:   []string{"IOS-DISABLED", "ios-disabled"},
		SkipVerify: true,
	}, rt)
	if err != nil {
		t.Fatalf("macos manual exploratory run failed: %v", err)
	}
	if len(macState.Projects) != 1 || macState.Projects[0].Project != "ios-disabled" || len(macSB.Calls) != 2 {
		t.Fatalf("unexpected macos run result: projects=%+v calls=%d", macState.Projects, len(macSB.Calls))
	}
}

func TestExploratoryRuntimeWiringAndEdgeCases(t *testing.T) {
	// 1. ExistingIssuesJSON stays valid JSON and <= 64 KiB even with hundreds of large issues.
	manyIssues := make([]linear.Issue, 350)
	for i := range manyIssues {
		manyIssues[i] = linear.Issue{
			Identifier:  fmt.Sprintf("SAC-%d", 1000+i),
			Title:       fmt.Sprintf("Issue %d %s", i, strings.Repeat("x", 80)),
			Description: strings.Repeat("detailed bug context ", 40),
			State:       linear.WorkflowState{Name: "Todo"},
		}
	}
	encoded := formatExistingIssuesJSON(manyIssues)
	if len(encoded) > workflowrt.MaxExistingIssuesJSONBytes {
		t.Fatalf("ExistingIssuesJSON size = %d, exceeds 64 KiB (%d)", len(encoded), workflowrt.MaxExistingIssuesJSONBytes)
	}
	var parsedItems []existingIssueDedupItem
	if err := json.Unmarshal([]byte(encoded), &parsedItems); err != nil || len(parsedItems) == 0 {
		t.Fatalf("ExistingIssuesJSON invalid: len=%d err=%v", len(parsedItems), err)
	}

	// 2. JSON line-fallback parsing and error cases for verifier & exploratory outputs.
	lineOut := workflowrt.AgyJSONOutput{
		Status:   "SUCCESS",
		Response: "Agent finished checks\n{\"results\":[{\"issue_id\":\"SAC-1\",\"status\":\"verified\",\"summary\":\"s\",\"evidence\":\"e\"}]}",
	}
	if batch, err := parseAgyBugVerifyBatch(lineOut); err != nil || len(batch.Results) != 1 {
		t.Fatalf("parseAgyBugVerifyBatch line fallback = (%+v, %v)", batch, err)
	}
	if _, err := parseBugVerifyBatch(""); err == nil {
		t.Fatal("expected error on empty verifier batch")
	}
	if _, err := parseBugVerifyBatch(`{"results":[{"issue_id":"SAC-1","status":"bogus","summary":"s","evidence":"e"}]}`); err == nil {
		t.Fatal("expected error on invalid verifier status")
	}
	if _, err := parseExploratoryReport(""); err == nil {
		t.Fatal("expected error on empty exploratory report")
	}
	if _, err := parseExploratoryReport("not-json"); err == nil {
		t.Fatal("expected error on malformed exploratory report")
	}

	// 3. workflowrt.RunExploratoryAgyStep fails fast with actionable message on OAuth auth failure.
	authRT := workflowrt.Runtime{
		Sandbox: &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{
					ID:     "ws-auth",
					State:  "completed",
					Stdout: `{"status":"ERROR","error":"authentication failed or timed out"}`,
				}, nil
			},
		},
	}
	if _, _, err := workflowrt.RunExploratoryAgyStep(&flowtest.FakeDurableContext{}, authRT, workflowrt.AgyStepSpec{
		Stage:  "explore",
		Cycle:  1,
		Prompt: "test",
	}); err == nil || !strings.Contains(err.Error(), "sync-agy-oauth.sh") {
		t.Fatalf("expected fast auth failure error, got %v", err)
	}

	// 4. Standalone handleExploreAndFile without pre-populated parent Projects + error paths.
	standaloneRT := workflowrt.Runtime{
		Sandbox: &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				if call.Stage == "exploratory-checkout" {
					return microvm.Result{ID: "ws-1", State: "completed"}, nil
				}
				rep := exploratoryReport{Summary: "ok", AreasTested: []string{"core"}, Bugs: nil}
				return microvm.Result{ID: "ws-2", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, rep)})}, nil
			},
		},
		Linear:   &flowtest.FakeLinearClient{},
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: map[string]linear.ProjectConfig{"hatchery-test": testExploratoryProjectConfig()},
	}
	standaloneCtx := &flowtest.FakeDurableContext{ParentQueue: []any{exploratoryFlowState{}}}
	if st, err := handleExploreAndFile(standaloneCtx, workflowrt.ExploratoryFlowInput{}, nil, standaloneRT); err != nil || len(st.Projects) != 1 {
		t.Fatalf("standalone handleExploreAndFile = (%+v, %v)", st, err)
	}

	// Missing linear client errors when not skipped.
	noLinRT := workflowrt.Runtime{Projects: map[string]linear.ProjectConfig{"hatchery-test": testExploratoryProjectConfig()}}
	if _, err := handleVerifyTesting(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{}, noLinRT); err == nil {
		t.Fatal("expected error when linear client is nil in verify-testing")
	}

	// 5. workflowrt.NewDevFlowRuntime loads HATCHERY_PROJECTS_FILE and fails cleanly on invalid file.
	projFile := filepath.Join(t.TempDir(), "projects.json")
	rawRegistry := `{
		"hosts": {"forgejo": {"provider": "forgejo", "url": "https://forgejo.local"}},
		"projects": {
			"hatchery-test": {
				"host": "forgejo",
				"repo": "sachin/hatchery-test",
				"exploratory": {"enabled": true, "max_bugs_per_run": 2}
			}
		}
	}`
	if err := os.WriteFile(projFile, []byte(rawRegistry), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHERY_PROMPTS_DIR", "../../../prompts")
	t.Setenv("HATCHERY_PROJECTS_FILE", projFile)
	t.Setenv("FORGEJO_TOKEN", "test-tok")
	t.Setenv("LINEAR_CLIENT_ID", "")
	t.Setenv("LINEAR_CLIENT_SECRET", "")
	client := flowtest.NewTestHatchetClient(t)
	loadedRT, err := workflowrt.NewDevFlowRuntime(client, &http.Client{}, nil)
	if err != nil {
		t.Fatalf("workflowrt.NewDevFlowRuntime with HATCHERY_PROJECTS_FILE: %v", err)
	}
	if len(loadedRT.Projects) != 1 || loadedRT.TriggerBugFlow == nil {
		t.Fatalf("expected loaded project registry and triggerBugFlow, got projects=%d trigger=%v",
			len(loadedRT.Projects), loadedRT.TriggerBugFlow != nil)
	}

	t.Setenv("HATCHERY_PROJECTS_FILE", filepath.Join(t.TempDir(), "missing.json"))
	if _, err := workflowrt.NewDevFlowRuntime(nil, &http.Client{}, nil); err == nil {
		t.Fatal("expected error when HATCHERY_PROJECTS_FILE points to missing file")
	}

	// 5b. loadRuntimeProjects filters projects by HATCHERY_ENV (default prod) so prod crons ignore staging projects.
	mixedProjFile := filepath.Join(t.TempDir(), "projects-mixed.json")
	mixedRaw := `{
		"hosts": {"forgejo": {"provider": "forgejo", "url": "https://forgejo.local"}},
		"projects": {
			"prod-app": {"host": "forgejo", "repo": "sachin/prod-app", "env": "prod", "exploratory": {"enabled": true}},
			"default-prod": {"host": "forgejo", "repo": "sachin/default-prod", "exploratory": {"enabled": true}},
			"staging-app": {"host": "forgejo", "repo": "sachin/staging-app", "env": "staging", "exploratory": {"enabled": true}}
		}
	}`
	if err := os.WriteFile(mixedProjFile, []byte(mixedRaw), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHERY_PROJECTS_FILE", mixedProjFile)
	t.Setenv("HATCHERY_ENV", "")
	prodOnly, err := workflowrt.LoadRuntimeProjects()
	if err != nil {
		t.Fatalf("loadRuntimeProjects(default prod): %v", err)
	}
	if len(prodOnly) != 2 || prodOnly["staging-app"].Repo != "" {
		t.Fatalf("prod worker should skip staging projects, got %+v", prodOnly)
	}
	t.Setenv("HATCHERY_ENV", "staging")
	stagingOnly, err := workflowrt.LoadRuntimeProjects()
	if err != nil {
		t.Fatalf("loadRuntimeProjects(staging): %v", err)
	}
	if len(stagingOnly) != 1 || stagingOnly["staging-app"].Repo != "sachin/staging-app" {
		t.Fatalf("staging worker should keep only staging projects, got %+v", stagingOnly)
	}
	t.Setenv("HATCHERY_ENV", "qa")
	if _, err := workflowrt.LoadRuntimeProjects(); err == nil {
		t.Fatal("expected error for invalid HATCHERY_ENV")
	}
	t.Setenv("HATCHERY_ENV", "")

	// 6. Verify resolveProjectCloneURL error branches.
	if _, err := resolveProjectCloneURL("p", linear.ProjectConfig{CodeRunner: "macos"}); err == nil {
		t.Fatal("expected error for macos project without git_remote")
	}
	if _, err := resolveProjectCloneURL("p", linear.ProjectConfig{}); err == nil {
		t.Fatal("expected error for project without git_remote or vm_git_remote")
	}
	// Parent state read error branch.
	errCtx := &flowtest.FakeDurableContext{ParentErr: errors.New("parent boom")}
	if _, err := handleExploreAndFile(errCtx, workflowrt.ExploratoryFlowInput{}, nil, standaloneRT); err == nil {
		t.Fatal("expected parent output error")
	}
}

func TestExploratoryErrorBranchesAndHelpers(t *testing.T) {
	if formatExistingIssuesJSON(nil) != "[]" {
		t.Fatal("expected empty JSON array for nil issues")
	}
	if formatTestedRef("main", "") != "`main`" {
		t.Fatalf("unexpected formatTestedRef without sha: %q", formatTestedRef("main", ""))
	}
	if bugSeverityRank("unknown") != 4 {
		t.Fatalf("bugSeverityRank(unknown) = %d, want 4", bugSeverityRank("unknown"))
	}
	if _, _, ok := workflowrt.LookupExploratoryProject(map[string]linear.ProjectConfig{"p": {}}, []string{"p"}, "  "); ok {
		t.Fatal("expected empty project name lookup to fail")
	}

	projects := map[string]linear.ProjectConfig{"hatchery-test": testExploratoryProjectConfig()}
	promptsStore := flowtest.MustTestPrompts(t)

	// 1. verify-testing: ListProjectIssues error & ListIssueComments error.
	listErrRT := workflowrt.Runtime{
		Linear: &flowtest.FakeLinearClient{
			ProjectIssuesFn: func(_ linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
				return nil, errors.New("linear api down")
			},
		},
		Projects: projects,
	}
	if _, err := handleVerifyTesting(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{}, listErrRT); err == nil {
		t.Fatal("expected ListProjectIssues error")
	}

	commentErrRT := workflowrt.Runtime{
		Sandbox: &flowtest.FakeSandboxRunner{},
		Linear: &flowtest.FakeLinearClient{
			ProjectIssuesFn: func(_ linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
				return []linear.Issue{{ID: "u1", Identifier: "SAC-1"}}, nil
			},
			ListCommentsErr: errors.New("comments boom"),
		},
		Projects: projects,
	}
	if _, err := handleVerifyTesting(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{}, commentErrRT); err == nil {
		t.Fatal("expected ListIssueComments error")
	}

	// 2. verify-testing: unknown/duplicate issue_id in batch + missing triggerBugFlow + moveErr.
	batchWithDupAndUnknown := bugVerifyBatch{
		Results: []bugVerifyResult{
			{IssueID: "", Status: "verified", Summary: "s", Evidence: "e"},
			{IssueID: "UNKNOWN-99", Status: "verified", Summary: "s", Evidence: "e"},
			{IssueID: "SAC-1", Status: "failed", Summary: "s", Evidence: "e"},
			{IssueID: "SAC-1", Status: "verified", Summary: "dup ignored", Evidence: "e"},
		},
	}
	noTriggerRT := workflowrt.Runtime{
		Sandbox: &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				if call.Stage == "exploratory-checkout" {
					return microvm.Result{ID: "ws-1", State: "completed"}, nil
				}
				return microvm.Result{
					ID:     "ws-2",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, batchWithDupAndUnknown)}),
				}, nil
			},
		},
		Linear: &flowtest.FakeLinearClient{
			ProjectIssuesFn: func(_ linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
				return []linear.Issue{{ID: "u1", Identifier: "SAC-1"}}, nil
			},
		},
		Prompts:  promptsStore,
		Projects: projects,
	}
	if _, err := handleVerifyTesting(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{}, noTriggerRT); err == nil || !strings.Contains(err.Error(), "bug-flow trigger") {
		t.Fatalf("expected missing bug-flow trigger error, got %v", err)
	}

	// 3. explore-and-file: nil linear, unknown parent project, clean failure, resolve/ensure/create/trigger errors.
	parentWithProj := []any{exploratoryFlowState{
		Projects: []exploratoryProjectState{{Project: "hatchery-test", BaseBranch: "main", WorkspaceJobID: "ws-prev"}},
	}}
	if _, err := handleExploreAndFile(&flowtest.FakeDurableContext{ParentQueue: slices.Clone(parentWithProj)}, workflowrt.ExploratoryFlowInput{}, nil, workflowrt.Runtime{Projects: projects}); err == nil {
		t.Fatal("expected nil linear error in explore-and-file")
	}
	badParent := []any{exploratoryFlowState{Projects: []exploratoryProjectState{{Project: "unknown-proj"}}}}
	if _, err := handleExploreAndFile(&flowtest.FakeDurableContext{ParentQueue: badParent}, workflowrt.ExploratoryFlowInput{}, nil, workflowrt.Runtime{Projects: projects}); err == nil {
		t.Fatal("expected unknown project in parent state error")
	}

	cleanFailRT := workflowrt.Runtime{
		Sandbox: &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{}, errors.New("clean failed")
			},
		},
		Linear:   &flowtest.FakeLinearClient{},
		Prompts:  promptsStore,
		Projects: projects,
	}
	if _, err := handleExploreAndFile(&flowtest.FakeDurableContext{ParentQueue: slices.Clone(parentWithProj)}, workflowrt.ExploratoryFlowInput{}, nil, cleanFailRT); err == nil {
		t.Fatal("expected workspace clean failure")
	}

	oneBugReport := exploratoryReport{
		Summary:     "found 1 bug",
		AreasTested: []string{"core"},
		Bugs: []exploratoryCandidateBug{{
			Title:      "Crash on malformed header",
			Severity:   "high",
			Area:       "http",
			ReproSteps: "curl -H bad",
			Expected:   "400",
			Actual:     "panic",
			Evidence:   "stacktrace",
		}},
	}
	goodExploreSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage == "exploratory-clean" || call.Stage == "exploratory-checkout" {
				return microvm.Result{ID: "ws-1", State: "completed"}, nil
			}
			return microvm.Result{
				ID:     "ws-2",
				State:  "completed",
				Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: flowtest.MustJSON(t, oneBugReport)}),
			}, nil
		},
	}

	for _, tc := range []struct {
		name    string
		lin     *flowtest.FakeLinearClient
		trigger workflowrt.BugFlowTriggerFunc
	}{
		{name: "missing-trigger", lin: &flowtest.FakeLinearClient{}, trigger: nil},
		{name: "resolve-err", lin: &flowtest.FakeLinearClient{ResolveProjErr: errors.New("no proj")}, trigger: func(context.Context, linear.TriggerPayload) (string, error) { return "r", nil }},
		{name: "ensure-err", lin: &flowtest.FakeLinearClient{EnsureStateErr: errors.New("no team")}, trigger: func(context.Context, linear.TriggerPayload) (string, error) { return "r", nil }},
		{name: "create-err", lin: &flowtest.FakeLinearClient{CreateErr: errors.New("create fail")}, trigger: func(context.Context, linear.TriggerPayload) (string, error) { return "r", nil }},
		{name: "trigger-err", lin: &flowtest.FakeLinearClient{}, trigger: func(context.Context, linear.TriggerPayload) (string, error) { return "", errors.New("hatchet down") }},
	} {
		rt := workflowrt.Runtime{
			Sandbox:        goodExploreSB,
			Linear:         tc.lin,
			Prompts:        promptsStore,
			Projects:       projects,
			TriggerBugFlow: tc.trigger,
		}
		if _, err := handleExploreAndFile(&flowtest.FakeDurableContext{ParentQueue: slices.Clone(parentWithProj)}, workflowrt.ExploratoryFlowInput{}, nil, rt); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}
}

func TestExploratoryFlow_ProjectRootfsImagePropagation(t *testing.T) {
	const wantImage = "sachin-hatchery-test-1234567890abcdef.ext4"

	cfg := testExploratoryProjectConfig()
	cfg.Dockerfile = "deploy/ci.Dockerfile"

	var triggered []linear.TriggerPayload
	lin := &flowtest.FakeLinearClient{
		ProjectIssuesFn: func(filter linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
			if slices.Equal(filter.StateNames, []string{"Testing"}) {
				return []linear.Issue{{ID: "id-1", Identifier: "SAC-601", Title: "Verify fix"}}, nil
			}
			return nil, nil
		},
		ProjectTargets: map[string]linear.ProjectTarget{
			"hatchery-test": {TeamID: "team-1", ProjectID: "proj-1"},
		},
	}
	sb := &flowtest.FakeSandboxRunner{
		EnsureFn: func(workspaceJobID, repo, dockerfile string) (string, error) {
			if workspaceJobID != "exp-checkout" || repo != cfg.Repo || dockerfile != "deploy/ci.Dockerfile" {
				t.Errorf("unexpected EnsureImage args: (%q, %q, %q)", workspaceJobID, repo, dockerfile)
			}
			return wantImage, nil
		},
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "exploratory-checkout":
				if strings.Contains(call.Req.Command, "go mod download") {
					t.Errorf("exploratory-checkout must defer setup_command when dockerfile is set, got:\n%s", call.Req.Command)
				}
				return microvm.Result{ID: "exp-checkout", State: "completed", Stdout: "HEAD_SHA=abc123\n"}, nil
			case "exploratory-setup":
				if call.Req.Image != wantImage || !strings.Contains(call.Req.Command, "go mod download") || call.Req.ResumeFrom != "exp-checkout" {
					t.Errorf("unexpected exploratory-setup request: %+v", call.Req)
				}
				return microvm.Result{ID: "exp-setup", State: "completed", Stdout: "HEAD_SHA=abc123\n"}, nil
			case "verify-testing":
				return microvm.Result{
					ID:     "exp-verify",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"results":[{"issue_id":"SAC-601","status":"verified","summary":"ok","evidence":"pass"}]}`}),
				}, nil
			case "exploratory-clean":
				return microvm.Result{ID: "exp-clean", State: "completed", Stdout: "HEAD_SHA=abc123\n"}, nil
			case "explore":
				return microvm.Result{
					ID:    "exp-explore",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, exploratoryReport{
							Summary:     "found 1 bug",
							AreasTested: []string{"cli"},
							Bugs: []exploratoryCandidateBug{{
								Title:      "Crash on empty config",
								Severity:   "high",
								Area:       "cli",
								ReproSteps: "run with empty file",
								Expected:   "error",
								Actual:     "panic",
								Evidence:   "trace",
							}},
						}),
					}),
				}, nil
			default:
				t.Fatalf("unexpected exploratory stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Linear:   lin,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: map[string]linear.ProjectConfig{"hatchery-test": cfg},
		TriggerBugFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
			triggered = append(triggered, payload)
			return "bug-run-1", nil
		},
	}

	state, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{}, rt)
	if err != nil {
		t.Fatalf("runTestExploratoryDAG: %v", err)
	}
	if len(state.Projects) != 1 || state.Projects[0].RootfsImage != wantImage {
		t.Fatalf("unexpected exploratory project state: %+v", state.Projects)
	}
	if len(sb.EnsureCalls) != 1 {
		t.Fatalf("expected 1 EnsureImage call, got %+v", sb.EnsureCalls)
	}
	for _, call := range sb.Calls {
		switch call.Stage {
		case "exploratory-checkout":
			if call.Req.Image != "" {
				t.Errorf("exploratory-checkout Image=%q, want empty", call.Req.Image)
			}
		case "exploratory-setup", "verify-testing", "exploratory-clean", "explore":
			if call.Req.Image != wantImage {
				t.Errorf("stage %s Image=%q, want %s", call.Stage, call.Req.Image, wantImage)
			}
		}
	}
	if len(triggered) != 1 || triggered[0].Dockerfile != "deploy/ci.Dockerfile" {
		t.Fatalf("expected bug-flow trigger to propagate Dockerfile, got %+v", triggered)
	}

	// macOS exploratory project skips EnsureImage.
	macCfg := cfg
	macCfg.CodeRunner = "macos"
	macSB := &flowtest.FakeSandboxRunner{
		EnsureFn: func(_, _, _ string) (string, error) {
			t.Fatal("EnsureImage must not be called for macOS exploratory project")
			return "", nil
		},
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Req.Image != "" {
				t.Errorf("macOS stage %s received Image=%q, want empty", call.Stage, call.Req.Image)
			}
			return microvm.Result{ID: "mac-ws", State: "completed", Stdout: "HEAD_SHA=mac1\n"}, nil
		},
	}
	ps := exploratoryProjectState{Project: "ios-app", Repo: macCfg.Repo, BaseBranch: "main", CodeRunner: "macos"}
	if _, err := checkoutExploratoryWorkspace(&flowtest.FakeDurableContext{}, workflowrt.Runtime{MacOSSandbox: macSB}, "ios-app", macCfg, &ps); err != nil {
		t.Fatalf("macOS checkoutExploratoryWorkspace: %v", err)
	}
	if ps.RootfsImage != "" || len(macSB.EnsureCalls) != 0 {
		t.Fatalf("unexpected macOS exploratory state: img=%q ensureCalls=%d", ps.RootfsImage, len(macSB.EnsureCalls))
	}
}

func TestExploratoryFlowDynamicModelHotReloadPrecedenceAndFallback(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := models.DefaultConfig()
	cfg.Envs[models.EnvProd] = models.EnvRouting{
		ActiveProfile: models.ProfileMeliousReviews,
		RoleOverrides: map[string]string{
			models.RoleBugVerifier:       "melious/glm-5.3",
			models.RoleExploratoryTester: "ultra/gemini-4-carbon-high",
		},
	}
	cfg.Envs[models.EnvStaging] = models.EnvRouting{
		ActiveProfile: models.ProfileAllUltra,
		ProjectOverrides: map[string]map[string]string{
			"hatchery-test": {
				models.RoleBugVerifier:       "melious/kimi-k2.7-code",
				models.RoleExploratoryTester: "melious/glm-5.3",
			},
		},
	}
	saved := flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

	runPair := func(rt workflowrt.Runtime, in workflowrt.ExploratoryFlowInput) (string, string) {
		t.Helper()
		var verifyModel, exploreModel string
		lin := &flowtest.FakeLinearClient{
			ProjectIssuesFn: func(filter linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
				if slices.Equal(filter.StateNames, []string{"Testing"}) {
					return []linear.Issue{{ID: "u-1", Identifier: "SAC-630", Title: "Bug"}}, nil
				}
				return nil, nil
			},
		}
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "exploratory-checkout", "exploratory-clean":
					return microvm.Result{ID: "ws-" + call.Stage, State: "completed", Stdout: "HEAD_SHA=abc123\n"}, nil
				case "verify-testing":
					verifyModel = call.Req.Model
					return microvm.Result{
						ID:     "ws-verify",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"results":[{"issue_id":"SAC-630","status":"verified","summary":"ok","evidence":"pass"}]}`}),
					}, nil
				case "explore":
					exploreModel = call.Req.Model
					return microvm.Result{
						ID:     "ws-explore",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"summary":"clean","areas_tested":["cli"],"bugs":[]}`}),
					}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		rt.Sandbox = sb
		rt.Linear = lin
		rt.Prompts = flowtest.MustTestPrompts(t)
		if _, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, in, rt); err != nil {
			t.Fatalf("runTestExploratoryDAG: %v", err)
		}
		return verifyModel, exploreModel
	}

	projCfg := testExploratoryProjectConfig()
	projCfg.Models = map[string]string{
		models.RoleBugVerifier: "ultra/gemini-4-hydrogen-high",
	}
	projects := map[string]linear.ProjectConfig{"hatchery-test": projCfg}

	// Prod run 1: Layer 3 projects.json wins for bug_verifier, Layer 4 role_overrides wins for exploratory_tester.
	prodRT := workflowrt.Runtime{ModelsFile: modelsPath, WorkerEnv: models.EnvProd, Projects: projects}
	v1, e1 := runPair(prodRT, workflowrt.ExploratoryFlowInput{DryRun: true})
	if v1 != "gemini-4-hydrogen-high" || e1 != "gemini-4-carbon-high" {
		t.Fatalf("prod run 1 models = (%q, %q), want (gemini-4-hydrogen-high, gemini-4-carbon-high)", v1, e1)
	}

	// Staging run on same models.json: Layer 2 project_overrides beats Layer 3 projects.json.
	stagingRT := workflowrt.Runtime{ModelsFile: modelsPath, WorkerEnv: models.EnvStaging, Projects: projects}
	vs, es := runPair(stagingRT, workflowrt.ExploratoryFlowInput{DryRun: true})
	if vs != "melious/kimi-k2.7-code" || es != "melious/glm-5.3" {
		t.Fatalf("staging models = (%q, %q), want (melious/kimi-k2.7-code, melious/glm-5.3)", vs, es)
	}

	// Hot-reload on same prodRT: add Layer 2 project_overrides on disk with zero restart.
	prodEnv := cfg.Envs[models.EnvProd]
	prodEnv.ProjectOverrides = map[string]map[string]string{
		"hatchery-test": {
			models.RoleBugVerifier:       "melious/glm-5.3",
			models.RoleExploratoryTester: "melious/kimi-k2.6",
		},
	}
	cfg.Envs[models.EnvProd] = prodEnv
	flowtest.SaveTestModelsConfig(t, modelsPath, cfg, saved.Version)

	v2, e2 := runPair(prodRT, workflowrt.ExploratoryFlowInput{DryRun: true})
	if v2 != "melious/glm-5.3" || e2 != "melious/kimi-k2.6" {
		t.Fatalf("prod run 2 (hot-reload) models = (%q, %q), want (melious/glm-5.3, melious/kimi-k2.6)", v2, e2)
	}

	// Layer 1 payload override beats Layer 2 project_overrides.
	v3, e3 := runPair(prodRT, workflowrt.ExploratoryFlowInput{DryRun: true, Model: "melious/glm-5.3-flash"})
	if v3 != "melious/glm-5.3-flash" || e3 != "melious/glm-5.3-flash" {
		t.Fatalf("payload override models = (%q, %q), want melious/glm-5.3-flash", v3, e3)
	}

	// Missing models.json falls back cleanly to all-ultra defaults.
	missingRT := workflowrt.Runtime{
		ModelsFile: filepath.Join(t.TempDir(), "absent.json"),
		WorkerEnv:  models.EnvProd,
		Projects:   map[string]linear.ProjectConfig{"hatchery-test": testExploratoryProjectConfig()},
	}
	vf, ef := runPair(missingRT, workflowrt.ExploratoryFlowInput{DryRun: true})
	if vf != workflowrt.DefaultDevFlowModel || ef != workflowrt.DefaultDevFlowModel {
		t.Fatalf("missing models.json fallback = (%q, %q), want (%q, %q)", vf, ef, workflowrt.DefaultDevFlowModel, workflowrt.DefaultDevFlowModel)
	}
}

type fakeExploratoryRepoFileReader map[string][]byte

func (m fakeExploratoryRepoFileReader) ReadRepoFile(_ context.Context, _, _, filePath string) ([]byte, bool, error) {
	data, ok := m[filePath]
	return data, ok, nil
}

type recordingExploratoryPromptStore struct {
	base     prompts.Store
	rendered map[prompts.Name]string
}

func (r *recordingExploratoryPromptStore) Render(name prompts.Name, data any) (string, error) {
	out, err := r.base.Render(name, data)
	if err == nil {
		r.rendered[name] = out
	}
	return out, err
}

func TestBuildProjectBugTriggerPayloadForwardsFastVerifyCommandAndPlatform(t *testing.T) {
	cfg := linear.ProjectConfig{
		GitProvider:       "forgejo",
		GitRemote:         "https://forgejo.local/sachin/polestr.git",
		Repo:              "sachin/polestr",
		BaseBranch:        "main",
		Platform:          linear.PlatformIOS,
		CodeRunner:        "macos",
		CIMode:            "forge",
		SetupCommand:      "make generate",
		VerifyCommand:     "make check",
		FastVerifyCommand: "make check-fast",
		DeveloperDir:      "/Applications/Xcode.app/Contents/Developer",
	}
	issue := linear.Issue{Identifier: "SAC-701", Title: "Crash on timeline scroll"}
	payload := buildProjectBugTriggerPayload(cfg, issue)
	if payload.Platform != linear.PlatformIOS {
		t.Fatalf("Platform = %q, want ios", payload.Platform)
	}
	if payload.FastVerifyCommand != "make check-fast" {
		t.Fatalf("FastVerifyCommand = %q, want make check-fast", payload.FastVerifyCommand)
	}
	if payload.VerifyCommand != "make check" || payload.CIMode != "forge" || payload.CodeRunner != "macos" {
		t.Fatalf("unexpected trigger payload fields: %+v", payload)
	}

	inferredCfg := linear.ProjectConfig{
		Repo:              "sachin/inferred-ios",
		CodeRunner:        "macos",
		FastVerifyCommand: "swift test --filter Fast",
	}
	inferredPayload := buildProjectBugTriggerPayload(inferredCfg, issue)
	if inferredPayload.Platform != linear.PlatformIOS || inferredPayload.FastVerifyCommand != "swift test --filter Fast" {
		t.Fatalf("unexpected inferred trigger payload: platform=%q fast=%q", inferredPayload.Platform, inferredPayload.FastVerifyCommand)
	}
}

func TestExploratoryIOSPlatformPackAndProjectDeltaComposition(t *testing.T) {
	reader := fakeExploratoryRepoFileReader{
		".hatchery/config.yaml":  []byte("fast_verify_command: make check-fast\nfocus_hints:\n  - Check offline persistence\n"),
		".hatchery/agents/qa.md": []byte("EXPLORATORY_REPO_QA_DELTA"),
	}
	promptStore := &recordingExploratoryPromptStore{
		base:     flowtest.MustTestPrompts(t),
		rendered: make(map[prompts.Name]string),
	}
	lin := &flowtest.FakeLinearClient{
		ProjectIssuesFn: func(filter linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
			if slices.Equal(filter.StateNames, []string{"Testing"}) {
				return []linear.Issue{
					{
						ID:          "u-bug-1",
						Identifier:  "SAC-777",
						Title:       "Fix iOS empty state crash",
						Description: "App crashes when deleting last workout",
						State:       linear.WorkflowState{Name: "Testing", Type: "started"},
					},
				}, nil
			}
			return nil, nil
		},
	}
	macSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "exploratory-checkout", "exploratory-clean":
				return microvm.Result{ID: "mac-" + call.Stage, State: "completed", Stdout: "HEAD_SHA=abcd1234\n"}, nil
			case "verify-testing":
				return microvm.Result{
					ID:     "mac-verify",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"results":[{"issue_id":"SAC-777","status":"verified","summary":"Verified fix","evidence":"make check-fast passed"}]}`}),
				}, nil
			case "explore":
				return microvm.Result{
					ID:     "mac-explore",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"summary":"All green","areas_tested":["timeline"],"bugs":[]}`}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		MacOSSandbox: macSB,
		Linear:       lin,
		Prompts:      promptStore,
		RepoFiles:    func(_, _ string) (workflowrt.RepoFileReader, error) { return reader, nil },
		Projects: map[string]linear.ProjectConfig{
			"polestr": {
				Repo:          "sachin/polestr",
				GitRemote:     "https://forgejo.local/sachin/polestr.git",
				BaseBranch:    "main",
				Platform:      linear.PlatformIOS,
				CodeRunner:    "macos",
				CIMode:        "forge",
				SetupCommand:  "make generate",
				VerifyCommand: "make check",
				Exploratory:   linear.ExploratoryConfig{Enabled: true},
			},
		},
	}

	if _, err := runTestExploratoryDAG(&flowtest.FakeDurableContext{}, workflowrt.ExploratoryFlowInput{DryRun: true}, rt); err != nil {
		t.Fatalf("runTestExploratoryDAG: %v", err)
	}

	verifyPrompt := promptStore.rendered[prompts.BugVerifier]
	for _, want := range []string{
		"## Platform Pack Guidance (platform: ios)",
		"iOS Platform Pack — QA Guide",
		"axe",
		"/usr/bin/lockf",
		"-test-timeouts-enabled YES -default-test-execution-time-allowance 60 -maximum-test-execution-time-allowance 90",
		"testing pyramid",
		"make check-fast",
		"<project_delta>\nEXPLORATORY_REPO_QA_DELTA\n</project_delta>",
	} {
		if !strings.Contains(verifyPrompt, want) {
			t.Errorf("iOS bug_verifier prompt missing %q", want)
		}
	}

	explorePrompt := promptStore.rendered[prompts.ExploratoryTester]
	for _, want := range []string{
		"## Platform Pack Guidance (platform: ios)",
		"iOS Platform Pack — QA Guide",
		"axe",
		"/usr/bin/lockf",
		"-test-timeouts-enabled YES -default-test-execution-time-allowance 60 -maximum-test-execution-time-allowance 90",
		"Check offline persistence",
		"<project_delta>\nEXPLORATORY_REPO_QA_DELTA\n</project_delta>",
	} {
		if !strings.Contains(explorePrompt, want) {
			t.Errorf("iOS exploratory_tester prompt missing %q", want)
		}
	}
}
