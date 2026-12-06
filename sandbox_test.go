package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/executil"
	"hatchery/internal/microvm"
)

type fakeHatchetContext struct {
	hatchet.Context
	ctx   context.Context
	runID string

	mu   sync.Mutex
	logs []string
}

func newFakeHatchetContext(ctx context.Context, runID string) *fakeHatchetContext {
	return &fakeHatchetContext{ctx: ctx, runID: runID}
}

func (f *fakeHatchetContext) Deadline() (time.Time, bool) { return f.ctx.Deadline() }
func (f *fakeHatchetContext) Done() <-chan struct{}       { return f.ctx.Done() }
func (f *fakeHatchetContext) Err() error                  { return f.ctx.Err() }
func (f *fakeHatchetContext) Value(key any) any           { return f.ctx.Value(key) }
func (f *fakeHatchetContext) GetContext() context.Context { return f.ctx }
func (f *fakeHatchetContext) WorkflowRunId() string       { return f.runID } //nolint:revive // implements hatchet.Context

func (f *fakeHatchetContext) Log(message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, message)
}

func (f *fakeHatchetContext) allLogs() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.logs, "\n")
}

type rewriteHostTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (t *rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = t.target.Scheme
	cloned.URL.Host = t.target.Host
	return t.base.RoundTrip(cloned)
}

func newRedirectClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Transport: &rewriteHostTransport{target: parsed, base: srv.Client().Transport},
	}
}

func TestHatchetPreview(t *testing.T) {
	const text = "build finished\n"
	if got := executil.HatchetPreview(text); got != text {
		t.Fatalf("text preview = %q, want %q", got, text)
	}
	payload, err := json.Marshal(executil.HatchetPreview("prefix\x00suffix"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), `\u0000`) {
		t.Fatalf("binary preview is invalid for Hatchet JSONB: %s", payload)
	}
}

func TestIsRetryableStatus(t *testing.T) {
	for _, code := range []int{0, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		if !isRetryableStatus(code) {
			t.Errorf("isRetryableStatus(%d) = false, want true", code)
		}
	}
	for _, code := range []int{http.StatusOK, http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError} {
		if isRetryableStatus(code) {
			t.Errorf("isRetryableStatus(%d) = true, want false", code)
		}
	}
}

func TestSandboxRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "job-1", State: "completed"})
		case "/busy":
			http.Error(w, "sandbox runner is busy", http.StatusConflict)
		case "/bad-json":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("not-json"))
		}
	}))
	defer srv.Close()

	res, code, err := sandboxRequest(context.Background(), srv.Client(), http.MethodGet, srv.URL+"/ok", nil)
	if err != nil {
		t.Fatalf("ok request error: %v", err)
	}
	if code != http.StatusOK || res.ID != "job-1" || res.State != "completed" {
		t.Fatalf("unexpected result: code=%d res=%+v", code, res)
	}

	_, code, err = sandboxRequest(context.Background(), srv.Client(), http.MethodPut, srv.URL+"/busy", []byte(`{}`))
	if err == nil || code != http.StatusConflict || !strings.Contains(err.Error(), "runner is busy") {
		t.Fatalf("busy request: code=%d err=%v", code, err)
	}

	_, code, err = sandboxRequest(context.Background(), srv.Client(), http.MethodGet, srv.URL+"/bad-json", nil)
	if err == nil || code != 0 {
		t.Fatalf("bad-json request: code=%d err=%v", code, err)
	}
}

