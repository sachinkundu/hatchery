package workflowrt

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/linear"
)

const (
	// MaxIncludedIssues bounds the number of bundled Closes/Fixes/Resolves issues
	// admitted into a single-pass run.
	MaxIncludedIssues = 15

	includedIssueRelationKind  = "included_closes"
	includedIssueRelationLabel = "Included (Closes)"
)

// SkippedIncludedIssue records a Closes/Fixes/Resolves directive candidate that
// was rejected fail-closed during host-side intake validation.
type SkippedIncludedIssue struct {
	IssueID string
	Reason  string
}

func resolveIncludedIssues(
	ctx context.Context,
	lin LinearClient,
	primary linear.Issue,
	selfFallback string,
	logFn func(string),
) ([]linear.IssueContext, []SkippedIncludedIssue) {
	primaryID := cmp.Or(strings.TrimSpace(primary.Identifier), strings.TrimSpace(selfFallback))
	candidates := linear.ParseClosingIssueIDs(primary.Description, primaryID)
	if len(candidates) == 0 || lin == nil {
		return nil, nil
	}

	var (
		admitted []linear.IssueContext
		skipped  []SkippedIncludedIssue
	)
	if len(candidates) > MaxIncludedIssues {
		for _, extra := range candidates[MaxIncludedIssues:] {
			reason := fmt.Sprintf("exceeded max included issues cap (%d)", MaxIncludedIssues)
			skipped = append(skipped, SkippedIncludedIssue{IssueID: extra, Reason: reason})
			logIncludedWarning(logFn, extra, reason)
		}
		candidates = candidates[:MaxIncludedIssues]
	}

	seenCanonical := make(map[string]struct{}, len(candidates))
	normPrimaryID := strings.ToUpper(strings.TrimSpace(primaryID))
	for _, candID := range candidates {
		candIC, err := FetchLinearIssueContext(ctx, lin, candID)
		if err != nil {
			reason := fmt.Sprintf("fetch failed: %s", TruncateText(strings.TrimSpace(err.Error()), 160))
			skipped = append(skipped, SkippedIncludedIssue{IssueID: candID, Reason: reason})
			logIncludedWarning(logFn, candID, reason)
			continue
		}
		canonicalID := strings.ToUpper(cmp.Or(strings.TrimSpace(candIC.Issue.Identifier), candID))
		if isSameIssueIdentity(primary, normPrimaryID, candIC.Issue, canonicalID) {
			continue
		}
		if _, dup := seenCanonical[canonicalID]; dup {
			continue
		}
		if reason := validateIncludedCandidate(primary, candIC.Issue); reason != "" {
			skipped = append(skipped, SkippedIncludedIssue{IssueID: canonicalID, Reason: reason})
			logIncludedWarning(logFn, canonicalID, reason)
			continue
		}
		candIC.Issue.Identifier = canonicalID
		seenCanonical[canonicalID] = struct{}{}
		admitted = append(admitted, candIC)
	}
	return admitted, skipped
}

func isSameIssueIdentity(primary linear.Issue, normPrimaryID string, cand linear.Issue, canonicalCandID string) bool {
	if normPrimaryID != "" && canonicalCandID == normPrimaryID {
		return true
	}
	return strings.TrimSpace(primary.ID) != "" && strings.TrimSpace(primary.ID) == strings.TrimSpace(cand.ID)
}

func validateIncludedCandidate(primary, cand linear.Issue) string {
	if !sameIncludedScope(primary, cand) {
		return "outside primary issue project/team scope"
	}
	if cand.IsContainer() {
		return "container/Epic issue cannot be absorbed"
	}
	if linear.IsTerminalState(cand.State) {
		stateName := cmp.Or(strings.TrimSpace(cand.State.Name), strings.TrimSpace(cand.State.Type), "terminal")
		return fmt.Sprintf("already in terminal state %q", stateName)
	}
	return ""
}

func sameIncludedScope(primary, cand linear.Issue) bool {
	if hasProjectScope(primary.Project) {
		return sameProjectScope(primary.Project, cand.Project)
	}
	return sameTeamScope(primary.Team, cand.Team)
}

func hasProjectScope(p *linear.Project) bool {
	return p != nil && (strings.TrimSpace(p.ID) != "" || strings.TrimSpace(p.Name) != "")
}

