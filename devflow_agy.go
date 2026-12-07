package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/microvm"
)

const (
	agyModePlan = "plan"
	agyModeAuto = "auto"

	reviewVerdictSchema = `{"type":"object","properties":{"verdict":{"type":"string","enum":["approve","revise"]},"summary":{"type":"string"},"feedback":{"type":"string"},"issues":{"type":"array","items":{"type":"string"}}},"required":["verdict","summary"]}`

	authEscalationComment = "Sandboxed `agy` invocation failed due to missing or expired OAuth credentials.\n\n" +
		"To refresh the token from macOS, run:\n" +
		"```bash\n./deploy/sync-agy-oauth.sh\n```\n\n" +
		"Then reply `/resume auth` on this issue to retry from the last saved workspace (or `/abort auth` to stop)."
)

type sandboxRunner interface {
	RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error)
	ReadLog(ctx context.Context, jobID, name string) (string, error)
}

type httpSandboxRunner struct {
	client *http.Client
}

func (r httpSandboxRunner) RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error) {
	return executeSandboxStep(ctx, r.client, stage, cycle, req)
}

func (r httpSandboxRunner) ReadLog(ctx context.Context, jobID, name string) (string, error) {
	return fetchSandboxLog(ctx, r.client, jobID, name, microvm.MaxLogBytes)
}

type hatchetMacSandboxRunner struct {
	client       *hatchet.Client
	cacheKey     string
	developerDir string
}

func (r hatchetMacSandboxRunner) withProjectContext(cacheKey, developerDir string) hatchetMacSandboxRunner {
	r.cacheKey = cacheKey
	r.developerDir = developerDir
	return r
}

func (r hatchetMacSandboxRunner) RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error) {
	input := microvm.StepInput{
		Command:      req.Command,
		Bundle:       req.Bundle,
		ResumeFrom:   req.ResumeFrom,
		Stage:        stage,
		Cycle:        cycle,
		Model:        req.Model,
		Credentials:  req.Credentials,
		CacheKey:     r.cacheKey,
		DeveloperDir: r.developerDir,
	}
	wr, err := r.client.Run(ctx, "ios-sandbox-job", input)
	if err != nil {
		return microvm.Result{}, err
	}
	var res microvm.Result
	if err := wr.TaskOutput("ios-sandbox-job").Into(&res); err != nil {
		return microvm.Result{}, fmt.Errorf("decode ios-sandbox-job result: %w", err)
	}
	return res, nil
}

func (r hatchetMacSandboxRunner) ReadLog(ctx context.Context, jobID, name string) (string, error) {
	wr, err := r.client.Run(ctx, "ios-read-log", microvm.LogReadInput{
		JobID: jobID,
		Name:  name,
	})
	if err != nil {
		return "", err
	}
	var res microvm.LogReadResult
	if err := wr.TaskOutput("ios-read-log").Into(&res); err != nil {
		return "", fmt.Errorf("decode ios-read-log result: %w", err)
	}
	return res.Content, nil
}

type agyStepSpec struct {
	Stage        string
	Cycle        int
	Model        string
	Mode         string
	Prompt       string
	JSONSchema   string
	ResumeFrom   string
	RestoreState string
}

type agyJSONOutput struct {
	ConversationID   string          `json:"conversation_id,omitempty"`
	Status           string          `json:"status,omitempty"`
	Response         string          `json:"response,omitempty"`
	StructuredOutput json.RawMessage `json:"structured_output,omitempty"`
	Error            string          `json:"error,omitempty"`
}

type reviewVerdict struct {
	Verdict  string   `json:"verdict"`
	Summary  string   `json:"summary"`
	Feedback string   `json:"feedback,omitempty"`
	Issues   []string `json:"issues,omitempty"`
}

