package deploy_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func ensureEvalBaseScriptPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("ensure-eval-base.sh")
	if err != nil {
		t.Fatalf("resolve ensure-eval-base.sh: %v", err)
	}
	return p
}

func runEnsureEvalBase(t *testing.T, env map[string]string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command(ensureEvalBaseScriptPath(t), args...)
	cmd.Env = append([]string{}, os.Environ()...)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func makeFixtureEvalsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeRepoFile(t, dir, "docker/Dockerfile.eval-base", strings.Join([]string{
		"FROM golang:1.26-bookworm",
		"COPY --from=builder /bin/tool /usr/local/bin/tool",
		"COPY --chown=hatchery:hatchery hatchery_evals/__init__.py /opt/hatchery-evals/hatchery_evals/__init__.py",
		"COPY hatchery_evals/verifiers.py /opt/hatchery-evals/hatchery_evals/verifiers.py",
		"USER hatchery",
	}, "\n")+"\n")
	writeRepoFile(t, dir, "hatchery_evals/__init__.py", "# init\n")
	writeRepoFile(t, dir, "hatchery_evals/verifiers.py", "VERSION = 1\n")
	return dir
}

func writeDockerStub(t *testing.T, dir, stateDir, logFile string) string {
	t.Helper()
	body := `
STATE_DIR=` + shellQuote(stateDir) + `
LOG_FILE=` + shellQuote(logFile) + `
printf '%s\n' "$*" >> "$LOG_FILE"

cmd="${1:-}"
shift || true
case "$cmd" in
  image)
    sub="${1:-}"
    shift || true
    if [[ "$sub" != "inspect" ]]; then exit 1; fi
    fmt=""
    if [[ "${1:-}" == "-f" ]]; then
      fmt="$2"
      shift 2
    fi
    if [[ ! -f "$STATE_DIR/image_id" ]]; then
      exit 1
    fi
    case "$fmt" in
      "")
        exit 0
        ;;
      *"hatchery.eval.inputs_sha256"*)
        if [[ -f "$STATE_DIR/inputs_sha" ]]; then
          cat "$STATE_DIR/inputs_sha"
        else
          printf '<no value>\n'
        fi
        exit 0
        ;;
      "{{.Id}}")
        cat "$STATE_DIR/image_id"
        exit 0
        ;;
      *)
        exit 1
        ;;
    esac
    ;;
  build)
    inputs_sha=""
    while [[ $# -gt 0 ]]; do
      if [[ "$1" == "--label" ]]; then
        lbl="$2"
        if [[ "$lbl" == hatchery.eval.inputs_sha256=* ]]; then
          inputs_sha="${lbl#hatchery.eval.inputs_sha256=}"
        fi
        shift 2
      else
        shift
      fi
    done
    count=0
    if [[ -f "$STATE_DIR/build_count" ]]; then
      count="$(cat "$STATE_DIR/build_count")"
    fi
    count=$(( count + 1 ))
    printf '%s\n' "$count" > "$STATE_DIR/build_count"
    printf 'sha256:img-%s\n' "$count" > "$STATE_DIR/image_id"
    printf '%s\n' "$inputs_sha" > "$STATE_DIR/inputs_sha"
    exit 0
    ;;
  container)
    sub="${1:-}"
    shift || true
    if [[ "$sub" != "inspect" ]]; then exit 1; fi
    if [[ "${1:-}" == "-f" ]]; then
      shift 2
    fi
    if [[ -f "$STATE_DIR/anchor_image" ]]; then
      cat "$STATE_DIR/anchor_image"
      exit 0
    fi
    exit 1
    ;;
  rm)
    rm -f "$STATE_DIR/anchor_image"
    exit 0
    ;;
  create)
    cp "$STATE_DIR/image_id" "$STATE_DIR/anchor_image"
    exit 0
    ;;
  *)
    echo "unexpected docker command: $cmd $*" >&2
    exit 1
    ;;
esac
`
	return writeStubScript(t, dir, "docker-stub", body)
}

