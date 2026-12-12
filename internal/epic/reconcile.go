package epic

import (
	"fmt"
	"strings"
)

// ComputeReconcilePlan evaluates live Linear subtree state without spawning VMs and returns
// deterministic leaf dispatches, bug verification transitions, manual-ops escalations,
// mid-level Feature container rollups, and root Epic completion.
func ComputeReconcilePlan(rawSubtree Subtree) ReconcilePlan {
	subtree := normalizeSubtree(rawSubtree)
	root, ok := subtree.Nodes[subtree.RootID]
	if !ok || subtree.RootID == "" {
		return ReconcilePlan{
			EpicID:      subtree.RootID,
			Paused:      true,
			PauseReason: "governing container root node not found in subtree",
		}
	}
	if !strings.EqualFold(strings.TrimSpace(root.StateName), "In Progress") {
		state := root.StateName
		if state == "" {
			state = root.StateType
		}
		return ReconcilePlan{
			EpicID:      root.Identifier,
			EpicState:   root.StateName,
			Paused:      true,
			PauseReason: fmt.Sprintf("governing container %s is %q (dispatches require \"In Progress\")", root.Identifier, state),
		}
	}

	plan := ReconcilePlan{
		EpicID:    root.Identifier,
		EpicState: root.StateName,
	}

	rolledUpContainers := findRollupReadyContainers(subtree)
	blocksAdj := buildInternalBlocksAdj(subtree)
	hasFeatureLeaves := subtreeHasNonCanceledFeatureLeaf(subtree)

	for _, leafID := range subtree.LeafIDs() {
		leaf := subtree.Nodes[leafID]
		if !leaf.IsDispatchEligible() {
			continue
		}
		if !isLeafUnblocked(subtree, leaf, rolledUpContainers) {
			continue
		}
		plan.Actions = append(plan.Actions, classifyReadyLeafAction(subtree, leaf, hasFeatureLeaves, blocksAdj))
	}

	for _, containerID := range postOrderContainers(subtree) {
		if containerID == subtree.RootID {
			continue
		}
		if _, ready := rolledUpContainers[containerID]; !ready {
			continue
		}
		c := subtree.Nodes[containerID]
		if c.IsTerminal() {
			continue
		}
		plan.Actions = append(plan.Actions, ReconcileAction{
			Kind:       ActionRollupFeatureDone,
			IssueID:    c.Identifier,
			TargetUUID: c.ID,
			Title:      c.Title,
			Reason:     "all non-canceled child issues are completed",
		})
	}

	if shouldCompleteRootEpic(subtree, rolledUpContainers) {
		plan.Actions = append(plan.Actions, ReconcileAction{
			Kind:       ActionCompleteEpic,
			IssueID:    root.Identifier,
			TargetUUID: root.ID,
			Title:      root.Title,
			Reason:     "all non-canceled Epic descendants are completed",
		})
	}

	return plan
}

func classifyReadyLeafAction(
	subtree Subtree,
	leaf IssueNode,
	hasFeatureLeaves bool,
	blocksAdj map[string][]string,
) ReconcileAction {
	if leaf.IsManualOps() {
		return ReconcileAction{
			Kind:       ActionEscalateManualOps,
			IssueID:    leaf.Identifier,
			TargetUUID: leaf.ID,
			Title:      leaf.Title,
			Reason:     "unblocked manual/ops ticket requires human execution",
		}
	}
	if leaf.IsBug() {
		if !hasFeatureLeaves {
			return ReconcileAction{
				Kind:       ActionDispatchBugFlow,
				IssueID:    leaf.Identifier,
				TargetUUID: leaf.ID,
				Title:      leaf.Title,
				Reason:     "unblocked bug in bug-only Epic",
			}
		}
		if reachesIncompleteFeatureLeaf(subtree, blocksAdj, leaf.Identifier) {
			return ReconcileAction{
				Kind:       ActionDispatchBugFlow,
				IssueID:    leaf.Identifier,
				TargetUUID: leaf.ID,
				Title:      leaf.Title,
				Reason:     "unblocked bug blocks an incomplete feature slice",
			}
		}
		return ReconcileAction{
			Kind:       ActionVerifyBugInTesting,
			IssueID:    leaf.Identifier,
			TargetUUID: leaf.ID,
			Title:      leaf.Title,
			Reason:     "feature blockers completed; verify bug in Testing via exploratory-flow",
		}
	}
	return ReconcileAction{
		Kind:       ActionDispatchDevFlow,
		IssueID:    leaf.Identifier,
		TargetUUID: leaf.ID,
		Title:      leaf.Title,
		Reason:     "all prerequisites completed",
	}
}

