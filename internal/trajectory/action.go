package trajectory

import (
	"cmp"
	"path"
	"slices"
	"strings"
)

// ActiveAction kind constants identify the current in-flight operation inside a sandbox or workflow.
const (
	ActionKindLLMThinking  = "llm_thinking"
	ActionKindToolCommand  = "tool_command"
	ActionKindToolEdit     = "tool_edit"
	ActionKindToolRead     = "tool_read"
	ActionKindTool         = "tool"
	ActionKindStageCommand = "stage_command"
	ActionKindCIWait       = "ci_wait"
)

const maxActionSnippetRunes = 28

// ActiveAction describes the currently executing operation observed in an
// incremental agy or opencode stream, or inferred for a direct sandbox stage.
type ActiveAction struct {
	Kind    string `json:"kind"`
	Label   string `json:"label"`
	Tool    string `json:"tool,omitempty"`
	Command string `json:"command,omitempty"`
	Path    string `json:"path,omitempty"`
}

func llmThinkingAction() *ActiveAction {
	return &ActiveAction{
		Kind:  ActionKindLLMThinking,
		Label: "LLM thinking",
	}
}

// DescribeStageAction returns a concise, redacted ActiveAction for a sandbox step
// before or outside structured agy/opencode stream events (for example direct demo
// or local CI shell runs, or initial LLM startup before the first JSON line).
func DescribeStageAction(stage, command, model string) ActiveAction {
	lowerStage := strings.ToLower(strings.TrimSpace(stage))
	switch {
	case lowerStage == "demo-run" || strings.Contains(lowerStage, "demo-run"):
		return ActiveAction{Kind: ActionKindStageCommand, Label: "Running demo"}
	case lowerStage == "verify-ci" || lowerStage == "ci" || lowerStage == "local-ci":
		return ActiveAction{Kind: ActionKindStageCommand, Label: "Running local CI"}
	case lowerStage == "demo-verify":
		return ActiveAction{Kind: ActionKindLLMThinking, Label: "Verifying demo"}
	case lowerStage == "setup-workspace" || lowerStage == "design-sync-base":
		return ActiveAction{Kind: ActionKindStageCommand, Label: "Syncing workspace"}
	case strings.HasPrefix(lowerStage, "push"):
		return ActiveAction{Kind: ActionKindStageCommand, Label: "Pushing branch"}
	case lowerStage == "archive-change":
		return ActiveAction{Kind: ActionKindStageCommand, Label: "Archiving change"}
	case strings.TrimSpace(model) != "":
		return ActiveAction{Kind: ActionKindLLMThinking, Label: "LLM thinking"}
	}

	sanitizedCmd := conciseLine(Sanitize(command), maxCommandRunes)
	if sanitizedCmd != "" {
		return ActiveAction{
			Kind:    ActionKindStageCommand,
			Label:   DescribeShellCommand(sanitizedCmd),
			Command: sanitizedCmd,
		}
	}
	return ActiveAction{Kind: ActionKindStageCommand, Label: "Running sandbox"}
}

// DescribeShellCommand classifies a shell command into a concise, secret-scrubbed
// present-tense label suitable for Factory Cockpit display.
func DescribeShellCommand(rawCommand string) string {
	sanitized := Sanitize(rawCommand)
	clean := conciseLine(sanitized, maxCommandRunes)
	if clean == "" {
		return "Running command"
	}
	lower := strings.ToLower(clean)

	if label := matchKnownShellCommand(lower); label != "" {
		return label
	}

	snippet := conciseShellSnippet(sanitized)
	if snippet == "" {
		return "Running command"
	}
	return "Running " + snippet
}

type shellCommandMatcher struct {
	label    string
	anyOf    []string
	allOf    []string
	prefixes []string
}

var knownShellCommandMatchers = []shellCommandMatcher{
	{label: "Running demo", anyOf: []string{".hatchery/demo/run.sh", "demo/run.sh"}},
	{label: "Testing Xcode", allOf: []string{"xcodebuild", "test"}},
	{label: "Building Xcode", anyOf: []string{"xcodebuild"}},
	{label: "Running Simulator", anyOf: []string{"xcrun simctl", "simctl "}},
	{label: "Running make check", anyOf: []string{"make check"}},
	{label: "Running make test", anyOf: []string{"make test"}},
	{label: "Running make build", anyOf: []string{"make build"}},
	{label: "Running linter", anyOf: []string{"golangci-lint"}},
	{label: "Running go test", anyOf: []string{"go test"}},
	{label: "Running go build", anyOf: []string{"go build"}},
	{label: "Running swift test", anyOf: []string{"swift test"}},
	{label: "Building Swift", anyOf: []string{"swift build"}},
	{label: "Validating OpenSpec", anyOf: []string{"openspec validate"}},
	{label: "Running OpenSpec", anyOf: []string{"openspec "}},
	{label: "Running pytest", anyOf: []string{"pytest"}},
	{label: "Running tests", anyOf: []string{"npm test", "pnpm test", "yarn test"}},
	{label: "Running git", prefixes: []string{"git "}, anyOf: []string{"&& git "}},
}