func sameProjectScope(a, b *linear.Project) bool {
	if !hasProjectScope(a) || !hasProjectScope(b) {
		return false
	}
	aID, bID := strings.TrimSpace(a.ID), strings.TrimSpace(b.ID)
	if aID != "" && bID != "" {
		return aID == bID
	}
	aName, bName := strings.TrimSpace(a.Name), strings.TrimSpace(b.Name)
	return aName != "" && bName != "" && strings.EqualFold(aName, bName)
}

func sameTeamScope(a, b linear.Team) bool {
	aID, bID := strings.TrimSpace(a.ID), strings.TrimSpace(b.ID)
	if aID != "" && bID != "" {
		return aID == bID
	}
	aKey, bKey := strings.TrimSpace(a.Key), strings.TrimSpace(b.Key)
	return aKey != "" && bKey != "" && strings.EqualFold(aKey, bKey)
}

func extractPrimaryScope(primary linear.Issue) (projectScope, teamScope string) {
	if hasProjectScope(primary.Project) {
		projectScope = cmp.Or(strings.TrimSpace(primary.Project.ID), strings.TrimSpace(primary.Project.Name))
	}
	teamScope = cmp.Or(strings.TrimSpace(primary.Team.ID), strings.TrimSpace(primary.Team.Key))
	return projectScope, teamScope
}

func matchesIncludedScope(projectScope, teamScope string, cand linear.Issue) bool {
	projectScope = strings.TrimSpace(projectScope)
	if projectScope != "" {
		if !hasProjectScope(cand.Project) {
			return false
		}
		if id := strings.TrimSpace(cand.Project.ID); id != "" && id == projectScope {
			return true
		}
		if name := strings.TrimSpace(cand.Project.Name); name != "" && strings.EqualFold(name, projectScope) {
			return true
		}
		return false
	}
	teamScope = strings.TrimSpace(teamScope)
	if teamScope == "" {
		return false
	}
	if id := strings.TrimSpace(cand.Team.ID); id != "" && id == teamScope {
		return true
	}
	if key := strings.TrimSpace(cand.Team.Key); key != "" && strings.EqualFold(key, teamScope) {
		return true
	}
	return false
}

func logIncludedWarning(logFn func(string), issueID, reason string) {
	if logFn != nil {
		logFn(fmt.Sprintf("[linear] skipped included issue candidate %s: %s", issueID, reason))
	}
}

func includedIssueToRelated(ic linear.IssueContext) linear.RelatedIssue {
	return linear.RelatedIssue{
		ID:                   ic.Issue.ID,
		Identifier:           ic.Issue.Identifier,
		Title:                ic.Issue.Title,
		Description:          ic.Issue.Description,
		URL:                  ic.Issue.URL,
		State:                ic.Issue.State,
		Labels:               slices.Clone(ic.Issue.Labels),
		Comments:             slices.Clone(ic.Comments),
		Attachments:          slices.Clone(ic.Attachments),
		AttachmentsTruncated: ic.AttachmentsTruncated,
		Documents:            slices.Clone(ic.Documents),
		DocumentsTruncated:   ic.DocumentsTruncated,
		RelationKind:         includedIssueRelationKind,
	}
}

// FormatIncludedIssuesSummary renders the Markdown block injected into agent prompts
// under "## Included Issues — Mandatory Acceptance Criteria". Returns "" when no
// included issues were admitted.
func FormatIncludedIssuesSummary(admitted []linear.IssueContext, skipped []SkippedIncludedIssue) string {
	if len(admitted) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("The following bundled Linear issues were declared via `Closes`/`Fixes`/`Resolves` directives. Full details (description, comments, labels, and any attachments) are saved locally under `" + LinearContextDirPath + "/<ID>.md`:\n")
	for _, item := range admitted {
		rel := includedIssueToRelated(item)
		filename := LinearIssueContextFilename(rel)
		id := cmp.Or(strings.TrimSpace(item.Issue.Identifier), strings.TrimSpace(item.Issue.ID))
		title := strings.TrimSpace(item.Issue.Title)

		fmt.Fprintf(&b, "\n- **`%s`**", id)
		if title != "" {
			fmt.Fprintf(&b, " — %s", title)
		}
		meta := formatIncludedIssueMeta(item.Issue)
		if meta != "" {
			fmt.Fprintf(&b, " (%s)", meta)
		}
		if filename != "" {
			fmt.Fprintf(&b, " — `%s/%s`", LinearContextDirPath, filename)
		}
		if u := strings.TrimSpace(item.Issue.URL); u != "" {
			fmt.Fprintf(&b, " ([Linear](%s))", u)
		}
	}
	if skippedNote := formatSkippedIncludedIssuesList(skipped); skippedNote != "" {
		b.WriteString("\n\n")
		b.WriteString(skippedNote)
	}
	return b.String()
}

