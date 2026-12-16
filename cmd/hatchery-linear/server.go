package main

import (
	"cmp"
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
	devFlowWorkflowName       = "dev-flow"
	bugFlowWorkflowName       = "bug-flow"
	epicLaunchWorkflowName    = "epic-launch"
	epicReconcileWorkflowName = "epic-reconcile"
	humanEventKey             = "linear:human:response"
	maxWebhookBodyBytes       = 1 << 20 // 1 MiB
	cdSyncTimeout             = 10 * time.Second
)

type hatchetDispatcher interface {
	TriggerDevFlow(ctx context.Context, payload linear.TriggerPayload) (string, error)
	TriggerBugFlow(ctx context.Context, payload linear.TriggerPayload) (string, error)
	TriggerEpicLaunch(ctx context.Context, payload linear.TriggerPayload) (string, error)
	TriggerEpicReconcile(ctx context.Context, payload linear.EpicReconcilePayload) (string, error)
	TriggerFeedbackFlow(ctx context.Context, payload feedback.TriggerPayload) (string, error)
	TriggerCompoundRevise(ctx context.Context, payload forge.CompoundRevisePayload) (string, error)
	PushHumanResponse(ctx context.Context, payload linear.HumanResponsePayload) error
	PushForgePREvent(ctx context.Context, payload forge.PRWebhookEvent) error
	PushForgeCIEvent(ctx context.Context, payload forge.CIWebhookEvent) error
}

type issueFetcher interface {
	GetIssue(ctx context.Context, idOrIdentifier string) (linear.Issue, error)
}

type epicReconcileTarget struct {
	env     string
	payload linear.EpicReconcilePayload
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
	drain                *drainStore
	prStates             *prStateStore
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
	mux.HandleFunc("GET /internal/drain", b.handleGetDrain)
	mux.HandleFunc("POST /internal/drain", b.handleArmDrain)
	mux.HandleFunc("POST /internal/drain/release", b.handleReleaseDrain)
	mux.HandleFunc("GET /internal/pr-state", b.handleGetPRState)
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

	action, extraReconciles, err := b.classify(r.Context(), event)
	if err != nil {
		log.Printf("linear webhook classify error (type=%s action=%s): %v", sanitizeLogValue(event.Type), sanitizeLogValue(event.Action), err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: err.Error()})
		return
	}

	b.dispatch(r.Context(), w, action, extraReconciles...)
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
	b.recordPRStateFromWebhook(match.repo, body)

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
	b.recordPRStateFromWebhook(match.repo, body)

	eventType := r.Header.Get(forge.GitHubEventHeader)
	classified, err := forge.ClassifyGitHubWebhook(eventType, body, match.botUser)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Reason: err.Error()})
		return
	}

	b.dispatchForge(r.Context(), w, match, classified)
}

