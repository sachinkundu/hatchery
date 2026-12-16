package deploy_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const testStagingTenantID = "22222222-3333-4444-5555-666666666666"

func rollbackStagingScriptPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("rollback-staging.sh")
	if err != nil {
		t.Fatalf("resolve rollback-staging.sh: %v", err)
	}
	return path
}

func verifyStagingE2EScriptPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("verify-staging-e2e.sh")
	if err != nil {
		t.Fatalf("resolve verify-staging-e2e.sh: %v", err)
	}
	return path
}

func TestRollbackStagingHelpAndDryRun(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		t.Run("help "+flag, func(t *testing.T) {
			stdout, stderr, err := runScript(t, rollbackStagingScriptPath(t), nil, flag)
			if err != nil {
				t.Fatalf("rollback-staging.sh %s failed: %v\nstderr: %s", flag, err, stderr)
			}
			for _, want := range []string{"Usage:", "--dry-run", "HATCHERY_STAGING_DIR", "HATCHERY_STAGING_PREV_DIR"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("help output missing %q:\n%s", want, stdout)
				}
			}
		})
	}

	t.Run("dry-run validates snapshot without mutating", func(t *testing.T) {
		tmp := t.TempDir()
		stagingDir := filepath.Join(tmp, "opt-hatchery-staging")
		prevDir := filepath.Join(tmp, "opt-hatchery-staging-prev")
		lockFile := filepath.Join(tmp, "locks", "deploy.lock")
		systemctlLog := filepath.Join(tmp, "systemctl.log")
		systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

		badSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		goodSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

		writeBinaryFile(t, filepath.Join(stagingDir, "hatchery"), []byte("bad-bin\n"), 0o755)
		writeBinaryFile(t, filepath.Join(stagingDir, "VERSION"), []byte(badSHA+" 2026-12-10T09:00:00Z\n"), 0o644)
		writeBinaryFile(t, filepath.Join(prevDir, "hatchery"), []byte("good-bin\n"), 0o755)
		writeBinaryFile(t, filepath.Join(prevDir, "hatchery-linear"), []byte("good-linear\n"), 0o755)
		writeBinaryFile(t, filepath.Join(prevDir, "VERSION"), []byte(goodSHA+" 2026-12-10T08:00:00Z\n"), 0o644)
		writeRepoFile(t, prevDir, "prompts/hello.tmpl", "good prompt\n")

		before := snapshotFiles(t, []string{
			filepath.Join(stagingDir, "hatchery"),
			filepath.Join(stagingDir, "VERSION"),
		})

		stdout, stderr, err := runScript(t, rollbackStagingScriptPath(t), map[string]string{
			"HATCHERY_STAGING_DIR":      stagingDir,
			"HATCHERY_STAGING_PREV_DIR": prevDir,
			"HATCHERY_SYSTEMCTL":        systemctlStub,
			"HATCHERY_LOCK_FILE":        lockFile,
			"HATCHERY_SETTLE_SECONDS":   "0",
		}, "--dry-run")
		if err != nil {
			t.Fatalf("--dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		for _, want := range []string{
			"[dry-run]",
			prevDir,
			stagingDir,
			goodSHA,
			badSHA,
			".rolled-back-sha",
			"hatchery-staging.service",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("--dry-run stdout missing %q:\n%s", want, stdout)
			}
		}

		assertFilesUnchanged(t, before)
		if _, err := os.Stat(filepath.Join(stagingDir, ".rolled-back-sha")); !os.IsNotExist(err) {
			t.Errorf("expected .rolled-back-sha not to be created during --dry-run")
		}
		if _, err := os.Stat(lockFile); !os.IsNotExist(err) {
			t.Errorf("expected lock file not to be created during --dry-run")
		}
		if _, err := os.Stat(systemctlLog); !os.IsNotExist(err) {
			t.Errorf("expected zero systemctl calls during --dry-run")
		}
	})
}

