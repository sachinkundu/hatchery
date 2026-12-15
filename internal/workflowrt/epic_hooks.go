package workflowrt

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/linear"
)

type EpicRootResolverClient interface {
	ResolveEpicRoot(ctx context.Context, issueIDOrIdentifier string) (*linear.Issue, error)
}

func ResolveEpicProjectConfig(
	rt Runtime,
	explicitProject string,
	rootIssue linear.Issue,
	repo string,
) (string, linear.ProjectConfig, bool) {
	if trimmed := strings.TrimSpace(explicitProject); trimmed != "" {
		if canonical, cfg, ok := LookupExploratoryProject(rt.Projects, slices.Sorted(maps.Keys(rt.Projects)), trimmed); ok {
			return canonical, cfg, true
		}
	}
	if rootIssue.Project != nil && strings.TrimSpace(rootIssue.Project.Name) != "" {
		rawProj := strings.TrimSpace(rootIssue.Project.Name)
		if canonical, cfg, ok := LookupExploratoryProject(rt.Projects, slices.Sorted(maps.Keys(rt.Projects)), rawProj); ok {
			return canonical, cfg, true
		}
		if name, cfg, ok := rt.LookupProjectForRepo(repo); ok {
			return name, cfg, true
		}
		return rawProj, linear.ProjectConfig{}, false
	}
	if name, cfg, ok := rt.LookupProjectForRepo(repo); ok {
		return name, cfg, true
	}
	return strings.TrimSpace(explicitProject), linear.ProjectConfig{}, false
}

func IsActiveEpicRoot(issue linear.Issue) bool {
	return strings.EqualFold(strings.TrimSpace(issue.State.Name), "In Progress")
}

// MaybeTriggerEpicReconcileAfterDone fires best-effort epic-reconcile runs for any active
// governing Container (Epic or Feature) or outbound blocked Epic child when an issue finishes.
func MaybeTriggerEpicReconcileAfterDone(
	ctx hatchet.Context,
	rt Runtime,
	issueID, repo, trigger string,
) {
	cleanID := strings.TrimSpace(issueID)
	if cleanID == "" || rt.Linear == nil || rt.TriggerEpicReconcile == nil {
		return
	}
	resolver, ok := rt.Linear.(EpicRootResolverClient)
	if !ok {
		return
	}

	targets := collectCompletedIssueEpicTargets(ctx, rt, resolver, cleanID, repo, trigger)
	for _, key := range slices.Sorted(maps.Keys(targets)) {
		payload := targets[key]
		runID, err := rt.TriggerEpicReconcile(ctx, payload)
		if err != nil {
			SafeLog(ctx, fmt.Sprintf("[epic] trigger epic-reconcile for %s (%s) failed (non-fatal): %v", payload.EpicID, payload.Trigger, err))
			continue
		}
		SafeLog(ctx, fmt.Sprintf("[epic] triggered epic-reconcile for %s (trigger=%s, run=%s)", payload.EpicID, payload.Trigger, runID))
	}
}

