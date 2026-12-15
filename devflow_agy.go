package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/cockpit"
	"hatchery/internal/jsonrepair"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
	"hatchery/internal/trajectory"
)

const (
	agyModePlan = "plan"
	agyModeAuto = "auto"

	reviewVerdictSchema = `{"type":"object","properties":{"verdict":{"type":"string","enum":["approve","revise"]},"summary":{"type":"string"},"feedback":{"type":"string"},"issues":{"type":"array","items":{"type":"string"}},"notes":{"type":"array","items":{"type":"string"}},"warnings":{"type":"array","items":{"type":"string"}},"findings":{"type":"array","items":{"type":"object","properties":{"category":{"type":"string"},"severity":{"type":"string"},"path":{"type":"string"},"line":{"type":"integer"},"title":{"type":"string"},"message":{"type":"string"}},"required":["message"]}}},"required":["verdict","summary"]}`

	authEscalationComment = "Sandboxed `agy` invocation failed due to missing or expired OAuth credentials.\n\n" +
		"To refresh the token from macOS, run:\n" +
		"```bash\n./deploy/sync-agy-oauth.sh\n```\n\n" +
		"Then reply `/resume auth` on this issue to retry from the last saved workspace (or `/abort auth` to stop)."

	meliousAuthEscalationComment = "Sandboxed `opencode` (Melious) invocation failed due to a missing, revoked, or unauthorized `MELIOUS_API_KEY` (HTTP 401/403).\n\n" +
		"On Linux (`homedesktop`), verify `/etc/hatchery/melious-api-key` (`0600`) and restart `hatchery-runner.service`:\n" +
		"```bash\nsudo systemctl restart hatchery-runner.service\n```\n\n" +
		"On macOS/iOS workers, update the `hatchery-melious` credential in macOS Keychain:\n" +
		"```bash\nsecurity add-generic-password -s hatchery-melious -a \"$USER\" -w '<key>' -U\n```\n\n" +
		"Then reply `/resume auth` on this issue to retry from the last saved workspace (or `/abort auth` to stop)."

	mobbinAuthEscalationComment = "Sandboxed `agy` invocation failed due to missing, expired, or revoked Mobbin MCP OAuth credentials.\n\n" +
		"Authorize a dedicated `Hatchery Runner` Mobbin OAuth session on `homedesktop` (separate from Antigravity Desktop so refresh tokens never collide) by running:\n" +
		"```bash\n./deploy/sync-mobbin-oauth.sh\n```\n\n" +
		"Then reply `/resume auth` on this issue to retry from the last saved workspace (or `/abort auth` to stop)."
)

var stageToModelRole = map[string]string{
	"propose":            models.RoleProposer,
	"proposal-review":    models.RoleProposalReviewer,
	"design":             models.RoleDesigner,
	"design-review":      models.RoleDesignReviewer,
	"specs-tasks":        models.RoleSpecTasks,
	"specs-tasks-review": models.RoleSpecTasksReviewer,
	"plan-demo":          models.RoleDemoPlanner,
	"implement":          models.RoleImplementer,
	"pr-feedback":        models.RoleImplementer,
	"resolve-conflict":   models.RoleImplementer,
	"code-review":        models.RoleCodeReviewer,
	"demo-verify":        models.RoleDemoVerifier,
	"openspec-archive":   models.RoleArchiver,
	"ci-fix":             models.RoleCIFixer,
	"reproduce":          models.RoleBugReproducer,
	"fix-bug":            models.RoleBugFixer,
	"explore":            models.RoleExploratoryTester,
	"verify-bug":         models.RoleBugVerifier,
	"propose-compound":   models.RoleCompounder,
}

type sandboxRunner interface {
	RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error)
	ReadLog(ctx context.Context, jobID, name string) (string, error)
}

type sandboxImageEnsurer interface {
	EnsureImage(ctx context.Context, workspaceJobID, repo, dockerfile string) (string, error)
}

type httpSandboxRunner struct {
	client    *http.Client
	image     string
	tenantEnv string
	publisher cockpitEventPublisher
	issueID   string
	repo      string
	phase     string
	modelsCfg models.Config
}

func (r httpSandboxRunner) withImage(image string) httpSandboxRunner {
	r.image = strings.TrimSpace(image)
	return r
}

func (r httpSandboxRunner) withTenantEnv(tenantEnv string) httpSandboxRunner {
	r.tenantEnv = strings.TrimSpace(tenantEnv)
	return r
}

func (r httpSandboxRunner) ProbeCompletedStep(ctx hatchet.Context, stage string, cycle int) (microvm.Result, bool) {
	return probeCompletedSandboxStep(ctx, r.client, stage, cycle)
}

func (r httpSandboxRunner) RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error) {
	if req.Image == "" && r.image != "" {
		req.Image = r.image
	}
	if strings.TrimSpace(req.TenantEnv) == "" {
		req.TenantEnv = resolveRunnerTenantEnv(r.tenantEnv)
	}
	if r.publisher != nil {
		stream := &sandboxStreamContext{
			accumulator: trajectory.NewStreamAccumulator("/work/workspace"),
			publisher:   r.publisher,
			runID:       safeWorkflowRunID(ctx, ""),
			issueID:     r.issueID,
			repo:        r.repo,
			phase:       cmp.Or(r.phase, phaseForStage("", stage)),
			stepID:      stage,
			stepTitle:   stepTitleForStage(stage),
			command:     req.Command,
			model:       req.Model,
			modelsCfg:   r.modelsCfg,
			slot:        sandboxSlotLinuxVM,
		}
		return executeSandboxStepWithStream(ctx, r.client, stage, cycle, req, stream)
	}
	return executeSandboxStep(ctx, r.client, stage, cycle, req)
}

func (r httpSandboxRunner) ReadLog(ctx context.Context, jobID, name string) (string, error) {
	return fetchSandboxLog(ctx, r.client, jobID, name, microvm.MaxLogBytes)
}

func (r httpSandboxRunner) EnsureImage(ctx context.Context, workspaceJobID, repo, dockerfile string) (string, error) {
	return ensureSandboxImage(ctx, r.client, workspaceJobID, repo, dockerfile)
}

const (
	macJobRegistryMaxEntries  = 2048
	macStreamTransferTimeout  = 2 * time.Minute
	macLogStreamReadTimeout   = 10 * time.Second
	macFreshStreamTopicWindow = 45 * time.Second
)

type plainContext struct {
	context.Context
}

// nonDurableContext strips any hatchet.Context / hatchet.DurableContext wrapper so
// ephemeral fallback RPCs (such as ios-read-log) never record phantom durable child
// nodes when a memoized durable task replays after its one-shot log stream was consumed.
func nonDurableContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	if hCtx, ok := ctx.(hatchet.Context); ok {
		if base := hCtx.GetContext(); base != nil {
			return plainContext{Context: base}
		}
	}
	return plainContext{Context: ctx}
}

func shouldRecordFreshMacLogTopics(res microvm.Result, now time.Time) bool {
	if res.FinishedAt == nil || res.FinishedAt.IsZero() {
		return true
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return now.Sub(*res.FinishedAt) <= macFreshStreamTopicWindow
}

type hatchetStreamTransport struct {
	client *hatchet.Client
}

func (t hatchetStreamTransport) Publish(ctx context.Context, topic string, message []byte) error {
	return t.client.Streams().Publish(ctx, topic, message)
}

func (t hatchetStreamTransport) Subscribe(ctx context.Context, topic string) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		for ev, err := range t.client.Streams().Subscribe(ctx, topic) {
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield(ev.Payload, nil) {
				return
			}
		}
	}
}

func (t hatchetStreamTransport) Reset(ctx context.Context, topic string) error {
	return t.client.Streams().Reset(ctx, topic)
}

type macStreamBundlePublisher interface {
	SupportsStreamBundles(workspaceJobID string) bool
	PublishStreamBundle(ctx context.Context, kind, targetDir string, tarGz []byte, maxBytes int64) (microvm.StreamBundle, error)
}

type macJobWorkerRegistry struct {
	mu            sync.RWMutex
	byJob         map[string]string
	logTopics     map[string]string
	streamSupport map[string]bool
}

func newMacJobWorkerRegistry() *macJobWorkerRegistry {
	return &macJobWorkerRegistry{
		byJob:         make(map[string]string),
		logTopics:     make(map[string]string),
		streamSupport: make(map[string]bool),
	}
}

func (reg *macJobWorkerRegistry) Record(jobID, workerID string) {
	if reg == nil {
		return
	}
	jobID = strings.TrimSpace(jobID)
	workerID = strings.TrimSpace(workerID)
	if jobID == "" || workerID == "" {
		return
	}
	reg.mu.Lock()
	if reg.byJob == nil || len(reg.byJob) >= macJobRegistryMaxEntries {
		reg.byJob = make(map[string]string)
	}
	reg.byJob[jobID] = workerID
	reg.mu.Unlock()
}

