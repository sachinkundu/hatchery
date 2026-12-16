package workflowrt

import (
	"slices"
	"testing"
	"time"
)

func TestNewBaseFlowDefaultsAndZeroValueSafety(t *testing.T) {
	bf := NewBaseFlow(Runtime{})
	gotCI := bf.CIWaitPolicy()
	wantCI := CIWaitPolicy{
		NoChecksGrace:  3 * time.Minute,
		MaxWait:        60 * time.Minute,
		SafetyInterval: 20 * time.Second,
	}
	if gotCI != wantCI {
		t.Fatalf("NewBaseFlow().CIWaitPolicy() = %+v, want %+v", gotCI, wantCI)
	}
	wantSevs := DefaultReviewPolicy().NonBlockingSeverities
	if !slices.Equal(bf.ReviewPolicy().NonBlockingSeverities, wantSevs) {
		t.Fatalf("NewBaseFlow().ReviewPolicy().NonBlockingSeverities = %v, want %v", bf.ReviewPolicy().NonBlockingSeverities, wantSevs)
	}

	var zero BaseFlow
	if got := zero.CIWaitPolicy(); got != wantCI {
		t.Fatalf("zero BaseFlow.CIWaitPolicy() = %+v, want %+v", got, wantCI)
	}
	if !slices.Equal(zero.ReviewPolicy().NonBlockingSeverities, wantSevs) {
		t.Fatalf("zero BaseFlow.ReviewPolicy().NonBlockingSeverities = %v, want %v", zero.ReviewPolicy().NonBlockingSeverities, wantSevs)
	}
}

func TestBaseFlowClassifyReviewFindingsAndPolicyOverrides(t *testing.T) {
	t.Parallel()

	verdict := ReviewVerdict{
		Verdict: "revise",
		Findings: []ReviewFinding{
			{Severity: "critical", Message: "Remote code execution"},
			{Severity: "high", Message: "Auth bypass"},
			{Severity: "major", Message: "Data race"},
			{Severity: "medium", Message: "Refactor repeated error handling"},
			{Severity: "minor", Message: "Rename helper"},
			{Severity: "low", Message: "Simplify boolean"},
			{Severity: "info", Message: "Add doc comment"},
			{Severity: "nit", Message: "Whitespace"},
			{Severity: "suggestion", Message: "Use slices.Contains"},
			{Severity: "", Message: "Unlabelled"},
			{Severity: "medium", Message: "   "},
		},
	}

	// Default BaseFlow treats critical/high/major + malformed/unlabelled as blocking, and medium..suggestion as non-blocking.
	bf := NewBaseFlow(Runtime{})
	gotDefault := bf.ClassifyReviewFindings(verdict)
	if len(gotDefault.Blocking) != 5 {
		t.Fatalf("default Blocking count = %d, want 5: %+v", len(gotDefault.Blocking), gotDefault.Blocking)
	}
	if len(gotDefault.NonBlocking) != 6 {
		t.Fatalf("default NonBlocking count = %d, want 6: %+v", len(gotDefault.NonBlocking), gotDefault.NonBlocking)
	}

	// Zero-value BaseFlow uses identical defaults.
	var zero BaseFlow
	gotZero := zero.ClassifyReviewFindings(verdict)
	if len(gotZero.Blocking) != 5 || len(gotZero.NonBlocking) != 6 {
		t.Fatalf("zero BaseFlow classification = (%d blocking, %d non-blocking), want (5, 6)", len(gotZero.Blocking), len(gotZero.NonBlocking))
	}

	// Explicit custom policy excluding medium makes medium blocking while keeping minor/nit non-blocking.
	strict := NewBaseFlow(Runtime{}, WithReviewPolicy(ReviewPolicy{NonBlockingSeverities: []string{"minor", "nit", "  "}}))
	gotStrict := strict.ClassifyReviewFindings(verdict)
	if len(gotStrict.NonBlocking) != 2 {
		t.Fatalf("custom NonBlocking count = %d, want 2: %+v", len(gotStrict.NonBlocking), gotStrict.NonBlocking)
	}
	if len(gotStrict.Blocking) != 9 {
		t.Fatalf("custom Blocking count = %d, want 9: %+v", len(gotStrict.Blocking), gotStrict.Blocking)
	}

	// Explicit non-nil empty slice fails closed on all findings.
	allBlocking := NewBaseFlow(Runtime{}, WithReviewPolicy(ReviewPolicy{NonBlockingSeverities: []string{}}))
	gotAllBlocking := allBlocking.ClassifyReviewFindings(verdict)
	if len(gotAllBlocking.NonBlocking) != 0 || len(gotAllBlocking.Blocking) != len(verdict.Findings) {
		t.Fatalf("empty policy classification = (%d blocking, %d non-blocking), want (%d, 0)", len(gotAllBlocking.Blocking), len(gotAllBlocking.NonBlocking), len(verdict.Findings))
	}

	// Explicit nil slice preserves defaults.
	nilOverride := NewBaseFlow(Runtime{}, WithReviewPolicy(ReviewPolicy{NonBlockingSeverities: nil}))
	if !slices.Equal(nilOverride.ReviewPolicy().NonBlockingSeverities, DefaultReviewPolicy().NonBlockingSeverities) {
		t.Fatalf("nil ReviewPolicy override did not preserve defaults: %v", nilOverride.ReviewPolicy().NonBlockingSeverities)
	}
}

