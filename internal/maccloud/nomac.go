package maccloud

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"hatchery/internal/microvm"
)

const (
	DefaultNoMacBaseURL       = "https://nomac.app"
	DefaultDriveName          = "hatchery-ios"
	defaultMaxDurationSeconds = 2 * 3600
	defaultIdleTimeoutSeconds = 600
	defaultHTTPTimeout        = 60 * time.Second
	defaultPollTimeout        = 10 * time.Minute
	defaultPollFloor          = 2 * time.Second
	defaultWaitSeconds        = 30
	maxWaitSeconds            = 40
	maxErrorBodyBytes         = 1024
)

// NoMacConfig configures the NoMac REST v1 cloud macOS host adapter.
type NoMacConfig struct {
	BaseURL     string
	APIKey      string
	DriveName   string
	HTTPClient  *http.Client
	PollTimeout time.Duration
	PollFloor   time.Duration
	WaitSeconds int
}

// NoMacProvider implements MacHostProvider against NoMac REST API v1.
type NoMacProvider struct {
	baseURL     string
	apiKey      string
	driveName   string
	httpClient  *http.Client
	pollTimeout time.Duration
	pollFloor   time.Duration
	waitSeconds int
}

// NewNoMacProvider validates cfg and returns a NoMac REST v1 adapter.
func NewNoMacProvider(cfg NoMacConfig) (*NoMacProvider, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("nomac API key is required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultNoMacBaseURL
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid nomac base URL %q", cfg.BaseURL)
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	pollTimeout := cfg.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = defaultPollTimeout
	}
	pollFloor := cfg.PollFloor
	if pollFloor <= 0 {
		pollFloor = defaultPollFloor
	}
	waitSec := cfg.WaitSeconds
	if waitSec <= 0 {
		waitSec = defaultWaitSeconds
	}
	if waitSec > maxWaitSeconds {
		waitSec = maxWaitSeconds
	}
	return &NoMacProvider{
		baseURL:     baseURL,
		apiKey:      apiKey,
		driveName:   cmp.Or(strings.TrimSpace(cfg.DriveName), DefaultDriveName),
		httpClient:  httpClient,
		pollTimeout: pollTimeout,
		pollFloor:   pollFloor,
		waitSeconds: waitSec,
	}, nil
}

func (p *NoMacProvider) Name() string { return "nomac" }

func (p *NoMacProvider) EnsureRunning(ctx context.Context, req StartRequest) (HostSession, error) {
	drive := cmp.Or(strings.TrimSpace(req.DriveName), p.driveName, DefaultDriveName)
	sessions, err := p.listSessions(ctx)
	if err != nil {
		return HostSession{}, err
	}
	session, found := selectReusableSession(sessions, drive)
	if !found {
		session, err = p.createSession(ctx, drive, req)
		if err != nil {
			return HostSession{}, err
		}
	}
	if session.State == StateReady {
		return session, nil
	}
	return p.waitForReady(ctx, session.ID)
}

func (p *NoMacProvider) Status(ctx context.Context, sessionID string) (HostSession, error) {
	return p.getSession(ctx, sessionID, 0)
}

func (p *NoMacProvider) WriteFile(ctx context.Context, sessionID string, file BootstrapFile) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("nomac session ID is required")
	}
	if strings.TrimSpace(file.Path) == "" {
		return errors.New("bootstrap file path is required")
	}
	payload := map[string]any{
		"path":       file.Path,
		"executable": file.Executable,
	}
	if utf8.Valid(file.Content) {
		payload["content"] = string(file.Content)
	} else {
		payload["content_base64"] = base64.StdEncoding.EncodeToString(file.Content)
	}
	endpoint := fmt.Sprintf("/api/v1/mac/sessions/%s/files", url.PathEscape(sessionID))
	_, err := p.doJSON(ctx, http.MethodPost, endpoint, payload, true, []string{string(file.Content)})
	return err
}

func (p *NoMacProvider) Exec(ctx context.Context, sessionID string, spec ExecSpec) (ExecResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return ExecResult{}, errors.New("nomac session ID is required")
	}
	if len(spec.Argv) == 0 {
		return ExecResult{}, errors.New("exec argv is required")
	}
	payload := map[string]any{
		"argv": spec.Argv,
	}
	if cwd := strings.TrimSpace(spec.Cwd); cwd != "" {
		payload["cwd"] = cwd
	}
	if spec.TimeoutSeconds > 0 {
		payload["timeout_seconds"] = spec.TimeoutSeconds
	}
	endpoint := fmt.Sprintf("/api/v1/mac/sessions/%s/jobs?wait=%d", url.PathEscape(sessionID), p.waitSeconds)
	body, err := p.doJSON(ctx, http.MethodPost, endpoint, payload, true, nil)
	if err != nil {
		return ExecResult{}, err
	}
	res, err := decodeNoMacJob(body)
	if err != nil {
		return ExecResult{}, err
	}
	if !isPendingJobState(res.State) {
		return res, nil
	}
	return p.waitForJob(ctx, sessionID, res.JobID)
}

