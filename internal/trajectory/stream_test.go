package trajectory

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStreamAccumulatorAgyLifecycleAndArbitrarySplits(t *testing.T) {
	melKey := "sk-mel-" + "abcDEF123456_xyz"
	ghTok := "ghp_" + strings.Repeat("A1b2", 8)
	bearerVal := "ya29." + strings.Repeat("t", 16)
	longFocus := strings.Repeat("Auditing streaming pipeline state transitions and boundary handling with unicode → ", 4)

	lines := []string{
		"jetski: non-json startup line",
		`{"event":"init","conversation_id":"conv-1","init":{"cwd":"/work/workspace","model":"ultra/gemini-4-carbon-high"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"tool","tool_name":"update_focus","tool_info":{"name":"update_focus","parameters":{"focus":"` + longFocus + `"}}}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"update_focus","tool_info":{"output":"ok"}}}`,
		// Incremental agent_response deltas should collapse into one FOCUS on DONE (no spam).
		`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"agent_response","text_delta":"Checking "}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"agent_response","text_delta":"design docs and VM runner 🔥"}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"agent_response","duration_seconds":1.2,"usage":{"input_tokens":1000,"output_tokens":60,"thinking_tokens":40,"cache_read_tokens":200,"total_tokens":1100}}}`,
		// 4 consecutive read/search tools -> single collapsed READ burst ("4 files: design.md, vm.go, staging-and-self-hosting.md, ...").
		`{"event":"step_update","step_update":{"step_index":3,"state":"ACTIVE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","parameters":{"Path":"/work/workspace/docs/design.md"}}}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"tool","tool_name":"read_file","tool_info":{"output":"# Design"}}}`,
		`{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"tool","tool_name":"view_file","tool_info":{"name":"view_file","parameters":{"AbsolutePath":"/workspace/internal/vm.go"},"output":"package vm"}}}`,
		`{"event":"step_update","step_update":{"step_index":5,"state":"DONE","step_type":"tool","tool_name":"grep_search","tool_info":{"name":"grep_search","parameters":{"SearchPath":"./docs/staging-and-self-hosting.md","Query":"Range"},"output":"match"}}}`,
		`{"event":"step_update","step_update":{"step_index":6,"state":"DONE","step_type":"tool","tool_name":"view_file_outline","tool_info":{"name":"view_file_outline","parameters":{"Path":"/work/workspace/cmd/main.go"},"output":"func main"}}}`,
		// Edit flushes the READ burst and emits EDIT with net line diff (+2 -1).
		`{"event":"step_update","step_update":{"step_index":7,"state":"DONE","step_type":"tool","tool_name":"edit_file","duration_seconds":0.15,"tool_info":{"name":"edit_file","parameters":{"Path":"/work/workspace/internal/vm.go","Target":"a\nb\nc\n","Replacement":"a\nb2\nc\nd\n"},"output":"edited"}}}`,
		// Run command with secrets emits sanitized VERIFY with exit code 2.
		`{"event":"step_update","step_update":{"step_index":8,"state":"DONE","step_type":"tool","tool_name":"run_command","duration_seconds":2.5,"tool_info":{"name":"run_command","parameters":{"CommandLine":"MELIOUS_API_KEY=\"secretVal99\" curl -H \"Authorization: Bearer ` + bearerVal + `\" && go test ./..."},"output":"Command exited with code 2\nFAIL with ` + melKey + `","error":{"type":"ExitError","message":"exit status 2 with ` + ghTok + `"}}}}`,
		// Terminal result with structured verdict containing secrets.
		`{"event":"result","result":{"conversation_id":"conv-1","status":"SUCCESS","response":"Done","structured_output":{"verdict":"revise","summary":"Fix error handling for ` + melKey + `","findings":[{"category":"security","severity":"high","path":"/work/workspace/internal/vm.go","line":42,"title":"Leaked token ` + ghTok + `","message":"Scrub Bearer ` + bearerVal + ` before logging"}]},"duration_seconds":5.4,"usage":{"input_tokens":3200,"output_tokens":240,"thinking_tokens":80,"cache_read_tokens":1500,"total_tokens":3520}}}`,
	}
	fullStream := strings.Join(lines, "\n") + "\n"

	// Baseline: single Feed + Flush.
	baseAcc := NewStreamAccumulator("/work/workspace")
	baseDeltas := append(baseAcc.Feed([]byte(fullStream)), baseAcc.Flush()...)

	// Verify exact equivalence across arbitrary byte chunk sizes (1, 3, 7, 19, 101 bytes).
	for _, chunkSize := range []int{1, 3, 7, 19, 101} {
		acc := NewStreamAccumulator("/work/workspace")
		var got []SemanticDelta
		raw := []byte(fullStream)
		for i := 0; i < len(raw); i += chunkSize {
			end := min(i+chunkSize, len(raw))
			got = append(got, acc.Feed(raw[i:end])...)
		}
		got = append(got, acc.Flush()...)

		if !reflect.DeepEqual(got, baseDeltas) {
			t.Fatalf("chunkSize=%d produced different deltas:\ngot:  %+v\nwant: %+v", chunkSize, got, baseDeltas)
		}
		if acc.Model() != "ultra/gemini-4-carbon-high" {
			t.Fatalf("chunkSize=%d Model() = %q, want ultra/gemini-4-carbon-high", chunkSize, acc.Model())
		}
		if acc.Usage() != baseAcc.Usage() {
			t.Fatalf("chunkSize=%d Usage() = %+v, want %+v", chunkSize, acc.Usage(), baseAcc.Usage())
		}
	}

	// Validate emitted semantic kinds in order.
	var kinds []SemanticKind
	for _, d := range baseDeltas {
		kinds = append(kinds, d.Kind)
	}
	wantKinds := []SemanticKind{
		SemanticStepState, // init model
		SemanticFocus,     // update_focus (emitted once, not duplicated on DONE)
		SemanticFocus,     // agent_response on DONE (not spammed per text_delta)
		SemanticStepState, // step 2 token usage
		SemanticRead,      // 4-file burst flushed by edit_file
		SemanticEdit,      // edit_file
		SemanticVerify,    // run_command
		SemanticVerdict,   // result structured_output
		SemanticStepState, // result done
	}
	if !slices.Equal(kinds, wantKinds) {
		t.Fatalf("kinds = %v, want %v", kinds, wantKinds)
	}

	// Verify focus truncation to <= 140 runes and UTF-8 preservation.
	focus1 := baseDeltas[1]
	if utf8.RuneCountInString(focus1.Summary) > maxFocusRunes || !strings.HasSuffix(focus1.Summary, "...") {
		t.Fatalf("update_focus summary not truncated cleanly (runes=%d): %q", utf8.RuneCountInString(focus1.Summary), focus1.Summary)
	}
	focus2 := baseDeltas[2]
	if focus2.Summary != "Checking design docs and VM runner 🔥" {
		t.Fatalf("agent_response focus = %q", focus2.Summary)
	}

	// Verify collapsed 4-file READ burst.
	readDelta := baseDeltas[4]
	if readDelta.Summary != "4 files: design.md, vm.go, staging-and-self-hosting.md, ..." {
		t.Fatalf("read summary = %q", readDelta.Summary)
	}
	wantFiles := []string{"docs/design.md", "internal/vm.go", "docs/staging-and-self-hosting.md", "cmd/main.go"}
	if !slices.Equal(readDelta.Files, wantFiles) {
		t.Fatalf("read files = %v, want %v", readDelta.Files, wantFiles)
	}

	// Verify EDIT diff counts and repo-relative path.
	editDelta := baseDeltas[5]
	if editDelta.Path != "internal/vm.go" || editDelta.LinesAdded != 2 || editDelta.LinesDeleted != 1 {
		t.Fatalf("edit delta = %+v, want path=internal/vm.go +2 -1", editDelta)
	}
	if editDelta.Summary != "internal/vm.go (+2 -1)" {
		t.Fatalf("edit summary = %q", editDelta.Summary)
	}

	// Verify VERIFY exit code and duration.
	verifyDelta := baseDeltas[6]
	if verifyDelta.ExitCode == nil || *verifyDelta.ExitCode != 2 {
		t.Fatalf("verify ExitCode = %v, want 2", verifyDelta.ExitCode)
	}
	if math.Abs(verifyDelta.DurationSeconds-2.5) > 0.001 {
		t.Fatalf("verify DurationSeconds = %v, want 2.5", verifyDelta.DurationSeconds)
	}

	// Verify VERDICT findings and stripped path.
	verdictDelta := baseDeltas[7]
	if verdictDelta.Verdict != "revise" || len(verdictDelta.Findings) != 1 {
		t.Fatalf("verdict delta = %+v", verdictDelta)
	}
	finding := verdictDelta.Findings[0]
	if finding.Category != "security" || finding.Severity != "high" || finding.Path != "internal/vm.go" || finding.Line != 42 {
		t.Fatalf("unexpected finding metadata: %+v", finding)
	}

	// Verify authoritative cumulative usage from result.
	wantUsage := TokenUsage{
		InputTokens:     3200,
		OutputTokens:    240,
		ThinkingTokens:  80,
		CacheReadTokens: 1500,
		TotalTokens:     3520,
	}
	if baseAcc.Usage() != wantUsage {
		t.Fatalf("Usage() = %+v, want %+v", baseAcc.Usage(), wantUsage)
	}

	// Verify zero secret leakage across all serialized SemanticDeltas.
	encoded, err := json.Marshal(baseDeltas)
	if err != nil {
		t.Fatalf("marshal deltas: %v", err)
	}
	for _, secret := range []string{melKey, ghTok, bearerVal, "secretVal99"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("SemanticDeltas leaked secret %q:\n%s", secret, string(encoded))
		}
	}
}