func (reg *macJobWorkerRegistry) Lookup(jobID string) string {
	if reg == nil {
		return ""
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return ""
	}
	reg.mu.RLock()
	workerID := reg.byJob[jobID]
	reg.mu.RUnlock()
	return workerID
}

func (reg *macJobWorkerRegistry) RecordLogTopic(jobID, name, topic string) {
	if reg == nil {
		return
	}
	jobID = strings.TrimSpace(jobID)
	name = strings.TrimSpace(name)
	topic = strings.TrimSpace(topic)
	if jobID == "" || name == "" || topic == "" {
		return
	}
	reg.mu.Lock()
	if reg.logTopics == nil || len(reg.logTopics) >= macJobRegistryMaxEntries {
		reg.logTopics = make(map[string]string)
	}
	reg.logTopics[jobID+":"+name] = topic
	reg.mu.Unlock()
}

func (reg *macJobWorkerRegistry) LookupLogTopic(jobID, name string) string {
	if reg == nil {
		return ""
	}
	jobID = strings.TrimSpace(jobID)
	name = strings.TrimSpace(name)
	if jobID == "" || name == "" {
		return ""
	}
	reg.mu.RLock()
	topic := reg.logTopics[jobID+":"+name]
	reg.mu.RUnlock()
	return topic
}

func (reg *macJobWorkerRegistry) RecordStreamSupport(jobID string, supported bool) {
	if reg == nil {
		return
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return
	}
	reg.mu.Lock()
	if reg.streamSupport == nil || len(reg.streamSupport) >= macJobRegistryMaxEntries {
		reg.streamSupport = make(map[string]bool)
	}
	reg.streamSupport[jobID] = supported
	reg.mu.Unlock()
}

func (reg *macJobWorkerRegistry) SupportsStreamTransfer(jobID string) bool {
	if reg == nil {
		return false
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return false
	}
	reg.mu.RLock()
	supported := reg.streamSupport[jobID]
	reg.mu.RUnlock()
	return supported
}

type hatchetMacSandboxRunner struct {
	client                *hatchet.Client
	streams               microvm.StreamTransport
	workers               *macJobWorkerRegistry
	cacheKey              string
	developerDir          string
	issueID               string
	repo                  string
	phase                 string
	gitRemote             string
	gitBranch             string
	gitBaseBranch         string
	gitCredential         string
	defaultWorkerID       string
	defaultStreamTransfer bool
}

func (r hatchetMacSandboxRunner) effectiveStreams() microvm.StreamTransport {
	if r.streams != nil {
		return r.streams
	}
	if r.client != nil {
		return hatchetStreamTransport{client: r.client}
	}
	return nil
}

func (r hatchetMacSandboxRunner) SupportsStreamBundles(workspaceJobID string) bool {
	if r.effectiveStreams() == nil {
		return false
	}
	if r.defaultStreamTransfer {
		return true
	}
	return r.workers != nil && r.workers.SupportsStreamTransfer(workspaceJobID)
}

func (r hatchetMacSandboxRunner) PublishStreamBundle(
	ctx context.Context,
	kind, targetDir string,
	tarGz []byte,
	maxBytes int64,
) (microvm.StreamBundle, error) {
	tr := r.effectiveStreams()
	if tr == nil {
		return microvm.StreamBundle{}, errors.New("macOS stream transport is not configured")
	}
	topic, err := microvm.BundleStreamTopic(kind, deterministicStreamBundleNonce(ctx, kind, targetDir, tarGz))
	if err != nil {
		return microvm.StreamBundle{}, err
	}
	bundle := microvm.StreamBundle{
		Kind:      kind,
		Topic:     topic,
		TargetDir: targetDir,
		MaxBytes:  maxBytes,
	}
	if err := microvm.ValidateStreamBundle(bundle); err != nil {
		return microvm.StreamBundle{}, err
	}
	pubCtx, cancel := context.WithTimeout(ctx, macStreamTransferTimeout)
	defer cancel()
	_ = tr.Reset(pubCtx, topic)
	if err := microvm.PublishStreamBytes(pubCtx, tr, topic, tarGz, false); err != nil {
		return microvm.StreamBundle{}, fmt.Errorf("publish %s stream bundle: %w", kind, err)
	}
	return bundle, nil
}