func (p *NoMacProvider) Extend(ctx context.Context, sessionID string, minutes int) (HostSession, error) {
	if strings.TrimSpace(sessionID) == "" {
		return HostSession{}, errors.New("nomac session ID is required")
	}
	if minutes <= 0 {
		return HostSession{}, fmt.Errorf("extend minutes must be positive, got %d", minutes)
	}
	endpoint := fmt.Sprintf("/api/v1/mac/sessions/%s/extend", url.PathEscape(sessionID))
	body, err := p.doJSON(ctx, http.MethodPost, endpoint, map[string]any{"minutes": minutes}, true, nil)
	if err != nil {
		return HostSession{}, err
	}
	return decodeNoMacSession(body)
}

func (p *NoMacProvider) Stop(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("nomac session ID is required")
	}
	endpoint := fmt.Sprintf("/api/v1/mac/sessions/%s?confirm=true", url.PathEscape(sessionID))
	body, err := p.doJSON(ctx, http.MethodDelete, endpoint, nil, true, nil)
	if err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && statusErr.statusCode == http.StatusNotFound {
			return nil
		}
		return err
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if sess, parseErr := decodeNoMacSession(body); parseErr == nil && sess.State != StateStopping {
			return nil
		}
	}
	return p.waitUntilStopped(ctx, sessionID)
}

func (p *NoMacProvider) listSessions(ctx context.Context) ([]HostSession, error) {
	body, err := p.doJSON(ctx, http.MethodGet, "/api/v1/mac/sessions", nil, false, nil)
	if err != nil {
		return nil, err
	}
	return decodeNoMacSessionList(body)
}

func (p *NoMacProvider) createSession(ctx context.Context, drive string, req StartRequest) (HostSession, error) {
	maxDur := req.MaxDurationSeconds
	if maxDur <= 0 {
		maxDur = defaultMaxDurationSeconds
	}
	idleTimeout := req.IdleTimeoutSeconds
	if idleTimeout <= 0 {
		idleTimeout = defaultIdleTimeoutSeconds
	}
	payload := map[string]any{
		"access": map[string]any{
			"drive":   drive,
			"prompts": "auto",
		},
		"reuse": true,
		"limits": map[string]any{
			"max_duration_seconds": maxDur,
			"idle_timeout_seconds": idleTimeout,
		},
	}
	body, err := p.doJSON(ctx, http.MethodPost, "/api/v1/mac/sessions", payload, true, nil)
	if err != nil {
		return HostSession{}, err
	}
	return decodeNoMacSession(body)
}

func (p *NoMacProvider) getSession(ctx context.Context, sessionID string, wait int) (HostSession, error) {
	if strings.TrimSpace(sessionID) == "" {
		return HostSession{}, errors.New("nomac session ID is required")
	}
	wait = min(max(wait, 0), maxWaitSeconds)
	endpoint := fmt.Sprintf("/api/v1/mac/sessions/%s?wait=%d", url.PathEscape(sessionID), wait)
	body, err := p.doJSON(ctx, http.MethodGet, endpoint, nil, false, nil)
	if err != nil {
		return HostSession{}, err
	}
	return decodeNoMacSession(body)
}

func (p *NoMacProvider) waitForReady(ctx context.Context, sessionID string) (HostSession, error) {
	pollCtx, cancel := context.WithTimeout(ctx, p.pollTimeout)
	defer cancel()
	for {
		started := time.Now()
		sess, err := p.getSession(pollCtx, sessionID, p.waitSeconds)
		if err != nil {
			return HostSession{}, err
		}
		switch sess.State {
		case StateReady:
			return sess, nil
		case StateError, StateStopped, StateStopping:
			return HostSession{}, fmt.Errorf("nomac session %s entered terminal state %q: %s", sessionID, sess.State, p.redact(sess.Error))
		}
		if err := p.sleepPollFloor(pollCtx, started); err != nil {
			return HostSession{}, err
		}
	}
}

func (p *NoMacProvider) waitForJob(ctx context.Context, sessionID, jobID string) (ExecResult, error) {
	if strings.TrimSpace(jobID) == "" {
		return ExecResult{}, errors.New("nomac pending job missing job_id")
	}
	pollCtx, cancel := context.WithTimeout(ctx, p.pollTimeout)
	defer cancel()
	endpoint := fmt.Sprintf("/api/v1/mac/sessions/%s/jobs/%s?wait=%d", url.PathEscape(sessionID), url.PathEscape(jobID), p.waitSeconds)
	for {
		body, err := p.doJSON(pollCtx, http.MethodGet, endpoint, nil, false, nil)
		if err != nil {
			return ExecResult{}, err
		}
		res, err := decodeNoMacJob(body)
		if err != nil {
			return ExecResult{}, err
		}
		if !isPendingJobState(res.State) {
			return res, nil
		}
		if pollCtx.Err() != nil {
			return ExecResult{}, pollCtx.Err()
		}
	}
}

