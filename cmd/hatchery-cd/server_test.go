package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hatchery/internal/forge"
)

const (
	testMainSHA   = "1111111111111111111111111111111111111111"
	testParentSHA = "2222222222222222222222222222222222222222"
	testOtherSHA  = "3333333333333333333333333333333333333333"
)

type fakeCIChecker struct {
	getStatus  forge.CIStatus
	getErr     error
	waitStatus forge.CIStatus
	waitErr    error

	getCalls  []string
	waitCalls []string
	lastOpts  forge.WaitCIOptions
}

func (f *fakeCIChecker) GetCIStatus(_ context.Context, repo, sha string) (forge.CIStatus, error) {
	f.getCalls = append(f.getCalls, repo+"@"+sha)
	if f.getErr != nil {
		return forge.CIStatus{}, f.getErr
	}
	return f.getStatus, nil
}

func (f *fakeCIChecker) WaitForCI(_ context.Context, repo, sha string, opts forge.WaitCIOptions) (forge.CIStatus, error) {
	f.waitCalls = append(f.waitCalls, repo+"@"+sha)
	f.lastOpts = opts
	if f.waitErr != nil {
		return forge.CIStatus{}, f.waitErr
	}
	return f.waitStatus, nil
}

type recordedCmd struct {
	name string
	args []string
}

type fakeCmdRunner struct {
	calls []recordedCmd
	fn    func(name string, args []string) ([]byte, error)
}

func (f *fakeCmdRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, recordedCmd{name: name, args: slices.Clone(args)})
	if f.fn != nil {
		return f.fn(name, args)
	}
	return nil, nil
}

func newTestCDServer(t *testing.T, ci ciChecker, runner cmdRunner) *cdServer {
	t.Helper()
	root := t.TempDir()
	stagingDir := filepath.Join(root, "staging")
	stagingPrevDir := filepath.Join(root, "staging-prev")
	prodDir := filepath.Join(root, "prod")
	for _, dir := range []string{stagingDir, stagingPrevDir, prodDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return &cdServer{
		repo:           "sachin/hatchery",
		srcDir:         filepath.Join(root, "src"),
		stagingDir:     stagingDir,
		stagingPrevDir: stagingPrevDir,
		prodDir:        prodDir,
		deployScript:   "/opt/hatchery/src/deploy/deploy-staging.sh",
		rollbackScript: "/opt/hatchery/src/deploy/rollback-staging.sh",
		ci:             ci,
		runner:         runner,
	}
}

func TestHandleStatus(t *testing.T) {
	srv := newTestCDServer(t, nil, nil)
	h := srv.handler()

	// Empty state returns empty strings cleanly.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("empty status code = %d, want 200", rec.Code)
	}
	var got statusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if got.Status != "ok" || got.StagingVersion != "" || got.StagingPrevVersion != "" || got.RolledBackSHA != "" || got.ProdVersion != "" {
		t.Fatalf("unexpected empty status: %+v", got)
	}

	// Populated metadata files return trimmed first lines.
	_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testMainSHA+" 2026-12-10T10:00:00Z\nextra\n"), 0o600)
	_ = os.WriteFile(filepath.Join(srv.stagingPrevDir, "VERSION"), []byte(testParentSHA+" 2026-12-09T10:00:00Z\n"), 0o600)
	_ = os.WriteFile(filepath.Join(srv.stagingDir, ".rolled-back-sha"), []byte("  "+testOtherSHA+"  \n"), 0o600)
	_ = os.WriteFile(filepath.Join(srv.prodDir, "VERSION"), []byte(testParentSHA+" 2026-12-08T10:00:00Z\n"), 0o600)

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("populated status code = %d, want 200", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode populated status: %v", err)
	}
	if got.StagingVersion != testMainSHA+" 2026-12-10T10:00:00Z" ||
		got.StagingPrevVersion != testParentSHA+" 2026-12-09T10:00:00Z" ||
		got.RolledBackSHA != testOtherSHA ||
		got.ProdVersion != testParentSHA+" 2026-12-08T10:00:00Z" {
		t.Fatalf("unexpected populated status: %+v", got)
	}
}

