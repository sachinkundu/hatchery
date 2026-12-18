package trajectory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ATIFSchemaVersion is the Harbor Agent Trajectory Interchange Format schema identifier.
const ATIFSchemaVersion = "ATIF-v1.6"

// ATIF represents a Harbor ATIF-v1.6 trajectory document.
type ATIF struct {
	SchemaVersion string           `json:"schema_version"`
	SessionID     string           `json:"session_id"`
	Agent         ATIFAgent        `json:"agent"`
	Steps         []ATIFStep       `json:"steps"`
	FinalMetrics  ATIFFinalMetrics `json:"final_metrics"`
	Extra         *ATIFExtra       `json:"extra,omitempty"`
}

// ATIFAgent identifies the agent harness and model used for the trajectory.
type ATIFAgent struct {
	Name      string         `json:"name"`
	Version   string         `json:"version,omitempty"`
	ModelName string         `json:"model_name,omitempty"`
	Extra     map[string]any `json:"extra,omitempty"`
}

// ATIFToolCall describes a single tool invocation within an ATIF agent step.
type ATIFToolCall struct {
	ToolCallID   string         `json:"tool_call_id"`
	FunctionName string         `json:"function_name"`
	Arguments    map[string]any `json:"arguments"`
}

// ATIFObservationResult records one tool result inside an ATIF step observation.
type ATIFObservationResult struct {
	SourceCallID string `json:"source_call_id,omitempty"`
	Content      string `json:"content"`
	IsError      bool   `json:"is_error,omitempty"`
}

// ATIFObservation wraps environment results for a step's tool calls.
type ATIFObservation struct {
	Results []ATIFObservationResult `json:"results,omitempty"`
}

// ATIFStepMetrics records per-step token counts and latency.
type ATIFStepMetrics struct {
	PromptTokens     int     `json:"prompt_tokens,omitempty"`
	CompletionTokens int     `json:"completion_tokens,omitempty"`
	CachedTokens     int     `json:"cached_tokens,omitempty"`
	ThinkingTokens   int     `json:"thinking_tokens,omitempty"`
	DurationSeconds  float64 `json:"duration_seconds,omitempty"`
}

// ATIFStep is a single 1-indexed interaction step in an ATIF-v1.6 trajectory.
type ATIFStep struct {
	StepID      int              `json:"step_id"`
	Timestamp   string           `json:"timestamp,omitempty"`
	Source      string           `json:"source"`
	ModelName   string           `json:"model_name,omitempty"`
	Message     string           `json:"message"`
	ToolCalls   []ATIFToolCall   `json:"tool_calls,omitempty"`
	Observation *ATIFObservation `json:"observation,omitempty"`
	Metrics     *ATIFStepMetrics `json:"metrics,omitempty"`
	Extra       map[string]any   `json:"extra,omitempty"`
}

// ATIFFinalMetrics summarizes token consumption and step count for the session.
type ATIFFinalMetrics struct {
	TotalPromptTokens     int `json:"total_prompt_tokens"`
	TotalCompletionTokens int `json:"total_completion_tokens"`
	TotalCachedTokens     int `json:"total_cached_tokens"`
	TotalSteps            int `json:"total_steps"`
}

