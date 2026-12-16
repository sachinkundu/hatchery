package compound

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/langfuse"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/packs"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

type fakeLangfuseMiner struct {
	digests []langfuse.FrictionDigest
	err     error
	calls   []langfuse.MineOptions
}

func (f *fakeLangfuseMiner) MineFrictionDigests(_ context.Context, opts langfuse.MineOptions) ([]langfuse.FrictionDigest, error) {
	f.calls = append(f.calls, opts)
	if f.err != nil {
		return nil, f.err
	}
	return f.digests, nil
}

type fakeScorePoster struct {
	scores []langfuse.ScoreInput
}

func (f *fakeScorePoster) PostScore(_ context.Context, in langfuse.ScoreInput) error {
	f.scores = append(f.scores, in)
	return nil
}

func runTestCompoundDAG(ctx *flowtest.FakeDurableContext, in compoundFlowInput, rt workflowrt.Runtime) (compoundFlowState, error) {
	state, err := handleMineTraces(ctx, in, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentQueue = []any{state}
	state, err = handleProposeCompound(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentQueue = []any{state}
	state, err = handleEvalGate(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentQueue = []any{state}
	state, err = handleOpenCompoundPR(ctx, in, nil, rt)
	if err != nil {
		return state, err
	}
	ctx.ParentQueue = []any{state}
	return handleCompoundCIAndFix(ctx, in, nil, rt)
}

func makeTestTarGzB64(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func testCompoundProjectRegistry() map[string]linear.ProjectConfig {
	return map[string]linear.ProjectConfig{
		"hatchery-test": {
			GitProvider: "forgejo",
			GitRemote:   "https://forgejo.local/sachin/hatchery-test.git",
			VMGitRemote: "http://10.200.0.1:3000/sachin/hatchery-test.git",
			Repo:        "sachin/hatchery-test",
			BaseBranch:  "main",
			BotUsername: "hatchery-bot",
			GitAuthor:   linear.GitAuthorConfig{Name: "Hatchery Bot", Email: "bot@hatchery.local"},
			CodeRunner:  "firecracker",
			Compound:    linear.CompoundConfig{Enabled: true},
		},
	}
}

func testActionableDigest(repo string, now time.Time) langfuse.FrictionDigest {
	return langfuse.FrictionDigest{
		Repo:                  repo,
		WindowStart:           now.Add(-24 * time.Hour),
		WindowEnd:             now,
		TotalSessions:         3,
		TotalObservations:     12,
		MinPatternOccurrences: 2,
		ActionRequired:        true,
		Clusters: []langfuse.FrictionCluster{
			{
				Kind:        "tool_error",
				Key:         "tool_error:run_command:go test",
				Title:       "Failing command pattern: go test (run_command)",
				Occurrences: 2,
				Stages:      []string{"fix-bug", "explore"},
				SessionIDs:  []string{"sess-1", "sess-2"},
				IssueIDs:    []string{"SAC-326"},
			},
			{
				Kind:        "ci_failure",
				Key:         "score:ci_first_pass_zero",
				Title:       "CI failed first pass (ci_first_pass == 0)",
				Occurrences: 1,
				Severe:      true,
				Stages:      []string{"ci-and-fix"},
				SessionIDs:  []string{"sess-3"},
				IssueIDs:    []string{"SAC-327"},
			},
		},
	}
}

func TestCompoundCronAndRegistration(t *testing.T) {
	cases := []struct {
		raw     string
		want    string
		enabled bool
	}{
		{raw: "", want: "0 3 * * *", enabled: true},
		{raw: "  ", want: "0 3 * * *", enabled: true},
		{raw: "15 4 * * *", want: "15 4 * * *", enabled: true},
		{raw: "off", want: "", enabled: false},
		{raw: "DISABLED", want: "", enabled: false},
		{raw: "none", want: "", enabled: false},
	}
	for _, tc := range cases {
		got, enabled := resolveCompoundCron(tc.raw)
		if got != tc.want || enabled != tc.enabled {
			t.Fatalf("resolveCompoundCron(%q) = (%q, %v), want (%q, %v)", tc.raw, got, enabled, tc.want, tc.enabled)
		}
	}

	conc := compoundFlowConcurrency()
	if conc.Expression != "'compound-flow'" || conc.MaxRuns == nil || *conc.MaxRuns != 1 || conc.LimitStrategy == nil || *conc.LimitStrategy != hatchet.GroupRoundRobin {
		t.Fatalf("unexpected concurrency: %+v", conc)
	}

	client := flowtest.NewTestHatchetClient(t)
	t.Setenv(compoundCronEnv, "0 3 * * *")
	if wf := Register(client, workflowrt.Runtime{}); wf == nil {
		t.Fatal("expected non-nil workflow with cron enabled")
	}
	t.Setenv(compoundCronEnv, "off")
	if wf := Register(client, workflowrt.Runtime{}); wf == nil {
		t.Fatal("expected non-nil workflow with cron disabled")
	}
}

func TestCompoundNoOpShortCircuit(t *testing.T) {
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	miner := &fakeLangfuseMiner{
		digests: []langfuse.FrictionDigest{
			{Repo: "sachin/hatchery-test", ActionRequired: false, TotalSessions: 1},
		},
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("expected ZERO sandbox calls when ActionRequired=false, got %q", call.Stage)
			return microvm.Result{}, nil
		},
	}
	evalCalled := false
	rt := workflowrt.Runtime{
		Sandbox:       sb,
		Prompts:       flowtest.MustTestPrompts(t),
		Projects:      testCompoundProjectRegistry(),
		LangfuseMiner: miner,
		NowFn:         func() time.Time { return now },
		EvalGate: func(_ context.Context, _ workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			evalCalled = true
			return workflowrt.HarborEvalGateResponse{}, nil
		},
	}

	ctx := &flowtest.FakeDurableContext{}
	state, err := runTestCompoundDAG(ctx, compoundFlowInput{}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundDAG: %v", err)
	}
	if state.ActionRequired || len(state.Targets) != 0 {
		t.Fatalf("expected ActionRequired=false with 0 targets, got %+v", state)
	}
	if len(sb.Calls) != 0 || evalCalled {
		t.Fatalf("expected 0 sandbox calls and evalCalled=false, got %d / %v", len(sb.Calls), evalCalled)
	}
	wantTrace := []string{"mine-traces:no-action", "propose-compound:skipped", "eval-gate:skipped", "open-compound-pr:skipped", "ci-and-fix:skipped"}
	if !slices.Equal(state.Trace, wantTrace) {
		t.Fatalf("trace = %v, want %v", state.Trace, wantTrace)
	}
}

func TestCompoundGuardrailPathAllowlistAndLineBudget(t *testing.T) {
	allowed := []string{
		"AGENTS.md",
		"openspec/config.yaml",
		".agents/skills/go-quality/SKILL.md",
		"prompts/code_reviewer.tmpl",
		"evals/tasks/compound-20261208-lint/task.toml",
		"Makefile",
		".golangci.yml",
		".forgejo/workflows/ci.yml",
	}
	if err := validateCompoundChanges(allowed, 25, 25); err != nil {
		t.Fatalf("expected allowed paths + exact +25 budget to pass, got: %v", err)
	}

	disallowedCases := []string{
		"main.go",
		"internal/langfuse/miner.go",
		"prompts/nested/foo.tmpl",
		"../AGENTS.md",
		"/etc/passwd",
		"README.md",
	}
	for _, p := range disallowedCases {
		err := validateCompoundChanges([]string{"AGENTS.md", p}, 5, 25)
		if err == nil || !strings.Contains(err.Error(), "disallowed file path") {
			t.Fatalf("expected path guardrail rejection for %q, got: %v", p, err)
		}
	}

	if err := validateCompoundChanges([]string{"AGENTS.md"}, 26, 25); err == nil || !strings.Contains(err.Error(), "net line delta +26") {
		t.Fatalf("expected AGENTS.md +26 line budget error, got: %v", err)
	}
	if err := validateCompoundChanges([]string{"AGENTS.md"}, 10, 10); err != nil {
		t.Fatalf("expected custom AGENTS.md +10 line budget to pass, got: %v", err)
	}
	if err := validateCompoundChanges(nil, 0, 25); err == nil {
		t.Fatal("expected empty changedFiles error")
	}
}

func TestCompoundEndToEndPassAndPRRendering(t *testing.T) {
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	baseTar := makeTestTarGzB64(t, map[string]string{"AGENTS.md": "# base\n"})
	candTar := makeTestTarGzB64(t, map[string]string{
		"AGENTS.md": "# base\n- Run make check\n",
		"evals/tasks/compound-20261208-gotest/task.toml": "[metadata]\ntier = \"compound\"\n",
	})

	miner := &fakeLangfuseMiner{digests: []langfuse.FrictionDigest{testActionableDigest("sachin/hatchery-test", now)}}
	scores := &fakeScorePoster{}

	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-checkout":
				return microvm.Result{
					ID:     "ws-cmp-1",
					State:  "completed",
					Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=true\nHEAD_SHA=abc111\n",
				}, nil
			case "propose-compound":
				if call.Req.Model != defaultCompoundModel {
					t.Fatalf("expected default compound model %q, got %q", defaultCompoundModel, call.Req.Model)
				}
				prop := compoundProposal{
					Summary:          "Consolidate go test & lint rules and add regression eval",
					TargetLayer:      "repo_instructions",
					ChangedFiles:     []string{"AGENTS.md", "prompts/ci_fixer.tmpl", "evals/tasks/compound-20261208-gotest/task.toml"},
					RegressionTaskID: "compound-20261208-gotest",
					Rationale:        "Prevents recurring go test failures",
				}
				return microvm.Result{
					ID:     "ws-cmp-2",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))}),
				}, nil
			case "compound-inspect":
				stdout := strings.Join([]string{
					"CHANGED_FILES_START",
					"AGENTS.md",
					"prompts/ci_fixer.tmpl",
					"evals/tasks/compound-20261208-gotest/task.toml",
					"CHANGED_FILES_END",
					"AGENTS_MD_NET_DELTA=8",
					"BASELINE_TAR_B64=" + baseTar,
					"CANDIDATE_TAR_B64=" + candTar,
					"HEAD_SHA=def222",
				}, "\n")
				return microvm.Result{ID: "ws-cmp-3", State: "completed", Stdout: stdout}, nil
			case "compound-push":
				return microvm.Result{ID: "ws-cmp-4", State: "completed", Stdout: "HEAD_SHA=def222\n"}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	fp := &flowtest.FakeForgeProvider{}
	var evalReq workflowrt.HarborEvalGateRequest
	rt := workflowrt.Runtime{
		Sandbox:       sb,
		Prompts:       flowtest.MustTestPrompts(t),
		Projects:      testCompoundProjectRegistry(),
		LangfuseMiner: miner,
		Langfuse:      scores,
		NowFn:         func() time.Time { return now },
		Forge:         func(_, _ string) (forge.Provider, error) { return fp, nil },
		EvalGate: func(_ context.Context, req workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			evalReq = req
			bPass := true
			bRew := 1.0
			cRew := 1.0
			bTok := 1000
			cTok := 1050
			delta := 5.0
			return workflowrt.HarborEvalGateResponse{
				Passed: true,
				Scorecard: workflowrt.HarborScorecard{
					Passed:             true,
					MedianTokenDelta:   5.0,
					MaxTokenDeltaPct:   15.0,
					LangfuseCompareURL: "http://127.0.0.1:8094/project/p1/datasets/d1/compare",
					Tasks: []workflowrt.HarborScorecardTaskRow{
						{
							TaskID:          "tier-a-openspec-propose-routing",
							Tier:            "A",
							Status:          "unchanged",
							BaselinePassed:  &bPass,
							BaselineReward:  &bRew,
							CandidatePassed: true,
							CandidateReward: &cRew,
							BaselineTokens:  &bTok,
							CandidateTokens: &cTok,
							TokenDeltaPct:   &delta,
						},
						{
							TaskID:          "compound-20261208-gotest",
							Tier:            "compound",
							Status:          "new_pass",
							CandidatePassed: true,
							CandidateReward: &cRew,
						},
					},
				},
				ScorecardMD: "## Harbor Evaluation Scorecard: **PASS**\n- **Median Token Delta:** `+5.00%`",
			}, nil
		},
	}

	t.Setenv("HATCHERY_LANGFUSE_UI_URL", "https://homedesktop.tailde98db.ts.net:8455")
	state, err := runTestCompoundDAG(&flowtest.FakeDurableContext{}, compoundFlowInput{}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundDAG: %v", err)
	}
	// prompts/*.tmpl changed + compound-* task added -> tiers A, B, C, compound
	if !slices.Equal(evalReq.Tiers, []string{"A", "B", "C", "compound"}) {
		t.Fatalf("eval tiers = %v, want [A B C compound]", evalReq.Tiers)
	}
	if len(state.Targets) != 1 || !state.Targets[0].EvalPassed || state.Targets[0].PRNumber == 0 || state.Targets[0].PRDraft {
		t.Fatalf("unexpected target state: %+v", state.Targets)
	}
	if len(fp.CreatedPRs) != 1 || fp.MarkReadyCalls != 1 {
		t.Fatalf("expected 1 created + marked-ready PR, got created=%d ready=%d", len(fp.CreatedPRs), fp.MarkReadyCalls)
	}
	pr := fp.CreatedPRs[0]
	if !strings.HasPrefix(pr.Title, "[Compound 2026-12-08]") || pr.Base != "main" || pr.Head != defaultCompoundBranch {
		t.Fatalf("unexpected PR metadata: %+v", pr)
	}
	if len(fp.RequestedReviewers) != 1 || !slices.Equal(fp.RequestedReviewers[0], []string{"sachin"}) {
		t.Fatalf("expected repo-owner fallback reviewer [sachin], got %+v", fp.RequestedReviewers)
	}
	for _, want := range []string{
		"## Why",
		"Prevents recurring go test failures",
		"SAC-326",
		"## Eval Gate: **PASS**",
		"**Pass Rate:** `1/1` -> `2/2` (`0` regressions, `0` exceptions)",
		"**Median Token Delta:** `+5.00%`",
		"**`AGENTS.md` Net Delta:** `+8` lines",
		"https://homedesktop.tailde98db.ts.net:8455/project/p1/datasets/d1/compare",
	} {
		if !strings.Contains(pr.Body, want) {
			t.Errorf("PR body missing %q:\n%s", want, pr.Body)
		}
	}
	for _, unwanted := range []string{
		"Evidence Table",
		"Compounded Artifacts",
		"Changed Files",
		"Per-Task Results",
		"127.0.0.1:8094",
	} {
		if strings.Contains(pr.Body, unwanted) {
			t.Errorf("PR body must not contain dense/loopback %q:\n%s", unwanted, pr.Body)
		}
	}
	if !slices.ContainsFunc(scores.scores, func(s langfuse.ScoreInput) bool {
		return s.Name == langfuse.ScoreCompoundEvalGate && s.Value == 1.0
	}) {
		t.Fatalf("expected compound_eval_gate=1 score, got %+v", scores.scores)
	}
}

