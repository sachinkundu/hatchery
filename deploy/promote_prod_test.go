package deploy_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testTenantID = "11111111-2222-3333-4444-555555555555"

func promoteScriptPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("promote-prod.sh")
	if err != nil {
		t.Fatalf("resolve promote-prod.sh: %v", err)
	}
	return path
}

func rollbackScriptPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("rollback-prod.sh")
	if err != nil {
		t.Fatalf("resolve rollback-prod.sh: %v", err)
	}
	return path
}

func runScript(t *testing.T, scriptPath string, env map[string]string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command(scriptPath, args...)
	overrides := make(map[string]string, len(env))
	maps.Copy(overrides, env)
	var cmdEnv []string
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		switch strings.ToLower(k) {
		case "http_proxy", "https_proxy", "all_proxy", "no_proxy":
			continue
		}
		if _, replaced := overrides[k]; replaced {
			continue
		}
		cmdEnv = append(cmdEnv, entry)
	}
	if _, ok := overrides["NO_PROXY"]; !ok {
		cmdEnv = append(cmdEnv, "NO_PROXY=127.0.0.1,localhost")
	}
	for k, v := range overrides {
		cmdEnv = append(cmdEnv, k+"="+v)
	}
	cmd.Env = cmdEnv
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func makeTestJWT(t *testing.T, tenantSub string) string {
	t.Helper()
	headerBytes, err := json.Marshal(map[string]string{"alg": "none"})
	if err != nil {
		t.Fatalf("marshal jwt header: %v", err)
	}
	payloadBytes, err := json.Marshal(map[string]string{"sub": tenantSub})
	if err != nil {
		t.Fatalf("marshal jwt payload: %v", err)
	}
	h := base64.RawURLEncoding.EncodeToString(headerBytes)
	p := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return h + "." + p + ".sig"
}

func writeBinaryFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func startUnixRunnerServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	// Use a short directory under /tmp to stay well below macOS's 104-byte sun_path limit.
	sockDir, err := os.MkdirTemp("/tmp", "hry-sock-*")
	if err != nil {
		t.Fatalf("mkdtemp unix socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	sockPath := filepath.Join(sockDir, "runner.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sockPath
}

type promoteFixture struct {
	tmp           string
	stagingDir    string
	prodDir       string
	prevDir       string
	tokenFile     string
	tokenValue    string
	lockFile      string
	systemctlLog  string
	systemctlStub string
	jailDir       string
	hatchetServer *httptest.Server
	healthzServer *httptest.Server
	runnerSock    string

	mu            sync.Mutex
	hatchetCalls  []string
	healthzCalls  atomic.Int32
	stagingBin    []byte
	stagingLinear []byte
	stagingVer    string
	prodBin       []byte
	prodLinear    []byte
	prodVer       string
}

func newPromoteFixture(
	t *testing.T,
	hatchetHandlerFn func(f *promoteFixture, w http.ResponseWriter, r *http.Request),
	runnerHandler http.HandlerFunc,
	healthzHandler http.HandlerFunc,
	isActiveExit int,
) *promoteFixture {
	t.Helper()
	tmp := t.TempDir()
	f := &promoteFixture{
		tmp:           tmp,
		stagingDir:    filepath.Join(tmp, "opt-hatchery-staging"),
		prodDir:       filepath.Join(tmp, "opt-hatchery"),
		prevDir:       filepath.Join(tmp, "opt-hatchery-prev"),
		tokenFile:     filepath.Join(tmp, "hatchet-token"),
		tokenValue:    makeTestJWT(t, testTenantID),
		lockFile:      filepath.Join(tmp, "deploy.lock"),
		systemctlLog:  filepath.Join(tmp, "systemctl.log"),
		jailDir:       filepath.Join(tmp, "jails"),
		stagingBin:    []byte("#!/bin/sh\n# staging-hatchery\x00\x01\xfe\xff\n"),
		stagingLinear: []byte("#!/bin/sh\n# staging-linear\x00\x02\xfd\xfe\n"),
		stagingVer:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 2026-12-10T07:00:00Z\n",
		prodBin:       []byte("#!/bin/sh\n# prod-hatchery-old\x00\x10\x20\n"),
		prodLinear:    []byte("#!/bin/sh\n# prod-linear-old\x00\x30\x40\n"),
		prodVer:       "0000000000000000000000000000000000000000 2026-12-09T07:00:00Z\n",
	}

	writeBinaryFile(t, f.tokenFile, []byte(f.tokenValue+"\n"), 0o600)
	f.systemctlStub = writeSystemctlStub(t, tmp, f.systemctlLog, isActiveExit)

	// Populate staging artifacts.
	writeBinaryFile(t, filepath.Join(f.stagingDir, "hatchery"), f.stagingBin, 0o755)
	writeBinaryFile(t, filepath.Join(f.stagingDir, "hatchery-linear"), f.stagingLinear, 0o755)
	writeBinaryFile(t, filepath.Join(f.stagingDir, "VERSION"), []byte(f.stagingVer), 0o644)
	writeRepoFile(t, f.stagingDir, "prompts/dev.tmpl", "staging prompt v2\n")
	writeRepoFile(t, f.stagingDir, "prompts/sub/nested.tmpl", "nested v2\n")
	writeRepoFile(t, f.stagingDir, "evals/README.md", "staging evals v2\n")

	// Populate existing prod artifacts + src/ canary + evals/.venv runtime canary.
	writeBinaryFile(t, filepath.Join(f.prodDir, "hatchery"), f.prodBin, 0o755)
	writeBinaryFile(t, filepath.Join(f.prodDir, "hatchery-linear"), f.prodLinear, 0o755)
	writeBinaryFile(t, filepath.Join(f.prodDir, "VERSION"), []byte(f.prodVer), 0o644)
	writeRepoFile(t, f.prodDir, "prompts/dev.tmpl", "prod prompt v1\n")
	writeRepoFile(t, f.prodDir, "prompts/old-only.tmpl", "old prompt\n")
	writeRepoFile(t, f.prodDir, "evals/old.txt", "prod evals v1\n")
	writeRepoFile(t, f.prodDir, "evals/.venv/keep.txt", "runtime-venv\n")
	writeRepoFile(t, f.prodDir, "src/keep.txt", "live-src-checkout\n")

	var hatchetHandler http.HandlerFunc
	if hatchetHandlerFn == nil {
		hatchetHandler = f.idleHatchetHandler()
	} else {
		hatchetHandler = func(w http.ResponseWriter, r *http.Request) {
			hatchetHandlerFn(f, w, r)
		}
	}
	f.hatchetServer = httptest.NewServer(hatchetHandler)
	t.Cleanup(f.hatchetServer.Close)

	if runnerHandler == nil {
		runnerHandler = func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/status" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":        "ok",
				"busy":          false,
				"active_job_id": "",
			})
		}
	}
	f.runnerSock = startUnixRunnerServer(t, runnerHandler)

	if healthzHandler == nil {
		healthzHandler = func(w http.ResponseWriter, r *http.Request) {
			f.healthzCalls.Add(1)
			if r.Method != http.MethodGet || r.URL.Path != "/healthz" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		}
	}
	f.healthzServer = httptest.NewServer(healthzHandler)
	t.Cleanup(f.healthzServer.Close)

	return f
}

