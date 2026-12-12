package epic

import (
	"fmt"
	"slices"
	"strings"
)

type leafDAG struct {
	nodes []string
	adj   map[string][]string
	seen  map[string]struct{}
	edges []PlannerEdge
}

func newLeafDAG(leafIDs []string) *leafDAG {
	return &leafDAG{
		nodes: leafIDs,
		adj:   make(map[string][]string, len(leafIDs)),
		seen:  make(map[string]struct{}, len(leafIDs)),
	}
}

func edgeKey(from, to string) string {
	return from + "->" + to
}

func (g *leafDAG) hasEdge(from, to string) bool {
	_, ok := g.seen[edgeKey(from, to)]
	return ok
}

func (g *leafDAG) addEdge(edge PlannerEdge) {
	key := edgeKey(edge.From, edge.To)
	if _, dup := g.seen[key]; dup {
		return
	}
	g.seen[key] = struct{}{}
	g.adj[edge.From] = append(g.adj[edge.From], edge.To)
	g.edges = append(g.edges, edge)
}

func (g *leafDAG) canReach(start, target string) bool {
	if start == target {
		return true
	}
	visited := map[string]struct{}{start: {}}
	queue := []string{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range g.adj[cur] {
			if next == target {
				return true
			}
			if _, ok := visited[next]; !ok {
				visited[next] = struct{}{}
				queue = append(queue, next)
			}
		}
	}
	return false
}

// BuildExecutionPlan merges human-authored Linear relations with RoleEpicPlanner output,
// validates human acyclicity (failing closed with *HumanCycleError on human cycles),
// drops cyclic LLM-inferred edges cleanly, enforces the post-feature Bug deferral rule,
// classifies leaf modes, and computes deterministic topological Waves.
func BuildExecutionPlan(rawSubtree Subtree, planner PlannerOutput) (ExecutionPlan, error) {
	subtree := normalizeSubtree(rawSubtree)
	if cycleErr := validateHumanAcyclic(subtree); cycleErr != nil {
		return ExecutionPlan{}, cycleErr
	}

	leafIDs := subtree.LeafIDs()
	dag := newLeafDAG(leafIDs)
	addExpandedHumanEdges(subtree, dag)

	var (
		newRelations []PlannerEdge
		droppedEdges []DroppedEdge
	)
	mergePlannerEdges(subtree, planner.Edges, dag, &newRelations, &droppedEdges)

	leaves, leavesByID := classifyAndGateLeaves(subtree, leafIDs, planner.Leaves, dag, &newRelations)
	waves := computeTopologicalWaves(leafIDs, dag)

	return ExecutionPlan{
		EpicID:       subtree.RootID,
		Summary:      strings.TrimSpace(planner.Summary),
		Edges:        dag.edges,
		NewRelations: newRelations,
		DroppedEdges: droppedEdges,
		Leaves:       leaves,
		LeavesByID:   leavesByID,
		Waves:        waves,
	}, nil
}