func TestCompoundEvalGateRetryAndAbortTransitions(t *testing.T) {
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

	makeHarness := func(passOnAttempt int) (workflowrt.Runtime, *flowtest.FakeForgeProvider, *fakeScorePoster, *int) {
		miner := &fakeLangfuseMiner{digests: []langfuse.FrictionDigest{testActionableDigest("sachin/hatchery-test", now)}}
		scores := &fakeScorePoster{}
		fp := &flowtest.FakeForgeProvider{}
		evalCalls := 0
		var seenEvalFeedback []string

		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "compound-checkout", "compound-retry-prep":
					return microvm.Result{ID: fmt.Sprintf("ws-%s-%d", call.Stage, call.Cycle), State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=abc1\n"}, nil
				case "propose-compound":
					prompt := flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
					seenEvalFeedback = append(seenEvalFeedback, prompt)
					prop := compoundProposal{
						Summary:      "Tighten AGENTS.md verification guidance",
						TargetLayer:  "repo_instructions",
						ChangedFiles: []string{"AGENTS.md"},
						Rationale:    "Fix recurring tool errors",
					}
					return microvm.Result{
						ID:     fmt.Sprintf("ws-prop-%d", call.Cycle),
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))}),
					}, nil
				case "compound-inspect":
					return microvm.Result{
						ID:     fmt.Sprintf("ws-insp-%d", call.Cycle),
						State:  "completed",
						Stdout: "CHANGED_FILES_START\nAGENTS.md\nCHANGED_FILES_END\nAGENTS_MD_NET_DELTA=4\nHEAD_SHA=abc2\n",
					}, nil
				case "compound-push":
					return microvm.Result{ID: "ws-push", State: "completed", Stdout: "HEAD_SHA=abc2\n"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{
			Sandbox:       sb,
			Prompts:       flowtest.MustTestPrompts(t),
			Projects:      testCompoundProjectRegistry(),
			LangfuseMiner: miner,
			Langfuse:      scores,
			NowFn:         func() time.Time { return now },
			Forge:         func(_, _ string) (forge.Provider, error) { return fp, nil },
			EvalGate: func(_ context.Context, req workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
				evalCalls++
				bPass := true
				bRew := 1.0
				bTok := 1000
				cTok := 1040
				cRew := 0.0
				cPass := false
				tokDelta := 22.0
				if passOnAttempt == req.Attempt {
					cRew = 1.0
					cPass = true
					tokDelta = 4.0
				}
				return workflowrt.HarborEvalGateResponse{
					Scorecard: workflowrt.HarborScorecard{
						MedianTokenDelta: tokDelta,
						MaxTokenDeltaPct: 15.0,
						Tasks: []workflowrt.HarborScorecardTaskRow{{
							TaskID:          "tier-b-secret-hygiene",
							Tier:            "B",
							BaselinePassed:  &bPass,
							BaselineReward:  &bRew,
							CandidatePassed: cPass,
							CandidateReward: &cRew,
							BaselineTokens:  &bTok,
							CandidateTokens: &cTok,
						}},
					},
					ScorecardMD: fmt.Sprintf("## Harbor Scorecard attempt %d", req.Attempt),
				}, nil
			},
		}
		return rt, fp, scores, &evalCalls
	}

	t.Run("attempt 1 fails then attempt 2 passes and opens ready PR", func(t *testing.T) {
		rt, fp, scores, evalCalls := makeHarness(2)
		state, err := runTestCompoundDAG(&flowtest.FakeDurableContext{}, compoundFlowInput{}, rt)
		if err != nil {
			t.Fatalf("runTestCompoundDAG: %v", err)
		}
		if *evalCalls != 2 || !state.Targets[0].EvalPassed || state.Targets[0].EvalAttempts != 2 {
			t.Fatalf("expected 2 eval attempts & pass, got calls=%d state=%+v", *evalCalls, state.Targets[0])
		}
		if len(fp.CreatedPRs) != 1 || fp.MarkReadyCalls != 1 {
			t.Fatalf("expected 1 ready PR after retry pass, got created=%d ready=%d", len(fp.CreatedPRs), fp.MarkReadyCalls)
		}
		if !slices.ContainsFunc(scores.scores, func(s langfuse.ScoreInput) bool {
			return s.Name == langfuse.ScoreCompoundEvalGate && s.Value == 1.0
		}) {
			t.Fatalf("expected compound_eval_gate=1 score: %+v", scores.scores)
		}
	})

	t.Run("attempt 2 still fails -> records score 0 and aborts without PR", func(t *testing.T) {
		rt, fp, scores, evalCalls := makeHarness(0)
		state, err := runTestCompoundDAG(&flowtest.FakeDurableContext{}, compoundFlowInput{}, rt)
		if err != nil {
			t.Fatalf("runTestCompoundDAG: %v", err)
		}
		if *evalCalls != 2 || state.Targets[0].EvalPassed {
			t.Fatalf("expected 2 eval attempts & failure, got calls=%d state=%+v", *evalCalls, state.Targets[0])
		}
		if len(fp.CreatedPRs) != 0 {
			t.Fatalf("expected 0 PRs when eval-gate fails and OpenDraftOnFail=false, got %d", len(fp.CreatedPRs))
		}
		if !slices.ContainsFunc(scores.scores, func(s langfuse.ScoreInput) bool {
			return s.Name == langfuse.ScoreCompoundEvalGate && s.Value == 0.0
		}) {
			t.Fatalf("expected compound_eval_gate=0 score: %+v", scores.scores)
		}
	})

	t.Run("open_draft_on_fail opens draft PR without MarkPRReady", func(t *testing.T) {
		rt, fp, _, _ := makeHarness(0)
		state, err := runTestCompoundDAG(&flowtest.FakeDurableContext{}, compoundFlowInput{OpenDraftOnFail: true}, rt)
		if err != nil {
			t.Fatalf("runTestCompoundDAG: %v", err)
		}
		if len(fp.CreatedPRs) != 1 || fp.MarkReadyCalls != 0 || !state.Targets[0].PRDraft {
			t.Fatalf("expected 1 draft PR with 0 MarkPRReady calls, got created=%d ready=%d draft=%v",
				len(fp.CreatedPRs), fp.MarkReadyCalls, state.Targets[0].PRDraft)
		}
	})

	t.Run("dry_run skips push and PR", func(t *testing.T) {
		rt, fp, _, _ := makeHarness(1)
		state, err := runTestCompoundDAG(&flowtest.FakeDurableContext{}, compoundFlowInput{DryRun: true}, rt)
		if err != nil {
			t.Fatalf("runTestCompoundDAG: %v", err)
		}
		if len(fp.CreatedPRs) != 0 || !slices.Contains(state.Trace, "open-compound-pr:sachin/hatchery-test:dry-run") {
			t.Fatalf("expected dry-run skip, got PRs=%d trace=%v", len(fp.CreatedPRs), state.Trace)
		}
	})
}

