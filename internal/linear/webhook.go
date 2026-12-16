package linear

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// SignatureHeader is the HTTP header carrying Linear's HMAC-SHA256 webhook signature.
	SignatureHeader = "Linear-Signature"
	// DefaultWebhookReplayWindow rejects webhook timestamps older/newer than this skew.
	DefaultWebhookReplayWindow = 5 * time.Minute
)

// WebhookActor describes who triggered a Linear webhook event.
type WebhookActor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// WebhookEvent is the top-level Linear webhook payload.
type WebhookEvent struct {
	Action           string          `json:"action"`
	Type             string          `json:"type"`
	WebhookTimestamp int64           `json:"webhookTimestamp"`
	Actor            *WebhookActor   `json:"actor,omitempty"`
	Data             json.RawMessage `json:"data"`
	UpdatedFrom      map[string]any  `json:"updatedFrom,omitempty"`
}

// WebhookIssueData captures the fields of a Linear Issue webhook payload.
type WebhookIssueData struct {
	ID         string         `json:"id"`
	Identifier string         `json:"identifier"`
	Title      string         `json:"title"`
	StateID    string         `json:"stateId"`
	State      *WorkflowState `json:"state,omitempty"`
	Team       *Team          `json:"team,omitempty"`
	Project    *Project       `json:"project,omitempty"`
	Labels     []IssueLabel   `json:"labels,omitempty"`
	LabelIDs   []string       `json:"labelIds,omitempty"`
	Parent     *RelatedIssue  `json:"parent,omitempty"`
	ChildCount int            `json:"childCount,omitempty"`
	Blocks     []RelatedIssue `json:"blocks,omitempty"`
	BlockedBy  []RelatedIssue `json:"blockedBy,omitempty"`
}

// HasEpicTitlePrefix reports whether title begins with a "[Epic]" prefix (case-insensitive, trimmed).
func HasEpicTitlePrefix(title string) bool {
	const prefix = "[epic]"
	trimmed := strings.TrimSpace(title)
	return len(trimmed) >= len(prefix) && strings.EqualFold(trimmed[:len(prefix)], prefix)
}

// IsContainer reports whether the webhook issue acts as an Epic or multi-task Feature container.
func (d WebhookIssueData) IsContainer() bool {
	return d.ChildCount > 0 || d.HasLabel("Epic") || HasEpicTitlePrefix(d.Title)
}

// IsContainer reports whether the issue acts as an Epic or multi-task Feature container.
func (i Issue) IsContainer() bool {
	return i.ChildCount > 0 || i.HasLabel("Epic") || HasEpicTitlePrefix(i.Title)
}

// HasLabel reports whether the webhook issue payload carries a label matching name (case-insensitive, trimmed).
func (d WebhookIssueData) HasLabel(name string) bool {
	want := strings.TrimSpace(name)
	if want == "" {
		return false
	}
	return slices.ContainsFunc(d.Labels, func(l IssueLabel) bool {
		return strings.EqualFold(strings.TrimSpace(l.Name), want)
	})
}

// WebhookCommentData captures the fields of a Linear Comment webhook payload.
type WebhookCommentData struct {
	ID      string            `json:"id"`
	Body    string            `json:"body"`
	IssueID string            `json:"issueId"`
	UserID  string            `json:"userId"`
	Issue   *WebhookIssueData `json:"issue,omitempty"`
}

// ActionKind identifies what the webhook bridge should do in Hatchet.
type ActionKind string

const (
	ActionIgnore               ActionKind = "ignore"
	ActionTriggerFlow          ActionKind = "trigger_dev_flow"
	ActionTriggerBugFlow       ActionKind = "trigger_bug_flow"
	ActionTriggerEpicLaunch    ActionKind = "trigger_epic_launch"
	ActionTriggerEpicReconcile ActionKind = "trigger_epic_reconcile"
	ActionHoldBlockedLeaf      ActionKind = "hold_blocked_leaf"
	ActionHumanResponse        ActionKind = "human_response"
)

