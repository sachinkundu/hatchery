package trajectory

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
)

const openCodeAgentName = "opencode"

type openCodeEvent struct {
	Event     string          `json:"event"`
	Type      string          `json:"type"`
	Timestamp float64         `json:"timestamp"`
	SessionID string          `json:"sessionID"`
	Model     json.RawMessage `json:"model"`
	Part      *openCodePart   `json:"part"`
	Error     json.RawMessage `json:"error"`
}

type openCodePart struct {
	ID        string             `json:"id"`
	SessionID string             `json:"sessionID"`
	MessageID string             `json:"messageID"`
	Type      string             `json:"type"`
	Text      string             `json:"text"`
	Tool      string             `json:"tool"`
	CallID    string             `json:"callID"`
	Reason    string             `json:"reason"`
	Cost      float64            `json:"cost"`
	Time      *openCodeTime      `json:"time"`
	State     *openCodeToolState `json:"state"`
	Tokens    *openCodeTokens    `json:"tokens"`
	Error     json.RawMessage    `json:"error"`
}

type openCodeTime struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

type openCodeToolState struct {
	Status   string            `json:"status"`
	Title    string            `json:"title"`
	Input    json.RawMessage   `json:"input"`
	Output   json.RawMessage   `json:"output"`
	Error    json.RawMessage   `json:"error"`
	Metadata *openCodeMetadata `json:"metadata"`
	Time     *openCodeTime     `json:"time"`
}

type openCodeMetadata struct {
	ExitCode       *int   `json:"exitCode"`
	ExitCodeSnake  *int   `json:"exit_code"`
	Exit           *int   `json:"exit"`
	SessionID      string `json:"sessionId"`
	SessionIDUpper string `json:"sessionID"`
	ConversationID string `json:"conversation_id"`
}

type openCodeTokens struct {
	Total     int                 `json:"total"`
	Input     int                 `json:"input"`
	Output    int                 `json:"output"`
	Reasoning int                 `json:"reasoning"`
	Cache     *openCodeTokenCache `json:"cache"`
}

type openCodeTokenCache struct {
	Read  int `json:"read"`
	Write int `json:"write"`
}

type openCodeTextSegment struct {
	partID string
	text   string
}

type openCodeAccumulator struct {
	out              Parsed
	steps            []Step
	stepIdxByPartID  map[string]int
	stepIdxByCallID  map[string]int
	turnStartStepIdx int
	inStep           bool
	stepStarts       int
	stepFinishes     int
	firstTimestampMs float64
	lastTimestampMs  float64
	totalUsage       TokenUsage
	hasUsage         bool
	finishedReason   string
	errors           []string
	currentTurnTexts []openCodeTextSegment
	lastTurnTexts    []openCodeTextSegment
}

// tryParseOpenCode detects and parses OpenCode v2 `opencode run --format json` NDJSON streams.
// Returns (Parsed{}, false) when stdout is not an OpenCode NDJSON trace.
func tryParseOpenCode(trimmed string) (Parsed, bool) {
	var events []openCodeEvent
	sawSignature := false

	for line := range strings.SplitSeq(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var evt openCodeEvent
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			continue
		}
		if evt.Event != "" {
			return Parsed{}, false
		}
		if !isOpenCodeEventType(evt.Type) {
			continue
		}
		if hasOpenCodeSignature(evt) {
			sawSignature = true
		}
		events = append(events, evt)
	}

	if !sawSignature || len(events) == 0 {
		return Parsed{}, false
	}

	acc := newOpenCodeAccumulator()
	for _, evt := range events {
		acc.applyEvent(evt)
	}
	return acc.finalize(), true
}

func isOpenCodeEventType(eventType string) bool {
	switch eventType {
	case "step_start", "text", "reasoning", "tool_use", "step_finish", "error":
		return true
	default:
		return false
	}
}

func hasOpenCodeSignature(evt openCodeEvent) bool {
	if strings.TrimSpace(evt.SessionID) != "" {
		return true
	}
	if evt.Part != nil && strings.TrimSpace(evt.Part.SessionID) != "" {
		return true
	}
	return evt.Type == "error" && evt.Timestamp > 0
}

func newOpenCodeAccumulator() *openCodeAccumulator {
	return &openCodeAccumulator{
		out: Parsed{
			AgentName: openCodeAgentName,
		},
		stepIdxByPartID: make(map[string]int),
		stepIdxByCallID: make(map[string]int),
	}
}

