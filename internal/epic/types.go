package epic

import (
	"maps"
	"slices"
	"strings"
)

// Linear workflow state type categories.
const (
	StateTypeTriage    = "triage"
	StateTypeBacklog   = "backlog"
	StateTypeUnstarted = "unstarted"
	StateTypeStarted   = "started"
	StateTypeCompleted = "completed"
	StateTypeCanceled  = "canceled"
)

// EdgeKind classifies the source/rationale of a directed dependency edge ("from" blocks "to").
type EdgeKind string

const (
	EdgeHuman           EdgeKind = "human"
	EdgeLogical         EdgeKind = "logical"
	EdgeFileCollision   EdgeKind = "file_collision"
	EdgeBugAfterFeature EdgeKind = "bug_after_feature"
)

// IsValid reports whether k is a recognized Epic dependency edge kind.
func (k EdgeKind) IsValid() bool {
	switch k {
	case EdgeHuman, EdgeLogical, EdgeFileCollision, EdgeBugAfterFeature:
		return true
	default:
		return false
	}
}

// IsInferred reports whether k is a planner/engine-inferred edge kind (not pre-existing human Linear state).
func (k EdgeKind) IsInferred() bool {
	switch k {
	case EdgeLogical, EdgeFileCollision, EdgeBugAfterFeature:
		return true
	default:
		return false
	}
}

// LeafMode classifies how Hatchery executes or handles a leaf issue inside an Epic.
type LeafMode string

const (
	ModeDevFlow                LeafMode = "dev_flow"
	ModeBugVerifyAfterFeatures LeafMode = "bug_verify_after_features"
	ModeBugFlow                LeafMode = "bug_flow"
	ModeManualOps              LeafMode = "manual_ops"
	ModeSkipDone               LeafMode = "skip_done"
)

// IsValid reports whether m is a recognized leaf execution mode.
func (m LeafMode) IsValid() bool {
	switch m {
	case ModeDevFlow, ModeBugVerifyAfterFeatures, ModeBugFlow, ModeManualOps, ModeSkipDone:
		return true
	default:
		return false
	}
}

// ReconcileActionKind identifies a deterministic state transition or workflow dispatch emitted by ComputeReconcilePlan.
type ReconcileActionKind string

const (
	ActionDispatchDevFlow    ReconcileActionKind = "dispatch_dev_flow"
	ActionDispatchBugFlow    ReconcileActionKind = "dispatch_bug_flow"
	ActionVerifyBugInTesting ReconcileActionKind = "verify_bug_in_testing"
	ActionEscalateManualOps  ReconcileActionKind = "escalate_manual_ops"
	ActionRollupFeatureDone  ReconcileActionKind = "rollup_feature_done"
	ActionCompleteEpic       ReconcileActionKind = "complete_epic"
)

// BlockerRef captures an inbound blocking issue (either inside or outside the Epic subtree).
type BlockerRef struct {
	ID         string `json:"id,omitempty"`
	Identifier string `json:"identifier"`
	Title      string `json:"title,omitempty"`
	StateName  string `json:"state_name,omitempty"`
	StateType  string `json:"state_type,omitempty"`
}

// IssueNode represents a single Linear issue (Container or Leaf) within an Epic subtree.
type IssueNode struct {
	ID          string       `json:"id,omitempty"`
	Identifier  string       `json:"identifier"`
	Title       string       `json:"title"`
	Description string       `json:"description,omitempty"`
	URL         string       `json:"url,omitempty"`
	StateName   string       `json:"state_name"`
	StateType   string       `json:"state_type"`
	Labels      []string     `json:"labels,omitempty"`
	ParentID    string       `json:"parent_id,omitempty"`
	ChildIDs    []string     `json:"child_ids,omitempty"`
	IsContainer bool         `json:"is_container"`
	BlockedBy   []BlockerRef `json:"blocked_by,omitempty"`
}

// HasLabel reports whether n carries label target (case-insensitive, trimmed).
func (n IssueNode) HasLabel(target string) bool {
	want := strings.TrimSpace(target)
	if want == "" {
		return false
	}
	return slices.ContainsFunc(n.Labels, func(label string) bool {
		return strings.EqualFold(strings.TrimSpace(label), want)
	})
}

