package workflowrt

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	globalotel "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"hatchery/internal/cockpit"
	"hatchery/internal/langfuse"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
	"hatchery/internal/trajectory"
)

const cockpitPublishTimeout = 3 * time.Second

type CockpitEventPublisher interface {
	Publish(ctx context.Context, topic string, env cockpit.StreamEnvelope) error
}

type hatchetCockpitPublisher struct {
	client *hatchet.Client
}

func NewHatchetCockpitPublisher(client *hatchet.Client) CockpitEventPublisher {
	if client == nil {
		return nil
	}
	return hatchetCockpitPublisher{client: client}
}

func (p hatchetCockpitPublisher) Publish(ctx context.Context, topic string, env cockpit.StreamEnvelope) error {
	if p.client == nil || strings.TrimSpace(topic) == "" {
		return nil
	}
	data, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal cockpit stream envelope: %w", err)
	}
	pubCtx, cancel := context.WithTimeout(SafeStdContext(ctx), cockpitPublishTimeout)
	defer cancel()
	return p.client.Streams().Publish(pubCtx, topic, data)
}

func (rt Runtime) PublishCockpitEvent(ctx hatchet.Context, runID string, env cockpit.StreamEnvelope) {
	if rt.Cockpit == nil {
		return
	}
	resolvedRunID := SafeWorkflowRunID(ctx, runID)
	if resolvedRunID == "" {
		return
	}
	if strings.TrimSpace(env.WorkflowRunID) == "" {
		env.WorkflowRunID = resolvedRunID
	}
	if env.Timestamp.IsZero() {
		env.Timestamp = rt.Now()
	}
	topic := cockpit.RunStreamTopic(resolvedRunID)
	if err := rt.Cockpit.Publish(SafeStdContext(ctx), topic, env); err != nil {
		SafeLog(ctx, fmt.Sprintf("[cockpit] publish %s to %s failed: %v", env.Type, topic, err))
	}
}

func (rt Runtime) EmitPhaseTransition(ctx hatchet.Context, issueID, phase, state, status, task, message string) {
	rt.EmitPhaseTransitionWithPR(ctx, issueID, phase, state, status, task, message, 0, "")
}

func (rt Runtime) EmitActionHeartbeat(
	ctx hatchet.Context,
	issueID, phase, action, actionKind string,
	state cockpit.HeartbeatState,
) {
	if rt.Cockpit == nil {
		return
	}
	rt.PublishCockpitEvent(ctx, "", cockpit.StreamEnvelope{
		Type:    cockpit.EventHeartbeat,
		IssueID: strings.TrimSpace(issueID),
		Phase:   phase,
		Heartbeat: &cockpit.HeartbeatPayload{
			State:      state,
			VMHealthy:  true,
			Action:     trajectory.Sanitize(strings.TrimSpace(action)),
			ActionKind: strings.TrimSpace(actionKind),
		},
	})
}

func (rt Runtime) EmitPhaseTransitionWithPR(
	ctx hatchet.Context,
	issueID, phase, state, status, task, message string,
	prNumber int,
	prURL string,
) {
	if rt.Cockpit == nil {
		return
	}
	rt.PublishCockpitEvent(ctx, "", cockpit.StreamEnvelope{
		Type:    cockpit.EventPhaseTransition,
		IssueID: strings.TrimSpace(issueID),
		Phase:   phase,
		PhaseTransition: &cockpit.PhaseTransitionPayload{
			Phase:    phase,
			State:    state,
			Status:   trajectory.Sanitize(status),
			Task:     task,
			Message:  trajectory.Sanitize(message),
			PRNumber: prNumber,
			PRURL:    trajectory.Sanitize(strings.TrimSpace(prURL)),
		},
	})
}

func (rt Runtime) EmitPRGateWaiting(
	ctx hatchet.Context,
	issueID, phase, label, task string,
	prNumber int,
	prURL string,
) {
	rt.EmitPhaseTransitionWithPR(ctx, issueID, phase, "waiting", "Awaiting "+label+" Approval", task, "", prNumber, prURL)
}

func (rt Runtime) EmitNeedsHumanWaiting(
	ctx hatchet.Context,
	issueID, phase, task, reason string,
) {
	if rt.Cockpit == nil {
		return
	}
	cleanReason := trajectory.Sanitize(strings.TrimSpace(reason))
	rt.PublishCockpitEvent(ctx, "", cockpit.StreamEnvelope{
		Type:    cockpit.EventPhaseTransition,
		IssueID: strings.TrimSpace(issueID),
		Phase:   phase,
		PhaseTransition: &cockpit.PhaseTransitionPayload{
			Phase:            phase,
			State:            "waiting",
			Status:           "Needs Human",
			Task:             task,
			Message:          cleanReason,
			NeedsHuman:       true,
			NeedsHumanReason: cleanReason,
		},
	})
}