type forgeRepoMatch struct {
	repo            string
	botUser         string
	env             string
	stagingCD       bool
	compoundEnabled bool
	tracked         bool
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
				repo:            repo,
				botUser:         cfg.BotUsername,
				env:             cfg.EffectiveEnv(),
				stagingCD:       cfg.StagingCD,
				compoundEnabled: cfg.Compound.Enabled,
				tracked:         true,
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
		b.maybeTriggerCompoundRevise(ctx, disp, envLabel, match, *classified.PREvent)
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

func (b *bridge) maybeTriggerCompoundRevise(ctx context.Context, disp hatchetDispatcher, envLabel string, match forgeRepoMatch, evt forge.PRWebhookEvent) {
	if !shouldTriggerCompoundRevise(match, evt, b.prStates) {
		return
	}
	payload := forge.CompoundRevisePayload{
		Repo:        evt.Repo,
		PRNumber:    evt.PRNumber,
		EventAction: evt.Action,
		Author:      evt.Author,
	}
	runID, err := disp.TriggerCompoundRevise(ctx, payload)
	if err != nil {
		log.Printf("hatchet trigger %s (env=%s repo=%s pr=#%d) failed: %v",
			forge.CompoundReviseWorkflowName, envLabel, evt.Repo, evt.PRNumber, err)
		return
	}
	log.Printf("triggered %s env=%s repo=%s pr=#%d action=%s run=%s",
		forge.CompoundReviseWorkflowName, envLabel, evt.Repo, evt.PRNumber, evt.Action, runID)
}

func shouldTriggerCompoundRevise(match forgeRepoMatch, evt forge.PRWebhookEvent, states *prStateStore) bool {
	if !match.compoundEnabled || evt.PRNumber <= 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(evt.Action)) {
	case "approved", "request_changes", "comment":
	default:
		return false
	}
	return isCompoundPRIdentity(evt.HeadBranch, evt.PRTitle) || states.isCompoundPR(evt.Repo, evt.PRNumber)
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

func (b *bridge) classify(ctx context.Context, event linear.WebhookEvent) (linear.ClassifiedAction, []epicReconcileTarget, error) {
	switch event.Type {
	case "Issue":
		return b.classifyIssue(ctx, event)
	case "Comment":
		action, err := b.classifyComment(ctx, event)
		return action, nil, err
	default:
		return linear.ClassifiedAction{
			Kind:   linear.ActionIgnore,
			Reason: fmt.Sprintf("unhandled webhook type %q", event.Type),
		}, nil, nil
	}
}

type teamStateLister interface {
	ListTeamStates(ctx context.Context, teamID string) ([]linear.WorkflowState, error)
}

type issueCommentLister interface {
	ListIssueComments(ctx context.Context, issueIDOrIdentifier string) ([]linear.Comment, error)
}

type issueCommentCreator interface {
	CreateComment(ctx context.Context, input linear.CommentInput) (linear.Comment, error)
}

type epicRootResolver interface {
	ResolveEpicRoot(ctx context.Context, issueIDOrIdentifier string) (*linear.Issue, error)
}

var (
	_ issueFetcher        = (*linear.Client)(nil)
	_ teamStateLister     = (*linear.Client)(nil)
	_ issueCommentLister  = (*linear.Client)(nil)
	_ issueCommentCreator = (*linear.Client)(nil)
	_ epicRootResolver    = (*linear.Client)(nil)
)

func (b *bridge) classifyIssue(ctx context.Context, event linear.WebhookEvent) (linear.ClassifiedAction, []epicReconcileTarget, error) {
	var issue linear.WebhookIssueData
	if err := json.Unmarshal(event.Data, &issue); err != nil {
		return linear.ClassifiedAction{}, nil, fmt.Errorf("decode issue webhook data: %w", err)
	}
	if b.issues != nil && strings.TrimSpace(issue.ID) != "" && shouldHydrateIssue(event, issue, b.router.AppActorID) {
		full, err := b.issues.GetIssue(ctx, issue.ID)
		if err != nil {
			return linear.ClassifiedAction{}, nil, fmt.Errorf("fetch issue %s: %w", issue.ID, err)
		}
		issue = mergeIssueData(issue, full)
	}

	prevStateName, feedbackText, err := b.resolvePlanGateContext(ctx, event, issue)
	if err != nil {
		return linear.ClassifiedAction{}, nil, err
	}
	action := linear.ClassifyIssueEventWithContext(event, issue, b.router, prevStateName, feedbackText)
	if action.Kind == linear.ActionTriggerFlow && action.Trigger != nil && action.Trigger.FastTrack {
		b.applyFastTrackCommentOverride(ctx, issue, &action)
	}
	if action.Kind == linear.ActionTriggerEpicReconcile {
		return b.resolveEpicReconcileAction(ctx, issue, action)
	}
	return action, nil, nil
}

func (b *bridge) applyFastTrackCommentOverride(ctx context.Context, issue linear.WebhookIssueData, action *linear.ClassifiedAction) {
	if action == nil || action.Trigger == nil || !action.Trigger.FastTrack {
		return
	}
	lister, ok := b.issues.(issueCommentLister)
	if !ok {
		return
	}
	issueRef := cmp.Or(strings.TrimSpace(issue.ID), strings.TrimSpace(issue.Identifier))
	if issueRef == "" {
		return
	}
	comments, err := lister.ListIssueComments(ctx, issueRef)
	if err != nil {
		log.Printf("list comments for fast-track override check on %s failed: %v", sanitizeLogValue(issueRef), err)
		return
	}
	overrideFull, excerpt := linear.EvaluateFastTrackCommentOverride(comments, b.router.AppActorID)
	if !overrideFull {
		return
	}
	displayID := cmp.Or(strings.TrimSpace(issue.Identifier), issueRef)
	action.Trigger.FastTrack = false
	action.Trigger.FastTrackReason = "human comment requested full dev flow"
	action.Reason = fmt.Sprintf("improvement issue %s overridden to full dev-flow by human comment (%s)", displayID, excerpt)
}

func shouldHydrateIssue(event linear.WebhookEvent, issue linear.WebhookIssueData, appActorID string) bool {
	if linear.IsSelfAuthored(event, appActorID) || !isActionableIssueWebhook(event, issue) {
		return false
	}
	return needsIssueHydration(issue)
}

func isActionableIssueWebhook(event linear.WebhookEvent, issue linear.WebhookIssueData) bool {
	if event.Action == "create" {
		return true
	}
	if event.Action != "update" {
		return false
	}
	rawPrev, stateChanged := event.UpdatedFrom["stateId"]
	if !stateChanged {
		return false
	}
	prevID, ok := rawPrev.(string)
	if !ok {
		return true
	}
	prevID = strings.TrimSpace(prevID)
	currID := strings.TrimSpace(issue.StateID)
	if currID == "" && issue.State != nil {
		currID = strings.TrimSpace(issue.State.ID)
	}
	return prevID == "" || currID == "" || prevID != currID
}

func needsIssueHydration(issue linear.WebhookIssueData) bool {
	if hasMissingState(issue.State) || hasMissingTeam(issue.Team) || hasMissingProject(issue.Project) {
		return true
	}
	if issue.Labels == nil || (len(issue.Labels) == 0 && len(issue.LabelIDs) > 0) {
		return true
	}
	if issue.Parent == nil || hasMissingState(&issue.Parent.State) || issue.ChildCount == 0 {
		return true
	}
	return len(issue.Blocks) == 0 || hasIncompleteRelatedIssues(issue.Blocks) ||
		len(issue.BlockedBy) == 0 || hasIncompleteRelatedIssues(issue.BlockedBy)
}

func hasIncompleteRelatedIssues(items []linear.RelatedIssue) bool {
	return slices.ContainsFunc(items, func(r linear.RelatedIssue) bool {
		return strings.TrimSpace(r.Identifier) == "" || hasMissingState(&r.State)
	})
}

func hasMissingState(st *linear.WorkflowState) bool { return st == nil || st.Name == "" }
func hasMissingTeam(tm *linear.Team) bool           { return tm == nil || tm.ID == "" }
func hasMissingProject(p *linear.Project) bool      { return p == nil || p.Name == "" }

func (b *bridge) resolveEpicReconcileAction(
	ctx context.Context,
	issue linear.WebhookIssueData,
	action linear.ClassifiedAction,
) (linear.ClassifiedAction, []epicReconcileTarget, error) {
	if action.EpicReconcile == nil {
		return linear.ClassifiedAction{Kind: linear.ActionIgnore, Reason: "missing epic reconcile payload"}, nil, nil
	}
	issueID := cmp.Or(strings.TrimSpace(issue.Identifier), strings.TrimSpace(issue.ID))
	resolver, ok := b.issues.(epicRootResolver)
	if !ok {
		if strings.TrimSpace(action.EpicReconcile.EpicID) == "" {
			return linear.ClassifiedAction{
				Kind:   linear.ActionIgnore,
				Reason: fmt.Sprintf("completed issue %s has no resolved governing epic container", issueID),
			}, nil, nil
		}
		return action, nil, nil
	}

	targets, err := b.collectEpicReconcileTargets(ctx, resolver, issue, *action.EpicReconcile, action.Env)
	if err != nil {
		return linear.ClassifiedAction{}, nil, err
	}
	if len(targets) == 0 {
		return linear.ClassifiedAction{
			Kind:   linear.ActionIgnore,
			Reason: fmt.Sprintf("completed issue %s does not affect any epic container", issueID),
		}, nil, nil
	}
	first := targets[0].payload
	action.Env = targets[0].env
	action.EpicReconcile = &first
	return action, targets[1:], nil
}

type epicReconcileCollector struct {
	bridge      *bridge
	base        linear.EpicReconcilePayload
	fallbackEnv string
	byRoot      map[string]epicReconcileTarget
	keys        []string
}

func (c *epicReconcileCollector) record(root *linear.Issue, blockedID string) {
	if root == nil {
		return
	}
	var blocked []string
	if blockedID != "" {
		blocked = []string{blockedID}
	}
	target, ok := c.bridge.buildEpicReconcileTarget(*root, c.base, c.fallbackEnv, blocked)
	if !ok {
		return
	}
	key := strings.ToUpper(strings.TrimSpace(target.payload.EpicID))
	existing, exists := c.byRoot[key]
	if !exists {
		c.byRoot[key] = target
		c.keys = append(c.keys, key)
		return
	}
	if blockedID != "" && !containsIdentifierCI(existing.payload.BlockedIDs, blockedID) {
		existing.payload.BlockedIDs = append(existing.payload.BlockedIDs, blockedID)
		c.byRoot[key] = existing
	}
}

func (c *epicReconcileCollector) targets() []epicReconcileTarget {
	slices.Sort(c.keys)
	out := make([]epicReconcileTarget, 0, len(c.keys))
	for _, key := range c.keys {
		out = append(out, c.byRoot[key])
	}
	return out
}

func (b *bridge) collectEpicReconcileTargets(
	ctx context.Context,
	resolver epicRootResolver,
	issue linear.WebhookIssueData,
	base linear.EpicReconcilePayload,
	fallbackEnv string,
) ([]epicReconcileTarget, error) {
	collector := epicReconcileCollector{
		bridge:      b,
		base:        base,
		fallbackEnv: fallbackEnv,
		byRoot:      make(map[string]epicReconcileTarget),
	}

	selfID := cmp.Or(strings.TrimSpace(issue.ID), strings.TrimSpace(issue.Identifier))
	if issue.Parent != nil && selfID != "" {
		root, err := resolver.ResolveEpicRoot(ctx, selfID)
		if err != nil {
			return nil, fmt.Errorf("resolve epic root for %s: %w", selfID, err)
		}
		collector.record(root, "")
	}

	for _, rawBlocked := range base.BlockedIDs {
		blockedID := strings.TrimSpace(rawBlocked)
		if blockedID == "" {
			continue
		}
		root, err := resolver.ResolveEpicRoot(ctx, blockedID)
		if err != nil {
			return nil, fmt.Errorf("resolve epic root for blocked issue %s: %w", blockedID, err)
		}
		collector.record(root, blockedID)
	}

	return collector.targets(), nil
}

func (b *bridge) buildEpicReconcileTarget(
	root linear.Issue,
	base linear.EpicReconcilePayload,
	fallbackEnv string,
	blockedIDs []string,
) (epicReconcileTarget, bool) {
	epicID := cmp.Or(strings.TrimSpace(root.Identifier), strings.TrimSpace(root.ID))
	if epicID == "" {
		return epicReconcileTarget{}, false
	}
	projectName, repo, env, ok := b.resolveRootProjectScope(root, base.Project, base.Repo, fallbackEnv)
	if !ok {
		return epicReconcileTarget{}, false
	}
	return epicReconcileTarget{
		env: env,
		payload: linear.EpicReconcilePayload{
			EpicID:     epicID,
			BlockedIDs: slices.Clone(blockedIDs),
			Trigger:    base.Trigger,
			Project:    projectName,
			Repo:       repo,
		},
	}, true
}

func (b *bridge) resolveRootProjectScope(
	root linear.Issue,
	fallbackProject, fallbackRepo, fallbackEnv string,
) (string, string, string, bool) {
	if len(b.router.TeamKeys) > 0 && strings.TrimSpace(root.Team.Key) != "" {
		if !containsIdentifierCI(b.router.TeamKeys, root.Team.Key) {
			return "", "", "", false
		}
	}
	if root.Project == nil || strings.TrimSpace(root.Project.Name) == "" {
		return fallbackProject, fallbackRepo, fallbackEnv, true
	}
	rawProj := strings.TrimSpace(root.Project.Name)
	if len(b.router.Projects) > 0 {
		canonical, cfg, ok := b.lookupFeedbackProject(rawProj)
		if !ok {
			return "", "", "", false
		}
		repo := cmp.Or(strings.TrimSpace(cfg.Repo), fallbackRepo, b.router.DefaultRepo)
		return canonical, repo, cfg.EffectiveEnv(), true
	}
	if containsIdentifierCI(b.router.ProjectNames, rawProj) {
		return rawProj, cmp.Or(fallbackRepo, b.router.DefaultRepo), fallbackEnv, true
	}
	return "", "", "", false
}

func containsIdentifierCI(items []string, target string) bool {
	want := strings.TrimSpace(target)
	if want == "" {
		return false
	}
	return slices.ContainsFunc(items, func(s string) bool {
		return strings.EqualFold(strings.TrimSpace(s), want)
	})
}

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

func (b *bridge) dispatch(ctx context.Context, w http.ResponseWriter, action linear.ClassifiedAction, extraReconciles ...epicReconcileTarget) {
	switch action.Kind {
	case linear.ActionIgnore:
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ignored",
			Reason: action.Reason,
		})
	case linear.ActionHoldBlockedLeaf:
		b.dispatchBlockedLeafHold(ctx, w, action)
	case linear.ActionTriggerFlow:
		b.dispatchDevFlow(ctx, w, action)
	case linear.ActionTriggerBugFlow:
		b.dispatchBugFlow(ctx, w, action)
	case linear.ActionTriggerEpicLaunch:
		b.dispatchEpicLaunch(ctx, w, action)
	case linear.ActionTriggerEpicReconcile:
		b.dispatchEpicReconcile(ctx, w, action, extraReconciles...)
	case linear.ActionHumanResponse:
		b.dispatchHumanResponse(ctx, w, action)
	default:
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ignored", Reason: "unknown action"})
	}
}

