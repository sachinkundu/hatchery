package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"hatchery/internal/feedback"
	"hatchery/internal/linear"
)

const (
	defaultDrainStateDir  = "/var/lib/hatchery-linear"
	defaultDrainStateFile = "drain-state.json"
	maxDrainBodyBytes     = 16 << 10
)

type heldTriggerKind string

const (
	heldDevFlow       heldTriggerKind = "dev-flow"
	heldBugFlow       heldTriggerKind = "bug-flow"
	heldEpicLaunch    heldTriggerKind = "epic-launch"
	heldEpicReconcile heldTriggerKind = "epic-reconcile"
	heldFeedbackFlow  heldTriggerKind = "feedback-flow"
)

type heldTrigger struct {
	Key           string                       `json:"key"`
	Kind          heldTriggerKind              `json:"kind"`
	Reason        string                       `json:"reason,omitempty"`
	HeldAt        time.Time                    `json:"held_at"`
	Trigger       *linear.TriggerPayload       `json:"trigger,omitempty"`
	EpicReconcile *linear.EpicReconcilePayload `json:"epic_reconcile,omitempty"`
	Feedback      *feedback.TriggerPayload     `json:"feedback,omitempty"`
}

type drainState struct {
	Draining bool          `json:"draining"`
	Reason   string        `json:"reason,omitempty"`
	ArmedAt  time.Time     `json:"armed_at,omitzero"`
	Held     []heldTrigger `json:"held,omitempty"`
}

type drainStatusResponse struct {
	Status    string     `json:"status"`
	Draining  bool       `json:"draining"`
	Reason    string     `json:"reason,omitempty"`
	ArmedAt   *time.Time `json:"armed_at,omitempty"`
	HeldCount int        `json:"held_count"`
	HeldKeys  []string   `json:"held_keys,omitempty"`
}

type drainArmRequest struct {
	Reason string `json:"reason"`
}

type drainReleaseResponse struct {
	Status    string   `json:"status"`
	Flushed   int      `json:"flushed"`
	Remaining int      `json:"remaining"`
	RunIDs    []string `json:"run_ids,omitempty"`
	Error     string   `json:"error,omitempty"`
}

type drainStore struct {
	mu    sync.Mutex
	path  string
	nowFn func() time.Time
	state drainState
}

func resolveDefaultDrainStatePath() string {
	if explicit := strings.TrimSpace(os.Getenv("HATCHERY_DRAIN_STATE_FILE")); explicit != "" {
		return explicit
	}
	if stateDir := strings.TrimSpace(os.Getenv("STATE_DIRECTORY")); stateDir != "" {
		first, _, _ := strings.Cut(stateDir, ":")
		if strings.TrimSpace(first) != "" {
			return filepath.Join(strings.TrimSpace(first), defaultDrainStateFile)
		}
	}
	return filepath.Join(defaultDrainStateDir, defaultDrainStateFile)
}

func newDrainStore(path string, nowFn func() time.Time) (*drainStore, error) {
	s := &drainStore{
		path:  strings.TrimSpace(path),
		nowFn: nowFn,
	}
	if s.path == "" {
		return s, nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("read drain state %s: %w", s.path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return nil, fmt.Errorf("parse drain state %s: %w", s.path, err)
	}
	return s, nil
}

func (s *drainStore) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (s *drainStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create drain state dir %s: %w", dir, err)
	}
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode drain state: %w", err)
	}
	raw = append(raw, '\n')
	tmp := fmt.Sprintf("%s.tmp.%d", s.path, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write drain state temp file: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit drain state %s: %w", s.path, err)
	}
	return nil
}