func (f *promoteFixture) idleHatchetHandler() http.HandlerFunc {
	return f.hatchetHandlerWithRows(nil, nil)
}

func (f *promoteFixture) hatchetHandlerWithRows(workflowRows, taskRows []map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		wantPath := "/api/v1/stable/tenants/" + testTenantID + "/workflow-runs"
		if r.URL.Path != wantPath {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer "+f.tokenValue {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		if _, err := time.Parse(time.RFC3339, q.Get("since")); err != nil {
			http.Error(w, "invalid since", http.StatusBadRequest)
			return
		}
		statuses := q["statuses"]
		if !slices.Contains(statuses, "RUNNING") || !slices.Contains(statuses, "QUEUED") {
			http.Error(w, "missing RUNNING/QUEUED statuses", http.StatusBadRequest)
			return
		}
		onlyTasks := q.Get("only_tasks")
		f.mu.Lock()
		f.hatchetCalls = append(f.hatchetCalls, onlyTasks)
		f.mu.Unlock()

		var rows []map[string]any
		switch onlyTasks {
		case "false":
			rows = workflowRows
		case "true":
			rows = taskRows
		default:
			http.Error(w, "invalid only_tasks", http.StatusBadRequest)
			return
		}
		if rows == nil {
			rows = []map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"rows": rows})
	}
}

func (f *promoteFixture) env() map[string]string {
	return map[string]string{
		"HATCHERY_STAGING_DIR":          f.stagingDir,
		"HATCHERY_PROD_DIR":             f.prodDir,
		"HATCHERY_PREV_DIR":             f.prevDir,
		"HATCHERY_PROD_TOKEN_FILE":      f.tokenFile,
		"HATCHERY_HATCHET_API_URL":      f.hatchetServer.URL,
		"HATCHERY_RUNNER_SOCK":          f.runnerSock,
		"HATCHERY_HEALTHZ_URL":          f.healthzServer.URL + "/healthz",
		"HATCHERY_HEALTHZ_TIMEOUT":      "5",
		"HATCHERY_SETTLE_SECONDS":       "0",
		"HATCHERY_SYSTEMCTL":            f.systemctlStub,
		"HATCHERY_LOCK_FILE":            f.lockFile,
		"HATCHERY_FIRECRACKER_JAIL_DIR": f.jailDir,
	}
}

func (f *promoteFixture) prodCanaryPaths() []string {
	return []string{
		filepath.Join(f.prodDir, "hatchery"),
		filepath.Join(f.prodDir, "hatchery-linear"),
		filepath.Join(f.prodDir, "VERSION"),
		filepath.Join(f.prodDir, "prompts", "dev.tmpl"),
		filepath.Join(f.prodDir, "prompts", "old-only.tmpl"),
		filepath.Join(f.prodDir, "src", "keep.txt"),
	}
}

func assertSystemctlProdCalls(t *testing.T, logPath string) {
	t.Helper()
	sysBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read systemctl log: %v", err)
	}
	got := strings.Split(strings.TrimSpace(string(sysBytes)), "\n")
	want := []string{
		"restart hatchery.service hatchery-linear.service",
		"is-active --quiet hatchery.service",
		"is-active --quiet hatchery-linear.service",
	}
	if !slices.Equal(got, want) {
		t.Errorf("systemctl calls = %v, want %v", got, want)
	}
}

func assertNoNextFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".next") {
			t.Errorf("unexpected leftover .next artifact in %s: %s", dir, entry.Name())
		}
	}
}

func TestPromoteAndRollbackHelp(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		t.Run("promote "+flag, func(t *testing.T) {
			stdout, stderr, err := runScript(t, promoteScriptPath(t), nil, flag)
			if err != nil {
				t.Fatalf("promote-prod.sh %s failed: %v\nstderr: %s", flag, err, stderr)
			}
			for _, want := range []string{"Usage:", "--wait", "--poll-interval", "--timeout", "--force", "--dry-run"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("promote help missing %q:\n%s", want, stdout)
				}
			}
		})
		t.Run("rollback "+flag, func(t *testing.T) {
			stdout, stderr, err := runScript(t, rollbackScriptPath(t), nil, flag)
			if err != nil {
				t.Fatalf("rollback-prod.sh %s failed: %v\nstderr: %s", flag, err, stderr)
			}
			for _, want := range []string{"Usage:", "--dry-run"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("rollback help missing %q:\n%s", want, stdout)
				}
			}
		})
	}
}

func TestPromoteProdRefusesActiveHatchetRuns(t *testing.T) {
	cases := []struct {
		name         string
		workflowRows []map[string]any
		taskRows     []map[string]any
		wantID       string
		wantName     string
	}{
		{
			name: "active workflow run on only_tasks=false",
			workflowRows: []map[string]any{
				{
					"metadata":    map[string]any{"id": "wf-run-running-101"},
					"displayName": "dev-flow-SAC-999",
					"status":      "RUNNING",
				},
			},
			wantID:   "wf-run-running-101",
			wantName: "dev-flow-SAC-999",
		},
		{
			name: "queued task run only on only_tasks=true",
			taskRows: []map[string]any{
				{
					"taskExternalId": "task-run-queued-202",
					"displayName":    "apply-change",
					"status":         "QUEUED",
				},
			},
			wantID:   "task-run-queued-202",
			wantName: "apply-change",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPromoteFixture(t, func(fix *promoteFixture, w http.ResponseWriter, r *http.Request) {
				fix.hatchetHandlerWithRows(tc.workflowRows, tc.taskRows)(w, r)
			}, nil, nil, 0)

			beforeProd := snapshotFiles(t, f.prodCanaryPaths())

			stdout, stderr, err := runScript(t, promoteScriptPath(t), f.env())
			if err == nil {
				t.Fatalf("expected non-zero exit when Hatchet has active run, got nil\nstdout:\n%s", stdout)
			}
			if !strings.Contains(stderr, tc.wantID) {
				t.Errorf("stderr missing active run ID %q:\n%s", tc.wantID, stderr)
			}
			if !strings.Contains(stderr, tc.wantName) {
				t.Errorf("stderr missing display name %q:\n%s", tc.wantName, stderr)
			}
			if strings.Contains(stdout+stderr, f.tokenValue) {
				t.Errorf("token leaked into script output")
			}

			// Verify both only_tasks=false and only_tasks=true were queried.
			f.mu.Lock()
			calls := slices.Clone(f.hatchetCalls)
			f.mu.Unlock()
			if !slices.Contains(calls, "false") || !slices.Contains(calls, "true") {
				t.Errorf("expected both only_tasks=false and only_tasks=true queries, got %v", calls)
			}

			assertFilesUnchanged(t, beforeProd)
			if _, err := os.Stat(f.prevDir); !os.IsNotExist(err) {
				t.Errorf("expected prevDir %s not to be created on refusal, stat err=%v", f.prevDir, err)
			}
			if _, err := os.Stat(f.systemctlLog); !os.IsNotExist(err) {
				t.Errorf("expected zero systemctl calls on refusal, log exists")
			}
		})
	}
}