func (b *bridge) resolveActionDispatcher(w http.ResponseWriter, env string, kind linear.ActionKind) (hatchetDispatcher, string, bool) {
	envLabel := normalizeEnvLabel(env)
	disp, err := b.dispatcherForEnv(env)
	if err != nil {
		log.Printf("hatchet dispatcher unavailable (env=%s action=%s): %v", envLabel, kind, err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: err.Error()})
		return nil, "", false
	}
	return disp, envLabel, true
}

func (b *bridge) dispatchDevFlow(ctx context.Context, w http.ResponseWriter, action linear.ClassifiedAction) {
	if action.Trigger == nil {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Reason: "dev-flow trigger payload missing"})
		return
	}
	trigCopy := *action.Trigger
	if b.tryHoldTriggerForDrain(w, action.Env, string(action.Kind), heldTrigger{
		Key:     "dev-flow:" + strings.ToUpper(strings.TrimSpace(trigCopy.IssueID)),
		Kind:    heldDevFlow,
		Reason:  action.Reason,
		Trigger: &trigCopy,
	}) {
		return
	}
	disp, envLabel, ok := b.resolveActionDispatcher(w, action.Env, action.Kind)
	if !ok {
		return
	}
	runID, err := disp.TriggerDevFlow(ctx, *action.Trigger)
	if err != nil {
		log.Printf("hatchet trigger dev-flow (env=%s) failed for %s: %v", envLabel, sanitizeLogValue(action.Trigger.IssueID), err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to trigger dev-flow"})
		return
	}
	log.Printf("triggered dev-flow env=%s run=%s issue=%s (%s)",
		envLabel, sanitizeLogValue(runID), sanitizeLogValue(action.Trigger.IssueID), sanitizeLogValue(action.Reason))
	writeJSON(w, http.StatusOK, webhookResponse{
		Status: "ok",
		Action: string(action.Kind),
		RunID:  runID,
		Reason: action.Reason,
	})
}