func formatIncludedIssueMeta(iss linear.Issue) string {
	var parts []string
	if st := strings.TrimSpace(iss.State.Name); st != "" {
		parts = append(parts, "`"+st+"`")
	}
	if len(iss.Labels) > 0 {
		names := make([]string, 0, len(iss.Labels))
		for _, l := range iss.Labels {
			if name := strings.TrimSpace(l.Name); name != "" {
				names = append(names, "`"+name+"`")
			}
		}
		if len(names) > 0 {
			parts = append(parts, "labels: "+strings.Join(names, ", "))
		}
	}
	return strings.Join(parts, "; ")
}

func formatSkippedIncludedIssuesList(skipped []SkippedIncludedIssue) string {
	if len(skipped) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Skipped `Closes`/`Fixes`/`Resolves` candidates (not included in mandatory scope):")
	for _, s := range skipped {
		fmt.Fprintf(&b, "\n- `%s`: %s", s.IssueID, s.Reason)
	}
	return b.String()
}

// FormatIncludedIssuesPRSection renders a concise per-item closing checklist for Code PR bodies
// when bundled included issues are present.
func FormatIncludedIssuesPRSection(state DevFlowState) string {
	if len(state.IncludedIssueIDs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("### Included Issues\n\n")
	for _, id := range state.IncludedIssueIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			fmt.Fprintf(&b, "- Closes %s\n", trimmed)
		}
	}
	return strings.TrimSpace(b.String())
}

// FormatIncludedIssuesReportLine renders a single completion-report bullet listing bundled
// included issues when present, or "" otherwise.
func FormatIncludedIssuesReportLine(state DevFlowState) string {
	if len(state.IncludedIssueIDs) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(state.IncludedIssueIDs))
	for _, id := range state.IncludedIssueIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			quoted = append(quoted, "`"+trimmed+"`")
		}
	}
	if len(quoted) == 0 {
		return ""
	}
	return fmt.Sprintf("- **Included Issues:** %s\n", strings.Join(quoted, ", "))
}

// MirrorIncludedIssuesOnIntake updates Linear for admitted bundled issues after intake succeeds.
// Issues in Backlog/Triage are transitioned to In Progress and recorded in state.IncludedIssuesStarted;
// issues in other non-terminal states receive a concise tracking comment without overwriting state.
// All side-ticket operations are best-effort and never fail intake.
func (rt Runtime) MirrorIncludedIssuesOnIntake(ctx hatchet.Context, state *DevFlowState, admitted []linear.IssueContext) {
	if state == nil || len(state.IncludedIssueIDs) == 0 {
		return
	}
	lin := rt.LinearFor(state.SkipLinear)
	if lin == nil {
		return
	}
	rt = rt.WithLinearFor(state.SkipLinear)

	byID := indexAdmittedIssues(admitted)
	primaryRef := formatPrimaryIssueRef(*state)
	for _, id := range state.IncludedIssueIDs {
		key := strings.ToUpper(strings.TrimSpace(id))
		if key == "" {
			continue
		}
		rt.mirrorSingleIncludedIssueOnIntake(ctx, lin, state, byID, key, primaryRef)
	}
}

func indexAdmittedIssues(admitted []linear.IssueContext) map[string]linear.Issue {
	byID := make(map[string]linear.Issue, len(admitted))
	for _, item := range admitted {
		key := strings.ToUpper(cmp.Or(strings.TrimSpace(item.Issue.Identifier), strings.TrimSpace(item.Issue.ID)))
		if key != "" {
			byID[key] = item.Issue
		}
	}
	return byID
}

func (rt Runtime) mirrorSingleIncludedIssueOnIntake(
	ctx hatchet.Context,
	lin LinearClient,
	state *DevFlowState,
	byID map[string]linear.Issue,
	key, primaryRef string,
) {
	iss, ok := byID[key]
	if !ok {
		fetched, err := lin.GetIssue(ctx, key)
		if err != nil {
			ctx.Log(fmt.Sprintf("[linear] warning: failed to fetch included issue %s for intake mirroring: %v", key, err))
			return
		}
		iss = fetched
	}
	if linear.IsBacklogOrTriageState(iss.State) {
		comment := fmt.Sprintf("Included in single-pass run for %s; moved to **In Progress** automatically.", primaryRef)
		if err := rt.MoveLinear(ctx, key, "In Progress", "Hatchery Intake", comment); err != nil {
			ctx.Log(fmt.Sprintf("[linear] warning: failed to move included issue %s to In Progress: %v", key, err))
			return
		}
		if !slices.Contains(state.IncludedIssuesStarted, key) {
			state.IncludedIssuesStarted = append(state.IncludedIssuesStarted, key)
		}
		state.Trace = append(state.Trace, fmt.Sprintf("linear:included:%s:In Progress", key))
		return
	}
	comment := fmt.Sprintf("Included in single-pass run for %s.", primaryRef)
	if err := rt.CommentLinear(ctx, key, "Hatchery Intake", comment); err != nil {
		ctx.Log(fmt.Sprintf("[linear] warning: failed to comment on included issue %s: %v", key, err))
		return
	}
	state.Trace = append(state.Trace, fmt.Sprintf("linear:included:%s:commented", key))
}

