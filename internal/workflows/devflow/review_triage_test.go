package devflow

import (
	"slices"
	"strings"
	"testing"

	"hatchery/internal/cockpit"
	"hatchery/internal/microvm"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func TestCodeReviewLoopMinorOnlyAuthorIgnored(t *testing.T) {
	t.Parallel()

	var stages []string
	var triageReadOnly bool
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.Stage)
			switch call.Stage {
			case "code-review":
				return microvm.Result{
					ID:    "cr-1",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, workflowrt.ReviewVerdict{
							Verdict: "revise",
							Summary: "Two minor style nits",
							Findings: []workflowrt.ReviewFinding{
								{Severity: "minor", Path: "main.go", Line: 10, Message: "Rename helper"},
								{Severity: "info", Path: "main.go", Line: 20, Message: "Optional doc comment"},
							},
						}),
					}),
				}, nil
			case "code-review-minor-triage":
				triageReadOnly = strings.Contains(call.Req.Command, "--mode") && strings.Contains(call.Req.Command, "'plan'")
				return microvm.Result{
					ID:    "triage-1",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, workflowrt.MinorTriageVerdict{
							Decisions: []workflowrt.MinorTriageDecision{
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
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo verified"}`}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q (expected no revision or push)", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	pub := &flowtest.FakeCockpitPublisher{}
	rt := workflowrt.Runtime{
		Sandbox: sb,
		Prompts: flowtest.MustTestPrompts(t),
		Cockpit: pub,
	}
	in := workflowrt.DevFlowInput{
		IssueID:       "SAC-507",
		Title:         "Minor triage test",
		MaxImplCycles: 3,
	}.WithDefaults()
	state := &workflowrt.DevFlowState{
		IssueID:        "SAC-507",
		Title:          "Minor triage test",
		Repo:           "sachin/hatchery-test",
		Branch:         "hatchery/sac-507",
		HeadSHA:        "abc1234",
		ImplCycles:     1,
		WorkspaceJobID: "impl-1",
	}

	if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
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
	for _, ev := range pub.Snapshot() {
		if ev.Env.Type == cockpit.EventAdversaryFindings && ev.Env.AdversaryFindings != nil && ev.Env.AdversaryFindings.StepID == "code-review" {
			foundCodeFindings = ev.Env.AdversaryFindings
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
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "code-review":
				reviewCycle++
				if reviewCycle == 1 {
					return microvm.Result{
						ID:    "cr-1",
						State: "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
							Status: "SUCCESS",
							Response: flowtest.MustJSON(t, workflowrt.ReviewVerdict{
								Verdict: "revise",
								Summary: "Minor findings",
								Findings: []workflowrt.ReviewFinding{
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
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"LGTM"}`}),
				}, nil
			case "code-review-minor-triage":
				return microvm.Result{
					ID:    "triage-1",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, workflowrt.MinorTriageVerdict{
							Decisions: []workflowrt.MinorTriageDecision{
								{Index: 1, Decision: "ignore", Rationale: "Purely cosmetic"},
								{Index: 2, Decision: "must_fix", Rationale: "Affects empty-input behavior"},
							},
						}),
					}),
				}, nil
			case "implement":
				implementPrompts = append(implementPrompts, flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command))
				return microvm.Result{ID: "impl-2", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Fixed"})}, nil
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
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo ok"}`}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sb,
		Prompts: flowtest.MustTestPrompts(t),
	}
	in := workflowrt.DevFlowInput{
		IssueID:       "SAC-507",
		Title:         "Escalated minor test",
		CIMode:        "local",
		VerifyCommand: "go test ./...",
		MaxImplCycles: 3,
		MaxCICycles:   2,
	}.WithDefaults()
	state := &workflowrt.DevFlowState{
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

	if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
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
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "code-review":
				reviewCycle++
				if reviewCycle == 1 {
					return microvm.Result{
						ID:    "cr-1",
						State: "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
							Status: "SUCCESS",
							Response: flowtest.MustJSON(t, workflowrt.ReviewVerdict{
								Verdict: "revise",
								Summary: "Mixed findings",
								Findings: []workflowrt.ReviewFinding{
									{Severity: "major", Path: "api.go", Line: 42, Message: "BLOCKING_MAJOR_BUG"},
									{Severity: "medium", Path: "api.go", Line: 70, Message: "OPTIONAL_MEDIUM_REFACTOR"},
									{Severity: "suggestion", Path: "api.go", Line: 99, Message: "OPTIONAL_SUGGESTION"},
								},
							}),
						}),
					}, nil
				}
				return microvm.Result{
					ID:     "cr-2",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"LGTM"}`}),
				}, nil
			case "code-review-minor-triage":
				t.Fatalf("minor-triage must NOT run when blocking findings exist")
				return microvm.Result{}, nil
			case "implement":
				implementPrompts = append(implementPrompts, flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command))
				return microvm.Result{ID: "impl-2", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Fixed"})}, nil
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
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo ok"}`}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
	in := workflowrt.DevFlowInput{
		IssueID:       "SAC-507",
		Title:         "Mixed severity test",
		CIMode:        "local",
		VerifyCommand: "go test ./...",
		MaxImplCycles: 3,
		MaxCICycles:   2,
	}.WithDefaults()
	state := &workflowrt.DevFlowState{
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

	if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
		t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
	}
	if len(implementPrompts) != 1 {
		t.Fatalf("implementPrompts count = %d, want 1", len(implementPrompts))
	}
	p := implementPrompts[0]
	if !strings.Contains(p, "Required Fixes (Blocking Findings)") || !strings.Contains(p, "BLOCKING_MAJOR_BUG") {
		t.Fatalf("expected blocking section in prompt:\n%s", p)
	}
	if !strings.Contains(p, "Optional / Non-Blocking Notes (May Be Skipped)") || !strings.Contains(p, "OPTIONAL_SUGGESTION") || !strings.Contains(p, "OPTIONAL_MEDIUM_REFACTOR") {
		t.Fatalf("expected optional medium/minor section in prompt:\n%s", p)
	}
	if !slices.Contains(state.Trace, "minor-triage:code-review:1:mixed-blocking") {
		t.Fatalf("trace missing mixed-blocking: %v", state.Trace)
	}
}

func TestProposalReviewLoopMinorOnlyAuthorIgnored(t *testing.T) {
	t.Parallel()

	var stages []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.Stage)
			switch call.Stage {
			case "propose":
				return microvm.Result{ID: "prop-1", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Proposal drafted"})}, nil
			case "proposal-review":
				return microvm.Result{
					ID:    "prop-rev-1",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, workflowrt.ReviewVerdict{
							Verdict: "revise",
							Summary: "Minor wording suggestion",
							Findings: []workflowrt.ReviewFinding{
								{Severity: "suggestion", Path: "proposal.md", Line: 3, Message: "Rephrase intro sentence"},
							},
						}),
					}),
				}, nil
			case "proposal-review-minor-triage":
				return microvm.Result{
					ID:    "prop-triage-1",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, workflowrt.MinorTriageVerdict{
							Decisions: []workflowrt.MinorTriageDecision{
								{Index: 1, Decision: "ignore", Rationale: "Wording is already clear"},
							},
						}),
					}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
	in := workflowrt.DevFlowInput{IssueID: "SAC-507", Title: "Proposal triage", MaxPlanCycles: 3}.WithDefaults()
	state := &workflowrt.DevFlowState{IssueID: "SAC-507", Title: "Proposal triage", WorkspaceJobID: "ws-0"}

	verdict, err := runProposalReviewLoop(&flowtest.FakeDurableContext{}, rt, in, state, "")
	if err != nil {
		t.Fatalf("runProposalReviewLoop: %v", err)
	}
	if verdict.Verdict != "approve" || verdict.Resolution != workflowrt.ReviewResolutionAutoApprovedMinor {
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

func TestCodeReviewLoopMediumOnlyAuthorIgnored(t *testing.T) {
	t.Parallel()

	var stages []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.Stage)
			switch call.Stage {
			case "code-review":
				return microvm.Result{
					ID:    "cr-med-1",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, workflowrt.ReviewVerdict{
							Verdict: "revise",
							Summary: "Medium maintainability suggestion",
							Findings: []workflowrt.ReviewFinding{
								{Severity: "medium", Path: "handler.go", Line: 88, Message: "Split helper function"},
							},
						}),
					}),
				}, nil
			case "code-review-minor-triage":
				return microvm.Result{
					ID:    "triage-med-1",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, workflowrt.MinorTriageVerdict{
							Decisions: []workflowrt.MinorTriageDecision{
								{Index: 1, Decision: "ignore", Rationale: "No correctness or user-facing impact"},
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
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo verified"}`}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q (medium-only should not force rework without triage)", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
	in := workflowrt.DevFlowInput{IssueID: "SAC-537", Title: "Medium triage test", MaxImplCycles: 3}.WithDefaults()
	state := &workflowrt.DevFlowState{
		IssueID:        "SAC-537",
		Title:          "Medium triage test",
		Repo:           "sachin/hatchery-test",
		Branch:         "hatchery/sac-537",
		HeadSHA:        "abc1234",
		ImplCycles:     1,
		WorkspaceJobID: "impl-1",
	}

	if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
		t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
	}
	wantStages := []string{"code-review", "code-review-minor-triage", "demo-run", "demo-verify"}
	if !slices.Equal(stages, wantStages) {
		t.Fatalf("stages = %v, want %v", stages, wantStages)
	}
	if state.ReviewVerdict != "approve" {
		t.Fatalf("ReviewVerdict = %q, want approve", state.ReviewVerdict)
	}
	if !slices.Contains(state.Trace, "minor-triage:code-review:1:auto-approved") {
		t.Fatalf("trace missing minor-triage auto-approved: %v", state.Trace)
	}
}
