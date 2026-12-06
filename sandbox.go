package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/microvm"
)

const (
	sandboxScheduleLimit = 2 * microvm.RunLimit
	sandboxTaskLimit     = 2*microvm.RunLimit + 5*time.Minute
	sandboxPollInterval  = 2 * time.Second
)

type workspaceInput struct {
	Command     string   `json:"command"`
	Bundle      string   `json:"bundle,omitempty"`
	ResumeFrom  string   `json:"resume_from,omitempty"`
	Stage       string   `json:"stage,omitempty"`
	Cycle       int      `json:"cycle,omitempty"`
	Model       string   `json:"model,omitempty"`
	Credentials []string `json:"credentials,omitempty"`
}

func newSandboxClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "unix", "/run/hatchery-runner.sock")
			},
		},
		Timeout: 10 * time.Second,
	}
}

func executeSandbox(ctx hatchet.Context, client *http.Client, request microvm.Request) (microvm.Result, error) {
	return executeSandboxWithID(ctx, client, ctx.WorkflowRunId(), request)
}

func executeSandboxStep(ctx hatchet.Context, client *http.Client, stage string, cycle int, request microvm.Request) (microvm.Result, error) {
	id, err := microvm.StepJobID(ctx.WorkflowRunId(), stage, cycle)
	if err != nil {
		return microvm.Result{}, err
	}
	return executeSandboxWithID(ctx, client, id, request)
}

func executeSandboxWithID(ctx hatchet.Context, client *http.Client, id string, request microvm.Request) (microvm.Result, error) {
	var result microvm.Result
	if err := request.Validate(); err != nil {
		return result, err
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return result, err
	}
	url := "http://runner/jobs/" + id
	defer cancelSandboxIfNeeded(ctx, client, url)

	poller := &sandboxPoller{
		ctx:     ctx,
		client:  client,
		id:      id,
		url:     url,
		payload: payload,
		method:  http.MethodPut,
	}
	for {
		done, res, err := poller.step()
		if done {
			return res, err
		}
		select {
		case <-ctx.Done():
			return poller.result, ctx.Err()
		case <-time.After(sandboxPollInterval):
		}
	}
}

func cancelSandboxIfNeeded(ctx hatchet.Context, client *http.Client, url string) {
	if !errors.Is(context.Cause(ctx.GetContext()), hatchet.ErrTaskCancelled) {
		return
	}
	cancelCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	_, _, _ = sandboxRequest(cancelCtx, client, http.MethodPost, url+"/cancel", nil)
}

type sandboxPoller struct {
	ctx              hatchet.Context
	client           *http.Client
	id               string
	url              string
	payload          []byte
	method           string
	result           microvm.Result
	unreachableSince time.Time
	nextLog          time.Time
	queued           bool
}

func (p *sandboxPoller) step() (bool, microvm.Result, error) {
	body := p.payload
	if p.method == http.MethodGet {
		body = nil
	}
	status, code, err := sandboxRequest(p.ctx, p.client, p.method, p.url, body)
	switch {
	case err == nil:
		return p.handleStatus(status)
	case p.method == http.MethodPut && code == http.StatusConflict && strings.Contains(err.Error(), "runner is busy"):
		p.unreachableSince = time.Time{}
		if !p.queued {
			p.ctx.Log("Waiting for a sandbox slot on homedesktop")
			p.queued = true
		}
		return false, p.result, nil
	case isRetryableStatus(code):
		return p.handleUnreachable(err)
	default:
		return true, p.result, err
	}
}

func (p *sandboxPoller) handleStatus(status microvm.Result) (bool, microvm.Result, error) {
	p.result = status
	p.unreachableSince = time.Time{}
	if p.method == http.MethodPut {
		p.ctx.Log(fmt.Sprintf("Sandbox job %s saves artifacts at %s", p.id, p.result.ArtifactDir))
		p.method = http.MethodGet
		p.nextLog = time.Now().Add(5 * time.Minute)
	}
	if p.result.State != "running" {
		res, err := reportSandboxResult(p.ctx, p.result)
		return true, res, err
	}
	if time.Now().After(p.nextLog) {
		p.ctx.Log(fmt.Sprintf("Sandbox still running, captured %d stdout bytes and %d stderr bytes", p.result.StdoutBytes, p.result.StderrBytes))
		p.nextLog = time.Now().Add(5 * time.Minute)
	}
	return false, p.result, nil
}

