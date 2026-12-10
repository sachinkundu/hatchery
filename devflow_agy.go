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
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
	"hatchery/internal/trajectory"
)

const (
	agyModePlan = "plan"
	agyModeAuto = "auto"

	reviewVerdictSchema = `{"type":"object","properties":{"verdict":{"type":"string","enum":["approve","revise"]},"summary":{"type":"string"},"feedback":{"type":"string"},"issues":{"type":"array","items":{"type":"string"}},"findings":{"type":"array","items":{"type":"object","properties":{"category":{"type":"string"},"severity":{"type":"string"},"path":{"type":"string"},"line":{"type":"integer"},"title":{"type":"string"},"message":{"type":"string"}},"required":["message"]}}},"required":["verdict","summary"]}`

	authEscalationComment = "Sandboxed `agy` invocation failed due to missing or expired OAuth credentials.\n\n" +
		"To refresh the token from macOS, run:\n" +
		"```bash\n./deploy/sync-agy-oauth.sh\n```\n\n" +
		"Then reply `/resume auth` on this issue to retry from the last saved workspace (or `/abort auth` to stop)."
)

type sandboxRunner interface {
	RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error)
	ReadLog(ctx context.Context, jobID, name string) (string, error)
}

type sandboxImageEnsurer interface {
	EnsureImage(ctx context.Context, workspaceJobID, repo, dockerfile string) (string, error)
}

type httpSandboxRunner struct {
	client *http.Client
	image  string
}

func (r httpSandboxRunner) withImage(image string) httpSandboxRunner {
	r.image = strings.TrimSpace(image)
	return r
}

func (r httpSandboxRunner) RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error) {
	if req.Image == "" && r.image != "" {
		req.Image = r.image
	}
	return executeSandboxStep(ctx, r.client, stage, cycle, req)
}

func (r httpSandboxRunner) ReadLog(ctx context.Context, jobID, name string) (string, error) {
	return fetchSandboxLog(ctx, r.client, jobID, name, microvm.MaxLogBytes)
}

func (r httpSandboxRunner) EnsureImage(ctx context.Context, workspaceJobID, repo, dockerfile string) (string, error) {
	return ensureSandboxImage(ctx, r.client, workspaceJobID, repo, dockerfile)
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
	return readChunkedMacLog(ctx, func(ctx context.Context, input microvm.LogReadInput) (microvm.LogReadResult, error) {
		wr, err := r.client.Run(ctx, "ios-read-log", input)
		if err != nil {
			return microvm.LogReadResult{}, err
		}
		var res microvm.LogReadResult
		if err := wr.TaskOutput("ios-read-log").Into(&res); err != nil {
			return microvm.LogReadResult{}, fmt.Errorf("decode ios-read-log result: %w", err)
		}
		return res, nil
	}, jobID, name)
}

func readChunkedMacLog(
	ctx context.Context,
	fetch func(context.Context, microvm.LogReadInput) (microvm.LogReadResult, error),
	jobID, name string,
) (string, error) {
	var (
		buf    strings.Builder
		offset int64
	)
	for int64(buf.Len()) < microvm.MacMaxLogBytes {
		res, err := fetch(ctx, microvm.LogReadInput{
			JobID:  jobID,
			Name:   name,
			Offset: offset,
			Limit:  microvm.DefaultLogReadChunkBytes,
		})
		if err != nil {
			return "", err
		}
		buf.WriteString(res.Content)
		if res.EOF || len(res.Content) == 0 || res.NextOffset <= offset {
			break
		}
		offset = res.NextOffset
	}
	return buf.String(), nil
}

type agyStepSpec struct {
	Workflow      string
	Stage         string
	Cycle         int
	Model         string
	Mode          string
	PromptName    prompts.Name
	PromptSHA256  string
	Prompt        string
	JSONSchema    string
	ResumeFrom    string
	Image         string
	RestoreState  string
	IssueID       string
	Repo          string
	WorkflowRunID string
}

