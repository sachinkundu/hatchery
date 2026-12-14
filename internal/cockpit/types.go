package cockpit

import "time"

// FloorResponse is the JSON payload returned by GET /api/v1/floor.
type FloorResponse struct {
	Env           string           `json:"env"`
	HasStaging    bool             `json:"has_staging"`
	UpdatedAt     time.Time        `json:"updated_at"`
	Slots         SlotOccupancy    `json:"slots"`
	Promotion     *PromotionStatus `json:"promotion,omitempty"`
	Projects      []ProjectItem    `json:"projects"`
	TotalProjects int              `json:"total_projects"`
	NeedsYou      []FloorCard      `json:"needs_you"`
	Failed        []FloorRow       `json:"failed"`
	ActiveQueued  []FloorRow       `json:"active_and_queued"`
	InTesting     []FloorRow       `json:"in_testing"`
	RecentlyMoved []FloorRow       `json:"recently_moved"`
}

// PromotionStatus reports live Staging -> Production promotion readiness, drain state,
// and admin action eligibility on the Factory Floor.
type PromotionStatus struct {
	StagingVersion    string     `json:"staging_version,omitempty"`
	ProdVersion       string     `json:"prod_version,omitempty"`
	StagingShortSHA   string     `json:"staging_short_sha,omitempty"`
	ProdShortSHA      string     `json:"prod_short_sha,omitempty"`
	StagingAhead      bool       `json:"staging_ahead"`
	State             string     `json:"state"`
	Reason            string     `json:"reason,omitempty"`
	DrainArmedAt      *time.Time `json:"drain_armed_at,omitempty"`
	HeldTriggersCount int        `json:"held_triggers_count"`
	LastError         string     `json:"last_error,omitempty"`
	CanManage         bool       `json:"can_manage"`
}

// SlotOccupancy reports live execution pool occupancy across Linux and macOS workers.
type SlotOccupancy struct {
	LinuxVM  SlotState `json:"linux_vm"`
	MacOSIOS SlotState `json:"macos_ios"`
}

// ActiveSlotRun describes one actively executing run occupying a worker pool slot.
type ActiveSlotRun struct {
	SlotIndex int    `json:"slot_index"`
	IssueID   string `json:"issue_id,omitempty"`
	RunID     string `json:"run_id,omitempty"`
}

// SlotState describes worker pool capacity, active occupancy, and FIFO queue depth.
// Single-active fields (ActiveIssueID, ActiveRunID) remain populated from the primary
// (earliest-started) active run for backward compatibility with existing UI consumers.
type SlotState struct {
	Slot          string          `json:"slot"`
	Busy          bool            `json:"busy"`
	Capacity      int             `json:"capacity"`
	ActiveCount   int             `json:"active_count"`
	ActiveIssueID string          `json:"active_issue_id,omitempty"`
	ActiveRunID   string          `json:"active_run_id,omitempty"`
	ActiveIssues  []string        `json:"active_issues,omitempty"`
	ActiveRunIDs  []string        `json:"active_run_ids,omitempty"`
	ActiveSlots   []ActiveSlotRun `json:"active_slots,omitempty"`
	QueueDepth    int             `json:"queue_depth"`
}

// ProjectItem describes a configured project in the 100+ project filter combobox.
type ProjectItem struct {
	Name        string `json:"name"`
	Repo        string `json:"repo"`
	Env         string `json:"env"`
	CodeRunner  string `json:"code_runner"`
	ActiveCount int    `json:"active_count"`
}

// FloorCard represents an actionable human gate or escalation pinned in the Needs You section.
type FloorCard struct {
	RunID    string `json:"run_id"`
	IssueID  string `json:"issue_id"`
	Repo     string `json:"repo"`
	Workflow string `json:"workflow"`
	Title    string `json:"title"`
	Badge    string `json:"badge"`
	Subtitle string `json:"subtitle"`
	CTALabel string `json:"cta_label"`
	CTAURL   string `json:"cta_url,omitempty"`
	CTAKind  string `json:"cta_kind"`
}

