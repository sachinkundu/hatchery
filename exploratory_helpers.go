package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
)

type selectedExploratoryProject struct {
	Name   string
	Config linear.ProjectConfig
}

type bugVerifierIssuePromptItem struct {
	IssueID      string `json:"issue_id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	FixAttempts  int    `json:"fix_attempts"`
	LatestReport string `json:"latest_report"`
}

type verifyIssueContext struct {
	issueKey      string
	issueID       string
	issue         linear.Issue
	priorFailures int
	latestReport  string
}

type bugVerifyResult struct {
	IssueID  string `json:"issue_id"`
	Status   string `json:"status"`
	Summary  string `json:"summary"`
	Evidence string `json:"evidence"`
}

type bugVerifyBatch struct {
	Results []bugVerifyResult `json:"results"`
}

const (
	exploratoryDispositionAutoFix = "auto_fix"
	exploratoryDispositionTriage  = "triage"
)

type exploratoryCandidateBug struct {
	Title          string   `json:"title"`
	Severity       string   `json:"severity"`
	Disposition    string   `json:"disposition,omitempty"`
	Area           string   `json:"area"`
	ReproSteps     string   `json:"repro_steps"`
	Expected       string   `json:"expected"`
	Actual         string   `json:"actual"`
	Evidence       string   `json:"evidence"`
	SuspectedFiles []string `json:"suspected_files,omitempty"`
}

func (b exploratoryCandidateBug) effectiveDisposition() string {
	if strings.EqualFold(strings.TrimSpace(b.Disposition), exploratoryDispositionTriage) {
		return exploratoryDispositionTriage
	}
	return exploratoryDispositionAutoFix
}

func hasAutoFixExploratoryBugs(bugs []exploratoryCandidateBug) bool {
	for _, b := range bugs {
		if b.effectiveDisposition() == exploratoryDispositionAutoFix {
			return true
		}
	}
	return false
}

func isIOSAppExplorationProject(cfg linear.ProjectConfig) bool {
	if !strings.EqualFold(strings.TrimSpace(cfg.CodeRunner), "macos") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(cfg.UIDesign.Platform), "ios") ||
		strings.TrimSpace(cfg.UIDesign.ScreensPath) != ""
}

type exploratoryReport struct {
	Summary     string                    `json:"summary"`
	AreasTested []string                  `json:"areas_tested"`
	Bugs        []exploratoryCandidateBug `json:"bugs"`
}

type existingIssueDedupItem struct {
	Identifier  string `json:"identifier"`
	Title       string `json:"title"`
	State       string `json:"state"`
	Description string `json:"description,omitempty"`
}

func newExploratoryProjectState(sel selectedExploratoryProject) exploratoryProjectState {
	return exploratoryProjectState{
		Project:    sel.Name,
		Repo:       sel.Config.Repo,
		BaseBranch: cmp.Or(strings.TrimSpace(sel.Config.BaseBranch), "main"),
		CodeRunner: sel.Config.CodeRunner,
	}
}

func selectExploratoryProjects(registry map[string]linear.ProjectConfig, requested []string) ([]selectedExploratoryProject, error) {
	sortedKeys := slices.Sorted(maps.Keys(registry))
	if len(requested) == 0 {
		var out []selectedExploratoryProject
		for _, key := range sortedKeys {
			cfg := registry[key]
			if cfg.Exploratory.Enabled {
				out = append(out, selectedExploratoryProject{Name: key, Config: cfg})
			}
		}
		return out, nil
	}

	if len(registry) == 0 {
		return nil, errors.New("exploratory-flow: project registry is not configured")
	}

	seen := make(map[string]bool, len(requested))
	out := make([]selectedExploratoryProject, 0, len(requested))
	for _, rawName := range requested {
		canonical, cfg, ok := lookupExploratoryProject(registry, sortedKeys, rawName)
		if !ok {
			return nil, fmt.Errorf("exploratory-flow: unknown project %q", strings.TrimSpace(rawName))
		}
		if seen[canonical] {
			continue
		}
		seen[canonical] = true
		out = append(out, selectedExploratoryProject{Name: canonical, Config: cfg})
	}
	return out, nil
}

func lookupExploratoryProject(
	registry map[string]linear.ProjectConfig,
	sortedKeys []string,
	name string,
) (string, linear.ProjectConfig, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(registry) == 0 {
		return "", linear.ProjectConfig{}, false
	}
	if cfg, exact := registry[trimmed]; exact {
		return trimmed, cfg, true
	}
	for _, key := range sortedKeys {
		if strings.EqualFold(strings.TrimSpace(key), trimmed) {
			return key, registry[key], true
		}
	}
	return "", linear.ProjectConfig{}, false
}

func readExploratoryParentState(ctx hatchet.Context, parent *hatchet.Task) (exploratoryFlowState, error) {
	var state exploratoryFlowState
	if err := ctx.ParentOutput(parent, &state); err != nil {
		name := "verify-testing"
		if parent != nil && parent.GetName() != "" {
			name = parent.GetName()
		}
		return exploratoryFlowState{}, fmt.Errorf("read %s output: %w", name, err)
	}
	return state, nil
}

func resolveExploreTargets(
	registry map[string]linear.ProjectConfig,
	in exploratoryFlowInput,
	state *exploratoryFlowState,
) ([]selectedExploratoryProject, error) {
	if len(state.Projects) == 0 {
		selected, err := selectExploratoryProjects(registry, in.Projects)
		if err != nil {
			return nil, err
		}
		state.Projects = make([]exploratoryProjectState, len(selected))
		for i, sel := range selected {
			state.Projects[i] = newExploratoryProjectState(sel)
		}
		return selected, nil
	}

	sortedKeys := slices.Sorted(maps.Keys(registry))
	selected := make([]selectedExploratoryProject, 0, len(state.Projects))
	for _, ps := range state.Projects {
		canonical, cfg, ok := lookupExploratoryProject(registry, sortedKeys, ps.Project)
		if !ok {
			return nil, fmt.Errorf("explore-and-file: unknown project %q in parent state", ps.Project)
		}
		selected = append(selected, selectedExploratoryProject{Name: canonical, Config: cfg})
	}
	return selected, nil
}

func projectDevFlowState(cfg linear.ProjectConfig) devFlowState {
	return devFlowState{
		GitProvider:   cfg.GitProvider,
		GitRemote:     cfg.GitRemote,
		VMGitRemote:   cfg.VMGitRemote,
		Repo:          cfg.Repo,
		BaseBranch:    cmp.Or(strings.TrimSpace(cfg.BaseBranch), "main"),
		BotUsername:   cfg.BotUsername,
		CodeRunner:    strings.ToLower(strings.TrimSpace(cfg.CodeRunner)),
		CIMode:        strings.ToLower(strings.TrimSpace(cfg.CIMode)),
		SetupCommand:  strings.TrimSpace(cfg.SetupCommand),
		VerifyCommand: strings.TrimSpace(cfg.VerifyCommand),
		DeveloperDir:  strings.TrimSpace(cfg.DeveloperDir),
		Dockerfile:    strings.TrimSpace(cfg.Dockerfile),
	}
}

func resolveProjectCloneURL(projectName string, cfg linear.ProjectConfig) (string, error) {
	pState := projectDevFlowState(cfg)
	if pState.usesMacOSCodeRunner() {
		if remote := strings.TrimSpace(cfg.GitRemote); remote != "" {
			return remote, nil
		}
		return "", fmt.Errorf("project %q requires git_remote for macos code_runner", projectName)
	}
	if vmRemote := strings.TrimSpace(cfg.VMGitRemote); vmRemote != "" {
		return vmRemote, nil
	}
	if remote := strings.TrimSpace(cfg.GitRemote); remote != "" {
		return remote, nil
	}
	return "", fmt.Errorf("project %q requires git_remote or vm_git_remote", projectName)
}

func buildExploratoryCloneCommand(cloneURL, baseBranch, authorName, authorEmail, setupCmd string) string {
	branch := cmp.Or(strings.TrimSpace(baseBranch), "main")
	lines := []string{
		"set -eu",
		fmt.Sprintf("git clone --branch %s %s .", shellQuote(branch), shellQuote(cloneURL)),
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

func buildExploratoryCleanCommand() string {
	return strings.Join([]string{
		"set -eu",
		"git reset --hard",
		"git clean -fd",
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}, "\n")
}

func checkoutExploratoryWorkspace(
	ctx hatchet.Context,
	rt devFlowRuntime,
	projectName string,
	cfg linear.ProjectConfig,
	projState *exploratoryProjectState,
) (devFlowRuntime, error) {
	pState := projectDevFlowState(cfg)
	codeRT, err := rt.withCodeRunner(pState)
	if err != nil {
		return devFlowRuntime{}, err
	}
	cloneURL, err := resolveProjectCloneURL(projectName, cfg)
	if err != nil {
		return devFlowRuntime{}, err
	}
	cloneSetup := resolveCloneSetupCommand(cfg.SetupCommand, cfg.Dockerfile, pState.usesMacOSCodeRunner())
	cmd := buildExploratoryCloneCommand(
		cloneURL,
		pState.BaseBranch,
		cfg.GitAuthor.Name,
		cfg.GitAuthor.Email,
		cloneSetup,
	)
	res, err := codeRT.sandbox.RunStep(ctx, "exploratory-checkout", 1, microvm.Request{
		Command:     cmd,
		Credentials: []string{pState.gitCredential()},
	})
	if err != nil {
		return devFlowRuntime{}, fmt.Errorf("clone %s (%s): %w", cfg.Repo, pState.BaseBranch, err)
	}
	projState.WorkspaceJobID = res.ID
	if sha := parseHeadSHA(res.Stdout); sha != "" {
		projState.HeadSHA = sha
	}
	if !pState.usesMacOSCodeRunner() {
		image, imgErr := codeRT.ensureProjectImage(ctx, projState.WorkspaceJobID, cfg.Repo, cfg.Dockerfile)
		if imgErr != nil {
			return devFlowRuntime{}, fmt.Errorf("ensure rootfs image for %s: %w", cfg.Repo, imgErr)
		}
		projState.RootfsImage = image
		if image != "" {
			ctx.Log(fmt.Sprintf("[rootfs] using project image %s for %s", image, projectName))
		}
		codeRT = codeRT.withProjectImage(image)
		if err := runDeferredExploratorySetup(ctx, codeRT, pState, cfg, projState); err != nil {
			return devFlowRuntime{}, err
		}
	}
	return codeRT, nil
}

func runDeferredExploratorySetup(
	ctx hatchet.Context,
	codeRT devFlowRuntime,
	pState devFlowState,
	cfg linear.ProjectConfig,
	projState *exploratoryProjectState,
) error {
	if projState.RootfsImage == "" || strings.TrimSpace(cfg.SetupCommand) == "" {
		return nil
	}
	setupRes, err := codeRT.sandbox.RunStep(ctx, "exploratory-setup", 1, microvm.Request{
		Command:     buildProjectSetupCommand(cfg.SetupCommand),
		ResumeFrom:  projState.WorkspaceJobID,
		Image:       projState.RootfsImage,
		Credentials: []string{pState.gitCredential()},
	})
	if err != nil {
		return fmt.Errorf("run setup_command for %s: %w", cfg.Repo, err)
	}
	if setupRes.ID != "" {
		projState.WorkspaceJobID = setupRes.ID
	}
	if sha := parseHeadSHA(setupRes.Stdout); sha != "" {
		projState.HeadSHA = sha
	}
	return nil
}

func ensureCleanExploratoryWorkspace(
	ctx hatchet.Context,
	rt devFlowRuntime,
	projectName string,
	cfg linear.ProjectConfig,
	projState *exploratoryProjectState,
) (devFlowRuntime, error) {
	if strings.TrimSpace(projState.WorkspaceJobID) == "" {
		return checkoutExploratoryWorkspace(ctx, rt, projectName, cfg, projState)
	}
	pState := projectDevFlowState(cfg)
	if !pState.usesMacOSCodeRunner() {
		pState.RootfsImage = projState.RootfsImage
	}
	codeRT, err := rt.withCodeRunner(pState)
	if err != nil {
		return devFlowRuntime{}, err
	}
	res, err := codeRT.sandbox.RunStep(ctx, "exploratory-clean", 1, microvm.Request{
		Command:    buildExploratoryCleanCommand(),
		ResumeFrom: projState.WorkspaceJobID,
		Image:      pState.effectiveRootfsImage(),
	})
	if err != nil {
		return devFlowRuntime{}, fmt.Errorf("clean workspace for %s: %w", cfg.Repo, err)
	}
	if res.ID != "" {
		projState.WorkspaceJobID = res.ID
	}
	if sha := parseHeadSHA(res.Stdout); sha != "" {
		projState.HeadSHA = sha
	}
	return codeRT, nil
}

func resolveExploratoryModel(rt devFlowRuntime, override, projectName string, cfg linear.ProjectConfig, role prompts.Name) (models.ResolvedModel, error) {
	return rt.resolveSingleRoleModel(projectName, cfg.Models, string(role), override)
}

func resolveMaxExploratoryBugs(in exploratoryFlowInput, cfg linear.ProjectConfig) int {
	if in.MaxBugsOverride > 0 {
		return in.MaxBugsOverride
	}
	return cfg.Exploratory.EffectiveMaxBugs()
}

func buildVerifierIssuesContext(
	ctx hatchet.Context,
	rt devFlowRuntime,
	issues []linear.Issue,
) ([]verifyIssueContext, string, error) {
	contexts := make([]verifyIssueContext, 0, len(issues))
	promptItems := make([]bugVerifierIssuePromptItem, 0, len(issues))

	for _, iss := range issues {
		issueID := cmp.Or(strings.TrimSpace(iss.Identifier), strings.TrimSpace(iss.ID))
		comments, err := rt.linear.ListIssueComments(ctx, issueID)
		if err != nil {
			return nil, "", fmt.Errorf("verify-testing: list comments for %s: %w", issueID, err)
		}
		latestReport, priorFailures := summarizeVerifyIssueComments(comments)
		contexts = append(contexts, verifyIssueContext{
			issueKey:      strings.ToLower(issueID),
			issueID:       issueID,
			issue:         iss,
			priorFailures: priorFailures,
			latestReport:  latestReport,
		})
		promptItems = append(promptItems, bugVerifierIssuePromptItem{
			IssueID:      issueID,
			Title:        strings.TrimSpace(iss.Title),
			Description:  truncateText(strings.TrimSpace(iss.Description), 4000),
			FixAttempts:  priorFailures + 1,
			LatestReport: truncateText(latestReport, 4000),
		})
	}

	raw, err := json.Marshal(promptItems)
	if err != nil {
		return nil, "", fmt.Errorf("verify-testing: marshal Testing issues: %w", err)
	}
	return contexts, string(raw), nil
}

func summarizeVerifyIssueComments(comments []linear.Comment) (string, int) {
	if len(comments) == 0 {
		return "", 0
	}
	ordered := slices.Clone(comments)
	slices.SortStableFunc(ordered, func(a, b linear.Comment) int {
		return strings.Compare(a.CreatedAt, b.CreatedAt)
	})

	priorFailures := 0
	for _, c := range ordered {
		if strings.Contains(c.Body, verifyFailedMarker) {
			priorFailures++
		}
	}

	for _, c := range slices.Backward(ordered) {
		if isConcluderCompletionComment(c) {
			return strings.TrimSpace(c.Body), priorFailures
		}
	}
	for _, c := range slices.Backward(ordered) {
		if strings.Contains(c.Body, verifyFailedMarker) {
			continue
		}
		lower := strings.ToLower(c.Body)
		if strings.Contains(lower, "root cause") || strings.Contains(lower, "testing") {
			return strings.TrimSpace(c.Body), priorFailures
		}
	}
	return "", priorFailures
}

func isConcluderCompletionComment(c linear.Comment) bool {
	if c.BotActor != nil && strings.EqualFold(strings.TrimSpace(c.BotActor.Name), "Hatchery Concluder") {
		return true
	}
	if c.User != nil && strings.EqualFold(strings.TrimSpace(c.User.Name), "Hatchery Concluder") {
		return true
	}
	return strings.Contains(c.Body, "## Bug Fix Completion Report") || strings.Contains(c.Body, "## Completion Report")
}

func matchVerifyIssueContext(contexts []verifyIssueContext, rawID string) (verifyIssueContext, bool) {
	target := strings.TrimSpace(rawID)
	if target == "" {
		return verifyIssueContext{}, false
	}
	for _, item := range contexts {
		if strings.EqualFold(item.issueID, target) || strings.EqualFold(item.issue.ID, target) {
			return item, true
		}
	}
	return verifyIssueContext{}, false
}

func parseAgyBugVerifyBatch(out agyJSONOutput) (bugVerifyBatch, error) {
	trimmed := strings.TrimSpace(string(out.StructuredOutput))
	if trimmed != "" && trimmed != "null" {
		if batch, err := parseBugVerifyBatch(trimmed); err == nil {
			return batch, nil
		}
	}
	return parseBugVerifyBatch(out.Response)
}

func parseBugVerifyBatch(raw string) (bugVerifyBatch, error) {
	cleaned := stripJSONFences(raw)
	if cleaned == "" {
		return bugVerifyBatch{}, errors.New("empty bug verifier batch response")
	}
	batch, err := unmarshalJSONWithLineFallback[bugVerifyBatch](cleaned, func(b bugVerifyBatch) bool {
		return b.Results != nil
	})
	if err != nil {
		return bugVerifyBatch{}, fmt.Errorf("parse bug verifier batch JSON: %w", err)
	}
	for i := range batch.Results {
		r := &batch.Results[i]
		r.IssueID = strings.TrimSpace(r.IssueID)
		r.Status = strings.ToLower(strings.TrimSpace(r.Status))
		r.Summary = strings.TrimSpace(r.Summary)
		r.Evidence = strings.TrimSpace(r.Evidence)
		if r.Status != "verified" && r.Status != "failed" {
			return bugVerifyBatch{}, fmt.Errorf("invalid bug verifier status %q for %q (want verified or failed)", r.Status, r.IssueID)
		}
	}
	return batch, nil
}

func parseAgyExploratoryReport(out agyJSONOutput) (exploratoryReport, error) {
	trimmed := strings.TrimSpace(string(out.StructuredOutput))
	if trimmed != "" && trimmed != "null" {
		if report, err := parseExploratoryReport(trimmed); err == nil {
			return report, nil
		}
	}
	return parseExploratoryReport(out.Response)
}

func parseExploratoryReport(raw string) (exploratoryReport, error) {
	cleaned := stripJSONFences(raw)
	if cleaned == "" {
		return exploratoryReport{}, errors.New("empty exploratory tester report response")
	}
	report, err := unmarshalJSONWithLineFallback[exploratoryReport](cleaned, func(r exploratoryReport) bool {
		return r.Summary != "" || r.AreasTested != nil || r.Bugs != nil
	})
	if err != nil {
		return exploratoryReport{}, fmt.Errorf("parse exploratory report JSON: %w", err)
	}
	report.Summary = strings.TrimSpace(report.Summary)
	return report, nil
}

func unmarshalJSONWithLineFallback[T any](cleaned string, valid func(T) bool) (T, error) {
	var parsed T
	if err := json.Unmarshal([]byte(cleaned), &parsed); err == nil {
		return parsed, nil
	}
	for _, rawLine := range slices.Backward(strings.Split(cleaned, "\n")) {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var candidate T
		if err := json.Unmarshal([]byte(line), &candidate); err == nil && valid(candidate) {
			return candidate, nil
		}
	}
	var zero T
	err := json.Unmarshal([]byte(cleaned), &zero)
	return zero, err
}

func formatExistingIssuesJSON(issues []linear.Issue) string {
	if len(issues) == 0 {
		return "[]"
	}
	items := make([]existingIssueDedupItem, 0, len(issues))
	totalBytes := 2 // "[]"
	for _, iss := range issues {
		item := existingIssueDedupItem{
			Identifier:  cmp.Or(strings.TrimSpace(iss.Identifier), strings.TrimSpace(iss.ID)),
			Title:       strings.TrimSpace(iss.Title),
			State:       strings.TrimSpace(iss.State.Name),
			Description: truncateText(strings.TrimSpace(iss.Description), 360),
		}
		encoded, err := json.Marshal(item)
		if err != nil {
			continue
		}
		sep := 0
		if len(items) > 0 {
			sep = 1
		}
		if totalBytes+sep+len(encoded) > maxExistingIssuesJSONBytes {
			break
		}
		totalBytes += sep + len(encoded)
		items = append(items, item)
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func filterAndRankExploratoryBugs(
	candidates []exploratoryCandidateBug,
	existingIssues []linear.Issue,
	maxBugs int,
) []exploratoryCandidateBug {
	if len(candidates) == 0 || maxBugs <= 0 {
		return nil
	}
	cleaned := make([]exploratoryCandidateBug, 0, len(candidates))
	for _, raw := range candidates {
		b := normalizeCandidateBug(raw)
		if b.Title == "" || b.ReproSteps == "" {
			continue
		}
		if len(tokenizeNormalizedTitle(b.Title)) == 0 {
			continue
		}
		cleaned = append(cleaned, b)
	}
	slices.SortStableFunc(cleaned, func(a, b exploratoryCandidateBug) int {
		return cmp.Compare(bugSeverityRank(a.Severity), bugSeverityRank(b.Severity))
	})

	seenTitles := make([]string, 0, len(existingIssues)+len(cleaned))
	for _, iss := range existingIssues {
		if t := strings.TrimSpace(iss.Title); t != "" {
			seenTitles = append(seenTitles, t)
		}
	}

	accepted := make([]exploratoryCandidateBug, 0, min(len(cleaned), maxBugs))
	for _, candidate := range cleaned {
		if isDuplicateBugTitle(candidate.Title, seenTitles) {
			continue
		}
		seenTitles = append(seenTitles, candidate.Title)
		accepted = append(accepted, candidate)
		if len(accepted) >= maxBugs {
			break
		}
	}
	return accepted
}

func normalizeCandidateBug(b exploratoryCandidateBug) exploratoryCandidateBug {
	b.Title = strings.TrimSpace(b.Title)
	b.Severity = strings.ToLower(strings.TrimSpace(b.Severity))
	b.Disposition = b.effectiveDisposition()
	b.Area = strings.TrimSpace(b.Area)
	b.ReproSteps = strings.TrimSpace(b.ReproSteps)
	b.Expected = strings.TrimSpace(b.Expected)
	b.Actual = strings.TrimSpace(b.Actual)
	b.Evidence = strings.TrimSpace(b.Evidence)
	files := make([]string, 0, len(b.SuspectedFiles))
	for _, f := range b.SuspectedFiles {
		if trimmed := strings.TrimSpace(f); trimmed != "" {
			files = append(files, trimmed)
		}
	}
	b.SuspectedFiles = files
	return b
}

func tokenizeNormalizedTitle(title string) []string {
	lower := strings.ToLower(title)
	var tokens []string
	var cur strings.Builder
	for _, r := range lower {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
			continue
		}
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func isDuplicateBugTitle(candidate string, existingTitles []string) bool {
	candTokens := tokenizeNormalizedTitle(candidate)
	if len(candTokens) == 0 {
		return true
	}
	candNorm := strings.Join(candTokens, " ")
	candSet := uniqueTokenSet(candTokens)

	for _, existing := range existingTitles {
		existTokens := tokenizeNormalizedTitle(existing)
		if len(existTokens) == 0 {
			continue
		}
		existNorm := strings.Join(existTokens, " ")
		if candNorm == existNorm {
			return true
		}
		existSet := uniqueTokenSet(existTokens)
		if hasHighTokenContainment(candSet, existSet) {
			return true
		}
	}
	return false
}

func uniqueTokenSet(tokens []string) map[string]struct{} {
	set := make(map[string]struct{}, len(tokens))
	for _, tok := range tokens {
		set[tok] = struct{}{}
	}
	return set
}

func hasHighTokenContainment(a, b map[string]struct{}) bool {
	shorter, longer := a, b
	if len(b) < len(a) {
		shorter, longer = b, a
	}
	if len(shorter) < 4 {
		return false
	}
	overlap := 0
	for tok := range shorter {
		if _, ok := longer[tok]; ok {
			overlap++
		}
	}
	return float64(overlap)/float64(len(shorter)) >= 0.8
}

func bugSeverityRank(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	default:
		return 4
	}
}

func mapBugSeverityToLinearPriority(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical":
		return 1
	case "high":
		return 2
	case "medium":
		return 3
	case "low":
		return 4
	default:
		return 3
	}
}

func buildProjectBugTriggerPayload(cfg linear.ProjectConfig, issue linear.Issue) linear.TriggerPayload {
	issueID := cmp.Or(strings.TrimSpace(issue.Identifier), strings.TrimSpace(issue.ID))
	return linear.TriggerPayload{
		IssueID:        issueID,
		Title:          strings.TrimSpace(issue.Title),
		GitProvider:    cfg.GitProvider,
		GitRemote:      cfg.GitRemote,
		VMGitRemote:    cfg.VMGitRemote,
		Repo:           cfg.Repo,
		BaseBranch:     cmp.Or(strings.TrimSpace(cfg.BaseBranch), "main"),
		BotUsername:    cfg.BotUsername,
		GitAuthorName:  cfg.GitAuthor.Name,
		GitAuthorEmail: cfg.GitAuthor.Email,
		WaitForHuman:   true,
		AutoMerge:      new(true),
		CodeRunner:     cfg.CodeRunner,
		CIMode:         cfg.CIMode,
		SetupCommand:   cfg.SetupCommand,
		VerifyCommand:  cfg.VerifyCommand,
		DeveloperDir:   cfg.DeveloperDir,
		Dockerfile:     cfg.Dockerfile,
	}
}

func formatTestedRef(baseBranch, headSHA string) string {
	branch := cmp.Or(strings.TrimSpace(baseBranch), "main")
	if sha := strings.TrimSpace(headSHA); sha != "" {
		return fmt.Sprintf("`%s` @ `%s`", branch, sha)
	}
	return fmt.Sprintf("`%s`", branch)
}

func formatVerifyPassedComment(baseBranch, headSHA string, verdict bugVerifyResult) string {
	var b strings.Builder
	b.WriteString("## QA Verification Passed\n\n")
	fmt.Fprintf(&b, "Independently verified bugfix on %s.\n", formatTestedRef(baseBranch, headSHA))
	if verdict.Summary != "" {
		fmt.Fprintf(&b, "\n**Summary:** %s\n", verdict.Summary)
	}
	if verdict.Evidence != "" {
		fmt.Fprintf(&b, "\n**Evidence:**\n```\n%s\n```\n", truncateText(verdict.Evidence, 3000))
	}
	return strings.TrimSpace(b.String())
}

func formatVerifyReopenComment(baseBranch, headSHA string, attempt, maxAttempts int, verdict bugVerifyResult) string {
	var b strings.Builder
	b.WriteString(verifyFailedMarker + "\n")
	b.WriteString("## QA Verification Failed — Reopening for Fix\n\n")
	fmt.Fprintf(&b, "Verification failed on %s (attempt %d of %d). Reopening to **Todo** and dispatching `bug-flow`.\n",
		formatTestedRef(baseBranch, headSHA), attempt, maxAttempts)
	if verdict.Summary != "" {
		fmt.Fprintf(&b, "\n**Summary:** %s\n", verdict.Summary)
	}
	if verdict.Evidence != "" {
		fmt.Fprintf(&b, "\n**Failure Evidence:**\n```\n%s\n```\n", truncateText(verdict.Evidence, 3000))
	}
	return strings.TrimSpace(b.String())
}

func formatVerifyEscalatedComment(baseBranch, headSHA string, attempt, maxAttempts int, verdict bugVerifyResult) string {
	var b strings.Builder
	b.WriteString(verifyFailedMarker + "\n")
	b.WriteString("## QA Verification Failed — Escalated to Needs Human\n\n")
	fmt.Fprintf(&b, "Automated fixing failed %d consecutive verification cycles on %s (max automated attempts: %d). Escalating for human investigation without re-triggering `bug-flow`.\n",
		attempt, formatTestedRef(baseBranch, headSHA), maxAttempts)
	if verdict.Summary != "" {
		fmt.Fprintf(&b, "\n**Summary:** %s\n", verdict.Summary)
	}
	if verdict.Evidence != "" {
		fmt.Fprintf(&b, "\n**Failure Evidence:**\n```\n%s\n```\n", truncateText(verdict.Evidence, 3000))
	}
	return strings.TrimSpace(b.String())
}

func formatExploratoryBugIssueBody(bug exploratoryCandidateBug, baseBranch, headSHA string) string {
	var b strings.Builder
	sev := cmp.Or(bug.Severity, "medium")
	fmt.Fprintf(&b, "- **Severity:** `%s`\n", sev)
	if bug.effectiveDisposition() == exploratoryDispositionTriage {
		b.WriteString("- **Disposition:** `triage` (filed to Backlog for human review; `bug-flow` not auto-dispatched)\n")
	}
	if bug.Area != "" {
		fmt.Fprintf(&b, "- **Area:** %s\n", bug.Area)
	}
	if len(bug.SuspectedFiles) > 0 {
		quoted := make([]string, 0, len(bug.SuspectedFiles))
		for _, f := range bug.SuspectedFiles {
			quoted = append(quoted, "`"+f+"`")
		}
		fmt.Fprintf(&b, "- **Suspected Files:** %s\n", strings.Join(quoted, ", "))
	}
	fmt.Fprintf(&b, "- **Discovered on:** %s\n", formatTestedRef(baseBranch, headSHA))

	b.WriteString("\n### Reproduction Steps\n\n")
	b.WriteString(bug.ReproSteps + "\n")

	b.WriteString("\n### Expected vs. Actual\n\n")
	fmt.Fprintf(&b, "- **Expected:** %s\n", cmp.Or(bug.Expected, "(not specified)"))
	fmt.Fprintf(&b, "- **Actual:** %s\n", cmp.Or(bug.Actual, "(not specified)"))

	if bug.Evidence != "" {
		b.WriteString("\n### Sandbox Evidence\n\n")
		fmt.Fprintf(&b, "```\n%s\n```\n", truncateText(bug.Evidence, 4000))
	}
	return strings.TrimSpace(b.String())
}