type agyJSONOutput struct {
	ConversationID   string                 `json:"conversation_id,omitempty"`
	Status           string                 `json:"status,omitempty"`
	Response         string                 `json:"response,omitempty"`
	StructuredOutput json.RawMessage        `json:"structured_output,omitempty"`
	Error            string                 `json:"error,omitempty"`
	DurationSeconds  float64                `json:"duration_seconds,omitempty"`
	NumTurns         int                    `json:"num_turns,omitempty"`
	Usage            *trajectory.TokenUsage `json:"usage,omitempty"`
	FinishedReason   string                 `json:"finished_reason,omitempty"`
}

type agyStreamResultLine struct {
	Event  string         `json:"event"`
	Result *agyJSONOutput `json:"result"`
}

type reviewFinding struct {
	Category string `json:"category,omitempty"`
	Severity string `json:"severity,omitempty"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Title    string `json:"title,omitempty"`
	Message  string `json:"message"`
}

type reviewVerdict struct {
	Verdict  string          `json:"verdict"`
	Summary  string          `json:"summary"`
	Feedback string          `json:"feedback,omitempty"`
	Issues   []string        `json:"issues,omitempty"`
	Findings []reviewFinding `json:"findings,omitempty"`
}

func buildAgyCommand(prompt, mode, jsonSchema string) string {
	var parts []string
	parts = append(parts, "set -eu")
	promptB64 := base64.StdEncoding.EncodeToString([]byte(prompt))
	parts = append(parts, `prompt_file="${TMPDIR:-/work/.hatchery}/hatchery-prompt.txt"`)
	parts = append(parts, fmt.Sprintf(`printf '%%s' %s | base64 -d > "$prompt_file"`, shellQuote(promptB64)))
	parts = append(parts, `set -- -p "$(cat "$prompt_file")" --output-format stream-json --dangerously-skip-permissions`)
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

func excludeHatcheryDirLine() string {
	return `mkdir -p .git/info && (grep -qxF '.hatchery/' .git/info/exclude 2>/dev/null || printf '.hatchery/\n' >> .git/info/exclude)`
}

func buildCloneCommand(cloneURL, baseBranch, branch, authorName, authorEmail string) string {
	lines := []string{
		"set -eu",
		fmt.Sprintf("git clone --branch %s %s .", shellQuote(baseBranch), shellQuote(cloneURL)),
		fmt.Sprintf("git checkout -B %s", shellQuote(branch)),
		excludeHatcheryDirLine(),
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

func openSpecChangeID(issueID string) string {
	return strings.ToLower(strings.TrimSpace(issueID))
}

func openSpecChangeDir(changeID string) string {
	return "openspec/changes/" + strings.TrimSpace(changeID)
}

func proposalBranchName(issueID string) string {
	return "hatchery/" + openSpecChangeID(issueID) + "-proposal"
}

func designBranchName(issueID string) string {
	return "hatchery/" + openSpecChangeID(issueID) + "-design"
}

func buildBootstrapOpenSpecCommand(baseBranch, proposalBranch, changeID string) string {
	changeDir := openSpecChangeDir(changeID)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git fetch origin %s", shellQuote(baseBranch)),
		fmt.Sprintf("git checkout -B %s %s", shellQuote(proposalBranch), shellQuote("origin/"+baseBranch)),
		`if [ ! -f openspec/config.yaml ]; then`,
		`  if command -v openspec >/dev/null 2>&1; then`,
		`    openspec init --tools none --no-copilot-cloud --force >/dev/null 2>&1 || true`,
		`  fi`,
		`  if [ ! -f openspec/config.yaml ]; then`,
		`    mkdir -p openspec/specs openspec/changes`,
		`    printf 'schema: spec-driven\n' > openspec/config.yaml`,
		`  fi`,
		`fi`,
		fmt.Sprintf(`if [ ! -d %s ]; then`, shellQuote(changeDir)),
		`  if command -v openspec >/dev/null 2>&1; then`,
		fmt.Sprintf(`    openspec new change %s >/dev/null 2>&1 || mkdir -p %s`, shellQuote(changeID), shellQuote(changeDir)),
		`  else`,
		fmt.Sprintf(`    mkdir -p %s`, shellQuote(changeDir)),
		`  fi`,
		`fi`,
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func buildSyncOpenSpecBranchCommand(baseBranch, nextBranch string) string {
	lines := []string{
		"set -eu",
		`carry_dir="${TMPDIR:-/tmp}/hatchery-openspec-carry"`,
		`rm -rf "$carry_dir"`,
		`if [ -d openspec ]; then mkdir -p "$carry_dir" && cp -a openspec/. "$carry_dir/"; fi`,
		fmt.Sprintf("git fetch origin %s", shellQuote(baseBranch)),
		"git reset --hard",
		"git clean -fd",
		fmt.Sprintf("git checkout -B %s %s", shellQuote(nextBranch), shellQuote("origin/"+baseBranch)),
		`if [ -d "$carry_dir" ]; then mkdir -p openspec && cp -a "$carry_dir/." openspec/ && rm -rf "$carry_dir"; fi`,
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func buildPushArtifactBranchCommand(baseBranch, artifactBranch string, allowedPaths []string, msg string, round int) string {
	lines := []string{"set -eu"}
	if round == 0 {
		lines = append(lines, fmt.Sprintf("git checkout -B %s", shellQuote(artifactBranch)))
	} else {
		lines = append(lines, fmt.Sprintf("git checkout %s", shellQuote(artifactBranch)))
	}
	for _, p := range allowedPaths {
		quoted := shellQuote(p)
		lines = append(lines, fmt.Sprintf(`if [ -e %s ]; then git add -- %s; fi`, quoted, quoted))
	}
	lines = append(lines,
		fmt.Sprintf(`if ! git diff --cached --quiet; then git commit -m %s; fi`, shellQuote(msg)),
	)
	if round == 0 {
		lines = append(lines,
			fmt.Sprintf(`if [ "$(git rev-list --count %s..HEAD)" -eq 0 ]; then git commit --allow-empty -m %s; fi`,
				shellQuote("origin/"+baseBranch), shellQuote(msg)),
			fmt.Sprintf("git push -u origin %s", shellQuote(artifactBranch)),
		)
	} else {
		lines = append(lines, fmt.Sprintf("git push origin %s", shellQuote(artifactBranch)))
	}
	lines = append(lines, `printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`)
	return strings.Join(lines, "\n")
}

func buildValidateOpenSpecCommand(changeID, changeDir string) string {
	tasksPath := shellQuote(changeDir + "/tasks.md")
	specsDir := shellQuote(changeDir + "/specs")
	metaPath := shellQuote(changeDir + "/.openspec.yaml")
	lines := []string{
		"set -eu",
		fmt.Sprintf(`if [ ! -s %s ]; then echo "missing or empty %s/tasks.md" >&2; exit 1; fi`, tasksPath, changeDir),
		fmt.Sprintf(`if ! grep -qE '^[[:space:]]*-[[:space:]]*\[[ xX]\]' %s; then echo "%s/tasks.md has no tracked - [ ] checkboxes" >&2; exit 1; fi`, tasksPath, changeDir),
		fmt.Sprintf(`has_specs=0; if [ -d %s ] && [ -n "$(find %s -name 'spec.md' -print -quit 2>/dev/null)" ]; then has_specs=1; fi`, specsDir, specsDir),
		fmt.Sprintf(`skip_specs=0; if [ -f %s ] && grep -qE 'skip_specs:[[:space:]]*true' %s; then skip_specs=1; fi`, metaPath, metaPath),
		fmt.Sprintf(`if [ "$has_specs" -eq 0 ] && [ "$skip_specs" -eq 0 ]; then echo "missing delta specs under %s/specs/ (and skip_specs is not true)" >&2; exit 1; fi`, changeDir),
		fmt.Sprintf(`if command -v openspec >/dev/null 2>&1; then openspec validate %s --strict; fi`, shellQuote(changeID)),
	}
	return strings.Join(lines, "\n")
}

func buildOpenPRPushCommand(baseBranch, branch, issueID, title string) string {
	msg := fmt.Sprintf("chore(%s): add OpenSpec specs and tasks for %s", issueID, title)
	lines := []string{
		"set -eu",
		`carry_dir="${TMPDIR:-/tmp}/hatchery-openspec-carry"`,
		`rm -rf "$carry_dir"`,
		`if [ -d openspec ]; then mkdir -p "$carry_dir" && cp -a openspec/. "$carry_dir/"; fi`,
		fmt.Sprintf("git fetch origin %s", shellQuote(baseBranch)),
		"git reset --hard",
		"git clean -fd",
		fmt.Sprintf("git checkout -B %s %s", shellQuote(branch), shellQuote("origin/"+baseBranch)),
		excludeHatcheryDirLine(),
		`if [ -d "$carry_dir" ]; then mkdir -p openspec && cp -a "$carry_dir/." openspec/ && rm -rf "$carry_dir"; fi`,
		`if [ -d openspec ]; then git add -- openspec; fi`,
		fmt.Sprintf(`if ! git diff --cached --quiet; then git commit -m %s; fi`, shellQuote(msg)),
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
		excludeHatcheryDirLine(),
		`git rm -rf --cached --ignore-unmatch .hatchery >/dev/null 2>&1 || true`,
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A -- . ':!.hatchery' && git commit -m %s; fi`, shellQuote(msg)),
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
		excludeHatcheryDirLine(),
		`git rm -rf --cached --ignore-unmatch .hatchery >/dev/null 2>&1 || true`,
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A -- . ':!.hatchery' && git commit -m %s; fi`, shellQuote(msg)),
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
		excludeHatcheryDirLine(),
		`git rm -rf --cached --ignore-unmatch .hatchery >/dev/null 2>&1 || true`,
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A -- . ':!.hatchery' && git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf("git push origin %s", shellQuote(branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func buildArchiveCheckoutCommand(baseBranch string) string {
	lines := []string{
		"set -eu",
		fmt.Sprintf("git fetch origin %s", shellQuote(baseBranch)),
		"git reset --hard",
		"git clean -fd",
		fmt.Sprintf("git checkout -B %s %s", shellQuote(baseBranch), shellQuote("origin/"+baseBranch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func buildArchivePushCommand(baseBranch, issueID, changeID string) string {
	changeDir := openSpecChangeDir(changeID)
	msg := fmt.Sprintf("chore(openspec): archive %s (%s)", changeID, issueID)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git checkout %s", shellQuote(baseBranch)),
		fmt.Sprintf(`if [ -d %s ] && command -v openspec >/dev/null 2>&1; then openspec archive %s --yes; fi`,
			shellQuote(changeDir), shellQuote(changeID)),
		fmt.Sprintf(`if [ -d %s ]; then echo "active change directory %s still exists after archive" >&2; exit 1; fi`,
			shellQuote(changeDir), changeDir),
		`if [ -d openspec ]; then git add -A -- openspec; fi`,
		fmt.Sprintf(`if ! git diff --cached --quiet; then git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf(`if [ "$(git rev-list --count %s..HEAD)" -gt 0 ]; then git push origin %s && printf 'ARCHIVE_PUSHED=true\n'; else printf 'ARCHIVE_PUSHED=false\n'; fi`,
			shellQuote("origin/"+baseBranch), shellQuote(baseBranch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
		fmt.Sprintf(`arch_dir=$(ls -d openspec/changes/archive/*-%s 2>/dev/null | tail -n 1 || true)`, shellQuote(changeID)),
		`if [ -n "$arch_dir" ]; then printf 'ARCHIVED_DIR=%s\n' "$arch_dir"; fi`,
	}
	return strings.Join(lines, "\n")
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

func parseArchivedDir(stdout string) string {
	for line := range strings.SplitSeq(stdout, "\n") {
		if dir, ok := strings.CutPrefix(strings.TrimSpace(line), "ARCHIVED_DIR="); ok && strings.TrimSpace(dir) != "" {
			return strings.TrimSpace(dir)
		}
	}
	return ""
}

func parseAgyOutput(stdout string) (agyJSONOutput, error) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return agyJSONOutput{}, errors.New("agy produced empty stdout")
	}

	if direct, ok := unmarshalAgyEnvelope(trimmed); ok {
		return direct, nil
	}

	lines := strings.Split(trimmed, "\n")
	for _, rawLine := range slices.Backward(lines) {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		if parsed, ok := unmarshalAgyEnvelope(line); ok {
			return parsed, nil
		}
	}
	return agyJSONOutput{}, fmt.Errorf("could not parse agy JSON output: %s", truncateText(trimmed, 240))
}

