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
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
	testJobID8      = "88888888-8888-8888-8888-888888888888"
	testJobID9      = "99999999-9999-9999-9999-999999999999"
	testJobIDA      = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	testJobIDB      = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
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

func waitForJobState(t *testing.T, mux *http.ServeMux, jobID, wantState string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/"+jobID, nil))
		var res microvm.Result
		_ = json.NewDecoder(rec.Body).Decode(&res)
		if res.State == wantState {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for job %s to reach state %q", jobID, wantState)
}

func TestSubmitValidationAndIdempotency(t *testing.T) {
	setupRunnerDirs(t)

	started := make(chan struct{})
	release := make(chan struct{})
	srv := &jobServer{
		checkSpaceFn: func() error { return nil },
		runVMFn: func(ctx context.Context, _ tapSlotSpec, res *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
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

	// Invalid tenant_env fails Validate() with 400.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","tenant_env":"invalid"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid tenant_env status = %d, want 400", rec.Code)
	}

	// Valid submit starts job in slot 0 (as staging).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","tenant_env":"staging"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid submit status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	<-started

	// Idempotent re-submit with same request returns 200.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","tenant_env":"staging"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent submit status = %d, want 200", rec.Code)
	}

	// Re-submit same ID with different request returns 409 conflict.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo different","tenant_env":"staging"}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflicting submit status = %d, want 409", rec.Code)
	}

	// 2nd staging job while 1 staging job is active returns 409 busy.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID2, strings.NewReader(`{"command":"echo ok","tenant_env":"staging"}`)))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "runner is busy") {
		t.Fatalf("busy staging submit: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// Release VM and wait for completion.
	close(release)
	waitForJobState(t, mux, testJobID1, "completed")
}

func TestThreeSlotTenantLeasingStatusAndReuse(t *testing.T) {
	setupRunnerDirs(t)

	type activeHarness struct {
		slot    tapSlotSpec
		started chan struct{}
		release chan struct{}
	}
	var mu sync.Mutex
	harnesses := make(map[string]*activeHarness)
	getHarness := func(id string) *activeHarness {
		mu.Lock()
		defer mu.Unlock()
		h, ok := harnesses[id]
		if !ok {
			h = &activeHarness{started: make(chan struct{}), release: make(chan struct{})}
			harnesses[id] = h
		}
		return h
	}

	srv := &jobServer{
		checkSpaceFn: func() error { return nil },
		runVMFn: func(ctx context.Context, slot tapSlotSpec, res *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
			h := getHarness(res.ID)
			mu.Lock()
			h.slot = slot
			mu.Unlock()
			close(h.started)
			select {
			case <-h.release:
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

	getStatus := func() runnerStatusResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /status code = %d, want 200", rec.Code)
		}
		var out runnerStatusResponse
		if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
			t.Fatalf("decode /status: %v", err)
		}
		return out
	}

	// 1. Lease all 3 slots with prod jobs (testJobID1 -> slot 0, testJobID2 -> slot 1, testJobID8 -> slot 2).
	for _, id := range []string{testJobID1, testJobID2, testJobID8} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+id, strings.NewReader(`{"command":"echo prod"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("submit prod %s = %d (%s), want 200", id, rec.Code, rec.Body.String())
		}
		<-getHarness(id).started
	}

	mu.Lock()
	if harnesses[testJobID1].slot.Index != 0 || harnesses[testJobID1].slot.HostDev != "hatchery-tap0" ||
		harnesses[testJobID2].slot.Index != 1 || harnesses[testJobID2].slot.HostDev != "hatchery-tap1" ||
		harnesses[testJobID8].slot.Index != 2 || harnesses[testJobID8].slot.HostDev != "hatchery-tap2" {
		t.Fatalf("unexpected slot assignments: s0=%+v s1=%+v s2=%+v", harnesses[testJobID1].slot, harnesses[testJobID2].slot, harnesses[testJobID8].slot)
	}
	mu.Unlock()

	st := getStatus()
	if !st.Busy || st.Capacity != 3 || st.ActiveCount != 3 || st.ProdActiveCount != 3 || st.StagingActiveCount != 0 ||
		st.ActiveJobID != testJobID1 || len(st.ActiveJobs) != 3 {
		t.Fatalf("3-prod status = %+v", st)
	}

	// 2. 4th prod job rejected with 409 busy.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID9, strings.NewReader(`{"command":"echo fourth","tenant_env":"prod"}`)))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "sandbox runner is busy") {
		t.Fatalf("4th prod status = %d (%s), want 409 busy", rec.Code, rec.Body.String())
	}

	// 3. Release slot 0 (testJobID1) and slot 1 (testJobID2), leaving slot 2 (testJobID8) active.
	close(getHarness(testJobID1).release)
	close(getHarness(testJobID2).release)
	waitForJobState(t, mux, testJobID1, "completed")
	waitForJobState(t, mux, testJobID2, "completed")

	st = getStatus()
	if st.Busy || st.ActiveCount != 1 || st.ProdActiveCount != 1 || st.StagingActiveCount != 0 ||
		st.ActiveJobID != testJobID8 || len(st.ActiveJobs) != 1 || st.ActiveJobs[0].Slot != 2 {
		t.Fatalf("slot-2-only status = %+v", st)
	}

	// 4. ResumeFrom referencing still-running testJobID8 in slot 2 returns 409 busy.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID9, strings.NewReader(`{"command":"echo resume","resume_from":"`+testJobID8+`"}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("resume_from active job = %d (%s), want 409", rec.Code, rec.Body.String())
	}

	// 5. Submit 1 staging job (testJobID9 -> reuses lowest free slot 0).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID9, strings.NewReader(`{"command":"echo stg","tenant_env":"staging"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("1st staging submit = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	<-getHarness(testJobID9).started
	mu.Lock()
	gotStgSlot := harnesses[testJobID9].slot
	mu.Unlock()
	if gotStgSlot.Index != 0 || gotStgSlot.GuestNet.CIDR != "10.200.0.2/30" {
		t.Fatalf("staging slot = %+v, want slot 0", gotStgSlot)
	}

	// 6. 2nd staging job rejected with 409 busy even though slot 1 is free!
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobIDA, strings.NewReader(`{"command":"echo stg2","tenant_env":"staging"}`)))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "sandbox runner is busy") {
		t.Fatalf("2nd staging submit = %d (%s), want 409 busy", rec.Code, rec.Body.String())
	}

	// 7. Prod job CAN still lease free slot 1 (1 staging + 2 prod = 3 total active).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobIDA, strings.NewReader(`{"command":"echo prod2","tenant_env":"prod"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("2nd prod alongside staging = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	<-getHarness(testJobIDA).started
	mu.Lock()
	gotProd2Slot := harnesses[testJobIDA].slot
	mu.Unlock()
	if gotProd2Slot.Index != 1 || gotProd2Slot.HostDev != "hatchery-tap1" {
		t.Fatalf("prod2 slot = %+v, want slot 1", gotProd2Slot)
	}

	st = getStatus()
	if !st.Busy || st.ActiveCount != 3 || st.ProdActiveCount != 2 || st.StagingActiveCount != 1 || st.ActiveJobID != testJobID9 {
		t.Fatalf("1-staging + 2-prod status = %+v", st)
	}

	// 8. Cancelling slot 0 (staging) stops only testJobID9 while slots 1 and 2 keep running.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/jobs/"+testJobID9+"/cancel", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel staging status = %d", rec.Code)
	}
	waitForJobState(t, mux, testJobID9, "cancelled")

	st = getStatus()
	if st.Busy || st.ActiveCount != 2 || st.ProdActiveCount != 2 || st.StagingActiveCount != 0 || st.ActiveJobID != testJobIDA {
		t.Fatalf("after staging cancel status = %+v", st)
	}

	// Clean up remaining 2 prod jobs.
	close(getHarness(testJobIDA).release)
	close(getHarness(testJobID8).release)
	waitForJobState(t, mux, testJobIDA, "completed")
	waitForJobState(t, mux, testJobID8, "completed")
}

