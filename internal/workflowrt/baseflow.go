package workflowrt

import (
	"slices"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

const (
	DefaultCINoChecksGrace  = 3 * time.Minute
	DefaultCIMaxWait        = 60 * time.Minute
	DefaultCISafetyInterval = 20 * time.Second
)

// CIWaitPolicy bounds pending CI waits across all workflows.
// Zero or negative values fall back to safe defaults so bounds cannot be silently dropped.
type CIWaitPolicy struct {
	NoChecksGrace  time.Duration
	MaxWait        time.Duration
	SafetyInterval time.Duration
}

// DefaultCIWaitPolicy returns the standard safe CI wait bounds.
func DefaultCIWaitPolicy() CIWaitPolicy {
	return CIWaitPolicy{
		NoChecksGrace:  DefaultCINoChecksGrace,
		MaxWait:        DefaultCIMaxWait,
		SafetyInterval: DefaultCISafetyInterval,
	}
}

func normalizeCIWaitPolicy(p CIWaitPolicy) CIWaitPolicy {
	out := DefaultCIWaitPolicy()
	if p.NoChecksGrace > 0 {
		out.NoChecksGrace = p.NoChecksGrace
	}
	if p.MaxWait > 0 {
		out.MaxWait = p.MaxWait
	}
	if p.SafetyInterval > 0 {
		out.SafetyInterval = p.SafetyInterval
	}
	return out
}

// ReviewPolicy configures workflow-level automated review triage behavior.
// A nil NonBlockingSeverities slice preserves the default severity classification.
type ReviewPolicy struct {
	NonBlockingSeverities []string
}

func cloneReviewPolicy(p ReviewPolicy) ReviewPolicy {
	return ReviewPolicy{
		NonBlockingSeverities: slices.Clone(p.NonBlockingSeverities),
	}
}

// BaseFlowOption customizes a BaseFlow during construction.
type BaseFlowOption func(*BaseFlow)

// WithCIWaitPolicy overrides positive fields of the flow's CIWaitPolicy while
// keeping safe defaults for any zero or negative fields.
func WithCIWaitPolicy(policy CIWaitPolicy) BaseFlowOption {
	return func(b *BaseFlow) {
		cur := b.CIWaitPolicy()
		if policy.NoChecksGrace > 0 {
			cur.NoChecksGrace = policy.NoChecksGrace
		}
		if policy.MaxWait > 0 {
			cur.MaxWait = policy.MaxWait
		}
		if policy.SafetyInterval > 0 {
			cur.SafetyInterval = policy.SafetyInterval
		}
		b.ciWait = cur
	}
}

// WithReviewPolicy sets the flow's ReviewPolicy.
func WithReviewPolicy(policy ReviewPolicy) BaseFlowOption {
	return func(b *BaseFlow) {
		b.review = cloneReviewPolicy(policy)
	}
}

// BaseFlow is the shared template embedded by all Hatchery workflow packages.
// It wraps Runtime together with typed flow-level policies and inherited helpers.
type BaseFlow struct {
	Runtime
	ciWait CIWaitPolicy
	review ReviewPolicy
}

// NewBaseFlow constructs a BaseFlow with safe default policies and applies any options.
func NewBaseFlow(rt Runtime, opts ...BaseFlowOption) BaseFlow {
	b := BaseFlow{
		Runtime: rt,
		ciWait:  DefaultCIWaitPolicy(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&b)
		}
	}
	b.ciWait = normalizeCIWaitPolicy(b.ciWait)
	return b
}

// CIWaitPolicy returns the effective CIWaitPolicy with safe defaults enforced.
func (b BaseFlow) CIWaitPolicy() CIWaitPolicy {
	return normalizeCIWaitPolicy(b.ciWait)
}

// ReviewPolicy returns a defensive copy of the flow's ReviewPolicy.
func (b BaseFlow) ReviewPolicy() ReviewPolicy {
	return cloneReviewPolicy(b.review)
}

// WithRuntime returns a copy of BaseFlow with rt replaced while preserving policies.
func (b BaseFlow) WithRuntime(rt Runtime) BaseFlow {
	b.Runtime = rt
	return b
}

// WithLinearFor returns a copy of BaseFlow with Linear disabled when skip is true.
func (b BaseFlow) WithLinearFor(skip bool) BaseFlow {
	b.Runtime = b.Runtime.WithLinearFor(skip)
	return b
}

// WithLinearForFlow returns a copy of BaseFlow with Linear disabled when either input or state skips Linear.
func (b BaseFlow) WithLinearForFlow(in DevFlowInput, state DevFlowState) BaseFlow {
	b.Runtime = b.Runtime.WithLinearForFlow(in, state)
	return b
}

// WithProjectImage returns a copy of BaseFlow targeting the given project rootfs image.
func (b BaseFlow) WithProjectImage(image string) BaseFlow {
	b.Runtime = b.Runtime.WithProjectImage(image)
	return b
}

// WithCodeRunner returns a copy of BaseFlow bound to the state's code runner while preserving policies.
func (b BaseFlow) WithCodeRunner(state DevFlowState) (BaseFlow, error) {
	codeRT, err := b.Runtime.WithCodeRunner(state)
	if err != nil {
		return BaseFlow{}, err
	}
	b.Runtime = codeRT
	return b, nil
}

// SandboxTaskOpts forwards to workflowrt.SandboxTaskOpts for task registration.
func (b BaseFlow) SandboxTaskOpts(parents ...*hatchet.Task) []hatchet.TaskOption {
	return SandboxTaskOpts(parents...)
}
