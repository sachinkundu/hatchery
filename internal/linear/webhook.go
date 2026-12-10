package linear

import (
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
	ActionIgnore         ActionKind = "ignore"
	ActionTriggerFlow    ActionKind = "trigger_dev_flow"
	ActionTriggerBugFlow ActionKind = "trigger_bug_flow"
	ActionHumanResponse  ActionKind = "human_response"
)

// TriggerPayload is the input sent to Hatchet when triggering dev-flow or bug-flow.
type TriggerPayload struct {
	IssueID        string            `json:"issue_id"`
	Title          string            `json:"title"`
	GitProvider    string            `json:"git_provider,omitempty"`
	GitRemote      string            `json:"git_remote,omitempty"`
	VMGitRemote    string            `json:"vm_git_remote,omitempty"`
	Repo           string            `json:"repo,omitempty"`
	BaseBranch     string            `json:"base_branch,omitempty"`
	BotUsername    string            `json:"bot_username,omitempty"`
	GitAuthorName  string            `json:"git_author_name,omitempty"`
	GitAuthorEmail string            `json:"git_author_email,omitempty"`
	WaitForHuman   bool              `json:"wait_for_human"`
	AutoMerge      *bool             `json:"auto_merge,omitempty"`
	Models         map[string]string `json:"models,omitempty"`
	CodeRunner     string            `json:"code_runner,omitempty"`
	CIMode         string            `json:"ci_mode,omitempty"`
	SetupCommand   string            `json:"setup_command,omitempty"`
	VerifyCommand  string            `json:"verify_command,omitempty"`
	DeveloperDir   string            `json:"developer_dir,omitempty"`
	Dockerfile     string            `json:"dockerfile,omitempty"`
	StagingCD      bool              `json:"staging_cd,omitempty"`
	UIDesign       UIDesignConfig    `json:"ui_design,omitzero"`
}

// HumanResponsePayload is the payload pushed to Hatchet on linear:human:response.
type HumanResponsePayload struct {
	IssueID  string `json:"issue_id"`
	Gate     string `json:"gate"`
	Action   string `json:"action"`
	Feedback string `json:"feedback,omitempty"`
}

// ClassifiedAction is the routing result for a verified Linear webhook.
type ClassifiedAction struct {
	Kind          ActionKind
	Env           string
	Reason        string
	Trigger       *TriggerPayload
	HumanResponse *HumanResponsePayload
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

// ClassifyIssueEventWithContext classifies an Issue webhook, additionally recognizing
// human board-drag transitions out of "Plan Review" (when prevStateName is resolved)
// as linear:human:response plan gate decisions.
func ClassifyIssueEventWithContext(event WebhookEvent, issue WebhookIssueData, cfg RouterConfig, prevStateName, feedback string) ClassifiedAction {
	if IsSelfAuthored(event, cfg.AppActorID) {
		return ClassifiedAction{Kind: ActionIgnore, Reason: "self-authored event"}
	}
	if !matchesScope(issue, cfg) {
		return ClassifiedAction{Kind: ActionIgnore, Reason: "outside tracked project/team scope"}
	}

	if event.Action == "update" {
		if _, stateChanged := event.UpdatedFrom["stateId"]; !stateChanged {
			return ClassifiedAction{Kind: ActionIgnore, Reason: "issue update did not change state"}
		}
	} else if event.Action != "create" {
		return ClassifiedAction{Kind: ActionIgnore, Reason: "unsupported issue action"}
	}

	stateName := ""
	if issue.State != nil {
		stateName = issue.State.Name
	}
	issueID := issue.Identifier
	if issueID == "" {
		issueID = issue.ID
	}

	projCfg, hasProjCfg, env := resolveIssueProject(issue.Project, cfg.Projects)

	if event.Action == "update" {
		if planAction, ok := classifyPlanGateTransition(prevStateName, stateName, issueID, feedback); ok {
			planAction.Env = env
			return planAction
		}
	}

	triggerStates := cfg.TriggerStates
	if hasProjCfg && len(projCfg.TriggerStates) > 0 {
		triggerStates = projCfg.TriggerStates
	}
	if !matchesTriggerState(stateName, triggerStates) {
		return ClassifiedAction{Kind: ActionIgnore, Reason: fmt.Sprintf("state %q is not a trigger state", stateName)}
	}

	trigger := buildTriggerPayload(issueID, issue.Title, cfg.DefaultRepo, projCfg, hasProjCfg)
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
	return ClassifiedAction{
		Kind:    ActionTriggerFlow,
		Env:     env,
		Reason:  fmt.Sprintf("issue %s entered trigger state %q", issueID, stateName),
		Trigger: trigger,
	}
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
