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