func TestCompoundLocalHarborCompareAndTarExtraction(t *testing.T) {
	dest := t.TempDir()
	b64 := makeTestTarGzB64(t, map[string]string{
		"AGENTS.md": "# rules\n",
		"../evil":   "ignored",
	})
	if err := extractBase64TarGz(b64, dest); err != nil {
		t.Fatalf("extractBase64TarGz: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "AGENTS.md")); err != nil {
		t.Fatalf("expected AGENTS.md extracted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dest), "evil")); !os.IsNotExist(err) {
		t.Fatalf("path traversal should not extract outside dest")
	}

	evalsDir := t.TempDir()
	jobsDir := filepath.Join(t.TempDir(), "jobs")
	venvBin := filepath.Join(evalsDir, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(evalsDir, "runner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evalsDir, "runner", "run_suite.py"), []byte("# stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakePy := filepath.Join(venvBin, "python")
	script := `#!/bin/sh
set -eu
out_dir=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output-dir) out_dir="$2"; shift 2 ;;
    *) shift ;;
  esac
done
cat > "$out_dir/scorecard.json" <<'EOF'
{"passed":true,"median_token_delta_pct":2.5,"max_token_delta_pct":15.0,"tasks":[{"task_id":"tier-a-openspec-propose-routing","tier":"A","status":"unchanged","baseline_passed":true,"baseline_reward":1.0,"candidate_passed":true,"candidate_reward":1.0}]}
EOF
printf '## Harbor Scorecard: PASS\n' > "$out_dir/scorecard.md"
`
	if err := os.WriteFile(fakePy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	credDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(credDir, "agy-oauth-token"), []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", credDir)
	t.Setenv("HATCHERY_AGY_OAUTH_FILE", "")
	t.Setenv("HATCHERY_EVALS_DIR", evalsDir)
	t.Setenv("HATCHERY_EVALS_JOBS_DIR", jobsDir)

	resp, err := RunLocalHarborCompare(context.Background(), workflowrt.HarborEvalGateRequest{
		RunDate:          "2026-12-08",
		Attempt:          1,
		Repo:             "sachin/hatchery-test",
		Model:            defaultCompoundModel,
		Tiers:            []string{"A"},
		MaxTokenDeltaPct: 15.0,
		BaselineTarB64:   b64,
		CandidateTarB64:  b64,
	})
	if err != nil {
		t.Fatalf("runLocalHarborCompare: %v", err)
	}
	if !resp.Passed || resp.Scorecard.MedianTokenDelta != 2.5 || !strings.Contains(resp.ScorecardMD, "PASS") {
		t.Fatalf("unexpected runLocalHarborCompare response: %+v", resp)
	}
}

func TestCompoundFlowMacOSProjectRunsOnHomedesktopSandbox(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	const vmCloneURL = "http://10.200.0.1:8098/sachin/hatchery-ios-test.git"

	projects := map[string]linear.ProjectConfig{
		"hatchery-ios-test": {
			GitProvider: "forgejo",
			GitRemote:   "https://forgejo.local/sachin/hatchery-ios-test.git",
			VMGitRemote: vmCloneURL,
			Repo:        "sachin/hatchery-ios-test",
			BaseBranch:  "main",
			BotUsername: "hatchery-bot",
			GitAuthor:   linear.GitAuthorConfig{Name: "Hatchery Bot", Email: "bot@hatchery.local"},
			CodeRunner:  "macos",
			Compound:    linear.CompoundConfig{Enabled: true},
		},
	}

	var checkoutCmd string
	var retryCmd string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-checkout":
				checkoutCmd = call.Req.Command
				return microvm.Result{ID: "ws-ios-checkout", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=ios1\n"}, nil
			case "propose-compound":
				prop := compoundProposal{
					Summary:      "Clarify iOS AGENTS.md conventions",
					TargetLayer:  "repo_instructions",
					ChangedFiles: []string{"AGENTS.md"},
					Rationale:    "Avoid recurring friction on iOS project",
				}
				return microvm.Result{
					ID:     "ws-ios-prop",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))}),
				}, nil
			case "compound-inspect":
				return microvm.Result{
					ID:     "ws-ios-insp",
					State:  "completed",
					Stdout: "CHANGED_FILES_START\nAGENTS.md\nCHANGED_FILES_END\nAGENTS_MD_NET_DELTA=2\nHEAD_SHA=ios2\n",
				}, nil
			case "compound-push":
				return microvm.Result{ID: "ws-ios-push", State: "completed", Stdout: "HEAD_SHA=ios2\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	macosFail := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("macosSandbox should not be used by compound-flow (called stage %q)", call.Stage)
			return microvm.Result{}, nil
		},
	}

	fp := &flowtest.FakeForgeProvider{}
	rt := workflowrt.Runtime{
		Sandbox:       sb,
		MacOSSandbox:  macosFail,
		Prompts:       flowtest.MustTestPrompts(t),
		Projects:      projects,
		LangfuseMiner: &fakeLangfuseMiner{digests: []langfuse.FrictionDigest{testActionableDigest("sachin/hatchery-ios-test", now)}},
		Langfuse:      &fakeScorePoster{},
		NowFn:         func() time.Time { return now },
		Forge:         func(_, _ string) (forge.Provider, error) { return fp, nil },
		EvalGate: func(_ context.Context, _ workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			bPass := true
			bRew := 1.0
			cRew := 1.0
			bTok := 800
			cTok := 810
			return workflowrt.HarborEvalGateResponse{
				Scorecard: workflowrt.HarborScorecard{
					MedianTokenDelta: 1.0,
					MaxTokenDeltaPct: 15.0,
					Tasks: []workflowrt.HarborScorecardTaskRow{{
						TaskID:          "tier-a-openspec-propose-routing",
						Tier:            "A",
						BaselinePassed:  &bPass,
						BaselineReward:  &bRew,
						CandidatePassed: true,
						CandidateReward: &cRew,
						BaselineTokens:  &bTok,
						CandidateTokens: &cTok,
					}},
				},
				ScorecardMD: "## Harbor Scorecard PASS",
			}, nil
		},
	}

	state, err := runTestCompoundDAG(&flowtest.FakeDurableContext{}, compoundFlowInput{}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundDAG for macos project: %v", err)
	}
	if len(fp.CreatedPRs) != 1 || !state.Targets[0].EvalPassed {
		t.Fatalf("expected 1 PR and passing eval for macos project, got PRs=%d target=%+v", len(fp.CreatedPRs), state.Targets[0])
	}
	if !strings.Contains(checkoutCmd, vmCloneURL) {
		t.Fatalf("expected checkout command to clone VMGitRemote %q, got:\n%s", vmCloneURL, checkoutCmd)
	}
	if !strings.Contains(checkoutCmd, `${TMPDIR:-/tmp}/hatchery-friction-digest.json`) {
		t.Fatalf("expected portable TMPDIR digest path in checkout command, got:\n%s", checkoutCmd)
	}
	if strings.Contains(checkoutCmd, "/work/.hatchery") || strings.Contains(checkoutCmd, `mkdir -p "/work`) {
		t.Fatalf("checkout command must not hardcode /work path, got:\n%s", checkoutCmd)
	}

	retryCmd = buildCompoundRetryPrepCommand("evals/tasks", []byte(`{"repo":"sachin/hatchery-ios-test"}`))
	if !strings.Contains(retryCmd, `${TMPDIR:-/tmp}/hatchery-friction-digest.json`) || strings.Contains(retryCmd, "/work/.hatchery") {
		t.Fatalf("retry prep command must use portable TMPDIR digest path, got:\n%s", retryCmd)
	}

	// Verify resolveCompoundCloneURL fallback and error branches.
	if got, err := resolveCompoundCloneURL("fallback", linear.ProjectConfig{GitRemote: "https://example.com/repo.git"}); err != nil || got != "https://example.com/repo.git" {
		t.Fatalf("expected GitRemote fallback, got %q err=%v", got, err)
	}
	if _, err := resolveCompoundCloneURL("empty", linear.ProjectConfig{}); err == nil {
		t.Fatal("expected error when both VMGitRemote and GitRemote are empty")
	}

	// Verify nil sandbox error branches on proposeCompoundForTarget and openPRForCompoundTarget.
	nilRT := rt
	nilRT.Sandbox = nil
	target := state.Targets[0]
	if err := proposeCompoundForTarget(&flowtest.FakeDurableContext{}, nilRT, compoundFlowInput{}.withDefaults(), state.RunDate, &target, "", 1); err == nil {
		t.Fatal("expected error when proposeCompoundForTarget has nil sandbox")
	}
	var trace []string
	if err := openPRForCompoundTarget(&flowtest.FakeDurableContext{}, nilRT, compoundFlowInput{}.withDefaults(), state.RunDate, &target, &trace); err == nil {
		t.Fatal("expected error when openPRForCompoundTarget has nil sandbox")
	}
}

func TestCompoundFlow_ProjectRootfsImagePropagation(t *testing.T) {
	const wantImage = "sachin-hatchery-test-9999888877776666.ext4"

	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	projects := testCompoundProjectRegistry()
	cfg := projects["hatchery-test"]
	cfg.Dockerfile = "deploy/ci.Dockerfile"
	projects["hatchery-test"] = cfg

	baseTar := makeTestTarGzB64(t, map[string]string{"AGENTS.md": "# base\n"})
	candTar := makeTestTarGzB64(t, map[string]string{"AGENTS.md": "# base\n- improved\n"})

	evalCalls := 0
	sb := &flowtest.FakeSandboxRunner{
		EnsureFn: func(workspaceJobID, repo, dockerfile string) (string, error) {
			if workspaceJobID != "cmp-checkout" || repo != cfg.Repo || dockerfile != "deploy/ci.Dockerfile" {
				t.Errorf("unexpected EnsureImage args: (%q, %q, %q)", workspaceJobID, repo, dockerfile)
			}
			return wantImage, nil
		},
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-checkout":
				return microvm.Result{ID: "cmp-checkout", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=true\nHEAD_SHA=base01\n"}, nil
			case "compound-retry-prep":
				return microvm.Result{ID: "cmp-retry", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=true\n"}, nil
			case "propose-compound":
				return microvm.Result{
					ID:    fmt.Sprintf("cmp-propose-%d", call.Cycle),
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status:   "SUCCESS",
						Response: `{"summary":"Tighten rule","target_layer":"AGENTS.md","changed_files":["AGENTS.md"],"rationale":"avoid repeated lint error"}`,
					}),
				}, nil
			case "compound-inspect":
				return microvm.Result{
					ID:    fmt.Sprintf("cmp-inspect-%d", call.Cycle),
					State: "completed",
					Stdout: strings.Join([]string{
						"CHANGED_FILES_START",
						"AGENTS.md",
						"CHANGED_FILES_END",
						"AGENTS_MD_NET_DELTA=1",
						"BASELINE_TAR_B64=" + baseTar,
						"CANDIDATE_TAR_B64=" + candTar,
						fmt.Sprintf("HEAD_SHA=cmp%d", call.Cycle),
					}, "\n"),
				}, nil
			case "compound-push":
				return microvm.Result{ID: "cmp-push", State: "completed", Stdout: "HEAD_SHA=cmp2\n"}, nil
			default:
				t.Fatalf("unexpected compound stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	fp := &flowtest.FakeForgeProvider{}
	rt := workflowrt.Runtime{
		Sandbox:       sb,
		Forge:         func(_, _ string) (forge.Provider, error) { return fp, nil },
		Prompts:       flowtest.MustTestPrompts(t),
		Projects:      projects,
		LangfuseMiner: &fakeLangfuseMiner{digests: []langfuse.FrictionDigest{testActionableDigest(cfg.Repo, now)}},
		NowFn:         func() time.Time { return now },
		EvalGate: func(_ context.Context, _ workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			evalCalls++
			bPass := true
			bRew := 1.0
			bTok := 500
			cTok := 520
			if evalCalls == 1 {
				// Fail attempt 1 so attempt 2 exercises compound-retry-prep with target.RootfsImage.
				cRew := 0.0
				return workflowrt.HarborEvalGateResponse{
					Scorecard: workflowrt.HarborScorecard{
						Tasks: []workflowrt.HarborScorecardTaskRow{{
							TaskID:          "tier-a-check",
							Tier:            "A",
							BaselinePassed:  &bPass,
							BaselineReward:  &bRew,
							CandidatePassed: false,
							CandidateReward: &cRew,
							BaselineTokens:  &bTok,
							CandidateTokens: &cTok,
						}},
					},
					ScorecardMD: "## Retry needed",
				}, nil
			}
			cRew := 1.0
			return workflowrt.HarborEvalGateResponse{
				Scorecard: workflowrt.HarborScorecard{
					Tasks: []workflowrt.HarborScorecardTaskRow{{
						TaskID:          "tier-a-check",
						Tier:            "A",
						BaselinePassed:  &bPass,
						BaselineReward:  &bRew,
						CandidatePassed: true,
						CandidateReward: &cRew,
						BaselineTokens:  &bTok,
						CandidateTokens: &cTok,
					}},
				},
				ScorecardMD: "## Pass",
			}, nil
		},
	}

	state, err := runTestCompoundDAG(&flowtest.FakeDurableContext{}, compoundFlowInput{}, rt)
	if err != nil {
		t.Fatalf("runTestCompoundDAG: %v", err)
	}
	if len(state.Targets) != 1 || state.Targets[0].RootfsImage != wantImage || !state.Targets[0].EvalPassed {
		t.Fatalf("unexpected compound target state: %+v", state.Targets)
	}
	if len(sb.EnsureCalls) != 1 {
		t.Fatalf("expected 1 EnsureImage call, got %+v", sb.EnsureCalls)
	}
	for _, call := range sb.Calls {
		switch call.Stage {
		case "compound-checkout":
			if call.Req.Image != "" {
				t.Errorf("compound-checkout Image=%q, want empty", call.Req.Image)
			}
		case "propose-compound", "compound-inspect", "compound-retry-prep", "compound-push":
			if call.Req.Image != wantImage {
				t.Errorf("stage %s cycle %d Image=%q, want %s", call.Stage, call.Cycle, call.Req.Image, wantImage)
			}
		}
	}
}

func TestCompoundFlowDynamicModelHotReloadPrecedenceAndFallback(t *testing.T) {
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	baseTar := makeTestTarGzB64(t, map[string]string{"AGENTS.md": "# base\n"})
	candTar := makeTestTarGzB64(t, map[string]string{"AGENTS.md": "# base\n- Rule\n"})

	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := models.DefaultConfig()
	cfg.Envs[models.EnvProd] = models.EnvRouting{
		ActiveProfile: models.ProfileMeliousReviews,
		RoleOverrides: map[string]string{
			models.RoleCompounder: "ultra/gemini-4-carbon-high",
		},
	}
	cfg.Envs[models.EnvStaging] = models.EnvRouting{
		ActiveProfile: models.ProfileAllUltra,
		ProjectOverrides: map[string]map[string]string{
			"hatchery-test": {models.RoleCompounder: "melious/glm-5.3"},
		},
	}
	saved := flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

	runOnce := func(rt workflowrt.Runtime, in compoundFlowInput) (string, string) {
		t.Helper()
		var proposeModel, evalModel string
		rt.Sandbox = &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "compound-checkout":
					return microvm.Result{ID: "ws-c1", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=true\nHEAD_SHA=aaa111\n"}, nil
				case "propose-compound":
					proposeModel = call.Req.Model
					prop := compoundProposal{Summary: "Rule", TargetLayer: "repo_instructions", ChangedFiles: []string{"AGENTS.md"}}
					return microvm.Result{ID: "ws-c2", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))})}, nil
				case "compound-inspect":
					stdout := strings.Join([]string{
						"CHANGED_FILES_START", "AGENTS.md", "CHANGED_FILES_END",
						"AGENTS_MD_NET_DELTA=1",
						"BASELINE_TAR_B64=" + baseTar,
						"CANDIDATE_TAR_B64=" + candTar,
						"HEAD_SHA=bbb222",
					}, "\n")
					return microvm.Result{ID: "ws-c3", State: "completed", Stdout: stdout}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		rt.Prompts = flowtest.MustTestPrompts(t)
		rt.LangfuseMiner = &fakeLangfuseMiner{digests: []langfuse.FrictionDigest{testActionableDigest("sachin/hatchery-test", now)}}
		rt.NowFn = func() time.Time { return now }
		rt.EvalGate = func(_ context.Context, req workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			evalModel = req.Model
			bPass := true
			bRew := 1.0
			cRew := 1.0
			bTok := 400
			cTok := 410
			return workflowrt.HarborEvalGateResponse{
				Passed: true,
				Scorecard: workflowrt.HarborScorecard{
					Passed: true,
					Tasks:  []workflowrt.HarborScorecardTaskRow{{TaskID: "tier-a-1", Tier: "A", BaselinePassed: &bPass, BaselineReward: &bRew, CandidatePassed: true, CandidateReward: &cRew, BaselineTokens: &bTok, CandidateTokens: &cTok}},
				},
			}, nil
		}
		if _, err := runTestCompoundDAG(&flowtest.FakeDurableContext{}, in, rt); err != nil {
			t.Fatalf("runTestCompoundDAG: %v", err)
		}
		return proposeModel, evalModel
	}

	projects := testCompoundProjectRegistry()
	projCfg := projects["hatchery-test"]
	projCfg.Models = map[string]string{models.RoleCompounder: "ultra/gemini-4-hydrogen-high"}
	projects["hatchery-test"] = projCfg

	// Prod run 1: Layer 3 projects.json beats Layer 4 role_overrides.
	prodRT := workflowrt.Runtime{ModelsFile: modelsPath, WorkerEnv: models.EnvProd, Projects: projects}
	p1, e1 := runOnce(prodRT, compoundFlowInput{DryRun: true})
	if p1 != "gemini-4-hydrogen-high" || e1 != "gemini-4-hydrogen-high" {
		t.Fatalf("prod run 1 models = (%q, %q), want gemini-4-hydrogen-high", p1, e1)
	}

	// Staging run: Layer 2 project_overrides beats Layer 3 projects.json.
	stagingRT := workflowrt.Runtime{ModelsFile: modelsPath, WorkerEnv: models.EnvStaging, Projects: projects}
	ps, es := runOnce(stagingRT, compoundFlowInput{DryRun: true})
	if ps != "melious/glm-5.3" || es != "melious/glm-5.3" {
		t.Fatalf("staging models = (%q, %q), want melious/glm-5.3", ps, es)
	}

	// Hot-reload on same prodRT: add Layer 2 project_overrides on disk with zero restart.
	prodEnv := cfg.Envs[models.EnvProd]
	prodEnv.ProjectOverrides = map[string]map[string]string{
		"hatchery-test": {
			models.RoleCompounder: "melious/kimi-k2.7-code",
		},
	}
	cfg.Envs[models.EnvProd] = prodEnv
	flowtest.SaveTestModelsConfig(t, modelsPath, cfg, saved.Version)

	p2, e2 := runOnce(prodRT, compoundFlowInput{DryRun: true})
	if p2 != "melious/kimi-k2.7-code" || e2 != "melious/kimi-k2.7-code" {
		t.Fatalf("prod run 2 (hot-reload) models = (%q, %q), want melious/kimi-k2.7-code", p2, e2)
	}

	// Layer 1 payload override beats Layer 2 project_overrides.
	p3, e3 := runOnce(prodRT, compoundFlowInput{DryRun: true, Model: "ultra/claude-sonnet-5-5-high"})
	if p3 != "claude-sonnet-5-5-high" || e3 != "claude-sonnet-5-5-high" {
		t.Fatalf("payload override models = (%q, %q), want claude-sonnet-5-5-high", p3, e3)
	}

	// Missing models.json falls back cleanly to all-ultra defaultCompoundModel.
	missingRT := workflowrt.Runtime{
		ModelsFile: filepath.Join(t.TempDir(), "missing.json"),
		WorkerEnv:  models.EnvProd,
		Projects:   testCompoundProjectRegistry(),
	}
	pf, ef := runOnce(missingRT, compoundFlowInput{DryRun: true})
	if pf != defaultCompoundModel || ef != defaultCompoundModel {
		t.Fatalf("missing models.json fallback = (%q, %q), want %q", pf, ef, defaultCompoundModel)
	}
}