// TriggerPayload is the input sent to Hatchet when triggering dev-flow or bug-flow.
type TriggerPayload struct {
	IssueID           string            `json:"issue_id"`
	Title             string            `json:"title"`
	Platform          string            `json:"platform,omitempty"`
	GitProvider       string            `json:"git_provider,omitempty"`
	GitRemote         string            `json:"git_remote,omitempty"`
	VMGitRemote       string            `json:"vm_git_remote,omitempty"`
	Repo              string            `json:"repo,omitempty"`
	BaseBranch        string            `json:"base_branch,omitempty"`
	BotUsername       string            `json:"bot_username,omitempty"`
	GitAuthorName     string            `json:"git_author_name,omitempty"`
	GitAuthorEmail    string            `json:"git_author_email,omitempty"`
	WaitForHuman      bool              `json:"wait_for_human"`
	AutoMerge         *bool             `json:"auto_merge,omitempty"`
	Models            map[string]string `json:"models,omitempty"`
	CodeRunner        string            `json:"code_runner,omitempty"`
	CIMode            string            `json:"ci_mode,omitempty"`
	SetupCommand      string            `json:"setup_command,omitempty"`
	VerifyCommand     string            `json:"verify_command,omitempty"`
	FastVerifyCommand string            `json:"fast_verify_command,omitempty"`
	DeveloperDir      string            `json:"developer_dir,omitempty"`
	Dockerfile        string            `json:"dockerfile,omitempty"`
	StagingCD         bool              `json:"staging_cd,omitempty"`
	UIDesign          UIDesignConfig    `json:"ui_design,omitzero"`
	FastTrack         bool              `json:"fast_track,omitempty"`
	FastTrackReason   string            `json:"fast_track_reason,omitempty"`
	DemoMode          string            `json:"demo_mode,omitempty"`
}

// HumanResponsePayload is the payload pushed to Hatchet on linear:human:response.
type HumanResponsePayload struct {
	IssueID  string `json:"issue_id"`
	Gate     string `json:"gate"`
	Action   string `json:"action"`
	Feedback string `json:"feedback,omitempty"`
}

// EpicReconcilePayload is the input sent to Hatchet when triggering epic-reconcile.
type EpicReconcilePayload struct {
	EpicID     string   `json:"epic_id"`
	BlockedIDs []string `json:"blocked_ids,omitempty"`
	Trigger    string   `json:"trigger,omitempty"`
	Project    string   `json:"project,omitempty"`
	Repo       string   `json:"repo,omitempty"`
}

// BlockedLeafHoldPayload identifies a ready/todo leaf issue held due to incomplete blockers.
type BlockedLeafHoldPayload struct {
	IssueID    string   `json:"issue_id"`
	BlockerIDs []string `json:"blocker_ids"`
}

// ClassifiedAction is the routing result for a verified Linear webhook.
type ClassifiedAction struct {
	Kind          ActionKind
	Env           string
	Reason        string
	Trigger       *TriggerPayload
	HumanResponse *HumanResponsePayload
	EpicReconcile *EpicReconcilePayload
	BlockedLeaf   *BlockedLeafHoldPayload
}

// RouterConfig controls which Linear events trigger dev-flow or human gate events.
type RouterConfig struct {
	AppActorID    string
	TriggerStates []string
	ProjectNames  []string
	Projects      map[string]ProjectConfig
	TeamKeys      []string
	DefaultRepo   string
}

// VerifySignature checks Linear's hex-encoded HMAC-SHA256 signature in constant time.
func VerifySignature(body []byte, signatureHeader string, secret []byte) bool {
	if len(secret) == 0 {
		return false
	}
	sigHex := strings.TrimSpace(signatureHeader)
	if sigHex == "" {
		return false
	}
	received, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	expected := mac.Sum(nil)
	return hmac.Equal(received, expected)
}

// VerifyTimestamp rejects stale or far-future webhook timestamps when webhookTimestamp is set.
func VerifyTimestamp(webhookTimestampMs int64, now time.Time, window time.Duration) error {
	if webhookTimestampMs == 0 {
		return nil
	}
	if window <= 0 {
		window = DefaultWebhookReplayWindow
	}
	eventTime := time.UnixMilli(webhookTimestampMs)
	diff := now.Sub(eventTime)
	if diff < 0 {
		diff = -diff
	}
	if diff > window {
		return fmt.Errorf("linear: webhook timestamp outside allowed %s window", window)
	}
	return nil
}

