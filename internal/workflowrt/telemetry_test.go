package workflowrt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"hatchery/internal/langfuse"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
	"hatchery/internal/trajectory"
	"hatchery/internal/workflowrt/flowtest"
)

func spanAttrMap(attrs []attribute.KeyValue) map[string]attribute.Value {
	m := make(map[string]attribute.Value, len(attrs))
	for _, kv := range attrs {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

func TestBuildAgyCommandUsesStreamJSONAndBackwardsCompatibleParser(t *testing.T) {
	cmd := buildAgyCommand("inspect repo", AgyModePlan, ReviewVerdictSchema)
	if !strings.Contains(cmd, "--output-format stream-json") {
		t.Fatalf("expected --output-format stream-json in command:\n%s", cmd)
	}
	if strings.Contains(cmd, "--output-format json ") {
		t.Fatalf("unexpected legacy --output-format json flag in command:\n%s", cmd)
	}

	stream := strings.Join([]string{
		`{"event":"init","conversation_id":"c-42","init":{"model":"gemini-3-pro"}}`,
		`{"event":"step_update","step_update":{"step_index":0,"state":"DONE","step_type":"user_input"}}`,
		`{"event":"result","result":{"conversation_id":"c-42","status":"SUCCESS","response":"stream ok","structured_output":{"verdict":"approve","summary":"LGTM"},"duration_seconds":1.25,"num_turns":1,"usage":{"input_tokens":50,"output_tokens":10,"total_tokens":60}}}`,
	}, "\n")
	out, err := ParseAgyOutput(stream)
	if err != nil {
		t.Fatalf("ParseAgyOutput(stream-json) error = %v", err)
	}
	if out.ConversationID != "c-42" || out.Status != "SUCCESS" || out.Response != "stream ok" {
		t.Fatalf("unexpected parsed stream result: %+v", out)
	}
	verdict, err := ParseAgyReviewVerdict(out)
	if err != nil || verdict.Verdict != "approve" {
		t.Fatalf("ParseAgyReviewVerdict(stream) = (%+v, %v)", verdict, err)
	}
}

func TestTelemetryNonFatalAndStandaloneSandboxJob(t *testing.T) {
	// Unwritable trajectory path (a regular file instead of a directory) + failing Langfuse client must never break execution.
	blockerFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockerFile, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	runID := "22222222-2222-2222-2222-222222222222"
	streamOut := strings.Join([]string{
		`{"event":"init","conversation_id":"conv-sb","init":{"model":"gemini-flash"}}`,
		`{"event":"step_update","step_update":{"step_index":0,"state":"ACTIVE","step_type":"agent_response","text_delta":"incomplete..."}}`,
		`{"event":"result","result":{"conversation_id":"conv-sb","status":"ERROR","error":"step boom"}}`,
	}, "\n")

	runnerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/artifacts/stdout.log") {
			_, _ = w.Write([]byte(streamOut))
			return
		}
		code := 0
		now := time.Now().UTC()
		_ = json.NewEncoder(w).Encode(microvm.Result{
			ID:          runID + "-smoke-1",
			State:       "completed",
			Stage:       "smoke",
			Stdout:      "preview",
			StdoutBytes: int64(len(streamOut)),
			ExitStatus:  &code,
			ArtifactDir: "/var/lib/jobs/1",
			CreatedAt:   now,
			FinishedAt:  &now,
		})
	}))
	defer runnerSrv.Close()
	targetURL, _ := url.Parse(runnerSrv.URL)
	sandboxHTTP := &http.Client{
		Transport: &rewriteHostTransport{target: targetURL, base: http.DefaultTransport},
	}

	t.Setenv("LANGFUSE_PUBLIC_KEY", "pk-lf-"+"rtPub")
	t.Setenv("LANGFUSE_SECRET_KEY", "sk-lf-"+"rtSec")
	t.Setenv("HATCHERY_LANGFUSE_BASE_URL", "http://127.0.0.1:8094")
	t.Setenv("HATCHERY_TRAJECTORY_DIR", blockerFile)
	t.Setenv("FORGEJO_TOKEN", "test-forgejo-tok")
	t.Setenv("HATCHERY_PROMPTS_DIR", "../../prompts")
	t.Setenv("LINEAR_CLIENT_ID", "")
	t.Setenv("LINEAR_CLIENT_SECRET", "")

	rt, err := NewDevFlowRuntime(nil, sandboxHTTP, tp.Tracer("hatchery-test"))
	if err != nil {
		t.Fatalf("newDevFlowRuntime: %v", err)
	}
	rt.Langfuse = failingScorePoster{}

	hctx := newFakeHatchetContext(context.Background(), runID)
	res, err := RunStandaloneSandboxJob(hctx, sandboxHTTP, rt, WorkspaceInput{
		Command:     "agy -p hi --output-format stream-json",
		Stage:       "smoke",
		Cycle:       1,
		Credentials: []string{microvm.CredentialAgy},
	})
	if err != nil || res.State != "completed" {
		t.Fatalf("runStandaloneSandboxJob = (%+v, %v)", res, err)
	}
	if !strings.Contains(hctx.allLogs(), "[telemetry] write ATIF trajectory") || !strings.Contains(hctx.allLogs(), "[telemetry] post Langfuse score") {
		t.Fatalf("expected non-fatal telemetry warning logs, got:\n%s", hctx.allLogs())
	}

	// Non-agy command output with agy credential is ignored cleanly.
	recordStandaloneSandboxTelemetry(hctx, rt, WorkspaceInput{Command: "echo hi"}, 1, time.Now(), time.Now(), microvm.Result{Stdout: "plain stdout"}, nil)
	recordStandaloneSandboxTelemetry(hctx, rt, WorkspaceInput{Command: "echo empty"}, 1, time.Now(), time.Now(), microvm.Result{}, nil)

	// Cover runStandaloneSandboxJob default stage/cycle branch.
	if _, err := RunStandaloneSandboxJob(hctx, sandboxHTTP, rt, WorkspaceInput{
		Command:     "agy -p hi --output-format stream-json",
		Credentials: []string{microvm.CredentialAgy},
	}); err != nil {
		t.Fatalf("runStandaloneSandboxJob default stage: %v", err)
	}

	// Cover executeAgyAttempt error branches (non-auth runErr, invalid stdout, non-auth status ERROR).
	errRT := Runtime{
		Sandbox: &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				switch call.Stage {
				case "err-run":
					return microvm.Result{ID: "j1"}, errors.New("vm crashed")
				case "err-parse":
					return microvm.Result{ID: "j2", Stdout: "not json at all"}, nil
				default:
					return microvm.Result{ID: "j3", Stdout: `{"status":"ERROR","error":"bad schema"}`}, nil
				}
			},
		},
		Tracer: tp.Tracer("hatchery-test"),
	}
	for _, stg := range []string{"err-run", "err-parse", "err-status"} {
		if _, _, _, err := executeAgyAttempt(hctx, errRT, AgyStepSpec{Stage: stg, Cycle: 1}, "agy", 0); err == nil {
			t.Fatalf("expected error for stage %s", stg)
		}
	}

	// Cover fallback helpers (nil context, multi-cycle stage_first_pass=0, failed CI ci_first_pass=0).
	rt.RecordStageFirstPass(hctx, "design-review", 2, true)
	rt.RecordCIFirstPass(hctx, DevFlowState{CIPassed: true, CICycles: 2})
	if SafeWorkflowRunID(nil, "fallback-id") != "fallback-id" || SafeWorkflowRunID(nil, "") != "" {
		t.Fatal("unexpected SafeWorkflowRunID fallback")
	}
	if Sha256Hex("") != "" || rt.PromptTemplateSHA256(prompts.Name(""), "abc") == "" {
		t.Fatal("unexpected sha256 fallback")
	}
}

