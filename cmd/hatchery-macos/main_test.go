//go:build darwin

package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/cockpit"
	"hatchery/internal/gitctrl"
	"hatchery/internal/microvm"
	"hatchery/internal/trajectory"
)

func TestDecodeKeychainToken(t *testing.T) {
	const jwt = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.sig"
	cases := []struct {
		name string
		raw  string
	}{
		{"plain", jwt + "\n"},
		{"hex", hex.EncodeToString([]byte(jwt)) + "\n"},
		{"base64-prefix", "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(jwt))},
		{"hex-of-base64-prefix", hex.EncodeToString([]byte("go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(jwt))))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeKeychainToken(tc.raw)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != jwt {
				t.Fatalf("got %q, want %q", got, jwt)
			}
		})
	}
}

func TestApplyRunError(t *testing.T) {
	var okRes microvm.Result
	applyRunError(context.Background(), nil, &okRes)
	if okRes.ExitStatus == nil || *okRes.ExitStatus != 0 {
		t.Fatalf("ExitStatus = %v, want 0", okRes.ExitStatus)
	}

	timeoutCtx, cancelTimeout := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelTimeout()
	var timeoutRes microvm.Result
	applyRunError(timeoutCtx, errors.New("killed"), &timeoutRes)
	if !timeoutRes.TimedOut || timeoutRes.State != "failed" {
		t.Fatalf("timeoutRes = %+v, want TimedOut=true State=failed", timeoutRes)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	var cancelRes microvm.Result
	applyRunError(cancelCtx, errors.New("killed"), &cancelRes)
	if cancelRes.State != "cancelled" {
		t.Fatalf("cancelRes.State = %q, want cancelled", cancelRes.State)
	}

	// Verify a real *exec.ExitError (e.g. SIGKILL exit -1) still classifies as TimedOut when runCtx exceeded deadline.
	realTimeoutCtx, cancelReal := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelReal()
	realErr := exec.CommandContext(realTimeoutCtx, "/bin/sleep", "5").Run()
	var realTimeoutRes microvm.Result
	applyRunError(realTimeoutCtx, realErr, &realTimeoutRes)
	if !realTimeoutRes.TimedOut || realTimeoutRes.State != "failed" || !strings.Contains(realTimeoutRes.Error, "time limit") {
		t.Fatalf("realTimeoutRes = %+v, want TimedOut=true with time limit error", realTimeoutRes)
	}
	if iosExecutionTimeout <= defaultCommandLimit {
		t.Fatalf("iosExecutionTimeout (%s) must exceed defaultCommandLimit (%s)", iosExecutionTimeout, defaultCommandLimit)
	}
}

func TestPrepareWorkspaceAndResumeFrom(t *testing.T) {
	base := t.TempDir()
	job1 := "11111111-2222-3333-4444-555555555555"
	job2 := "11111111-2222-3333-4444-555555555555-implement-1"
	job3 := "11111111-2222-3333-4444-555555555555-review-1"

	ws1, scratch1, err := prepareWorkspace(base, job1, "", "")
	if err != nil {
		t.Fatalf("prepareWorkspace(job1) error = %v", err)
	}
	if wantScratch1 := filepath.Join(base, job1, "scratch"); scratch1 != wantScratch1 {
		t.Fatalf("scratch1 = %q, want %q", scratch1, wantScratch1)
	}
	if err := os.WriteFile(filepath.Join(ws1, "hello.txt"), []byte("v1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scratch1, microvm.ScratchSubpathDemo), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch1, microvm.ScratchSubpathDemo, "run.sh"), []byte("#!/bin/sh\necho v1\n"), 0700); err != nil {
		t.Fatal(err)
	}

	ws2, scratch2, err := prepareWorkspace(base, job2, job1, "")
	if err != nil {
		t.Fatalf("prepareWorkspace(job2 resume) error = %v", err)
	}
	if wantScratch2 := filepath.Join(base, job2, "scratch"); scratch2 != wantScratch2 {
		t.Fatalf("scratch2 = %q, want %q", scratch2, wantScratch2)
	}
	got, err := os.ReadFile(filepath.Join(ws2, "hello.txt"))
	if err != nil {
		t.Fatalf("read cloned file: %v", err)
	}
	if string(got) != "v1" {
		t.Fatalf("cloned content = %q, want v1", got)
	}
	gotScratch, err := os.ReadFile(filepath.Join(scratch2, microvm.ScratchSubpathDemo, "run.sh"))
	if err != nil {
		t.Fatalf("read cloned scratch file: %v", err)
	}
	if string(gotScratch) != "#!/bin/sh\necho v1\n" {
		t.Fatalf("cloned scratch content = %q, want #!/bin/sh\\necho v1\\n", gotScratch)
	}
	if err := os.WriteFile(filepath.Join(ws2, "hello.txt"), []byte("v2"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch2, microvm.ScratchSubpathDemo, "run.sh"), []byte("#!/bin/sh\necho v2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	orig, err := os.ReadFile(filepath.Join(ws1, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(orig) != "v1" {
		t.Fatalf("modifying cloned workspace mutated original: %q", orig)
	}
	origScratch, err := os.ReadFile(filepath.Join(scratch1, microvm.ScratchSubpathDemo, "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if string(origScratch) != "#!/bin/sh\necho v1\n" {
		t.Fatalf("modifying cloned scratch mutated original: %q", origScratch)
	}

	// Backward compatibility: resuming from an older job dir that has workspace/ but no scratch/.
	if err := os.RemoveAll(scratch2); err != nil {
		t.Fatal(err)
	}
	ws3, scratch3, err := prepareWorkspace(base, job3, job2, "")
	if err != nil {
		t.Fatalf("prepareWorkspace(job3 legacy resume without scratch) error = %v", err)
	}
	if got3, err := os.ReadFile(filepath.Join(ws3, "hello.txt")); err != nil || string(got3) != "v2" {
		t.Fatalf("ws3 hello.txt = (%q, %v), want v2", got3, err)
	}
	if info, err := os.Stat(scratch3); err != nil || !info.IsDir() {
		t.Fatalf("scratch3 missing or not dir: info=%v err=%v", info, err)
	}
}

func TestSanitizeCacheKeyAndPrepareCacheDir(t *testing.T) {
	t.Setenv("HATCHERY_IOS_DATA_DIR", t.TempDir())

	if got := sanitizeCacheKey("sachin/my-ios-app"); got != "sachin-my-ios-app" {
		t.Fatalf("sanitizeCacheKey = %q, want sachin-my-ios-app", got)
	}
	if got := sanitizeCacheKey("  ///  "); got != "default" {
		t.Fatalf("sanitizeCacheKey empty = %q, want default", got)
	}
	dir, err := prepareCacheDir("sachin/my-ios-app")
	if err != nil {
		t.Fatalf("prepareCacheDir error = %v", err)
	}
	if !strings.HasSuffix(dir, filepath.Join("caches", "sachin-my-ios-app")) {
		t.Fatalf("unexpected cache dir: %s", dir)
	}
}

func TestReadJobLog(t *testing.T) {
	base := t.TempDir()
	jobID := "11111111-2222-3333-4444-555555555555"
	jobDir := filepath.Join(base, jobID)
	if err := os.MkdirAll(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "stdout.log"), []byte("full-output"), 0600); err != nil {
		t.Fatal(err)
	}

	res, err := readJobLog(base, microvm.LogReadInput{JobID: jobID, Name: "stdout.log"})
	if err != nil {
		t.Fatalf("readJobLog error = %v", err)
	}
	if res.Content != "full-output" || !res.EOF || res.NextOffset != int64(len("full-output")) {
		t.Fatalf("readJobLog = %+v, want Content=full-output EOF=true NextOffset=%d", res, len("full-output"))
	}

	// Verify multi-chunk streaming and limit clamping above DefaultLogReadChunkBytes.
	large := strings.Repeat("a", microvm.DefaultLogReadChunkBytes) + strings.Repeat("b", 1234)
	if err := os.WriteFile(filepath.Join(jobDir, "stderr.log"), []byte(large), 0600); err != nil {
		t.Fatal(err)
	}
	chunk1, err := readJobLog(base, microvm.LogReadInput{
		JobID: jobID,
		Name:  "stderr.log",
		Limit: microvm.DefaultLogReadChunkBytes * 2,
	})
	if err != nil {
		t.Fatalf("readJobLog chunk1 error = %v", err)
	}
	if len(chunk1.Content) != microvm.DefaultLogReadChunkBytes || chunk1.EOF || chunk1.NextOffset != microvm.DefaultLogReadChunkBytes {
		t.Fatalf("chunk1 = (len=%d, eof=%v, next=%d)", len(chunk1.Content), chunk1.EOF, chunk1.NextOffset)
	}
	chunk2, err := readJobLog(base, microvm.LogReadInput{
		JobID:  jobID,
		Name:   "stderr.log",
		Offset: chunk1.NextOffset,
		Limit:  microvm.DefaultLogReadChunkBytes,
	})
	if err != nil {
		t.Fatalf("readJobLog chunk2 error = %v", err)
	}
	if !chunk2.EOF || chunk1.Content+chunk2.Content != large {
		t.Fatalf("chunk2 = (len=%d, eof=%v, next=%d), reassembled match=%v", len(chunk2.Content), chunk2.EOF, chunk2.NextOffset, chunk1.Content+chunk2.Content == large)
	}

	if _, err := readJobLog(base, microvm.LogReadInput{JobID: jobID, Name: "stdout.log", Offset: -1}); err == nil {
		t.Fatal("expected error for negative offset")
	}
	if _, err := readJobLog(base, microvm.LogReadInput{JobID: "../escape", Name: "stdout.log"}); err == nil {
		t.Fatal("expected error for invalid job_id")
	}
	if _, err := readJobLog(base, microvm.LogReadInput{JobID: jobID, Name: "other.log"}); err == nil {
		t.Fatal("expected error for unsupported log stream")
	}
}

func TestPrepareJobEnvAndCredentials(t *testing.T) {
	origReader := readKeychainSecret
	t.Cleanup(func() { readKeychainSecret = origReader })
	t.Setenv("HATCHERY_FORGEJO_TOKEN", "")
	t.Setenv(gitctrl.EnvGitBin, "/tmp/should-be-overridden")
	t.Setenv(gitctrl.EnvAgentTurn, "1")
	readKeychainSecret = func(service, account string) (string, error) {
		if service == forgejoBotKeychainService && account == forgejoBotKeychainAccount {
			return "secret-forgejo-pat-1234", nil
		}
		return "", errors.New("not found")
	}

	cacheDir := t.TempDir()
	runtimeDir := t.TempDir()
	scratchDir := t.TempDir()
	env, redact, err := prepareJobEnv(microvm.StepInput{
		Command:     "echo hi",
		Model:       "gemini-4-neon-medium",
		Credentials: []string{microvm.CredentialAgy, microvm.CredentialForgejo},
	}, cacheDir, runtimeDir, scratchDir)
	if err != nil {
		t.Fatalf("prepareJobEnv error = %v", err)
	}
	if !slices.Contains(redact, "secret-forgejo-pat-1234") {
		t.Fatalf("redact = %v, missing forgejo token", redact)
	}
	wantGitBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	hasModel := false
	hasAskPass := false
	hasCache := false
	hasScratch := false
	hasGitBin := false
	for _, kv := range env {
		if kv == "HATCHERY_MODEL=gemini-4-neon-medium" {
			hasModel = true
		}
		if kv == "HATCHERY_CACHE_DIR="+cacheDir {
			hasCache = true
		}
		if kv == microvm.EnvScratchDir+"="+scratchDir {
			hasScratch = true
		}
		if kv == gitctrl.EnvGitBin+"="+wantGitBin {
			hasGitBin = true
		}
		if strings.HasPrefix(kv, gitctrl.EnvAgentTurn+"=") {
			t.Fatalf("prepareJobEnv leaked %s into base sandbox env: %s", gitctrl.EnvAgentTurn, kv)
		}
		if val, ok := strings.CutPrefix(kv, "GIT_ASKPASS="); ok {
			hasAskPass = true
			if _, statErr := os.Stat(val); statErr != nil {
				t.Fatalf("GIT_ASKPASS script missing at %s: %v", val, statErr)
			}
		}
	}
	if !hasModel || !hasAskPass || !hasCache || !hasScratch || !hasGitBin {
		t.Fatalf("missing expected env vars: model=%v askpass=%v cache=%v scratch=%v gitbin=%v", hasModel, hasAskPass, hasCache, hasScratch, hasGitBin)
	}
}

func TestValidateStepInput(t *testing.T) {
	if err := validateStepInput(microvm.StepInput{}); err == nil {
		t.Fatal("expected error for empty command")
	}
	if err := validateStepInput(microvm.StepInput{Command: "ok", Credentials: []string{"unknown"}}); err == nil {
		t.Fatal("expected error for unknown credential")
	}
	if err := validateStepInput(microvm.StepInput{Command: "ok", Credentials: []string{"agy", "agy"}}); err == nil {
		t.Fatal("expected error for duplicate credential")
	}
	if err := validateStepInput(microvm.StepInput{Command: "ok", Credentials: []string{"agy", "forgejo", "melious", "mobbin"}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPrepareJobEnvMeliousAndPath(t *testing.T) {
	origReader := readKeychainSecret
	t.Cleanup(func() { readKeychainSecret = origReader })

	t.Run("loads melious from env and writes opencode.json", func(t *testing.T) {
		t.Setenv("HATCHERY_MELIOUS_API_KEY", "sk-mel-env-secret")
		t.Setenv("HATCHERY_EXA_API_KEY", "exa-env-secret-99")
		readKeychainSecret = func(_, _ string) (string, error) {
			return "", errors.New("should not query keychain when env set")
		}
		runtimeDir := t.TempDir()
		env, redact, err := prepareJobEnv(microvm.StepInput{
			Command:     "opencode run --standalone hi",
			Model:       "melious/glm-5.3-flash",
			Credentials: []string{microvm.CredentialMelious},
		}, t.TempDir(), runtimeDir, t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv: %v", err)
		}
		if !slices.Contains(redact, "sk-mel-env-secret") || !slices.Contains(redact, "exa-env-secret-99") {
			t.Fatalf("redact = %v, missing MELIOUS_API_KEY or EXA_API_KEY", redact)
		}
		wantCfg := filepath.Join(runtimeDir, "opencode.json")
		if !slices.Contains(env, "MELIOUS_API_KEY=sk-mel-env-secret") ||
			!slices.Contains(env, "EXA_API_KEY=exa-env-secret-99") ||
			!slices.Contains(env, "OPENCODE_CONFIG="+wantCfg) {
			t.Fatalf("missing melious/exa env vars in %v", env)
		}
		info, err := os.Stat(wantCfg)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("opencode.json stat = (%v, %v), want 0600", info, err)
		}
		raw, err := os.ReadFile(wantCfg)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "sk-mel-env-secret") || strings.Contains(string(raw), "exa-env-secret-99") {
			t.Fatal("opencode.json must not embed raw MELIOUS_API_KEY or EXA_API_KEY")
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid opencode.json: %v", err)
		}
	})

	t.Run("loads melious from keychain user account then empty fallback", func(t *testing.T) {
		t.Setenv("HATCHERY_MELIOUS_API_KEY", "")
		t.Setenv("HATCHERY_EXA_API_KEY", "")
		t.Setenv("USER", "alice")
		readKeychainSecret = func(service, account string) (string, error) {
			if service == meliousKeychainService && account == "alice" {
				return "sk-mel-user-keychain", nil
			}
			if service == exaKeychainService && account == "alice" {
				return "exa-user-keychain", nil
			}
			return "", errors.New("not found")
		}
		env, redact, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMelious},
		}, t.TempDir(), t.TempDir(), t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv user keychain: %v", err)
		}
		if !slices.Contains(env, "MELIOUS_API_KEY=sk-mel-user-keychain") || !slices.Contains(redact, "sk-mel-user-keychain") ||
			!slices.Contains(env, "EXA_API_KEY=exa-user-keychain") || !slices.Contains(redact, "exa-user-keychain") {
			t.Fatalf("unexpected user keychain result: redact=%v", redact)
		}

		// Fallback to empty account when USER lookup misses.
		readKeychainSecret = func(service, account string) (string, error) {
			if service == meliousKeychainService && account == "" {
				return "sk-mel-fallback-keychain", nil
			}
			return "", errors.New("not found")
		}
		env, redact, err = prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMelious},
		}, t.TempDir(), t.TempDir(), t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv fallback keychain: %v", err)
		}
		if !slices.Contains(env, "MELIOUS_API_KEY=sk-mel-fallback-keychain") || !slices.Contains(redact, "sk-mel-fallback-keychain") {
			t.Fatalf("unexpected fallback keychain result: redact=%v", redact)
		}

		// Missing everywhere returns error.
		readKeychainSecret = func(_, _ string) (string, error) {
			return "", errors.New("not found")
		}
		if _, _, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMelious},
		}, t.TempDir(), t.TempDir(), t.TempDir()); err == nil {
			t.Fatal("expected error when melious credential is missing")
		}
	})

	t.Run("ensureLocalBinPath ensures drive/bin, .local/bin, and .opencode/bin", func(t *testing.T) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			t.Skip("no user home dir")
		}
		driveBin := filepath.Join(home, "drive", "bin")
		localBin := filepath.Join(home, ".local", "bin")
		opencodeBin := filepath.Join(home, ".opencode", "bin")

		got1 := ensureLocalBinPath([]string{"PATH=/usr/bin:/bin"})
		if got1[0] != "PATH="+driveBin+":"+localBin+":"+opencodeBin+":/usr/bin:/bin" {
			t.Errorf("neither present: got %q", got1[0])
		}
		got2 := ensureLocalBinPath([]string{"PATH=" + localBin + ":/usr/bin"})
		if got2[0] != "PATH="+driveBin+":"+opencodeBin+":"+localBin+":/usr/bin" {
			t.Errorf("only localBin present: got %q", got2[0])
		}
		got3 := ensureLocalBinPath([]string{"PATH=" + driveBin + ":" + localBin + ":" + opencodeBin + ":/usr/bin"})
		if got3[0] != "PATH="+driveBin+":"+localBin+":"+opencodeBin+":/usr/bin" {
			t.Errorf("all present mutated PATH: got %q", got3[0])
		}
		got4 := ensureLocalBinPath([]string{"FOO=bar"})
		if len(got4) != 2 || !strings.HasPrefix(got4[1], "PATH="+driveBin+":"+localBin+":"+opencodeBin+":") {
			t.Errorf("absent PATH: got %v", got4)
		}
	})
}

