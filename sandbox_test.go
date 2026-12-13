package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/cockpit"
	"hatchery/internal/executil"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/trajectory"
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

func TestEnsureSandboxImage_UnixSocketAndRunnerBinding(t *testing.T) {
	// Use a short directory under /tmp to stay well within macOS's 104-byte sun_path limit.
	sockDir, err := os.MkdirTemp("/tmp", "hrun-")
	if err != nil {
		t.Fatalf("mkdir temp socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "r.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu             sync.Mutex
		gotEnsureReqs  []ensureImageRequest
		gotStepReqs    []microvm.Request
		nextEnsureResp ensureImageResponse
		nextEnsureCode int
		nextEnsureMsg  string
		ensureDelay    time.Duration
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/images/ensure", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req ensureImageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotEnsureReqs = append(gotEnsureReqs, req)
		delay := ensureDelay
		code := nextEnsureCode
		msg := nextEnsureMsg
		resp := nextEnsureResp
		mu.Unlock()

		if delay > 0 {
			time.Sleep(delay)
		}
		if code != 0 && code != http.StatusOK {
			http.Error(w, msg, code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/jobs/", func(w http.ResponseWriter, r *http.Request) {
		var req microvm.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotStepReqs = append(gotStepReqs, req)
		mu.Unlock()
		jobID := strings.TrimPrefix(r.URL.Path, "/jobs/")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(microvm.Result{ID: jobID, State: "completed"})
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	// Intentionally configure a tiny 40ms client.Timeout to prove ensureSandboxImage
	// ignores the 10s polling Timeout so slow cold Docker builds succeed.
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "unix", sockPath)
			},
		},
		Timeout: 40 * time.Millisecond,
	}

	const jobID = "550e8400-e29b-41d4-a716-446655440000-intake-1"

	// 1. Explicit Dockerfile with delay exceeding client.Timeout.
	mu.Lock()
	ensureDelay = 90 * time.Millisecond
	nextEnsureCode = http.StatusOK
	nextEnsureResp = ensureImageResponse{Image: "sachin-hatchery-0123456789abcdef.ext4", CacheHit: false}
	mu.Unlock()

	img, err := ensureSandboxImage(context.Background(), client, jobID, "sachin/hatchery", "  deploy/ci.Dockerfile  ")
	if err != nil {
		t.Fatalf("ensureSandboxImage explicit dockerfile: %v", err)
	}
	if img != "sachin-hatchery-0123456789abcdef.ext4" {
		t.Fatalf("image = %q, want sachin-hatchery-0123456789abcdef.ext4", img)
	}

	// 2. Empty fallback (neither explicit dockerfile nor .hatchery/Dockerfile exists).
	mu.Lock()
	ensureDelay = 0
	nextEnsureResp = ensureImageResponse{Image: "", CacheHit: false}
	mu.Unlock()

	img, err = ensureSandboxImage(context.Background(), client, jobID, "sachin/hatchery-test", "")
	if err != nil {
		t.Fatalf("ensureSandboxImage fallback: %v", err)
	}
	if img != "" {
		t.Fatalf("fallback image = %q, want empty", img)
	}

	// 3. HTTP error from runner surfaces as *sandboxHTTPError.
	mu.Lock()
	nextEnsureCode = http.StatusBadRequest
	nextEnsureMsg = "configured dockerfile not found"
	mu.Unlock()

	_, err = ensureSandboxImage(context.Background(), client, jobID, "sachin/hatchery", "missing.Dockerfile")
	var httpErr *sandboxHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadRequest || !strings.Contains(httpErr.Message, "not found") {
		t.Fatalf("got err=%v, want 400 sandboxHTTPError", err)
	}

	// 4. Invalid image name returned by server is rejected fail-closed.
	mu.Lock()
	nextEnsureCode = http.StatusOK
	nextEnsureResp = ensureImageResponse{Image: "../escape.ext4"}
	mu.Unlock()
	if _, err := ensureSandboxImage(context.Background(), client, jobID, "sachin/hatchery", "deploy/ci.Dockerfile"); err == nil {
		t.Fatal("expected error for invalid image name from runner")
	}

	// 5. Validation errors for missing client/jobID/repo.
	if _, err := ensureSandboxImage(context.Background(), nil, jobID, "sachin/hatchery", ""); err == nil {
		t.Fatal("expected error for nil client")
	}
	if _, err := ensureSandboxImage(context.Background(), client, "", "sachin/hatchery", ""); err == nil {
		t.Fatal("expected error for empty jobID")
	}
	if _, err := ensureSandboxImage(context.Background(), client, jobID, "", ""); err == nil {
		t.Fatal("expected error for empty repo")
	}

	// 6. httpSandboxRunner.withImage binds image onto RunStep when req.Image is unset,
	// preserves explicit req.Image, and EnsureImage calls the Unix socket endpoint.
	mu.Lock()
	nextEnsureCode = http.StatusOK
	nextEnsureResp = ensureImageResponse{Image: "sachin-hatchery-fedcba9876543210.ext4", CacheHit: true}
	mu.Unlock()

	runner := httpSandboxRunner{client: client}
	ensured, err := runner.EnsureImage(context.Background(), jobID, "sachin/hatchery", "deploy/ci.Dockerfile")
	if err != nil || ensured != "sachin-hatchery-fedcba9876543210.ext4" {
		t.Fatalf("httpSandboxRunner.EnsureImage = (%q, %v)", ensured, err)
	}

	ctx := newFakeHatchetContext(context.Background(), "550e8400-e29b-41d4-a716-446655440000")
	bound := runner.withImage(ensured)
	if _, err := bound.RunStep(ctx, "implement", 1, microvm.Request{Command: "make check"}); err != nil {
		t.Fatalf("bound.RunStep default image: %v", err)
	}
	if _, err := bound.RunStep(ctx, "implement", 2, microvm.Request{Command: "make check", Image: "explicit-override-1111111111111111.ext4"}); err != nil {
		t.Fatalf("bound.RunStep explicit image: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotEnsureReqs) < 2 || gotEnsureReqs[0].JobID != jobID || gotEnsureReqs[0].Repo != "sachin/hatchery" || gotEnsureReqs[0].Dockerfile != "deploy/ci.Dockerfile" {
		t.Fatalf("unexpected ensure requests: %+v", gotEnsureReqs)
	}
	if len(gotStepReqs) != 2 || gotStepReqs[0].Image != ensured || gotStepReqs[1].Image != "explicit-override-1111111111111111.ext4" {
		t.Fatalf("unexpected step requests: %+v", gotStepReqs)
	}
}

func TestHTTPStagingCDClientAndRuntimeEnvWiring(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	var gotReq stagingCDDeployRequest
	var nextCode int
	var nextBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/deploy-staging" {
			http.Error(w, "bad route", http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(nextCode)
		_, _ = w.Write([]byte(nextBody))
	}))
	defer srv.Close()

	client := httpStagingCDClient{client: srv.Client(), baseURL: srv.URL}

	// 1. Success returning version.
	nextCode = http.StatusOK
	nextBody = `{"status":"ok","sha":"` + sha + `","version":"` + sha + ` 2026-12-10T10:00:00Z","already_deployed":false}`
	ver, err := client.DeployStaging(context.Background(), sha)
	if err != nil || ver != sha+" 2026-12-10T10:00:00Z" || gotReq.MinSHA != sha {
		t.Fatalf("DeployStaging = (%q, %v) req=%+v", ver, err, gotReq)
	}

	// 2. Fallback to SHA when version empty.
	nextBody = `{"status":"ok","sha":"` + sha + `"}`
	ver, err = client.DeployStaging(context.Background(), "")
	if err != nil || ver != sha {
		t.Fatalf("DeployStaging sha fallback = (%q, %v)", ver, err)
	}

	// 3. Empty version and SHA fails closed.
	nextBody = `{"status":"ok"}`
	if _, err := client.DeployStaging(context.Background(), sha); err == nil {
		t.Fatal("expected error for empty version and sha")
	}

	// 4. Non-200 JSON error and plain error surface message.
	nextCode = http.StatusBadGateway
	nextBody = `{"status":"error","error":"CI red on main"}`
	if _, err := client.DeployStaging(context.Background(), sha); err == nil || !strings.Contains(err.Error(), "CI red on main") {
		t.Fatalf("expected JSON error message, got %v", err)
	}
	nextCode = http.StatusConflict
	nextBody = "not an ancestor"
	if _, err := client.DeployStaging(context.Background(), sha); err == nil || !strings.Contains(err.Error(), "not an ancestor") {
		t.Fatalf("expected plain error message, got %v", err)
	}

	// 5. Nil client fails closed.
	if _, err := (httpStagingCDClient{}).DeployStaging(context.Background(), sha); err == nil {
		t.Fatal("expected error for nil http client")
	}

	// 6. Unix socket wiring via HATCHERY_CD_SOCK.
	sockDir, err := os.MkdirTemp("/tmp", "hcd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "cd.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	unixSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","sha":"` + sha + `","version":"` + sha + ` 2026-12-10T11:00:00Z"}`))
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = unixSrv.Serve(ln) }()
	defer func() { _ = unixSrv.Close() }()

	t.Setenv("HATCHERY_CD_SOCK", sockPath)
	cdClient := newStagingCDClient()
	ver, err = cdClient.DeployStaging(context.Background(), sha)
	if err != nil || ver != sha+" 2026-12-10T11:00:00Z" {
		t.Fatalf("unix DeployStaging = (%q, %v)", ver, err)
	}

	// 7. newDevFlowRuntime enables stagingCD on prod and disables it on staging.
	t.Setenv("HATCHERY_PROMPTS_DIR", "prompts")
	t.Setenv("HATCHERY_PROJECTS_FILE", "")
	t.Setenv("LINEAR_CLIENT_ID", "")
	t.Setenv("LINEAR_CLIENT_SECRET", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("HATCHERY_ENV", "prod")
	prodRT, err := newDevFlowRuntime(nil, nil, nil)
	if err != nil {
		t.Fatalf("newDevFlowRuntime(prod): %v", err)
	}
	if prodRT.stagingCD == nil {
		t.Fatal("expected prod runtime to configure stagingCD")
	}

	t.Setenv("HATCHERY_ENV", "staging")
	stagingRT, err := newDevFlowRuntime(nil, nil, nil)
	if err != nil {
		t.Fatalf("newDevFlowRuntime(staging): %v", err)
	}
	if stagingRT.stagingCD != nil {
		t.Fatal("expected staging runtime to leave stagingCD nil")
	}
}