func TestHandleDeployStaging_SuccessAlreadyDeployedAndForce(t *testing.T) {
	ci := &fakeCIChecker{
		waitStatus: forge.CIStatus{SHA: testMainSHA, State: forge.CIStateSuccess, Summary: "all checks passed"},
	}
	var deployCount int
	var lastDeployArgs []string
	var srv *cdServer
	runner := &fakeCmdRunner{
		fn: func(name string, args []string) ([]byte, error) {
			switch {
			case name == "git" && slices.Contains(args, "fetch"):
				return nil, nil
			case name == "git" && slices.Contains(args, "rev-parse"):
				return []byte(testMainSHA + "\n"), nil
			case name == "git" && slices.Contains(args, "merge-base"):
				return nil, nil
			case name == srv.deployScript:
				deployCount++
				lastDeployArgs = slices.Clone(args)
				ver := testMainSHA + " 2026-12-10T11:00:00Z\n"
				_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(ver), 0o600)
				return []byte("deployed ok\n"), nil
			default:
				return nil, errors.New("unexpected command")
			}
		},
	}
	srv = newTestCDServer(t, ci, runner)
	h := srv.handler()

	// 1. Fresh deploy with min_sha ancestor succeeds.
	req := httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(`{"min_sha":"`+testParentSHA+`"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("fresh deploy status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp deployStagingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode fresh deploy: %v", err)
	}
	if resp.Status != "ok" || resp.SHA != testMainSHA || resp.AlreadyDeployed || resp.Version != testMainSHA+" 2026-12-10T11:00:00Z" {
		t.Fatalf("unexpected fresh deploy resp: %+v", resp)
	}
	if deployCount != 1 || !slices.Equal(lastDeployArgs, []string{"--ref", testMainSHA}) {
		t.Fatalf("deployCount=%d args=%v, want 1 [--ref %s]", deployCount, lastDeployArgs, testMainSHA)
	}
	if ci.lastOpts.PollInterval != 10*time.Second || ci.lastOpts.Timeout != 20*time.Minute || ci.lastOpts.InitialGracePeriod != 90*time.Second {
		t.Fatalf("unexpected WaitForCI opts: %+v", ci.lastOpts)
	}

	// 2. Second deploy without force is an already_deployed no-op.
	req = httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(`{}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("noop deploy status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode noop deploy: %v", err)
	}
	if !resp.AlreadyDeployed || resp.Version != testMainSHA+" 2026-12-10T11:00:00Z" || deployCount != 1 {
		t.Fatalf("expected already_deployed noop, resp=%+v deployCount=%d", resp, deployCount)
	}

	// 3. Force deploy re-runs deploy script with --force.
	req = httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(`{"force":true}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("force deploy status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode force deploy: %v", err)
	}
	if resp.AlreadyDeployed || deployCount != 2 || !slices.Equal(lastDeployArgs, []string{"--ref", testMainSHA, "--force"}) {
		t.Fatalf("expected forced deploy, resp=%+v deployCount=%d args=%v", resp, deployCount, lastDeployArgs)
	}
}

func TestHandleDeployStaging_ValidationAndFailureGates(t *testing.T) {
	t.Run("invalid requests return 400", func(t *testing.T) {
		srv := newTestCDServer(t, &fakeCIChecker{}, &fakeCmdRunner{})
		h := srv.handler()
		for _, body := range []string{
			`{"min_sha":"not-a-sha"}`,
			`{"min_sha":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`,
			`{"unknown_field":true}`,
			`{"force":true}{"extra":1}`,
			`{malformed`,
		} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(body)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("body %q status = %d, want 400", body, rec.Code)
			}
		}
	})

	t.Run("min_sha not ancestor returns 409", func(t *testing.T) {
		ci := &fakeCIChecker{}
		runner := &fakeCmdRunner{
			fn: func(name string, args []string) ([]byte, error) {
				switch {
				case name == "git" && slices.Contains(args, "fetch"):
					return nil, nil
				case name == "git" && slices.Contains(args, "rev-parse"):
					return []byte(testMainSHA + "\n"), nil
				case name == "git" && slices.Contains(args, "merge-base"):
					return []byte("not ancestor"), errors.New("exit status 1")
				default:
					t.Fatalf("unexpected command %s %v", name, args)
					return nil, nil
				}
			},
		}
		srv := newTestCDServer(t, ci, runner)
		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(`{"min_sha":"`+testOtherSHA+`"}`)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
		}
		if len(ci.waitCalls) != 0 {
			t.Fatalf("CI should not be checked on 409, got %v", ci.waitCalls)
		}
	})

	t.Run("pinned rollback returns 409 unless force=true", func(t *testing.T) {
		ci := &fakeCIChecker{
			waitStatus: forge.CIStatus{SHA: testMainSHA, State: forge.CIStateSuccess},
		}
		var deployCalls int
		var srv *cdServer
		runner := &fakeCmdRunner{
			fn: func(name string, args []string) ([]byte, error) {
				switch {
				case name == "git" && slices.Contains(args, "fetch"):
					return nil, nil
				case name == "git" && slices.Contains(args, "rev-parse"):
					return []byte(testMainSHA + "\n"), nil
				case name == srv.deployScript:
					deployCalls++
					_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testMainSHA+" 2026-12-10T12:15:00Z\n"), 0o600)
					return []byte("forced ok"), nil
				default:
					return nil, errors.New("unexpected command")
				}
			},
		}
		srv = newTestCDServer(t, ci, runner)
		_ = os.WriteFile(filepath.Join(srv.stagingDir, ".rolled-back-sha"), []byte(testMainSHA+"\n"), 0o600)

		// Without force -> 409 Conflict and zero CI/deploy calls.
		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(`{}`)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("pinned rollback without force status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
		}
		if deployCalls != 0 || len(ci.waitCalls) != 0 {
			t.Fatalf("expected 0 deploy/CI calls on pinned rollback, deployCalls=%d ci=%v", deployCalls, ci.waitCalls)
		}

		// With force=true -> overrides pin and deploys.
		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(`{"force":true}`)))
		if rec.Code != http.StatusOK || deployCalls != 1 {
			t.Fatalf("pinned rollback with force status=%d deployCalls=%d body=%s", rec.Code, deployCalls, rec.Body.String())
		}
	})

	t.Run("red CI fails closed with 502 and never deploys", func(t *testing.T) {
		ci := &fakeCIChecker{
			waitStatus: forge.CIStatus{SHA: testMainSHA, State: forge.CIStateFailure, Summary: "quality gate failed"},
		}
		var deployCalled bool
		runner := &fakeCmdRunner{
			fn: func(name string, args []string) ([]byte, error) {
				switch {
				case name == "git" && slices.Contains(args, "fetch"):
					return nil, nil
				case name == "git" && slices.Contains(args, "rev-parse"):
					return []byte(testMainSHA + "\n"), nil
				default:
					deployCalled = true
					return nil, nil
				}
			},
		}
		srv := newTestCDServer(t, ci, runner)
		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(`{}`)))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 (body=%s)", rec.Code, rec.Body.String())
		}
		if deployCalled {
			t.Fatal("deploy script must never run when CI fails")
		}
		if !strings.Contains(rec.Body.String(), "quality gate failed") {
			t.Fatalf("expected CI summary in error body: %s", rec.Body.String())
		}
	})

	t.Run("WaitForCI error, nil CI, git errors, and script errors fail closed", func(t *testing.T) {
		// Nil CI checker -> 502.
		srvNil := newTestCDServer(t, nil, &fakeCmdRunner{})
		rec := httptest.NewRecorder()
		srvNil.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", http.NoBody))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("nil CI status = %d, want 502", rec.Code)
		}

		// Git fetch error -> 502.
		srvGitErr := newTestCDServer(t, &fakeCIChecker{}, &fakeCmdRunner{
			fn: func(_ string, _ []string) ([]byte, error) {
				return []byte("network unreachable"), errors.New("exit 128")
			},
		})
		rec = httptest.NewRecorder()
		srvGitErr.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", http.NoBody))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("git fetch err status = %d, want 502", rec.Code)
		}

		// WaitForCI error -> 502.
		srvWaitErr := newTestCDServer(t, &fakeCIChecker{waitErr: errors.New("timeout")}, &fakeCmdRunner{
			fn: func(name string, args []string) ([]byte, error) {
				if name == "git" && slices.Contains(args, "rev-parse") {
					return []byte(testMainSHA + "\n"), nil
				}
				return nil, nil
			},
		})
		rec = httptest.NewRecorder()
		srvWaitErr.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", http.NoBody))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("WaitForCI err status = %d, want 502", rec.Code)
		}

		// Deploy script error -> 500.
		srvScriptErr := newTestCDServer(t, &fakeCIChecker{waitStatus: forge.CIStatus{State: forge.CIStateSuccess}}, &fakeCmdRunner{
			fn: func(name string, args []string) ([]byte, error) {
				if name == "git" && slices.Contains(args, "rev-parse") {
					return []byte(testMainSHA + "\n"), nil
				}
				if name == "git" {
					return nil, nil
				}
				return []byte("compile failed"), errors.New("exit 1")
			},
		})
		rec = httptest.NewRecorder()
		srvScriptErr.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", http.NoBody))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("script err status = %d, want 500", rec.Code)
		}
	})
}

func TestHandleSyncMain_AllBranches(t *testing.T) {
	makeRunner := func(srv **cdServer, deployErr error, deployCalled *bool) *fakeCmdRunner {
		return &fakeCmdRunner{
			fn: func(name string, args []string) ([]byte, error) {
				switch {
				case name == "git" && slices.Contains(args, "fetch"):
					return nil, nil
				case name == "git" && slices.Contains(args, "rev-parse"):
					return []byte(testMainSHA + "\n"), nil
				case name == (*srv).deployScript:
					*deployCalled = true
					if deployErr != nil {
						return []byte("boom"), deployErr
					}
					_ = os.WriteFile(filepath.Join((*srv).stagingDir, "VERSION"), []byte(testMainSHA+" 2026-12-10T12:00:00Z\n"), 0o600)
					return []byte("ok"), nil
				default:
					return nil, errors.New("unexpected cmd")
				}
			},
		}
	}

	t.Run("deployed when CI is green", func(t *testing.T) {
		var srv *cdServer
		var deployed bool
		ci := &fakeCIChecker{getStatus: forge.CIStatus{SHA: testMainSHA, State: forge.CIStateSuccess}}
		srv = newTestCDServer(t, ci, makeRunner(&srv, nil, &deployed))

		// Empty body (matches curl -X POST http://cd/sync-main in systemd unit).
		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp syncMainResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if !deployed || resp.Action != "deployed" || resp.SHA != testMainSHA || resp.Version != testMainSHA+" 2026-12-10T12:00:00Z" {
			t.Fatalf("unexpected sync deployed resp: %+v deployed=%t", resp, deployed)
		}
	})

	t.Run("already_deployed noop", func(t *testing.T) {
		var srv *cdServer
		var deployed bool
		ci := &fakeCIChecker{getStatus: forge.CIStatus{SHA: testMainSHA, State: forge.CIStateSuccess}}
		srv = newTestCDServer(t, ci, makeRunner(&srv, nil, &deployed))
		_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testMainSHA+" 2026-12-10T11:00:00Z\n"), 0o600)

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		var resp syncMainResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if deployed || len(ci.getCalls) != 0 || resp.Action != "noop" || resp.Reason != "already_deployed" {
			t.Fatalf("unexpected already_deployed resp: %+v deployed=%t ciCalls=%v", resp, deployed, ci.getCalls)
		}
	})

	t.Run("pinned_rollback respects .rolled-back-sha", func(t *testing.T) {
		var srv *cdServer
		var deployed bool
		ci := &fakeCIChecker{getStatus: forge.CIStatus{SHA: testMainSHA, State: forge.CIStateSuccess}}
		srv = newTestCDServer(t, ci, makeRunner(&srv, nil, &deployed))
		_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testParentSHA+" 2026-12-09T11:00:00Z\n"), 0o600)
		_ = os.WriteFile(filepath.Join(srv.stagingDir, ".rolled-back-sha"), []byte(testMainSHA+"\n"), 0o600)

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		var resp syncMainResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if deployed || len(ci.getCalls) != 0 || resp.Action != "noop" || resp.Reason != "pinned_rollback" {
			t.Fatalf("unexpected pinned_rollback resp: %+v deployed=%t ciCalls=%v", resp, deployed, ci.getCalls)
		}
	})

	t.Run("pending_ci and skipped_failed_ci", func(t *testing.T) {
		for _, tc := range []struct {
			state      forge.CIState
			wantAction string
		}{
			{state: forge.CIStatePending, wantAction: "pending_ci"},
			{state: forge.CIStateFailure, wantAction: "skipped_failed_ci"},
			{state: forge.CIStateError, wantAction: "skipped_failed_ci"},
		} {
			var srv *cdServer
			var deployed bool
			ci := &fakeCIChecker{getStatus: forge.CIStatus{SHA: testMainSHA, State: tc.state}}
			srv = newTestCDServer(t, ci, makeRunner(&srv, nil, &deployed))

			rec := httptest.NewRecorder()
			srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
			if rec.Code != http.StatusOK {
				t.Fatalf("state=%s status = %d", tc.state, rec.Code)
			}
			var resp syncMainResponse
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			if deployed || resp.Action != tc.wantAction || resp.SHA != testMainSHA {
				t.Fatalf("state=%s resp=%+v deployed=%t, want %s", tc.state, resp, deployed, tc.wantAction)
			}
		}
	})

	t.Run("returns deploy_in_progress noop immediately when deployMu is held", func(t *testing.T) {
		srv := newTestCDServer(t, &fakeCIChecker{}, &fakeCmdRunner{})
		srv.deployMu.Lock()
		defer srv.deployMu.Unlock()

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
		if rec.Code != http.StatusOK {
			t.Fatalf("locked sync-main status = %d, want 200", rec.Code)
		}
		var resp syncMainResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode locked sync-main: %v", err)
		}
		if resp.Action != "noop" || resp.Reason != "deploy_in_progress" {
			t.Fatalf("unexpected locked sync-main resp: %+v", resp)
		}
	})

	t.Run("errors on bad body, nil CI, GetCIStatus error, and deploy failure", func(t *testing.T) {
		var srv *cdServer
		var deployed bool
		srv = newTestCDServer(t, nil, makeRunner(&srv, nil, &deployed))

		// Unknown JSON field -> 400.
		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", strings.NewReader(`{"bad":1}`)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad body status = %d, want 400", rec.Code)
		}

		// Nil CI -> 502.
		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("nil CI status = %d, want 502", rec.Code)
		}

		// GetCIStatus error -> 502.
		srv.ci = &fakeCIChecker{getErr: errors.New("forgejo down")}
		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("GetCIStatus err status = %d, want 502", rec.Code)
		}

		// Deploy failure -> 500.
		srv = newTestCDServer(t, &fakeCIChecker{getStatus: forge.CIStatus{State: forge.CIStateSuccess}}, makeRunner(&srv, errors.New("build failed"), &deployed))
		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("deploy err status = %d, want 500", rec.Code)
		}
	})
}

func TestHandleSyncMain_DocsOnlyAndNonDocsPaths(t *testing.T) {
	makeDiffRunner := func(srv **cdServer, ancestorErr error, diffOut string, diffErr error, deployCalled *bool) *fakeCmdRunner {
		return &fakeCmdRunner{
			fn: func(name string, args []string) ([]byte, error) {
				switch {
				case name == "git" && slices.Contains(args, "fetch"):
					return nil, nil
				case name == "git" && slices.Contains(args, "rev-parse"):
					return []byte(testMainSHA + "\n"), nil
				case name == "git" && slices.Contains(args, "merge-base"):
					return nil, ancestorErr
				case name == "git" && slices.Contains(args, "diff"):
					return []byte(diffOut), diffErr
				case name == (*srv).deployScript:
					*deployCalled = true
					_ = os.WriteFile(filepath.Join((*srv).stagingDir, "VERSION"), []byte(testMainSHA+" 2026-12-11T12:00:00Z\n"), 0o600)
					return []byte("ok"), nil
				default:
					return nil, errors.New("unexpected cmd")
				}
			},
		}
	}

	t.Run("docs-only main commits skip CI and binary rebuild", func(t *testing.T) {
		var srv *cdServer
		var deployed bool
		ci := &fakeCIChecker{getStatus: forge.CIStatus{SHA: testMainSHA, State: forge.CIStatePending, Summary: "no checks reported"}}
		diff := "README.md\nAGENTS.md\ndocs/staging-and-self-hosting.md\nopenspec/changes/demo/tasks.md\nopenspec/config.yaml\n"
		srv = newTestCDServer(t, ci, makeDiffRunner(&srv, nil, diff, nil, &deployed))
		curVer := testParentSHA + " 2026-12-10T11:00:00Z"
		_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(curVer+"\n"), 0o600)

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp syncMainResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if deployed || len(ci.getCalls) != 0 || resp.Action != "noop" || resp.Reason != "docs_only" || resp.SHA != testMainSHA || resp.Version != curVer {
			t.Fatalf("unexpected docs_only sync resp: %+v deployed=%t ciCalls=%v", resp, deployed, ci.getCalls)
		}
	})

	for _, tc := range []struct {
		name string
		diff string
	}{
		{name: "prompts template requires CI", diff: "prompts/code_reviewer.tmpl\n"},
		{name: "evals script requires CI", diff: "evals/runner/run_suite.py\n"},
		{name: "docs architecture json requires CI", diff: "docs/architecture/context-map.json\n"},
		{name: "Makefile requires CI", diff: "Makefile\n"},
		{name: "deploy script requires CI", diff: "deploy/deploy-staging.sh\n"},
		{name: "mixed docs and Go code requires CI", diff: "README.md\ncmd/hatchery-cd/server.go\n"},
		{name: "empty diff fails closed and requires CI", diff: "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var srv *cdServer
			var deployed bool
			ci := &fakeCIChecker{getStatus: forge.CIStatus{SHA: testMainSHA, State: forge.CIStateSuccess}}
			srv = newTestCDServer(t, ci, makeDiffRunner(&srv, nil, tc.diff, nil, &deployed))
			_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testParentSHA+" 2026-12-10T11:00:00Z\n"), 0o600)

			rec := httptest.NewRecorder()
			srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			var resp syncMainResponse
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			if !deployed || len(ci.getCalls) != 1 || resp.Action != "deployed" {
				t.Fatalf("expected CI check and deploy for %q, resp=%+v deployed=%t ciCalls=%v", tc.diff, resp, deployed, ci.getCalls)
			}
		})
	}

	t.Run("non-ancestor staging SHA or git diff error fails closed to CI check", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			ancestorErr error
			diffErr     error
		}{
			{name: "non-ancestor", ancestorErr: errors.New("exit 1")},
			{name: "diff error", diffErr: errors.New("bad revision")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var srv *cdServer
				var deployed bool
				ci := &fakeCIChecker{getStatus: forge.CIStatus{SHA: testMainSHA, State: forge.CIStatePending}}
				srv = newTestCDServer(t, ci, makeDiffRunner(&srv, tc.ancestorErr, "README.md\n", tc.diffErr, &deployed))
				_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testParentSHA+" 2026-12-10T11:00:00Z\n"), 0o600)

				rec := httptest.NewRecorder()
				srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
				}
				var resp syncMainResponse
				_ = json.Unmarshal(rec.Body.Bytes(), &resp)
				if deployed || len(ci.getCalls) != 1 || resp.Action != "pending_ci" {
					t.Fatalf("expected fail-closed pending_ci, resp=%+v deployed=%t ciCalls=%v", resp, deployed, ci.getCalls)
				}
			})
		}
	})
}

func TestHandleDeployStaging_DocsOnlyAndMixedCommits(t *testing.T) {
	makeRunner := func(srv **cdServer, diffOut string, deployCount *int) *fakeCmdRunner {
		return &fakeCmdRunner{
			fn: func(name string, args []string) ([]byte, error) {
				switch {
				case name == "git" && slices.Contains(args, "fetch"):
					return nil, nil
				case name == "git" && slices.Contains(args, "rev-parse"):
					return []byte(testMainSHA + "\n"), nil
				case name == "git" && slices.Contains(args, "merge-base"):
					return nil, nil
				case name == "git" && slices.Contains(args, "diff"):
					return []byte(diffOut), nil
				case name == (*srv).deployScript:
					*deployCount++
					_ = os.WriteFile(filepath.Join((*srv).stagingDir, "VERSION"), []byte(testMainSHA+" 2026-12-11T12:30:00Z\n"), 0o600)
					return []byte("deployed ok\n"), nil
				default:
					return nil, errors.New("unexpected command")
				}
			},
		}
	}

	t.Run("docs-only commit skips WaitForCI and rebuild unless forced", func(t *testing.T) {
		var srv *cdServer
		var deployCount int
		ci := &fakeCIChecker{waitErr: errors.New("no CI checks reported")}
		srv = newTestCDServer(t, ci, makeRunner(&srv, "docs/dev-flow.md\nopenspec/specs/foo.md\n", &deployCount))
		curVer := testParentSHA + " 2026-12-10T11:00:00Z"
		_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(curVer+"\n"), 0o600)

		// Default (force=false) -> 200 OK, already_deployed=true, skipped_docs_only=true, 0 WaitForCI/deploy calls.
		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("docs-only deploy status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp deployStagingResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.AlreadyDeployed || !resp.SkippedDocsOnly || resp.Version != curVer || resp.SHA != testMainSHA || len(ci.waitCalls) != 0 || deployCount != 0 {
			t.Fatalf("unexpected docs-only deploy resp: %+v waitCalls=%v deployCount=%d", resp, ci.waitCalls, deployCount)
		}

		// With force=true on docs-only commit -> still skips WaitForCI (CI was skipped by paths-ignore) and runs deploy script.
		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(`{"force":true}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("forced docs-only deploy status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode forced: %v", err)
		}
		if resp.AlreadyDeployed || deployCount != 1 || len(ci.waitCalls) != 0 {
			t.Fatalf("expected forced docs-only deploy without WaitForCI, resp=%+v waitCalls=%v deployCount=%d", resp, ci.waitCalls, deployCount)
		}
	})

	t.Run("prompts or mixed code+docs commit requires WaitForCI", func(t *testing.T) {
		for _, diff := range []string{"prompts/implementer.tmpl\n", "README.md\ndevflow.go\n"} {
			var srv *cdServer
			var deployCount int
			ci := &fakeCIChecker{waitStatus: forge.CIStatus{SHA: testMainSHA, State: forge.CIStateFailure, Summary: "lint failed"}}
			srv = newTestCDServer(t, ci, makeRunner(&srv, diff, &deployCount))
			_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testParentSHA+" 2026-12-10T11:00:00Z\n"), 0o600)

			rec := httptest.NewRecorder()
			srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy-staging", strings.NewReader(`{}`)))
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("diff %q status = %d, want 502 (body=%s)", diff, rec.Code, rec.Body.String())
			}
			if len(ci.waitCalls) != 1 || deployCount != 0 {
				t.Fatalf("diff %q expected 1 WaitForCI call and 0 deploys, got waitCalls=%v deployCount=%d", diff, ci.waitCalls, deployCount)
			}
		}
	})
}

