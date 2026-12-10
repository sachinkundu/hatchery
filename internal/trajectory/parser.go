package trajectory

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// TokenUsage captures prompt, completion, reasoning/thinking, and cache token counts.
type TokenUsage struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ThinkingTokens  int `json:"thinking_tokens,omitempty"`
	CacheReadTokens int `json:"cache_read_tokens,omitempty"`
	TotalTokens     int `json:"total_tokens"`
}

// InitInfo captures the initial agy stream-json session configuration event.
type InitInfo struct {
	Cwd            string          `json:"cwd,omitempty"`
	Tools          []string        `json:"tools,omitempty"`
	PermissionMode string          `json:"permission_mode,omitempty"`
	Model          string          `json:"model,omitempty"`
	Agent          string          `json:"agent,omitempty"`
	JSONSchema     json.RawMessage `json:"json_schema,omitempty"`
}

// ToolError captures structured tool failure details emitted by agy.
type ToolError struct {
	Type    string `json:"type,omitempty"`
	Message string `json:"message,omitempty"`
}

// ToolInfo captures tool invocation parameters, output, and optional error state.
type ToolInfo struct {
	Name       string         `json:"name,omitempty"`
	Parameters map[string]any `json:"parameters,omitempty"`
	Output     string         `json:"output,omitempty"`
	Error      *ToolError     `json:"error,omitempty"`
}

// SubagentRef records a subagent spawned during an agy turn.
type SubagentRef struct {
	TypeName       string   `json:"type_name,omitempty"`
	Role           string   `json:"role,omitempty"`
	ConversationID string   `json:"conversation_id,omitempty"`
	LogURI         string   `json:"log_uri,omitempty"`
	WorkspaceURIs  []string `json:"workspace_uris,omitempty"`
}

// Step represents a reconstructed, sanitized step from stream-json step_update events.
type Step struct {
	Index           int           `json:"step_index"`
	State           string        `json:"state"`
	Type            string        `json:"step_type"`
	ToolName        string        `json:"tool_name,omitempty"`
	Text            string        `json:"text,omitempty"`
	DurationSeconds float64       `json:"duration_seconds,omitempty"`
	Usage           *TokenUsage   `json:"usage,omitempty"`
	Tool            *ToolInfo     `json:"tool_info,omitempty"`
	Subagents       []SubagentRef `json:"subagents,omitempty"`
	Incomplete      bool          `json:"incomplete,omitempty"`
}

// ResultEnvelope represents the terminal result event (or legacy --output-format json object).
type ResultEnvelope struct {
	ConversationID   string          `json:"conversation_id,omitempty"`
	Status           string          `json:"status,omitempty"`
	Response         string          `json:"response,omitempty"`
	Error            string          `json:"error,omitempty"`
	DurationSeconds  float64         `json:"duration_seconds,omitempty"`
	NumTurns         int             `json:"num_turns,omitempty"`
	StructuredOutput json.RawMessage `json:"structured_output,omitempty"`
	Usage            *TokenUsage     `json:"usage,omitempty"`
	FinishedReason   string          `json:"finished_reason,omitempty"`
}

// Parsed holds the complete sanitized trajectory and behavioral summary for one agent run.
type Parsed struct {
	AgentName      string          `json:"agent_name,omitempty"`
	ConversationID string          `json:"conversation_id,omitempty"`
	Init           *InitInfo       `json:"init,omitempty"`
	Steps          []Step          `json:"steps,omitempty"`
	Result         *ResultEnvelope `json:"result,omitempty"`
	Summary        Summary         `json:"summary"`
}

type rawStreamEvent struct {
	Event          string          `json:"event"`
	ConversationID string          `json:"conversation_id"`
	Init           *InitInfo       `json:"init"`
	StepUpdate     *rawStepUpdate  `json:"step_update"`
	Result         *ResultEnvelope `json:"result"`
	Status         string          `json:"status"`
	Response       string          `json:"response"`
	Error          string          `json:"error"`
	StructuredOut  json.RawMessage `json:"structured_output"`
	DurationSecs   float64         `json:"duration_seconds"`
	NumTurns       int             `json:"num_turns"`
	Usage          *TokenUsage     `json:"usage"`
	FinishedReason string          `json:"finished_reason"`
}

type rawStepUpdate struct {
	ConversationID  string           `json:"conversation_id"`
	StepIndex       int              `json:"step_index"`
	State           string           `json:"state"`
	StepType        string           `json:"step_type"`
	ToolName        string           `json:"tool_name"`
	TextDelta       string           `json:"text_delta"`
	DurationSeconds float64          `json:"duration_seconds"`
	Usage           *TokenUsage      `json:"usage"`
	ToolInfo        *rawToolInfo     `json:"tool_info"`
	SubagentInfo    *rawSubagentInfo `json:"subagent_info"`
}

type rawToolInfo struct {
	Name       string          `json:"name"`
	Parameters json.RawMessage `json:"parameters"`
	Output     json.RawMessage `json:"output"`
	Error      json.RawMessage `json:"error"`
}

type rawSubagentInfo struct {
	Subagents []SubagentRef `json:"subagents"`
}