func TestRollbackStagingAtomicRestoreAndRolledBackPin(t *testing.T) {
	tmp := t.TempDir()
	prodDir := filepath.Join(tmp, "opt-hatchery")
	stagingDir := filepath.Join(tmp, "opt-hatchery-staging")
	prevDir := filepath.Join(tmp, "opt-hatchery-staging-prev")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	goodSHA := "1111111111111111111111111111111111111111"
	badSHA := "2222222222222222222222222222222222222222"
	goodBin := []byte("#!/bin/sh\n# good-hatchery\x00\x01\xfe\xff\n")
	goodLinear := []byte("#!/bin/sh\n# good-linear\x00\x02\xfd\xfe\n")
	goodVer := goodSHA + " 2026-12-10T07:00:00Z\n"

	// Populate Prod canary files that must remain 100% untouched.
	prodCanaries := []string{
		filepath.Join(prodDir, "hatchery"),
		filepath.Join(prodDir, "hatchery-linear"),
		filepath.Join(prodDir, "VERSION"),
		filepath.Join(prodDir, "prompts", "prod.tmpl"),
	}
	for _, p := range prodCanaries {
		writeRepoFile(t, prodDir, strings.TrimPrefix(p, prodDir+string(os.PathSeparator)), "prod-"+filepath.Base(p)+"\n")
	}
	beforeProd := snapshotFiles(t, prodCanaries)

	// Populate broken Staging artifacts + stale files + runtime evals cache.
	writeBinaryFile(t, filepath.Join(stagingDir, "hatchery"), []byte("broken-hatchery\n"), 0o755)
	writeBinaryFile(t, filepath.Join(stagingDir, "hatchery-linear"), []byte("broken-linear\n"), 0o755)
	writeBinaryFile(t, filepath.Join(stagingDir, "VERSION"), []byte(badSHA+" 2026-12-10T08:00:00Z\n"), 0o644)
	writeRepoFile(t, stagingDir, "prompts/hello.tmpl", "broken prompt\n")
	writeRepoFile(t, stagingDir, "prompts/stale.tmpl", "stale\n")
	writeRepoFile(t, stagingDir, "evals/broken.txt", "broken\n")
	writeRepoFile(t, stagingDir, "evals/.venv/keep.txt", "runtime-venv\n")

	// Populate known-good snapshot in prevDir with .deploy-unverified marker.
	writeBinaryFile(t, filepath.Join(prevDir, "hatchery"), goodBin, 0o755)
	writeBinaryFile(t, filepath.Join(prevDir, "hatchery-linear"), goodLinear, 0o755)
	writeBinaryFile(t, filepath.Join(prevDir, "VERSION"), []byte(goodVer), 0o644)
	writeRepoFile(t, prevDir, "prompts/hello.tmpl", "good prompt\n")
	writeRepoFile(t, prevDir, "evals/README.md", "good evals\n")
	writeRepoFile(t, prevDir, ".deploy-unverified", "")

	stdout, stderr, err := runScript(t, rollbackStagingScriptPath(t), map[string]string{
		"HATCHERY_STAGING_DIR":      stagingDir,
		"HATCHERY_STAGING_PREV_DIR": prevDir,
		"HATCHERY_SYSTEMCTL":        systemctlStub,
		"HATCHERY_LOCK_FILE":        lockFile,
		"HATCHERY_SETTLE_SECONDS":   "0",
	})
	if err != nil {
		t.Fatalf("rollback-staging.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	// Verify exact byte-for-byte restoration and file permissions.
	for _, check := range []struct {
		name string
		want []byte
		mode os.FileMode
	}{
		{name: "hatchery", want: goodBin, mode: 0o755},
		{name: "hatchery-linear", want: goodLinear, mode: 0o755},
		{name: "VERSION", want: []byte(goodVer), mode: 0o644},
		{name: ".rolled-back-sha", want: []byte(badSHA + "\n"), mode: 0o644},
	} {
		p := filepath.Join(stagingDir, check.name)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if gotMode := info.Mode().Perm(); gotMode != check.mode {
			t.Errorf("%s mode = %04o, want %04o", check.name, gotMode, check.mode)
		}
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if !bytes.Equal(got, check.want) {
			t.Errorf("%s content = %q, want %q", check.name, got, check.want)
		}
	}

	// Verify prompts/ and evals/ sync + runtime cache preservation.
	gotPrompt, err := os.ReadFile(filepath.Join(stagingDir, "prompts", "hello.tmpl"))
	if err != nil || string(gotPrompt) != "good prompt\n" {
		t.Errorf("prompts/hello.tmpl = %q (err=%v), want %q", string(gotPrompt), err, "good prompt\n")
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "prompts", "stale.tmpl")); !os.IsNotExist(err) {
		t.Errorf("expected prompts/stale.tmpl to be removed, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "evals", "README.md")); err != nil {
		t.Errorf("evals/README.md missing after rollback: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "evals", "broken.txt")); !os.IsNotExist(err) {
		t.Errorf("expected evals/broken.txt to be removed, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "evals", ".venv", "keep.txt")); err != nil {
		t.Errorf("expected evals/.venv/keep.txt to be preserved: %v", err)
	}

	// Verify .deploy-unverified was cleared and zero .next leftovers remain.
	if _, err := os.Stat(filepath.Join(prevDir, ".deploy-unverified")); !os.IsNotExist(err) {
		t.Errorf("expected .deploy-unverified to be cleared after rollback, stat err=%v", err)
	}
	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		t.Fatalf("readdir stagingDir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".next") {
			t.Errorf("unexpected leftover .next artifact: %s", entry.Name())
		}
	}

	// Verify systemctl touched ONLY hatchery-staging.service.
	sysBytes, err := os.ReadFile(systemctlLog)
	if err != nil {
		t.Fatalf("read systemctl log: %v", err)
	}
	wantCalls := "restart hatchery-staging.service\nis-active --quiet hatchery-staging.service"
	if got := strings.TrimSpace(string(sysBytes)); got != wantCalls {
		t.Errorf("systemctl calls = %q, want %q", got, wantCalls)
	}

	// Verify stdout reports restored version and rolled-back pin.
	if !strings.Contains(stdout, goodSHA) || !strings.Contains(stdout, badSHA) {
		t.Errorf("stdout missing restored/pinned SHAs:\n%s", stdout)
	}

	// Verify Production canary directory is 100% untouched.
	assertFilesUnchanged(t, beforeProd)
}

func TestRollbackStagingEdgeCasesAndTarFallback(t *testing.T) {
	t.Run("same SHA does not pin and absent prev VERSION removes staging VERSION", func(t *testing.T) {
		tmp := t.TempDir()
		stagingDir := filepath.Join(tmp, "staging")
		prevDir := filepath.Join(tmp, "staging-prev")
		systemctlStub := writeSystemctlStub(t, tmp, filepath.Join(tmp, "sys.log"), 0)

		sameSHA := "3333333333333333333333333333333333333333"
		writeBinaryFile(t, filepath.Join(stagingDir, "hatchery"), []byte("cur\n"), 0o755)
		writeBinaryFile(t, filepath.Join(stagingDir, "VERSION"), []byte(sameSHA+" 2026-12-10T09:00:00Z\n"), 0o644)
		writeBinaryFile(t, filepath.Join(prevDir, "hatchery"), []byte("prev\n"), 0o755)
		writeBinaryFile(t, filepath.Join(prevDir, "hatchery-linear"), []byte("prev-linear\n"), 0o755)
		writeBinaryFile(t, filepath.Join(prevDir, "VERSION"), []byte(sameSHA+" 2026-12-10T08:00:00Z\n"), 0o644)
		writeRepoFile(t, prevDir, "prompts/hello.tmpl", "prev prompt\n")

		env := map[string]string{
			"HATCHERY_STAGING_DIR":      stagingDir,
			"HATCHERY_STAGING_PREV_DIR": prevDir,
			"HATCHERY_SYSTEMCTL":        systemctlStub,
			"HATCHERY_LOCK_FILE":        filepath.Join(tmp, "deploy.lock"),
			"HATCHERY_SETTLE_SECONDS":   "0",
		}
		if stdout, stderr, err := runScript(t, rollbackStagingScriptPath(t), env); err != nil {
			t.Fatalf("same-SHA rollback failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if _, err := os.Stat(filepath.Join(stagingDir, ".rolled-back-sha")); !os.IsNotExist(err) {
			t.Errorf("expected no .rolled-back-sha when bad SHA == restored SHA")
		}

		// Now remove prev VERSION and roll back again: staging VERSION should be removed and bad SHA pinned.
		_ = os.Remove(filepath.Join(prevDir, "VERSION"))
		if stdout, stderr, err := runScript(t, rollbackStagingScriptPath(t), env); err != nil {
			t.Fatalf("absent-VERSION rollback failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if _, err := os.Stat(filepath.Join(stagingDir, "VERSION")); !os.IsNotExist(err) {
			t.Errorf("expected staging VERSION to be removed when absent in prev snapshot")
		}
		gotPin, err := os.ReadFile(filepath.Join(stagingDir, ".rolled-back-sha"))
		if err != nil || string(gotPin) != sameSHA+"\n" {
			t.Errorf(".rolled-back-sha = %q (err=%v), want %q", string(gotPin), err, sameSHA+"\n")
		}
	})

	t.Run("tar fallback preserves evals runtime venv", func(t *testing.T) {
		tmp := t.TempDir()
		stagingDir := filepath.Join(tmp, "staging")
		prevDir := filepath.Join(tmp, "staging-prev")
		noRsyncBin := filepath.Join(tmp, "bin-no-rsync")
		if err := os.MkdirAll(noRsyncBin, 0o755); err != nil {
			t.Fatalf("mkdir bin-no-rsync: %v", err)
		}
		for _, tool := range []string{
			"bash", "tar", "mkdir", "rmdir", "rm", "mv", "chmod", "cat",
			"dirname", "basename", "env", "sleep", "flock", "install",
		} {
			p, err := exec.LookPath(tool)
			if err != nil {
				continue
			}
			_ = os.Symlink(p, filepath.Join(noRsyncBin, tool))
		}

		writeRepoFile(t, stagingDir, "evals/.venv/keep.txt", "keep-me\n")
		writeRepoFile(t, stagingDir, "evals/stale.txt", "stale\n")
		writeBinaryFile(t, filepath.Join(prevDir, "hatchery"), []byte("good\n"), 0o755)
		writeBinaryFile(t, filepath.Join(prevDir, "hatchery-linear"), []byte("good-linear\n"), 0o755)
		writeRepoFile(t, prevDir, "prompts/hello.tmpl", "good prompt\n")
		writeRepoFile(t, prevDir, "evals/README.md", "good evals\n")

		systemctlStub := writeSystemctlStub(t, tmp, filepath.Join(tmp, "sys.log"), 0)
		stdout, stderr, err := runScript(t, rollbackStagingScriptPath(t), map[string]string{
			"PATH":                      noRsyncBin,
			"HATCHERY_STAGING_DIR":      stagingDir,
			"HATCHERY_STAGING_PREV_DIR": prevDir,
			"HATCHERY_SYSTEMCTL":        systemctlStub,
			"HATCHERY_LOCK_FILE":        filepath.Join(tmp, "deploy.lock"),
			"HATCHERY_SETTLE_SECONDS":   "0",
		})
		if err != nil {
			t.Fatalf("tar fallback rollback failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if _, err := os.Stat(filepath.Join(stagingDir, "evals", ".venv", "keep.txt")); err != nil {
			t.Errorf("expected evals/.venv/keep.txt preserved under tar fallback: %v", err)
		}
		if _, err := os.Stat(filepath.Join(stagingDir, "evals", "stale.txt")); !os.IsNotExist(err) {
			t.Errorf("expected evals/stale.txt removed under tar fallback")
		}
	})
}

func TestRollbackStagingFailClosedAndSafety(t *testing.T) {
	tmp := t.TempDir()
	stagingDir := filepath.Join(tmp, "staging")
	prevDir := filepath.Join(tmp, "staging-prev")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlStub := writeSystemctlStub(t, tmp, filepath.Join(tmp, "sys.log"), 0)

	writeBinaryFile(t, filepath.Join(prevDir, "hatchery"), []byte("good\n"), 0o755)
	writeBinaryFile(t, filepath.Join(prevDir, "hatchery-linear"), []byte("good-linear\n"), 0o755)
	writeRepoFile(t, prevDir, "prompts/hello.tmpl", "good\n")

	baseEnv := func(stg, prev string) map[string]string {
		return map[string]string{
			"HATCHERY_STAGING_DIR":      stg,
			"HATCHERY_STAGING_PREV_DIR": prev,
			"HATCHERY_SYSTEMCTL":        systemctlStub,
			"HATCHERY_LOCK_FILE":        lockFile,
			"HATCHERY_SETTLE_SECONDS":   "0",
		}
	}

	invalidSettle := baseEnv(stagingDir, prevDir)
	invalidSettle["HATCHERY_SETTLE_SECONDS"] = "bad"

	incompletePrev := filepath.Join(tmp, "incomplete-prev")
	writeBinaryFile(t, filepath.Join(incompletePrev, "hatchery"), []byte("only-one\n"), 0o755)

	cases := []struct {
		name    string
		env     map[string]string
		args    []string
		errHint string
	}{
		{
			name:    "unknown flag",
			env:     baseEnv(stagingDir, prevDir),
			args:    []string{"--bogus"},
			errHint: "unknown argument",
		},
		{
			name:    "staging dir targets hardcoded prod dir",
			env:     baseEnv("/opt/hatchery", prevDir),
			errHint: "unsafe HATCHERY_STAGING_DIR",
		},
		{
			name:    "staging prev dir targets hardcoded prod dir",
			env:     baseEnv(stagingDir, "/opt/hatchery/prev"),
			errHint: "unsafe HATCHERY_STAGING_PREV_DIR",
		},
		{
			name:    "overlapping staging and prev dirs",
			env:     baseEnv(stagingDir, filepath.Join(stagingDir, "prev")),
			errHint: "must not overlap",
		},
		{
			name:    "relative traversal in staging dir",
			env:     baseEnv(filepath.Join(tmp, "x")+"/../staging", prevDir),
			errHint: "relative traversal",
		},
		{
			name:    "invalid settle seconds",
			env:     invalidSettle,
			errHint: "HATCHERY_SETTLE_SECONDS",
		},
		{
			name:    "missing prev snapshot directory",
			env:     baseEnv(stagingDir, filepath.Join(tmp, "does-not-exist")),
			errHint: "does not exist",
		},
		{
			name:    "incomplete prev snapshot missing binary",
			env:     baseEnv(stagingDir, incompletePrev),
			errHint: "missing or empty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := runScript(t, rollbackStagingScriptPath(t), tc.env, tc.args...)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(stderr, tc.errHint) {
				t.Errorf("stderr = %q, want substring %q", stderr, tc.errHint)
			}
		})
	}

	t.Run("is-active failure preserves deploy-unverified marker", func(t *testing.T) {
		failSys := writeSystemctlStub(t, tmp, filepath.Join(tmp, "sys-fail.log"), 3)
		writeRepoFile(t, prevDir, ".deploy-unverified", "")
		env := baseEnv(stagingDir, prevDir)
		env["HATCHERY_SYSTEMCTL"] = failSys
		_, stderr, err := runScript(t, rollbackStagingScriptPath(t), env)
		if err == nil {
			t.Fatal("expected failure when is-active fails")
		}
		if !strings.Contains(stderr, "hatchery-staging.service") {
			t.Errorf("stderr = %q, want service name", stderr)
		}
		if _, statErr := os.Stat(filepath.Join(prevDir, ".deploy-unverified")); statErr != nil {
			t.Errorf("expected .deploy-unverified to remain when rollback restart fails: %v", statErr)
		}
	})

	t.Run("lock contention blocks rollback", func(t *testing.T) {
		contLock := filepath.Join(tmp, "contended.lock")
		holdDeployLock(t, tmp, contLock)
		env := baseEnv(stagingDir, prevDir)
		env["HATCHERY_LOCK_FILE"] = contLock
		_, stderr, err := runScript(t, rollbackStagingScriptPath(t), env)
		if err == nil {
			t.Fatal("expected failure under lock contention")
		}
		if !strings.Contains(stderr, "already in progress") {
			t.Errorf("stderr = %q, want lock contention message", stderr)
		}
	})
}

type verifyE2EFixture struct {
	tmp          string
	stagingDir   string
	tokenFile    string
	tokenValue   string
	projectsFile string
}

func newVerifyE2EFixture(t *testing.T) *verifyE2EFixture {
	t.Helper()
	tmp := t.TempDir()
	f := &verifyE2EFixture{
		tmp:          tmp,
		stagingDir:   filepath.Join(tmp, "opt-hatchery-staging"),
		tokenFile:    filepath.Join(tmp, "hatchet-staging-token"),
		tokenValue:   makeTestJWT(t, testStagingTenantID),
		projectsFile: filepath.Join(tmp, "projects-staging.json"),
	}

	writeBinaryFile(t, f.tokenFile, []byte(f.tokenValue+"\n"), 0o600)
	writeBinaryFile(t, filepath.Join(f.stagingDir, "VERSION"), []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 2026-12-10T10:00:00Z\n"), 0o644)

	projectsJSON := map[string]any{
		"hosts": map[string]any{
			"local-forgejo": map[string]any{
				"provider": "forgejo",
				"url":      "https://forgejo.local:8460",
				"vm_url":   "http://10.200.0.1:8098",
				"auth": map[string]any{
					"type":         "bot_token",
					"credential":   "forgejo-token",
					"bot_username": "hatchery-bot",
				},
				"git_author": map[string]any{
					"name":  "Hatchery",
					"email": "hatchery-bot@local",
				},
			},
		},
		"projects": map[string]any{
			"hatchery-test": map[string]any{
				"host":           "local-forgejo",
				"repo":           "sachin/hatchery-test",
				"env":            "staging",
				"base_branch":    "main",
				"code_runner":    "firecracker",
				"ci_mode":        "forge",
				"verify_command": "go test ./...",
				"models": map[string]string{
					"implementer": "gemini-4-neon-high",
				},
			},
		},
	}
	raw, err := json.MarshalIndent(projectsJSON, "", "  ")
	if err != nil {
		t.Fatalf("marshal projects-staging.json: %v", err)
	}
	writeBinaryFile(t, f.projectsFile, raw, 0o600)
	return f
}

func (f *verifyE2EFixture) env(apiURL string) map[string]string {
	return map[string]string{
		"HATCHERY_STAGING_TOKEN_FILE":    f.tokenFile,
		"HATCHERY_STAGING_PROJECTS_FILE": f.projectsFile,
		"HATCHERY_STAGING_DIR":           f.stagingDir,
		"HATCHERY_HATCHET_API_URL":       apiURL,
		"HATCHERY_HATCHET_DASHBOARD_URL": "https://hatchet.local:8450",
	}
}

func TestVerifyStagingE2EHelpAndDryRun(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		t.Run("help "+flag, func(t *testing.T) {
			stdout, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), nil, flag)
			if err != nil {
				t.Fatalf("verify-staging-e2e.sh %s failed: %v\nstderr: %s", flag, err, stderr)
			}
			for _, want := range []string{"Usage:", "--project", "--title", "--timeout", "--poll-interval", "--dry-run"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("help output missing %q:\n%s", want, stdout)
				}
			}
		})
	}

	t.Run("dry-run prints resolved payload without secrets or HTTP calls", func(t *testing.T) {
		f := newVerifyE2EFixture(t)
		var apiHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			apiHits.Add(1)
			http.Error(w, "should not be called in dry-run", http.StatusInternalServerError)
		}))
		defer srv.Close()

		stdout, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), f.env(srv.URL),
			"--dry-run", "--project", "HATCHERY-TEST", "--title", "Custom canary check")
		if err != nil {
			t.Fatalf("--dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if apiHits.Load() != 0 {
			t.Errorf("expected 0 HTTP calls in --dry-run, got %d", apiHits.Load())
		}
		for _, want := range []string{
			testStagingTenantID,
			"hatchery-test",
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			`"workflowName": "dev-flow"`,
			`"wait_for_human": false`,
			`"skip_linear": true`,
			`"title": "Custom canary check"`,
			`"repo": "sachin/hatchery-test"`,
			`"git_remote": "https://forgejo.local:8460/sachin/hatchery-test.git"`,
			`"vm_git_remote": "http://10.200.0.1:8098/sachin/hatchery-test.git"`,
			`"bot_username": "hatchery-bot"`,
			`"git_author_name": "Hatchery"`,
			`"git_author_email": "hatchery-bot@local"`,
			`"verify_command": "go test ./..."`,
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("--dry-run stdout missing %q:\n%s", want, stdout)
			}
		}
		if strings.Contains(stdout, f.tokenValue) || strings.Contains(stderr, f.tokenValue) {
			t.Errorf("token value leaked into output")
		}
	})
}