func (rt Runtime) EmitLedgerStep(ctx hatchet.Context, issueID string, payload cockpit.LedgerStepPayload) {
	if rt.Cockpit == nil {
		return
	}
	payload.Title = trajectory.Sanitize(payload.Title)
	payload.Subtitle = trajectory.Sanitize(payload.Subtitle)
	payload.Model = trajectory.Sanitize(payload.Model)
	rt.PublishCockpitEvent(ctx, "", cockpit.StreamEnvelope{
		Type:       cockpit.EventLedgerStep,
		IssueID:    strings.TrimSpace(issueID),
		Phase:      payload.Phase,
		LedgerStep: &payload,
	})
}

func (rt Runtime) EmitAdversaryFindings(
	ctx hatchet.Context,
	issueID, phase, stepID, model string,
	verdict ReviewVerdict,
	costUSD float64,
) {
	if rt.Cockpit == nil {
		return
	}
	rt.PublishCockpitEvent(ctx, "", cockpit.StreamEnvelope{
		Type:    cockpit.EventAdversaryFindings,
		IssueID: strings.TrimSpace(issueID),
		Phase:   phase,
		AdversaryFindings: &cockpit.AdversaryFindingsPayload{
			Phase:      phase,
			StepID:     stepID,
			Model:      trajectory.Sanitize(model),
			Verdict:    trajectory.Sanitize(verdict.Verdict),
			Resolution: trajectory.Sanitize(verdict.Resolution),
			Summary:    trajectory.Sanitize(verdict.Summary),
			Findings:   convertReviewFindings(verdict),
			CostUSD:    costUSD,
		},
	})
}

func (rt Runtime) EmitCostUpdate(
	ctx hatchet.Context,
	runID, issueID, phase, stepID, model string,
	usage trajectory.TokenUsage,
	stepCostUSD float64,
) {
	if rt.Cockpit == nil {
		return
	}
	u := usage
	rt.PublishCockpitEvent(ctx, runID, cockpit.StreamEnvelope{
		Type:    cockpit.EventCostUpdate,
		IssueID: strings.TrimSpace(issueID),
		Phase:   phase,
		CostUpdate: &cockpit.CostUpdatePayload{
			Phase:       phase,
			StepID:      stepID,
			Model:       trajectory.Sanitize(model),
			Usage:       &u,
			StepCostUSD: stepCostUSD,
			TotalTokens: usage.TotalTokens,
		},
	})
}

func (rt Runtime) EstimateModelCostUSD(modelID string, usage trajectory.TokenUsage) float64 {
	cfg, err := rt.LoadModelsConfig()
	if err != nil {
		cfg = models.DefaultConfig()
	}
	return cockpit.EstimateStepCostUSD(cfg, modelID, usage)
}

func (rt Runtime) VerdictCostUSD(modelID string, out AgyJSONOutput) float64 {
	if out.Usage == nil {
		return 0
	}
	return rt.EstimateModelCostUSD(modelID, *out.Usage)
}

func (rt Runtime) WithSandboxStream(issueID, repo, phase string) Runtime {
	cfg, err := rt.LoadModelsConfig()
	if err != nil {
		cfg = models.DefaultConfig()
	}
	if r, ok := rt.Sandbox.(HTTPSandboxRunner); ok {
		r.publisher = rt.Cockpit
		r.issueID = strings.TrimSpace(issueID)
		r.repo = strings.TrimSpace(repo)
		r.phase = strings.TrimSpace(phase)
		r.modelsCfg = cfg
		rt.Sandbox = r
	}
	if m, ok := rt.Sandbox.(HatchetMacSandboxRunner); ok {
		m.issueID = strings.TrimSpace(issueID)
		m.repo = cmp.Or(strings.TrimSpace(repo), m.repo)
		m.phase = strings.TrimSpace(phase)
		rt.Sandbox = m
	}
	return rt
}

func convertReviewFindings(verdict ReviewVerdict) []trajectory.VerdictFinding {
	if len(verdict.Findings) > 0 {
		out := make([]trajectory.VerdictFinding, 0, len(verdict.Findings))
		for _, f := range verdict.Findings {
			out = append(out, trajectory.VerdictFinding{
				Category: trajectory.Sanitize(strings.TrimSpace(f.Category)),
				Severity: trajectory.Sanitize(strings.TrimSpace(f.Severity)),
				Path:     trajectory.Sanitize(strings.TrimSpace(f.Path)),
				Line:     f.Line,
				Title:    trajectory.Sanitize(strings.TrimSpace(f.Title)),
				Message:  trajectory.Sanitize(strings.TrimSpace(f.Message)),
			})
		}
		return out
	}
	if len(verdict.Issues) == 0 {
		return nil
	}
	out := make([]trajectory.VerdictFinding, 0, len(verdict.Issues))
	for _, issue := range verdict.Issues {
		if msg := trajectory.Sanitize(strings.TrimSpace(issue)); msg != "" {
			out = append(out, trajectory.VerdictFinding{Message: msg})
		}
	}
	return out
}

func PhaseForStage(workflow, stage string) string {
	s := strings.TrimSpace(stage)
	if strings.TrimSpace(workflow) == "bug-flow" {
		return bugFlowPhaseForStage(s)
	}
	return devFlowPhaseForStage(s)
}