// HatcheryMeta stores Hatchery workflow metadata under ATIF extra.hatchery.
type HatcheryMeta struct {
	JobID               string   `json:"job_id,omitempty"`
	WorkflowRunID       string   `json:"workflow_run_id,omitempty"`
	IssueID             string   `json:"issue_id,omitempty"`
	Repo                string   `json:"repo,omitempty"`
	Stage               string   `json:"stage,omitempty"`
	Cycle               int      `json:"cycle,omitempty"`
	PromptName          string   `json:"prompt_name,omitempty"`
	PromptSHA256        string   `json:"prompt_sha256,omitempty"`
	Status              string   `json:"status,omitempty"`
	FinishedReason      string   `json:"finished_reason,omitempty"`
	DurationSeconds     float64  `json:"duration_seconds,omitempty"`
	SkillsRead          []string `json:"skills_read,omitempty"`
	InstructionsRead    []string `json:"instructions_read,omitempty"`
	ToolCallCount       int      `json:"tool_call_count"`
	ToolErrorCount      int      `json:"tool_error_count"`
	CodeGraphCallCount  int      `json:"codegraph_calls,omitempty"`
	FileReadCallCount   int      `json:"file_read_calls,omitempty"`
	SearchCallCount     int      `json:"search_calls,omitempty"`
	PeakTurnInputTokens int      `json:"peak_turn_input_tokens,omitempty"`
	CodeGraphEnabled    bool     `json:"codegraph_enabled,omitempty"`
	CodeGraphIndexOK    bool     `json:"codegraph_index_ok,omitempty"`
	CodeGraphIndexMS    int64    `json:"codegraph_index_ms,omitempty"`
}

// ATIFExtra holds custom extensions attached to the root ATIF object.
type ATIFExtra struct {
	Hatchery HatcheryMeta `json:"hatchery"`
}

// BuildOptions configures ATIF document construction from a Parsed trajectory.
type BuildOptions struct {
	Model            string
	Prompt           string
	StartTime        time.Time
	JobID            string
	WorkflowRunID    string
	IssueID          string
	Repo             string
	Stage            string
	Cycle            int
	PromptName       string
	PromptSHA256     string
	CodeGraphEnabled bool
	CodeGraphIndexOK bool
	CodeGraphIndexMS int64
}

// BuildATIF converts a sanitized Parsed trajectory into a canonical ATIF-v1.6 document.
func BuildATIF(p Parsed, opts BuildOptions) ATIF {
	modelName := strings.TrimSpace(opts.Model)
	if modelName == "" && p.Init != nil {
		modelName = strings.TrimSpace(p.Init.Model)
	}
	modelName = Sanitize(modelName)

	sessionID := p.ConversationID
	if sessionID == "" {
		sessionID = Sanitize(strings.TrimSpace(opts.JobID))
	}

	startTime := opts.StartTime.UTC()
	if startTime.IsZero() {
		startTime = time.Now().UTC()
	}

	steps := convertATIFSteps(p, Sanitize(opts.Prompt), modelName, startTime)

	status := ""
	finishedReason := ""
	if p.Result != nil {
		status = p.Result.Status
		finishedReason = p.Result.FinishedReason
	}

	agentName := Sanitize(strings.TrimSpace(p.AgentName))
	if agentName == "" {
		agentName = "agy"
	}

	doc := ATIF{
		SchemaVersion: ATIFSchemaVersion,
		SessionID:     sessionID,
		Agent: ATIFAgent{
			Name:      agentName,
			ModelName: modelName,
		},
		Steps: steps,
		FinalMetrics: ATIFFinalMetrics{
			TotalPromptTokens:     p.Summary.Usage.InputTokens,
			TotalCompletionTokens: p.Summary.Usage.OutputTokens,
			TotalCachedTokens:     p.Summary.Usage.CacheReadTokens,
			TotalSteps:            len(steps),
		},
		Extra: &ATIFExtra{
			Hatchery: HatcheryMeta{
				JobID:               Sanitize(opts.JobID),
				WorkflowRunID:       Sanitize(opts.WorkflowRunID),
				IssueID:             Sanitize(opts.IssueID),
				Repo:                Sanitize(opts.Repo),
				Stage:               Sanitize(opts.Stage),
				Cycle:               opts.Cycle,
				PromptName:          Sanitize(opts.PromptName),
				PromptSHA256:        Sanitize(opts.PromptSHA256),
				Status:              status,
				FinishedReason:      finishedReason,
				DurationSeconds:     p.Summary.DurationSeconds,
				SkillsRead:          p.Summary.SkillsRead,
				InstructionsRead:    p.Summary.InstructionsRead,
				ToolCallCount:       p.Summary.ToolCallCount,
				ToolErrorCount:      p.Summary.ToolErrorCount,
				CodeGraphCallCount:  p.Summary.CodeGraphCallCount,
				FileReadCallCount:   p.Summary.FileReadCallCount,
				SearchCallCount:     p.Summary.SearchCallCount,
				PeakTurnInputTokens: p.Summary.PeakTurnInputTokens,
				CodeGraphEnabled:    opts.CodeGraphEnabled,
				CodeGraphIndexOK:    opts.CodeGraphIndexOK,
				CodeGraphIndexMS:    opts.CodeGraphIndexMS,
			},
		},
	}
	return enforceATIFSizeLimit(doc, MaxATIFBytes)
}