func buildAgyCommand(prompt, mode, jsonSchema string) string {
	var parts []string
	parts = append(parts, "set -eu")
	promptB64 := base64.StdEncoding.EncodeToString([]byte(prompt))
	parts = append(parts, `prompt_file="${TMPDIR:-/work/.hatchery}/hatchery-prompt.txt"`)
	parts = append(parts, fmt.Sprintf(`printf '%%s' %s | base64 -d > "$prompt_file"`, shellQuote(promptB64)))
	parts = append(parts, `set -- -p "$(cat "$prompt_file")" --output-format json --dangerously-skip-permissions`)
	if strings.TrimSpace(mode) != "" {
		parts = append(parts, fmt.Sprintf(`set -- "$@" --mode %s`, shellQuote(strings.TrimSpace(mode))))
	}
	parts = append(parts, `if [ -n "${HATCHERY_MODEL:-}" ]; then set -- "$@" --model "$HATCHERY_MODEL"; fi`)
	if strings.TrimSpace(jsonSchema) != "" {
		schemaB64 := base64.StdEncoding.EncodeToString([]byte(jsonSchema))
		parts = append(parts, `schema_file="${TMPDIR:-/work/.hatchery}/hatchery-schema.json"`)
		parts = append(parts, fmt.Sprintf(`printf '%%s' %s | base64 -d > "$schema_file"`, shellQuote(schemaB64)))
		parts = append(parts, `set -- "$@" --json-schema "$schema_file"`)
	}
	parts = append(parts, `agy "$@"`)
	return strings.Join(parts, "\n")
}

func buildCloneCommand(cloneURL, baseBranch, branch, authorName, authorEmail string) string {
	lines := []string{
		"set -eu",
		fmt.Sprintf("git clone --branch %s %s .", shellQuote(baseBranch), shellQuote(cloneURL)),
		fmt.Sprintf("git checkout -B %s", shellQuote(branch)),
	}
	if strings.TrimSpace(authorName) != "" {
		lines = append(lines, fmt.Sprintf("git config user.name %s", shellQuote(strings.TrimSpace(authorName))))
	}
	if strings.TrimSpace(authorEmail) != "" {
		lines = append(lines, fmt.Sprintf("git config user.email %s", shellQuote(strings.TrimSpace(authorEmail))))
	}
	lines = append(lines, `printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`)
	return strings.Join(lines, "\n")
}

