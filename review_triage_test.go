package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/cockpit"
	"hatchery/internal/forge"
	"hatchery/internal/microvm"
	"hatchery/internal/trajectory"
)

func TestClassifyReviewFindings(t *testing.T) {
	t.Parallel()

	verdict := reviewVerdict{
		Verdict: "revise",
		Findings: []reviewFinding{
			{Severity: "critical", Message: "SQL injection"},
			{Severity: "high", Message: "Missing auth check"},
			{Severity: "major", Message: "Race condition"},
			{Severity: "medium", Message: "Missing error wrap"},
			{Severity: "", Message: "Unlabelled finding"},
			{Severity: "unknown-level", Message: "Unknown severity"},
			{Severity: "minor", Message: ""}, // malformed empty message
			{Severity: "minor", Message: "Rename local var"},
			{Severity: " LOW ", Message: "Extract small helper"},
			{Severity: "Info", Message: "Consider adding doc comment"},
			{Severity: "nit", Message: "Trailing newline"},
			{Severity: "suggestion", Message: "Could use slices.Contains"},
		},
	}

	got := classifyReviewFindings(verdict)
	if len(got.Blocking) != 7 {
		t.Fatalf("Blocking count = %d, want 7: %+v", len(got.Blocking), got.Blocking)
	}
	if len(got.NonBlocking) != 5 {
		t.Fatalf("NonBlocking count = %d, want 5: %+v", len(got.NonBlocking), got.NonBlocking)
	}
}

func TestTriageReviewVerdictFailClosedCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		verdict        reviewVerdict
		triageStdout   string
		triageErr      error
		wantTriageCall bool
		wantTrace      string
	}{
		{
			name: "empty findings revise fails closed without triage call",
			verdict: reviewVerdict{
				Verdict:  "revise",
				Summary:  "Needs work",
				Feedback: "Please fix",
			},
			wantTriageCall: false,
		},
		{
			name: "unstructured issues-only revise fails closed without triage call",
			verdict: reviewVerdict{
				Verdict: "revise",
				Summary: "Issues found",
				Issues:  []string{"Something broke"},
			},
			wantTriageCall: false,
		},
		{
			name: "unknown severity fails closed without triage call",
			verdict: reviewVerdict{
				Verdict: "revise",
				Summary: "Unknown severity",
				Findings: []reviewFinding{
					{Severity: "weird", Message: "Check this"},
				},
			},
			wantTriageCall: false,
		},
		{
			name: "minor-only triage sandbox error fails closed",
			verdict: reviewVerdict{
				Verdict: "revise",
				Summary: "Minor polish",
				Findings: []reviewFinding{
					{Severity: "minor", Message: "Prefer const"},
				},
			},
			triageErr:      errors.New("sandbox timeout"),
			wantTriageCall: true,
			wantTrace:      "minor-triage:code-review:1:fail-closed",
		},
		{
			name: "minor-only triage invalid json fails closed",
			verdict: reviewVerdict{
				Verdict: "revise",
				Summary: "Minor polish",
				Findings: []reviewFinding{
					{Severity: "info", Message: "Add comment"},
				},
			},
			triageStdout:   mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"decisions":[]}`}),
			wantTriageCall: true,
			wantTrace:      "minor-triage:code-review:1:fail-closed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			triageCalls := 0
			sb := &fakeSandboxRunner{
				runFn: func(call recordedSandboxCall) (microvm.Result, error) {
					if call.stage == "code-review-minor-triage" {
						triageCalls++
						if tc.triageErr != nil {
							return microvm.Result{ID: "triage-1"}, tc.triageErr
						}
						return microvm.Result{ID: "triage-1", State: "completed", Stdout: tc.triageStdout}, nil
					}
					return microvm.Result{}, nil
				},
			}
			rt := devFlowRuntime{sandbox: sb}
			state := &devFlowState{IssueID: "SAC-507", Title: "Triage test"}
			got, _ := triageReviewVerdictIfNeeded(
				&fakeDurableContext{},
				rt,
				devFlowInput{}.withDefaults(),
				state,
				minorTriageSpec{Workflow: "dev-flow", Stage: "code-review", Cycle: 1, AuthorRole: "implementer"},
				tc.verdict,
			)
			if got.Verdict != "revise" {
				t.Fatalf("Verdict = %q, want revise (fail-closed)", got.Verdict)
			}
			if (triageCalls > 0) != tc.wantTriageCall {
				t.Fatalf("triageCalls = %d, wantTriageCall = %v", triageCalls, tc.wantTriageCall)
			}
			if tc.wantTrace != "" && !slices.Contains(state.Trace, tc.wantTrace) {
				t.Fatalf("trace missing %q: %v", tc.wantTrace, state.Trace)
			}
		})
	}
}

func TestCodeReviewLoopMinorOnlyAuthorIgnored(t *testing.T) {
	t.Parallel()

	var stages []string
	var triageReadOnly bool
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.stage)
			switch call.stage {
			case "code-review":
				return microvm.Result{
					ID:    "cr-1",
					State: "completed",
					Stdout: mustJSON(t, agyJSONOutput{
						Status: "SUCCESS",
						Response: mustJSON(t, reviewVerdict{
							Verdict: "revise",
							Summary: "Two minor style nits",
							Findings: []reviewFinding{
								{Severity: "minor", Path: "main.go", Line: 10, Message: "Rename helper"},
								{Severity: "info", Path: "main.go", Line: 20, Message: "Optional doc comment"},
							},
						}),
					}),
				}, nil
			case "code-review-minor-triage":
				triageReadOnly = strings.Contains(call.req.Command, "--mode") && strings.Contains(call.req.Command, "'plan'")
				return microvm.Result{
					ID:    "triage-1",
					State: "completed",
					Stdout: mustJSON(t, agyJSONOutput{
						Status: "SUCCESS",
						Response: mustJSON(t, minorTriageVerdict{
							Decisions: []minorTriageDecision{
								{Index: 1, Decision: "ignore", Rationale: "Internal name, no user-facing impact"},
								{Index: 2, Decision: "ignore", Rationale: "Nice-to-have comment only"},
							},
						}),
					}),
				}, nil
			case "demo-run":
				return microvm.Result{ID: "demo-run-1", State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{
					ID:     "demo-verify-1",
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo verified"}`}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q (expected no revision or push)", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	pub := &fakeCockpitPublisher{}
	rt := devFlowRuntime{
		sandbox: sb,
		prompts: mustTestPrompts(t),
		cockpit: pub,
	}
	in := devFlowInput{
		IssueID:       "SAC-507",
		Title:         "Minor triage test",
		MaxImplCycles: 3,
	}.withDefaults()
	state := &devFlowState{
		IssueID:        "SAC-507",
		Title:          "Minor triage test",
		Repo:           "sachin/hatchery-test",
		Branch:         "hatchery/sac-507",
		HeadSHA:        "abc1234",
		ImplCycles:     1,
		WorkspaceJobID: "impl-1",
	}

	if err := runCodeReviewAndReviseLoop(&fakeDurableContext{}, rt, in, state); err != nil {
		t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
	}
	if !triageReadOnly {
		t.Fatalf("expected minor triage step to run in read-only plan mode")
	}
	wantStages := []string{"code-review", "code-review-minor-triage", "demo-run", "demo-verify"}
	if !slices.Equal(stages, wantStages) {
		t.Fatalf("stages = %v, want %v", stages, wantStages)
	}
	if state.ReviewVerdict != "approve" {
		t.Fatalf("ReviewVerdict = %q, want approve", state.ReviewVerdict)
	}
	if !slices.Contains(state.Trace, "minor-triage:code-review:1:auto-approved") || !slices.Contains(state.Trace, "code-review:1:approve") {
		t.Fatalf("unexpected trace: %v", state.Trace)
	}
	var foundCodeFindings *cockpit.AdversaryFindingsPayload
	for _, ev := range pub.events {
		if ev.env.Type == cockpit.EventAdversaryFindings && ev.env.AdversaryFindings != nil && ev.env.AdversaryFindings.StepID == "code-review" {
			foundCodeFindings = ev.env.AdversaryFindings
		}
	}
	if foundCodeFindings == nil {
		t.Fatalf("expected AdversaryFindings event for code-review")
	}
	if foundCodeFindings.Verdict != "approve" || foundCodeFindings.Resolution != cockpit.AdversaryResolutionAutoApprovedMinor {
		t.Fatalf("unexpected AdversaryFindings payload: %+v", foundCodeFindings)
	}
	if !strings.Contains(foundCodeFindings.Summary, "Auto-approved (minor findings ignored by author)") {
		t.Fatalf("expected auto-approved summary, got %q", foundCodeFindings.Summary)
	}
}

