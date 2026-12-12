package epic

import (
	"reflect"
	"testing"
)

func TestComputeReconcilePlan_PauseGuardAndEligibility(t *testing.T) {
	t.Run("missing root or root not In Progress pauses dispatches", func(t *testing.T) {
		missing := ComputeReconcilePlan(Subtree{RootID: "SAC-1"})
		if !missing.Paused || len(missing.Actions) != 0 {
			t.Fatalf("missing root = %+v, want Paused=true with 0 actions", missing)
		}

		for _, state := range []string{"Backlog", "Todo", "Ready", "Paused", "Needs Human", "Done", "Canceled", ""} {
			sub := Subtree{
				RootID: "SAC-100",
				Nodes: map[string]IssueNode{
					"SAC-100": {Identifier: "SAC-100", StateName: state, IsContainer: true, ChildIDs: []string{"SAC-101"}},
					"SAC-101": {Identifier: "SAC-101", ParentID: "SAC-100", StateName: "Todo", StateType: StateTypeUnstarted},
				},
			}
			got := ComputeReconcilePlan(sub)
			if !got.Paused || len(got.Actions) != 0 {
				t.Errorf("root state %q -> Paused=%v Actions=%+v, want Paused=true and 0 actions", state, got.Paused, got.Actions)
			}
		}
	})

	t.Run("strict dispatch state eligibility filters out all in-flight and human-held states", func(t *testing.T) {
		sub := Subtree{
			RootID: "SAC-200",
			Order: []string{
				"SAC-200",
				"SAC-201", "SAC-202", "SAC-203", "SAC-204", "SAC-205",
				"SAC-211", "SAC-212", "SAC-213", "SAC-214", "SAC-215",
				"SAC-216", "SAC-217", "SAC-218", "SAC-219", "SAC-220", "SAC-221",
			},
			Nodes: map[string]IssueNode{
				"SAC-200": {Identifier: "SAC-200", StateName: "in progress", StateType: StateTypeStarted, IsContainer: true},
				// Eligible states:
				"SAC-201": {Identifier: "SAC-201", ParentID: "SAC-200", StateName: "Backlog", StateType: StateTypeBacklog},
				"SAC-202": {Identifier: "SAC-202", ParentID: "SAC-200", StateName: "Triage", StateType: StateTypeTriage},
				"SAC-203": {Identifier: "SAC-203", ParentID: "SAC-200", StateName: "Todo", StateType: StateTypeUnstarted},
				"SAC-204": {Identifier: "SAC-204", ParentID: "SAC-200", StateName: "Ready", StateType: StateTypeUnstarted},
				"SAC-205": {Identifier: "SAC-205", ParentID: "SAC-200", StateName: "", StateType: StateTypeUnstarted},
				// Ineligible states (must NEVER re-dispatch):
				"SAC-211": {Identifier: "SAC-211", ParentID: "SAC-200", StateName: "Planning", StateType: StateTypeStarted},
				"SAC-212": {Identifier: "SAC-212", ParentID: "SAC-200", StateName: "Plan Review", StateType: StateTypeStarted},
				"SAC-213": {Identifier: "SAC-213", ParentID: "SAC-200", StateName: "In Progress", StateType: StateTypeStarted},
				"SAC-214": {Identifier: "SAC-214", ParentID: "SAC-200", StateName: "CI & Fixing", StateType: StateTypeStarted},
				"SAC-215": {Identifier: "SAC-215", ParentID: "SAC-200", StateName: "PR Review", StateType: StateTypeStarted},
				"SAC-216": {Identifier: "SAC-216", ParentID: "SAC-200", StateName: "Concluding", StateType: StateTypeStarted},
				"SAC-217": {Identifier: "SAC-217", ParentID: "SAC-200", StateName: "Testing", StateType: StateTypeStarted},
				"SAC-218": {Identifier: "SAC-218", ParentID: "SAC-200", StateName: "Needs Human", StateType: StateTypeUnstarted},
				"SAC-219": {Identifier: "SAC-219", ParentID: "SAC-200", StateName: "Done", StateType: StateTypeCompleted},
				"SAC-220": {Identifier: "SAC-220", ParentID: "SAC-200", StateName: "Canceled", StateType: StateTypeCanceled},
				"SAC-221": {Identifier: "SAC-221", ParentID: "SAC-200", StateName: "Duplicate", StateType: StateTypeCanceled},
			},
		}

		got := ComputeReconcilePlan(sub)
		if got.Paused {
			t.Fatalf("Paused = true, want false")
		}
		var dispatched []string
		for _, a := range got.Actions {
			dispatched = append(dispatched, a.IssueID)
		}
		want := []string{"SAC-201", "SAC-202", "SAC-203", "SAC-204", "SAC-205"}
		if !reflect.DeepEqual(dispatched, want) {
			t.Fatalf("dispatched = %v, want %v", dispatched, want)
		}
	})
}