func bugFlowPhaseForStage(stage string) string {
	switch strings.TrimSuffix(stage, "-minor-triage") {
	case "reproduce", "intake", "intake-setup":
		return "reproduce"
	case "fix-bug", "open-pr", "code-review", "push-bug-fix":
		return "fix"
	case "ci-and-fix", "fix-ci", "verify-ci", "push-ci-fix", "merge-pr":
		return "ci_and_merge"
	case "conclude":
		return "testing"
	default:
		return "fix"
	}
}

func devFlowPhaseForStage(stage string) string {
	switch strings.TrimSuffix(stage, "-minor-triage") {
	case "propose", "proposal-review", "openspec-bootstrap", "push-proposal", "push-proposal-feedback":
		return "proposal"
	case "design", "design-review", "design-sync-base", "push-design", "push-design-feedback":
		return "design"
	case "specs-tasks", "specs-tasks-review", "specs-sync-base", "openspec-validate", "plan-demo", "demo-plan-validate":
		return "specs"
	case "pr-review", "archive-change", "archive-checkout", "openspec-archive", "archive-push", "conclude":
		return "final_pr"
	default:
		return "build"
	}
}

var stageStepTitles = map[string]string{
	"propose":            "Draft proposal",
	"proposal-review":    "Review proposal",
	"design":             "Draft design",
	"design-review":      "Review design",
	"specs-tasks":        "Draft specs & tasks",
	"specs-tasks-review": "Review specs & tasks",
	"plan-demo":          "Plan visual demo",
	"implement":          "Implement change",
	"code-review":        "Adversary code review",
	"demo-run":           "Replay visual demo",
	"demo-verify":        "Verify visual demo",
	"fix-ci":             "Fix CI failure",
	"pr-feedback":        "Address PR feedback",
	"openspec-archive":   "Archive OpenSpec change",
	"reproduce":          "Reproduce bug",
	"fix-bug":            "Implement bugfix",
}

func StepTitleForStage(stage string) string {
	s := strings.TrimSpace(stage)
	if base, ok := strings.CutSuffix(s, "-minor-triage"); ok {
		if baseTitle, found := stageStepTitles[base]; found {
			return baseTitle + " · triage minor findings"
		}
		return "Triage minor review findings"
	}
	if title, ok := stageStepTitles[s]; ok {
		return title
	}
	return s
}

type ScorePoster interface {
	PostScore(ctx context.Context, in langfuse.ScoreInput) error
}

type templateHasher interface {
	TemplateSHA256(name prompts.Name) (string, error)
}

type AgyTelemetryEvent struct {
	Spec       AgyStepSpec
	Runner     string
	Attempt    int
	StartTime  time.Time
	EndTime    time.Time
	Result     microvm.Result
	Stdout     string
	Stderr     string
	Parsed     AgyJSONOutput
	AttemptErr error
}

