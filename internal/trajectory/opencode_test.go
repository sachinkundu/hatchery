package trajectory

import (
	"encoding/json"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseOpenCodeMultiStepLifecycleAndATIF(t *testing.T) {
	melKey := "sk-mel-" + "abcDEF123456_xyz"
	melEnvVal := "secretMeliousToken99"

	stream := strings.Join([]string{
		"opencode: non-json bootstrap notice",
		`{"type":"step_start","timestamp":1765376700000,"sessionID":"ses_review_01","model":"melious/glm-5.3","part":{"id":"prt_1","type":"step-start"}}`,
		`{"type":"reasoning","timestamp":1765376700400,"sessionID":"ses_review_01","part":{"id":"prt_2","type":"reasoning","text":"Inspecting instructions and skills with MELIOUS_API_KEY=` + melEnvVal + `","time":{"start":1765376700100,"end":1765376700400}}}`,
		`{"type":"tool_use","timestamp":1765376700800,"sessionID":"ses_review_01","part":{"id":"prt_3","type":"tool","callID":"call_read_1","tool":"read","state":{"status":"completed","input":{"filePath":"/work/workspace/AGENTS.md"},"output":"# Hatchery Rules","title":"AGENTS.md","time":{"start":1765376700500,"end":1765376700750}}}}`,
		`{"type":"tool_use","timestamp":1765376701100,"sessionID":"ses_review_01","part":{"id":"prt_4","type":"tool","callID":"call_read_2","tool":"read","state":{"status":"completed","input":{"filePath":"/work/workspace/.agents/skills/openspec-verify-change/SKILL.md"},"output":"Verify skill instructions","title":"SKILL.md","time":{"start":1765376700850,"end":1765376701050}}}}`,
		`{"type":"tool_use","timestamp":1765376701300,"sessionID":"ses_review_01","part":{"id":"prt_5","type":"tool","callID":"call_read_3","tool":"read","state":{"status":"completed","input":{"path":"/work/workspace/GEMINI.md"},"output":"Gemini guide","time":{"start":1765376701150,"end":1765376701250}}}}`,
		`{"type":"tool_use","timestamp":1765376701800,"sessionID":"ses_review_01","part":{"id":"prt_6","type":"tool","callID":"call_bash_ok","tool":"bash","state":{"status":"completed","input":{"command":"cat CLAUDE.md && go vet ./..."},"output":"ok","metadata":{"exitCode":0},"time":{"start":1765376701400,"end":1765376701750}}}}`,
		`{"type":"tool_use","timestamp":1765376702900,"sessionID":"ses_review_01","part":{"id":"prt_7","type":"tool","callID":"call_shell_fail","tool":"shell","state":{"status":"completed","input":{"command":"MELIOUS_API_KEY=\"` + melEnvVal + `\" go test ./..."},"output":"FAIL hatchery/internal/trajectory\nleaked ` + melKey + `","metadata":{"exitCode":1},"time":{"start":1765376701900,"end":1765376702800}}}}`,
		`{"type":"tool_use","timestamp":1765376704200,"sessionID":"ses_review_01","part":{"id":"prt_8","type":"tool","callID":"call_task_1","tool":"task","state":{"status":"completed","input":{"subagent_type":"explore","description":"Audit error paths","prompt":"Inspect auth using ` + melKey + `"},"output":{"findings":0,"melious_api_key":"` + melEnvVal + `"},"title":"Audit error paths","metadata":{"sessionId":"ses_sub_42"},"time":{"start":1765376703000,"end":1765376704100}}}}`,
		`{"type":"tool_use","timestamp":1765376704500,"sessionID":"ses_review_01","part":{"id":"prt_9","type":"tool","callID":"call_grep_1","tool":"grep","state":{"status":"completed","input":{"pattern":"Parse"},"output":"parser.go:132","time":{"start":1765376704300,"end":1765376704450}}}}`,
		`{"type":"step_finish","timestamp":1765376704600,"sessionID":"ses_review_01","part":{"id":"prt_10","type":"step-finish","reason":"tool-calls","cost":0.0021,"tokens":{"total":2400,"input":1800,"output":300,"reasoning":300,"cache":{"read":600,"write":100}}}}`,
		`{"type":"step_start","timestamp":1765376705000,"sessionID":"ses_review_01","part":{"id":"prt_11","type":"step-start"}}`,
		`{"type":"text","timestamp":1765376705800,"sessionID":"ses_review_01","part":{"id":"prt_12","type":"text","text":"{\"verdict\":\"approve\",\"summary\":\"All checks verified cleanly\"}","time":{"start":1765376705100,"end":1765376705800}}}`,
		`{"type":"step_finish","timestamp":1765376706000,"sessionID":"ses_review_01","part":{"id":"prt_13","type":"step-finish","reason":"stop","cost":0.0014,"tokens":{"input":1200,"output":150,"reasoning":50,"cache":{"read":900,"write":0}}}}`,
	}, "\n")

	parsed := Parse(stream)
	if parsed.AgentName != "opencode" {
		t.Fatalf("AgentName = %q, want opencode", parsed.AgentName)
	}
	if parsed.ConversationID != "ses_review_01" {
		t.Fatalf("ConversationID = %q, want ses_review_01", parsed.ConversationID)
	}
	if parsed.Init == nil || parsed.Init.Model != "melious/glm-5.3" {
		t.Fatalf("Init = %+v, want melious/glm-5.3", parsed.Init)
	}
	if len(parsed.Steps) != 9 {
		t.Fatalf("len(Steps) = %d, want 9 (1 reasoning + 7 tools + 1 text)", len(parsed.Steps))
	}

	// Verify step types match agy/OTEL conventions ("agent_response" and "tool").
	if parsed.Steps[0].Type != "agent_response" || parsed.Steps[1].Type != "tool" || parsed.Steps[8].Type != "agent_response" {
		t.Fatalf("unexpected step types: [0]=%q [1]=%q [8]=%q", parsed.Steps[0].Type, parsed.Steps[1].Type, parsed.Steps[8].Type)
	}
	// Verify tool duration computed from state.time ms.
	if math.Abs(parsed.Steps[1].DurationSeconds-0.25) > 0.001 {
		t.Fatalf("step 1 DurationSeconds = %v, want 0.25", parsed.Steps[1].DurationSeconds)
	}
	// Verify per-turn token usage attached to turn's agent_response step.
	if parsed.Steps[0].Usage == nil || parsed.Steps[0].Usage.InputTokens != 1800 || parsed.Steps[0].Usage.TotalTokens != 2400 {
		t.Fatalf("step 0 Usage = %+v, want turn 1 tokens", parsed.Steps[0].Usage)
	}
	if parsed.Steps[8].Usage == nil || parsed.Steps[8].Usage.InputTokens != 1200 || parsed.Steps[8].Usage.TotalTokens != 1400 {
		t.Fatalf("step 8 Usage = %+v, want turn 2 tokens (computed total 1400)", parsed.Steps[8].Usage)
	}

	// Verify behavioral Summary extraction.
	wantSkills := []string{"openspec-verify-change"}
	if !slices.Equal(parsed.Summary.SkillsRead, wantSkills) {
		t.Fatalf("SkillsRead = %v, want %v", parsed.Summary.SkillsRead, wantSkills)
	}
	wantInstructions := []string{"AGENTS.md", "GEMINI.md", "CLAUDE.md"}
	if !slices.Equal(parsed.Summary.InstructionsRead, wantInstructions) {
		t.Fatalf("InstructionsRead = %v, want %v", parsed.Summary.InstructionsRead, wantInstructions)
	}
	if parsed.Summary.ToolCallCount != 7 || parsed.Summary.ToolErrorCount != 1 {
		t.Fatalf("tool counts = (%d, %d), want (7, 1)", parsed.Summary.ToolCallCount, parsed.Summary.ToolErrorCount)
	}
	if len(parsed.Summary.FailedCommands) != 1 {
		t.Fatalf("FailedCommands = %+v, want 1 failed shell command", parsed.Summary.FailedCommands)
	}
	fc := parsed.Summary.FailedCommands[0]
	if strings.Contains(fc.Command, melEnvVal) || strings.Contains(fc.Error, melKey) {
		t.Fatalf("FailedCommands leaked secret: %+v", fc)
	}
	if !strings.Contains(fc.Command, "go test ./...") || !strings.Contains(fc.Error, "exit code 1") {
		t.Fatalf("unexpected FailedCommand details: %+v", fc)
	}
	if len(parsed.Summary.Subagents) != 1 {
		t.Fatalf("Subagents = %+v, want 1", parsed.Summary.Subagents)
	}
	sub := parsed.Summary.Subagents[0]
	if sub.TypeName != "explore" || sub.Role != "Audit error paths" || sub.ConversationID != "ses_sub_42" {
		t.Fatalf("unexpected SubagentRef: %+v", sub)
	}

	// Verify Result envelope and summed token usage (turn 1 explicit total + turn 2 computed total).
	if parsed.Result == nil {
		t.Fatal("expected non-nil Result")
	}
	if parsed.Result.ConversationID != "ses_review_01" || parsed.Result.Status != "success" || parsed.Result.FinishedReason != "stop" {
		t.Fatalf("unexpected Result header: %+v", parsed.Result)
	}
	if parsed.Result.NumTurns != 2 {
		t.Fatalf("Result.NumTurns = %d, want 2", parsed.Result.NumTurns)
	}
	if math.Abs(parsed.Result.DurationSeconds-6.0) > 0.001 {
		t.Fatalf("Result.DurationSeconds = %v, want 6.0", parsed.Result.DurationSeconds)
	}
	if parsed.Result.Usage == nil ||
		parsed.Result.Usage.InputTokens != 3000 ||
		parsed.Result.Usage.OutputTokens != 450 ||
		parsed.Result.Usage.ThinkingTokens != 350 ||
		parsed.Result.Usage.CacheReadTokens != 1500 ||
		parsed.Result.Usage.TotalTokens != 3800 {
		t.Fatalf("Result.Usage = %+v, want input=3000 output=450 thinking=350 cache=1500 total=3800", parsed.Result.Usage)
	}
	// Verify JSON review verdict preserved cleanly in Result.Response.
	var verdict struct {
		Verdict string `json:"verdict"`
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(parsed.Result.Response), &verdict); err != nil {
		t.Fatalf("unmarshal Result.Response JSON verdict %q: %v", parsed.Result.Response, err)
	}
	if verdict.Verdict != "approve" {
		t.Fatalf("verdict = %q, want approve", verdict.Verdict)
	}

	// Verify zero secret leakage across the entire Parsed struct.
	parsedJSON, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("marshal Parsed: %v", err)
	}
	for _, secret := range []string{melKey, melEnvVal} {
		if strings.Contains(string(parsedJSON), secret) {
			t.Fatalf("Parsed JSON leaked secret %q:\n%s", secret, string(parsedJSON))
		}
	}

	// Verify BuildATIF produces valid ATIF-v1.6 with Agent.Name == "opencode".
	start := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
	atif := BuildATIF(parsed, BuildOptions{
		Model:         "melious/glm-5.3",
		Prompt:        "Review diff with MELIOUS_API_KEY=" + melEnvVal + " and " + melKey,
		StartTime:     start,
		JobID:         "job-oc-1",
		WorkflowRunID: "wf-oc-1",
		IssueID:       "SAC-439",
		Repo:          "sachin/hatchery",
		Stage:         "code-review",
		Cycle:         1,
		PromptName:    "code_reviewer",
		PromptSHA256:  "cafebabe",
	})
	if atif.SchemaVersion != ATIFSchemaVersion {
		t.Fatalf("SchemaVersion = %q, want %q", atif.SchemaVersion, ATIFSchemaVersion)
	}
	if atif.Agent.Name != "opencode" || atif.Agent.ModelName != "melious/glm-5.3" || atif.SessionID != "ses_review_01" {
		t.Fatalf("unexpected ATIF header: %+v", atif)
	}
	if atif.FinalMetrics.TotalPromptTokens != 3000 ||
		atif.FinalMetrics.TotalCompletionTokens != 450 ||
		atif.FinalMetrics.TotalCachedTokens != 1500 ||
		atif.FinalMetrics.TotalSteps != len(atif.Steps) {
		t.Fatalf("unexpected FinalMetrics: %+v", atif.FinalMetrics)
	}
	if atif.Extra == nil {
		t.Fatal("expected non-nil ATIF Extra")
	}
	meta := atif.Extra.Hatchery
	if !slices.Equal(meta.SkillsRead, wantSkills) ||
		!slices.Equal(meta.InstructionsRead, wantInstructions) ||
		meta.ToolCallCount != 7 ||
		meta.ToolErrorCount != 1 ||
		meta.Status != "success" ||
		meta.FinishedReason != "stop" {
		t.Fatalf("unexpected ATIF HatcheryMeta: %+v", meta)
	}

	dir := t.TempDir()
	writtenPath, err := WriteATIFFile(dir, "job-oc-1", atif)
	if err != nil {
		t.Fatalf("WriteATIFFile: %v", err)
	}
	diskBytes, err := os.ReadFile(writtenPath)
	if err != nil {
		t.Fatalf("read ATIF file: %v", err)
	}
	for _, secret := range []string{melKey, melEnvVal} {
		if strings.Contains(string(diskBytes), secret) {
			t.Fatalf("ATIF file on disk leaked secret %q", secret)
		}
	}
}