func TestIsDocsOnlyPathAndExtractVersionSHA(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"README.md", true},
		{"./AGENTS.md", true},
		{"docs/dev-flow.md", true},
		{"docs/nested/guide.md", true},
		{"openspec/config.yaml", true},
		{"openspec/changes/sac-453/tasks.md", true},
		{"docs/architecture/context-map.json", false},
		{"docs/designs/factory-cockpit/cockpit-blueprint.html", false},
		{"prompts/code_reviewer.tmpl", false},
		{"evals/runner/run_suite.py", false},
		{"Makefile", false},
		{"deploy/deploy-staging.sh", false},
		{"cmd/hatchery-cd/server.go", false},
		{"openspec-not-dir.go", false},
		{"", false},
	} {
		if got := isDocsOnlyPath(tc.path); got != tc.want {
			t.Errorf("isDocsOnlyPath(%q) = %t, want %t", tc.path, got, tc.want)
		}
	}

	if got := extractVersionSHA(testMainSHA + " 2026-12-11T10:00:00Z"); got != testMainSHA {
		t.Errorf("extractVersionSHA valid = %q, want %q", got, testMainSHA)
	}
	if got := extractVersionSHA("not-a-sha 2026-12-11T10:00:00Z"); got != "" {
		t.Errorf("extractVersionSHA invalid = %q, want empty", got)
	}
	if got := extractVersionSHA(""); got != "" {
		t.Errorf("extractVersionSHA empty = %q, want empty", got)
	}
}