func TestCodeReviewLoopMinorOnlyAuthorEscalated(t *testing.T) {
	t.Parallel()

	var implementPrompts []string
	reviewCycle := 0
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			switch call.stage {
			case "code-review":
				reviewCycle++
				if reviewCycle == 1 {
					return microvm.Result{
						ID:    "cr-1",
						State: "completed",
						Stdout: mustJSON(t, agyJSONOutput{
							Status: "SUCCESS",
							Response: mustJSON(t, reviewVerdict{
								Verdict: "revise",
								Summary: "Minor findings",
								Findings: []reviewFinding{
									{Severity: "nit", Path: "a.go", Line: 5, Message: "IGNORE_THIS_NIT"},
									{Severity: "minor", Path: "b.go", Line: 12, Message: "MUST_FIX_EDGE_CASE"},
								},
							}),
						}),
					}, nil
				}
				return microvm.Result{
					ID:     "cr-2",
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"LGTM"}`}),
				}, nil
			case "code-review-minor-triage":
				return microvm.Result{
					ID:    "triage-1",
					State: "completed",
					Stdout: mustJSON(t, agyJSONOutput{
						Status: "SUCCESS",
						Response: mustJSON(t, minorTriageVerdict{
							Decisions: []minorTriageDecision{
								{Index: 1, Decision: "ignore", Rationale: "Purely cosmetic"},
								{Index: 2, Decision: "must_fix", Rationale: "Affects empty-input behavior"},
							},
						}),
					}),
				}, nil
			case "implement":
				implementPrompts = append(implementPrompts, extractDecodedPromptFromAgyCmd(t, call.req.Command))
				return microvm.Result{ID: "impl-2", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Fixed"})}, nil
			case "push-pr":
				return microvm.Result{ID: "push-2", State: "completed", Stdout: "HEAD_SHA=def5678\n"}, nil
			case "verify-ci":
				return microvm.Result{ID: "ci-2", State: "completed"}, nil
			case "demo-run":
				return microvm.Result{ID: "demo-run", State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{
					ID:     "demo-verify",
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo ok"}`}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := devFlowRuntime{
		sandbox: sb,
		prompts: mustTestPrompts(t),
	}
	in := devFlowInput{
		IssueID:       "SAC-507",
		Title:         "Escalated minor test",
		CIMode:        "local",
		VerifyCommand: "go test ./...",
		MaxImplCycles: 3,
		MaxCICycles:   2,
	}.withDefaults()
	state := &devFlowState{
		IssueID:        "SAC-507",
		Title:          "Escalated minor test",
		Repo:           "sachin/hatchery-test",
		Branch:         "hatchery/sac-507",
		HeadSHA:        "abc1234",
		CIMode:         "local",
		VerifyCommand:  "go test ./...",
		ImplCycles:     1,
		WorkspaceJobID: "impl-1",
	}

	if err := runCodeReviewAndReviseLoop(&fakeDurableContext{}, rt, in, state); err != nil {
		t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
	}
	if len(implementPrompts) != 1 {
		t.Fatalf("implementPrompts count = %d, want 1", len(implementPrompts))
	}
	if !strings.Contains(implementPrompts[0], "MUST_FIX_EDGE_CASE") {
		t.Fatalf("expected must_fix finding in revision prompt")
	}
	if strings.Contains(implementPrompts[0], "IGNORE_THIS_NIT") {
		t.Fatalf("ignored nit finding should NOT be passed to targeted revision")
	}
	if !slices.Contains(state.Trace, "minor-triage:code-review:1:must-fix") {
		t.Fatalf("trace missing minor-triage must-fix: %v", state.Trace)
	}
}