// ParseWebhook decodes a raw Linear webhook JSON body.
func ParseWebhook(body []byte) (WebhookEvent, error) {
	var event WebhookEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return WebhookEvent{}, fmt.Errorf("linear: decode webhook payload: %w", err)
	}
	if strings.TrimSpace(event.Type) == "" || strings.TrimSpace(event.Action) == "" {
		return WebhookEvent{}, errors.New("linear: webhook missing type or action")
	}
	return event, nil
}

// IsSelfAuthored reports whether the webhook was triggered by the Hatchery OAuth app itself.
func IsSelfAuthored(event WebhookEvent, appActorID string) bool {
	if event.Actor != nil {
		if strings.EqualFold(event.Actor.Type, "application") {
			return true
		}
		if appActorID != "" && event.Actor.ID == appActorID {
			return true
		}
	}
	return false
}

// ClassifyIssueEvent decides whether an Issue webhook should trigger dev-flow.
func ClassifyIssueEvent(event WebhookEvent, issue WebhookIssueData, cfg RouterConfig) ClassifiedAction {
	return ClassifyIssueEventWithContext(event, issue, cfg, "", "")
}

// ClassifyIssueEventWithContext classifies an Issue webhook, routing Epic/Feature containers,
// guarding unstarted child creations and blocked leaves, reconciling completed child/blocker
// updates, and recognizing human board-drag transitions out of "Plan Review".
func ClassifyIssueEventWithContext(event WebhookEvent, issue WebhookIssueData, cfg RouterConfig, prevStateName, feedback string) ClassifiedAction {
	if IsSelfAuthored(event, cfg.AppActorID) {
		return ClassifiedAction{Kind: ActionIgnore, Reason: "self-authored event"}
	}
	if !matchesScope(issue, cfg) {
		return ClassifiedAction{Kind: ActionIgnore, Reason: "outside tracked project/team scope"}
	}
	if ok, reason := hasEffectiveStateTransition(event, issue); !ok {
		return ClassifiedAction{Kind: ActionIgnore, Reason: reason}
	}
	if isChildCreatedUnderUnstartedParent(event, issue) {
		return ClassifiedAction{Kind: ActionIgnore, Reason: "child created under unstarted parent container"}
	}

	stateName := ""
	if issue.State != nil {
		stateName = issue.State.Name
	}
	issueID := cmp.Or(strings.TrimSpace(issue.Identifier), strings.TrimSpace(issue.ID))
	projCfg, hasProjCfg, env := resolveIssueProject(issue.Project, cfg.Projects)
	triggerStates := cfg.TriggerStates
	if hasProjCfg && len(projCfg.TriggerStates) > 0 {
		triggerStates = projCfg.TriggerStates
	}

	if issue.IsContainer() {
		return classifyContainerIssueEvent(issue, issueID, stateName, env, cfg.DefaultRepo, triggerStates, projCfg, hasProjCfg)
	}

	if event.Action == "update" {
		if planAction, ok := classifyPlanGateTransition(prevStateName, stateName, issueID, feedback); ok {
			planAction.Env = env
			return planAction
		}
		if recAction, ok := classifyCompletionReconcile(issue, issueID, stateName, env, cfg.DefaultRepo, projCfg, hasProjCfg); ok {
			return recAction
		}
	}

	if !matchesTriggerState(stateName, triggerStates) {
		return ClassifiedAction{Kind: ActionIgnore, Reason: fmt.Sprintf("state %q is not a trigger state", stateName)}
	}
	if blockers := incompleteBlockerIDs(issue.BlockedBy); len(blockers) > 0 {
		return ClassifiedAction{
			Kind:   ActionHoldBlockedLeaf,
			Env:    env,
			Reason: fmt.Sprintf("issue %s entered trigger state %q while blocked by %s", issueID, stateName, strings.Join(blockers, ", ")),
			BlockedLeaf: &BlockedLeafHoldPayload{
				IssueID:    issueID,
				BlockerIDs: blockers,
			},
		}
	}

	return classifyLeafTriggerAction(issue, issueID, stateName, env, cfg.DefaultRepo, projCfg, hasProjCfg)
}

