//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hatchery/internal/microvm"
)

const (
	testJobID1      = "11111111-1111-1111-1111-111111111111"
	testJobID2      = "22222222-2222-2222-2222-222222222222"
	testJobIDCancel = "33333333-3333-3333-3333-333333333333"
	testJobIDArt    = "44444444-4444-4444-4444-444444444444"
	testJobIDOrphan = "55555555-5555-5555-5555-555555555555"
	testJobIDStale  = "66666666-6666-6666-6666-666666666666"
	testJobIDDone   = "77777777-7777-7777-7777-777777777777"
)

func setupRunnerDirs(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	origJobs, origInbox, origState, origJail := jobsDir, inboxDir, stateDir, jailDir
	jobsDir = filepath.Join(base, "jobs")
	inboxDir = filepath.Join(base, "inbox")
	stateDir = base
	jailDir = filepath.Join(base, "jail")
	for _, d := range []string{jobsDir, inboxDir, jailDir} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		jobsDir, inboxDir, stateDir, jailDir = origJobs, origInbox, origState, origJail
	})
}

func newTestMux(s *jobServer) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.runnerStatus)
	mux.HandleFunc("PUT /jobs/{id}", s.submit)
	mux.HandleFunc("GET /jobs/{id}", s.status)
	mux.HandleFunc("POST /jobs/{id}/cancel", s.cancel)
	mux.HandleFunc("GET /jobs/{id}/artifacts/{name}", s.artifact)
	mux.HandleFunc("POST /run", s.runSource)
	return mux
}

func TestSubmitValidationAndIdempotency(t *testing.T) {
	setupRunnerDirs(t)

	started := make(chan struct{})
	release := make(chan struct{})
	srv := &jobServer{
		checkSpaceFn: func() error { return nil },
		runVMFn: func(ctx context.Context, res *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
			close(started)
			select {
			case <-release:
				code := 0
				res.ExitStatus = &code
				res.Stage = "run"
				return nil
			case <-ctx.Done():
				return nil
			}
		},
	}
	mux := newTestMux(srv)

	// Invalid job ID.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/bad..id", strings.NewReader(`{"command":"echo ok"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid id status = %d, want 400", rec.Code)
	}

	// Unknown JSON field.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","extra":1}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400", rec.Code)
	}

	// Trailing JSON value.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok"}{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing json status = %d, want 400", rec.Code)
	}

	// Empty request fails Validate().
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty request status = %d, want 400", rec.Code)
	}

	// Valid submit starts job.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid submit status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	<-started

	// Idempotent re-submit with same request returns 200.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent submit status = %d, want 200", rec.Code)
	}

	// Re-submit same ID with different request returns 409 conflict.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo different"}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflicting submit status = %d, want 409", rec.Code)
	}

	// Different ID while runner is busy returns 409 busy.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID2, strings.NewReader(`{"command":"echo ok"}`)))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "runner is busy") {
		t.Fatalf("busy submit: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// Release VM and wait for completion.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+testJobID1, nil))
		var res microvm.Result
		_ = json.NewDecoder(rec.Body).Decode(&res)
		if res.State == "completed" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for job-1 to complete")
}