func validateHumanAcyclic(subtree Subtree) *HumanCycleError {
	adj := buildHumanCompletionGraph(subtree)
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	color := make(map[string]int, len(subtree.Order))
	var stack []string

	var dfs func(u string) []string
	dfs = func(u string) []string {
		color[u] = visiting
		stack = append(stack, u)
		for _, v := range adj[u] {
			switch color[v] {
			case visiting:
				idx := slices.Index(stack, v)
				cycle := make([]string, 0, len(stack)-idx+1)
				cycle = append(cycle, stack[idx:]...)
				cycle = append(cycle, v)
				return cycle
			case unvisited:
				if cycle := dfs(v); len(cycle) > 0 {
					return cycle
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[u] = visited
		return nil
	}

	for _, id := range subtree.Order {
		if color[id] == unvisited {
			if cycle := dfs(id); len(cycle) > 0 {
				return &HumanCycleError{Cycle: cycle}
			}
		}
	}
	return nil
}

func buildHumanCompletionGraph(subtree Subtree) map[string][]string {
	adj := make(map[string][]string, len(subtree.Order))
	seen := make(map[string]struct{})
	addArc := func(from, to string) {
		if from == "" || to == "" || from == to {
			return
		}
		key := edgeKey(from, to)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		adj[from] = append(adj[from], to)
	}

	for _, id := range subtree.Order {
		addNodeHumanCompletionArcs(subtree, subtree.Nodes[id], addArc)
	}
	return adj
}

func addNodeHumanCompletionArcs(subtree Subtree, node IssueNode, addArc func(from, to string)) {
	if node.IsContainer {
		for _, childID := range node.ChildIDs {
			addArc(childID, node.Identifier)
		}
	}
	for _, b := range node.BlockedBy {
		if _, ok := subtree.Nodes[b.Identifier]; !ok {
			continue
		}
		addArc(b.Identifier, node.Identifier)
		if !node.IsContainer || subtree.IsAncestor(node.Identifier, b.Identifier) {
			continue
		}
		for _, leafID := range subtree.DescendantLeaves(node.Identifier) {
			addArc(b.Identifier, leafID)
		}
	}
}

func addExpandedHumanEdges(subtree Subtree, dag *leafDAG) {
	forEachExpandedHumanEdge(subtree, func(fromLeaf, toLeaf string) {
		dag.addEdge(PlannerEdge{
			From: fromLeaf,
			To:   toLeaf,
			Kind: EdgeHuman,
		})
	})
}

func forEachExpandedHumanEdge(subtree Subtree, visit func(fromLeaf, toLeaf string)) {
	for _, id := range subtree.Order {
		if id == subtree.RootID {
			continue
		}
		expandNodeHumanBlockers(subtree, subtree.Nodes[id], visit)
	}
}

func expandNodeHumanBlockers(subtree Subtree, node IssueNode, visit func(fromLeaf, toLeaf string)) {
	targets := subtree.DescendantLeaves(node.Identifier)
	if len(targets) == 0 {
		return
	}
	for _, b := range node.BlockedBy {
		if !isExpandableInternalBlocker(subtree, node.Identifier, b.Identifier) {
			continue
		}
		emitLeafProduct(expandPrerequisiteLeaves(subtree, b.Identifier), targets, visit)
	}
}

func isExpandableInternalBlocker(subtree Subtree, nodeID, blockerID string) bool {
	if blockerID == "" || blockerID == subtree.RootID {
		return false
	}
	if _, ok := subtree.Nodes[blockerID]; !ok {
		return false
	}
	return !subtree.IsAncestor(nodeID, blockerID)
}

func emitLeafProduct(sources, targets []string, visit func(fromLeaf, toLeaf string)) {
	for _, u := range sources {
		for _, v := range targets {
			if u != v {
				visit(u, v)
			}
		}
	}
}

func expandPrerequisiteLeaves(subtree Subtree, nodeID string) []string {
	node, ok := subtree.Nodes[nodeID]
	if !ok {
		return nil
	}
	if !node.IsContainer {
		return []string{nodeID}
	}
	desc := subtree.DescendantLeaves(nodeID)
	out := make([]string, 0, len(desc))
	for _, leafID := range desc {
		if !subtree.Nodes[leafID].IsCanceled() {
			out = append(out, leafID)
		}
	}
	return out
}

func mergePlannerEdges(
	subtree Subtree,
	rawEdges []PlannerEdge,
	dag *leafDAG,
	newRelations *[]PlannerEdge,
	droppedEdges *[]DroppedEdge,
) {
	for _, raw := range rawEdges {
		from := canonicalID(raw.From)
		to := canonicalID(raw.To)
		if !isUsableInferredEndpointPair(subtree, from, to) {
			continue
		}
		kind := normalizeInferredEdgeKind(raw.Kind)
		reason := strings.TrimSpace(raw.Reason)

		for _, u := range expandPrerequisiteLeaves(subtree, from) {
			for _, v := range subtree.DescendantLeaves(to) {
				if u == v || dag.hasEdge(u, v) {
					continue
				}
				candidate := PlannerEdge{
					From:   u,
					To:     v,
					Kind:   kind,
					Reason: reason,
				}
				if dag.canReach(v, u) {
					*droppedEdges = append(*droppedEdges, DroppedEdge{
						Edge:   candidate,
						Reason: fmt.Sprintf("rejected cyclic inferred edge (%s already depends on %s)", u, v),
					})
					continue
				}
				dag.addEdge(candidate)
				*newRelations = append(*newRelations, candidate)
			}
		}
	}
}

func isUsableInferredEndpointPair(subtree Subtree, from, to string) bool {
	if from == "" || to == "" || from == to {
		return false
	}
	if from == subtree.RootID || to == subtree.RootID {
		return false
	}
	if _, ok := subtree.Nodes[from]; !ok {
		return false
	}
	if _, ok := subtree.Nodes[to]; !ok {
		return false
	}
	return !subtree.IsAncestor(from, to) && !subtree.IsAncestor(to, from)
}

func normalizeInferredEdgeKind(raw EdgeKind) EdgeKind {
	k := EdgeKind(strings.ToLower(strings.TrimSpace(string(raw))))
	if k.IsInferred() {
		return k
	}
	return EdgeLogical
}

func classifyAndGateLeaves(
	subtree Subtree,
	leafIDs []string,
	rawLeaves []PlannerLeaf,
	dag *leafDAG,
	newRelations *[]PlannerEdge,
) ([]PlannerLeaf, map[string]PlannerLeaf) {
	plannerByID := indexPlannerLeaves(rawLeaves)
	prelimModes := make(map[string]LeafMode, len(leafIDs))

	var (
		devFlowLeaves           []string
		activeBugLeaves         []string
		hasCompletedFeatureLeaf bool
	)

	for _, id := range leafIDs {
		node := subtree.Nodes[id]
		pl := plannerByID[id]
		switch {
		case node.IsTerminal():
			prelimModes[id] = ModeSkipDone
			if node.IsCompleted() && !node.IsBug() && !node.IsManualOps() {
				hasCompletedFeatureLeaf = true
			}
		case node.IsManualOps() || pl.Mode == ModeManualOps:
			prelimModes[id] = ModeManualOps
		case node.IsBug():
			activeBugLeaves = append(activeBugLeaves, id)
		default:
			prelimModes[id] = ModeDevFlow
			devFlowLeaves = append(devFlowLeaves, id)
		}
	}

	resolveActiveBugLeaves(activeBugLeaves, devFlowLeaves, hasCompletedFeatureLeaf, prelimModes, dag, newRelations)

	leaves := make([]PlannerLeaf, 0, len(leafIDs))
	leavesByID := make(map[string]PlannerLeaf, len(leafIDs))
	for _, id := range leafIDs {
		resolved := PlannerLeaf{
			IssueID:       id,
			Mode:          prelimModes[id],
			ScopeBoundary: strings.TrimSpace(plannerByID[id].ScopeBoundary),
		}
		leaves = append(leaves, resolved)
		leavesByID[id] = resolved
	}
	return leaves, leavesByID
}

func indexPlannerLeaves(rawLeaves []PlannerLeaf) map[string]PlannerLeaf {
	byID := make(map[string]PlannerLeaf, len(rawLeaves))
	for _, leaf := range rawLeaves {
		id := canonicalID(leaf.IssueID)
		if id == "" {
			continue
		}
		byID[id] = PlannerLeaf{
			IssueID:       id,
			Mode:          LeafMode(strings.ToLower(strings.TrimSpace(string(leaf.Mode)))),
			ScopeBoundary: strings.TrimSpace(leaf.ScopeBoundary),
		}
	}
	return byID
}

func resolveActiveBugLeaves(
	activeBugLeaves []string,
	devFlowLeaves []string,
	hasCompletedFeatureLeaf bool,
	modes map[string]LeafMode,
	dag *leafDAG,
	newRelations *[]PlannerEdge,
) {
	for _, bugID := range activeBugLeaves {
		if len(devFlowLeaves) == 0 {
			if hasCompletedFeatureLeaf {
				modes[bugID] = ModeBugVerifyAfterFeatures
			} else {
				modes[bugID] = ModeBugFlow
			}
			continue
		}
		if reachesAny(dag, bugID, devFlowLeaves) {
			modes[bugID] = ModeBugFlow
			continue
		}
		modes[bugID] = ModeBugVerifyAfterFeatures
		if anyReaches(dag, devFlowLeaves, bugID) {
			continue
		}
		for _, featID := range devFlowLeaves {
			if dag.hasEdge(featID, bugID) || dag.canReach(bugID, featID) {
				continue
			}
			inferred := PlannerEdge{
				From:   featID,
				To:     bugID,
				Kind:   EdgeBugAfterFeature,
				Reason: "Defer Epic bug verification until feature slice completes",
			}
			dag.addEdge(inferred)
			*newRelations = append(*newRelations, inferred)
		}
	}
}

func reachesAny(dag *leafDAG, start string, targets []string) bool {
	for _, target := range targets {
		if dag.canReach(start, target) {
			return true
		}
	}
	return false
}

func anyReaches(dag *leafDAG, starts []string, target string) bool {
	for _, start := range starts {
		if dag.canReach(start, target) {
			return true
		}
	}
	return false
}

func computeTopologicalWaves(leafIDs []string, dag *leafDAG) [][]string {
	if len(leafIDs) == 0 {
		return nil
	}
	inDegree := computeLeafInDegrees(leafIDs, dag)
	level, maxLevel := computeLeafWaveLevels(leafIDs, dag, inDegree)

	waves := make([][]string, maxLevel+1)
	for _, id := range leafIDs {
		lvl := level[id]
		waves[lvl] = append(waves[lvl], id)
	}
	return waves
}

func computeLeafInDegrees(leafIDs []string, dag *leafDAG) map[string]int {
	inDegree := make(map[string]int, len(leafIDs))
	for _, u := range leafIDs {
		for _, v := range dag.adj[u] {
			inDegree[v]++
		}
	}
	return inDegree
}

func computeLeafWaveLevels(leafIDs []string, dag *leafDAG, inDegree map[string]int) (map[string]int, int) {
	level := make(map[string]int, len(leafIDs))
	queue := make([]string, 0, len(leafIDs))
	for _, id := range leafIDs {
		if inDegree[id] == 0 {
			queue = append(queue, id)
		}
	}

	maxLevel := 0
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		for _, v := range dag.adj[u] {
			nextLevel := max(level[v], level[u]+1)
			level[v] = nextLevel
			maxLevel = max(maxLevel, nextLevel)
			inDegree[v]--
			if inDegree[v] == 0 {
				queue = append(queue, v)
			}
		}
	}
	return level, maxLevel
}
