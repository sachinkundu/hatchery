package trajectory

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSanitizeAndTruncate(t *testing.T) {
	ghTok := "ghp_" + strings.Repeat("A1b2", 8)
	ghPat := "github_pat_" + strings.Repeat("Z9y8", 6)
	lfSk := "sk-lf-" + "testSecretKey12345"
	lfPk := "pk-lf-" + "testPublicKey12345"
	linAPI := "lin_api_" + "testLinearKey12345"
	linOAuth := "lin_oauth_" + "testLinearOAuth123"
	melKey := "sk-mel-" + "testMeliousKey98765"
	melEnvVal := "melEnvSecretValue42"
	melQuotedVal := "melQuoted Secret 99"
	melSingleVal := "melSingleSecret77"
	mobEnvVal := "mobbinEnvSecretValue42"
	mobDoubleVal := `{\"token\":{\"access_token\":\"mobDoubleAcc\"}}`
	mobSingleVal := `{"token":{"access_token":"mobSingleAcc","refresh_token":"mobSingleRef"}}`
	keyringBlob := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(`{"access_token":"keyringInnerTok"}`))
	bearerVal := "ya29." + strings.Repeat("t", 16)
	b64Creds := base64.StdEncoding.EncodeToString([]byte("user:pass"))
	bearer := "Bearer " + bearerVal
	basic := "Basic " + b64Creds

	urlSecret := "testUrlPass99"
	input := strings.Join([]string{
		"hdr1=" + bearer,
		"hdr2=" + basic,
		"gh1=" + ghTok,
		"gh2=" + ghPat,
		"lf=" + lfSk + "," + lfPk,
		"lin=" + linAPI + "," + linOAuth,
		"mel=" + melKey,
		"env1=MELIOUS_API_KEY=" + melEnvVal + "; echo ok",
		`env2=export MELIOUS_API_KEY="` + melQuotedVal + `"`,
		`env3=export MELIOUS_API_KEY='` + melSingleVal + `'`,
		`env3b=EXA_API_KEY=exaEnvVal123; export EXA_API_KEY="exaDouble456" EXA_API_KEY='exaSingle789'`,
		"env4=MOBBIN_OAUTH_TOKEN=" + mobEnvVal + "; echo mob",
		`env5=export MOBBIN_OAUTH_TOKEN="` + mobDoubleVal + `"`,
		`env6=export MOBBIN_OAUTH_TOKEN='` + mobSingleVal + `'`,
		"keyring=" + keyringBlob,
		"prose=MELIOUS_API_KEY is loaded from systemd credentials",
		"prose2=MOBBIN_OAUTH_TOKEN is loaded from systemd credentials",
		"url=https://gituser:" + urlSecret + "@forgejo.local/owner/repo.git",
		`json={"access_token":"tok123","refresh_token":"ref456","id_token":"id789","client_secret":"sec000","api_key":"key111","melious_api_key":"meljson123","exa_api_key":"exajson123","mobbin_oauth_token":"mobjson123","password":"pw222"}`,
		`escaped={\"access_token\":\"escTok\",\"melious_api_key\":\"escMel\",\"exaApiKey\":\"escExa\",\"mobbin_oauth_token\":\"escMob\",\"authorization\":\"escAuth\"}`,
		`query=https://mcp.exa.ai/mcp?access_token=qtok&client_secret=qsec&melious_api_key=qmel&exaApiKey=qexa123&mobbin_oauth_token=qmob&ok=keepme`,
	}, "\n")

	got := Sanitize(input)
	for _, forbidden := range []string{
		bearerVal,
		b64Creds,
		ghTok,
		ghPat,
		lfSk,
		lfPk,
		linAPI,
		linOAuth,
		melKey,
		melEnvVal,
		melQuotedVal,
		melSingleVal,
		"exaEnvVal123",
		"exaDouble456",
		"exaSingle789",
		mobEnvVal,
		"mobDoubleAcc",
		"mobSingleAcc",
		"mobSingleRef",
		keyringBlob,
		urlSecret,
		"tok123",
		"ref456",
		"id789",
		"sec000",
		"key111",
		"meljson123",
		"exajson123",
		"mobjson123",
		"pw222",
		"escTok",
		"escMel",
		"escExa",
		"escMob",
		"escAuth",
		"qtok",
		"qsec",
		"qmel",
		"qexa123",
		"qmob",
	} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("Sanitize failed to scrub %q in:\n%s", forbidden, got)
		}
	}
	if !strings.Contains(got, "ok=keepme") {
		t.Fatalf("Sanitize removed benign query param: %s", got)
	}
	if !strings.Contains(got, "MELIOUS_API_KEY is loaded from systemd credentials") {
		t.Fatalf("Sanitize broke non-secret MELIOUS_API_KEY prose: %s", got)
	}
	if !strings.Contains(got, "MOBBIN_OAUTH_TOKEN is loaded from systemd credentials") {
		t.Fatalf("Sanitize broke non-secret MOBBIN_OAUTH_TOKEN prose: %s", got)
	}
	if !strings.Contains(got, "; echo ok") || !strings.Contains(got, "; echo mob") {
		t.Fatalf("Sanitize consumed trailing shell command after env assignment: %s", got)
	}

	nested := map[string]any{
		"Access-Token":       "rawSecretValue",
		"Authorization":      "rawHeader",
		"MELIOUS_API_KEY":    "rawMeliousEnvKey",
		"melious-api-key":    "rawMeliousDashKey",
		"EXA_API_KEY":        "rawExaEnvKey",
		"exa-api-key":        "rawExaDashKey",
		"exaApiKey":          "rawExaCamelKey",
		"MOBBIN_OAUTH_TOKEN": "rawMobbinEnvKey",
		"mobbin-oauth-token": "rawMobbinDashKey",
		"nested": map[string]any{
			"api_key":            "nestedKey",
			"melious_api_key":    "nestedMeliousKey",
			"mobbin_oauth_token": "nestedMobbinKey",
			"safe":               "value with " + lfSk + " and " + melKey + " and " + keyringBlob,
		},
		"items":   []any{"hello " + linAPI, 42},
		"strings": []string{"token " + ghTok},
	}
	cleanMap := SanitizeMap(nested)
	if cleanMap["Access-Token"] != RedactedPlaceholder || cleanMap["Authorization"] != RedactedPlaceholder ||
		cleanMap["MELIOUS_API_KEY"] != RedactedPlaceholder || cleanMap["melious-api-key"] != RedactedPlaceholder ||
		cleanMap["EXA_API_KEY"] != RedactedPlaceholder || cleanMap["exa-api-key"] != RedactedPlaceholder ||
		cleanMap["exaApiKey"] != RedactedPlaceholder ||
		cleanMap["MOBBIN_OAUTH_TOKEN"] != RedactedPlaceholder || cleanMap["mobbin-oauth-token"] != RedactedPlaceholder {
		t.Fatalf("expected direct secret keys masked, got %#v", cleanMap)
	}
	rawClean, err := json.Marshal(cleanMap)
	if err != nil {
		t.Fatalf("marshal cleanMap: %v", err)
	}
	for _, secret := range []string{
		"rawSecretValue", "rawHeader", "rawMeliousEnvKey", "rawMeliousDashKey",
		"rawExaEnvKey", "rawExaDashKey", "rawExaCamelKey",
		"rawMobbinEnvKey", "rawMobbinDashKey", "nestedKey", "nestedMeliousKey",
		"nestedMobbinKey", keyringBlob, lfSk, linAPI, ghTok, melKey,
	} {
		if strings.Contains(string(rawClean), secret) {
			t.Fatalf("SanitizeMap leaked %q: %s", secret, string(rawClean))
		}
	}

	if Sanitize("") != "" || SanitizeMap(nil) != nil {
		t.Fatal("expected empty/nil inputs to remain empty/nil")
	}

	// TruncateSpanIO caps length to MaxSpanIOBytes and preserves valid UTF-8.
	longUTF8 := strings.Repeat("🔥", (MaxSpanIOBytes/4)+500) + " " + lfSk
	truncated := TruncateSpanIO(longUTF8)
	if len(truncated) > MaxSpanIOBytes {
		t.Fatalf("len(TruncateSpanIO) = %d, want <= %d", len(truncated), MaxSpanIOBytes)
	}
	if !utf8.ValidString(truncated) {
		t.Fatal("TruncateSpanIO produced invalid UTF-8")
	}
	if !strings.Contains(truncated, "... [truncated ") {
		t.Fatalf("expected truncation suffix, got tail %q", truncated[len(truncated)-40:])
	}

	tiny := TruncateBytes("abcdefghij", 5)
	if !strings.Contains(tiny, "... [truncated ") {
		t.Fatalf("expected truncation suffix for tiny limit, got %q", tiny)
	}
}

