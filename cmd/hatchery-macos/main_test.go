//go:build darwin

package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hatchery/internal/microvm"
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
}

func TestPrepareWorkspaceAndResumeFrom(t *testing.T) {
	base := t.TempDir()
	job1 := "11111111-2222-3333-4444-555555555555"
	job2 := "11111111-2222-3333-4444-555555555555-implement-1"

	ws1, err := prepareWorkspace(base, job1, "", "")
	if err != nil {
		t.Fatalf("prepareWorkspace(job1) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws1, "hello.txt"), []byte("v1"), 0600); err != nil {
		t.Fatal(err)
	}

	ws2, err := prepareWorkspace(base, job2, job1, "")
	if err != nil {
		t.Fatalf("prepareWorkspace(job2 resume) error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(ws2, "hello.txt"))
	if err != nil {
		t.Fatalf("read cloned file: %v", err)
	}
	if string(got) != "v1" {
		t.Fatalf("cloned content = %q, want v1", got)
	}
	if err := os.WriteFile(filepath.Join(ws2, "hello.txt"), []byte("v2"), 0600); err != nil {
		t.Fatal(err)
	}
	orig, err := os.ReadFile(filepath.Join(ws1, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(orig) != "v1" {
		t.Fatalf("modifying cloned workspace mutated original: %q", orig)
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
	readKeychainSecret = func(service, account string) (string, error) {
		if service == forgejoBotKeychainService && account == forgejoBotKeychainAccount {
			return "secret-forgejo-pat-1234", nil
		}
		return "", errors.New("not found")
	}

	cacheDir := t.TempDir()
	runtimeDir := t.TempDir()
	env, redact, err := prepareJobEnv(microvm.StepInput{
		Command:     "echo hi",
		Model:       "gemini-4-neon-medium",
		Credentials: []string{microvm.CredentialAgy, microvm.CredentialForgejo},
	}, cacheDir, runtimeDir)
	if err != nil {
		t.Fatalf("prepareJobEnv error = %v", err)
	}
	if !slices.Contains(redact, "secret-forgejo-pat-1234") {
		t.Fatalf("redact = %v, missing forgejo token", redact)
	}
	hasModel := false
	hasAskPass := false
	hasCache := false
	for _, kv := range env {
		if kv == "HATCHERY_MODEL=gemini-4-neon-medium" {
			hasModel = true
		}
		if kv == "HATCHERY_CACHE_DIR="+cacheDir {
			hasCache = true
		}
		if val, ok := strings.CutPrefix(kv, "GIT_ASKPASS="); ok {
			hasAskPass = true
			if _, statErr := os.Stat(val); statErr != nil {
				t.Fatalf("GIT_ASKPASS script missing at %s: %v", val, statErr)
			}
		}
	}
	if !hasModel || !hasAskPass || !hasCache {
		t.Fatalf("missing expected env vars: model=%v askpass=%v cache=%v", hasModel, hasAskPass, hasCache)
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
		readKeychainSecret = func(_, _ string) (string, error) {
			return "", errors.New("should not query keychain when env set")
		}
		runtimeDir := t.TempDir()
		env, redact, err := prepareJobEnv(microvm.StepInput{
			Command:     "opencode run --standalone hi",
			Model:       "melious/glm-5.3-flash",
			Credentials: []string{microvm.CredentialMelious},
		}, t.TempDir(), runtimeDir)
		if err != nil {
			t.Fatalf("prepareJobEnv: %v", err)
		}
		if !slices.Contains(redact, "sk-mel-env-secret") {
			t.Fatalf("redact = %v, missing MELIOUS_API_KEY", redact)
		}
		wantCfg := filepath.Join(runtimeDir, "opencode.json")
		if !slices.Contains(env, "MELIOUS_API_KEY=sk-mel-env-secret") || !slices.Contains(env, "OPENCODE_CONFIG="+wantCfg) {
			t.Fatalf("missing melious env vars in %v", env)
		}
		info, err := os.Stat(wantCfg)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("opencode.json stat = (%v, %v), want 0600", info, err)
		}
		raw, err := os.ReadFile(wantCfg)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "sk-mel-env-secret") {
			t.Fatal("opencode.json must not embed raw MELIOUS_API_KEY")
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid opencode.json: %v", err)
		}
	})

	t.Run("loads melious from keychain user account then empty fallback", func(t *testing.T) {
		t.Setenv("HATCHERY_MELIOUS_API_KEY", "")
		t.Setenv("USER", "alice")
		readKeychainSecret = func(service, account string) (string, error) {
			if service == meliousKeychainService && account == "alice" {
				return "sk-mel-user-keychain", nil
			}
			return "", errors.New("not found")
		}
		env, redact, err := prepareJobEnv(microvm.StepInput{
			Command:     "echo ok",
			Credentials: []string{microvm.CredentialMelious},
		}, t.TempDir(), t.TempDir())
		if err != nil {
			t.Fatalf("prepareJobEnv user keychain: %v", err)
		}
		if !slices.Contains(env, "MELIOUS_API_KEY=sk-mel-user-keychain") || !slices.Contains(redact, "sk-mel-user-keychain") {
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
		}, t.TempDir(), t.TempDir())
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
		}, t.TempDir(), t.TempDir()); err == nil {
			t.Fatal("expected error when melious credential is missing")
		}
	})

	t.Run("ensureLocalBinPath ensures both .local/bin and .opencode/bin", func(t *testing.T) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			t.Skip("no user home dir")
		}
		localBin := filepath.Join(home, ".local", "bin")
		opencodeBin := filepath.Join(home, ".opencode", "bin")

		got1 := ensureLocalBinPath([]string{"PATH=/usr/bin:/bin"})
		if got1[0] != "PATH="+localBin+":"+opencodeBin+":/usr/bin:/bin" {
			t.Errorf("neither present: got %q", got1[0])
		}
		got2 := ensureLocalBinPath([]string{"PATH=" + localBin + ":/usr/bin"})
		if got2[0] != "PATH="+opencodeBin+":"+localBin+":/usr/bin" {
			t.Errorf("only localBin present: got %q", got2[0])
		}
		got3 := ensureLocalBinPath([]string{"PATH=" + localBin + ":" + opencodeBin + ":/usr/bin"})
		if got3[0] != "PATH="+localBin+":"+opencodeBin+":/usr/bin" {
			t.Errorf("both present mutated PATH: got %q", got3[0])
		}
		got4 := ensureLocalBinPath([]string{"FOO=bar"})
		if len(got4) != 2 || !strings.HasPrefix(got4[1], "PATH="+localBin+":"+opencodeBin+":") {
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
		}, t.TempDir(), t.TempDir())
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
		}, t.TempDir(), t.TempDir())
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
		}, t.TempDir(), t.TempDir())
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
		}, t.TempDir(), t.TempDir())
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
		}, t.TempDir(), t.TempDir())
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
		}, t.TempDir(), t.TempDir())
		if err == nil {
			t.Fatal("expected error when mobbin credential is missing")
		}
		for _, hint := range []string{"HATCHERY_MOBBIN_OAUTH_TOKEN", mobbinKeychainService, antigravityPluginsKeychainService} {
			if !strings.Contains(err.Error(), hint) {
				t.Fatalf("error %q missing actionable hint %q", err.Error(), hint)
			}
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
