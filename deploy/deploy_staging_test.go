package deploy_test

import (
	"bytes"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func deployScriptPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("deploy-staging.sh")
	if err != nil {
		t.Fatalf("resolve deploy-staging.sh: %v", err)
	}
	return path
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Hatchery Test",
		"GIT_AUTHOR_EMAIL=test@hatchery.local",
		"GIT_COMMITTER_NAME=Hatchery Test",
		"GIT_COMMITTER_EMAIL=test@hatchery.local",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func initFixtureRepo(t *testing.T, dir string, includeEvals bool) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit(t, dir, "init", "-b", "main")
	writeRepoFile(t, dir, "go.mod", "module fixture\n\ngo 1.26\n")
	writeRepoFile(t, dir, "main.go", "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hatchery-ok\") }\n")
	writeRepoFile(t, dir, "cmd/hatchery-linear/main.go", "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"linear-ok\") }\n")
	writeRepoFile(t, dir, "prompts/hello.tmpl", "hello staging prompt\n")
	writeRepoFile(t, dir, "prompts/sub/nested.tmpl", "nested prompt\n")
	if includeEvals {
		writeRepoFile(t, dir, "evals/README.md", "# Evals\n")
		writeRepoFile(t, dir, "evals/.venv/skip.txt", "excluded\n")
		writeRepoFile(t, dir, "evals/.pytest_cache/skip.txt", "excluded\n")
		writeRepoFile(t, dir, "evals/.ruff_cache/skip.txt", "excluded\n")
		writeRepoFile(t, dir, "evals/jobs/skip.txt", "excluded\n")
		writeRepoFile(t, dir, "evals/pkg/__pycache__/skip.pyc", "excluded\n")
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial fixture")
	return runGit(t, dir, "rev-parse", "HEAD")
}

func writeStubScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\nset -euo pipefail\n"+body), 0o755); err != nil {
		t.Fatalf("write stub %s: %v", name, err)
	}
	return path
}

func writeSystemctlStub(t *testing.T, dir, logFile string, isActiveExit int) string {
	t.Helper()
	body := "printf '%s\\n' \"$*\" >> " + shellQuote(logFile) + "\n" +
		"if [[ \"${1:-}\" == \"is-active\" ]]; then\n" +
		"  exit " + strconv.Itoa(isActiveExit) + "\n" +
		"fi\n" +
		"exit 0\n"
	return writeStubScript(t, dir, "systemctl-stub", body)
}

func writeGoBuildStub(t *testing.T, dir, failTarget string) string {
	t.Helper()
	body := `out=""
pkg=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    *) pkg="$1"; shift ;;
  esac
done
if [[ -n ` + shellQuote(failTarget) + ` && "$pkg" == ` + shellQuote(failTarget) + ` ]]; then
  echo "simulated go build failure for $pkg" >&2
  exit 1
fi
printf '#!/usr/bin/env bash\necho "stub:%s"\n' "$pkg" > "$out"
`
	return writeStubScript(t, dir, "go-stub", body)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func runDeploy(t *testing.T, env map[string]string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command(deployScriptPath(t), args...)
	overrides := make(map[string]string, len(env))
	maps.Copy(overrides, env)
	var cmdEnv []string
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		if _, replaced := overrides[k]; replaced {
			continue
		}
		cmdEnv = append(cmdEnv, entry)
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

type fileSnapshot struct {
	content []byte
	modTime time.Time
}

func snapshotFiles(t *testing.T, paths []string) map[string]fileSnapshot {
	t.Helper()
	snaps := make(map[string]fileSnapshot, len(paths))
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		snaps[p] = fileSnapshot{content: data, modTime: info.ModTime()}
	}
	return snaps
}

func assertFilesUnchanged(t *testing.T, before map[string]fileSnapshot) {
	t.Helper()
	for p, want := range before {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("canary file %s missing after run: %v", p, err)
		}
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read canary file %s: %v", p, err)
		}
		if !bytes.Equal(got, want.content) {
			t.Errorf("canary file %s content mutated: got %q, want %q", p, got, want.content)
		}
		if !info.ModTime().Equal(want.modTime) {
			t.Errorf("canary file %s mtime mutated: got %v, want %v", p, info.ModTime(), want.modTime)
		}
	}
}

func TestDeployStagingHelp(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		t.Run(flag, func(t *testing.T) {
			stdout, stderr, err := runDeploy(t, nil, flag)
			if err != nil {
				t.Fatalf("deploy-staging.sh %s failed: %v\nstderr: %s", flag, err, stderr)
			}
			for _, want := range []string{"Usage:", "--ref", "--force", "--dry-run", "HATCHERY_STAGING_PREV_DIR"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("help output missing %q:\n%s", want, stdout)
				}
			}
		})
	}
}