func TestCompoundOpenCodeDispatchAndAuthError(t *testing.T) {
	var proposeCall flowtest.RecordedSandboxCall
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			proposeCall = call
			if call.Cycle == 2 {
				return microvm.Result{
					ID:     "ws-comp-401",
					State:  "completed",
					Stdout: `{"type":"error","timestamp":1710000000500,"sessionID":"ses_c401","error":{"name":"APIError","data":{"message":"401 Unauthorized: invalid api key"}}}`,
				}, nil
			}
			propJSON := `{"summary":"Tighten AGENTS.md","target_layer":"repo_instructions","changed_files":["AGENTS.md"],"rationale":"Avoid recurring lint failure"}`
			return microvm.Result{
				ID:    "ws-comp-1",
				State: "completed",
				Stdout: strings.Join([]string{
					`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_comp_1"}`,
					flowtest.MustJSON(t, map[string]any{
						"type":      "text",
						"timestamp": 1710000001000,
						"sessionID": "ses_comp_1",
						"part": map[string]any{
							"id":   "p1",
							"type": "text",
							"text": "Applied fix.\n\n```json\n" + propJSON + "\n```",
						},
					}),
					`{"type":"step_finish","timestamp":1710000001500,"sessionID":"ses_comp_1","part":{"id":"p2","type":"step-finish","reason":"stop","tokens":{"input":300,"output":45}}}`,
				}, "\n"),
			}, nil
		},
	}
	rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}

	_, out, err := runCompoundAgyStep(&flowtest.FakeDurableContext{}, rt, workflowrt.AgyStepSpec{
		Stage:      "propose-compound",
		Cycle:      1,
		Model:      "melious/glm-5.3",
		Mode:       workflowrt.AgyModeAuto,
		Prompt:     "Propose compound improvement",
		JSONSchema: prompts.CompoundProposalSchema,
	})
	if err != nil {
		t.Fatalf("runCompoundAgyStep(melious): %v", err)
	}
	if proposeCall.Req.Model != "melious/glm-5.3" || !slices.Equal(proposeCall.Req.Credentials, []string{microvm.CredentialMelious}) {
		t.Fatalf("unexpected compound req: model=%q creds=%v", proposeCall.Req.Model, proposeCall.Req.Credentials)
	}
	if !strings.Contains(proposeCall.Req.Command, `opencode "$@"`) {
		t.Fatalf("expected opencode command:\n%s", proposeCall.Req.Command)
	}
	if strings.Contains(proposeCall.Req.Command, "--agent reviewer") {
		t.Fatalf("compounder auto step must not pass --agent reviewer:\n%s", proposeCall.Req.Command)
	}
	promptText := flowtest.DecodePromptFromCommand(t, proposeCall.Req.Command)
	if !strings.Contains(promptText, prompts.CompoundProposalSchema) {
		t.Fatalf("compounder opencode prompt missing CompoundProposalSchema:\n%s", promptText)
	}
	prop, err := parseAgyCompoundProposal(out)
	if err != nil || prop.Summary != "Tighten AGENTS.md" || !slices.Equal(prop.ChangedFiles, []string{"AGENTS.md"}) {
		t.Fatalf("parseAgyCompoundProposal = (%+v, %v)", prop, err)
	}

	// Melious 401 surfaces Melious operator guidance rather than agy OAuth script.
	_, _, err = runCompoundAgyStep(&flowtest.FakeDurableContext{}, rt, workflowrt.AgyStepSpec{
		Stage: "propose-compound",
		Cycle: 2,
		Model: "melious/glm-5.3",
		Mode:  workflowrt.AgyModeAuto,
	})
	if err == nil || !strings.Contains(err.Error(), "/etc/hatchery/melious-api-key") || !strings.Contains(err.Error(), "hatchery-melious") {
		t.Fatalf("expected Melious auth guidance error, got: %v", err)
	}
}

