package forge

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	// ForgejoSignatureHeader is the HMAC-SHA256 signature header sent by Forgejo webhooks.
	ForgejoSignatureHeader = "X-Forgejo-Signature"
	// GiteaSignatureHeader is the legacy Gitea signature header alias.
	GiteaSignatureHeader = "X-Gitea-Signature"
	// HubSignature256Header is the GitHub-compatible sha256= signature header.
	HubSignature256Header = "X-Hub-Signature-256"

	// ForgejoEventTypeHeader is the specific event type header sent by Forgejo webhooks.
	ForgejoEventTypeHeader = "X-Forgejo-Event-Type"
	// ForgejoEventHeader is the event header sent by Forgejo webhooks.
	ForgejoEventHeader = "X-Forgejo-Event"
	// GiteaEventHeader is the legacy Gitea event type header alias.
	GiteaEventHeader = "X-Gitea-Event"
	// GitHubEventHeader is the GitHub-compatible event type header alias.
	GitHubEventHeader = "X-GitHub-Event"

	// PREventKey is the Hatchet event key emitted when a human interacts with a PR surface.
	PREventKey = "forge:pr:event"
	// CIStatusEventKey is the Hatchet event key emitted when CI status changes for a commit.
	CIStatusEventKey = "forge:ci:status"
	// CompoundReviseWorkflowName is the Hatchet workflow that revises or auto-merges
	// open rolling [Compound] PRs in response to human PR reviews and comments.
	CompoundReviseWorkflowName = "compound-revise"
)

// CompoundRevisePayload triggers the compound-revise workflow from a Forge PR webhook.
type CompoundRevisePayload struct {
	Repo        string `json:"repo"`
	PRNumber    int    `json:"pr_number"`
	EventAction string `json:"event_action,omitempty"`
	Author      string `json:"author,omitempty"`
}

// WebhookActionKind describes what Hatchet action a classified Git-host webhook should trigger.
type WebhookActionKind string

const (
	WebhookActionIgnore   WebhookActionKind = "ignore"
	WebhookActionPREvent  WebhookActionKind = "pr_event"
	WebhookActionCIStatus WebhookActionKind = "ci_status"
)

// PRWebhookEvent is pushed to Hatchet on forge:pr:event.
type PRWebhookEvent struct {
	Repo       string `json:"repo"`
	PRNumber   int    `json:"pr_number"`
	EventType  string `json:"event_type"`
	Action     string `json:"action"`
	Author     string `json:"author,omitempty"`
	HeadBranch string `json:"head_branch,omitempty"`
	PRTitle    string `json:"pr_title,omitempty"`
}

// CIWebhookEvent is pushed to Hatchet on forge:ci:status.
type CIWebhookEvent struct {
	Repo  string `json:"repo"`
	SHA   string `json:"sha"`
	State string `json:"state"`
}

// ClassifiedWebhook is the routing result for a verified Forgejo/Git-host webhook.
type ClassifiedWebhook struct {
	Kind    WebhookActionKind
	Reason  string
	PREvent *PRWebhookEvent
	CIEvent *CIWebhookEvent
}