func (p *sandboxPoller) handleUnreachable(err error) (bool, microvm.Result, error) {
	if p.unreachableSince.IsZero() {
		p.unreachableSince = time.Now()
	}
	if time.Since(p.unreachableSince) >= 2*time.Minute {
		return true, p.result, fmt.Errorf("sandbox runner was unreachable for 2 minutes: %w", err)
	}
	return false, p.result, nil
}

func isRetryableStatus(code int) bool {
	return code == 0 ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout
}

type sandboxHTTPError struct {
	StatusCode int
	Status     string
	Message    string
}

func (e *sandboxHTTPError) Error() string {
	return fmt.Sprintf("sandbox runner (%s): %s", e.Status, e.Message)
}

func isSandboxPreconditionFailed(err error) bool {
	var httpErr *sandboxHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusPreconditionFailed
}

func fetchSandboxLog(ctx context.Context, client *http.Client, jobID, name string, maxBytes int64) (string, error) {
	if client == nil || strings.TrimSpace(jobID) == "" {
		return "", errors.New("sandbox client and job ID are required")
	}
	if maxBytes <= 0 {
		maxBytes = microvm.MaxLogBytes
	}
	url := fmt.Sprintf("http://runner/jobs/%s/artifacts/%s", jobID, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch sandbox %s: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", &sandboxHTTPError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Message:    strings.TrimSpace(string(message)),
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return "", fmt.Errorf("read sandbox %s: %w", name, err)
	}
	return string(data), nil
}

func sandboxRequest(ctx context.Context, client *http.Client, method, url string, payload []byte) (microvm.Result, int, error) {
	var result microvm.Result
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(payload))
	if err != nil {
		return result, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := client.Do(req)
	if err != nil {
		return result, 0, fmt.Errorf("contact sandbox runner: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		return result, response.StatusCode, &sandboxHTTPError{
			StatusCode: response.StatusCode,
			Status:     response.Status,
			Message:    strings.TrimSpace(string(message)),
		}
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 128<<10)).Decode(&result); err != nil {
		return result, 0, fmt.Errorf("read sandbox status: %w", err)
	}
	return result, response.StatusCode, nil
}

func reportSandboxResult(ctx hatchet.Context, result microvm.Result) (microvm.Result, error) {
	result.Stdout = hatchetPreview(result.Stdout)
	result.Stderr = hatchetPreview(result.Stderr)
	if result.Stdout != "" {
		ctx.Log("Guest stdout (preview)\n" + result.Stdout)
	}
	if result.Stderr != "" {
		ctx.Log("Guest stderr (preview)\n" + result.Stderr)
	}
	if result.OutputTruncated {
		ctx.Log("One or more guest output streams reached the 8 MiB capture limit")
	}
	if result.ArchiveError != "" {
		ctx.Log("Workspace archive: " + result.ArchiveError)
	}
	if result.State == "completed" {
		return result, nil
	}
	if result.Error == "" {
		if result.ExitStatus == nil {
			result.Error = "guest stopped without an exit status"
		} else {
			result.Error = fmt.Sprintf("guest %s exited with status %d", result.Stage, *result.ExitStatus)
		}
	}
	ctx.Log(result.Error)
	return result, fmt.Errorf("%s. Artifacts at %s", result.Error, result.ArtifactDir)
}

func hatchetPreview(output string) string {
	// PostgreSQL JSONB rejects NUL even when it is escaped in JSON.
	if strings.ContainsRune(output, 0) {
		return "[Binary output in the saved log]"
	}
	return output
}