func classifyLeafTriggerAction(
	issue WebhookIssueData,
	issueID, stateName, env, defaultRepo string,
	projCfg ProjectConfig,
	hasProjCfg bool,
) ClassifiedAction {
	trigger := buildTriggerPayload(issueID, issue.Title, defaultRepo, projCfg, hasProjCfg)
	if issue.HasLabel("bug") {
		autoMerge := true
		trigger.AutoMerge = &autoMerge
		return ClassifiedAction{
			Kind:    ActionTriggerBugFlow,
			Env:     env,
			Reason:  fmt.Sprintf("bug issue %s entered trigger state %q", issueID, stateName),
			Trigger: trigger,
		}
	}
	applyDevFlowLabelHints(issue, trigger)
	reason := fmt.Sprintf("issue %s entered trigger state %q", issueID, stateName)
	if trigger.FastTrack {
		reason = fmt.Sprintf("improvement issue %s entered trigger state %q (fast-track)", issueID, stateName)
	}
	return ClassifiedAction{
		Kind:    ActionTriggerFlow,
		Env:     env,
		Reason:  reason,
		Trigger: trigger,
	}
}

func applyDevFlowLabelHints(issue WebhookIssueData, trigger *TriggerPayload) {
	if trigger == nil {
		return
	}
	if issue.HasLabel("improvement") && !issue.HasLabel("feature") {
		trigger.FastTrack = true
		trigger.FastTrackReason = "labeled Improvement without Feature"
	}
	switch {
	case issue.HasLabel("no demo"):
		trigger.DemoMode = "none"
	case issue.HasLabel("snapshot demo"):
		trigger.DemoMode = "snapshot"
	case issue.HasLabel("visual demo") || issue.HasLabel("motion demo"):
		trigger.DemoMode = "motion"
	}
}

func hasEffectiveStateTransition(event WebhookEvent, issue WebhookIssueData) (bool, string) {
	if event.Action == "create" {
		return true, ""
	}
	if event.Action != "update" {
		return false, "unsupported issue action"
	}
	rawPrev, stateChanged := event.UpdatedFrom["stateId"]
	if !stateChanged {
		return false, "issue update did not change state"
	}
	prevID, _ := rawPrev.(string)
	prevID = strings.TrimSpace(prevID)
	currID := strings.TrimSpace(issue.StateID)
	if currID == "" && issue.State != nil {
		currID = strings.TrimSpace(issue.State.ID)
	}
	if prevID != "" && currID != "" && prevID == currID {
		return false, "issue update did not change state"
	}
	return true, ""
}

func isChildCreatedUnderUnstartedParent(event WebhookEvent, issue WebhookIssueData) bool {
	if event.Action != "create" || issue.Parent == nil {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(issue.Parent.State.Name), "In Progress")
}

func classifyContainerIssueEvent(
	issue WebhookIssueData,
	issueID, stateName, env, defaultRepo string,
	triggerStates []string,
	projCfg ProjectConfig,
	hasProjCfg bool,
) ClassifiedAction {
	if !matchesContainerTriggerState(stateName, triggerStates) {
		return ClassifiedAction{
			Kind:   ActionIgnore,
			Reason: fmt.Sprintf("container state %q is not an epic trigger state", stateName),
		}
	}
	return ClassifiedAction{
		Kind:    ActionTriggerEpicLaunch,
		Env:     env,
		Reason:  fmt.Sprintf("container %s entered epic trigger state %q", issueID, stateName),
		Trigger: buildTriggerPayload(issueID, issue.Title, defaultRepo, projCfg, hasProjCfg),
	}
}

func matchesContainerTriggerState(stateName string, triggerStates []string) bool {
	if strings.EqualFold(strings.TrimSpace(stateName), "In Progress") {
		return true
	}
	return matchesTriggerState(stateName, triggerStates)
}

func classifyCompletionReconcile(
	issue WebhookIssueData,
	issueID, stateName, env, defaultRepo string,
	projCfg ProjectConfig,
	hasProjCfg bool,
) (ClassifiedAction, bool) {
	if issue.State == nil || !isCompletedOrCanceledWorkflowState(*issue.State) {
		return ClassifiedAction{}, false
	}
	blockedIDs := collectRelatedIdentifiers(issue.Blocks)
	if issue.Parent == nil && len(blockedIDs) == 0 {
		return ClassifiedAction{}, false
	}

	epicID := ""
	if issue.Parent != nil {
		epicID = cmp.Or(strings.TrimSpace(issue.Parent.Identifier), strings.TrimSpace(issue.Parent.ID))
	}
	projectName := ""
	if issue.Project != nil {
		projectName = strings.TrimSpace(issue.Project.Name)
	}
	repo := defaultRepo
	if hasProjCfg && strings.TrimSpace(projCfg.Repo) != "" {
		repo = projCfg.Repo
	}
	return ClassifiedAction{
		Kind:   ActionTriggerEpicReconcile,
		Env:    env,
		Reason: fmt.Sprintf("issue %s entered terminal state %q requiring epic reconcile", issueID, stateName),
		EpicReconcile: &EpicReconcilePayload{
			EpicID:     epicID,
			BlockedIDs: blockedIDs,
			Trigger:    "webhook:" + issueID,
			Project:    projectName,
			Repo:       repo,
		},
	}, true
}