func TestCodeReviewLoopMixedSeverities(t *testing.T) {
	t.Parallel()

	var implementPrompts []string
	reviewCycle := 0
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			switch call.stage {
			case "code-review":
				reviewCycle++
				if reviewCycle == 1 {
					return microvm.Result{
						ID:    "cr-1",
						State: "completed",
						Stdout: mustJSON(t, agyJSONOutput{
							Status: "SUCCESS",
							Response: mustJSON(t, reviewVerdict{
								Verdict: "revise",
								Summary: "Mixed findings",
								Findings: []reviewFinding{
									{Severity: "major", Path: "api.go", Line: 42, Message: "BLOCKING_MAJOR_BUG"},
									{Severity: "suggestion", Path: "api.go", Line: 99, Message: "OPTIONAL_SUGGESTION"},
								},
							}),
						}),
					}, nil
				}
				return microvm.Result{
					ID:     "cr-2",
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"LGTM"}`}),
				}, nil
			case "code-review-minor-triage":
				t.Fatalf("minor-triage must NOT run when blocking findings exist")
				return microvm.Result{}, nil
			case "implement":
				implementPrompts = append(implementPrompts, extractDecodedPromptFromAgyCmd(t, call.req.Command))
				return microvm.Result{ID: "impl-2", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Fixed"})}, nil
			case "push-pr":
				return microvm.Result{ID: "push-2", State: "completed", Stdout: "HEAD_SHA=def5678\n"}, nil
			case "verify-ci":
				return microvm.Result{ID: "ci-2", State: "completed"}, nil
			case "demo-run":
				return microvm.Result{ID: "demo-run", State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{
					ID:     "demo-verify",
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo ok"}`}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := devFlowRuntime{sandbox: sb, prompts: mustTestPrompts(t)}
	in := devFlowInput{
		IssueID:       "SAC-507",
		Title:         "Mixed severity test",
		CIMode:        "local",
		VerifyCommand: "go test ./...",
		MaxImplCycles: 3,
		MaxCICycles:   2,
	}.withDefaults()
	state := &devFlowState{
		IssueID:        "SAC-507",
		Title:          "Mixed severity test",
		Repo:           "sachin/hatchery-test",
		Branch:         "hatchery/sac-507",
		HeadSHA:        "abc1234",
		CIMode:         "local",
		VerifyCommand:  "go test ./...",
		ImplCycles:     1,
		WorkspaceJobID: "impl-1",
	}

	if err := runCodeReviewAndReviseLoop(&fakeDurableContext{}, rt, in, state); err != nil {
		t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
	}
	if len(implementPrompts) != 1 {
		t.Fatalf("implementPrompts count = %d, want 1", len(implementPrompts))
	}
	p := implementPrompts[0]
	if !strings.Contains(p, "Required Fixes (Blocking Findings)") || !strings.Contains(p, "BLOCKING_MAJOR_BUG") {
		t.Fatalf("expected blocking section in prompt:\n%s", p)
	}
	if !strings.Contains(p, "Optional / Non-Blocking Notes (May Be Skipped)") || !strings.Contains(p, "OPTIONAL_SUGGESTION") {
		t.Fatalf("expected optional minor section in prompt:\n%s", p)
	}
	if !slices.Contains(state.Trace, "minor-triage:code-review:1:mixed-blocking") {
		t.Fatalf("trace missing mixed-blocking: %v", state.Trace)
	}
}