func TestParseOpenCodeErrorsAndRedaction(t *testing.T) {
	melKey := "sk-mel-" + "errorLeakSecret999"
	melEnvVal := "envErrorSecret123"

	t.Run("root error object with data.message and tool status error", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"type":"step_start","timestamp":1765376800000,"sessionID":"ses_err_1","model":{"providerID":"melious","modelID":"glm-5.3-flash"},"part":{"type":"step-start"}}`,
			`{"type":"tool_use","timestamp":1765376800500,"sessionID":"ses_err_1","part":{"type":"tool","callID":"call_e1","tool":"edit","state":{"status":"error","input":{"path":"main.go"},"error":"permission denied for ` + melKey + `"}}}`,
			`{"type":"tool_use","timestamp":1765376800700,"sessionID":"ses_err_1","part":{"type":"tool","callID":"call_e2","tool":"write","state":{"status":"error","input":{"path":"out.go"},"title":"write denied"}}}`,
			`{"type":"error","timestamp":1765376801000,"sessionID":"ses_err_1","error":{"name":"APIError","data":{"message":"401 Unauthorized using MELIOUS_API_KEY=` + melEnvVal + ` and ` + melKey + `"}}}`,
		}, "\n")

		parsed := Parse(stream)
		if parsed.AgentName != "opencode" {
			t.Fatalf("AgentName = %q, want opencode", parsed.AgentName)
		}
		if parsed.Init == nil || parsed.Init.Model != "melious/glm-5.3-flash" {
			t.Fatalf("Init.Model = %+v, want melious/glm-5.3-flash", parsed.Init)
		}
		if parsed.Result == nil || parsed.Result.Status != "error" {
			t.Fatalf("Result = %+v, want status=error", parsed.Result)
		}
		if !strings.Contains(parsed.Result.Error, "APIError:") || !strings.Contains(parsed.Result.Error, "401 Unauthorized") {
			t.Fatalf("Result.Error = %q", parsed.Result.Error)
		}
		if strings.Contains(parsed.Result.Error, melKey) || strings.Contains(parsed.Result.Error, melEnvVal) {
			t.Fatalf("Result.Error leaked secret: %q", parsed.Result.Error)
		}
		if parsed.Summary.ToolCallCount != 2 || parsed.Summary.ToolErrorCount != 2 {
			t.Fatalf("tool counts = (%d, %d), want (2, 2)", parsed.Summary.ToolCallCount, parsed.Summary.ToolErrorCount)
		}
		if parsed.Steps[0].Tool == nil || parsed.Steps[0].Tool.Error == nil || strings.Contains(parsed.Steps[0].Tool.Error.Message, melKey) {
			t.Fatalf("step 0 tool error leaked secret or missing: %+v", parsed.Steps[0].Tool)
		}
		if parsed.Steps[1].Tool == nil || parsed.Steps[1].Tool.Error == nil || parsed.Steps[1].Tool.Error.Message != "write denied" {
			t.Fatalf("step 1 tool error = %+v, want write denied", parsed.Steps[1].Tool)
		}
	})

	t.Run("string error and part.error fallback", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"type":"error","timestamp":1765376810000,"sessionID":"ses_err_2","error":"upstream timeout with ` + melKey + `"}`,
			`{"type":"error","timestamp":1765376811000,"sessionID":"ses_err_2","error":null,"part":{"error":{"name":"ProviderError","message":"quota exceeded"}}}`,
		}, "\n")

		parsed := Parse(stream)
		if parsed.Result == nil || parsed.Result.Status != "error" {
			t.Fatalf("Result = %+v, want status=error", parsed.Result)
		}
		if strings.Contains(parsed.Result.Error, melKey) {
			t.Fatalf("Result.Error leaked secret: %q", parsed.Result.Error)
		}
		if !strings.Contains(parsed.Result.Error, "upstream timeout") || !strings.Contains(parsed.Result.Error, "ProviderError: quota exceeded") {
			t.Fatalf("Result.Error = %q", parsed.Result.Error)
		}
	})
}

