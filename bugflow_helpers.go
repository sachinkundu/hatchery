package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/prompts"
)

type bugReproVerdict struct {
	Status         string `json:"status"`
	Summary        string `json:"summary"`
	RootCause      string `json:"root_cause,omitempty"`
	ReproTestPath  string `json:"repro_test_path,omitempty"`
	ReproCommand   string `json:"repro_command,omitempty"`
	FailureExcerpt string `json:"failure_excerpt,omitempty"`
}

func newBugFlowState(in devFlowInput) devFlowState {
	return devFlowState{
		IssueID:       in.IssueID,
		Title:         in.Title,
		GitProvider:   in.GitProvider,
		GitRemote:     in.GitRemote,
		VMGitRemote:   in.VMGitRemote,
		Repo:          in.Repo,
		BaseBranch:    in.BaseBranch,
		BotUsername:   in.BotUsername,
		Branch:        in.Branch,
		CodeRunner:    strings.ToLower(strings.TrimSpace(in.CodeRunner)),
		CIMode:        strings.ToLower(strings.TrimSpace(in.CIMode)),
		SetupCommand:  strings.TrimSpace(in.SetupCommand),
		VerifyCommand: strings.TrimSpace(in.VerifyCommand),
		DeveloperDir:  strings.TrimSpace(in.DeveloperDir),
		Dockerfile:    strings.TrimSpace(in.Dockerfile),
		StagingCD:     in.StagingCD,
		SkipLinear:    in.SkipLinear,
	}
}

func resolveBugCloneURL(in devFlowInput, state devFlowState) (string, error) {
	if state.usesMacOSCodeRunner() {
		remote := strings.TrimSpace(state.GitRemote)
		if remote == "" {
			return "", errors.New("intake: git_remote is required for macos code_runner")
		}
		return remote, nil
	}
	cloneURL := in.cloneURL()
	if cloneURL == "" {
		return "", errors.New("intake: git_remote or vm_git_remote is required")
	}
	return cloneURL, nil
}

func hydrateBugLinearIssue(ctx hatchet.Context, rt devFlowRuntime, state *devFlowState) error {
	lin := rt.linearFor(state.SkipLinear)
	if lin == nil {
		return nil
	}
	ic, err := fetchLinearIssueContext(ctx, lin, state.IssueID)
	if err != nil {
		return fmt.Errorf("intake: fetch linear issue %s: %w", state.IssueID, err)
	}
	if err := applyLinearIssueContext(rt, state, ic); err != nil {
		return fmt.Errorf("intake: prepare linear context %s: %w", state.IssueID, err)
	}
	return nil
}

func resolveBugForgeProvider(rt devFlowRuntime, state devFlowState) (forge.Provider, bool, error) {
	if rt.forge == nil {
		return nil, false, nil
	}
	provider, err := rt.forge(state.GitProvider, state.GitRemote)
	if err != nil {
		return nil, false, err
	}
	return provider, provider != nil, nil
}

func buildBugCloneCommand(cloneURL, baseBranch, branch, authorName, authorEmail, setupCmd string) string {
	baseRef := "origin/" + strings.TrimSpace(baseBranch)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git clone --branch %s %s .", shellQuote(baseBranch), shellQuote(cloneURL)),
		"git fetch origin",
		fmt.Sprintf("git checkout -B %s %s", shellQuote(branch), shellQuote(baseRef)),
		excludeHatcheryDirLine(),
	}
	if strings.TrimSpace(authorName) != "" {
		lines = append(lines, fmt.Sprintf("git config user.name %s", shellQuote(strings.TrimSpace(authorName))))
	}
	if strings.TrimSpace(authorEmail) != "" {
		lines = append(lines, fmt.Sprintf("git config user.email %s", shellQuote(strings.TrimSpace(authorEmail))))
	}
	if strings.TrimSpace(setupCmd) != "" {
		lines = append(lines, strings.TrimSpace(setupCmd))
	}
	lines = append(lines, `printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`)
	return strings.Join(lines, "\n")
}

func sanitizeCommitSubject(raw string) string {
	joined := strings.Join(strings.Fields(raw), " ")
	return truncateText(joined, 120)
}