func TestPrepareJobEnvMobbinCredential(t *testing.T) {
	origReader := readKeychainSecret
	origFinder := findKeychainAccounts
	t.Cleanup(func() {
		readKeychainSecret = origReader
		findKeychainAccounts = origFinder
	})

	oauthJSON := `{"client_id":"mobbin-cid","token":{"access_token":"mac-mobbin-access","refresh_token":"mac-mobbin-refresh"}}`
	encodedB64 := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(oauthJSON))

	t.Run("loads from HATCHERY_MOBBIN_OAUTH_TOKEN env and registers secrets for redaction", func(t *testing.T) {
		t.Setenv("HATCHERY_MOBBIN_OAUTH_TOKEN", encodedB64)
		readKeychainSecret = func(_, _ string) (string, error) {
			return "", errors.New("should not query keychain when env set")
		}
		_, redact, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMobbin},
		}, t.TempDir(), t.TempDir(), t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv: %v", err)
		}
		for _, want := range []string{encodedB64, oauthJSON, "mac-mobbin-access", "mac-mobbin-refresh"} {
			if !slices.Contains(redact, want) {
				t.Fatalf("redact missing %q: %v", want, redact)
			}
		}
	})

	t.Run("loads from hatchery-mobbin keychain user then empty fallback", func(t *testing.T) {
		t.Setenv("HATCHERY_MOBBIN_OAUTH_TOKEN", "")
		t.Setenv("USER", "sachin")
		readKeychainSecret = func(service, account string) (string, error) {
			if service == mobbinKeychainService && account == "sachin" {
				return oauthJSON, nil
			}
			return "", errors.New("not found")
		}
		_, redact, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMobbin},
		}, t.TempDir(), t.TempDir(), t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv user keychain: %v", err)
		}
		if !slices.Contains(redact, "mac-mobbin-access") || !slices.Contains(redact, "mac-mobbin-refresh") {
			t.Fatalf("unexpected redact: %v", redact)
		}

		readKeychainSecret = func(service, account string) (string, error) {
			if service == mobbinKeychainService && account == "" {
				return `{"access_token":"fallback-acc-11"}`, nil
			}
			return "", errors.New("not found")
		}
		_, redact, err = prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMobbin},
		}, t.TempDir(), t.TempDir(), t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv fallback keychain: %v", err)
		}
		if !slices.Contains(redact, "fallback-acc-11") {
			t.Fatalf("unexpected fallback redact: %v", redact)
		}
	})

	t.Run("loads from antigravity.plugins scoped and unscoped accounts stripping go-keyring-base64", func(t *testing.T) {
		t.Setenv("HATCHERY_MOBBIN_OAUTH_TOKEN", "")
		t.Setenv("USER", "sachin")

		hexEncoded := hex.EncodeToString([]byte(encodedB64))
		findKeychainAccounts = func(service string) ([]string, error) {
			if service == antigravityPluginsKeychainService {
				return []string{
					"user-scope-1/mcp-oauth:other:https://other.example/mcp",
					"user-scope-1/" + mobbinMCPAccountSuffix,
				}, nil
			}
			return nil, errors.New("unexpected service")
		}
		readKeychainSecret = func(service, account string) (string, error) {
			if service == antigravityPluginsKeychainService && account == "user-scope-1/"+mobbinMCPAccountSuffix {
				return hexEncoded, nil
			}
			return "", errors.New("not found")
		}
		_, redact, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMobbin},
		}, t.TempDir(), t.TempDir(), t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv antigravity scoped: %v", err)
		}
		for _, want := range []string{oauthJSON, "mac-mobbin-access", "mac-mobbin-refresh"} {
			if !slices.Contains(redact, want) {
				t.Fatalf("scoped redact missing %q: %v", want, redact)
			}
		}

		// Unscoped direct fallback when findKeychainAccounts returns empty.
		findKeychainAccounts = func(string) ([]string, error) { return nil, nil }
		readKeychainSecret = func(service, account string) (string, error) {
			if service == antigravityPluginsKeychainService && account == mobbinMCPAccountSuffix {
				return encodedB64, nil
			}
			return "", errors.New("not found")
		}
		_, redact, err = prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMobbin},
		}, t.TempDir(), t.TempDir(), t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv antigravity unscoped: %v", err)
		}
		if !slices.Contains(redact, "mac-mobbin-access") {
			t.Fatalf("unscoped redact missing access_token: %v", redact)
		}
	})

	t.Run("missing everywhere returns actionable error", func(t *testing.T) {
		t.Setenv("HATCHERY_MOBBIN_OAUTH_TOKEN", "")
		findKeychainAccounts = func(string) ([]string, error) { return nil, errors.New("none") }
		readKeychainSecret = func(_, _ string) (string, error) { return "", errors.New("not found") }
		_, _, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMobbin},
		}, t.TempDir(), t.TempDir(), t.TempDir())
		if err == nil {
			t.Fatal("expected error when mobbin credential is missing")
		}
		for _, hint := range []string{"HATCHERY_MOBBIN_OAUTH_TOKEN", mobbinKeychainService, antigravityPluginsKeychainService} {
			if !strings.Contains(err.Error(), hint) {
				t.Fatalf("error %q missing actionable hint %q", err.Error(), hint)
			}
		}
	})

	t.Run("missing mobbin on cloud tier skips gracefully without error", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_WORKER_TIER", workerTierCloud)
		t.Setenv("HATCHERY_MOBBIN_OAUTH_TOKEN", "")
		findKeychainAccounts = func(string) ([]string, error) { return nil, errors.New("none") }
		readKeychainSecret = func(_, _ string) (string, error) { return "", errors.New("not found") }
		_, _, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMobbin},
		}, t.TempDir(), t.TempDir(), t.TempDir())
		if err != nil {
			t.Fatalf("expected cloud tier to skip missing mobbin credential gracefully, got %v", err)
		}
	})

	t.Run("parseKeychainAccounts parses quoted and hex-annotated dump output", func(t *testing.T) {
		scopedHex := hex.EncodeToString([]byte("scope-hex/" + mobbinMCPAccountSuffix))
		dump := strings.Join([]string{
			`keychain: "/Users/sachin/Library/Keychains/login.keychain-db"`,
			`class: "inet"`,
			`attributes:`,
			`    "svce"<blob>="antigravity.plugins"`,
			`    "acct"<blob>="ignored-inet-account"`,
			`keychain: "/Users/sachin/Library/Keychains/login.keychain-db"`,
			`class: "genp"`,
			`attributes:`,
			`    "acct"<blob>="user-scope-1/` + mobbinMCPAccountSuffix + `"`,
			`    "svce"<blob>="antigravity.plugins"`,
			`keychain: "/Users/sachin/Library/Keychains/login.keychain-db"`,
			`class: "genp"`,
			`attributes:`,
			`    "acct"<blob>=0x` + scopedHex,
			`    "svce"<blob>="antigravity.plugins"`,
			`keychain: "/Users/sachin/Library/Keychains/login.keychain-db"`,
			`class: "genp"`,
			`attributes:`,
			`    "acct"<blob>="other-service-acct"`,
			`    "svce"<blob>="other.service"`,
		}, "\n")
		got := parseKeychainAccounts(dump, antigravityPluginsKeychainService)
		want := []string{
			"user-scope-1/" + mobbinMCPAccountSuffix,
			"scope-hex/" + mobbinMCPAccountSuffix,
		}
		if !slices.Equal(got, want) {
			t.Fatalf("parseKeychainAccounts = %v, want %v", got, want)
		}
	})
}

