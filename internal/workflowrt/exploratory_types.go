package workflowrt

import "strings"

const ExploratoryFlowWorkflowName = "exploratory-flow"

type ExploratoryFlowInput struct {
	Projects        []string `json:"projects,omitempty"` // optional filter; empty = all projects with exploratory.enabled == true
	SkipVerify      bool     `json:"skip_verify,omitempty"`
	SkipExplore     bool     `json:"skip_explore,omitempty"`
	ForceExplore    bool     `json:"force_explore,omitempty"`     // bypass HEAD-unchanged / non-substantive-commit skip guard
	MaxBugsOverride int      `json:"max_bugs_override,omitempty"` // optional cap override for manual runs
	Model           string   `json:"model,omitempty"`             // optional model override (defaults to DefaultDevFlowModel)
	DryRun          bool     `json:"dry_run,omitempty"`           // run QA in sandbox without mutating Linear or triggering bug-flow
}

const MaxExistingIssuesJSONBytes = 64 * 1024

var ExploratoryDedupStates = []string{
	"Todo",
	"Ready",
	"Planning",
	"Plan Review",
	"In Progress",
	"CI & Fixing",
	"PR Review",
	"Concluding",
	"Testing",
	"Needs Human",
}

func MapBugSeverityToLinearPriority(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical":
		return 1
	case "major", "high":
		return 2
	case "minor", "medium":
		return 3
	case "trivial", "low":
		return 4
	default:
		return 3
	}
}