func unmarshalAgyEnvelope(raw string) (agyJSONOutput, bool) {
	var streamEvt agyStreamResultLine
	if err := json.Unmarshal([]byte(raw), &streamEvt); err == nil && streamEvt.Event == "result" && streamEvt.Result != nil {
		if hasAgyEnvelopeFields(*streamEvt.Result) {
			return *streamEvt.Result, true
		}
	}
	var direct agyJSONOutput
	if err := json.Unmarshal([]byte(raw), &direct); err == nil && hasAgyEnvelopeFields(direct) {
		return direct, true
	}
	return agyJSONOutput{}, false
}

func hasAgyEnvelopeFields(out agyJSONOutput) bool {
	return out.Status != "" || out.Response != "" || out.Error != ""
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
	if verdict.Feedback == "" && len(verdict.Findings) > 0 {
		verdict.Feedback = formatFindingsAsFeedback(verdict.Findings)
	}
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
	if state != nil {
		if spec.IssueID == "" {
			spec.IssueID = state.IssueID
		}
		if spec.Repo == "" {
			spec.Repo = state.Repo
		}
		if spec.Image == "" {
			spec.Image = state.effectiveRootfsImage()
		}
	}
	if spec.PromptSHA256 == "" {
		spec.PromptSHA256 = rt.promptTemplateSHA256(spec.PromptName, spec.Prompt)
	}
	cmd := buildAgyCommand(spec.Prompt, spec.Mode, spec.JSONSchema)

	for attempt := 0; ; attempt++ {
		res, parsed, authFailed, err := executeAgyAttempt(ctx, rt, spec, cmd, attempt)
		if authFailed {
			if !in.WaitForHuman {
				return res, parsed, fmt.Errorf("agy %s authentication failed (refresh token via ./deploy/sync-agy-oauth.sh)", spec.Stage)
			}
			if escErr := escalateAuthGate(ctx, rt, in, state, spec.RestoreState); escErr != nil {
				return res, parsed, escErr
			}
			continue
		}
		return res, parsed, err
	}
}