func TestCompoundIOSDesignSystemPathAllowlistAndArchiving(t *testing.T) {
	iosEnabled := linear.UIDesignConfig{
		Enabled:          true,
		Platform:         linear.UIPlatformIOS,
		Provider:         linear.UIProviderMobbin,
		DesignSystemPath: "docs/design-system.md",
	}

	gotPath, ok := allowedDesignSystemCompoundPath(iosEnabled)
	if !ok || gotPath != "docs/design-system.md" {
		t.Fatalf("allowedDesignSystemCompoundPath(iosEnabled) = (%q, %v), want (docs/design-system.md, true)", gotPath, ok)
	}

	// Allowlisted DesignSystemPath passes when iOS Mobbin UI design is enabled.
	if err := validateCompoundChangesForProject([]string{"AGENTS.md", "docs/design-system.md"}, 5, 25, iosEnabled); err != nil {
		t.Fatalf("expected iOS DesignSystemPath to be allowed, got: %v", err)
	}
	if err := validateCompoundChangesForProject([]string{"docs/design-system.md"}, 0, 25, iosEnabled); err != nil {
		t.Fatalf("expected standalone iOS DesignSystemPath change to be allowed, got: %v", err)
	}

	// Unlisted files remain rejected even when iOS DesignSystemPath is enabled.
	for _, disallowed := range []string{
		"docs/other.md",
		"docs/design-system.md.bak",
		"../docs/design-system.md",
		"/docs/design-system.md",
		`docs\design-system.md`,
		"Sources/App.swift",
	} {
		err := validateCompoundChangesForProject([]string{disallowed}, 0, 25, iosEnabled)
		if err == nil || !strings.Contains(err.Error(), "disallowed file path") {
			t.Fatalf("expected fail-closed rejection for %q, got: %v", disallowed, err)
		}
	}

	// Enabled non-iOS UIDesign configs ALSO allowlist validated DesignSystemPath via UIDesign.IsEnabled().
	enabledNonIOSConfigs := []struct {
		name string
		cfg  linear.UIDesignConfig
	}{
		{
			name: "web-mobbin",
			cfg: linear.UIDesignConfig{
				Enabled:          true,
				Platform:         "web",
				Provider:         linear.UIProviderMobbin,
				DesignSystemPath: "docs/design-system.md",
			},
		},
		{
			name: "web-empty-provider",
			cfg: linear.UIDesignConfig{
				Enabled:          true,
				Platform:         "web",
				DesignSystemPath: "docs/design-system.md",
			},
		},
		{
			name: "android-custom-provider",
			cfg: linear.UIDesignConfig{
				Enabled:          true,
				Platform:         "android",
				Provider:         "figma",
				DesignSystemPath: "docs/design-system.md",
			},
		},
	}
	for _, tc := range enabledNonIOSConfigs {
		t.Run("enabled-"+tc.name, func(t *testing.T) {
			if p, allowed := allowedDesignSystemCompoundPath(tc.cfg); !allowed || p != "docs/design-system.md" {
				t.Fatalf("expected allowedDesignSystemCompoundPath(%s) = (docs/design-system.md, true), got (%q, %v)", tc.name, p, allowed)
			}
			if err := validateCompoundChangesForProject([]string{"docs/design-system.md"}, 0, 25, tc.cfg); err != nil {
				t.Fatalf("expected enabled config %s to allow docs/design-system.md, got: %v", tc.name, err)
			}
		})
	}

	// Disabled or provider="none" UIDesign configs NEVER allowlist DesignSystemPath.
	disabledConfigs := []struct {
		name string
		cfg  linear.UIDesignConfig
	}{
		{
			name: "zero-value",
			cfg:  linear.UIDesignConfig{},
		},
		{
			name: "disabled-ios",
			cfg: linear.UIDesignConfig{
				Enabled:          false,
				Platform:         linear.UIPlatformIOS,
				Provider:         linear.UIProviderMobbin,
				DesignSystemPath: "docs/design-system.md",
			},
		},
		{
			name: "provider-none",
			cfg: linear.UIDesignConfig{
				Enabled:          true,
				Platform:         linear.UIPlatformIOS,
				Provider:         linear.UIProviderNone,
				DesignSystemPath: "docs/design-system.md",
			},
		},
		{
			name: "platform-web-provider-none",
			cfg: linear.UIDesignConfig{
				Enabled:          true,
				Platform:         "web",
				Provider:         linear.UIProviderNone,
				DesignSystemPath: "docs/design-system.md",
			},
		},
	}
	for _, tc := range disabledConfigs {
		t.Run(tc.name, func(t *testing.T) {
			if p, allowed := allowedDesignSystemCompoundPath(tc.cfg); allowed || p != "" {
				t.Fatalf("expected allowedDesignSystemCompoundPath(%s) = ('', false), got (%q, %v)", tc.name, p, allowed)
			}
			err := validateCompoundChangesForProject([]string{"docs/design-system.md"}, 0, 25, tc.cfg)
			if err == nil || !strings.Contains(err.Error(), "disallowed file path") {
				t.Fatalf("expected disabled/provider-none config %s to reject docs/design-system.md, got: %v", tc.name, err)
			}
		})
	}

	// Fail-closed validation of malformed/unsafe DesignSystemPath values.
	unsafePaths := []string{
		"",
		"   ",
		".",
		"..",
		"../secrets.md",
		"docs/../../etc/passwd",
		"/etc/passwd",
		`docs\design-system.md`,
		".git/config",
		".git",
		".hatchery/design/walkthrough.md",
		".hatchery",
		"docs/bad\x00.md",
	}
	for _, unsafe := range unsafePaths {
		cfg := linear.UIDesignConfig{
			Enabled:          true,
			Platform:         linear.UIPlatformIOS,
			Provider:         linear.UIProviderMobbin,
			DesignSystemPath: unsafe,
		}
		if p, allowed := allowedDesignSystemCompoundPath(cfg); allowed || p != "" {
			t.Fatalf("expected unsafe DesignSystemPath %q to be rejected, got (%q, %v)", unsafe, p, allowed)
		}
	}

	// buildCompoundInspectCommand includes validated DesignSystemPath in baseline & candidate archives,
	// and ignores unsafe paths fail-closed.
	cmdWithDesign := buildCompoundInspectCommand("main", "hatchery/compound-2026-12-10", 1, "docs/design-system.md", "../evil.md")
	if !strings.Contains(cmdWithDesign, "'docs/design-system.md'") {
		t.Fatalf("expected buildCompoundInspectCommand to archive docs/design-system.md, got:\n%s", cmdWithDesign)
	}
	if strings.Contains(cmdWithDesign, "evil.md") {
		t.Fatalf("buildCompoundInspectCommand must reject traversal extraPath, got:\n%s", cmdWithDesign)
	}
	if count := strings.Count(cmdWithDesign, "'docs/design-system.md'"); count < 2 {
		t.Fatalf("expected docs/design-system.md in both baseline ls-tree and candidate copy loop (count=%d):\n%s", count, cmdWithDesign)
	}

	cmdDefault := buildCompoundInspectCommand("main", "hatchery/compound-2026-12-10", 1)
	if strings.Contains(cmdDefault, "design-system.md") {
		t.Fatalf("default buildCompoundInspectCommand should not contain design-system.md:\n%s", cmdDefault)
	}
}

func TestCompoundFlowIOSDesignSystemEndToEndPromptAndInspect(t *testing.T) {
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	baseTar := makeTestTarGzB64(t, map[string]string{
		"AGENTS.md":             "# iOS Rules\n",
		"docs/design-system.md": "# Tokens\n",
	})
	candTar := makeTestTarGzB64(t, map[string]string{
		"AGENTS.md":             "# iOS Rules\n",
		"docs/design-system.md": "# Tokens\n- Avoid raw hex; use Color.surfacePrimary.\n",
	})

	projects := map[string]linear.ProjectConfig{
		"polestr": {
			GitProvider: "forgejo",
			GitRemote:   "https://forgejo.local/sachin/polestr.git",
			VMGitRemote: "http://10.200.0.1:3000/sachin/polestr.git",
			Repo:        "sachin/polestr",
			BaseBranch:  "main",
			BotUsername: "hatchery-bot",
			GitAuthor:   linear.GitAuthorConfig{Name: "Hatchery Bot", Email: "bot@hatchery.local"},
			CodeRunner:  "macos",
			UIDesign: linear.UIDesignConfig{
				Enabled:          true,
				Platform:         linear.UIPlatformIOS,
				Provider:         linear.UIProviderMobbin,
				DesignSystemPath: "docs/design-system.md",
			},
		},
	}

	var seenPrompt string
	var seenInspectCmd string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-checkout":
				return microvm.Result{ID: "ws-pol-1", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=pol1\n"}, nil
			case "propose-compound":
				seenPrompt = flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
				prop := compoundProposal{
					Summary:      "Distill recurring human SwiftUI token feedback into docs/design-system.md",
					TargetLayer:  "repo_instructions",
					ChangedFiles: []string{"docs/design-system.md"},
					Rationale:    "Recurring human_pr_revisions caught raw hex usage",
				}
				return microvm.Result{
					ID:     "ws-pol-2",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))}),
				}, nil
			case "compound-inspect":
				seenInspectCmd = call.Req.Command
				stdout := strings.Join([]string{
					"CHANGED_FILES_START",
					"docs/design-system.md",
					"CHANGED_FILES_END",
					"AGENTS_MD_NET_DELTA=0",
					"BASELINE_TAR_B64=" + baseTar,
					"CANDIDATE_TAR_B64=" + candTar,
					"HEAD_SHA=pol2",
				}, "\n")
				return microvm.Result{ID: "ws-pol-3", State: "completed", Stdout: stdout}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	target := compoundTargetState{
		Project:        "polestr",
		Repo:           "sachin/polestr",
		BaseBranch:     "main",
		CompoundBranch: "hatchery/compound-2026-12-10",
		Digest:         testActionableDigest("sachin/polestr", now),
	}
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: projects,
		NowFn:    func() time.Time { return now },
	}

	if err := proposeCompoundForTarget(&flowtest.FakeDurableContext{}, rt, compoundFlowInput{}.withDefaults(), "2026-12-10", &target, "", 1); err != nil {
		t.Fatalf("proposeCompoundForTarget(polestr): %v", err)
	}
	if !strings.Contains(seenPrompt, "iOS Design-System Taste Compounding (`docs/design-system.md`)") {
		t.Fatalf("compounder prompt missing iOS design-system guidance:\n%s", seenPrompt)
	}
	if !strings.Contains(seenInspectCmd, "'docs/design-system.md'") {
		t.Fatalf("compound-inspect command missing docs/design-system.md archive path:\n%s", seenInspectCmd)
	}
	if !slices.Equal(target.ChangedFiles, []string{"docs/design-system.md"}) {
		t.Fatalf("target.ChangedFiles = %v, want [docs/design-system.md]", target.ChangedFiles)
	}
}

func TestCompoundCronStagingSuppressionAndFailClosedOptIn(t *testing.T) {
	if expr, enabled := resolveCompoundCronForEnv(linear.EnvStaging, "0 3 * * *"); enabled || expr != "" {
		t.Fatalf("staging must suppress compound cron, got (%q, %v)", expr, enabled)
	}
	if expr, enabled := resolveCompoundCronForEnv(linear.EnvStaging, ""); enabled || expr != "" {
		t.Fatalf("staging must suppress default compound cron, got (%q, %v)", expr, enabled)
	}
	if expr, enabled := resolveCompoundCronForEnv(linear.EnvProd, ""); !enabled || expr != defaultCompoundCron {
		t.Fatalf("prod default cron = (%q, %v), want (%q, true)", expr, enabled, defaultCompoundCron)
	}

	registry := map[string]linear.ProjectConfig{
		"opted-in":  {Repo: "sachin/polestr", Compound: linear.CompoundConfig{Enabled: true}},
		"opted-out": {Repo: "sachin/hatchery-test", Compound: linear.CompoundConfig{Enabled: false}},
	}
	autoBindings, err := resolveCompoundProjectBindings(registry, nil)
	if err != nil {
		t.Fatalf("resolveCompoundProjectBindings(auto): %v", err)
	}
	if len(autoBindings) != 1 || autoBindings[0].Name != "opted-in" {
		t.Fatalf("autoBindings = %+v, want only opted-in", autoBindings)
	}
	if _, err := resolveCompoundProjectBindings(registry, []string{"opted-out"}); err == nil || !strings.Contains(err.Error(), "compound.enabled=true") {
		t.Fatalf("expected fail-closed error for opted-out repo, got %v", err)
	}
}