func TestVerifyStagingE2ECompletedAndPollFallback(t *testing.T) {
	type pollMode string
	const (
		pollModePrimaryGlobalV1  pollMode = "primary-global-v1"
		pollMode403ToStatusStr   pollMode = "403-to-status-string"
		pollModeFallbackToTenant pollMode = "403-404-to-tenant"
	)

	runCase := func(t *testing.T, mode pollMode) {
		t.Helper()
		f := newVerifyE2EFixture(t)
		const runID = "run-e2e-canary-123"

		var mu sync.Mutex
		var gotTrigger map[string]any
		var pollPaths []string
		var successPollCount int

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer "+f.tokenValue {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			triggerPath := "/api/v1/stable/tenants/" + testStagingTenantID + "/workflow-runs/trigger"
			globalPollPath := "/api/v1/stable/workflow-runs/" + runID
			statusPollPath := "/api/v1/stable/workflow-runs/" + runID + "/status"
			tenantPollPath := "/api/v1/stable/tenants/" + testStagingTenantID + "/workflow-runs/" + runID

			if r.Method == http.MethodPost && r.URL.Path == triggerPath {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, "bad json", http.StatusBadRequest)
					return
				}
				mu.Lock()
				gotTrigger = body
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"run": map[string]any{
						"metadata": map[string]any{"id": runID},
						"status":   "QUEUED",
					},
				})
				return
			}

			if r.Method != http.MethodGet {
				http.NotFound(w, r)
				return
			}

			mu.Lock()
			pollPaths = append(pollPaths, r.URL.Path)
			mu.Unlock()

			switch mode {
			case pollModePrimaryGlobalV1:
				if r.URL.Path != globalPollPath {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte("null"))
					return
				}
				mu.Lock()
				successPollCount++
				n := successPollCount
				mu.Unlock()
				status := "RUNNING"
				if n >= 2 {
					status = "COMPLETED"
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"run": map[string]any{
						"metadata": map[string]any{"id": runID},
						"status":   status,
					},
					"tasks": []map[string]any{
						{"displayName": "propose-and-review", "status": "COMPLETED"},
						{"displayName": "conclude", "status": status},
					},
				})
			case pollMode403ToStatusStr:
				if r.URL.Path == globalPollPath {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte("null"))
					return
				}
				if r.URL.Path == statusPollPath {
					mu.Lock()
					successPollCount++
					n := successPollCount
					mu.Unlock()
					status := "RUNNING"
					if n >= 2 {
						status = "COMPLETED"
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(status)
					return
				}
				http.NotFound(w, r)
			case pollModeFallbackToTenant:
				switch r.URL.Path {
				case globalPollPath:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte("null"))
				case statusPollPath:
					http.NotFound(w, r)
				case tenantPollPath:
					mu.Lock()
					successPollCount++
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"run": map[string]any{
							"metadata": map[string]any{"id": runID},
							"status":   "COMPLETED",
						},
						"tasks": []map[string]any{
							{"displayName": "conclude", "status": "COMPLETED"},
						},
					})
				default:
					http.NotFound(w, r)
				}
			}
		}))
		defer srv.Close()

		env := f.env(srv.URL)
		// Ensure broken HTTP_PROXY is bypassed via ProxyHandler({}).
		env["HTTP_PROXY"] = "http://127.0.0.1:1"
		env["HTTPS_PROXY"] = "http://127.0.0.1:1"

		stdout, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), env,
			"--project", "hatchery-test", "--timeout", "10", "--poll-interval", "1")
		if err != nil {
			t.Fatalf("verify-staging-e2e.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}

		mu.Lock()
		wfName, _ := gotTrigger["workflowName"].(string)
		inputObj, _ := gotTrigger["input"].(map[string]any)
		gotPollPaths := append([]string(nil), pollPaths...)
		mu.Unlock()
		if wfName != "dev-flow" {
			t.Errorf("workflowName = %q, want %q", wfName, "dev-flow")
		}
		if waitForHuman, ok := inputObj["wait_for_human"].(bool); !ok || waitForHuman {
			t.Errorf("input.wait_for_human = %v (ok=%v), want false", waitForHuman, ok)
		}
		if skipLinear, ok := inputObj["skip_linear"].(bool); !ok || !skipLinear {
			t.Errorf("input.skip_linear = %v (ok=%v), want true", skipLinear, ok)
		}
		issueID, _ := inputObj["issue_id"].(string)
		if !strings.HasPrefix(issueID, "STG-E2E-") {
			t.Errorf("input.issue_id = %q, want STG-E2E- prefix", issueID)
		}
		globalPollPath := "/api/v1/stable/workflow-runs/" + runID
		statusPollPath := "/api/v1/stable/workflow-runs/" + runID + "/status"
		tenantPollPath := "/api/v1/stable/tenants/" + testStagingTenantID + "/workflow-runs/" + runID
		switch mode {
		case pollModePrimaryGlobalV1:
			want := []string{globalPollPath, globalPollPath}
			if strings.Join(gotPollPaths, ",") != strings.Join(want, ",") {
				t.Errorf("poll paths = %v, want %v", gotPollPaths, want)
			}
		case pollMode403ToStatusStr:
			want := []string{globalPollPath, statusPollPath, statusPollPath}
			if strings.Join(gotPollPaths, ",") != strings.Join(want, ",") {
				t.Errorf("poll paths = %v, want %v", gotPollPaths, want)
			}
		case pollModeFallbackToTenant:
			want := []string{globalPollPath, statusPollPath, tenantPollPath}
			if strings.Join(gotPollPaths, ",") != strings.Join(want, ",") {
				t.Errorf("poll paths = %v, want %v", gotPollPaths, want)
			}
		}
		for _, want := range []string{
			runID,
			"https://hatchet.local:8450/tenants/" + testStagingTenantID + "/runs/" + runID,
			"PASSED",
			"promote-prod.sh",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("stdout missing %q:\n%s", want, stdout)
			}
		}
		if strings.Contains(stdout, f.tokenValue) || strings.Contains(stderr, f.tokenValue) {
			t.Errorf("token value leaked into output")
		}
	}

	t.Run("primary global v1 workflow-runs poll endpoint completes first", func(t *testing.T) {
		runCase(t, pollModePrimaryGlobalV1)
	})
	t.Run("403 on primary falls back to /status bare JSON string endpoint", func(t *testing.T) {
		runCase(t, pollMode403ToStatusStr)
	})
	t.Run("403 and 404 fall back to tenant-scoped workflow-runs endpoint", func(t *testing.T) {
		runCase(t, pollModeFallbackToTenant)
	})
	t.Run("403 across all poll endpoints fails closed", func(t *testing.T) {
		f := newVerifyE2EFixture(t)
		const runID = "run-all-403"
		var pollCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": runID})
				return
			}
			pollCount.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("null"))
		}))
		defer srv.Close()

		_, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), f.env(srv.URL),
			"--timeout", "10", "--poll-interval", "1")
		if err == nil {
			t.Fatal("expected non-zero exit when all poll endpoints return 403")
		}
		if pollCount.Load() != 3 {
			t.Errorf("expected all 3 fallback URLs to be tried, got %d requests", pollCount.Load())
		}
		if !strings.Contains(stderr, "HTTP 403") {
			t.Errorf("stderr = %q, want HTTP 403 error", stderr)
		}
	})

	t.Run("post-trigger 404 OLAP lag retries transiently until primary endpoint becomes visible", func(t *testing.T) {
		f := newVerifyE2EFixture(t)
		const runID = "run-olap-lag"
		globalPollPath := "/api/v1/stable/workflow-runs/" + runID
		statusPollPath := "/api/v1/stable/workflow-runs/" + runID + "/status"
		tenantPollPath := "/api/v1/stable/tenants/" + testStagingTenantID + "/workflow-runs/" + runID

		var primaryHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": runID})
				return
			}
			switch r.URL.Path {
			case globalPollPath:
				if primaryHits.Add(1) == 1 {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"run": map[string]any{"status": "COMPLETED"},
					"tasks": []map[string]any{
						{"displayName": "conclude", "status": "COMPLETED"},
					},
				})
			case statusPollPath:
				http.NotFound(w, r)
			case tenantPollPath:
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("null"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		stdout, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), f.env(srv.URL),
			"--timeout", "10", "--poll-interval", "1")
		if err != nil {
			t.Fatalf("expected OLAP lag retry to succeed, got %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.Contains(stderr, "transient poll error") {
			t.Errorf("stderr = %q, want transient poll error notice", stderr)
		}
		if !strings.Contains(stdout, "tasks=1/1") || !strings.Contains(stdout, "PASSED") {
			t.Errorf("stdout = %q, want tasks=1/1 and PASSED", stdout)
		}
	})

	t.Run("first-tick 404 on primary does not permanently pin /status when primary recovers", func(t *testing.T) {
		f := newVerifyE2EFixture(t)
		const runID = "run-upgrade-primary"
		globalPollPath := "/api/v1/stable/workflow-runs/" + runID
		statusPollPath := "/api/v1/stable/workflow-runs/" + runID + "/status"

		var primaryHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": runID})
				return
			}
			switch r.URL.Path {
			case globalPollPath:
				if primaryHits.Add(1) == 1 {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"run": map[string]any{"status": "COMPLETED"},
					"tasks": []map[string]any{
						{"displayName": "intake", "status": "COMPLETED"},
						{"displayName": "conclude", "status": "COMPLETED"},
					},
				})
			case statusPollPath:
				_ = json.NewEncoder(w).Encode("RUNNING")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		stdout, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), f.env(srv.URL),
			"--timeout", "10", "--poll-interval", "1")
		if err != nil {
			t.Fatalf("expected recovery to primary endpoint to succeed, got %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if primaryHits.Load() < 2 {
			t.Errorf("expected primary endpoint to be re-probed after first-tick 404, got %d hits", primaryHits.Load())
		}
		if !strings.Contains(stdout, "tasks=2/2") || !strings.Contains(stdout, "PASSED") {
			t.Errorf("stdout = %q, want tasks=2/2 and PASSED", stdout)
		}
	})

	t.Run("transient 502 during poll is retried until COMPLETED", func(t *testing.T) {
		f := newVerifyE2EFixture(t)
		const runID = "run-transient-502"
		var pollAttempt atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": runID})
				return
			}
			if pollAttempt.Add(1) == 1 {
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run": map[string]any{"status": "COMPLETED"},
			})
		}))
		defer srv.Close()

		stdout, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), f.env(srv.URL),
			"--timeout", "10", "--poll-interval", "1")
		if err != nil {
			t.Fatalf("expected transient 502 retry to succeed, got %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.Contains(stderr, "transient poll error") {
			t.Errorf("stderr = %q, want transient poll error notice", stderr)
		}
		if !strings.Contains(stdout, "PASSED") {
			t.Errorf("stdout = %q, want PASSED", stdout)
		}
	})
}

