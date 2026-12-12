package linear

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	subtreeChildrenPageSize = 50
	maxSubtreePages         = 20
	maxEpicRootHops         = 4
)

// EpicSubtreeNode represents an Epic, Feature container, or Leaf issue within an Epic subtree DAG.
type EpicSubtreeNode struct {
	Issue      Issue          `json:"issue"`
	ParentID   string         `json:"parent_id,omitempty"` // uppercase parent identifier (e.g. "SAC-470") or UUID fallback
	ParentUUID string         `json:"parent_uuid,omitempty"`
	ChildIDs   []string       `json:"child_ids,omitempty"` // sorted/deterministic child identifiers
	ChildCount int            `json:"child_count"`
	Blocks     []RelatedIssue `json:"blocks,omitempty"`
	BlockedBy  []RelatedIssue `json:"blocked_by,omitempty"`
}

// EpicSubtree holds a materialized Container issue and up to two levels of descendants
// together with their deduplicated blocking/blocked-by relation edges.
type EpicSubtree struct {
	Root  EpicSubtreeNode            `json:"root"`
	Nodes map[string]EpicSubtreeNode `json:"nodes"` // keyed by uppercase Identifier (e.g. "SAC-501")
	Order []string                   `json:"order"` // deterministic identifier order (root + BFS/sorted descendants)
}

type gqlHydratedIssue struct {
	gqlIssue
	Parent           *gqlParentIssue        `json:"parent"`
	Children         *gqlChildConnection    `json:"children"`
	Relations        *gqlRelationConnection `json:"relations"`
	InverseRelations *gqlRelationConnection `json:"inverseRelations"`
}

func (g gqlHydratedIssue) toHydratedIssue() Issue {
	iss := g.toIssue()
	if g.Parent != nil && (strings.TrimSpace(g.Parent.ID) != "" || strings.TrimSpace(g.Parent.Identifier) != "") {
		parentRel := g.Parent.toRelatedIssue(RelationParent)
		parentRel.Comments = nil
		iss.Parent = &parentRel
	}
	if g.Children != nil {
		iss.ChildCount = len(g.Children.Nodes)
	}
	iss.Blocks, iss.BlockedBy = splitBlockingRelations(iss, g.Relations, g.InverseRelations)
	return iss
}

type gqlSubtreeChildConnection struct {
	Nodes    []gqlHydratedIssue `json:"nodes"`
	PageInfo *gqlPageInfo       `json:"pageInfo,omitempty"`
}

type gqlSubtreeRoot struct {
	gqlIssue
	Parent           *gqlParentIssue            `json:"parent"`
	Relations        *gqlRelationConnection     `json:"relations"`
	InverseRelations *gqlRelationConnection     `json:"inverseRelations"`
	Children         *gqlSubtreeChildConnection `json:"children"`
}

func (g gqlSubtreeRoot) toRootIssue(childCount int) Issue {
	iss := g.toIssue()
	if g.Parent != nil && (strings.TrimSpace(g.Parent.ID) != "" || strings.TrimSpace(g.Parent.Identifier) != "") {
		parentRel := g.Parent.toRelatedIssue(RelationParent)
		parentRel.Comments = nil
		iss.Parent = &parentRel
	}
	iss.ChildCount = childCount
	iss.Blocks, iss.BlockedBy = splitBlockingRelations(iss, g.Relations, g.InverseRelations)
	return iss
}

const getEpicSubtreeRootQuery = `query GetEpicSubtreeRoot($id: String!, $first: Int!, $after: String) {
	issue(id: $id) {
		id
		identifier
		title
		description
		url
		updatedAt
		state { id name type }
		team { id key name }
		project { id name }
		labels(first: 25) { nodes { id name } }
		parent {
			id
			identifier
			title
			description
			url
			state { id name type }
			labels(first: 20) { nodes { id name } }
		}
		relations(first: 50) {
			nodes {
				type
				relatedIssue {
					id
					identifier
					title
					description
					url
					state { id name type }
				}
			}
		}
		inverseRelations(first: 50) {
			nodes {
				type
				issue {
					id
					identifier
					title
					description
					url
					state { id name type }
				}
			}
		}
		children(first: $first, after: $after) {
			nodes {
				id
				identifier
				title
				description
				url
				updatedAt
				state { id name type }
				team { id key name }
				project { id name }
				labels(first: 20) { nodes { id name } }
				parent {
					id
					identifier
					title
					url
					state { id name type }
				}
				relations(first: 25) {
					nodes {
						type
						relatedIssue {
							id
							identifier
							title
							description
							url
							state { id name type }
						}
					}
				}
				inverseRelations(first: 25) {
					nodes {
						type
						issue {
							id
							identifier
							title
							description
							url
							state { id name type }
						}
					}
				}
				children(first: 50) {
					nodes { id identifier }
					pageInfo { hasNextPage endCursor }
				}
			}
			pageInfo {
				hasNextPage
				endCursor
			}
		}
	}
}`