func TestParseStreamJSONFullLifecycle(t *testing.T) {
	secretTok := "ghp_" + strings.Repeat("k9m2", 7)
	stream := strings.Join([]string{
		"jetski: non-json startup line",
		`{"event":"init","conversation_id":"conv-123","init":{"cwd":"/work/workspace","model":"gemini-3-pro","tools":["read_file","run_command","invoke_subagent"],"permission_mode":"always-proceed"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":0,"state":"DONE","step_type":"user_input"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":1,"state":"DONE","step_type":"system_message","duration_seconds":0.01}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":2,"state":"ACTIVE","step_type":"agent_response","text_delta":"Let me read "}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":2,"state":"ACTIVE","step_type":"agent_response","text_delta":"the instructions and skill."}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":2,"state":"DONE","step_type":"agent_response","duration_seconds":1.5,"usage":{"input_tokens":1000,"output_tokens":50,"thinking_tokens":25,"cache_read_tokens":400,"total_tokens":1075}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":3,"state":"ACTIVE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","parameters":{"Path":"/work/workspace/AGENTS.md"}}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":3,"state":"DONE","step_type":"tool","tool_name":"read_file","duration_seconds":0.05,"tool_info":{"output":"# Hatchery instructions"}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":4,"state":"DONE","step_type":"tool","tool_name":"view_file","duration_seconds":0.04,"tool_info":{"name":"view_file","parameters":{"AbsolutePath":"/work/workspace/.agents/skills/openspec-apply-change/SKILL.md"},"output":"skill contents"}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":5,"state":"DONE","step_type":"tool","tool_name":"run_command","duration_seconds":0.2,"tool_info":{"name":"run_command","parameters":{"CommandLine":"cat openspec/config.yaml && cat custom/my-helper/SKILL.md"},"output":"schema: spec-driven"}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":6,"state":"DONE","step_type":"tool","tool_name":"run_command","duration_seconds":0.1,"tool_info":{"name":"run_command","parameters":{"CommandLine":"ls -la .agents/skills/unused-skill/SKILL.md"},"output":"-rw-r--r-- SKILL.md"}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":7,"state":"DONE","step_type":"tool","tool_name":"run_command","duration_seconds":0.8,"tool_info":{"name":"run_command","parameters":{"CommandLine":"golangci-lint run ./..."},"output":"Command exited with code 1\nmain.go:12: unused var","error":{"type":"ExitError","message":"exit status 1 with token ` + secretTok + `"}}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":8,"state":"DONE","step_type":"tool","tool_name":"invoke_subagent","duration_seconds":3.2,"tool_info":{"name":"invoke_subagent","parameters":{"TypeName":"research","Role":"Security Reviewer"},"output":"No issues"},"subagent_info":{"subagents":[{"type_name":"research","role":"Security Reviewer","conversation_id":"sub-99","log_uri":"file:///logs/sub-99"}]}}}`,
		`{"event":"result","result":{"conversation_id":"conv-123","status":"SUCCESS","response":"Completed review with token ` + secretTok + `","structured_output":{"verdict":"approve","summary":"Clean","api_key":"` + secretTok + `"},"duration_seconds":6.2,"num_turns":3,"usage":{"input_tokens":3200,"output_tokens":240,"thinking_tokens":80,"cache_read_tokens":1500,"total_tokens":3520}}}`,
	}, "\n")

	parsed := Parse(stream)
	if parsed.ConversationID != "conv-123" {
		t.Fatalf("ConversationID = %q, want conv-123", parsed.ConversationID)
	}
	if parsed.Init == nil || parsed.Init.Model != "gemini-3-pro" {
		t.Fatalf("Init = %+v, want gemini-3-pro", parsed.Init)
	}
	if len(parsed.Steps) != 9 {
		t.Fatalf("len(Steps) = %d, want 9", len(parsed.Steps))
	}
	if parsed.Steps[2].Text != "Let me read the instructions and skill." {
		t.Fatalf("step 2 accumulated text = %q", parsed.Steps[2].Text)
	}

	wantSkills := []string{"openspec-apply-change", "my-helper"}
	if !slices.Equal(parsed.Summary.SkillsRead, wantSkills) {
		t.Fatalf("SkillsRead = %v, want %v (ls must not count as read)", parsed.Summary.SkillsRead, wantSkills)
	}
	wantInstructions := []string{"AGENTS.md", "openspec/config.yaml"}
	if !slices.Equal(parsed.Summary.InstructionsRead, wantInstructions) {
		t.Fatalf("InstructionsRead = %v, want %v", parsed.Summary.InstructionsRead, wantInstructions)
	}
	if parsed.Summary.ToolCallCount != 6 || parsed.Summary.ToolErrorCount != 1 {
		t.Fatalf("tool counts = (%d, %d), want (6, 1)", parsed.Summary.ToolCallCount, parsed.Summary.ToolErrorCount)
	}
	if len(parsed.Summary.FailedCommands) != 1 || parsed.Summary.FailedCommands[0].Command != "golangci-lint run ./..." {
		t.Fatalf("FailedCommands = %+v", parsed.Summary.FailedCommands)
	}
	if strings.Contains(parsed.Summary.FailedCommands[0].Error, secretTok) {
		t.Fatalf("FailedCommands leaked secret token: %+v", parsed.Summary.FailedCommands)
	}
	if len(parsed.Summary.Subagents) != 1 || parsed.Summary.Subagents[0].ConversationID != "sub-99" {
		t.Fatalf("Subagents = %+v", parsed.Summary.Subagents)
	}
	if parsed.Summary.Usage.InputTokens != 3200 || parsed.Summary.Usage.OutputTokens != 240 || parsed.Summary.Usage.CacheReadTokens != 1500 {
		t.Fatalf("Usage = %+v", parsed.Summary.Usage)
	}
	if parsed.Result == nil || strings.Contains(parsed.Result.Response, secretTok) || strings.Contains(string(parsed.Result.StructuredOutput), secretTok) {
		t.Fatalf("Result leaked secret token: %+v", parsed.Result)
	}

	start := time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC)
	atif := BuildATIF(parsed, BuildOptions{
		Model:         "gemini-4-neon-medium",
		Prompt:        "Review repo using Bearer " + secretTok,
		StartTime:     start,
		JobID:         "job-step-1",
		WorkflowRunID: "wf-run-1",
		IssueID:       "SAC-316",
		Repo:          "sachin/hatchery",
		Stage:         "code-review",
		Cycle:         1,
		PromptName:    "code_reviewer",
		PromptSHA256:  "deadbeef",
	})
	if atif.SchemaVersion != ATIFSchemaVersion {
		t.Fatalf("SchemaVersion = %q, want %q", atif.SchemaVersion, ATIFSchemaVersion)
	}
	if atif.SessionID != "conv-123" || atif.Agent.Name != "agy" || atif.Agent.ModelName != "gemini-4-neon-medium" {
		t.Fatalf("unexpected ATIF header: %+v", atif)
	}
	if atif.Steps[0].StepID != 1 || atif.Steps[0].Source != "user" || strings.Contains(atif.Steps[0].Message, secretTok) {
		t.Fatalf("unexpected step 1: %+v", atif.Steps[0])
	}
	if atif.FinalMetrics.TotalPromptTokens != 3200 || atif.FinalMetrics.TotalCompletionTokens != 240 || atif.FinalMetrics.TotalCachedTokens != 1500 {
		t.Fatalf("unexpected FinalMetrics: %+v", atif.FinalMetrics)
	}

	dir := t.TempDir()
	writtenPath, err := WriteATIFFile(dir, "job-step-1", atif)
	if err != nil {
		t.Fatalf("WriteATIFFile: %v", err)
	}
	info, err := os.Stat(writtenPath)
	if err != nil {
		t.Fatalf("stat ATIF file: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("ATIF file mode = %o, want 0600", info.Mode().Perm())
	}
	diskBytes, err := os.ReadFile(writtenPath)
	if err != nil {
		t.Fatalf("read ATIF file: %v", err)
	}
	if strings.Contains(string(diskBytes), secretTok) {
		t.Fatal("ATIF file on disk leaked secret token")
	}
	var roundTrip ATIF
	if err := json.Unmarshal(diskBytes, &roundTrip); err != nil {
		t.Fatalf("unmarshal written ATIF: %v", err)
	}
	if roundTrip.Extra == nil || roundTrip.Extra.Hatchery.PromptName != "code_reviewer" {
		t.Fatalf("roundTrip extra = %+v", roundTrip.Extra)
	}
}

