package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/feedback"
	"hatchery/internal/linear"
)

type fakeHatchetRunCall struct {
	workflowName string
	input        any
}

type fakeHatchetRunClient struct {
	calls  []fakeHatchetRunCall
	runRef *hatchet.WorkflowRunRef
	err    error
}

func (f *fakeHatchetRunClient) RunNoWait(_ context.Context, workflowName string, input any, _ ...hatchet.RunOptFunc) (*hatchet.WorkflowRunRef, error) {
	f.calls = append(f.calls, fakeHatchetRunCall{workflowName: workflowName, input: input})
	if f.err != nil {
		return nil, f.err
	}
	return f.runRef, nil
}

func (f *fakeHatchetRunClient) Events() hatchet.EventClient {
	return nil
}

func TestHatchetAdapter_EpicAndCoreWorkflowDispatch(t *testing.T) {
	ctx := context.Background()
	rc := &fakeHatchetRunClient{runRef: &hatchet.WorkflowRunRef{RunId: "hatchet-run-77"}}
	adapter := hatchetAdapter{client: rc}

	trig := linear.TriggerPayload{IssueID: "SAC-470", Title: "[Epic] Native Epic Orchestration", Repo: "sachin/hatchery-test"}
	runID, err := adapter.TriggerEpicLaunch(ctx, trig)
	if err != nil || runID != "hatchet-run-77" {
		t.Fatalf("TriggerEpicLaunch = (%q, %v), want (hatchet-run-77, nil)", runID, err)
	}

	recPayload := linear.EpicReconcilePayload{
		EpicID:     "SAC-470",
		BlockedIDs: []string{"SAC-503"},
		Trigger:    "webhook:SAC-501",
		Project:    "hatchery-test",
		Repo:       "sachin/hatchery-test",
	}
	runID, err = adapter.TriggerEpicReconcile(ctx, recPayload)
	if err != nil || runID != "hatchet-run-77" {
		t.Fatalf("TriggerEpicReconcile = (%q, %v), want (hatchet-run-77, nil)", runID, err)
	}

	if _, err := adapter.TriggerDevFlow(ctx, trig); err != nil {
		t.Fatalf("TriggerDevFlow: %v", err)
	}
	if _, err := adapter.TriggerBugFlow(ctx, trig); err != nil {
		t.Fatalf("TriggerBugFlow: %v", err)
	}
	if _, err := adapter.TriggerFeedbackFlow(ctx, feedback.TriggerPayload{Project: "polestr", SubmissionID: "sub-1"}); err != nil {
		t.Fatalf("TriggerFeedbackFlow: %v", err)
	}

	wantWorkflows := []string{
		epicLaunchWorkflowName,
		epicReconcileWorkflowName,
		devFlowWorkflowName,
		bugFlowWorkflowName,
		feedback.WorkflowName,
	}
	if len(rc.calls) != len(wantWorkflows) {
		t.Fatalf("calls = %d, want %d", len(rc.calls), len(wantWorkflows))
	}
	for i, want := range wantWorkflows {
		if rc.calls[i].workflowName != want {
			t.Fatalf("call[%d].workflowName = %q, want %q", i, rc.calls[i].workflowName, want)
		}
	}

	// Nil WorkflowRunRef returns empty runID without error.
	rc.runRef = nil
	runID, err = adapter.TriggerEpicLaunch(ctx, trig)
	if err != nil || runID != "" {
		t.Fatalf("TriggerEpicLaunch(nil ref) = (%q, %v), want (\"\", nil)", runID, err)
	}

	// Error propagates cleanly.
	rc.err = errors.New("engine unavailable")
	if _, err := adapter.TriggerEpicReconcile(ctx, recPayload); err == nil {
		t.Fatal("expected error from TriggerEpicReconcile when RunNoWait fails")
	}
}

type fakeEpicLinearClient struct {
	issues          map[string]linear.Issue
	roots           map[string]*linear.Issue
	commentsByIssue map[string][]linear.Comment
	createdComments []linear.CommentInput
	states          []linear.WorkflowState

	getIssueCalls int
	getErr        error
	rootErr       error
	listCommErr   error
	createCommErr error
}

func newFakeEpicLinearClient() *fakeEpicLinearClient {
	return &fakeEpicLinearClient{
		issues:          make(map[string]linear.Issue),
		roots:           make(map[string]*linear.Issue),
		commentsByIssue: make(map[string][]linear.Comment),
	}
}

func (f *fakeEpicLinearClient) putIssue(iss linear.Issue) {
	if id := strings.TrimSpace(iss.ID); id != "" {
		f.issues[strings.ToUpper(id)] = iss
	}
	if ident := strings.TrimSpace(iss.Identifier); ident != "" {
		f.issues[strings.ToUpper(ident)] = iss
	}
}

func (f *fakeEpicLinearClient) GetIssue(_ context.Context, idOrIdentifier string) (linear.Issue, error) {
	f.getIssueCalls++
	if f.getErr != nil {
		return linear.Issue{}, f.getErr
	}
	if iss, ok := f.issues[strings.ToUpper(strings.TrimSpace(idOrIdentifier))]; ok {
		return iss, nil
	}
	return linear.Issue{}, fmt.Errorf("issue %q not found", idOrIdentifier)
}

func (f *fakeEpicLinearClient) ListTeamStates(_ context.Context, _ string) ([]linear.WorkflowState, error) {
	return f.states, f.getErr
}

func (f *fakeEpicLinearClient) ListIssueComments(_ context.Context, issueIDOrIdentifier string) ([]linear.Comment, error) {
	if f.listCommErr != nil {
		return nil, f.listCommErr
	}
	key := strings.ToUpper(strings.TrimSpace(issueIDOrIdentifier))
	return slices.Clone(f.commentsByIssue[key]), nil
}

func (f *fakeEpicLinearClient) CreateComment(_ context.Context, input linear.CommentInput) (linear.Comment, error) {
	if f.createCommErr != nil {
		return linear.Comment{}, f.createCommErr
	}
	f.createdComments = append(f.createdComments, input)
	key := strings.ToUpper(strings.TrimSpace(input.IssueID))
	created := linear.Comment{
		ID:        fmt.Sprintf("comment-%d", len(f.createdComments)),
		Body:      input.Body,
		CreatedAt: "2026-12-12T12:00:00Z",
	}
	f.commentsByIssue[key] = append(f.commentsByIssue[key], created)
	return created, nil
}