func buildCodeCheckoutCommand(cloneURL, branch, authorName, authorEmail, setupCmd string) string {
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

func planBranchName(issueID string) string {
	return "hatchery/" + strings.ToLower(strings.TrimSpace(issueID)) + "-plan"
}

func planFilePath(issueID string) string {
	return "docs/plans/" + strings.ToLower(strings.TrimSpace(issueID)) + ".md"
}

func buildPushPlanCommand(baseBranch, planBranch, planFile, planContent, issueID, title string, round int) string {
	content := strings.TrimSpace(planContent) + "\n"
	contentB64 := base64.StdEncoding.EncodeToString([]byte(content))
	msg := fmt.Sprintf("docs(%s): add implementation plan for %s", issueID, title)
	if round > 0 {
		msg = fmt.Sprintf("docs(%s): revise implementation plan (round %d)", issueID, round)
	}
	lines := []string{"set -eu"}
	if round == 0 {
		lines = append(lines, fmt.Sprintf("git checkout -B %s", shellQuote(planBranch)))
	} else {
		lines = append(lines, fmt.Sprintf("git checkout %s", shellQuote(planBranch)))
	}
	lines = append(lines,
		fmt.Sprintf("mkdir -p \"$(dirname %s)\"", shellQuote(planFile)),
		fmt.Sprintf("printf '%%s' %s | base64 -d > %s", shellQuote(contentB64), shellQuote(planFile)),
		fmt.Sprintf("git add %s", shellQuote(planFile)),
		fmt.Sprintf(`if [ -n "$(git status --porcelain -- %s)" ]; then git commit -m %s; fi`, shellQuote(planFile), shellQuote(msg)),
	)
	if round == 0 {
		lines = append(lines,
			fmt.Sprintf(`if [ "$(git rev-list --count %s..HEAD)" -eq 0 ]; then git commit --allow-empty -m %s; fi`,
				shellQuote("origin/"+baseBranch), shellQuote(msg)),
			fmt.Sprintf("git push -u origin %s", shellQuote(planBranch)),
		)
	} else {
		lines = append(lines, fmt.Sprintf("git push origin %s", shellQuote(planBranch)))
	}
	lines = append(lines, `printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`)
	return strings.Join(lines, "\n")
}

func buildOpenPRPushCommand(baseBranch, branch, issueID, title string) string {
	msg := fmt.Sprintf("chore(%s): open draft PR for %s", issueID, title)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git fetch origin %s", shellQuote(baseBranch)),
		fmt.Sprintf("git checkout -B %s %s", shellQuote(branch), shellQuote("origin/"+baseBranch)),
		fmt.Sprintf(`if [ "$(git rev-list --count %s..HEAD)" -eq 0 ]; then git commit --allow-empty -m %s; fi`,
			shellQuote("origin/"+baseBranch), shellQuote(msg)),
		fmt.Sprintf("git push -u origin %s", shellQuote(branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func buildPushPRCommand(branch, issueID, title string) string {
	msg := fmt.Sprintf("feat(%s): %s", issueID, title)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git checkout %s", shellQuote(branch)),
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A && git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf("git push origin %s", shellQuote(branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func buildPushCIFixCommand(branch, issueID string, cycle int) string {
	msg := fmt.Sprintf("fix(%s): resolve CI failure (cycle %d)", issueID, cycle)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git checkout %s", shellQuote(branch)),
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A && git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf("git push origin %s", shellQuote(branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func buildPushPRFeedbackCommand(branch, issueID string, cycle int) string {
	msg := fmt.Sprintf("fix(%s): address PR review feedback (round %d)", issueID, cycle)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git checkout %s", shellQuote(branch)),
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A && git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf("git push origin %s", shellQuote(branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func buildConcludeCheckoutCommand(baseBranch string) string {
	lines := []string{
		"set -eu",
		fmt.Sprintf("git fetch origin %s", shellQuote(baseBranch)),
		fmt.Sprintf("git checkout -B %s %s", shellQuote(baseBranch), shellQuote("origin/"+baseBranch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func buildConcludePushCommand(baseBranch, issueID string) string {
	msg := fmt.Sprintf("chore(compound): record learnings from %s", issueID)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git checkout %s", shellQuote(baseBranch)),
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A && git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf(`if [ "$(git rev-list --count %s..HEAD)" -gt 0 ]; then git push origin %s && printf 'COMPOUND_PUSHED=true\n'; else printf 'COMPOUND_PUSHED=false\n'; fi`,
			shellQuote("origin/"+baseBranch), shellQuote(baseBranch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func parseCompoundPushed(stdout string) bool {
	for line := range strings.SplitSeq(stdout, "\n") {
		if strings.TrimSpace(line) == "COMPOUND_PUSHED=true" {
			return true
		}
	}
	return false
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func parseHeadSHA(stdout string) string {
	for line := range strings.SplitSeq(stdout, "\n") {
		if sha, ok := strings.CutPrefix(strings.TrimSpace(line), "HEAD_SHA="); ok && strings.TrimSpace(sha) != "" {
			return strings.TrimSpace(sha)
		}
	}
	return ""
}

func parseAgyOutput(stdout string) (agyJSONOutput, error) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return agyJSONOutput{}, errors.New("agy produced empty stdout")
	}

	var direct agyJSONOutput
	if err := json.Unmarshal([]byte(trimmed), &direct); err == nil && (direct.Status != "" || direct.Response != "" || direct.Error != "") {
		return direct, nil
	}

	lines := strings.Split(trimmed, "\n")
	for _, rawLine := range slices.Backward(lines) {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var parsed agyJSONOutput
		if err := json.Unmarshal([]byte(line), &parsed); err == nil && (parsed.Status != "" || parsed.Response != "" || parsed.Error != "") {
			return parsed, nil
		}
	}
	return agyJSONOutput{}, fmt.Errorf("could not parse agy JSON output: %s", truncateText(trimmed, 240))
}

func parseAgyReviewVerdict(out agyJSONOutput) (reviewVerdict, error) {
	trimmed := strings.TrimSpace(string(out.StructuredOutput))
	if trimmed != "" && trimmed != "null" {
		if verdict, err := parseReviewVerdict(trimmed); err == nil {
			return verdict, nil
		}
	}
	return parseReviewVerdict(out.Response)
}

func parseReviewVerdict(raw string) (reviewVerdict, error) {
	cleaned := stripJSONFences(raw)
	if cleaned == "" {
		return reviewVerdict{}, errors.New("empty reviewer verdict response")
	}

	verdict, err := unmarshalReviewVerdict(cleaned)
	if err != nil {
		return reviewVerdict{}, err
	}
	verdict.Verdict = strings.ToLower(strings.TrimSpace(verdict.Verdict))
	if verdict.Verdict != "approve" && verdict.Verdict != "revise" {
		return reviewVerdict{}, fmt.Errorf("invalid reviewer verdict %q (want approve or revise)", verdict.Verdict)
	}
	verdict.Summary = strings.TrimSpace(verdict.Summary)
	verdict.Feedback = strings.TrimSpace(verdict.Feedback)
	if verdict.Feedback == "" && len(verdict.Issues) > 0 {
		verdict.Feedback = strings.Join(verdict.Issues, "\n- ")
	}
	if verdict.Feedback == "" {
		verdict.Feedback = verdict.Summary
	}
	return verdict, nil
}

func unmarshalReviewVerdict(cleaned string) (reviewVerdict, error) {
	var verdict reviewVerdict
	if err := json.Unmarshal([]byte(cleaned), &verdict); err == nil {
		return verdict, nil
	}
	for _, rawLine := range slices.Backward(strings.Split(cleaned, "\n")) {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var candidate reviewVerdict
		if err := json.Unmarshal([]byte(line), &candidate); err == nil && candidate.Verdict != "" {
			return candidate, nil
		}
	}
	if err := json.Unmarshal([]byte(cleaned), &verdict); err != nil {
		return reviewVerdict{}, fmt.Errorf("parse reviewer verdict JSON: %w", err)
	}
	return verdict, nil
}

func stripJSONFences(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	return strings.TrimSpace(s)
}

func readFullStepLogs(ctx context.Context, runner sandboxRunner, res microvm.Result) (string, string) {
	stdout := res.Stdout
	if res.ID != "" && res.StdoutBytes > int64(len(stdout)) {
		if full, err := runner.ReadLog(ctx, res.ID, "stdout.log"); err == nil && full != "" {
			stdout = full
		}
	}
	stderr := res.Stderr
	if res.ID != "" && res.StderrBytes > int64(len(stderr)) {
		if full, err := runner.ReadLog(ctx, res.ID, "stderr.log"); err == nil && full != "" {
			stderr = full
		}
	}
	return stdout, stderr
}

func isAgyAuthFailure(res microvm.Result, stdout, stderr string, runErr error) bool {
	if isSandboxPreconditionFailed(runErr) {
		return true
	}
	if parsed, err := parseAgyOutput(stdout); err == nil {
		if strings.EqualFold(parsed.Status, "ERROR") && isAgyAuthErrorMessage(parsed.Error) {
			return true
		}
	}
	return isAgyAuthErrorMessage(stderr) || isAgyAuthErrorMessage(res.Error)
}

func isAgyAuthErrorMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "authentication failed or timed out") ||
		strings.Contains(lower, "authentication required") ||
		strings.Contains(lower, "authentication failed") ||
		strings.Contains(lower, "unauthenticated") ||
		strings.Contains(lower, "invalid_grant")
}

func runAgyStepWithAuthEscalation(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	spec agyStepSpec,
) (microvm.Result, agyJSONOutput, error) {
	cmd := buildAgyCommand(spec.Prompt, spec.Mode, spec.JSONSchema)

	for attempt := 0; ; attempt++ {
		res, parsed, authFailed, err := executeAgyAttempt(ctx, rt.sandbox, spec, cmd, attempt)
		if authFailed {
			if escErr := escalateAuthGate(ctx, rt, in, state, spec.RestoreState); escErr != nil {
				return res, parsed, escErr
			}
			continue
		}
		return res, parsed, err
	}
}

func executeAgyAttempt(
	ctx hatchet.Context,
	runner sandboxRunner,
	spec agyStepSpec,
	cmd string,
	attempt int,
) (microvm.Result, agyJSONOutput, bool, error) {
	stage := spec.Stage
	if attempt > 0 {
		stage = fmt.Sprintf("%s-a%d", spec.Stage, attempt)
	}
	req := microvm.Request{
		Command:     cmd,
		ResumeFrom:  spec.ResumeFrom,
		Model:       spec.Model,
		Credentials: []string{microvm.CredentialAgy},
	}
	res, runErr := runner.RunStep(ctx, stage, spec.Cycle, req)
	stdout, stderr := readFullStepLogs(ctx, runner, res)

	if runErr != nil {
		if isAgyAuthFailure(res, stdout, stderr, runErr) {
			return res, agyJSONOutput{}, true, nil
		}
		return res, agyJSONOutput{}, false, fmt.Errorf("agy %s step failed: %w", spec.Stage, runErr)
	}

	parsed, parseErr := parseAgyOutput(stdout)
	if parseErr != nil {
		return res, agyJSONOutput{}, false, fmt.Errorf("agy %s output: %w", spec.Stage, parseErr)
	}
	if strings.EqualFold(parsed.Status, "ERROR") {
		if isAgyAuthErrorMessage(parsed.Error) {
			return res, parsed, true, nil
		}
		return res, parsed, false, fmt.Errorf("agy %s returned error: %s", spec.Stage, parsed.Error)
	}
	return res, parsed, false, nil
}

func escalateAuthGate(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	restoreState string,
) error {
	if err := rt.moveLinear(ctx, state.IssueID, "Needs Human", "Hatchery", authEscalationComment); err != nil {
		return fmt.Errorf("move issue to Needs Human for auth escalation: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Needs Human")

	gate, err := waitHumanGate(ctx, in, state.IssueID, "auth", &state.Trace)
	if err != nil {
		return err
	}
	if gate.Action == "abort" {
		return fmt.Errorf("dev-flow aborted at auth escalation: %s", gate.Feedback)
	}
	if restoreState != "" {
		if err := rt.moveLinear(ctx, state.IssueID, restoreState, "", ""); err != nil {
			return fmt.Errorf("restore issue state %s after auth escalation: %w", restoreState, err)
		}
		state.Trace = append(state.Trace, "linear:"+restoreState)
	}
	return nil
}

func truncateText(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func buildPlannerPrompt(state devFlowState, feedback string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the Hatchery Planner for issue %s: %s.\n\n", state.IssueID, state.Title)
	if state.IssueDescription != "" {
		fmt.Fprintf(&b, "Issue description:\n%s\n\n", state.IssueDescription)
	}
	fmt.Fprintf(&b, "Repository: %s (branch: %s, base: %s).\n", state.Repo, state.Branch, state.BaseBranch)
	if state.Plan != "" {
		fmt.Fprintf(&b, "\nPrevious plan:\n%s\n", state.Plan)
	}
	if feedback != "" {
		fmt.Fprintf(&b, "\nFeedback to address:\n%s\n", feedback)
	}
	b.WriteString("\nInspect the codebase in the current working directory and produce a clear, concrete, actionable implementation plan in Markdown (which will be committed as a Plan PR for human review). Include files to change, design decisions, edge cases, and verification/test steps. Do not modify files.")
	return b.String()
}

func buildPlanReviewerPrompt(state devFlowState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the Hatchery Plan Reviewer for issue %s: %s.\n\n", state.IssueID, state.Title)
	if state.IssueDescription != "" {
		fmt.Fprintf(&b, "Issue description:\n%s\n\n", state.IssueDescription)
	}
	fmt.Fprintf(&b, "Proposed implementation plan:\n%s\n\n", state.Plan)
	b.WriteString("Inspect the codebase to verify that the plan is complete, accurate, safe, and aligned with repository conventions. Return a JSON object matching the required schema with verdict \"approve\" or \"revise\", a concise summary, and concrete feedback/issues if revisions are needed.")
	return b.String()
}

func buildImplementerPrompt(state devFlowState, feedback string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the Hatchery Implementer for issue %s: %s.\n\n", state.IssueID, state.Title)
	if state.IssueDescription != "" {
		fmt.Fprintf(&b, "Issue description:\n%s\n\n", state.IssueDescription)
	}
	fmt.Fprintf(&b, "Approved implementation plan:\n%s\n\n", state.Plan)
	if feedback != "" {
		fmt.Fprintf(&b, "Code review feedback to address:\n%s\n\n", feedback)
	}
	if state.VerifyCommand != "" {
		fmt.Fprintf(&b, "Project verification command: `%s`\n\n", state.VerifyCommand)
	}
	fmt.Fprintf(&b, "You are on git branch %s (base %s). Implement the plan, write or update tests, and run the repository's local checks/tests to verify everything passes. Commit your changes with a clear commit message (or leave clean staged/working changes ready to commit) and summarize what you changed.", state.Branch, state.BaseBranch)
	return b.String()
}

func buildCodeReviewerPrompt(state devFlowState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the Hatchery Code Reviewer for issue %s: %s.\n\n", state.IssueID, state.Title)
	if state.IssueDescription != "" {
		fmt.Fprintf(&b, "Issue description:\n%s\n\n", state.IssueDescription)
	}
	fmt.Fprintf(&b, "Approved implementation plan:\n%s\n\n", state.Plan)
	fmt.Fprintf(&b, "Inspect git status, git diff %s...HEAD, and any uncommitted changes on branch %s. Verify correctness, tests, error handling, security, and adherence to the plan. Return a JSON object matching the required schema with verdict \"approve\" or \"revise\", a concise summary, and actionable feedback/issues if revisions are needed.", state.BaseBranch, state.Branch)
	return b.String()
}

func buildCIFixerPrompt(state devFlowState, summary, failingLogs, humanGuidance string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the Hatchery CI Fixer for issue %s: %s.\n\n", state.IssueID, state.Title)
	fmt.Fprintf(&b, "Branch: %s (base: %s, HEAD: %s).\n", state.Branch, state.BaseBranch, state.HeadSHA)
	if summary != "" {
		fmt.Fprintf(&b, "CI status summary: %s\n\n", summary)
	}
	if failingLogs != "" {
		fmt.Fprintf(&b, "Failing CI logs:\n```\n%s\n```\n\n", truncateText(failingLogs, 16000))
	}
	if humanGuidance != "" {
		fmt.Fprintf(&b, "Human guidance:\n%s\n\n", humanGuidance)
	}
	if state.VerifyCommand != "" {
		fmt.Fprintf(&b, "Project verification command: `%s`\n\n", state.VerifyCommand)
	}
	b.WriteString("Diagnose the CI failure, fix the root cause in the repository, run the local tests/checks to confirm they pass, and commit your fix (or leave clean changes ready to commit). Summarize the root cause and fix.")
	return b.String()
}

func buildPRFeedbackPrompt(state devFlowState, prFeedback, reviewFeedback string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the Hatchery PR Feedback Implementer for issue %s: %s.\n\n", state.IssueID, state.Title)
	if state.IssueDescription != "" {
		fmt.Fprintf(&b, "Issue description:\n%s\n\n", state.IssueDescription)
	}
	if state.Plan != "" {
		fmt.Fprintf(&b, "Approved implementation plan:\n%s\n\n", state.Plan)
	}
	fmt.Fprintf(&b, "Human PR review feedback on %s (branch %s):\n%s\n\n", state.PRURL, state.Branch, prFeedback)
	if reviewFeedback != "" {
		fmt.Fprintf(&b, "Internal code reviewer feedback to address:\n%s\n\n", reviewFeedback)
	}
	if state.VerifyCommand != "" {
		fmt.Fprintf(&b, "Project verification command: `%s`\n\n", state.VerifyCommand)
	}
	b.WriteString("Address every human review comment, inline diff comment, and change request carefully. If code changes are needed, edit the files, update tests, run local checks/tests, and commit your changes (or leave clean changes ready to commit). If the human only asked a question and no code changes are required, do not make unnecessary edits. Provide a concise Markdown reply summarizing what you changed or answering their questions.")
	return b.String()
}

func buildConcluderPrompt(state devFlowState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the Hatchery Concluder for issue %s: %s.\n\n", state.IssueID, state.Title)
	if state.IssueDescription != "" {
		fmt.Fprintf(&b, "Issue description:\n%s\n\n", state.IssueDescription)
	}
	fmt.Fprintf(&b, "Repository: %s (base branch: %s, PR: %s).\n", state.Repo, state.BaseBranch, state.PRURL)
	fmt.Fprintf(&b, "Workflow summary: plan_cycles=%d, impl_cycles=%d, ci_cycles=%d, pr_feedback_cycles=%d.\n\n",
		state.PlanCycles, state.ImplCycles, state.CICycles, state.PRFeedbackCycles)
	if state.Plan != "" {
		fmt.Fprintf(&b, "Approved plan:\n%s\n\n", truncateText(state.Plan, 4000))
	}
	if state.Diff != "" {
		fmt.Fprintf(&b, "Implementation summary:\n%s\n\n", truncateText(state.Diff, 4000))
	}
	fmt.Fprintf(&b, "You are currently checked out on `%s` (NOT the feature branch). "+
		"Your job is the agent-owned compound step:\n"+
		"1. Inspect existing project instructions (`AGENTS.md`, skills, hooks, or rules if present).\n"+
		"2. Only if this task revealed durable repository conventions, pitfalls, or workflows worth preserving, update `AGENTS.md`, skills, hooks, or rules directly on `%s`. Do NOT edit application source code.\n"+
		"3. Return a concise Markdown final report for Linear covering: what was delivered, PR link, CI & PR review summary, and what (if anything) was compounded to `%s`.",
		state.BaseBranch, state.BaseBranch, state.BaseBranch)
	return b.String()
}
