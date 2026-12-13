package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hatchery/internal/feedback"
	"hatchery/internal/forge"
	"hatchery/internal/linear"
)

func TestDrainEndpoints_LoopbackOnlyAndLifecycle(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	statePath := filepath.Join(t.TempDir(), "drain-state.json")
	store, err := newDrainStore(statePath, func() time.Time { return now })
	if err != nil {
		t.Fatalf("newDrainStore: %v", err)
	}

	prodDisp := &fakeDispatcher{runID: "run-prod-flushed"}
	stgDisp := &fakeDispatcher{runID: "run-stg-live"}
	b := &bridge{
		dispatcher:        prodDisp,
		stagingDispatcher: stgDisp,
		drain:             store,
		router: linear.RouterConfig{
			Projects: map[string]linear.ProjectConfig{
				"polestr":       {Repo: "sachin/polestr", Env: "prod"},
				"hatchery-test": {Repo: "sachin/hatchery-test", Env: "staging"},
			},
		},
	}
	h := b.handler()

	// 1. Non-loopback requests are rejected fail-closed with 403.
	extReq := httptest.NewRequest(http.MethodPost, "/internal/drain", strings.NewReader(`{"reason":"upgrade"}`))
	extReq.RemoteAddr = "203.0.113.42:54321"
	extRec := httptest.NewRecorder()
	h.ServeHTTP(extRec, extReq)
	if extRec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback POST /internal/drain = %d, want 403", extRec.Code)
	}

	// 2. Arm drain over loopback IPv4 & verify GET over IPv6 loopback.
	armReq := httptest.NewRequest(http.MethodPost, "/internal/drain", strings.NewReader(`{"reason":"Promote b6c6382"}`))
	armReq.RemoteAddr = "127.0.0.1:41000"
	armRec := httptest.NewRecorder()
	h.ServeHTTP(armRec, armReq)
	if armRec.Code != http.StatusOK {
		t.Fatalf("POST /internal/drain = %d (%s)", armRec.Code, armRec.Body.String())
	}

	getReq := httptest.NewRequest(http.MethodGet, "/internal/drain", http.NoBody)
	getReq.RemoteAddr = "[::1]:41001"
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /internal/drain = %d", getRec.Code)
	}
	var st drainStatusResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !st.Draining || st.Reason != "Promote b6c6382" || st.HeldCount != 0 {
		t.Fatalf("unexpected drain status: %+v", st)
	}

	// 3. While draining: Prod dev-flow, bug-flow, epic-launch, epic-reconcile (coalescing BlockedIDs), and feedback-flow hold.
	dispatchAction := func(action linear.ClassifiedAction, extra ...epicReconcileTarget) webhookResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		b.dispatch(t.Context(), rec, action, extra...)
		var out webhookResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode webhookResponse: %v", err)
		}
		return out
	}

	if resp := dispatchAction(linear.ClassifiedAction{
		Kind:    linear.ActionTriggerFlow,
		Env:     "prod",
		Reason:  "Todo",
		Trigger: &linear.TriggerPayload{IssueID: "SAC-351", Title: "Slice 2.3 v1", Repo: "sachin/polestr"},
	}); resp.Status != "queued_for_drain" {
		t.Fatalf("prod dev-flow during drain = %+v, want queued_for_drain", resp)
	}
	// Duplicate issue updates payload in place without growing queue count.
	if resp := dispatchAction(linear.ClassifiedAction{
		Kind:    linear.ActionTriggerFlow,
		Env:     "prod",
		Reason:  "Todo updated",
		Trigger: &linear.TriggerPayload{IssueID: "sac-351", Title: "Slice 2.3 v2", Repo: "sachin/polestr"},
	}); resp.Status != "queued_for_drain" {
		t.Fatalf("duplicate prod dev-flow = %+v", resp)
	}

	if resp := dispatchAction(linear.ClassifiedAction{
		Kind:    linear.ActionTriggerBugFlow,
		Env:     "prod",
		Trigger: &linear.TriggerPayload{IssueID: "SAC-399", Repo: "sachin/polestr"},
	}); resp.Status != "queued_for_drain" {
		t.Fatalf("prod bug-flow = %+v", resp)
	}

	if resp := dispatchAction(linear.ClassifiedAction{
		Kind:    linear.ActionTriggerEpicLaunch,
		Env:     "prod",
		Trigger: &linear.TriggerPayload{IssueID: "SAC-400", Repo: "sachin/polestr"},
	}); resp.Status != "queued_for_drain" {
		t.Fatalf("prod epic-launch = %+v", resp)
	}

	// Two children completing in the same epic coalesce their BlockedIDs into one epic-reconcile entry.
	if resp := dispatchAction(linear.ClassifiedAction{
		Kind:          linear.ActionTriggerEpicReconcile,
		Env:           "prod",
		EpicReconcile: &linear.EpicReconcilePayload{EpicID: "SAC-331", BlockedIDs: []string{"SAC-351"}, Trigger: "SAC-350 Done"},
	}); resp.Status != "queued_for_drain" {
		t.Fatalf("prod epic-reconcile #1 = %+v", resp)
	}
	if resp := dispatchAction(linear.ClassifiedAction{
		Kind:          linear.ActionTriggerEpicReconcile,
		Env:           "prod",
		EpicReconcile: &linear.EpicReconcilePayload{EpicID: "sac-331", BlockedIDs: []string{"SAC-351", "SAC-352"}, Trigger: "SAC-350b Done"},
	}); resp.Status != "queued_for_drain" {
		t.Fatalf("prod epic-reconcile #2 = %+v", resp)
	}

	// Prod feedback-flow also holds.
	fbRec := httptest.NewRecorder()
	b.triggerFeedbackFlow(t.Context(), fbRec, "polestr", "testflight", "prod", feedback.ClassifiedWebhook{
		Action:  feedback.ActionTrigger,
		Reason:  "screenshot",
		Trigger: &feedback.TriggerPayload{Project: "polestr", SubmissionID: "sub-1"},
	})
	if !strings.Contains(fbRec.Body.String(), "queued_for_drain") {
		t.Fatalf("prod feedback during drain = %s", fbRec.Body.String())
	}

	// 4. Staging dev-flow, Prod human responses, and Prod Forgejo PR/CI events pass through unblocked!
	if resp := dispatchAction(linear.ClassifiedAction{
		Kind:    linear.ActionTriggerFlow,
		Env:     "staging",
		Trigger: &linear.TriggerPayload{IssueID: "SAC-900", Repo: "sachin/hatchery-test"},
	}); resp.Status != "ok" || len(stgDisp.triggered) != 1 {
		t.Fatalf("staging dev-flow should not hold during prod drain: resp=%+v triggered=%d", resp, len(stgDisp.triggered))
	}
	if resp := dispatchAction(linear.ClassifiedAction{
		Kind:          linear.ActionHumanResponse,
		Env:           "prod",
		HumanResponse: &linear.HumanResponsePayload{IssueID: "SAC-350", Action: "resume", Gate: "auth"},
	}); resp.Status != "ok" || len(prodDisp.pushed) != 1 {
		t.Fatalf("prod human response should pass through during drain: %+v", resp)
	}
	fgRec := httptest.NewRecorder()
	b.dispatchForge(t.Context(), fgRec, forgeRepoMatch{repo: "sachin/polestr", env: "prod", tracked: true}, forge.ClassifiedWebhook{
		Kind:    forge.WebhookActionPREvent,
		PREvent: &forge.PRWebhookEvent{Repo: "sachin/polestr", PRNumber: 20, Action: "approved"},
	})
	if fgRec.Code != http.StatusOK || len(prodDisp.forgePREvts) != 1 {
		t.Fatalf("prod Forge PR event should pass through during drain: code=%d evts=%d", fgRec.Code, len(prodDisp.forgePREvts))
	}
	if len(prodDisp.triggered) != 0 || len(prodDisp.triggeredEpicReconciles) != 0 {
		t.Fatalf("expected 0 prod workflow launches while draining, got dev=%d rec=%d", len(prodDisp.triggered), len(prodDisp.triggeredEpicReconciles))
	}

	// 5. Simulate process restart: reload drain-state.json from disk and verify all 5 deduplicated items persisted.
	reloadedStore, err := newDrainStore(statePath, func() time.Time { return now })
	if err != nil {
		t.Fatalf("reload newDrainStore: %v", err)
	}
	if got := reloadedStore.status(); !got.Draining || got.HeldCount != 5 {
		t.Fatalf("reloaded drain status = %+v, want draining=true held_count=5", got)
	}
	b.drain = reloadedStore

	// 6. Transient Hatchet error during release retains remaining items for idempotent retry.
	prodDisp.err = errors.New("hatchet temporarily restarting")
	relFailReq := httptest.NewRequest(http.MethodPost, "/internal/drain/release", bytes.NewReader(nil))
	relFailReq.RemoteAddr = "127.0.0.1:41002"
	relFailRec := httptest.NewRecorder()
	h.ServeHTTP(relFailRec, relFailReq)
	if relFailRec.Code != http.StatusBadGateway {
		t.Fatalf("release during transient error = %d, want 502", relFailRec.Code)
	}
	if got := reloadedStore.status(); got.Draining || got.HeldCount != 5 {
		t.Fatalf("after failed flush: draining=%v held=%d, want false / 5 retained", got.Draining, got.HeldCount)
	}

	// 7. Retry release once Hatchet is healthy -> flushes all 5 held triggers and clears queue.
	prodDisp.err = nil
	relOKReq := httptest.NewRequest(http.MethodPost, "/internal/drain/release", http.NoBody)
	relOKReq.RemoteAddr = "127.0.0.1:41003"
	relOKRec := httptest.NewRecorder()
	h.ServeHTTP(relOKRec, relOKReq)
	if relOKRec.Code != http.StatusOK {
		t.Fatalf("retry release = %d (%s)", relOKRec.Code, relOKRec.Body.String())
	}
	var relResp drainReleaseResponse
	if err := json.Unmarshal(relOKRec.Body.Bytes(), &relResp); err != nil {
		t.Fatalf("decode release response: %v", err)
	}
	if relResp.Flushed != 5 || relResp.Remaining != 0 {
		t.Fatalf("release response = %+v, want flushed=5 remaining=0", relResp)
	}
	if len(prodDisp.triggered) != 1 || prodDisp.triggered[0].Title != "Slice 2.3 v2" {
		t.Fatalf("flushed dev-flow = %+v", prodDisp.triggered)
	}
	if len(prodDisp.triggeredBugs) != 1 || len(prodDisp.triggeredEpicLaunches) != 1 || len(prodDisp.triggeredFeedback) != 1 {
		t.Fatalf("expected 1 bug, 1 epic-launch, 1 feedback flushed")
	}
	if len(prodDisp.triggeredEpicReconciles) != 1 || !slices.Equal(prodDisp.triggeredEpicReconciles[0].BlockedIDs, []string{"SAC-351", "SAC-352"}) {
		t.Fatalf("coalesced epic-reconcile = %+v", prodDisp.triggeredEpicReconciles)
	}
}