func (f *fakeEpicLinearClient) ResolveEpicRoot(_ context.Context, issueIDOrIdentifier string) (*linear.Issue, error) {
	if f.rootErr != nil {
		return nil, f.rootErr
	}
	key := strings.ToUpper(strings.TrimSpace(issueIDOrIdentifier))
	if root, exists := f.roots[key]; exists {
		return root, nil
	}
	iss, ok := f.issues[key]
	if !ok {
		return nil, nil //nolint:nilnil // matches (*linear.Client).ResolveEpicRoot contract when issue has no parent container
	}
	for _, alias := range []string{iss.Identifier, iss.ID} {
		aliasKey := strings.ToUpper(strings.TrimSpace(alias))
		if aliasKey == "" {
			continue
		}
		if root, exists := f.roots[aliasKey]; exists {
			return root, nil
		}
	}
	return nil, nil //nolint:nilnil // matches (*linear.Client).ResolveEpicRoot contract when issue has no parent container
}

func newDualTenantEpicBridge(
	now time.Time,
	lin issueFetcher,
	prodDisp, stagingDisp hatchetDispatcher,
) (*bridge, []byte) {
	secret := []byte("epic-linear-secret")
	b := &bridge{
		webhookSecret: secret,
		router: linear.RouterConfig{
			AppActorID:    "app-hatchery",
			TriggerStates: []string{"Ready", "Todo"},
			Projects: map[string]linear.ProjectConfig{
				"polestr": {
					Repo:        "sachin/polestr",
					BaseBranch:  "main",
					BotUsername: "hatchery[bot]",
					Env:         linear.EnvProd,
				},
				"hatchery-test": {
					Repo:        "sachin/hatchery-test",
					BaseBranch:  "main",
					BotUsername: "hatchery-bot",
					Env:         linear.EnvStaging,
				},
			},
		},
		issues:            lin,
		dispatcher:        prodDisp,
		stagingDispatcher: stagingDisp,
		now:               func() time.Time { return now },
	}
	return b, secret
}

