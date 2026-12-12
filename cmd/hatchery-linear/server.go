package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"hatchery/internal/feedback"
	"hatchery/internal/forge"
	"hatchery/internal/linear"
)

const (
	devFlowWorkflowName = "dev-flow"
	bugFlowWorkflowName = "bug-flow"
	humanEventKey       = "linear:human:response"
	maxWebhookBodyBytes = 1 << 20 // 1 MiB
	cdSyncTimeout       = 10 * time.Second
)

type hatchetDispatcher interface {
	TriggerDevFlow(ctx context.Context, payload linear.TriggerPayload) (string, error)
	TriggerBugFlow(ctx context.Context, payload linear.TriggerPayload) (string, error)
	TriggerFeedbackFlow(ctx context.Context, payload feedback.TriggerPayload) (string, error)
	PushHumanResponse(ctx context.Context, payload linear.HumanResponsePayload) error
	PushForgePREvent(ctx context.Context, payload forge.PRWebhookEvent) error
	PushForgeCIEvent(ctx context.Context, payload forge.CIWebhookEvent) error
}

type issueFetcher interface {
	GetIssue(ctx context.Context, idOrIdentifier string) (linear.Issue, error)
}

type bridge struct {
	webhookSecret        []byte
	forgeWebhookSecret   []byte
	githubWebhookSecret  []byte
	feedbackSecretLoader func(credName string) ([]byte, error)
	router               linear.RouterConfig
	issues               issueFetcher
	dispatcher           hatchetDispatcher
	stagingDispatcher    hatchetDispatcher
	cdSyncer             func(ctx context.Context)
	now                  func() time.Time
	replayWindow         time.Duration
}

func (b *bridge) dispatcherForEnv(env string) (hatchetDispatcher, error) {
	if strings.EqualFold(strings.TrimSpace(env), linear.EnvStaging) {
		if b.stagingDispatcher == nil {
			return nil, errors.New("staging Hatchet dispatcher is not configured")
		}
		return b.stagingDispatcher, nil
	}
	if b.dispatcher == nil {
		return nil, errors.New("production Hatchet dispatcher is not configured")
	}
	return b.dispatcher, nil
}

func normalizeEnvLabel(env string) string {
	if strings.EqualFold(strings.TrimSpace(env), linear.EnvStaging) {
		return linear.EnvStaging
	}
	return linear.EnvProd
}

