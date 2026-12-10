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
			for _, want := range []string{"Usage:", "--ref", "--dry-run"} {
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
	lockFile := filepath.Join(tmp, "locks", "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	sha := initFixtureRepo(t, srcDir, true)
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	stdout, stderr, err := runDeploy(t, map[string]string{
		"HATCHERY_SRC_DIR":     srcDir,
		"HATCHERY_STAGING_DIR": stagingDir,
		"HATCHERY_SYSTEMCTL":   systemctlStub,
		"HATCHERY_LOCK_FILE":   lockFile,
		"HATCHERY_NO_FETCH":    "1",
	}, "--dry-run", "--ref=HEAD")
	if err != nil {
		t.Fatalf("--dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	expectedFragments := []string{
		sha,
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
			"HATCHERY_SRC_DIR":        srcDir,
			"HATCHERY_STAGING_DIR":    staging,
			"HATCHERY_GO":             goBin,
			"HATCHERY_SYSTEMCTL":      systemctlStub,
			"HATCHERY_LOCK_FILE":      lockFile,
			"HATCHERY_NO_FETCH":       "1",
			"HATCHERY_SETTLE_SECONDS": "0",
		}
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