func TestParseOpenCodePartialTruncatedAndIncrementalUpdates(t *testing.T) {
	// Simulates a stream with:
	// 1. Turn 1 text before tools (must NOT pollute final Result.Response when Turn 2 has text, or preserved if Turn 2 is truncated before text)
	// 2. Running -> completed tool_use update sharing the same callID
	// 3. Truncated mid-turn tool_use (status: "running") and truncated trailing JSON line
	stream := strings.Join([]string{
		`{"type":"step_start","timestamp":1765376900000,"sessionID":"ses_partial_1","part":{"type":"step-start"}}`,
		`{"type":"text","timestamp":1765376900200,"sessionID":"ses_partial_1","part":{"id":"p_t1","type":"text","text":"Checking repo..."}}`,
		`{"type":"tool_use","timestamp":1765376900300,"sessionID":"ses_partial_1","part":{"type":"tool","callID":"c_1","tool":"glob","state":{"status":"running","input":{"pattern":"**/*.go"}}}}`,
		`{"type":"tool_use","timestamp":1765376900600,"sessionID":"ses_partial_1","part":{"type":"tool","callID":"c_1","tool":"glob","state":{"status":"completed","input":{"pattern":"**/*.go"},"output":"main.go\nparser.go","time":{"start":1765376900300,"end":1765376900600}}}}`,
		`{"type":"step_finish","timestamp":1765376900700,"sessionID":"ses_partial_1","part":{"type":"step-finish","reason":"tool-calls","tokens":{"input":500,"output":40}}}`,
		`{"type":"step_start","timestamp":1765376901000,"sessionID":"ses_partial_1","part":{"type":"step-start"}}`,
		`{"type":"tool_use","timestamp":1765376901200,"sessionID":"ses_partial_1","part":{"type":"tool","callID":"c_2","tool":"bash","state":{"status":"running","input":{"command":"go test -race ./..."}}}}`,
		`{"type":"text","timestamp":1765376901500,"sessionID":"ses_partial_1","part":{"type":"text","text":"truncated mid-line`,
	}, "\n")

	parsed := Parse(stream)
	if parsed.AgentName != "opencode" || parsed.ConversationID != "ses_partial_1" {
		t.Fatalf("unexpected header: %+v", parsed)
	}
	// c_1 updated in place (not duplicated), plus turn 1 text, plus running c_2 = 3 steps total.
	if len(parsed.Steps) != 3 {
		t.Fatalf("len(Steps) = %d, want 3 (text + deduped glob + running bash): %+v", len(parsed.Steps), parsed.Steps)
	}
	if parsed.Steps[1].Incomplete || parsed.Steps[1].State != "DONE" || parsed.Steps[1].Tool.Output != "main.go\nparser.go" {
		t.Fatalf("expected c_1 updated to completed, got %+v", parsed.Steps[1])
	}
	last := parsed.Steps[2]
	if !last.Incomplete || last.State != "incomplete" || last.ToolName != "bash" {
		t.Fatalf("expected final running bash step marked incomplete, got %+v", last)
	}
	if parsed.Result == nil || parsed.Result.Response != "Checking repo..." {
		t.Fatalf("expected fallback to last non-empty turn text, got %+v", parsed.Result)
	}
	if parsed.Summary.Usage.InputTokens != 500 || parsed.Summary.Usage.TotalTokens != 540 {
		t.Fatalf("expected completed turn 1 usage preserved, got %+v", parsed.Summary.Usage)
	}

	atif := BuildATIF(parsed, BuildOptions{JobID: "job-oc-partial", Prompt: "Run tests"})
	if atif.Agent.Name != "opencode" {
		t.Fatalf("ATIF Agent.Name = %q, want opencode", atif.Agent.Name)
	}
	// Find the incomplete bash step in ATIF.
	foundIncomplete := false
	for _, st := range atif.Steps {
		if st.Extra != nil && st.Extra["incomplete"] == true {
			foundIncomplete = true
			break
		}
	}
	if !foundIncomplete {
		t.Fatalf("expected incomplete step marker in ATIF: %+v", atif.Steps)
	}
}

