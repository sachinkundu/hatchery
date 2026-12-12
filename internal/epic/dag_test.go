package epic

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestBuildExecutionPlan_WavesContainerExpansionAndCycleDropping(t *testing.T) {
	// 2-level Epic:
	// SAC-500 (Root Epic)
	// ├── SAC-510 (Feature F1) -> SAC-511 (Todo), SAC-512 (Canceled)
	// ├── SAC-520 (Feature F2, human BlockedBy: SAC-510) -> SAC-521 (Todo), SAC-522 (Todo)
	// ├── SAC-530 (Direct Ops leaf: "[Ops] Rotate prod webhook secret")
	// └── SAC-540 (Already completed leaf: Done)
	subtree := Subtree{
		RootID: "sac-500",
		Order:  []string{"SAC-500", "SAC-510", "SAC-511", "SAC-512", "SAC-520", "SAC-521", "SAC-522", "SAC-530", "SAC-540"},
		Nodes: map[string]IssueNode{
			"SAC-500": {
				ID:          "uuid-500",
				Identifier:  "SAC-500",
				Title:       "[Epic] Auth V2",
				StateName:   "In Progress",
				StateType:   StateTypeStarted,
				IsContainer: true,
				ChildIDs:    []string{"SAC-510", "SAC-520", "SAC-530", "SAC-540"},
			},
			"SAC-510": {
				ID:          "uuid-510",
				Identifier:  "SAC-510",
				Title:       "Feature 1: Token Store",
				ParentID:    "SAC-500",
				StateName:   "Todo",
				StateType:   StateTypeUnstarted,
				IsContainer: true,
				ChildIDs:    []string{"SAC-511", "SAC-512"},
			},
			"SAC-511": {
				ID:         "uuid-511",
				Identifier: "SAC-511",
				Title:      "Implement TokenStore package",
				ParentID:   "SAC-510",
				StateName:  "Todo",
				StateType:  StateTypeUnstarted,
			},
			"SAC-512": {
				ID:         "uuid-512",
				Identifier: "SAC-512",
				Title:      "Deprecated Redis prototype",
				ParentID:   "SAC-510",
				StateName:  "Canceled",
				StateType:  StateTypeCanceled,
			},
			"SAC-520": {
				ID:          "uuid-520",
				Identifier:  "SAC-520",
				Title:       "Feature 2: HTTP Middleware",
				ParentID:    "SAC-500",
				StateName:   "Todo",
				StateType:   StateTypeUnstarted,
				IsContainer: true,
				ChildIDs:    []string{"SAC-521", "SAC-522"},
				BlockedBy: []BlockerRef{
					{ID: "uuid-510", Identifier: "SAC-510", StateName: "Todo", StateType: StateTypeUnstarted},
				},
			},
			"SAC-521": {
				ID:         "uuid-521",
				Identifier: "SAC-521",
				Title:      "Add auth middleware",
				ParentID:   "SAC-520",
				StateName:  "Todo",
				StateType:  StateTypeUnstarted,
			},
			"SAC-522": {
				ID:         "uuid-522",
				Identifier: "SAC-522",
				Title:      "Wire middleware into server",
				ParentID:   "SAC-520",
				StateName:  "Todo",
				StateType:  StateTypeUnstarted,
			},
			"SAC-530": {
				ID:         "uuid-530",
				Identifier: "SAC-530",
				Title:      "[Ops] Rotate prod webhook secret",
				ParentID:   "SAC-500",
				StateName:  "Todo",
				StateType:  StateTypeUnstarted,
			},
			"SAC-540": {
				ID:         "uuid-540",
				Identifier: "SAC-540",
				Title:      "Seed initial config",
				ParentID:   "SAC-500",
				StateName:  "Done",
				StateType:  StateTypeCompleted,
			},
		},
	}

	planner := PlannerOutput{
		Summary: "Feature 1 precedes Feature 2; SAC-522 wires SAC-521; ops waits on SAC-522.",
		Edges: []PlannerEdge{
			// Duplicate of expanded human F1->F2 edge (should be skipped, not in NewRelations).
			{From: "SAC-511", To: "SAC-521", Kind: EdgeLogical, Reason: "already covered by F1->F2"},
			// Valid new logical edge within F2.
			{From: "SAC-521", To: "SAC-522", Kind: EdgeLogical, Reason: "SAC-522 mounts middleware from SAC-521"},
			// Valid new edge to manual_ops ticket.
			{From: "SAC-522", To: "SAC-530", Kind: EdgeLogical, Reason: "Rotate secret after middleware lands"},
			// Cyclic edge contradicting SAC-511 -> SAC-521 -> SAC-522 (must be dropped & recorded in DroppedEdges!).
			{From: "SAC-522", To: "SAC-511", Kind: EdgeFileCollision, Reason: "hallucinated reverse edge"},
			// Self-edge, unknown ID, root ID, and ancestor edge (must be ignored silently).
			{From: "SAC-521", To: "SAC-521", Kind: EdgeLogical},
			{From: "SAC-999", To: "SAC-521", Kind: EdgeLogical},
			{From: "SAC-500", To: "SAC-521", Kind: EdgeLogical},
			{From: "SAC-520", To: "SAC-521", Kind: EdgeLogical},
		},
		Leaves: []PlannerLeaf{
			{IssueID: "SAC-511", Mode: ModeDevFlow, ScopeBoundary: "Owns internal/token/**"},
			{IssueID: "SAC-521", Mode: ModeDevFlow, ScopeBoundary: "Owns internal/middleware/**"},
			{IssueID: "SAC-522", Mode: ModeDevFlow, ScopeBoundary: "Owns cmd/server/routes.go"},
			// Deliberately misclassify SAC-530 ([Ops]) and SAC-540 (Done) as dev_flow to test pure-Go override!
			{IssueID: "SAC-530", Mode: ModeDevFlow, ScopeBoundary: "Cloudflare dashboard only"},
			{IssueID: "SAC-540", Mode: ModeDevFlow, ScopeBoundary: "Already merged"},
		},
	}

	plan, err := BuildExecutionPlan(subtree, planner)
	if err != nil {
		t.Fatalf("BuildExecutionPlan error: %v", err)
	}

	if plan.EpicID != "SAC-500" {
		t.Errorf("EpicID = %q, want SAC-500", plan.EpicID)
	}

	// Verify topological waves:
	// Wave 1: SAC-511 (dev_flow), SAC-512 (skip_done), SAC-540 (skip_done)
	// Wave 2: SAC-521 (dev_flow, blocked by SAC-511)
	// Wave 3: SAC-522 (dev_flow, blocked by SAC-511 & SAC-521)
	// Wave 4: SAC-530 (manual_ops, blocked by SAC-522)
	wantWaves := [][]string{
		{"SAC-511", "SAC-512", "SAC-540"},
		{"SAC-521"},
		{"SAC-522"},
		{"SAC-530"},
	}
	if !reflect.DeepEqual(plan.Waves, wantWaves) {
		t.Fatalf("Waves = %v, want %v", plan.Waves, wantWaves)
	}

	// Verify only genuinely new edges are in NewRelations (SAC-511->SAC-521 was already in Linear via F1->F2).
	wantNew := []PlannerEdge{
		{From: "SAC-521", To: "SAC-522", Kind: EdgeLogical, Reason: "SAC-522 mounts middleware from SAC-521"},
		{From: "SAC-522", To: "SAC-530", Kind: EdgeLogical, Reason: "Rotate secret after middleware lands"},
	}
	if !reflect.DeepEqual(plan.NewRelations, wantNew) {
		t.Fatalf("NewRelations = %+v, want %+v", plan.NewRelations, wantNew)
	}

	// Verify cyclic inferred edge was dropped and recorded.
	if len(plan.DroppedEdges) != 1 || plan.DroppedEdges[0].Edge.From != "SAC-522" || plan.DroppedEdges[0].Edge.To != "SAC-511" {
		t.Fatalf("DroppedEdges = %+v, want [SAC-522 -> SAC-511]", plan.DroppedEdges)
	}

	// Verify pure-Go mode overrides.
	if got := plan.LeavesByID["SAC-512"].Mode; got != ModeSkipDone {
		t.Errorf("SAC-512 (Canceled) mode = %q, want %q", got, ModeSkipDone)
	}
	if got := plan.LeavesByID["SAC-540"].Mode; got != ModeSkipDone {
		t.Errorf("SAC-540 (Done) mode = %q, want %q", got, ModeSkipDone)
	}
	if got := plan.LeavesByID["SAC-530"].Mode; got != ModeManualOps {
		t.Errorf("SAC-530 ([Ops]) mode = %q, want %q", got, ModeManualOps)
	}
}

