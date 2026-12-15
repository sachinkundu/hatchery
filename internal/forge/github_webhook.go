package forge

import (
	"encoding/json"
	"fmt"
	"strings"
)

type githubWebhookEnvelope struct {
	Action     string `json:"action"`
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
			Ref string `json:"ref"`
		} `json:"head"`
	} `json:"pull_request"`
	Issue *struct {
		Number      int             `json:"number"`
		Title       string          `json:"title"`
		PullRequest json.RawMessage `json:"pull_request"`
	} `json:"issue"`
	Review *struct {
		State string `json:"state"`
	} `json:"review"`
	CheckRun *struct {
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	} `json:"check_run"`
	WorkflowRun *struct {
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	} `json:"workflow_run"`
}

// ClassifyGitHubWebhook classifies a verified GitHub webhook payload into a
// Hatchet PR event, CI status event, or ignore decision.
func ClassifyGitHubWebhook(eventType string, body []byte, botUsername string) (ClassifiedWebhook, error) {
	var env githubWebhookEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return ClassifiedWebhook{}, fmt.Errorf("forge: decode github webhook: %w", err)
	}
	repo := ""
	if env.Repository != nil {
		repo = strings.Trim(strings.TrimSpace(env.Repository.FullName), "/")
	}
	if repo == "" {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "missing repository.full_name"}, nil
	}
	sender := ""
	if env.Sender != nil {
		sender = strings.TrimSpace(env.Sender.Login)
	}
	normEvent := strings.ToLower(strings.TrimSpace(eventType))

	switch normEvent {
	case "status", "check_run", "workflow_run":
		return classifyGitHubCIWebhook(normEvent, repo, env), nil
	case "pull_request", "pull_request_review", "pull_request_review_comment", "issue_comment":
		if botUsername != "" && strings.EqualFold(sender, strings.TrimSpace(botUsername)) {
			return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: fmt.Sprintf("self-authored event by %s", sender)}, nil
		}
		return classifyGitHubPRWebhook(normEvent, repo, sender, env), nil
	default:
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: fmt.Sprintf("unhandled github event %q", eventType)}, nil
	}
}

func classifyGitHubCIWebhook(normEvent, repo string, env githubWebhookEnvelope) ClassifiedWebhook {
	switch normEvent {
	case "status":
		if strings.TrimSpace(env.SHA) == "" {
			return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "status event missing sha"}
		}
		return ClassifiedWebhook{
			Kind:   WebhookActionCIStatus,
			Reason: fmt.Sprintf("github status %s for %s", env.State, env.SHA),
			CIEvent: &CIWebhookEvent{
				Repo:  repo,
				SHA:   strings.TrimSpace(env.SHA),
				State: string(mapGitHubCommitState(env.State)),
			},
		}
	case "check_run":
		if env.CheckRun == nil || strings.TrimSpace(env.CheckRun.HeadSHA) == "" || !strings.EqualFold(env.Action, "completed") {
			return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "check_run not completed"}
		}
		return ClassifiedWebhook{
			Kind:   WebhookActionCIStatus,
			Reason: fmt.Sprintf("github check_run %s for %s", env.CheckRun.Conclusion, env.CheckRun.HeadSHA),
			CIEvent: &CIWebhookEvent{
				Repo:  repo,
				SHA:   strings.TrimSpace(env.CheckRun.HeadSHA),
				State: string(githubConclusionToCIState(env.CheckRun.Conclusion)),
			},
		}
	case "workflow_run":
		if env.WorkflowRun == nil || strings.TrimSpace(env.WorkflowRun.HeadSHA) == "" || !strings.EqualFold(env.Action, "completed") {
			return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "workflow_run not completed"}
		}
		return ClassifiedWebhook{
			Kind:   WebhookActionCIStatus,
			Reason: fmt.Sprintf("github workflow_run %s for %s", env.WorkflowRun.Conclusion, env.WorkflowRun.HeadSHA),
			CIEvent: &CIWebhookEvent{
				Repo:  repo,
				SHA:   strings.TrimSpace(env.WorkflowRun.HeadSHA),
				State: string(githubConclusionToCIState(env.WorkflowRun.Conclusion)),
			},
		}
	default:
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "unhandled CI event"}
	}
}