func TestPromoteProdRefusesActiveFirecrackerVM(t *testing.T) {
	t.Run("runner /status busy true", func(t *testing.T) {
		runnerBusy := func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":        "ok",
				"busy":          true,
				"active_job_id": "job-fc-active-42",
			})
		}
		f := newPromoteFixture(t, nil, runnerBusy, nil, 0)
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		_, stderr, err := runScript(t, promoteScriptPath(t), f.env())
		if err == nil {
			t.Fatal("expected non-zero exit when Firecracker runner is busy")
		}
		if !strings.Contains(stderr, "job-fc-active-42") {
			t.Errorf("stderr missing active VM job ID:\n%s", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
		if _, err := os.Stat(f.prevDir); !os.IsNotExist(err) {
			t.Errorf("expected prevDir untouched on VM busy refusal, stat err=%v", err)
		}
		if _, err := os.Stat(f.systemctlLog); !os.IsNotExist(err) {
			t.Errorf("expected zero systemctl calls on VM busy refusal")
		}
	})

	t.Run("runner /status 404 fallback detects active jail dir", func(t *testing.T) {
		runner404 := func(w http.ResponseWriter, _ *http.Request) {
			http.NotFound(w, &http.Request{})
		}
		f := newPromoteFixture(t, nil, runner404, nil, 0)
		if err := os.MkdirAll(filepath.Join(f.jailDir, "run-legacy-77"), 0o755); err != nil {
			t.Fatalf("mkdir jail dir: %v", err)
		}
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		_, stderr, err := runScript(t, promoteScriptPath(t), f.env())
		if err == nil {
			t.Fatal("expected non-zero exit when 404 fallback detects run-* jail")
		}
		if !strings.Contains(stderr, "run-legacy-77") {
			t.Errorf("stderr missing fallback jail name run-legacy-77:\n%s", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
	})
}

func TestPromoteProdFailClosedErrors(t *testing.T) {
	t.Run("hatchet API 500", func(t *testing.T) {
		f := newPromoteFixture(t, func(_ *promoteFixture, w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "internal error", http.StatusInternalServerError)
		}, nil, nil, 0)
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		_, stderr, err := runScript(t, promoteScriptPath(t), f.env())
		if err == nil {
			t.Fatal("expected non-zero exit on Hatchet API 500")
		}
		if !strings.Contains(stderr, "HTTP 500") {
			t.Errorf("stderr = %q, want HTTP 500", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
		if _, err := os.Stat(f.prevDir); !os.IsNotExist(err) {
			t.Errorf("expected prevDir untouched on API 500")
		}
	})

	t.Run("hatchet API unreachable", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		f.hatchetServer.Close()
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		_, stderr, err := runScript(t, promoteScriptPath(t), f.env())
		if err == nil {
			t.Fatal("expected non-zero exit when Hatchet API is unreachable")
		}
		if !strings.Contains(stderr, "Hatchet API") {
			t.Errorf("stderr = %q, want Hatchet API error", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
	})

	t.Run("hatchet API invalid JSON", func(t *testing.T) {
		f := newPromoteFixture(t, func(_ *promoteFixture, w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("not-json"))
		}, nil, nil, 0)
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		_, stderr, err := runScript(t, promoteScriptPath(t), f.env())
		if err == nil {
			t.Fatal("expected non-zero exit on invalid JSON")
		}
		if !strings.Contains(stderr, "invalid JSON") {
			t.Errorf("stderr = %q, want invalid JSON", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
	})

	t.Run("runner socket missing", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())
		env := f.env()
		env["HATCHERY_RUNNER_SOCK"] = filepath.Join(f.tmp, "missing.sock")

		_, stderr, err := runScript(t, promoteScriptPath(t), env)
		if err == nil {
			t.Fatal("expected non-zero exit when runner socket is missing")
		}
		if !strings.Contains(stderr, "socket not found") {
			t.Errorf("stderr = %q, want socket not found", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
	})

	t.Run("runner status 500", func(t *testing.T) {
		f := newPromoteFixture(t, nil, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "runner broke", http.StatusInternalServerError)
		}, nil, 0)
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		_, stderr, err := runScript(t, promoteScriptPath(t), f.env())
		if err == nil {
			t.Fatal("expected non-zero exit when runner /status returns 500")
		}
		if !strings.Contains(stderr, "HTTP 500") {
			t.Errorf("stderr = %q, want HTTP 500", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
	})

	t.Run("missing or malformed token file", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		envMissing := f.env()
		envMissing["HATCHERY_PROD_TOKEN_FILE"] = filepath.Join(f.tmp, "no-such-token")
		if _, _, err := runScript(t, promoteScriptPath(t), envMissing); err == nil {
			t.Fatal("expected non-zero exit on missing token file")
		}

		badToken := filepath.Join(f.tmp, "bad-token")
		writeBinaryFile(t, badToken, []byte("not-a-jwt\n"), 0o600)
		envBad := f.env()
		envBad["HATCHERY_PROD_TOKEN_FILE"] = badToken
		if _, _, err := runScript(t, promoteScriptPath(t), envBad); err == nil {
			t.Fatal("expected non-zero exit on malformed JWT")
		}
		assertFilesUnchanged(t, beforeProd)
	})

	t.Run("invalid CLI flags and overlapping dirs", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		for _, args := range [][]string{
			{"--unknown-flag"},
			{"positional"},
			{"--poll-interval", "0"},
			{"--poll-interval", "abc"},
			{"--timeout", "-1"},
		} {
			if _, _, err := runScript(t, promoteScriptPath(t), f.env(), args...); err == nil {
				t.Errorf("expected non-zero exit for args %v", args)
			}
		}

		envOverlap := f.env()
		envOverlap["HATCHERY_PREV_DIR"] = filepath.Join(f.prodDir, "prev-nested")
		if _, stderr, err := runScript(t, promoteScriptPath(t), envOverlap); err == nil {
			t.Fatal("expected non-zero exit for overlapping prev/prod dirs")
		} else if !strings.Contains(stderr, "must not overlap") {
			t.Errorf("stderr = %q, want overlap error", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
	})
}

func TestPromoteProdWaitPolling(t *testing.T) {
	t.Run("drains from 1 active run to 0 and promotes", func(t *testing.T) {
		var pollCount atomic.Int32
		f := newPromoteFixture(t, func(fix *promoteFixture, w http.ResponseWriter, r *http.Request) {
			onlyTasks := r.URL.Query().Get("only_tasks")
			var wfRows []map[string]any
			if onlyTasks == "false" && pollCount.Add(1) == 1 {
				wfRows = []map[string]any{
					{
						"metadata":    map[string]any{"id": "wf-draining-1"},
						"displayName": "polestr-ticket-12",
						"status":      "RUNNING",
					},
				}
			}
			fix.hatchetHandlerWithRows(wfRows, nil)(w, r)
		}, nil, nil, 0)

		stdout, stderr, err := runScript(t, promoteScriptPath(t), f.env(),
			"--wait", "--poll-interval", "1", "--timeout", "15")
		if err != nil {
			t.Fatalf("--wait promotion failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.Contains(stderr, "wf-draining-1") {
			t.Errorf("expected stderr to log initial active run wf-draining-1:\n%s", stderr)
		}
		if pollCount.Load() < 2 {
			t.Errorf("expected at least 2 polls, got %d", pollCount.Load())
		}
		gotBin, err := os.ReadFile(filepath.Join(f.prodDir, "hatchery"))
		if err != nil || !bytes.Equal(gotBin, f.stagingBin) {
			t.Errorf("prod hatchery binary mismatch after --wait promotion (err=%v)", err)
		}
		assertSystemctlProdCalls(t, f.systemctlLog)
	})

	t.Run("times out cleanly when active run never drains", func(t *testing.T) {
		f := newPromoteFixture(t, func(fix *promoteFixture, w http.ResponseWriter, r *http.Request) {
			wfRows := []map[string]any{
				{"metadata": map[string]any{"id": "wf-stuck-99"}, "displayName": "stuck", "status": "RUNNING"},
			}
			fix.hatchetHandlerWithRows(wfRows, nil)(w, r)
		}, nil, nil, 0)
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		_, stderr, err := runScript(t, promoteScriptPath(t), f.env(),
			"--wait", "--poll-interval", "1", "--timeout", "1")
		if err == nil {
			t.Fatal("expected timeout error when active run never drains")
		}
		if !strings.Contains(stderr, "timed out") {
			t.Errorf("stderr = %q, want timed out", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
		if _, err := os.Stat(f.systemctlLog); !os.IsNotExist(err) {
			t.Errorf("expected zero systemctl calls on drain timeout")
		}
	})
}

func TestPromoteProdForceMode(t *testing.T) {
	t.Run("bypasses active run and busy VM with warning", func(t *testing.T) {
		f := newPromoteFixture(t,
			func(fix *promoteFixture, w http.ResponseWriter, r *http.Request) {
				wfRows := []map[string]any{
					{"metadata": map[string]any{"id": "wf-active-force"}, "displayName": "active", "status": "RUNNING"},
				}
				fix.hatchetHandlerWithRows(wfRows, nil)(w, r)
			},
			func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "ok", "busy": true, "active_job_id": "vm-busy-force",
				})
			},
			nil, 0,
		)

		stdout, stderr, err := runScript(t, promoteScriptPath(t), f.env(), "--force")
		if err != nil {
			t.Fatalf("--force promotion failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.Contains(stderr, "WARNING") || !strings.Contains(stderr, "--force") {
			t.Errorf("expected explicit --force warning in stderr:\n%s", stderr)
		}
		gotBin, err := os.ReadFile(filepath.Join(f.prodDir, "hatchery"))
		if err != nil || !bytes.Equal(gotBin, f.stagingBin) {
			t.Errorf("prod hatchery not updated under --force (err=%v)", err)
		}
		assertSystemctlProdCalls(t, f.systemctlLog)
	})

	t.Run("still fails closed when staging artifact is missing", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		if err := os.Remove(filepath.Join(f.stagingDir, "hatchery-linear")); err != nil {
			t.Fatalf("remove staging artifact: %v", err)
		}
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		_, stderr, err := runScript(t, promoteScriptPath(t), f.env(), "--force")
		if err == nil {
			t.Fatal("expected --force to still fail when staging artifact is missing")
		}
		if !strings.Contains(stderr, "hatchery-linear") {
			t.Errorf("stderr = %q, want mention of hatchery-linear", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
	})
}

func TestPromoteProdDryRun(t *testing.T) {
	f := newPromoteFixture(t, nil, nil, nil, 0)
	beforeProd := snapshotFiles(t, f.prodCanaryPaths())

	stdout, stderr, err := runScript(t, promoteScriptPath(t), f.env(), "--dry-run")
	if err != nil {
		t.Fatalf("--dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	for _, want := range []string{
		"[dry-run]",
		f.stagingDir,
		f.prodDir,
		f.prevDir,
		"hatchery.service",
		"hatchery-linear.service",
		"/healthz",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("--dry-run stdout missing %q:\n%s", want, stdout)
		}
	}
	assertFilesUnchanged(t, beforeProd)
	if _, err := os.Stat(f.prevDir); !os.IsNotExist(err) {
		t.Errorf("expected prevDir not created in --dry-run")
	}
	if _, err := os.Stat(f.lockFile); !os.IsNotExist(err) {
		t.Errorf("expected lock file not created in --dry-run")
	}
	if _, err := os.Stat(f.systemctlLog); !os.IsNotExist(err) {
		t.Errorf("expected zero systemctl calls in --dry-run")
	}
}

func TestPromoteProdFullAndRollbackRoundTrip(t *testing.T) {
	f := newPromoteFixture(t, nil, nil, nil, 0)
	srcCanary := snapshotFiles(t, []string{filepath.Join(f.prodDir, "src", "keep.txt")})

	// 1. Run full promotion.
	stdout, stderr, err := runScript(t, promoteScriptPath(t), f.env())
	if err != nil {
		t.Fatalf("promote-prod.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	// Verify /opt/hatchery-prev captured exact previous Prod bytes.
	for name, wantBytes := range map[string][]byte{
		"hatchery":        f.prodBin,
		"hatchery-linear": f.prodLinear,
		"VERSION":         []byte(f.prodVer),
	} {
		got, err := os.ReadFile(filepath.Join(f.prevDir, name))
		if err != nil {
			t.Fatalf("read prev/%s: %v", name, err)
		}
		if !bytes.Equal(got, wantBytes) {
			t.Errorf("prev/%s bytes mismatch", name)
		}
	}
	if got, err := os.ReadFile(filepath.Join(f.prevDir, "prompts", "old-only.tmpl")); err != nil || string(got) != "old prompt\n" {
		t.Errorf("prev/prompts/old-only.tmpl = %q (err=%v)", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(f.prevDir, "src")); !os.IsNotExist(err) {
		t.Errorf("prev should not copy prod/src, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(f.prevDir, "evals", ".venv")); !os.IsNotExist(err) {
		t.Errorf("prev should not copy prod/evals/.venv, stat err=%v", err)
	}

	// Verify /opt/hatchery now byte-matches /opt/hatchery-staging with exact permissions.
	for _, item := range []struct {
		name string
		want []byte
		mode os.FileMode
	}{
		{name: "hatchery", want: f.stagingBin, mode: 0o755},
		{name: "hatchery-linear", want: f.stagingLinear, mode: 0o755},
		{name: "VERSION", want: []byte(f.stagingVer), mode: 0o644},
	} {
		p := filepath.Join(f.prodDir, item.name)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat prod/%s: %v", item.name, err)
		}
		if info.Mode().Perm() != item.mode {
			t.Errorf("prod/%s mode = %04o, want %04o", item.name, info.Mode().Perm(), item.mode)
		}
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read prod/%s: %v", item.name, err)
		}
		if !bytes.Equal(got, item.want) {
			t.Errorf("prod/%s bytes do not match staging", item.name)
		}
	}
	if got, err := os.ReadFile(filepath.Join(f.prodDir, "prompts", "dev.tmpl")); err != nil || string(got) != "staging prompt v2\n" {
		t.Errorf("prod/prompts/dev.tmpl = %q (err=%v)", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(f.prodDir, "prompts", "old-only.tmpl")); !os.IsNotExist(err) {
		t.Errorf("expected stale prod prompt old-only.tmpl deleted after promote")
	}
	if got, err := os.ReadFile(filepath.Join(f.prodDir, "evals", "README.md")); err != nil || string(got) != "staging evals v2\n" {
		t.Errorf("prod/evals/README.md = %q (err=%v)", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(f.prodDir, "evals", "old.txt")); !os.IsNotExist(err) {
		t.Errorf("expected stale prod evals/old.txt deleted after promote")
	}
	if _, err := exec.LookPath("rsync"); err == nil {
		if _, err := os.Stat(filepath.Join(f.prodDir, "evals", ".venv", "keep.txt")); err != nil {
			t.Errorf("expected rsync promote to preserve prod/evals/.venv/keep.txt: %v", err)
		}
	}
	assertNoNextFiles(t, f.prodDir)
	assertFilesUnchanged(t, srcCanary)
	assertSystemctlProdCalls(t, f.systemctlLog)
	if f.healthzCalls.Load() < 1 {
		t.Errorf("expected /healthz to be queried during promote")
	}

	// 2. Test rollback-prod.sh --dry-run does not mutate Prod.
	if err := os.Remove(f.systemctlLog); err != nil {
		t.Fatalf("reset systemctl log: %v", err)
	}
	beforeDryRollback := snapshotFiles(t, []string{
		filepath.Join(f.prodDir, "hatchery"),
		filepath.Join(f.prodDir, "hatchery-linear"),
		filepath.Join(f.prodDir, "VERSION"),
	})
	rbDryOut, rbDryErr, err := runScript(t, rollbackScriptPath(t), f.env(), "--dry-run")
	if err != nil {
		t.Fatalf("rollback-prod.sh --dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, rbDryOut, rbDryErr)
	}
	if !strings.Contains(rbDryOut, "[dry-run]") {
		t.Errorf("rollback --dry-run stdout missing [dry-run]:\n%s", rbDryOut)
	}
	assertFilesUnchanged(t, beforeDryRollback)
	if _, err := os.Stat(f.systemctlLog); !os.IsNotExist(err) {
		t.Errorf("expected zero systemctl calls during rollback --dry-run")
	}

	// 3. Run real rollback-prod.sh and verify exact previous Prod bytes are restored.
	healthzBeforeRollback := f.healthzCalls.Load()
	rbOut, rbErr, err := runScript(t, rollbackScriptPath(t), f.env())
	if err != nil {
		t.Fatalf("rollback-prod.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, rbOut, rbErr)
	}
	for _, item := range []struct {
		name string
		want []byte
		mode os.FileMode
	}{
		{name: "hatchery", want: f.prodBin, mode: 0o755},
		{name: "hatchery-linear", want: f.prodLinear, mode: 0o755},
		{name: "VERSION", want: []byte(f.prodVer), mode: 0o644},
	} {
		p := filepath.Join(f.prodDir, item.name)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat rolled-back prod/%s: %v", item.name, err)
		}
		if info.Mode().Perm() != item.mode {
			t.Errorf("rolled-back prod/%s mode = %04o, want %04o", item.name, info.Mode().Perm(), item.mode)
		}
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read rolled-back prod/%s: %v", item.name, err)
		}
		if !bytes.Equal(got, item.want) {
			t.Errorf("rolled-back prod/%s bytes do not match pre-promotion snapshot", item.name)
		}
	}
	if got, err := os.ReadFile(filepath.Join(f.prodDir, "prompts", "dev.tmpl")); err != nil || string(got) != "prod prompt v1\n" {
		t.Errorf("rolled-back prod/prompts/dev.tmpl = %q (err=%v)", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(f.prodDir, "prompts", "old-only.tmpl")); err != nil || string(got) != "old prompt\n" {
		t.Errorf("rolled-back prod/prompts/old-only.tmpl = %q (err=%v)", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(f.prodDir, "prompts", "sub", "nested.tmpl")); !os.IsNotExist(err) {
		t.Errorf("expected staging-only prompt removed after rollback")
	}
	assertNoNextFiles(t, f.prodDir)
	assertFilesUnchanged(t, srcCanary)
	assertSystemctlProdCalls(t, f.systemctlLog)
	if f.healthzCalls.Load() <= healthzBeforeRollback {
		t.Errorf("expected /healthz to be verified during rollback")
	}
}

func TestPromoteFirstTimeWithoutProdVersionAndRollback(t *testing.T) {
	f := newPromoteFixture(t, nil, nil, nil, 0)
	if err := os.Remove(filepath.Join(f.prodDir, "VERSION")); err != nil {
		t.Fatalf("remove initial prod VERSION: %v", err)
	}

	stdout, stderr, err := runScript(t, promoteScriptPath(t), f.env())
	if err != nil {
		t.Fatalf("first-time promote without prod VERSION failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(f.prevDir, "VERSION")); !os.IsNotExist(err) {
		t.Errorf("expected prev/VERSION absent for first-time promotion, stat err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(f.prodDir, "VERSION")); err != nil || string(got) != f.stagingVer {
		t.Errorf("prod/VERSION = %q (err=%v), want %q", string(got), err, f.stagingVer)
	}

	// Rolling back a first-time promotion should cleanly remove the promoted VERSION.
	rbOut, rbErr, err := runScript(t, rollbackScriptPath(t), f.env())
	if err != nil {
		t.Fatalf("rollback of first-time promotion failed: %v\nstdout:\n%s\nstderr:\n%s", err, rbOut, rbErr)
	}
	if _, err := os.Stat(filepath.Join(f.prodDir, "VERSION")); !os.IsNotExist(err) {
		t.Errorf("expected prod/VERSION removed when rolling back to snapshot without VERSION, stat err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(f.prodDir, "hatchery")); err != nil || !bytes.Equal(got, f.prodBin) {
		t.Errorf("rolled-back prod/hatchery mismatch (err=%v)", err)
	}
}

func TestPromoteAndRollbackHealthzAndSnapshotFailures(t *testing.T) {
	t.Run("promote fails when healthz returns 503", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unhealthy", http.StatusServiceUnavailable)
		}, 0)
		env := f.env()
		env["HATCHERY_HEALTHZ_TIMEOUT"] = "1"

		_, stderr, err := runScript(t, promoteScriptPath(t), env)
		if err == nil {
			t.Fatal("expected promote-prod.sh to fail when /healthz returns 503")
		}
		if !strings.Contains(stderr, "healthz check failed") {
			t.Errorf("stderr = %q, want healthz check failed", stderr)
		}
	})

	t.Run("promote fails when healthz returns non-ok status json", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "degraded"})
		}, 0)
		env := f.env()
		env["HATCHERY_HEALTHZ_TIMEOUT"] = "1"

		_, stderr, err := runScript(t, promoteScriptPath(t), env)
		if err == nil {
			t.Fatal("expected promote-prod.sh to fail when /healthz status != ok")
		}
		if !strings.Contains(stderr, "healthz check failed") {
			t.Errorf("stderr = %q, want healthz check failed", stderr)
		}
	})

	t.Run("promote fails when systemctl is-active fails", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 3)

		_, stderr, err := runScript(t, promoteScriptPath(t), f.env())
		if err == nil {
			t.Fatal("expected promote-prod.sh to fail when is-active returns 3")
		}
		if !strings.Contains(stderr, "hatchery.service is not active") {
			t.Errorf("stderr = %q, want hatchery.service is not active", stderr)
		}
	})

	t.Run("rollback fails when snapshot directory is missing", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		_, stderr, err := runScript(t, rollbackScriptPath(t), f.env())
		if err == nil {
			t.Fatal("expected rollback-prod.sh to fail when prevDir does not exist")
		}
		if !strings.Contains(stderr, "does not exist") {
			t.Errorf("stderr = %q, want snapshot does not exist", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
		if _, err := os.Stat(f.systemctlLog); !os.IsNotExist(err) {
			t.Errorf("expected zero systemctl calls when rollback snapshot is missing")
		}
	})

	t.Run("rollback fails when snapshot binary is missing", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		writeBinaryFile(t, filepath.Join(f.prevDir, "hatchery"), f.prodBin, 0o755)
		writeRepoFile(t, f.prevDir, "prompts/dev.tmpl", "prev\n")
		beforeProd := snapshotFiles(t, f.prodCanaryPaths())

		_, stderr, err := runScript(t, rollbackScriptPath(t), f.env())
		if err == nil {
			t.Fatal("expected rollback-prod.sh to fail when prev/hatchery-linear is missing")
		}
		if !strings.Contains(stderr, "hatchery-linear") {
			t.Errorf("stderr = %q, want mention of hatchery-linear", stderr)
		}
		assertFilesUnchanged(t, beforeProd)
	})

	t.Run("rollback fails when healthz fails", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "down", http.StatusBadGateway)
		}, 0)
		writeBinaryFile(t, filepath.Join(f.prevDir, "hatchery"), f.prodBin, 0o755)
		writeBinaryFile(t, filepath.Join(f.prevDir, "hatchery-linear"), f.prodLinear, 0o755)
		writeRepoFile(t, f.prevDir, "prompts/dev.tmpl", "prev\n")

		env := f.env()
		env["HATCHERY_HEALTHZ_TIMEOUT"] = "1"
		_, stderr, err := runScript(t, rollbackScriptPath(t), env)
		if err == nil {
			t.Fatal("expected rollback-prod.sh to fail when /healthz returns 502")
		}
		if !strings.Contains(stderr, "healthz check failed") {
			t.Errorf("stderr = %q, want healthz check failed", stderr)
		}
	})

	t.Run("rollback rejects unknown flag", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		if _, stderr, err := runScript(t, rollbackScriptPath(t), f.env(), "--bogus"); err == nil {
			t.Fatal("expected rollback-prod.sh to reject unknown flag")
		} else if !strings.Contains(stderr, "unknown argument") {
			t.Errorf("stderr = %q, want unknown argument", stderr)
		}
	})

	t.Run("lock contention blocks promote and rollback", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		writeBinaryFile(t, filepath.Join(f.prevDir, "hatchery"), f.prodBin, 0o755)
		writeBinaryFile(t, filepath.Join(f.prevDir, "hatchery-linear"), f.prodLinear, 0o755)
		writeRepoFile(t, f.prevDir, "prompts/dev.tmpl", "prev\n")

		holdDeployLock(t, f.tmp, f.lockFile)

		if _, stderr, err := runScript(t, promoteScriptPath(t), f.env()); err == nil {
			t.Fatal("expected promote-prod.sh to fail when lock is held")
		} else if !strings.Contains(stderr, "already in progress") {
			t.Errorf("promote stderr = %q, want already in progress", stderr)
		}
		if _, stderr, err := runScript(t, rollbackScriptPath(t), f.env()); err == nil {
			t.Fatal("expected rollback-prod.sh to fail when lock is held")
		} else if !strings.Contains(stderr, "already in progress") {
			t.Errorf("rollback stderr = %q, want already in progress", stderr)
		}
	})
}