// VerifyWebhookSignature verifies a Forgejo/Gitea/GitHub hex-encoded HMAC-SHA256 webhook signature.
func VerifyWebhookSignature(body []byte, sigHeader string, secret []byte) bool {
	if len(secret) == 0 {
		return false
	}
	sigHex := strings.TrimSpace(sigHeader)
	sigHex = strings.TrimPrefix(sigHex, "sha256=")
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

type forgejoWebhookEnvelope struct {
	Action     string `json:"action"`
	IsPull     bool   `json:"is_pull"`
	Number     int    `json:"number"`
	SHA        string `json:"sha"`
	State      string `json:"state"`
	Repository *struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Sender *struct {
		Login string `json:"login"`
	} `json:"sender"`
	PullRequest *struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Merged bool   `json:"merged"`
		Head   *struct {
			Ref   string `json:"ref"`
			Label string `json:"label"`
		} `json:"head"`
	} `json:"pull_request"`
	Issue *struct {
		Number      int             `json:"number"`
		Title       string          `json:"title"`
		PullRequest json.RawMessage `json:"pull_request"`
	} `json:"issue"`
	Review *struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	} `json:"review"`
	Commit *struct {
		ID string `json:"id"`
	} `json:"commit"`
	WorkflowRun *struct {
		HeadSHA    string `json:"head_sha"`
		CommitSHA  string `json:"commit_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	} `json:"workflow_run"`
	WorkflowJob *struct {
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	} `json:"workflow_job"`
	Run *struct {
		CommitSHA string `json:"commit_sha"`
		HeadSHA   string `json:"head_sha"`
		Status    string `json:"status"`
	} `json:"run"`
	ActionRun *struct {
		CommitSHA string `json:"commit_sha"`
		HeadSHA   string `json:"head_sha"`
		Status    string `json:"status"`
	} `json:"action_run"`
}

// ClassifyForgejoWebhook parses and classifies a Forgejo webhook payload for a tracked repo.
// botUsername, when non-empty, filters out self-authored PR comments/reviews from the bot.
func ClassifyForgejoWebhook(eventType string, body []byte, botUsername string) (ClassifiedWebhook, error) {
	event := strings.ToLower(strings.TrimSpace(eventType))
	if event == "" {
		return ClassifiedWebhook{}, errors.New("forge: missing webhook event header")
	}

	var env forgejoWebhookEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return ClassifiedWebhook{}, fmt.Errorf("forge: decode webhook payload: %w", err)
	}

	repo := ""
	if env.Repository != nil {
		repo = strings.TrimSpace(env.Repository.FullName)
	}
	if repo == "" {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "webhook missing repository.full_name"}, nil
	}

	sender := ""
	if env.Sender != nil {
		sender = strings.TrimSpace(env.Sender.Login)
	}
	isBot := botUsername != "" && strings.EqualFold(sender, strings.TrimSpace(botUsername))

	switch event {
	case "status":
		return classifyStatusWebhook(repo, env), nil
	case "workflow_run", "workflow_job", "action_run_job", "action_run",
		"action_run_success", "action_run_recover", "action_run_failure", "action_run_cancelled":
		return classifyWorkflowWebhook(repo, env, actionRunFallbackState(event)), nil
	case "pull_request_approved", "pull_request_review_approved",
		"pull_request_rejected", "pull_request_review_rejected",
		"pull_request_comment", "pull_request_review_comment":
		return classifyPRReviewWebhook(repo, env, sender, isBot, prReviewActionForEvent(event)), nil
	case "issue_comment":
		return classifyIssueCommentWebhook(repo, env, sender, isBot), nil
	case "pull_request":
		return classifyPullRequestWebhook(repo, env, sender), nil
	default:
		return ClassifiedWebhook{
			Kind:   WebhookActionIgnore,
			Reason: fmt.Sprintf("unhandled forgejo event %q", event),
		}, nil
	}
}

func actionRunFallbackState(event string) string {
	switch event {
	case "action_run_success", "action_run_recover":
		return string(CIStateSuccess)
	case "action_run_failure", "action_run_cancelled":
		return string(CIStateFailure)
	default:
		return ""
	}
}

func prReviewActionForEvent(event string) string {
	switch event {
	case "pull_request_approved", "pull_request_review_approved":
		return "approved"
	case "pull_request_rejected", "pull_request_review_rejected":
		return "request_changes"
	default:
		return "comment"
	}
}

func classifyStatusWebhook(repo string, env forgejoWebhookEnvelope) ClassifiedWebhook {
	sha := strings.TrimSpace(env.SHA)
	if sha == "" && env.Commit != nil {
		sha = strings.TrimSpace(env.Commit.ID)
	}
	state := normalizeCIWebhookState(env.State)
	if sha == "" || state == "" {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "status webhook missing sha or state"}
	}
	return ClassifiedWebhook{
		Kind:   WebhookActionCIStatus,
		Reason: fmt.Sprintf("commit %s status %s on %s", shortSHA(sha), state, repo),
		CIEvent: &CIWebhookEvent{
			Repo:  repo,
			SHA:   sha,
			State: state,
		},
	}
}

func classifyWorkflowWebhook(repo string, env forgejoWebhookEnvelope, fallbackState string) ClassifiedWebhook {
	var sha, rawState string
	switch {
	case env.WorkflowRun != nil:
		sha = firstNonEmpty(env.WorkflowRun.HeadSHA, env.WorkflowRun.CommitSHA)
		rawState = firstNonEmpty(env.WorkflowRun.Conclusion, env.WorkflowRun.Status)
	case env.WorkflowJob != nil:
		sha = env.WorkflowJob.HeadSHA
		rawState = firstNonEmpty(env.WorkflowJob.Conclusion, env.WorkflowJob.Status)
	case env.Run != nil:
		sha = firstNonEmpty(env.Run.CommitSHA, env.Run.HeadSHA)
		rawState = env.Run.Status
	case env.ActionRun != nil:
		sha = firstNonEmpty(env.ActionRun.CommitSHA, env.ActionRun.HeadSHA)
		rawState = env.ActionRun.Status
	default:
		sha = strings.TrimSpace(env.SHA)
		rawState = env.State
	}
	if sha == "" && env.Commit != nil {
		sha = strings.TrimSpace(env.Commit.ID)
	}
	state := normalizeCIWebhookState(rawState)
	if state == "" {
		state = fallbackState
	}
	if sha == "" || state == "" {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "workflow webhook missing sha or terminal state"}
	}
	return ClassifiedWebhook{
		Kind:   WebhookActionCIStatus,
		Reason: fmt.Sprintf("workflow %s status %s on %s", shortSHA(sha), state, repo),
		CIEvent: &CIWebhookEvent{
			Repo:  repo,
			SHA:   sha,
			State: state,
		},
	}
}

func classifyPRReviewWebhook(repo string, env forgejoWebhookEnvelope, sender string, isBot bool, action string) ClassifiedWebhook {
	if isBot {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "self-authored PR review/comment"}
	}
	prNum := extractPRNumber(env)
	if prNum <= 0 {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "PR review webhook missing pull request number"}
	}
	return ClassifiedWebhook{
		Kind:   WebhookActionPREvent,
		Reason: fmt.Sprintf("PR #%d %s by %s on %s", prNum, action, sender, repo),
		PREvent: &PRWebhookEvent{
			Repo:       repo,
			PRNumber:   prNum,
			EventType:  "review",
			Action:     action,
			Author:     sender,
			HeadBranch: extractForgejoPRHead(env),
			PRTitle:    extractForgejoPRTitle(env),
		},
	}
}

func classifyIssueCommentWebhook(repo string, env forgejoWebhookEnvelope, sender string, isBot bool) ClassifiedWebhook {
	if isBot {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "self-authored PR comment"}
	}
	if env.Action != "" && !strings.EqualFold(env.Action, "created") {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: fmt.Sprintf("ignoring issue_comment action %q", env.Action)}
	}
	isPR := env.IsPull || (env.Issue != nil && len(env.Issue.PullRequest) > 0 && string(env.Issue.PullRequest) != "null")
	if !isPR {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "issue_comment is not on a pull request"}
	}
	prNum := extractPRNumber(env)
	if prNum <= 0 {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "issue_comment missing pull request number"}
	}
	return ClassifiedWebhook{
		Kind:   WebhookActionPREvent,
		Reason: fmt.Sprintf("PR #%d comment by %s on %s", prNum, sender, repo),
		PREvent: &PRWebhookEvent{
			Repo:       repo,
			PRNumber:   prNum,
			EventType:  "comment",
			Action:     "comment",
			Author:     sender,
			HeadBranch: extractForgejoPRHead(env),
			PRTitle:    extractForgejoPRTitle(env),
		},
	}
}

func classifyPullRequestWebhook(repo string, env forgejoWebhookEnvelope, sender string) ClassifiedWebhook {
	if !strings.EqualFold(env.Action, "closed") {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: fmt.Sprintf("ignoring pull_request action %q", env.Action)}
	}
	prNum := extractPRNumber(env)
	if prNum <= 0 {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "pull_request webhook missing number"}
	}
	action := "closed"
	if env.PullRequest != nil && env.PullRequest.Merged {
		action = "merged"
	}
	return ClassifiedWebhook{
		Kind:   WebhookActionPREvent,
		Reason: fmt.Sprintf("PR #%d %s by %s on %s", prNum, action, sender, repo),
		PREvent: &PRWebhookEvent{
			Repo:       repo,
			PRNumber:   prNum,
			EventType:  action,
			Action:     action,
			Author:     sender,
			HeadBranch: extractForgejoPRHead(env),
			PRTitle:    extractForgejoPRTitle(env),
		},
	}
}

func extractPRNumber(env forgejoWebhookEnvelope) int {
	if env.PullRequest != nil && env.PullRequest.Number > 0 {
		return env.PullRequest.Number
	}
	if env.Issue != nil && env.Issue.Number > 0 {
		return env.Issue.Number
	}
	return env.Number
}

func extractForgejoPRHead(env forgejoWebhookEnvelope) string {
	if env.PullRequest != nil && env.PullRequest.Head != nil {
		repoOwner := ""
		if env.Repository != nil {
			if owner, _, err := splitRepo(env.Repository.FullName); err == nil {
				repoOwner = owner
			}
		}
		return resolveForgejoHeadBranch(env.PullRequest.Head.Ref, env.PullRequest.Head.Label, repoOwner)
	}
	return ""
}

func extractForgejoPRTitle(env forgejoWebhookEnvelope) string {
	if env.PullRequest != nil && strings.TrimSpace(env.PullRequest.Title) != "" {
		return strings.TrimSpace(env.PullRequest.Title)
	}
	if env.Issue != nil && strings.TrimSpace(env.Issue.Title) != "" {
		return strings.TrimSpace(env.Issue.Title)
	}
	return ""
}

func normalizeCIWebhookState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "success", "passed", "skipped":
		return string(CIStateSuccess)
	case "failure", "failed", "timed_out", "cancelled", "canceled":
		return string(CIStateFailure)
	case "error":
		return string(CIStateError)
	case "pending", "waiting", "running", "queued", "in_progress", "blocked":
		return string(CIStatePending)
	default:
		return ""
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
