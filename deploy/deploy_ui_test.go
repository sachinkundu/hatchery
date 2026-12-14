package deploy_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func deployUIScriptPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("deploy-ui.sh")
	if err != nil {
		t.Fatalf("resolve deploy-ui.sh: %v", err)
	}
	return path
}

func assertSystemctlLogUIOnly(t *testing.T, logPath string, wantCalls []string) {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read systemctl log %s: %v", logPath, err)
	}
	logText := string(raw)
	for _, forbidden := range []string{
		"hatchery.service",
		"hatchery-staging.service",
		"hatchery-linear.service",
	} {
		if strings.Contains(logText, forbidden) {
			t.Errorf("systemctl log must never touch %s:\n%s", forbidden, logText)
		}
	}
	gotCalls := strings.Split(strings.TrimSpace(logText), "\n")
	if !slices.Equal(gotCalls, wantCalls) {
		t.Errorf("systemctl calls = %v, want %v", gotCalls, wantCalls)
	}
}

func assertNoLeftoverUISwapFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".next") || strings.HasSuffix(name, ".tmp") {
			t.Errorf("unexpected leftover deploy artifact in %s: %s", dir, name)
		}
	}
}

func TestHatcheryUIServiceHardeningAndCredentialBoundary(t *testing.T) {
	raw, err := os.ReadFile("hatchery-ui.service")
	if err != nil {
		t.Fatalf("read hatchery-ui.service: %v", err)
	}
	content := string(raw)

	requiredLines := []string{
		"DynamicUser=yes",
		"StateDirectory=hatchery-config",
		"StateDirectoryMode=0755",
		"UMask=0022",
		"WorkingDirectory=/opt/hatchery",
		"Environment=HATCHERY_UI_LISTEN=127.0.0.1:8110",
		"Environment=HATCHERY_MODELS_FILE=/var/lib/hatchery-config/models.json",
		"ExecStart=/opt/hatchery/hatchery-ui",
	}

	seen := make(map[string]bool)
	var loadCreds []string
	hasAdmins := false
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		seen[trimmed] = true
		if val, ok := strings.CutPrefix(trimmed, "LoadCredential="); ok {
			loadCreds = append(loadCreds, val)
		}
		if val, ok := strings.CutPrefix(trimmed, "Environment=HATCHERY_UI_ADMINS="); ok && strings.TrimSpace(val) != "" {
			hasAdmins = true
		}
	}

	for _, req := range requiredLines {
		if !seen[req] {
			t.Errorf("hatchery-ui.service missing required directive %q", req)
		}
	}
	if !hasAdmins {
		t.Errorf("hatchery-ui.service missing non-empty Environment=HATCHERY_UI_ADMINS= directive")
	}

	wantCreds := []string{
		"hatchet-token:/etc/hatchery/hatchet-token",
		"hatchet-staging-token:/etc/hatchery/hatchet-staging-token",
		"projects.json:/etc/hatchery/projects.json",
		"projects-staging.json:/etc/hatchery/projects-staging.json",
	}
	if !slices.Equal(loadCreds, wantCreds) {
		t.Errorf("LoadCredential list = %v, want exact %v", loadCreds, wantCreds)
	}

	forbiddenSecrets := []string{
		"agy-oauth-token",
		"melious-api-key",
		"exa-api-key",
		"mobbin-oauth-token",
		"forgejo-token",
		"forgejo-webhook-secret",
		"github-app-private-key",
		"github-webhook-secret",
		"linear-client-secret",
		"linear-webhook-secret",
		"langfuse-secret-key",
	}
	for _, secret := range forbiddenSecrets {
		if strings.Contains(content, secret) {
			t.Errorf("hatchery-ui.service must not reference forbidden secret %q", secret)
		}
	}

	scriptBytes, err := os.ReadFile(deployUIScriptPath(t))
	if err != nil {
		t.Fatalf("read deploy-ui.sh: %v", err)
	}
	scriptText := string(scriptBytes)
	if strings.Contains(scriptText, "hatchery-config") || strings.Contains(scriptText, "models.json") {
		t.Errorf("deploy-ui.sh must never reference hatchery-config or models.json")
	}
}