type recordedCockpitEvent struct {
	topic string
	env   cockpit.StreamEnvelope
}

type fakeCockpitPublisher struct {
	mu      sync.Mutex
	events  []recordedCockpitEvent
	failErr error
}

func (f *fakeCockpitPublisher) Publish(_ context.Context, topic string, env cockpit.StreamEnvelope) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return f.failErr
	}
	f.events = append(f.events, recordedCockpitEvent{topic: topic, env: env})
	return nil
}

func (f *fakeCockpitPublisher) snapshot() []recordedCockpitEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedCockpitEvent, len(f.events))
	copy(out, f.events)
	return out
}

func TestFetchSandboxLogRange(t *testing.T) {
	payload := []byte("0123456789abcdefghij")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jobs/job-206/artifacts/stdout.log", "/jobs/job-206/artifacts/stderr.log":
			http.ServeContent(w, r, "log", time.Time{}, bytes.NewReader(payload))
		case "/jobs/job-200/artifacts/stdout.log":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		case "/jobs/job-416/artifacts/stdout.log":
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		case "/jobs/job-404/artifacts/stdout.log":
			http.NotFound(w, r)
		case "/jobs/job-500/artifacts/stdout.log":
			http.Error(w, "disk error", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	client := newRedirectClient(t, srv)

	// 206 Partial Content incremental reads (stdout.log and stderr.log).
	chunk1, next1, err := fetchSandboxLogRange(context.Background(), client, "job-206", "stdout.log", 0, 10)
	if err != nil || string(chunk1) != "0123456789" || next1 != 10 {
		t.Fatalf("206 chunk1 = (%q, %d, %v), want (0123456789, 10, nil)", chunk1, next1, err)
	}
	stderrChunk, stderrNext, err := fetchSandboxLogRange(context.Background(), client, "job-206", "stderr.log", 5, 5)
	if err != nil || string(stderrChunk) != "56789" || stderrNext != 10 {
		t.Fatalf("206 stderrChunk = (%q, %d, %v), want (56789, 10, nil)", stderrChunk, stderrNext, err)
	}
	chunk2, next2, err := fetchSandboxLogRange(context.Background(), client, "job-206", "stdout.log", next1, 64)
	if err != nil || string(chunk2) != "abcdefghij" || next2 != 20 {
		t.Fatalf("206 chunk2 = (%q, %d, %v), want (abcdefghij, 20, nil)", chunk2, next2, err)
	}
	// Reading past EOF triggers 416 from ServeContent -> graceful empty slice.
	chunkEOF, nextEOF, err := fetchSandboxLogRange(context.Background(), client, "job-206", "stdout.log", next2, 64)
	if err != nil || len(chunkEOF) != 0 || nextEOF != 20 {
		t.Fatalf("206 EOF = (%q, %d, %v), want (empty, 20, nil)", chunkEOF, nextEOF, err)
	}

	// 200 OK slices cleanly from offset and handles offset >= len.
	okChunk, okNext, err := fetchSandboxLogRange(context.Background(), client, "job-200", "stdout.log", 10, 64)
	if err != nil || string(okChunk) != "abcdefghij" || okNext != 20 {
		t.Fatalf("200 slice = (%q, %d, %v), want (abcdefghij, 20, nil)", okChunk, okNext, err)
	}
	okEmpty, okEmptyNext, err := fetchSandboxLogRange(context.Background(), client, "job-200", "stdout.log", 20, 64)
	if err != nil || len(okEmpty) != 0 || okEmptyNext != 20 {
		t.Fatalf("200 past-eof = (%q, %d, %v), want (empty, 20, nil)", okEmpty, okEmptyNext, err)
	}

	// Explicit 416 and 404 return nil, offset, nil.
	if c, n, err := fetchSandboxLogRange(context.Background(), client, "job-416", "stdout.log", 5, 10); err != nil || len(c) != 0 || n != 5 {
		t.Fatalf("416 = (%q, %d, %v)", c, n, err)
	}
	if c, n, err := fetchSandboxLogRange(context.Background(), client, "job-404", "stdout.log", 5, 10); err != nil || len(c) != 0 || n != 5 {
		t.Fatalf("404 = (%q, %d, %v)", c, n, err)
	}

	// 500 surfaces as sandboxHTTPError.
	if _, _, err := fetchSandboxLogRange(context.Background(), client, "job-500", "stdout.log", 0, 10); err == nil {
		t.Fatal("expected error for 500 status")
	}
}

func TestSandboxPollerLiveRangeTailAndHeartbeats(t *testing.T) {
	const runID = "550e8400-e29b-41d4-a716-446655440099"
	secretTok := "ghp_" + strings.Repeat("S3cR", 7)

	chunk1Lines := strings.Join([]string{
		`{"event":"init","conversation_id":"conv-live","init":{"cwd":"/work/workspace","model":"gemini-4-neon-high"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"tool","tool_name":"update_focus","tool_info":{"name":"update_focus","parameters":{"focus":"Inspecting sandbox tailing (` + secretTok + `)"}}}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","parameters":{"Path":"/work/workspace/sandbox.go"}}}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"tool","tool_name":"edit_file","tool_info":{"name":"edit_file","parameters":{"Path":"/work/workspace/sandbox.go","Target":"old","Replacement":"new1\nnew2"}}}}`,
	}, "\n") + "\n"
	chunk2Lines := strings.Join([]string{
		`{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"tool","tool_name":"run_command","duration_seconds":1.2,"tool_info":{"name":"run_command","parameters":{"CommandLine":"go test ./..."},"output":"ok"}}}`,
		`{"event":"step_update","step_update":{"step_index":5,"state":"DONE","step_type":"agent_response","text_delta":"done","usage":{"input_tokens":1000,"output_tokens":200,"total_tokens":1200}}}`,
		`{"event":"result","result":{"conversation_id":"conv-live","status":"SUCCESS","structured_output":{"verdict":"revise","summary":"Handle edge case","findings":[{"severity":"high","path":"/work/workspace/sandbox.go","line":42,"message":"Check 416"}]},"usage":{"input_tokens":1200,"output_tokens":300,"total_tokens":1500}}}`,
	}, "\n") // intentionally no trailing newline to test Flush()

	var (
		mu      sync.Mutex
		logData []byte
		stepNum int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/artifacts/stdout.log") {
			mu.Lock()
			buf := append([]byte(nil), logData...)
			mu.Unlock()
			http.ServeContent(w, r, "stdout.log", time.Time{}, bytes.NewReader(buf))
			return
		}
		mu.Lock()
		stepNum++
		n := stepNum
		logLen := int64(len(logData))
		mu.Unlock()

		switch n {
		case 1:
			http.Error(w, "sandbox runner is busy", http.StatusConflict)
		case 2:
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "job-live", State: "running", StdoutBytes: logLen, ArtifactDir: "/jobs/job-live"})
		case 3:
			mu.Lock()
			logData = append(logData, []byte(chunk1Lines)...)
			logLen = int64(len(logData))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "job-live", State: "running", StdoutBytes: logLen, ArtifactDir: "/jobs/job-live"})
		case 4, 5:
			// No new stdout bytes: tests live -> thinking -> stalled transitions.
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "job-live", State: "running", StdoutBytes: logLen, ArtifactDir: "/jobs/job-live"})
		case 6:
			http.Error(w, "runner restarting", http.StatusServiceUnavailable)
		case 7:
			mu.Lock()
			logData = append(logData, []byte(chunk2Lines)...)
			logLen = int64(len(logData))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "job-live", State: "completed", StdoutBytes: logLen, ArtifactDir: "/jobs/job-live"})
		}
	}))
	defer srv.Close()

	baseTime := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)
	now := baseTime
	pub := &fakeCockpitPublisher{}
	ctx := newFakeHatchetContext(context.Background(), runID)

	p := &sandboxPoller{
		ctx:     ctx,
		client:  srv.Client(),
		id:      "job-live",
		url:     srv.URL + "/jobs/job-live",
		payload: []byte(`{"command":"agy -p hi"}`),
		method:  http.MethodPut,
		nowFn:   func() time.Time { return now },
		stream: &sandboxStreamContext{
			accumulator: trajectory.NewStreamAccumulator("/work/workspace"),
			publisher:   pub,
			runID:       runID,
			issueID:     "SAC-427",
			repo:        "sachin/hatchery",
			phase:       "build",
			stepID:      "code-review",
			stepTitle:   "Adversary code review",
			model:       "gemini-4-neon-high",
			modelsCfg:   models.DefaultConfig(),
			slot:        sandboxSlotLinuxVM,
		},
	}

	// Step 1: 409 busy -> HeartbeatQueued.
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 1: done=%v err=%v", done, err)
	}
	// Step 2: PUT accepted -> HeartbeatLive.
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 2: done=%v err=%v", done, err)
	}
	// Step 3: chunk1 tailed -> FOCUS, READ, EDIT published & milestones logged.
	now = now.Add(2 * time.Second)
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 3: done=%v err=%v", done, err)
	}
	// Step 4: +20s idle -> HeartbeatThinking (LLM thinking).
	now = now.Add(20 * time.Second)
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 4: done=%v err=%v", done, err)
	}
	// Step 5: +65s total idle -> stays HeartbeatThinking via keepalive (healthy LLM turn does not false-stall at 60s).
	now = now.Add(45 * time.Second)
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 5: done=%v err=%v", done, err)
	}
	// Step 6: 503 unreachable -> immediately HeartbeatStalled (vmHealthy=false).
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 6: done=%v err=%v", done, err)
	}
	// Step 7: completed -> drains chunk2 and flushes trailing VERDICT.
	done, res, err := p.step()
	if !done || err != nil || res.State != "completed" {
		t.Fatalf("step 7: done=%v err=%v res=%+v", done, err, res)
	}

	events := pub.snapshot()
	var (
		heartbeats []cockpit.HeartbeatState
		activities []trajectory.SemanticKind
		verdicts   []*cockpit.AdversaryFindingsPayload
		costs      []*cockpit.CostUpdatePayload
	)
	for _, ev := range events {
		if ev.topic != cockpit.RunStreamTopic(runID) {
			t.Fatalf("topic = %q, want %q", ev.topic, cockpit.RunStreamTopic(runID))
		}
		raw, _ := json.Marshal(ev.env)
		if strings.Contains(string(raw), secretTok) {
			t.Fatalf("published envelope leaked secret: %s", string(raw))
		}
		switch ev.env.Type {
		case cockpit.EventHeartbeat:
			heartbeats = append(heartbeats, ev.env.Heartbeat.State)
		case cockpit.EventActivity:
			activities = append(activities, ev.env.Activity.Kind)
		case cockpit.EventAdversaryFindings:
			verdicts = append(verdicts, ev.env.AdversaryFindings)
		case cockpit.EventCostUpdate:
			costs = append(costs, ev.env.CostUpdate)
		}
	}

	wantHBs := []cockpit.HeartbeatState{
		cockpit.HeartbeatQueued,
		cockpit.HeartbeatLive,
		cockpit.HeartbeatThinking,
		cockpit.HeartbeatThinking,
		cockpit.HeartbeatStalled,
	}
	if len(heartbeats) != len(wantHBs) {
		t.Fatalf("heartbeats = %v, want %v", heartbeats, wantHBs)
	}
	for i := range wantHBs {
		if heartbeats[i] != wantHBs[i] {
			t.Fatalf("heartbeats[%d] = %q, want %q (all=%v)", i, heartbeats[i], wantHBs[i], heartbeats)
		}
	}

	seenAct := map[trajectory.SemanticKind]bool{}
	for _, k := range activities {
		seenAct[k] = true
	}
	for _, want := range []trajectory.SemanticKind{
		trajectory.SemanticFocus,
		trajectory.SemanticRead,
		trajectory.SemanticEdit,
		trajectory.SemanticVerify,
	} {
		if !seenAct[want] {
			t.Fatalf("missing activity kind %q in %v", want, activities)
		}
	}
	if len(verdicts) != 1 || verdicts[0].Verdict != "revise" || len(verdicts[0].Findings) != 1 {
		t.Fatalf("unexpected verdicts: %+v", verdicts)
	}
	if len(costs) == 0 || costs[len(costs)-1].TotalTokens != 1500 {
		t.Fatalf("unexpected cost updates: %+v", costs)
	}

	logs := ctx.allLogs()
	if strings.Contains(logs, secretTok) {
		t.Fatalf("milestone logs leaked secret:\n%s", logs)
	}
	for _, wantLog := range []string{"[live:code-review] FOCUS:", "[live:code-review] EDIT:", "[live:code-review] VERIFY:", "[live:code-review] VERDICT:"} {
		if !strings.Contains(logs, wantLog) {
			t.Fatalf("expected milestone log %q in:\n%s", wantLog, logs)
		}
	}
}