// deterministicStreamBundleNonce produces a replay-stable 32-hex-char nonce so Hatchet
// durable task replays pass identical StreamBundle topics to child ios-sandbox-job runs.
func deterministicStreamBundleNonce(ctx context.Context, kind, targetDir string, tarGz []byte) string {
	var runID string
	if hctx, ok := ctx.(hatchet.Context); ok {
		runID = safeWorkflowRunID(hctx, "")
	}
	h := sha256.New()
	_, _ = h.Write([]byte(strings.TrimSpace(runID)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(kind)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(targetDir)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(tarGz)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func (r hatchetMacSandboxRunner) withProjectContext(cacheKey, developerDir string) hatchetMacSandboxRunner {
	r.cacheKey = cacheKey
	r.developerDir = developerDir
	return r
}

func (r hatchetMacSandboxRunner) withGitFallback(remote, branch, baseBranch, credential string) hatchetMacSandboxRunner {
	r.gitRemote = strings.TrimSpace(remote)
	r.gitBranch = strings.TrimSpace(branch)
	r.gitBaseBranch = strings.TrimSpace(baseBranch)
	r.gitCredential = strings.TrimSpace(credential)
	return r
}

func (r hatchetMacSandboxRunner) withDurableWorkspaceHints(jobID, workerID string, streamSupported bool) hatchetMacSandboxRunner {
	r.defaultWorkerID = strings.TrimSpace(workerID)
	r.defaultStreamTransfer = streamSupported
	cleanJobID := strings.TrimSpace(jobID)
	if r.workers != nil && cleanJobID != "" {
		if r.defaultWorkerID != "" && r.workers.Lookup(cleanJobID) == "" {
			r.workers.Record(cleanJobID, r.defaultWorkerID)
		}
		if streamSupported {
			r.workers.RecordStreamSupport(cleanJobID, true)
		}
	}
	return r
}

func (r hatchetMacSandboxRunner) workerForJob(jobID string) string {
	if r.workers != nil {
		if w := r.workers.Lookup(jobID); w != "" {
			return w
		}
	}
	return r.defaultWorkerID
}

func (r hatchetMacSandboxRunner) recordJobWorker(jobID, workerID string) {
	if r.workers == nil {
		return
	}
	r.workers.Record(jobID, workerID)
}

func (r hatchetMacSandboxRunner) desiredSandboxLabels(resumeFrom string) map[string]*hatchet.DesiredWorkerLabel {
	if resumeFrom != "" {
		if w := r.workerForJob(resumeFrom); w != "" {
			return map[string]*hatchet.DesiredWorkerLabel{
				"worker_id": {Value: w, Required: false, Weight: 200},
				"tier":      {Value: "local", Required: false, Weight: 50},
			}
		}
	}
	return map[string]*hatchet.DesiredWorkerLabel{
		"tier": {Value: "local", Required: false, Weight: 100},
	}
}

func (r hatchetMacSandboxRunner) desiredReadLogLabels(jobID string) map[string]*hatchet.DesiredWorkerLabel {
	if w := r.workerForJob(jobID); w != "" {
		return map[string]*hatchet.DesiredWorkerLabel{
			"worker_id": {Value: w, Required: true, Weight: 100},
		}
	}
	return nil
}

func (r hatchetMacSandboxRunner) RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error) {
	if r.workers == nil {
		r.workers = newMacJobWorkerRegistry()
	}
	input := microvm.StepInput{
		Command:       req.Command,
		Bundle:        req.Bundle,
		ResumeFrom:    req.ResumeFrom,
		Stage:         stage,
		Cycle:         cycle,
		Model:         req.Model,
		Credentials:   req.Credentials,
		CacheKey:      r.cacheKey,
		DeveloperDir:  r.developerDir,
		ParentRunID:   safeWorkflowRunID(ctx, ""),
		IssueID:       r.issueID,
		Repo:          cmp.Or(r.repo, r.cacheKey),
		Phase:         cmp.Or(r.phase, phaseForStage("", stage)),
		GitRemote:     r.gitRemote,
		GitBranch:     r.gitBranch,
		GitBaseBranch: r.gitBaseBranch,
		GitCredential: r.gitCredential,
		StreamBundles: req.StreamBundles,
	}
	wr, err := r.client.Run(
		ctx,
		"ios-sandbox-job",
		input,
		hatchet.WithDesiredWorkerLabels(r.desiredSandboxLabels(req.ResumeFrom)),
	)
	if err != nil {
		return microvm.Result{}, err
	}
	var res microvm.Result
	if err := wr.TaskOutput("ios-sandbox-job").Into(&res); err != nil {
		return microvm.Result{}, fmt.Errorf("decode ios-sandbox-job result: %w", err)
	}
	if res.ID != "" {
		if res.WorkerID != "" {
			r.recordJobWorker(res.ID, res.WorkerID)
		}
		r.workers.RecordStreamSupport(res.ID, res.StreamTransferSupported)
		if shouldRecordFreshMacLogTopics(res, time.Now().UTC()) {
			r.workers.RecordLogTopic(res.ID, "stdout.log", res.StdoutStreamTopic)
			r.workers.RecordLogTopic(res.ID, "stderr.log", res.StderrStreamTopic)
		}
	}
	return res, nil
}

func (r hatchetMacSandboxRunner) ReadLog(ctx context.Context, jobID, name string) (string, error) {
	rpcCtx := nonDurableContext(ctx)
	if topic := r.workers.LookupLogTopic(jobID, name); topic != "" {
		if tr := r.effectiveStreams(); tr != nil {
			readCtx, cancel := context.WithTimeout(rpcCtx, macLogStreamReadTimeout)
			raw, err := microvm.ReadStreamBytes(readCtx, tr, topic, microvm.MacMaxLogBytes)
			cancel()
			if err == nil {
				return string(raw), nil
			}
		}
	}
	if r.client == nil {
		return "", errors.New("macOS Hatchet client is not configured for ios-read-log fallback")
	}
	return readChunkedMacLog(rpcCtx, func(chunkCtx context.Context, input microvm.LogReadInput) (microvm.LogReadResult, error) {
		var opts []hatchet.RunOptFunc
		if labels := r.desiredReadLogLabels(input.JobID); len(labels) > 0 {
			opts = append(opts, hatchet.WithDesiredWorkerLabels(labels))
		}
		wr, err := r.client.Run(nonDurableContext(chunkCtx), "ios-read-log", input, opts...)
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
	Credentials   []string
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
	StreamBundles []microvm.StreamBundle
}

type preparedAgentStep struct {
	Runner     string
	Credential string
	Model      string
	Command    string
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

const reviewResolutionAutoApprovedMinor = "auto_approved_minor_ignored"

type reviewVerdict struct {
	Verdict           string          `json:"verdict"`
	Summary           string          `json:"summary"`
	Feedback          string          `json:"feedback,omitempty"`
	Issues            []string        `json:"issues,omitempty"`
	Notes             []string        `json:"notes,omitempty"`
	Warnings          []string        `json:"warnings,omitempty"`
	Findings          []reviewFinding `json:"findings,omitempty"`
	Resolution        string          `json:"-"`
	IgnoredRationales []string        `json:"-"`
}

type classifiedReviewFindings struct {
	Blocking    []reviewFinding
	NonBlocking []reviewFinding
}

func isNonBlockingSeverity(severity string) bool {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "minor", "low", "info", "nit", "suggestion":
		return true
	default:
		return false
	}
}

// classifyReviewFindings partitions structured findings into blocking
// (critical, high, major, medium, or unlabelled/malformed) vs non-blocking
// (minor, low, info, nit, suggestion) buckets.
func classifyReviewFindings(verdict reviewVerdict) classifiedReviewFindings {
	var out classifiedReviewFindings
	for _, f := range verdict.Findings {
		if strings.TrimSpace(f.Message) != "" && isNonBlockingSeverity(f.Severity) {
			out.NonBlocking = append(out.NonBlocking, f)
		} else {
			out.Blocking = append(out.Blocking, f)
		}
	}
	return out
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

func appendOpenCodeJSONContract(prompt, jsonSchema string) string {
	schema := strings.TrimSpace(jsonSchema)
	if schema == "" {
		return prompt
	}
	return strings.TrimRight(prompt, "\n") + "\n\n" +
		"## Required JSON Output Contract\n" +
		"Your final assistant message MUST be a single valid JSON object conforming strictly to the following JSON Schema.\n" +
		"Do NOT wrap the JSON in markdown code fences and do NOT include any prose, commentary, or explanation before or after the JSON object.\n" +
		"Escape every literal backslash inside JSON string values as \\\\ (for example, write \\\\[ and \\\\d, never \\[ or \\d).\n\n" +
		schema + "\n"
}

func buildOpenCodeCommand(prompt, mode, jsonSchema string) string {
	effectivePrompt := appendOpenCodeJSONContract(prompt, jsonSchema)
	promptB64 := base64.StdEncoding.EncodeToString([]byte(effectivePrompt))
	isReadOnly := strings.TrimSpace(mode) == agyModePlan

	parts := []string{
		"set -eu",
		`prompt_file="${TMPDIR:-/work/.hatchery}/hatchery-prompt.txt"`,
		`mkdir -p "$(dirname "$prompt_file")"`,
		fmt.Sprintf(`printf '%%s' %s | base64 -d > "$prompt_file"`, shellQuote(promptB64)),
	}
	if isReadOnly {
		parts = append(parts,
			`hatchery_ro_before=""`,
			`if command -v git >/dev/null 2>&1 && git rev-parse --is-inside-work-tree >/dev/null 2>&1; then hatchery_ro_before="$(git diff HEAD -- . ':!.hatchery' 2>/dev/null | git hash-object --stdin || true)"; fi`,
		)
	}
	parts = append(parts, `set -- run --standalone --format json --auto --archived`)
	if isReadOnly {
		parts = append(parts, `set -- "$@" --agent reviewer`)
	}
	parts = append(parts,
		`if [ -n "${HATCHERY_MODEL:-}" ]; then set -- "$@" --model "$HATCHERY_MODEL"; fi`,
		`opencode "$@" "$(cat "$prompt_file")"`,
	)
	if isReadOnly {
		parts = append(parts,
			`if [ -n "$hatchery_ro_before" ]; then hatchery_ro_after="$(git diff HEAD -- . ':!.hatchery' 2>/dev/null | git hash-object --stdin || true)"; if [ "$hatchery_ro_after" != "$hatchery_ro_before" ]; then echo "read-only reviewer step mutated tracked workspace files" >&2; exit 1; fi; fi`,
		)
	}
	return strings.Join(parts, "\n")
}

func roleForStepSpec(spec agyStepSpec) string {
	stage := strings.TrimSpace(spec.Stage)
	if stage == "code-review" && strings.TrimSpace(spec.Workflow) == "bug-flow" {
		return models.RoleBugReviewer
	}
	if role, ok := stageToModelRole[stage]; ok {
		return role
	}
	return models.RoleImplementer
}

func prepareAgentStep(rt devFlowRuntime, spec agyStepSpec) (preparedAgentStep, error) {
	if strings.TrimSpace(spec.Model) == "" {
		return preparedAgentStep{
			Runner:     models.RunnerAgy,
			Credential: microvm.CredentialAgy,
			Command:    buildAgyCommand(spec.Prompt, spec.Mode, spec.JSONSchema),
		}, nil
	}

	rm, err := rt.resolveExecutionModel(roleForStepSpec(spec), spec.Model)
	if err != nil {
		return preparedAgentStep{}, err
	}

	switch rm.Runner {
	case models.RunnerAgy:
		return preparedAgentStep{
			Runner:     models.RunnerAgy,
			Credential: cmp.Or(rm.Credential, microvm.CredentialAgy),
			Model:      rm.Slug,
			Command:    buildAgyCommand(spec.Prompt, spec.Mode, spec.JSONSchema),
		}, nil
	case models.RunnerOpenCode:
		return preparedAgentStep{
			Runner:     models.RunnerOpenCode,
			Credential: cmp.Or(rm.Credential, microvm.CredentialMelious),
			Model:      rm.ID,
			Command:    buildOpenCodeCommand(spec.Prompt, spec.Mode, spec.JSONSchema),
		}, nil
	default:
		return preparedAgentStep{}, fmt.Errorf("unsupported agent runner %q for model %q", rm.Runner, spec.Model)
	}
}

func mergeStepCredentials(primary string, extra []string) []string {
	creds := make([]string, 0, 1+len(extra))
	if trimmed := strings.TrimSpace(primary); trimmed != "" {
		creds = append(creds, trimmed)
	}
	for _, c := range extra {
		trimmed := strings.TrimSpace(c)
		if trimmed != "" && !slices.Contains(creds, trimmed) {
			creds = append(creds, trimmed)
		}
	}
	return creds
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

const (
	approvedDesignDirPath  = ".hatchery/design/approved"
	approvedDesignPartFile = approvedDesignDirPath + "/.bundle.b64.part"
)

func buildMaterializeApprovedDesignCommand(cleanBundleB64 string) string {
	trimmedB64 := strings.TrimSpace(cleanBundleB64)
	walkthroughPath := approvedDesignDirPath + "/" + designWalkthroughFile
	lines := []string{
		"set -eu",
		excludeHatcheryDirLine(),
		`pre_status=$(git status --porcelain)`,
		`tmp_tar="${TMPDIR:-/tmp}/hatchery-approved-design-$$.tar.gz"`,
		`trap 'rm -f "$tmp_tar"' EXIT`,
		fmt.Sprintf(`rm -rf %s && mkdir -p %s`, shellQuote(approvedDesignDirPath), shellQuote(approvedDesignDirPath)),
		`base64 -d <<'HATCHERY_APPROVED_DESIGN_EOF' > "$tmp_tar"`,
		trimmedB64,
		`HATCHERY_APPROVED_DESIGN_EOF`,
		fmt.Sprintf(`tar -xzf "$tmp_tar" -C %s`, shellQuote(approvedDesignDirPath)),
		fmt.Sprintf(`if [ ! -s %s ]; then echo "approved design materialization missing %s" >&2; exit 1; fi`, shellQuote(walkthroughPath), walkthroughPath),
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]; then echo "approved design materialization modified tracked git status:" >&2; printf '%s\n' "$post_status" >&2; exit 1; fi`,
	}
	return strings.Join(lines, "\n")
}

func buildMaterializeApprovedDesignChunkStartCommand(chunk string) string {
	lines := []string{
		"set -eu",
		excludeHatcheryDirLine(),
		`pre_status=$(git status --porcelain)`,
		fmt.Sprintf(`rm -rf %s && mkdir -p %s`, shellQuote(approvedDesignDirPath), shellQuote(approvedDesignDirPath)),
		fmt.Sprintf(`cat <<'HATCHERY_APPROVED_DESIGN_EOF' > %s`, shellQuote(approvedDesignPartFile)),
		chunk,
		`HATCHERY_APPROVED_DESIGN_EOF`,
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]; then echo "approved design materialization modified tracked git status:" >&2; printf '%s\n' "$post_status" >&2; exit 1; fi`,
	}
	return strings.Join(lines, "\n")
}

func buildMaterializeApprovedDesignChunkAppendCommand(chunk string) string {
	lines := []string{
		"set -eu",
		fmt.Sprintf(`cat <<'HATCHERY_APPROVED_DESIGN_EOF' >> %s`, shellQuote(approvedDesignPartFile)),
		chunk,
		`HATCHERY_APPROVED_DESIGN_EOF`,
	}
	return strings.Join(lines, "\n")
}

func buildMaterializeApprovedDesignChunkFinishCommand(chunk string) string {
	walkthroughPath := approvedDesignDirPath + "/" + designWalkthroughFile
	lines := []string{
		"set -eu",
		`pre_status=$(git status --porcelain)`,
		`tmp_tar="${TMPDIR:-/tmp}/hatchery-approved-design-$$.tar.gz"`,
		fmt.Sprintf(`part_file=%s`, shellQuote(approvedDesignPartFile)),
		`trap 'rm -f "$tmp_tar" "$part_file"' EXIT`,
		fmt.Sprintf(`cat <<'HATCHERY_APPROVED_DESIGN_EOF' >> %s`, shellQuote(approvedDesignPartFile)),
		chunk,
		`HATCHERY_APPROVED_DESIGN_EOF`,
		fmt.Sprintf(`tr -d '\r\n' < %s | base64 -d > "$tmp_tar"`, shellQuote(approvedDesignPartFile)),
		fmt.Sprintf(`rm -f %s`, shellQuote(approvedDesignPartFile)),
		fmt.Sprintf(`tar -xzf "$tmp_tar" -C %s`, shellQuote(approvedDesignDirPath)),
		fmt.Sprintf(`if [ ! -s %s ]; then echo "approved design materialization missing %s" >&2; exit 1; fi`, shellQuote(walkthroughPath), walkthroughPath),
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]; then echo "approved design materialization modified tracked git status:" >&2; printf '%s\n' "$post_status" >&2; exit 1; fi`,
	}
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

func scopedOpenSpecChangeDir(changeID, fallbackIssueID string) (string, bool) {
	id := strings.TrimSpace(changeID)
	if id == "" {
		id = openSpecChangeID(fallbackIssueID)
	}
	if id == "" || id == "." || id == ".." || id == "archive" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return "", false
	}
	return openSpecChangeDir(id), true
}

func scopedOpenSpecSyncLines(baseBranch, targetBranch, changeDir string, hasChangeDir, excludeHatchery bool) []string {
	lines := []string{
		"set -eu",
		`carry_dir="${TMPDIR:-/tmp}/hatchery-openspec-carry-$$"`,
		`carry_cfg="${TMPDIR:-/tmp}/hatchery-openspec-config-$$.yaml"`,
		`rm -rf "$carry_dir" "$carry_cfg"`,
		`trap 'rm -rf "$carry_dir" "$carry_cfg"' EXIT`,
	}
	if hasChangeDir {
		lines = append(lines,
			fmt.Sprintf(`if [ -d %s ]; then mkdir -p "$carry_dir" && cp -a %s "$carry_dir/"; fi`,
				shellQuote(changeDir), shellQuote(changeDir+"/.")),
		)
	}
	lines = append(lines,
		`if [ -f openspec/config.yaml ]; then cp -a openspec/config.yaml "$carry_cfg"; fi`,
		fmt.Sprintf("git fetch origin %s", shellQuote(baseBranch)),
		"git reset --hard",
		"git clean -fd",
		fmt.Sprintf("git checkout -B %s %s", shellQuote(targetBranch), shellQuote("origin/"+baseBranch)),
	)
	if excludeHatchery {
		lines = append(lines, excludeHatcheryDirLine())
	}
	if hasChangeDir {
		lines = append(lines,
			fmt.Sprintf(`if [ -d "$carry_dir" ]; then mkdir -p %s && cp -a "$carry_dir/." %s && rm -rf "$carry_dir"; fi`,
				shellQuote(changeDir), shellQuote(changeDir+"/")),
		)
	}
	lines = append(lines,
		`if [ ! -f openspec/config.yaml ]; then if [ -f "$carry_cfg" ]; then mkdir -p openspec && cp -a "$carry_cfg" openspec/config.yaml; fi; fi`,
		`rm -f "$carry_cfg"`,
	)
	return lines
}

func buildSyncOpenSpecBranchCommand(baseBranch, nextBranch, changeID string) string {
	changeDir, hasChangeDir := scopedOpenSpecChangeDir(changeID, "")
	lines := scopedOpenSpecSyncLines(baseBranch, nextBranch, changeDir, hasChangeDir, false)
	lines = append(lines, `printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`)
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

func buildOpenPRPushCommand(baseBranch, branch, issueID, title, changeID string) string {
	msg := fmt.Sprintf("chore(%s): add OpenSpec specs and tasks for %s", issueID, title)
	changeDir, hasChangeDir := scopedOpenSpecChangeDir(changeID, issueID)
	lines := scopedOpenSpecSyncLines(baseBranch, branch, changeDir, hasChangeDir, true)
	if hasChangeDir {
		quotedDir := shellQuote(changeDir)
		lines = append(lines, fmt.Sprintf(`if [ -d %s ]; then git add -- %s; fi`, quotedDir, quotedDir))
	}
	lines = append(lines,
		`if [ -f openspec/config.yaml ]; then git add -- openspec/config.yaml; fi`,
		fmt.Sprintf(`if ! git diff --cached --quiet; then git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf(`if [ "$(git rev-list --count %s..HEAD)" -eq 0 ]; then git commit --allow-empty -m %s; fi`,
			shellQuote("origin/"+baseBranch), shellQuote(msg)),
		fmt.Sprintf("git push -u origin %s", shellQuote(branch)),
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
	)
	return strings.Join(lines, "\n")
}

func buildPushPRCommand(branch, issueID, title string) string {
	msg := fmt.Sprintf("feat(%s): %s", issueID, title)
	lines := []string{
		"set -eu",
		fmt.Sprintf("git checkout %s", shellQuote(branch)),
		excludeHatcheryDirLine(),
		`git rm -rf --cached --ignore-unmatch .hatchery >/dev/null 2>&1 || true`,
		`prev_sha=$(git rev-parse HEAD)`,
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A -- . ':!.hatchery' && git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf("git push origin %s", shellQuote(branch)),
		`new_sha=$(git rev-parse HEAD)`,
		`printf 'HEAD_SHA=%s\n' "$new_sha"`,
		`if [ "$prev_sha" != "$new_sha" ]; then printf 'CHANGED_FILES=%s\n' "$(git diff --name-only "$prev_sha" "$new_sha" | tr '\n' ',')"; fi`,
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
		`prev_sha=$(git rev-parse HEAD)`,
		fmt.Sprintf(`if [ -n "$(git status --porcelain)" ]; then git add -A -- . ':!.hatchery' && git commit -m %s; fi`, shellQuote(msg)),
		fmt.Sprintf("git push origin %s", shellQuote(branch)),
		`new_sha=$(git rev-parse HEAD)`,
		`printf 'HEAD_SHA=%s\n' "$new_sha"`,
		`if [ "$prev_sha" != "$new_sha" ]; then printf 'CHANGED_FILES=%s\n' "$(git diff --name-only "$prev_sha" "$new_sha" | tr '\n' ',')"; fi`,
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

func parseChangedFiles(stdout string) []string {
	var files []string
	for line := range strings.SplitSeq(stdout, "\n") {
		raw, ok := strings.CutPrefix(strings.TrimSpace(line), "CHANGED_FILES=")
		if !ok {
			continue
		}
		for item := range strings.SplitSeq(raw, ",") {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				files = append(files, trimmed)
			}
		}
	}
	return files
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

	if parsed, ok := parseOpenCodeOutput(trimmed); ok {
		return parsed, nil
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

func parseOpenCodeOutput(trimmed string) (agyJSONOutput, bool) {
	traj := trajectory.Parse(trimmed)
	if traj.AgentName != models.RunnerOpenCode || traj.Result == nil {
		return agyJSONOutput{}, false
	}
	return agyJSONOutput{
		ConversationID:   traj.Result.ConversationID,
		Status:           strings.ToUpper(strings.TrimSpace(traj.Result.Status)),
		Response:         traj.Result.Response,
		StructuredOutput: traj.Result.StructuredOutput,
		Error:            traj.Result.Error,
		DurationSeconds:  traj.Result.DurationSeconds,
		NumTurns:         traj.Result.NumTurns,
		Usage:            traj.Result.Usage,
		FinishedReason:   traj.Result.FinishedReason,
	}, true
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
		if proseVerdict, ok := parseProseReviewVerdict(cleaned); ok {
			return normalizeReviewVerdict(proseVerdict)
		}
		return reviewVerdict{}, err
	}
	return normalizeReviewVerdict(verdict)
}

func normalizeReviewVerdict(verdict reviewVerdict) (reviewVerdict, error) {
	verdict.Verdict = strings.ToLower(strings.TrimSpace(verdict.Verdict))
	if verdict.Verdict != "approve" && verdict.Verdict != "revise" {
		return reviewVerdict{}, fmt.Errorf("invalid reviewer verdict %q (want approve or revise)", verdict.Verdict)
	}
	verdict.Summary = strings.TrimSpace(verdict.Summary)
	verdict.Feedback = strings.TrimSpace(verdict.Feedback)
	verdict.Notes = trimNonEmptyStrings(verdict.Notes)
	verdict.Warnings = trimNonEmptyStrings(verdict.Warnings)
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

var (
	proseExplicitReviseRe = regexp.MustCompile(
		`(?i)(?:\b(?:final|overall|coordinated)\s+)?\bverdict\b[^.\n]{0,40}?\b(?:is|=|:|->|as)\s*["'` + "`" + `*]*\s*(?:revise|needs[\s_-]*revision|request[\s_-]*changes|changes[\s_-]*requested|reject(?:ed)?)\b|` +
			`\*\*verdict:?\*\*\s*["'` + "`" + `*]*\s*(?:revise|needs[\s_-]*revision|request[\s_-]*changes|changes[\s_-]*requested|reject(?:ed)?)\b|` +
			`\bverdict\s*[:=-]\s*["'` + "`" + `*]*\s*(?:revise|needs[\s_-]*revision|request[\s_-]*changes|changes[\s_-]*requested|reject(?:ed)?)\b|` +
			`\bgates\s+the\s+(?:merge|pr|stage|review|approval)\s+as\s*["'` + "`" + `*]*\s*(?:revise|blocked|reject(?:ed)?)\b|` +
			`\b(?:decision|outcome|recommendation)\s*(?:is|=|:)\s*["'` + "`" + `*]*\s*(?:revise|request[\s_-]*changes|changes[\s_-]*requested)\b`,
	)
	proseExplicitApproveRe = regexp.MustCompile(
		`(?i)(?:\b(?:final|overall|coordinated)\s+)?\bverdict\b[^.\n]{0,40}?\b(?:is|=|:|->|as)\s*["'` + "`" + `*]*\s*approve(?:d)?\b|` +
			`\*\*verdict:?\*\*\s*["'` + "`" + `*]*\s*approve(?:d)?\b|` +
			`\bverdict\s*[:=-]\s*["'` + "`" + `*]*\s*approve(?:d)?\b|` +
			`\bgates\s+the\s+(?:merge|pr|stage|review|approval)\s+as\s*["'` + "`" + `*]*\s*approve(?:d)?\b|` +
			`\b(?:decision|outcome|recommendation)\s*(?:is|=|:)\s*["'` + "`" + `*]*\s*approve(?:d)?\b`,
	)
	proseReviewContextRe = regexp.MustCompile(
		`(?i)\b(?:review\s+(?:pass(?:es)?|dimensions?)|openspec\s+compliance|code\s+quality|security\s+(?:pass|sub-?agents?)|demo\s+verif(?:y|ier|ication)|blocking\s+findings?|key\s+synthesis|synthesizing\s+the\s+(?:final|coordinated|overall)\s+verdict|sub-?agents?\s+(?:have\s+)?(?:reported|completed|confirmed))\b`,
	)
	proseNegatedDefectRe = regexp.MustCompile(
		`(?i)\b(?:(?:no|zero|0|without(?:\s+any)?)\s+(?:(?:blocking|critical|high[- ]severity|medium(?:\s+correctness)?)\s+)?(?:defects?|findings?|issues?|bugs?|divergences?|regressions?|violations?)|(?:only\s+)?(?:non-blocking|low(?:-severity)?|minor|cosmetic)\s+(?:polish\s+|hardening\s+)?(?:items?|notes?|findings?|issues?|suggestions?)|regression\s+tests?|(?:crash(?:\s+and)?\s+)?fail(?:s|ed)?\s+on\s+(?:the\s+)?(?:old|unpatched|pre-fix|baseline|prior)\s+code)\b`,
	)
	proseBlockingDefectRe = regexp.MustCompile(
		`(?i)\b(?:(?:blocking|critical|high[- ]severity|medium(?:\s+correctness)?)\s+(?:defects?|findings?|issues?|bugs?|divergences?)|gates\s+the\s+merge|must\s+be\s+fixed\s+before|requires?\s+revision|needs?\s+revision|cannot\s+approve|do\s+not\s+approve)\b`,
	)
	proseCleanPassRe = regexp.MustCompile(
		`(?i)\b(?:(?:no|zero)\s+blocking\s+(?:findings?|issues?|defects?)|(?:found\s+)?only\s+(?:non-blocking|low(?:-severity)?|minor)\s+(?:polish\s+|hardening\s+)?(?:items?|notes?|findings?|issues?)|all\s+(?:three\s+)?(?:review\s+(?:passes|dimensions)|checks|criteria)\s+(?:pass(?:ed)?|are\s+(?:green|complete(?:\s+and\s+consistent)?)|succeeded)|ready\s+(?:to|for)\s+(?:merge|human\s+review|approval))\b`,
	)
	proseAnyDefectWordRe = regexp.MustCompile(
		`(?i)\b(?:revise|defects?|bugs?|regressions?|divergences?|violations?|broken|failed|missing|blocking\s+issues?)\b`,
	)
)

func parseProseReviewVerdict(cleaned string) (reviewVerdict, bool) {
	trimmed := strings.TrimSpace(cleaned)
	if len(trimmed) < 24 || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return reviewVerdict{}, false
	}
	decision, ok := classifyProseReviewDecision(trimmed)
	if !ok {
		return reviewVerdict{}, false
	}
	summary := extractProseReviewSummary(trimmed)
	var issues []string
	if decision == "revise" {
		issues = extractProseReviewIssues(trimmed, summary)
	}
	return reviewVerdict{
		Verdict:  decision,
		Summary:  summary,
		Feedback: trimmed,
		Issues:   issues,
	}, true
}

func classifyProseReviewDecision(trimmed string) (string, bool) {
	scrubbed := proseNegatedDefectRe.ReplaceAllString(trimmed, " ")
	if proseExplicitReviseRe.MatchString(trimmed) {
		return "revise", true
	}
	if proseExplicitApproveRe.MatchString(trimmed) {
		if proseBlockingDefectRe.MatchString(scrubbed) {
			return "revise", true
		}
		return "approve", true
	}
	if !proseReviewContextRe.MatchString(trimmed) {
		return "", false
	}
	if proseBlockingDefectRe.MatchString(scrubbed) {
		return "revise", true
	}
	if proseCleanPassRe.MatchString(trimmed) && !proseAnyDefectWordRe.MatchString(scrubbed) {
		return "approve", true
	}
	return "", false
}

func extractProseReviewSummary(trimmed string) string {
	var paragraphs []string
	for block := range strings.SplitSeq(trimmed, "\n\n") {
		if p := collapseWhitespace(block); p != "" {
			paragraphs = append(paragraphs, p)
		}
	}
	chosen := collapseWhitespace(trimmed)
	for _, p := range paragraphs {
		lower := strings.ToLower(p)
		if strings.HasPrefix(lower, "key synthesis:") || strings.HasPrefix(lower, "summary:") || strings.HasPrefix(lower, "overall:") {
			chosen = strings.TrimSpace(p[strings.IndexByte(p, ':')+1:])
			break
		}
	}
	if chosen == collapseWhitespace(trimmed) && len(paragraphs) > 0 {
		chosen = paragraphs[len(paragraphs)-1]
	}
	return truncateText(chosen, 240)
}

func extractProseReviewIssues(trimmed, fallbackSummary string) []string {
	var bullets []string
	for rawLine := range strings.SplitSeq(trimmed, "\n") {
		line := strings.TrimSpace(rawLine)
		for _, prefix := range []string{"- ", "* "} {
			if item, ok := strings.CutPrefix(line, prefix); ok {
				if clean := strings.TrimSpace(item); clean != "" {
					bullets = append(bullets, clean)
				}
			}
		}
	}
	if len(bullets) > 0 {
		return bullets
	}
	if fallbackSummary != "" {
		return []string{fallbackSummary}
	}
	return nil
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func unmarshalReviewVerdict(cleaned string) (reviewVerdict, error) {
	verdict, err := unmarshalJSONObjectWithFallback(cleaned, func(v reviewVerdict) bool {
		return strings.TrimSpace(v.Verdict) != ""
	})
	if err != nil {
		return reviewVerdict{}, fmt.Errorf("parse reviewer verdict JSON: %w", err)
	}
	return verdict, nil
}

func trimNonEmptyStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	var out []string
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func unmarshalJSONObjectWithFallback[T any](cleaned string, valid func(T) bool) (T, error) {
	var direct T
	directErr := unmarshalJSONCandidate(cleaned, &direct)
	if directErr == nil {
		return direct, nil
	}
	if candidate, ok := unmarshalFencedJSON(cleaned, valid); ok {
		return candidate, nil
	}
	for _, rawLine := range slices.Backward(strings.Split(cleaned, "\n")) {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var candidate T
		if err := unmarshalJSONCandidate(line, &candidate); err == nil && valid(candidate) {
			return candidate, nil
		}
	}
	if candidate, ok := unmarshalEmbeddedJSONObject(cleaned, valid); ok {
		return candidate, nil
	}
	var zero T
	return zero, directErr
}

func unmarshalJSONCandidate[T any](raw string, dst *T) error {
	return jsonrepair.Unmarshal(raw, dst)
}

func repairInvalidJSONStringEscapes(s string) string {
	return jsonrepair.Repair(s)
}

func unmarshalFencedJSON[T any](text string, valid func(T) bool) (T, bool) {
	var (
		best  T
		found bool
	)
	rest := text
	for {
		_, afterOpen, ok := strings.Cut(rest, "```")
		if !ok {
			break
		}
		_, body, ok := strings.Cut(afterOpen, "\n")
		if !ok {
			break
		}
		inner, remaining, ok := strings.Cut(body, "```")
		if !ok {
			break
		}
		var candidate T
		if err := unmarshalJSONCandidate(strings.TrimSpace(inner), &candidate); err == nil && valid(candidate) {
			best = candidate
			found = true
		}
		rest = remaining
	}
	return best, found
}

func unmarshalEmbeddedJSONObject[T any](text string, valid func(T) bool) (T, bool) {
	var (
		best  T
		found bool
	)
	for i := 0; i < len(text); i++ {
		if text[i] != '{' {
			continue
		}
		raw, advance, ok := decodeEmbeddedJSONRaw(text[i:])
		if !ok {
			continue
		}
		var candidate T
		if err := json.Unmarshal(raw, &candidate); err == nil && valid(candidate) {
			best = candidate
			found = true
		}
		if advance > 0 {
			i += advance
		}
	}
	return best, found
}

func decodeEmbeddedJSONRaw(text string) (json.RawMessage, int, bool) {
	return jsonrepair.DecodeLeadingObject(text)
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

func isMeliousAuthFailure(res microvm.Result, stdout, stderr string, runErr error) bool {
	if isSandboxPreconditionFailed(runErr) {
		return true
	}
	if runErr != nil && isMeliousAuthErrorMessage(runErr.Error()) {
		return true
	}
	if parsed, err := parseAgyOutput(stdout); err == nil {
		if strings.EqualFold(parsed.Status, "ERROR") && isMeliousAuthErrorMessage(parsed.Error) {
			return true
		}
	}
	return isMeliousAuthErrorMessage(stderr) || isMeliousAuthErrorMessage(res.Error)
}

func isMeliousAuthErrorMessage(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	if lower == "" {
		return false
	}
	if isAgyAuthErrorMessage(lower) {
		return true
	}
	for _, needle := range []string{
		"unauthorized",
		"forbidden",
		"invalid api key",
		"invalid_api_key",
		"incorrect api key",
		"missing api key",
		"melious_api_key",
		"melious-api-key",
		"melious credential not found",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return hasHTTPAuthStatusCode(lower)
}

func hasHTTPAuthStatusCode(lower string) bool {
	if !strings.Contains(lower, "401") && !strings.Contains(lower, "403") {
		return false
	}
	for _, ctxWord := range []string{
		"http",
		"api",
		"auth",
		"key",
		"token",
		"melious",
		"credential",
		"permission",
		"denied",
		"error 401",
		"error 403",
		"statuscode",
		"status_code",
	} {
		if strings.Contains(lower, ctxWord) {
			return true
		}
	}
	return false
}

type stepAuthFailure uint8

const (
	stepAuthFailureNone stepAuthFailure = iota
	stepAuthFailureRunner
	stepAuthFailureMobbin
)

func shouldAttachMobbinCredential(state *devFlowState, stage, runner string) bool {
	if state == nil || !state.HasIOSMobbinUIDesign() {
		return false
	}
	if cmp.Or(strings.TrimSpace(runner), models.RunnerAgy) != models.RunnerAgy {
		return false
	}
	switch strings.TrimSpace(stage) {
	case "propose", "design", "pr-feedback":
		return true
	default:
		return false
	}
}

func isMobbinAuthFailure(
	creds []string,
	res microvm.Result,
	stdout, stderr string,
	parsed agyJSONOutput,
	runErr error,
) bool {
	if !slices.Contains(creds, microvm.CredentialMobbin) {
		return false
	}
	if runErr != nil {
		lowerErr := strings.ToLower(runErr.Error())
		if isSandboxPreconditionFailed(runErr) && strings.Contains(lowerErr, "mobbin") {
			return true
		}
		if strings.Contains(lowerErr, "mobbin credential not found") || hasMobbinAuthText(lowerErr) {
			return true
		}
	}
	return slices.ContainsFunc([]string{stdout, stderr, res.Error, parsed.Error, parsed.Response}, hasMobbinAuthText)
}

func hasMobbinAuthText(msg string) bool {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return false
	}
	lower := strings.ReplaceAll(strings.ToLower(trimmed), "\u2019", "'")
	for _, needle := range []string{
		"mobbin mcp isn't working",
		"mobbin mcp isn't connected",
		"refresh_token_already_used",
		"invalid refresh token",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	if !strings.Contains(lower, "api.mobbin.com/mcp") {
		return false
	}
	for _, authNeedle := range []string{
		"oauth2: cannot fetch token",
		"401",
		"403",
		"unauthorized",
	} {
		if strings.Contains(lower, authNeedle) {
			return true
		}
	}
	return false
}

func mobbinAuthFailureError(stage string) error {
	return fmt.Errorf("mobbin MCP %s authentication failed (run ./deploy/sync-mobbin-oauth.sh to authorize a dedicated Hatchery Runner Mobbin OAuth session on homedesktop)", stage)
}

func isStepAuthFailure(runner string, res microvm.Result, stdout, stderr string, runErr error) bool {
	if runner == models.RunnerOpenCode {
		return isMeliousAuthFailure(res, stdout, stderr, runErr)
	}
	return isAgyAuthFailure(res, stdout, stderr, runErr)
}

func isStepAuthErrorMessage(runner, msg string) bool {
	if runner == models.RunnerOpenCode {
		return isMeliousAuthErrorMessage(msg)
	}
	return isAgyAuthErrorMessage(msg)
}

func authFailureError(runner, stage string) error {
	if runner == models.RunnerOpenCode {
		return fmt.Errorf("opencode %s authentication failed (verify /etc/hatchery/melious-api-key on hatchery-runner.service or macOS Keychain hatchery-melious)", stage)
	}
	return fmt.Errorf("agy %s authentication failed (refresh token via ./deploy/sync-agy-oauth.sh)", stage)
}

func authEscalationMessage(runner string) string {
	if runner == models.RunnerOpenCode {
		return meliousAuthEscalationComment
	}
	return authEscalationComment
}

func stepAuthFailureError(authFailure stepAuthFailure, runner, stage string) error {
	if authFailure == stepAuthFailureMobbin {
		return mobbinAuthFailureError(stage)
	}
	return authFailureError(runner, stage)
}

func stepAuthEscalationComment(authFailure stepAuthFailure, runner string) string {
	if authFailure == stepAuthFailureMobbin {
		return mobbinAuthEscalationComment
	}
	return authEscalationMessage(runner)
}

func runAgyStepWithAuthEscalation(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	spec agyStepSpec,
) (microvm.Result, agyJSONOutput, error) {
	spec = applyStateDefaultsToStepSpec(state, spec)
	if spec.PromptSHA256 == "" {
		spec.PromptSHA256 = rt.promptTemplateSHA256(spec.PromptName, spec.Prompt)
	}
	prep, err := prepareAgentStep(rt, spec)
	if err != nil {
		return microvm.Result{}, agyJSONOutput{}, err
	}
	if shouldAttachMobbinCredential(state, spec.Stage, prep.Runner) && !slices.Contains(spec.Credentials, microvm.CredentialMobbin) {
		spec.Credentials = slices.Concat(spec.Credentials, []string{microvm.CredentialMobbin})
	}

	for attempt := 0; ; attempt++ {
		res, parsed, authFailure, err := executeAgentAttemptWithAuth(ctx, rt, spec, prep, attempt)
		if authFailure == stepAuthFailureNone {
			return res, parsed, err
		}
		if res.ID != "" && res.StreamBundlesApplied {
			spec.ResumeFrom = res.ID
			spec.StreamBundles = nil
		}
		if !in.WaitForHuman {
			return res, parsed, stepAuthFailureError(authFailure, prep.Runner, spec.Stage)
		}
		comment := stepAuthEscalationComment(authFailure, prep.Runner)
		phase := phaseForStage(spec.Workflow, spec.Stage)
		reason := "OAuth Expired"
		if authFailure == stepAuthFailureMobbin {
			reason = "Mobbin OAuth Expired"
		}
		rt.emitNeedsHumanWaiting(ctx, state.IssueID, phase, spec.Stage, reason)
		if escErr := escalateAuthGateWithComment(ctx, rt, in, state, spec.RestoreState, comment); escErr != nil {
			return res, parsed, escErr
		}
		rt.emitPhaseTransition(ctx, state.IssueID, phase, "running", stepTitleForStage(spec.Stage), spec.Stage, "")
	}
}

func applyStateDefaultsToStepSpec(state *devFlowState, spec agyStepSpec) agyStepSpec {
	if state == nil {
		return spec
	}
	if spec.IssueID == "" {
		spec.IssueID = state.IssueID
	}
	if spec.Repo == "" {
		spec.Repo = state.Repo
	}
	if spec.Image == "" {
		spec.Image = state.effectiveRootfsImage()
	}
	return spec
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
	prep, err := prepareAgentStep(rt, spec)
	if err != nil {
		return microvm.Result{}, agyJSONOutput{}, err
	}
	res, parsed, authFailure, err := executeAgentAttemptWithAuth(ctx, rt, spec, prep, 0)
	if authFailure == stepAuthFailureMobbin {
		return res, parsed, mobbinAuthFailureError(spec.Stage)
	}
	if authFailure != stepAuthFailureNone {
		return res, parsed, authFailureError(prep.Runner, spec.Stage)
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
	prep, err := prepareAgentStep(rt, spec)
	if err != nil {
		return microvm.Result{}, agyJSONOutput{}, false, err
	}
	if strings.TrimSpace(cmd) != "" {
		prep.Command = cmd
	}
	return executeAgentAttempt(ctx, rt, spec, prep, attempt)
}

func executeAgentAttempt(
	ctx hatchet.Context,
	rt devFlowRuntime,
	spec agyStepSpec,
	prep preparedAgentStep,
	attempt int,
) (microvm.Result, agyJSONOutput, bool, error) {
	res, parsed, authFailure, err := executeAgentAttemptWithAuth(ctx, rt, spec, prep, attempt)
	return res, parsed, authFailure != stepAuthFailureNone, err
}

func executeAgentAttemptWithAuth(
	ctx hatchet.Context,
	rt devFlowRuntime,
	spec agyStepSpec,
	prep preparedAgentStep,
	attempt int,
) (microvm.Result, agyJSONOutput, stepAuthFailure, error) {
	stage := spec.Stage
	if attempt > 0 {
		stage = fmt.Sprintf("%s-a%d", spec.Stage, attempt)
	}
	runnerLabel := cmp.Or(prep.Runner, models.RunnerAgy)
	req := microvm.Request{
		Command:       prep.Command,
		ResumeFrom:    spec.ResumeFrom,
		Image:         spec.Image,
		Model:         prep.Model,
		Credentials:   mergeStepCredentials(prep.Credential, spec.Credentials),
		StreamBundles: spec.StreamBundles,
	}
	phase := phaseForStage(spec.Workflow, spec.Stage)
	stepRT := rt.withSandboxStream(spec.IssueID, spec.Repo, phase)
	stepRT.emitLedgerStep(ctx, spec.IssueID, cockpit.LedgerStepPayload{
		Phase:  phase,
		StepID: spec.Stage,
		Title:  stepTitleForStage(spec.Stage),
		State:  "running",
		Model:  cmp.Or(prep.Model, spec.Model),
	})
	startTime := time.Now().UTC()
	res, runErr := stepRT.sandbox.RunStep(ctx, stage, spec.Cycle, req)
	stdout, stderr := readFullStepLogs(ctx, stepRT.sandbox, res)
	endTime := time.Now().UTC()

	parsed, parseErr := parseAgyOutput(stdout)
	outParsed, authFailure, finalErr := classifyAgentAttemptOutcome(
		runnerLabel, spec.Stage, req.Credentials, res, stdout, stderr, parsed, runErr, parseErr,
	)

	telemetrySpec := spec
	if prep.Model != "" {
		telemetrySpec.Model = prep.Model
	}
	recordAgyAttemptTelemetry(ctx, rt, agyTelemetryEvent{
		Spec:       telemetrySpec,
		Runner:     runnerLabel,
		Attempt:    attempt,
		StartTime:  startTime,
		EndTime:    endTime,
		Result:     res,
		Stdout:     stdout,
		Parsed:     parsed,
		AttemptErr: finalErr,
	})

	if authFailure != stepAuthFailureNone {
		return res, outParsed, authFailure, nil
	}
	return res, outParsed, stepAuthFailureNone, finalErr
}

func classifyAgentAttemptOutcome(
	runnerLabel, stage string,
	creds []string,
	res microvm.Result,
	stdout, stderr string,
	parsed agyJSONOutput,
	runErr, parseErr error,
) (agyJSONOutput, stepAuthFailure, error) {
	switch {
	case isMobbinAuthFailure(creds, res, stdout, stderr, parsed, runErr):
		err := runErr
		if err == nil {
			err = mobbinAuthFailureError(stage)
		}
		return parsed, stepAuthFailureMobbin, err
	case runErr != nil && isStepAuthFailure(runnerLabel, res, stdout, stderr, runErr):
		return agyJSONOutput{}, stepAuthFailureRunner, runErr
	case runErr != nil:
		if detail := formatAgentStepFailureDetail(parsed, stderr); detail != "" {
			return agyJSONOutput{}, stepAuthFailureNone, fmt.Errorf("%s %s step failed: %s (%w)", runnerLabel, stage, detail, runErr)
		}
		return agyJSONOutput{}, stepAuthFailureNone, fmt.Errorf("%s %s step failed: %w", runnerLabel, stage, runErr)
	case parseErr != nil:
		return agyJSONOutput{}, stepAuthFailureNone, fmt.Errorf("%s %s output: %w", runnerLabel, stage, parseErr)
	case strings.EqualFold(parsed.Status, "ERROR") && isStepAuthErrorMessage(runnerLabel, parsed.Error):
		return parsed, stepAuthFailureRunner, errors.New(parsed.Error)
	case strings.EqualFold(parsed.Status, "ERROR"):
		return parsed, stepAuthFailureNone, fmt.Errorf("%s %s returned error: %s", runnerLabel, stage, parsed.Error)
	default:
		return parsed, stepAuthFailureNone, nil
	}
}

func formatAgentStepFailureDetail(parsed agyJSONOutput, stderr string) string {
	if msg := strings.TrimSpace(trajectory.Sanitize(parsed.Error)); msg != "" {
		return truncateText(msg, 320)
	}
	if errTail := strings.TrimSpace(trajectory.Sanitize(stderr)); errTail != "" {
		return "stderr: " + truncateText(errTail, 320)
	}
	return ""
}

func escalateAuthGate(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	restoreState string,
) error {
	return escalateAuthGateWithComment(ctx, rt, in, state, restoreState, authEscalationComment)
}

func escalateAuthGateWithComment(
	ctx hatchet.DurableContext,
	rt devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	restoreState, comment string,
) error {
	rt = rt.withLinearFor(in.SkipLinear || state.SkipLinear)
	if err := rt.moveLinear(ctx, state.IssueID, "Needs Human", "Hatchery", comment); err != nil {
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
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		Repo:               s.Repo,
		BaseBranch:         s.BaseBranch,
		ProposalBranch:     s.ProposalBranch,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		CodeRunner:         s.CodeRunner,
		VerifyCommand:      s.VerifyCommand,
		Feedback:           feedback,
		IOSUIDesignEnabled: s.HasIOSMobbinUIDesign(),
		DesignSystemPath:   s.UIDesign.DesignSystemPath,
		ScreensPath:        s.UIDesign.ScreensPath,
		MobbinCollections:  slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:     s.UIDesign.EffectiveViewport(),
	}
}

func (s devFlowState) proposalReviewerPromptData() prompts.ProposalReviewerData {
	s.ensureOpenSpecDefaults()
	return prompts.ProposalReviewerData{
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		BaseBranch:         s.BaseBranch,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		IOSUIDesignEnabled: s.HasIOSMobbinUIDesign(),
		DesignSystemPath:   s.UIDesign.DesignSystemPath,
		ScreensPath:        s.UIDesign.ScreensPath,
		MobbinCollections:  slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:     s.UIDesign.EffectiveViewport(),
	}
}

func (s devFlowState) designerPromptData(feedback string) prompts.DesignerData {
	s.ensureOpenSpecDefaults()
	return prompts.DesignerData{
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		Repo:               s.Repo,
		BaseBranch:         s.BaseBranch,
		DesignBranch:       s.DesignBranch,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		CodeRunner:         s.CodeRunner,
		VerifyCommand:      s.VerifyCommand,
		Feedback:           feedback,
		IOSUIDesignEnabled: s.HasIOSMobbinUIDesign(),
		DesignSystemPath:   s.UIDesign.DesignSystemPath,
		ScreensPath:        s.UIDesign.ScreensPath,
		MobbinCollections:  slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:     s.UIDesign.EffectiveViewport(),
		ProposalHumanNotes: s.ProposalHumanNotes,
	}
}

func (s devFlowState) designReviewerPromptData() prompts.DesignReviewerData {
	s.ensureOpenSpecDefaults()
	return prompts.DesignReviewerData{
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		BaseBranch:         s.BaseBranch,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		IOSUIDesignEnabled: s.HasIOSMobbinUIDesign(),
		DesignSystemPath:   s.UIDesign.DesignSystemPath,
		ScreensPath:        s.UIDesign.ScreensPath,
		MobbinCollections:  slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:     s.UIDesign.EffectiveViewport(),
		ProposalHumanNotes: s.ProposalHumanNotes,
	}
}

func (s devFlowState) specTasksPromptData(feedback string) prompts.SpecTasksData {
	s.ensureOpenSpecDefaults()
	return prompts.SpecTasksData{
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		Repo:               s.Repo,
		BaseBranch:         s.BaseBranch,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		CodeRunner:         s.CodeRunner,
		VerifyCommand:      s.VerifyCommand,
		Feedback:           feedback,
		IOSUIDesignEnabled: s.HasIOSMobbinUIDesign(),
		DesignSystemPath:   s.UIDesign.DesignSystemPath,
		ScreensPath:        s.UIDesign.ScreensPath,
		MobbinCollections:  slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:     s.UIDesign.EffectiveViewport(),
		ProposalHumanNotes: s.ProposalHumanNotes,
	}
}

func (s devFlowState) specTasksReviewerPromptData() prompts.SpecTasksReviewerData {
	s.ensureOpenSpecDefaults()
	return prompts.SpecTasksReviewerData{
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		BaseBranch:         s.BaseBranch,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		IOSUIDesignEnabled: s.HasIOSMobbinUIDesign(),
		DesignSystemPath:   s.UIDesign.DesignSystemPath,
		ScreensPath:        s.UIDesign.ScreensPath,
		MobbinCollections:  slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:     s.UIDesign.EffectiveViewport(),
		ProposalHumanNotes: s.ProposalHumanNotes,
	}
}

func (s devFlowState) demoPlannerPromptData(feedback string) prompts.DemoPlannerData {
	s.ensureOpenSpecDefaults()
	return prompts.DemoPlannerData{
		IssueID:                  s.IssueID,
		Title:                    s.Title,
		IssueDescription:         s.IssueDescription,
		IssueComments:            s.IssueComments,
		IssueLinks:               s.IssueLinks,
		Repo:                     s.Repo,
		BaseBranch:               s.BaseBranch,
		ChangeID:                 s.ChangeID,
		ChangeDir:                s.ChangeDir,
		CodeRunner:               s.CodeRunner,
		Feedback:                 feedback,
		IOSUIDesignEnabled:       s.HasIOSMobbinUIDesign(),
		DesignSystemPath:         s.UIDesign.DesignSystemPath,
		MobbinCollections:        slices.Clone(s.UIDesign.MobbinCollections),
		HasApprovedDesignMockups: s.HasApprovedDesignMockups,
	}
}

func (s devFlowState) demoVerifierPromptData(cycle int) prompts.DemoVerifierData {
	s.ensureOpenSpecDefaults()
	return prompts.DemoVerifierData{
		IssueID:                  s.IssueID,
		Title:                    s.Title,
		IssueDescription:         s.IssueDescription,
		IssueComments:            s.IssueComments,
		IssueLinks:               s.IssueLinks,
		Repo:                     s.Repo,
		Branch:                   s.Branch,
		BaseBranch:               s.BaseBranch,
		ChangeID:                 s.ChangeID,
		ChangeDir:                s.ChangeDir,
		CodeRunner:               s.CodeRunner,
		Cycle:                    cycle,
		IOSUIDesignEnabled:       s.HasIOSMobbinUIDesign(),
		DesignSystemPath:         s.UIDesign.DesignSystemPath,
		MobbinCollections:        slices.Clone(s.UIDesign.MobbinCollections),
		HasApprovedDesignMockups: s.HasApprovedDesignMockups,
	}
}

func (s devFlowState) implementerPromptData(feedback string) prompts.ImplementerData {
	s.ensureOpenSpecDefaults()
	var demoPlanFile string
	if s.ChangeDir != "" {
		demoPlanFile = s.ChangeDir + "/demo-plan.md"
	}
	return prompts.ImplementerData{
		IssueID:                  s.IssueID,
		Title:                    s.Title,
		IssueDescription:         s.IssueDescription,
		IssueComments:            s.IssueComments,
		IssueLinks:               s.IssueLinks,
		ChangeID:                 s.ChangeID,
		ChangeDir:                s.ChangeDir,
		DemoPlanFile:             demoPlanFile,
		CodeRunner:               s.CodeRunner,
		Feedback:                 feedback,
		VerifyCommand:            s.VerifyCommand,
		Branch:                   s.Branch,
		BaseBranch:               s.BaseBranch,
		IOSUIDesignEnabled:       s.HasIOSMobbinUIDesign(),
		DesignSystemPath:         s.UIDesign.DesignSystemPath,
		MobbinCollections:        slices.Clone(s.UIDesign.MobbinCollections),
		HasApprovedDesignMockups: s.HasApprovedDesignMockups,
	}
}

func (s devFlowState) codeReviewerPromptData(cycle int) prompts.CodeReviewerData {
	s.ensureOpenSpecDefaults()
	return prompts.CodeReviewerData{
		IssueID:          s.IssueID,
		Title:            s.Title,
		IssueDescription: s.IssueDescription,
		IssueComments:    s.IssueComments,
		IssueLinks:       s.IssueLinks,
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
		IssueID:                  s.IssueID,
		Title:                    s.Title,
		IssueDescription:         s.IssueDescription,
		IssueComments:            s.IssueComments,
		IssueLinks:               s.IssueLinks,
		ChangeID:                 s.ChangeID,
		ChangeDir:                s.ChangeDir,
		DemoPlanFile:             demoPlanFile,
		CodeRunner:               s.CodeRunner,
		PRURL:                    s.PRURL,
		Branch:                   s.Branch,
		BaseBranch:               s.BaseBranch,
		PRFeedback:               prFeedback,
		ReviewFeedback:           reviewFeedback,
		DemoFeedback:             demoFeedback,
		VerifyCommand:            s.VerifyCommand,
		IOSUIDesignEnabled:       s.HasIOSMobbinUIDesign(),
		DesignSystemPath:         s.UIDesign.DesignSystemPath,
		MobbinCollections:        slices.Clone(s.UIDesign.MobbinCollections),
		HasApprovedDesignMockups: s.HasApprovedDesignMockups,
	}
}