func isCompletedOrCanceledWorkflowState(st WorkflowState) bool {
	stType := strings.ToLower(strings.TrimSpace(st.Type))
	if stType != "" {
		return stType == "completed" || stType == "canceled"
	}
	stName := strings.ToLower(strings.TrimSpace(st.Name))
	return stName == "done" || stName == "canceled" || stName == "cancelled"
}

func incompleteBlockerIDs(blockedBy []RelatedIssue) []string {
	if len(blockedBy) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(blockedBy))
	var out []string
	for _, b := range blockedBy {
		if isCompletedOrCanceledWorkflowState(b.State) {
			continue
		}
		id := cmp.Or(strings.TrimSpace(b.Identifier), strings.TrimSpace(b.ID))
		if id == "" {
			continue
		}
		upper := strings.ToUpper(id)
		if _, dup := seen[upper]; dup {
			continue
		}
		seen[upper] = struct{}{}
		out = append(out, id)
	}
	slices.SortFunc(out, func(a, b string) int {
		return strings.Compare(strings.ToUpper(a), strings.ToUpper(b))
	})
	return out
}

func collectRelatedIdentifiers(items []RelatedIssue) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	var out []string
	for _, item := range items {
		id := cmp.Or(strings.TrimSpace(item.Identifier), strings.TrimSpace(item.ID))
		if id == "" {
			continue
		}
		upper := strings.ToUpper(id)
		if _, dup := seen[upper]; dup {
			continue
		}
		seen[upper] = struct{}{}
		out = append(out, id)
	}
	slices.SortFunc(out, func(a, b string) int {
		return strings.Compare(strings.ToUpper(a), strings.ToUpper(b))
	})
	return out
}

func resolveIssueProject(project *Project, projects map[string]ProjectConfig) (ProjectConfig, bool, string) {
	if project == nil {
		return ProjectConfig{}, false, EnvProd
	}
	projCfg, ok := lookupProjectConfig(projects, project.Name)
	if !ok {
		return ProjectConfig{}, false, EnvProd
	}
	return projCfg, true, projCfg.EffectiveEnv()
}

func buildTriggerPayload(issueID, title, defaultRepo string, projCfg ProjectConfig, hasProjCfg bool) *TriggerPayload {
	trigger := &TriggerPayload{
		IssueID:      issueID,
		Title:        title,
		Platform:     projCfg.EffectivePlatform(),
		Repo:         defaultRepo,
		WaitForHuman: true,
	}
	if hasProjCfg {
		trigger.GitProvider = projCfg.GitProvider
		trigger.GitRemote = projCfg.GitRemote
		trigger.VMGitRemote = projCfg.VMGitRemote
		trigger.Repo = projCfg.Repo
		trigger.BaseBranch = projCfg.BaseBranch
		trigger.BotUsername = projCfg.BotUsername
		trigger.GitAuthorName = projCfg.GitAuthor.Name
		trigger.GitAuthorEmail = projCfg.GitAuthor.Email
		trigger.Models = projCfg.Models
		trigger.CodeRunner = projCfg.CodeRunner
		trigger.CIMode = projCfg.CIMode
		trigger.SetupCommand = projCfg.SetupCommand
		trigger.VerifyCommand = projCfg.VerifyCommand
		trigger.FastVerifyCommand = projCfg.FastVerifyCommand
		trigger.DeveloperDir = projCfg.DeveloperDir
		trigger.Dockerfile = projCfg.Dockerfile
		trigger.StagingCD = projCfg.StagingCD
		trigger.UIDesign = projCfg.UIDesign
		trigger.UIDesign.MobbinCollections = slices.Clone(projCfg.UIDesign.MobbinCollections)
	}
	return trigger
}