func isLeafUnblocked(subtree Subtree, leaf IssueNode, rolledUpContainers map[string]struct{}) bool {
	for _, b := range leaf.BlockedBy {
		if !isBlockerCompleted(subtree, b, rolledUpContainers) {
			return false
		}
	}
	visited := map[string]struct{}{leaf.Identifier: {}}
	parentID := leaf.ParentID
	for parentID != "" && parentID != subtree.RootID {
		if _, seen := visited[parentID]; seen {
			break
		}
		visited[parentID] = struct{}{}
		parent, ok := subtree.Nodes[parentID]
		if !ok {
			break
		}
		for _, b := range parent.BlockedBy {
			if !isBlockerCompleted(subtree, b, rolledUpContainers) {
				return false
			}
		}
		parentID = parent.ParentID
	}
	return true
}

func isBlockerCompleted(subtree Subtree, b BlockerRef, rolledUpContainers map[string]struct{}) bool {
	if node, ok := subtree.Nodes[b.Identifier]; ok {
		if node.IsCompleted() {
			return true
		}
		if node.IsContainer {
			_, ready := rolledUpContainers[node.Identifier]
			return ready
		}
		return false
	}
	if strings.EqualFold(strings.TrimSpace(b.StateType), StateTypeCompleted) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(b.StateName), "Done")
}

func findRollupReadyContainers(subtree Subtree) map[string]struct{} {
	ready := make(map[string]struct{})
	for _, id := range postOrderContainers(subtree) {
		if id == subtree.RootID {
			continue
		}
		node := subtree.Nodes[id]
		if node.IsCompleted() {
			ready[id] = struct{}{}
			continue
		}
		if node.IsCanceled() {
			continue
		}
		if childrenReadyForRollup(subtree, node, ready) {
			ready[id] = struct{}{}
		}
	}
	return ready
}

func childrenReadyForRollup(subtree Subtree, container IssueNode, readyContainers map[string]struct{}) bool {
	if len(container.ChildIDs) == 0 {
		return false
	}
	completedCount := 0
	for _, childID := range container.ChildIDs {
		child, ok := subtree.Nodes[childID]
		if !ok || child.IsCanceled() {
			continue
		}
		if child.IsCompleted() {
			completedCount++
			continue
		}
		if _, rolledUp := readyContainers[childID]; child.IsContainer && rolledUp {
			completedCount++
			continue
		}
		return false
	}
	return completedCount >= 1
}

func shouldCompleteRootEpic(subtree Subtree, readyContainers map[string]struct{}) bool {
	completedCount := 0
	for _, id := range subtree.Order {
		if id == subtree.RootID {
			continue
		}
		node := subtree.Nodes[id]
		if node.IsCanceled() {
			continue
		}
		if node.IsCompleted() {
			completedCount++
			continue
		}
		if _, rolledUp := readyContainers[id]; node.IsContainer && rolledUp {
			completedCount++
			continue
		}
		return false
	}
	return completedCount >= 1
}

func postOrderContainers(subtree Subtree) []string {
	visited := make(map[string]struct{}, len(subtree.Order))
	var out []string
	var visit func(id string)
	visit = func(id string) {
		if _, seen := visited[id]; seen {
			return
		}
		visited[id] = struct{}{}
		node, ok := subtree.Nodes[id]
		if !ok || !node.IsContainer {
			return
		}
		for _, childID := range node.ChildIDs {
			visit(childID)
		}
		out = append(out, id)
	}
	if subtree.RootID != "" {
		visit(subtree.RootID)
	}
	for _, id := range subtree.Order {
		visit(id)
	}
	return out
}

func subtreeHasNonCanceledFeatureLeaf(subtree Subtree) bool {
	for _, leafID := range subtree.LeafIDs() {
		leaf := subtree.Nodes[leafID]
		if !leaf.IsCanceled() && !leaf.IsBug() && !leaf.IsManualOps() {
			return true
		}
	}
	return false
}

func buildInternalBlocksAdj(subtree Subtree) map[string][]string {
	adj := make(map[string][]string)
	forEachExpandedHumanEdge(subtree, func(fromLeaf, toLeaf string) {
		adj[fromLeaf] = append(adj[fromLeaf], toLeaf)
	})
	return adj
}

func reachesIncompleteFeatureLeaf(subtree Subtree, blocksAdj map[string][]string, startID string) bool {
	visited := map[string]struct{}{startID: {}}
	queue := []string{startID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range blocksAdj[cur] {
			if _, seen := visited[next]; seen {
				continue
			}
			visited[next] = struct{}{}
			target := subtree.Nodes[next]
			if !target.IsContainer && !target.IsTerminal() && !target.IsBug() && !target.IsManualOps() {
				return true
			}
			queue = append(queue, next)
		}
	}
	return false
}