type webhookResponse struct {
	Status string `json:"status"`
	Action string `json:"action,omitempty"`
	RunID  string `json:"run_id,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func (b *bridge) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", b.handleHealth)
	mux.HandleFunc("POST /webhooks/linear", b.handleLinearWebhook)
	mux.HandleFunc("POST /webhooks/forgejo", b.handleForgejoWebhook)
	mux.HandleFunc("POST /webhooks/github", b.handleGitHubWebhook)
	mux.HandleFunc("POST /webhooks/feedback/{source}/{project}", b.handleFeedbackWebhook)
	return mux
}

func (b *bridge) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, webhookResponse{Status: "ok"})
}

func (b *bridge) handleLinearWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := readLimitedBody(w, r)
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, webhookResponse{Status: "error", Reason: "payload too large"})
		return
	}

	if !linear.VerifySignature(body, r.Header.Get(linear.SignatureHeader), b.webhookSecret) {
		writeJSON(w, http.StatusUnauthorized, webhookResponse{Status: "error", Reason: "invalid signature"})
		return
	}

	event, err := linear.ParseWebhook(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Reason: err.Error()})
		return
	}

	nowFn := b.now
	if nowFn == nil {
		nowFn = time.Now
	}
	if err := linear.VerifyTimestamp(event.WebhookTimestamp, nowFn(), b.replayWindow); err != nil {
		writeJSON(w, http.StatusUnauthorized, webhookResponse{Status: "error", Reason: err.Error()})
		return
	}

	action, err := b.classify(r.Context(), event)
	if err != nil {
		log.Printf("linear webhook classify error (type=%s action=%s): %v", event.Type, event.Action, err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: err.Error()})
		return
	}

	b.dispatch(r.Context(), w, action)
}

func (b *bridge) handleForgejoWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := readLimitedBody(w, r)
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, webhookResponse{Status: "error", Reason: "payload too large"})
		return
	}

	sig := firstHeader(r, forge.ForgejoSignatureHeader, forge.GiteaSignatureHeader, forge.HubSignature256Header)
	if !forge.VerifyWebhookSignature(body, sig, b.forgeWebhookSecret) {
		writeJSON(w, http.StatusUnauthorized, webhookResponse{Status: "error", Reason: "invalid signature"})
		return
	}

	match := b.resolveForgeRepo(body)
	if !match.tracked {
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ignored", Reason: fmt.Sprintf("untracked repository %q", match.repo)})
		return
	}

	eventType := firstHeader(r, forge.ForgejoEventTypeHeader, forge.ForgejoEventHeader, forge.GiteaEventHeader, forge.GitHubEventHeader)
	classified, err := forge.ClassifyForgejoWebhook(eventType, body, match.botUser)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Reason: err.Error()})
		return
	}

	b.dispatchForge(r.Context(), w, match, classified)
}

func (b *bridge) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := readLimitedBody(w, r)
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, webhookResponse{Status: "error", Reason: "payload too large"})
		return
	}

	sig := r.Header.Get(forge.HubSignature256Header)
	if !forge.VerifyWebhookSignature(body, sig, b.githubWebhookSecret) {
		writeJSON(w, http.StatusUnauthorized, webhookResponse{Status: "error", Reason: "invalid signature"})
		return
	}

	match := b.resolveForgeRepo(body)
	if !match.tracked {
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ignored", Reason: fmt.Sprintf("untracked repository %q", match.repo)})
		return
	}

	eventType := r.Header.Get(forge.GitHubEventHeader)
	classified, err := forge.ClassifyGitHubWebhook(eventType, body, match.botUser)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Reason: err.Error()})
		return
	}

	b.dispatchForge(r.Context(), w, match, classified)
}

type forgeRepoMatch struct {
	repo      string
	botUser   string
	env       string
	stagingCD bool
	tracked   bool
}

func (b *bridge) resolveForgeRepo(body []byte) forgeRepoMatch {
	var peek struct {
		Repository *struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &peek); err != nil || peek.Repository == nil {
		return forgeRepoMatch{}
	}
	repo := strings.Trim(strings.TrimSpace(peek.Repository.FullName), "/")
	if repo == "" {
		return forgeRepoMatch{}
	}
	for _, name := range slices.Sorted(maps.Keys(b.router.Projects)) {
		cfg := b.router.Projects[name]
		if strings.EqualFold(strings.Trim(strings.TrimSpace(cfg.Repo), "/"), repo) {
			return forgeRepoMatch{
				repo:      repo,
				botUser:   cfg.BotUsername,
				env:       cfg.EffectiveEnv(),
				stagingCD: cfg.StagingCD,
				tracked:   true,
			}
		}
	}
	if b.router.DefaultRepo != "" && strings.EqualFold(strings.Trim(strings.TrimSpace(b.router.DefaultRepo), "/"), repo) {
		return forgeRepoMatch{
			repo:    repo,
			env:     linear.EnvProd,
			tracked: true,
		}
	}
	return forgeRepoMatch{repo: repo}
}

func (b *bridge) dispatchForge(ctx context.Context, w http.ResponseWriter, match forgeRepoMatch, classified forge.ClassifiedWebhook) {
	if classified.Kind == forge.WebhookActionIgnore {
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ignored", Reason: classified.Reason})
		return
	}
	if classified.Kind != forge.WebhookActionPREvent && classified.Kind != forge.WebhookActionCIStatus {
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ignored", Reason: "unknown forge action"})
		return
	}

	envLabel := normalizeEnvLabel(match.env)
	disp, err := b.dispatcherForEnv(match.env)
	if err != nil {
		log.Printf("hatchet dispatcher unavailable (env=%s action=%s): %v", envLabel, classified.Kind, err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: err.Error()})
		return
	}

	switch classified.Kind {
	case forge.WebhookActionPREvent:
		if err := disp.PushForgePREvent(ctx, *classified.PREvent); err != nil {
			log.Printf("hatchet push %s (env=%s) failed: %v", forge.PREventKey, envLabel, err)
			writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to push forge PR event"})
			return
		}
		log.Printf("pushed %s env=%s repo=%s pr=#%d action=%s author=%s",
			forge.PREventKey, envLabel, classified.PREvent.Repo, classified.PREvent.PRNumber, classified.PREvent.Action, classified.PREvent.Author)
		if match.stagingCD && classified.PREvent.Action == "merged" && b.cdSyncer != nil {
			go b.nudgeCDSync(context.WithoutCancel(ctx))
		}
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ok", Action: string(classified.Kind), Reason: classified.Reason})
	case forge.WebhookActionCIStatus:
		if err := disp.PushForgeCIEvent(ctx, *classified.CIEvent); err != nil {
			log.Printf("hatchet push %s (env=%s) failed: %v", forge.CIStatusEventKey, envLabel, err)
			writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to push forge CI event"})
			return
		}
		log.Printf("pushed %s env=%s repo=%s sha=%s state=%s",
			forge.CIStatusEventKey, envLabel, classified.CIEvent.Repo, classified.CIEvent.SHA, classified.CIEvent.State)
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ok", Action: string(classified.Kind), Reason: classified.Reason})
	}
}

func (b *bridge) nudgeCDSync(parentCtx context.Context) {
	syncCtx, cancel := context.WithTimeout(parentCtx, cdSyncTimeout)
	defer cancel()
	b.cdSyncer(syncCtx)
}

func firstHeader(r *http.Request, names ...string) string {
	for _, name := range names {
		if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
			return v
		}
	}
	return ""
}

func (b *bridge) classify(ctx context.Context, event linear.WebhookEvent) (linear.ClassifiedAction, error) {
	switch event.Type {
	case "Issue":
		return b.classifyIssue(ctx, event)
	case "Comment":
		return b.classifyComment(ctx, event)
	default:
		return linear.ClassifiedAction{
			Kind:   linear.ActionIgnore,
			Reason: fmt.Sprintf("unhandled webhook type %q", event.Type),
		}, nil
	}
}

type teamStateLister interface {
	ListTeamStates(ctx context.Context, teamID string) ([]linear.WorkflowState, error)
}

type issueCommentLister interface {
	ListIssueComments(ctx context.Context, issueIDOrIdentifier string) ([]linear.Comment, error)
}

func (b *bridge) classifyIssue(ctx context.Context, event linear.WebhookEvent) (linear.ClassifiedAction, error) {
	var issue linear.WebhookIssueData
	if err := json.Unmarshal(event.Data, &issue); err != nil {
		return linear.ClassifiedAction{}, fmt.Errorf("decode issue webhook data: %w", err)
	}
	if b.issues != nil && issue.ID != "" && needsIssueHydration(issue) {
		full, err := b.issues.GetIssue(ctx, issue.ID)
		if err != nil {
			return linear.ClassifiedAction{}, fmt.Errorf("fetch issue %s: %w", issue.ID, err)
		}
		issue = mergeIssueData(issue, full)
	}

	prevStateName, feedback, err := b.resolvePlanGateContext(ctx, event, issue)
	if err != nil {
		return linear.ClassifiedAction{}, err
	}
	return linear.ClassifyIssueEventWithContext(event, issue, b.router, prevStateName, feedback), nil
}

func needsIssueHydration(issue linear.WebhookIssueData) bool {
	if hasMissingState(issue.State) || hasMissingTeam(issue.Team) || hasMissingProject(issue.Project) {
		return true
	}
	return issue.Labels == nil || (len(issue.Labels) == 0 && len(issue.LabelIDs) > 0)
}

func hasMissingState(st *linear.WorkflowState) bool { return st == nil || st.Name == "" }
func hasMissingTeam(tm *linear.Team) bool           { return tm == nil || tm.ID == "" }
func hasMissingProject(p *linear.Project) bool      { return p == nil || p.Name == "" }

func (b *bridge) resolvePlanGateContext(ctx context.Context, event linear.WebhookEvent, issue linear.WebhookIssueData) (string, string, error) {
	if event.Action != "update" || linear.IsSelfAuthored(event, b.router.AppActorID) {
		return "", "", nil
	}
	prevStateID, _ := event.UpdatedFrom["stateId"].(string)
	if strings.TrimSpace(prevStateID) == "" || issue.Team == nil || issue.Team.ID == "" {
		return "", "", nil
	}
	stateLister, ok := b.issues.(teamStateLister)
	if !ok {
		return "", "", nil
	}
	states, err := stateLister.ListTeamStates(ctx, issue.Team.ID)
	if err != nil {
		return "", "", fmt.Errorf("list team states for %s: %w", issue.Team.ID, err)
	}
	var prevStateName string
	for _, st := range states {
		if st.ID == prevStateID {
			prevStateName = st.Name
			break
		}
	}
	if !strings.EqualFold(strings.TrimSpace(prevStateName), "Plan Review") {
		return prevStateName, "", nil
	}
	if issue.State == nil || !strings.EqualFold(strings.TrimSpace(issue.State.Name), "Planning") {
		return prevStateName, "", nil
	}
	commentLister, ok := b.issues.(issueCommentLister)
	if !ok {
		return prevStateName, "", nil
	}
	comments, err := commentLister.ListIssueComments(ctx, issue.ID)
	if err != nil {
		return "", "", fmt.Errorf("list comments for %s: %w", issue.ID, err)
	}
	feedback := linear.CollectFeedbackSinceLastBotComment(comments, b.router.AppActorID)
	return prevStateName, feedback, nil
}

func (b *bridge) classifyComment(ctx context.Context, event linear.WebhookEvent) (linear.ClassifiedAction, error) {
	var comment linear.WebhookCommentData
	if err := json.Unmarshal(event.Data, &comment); err != nil {
		return linear.ClassifiedAction{}, fmt.Errorf("decode comment webhook data: %w", err)
	}

	var issue linear.Issue
	if b.issues != nil && comment.IssueID != "" {
		full, err := b.issues.GetIssue(ctx, comment.IssueID)
		if err != nil {
			return linear.ClassifiedAction{}, fmt.Errorf("fetch comment issue %s: %w", comment.IssueID, err)
		}
		issue = full
	} else if comment.Issue != nil {
		issue = issueFromWebhookData(*comment.Issue)
	}
	return linear.ClassifyCommentEvent(event, comment, issue, b.router), nil
}

func (b *bridge) dispatch(ctx context.Context, w http.ResponseWriter, action linear.ClassifiedAction) {
	if action.Kind == linear.ActionIgnore {
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ignored",
			Reason: action.Reason,
		})
		return
	}
	switch action.Kind {
	case linear.ActionTriggerFlow, linear.ActionTriggerBugFlow, linear.ActionHumanResponse:
	default:
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ignored", Reason: "unknown action"})
		return
	}

	envLabel := normalizeEnvLabel(action.Env)
	disp, err := b.dispatcherForEnv(action.Env)
	if err != nil {
		log.Printf("hatchet dispatcher unavailable (env=%s action=%s): %v", envLabel, action.Kind, err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: err.Error()})
		return
	}

	switch action.Kind {
	case linear.ActionTriggerFlow:
		runID, err := disp.TriggerDevFlow(ctx, *action.Trigger)
		if err != nil {
			log.Printf("hatchet trigger dev-flow (env=%s) failed for %s: %v", envLabel, action.Trigger.IssueID, err)
			writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to trigger dev-flow"})
			return
		}
		log.Printf("triggered dev-flow env=%s run=%s issue=%s (%s)", envLabel, runID, action.Trigger.IssueID, action.Reason)
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ok",
			Action: string(action.Kind),
			RunID:  runID,
			Reason: action.Reason,
		})
	case linear.ActionTriggerBugFlow:
		runID, err := disp.TriggerBugFlow(ctx, *action.Trigger)
		if err != nil {
			log.Printf("hatchet trigger bug-flow (env=%s) failed for %s: %v", envLabel, action.Trigger.IssueID, err)
			writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to trigger bug-flow"})
			return
		}
		log.Printf("triggered bug-flow env=%s run=%s issue=%s (%s)", envLabel, runID, action.Trigger.IssueID, action.Reason)
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ok",
			Action: string(action.Kind),
			RunID:  runID,
			Reason: action.Reason,
		})
	case linear.ActionHumanResponse:
		if err := disp.PushHumanResponse(ctx, *action.HumanResponse); err != nil {
			log.Printf("hatchet push %s (env=%s) failed for %s: %v", humanEventKey, envLabel, action.HumanResponse.IssueID, err)
			writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to push human response"})
			return
		}
		log.Printf("pushed %s env=%s issue=%s gate=%s action=%s", humanEventKey, envLabel, action.HumanResponse.IssueID, action.HumanResponse.Gate, action.HumanResponse.Action)
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ok",
			Action: string(action.Kind),
			Reason: action.Reason,
		})
	}
}

func mergeIssueData(dst linear.WebhookIssueData, full linear.Issue) linear.WebhookIssueData {
	if dst.Identifier == "" {
		dst.Identifier = full.Identifier
	}
	if dst.Title == "" {
		dst.Title = full.Title
	}
	if hasMissingState(dst.State) && full.State != (linear.WorkflowState{}) {
		st := full.State
		dst.State = &st
	}
	if hasMissingTeam(dst.Team) && full.Team != (linear.Team{}) {
		tm := full.Team
		dst.Team = &tm
	}
	if hasMissingProject(dst.Project) && full.Project != nil {
		dst.Project = full.Project
	}
	if len(dst.Labels) == 0 && len(full.Labels) > 0 {
		dst.Labels = full.Labels
	}
	return dst
}

func issueFromWebhookData(data linear.WebhookIssueData) linear.Issue {
	out := linear.Issue{
		ID:         data.ID,
		Identifier: data.Identifier,
		Title:      data.Title,
		Project:    data.Project,
		Labels:     data.Labels,
	}
	if data.State != nil {
		out.State = *data.State
	}
	if data.Team != nil {
		out.Team = *data.Team
	}
	return out
}

func readLimitedBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return nil, errors.New("empty body")
	}
	return body, nil
}

func writeJSON(w http.ResponseWriter, status int, payload webhookResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