type fakeMacHatchetContext struct {
	hatchet.Context
	ctx         context.Context
	runID       string
	parentRunID *string

	mu   sync.Mutex
	logs []string
}

func (f *fakeMacHatchetContext) Deadline() (time.Time, bool)  { return f.ctx.Deadline() }
func (f *fakeMacHatchetContext) Done() <-chan struct{}        { return f.ctx.Done() }
func (f *fakeMacHatchetContext) Err() error                   { return f.ctx.Err() }
func (f *fakeMacHatchetContext) Value(key any) any            { return f.ctx.Value(key) }
func (f *fakeMacHatchetContext) GetContext() context.Context  { return f.ctx }
func (f *fakeMacHatchetContext) WorkflowRunId() string        { return f.runID }       //nolint:revive // implements hatchet.Context
func (f *fakeMacHatchetContext) ParentWorkflowRunId() *string { return f.parentRunID } //nolint:revive // implements hatchet.Context

func (f *fakeMacHatchetContext) Log(message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, message)
}

func (f *fakeMacHatchetContext) allLogs() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.logs, "\n")
}

type recordedMacEvent struct {
	topic string
	env   cockpit.StreamEnvelope
}

type fakeMacPublisher struct {
	mu      sync.Mutex
	events  []recordedMacEvent
	failErr error
}