func TestCompoundScorecardGateVacuousPassRejection(t *testing.T) {
	bFalse := false
	bTrue := true
	zeroRew := 0.0
	oneRew := 1.0
	zeroTok := 0
	nonZeroTok := 600

	// 1. Exact 0/8 -> 0/8 Docker RuntimeError crash must FAIL closed.
	crashed := workflowrt.HarborScorecard{
		Summary: workflowrt.HarborScorecardSummary{
			TotalTasks:          2,
			BaselinePassed:      0,
			BaselineTotal:       2,
			BaselineExceptions:  2,
			CandidatePassed:     0,
			CandidateTotal:      2,
			CandidateExceptions: 2,
			BaselineTotalTokens: 0,
			CandidateTotalToken: 0,
		},
		Tasks: []workflowrt.HarborScorecardTaskRow{
			{TaskID: "t1", BaselinePassed: &bFalse, BaselineReward: &zeroRew, CandidatePassed: false, CandidateReward: &zeroRew, BaselineTokens: &zeroTok, CandidateTokens: &zeroTok, BaselineExceptionType: "RuntimeError", CandidateExceptionType: "RuntimeError"},
			{TaskID: "t2", BaselinePassed: &bFalse, BaselineReward: &zeroRew, CandidatePassed: false, CandidateReward: &zeroRew, BaselineTokens: &zeroTok, CandidateTokens: &zeroTok, BaselineExceptionType: "RuntimeError", CandidateExceptionType: "RuntimeError"},
		},
	}
	passed, reasons := evaluateHarborScorecardGate(crashed, nil, 15.0)
	if passed {
		t.Fatal("expected 0/2 crashed scorecard to FAIL closed")
	}
	joined := strings.Join(reasons, " | ")
	for _, want := range []string{"trial exception", "Baseline passed 0/2", "Zero total tokens"} {
		if !strings.Contains(joined, want) {
			t.Errorf("reasons missing %q: %s", want, joined)
		}
	}

	// 2. Non-exception 0/1 baseline pass floor fails closed even with tokens.
	zeroBasePass := workflowrt.HarborScorecard{
		Tasks: []workflowrt.HarborScorecardTaskRow{
			{TaskID: "t1", BaselinePassed: &bFalse, BaselineReward: &zeroRew, CandidatePassed: true, CandidateReward: &oneRew, BaselineTokens: &nonZeroTok, CandidateTokens: &nonZeroTok},
		},
	}
	if ok, r := evaluateHarborScorecardGate(zeroBasePass, nil, 15.0); ok || !strings.Contains(strings.Join(r, " "), "Baseline passed 0/1") {
		t.Fatalf("expected baseline 0/1 rejection, got ok=%v reasons=%v", ok, r)
	}

	// 3. Zero candidate tokens fails closed even when rewards == 1.0.
	zeroCandTok := workflowrt.HarborScorecard{
		Tasks: []workflowrt.HarborScorecardTaskRow{
			{TaskID: "t1", BaselinePassed: &bTrue, BaselineReward: &oneRew, CandidatePassed: true, CandidateReward: &oneRew, BaselineTokens: &nonZeroTok, CandidateTokens: &zeroTok},
		},
	}
	if ok, r := evaluateHarborScorecardGate(zeroCandTok, nil, 15.0); ok || !strings.Contains(strings.Join(r, " "), "Zero total tokens") {
		t.Fatalf("expected zero-token rejection, got ok=%v reasons=%v", ok, r)
	}
}

func TestCompoundMissingProjectEvalsFailsClosedBeforeAgent(t *testing.T) {
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	agentCalled := false
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-checkout":
				return microvm.Result{ID: "ws-no-evals", State: "completed", Stdout: "HAS_EVALS_DIR=false\nIS_HATCHERY_REPO=false\nHEAD_SHA=abc\n"}, nil
			case "propose-compound":
				agentCalled = true
				return microvm.Result{}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	rt := workflowrt.Runtime{
		Sandbox:       sb,
		Prompts:       flowtest.MustTestPrompts(t),
		Projects:      testCompoundProjectRegistry(),
		LangfuseMiner: &fakeLangfuseMiner{digests: []langfuse.FrictionDigest{testActionableDigest("sachin/hatchery-test", now)}},
		NowFn:         func() time.Time { return now },
	}
	_, err := runTestCompoundDAG(&flowtest.FakeDurableContext{}, compoundFlowInput{}, rt)
	if err == nil || !strings.Contains(err.Error(), "refusing cross-stack fallback") {
		t.Fatalf("expected fail-closed missing evals error, got %v", err)
	}
	if agentCalled {
		t.Fatal("compounder agent must not run when project evals/tasks is missing")
	}
}

func TestCompoundRollingPRUpdateAndReviewers(t *testing.T) {
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	projects := testCompoundProjectRegistry()
	cfg := projects["hatchery-test"]
	cfg.Compound.Reviewers = []string{"sachin", "hatchery-bot", "alice"}
	projects["hatchery-test"] = cfg

	fp := &flowtest.FakeForgeProvider{
		OpenPR: &forge.PullRequest{
			Number:  42,
			Title:   "[Compound 2026-12-14] Older compound PR",
			HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/42",
			Head:    defaultCompoundBranch,
			Base:    "main",
			Draft:   true,
			State:   "open",
		},
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage != "compound-push" {
				t.Fatalf("unexpected stage %q", call.Stage)
			}
			if !strings.Contains(call.Req.Command, "git 'commit-push'") ||
				!strings.Contains(call.Req.Command, "'--branch' 'hatchery/compound'") ||
				!strings.Contains(call.Req.Command, "'--force-with-lease'") {
				t.Fatalf("push command should push rolling branch via gitctrl --force-with-lease:\n%s", call.Req.Command)
			}
			return microvm.Result{ID: "ws-push", State: "completed", Stdout: "HEAD_SHA=newsha\n"}, nil
		},
	}
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Projects: projects,
		Forge:    func(_, _ string) (forge.Provider, error) { return fp, nil },
		NowFn:    func() time.Time { return now },
	}
	target := compoundTargetState{
		Project:        "hatchery-test",
		Repo:           "sachin/hatchery-test",
		BaseBranch:     "main",
		CompoundBranch: defaultCompoundBranch,
		WorkspaceJobID: "ws-1",
		EvalPassed:     true,
		Proposal:       compoundProposal{Summary: "Updated rolling compound fix"},
	}
	var trace []string
	if err := openPRForCompoundTarget(&flowtest.FakeDurableContext{}, rt, compoundFlowInput{}.withDefaults(), "2026-12-15", &target, &trace); err != nil {
		t.Fatalf("openPRForCompoundTarget: %v", err)
	}
	if fp.MarkReadyCalls != 0 || len(fp.RequestedReviewers) != 0 {
		t.Fatalf("open-compound-pr should not mark ready or request reviewers before ci-and-fix: ready=%d reviewers=%+v", fp.MarkReadyCalls, fp.RequestedReviewers)
	}
	if err := verifyAndPublishCompoundTargetCI(&flowtest.FakeDurableContext{}, rt, compoundFlowInput{}.withDefaults(), "2026-12-15", "run-rolling", &target, &trace); err != nil {
		t.Fatalf("verifyAndPublishCompoundTargetCI: %v", err)
	}
	if len(fp.CreatedPRs) != 0 {
		t.Fatalf("expected 0 new PRs when rolling PR #42 is open, got %d", len(fp.CreatedPRs))
	}
	if len(fp.UpdatedPRTitles) != 2 || !strings.HasPrefix(fp.UpdatedPRTitles[len(fp.UpdatedPRTitles)-1], "[Compound 2026-12-15]") {
		t.Fatalf("expected updated rolling PR title, got %+v", fp.UpdatedPRTitles)
	}
	if fp.MarkReadyCalls != 1 || !target.PRUpdated || target.PRNumber != 42 || !target.CIPassed {
		t.Fatalf("expected PR #42 marked ready and CIPassed=true, got ready=%d target=%+v", fp.MarkReadyCalls, target)
	}
	if len(fp.RequestedReviewers) != 1 || !slices.Equal(fp.RequestedReviewers[0], []string{"sachin", "alice"}) {
		t.Fatalf("RequestedReviewers = %+v, want [[sachin alice]] (bot filtered)", fp.RequestedReviewers)
	}
}