func (p *NoMacProvider) waitUntilStopped(ctx context.Context, sessionID string) error {
	pollCtx, cancel := context.WithTimeout(ctx, p.pollTimeout)
	defer cancel()
	for {
		started := time.Now()
		sess, err := p.getSession(pollCtx, sessionID, p.waitSeconds)
		if err != nil {
			var statusErr *httpStatusError
			if errors.As(err, &statusErr) && statusErr.statusCode == http.StatusNotFound {
				return nil
			}
			return err
		}
		if sess.State != StateStopping {
			return nil
		}
		if err := p.sleepPollFloor(pollCtx, started); err != nil {
			return err
		}
	}
}

func (p *NoMacProvider) sleepPollFloor(ctx context.Context, started time.Time) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	remaining := p.pollFloor - time.Since(started)
	if remaining <= 0 {
		return nil
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type httpStatusError struct {
	method     string
	endpoint   string
	statusCode int
	body       string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("nomac %s %s returned HTTP %d: %s", e.method, e.endpoint, e.statusCode, e.body)
}

func (p *NoMacProvider) doJSON(
	ctx context.Context,
	method, endpoint string,
	payload any,
	idempotent bool,
	extraSecrets []string,
) ([]byte, error) {
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal nomac request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+endpoint, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("build nomac request: %w", p.redactErr(err, extraSecrets))
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotent {
		req.Header.Set("Idempotency-Key", generateIdempotencyKey())
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("nomac %s %s: %w", method, endpoint, p.redactErr(err, extraSecrets))
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read nomac %s %s response: %w", method, endpoint, p.redactErr(err, extraSecrets))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(data))
		if len(snippet) > maxErrorBodyBytes {
			snippet = snippet[:maxErrorBodyBytes]
		}
		return nil, &httpStatusError{
			method:     method,
			endpoint:   endpoint,
			statusCode: resp.StatusCode,
			body:       p.redactWith(snippet, extraSecrets),
		}
	}
	return data, nil
}

func (p *NoMacProvider) redact(s string) string {
	return p.redactWith(s, nil)
}

func (p *NoMacProvider) redactWith(s string, extra []string) string {
	secrets := make([]string, 0, 1+len(extra))
	if p.apiKey != "" {
		secrets = append(secrets, p.apiKey)
	}
	for _, v := range extra {
		if len(v) >= 4 {
			secrets = append(secrets, v)
		}
	}
	return microvm.RedactString(s, secrets)
}

func (p *NoMacProvider) redactErr(err error, extra []string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	redacted := p.redactWith(msg, extra)
	if redacted == msg {
		return err
	}
	return errors.New(redacted)
}

func generateIdempotencyKey() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("nomac-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

func selectReusableSession(sessions []HostSession, drive string) (HostSession, bool) {
	wantNamedDrive := drive != "" && !strings.EqualFold(drive, "none")
	var fallback HostSession
	var hasFallback bool
	for _, s := range sessions {
		if s.InLine || strings.EqualFold(strings.TrimSpace(s.Purpose), "run") {
			continue
		}
		if wantNamedDrive && strings.EqualFold(strings.TrimSpace(s.DriveName), "none") {
			continue
		}
		if s.DriveName != "" && drive != "" && !strings.EqualFold(s.DriveName, drive) {
			continue
		}
		switch s.State {
		case StateReady:
			return s, true
		case StateProvisioning, StateQueued:
			if !hasFallback {
				fallback = s
				hasFallback = true
			}
		}
	}
	return fallback, hasFallback
}

type noMacSessionWire struct {
	ID          string           `json:"id"`
	SessionID   string           `json:"session_id"`
	State       string           `json:"state"`
	Status      string           `json:"status"`
	Drive       json.RawMessage  `json:"drive"`
	DriveName   string           `json:"drive_name"`
	Access      *noMacAccessWire `json:"access"`
	InLine      bool             `json:"in_line"`
	Purpose     string           `json:"purpose"`
	CreatedAt   *time.Time       `json:"created_at"`
	ExpiresAt   *time.Time       `json:"expires_at"`
	StopNotice  *StopNotice      `json:"stop_notice"`
	Error       string           `json:"error"`
	FailureCode string           `json:"failure_code"`
	EndReason   string           `json:"end_reason"`
}

type noMacAccessWire struct {
	Drive string `json:"drive"`
}

func parseNoMacDriveName(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var name string
		if err := json.Unmarshal(trimmed, &name); err == nil {
			return strings.TrimSpace(name)
		}
		return ""
	}
	if trimmed[0] == '{' {
		var obj struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			return strings.TrimSpace(obj.Name)
		}
	}
	return ""
}

