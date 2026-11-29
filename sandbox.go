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
	Command    string `json:"command"`
	Bundle     string `json:"bundle,omitempty"`
	ResumeFrom string `json:"resume_from,omitempty"`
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
	var result microvm.Result
	if err := request.Validate(); err != nil {
		return result, err
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return result, err
	}
	id := ctx.WorkflowRunId()
	url := "http://runner/jobs/" + id
	defer func() {
		if errors.Is(context.Cause(ctx.GetContext()), hatchet.ErrTaskCancelled) {
			cancelCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			_, _, _ = sandboxRequest(cancelCtx, client, http.MethodPost, url+"/cancel", nil)
		}
	}()

	method := http.MethodPut
	var unreachableSince time.Time
	var nextLog time.Time
	queued := false
	for {
		body := payload
		if method == http.MethodGet {
			body = nil
		}
		status, code, err := sandboxRequest(ctx, client, method, url, body)
		switch {
		case err == nil:
			result = status
			unreachableSince = time.Time{}
			if method == http.MethodPut {
				ctx.Log(fmt.Sprintf("Sandbox job %s saves artifacts at %s", id, result.ArtifactDir))
				method = http.MethodGet
				nextLog = time.Now().Add(5 * time.Minute)
			}
			if result.State != "running" {
				return reportSandboxResult(ctx, result)
			}
			if time.Now().After(nextLog) {
				ctx.Log(fmt.Sprintf("Sandbox still running, captured %d stdout bytes and %d stderr bytes", result.StdoutBytes, result.StderrBytes))
				nextLog = time.Now().Add(5 * time.Minute)
			}
		case method == http.MethodPut && code == http.StatusConflict && strings.Contains(err.Error(), "runner is busy"):
			unreachableSince = time.Time{}
			if !queued {
				ctx.Log("Waiting for a sandbox slot on homedesktop")
				queued = true
			}
		case code == 0 || code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout:
			if unreachableSince.IsZero() {
				unreachableSince = time.Now()
			}
			if time.Since(unreachableSince) >= 2*time.Minute {
				return result, fmt.Errorf("sandbox runner was unreachable for 2 minutes: %w", err)
			}
		default:
			return result, err
		}

		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(sandboxPollInterval):
		}
	}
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
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		return result, response.StatusCode, fmt.Errorf("sandbox runner (%s): %s", response.Status, strings.TrimSpace(string(message)))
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