func (a *openCodeAccumulator) applyEvent(evt openCodeEvent) {
	a.recordSessionAndModel(evt)
	if evt.Timestamp > 0 {
		a.recordTimestamp(evt.Timestamp)
	} else if evt.Part != nil {
		a.recordPartTimestamps(evt.Part)
	}

	switch evt.Type {
	case "step_start":
		a.applyStepStart()
	case "reasoning":
		a.applyAgentTextPart(evt.Part, false)
	case "text":
		a.applyAgentTextPart(evt.Part, true)
	case "tool_use":
		a.applyToolUse(evt.Part)
	case "step_finish":
		a.applyStepFinish(evt.Part)
	case "error":
		a.applyErrorEvent(evt)
	}
}

func (a *openCodeAccumulator) recordSessionAndModel(evt openCodeEvent) {
	if a.out.ConversationID == "" {
		sid := strings.TrimSpace(evt.SessionID)
		if sid == "" && evt.Part != nil {
			sid = strings.TrimSpace(evt.Part.SessionID)
		}
		if sid != "" {
			a.out.ConversationID = Sanitize(sid)
		}
	}
	if model := decodeOpenCodeModel(evt.Model); model != "" {
		if a.out.Init == nil {
			a.out.Init = &InitInfo{Model: model}
		} else if a.out.Init.Model == "" {
			a.out.Init.Model = model
		}
	}
}

func (a *openCodeAccumulator) recordTimestamp(ms float64) {
	if ms <= 0 {
		return
	}
	if a.firstTimestampMs == 0 || ms < a.firstTimestampMs {
		a.firstTimestampMs = ms
	}
	if ms > a.lastTimestampMs {
		a.lastTimestampMs = ms
	}
}

func (a *openCodeAccumulator) recordPartTimestamps(part *openCodePart) {
	if part.Time != nil {
		a.recordTimestamp(part.Time.Start)
		a.recordTimestamp(part.Time.End)
	}
	if part.State != nil && part.State.Time != nil {
		a.recordTimestamp(part.State.Time.Start)
		a.recordTimestamp(part.State.Time.End)
	}
}

func (a *openCodeAccumulator) applyStepStart() {
	a.stepStarts++
	a.inStep = true
	a.turnStartStepIdx = len(a.steps)
	a.currentTurnTexts = nil
}

func (a *openCodeAccumulator) applyAgentTextPart(part *openCodePart, isFinalText bool) {
	if part == nil {
		return
	}
	text := Sanitize(part.Text)
	if text == "" {
		return
	}
	dur := openCodeTimeDuration(part.Time)
	partID := strings.TrimSpace(part.ID)
	a.upsertAgentTextStep(partID, text, dur)
	if isFinalText {
		a.recordFinalTextSegment(partID, text)
	}
}

func (a *openCodeAccumulator) upsertAgentTextStep(partID, text string, dur float64) {
	if partID != "" {
		if idx, ok := a.stepIdxByPartID[partID]; ok {
			a.steps[idx].Text = text
			if dur > 0 {
				a.steps[idx].DurationSeconds = dur
			}
			return
		}
		a.stepIdxByPartID[partID] = len(a.steps)
	}
	a.steps = append(a.steps, Step{
		Index:           len(a.steps),
		State:           "DONE",
		Type:            "agent_response",
		Text:            text,
		DurationSeconds: dur,
	})
}

func (a *openCodeAccumulator) recordFinalTextSegment(partID, text string) {
	if partID != "" {
		for i := range a.currentTurnTexts {
			if a.currentTurnTexts[i].partID == partID {
				a.currentTurnTexts[i].text = text
				a.lastTurnTexts = a.currentTurnTexts
				return
			}
		}
	}
	a.currentTurnTexts = append(a.currentTurnTexts, openCodeTextSegment{
		partID: partID,
		text:   text,
	})
	a.lastTurnTexts = a.currentTurnTexts
}

func (a *openCodeAccumulator) applyToolUse(part *openCodePart) {
	if part == nil {
		return
	}
	toolName := Sanitize(strings.TrimSpace(part.Tool))
	callID := strings.TrimSpace(part.CallID)
	step := buildOpenCodeToolStep(toolName, callID, part.State)

	if callID != "" {
		if idx, ok := a.stepIdxByCallID[callID]; ok {
			step.Index = idx
			a.steps[idx] = step
			return
		}
		step.Index = len(a.steps)
		a.stepIdxByCallID[callID] = step.Index
		a.steps = append(a.steps, step)
		return
	}
	step.Index = len(a.steps)
	a.steps = append(a.steps, step)
}