func TestReportSandboxResult(t *testing.T) {
	t.Run("completed with warnings and binary stdout", func(t *testing.T) {
		ctx := newFakeHatchetContext(context.Background(), "run-1")
		res, err := reportSandboxResult(ctx, microvm.Result{
			State:           "completed",
			Stdout:          "a\x00b",
			Stderr:          "warn\n",
			OutputTruncated: true,
			ArchiveError:    "too big",
			ArtifactDir:     "/jobs/run-1",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(res.Stdout, "Binary") {
			t.Fatalf("expected binary placeholder, got %q", res.Stdout)
		}
		logs := ctx.allLogs()
		for _, want := range []string{"Guest stdout", "Guest stderr", "8 MiB", "too big"} {
			if !strings.Contains(logs, want) {
				t.Errorf("logs missing %q:\n%s", want, logs)
			}
		}
	})

	t.Run("failed with exit status", func(t *testing.T) {
		ctx := newFakeHatchetContext(context.Background(), "run-2")
		exitCode := 2
		res, err := reportSandboxResult(ctx, microvm.Result{
			State:       "failed",
			Stage:       "run",
			ExitStatus:  &exitCode,
			ArtifactDir: "/jobs/run-2",
		})
		if err == nil || !strings.Contains(err.Error(), "exited with status 2") || !strings.Contains(err.Error(), "/jobs/run-2") {
			t.Fatalf("got err=%v, want exit status 2 with artifact dir", err)
		}
		if res.Error == "" {
			t.Fatal("expected res.Error to be populated")
		}
	})

	t.Run("failed without exit status", func(t *testing.T) {
		ctx := newFakeHatchetContext(context.Background(), "run-3")
		res, err := reportSandboxResult(ctx, microvm.Result{
			State:       "interrupted",
			ArtifactDir: "/jobs/run-3",
		})
		if err == nil || !strings.Contains(err.Error(), "without an exit status") {
			t.Fatalf("got err=%v, want missing exit status message", err)
		}
		if res.Error == "" {
			t.Fatal("expected res.Error to be populated")
		}
	})
}

func TestSandboxPollerStateTransitions(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		switch n {
		case 1, 2:
			if r.Method != http.MethodPut {
				t.Errorf("call %d: method = %s, want PUT", n, r.Method)
			}
			http.Error(w, "sandbox runner is busy", http.StatusConflict)
		case 3:
			if r.Method != http.MethodPut {
				t.Errorf("call %d: method = %s, want PUT", n, r.Method)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "job-1", State: "running", ArtifactDir: "/jobs/job-1"})
		case 4:
			if r.Method != http.MethodGet {
				t.Errorf("call %d: method = %s, want GET", n, r.Method)
			}
			http.Error(w, "restarting", http.StatusServiceUnavailable)
		case 5:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "job-1", State: "running", StdoutBytes: 42, StderrBytes: 7, ArtifactDir: "/jobs/job-1"})
		case 6:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "job-1", State: "completed", Stdout: "done\n", ArtifactDir: "/jobs/job-1"})
		}
	}))
	defer srv.Close()

	ctx := newFakeHatchetContext(context.Background(), "job-1")
	p := &sandboxPoller{
		ctx:     ctx,
		client:  srv.Client(),
		id:      "job-1",
		url:     srv.URL + "/jobs/job-1",
		payload: []byte(`{"command":"echo ok"}`),
		method:  http.MethodPut,
	}

	// Call 1 & 2: busy conflict logs once and retries.
	if done, _, err := p.step(); done || err != nil || !p.queued {
		t.Fatalf("step 1 (busy): done=%v err=%v queued=%v", done, err, p.queued)
	}
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 2 (busy again): done=%v err=%v", done, err)
	}
	if strings.Count(ctx.allLogs(), "Waiting for a sandbox slot") != 1 {
		t.Fatalf("expected busy log once, got:\n%s", ctx.allLogs())
	}

	// Call 3: PUT accepted -> switches to GET.
	if done, _, err := p.step(); done || err != nil || p.method != http.MethodGet {
		t.Fatalf("step 3 (accepted): done=%v err=%v method=%s", done, err, p.method)
	}

	// Call 4: 503 retryable -> sets unreachableSince and continues.
	if done, _, err := p.step(); done || err != nil || p.unreachableSince.IsZero() {
		t.Fatalf("step 4 (503): done=%v err=%v unreachable=%v", done, err, p.unreachableSince)
	}

	// Call 5: running with expired nextLog -> logs progress and clears unreachableSince.
	p.nextLog = time.Now().Add(-time.Second)
	if done, _, err := p.step(); done || err != nil || !p.unreachableSince.IsZero() {
		t.Fatalf("step 5 (progress): done=%v err=%v unreachable=%v", done, err, p.unreachableSince)
	}
	if !strings.Contains(ctx.allLogs(), "42 stdout bytes") {
		t.Fatalf("expected progress log, got:\n%s", ctx.allLogs())
	}

	// Call 6: completed -> done=true, err=nil.
	done, res, err := p.step()
	if !done || err != nil || res.State != "completed" {
		t.Fatalf("step 6 (completed): done=%v err=%v res=%+v", done, err, res)
	}
}

func TestSandboxPollerTerminalAndUnreachableTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad":
			http.Error(w, "invalid request", http.StatusBadRequest)
		case "/down":
			http.Error(w, "down", http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	ctx := newFakeHatchetContext(context.Background(), "job-2")

	// Non-retryable 400 returns immediately.
	pBad := &sandboxPoller{ctx: ctx, client: srv.Client(), url: srv.URL + "/bad", method: http.MethodPut}
	if done, _, err := pBad.step(); !done || err == nil {
		t.Fatalf("400 step: done=%v err=%v, want done=true and error", done, err)
	}

	// Unreachable for >= 2 minutes fails.
	pDown := &sandboxPoller{
		ctx:              ctx,
		client:           srv.Client(),
		url:              srv.URL + "/down",
		method:           http.MethodGet,
		unreachableSince: time.Now().Add(-3 * time.Minute),
	}
	if done, _, err := pDown.step(); !done || err == nil || !strings.Contains(err.Error(), "unreachable for 2 minutes") {
		t.Fatalf("unreachable timeout: done=%v err=%v", done, err)
	}
}

func TestCancelSandboxIfNeeded(t *testing.T) {
	var cancelCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/jobs/job-c/cancel" {
			cancelCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "job-c", State: "cancelled"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	// Normal (uncancelled) context does not call /cancel.
	cancelSandboxIfNeeded(newFakeHatchetContext(context.Background(), "job-c"), srv.Client(), srv.URL+"/jobs/job-c")
	if cancelCalls.Load() != 0 {
		t.Fatalf("cancelCalls = %d, want 0 for active context", cancelCalls.Load())
	}

	// Context cancelled with non-Hatchet cause does not call /cancel.
	otherCtx, otherCancel := context.WithCancelCause(context.Background())
	otherCancel(errors.New("other reason"))
	cancelSandboxIfNeeded(newFakeHatchetContext(otherCtx, "job-c"), srv.Client(), srv.URL+"/jobs/job-c")
	if cancelCalls.Load() != 0 {
		t.Fatalf("cancelCalls = %d, want 0 for non-hatchet cause", cancelCalls.Load())
	}

	// Context cancelled with hatchet.ErrTaskCancelled calls POST /cancel.
	hatchetCtx, hatchetCancel := context.WithCancelCause(context.Background())
	hatchetCancel(hatchet.ErrTaskCancelled)
	cancelSandboxIfNeeded(newFakeHatchetContext(hatchetCtx, "job-c"), srv.Client(), srv.URL+"/jobs/job-c")
	if cancelCalls.Load() != 1 {
		t.Fatalf("cancelCalls = %d, want 1 for hatchet.ErrTaskCancelled", cancelCalls.Load())
	}
}

func TestExecuteSandbox(t *testing.T) {
	t.Run("rejects invalid request", func(t *testing.T) {
		ctx := newFakeHatchetContext(context.Background(), "run-invalid")
		if _, err := executeSandbox(ctx, http.DefaultClient, microvm.Request{}); err == nil {
			t.Fatal("expected validation error for empty request")
		}
	})

	t.Run("completes immediately on PUT", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut || r.URL.Path != "/jobs/run-ok" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "run-ok", State: "completed", Stdout: "hello\n"})
		}))
		defer srv.Close()

		ctx := newFakeHatchetContext(context.Background(), "run-ok")
		res, err := executeSandbox(ctx, newRedirectClient(t, srv), microvm.Request{Command: "echo hello"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.State != "completed" || res.Stdout != "hello\n" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("stops on context cancellation while polling", func(t *testing.T) {
		var cancelSeen atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/cancel") {
				cancelSeen.Store(true)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(microvm.Result{ID: "run-cancel", State: "cancelled"})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "run-cancel", State: "running"})
		}))
		defer srv.Close()

		baseCtx, cancel := context.WithCancelCause(context.Background())
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel(hatchet.ErrTaskCancelled)
		}()
		ctx := newFakeHatchetContext(baseCtx, "run-cancel")
		_, err := executeSandbox(ctx, newRedirectClient(t, srv), microvm.Request{Command: "sleep 60"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err=%v, want context.Canceled", err)
		}
		if !cancelSeen.Load() {
			t.Fatal("expected deferred POST /cancel to be sent")
		}
	})
}