// IsBug reports whether n carries the "Bug" label.
func (n IssueNode) IsBug() bool {
	return n.HasLabel("bug")
}

// IsManualOps reports whether n is a non-code human operational ticket ([Ops] title prefix or Ops/Manual label).
func (n IssueNode) IsManualOps() bool {
	if n.HasLabel("ops") || n.HasLabel("manual") {
		return true
	}
	return hasBracketPrefix(n.Title, "[ops]")
}

// IsCompleted reports whether n is in a completed (Done) Linear workflow state.
func (n IssueNode) IsCompleted() bool {
	if strings.EqualFold(strings.TrimSpace(n.StateType), StateTypeCompleted) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(n.StateName), "Done")
}

// IsCanceled reports whether n is in a canceled/duplicate Linear workflow state.
func (n IssueNode) IsCanceled() bool {
	if strings.EqualFold(strings.TrimSpace(n.StateType), StateTypeCanceled) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(n.StateName)) {
	case "canceled", "cancelled", "duplicate":
		return true
	default:
		return false
	}
}

// IsTerminal reports whether n is already completed or canceled.
func (n IssueNode) IsTerminal() bool {
	return n.IsCompleted() || n.IsCanceled()
}

// IsDispatchEligible reports whether a leaf's workflow state allows new automated dispatch
// (strictly Backlog, Triage, Todo, or Ready — never in-flight, Testing, Needs Human, Done, or Canceled).
func (n IssueNode) IsDispatchEligible() bool {
	if n.IsTerminal() {
		return false
	}
	st := strings.ToLower(strings.TrimSpace(n.StateType))
	if st == StateTypeStarted {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(n.StateName))
	if name == "" {
		return st == StateTypeBacklog || st == StateTypeTriage || st == StateTypeUnstarted
	}
	switch name {
	case "backlog", "triage", "todo", "ready":
		return st == "" || st == StateTypeBacklog || st == StateTypeTriage || st == StateTypeUnstarted
	default:
		return false
	}
}

// Subtree holds the normalized in-memory tree of a governing Container (Epic or multi-task Feature)
// and all of its descendant Features and Leaf issues, keyed by uppercase Identifier.
type Subtree struct {
	RootID string               `json:"root_id"`
	Nodes  map[string]IssueNode `json:"nodes"`
	Order  []string             `json:"order,omitempty"`
}

// PlannerEdge represents a directed dependency ("from" blocks "to") in the Epic DAG.
type PlannerEdge struct {
	From   string   `json:"from"`
	To     string   `json:"to"`
	Kind   EdgeKind `json:"kind"`
	Reason string   `json:"reason,omitempty"`
}

// PlannerLeaf captures the execution mode and cross-slice scope boundary for a single leaf issue.
type PlannerLeaf struct {
	IssueID       string   `json:"issue_id"`
	Mode          LeafMode `json:"mode"`
	ScopeBoundary string   `json:"scope_boundary,omitempty"`
}

// PlannerOutput is the structured JSON verdict produced by RoleEpicPlanner (prompts/epic_planner.tmpl).
type PlannerOutput struct {
	Summary string        `json:"summary"`
	Edges   []PlannerEdge `json:"edges"`
	Leaves  []PlannerLeaf `json:"leaves"`
}

// DroppedEdge records a planner-proposed dependency edge that was rejected (e.g. because it would introduce a cycle).
type DroppedEdge struct {
	Edge   PlannerEdge `json:"edge"`
	Reason string      `json:"reason"`
}

// ExecutionPlan is the validated acyclic DAG and wave schedule produced by BuildExecutionPlan.
type ExecutionPlan struct {
	EpicID       string                 `json:"epic_id"`
	Summary      string                 `json:"summary"`
	Edges        []PlannerEdge          `json:"edges,omitempty"`
	NewRelations []PlannerEdge          `json:"new_relations,omitempty"`
	DroppedEdges []DroppedEdge          `json:"dropped_edges,omitempty"`
	Leaves       []PlannerLeaf          `json:"leaves,omitempty"`
	LeavesByID   map[string]PlannerLeaf `json:"leaves_by_id,omitempty"`
	Waves        [][]string             `json:"waves,omitempty"`
}