func runExploratoryAgyStep(
	ctx hatchet.Context,
	rt devFlowRuntime,
	spec agyStepSpec,
) (microvm.Result, agyJSONOutput, error) {
	if spec.Workflow == "" {
		spec.Workflow = exploratoryFlowWorkflowName
	}
	if spec.PromptSHA256 == "" {
		spec.PromptSHA256 = rt.promptTemplateSHA256(spec.PromptName, spec.Prompt)
	}
	cmd := buildAgyCommand(spec.Prompt, spec.Mode, spec.JSONSchema)
	res, parsed, authFailed, err := executeAgyAttempt(ctx, rt, spec, cmd, 0)
	if authFailed {
		return res, parsed, fmt.Errorf("agy %s authentication failed (refresh token via ./deploy/sync-agy-oauth.sh)", spec.Stage)
	}
	return res, parsed, err
}

func executeAgyAttempt(
	ctx hatchet.Context,
	rt devFlowRuntime,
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
		Image:       spec.Image,
		Model:       spec.Model,
		Credentials: []string{microvm.CredentialAgy},
	}
	startTime := time.Now().UTC()
	res, runErr := rt.sandbox.RunStep(ctx, stage, spec.Cycle, req)
	stdout, stderr := readFullStepLogs(ctx, rt.sandbox, res)
	endTime := time.Now().UTC()

	parsed, parseErr := parseAgyOutput(stdout)
	var (
		finalErr   error
		outParsed  agyJSONOutput
		authFailed bool
	)

	switch {
	case runErr != nil && isAgyAuthFailure(res, stdout, stderr, runErr):
		authFailed = true
		finalErr = runErr
	case runErr != nil:
		finalErr = fmt.Errorf("agy %s step failed: %w", spec.Stage, runErr)
	case parseErr != nil:
		finalErr = fmt.Errorf("agy %s output: %w", spec.Stage, parseErr)
	case strings.EqualFold(parsed.Status, "ERROR") && isAgyAuthErrorMessage(parsed.Error):
		authFailed = true
		outParsed = parsed
		finalErr = errors.New(parsed.Error)
	case strings.EqualFold(parsed.Status, "ERROR"):
		outParsed = parsed
		finalErr = fmt.Errorf("agy %s returned error: %s", spec.Stage, parsed.Error)
	default:
		outParsed = parsed
	}

	recordAgyAttemptTelemetry(ctx, rt, agyTelemetryEvent{
		Spec:       spec,
		Attempt:    attempt,
		StartTime:  startTime,
		EndTime:    endTime,
		Result:     res,
		Stdout:     stdout,
		Parsed:     parsed,
		AttemptErr: finalErr,
	})

	if authFailed {
		return res, outParsed, true, nil
	}
	return res, outParsed, false, finalErr
}