// FloorRow represents a workflow run in Failed, Active & Queued, In Testing, or Recently Completed.
type FloorRow struct {
	RunID               string      `json:"run_id"`
	IssueID             string      `json:"issue_id"`
	Repo                string      `json:"repo"`
	Workflow            string      `json:"workflow"`
	Title               string      `json:"title"`
	RowState            string      `json:"row_state"`
	PhaseTrail          []PhasePill `json:"phase_trail"`
	CurrentStatus       string      `json:"current_status"`
	QueueBadge          string      `json:"queue_badge,omitempty"`
	Slot                string      `json:"slot,omitempty"`
	QueuePosition       int         `json:"queue_position,omitempty"`
	BlockingIssueID     string      `json:"blocking_issue_id,omitempty"`
	HeartbeatState      string      `json:"heartbeat_state"`
	HeartbeatAgeSeconds float64     `json:"heartbeat_age_seconds"`
	CurrentAction       string      `json:"current_action,omitempty"`
	CurrentActionKind   string      `json:"current_action_kind,omitempty"`
	ActionAgeSeconds    float64     `json:"action_age_seconds,omitempty"`
	ElapsedSeconds      float64     `json:"elapsed_seconds"`
	WaitSeconds         float64     `json:"wait_seconds,omitempty"`
	MovedAgoSeconds     float64     `json:"moved_ago_seconds,omitempty"`
}

// PhasePill is a compact unnumbered phase indicator displayed in a FloorRow.
type PhasePill struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Done   bool   `json:"done"`
	Active bool   `json:"active"`
}

// RunDetail is the JSON payload returned by GET /api/v1/runs/{id}.
type RunDetail struct {
	RunID               string          `json:"run_id"`
	Env                 string          `json:"env"`
	Workflow            string          `json:"workflow"`
	IssueID             string          `json:"issue_id"`
	Repo                string          `json:"repo"`
	Title               string          `json:"title"`
	RunState            string          `json:"run_state"`
	Slot                string          `json:"slot,omitempty"`
	ActivePhase         string          `json:"active_phase"`
	HeartbeatState      string          `json:"heartbeat_state"`
	HeartbeatAgeSeconds float64         `json:"heartbeat_age_seconds"`
	CurrentAction       string          `json:"current_action,omitempty"`
	CurrentActionKind   string          `json:"current_action_kind,omitempty"`
	ActionAgeSeconds    float64         `json:"action_age_seconds,omitempty"`
	ElapsedSeconds      float64         `json:"elapsed_seconds"`
	TotalCostUSD        float64         `json:"total_cost_usd"`
	TotalTokens         int             `json:"total_tokens"`
	TotalTokensLabel    string          `json:"total_tokens_label"`
	Artifacts           []ArtifactMicro `json:"artifacts"`
	Phases              []PhaseDetail   `json:"phases"`
	LiveActivity        []ActivityEntry `json:"live_activity"`
	LatestCursor        string          `json:"latest_cursor,omitempty"`
}

// ArtifactMicro is a uniform product-surface link chip (Linear or Git PR only).
type ArtifactMicro struct {
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	URL       string `json:"url,omitempty"`
	Available bool   `json:"available"`
}

// PhaseDetail represents a single clickable phase tab and its step ledger.
type PhaseDetail struct {
	Key    string           `json:"key"`
	Label  string           `json:"label"`
	Title  string           `json:"title"`
	Status string           `json:"status"`
	Steps  []LedgerStepView `json:"steps"`
}

// LedgerStepView is one completed, active, pending, or failed step inside a phase ledger.
type LedgerStepView struct {
	ID              string                 `json:"id"`
	Title           string                 `json:"title"`
	State           string                 `json:"state"`
	DurationSeconds float64                `json:"duration_seconds"`
	Subtitle        string                 `json:"subtitle,omitempty"`
	Path            string                 `json:"path,omitempty"`
	LinesAdded      int                    `json:"lines_added,omitempty"`
	LinesDeleted    int                    `json:"lines_deleted,omitempty"`
	Model           string                 `json:"model,omitempty"`
	CostUSD         float64                `json:"cost_usd,omitempty"`
	Resolution      string                 `json:"resolution,omitempty"`
	Findings        []AdversaryFindingView `json:"findings,omitempty"`
	FailureSummary  string                 `json:"failure_summary,omitempty"`
}

// AdversaryFindingView is a single structured critique inside a foldable Adversary Feedback drawer.
type AdversaryFindingView struct {
	Severity string `json:"severity,omitempty"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Message  string `json:"message"`
}

// ActivityEntry is a redacted semantic activity line rendered in LIVE ACTIVITY.
type ActivityEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Kind      string    `json:"kind"`
	Summary   string    `json:"summary"`
	Command   string    `json:"command,omitempty"`
	ExitCode  *int      `json:"exit_code,omitempty"`
}

// FloorFilter scopes Floor queries by tenant environment, project, and free-text query.
type FloorFilter struct {
	Env     string `json:"env,omitempty"`
	Project string `json:"project,omitempty"`
	Query   string `json:"query,omitempty"`
}