func TestHandleRollbackStaging(t *testing.T) {
	var srv *cdServer
	runner := &fakeCmdRunner{
		fn: func(name string, _ []string) ([]byte, error) {
			if name != srv.rollbackScript {
				return nil, errors.New("unexpected script")
			}
			_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testParentSHA+" 2026-12-09T10:00:00Z\n"), 0o600)
			_ = os.WriteFile(filepath.Join(srv.stagingDir, ".rolled-back-sha"), []byte(testMainSHA+"\n"), 0o600)
			return []byte("rolled back\n"), nil
		},
	}
	srv = newTestCDServer(t, nil, runner)

	// Invalid body rejected with 400.
	rec := httptest.NewRecorder()
	srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/rollback-staging", strings.NewReader(`{"extra":true}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad body status = %d, want 400", rec.Code)
	}

	// Success.
	rec = httptest.NewRecorder()
	srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/rollback-staging", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp rollbackStagingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode rollback: %v", err)
	}
	if resp.Status != "ok" || resp.Version != testParentSHA+" 2026-12-09T10:00:00Z" || resp.RolledBackSHA != testMainSHA {
		t.Fatalf("unexpected rollback resp: %+v", resp)
	}

	// Script failure -> 500.
	srvErr := newTestCDServer(t, nil, &fakeCmdRunner{
		fn: func(_ string, _ []string) ([]byte, error) {
			return []byte("no prev snapshot"), errors.New("exit 1")
		},
	})
	rec = httptest.NewRecorder()
	srvErr.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/rollback-staging", http.NoBody))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("rollback err status = %d, want 500", rec.Code)
	}
}