func TestWithCIWaitPolicyGuardsZeroAndNegativeValues(t *testing.T) {
	bf := NewBaseFlow(
		Runtime{},
		nil,
		WithCIWaitPolicy(CIWaitPolicy{
			NoChecksGrace:  0,
			MaxWait:        -10 * time.Minute,
			SafetyInterval: -1 * time.Second,
		}),
	)
	want := DefaultCIWaitPolicy()
	if got := bf.CIWaitPolicy(); got != want {
		t.Fatalf("zero/negative overrides dropped safety defaults: got %+v, want %+v", got, want)
	}

	partial := NewBaseFlow(
		Runtime{},
		WithCIWaitPolicy(CIWaitPolicy{MaxWait: 15 * time.Minute}),
		WithCIWaitPolicy(CIWaitPolicy{NoChecksGrace: 90 * time.Second, SafetyInterval: 0}),
	)
	wantPartial := CIWaitPolicy{
		NoChecksGrace:  90 * time.Second,
		MaxWait:        15 * time.Minute,
		SafetyInterval: DefaultCISafetyInterval,
	}
	if got := partial.CIWaitPolicy(); got != wantPartial {
		t.Fatalf("partial CIWaitPolicy overrides = %+v, want %+v", got, wantPartial)
	}
}

func TestWithReviewPolicyDefensiveCopyAndRuntimeHelpersPreservePolicies(t *testing.T) {
	inputSevs := []string{"minor", "nit"}
	bf := NewBaseFlow(
		Runtime{WorkerEnv: "staging"},
		WithCIWaitPolicy(CIWaitPolicy{
			NoChecksGrace:  2 * time.Minute,
			MaxWait:        20 * time.Minute,
			SafetyInterval: 5 * time.Second,
		}),
		WithReviewPolicy(ReviewPolicy{NonBlockingSeverities: inputSevs}),
	)
	inputSevs[0] = "critical"

	rp := bf.ReviewPolicy()
	if !slices.Equal(rp.NonBlockingSeverities, []string{"minor", "nit"}) {
		t.Fatalf("ReviewPolicy mutated via caller slice: got %v", rp.NonBlockingSeverities)
	}
	rp.NonBlockingSeverities[1] = "blocker"
	if !slices.Equal(bf.ReviewPolicy().NonBlockingSeverities, []string{"minor", "nit"}) {
		t.Fatalf("ReviewPolicy mutated via getter slice: got %v", bf.ReviewPolicy().NonBlockingSeverities)
	}

	derived := bf.WithLinearFor(true).WithProjectImage("custom.ext4").WithRuntime(Runtime{WorkerEnv: "prod"})
	if derived.WorkerEnv != "prod" {
		t.Fatalf("WithRuntime WorkerEnv = %q, want prod", derived.WorkerEnv)
	}
	if derived.CIWaitPolicy().MaxWait != 20*time.Minute {
		t.Fatalf("derived CIWaitPolicy lost MaxWait: %+v", derived.CIWaitPolicy())
	}
	if !slices.Equal(derived.ReviewPolicy().NonBlockingSeverities, []string{"minor", "nit"}) {
		t.Fatalf("derived ReviewPolicy lost severities: %v", derived.ReviewPolicy().NonBlockingSeverities)
	}
	if opts := derived.SandboxTaskOpts(); len(opts) == 0 {
		t.Fatal("expected non-empty SandboxTaskOpts")
	}
}