func escalateAuthGate(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	restoreState string,
) error {
	rt = rt.withLinearFor(in.SkipLinear || state.SkipLinear)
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

func (rt devFlowRuntime) renderPrompt(name prompts.Name, data any) (string, error) {
	if rt.prompts == nil {
		return "", fmt.Errorf("prompt renderer is not configured (needed for %q)", name)
	}
	return rt.prompts.Render(name, data)
}

func (s devFlowState) proposerPromptData(feedback string) prompts.ProposerData {
	s.ensureOpenSpecDefaults()
	return prompts.ProposerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		Repo:             s.Repo,
		BaseBranch:       s.BaseBranch,
		ProposalBranch:   s.ProposalBranch,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
		CodeRunner:       s.CodeRunner,
		VerifyCommand:    s.VerifyCommand,
		Feedback:         feedback,
	}
}

func (s devFlowState) proposalReviewerPromptData() prompts.ProposalReviewerData {
	s.ensureOpenSpecDefaults()
	return prompts.ProposalReviewerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		BaseBranch:       s.BaseBranch,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
	}
}

func (s devFlowState) designerPromptData(feedback string) prompts.DesignerData {
	s.ensureOpenSpecDefaults()
	return prompts.DesignerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		Repo:             s.Repo,
		BaseBranch:       s.BaseBranch,
		DesignBranch:     s.DesignBranch,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
		CodeRunner:       s.CodeRunner,
		VerifyCommand:    s.VerifyCommand,
		Feedback:         feedback,
	}
}

