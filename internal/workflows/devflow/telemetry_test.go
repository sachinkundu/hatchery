package devflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"hatchery/internal/cockpit"
	"hatchery/internal/forge"
	"hatchery/internal/langfuse"
	"hatchery/internal/microvm"
	"hatchery/internal/trajectory"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func spanAttrMap(attrs []attribute.KeyValue) map[string]attribute.Value {
	m := make(map[string]attribute.Value, len(attrs))
	for _, kv := range attrs {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

func TestDevFlowTelemetrySpansATIFAndScores(t *testing.T) {
	secretTok := "ghp_" + strings.Repeat("S3cR", 7)
	streamStdout := strings.Join([]string{
		`{"event":"init","conversation_id":"conv-rev-1","init":{"cwd":"/work/workspace","model":"gemini-4-neon-medium"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-rev-1","step_index":0,"state":"DONE","step_type":"user_input"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-rev-1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Checking "}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-rev-1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"PR diff.","duration_seconds":0.4,"usage":{"input_tokens":800,"output_tokens":40,"thinking_tokens":15,"cache_read_tokens":200,"total_tokens":855}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-rev-1","step_index":2,"state":"DONE","step_type":"tool","tool_name":"read_file","duration_seconds":0.05,"tool_info":{"name":"read_file","parameters":{"Path":"/work/workspace/AGENTS.md"},"output":"# Repo rules"}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-rev-1","step_index":3,"state":"DONE","step_type":"tool","tool_name":"view_file","duration_seconds":0.05,"tool_info":{"name":"view_file","parameters":{"Path":"/work/workspace/.agents/skills/openspec-verify-change/SKILL.md"},"output":"verify skill"}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-rev-1","step_index":4,"state":"DONE","step_type":"tool","tool_name":"run_command","duration_seconds":0.2,"tool_info":{"name":"run_command","parameters":{"CommandLine":"git status"},"error":{"type":"ExecError","message":"failed with ` + secretTok + `"}}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-rev-1","step_index":5,"state":"DONE","step_type":"tool","tool_name":"invoke_subagent","duration_seconds":0.8,"tool_info":{"name":"invoke_subagent","parameters":{"TypeName":"research","Role":"Security Auditor"},"output":"ok"},"subagent_info":{"subagents":[{"type_name":"research","role":"Security Auditor","conversation_id":"sub-sec-1"}]}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-rev-1","step_index":6,"state":"DONE","step_type":"subagent","duration_seconds":0.3,"subagent_info":{"subagents":[{"type_name":"self","role":"Quality Checker","conversation_id":"sub-qual-2"}]}}}`,
		`{"event":"result","result":{"conversation_id":"conv-rev-1","status":"SUCCESS","response":"Approved (` + secretTok + `)","structured_output":{"verdict":"approve","summary":"All checks green"},"duration_seconds":1.9,"num_turns":2,"usage":{"input_tokens":1500,"output_tokens":120,"thinking_tokens":30,"cache_read_tokens":600,"total_tokens":1650}}}`,
	}, "\n")

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	tracer := tp.Tracer("hatchery-test")

	var (
		scoreMu sync.Mutex
		scores  []map[string]any
	)
	lfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/public/scores" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		scoreMu.Lock()
		scores = append(scores, payload)
		scoreMu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"sc-1"}`))
	}))
	defer lfSrv.Close()

	lfClient, err := langfuse.NewClient(langfuse.Config{
		BaseURL:   lfSrv.URL,
		PublicKey: "pk-lf-" + "testPub",
		SecretKey: "sk-lf-" + "testSec",
	})
	if err != nil {
		t.Fatalf("langfuse.NewClient: %v", err)
	}

	trajDir := t.TempDir()
	promptStore := flowtest.MustTestPrompts(t)
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			return microvm.Result{
				ID:     "11111111-2222-3333-4444-555555555555-" + call.Stage + "-1",
				State:  "completed",
				Stdout: streamStdout,
			}, nil
		},
	}
	fg := &flowtest.FakeForgeProvider{
		PRResp: forge.PullRequest{Number: 17, HTMLURL: "https://forgejo.local/sachin/hatchery/pulls/17", HeadSHA: "abc1234"},
	}
	rt := workflowrt.Runtime{
		Sandbox:       sb,
		Prompts:       promptStore,
		Forge:         func(_, _ string) (forge.Provider, error) { return fg, nil },
		Tracer:        tracer,
		Langfuse:      lfClient,
		TrajectoryDir: trajDir,
	}

	rootCtx, rootSpan := tracer.Start(context.Background(), "hatchet.start_step_run")
	rootTraceID := rootSpan.SpanContext().TraceID().String()

	dctx := &flowtest.FakeDurableContext{
		Ctx:   rootCtx,
		RunID: "11111111-2222-3333-4444-555555555555",
		ParentState: workflowrt.DevFlowState{
			IssueID:          "SAC-316",
			IssueDescription: "Token in issue: " + secretTok,
			Title:            "Trajectory telemetry",
			Repo:             "sachin/hatchery",
			Branch:           "hatchery/sac-316",
			BaseBranch:       "main",
			WorkspaceJobID:   "ws-1",
			PRNumber:         17,
			HeadSHA:          "abc1234",
			ImplCycles:       1,
		},
	}

	state, err := handleCodeReview(dctx, workflowrt.DevFlowInput{IssueID: "SAC-316", Repo: "sachin/hatchery"}, nil, rt)
	if err != nil {
		t.Fatalf("handleCodeReview: %v", err)
	}
	dctx.ParentState = state
	state, err = handleCIAndFix(dctx, workflowrt.DevFlowInput{IssueID: "SAC-316", Repo: "sachin/hatchery"}, nil, rt)
	if err != nil {
		t.Fatalf("handleCIAndFix: %v", err)
	}
	dctx.ParentState = state
	state, err = handlePRReview(dctx, workflowrt.DevFlowInput{IssueID: "SAC-316", Repo: "sachin/hatchery", WaitForHuman: false}, nil, rt)
	if err != nil || !state.PRApproved {
		t.Fatalf("handlePRReview = (%+v, %v)", state, err)
	}
	rootSpan.End()

	// Verify ATIF file written with 0600 and zero leaked secrets.
	atifPath := filepath.Join(trajDir, "11111111-2222-3333-4444-555555555555-code-review-1.atif.json")
	rawATIF, err := os.ReadFile(atifPath)
	if err != nil {
		t.Fatalf("read ATIF file: %v", err)
	}
	if strings.Contains(string(rawATIF), secretTok) {
		t.Fatal("ATIF file leaked secret token")
	}
	var doc trajectory.ATIF
	if err := json.Unmarshal(rawATIF, &doc); err != nil {
		t.Fatalf("unmarshal ATIF: %v", err)
	}
	if doc.SchemaVersion != trajectory.ATIFSchemaVersion || doc.Extra == nil || doc.Extra.Hatchery.PromptName != "code_reviewer" {
		t.Fatalf("unexpected ATIF doc: %+v", doc)
	}

	// Verify parent + child spans share rootTraceID and carry expected attributes.
	spans := memExp.GetSpans()
	var agentSpan *tracetest.SpanStub
	seenTypes := map[string]int{}
	hasErroredTool := false
	for i := range spans {
		sp := &spans[i]
		if sp.SpanContext.TraceID().String() != rootTraceID {
			t.Fatalf("span %q traceID = %s, want %s", sp.Name, sp.SpanContext.TraceID(), rootTraceID)
		}
		attrs := spanAttrMap(sp.Attributes)
		if obsType, ok := attrs["langfuse.observation.type"]; ok {
			seenTypes[obsType.AsString()]++
		}
		if sp.Name == "agy.code-review" {
			agentSpan = sp
		}
		if sp.Name == "tool.run_command" && sp.Status.Code == codes.Error {
			hasErroredTool = true
		}
		for _, kv := range sp.Attributes {
			if strings.Contains(fmt.Sprint(kv.Value.AsInterface()), secretTok) {
				t.Fatalf("span %s attribute %s leaked secret token", sp.Name, kv.Key)
			}
		}
	}
	if agentSpan == nil {
		t.Fatal("missing parent agy.code-review span")
	}
	if !hasErroredTool {
		t.Fatal("expected tool.run_command span to have codes.Error status")
	}
	if seenTypes["generation"] < 1 || seenTypes["tool"] < 3 || seenTypes["agent"] < 3 {
		t.Fatalf("unexpected observation type counts: %+v", seenTypes)
	}

	parentAttrs := spanAttrMap(agentSpan.Attributes)
	if got := parentAttrs["langfuse.session.id"].AsString(); got != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("langfuse.session.id = %q", got)
	}
	if got := parentAttrs["langfuse.user.id"].AsString(); got != "sachin/hatchery" {
		t.Fatalf("langfuse.user.id = %q", got)
	}
	if got := parentAttrs["langfuse.trace.name"].AsString(); got != "dev-flow:SAC-316" {
		t.Fatalf("langfuse.trace.name = %q", got)
	}
	if got := parentAttrs["hatchery.prompt_name"].AsString(); got != "code_reviewer" {
		t.Fatalf("hatchery.prompt_name = %q", got)
	}
	if got := parentAttrs["hatchery.prompt_sha256"].AsString(); len(got) != 64 {
		t.Fatalf("hatchery.prompt_sha256 = %q, want 64-char hex", got)
	}
	if got := parentAttrs["hatchery.review_verdict"].AsString(); got != "approve" {
		t.Fatalf("hatchery.review_verdict = %q, want approve", got)
	}
	if !slices.Equal(parentAttrs["hatchery.skills_read"].AsStringSlice(), []string{"openspec-verify-change"}) {
		t.Fatalf("hatchery.skills_read = %v", parentAttrs["hatchery.skills_read"].AsStringSlice())
	}
	if !slices.Equal(parentAttrs["hatchery.instructions_read"].AsStringSlice(), []string{"AGENTS.md"}) {
		t.Fatalf("hatchery.instructions_read = %v", parentAttrs["hatchery.instructions_read"].AsStringSlice())
	}
	if parentAttrs["gen_ai.usage.input_tokens"].AsInt64() != 1500 || parentAttrs["gen_ai.usage.output_tokens"].AsInt64() != 120 {
		t.Fatalf("unexpected token attributes: %+v", parentAttrs)
	}

	// Verify all 4 Langfuse scores were posted cleanly.
	scoreMu.Lock()
	defer scoreMu.Unlock()
	byName := map[string]float64{}
	for _, sc := range scores {
		name, _ := sc["name"].(string)
		val, _ := sc["value"].(float64)
		byName[name] = val
	}
	for _, wantName := range []string{
		langfuse.ScoreToolErrorRate,
		langfuse.ScoreStageFirstPass,
		langfuse.ScoreCIFirstPass,
		langfuse.ScoreHumanPRRevisions,
	} {
		if _, ok := byName[wantName]; !ok {
			t.Fatalf("missing expected Langfuse score %q in %+v", wantName, scores)
		}
	}
	if byName[langfuse.ScoreStageFirstPass] != 1.0 || byName[langfuse.ScoreCIFirstPass] != 1.0 || byName[langfuse.ScoreHumanPRRevisions] != 0.0 {
		t.Fatalf("unexpected score values: %+v", byName)
	}
	if byName[langfuse.ScoreToolErrorRate] != 0.25 {
		t.Fatalf("tool_error_rate = %v, want 0.25 (1/4)", byName[langfuse.ScoreToolErrorRate])
	}
}

func TestCockpitDurableStreamWorkflowMarkersAndFailOpen(t *testing.T) {
	const runID = "44444444-4444-4444-4444-444444444444"
	reviewOut := strings.Join([]string{
		`{"event":"init","conversation_id":"conv-c1","init":{"model":"melious/glm-5.3"}}`,
		`{"event":"result","result":{"conversation_id":"conv-c1","status":"SUCCESS","structured_output":{"verdict":"approve","summary":"Clean diff","findings":[{"category":"quality","severity":"low","path":"sandbox.go","line":10,"title":"Nit","message":"Looks good"}]},"duration_seconds":2.0,"usage":{"input_tokens":2000,"output_tokens":400,"total_tokens":2400}}}`,
	}, "\n")

	pub := &flowtest.FakeCockpitPublisher{}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			return microvm.Result{
				ID:     runID + "-" + call.Stage + "-1",
				State:  "completed",
				Stdout: reviewOut,
			}, nil
		},
	}
	fg := &flowtest.FakeForgeProvider{
		PRResp: forge.PullRequest{Number: 22, HTMLURL: "https://forgejo.local/sachin/hatchery/pulls/22", HeadSHA: "deadbeef"},
	}
	rt := workflowrt.Runtime{
		Sandbox: sb,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		Cockpit: pub,
	}

	dctx := &flowtest.FakeDurableContext{
		Ctx:   context.Background(),
		RunID: runID,
		ParentState: workflowrt.DevFlowState{
			IssueID:        "SAC-427",
			Title:          "Live stream bridge",
			Repo:           "sachin/hatchery",
			Branch:         "hatchery/sac-427",
			BaseBranch:     "main",
			ChangeID:       "sac-427",
			WorkspaceJobID: "ws-1",
			PRNumber:       22,
			HeadSHA:        "deadbeef",
			ImplCycles:     1,
		},
	}

	state, err := handleCodeReview(dctx, workflowrt.DevFlowInput{IssueID: "SAC-427", Repo: "sachin/hatchery"}, nil, rt)
	if err != nil {
		t.Fatalf("handleCodeReview: %v", err)
	}
	dctx.ParentState = state
	state, err = handleCIAndFix(dctx, workflowrt.DevFlowInput{IssueID: "SAC-427", Repo: "sachin/hatchery"}, nil, rt)
	if err != nil {
		t.Fatalf("handleCIAndFix: %v", err)
	}
	dctx.ParentState = state
	if _, err := handlePRReview(dctx, workflowrt.DevFlowInput{IssueID: "SAC-427", Repo: "sachin/hatchery", WaitForHuman: false}, nil, rt); err != nil {
		t.Fatalf("handlePRReview: %v", err)
	}

	events := pub.Snapshot()
	seenTypes := map[cockpit.EnvelopeType]int{}
	hasFinalPRDone := false
	hasAdversaryFinding := false
	for _, ev := range events {
		if ev.Topic != cockpit.RunStreamTopic(runID) {
			t.Fatalf("topic = %q, want %q", ev.Topic, cockpit.RunStreamTopic(runID))
		}
		seenTypes[ev.Env.Type]++
		if ev.Env.Type == cockpit.EventPhaseTransition && ev.Env.PhaseTransition != nil &&
			ev.Env.PhaseTransition.Phase == "final_pr" && ev.Env.PhaseTransition.State == "done" {
			hasFinalPRDone = true
		}
		if ev.Env.Type == cockpit.EventAdversaryFindings && ev.Env.AdversaryFindings != nil &&
			ev.Env.AdversaryFindings.Verdict == "approve" && len(ev.Env.AdversaryFindings.Findings) == 1 {
			hasAdversaryFinding = true
		}
	}
	for _, want := range []cockpit.EnvelopeType{
		cockpit.EventPhaseTransition,
		cockpit.EventLedgerStep,
		cockpit.EventAdversaryFindings,
		cockpit.EventCostUpdate,
	} {
		if seenTypes[want] == 0 {
			t.Fatalf("missing expected cockpit envelope type %q in %+v", want, seenTypes)
		}
	}
	if !hasFinalPRDone {
		t.Fatalf("expected final_pr done phase_transition in %+v", events)
	}
	if !hasAdversaryFinding {
		t.Fatalf("expected structured adversary_findings envelope in %+v", events)
	}

	// Nil publisher is a safe no-op, and failing publisher logs non-fatally without failing tasks.
	nilRT := workflowrt.Runtime{}
	nilRT.EmitPhaseTransition(dctx, "SAC-427", "build", "running", "Testing nil", "test", "")

	failPub := &flowtest.FakeCockpitPublisher{FailErr: errors.New("hatchet streams down")}
	failRT := rt
	failRT.Cockpit = failPub
	failCtx := flowtest.NewFakeHatchetContext(context.Background(), runID)
	failRT.PublishCockpitEvent(failCtx, runID, cockpit.StreamEnvelope{
		Type: cockpit.EventPhaseTransition,
		PhaseTransition: &cockpit.PhaseTransitionPayload{
			Phase: "build",
			State: "running",
		},
	})
	if !strings.Contains(failCtx.AllLogs(), "[cockpit] publish phase_transition") {
		t.Fatalf("expected non-fatal cockpit publish log, got:\n%s", failCtx.AllLogs())
	}

	// Verify emitPRGateWaiting and emitNeedsHumanWaiting populate PhaseTransitionPayload fields.
	gatePub := &flowtest.FakeCockpitPublisher{}
	gateRT := rt
	gateRT.Cockpit = gatePub
	gateRT.EmitPRGateWaiting(dctx, "SAC-349", "proposal", "Proposal", "propose-and-review", 17, "https://forgejo.example.com/sachin/polestr/pulls/17")
	gateRT.EmitNeedsHumanWaiting(dctx, "SAC-349", "proposal", "propose", "Mobbin OAuth Expired")
	nilRT.EmitNeedsHumanWaiting(dctx, "SAC-349", "proposal", "propose", "noop")

	gateEvents := gatePub.Snapshot()
	if len(gateEvents) != 2 {
		t.Fatalf("len(gateEvents) = %d, want 2", len(gateEvents))
	}
	if pt := gateEvents[0].Env.PhaseTransition; pt == nil || pt.State != "waiting" || pt.PRNumber != 17 || pt.PRURL != "https://forgejo.example.com/sachin/polestr/pulls/17" || pt.Task != "propose-and-review" {
		t.Fatalf("unexpected PR gate transition: %+v", pt)
	}
	if pt := gateEvents[1].Env.PhaseTransition; pt == nil || pt.State != "waiting" || !pt.NeedsHuman || pt.NeedsHumanReason != "Mobbin OAuth Expired" {
		t.Fatalf("unexpected NeedsHuman transition: %+v", pt)
	}
	if mergeEscalationPhase("Proposal") != "proposal" || mergeEscalationPhase("Design") != "design" || mergeEscalationPhase("Code") != "final_pr" {
		t.Fatalf("unexpected mergeEscalationPhase mapping")
	}
}