func TestCompoundLocalHarborPreflightAndArgs(t *testing.T) {
	args := buildRunSuiteCompareArgs("/opt/evals/runner/run_suite.py", "/tmp/b", "/tmp/c", "/opt/evals/tasks", "/var/jobs", "/tmp/out", workflowrt.HarborEvalGateRequest{
		Model:              defaultCompoundModel,
		MaxTokenDeltaPct:   15.0,
		DesignSystemPath:   "docs/design/design-system.md",
		EvalTasksDir:       "evals/tasks",
		EvalMode:           linear.CompoundEvalModeProject,
		RequireTargetTasks: true,
		Tiers:              []string{"A", "B"},
	})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--design-system-path docs/design/design-system.md",
		"--eval-tasks-dir evals/tasks",
		"--eval-mode project",
		"--require-target-tasks",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q: %s", want, joined)
		}
	}

	// Preflight catches missing local Docker image.
	baseDir := t.TempDir()
	candDir := t.TempDir()
	for _, root := range []string{baseDir, candDir} {
		taskDir := filepath.Join(root, "evals", "tasks", "tier-b-polestr-ddd")
		if err := os.MkdirAll(filepath.Join(taskDir, "environment"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "task.toml"), []byte("[metadata]\ntier = \"B\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "environment", "Dockerfile"), []byte("FROM hatchery-eval-base:go1.26\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	py := filepath.Join(t.TempDir(), "python")
	runPy := filepath.Join(t.TempDir(), "run_suite.py")
	if err := os.WriteFile(py, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runPy, []byte("# stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	origInspect := harborDockerInspectFn
	t.Cleanup(func() { harborDockerInspectFn = origInspect })
	harborDockerInspectFn = func(_ context.Context, image string) error {
		return fmt.Errorf("missing %s", image)
	}
	err := preflightLocalHarborCompare(context.Background(), py, runPy, baseDir, candDir, "", workflowrt.HarborEvalGateRequest{
		Repo:               "sachin/polestr",
		EvalTasksDir:       "evals/tasks",
		RequireTargetTasks: true,
	})
	if err == nil || !strings.Contains(err.Error(), "hatchery-eval-base:go1.26") {
		t.Fatalf("expected missing docker image preflight error, got %v", err)
	}
}

func TestIsAllowedCompoundPathScriptsCheck(t *testing.T) {
	for _, allowed := range []string{"scripts/check-demo.sh", "scripts/check-ddd-boundaries.sh"} {
		if !isAllowedCompoundPath(allowed) {
			t.Errorf("isAllowedCompoundPath(%q) = false, want true", allowed)
		}
	}
	for _, disallowed := range []string{"scripts/deploy.sh", "scripts/sub/check-demo.sh", "scripts/check-demo.py", "scripts/../Makefile"} {
		if isAllowedCompoundPath(disallowed) {
			t.Errorf("isAllowedCompoundPath(%q) = true, want false", disallowed)
		}
	}
}

func makeTestTarGzWithEntriesB64(t *testing.T, entries []tar.Header, bodies map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, hdr := range entries {
		body := bodies[hdr.Name]
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(body))
			if hdr.Mode == 0 {
				hdr.Mode = 0o644
			}
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatalf("WriteHeader(%s): %v", hdr.Name, err)
		}
		if hdr.Typeflag == tar.TypeReg && len(body) > 0 {
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatalf("Write(%s): %v", hdr.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar.Close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip.Close: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestCompoundAgentsAllowlistAndContentValidation(t *testing.T) {
	wantPaths := []string{
		".hatchery/agents/architect.md",
		".hatchery/agents/builder.md",
		".hatchery/agents/reviewer.md",
		".hatchery/agents/qa.md",
	}
	gotPaths := canonicalCompoundAgentPaths()
	if !slices.Equal(gotPaths, wantPaths) || len(gotPaths) != len(packs.AllHats()) {
		t.Fatalf("canonicalCompoundAgentPaths() = %v, want %v (from packs.AllHats())", gotPaths, wantPaths)
	}

	for _, allowed := range wantPaths {
		if !isAllowedCompoundPath(allowed) {
			t.Errorf("isAllowedCompoundPath(%q) = false, want true", allowed)
		}
	}
	if err := validateCompoundChanges(wantPaths, 0, 25); err != nil {
		t.Fatalf("validateCompoundChanges(all 4 canonical hat files) failed: %v", err)
	}

	disallowedPaths := []string{
		".hatchery/agents/unknown.md",
		".hatchery/agents/foo/builder.md",
		".hatchery/agents/BUILDER.md",
		".hatchery/agents/builder.txt",
		".hatchery/agents/builder.md/",
		".hatchery/agents",
		".hatchery/agents/",
		".hatchery/config.yaml",
		".hatchery/design/walkthrough.md",
		".hatchery/agents/../config.yaml",
		"../.hatchery/agents/builder.md",
		"/.hatchery/agents/builder.md",
		`.hatchery\agents\builder.md`,
		".hatchery/agents/builder.md\x00",
	}
	for _, disallowed := range disallowedPaths {
		if isAllowedCompoundPath(disallowed) {
			t.Errorf("isAllowedCompoundPath(%q) = true, want false", disallowed)
		}
		err := validateCompoundChanges([]string{disallowed}, 0, 25)
		if err == nil || !strings.Contains(err.Error(), "disallowed file path") {
			t.Errorf("validateCompoundChanges(%q) = %v, want disallowed file path error", disallowed, err)
		}
	}

	t.Run("plain markdown agent delta passes with or without dot-slash tar prefix", func(t *testing.T) {
		candTar := makeTestTarGzB64(t, map[string]string{
			"./.hatchery/agents/builder.md": "# Builder Guidance\n- Always run `make check`.\n",
			".hatchery/agents/qa.md":        "# QA Guidance\n- Capture deterministic logs.\n",
		})
		if err := validateCompoundInspection(
			[]string{".hatchery/agents/builder.md", ".hatchery/agents/qa.md"},
			0, 25, linear.UIDesignConfig{}, linear.DefaultCompoundEvalTasksDir, candTar,
		); err != nil {
			t.Fatalf("expected plain markdown agent deltas to pass, got: %v", err)
		}
	})

	t.Run("deleted agent delta passes when valid archive omits file", func(t *testing.T) {
		emptyCandTar := makeTestTarGzB64(t, map[string]string{"AGENTS.md": "# Rules\n"})
		if err := validateCompoundInspection(
			[]string{".hatchery/agents/builder.md"},
			0, 25, linear.UIDesignConfig{}, linear.DefaultCompoundEvalTasksDir, emptyCandTar,
		); err != nil {
			t.Fatalf("expected deleted agent delta with valid archive to pass, got: %v", err)
		}
	})

	t.Run("missing or corrupt candidate archive fails closed for agent delta", func(t *testing.T) {
		err := validateCompoundInspection(
			[]string{".hatchery/agents/builder.md"},
			0, 25, linear.UIDesignConfig{}, linear.DefaultCompoundEvalTasksDir, "",
		)
		if err == nil || !strings.Contains(err.Error(), "missing candidate archive") {
			t.Fatalf("expected fail-closed missing archive error, got: %v", err)
		}
		err = validateCompoundInspection(
			[]string{".hatchery/agents/builder.md"},
			0, 25, linear.UIDesignConfig{}, linear.DefaultCompoundEvalTasksDir, "not-valid-base64!!!",
		)
		if err == nil || !strings.Contains(err.Error(), "decode base64") {
			t.Fatalf("expected fail-closed base64 error, got: %v", err)
		}
	})

	t.Run("Go template syntax in proposed agent markdown fails closed", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
		}{
			{name: "template-expr", content: "# Builder\nRepo: {{ .Repo }}\n"},
			{name: "open-delim-only", content: "# Builder\nAvoid {{ syntax\n"},
			{name: "close-delim-only", content: "# Builder\nAvoid }} syntax\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				candTar := makeTestTarGzB64(t, map[string]string{
					".hatchery/agents/builder.md": tc.content,
				})
				err := validateCompoundInspection(
					[]string{".hatchery/agents/builder.md"},
					0, 25, linear.UIDesignConfig{}, linear.DefaultCompoundEvalTasksDir, candTar,
				)
				if err == nil || !strings.Contains(err.Error(), "Go template delimiters") {
					t.Fatalf("expected Go template delimiter rejection for %s, got: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("oversized agent markdown fails closed", func(t *testing.T) {
		candTar := makeTestTarGzB64(t, map[string]string{
			".hatchery/agents/architect.md": strings.Repeat("a", maxCompoundAgentDeltaBytes+1),
		})
		err := validateCompoundInspection(
			[]string{".hatchery/agents/architect.md"},
			0, 25, linear.UIDesignConfig{}, linear.DefaultCompoundEvalTasksDir, candTar,
		)
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversized agent delta rejection, got: %v", err)
		}
	})

	t.Run("symlinks hardlinks non-regular files and unknown agent files in candidate archive fail closed", func(t *testing.T) {
		cases := []struct {
			name    string
			entries []tar.Header
			wantErr string
		}{
			{
				name: "agent-file-symlink",
				entries: []tar.Header{
					{Name: ".hatchery/agents/builder.md", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
				},
				wantErr: "guardrail rejected symlink",
			},
			{
				name: "agents-dir-symlink",
				entries: []tar.Header{
					{Name: ".hatchery/agents", Typeflag: tar.TypeSymlink, Linkname: "../outside"},
				},
				wantErr: "guardrail rejected symlink",
			},
			{
				name: "hatchery-dir-symlink",
				entries: []tar.Header{
					{Name: ".hatchery", Typeflag: tar.TypeSymlink, Linkname: "/tmp/evil"},
				},
				wantErr: "guardrail rejected symlink",
			},
			{
				name: "agent-file-hardlink",
				entries: []tar.Header{
					{Name: ".hatchery/agents/qa.md", Typeflag: tar.TypeLink, Linkname: "AGENTS.md"},
				},
				wantErr: "guardrail rejected symlink",
			},
			{
				name: "agent-file-as-dir",
				entries: []tar.Header{
					{Name: ".hatchery/agents/architect.md", Typeflag: tar.TypeDir, Mode: 0o755},
				},
				wantErr: "guardrail rejected non-regular file",
			},
			{
				name: "unknown-agent-file-in-tar",
				entries: []tar.Header{
					{Name: ".hatchery/agents/unknown.md", Typeflag: tar.TypeReg, Mode: 0o644},
				},
				wantErr: "disallowed file path",
			},
			{
				name: "traversal-entry-in-tar",
				entries: []tar.Header{
					{Name: "../.hatchery/agents/builder.md", Typeflag: tar.TypeReg, Mode: 0o644},
				},
				wantErr: "unsafe candidate archive entry",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				candTar := makeTestTarGzWithEntriesB64(t, tc.entries, nil)
				err := validateCompoundCandidateArchive(candTar, []string{".hatchery/agents/builder.md"})
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("case %s: got err=%v, want substring %q", tc.name, err, tc.wantErr)
				}
			})
		}
	})
}

func TestBuildCompoundInspectCommandArchivesCanonicalAgents(t *testing.T) {
	cmd := buildCompoundInspectCommand("main", "hatchery/compound", 1)
	if !strings.Contains(cmd, "git diff --no-renames --name-only 'origin/main'..HEAD") {
		t.Fatalf("expected buildCompoundInspectCommand to disable rename detection on --name-only diff:\n%s", cmd)
	}
	if !strings.Contains(cmd, "git diff --no-renames --numstat 'origin/main'..HEAD -- AGENTS.md") {
		t.Fatalf("expected buildCompoundInspectCommand to disable rename detection on --numstat diff:\n%s", cmd)
	}
	reviseCheckoutCmd := buildCompoundReviseCheckoutCommand("http://10.200.0.1:8098/sachin/repo.git", "main", "hatchery/compound", "Bot", "bot@example.com", "evals/tasks")
	if !strings.Contains(reviseCheckoutCmd, "git diff --no-renames 'origin/main'..HEAD") {
		t.Fatalf("expected buildCompoundReviseCheckoutCommand to disable rename detection on diff:\n%s", reviseCheckoutCmd)
	}
	for _, agentPath := range canonicalCompoundAgentPaths() {
		quoted := "'" + agentPath + "'"
		if count := strings.Count(cmd, quoted); count < 3 {
			t.Fatalf("expected %s in symlink check, baseline ls-tree, and candidate copy loop (count=%d):\n%s", quoted, count, cmd)
		}
	}
	if !strings.Contains(cmd, `if [ -L "$p" ]; then echo "guardrail rejected symlink $p"`) {
		t.Fatalf("expected symlink guard in buildCompoundInspectCommand:\n%s", cmd)
	}
	if !strings.Contains(cmd, `if [ -e "$p" ] || [ -L "$p" ]; then`) {
		t.Fatalf("expected candidate copy loop to handle symlinks for fail-closed validation:\n%s", cmd)
	}
	if strings.Contains(cmd, ".hatchery/config.yaml") {
		t.Fatalf("buildCompoundInspectCommand must NOT archive .hatchery/config.yaml:\n%s", cmd)
	}
}

func TestCompoundFlowNonIOSUIDesignAndAgentDeltaProposalEndToEnd(t *testing.T) {
	now := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	projects := map[string]linear.ProjectConfig{
		"web-app": {
			GitProvider: "forgejo",
			GitRemote:   "https://forgejo.local/sachin/web-app.git",
			VMGitRemote: "http://10.200.0.1:3000/sachin/web-app.git",
			Repo:        "sachin/web-app",
			BaseBranch:  "main",
			BotUsername: "hatchery-bot",
			GitAuthor:   linear.GitAuthorConfig{Name: "Hatchery Bot", Email: "bot@hatchery.local"},
			UIDesign: linear.UIDesignConfig{
				Enabled:          true,
				Platform:         "web",
				Provider:         "mobbin",
				DesignSystemPath: "docs/design-system.md",
			},
		},
	}

	t.Run("accepts non-iOS DesignSystemPath and plain-markdown agent delta", func(t *testing.T) {
		baseTar := makeTestTarGzB64(t, map[string]string{
			"docs/design-system.md": "# Tokens\n",
		})
		candTar := makeTestTarGzB64(t, map[string]string{
			"docs/design-system.md":       "# Tokens\n- Use CSS variables.\n",
			".hatchery/agents/builder.md": "# Builder\n- Keep handlers thin.\n",
		})

		var seenPrompt string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "compound-checkout":
					return microvm.Result{ID: "ws-web-1", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=web1\n"}, nil
				case "propose-compound":
					seenPrompt = flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
					prop := compoundProposal{
						Summary:      "Update builder hat delta and design system tokens",
						TargetLayer:  "repo_instructions",
						ChangedFiles: []string{".hatchery/agents/builder.md", "docs/design-system.md"},
						Rationale:    "Recurring builder and token friction",
					}
					return microvm.Result{
						ID:     "ws-web-2",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))}),
					}, nil
				case "compound-inspect":
					stdout := strings.Join([]string{
						"CHANGED_FILES_START",
						".hatchery/agents/builder.md",
						"docs/design-system.md",
						"CHANGED_FILES_END",
						"AGENTS_MD_NET_DELTA=0",
						"BASELINE_TAR_B64=" + baseTar,
						"CANDIDATE_TAR_B64=" + candTar,
						"HEAD_SHA=web2",
					}, "\n")
					return microvm.Result{ID: "ws-web-3", State: "completed", Stdout: stdout}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		target := compoundTargetState{
			Project:        "web-app",
			Repo:           "sachin/web-app",
			BaseBranch:     "main",
			CompoundBranch: defaultCompoundBranch,
			Digest:         testActionableDigest("sachin/web-app", now),
		}
		rt := workflowrt.Runtime{
			Sandbox:  sb,
			Prompts:  flowtest.MustTestPrompts(t),
			Projects: projects,
			NowFn:    func() time.Time { return now },
		}

		if err := proposeCompoundForTarget(&flowtest.FakeDurableContext{}, rt, compoundFlowInput{}.withDefaults(), "2026-12-16", &target, "", 1); err != nil {
			t.Fatalf("proposeCompoundForTarget(web-app): %v", err)
		}
		for _, want := range []string{
			".hatchery/agents/{architect,builder,reviewer,qa}.md",
			"docs/design-system.md",
			"zero Go template syntax",
		} {
			if !strings.Contains(seenPrompt, want) {
				t.Errorf("compounder prompt missing %q:\n%s", want, seenPrompt)
			}
		}
		if !slices.Equal(target.ChangedFiles, []string{".hatchery/agents/builder.md", "docs/design-system.md"}) {
			t.Fatalf("target.ChangedFiles = %v", target.ChangedFiles)
		}
	})

	t.Run("rejects Go template syntax in proposed .hatchery/agents/*.md", func(t *testing.T) {
		candTar := makeTestTarGzB64(t, map[string]string{
			".hatchery/agents/builder.md": "# Builder\nNever use {{ .IssueID }} here.\n",
		})
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "compound-checkout":
					return microvm.Result{ID: "ws-bad-1", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=bad1\n"}, nil
				case "propose-compound":
					prop := compoundProposal{
						Summary:      "Add builder delta",
						TargetLayer:  "repo_instructions",
						ChangedFiles: []string{".hatchery/agents/builder.md"},
						Rationale:    "Test rejection",
					}
					return microvm.Result{
						ID:     "ws-bad-2",
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))}),
					}, nil
				case "compound-inspect":
					stdout := strings.Join([]string{
						"CHANGED_FILES_START",
						".hatchery/agents/builder.md",
						"CHANGED_FILES_END",
						"AGENTS_MD_NET_DELTA=0",
						"BASELINE_TAR_B64=" + makeTestTarGzB64(t, map[string]string{}),
						"CANDIDATE_TAR_B64=" + candTar,
						"HEAD_SHA=bad2",
					}, "\n")
					return microvm.Result{ID: "ws-bad-3", State: "completed", Stdout: stdout}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		target := compoundTargetState{
			Project:        "web-app",
			Repo:           "sachin/web-app",
			BaseBranch:     "main",
			CompoundBranch: defaultCompoundBranch,
			Digest:         testActionableDigest("sachin/web-app", now),
		}
		rt := workflowrt.Runtime{
			Sandbox:  sb,
			Prompts:  flowtest.MustTestPrompts(t),
			Projects: projects,
			NowFn:    func() time.Time { return now },
		}

		err := proposeCompoundForTarget(&flowtest.FakeDurableContext{}, rt, compoundFlowInput{}.withDefaults(), "2026-12-16", &target, "", 1)
		if err == nil || !strings.Contains(err.Error(), "Go template delimiters") {
			t.Fatalf("expected Go template delimiter rejection from proposeCompoundForTarget, got: %v", err)
		}
	})
}