func githubConclusionToCIState(conclusion string) CIState {
	if isGitHubFailureConclusion(conclusion) {
		return CIStateFailure
	}
	if strings.TrimSpace(conclusion) == "" {
		return CIStatePending
	}
	return CIStateSuccess
}

func classifyGitHubPRWebhook(normEvent, repo, sender string, env githubWebhookEnvelope) ClassifiedWebhook {
	switch normEvent {
	case "pull_request":
		if env.PullRequest == nil || env.PullRequest.Number <= 0 {
			return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "pull_request missing number"}
		}
		action := strings.ToLower(strings.TrimSpace(env.Action))
		if action == "closed" && env.PullRequest.Merged {
			action = "merged"
		}
		return newGitHubPREvent(repo, env.PullRequest.Number, normEvent, action, sender, extractGitHubPRHead(env), extractGitHubPRTitle(env))
	case "pull_request_review":
		if env.PullRequest == nil || env.PullRequest.Number <= 0 || !strings.EqualFold(env.Action, "submitted") {
			return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "pull_request_review not submitted"}
		}
		return newGitHubPREvent(repo, env.PullRequest.Number, normEvent, githubReviewAction(env.Review), sender, extractGitHubPRHead(env), extractGitHubPRTitle(env))
	case "pull_request_review_comment":
		return classifyGitHubReviewComment(normEvent, repo, sender, env)
	case "issue_comment":
		return classifyGitHubIssueComment(normEvent, repo, sender, env)
	default:
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "unhandled PR event"}
	}
}

func classifyGitHubReviewComment(normEvent, repo, sender string, env githubWebhookEnvelope) ClassifiedWebhook {
	if env.PullRequest == nil || env.PullRequest.Number <= 0 || !strings.EqualFold(env.Action, "created") {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "pull_request_review_comment not created"}
	}
	return newGitHubPREvent(repo, env.PullRequest.Number, normEvent, "comment", sender, extractGitHubPRHead(env), extractGitHubPRTitle(env))
}

func classifyGitHubIssueComment(normEvent, repo, sender string, env githubWebhookEnvelope) ClassifiedWebhook {
	if env.Issue == nil || env.Issue.Number <= 0 || len(env.Issue.PullRequest) == 0 || !strings.EqualFold(env.Action, "created") {
		return ClassifiedWebhook{Kind: WebhookActionIgnore, Reason: "issue_comment not on PR"}
	}
	return newGitHubPREvent(repo, env.Issue.Number, normEvent, "comment", sender, extractGitHubPRHead(env), extractGitHubPRTitle(env))
}

func newGitHubPREvent(repo string, number int, eventType, action, author, headBranch, prTitle string) ClassifiedWebhook {
	return ClassifiedWebhook{
		Kind:   WebhookActionPREvent,
		Reason: fmt.Sprintf("github PR #%d %s (%s)", number, eventType, action),
		PREvent: &PRWebhookEvent{
			Repo:       repo,
			PRNumber:   number,
			EventType:  eventType,
			Action:     action,
			Author:     author,
			HeadBranch: headBranch,
			PRTitle:    prTitle,
		},
	}
}

func extractGitHubPRHead(env githubWebhookEnvelope) string {
	if env.PullRequest != nil && env.PullRequest.Head != nil {
		return strings.TrimSpace(env.PullRequest.Head.Ref)
	}
	return ""
}

func extractGitHubPRTitle(env githubWebhookEnvelope) string {
	if env.PullRequest != nil && strings.TrimSpace(env.PullRequest.Title) != "" {
		return strings.TrimSpace(env.PullRequest.Title)
	}
	if env.Issue != nil && strings.TrimSpace(env.Issue.Title) != "" {
		return strings.TrimSpace(env.Issue.Title)
	}
	return ""
}

func githubReviewAction(review *struct {
	State string `json:"state"`
}) string {
	if review == nil {
		return "comment"
	}
	switch strings.ToLower(strings.TrimSpace(review.State)) {
	case "approved":
		return "approved"
	case "changes_requested":
		return "request_changes"
	default:
		return "comment"
	}
}