func (b *bridge) dispatchBugFlow(ctx context.Context, w http.ResponseWriter, action linear.ClassifiedAction) {
	if action.Trigger == nil {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Reason: "bug-flow trigger payload missing"})
		return
	}
	trigCopy := *action.Trigger
	if b.tryHoldTriggerForDrain(w, action.Env, string(action.Kind), heldTrigger{
		Key:     "bug-flow:" + strings.ToUpper(strings.TrimSpace(trigCopy.IssueID)),
		Kind:    heldBugFlow,
		Reason:  action.Reason,
		Trigger: &trigCopy,
	}) {
		return
	}
	disp, envLabel, ok := b.resolveActionDispatcher(w, action.Env, action.Kind)
	if !ok {
		return
	}
	runID, err := disp.TriggerBugFlow(ctx, *action.Trigger)
	if err != nil {
		log.Printf("hatchet trigger bug-flow (env=%s) failed for %s: %v", envLabel, sanitizeLogValue(action.Trigger.IssueID), err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to trigger bug-flow"})
		return
	}
	log.Printf("triggered bug-flow env=%s run=%s issue=%s (%s)",
		envLabel, sanitizeLogValue(runID), sanitizeLogValue(action.Trigger.IssueID), sanitizeLogValue(action.Reason))
	writeJSON(w, http.StatusOK, webhookResponse{
		Status: "ok",
		Action: string(action.Kind),
		RunID:  runID,
		Reason: action.Reason,
	})
}