// ReconcileAction describes a single deterministic action to execute for an issue in the Epic subtree.
type ReconcileAction struct {
	Kind       ReconcileActionKind `json:"kind"`
	IssueID    string              `json:"issue_id"`
	TargetUUID string              `json:"target_uuid,omitempty"`
	Title      string              `json:"title,omitempty"`
	Reason     string              `json:"reason,omitempty"`
}

// ReconcilePlan is the stateless pure-Go output of ComputeReconcilePlan.
type ReconcilePlan struct {
	EpicID      string            `json:"epic_id"`
	EpicState   string            `json:"epic_state"`
	Paused      bool              `json:"paused"`
	PauseReason string            `json:"pause_reason,omitempty"`
	Actions     []ReconcileAction `json:"actions,omitempty"`
}

// HumanCycleError is returned by BuildExecutionPlan when existing human-authored
// Linear blocked_by relations inside the Epic subtree contain a dependency cycle.
type HumanCycleError struct {
	Cycle []string
}

func (e *HumanCycleError) Error() string {
	if e == nil || len(e.Cycle) == 0 {
		return "epic: dependency cycle detected in human-authored Linear relations"
	}
	return "epic: dependency cycle detected in human-authored Linear relations: " + strings.Join(e.Cycle, " -> ")
}

func canonicalID(raw string) string {
	return strings.ToUpper(strings.TrimSpace(raw))
}

func hasBracketPrefix(title, bracketPrefixLower string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(title)), bracketPrefixLower)
}

func normalizeSubtree(raw Subtree) Subtree {
	out := Subtree{
		RootID: canonicalID(raw.RootID),
		Nodes:  make(map[string]IssueNode, len(raw.Nodes)),
	}
	for mapKey, node := range raw.Nodes {
		n := normalizeNode(mapKey, node)
		if n.Identifier != "" {
			out.Nodes[n.Identifier] = n
		}
	}
	out.Order = buildDeterministicOrder(out.RootID, raw.Order, out.Nodes)
	reconcileParentChildLinks(&out)
	return out
}

func normalizeNode(mapKey string, node IssueNode) IssueNode {
	id := canonicalID(node.Identifier)
	if id == "" {
		id = canonicalID(mapKey)
	}
	n := node
	n.ID = strings.TrimSpace(node.ID)
	n.Identifier = id
	n.Title = strings.TrimSpace(node.Title)
	n.URL = strings.TrimSpace(node.URL)
	n.StateName = strings.TrimSpace(node.StateName)
	n.StateType = strings.ToLower(strings.TrimSpace(node.StateType))
	n.ParentID = canonicalID(node.ParentID)
	if n.ParentID == id {
		n.ParentID = ""
	}
	n.Labels = cloneTrimmedStrings(node.Labels)
	n.ChildIDs = normalizeUniqueIDs(node.ChildIDs, id)
	n.BlockedBy = normalizeBlockers(node.BlockedBy, id)
	return n
}

func cloneTrimmedStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, s := range items {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func normalizeUniqueIDs(raw []string, selfID string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		cid := canonicalID(item)
		if cid == "" || cid == selfID {
			continue
		}
		if _, dup := seen[cid]; dup {
			continue
		}
		seen[cid] = struct{}{}
		out = append(out, cid)
	}
	return out
}

func normalizeBlockers(raw []BlockerRef, selfID string) []BlockerRef {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]BlockerRef, 0, len(raw))
	for _, b := range raw {
		cid := canonicalID(b.Identifier)
		uid := strings.TrimSpace(b.ID)
		key := cid
		if key == "" {
			key = "uuid:" + uid
		}
		if (cid == "" && uid == "") || cid == selfID {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, BlockerRef{
			ID:         uid,
			Identifier: cid,
			Title:      strings.TrimSpace(b.Title),
			StateName:  strings.TrimSpace(b.StateName),
			StateType:  strings.ToLower(strings.TrimSpace(b.StateType)),
		})
	}
	return out
}