func TestStreamAccumulatorOpenCodeLifecycleAndSplits(t *testing.T) {
	melKey := "sk-mel-" + "ocSecret987654"
	melEnvVal := "secretMelEnv42"
	linKey := "lin_api_" + "secretLinear123"

	lines := []string{
		"opencode: bootstrap notice",
		`{"type":"step_start","timestamp":1765376700000,"sessionID":"ses_1","model":{"providerID":"melious","modelID":"glm-5.3"},"part":{"id":"prt_1","type":"step-start"}}`,
		`{"type":"reasoning","timestamp":1765376700400,"sessionID":"ses_1","part":{"id":"prt_2","type":"reasoning","text":"Inspecting trajectory parser with MELIOUS_API_KEY=` + melEnvVal + `"}}`,
		// Duplicate part ID must not emit a duplicate FOCUS.
		`{"type":"reasoning","timestamp":1765376700450,"sessionID":"ses_1","part":{"id":"prt_2","type":"reasoning","text":"Inspecting trajectory parser with MELIOUS_API_KEY=` + melEnvVal + `"}}`,
		// Running -> completed transition for same callID must count once.
		`{"type":"tool_use","timestamp":1765376700600,"sessionID":"ses_1","part":{"id":"prt_3","type":"tool","callID":"c1","tool":"read","state":{"status":"running","input":{"filePath":"/repo/docs/design.md"}}}}`,
		`{"type":"tool_use","timestamp":1765376700800,"sessionID":"ses_1","part":{"id":"prt_3","type":"tool","callID":"c1","tool":"read","state":{"status":"completed","output":"# Design","time":{"start":1765376700600,"end":1765376700800}}}}`,
		`{"type":"tool_use","timestamp":1765376700900,"sessionID":"ses_1","part":{"id":"prt_4","type":"tool","callID":"c2","tool":"glob","state":{"status":"completed","input":{"path":"/repo/internal/vm.go"},"output":"vm.go"}}}`,
		`{"type":"tool_use","timestamp":1765376701000,"sessionID":"ses_1","part":{"id":"prt_5","type":"tool","callID":"c3","tool":"list_files","state":{"status":"completed","input":{"directory":"/repo/docs/staging-and-self-hosting.md"},"output":"ok"}}}`,
		// Edit flushes the 3-file read burst.
		`{"type":"tool_use","timestamp":1765376701400,"sessionID":"ses_1","part":{"id":"prt_6","type":"tool","callID":"c4","tool":"edit","state":{"status":"completed","input":{"filePath":"/repo/internal/cockpit/cost.go","oldString":"x := 1\ny := 2","newString":"x := 1\ny := 3\nz := 4"},"output":"ok","time":{"start":1765376701100,"end":1765376701400}}}}`,
		// Bash command passing with exitCode 0 and secret scrubbed.
		`{"type":"tool_use","timestamp":1765376702200,"sessionID":"ses_1","part":{"id":"prt_7","type":"tool","callID":"c5","tool":"bash","state":{"status":"completed","input":{"command":"go test ./internal/cockpit # ` + linKey + `"},"output":"ok","metadata":{"exitCode":0},"time":{"start":1765376701500,"end":1765376702200}}}}`,
		`{"type":"step_finish","timestamp":1765376702300,"sessionID":"ses_1","part":{"id":"prt_8","type":"step-finish","reason":"tool-calls","tokens":{"total":2400,"input":1800,"output":300,"reasoning":300,"cache":{"read":600,"write":100}}}}`,
		`{"type":"step_start","timestamp":1765376702500,"sessionID":"ses_1","part":{"id":"prt_9","type":"step-start"}}`,
		`{"type":"text","timestamp":1765376703100,"sessionID":"ses_1","part":{"id":"prt_10","type":"text","text":"Here is my final verdict:\n` + "```json" + `\n{\"verdict\":\"approve\",\"summary\":\"All checks verified cleanly without ` + melKey + `\",\"issues\":[\"Minor nit on ` + melKey + `\"]}\n` + "```" + `"}}`,
		`{"type":"step_finish","timestamp":1765376703200,"sessionID":"ses_1","part":{"id":"prt_11","type":"step-finish","reason":"stop","tokens":{"input":1200,"output":150,"reasoning":50,"cache":{"read":900,"write":0}}}}`,
	}
	// Deliberately omit trailing newline to verify Flush() handles the final line.
	fullStream := strings.Join(lines, "\n")

	baseAcc := NewStreamAccumulator("/repo")
	baseDeltas := append(baseAcc.Feed([]byte(fullStream)), baseAcc.Flush()...)

	for _, chunkSize := range []int{2, 5, 13, 37} {
		acc := NewStreamAccumulator("/repo")
		var got []SemanticDelta
		raw := []byte(fullStream)
		for i := 0; i < len(raw); i += chunkSize {
			end := min(i+chunkSize, len(raw))
			got = append(got, acc.Feed(raw[i:end])...)
		}
		got = append(got, acc.Flush()...)
		if !reflect.DeepEqual(got, baseDeltas) {
			t.Fatalf("chunkSize=%d mismatch:\ngot:  %+v\nwant: %+v", chunkSize, got, baseDeltas)
		}
	}

	if baseAcc.Model() != "melious/glm-5.3" {
		t.Fatalf("Model() = %q, want melious/glm-5.3", baseAcc.Model())
	}
	wantUsage := TokenUsage{
		InputTokens:     3000,
		OutputTokens:    450,
		ThinkingTokens:  350,
		CacheReadTokens: 1500,
		TotalTokens:     3800,
	}
	if baseAcc.Usage() != wantUsage {
		t.Fatalf("Usage() = %+v, want %+v", baseAcc.Usage(), wantUsage)
	}

	var kinds []SemanticKind
	for _, d := range baseDeltas {
		kinds = append(kinds, d.Kind)
	}
	wantKinds := []SemanticKind{
		SemanticStepState, // model detected on step_start
		SemanticFocus,     // reasoning (once)
		SemanticRead,      // 3-file burst flushed by edit
		SemanticEdit,      // edit
		SemanticVerify,    // bash
		SemanticStepState, // turn 1 step_finish
		SemanticVerdict,   // turn 2 verdict JSON on step_finish
		SemanticStepState, // turn 2 step_finish (done)
	}
	if !slices.Equal(kinds, wantKinds) {
		t.Fatalf("kinds = %v, want %v", kinds, wantKinds)
	}

	// Verify 3-file READ summary matches spec exactly.
	if baseDeltas[2].Summary != "3 files: design.md, vm.go, staging-and-self-hosting.md" {
		t.Fatalf("read summary = %q", baseDeltas[2].Summary)
	}
	// Verify EDIT diff (+2 -1).
	if baseDeltas[3].Path != "internal/cockpit/cost.go" || baseDeltas[3].LinesAdded != 2 || baseDeltas[3].LinesDeleted != 1 {
		t.Fatalf("edit delta = %+v", baseDeltas[3])
	}
	// Verify VERIFY exitCode 0 and 0.7s duration.
	if baseDeltas[4].ExitCode == nil || *baseDeltas[4].ExitCode != 0 || math.Abs(baseDeltas[4].DurationSeconds-0.7) > 0.001 {
		t.Fatalf("verify delta = %+v", baseDeltas[4])
	}
	// Verify VERDICT parsed issues into Findings.
	verdict := baseDeltas[6]
	if verdict.Verdict != "approve" || len(verdict.Findings) != 1 {
		t.Fatalf("verdict = %+v", verdict)
	}
	if baseDeltas[7].StepState != "done" {
		t.Fatalf("final step_state = %q, want done", baseDeltas[7].StepState)
	}

	encoded, err := json.Marshal(baseDeltas)
	if err != nil {
		t.Fatalf("marshal deltas: %v", err)
	}
	for _, secret := range []string{melKey, melEnvVal, linKey} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("opencode SemanticDeltas leaked secret %q:\n%s", secret, string(encoded))
		}
	}
}

