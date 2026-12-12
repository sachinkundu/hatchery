package epic

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// PlanMarker returns the deterministic HTML comment marker embedded in Epic Execution Plan Linear comments.
func PlanMarker(epicID string) string {
	return "<!-- hatchery:epic-plan:" + canonicalID(epicID) + " -->"
}

// DoneMarker returns the deterministic HTML comment marker embedded in Epic Completion Rollup Linear comments.
func DoneMarker(epicID string) string {
	return "<!-- hatchery:epic-done:" + canonicalID(epicID) + " -->"
}

// FormatSubtreeSummary renders a deterministic Markdown table of an Epic subtree's child Features,
// Leaf tasks/bugs, existing blocked_by edges, labels, and states for RoleEpicPlanner prompt input.
func FormatSubtreeSummary(rawSubtree Subtree) string {
	subtree := normalizeSubtree(rawSubtree)
	if len(subtree.Order) == 0 {
		return "_Empty Epic subtree._"
	}

	var b strings.Builder
	b.WriteString("| Issue | Kind | Parent | State | Labels | Blocked By | Title |\n")
	b.WriteString("| :--- | :--- | :--- | :--- | :--- | :--- | :--- |\n")
	for _, id := range subtree.Order {
		node := subtree.Nodes[id]
		parent := "—"
		if node.ParentID != "" {
			parent = "`" + node.ParentID + "`"
		}
		labels := "—"
		if len(node.Labels) > 0 {
			labels = sanitizeTableCell(strings.Join(node.Labels, ", "))
		}
		blockers := formatNodeBlockerRefs(node.BlockedBy)
		state := cmp.Or(node.StateName, node.StateType, "Unknown")
		fmt.Fprintf(
			&b,
			"| `%s` | %s | %s | `%s` | %s | %s | %s |\n",
			node.Identifier,
			describeNodeKind(subtree, node),
			parent,
			sanitizeTableCell(state),
			labels,
			blockers,
			sanitizeTableCell(cmp.Or(node.Title, "—")),
		)
	}
	return strings.TrimSpace(b.String())
}

// FormatCycleReportMarkdown renders an actionable Needs Human Linear escalation comment when
// human-authored Linear blocked_by relations inside an Epic subtree form a cycle.
func FormatCycleReportMarkdown(epicID string, cycleErr *HumanCycleError) string {
	id := canonicalID(epicID)
	var b strings.Builder
	fmt.Fprintf(&b, "## Hatchery Epic Launch Blocked — Dependency Cycle Detected (`%s`)\n\n", id)
	b.WriteString("Hatchery paused `epic-launch` and moved this Epic to **Needs Human** because existing Linear `blocks` / `blocked by` relations form a dependency cycle:\n\n")
	if cycleErr != nil && len(cycleErr.Cycle) > 0 {
		formatted := make([]string, 0, len(cycleErr.Cycle))
		for _, nodeID := range cycleErr.Cycle {
			formatted = append(formatted, "`"+canonicalID(nodeID)+"`")
		}
		fmt.Fprintf(&b, "- **Cycle path:** %s\n\n", strings.Join(formatted, " -> "))
	} else {
		b.WriteString("- **Cycle path:** _(unspecified cycle in human-authored Linear relations)_\n\n")
	}
	b.WriteString("### How to Resolve\n\n")
	b.WriteString("1. Remove or break at least one `blocks` / `blocked by` link in the cycle above in Linear.\n")
	fmt.Fprintf(&b, "2. Move `%s` back to **In Progress** (or **Ready** / **Todo**) to re-run `epic-launch`.\n", id)
	return strings.TrimSpace(b.String())
}

// FormatExecutionPlanMarkdown renders the deterministic Epic Execution Plan Linear comment
// (inherited automatically by child dev-flow runs via .hatchery/linear/<EPIC-ID>.md).
func FormatExecutionPlanMarkdown(epicID string, rawSubtree Subtree, plan ExecutionPlan) string {
	subtree := normalizeSubtree(rawSubtree)
	id := cmp.Or(canonicalID(epicID), canonicalID(plan.EpicID), subtree.RootID)

	var b strings.Builder
	b.WriteString(PlanMarker(id))
	b.WriteString("\n")

	if root, ok := subtree.Nodes[id]; ok && root.Title != "" {
		fmt.Fprintf(&b, "## Hatchery Epic Execution Plan — `%s`: %s\n\n", id, sanitizeInline(root.Title))
	} else {
		fmt.Fprintf(&b, "## Hatchery Epic Execution Plan — `%s`\n\n", id)
	}

	if summary := strings.TrimSpace(plan.Summary); summary != "" {
		b.WriteString(summary)
		b.WriteString("\n\n")
	}

	writeExecutionWavesTable(&b, subtree, plan)
	writeNewRelationsSection(&b, plan.NewRelations)
	writeDroppedEdgesSection(&b, plan.DroppedEdges)

	return strings.TrimSpace(b.String())
}