func TestVerifyStagingE2EFailuresAndFailClosed(t *testing.T) {
	t.Run("FAILED run prints failing task details and rollback hint", func(t *testing.T) {
		f := newVerifyE2EFixture(t)
		const runID = "run-failed-456"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": runID})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run": map[string]any{"status": "FAILED"},
				"tasks": []map[string]any{
					{"displayName": "apply-change", "status": "COMPLETED"},
					{"displayName": "ci-and-fix", "status": "FAILED", "errorMessage": "lint failed in calc_test.go"},
				},
			})
		}))
		defer srv.Close()

		_, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), f.env(srv.URL),
			"--timeout", "10", "--poll-interval", "1")
		if err == nil {
			t.Fatal("expected non-zero exit for FAILED run")
		}
		for _, want := range []string{"FAILED", "ci-and-fix", "lint failed in calc_test.go", "rollback-staging.sh"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr missing %q:\n%s", want, stderr)
			}
		}
	})

	t.Run("CANCELLED run exits 1 with rollback hint", func(t *testing.T) {
		f := newVerifyE2EFixture(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "run-cancelled-789"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "CANCELLED"})
		}))
		defer srv.Close()

		_, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), f.env(srv.URL),
			"--timeout", "10", "--poll-interval", "1")
		if err == nil {
			t.Fatal("expected non-zero exit for CANCELLED run")
		}
		if !strings.Contains(stderr, "CANCELLED") || !strings.Contains(stderr, "rollback-staging.sh") {
			t.Errorf("stderr = %q, want CANCELLED and rollback-staging.sh hint", stderr)
		}
	})

	t.Run("timeout exits 1 with rollback hint", func(t *testing.T) {
		f := newVerifyE2EFixture(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "run-slow-999"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "RUNNING"})
		}))
		defer srv.Close()

		_, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), f.env(srv.URL),
			"--timeout", "1", "--poll-interval", "1")
		if err == nil {
			t.Fatal("expected non-zero exit on timeout")
		}
		if !strings.Contains(stderr, "timed out") || !strings.Contains(stderr, "rollback-staging.sh") {
			t.Errorf("stderr = %q, want timeout and rollback-staging.sh hint", stderr)
		}
	})

	t.Run("unlisted project fails closed without calling Hatchet API", func(t *testing.T) {
		f := newVerifyE2EFixture(t)
		var apiHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			apiHits.Add(1)
			http.Error(w, "should not be called", http.StatusInternalServerError)
		}))
		defer srv.Close()

		_, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), f.env(srv.URL),
			"--project", "polestr")
		if err == nil {
			t.Fatal("expected non-zero exit for unlisted project")
		}
		if apiHits.Load() != 0 {
			t.Errorf("expected 0 API hits for unlisted project, got %d", apiHits.Load())
		}
		if !strings.Contains(stderr, "not listed") {
			t.Errorf("stderr = %q, want unlisted project error", stderr)
		}
	})

	t.Run("invalid flags and bad token fail closed", func(t *testing.T) {
		f := newVerifyE2EFixture(t)
		badTokenFile := filepath.Join(f.tmp, "bad-token")
		writeBinaryFile(t, badTokenFile, []byte("not-a-jwt\n"), 0o600)

		badTokenEnv := f.env("http://127.0.0.1:1")
		badTokenEnv["HATCHERY_STAGING_TOKEN_FILE"] = badTokenFile

		cases := []struct {
			name    string
			env     map[string]string
			args    []string
			errHint string
		}{
			{
				name:    "unknown flag",
				env:     f.env("http://127.0.0.1:1"),
				args:    []string{"--unknown"},
				errHint: "unknown argument",
			},
			{
				name:    "zero timeout",
				env:     f.env("http://127.0.0.1:1"),
				args:    []string{"--timeout", "0"},
				errHint: "--timeout",
			},
			{
				name:    "zero poll interval",
				env:     f.env("http://127.0.0.1:1"),
				args:    []string{"--poll-interval", "0"},
				errHint: "--poll-interval",
			},
			{
				name:    "malformed jwt token",
				env:     badTokenEnv,
				args:    []string{"--dry-run"},
				errHint: "valid JWT",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, stderr, err := runScript(t, verifyStagingE2EScriptPath(t), tc.env, tc.args...)
				if err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
				if !strings.Contains(stderr, tc.errHint) {
					t.Errorf("stderr = %q, want substring %q", stderr, tc.errHint)
				}
			})
		}
	})
}