// ConcludeIncludedIssues re-verifies each admitted included issue in pure Go (zero VMs)
// and transitions it to targetState ("Done" for dev-flow, "Testing" for bug-flow).
// Plain Related links that were not admitted into state.IncludedIssueIDs are never touched.
// Individual failures are logged and surfaced in a follow-up note on the primary issue
// without failing an already-merged conclusion.
func (rt Runtime) ConcludeIncludedIssues(ctx hatchet.Context, state *DevFlowState, targetState, persona string) {
	if state == nil || len(state.IncludedIssueIDs) == 0 {
		return
	}
	lin := rt.LinearFor(state.SkipLinear)
	if lin == nil {
		return
	}
	rt = rt.WithLinearFor(state.SkipLinear)

	projectScope, teamScope := resolveConcludeIncludedScope(ctx, lin, *state)
	if projectScope == "" && teamScope == "" {
		msg := "Could not verify primary issue project/team scope; skipped auto-closing included issues."
		ctx.Log("[linear] warning: " + msg)
		_ = rt.CommentLinear(ctx, state.IssueID, persona, formatIncludedConcludeFailureNote(state.IncludedIssueIDs, msg))
		return
	}

	closeComment := formatIncludedIssueResolvedComment(*state)
	var failed []string
	for _, rawID := range state.IncludedIssueIDs {
		id := strings.ToUpper(strings.TrimSpace(rawID))
		if id == "" {
			continue
		}
		if reason, skipTerminal := concludeSingleIncludedIssue(ctx, rt, lin, id, projectScope, teamScope, targetState, persona, closeComment); reason != "" {
			failed = append(failed, fmt.Sprintf("`%s` (%s)", id, reason))
		} else if !skipTerminal {
			state.Trace = append(state.Trace, fmt.Sprintf("linear:included:%s:%s", id, targetState))
		}
	}

	if len(failed) > 0 {
		warn := fmt.Sprintf("Warning: some bundled included issues could not be automatically moved to **%s**:\n- %s", targetState, strings.Join(failed, "\n- "))
		if err := rt.CommentLinear(ctx, state.IssueID, persona, warn); err != nil {
			ctx.Log(fmt.Sprintf("[linear] warning: failed to post included-issue close-out warning on %s: %v", state.IssueID, err))
		}
	}
}

func resolveConcludeIncludedScope(ctx context.Context, lin LinearClient, state DevFlowState) (string, string) {
	proj := strings.TrimSpace(state.IncludedIssueProject)
	team := strings.TrimSpace(state.IncludedIssueTeam)
	if proj != "" || team != "" {
		return proj, team
	}
	primary, err := lin.GetIssue(ctx, state.IssueID)
	if err != nil {
		return "", ""
	}
	return extractPrimaryScope(primary)
}

func concludeSingleIncludedIssue(
	ctx hatchet.Context,
	rt Runtime,
	lin LinearClient,
	id, projectScope, teamScope, targetState, persona, closeComment string,
) (failReason string, skippedTerminal bool) {
	cand, err := lin.GetIssue(ctx, id)
	if err != nil {
		ctx.Log(fmt.Sprintf("[linear] warning: re-fetch included issue %s failed at conclude: %v", id, err))
		return fmt.Sprintf("re-fetch failed: %v", err), false
	}
	if cand.IsContainer() {
		ctx.Log(fmt.Sprintf("[linear] warning: skipping auto-close of %s: issue is now a container/Epic", id))
		return "now a container/Epic", false
	}
	if linear.IsTerminalState(cand.State) {
		ctx.Log(fmt.Sprintf("[linear] included issue %s is already in terminal state %q; skipping auto-close", id, cmp.Or(cand.State.Name, cand.State.Type)))
		return "", true
	}
	if !matchesIncludedScope(projectScope, teamScope, cand) {
		ctx.Log(fmt.Sprintf("[linear] warning: skipping auto-close of %s: moved outside primary project/team scope", id))
		return "moved outside primary project/team scope", false
	}
	if err := rt.MoveLinear(ctx, id, targetState, persona, closeComment); err != nil {
		ctx.Log(fmt.Sprintf("[linear] warning: failed to move included issue %s to %s: %v", id, targetState, err))
		return fmt.Sprintf("move to %s failed: %v", targetState, err), false
	}
	return "", false
}