const listSubtreeChildrenQuery = `query ListSubtreeChildren($first: Int!, $after: String, $filter: IssueFilter!) {
	issues(first: $first, after: $after, filter: $filter) {
		nodes {
			id
			identifier
			title
			description
			url
			updatedAt
			state { id name type }
			team { id key name }
			project { id name }
			labels(first: 20) { nodes { id name } }
			parent {
				id
				identifier
				title
				url
				state { id name type }
			}
			relations(first: 25) {
				nodes {
					type
					relatedIssue {
						id
						identifier
						title
						description
						url
						state { id name type }
					}
				}
			}
			inverseRelations(first: 25) {
				nodes {
					type
					issue {
						id
						identifier
						title
						description
						url
						state { id name type }
					}
				}
			}
			children(first: 50) {
				nodes { id identifier }
			}
		}
		pageInfo {
			hasNextPage
			endCursor
		}
	}
}`

// GetEpicSubtree fetches a root Container issue and up to two levels of descendants
// (Epic -> Features -> Leaves or Epic -> Leaves), normalizing blocking/blocked-by relations
// and returning a deterministic node map and BFS order.
func (c *Client) GetEpicSubtree(ctx context.Context, rootIDOrIdentifier string) (EpicSubtree, error) {
	rootIDOrIdentifier = strings.TrimSpace(rootIDOrIdentifier)
	if rootIDOrIdentifier == "" {
		return EpicSubtree{}, errors.New("linear: root issue id is required")
	}

	rootRaw, level1Raw, err := c.fetchSubtreeRootAndChildren(ctx, rootIDOrIdentifier)
	if err != nil {
		return EpicSubtree{}, err
	}

	rootKey := canonicalNodeKey(rootRaw.Identifier, rootRaw.ID)
	if rootKey == "" {
		return EpicSubtree{}, fmt.Errorf("linear: issue %q returned empty identifier and id", rootIDOrIdentifier)
	}

	nodes := make(map[string]EpicSubtreeNode, 1+len(level1Raw))
	uuidToKey := make(map[string]string, 1+len(level1Raw))

	rootNode := buildRootSubtreeNode(rootRaw)
	nodes[rootKey] = rootNode
	if rootUUID := strings.TrimSpace(rootRaw.ID); rootUUID != "" {
		uuidToKey[rootUUID] = rootKey
	}

	level1Keys, featureParentUUIDs := populateLevel1Nodes(rootNode.Issue, rootKey, level1Raw, nodes, uuidToKey)
	rootNode.ChildIDs = level1Keys
	rootNode.ChildCount = len(level1Keys)
	rootNode.Issue.ChildCount = len(level1Keys)
	nodes[rootKey] = rootNode

	if len(featureParentUUIDs) > 0 {
		level2Raw, err := c.fetchSubtreeChildrenByParents(ctx, featureParentUUIDs)
		if err != nil {
			return EpicSubtree{}, err
		}
		populateLevel2Nodes(level2Raw, nodes, uuidToKey)
	}

	reconcileSubtreeRelations(nodes, uuidToKey)
	order := buildSubtreeOrder(rootKey, nodes)
	return EpicSubtree{
		Root:  nodes[rootKey],
		Nodes: nodes,
		Order: order,
	}, nil
}