func (b *bridge) dispatchEpicLaunch(ctx context.Context, w http.ResponseWriter, action linear.ClassifiedAction) {
	if action.Trigger == nil {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Reason: "epic-launch trigger payload missing"})
		return
	}
	trigCopy := *action.Trigger
	if b.tryHoldTriggerForDrain(w, action.Env, string(action.Kind), heldTrigger{
		Key:     "epic-launch:" + strings.ToUpper(strings.TrimSpace(trigCopy.IssueID)),
		Kind:    heldEpicLaunch,
		Reason:  action.Reason,
		Trigger: &trigCopy,
	}) {
		return
	}
	disp, envLabel, ok := b.resolveActionDispatcher(w, action.Env, action.Kind)
	if !ok {
		return
	}
	runID, err := disp.TriggerEpicLaunch(ctx, *action.Trigger)
	if err != nil {
		log.Printf("hatchet trigger %s (env=%s) failed for %s: %v",
			epicLaunchWorkflowName, envLabel, sanitizeLogValue(action.Trigger.IssueID), err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to trigger epic-launch"})
		return
	}
	log.Printf("triggered %s env=%s run=%s issue=%s (%s)",
		epicLaunchWorkflowName, envLabel, sanitizeLogValue(runID), sanitizeLogValue(action.Trigger.IssueID), sanitizeLogValue(action.Reason))
	writeJSON(w, http.StatusOK, webhookResponse{
		Status: "ok",
		Action: string(action.Kind),
		RunID:  runID,
		Reason: action.Reason,
	})
}