func (s *drainStore) status() drainStatusResponse {
	if s == nil {
		return drainStatusResponse{Status: "ok"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *drainStore) statusLocked() drainStatusResponse {
	resp := drainStatusResponse{
		Status:    "ok",
		Draining:  s.state.Draining,
		Reason:    s.state.Reason,
		HeldCount: len(s.state.Held),
	}
	if s.state.Draining && !s.state.ArmedAt.IsZero() {
		ts := s.state.ArmedAt.UTC()
		resp.ArmedAt = &ts
	}
	if len(s.state.Held) > 0 {
		resp.HeldKeys = make([]string, 0, len(s.state.Held))
		for _, item := range s.state.Held {
			resp.HeldKeys = append(resp.HeldKeys, item.Key)
		}
	}
	return resp
}

func (s *drainStore) arm(reason string) (drainStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	prev := s.state
	if !s.state.Draining {
		s.state.Draining = true
		s.state.ArmedAt = s.now()
	}
	if trimmed := strings.TrimSpace(reason); trimmed != "" {
		s.state.Reason = trimmed
	} else if s.state.Reason == "" {
		s.state.Reason = "Draining for production promotion"
	}
	if err := s.persistLocked(); err != nil {
		s.state = prev
		return drainStatusResponse{}, err
	}
	return s.statusLocked(), nil
}

func (s *drainStore) holdIfDraining(env string, item heldTrigger) (bool, int, error) {
	if s == nil || normalizeEnvLabel(env) != linear.EnvProd {
		return false, 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.state.Draining {
		return false, 0, nil
	}

	prevHeld := append([]heldTrigger(nil), s.state.Held...)
	item.HeldAt = s.now()
	s.upsertHeldLocked(item)
	if err := s.persistLocked(); err != nil {
		s.state.Held = prevHeld
		return false, 0, err
	}
	return true, len(s.state.Held), nil
}

func (s *drainStore) upsertHeldLocked(incoming heldTrigger) {
	for i := range s.state.Held {
		if !strings.EqualFold(s.state.Held[i].Key, incoming.Key) {
			continue
		}
		if incoming.Kind == heldEpicReconcile && s.state.Held[i].EpicReconcile != nil && incoming.EpicReconcile != nil {
			merged := *s.state.Held[i].EpicReconcile
			for _, b := range incoming.EpicReconcile.BlockedIDs {
				if strings.TrimSpace(b) != "" && !containsIdentifierCI(merged.BlockedIDs, b) {
					merged.BlockedIDs = append(merged.BlockedIDs, strings.TrimSpace(b))
				}
			}
			merged.Trigger = cmp.Or(strings.TrimSpace(incoming.EpicReconcile.Trigger), merged.Trigger)
			merged.Project = cmp.Or(strings.TrimSpace(incoming.EpicReconcile.Project), merged.Project)
			merged.Repo = cmp.Or(strings.TrimSpace(incoming.EpicReconcile.Repo), merged.Repo)
			incoming.EpicReconcile = &merged
		}
		incoming.HeldAt = s.state.Held[i].HeldAt
		s.state.Held[i] = incoming
		return
	}
	s.state.Held = append(s.state.Held, incoming)
}

func (s *drainStore) releaseAndPopAll() ([]heldTrigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	prev := s.state
	items := append([]heldTrigger(nil), s.state.Held...)
	s.state.Draining = false
	s.state.Reason = ""
	s.state.ArmedAt = time.Time{}
	if err := s.persistLocked(); err != nil {
		s.state = prev
		return nil, err
	}
	return items, nil
}

func (s *drainStore) replaceHeldAfterFlush(remaining []heldTrigger) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Held = remaining
	return s.persistLocked()
}

func (s *drainStore) hasPendingUnlockedFlush() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.state.Draining && len(s.state.Held) > 0
}

func isLoopbackRequest(r *http.Request) bool {
	raw := strings.TrimSpace(r.RemoteAddr)
	if raw == "" {
		return false
	}
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func requireLoopback(w http.ResponseWriter, r *http.Request) bool {
	if !isLoopbackRequest(r) {
		writeJSON(w, http.StatusForbidden, webhookResponse{
			Status: "error",
			Reason: "drain control endpoints require loopback access",
		})
		return false
	}
	return true
}

func (b *bridge) ensureDrainStore() *drainStore {
	if b.drain != nil {
		return b.drain
	}
	return nil
}

func writeDrainJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (b *bridge) handleGetDrain(w http.ResponseWriter, r *http.Request) {
	if !requireLoopback(w, r) {
		return
	}
	writeDrainJSON(w, http.StatusOK, b.ensureDrainStore().status())
}

func (b *bridge) handleArmDrain(w http.ResponseWriter, r *http.Request) {
	if !requireLoopback(w, r) {
		return
	}
	store := b.ensureDrainStore()
	if store == nil {
		writeJSON(w, http.StatusServiceUnavailable, webhookResponse{Status: "error", Reason: "drain store is not configured"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDrainBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, webhookResponse{Status: "error", Reason: "payload too large"})
		return
	}
	var req drainArmRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if decErr := dec.Decode(&req); decErr != nil {
			writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Reason: "invalid JSON payload"})
			return
		}
	}
	resp, err := store.arm(req.Reason)
	if err != nil {
		log.Printf("arm production drain failed: %v", err)
		writeJSON(w, http.StatusInternalServerError, webhookResponse{Status: "error", Reason: "failed to persist drain state"})
		return
	}
	log.Printf("production promotion drain armed (reason=%q held=%d)", sanitizeLogValue(resp.Reason), resp.HeldCount)
	writeDrainJSON(w, http.StatusOK, resp)
}