func TestParsePartialStreamTimeoutAndLegacyFallback(t *testing.T) {
	partial := strings.Join([]string{
		`{"event":"init","conversation_id":"conv-timeout","init":{"model":"gemini-flash"}}`,
		`{"event":"step_update","step_update":{"step_index":0,"state":"DONE","step_type":"user_input"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"read_file","duration_seconds":0.1,"tool_info":{"parameters":{"paths":["/repo/CLAUDE.md","/repo/architecture.md","/repo/.agents/rules/security.md","SKILL.md"]},"output":{"lines":20}}}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","duration_seconds":0.3,"tool_info":{"parameters":{"command":"go test ./..."},"output":"Command exited with code 2\nFAIL"}}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"tool","tool_name":"invoke_subagent","duration_seconds":1.0,"tool_info":{"parameters":{"TypeName":"self","Role":"Implementer"},"error":"string tool error"}}}`,
		`{"event":"step_update","step_update":{"step_index":4,"state":"ACTIVE","step_type":"agent_response","text_delta":"Still thinking when VM timed out...", "usage":{"input_tokens":500,"output_tokens":30}}}`,
	}, "\n")

	parsed := Parse(partial)
	if parsed.Result != nil {
		t.Fatalf("expected nil Result on mid-stream timeout, got %+v", parsed.Result)
	}
	last := parsed.Steps[len(parsed.Steps)-1]
	if !last.Incomplete || last.State != "incomplete" || !strings.Contains(last.Text, "Still thinking") {
		t.Fatalf("expected final ACTIVE step preserved as incomplete, got %+v", last)
	}
	if !slices.Equal(parsed.Summary.InstructionsRead, []string{"CLAUDE.md", "architecture.md", ".agents/rules/security.md"}) {
		t.Fatalf("InstructionsRead = %v", parsed.Summary.InstructionsRead)
	}
	if !slices.Equal(parsed.Summary.SkillsRead, []string{"SKILL.md"}) {
		t.Fatalf("SkillsRead = %v", parsed.Summary.SkillsRead)
	}
	if parsed.Summary.ToolErrorCount != 2 || len(parsed.Summary.FailedCommands) != 1 {
		t.Fatalf("ToolErrorCount=%d FailedCommands=%+v", parsed.Summary.ToolErrorCount, parsed.Summary.FailedCommands)
	}
	if len(parsed.Summary.Subagents) != 1 || parsed.Summary.Subagents[0].TypeName != "self" {
		t.Fatalf("Subagents fallback = %+v", parsed.Summary.Subagents)
	}
	if parsed.Summary.Usage.InputTokens != 500 || parsed.Summary.Usage.TotalTokens != 530 {
		t.Fatalf("fallback summed Usage = %+v", parsed.Summary.Usage)
	}

	atif := BuildATIF(parsed, BuildOptions{JobID: "job-partial", Prompt: "Fix bug"})
	if atif.Steps[len(atif.Steps)-1].Extra["incomplete"] != true {
		t.Fatalf("expected ATIF step extra.incomplete=true, got %+v", atif.Steps[len(atif.Steps)-1])
	}

	// Legacy single-object --output-format json output
	legacy := `{"conversation_id":"legacy-1","status":"SUCCESS","response":"Legacy response","duration_seconds":2.5,"usage":{"input_tokens":100,"output_tokens":20}}`
	legacyParsed := Parse(legacy)
	if legacyParsed.Result == nil || legacyParsed.Result.Response != "Legacy response" || legacyParsed.ConversationID != "legacy-1" {
		t.Fatalf("legacy Parse = %+v", legacyParsed)
	}
	legacyATIF := BuildATIF(legacyParsed, BuildOptions{JobID: "job-legacy", Prompt: "Hello"})
	if len(legacyATIF.Steps) != 2 || legacyATIF.Steps[1].Message != "Legacy response" {
		t.Fatalf("legacy ATIF steps = %+v", legacyATIF.Steps)
	}
}