func TestConfigListenerAndUnixServerLifecycle(t *testing.T) {
	dir := t.TempDir()
	credDir := filepath.Join(dir, "creds")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "forgejo-token"), []byte("local-cred-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("/tmp", "hcd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "cd.sock")
	stagingDir := filepath.Join(dir, "staging")
	if err := os.MkdirAll(stagingDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingDir, "VERSION"), []byte(testMainSHA+" 2026-12-10T10:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CREDENTIALS_DIRECTORY", credDir)
	t.Setenv("FORGEJO_TOKEN", "")
	t.Setenv("HATCHERY_CD_SOCK", sockPath)
	t.Setenv("HATCHERY_STAGING_DIR", stagingDir)
	t.Setenv("HATCHERY_STAGING_PREV_DIR", filepath.Join(dir, "prev"))
	t.Setenv("HATCHERY_PROD_DIR", filepath.Join(dir, "prod"))
	t.Setenv("HATCHERY_SRC_DIR", filepath.Join(dir, "src"))
	t.Setenv("LISTEN_PID", "")
	t.Setenv("LISTEN_FDS", "")

	cfg, err := loadCDConfig()
	if err != nil {
		t.Fatalf("loadCDConfig: %v", err)
	}
	if cfg.forgejoToken != "local-cred-value" || cfg.sockPath != sockPath || cfg.deployScript != filepath.Join(dir, "src", "deploy", "deploy-staging.sh") || cfg.uiDeployScript != filepath.Join(dir, "src", "deploy", "deploy-ui.sh") {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}

	// Start daemon over Unix socket, query GET /status, then shut down cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx)
	}()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(dialCtx, "unix", sockPath)
			},
		},
		Timeout: 2 * time.Second,
	}

	var resp *http.Response
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err = client.Get("http://cd/status")
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		cancel()
		t.Fatalf("GET /status over unix socket failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var st statusResponse
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		cancel()
		t.Fatalf("decode unix status: %v", err)
	}
	if st.Status != "ok" || st.StagingVersion != testMainSHA+" 2026-12-10T10:00:00Z" {
		cancel()
		t.Fatalf("unexpected unix status: %+v", st)
	}

	cancel()
	if runErr := <-errCh; runErr != nil {
		t.Fatalf("run returned error on shutdown: %v", runErr)
	}
}