func TestRollbackStagingPacksRestoreAndStaleRemoval(t *testing.T) {
	t.Run("restores packs from snapshot and removes newer packs files", func(t *testing.T) {
		tmp := t.TempDir()
		stagingDir := filepath.Join(tmp, "opt-hatchery-staging")
		prevDir := filepath.Join(tmp, "opt-hatchery-staging-prev")
		lockFile := filepath.Join(tmp, "deploy.lock")
		systemctlStub := writeSystemctlStub(t, tmp, filepath.Join(tmp, "systemctl.log"), 0)

		goodSHA := "1111111111111111111111111111111111111111"
		badSHA := "2222222222222222222222222222222222222222"

		writeBinaryFile(t, filepath.Join(stagingDir, "hatchery"), []byte("bad-bin\n"), 0o755)
		writeBinaryFile(t, filepath.Join(stagingDir, "hatchery-linear"), []byte("bad-linear\n"), 0o755)
		writeBinaryFile(t, filepath.Join(stagingDir, "VERSION"), []byte(badSHA+" 2026-12-10T09:00:00Z\n"), 0o644)
		writeRepoFile(t, stagingDir, "prompts/hello.tmpl", "bad prompt\n")
		writeRepoFile(t, stagingDir, "packs/ios/pack.yaml", "name: ios\nversion: v2\n")
		writeRepoFile(t, stagingDir, "packs/ios/new-only.tmpl", "v2 only\n")

		writeBinaryFile(t, filepath.Join(prevDir, "hatchery"), []byte("good-bin\n"), 0o755)
		writeBinaryFile(t, filepath.Join(prevDir, "hatchery-linear"), []byte("good-linear\n"), 0o755)
		writeBinaryFile(t, filepath.Join(prevDir, "VERSION"), []byte(goodSHA+" 2026-12-10T08:00:00Z\n"), 0o644)
		writeRepoFile(t, prevDir, "prompts/hello.tmpl", "good prompt\n")
		writeRepoFile(t, prevDir, "packs/ios/pack.yaml", "name: ios\nversion: v1\n")
		writeRepoFile(t, prevDir, "packs/legacy.yaml", "v1 legacy\n")

		env := map[string]string{
			"HATCHERY_STAGING_DIR":      stagingDir,
			"HATCHERY_STAGING_PREV_DIR": prevDir,
			"HATCHERY_SYSTEMCTL":        systemctlStub,
			"HATCHERY_LOCK_FILE":        lockFile,
			"HATCHERY_SETTLE_SECONDS":   "0",
		}

		dryOut, dryErr, err := runScript(t, rollbackStagingScriptPath(t), env, "--dry-run")
		if err != nil {
			t.Fatalf("rollback-staging --dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, dryOut, dryErr)
		}
		if !strings.Contains(dryOut, "packs_sync:") || !strings.Contains(dryOut, filepath.Join(stagingDir, "packs/")) {
			t.Errorf("--dry-run stdout missing packs_sync plan:\n%s", dryOut)
		}

		stdout, stderr, err := runScript(t, rollbackStagingScriptPath(t), env)
		if err != nil {
			t.Fatalf("rollback-staging failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if got, err := os.ReadFile(filepath.Join(stagingDir, "packs", "ios", "pack.yaml")); err != nil || string(got) != "name: ios\nversion: v1\n" {
			t.Errorf("rolled-back staging/packs/ios/pack.yaml = %q (err=%v), want v1", string(got), err)
		}
		if got, err := os.ReadFile(filepath.Join(stagingDir, "packs", "legacy.yaml")); err != nil || string(got) != "v1 legacy\n" {
			t.Errorf("rolled-back staging/packs/legacy.yaml = %q (err=%v), want v1 legacy", string(got), err)
		}
		if _, err := os.Stat(filepath.Join(stagingDir, "packs", "ios", "new-only.tmpl")); !os.IsNotExist(err) {
			t.Errorf("expected v2-only packs/ios/new-only.tmpl removed after rollback, stat err=%v", err)
		}
	})

	t.Run("removes stale staging packs when snapshot has no packs directory", func(t *testing.T) {
		tmp := t.TempDir()
		stagingDir := filepath.Join(tmp, "opt-hatchery-staging")
		prevDir := filepath.Join(tmp, "opt-hatchery-staging-prev")
		lockFile := filepath.Join(tmp, "deploy.lock")
		systemctlStub := writeSystemctlStub(t, tmp, filepath.Join(tmp, "systemctl.log"), 0)

		writeBinaryFile(t, filepath.Join(stagingDir, "hatchery"), []byte("bad-bin\n"), 0o755)
		writeBinaryFile(t, filepath.Join(stagingDir, "hatchery-linear"), []byte("bad-linear\n"), 0o755)
		writeRepoFile(t, stagingDir, "prompts/hello.tmpl", "bad prompt\n")
		writeRepoFile(t, stagingDir, "packs/ios/pack.yaml", "name: ios\nversion: v2\n")

		writeBinaryFile(t, filepath.Join(prevDir, "hatchery"), []byte("good-bin\n"), 0o755)
		writeBinaryFile(t, filepath.Join(prevDir, "hatchery-linear"), []byte("good-linear\n"), 0o755)
		writeRepoFile(t, prevDir, "prompts/hello.tmpl", "good prompt\n")

		env := map[string]string{
			"HATCHERY_STAGING_DIR":      stagingDir,
			"HATCHERY_STAGING_PREV_DIR": prevDir,
			"HATCHERY_SYSTEMCTL":        systemctlStub,
			"HATCHERY_LOCK_FILE":        lockFile,
			"HATCHERY_SETTLE_SECONDS":   "0",
		}

		dryOut, dryErr, err := runScript(t, rollbackStagingScriptPath(t), env, "--dry-run")
		if err != nil {
			t.Fatalf("rollback-staging --dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, dryOut, dryErr)
		}
		if !strings.Contains(dryOut, "remove "+filepath.Join(stagingDir, "packs")) {
			t.Errorf("--dry-run stdout missing stale packs removal plan:\n%s", dryOut)
		}

		stdout, stderr, err := runScript(t, rollbackStagingScriptPath(t), env)
		if err != nil {
			t.Fatalf("rollback-staging failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if _, err := os.Stat(filepath.Join(stagingDir, "packs")); !os.IsNotExist(err) {
			t.Errorf("expected stale staging/packs removed when snapshot lacks packs/, stat err=%v", err)
		}
	})
}
