package devflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
	"hatchery/internal/workflowrt"
)

const (
	maxMergeConflictRetries     = 2
	conflictFilesBeginMarker    = "CONFLICT_FILES_BEGIN"
	conflictFilesEndMarker      = "CONFLICT_FILES_END"
	mergeStatusClean            = "clean"
	mergeStatusConflict         = "conflict"
	postMergeDemoReplayedMarker = "DEMO_REPLAYED="
	postMergeDemoSkippedMarker  = "DEMO_SKIPPED="
)

var terminalNonConflictMergeNeedles = []string{
	"http 401",
	"http 403",
	"http 404",
	"http 500",
	"http 502",
	"http 503",
	"http 504",
	"unauthorized",
	"forbidden",
	"not found",
}

var mergeConflictErrorNeedles = []string{
	"http 405",
	"status 405",
	"405 method not allowed",
	"http 409",
	"status 409",
	"409 conflict",
	"conflict",
	"not mergeable",
	"unmergeable",
	"please try again",
	"base branch was modified",
	"head branch was modified",
	"out of date",
	"out-of-date",
}

func isMergeConflictOrOutOfDateError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(err.Error()))
	if lower == "" || isTerminalNonConflictMergeError(lower) {
		return false
	}
	for _, needle := range mergeConflictErrorNeedles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isTerminalNonConflictMergeError(lower string) bool {
	for _, needle := range terminalNonConflictMergeNeedles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

type mergeSyncOutcome struct {
	status        string
	beforeSHA     string
	headSHA       string
	conflictFiles []string
}

func (o mergeSyncOutcome) alreadyUpToDate() bool {
	return o.status != mergeStatusConflict && o.beforeSHA != "" && o.headSHA != "" && o.beforeSHA == o.headSHA
}

func parseMergeSyncOutcome(stdout string) mergeSyncOutcome {
	out := mergeSyncOutcome{status: mergeStatusClean}
	inConflicts := false
	for rawLine := range strings.SplitSeq(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		switch {
		case line == conflictFilesBeginMarker:
			inConflicts = true
		case line == conflictFilesEndMarker:
			inConflicts = false
		case inConflicts:
			if line != "" && !slices.Contains(out.conflictFiles, line) {
				out.conflictFiles = append(out.conflictFiles, line)
			}
		default:
			applyMergeSyncMarkerLine(&out, line)
		}
	}
	if len(out.conflictFiles) > 0 {
		out.status = mergeStatusConflict
	}
	return out
}

func applyMergeSyncMarkerLine(out *mergeSyncOutcome, line string) {
	if status, ok := strings.CutPrefix(line, "MERGE_STATUS="); ok && strings.TrimSpace(status) != "" {
		out.status = strings.ToLower(strings.TrimSpace(status))
		return
	}
	if before, ok := strings.CutPrefix(line, "BEFORE_SHA="); ok && strings.TrimSpace(before) != "" {
		out.beforeSHA = strings.TrimSpace(before)
		return
	}
	if head, ok := strings.CutPrefix(line, "HEAD_SHA="); ok && strings.TrimSpace(head) != "" {
		out.headSHA = strings.TrimSpace(head)
	}
}

func gitIdentityEnsureLines(authorName, authorEmail string) []string {
	var lines []string
	if name := strings.TrimSpace(authorName); name != "" {
		lines = append(lines, fmt.Sprintf("git config user.name %s", workflowrt.ShellQuote(name)))
	} else {
		lines = append(lines, `if [ -z "$(git config user.name 2>/dev/null || true)" ]; then git config user.name 'Hatchery'; fi`)
	}
	if email := strings.TrimSpace(authorEmail); email != "" {
		lines = append(lines, fmt.Sprintf("git config user.email %s", workflowrt.ShellQuote(email)))
	} else {
		lines = append(lines, `if [ -z "$(git config user.email 2>/dev/null || true)" ]; then git config user.email 'hatchery@noreply.local'; fi`)
	}
	return lines
}

func buildMergeBaseIntoBranchCommand(baseBranch, branch, authorName, authorEmail string) string {
	qBase := workflowrt.ShellQuote(baseBranch)
	qBranch := workflowrt.ShellQuote(branch)
	qOriginBase := workflowrt.ShellQuote("origin/" + baseBranch)
	qOriginBranch := workflowrt.ShellQuote("origin/" + branch)

	lines := []string{
		"set -eu",
		workflowrt.ExcludeHatcheryDirLine(),
	}
	lines = append(lines, gitIdentityEnsureLines(authorName, authorEmail)...)
	lines = append(lines,
		"git merge --abort >/dev/null 2>&1 || true",
		fmt.Sprintf("git fetch origin %s %s", qBase, qBranch),
		fmt.Sprintf("git checkout -B %s %s", qBranch, qOriginBranch),
		`before_sha="$(git rev-parse HEAD)"`,
		"set +e",
		fmt.Sprintf("git merge --no-edit %s", qOriginBase),
		"merge_rc=$?",
		"set -e",
		`if [ "$merge_rc" -eq 0 ]; then`,
		`  after_sha="$(git rev-parse HEAD)"`,
		`  printf 'MERGE_STATUS=clean\nBEFORE_SHA=%s\nHEAD_SHA=%s\n' "$before_sha" "$after_sha"`,
		`  exit 0`,
		`fi`,
		`unmerged="$(git diff --name-only --diff-filter=U || true)"`,
		`if [ -n "$unmerged" ]; then`,
		`  printf 'MERGE_STATUS=conflict\nCONFLICT_FILES_BEGIN\n%s\nCONFLICT_FILES_END\n' "$unmerged"`,
		`  exit 0`,
		`fi`,
		`echo "git merge exited with status $merge_rc without unmerged conflict paths" >&2`,
		`exit "$merge_rc"`,
	)
	return strings.Join(lines, "\n")
}

func finalizeMergedBranchCommitLines(baseBranch, branch, issueID string, guardPaths []string) []string {
	msg := fmt.Sprintf("chore(%s): merge %s into %s", issueID, baseBranch, branch)
	qBranch := workflowrt.ShellQuote(branch)
	qMsg := workflowrt.ShellQuote(msg)
	qOriginBase := workflowrt.ShellQuote("origin/" + baseBranch)
	lines := []string{
		"set -eu",
		workflowrt.ExcludeHatcheryDirLine(),
		`unmerged="$(git diff --name-only --diff-filter=U || true)"`,
		`if [ -n "$unmerged" ]; then echo "unresolved merge conflict paths remain:" >&2; printf '%s\n' "$unmerged" >&2; exit 1; fi`,
	}
	lines = append(lines, conflictMarkerGuardLines(guardPaths)...)
	lines = append(lines,
		fmt.Sprintf(`if [ "$(git symbolic-ref --short HEAD 2>/dev/null || true)" != %s ]; then git checkout %s; fi`, qBranch, qBranch),
		`git rm -rf --cached --ignore-unmatch .hatchery >/dev/null 2>&1 || true`,
		`if [ -f .git/MERGE_HEAD ]; then`,
		`  git add -A`,
		`  git rm -rf --cached --ignore-unmatch .hatchery >/dev/null 2>&1 || true`,
		fmt.Sprintf(`  git commit --no-edit || git commit -m %s`, qMsg),
		`elif [ -n "$(git status --porcelain)" ]; then`,
		`  git add -A`,
		`  git rm -rf --cached --ignore-unmatch .hatchery >/dev/null 2>&1 || true`,
		fmt.Sprintf(`  git commit -m %s`, qMsg),
		`fi`,
		fmt.Sprintf(`if ! git merge-base --is-ancestor %s HEAD; then echo "HEAD does not include %s as merge parent" >&2; exit 1; fi`, qOriginBase, "origin/"+baseBranch),
	)
	return lines
}

func conflictMarkerGuardLines(paths []string) []string {
	var lines []string
	for _, p := range paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		qp := workflowrt.ShellQuote(trimmed)
		lines = append(lines,
			fmt.Sprintf(`if [ -f %s ] && grep -nE '^(<<<<<<< |>>>>>>> )' %s >/dev/null 2>&1; then echo "unresolved git conflict markers remain in %s" >&2; exit 1; fi`, qp, qp, trimmed),
		)
	}
	return lines
}