func matchKnownShellCommand(lower string) string {
	for _, m := range knownShellCommandMatchers {
		if m.matches(lower) {
			return m.label
		}
	}
	return ""
}

func (m shellCommandMatcher) matches(lower string) bool {
	if len(m.allOf) > 0 {
		for _, sub := range m.allOf {
			if !strings.Contains(lower, sub) {
				return false
			}
		}
		return true
	}
	for _, pre := range m.prefixes {
		if strings.HasPrefix(lower, pre) {
			return true
		}
	}
	for _, sub := range m.anyOf {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

func conciseShellSnippet(sanitized string) string {
	segment := firstMeaningfulShellSegment(sanitized)
	if segment == "" {
		return ""
	}
	fields := strings.Fields(segment)
	// Skip leading env assignments like FOO=bar.
	for len(fields) > 0 && isEnvAssignmentToken(fields[0]) {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return ""
	}
	cmd := path.Base(fields[0])
	if cmd == "." || cmd == "/" || cmd == "" {
		cmd = fields[0]
	}
	if len(fields) >= 2 && !strings.HasPrefix(fields[1], "-") && !strings.Contains(fields[1], "=") {
		arg := path.Base(fields[1])
		if arg != "." && arg != "/" && arg != "" {
			return conciseLine(cmd+" "+arg, maxActionSnippetRunes)
		}
	}
	return conciseLine(cmd, maxActionSnippetRunes)
}

func firstMeaningfulShellSegment(raw string) string {
	var fallback string
	for line := range strings.SplitSeq(raw, "\n") {
		trimmedLine := strings.TrimSpace(line)
		if trimmedLine == "" || strings.HasPrefix(trimmedLine, "#") {
			continue
		}
		for _, part := range splitShellClauses(trimmedLine) {
			if part == "" {
				continue
			}
			if fallback == "" {
				fallback = part
			}
			if !isShellPreludeClause(part) {
				return part
			}
		}
	}
	return fallback
}

func splitShellClauses(line string) []string {
	repl := strings.NewReplacer("&&", "\n", "||", "\n", ";", "\n", "|", "\n")
	var out []string
	for p := range strings.SplitSeq(repl.Replace(line), "\n") {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func isShellPreludeClause(clause string) bool {
	fields := strings.Fields(clause)
	if len(fields) == 0 {
		return true
	}
	switch fields[0] {
	case "set", "export", "cd", "umask", "shopt":
		return true
	default:
		return false
	}
}

func isEnvAssignmentToken(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for _, r := range tok[:eq] {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func (a *StreamAccumulator) describeActiveTool(toolName string, params map[string]any) ActiveAction {
	cleanTool := Sanitize(strings.TrimSpace(toolName))
	lower := strings.ToLower(cleanTool)

	switch {
	case isShellCommandTool(lower):
		cmd := conciseLine(Sanitize(extractCommandString(params)), maxCommandRunes)
		return ActiveAction{
			Kind:    ActionKindToolCommand,
			Label:   DescribeShellCommand(cmd),
			Tool:    cleanTool,
			Command: cmd,
		}
	case isEditTool(lower):
		relPath := a.stripWorkspacePrefix(extractPrimaryPath(params))
		base := shortActionPath(relPath)
		label := "Editing files"
		if base != "" {
			label = "Editing " + base
		}
		return ActiveAction{
			Kind:  ActionKindToolEdit,
			Label: label,
			Tool:  cleanTool,
			Path:  relPath,
		}
	case isReadSearchTool(lower):
		if strings.Contains(lower, "grep") || strings.Contains(lower, "search") || strings.Contains(lower, "find") || strings.Contains(lower, "glob") {
			return ActiveAction{
				Kind:  ActionKindToolRead,
				Label: "Searching codebase",
				Tool:  cleanTool,
			}
		}
		targets := extractReadStreamTargets(lower, params)
		var relPath string
		if len(targets) > 0 {
			relPath = a.stripWorkspacePrefix(targets[0])
		}
		base := shortActionPath(relPath)
		label := "Reading files"
		if base != "" {
			label = "Reading " + base
		}
		return ActiveAction{
			Kind:  ActionKindToolRead,
			Label: label,
			Tool:  cleanTool,
			Path:  relPath,
		}
	case lower == "invoke_subagent" || lower == "task":
		return ActiveAction{
			Kind:  ActionKindTool,
			Label: "Running subagent",
			Tool:  cleanTool,
		}
	default:
		label := "Running tool"
		if cleanTool != "" {
			label = conciseLine("Running "+cleanTool, maxActionSnippetRunes+8)
		}
		return ActiveAction{
			Kind:  ActionKindTool,
			Label: label,
			Tool:  cleanTool,
		}
	}
}

func shortActionPath(relPath string) string {
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" {
		return ""
	}
	base := path.Base(trimmed)
	if base == "." || base == "/" || base == "" {
		return conciseLine(trimmed, maxActionSnippetRunes)
	}
	return conciseLine(base, maxActionSnippetRunes)
}

func isMetadataOnlyTool(toolName string) bool {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	return lower == "update_focus" || lower == "update_steps"
}

func (a *StreamAccumulator) recordActiveAgyStep(step Step, toolName string) {
	if isToolStep(step) {
		if isMetadataOnlyTool(toolName) {
			return
		}
		a.trackActiveAgyTool(step.Index, a.describeActiveTool(toolName, toolParams(step.Tool)))
		return
	}
	if step.Type == "agent_response" && len(a.activeAgyTools) == 0 {
		a.currentAction = llmThinkingAction()
	}
}

func (a *StreamAccumulator) trackActiveAgyTool(stepIndex int, action ActiveAction) {
	if a.activeAgyTools == nil {
		a.activeAgyTools = make(map[int]ActiveAction)
	}
	if _, exists := a.activeAgyTools[stepIndex]; !exists {
		a.activeAgyOrder = append(a.activeAgyOrder, stepIndex)
	}
	a.activeAgyTools[stepIndex] = action
	cp := action
	a.currentAction = &cp
}

func (a *StreamAccumulator) finishActiveAgyTool(stepIndex int) {
	if _, exists := a.activeAgyTools[stepIndex]; !exists {
		return
	}
	delete(a.activeAgyTools, stepIndex)
	a.activeAgyOrder = slices.DeleteFunc(a.activeAgyOrder, func(idx int) bool { return idx == stepIndex })
	if len(a.activeAgyOrder) > 0 {
		lastIdx := a.activeAgyOrder[len(a.activeAgyOrder)-1]
		if act, ok := a.activeAgyTools[lastIdx]; ok {
			cp := act
			a.currentAction = &cp
			return
		}
	}
	a.currentAction = llmThinkingAction()
}

func (a *StreamAccumulator) trackActiveOCTool(callID string, action ActiveAction) {
	key := cmp.Or(strings.TrimSpace(callID), action.Tool, "tool")
	if a.activeOCTools == nil {
		a.activeOCTools = make(map[string]ActiveAction)
	}
	if _, exists := a.activeOCTools[key]; !exists {
		a.activeOCOrder = append(a.activeOCOrder, key)
	}
	a.activeOCTools[key] = action
	cp := action
	a.currentAction = &cp
}

func (a *StreamAccumulator) finishActiveOCTool(callID string) {
	key := strings.TrimSpace(callID)
	if key == "" {
		if len(a.activeOCOrder) == 0 {
			a.currentAction = llmThinkingAction()
			return
		}
		key = a.activeOCOrder[len(a.activeOCOrder)-1]
	}
	if _, exists := a.activeOCTools[key]; exists {
		delete(a.activeOCTools, key)
		a.activeOCOrder = slices.DeleteFunc(a.activeOCOrder, func(id string) bool { return id == key })
	}
	if len(a.activeOCOrder) > 0 {
		lastKey := a.activeOCOrder[len(a.activeOCOrder)-1]
		if act, ok := a.activeOCTools[lastKey]; ok {
			cp := act
			a.currentAction = &cp
			return
		}
	}
	a.currentAction = llmThinkingAction()
}

func (a *StreamAccumulator) clearActiveActions() {
	clear(a.activeAgyTools)
	a.activeAgyOrder = nil
	clear(a.activeOCTools)
	a.activeOCOrder = nil
	a.currentAction = nil
}