// Parse decodes agy --output-format stream-json NDJSON (or legacy --output-format json)
// as well as opencode run --format json NDJSON, scrubs secrets across all fields,
// preserves partial ACTIVE/incomplete steps on timeout/crash, and computes the behavioral Summary.
func Parse(stdout string) Parsed {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return Parsed{}
	}

	if parsed, ok := tryParseOpenCode(trimmed); ok {
		return parsed
	}

	var out Parsed
	stepByIndex := make(map[int]*Step)
	sawStreamEvent := false

	for line := range strings.SplitSeq(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var evt rawStreamEvent
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			continue
		}
		if applyStreamEvent(&out, stepByIndex, evt) {
			sawStreamEvent = true
		}
	}

	if !sawStreamEvent {
		if legacy := tryParseLegacyJSON(trimmed); legacy != nil {
			out.Result = legacy
			if out.ConversationID == "" {
				out.ConversationID = legacy.ConversationID
			}
		}
	}

	out.Steps = finalizeSteps(stepByIndex)
	out.Summary = buildSummary(out)
	return out
}

func applyStreamEvent(out *Parsed, stepByIndex map[int]*Step, evt rawStreamEvent) bool {
	switch evt.Event {
	case "init":
		applyInitEvent(out, evt)
		return true
	case "step_update":
		applyStepUpdateEvent(out, stepByIndex, evt.StepUpdate)
		return true
	case "result":
		applyResultEvent(out, evt.Result)
		return true
	default:
		return applyLegacyStreamObject(out, evt)
	}
}

func applyInitEvent(out *Parsed, evt rawStreamEvent) {
	if evt.ConversationID != "" {
		out.ConversationID = Sanitize(evt.ConversationID)
	}
	if evt.Init != nil {
		out.Init = sanitizeInitInfo(*evt.Init)
	}
}

func applyStepUpdateEvent(out *Parsed, stepByIndex map[int]*Step, su *rawStepUpdate) {
	if su == nil {
		return
	}
	if out.ConversationID == "" && su.ConversationID != "" {
		out.ConversationID = Sanitize(su.ConversationID)
	}
	accumulateStepUpdate(stepByIndex, *su)
}

func applyResultEvent(out *Parsed, res *ResultEnvelope) {
	if res == nil {
		return
	}
	clean := sanitizeResult(*res)
	out.Result = &clean
	if out.ConversationID == "" && clean.ConversationID != "" {
		out.ConversationID = clean.ConversationID
	}
}

func applyLegacyStreamObject(out *Parsed, evt rawStreamEvent) bool {
	if evt.Status == "" && evt.Response == "" && evt.Error == "" {
		return false
	}
	res := sanitizeResult(ResultEnvelope{
		ConversationID:   evt.ConversationID,
		Status:           evt.Status,
		Response:         evt.Response,
		Error:            evt.Error,
		DurationSeconds:  evt.DurationSecs,
		NumTurns:         evt.NumTurns,
		StructuredOutput: evt.StructuredOut,
		Usage:            evt.Usage,
		FinishedReason:   evt.FinishedReason,
	})
	out.Result = &res
	if out.ConversationID == "" {
		out.ConversationID = res.ConversationID
	}
	return true
}

func tryParseLegacyJSON(trimmed string) *ResultEnvelope {
	var env ResultEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err == nil {
		if env.Status != "" || env.Response != "" || env.Error != "" {
			clean := sanitizeResult(env)
			return &clean
		}
	}
	return nil
}

func accumulateStepUpdate(stepByIndex map[int]*Step, su rawStepUpdate) {
	acc, ok := stepByIndex[su.StepIndex]
	if !ok {
		acc = &Step{Index: su.StepIndex}
		stepByIndex[su.StepIndex] = acc
	}
	if su.State != "" {
		acc.State = su.State
	}
	if su.StepType != "" {
		acc.Type = su.StepType
	}
	if su.ToolName != "" {
		acc.ToolName = su.ToolName
	}
	if su.TextDelta != "" {
		acc.Text += su.TextDelta
	}
	if su.DurationSeconds > 0 {
		acc.DurationSeconds = su.DurationSeconds
	}
	if su.Usage != nil {
		u := normalizeUsage(*su.Usage)
		acc.Usage = &u
	}
	if su.ToolInfo != nil {
		mergeToolInfo(acc, *su.ToolInfo)
	}
	if su.SubagentInfo != nil {
		for _, sub := range su.SubagentInfo.Subagents {
			acc.Subagents = appendUniqueSubagent(acc.Subagents, sanitizeSubagent(sub))
		}
	}
}

func mergeToolInfo(acc *Step, raw rawToolInfo) {
	if acc.Tool == nil {
		acc.Tool = &ToolInfo{}
	}
	if raw.Name != "" {
		acc.Tool.Name = raw.Name
	}
	if acc.ToolName == "" && acc.Tool.Name != "" {
		acc.ToolName = acc.Tool.Name
	}
	if params := decodeToolParameters(raw.Parameters); len(params) > 0 {
		if acc.Tool.Parameters == nil {
			acc.Tool.Parameters = params
		} else {
			maps.Copy(acc.Tool.Parameters, params)
		}
	}
	if out, ok := decodeToolOutput(raw.Output); ok {
		acc.Tool.Output = out
	}
	if toolErr := decodeToolError(raw.Error); toolErr != nil {
		acc.Tool.Error = toolErr
	}
}