func writeExecutionWavesTable(b *strings.Builder, subtree Subtree, plan ExecutionPlan) {
	b.WriteString("### Execution Waves & Cross-Slice Scope Boundaries\n\n")
	if len(plan.Waves) == 0 {
		b.WriteString("_No executable leaf issues found in this Epic subtree._\n\n")
		return
	}

	blockersByLeaf := collectWaveBlockersByLeaf(subtree, plan.Edges)
	leavesByID := plan.LeavesByID
	if len(leavesByID) == 0 && len(plan.Leaves) > 0 {
		leavesByID = indexPlannerLeaves(plan.Leaves)
	}

	b.WriteString("| Wave | Issue | Mode | Blocked By | Cross-Slice Scope Boundary |\n")
	b.WriteString("| :--- | :--- | :--- | :--- | :--- |\n")
	for waveIdx, wave := range plan.Waves {
		waveLabel := fmt.Sprintf("Wave %d", waveIdx+1)
		for _, issueID := range wave {
			cid := canonicalID(issueID)
			node := subtree.Nodes[cid]
			pl := leavesByID[cid]
			mode := cmp.Or(string(pl.Mode), string(ModeDevFlow))
			scope := sanitizeTableCell(cmp.Or(pl.ScopeBoundary, "—"))
			fmt.Fprintf(
				b,
				"| %s | %s | `%s` | %s | %s |\n",
				waveLabel,
				formatIssueCell(cid, node),
				sanitizeTableCell(mode),
				formatBlockerListCell(blockersByLeaf[cid]),
				scope,
			)
		}
	}
	b.WriteString("\n")
}

func collectWaveBlockersByLeaf(subtree Subtree, edges []PlannerEdge) map[string][]string {
	out := make(map[string][]string)
	appendUnique := func(target, blocker string) {
		if blocker == "" || blocker == target {
			return
		}
		if !slices.Contains(out[target], blocker) {
			out[target] = append(out[target], blocker)
		}
	}
	for _, edge := range edges {
		appendUnique(canonicalID(edge.To), canonicalID(edge.From))
	}
	for _, leafID := range subtree.LeafIDs() {
		leaf := subtree.Nodes[leafID]
		for _, br := range leaf.BlockedBy {
			if _, internal := subtree.Nodes[br.Identifier]; !internal {
				appendUnique(leafID, cmp.Or(br.Identifier, br.ID))
			}
		}
	}
	return out
}

func writeNewRelationsSection(b *strings.Builder, relations []PlannerEdge) {
	b.WriteString("### Newly Added Linear `blocks` Relations\n\n")
	if len(relations) == 0 {
		b.WriteString("_None (all dependencies were already present in Linear or no cross-slice dependencies were required)._\n")
		return
	}
	for _, rel := range relations {
		from := canonicalID(rel.From)
		to := canonicalID(rel.To)
		kind := cmp.Or(string(rel.Kind), string(EdgeLogical))
		reason := strings.TrimSpace(rel.Reason)
		if reason != "" {
			fmt.Fprintf(b, "- `%s` blocks `%s` (`%s`): %s\n", from, to, kind, sanitizeInline(reason))
		} else {
			fmt.Fprintf(b, "- `%s` blocks `%s` (`%s`)\n", from, to, kind)
		}
	}
}

func writeDroppedEdgesSection(b *strings.Builder, dropped []DroppedEdge) {
	if len(dropped) == 0 {
		return
	}
	b.WriteString("\n### Dropped Cyclic Inferred Edges\n\n")
	for _, d := range dropped {
		fmt.Fprintf(
			b,
			"- Dropped `%s` -> `%s` (`%s`): %s\n",
			canonicalID(d.Edge.From),
			canonicalID(d.Edge.To),
			cmp.Or(string(d.Edge.Kind), string(EdgeLogical)),
			sanitizeInline(cmp.Or(d.Reason, "would introduce a cycle")),
		)
	}
}