func (f *fakeMacPublisher) Publish(_ context.Context, topic string, env cockpit.StreamEnvelope) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return f.failErr
	}
	f.events = append(f.events, recordedMacEvent{topic: topic, env: env})
	return nil
}

func (f *fakeMacPublisher) snapshot() []recordedMacEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

func TestResolveMacStreamRunID(t *testing.T) {
	parentFromCtx := "parent-from-ctx"
	hctx := &fakeMacHatchetContext{
		ctx:         context.Background(),
		runID:       "child-run-id",
		parentRunID: &parentFromCtx,
	}

	if got := resolveMacStreamRunID(hctx, microvm.StepInput{ParentRunID: "explicit-parent"}); got != "explicit-parent" {
		t.Fatalf("explicit ParentRunID = %q, want explicit-parent", got)
	}
	if got := resolveMacStreamRunID(hctx, microvm.StepInput{}); got != "parent-from-ctx" {
		t.Fatalf("ctx ParentWorkflowRunId = %q, want parent-from-ctx", got)
	}
	hctx.parentRunID = nil
	if got := resolveMacStreamRunID(hctx, microvm.StepInput{}); got != "child-run-id" {
		t.Fatalf("fallback WorkflowRunId = %q, want child-run-id", got)
	}
}

func TestExecuteMacCommandLiveStreamTap(t *testing.T) {
	const parentRunID = "77777777-7777-7777-7777-777777777777"
	secret := "sk-mel-" + strings.Repeat("M4cT", 5)
	workDir := t.TempDir()
	jobDir := t.TempDir()

	ndjson := strings.Join([]string{
		`{"type":"step_start","sessionID":"ses_mac_1","model":"melious/glm-5.3"}`,
		`{"type":"tool_use","sessionID":"ses_mac_1","part":{"id":"p1","type":"tool","callID":"c1","tool":"read","state":{"status":"completed","input":{"filePath":"` + filepath.Join(workDir, "App.swift") + `"}}}}`,
		`{"type":"tool_use","sessionID":"ses_mac_1","part":{"id":"p2","type":"tool","callID":"c2","tool":"bash","state":{"status":"completed","input":{"command":"xcodebuild test token=` + secret + `"},"metadata":{"exitCode":0}}}}`,
		`{"type":"text","sessionID":"ses_mac_1","part":{"id":"p3","type":"text","text":"{\"verdict\":\"approve\",\"summary\":\"All iOS checks green (` + secret + `)\"}"}}`,
		`{"type":"step_finish","sessionID":"ses_mac_1","part":{"id":"p4","type":"step-finish","reason":"stop","tokens":{"input":1200,"output":250,"reasoning":50,"cache":{"read":100,"write":0}}}}`,
	}, "\n")

	streamFile := filepath.Join(workDir, "stream.ndjson")
	if err := os.WriteFile(streamFile, []byte(ndjson+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	pub := &fakeMacPublisher{}
	hctx := &fakeMacHatchetContext{ctx: context.Background(), runID: "child-mac-job"}

	res, err := executeMacCommand(hctx, macExecSpec{
		JobID:       "child-mac-job",
		JobDir:      jobDir,
		WorkDir:     workDir,
		Stage:       "code-review",
		Command:     "cat " + streamFile,
		Redact:      []string{secret},
		StreamRunID: parentRunID,
		IssueID:     "SAC-427",
		Repo:        "sachin/hatchery-ios-test",
		Phase:       "build",
		Model:       "melious/glm-5.3",
		Publisher:   pub,
	})
	if err != nil || res.State != "completed" {
		t.Fatalf("executeMacCommand = (%+v, %v)", res, err)
	}

	events := pub.snapshot()
	var (
		hasMacHeartbeat bool
		hasRead         bool
		hasVerify       bool
		hasVerdict      bool
		hasCost         bool
	)
	for _, ev := range events {
		if ev.topic != cockpit.RunStreamTopic(parentRunID) {
			t.Fatalf("topic = %q, want %q", ev.topic, cockpit.RunStreamTopic(parentRunID))
		}
		raw, _ := json.Marshal(ev.env)
		if strings.Contains(string(raw), secret) {
			t.Fatalf("mac stream envelope leaked secret: %s", string(raw))
		}
		switch ev.env.Type {
		case cockpit.EventHeartbeat:
			if ev.env.Heartbeat != nil && ev.env.Heartbeat.State == cockpit.HeartbeatLive && ev.env.Heartbeat.Message == macStreamSlotName {
				hasMacHeartbeat = true
			}
		case cockpit.EventActivity:
			if ev.env.Activity != nil && ev.env.Activity.Kind == trajectory.SemanticRead {
				hasRead = true
			}
			if ev.env.Activity != nil && ev.env.Activity.Kind == trajectory.SemanticVerify {
				hasVerify = true
			}
		case cockpit.EventAdversaryFindings:
			if ev.env.AdversaryFindings != nil && ev.env.AdversaryFindings.Verdict == "approve" {
				hasVerdict = true
			}
		case cockpit.EventCostUpdate:
			if ev.env.CostUpdate != nil && ev.env.CostUpdate.TotalTokens > 0 {
				hasCost = true
			}
		}
	}
	if !hasMacHeartbeat || !hasRead || !hasVerify || !hasVerdict || !hasCost {
		t.Fatalf("missing expected mac stream events: hb=%v read=%v verify=%v verdict=%v cost=%v (all=%+v)",
			hasMacHeartbeat, hasRead, hasVerify, hasVerdict, hasCost, events)
	}

	// Verify fail-open when publisher returns errors.
	failPub := &fakeMacPublisher{failErr: errors.New("streams unavailable")}
	failCtx := &fakeMacHatchetContext{ctx: context.Background(), runID: "child-mac-failopen"}
	failRes, err := executeMacCommand(failCtx, macExecSpec{
		JobID:       "child-mac-failopen",
		JobDir:      t.TempDir(),
		WorkDir:     workDir,
		Stage:       "implement",
		Command:     "cat " + streamFile,
		StreamRunID: parentRunID,
		IssueID:     "SAC-427",
		Phase:       "build",
		Publisher:   failPub,
	})
	if err != nil || failRes.State != "completed" {
		t.Fatalf("fail-open executeMacCommand = (%+v, %v)", failRes, err)
	}
	if !strings.Contains(failCtx.allLogs(), "[cockpit] publish") {
		t.Fatalf("expected non-fatal cockpit publish warning, got:\n%s", failCtx.allLogs())
	}
}

func TestResolveWorkerIdentity(t *testing.T) {
	t.Run("default local tier with sanitized hostname", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_WORKER_TIER", "")
		t.Setenv("HATCHERY_IOS_WORKER_ID", "")
		tier, id, err := resolveWorkerIdentity()
		if err != nil {
			t.Fatalf("resolveWorkerIdentity error = %v", err)
		}
		if tier != workerTierLocal {
			t.Fatalf("tier = %q, want %q", tier, workerTierLocal)
		}
		if !strings.HasPrefix(id, "local-") || len(id) <= len("local-") {
			t.Fatalf("workerID = %q, want local-<host>", id)
		}
	})

	t.Run("cloud tier and custom worker ID", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_WORKER_TIER", "CLOUD")
		t.Setenv("HATCHERY_IOS_WORKER_ID", "cloud-nomac-sess123")
		tier, id, err := resolveWorkerIdentity()
		if err != nil {
			t.Fatalf("resolveWorkerIdentity error = %v", err)
		}
		if tier != workerTierCloud || id != "cloud-nomac-sess123" {
			t.Fatalf("got (%q, %q), want (%q, %q)", tier, id, workerTierCloud, "cloud-nomac-sess123")
		}
	})

	t.Run("invalid tier fails closed", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_WORKER_TIER", "hybrid")
		t.Setenv("HATCHERY_IOS_WORKER_ID", "")
		if _, _, err := resolveWorkerIdentity(); err == nil {
			t.Fatal("expected error for unknown tier")
		}
	})
}