func buildOpenCodeToolStep(toolName, callID string, state *openCodeToolState) Step {
	step := Step{
		State:    "DONE",
		Type:     "tool",
		ToolName: toolName,
		Tool: &ToolInfo{
			Name: toolName,
		},
	}
	if state == nil {
		if isSubagentTool(toolName) {
			step.Subagents = appendUniqueSubagent(step.Subagents, buildOpenCodeSubagentRef(toolName, callID, nil, nil))
		}
		return step
	}

	if strings.EqualFold(state.Status, "running") || strings.EqualFold(state.Status, "pending") {
		step.State = "incomplete"
		step.Incomplete = true
	}
	step.DurationSeconds = openCodeTimeDuration(state.Time)
	step.Tool.Parameters = decodeToolParameters(state.Input)
	if out, ok := decodeToolOutput(state.Output); ok {
		step.Tool.Output = out
	}
	step.Tool.Error = extractOpenCodeToolError(state, step.Tool.Output)

	if isSubagentTool(toolName) {
		sub := buildOpenCodeSubagentRef(toolName, callID, step.Tool.Parameters, state)
		step.Subagents = appendUniqueSubagent(step.Subagents, sub)
	}
	return step
}

func (a *openCodeAccumulator) applyStepFinish(part *openCodePart) {
	a.stepFinishes++
	a.inStep = false
	if part == nil {
		return
	}
	if reason := Sanitize(strings.TrimSpace(part.Reason)); reason != "" {
		a.finishedReason = reason
	}
	usage := openCodeTokensToUsage(part.Tokens)
	if usage == nil {
		return
	}
	a.hasUsage = true
	a.totalUsage.InputTokens += usage.InputTokens
	a.totalUsage.OutputTokens += usage.OutputTokens
	a.totalUsage.ThinkingTokens += usage.ThinkingTokens
	a.totalUsage.CacheReadTokens += usage.CacheReadTokens
	a.totalUsage.TotalTokens += usage.TotalTokens

	for i := len(a.steps) - 1; i >= a.turnStartStepIdx; i-- {
		if a.steps[i].Type == "agent_response" {
			u := *usage
			a.steps[i].Usage = &u
			break
		}
	}
}

func (a *openCodeAccumulator) applyErrorEvent(evt openCodeEvent) {
	a.inStep = false
	rawErr := evt.Error
	trimmedErr := strings.TrimSpace(string(rawErr))
	if (trimmedErr == "" || trimmedErr == "null") && evt.Part != nil {
		rawErr = evt.Part.Error
	}
	msg := formatOpenCodeErrorMessage(rawErr)
	if msg == "" {
		msg = "opencode error"
	}
	a.errors = appendUniqueString(a.errors, msg)
}

func (a *openCodeAccumulator) finalize() Parsed {
	if a.inStep && len(a.steps) > a.turnStartStepIdx {
		last := &a.steps[len(a.steps)-1]
		last.Incomplete = true
		last.State = "incomplete"
	}
	for i := range a.steps {
		a.steps[i].Index = i
	}

	status := "success"
	if len(a.errors) > 0 {
		status = "error"
	}
	numTurns := max(a.stepStarts, a.stepFinishes)
	if numTurns == 0 && (len(a.steps) > 0 || len(a.errors) > 0) {
		numTurns = 1
	}

	res := ResultEnvelope{
		ConversationID: a.out.ConversationID,
		Status:         status,
		Response:       joinOpenCodeTextSegments(a.lastTurnTexts),
		Error:          strings.Join(a.errors, "\n"),
		NumTurns:       numTurns,
		FinishedReason: a.finishedReason,
	}
	if a.lastTimestampMs > a.firstTimestampMs && a.firstTimestampMs > 0 {
		res.DurationSeconds = (a.lastTimestampMs - a.firstTimestampMs) / 1000.0
	}
	if a.hasUsage {
		u := normalizeUsage(a.totalUsage)
		res.Usage = &u
	}

	a.out.Steps = a.steps
	a.out.Result = &res
	a.out.Summary = buildSummary(a.out)
	return a.out
}

func openCodeTimeDuration(t *openCodeTime) float64 {
	if t == nil || t.Start <= 0 || t.End <= t.Start {
		return 0
	}
	return (t.End - t.Start) / 1000.0
}

func openCodeTokensToUsage(t *openCodeTokens) *TokenUsage {
	if t == nil {
		return nil
	}
	u := TokenUsage{
		InputTokens:    t.Input,
		OutputTokens:   t.Output,
		ThinkingTokens: t.Reasoning,
		TotalTokens:    t.Total,
	}
	if t.Cache != nil {
		u.CacheReadTokens = t.Cache.Read
	}
	u = normalizeUsage(u)
	if !hasAnyUsage(u) {
		return nil
	}
	return &u
}

