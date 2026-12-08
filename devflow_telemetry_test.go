package main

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

	"hatchery/internal/forge"
	"hatchery/internal/langfuse"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
	"hatchery/internal/trajectory"
)

func spanAttrMap(attrs []attribute.KeyValue) map[string]attribute.Value {
	m := make(map[string]attribute.Value, len(attrs))
	for _, kv := range attrs {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

func TestBuildAgyCommandUsesStreamJSONAndBackwardsCompatibleParser(t *testing.T) {
	cmd := buildAgyCommand("inspect repo", agyModePlan, reviewVerdictSchema)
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
	out, err := parseAgyOutput(stream)
	if err != nil {
		t.Fatalf("parseAgyOutput(stream-json) error = %v", err)
	}
	if out.ConversationID != "c-42" || out.Status != "SUCCESS" || out.Response != "stream ok" {
		t.Fatalf("unexpected parsed stream result: %+v", out)
	}
	verdict, err := parseAgyReviewVerdict(out)
	if err != nil || verdict.Verdict != "approve" {
		t.Fatalf("parseAgyReviewVerdict(stream) = (%+v, %v)", verdict, err)
	}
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
	promptStore := mustTestPrompts(t)
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			return microvm.Result{
				ID:     "11111111-2222-3333-4444-555555555555-" + call.stage + "-1",
				State:  "completed",
				Stdout: streamStdout,
			}, nil
		},
	}
	fg := &fakeForgeProvider{
		prResp: forge.PullRequest{Number: 17, HTMLURL: "https://forgejo.local/sachin/hatchery/pulls/17", HeadSHA: "abc1234"},
	}
	rt := devFlowRuntime{
		sandbox:       sb,
		prompts:       promptStore,
		forge:         func(_, _ string) (forge.Provider, error) { return fg, nil },
		tracer:        tracer,
		langfuse:      lfClient,
		trajectoryDir: trajDir,
	}

	rootCtx, rootSpan := tracer.Start(context.Background(), "hatchet.start_step_run")
	rootTraceID := rootSpan.SpanContext().TraceID().String()

	dctx := &fakeDurableContext{
		ctx:   rootCtx,
		runID: "11111111-2222-3333-4444-555555555555",
		parentState: devFlowState{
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

	state, err := handleCodeReview(dctx, devFlowInput{IssueID: "SAC-316", Repo: "sachin/hatchery"}, nil, rt)
	if err != nil {
		t.Fatalf("handleCodeReview: %v", err)
	}
	dctx.parentState = state
	state, err = handleCIAndFix(dctx, devFlowInput{IssueID: "SAC-316", Repo: "sachin/hatchery"}, nil, rt)
	if err != nil {
		t.Fatalf("handleCIAndFix: %v", err)
	}
	dctx.parentState = state
	state, err = handlePRReview(dctx, devFlowInput{IssueID: "SAC-316", Repo: "sachin/hatchery", WaitForHuman: false}, nil, rt)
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

type failingScorePoster struct{}

func (failingScorePoster) PostScore(_ context.Context, _ langfuse.ScoreInput) error {
	return errors.New("langfuse temporarily unavailable")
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
	t.Setenv("LINEAR_CLIENT_ID", "")
	t.Setenv("LINEAR_CLIENT_SECRET", "")

	rt, err := newDevFlowRuntime(nil, sandboxHTTP, tp.Tracer("hatchery-test"))
	if err != nil {
		t.Fatalf("newDevFlowRuntime: %v", err)
	}
	rt.langfuse = failingScorePoster{}

	hctx := newFakeHatchetContext(context.Background(), runID)
	res, err := runStandaloneSandboxJob(hctx, sandboxHTTP, rt, workspaceInput{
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
	recordStandaloneSandboxTelemetry(hctx, rt, workspaceInput{Command: "echo hi"}, 1, time.Now(), time.Now(), microvm.Result{Stdout: "plain stdout"}, nil)
	recordStandaloneSandboxTelemetry(hctx, rt, workspaceInput{Command: "echo empty"}, 1, time.Now(), time.Now(), microvm.Result{}, nil)

	// Cover runStandaloneSandboxJob default stage/cycle branch.
	if _, err := runStandaloneSandboxJob(hctx, sandboxHTTP, rt, workspaceInput{
		Command:     "agy -p hi --output-format stream-json",
		Credentials: []string{microvm.CredentialAgy},
	}); err != nil {
		t.Fatalf("runStandaloneSandboxJob default stage: %v", err)
	}

	// Cover executeAgyAttempt error branches (non-auth runErr, invalid stdout, non-auth status ERROR).
	errRT := devFlowRuntime{
		sandbox: &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				switch call.stage {
				case "err-run":
					return microvm.Result{ID: "j1"}, errors.New("vm crashed")
				case "err-parse":
					return microvm.Result{ID: "j2", Stdout: "not json at all"}, nil
				default:
					return microvm.Result{ID: "j3", Stdout: `{"status":"ERROR","error":"bad schema"}`}, nil
				}
			},
		},
		tracer: tp.Tracer("hatchery-test"),
	}
	for _, stg := range []string{"err-run", "err-parse", "err-status"} {
		if _, _, _, err := executeAgyAttempt(hctx, errRT, agyStepSpec{Stage: stg, Cycle: 1}, "agy", 0); err == nil {
			t.Fatalf("expected error for stage %s", stg)
		}
	}

	// Cover fallback helpers (nil context, multi-cycle stage_first_pass=0, failed CI ci_first_pass=0).
	rt.recordStageFirstPass(hctx, "design-review", 2, true)
	rt.recordCIFirstPass(hctx, devFlowState{CIPassed: true, CICycles: 2})
	if safeWorkflowRunID(nil, "fallback-id") != "fallback-id" || safeWorkflowRunID(nil, "") != "" {
		t.Fatal("unexpected safeWorkflowRunID fallback")
	}
	if sha256Hex("") != "" || rt.promptTemplateSHA256(prompts.Name(""), "abc") == "" {
		t.Fatal("unexpected sha256 fallback")
	}
}