func buildBugOpenPRPushCommand(branch, baseBranch, issueID, title string) string {
	subject := sanitizeCommitSubject(title)
	id := strings.TrimSpace(issueID)
	msg := fmt.Sprintf("fix(%s): %s", id, subject)
	if subject == "" {
		msg = fmt.Sprintf("fix(%s): resolve bug", id)
	}
	baseRef := "origin/" + strings.TrimSpace(baseBranch)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git checkout %s", shellQuote(branch)),
		excludeHatcheryDirLine(),
		`git rm -rf --cached --ignore-unmatch .hatchery >/dev/null 2>&1 || true`,
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A -- . ':!.hatchery' && git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf(`if [ "$(git rev-list --count %s..HEAD)" -eq 0 ]; then echo "bug-flow fix-bug produced zero commits ahead of %s" >&2; exit 1; fi`,
			shellQuote(baseRef), baseRef),
		fmt.Sprintf("git push --force-with-lease -u origin %s", shellQuote(branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func buildBugReviewFixPushCommand(branch, issueID string, cycle int) string {
	msg := fmt.Sprintf("fix(%s): address code review (cycle %d)", strings.TrimSpace(issueID), cycle)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git checkout %s", shellQuote(branch)),
		excludeHatcheryDirLine(),
		`git rm -rf --cached --ignore-unmatch .hatchery >/dev/null 2>&1 || true`,
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A -- . ':!.hatchery' && git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf("git push origin %s", shellQuote(branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func parseAgyBugReproVerdict(out agyJSONOutput) (bugReproVerdict, error) {
	trimmed := strings.TrimSpace(string(out.StructuredOutput))
	if trimmed != "" && trimmed != "null" {
		if verdict, err := parseBugReproVerdict(trimmed); err == nil {
			return verdict, nil
		}
	}
	return parseBugReproVerdict(out.Response)
}

func parseBugReproVerdict(raw string) (bugReproVerdict, error) {
	cleaned := stripJSONFences(raw)
	if cleaned == "" {
		return bugReproVerdict{}, errors.New("empty bug reproducer verdict response")
	}

	verdict, err := unmarshalBugReproVerdict(cleaned)
	if err != nil {
		return bugReproVerdict{}, err
	}
	verdict.Status = strings.ToLower(strings.TrimSpace(verdict.Status))
	switch verdict.Status {
	case "reproduced", "already_fixed", "cannot_reproduce":
	default:
		return bugReproVerdict{}, fmt.Errorf("invalid bug reproducer status %q (want reproduced, already_fixed, or cannot_reproduce)", verdict.Status)
	}
	verdict.Summary = strings.TrimSpace(verdict.Summary)
	verdict.RootCause = strings.TrimSpace(verdict.RootCause)
	verdict.ReproTestPath = strings.TrimSpace(verdict.ReproTestPath)
	verdict.ReproCommand = strings.TrimSpace(verdict.ReproCommand)
	verdict.FailureExcerpt = strings.TrimSpace(verdict.FailureExcerpt)
	if verdict.Summary == "" {
		verdict.Summary = verdict.RootCause
	}
	return verdict, nil
}

func unmarshalBugReproVerdict(cleaned string) (bugReproVerdict, error) {
	var verdict bugReproVerdict
	if err := json.Unmarshal([]byte(cleaned), &verdict); err == nil {
		return verdict, nil
	}
	for _, rawLine := range slices.Backward(strings.Split(cleaned, "\n")) {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var candidate bugReproVerdict
		if err := json.Unmarshal([]byte(line), &candidate); err == nil && candidate.Status != "" {
			return candidate, nil
		}
	}
	if err := json.Unmarshal([]byte(cleaned), &verdict); err != nil {
		return bugReproVerdict{}, fmt.Errorf("parse bug reproducer verdict JSON: %w", err)
	}
	return verdict, nil
}

func (s devFlowState) bugReproducerPromptData(humanGuidance string) prompts.BugReproducerData {
	return prompts.BugReproducerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		IssueComments:    s.IssueComments,
		IssueLinks:       s.IssueLinks,
		Repo:             s.Repo,
		Branch:           s.Branch,
		BaseBranch:       cmp.Or(strings.TrimSpace(s.BaseBranch), "main"),
		VerifyCommand:    s.VerifyCommand,
		HumanGuidance:    humanGuidance,
	}
}

func (s devFlowState) bugFixerPromptData(feedback string) prompts.BugFixerData {
	return prompts.BugFixerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		IssueComments:    s.IssueComments,
		IssueLinks:       s.IssueLinks,
		Repo:             s.Repo,
		Branch:           s.Branch,
		BaseBranch:       cmp.Or(strings.TrimSpace(s.BaseBranch), "main"),
		RootCause:        s.RootCause,
		ReproTestPath:    s.ReproTestPath,
		ReproCommand:     s.ReproCommand,
		FailureExcerpt:   s.FailureExcerpt,
		Feedback:         feedback,
		VerifyCommand:    s.VerifyCommand,
	}
}

func (s devFlowState) bugReviewerPromptData(cycle int) prompts.BugReviewerData {
	return prompts.BugReviewerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		IssueComments:    s.IssueComments,
		IssueLinks:       s.IssueLinks,
		Repo:             s.Repo,
		PRNumber:         s.PRNumber,
		PRURL:            s.PRURL,
		HeadSHA:          s.HeadSHA,
		Branch:           s.Branch,
		BaseBranch:       cmp.Or(strings.TrimSpace(s.BaseBranch), "main"),
		RootCause:        s.RootCause,
		ReproTestPath:    s.ReproTestPath,
		ReproCommand:     s.ReproCommand,
		Cycle:            cycle,
	}
}

func buildBugDraftPRBody(state devFlowState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Automated bugfix draft PR for **%s**", state.IssueID)
	if state.IssueURL != "" {
		fmt.Fprintf(&b, " ([Linear](%s))", state.IssueURL)
	}
	b.WriteString(".\n")
	if rootCause := strings.TrimSpace(state.RootCause); rootCause != "" {
		fmt.Fprintf(&b, "\n- **Root Cause:** %s\n", rootCause)
	}
	if testPath := strings.TrimSpace(state.ReproTestPath); testPath != "" {
		fmt.Fprintf(&b, "- **Regression Test:** `%s`\n", testPath)
	}
	if cmd := strings.TrimSpace(state.ReproCommand); cmd != "" {
		fmt.Fprintf(&b, "- **Repro Command:** `%s`\n", cmd)
	}
	if excerpt := strings.TrimSpace(state.FailureExcerpt); excerpt != "" {
		fmt.Fprintf(&b, "\n**Failing Test Excerpt:**\n```\n%s\n```\n", truncateText(excerpt, 1500))
	}
	return b.String()
}

func formatBugReproEscalationComment(state devFlowState, verdict bugReproVerdict) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Could not deterministically reproduce `%s` on `%s` (base `%s`).\n\n",
		state.IssueID, state.Branch, cmp.Or(strings.TrimSpace(state.BaseBranch), "main"))
	if summary := strings.TrimSpace(verdict.Summary); summary != "" {
		fmt.Fprintf(&b, "**Investigation Summary:**\n%s\n\n", summary)
	}
	b.WriteString("Reply `/resume repro <clarification or exact steps>` to retry reproduction, or `/abort repro` to cancel.")
	return b.String()
}

func formatBugReproAbortComment(feedback string) string {
	if trimmed := strings.TrimSpace(feedback); trimmed != "" {
		return "Bug reproduction aborted by operator: " + trimmed
	}
	return "Bug reproduction aborted by operator."
}

func formatBugPRReviewComment(in devFlowInput, state devFlowState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Bugfix PR #%d ready for human review: %s", state.PRNumber, state.PRURL)
	var reasons []string
	if state.ReviewVerdict != "approve" {
		reasons = append(reasons, fmt.Sprintf("automated code review verdict remained `%s` after %d cycle(s)",
			cmp.Or(strings.TrimSpace(state.ReviewVerdict), "unapproved"), state.ImplCycles))
	}
	if !state.CIPassed {
		reasons = append(reasons, "CI did not report green")
	}
	if !in.bugAutoMergeEnabled() {
		reasons = append(reasons, "`auto_merge` is disabled")
	}
	if len(reasons) > 0 {
		fmt.Fprintf(&b, "\n\nHuman review requested because %s.", strings.Join(reasons, " and "))
	}
	return b.String()
}

func formatBugFlowCompletionReport(state devFlowState) string {
	baseBranch := cmp.Or(strings.TrimSpace(state.BaseBranch), "main")
	status := bugCompletionStatus(state, baseBranch)

	var b strings.Builder
	b.WriteString("## Bug Fix Completion Report\n\n")
	if title := strings.TrimSpace(state.Title); title != "" {
		fmt.Fprintf(&b, "- **Issue:** `%s` — %s\n", state.IssueID, title)
	} else {
		fmt.Fprintf(&b, "- **Issue:** `%s`\n", state.IssueID)
	}
	if sha := strings.TrimSpace(state.HeadSHA); sha != "" {
		fmt.Fprintf(&b, "- **Repository:** `%s` (`%s`, HEAD `%s`)\n", state.Repo, baseBranch, sha)
	} else {
		fmt.Fprintf(&b, "- **Repository:** `%s` (`%s`)\n", state.Repo, baseBranch)
	}
	fmt.Fprintf(&b, "- **Status:** %s\n", status)
	if rootCause := strings.TrimSpace(state.RootCause); rootCause != "" {
		fmt.Fprintf(&b, "- **Root Cause:** %s\n", rootCause)
	}
	writeBugRegressionTestLine(&b, state)
	writeBugPRLine(&b, state)
	if stagingVer := strings.TrimSpace(state.StagingVersion); stagingVer != "" {
		fmt.Fprintf(&b, "- **Staging Deployment:** `%s` live on `hatchery-staging.service`\n", stagingVer)
	}
	fmt.Fprintf(
		&b,
		"- **Cycles:** `impl_cycles=%d`, `ci_cycles=%d`, `pr_feedback_cycles=%d`\n\n",
		state.ImplCycles,
		state.CICycles,
		state.PRFeedbackCycles,
	)
	b.WriteString("Moved to **Testing** for verification on next `exploratory-flow` run.")
	return b.String()
}

func bugCompletionStatus(state devFlowState, baseBranch string) string {
	switch {
	case state.ShortCircuited || state.BugReproStatus == "already_fixed":
		return "Already fixed on " + baseBranch
	case state.AutoMerged:
		return "Auto-merged to " + baseBranch
	case state.PRApproved || state.PRNumber > 0 || strings.TrimSpace(state.PRURL) != "":
		return "Human-merged to " + baseBranch
	default:
		return "Completed (no forge PR)"
	}
}

func writeBugRegressionTestLine(b *strings.Builder, state devFlowState) {
	testPath := strings.TrimSpace(state.ReproTestPath)
	cmd := strings.TrimSpace(state.ReproCommand)
	switch {
	case testPath != "" && cmd != "":
		fmt.Fprintf(b, "- **Regression Test:** `%s` (`%s`)\n", testPath, cmd)
	case testPath != "":
		fmt.Fprintf(b, "- **Regression Test:** `%s`\n", testPath)
	case cmd != "":
		fmt.Fprintf(b, "- **Regression Test:** `%s`\n", cmd)
	}
}

func writeBugPRLine(b *strings.Builder, state devFlowState) {
	prURL := strings.TrimSpace(state.PRURL)
	sha := strings.TrimSpace(state.HeadSHA)
	if state.PRNumber <= 0 && prURL == "" {
		return
	}
	switch {
	case state.PRNumber > 0 && prURL != "":
		fmt.Fprintf(b, "- **Code PR:** #%d (%s)", state.PRNumber, prURL)
	case prURL != "":
		fmt.Fprintf(b, "- **Code PR:** %s", prURL)
	default:
		fmt.Fprintf(b, "- **Code PR:** #%d", state.PRNumber)
	}
	if sha != "" {
		fmt.Fprintf(b, " (HEAD `%s`)", sha)
	}
	b.WriteByte('\n')
}
