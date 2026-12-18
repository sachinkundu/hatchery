package trajectory

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// FailedCommand summarizes a failed shell/command execution step.
type FailedCommand struct {
	StepIndex int    `json:"step_index"`
	Command   string `json:"command"`
	Error     string `json:"error"`
}

// Summary aggregates behavioral telemetry extracted from a parsed trajectory.
type Summary struct {
	SkillsRead          []string        `json:"skills_read,omitempty"`
	InstructionsRead    []string        `json:"instructions_read,omitempty"`
	ToolCallCount       int             `json:"tool_call_count"`
	ToolErrorCount      int             `json:"tool_error_count"`
	CodeGraphCallCount  int             `json:"codegraph_calls,omitempty"`
	FileReadCallCount   int             `json:"file_read_calls,omitempty"`
	SearchCallCount     int             `json:"search_calls,omitempty"`
	PeakTurnInputTokens int             `json:"peak_turn_input_tokens,omitempty"`
	FailedCommands      []FailedCommand `json:"failed_commands,omitempty"`
	Subagents           []SubagentRef   `json:"subagents,omitempty"`
	Usage               TokenUsage      `json:"usage"`
	DurationSeconds     float64         `json:"duration_seconds"`
}

var (
	canonicalSkillPattern  = regexp.MustCompile(`(?:^|/)(?:skills|\.agents/skills)/([^/]+)/SKILL\.md$`)
	anySkillPattern        = regexp.MustCompile(`(?:^|/)([^/]+)/SKILL\.md$`)
	instructionPattern     = regexp.MustCompile(`(?:^|/)(AGENTS\.md|CLAUDE\.md|GEMINI\.md|architecture\.md|openspec/config\.yaml|\.agents/rules/[^\s"'` + "`" + `;|&)]+)$`)
	nonZeroExitPattern     = regexp.MustCompile(`(?i)\b(?:command exited with code|exited with status|exit status|exit code:?)\s+([1-9][0-9]*)\b`)
	shellReadVerbPattern   = regexp.MustCompile(`(?:^|[;|&\s(])(?:cat|head|tail|sed|awk|less|more|bat|nl|grep|rg)\b`)
	shellFileReadPattern   = regexp.MustCompile(`(?:^|[;|&\s(])(?:cat|head|tail|sed|awk|less|more|bat|nl)\b`)
	shellSearchVerbPattern = regexp.MustCompile(`(?:^|[;|&\s(])(?:rg|grep|egrep|fgrep|find|fd)\b`)
	shellCodeGraphPattern  = regexp.MustCompile(`(?:^|[;|&\s(])(?:[^\s;|&()]*\/)?codegraph\s+(?:explore|query|node|callers|callees|impact|implementations|affected|context|files|cycles)\b`)
	shellTokenSplit        = regexp.MustCompile(`[\s"'` + "`" + `;|&<>()]+`)
)

func buildSummary(p Parsed) Summary {
	var s Summary
	var sumDuration float64
	var sumUsage TokenUsage

	for _, step := range p.Steps {
		sumDuration += step.DurationSeconds
		if step.Usage != nil {
			sumUsage.InputTokens += step.Usage.InputTokens
			sumUsage.OutputTokens += step.Usage.OutputTokens
			sumUsage.ThinkingTokens += step.Usage.ThinkingTokens
			sumUsage.CacheReadTokens += step.Usage.CacheReadTokens
			sumUsage.TotalTokens += step.Usage.TotalTokens
			if step.Usage.InputTokens > s.PeakTurnInputTokens {
				s.PeakTurnInputTokens = step.Usage.InputTokens
			}
		}
		for _, sub := range step.Subagents {
			s.Subagents = appendUniqueSubagent(s.Subagents, sub)
		}
		if isToolStep(step) {
			inspectToolStep(&s, step)
		}
	}

	if p.Result != nil && p.Result.Usage != nil && hasAnyUsage(*p.Result.Usage) {
		s.Usage = normalizeUsage(*p.Result.Usage)
	} else {
		s.Usage = normalizeUsage(sumUsage)
	}

	if p.Result != nil && p.Result.DurationSeconds > 0 {
		s.DurationSeconds = p.Result.DurationSeconds
	} else {
		s.DurationSeconds = sumDuration
	}
	return s
}