func normalizeNoMacSessionState(raw string) SessionState {
	state := strings.ToLower(strings.TrimSpace(raw))
	if state == "failed" {
		return StateError
	}
	return SessionState(state)
}

func (w noMacSessionWire) toHostSession() HostSession {
	drive := cmp.Or(parseNoMacDriveName(w.Drive), strings.TrimSpace(w.DriveName))
	if drive == "" && w.Access != nil {
		drive = strings.TrimSpace(w.Access.Drive)
	}
	var created time.Time
	if w.CreatedAt != nil {
		created = *w.CreatedAt
	}
	return HostSession{
		ID:         cmp.Or(strings.TrimSpace(w.ID), strings.TrimSpace(w.SessionID)),
		Provider:   "nomac",
		State:      normalizeNoMacSessionState(cmp.Or(strings.TrimSpace(w.State), strings.TrimSpace(w.Status))),
		DriveName:  drive,
		InLine:     w.InLine,
		Purpose:    strings.TrimSpace(w.Purpose),
		CreatedAt:  created,
		ExpiresAt:  w.ExpiresAt,
		StopNotice: w.StopNotice,
		Error:      cmp.Or(strings.TrimSpace(w.Error), strings.TrimSpace(w.FailureCode), strings.TrimSpace(w.EndReason)),
	}
}

func decodeNoMacSession(data []byte) (HostSession, error) {
	var envelope struct {
		Session    *noMacSessionWire `json:"session"`
		Data       *noMacSessionWire `json:"data"`
		StopNotice *StopNotice       `json:"stop_notice"`
	}
	if err := json.Unmarshal(data, &envelope); err == nil {
		if wire := cmp.Or(envelope.Session, envelope.Data); wire != nil {
			sess := wire.toHostSession()
			if sess.StopNotice == nil {
				sess.StopNotice = envelope.StopNotice
			}
			return sess, nil
		}
	}
	var direct noMacSessionWire
	if err := json.Unmarshal(data, &direct); err != nil {
		return HostSession{}, fmt.Errorf("decode nomac session: %w", err)
	}
	return direct.toHostSession(), nil
}

func decodeNoMacSessionList(data []byte) ([]HostSession, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	wires, err := unmarshalNoMacSessionWires(trimmed)
	if err != nil {
		return nil, err
	}
	out := make([]HostSession, 0, len(wires))
	for _, w := range wires {
		out = append(out, w.toHostSession())
	}
	return out, nil
}

func unmarshalNoMacSessionWires(trimmed []byte) ([]noMacSessionWire, error) {
	if trimmed[0] == '[' {
		var wires []noMacSessionWire
		if err := json.Unmarshal(trimmed, &wires); err != nil {
			return nil, fmt.Errorf("decode nomac sessions array: %w", err)
		}
		return wires, nil
	}
	var envelope struct {
		Sessions []noMacSessionWire `json:"sessions"`
		Data     []noMacSessionWire `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return nil, fmt.Errorf("decode nomac sessions list: %w", err)
	}
	if len(envelope.Sessions) > 0 {
		return envelope.Sessions, nil
	}
	return envelope.Data, nil
}

type noMacJobWire struct {
	ID       string `json:"id"`
	JobID    string `json:"job_id"`
	State    string `json:"state"`
	Status   string `json:"status"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Error    string `json:"error"`
}

func decodeNoMacJob(data []byte) (ExecResult, error) {
	var envelope struct {
		Job  *noMacJobWire `json:"job"`
		Data *noMacJobWire `json:"data"`
	}
	var w noMacJobWire
	if err := json.Unmarshal(data, &envelope); err == nil && (envelope.Job != nil || envelope.Data != nil) {
		if envelope.Job != nil {
			w = *envelope.Job
		} else {
			w = *envelope.Data
		}
	} else if err := json.Unmarshal(data, &w); err != nil {
		return ExecResult{}, fmt.Errorf("decode nomac job: %w", err)
	}
	return ExecResult{
		JobID:    cmp.Or(strings.TrimSpace(w.JobID), strings.TrimSpace(w.ID)),
		State:    strings.ToLower(cmp.Or(strings.TrimSpace(w.State), strings.TrimSpace(w.Status))),
		ExitCode: w.ExitCode,
		Stdout:   w.Stdout,
		Stderr:   w.Stderr,
		Error:    strings.TrimSpace(w.Error),
	}, nil
}

func isPendingJobState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "queued", "pending", "running", "in_progress":
		return true
	default:
		return false
	}
}