func TestResolveMaxConcurrentRuns(t *testing.T) {
	t.Run("default 4 for local + cloud burst", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_MAX_CONCURRENT_RUNS", "")
		got, err := resolveMaxConcurrentRuns()
		if err != nil || got != 4 {
			t.Fatalf("got (%d, %v), want (4, nil)", got, err)
		}
	})
	t.Run("valid 2", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_MAX_CONCURRENT_RUNS", "2")
		got, err := resolveMaxConcurrentRuns()
		if err != nil || got != 2 {
			t.Fatalf("got (%d, %v), want (2, nil)", got, err)
		}
	})
	for _, bad := range []string{"0", "-1", "9", "abc"} {
		t.Run("invalid "+bad, func(t *testing.T) {
			t.Setenv("HATCHERY_IOS_MAX_CONCURRENT_RUNS", bad)
			if _, err := resolveMaxConcurrentRuns(); err == nil {
				t.Fatalf("expected error for %q", bad)
			}
		})
	}
}

func TestEnsureLocalBinPathIncludesDriveBinFirst(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	env := ensureLocalBinPath([]string{"PATH=/usr/bin:/bin"})
	var pathVal string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVal = v
		}
	}
	parts := strings.Split(pathVal, string(os.PathListSeparator))
	wantPrefix := []string{
		filepath.Join(home, "drive", "bin"),
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".opencode", "bin"),
	}
	if len(parts) < len(wantPrefix) {
		t.Fatalf("PATH parts = %v, want prefix %v", parts, wantPrefix)
	}
	for i, want := range wantPrefix {
		if parts[i] != want {
			t.Fatalf("PATH[%d] = %q, want %q (full=%q)", i, parts[i], want, pathVal)
		}
	}
}