func (b *bridge) handleReleaseDrain(w http.ResponseWriter, r *http.Request) {
	if !requireLoopback(w, r) {
		return
	}
	resp, code := b.releaseAndFlushDrain(r.Context())
	writeDrainJSON(w, code, resp)
}

func (b *bridge) releaseAndFlushDrain(ctx context.Context) (drainReleaseResponse, int) {
	store := b.ensureDrainStore()
	if store == nil {
		return drainReleaseResponse{Status: "ok"}, http.StatusOK
	}
	items, err := store.releaseAndPopAll()
	if err != nil {
		log.Printf("release production drain failed: %v", err)
		return drainReleaseResponse{Status: "error", Error: err.Error()}, http.StatusInternalServerError
	}
	if len(items) == 0 {
		log.Printf("production promotion drain released (0 held triggers)")
		return drainReleaseResponse{Status: "ok"}, http.StatusOK
	}
	disp, dispErr := b.dispatcherForEnv(linear.EnvProd)
	if dispErr != nil {
		_ = store.replaceHeldAfterFlush(items)
		return drainReleaseResponse{
			Status:    "error",
			Remaining: len(items),
			Error:     dispErr.Error(),
		}, http.StatusBadGateway
	}

	var (
		flushed   int
		runIDs    []string
		remaining []heldTrigger
		firstErr  error
	)
	for _, item := range items {
		runID, trigErr := executeHeldTrigger(ctx, disp, item)
		if trigErr != nil {
			log.Printf("drain flush failed for %s: %v", sanitizeLogValue(item.Key), trigErr)
			if firstErr == nil {
				firstErr = trigErr
			}
			remaining = append(remaining, item)
			continue
		}
		flushed++
		if runID != "" {
			runIDs = append(runIDs, runID)
		}
		log.Printf("drain flushed %s -> run=%s", sanitizeLogValue(item.Key), sanitizeLogValue(runID))
	}
	if err := store.replaceHeldAfterFlush(remaining); err != nil {
		log.Printf("persist post-flush drain state failed: %v", err)
	}
	if firstErr != nil {
		return drainReleaseResponse{
			Status:    "partial_error",
			Flushed:   flushed,
			Remaining: len(remaining),
			RunIDs:    runIDs,
			Error:     firstErr.Error(),
		}, http.StatusBadGateway
	}
	log.Printf("production promotion drain released and flushed %d held trigger(s)", flushed)
	return drainReleaseResponse{
		Status:    "ok",
		Flushed:   flushed,
		Remaining: 0,
		RunIDs:    runIDs,
	}, http.StatusOK
}

func executeHeldTrigger(ctx context.Context, disp hatchetDispatcher, item heldTrigger) (string, error) {
	switch item.Kind {
	case heldDevFlow:
		if item.Trigger == nil {
			return "", nil
		}
		return disp.TriggerDevFlow(ctx, *item.Trigger)
	case heldBugFlow:
		if item.Trigger == nil {
			return "", nil
		}
		return disp.TriggerBugFlow(ctx, *item.Trigger)
	case heldEpicLaunch:
		if item.Trigger == nil {
			return "", nil
		}
		return disp.TriggerEpicLaunch(ctx, *item.Trigger)
	case heldEpicReconcile:
		if item.EpicReconcile == nil {
			return "", nil
		}
		return disp.TriggerEpicReconcile(ctx, *item.EpicReconcile)
	case heldFeedbackFlow:
		if item.Feedback == nil {
			return "", nil
		}
		return disp.TriggerFeedbackFlow(ctx, *item.Feedback)
	default:
		return "", nil
	}
}

func (b *bridge) tryHoldTriggerForDrain(w http.ResponseWriter, env string, actionKind string, item heldTrigger) bool {
	held, count, err := b.ensureDrainStore().holdIfDraining(env, item)
	if err != nil {
		log.Printf("drain hold persist error (%s): %v", sanitizeLogValue(item.Key), err)
		return false
	}
	if !held {
		return false
	}
	log.Printf("held %s during production promotion drain (key=%s queued=%d)",
		sanitizeLogValue(actionKind), sanitizeLogValue(item.Key), count)
	writeJSON(w, http.StatusOK, webhookResponse{
		Status: "queued_for_drain",
		Action: actionKind,
		Reason: "held while draining for production promotion",
	})
	return true
}
