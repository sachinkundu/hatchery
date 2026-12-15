package workflowrt

import (
	"context"

	"hatchery/internal/langfuse"
)

type LangfuseFrictionMiner interface {
	MineFrictionDigests(ctx context.Context, opts langfuse.MineOptions) ([]langfuse.FrictionDigest, error)
}

type HarborEvalGateRequest struct {
	RunDate            string
	Attempt            int
	Repo               string
	BaseBranch         string
	CompoundBranch     string
	Model              string
	Tiers              []string
	Tasks              []string
	MaxTokenDeltaPct   float64
	BaselineTarB64     string
	CandidateTarB64    string
	NewCompoundTasks   []string
	DesignSystemPath   string
	EvalTasksDir       string
	EvalMode           string
	RequireTargetTasks bool
}

type HarborEvalGateResponse struct {
	Passed      bool
	GateReasons []string
	Scorecard   HarborScorecard
	ScorecardMD string
}

type HarborEvalGateRunner func(ctx context.Context, req HarborEvalGateRequest) (HarborEvalGateResponse, error)

type HarborScorecardSummary struct {
	TotalTasks          int `json:"total_tasks"`
	BaselinePassed      int `json:"baseline_passed"`
	BaselineTotal       int `json:"baseline_total"`
	BaselineExceptions  int `json:"baseline_exceptions,omitempty"`
	CandidatePassed     int `json:"candidate_passed"`
	CandidateTotal      int `json:"candidate_total"`
	CandidateExceptions int `json:"candidate_exceptions,omitempty"`
	BaselineTotalTokens int `json:"baseline_total_tokens"`
	CandidateTotalToken int `json:"candidate_total_tokens"`
}

type HarborScorecardTaskRow struct {
	TaskID                 string   `json:"task_id"`
	Tier                   string   `json:"tier"`
	Status                 string   `json:"status"`
	BaselineReward         *float64 `json:"baseline_reward"`
	CandidateReward        *float64 `json:"candidate_reward"`
	BaselinePassed         *bool    `json:"baseline_passed"`
	CandidatePassed        bool     `json:"candidate_passed"`
	BaselineTokens         *int     `json:"baseline_tokens"`
	CandidateTokens        *int     `json:"candidate_tokens"`
	TokenDeltaPct          *float64 `json:"token_delta_pct"`
	BaselineDuration       float64  `json:"baseline_duration_s,omitempty"`
	CandidateDuration      float64  `json:"candidate_duration_s,omitempty"`
	BaselineExceptionType  string   `json:"baseline_exception_type,omitempty"`
	CandidateExceptionType string   `json:"candidate_exception_type,omitempty"`
}

type HarborScorecard struct {
	Passed             bool                     `json:"passed"`
	GateReasons        []string                 `json:"gate_reasons,omitempty"`
	BaselineRef        string                   `json:"baseline_ref,omitempty"`
	CandidateRef       string                   `json:"candidate_ref,omitempty"`
	BaselineRunName    string                   `json:"baseline_run_name,omitempty"`
	CandidateRunName   string                   `json:"candidate_run_name,omitempty"`
	Regressions        []map[string]any         `json:"regressions,omitempty"`
	NewTaskFailures    []map[string]any         `json:"new_task_failures,omitempty"`
	TrialExceptions    []map[string]any         `json:"trial_exceptions,omitempty"`
	Improvements       []map[string]any         `json:"improvements,omitempty"`
	MedianTokenDelta   float64                  `json:"median_token_delta_pct"`
	MaxTokenDeltaPct   float64                  `json:"max_token_delta_pct"`
	LangfuseCompareURL string                   `json:"langfuse_compare_url,omitempty"`
	Summary            HarborScorecardSummary   `json:"summary"`
	Tasks              []HarborScorecardTaskRow `json:"tasks,omitempty"`
}