func TestStreamAccumulatorSingleReadEditVariantsAndFlushEdgeCases(t *testing.T) {
	acc := NewStreamAccumulator("/repo")

	// Single read tool flushed on Flush().
	stream := strings.Join([]string{
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"read_file","tool_info":{"parameters":{"Path":"/repo/docs/design.md"}}}}`,
		// Non-read tool (invoke_subagent) flushes single read burst ("1 file: design.md").
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"invoke_subagent","tool_info":{"parameters":{"TypeName":"research"}}}}`,
		// write_file counts lines from content.
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"tool","tool_name":"write_file","tool_info":{"parameters":{"Path":"./new.go","Content":"package p\n\nfunc f() {}\n"}}}}`,
		// multiedit aggregates across Edits array.
		`{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"tool","tool_name":"multiedit","tool_info":{"parameters":{"Path":"/workspace/multi.go","Edits":[{"Target":"old1","Replacement":"new1\nnew2"},{"Target":"a\nb","Replacement":"a"}]}}}}`,
		// patch parses unified diff lines and extracts path.
		`{"event":"step_update","step_update":{"step_index":5,"state":"DONE","step_type":"tool","tool_name":"patch","tool_info":{"parameters":{"patch":"--- a/foo.go\n+++ b/foo.go\n@@ -1,2 +1,3 @@\n keep\n-drop\n+add1\n+add2\n"}}}}`,
		// Trailing read flushed only on Flush().
		`{"event":"step_update","step_update":{"step_index":6,"state":"DONE","step_type":"tool","tool_name":"list_dir","tool_info":{"parameters":{"DirectoryPath":"/repo/internal/cockpit"}}}}`,
	}, "\n")

	deltas := acc.Feed([]byte(stream + "\n"))
	flushed := acc.Flush()
	deltas = append(deltas, flushed...)

	if len(deltas) != 5 {
		t.Fatalf("len(deltas) = %d, want 5: %+v", len(deltas), deltas)
	}
	if deltas[0].Kind != SemanticRead || deltas[0].Summary != "1 file: design.md" || deltas[0].Path != "docs/design.md" {
		t.Fatalf("single read delta = %+v", deltas[0])
	}
	if deltas[1].Kind != SemanticEdit || deltas[1].Path != "new.go" || deltas[1].LinesAdded != 3 || deltas[1].LinesDeleted != 0 {
		t.Fatalf("write_file delta = %+v", deltas[1])
	}
	if deltas[2].Kind != SemanticEdit || deltas[2].Path != "multi.go" || deltas[2].LinesAdded != 2 || deltas[2].LinesDeleted != 2 {
		t.Fatalf("multiedit delta = %+v", deltas[2])
	}
	if deltas[3].Kind != SemanticEdit || deltas[3].Path != "foo.go" || deltas[3].LinesAdded != 2 || deltas[3].LinesDeleted != 1 {
		t.Fatalf("patch delta = %+v", deltas[3])
	}
	if deltas[4].Kind != SemanticRead || deltas[4].Summary != "1 file: cockpit" {
		t.Fatalf("trailing flushed read delta = %+v", deltas[4])
	}
}

func TestStreamAccumulatorOpenCodeErrorAndFlushVerdict(t *testing.T) {
	melKey := "sk-mel-" + "errSecret5555"
	acc := NewStreamAccumulator("/repo")

	// OpenCode stream with error event and trailing verdict text without step_finish.
	stream := strings.Join([]string{
		`{"type":"step_start","sessionID":"s1","model":"melious/glm-5.3-flash"}`,
		`{"type":"text","sessionID":"s1","part":{"id":"p1","type":"text","text":"Audit summary: {\"verdict\":\"revise\",\"summary\":\"Missing test\",\"findings\":[{\"severity\":\"medium\",\"path\":\"/repo/a.go\",\"line\":10,\"message\":\"Add check\"}]} (note: {})"}}`,
		`{"type":"error","timestamp":1765376709000,"sessionID":"s1","error":{"name":"APIError","message":"401 invalid key ` + melKey + `"}}`,
	}, "\n")

	deltas := append(acc.Feed([]byte(stream)), acc.Flush()...)

	var sawFailed, sawVerdict bool
	for _, d := range deltas {
		if d.Kind == SemanticStepState && d.StepState == "failed" {
			sawFailed = true
			if strings.Contains(d.Summary, melKey) {
				t.Fatalf("error summary leaked secret: %q", d.Summary)
			}
		}
		if d.Kind == SemanticVerdict && d.Verdict == "revise" && len(d.Findings) == 1 && d.Findings[0].Path == "a.go" {
			sawVerdict = true
		}
	}
	if !sawFailed {
		t.Fatalf("expected failed STEP_STATE delta, got %+v", deltas)
	}
	if !sawVerdict {
		t.Fatalf("expected Flush() to emit trailing verdict delta, got %+v", deltas)
	}
}
