package epic

import (
	"strings"
	"testing"
)

func TestMarkdownFormattersAndMarkers(t *testing.T) {
	if got := PlanMarker("sac-500"); got != "<!-- hatchery:epic-plan:SAC-500 -->" {
		t.Fatalf("PlanMarker = %q", got)
	}
	if got := DoneMarker("sac-500"); got != "<!-- hatchery:epic-done:SAC-500 -->" {
		t.Fatalf("DoneMarker = %q", got)
	}

	subtree := Subtree{
		RootID: "SAC-500",
		Order:  []string{"SAC-500", "SAC-510", "SAC-501", "SAC-502", "SAC-503", "SAC-504"},
		Nodes: map[string]IssueNode{
			"SAC-500": {
				Identifier:  "SAC-500",
				Title:       "[Epic] Auth & Token Pipeline",
				URL:         "https://linear.app/test/issue/SAC-500",
				StateName:   "In Progress",
				StateType:   StateTypeStarted,
				IsContainer: true,
				ChildIDs:    []string{"SAC-510", "SAC-503", "SAC-504"},
			},
			"SAC-510": {
				Identifier:  "SAC-510",
				Title:       "Feature: Core Token Store",
				ParentID:    "SAC-500",
				StateName:   "Done",
				StateType:   StateTypeCompleted,
				IsContainer: true,
				ChildIDs:    []string{"SAC-501", "SAC-502"},
			},
			"SAC-501": {
				Identifier: "SAC-501",
				Title:      "TokenStore | Interface",
				ParentID:   "SAC-510",
				URL:        "https://linear.app/test/issue/SAC-501",
				StateName:  "Done",
				StateType:  StateTypeCompleted,
				BlockedBy:  []BlockerRef{{Identifier: "EXT-42", StateType: StateTypeCompleted}},
			},
			"SAC-502": {
				Identifier: "SAC-502",
				Title:      "Fix nil token crash",
				ParentID:   "SAC-510",
				StateName:  "Done",
				StateType:  StateTypeCompleted,
				Labels:     []string{"Bug"},
			},
			"SAC-503": {
				Identifier: "SAC-503",
				Title:      "[Ops] Provision KMS key",
				ParentID:   "SAC-500",
				StateName:  "Done",
				StateType:  StateTypeCompleted,
				Labels:     []string{"Ops"},
			},
			"SAC-504": {
				Identifier: "SAC-504",
				Title:      "Dropped prototype",
				ParentID:   "SAC-500",
				StateName:  "Canceled",
				StateType:  StateTypeCanceled,
			},
		},
	}

	t.Run("FormatSubtreeSummary", func(t *testing.T) {
		summary := FormatSubtreeSummary(subtree)
		for _, want := range []string{
			"| Issue | Kind | Parent | State | Labels | Blocked By | Title |",
			"| `SAC-500` | Epic | — | `In Progress` |",
			"| `SAC-510` | Feature | `SAC-500` | `Done` |",
			`TokenStore \| Interface`,
			"`EXT-42`",
			"| `SAC-502` | Bug | `SAC-510` |",
			"| `SAC-503` | Manual Ops | `SAC-500` |",
		} {
			if !strings.Contains(summary, want) {
				t.Errorf("FormatSubtreeSummary missing %q\ngot:\n%s", want, summary)
			}
		}
		if empty := FormatSubtreeSummary(Subtree{}); empty != "_Empty Epic subtree._" {
			t.Errorf("empty FormatSubtreeSummary = %q", empty)
		}
	})

	t.Run("FormatCycleReportMarkdown", func(t *testing.T) {
		report := FormatCycleReportMarkdown("sac-500", &HumanCycleError{Cycle: []string{"sac-501", "sac-502", "sac-501"}})
		for _, want := range []string{
			"## Hatchery Epic Launch Blocked — Dependency Cycle Detected (`SAC-500`)",
			"**Cycle path:** `SAC-501` -> `SAC-502` -> `SAC-501`",
			"Move `SAC-500` back to **In Progress**",
		} {
			if !strings.Contains(report, want) {
				t.Errorf("FormatCycleReportMarkdown missing %q\ngot:\n%s", want, report)
			}
		}
		fallback := FormatCycleReportMarkdown("SAC-500", nil)
		if !strings.Contains(fallback, "unspecified cycle") {
			t.Errorf("nil FormatCycleReportMarkdown = %q", fallback)
		}
	})

	t.Run("FormatExecutionPlanMarkdown", func(t *testing.T) {
		plan := ExecutionPlan{
			EpicID:  "SAC-500",
			Summary: "Wave 1 builds TokenStore; Wave 2 verifies bug & runs ops.",
			Edges: []PlannerEdge{
				{From: "SAC-501", To: "SAC-502", Kind: EdgeBugAfterFeature, Reason: "Verify after TokenStore"},
				{From: "SAC-501", To: "SAC-503", Kind: EdgeLogical},
			},
			NewRelations: []PlannerEdge{
				{From: "SAC-501", To: "SAC-502", Kind: EdgeBugAfterFeature, Reason: "Verify after TokenStore"},
				{From: "SAC-501", To: "SAC-503", Kind: EdgeLogical},
			},
			DroppedEdges: []DroppedEdge{
				{
					Edge:   PlannerEdge{From: "SAC-503", To: "SAC-501", Kind: EdgeFileCollision},
					Reason: "rejected cyclic inferred edge",
				},
			},
			Leaves: []PlannerLeaf{
				{IssueID: "SAC-501", Mode: ModeDevFlow, ScopeBoundary: "Owns internal/token/** | do not touch cmd/**"},
				{IssueID: "SAC-502", Mode: ModeBugVerifyAfterFeatures, ScopeBoundary: "internal/token/nil_test.go"},
				{IssueID: "SAC-503", Mode: ModeManualOps, ScopeBoundary: "AWS KMS console"},
			},
			Waves: [][]string{
				{"SAC-501"},
				{"SAC-502", "SAC-503"},
			},
		}
		md := FormatExecutionPlanMarkdown("sac-500", subtree, plan)
		for _, want := range []string{
			"<!-- hatchery:epic-plan:SAC-500 -->",
			"## Epic Rollout Plan — `SAC-500`",
			"Ordered **3** sub-issues into **2** waves and added **2** dependencies for rollout.",
			"```mermaid\nflowchart LR",
			`subgraph W1["Wave 1"]`,
			`SAC_501["SAC-501: TokenStore / Interface"]`,
			`subgraph W2["Wave 2"]`,
			`SAC_502["SAC-502: Fix nil token crash"]`,
			`SAC_503["SAC-503: (Ops) Provision KMS key"]`,
			`EXT_EXT_42["EXT-42 (external)"]`,
			`EXT_EXT_42 -.-> SAC_501`,
			`SAC_501 --> SAC_502`,
			`SAC_501 --> SAC_503`,
			"- **Wave 1:** [`SAC-501`](https://linear.app/test/issue/SAC-501) — TokenStore | Interface",
			"- **Wave 2:** `SAC-502` — Fix nil token crash (`bug_verify_after_features`); `SAC-503` — [Ops] Provision KMS key (`manual_ops`)",
			"### Added Dependencies",
			"- `SAC-501` blocks `SAC-502` (`bug_after_feature`): Verify after TokenStore",
			"- `SAC-501` blocks `SAC-503` (`logical`)",
			"### Dropped Cyclic Inferred Edges",
			"Dropped `SAC-503` -> `SAC-501` (`file_collision`)",
			"+++ Agent scope boundaries",
			"| `SAC-501` | `dev_flow` | `EXT-42` | Owns internal/token/** \\| do not touch cmd/** |",
			"| `SAC-502` | `bug_verify_after_features` | `SAC-501` | internal/token/nil_test.go |",
			"+++",
		} {
			if !strings.Contains(md, want) {
				t.Errorf("FormatExecutionPlanMarkdown missing %q\ngot:\n%s", want, md)
			}
		}

		noNewDepsPlan := plan
		noNewDepsPlan.NewRelations = nil
		noNewDepsMD := FormatExecutionPlanMarkdown("sac-500", subtree, noNewDepsPlan)
		if !strings.Contains(noNewDepsMD, "Ordered **3** sub-issues into **2** waves for rollout (existing dependencies kept).") {
			t.Errorf("expected existing-dependencies status line, got:\n%s", noNewDepsMD)
		}
		if strings.Contains(noNewDepsMD, "### Added Dependencies") {
			t.Errorf("did not expect Added Dependencies section when NewRelations is empty:\n%s", noNewDepsMD)
		}

		emptyPlanMD := FormatExecutionPlanMarkdown("SAC-999", Subtree{}, ExecutionPlan{})
		for _, want := range []string{
			"<!-- hatchery:epic-plan:SAC-999 -->",
			"_No executable sub-issues found in this epic._",
		} {
			if !strings.Contains(emptyPlanMD, want) {
				t.Errorf("empty FormatExecutionPlanMarkdown missing %q\ngot:\n%s", want, emptyPlanMD)
			}
		}
	})

	t.Run("FormatCompletionRollupMarkdown", func(t *testing.T) {
		rollup := FormatCompletionRollupMarkdown("sac-500", subtree)
		for _, want := range []string{
			"<!-- hatchery:epic-done:SAC-500 -->",
			"## Hatchery Epic Completion Rollup — `SAC-500`: [Epic] Auth & Token Pipeline",
			"Completed **1** feature container(s), **1** task/slice(s), and **1** verified bug(s) (plus **1** manual/ops item(s)); **1** canceled item(s) skipped.",
			"| Issue | Kind | Parent | State | Title |",
			"| `SAC-510` | Feature | `SAC-500` | `Done` | Feature: Core Token Store |",
			"| [`SAC-501`](https://linear.app/test/issue/SAC-501) | Task | `SAC-510` | `Done` | TokenStore \\| Interface |",
			"| `SAC-502` | Verified Bug | `SAC-510` | `Done` | Fix nil token crash |",
			"| `SAC-503` | Manual Ops | `SAC-500` | `Done` | [Ops] Provision KMS key |",
			"| `SAC-504` | Task | `SAC-500` | `Canceled` | Dropped prototype |",
		} {
			if !strings.Contains(rollup, want) {
				t.Errorf("FormatCompletionRollupMarkdown missing %q\ngot:\n%s", want, rollup)
			}
		}

		emptyRollup := FormatCompletionRollupMarkdown("SAC-999", Subtree{})
		if !strings.Contains(emptyRollup, "_No child issues_") {
			t.Errorf("empty FormatCompletionRollupMarkdown = %q", emptyRollup)
		}
	})
}