func TestApplyHeadlessAgyCredential(t *testing.T) {
	origRead := readKeychainSecret
	origUpsert := upsertKeychainSecret
	t.Cleanup(func() {
		readKeychainSecret = origRead
		upsertKeychainSecret = origUpsert
	})

	t.Run("unset headless token performs zero keychain writes", func(t *testing.T) {
		t.Setenv("HATCHERY_AGY_OAUTH_TOKEN", "")
		t.Setenv("HATCHERY_AGY_OAUTH_TOKEN_FILE", "")
		t.Setenv("HATCHERY_IOS_WORKER_TIER", "local")
		t.Setenv("HATCHERY_SEED_HEADLESS_AGY_KEYCHAIN", "")

		var upsertCalls int
		upsertKeychainSecret = func(_, _, _ string) error {
			upsertCalls++
			return nil
		}

		runtimeDir := t.TempDir()
		env, redact, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo hi",
			Credentials: []string{microvm.CredentialAgy},
		}, t.TempDir(), runtimeDir, t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv error = %v", err)
		}
		if upsertCalls != 0 {
			t.Fatalf("upsertKeychainSecret called %d times, want 0", upsertCalls)
		}
		if len(redact) != 0 {
			t.Fatalf("redact = %v, want empty", redact)
		}
		for _, kv := range env {
			if strings.HasPrefix(kv, "AGY_OAUTH_TOKEN=") {
				t.Fatalf("unexpected AGY_OAUTH_TOKEN set in local mode: %q", kv)
			}
		}
	})

	t.Run("cloud tier seeds file, keychain, env, and redacts nested tokens", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("HATCHERY_IOS_WORKER_TIER", "cloud")
		t.Setenv("HATCHERY_SEED_HEADLESS_AGY_KEYCHAIN", "")

		const (
			accessTok  = "ya29.headless-access-token-secret"
			refreshTok = "1//headless-refresh-token-secret"
		)
		oauthJSON := `{"token":{"access_token":"` + accessTok + `","refresh_token":"` + refreshTok + `"}}`
		tokenFile := filepath.Join(t.TempDir(), "agy-oauth-token")
		if err := os.WriteFile(tokenFile, []byte(oauthJSON+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HATCHERY_AGY_OAUTH_TOKEN", "")
		t.Setenv("HATCHERY_AGY_OAUTH_TOKEN_FILE", tokenFile)

		var seededService, seededAccount, seededSecret string
		var upsertCalls int
		readKeychainSecret = func(service, account string) (string, error) {
			if service == agyKeychainService && account == agyKeychainAccount {
				return "", errors.New("item not found")
			}
			return "", errors.New("unexpected keychain lookup")
		}
		upsertKeychainSecret = func(service, account, secret string) error {
			upsertCalls++
			seededService, seededAccount, seededSecret = service, account, secret
			return nil
		}

		runtimeDir := t.TempDir()
		env, redact, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo hi",
			Credentials: []string{microvm.CredentialAgy},
		}, t.TempDir(), runtimeDir, t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv error = %v", err)
		}
		if upsertCalls != 1 {
			t.Fatalf("upsertKeychainSecret calls = %d, want 1", upsertCalls)
		}
		wantEncoded := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(oauthJSON))
		if seededService != "gemini" || seededAccount != "antigravity" || seededSecret != wantEncoded {
			t.Fatalf("keychain seed = (%q, %q, %q), want (gemini, antigravity, %q)", seededService, seededAccount, seededSecret, wantEncoded)
		}
		gotRuntime, err := os.ReadFile(filepath.Join(runtimeDir, "antigravity-oauth-token"))
		if err != nil || string(gotRuntime) != oauthJSON {
			t.Fatalf("runtime token file = (%q, %v), want %q", string(gotRuntime), err, oauthJSON)
		}
		gotHome, err := os.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token"))
		if err != nil || string(gotHome) != oauthJSON {
			t.Fatalf("home cli token file = (%q, %v), want %q", string(gotHome), err, oauthJSON)
		}
		if !slices.Contains(env, "AGY_OAUTH_TOKEN="+oauthJSON) {
			t.Fatalf("AGY_OAUTH_TOKEN not set in env")
		}
		for _, wantRedact := range []string{oauthJSON, accessTok, refreshTok} {
			if !slices.Contains(redact, wantRedact) {
				t.Fatalf("redact list missing %q (got %v)", wantRedact, redact)
			}
		}

		// When Keychain already contains an item, upsertKeychainSecret must not be called again.
		readKeychainSecret = func(_, _ string) (string, error) { return wantEncoded, nil }
		upsertCalls = 0
		if _, _, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo hi",
			Credentials: []string{microvm.CredentialAgy},
		}, t.TempDir(), t.TempDir(), t.TempDir()); err != nil {
			t.Fatalf("second prepareJobEnv error = %v", err)
		}
		if upsertCalls != 0 {
			t.Fatalf("upsertKeychainSecret called %d times when keychain already populated, want 0", upsertCalls)
		}
	})
}