func TestCancelActiveJob(t *testing.T) {
	setupRunnerDirs(t)

	started := make(chan struct{})
	srv := &jobServer{
		checkSpaceFn: func() error { return nil },
		runVMFn: func(ctx context.Context, _ *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
			close(started)
			<-ctx.Done()
			return nil
		},
	}
	mux := newTestMux(srv)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobIDCancel, strings.NewReader(`{"command":"sleep 60"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("submit status = %d", rec.Code)
	}
	<-started

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/jobs/"+testJobIDCancel+"/cancel", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel status = %d", rec.Code)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+testJobIDCancel, nil))
		var res microvm.Result
		_ = json.NewDecoder(rec.Body).Decode(&res)
		if res.State == "cancelled" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for cancelled state")
}

func TestRunStateTransitions(t *testing.T) {
	setupRunnerDirs(t)

	t.Run("non-zero exit marks failed", func(t *testing.T) {
		dir := filepath.Join(jobsDir, "job-fail")
		_ = os.MkdirAll(dir, 0700)
		srv := &jobServer{
			runVMFn: func(_ context.Context, res *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
				code := 3
				res.ExitStatus = &code
				res.Stage = "run"
				return nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		srv.run(ctx, cancel, jobRecord{Result: microvm.Result{ID: "job-fail", State: "running", ArtifactDir: dir}}, microvm.Request{Command: "false"}, "", nil)
		rec, err := readRecord(dir)
		if err != nil || rec.State != "failed" || rec.FinishedAt == nil {
			t.Fatalf("record = %+v err = %v, want failed with FinishedAt", rec, err)
		}
	})

	t.Run("vm error marks failed", func(t *testing.T) {
		dir := filepath.Join(jobsDir, "job-err")
		_ = os.MkdirAll(dir, 0700)
		srv := &jobServer{
			runVMFn: func(_ context.Context, _ *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
				return errors.New("jailer crashed")
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		srv.run(ctx, cancel, jobRecord{Result: microvm.Result{ID: "job-err", State: "running", ArtifactDir: dir}}, microvm.Request{Command: "echo hi"}, "", nil)
		rec, err := readRecord(dir)
		if err != nil || rec.State != "failed" || !strings.Contains(rec.Error, "jailer crashed") {
			t.Fatalf("record = %+v err = %v", rec, err)
		}
	})

	t.Run("deadline exceeded marks timed out", func(t *testing.T) {
		dir := filepath.Join(jobsDir, "job-timeout")
		_ = os.MkdirAll(dir, 0700)
		srv := &jobServer{
			runVMFn: func(ctx context.Context, _ *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
				<-ctx.Done()
				return nil
			},
		}
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		srv.run(ctx, cancel, jobRecord{Result: microvm.Result{ID: "job-timeout", State: "running", ArtifactDir: dir}}, microvm.Request{Command: "sleep 60"}, "", nil)
		rec, err := readRecord(dir)
		if err != nil || !rec.TimedOut || rec.State != "failed" {
			t.Fatalf("record = %+v err = %v, want TimedOut=true and State=failed", rec, err)
		}
	})
}

func TestArtifactEndpointAndPathSafety(t *testing.T) {
	setupRunnerDirs(t)
	srv := &jobServer{}
	mux := newTestMux(srv)

	dir := filepath.Join(jobsDir, testJobIDArt)
	_ = os.MkdirAll(dir, 0700)
	_ = os.WriteFile(filepath.Join(dir, "stdout.log"), []byte("hello stdout\n"), 0600)
	_ = os.WriteFile(filepath.Join(dir, "workspace.ext4"), []byte("diskdata"), 0600)
	_ = writeRecord(dir, jobRecord{Result: microvm.Result{ID: testJobIDArt, State: "running", ArtifactDir: dir}})
	srv.activeID = testJobIDArt

	// Disallowed file (job.json) returns 404.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+testJobIDArt+"/artifacts/job.json", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disallowed artifact status = %d, want 404", rec.Code)
	}

	// Invalid job ID returns 404.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/bad..id/artifacts/stdout.log", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("invalid id artifact status = %d, want 404", rec.Code)
	}

	// stdout.log allowed while running.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+testJobIDArt+"/artifacts/stdout.log", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello stdout\n" {
		t.Fatalf("stdout artifact: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// workspace.ext4 blocked while running (409).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+testJobIDArt+"/artifacts/workspace.ext4", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("running workspace.ext4 status = %d, want 409", rec.Code)
	}

	// workspace.ext4 allowed once completed.
	srv.activeID = ""
	_ = writeRecord(dir, jobRecord{Result: microvm.Result{ID: testJobIDArt, State: "completed", ArtifactDir: dir}})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+testJobIDArt+"/artifacts/workspace.ext4", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "diskdata" {
		t.Fatalf("completed workspace.ext4: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestRecoverOrphansAndInterruptedJobs(t *testing.T) {
	setupRunnerDirs(t)

	// Orphan dir with no job.json should be removed.
	orphanDir := filepath.Join(jobsDir, testJobIDOrphan)
	_ = os.MkdirAll(orphanDir, 0700)

	// Stale running job should be marked interrupted.
	staleDir := filepath.Join(jobsDir, testJobIDStale)
	_ = os.MkdirAll(staleDir, 0700)
	_ = writeRecord(staleDir, jobRecord{Result: microvm.Result{ID: testJobIDStale, State: "running", ArtifactDir: staleDir}})

	// Completed job should remain untouched.
	doneDir := filepath.Join(jobsDir, testJobIDDone)
	_ = os.MkdirAll(doneDir, 0700)
	_ = writeRecord(doneDir, jobRecord{Result: microvm.Result{ID: testJobIDDone, State: "completed", ArtifactDir: doneDir}})

	// Non-job directory should be ignored.
	otherDir := filepath.Join(jobsDir, "not..valid")
	_ = os.MkdirAll(otherDir, 0700)

	srv := &jobServer{}
	if err := srv.recover(); err != nil {
		t.Fatalf("recover() error: %v", err)
	}

	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Fatalf("expected orphan dir to be removed, stat err = %v", err)
	}
	stale, err := readRecord(staleDir)
	if err != nil || stale.State != "interrupted" || stale.FinishedAt == nil {
		t.Fatalf("stale record = %+v err = %v, want interrupted", stale, err)
	}
	done, err := readRecord(doneDir)
	if err != nil || done.State != "completed" {
		t.Fatalf("done record = %+v err = %v, want completed", done, err)
	}
	if _, err := os.Stat(otherDir); err != nil {
		t.Fatalf("expected invalid-name dir to be left alone, err = %v", err)
	}
}

func TestBundlePathAndErrorResponses(t *testing.T) {
	setupRunnerDirs(t)

	// Empty bundle name returns empty path.
	if p, err := bundlePath(""); err != nil || p != "" {
		t.Fatalf("empty bundlePath = (%q, %v)", p, err)
	}
	// Missing bundle returns errWorkspace.
	if _, err := bundlePath("missing.tar.gz"); !errors.Is(err, errWorkspace) {
		t.Fatalf("missing bundle err = %v, want errWorkspace", err)
	}
	// Empty (0-byte) bundle returns size error.
	_ = os.WriteFile(filepath.Join(inboxDir, "empty.tar.gz"), nil, 0600)
	if _, err := bundlePath("empty.tar.gz"); err == nil || !strings.Contains(err.Error(), "between 1 byte") {
		t.Fatalf("empty bundle err = %v", err)
	}
	// Valid bundle succeeds.
	_ = os.WriteFile(filepath.Join(inboxDir, "good.tar.gz"), []byte("tarbytes"), 0600)
	if p, err := bundlePath("good.tar.gz"); err != nil || !strings.HasSuffix(p, "good.tar.gz") {
		t.Fatalf("valid bundle = (%q, %v)", p, err)
	}

	// validateStartResources covers disk space error, missing bundle, and missing/wrong-size ResumeFrom.
	srvErrSpace := &jobServer{checkSpaceFn: func() error { return errDiskSpace }}
	if _, _, err := srvErrSpace.validateStartResources(microvm.Request{Command: "echo ok"}); !errors.Is(err, errDiskSpace) {
		t.Fatalf("disk space err = %v, want errDiskSpace", err)
	}
	srvOKSpace := &jobServer{checkSpaceFn: func() error { return nil }}
	if _, _, err := srvOKSpace.validateStartResources(microvm.Request{Command: "echo ok", Bundle: "missing.tar.gz"}); !errors.Is(err, errWorkspace) {
		t.Fatalf("missing bundle err = %v, want errWorkspace", err)
	}
	if _, _, err := srvOKSpace.validateStartResources(microvm.Request{Command: "echo ok", ResumeFrom: testJobID1}); !errors.Is(err, errWorkspace) {
		t.Fatalf("missing resume workspace err = %v, want errWorkspace", err)
	}
	if _, _, err := srvOKSpace.validateStartResources(microvm.Request{Command: "echo ok", Bundle: "good.tar.gz"}); err != nil {
		t.Fatalf("valid start resources err = %v", err)
	}
	// Default checkFreeSpace runs against temp jobsDir without panicking.
	_ = checkFreeSpace()

	// writeStartError status code mapping.
	cases := []struct {
		err  error
		want int
	}{
		{errBusy, http.StatusConflict},
		{errConflict, http.StatusConflict},
		{errDiskSpace, http.StatusInsufficientStorage},
		{errWorkspace, http.StatusNotFound},
		{errRootfsImage, http.StatusNotFound},
		{errCredential, http.StatusPreconditionFailed},
		{errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		writeStartError(rec, tc.err)
		if rec.Code != tc.want {
			t.Errorf("writeStartError(%v) = %d, want %d", tc.err, rec.Code, tc.want)
		}
	}

	// tail truncates to microvm.PreviewBytes.
	logPath := filepath.Join(t.TempDir(), "stdout.log")
	content := bytes.Repeat([]byte("a"), microvm.PreviewBytes+100)
	_ = os.WriteFile(logPath, content, 0600)
	got, size := tail(logPath)
	if size != int64(len(content)) || len(got) != microvm.PreviewBytes {
		t.Fatalf("tail = (len=%d, size=%d), want (%d, %d)", len(got), size, microvm.PreviewBytes, len(content))
	}
}

func TestStepJobIDChainingAndCredentialInjection(t *testing.T) {
	setupRunnerDirs(t)
	credDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(credDir, credFileAgyOAuthToken), []byte("oauth-live-secret"), 0600)
	_ = os.WriteFile(filepath.Join(credDir, credFileForgejoToken), []byte("forgejo-live-secret"), 0600)

	var seenSecrets map[string]string
	var seenReq microvm.Request
	srv := &jobServer{
		credentialsDir: credDir,
		checkSpaceFn:   func() error { return nil },
		runVMFn: func(_ context.Context, res *microvm.Result, req microvm.Request, _ string, secrets map[string]string) error {
			seenReq = req
			seenSecrets = secrets
			code := 0
			res.ExitStatus = &code
			res.Stage = "run"
			return nil
		},
	}
	mux := newTestMux(srv)

	step1 := testJobID1 + "-intake-1"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+step1, strings.NewReader(`{"command":"git clone","model":"gemini-4-neon-medium","credentials":["agy","forgejo"]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("step1 submit status = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+step1, nil))
		var res microvm.Result
		_ = json.NewDecoder(rec.Body).Decode(&res)
		if res.State == "completed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if seenReq.Model != "gemini-4-neon-medium" || seenSecrets["AGY_OAUTH_TOKEN"] != "oauth-live-secret" || seenSecrets["FORGEJO_TOKEN"] != "forgejo-live-secret" {
		t.Fatalf("unexpected vm inputs: req=%+v secrets=%+v", seenReq, seenSecrets)
	}

	// Secrets must never be written to job.json.
	jobJSON, err := os.ReadFile(filepath.Join(jobsDir, step1, "job.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(jobJSON), "oauth-live-secret") || strings.Contains(string(jobJSON), "forgejo-live-secret") {
		t.Fatalf("job.json leaked secret: %s", jobJSON)
	}
}

func TestCustomRootfsImageValidationAndRunnerStatus(t *testing.T) {
	if got := imagesPath(); got != imagesDir {
		t.Fatalf("default imagesPath() = %q, want %q", got, imagesDir)
	}
	setupRunnerDirs(t)
	if err := os.MkdirAll(imagesPath(), 0700); err != nil {
		t.Fatal(err)
	}

	// Non-regular entries (directory, symlink) and empty files in images/ must be rejected.
	if err := os.Mkdir(filepath.Join(imagesPath(), "dir.ext4"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imagesPath(), "empty.ext4"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(stateDir, "outside.ext4")
	if err := os.WriteFile(targetFile, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetFile, filepath.Join(imagesPath(), "link.ext4")); err != nil {
		t.Fatal(err)
	}
	// Regular custom image.
	const customImg = "proj-go-1.26.ext4"
	if err := os.WriteFile(filepath.Join(imagesPath(), customImg), []byte("ext4-bytes"), 0600); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var seenImage string
	srv := &jobServer{
		checkSpaceFn: func() error { return nil },
		runVMFn: func(ctx context.Context, res *microvm.Result, req microvm.Request, _ string, _ map[string]string) error {
			seenImage = req.Image
			close(started)
			select {
			case <-release:
				code := 0
				res.ExitStatus = &code
				res.Stage = "run"
				return nil
			case <-ctx.Done():
				return nil
			}
		},
	}
	mux := newTestMux(srv)

	// Idle GET /status.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("idle /status code = %d, want 200", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"status":"ok","busy":false,"active_job_id":"","active_image":""}` {
		t.Fatalf("idle /status body = %s", got)
	}

	// Missing custom image -> 404.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","image":"missing.ext4"}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing image status = %d (%s), want 404", rec.Code, rec.Body.String())
	}

	// Directory as custom image -> 404.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","image":"dir.ext4"}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("directory image status = %d (%s), want 404", rec.Code, rec.Body.String())
	}

	// Empty (0-byte) file as custom image -> 404.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","image":"empty.ext4"}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("empty image status = %d (%s), want 404", rec.Code, rec.Body.String())
	}

	// Symlink as custom image -> 404.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","image":"link.ext4"}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("symlink image status = %d (%s), want 404", rec.Code, rec.Body.String())
	}

	// Invalid image name via HTTP -> 400.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","image":"../outside.ext4"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid image name status = %d (%s), want 400", rec.Code, rec.Body.String())
	}

	// Direct rootfsSourcePath rejects invalid name.
	if _, err := rootfsSourcePath("../outside.ext4"); !errors.Is(err, errRootfsImage) {
		t.Fatalf("rootfsSourcePath traversal err = %v, want errRootfsImage", err)
	}

	// Valid custom image starts job and populates GET /status while running.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","image":"`+customImg+`"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid custom image submit status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	<-started

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("busy /status code = %d, want 200", rec.Code)
	}
	var busyStatus runnerStatusResponse
	if err := json.NewDecoder(rec.Body).Decode(&busyStatus); err != nil {
		t.Fatalf("decode busy /status: %v", err)
	}
	if busyStatus.Status != "ok" || !busyStatus.Busy || busyStatus.ActiveJobID != testJobID1 || busyStatus.ActiveImage != customImg {
		t.Fatalf("busy /status = %+v, want busy with id=%s image=%s", busyStatus, testJobID1, customImg)
	}

	// Release VM and wait for completion; /status returns idle again.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+testJobID1, nil))
		var res microvm.Result
		_ = json.NewDecoder(rec.Body).Decode(&res)
		if res.State == "completed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if seenImage != customImg {
		t.Fatalf("runVMFn saw image = %q, want %q", seenImage, customImg)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if got := strings.TrimSpace(rec.Body.String()); got != `{"status":"ok","busy":false,"active_job_id":"","active_image":""}` {
		t.Fatalf("post-completion /status body = %s", got)
	}
}