func TestDrainStatePathAndStartupPendingFlush(t *testing.T) {
	t.Setenv("HATCHERY_DRAIN_STATE_FILE", "/custom/drain.json")
	if got := resolveDefaultDrainStatePath(); got != "/custom/drain.json" {
		t.Fatalf("HATCHERY_DRAIN_STATE_FILE path = %q", got)
	}
	t.Setenv("HATCHERY_DRAIN_STATE_FILE", "")
	t.Setenv("STATE_DIRECTORY", "/var/lib/hry-lin:/extra")
	if got := resolveDefaultDrainStatePath(); got != "/var/lib/hry-lin/drain-state.json" {
		t.Fatalf("STATE_DIRECTORY path = %q", got)
	}
	t.Setenv("STATE_DIRECTORY", "")
	if got := resolveDefaultDrainStatePath(); got != "/var/lib/hatchery-linear/drain-state.json" {
		t.Fatalf("default path = %q", got)
	}

	statePath := filepath.Join(t.TempDir(), "drain-state.json")
	store, err := newDrainStore(statePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.arm("test")
	_, _, _ = store.holdIfDraining("prod", heldTrigger{
		Key:     "dev-flow:SAC-900",
		Kind:    heldDevFlow,
		Trigger: &linear.TriggerPayload{IssueID: "SAC-900", Repo: "sachin/polestr"},
	})
	items, err := store.releaseAndPopAll()
	if err != nil || len(items) != 1 {
		t.Fatalf("releaseAndPopAll = (%d, %v)", len(items), err)
	}
	// Simulate crash before flush finished: put items back while Draining=false.
	if err := store.replaceHeldAfterFlush(items); err != nil {
		t.Fatal(err)
	}
	if !store.hasPendingUnlockedFlush() {
		t.Fatal("expected hasPendingUnlockedFlush=true")
	}

	disp := &fakeDispatcher{}
	b := &bridge{dispatcher: disp, drain: store}
	b.startPendingDrainFlush(t.Context())
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if !store.hasPendingUnlockedFlush() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(disp.triggered) != 1 || store.hasPendingUnlockedFlush() {
		t.Fatalf("expected startup pending flush to dispatch 1 item, got %d", len(disp.triggered))
	}

	// Verify GET /internal/drain over loopback and 400 on malformed JSON arm body.
	h := b.handler()
	getReq := httptest.NewRequest(http.MethodGet, "/internal/drain", http.NoBody)
	getReq.RemoteAddr = "[::1]:54321"
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("IPv6 loopback GET /internal/drain = %d", getRec.Code)
	}

	badArmReq := httptest.NewRequest(http.MethodPost, "/internal/drain", bytes.NewBufferString("{bad"))
	badArmReq.RemoteAddr = "127.0.0.1:54321"
	badArmRec := httptest.NewRecorder()
	h.ServeHTTP(badArmRec, badArmReq)
	if badArmRec.Code != http.StatusBadRequest {
		t.Fatalf("malformed POST /internal/drain = %d, want 400", badArmRec.Code)
	}
}
