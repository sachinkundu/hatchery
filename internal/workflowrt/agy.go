package workflowrt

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
	"hatchery/internal/gitctrl"
	"hatchery/internal/jsonrepair"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
	"hatchery/internal/trajectory"
)

const (
	AgyModePlan = "plan"
	AgyModeAuto = "auto"

	ReviewVerdictSchema = `{"type":"object","properties":{"verdict":{"type":"string","enum":["approve","revise"]},"summary":{"type":"string"},"feedback":{"type":"string"},"issues":{"type":"array","items":{"type":"string"}},"notes":{"type":"array","items":{"type":"string"}},"warnings":{"type":"array","items":{"type":"string"}},"findings":{"type":"array","items":{"type":"object","properties":{"category":{"type":"string"},"severity":{"type":"string"},"path":{"type":"string"},"line":{"type":"integer"},"title":{"type":"string"},"message":{"type":"string"}},"required":["message"]}}},"required":["verdict","summary"]}`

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

type SandboxRunner interface {
	RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error)
	ReadLog(ctx context.Context, jobID, name string) (string, error)
}

type SandboxImageEnsurer interface {
	EnsureImage(ctx context.Context, workspaceJobID, repo, dockerfile string) (string, error)
}

type HTTPSandboxRunner struct {
	Client    *http.Client
	image     string
	TenantEnv string
	publisher CockpitEventPublisher
	issueID   string
	repo      string
	phase     string
	modelsCfg models.Config
}

func (r HTTPSandboxRunner) withImage(image string) HTTPSandboxRunner {
	r.image = strings.TrimSpace(image)
	return r
}

func (r HTTPSandboxRunner) withTenantEnv(tenantEnv string) HTTPSandboxRunner {
	r.TenantEnv = strings.TrimSpace(tenantEnv)
	return r
}

func (r HTTPSandboxRunner) ProbeCompletedStep(ctx hatchet.Context, stage string, cycle int) (microvm.Result, bool) {
	return probeCompletedSandboxStep(ctx, r.Client, stage, cycle)
}

func (r HTTPSandboxRunner) RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error) {
	if req.Image == "" && r.image != "" {
		req.Image = r.image
	}
	if strings.TrimSpace(req.TenantEnv) == "" {
		req.TenantEnv = resolveRunnerTenantEnv(r.TenantEnv)
	}
	if r.publisher != nil {
		stream := &SandboxStreamContext{
			accumulator: trajectory.NewStreamAccumulator("/work/workspace"),
			publisher:   r.publisher,
			runID:       SafeWorkflowRunID(ctx, ""),
			issueID:     r.issueID,
			repo:        r.repo,
			phase:       cmp.Or(r.phase, PhaseForStage("", stage)),
			stepID:      stage,
			stepTitle:   StepTitleForStage(stage),
			command:     req.Command,
			model:       req.Model,
			modelsCfg:   r.modelsCfg,
			slot:        SandboxSlotLinuxVM,
		}
		return ExecuteSandboxStepWithStream(ctx, r.Client, stage, cycle, req, stream)
	}
	return ExecuteSandboxStep(ctx, r.Client, stage, cycle, req)
}

func (r HTTPSandboxRunner) ReadLog(ctx context.Context, jobID, name string) (string, error) {
	return fetchSandboxLog(ctx, r.Client, jobID, name, microvm.MaxLogBytes)
}