func convertATIFSteps(p Parsed, sanitizedPrompt, modelName string, startTime time.Time) []ATIFStep {
	cursor := startTime
	steps := make([]ATIFStep, 0, max(1, len(p.Steps)))
	lastAgentStepIdx := -1

	if len(p.Steps) == 0 && sanitizedPrompt != "" {
		steps = append(steps, ATIFStep{
			StepID:    1,
			Timestamp: cursor.Format(time.RFC3339Nano),
			Source:    "user",
			Message:   sanitizedPrompt,
		})
	}

	for _, s := range p.Steps {
		stepTS := cursor.Format(time.RFC3339Nano)
		if s.DurationSeconds > 0 {
			cursor = cursor.Add(time.Duration(s.DurationSeconds * float64(time.Second)))
		}
		atifStep := mapSingleATIFStep(len(steps)+1, stepTS, s, sanitizedPrompt, modelName)
		if atifStep.Source == "agent" && len(atifStep.ToolCalls) == 0 {
			lastAgentStepIdx = len(steps)
		}
		steps = append(steps, atifStep)
	}

	attachFinalResponse(&steps, lastAgentStepIdx, p.Result, modelName, cursor)
	if steps == nil {
		steps = []ATIFStep{}
	}
	return steps
}

func mapSingleATIFStep(stepID int, timestamp string, s Step, sanitizedPrompt, modelName string) ATIFStep {
	out := ATIFStep{
		StepID:    stepID,
		Timestamp: timestamp,
		Source:    mapStepSource(s.Type),
		Message:   s.Text,
	}
	if out.Source == "user" && out.Message == "" {
		out.Message = sanitizedPrompt
	}
	if out.Source == "agent" && modelName != "" {
		out.ModelName = modelName
	}
	if isToolStep(s) {
		populateATIFToolCall(&out, s)
	}
	if s.Usage != nil || s.DurationSeconds > 0 {
		m := ATIFStepMetrics{DurationSeconds: s.DurationSeconds}
		if s.Usage != nil {
			m.PromptTokens = s.Usage.InputTokens
			m.CompletionTokens = s.Usage.OutputTokens
			m.CachedTokens = s.Usage.CacheReadTokens
			m.ThinkingTokens = s.Usage.ThinkingTokens
		}
		out.Metrics = &m
	}
	if s.Incomplete || len(s.Subagents) > 0 {
		out.Extra = make(map[string]any)
		if s.Incomplete {
			out.Extra["incomplete"] = true
		}
		if len(s.Subagents) > 0 {
			out.Extra["subagents"] = s.Subagents
		}
	}
	return out
}

func populateATIFToolCall(out *ATIFStep, s Step) {
	toolName := resolveToolName(s)
	if toolName == "" {
		toolName = "unknown"
	}
	callID := fmt.Sprintf("call_%d", s.Index)
	_, isErr := detectToolStepFailure(toolName, s.Tool)
	args, obsText := extractATIFToolFields(s.Tool)
	out.ToolCalls = []ATIFToolCall{{
		ToolCallID:   callID,
		FunctionName: toolName,
		Arguments:    args,
	}}
	out.Observation = &ATIFObservation{
		Results: []ATIFObservationResult{{
			SourceCallID: callID,
			Content:      obsText,
			IsError:      isErr,
		}},
	}
}

