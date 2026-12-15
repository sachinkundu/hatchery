package main

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultPRStateFile = "pr-states.json"
	maxTrackedPRStates = 500
)

type prStateEntry struct {
	State     string    `json:"state"`
	UpdatedAt time.Time `json:"updated_at"`
}

type prStateResponse struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	State  string `json:"state"`
}

type prStateStore struct {
	mu      sync.Mutex
	path    string
	nowFn   func() time.Time
	entries map[string]prStateEntry
}

func initBridgeStores() (*drainStore, *prStateStore, error) {
	drainStateStore, err := newDrainStore(resolveDefaultDrainStatePath(), nil)
	if err != nil {
		return nil, nil, err
	}
	prStore, err := newPRStateStore(resolveDefaultPRStatePath(), nil)
	if err != nil {
		return nil, nil, err
	}
	return drainStateStore, prStore, nil
}

func resolveDefaultPRStatePath() string {
	if explicit := strings.TrimSpace(os.Getenv("HATCHERY_PR_STATE_FILE")); explicit != "" {
		return explicit
	}
	return filepath.Join(filepath.Dir(resolveDefaultDrainStatePath()), defaultPRStateFile)
}

func newPRStateStore(path string, nowFn func() time.Time) (*prStateStore, error) {
	s := &prStateStore{
		path:    strings.TrimSpace(path),
		nowFn:   nowFn,
		entries: make(map[string]prStateEntry),
	}
	if s.path == "" {
		return s, nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return s, nil
	}
	var loaded map[string]prStateEntry
	if err := json.Unmarshal(data, &loaded); err != nil {
		return nil, err
	}
	if loaded != nil {
		s.entries = loaded
	}
	return s, nil
}

func (s *prStateStore) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

func prStateKey(repo string, number int) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(repo), "/")) + "#" + strconv.Itoa(number)
}

func (s *prStateStore) record(repo string, number int, state string) {
	if s == nil || strings.TrimSpace(repo) == "" || number <= 0 {
		return
	}
	normState := strings.ToLower(strings.TrimSpace(state))
	if normState != "open" && normState != "merged" && normState != "closed" {
		return
	}
	key := prStateKey(repo, number)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]prStateEntry)
	}
	s.entries[key] = prStateEntry{State: normState, UpdatedAt: s.now()}
	s.trimLocked()
	_ = s.persistLocked()
}

func (s *prStateStore) get(repo string, number int) string {
	if s == nil || strings.TrimSpace(repo) == "" || number <= 0 {
		return ""
	}
	key := prStateKey(repo, number)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[key].State
}

func (s *prStateStore) trimLocked() {
	if len(s.entries) <= maxTrackedPRStates {
		return
	}
	keys := slices.Collect(maps.Keys(s.entries))
	slices.SortFunc(keys, func(a, b string) int {
		ta, tb := s.entries[a].UpdatedAt, s.entries[b].UpdatedAt
		if ta.Before(tb) {
			return -1
		}
		if ta.After(tb) {
			return 1
		}
		return strings.Compare(a, b)
	})
	for _, k := range keys[:len(keys)-maxTrackedPRStates] {
		delete(s.entries, k)
	}
}

func (s *prStateStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(s.entries)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (b *bridge) recordPRStateFromWebhook(repo string, body []byte) {
	if b.prStates == nil || strings.TrimSpace(repo) == "" {
		return
	}
	num, state := parseWebhookPRState(body)
	if num <= 0 || state == "" {
		return
	}
	b.prStates.record(repo, num, state)
}

func parseWebhookPRState(body []byte) (int, string) {
	var payload struct {
		Action      string `json:"action"`
		Number      int    `json:"number"`
		PullRequest *struct {
			Number int    `json:"number"`
			State  string `json:"state"`
			Merged bool   `json:"merged"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.PullRequest == nil {
		return 0, ""
	}
	num := payload.PullRequest.Number
	if num <= 0 {
		num = payload.Number
	}
	if num <= 0 {
		return 0, ""
	}
	return num, classifyWebhookPRState(payload.Action, payload.PullRequest.State, payload.PullRequest.Merged)
}

func classifyWebhookPRState(action, rawState string, merged bool) string {
	act := strings.ToLower(strings.TrimSpace(action))
	st := strings.ToLower(strings.TrimSpace(rawState))
	if merged || act == "merged" {
		return "merged"
	}
	if act == "closed" || st == "closed" {
		return "closed"
	}
	if st == "open" || act == "opened" || act == "reopened" || act == "synchronize" || act == "synchronized" {
		return "open"
	}
	return ""
}

func (b *bridge) handleGetPRState(w http.ResponseWriter, r *http.Request) {
	if !requireLoopback(w, r) {
		return
	}
	repo := strings.Trim(strings.TrimSpace(r.URL.Query().Get("repo")), "/")
	num, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("number")))
	if repo == "" || err != nil || num <= 0 {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Reason: "repo and positive number are required"})
		return
	}
	state := b.prStates.get(repo, num)
	writeDrainJSON(w, http.StatusOK, prStateResponse{
		Repo:   repo,
		Number: num,
		State:  state,
	})
}