func TestOpenCodeTelemetryATIFAndLangfuseSpans(t *testing.T) {
	meliousSecret := "sk-mel-" + strings.Repeat("M3lK", 6)
	openCodeStdout := strings.Join([]string{
		`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_oc_rev_1","model":"melious/glm-5.3"}`,
		`{"type":"reasoning","timestamp":1710000000200,"sessionID":"ses_oc_rev_1","part":{"id":"prt_r1","type":"reasoning","text":"Inspecting instructions and diff.","time":{"start":1710000000100,"end":1710000000200}}}`,
		`{"type":"tool_use","timestamp":1710000000500,"sessionID":"ses_oc_rev_1","part":{"id":"prt_t1","type":"tool","callID":"call_1","tool":"read","state":{"status":"completed","input":{"filePath":"/work/workspace/AGENTS.md"},"output":"# Rules","time":{"start":1710000000300,"end":1710000000500}}}}`,
		`{"type":"tool_use","timestamp":1710000000800,"sessionID":"ses_oc_rev_1","part":{"id":"prt_t2","type":"tool","callID":"call_2","tool":"read","state":{"status":"completed","input":{"filePath":"/work/workspace/.agents/skills/openspec-verify-change/SKILL.md"},"output":"skill","time":{"start":1710000000600,"end":1710000000800}}}}`,
		`{"type":"tool_use","timestamp":1710000001200,"sessionID":"ses_oc_rev_1","part":{"id":"prt_t3","type":"tool","callID":"call_3","tool":"bash","state":{"status":"error","input":{"command":"git status"},"output":"auth leaked ` + meliousSecret + `","metadata":{"exitCode":1},"time":{"start":1710000000900,"end":1710000001200}}}}`,
		`{"type":"tool_use","timestamp":1710000001800,"sessionID":"ses_oc_rev_1","part":{"id":"prt_t4","type":"tool","callID":"call_4","tool":"task","state":{"status":"completed","title":"Security Auditor","input":{"subagent_type":"research","description":"Audit diff"},"output":"ok","metadata":{"sessionId":"ses_sub_1"},"time":{"start":1710000001300,"end":1710000001800}}}}`,
		`{"type":"text","timestamp":1710000002200,"sessionID":"ses_oc_rev_1","part":{"id":"prt_txt1","type":"text","text":"{\"verdict\":\"approve\",\"summary\":\"Looks clean (` + meliousSecret + `)\"}","time":{"start":1710000001900,"end":1710000002200}}}`,
		`{"type":"step_finish","timestamp":1710000002500,"sessionID":"ses_oc_rev_1","part":{"id":"prt_f1","type":"step-finish","reason":"stop","tokens":{"input":1400,"output":110,"reasoning":45,"cache":{"read":500,"write":0}}}}`,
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
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		scoreMu.Lock()
		scores = append(scores, payload)
		scoreMu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"sc-oc-1"}`))
	}))
	defer lfSrv.Close()

	lfClient, err := langfuse.NewClient(langfuse.Config{
		BaseURL:   lfSrv.URL,
		PublicKey: "pk-lf-ocPub",
		SecretKey: "sk-lf-ocSec",
	})
	if err != nil {
		t.Fatalf("langfuse.NewClient: %v", err)
	}

	trajDir := t.TempDir()
	parsed, err := ParseAgyOutput(openCodeStdout)
	if err != nil {
		t.Fatalf("ParseAgyOutput(opencode): %v", err)
	}

	rt := Runtime{
		Tracer:        tracer,
		Langfuse:      lfClient,
		TrajectoryDir: trajDir,
	}
	runID := "33333333-3333-3333-3333-333333333333"
	jobID := runID + "-code-review-1"
	hctx := newFakeHatchetContext(context.Background(), runID)

	startTime := time.Now().UTC().Add(-3 * time.Second)
	endTime := time.Now().UTC()
	RecordAgyAttemptTelemetry(hctx, rt, AgyTelemetryEvent{
		Spec: AgyStepSpec{
			Workflow:   "dev-flow",
			Stage:      "code-review",
			Cycle:      1,
			Model:      "melious/glm-5.3",
			PromptName: prompts.CodeReviewer,
			Prompt:     "Review diff with secret " + meliousSecret,
			JSONSchema: ReviewVerdictSchema,
			IssueID:    "SAC-442",
			Repo:       "sachin/hatchery",
		},
		Runner:    "opencode",
		Attempt:   0,
		StartTime: startTime,
		EndTime:   endTime,
		Result:    microvm.Result{ID: jobID, State: "completed"},
		Stdout:    openCodeStdout,
		Parsed:    parsed,
	})

	// 1. Verify ATIF-v1.6 file has agent.name == "opencode", model_name == "melious/glm-5.3", and zero secret leaks.
	rawATIF, err := os.ReadFile(filepath.Join(trajDir, jobID+".atif.json"))
	if err != nil {
		t.Fatalf("read ATIF file: %v", err)
	}
	if strings.Contains(string(rawATIF), meliousSecret) {
		t.Fatal("ATIF file leaked Melious API key")
	}
	var doc trajectory.ATIF
	if err := json.Unmarshal(rawATIF, &doc); err != nil {
		t.Fatalf("unmarshal ATIF: %v", err)
	}
	if doc.SchemaVersion != trajectory.ATIFSchemaVersion {
		t.Fatalf("ATIF SchemaVersion = %q, want %q", doc.SchemaVersion, trajectory.ATIFSchemaVersion)
	}
	if doc.Agent.Name != "opencode" || doc.Agent.ModelName != "melious/glm-5.3" {
		t.Fatalf("ATIF Agent = %+v, want {Name:opencode ModelName:melious/glm-5.3}", doc.Agent)
	}
	if doc.FinalMetrics.TotalPromptTokens != 1400 || doc.FinalMetrics.TotalCompletionTokens != 110 || doc.FinalMetrics.TotalCachedTokens != 500 {
		t.Fatalf("unexpected ATIF FinalMetrics: %+v", doc.FinalMetrics)
	}

	// 2. Verify OTLP parent + child spans, model ID, agent name, verdict, and secret redaction.
	spans := memExp.GetSpans()
	var parentSpan *tracetest.SpanStub
	seenTypes := map[string]int{}
	hasErroredBash := false
	hasOpenCodeTurn := false
	for i := range spans {
		sp := &spans[i]
		attrs := spanAttrMap(sp.Attributes)
		if obsType, ok := attrs["langfuse.observation.type"]; ok {
			seenTypes[obsType.AsString()]++
		}
		if sp.Name == "opencode.code-review" {
			parentSpan = sp
		}
		if strings.HasPrefix(sp.Name, "opencode.turn.") {
			hasOpenCodeTurn = true
		}
		if sp.Name == "tool.bash" && sp.Status.Code == codes.Error {
			hasErroredBash = true
		}
		for _, kv := range sp.Attributes {
			if strings.Contains(fmt.Sprint(kv.Value.AsInterface()), meliousSecret) {
				t.Fatalf("span %s attribute %s leaked Melious API key", sp.Name, kv.Key)
			}
		}
	}
	if parentSpan == nil {
		t.Fatal("missing parent opencode.code-review span")
	}
	if !hasOpenCodeTurn {
		t.Fatal("missing child opencode.turn.* generation span")
	}
	if !hasErroredBash {
		t.Fatal("expected tool.bash span with codes.Error")
	}
	if seenTypes["generation"] < 1 || seenTypes["tool"] < 4 || seenTypes["agent"] < 2 {
		t.Fatalf("unexpected observation type counts: %+v", seenTypes)
	}

	pAttrs := spanAttrMap(parentSpan.Attributes)
	if got := pAttrs["hatchery.agent"].AsString(); got != "opencode" {
		t.Fatalf("hatchery.agent = %q, want opencode", got)
	}
	if got := pAttrs["gen_ai.request.model"].AsString(); got != "melious/glm-5.3" {
		t.Fatalf("gen_ai.request.model = %q, want melious/glm-5.3", got)
	}
	if got := pAttrs["hatchery.review_verdict"].AsString(); got != "approve" {
		t.Fatalf("hatchery.review_verdict = %q, want approve", got)
	}
	if pAttrs["gen_ai.usage.input_tokens"].AsInt64() != 1400 || pAttrs["gen_ai.usage.output_tokens"].AsInt64() != 110 {
		t.Fatalf("unexpected token attributes: %+v", pAttrs)
	}
	if !slices.Equal(pAttrs["hatchery.skills_read"].AsStringSlice(), []string{"openspec-verify-change"}) {
		t.Fatalf("hatchery.skills_read = %v", pAttrs["hatchery.skills_read"].AsStringSlice())
	}
	if !slices.Equal(pAttrs["hatchery.instructions_read"].AsStringSlice(), []string{"AGENTS.md"}) {
		t.Fatalf("hatchery.instructions_read = %v", pAttrs["hatchery.instructions_read"].AsStringSlice())
	}

	scoreMu.Lock()
	defer scoreMu.Unlock()
	scoreByName := make(map[string]float64, len(scores))
	for _, s := range scores {
		name, _ := s["name"].(string)
		val, _ := s["value"].(float64)
		scoreByName[name] = val
	}
	if scoreByName[langfuse.ScoreToolErrorRate] != 0.25 {
		t.Fatalf("unexpected tool_error_rate score: %+v", scores)
	}
	if scoreByName[langfuse.ScoreFileReadCalls] != 2 {
		t.Fatalf("unexpected file_read_calls score: %+v", scores)
	}
	if scoreByName[langfuse.ScorePeakTurnInputTokens] != 1400 {
		t.Fatalf("unexpected peak_turn_input_tokens score: %+v", scores)
	}
}

func TestCodeGraphTelemetryAttributesScoresAndATIF(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	var scoreMu sync.Mutex
	scoreByName := make(map[string]float64)
	lfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode score: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		scoreMu.Lock()
		name, _ := payload["name"].(string)
		val, _ := payload["value"].(float64)
		scoreByName[name] = val
		scoreMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(lfSrv.Close)

	stdout := strings.Join([]string{
		`{"event":"init","conversation_id":"cg-conv-1","init":{"model":"gemini-4-neon-high"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"codegraph_explore","tool_info":{"name":"codegraph_explore","parameters":{"query":"RunAgyStep"},"output":"ok"}}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"command":"rg foo internal/ && codegraph affected --stdin"},"output":"ok"}}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"a","usage":{"input_tokens":800,"output_tokens":50}}}`,
		`{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"agent_response","text_delta":"b","usage":{"input_tokens":2300,"output_tokens":75}}}`,
		`{"event":"result","result":{"conversation_id":"cg-conv-1","status":"SUCCESS","usage":{"input_tokens":3100,"output_tokens":125,"total_tokens":3225}}}`,
	}, "\n")

	trajDir := t.TempDir()
	lfClient, err := langfuse.NewClient(langfuse.Config{BaseURL: lfSrv.URL, PublicKey: "pk", SecretKey: "sk"})
	if err != nil {
		t.Fatalf("langfuse.NewClient: %v", err)
	}
	rt := Runtime{
		Tracer:        tp.Tracer("hatchery-test"),
		Langfuse:      lfClient,
		TrajectoryDir: trajDir,
	}
	RecordAgyAttemptTelemetry(nil, rt, AgyTelemetryEvent{
		Spec: AgyStepSpec{
			Workflow:        "dev-flow",
			Stage:           "design",
			Cycle:           1,
			Model:           "gemini-4-neon-high",
			Prompt:          "Design feature",
			IssueID:         "SAC-900",
			Repo:            "sachin/hatchery-test",
			WorkflowRunID:   "wf-cg-1",
			EnableCodeGraph: true,
		},
		Runner:    "agy",
		StartTime: time.Now().Add(-5 * time.Second).UTC(),
		EndTime:   time.Now().UTC(),
		Result:    microvm.Result{ID: "job-cg-1"},
		Stdout:    stdout,
		Stderr:    "some log\n[hatchery:codegraph] status=ok mode=init duration_ms=1420\n",
	})

	spans := exporter.GetSpans()
	if len(spans) == 0 {
		t.Fatal("expected emitted OTel spans")
	}
	var parentAttrs map[string]attribute.Value
	for _, sp := range spans {
		if sp.Name == "agy.design" {
			parentAttrs = make(map[string]attribute.Value, len(sp.Attributes))
			for _, a := range sp.Attributes {
				parentAttrs[string(a.Key)] = a.Value
			}
		}
	}
	if parentAttrs == nil {
		t.Fatalf("missing agy.design parent span in %d spans", len(spans))
	}
	if !parentAttrs["hatchery.codegraph.enabled"].AsBool() {
		t.Error("expected hatchery.codegraph.enabled=true")
	}
	if got := parentAttrs["hatchery.codegraph.calls"].AsInt64(); got != 2 {
		t.Errorf("hatchery.codegraph.calls = %d, want 2", got)
	}
	if !parentAttrs["hatchery.codegraph.index_ok"].AsBool() || parentAttrs["hatchery.codegraph.index_ms"].AsInt64() != 1420 || parentAttrs["hatchery.codegraph.index_mode"].AsString() != "init" {
		t.Errorf("unexpected index attrs: ok=%v ms=%d mode=%q",
			parentAttrs["hatchery.codegraph.index_ok"].AsBool(),
			parentAttrs["hatchery.codegraph.index_ms"].AsInt64(),
			parentAttrs["hatchery.codegraph.index_mode"].AsString())
	}
	if got := parentAttrs["hatchery.tool.search_calls"].AsInt64(); got != 1 {
		t.Errorf("hatchery.tool.search_calls = %d, want 1", got)
	}
	if got := parentAttrs["hatchery.tokens.peak_turn_input"].AsInt64(); got != 2300 {
		t.Errorf("hatchery.tokens.peak_turn_input = %d, want 2300", got)
	}
	if !slices.Contains(parentAttrs["langfuse.trace.tags"].AsStringSlice(), "codegraph:on") {
		t.Errorf("expected codegraph:on tag, got %v", parentAttrs["langfuse.trace.tags"].AsStringSlice())
	}

	scoreMu.Lock()
	defer scoreMu.Unlock()
	if scoreByName[langfuse.ScoreCodeGraphCalls] != 2 || scoreByName[langfuse.ScoreSearchCalls] != 1 || scoreByName[langfuse.ScorePeakTurnInputTokens] != 2300 {
		t.Fatalf("unexpected discovery scores: %+v", scoreByName)
	}
}

type failingScorePoster struct{}

func (failingScorePoster) PostScore(context.Context, langfuse.ScoreInput) error {
	return errors.New("langfuse unavailable")
}

func TestWithSandboxStreamPropagatesMacOSMetadata(t *testing.T) {
	pub := &flowtest.FakeCockpitPublisher{}
	macRT := Runtime{
		Sandbox: HatchetMacSandboxRunner{cacheKey: "sachin/ios-app"},
		Cockpit: pub,
	}.WithSandboxStream("SAC-427", "sachin/ios-app", "build")
	macRunner, ok := macRT.Sandbox.(HatchetMacSandboxRunner)
	if !ok || macRunner.issueID != "SAC-427" || macRunner.repo != "sachin/ios-app" || macRunner.phase != "build" {
		t.Fatalf("unexpected mac runner stream metadata: %+v", macRunner)
	}
}
