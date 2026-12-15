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
	State      string    `json:"state"`
	HeadBranch string    `json:"head_branch,omitempty"`
	Title      string    `json:"title,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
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

func (s *prStateStore) recordMeta(repo string, number int, state, headBranch, title string) {
	if s == nil || strings.TrimSpace(repo) == "" || number <= 0 {
		return
	}
	normState := strings.ToLower(strings.TrimSpace(state))
	if normState != "" && normState != "open" && normState != "merged" && normState != "closed" {
		normState = ""
	}
	head := strings.TrimSpace(headBranch)
	cleanTitle := strings.TrimSpace(title)
	if normState == "" && head == "" && cleanTitle == "" {
		return
	}
	key := prStateKey(repo, number)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]prStateEntry)
	}
	entry := s.entries[key]
	if normState != "" {
		entry.State = normState
	}
	if head != "" {
		entry.HeadBranch = head
	}
	if cleanTitle != "" {
		entry.Title = cleanTitle
	}
	entry.UpdatedAt = s.now()
	s.entries[key] = entry
	s.trimLocked()
	_ = s.persistLocked()
}

func (s *prStateStore) isCompoundPR(repo string, number int) bool {
	if s == nil || strings.TrimSpace(repo) == "" || number <= 0 {
		return false
	}
	key := prStateKey(repo, number)
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[key]
	return isCompoundPRIdentity(entry.HeadBranch, entry.Title)
}

func isCompoundPRIdentity(headBranch, title string) bool {
	if strings.EqualFold(strings.TrimSpace(headBranch), "hatchery/compound") {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(title), "[Compound")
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
	num, state, head, title := parseWebhookPRMeta(body)
	if num <= 0 {
		return
	}
	b.prStates.recordMeta(repo, num, state, head, title)
}

func parseWebhookPRMeta(body []byte) (int, string, string, string) {
	var payload struct {
		Action      string `json:"action"`
		Number      int    `json:"number"`
		PullRequest *struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
			State  string `json:"state"`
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
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return 0, "", "", ""
	}
	if payload.PullRequest != nil {
		num := payload.PullRequest.Number
		if num <= 0 {
			num = payload.Number
		}
		if num <= 0 {
			return 0, "", "", ""
		}
		head := ""
		if payload.PullRequest.Head != nil {
			head = strings.TrimSpace(payload.PullRequest.Head.Ref)
		}
		return num, classifyWebhookPRState(payload.Action, payload.PullRequest.State, payload.PullRequest.Merged), head, strings.TrimSpace(payload.PullRequest.Title)
	}
	if payload.Issue != nil && payload.Issue.Number > 0 && len(payload.Issue.PullRequest) > 0 && string(payload.Issue.PullRequest) != "null" {
		return payload.Issue.Number, "", "", strings.TrimSpace(payload.Issue.Title)
	}
	return 0, "", "", ""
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