func TestScaledFreeDiskAdmission(t *testing.T) {
	setupRunnerDirs(t)

	if requiredFreeBytes(-1) != 12<<30 || requiredFreeBytes(0) != 12<<30 ||
		requiredFreeBytes(1) != 20<<30 || requiredFreeBytes(2) != 28<<30 {
		t.Fatalf("unexpected requiredFreeBytes scaling: 0=%d 1=%d 2=%d", requiredFreeBytes(0), requiredFreeBytes(1), requiredFreeBytes(2))
	}

	var availGiB atomic.Uint64
	availGiB.Store(15) // 15 GiB: enough for 1st VM (12 GiB), insufficient for 2nd VM (20 GiB).

	started1 := make(chan struct{})
	started2 := make(chan struct{})
	started3 := make(chan struct{})
	releaseAll := make(chan struct{})

	srv := &jobServer{
		freeBytesFn: func(string) (uint64, error) {
			return availGiB.Load() << 30, nil
		},
		runVMFn: func(ctx context.Context, slot tapSlotSpec, res *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
			switch slot.Index {
			case 0:
				close(started1)
			case 1:
				close(started2)
			case 2:
				close(started3)
			}
			select {
			case <-releaseAll:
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

	// 1st VM admitted with 15 GiB (>= 12 GiB).
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo 1"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("1st VM with 15 GiB = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	<-started1

	// 2nd VM rejected with 507 when free disk is 15 GiB (< 20 GiB).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID2, strings.NewReader(`{"command":"echo 2"}`)))
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("2nd VM with 15 GiB = %d (%s), want 507", rec.Code, rec.Body.String())
	}

	// Raise free disk to 24 GiB: 2nd VM admitted (>= 20 GiB), 3rd VM rejected (< 28 GiB).
	availGiB.Store(24)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID2, strings.NewReader(`{"command":"echo 2"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("2nd VM with 24 GiB = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	<-started2

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID8, strings.NewReader(`{"command":"echo 3"}`)))
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("3rd VM with 24 GiB = %d (%s), want 507", rec.Code, rec.Body.String())
	}

	// Raise free disk to 28 GiB: 3rd VM admitted.
	availGiB.Store(28)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID8, strings.NewReader(`{"command":"echo 3"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("3rd VM with 28 GiB = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	<-started3

	close(releaseAll)
	waitForJobState(t, mux, testJobID1, "completed")
	waitForJobState(t, mux, testJobID2, "completed")
	waitForJobState(t, mux, testJobID8, "completed")

	// Slot helper guard branches and freeBytesFn error propagation.
	if srv.findActiveSlotLocked("") != nil || srv.findActiveSlotLocked(testJobIDB) != nil {
		t.Fatal("expected nil for empty or inactive job ID")
	}
	srv.releaseSlotLocked(-1, testJobID1)
	srv.releaseSlotLocked(runnerSlotCapacity, testJobID1)
	srvStatErr := &jobServer{freeBytesFn: func(string) (uint64, error) { return 0, errors.New("statfs failed") }}
	if err := srvStatErr.checkSpaceForActiveCount(0); err == nil {
		t.Fatal("expected statfs error propagation")
	}
	if _, err := statfsFreeBytes(filepath.Join(jobsDir, "does-not-exist")); err == nil {
		t.Fatal("expected statfsFreeBytes error on missing path")
	}
}

func TestCancelActiveJob(t *testing.T) {
	setupRunnerDirs(t)

	started := make(chan struct{})
	srv := &jobServer{
		checkSpaceFn: func() error { return nil },
		runVMFn: func(ctx context.Context, _ tapSlotSpec, _ *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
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

	waitForJobState(t, mux, testJobIDCancel, "cancelled")
}

func TestRunStateTransitions(t *testing.T) {
	setupRunnerDirs(t)

	t.Run("non-zero exit marks failed", func(t *testing.T) {
		dir := filepath.Join(jobsDir, "job-fail")
		_ = os.MkdirAll(dir, 0700)
		srv := &jobServer{
			runVMFn: func(_ context.Context, _ tapSlotSpec, res *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
				code := 3
				res.ExitStatus = &code
				res.Stage = "run"
				return nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		srv.slots[0] = &activeSlot{slot: 0, jobID: "job-fail", tenantEnv: microvm.TenantEnvProd, stop: cancel}
		srv.run(ctx, cancel, runnerSlots[0], jobRecord{Result: microvm.Result{ID: "job-fail", State: "running", ArtifactDir: dir}}, microvm.Request{Command: "false"}, "", nil)
		rec, err := readRecord(dir)
		if err != nil || rec.State != "failed" || rec.FinishedAt == nil || srv.slots[0] != nil {
			t.Fatalf("record = %+v err = %v slot0=%+v, want failed with released slot", rec, err, srv.slots[0])
		}
	})

	t.Run("vm error marks failed", func(t *testing.T) {
		dir := filepath.Join(jobsDir, "job-err")
		_ = os.MkdirAll(dir, 0700)
		srv := &jobServer{
			runVMFn: func(_ context.Context, _ tapSlotSpec, _ *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
				return errors.New("jailer crashed")
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		srv.slots[1] = &activeSlot{slot: 1, jobID: "job-err", tenantEnv: microvm.TenantEnvProd, stop: cancel}
		srv.run(ctx, cancel, runnerSlots[1], jobRecord{Result: microvm.Result{ID: "job-err", State: "running", ArtifactDir: dir}}, microvm.Request{Command: "echo hi"}, "", nil)
		rec, err := readRecord(dir)
		if err != nil || rec.State != "failed" || !strings.Contains(rec.Error, "jailer crashed") || srv.slots[1] != nil {
			t.Fatalf("record = %+v err = %v slot1=%+v", rec, err, srv.slots[1])
		}
	})

	t.Run("deadline exceeded marks timed out", func(t *testing.T) {
		dir := filepath.Join(jobsDir, "job-timeout")
		_ = os.MkdirAll(dir, 0700)
		srv := &jobServer{
			runVMFn: func(ctx context.Context, _ tapSlotSpec, _ *microvm.Result, _ microvm.Request, _ string, _ map[string]string) error {
				<-ctx.Done()
				return nil
			},
		}
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		srv.slots[2] = &activeSlot{slot: 2, jobID: "job-timeout", tenantEnv: microvm.TenantEnvStaging, stop: cancel}
		srv.run(ctx, cancel, runnerSlots[2], jobRecord{Result: microvm.Result{ID: "job-timeout", State: "running", ArtifactDir: dir}}, microvm.Request{Command: "sleep 60"}, "", nil)
		rec, err := readRecord(dir)
		if err != nil || !rec.TimedOut || rec.State != "failed" || srv.slots[2] != nil {
			t.Fatalf("record = %+v err = %v slot2=%+v, want TimedOut=true and State=failed", rec, err, srv.slots[2])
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
	srv.slots[1] = &activeSlot{slot: 1, jobID: testJobIDArt, tenantEnv: microvm.TenantEnvProd}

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
	srv.slots[1] = nil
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
	if _, _, err := srvErrSpace.validateStartResources(microvm.Request{Command: "echo ok"}, 0); !errors.Is(err, errDiskSpace) {
		t.Fatalf("disk space err = %v, want errDiskSpace", err)
	}
	srvOKSpace := &jobServer{checkSpaceFn: func() error { return nil }}
	if _, _, err := srvOKSpace.validateStartResources(microvm.Request{Command: "echo ok", Bundle: "missing.tar.gz"}, 0); !errors.Is(err, errWorkspace) {
		t.Fatalf("missing bundle err = %v, want errWorkspace", err)
	}
	if _, _, err := srvOKSpace.validateStartResources(microvm.Request{Command: "echo ok", ResumeFrom: testJobID1}, 0); !errors.Is(err, errWorkspace) {
		t.Fatalf("missing resume workspace err = %v, want errWorkspace", err)
	}
	if _, _, err := srvOKSpace.validateStartResources(microvm.Request{Command: "echo ok", Bundle: "good.tar.gz"}, 0); err != nil {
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
		runVMFn: func(_ context.Context, _ tapSlotSpec, res *microvm.Result, req microvm.Request, _ string, secrets map[string]string) error {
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

	waitForJobState(t, mux, step1, "completed")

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
	const customImg = "proj-go-1.26.ext4"
	if err := os.WriteFile(filepath.Join(imagesPath(), customImg), []byte("ext4-bytes"), 0600); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var seenImage string
	srv := &jobServer{
		checkSpaceFn: func() error { return nil },
		runVMFn: func(ctx context.Context, _ tapSlotSpec, res *microvm.Result, req microvm.Request, _ string, _ map[string]string) error {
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
	var idleStatus runnerStatusResponse
	if err := json.NewDecoder(rec.Body).Decode(&idleStatus); err != nil {
		t.Fatalf("decode idle /status: %v", err)
	}
	if idleStatus.Status != "ok" || idleStatus.Busy || idleStatus.Capacity != 3 ||
		idleStatus.ActiveCount != 0 || idleStatus.ProdActiveCount != 0 || idleStatus.StagingActiveCount != 0 ||
		idleStatus.ActiveJobID != "" || idleStatus.ActiveImage != "" || len(idleStatus.ActiveJobs) != 0 {
		t.Fatalf("idle /status = %+v", idleStatus)
	}

	// Missing, directory, empty, symlink, and invalid custom images rejected.
	for _, img := range []string{"missing.ext4", "dir.ext4", "empty.ext4", "link.ext4"} {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","image":"`+img+`"}`)))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("image %q status = %d (%s), want 404", img, rec.Code, rec.Body.String())
		}
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","image":"../outside.ext4"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid image name status = %d (%s), want 400", rec.Code, rec.Body.String())
	}
	if _, err := rootfsSourcePath("../outside.ext4"); !errors.Is(err, errRootfsImage) {
		t.Fatalf("rootfsSourcePath traversal err = %v, want errRootfsImage", err)
	}

	// Valid custom image starts job and populates GET /status while running (1 of 3 slots -> busy=false, active_job_id set).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/jobs/"+testJobID1, strings.NewReader(`{"command":"echo ok","image":"`+customImg+`"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid custom image submit status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	<-started

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("active /status code = %d, want 200", rec.Code)
	}
	var activeStatus runnerStatusResponse
	if err := json.NewDecoder(rec.Body).Decode(&activeStatus); err != nil {
		t.Fatalf("decode active /status: %v", err)
	}
	if activeStatus.Status != "ok" || activeStatus.Busy || activeStatus.Capacity != 3 ||
		activeStatus.ActiveCount != 1 || activeStatus.ProdActiveCount != 1 || activeStatus.StagingActiveCount != 0 ||
		activeStatus.ActiveJobID != testJobID1 || activeStatus.ActiveImage != customImg ||
		len(activeStatus.ActiveJobs) != 1 || activeStatus.ActiveJobs[0].Slot != 0 ||
		activeStatus.ActiveJobs[0].TenantEnv != microvm.TenantEnvProd || activeStatus.ActiveJobs[0].Image != customImg {
		t.Fatalf("active /status = %+v", activeStatus)
	}

	// Release VM and wait for completion; /status returns idle again.
	close(release)
	waitForJobState(t, mux, testJobID1, "completed")
	if seenImage != customImg {
		t.Fatalf("runVMFn saw image = %q, want %q", seenImage, customImg)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	var postStatus runnerStatusResponse
	if err := json.NewDecoder(rec.Body).Decode(&postStatus); err != nil {
		t.Fatalf("decode post /status: %v", err)
	}
	if postStatus.Busy || postStatus.ActiveCount != 0 || postStatus.ActiveJobID != "" || len(postStatus.ActiveJobs) != 0 {
		t.Fatalf("post-completion /status = %+v", postStatus)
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
			}, 0)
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
	if _, _, err := srv.validateStartResources(microvm.Request{Command: "echo ok", ResumeFrom: testJobIDDone}, 0); !errors.Is(err, errWorkspace) {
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

func TestHatcheryNetScriptThreeSlotPoolAndIsolation(t *testing.T) {
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "deploy", "hatchery-net.sh"))
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "calls.log")
	stateDirMock := filepath.Join(binDir, "state")
	if err := os.MkdirAll(stateDirMock, 0700); err != nil {
		t.Fatal(err)
	}

	writeMockBin := func(name, body string) {
		t.Helper()
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte("#!/usr/bin/env bash\nset -euo pipefail\n"+body+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}

	writeMockBin("ip", `
echo "ip $*" >> "`+logFile+`"
if [[ "${1:-}" == "-4" && "${2:-}" == "route" ]]; then
  echo "default via 192.168.1.1 dev eth9 proto dhcp"
  exit 0
fi
if [[ "${1:-}" == "link" && "${2:-}" == "show" ]]; then
  [[ -f "`+stateDirMock+`/tap-${3}" ]] && exit 0 || exit 1
fi
if [[ "${1:-}" == "tuntap" && "${2:-}" == "add" ]]; then
  touch "`+stateDirMock+`/tap-${4}"
  exit 0
fi
if [[ "${1:-}" == "link" && "${2:-}" == "delete" ]]; then
  rm -f "`+stateDirMock+`/tap-${4}"
  exit 0
fi
exit 0`)

	writeMockBin("sysctl", `echo "sysctl $*" >> "`+logFile+`"`)

	mockTables := `
bin_name="$(basename "$0")"
echo "${bin_name} $*" >> "` + logFile + `"
if [[ "$*" == *" -C "* ]]; then
  key="$(printf '%s' "${bin_name}:$*" | tr -cd 'a-zA-Z0-9_-')"
  [[ -f "` + stateDirMock + `/jump-${key}" ]] && exit 0 || exit 1
fi
if [[ "$*" == *" -I "* || "$*" == *" -A "* ]]; then
  if [[ "$*" == *" PREROUTING "* || "$*" == *" POSTROUTING "* || "$*" == *" INPUT "* || "$*" == *" FORWARD "* ]]; then
    norm="$(printf '%s' "$*" | sed 's/ -I \([A-Z]*\) 1 / -C \1 /; s/ -A \([A-Z]*\) / -C \1 /')"
    key="$(printf '%s' "${bin_name}:${norm}" | tr -cd 'a-zA-Z0-9_-')"
    touch "` + stateDirMock + `/jump-${key}"
  fi
fi
if [[ "$*" == *" -D "* ]]; then
  norm="$(printf '%s' "$*" | sed 's/ -D \([A-Z]*\) / -C \1 /')"
  key="$(printf '%s' "${bin_name}:${norm}" | tr -cd 'a-zA-Z0-9_-')"
  rm -f "` + stateDirMock + `/jump-${key}"
fi
exit 0`
	writeMockBin("iptables", mockTables)
	writeMockBin("ip6tables", mockTables)

	runNetScript := func(action string) string {
		t.Helper()
		cmd := exec.Command("bash", scriptPath, action)
		cmd.Env = []string{
			"PATH=" + binDir + ":" + os.Getenv("PATH"),
			"HATCHERY_TAP_DEV=hatchery-legacy0",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("hatchery-net.sh %s failed: %v\n%s", action, err, out)
		}
		data, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	upLog := runNetScript("up")
	mustContain := []string{
		"ip tuntap add dev hatchery-tap0 mode tap user hatchery-vmm",
		"ip tuntap add dev hatchery-tap1 mode tap user hatchery-vmm",
		"ip tuntap add dev hatchery-tap2 mode tap user hatchery-vmm",
		"ip addr replace 10.200.0.1/30 dev hatchery-tap0",
		"ip addr replace 10.200.0.5/30 dev hatchery-tap1",
		"ip addr replace 10.200.0.9/30 dev hatchery-tap2",
		"-A HATCHERY-FORWARD -i hatchery-tap0 -o hatchery-tap1 -j DROP",
		"-A HATCHERY-FORWARD -i hatchery-tap1 -o hatchery-tap2 -j DROP",
		"-A HATCHERY-FORWARD -i hatchery-tap2 -o hatchery-tap0 -j DROP",
		"-A HATCHERY-PREROUTING -i hatchery-tap1 -s 10.200.0.6/32 -d 10.200.0.5 -p udp --dport 53 -j DNAT --to-destination 10.200.0.1:53",
		"-A HATCHERY-PREROUTING -i hatchery-tap2 -s 10.200.0.10/32 -d 10.200.0.1 -p tcp --dport 8098 -j DNAT --to-destination 127.0.0.1:8098",
		"-A HATCHERY-POSTROUTING -s 10.200.0.0/30 -o eth9 -j MASQUERADE",
		"-A HATCHERY-POSTROUTING -s 10.200.0.4/30 -o eth9 -j MASQUERADE",
		"-A HATCHERY-POSTROUTING -s 10.200.0.8/30 -o eth9 -j MASQUERADE",
	}
	for _, needle := range mustContain {
		if !strings.Contains(upLog, needle) {
			t.Errorf("hatchery-net.sh up missing rule %q", needle)
		}
	}

	downLog := runNetScript("down")
	for _, tap := range []string{"hatchery-tap0", "hatchery-tap1", "hatchery-tap2"} {
		if !strings.Contains(downLog, "ip link delete dev "+tap) {
			t.Errorf("hatchery-net.sh down did not delete %s", tap)
		}
	}
}