// FormatCompletionRollupMarkdown renders the deterministic Epic Completion Rollup Linear comment
// summarizing all completed/canceled child Features, Tasks, Manual Ops, and verified Bugs.
func FormatCompletionRollupMarkdown(epicID string, rawSubtree Subtree) string {
	subtree := normalizeSubtree(rawSubtree)
	id := cmp.Or(canonicalID(epicID), subtree.RootID)

	var b strings.Builder
	b.WriteString(DoneMarker(id))
	b.WriteString("\n")
	if root, ok := subtree.Nodes[id]; ok && root.Title != "" {
		fmt.Fprintf(&b, "## Hatchery Epic Completion Rollup — `%s`: %s\n\n", id, sanitizeInline(root.Title))
	} else {
		fmt.Fprintf(&b, "## Hatchery Epic Completion Rollup — `%s`\n\n", id)
	}

	counts := countDescendantRollupStats(subtree, id)
	fmt.Fprintf(
		&b,
		"Completed **%d** feature container(s), **%d** task/slice(s), and **%d** verified bug(s)",
		counts.featuresDone,
		counts.tasksDone,
		counts.bugsDone,
	)
	if counts.manualDone > 0 {
		fmt.Fprintf(&b, " (plus **%d** manual/ops item(s))", counts.manualDone)
	}
	if counts.canceled > 0 {
		fmt.Fprintf(&b, "; **%d** canceled item(s) skipped", counts.canceled)
	}
	b.WriteString(".\n\n")

	b.WriteString("| Issue | Kind | Parent | State | Title |\n")
	b.WriteString("| :--- | :--- | :--- | :--- | :--- |\n")
	wroteRows := false
	for _, nodeID := range subtree.Order {
		if nodeID == id {
			continue
		}
		wroteRows = true
		node := subtree.Nodes[nodeID]
		parent := "—"
		if node.ParentID != "" {
			parent = "`" + node.ParentID + "`"
		}
		state := cmp.Or(node.StateName, node.StateType, "Done")
		fmt.Fprintf(
			&b,
			"| %s | %s | %s | `%s` | %s |\n",
			formatIssueLinkOnly(node.Identifier, node.URL),
			describeRollupKind(node),
			parent,
			sanitizeTableCell(state),
			sanitizeTableCell(cmp.Or(node.Title, "—")),
		)
	}
	if !wroteRows {
		b.WriteString("| — | — | — | — | _No child issues_ |\n")
	}
	return strings.TrimSpace(b.String())
}

type rollupStats struct {
	featuresDone int
	tasksDone    int
	bugsDone     int
	manualDone   int
	canceled     int
}

func countDescendantRollupStats(subtree Subtree, rootID string) rollupStats {
	var st rollupStats
	for _, id := range subtree.Order {
		if id == rootID {
			continue
		}
		node := subtree.Nodes[id]
		if node.IsCanceled() {
			st.canceled++
			continue
		}
		switch {
		case node.IsContainer:
			st.featuresDone++
		case node.IsManualOps():
			st.manualDone++
		case node.IsBug():
			st.bugsDone++
		default:
			st.tasksDone++
		}
	}
	return st
}

func describeNodeKind(subtree Subtree, node IssueNode) string {
	switch {
	case node.Identifier == subtree.RootID:
		return "Epic"
	case node.IsContainer:
		return "Feature"
	case node.IsManualOps():
		return "Manual Ops"
	case node.IsBug():
		return "Bug"
	default:
		return "Task"
	}
}

func describeRollupKind(node IssueNode) string {
	switch {
	case node.IsContainer:
		return "Feature"
	case node.IsManualOps():
		return "Manual Ops"
	case node.IsBug():
		return "Verified Bug"
	default:
		return "Task"
	}
}

func formatIssueCell(id string, node IssueNode) string {
	link := formatIssueLinkOnly(id, node.URL)
	if strings.TrimSpace(node.Title) == "" {
		return link
	}
	return link + " — " + sanitizeTableCell(node.Title)
}

func formatIssueLinkOnly(id, url string) string {
	if trimmedURL := strings.TrimSpace(url); trimmedURL != "" {
		return fmt.Sprintf("[`%s`](%s)", id, trimmedURL)
	}
	return "`" + id + "`"
}

func formatNodeBlockerRefs(blockers []BlockerRef) string {
	if len(blockers) == 0 {
		return "—"
	}
	ids := make([]string, 0, len(blockers))
	for _, b := range blockers {
		if id := cmp.Or(b.Identifier, b.ID); id != "" {
			ids = append(ids, "`"+sanitizeTableCell(id)+"`")
		}
	}
	if len(ids) == 0 {
		return "—"
	}
	return strings.Join(ids, ", ")
}

func formatBlockerListCell(blockers []string) string {
	if len(blockers) == 0 {
		return "—"
	}
	formatted := make([]string, 0, len(blockers))
	for _, id := range blockers {
		formatted = append(formatted, "`"+sanitizeTableCell(id)+"`")
	}
	return strings.Join(formatted, ", ")
}

func sanitizeTableCell(s string) string {
	clean := sanitizeInline(s)
	return strings.ReplaceAll(clean, "|", `\|`)
}

func sanitizeInline(s string) string {
	replaced := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(strings.TrimSpace(s))
	return strings.Join(strings.Fields(replaced), " ")
}