func TestATIFSizeCappingAndWriteValidation(t *testing.T) {
	hugeOutput := strings.Repeat("x", MaxATIFBytes+512*1024)
	p := Parsed{
		ConversationID: "conv-huge",
		Steps: []Step{
			{
				Index:    1,
				State:    "DONE",
				Type:     "tool",
				ToolName: "read_file",
				Tool: &ToolInfo{
					Name:   "read_file",
					Output: hugeOutput,
				},
			},
		},
	}
	doc := BuildATIF(p, BuildOptions{JobID: "job-huge"})
	data, err := MarshalATIF(doc)
	if err != nil {
		t.Fatalf("MarshalATIF: %v", err)
	}
	if len(data) > MaxATIFBytes {
		t.Fatalf("MarshalATIF size = %d, want <= %d", len(data), MaxATIFBytes)
	}

	dir := t.TempDir()
	for _, badID := range []string{"", ".", "..", "../escape", "sub/dir", `a\b`} {
		if _, err := WriteATIFFile(dir, badID, doc); err == nil {
			t.Fatalf("expected error for invalid jobID %q", badID)
		}
	}
	if _, err := WriteATIFFile("", "valid-id", doc); err == nil {
		t.Fatal("expected error for empty dir")
	}
	entries, _ := os.ReadDir(filepath.Clean(dir))
	if len(entries) != 0 {
		t.Fatalf("unexpected files written on invalid calls: %v", entries)
	}
}

