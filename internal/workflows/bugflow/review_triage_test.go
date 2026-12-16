package bugflow

import (
	"slices"
	"strings"
	"testing"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
	"hatchery/internal/trajectory"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func TestBugFlowMinorOnlyAuthorIgnored(t *testing.T) {
	t.Parallel()

	var stages []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, call.Stage)
			switch call.Stage {
			case "code-review":
				return microvm.Result{
					ID:    "bug-cr-1",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, workflowrt.ReviewVerdict{
							Verdict: "revise",
							Summary: "Minor nits only",
							Findings: []workflowrt.ReviewFinding{
								{Severity: "medium", Path: "fix.go", Line: 4, Message: "Consider extracting small helper"},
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
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status: "SUCCESS",
						Response: flowtest.MustJSON(t, workflowrt.MinorTriageVerdict{
							Decisions: []workflowrt.MinorTriageDecision{
								{Index: 1, Decision: "ignore", Rationale: "Inline logic keeps fix localized"},
								{Index: 2, Decision: "ignore", Rationale: "Separate checks are clearer"},
								{Index: 3, Decision: "ignore", Rationale: "Single-use test helper"},
							},
						}),
					}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q (expected no fix-bug or push-bug-fix)", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	fg := &flowtest.FakeForgeProvider{}
	rt := workflowrt.Runtime{
		Sandbox: sb,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := workflowrt.DevFlowInput{IssueID: "SAC-507", Title: "Bug minor triage", MaxImplCycles: 3}.WithDefaults()
	state := &workflowrt.DevFlowState{
		IssueID:        "SAC-507",
		Title:          "Bug minor triage",
		Repo:           "sachin/hatchery-test",
		PRNumber:       42,
		HeadSHA:        "deadbeef",
		ImplCycles:     1,
		WorkspaceJobID: "bug-fix-1",
	}

	if err := runBugReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, fg, true, in, state); err != nil {
		t.Fatalf("runBugReviewAndReviseLoop: %v", err)
	}
	wantStages := []string{"code-review", "code-review-minor-triage"}
	if !slices.Equal(stages, wantStages) {
		t.Fatalf("stages = %v, want %v", stages, wantStages)
	}
	if state.ReviewVerdict != "approve" {
		t.Fatalf("ReviewVerdict = %q, want approve", state.ReviewVerdict)
	}
	if len(fg.SubmittedReviews) != 1 {
		t.Fatalf("expected 1 PR review, got %d", len(fg.SubmittedReviews))
	}
	body := fg.SubmittedReviews[0].Body
	if !strings.Contains(body, "APPROVED (minor findings ignored by author)") ||
		!strings.Contains(body, "Author Minor-Findings Triage (Ignored)") ||
		!strings.Contains(body, "Separate checks are clearer") {
		t.Fatalf("unexpected PR review body:\n%s", body)
	}
}

var _ = trajectory.VerdictFinding{}