func (b *bridge) dispatchEpicReconcile(
	ctx context.Context,
	w http.ResponseWriter,
	action linear.ClassifiedAction,
	extraReconciles ...epicReconcileTarget,
) {
	if action.EpicReconcile == nil || strings.TrimSpace(action.EpicReconcile.EpicID) == "" {
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ignored", Reason: "no governing epic container resolved"})
		return
	}
	targets := make([]epicReconcileTarget, 0, 1+len(extraReconciles))
	targets = append(targets, epicReconcileTarget{env: action.Env, payload: *action.EpicReconcile})
	targets = append(targets, extraReconciles...)

	var activeTargets []epicReconcileTarget
	var heldAny bool
	for _, target := range targets {
		recCopy := target.payload
		held, count, err := b.ensureDrainStore().holdIfDraining(target.env, heldTrigger{
			Key:           "epic-reconcile:" + strings.ToUpper(strings.TrimSpace(recCopy.EpicID)),
			Kind:          heldEpicReconcile,
			Reason:        action.Reason,
			EpicReconcile: &recCopy,
		})
		if err != nil {
			log.Printf("drain hold persist error (epic-reconcile:%s): %v", sanitizeLogValue(recCopy.EpicID), err)
		}
		if held {
			heldAny = true
			log.Printf("held %s during production promotion drain (epic=%s queued=%d)",
				epicReconcileWorkflowName, sanitizeLogValue(recCopy.EpicID), count)
			continue
		}
		activeTargets = append(activeTargets, target)
	}
	if len(activeTargets) == 0 && heldAny {
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "queued_for_drain",
			Action: string(action.Kind),
			Reason: "held while draining for production promotion",
		})
		return
	}
	targets = activeTargets

	dispatchers := make([]hatchetDispatcher, len(targets))
	for i, target := range targets {
		disp, _, ok := b.resolveActionDispatcher(w, target.env, action.Kind)
		if !ok {
			return
		}
		dispatchers[i] = disp
	}

	var runIDs []string
	for i, target := range targets {
		envLabel := normalizeEnvLabel(target.env)
		runID, err := dispatchers[i].TriggerEpicReconcile(ctx, target.payload)
		if err != nil {
			log.Printf("hatchet trigger %s (env=%s) failed for %s: %v",
				epicReconcileWorkflowName, envLabel, sanitizeLogValue(target.payload.EpicID), err)
			writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to trigger epic-reconcile"})
			return
		}
		log.Printf("triggered %s env=%s run=%s epic=%s trigger=%s",
			epicReconcileWorkflowName, envLabel, sanitizeLogValue(runID), sanitizeLogValue(target.payload.EpicID), sanitizeLogValue(target.payload.Trigger))
		if runID != "" {
			runIDs = append(runIDs, runID)
		}
	}
	writeJSON(w, http.StatusOK, webhookResponse{
		Status: "ok",
		Action: string(action.Kind),
		RunID:  strings.Join(runIDs, ","),
		Reason: action.Reason,
	})
}