func TestHelpersAndExecRunner(t *testing.T) {
	out, err := (execCmdRunner{}).Run(context.Background(), "echo", "hello")
	if err != nil || strings.TrimSpace(string(out)) != "hello" {
		t.Fatalf("execCmdRunner echo = (%q, %v)", string(out), err)
	}

	// Verify SIGTERM-ignoring grandchild is terminated via process-group SIGKILL after killWaitDelay.
	start := time.Now()
	cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := (execCmdRunner{killWaitDelay: 100 * time.Millisecond}).Run(cancelCtx, "sh", "-c", "trap '' TERM; sleep 30"); err == nil {
		t.Fatal("expected SIGTERM-ignoring command to fail on timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("SIGTERM-ignoring grandchild took %s to die, want <2s via SIGKILL", elapsed)
	}

	// Verify buildSubprocessEnv configures safe.directory, GIT_TERMINAL_PROMPT=0, GIT_ASKPASS, and redaction works.
	srcDir := t.TempDir()
	env, envCleanup, err := buildSubprocessEnv(cdConfig{
		srcDir:       srcDir,
		forgejoToken: "local-sample-cred",
	})
	if err != nil {
		t.Fatalf("buildSubprocessEnv: %v", err)
	}
	defer envCleanup()
	envMap := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	if envMap["GIT_TERMINAL_PROMPT"] != "0" || envMap["GIT_CONFIG_COUNT"] != "1" || envMap["GIT_CONFIG_KEY_0"] != "safe.directory" || envMap["GIT_CONFIG_VALUE_0"] != canonicalSafeDir(srcDir) {
		t.Fatalf("unexpected git env overrides: %v", envMap)
	}
	if envMap["FORGEJO_TOKEN"] != "local-sample-cred" || envMap["GIT_ASKPASS"] == "" {
		t.Fatalf("expected GIT_ASKPASS and FORGEJO_TOKEN in env")
	}
	if info, statErr := os.Stat(envMap["GIT_ASKPASS"]); statErr != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 git-askpass helper, err=%v mode=%v", statErr, info)
	}

	// Verify runDeployScript detaches from caller cancellation and redacts secrets from command errors.
	canceledParent, cancelParent := context.WithCancel(context.Background())
	cancelParent()
	var sawActiveCtx bool
	srv := newTestCDServer(t, nil, ctxCheckRunner{onRun: func(ctx context.Context) {
		sawActiveCtx = ctx.Err() == nil
	}})
	srv.secrets = []string{"local-sample-cred"}
	if _, err := srv.runDeployScript(canceledParent, testMainSHA, false); err != nil {
		t.Fatalf("runDeployScript with canceled caller ctx: %v", err)
	}
	if !sawActiveCtx {
		t.Fatal("expected runDeployScript to execute under a non-canceled detached context")
	}
	redactedErr := srv.formatCommandError("git fetch", errors.New("exit 128"), []byte("fatal: local-sample-cred rejected"))
	if strings.Contains(redactedErr, "local-sample-cred") {
		t.Fatalf("expected secret redacted from command error, got %q", redactedErr)
	}

	long := bytes.Repeat([]byte("a"), maxErrorOutputBytes+50)
	if got := trimOutput(long); len(got) != maxErrorOutputBytes {
		t.Fatalf("trimOutput len = %d, want %d", len(got), maxErrorOutputBytes)
	}

	if got := formatFailedCISummary(testMainSHA, forge.CIStatus{State: forge.CIStateError}); !strings.Contains(got, "state=error") {
		t.Fatalf("unexpected failed CI summary: %q", got)
	}

	// Missing optional credential returns empty string without error.
	t.Setenv("CREDENTIALS_DIRECTORY", t.TempDir())
	t.Setenv("FORGEJO_TOKEN", "")
	tok, err := loadOptionalSecret("FORGEJO_TOKEN", "forgejo-token")
	if err != nil || tok != "" {
		t.Fatalf("missing cred = (%q, %v), want empty nil", tok, err)
	}

	// Invalid Forgejo URL fails newCDServer.
	if _, _, err := newCDServer(cdConfig{forgejoURL: "://bad-url", forgejoToken: "tok"}); err == nil {
		t.Fatal("expected error for invalid forgejoURL")
	}
}