func (s devFlowState) designReviewerPromptData() prompts.DesignReviewerData {
	s.ensureOpenSpecDefaults()
	return prompts.DesignReviewerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		BaseBranch:       s.BaseBranch,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
	}
}

func (s devFlowState) specTasksPromptData(feedback string) prompts.SpecTasksData {
	s.ensureOpenSpecDefaults()
	return prompts.SpecTasksData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		Repo:             s.Repo,
		BaseBranch:       s.BaseBranch,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
		CodeRunner:       s.CodeRunner,
		VerifyCommand:    s.VerifyCommand,
		Feedback:         feedback,
	}
}

func (s devFlowState) specTasksReviewerPromptData() prompts.SpecTasksReviewerData {
	s.ensureOpenSpecDefaults()
	return prompts.SpecTasksReviewerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		BaseBranch:       s.BaseBranch,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
	}
}

func (s devFlowState) demoPlannerPromptData(feedback string) prompts.DemoPlannerData {
	s.ensureOpenSpecDefaults()
	return prompts.DemoPlannerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		Repo:             s.Repo,
		BaseBranch:       s.BaseBranch,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
		CodeRunner:       s.CodeRunner,
		Feedback:         feedback,
	}
}

func (s devFlowState) demoVerifierPromptData(cycle int) prompts.DemoVerifierData {
	s.ensureOpenSpecDefaults()
	return prompts.DemoVerifierData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		Repo:             s.Repo,
		Branch:           s.Branch,
		BaseBranch:       s.BaseBranch,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
		CodeRunner:       s.CodeRunner,
		Cycle:            cycle,
	}
}