func buildPushMergedArtifactBranchCommand(baseBranch, branch, issueID string, allowedPaths []string) string {
	lines := finalizeMergedBranchCommitLines(baseBranch, branch, issueID, allowedPaths)

	quotedAllowed := make([]string, 0, len(allowedPaths))
	for _, p := range allowedPaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			quotedAllowed = append(quotedAllowed, workflowrt.ShellQuote(trimmed))
		}
	}
	qOriginBase := workflowrt.ShellQuote("origin/" + baseBranch)
	if len(quotedAllowed) > 0 {
		pattern := strings.Join(quotedAllowed, "|")
		lines = append(lines,
			fmt.Sprintf(`changed_paths="$(git diff --name-only %s HEAD || true)"`, qOriginBase),
			`while IFS= read -r f; do`,
			`  [ -z "$f" ] && continue`,
			`  case "$f" in`,
			fmt.Sprintf(`    %s) ;;`, pattern),
			fmt.Sprintf(`    *) echo "disallowed path modified relative to origin/%s on artifact PR: $f" >&2; exit 1 ;;`, baseBranch),
			`  esac`,
			`done <<HATCHERY_CHANGED_EOF`,
			`$changed_paths`,
			`HATCHERY_CHANGED_EOF`,
		)
	}
	lines = append(lines,
		fmt.Sprintf("git push origin %s", workflowrt.ShellQuote("HEAD:refs/heads/"+branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	)
	return strings.Join(lines, "\n")
}

func buildPushMergedCodeBranchCommand(baseBranch, branch, issueID string, conflictFiles []string) string {
	lines := finalizeMergedBranchCommitLines(baseBranch, branch, issueID, conflictFiles)
	lines = append(lines,
		fmt.Sprintf("git push origin %s", workflowrt.ShellQuote("HEAD:refs/heads/"+branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	)
	return strings.Join(lines, "\n")
}

func buildPostMergeDemoReplayCommand() string {
	return strings.Join([]string{
		"set -eu",
		fmt.Sprintf(`if [ ! -s %s ]; then printf '%strue\n'; exit 0; fi`, workflowrt.ShellQuote(demoScriptPath), postMergeDemoSkippedMarker),
		buildDemoReplayCommand(),
		fmt.Sprintf(`printf '%strue\n'`, postMergeDemoReplayedMarker),
	}, "\n")
}

func buildConflictResolutionPrompt(
	state workflowrt.DevFlowState,
	branch, prLabel string,
	conflictFiles, allowedPaths []string,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Post-Approval Merge Conflict Resolution (%s — %s PR)\n\n", state.IssueID, prLabel)
	fmt.Fprintf(&b, "- **Issue:** `%s` — %s\n", state.IssueID, state.Title)
	fmt.Fprintf(&b, "- **Repository:** `%s`\n", state.Repo)
	fmt.Fprintf(&b, "- **PR Branch:** `%s` merging `origin/%s`\n", branch, state.BaseBranch)
	if state.ChangeID != "" {
		fmt.Fprintf(&b, "- **OpenSpec Change:** `%s` (`%s`)\n", state.ChangeID, state.ChangeDir)
	}
	if len(conflictFiles) > 0 {
		b.WriteString("\n## Unmerged Conflict Files\n\n")
		for _, f := range conflictFiles {
			fmt.Fprintf(&b, "- `%s`\n", f)
		}
	}
	b.WriteString("\n## Required Instructions\n\n")
	fmt.Fprintf(&b, "1. An in-progress `git merge origin/%s` on `%s` hit merge conflicts after a sibling slice landed on `%s`.\n", state.BaseBranch, branch, state.BaseBranch)
	fmt.Fprintf(&b, "2. Inspect both sides of every conflict and **integrate BOTH `origin/%s`'s landed sibling changes AND this slice's (`%s`) changes** without dropping either slice's functionality, exports, tests, or OpenSpec artifacts.\n", state.BaseBranch, state.IssueID)
	b.WriteString("3. Resolve all Git conflict markers (`<<<<<<<`, `=======`, `>>>>>>>`).\n")
	if len(allowedPaths) > 0 {
		fmt.Fprintf(&b, "4. **Strict Artifact PR Scope:** relative to `origin/%s`, ONLY the following paths may differ: `%s`. Do NOT modify any other tracked repository files.\n",
			state.BaseBranch, strings.Join(allowedPaths, "`, `"))
	} else if verifyCmd := strings.TrimSpace(state.VerifyCommand); verifyCmd != "" {
		fmt.Fprintf(&b, "4. Run the project verification command (`%s`) locally and fix any compile, lint, or test interactions between `origin/%s` and this slice.\n",
			verifyCmd, state.BaseBranch)
	}
	b.WriteString("5. Stage all resolved files (`git add`) and complete the merge commit (`git commit --no-edit`). Never run `git rebase`, never reset past the PR branch commits, and do NOT run `git push` (the outer harness verifies and pushes).\n")
	return b.String()
}

func mergeApprovedArtifactPRWithAutoRebase(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	cfg artifactStageConfig,
	prNumber int,
) error {
	err := provider.MergePR(ctx, state.Repo, prNumber)
	if err == nil {
		return nil
	}
	planRT := rt.WithLinearFor(in.SkipLinear || state.SkipLinear)
	if !isMergeConflictOrOutOfDateError(err) {
		escalateMergeFailureToNeedsHuman(ctx, planRT, state, cfg.label, prNumber, cfg.branch, err)
		return err
	}

	in = in.WithDefaults()
	state.EnsureOpenSpecDefaults()
	planRT = planRT.WithProjectImage(state.PlanningRootfsImage())

	for attempt := 1; attempt <= maxMergeConflictRetries; attempt++ {
		ctx.Log(fmt.Sprintf("[auto-rebase:%s] %s PR #%d requires base integration (attempt %d/%d): %v",
			cfg.kind, cfg.label, prNumber, attempt, maxMergeConflictRetries, err))
		if stepErr := reconcileAndPushArtifactBranch(ctx, planRT, in, state, cfg, attempt); stepErr != nil {
			escalateMergeFailureToNeedsHuman(ctx, planRT, state, cfg.label, prNumber, cfg.branch, stepErr)
			return stepErr
		}
		state.Trace = append(state.Trace, fmt.Sprintf("%s-pr:auto-rebase:%d", cfg.kind, attempt))
		err = provider.MergePR(ctx, state.Repo, prNumber)
		if err == nil {
			return nil
		}
		if !isMergeConflictOrOutOfDateError(err) {
			escalateMergeFailureToNeedsHuman(ctx, planRT, state, cfg.label, prNumber, cfg.branch, err)
			return err
		}
	}

	finalErr := fmt.Errorf("merge %s PR #%d after %d auto-rebase attempt(s): %w", cfg.label, prNumber, maxMergeConflictRetries, err)
	escalateMergeFailureToNeedsHuman(ctx, planRT, state, cfg.label, prNumber, cfg.branch, finalErr)
	return finalErr
}

func reconcileAndPushArtifactBranch(
	ctx hatchet.DurableContext,
	planRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	cfg artifactStageConfig,
	attempt int,
) error {
	if planRT.Sandbox == nil {
		return fmt.Errorf("%s auto-rebase: sandbox runner is not configured", cfg.kind)
	}
	syncStage := "merge-sync-" + cfg.kind
	syncRes, err := planRT.Sandbox.RunStep(ctx, syncStage, attempt, microvm.Request{
		Command:     buildMergeBaseIntoBranchCommand(state.BaseBranch, cfg.branch, in.GitAuthorName, in.GitAuthorEmail),
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.PlanningRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if syncRes.ID != "" {
		state.WorkspaceJobID = syncRes.ID
	}
	if err != nil {
		return fmt.Errorf("%s auto-rebase sync %s into %s: %w", cfg.kind, state.BaseBranch, cfg.branch, err)
	}
	stdout, _ := workflowrt.ReadFullStepLogs(ctx, planRT.Sandbox, syncRes)
	outcome := parseMergeSyncOutcome(stdout)
	if outcome.alreadyUpToDate() {
		return nil
	}

	if outcome.status == mergeStatusConflict {
		res, resolveErr := runConflictResolutionAgent(
			ctx, planRT, in, state, cfg.branch, cfg.label, "Plan Review",
			state.WorkspaceJobID, state.PlanningRootfsImage(),
			outcome.conflictFiles, cfg.allowedPaths, attempt,
		)
		if res.ID != "" {
			state.WorkspaceJobID = res.ID
		}
		if resolveErr != nil {
			return fmt.Errorf("%s auto-rebase resolve conflicts: %w", cfg.kind, resolveErr)
		}
	}

	pushStage := "push-merge-" + cfg.kind
	pushRes, err := planRT.Sandbox.RunStep(ctx, pushStage, attempt, microvm.Request{
		Command:     buildPushMergedArtifactBranchCommand(state.BaseBranch, cfg.branch, state.IssueID, cfg.allowedPaths),
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.PlanningRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if pushRes.ID != "" {
		state.WorkspaceJobID = pushRes.ID
	}
	if err != nil {
		return fmt.Errorf("%s auto-rebase push %s: %w", cfg.kind, cfg.branch, err)
	}
	if sha := workflowrt.ParseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	return nil
}

func mergeApprovedCodePRWithAutoRebase(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
) error {
	err := provider.MergePR(ctx, state.Repo, state.PRNumber)
	if err == nil {
		return nil
	}
	linRT := rt.WithLinearFor(in.SkipLinear || state.SkipLinear)
	if !isMergeConflictOrOutOfDateError(err) {
		escalateMergeFailureToNeedsHuman(ctx, linRT, state, "Code", state.PRNumber, state.Branch, err)
		return err
	}

	in = in.WithDefaults()
	state.EnsureOpenSpecDefaults()
	codeRT, rtErr := rt.WithCodeRunner(*state)
	if rtErr != nil {
		escalateMergeFailureToNeedsHuman(ctx, linRT, state, "Code", state.PRNumber, state.Branch, rtErr)
		return rtErr
	}

	for attempt := 1; attempt <= maxMergeConflictRetries; attempt++ {
		ctx.Log(fmt.Sprintf("[auto-rebase:pr] Code PR #%d requires base integration (attempt %d/%d): %v",
			state.PRNumber, attempt, maxMergeConflictRetries, err))
		if stepErr := reconcileVerifyAndPushCodeBranch(ctx, codeRT, in, provider, state, attempt); stepErr != nil {
			escalateMergeFailureToNeedsHuman(ctx, codeRT, state, "Code", state.PRNumber, state.Branch, stepErr)
			return stepErr
		}
		codeRT = codeRT.WithProjectImage(state.EffectiveRootfsImage())
		state.Trace = append(state.Trace, fmt.Sprintf("pr:auto-rebase:%d", attempt))
		err = provider.MergePR(ctx, state.Repo, state.PRNumber)
		if err == nil {
			return nil
		}
		if !isMergeConflictOrOutOfDateError(err) {
			escalateMergeFailureToNeedsHuman(ctx, codeRT, state, "Code", state.PRNumber, state.Branch, err)
			return err
		}
	}

	finalErr := fmt.Errorf("merge PR #%d after %d auto-rebase attempt(s): %w", state.PRNumber, maxMergeConflictRetries, err)
	escalateMergeFailureToNeedsHuman(ctx, codeRT, state, "Code", state.PRNumber, state.Branch, finalErr)
	return finalErr
}

func reconcileVerifyAndPushCodeBranch(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	attempt int,
) error {
	syncRes, err := codeRT.Sandbox.RunStep(ctx, "merge-sync-pr", attempt, microvm.Request{
		Command:     buildMergeBaseIntoBranchCommand(state.BaseBranch, state.Branch, in.GitAuthorName, in.GitAuthorEmail),
		ResumeFrom:  state.CodeWorkspaceID(),
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	state.RecordCodeWorkspaceResult(syncRes)
	if err != nil {
		return fmt.Errorf("auto-rebase sync %s into %s: %w", state.BaseBranch, state.Branch, err)
	}
	stdout, _ := workflowrt.ReadFullStepLogs(ctx, codeRT.Sandbox, syncRes)
	outcome := parseMergeSyncOutcome(stdout)
	if outcome.alreadyUpToDate() {
		return nil
	}

	if outcome.status == mergeStatusConflict {
		res, resolveErr := runConflictResolutionAgent(
			ctx, codeRT, in, state, state.Branch, "Code", "PR Review",
			state.CodeWorkspaceID(), state.EffectiveRootfsImage(),
			outcome.conflictFiles, nil, attempt,
		)
		state.RecordCodeWorkspaceResult(res)
		if resolveErr != nil {
			return fmt.Errorf("auto-rebase resolve conflicts: %w", resolveErr)
		}
	}

	pushRes, err := codeRT.Sandbox.RunStep(ctx, "push-merge-pr", attempt, microvm.Request{
		Command:     buildPushMergedCodeBranchCommand(state.BaseBranch, state.Branch, state.IssueID, outcome.conflictFiles),
		ResumeFrom:  state.CodeWorkspaceID(),
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	state.RecordCodeWorkspaceResult(pushRes)
	if err != nil {
		return fmt.Errorf("auto-rebase push %s: %w", state.Branch, err)
	}
	if sha := workflowrt.ParseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if err := workflowrt.RefreshProjectRootfsImage(ctx, codeRT, state); err != nil {
		return fmt.Errorf("auto-rebase: %w", err)
	}
	codeRT = codeRT.WithProjectImage(state.EffectiveRootfsImage())
	return reverifyCodeBranchAfterRebase(ctx, codeRT, in, provider, state, attempt)
}

func reverifyCodeBranchAfterRebase(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	attempt int,
) error {
	demoReplayed := false
	if strings.TrimSpace(state.ChangeID) != "" {
		demoCycle := max(state.ImplCycles, 1) + attempt
		demoRes, demoErr := codeRT.Sandbox.RunStep(ctx, "demo-run", demoCycle, microvm.Request{
			Command:    buildPostMergeDemoReplayCommand(),
			ResumeFrom: state.CodeWorkspaceID(),
			Image:      state.EffectiveRootfsImage(),
		})
		state.RecordCodeWorkspaceResult(demoRes)
		if demoErr != nil {
			state.Trace = append(state.Trace, fmt.Sprintf("demo-run:rebase-%d:fail", attempt))
			return fmt.Errorf("post-rebase clean-slate demo-run failed: %w", demoErr)
		}
		demoStdout, _ := workflowrt.ReadFullStepLogs(ctx, codeRT.Sandbox, demoRes)
		demoSkipped := workflowrt.ParseBoolMarker(demoStdout, postMergeDemoSkippedMarker)
		demoReplayed = workflowrt.ParseBoolMarker(demoStdout, postMergeDemoReplayedMarker)
		if !demoSkipped {
			state.Trace = append(state.Trace, fmt.Sprintf("demo-run:rebase-%d:pass", attempt))
		}
	}

	ciIn := in
	ciIn.WaitForHuman = false
	preCISHA := state.HeadSHA
	if err := ensureCIGreen(ctx, codeRT, ciIn, provider, state, "PR Review"); err != nil {
		return fmt.Errorf("post-rebase CI verification failed: %w", err)
	}
	if strings.TrimSpace(state.ChangeID) != "" && state.HeadSHA != "" && state.HeadSHA != preCISHA {
		refreshDemoAfterCIFix(ctx, codeRT, state)
	}
	if demoReplayed {
		if _, err := publishDemoToPR(ctx, codeRT, provider, state); err != nil {
			return fmt.Errorf("post-rebase refresh PR #%d demo: %w", state.PRNumber, err)
		}
	}
	return nil
}

func runConflictResolutionAgent(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	branch, prLabel, restoreState, resumeFrom, image string,
	conflictFiles, allowedPaths []string,
	attempt int,
) (microvm.Result, error) {
	promptText := buildConflictResolutionPrompt(*state, branch, prLabel, conflictFiles, allowedPaths)
	res, _, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, in, state, workflowrt.AgyStepSpec{
		Stage:        "resolve-conflict",
		Cycle:        attempt,
		Model:        in.Models.Implementer,
		Mode:         workflowrt.AgyModeAuto,
		Prompt:       promptText,
		ResumeFrom:   resumeFrom,
		Image:        image,
		RestoreState: restoreState,
	})
	if err != nil {
		return res, err
	}
	state.Trace = append(state.Trace, fmt.Sprintf("resolve-conflict:%d", attempt))
	return res, nil
}

func escalateMergeFailureToNeedsHuman(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	state *workflowrt.DevFlowState,
	prLabel string,
	prNumber int,
	branch string,
	cause error,
) {
	if cause == nil || errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return
	}
	if len(state.Trace) > 0 && state.Trace[len(state.Trace)-1] == "linear:Needs Human" {
		return
	}
	comment := formatMergeEscalationComment(*state, prLabel, prNumber, branch, cause)
	if err := rt.MoveLinear(ctx, state.IssueID, "Needs Human", "Hatchery", comment); err != nil {
		ctx.Log(fmt.Sprintf("[auto-rebase] failed to move %s to Needs Human: %v", state.IssueID, err))
		return
	}
	state.Trace = append(state.Trace, "linear:Needs Human")
	rt.EmitNeedsHumanWaiting(ctx, state.IssueID, mergeEscalationPhase(prLabel), "auto-rebase", fmt.Sprintf("Merge conflict on %s PR #%d", prLabel, prNumber))
}

func mergeEscalationPhase(prLabel string) string {
	switch strings.ToLower(strings.TrimSpace(prLabel)) {
	case "proposal":
		return "proposal"
	case "design":
		return "design"
	default:
		return "final_pr"
	}
}

func formatMergeEscalationComment(state workflowrt.DevFlowState, prLabel string, prNumber int, branch string, cause error) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Automatic post-approval merge failed for %s PR #%d (`%s` -> `%s`).\n\n",
		prLabel, prNumber, branch, cmp.Or(strings.TrimSpace(state.BaseBranch), "main"))
	fmt.Fprintf(&b, "**Reason:** %s\n\n", workflowrt.TruncateText(strings.TrimSpace(cause.Error()), 1800))
	b.WriteString("Please inspect and resolve/merge the PR manually on the Git host.")
	return b.String()
}