func initTestBareGitHTTPServer(t *testing.T, branches map[string]string) *httptest.Server {
	t.Helper()
	root := t.TempDir()
	bareDir := filepath.Join(root, "repo.git")
	workSeed := filepath.Join(root, "seed")

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Hatchery Test",
			"GIT_AUTHOR_EMAIL=test@hatchery.local",
			"GIT_COMMITTER_NAME=Hatchery Test",
			"GIT_COMMITTER_EMAIL=test@hatchery.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	runGit(root, "init", "--bare", bareDir)
	runGit(root, "clone", bareDir, workSeed)
	runGit(workSeed, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(workSeed, "state.txt"), []byte("base-main"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(workSeed, "add", "state.txt")
	runGit(workSeed, "commit", "-m", "initial main")
	runGit(workSeed, "push", "-u", "origin", "main")

	for br, content := range branches {
		if br == "main" {
			continue
		}
		runGit(workSeed, "checkout", "-B", br, "main")
		if err := os.WriteFile(filepath.Join(workSeed, "state.txt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(workSeed, "add", "state.txt")
		runGit(workSeed, "commit", "-m", "commit on "+br)
		runGit(workSeed, "push", "-u", "origin", br)
	}
	runGit(bareDir, "update-server-info")

	srv := httptest.NewServer(http.FileServer(http.Dir(root)))
	t.Cleanup(srv.Close)
	return srv
}

func TestPrepareStepWorkspaceGitFallback(t *testing.T) {
	srv := initTestBareGitHTTPServer(t, map[string]string{
		"feat/sac-451": "pushed-feature-branch",
	})
	remoteURL := srv.URL + "/repo.git"
	const missingJob = "22222222-3333-4444-5555-666666666666-implement-1"
	const forgejoSecret = "fg-secret-fallback-only-token"
	t.Setenv("HATCHERY_FORGEJO_TOKEN", forgejoSecret)
	t.Setenv("HATCHERY_FORGEJO_USER", "hatchery-bot")

	t.Run("clones pushed GitBranch when ResumeFrom dir missing on worker", func(t *testing.T) {
		base := t.TempDir()
		input := microvm.StepInput{
			Command:       "echo review",
			ResumeFrom:    missingJob,
			GitRemote:     remoteURL,
			GitBranch:     "feat/sac-451",
			GitBaseBranch: "main",
			GitCredential: microvm.CredentialForgejo,
			Credentials:   []string{microvm.CredentialAgy}, // read-only stage: no git credential!
		}
		workDir, scratchDir, err := prepareStepWorkspace(context.Background(), base, "33333333-3333-4444-5555-666666666666-review-1", input)
		if err != nil {
			t.Fatalf("prepareStepWorkspace error = %v", err)
		}
		if info, statErr := os.Stat(scratchDir); statErr != nil || !info.IsDir() {
			t.Fatalf("fallback scratchDir missing: info=%v err=%v", info, statErr)
		}
		data, err := os.ReadFile(filepath.Join(workDir, "state.txt"))
		if err != nil {
			t.Fatalf("read cloned file: %v", err)
		}
		if string(data) != "pushed-feature-branch" {
			t.Fatalf("state.txt = %q, want pushed-feature-branch", string(data))
		}

		// Verify read-only job env does NOT leak GIT_TOKEN or FORGEJO_TOKEN.
		t.Setenv("HATCHERY_AGY_OAUTH_TOKEN", "")
		t.Setenv("HATCHERY_AGY_OAUTH_TOKEN_FILE", "")
		jobEnv, _, err := prepareJobEnv(input, t.TempDir(), t.TempDir(), scratchDir)
		if err != nil {
			t.Fatalf("prepareJobEnv error = %v", err)
		}
		for _, kv := range jobEnv {
			if strings.HasPrefix(kv, "GIT_TOKEN=") || strings.HasPrefix(kv, "FORGEJO_TOKEN=") || strings.HasPrefix(kv, "GIT_ASKPASS=") {
				t.Fatalf("read-only job env leaked git credential var: %q", kv)
			}
		}
	})

	t.Run("falls back to GitBaseBranch and creates GitBranch when branch is unpushed", func(t *testing.T) {
		base := t.TempDir()
		input := microvm.StepInput{
			Command:       "echo impl",
			ResumeFrom:    missingJob,
			GitRemote:     remoteURL,
			GitBranch:     "feat/unpushed-branch",
			GitBaseBranch: "main",
			GitCredential: microvm.CredentialForgejo,
		}
		workDir, _, err := prepareStepWorkspace(context.Background(), base, "44444444-3333-4444-5555-666666666666-implement-1", input)
		if err != nil {
			t.Fatalf("prepareStepWorkspace fallback error = %v", err)
		}
		data, err := os.ReadFile(filepath.Join(workDir, "state.txt"))
		if err != nil || string(data) != "base-main" {
			t.Fatalf("state.txt = (%q, %v), want base-main", string(data), err)
		}
		out, err := exec.Command("git", "-C", workDir, "branch", "--show-current").Output()
		if err != nil {
			t.Fatalf("git branch --show-current: %v", err)
		}
		if got := strings.TrimSpace(string(out)); got != "feat/unpushed-branch" {
			t.Fatalf("checked out branch = %q, want feat/unpushed-branch", got)
		}
	})

	t.Run("returns missing workspace error when GitRemote omitted", func(t *testing.T) {
		_, _, err := prepareStepWorkspace(context.Background(), t.TempDir(), "55555555-3333-4444-5555-666666666666", microvm.StepInput{
			Command:    "echo ok",
			ResumeFrom: missingJob,
		})
		if err == nil || !strings.Contains(err.Error(), "resume_from workspace not found") {
			t.Fatalf("err = %v, want resume_from workspace not found", err)
		}
	})
}

func TestExecuteMacCommandPopulatesWorkerMetadata(t *testing.T) {
	hctx := &fakeMacHatchetContext{ctx: context.Background(), runID: "worker-meta-job"}
	res, err := executeMacCommand(hctx, macExecSpec{
		JobID:      "worker-meta-job",
		JobDir:     t.TempDir(),
		WorkDir:    t.TempDir(),
		Stage:      "implement",
		Command:    "echo hello",
		WorkerID:   "cloud-nomac-abc",
		WorkerTier: workerTierCloud,
	})
	if err != nil {
		t.Fatalf("executeMacCommand error = %v", err)
	}
	if res.WorkerID != "cloud-nomac-abc" || res.WorkerTier != workerTierCloud {
		t.Fatalf("result worker metadata = (%q, %q), want (cloud-nomac-abc, cloud)", res.WorkerID, res.WorkerTier)
	}
}

func TestMacLiveStreamTap_ActiveToolAndKeepaliveHeartbeats(t *testing.T) {
	t.Parallel()

	pub := &fakeMacPublisher{}
	t0 := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
	tap := &macLiveStreamTap{
		runID:        "parent-run-demo",
		issueID:      "SAC-351",
		phase:        "build",
		stepID:       "apply-change",
		model:        "gemini-4-neon-high",
		acc:          trajectory.NewStreamAccumulator("/work/workspace"),
		lastActivity: t0,
		publisher:    pub,
	}

	// 1. Initial heartbeat reports LLM thinking (from model fallback).
	env, ok := tap.nextHeartbeatLocked(true, t0)
	if !ok || env.Heartbeat == nil || env.Heartbeat.State != cockpit.HeartbeatLive || env.Heartbeat.Action != "LLM thinking" {
		t.Fatalf("initial heartbeat = (%+v, %v), want live LLM thinking", env, ok)
	}

	// 2. Agent launches `sh "$HATCHERY_SCRATCH_DIR/demo/run.sh"` (ACTIVE) -> immediate heartbeat transition to Running demo.
	tap.acc.Feed([]byte(`{"event":"step_update","step_update":{"step_index":416,"step_type":"tool","state":"ACTIVE","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"sh \"$HATCHERY_SCRATCH_DIR/demo/run.sh\""}}}}` + "\n"))
	env, ok = tap.nextHeartbeatLocked(true, t0.Add(2*time.Second))
	if !ok || env.Heartbeat == nil || env.Heartbeat.State != cockpit.HeartbeatLive || env.Heartbeat.Action != "Running demo" || env.Heartbeat.ActionKind != trajectory.ActionKindToolCommand {
		t.Fatalf("demo active heartbeat = (%+v, %v), want live Running demo", env, ok)
	}

	// 3. 5 minutes later with zero stdout -> keepalive fires, stays LIVE (never false-stalls) with ActionSeconds=300.
	env, ok = tap.nextHeartbeatLocked(true, t0.Add(2*time.Second+5*time.Minute))
	if !ok || env.Heartbeat == nil || env.Heartbeat.State != cockpit.HeartbeatLive || env.Heartbeat.Action != "Running demo" || env.Heartbeat.ActionSeconds != 300 || env.Heartbeat.IdleSeconds != 0 {
		t.Fatalf("5m demo keepalive = (%+v, %v), want live Running demo action_seconds=300 idle=0", env, ok)
	}
}

func TestDefaultMacDataDirIsSpaceFree(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("HATCHERY_IOS_DATA_DIR", "")

	dir, err := appSupportDir()
	if err != nil {
		t.Fatalf("appSupportDir error = %v", err)
	}
	want := filepath.Join(fakeHome, "hatchery-ios")
	if dir != want {
		t.Fatalf("appSupportDir() = %q, want %q", dir, want)
	}
	if strings.Contains(strings.TrimPrefix(dir, fakeHome), " ") {
		t.Fatalf("default data dir suffix contains spaces: %q", dir)
	}

	jobsDir, err := jobsBaseDir()
	if err != nil {
		t.Fatalf("jobsBaseDir error = %v", err)
	}
	if jobsDir != filepath.Join(want, "jobs") {
		t.Fatalf("jobsBaseDir() = %q, want %q", jobsDir, filepath.Join(want, "jobs"))
	}

	// Explicit env override must still take precedence.
	customDir := filepath.Join(t.TempDir(), "custom-ios-data")
	t.Setenv("HATCHERY_IOS_DATA_DIR", customDir)
	gotOverride, err := appSupportDir()
	if err != nil {
		t.Fatalf("appSupportDir(override) error = %v", err)
	}
	if gotOverride != customDir {
		t.Fatalf("appSupportDir(override) = %q, want %q", gotOverride, customDir)
	}
}

func TestMacTimeoutConstants(t *testing.T) {
	if defaultCommandLimit != 24*time.Hour {
		t.Fatalf("defaultCommandLimit = %s, want 24h", defaultCommandLimit)
	}
	if iosExecutionTimeout != 24*time.Hour+10*time.Minute {
		t.Fatalf("iosExecutionTimeout = %s, want 24h10m", iosExecutionTimeout)
	}
	if defaultIdleTimeout != 20*time.Minute {
		t.Fatalf("defaultIdleTimeout = %s, want 20m", defaultIdleTimeout)
	}
}

func TestExecuteMacCommandIdleWatchdogFiresOnSilence(t *testing.T) {
	hctx := &fakeMacHatchetContext{ctx: context.Background(), runID: "idle-timeout-job"}
	start := time.Now()
	res, err := executeMacCommand(hctx, macExecSpec{
		JobID:       "idle-timeout-job",
		JobDir:      t.TempDir(),
		WorkDir:     t.TempDir(),
		Stage:       "implement",
		Command:     "sleep 5",
		IdleTimeout: 100 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected idle timeout error, got nil (res=%+v)", res)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("idle watchdog took too long to fire: %s", elapsed)
	}
	if res.State != "failed" || !res.TimedOut {
		t.Fatalf("res = %+v, want State=failed TimedOut=true", res)
	}
	if !strings.Contains(res.Error, "idle timeout") || strings.Contains(res.Error, "time limit") {
		t.Fatalf("res.Error = %q, want distinct idle timeout error", res.Error)
	}
}

func TestExecuteMacCommandIdleWatchdogResetsOnOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  string
	}{
		{
			name: "stdout",
			cmd:  "for i in 1 2 3 4; do echo tick-$i; sleep 0.08; done",
		},
		{
			name: "stderr",
			cmd:  "for i in 1 2 3 4; do echo tick-$i >&2; sleep 0.08; done",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hctx := &fakeMacHatchetContext{ctx: context.Background(), runID: "idle-reset-" + tc.name}
			res, err := executeMacCommand(hctx, macExecSpec{
				JobID:       "idle-reset-" + tc.name,
				JobDir:      t.TempDir(),
				WorkDir:     t.TempDir(),
				Stage:       "implement",
				Command:     tc.cmd,
				IdleTimeout: 180 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("executeMacCommand(%s) unexpected error = %v (res=%+v)", tc.name, err, res)
			}
			if res.State != "completed" || res.TimedOut {
				t.Fatalf("res = %+v, want State=completed TimedOut=false", res)
			}
		})
	}
}

func TestResolveMacSlots(t *testing.T) {
	t.Run("default 2", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_SLOTS", "")
		got, err := resolveMacSlots(0)
		if err != nil || got != 2 {
			t.Fatalf("resolveMacSlots(0) = (%d, %v), want (2, nil)", got, err)
		}
	})
	t.Run("env overrides default", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_SLOTS", "3")
		got, err := resolveMacSlots(0)
		if err != nil || got != 3 {
			t.Fatalf("resolveMacSlots(0) = (%d, %v), want (3, nil)", got, err)
		}
	})
	t.Run("flag overrides env", func(t *testing.T) {
		t.Setenv("HATCHERY_IOS_SLOTS", "3")
		got, err := resolveMacSlots(4)
		if err != nil || got != 4 {
			t.Fatalf("resolveMacSlots(4) = (%d, %v), want (4, nil)", got, err)
		}
	})
	for _, bad := range []string{"0", "-1", "9", "abc"} {
		t.Run("invalid env "+bad, func(t *testing.T) {
			t.Setenv("HATCHERY_IOS_SLOTS", bad)
			if _, err := resolveMacSlots(0); err == nil {
				t.Fatalf("expected error for HATCHERY_IOS_SLOTS=%q", bad)
			}
		})
	}
	for _, bad := range []int{-1, 9} {
		t.Run("invalid flag", func(t *testing.T) {
			t.Setenv("HATCHERY_IOS_SLOTS", "")
			if _, err := resolveMacSlots(bad); err == nil {
				t.Fatalf("expected error for flagSlots=%d", bad)
			}
		})
	}
}

func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v, true
		}
	}
	return "", false
}