// RollbackIncludedIssues returns ONLY the included issues that Hatchery itself moved from
// Backlog/Triage to In Progress at intake back to Backlog when the primary run is aborted
// or its PR is closed without merging. Issues that a human already moved away from In Progress
// are left untouched. Best-effort; never returns an error.
func (rt Runtime) RollbackIncludedIssues(ctx hatchet.Context, state *DevFlowState, reason string) {
	if state == nil || len(state.IncludedIssuesStarted) == 0 {
		return
	}
	lin := rt.LinearFor(state.SkipLinear)
	if lin == nil {
		return
	}
	rt = rt.WithLinearFor(state.SkipLinear)

	comment := formatIncludedRollbackComment(*state, reason)
	for _, rawID := range state.IncludedIssuesStarted {
		id := strings.ToUpper(strings.TrimSpace(rawID))
		if id == "" {
			continue
		}
		cand, err := lin.GetIssue(ctx, id)
		if err != nil {
			ctx.Log(fmt.Sprintf("[linear] warning: failed to re-fetch included issue %s before rollback: %v", id, err))
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(cand.State.Name), "In Progress") {
			ctx.Log(fmt.Sprintf("[linear] skipping rollback for included issue %s: current state is %q (not In Progress)", id, cand.State.Name))
			continue
		}
		if err := rt.MoveLinear(ctx, id, "Backlog", "Hatchery", comment); err != nil {
			ctx.Log(fmt.Sprintf("[linear] warning: failed to roll back included issue %s to Backlog: %v", id, err))
			continue
		}
		state.Trace = append(state.Trace, fmt.Sprintf("linear:included:%s:rollback:Backlog", id))
	}
}

func formatPrimaryIssueRef(state DevFlowState) string {
	id := strings.TrimSpace(state.IssueID)
	title := strings.TrimSpace(state.Title)
	var ref string
	if u := strings.TrimSpace(state.IssueURL); u != "" {
		ref = fmt.Sprintf("[%s](%s)", id, u)
	} else {
		ref = "`" + id + "`"
	}
	if title != "" {
		return fmt.Sprintf("%s (%s)", ref, title)
	}
	return ref
}

func formatIncludedIssueResolvedComment(state DevFlowState) string {
	id := strings.TrimSpace(state.IssueID)
	var primaryRef string
	if u := strings.TrimSpace(state.IssueURL); u != "" {
		primaryRef = fmt.Sprintf("[%s](%s)", id, u)
	} else {
		primaryRef = "`" + id + "`"
	}
	prURL := strings.TrimSpace(state.PRURL)
	switch {
	case state.PRNumber > 0 && prURL != "":
		return fmt.Sprintf("Resolved by %s ([PR #%d](%s)).", primaryRef, state.PRNumber, prURL)
	case state.PRNumber > 0:
		return fmt.Sprintf("Resolved by %s (PR #%d).", primaryRef, state.PRNumber)
	case prURL != "":
		return fmt.Sprintf("Resolved by %s (%s).", primaryRef, prURL)
	default:
		return fmt.Sprintf("Resolved by %s.", primaryRef)
	}
}

func formatIncludedRollbackComment(state DevFlowState, reason string) string {
	id := strings.TrimSpace(state.IssueID)
	trimmedReason := strings.TrimSpace(reason)
	if trimmedReason != "" {
		return fmt.Sprintf("Primary bundled run `%s` was aborted/canceled (%s); returned to **Backlog**.", id, trimmedReason)
	}
	return fmt.Sprintf("Primary bundled run `%s` was aborted/canceled; returned to **Backlog**.", id)
}

func formatIncludedConcludeFailureNote(ids []string, reason string) string {
	quoted := make([]string, 0, len(ids))
	for _, id := range ids {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			quoted = append(quoted, "`"+trimmed+"`")
		}
	}
	return fmt.Sprintf("Warning: %s Affected included issues: %s.", reason, strings.Join(quoted, ", "))
}