func TestProposalReviewLoopMinorOnlyAuthorIgnored(t *testing.T) {
	t.Parallel()

	var stages []string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.stage)
			switch call.stage {
			case "propose":
				return microvm.Result{ID: "prop-1", State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Proposal drafted"})}, nil
			case "proposal-review":
				return microvm.Result{
					ID:    "prop-rev-1",
					State: "completed",
					Stdout: mustJSON(t, agyJSONOutput{
						Status: "SUCCESS",
						Response: mustJSON(t, reviewVerdict{
							Verdict: "revise",
							Summary: "Minor wording suggestion",
							Findings: []reviewFinding{
								{Severity: "suggestion", Path: "proposal.md", Line: 3, Message: "Rephrase intro sentence"},
							},
						}),
					}),
				}, nil
			case "proposal-review-minor-triage":
				return microvm.Result{
					ID:    "prop-triage-1",
					State: "completed",
					Stdout: mustJSON(t, agyJSONOutput{
						Status: "SUCCESS",
						Response: mustJSON(t, minorTriageVerdict{
							Decisions: []minorTriageDecision{
								{Index: 1, Decision: "ignore", Rationale: "Wording is already clear"},
							},
						}),
					}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := devFlowRuntime{sandbox: sb, prompts: mustTestPrompts(t)}
	in := devFlowInput{IssueID: "SAC-507", Title: "Proposal triage", MaxPlanCycles: 3}.withDefaults()
	state := &devFlowState{IssueID: "SAC-507", Title: "Proposal triage", WorkspaceJobID: "ws-0"}

	verdict, err := runProposalReviewLoop(&fakeDurableContext{}, rt, in, state, "")
	if err != nil {
		t.Fatalf("runProposalReviewLoop: %v", err)
	}
	if verdict.Verdict != "approve" || verdict.Resolution != reviewResolutionAutoApprovedMinor {
		t.Fatalf("unexpected verdict: %+v", verdict)
	}
	wantStages := []string{"propose", "proposal-review", "proposal-review-minor-triage"}
	if !slices.Equal(stages, wantStages) {
		t.Fatalf("stages = %v, want %v", stages, wantStages)
	}
	if !slices.Contains(state.Trace, "minor-triage:proposal-review:1:auto-approved") || !slices.Contains(state.Trace, "proposal-review:1:approve") {
		t.Fatalf("unexpected trace: %v", state.Trace)
	}
}

func TestBugFlowMinorOnlyAuthorIgnored(t *testing.T) {
	t.Parallel()

	var stages []string
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.stage)
			switch call.stage {
			case "code-review":
				return microvm.Result{
					ID:    "bug-cr-1",
					State: "completed",
					Stdout: mustJSON(t, agyJSONOutput{
						Status: "SUCCESS",
						Response: mustJSON(t, reviewVerdict{
							Verdict: "revise",
							Summary: "Minor nits only",
							Findings: []reviewFinding{
								{Severity: "low", Path: "fix.go", Line: 8, Message: "Combine two if checks"},
								{Severity: "nit", Path: "fix_test.go", Line: 14, Message: "Use t.Helper()"},
							},
						}),
					}),
				}, nil
			case "code-review-minor-triage":
				return microvm.Result{
					ID:    "bug-triage-1",
					State: "completed",
					Stdout: mustJSON(t, agyJSONOutput{
						Status: "SUCCESS",
						Response: mustJSON(t, minorTriageVerdict{
							Decisions: []minorTriageDecision{
								{Index: 1, Decision: "ignore", Rationale: "Separate checks are clearer"},
								{Index: 2, Decision: "ignore", Rationale: "Single-use test helper"},
							},
						}),
					}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q (expected no fix-bug or push-bug-fix)", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	fg := &fakeForgeProvider{}
	rt := devFlowRuntime{
		sandbox: sb,
		prompts: mustTestPrompts(t),
		forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := devFlowInput{IssueID: "SAC-507", Title: "Bug minor triage", MaxImplCycles: 3}.withDefaults()
	state := &devFlowState{
		IssueID:        "SAC-507",
		Title:          "Bug minor triage",
		Repo:           "sachin/hatchery-test",
		PRNumber:       42,
		HeadSHA:        "deadbeef",
		ImplCycles:     1,
		WorkspaceJobID: "bug-fix-1",
	}

	if err := runBugReviewAndReviseLoop(&fakeDurableContext{}, rt, fg, true, in, state); err != nil {
		t.Fatalf("runBugReviewAndReviseLoop: %v", err)
	}
	wantStages := []string{"code-review", "code-review-minor-triage"}
	if !slices.Equal(stages, wantStages) {
		t.Fatalf("stages = %v, want %v", stages, wantStages)
	}
	if state.ReviewVerdict != "approve" {
		t.Fatalf("ReviewVerdict = %q, want approve", state.ReviewVerdict)
	}
	if len(fg.submittedReviews) != 1 {
		t.Fatalf("expected 1 PR review, got %d", len(fg.submittedReviews))
	}
	body := fg.submittedReviews[0].Body
	if !strings.Contains(body, "APPROVED (minor findings ignored by author)") ||
		!strings.Contains(body, "Author Minor-Findings Triage (Ignored)") ||
		!strings.Contains(body, "Separate checks are clearer") {
		t.Fatalf("unexpected PR review body:\n%s", body)
	}
}

var _ = trajectory.VerdictFinding{}