func Sha256Hex(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (rt Runtime) PromptTemplateSHA256(name prompts.Name, renderedFallback string) string {
	if name != "" && rt.Prompts != nil {
		if hasher, ok := rt.Prompts.(templateHasher); ok {
			if digest, err := hasher.TemplateSHA256(name); err == nil && digest != "" {
				return digest
			}
		}
	}
	return Sha256Hex(renderedFallback)
}

func (rt Runtime) activeTracer() trace.Tracer {
	if rt.Tracer != nil {
		return rt.Tracer
	}
	return globalotel.Tracer("hatchery")
}

func (rt Runtime) resolvedTrajectoryDir() string {
	if dir := strings.TrimSpace(rt.TrajectoryDir); dir != "" {
		return dir
	}
	return strings.TrimSpace(os.Getenv("HATCHERY_TRAJECTORY_DIR"))
}

func SafeWorkflowRunID(ctx hatchet.Context, fallback string) (runID string) {
	if trimmed := strings.TrimSpace(fallback); trimmed != "" {
		return trimmed
	}
	if ctx == nil {
		return ""
	}
	defer func() {
		if recover() != nil {
			runID = ""
		}
	}()
	return strings.TrimSpace(ctx.WorkflowRunId())
}

func SafeStdContext(ctx context.Context) (out context.Context) {
	if ctx == nil {
		return context.Background()
	}
	defer func() {
		if recover() != nil {
			out = context.Background()
		}
	}()
	_ = ctx.Value(struct{}{})
	return ctx
}

func SafeLog(ctx hatchet.Context, msg string) {
	if ctx == nil {
		return
	}
	defer func() { _ = recover() }()
	ctx.Log(msg)
}

func RecordAgyAttemptTelemetry(ctx hatchet.Context, rt Runtime, evt AgyTelemetryEvent) {
	traj := trajectory.Parse(evt.Stdout)
	workflowRunID := SafeWorkflowRunID(ctx, evt.Spec.WorkflowRunID)
	promptSHA := strings.TrimSpace(evt.Spec.PromptSHA256)
	if promptSHA == "" {
		promptSHA = rt.PromptTemplateSHA256(evt.Spec.PromptName, evt.Spec.Prompt)
	}
	jobID := resolveTelemetryJobID(evt.Result.ID, workflowRunID, evt.Spec.Stage, evt.Spec.Cycle)

	if strings.TrimSpace(evt.Stdout) != "" || evt.AttemptErr != nil {
		persistATIFNonFatal(ctx, rt, traj, evt, workflowRunID, jobID, promptSHA)
	}

	traceID := emitAgySpans(ctx, rt, traj, evt, workflowRunID, jobID, promptSHA)
	emitAgyCockpitStepSummary(ctx, rt, traj, evt, workflowRunID)

	if strings.TrimSpace(evt.Stdout) == "" && evt.AttemptErr != nil {
		return
	}
	rate := float64(traj.Summary.ToolErrorCount) / float64(max(1, traj.Summary.ToolCallCount))
	comment := fmt.Sprintf("stage=%s cycle=%d errors=%d/%d",
		evt.Spec.Stage, evt.Spec.Cycle, traj.Summary.ToolErrorCount, traj.Summary.ToolCallCount)
	rt.PostScoreNonFatal(ctx, traceID, workflowRunID, langfuse.ScoreToolErrorRate, rate, comment)
	postDiscoveryTelemetryScores(ctx, rt, traceID, workflowRunID, evt, traj.Summary)
}

type codeGraphIndexTelemetry struct {
	Observed   bool
	OK         bool
	Mode       string
	DurationMS int64
}

func parseCodeGraphIndexTelemetry(stderr string) codeGraphIndexTelemetry {
	var out codeGraphIndexTelemetry
	for line := range strings.SplitSeq(stderr, "\n") {
		trimmed := strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(trimmed, "[hatchery:codegraph]")
		if !ok {
			continue
		}
		out.Observed = true
		for field := range strings.FieldsSeq(rest) {
			k, v, found := strings.Cut(field, "=")
			if !found {
				continue
			}
			switch k {
			case "status":
				out.OK = v == "ok"
			case "mode":
				out.Mode = v
			case "duration_ms":
				if ms, err := strconv.ParseInt(v, 10, 64); err == nil && ms >= 0 {
					out.DurationMS = ms
				}
			}
		}
	}
	return out
}

func postDiscoveryTelemetryScores(
	ctx hatchet.Context,
	rt Runtime,
	traceID, workflowRunID string,
	evt AgyTelemetryEvent,
	summary trajectory.Summary,
) {
	if summary.ToolCallCount == 0 && !evt.Spec.EnableCodeGraph && summary.PeakTurnInputTokens == 0 {
		return
	}
	cgTag := "off"
	if evt.Spec.EnableCodeGraph {
		cgTag = "on"
	}
	baseComment := fmt.Sprintf("stage=%s cycle=%d codegraph=%s", evt.Spec.Stage, evt.Spec.Cycle, cgTag)
	if evt.Spec.EnableCodeGraph || summary.CodeGraphCallCount > 0 {
		rt.PostScoreNonFatal(ctx, traceID, workflowRunID, langfuse.ScoreCodeGraphCalls, float64(summary.CodeGraphCallCount), baseComment)
	}
	if summary.ToolCallCount > 0 || evt.Spec.EnableCodeGraph {
		rt.PostScoreNonFatal(ctx, traceID, workflowRunID, langfuse.ScoreFileReadCalls, float64(summary.FileReadCallCount), baseComment)
		rt.PostScoreNonFatal(ctx, traceID, workflowRunID, langfuse.ScoreSearchCalls, float64(summary.SearchCallCount), baseComment)
	}
	if summary.PeakTurnInputTokens > 0 {
		rt.PostScoreNonFatal(ctx, traceID, workflowRunID, langfuse.ScorePeakTurnInputTokens, float64(summary.PeakTurnInputTokens), baseComment)
	}
}

func emitAgyCockpitStepSummary(
	ctx hatchet.Context,
	rt Runtime,
	traj trajectory.Parsed,
	evt AgyTelemetryEvent,
	workflowRunID string,
) {
	if rt.Cockpit == nil {
		return
	}
	phase := PhaseForStage(evt.Spec.Workflow, evt.Spec.Stage)
	modelName := resolveTelemetryModel(evt.Spec.Model, traj)
	usage := traj.Summary.Usage
	costUSD := rt.EstimateModelCostUSD(modelName, usage)
	stepState := "done"
	if evt.AttemptErr != nil || strings.EqualFold(evt.Parsed.Status, "ERROR") {
		stepState = "failed"
	}
	var durSec float64
	if !evt.StartTime.IsZero() && !evt.EndTime.IsZero() && evt.EndTime.After(evt.StartTime) {
		durSec = evt.EndTime.Sub(evt.StartTime).Seconds()
	}
	var usagePtr *trajectory.TokenUsage
	if usage.TotalTokens > 0 || usage.InputTokens > 0 || usage.OutputTokens > 0 {
		u := usage
		usagePtr = &u
	}
	rt.PublishCockpitEvent(ctx, workflowRunID, cockpit.StreamEnvelope{
		Type:    cockpit.EventLedgerStep,
		IssueID: strings.TrimSpace(evt.Spec.IssueID),
		Phase:   phase,
		LedgerStep: &cockpit.LedgerStepPayload{
			Phase:           phase,
			StepID:          evt.Spec.Stage,
			Title:           StepTitleForStage(evt.Spec.Stage),
			State:           stepState,
			Model:           modelName,
			Usage:           usagePtr,
			CostUSD:         costUSD,
			DurationSeconds: durSec,
		},
	})
	if usagePtr != nil || costUSD > 0 {
		rt.EmitCostUpdate(ctx, workflowRunID, evt.Spec.IssueID, phase, evt.Spec.Stage, modelName, usage, costUSD)
	}
}

func resolveTelemetryJobID(resID, workflowRunID, stage string, cycle int) string {
	if trimmed := strings.TrimSpace(resID); trimmed != "" {
		return trimmed
	}
	if workflowRunID == "" {
		return ""
	}
	cleanStage := strings.TrimSpace(stage)
	if cleanStage == "" {
		cleanStage = "agy"
	}
	return fmt.Sprintf("%s-%s-%d", workflowRunID, cleanStage, max(1, cycle))
}

func persistATIFNonFatal(
	ctx hatchet.Context,
	rt Runtime,
	traj trajectory.Parsed,
	evt AgyTelemetryEvent,
	workflowRunID, jobID, promptSHA string,
) {
	trajDir := rt.resolvedTrajectoryDir()
	if trajDir == "" || jobID == "" {
		return
	}
	if strings.TrimSpace(traj.AgentName) == "" {
		traj.AgentName = resolveTelemetryAgentName(traj, evt.Runner, evt.Spec.Model)
	}
	cgIdx := parseCodeGraphIndexTelemetry(evt.Stderr)
	doc := trajectory.BuildATIF(traj, trajectory.BuildOptions{
		Model:            evt.Spec.Model,
		Prompt:           evt.Spec.Prompt,
		StartTime:        evt.StartTime,
		JobID:            jobID,
		WorkflowRunID:    workflowRunID,
		IssueID:          evt.Spec.IssueID,
		Repo:             evt.Spec.Repo,
		Stage:            evt.Spec.Stage,
		Cycle:            evt.Spec.Cycle,
		PromptName:       string(evt.Spec.PromptName),
		PromptSHA256:     promptSHA,
		CodeGraphEnabled: evt.Spec.EnableCodeGraph,
		CodeGraphIndexOK: cgIdx.OK,
		CodeGraphIndexMS: cgIdx.DurationMS,
	})
	if _, err := trajectory.WriteATIFFile(trajDir, jobID, doc); err != nil {
		SafeLog(ctx, fmt.Sprintf("[telemetry] write ATIF trajectory for %s failed: %v", jobID, err))
	}
}

func emitAgySpans(
	ctx hatchet.Context,
	rt Runtime,
	traj trajectory.Parsed,
	evt AgyTelemetryEvent,
	workflowRunID, jobID, promptSHA string,
) string {
	baseCtx := SafeStdContext(ctx)
	startTime, endTime := normalizeSpanWindow(evt.StartTime, evt.EndTime, traj.Steps)

	stageName := strings.TrimSpace(evt.Spec.Stage)
	if stageName == "" {
		stageName = "run"
	}
	agentName := resolveTelemetryAgentName(traj, evt.Runner, evt.Spec.Model)
	tracer := rt.activeTracer()
	agentCtx, agentSpan := tracer.Start(baseCtx, agentName+"."+stageName, trace.WithTimestamp(startTime))

	modelName := resolveTelemetryModel(evt.Spec.Model, traj)
	agentSpan.SetAttributes(buildAgentSpanAttributes(evt, traj, agentName, workflowRunID, jobID, promptSHA, modelName)...)

	emitChildStepSpans(agentCtx, tracer, agentName, traj.Steps, modelName, startTime)

	if evt.AttemptErr != nil {
		agentSpan.SetStatus(codes.Error, trajectory.Sanitize(evt.AttemptErr.Error()))
	} else if strings.EqualFold(evt.Parsed.Status, "ERROR") {
		agentSpan.SetStatus(codes.Error, trajectory.Sanitize(evt.Parsed.Error))
	}
	agentSpan.End(trace.WithTimestamp(endTime))

	if sc := agentSpan.SpanContext(); sc.TraceID().IsValid() {
		return sc.TraceID().String()
	}
	return TraceIDFromContext(baseCtx)
}

func resolveTelemetryAgentName(traj trajectory.Parsed, runner, specModel string) string {
	if name := trajectory.Sanitize(strings.TrimSpace(traj.AgentName)); name != "" {
		return name
	}
	if r := trajectory.Sanitize(strings.TrimSpace(runner)); r != "" {
		return r
	}
	if prov, _, _ := models.NormalizeModelID(specModel); prov == models.ProviderMelious {
		return models.RunnerOpenCode
	}
	return models.RunnerAgy
}

func normalizeSpanWindow(start, end time.Time, steps []trajectory.Step) (time.Time, time.Time) {
	if end.IsZero() {
		end = time.Now().UTC()
	}
	if start.IsZero() || start.After(end) {
		start = end
	}
	var totalStepSeconds float64
	for _, s := range steps {
		if s.DurationSeconds > 0 {
			totalStepSeconds += s.DurationSeconds
		}
	}
	stepDur := time.Duration(totalStepSeconds * float64(time.Second))
	if stepDur > end.Sub(start) {
		start = end.Add(-stepDur)
	}
	return start, end
}

func resolveTelemetryModel(specModel string, traj trajectory.Parsed) string {
	if m := strings.TrimSpace(specModel); m != "" {
		return trajectory.Sanitize(m)
	}
	if traj.Init != nil && strings.TrimSpace(traj.Init.Model) != "" {
		return traj.Init.Model
	}
	return ""
}

func buildAgentSpanAttributes(
	evt AgyTelemetryEvent,
	traj trajectory.Parsed,
	agentName, workflowRunID, jobID, promptSHA, modelName string,
) []attribute.KeyValue {
	convID := traj.ConversationID
	if convID == "" {
		convID = trajectory.Sanitize(evt.Parsed.ConversationID)
	}

	attrs := []attribute.KeyValue{
		attribute.String("langfuse.observation.type", "agent"),
		attribute.String("hatchery.agent", agentName),
		attribute.String("hatchery.stage", evt.Spec.Stage),
		attribute.Int("hatchery.cycle", evt.Spec.Cycle),
		attribute.Int("hatchery.attempt", evt.Attempt),
		attribute.String("hatchery.job_id", jobID),
		attribute.String("hatchery.conversation_id", convID),
		attribute.String("hatchery.prompt_name", string(evt.Spec.PromptName)),
		attribute.String("hatchery.prompt_sha256", promptSHA),
		attribute.StringSlice("hatchery.skills_read", nonNilStrings(traj.Summary.SkillsRead)),
		attribute.StringSlice("hatchery.instructions_read", nonNilStrings(traj.Summary.InstructionsRead)),
		attribute.Int("hatchery.tool_call_count", traj.Summary.ToolCallCount),
		attribute.Int("hatchery.tool_error_count", traj.Summary.ToolErrorCount),
		attribute.Bool("hatchery.codegraph.enabled", evt.Spec.EnableCodeGraph),
		attribute.Int("hatchery.codegraph.calls", traj.Summary.CodeGraphCallCount),
		attribute.Int("hatchery.tool.file_read_calls", traj.Summary.FileReadCallCount),
		attribute.Int("hatchery.tool.search_calls", traj.Summary.SearchCallCount),
		attribute.Int("hatchery.tokens.peak_turn_input", traj.Summary.PeakTurnInputTokens),
		attribute.Int("hatchery.subagent_count", len(traj.Summary.Subagents)),
		attribute.Int("gen_ai.usage.input_tokens", traj.Summary.Usage.InputTokens),
		attribute.Int("gen_ai.usage.output_tokens", traj.Summary.Usage.OutputTokens),
		attribute.String("langfuse.observation.usage_details", formatLangfuseUsageJSON(traj.Summary.Usage)),
		attribute.String("langfuse.observation.input", trajectory.TruncateSpanIO(evt.Spec.Prompt)),
		attribute.String("langfuse.observation.output", trajectory.TruncateSpanIO(selectAgentSpanOutput(evt.Parsed, traj))),
	}
	if cgIdx := parseCodeGraphIndexTelemetry(evt.Stderr); cgIdx.Observed {
		attrs = append(attrs,
			attribute.Bool("hatchery.codegraph.index_ok", cgIdx.OK),
			attribute.Int64("hatchery.codegraph.index_ms", cgIdx.DurationMS),
			attribute.String("hatchery.codegraph.index_mode", cgIdx.Mode),
		)
	}
	attrs = appendTraceContextAttributes(attrs, evt.Spec, workflowRunID, modelName)
	if verdict := extractTelemetryVerdict(evt.Spec, evt.Parsed); verdict != "" {
		attrs = append(attrs, attribute.String("hatchery.review_verdict", verdict))
	}
	return attrs
}

func appendTraceContextAttributes(
	attrs []attribute.KeyValue,
	spec AgyStepSpec,
	workflowRunID, modelName string,
) []attribute.KeyValue {
	if workflowRunID != "" {
		attrs = append(attrs, attribute.String("langfuse.session.id", workflowRunID))
	}
	if repo := strings.TrimSpace(spec.Repo); repo != "" {
		attrs = append(attrs,
			attribute.String("langfuse.user.id", repo),
			attribute.String("hatchery.repo", repo),
		)
	}
	wfName := cmp.Or(strings.TrimSpace(spec.Workflow), "dev-flow")
	if issueID := strings.TrimSpace(spec.IssueID); issueID != "" {
		attrs = append(attrs,
			attribute.String("langfuse.trace.name", wfName+":"+issueID),
			attribute.String("hatchery.issue_id", issueID),
		)
	} else if strings.TrimSpace(spec.Workflow) != "" && strings.TrimSpace(spec.Repo) != "" {
		attrs = append(attrs,
			attribute.String("langfuse.trace.name", wfName+":"+strings.TrimSpace(spec.Repo)),
		)
	}
	var tags []string
	if repo := strings.TrimSpace(spec.Repo); repo != "" {
		tags = append(tags, repo)
	}
	if stage := strings.TrimSpace(spec.Stage); stage != "" {
		tags = append(tags, stage)
	}
	tags = append(tags, fmt.Sprintf("cycle:%d", spec.Cycle))
	if spec.EnableCodeGraph {
		tags = append(tags, "codegraph:on")
	} else {
		tags = append(tags, "codegraph:off")
	}
	attrs = append(attrs, attribute.StringSlice("langfuse.trace.tags", tags))
	if modelName != "" {
		attrs = append(attrs, attribute.String("gen_ai.request.model", modelName))
	}
	return attrs
}

func extractTelemetryVerdict(spec AgyStepSpec, parsed AgyJSONOutput) string {
	if strings.TrimSpace(spec.JSONSchema) == "" {
		return ""
	}
	v, err := ParseAgyReviewVerdict(parsed)
	if err != nil {
		return ""
	}
	return v.Verdict
}

func selectAgentSpanOutput(parsed AgyJSONOutput, traj trajectory.Parsed) string {
	if raw := strings.TrimSpace(string(parsed.StructuredOutput)); raw != "" && raw != "null" {
		return raw
	}
	if resp := strings.TrimSpace(parsed.Response); resp != "" {
		return resp
	}
	if errMsg := strings.TrimSpace(parsed.Error); errMsg != "" {
		return errMsg
	}
	if traj.Result != nil && strings.TrimSpace(traj.Result.Response) != "" {
		return traj.Result.Response
	}
	return ""
}

func emitChildStepSpans(
	parentCtx context.Context,
	tracer trace.Tracer,
	agentName string,
	steps []trajectory.Step,
	modelName string,
	startTime time.Time,
) {
	cursor := startTime
	for _, step := range steps {
		stepStart := cursor
		stepEnd := stepStart
		if step.DurationSeconds > 0 {
			stepEnd = stepStart.Add(time.Duration(step.DurationSeconds * float64(time.Second)))
		}
		cursor = stepEnd

		switch step.Type {
		case "agent_response":
			emitGenerationStepSpan(parentCtx, tracer, agentName, step, modelName, stepStart, stepEnd)
		case "tool":
			emitToolStepSpan(parentCtx, tracer, step, stepStart, stepEnd)
		case "subagent":
			emitSubagentStepSpans(parentCtx, tracer, step.Subagents, stepStart, stepEnd)
		}
	}
}

func emitGenerationStepSpan(
	parentCtx context.Context,
	tracer trace.Tracer,
	agentName string,
	step trajectory.Step,
	modelName string,
	stepStart, stepEnd time.Time,
) {
	_, span := tracer.Start(parentCtx, fmt.Sprintf("%s.turn.%d", agentName, step.Index), trace.WithTimestamp(stepStart))
	attrs := []attribute.KeyValue{
		attribute.String("langfuse.observation.type", "generation"),
		attribute.Int("hatchery.step_index", step.Index),
	}
	if modelName != "" {
		attrs = append(attrs, attribute.String("gen_ai.request.model", modelName))
	}
	if step.Usage != nil {
		attrs = append(attrs,
			attribute.Int("gen_ai.usage.input_tokens", step.Usage.InputTokens),
			attribute.Int("gen_ai.usage.output_tokens", step.Usage.OutputTokens),
			attribute.String("langfuse.observation.usage_details", formatLangfuseUsageJSON(*step.Usage)),
		)
	}
	if step.Text != "" {
		attrs = append(attrs, attribute.String("langfuse.observation.output", trajectory.TruncateSpanIO(step.Text)))
	}
	if step.Incomplete {
		attrs = append(attrs, attribute.Bool("hatchery.incomplete", true))
		span.SetStatus(codes.Error, "incomplete agent response step")
	}
	span.SetAttributes(attrs...)
	span.End(trace.WithTimestamp(stepEnd))
}

func emitToolStepSpan(
	parentCtx context.Context,
	tracer trace.Tracer,
	step trajectory.Step,
	stepStart, stepEnd time.Time,
) {
	toolName := strings.TrimSpace(step.ToolName)
	if toolName == "" && step.Tool != nil {
		toolName = strings.TrimSpace(step.Tool.Name)
	}
	if toolName == "" {
		toolName = "unknown"
	}
	toolCtx, span := tracer.Start(parentCtx, "tool."+toolName, trace.WithTimestamp(stepStart))
	attrs := []attribute.KeyValue{
		attribute.String("langfuse.observation.type", "tool"),
		attribute.String("gen_ai.tool.name", toolName),
		attribute.Int("hatchery.step_index", step.Index),
	}
	attrs = appendToolInfoSpanAttributes(span, attrs, step.Tool)
	if step.Incomplete {
		attrs = append(attrs, attribute.Bool("hatchery.incomplete", true))
	}
	span.SetAttributes(attrs...)
	if len(step.Subagents) > 0 {
		emitSubagentStepSpans(toolCtx, tracer, step.Subagents, stepStart, stepEnd)
	}
	span.End(trace.WithTimestamp(stepEnd))
}

func appendToolInfoSpanAttributes(
	span trace.Span,
	attrs []attribute.KeyValue,
	info *trajectory.ToolInfo,
) []attribute.KeyValue {
	if info == nil {
		return attrs
	}
	if len(info.Parameters) > 0 {
		if rawParams, err := json.Marshal(info.Parameters); err == nil {
			attrs = append(attrs, attribute.String("langfuse.observation.input", trajectory.TruncateSpanIO(string(rawParams))))
		}
	}
	outText := info.Output
	if outText == "" && info.Error != nil {
		outText = info.Error.Message
	}
	if outText != "" {
		attrs = append(attrs, attribute.String("langfuse.observation.output", trajectory.TruncateSpanIO(outText)))
	}
	if info.Error == nil {
		return attrs
	}
	if info.Error.Type != "" {
		attrs = append(attrs, attribute.String("hatchery.tool_error_type", info.Error.Type))
	}
	span.SetStatus(codes.Error, trajectory.Sanitize(info.Error.Message))
	return attrs
}

func emitSubagentStepSpans(
	parentCtx context.Context,
	tracer trace.Tracer,
	subs []trajectory.SubagentRef,
	stepStart, stepEnd time.Time,
) {
	for _, sub := range subs {
		name := "subagent"
		if strings.TrimSpace(sub.TypeName) != "" {
			name = "subagent." + strings.TrimSpace(sub.TypeName)
		}
		_, span := tracer.Start(parentCtx, name, trace.WithTimestamp(stepStart))
		span.SetAttributes(
			attribute.String("langfuse.observation.type", "agent"),
			attribute.String("hatchery.subagent.type_name", sub.TypeName),
			attribute.String("hatchery.subagent.role", sub.Role),
			attribute.String("hatchery.subagent.conversation_id", sub.ConversationID),
		)
		span.End(trace.WithTimestamp(stepEnd))
	}
}

func formatLangfuseUsageJSON(u trajectory.TokenUsage) string {
	details := map[string]int{
		"input":                   u.InputTokens,
		"output":                  u.OutputTokens,
		"cache_read_input_tokens": u.CacheReadTokens,
		"reasoning":               u.ThinkingTokens,
	}
	b, err := json.Marshal(details)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func TraceIDFromContext(ctx context.Context) string {
	sc := trace.SpanFromContext(ctx).SpanContext()
	if sc.TraceID().IsValid() {
		return sc.TraceID().String()
	}
	return ""
}

func (rt Runtime) PostScoreNonFatal(
	ctx hatchet.Context,
	traceID, sessionID, name string,
	value float64,
	comment string,
) {
	if rt.Langfuse == nil {
		return
	}
	if strings.TrimSpace(traceID) == "" && strings.TrimSpace(sessionID) == "" {
		return
	}
	stdCtx := SafeStdContext(ctx)
	scoreCtx, cancel := context.WithTimeout(stdCtx, 5*time.Second)
	defer cancel()

	err := rt.Langfuse.PostScore(scoreCtx, langfuse.ScoreInput{
		TraceID:   traceID,
		SessionID: sessionID,
		Name:      name,
		Value:     value,
		Comment:   comment,
	})
	if err != nil {
		SafeLog(ctx, fmt.Sprintf("[telemetry] post Langfuse score %s failed: %v", name, err))
	}
}

func (rt Runtime) RecordStageFirstPass(ctx hatchet.Context, stage string, cycles int, approved bool) {
	val := 0.0
	if approved && cycles == 1 {
		val = 1.0
	}
	baseCtx := SafeStdContext(ctx)
	rt.PostScoreNonFatal(
		ctx,
		TraceIDFromContext(baseCtx),
		SafeWorkflowRunID(ctx, ""),
		langfuse.ScoreStageFirstPass,
		val,
		fmt.Sprintf("stage=%s cycles=%d approved=%t", stage, cycles, approved),
	)
}

func (rt Runtime) RecordCIFirstPass(ctx hatchet.Context, state DevFlowState) {
	val := 0.0
	if state.CIPassed && state.CICycles <= 1 {
		val = 1.0
	}
	baseCtx := SafeStdContext(ctx)
	rt.PostScoreNonFatal(
		ctx,
		TraceIDFromContext(baseCtx),
		SafeWorkflowRunID(ctx, ""),
		langfuse.ScoreCIFirstPass,
		val,
		fmt.Sprintf("ci_cycles=%d ci_passed=%t", state.CICycles, state.CIPassed),
	)
}

func (rt Runtime) RecordHumanPRRevisions(ctx hatchet.Context, state DevFlowState) {
	baseCtx := SafeStdContext(ctx)
	rt.PostScoreNonFatal(
		ctx,
		TraceIDFromContext(baseCtx),
		SafeWorkflowRunID(ctx, ""),
		langfuse.ScoreHumanPRRevisions,
		float64(state.PRFeedbackCycles),
		fmt.Sprintf("pr_feedback_cycles=%d", state.PRFeedbackCycles),
	)
}