func (b *bridge) dispatchBlockedLeafHold(ctx context.Context, w http.ResponseWriter, action linear.ClassifiedAction) {
	if action.BlockedLeaf != nil {
		b.postIdempotentBlockedHoldComment(ctx, *action.BlockedLeaf)
	}
	writeJSON(w, http.StatusOK, webhookResponse{
		Status: "ok",
		Action: string(action.Kind),
		Reason: action.Reason,
	})
}

func (b *bridge) postIdempotentBlockedHoldComment(ctx context.Context, hold linear.BlockedLeafHoldPayload) {
	issueID := strings.TrimSpace(hold.IssueID)
	marker, body, ok := formatBlockedLeafHoldComment(hold)
	if !ok {
		return
	}
	creator, canCreate := b.issues.(issueCommentCreator)
	if b.issues == nil || !canCreate {
		log.Printf("holding blocked leaf %s without comment (comment creator unavailable)", sanitizeLogValue(issueID))
		return
	}
	if lister, canList := b.issues.(issueCommentLister); canList {
		comments, err := lister.ListIssueComments(ctx, issueID)
		if err != nil {
			log.Printf("list comments for blocked leaf %s failed: %v", sanitizeLogValue(issueID), err)
			return
		}
		if slices.ContainsFunc(comments, func(c linear.Comment) bool {
			return strings.Contains(c.Body, marker)
		}) {
			log.Printf("blocked-leaf hold comment already present on %s", sanitizeLogValue(issueID))
			return
		}
	}
	if _, err := creator.CreateComment(ctx, linear.CommentInput{
		IssueID: issueID,
		Body:    body,
	}); err != nil {
		log.Printf("create blocked-leaf hold comment on %s failed: %v", sanitizeLogValue(issueID), err)
		return
	}
	log.Printf("posted blocked-leaf hold comment on %s", sanitizeLogValue(issueID))
}

func formatBlockedLeafHoldComment(hold linear.BlockedLeafHoldPayload) (string, string, bool) {
	issueID := strings.TrimSpace(hold.IssueID)
	if issueID == "" {
		return "", "", false
	}
	seen := make(map[string]struct{}, len(hold.BlockerIDs))
	var blockers []string
	for _, raw := range hold.BlockerIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		upper := strings.ToUpper(id)
		if _, dup := seen[upper]; dup {
			continue
		}
		seen[upper] = struct{}{}
		blockers = append(blockers, upper)
	}
	if len(blockers) == 0 {
		return "", "", false
	}
	slices.Sort(blockers)
	marker := fmt.Sprintf("<!-- hatchery:blocked-hold:%s:%s -->", strings.ToUpper(issueID), strings.Join(blockers, ","))
	body := fmt.Sprintf("%s\nQueued behind %s — Hatchery will launch automatically once blocking issues reach Done.",
		marker, strings.Join(blockers, ", "))
	return marker, body, true
}

func (b *bridge) dispatchHumanResponse(ctx context.Context, w http.ResponseWriter, action linear.ClassifiedAction) {
	if action.HumanResponse == nil {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Reason: "human response payload missing"})
		return
	}
	disp, envLabel, ok := b.resolveActionDispatcher(w, action.Env, action.Kind)
	if !ok {
		return
	}
	if err := disp.PushHumanResponse(ctx, *action.HumanResponse); err != nil {
		log.Printf("hatchet push %s (env=%s) failed for %s: %v", humanEventKey, envLabel, sanitizeLogValue(action.HumanResponse.IssueID), err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to push human response"})
		return
	}
	log.Printf("pushed %s env=%s issue=%s gate=%s action=%s",
		humanEventKey, envLabel, sanitizeLogValue(action.HumanResponse.IssueID), sanitizeLogValue(action.HumanResponse.Gate), sanitizeLogValue(action.HumanResponse.Action))
	writeJSON(w, http.StatusOK, webhookResponse{
		Status: "ok",
		Action: string(action.Kind),
		Reason: action.Reason,
	})
}