func TestCompoundNoLegacyIOSUIDesignReferences(t *testing.T) {
	forbidden := []string{
		"HasIOS" + "MobbinUIDesign",
		"IOS" + "UIDesignEnabled",
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir(.): %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		raw, readErr := os.ReadFile(entry.Name())
		if readErr != nil {
			t.Fatalf("ReadFile(%s): %v", entry.Name(), readErr)
		}
		for _, tok := range forbidden {
			if strings.Contains(string(raw), tok) {
				t.Errorf("internal/workflows/compound/%s still references deprecated %q", entry.Name(), tok)
			}
		}
	}

	tmplPath := filepath.Join("..", "..", "..", "prompts", "compounder.tmpl")
	tmplRaw, err := os.ReadFile(tmplPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", tmplPath, err)
	}
	for _, tok := range append(forbidden, ".IOS") {
		if strings.Contains(string(tmplRaw), tok) {
			t.Errorf("prompts/compounder.tmpl still contains forbidden token %q", tok)
		}
	}
}

func TestCompoundPromptInjectsPlatformPackAndFreshnessAudit(t *testing.T) {
	now := time.Date(2026, 12, 16, 21, 0, 0, 0, time.UTC)
	projects := map[string]linear.ProjectConfig{
		"polestr": {
			Platform:    "ios",
			Repo:        "sachin/polestr",
			BaseBranch:  "main",
			GitProvider: "forgejo",
			GitRemote:   "https://forgejo.local/sachin/polestr.git",
			VMGitRemote: "http://127.0.0.1:8098/sachin/polestr.git",
			CodeRunner:  "macos",
			Compound:    linear.CompoundConfig{Enabled: true},
		},
	}

	var capturedPrompt string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-checkout":
				return microvm.Result{ID: "job-co", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=abc111\n"}, nil
			case "propose-compound":
				capturedPrompt = flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
				prop := compoundProposal{
					Summary:      "All patterns already addressed",
					TargetLayer:  "none",
					ChangedFiles: []string{},
					Rationale:    "Covered by packs/ios/architect.md and recent main commits.",
				}
				return microvm.Result{
					ID:     "job-prop",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))}),
				}, nil
			case "compound-inspect":
				return microvm.Result{
					ID:     "job-insp",
					State:  "completed",
					Stdout: "HEAD_SHA=abc123\nCHANGED_FILES_START\nCHANGED_FILES_END\nAGENTS_MD_NET_DELTA=0\n",
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	target := compoundTargetState{
		Project:        "polestr",
		Repo:           "sachin/polestr",
		BaseBranch:     "main",
		CompoundBranch: defaultCompoundBranch,
		Digest:         testActionableDigest("sachin/polestr", now),
	}
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: projects,
		NowFn:    func() time.Time { return now },
	}

	if err := proposeCompoundForTarget(&flowtest.FakeDurableContext{}, rt, compoundFlowInput{}.withDefaults(), "2026-12-16", &target, "", 1); err != nil {
		t.Fatalf("proposeCompoundForTarget failed: %v", err)
	}
	for _, want := range []string{
		"Active Hatchery Platform Pack (`ios`)",
		"packs/ios/architect.md",
		"packs/ios/builder.md",
		"packs/ios/reviewer.md",
		"packs/ios/qa.md",
		"Pre-edit relevance & freshness audit",
		"Clean no-op exit",
		`"target_layer": "none"`,
	} {
		if !strings.Contains(capturedPrompt, want) {
			t.Errorf("propose-compound prompt missing %q", want)
		}
	}
	if !target.NoOp {
		t.Fatalf("expected target.NoOp=true when target_layer=none with clean working tree")
	}
}

func TestCompoundFlowCleanNoOpSkipsEvalPRAndCI(t *testing.T) {
	now := time.Date(2026, 12, 16, 21, 0, 0, 0, time.UTC)
	projects := map[string]linear.ProjectConfig{
		"polestr": {
			Platform:    "ios",
			Repo:        "sachin/polestr",
			BaseBranch:  "main",
			GitProvider: "forgejo",
			GitRemote:   "https://forgejo.local/sachin/polestr.git",
			VMGitRemote: "http://127.0.0.1:8098/sachin/polestr.git",
			Compound:    linear.CompoundConfig{Enabled: true},
		},
	}

	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-checkout":
				return microvm.Result{ID: "job-co", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=abc111\n"}, nil
			case "propose-compound":
				prop := compoundProposal{
					Summary:      "No changes needed",
					TargetLayer:  "none",
					ChangedFiles: []string{},
					Rationale:    "All 24h traces predate SAC-531/SAC-532 fixes.",
				}
				return microvm.Result{
					ID:     "job-prop",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))}),
				}, nil
			case "compound-inspect":
				return microvm.Result{
					ID:     "job-insp",
					State:  "completed",
					Stdout: "HEAD_SHA=abc123\nCHANGED_FILES_START\nCHANGED_FILES_END\nAGENTS_MD_NET_DELTA=0\n",
				}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	evalCalled := false
	forgeCalled := false
	scores := &fakeScorePoster{}
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: projects,
		NowFn:    func() time.Time { return now },
		EvalGate: func(_ context.Context, _ workflowrt.HarborEvalGateRequest) (workflowrt.HarborEvalGateResponse, error) {
			evalCalled = true
			return workflowrt.HarborEvalGateResponse{}, nil
		},
		Forge: func(_, _ string) (forge.Provider, error) {
			forgeCalled = true
			return nil, errors.New("forge should not be called on no-op")
		},
		Langfuse: scores,
	}

	in := compoundFlowInput{OpenDraftOnFail: true}.withDefaults()
	mined := compoundFlowState{
		RunDate:        "2026-12-16",
		ActionRequired: true,
		Targets: []compoundTargetState{
			{
				Project:        "polestr",
				Repo:           "sachin/polestr",
				BaseBranch:     "main",
				CompoundBranch: defaultCompoundBranch,
				Digest:         testActionableDigest("sachin/polestr", now),
			},
		},
		Trace: []string{"mine-traces:targets=1"},
	}

	ctx := &flowtest.FakeDurableContext{ParentQueue: []any{mined}}
	proposed, err := handleProposeCompound(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleProposeCompound: %v", err)
	}
	ctx.ParentQueue = []any{proposed}
	evaluated, err := handleEvalGate(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleEvalGate: %v", err)
	}
	ctx.ParentQueue = []any{evaluated}
	opened, err := handleOpenCompoundPR(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleOpenCompoundPR: %v", err)
	}
	ctx.ParentQueue = []any{opened}
	final, err := handleCompoundCIAndFix(ctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleCompoundCIAndFix: %v", err)
	}

	if evalCalled {
		t.Error("expected EvalGate not to run for clean no-op target")
	}
	if forgeCalled {
		t.Error("expected Forge not to be called for clean no-op target (even with OpenDraftOnFail=true)")
	}
	for _, sc := range scores.scores {
		if sc.Name == langfuse.ScoreCompoundEvalGate {
			t.Errorf("expected no %s score for clean no-op target, got %+v", langfuse.ScoreCompoundEvalGate, sc)
		}
	}
	wantTrace := []string{
		"mine-traces:targets=1",
		"propose-compound:sachin/polestr:no-op",
		"eval-gate:sachin/polestr:skipped-no-op",
		"open-compound-pr:sachin/polestr:skipped-no-op",
		"ci-and-fix:sachin/polestr:skipped-no-op",
	}
	if !slices.Equal(final.Trace, wantTrace) {
		t.Fatalf("final.Trace = %v, want %v", final.Trace, wantTrace)
	}
	if !final.Targets[0].NoOp || !strings.Contains(final.Targets[0].SkippedReason, "SAC-531/SAC-532") {
		t.Fatalf("unexpected final target state: %+v", final.Targets[0])
	}
}

func TestCompoundFlowRejectsNoOpWithDirtyWorkingTree(t *testing.T) {
	now := time.Date(2026, 12, 16, 21, 0, 0, 0, time.UTC)
	projects := map[string]linear.ProjectConfig{
		"polestr": {
			Platform:    "ios",
			Repo:        "sachin/polestr",
			BaseBranch:  "main",
			GitProvider: "forgejo",
			GitRemote:   "https://forgejo.local/sachin/polestr.git",
			VMGitRemote: "http://127.0.0.1:8098/sachin/polestr.git",
			Compound:    linear.CompoundConfig{Enabled: true},
		},
	}

	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "compound-checkout":
				return microvm.Result{ID: "job-co", State: "completed", Stdout: "HAS_EVALS_DIR=true\nIS_HATCHERY_REPO=false\nHEAD_SHA=abc111\n"}, nil
			case "propose-compound":
				prop := compoundProposal{
					Summary:      "No changes needed",
					TargetLayer:  "none",
					ChangedFiles: []string{},
					Rationale:    "Nothing to do",
				}
				return microvm.Result{
					ID:     "job-prop",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", StructuredOutput: json.RawMessage(flowtest.MustJSON(t, prop))}),
				}, nil
			case "compound-inspect":
				return microvm.Result{
					ID:     "job-insp",
					State:  "completed",
					Stdout: "HEAD_SHA=abc123\nCHANGED_FILES_START\nAGENTS.md\nCHANGED_FILES_END\nAGENTS_MD_NET_DELTA=2\n",
				}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	target := compoundTargetState{
		Project:        "polestr",
		Repo:           "sachin/polestr",
		BaseBranch:     "main",
		CompoundBranch: defaultCompoundBranch,
		Digest:         testActionableDigest("sachin/polestr", now),
	}
	rt := workflowrt.Runtime{
		Sandbox:  sb,
		Prompts:  flowtest.MustTestPrompts(t),
		Projects: projects,
		NowFn:    func() time.Time { return now },
	}

	err := proposeCompoundForTarget(&flowtest.FakeDurableContext{}, rt, compoundFlowInput{}.withDefaults(), "2026-12-16", &target, "", 1)
	if err == nil || !strings.Contains(err.Error(), `target_layer="none"`) || !strings.Contains(err.Error(), "AGENTS.md") {
		t.Fatalf("expected guardrail rejection for target_layer=none with dirty working tree, got: %v", err)
	}
}
