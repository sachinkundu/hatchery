package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestPRStateStore_RecordPersistAndLoopbackEndpoint(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	stateFile := filepath.Join(t.TempDir(), "pr-states.json")
	store, err := newPRStateStore(stateFile, func() time.Time { return now })
	if err != nil {
		t.Fatalf("newPRStateStore: %v", err)
	}

	b := &bridge{prStates: store}
	b.recordPRStateFromWebhook("sachin/polestr", []byte(`{"action":"opened","number":21,"pull_request":{"number":21,"state":"open","merged":false}}`))
	if got := store.get("sachin/polestr", 21); got != "open" {
		t.Fatalf("state after opened = %q, want open", got)
	}

	b.recordPRStateFromWebhook("sachin/polestr", []byte(`{"action":"closed","number":21,"pull_request":{"number":21,"state":"closed","merged":true}}`))
	if got := store.get("sachin/polestr", 21); got != "merged" {
		t.Fatalf("state after merged = %q, want merged", got)
	}

	// Reload from disk to verify persistence.
	reloaded, err := newPRStateStore(stateFile, func() time.Time { return now })
	if err != nil {
		t.Fatalf("reload newPRStateStore: %v", err)
	}
	if got := reloaded.get("SACHIN/POLESTR", 21); got != "merged" {
		t.Fatalf("reloaded state = %q, want merged", got)
	}
	b.prStates = reloaded

	h := b.handler()

	// Non-loopback rejected with 403.
	extReq := httptest.NewRequest(http.MethodGet, "/internal/pr-state?repo=sachin/polestr&number=21", http.NoBody)
	extReq.RemoteAddr = "100.64.0.5:41234"
	extRec := httptest.NewRecorder()
	h.ServeHTTP(extRec, extReq)
	if extRec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback GET /internal/pr-state = %d, want 403", extRec.Code)
	}

	// Loopback returns merged state.
	okReq := httptest.NewRequest(http.MethodGet, "/internal/pr-state?repo=sachin/polestr&number=21", http.NoBody)
	okReq.RemoteAddr = "127.0.0.1:51234"
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("loopback GET /internal/pr-state = %d, want 200", okRec.Code)
	}
	var resp prStateResponse
	if err := json.NewDecoder(okRec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.State != "merged" || resp.Number != 21 || resp.Repo != "sachin/polestr" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Bad params -> 400.
	badReq := httptest.NewRequest(http.MethodGet, "/internal/pr-state?repo=sachin/polestr&number=0", http.NoBody)
	badReq.RemoteAddr = "127.0.0.1:51234"
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("bad number GET /internal/pr-state = %d, want 400", badRec.Code)
	}
}