func TestBuildExecutionPlan_HumanCycleFailsClosed(t *testing.T) {
	t.Run("leaf-to-leaf human cycle", func(t *testing.T) {
		subtree := Subtree{
			RootID: "SAC-100",
			Nodes: map[string]IssueNode{
				"SAC-100": {Identifier: "SAC-100", Title: "Epic", StateName: "In Progress", IsContainer: true, ChildIDs: []string{"SAC-101", "SAC-102", "SAC-103"}},
				"SAC-101": {Identifier: "SAC-101", ParentID: "SAC-100", StateName: "Todo", BlockedBy: []BlockerRef{{Identifier: "SAC-103"}}},
				"SAC-102": {Identifier: "SAC-102", ParentID: "SAC-100", StateName: "Todo", BlockedBy: []BlockerRef{{Identifier: "SAC-101"}}},
				"SAC-103": {Identifier: "SAC-103", ParentID: "SAC-100", StateName: "Todo", BlockedBy: []BlockerRef{{Identifier: "SAC-102"}}},
			},
		}
		_, err := BuildExecutionPlan(subtree, PlannerOutput{})
		var cycleErr *HumanCycleError
		if !errors.As(err, &cycleErr) {
			t.Fatalf("BuildExecutionPlan error = %v, want *HumanCycleError", err)
		}
		if len(cycleErr.Cycle) < 3 || cycleErr.Cycle[0] != cycleErr.Cycle[len(cycleErr.Cycle)-1] {
			t.Fatalf("unexpected cycle path: %v", cycleErr.Cycle)
		}
		if !strings.Contains(cycleErr.Error(), "->") {
			t.Errorf("cycleErr.Error() = %q", cycleErr.Error())
		}
	})

	t.Run("container-to-container human cycle and parent-blocks-child deadlock", func(t *testing.T) {
		containerCycle := Subtree{
			RootID: "SAC-200",
			Nodes: map[string]IssueNode{
				"SAC-200": {Identifier: "SAC-200", IsContainer: true, ChildIDs: []string{"SAC-210", "SAC-220"}},
				"SAC-210": {Identifier: "SAC-210", ParentID: "SAC-200", IsContainer: true, BlockedBy: []BlockerRef{{Identifier: "SAC-220"}}},
				"SAC-220": {Identifier: "SAC-220", ParentID: "SAC-200", IsContainer: true, BlockedBy: []BlockerRef{{Identifier: "SAC-210"}}},
			},
		}
		var cycleErr *HumanCycleError
		if _, err := BuildExecutionPlan(containerCycle, PlannerOutput{}); !errors.As(err, &cycleErr) {
			t.Fatalf("expected *HumanCycleError on container cycle, got %v", err)
		}

		parentBlocksChild := Subtree{
			RootID: "SAC-300",
			Nodes: map[string]IssueNode{
				"SAC-300": {Identifier: "SAC-300", IsContainer: true, ChildIDs: []string{"SAC-310"}},
				"SAC-310": {Identifier: "SAC-310", ParentID: "SAC-300", IsContainer: true, ChildIDs: []string{"SAC-311"}},
				"SAC-311": {Identifier: "SAC-311", ParentID: "SAC-310", StateName: "Todo", BlockedBy: []BlockerRef{{Identifier: "SAC-310"}}},
			},
		}
		if _, err := BuildExecutionPlan(parentBlocksChild, PlannerOutput{}); !errors.As(err, &cycleErr) {
			t.Fatalf("expected *HumanCycleError when parent container blocks its own child, got %v", err)
		}

		var nilCycle *HumanCycleError
		if !strings.Contains(nilCycle.Error(), "dependency cycle detected") {
			t.Errorf("nil HumanCycleError.Error() = %q", nilCycle.Error())
		}
	})
}