func classifyPlanGateTransition(prevStateName, newStateName, issueID, feedback string) (ClassifiedAction, bool) {
	if !strings.EqualFold(strings.TrimSpace(prevStateName), "Plan Review") {
		return ClassifiedAction{}, false
	}
	var action string
	switch strings.ToLower(strings.TrimSpace(newStateName)) {
	case "planning":
		action = "revise"
	case "in progress":
		action = "approve"
	case "canceled", "cancelled":
		action = "abort"
	default:
		return ClassifiedAction{}, false
	}
	return ClassifiedAction{
		Kind:   ActionHumanResponse,
		Reason: fmt.Sprintf("human moved %s from Plan Review to %s (%s)", issueID, newStateName, action),
		HumanResponse: &HumanResponsePayload{
			IssueID:  issueID,
			Gate:     "plan",
			Action:   action,
			Feedback: strings.TrimSpace(feedback),
		},
	}, true
}

// CollectFeedbackSinceLastBotComment returns all human-authored comments posted
// after the most recent Hatchery/bot comment, ordered chronologically.
func CollectFeedbackSinceLastBotComment(comments []Comment, appActorID string) string {
	if len(comments) == 0 {
		return ""
	}
	ordered := slices.Clone(comments)
	slices.SortStableFunc(ordered, func(a, b Comment) int {
		return strings.Compare(a.CreatedAt, b.CreatedAt)
	})

	lastBotIdx := -1
	for i, c := range ordered {
		if isBotComment(c, appActorID) {
			lastBotIdx = i
		}
	}

	var parts []string
	for _, c := range ordered[lastBotIdx+1:] {
		if isBotComment(c, appActorID) {
			continue
		}
		if body := strings.TrimSpace(c.Body); body != "" {
			parts = append(parts, body)
		}
	}
	return strings.Join(parts, "\n\n")
}

func isBotComment(c Comment, appActorID string) bool {
	if c.BotActor != nil {
		return true
	}
	return appActorID != "" && c.User != nil && c.User.ID == appActorID
}

// ClassifyCommentEvent decides whether a Comment webhook should emit linear:human:response.
func ClassifyCommentEvent(event WebhookEvent, comment WebhookCommentData, issue Issue, cfg RouterConfig) ClassifiedAction {
	if event.Action != "create" {
		return ClassifiedAction{Kind: ActionIgnore, Reason: "ignoring non-create comment event"}
	}
	if IsSelfAuthored(event, cfg.AppActorID) || (cfg.AppActorID != "" && comment.UserID == cfg.AppActorID) {
		return ClassifiedAction{Kind: ActionIgnore, Reason: "self-authored comment"}
	}

	issueScope := WebhookIssueData{
		ID:         issue.ID,
		Identifier: issue.Identifier,
		Title:      issue.Title,
		State:      &issue.State,
		Team:       &issue.Team,
		Project:    issue.Project,
	}
	if !matchesScope(issueScope, cfg) {
		return ClassifiedAction{Kind: ActionIgnore, Reason: "outside tracked project/team scope"}
	}

	cmd, ok := ParseHumanCommand(comment.Body, issue.State.Name)
	if !ok {
		return ClassifiedAction{Kind: ActionIgnore, Reason: "comment does not contain a gate command"}
	}

	_, _, env := resolveIssueProject(issue.Project, cfg.Projects)

	issueID := issue.Identifier
	if issueID == "" {
		issueID = comment.IssueID
	}
	return ClassifiedAction{
		Kind:   ActionHumanResponse,
		Env:    env,
		Reason: fmt.Sprintf("human %s on %s gate for %s", cmd.Action, cmd.Gate, issueID),
		HumanResponse: &HumanResponsePayload{
			IssueID:  issueID,
			Gate:     cmd.Gate,
			Action:   cmd.Action,
			Feedback: cmd.Feedback,
		},
	}
}

// HumanCommand is a parsed human gate directive from a Linear comment.
type HumanCommand struct {
	Gate     string
	Action   string
	Feedback string
}