func extractOpenCodeToolError(state *openCodeToolState, sanitizedOutput string) *ToolError {
	if te := decodeOpenCodeToolError(state.Error); te != nil {
		return te
	}
	if code, ok := extractOpenCodeExitCode(state.Metadata); ok && code != 0 {
		firstLine, _, _ := strings.Cut(strings.TrimSpace(sanitizedOutput), "\n")
		msg := fmt.Sprintf("exit code %d", code)
		if firstLine != "" {
			msg = fmt.Sprintf("exit code %d: %s", code, firstLine)
		}
		return &ToolError{
			Type:    "ExitError",
			Message: msg,
		}
	}
	if strings.EqualFold(state.Status, "error") {
		firstLine, _, _ := strings.Cut(strings.TrimSpace(sanitizedOutput), "\n")
		msg := cmp.Or(firstLine, Sanitize(strings.TrimSpace(state.Title)), "tool execution failed")
		return &ToolError{
			Type:    "ToolError",
			Message: msg,
		}
	}
	return nil
}

func extractOpenCodeExitCode(meta *openCodeMetadata) (int, bool) {
	if meta == nil {
		return 0, false
	}
	if meta.ExitCode != nil {
		return *meta.ExitCode, true
	}
	if meta.ExitCodeSnake != nil {
		return *meta.ExitCodeSnake, true
	}
	if meta.Exit != nil {
		return *meta.Exit, true
	}
	return 0, false
}

type openCodeErrorObject struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Message string `json:"message"`
	Data    *struct {
		Message string `json:"message"`
	} `json:"data"`
}

func decodeOpenCodeToolError(raw json.RawMessage) *ToolError {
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
	var obj openCodeErrorObject
	if err := json.Unmarshal(raw, &obj); err == nil {
		errType := Sanitize(strings.TrimSpace(cmp.Or(obj.Type, obj.Name)))
		msg := strings.TrimSpace(obj.Message)
		if msg == "" && obj.Data != nil {
			msg = strings.TrimSpace(obj.Data.Message)
		}
		msg = Sanitize(msg)
		if errType == "" && msg == "" {
			return nil
		}
		return &ToolError{Type: errType, Message: msg}
	}
	return &ToolError{Message: Sanitize(trimmed)}
}

func formatOpenCodeErrorMessage(raw json.RawMessage) string {
	te := decodeOpenCodeToolError(raw)
	if te == nil {
		return ""
	}
	if te.Type != "" && te.Message != "" {
		return te.Type + ": " + te.Message
	}
	return cmp.Or(te.Message, te.Type)
}

func decodeOpenCodeModel(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return Sanitize(strings.TrimSpace(s))
	}
	var obj struct {
		ProviderID string `json:"providerID"`
		ModelID    string `json:"modelID"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		provider := strings.TrimSpace(obj.ProviderID)
		model := strings.TrimSpace(obj.ModelID)
		if provider != "" && model != "" {
			return Sanitize(provider + "/" + model)
		}
		return Sanitize(cmp.Or(model, provider))
	}
	return ""
}

func buildOpenCodeSubagentRef(toolName, callID string, params map[string]any, state *openCodeToolState) SubagentRef {
	ref := extractSubagentFromParams(params)
	if ref.TypeName == "" {
		ref.TypeName = toolName
	}
	if ref.Role == "" && state != nil {
		ref.Role = Sanitize(strings.TrimSpace(state.Title))
	}
	ref.ConversationID = extractOpenCodeSubagentConvID(callID, params, state)
	return sanitizeSubagent(ref)
}

func extractOpenCodeSubagentConvID(callID string, params map[string]any, state *openCodeToolState) string {
	if state != nil && state.Metadata != nil {
		if id := cmp.Or(
			strings.TrimSpace(state.Metadata.SessionID),
			strings.TrimSpace(state.Metadata.SessionIDUpper),
			strings.TrimSpace(state.Metadata.ConversationID),
		); id != "" {
			return id
		}
	}
	for k, v := range params {
		str, ok := v.(string)
		if !ok || strings.TrimSpace(str) == "" {
			continue
		}
		switch strings.ToLower(strings.ReplaceAll(k, "_", "")) {
		case "sessionid", "conversationid", "taskid":
			return strings.TrimSpace(str)
		}
	}
	return strings.TrimSpace(callID)
}

func joinOpenCodeTextSegments(segments []openCodeTextSegment) string {
	if len(segments) == 0 {
		return ""
	}
	var b strings.Builder
	for i, seg := range segments {
		if i > 0 && needsNewlineSeparator(segments[i-1].text, seg.text) {
			b.WriteByte('\n')
		}
		b.WriteString(seg.text)
	}
	return b.String()
}

func needsNewlineSeparator(prev, next string) bool {
	if prev == "" || next == "" {
		return false
	}
	last := prev[len(prev)-1]
	first := next[0]
	if last == '\n' || last == '\r' || last == ' ' || last == '\t' {
		return false
	}
	if first == '\n' || first == '\r' || first == ' ' || first == '\t' {
		return false
	}
	return true
}