// ResolveEpicRoot walks parent pointers (bounded to 4 hops with a cycle guard) to resolve
// the governing ancestor Container for an issue.
//
// In a 2-level hierarchy (Epic -> Feature -> Leaf), it prefers the highest ancestor Container
// currently in the "In Progress" workflow state (so full Epic launches resolve to the Epic while
// partial-subtree Feature launches under an unstarted Epic resolve to the Feature), falling back
// to the highest ancestor Container when no ancestor is currently "In Progress".
// Returns (nil, nil) when the issue has no parent Container.
func (c *Client) ResolveEpicRoot(ctx context.Context, issueIDOrIdentifier string) (*Issue, error) {
	id := strings.TrimSpace(issueIDOrIdentifier)
	if id == "" {
		return nil, errors.New("linear: issue id is required")
	}

	current, err := c.GetIssue(ctx, id)
	if err != nil {
		return nil, err
	}
	if current.Parent == nil {
		return nil, nil //nolint:nilnil // contract returns (nil, nil) when an issue has no parent container
	}

	visited := make(map[string]struct{}, maxEpicRootHops*2+2)
	markIssueVisited(visited, current.ID, current.Identifier)

	var ancestors []Issue
	parentRef := current.Parent
	for range maxEpicRootHops {
		if parentRef == nil || isIssueRefVisited(visited, parentRef.ID, parentRef.Identifier) {
			break
		}
		nextLookup := cmp.Or(strings.TrimSpace(parentRef.ID), strings.TrimSpace(parentRef.Identifier))
		if nextLookup == "" {
			break
		}
		parentIssue, err := c.GetIssue(ctx, nextLookup)
		if err != nil {
			return nil, err
		}
		if isIssueRefVisited(visited, parentIssue.ID, parentIssue.Identifier) {
			break
		}
		markIssueVisited(visited, parentIssue.ID, parentIssue.Identifier)
		if parentIssue.ChildCount == 0 {
			parentIssue.ChildCount = 1
		}
		ancestors = append(ancestors, parentIssue)
		parentRef = parentIssue.Parent
	}

	return selectGoverningAncestor(ancestors), nil
}

func selectGoverningAncestor(ancestors []Issue) *Issue {
	if len(ancestors) == 0 {
		return nil
	}
	for _, anc := range slices.Backward(ancestors) {
		if strings.EqualFold(strings.TrimSpace(anc.State.Name), "In Progress") {
			chosen := anc
			return &chosen
		}
	}
	highest := ancestors[len(ancestors)-1]
	return &highest
}

func markIssueVisited(visited map[string]struct{}, uuid, identifier string) {
	if u := strings.ToUpper(strings.TrimSpace(uuid)); u != "" {
		visited[u] = struct{}{}
	}
	if ident := strings.ToUpper(strings.TrimSpace(identifier)); ident != "" {
		visited[ident] = struct{}{}
	}
}

func isIssueRefVisited(visited map[string]struct{}, uuid, identifier string) bool {
	if u := strings.ToUpper(strings.TrimSpace(uuid)); u != "" {
		if _, ok := visited[u]; ok {
			return true
		}
	}
	if ident := strings.ToUpper(strings.TrimSpace(identifier)); ident != "" {
		if _, ok := visited[ident]; ok {
			return true
		}
	}
	return false
}

func (c *Client) fetchSubtreeRootAndChildren(ctx context.Context, rootID string) (gqlSubtreeRoot, []gqlHydratedIssue, error) {
	var (
		rootOut     gqlSubtreeRoot
		childrenOut []gqlHydratedIssue
		afterCursor string
		seenCursors = make(map[string]struct{})
	)
	for range maxSubtreePages {
		vars := map[string]any{
			"id":    rootID,
			"first": subtreeChildrenPageSize,
		}
		if afterCursor != "" {
			vars["after"] = afterCursor
		}
		var resp struct {
			Issue *gqlSubtreeRoot `json:"issue"`
		}
		if err := c.doGraphQL(ctx, getEpicSubtreeRootQuery, vars, &resp); err != nil {
			return gqlSubtreeRoot{}, nil, err
		}
		if resp.Issue == nil || strings.TrimSpace(resp.Issue.ID) == "" {
			return gqlSubtreeRoot{}, nil, fmt.Errorf("linear: issue %q not found", rootID)
		}
		if afterCursor == "" {
			rootOut = *resp.Issue
		}
		if resp.Issue.Children == nil {
			break
		}
		childrenOut = append(childrenOut, resp.Issue.Children.Nodes...)
		next, ok := advancePageCursor(resp.Issue.Children.PageInfo, seenCursors)
		if !ok {
			break
		}
		afterCursor = next
	}
	return rootOut, childrenOut, nil
}