func TestParseOpenCodeMultiTextConcatenationAndNoFalsePositive(t *testing.T) {
	// Multiple text parts in the final turn concatenate cleanly; earlier turn text is superseded.
	stream := strings.Join([]string{
		`{"type":"step_start","timestamp":1765377000000,"sessionID":"ses_multi_1","part":{"type":"step-start"}}`,
		`{"type":"text","timestamp":1765377000100,"sessionID":"ses_multi_1","part":{"id":"t1","type":"text","text":"Working on it..."}}`,
		`{"type":"step_finish","timestamp":1765377000200,"sessionID":"ses_multi_1","part":{"type":"step-finish","reason":"tool-calls"}}`,
		`{"type":"step_start","timestamp":1765377000300,"sessionID":"ses_multi_1","part":{"type":"step-start"}}`,
		`{"type":"text","timestamp":1765377000400,"sessionID":"ses_multi_1","part":{"id":"t2","type":"text","text":"Part one."}}`,
		`{"type":"text","timestamp":1765377000500,"sessionID":"ses_multi_1","part":{"id":"t3","type":"text","text":"Part two."}}`,
		`{"type":"step_finish","timestamp":1765377000600,"sessionID":"ses_multi_1","part":{"type":"step-finish","reason":"stop"}}`,
	}, "\n")

	parsed := Parse(stream)
	if parsed.Result == nil || parsed.Result.Response != "Part one.\nPart two." {
		t.Fatalf("Result.Response = %q, want %q", parsed.Result.Response, "Part one.\nPart two.")
	}

	// Ensure agy stream-json is never misdetected as OpenCode even if a tool output mentions OpenCode fields.
	agyStream := strings.Join([]string{
		`{"event":"init","conversation_id":"conv-agy-1","init":{"model":"gemini-4-neon-high"}}`,
		`{"event":"result","result":{"conversation_id":"conv-agy-1","status":"SUCCESS","response":"Done"}}`,
	}, "\n")
	agyParsed := Parse(agyStream)
	if agyParsed.AgentName != "" {
		t.Fatalf("agy AgentName = %q, want empty", agyParsed.AgentName)
	}
	agyATIF := BuildATIF(agyParsed, BuildOptions{JobID: "job-agy-1"})
	if agyATIF.Agent.Name != "agy" {
		t.Fatalf("agy ATIF Agent.Name = %q, want agy", agyATIF.Agent.Name)
	}
}