func TestDeployUIScript_AtomicSwapHealthzAndZeroDrainIsolation(t *testing.T) {
	tmp := t.TempDir()
	prodDir := filepath.Join(tmp, "opt-hatchery")
	srcDir := filepath.Join(prodDir, "src")
	configDir := filepath.Join(tmp, "var-lib-hatchery-config")
	lockFile := filepath.Join(tmp, "locks", "ui-deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	sha := initFixtureRepo(t, srcDir, false)
	goStub := writeGoBuildStub(t, tmp, "")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	// Seed sibling models.json and production worker canaries that must stay untouched.
	modelsPath := filepath.Join(configDir, "models.json")
	writeBinaryFile(t, modelsPath, []byte(`{"version":3,"active_profile":"melious-reviews"}`+"\n"), 0o644)
	workerCanary := filepath.Join(prodDir, "hatchery")
	linearCanary := filepath.Join(prodDir, "hatchery-linear")
	workerVerCanary := filepath.Join(prodDir, "VERSION")
	writeBinaryFile(t, workerCanary, []byte("prod-worker-sentinel\n"), 0o755)
	writeBinaryFile(t, linearCanary, []byte("prod-linear-sentinel\n"), 0o755)
	writeBinaryFile(t, workerVerCanary, []byte("prod-version-sentinel\n"), 0o644)
	beforeCanaries := snapshotFiles(t, []string{modelsPath, workerCanary, linearCanary, workerVerCanary})

	var healthzHits atomic.Int32
	healthzSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		healthzHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer healthzSrv.Close()

	env := map[string]string{
		"HATCHERY_SRC_DIR":            srcDir,
		"HATCHERY_PROD_DIR":           prodDir,
		"HATCHERY_GO":                 goStub,
		"HATCHERY_SYSTEMCTL":          systemctlStub,
		"HATCHERY_UI_LOCK_FILE":       lockFile,
		"HATCHERY_NO_FETCH":           "1",
		"HATCHERY_UI_HEALTHZ_URL":     healthzSrv.URL + "/healthz",
		"HATCHERY_UI_HEALTHZ_TIMEOUT": "5",
		"HATCHERY_SETTLE_SECONDS":     "0",
	}

	// Phase 1: --dry-run must not mutate files, create locks, hit healthz, or call systemctl.
	dryOut, dryErr, err := runScript(t, deployUIScriptPath(t), env, "--dry-run", "--ref=HEAD")
	if err != nil {
		t.Fatalf("--dry-run failed: %v\nstdout:\n%s\nstderr:\n%s", err, dryOut, dryErr)
	}
	for _, want := range []string{sha, "hatchery-ui.next", "UI_VERSION.next", "hatchery-ui.service", healthzSrv.URL + "/healthz"} {
		if !strings.Contains(dryOut, want) {
			t.Errorf("--dry-run stdout missing %q:\n%s", want, dryOut)
		}
	}
	for _, absent := range []string{filepath.Join(prodDir, "hatchery-ui"), filepath.Join(prodDir, "UI_VERSION"), systemctlLog, lockFile, lockFile + ".d"} {
		if _, statErr := os.Stat(absent); !os.IsNotExist(statErr) {
			t.Errorf("expected %s not to exist after --dry-run, stat err=%v", absent, statErr)
		}
	}
	if got := healthzHits.Load(); got != 0 {
		t.Errorf("expected 0 healthz calls during --dry-run, got %d", got)
	}
	assertFilesUnchanged(t, beforeCanaries)

	// Phase 2: real deploy atomically swaps binary + UI_VERSION, restarts ONLY hatchery-ui.service, and checks /healthz.
	stdout, stderr, err := runScript(t, deployUIScriptPath(t), env, "--ref", "HEAD")
	if err != nil {
		t.Fatalf("deploy-ui.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	uiBin := filepath.Join(prodDir, "hatchery-ui")
	info, err := os.Stat(uiBin)
	if err != nil {
		t.Fatalf("stat %s: %v", uiBin, err)
	}
	if gotMode := info.Mode().Perm(); gotMode != 0o755 {
		t.Errorf("hatchery-ui mode = %04o, want 0755", gotMode)
	}
	out, err := exec.Command(uiBin).CombinedOutput()
	if err != nil {
		t.Fatalf("exec %s: %v\n%s", uiBin, err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "stub:./cmd/hatchery-ui" {
		t.Errorf("hatchery-ui output = %q, want %q", got, "stub:./cmd/hatchery-ui")
	}

	verPath := filepath.Join(prodDir, "UI_VERSION")
	vInfo, err := os.Stat(verPath)
	if err != nil {
		t.Fatalf("stat UI_VERSION: %v", err)
	}
	if gotMode := vInfo.Mode().Perm(); gotMode != 0o644 {
		t.Errorf("UI_VERSION mode = %04o, want 0644", gotMode)
	}
	vBytes, err := os.ReadFile(verPath)
	if err != nil {
		t.Fatalf("read UI_VERSION: %v", err)
	}
	versionRe := regexp.MustCompile(`^` + sha + ` [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)
	if line := strings.TrimSpace(string(vBytes)); !versionRe.MatchString(line) {
		t.Errorf("UI_VERSION = %q, does not match %s", line, versionRe.String())
	}

	assertNoLeftoverUISwapFiles(t, prodDir)
	assertSystemctlLogUIOnly(t, systemctlLog, []string{
		"restart hatchery-ui.service",
		"is-active --quiet hatchery-ui.service",
	})
	if got := healthzHits.Load(); got < 1 {
		t.Errorf("expected at least 1 healthz probe, got %d", got)
	}
	assertFilesUnchanged(t, beforeCanaries)

	worktrees := strings.Split(strings.TrimSpace(runGit(t, srcDir, "worktree", "list", "--porcelain")), "\n\n")
	if len(worktrees) != 1 {
		t.Errorf("expected 1 git worktree after cleanup, got %d:\n%v", len(worktrees), worktrees)
	}
}

func TestDeployUIScript_HealthzFailureAutoRollback(t *testing.T) {
	tmp := t.TempDir()
	prodDir := filepath.Join(tmp, "opt-hatchery")
	srcDir := filepath.Join(prodDir, "src")
	lockFile := filepath.Join(tmp, "locks", "ui-deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	initFixtureRepo(t, srcDir, false)
	goStub := writeGoBuildStub(t, tmp, "")
	systemctlStub := writeSystemctlStub(t, tmp, systemctlLog, 0)

	prevBinBytes := []byte("#!/usr/bin/env bash\necho previous-known-good-ui\n")
	prevVerBytes := []byte("0000000000000000000000000000000000000000 2026-01-01T00:00:00Z\n")
	uiBinPath := filepath.Join(prodDir, "hatchery-ui")
	uiVerPath := filepath.Join(prodDir, "UI_VERSION")
	writeBinaryFile(t, uiBinPath, prevBinBytes, 0o755)
	writeBinaryFile(t, uiVerPath, prevVerBytes, 0o644)

	var healthzHits atomic.Int32
	failingHealthz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		healthzHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("unhealthy"))
	}))
	defer failingHealthz.Close()

	env := map[string]string{
		"HATCHERY_SRC_DIR":            srcDir,
		"HATCHERY_PROD_DIR":           prodDir,
		"HATCHERY_GO":                 goStub,
		"HATCHERY_SYSTEMCTL":          systemctlStub,
		"HATCHERY_UI_LOCK_FILE":       lockFile,
		"HATCHERY_NO_FETCH":           "1",
		"HATCHERY_UI_HEALTHZ_URL":     failingHealthz.URL + "/healthz",
		"HATCHERY_UI_HEALTHZ_TIMEOUT": "1",
		"HATCHERY_SETTLE_SECONDS":     "0",
	}

	_, stderr, err := runScript(t, deployUIScriptPath(t), env, "--ref=HEAD")
	if err == nil {
		t.Fatal("expected non-zero exit when /healthz returns 500")
	}
	if !strings.Contains(stderr, "healthz check failed") || !strings.Contains(stderr, "rolling back") {
		t.Errorf("expected rollback error in stderr, got:\n%s", stderr)
	}
	if got := healthzHits.Load(); got < 1 {
		t.Errorf("expected at least 1 healthz attempt before rollback, got %d", got)
	}

	gotBin, err := os.ReadFile(uiBinPath)
	if err != nil {
		t.Fatalf("read restored hatchery-ui: %v", err)
	}
	if string(gotBin) != string(prevBinBytes) {
		t.Errorf("restored hatchery-ui = %q, want %q", string(gotBin), string(prevBinBytes))
	}
	binInfo, err := os.Stat(uiBinPath)
	if err != nil {
		t.Fatalf("stat restored hatchery-ui: %v", err)
	}
	if gotMode := binInfo.Mode().Perm(); gotMode != 0o755 {
		t.Errorf("restored hatchery-ui mode = %04o, want 0755", gotMode)
	}

	gotVer, err := os.ReadFile(uiVerPath)
	if err != nil {
		t.Fatalf("read restored UI_VERSION: %v", err)
	}
	if string(gotVer) != string(prevVerBytes) {
		t.Errorf("restored UI_VERSION = %q, want %q", string(gotVer), string(prevVerBytes))
	}

	assertNoLeftoverUISwapFiles(t, prodDir)
	assertSystemctlLogUIOnly(t, systemctlLog, []string{
		"restart hatchery-ui.service",
		"is-active --quiet hatchery-ui.service",
		"restart hatchery-ui.service",
	})
}
