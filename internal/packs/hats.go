package packs

import (
	"strings"

	"hatchery/internal/prompts"
)

// Hat identifies a cross-stage guidance persona bundled inside a platform pack.
type Hat string

const (
	HatArchitect Hat = "architect"
	HatBuilder   Hat = "builder"
	HatReviewer  Hat = "reviewer"
	HatQA        Hat = "qa"
	HatNone      Hat = ""
)

var allHats = []Hat{
	HatArchitect,
	HatBuilder,
	HatReviewer,
	HatQA,
}

// AllHats returns the canonical list of non-empty pack hats.
func AllHats() []Hat {
	out := make([]Hat, len(allHats))
	copy(out, allHats)
	return out
}

// ParseHat parses a hat identifier case-insensitively.
func ParseHat(raw string) (Hat, bool) {
	switch Hat(strings.ToLower(strings.TrimSpace(raw))) {
	case HatArchitect:
		return HatArchitect, true
	case HatBuilder:
		return HatBuilder, true
	case HatReviewer:
		return HatReviewer, true
	case HatQA:
		return HatQA, true
	default:
		return HatNone, false
	}
}

// Filename returns the markdown guide filename for a non-empty hat (e.g. "builder.md").
func (h Hat) Filename() string {
	if h == HatNone {
		return ""
	}
	return string(h) + ".md"
}

var stageHats = map[prompts.Name]Hat{
	// Architect stages
	prompts.Proposer:    HatArchitect,
	prompts.Designer:    HatArchitect,
	prompts.SpecTasks:   HatArchitect,
	prompts.EpicPlanner: HatArchitect,
	prompts.DemoPlanner: HatArchitect,

	// Builder stages
	prompts.Implementer: HatBuilder,
	prompts.BugFixer:    HatBuilder,
	prompts.CIFixer:     HatBuilder,
	prompts.PRFeedback:  HatBuilder,

	// Reviewer stages
	prompts.ProposalReviewer:  HatReviewer,
	prompts.DesignReviewer:    HatReviewer,
	prompts.SpecTasksReviewer: HatReviewer,
	prompts.CodeReviewer:      HatReviewer,
	prompts.BugReviewer:       HatReviewer,
	prompts.DemoVerifier:      HatReviewer,

	// QA stages
	prompts.BugReproducer:     HatQA,
	prompts.BugVerifier:       HatQA,
	prompts.ExploratoryTester: HatQA,
	prompts.FeedbackTriager:   HatQA,

	// Hat-neutral stages
	prompts.Archiver:   HatNone,
	prompts.Compounder: HatNone,
}

// StageHat returns the pack hat assigned to stage, or (HatNone, false) when
// stage is hat-neutral or unrecognized.
func StageHat(stage prompts.Name) (Hat, bool) {
	hat, ok := stageHats[stage]
	if !ok || hat == HatNone {
		return HatNone, false
	}
	return hat, true
}
