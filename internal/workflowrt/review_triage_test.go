package workflowrt

import (
	"errors"
	"slices"
	"testing"

	"hatchery/internal/microvm"
	"hatchery/internal/workflowrt/flowtest"
)

func TestClassifyReviewFindings(t *testing.T) {
	t.Parallel()

	verdict := ReviewVerdict{
		Verdict: "revise",
		Findings: []ReviewFinding{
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

	got := ClassifyReviewFindings(verdict)
	if len(got.Blocking) != 6 {
		t.Fatalf("Blocking count = %d, want 6: %+v", len(got.Blocking), got.Blocking)
	}
	if len(got.NonBlocking) != 6 {
		t.Fatalf("NonBlocking count = %d, want 6: %+v", len(got.NonBlocking), got.NonBlocking)
	}
	if !IsNonBlockingSeverity("medium") || !IsNonBlockingSeverity(" MEDIUM ") {
		t.Fatalf("expected medium severity to be non-blocking")
	}
	for _, blocking := range []string{"critical", "high", "major", "", "unknown"} {
		if IsNonBlockingSeverity(blocking) {
			t.Fatalf("expected severity %q to be blocking", blocking)
		}
	}
}

func TestTriageReviewVerdictMediumSeverityAndCustomPolicy(t *testing.T) {
	t.Parallel()

	mediumVerdict := ReviewVerdict{
		Verdict: "revise",
		Summary: "Medium maintainability note",
		Findings: []ReviewFinding{
			{Severity: "medium", Path: "svc.go", Line: 42, Message: "Consider extracting helper"},
		},
	}

	t.Run("default BaseFlow triages medium-only findings and auto-approves when ignored", func(t *testing.T) {
		t.Parallel()
		triageCalls := 0
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				if call.Stage == "code-review-minor-triage" {
					triageCalls++
					return microvm.Result{
						ID:    "triage-med-1",
						State: "completed",
						Stdout: flowtest.MustJSON(t, AgyJSONOutput{
							Status: "SUCCESS",
							Response: flowtest.MustJSON(t, MinorTriageVerdict{
								Decisions: []MinorTriageDecision{
									{Index: 1, Decision: "ignore", Rationale: "Current helper boundary is clear"},
								},
							}),
						}),
					}, nil
				}
				return microvm.Result{}, nil
			},
		}
		state := &DevFlowState{IssueID: "SAC-537", Title: "Medium triage"}
		got, _ := NewBaseFlow(Runtime{Sandbox: sb}).TriageReviewVerdictIfNeeded(
			&flowtest.FakeDurableContext{},
			DevFlowInput{}.WithDefaults(),
			state,
			MinorTriageSpec{Workflow: "dev-flow", Stage: "code-review", Cycle: 1, AuthorRole: "implementer"},
			mediumVerdict,
		)
		if triageCalls != 1 {
			t.Fatalf("triageCalls = %d, want 1", triageCalls)
		}
		if got.Verdict != "approve" || got.Resolution != ReviewResolutionAutoApprovedMinor {
			t.Fatalf("unexpected triaged verdict: %+v", got)
		}
	})

	t.Run("custom BaseFlow policy excluding medium keeps medium blocking without triage call", func(t *testing.T) {
		t.Parallel()
		triageCalls := 0
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				triageCalls++
				return microvm.Result{}, nil
			},
		}
		bf := NewBaseFlow(Runtime{Sandbox: sb}, WithReviewPolicy(ReviewPolicy{NonBlockingSeverities: []string{"minor", "nit"}}))
		state := &DevFlowState{IssueID: "SAC-537", Title: "Strict policy"}
		got, _ := bf.TriageReviewVerdictIfNeeded(
			&flowtest.FakeDurableContext{},
			DevFlowInput{}.WithDefaults(),
			state,
			MinorTriageSpec{Workflow: "dev-flow", Stage: "code-review", Cycle: 1, AuthorRole: "implementer"},
			mediumVerdict,
		)
		if triageCalls != 0 {
			t.Fatalf("triageCalls = %d, want 0 for custom strict policy", triageCalls)
		}
		if got.Verdict != "revise" {
			t.Fatalf("Verdict = %q, want revise", got.Verdict)
		}
	})
}

func TestTriageReviewVerdictFailClosedCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		verdict        ReviewVerdict
		triageStdout   string
		triageErr      error
		wantTriageCall bool
		wantTrace      string
	}{
		{
			name: "empty findings revise fails closed without triage call",
			verdict: ReviewVerdict{
				Verdict:  "revise",
				Summary:  "Needs work",
				Feedback: "Please fix",
			},
			wantTriageCall: false,
		},
		{
			name: "unstructured issues-only revise fails closed without triage call",
			verdict: ReviewVerdict{
				Verdict: "revise",
				Summary: "Issues found",
				Issues:  []string{"Something broke"},
			},
			wantTriageCall: false,
		},
		{
			name: "unknown severity fails closed without triage call",
			verdict: ReviewVerdict{
				Verdict: "revise",
				Summary: "Unknown severity",
				Findings: []ReviewFinding{
					{Severity: "weird", Message: "Check this"},
				},
			},
			wantTriageCall: false,
		},
		{
			name: "minor-only triage sandbox error fails closed",
			verdict: ReviewVerdict{
				Verdict: "revise",
				Summary: "Minor polish",
				Findings: []ReviewFinding{
					{Severity: "minor", Message: "Prefer const"},
				},
			},
			triageErr:      errors.New("sandbox timeout"),
			wantTriageCall: true,
			wantTrace:      "minor-triage:code-review:1:fail-closed",
		},
		{
			name: "minor-only triage invalid json fails closed",
			verdict: ReviewVerdict{
				Verdict: "revise",
				Summary: "Minor polish",
				Findings: []ReviewFinding{
					{Severity: "info", Message: "Add comment"},
				},
			},
			triageStdout:   flowtest.MustJSON(t, AgyJSONOutput{Status: "SUCCESS", Response: `{"decisions":[]}`}),
			wantTriageCall: true,
			wantTrace:      "minor-triage:code-review:1:fail-closed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			triageCalls := 0
			sb := &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					if call.Stage == "code-review-minor-triage" {
						triageCalls++
						if tc.triageErr != nil {
							return microvm.Result{ID: "triage-1"}, tc.triageErr
						}
						return microvm.Result{ID: "triage-1", State: "completed", Stdout: tc.triageStdout}, nil
					}
					return microvm.Result{}, nil
				},
			}
			rt := Runtime{Sandbox: sb}
			state := &DevFlowState{IssueID: "SAC-507", Title: "Triage test"}
			got, _ := TriageReviewVerdictIfNeeded(
				&flowtest.FakeDurableContext{},
				rt,
				DevFlowInput{}.WithDefaults(),
				state,
				MinorTriageSpec{Workflow: "dev-flow", Stage: "code-review", Cycle: 1, AuthorRole: "implementer"},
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