type ctxCheckRunner struct {
	onRun func(ctx context.Context)
}

func (r ctxCheckRunner) Run(ctx context.Context, _ string, _ ...string) ([]byte, error) {
	if r.onRun != nil {
		r.onRun(ctx)
	}
	return nil, nil
}

func TestSyncMainDeploysUI(t *testing.T) {
	const uiScript = "/opt/hatchery/src/deploy/deploy-ui.sh"

	t.Run("deploys both staging and ui on green CI", func(t *testing.T) {
		var srv *cdServer
		runner := &fakeCmdRunner{fn: func(name string, args []string) ([]byte, error) {
			switch name {
			case "git":
				return []byte(testMainSHA + "\n"), nil
			case srv.deployScript:
				_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testMainSHA+" 2026-12-14T12:00:00Z\n"), 0o600)
				return []byte("deployed staging"), nil
			case srv.uiDeployScript:
				if len(args) != 2 || args[0] != "--ref" || args[1] != testMainSHA {
					t.Fatalf("unexpected uiDeployScript args: %v", args)
				}
				_ = os.WriteFile(filepath.Join(srv.prodDir, "UI_VERSION"), []byte(testMainSHA+" 2026-12-14T12:00:05Z\n"), 0o600)
				return []byte("deployed ui"), nil
			default:
				return nil, fmt.Errorf("unexpected cmd %s", name)
			}
		}}
		srv = newTestCDServer(t, &fakeCIChecker{getStatus: forge.CIStatus{State: forge.CIStateSuccess}}, runner)
		srv.uiDeployScript = uiScript

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		var resp syncMainResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Action != "deployed" || !versionHasSHA(resp.Version, testMainSHA) || !versionHasSHA(resp.UIVersion, testMainSHA) {
			t.Fatalf("unexpected resp: %+v", resp)
		}
	})

	t.Run("deploys stale ui when staging already matches main", func(t *testing.T) {
		var srv *cdServer
		runner := &fakeCmdRunner{fn: func(name string, _ []string) ([]byte, error) {
			switch name {
			case "git":
				return []byte(testMainSHA + "\n"), nil
			case srv.uiDeployScript:
				_ = os.WriteFile(filepath.Join(srv.prodDir, "UI_VERSION"), []byte(testMainSHA+" 2026-12-14T12:00:05Z\n"), 0o600)
				return []byte("deployed ui"), nil
			default:
				return nil, fmt.Errorf("unexpected cmd %s", name)
			}
		}}
		srv = newTestCDServer(t, &fakeCIChecker{getStatus: forge.CIStatus{State: forge.CIStateSuccess}}, runner)
		srv.uiDeployScript = uiScript
		if err := os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testMainSHA+" 2026-12-14T12:00:00Z\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srv.prodDir, "UI_VERSION"), []byte(testParentSHA+" 2026-12-14T11:00:00Z\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		var resp syncMainResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Action != "deployed_ui" || !versionHasSHA(resp.UIVersion, testMainSHA) {
			t.Fatalf("unexpected resp: %+v", resp)
		}
	})

	t.Run("returns 500 when ui deploy fails so timer retries", func(t *testing.T) {
		var srv *cdServer
		runner := &fakeCmdRunner{fn: func(name string, _ []string) ([]byte, error) {
			switch name {
			case "git":
				return []byte(testMainSHA + "\n"), nil
			case srv.deployScript:
				_ = os.WriteFile(filepath.Join(srv.stagingDir, "VERSION"), []byte(testMainSHA+" 2026-12-14T12:00:00Z\n"), 0o600)
				return []byte("deployed staging"), nil
			case srv.uiDeployScript:
				return []byte("ui build failed"), errors.New("exit 1")
			default:
				return nil, fmt.Errorf("unexpected cmd %s", name)
			}
		}}
		srv = newTestCDServer(t, &fakeCIChecker{getStatus: forge.CIStatus{State: forge.CIStateSuccess}}, runner)
		srv.uiDeployScript = uiScript

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sync-main", http.NoBody))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
		}
	})
}