func collectCompletedIssueEpicTargets(
	ctx hatchet.Context,
	rt Runtime,
	resolver EpicRootResolverClient,
	issueID, repo, trigger string,
) map[string]linear.EpicReconcilePayload {
	targets := make(map[string]linear.EpicReconcilePayload)
	recordRoot := func(root linear.Issue, blockedID string) {
		if !IsActiveEpicRoot(root) {
			return
		}
		rootID := cmp.Or(strings.TrimSpace(root.Identifier), strings.TrimSpace(root.ID))
		if rootID == "" {
			return
		}
		key := strings.ToUpper(rootID)
		existing, exists := targets[key]
		if !exists {
			projectName, _, _ := ResolveEpicProjectConfig(rt, "", root, repo)
			existing = linear.EpicReconcilePayload{
				EpicID:  rootID,
				Trigger: trigger,
				Project: projectName,
				Repo:    strings.TrimSpace(repo),
			}
		}
		if trimmedBlocked := strings.TrimSpace(blockedID); trimmedBlocked != "" {
			if !slices.ContainsFunc(existing.BlockedIDs, func(s string) bool { return strings.EqualFold(s, trimmedBlocked) }) {
				existing.BlockedIDs = append(existing.BlockedIDs, trimmedBlocked)
			}
		}
		targets[key] = existing
	}

	if ownRoot, err := resolver.ResolveEpicRoot(ctx, issueID); err != nil {
		SafeLog(ctx, fmt.Sprintf("[epic] resolve governing epic root for %s failed (non-fatal): %v", issueID, err))
	} else if ownRoot != nil {
		recordRoot(*ownRoot, "")
	}

	iss, err := rt.Linear.GetIssue(ctx, issueID)
	if err != nil {
		SafeLog(ctx, fmt.Sprintf("[epic] inspect outbound blocks for %s failed (non-fatal): %v", issueID, err))
		return targets
	}
	for _, blocked := range iss.Blocks {
		targetID := cmp.Or(strings.TrimSpace(blocked.Identifier), strings.TrimSpace(blocked.ID))
		if targetID == "" {
			continue
		}
		recordBlockedTargetEpicRoot(ctx, rt, resolver, targetID, recordRoot)
	}
	return targets
}

func recordBlockedTargetEpicRoot(
	ctx hatchet.Context,
	rt Runtime,
	resolver EpicRootResolverClient,
	targetID string,
	recordRoot func(root linear.Issue, blockedID string),
) {
	targetRoot, err := resolver.ResolveEpicRoot(ctx, targetID)
	if err != nil {
		SafeLog(ctx, fmt.Sprintf("[epic] resolve epic root for blocked issue %s failed (non-fatal): %v", targetID, err))
		return
	}
	if targetRoot != nil {
		recordRoot(*targetRoot, targetID)
		return
	}
	targetIssue, getErr := rt.Linear.GetIssue(ctx, targetID)
	if getErr == nil && targetIssue.IsContainer() {
		recordRoot(targetIssue, targetID)
	}
}

// MaybeTriggerEpicBugVerification fires an immediate SkipExplore:true exploratory-flow verification
// pass when bug-flow concludes an issue belonging to an active In Progress Epic Container.
func MaybeTriggerEpicBugVerification(
	ctx hatchet.Context,
	rt Runtime,
	issueID, repo string,
) {
	cleanID := strings.TrimSpace(issueID)
	if cleanID == "" || rt.Linear == nil || rt.TriggerExploratoryFlow == nil {
		return
	}
	resolver, ok := rt.Linear.(EpicRootResolverClient)
	if !ok {
		return
	}
	root, err := resolver.ResolveEpicRoot(ctx, cleanID)
	if err != nil {
		SafeLog(ctx, fmt.Sprintf("[epic] resolve epic root for bug %s failed (non-fatal): %v", cleanID, err))
		return
	}
	if root == nil || !IsActiveEpicRoot(*root) {
		return
	}
	projectName, _, _ := ResolveEpicProjectConfig(rt, "", *root, repo)
	if strings.TrimSpace(projectName) == "" {
		SafeLog(ctx, fmt.Sprintf("[epic] skip immediate bug verification for %s: project not found for repo %q", cleanID, repo))
		return
	}
	runID, err := rt.TriggerExploratoryFlow(ctx, ExploratoryFlowInput{
		Projects:    []string{projectName},
		SkipExplore: true,
	})
	if err != nil {
		SafeLog(ctx, fmt.Sprintf("[epic] trigger exploratory-flow verification for %s (%s) failed (non-fatal): %v", cleanID, projectName, err))
		return
	}
	rootID := cmp.Or(strings.TrimSpace(root.Identifier), strings.TrimSpace(root.ID))
	SafeLog(ctx, fmt.Sprintf("[epic] triggered exploratory-flow verification for Epic bug %s (epic=%s, project=%s, run=%s)", cleanID, rootID, projectName, runID))
}