func TestSandboxPollerFailOpenPublisherError(t *testing.T) {
	const runID = "550e8400-e29b-41d4-a716-4466554400aa"
	line := `{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"make check"}}}}` + "\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/artifacts/stdout.log") {
			http.ServeContent(w, r, "stdout.log", time.Time{}, bytes.NewReader([]byte(line)))
			return
		}
		_ = json.NewEncoder(w).Encode(microvm.Result{
			ID:          "job-failopen",
			State:       "completed",
			StdoutBytes: int64(len(line)),
			ArtifactDir: "/jobs/job-failopen",
		})
	}))
	defer srv.Close()

	pub := &fakeCockpitPublisher{failErr: errors.New("streams unavailable")}
	ctx := newFakeHatchetContext(context.Background(), runID)

	res, err := executeSandboxWithIDAndStream(ctx, newRedirectClient(t, srv), "job-failopen", microvm.Request{Command: "make check"}, &sandboxStreamContext{
		publisher: pub,
		runID:     runID,
		issueID:   "SAC-427",
		phase:     "build",
		stepID:    "implement",
	})
	if err != nil || res.State != "completed" {
		t.Fatalf("expected fail-open success, got res=%+v err=%v", res, err)
	}
	if !strings.Contains(ctx.allLogs(), "[cockpit] publish") {
		t.Fatalf("expected non-fatal cockpit publish warning in logs:\n%s", ctx.allLogs())
	}
}