func (c *Client) fetchSubtreeChildrenByParents(ctx context.Context, parentUUIDs []string) ([]gqlHydratedIssue, error) {
	var (
		out         []gqlHydratedIssue
		afterCursor string
		seenCursors = make(map[string]struct{})
		filter      = map[string]any{
			"parent": map[string]any{
				"id": map[string]any{"in": parentUUIDs},
			},
		}
	)
	for range maxSubtreePages {
		vars := map[string]any{
			"first":  subtreeChildrenPageSize,
			"filter": filter,
		}
		if afterCursor != "" {
			vars["after"] = afterCursor
		}
		var resp struct {
			Issues struct {
				Nodes    []gqlHydratedIssue `json:"nodes"`
				PageInfo *gqlPageInfo       `json:"pageInfo"`
			} `json:"issues"`
		}
		if err := c.doGraphQL(ctx, listSubtreeChildrenQuery, vars, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Issues.Nodes...)
		next, ok := advancePageCursor(resp.Issues.PageInfo, seenCursors)
		if !ok {
			break
		}
		afterCursor = next
	}
	return out, nil
}

func advancePageCursor(info *gqlPageInfo, seen map[string]struct{}) (string, bool) {
	if info == nil || !info.HasNextPage {
		return "", false
	}
	next := strings.TrimSpace(info.EndCursor)
	if next == "" {
		return "", false
	}
	if _, dup := seen[next]; dup {
		return "", false
	}
	seen[next] = struct{}{}
	return next, true
}

func buildRootSubtreeNode(rootRaw gqlSubtreeRoot) EpicSubtreeNode {
	iss := rootRaw.toRootIssue(0)
	var parentID, parentUUID string
	if iss.Parent != nil {
		parentID = canonicalNodeKey(iss.Parent.Identifier, iss.Parent.ID)
		parentUUID = strings.TrimSpace(iss.Parent.ID)
	}
	return EpicSubtreeNode{
		Issue:      iss,
		ParentID:   parentID,
		ParentUUID: parentUUID,
		Blocks:     iss.Blocks,
		BlockedBy:  iss.BlockedBy,
	}
}

func populateLevel1Nodes(
	rootIssue Issue,
	rootKey string,
	rawChildren []gqlHydratedIssue,
	nodes map[string]EpicSubtreeNode,
	uuidToKey map[string]string,
) ([]string, []string) {
	rootUUID := strings.TrimSpace(rootIssue.ID)
	rootRel := issueToRelated(rootIssue, RelationParent)
	var childKeys []string
	var featureUUIDs []string
	seenFeatures := make(map[string]struct{})

	for _, raw := range rawChildren {
		key := canonicalNodeKey(raw.Identifier, raw.ID)
		if key == "" || key == rootKey {
			continue
		}
		if _, exists := nodes[key]; exists {
			continue
		}
		node := buildDescendantSubtreeNode(raw, rootKey, rootUUID, &rootRel)
		nodes[key] = node
		if uid := strings.TrimSpace(node.Issue.ID); uid != "" {
			uuidToKey[uid] = key
		}
		childKeys = append(childKeys, key)

		if raw.Children != nil && len(raw.Children.Nodes) > 0 {
			if uid := strings.TrimSpace(raw.ID); uid != "" {
				if _, dup := seenFeatures[uid]; !dup {
					seenFeatures[uid] = struct{}{}
					featureUUIDs = append(featureUUIDs, uid)
				}
			}
		}
	}
	slices.Sort(childKeys)
	return childKeys, featureUUIDs
}

