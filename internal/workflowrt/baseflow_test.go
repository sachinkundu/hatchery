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
	if bf.ReviewPolicy().NonBlockingSeverities != nil {
		t.Fatalf("NewBaseFlow().ReviewPolicy().NonBlockingSeverities = %v, want nil", bf.ReviewPolicy().NonBlockingSeverities)
	}

	var zero BaseFlow
	if got := zero.CIWaitPolicy(); got != wantCI {
		t.Fatalf("zero BaseFlow.CIWaitPolicy() = %+v, want %+v", got, wantCI)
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