func (r HTTPSandboxRunner) EnsureImage(ctx context.Context, workspaceJobID, repo, dockerfile string) (string, error) {
	return ensureSandboxImage(ctx, r.Client, workspaceJobID, repo, dockerfile)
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

// NonDurableContext strips any hatchet.Context / hatchet.DurableContext wrapper so
// ephemeral fallback RPCs (such as ios-read-log) never record phantom durable child
// nodes when a memoized durable task replays after its one-shot log stream was consumed.
func NonDurableContext(ctx context.Context) context.Context {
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

func ShouldRecordFreshMacLogTopics(res microvm.Result, now time.Time) bool {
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

type MacStreamBundlePublisher interface {
	SupportsStreamBundles(workspaceJobID string) bool
	PublishStreamBundle(ctx context.Context, kind, targetDir string, tarGz []byte, maxBytes int64) (microvm.StreamBundle, error)
}

type MacJobWorkerRegistry struct {
	mu            sync.RWMutex
	byJob         map[string]string
	logTopics     map[string]string
	streamSupport map[string]bool
}

func NewMacJobWorkerRegistry() *MacJobWorkerRegistry {
	return &MacJobWorkerRegistry{
		byJob:         make(map[string]string),
		logTopics:     make(map[string]string),
		streamSupport: make(map[string]bool),
	}
}

func (reg *MacJobWorkerRegistry) Record(jobID, workerID string) {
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

func (reg *MacJobWorkerRegistry) Lookup(jobID string) string {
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

func (reg *MacJobWorkerRegistry) RecordLogTopic(jobID, name, topic string) {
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

func (reg *MacJobWorkerRegistry) LookupLogTopic(jobID, name string) string {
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

func (reg *MacJobWorkerRegistry) RecordStreamSupport(jobID string, supported bool) {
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

func (reg *MacJobWorkerRegistry) SupportsStreamTransfer(jobID string) bool {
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

type HatchetMacSandboxRunner struct {
	client                *hatchet.Client
	runStepFunc           func(ctx context.Context, workflowName string, input microvm.StepInput, opts ...hatchet.RunOptFunc) (microvm.Result, error)
	Streams               microvm.StreamTransport
	Workers               *MacJobWorkerRegistry
	cacheKey              string
	developerDir          string
	issueID               string
	repo                  string
	phase                 string
	gitRemote             string
	gitBranch             string
	gitBaseBranch         string
	GitCredential         string
	defaultWorkerID       string
	defaultStreamTransfer bool
}

func (r HatchetMacSandboxRunner) effectiveStreams() microvm.StreamTransport {
	if r.Streams != nil {
		return r.Streams
	}
	if r.client != nil {
		return hatchetStreamTransport{client: r.client}
	}
	return nil
}

func (r HatchetMacSandboxRunner) SupportsStreamBundles(workspaceJobID string) bool {
	if r.effectiveStreams() == nil {
		return false
	}
	if r.defaultStreamTransfer {
		return true
	}
	return r.Workers != nil && r.Workers.SupportsStreamTransfer(workspaceJobID)
}

func (r HatchetMacSandboxRunner) PublishStreamBundle(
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
		runID = SafeWorkflowRunID(hctx, "")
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

func (r HatchetMacSandboxRunner) withProjectContext(cacheKey, developerDir string) HatchetMacSandboxRunner {
	r.cacheKey = cacheKey
	r.developerDir = developerDir
	return r
}

func (r HatchetMacSandboxRunner) withGitFallback(remote, branch, baseBranch, credential string) HatchetMacSandboxRunner {
	r.gitRemote = strings.TrimSpace(remote)
	r.gitBranch = strings.TrimSpace(branch)
	r.gitBaseBranch = strings.TrimSpace(baseBranch)
	r.GitCredential = strings.TrimSpace(credential)
	return r
}

func (r HatchetMacSandboxRunner) withDurableWorkspaceHints(jobID, workerID string, streamSupported bool) HatchetMacSandboxRunner {
	r.defaultWorkerID = strings.TrimSpace(workerID)
	r.defaultStreamTransfer = streamSupported
	cleanJobID := strings.TrimSpace(jobID)
	if r.Workers != nil && cleanJobID != "" {
		if r.defaultWorkerID != "" && r.Workers.Lookup(cleanJobID) == "" {
			r.Workers.Record(cleanJobID, r.defaultWorkerID)
		}
		if streamSupported {
			r.Workers.RecordStreamSupport(cleanJobID, true)
		}
	}
	return r
}

func (r HatchetMacSandboxRunner) workerForJob(jobID string) string {
	if r.Workers != nil {
		if w := r.Workers.Lookup(jobID); w != "" {
			return w
		}
	}
	return r.defaultWorkerID
}

func (r HatchetMacSandboxRunner) recordJobWorker(jobID, workerID string) {
	if r.Workers == nil {
		return
	}
	r.Workers.Record(jobID, workerID)
}

func (r HatchetMacSandboxRunner) DesiredSandboxLabels(resumeFrom string) map[string]*hatchet.DesiredWorkerLabel {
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

func (r HatchetMacSandboxRunner) DesiredReadLogLabels(jobID string) map[string]*hatchet.DesiredWorkerLabel {
	if w := r.workerForJob(jobID); w != "" {
		return map[string]*hatchet.DesiredWorkerLabel{
			"worker_id": {Value: w, Required: true, Weight: 100},
		}
	}
	return nil
}

func (r HatchetMacSandboxRunner) RunStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error) {
	if r.Workers == nil {
		r.Workers = NewMacJobWorkerRegistry()
	}
	input := microvm.StepInput{
		Command:         req.Command,
		Bundle:          req.Bundle,
		ResumeFrom:      req.ResumeFrom,
		Stage:           stage,
		Cycle:           cycle,
		Model:           req.Model,
		Credentials:     req.Credentials,
		CacheKey:        r.cacheKey,
		DeveloperDir:    r.developerDir,
		ParentRunID:     SafeWorkflowRunID(ctx, ""),
		IssueID:         r.issueID,
		Repo:            cmp.Or(r.repo, r.cacheKey),
		Phase:           cmp.Or(r.phase, PhaseForStage("", stage)),
		GitRemote:       r.gitRemote,
		GitBranch:       r.gitBranch,
		GitBaseBranch:   r.gitBaseBranch,
		GitCredential:   r.GitCredential,
		StreamBundles:   req.StreamBundles,
		EnableCodeGraph: req.EnableCodeGraph,
	}
	// Strip hatchet.DurableContext so ios-sandbox-job executes outside the parent task's
	// positional durable replay log (matching HTTPSandboxRunner on Firecracker and ios-read-log).
	// External-state-driven replays in pr-review/ci-and-fix/code-review skip completed steps on
	// wakeup after DURABLE_EVICTED; recording durable child nodes causes Hatchet non-determinism
	// errors whenever post-eviction auto-rebase or PR feedback spawns a new ios-sandbox-job.
	runCtx := NonDurableContext(ctx)
	opts := []hatchet.RunOptFunc{
		hatchet.WithDesiredWorkerLabels(r.DesiredSandboxLabels(req.ResumeFrom)),
	}
	var (
		res microvm.Result
		err error
	)
	if r.runStepFunc != nil {
		res, err = r.runStepFunc(runCtx, "ios-sandbox-job", input, opts...)
	} else {
		var wr *hatchet.WorkflowResult
		wr, err = r.client.Run(runCtx, "ios-sandbox-job", input, opts...)
		if err == nil {
			if decErr := wr.TaskOutput("ios-sandbox-job").Into(&res); decErr != nil {
				return microvm.Result{}, fmt.Errorf("decode ios-sandbox-job result: %w", decErr)
			}
		}
	}
	if err != nil {
		return microvm.Result{}, err
	}
	if res.ID != "" {
		if res.WorkerID != "" {
			r.recordJobWorker(res.ID, res.WorkerID)
		}
		r.Workers.RecordStreamSupport(res.ID, res.StreamTransferSupported)
		if ShouldRecordFreshMacLogTopics(res, time.Now().UTC()) {
			r.Workers.RecordLogTopic(res.ID, "stdout.log", res.StdoutStreamTopic)
			r.Workers.RecordLogTopic(res.ID, "stderr.log", res.StderrStreamTopic)
		}
	}
	return res, nil
}

func (r HatchetMacSandboxRunner) ReadLog(ctx context.Context, jobID, name string) (string, error) {
	rpcCtx := NonDurableContext(ctx)
	if topic := r.Workers.LookupLogTopic(jobID, name); topic != "" {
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
	return ReadChunkedMacLog(rpcCtx, func(chunkCtx context.Context, input microvm.LogReadInput) (microvm.LogReadResult, error) {
		var opts []hatchet.RunOptFunc
		if labels := r.DesiredReadLogLabels(input.JobID); len(labels) > 0 {
			opts = append(opts, hatchet.WithDesiredWorkerLabels(labels))
		}
		wr, err := r.client.Run(NonDurableContext(chunkCtx), "ios-read-log", input, opts...)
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

func ReadChunkedMacLog(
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

type AgyStepSpec struct {
	Workflow        string
	Stage           string
	Cycle           int
	Model           string
	Mode            string
	Credentials     []string
	PromptName      prompts.Name
	PromptSHA256    string
	Prompt          string
	JSONSchema      string
	ResumeFrom      string
	Image           string
	RestoreState    string
	IssueID         string
	Repo            string
	WorkflowRunID   string
	StreamBundles   []microvm.StreamBundle
	EnableCodeGraph bool
}

type PreparedAgentStep struct {
	Runner     string
	Credential string
	Model      string
	Command    string
}

type AgyJSONOutput struct {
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

type AgyStreamResultLine struct {
	Event  string         `json:"event"`
	Result *AgyJSONOutput `json:"result"`
}

type ReviewFinding struct {
	Category string `json:"category,omitempty"`
	Severity string `json:"severity,omitempty"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Title    string `json:"title,omitempty"`
	Message  string `json:"message"`
}

const ReviewResolutionAutoApprovedMinor = "auto_approved_minor_ignored"

type ReviewVerdict struct {
	Verdict           string          `json:"verdict"`
	Summary           string          `json:"summary"`
	Feedback          string          `json:"feedback,omitempty"`
	Issues            []string        `json:"issues,omitempty"`
	Notes             []string        `json:"notes,omitempty"`
	Warnings          []string        `json:"warnings,omitempty"`
	Findings          []ReviewFinding `json:"findings,omitempty"`
	Resolution        string          `json:"-"`
	IgnoredRationales []string        `json:"-"`
}

type ClassifiedReviewFindings struct {
	Blocking    []ReviewFinding
	NonBlocking []ReviewFinding
}

func IsNonBlockingSeverity(severity string) bool {
	return isNonBlockingSeverityForPolicy(severity, DefaultReviewPolicy())
}

// ClassifyReviewFindings partitions structured findings into blocking
// (critical, high, major, or unlabelled/malformed) vs non-blocking
// (medium, minor, low, info, nit, suggestion) buckets.
func ClassifyReviewFindings(verdict ReviewVerdict) ClassifiedReviewFindings {
	return ClassifyReviewFindingsWithPolicy(verdict, DefaultReviewPolicy())
}

func appendResolvePromptScratchDirCommands(parts []string) []string {
	// Resolve non-shell-quoted $HATCHERY_SCRATCH_DIR/... paths in the prompt to
	// concrete absolute filesystem paths so read_file / write_file consumers work
	// deterministically on both Linux (/work/scratch/...) and macOS
	// (<jobDir>/scratch/...), while preserving double-quoted
	// "$HATCHERY_SCRATCH_DIR/..." inside portable shell commands and scripts.
	const awkScript = `BEGIN { d = ENVIRON["HATCHERY_SCRATCH_DIR"]; sub(/\/+$/, "", d); if (d == "") d = "/"; tok = "$HATCHERY_SCRATCH_DIR/"; tlen = length(tok) } { line = $0; out = ""; while ((i = index(line, tok)) > 0) { if (i > 1 && substr(line, i - 1, 1) == "\"") { out = out substr(line, 1, i + tlen - 1) } else { out = out substr(line, 1, i - 1) d "/" } line = substr(line, i + tlen) } print out line }`
	return append(parts,
		`if [ -n "${HATCHERY_SCRATCH_DIR:-}" ] && grep -Fq '$HATCHERY_SCRATCH_DIR' "$prompt_file"; then`,
		`  hatchery_scratch_resolved="${HATCHERY_SCRATCH_DIR%/}"`,
		`  [ -n "$hatchery_scratch_resolved" ] || hatchery_scratch_resolved="/"`,
		`  prompt_tmp="${prompt_file}.tmp"`,
		`  { printf 'Runtime scratch directory ($HATCHERY_SCRATCH_DIR): %s (use this exact absolute path with file tools like read_file/write_file; keep "$HATCHERY_SCRATCH_DIR" inside shell scripts such as demo/run.sh so they stay portable across steps).\n\n' "$hatchery_scratch_resolved"; HATCHERY_SCRATCH_DIR="$hatchery_scratch_resolved" awk `+ShellQuote(awkScript)+` "$prompt_file"; } > "$prompt_tmp"`,
		`  mv "$prompt_tmp" "$prompt_file"`,
		`fi`,
	)
}

func appendCodeGraphPrepCommands(parts []string) []string {
	return append(parts,
		`if command -v git >/dev/null 2>&1 && git rev-parse --is-inside-work-tree >/dev/null 2>&1; then`,
		`  hatchery_cg_excl="$(git rev-parse --git-path info/exclude 2>/dev/null || true)"`,
		`  if [ -n "$hatchery_cg_excl" ]; then`,
		`    mkdir -p "$(dirname "$hatchery_cg_excl")"`,
		`    for hatchery_cg_pat in '.codegraph/' '.codegraph-*'; do`,
		`      if ! grep -qxF "$hatchery_cg_pat" "$hatchery_cg_excl" 2>/dev/null; then`,
		`        printf '%s\n' "$hatchery_cg_pat" >> "$hatchery_cg_excl"`,
		`      fi`,
		`    done`,
		`  fi`,
		`fi`,
		`if command -v codegraph >/dev/null 2>&1; then`,
		`  hatchery_cg_mode="init"`,
		`  if [ -f .codegraph/codegraph.db ]; then hatchery_cg_mode="sync"; fi`,
		`  hatchery_cg_t0="$(date +%s%3N 2>/dev/null || true)"`,
		`  case "$hatchery_cg_t0" in ''|*[!0-9]*) hatchery_cg_t0="$(($(date +%s) * 1000))" ;; esac`,
		`  hatchery_cg_ok=0`,
		`  if [ "$hatchery_cg_mode" = "sync" ]; then`,
		`    if command -v timeout >/dev/null 2>&1; then`,
		`      if CODEGRAPH_TELEMETRY=0 DO_NOT_TRACK=1 timeout 60 codegraph sync >/dev/null 2>&1; then hatchery_cg_ok=1; fi`,
		`    else`,
		`      if CODEGRAPH_TELEMETRY=0 DO_NOT_TRACK=1 codegraph sync >/dev/null 2>&1; then hatchery_cg_ok=1; fi`,
		`    fi`,
		`  else`,
		`    if command -v timeout >/dev/null 2>&1; then`,
		`      if CODEGRAPH_TELEMETRY=0 DO_NOT_TRACK=1 timeout 60 codegraph init --yes --local-only >/dev/null 2>&1; then hatchery_cg_ok=1; fi`,
		`    else`,
		`      if CODEGRAPH_TELEMETRY=0 DO_NOT_TRACK=1 codegraph init --yes --local-only >/dev/null 2>&1; then hatchery_cg_ok=1; fi`,
		`    fi`,
		`  fi`,
		`  hatchery_cg_t1="$(date +%s%3N 2>/dev/null || true)"`,
		`  case "$hatchery_cg_t1" in ''|*[!0-9]*) hatchery_cg_t1="$(($(date +%s) * 1000))" ;; esac`,
		`  hatchery_cg_ms=$((hatchery_cg_t1 - hatchery_cg_t0))`,
		`  if [ "$hatchery_cg_ms" -lt 0 ]; then hatchery_cg_ms=0; fi`,
		`  if [ "$hatchery_cg_ok" -eq 1 ]; then`,
		`    printf '[hatchery:codegraph] status=ok mode=%s duration_ms=%s\n' "$hatchery_cg_mode" "$hatchery_cg_ms" >&2`,
		`  else`,
		`    printf '[hatchery:codegraph] status=error mode=%s duration_ms=%s\n' "$hatchery_cg_mode" "$hatchery_cg_ms" >&2`,
		`  fi`,
		`else`,
		`  printf '[hatchery:codegraph] status=missing mode=none duration_ms=0\n' >&2`,
		`fi`,
	)
}

func appendCodeGraphPromptGuidance(prompt, runner string) string {
	mcpTool := "`codegraph_explore`"
	if strings.EqualFold(strings.TrimSpace(runner), models.RunnerOpenCode) {
		mcpTool = "`codegraph_codegraph_explore`"
	}
	block := "\n\n## CodeGraph Semantic Index\n" +
		"When a `.codegraph/` directory exists at the workspace root, reach for CodeGraph BEFORE `rg`/`grep` or multi-file reads for structural questions (how a flow works, callers/callees, blast radius, or locating symbols):\n" +
		"- **MCP tool (preferred):** " + mcpTool + " returns verbatim line-numbered source, call paths (including dynamic dispatch), and blast radius in one call. Treat returned source as already read — do not re-verify with grep/read.\n" +
		"- **CLI fallback / subagents:** `codegraph explore \"<symbol or question>\"`, `codegraph impact <symbol>`, or `git diff --name-only | codegraph affected --stdin`.\n" +
		"If `.codegraph/` is absent, skip CodeGraph and use normal search/read tools. Never commit `.codegraph/`.\n"
	return strings.TrimRight(prompt, "\n") + block
}

func buildAgyCommand(prompt, mode, jsonSchema string) string {
	return buildAgyCommandWithOptions(prompt, mode, jsonSchema, false)
}

func buildAgyCommandWithOptions(prompt, mode, jsonSchema string, enableCodeGraph bool) string {
	effectivePrompt := prompt
	if enableCodeGraph {
		effectivePrompt = appendCodeGraphPromptGuidance(effectivePrompt, models.RunnerAgy)
	}
	var parts []string
	parts = append(parts, "set -eu")
	promptB64 := base64.StdEncoding.EncodeToString([]byte(effectivePrompt))
	parts = append(parts,
		`prompt_file="${HATCHERY_SCRATCH_DIR:-${TMPDIR:-/tmp}}/hatchery-prompt.txt"`,
		`mkdir -p "$(dirname "$prompt_file")"`,
	)
	parts = append(parts, fmt.Sprintf(`printf '%%s' %s | base64 -d > "$prompt_file"`, ShellQuote(promptB64)))
	parts = appendResolvePromptScratchDirCommands(parts)
	if enableCodeGraph {
		parts = appendCodeGraphPrepCommands(parts)
	}
	parts = append(parts, `set -- -p "$(cat "$prompt_file")" --output-format stream-json --dangerously-skip-permissions`)
	if strings.TrimSpace(mode) != "" {
		parts = append(parts, fmt.Sprintf(`set -- "$@" --mode %s`, ShellQuote(strings.TrimSpace(mode))))
	}
	parts = append(parts, `if [ -n "${HATCHERY_MODEL:-}" ]; then set -- "$@" --model "$HATCHERY_MODEL"; fi`)
	if strings.TrimSpace(jsonSchema) != "" {
		schemaB64 := base64.StdEncoding.EncodeToString([]byte(jsonSchema))
		parts = append(parts, `schema_file="${HATCHERY_SCRATCH_DIR:-${TMPDIR:-/tmp}}/hatchery-schema.json"`)
		parts = append(parts, fmt.Sprintf(`printf '%%s' %s | base64 -d > "$schema_file"`, ShellQuote(schemaB64)))
		parts = append(parts, `set -- "$@" --json-schema "$schema_file"`)
	}
	parts = append(parts, fmt.Sprintf(`%s=1 agy "$@"`, EnvAgentTurn))
	return strings.Join(parts, "\n")
}

func AppendOpenCodeJSONContract(prompt, jsonSchema string) string {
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

func BuildOpenCodeCommand(prompt, mode, jsonSchema string) string {
	return buildOpenCodeCommandWithOptions(prompt, mode, jsonSchema, false)
}

func buildOpenCodeCommandWithOptions(prompt, mode, jsonSchema string, enableCodeGraph bool) string {
	effectivePrompt := prompt
	if enableCodeGraph {
		effectivePrompt = appendCodeGraphPromptGuidance(effectivePrompt, models.RunnerOpenCode)
	}
	effectivePrompt = AppendOpenCodeJSONContract(effectivePrompt, jsonSchema)
	promptB64 := base64.StdEncoding.EncodeToString([]byte(effectivePrompt))
	isReadOnly := strings.TrimSpace(mode) == AgyModePlan

	parts := []string{
		"set -eu",
		`prompt_file="${HATCHERY_SCRATCH_DIR:-${TMPDIR:-/tmp}}/hatchery-prompt.txt"`,
		`mkdir -p "$(dirname "$prompt_file")"`,
		fmt.Sprintf(`printf '%%s' %s | base64 -d > "$prompt_file"`, ShellQuote(promptB64)),
	}
	parts = appendResolvePromptScratchDirCommands(parts)
	if enableCodeGraph {
		parts = appendCodeGraphPrepCommands(parts)
	}
	if isReadOnly {
		parts = append(parts,
			`hatchery_ro_before=""`,
			`if command -v git >/dev/null 2>&1 && git rev-parse --is-inside-work-tree >/dev/null 2>&1; then hatchery_ro_before="$(git diff HEAD -- . 2>/dev/null | git hash-object --stdin || true)"; fi`,
		)
	}
	parts = append(parts, `set -- run --standalone --format json --auto --archived`)
	if isReadOnly {
		parts = append(parts, `set -- "$@" --agent reviewer`)
	}
	parts = append(parts,
		`if [ -n "${HATCHERY_MODEL:-}" ]; then set -- "$@" --model "$HATCHERY_MODEL"; fi`,
		fmt.Sprintf(`%s=1 opencode "$@" "$(cat "$prompt_file")"`, EnvAgentTurn),
	)
	if isReadOnly {
		parts = append(parts,
			`if [ -n "$hatchery_ro_before" ]; then hatchery_ro_after="$(git diff HEAD -- . 2>/dev/null | git hash-object --stdin || true)"; if [ "$hatchery_ro_after" != "$hatchery_ro_before" ]; then echo "read-only reviewer step mutated tracked workspace files" >&2; exit 1; fi; fi`,
		)
	}
	return strings.Join(parts, "\n")
}

func roleForStepSpec(spec AgyStepSpec) string {
	stage := strings.TrimSpace(spec.Stage)
	if stage == "code-review" && strings.TrimSpace(spec.Workflow) == "bug-flow" {
		return models.RoleBugReviewer
	}
	if role, ok := stageToModelRole[stage]; ok {
		return role
	}
	return models.RoleImplementer
}

func PrepareAgentStep(rt Runtime, spec AgyStepSpec) (PreparedAgentStep, error) {
	if strings.TrimSpace(spec.Model) == "" {
		return PreparedAgentStep{
			Runner:     models.RunnerAgy,
			Credential: microvm.CredentialAgy,
			Command:    buildAgyCommandWithOptions(spec.Prompt, spec.Mode, spec.JSONSchema, spec.EnableCodeGraph),
		}, nil
	}

	rm, err := rt.ResolveExecutionModel(roleForStepSpec(spec), spec.Model)
	if err != nil {
		return PreparedAgentStep{}, err
	}

	switch rm.Runner {
	case models.RunnerAgy:
		return PreparedAgentStep{
			Runner:     models.RunnerAgy,
			Credential: cmp.Or(rm.Credential, microvm.CredentialAgy),
			Model:      rm.Slug,
			Command:    buildAgyCommandWithOptions(spec.Prompt, spec.Mode, spec.JSONSchema, spec.EnableCodeGraph),
		}, nil
	case models.RunnerOpenCode:
		return PreparedAgentStep{
			Runner:     models.RunnerOpenCode,
			Credential: cmp.Or(rm.Credential, microvm.CredentialMelious),
			Model:      rm.ID,
			Command:    buildOpenCodeCommandWithOptions(spec.Prompt, spec.Mode, spec.JSONSchema, spec.EnableCodeGraph),
		}, nil
	default:
		return PreparedAgentStep{}, fmt.Errorf("unsupported agent runner %q for model %q", rm.Runner, spec.Model)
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

func BuildCloneCommand(cloneURL, baseBranch, branch, authorName, authorEmail string) string {
	return BuildGitCloneCommand(gitctrl.CloneOptions{
		URL:         cloneURL,
		BaseBranch:  baseBranch,
		Branch:      branch,
		AuthorName:  authorName,
		AuthorEmail: authorEmail,
	}, "")
}

func BuildCodeCheckoutCommand(cloneURL, branch, authorName, authorEmail, setupCmd string) string {
	return BuildGitCloneCommand(gitctrl.CloneOptions{
		URL:         cloneURL,
		BaseBranch:  branch,
		AuthorName:  authorName,
		AuthorEmail: authorEmail,
	}, setupCmd)
}

var (
	approvedDesignDirShellExpr       = ScratchShellPath(ScratchSubpathDesign, "approved")
	approvedDesignPartShellExpr      = ScratchShellPath(ScratchSubpathDesign, "approved", ".bundle.b64.part")
	approvedDesignWalkthroughExpr    = ScratchShellPath(ScratchSubpathDesign, "approved", microvm.StreamBundleDesignWalkthroughFile)
	approvedDesignWalkthroughDisplay = "$" + EnvScratchDir + "/" + ScratchSubpathDesign + "/approved/" + microvm.StreamBundleDesignWalkthroughFile
)

func BuildMaterializeApprovedDesignCommand(cleanBundleB64 string) string {
	trimmedB64 := strings.TrimSpace(cleanBundleB64)
	lines := []string{
		"set -eu",
		`: ` + ScratchShellPath(),
		`pre_status=$(git status --porcelain)`,
		`tmp_tar="${TMPDIR:-/tmp}/hatchery-approved-design-$$.tar.gz"`,
		`trap 'rm -f "$tmp_tar"' EXIT`,
		fmt.Sprintf(`rm -rf %s && mkdir -p %s`, approvedDesignDirShellExpr, approvedDesignDirShellExpr),
		`base64 -d <<'HATCHERY_APPROVED_DESIGN_EOF' > "$tmp_tar"`,
		trimmedB64,
		`HATCHERY_APPROVED_DESIGN_EOF`,
		fmt.Sprintf(`tar -xzf "$tmp_tar" -C %s`, approvedDesignDirShellExpr),
		fmt.Sprintf(`if [ ! -s %s ]; then echo "approved design materialization missing %s" >&2; exit 1; fi`, approvedDesignWalkthroughExpr, approvedDesignWalkthroughDisplay),
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]; then echo "approved design materialization modified tracked git status:" >&2; printf '%s\n' "$post_status" >&2; exit 1; fi`,
	}
	return strings.Join(lines, "\n")
}

func buildMaterializeApprovedDesignChunkStartCommand(chunk string) string {
	lines := []string{
		"set -eu",
		`pre_status=$(git status --porcelain)`,
		fmt.Sprintf(`rm -rf %s && mkdir -p %s`, approvedDesignDirShellExpr, approvedDesignDirShellExpr),
		fmt.Sprintf(`cat <<'HATCHERY_APPROVED_DESIGN_EOF' > %s`, approvedDesignPartShellExpr),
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
		fmt.Sprintf(`cat <<'HATCHERY_APPROVED_DESIGN_EOF' >> %s`, approvedDesignPartShellExpr),
		chunk,
		`HATCHERY_APPROVED_DESIGN_EOF`,
	}
	return strings.Join(lines, "\n")
}

func buildMaterializeApprovedDesignChunkFinishCommand(chunk string) string {
	lines := []string{
		"set -eu",
		`: ` + ScratchShellPath(),
		`pre_status=$(git status --porcelain)`,
		`tmp_tar="${TMPDIR:-/tmp}/hatchery-approved-design-$$.tar.gz"`,
		fmt.Sprintf(`part_file=%s`, approvedDesignPartShellExpr),
		`trap 'rm -f "$tmp_tar" "$part_file"' EXIT`,
		fmt.Sprintf(`cat <<'HATCHERY_APPROVED_DESIGN_EOF' >> %s`, approvedDesignPartShellExpr),
		chunk,
		`HATCHERY_APPROVED_DESIGN_EOF`,
		fmt.Sprintf(`tr -d '\r\n' < %s | base64 -d > "$tmp_tar"`, approvedDesignPartShellExpr),
		fmt.Sprintf(`rm -f %s`, approvedDesignPartShellExpr),
		fmt.Sprintf(`tar -xzf "$tmp_tar" -C %s`, approvedDesignDirShellExpr),
		fmt.Sprintf(`if [ ! -s %s ]; then echo "approved design materialization missing %s" >&2; exit 1; fi`, approvedDesignWalkthroughExpr, approvedDesignWalkthroughDisplay),
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]; then echo "approved design materialization modified tracked git status:" >&2; printf '%s\n' "$post_status" >&2; exit 1; fi`,
	}
	return strings.Join(lines, "\n")
}

func OpenSpecChangeID(issueID string) string {
	return strings.ToLower(strings.TrimSpace(issueID))
}

func OpenSpecChangeDir(changeID string) string {
	return "openspec/changes/" + strings.TrimSpace(changeID)
}

func ProposalBranchName(issueID string) string {
	return "hatchery/" + OpenSpecChangeID(issueID) + "-proposal"
}

func DesignBranchName(issueID string) string {
	return "hatchery/" + OpenSpecChangeID(issueID) + "-design"
}

func BuildBootstrapOpenSpecCommand(baseBranch, proposalBranch, changeID string) string {
	changeDir := OpenSpecChangeDir(changeID)
	lines := []string{
		"set -eu",
		GitControllerLine(gitctrl.SyncOpenSpecArgs(gitctrl.SyncOpenSpecOptions{
			BaseBranch: baseBranch,
			Branch:     proposalBranch,
		})...),
		`if [ ! -f openspec/config.yaml ]; then`,
		`  if command -v openspec >/dev/null 2>&1; then`,
		`    openspec init --tools none --no-copilot-cloud --force >/dev/null 2>&1 || true`,
		`  fi`,
		`  if [ ! -f openspec/config.yaml ]; then`,
		`    mkdir -p openspec/specs openspec/changes`,
		`    printf 'schema: spec-driven\n' > openspec/config.yaml`,
		`  fi`,
		`fi`,
		fmt.Sprintf(`if [ ! -d %s ]; then`, ShellQuote(changeDir)),
		`  if command -v openspec >/dev/null 2>&1; then`,
		fmt.Sprintf(`    openspec new change %s >/dev/null 2>&1 || mkdir -p %s`, ShellQuote(changeID), ShellQuote(changeDir)),
		`  else`,
		fmt.Sprintf(`    mkdir -p %s`, ShellQuote(changeDir)),
		`  fi`,
		`fi`,
	}
	return strings.Join(lines, "\n")
}

func scopedOpenSpecChangeDir(changeID, fallbackIssueID string) (string, bool) {
	id := strings.TrimSpace(changeID)
	if id == "" {
		id = OpenSpecChangeID(fallbackIssueID)
	}
	return gitctrl.ValidateScopedOpenSpecChangeDir(id)
}

func BuildSyncOpenSpecBranchCommand(baseBranch, nextBranch, changeID string) string {
	id := strings.TrimSpace(changeID)
	if _, ok := gitctrl.ValidateScopedOpenSpecChangeDir(id); !ok {
		id = ""
	}
	return BuildGitSyncOpenSpecCommand(gitctrl.SyncOpenSpecOptions{
		BaseBranch: baseBranch,
		Branch:     nextBranch,
		ChangeID:   id,
	})
}

func BuildPushArtifactBranchCommand(baseBranch, artifactBranch string, allowedPaths []string, msg string, round int) string {
	opts := gitctrl.CommitPushOptions{
		Branch:       artifactBranch,
		CreateBranch: round == 0,
		Message:      msg,
		AllowedPaths: allowedPaths,
		SetUpstream:  round == 0,
	}
	if round == 0 {
		opts.AllowEmptyAnchorBase = baseBranch
	}
	return BuildGitCommitPushCommand(opts)
}

func BuildValidateOpenSpecCommand(changeID, changeDir string) string {
	tasksPath := ShellQuote(changeDir + "/tasks.md")
	specsDir := ShellQuote(changeDir + "/specs")
	metaPath := ShellQuote(changeDir + "/.openspec.yaml")
	lines := []string{
		"set -eu",
		fmt.Sprintf(`if [ ! -s %s ]; then echo "missing or empty %s/tasks.md" >&2; exit 1; fi`, tasksPath, changeDir),
		fmt.Sprintf(`if ! grep -qE '^[[:space:]]*-[[:space:]]*\[[ xX]\]' %s; then echo "%s/tasks.md has no tracked - [ ] checkboxes" >&2; exit 1; fi`, tasksPath, changeDir),
		fmt.Sprintf(`has_specs=0; if [ -d %s ] && [ -n "$(find %s -name 'spec.md' -print -quit 2>/dev/null)" ]; then has_specs=1; fi`, specsDir, specsDir),
		fmt.Sprintf(`skip_specs=0; if [ -f %s ] && grep -qE 'skip_specs:[[:space:]]*true' %s; then skip_specs=1; fi`, metaPath, metaPath),
		fmt.Sprintf(`if [ "$has_specs" -eq 0 ] && [ "$skip_specs" -eq 0 ]; then echo "missing delta specs under %s/specs/ (and skip_specs is not true)" >&2; exit 1; fi`, changeDir),
		fmt.Sprintf(`if command -v openspec >/dev/null 2>&1; then openspec validate %s --strict; fi`, ShellQuote(changeID)),
	}
	return strings.Join(lines, "\n")
}

func BuildOpenPRPushCommand(baseBranch, branch, issueID, title, changeID string) string {
	msg := fmt.Sprintf("chore(%s): add OpenSpec specs and tasks for %s", issueID, title)
	id := strings.TrimSpace(changeID)
	if id == "" {
		id = OpenSpecChangeID(issueID)
	}
	if _, ok := gitctrl.ValidateScopedOpenSpecChangeDir(id); !ok {
		id = ""
	}
	return BuildGitSyncOpenSpecCommand(gitctrl.SyncOpenSpecOptions{
		BaseBranch: baseBranch,
		Branch:     branch,
		ChangeID:   id,
		CommitPush: true,
		Message:    msg,
	})
}

// BuildFastTrackOpenWIPPRPushCommand pushes the fast-track improvement branch without
// staging any OpenSpec files, creating an empty anchor commit when no commits exist yet.
func BuildFastTrackOpenWIPPRPushCommand(baseBranch, branch, issueID, title string) string {
	msg := fmt.Sprintf("chore(%s): start fast-track improvement for %s", issueID, title)
	return BuildGitCommitPushCommand(gitctrl.CommitPushOptions{
		Branch:               branch,
		CreateBranch:         true,
		FetchBase:            baseBranch,
		StartPoint:           "origin/" + baseBranch,
		Message:              msg,
		NoStage:              true,
		AllowEmptyAnchorBase: baseBranch,
		SetUpstream:          true,
	})
}

func BuildPushPRCommand(branch, issueID, title string) string {
	msg := fmt.Sprintf("feat(%s): %s", issueID, title)
	return BuildGitCommitPushCommand(gitctrl.CommitPushOptions{
		Branch:             branch,
		Message:            msg,
		ReportChangedFiles: true,
	})
}

func BuildPushCIFixCommand(branch, issueID string, cycle int) string {
	msg := fmt.Sprintf("fix(%s): resolve CI failure (cycle %d)", issueID, cycle)
	return BuildGitCommitPushCommand(gitctrl.CommitPushOptions{
		Branch:             branch,
		Message:            msg,
		ReportChangedFiles: true,
	})
}

func BuildPushPRFeedbackCommand(branch, issueID string, cycle int) string {
	msg := fmt.Sprintf("fix(%s): address PR review feedback (round %d)", issueID, cycle)
	return BuildGitCommitPushCommand(gitctrl.CommitPushOptions{
		Branch:  branch,
		Message: msg,
	})
}

func BuildArchiveCheckoutCommand(baseBranch string) string {
	return BuildGitArchiveCheckoutCommand(baseBranch)
}

func BuildArchivePushCommand(baseBranch, issueID, changeID string) string {
	return BuildGitArchivePushCommand(baseBranch, issueID, changeID)
}

func ShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func ParseHeadSHA(stdout string) string {
	for line := range strings.SplitSeq(stdout, "\n") {
		if sha, ok := strings.CutPrefix(strings.TrimSpace(line), "HEAD_SHA="); ok && strings.TrimSpace(sha) != "" {
			return strings.TrimSpace(sha)
		}
	}
	return ""
}

func ParseChangedFiles(stdout string) []string {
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

func ParseArchivedDir(stdout string) string {
	for line := range strings.SplitSeq(stdout, "\n") {
		if dir, ok := strings.CutPrefix(strings.TrimSpace(line), "ARCHIVED_DIR="); ok && strings.TrimSpace(dir) != "" {
			return strings.TrimSpace(dir)
		}
	}
	return ""
}

func ParseAgyOutput(stdout string) (AgyJSONOutput, error) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return AgyJSONOutput{}, errors.New("agy produced empty stdout")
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
	return AgyJSONOutput{}, fmt.Errorf("could not parse agy JSON output: %s", TruncateText(trimmed, 240))
}

func parseOpenCodeOutput(trimmed string) (AgyJSONOutput, bool) {
	traj := trajectory.Parse(trimmed)
	if traj.AgentName != models.RunnerOpenCode || traj.Result == nil {
		return AgyJSONOutput{}, false
	}
	return AgyJSONOutput{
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

func unmarshalAgyEnvelope(raw string) (AgyJSONOutput, bool) {
	var streamEvt AgyStreamResultLine
	if err := json.Unmarshal([]byte(raw), &streamEvt); err == nil && streamEvt.Event == "result" && streamEvt.Result != nil {
		if hasAgyEnvelopeFields(*streamEvt.Result) {
			return *streamEvt.Result, true
		}
	}
	var direct AgyJSONOutput
	if err := json.Unmarshal([]byte(raw), &direct); err == nil && hasAgyEnvelopeFields(direct) {
		return direct, true
	}
	return AgyJSONOutput{}, false
}

func hasAgyEnvelopeFields(out AgyJSONOutput) bool {
	return out.Status != "" || out.Response != "" || out.Error != ""
}

func ParseAgyReviewVerdict(out AgyJSONOutput) (ReviewVerdict, error) {
	trimmed := strings.TrimSpace(string(out.StructuredOutput))
	if trimmed != "" && trimmed != "null" {
		if verdict, err := ParseReviewVerdict(trimmed); err == nil {
			return verdict, nil
		}
	}
	return ParseReviewVerdict(out.Response)
}

func ParseReviewVerdict(raw string) (ReviewVerdict, error) {
	cleaned := StripJSONFences(raw)
	if cleaned == "" {
		return ReviewVerdict{}, errors.New("empty reviewer verdict response")
	}

	verdict, err := unmarshalReviewVerdict(cleaned)
	if err != nil {
		if proseVerdict, ok := parseProseReviewVerdict(cleaned); ok {
			return normalizeReviewVerdict(proseVerdict)
		}
		return ReviewVerdict{}, err
	}
	return normalizeReviewVerdict(verdict)
}

func normalizeReviewVerdict(verdict ReviewVerdict) (ReviewVerdict, error) {
	verdict.Verdict = strings.ToLower(strings.TrimSpace(verdict.Verdict))
	if verdict.Verdict != "approve" && verdict.Verdict != "revise" {
		return ReviewVerdict{}, fmt.Errorf("invalid reviewer verdict %q (want approve or revise)", verdict.Verdict)
	}
	verdict.Summary = strings.TrimSpace(verdict.Summary)
	verdict.Feedback = strings.TrimSpace(verdict.Feedback)
	verdict.Notes = trimNonEmptyStrings(verdict.Notes)
	verdict.Warnings = trimNonEmptyStrings(verdict.Warnings)
	if verdict.Feedback == "" && len(verdict.Findings) > 0 {
		verdict.Feedback = FormatFindingsAsFeedback(verdict.Findings)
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

func parseProseReviewVerdict(cleaned string) (ReviewVerdict, bool) {
	trimmed := strings.TrimSpace(cleaned)
	if len(trimmed) < 24 || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return ReviewVerdict{}, false
	}
	decision, ok := classifyProseReviewDecision(trimmed)
	if !ok {
		return ReviewVerdict{}, false
	}
	summary := extractProseReviewSummary(trimmed)
	var issues []string
	if decision == "revise" {
		issues = extractProseReviewIssues(trimmed, summary)
	}
	return ReviewVerdict{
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
	return TruncateText(chosen, 240)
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

func unmarshalReviewVerdict(cleaned string) (ReviewVerdict, error) {
	verdict, err := UnmarshalJSONObjectWithFallback(cleaned, func(v ReviewVerdict) bool {
		return strings.TrimSpace(v.Verdict) != ""
	})
	if err != nil {
		return ReviewVerdict{}, fmt.Errorf("parse reviewer verdict JSON: %w", err)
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

func UnmarshalJSONObjectWithFallback[T any](cleaned string, valid func(T) bool) (T, error) {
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

func RepairInvalidJSONStringEscapes(s string) string {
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

func StripJSONFences(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	return strings.TrimSpace(s)
}

func ReadFullStepLogs(ctx context.Context, runner SandboxRunner, res microvm.Result) (string, string) {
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
	if parsed, err := ParseAgyOutput(stdout); err == nil {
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
	if runErr != nil && IsMeliousAuthErrorMessage(runErr.Error()) {
		return true
	}
	if parsed, err := ParseAgyOutput(stdout); err == nil {
		if strings.EqualFold(parsed.Status, "ERROR") && IsMeliousAuthErrorMessage(parsed.Error) {
			return true
		}
	}
	return IsMeliousAuthErrorMessage(stderr) || IsMeliousAuthErrorMessage(res.Error)
}

func IsMeliousAuthErrorMessage(msg string) bool {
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

type StepAuthFailure uint8

const (
	StepAuthFailureNone StepAuthFailure = iota
	StepAuthFailureRunner
	StepAuthFailureMobbin
)

func shouldAttachMobbinCredential(state *DevFlowState, stage, runner string) bool {
	if state == nil || !state.HasMobbinUIDesign() {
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
	parsed AgyJSONOutput,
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
		return IsMeliousAuthErrorMessage(msg)
	}
	return isAgyAuthErrorMessage(msg)
}

func AuthFailureError(runner, stage string) error {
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

func StepAuthFailureError(authFailure StepAuthFailure, runner, stage string) error {
	if authFailure == StepAuthFailureMobbin {
		return mobbinAuthFailureError(stage)
	}
	return AuthFailureError(runner, stage)
}

func stepAuthEscalationComment(authFailure StepAuthFailure, runner string) string {
	if authFailure == StepAuthFailureMobbin {
		return mobbinAuthEscalationComment
	}
	return authEscalationMessage(runner)
}

func RunAgyStepWithAuthEscalation(
	ctx hatchet.DurableContext,
	rt Runtime,
	in DevFlowInput,
	state *DevFlowState,
	spec AgyStepSpec,
) (microvm.Result, AgyJSONOutput, error) {
	spec = applyStateDefaultsToStepSpec(state, spec)
	if spec.PromptSHA256 == "" {
		spec.PromptSHA256 = rt.PromptTemplateSHA256(spec.PromptName, spec.Prompt)
	}
	prep, err := PrepareAgentStep(rt, spec)
	if err != nil {
		return microvm.Result{}, AgyJSONOutput{}, err
	}
	if shouldAttachMobbinCredential(state, spec.Stage, prep.Runner) && !slices.Contains(spec.Credentials, microvm.CredentialMobbin) {
		spec.Credentials = slices.Concat(spec.Credentials, []string{microvm.CredentialMobbin})
	}

	for attempt := 0; ; attempt++ {
		res, parsed, authFailure, err := executeAgentAttemptWithAuth(ctx, rt, spec, prep, attempt)
		if authFailure == StepAuthFailureNone {
			return res, parsed, err
		}
		if res.ID != "" && res.StreamBundlesApplied {
			spec.ResumeFrom = res.ID
			spec.StreamBundles = nil
		}
		if !in.WaitForHuman {
			return res, parsed, StepAuthFailureError(authFailure, prep.Runner, spec.Stage)
		}
		comment := stepAuthEscalationComment(authFailure, prep.Runner)
		phase := PhaseForStage(spec.Workflow, spec.Stage)
		reason := "OAuth Expired"
		if authFailure == StepAuthFailureMobbin {
			reason = "Mobbin OAuth Expired"
		}
		rt.EmitNeedsHumanWaiting(ctx, state.IssueID, phase, spec.Stage, reason)
		if escErr := escalateAuthGateWithComment(ctx, rt, in, state, spec.RestoreState, comment); escErr != nil {
			return res, parsed, escErr
		}
		rt.EmitPhaseTransition(ctx, state.IssueID, phase, "running", StepTitleForStage(spec.Stage), spec.Stage, "")
	}
}

func applyStateDefaultsToStepSpec(state *DevFlowState, spec AgyStepSpec) AgyStepSpec {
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
		spec.Image = state.EffectiveRootfsImage()
	}
	if !spec.EnableCodeGraph && state.CodeGraphEnabled {
		spec.EnableCodeGraph = true
	}
	return spec
}

func RunExploratoryAgyStep(
	ctx hatchet.Context,
	rt Runtime,
	spec AgyStepSpec,
) (microvm.Result, AgyJSONOutput, error) {
	if spec.Workflow == "" {
		spec.Workflow = ExploratoryFlowWorkflowName
	}
	if spec.PromptSHA256 == "" {
		spec.PromptSHA256 = rt.PromptTemplateSHA256(spec.PromptName, spec.Prompt)
	}
	prep, err := PrepareAgentStep(rt, spec)
	if err != nil {
		return microvm.Result{}, AgyJSONOutput{}, err
	}
	res, parsed, authFailure, err := executeAgentAttemptWithAuth(ctx, rt, spec, prep, 0)
	if authFailure == StepAuthFailureMobbin {
		return res, parsed, mobbinAuthFailureError(spec.Stage)
	}
	if authFailure != StepAuthFailureNone {
		return res, parsed, AuthFailureError(prep.Runner, spec.Stage)
	}
	return res, parsed, err
}

func executeAgyAttempt(
	ctx hatchet.Context,
	rt Runtime,
	spec AgyStepSpec,
	cmd string,
	attempt int,
) (microvm.Result, AgyJSONOutput, bool, error) {
	prep, err := PrepareAgentStep(rt, spec)
	if err != nil {
		return microvm.Result{}, AgyJSONOutput{}, false, err
	}
	if strings.TrimSpace(cmd) != "" {
		prep.Command = cmd
	}
	return ExecuteAgentAttempt(ctx, rt, spec, prep, attempt)
}

func ExecuteAgentAttempt(
	ctx hatchet.Context,
	rt Runtime,
	spec AgyStepSpec,
	prep PreparedAgentStep,
	attempt int,
) (microvm.Result, AgyJSONOutput, bool, error) {
	res, parsed, authFailure, err := executeAgentAttemptWithAuth(ctx, rt, spec, prep, attempt)
	return res, parsed, authFailure != StepAuthFailureNone, err
}

func executeAgentAttemptWithAuth(
	ctx hatchet.Context,
	rt Runtime,
	spec AgyStepSpec,
	prep PreparedAgentStep,
	attempt int,
) (microvm.Result, AgyJSONOutput, StepAuthFailure, error) {
	stage := spec.Stage
	if attempt > 0 {
		stage = fmt.Sprintf("%s-a%d", spec.Stage, attempt)
	}
	runnerLabel := cmp.Or(prep.Runner, models.RunnerAgy)
	req := microvm.Request{
		Command:         prep.Command,
		ResumeFrom:      spec.ResumeFrom,
		Image:           spec.Image,
		Model:           prep.Model,
		Credentials:     mergeStepCredentials(prep.Credential, spec.Credentials),
		StreamBundles:   spec.StreamBundles,
		EnableCodeGraph: spec.EnableCodeGraph,
	}
	phase := PhaseForStage(spec.Workflow, spec.Stage)
	stepRT := rt.WithSandboxStream(spec.IssueID, spec.Repo, phase)
	stepRT.EmitLedgerStep(ctx, spec.IssueID, cockpit.LedgerStepPayload{
		Phase:  phase,
		StepID: spec.Stage,
		Title:  StepTitleForStage(spec.Stage),
		State:  "running",
		Model:  cmp.Or(prep.Model, spec.Model),
	})
	startTime := time.Now().UTC()
	res, runErr := stepRT.Sandbox.RunStep(ctx, stage, spec.Cycle, req)
	stdout, stderr := ReadFullStepLogs(ctx, stepRT.Sandbox, res)
	endTime := time.Now().UTC()

	parsed, parseErr := ParseAgyOutput(stdout)
	outParsed, authFailure, finalErr := ClassifyAgentAttemptOutcome(
		runnerLabel, spec.Stage, req.Credentials, res, stdout, stderr, parsed, runErr, parseErr,
	)

	telemetrySpec := spec
	if prep.Model != "" {
		telemetrySpec.Model = prep.Model
	}
	RecordAgyAttemptTelemetry(ctx, rt, AgyTelemetryEvent{
		Spec:       telemetrySpec,
		Runner:     runnerLabel,
		Attempt:    attempt,
		StartTime:  startTime,
		EndTime:    endTime,
		Result:     res,
		Stdout:     stdout,
		Stderr:     stderr,
		Parsed:     parsed,
		AttemptErr: finalErr,
	})

	if authFailure != StepAuthFailureNone {
		return res, outParsed, authFailure, nil
	}
	return res, outParsed, StepAuthFailureNone, finalErr
}

func ClassifyAgentAttemptOutcome(
	runnerLabel, stage string,
	creds []string,
	res microvm.Result,
	stdout, stderr string,
	parsed AgyJSONOutput,
	runErr, parseErr error,
) (AgyJSONOutput, StepAuthFailure, error) {
	switch {
	case isMobbinAuthFailure(creds, res, stdout, stderr, parsed, runErr):
		err := runErr
		if err == nil {
			err = mobbinAuthFailureError(stage)
		}
		return parsed, StepAuthFailureMobbin, err
	case runErr != nil && isStepAuthFailure(runnerLabel, res, stdout, stderr, runErr):
		return AgyJSONOutput{}, StepAuthFailureRunner, runErr
	case runErr != nil:
		if detail := formatAgentStepFailureDetail(parsed, stderr); detail != "" {
			return AgyJSONOutput{}, StepAuthFailureNone, fmt.Errorf("%s %s step failed: %s (%w)", runnerLabel, stage, detail, runErr)
		}
		return AgyJSONOutput{}, StepAuthFailureNone, fmt.Errorf("%s %s step failed: %w", runnerLabel, stage, runErr)
	case parseErr != nil:
		return AgyJSONOutput{}, StepAuthFailureNone, fmt.Errorf("%s %s output: %w", runnerLabel, stage, parseErr)
	case strings.EqualFold(parsed.Status, "ERROR") && isStepAuthErrorMessage(runnerLabel, parsed.Error):
		return parsed, StepAuthFailureRunner, errors.New(parsed.Error)
	case strings.EqualFold(parsed.Status, "ERROR"):
		return parsed, StepAuthFailureNone, fmt.Errorf("%s %s returned error: %s", runnerLabel, stage, parsed.Error)
	default:
		return parsed, StepAuthFailureNone, nil
	}
}

func formatAgentStepFailureDetail(parsed AgyJSONOutput, stderr string) string {
	if msg := strings.TrimSpace(trajectory.Sanitize(parsed.Error)); msg != "" {
		return TruncateText(msg, 320)
	}
	if errTail := strings.TrimSpace(trajectory.Sanitize(stderr)); errTail != "" {
		return "stderr: " + TruncateText(errTail, 320)
	}
	return ""
}

func EscalateAuthGate(
	ctx hatchet.DurableContext,
	rt Runtime,
	in DevFlowInput,
	state *DevFlowState,
	restoreState string,
) error {
	return escalateAuthGateWithComment(ctx, rt, in, state, restoreState, authEscalationComment)
}

func escalateAuthGateWithComment(
	ctx hatchet.DurableContext,
	rt Runtime,
	in DevFlowInput,
	state *DevFlowState,
	restoreState, comment string,
) error {
	rt = rt.WithLinearFor(in.SkipLinear || state.SkipLinear)
	if err := rt.MoveLinear(ctx, state.IssueID, "Needs Human", "Hatchery", comment); err != nil {
		return fmt.Errorf("move issue to Needs Human for auth escalation: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Needs Human")

	gate, err := WaitHumanGate(ctx, in, state.IssueID, "auth", &state.Trace)
	if err != nil {
		return err
	}
	if gate.Action == "abort" {
		rt.RollbackIncludedIssues(ctx, state, "auth escalation aborted")
		return fmt.Errorf("dev-flow aborted at auth escalation: %s", gate.Feedback)
	}
	if restoreState != "" {
		if err := rt.MoveLinear(ctx, state.IssueID, restoreState, "", ""); err != nil {
			return fmt.Errorf("restore issue state %s after auth escalation: %w", restoreState, err)
		}
		state.Trace = append(state.Trace, "linear:"+restoreState)
	}
	return nil
}

func TruncateText(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func (rt Runtime) RenderPrompt(name prompts.Name, data any) (string, error) {
	if rt.Prompts == nil {
		return "", fmt.Errorf("prompt renderer is not configured (needed for %q)", name)
	}
	return rt.Prompts.Render(name, refreshPackContextFromRuntime(rt, name, data))
}

func (s DevFlowState) ProposerPromptData(feedback string) prompts.ProposerData {
	s.EnsureOpenSpecDefaults()
	uiEnabled := s.HasMobbinUIDesign()
	return prompts.ProposerData{
		PackContext:       s.promptPackContext(prompts.Proposer),
		IssueID:           s.IssueID,
		Title:             s.Title,
		IssueDescription:  s.IssueDescription,
		IssueComments:     s.IssueComments,
		IssueLinks:        s.IssueLinks,
		IncludedIssues:    s.IncludedIssuesSummary,
		Repo:              s.Repo,
		BaseBranch:        s.BaseBranch,
		ProposalBranch:    s.ProposalBranch,
		ChangeID:          s.ChangeID,
		ChangeDir:         s.ChangeDir,
		CodeRunner:        s.CodeRunner,
		VerifyCommand:     s.VerifyCommand,
		Feedback:          feedback,
		UIDesignEnabled:   uiEnabled,
		DesignSystemPath:  s.UIDesign.DesignSystemPath,
		ScreensPath:       s.UIDesign.ScreensPath,
		MobbinCollections: slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:    s.UIDesign.EffectiveViewport(),
	}
}

func (s DevFlowState) ProposalReviewerPromptData() prompts.ProposalReviewerData {
	s.EnsureOpenSpecDefaults()
	uiEnabled := s.HasMobbinUIDesign()
	return prompts.ProposalReviewerData{
		PackContext:       s.promptPackContext(prompts.ProposalReviewer),
		IssueID:           s.IssueID,
		Title:             s.Title,
		IssueDescription:  s.IssueDescription,
		IssueComments:     s.IssueComments,
		IssueLinks:        s.IssueLinks,
		IncludedIssues:    s.IncludedIssuesSummary,
		BaseBranch:        s.BaseBranch,
		ChangeID:          s.ChangeID,
		ChangeDir:         s.ChangeDir,
		UIDesignEnabled:   uiEnabled,
		DesignSystemPath:  s.UIDesign.DesignSystemPath,
		ScreensPath:       s.UIDesign.ScreensPath,
		MobbinCollections: slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:    s.UIDesign.EffectiveViewport(),
	}
}

func (s DevFlowState) DesignerPromptData(feedback string) prompts.DesignerData {
	s.EnsureOpenSpecDefaults()
	uiEnabled := s.HasMobbinUIDesign()
	return prompts.DesignerData{
		PackContext:        s.promptPackContext(prompts.Designer),
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		IncludedIssues:     s.IncludedIssuesSummary,
		Repo:               s.Repo,
		BaseBranch:         s.BaseBranch,
		DesignBranch:       s.DesignBranch,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		CodeRunner:         s.CodeRunner,
		VerifyCommand:      s.VerifyCommand,
		Feedback:           feedback,
		UIDesignEnabled:    uiEnabled,
		DesignSystemPath:   s.UIDesign.DesignSystemPath,
		ScreensPath:        s.UIDesign.ScreensPath,
		MobbinCollections:  slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:     s.UIDesign.EffectiveViewport(),
		ProposalHumanNotes: s.ProposalHumanNotes,
	}
}

func (s DevFlowState) DesignReviewerPromptData() prompts.DesignReviewerData {
	s.EnsureOpenSpecDefaults()
	uiEnabled := s.HasMobbinUIDesign()
	return prompts.DesignReviewerData{
		PackContext:        s.promptPackContext(prompts.DesignReviewer),
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		IncludedIssues:     s.IncludedIssuesSummary,
		BaseBranch:         s.BaseBranch,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		UIDesignEnabled:    uiEnabled,
		DesignSystemPath:   s.UIDesign.DesignSystemPath,
		ScreensPath:        s.UIDesign.ScreensPath,
		MobbinCollections:  slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:     s.UIDesign.EffectiveViewport(),
		ProposalHumanNotes: s.ProposalHumanNotes,
	}
}

func (s DevFlowState) SpecTasksPromptData(feedback string) prompts.SpecTasksData {
	s.EnsureOpenSpecDefaults()
	uiEnabled := s.HasMobbinUIDesign()
	return prompts.SpecTasksData{
		PackContext:        s.promptPackContext(prompts.SpecTasks),
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		IncludedIssues:     s.IncludedIssuesSummary,
		Repo:               s.Repo,
		BaseBranch:         s.BaseBranch,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		CodeRunner:         s.CodeRunner,
		CIMode:             s.EffectiveCIMode(),
		VerifyCommand:      s.VerifyCommand,
		FastVerifyCommand:  s.FastVerifyCommand,
		Feedback:           feedback,
		UIDesignEnabled:    uiEnabled,
		DesignSystemPath:   s.UIDesign.DesignSystemPath,
		ScreensPath:        s.UIDesign.ScreensPath,
		MobbinCollections:  slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:     s.UIDesign.EffectiveViewport(),
		ProposalHumanNotes: s.ProposalHumanNotes,
		DesignHumanNotes:   s.DesignHumanNotes,
	}
}

func (s DevFlowState) SpecTasksReviewerPromptData() prompts.SpecTasksReviewerData {
	s.EnsureOpenSpecDefaults()
	uiEnabled := s.HasMobbinUIDesign()
	return prompts.SpecTasksReviewerData{
		PackContext:        s.promptPackContext(prompts.SpecTasksReviewer),
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		IncludedIssues:     s.IncludedIssuesSummary,
		BaseBranch:         s.BaseBranch,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		UIDesignEnabled:    uiEnabled,
		DesignSystemPath:   s.UIDesign.DesignSystemPath,
		ScreensPath:        s.UIDesign.ScreensPath,
		MobbinCollections:  slices.Clone(s.UIDesign.MobbinCollections),
		MockupViewport:     s.UIDesign.EffectiveViewport(),
		ProposalHumanNotes: s.ProposalHumanNotes,
		DesignHumanNotes:   s.DesignHumanNotes,
	}
}

func (s DevFlowState) DemoPlannerPromptData(feedback string) prompts.DemoPlannerData {
	s.EnsureOpenSpecDefaults()
	uiEnabled := s.HasMobbinUIDesign()
	return prompts.DemoPlannerData{
		PackContext:              s.promptPackContext(prompts.DemoPlanner),
		IssueID:                  s.IssueID,
		Title:                    s.Title,
		IssueDescription:         s.IssueDescription,
		IssueComments:            s.IssueComments,
		IssueLinks:               s.IssueLinks,
		IncludedIssues:           s.IncludedIssuesSummary,
		Repo:                     s.Repo,
		BaseBranch:               s.BaseBranch,
		ChangeID:                 s.ChangeID,
		ChangeDir:                s.ChangeDir,
		CodeRunner:               s.CodeRunner,
		Feedback:                 feedback,
		UIDesignEnabled:          uiEnabled,
		DesignSystemPath:         s.UIDesign.DesignSystemPath,
		MobbinCollections:        slices.Clone(s.UIDesign.MobbinCollections),
		HasApprovedDesignMockups: s.HasApprovedDesignMockups,
		FastTrack:                s.FastTrack,
		DemoMode:                 NormalizeDemoMode(s.DemoMode),
		DemoModeReason:           strings.TrimSpace(s.DemoModeReason),
		ProposalHumanNotes:       s.ProposalHumanNotes,
		DesignHumanNotes:         s.DesignHumanNotes,
	}
}

func (s DevFlowState) DemoVerifierPromptData(cycle int) prompts.DemoVerifierData {
	s.EnsureOpenSpecDefaults()
	uiEnabled := s.HasMobbinUIDesign()
	return prompts.DemoVerifierData{
		PackContext:              s.promptPackContext(prompts.DemoVerifier),
		IssueID:                  s.IssueID,
		Title:                    s.Title,
		IssueDescription:         s.IssueDescription,
		IssueComments:            s.IssueComments,
		IssueLinks:               s.IssueLinks,
		IncludedIssues:           s.IncludedIssuesSummary,
		Repo:                     s.Repo,
		Branch:                   s.Branch,
		BaseBranch:               s.BaseBranch,
		ChangeID:                 s.ChangeID,
		ChangeDir:                s.ChangeDir,
		CodeRunner:               s.CodeRunner,
		Cycle:                    cycle,
		UIDesignEnabled:          uiEnabled,
		DesignSystemPath:         s.UIDesign.DesignSystemPath,
		MobbinCollections:        slices.Clone(s.UIDesign.MobbinCollections),
		HasApprovedDesignMockups: s.HasApprovedDesignMockups,
		FastTrack:                s.FastTrack,
		DemoMode:                 s.EffectiveDemoMode(),
		FastTrackDemoPlan:        strings.TrimSpace(s.FastTrackDemoPlan),
		ProposalHumanNotes:       s.ProposalHumanNotes,
		DesignHumanNotes:         s.DesignHumanNotes,
	}
}

func (s DevFlowState) ImplementerPromptData(feedback string) prompts.ImplementerData {
	s.EnsureOpenSpecDefaults()
	var demoPlanFile string
	if !s.FastTrack && !s.SkipsDemo() && s.ChangeDir != "" {
		demoPlanFile = s.ChangeDir + "/demo-plan.md"
	}
	uiEnabled := s.HasMobbinUIDesign()
	return prompts.ImplementerData{
		PackContext:              s.promptPackContext(prompts.Implementer),
		IssueID:                  s.IssueID,
		Title:                    s.Title,
		IssueDescription:         s.IssueDescription,
		IssueComments:            s.IssueComments,
		IssueLinks:               s.IssueLinks,
		IncludedIssues:           s.IncludedIssuesSummary,
		ChangeID:                 s.ChangeID,
		ChangeDir:                s.ChangeDir,
		DemoPlanFile:             demoPlanFile,
		CodeRunner:               s.CodeRunner,
		CIMode:                   s.EffectiveCIMode(),
		Feedback:                 feedback,
		VerifyCommand:            s.VerifyCommand,
		FastVerifyCommand:        s.FastVerifyCommand,
		Branch:                   s.Branch,
		BaseBranch:               s.BaseBranch,
		UIDesignEnabled:          uiEnabled,
		DesignSystemPath:         s.UIDesign.DesignSystemPath,
		MobbinCollections:        slices.Clone(s.UIDesign.MobbinCollections),
		HasApprovedDesignMockups: s.HasApprovedDesignMockups,
		FastTrack:                s.FastTrack,
		DemoMode:                 s.EffectiveDemoMode(),
		DemoModeReason:           strings.TrimSpace(s.DemoModeReason),
		FastTrackDemoPlan:        strings.TrimSpace(s.FastTrackDemoPlan),
		ProposalHumanNotes:       s.ProposalHumanNotes,
		DesignHumanNotes:         s.DesignHumanNotes,
	}
}

func (s DevFlowState) CodeReviewerPromptData(cycle int) prompts.CodeReviewerData {
	s.EnsureOpenSpecDefaults()
	return prompts.CodeReviewerData{
		PackContext:        s.promptPackContext(prompts.CodeReviewer),
		IssueID:            s.IssueID,
		Title:              s.Title,
		IssueDescription:   s.IssueDescription,
		IssueComments:      s.IssueComments,
		IssueLinks:         s.IssueLinks,
		IncludedIssues:     s.IncludedIssuesSummary,
		Repo:               s.Repo,
		PRNumber:           s.PRNumber,
		PRURL:              s.PRURL,
		HeadSHA:            s.HeadSHA,
		ChangeID:           s.ChangeID,
		ChangeDir:          s.ChangeDir,
		Branch:             s.Branch,
		BaseBranch:         s.BaseBranch,
		CIMode:             s.EffectiveCIMode(),
		FastVerifyCommand:  s.FastVerifyCommand,
		Cycle:              cycle,
		FastTrack:          s.FastTrack,
		ProposalHumanNotes: s.ProposalHumanNotes,
		DesignHumanNotes:   s.DesignHumanNotes,
	}
}

func (s DevFlowState) ArchiverPromptData() prompts.ArchiverData {
	s.EnsureOpenSpecDefaults()
	return prompts.ArchiverData{
		PackContext:  s.promptPackContext(prompts.Archiver),
		IssueID:      s.IssueID,
		Title:        s.Title,
		Repo:         s.Repo,
		PRURL:        s.PRURL,
		ChangeID:     s.ChangeID,
		ChangeDir:    s.ChangeDir,
		BaseBranch:   s.BaseBranch,
		PRHumanNotes: s.PRHumanNotes,
	}
}

func (s DevFlowState) CIFixerPromptData(summary, failingLogs, humanGuidance string) prompts.CIFixerData {
	s.EnsureOpenSpecDefaults()
	return prompts.CIFixerData{
		PackContext:       s.promptPackContext(prompts.CIFixer),
		IssueID:           s.IssueID,
		Title:             s.Title,
		ChangeID:          s.ChangeID,
		ChangeDir:         s.ChangeDir,
		Branch:            s.Branch,
		BaseBranch:        s.BaseBranch,
		HeadSHA:           s.HeadSHA,
		Summary:           summary,
		FailingLogs:       failingLogs,
		HumanGuidance:     humanGuidance,
		CIMode:            s.EffectiveCIMode(),
		VerifyCommand:     s.VerifyCommand,
		FastVerifyCommand: s.FastVerifyCommand,
	}
}

func (s DevFlowState) PRFeedbackPromptData(prFeedback, reviewFeedback, demoFeedback string) prompts.PRFeedbackData {
	s.EnsureOpenSpecDefaults()
	var demoPlanFile string
	if !s.FastTrack && !s.SkipsDemo() && s.ChangeDir != "" {
		demoPlanFile = s.ChangeDir + "/demo-plan.md"
	}
	uiEnabled := s.HasMobbinUIDesign()
	return prompts.PRFeedbackData{
		PackContext:              s.promptPackContext(prompts.PRFeedback),
		IssueID:                  s.IssueID,
		Title:                    s.Title,
		IssueDescription:         s.IssueDescription,
		IssueComments:            s.IssueComments,
		IssueLinks:               s.IssueLinks,
		IncludedIssues:           s.IncludedIssuesSummary,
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
		CIMode:                   s.EffectiveCIMode(),
		VerifyCommand:            s.VerifyCommand,
		FastVerifyCommand:        s.FastVerifyCommand,
		UIDesignEnabled:          uiEnabled,
		DesignSystemPath:         s.UIDesign.DesignSystemPath,
		MobbinCollections:        slices.Clone(s.UIDesign.MobbinCollections),
		HasApprovedDesignMockups: s.HasApprovedDesignMockups,
		FastTrack:                s.FastTrack,
		DemoMode:                 s.EffectiveDemoMode(),
		FastTrackDemoPlan:        strings.TrimSpace(s.FastTrackDemoPlan),
	}
}

func UnmarshalJSONWithLineFallback[T any](cleaned string, valid func(T) bool) (T, error) {
	return UnmarshalJSONObjectWithFallback(cleaned, valid)
}

func ParseBoolMarker(stdout, prefix string) bool {
	for line := range strings.SplitSeq(stdout, "\n") {
		if val, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			return strings.EqualFold(strings.TrimSpace(val), "true")
		}
	}
	return false
}