func TestDeployStagingDryRun(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	stagingPrevDir := filepath.Join(tmp, "staging-prev")
	lockFile := filepath.Join(tmp, "locks", "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	sha := initFixtureRepo(t, srcDir, true)
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	stdout, stderr, err := runDeploy(t, map[string]string{
		"HATCHERY_SRC_DIR":          srcDir,
		"HATCHERY_STAGING_DIR":      stagingDir,
		"HATCHERY_STAGING_PREV_DIR": stagingPrevDir,
		"HATCHERY_SYSTEMCTL":        systemctlStub,
		"HATCHERY_LOCK_FILE":        lockFile,
		"HATCHERY_NO_FETCH":         "1",
	}, "--dry-run", "--force", "--ref=HEAD")
	if err != nil {
		t.Fatalf("--dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	expectedFragments := []string{
		sha,
		"force:",
		"--force",
		"staging_prev_dir:",
		stagingPrevDir,
		filepath.Join(stagingDir, "hatchery.next"),
		filepath.Join(stagingDir, "hatchery-linear.next"),
		filepath.Join(stagingDir, "prompts/"),
		filepath.Join(stagingDir, "evals/"),
		filepath.Join(stagingDir, "VERSION.next"),
		"hatchery-staging.service",
	}
	for _, want := range expectedFragments {
		if !strings.Contains(stdout, want) {
			t.Errorf("--dry-run stdout missing %q:\n%s", want, stdout)
		}
	}

	if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
		t.Errorf("expected staging dir %s not to be created during --dry-run, stat err=%v", stagingDir, err)
	}
	if _, err := os.Stat(stagingPrevDir); !os.IsNotExist(err) {
		t.Errorf("expected staging prev dir %s not to be created during --dry-run, stat err=%v", stagingPrevDir, err)
	}
	if _, err := os.Stat(lockFile); !os.IsNotExist(err) {
		t.Errorf("expected lock file %s not to be created during --dry-run, stat err=%v", lockFile, err)
	}
	if _, err := os.Stat(lockFile + ".d"); !os.IsNotExist(err) {
		t.Errorf("expected lock dir %s.d not to be created during --dry-run, stat err=%v", lockFile, err)
	}
	if _, err := os.Stat(systemctlLog); !os.IsNotExist(err) {
		t.Errorf("expected zero systemctl invocations during --dry-run, log exists at %s", systemctlLog)
	}
}

func TestDeployStagingFullDeployAndProdCanary(t *testing.T) {
	tmp := t.TempDir()
	// Mimic /opt/hatchery containing src/ alongside live Production sentinel files.
	prodDir := filepath.Join(tmp, "opt-hatchery")
	srcDir := filepath.Join(prodDir, "src")
	stagingDir := filepath.Join(tmp, "opt-hatchery-staging")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	sha := initFixtureRepo(t, srcDir, true)
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	// Populate Production canary files that must remain 100% untouched.
	prodCanaries := []string{
		filepath.Join(prodDir, "hatchery"),
		filepath.Join(prodDir, "hatchery-linear"),
		filepath.Join(prodDir, "VERSION"),
		filepath.Join(prodDir, "prompts", "prod.tmpl"),
	}
	for _, p := range prodCanaries {
		writeRepoFile(t, prodDir, strings.TrimPrefix(p, prodDir+string(os.PathSeparator)), "prod-sentinel-"+filepath.Base(p)+"\n")
	}
	beforeProd := snapshotFiles(t, prodCanaries)

	// Pre-populate stale files in staging to verify --delete removes them.
	writeRepoFile(t, stagingDir, "prompts/stale.tmpl", "stale\n")
	writeRepoFile(t, stagingDir, "evals/stale.txt", "stale\n")

	stdout, stderr, err := runDeploy(t, map[string]string{
		"HATCHERY_SRC_DIR":        srcDir,
		"HATCHERY_STAGING_DIR":    stagingDir,
		"HATCHERY_SYSTEMCTL":      systemctlStub,
		"HATCHERY_LOCK_FILE":      lockFile,
		"HATCHERY_NO_FETCH":       "1",
		"HATCHERY_SETTLE_SECONDS": "0",
	}, "--ref", "HEAD")
	if err != nil {
		t.Fatalf("full deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	// Verify built binaries exist, are 0755, and run cleanly.
	for _, bin := range []struct {
		name string
		want string
	}{
		{name: "hatchery", want: "hatchery-ok"},
		{name: "hatchery-linear", want: "linear-ok"},
	} {
		binPath := filepath.Join(stagingDir, bin.name)
		info, err := os.Stat(binPath)
		if err != nil {
			t.Fatalf("stat %s: %v", binPath, err)
		}
		if gotMode := info.Mode().Perm(); gotMode != 0o755 {
			t.Errorf("%s mode = %04o, want 0755", bin.name, gotMode)
		}
		out, err := exec.Command(binPath).CombinedOutput()
		if err != nil {
			t.Fatalf("exec %s failed: %v\n%s", binPath, err, out)
		}
		if strings.TrimSpace(string(out)) != bin.want {
			t.Errorf("%s output = %q, want %q", bin.name, strings.TrimSpace(string(out)), bin.want)
		}
	}

	// Verify zero leftover .next files in staging dir.
	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		t.Fatalf("readdir staging: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".next") {
			t.Errorf("unexpected leftover staging artifact: %s", entry.Name())
		}
	}

	// Verify prompts/ sync and deletion of stale prompt.
	gotPrompt, err := os.ReadFile(filepath.Join(stagingDir, "prompts", "hello.tmpl"))
	if err != nil || string(gotPrompt) != "hello staging prompt\n" {
		t.Errorf("prompts/hello.tmpl = %q (err=%v), want %q", string(gotPrompt), err, "hello staging prompt\n")
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "prompts", "sub", "nested.tmpl")); err != nil {
		t.Errorf("prompts/sub/nested.tmpl missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "prompts", "stale.tmpl")); !os.IsNotExist(err) {
		t.Errorf("expected stale prompt to be deleted, stat err=%v", err)
	}

	// Verify evals/ sync, exclusions, and deletion of stale eval file.
	if _, err := os.Stat(filepath.Join(stagingDir, "evals", "README.md")); err != nil {
		t.Errorf("evals/README.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "evals", "stale.txt")); !os.IsNotExist(err) {
		t.Errorf("expected stale eval file to be deleted, stat err=%v", err)
	}
	for _, excluded := range []string{
		"evals/.venv",
		"evals/.pytest_cache",
		"evals/.ruff_cache",
		"evals/jobs",
		"evals/pkg/__pycache__",
	} {
		if _, err := os.Stat(filepath.Join(stagingDir, excluded)); !os.IsNotExist(err) {
			t.Errorf("expected excluded evals path %s not to be synced, stat err=%v", excluded, err)
		}
	}

	// Verify VERSION file permissions and exact format.
	versionPath := filepath.Join(stagingDir, "VERSION")
	vInfo, err := os.Stat(versionPath)
	if err != nil {
		t.Fatalf("stat VERSION: %v", err)
	}
	if gotMode := vInfo.Mode().Perm(); gotMode != 0o644 {
		t.Errorf("VERSION mode = %04o, want 0644", gotMode)
	}
	vBytes, err := os.ReadFile(versionPath)
	if err != nil {
		t.Fatalf("read VERSION: %v", err)
	}
	versionRe := regexp.MustCompile(`^` + sha + ` [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)
	vLine := strings.TrimSpace(string(vBytes))
	if !versionRe.MatchString(vLine) {
		t.Errorf("VERSION content %q does not match %s", vLine, versionRe.String())
	}

	// Verify systemctl was called ONLY for hatchery-staging.service.
	sysBytes, err := os.ReadFile(systemctlLog)
	if err != nil {
		t.Fatalf("read systemctl log: %v", err)
	}
	gotCalls := strings.Split(strings.TrimSpace(string(sysBytes)), "\n")
	wantCalls := []string{
		"restart hatchery-staging.service",
		"is-active --quiet hatchery-staging.service",
	}
	if len(gotCalls) != len(wantCalls) {
		t.Fatalf("systemctl calls = %v, want %v", gotCalls, wantCalls)
	}
	for i := range wantCalls {
		if gotCalls[i] != wantCalls[i] {
			t.Errorf("systemctl call[%d] = %q, want %q", i, gotCalls[i], wantCalls[i])
		}
	}

	// Verify source repo is clean with zero leftover worktrees.
	if status := runGit(t, srcDir, "status", "--porcelain"); status != "" {
		t.Errorf("source repo dirty after deploy:\n%s", status)
	}
	worktrees := strings.Split(strings.TrimSpace(runGit(t, srcDir, "worktree", "list", "--porcelain")), "\n\n")
	if len(worktrees) != 1 {
		t.Errorf("expected 1 git worktree after cleanup, got %d:\n%v", len(worktrees), worktrees)
	}

	// Verify Production canary directory is 100% untouched.
	assertFilesUnchanged(t, beforeProd)
}

func TestDeployStagingSyncTarFallback(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")
	noRsyncBin := filepath.Join(tmp, "bin-no-rsync")

	if err := os.MkdirAll(noRsyncBin, 0o755); err != nil {
		t.Fatalf("mkdir bin-no-rsync: %v", err)
	}
	for _, tool := range []string{
		"bash", "git", "tar", "mkdir", "rmdir", "rm", "mv", "chmod",
		"date", "mktemp", "dirname", "basename", "env", "sleep", "flock",
	} {
		p, err := exec.LookPath(tool)
		if err != nil {
			continue
		}
		if err := os.Symlink(p, filepath.Join(noRsyncBin, tool)); err != nil {
			t.Fatalf("symlink %s: %v", tool, err)
		}
	}

	initFixtureRepo(t, srcDir, true)
	writeRepoFile(t, stagingDir, "prompts/stale.tmpl", "stale\n")
	writeRepoFile(t, stagingDir, "evals/stale.txt", "stale\n")

	goStub := writeGoBuildStub(t, tmp, "")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	stdout, stderr, err := runDeploy(t, map[string]string{
		"PATH":                    noRsyncBin,
		"HATCHERY_SRC_DIR":        srcDir,
		"HATCHERY_STAGING_DIR":    stagingDir,
		"HATCHERY_GO":             goStub,
		"HATCHERY_SYSTEMCTL":      systemctlStub,
		"HATCHERY_LOCK_FILE":      lockFile,
		"HATCHERY_NO_FETCH":       "1",
		"HATCHERY_SETTLE_SECONDS": "0",
	}, "--ref=HEAD")
	if err != nil {
		t.Fatalf("tar fallback deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	if _, err := os.Stat(filepath.Join(stagingDir, "prompts", "hello.tmpl")); err != nil {
		t.Errorf("prompts/hello.tmpl missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "prompts", "stale.tmpl")); !os.IsNotExist(err) {
		t.Errorf("prompts/stale.tmpl not removed under tar fallback, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "evals", "README.md")); err != nil {
		t.Errorf("evals/README.md missing under tar fallback: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "evals", "stale.txt")); !os.IsNotExist(err) {
		t.Errorf("evals/stale.txt not removed under tar fallback, stat err=%v", err)
	}
	for _, excluded := range []string{"evals/.venv", "evals/jobs", "evals/pkg/__pycache__"} {
		if _, err := os.Stat(filepath.Join(stagingDir, excluded)); !os.IsNotExist(err) {
			t.Errorf("excluded path %s copied under tar fallback", excluded)
		}
	}
}

func TestDeployStagingSyncRsyncPreservesExcludedDest(t *testing.T) {
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync not installed in environment")
	}

	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	initFixtureRepo(t, srcDir, true)
	writeRepoFile(t, stagingDir, "evals/.venv/keep.txt", "runtime-venv\n")
	writeRepoFile(t, stagingDir, "evals/stale.txt", "stale\n")

	goStub := writeGoBuildStub(t, tmp, "")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	stdout, stderr, err := runDeploy(t, map[string]string{
		"HATCHERY_SRC_DIR":        srcDir,
		"HATCHERY_STAGING_DIR":    stagingDir,
		"HATCHERY_GO":             goStub,
		"HATCHERY_SYSTEMCTL":      systemctlStub,
		"HATCHERY_LOCK_FILE":      lockFile,
		"HATCHERY_NO_FETCH":       "1",
		"HATCHERY_SETTLE_SECONDS": "0",
	}, "--ref", "HEAD")
	if err != nil {
		t.Fatalf("rsync deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	if _, err := os.Stat(filepath.Join(stagingDir, "evals", ".venv", "keep.txt")); err != nil {
		t.Errorf("expected rsync to preserve excluded staging .venv/keep.txt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "evals", "stale.txt")); !os.IsNotExist(err) {
		t.Errorf("expected rsync --delete to remove evals/stale.txt, stat err=%v", err)
	}
}

func TestDeployStagingWithoutEvalsAndWithOriginFetch(t *testing.T) {
	tmp := t.TempDir()
	originDir := filepath.Join(tmp, "origin.git")
	seedDir := filepath.Join(tmp, "seed")
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatalf("mkdir origin: %v", err)
	}
	runGit(t, originDir, "init", "--bare", "-b", "main")
	initialSHA := initFixtureRepo(t, seedDir, false)
	runGit(t, seedDir, "remote", "add", "origin", originDir)
	runGit(t, seedDir, "push", "-u", "origin", "main")

	// Clone into srcDir at initialSHA.
	runGit(t, tmp, "clone", originDir, srcDir)

	// Push a second commit to origin/main without pulling into srcDir.
	writeRepoFile(t, seedDir, "prompts/hello.tmpl", "updated remote prompt\n")
	runGit(t, seedDir, "add", "prompts/hello.tmpl")
	runGit(t, seedDir, "commit", "-m", "second commit")
	remoteSHA := runGit(t, seedDir, "rev-parse", "HEAD")
	runGit(t, seedDir, "push", "origin", "main")

	goStub := writeGoBuildStub(t, tmp, "")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	// Default --ref (origin/main) and HATCHERY_NO_FETCH=0 should fetch and deploy remoteSHA.
	stdout, stderr, err := runDeploy(t, map[string]string{
		"HATCHERY_SRC_DIR":        srcDir,
		"HATCHERY_STAGING_DIR":    stagingDir,
		"HATCHERY_GO":             goStub,
		"HATCHERY_SYSTEMCTL":      systemctlStub,
		"HATCHERY_LOCK_FILE":      lockFile,
		"HATCHERY_NO_FETCH":       "0",
		"HATCHERY_SETTLE_SECONDS": "0",
	})
	if err != nil {
		t.Fatalf("deploy with origin fetch failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	vBytes, err := os.ReadFile(filepath.Join(stagingDir, "VERSION"))
	if err != nil {
		t.Fatalf("read VERSION: %v", err)
	}
	if !strings.HasPrefix(string(vBytes), remoteSHA+" ") {
		t.Errorf("VERSION = %q, want prefix %q", string(vBytes), remoteSHA+" ")
	}
	if got := runGit(t, srcDir, "rev-parse", "HEAD"); got != initialSHA {
		t.Errorf("srcDir HEAD mutated from %s to %s", initialSHA, got)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "evals")); !os.IsNotExist(err) {
		t.Errorf("expected evals/ not to be created when absent in commit, stat err=%v", err)
	}
}

func holdDeployLock(t *testing.T, tmp, lockFile string) {
	t.Helper()
	flockBin, err := exec.LookPath("flock")
	if err != nil {
		if err := os.MkdirAll(lockFile+".d", 0o755); err != nil {
			t.Fatalf("create mkdir lock dir: %v", err)
		}
		return
	}
	readyFile := filepath.Join(tmp, "lock-ready")
	holder := exec.Command(flockBin, lockFile, "bash", "-c", "touch "+shellQuote(readyFile)+"; sleep 30")
	if err := holder.Start(); err != nil {
		t.Fatalf("start flock holder: %v", err)
	}
	t.Cleanup(func() {
		_ = holder.Process.Kill()
		_ = holder.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("flock holder did not acquire lock in time")
}

func TestDeployStagingLockContention(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	initFixtureRepo(t, srcDir, false)
	goStub := writeGoBuildStub(t, tmp, "")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	holdDeployLock(t, tmp, lockFile)

	_, stderr, err := runDeploy(t, map[string]string{
		"HATCHERY_SRC_DIR":        srcDir,
		"HATCHERY_STAGING_DIR":    stagingDir,
		"HATCHERY_GO":             goStub,
		"HATCHERY_SYSTEMCTL":      systemctlStub,
		"HATCHERY_LOCK_FILE":      lockFile,
		"HATCHERY_NO_FETCH":       "1",
		"HATCHERY_SETTLE_SECONDS": "0",
	}, "--ref", "HEAD")
	if err == nil {
		t.Fatal("expected non-zero exit when deploy lock is already held")
	}
	if !strings.Contains(stderr, "already in progress") {
		t.Errorf("stderr = %q, want substring %q", stderr, "already in progress")
	}
	if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
		t.Errorf("expected staging dir not to be created while lock is held, stat err=%v", err)
	}
	if _, err := os.Stat(systemctlLog); !os.IsNotExist(err) {
		t.Errorf("expected zero systemctl calls while lock is held")
	}
}

func TestDeployStagingFailClosedErrors(t *testing.T) {
	tmp := t.TempDir()
	prodDir := filepath.Join(tmp, "grandparent", "opt-hatchery")
	srcDir := filepath.Join(prodDir, "src")
	stagingDir := filepath.Join(tmp, "staging")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	initFixtureRepo(t, srcDir, false)
	sentinelPath := filepath.Join(stagingDir, "VERSION")
	writeRepoFile(t, stagingDir, "VERSION", "existing-staging-version\n")
	beforeStaging := snapshotFiles(t, []string{sentinelPath})

	goStub := writeGoBuildStub(t, tmp, "")
	goFailSecond := writeGoBuildStub(t, tmp, "./cmd/hatchery-linear")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	baseEnv := func(staging, goBin string) map[string]string {
		return map[string]string{
			"HATCHERY_SRC_DIR":          srcDir,
			"HATCHERY_STAGING_DIR":      staging,
			"HATCHERY_STAGING_PREV_DIR": filepath.Join(tmp, "staging-prev"),
			"HATCHERY_GO":               goBin,
			"HATCHERY_SYSTEMCTL":        systemctlStub,
			"HATCHERY_LOCK_FILE":        lockFile,
			"HATCHERY_NO_FETCH":         "1",
			"HATCHERY_SETTLE_SECONDS":   "0",
		}
	}

	withPrevDir := func(prev string) map[string]string {
		e := baseEnv(stagingDir, goStub)
		e["HATCHERY_STAGING_PREV_DIR"] = prev
		return e
	}

	invalidSettleEnv := baseEnv(stagingDir, goStub)
	invalidSettleEnv["HATCHERY_SETTLE_SECONDS"] = "abc"

	cases := []struct {
		name    string
		env     map[string]string
		args    []string
		errHint string
	}{
		{
			name:    "unknown flag",
			env:     baseEnv(stagingDir, goStub),
			args:    []string{"--bogus"},
			errHint: "unknown argument",
		},
		{
			name:    "missing ref value",
			env:     baseEnv(stagingDir, goStub),
			args:    []string{"--ref"},
			errHint: "--ref",
		},
		{
			name:    "flag-like ref value",
			env:     baseEnv(stagingDir, goStub),
			args:    []string{"--ref", "--dry-run"},
			errHint: "--ref",
		},
		{
			name:    "unexpected positional arg",
			env:     baseEnv(stagingDir, goStub),
			args:    []string{"unexpected"},
			errHint: "unknown argument",
		},
		{
			name:    "invalid git ref",
			env:     baseEnv(stagingDir, goStub),
			args:    []string{"--ref", "does-not-exist-ref"},
			errHint: "failed to resolve git ref",
		},
		{
			name:    "staging dir targets parent of src dir",
			env:     baseEnv(prodDir, goStub),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_DIR",
		},
		{
			name:    "staging dir targets grandparent of src dir",
			env:     baseEnv(filepath.Dir(prodDir), goStub),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_DIR",
		},
		{
			name:    "staging dir inside src dir",
			env:     baseEnv(filepath.Join(srcDir, "sub-staging"), goStub),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_DIR",
		},
		{
			name:    "staging dir targets hardcoded production root",
			env:     baseEnv("/opt/hatchery", goStub),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_DIR",
		},
		{
			name:    "staging dir inside hardcoded production root",
			env:     baseEnv("/opt/hatchery/sub", goStub),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_DIR",
		},
		{
			name:    "staging dir traverses through missing dir to production root",
			env:     baseEnv("/tmp/nonexist-hatchery-test/../../opt/hatchery", goStub),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_DIR",
		},
		{
			name:    "staging dir traverses through missing dir to src parent",
			env:     baseEnv(filepath.Join(tmp, "missing")+"/../grandparent/opt-hatchery", goStub),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_DIR",
		},
		{
			name:    "invalid settle seconds",
			env:     invalidSettleEnv,
			args:    []string{"--ref", "HEAD"},
			errHint: "HATCHERY_SETTLE_SECONDS",
		},
		{
			name:    "build failure cleans up next artifacts",
			env:     baseEnv(stagingDir, goFailSecond),
			args:    []string{"--ref", "HEAD"},
			errHint: "simulated go build failure",
		},
		{
			name:    "staging prev dir targets root",
			env:     withPrevDir("/"),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_PREV_DIR",
		},
		{
			name:    "staging prev dir overlaps hardcoded production root",
			env:     withPrevDir("/opt/hatchery/prev"),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_PREV_DIR",
		},
		{
			name:    "staging prev dir overlaps src dir",
			env:     withPrevDir(prodDir),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_PREV_DIR",
		},
		{
			name:    "staging prev dir overlaps staging dir",
			env:     withPrevDir(filepath.Join(stagingDir, "prev")),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_PREV_DIR",
		},
		{
			name:    "staging prev dir contains relative traversal",
			env:     withPrevDir(filepath.Join(tmp, "missing") + "/../staging-prev"),
			args:    []string{"--ref", "HEAD"},
			errHint: "unsafe HATCHERY_STAGING_PREV_DIR",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := runDeploy(t, tc.env, tc.args...)
			if err == nil {
				t.Fatalf("expected non-zero exit for %s, got nil", tc.name)
			}
			if !strings.Contains(stderr, tc.errHint) {
				t.Errorf("stderr = %q, want substring %q", stderr, tc.errHint)
			}
			assertFilesUnchanged(t, beforeStaging)
			if _, err := os.Stat(systemctlLog); !os.IsNotExist(err) {
				t.Errorf("expected zero systemctl calls on failure, log exists at %s", systemctlLog)
			}
			entries, err := os.ReadDir(stagingDir)
			if err != nil {
				t.Fatalf("readdir staging: %v", err)
			}
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".next") {
					t.Errorf("leftover .next file after failed run: %s", e.Name())
				}
			}
		})
	}
}

func TestDeployStagingIsActiveFailure(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	initFixtureRepo(t, srcDir, false)
	goStub := writeGoBuildStub(t, tmp, "")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 3)

	_, stderr, err := runDeploy(t, map[string]string{
		"HATCHERY_SRC_DIR":        srcDir,
		"HATCHERY_STAGING_DIR":    stagingDir,
		"HATCHERY_GO":             goStub,
		"HATCHERY_SYSTEMCTL":      systemctlStub,
		"HATCHERY_LOCK_FILE":      lockFile,
		"HATCHERY_NO_FETCH":       "1",
		"HATCHERY_SETTLE_SECONDS": "0",
	}, "--ref", "HEAD")
	if err == nil {
		t.Fatal("expected non-zero exit when systemctl is-active fails, got nil")
	}
	if !strings.Contains(stderr, "hatchery-staging.service") {
		t.Errorf("stderr = %q, want mention of hatchery-staging.service", stderr)
	}
}

func writeRecordedGoStub(t *testing.T, dir, name, markerFile, label string) string {
	t.Helper()
	body := `printf '%s\n' ` + shellQuote(label) + ` >> ` + shellQuote(markerFile) + `
out=""
pkg=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    *) pkg="$1"; shift ;;
  esac
done
printf '#!/usr/bin/env bash\necho "stub:%s:%s"\n' ` + shellQuote(label) + ` "$pkg" > "$out"
`
	return writeStubScript(t, dir, name, body)
}

func buildRestrictedPathWithoutGo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir restricted PATH dir: %v", err)
	}
	for _, tool := range []string{
		"bash", "git", "rsync", "tar", "mkdir", "rmdir", "rm", "mv", "chmod",
		"date", "mktemp", "dirname", "basename", "env", "sleep", "flock",
	} {
		p, err := exec.LookPath(tool)
		if err != nil {
			continue
		}
		if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
			t.Fatalf("symlink %s: %v", tool, err)
		}
	}
	return dir
}

func TestDeployStagingGoBinaryFallbackAndOverride(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	initFixtureRepo(t, srcDir, false)

	restrictedPath := buildRestrictedPathWithoutGo(t, filepath.Join(tmp, "bin-no-go"))
	markerFile := filepath.Join(tmp, "go-invocations.log")
	fallbackGo := writeRecordedGoStub(t, tmp, "fallback-go", markerFile, "fallback")
	overrideGo := writeRecordedGoStub(t, tmp, "override-go", markerFile, "override")

	t.Run("falls back when go is missing from PATH and HATCHERY_GO is unset", func(t *testing.T) {
		_ = os.Remove(markerFile)
		stagingDir := filepath.Join(tmp, "staging-fallback")
		lockFile := filepath.Join(tmp, "deploy-fallback.lock")
		systemctlStub := writeSystemctlStub(t, tmp, filepath.Join(tmp, "sys-fallback.log"), 0)

		stdout, stderr, err := runDeploy(t, map[string]string{
			"PATH":                    restrictedPath,
			"HATCHERY_GO":             "",
			"HATCHERY_GO_FALLBACK":    fallbackGo,
			"HATCHERY_SRC_DIR":        srcDir,
			"HATCHERY_STAGING_DIR":    stagingDir,
			"HATCHERY_SYSTEMCTL":      systemctlStub,
			"HATCHERY_LOCK_FILE":      lockFile,
			"HATCHERY_NO_FETCH":       "1",
			"HATCHERY_SETTLE_SECONDS": "0",
		}, "--ref=HEAD")
		if err != nil {
			t.Fatalf("fallback deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		got, err := os.ReadFile(markerFile)
		if err != nil {
			t.Fatalf("read marker file: %v", err)
		}
		if strings.TrimSpace(string(got)) != "fallback\nfallback" {
			t.Errorf("go invocations = %q, want two fallback calls", string(got))
		}
	})

	t.Run("explicit HATCHERY_GO overrides PATH and fallback", func(t *testing.T) {
		_ = os.Remove(markerFile)
		stagingDir := filepath.Join(tmp, "staging-override")
		lockFile := filepath.Join(tmp, "deploy-override.lock")
		systemctlStub := writeSystemctlStub(t, tmp, filepath.Join(tmp, "sys-override.log"), 0)

		stdout, stderr, err := runDeploy(t, map[string]string{
			"PATH":                    restrictedPath,
			"HATCHERY_GO":             overrideGo,
			"HATCHERY_GO_FALLBACK":    fallbackGo,
			"HATCHERY_SRC_DIR":        srcDir,
			"HATCHERY_STAGING_DIR":    stagingDir,
			"HATCHERY_SYSTEMCTL":      systemctlStub,
			"HATCHERY_LOCK_FILE":      lockFile,
			"HATCHERY_NO_FETCH":       "1",
			"HATCHERY_SETTLE_SECONDS": "0",
		}, "--ref=HEAD")
		if err != nil {
			t.Fatalf("override deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		got, err := os.ReadFile(markerFile)
		if err != nil {
			t.Fatalf("read marker file: %v", err)
		}
		if strings.TrimSpace(string(got)) != "override\noverride" {
			t.Errorf("go invocations = %q, want two override calls", string(got))
		}
	})

	t.Run("explicit nonexistent HATCHERY_GO does not silently fall back", func(t *testing.T) {
		_ = os.Remove(markerFile)
		stagingDir := filepath.Join(tmp, "staging-bad-override")
		lockFile := filepath.Join(tmp, "deploy-bad-override.lock")
		systemctlStub := writeSystemctlStub(t, tmp, filepath.Join(tmp, "sys-bad-override.log"), 0)

		_, _, err := runDeploy(t, map[string]string{
			"PATH":                    restrictedPath,
			"HATCHERY_GO":             filepath.Join(tmp, "missing-go"),
			"HATCHERY_GO_FALLBACK":    fallbackGo,
			"HATCHERY_SRC_DIR":        srcDir,
			"HATCHERY_STAGING_DIR":    stagingDir,
			"HATCHERY_SYSTEMCTL":      systemctlStub,
			"HATCHERY_LOCK_FILE":      lockFile,
			"HATCHERY_NO_FETCH":       "1",
			"HATCHERY_SETTLE_SECONDS": "0",
		}, "--ref=HEAD")
		if err == nil {
			t.Fatal("expected failure when explicit HATCHERY_GO does not exist")
		}
		if _, statErr := os.Stat(markerFile); !os.IsNotExist(statErr) {
			t.Errorf("fallback go should not have been called when explicit HATCHERY_GO was set")
		}
	})

	t.Run("PATH go wins over fallback when HATCHERY_GO is unset", func(t *testing.T) {
		_ = os.Remove(markerFile)
		pathWithGo := buildRestrictedPathWithoutGo(t, filepath.Join(tmp, "bin-with-go"))
		writeRecordedGoStub(t, pathWithGo, "go", markerFile, "path-go")
		stagingDir := filepath.Join(tmp, "staging-path-go")
		lockFile := filepath.Join(tmp, "deploy-path-go.lock")
		systemctlStub := writeSystemctlStub(t, tmp, filepath.Join(tmp, "sys-path-go.log"), 0)

		stdout, stderr, err := runDeploy(t, map[string]string{
			"PATH":                    pathWithGo,
			"HATCHERY_GO":             "",
			"HATCHERY_GO_FALLBACK":    fallbackGo,
			"HATCHERY_SRC_DIR":        srcDir,
			"HATCHERY_STAGING_DIR":    stagingDir,
			"HATCHERY_SYSTEMCTL":      systemctlStub,
			"HATCHERY_LOCK_FILE":      lockFile,
			"HATCHERY_NO_FETCH":       "1",
			"HATCHERY_SETTLE_SECONDS": "0",
		}, "--ref=HEAD")
		if err != nil {
			t.Fatalf("PATH go deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		got, err := os.ReadFile(markerFile)
		if err != nil {
			t.Fatalf("read marker file: %v", err)
		}
		if strings.TrimSpace(string(got)) != "path-go\npath-go" {
			t.Errorf("go invocations = %q, want two path-go calls", string(got))
		}
	})
}

func commitFixturePromptChange(t *testing.T, srcDir, content, msg string) string {
	t.Helper()
	const relPath = "prompts/hello.tmpl"
	writeRepoFile(t, srcDir, relPath, content)
	runGit(t, srcDir, "add", relPath)
	runGit(t, srcDir, "commit", "-m", msg)
	return runGit(t, srcDir, "rev-parse", "HEAD")
}

func TestDeployStagingIdempotentSameSHASkipAndForce(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	stagingPrevDir := filepath.Join(tmp, "staging-prev")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")
	goLog := filepath.Join(tmp, "go.log")

	sha1 := initFixtureRepo(t, srcDir, false)
	goStub := writeRecordedGoStub(t, tmp, "go-stub", goLog, "build")
	systemctlActive := writeSystemctlStub(t, tmp, systemctlLog, 0)
	inactiveDir := filepath.Join(tmp, "inactive-stub")
	if err := os.MkdirAll(inactiveDir, 0o755); err != nil {
		t.Fatalf("mkdir inactive-stub: %v", err)
	}
	systemctlInactive := writeSystemctlStub(t, inactiveDir, filepath.Join(tmp, "systemctl-inactive.log"), 3)

	baseEnv := func(sysBin string) map[string]string {
		return map[string]string{
			"HATCHERY_SRC_DIR":          srcDir,
			"HATCHERY_STAGING_DIR":      stagingDir,
			"HATCHERY_STAGING_PREV_DIR": stagingPrevDir,
			"HATCHERY_GO":               goStub,
			"HATCHERY_SYSTEMCTL":        sysBin,
			"HATCHERY_LOCK_FILE":        lockFile,
			"HATCHERY_NO_FETCH":         "1",
			"HATCHERY_SETTLE_SECONDS":   "0",
		}
	}

	// First deploy builds and restarts.
	stdout, stderr, err := runDeploy(t, baseEnv(systemctlActive), "--ref", sha1)
	if err != nil {
		t.Fatalf("first deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	// Reset logs and re-run at the exact same SHA without --force -> fast-path skip.
	_ = os.Remove(goLog)
	_ = os.Remove(systemctlLog)
	stdout, stderr, err = runDeploy(t, baseEnv(systemctlActive), "--ref", sha1)
	if err != nil {
		t.Fatalf("idempotent re-deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	wantSkip := "Staging already at " + sha1 + "; nothing to deploy"
	if !strings.Contains(stdout, wantSkip) {
		t.Errorf("stdout = %q, want substring %q", stdout, wantSkip)
	}
	if _, statErr := os.Stat(goLog); !os.IsNotExist(statErr) {
		t.Errorf("expected zero go build invocations on idempotent fast-path")
	}
	sysBytes, err := os.ReadFile(systemctlLog)
	if err != nil {
		t.Fatalf("read systemctl log: %v", err)
	}
	if got := strings.TrimSpace(string(sysBytes)); got != "is-active --quiet hatchery-staging.service" {
		t.Errorf("systemctl log on fast-path = %q, want only is-active check", got)
	}

	// Re-run at the exact same SHA with --force -> bypasses fast-path, rebuilds and restarts.
	_ = os.Remove(goLog)
	_ = os.Remove(systemctlLog)
	stdout, stderr, err = runDeploy(t, baseEnv(systemctlActive), "--force", "--ref", sha1)
	if err != nil {
		t.Fatalf("--force re-deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	goBytes, err := os.ReadFile(goLog)
	if err != nil {
		t.Fatalf("read go log after --force: %v", err)
	}
	if got := strings.TrimSpace(string(goBytes)); got != "build\nbuild" {
		t.Errorf("go invocations after --force = %q, want two builds", got)
	}
	sysBytes, err = os.ReadFile(systemctlLog)
	if err != nil {
		t.Fatalf("read systemctl log after --force: %v", err)
	}
	if !strings.Contains(string(sysBytes), "restart hatchery-staging.service") {
		t.Errorf("expected restart on --force, got:\n%s", string(sysBytes))
	}

	// If service is NOT active at the same SHA, fast-path must NOT skip (attempts rebuild + restart).
	_ = os.Remove(goLog)
	_, stderr, err = runDeploy(t, baseEnv(systemctlInactive), "--ref", sha1)
	if err == nil {
		t.Fatal("expected failure when inactive systemctl stub fails post-restart is-active")
	}
	if !strings.Contains(stderr, "rollback-staging.sh") {
		t.Errorf("stderr = %q, want rollback-staging.sh hint", stderr)
	}
	if _, statErr := os.Stat(goLog); statErr != nil {
		t.Errorf("expected go build to run when staging service was inactive: %v", statErr)
	}
}

func TestDeployStagingSnapshotAndUnverifiedProtection(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	stagingPrevDir := filepath.Join(tmp, "staging-prev")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	sha1 := initFixtureRepo(t, srcDir, true)
	sha2 := commitFixturePromptChange(t, srcDir, "prompt-v2\n", "commit v2")
	sha3 := commitFixturePromptChange(t, srcDir, "prompt-v3-broken\n", "commit v3")
	sha4 := commitFixturePromptChange(t, srcDir, "prompt-v4-fixed\n", "commit v4")

	goStub := writeGoBuildStub(t, tmp, "")
	systemctlActive := writeSystemctlStub(t, tmp, systemctlLog, 0)
	failActiveDir := filepath.Join(tmp, "fail-active-stub")
	if err := os.MkdirAll(failActiveDir, 0o755); err != nil {
		t.Fatalf("mkdir fail-active-stub: %v", err)
	}
	systemctlFailActive := writeSystemctlStub(t, failActiveDir, filepath.Join(tmp, "sys-fail.log"), 3)

	envFor := func(sysBin string) map[string]string {
		return map[string]string{
			"HATCHERY_SRC_DIR":          srcDir,
			"HATCHERY_STAGING_DIR":      stagingDir,
			"HATCHERY_STAGING_PREV_DIR": stagingPrevDir,
			"HATCHERY_GO":               goStub,
			"HATCHERY_SYSTEMCTL":        sysBin,
			"HATCHERY_LOCK_FILE":        lockFile,
			"HATCHERY_NO_FETCH":         "1",
			"HATCHERY_SETTLE_SECONDS":   "0",
		}
	}

	// 1. Deploy sha1 (first-time deploy: no prior staging to snapshot).
	if stdout, stderr, err := runDeploy(t, envFor(systemctlActive), "--ref", sha1); err != nil {
		t.Fatalf("deploy sha1 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if _, err := os.Stat(stagingPrevDir); !os.IsNotExist(err) {
		t.Errorf("expected stagingPrevDir not to exist after first deploy, stat err=%v", err)
	}
	// Seed a runtime evals cache inside staging to verify snapshot excludes runtime caches.
	writeRepoFile(t, stagingDir, "evals/.venv/runtime.txt", "do-not-snapshot\n")

	// 2. Deploy sha2 -> snapshots sha1 into stagingPrevDir and clears .deploy-unverified.
	if stdout, stderr, err := runDeploy(t, envFor(systemctlActive), "--ref", sha2); err != nil {
		t.Fatalf("deploy sha2 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	prevVer, err := os.ReadFile(filepath.Join(stagingPrevDir, "VERSION"))
	if err != nil {
		t.Fatalf("read prev VERSION after sha2: %v", err)
	}
	if !strings.HasPrefix(string(prevVer), sha1+" ") {
		t.Errorf("prev VERSION = %q, want prefix %q", string(prevVer), sha1+" ")
	}
	if _, err := os.Stat(filepath.Join(stagingPrevDir, ".deploy-unverified")); !os.IsNotExist(err) {
		t.Errorf("expected .deploy-unverified to be removed after healthy deploy, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingPrevDir, "evals", ".venv")); !os.IsNotExist(err) {
		t.Errorf("expected runtime evals/.venv to be excluded from snapshot, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "evals", ".venv", "runtime.txt")); err != nil {
		t.Errorf("expected live staging evals/.venv/runtime.txt to be preserved: %v", err)
	}

	// 3. Deploy sha3 with failing is-active -> snapshots sha2, leaves .deploy-unverified intact, prints rollback hint.
	_, stderr, err := runDeploy(t, envFor(systemctlFailActive), "--ref", sha3)
	if err == nil {
		t.Fatal("expected sha3 deploy to fail when is-active fails")
	}
	if !strings.Contains(stderr, "deploy/rollback-staging.sh") || !strings.Contains(stderr, stagingPrevDir) {
		t.Errorf("stderr = %q, want rollback hint with %s", stderr, stagingPrevDir)
	}
	prevVer, err = os.ReadFile(filepath.Join(stagingPrevDir, "VERSION"))
	if err != nil {
		t.Fatalf("read prev VERSION after failed sha3: %v", err)
	}
	if !strings.HasPrefix(string(prevVer), sha2+" ") {
		t.Errorf("prev VERSION = %q, want known-good %q", string(prevVer), sha2+" ")
	}
	if _, err := os.Stat(filepath.Join(stagingPrevDir, ".deploy-unverified")); err != nil {
		t.Errorf("expected .deploy-unverified to remain intact after failed deploy: %v", err)
	}

	// 4. Deploy sha4 (healthy) while .deploy-unverified exists -> MUST preserve known-good sha2 in prev, then clear marker.
	stdout, stderr, err := runDeploy(t, envFor(systemctlActive), "--ref", sha4)
	if err != nil {
		t.Fatalf("deploy sha4 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if !strings.Contains(stderr, "preserving existing rollback snapshot") {
		t.Errorf("expected warning preserving rollback snapshot in stderr, got:\n%s", stderr)
	}
	prevVer, err = os.ReadFile(filepath.Join(stagingPrevDir, "VERSION"))
	if err != nil {
		t.Fatalf("read prev VERSION after sha4: %v", err)
	}
	if !strings.HasPrefix(string(prevVer), sha2+" ") {
		t.Errorf("prev VERSION = %q, want preserved known-good %q (must not overwrite with broken sha3)", string(prevVer), sha2+" ")
	}
	if _, err := os.Stat(filepath.Join(stagingPrevDir, ".deploy-unverified")); !os.IsNotExist(err) {
		t.Errorf("expected .deploy-unverified to be cleared once sha4 became active, stat err=%v", err)
	}
	curVer, err := os.ReadFile(filepath.Join(stagingDir, "VERSION"))
	if err != nil {
		t.Fatalf("read staging VERSION after sha4: %v", err)
	}
	if !strings.HasPrefix(string(curVer), sha4+" ") {
		t.Errorf("staging VERSION = %q, want prefix %q", string(curVer), sha4+" ")
	}
}

func TestDeployStagingClearsRolledBackSHA(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	stagingPrevDir := filepath.Join(tmp, "staging-prev")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	sha1 := initFixtureRepo(t, srcDir, false)
	sha2 := commitFixturePromptChange(t, srcDir, "prompt-v2\n", "commit v2")
	sha3 := commitFixturePromptChange(t, srcDir, "prompt-v3\n", "commit v3")

	goStub := writeGoBuildStub(t, tmp, "")
	systemctlActive := writeSystemctlStub(t, tmp, systemctlLog, 0)

	env := map[string]string{
		"HATCHERY_SRC_DIR":          srcDir,
		"HATCHERY_STAGING_DIR":      stagingDir,
		"HATCHERY_STAGING_PREV_DIR": stagingPrevDir,
		"HATCHERY_GO":               goStub,
		"HATCHERY_SYSTEMCTL":        systemctlActive,
		"HATCHERY_LOCK_FILE":        lockFile,
		"HATCHERY_NO_FETCH":         "1",
		"HATCHERY_SETTLE_SECONDS":   "0",
	}

	// Deploy sha1, then pin sha2 as rolled back.
	if stdout, stderr, err := runDeploy(t, env, "--ref", sha1); err != nil {
		t.Fatalf("deploy sha1 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	pinPath := filepath.Join(stagingDir, ".rolled-back-sha")
	writeRepoFile(t, stagingDir, ".rolled-back-sha", sha2+"\n")

	// Deploying newer sha3 clears .rolled-back-sha (pinned sha2 != sha3).
	if stdout, stderr, err := runDeploy(t, env, "--ref", sha3); err != nil {
		t.Fatalf("deploy sha3 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if _, err := os.Stat(pinPath); !os.IsNotExist(err) {
		t.Errorf("expected .rolled-back-sha to be removed when deploying newer sha3, stat err=%v", err)
	}

	// Re-pin sha3 and re-deploy sha3 with --force -> clears .rolled-back-sha.
	writeRepoFile(t, stagingDir, ".rolled-back-sha", sha3+"\n")
	if stdout, stderr, err := runDeploy(t, env, "--force", "--ref", sha3); err != nil {
		t.Fatalf("--force deploy sha3 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if _, err := os.Stat(pinPath); !os.IsNotExist(err) {
		t.Errorf("expected .rolled-back-sha to be removed on --force, stat err=%v", err)
	}

	// Re-pin sha2 while currently on sha3, and deploy sha2 WITHOUT --force -> keeps .rolled-back-sha.
	writeRepoFile(t, stagingDir, ".rolled-back-sha", sha2+"\n")
	if stdout, stderr, err := runDeploy(t, env, "--ref", sha2); err != nil {
		t.Fatalf("deploy sha2 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if _, err := os.Stat(pinPath); err != nil {
		t.Errorf("expected .rolled-back-sha matching deployed sha without --force to remain, stat err=%v", err)
	}
}

func TestDeployStagingSyncFailureAbortsWithRollbackHint(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	stagingPrevDir := filepath.Join(tmp, "staging-prev")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	sha1 := initFixtureRepo(t, srcDir, false)
	sha2 := commitFixturePromptChange(t, srcDir, "prompt-v2\n", "commit v2")
	goStub := writeGoBuildStub(t, tmp, "")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	baseEnv := map[string]string{
		"HATCHERY_SRC_DIR":          srcDir,
		"HATCHERY_STAGING_DIR":      stagingDir,
		"HATCHERY_STAGING_PREV_DIR": stagingPrevDir,
		"HATCHERY_GO":               goStub,
		"HATCHERY_SYSTEMCTL":        systemctlStub,
		"HATCHERY_LOCK_FILE":        lockFile,
		"HATCHERY_NO_FETCH":         "1",
		"HATCHERY_SETTLE_SECONDS":   "0",
	}

	// First deploy establishes a valid known-good staging installation.
	if stdout, stderr, err := runDeploy(t, baseEnv, "--ref", sha1); err != nil {
		t.Fatalf("deploy sha1 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	// Build a PATH where rsync fails when syncing into stagingDir/prompts (after snapshot succeeds).
	fakeBinDir := filepath.Join(tmp, "fake-bin")
	if err := os.MkdirAll(fakeBinDir, 0o755); err != nil {
		t.Fatalf("mkdir fake-bin: %v", err)
	}
	realRsync, err := exec.LookPath("rsync")
	if err != nil {
		t.Skip("rsync not installed in environment")
	}
	failingRsyncBody := `dst="${!#}"
if [[ "$dst" == ` + shellQuote(filepath.Join(stagingDir, "prompts")) + `* ]]; then
  echo "simulated rsync failure" >&2
  exit 23
fi
exec ` + shellQuote(realRsync) + ` "$@"
`
	writeStubScript(t, fakeBinDir, "rsync", failingRsyncBody)

	_ = os.Remove(systemctlLog)
	failEnv := make(map[string]string, len(baseEnv)+1)
	maps.Copy(failEnv, baseEnv)
	failEnv["PATH"] = fakeBinDir + string(os.PathListSeparator) + os.Getenv("PATH")

	_, stderr, err := runDeploy(t, failEnv, "--ref", sha2)
	if err == nil {
		t.Fatal("expected non-zero exit when rsync fails during prompts sync")
	}
	if !strings.Contains(stderr, "failed to sync prompts/") {
		t.Errorf("stderr = %q, want sync failure message", stderr)
	}
	if !strings.Contains(stderr, "deploy/rollback-staging.sh") {
		t.Errorf("stderr = %q, want rollback-staging.sh hint", stderr)
	}
	if _, statErr := os.Stat(filepath.Join(stagingPrevDir, ".deploy-unverified")); statErr != nil {
		t.Errorf("expected .deploy-unverified to remain intact after sync failure: %v", statErr)
	}
	if _, statErr := os.Stat(systemctlLog); !os.IsNotExist(statErr) {
		t.Errorf("expected zero systemctl restart calls after prompts sync failure")
	}
}

func TestDeployStagingPacksSyncAndRollbackSnapshot(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	stagingPrevDir := filepath.Join(tmp, "staging-prev")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	shaNoPacks := initFixtureRepo(t, srcDir, false)
	goStub := writeGoBuildStub(t, tmp, "")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	env := map[string]string{
		"HATCHERY_SRC_DIR":          srcDir,
		"HATCHERY_STAGING_DIR":      stagingDir,
		"HATCHERY_STAGING_PREV_DIR": stagingPrevDir,
		"HATCHERY_GO":               goStub,
		"HATCHERY_SYSTEMCTL":        systemctlStub,
		"HATCHERY_LOCK_FILE":        lockFile,
		"HATCHERY_NO_FETCH":         "1",
		"HATCHERY_SETTLE_SECONDS":   "0",
	}

	// 1. Deploy commit without packs/: must succeed and not create staging/packs/.
	if stdout, stderr, err := runDeploy(t, env, "--ref", shaNoPacks); err != nil {
		t.Fatalf("deploy without packs failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "packs")); !os.IsNotExist(err) {
		t.Fatalf("expected staging/packs absent when commit lacks packs/, stat err=%v", err)
	}

	// 2. Add packs/ v1 and verify --dry-run reports packs_sync and real deploy syncs packs/.
	writeRepoFile(t, srcDir, "packs/ios/pack.yaml", "name: ios\nversion: v1\n")
	writeRepoFile(t, srcDir, "packs/ios/prompts/apply.tmpl", "ios apply v1\n")
	runGit(t, srcDir, "add", "packs")
	runGit(t, srcDir, "commit", "-m", "add packs v1")
	shaPacksV1 := runGit(t, srcDir, "rev-parse", "HEAD")

	dryOut, dryErr, err := runDeploy(t, env, "--dry-run", "--ref", shaPacksV1)
	if err != nil {
		t.Fatalf("--dry-run with packs failed: %v\nstdout:\n%s\nstderr:\n%s", err, dryOut, dryErr)
	}
	if !strings.Contains(dryOut, "packs_sync:") || !strings.Contains(dryOut, filepath.Join(stagingDir, "packs/")) {
		t.Errorf("--dry-run stdout missing packs_sync plan:\n%s", dryOut)
	}

	writeRepoFile(t, stagingDir, "packs/stale.yaml", "stale\n")
	if stdout, stderr, err := runDeploy(t, env, "--ref", shaPacksV1); err != nil {
		t.Fatalf("deploy packs v1 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if got, err := os.ReadFile(filepath.Join(stagingDir, "packs", "ios", "pack.yaml")); err != nil || string(got) != "name: ios\nversion: v1\n" {
		t.Errorf("staging/packs/ios/pack.yaml = %q (err=%v)", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "packs", "stale.yaml")); !os.IsNotExist(err) {
		t.Errorf("expected stale packs/stale.yaml deleted during deploy, stat err=%v", err)
	}

	// 3. Update packs/ to v2 and deploy -> stagingPrevDir must preserve packs/ v1 snapshot.
	writeRepoFile(t, srcDir, "packs/ios/pack.yaml", "name: ios\nversion: v2\n")
	writeRepoFile(t, srcDir, "packs/default/pack.yaml", "name: default\nversion: v2\n")
	runGit(t, srcDir, "add", "packs")
	runGit(t, srcDir, "commit", "-m", "update packs v2")
	shaPacksV2 := runGit(t, srcDir, "rev-parse", "HEAD")

	if stdout, stderr, err := runDeploy(t, env, "--ref", shaPacksV2); err != nil {
		t.Fatalf("deploy packs v2 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if got, err := os.ReadFile(filepath.Join(stagingDir, "packs", "ios", "pack.yaml")); err != nil || string(got) != "name: ios\nversion: v2\n" {
		t.Errorf("staging/packs/ios/pack.yaml = %q (err=%v)", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(stagingDir, "packs", "default", "pack.yaml")); err != nil || string(got) != "name: default\nversion: v2\n" {
		t.Errorf("staging/packs/default/pack.yaml = %q (err=%v)", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(stagingPrevDir, "packs", "ios", "pack.yaml")); err != nil || string(got) != "name: ios\nversion: v1\n" {
		t.Errorf("staging-prev/packs/ios/pack.yaml = %q (err=%v), want v1 snapshot", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(stagingPrevDir, "packs", "default", "pack.yaml")); !os.IsNotExist(err) {
		t.Errorf("expected staging-prev/packs not to contain v2-only default/pack.yaml, stat err=%v", err)
	}

	// 4. Verify hatchery-staging.service exports HATCHERY_PACKS_DIR=/opt/hatchery-staging/packs.
	unitBytes, err := os.ReadFile("hatchery-staging.service")
	if err != nil {
		t.Fatalf("read hatchery-staging.service: %v", err)
	}
	if !strings.Contains(string(unitBytes), "Environment=HATCHERY_PACKS_DIR=/opt/hatchery-staging/packs") {
		t.Errorf("hatchery-staging.service missing Environment=HATCHERY_PACKS_DIR=/opt/hatchery-staging/packs")
	}
}

func TestDeployStagingEnsuresEvalBaseImageBeforeSwap(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "staging")
	stagingPrevDir := filepath.Join(tmp, "staging-prev")
	lockFile := filepath.Join(tmp, "deploy.lock")
	sysLog := filepath.Join(tmp, "systemctl.log")
	evalLog := filepath.Join(tmp, "eval-base.log")

	initFixtureRepo(t, srcDir, true)
	writeRepoFile(t, srcDir, "evals/docker/Dockerfile.eval-base", "FROM golang:1.26-bookworm\n")
	runGit(t, srcDir, "add", "evals/docker/Dockerfile.eval-base")
	runGit(t, srcDir, "commit", "-m", "add Dockerfile.eval-base")
	sha := runGit(t, srcDir, "rev-parse", "HEAD")

	systemctlStub := writeSystemctlStub(t, tmp, sysLog, 0)
	goStub := writeGoBuildStub(t, tmp, "")
	evalStub := writeStubScript(t, tmp, "eval-base-stub", `printf '%s\n' "$*" >> `+shellQuote(evalLog)+`
if [[ "${EVAL_BASE_SHOULD_FAIL:-0}" == "1" ]]; then
  echo "simulated eval-base build failure" >&2
  exit 1
fi
`)

	env := map[string]string{
		"HATCHERY_SRC_DIR":          srcDir,
		"HATCHERY_STAGING_DIR":      stagingDir,
		"HATCHERY_STAGING_PREV_DIR": stagingPrevDir,
		"HATCHERY_SYSTEMCTL":        systemctlStub,
		"HATCHERY_GO":               goStub,
		"HATCHERY_LOCK_FILE":        lockFile,
		"HATCHERY_NO_FETCH":         "1",
		"HATCHERY_SETTLE_SECONDS":   "0",
		"HATCHERY_EVAL_BASE_SCRIPT": evalStub,
	}

	// 1. --dry-run prints eval_base_image plan and does not invoke helper.
	dryOut, dryErr, err := runDeploy(t, env, "--dry-run", "--ref", sha)
	if err != nil {
		t.Fatalf("--dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, dryOut, dryErr)
	}
	if !strings.Contains(dryOut, "eval_base_image:") || !strings.Contains(dryOut, evalStub) {
		t.Fatalf("--dry-run missing eval_base_image plan:\n%s", dryOut)
	}
	if _, err := os.Stat(evalLog); !os.IsNotExist(err) {
		t.Fatalf("expected --dry-run not to invoke eval-base helper")
	}

	// 2. Failing eval-base build aborts BEFORE mutating live Staging or restarting service.
	failEnv := maps.Clone(env)
	failEnv["EVAL_BASE_SHOULD_FAIL"] = "1"
	if _, stderr, err := runDeploy(t, failEnv, "--ref", sha); err == nil {
		t.Fatalf("expected deploy failure when eval-base helper fails")
	} else if !strings.Contains(stderr, "failed to ensure Harbor eval base image") {
		t.Fatalf("unexpected stderr on eval-base failure: %s", stderr)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "VERSION")); !os.IsNotExist(err) {
		t.Fatalf("expected staging VERSION untouched when eval-base helper fails")
	}
	if _, err := os.Stat(sysLog); !os.IsNotExist(err) {
		t.Fatalf("expected systemctl not invoked when eval-base helper fails")
	}

	// 3. Normal deploy runs eval-base helper with --evals-dir <worktree>/evals and succeeds.
	if err := os.Remove(evalLog); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr, err := runDeploy(t, env, "--ref", sha); err != nil {
		t.Fatalf("deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	gotEvalArgs, err := os.ReadFile(evalLog)
	if err != nil {
		t.Fatalf("read eval-base.log: %v", err)
	}
	if !strings.Contains(string(gotEvalArgs), "--evals-dir ") || !strings.Contains(string(gotEvalArgs), "/evals") {
		t.Fatalf("unexpected eval-base helper args: %q", string(gotEvalArgs))
	}

	// 4. HATCHERY_SKIP_EVAL_BASE=1 skips invoking the helper on --force redeploy.
	if err := os.Remove(evalLog); err != nil {
		t.Fatal(err)
	}
	skipEnv := maps.Clone(env)
	skipEnv["HATCHERY_SKIP_EVAL_BASE"] = "1"
	if stdout, stderr, err := runDeploy(t, skipEnv, "--force", "--ref", sha); err != nil {
		t.Fatalf("deploy with HATCHERY_SKIP_EVAL_BASE=1 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if _, err := os.Stat(evalLog); !os.IsNotExist(err) {
		t.Fatalf("expected eval-base helper skipped when HATCHERY_SKIP_EVAL_BASE=1")
	}
}
