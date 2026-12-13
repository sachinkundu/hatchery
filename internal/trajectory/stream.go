package trajectory

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// SemanticKind identifies the UI-facing category of a redacted stream event.
type SemanticKind string

const (
	SemanticFocus     SemanticKind = "FOCUS"
	SemanticRead      SemanticKind = "READ"
	SemanticEdit      SemanticKind = "EDIT"
	SemanticVerify    SemanticKind = "VERIFY"
	SemanticVerdict   SemanticKind = "VERDICT"
	SemanticStepState SemanticKind = "STEP_STATE"
)

const (
	maxFocusRunes    = 140
	maxCommandRunes  = 140
	maxReadBasenames = 3
	maxLCSLines      = 1500
)

var zeroExitPattern = regexp.MustCompile(`(?i)\b(?:command exited with code|exited with status|exit status|exit code:?)\s+0\b`)

// VerdictFinding represents a single structured review finding surfaced in a VERDICT delta.
type VerdictFinding struct {
	Category string `json:"category,omitempty"`
	Severity string `json:"severity,omitempty"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Title    string `json:"title,omitempty"`
	Message  string `json:"message"`
}

// SemanticDelta is a compact, secret-scrubbed semantic event extracted incrementally
// from agy --output-format stream-json or opencode run --format json NDJSON streams.
type SemanticDelta struct {
	Kind            SemanticKind     `json:"kind"`
	Summary         string           `json:"summary"`
	Path            string           `json:"path,omitempty"`
	Files           []string         `json:"files,omitempty"`
	LinesAdded      int              `json:"lines_added,omitempty"`
	LinesDeleted    int              `json:"lines_deleted,omitempty"`
	Command         string           `json:"command,omitempty"`
	ExitCode        *int             `json:"exit_code,omitempty"`
	DurationSeconds float64          `json:"duration_seconds,omitempty"`
	Verdict         string           `json:"verdict,omitempty"`
	Findings        []VerdictFinding `json:"findings,omitempty"`
	StepState       string           `json:"step_state,omitempty"`
	Model           string           `json:"model,omitempty"`
	Usage           *TokenUsage      `json:"usage,omitempty"`
	StepIndex       int              `json:"step_index,omitempty"`
}

type agyStreamStep struct {
	step         Step
	emitted      bool
	usageCounted bool
}

type openCodeStreamCall struct {
	toolName string
	state    *openCodeToolState
	emitted  bool
}

type streamLineProbe struct {
	Event string `json:"event"`
	Type  string `json:"type"`
}

type rawVerdictPayload struct {
	Verdict  string           `json:"verdict"`
	Summary  string           `json:"summary"`
	Feedback string           `json:"feedback"`
	Issues   []string         `json:"issues"`
	Findings []VerdictFinding `json:"findings"`
}

// StreamAccumulator incrementally decodes arbitrary byte-split NDJSON chunks from either
// agy --output-format stream-json or opencode run --format json into redacted SemanticDeltas.
type StreamAccumulator struct {
	repoRoot          string
	detectedCwd       string
	pending           []byte
	model             string
	usage             TokenUsage
	hasUsage          bool
	lastFocus         string
	pendingReads      []string
	pendingReadStep   int
	agySteps          map[int]*agyStreamStep
	agyLastAgentText  string
	agyVerdictEmitted bool
	ocCalls           map[string]*openCodeStreamCall
	ocSeenParts       map[string]bool
	ocTurnTexts       []openCodeTextSegment
	ocVerdictEmitted  bool
	ocStepSeq         int
	currentAction     *ActiveAction
	activeAgyTools    map[int]ActiveAction
	activeAgyOrder    []int
	activeOCTools     map[string]ActiveAction
	activeOCOrder     []string
}

// NewStreamAccumulator constructs a StreamAccumulator that strips repoRoot and
// standard sandbox workspace prefixes from emitted paths.
func NewStreamAccumulator(repoRoot string) *StreamAccumulator {
	return &StreamAccumulator{
		repoRoot:    normalizePrefix(repoRoot),
		agySteps:    make(map[int]*agyStreamStep),
		ocCalls:     make(map[string]*openCodeStreamCall),
		ocSeenParts: make(map[string]bool),
	}
}

// Feed appends an arbitrary byte chunk (e.g., from an HTTP Range tail) and returns
// any newly completed, secret-scrubbed SemanticDeltas.
func (a *StreamAccumulator) Feed(chunk []byte) []SemanticDelta {
	if len(chunk) == 0 {
		return nil
	}
	a.pending = append(a.pending, chunk...)

	var deltas []SemanticDelta
	for {
		idx := bytes.IndexByte(a.pending, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimSuffix(string(a.pending[:idx]), "\r")
		rem := len(a.pending) - (idx + 1)
		if rem > 0 {
			copy(a.pending, a.pending[idx+1:])
		}
		a.pending = a.pending[:rem]
		a.processLine(line, &deltas)
	}
	return deltas
}

// Flush processes any trailing buffered line without a terminating newline, checks
// for any unemitted final verdict text, and flushes any pending grouped READ burst.
func (a *StreamAccumulator) Flush() []SemanticDelta {
	var deltas []SemanticDelta
	if len(a.pending) > 0 {
		line := strings.TrimSuffix(string(a.pending), "\r")
		a.pending = nil
		a.processLine(line, &deltas)
	}
	if !a.ocVerdictEmitted && len(a.ocTurnTexts) > 0 {
		if delta, ok := a.parseVerdictDelta(joinOpenCodeTextSegments(a.ocTurnTexts), a.ocStepSeq); ok {
			a.flushReadBurst(&deltas)
			a.ocVerdictEmitted = true
			a.appendDelta(&deltas, delta)
		}
	}
	if !a.agyVerdictEmitted && a.agyLastAgentText != "" {
		if delta, ok := a.parseVerdictDelta(a.agyLastAgentText, 0); ok {
			a.flushReadBurst(&deltas)
			a.agyVerdictEmitted = true
			a.appendDelta(&deltas, delta)
		}
	}
	a.flushReadBurst(&deltas)
	return deltas
}

// Usage returns the cumulative token usage observed so far.
func (a *StreamAccumulator) Usage() TokenUsage {
	return normalizeUsage(a.usage)
}

// Model returns the sanitized model ID detected so far.
func (a *StreamAccumulator) Model() string {
	return a.model
}

// CurrentAction returns a copy of the currently executing action observed in the stream,
// or nil when no structured action is active.
func (a *StreamAccumulator) CurrentAction() *ActiveAction {
	if a == nil || a.currentAction == nil {
		return nil
	}
	cp := *a.currentAction
	return &cp
}

func (a *StreamAccumulator) processLine(rawLine string, out *[]SemanticDelta) {
	line := strings.TrimSpace(rawLine)
	if !strings.HasPrefix(line, "{") {
		return
	}
	var probe streamLineProbe
	if err := json.Unmarshal([]byte(line), &probe); err != nil {
		return
	}
	if probe.Event != "" {
		var evt rawStreamEvent
		if err := json.Unmarshal([]byte(line), &evt); err == nil {
			a.handleAgyEvent(evt, out)
		}
		return
	}
	if isOpenCodeEventType(probe.Type) {
		var evt openCodeEvent
		if err := json.Unmarshal([]byte(line), &evt); err == nil {
			a.handleOpenCodeEvent(evt, out)
		}
		return
	}
	var legacy rawStreamEvent
	if err := json.Unmarshal([]byte(line), &legacy); err == nil {
		if legacy.Status != "" || legacy.Response != "" || legacy.Error != "" {
			res := ResultEnvelope{
				ConversationID:   legacy.ConversationID,
				Status:           legacy.Status,
				Response:         legacy.Response,
				Error:            legacy.Error,
				DurationSeconds:  legacy.DurationSecs,
				NumTurns:         legacy.NumTurns,
				StructuredOutput: legacy.StructuredOut,
				Usage:            legacy.Usage,
				FinishedReason:   legacy.FinishedReason,
			}
			a.handleAgyResult(&res, out)
		}
	}
}

func (a *StreamAccumulator) handleAgyEvent(evt rawStreamEvent, out *[]SemanticDelta) {
	switch evt.Event {
	case "init":
		if evt.Init == nil {
			return
		}
		if cwd := normalizePrefix(Sanitize(evt.Init.Cwd)); cwd != "" {
			a.detectedCwd = cwd
		}
		if a.currentAction == nil {
			a.currentAction = llmThinkingAction()
		}
		if a.recordModel(evt.Init.Model) {
			a.appendDelta(out, SemanticDelta{
				Kind:      SemanticStepState,
				Summary:   "Model " + a.model,
				StepState: "running",
				Model:     a.model,
			})
		}
	case "step_update":
		a.handleAgyStepUpdate(evt.StepUpdate, out)
	case "result":
		a.handleAgyResult(evt.Result, out)
	}
}

func (a *StreamAccumulator) handleAgyStepUpdate(su *rawStepUpdate, out *[]SemanticDelta) {
	if su == nil {
		return
	}
	st := a.mergeAgyStep(*su)
	toolName := resolveToolName(st.step)

	if strings.EqualFold(toolName, "update_focus") && !st.emitted {
		if focus := extractFocusParam(toolParams(st.step.Tool)); focus != "" {
			st.emitted = true
			a.emitFocus(focus, st.step.Index, out)
		}
	}
	if isActiveStepState(st.step.State) {
		a.recordActiveAgyStep(st.step, toolName)
		return
	}

	if isToolStep(st.step) {
		a.finishActiveAgyTool(st.step.Index)
	} else if st.step.Type == "agent_response" && len(a.activeAgyTools) == 0 {
		a.currentAction = llmThinkingAction()
	}

	if !st.emitted {
		st.emitted = true
		a.emitCompletedAgyStep(st.step, toolName, out)
	}

	if st.step.Usage != nil && !st.usageCounted && hasAnyUsage(*st.step.Usage) {
		st.usageCounted = true
		a.addUsage(*st.step.Usage)
		a.emitStepState("running", "Updated token usage", st.step.Index, st.step.DurationSeconds, out)
	}
}

func (a *StreamAccumulator) mergeAgyStep(su rawStepUpdate) *agyStreamStep {
	st, ok := a.agySteps[su.StepIndex]
	if !ok {
		st = &agyStreamStep{step: Step{Index: su.StepIndex}}
		a.agySteps[su.StepIndex] = st
	}
	acc := &st.step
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
	return st
}

func (a *StreamAccumulator) emitCompletedAgyStep(step Step, toolName string, out *[]SemanticDelta) {
	if isToolStep(step) {
		exitCode := detectAgyExitCode(step.Tool, step.State)
		a.emitToolDelta(toolName, toolParams(step.Tool), exitCode, step.DurationSeconds, step.Index, out)
		return
	}
	if step.Type == "agent_response" {
		sanitized := Sanitize(step.Text)
		if sanitized == "" {
			return
		}
		a.agyLastAgentText = sanitized
		if _, isVerdict := a.parseVerdictDelta(sanitized, step.Index); isVerdict {
			return
		}
		a.emitFocus(sanitized, step.Index, out)
	}
}

func (a *StreamAccumulator) handleAgyResult(res *ResultEnvelope, out *[]SemanticDelta) {
	if res == nil {
		return
	}
	a.clearActiveActions()
	a.flushReadBurst(out)

	clean := sanitizeResult(*res)
	if clean.Usage != nil && hasAnyUsage(*clean.Usage) {
		a.usage = normalizeUsage(*clean.Usage)
		a.hasUsage = true
	}

	if !a.agyVerdictEmitted {
		candidates := []string{
			strings.TrimSpace(string(clean.StructuredOutput)),
			clean.Response,
			a.agyLastAgentText,
		}
		for _, candidate := range candidates {
			if candidate == "" || candidate == "null" {
				continue
			}
			if delta, ok := a.parseVerdictDelta(candidate, 0); ok {
				a.agyVerdictEmitted = true
				a.appendDelta(out, delta)
				break
			}
		}
	}

	state := "done"
	summary := "Completed"
	lowerStatus := strings.ToLower(strings.TrimSpace(clean.Status))
	if lowerStatus == "error" || lowerStatus == "failed" || strings.TrimSpace(clean.Error) != "" {
		state = "failed"
		summary = cmp.Or(conciseLine(clean.Error, maxFocusRunes), "Failed")
	}
	a.emitStepState(state, summary, 0, clean.DurationSeconds, out)
}

func (a *StreamAccumulator) handleOpenCodeEvent(evt openCodeEvent, out *[]SemanticDelta) {
	modelChanged := a.recordModel(decodeOpenCodeModel(evt.Model))

	switch evt.Type {
	case "step_start":
		a.ocStepSeq++
		a.ocTurnTexts = nil
		a.ocVerdictEmitted = false
		if len(a.activeOCTools) == 0 {
			a.currentAction = llmThinkingAction()
		}
		if modelChanged {
			a.emitStepState("running", "Model "+a.model, a.ocStepSeq, 0, out)
		}
	case "reasoning":
		if len(a.activeOCTools) == 0 {
			a.currentAction = llmThinkingAction()
		}
		a.handleOpenCodeReasoning(evt.Part, out)
	case "text":
		if len(a.activeOCTools) == 0 {
			a.currentAction = llmThinkingAction()
		}
		a.handleOpenCodeText(evt.Part, out)
	case "tool_use":
		a.handleOpenCodeToolUse(evt.Part, out)
	case "step_finish":
		a.handleOpenCodeStepFinish(evt.Part, out)
	case "error":
		a.handleOpenCodeError(evt, out)
	}
}

func (a *StreamAccumulator) handleOpenCodeReasoning(part *openCodePart, out *[]SemanticDelta) {
	if part == nil {
		return
	}
	if !a.claimOpenCodePart(part.ID) {
		return
	}
	a.emitFocus(Sanitize(part.Text), a.ocStepSeq, out)
}

func (a *StreamAccumulator) handleOpenCodeText(part *openCodePart, out *[]SemanticDelta) {
	if part == nil {
		return
	}
	text := Sanitize(part.Text)
	if text == "" {
		return
	}
	partID := strings.TrimSpace(part.ID)
	a.upsertOpenCodeTurnText(partID, text)
	if !a.claimOpenCodePart(partID) {
		return
	}
	if _, isVerdict := a.parseVerdictDelta(text, a.ocStepSeq); isVerdict || looksLikeJSONFragment(text) {
		return
	}
	a.emitFocus(text, a.ocStepSeq, out)
}

func (a *StreamAccumulator) upsertOpenCodeTurnText(partID, text string) {
	if partID != "" {
		for i := range a.ocTurnTexts {
			if a.ocTurnTexts[i].partID == partID {
				a.ocTurnTexts[i].text = text
				return
			}
		}
	}
	a.ocTurnTexts = append(a.ocTurnTexts, openCodeTextSegment{partID: partID, text: text})
}

func (a *StreamAccumulator) claimOpenCodePart(partID string) bool {
	trimmed := strings.TrimSpace(partID)
	if trimmed == "" {
		return true
	}
	if a.ocSeenParts[trimmed] {
		return false
	}
	a.ocSeenParts[trimmed] = true
	return true
}

func (a *StreamAccumulator) handleOpenCodeToolUse(part *openCodePart, out *[]SemanticDelta) {
	if part == nil {
		return
	}
	toolName := Sanitize(strings.TrimSpace(part.Tool))
	callID := strings.TrimSpace(part.CallID)
	call := a.mergeOpenCodeCall(callID, toolName, part.State)
	if call.emitted {
		return
	}
	params := decodeOpenCodeToolInput(call.state)
	if strings.EqualFold(call.toolName, "update_focus") {
		if focus := extractFocusParam(params); focus != "" {
			call.emitted = true
			a.emitFocus(focus, a.ocStepSeq, out)
		}
		return
	}
	if call.state != nil && isActiveStepState(call.state.Status) {
		if !isMetadataOnlyTool(call.toolName) {
			a.trackActiveOCTool(callID, a.describeActiveTool(call.toolName, params))
		}
		return
	}
	a.finishActiveOCTool(callID)
	call.emitted = true
	exitCode := detectOpenCodeExitCode(call.state)
	dur := 0.0
	if call.state != nil {
		dur = openCodeTimeDuration(call.state.Time)
	}
	a.emitToolDelta(call.toolName, params, exitCode, dur, a.ocStepSeq, out)
}

func (a *StreamAccumulator) mergeOpenCodeCall(callID, toolName string, state *openCodeToolState) *openCodeStreamCall {
	if callID == "" {
		return &openCodeStreamCall{toolName: toolName, state: state}
	}
	call, ok := a.ocCalls[callID]
	if !ok {
		call = &openCodeStreamCall{toolName: toolName, state: state}
		a.ocCalls[callID] = call
		return call
	}
	if toolName != "" {
		call.toolName = toolName
	}
	if state != nil {
		if call.state != nil && len(bytes.TrimSpace(state.Input)) == 0 && len(bytes.TrimSpace(call.state.Input)) > 0 {
			merged := *state
			merged.Input = call.state.Input
			call.state = &merged
		} else {
			call.state = state
		}
	}
	return call
}

func (a *StreamAccumulator) handleOpenCodeStepFinish(part *openCodePart, out *[]SemanticDelta) {
	var reason string
	if part != nil {
		reason = strings.TrimSpace(part.Reason)
		if usage := openCodeTokensToUsage(part.Tokens); usage != nil {
			a.addUsage(*usage)
		}
	}
	if !a.ocVerdictEmitted && len(a.ocTurnTexts) > 0 {
		if delta, ok := a.parseVerdictDelta(joinOpenCodeTextSegments(a.ocTurnTexts), a.ocStepSeq); ok {
			a.flushReadBurst(out)
			a.ocVerdictEmitted = true
			a.appendDelta(out, delta)
		}
	}
	state := "running"
	summary := "Step completed"
	if strings.EqualFold(reason, "stop") {
		a.clearActiveActions()
		a.flushReadBurst(out)
		state = "done"
		summary = "Completed"
	} else if len(a.activeOCTools) == 0 {
		a.currentAction = llmThinkingAction()
	}
	a.emitStepState(state, summary, a.ocStepSeq, 0, out)
}

func (a *StreamAccumulator) handleOpenCodeError(evt openCodeEvent, out *[]SemanticDelta) {
	a.clearActiveActions()
	a.flushReadBurst(out)
	rawErr := evt.Error
	trimmedErr := strings.TrimSpace(string(rawErr))
	if (trimmedErr == "" || trimmedErr == "null") && evt.Part != nil {
		rawErr = evt.Part.Error
	}
	msg := cmp.Or(conciseLine(formatOpenCodeErrorMessage(rawErr), maxFocusRunes), "opencode error")
	a.emitStepState("failed", msg, a.ocStepSeq, 0, out)
}

func (a *StreamAccumulator) emitToolDelta(
	toolName string,
	params map[string]any,
	exitCode *int,
	durationSeconds float64,
	stepIndex int,
	out *[]SemanticDelta,
) {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	switch {
	case lower == "update_focus":
		if focus := extractFocusParam(params); focus != "" {
			a.emitFocus(focus, stepIndex, out)
		}
	case isReadSearchTool(lower):
		a.recordReadTool(lower, params, stepIndex)
	case isEditTool(lower):
		a.flushReadBurst(out)
		a.emitEditDelta(params, durationSeconds, stepIndex, out)
	case isShellCommandTool(lower):
		a.flushReadBurst(out)
		a.emitVerifyDelta(params, exitCode, durationSeconds, stepIndex, out)
	default:
		a.flushReadBurst(out)
	}
}

func (a *StreamAccumulator) recordReadTool(lowerTool string, params map[string]any, stepIndex int) {
	targets := extractReadStreamTargets(lowerTool, params)
	for _, raw := range targets {
		rel := a.stripWorkspacePrefix(raw)
		if rel == "" {
			continue
		}
		if !slices.Contains(a.pendingReads, rel) {
			a.pendingReads = append(a.pendingReads, rel)
		}
	}
	if len(targets) > 0 {
		a.pendingReadStep = stepIndex
	}
}

func (a *StreamAccumulator) flushReadBurst(out *[]SemanticDelta) {
	if len(a.pendingReads) == 0 {
		return
	}
	files := slices.Clone(a.pendingReads)
	stepIdx := a.pendingReadStep
	a.pendingReads = nil
	a.pendingReadStep = 0

	delta := SemanticDelta{
		Kind:      SemanticRead,
		Summary:   formatReadBurstSummary(files),
		Files:     files,
		StepIndex: stepIdx,
	}
	if len(files) == 1 {
		delta.Path = files[0]
	}
	a.appendDelta(out, delta)
}

func (a *StreamAccumulator) emitEditDelta(params map[string]any, durationSeconds float64, stepIndex int, out *[]SemanticDelta) {
	relPath := a.stripWorkspacePrefix(extractPrimaryPath(params))
	added, deleted, patchPath := computeEditLineDiff(params)
	if relPath == "" && patchPath != "" {
		relPath = a.stripWorkspacePrefix(patchPath)
	}
	summary := relPath
	if summary == "" {
		summary = "file edit"
	}
	if added > 0 || deleted > 0 {
		summary = fmt.Sprintf("%s (+%d -%d)", summary, added, deleted)
	}
	a.appendDelta(out, SemanticDelta{
		Kind:            SemanticEdit,
		Summary:         summary,
		Path:            relPath,
		LinesAdded:      added,
		LinesDeleted:    deleted,
		DurationSeconds: durationSeconds,
		StepIndex:       stepIndex,
	})
}

func (a *StreamAccumulator) emitVerifyDelta(params map[string]any, exitCode *int, durationSeconds float64, stepIndex int, out *[]SemanticDelta) {
	cmd := conciseLine(Sanitize(extractCommandString(params)), 0)
	shortCmd := conciseLine(cmd, maxCommandRunes)
	summary := cmp.Or(shortCmd, "shell command")
	if exitCode != nil && *exitCode != 0 {
		summary = fmt.Sprintf("%s (exit %d)", summary, *exitCode)
	}
	a.appendDelta(out, SemanticDelta{
		Kind:            SemanticVerify,
		Summary:         summary,
		Command:         cmd,
		ExitCode:        exitCode,
		DurationSeconds: durationSeconds,
		StepIndex:       stepIndex,
	})
}

func (a *StreamAccumulator) emitFocus(rawText string, stepIndex int, out *[]SemanticDelta) {
	focus := conciseLine(Sanitize(rawText), maxFocusRunes)
	if focus == "" || focus == a.lastFocus {
		return
	}
	a.flushReadBurst(out)
	a.lastFocus = focus
	a.appendDelta(out, SemanticDelta{
		Kind:      SemanticFocus,
		Summary:   focus,
		StepIndex: stepIndex,
	})
}

func (a *StreamAccumulator) emitStepState(state, summary string, stepIndex int, durationSeconds float64, out *[]SemanticDelta) {
	var usagePtr *TokenUsage
	if a.hasUsage {
		u := normalizeUsage(a.usage)
		usagePtr = &u
	}
	a.appendDelta(out, SemanticDelta{
		Kind:            SemanticStepState,
		Summary:         summary,
		StepState:       state,
		Model:           a.model,
		Usage:           usagePtr,
		DurationSeconds: durationSeconds,
		StepIndex:       stepIndex,
	})
}

func (a *StreamAccumulator) recordModel(raw string) bool {
	clean := strings.TrimSpace(Sanitize(raw))
	if clean == "" || clean == a.model {
		return false
	}
	a.model = clean
	return true
}

func (a *StreamAccumulator) addUsage(u TokenUsage) {
	n := normalizeUsage(u)
	a.hasUsage = true
	a.usage.InputTokens += n.InputTokens
	a.usage.OutputTokens += n.OutputTokens
	a.usage.ThinkingTokens += n.ThinkingTokens
	a.usage.CacheReadTokens += n.CacheReadTokens
	a.usage.TotalTokens += n.TotalTokens
}

func (a *StreamAccumulator) appendDelta(out *[]SemanticDelta, delta SemanticDelta) {
	*out = append(*out, sanitizeDelta(delta))
}

func (a *StreamAccumulator) stripWorkspacePrefix(raw string) string {
	norm := normalizeRepoPath(Sanitize(raw))
	if norm == "" {
		return ""
	}
	prefixes := []string{a.repoRoot, a.detectedCwd, "/work/workspace", "/workspace"}
	for _, prefix := range prefixes {
		if prefix == "" {
			continue
		}
		if norm == prefix {
			return "."
		}
		if trimmed, ok := strings.CutPrefix(norm, prefix+"/"); ok {
			norm = trimmed
			break
		}
	}
	for strings.HasPrefix(norm, "./") {
		norm = strings.TrimPrefix(norm, "./")
	}
	return Sanitize(norm)
}

func (a *StreamAccumulator) parseVerdictDelta(raw string, stepIndex int) (SemanticDelta, bool) {
	payload, ok := extractVerdictPayload(raw)
	if !ok {
		return SemanticDelta{}, false
	}
	verdict := strings.ToLower(strings.TrimSpace(Sanitize(payload.Verdict)))
	if verdict == "" {
		return SemanticDelta{}, false
	}
	findings := make([]VerdictFinding, 0, len(payload.Findings)+len(payload.Issues))
	for _, f := range payload.Findings {
		clean := VerdictFinding{
			Category: Sanitize(strings.TrimSpace(f.Category)),
			Severity: Sanitize(strings.TrimSpace(f.Severity)),
			Path:     a.stripWorkspacePrefix(f.Path),
			Line:     f.Line,
			Title:    Sanitize(strings.TrimSpace(f.Title)),
			Message:  Sanitize(strings.TrimSpace(f.Message)),
		}
		if clean.Message == "" && clean.Title != "" {
			clean.Message = clean.Title
		}
		if clean.Message != "" {
			findings = append(findings, clean)
		}
	}
	if len(findings) == 0 {
		for _, issue := range payload.Issues {
			msg := Sanitize(strings.TrimSpace(issue))
			if msg != "" {
				findings = append(findings, VerdictFinding{Message: msg})
			}
		}
	}

	summary := conciseLine(Sanitize(cmp.Or(payload.Summary, payload.Feedback)), maxFocusRunes)
	if summary == "" {
		if len(findings) > 0 {
			summary = fmt.Sprintf("Verdict: %s (%d findings)", verdict, len(findings))
		} else {
			summary = "Verdict: " + verdict
		}
	}

	return SemanticDelta{
		Kind:      SemanticVerdict,
		Summary:   summary,
		Verdict:   verdict,
		Findings:  findings,
		StepIndex: stepIndex,
	}, true
}

func sanitizeDelta(d SemanticDelta) SemanticDelta {
	d.Summary = Sanitize(d.Summary)
	d.Path = Sanitize(d.Path)
	d.Command = Sanitize(d.Command)
	d.Verdict = Sanitize(d.Verdict)
	d.StepState = Sanitize(d.StepState)
	d.Model = Sanitize(d.Model)
	if len(d.Files) > 0 {
		cleanFiles := make([]string, len(d.Files))
		for i, f := range d.Files {
			cleanFiles[i] = Sanitize(f)
		}
		d.Files = cleanFiles
	}
	if len(d.Findings) > 0 {
		cleanFindings := make([]VerdictFinding, len(d.Findings))
		for i, f := range d.Findings {
			cleanFindings[i] = VerdictFinding{
				Category: Sanitize(f.Category),
				Severity: Sanitize(f.Severity),
				Path:     Sanitize(f.Path),
				Line:     f.Line,
				Title:    Sanitize(f.Title),
				Message:  Sanitize(f.Message),
			}
		}
		d.Findings = cleanFindings
	}
	return d
}

func isActiveStepState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "active", "pending", "running":
		return true
	default:
		return false
	}
}

func isReadSearchTool(lowerTool string) bool {
	switch lowerTool {
	case "read_file",
		"view_file",
		"read",
		"glob",
		"grep",
		"find_by_name",
		"grep_search",
		"list_dir",
		"list_files",
		"view_file_outline",
		"view_code_item":
		return true
	default:
		return false
	}
}

func isEditTool(lowerTool string) bool {
	switch lowerTool {
	case "edit_file",
		"write_file",
		"edit",
		"write",
		"patch",
		"multiedit",
		"replace_file_content",
		"multi_replace_file_content",
		"write_to_file":
		return true
	default:
		return false
	}
}

func toolParams(info *ToolInfo) map[string]any {
	if info == nil {
		return nil
	}
	return info.Parameters
}

func decodeOpenCodeToolInput(state *openCodeToolState) map[string]any {
	if state == nil {
		return nil
	}
	return decodeToolParameters(state.Input)
}

func extractFocusParam(params map[string]any) string {
	for k, v := range params {
		if strings.EqualFold(strings.TrimSpace(k), "focus") {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func extractReadStreamTargets(lowerTool string, params map[string]any) []string {
	paths := extractPathValues(params)
	if len(paths) > 0 {
		return paths
	}
	for _, key := range []string{"DirectoryPath", "directory_path", "SearchPath", "search_path", "SearchDirectory", "dir", "directory"} {
		if val := lookupStringParam(params, key); val != "" {
			return []string{val}
		}
	}
	for _, key := range []string{"pattern", "query", "glob"} {
		if val := lookupStringParam(params, key); val != "" {
			return []string{val}
		}
	}
	return []string{lowerTool}
}

func extractPrimaryPath(params map[string]any) string {
	paths := extractPathValues(params)
	if len(paths) > 0 {
		return paths[0]
	}
	return ""
}

func lookupStringParam(params map[string]any, targetKey string) string {
	for k, v := range params {
		if strings.EqualFold(strings.TrimSpace(k), targetKey) {
			if s, ok := v.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func formatReadBurstSummary(files []string) string {
	basenames := make([]string, 0, min(len(files), maxReadBasenames))
	for i := 0; i < len(files) && i < maxReadBasenames; i++ {
		base := path.Base(files[i])
		if base == "." || base == "/" || base == "" {
			base = files[i]
		}
		basenames = append(basenames, base)
	}
	if len(files) == 1 {
		return "1 file: " + basenames[0]
	}
	if len(files) > maxReadBasenames {
		return fmt.Sprintf("%d files: %s, ...", len(files), strings.Join(basenames, ", "))
	}
	return fmt.Sprintf("%d files: %s", len(files), strings.Join(basenames, ", "))
}

func computeEditLineDiff(params map[string]any) (added, deleted int, patchPath string) {
	if len(params) == 0 {
		return 0, 0, ""
	}
	if edits := lookupSliceParam(params, "edits", "replacement_chunks", "replacementchunks"); len(edits) > 0 {
		for _, item := range edits {
			if m, ok := item.(map[string]any); ok {
				a, d := diffSingleEditMap(m)
				added += a
				deleted += d
			}
		}
		return added, deleted, ""
	}
	if a, d, ok := diffSingleEditPair(params); ok {
		return a, d, ""
	}
	if patchText := lookupFirstStringRaw(params, "patch", "diff", "patchText", "patch_text"); patchText != "" {
		a, d, p := parseUnifiedDiffCounts(patchText)
		return a, d, p
	}
	if content := lookupFirstStringRaw(params, "content", "code_content", "codecontent", "text"); content != "" {
		return len(splitDiffLines(content)), 0, ""
	}
	return 0, 0, ""
}

func diffSingleEditMap(m map[string]any) (int, int) {
	a, d, _ := diffSingleEditPair(m)
	return a, d
}

func diffSingleEditPair(m map[string]any) (added, deleted int, ok bool) {
	pairs := [][2]string{
		{"target", "replacement"},
		{"targetcontent", "replacementcontent"},
		{"oldstring", "newstring"},
		{"oldtext", "newtext"},
		{"old", "new"},
	}
	for _, pair := range pairs {
		oldVal, hasOld := lookupRawStringNormalized(m, pair[0])
		newVal, hasNew := lookupRawStringNormalized(m, pair[1])
		if hasOld || hasNew {
			a, d := lineDiffCounts(oldVal, newVal)
			return a, d, true
		}
	}
	return 0, 0, false
}

func lookupRawStringNormalized(m map[string]any, normalizedKey string) (string, bool) {
	for k, v := range m {
		norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(k), "_", ""))
		if norm == normalizedKey {
			if s, ok := v.(string); ok {
				return s, true
			}
		}
	}
	return "", false
}

func lookupFirstStringRaw(m map[string]any, keys ...string) string {
	for _, want := range keys {
		wantNorm := strings.ToLower(strings.ReplaceAll(want, "_", ""))
		if s, ok := lookupRawStringNormalized(m, wantNorm); ok && s != "" {
			return s
		}
	}
	return ""
}

func lookupSliceParam(m map[string]any, keys ...string) []any {
	for _, want := range keys {
		wantNorm := strings.ToLower(strings.ReplaceAll(want, "_", ""))
		for k, v := range m {
			if strings.ToLower(strings.ReplaceAll(strings.TrimSpace(k), "_", "")) == wantNorm {
				if list, ok := v.([]any); ok && len(list) > 0 {
					return list
				}
			}
		}
	}
	return nil
}

func lineDiffCounts(oldText, newText string) (added, deleted int) {
	oldLines := splitDiffLines(oldText)
	newLines := splitDiffLines(newText)
	if len(oldLines) == 0 {
		return len(newLines), 0
	}
	if len(newLines) == 0 {
		return 0, len(oldLines)
	}

	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > prefix && newEnd > prefix && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}

	remOld := oldLines[prefix:oldEnd]
	remNew := newLines[prefix:newEnd]
	if len(remOld) == 0 || len(remNew) == 0 {
		return len(remNew), len(remOld)
	}
	if len(remOld)*len(remNew) > maxLCSLines*maxLCSLines {
		return len(remNew), len(remOld)
	}
	common := lcsLineLength(remOld, remNew)
	return len(remNew) - common, len(remOld) - common
}

func lcsLineLength(a, b []string) int {
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for _, lineA := range a {
		for j, lineB := range b {
			if lineA == lineB {
				curr[j+1] = prev[j] + 1
			} else {
				curr[j+1] = max(prev[j+1], curr[j])
			}
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func parseUnifiedDiffCounts(patchText string) (added, deleted int, filePath string) {
	for line := range strings.SplitSeq(strings.ReplaceAll(patchText, "\r\n", "\n"), "\n") {
		if after, ok := strings.CutPrefix(line, "+++ "); ok {
			if filePath == "" {
				cand := strings.TrimSpace(after)
				cand = strings.TrimPrefix(cand, "b/")
				if cand != "/dev/null" {
					filePath = cand
				}
			}
			continue
		}
		if strings.HasPrefix(line, "--- ") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			added++
		} else if strings.HasPrefix(line, "-") {
			deleted++
		}
	}
	return added, deleted, filePath
}

func detectAgyExitCode(info *ToolInfo, stepState string) *int {
	if info != nil {
		if code, ok := parseExitCodeFromText(info.Output); ok {
			return &code
		}
		if info.Error != nil {
			if code, ok := parseExitCodeFromText(info.Error.Message); ok {
				return &code
			}
			one := 1
			return &one
		}
	}
	if strings.EqualFold(stepState, "DONE") {
		zero := 0
		return &zero
	}
	return nil
}

func detectOpenCodeExitCode(state *openCodeToolState) *int {
	if state == nil {
		return nil
	}
	if code, ok := extractOpenCodeExitCode(state.Metadata); ok {
		return &code
	}
	outStr, _ := decodeToolOutput(state.Output)
	if code, ok := parseExitCodeFromText(outStr); ok {
		return &code
	}
	if te := decodeOpenCodeToolError(state.Error); te != nil {
		if code, ok := parseExitCodeFromText(te.Message); ok {
			return &code
		}
		one := 1
		return &one
	}
	if strings.EqualFold(state.Status, "error") {
		one := 1
		return &one
	}
	if strings.EqualFold(state.Status, "completed") {
		zero := 0
		return &zero
	}
	return nil
}

func parseExitCodeFromText(text string) (int, bool) {
	if text == "" {
		return 0, false
	}
	if m := nonZeroExitPattern.FindStringSubmatch(text); len(m) == 2 {
		if code, err := strconv.Atoi(m[1]); err == nil {
			return code, true
		}
	}
	if zeroExitPattern.MatchString(text) {
		return 0, true
	}
	return 0, false
}

func extractVerdictPayload(raw string) (rawVerdictPayload, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return rawVerdictPayload{}, false
	}
	if p, ok := tryUnmarshalVerdict(trimmed); ok {
		return p, true
	}
	if fenced, ok := extractFencedJSONBlock(trimmed); ok {
		if p, ok := tryUnmarshalVerdict(fenced); ok {
			return p, true
		}
	}
	if embedded, ok := extractEmbeddedVerdict(trimmed); ok {
		return embedded, true
	}
	return rawVerdictPayload{}, false
}

func tryUnmarshalVerdict(candidate string) (rawVerdictPayload, bool) {
	var p rawVerdictPayload
	if err := json.Unmarshal([]byte(candidate), &p); err != nil {
		return rawVerdictPayload{}, false
	}
	v := strings.ToLower(strings.TrimSpace(p.Verdict))
	if v == "" {
		return rawVerdictPayload{}, false
	}
	if v == "approve" || v == "revise" || v == "pass" || v == "fail" || v == "reject" || v == "request_changes" {
		return p, true
	}
	if strings.TrimSpace(p.Summary) != "" || len(p.Findings) > 0 || len(p.Issues) > 0 {
		return p, true
	}
	return rawVerdictPayload{}, false
}

func extractFencedJSONBlock(s string) (string, bool) {
	const fence = "```"
	idx := strings.Index(s, fence)
	for idx >= 0 {
		rest := s[idx+len(fence):]
		nl := strings.IndexByte(rest, '\n')
		if nl < 0 {
			return "", false
		}
		body := rest[nl+1:]
		end := strings.Index(body, fence)
		if end < 0 {
			return "", false
		}
		cand := strings.TrimSpace(body[:end])
		if strings.HasPrefix(cand, "{") {
			return cand, true
		}
		next := idx + len(fence) + nl + 1 + end + len(fence)
		if next >= len(s) {
			break
		}
		offset := strings.Index(s[next:], fence)
		if offset < 0 {
			break
		}
		idx = next + offset
	}
	return "", false
}

func extractEmbeddedVerdict(s string) (rawVerdictPayload, bool) {
	for end := len(s) - 1; end >= 0; end-- {
		if s[end] != '}' {
			continue
		}
		for start := end - 1; start >= 0; start-- {
			if s[start] != '{' {
				continue
			}
			cand := strings.TrimSpace(s[start : end+1])
			if p, ok := tryUnmarshalVerdict(cand); ok {
				return p, true
			}
		}
	}
	return rawVerdictPayload{}, false
}

func looksLikeJSONFragment(s string) bool {
	trimmed := strings.TrimSpace(s)
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "```json")
}

func normalizePrefix(p string) string {
	norm := normalizeRepoPath(p)
	return strings.TrimSuffix(norm, "/")
}

func conciseLine(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if collapsed == "" || maxRunes <= 0 {
		return collapsed
	}
	if utf8.RuneCountInString(collapsed) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 3 {
		return string([]rune(collapsed)[:maxRunes])
	}
	return string([]rune(collapsed)[:maxRunes-3]) + "..."
}