func TestPromoteProdIgnoresHTTPProxy(t *testing.T) {
	f := newPromoteFixture(t, nil, nil, nil, 0)
	env := f.env()
	env["HTTP_PROXY"] = "http://127.0.0.1:1"
	env["HTTPS_PROXY"] = "http://127.0.0.1:1"
	env["http_proxy"] = "http://127.0.0.1:1"
	env["https_proxy"] = "http://127.0.0.1:1"

	stdout, stderr, err := runScript(t, promoteScriptPath(t), env)
	if err != nil {
		t.Fatalf("promote-prod.sh should ignore HTTP(S)_PROXY for loopback probes: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	got, err := os.ReadFile(filepath.Join(f.prodDir, "hatchery"))
	if err != nil || !bytes.Equal(got, f.stagingBin) {
		t.Errorf("prod hatchery mismatch after promote with proxy env set (err=%v)", err)
	}
}

func TestPromoteProdSyncTarFallbackPreservesRuntimeVenv(t *testing.T) {
	f := newPromoteFixture(t, nil, nil, nil, 0)
	noRsyncBin := filepath.Join(f.tmp, "bin-no-rsync")
	if err := os.MkdirAll(noRsyncBin, 0o755); err != nil {
		t.Fatalf("mkdir bin-no-rsync: %v", err)
	}
	for _, tool := range []string{
		"bash", "tar", "mkdir", "rmdir", "rm", "mv", "chmod", "install", "cmp",
		"date", "dirname", "basename", "env", "sleep", "flock", "head", "tr", "python3",
	} {
		p, err := exec.LookPath(tool)
		if err != nil {
			continue
		}
		if err := os.Symlink(p, filepath.Join(noRsyncBin, tool)); err != nil {
			t.Fatalf("symlink %s: %v", tool, err)
		}
	}

	env := f.env()
	env["PATH"] = noRsyncBin

	stdout, stderr, err := runScript(t, promoteScriptPath(t), env)
	if err != nil {
		t.Fatalf("tar-fallback promote failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(f.prodDir, "evals", ".venv", "keep.txt")); err != nil {
		t.Errorf("expected tar fallback promote to preserve prod/evals/.venv/keep.txt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.prodDir, "evals", "README.md")); err != nil {
		t.Errorf("expected prod/evals/README.md after tar fallback promote: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.prodDir, "evals", "old.txt")); !os.IsNotExist(err) {
		t.Errorf("expected stale prod/evals/old.txt deleted under tar fallback promote")
	}

	rbOut, rbErr, err := runScript(t, rollbackScriptPath(t), env)
	if err != nil {
		t.Fatalf("tar-fallback rollback failed: %v\nstdout:\n%s\nstderr:\n%s", err, rbOut, rbErr)
	}
	if _, err := os.Stat(filepath.Join(f.prodDir, "evals", ".venv", "keep.txt")); err != nil {
		t.Errorf("expected tar fallback rollback to preserve prod/evals/.venv/keep.txt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.prodDir, "evals", "old.txt")); err != nil {
		t.Errorf("expected prod/evals/old.txt restored under tar fallback rollback: %v", err)
	}
}

func TestPromoteProdPreservesRollbackSnapshotAfterFailedPromote(t *testing.T) {
	var failHealthz atomic.Bool
	failHealthz.Store(true)

	f := newPromoteFixture(t, nil, nil, func(w http.ResponseWriter, _ *http.Request) {
		if failHealthz.Load() {
			http.Error(w, "unhealthy", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}, 0)

	env := f.env()
	env["HATCHERY_HEALTHZ_TIMEOUT"] = "1"

	// Promote #1 swaps bad staging bytes, then fails /healthz.
	_, stderr, err := runScript(t, promoteScriptPath(t), env)
	if err == nil {
		t.Fatal("expected promote #1 to fail when /healthz returns 503")
	}
	if !strings.Contains(stderr, "rollback-prod.sh") {
		t.Errorf("expected rollback-prod.sh hint on post-swap failure:\n%s", stderr)
	}
	if _, err := os.Stat(filepath.Join(f.prevDir, ".promote-unverified")); err != nil {
		t.Errorf("expected .promote-unverified marker in prevDir after failed promote: %v", err)
	}

	// Update staging to v3 and allow healthz to pass on promote #2.
	v3Bin := []byte("#!/bin/sh\n# staging-v3\n")
	v3Ver := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb 2026-12-10T08:00:00Z\n"
	writeBinaryFile(t, filepath.Join(f.stagingDir, "hatchery"), v3Bin, 0o755)
	writeBinaryFile(t, filepath.Join(f.stagingDir, "VERSION"), []byte(v3Ver), 0o644)
	failHealthz.Store(false)

	stdout2, stderr2, err := runScript(t, promoteScriptPath(t), env)
	if err != nil {
		t.Fatalf("promote #2 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout2, stderr2)
	}
	if !strings.Contains(stderr2, "preserving existing rollback snapshot") {
		t.Errorf("expected warning that previous rollback snapshot was preserved:\n%s", stderr2)
	}
	// prevDir must STILL contain the original known-good Prod v1 bytes, NOT broken v2!
	gotPrevBin, err := os.ReadFile(filepath.Join(f.prevDir, "hatchery"))
	if err != nil || !bytes.Equal(gotPrevBin, f.prodBin) {
		t.Errorf("prevDir/hatchery was clobbered instead of preserving original good Prod v1 (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(f.prevDir, ".promote-unverified")); !os.IsNotExist(err) {
		t.Errorf("expected .promote-unverified marker cleared after verified promote #2")
	}

	// Re-promoting identical v3 must also preserve prevDir (Prod v1) rather than turning rollback into a no-op.
	stdout3, stderr3, err := runScript(t, promoteScriptPath(t), env)
	if err != nil {
		t.Fatalf("idempotent re-promote #3 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout3, stderr3)
	}
	gotPrevAfterRepeat, err := os.ReadFile(filepath.Join(f.prevDir, "hatchery"))
	if err != nil || !bytes.Equal(gotPrevAfterRepeat, f.prodBin) {
		t.Errorf("prevDir/hatchery was overwritten on identical re-promote (err=%v)", err)
	}
}

func TestPromoteProd_DrainModeArmsWaitsForPRGateSafePointAndReleases(t *testing.T) {
	// Simulate an active Hatchet run (SAC-350) that enters a PR-gate safe point on poll #2.
	f := newPromoteFixture(
		t,
		func(_ *promoteFixture, w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"rows":[{"metadata":{"id":"run-sac-350"},"displayName":"SAC-350","status":"RUNNING"}]}`))
		},
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","busy":false,"active_job_id":""}`))
		},
		nil,
		0,
	)

	var safePolls atomic.Int32
	cdSock := startUnixRunnerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/safe-point" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		n := safePolls.Add(1)
		if n == 1 {
			_, _ = w.Write([]byte(`{"status":"ok","safe":false,"reason":"Waiting for SAC-350 (apply-change)"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","safe":true,"kind":"pr_gate_quiescent","reason":"SAC-350 parked at pr-review"}`))
	}))

	var armedCalls, releaseCalls atomic.Int32
	drainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/drain":
			armedCalls.Add(1)
			_, _ = w.Write([]byte(`{"status":"ok","draining":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/internal/drain/release":
			releaseCalls.Add(1)
			_, _ = w.Write([]byte(`{"status":"ok","flushed":2}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer drainSrv.Close()

	env := f.env()
	env["HATCHERY_CD_SOCK"] = cdSock
	env["HATCHERY_LINEAR_DRAIN_URL"] = drainSrv.URL + "/internal/drain"

	stdout, stderr, err := runScript(t, promoteScriptPath(t), env, "--drain", "--poll-interval", "1")
	if err != nil {
		t.Fatalf("promote-prod.sh --drain failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if armedCalls.Load() != 1 || releaseCalls.Load() != 1 {
		t.Fatalf("drain arm/release calls = (%d, %d), want (1, 1)", armedCalls.Load(), releaseCalls.Load())
	}
	if !strings.Contains(stdout, "flushed 2 held trigger(s)") || !strings.Contains(stdout, "Promoted Production to") {
		t.Fatalf("unexpected stdout:\n%s", stdout)
	}
	gotProdVer, err := os.ReadFile(filepath.Join(f.prodDir, "VERSION"))
	if err != nil || string(gotProdVer) != f.stagingVer {
		t.Fatalf("prod VERSION = %q (err=%v), want %q", string(gotProdVer), err, f.stagingVer)
	}
}

func TestPromoteProdPacksSyncAndRollbackSnapshot(t *testing.T) {
	t.Run("syncs packs from staging to prod and snapshots previous prod packs", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		writeRepoFile(t, f.stagingDir, "packs/ios/pack.yaml", "name: ios\nversion: v2\n")
		writeRepoFile(t, f.stagingDir, "packs/ios/prompts/review.tmpl", "ios review v2\n")
		writeRepoFile(t, f.prodDir, "packs/ios/pack.yaml", "name: ios\nversion: v1\n")
		writeRepoFile(t, f.prodDir, "packs/obsolete.yaml", "old-pack\n")

		// Dry-run reports packs_sync without mutating prod.
		dryOut, dryErr, err := runScript(t, promoteScriptPath(t), f.env(), "--dry-run")
		if err != nil {
			t.Fatalf("--dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, dryOut, dryErr)
		}
		if !strings.Contains(dryOut, "packs_sync:") || !strings.Contains(dryOut, filepath.Join(f.prodDir, "packs/")) {
			t.Errorf("--dry-run stdout missing packs_sync plan:\n%s", dryOut)
		}

		// Real promotion syncs packs/ atomically and snapshots previous prod packs/ into prevDir.
		stdout, stderr, err := runScript(t, promoteScriptPath(t), f.env())
		if err != nil {
			t.Fatalf("promote-prod.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if got, err := os.ReadFile(filepath.Join(f.prodDir, "packs", "ios", "pack.yaml")); err != nil || string(got) != "name: ios\nversion: v2\n" {
			t.Errorf("prod/packs/ios/pack.yaml = %q (err=%v)", string(got), err)
		}
		if got, err := os.ReadFile(filepath.Join(f.prodDir, "packs", "ios", "prompts", "review.tmpl")); err != nil || string(got) != "ios review v2\n" {
			t.Errorf("prod/packs/ios/prompts/review.tmpl = %q (err=%v)", string(got), err)
		}
		if _, err := os.Stat(filepath.Join(f.prodDir, "packs", "obsolete.yaml")); !os.IsNotExist(err) {
			t.Errorf("expected stale prod/packs/obsolete.yaml deleted after promote, stat err=%v", err)
		}
		if got, err := os.ReadFile(filepath.Join(f.prevDir, "packs", "ios", "pack.yaml")); err != nil || string(got) != "name: ios\nversion: v1\n" {
			t.Errorf("prev/packs/ios/pack.yaml = %q (err=%v), want v1 snapshot", string(got), err)
		}
		if got, err := os.ReadFile(filepath.Join(f.prevDir, "packs", "obsolete.yaml")); err != nil || string(got) != "old-pack\n" {
			t.Errorf("prev/packs/obsolete.yaml = %q (err=%v), want v1 snapshot", string(got), err)
		}

		// Rollback --dry-run reports packs_sync and real rollback restores v1 packs and removes v2-only files.
		rbDryOut, rbDryErr, err := runScript(t, rollbackScriptPath(t), f.env(), "--dry-run")
		if err != nil {
			t.Fatalf("rollback-prod.sh --dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, rbDryOut, rbDryErr)
		}
		if !strings.Contains(rbDryOut, "packs_sync:") || !strings.Contains(rbDryOut, filepath.Join(f.prodDir, "packs/")) {
			t.Errorf("rollback --dry-run stdout missing packs_sync plan:\n%s", rbDryOut)
		}

		rbOut, rbErr, err := runScript(t, rollbackScriptPath(t), f.env())
		if err != nil {
			t.Fatalf("rollback-prod.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, rbOut, rbErr)
		}
		if got, err := os.ReadFile(filepath.Join(f.prodDir, "packs", "ios", "pack.yaml")); err != nil || string(got) != "name: ios\nversion: v1\n" {
			t.Errorf("rolled-back prod/packs/ios/pack.yaml = %q (err=%v), want v1", string(got), err)
		}
		if got, err := os.ReadFile(filepath.Join(f.prodDir, "packs", "obsolete.yaml")); err != nil || string(got) != "old-pack\n" {
			t.Errorf("rolled-back prod/packs/obsolete.yaml = %q (err=%v), want old-pack", string(got), err)
		}
		if _, err := os.Stat(filepath.Join(f.prodDir, "packs", "ios", "prompts", "review.tmpl")); !os.IsNotExist(err) {
			t.Errorf("expected v2-only prod/packs/ios/prompts/review.tmpl removed after rollback, stat err=%v", err)
		}
	})

	t.Run("rollback removes stale prod packs when pre-packs snapshot lacks packs directory", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		writeRepoFile(t, f.stagingDir, "packs/ios/pack.yaml", "name: ios\nversion: v2\n")

		// Promote packs into pre-packs prod (prevDir snapshot will have no packs/).
		if stdout, stderr, err := runScript(t, promoteScriptPath(t), f.env()); err != nil {
			t.Fatalf("promote-prod.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if _, err := os.Stat(filepath.Join(f.prodDir, "packs", "ios", "pack.yaml")); err != nil {
			t.Fatalf("expected prod/packs synced after promote: %v", err)
		}

		rbDryOut, rbDryErr, err := runScript(t, rollbackScriptPath(t), f.env(), "--dry-run")
		if err != nil {
			t.Fatalf("rollback-prod.sh --dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, rbDryOut, rbDryErr)
		}
		if !strings.Contains(rbDryOut, "remove "+filepath.Join(f.prodDir, "packs")) {
			t.Errorf("rollback --dry-run stdout missing stale packs removal plan:\n%s", rbDryOut)
		}

		if rbOut, rbErr, err := runScript(t, rollbackScriptPath(t), f.env()); err != nil {
			t.Fatalf("rollback-prod.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, rbOut, rbErr)
		}
		if _, err := os.Stat(filepath.Join(f.prodDir, "packs")); !os.IsNotExist(err) {
			t.Errorf("expected stale prod/packs removed when rolling back to pre-packs snapshot, stat err=%v", err)
		}
	})

	t.Run("succeeds cleanly when staging has no packs directory", func(t *testing.T) {
		f := newPromoteFixture(t, nil, nil, nil, 0)
		stdout, stderr, err := runScript(t, promoteScriptPath(t), f.env())
		if err != nil {
			t.Fatalf("promote-prod.sh without packs failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if _, err := os.Stat(filepath.Join(f.prodDir, "packs")); !os.IsNotExist(err) {
			t.Errorf("expected prod/packs absent when staging has no packs/, stat err=%v", err)
		}
	})

	t.Run("hatchery.service exports HATCHERY_PACKS_DIR", func(t *testing.T) {
		unitBytes, err := os.ReadFile("hatchery.service")
		if err != nil {
			t.Fatalf("read hatchery.service: %v", err)
		}
		if !strings.Contains(string(unitBytes), "Environment=HATCHERY_PACKS_DIR=/opt/hatchery/packs") {
			t.Errorf("hatchery.service missing Environment=HATCHERY_PACKS_DIR=/opt/hatchery/packs")
		}
	})
}