func TestBuildExecutionPlan_PostFeatureBugRules(t *testing.T) {
	t.Run("mixed feature+bug Epic auto-gates unlinked bug behind all dev_flow features", func(t *testing.T) {
		subtree := Subtree{
			RootID: "SAC-600",
			Order:  []string{"SAC-600", "SAC-601", "SAC-602", "SAC-603"},
			Nodes: map[string]IssueNode{
				"SAC-600": {Identifier: "SAC-600", IsContainer: true, ChildIDs: []string{"SAC-601", "SAC-602", "SAC-603"}},
				"SAC-601": {Identifier: "SAC-601", ParentID: "SAC-600", Title: "Slice A", StateName: "Todo"},
				"SAC-602": {Identifier: "SAC-602", ParentID: "SAC-600", Title: "Slice B", StateName: "Todo"},
				"SAC-603": {Identifier: "SAC-603", ParentID: "SAC-600", Title: "Fix crash in widget", StateName: "Todo", Labels: []string{"Bug"}},
			},
		}
		// LLM forgot to emit bug_after_feature edges and misclassified SAC-603 as bug_flow!
		plan, err := BuildExecutionPlan(subtree, PlannerOutput{
			Summary: "Forgot bug edges",
			Leaves: []PlannerLeaf{
				{IssueID: "SAC-603", Mode: ModeBugFlow, ScopeBoundary: "widget.go"},
			},
		})
		if err != nil {
			t.Fatalf("BuildExecutionPlan error: %v", err)
		}
		if got := plan.LeavesByID["SAC-603"].Mode; got != ModeBugVerifyAfterFeatures {
			t.Fatalf("SAC-603 mode = %q, want %q", got, ModeBugVerifyAfterFeatures)
		}
		wantWaves := [][]string{
			{"SAC-601", "SAC-602"},
			{"SAC-603"},
		}
		if !reflect.DeepEqual(plan.Waves, wantWaves) {
			t.Fatalf("Waves = %v, want %v", plan.Waves, wantWaves)
		}
		if len(plan.NewRelations) != 2 || plan.NewRelations[0].Kind != EdgeBugAfterFeature || plan.NewRelations[1].Kind != EdgeBugAfterFeature {
			t.Fatalf("expected 2 auto-added bug_after_feature relations, got %+v", plan.NewRelations)
		}
	})

	t.Run("mixed Epic keeps planner-scoped feature->bug link and honors bug blocking a feature", func(t *testing.T) {
		subtree := Subtree{
			RootID: "SAC-610",
			Order:  []string{"SAC-610", "SAC-611", "SAC-612", "SAC-613", "SAC-614"},
			Nodes: map[string]IssueNode{
				"SAC-610": {Identifier: "SAC-610", IsContainer: true, ChildIDs: []string{"SAC-611", "SAC-612", "SAC-613", "SAC-614"}},
				"SAC-611": {Identifier: "SAC-611", ParentID: "SAC-610", Title: "Prerequisite bugfix", StateName: "Todo", Labels: []string{"Bug"}},
				"SAC-612": {Identifier: "SAC-612", ParentID: "SAC-610", Title: "Feature A", StateName: "Todo", BlockedBy: []BlockerRef{{Identifier: "SAC-611"}}},
				"SAC-613": {Identifier: "SAC-613", ParentID: "SAC-610", Title: "Feature B", StateName: "Todo"},
				"SAC-614": {Identifier: "SAC-614", ParentID: "SAC-610", Title: "Downstream bug", StateName: "Todo", Labels: []string{"Bug"}},
			},
		}
		plan, err := BuildExecutionPlan(subtree, PlannerOutput{
			Edges: []PlannerEdge{
				{From: "SAC-613", To: "SAC-614", Kind: EdgeBugAfterFeature, Reason: "Feature B refactors SAC-614 area"},
			},
		})
		if err != nil {
			t.Fatalf("BuildExecutionPlan error: %v", err)
		}
		if got := plan.LeavesByID["SAC-611"].Mode; got != ModeBugFlow {
			t.Errorf("blocking bug SAC-611 mode = %q, want %q", got, ModeBugFlow)
		}
		if got := plan.LeavesByID["SAC-614"].Mode; got != ModeBugVerifyAfterFeatures {
			t.Errorf("downstream bug SAC-614 mode = %q, want %q", got, ModeBugVerifyAfterFeatures)
		}
		// Only the 1 planner-specified edge SAC-613 -> SAC-614 should be in NewRelations (not SAC-612 -> SAC-614).
		if len(plan.NewRelations) != 1 || plan.NewRelations[0].From != "SAC-613" || plan.NewRelations[0].To != "SAC-614" {
			t.Fatalf("NewRelations = %+v, want only SAC-613 -> SAC-614", plan.NewRelations)
		}
	})

	t.Run("pure bug-only Epic uses ModeBugFlow and mixed Epic with completed features uses ModeBugVerifyAfterFeatures", func(t *testing.T) {
		bugOnly := Subtree{
			RootID: "SAC-620",
			Nodes: map[string]IssueNode{
				"SAC-620": {Identifier: "SAC-620", IsContainer: true, ChildIDs: []string{"SAC-621", "SAC-622"}},
				"SAC-621": {Identifier: "SAC-621", ParentID: "SAC-620", StateName: "Todo", Labels: []string{"Bug"}},
				"SAC-622": {Identifier: "SAC-622", ParentID: "SAC-620", StateName: "Todo", Labels: []string{"bug"}},
			},
		}
		planBugOnly, err := BuildExecutionPlan(bugOnly, PlannerOutput{
			Edges: []PlannerEdge{{From: "SAC-621", To: "SAC-622", Kind: EdgeLogical}},
			Leaves: []PlannerLeaf{
				{IssueID: "SAC-621", Mode: ModeBugVerifyAfterFeatures}, // misclassified by LLM
			},
		})
		if err != nil {
			t.Fatalf("bug-only BuildExecutionPlan error: %v", err)
		}
		if planBugOnly.LeavesByID["SAC-621"].Mode != ModeBugFlow || planBugOnly.LeavesByID["SAC-622"].Mode != ModeBugFlow {
			t.Fatalf("bug-only modes = %+v, want ModeBugFlow", planBugOnly.Leaves)
		}

		completedFeatures := Subtree{
			RootID: "SAC-630",
			Nodes: map[string]IssueNode{
				"SAC-630": {Identifier: "SAC-630", IsContainer: true, ChildIDs: []string{"SAC-631", "SAC-632"}},
				"SAC-631": {Identifier: "SAC-631", ParentID: "SAC-630", StateName: "Done", StateType: StateTypeCompleted},
				"SAC-632": {Identifier: "SAC-632", ParentID: "SAC-630", StateName: "Todo", Labels: []string{"Bug"}},
			},
		}
		planCompletedFeat, err := BuildExecutionPlan(completedFeatures, PlannerOutput{})
		if err != nil {
			t.Fatalf("completed-feature BuildExecutionPlan error: %v", err)
		}
		if planCompletedFeat.LeavesByID["SAC-631"].Mode != ModeSkipDone {
			t.Errorf("SAC-631 mode = %q, want skip_done", planCompletedFeat.LeavesByID["SAC-631"].Mode)
		}
		if planCompletedFeat.LeavesByID["SAC-632"].Mode != ModeBugVerifyAfterFeatures {
			t.Errorf("SAC-632 mode = %q, want bug_verify_after_features", planCompletedFeat.LeavesByID["SAC-632"].Mode)
		}
	})

	t.Run("empty Epic container produces empty ExecutionPlan cleanly", func(t *testing.T) {
		empty := Subtree{
			RootID: "SAC-700",
			Nodes: map[string]IssueNode{
				"SAC-700": {Identifier: "SAC-700", Title: "[Epic] Empty", StateName: "In Progress"},
			},
		}
		plan, err := BuildExecutionPlan(empty, PlannerOutput{Summary: "Nothing to run"})
		if err != nil {
			t.Fatalf("empty BuildExecutionPlan error: %v", err)
		}
		if len(plan.Waves) != 0 || len(plan.Leaves) != 0 || len(plan.NewRelations) != 0 {
			t.Fatalf("expected empty ExecutionPlan, got %+v", plan)
		}
	})

	t.Run("subtree normalization handles map-key fallback, parent backfilling, duplicate blockers, and unknown lookups", func(t *testing.T) {
		raw := Subtree{
			RootID: "sac-800",
			Nodes: map[string]IssueNode{
				"sac-800": {
					Title:    "Root",
					ChildIDs: []string{"sac-801", "sac-801", "sac-800", "missing-child"},
				},
				"sac-801": {
					// Identifier intentionally omitted to exercise map-key fallback; ParentID omitted to exercise backfill.
					Title:  "Child",
					Labels: []string{"  Feature  ", ""},
					BlockedBy: []BlockerRef{
						{Identifier: "sac-801"}, // self-blocker stripped
						{ID: "ext-uuid-1", StateName: "Done"},
						{ID: "ext-uuid-1", StateName: "Done"}, // duplicate UUID stripped
					},
				},
			},
		}
		norm := normalizeSubtree(raw)
		child := norm.Nodes["SAC-801"]
		if child.Identifier != "SAC-801" || child.ParentID != "SAC-800" {
			t.Fatalf("normalized child = %+v", child)
		}
		if !child.HasLabel("feature") || child.HasLabel("") {
			t.Errorf("unexpected HasLabel behavior on %+v", child.Labels)
		}
		if len(child.BlockedBy) != 1 || child.BlockedBy[0].ID != "ext-uuid-1" {
			t.Errorf("normalized BlockedBy = %+v", child.BlockedBy)
		}
		if norm.DescendantLeaves("UNKNOWN") != nil || norm.IsAncestor("SAC-800", "UNKNOWN") {
			t.Errorf("expected nil/false on unknown node lookups")
		}
	})
}