func postSignedLinearWebhook(t *testing.T, h http.Handler, secret []byte, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal webhook payload: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(body))
	req.Header.Set(linear.SignatureHeader, sign(body, secret))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestBridge_EpicLaunchMultiTenantAndHierarchyHydration(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	lin := newFakeEpicLinearClient()
	prodDisp := &fakeDispatcher{runID: "prod-epic-run-1"}
	stagingDisp := &fakeDispatcher{runID: "stg-epic-run-1"}
	b, secret := newDualTenantEpicBridge(now, lin, prodDisp, stagingDisp)
	h := b.handler()

	// 1. Prod Feature container with ChildCount > 0 (omitted in raw webhook JSON, even with labels: [])
	//    entering In Progress -> hydrated via GetIssue -> TriggerEpicLaunch on prodDisp.
	lin.putIssue(linear.Issue{
		ID:         "uuid-prod-feat",
		Identifier: "SAC-701",
		Title:      "Multi-task Workout Analytics Feature",
		ChildCount: 4,
		State:      linear.WorkflowState{ID: "st-ip", Name: "In Progress", Type: "started"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-polestr", Name: "polestr"},
	})

	rec := postSignedLinearWebhook(t, h, secret, map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data": map[string]any{
			"id":         "uuid-prod-feat",
			"identifier": "SAC-701",
			"title":      "Multi-task Workout Analytics Feature",
			"state":      map[string]any{"id": "st-ip", "name": "In Progress"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-polestr", "name": "polestr"},
			"labels":     []map[string]any{},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("prod container In Progress status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeWebhookResponse(t, rec)
	if resp.Status != "ok" || resp.Action != string(linear.ActionTriggerEpicLaunch) || resp.RunID != "prod-epic-run-1" {
		t.Fatalf("unexpected prod epic-launch resp: %+v", resp)
	}

	// 2. Staging Epic containers entering Ready and Todo -> TriggerEpicLaunch on stagingDisp.
	for i, stateName := range []string{"Ready", "Todo"} {
		issueID := fmt.Sprintf("SAC-71%d", i)
		uuid := fmt.Sprintf("uuid-stg-epic-%d", i)
		lin.putIssue(linear.Issue{
			ID:         uuid,
			Identifier: issueID,
			Title:      "[Epic] Staging Wave Fan-out " + stateName,
			ChildCount: 3,
			Labels:     []linear.IssueLabel{{ID: "l-epic", Name: "Epic"}},
			State:      linear.WorkflowState{ID: "st-" + stateName, Name: stateName, Type: "unstarted"},
			Team:       linear.Team{ID: "t1", Key: "SAC"},
			Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
		})
		rec = postSignedLinearWebhook(t, h, secret, map[string]any{
			"action":           "update",
			"type":             "Issue",
			"webhookTimestamp": now.UnixMilli(),
			"actor":            map[string]any{"id": "u-1", "type": "user"},
			"updatedFrom":      map[string]any{"stateId": "st-backlog"},
			"data": map[string]any{
				"id":         uuid,
				"identifier": issueID,
				"title":      "[Epic] Staging Wave Fan-out " + stateName,
				"state":      map[string]any{"id": "st-" + stateName, "name": stateName},
				"team":       map[string]any{"id": "t1", "key": "SAC"},
				"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("staging container %s status=%d body=%s", stateName, rec.Code, rec.Body.String())
		}
		if got := decodeWebhookResponse(t, rec); got.Action != string(linear.ActionTriggerEpicLaunch) || got.RunID != "stg-epic-run-1" {
			t.Fatalf("staging container %s resp=%+v", stateName, got)
		}
	}

	if len(prodDisp.triggeredEpicLaunches) != 1 || prodDisp.triggeredEpicLaunches[0].IssueID != "SAC-701" ||
		prodDisp.triggeredEpicLaunches[0].Repo != "sachin/polestr" {
		t.Fatalf("prod triggeredEpicLaunches = %+v, want [SAC-701]", prodDisp.triggeredEpicLaunches)
	}
	if len(stagingDisp.triggeredEpicLaunches) != 2 ||
		stagingDisp.triggeredEpicLaunches[0].IssueID != "SAC-710" ||
		stagingDisp.triggeredEpicLaunches[1].IssueID != "SAC-711" {
		t.Fatalf("staging triggeredEpicLaunches = %+v, want [SAC-710 SAC-711]", stagingDisp.triggeredEpicLaunches)
	}
	if len(prodDisp.triggered) != 0 || len(stagingDisp.triggered) != 0 ||
		len(prodDisp.triggeredBugs) != 0 || len(stagingDisp.triggeredBugs) != 0 {
		t.Fatal("container launches must never trigger dev-flow or bug-flow")
	}

	// 3. Self-authored and non-state-changing updates skip GetIssue hydration completely.
	callsBefore := lin.getIssueCalls
	for _, ev := range []map[string]any{
		{
			"action":           "update",
			"type":             "Issue",
			"webhookTimestamp": now.UnixMilli(),
			"actor":            map[string]any{"id": "app-hatchery", "type": "application"},
			"updatedFrom":      map[string]any{"stateId": "st-backlog"},
			"data":             map[string]any{"id": "uuid-prod-feat", "state": map[string]any{"id": "st-ip", "name": "In Progress"}},
		},
		{
			"action":           "update",
			"type":             "Issue",
			"webhookTimestamp": now.UnixMilli(),
			"actor":            map[string]any{"id": "u-1", "type": "user"},
			"updatedFrom":      map[string]any{"title": "Old Title"},
			"data":             map[string]any{"id": "uuid-prod-feat", "state": map[string]any{"id": "st-ip", "name": "In Progress"}},
		},
	} {
		rec = postSignedLinearWebhook(t, h, secret, ev)
		if rec.Code != http.StatusOK || decodeWebhookResponse(t, rec).Status != "ignored" {
			t.Fatalf("expected ignored response, got code=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	if lin.getIssueCalls != callsBefore {
		t.Fatalf("getIssueCalls = %d, want %d (no hydration on self-authored or non-state update)", lin.getIssueCalls, callsBefore)
	}
}

func TestBridge_SafeEpicAuthoringHydratesUnstartedParentOnCreate(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 15, 0, 0, time.UTC)
	lin := newFakeEpicLinearClient()
	prodDisp := &fakeDispatcher{runID: "prod-run"}
	stagingDisp := &fakeDispatcher{runID: "stg-run"}
	b, secret := newDualTenantEpicBridge(now, lin, prodDisp, stagingDisp)
	h := b.handler()

	// 1. Child created in Todo under Backlog Epic (webhook JSON omits parent completely) -> hydrated -> ignored!
	lin.putIssue(linear.Issue{
		ID:         "uuid-child-unstarted",
		Identifier: "SAC-721",
		Title:      "Slice 1: Token Store",
		State:      linear.WorkflowState{ID: "st-todo", Name: "Todo", Type: "unstarted"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
		Parent: &linear.RelatedIssue{
			ID:         "uuid-epic-backlog",
			Identifier: "SAC-720",
			Title:      "[Epic] Auth V2",
			State:      linear.WorkflowState{ID: "st-backlog", Name: "Backlog", Type: "backlog"},
		},
	})

	rec := postSignedLinearWebhook(t, h, secret, map[string]any{
		"action":           "create",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"data": map[string]any{
			"id":         "uuid-child-unstarted",
			"identifier": "SAC-721",
			"title":      "Slice 1: Token Store",
			"parentId":   "uuid-epic-backlog",
			"state":      map[string]any{"id": "st-todo", "name": "Todo"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
			"labels":     []map[string]any{},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("unstarted parent create status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeWebhookResponse(t, rec)
	if resp.Status != "ignored" || !strings.Contains(resp.Reason, "unstarted parent") {
		t.Fatalf("resp = %+v, want ignored due to unstarted parent", resp)
	}
	if prodDisp.totalCalls() != 0 || stagingDisp.totalCalls() != 0 {
		t.Fatalf("expected 0 Hatchet calls on unstarted parent child create, got prod=%d staging=%d",
			prodDisp.totalCalls(), stagingDisp.totalCalls())
	}

	// 2. Child created with partial parent stub (missing parent.state) -> hydrated parent state Todo -> still ignored!
	rec = postSignedLinearWebhook(t, h, secret, map[string]any{
		"action":           "create",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"data": map[string]any{
			"id":         "uuid-child-unstarted",
			"identifier": "SAC-721",
			"title":      "Slice 1: Token Store",
			"parent":     map[string]any{"id": "uuid-epic-backlog"},
			"state":      map[string]any{"id": "st-todo", "name": "Todo"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
			"labels":     []map[string]any{},
		},
	})
	if rec.Code != http.StatusOK || decodeWebhookResponse(t, rec).Status != "ignored" {
		t.Fatalf("partial parent stub should hydrate and ignore: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if prodDisp.totalCalls() != 0 || stagingDisp.totalCalls() != 0 {
		t.Fatal("expected 0 Hatchet calls for partial parent stub")
	}

	// 3. Hot-added child created in Todo under an active In Progress parent -> triggers dev-flow!
	lin.putIssue(linear.Issue{
		ID:         "uuid-child-active",
		Identifier: "SAC-722",
		Title:      "Hot-added Slice",
		State:      linear.WorkflowState{ID: "st-todo", Name: "Todo", Type: "unstarted"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
		Parent: &linear.RelatedIssue{
			ID:         "uuid-epic-active",
			Identifier: "SAC-720",
			State:      linear.WorkflowState{ID: "st-ip", Name: "In Progress", Type: "started"},
		},
	})
	rec = postSignedLinearWebhook(t, h, secret, map[string]any{
		"action":           "create",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"data": map[string]any{
			"id":         "uuid-child-active",
			"identifier": "SAC-722",
			"title":      "Hot-added Slice",
			"state":      map[string]any{"id": "st-todo", "name": "Todo"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
		},
	})
	if rec.Code != http.StatusOK || len(stagingDisp.triggered) != 1 || stagingDisp.triggered[0].IssueID != "SAC-722" {
		t.Fatalf("expected SAC-722 dev-flow trigger under In Progress parent: code=%d triggered=%+v", rec.Code, stagingDisp.triggered)
	}
}

func TestBridge_BlockedLeafHoldPostsIdempotentCommentWithoutHatchetTrigger(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 30, 0, 0, time.UTC)
	lin := newFakeEpicLinearClient()
	prodDisp := &fakeDispatcher{runID: "prod-run"}
	stagingDisp := &fakeDispatcher{runID: "stg-run"}
	b, secret := newDualTenantEpicBridge(now, lin, prodDisp, stagingDisp)
	h := b.handler()

	lin.putIssue(linear.Issue{
		ID:         "uuid-leaf-503",
		Identifier: "SAC-503",
		Title:      "Wave 2 Slice",
		State:      linear.WorkflowState{ID: "st-todo", Name: "Todo", Type: "unstarted"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
		BlockedBy: []linear.RelatedIssue{
			{ID: "u-502", Identifier: "SAC-502", State: linear.WorkflowState{Name: "In Progress", Type: "started"}},
			{ID: "u-500", Identifier: "SAC-500", State: linear.WorkflowState{Name: "Done", Type: "completed"}},
			{ID: "u-501", Identifier: "SAC-501", State: linear.WorkflowState{Name: "Ready", Type: "unstarted"}},
		},
	})

	webhookPayload := map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data": map[string]any{
			"id":         "uuid-leaf-503",
			"identifier": "SAC-503",
			"title":      "Wave 2 Slice",
			"state":      map[string]any{"id": "st-todo", "name": "Todo"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
			"labels":     []map[string]any{},
		},
	}

	// 1. First webhook entering Todo -> holds leaf, posts comment once, triggers ZERO workflows.
	rec := postSignedLinearWebhook(t, h, secret, webhookPayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("first blocked hold status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeWebhookResponse(t, rec)
	if resp.Status != "ok" || resp.Action != string(linear.ActionHoldBlockedLeaf) || resp.RunID != "" {
		t.Fatalf("unexpected blocked hold resp: %+v", resp)
	}
	if len(lin.createdComments) != 1 {
		t.Fatalf("createdComments = %d, want 1", len(lin.createdComments))
	}
	wantMarker := "<!-- hatchery:blocked-hold:SAC-503:SAC-501,SAC-502 -->"
	wantLine := "Queued behind SAC-501, SAC-502 — Hatchery will launch automatically once blocking issues reach Done."
	gotComment := lin.createdComments[0]
	if gotComment.IssueID != "SAC-503" || !strings.Contains(gotComment.Body, wantMarker) || !strings.Contains(gotComment.Body, wantLine) {
		t.Fatalf("unexpected hold comment: %+v", gotComment)
	}

	// 2. Repeat webhook (e.g. moved Todo -> Ready with same incomplete blockers) -> NO duplicate comment!
	lin.putIssue(linear.Issue{
		ID:         "uuid-leaf-503",
		Identifier: "SAC-503",
		Title:      "Wave 2 Slice",
		State:      linear.WorkflowState{ID: "st-ready", Name: "Ready", Type: "unstarted"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
		BlockedBy: []linear.RelatedIssue{
			{ID: "u-502", Identifier: "SAC-502", State: linear.WorkflowState{Name: "In Progress", Type: "started"}},
			{ID: "u-501", Identifier: "SAC-501", State: linear.WorkflowState{Name: "Ready", Type: "unstarted"}},
		},
	})
	readyPayload := map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-todo"},
		"data": map[string]any{
			"id":         "uuid-leaf-503",
			"identifier": "SAC-503",
			"title":      "Wave 2 Slice",
			"state":      map[string]any{"id": "st-ready", "name": "Ready"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
			"labels":     []map[string]any{},
		},
	}
	rec = postSignedLinearWebhook(t, h, secret, readyPayload)
	if rec.Code != http.StatusOK || decodeWebhookResponse(t, rec).Action != string(linear.ActionHoldBlockedLeaf) {
		t.Fatalf("repeat blocked hold status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(lin.createdComments) != 1 {
		t.Fatalf("expected idempotent hold comment (still 1), got %d", len(lin.createdComments))
	}
	if prodDisp.totalCalls() != 0 || stagingDisp.totalCalls() != 0 {
		t.Fatalf("blocked leaf hold must trigger 0 workflows: prod=%d staging=%d", prodDisp.totalCalls(), stagingDisp.totalCalls())
	}

	// 3. Minimal bridge without comment creator (or nil issues) still returns 200 OK hold_blocked_leaf.
	bMinimal := &bridge{
		webhookSecret: secret,
		router:        b.router,
		issues:        nil,
		dispatcher:    prodDisp,
		now:           func() time.Time { return now },
	}
	inlineBlocked := map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data": map[string]any{
			"id":         "uuid-leaf-504",
			"identifier": "SAC-504",
			"title":      "Blocked Bug Leaf",
			"state":      map[string]any{"id": "st-todo", "name": "Todo"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-polestr", "name": "polestr"},
			"labels":     []map[string]any{{"id": "l-bug", "name": "Bug"}},
			"blockedBy": []map[string]any{
				{"id": "u-501", "identifier": "SAC-501", "state": map[string]any{"name": "In Progress", "type": "started"}},
			},
		},
	}
	rec = postSignedLinearWebhook(t, bMinimal.handler(), secret, inlineBlocked)
	if rec.Code != http.StatusOK || decodeWebhookResponse(t, rec).Action != string(linear.ActionHoldBlockedLeaf) {
		t.Fatalf("minimal blocked hold status=%d body=%s", rec.Code, rec.Body.String())
	}
	if prodDisp.totalCalls() != 0 {
		t.Fatalf("minimal blocked hold triggered workflows: %d", prodDisp.totalCalls())
	}
}

func TestBridge_EpicReconcileOneLevelTwoLevelAndExternalBlockers(t *testing.T) {
	now := time.Date(2026, 12, 12, 13, 0, 0, 0, time.UTC)
	lin := newFakeEpicLinearClient()
	prodDisp := &fakeDispatcher{runID: "prod-rec-run"}
	stagingDisp := &fakeDispatcher{runID: "stg-rec-run"}
	b, secret := newDualTenantEpicBridge(now, lin, prodDisp, stagingDisp)
	h := b.handler()

	prodEpicRoot := &linear.Issue{
		ID:         "uuid-epic-prod",
		Identifier: "SAC-470",
		Title:      "[Epic] Polestr Offline Sync",
		State:      linear.WorkflowState{ID: "st-ip", Name: "In Progress", Type: "started"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-polestr", Name: "polestr"},
	}
	stgEpicRoot := &linear.Issue{
		ID:         "uuid-epic-stg",
		Identifier: "SAC-600",
		Title:      "[Epic] Staging Parallel Verification",
		State:      linear.WorkflowState{ID: "st-ip", Name: "In Progress", Type: "started"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
	}

	// 1. 1-level child completed in Prod (SAC-470 -> SAC-471) -> TriggerEpicReconcile on prodDisp.
	lin.putIssue(linear.Issue{
		ID:         "uuid-471",
		Identifier: "SAC-471",
		Title:      "[Ops] Configure DNS records",
		State:      linear.WorkflowState{ID: "st-done", Name: "Done", Type: "completed"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-polestr", Name: "polestr"},
		Parent:     &linear.RelatedIssue{ID: "uuid-epic-prod", Identifier: "SAC-470"},
	})
	lin.roots["SAC-471"] = prodEpicRoot

	rec := postSignedLinearWebhook(t, h, secret, map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-nh"},
		"data": map[string]any{
			"id":         "uuid-471",
			"identifier": "SAC-471",
			"title":      "[Ops] Configure DNS records",
			"state":      map[string]any{"id": "st-done", "name": "Done"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-polestr", "name": "polestr"},
			"labels":     []map[string]any{},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("1-level child reconcile status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(prodDisp.triggeredEpicReconciles) != 1 || prodDisp.triggeredEpicReconciles[0].EpicID != "SAC-470" ||
		prodDisp.triggeredEpicReconciles[0].Trigger != "webhook:SAC-471" {
		t.Fatalf("unexpected prod 1-level reconcile: %+v", prodDisp.triggeredEpicReconciles)
	}

	// 2. 2-level grandchild completed in Staging (Epic SAC-600 -> Feature SAC-610 -> Leaf SAC-611)
	//    issue.Parent is SAC-610, while ResolveEpicRoot upgrades EpicID to top-level SAC-600!
	lin.putIssue(linear.Issue{
		ID:         "uuid-611",
		Identifier: "SAC-611",
		Title:      "Grandchild Slice",
		State:      linear.WorkflowState{ID: "st-done", Name: "Done", Type: "completed"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
		Parent:     &linear.RelatedIssue{ID: "uuid-610", Identifier: "SAC-610"},
	})
	lin.roots["SAC-611"] = stgEpicRoot

	rec = postSignedLinearWebhook(t, h, secret, map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-ip"},
		"data": map[string]any{
			"id":         "uuid-611",
			"identifier": "SAC-611",
			"title":      "Grandchild Slice",
			"state":      map[string]any{"id": "st-done", "name": "Done"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("2-level grandchild reconcile status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(stagingDisp.triggeredEpicReconciles) != 1 || stagingDisp.triggeredEpicReconciles[0].EpicID != "SAC-600" ||
		stagingDisp.triggeredEpicReconciles[0].Trigger != "webhook:SAC-611" {
		t.Fatalf("expected 2-level upgrade to EpicID SAC-600, got %+v", stagingDisp.triggeredEpicReconciles)
	}

	// 3. External blocker (no Parent) completed, blocking two siblings in SAC-600, one leaf in SAC-470,
	//    and one standalone non-Epic leaf SAC-999 -> deduplicates and fans out once per governing Epic root!
	lin.putIssue(linear.Issue{
		ID:         "uuid-ext-blocker",
		Identifier: "SAC-599",
		Title:      "External Infra Prerequisite",
		State:      linear.WorkflowState{ID: "st-done", Name: "Done", Type: "completed"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
		Blocks: []linear.RelatedIssue{
			{ID: "u-612", Identifier: "SAC-612"},
			{ID: "u-613", Identifier: "SAC-613"},
			{ID: "u-472", Identifier: "SAC-472"},
			{ID: "u-999", Identifier: "SAC-999"}, // standalone leaf (no Epic root)
		},
	})
	lin.roots["SAC-612"] = stgEpicRoot
	lin.roots["SAC-613"] = stgEpicRoot
	lin.roots["SAC-472"] = prodEpicRoot
	lin.roots["SAC-999"] = nil

	rec = postSignedLinearWebhook(t, h, secret, map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-ip"},
		"data": map[string]any{
			"id":         "uuid-ext-blocker",
			"identifier": "SAC-599",
			"title":      "External Infra Prerequisite",
			"state":      map[string]any{"id": "st-done", "name": "Done"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("external blocker reconcile status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(prodDisp.triggeredEpicReconciles) != 2 || len(stagingDisp.triggeredEpicReconciles) != 2 {
		t.Fatalf("expected 1 new reconcile on each tenant: prod=%+v staging=%+v",
			prodDisp.triggeredEpicReconciles, stagingDisp.triggeredEpicReconciles)
	}
	gotProdExt := prodDisp.triggeredEpicReconciles[1]
	if gotProdExt.EpicID != "SAC-470" || gotProdExt.Project != "polestr" || gotProdExt.Repo != "sachin/polestr" ||
		!slices.Equal(gotProdExt.BlockedIDs, []string{"SAC-472"}) {
		t.Fatalf("unexpected prod external blocker payload: %+v", gotProdExt)
	}
	gotStgExt := stagingDisp.triggeredEpicReconciles[1]
	if gotStgExt.EpicID != "SAC-600" || gotStgExt.Project != "hatchery-test" || gotStgExt.Repo != "sachin/hatchery-test" ||
		!slices.Equal(gotStgExt.BlockedIDs, []string{"SAC-612", "SAC-613"}) {
		t.Fatalf("unexpected staging external blocker payload: %+v", gotStgExt)
	}

	// 4. External blocker whose BlockedIDs are ALL standalone non-Epic issues -> ignored with 0 triggers!
	lin.putIssue(linear.Issue{
		ID:         "uuid-standalone-blocker",
		Identifier: "SAC-998",
		Title:      "Standalone Blocker",
		State:      linear.WorkflowState{ID: "st-canc", Name: "Canceled", Type: "canceled"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
		Blocks:     []linear.RelatedIssue{{ID: "u-999", Identifier: "SAC-999"}},
	})
	rec = postSignedLinearWebhook(t, h, secret, map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-todo"},
		"data": map[string]any{
			"id":         "uuid-standalone-blocker",
			"identifier": "SAC-998",
			"title":      "Standalone Blocker",
			"state":      map[string]any{"id": "st-canc", "name": "Canceled"},
			"team":       map[string]any{"id": "t1", "key": "SAC"},
			"project":    map[string]any{"id": "p-stg", "name": "hatchery-test"},
		},
	})
	if rec.Code != http.StatusOK || decodeWebhookResponse(t, rec).Status != "ignored" {
		t.Fatalf("standalone blocker should be ignored: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(prodDisp.triggeredEpicReconciles) != 2 || len(stagingDisp.triggeredEpicReconciles) != 2 {
		t.Fatal("standalone blocker must not trigger epic-reconcile")
	}
}

type staticTokenSource string

func (s staticTokenSource) Token(_ context.Context) (string, error) { return string(s), nil }

func TestBridge_RealLinearClientEndToEndGraphQLHydrationAndRootWalk(t *testing.T) {
	now := time.Date(2026, 12, 12, 13, 30, 0, 0, time.UTC)
	var postedComments []string

	gqlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode graphql: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(req.Query, "query GetIssue"):
			id, _ := req.Variables["id"].(string)
			switch id {
			case "uuid-feat-container":
				_, _ = w.Write([]byte(`{"data":{"issue":{
					"id":"uuid-feat-container","identifier":"SAC-730","title":"Feature Container",
					"state":{"id":"st-ip","name":"In Progress","type":"started"},
					"team":{"id":"t1","key":"SAC","name":"Sachin"},
					"project":{"id":"p-stg","name":"hatchery-test"},
					"labels":{"nodes":[]},
					"children":{"nodes":[{"id":"u-1","identifier":"SAC-731"},{"id":"u-2","identifier":"SAC-732"}]},
					"relations":{"nodes":[]},"inverseRelations":{"nodes":[]}
				}}}`))
			case "uuid-held-leaf":
				_, _ = w.Write([]byte(`{"data":{"issue":{
					"id":"uuid-held-leaf","identifier":"SAC-732","title":"Blocked Leaf",
					"state":{"id":"st-todo","name":"Todo","type":"unstarted"},
					"team":{"id":"t1","key":"SAC","name":"Sachin"},
					"project":{"id":"p-stg","name":"hatchery-test"},
					"labels":{"nodes":[]},
					"children":{"nodes":[]},
					"relations":{"nodes":[]},
					"inverseRelations":{"nodes":[{
						"type":"blocks",
						"issue":{"id":"u-1","identifier":"SAC-731","title":"Wave 1","state":{"id":"st-ip","name":"In Progress","type":"started"}}
					}]}
				}}}`))
			case "uuid-grandchild":
				_, _ = w.Write([]byte(`{"data":{"issue":{
					"id":"uuid-grandchild","identifier":"SAC-742","title":"Grandchild Leaf",
					"state":{"id":"st-done","name":"Done","type":"completed"},
					"team":{"id":"t1","key":"SAC","name":"Sachin"},
					"project":{"id":"p-stg","name":"hatchery-test"},
					"parent":{"id":"uuid-mid-feature","identifier":"SAC-741","title":"Mid Feature","state":{"id":"st-todo","name":"Todo","type":"unstarted"}},
					"children":{"nodes":[]},"relations":{"nodes":[]},"inverseRelations":{"nodes":[]}
				}}}`))
			case "uuid-mid-feature":
				_, _ = w.Write([]byte(`{"data":{"issue":{
					"id":"uuid-mid-feature","identifier":"SAC-741","title":"Mid Feature",
					"state":{"id":"st-todo","name":"Todo","type":"unstarted"},
					"team":{"id":"t1","key":"SAC","name":"Sachin"},
					"project":{"id":"p-stg","name":"hatchery-test"},
					"parent":{"id":"uuid-top-epic","identifier":"SAC-740","title":"[Epic] Top","state":{"id":"st-ip","name":"In Progress","type":"started"}},
					"children":{"nodes":[{"id":"uuid-grandchild","identifier":"SAC-742"}]},
					"relations":{"nodes":[]},"inverseRelations":{"nodes":[]}
				}}}`))
			case "uuid-top-epic":
				_, _ = w.Write([]byte(`{"data":{"issue":{
					"id":"uuid-top-epic","identifier":"SAC-740","title":"[Epic] Top",
					"state":{"id":"st-ip","name":"In Progress","type":"started"},
					"team":{"id":"t1","key":"SAC","name":"Sachin"},
					"project":{"id":"p-stg","name":"hatchery-test"},
					"children":{"nodes":[{"id":"uuid-mid-feature","identifier":"SAC-741"}]},
					"relations":{"nodes":[]},"inverseRelations":{"nodes":[]}
				}}}`))
			default:
				_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
			}
		case strings.Contains(req.Query, "query TeamStates"):
			_, _ = w.Write([]byte(`{"data":{"team":{"states":{"nodes":[
				{"id":"st-backlog","name":"Backlog","type":"backlog"},
				{"id":"st-todo","name":"Todo","type":"unstarted"},
				{"id":"st-ip","name":"In Progress","type":"started"},
				{"id":"st-done","name":"Done","type":"completed"}
			]}}}}`))
		case strings.Contains(req.Query, "query IssueComments"):
			nodes := make([]map[string]any, 0, len(postedComments))
			for i, body := range postedComments {
				nodes = append(nodes, map[string]any{"id": fmt.Sprintf("c-%d", i+1), "body": body})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"issue": map[string]any{"comments": map[string]any{"nodes": nodes}}},
			})
		case strings.Contains(req.Query, "mutation CreateComment"):
			in, _ := req.Variables["input"].(map[string]any)
			body, _ := in["body"].(string)
			postedComments = append(postedComments, body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"commentCreate": map[string]any{
					"success": true,
					"comment": map[string]any{"id": "c-new", "body": body},
				}},
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer gqlSrv.Close()

	realClient, err := linear.NewClient(linear.ClientConfig{
		Endpoint:    gqlSrv.URL,
		TokenSource: staticTokenSource("test-linear-token"),
		HTTPClient:  gqlSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	prodDisp := &fakeDispatcher{runID: "prod-r"}
	stagingDisp := &fakeDispatcher{runID: "stg-r"}
	b, secret := newDualTenantEpicBridge(now, realClient, prodDisp, stagingDisp)
	h := b.handler()

	// 1. Feature container hydrated over real GraphQL -> epic-launch.
	rec := postSignedLinearWebhook(t, h, secret, map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data":             map[string]any{"id": "uuid-feat-container"},
	})
	if rec.Code != http.StatusOK || len(stagingDisp.triggeredEpicLaunches) != 1 || stagingDisp.triggeredEpicLaunches[0].IssueID != "SAC-730" {
		t.Fatalf("real client container launch failed: code=%d launches=%+v", rec.Code, stagingDisp.triggeredEpicLaunches)
	}

	// 2. Blocked leaf hydrated over real GraphQL twice -> 1 idempotent comment, 0 workflow triggers.
	for range 2 {
		rec = postSignedLinearWebhook(t, h, secret, map[string]any{
			"action":           "update",
			"type":             "Issue",
			"webhookTimestamp": now.UnixMilli(),
			"actor":            map[string]any{"id": "u-1", "type": "user"},
			"updatedFrom":      map[string]any{"stateId": "st-backlog"},
			"data":             map[string]any{"id": "uuid-held-leaf"},
		})
		if rec.Code != http.StatusOK || decodeWebhookResponse(t, rec).Action != string(linear.ActionHoldBlockedLeaf) {
			t.Fatalf("real client blocked leaf failed: code=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	if len(postedComments) != 1 {
		t.Fatalf("postedComments = %d, want 1", len(postedComments))
	}

	// 3. 2-level grandchild completed -> realClient.ResolveEpicRoot walks SAC-742 -> SAC-741 -> SAC-740!
	rec = postSignedLinearWebhook(t, h, secret, map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-ip"},
		"data":             map[string]any{"id": "uuid-grandchild"},
	})
	if rec.Code != http.StatusOK || len(stagingDisp.triggeredEpicReconciles) != 1 ||
		stagingDisp.triggeredEpicReconciles[0].EpicID != "SAC-740" {
		t.Fatalf("real client 2-level reconcile failed: code=%d reconciles=%+v", rec.Code, stagingDisp.triggeredEpicReconciles)
	}
}

func TestBridge_EpicErrorHandlingAndDefensiveBranches(t *testing.T) {
	now := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	lin := newFakeEpicLinearClient()
	prodDisp := &fakeDispatcher{runID: "prod-run"}
	stagingDisp := &fakeDispatcher{runID: "stg-run"}
	b, secret := newDualTenantEpicBridge(now, lin, prodDisp, stagingDisp)
	h := b.handler()

	lin.putIssue(linear.Issue{
		ID:         "uuid-epic-err",
		Identifier: "SAC-750",
		Title:      "[Epic] Error Path Test",
		ChildCount: 2,
		State:      linear.WorkflowState{ID: "st-ip", Name: "In Progress", Type: "started"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-polestr", Name: "polestr"},
	})
	lin.putIssue(linear.Issue{
		ID:         "uuid-child-err",
		Identifier: "SAC-751",
		Title:      "Completed Child",
		State:      linear.WorkflowState{ID: "st-done", Name: "Done", Type: "completed"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
		Parent:     &linear.RelatedIssue{ID: "uuid-epic-stg", Identifier: "SAC-760"},
	})
	lin.roots["SAC-751"] = &linear.Issue{
		ID:         "uuid-epic-stg",
		Identifier: "SAC-760",
		Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
	}

	epicLaunchPayload := map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data":             map[string]any{"id": "uuid-epic-err"},
	}
	reconcilePayload := map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-ip"},
		"data":             map[string]any{"id": "uuid-child-err"},
	}

	// 1. TriggerEpicLaunch dispatcher failure -> 502 Bad Gateway.
	prodDisp.err = errors.New("hatchet epic-launch down")
	rec := postSignedLinearWebhook(t, h, secret, epicLaunchPayload)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("TriggerEpicLaunch error status=%d, want 502", rec.Code)
	}
	prodDisp.err = nil

	// 2. TriggerEpicReconcile dispatcher failure -> 502 Bad Gateway.
	stagingDisp.err = errors.New("hatchet epic-reconcile down")
	rec = postSignedLinearWebhook(t, h, secret, reconcilePayload)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("TriggerEpicReconcile error status=%d, want 502", rec.Code)
	}
	stagingDisp.err = nil

	// 3. Staging fail-closed when stagingDispatcher is nil (zero prod leakage).
	b.stagingDispatcher = nil
	rec = postSignedLinearWebhook(t, h, secret, reconcilePayload)
	if rec.Code != http.StatusBadGateway || prodDisp.totalCalls() != 0 {
		t.Fatalf("nil stagingDispatcher reconcile: code=%d prodCalls=%d", rec.Code, prodDisp.totalCalls())
	}
	b.stagingDispatcher = stagingDisp

	// 4. Nil prod dispatcher fails closed with 502.
	b.dispatcher = nil
	rec = postSignedLinearWebhook(t, h, secret, epicLaunchPayload)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("nil prod dispatcher launch: code=%d, want 502", rec.Code)
	}
	b.dispatcher = prodDisp

	// 5. ResolveEpicRoot error -> 502 Bad Gateway.
	lin.rootErr = errors.New("linear graphql timeout")
	rec = postSignedLinearWebhook(t, h, secret, reconcilePayload)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("ResolveEpicRoot error status=%d, want 502", rec.Code)
	}
	lin.rootErr = nil

	// 6. Simple issueFetcher (without epicRootResolver): 1-level child still reconciles via Parent.Identifier,
	//    while external blocker without Parent is ignored cleanly.
	bSimple := &bridge{
		webhookSecret:     secret,
		router:            b.router,
		issues:            &fakeIssueFetcher{issue: lin.issues["UUID-CHILD-ERR"]},
		dispatcher:        prodDisp,
		stagingDispatcher: stagingDisp,
		now:               func() time.Time { return now },
	}
	rec = postSignedLinearWebhook(t, bSimple.handler(), secret, reconcilePayload)
	if rec.Code != http.StatusOK || len(stagingDisp.triggeredEpicReconciles) != 1 ||
		stagingDisp.triggeredEpicReconciles[0].EpicID != "SAC-760" {
		t.Fatalf("simple fetcher 1-level reconcile failed: code=%d reconciles=%+v", rec.Code, stagingDisp.triggeredEpicReconciles)
	}
	bSimple.issues = &fakeIssueFetcher{
		issue: linear.Issue{
			ID:         "uuid-ext-only",
			Identifier: "SAC-770",
			State:      linear.WorkflowState{ID: "st-done", Name: "Done", Type: "completed"},
			Team:       linear.Team{ID: "t1", Key: "SAC"},
			Project:    &linear.Project{ID: "p-stg", Name: "hatchery-test"},
			Blocks:     []linear.RelatedIssue{{ID: "u-1", Identifier: "SAC-771"}},
		},
	}
	rec = postSignedLinearWebhook(t, bSimple.handler(), secret, map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-ip"},
		"data":             map[string]any{"id": "uuid-ext-only"},
	})
	if rec.Code != http.StatusOK || decodeWebhookResponse(t, rec).Status != "ignored" {
		t.Fatalf("simple fetcher external blocker without resolver should ignore: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 7. Comment list/create transient errors on blocked leaf hold log & still respond 200 OK without triggering workflows.
	lin.putIssue(linear.Issue{
		ID:         "uuid-blocked-err",
		Identifier: "SAC-780",
		State:      linear.WorkflowState{ID: "st-todo", Name: "Todo", Type: "unstarted"},
		Team:       linear.Team{ID: "t1", Key: "SAC"},
		Project:    &linear.Project{ID: "p-polestr", Name: "polestr"},
		BlockedBy:  []linear.RelatedIssue{{ID: "u-1", Identifier: "SAC-781", State: linear.WorkflowState{Name: "Todo", Type: "unstarted"}}},
	})
	blockedPayload := map[string]any{
		"action":           "update",
		"type":             "Issue",
		"webhookTimestamp": now.UnixMilli(),
		"actor":            map[string]any{"id": "u-1", "type": "user"},
		"updatedFrom":      map[string]any{"stateId": "st-backlog"},
		"data":             map[string]any{"id": "uuid-blocked-err"},
	}
	lin.listCommErr = errors.New("transient comments error")
	rec = postSignedLinearWebhook(t, h, secret, blockedPayload)
	if rec.Code != http.StatusOK || decodeWebhookResponse(t, rec).Action != string(linear.ActionHoldBlockedLeaf) {
		t.Fatalf("listCommErr hold status=%d body=%s", rec.Code, rec.Body.String())
	}
	lin.listCommErr = nil
	lin.createCommErr = errors.New("transient create comment error")
	rec = postSignedLinearWebhook(t, h, secret, blockedPayload)
	if rec.Code != http.StatusOK || decodeWebhookResponse(t, rec).Action != string(linear.ActionHoldBlockedLeaf) {
		t.Fatalf("createCommErr hold status=%d body=%s", rec.Code, rec.Body.String())
	}
	lin.createCommErr = nil

	// 8. Direct helper & dispatch defensive checks.
	if _, _, ok := formatBlockedLeafHoldComment(linear.BlockedLeafHoldPayload{}); ok {
		t.Fatal("expected formatBlockedLeafHoldComment(empty) = false")
	}
	if _, _, ok := formatBlockedLeafHoldComment(linear.BlockedLeafHoldPayload{IssueID: "SAC-1", BlockerIDs: []string{"  "}}); ok {
		t.Fatal("expected formatBlockedLeafHoldComment(empty blockers) = false")
	}
	for _, act := range []linear.ClassifiedAction{
		{Kind: linear.ActionTriggerFlow},
		{Kind: linear.ActionTriggerBugFlow},
		{Kind: linear.ActionTriggerEpicLaunch},
		{Kind: linear.ActionHumanResponse},
	} {
		w := httptest.NewRecorder()
		b.dispatch(context.Background(), w, act)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("dispatch(%s nil payload) status=%d, want 400", act.Kind, w.Code)
		}
	}
	for _, act := range []linear.ClassifiedAction{
		{Kind: linear.ActionTriggerEpicReconcile},
		{Kind: "unknown_kind"},
	} {
		w := httptest.NewRecorder()
		b.dispatch(context.Background(), w, act)
		if w.Code != http.StatusOK || decodeWebhookResponse(t, w).Status != "ignored" {
			t.Fatalf("dispatch(%s) status=%d body=%s, want 200 ignored", act.Kind, w.Code, w.Body.String())
		}
	}

	// 9. mergeIssueData & resolveRootProjectScope edge cases.
	merged := mergeIssueData(
		linear.WebhookIssueData{
			ID:         "u-1",
			Identifier: "SAC-1",
			State:      &linear.WorkflowState{Name: "Done"},
			Parent:     &linear.RelatedIssue{ID: "u-p"},
			BlockedBy:  []linear.RelatedIssue{{ID: "u-b"}},
		},
		linear.Issue{
			ID:         "u-1",
			Identifier: "SAC-1",
			State:      linear.WorkflowState{Name: "Done", Type: "completed"},
			Parent: &linear.RelatedIssue{
				ID:         "u-p",
				Identifier: "SAC-0",
				Title:      "Parent",
				State:      linear.WorkflowState{ID: "st-ip", Name: "In Progress", Type: "started"},
				Labels:     []linear.IssueLabel{{Name: "Epic"}},
			},
			BlockedBy: []linear.RelatedIssue{
				{ID: "u-b", Identifier: "SAC-2", State: linear.WorkflowState{Name: "Todo", Type: "unstarted"}},
			},
		},
	)
	if merged.State.Type != "completed" || merged.Parent.Identifier != "SAC-0" || merged.Parent.State.Name != "In Progress" ||
		len(merged.Parent.Labels) != 1 || merged.BlockedBy[0].Identifier != "SAC-2" {
		t.Fatalf("unexpected merged issue data: %+v parent=%+v", merged, merged.Parent)
	}

	bNames := &bridge{
		router: linear.RouterConfig{
			TeamKeys:     []string{"SAC"},
			ProjectNames: []string{"hatchery-test"},
			DefaultRepo:  "sachin/hatchery-test",
		},
	}
	if _, _, _, ok := bNames.resolveRootProjectScope(linear.Issue{
		Team:    linear.Team{Key: "OTHER"},
		Project: &linear.Project{Name: "hatchery-test"},
	}, "", "", linear.EnvProd); ok {
		t.Fatal("expected out-of-scope team to return false")
	}
	if proj, repo, env, ok := bNames.resolveRootProjectScope(linear.Issue{
		Team:    linear.Team{Key: "SAC"},
		Project: &linear.Project{Name: "hatchery-test"},
	}, "", "", linear.EnvProd); !ok || proj != "hatchery-test" || repo != "sachin/hatchery-test" || env != linear.EnvProd {
		t.Fatalf("unexpected ProjectNames root scope: (%q, %q, %q, %v)", proj, repo, env, ok)
	}
	if _, _, _, ok := b.resolveRootProjectScope(linear.Issue{
		Project: &linear.Project{Name: "untracked-proj"},
	}, "", "", linear.EnvProd); ok {
		t.Fatal("expected untracked root project to return false")
	}
}