func populateLevel2Nodes(
	rawGrandchildren []gqlHydratedIssue,
	nodes map[string]EpicSubtreeNode,
	uuidToKey map[string]string,
) {
	childrenByParent := make(map[string][]string)
	for _, raw := range rawGrandchildren {
		key := canonicalNodeKey(raw.Identifier, raw.ID)
		if key == "" {
			continue
		}
		if _, exists := nodes[key]; exists {
			continue
		}
		parentKey, parentUUID := resolveSubtreeParentKey(raw.Parent, uuidToKey)
		if parentKey == "" {
			continue
		}
		var fallbackParent *RelatedIssue
		if parentNode, ok := nodes[parentKey]; ok {
			rel := issueToRelated(parentNode.Issue, RelationParent)
			fallbackParent = &rel
			if parentUUID == "" {
				parentUUID = strings.TrimSpace(parentNode.Issue.ID)
			}
		}
		node := buildDescendantSubtreeNode(raw, parentKey, parentUUID, fallbackParent)
		nodes[key] = node
		if uid := strings.TrimSpace(node.Issue.ID); uid != "" {
			uuidToKey[uid] = key
		}
		childrenByParent[parentKey] = append(childrenByParent[parentKey], key)
	}

	for parentKey, leafKeys := range childrenByParent {
		parentNode, ok := nodes[parentKey]
		if !ok {
			continue
		}
		slices.Sort(leafKeys)
		parentNode.ChildIDs = leafKeys
		parentNode.ChildCount = len(leafKeys)
		parentNode.Issue.ChildCount = len(leafKeys)
		nodes[parentKey] = parentNode
	}
}

func resolveSubtreeParentKey(parent *gqlParentIssue, uuidToKey map[string]string) (string, string) {
	if parent == nil {
		return "", ""
	}
	parentUUID := strings.TrimSpace(parent.ID)
	if parentUUID != "" {
		if mapped, ok := uuidToKey[parentUUID]; ok {
			return mapped, parentUUID
		}
	}
	return canonicalNodeKey(parent.Identifier, parentUUID), parentUUID
}

func buildDescendantSubtreeNode(raw gqlHydratedIssue, parentKey, parentUUID string, fallbackParent *RelatedIssue) EpicSubtreeNode {
	iss := raw.toHydratedIssue()
	if iss.Parent == nil && fallbackParent != nil {
		cp := *fallbackParent
		iss.Parent = &cp
	}
	childIDs := extractStubChildKeys(raw.Children)
	childCount := max(len(childIDs), iss.ChildCount)
	iss.ChildCount = childCount
	return EpicSubtreeNode{
		Issue:      iss,
		ParentID:   parentKey,
		ParentUUID: parentUUID,
		ChildIDs:   childIDs,
		ChildCount: childCount,
		Blocks:     iss.Blocks,
		BlockedBy:  iss.BlockedBy,
	}
}

func extractStubChildKeys(conn *gqlChildConnection) []string {
	if conn == nil || len(conn.Nodes) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(conn.Nodes))
	out := make([]string, 0, len(conn.Nodes))
	for _, stub := range conn.Nodes {
		key := canonicalNodeKey(stub.Identifier, stub.ID)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	slices.Sort(out)
	return out
}