func buildDeterministicOrder(rootID string, rawOrder []string, nodes map[string]IssueNode) []string {
	seen := make(map[string]struct{}, len(nodes))
	order := make([]string, 0, len(nodes))
	appendIfValid := func(id string) {
		cid := canonicalID(id)
		if cid == "" {
			return
		}
		if _, ok := nodes[cid]; !ok {
			return
		}
		if _, dup := seen[cid]; dup {
			return
		}
		seen[cid] = struct{}{}
		order = append(order, cid)
	}
	appendIfValid(rootID)
	for _, id := range rawOrder {
		appendIfValid(id)
	}
	for _, id := range slices.Sorted(maps.Keys(nodes)) {
		appendIfValid(id)
	}
	return order
}

func reconcileParentChildLinks(s *Subtree) {
	for _, id := range s.Order {
		syncNodeParentAndChildren(s, id)
	}
	for _, id := range s.Order {
		finalizeNodeContainerState(s, id)
	}
}

func syncNodeParentAndChildren(s *Subtree, id string) {
	node := s.Nodes[id]
	if node.ParentID != "" {
		if parent, ok := s.Nodes[node.ParentID]; ok && !slices.Contains(parent.ChildIDs, id) {
			parent.ChildIDs = append(parent.ChildIDs, id)
			s.Nodes[node.ParentID] = parent
		}
	}
	for _, childID := range node.ChildIDs {
		child, ok := s.Nodes[childID]
		if ok && child.ParentID == "" {
			child.ParentID = id
			s.Nodes[childID] = child
		}
	}
}

func finalizeNodeContainerState(s *Subtree, id string) {
	node := s.Nodes[id]
	validChildren := make([]string, 0, len(node.ChildIDs))
	for _, childID := range node.ChildIDs {
		if _, ok := s.Nodes[childID]; ok {
			validChildren = append(validChildren, childID)
		}
	}
	node.ChildIDs = validChildren
	if id == s.RootID || len(node.ChildIDs) > 0 || node.HasLabel("epic") || hasBracketPrefix(node.Title, "[epic]") {
		node.IsContainer = true
	}
	s.Nodes[id] = node
}

// LeafIDs returns all non-container leaf identifiers in deterministic subtree order.
func (s Subtree) LeafIDs() []string {
	out := make([]string, 0, len(s.Order))
	for _, id := range s.Order {
		node, ok := s.Nodes[id]
		if !ok || node.IsContainer {
			continue
		}
		out = append(out, id)
	}
	return out
}

// IsAncestor reports whether ancestorID is a strict parent/ancestor of nodeID within s.
func (s Subtree) IsAncestor(ancestorID, nodeID string) bool {
	if ancestorID == "" || nodeID == "" || ancestorID == nodeID {
		return false
	}
	visited := make(map[string]struct{}, 4)
	cur := nodeID
	for cur != "" {
		if _, seen := visited[cur]; seen {
			return false
		}
		visited[cur] = struct{}{}
		node, ok := s.Nodes[cur]
		if !ok {
			return false
		}
		if node.ParentID == ancestorID {
			return true
		}
		cur = node.ParentID
	}
	return false
}

// DescendantLeaves returns all leaf identifiers under nodeID (or [nodeID] if nodeID is itself a leaf)
// ordered consistently with s.Order.
func (s Subtree) DescendantLeaves(nodeID string) []string {
	node, ok := s.Nodes[nodeID]
	if !ok {
		return nil
	}
	if !node.IsContainer {
		return []string{nodeID}
	}
	reachable := make(map[string]struct{})
	s.collectDescendantLeaves(nodeID, make(map[string]struct{}), reachable)
	if len(reachable) == 0 {
		return nil
	}
	out := make([]string, 0, len(reachable))
	for _, id := range s.Order {
		if _, ok := reachable[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

func (s Subtree) collectDescendantLeaves(nodeID string, visited, leaves map[string]struct{}) {
	if _, seen := visited[nodeID]; seen {
		return
	}
	visited[nodeID] = struct{}{}
	node, ok := s.Nodes[nodeID]
	if !ok {
		return
	}
	if !node.IsContainer {
		leaves[nodeID] = struct{}{}
		return
	}
	for _, childID := range node.ChildIDs {
		s.collectDescendantLeaves(childID, visited, leaves)
	}
}