func TestParseEdgeCases(t *testing.T) {
	if got := Parse("   "); got.ConversationID != "" || len(got.Steps) != 0 {
		t.Fatalf("expected empty Parse result, got %+v", got)
	}

	// Multiline legacy JSON + structured_output without plain response + checkpoint step + non-object tool params
	multiline := "{\n  \"conversation_id\": \"ml-1\",\n  \"status\": \"SUCCESS\",\n  \"structured_output\": {\"verdict\":\"approve\"}\n}"
	p := Parse(multiline)
	if p.Result == nil || p.ConversationID != "ml-1" {
		t.Fatalf("multiline legacy Parse = %+v", p)
	}
	doc := BuildATIF(p, BuildOptions{JobID: "ml-job"})
	if len(doc.Steps) != 1 || !strings.Contains(doc.Steps[0].Message, "approve") {
		t.Fatalf("expected structured_output attached to ATIF step, got %+v", doc.Steps)
	}

	oddStream := strings.Join([]string{
		`{invalid-json`,
		`{"event":"init","init":{"tools":["read_file"],"json_schema":{"type":"object"}}}`,
		`{"event":"step_update"}`,
		`{"event":"step_update","step_update":{"conversation_id":"c-odd","step_index":0,"state":"DONE","step_type":"checkpoint"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"tool","tool_info":{"name":"run_command","parameters":"raw-string","error":{}}}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_info":{"parameters":{"cmd":"cat < AGENTS.md"},"error":{"type":"Timeout"}}}}`,
		`{"event":"unknown_noop"}`,
		`{"status":"ERROR","error":"failed turn"}`,
	}, "\n")
	odd := Parse(oddStream)
	if odd.ConversationID != "c-odd" || odd.Summary.ToolErrorCount != 1 {
		t.Fatalf("odd Parse = %+v", odd)
	}
	if !slices.Equal(odd.Summary.InstructionsRead, []string{"AGENTS.md"}) {
		t.Fatalf("odd InstructionsRead = %v", odd.Summary.InstructionsRead)
	}
	oddATIF := BuildATIF(odd, BuildOptions{JobID: "odd-job"})
	if oddATIF.Steps[0].Source != "system" {
		t.Fatalf("checkpoint source = %q, want system", oddATIF.Steps[0].Source)
	}
}