func TestMacSlotAllocatorAndEnvIsolation(t *testing.T) {
	alloc := newMacSlotAllocator(2)

	s0, err := alloc.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire slot 0: %v", err)
	}
	s1, err := alloc.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire slot 1: %v", err)
	}
	if s0 == s1 {
		t.Fatalf("acquired duplicate slots: %d and %d", s0, s1)
	}
	if s0 < 0 || s0 > 1 || s1 < 0 || s1 > 1 {
		t.Fatalf("slots out of range 0..1: %d, %d", s0, s1)
	}

	// Third concurrent acquire blocks until context expires or a slot is released.
	waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := alloc.Acquire(waitCtx); err == nil {
		t.Fatal("expected third Acquire to block until timeout")
	}

	alloc.Release(s0)
	reused, err := alloc.Acquire(context.Background())
	if err != nil || reused != s0 {
		t.Fatalf("reused Acquire = (%d, %v), want (%d, nil)", reused, err, s0)
	}
	alloc.Release(reused)
	alloc.Release(s1)

	cacheDir := t.TempDir()
	t.Setenv("HATCHERY_IOS_SIM_UDIDS", "UDID-SLOT-0, UDID-SLOT-1")
	t.Setenv("HATCHERY_IOS_SIM_UDID_0", "")
	t.Setenv("HATCHERY_IOS_SIM_UDID_1", "UDID-OVERRIDE-1")

	env0, err := applySlotEnv([]string{"PATH=/usr/bin"}, cacheDir, 0)
	if err != nil {
		t.Fatalf("applySlotEnv(0): %v", err)
	}
	env1, err := applySlotEnv([]string{"PATH=/usr/bin"}, cacheDir, 1)
	if err != nil {
		t.Fatalf("applySlotEnv(1): %v", err)
	}

	lock0, _ := envLookup(env0, "HATCHERY_IOS_SIM_LOCK")
	lock1, _ := envLookup(env1, "HATCHERY_IOS_SIM_LOCK")
	if lock0 != "/tmp/hatchery-ios-sim-pool/slot-0.lock" || lock1 != "/tmp/hatchery-ios-sim-pool/slot-1.lock" || lock0 == lock1 {
		t.Fatalf("per-slot sim locks = (%q, %q)", lock0, lock1)
	}

	dd0, _ := envLookup(env0, "HATCHERY_IOS_DERIVED_DATA_DIR")
	dd1, _ := envLookup(env1, "HATCHERY_IOS_DERIVED_DATA_DIR")
	wantDD0 := filepath.Join(cacheDir, "slot-0", "DerivedData")
	wantDD1 := filepath.Join(cacheDir, "slot-1", "DerivedData")
	if dd0 != wantDD0 || dd1 != wantDD1 || dd0 == dd1 {
		t.Fatalf("per-slot DerivedData = (%q, %q), want (%q, %q)", dd0, dd1, wantDD0, wantDD1)
	}
	if info, err := os.Stat(dd0); err != nil || !info.IsDir() {
		t.Fatalf("slot-0 DerivedData dir not created: %v", err)
	}
	if info, err := os.Stat(dd1); err != nil || !info.IsDir() {
		t.Fatalf("slot-1 DerivedData dir not created: %v", err)
	}

	udid0, ok0 := envLookup(env0, "HATCHERY_IOS_SIM_UDID")
	udid1, ok1 := envLookup(env1, "HATCHERY_IOS_SIM_UDID")
	if !ok0 || udid0 != "UDID-SLOT-0" {
		t.Fatalf("slot-0 HATCHERY_IOS_SIM_UDID = (%q, %v), want UDID-SLOT-0", udid0, ok0)
	}
	if !ok1 || udid1 != "UDID-OVERRIDE-1" {
		t.Fatalf("slot-1 HATCHERY_IOS_SIM_UDID = (%q, %v), want UDID-OVERRIDE-1", udid1, ok1)
	}

	// Without explicit UDID env vars, HATCHERY_IOS_SIM_UDID and HATCHERY_IOS_SIM_LOCK
	// are omitted so `hatchery-sim` dynamically leases from the shared host pool.
	t.Setenv("HATCHERY_IOS_SIM_UDIDS", "")
	t.Setenv("HATCHERY_IOS_SIM_UDID_1", "")
	envNoUDID, err := applySlotEnv([]string{"PATH=/usr/bin"}, cacheDir, 1)
	if err != nil {
		t.Fatalf("applySlotEnv(no udid): %v", err)
	}
	if v, ok := envLookup(envNoUDID, "HATCHERY_IOS_SIM_UDID"); ok {
		t.Fatalf("expected HATCHERY_IOS_SIM_UDID unset, got %q", v)
	}
	if v, ok := envLookup(envNoUDID, "HATCHERY_IOS_SIM_LOCK"); ok {
		t.Fatalf("expected HATCHERY_IOS_SIM_LOCK unset without explicit UDID, got %q", v)
	}
}