func TestWorkspaceSizeCompatibilityAndDescribeArtifacts(t *testing.T) {
	setupRunnerDirs(t)
	srv := &jobServer{checkSpaceFn: func() error { return nil }}

	makeSparseWorkspace := func(t *testing.T, jobID string, size int64) string {
		t.Helper()
		dir := filepath.Join(jobsDir, jobID)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "workspace.ext4")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	cases := []struct {
		name     string
		jobID    string
		size     int64
		wantOK   bool
		wantWork string
	}{
		{
			name:     "current 8 GiB workspace",
			jobID:    testJobID1,
			size:     microvm.WorkspaceBytes,
			wantOK:   true,
			wantWork: "workspace.ext4",
		},
		{
			name:     "legacy 2 GiB workspace",
			jobID:    testJobID2,
			size:     microvm.LegacyWorkspaceBytes,
			wantOK:   true,
			wantWork: "workspace.ext4",
		},
		{
			name:     "invalid 0-byte workspace",
			jobID:    testJobIDCancel,
			size:     0,
			wantOK:   false,
			wantWork: "",
		},
		{
			name:     "invalid 4 GiB workspace",
			jobID:    testJobIDArt,
			size:     4 << 30,
			wantOK:   false,
			wantWork: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := makeSparseWorkspace(t, tc.jobID, tc.size)
			_, _, err := srv.validateStartResources(microvm.Request{
				Command:    "echo ok",
				ResumeFrom: tc.jobID,
			})
			if tc.wantOK && err != nil {
				t.Fatalf("validateStartResources(ResumeFrom=%s) unexpected error: %v", tc.jobID, err)
			}
			if !tc.wantOK && !errors.Is(err, errWorkspace) {
				t.Fatalf("validateStartResources(ResumeFrom=%s) err = %v, want errWorkspace", tc.jobID, err)
			}

			res := describeArtifacts(microvm.Result{ArtifactDir: dir})
			if res.Workspace != tc.wantWork {
				t.Fatalf("describeArtifacts().Workspace = %q, want %q", res.Workspace, tc.wantWork)
			}
		})
	}

	// A directory named workspace.ext4 must be rejected by both checks.
	dirJob := filepath.Join(jobsDir, testJobIDDone)
	if err := os.MkdirAll(filepath.Join(dirJob, "workspace.ext4"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := srv.validateStartResources(microvm.Request{Command: "echo ok", ResumeFrom: testJobIDDone}); !errors.Is(err, errWorkspace) {
		t.Fatalf("directory workspace validateStartResources err = %v, want errWorkspace", err)
	}
	if res := describeArtifacts(microvm.Result{ArtifactDir: dirJob}); res.Workspace != "" {
		t.Fatalf("directory workspace describeArtifacts().Workspace = %q, want empty", res.Workspace)
	}

	// warnWorkspaceTemplateSize stays silent for 8 GiB and warns for legacy 2 GiB templates.
	tplDir := t.TempDir()
	var warnings []string
	capture := func(format string, _ ...any) { warnings = append(warnings, format) }
	warnWorkspaceTemplateSize(tplDir, capture) // missing template is ignored
	if len(warnings) != 0 {
		t.Fatalf("unexpected warning for missing template: %v", warnings)
	}
	tplPath := filepath.Join(tplDir, "workspace.ext4")
	if err := os.WriteFile(tplPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(tplPath, microvm.LegacyWorkspaceBytes); err != nil {
		t.Fatal(err)
	}
	warnWorkspaceTemplateSize(tplDir, capture)
	if len(warnings) != 1 {
		t.Fatalf("expected 1 warning for legacy 2 GiB template, got %d", len(warnings))
	}
	warnings = nil
	if err := os.Truncate(tplPath, microvm.WorkspaceBytes); err != nil {
		t.Fatal(err)
	}
	warnWorkspaceTemplateSize(tplDir, capture)
	if len(warnings) != 0 {
		t.Fatalf("unexpected warning for 8 GiB template: %v", warnings)
	}
}