func mergeIssueData(dst linear.WebhookIssueData, full linear.Issue) linear.WebhookIssueData {
	if !sameHydratedIssue(dst, full) {
		return dst
	}
	if dst.Identifier == "" {
		dst.Identifier = full.Identifier
	}
	if dst.Title == "" {
		dst.Title = full.Title
	}
	dst.State = mergeWorkflowState(dst.State, full.State)
	if hasMissingTeam(dst.Team) && full.Team != (linear.Team{}) {
		tm := full.Team
		dst.Team = &tm
	}
	if hasMissingProject(dst.Project) && full.Project != nil {
		dst.Project = full.Project
	}
	if len(dst.Labels) == 0 && len(full.Labels) > 0 {
		dst.Labels = slices.Clone(full.Labels)
	}
	return mergeIssueHierarchy(dst, full)
}

func sameHydratedIssue(dst linear.WebhookIssueData, full linear.Issue) bool {
	dstID := strings.TrimSpace(dst.ID)
	fullID := strings.TrimSpace(full.ID)
	fullIdent := strings.TrimSpace(full.Identifier)
	if fullID == "" && fullIdent == "" {
		return false
	}
	if fullID != "" && dstID != "" {
		if strings.EqualFold(dstID, fullID) || (fullIdent != "" && strings.EqualFold(dstID, fullIdent)) {
			return true
		}
		dstIdent := strings.TrimSpace(dst.Identifier)
		return dstIdent != "" && fullIdent != "" && strings.EqualFold(dstIdent, fullIdent)
	}
	dstIdent := strings.TrimSpace(dst.Identifier)
	if fullIdent != "" && dstIdent != "" {
		return strings.EqualFold(dstIdent, fullIdent)
	}
	return true
}

func mergeWorkflowState(dst *linear.WorkflowState, full linear.WorkflowState) *linear.WorkflowState {
	if hasMissingState(dst) {
		if full == (linear.WorkflowState{}) {
			return dst
		}
		st := full
		return &st
	}
	if dst.Type == "" && full.Type != "" && sameWorkflowState(*dst, full) {
		st := *dst
		st.Type = full.Type
		return &st
	}
	return dst
}

func sameWorkflowState(a, b linear.WorkflowState) bool {
	if a.ID != "" && b.ID != "" {
		return a.ID == b.ID
	}
	return strings.EqualFold(strings.TrimSpace(a.Name), strings.TrimSpace(b.Name))
}

func mergeIssueHierarchy(dst linear.WebhookIssueData, full linear.Issue) linear.WebhookIssueData {
	dst.Parent = mergeParentIssue(dst.Parent, full.Parent)
	if dst.ChildCount == 0 && full.ChildCount > 0 {
		dst.ChildCount = full.ChildCount
	}
	if (len(dst.Blocks) == 0 || hasIncompleteRelatedIssues(dst.Blocks)) && len(full.Blocks) > 0 {
		dst.Blocks = slices.Clone(full.Blocks)
	}
	if (len(dst.BlockedBy) == 0 || hasIncompleteRelatedIssues(dst.BlockedBy)) && len(full.BlockedBy) > 0 {
		dst.BlockedBy = slices.Clone(full.BlockedBy)
	}
	return dst
}

func mergeParentIssue(dst, full *linear.RelatedIssue) *linear.RelatedIssue {
	if full == nil {
		return dst
	}
	if dst == nil {
		cp := *full
		cp.Labels = slices.Clone(full.Labels)
		return &cp
	}
	merged := *dst
	merged.ID = cmp.Or(strings.TrimSpace(merged.ID), strings.TrimSpace(full.ID))
	merged.Identifier = cmp.Or(strings.TrimSpace(merged.Identifier), strings.TrimSpace(full.Identifier))
	merged.Title = cmp.Or(strings.TrimSpace(merged.Title), strings.TrimSpace(full.Title))
	if st := mergeWorkflowState(&merged.State, full.State); st != nil {
		merged.State = *st
	}
	if len(merged.Labels) == 0 && len(full.Labels) > 0 {
		merged.Labels = slices.Clone(full.Labels)
	}
	return &merged
}

func issueFromWebhookData(data linear.WebhookIssueData) linear.Issue {
	out := linear.Issue{
		ID:         data.ID,
		Identifier: data.Identifier,
		Title:      data.Title,
		Project:    data.Project,
		Labels:     data.Labels,
		Parent:     data.Parent,
		ChildCount: data.ChildCount,
		Blocks:     data.Blocks,
		BlockedBy:  data.BlockedBy,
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