func TestBuildSummary_DiscoveryAndCodeGraphMetrics(t *testing.T) {
	stream := strings.Join([]string{
		`{"event":"init","conversation_id":"cg-1","init":{"model":"gemini-4-neon-high"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"codegraph_explore","tool_info":{"name":"codegraph_explore","parameters":{"query":"RunStep"},"output":"ok"}}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"ServerName":"codegraph","ToolName":"codegraph_explore"},"output":"ok"}}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","parameters":{"Path":"/work/a.go"},"output":"ok"}}}`,
		`{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"tool","tool_name":"grep_search","tool_info":{"name":"grep_search","parameters":{"Query":"foo"},"output":"ok"}}}`,
		`{"event":"step_update","step_update":{"step_index":5,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"command":"rg foo internal/ && cat README.md && codegraph affected --stdin"},"output":"ok"}}}`,
		`{"event":"step_update","step_update":{"step_index":6,"state":"DONE","step_type":"agent_response","text_delta":"part1","usage":{"input_tokens":1200,"output_tokens":50}}}`,
		`{"event":"step_update","step_update":{"step_index":7,"state":"DONE","step_type":"agent_response","text_delta":"part2","usage":{"input_tokens":4800,"output_tokens":80}}}`,
		`{"event":"result","result":{"conversation_id":"cg-1","status":"SUCCESS","usage":{"input_tokens":6000,"output_tokens":130,"total_tokens":6130}}}`,
	}, "\n")

	parsed := Parse(stream)
	if parsed.Summary.CodeGraphCallCount != 3 {
		t.Errorf("CodeGraphCallCount = %d, want 3", parsed.Summary.CodeGraphCallCount)
	}
	if parsed.Summary.FileReadCallCount != 2 {
		t.Errorf("FileReadCallCount = %d, want 2", parsed.Summary.FileReadCallCount)
	}
	if parsed.Summary.SearchCallCount != 2 {
		t.Errorf("SearchCallCount = %d, want 2", parsed.Summary.SearchCallCount)
	}
	if parsed.Summary.PeakTurnInputTokens != 4800 {
		t.Errorf("PeakTurnInputTokens = %d, want 4800", parsed.Summary.PeakTurnInputTokens)
	}

	atif := BuildATIF(parsed, BuildOptions{
		JobID:            "cg-job-1",
		CodeGraphEnabled: true,
		CodeGraphIndexOK: true,
		CodeGraphIndexMS: 950,
	})
	meta := atif.Extra.Hatchery
	if !meta.CodeGraphEnabled || !meta.CodeGraphIndexOK || meta.CodeGraphIndexMS != 950 || meta.CodeGraphCallCount != 3 || meta.PeakTurnInputTokens != 4800 {
		t.Fatalf("unexpected ATIF hatchery meta: %+v", meta)
	}
}
