package workflowrt

import (
	"slices"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/packs"
	"hatchery/internal/prompts"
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

var defaultNonBlockingSeverities = []string{
	"medium",
	"minor",
	"low",
	"info",
	"nit",
	"suggestion",
}

// ReviewPolicy configures workflow-level automated review triage behavior.
// A nil NonBlockingSeverities slice preserves the default severity classification
// (medium, minor, low, info, nit, suggestion non-blocking; critical, high, major,
// and unlabelled/malformed findings blocking). An explicit non-nil empty slice
// treats all severities as blocking.
type ReviewPolicy struct {
	NonBlockingSeverities []string
}

// DefaultReviewPolicy returns the standard review triage policy where only
// critical, high, and major (plus unlabelled/malformed) findings force rework.
func DefaultReviewPolicy() ReviewPolicy {
	return ReviewPolicy{
		NonBlockingSeverities: slices.Clone(defaultNonBlockingSeverities),
	}
}

func cloneReviewPolicy(p ReviewPolicy) ReviewPolicy {
	return ReviewPolicy{
		NonBlockingSeverities: slices.Clone(p.NonBlockingSeverities),
	}
}

func normalizeReviewPolicy(p ReviewPolicy) ReviewPolicy {
	if p.NonBlockingSeverities == nil {
		return DefaultReviewPolicy()
	}
	return cloneReviewPolicy(p)
}

func isNonBlockingSeverityForPolicy(severity string, policy ReviewPolicy) bool {
	norm := strings.ToLower(strings.TrimSpace(severity))
	if norm == "" {
		return false
	}
	effective := normalizeReviewPolicy(policy)
	for _, allowed := range effective.NonBlockingSeverities {
		if strings.ToLower(strings.TrimSpace(allowed)) == norm {
			return true
		}
	}
	return false
}

// ClassifyReviewFindingsWithPolicy partitions structured findings into blocking
// vs non-blocking buckets using policy. Findings with empty messages or empty/
// unrecognized severities always fail closed as blocking.
func ClassifyReviewFindingsWithPolicy(verdict ReviewVerdict, policy ReviewPolicy) ClassifiedReviewFindings {
	var out ClassifiedReviewFindings
	for _, f := range verdict.Findings {
		if strings.TrimSpace(f.Message) != "" && isNonBlockingSeverityForPolicy(f.Severity, policy) {
			out.NonBlocking = append(out.NonBlocking, f)
		} else {
			out.Blocking = append(out.Blocking, f)
		}
	}
	return out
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
		review:  DefaultReviewPolicy(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&b)
		}
	}
	b.ciWait = normalizeCIWaitPolicy(b.ciWait)
	b.review = normalizeReviewPolicy(b.review)
	return b
}

// CIWaitPolicy returns the effective CIWaitPolicy with safe defaults enforced.
func (b BaseFlow) CIWaitPolicy() CIWaitPolicy {
	return normalizeCIWaitPolicy(b.ciWait)
}

// ReviewPolicy returns a defensive copy of the effective ReviewPolicy with
// safe defaults enforced when NonBlockingSeverities is nil.
func (b BaseFlow) ReviewPolicy() ReviewPolicy {
	return normalizeReviewPolicy(b.review)
}

// ClassifyReviewFindings partitions structured findings using this flow's ReviewPolicy.
func (b BaseFlow) ClassifyReviewFindings(verdict ReviewVerdict) ClassifiedReviewFindings {
	return ClassifyReviewFindingsWithPolicy(verdict, b.ReviewPolicy())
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

// WithPacks returns a copy of BaseFlow with the given platform pack loader while preserving policies.
func (b BaseFlow) WithPacks(loader *packs.Loader) BaseFlow {
	b.Packs = loader
	return b
}

// RenderStatePrompt renders stage with data enriched by the 3-part PackContext resolved
// from state's effective platform and loaded project delta using b's pack loader.
func (b BaseFlow) RenderStatePrompt(stage prompts.Name, data any, state DevFlowState) (string, error) {
	return b.RenderStagePrompt(stage, data, state.EffectivePlatform(), state.ProjectDelta)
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