func TestExecuteSandboxStep(t *testing.T) {
	const runID = "550e8400-e29b-41d4-a716-446655440000"

	t.Run("rejects invalid step metadata", func(t *testing.T) {
		ctx := newFakeHatchetContext(context.Background(), runID)
		if _, err := executeSandboxStep(ctx, http.DefaultClient, "BAD", 1, microvm.Request{Command: "echo hi"}); err == nil {
			t.Fatal("expected error for uppercase stage")
		}
		if _, err := executeSandboxStep(ctx, http.DefaultClient, "intake", 0, microvm.Request{Command: "echo hi"}); err == nil {
			t.Fatal("expected error for zero cycle")
		}
	})

	t.Run("chains per-step job IDs with ResumeFrom, model, and credentials", func(t *testing.T) {
		var paths []string
		var requests []microvm.Request
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			var req microvm.Request
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode request: %v", err)
			}
			requests = append(requests, req)
			jobID := strings.TrimPrefix(r.URL.Path, "/jobs/")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: jobID, State: "completed", Workspace: "workspace.ext4"})
		}))
		defer srv.Close()

		ctx := newFakeHatchetContext(context.Background(), runID)
		client := newRedirectClient(t, srv)

		step1, err := executeSandboxStep(ctx, client, "intake", 1, microvm.Request{
			Command:     "git clone https://git.example.com/repo.git .",
			Credentials: []string{microvm.CredentialForgejo},
		})
		if err != nil {
			t.Fatalf("step 1 error: %v", err)
		}
		step2, err := executeSandboxStep(ctx, client, "plan", 1, microvm.Request{
			Command:     "agy -p 'plan' --model \"$HATCHERY_MODEL\"",
			ResumeFrom:  step1.ID,
			Model:       "gemini-4-neon-high",
			Credentials: []string{microvm.CredentialAgy},
		})
		if err != nil {
			t.Fatalf("step 2 error: %v", err)
		}

		want1 := "/jobs/" + runID + "-intake-1"
		want2 := "/jobs/" + runID + "-plan-1"
		if len(paths) != 2 || paths[0] != want1 || paths[1] != want2 {
			t.Fatalf("paths = %v, want [%s %s]", paths, want1, want2)
		}
		if step2.ID != runID+"-plan-1" {
			t.Fatalf("step2.ID = %q, want %q", step2.ID, runID+"-plan-1")
		}
		if requests[1].ResumeFrom != step1.ID || requests[1].Model != "gemini-4-neon-high" {
			t.Fatalf("step2 request = %+v", requests[1])
		}
	})
}

func TestSandboxPreconditionFailedAndFetchLog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jobs/job-412":
			http.Error(w, "requested sandbox credential is not configured: agy-oauth-token", http.StatusPreconditionFailed)
		case "/jobs/job-log/artifacts/stdout.log":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("full stdout log payload"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newRedirectClient(t, srv)
	_, code, err := sandboxRequest(context.Background(), client, http.MethodPut, "http://runner/jobs/job-412", []byte(`{}`))
	if code != http.StatusPreconditionFailed || !isSandboxPreconditionFailed(err) {
		t.Fatalf("got code=%d err=%v, want 412 precondition failed", code, err)
	}
	if isSandboxPreconditionFailed(errors.New("other error")) {
		t.Fatal("non-HTTP error reported as precondition failed")
	}

	logBody, err := fetchSandboxLog(context.Background(), client, "job-log", "stdout.log", 1024)
	if err != nil {
		t.Fatalf("fetchSandboxLog error: %v", err)
	}
	if logBody != "full stdout log payload" {
		t.Fatalf("logBody = %q, want full stdout log payload", logBody)
	}

	if _, err := fetchSandboxLog(context.Background(), client, "missing", "stdout.log", 1024); err == nil {
		t.Fatal("expected error for missing log artifact")
	}
}