func extractATIFToolFields(info *ToolInfo) (map[string]any, string) {
	args := map[string]any{}
	if info == nil {
		return args, ""
	}
	if len(info.Parameters) > 0 {
		args = info.Parameters
	}
	obsText := info.Output
	if info.Error == nil || info.Error.Message == "" {
		return args, obsText
	}
	if obsText == "" {
		return args, info.Error.Message
	}
	return args, obsText + "\n" + info.Error.Message
}

func attachFinalResponse(steps *[]ATIFStep, lastAgentIdx int, res *ResultEnvelope, modelName string, cursor time.Time) {
	if res == nil {
		return
	}
	finalText := strings.TrimSpace(res.Response)
	if finalText == "" && len(res.StructuredOutput) > 0 && string(res.StructuredOutput) != "null" {
		finalText = string(res.StructuredOutput)
	}
	if finalText == "" {
		return
	}
	if lastAgentIdx >= 0 && (*steps)[lastAgentIdx].Message == "" {
		(*steps)[lastAgentIdx].Message = finalText
		return
	}
	if lastAgentIdx >= 0 && strings.TrimSpace((*steps)[lastAgentIdx].Message) == finalText {
		return
	}
	*steps = append(*steps, ATIFStep{
		StepID:    len(*steps) + 1,
		Timestamp: cursor.Format(time.RFC3339Nano),
		Source:    "agent",
		ModelName: modelName,
		Message:   finalText,
	})
}

func mapStepSource(stepType string) string {
	switch stepType {
	case "user_input":
		return "user"
	case "system_message", "checkpoint":
		return "system"
	default:
		return "agent"
	}
}

func enforceATIFSizeLimit(doc ATIF, maxBytes int) ATIF {
	if maxBytes <= 0 {
		return doc
	}
	for _, capBytes := range []int{65536, 16384, 4096, 1024, 256} {
		raw, err := json.Marshal(doc)
		if err != nil || len(raw) <= maxBytes {
			return doc
		}
		for i := range doc.Steps {
			doc.Steps[i].Message = TruncateBytes(doc.Steps[i].Message, capBytes)
			if doc.Steps[i].Observation != nil {
				for j := range doc.Steps[i].Observation.Results {
					doc.Steps[i].Observation.Results[j].Content = TruncateBytes(
						doc.Steps[i].Observation.Results[j].Content,
						capBytes,
					)
				}
			}
		}
	}
	return doc
}

// MarshalATIF serializes an ATIF document as formatted, size-bounded JSON.
func MarshalATIF(doc ATIF) ([]byte, error) {
	doc = enforceATIFSizeLimit(doc, MaxATIFBytes)
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(data) > MaxATIFBytes {
		return json.Marshal(enforceATIFSizeLimit(doc, MaxATIFBytes/2))
	}
	return data, nil
}

// WriteATIFFile atomically writes doc to "<dir>/<jobID>.atif.json" with 0600 permissions.
func WriteATIFFile(dir, jobID string, doc ATIF) (string, error) {
	cleanDir := strings.TrimSpace(dir)
	if cleanDir == "" {
		return "", errors.New("trajectory directory is empty")
	}
	cleanID := strings.TrimSpace(jobID)
	if cleanID == "" || cleanID == "." || cleanID == ".." || filepath.Base(cleanID) != cleanID || strings.ContainsAny(cleanID, `/\`) {
		return "", fmt.Errorf("invalid trajectory job ID %q", jobID)
	}
	if err := os.MkdirAll(cleanDir, 0700); err != nil {
		return "", fmt.Errorf("create trajectory directory %q: %w", cleanDir, err)
	}
	payload, err := MarshalATIF(doc)
	if err != nil {
		return "", fmt.Errorf("marshal ATIF trajectory: %w", err)
	}
	tmp, err := os.CreateTemp(cleanDir, ".atif-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp ATIF file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod temp ATIF file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temp ATIF file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp ATIF file: %w", err)
	}
	target := filepath.Join(cleanDir, cleanID+".atif.json")
	if err := os.Rename(tmpPath, target); err != nil {
		return "", fmt.Errorf("commit ATIF file %q: %w", target, err)
	}
	cleanup = false
	return target, nil
}