func hasAnyUsage(u TokenUsage) bool {
	return u.InputTokens > 0 || u.OutputTokens > 0 || u.ThinkingTokens > 0 || u.CacheReadTokens > 0 || u.TotalTokens > 0
}

func isToolStep(step Step) bool {
	return step.Type == "tool" || step.Tool != nil || step.ToolName != ""
}

func inspectToolStep(s *Summary, step Step) {
	s.ToolCallCount++
	toolName := resolveToolName(step)
	var params map[string]any
	if step.Tool != nil {
		params = step.Tool.Parameters
	}
	classifyDiscoveryToolStep(s, toolName, params)

	for _, candidate := range extractReadTargets(toolName, params) {
		if skill := classifySkillPath(candidate); skill != "" {
			s.SkillsRead = appendUniqueString(s.SkillsRead, skill)
		}
		if instr := classifyInstructionPath(candidate); instr != "" {
			s.InstructionsRead = appendUniqueString(s.InstructionsRead, instr)
		}
	}

	if isSubagentTool(toolName) && len(step.Subagents) == 0 && len(params) > 0 {
		sub := extractSubagentFromParams(params)
		if sub.TypeName != "" || sub.Role != "" {
			s.Subagents = appendUniqueSubagent(s.Subagents, sub)
		}
	}

	errText, failed := detectToolStepFailure(toolName, step.Tool)
	if failed {
		s.ToolErrorCount++
		if isShellCommandTool(toolName) {
			cmdText := extractCommandString(params)
			s.FailedCommands = append(s.FailedCommands, FailedCommand{
				StepIndex: step.Index,
				Command:   TruncateBytes(cmdText, 512),
				Error:     TruncateBytes(errText, 512),
			})
		}
	}
}

func resolveToolName(step Step) string {
	if step.ToolName != "" {
		return strings.TrimSpace(step.ToolName)
	}
	if step.Tool != nil {
		return strings.TrimSpace(step.Tool.Name)
	}
	return ""
}

func extractReadTargets(toolName string, params map[string]any) []string {
	if len(params) == 0 {
		return nil
	}
	lower := strings.ToLower(toolName)
	if isFileReadTool(lower) {
		return extractPathValues(params)
	}
	if isShellCommandTool(lower) {
		cmd := extractCommandString(params)
		if !shellCommandReadsFile(cmd) {
			return nil
		}
		return shellTokenSplit.Split(cmd, -1)
	}
	return nil
}

func isFileReadTool(lowerTool string) bool {
	switch lowerTool {
	case "read", "read_file", "view_file", "sed_file", "read_resource", "view_file_outline", "view_code_item":
		return true
	default:
		return false
	}
}

func isSearchTool(lowerTool string) bool {
	switch lowerTool {
	case "grep", "grep_search", "find", "find_by_name", "glob", "list_dir", "search", "search_files", "ripgrep":
		return true
	default:
		return false
	}
}

func isCodeGraphTool(lowerTool string, params map[string]any) bool {
	if strings.Contains(lowerTool, "codegraph") {
		return true
	}
	if lowerTool == "call_mcp_tool" {
		if srv, ok := params["ServerName"].(string); ok && strings.EqualFold(strings.TrimSpace(srv), "codegraph") {
			return true
		}
		if srv, ok := params["server_name"].(string); ok && strings.EqualFold(strings.TrimSpace(srv), "codegraph") {
			return true
		}
	}
	return false
}

func classifyDiscoveryToolStep(s *Summary, toolName string, params map[string]any) {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	switch {
	case isCodeGraphTool(lower, params):
		s.CodeGraphCallCount++
	case isFileReadTool(lower):
		s.FileReadCallCount++
	case isSearchTool(lower):
		s.SearchCallCount++
	case isShellCommandTool(lower):
		cmd := extractCommandString(params)
		if cmd == "" {
			return
		}
		if shellCodeGraphPattern.MatchString(cmd) {
			s.CodeGraphCallCount++
		}
		if shellSearchVerbPattern.MatchString(cmd) {
			s.SearchCallCount++
		}
		if shellFileReadPattern.MatchString(cmd) {
			s.FileReadCallCount++
		}
	}
}

func isSubagentTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "invoke_subagent", "task", "subagent":
		return true
	default:
		return false
	}
}

func isShellCommandTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "run_command", "bash", "shell", "exec_command", "terminal":
		return true
	default:
		return false
	}
}

func shellCommandReadsFile(cmd string) bool {
	if strings.TrimSpace(cmd) == "" {
		return false
	}
	if shellReadVerbPattern.MatchString(cmd) {
		return true
	}
	return strings.Contains(cmd, "< ") || strings.Contains(cmd, "<\"") || strings.Contains(cmd, "<'")
}

func extractPathValues(params map[string]any) []string {
	var paths []string
	for k, v := range params {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "path", "absolutepath", "absolute_path", "file_path", "filepath", "filename", "targetfile", "target_file", "file", "uri":
			if str, ok := v.(string); ok && strings.TrimSpace(str) != "" {
				paths = append(paths, strings.TrimSpace(str))
			}
		case "paths", "files":
			if list, ok := v.([]any); ok {
				for _, item := range list {
					if str, ok := item.(string); ok && strings.TrimSpace(str) != "" {
						paths = append(paths, strings.TrimSpace(str))
					}
				}
			}
		}
	}
	return paths
}

func extractCommandString(params map[string]any) string {
	for _, key := range []string{"CommandLine", "command_line", "command", "cmd", "script"} {
		for k, v := range params {
			if strings.EqualFold(k, key) {
				if s, ok := v.(string); ok {
					return strings.TrimSpace(s)
				}
			}
		}
	}
	return ""
}

func extractSubagentFromParams(params map[string]any) SubagentRef {
	var ref SubagentRef
	for k, v := range params {
		str, ok := v.(string)
		if !ok {
			continue
		}
		switch strings.ToLower(strings.ReplaceAll(k, "_", "")) {
		case "typename", "agent", "subagenttype":
			ref.TypeName = strings.TrimSpace(str)
		case "role", "description":
			if ref.Role == "" {
				ref.Role = strings.TrimSpace(str)
			}
		}
	}
	return ref
}

func classifySkillPath(rawPath string) string {
	norm := normalizeRepoPath(rawPath)
	if norm == "" {
		return ""
	}
	if m := canonicalSkillPattern.FindStringSubmatch(norm); len(m) == 2 {
		return m[1]
	}
	if m := anySkillPattern.FindStringSubmatch(norm); len(m) == 2 && m[1] != "." && m[1] != ".." {
		return m[1]
	}
	if norm == "SKILL.md" {
		return "SKILL.md"
	}
	return ""
}

func classifyInstructionPath(rawPath string) string {
	norm := normalizeRepoPath(rawPath)
	if norm == "" {
		return ""
	}
	if m := instructionPattern.FindStringSubmatch(norm); len(m) == 2 {
		return m[1]
	}
	return ""
}

func normalizeRepoPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.Trim(trimmed, `"'`+"`")
	if trimmed == "" {
		return ""
	}
	trimmed = strings.ReplaceAll(trimmed, `\`, "/")
	cleaned := filepath.ToSlash(filepath.Clean(trimmed))
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func detectToolStepFailure(toolName string, info *ToolInfo) (string, bool) {
	if info == nil {
		return "", false
	}
	if info.Error != nil {
		msg := strings.TrimSpace(info.Error.Message)
		if msg == "" {
			msg = strings.TrimSpace(info.Error.Type)
		}
		if msg == "" {
			msg = "tool execution failed"
		}
		return msg, true
	}
	if isShellCommandTool(toolName) && info.Output != "" {
		if m := nonZeroExitPattern.FindStringSubmatch(info.Output); len(m) == 2 {
			firstLine, _, _ := strings.Cut(strings.TrimSpace(info.Output), "\n")
			return firstLine, true
		}
	}
	return "", false
}

func appendUniqueString(list []string, val string) []string {
	if val == "" || slices.Contains(list, val) {
		return list
	}
	return append(list, val)
}