// ParseHumanCommand extracts a dev-flow or bug-flow gate decision from a Linear comment body.
// Supported prefixes on the first non-empty line:
//   - /approve [plan|pr|ci|auth|repro] [notes]
//   - /revise [plan|pr] <feedback>
//   - /resume [auth|ci|repro] [notes] (alias: /retry)
//   - /abort [ci|plan|pr|auth|repro] [reason]
func ParseHumanCommand(body, currentIssueState string) (HumanCommand, bool) {
	firstLine, rest := splitFirstNonEmptyLine(body)
	if firstLine == "" {
		return HumanCommand{}, false
	}

	fields := strings.Fields(firstLine)
	if len(fields) == 0 {
		return HumanCommand{}, false
	}

	action, ok := parseCommandVerb(fields[0])
	if !ok {
		return HumanCommand{}, false
	}

	idx := 1
	gate := ""
	if idx < len(fields) {
		if explicit, ok := normalizeGateName(fields[idx]); ok {
			gate = explicit
			idx++
		}
	}

	inlineFeedback := strings.Join(fields[idx:], " ")
	feedback := joinFeedback(inlineFeedback, rest)
	if gate == "" {
		gate = inferGate(currentIssueState, action, feedback)
	}
	if gate == "" {
		return HumanCommand{}, false
	}

	return HumanCommand{
		Gate:     gate,
		Action:   action,
		Feedback: feedback,
	}, true
}

func splitFirstNonEmptyLine(body string) (string, string) {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			remaining := strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
			return trimmed, remaining
		}
	}
	return "", ""
}

func parseCommandVerb(token string) (string, bool) {
	switch strings.ToLower(strings.TrimSuffix(token, ":")) {
	case "/approve", "approve", "lgtm":
		return "approve", true
	case "/revise", "revise", "/changes":
		return "revise", true
	case "/resume", "/retry", "resume", "retry":
		return "resume", true
	case "/abort", "abort", "/cancel":
		return "abort", true
	default:
		return "", false
	}
}

func normalizeGateName(token string) (string, bool) {
	switch strings.ToLower(strings.TrimSuffix(token, ":")) {
	case "plan":
		return "plan", true
	case "pr", "review":
		return "pr", true
	case "ci", "ci-escalation":
		return "ci-escalation", true
	case "auth", "oauth":
		return "auth", true
	case "repro", "reproduce":
		return "repro", true
	default:
		return "", false
	}
}

func inferGate(stateName, action, feedback string) string {
	switch strings.ToLower(strings.TrimSpace(stateName)) {
	case "plan review":
		return "plan"
	case "pr review", "human review":
		return "pr"
	case "needs human":
		lower := strings.ToLower(feedback)
		if strings.Contains(lower, "repro") {
			return "repro"
		}
		if strings.Contains(lower, "auth") || strings.Contains(lower, "oauth") || strings.Contains(lower, "token") {
			return "auth"
		}
		return "ci-escalation"
	}
	if action == "resume" {
		return "ci-escalation"
	}
	return ""
}

func joinFeedback(inline, rest string) string {
	switch {
	case inline != "" && rest != "":
		return inline + "\n" + rest
	case inline != "":
		return inline
	default:
		return rest
	}
}

func matchesTriggerState(stateName string, triggerStates []string) bool {
	if strings.TrimSpace(stateName) == "" {
		return false
	}
	if len(triggerStates) == 0 {
		triggerStates = []string{"Ready", "Todo"}
	}
	return slices.ContainsFunc(triggerStates, func(s string) bool {
		return strings.EqualFold(strings.TrimSpace(s), stateName)
	})
}

func matchesScope(issue WebhookIssueData, cfg RouterConfig) bool {
	if len(cfg.Projects) == 0 && len(cfg.ProjectNames) == 0 {
		return false
	}
	if len(cfg.TeamKeys) > 0 {
		teamKey := ""
		if issue.Team != nil {
			teamKey = issue.Team.Key
		}
		if !slices.ContainsFunc(cfg.TeamKeys, func(k string) bool {
			return strings.EqualFold(strings.TrimSpace(k), teamKey)
		}) {
			return false
		}
	}
	projName := ""
	if issue.Project != nil {
		projName = issue.Project.Name
	}
	if len(cfg.Projects) > 0 {
		_, ok := lookupProjectConfig(cfg.Projects, projName)
		return ok
	}
	return slices.ContainsFunc(cfg.ProjectNames, func(p string) bool {
		return strings.EqualFold(strings.TrimSpace(p), projName)
	})
}