func TestSandboxTenantEnvTagging(t *testing.T) {
	const runID = "550e8400-e29b-41d4-a716-4466554400cc"

	var (
		mu       sync.Mutex
		captured []microvm.Request
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req microvm.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		captured = append(captured, req)
		mu.Unlock()
		jobID := strings.TrimPrefix(r.URL.Path, "/jobs/")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(microvm.Result{ID: jobID, State: "completed"})
	}))
	defer srv.Close()

	client := newRedirectClient(t, srv)
	ctx := newFakeHatchetContext(context.Background(), runID)

	popLast := func(t *testing.T) microvm.Request {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(captured) == 0 {
			t.Fatal("expected captured microvm.Request, got none")
		}
		last := captured[len(captured)-1]
		return last
	}

	t.Run("defaults to prod when HATCHERY_ENV is unset", func(t *testing.T) {
		t.Setenv("HATCHERY_ENV", "")

		if _, err := executeSandbox(ctx, client, microvm.Request{Command: "echo one"}); err != nil {
			t.Fatalf("executeSandbox: %v", err)
		}
		if got := popLast(t).TenantEnv; got != microvm.TenantEnvProd {
			t.Fatalf("executeSandbox TenantEnv = %q, want %q", got, microvm.TenantEnvProd)
		}

		runner := httpSandboxRunner{client: client}
		if _, err := runner.RunStep(ctx, "intake", 1, microvm.Request{Command: "echo two"}); err != nil {
			t.Fatalf("runner.RunStep: %v", err)
		}
		if got := popLast(t).TenantEnv; got != microvm.TenantEnvProd {
			t.Fatalf("runner.RunStep TenantEnv = %q, want %q", got, microvm.TenantEnvProd)
		}

		if _, err := runStandaloneSandboxJob(ctx, client, devFlowRuntime{sandbox: runner}, workspaceInput{
			Command: "echo standalone",
			Stage:   "smoke",
			Cycle:   1,
		}); err != nil {
			t.Fatalf("runStandaloneSandboxJob: %v", err)
		}
		if got := popLast(t).TenantEnv; got != microvm.TenantEnvProd {
			t.Fatalf("runStandaloneSandboxJob TenantEnv = %q, want %q", got, microvm.TenantEnvProd)
		}
	})

	t.Run("resolves staging from HATCHERY_ENV=staging", func(t *testing.T) {
		t.Setenv("HATCHERY_ENV", "  STAGING  ")

		if _, err := executeSandboxStep(ctx, client, "plan", 1, microvm.Request{Command: "echo stg"}); err != nil {
			t.Fatalf("executeSandboxStep: %v", err)
		}
		if got := popLast(t).TenantEnv; got != microvm.TenantEnvStaging {
			t.Fatalf("executeSandboxStep TenantEnv = %q, want %q", got, microvm.TenantEnvStaging)
		}

		runner := httpSandboxRunner{client: client}
		if _, err := runner.RunStep(ctx, "implement", 1, microvm.Request{Command: "echo stg-runner"}); err != nil {
			t.Fatalf("runner.RunStep: %v", err)
		}
		if got := popLast(t).TenantEnv; got != microvm.TenantEnvStaging {
			t.Fatalf("runner.RunStep TenantEnv = %q, want %q", got, microvm.TenantEnvStaging)
		}

		if _, err := runStandaloneSandboxJob(ctx, client, devFlowRuntime{sandbox: runner}, workspaceInput{
			Command: "echo standalone-stg",
		}); err != nil {
			t.Fatalf("runStandaloneSandboxJob: %v", err)
		}
		if got := popLast(t).TenantEnv; got != microvm.TenantEnvStaging {
			t.Fatalf("runStandaloneSandboxJob TenantEnv = %q, want %q", got, microvm.TenantEnvStaging)
		}
	})

	t.Run("resolves tenantEnv configured on httpSandboxRunner and runtime workerEnv", func(t *testing.T) {
		t.Setenv("HATCHERY_ENV", "prod")

		runner := (httpSandboxRunner{client: client}).withTenantEnv("staging")
		if _, err := runner.RunStep(ctx, "design", 1, microvm.Request{Command: "echo runner-stg"}); err != nil {
			t.Fatalf("runner.RunStep: %v", err)
		}
		if got := popLast(t).TenantEnv; got != microvm.TenantEnvStaging {
			t.Fatalf("configured runner TenantEnv = %q, want %q", got, microvm.TenantEnvStaging)
		}

		rt := (devFlowRuntime{
			sandbox:   httpSandboxRunner{client: client},
			workerEnv: "staging",
		}).withProjectImage("")
		if _, err := rt.sandbox.RunStep(ctx, "design", 2, microvm.Request{Command: "echo rt-stg"}); err != nil {
			t.Fatalf("rt.sandbox.RunStep: %v", err)
		}
		if got := popLast(t).TenantEnv; got != microvm.TenantEnvStaging {
			t.Fatalf("runtime workerEnv TenantEnv = %q, want %q", got, microvm.TenantEnvStaging)
		}
	})

	t.Run("preserves explicit req.TenantEnv and rejects invalid explicit values", func(t *testing.T) {
		t.Setenv("HATCHERY_ENV", "staging")

		runner := (httpSandboxRunner{client: client}).withTenantEnv("staging")
		if _, err := runner.RunStep(ctx, "verify", 1, microvm.Request{
			Command:   "echo explicit-prod",
			TenantEnv: microvm.TenantEnvProd,
		}); err != nil {
			t.Fatalf("explicit prod RunStep: %v", err)
		}
		if got := popLast(t).TenantEnv; got != microvm.TenantEnvProd {
			t.Fatalf("explicit prod TenantEnv = %q, want %q", got, microvm.TenantEnvProd)
		}

		t.Setenv("HATCHERY_ENV", "prod")
		if _, err := executeSandbox(ctx, client, microvm.Request{
			Command:   "echo explicit-staging",
			TenantEnv: microvm.TenantEnvStaging,
		}); err != nil {
			t.Fatalf("explicit staging executeSandbox: %v", err)
		}
		if got := popLast(t).TenantEnv; got != microvm.TenantEnvStaging {
			t.Fatalf("explicit staging TenantEnv = %q, want %q", got, microvm.TenantEnvStaging)
		}

		if _, err := executeSandbox(ctx, client, microvm.Request{
			Command:   "echo bad-tenant",
			TenantEnv: "canary",
		}); err == nil || !strings.Contains(err.Error(), "tenant_env") {
			t.Fatalf("expected validation error for invalid explicit TenantEnv, got %v", err)
		}
	})
}