func TestEnsureEvalBaseAutoRebuildsOnInputChanges(t *testing.T) {
	evalsDir := makeFixtureEvalsDir(t)
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "docker-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(tmp, "docker.log")
	dockerStub := writeDockerStub(t, tmp, stateDir, logFile)
	env := map[string]string{
		"HATCHERY_DOCKER": dockerStub,
	}

	// 1. Missing image triggers initial build + anchor with inputs_sha256 label.
	stdout, stderr, err := runEnsureEvalBase(t, env, "--evals-dir", evalsDir)
	if err != nil {
		t.Fatalf("initial ensure-eval-base failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "image not found locally") || !strings.Contains(stdout, "Anchored hatchery-eval-base:go1.26") {
		t.Fatalf("unexpected initial stdout:\n%s", stdout)
	}
	wantSHA, stderr, err := runEnsureEvalBase(t, env, "--print-inputs-sha", "--evals-dir", evalsDir)
	if err != nil {
		t.Fatalf("--print-inputs-sha failed: %v\nstderr: %s", err, stderr)
	}
	wantSHA = strings.TrimSpace(wantSHA)
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(wantSHA) {
		t.Fatalf("expected 64-hex sha256, got %q", wantSHA)
	}
	recordedSHA, err := os.ReadFile(filepath.Join(stateDir, "inputs_sha"))
	if err != nil {
		t.Fatalf("read recorded inputs_sha: %v", err)
	}
	if strings.TrimSpace(string(recordedSHA)) != wantSHA {
		t.Fatalf("docker build label inputs_sha=%q, want %q", strings.TrimSpace(string(recordedSHA)), wantSHA)
	}

	// 2. Re-running with identical inputs is a fast no-op (no second build).
	stdout, stderr, err = runEnsureEvalBase(t, env, "--evals-dir", evalsDir)
	if err != nil {
		t.Fatalf("second ensure-eval-base failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "is up to date") {
		t.Fatalf("expected up-to-date message, got:\n%s", stdout)
	}
	buildCount, _ := os.ReadFile(filepath.Join(stateDir, "build_count"))
	if strings.TrimSpace(string(buildCount)) != "1" {
		t.Fatalf("expected build_count=1 after no-op, got %q", strings.TrimSpace(string(buildCount)))
	}

	// 3. Changing a COPYed Python input file automatically triggers rebuild & anchor refresh.
	writeRepoFile(t, evalsDir, "hatchery_evals/verifiers.py", "VERSION = 2\n")
	stdout, stderr, err = runEnsureEvalBase(t, env, "--evals-dir", evalsDir)
	if err != nil {
		t.Fatalf("rebuild after COPY input change failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "build inputs changed") || !strings.Contains(stdout, "Anchored hatchery-eval-base:go1.26") {
		t.Fatalf("expected automatic rebuild and anchor refresh, got:\n%s", stdout)
	}
	buildCount, _ = os.ReadFile(filepath.Join(stateDir, "build_count"))
	if strings.TrimSpace(string(buildCount)) != "2" {
		t.Fatalf("expected build_count=2 after input change, got %q", strings.TrimSpace(string(buildCount)))
	}

	// 4. Legacy unlabeled image (<no value>) triggers automatic rebuild.
	if err := os.Remove(filepath.Join(stateDir, "inputs_sha")); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = runEnsureEvalBase(t, env, "--evals-dir", evalsDir)
	if err != nil {
		t.Fatalf("rebuild for unlabeled image failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "image=<unlabeled>") {
		t.Fatalf("expected <unlabeled> rebuild reason, got:\n%s", stdout)
	}
	buildCount, _ = os.ReadFile(filepath.Join(stateDir, "build_count"))
	if strings.TrimSpace(string(buildCount)) != "3" {
		t.Fatalf("expected build_count=3 after unlabeled rebuild, got %q", strings.TrimSpace(string(buildCount)))
	}

	// 5. Explicit --rebuild forces rebuild even when inputs match.
	stdout, stderr, err = runEnsureEvalBase(t, env, "--rebuild", "--evals-dir", evalsDir)
	if err != nil {
		t.Fatalf("explicit --rebuild failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "--rebuild requested") {
		t.Fatalf("expected --rebuild requested message, got:\n%s", stdout)
	}
	buildCount, _ = os.ReadFile(filepath.Join(stateDir, "build_count"))
	if strings.TrimSpace(string(buildCount)) != "4" {
		t.Fatalf("expected build_count=4 after --rebuild, got %q", strings.TrimSpace(string(buildCount)))
	}
}

func TestEnsureEvalBaseRealEvalsDirPrintInputsSHA(t *testing.T) {
	realEvals, err := filepath.Abs("../evals")
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runEnsureEvalBase(t, nil, "--print-inputs-sha", "--evals-dir", realEvals)
	if err != nil {
		t.Fatalf("ensure-eval-base.sh --print-inputs-sha on ../evals failed: %v\nstderr: %s", err, stderr)
	}
	sha := strings.TrimSpace(stdout)
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(sha) {
		t.Fatalf("expected 64-hex sha256 for ../evals, got %q", sha)
	}
}