func TestComputeReconcilePlan_BlockersBugVerificationManualOpsAndRollups(t *testing.T) {
	t.Run("internal, external, and canceled blockers gate dispatch strictly until completed", func(t *testing.T) {
		sub := Subtree{
			RootID: "SAC-300",
			Order:  []string{"SAC-300", "SAC-301", "SAC-302", "SAC-303", "SAC-304", "SAC-305"},
			Nodes: map[string]IssueNode{
				"SAC-300": {Identifier: "SAC-300", StateName: "In Progress", IsContainer: true},
				"SAC-301": {Identifier: "SAC-301", ParentID: "SAC-300", StateName: "Done", StateType: StateTypeCompleted},
				"SAC-302": {Identifier: "SAC-302", ParentID: "SAC-300", StateName: "Canceled", StateType: StateTypeCanceled},
				// Unblocked: internal SAC-301 is completed AND external EXT-10 is completed.
				"SAC-303": {
					Identifier: "SAC-303",
					ParentID:   "SAC-300",
					StateName:  "Todo",
					BlockedBy: []BlockerRef{
						{Identifier: "SAC-301", StateType: StateTypeCompleted},
						{Identifier: "EXT-10", StateType: StateTypeCompleted},
					},
				},
				// Blocked: internal blocker SAC-302 was Canceled (not completed!).
				"SAC-304": {
					Identifier: "SAC-304",
					ParentID:   "SAC-300",
					StateName:  "Todo",
					BlockedBy: []BlockerRef{
						{Identifier: "SAC-302", StateType: StateTypeCanceled},
					},
				},
				// Blocked: external blocker EXT-99 is still started / In Progress.
				"SAC-305": {
					Identifier: "SAC-305",
					ParentID:   "SAC-300",
					StateName:  "Todo",
					BlockedBy: []BlockerRef{
						{Identifier: "EXT-99", StateName: "In Progress", StateType: StateTypeStarted},
					},
				},
			},
		}

		got := ComputeReconcilePlan(sub)
		if len(got.Actions) != 1 || got.Actions[0].IssueID != "SAC-303" || got.Actions[0].Kind != ActionDispatchDevFlow {
			t.Fatalf("Actions = %+v, want only [dispatch_dev_flow SAC-303]", got.Actions)
		}
	})

	t.Run("mixed Epic routes post-feature bugs to Testing, blocking bugs to bug-flow, and ops to Needs Human", func(t *testing.T) {
		sub := Subtree{
			RootID: "SAC-400",
			Order:  []string{"SAC-400", "SAC-401", "SAC-402", "SAC-403", "SAC-404", "SAC-405"},
			Nodes: map[string]IssueNode{
				"SAC-400": {Identifier: "SAC-400", StateName: "In Progress", IsContainer: true},
				// Completed feature slice:
				"SAC-401": {Identifier: "SAC-401", ParentID: "SAC-400", StateName: "Done", StateType: StateTypeCompleted},
				// Post-feature bug whose feature blocker SAC-401 is now Done -> ActionVerifyBugInTesting!
				"SAC-402": {
					Identifier: "SAC-402",
					ParentID:   "SAC-400",
					StateName:  "Todo",
					Labels:     []string{"Bug"},
					BlockedBy:  []BlockerRef{{Identifier: "SAC-401", StateType: StateTypeCompleted}},
				},
				// Prerequisite bug that blocks incomplete feature SAC-404 -> ActionDispatchBugFlow!
				"SAC-403": {
					Identifier: "SAC-403",
					ParentID:   "SAC-400",
					StateName:  "Ready",
					Labels:     []string{"Bug"},
				},
				"SAC-404": {
					Identifier: "SAC-404",
					ParentID:   "SAC-400",
					StateName:  "Todo",
					BlockedBy:  []BlockerRef{{Identifier: "SAC-403", StateType: StateTypeUnstarted}},
				},
				// Unblocked manual ops ticket -> ActionEscalateManualOps!
				"SAC-405": {
					Identifier: "SAC-405",
					ParentID:   "SAC-400",
					Title:      "Provision cloud bucket",
					StateName:  "Todo",
					Labels:     []string{"Manual"},
					BlockedBy:  []BlockerRef{{Identifier: "SAC-401", StateType: StateTypeCompleted}},
				},
			},
		}

		got := ComputeReconcilePlan(sub)
		wantKinds := map[string]ReconcileActionKind{
			"SAC-402": ActionVerifyBugInTesting,
			"SAC-403": ActionDispatchBugFlow,
			"SAC-405": ActionEscalateManualOps,
		}
		if len(got.Actions) != 3 {
			t.Fatalf("Actions = %+v, want 3 actions", got.Actions)
		}
		for _, a := range got.Actions {
			if wantKinds[a.IssueID] != a.Kind {
				t.Errorf("action for %s = %q, want %q", a.IssueID, a.Kind, wantKinds[a.IssueID])
			}
		}
	})

	t.Run("pure bug-only Epic dispatches bug-flow directly", func(t *testing.T) {
		sub := Subtree{
			RootID: "SAC-450",
			Nodes: map[string]IssueNode{
				"SAC-450": {Identifier: "SAC-450", StateName: "In Progress", IsContainer: true, ChildIDs: []string{"SAC-451"}},
				"SAC-451": {Identifier: "SAC-451", ParentID: "SAC-450", StateName: "Todo", Labels: []string{"Bug"}},
			},
		}
		got := ComputeReconcilePlan(sub)
		if len(got.Actions) != 1 || got.Actions[0].Kind != ActionDispatchBugFlow || got.Actions[0].IssueID != "SAC-451" {
			t.Fatalf("bug-only Actions = %+v, want [dispatch_bug_flow SAC-451]", got.Actions)
		}
	})

	t.Run("2-level container rollup unblocks sibling feature container in single pass and completes root Epic when all done", func(t *testing.T) {
		// Pass 1: F1's child SAC-511 just finished; F2 (blocked by F1) has child SAC-521 (Todo).
		pass1 := Subtree{
			RootID: "SAC-500",
			Order:  []string{"SAC-500", "SAC-510", "SAC-511", "SAC-512", "SAC-520", "SAC-521"},
			Nodes: map[string]IssueNode{
				"SAC-500": {ID: "u-500", Identifier: "SAC-500", StateName: "In Progress", IsContainer: true, ChildIDs: []string{"SAC-510", "SAC-520"}},
				"SAC-510": {ID: "u-510", Identifier: "SAC-510", ParentID: "SAC-500", StateName: "In Progress", IsContainer: true, ChildIDs: []string{"SAC-511", "SAC-512"}},
				"SAC-511": {ID: "u-511", Identifier: "SAC-511", ParentID: "SAC-510", StateName: "Done", StateType: StateTypeCompleted},
				"SAC-512": {ID: "u-512", Identifier: "SAC-512", ParentID: "SAC-510", StateName: "Canceled", StateType: StateTypeCanceled},
				"SAC-520": {
					ID:          "u-520",
					Identifier:  "SAC-520",
					ParentID:    "SAC-500",
					StateName:   "Todo",
					IsContainer: true,
					ChildIDs:    []string{"SAC-521"},
					BlockedBy:   []BlockerRef{{Identifier: "SAC-510", StateName: "In Progress", StateType: StateTypeStarted}},
				},
				"SAC-521": {ID: "u-521", Identifier: "SAC-521", ParentID: "SAC-520", StateName: "Todo", StateType: StateTypeUnstarted},
			},
		}
		got1 := ComputeReconcilePlan(pass1)
		if len(got1.Actions) != 2 ||
			got1.Actions[0].Kind != ActionDispatchDevFlow || got1.Actions[0].IssueID != "SAC-521" ||
			got1.Actions[1].Kind != ActionRollupFeatureDone || got1.Actions[1].IssueID != "SAC-510" {
			t.Fatalf("Pass 1 Actions = %+v, want [dispatch_dev_flow SAC-521, rollup_feature_done SAC-510]", got1.Actions)
		}

		// Pass 2: SAC-510 is Done, and SAC-521 just became Done (while SAC-520 is still In Progress) -> rolls up SAC-520 AND completes SAC-500!
		pass2 := pass1
		pass2.Nodes = map[string]IssueNode{
			"SAC-500": pass1.Nodes["SAC-500"],
			"SAC-510": {ID: "u-510", Identifier: "SAC-510", ParentID: "SAC-500", StateName: "Done", StateType: StateTypeCompleted, IsContainer: true, ChildIDs: []string{"SAC-511", "SAC-512"}},
			"SAC-511": pass1.Nodes["SAC-511"],
			"SAC-512": pass1.Nodes["SAC-512"],
			"SAC-520": {ID: "u-520", Identifier: "SAC-520", ParentID: "SAC-500", StateName: "In Progress", StateType: StateTypeStarted, IsContainer: true, ChildIDs: []string{"SAC-521"}},
			"SAC-521": {ID: "u-521", Identifier: "SAC-521", ParentID: "SAC-520", StateName: "Done", StateType: StateTypeCompleted},
		}
		got2 := ComputeReconcilePlan(pass2)
		if len(got2.Actions) != 2 ||
			got2.Actions[0].Kind != ActionRollupFeatureDone || got2.Actions[0].IssueID != "SAC-520" ||
			got2.Actions[1].Kind != ActionCompleteEpic || got2.Actions[1].IssueID != "SAC-500" {
			t.Fatalf("Pass 2 Actions = %+v, want [rollup_feature_done SAC-520, complete_epic SAC-500]", got2.Actions)
		}

		// All-canceled Epic must NOT auto-complete to Done.
		allCanceled := Subtree{
			RootID: "SAC-590",
			Nodes: map[string]IssueNode{
				"SAC-590": {Identifier: "SAC-590", StateName: "In Progress", IsContainer: true, ChildIDs: []string{"SAC-591"}},
				"SAC-591": {Identifier: "SAC-591", ParentID: "SAC-590", StateName: "Canceled", StateType: StateTypeCanceled},
			},
		}
		if gotCanceled := ComputeReconcilePlan(allCanceled); len(gotCanceled.Actions) != 0 {
			t.Fatalf("all-canceled Epic emitted unexpected actions: %+v", gotCanceled.Actions)
		}
	})
}