func decodeToolParameters(raw json.RawMessage) map[string]any {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var params map[string]any
	if err := json.Unmarshal(raw, &params); err == nil {
		return SanitizeMap(params)
	}
	return map[string]any{"raw": Sanitize(trimmed)}
}

func decodeToolOutput(raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return Sanitize(s), true
	}
	return string(sanitizeRawJSON(raw)), true
}

func decodeToolError(raw json.RawMessage) *ToolError {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		return &ToolError{Message: Sanitize(s)}
	}
	var te ToolError
	if err := json.Unmarshal(raw, &te); err == nil {
		if te.Type == "" && te.Message == "" {
			return nil
		}
		return &ToolError{
			Type:    Sanitize(te.Type),
			Message: Sanitize(te.Message),
		}
	}
	return &ToolError{Message: Sanitize(trimmed)}
}

func finalizeSteps(stepByIndex map[int]*Step) []Step {
	if len(stepByIndex) == 0 {
		return nil
	}
	steps := make([]Step, 0, len(stepByIndex))
	for _, s := range stepByIndex {
		s.Text = Sanitize(s.Text)
		s.ToolName = Sanitize(s.ToolName)
		if strings.EqualFold(s.State, "ACTIVE") {
			s.Incomplete = true
			s.State = "incomplete"
		}
		if s.Tool != nil {
			s.Tool.Name = Sanitize(s.Tool.Name)
			s.Tool.Parameters = SanitizeMap(s.Tool.Parameters)
			s.Tool.Output = Sanitize(s.Tool.Output)
		}
		steps = append(steps, *s)
	}
	slices.SortFunc(steps, func(a, b Step) int {
		return cmp.Compare(a.Index, b.Index)
	})
	return steps
}

func sanitizeInitInfo(in InitInfo) *InitInfo {
	out := InitInfo{
		Cwd:            Sanitize(in.Cwd),
		PermissionMode: Sanitize(in.PermissionMode),
		Model:          Sanitize(in.Model),
		Agent:          Sanitize(in.Agent),
	}
	if len(in.Tools) > 0 {
		out.Tools = make([]string, len(in.Tools))
		for i, t := range in.Tools {
			out.Tools[i] = Sanitize(t)
		}
	}
	if len(in.JSONSchema) > 0 {
		out.JSONSchema = json.RawMessage(Sanitize(string(in.JSONSchema)))
	}
	return &out
}

func sanitizeResult(in ResultEnvelope) ResultEnvelope {
	out := ResultEnvelope{
		ConversationID:  Sanitize(in.ConversationID),
		Status:          Sanitize(in.Status),
		Response:        Sanitize(in.Response),
		Error:           Sanitize(in.Error),
		DurationSeconds: in.DurationSeconds,
		NumTurns:        in.NumTurns,
		FinishedReason:  Sanitize(in.FinishedReason),
	}
	if in.Usage != nil {
		u := normalizeUsage(*in.Usage)
		out.Usage = &u
	}
	if len(in.StructuredOutput) > 0 {
		out.StructuredOutput = sanitizeRawJSON(in.StructuredOutput)
	}
	return out
}

func sanitizeRawJSON(raw json.RawMessage) json.RawMessage {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err == nil {
		if b, mErr := json.Marshal(SanitizeValue(parsed)); mErr == nil {
			return json.RawMessage(b)
		}
	}
	return json.RawMessage(Sanitize(string(raw)))
}

func sanitizeSubagent(in SubagentRef) SubagentRef {
	out := SubagentRef{
		TypeName:       Sanitize(in.TypeName),
		Role:           Sanitize(in.Role),
		ConversationID: Sanitize(in.ConversationID),
		LogURI:         Sanitize(in.LogURI),
	}
	if len(in.WorkspaceURIs) > 0 {
		out.WorkspaceURIs = make([]string, len(in.WorkspaceURIs))
		for i, u := range in.WorkspaceURIs {
			out.WorkspaceURIs[i] = Sanitize(u)
		}
	}
	return out
}

func appendUniqueSubagent(list []SubagentRef, item SubagentRef) []SubagentRef {
	for _, existing := range list {
		if existing.ConversationID != "" && existing.ConversationID == item.ConversationID {
			return list
		}
		if existing.ConversationID == "" && item.ConversationID == "" &&
			existing.TypeName == item.TypeName && existing.Role == item.Role {
			return list
		}
	}
	return append(list, item)
}

func normalizeUsage(u TokenUsage) TokenUsage {
	if u.TotalTokens == 0 && (u.InputTokens > 0 || u.OutputTokens > 0 || u.ThinkingTokens > 0) {
		u.TotalTokens = u.InputTokens + u.OutputTokens + u.ThinkingTokens
	}
	return u
}