func (s devFlowState) implementerPromptData(feedback string) prompts.ImplementerData {
	s.ensureOpenSpecDefaults()
	var demoPlanFile string
	if s.ChangeDir != "" {
		demoPlanFile = s.ChangeDir + "/demo-plan.md"
	}
	return prompts.ImplementerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
		DemoPlanFile:     demoPlanFile,
		CodeRunner:       s.CodeRunner,
		Feedback:         feedback,
		VerifyCommand:    s.VerifyCommand,
		Branch:           s.Branch,
		BaseBranch:       s.BaseBranch,
	}
}

func (s devFlowState) codeReviewerPromptData(cycle int) prompts.CodeReviewerData {
	s.ensureOpenSpecDefaults()
	return prompts.CodeReviewerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		Repo:             s.Repo,
		PRNumber:         s.PRNumber,
		PRURL:            s.PRURL,
		HeadSHA:          s.HeadSHA,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
		Branch:           s.Branch,
		BaseBranch:       s.BaseBranch,
		Cycle:            cycle,
	}
}

func (s devFlowState) archiverPromptData() prompts.ArchiverData {
	s.ensureOpenSpecDefaults()
	return prompts.ArchiverData{
		IssueID:    s.IssueID,
		Title:      s.Title,
		Repo:       s.Repo,
		PRURL:      s.PRURL,
		ChangeID:   s.ChangeID,
		ChangeDir:  s.ChangeDir,
		BaseBranch: s.BaseBranch,
	}
}

func (s devFlowState) ciFixerPromptData(summary, failingLogs, humanGuidance string) prompts.CIFixerData {
	s.ensureOpenSpecDefaults()
	return prompts.CIFixerData{
		IssueID:       s.IssueID,
		Title:         s.Title,
		ChangeID:      s.ChangeID,
		ChangeDir:     s.ChangeDir,
		Branch:        s.Branch,
		BaseBranch:    s.BaseBranch,
		HeadSHA:       s.HeadSHA,
		Summary:       summary,
		FailingLogs:   failingLogs,
		HumanGuidance: humanGuidance,
		VerifyCommand: s.VerifyCommand,
	}
}

func (s devFlowState) prFeedbackPromptData(prFeedback, reviewFeedback, demoFeedback string) prompts.PRFeedbackData {
	s.ensureOpenSpecDefaults()
	var demoPlanFile string
	if s.ChangeDir != "" {
		demoPlanFile = s.ChangeDir + "/demo-plan.md"
	}
	return prompts.PRFeedbackData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		ChangeID:         s.ChangeID,
		ChangeDir:        s.ChangeDir,
		DemoPlanFile:     demoPlanFile,
		CodeRunner:       s.CodeRunner,
		PRURL:            s.PRURL,
		Branch:           s.Branch,
		BaseBranch:       s.BaseBranch,
		PRFeedback:       prFeedback,
		ReviewFeedback:   reviewFeedback,
		DemoFeedback:     demoFeedback,
		VerifyCommand:    s.VerifyCommand,
	}
}