func TestExecuteSandboxStep_ReattachesOnPromptDriftConflictAndProbesCompleted(t *testing.T) {
	const runID = "550e8400-e29b-41d4-a716-4466554400dd"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jobID := strings.TrimPrefix(r.URL.Path, "/jobs/")
		switch r.Method {
		case http.MethodPut:
			http.Error(w, "job ID was submitted with a different request", http.StatusConflict)
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			code := 0
			_ = json.NewEncoder(w).Encode(microvm.Result{
				ID:          jobID,
				State:       "completed",
				ArtifactDir: "/var/lib/hatchery-firecracker/jobs/" + jobID,
				Stdout:      "replayed-ok\n",
				ExitStatus:  &code,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newRedirectClient(t, srv)
	ctx := newFakeHatchetContext(context.Background(), runID)

	res, err := executeSandboxStep(ctx, client, "design", 1, microvm.Request{Command: "echo updated-prompt"})
	if err != nil || res.State != "completed" || !strings.Contains(res.Stdout, "replayed-ok") {
		t.Fatalf("executeSandboxStep replay reuse = (%+v, %v)", res, err)
	}

	runner := httpSandboxRunner{client: client}
	probed, ok := runner.ProbeCompletedStep(ctx, "push-design-feedback", 1)
	if !ok || !strings.HasSuffix(probed.ID, "-push-design-feedback-1") {
		t.Fatalf("ProbeCompletedStep = (%+v, %v), want completed push-design-feedback-1", probed, ok)
	}
}

func TestSandboxPollerActiveToolAndLongDemoNeverFalseStalls(t *testing.T) {
	t.Parallel()

	const runID = "550e8400-e29b-41d4-a716-4466554400ee"
	chunkStart := `{"event":"step_update","step_update":{"step_index":10,"step_type":"tool","state":"ACTIVE","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"sh .hatchery/demo/run.sh"}}}}` + "\n"
	chunkDone := `{"event":"step_update","step_update":{"step_index":10,"step_type":"tool","state":"DONE","tool_name":"run_command","duration_seconds":300,"tool_info":{"name":"run_command","parameters":{"CommandLine":"sh .hatchery/demo/run.sh"}}}}` + "\n"

	var stdoutData string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cur := stdoutData
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/artifacts/stdout.log") {
			http.ServeContent(w, r, "stdout.log", time.Unix(0, 0), strings.NewReader(cur))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(microvm.Result{
			ID:          "job-demo-long",
			State:       "running",
			StdoutBytes: int64(len(cur)),
			ArtifactDir: "/var/lib/hatchery-firecracker/jobs/job-demo-long",
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
	pub := &fakeCockpitPublisher{}
	p := &sandboxPoller{
		ctx:     newFakeHatchetContext(context.Background(), runID),
		client:  newRedirectClient(t, srv),
		id:      "job-demo-long",
		url:     "http://runner/jobs/job-demo-long",
		payload: []byte(`{"command":"agy ..."}`),
		method:  http.MethodPut,
		nowFn:   func() time.Time { return now },
		stream: &sandboxStreamContext{
			accumulator: trajectory.NewStreamAccumulator("/work/workspace"),
			publisher:   pub,
			runID:       runID,
			issueID:     "SAC-351",
			repo:        "sachin/polestr",
			phase:       "build",
			stepID:      "apply-change",
			model:       "gemini-4-neon-high",
			modelsCfg:   models.DefaultConfig(),
			slot:        sandboxSlotLinuxVM,
		},
	}

	// Step 1: PUT starts -> LLM thinking (live)
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 1: done=%v err=%v", done, err)
	}
	// Step 2: agy launches sh .hatchery/demo/run.sh -> Running demo (live)
	mu.Lock()
	stdoutData = chunkStart
	mu.Unlock()
	now = now.Add(2 * time.Second)
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 2: done=%v err=%v", done, err)
	}
	// Step 3: +5 minutes silent while demo runs -> keepalive fires, still LIVE Running demo (NOT stalled)
	now = now.Add(5 * time.Minute)
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 3: done=%v err=%v", done, err)
	}
	// Step 4: demo finishes -> back to LLM thinking; +30s later -> HeartbeatThinking
	mu.Lock()
	stdoutData = chunkStart + chunkDone
	mu.Unlock()
	now = now.Add(2 * time.Second)
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 4: done=%v err=%v", done, err)
	}
	now = now.Add(30 * time.Second)
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 5: done=%v err=%v", done, err)
	}
	// Step 6: +16m pure LLM silence -> genuinely stalled
	now = now.Add(16 * time.Minute)
	if done, _, err := p.step(); done || err != nil {
		t.Fatalf("step 6: done=%v err=%v", done, err)
	}

	var hbs []*cockpit.HeartbeatPayload
	for _, ev := range pub.snapshot() {
		if ev.env.Type == cockpit.EventHeartbeat && ev.env.Heartbeat != nil {
			hbs = append(hbs, ev.env.Heartbeat)
		}
	}
	if len(hbs) < 5 {
		t.Fatalf("expected >=5 heartbeats, got %d: %+v", len(hbs), hbs)
	}
	// Check 5m silent demo keepalive (index 2)
	if hbs[2].State != cockpit.HeartbeatLive || hbs[2].Action != "Running demo" || hbs[2].ActionSeconds < 300 || hbs[2].IdleSeconds != 0 {
		t.Fatalf("5m demo keepalive = %+v, want live Running demo action_seconds>=300 idle=0", hbs[2])
	}
	// Check +30s LLM thinking (index 4)
	if hbs[4].State != cockpit.HeartbeatThinking || hbs[4].Action != "LLM thinking" {
		t.Fatalf("30s LLM thinking = %+v, want thinking LLM thinking", hbs[4])
	}
	// Check +16m LLM silence -> stalled (last)
	if last := hbs[len(hbs)-1]; last.State != cockpit.HeartbeatStalled {
		t.Fatalf("16m LLM silence = %+v, want stalled", last)
	}
}