func reconcileSubtreeRelations(nodes map[string]EpicSubtreeNode, uuidToKey map[string]string) {
	keys := make([]string, 0, len(nodes))
	for k := range nodes {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, key := range keys {
		node := nodes[key]
		for _, target := range node.Blocks {
			targetKey := lookupSubtreeKey(target, uuidToKey)
			targetNode, ok := nodes[targetKey]
			if !ok || targetKey == key {
				continue
			}
			targetNode.BlockedBy = appendUniqueRelated(targetNode.BlockedBy, issueToRelated(node.Issue, RelationBlockedBy))
			nodes[targetKey] = targetNode
		}
		for _, blocker := range node.BlockedBy {
			blockerKey := lookupSubtreeKey(blocker, uuidToKey)
			blockerNode, ok := nodes[blockerKey]
			if !ok || blockerKey == key {
				continue
			}
			blockerNode.Blocks = appendUniqueRelated(blockerNode.Blocks, issueToRelated(node.Issue, RelationBlocks))
			nodes[blockerKey] = blockerNode
		}
	}

	for _, key := range keys {
		node := nodes[key]
		sortRelatedIssues(node.Blocks)
		sortRelatedIssues(node.BlockedBy)
		node.Issue.Blocks = node.Blocks
		node.Issue.BlockedBy = node.BlockedBy
		nodes[key] = node
	}
}

func lookupSubtreeKey(rel RelatedIssue, uuidToKey map[string]string) string {
	if uid := strings.TrimSpace(rel.ID); uid != "" {
		if mapped, ok := uuidToKey[uid]; ok {
			return mapped
		}
	}
	return canonicalNodeKey(rel.Identifier, rel.ID)
}

func appendUniqueRelated(existing []RelatedIssue, candidate RelatedIssue) []RelatedIssue {
	candKey := canonicalNodeKey(candidate.Identifier, candidate.ID)
	if candKey == "" {
		return existing
	}
	for _, item := range existing {
		if canonicalNodeKey(item.Identifier, item.ID) == candKey {
			return existing
		}
	}
	return append(existing, candidate)
}

func buildSubtreeOrder(rootKey string, nodes map[string]EpicSubtreeNode) []string {
	order := make([]string, 0, len(nodes))
	seen := make(map[string]struct{}, len(nodes))
	appendKey := func(k string) {
		if k == "" {
			return
		}
		if _, dup := seen[k]; dup {
			return
		}
		if _, exists := nodes[k]; !exists {
			return
		}
		seen[k] = struct{}{}
		order = append(order, k)
	}

	appendKey(rootKey)
	rootNode := nodes[rootKey]
	for _, l1 := range rootNode.ChildIDs {
		appendKey(l1)
	}
	for _, l1 := range rootNode.ChildIDs {
		for _, l2 := range nodes[l1].ChildIDs {
			appendKey(l2)
		}
	}
	return order
}

func issueToRelated(iss Issue, kind string) RelatedIssue {
	return RelatedIssue{
		ID:           iss.ID,
		Identifier:   iss.Identifier,
		Title:        iss.Title,
		Description:  iss.Description,
		URL:          iss.URL,
		State:        iss.State,
		Labels:       slices.Clone(iss.Labels),
		RelationKind: kind,
	}
}

func splitBlockingRelations(
	self Issue,
	outbound *gqlRelationConnection,
	inbound *gqlRelationConnection,
) (blocks, blockedBy []RelatedIssue) {
	seenBlocks := make(map[string]struct{})
	seenBlockedBy := make(map[string]struct{})

	record := func(target *gqlLinkedIssue, kind string) {
		if target == nil {
			return
		}
		key := canonicalNodeKey(target.Identifier, target.ID)
		if key == "" || isSameIssueRef(self, target) {
			return
		}
		rel := RelatedIssue{
			ID:           target.ID,
			Identifier:   target.Identifier,
			Title:        target.Title,
			Description:  target.Description,
			URL:          target.URL,
			State:        target.State,
			RelationKind: kind,
		}
		switch kind {
		case RelationBlocks:
			if _, dup := seenBlocks[key]; !dup {
				seenBlocks[key] = struct{}{}
				blocks = append(blocks, rel)
			}
		case RelationBlockedBy:
			if _, dup := seenBlockedBy[key]; !dup {
				seenBlockedBy[key] = struct{}{}
				blockedBy = append(blockedBy, rel)
			}
		}
	}

	if outbound != nil {
		for _, node := range outbound.Nodes {
			record(node.RelatedIssue, normalizeRelationKind(node.Type, false))
		}
	}
	if inbound != nil {
		for _, node := range inbound.Nodes {
			record(node.Issue, normalizeRelationKind(node.Type, true))
		}
	}

	sortRelatedIssues(blocks)
	sortRelatedIssues(blockedBy)
	return blocks, blockedBy
}

func isSameIssueRef(self Issue, target *gqlLinkedIssue) bool {
	if self.ID != "" && strings.TrimSpace(target.ID) == strings.TrimSpace(self.ID) {
		return true
	}
	selfIdent := strings.TrimSpace(self.Identifier)
	targetIdent := strings.TrimSpace(target.Identifier)
	return selfIdent != "" && strings.EqualFold(selfIdent, targetIdent)
}

func sortRelatedIssues(items []RelatedIssue) {
	slices.SortStableFunc(items, func(a, b RelatedIssue) int {
		return strings.Compare(
			canonicalNodeKey(a.Identifier, a.ID),
			canonicalNodeKey(b.Identifier, b.ID),
		)
	})
}

func canonicalNodeKey(identifier, uuid string) string {
	if ident := strings.ToUpper(strings.TrimSpace(identifier)); ident != "" {
		return ident
	}
	return strings.TrimSpace(uuid)
}
