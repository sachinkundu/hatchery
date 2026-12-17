package maccloud

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type fakeBootstrapProvider struct {
	files     []BootstrapFile
	execSpecs []ExecSpec
	execRes   ExecResult
	execErr   error
}

func (f *fakeBootstrapProvider) Name() string { return "nomac" }
func (f *fakeBootstrapProvider) EnsureRunning(_ context.Context, _ StartRequest) (HostSession, error) {
	return HostSession{}, nil
}
func (f *fakeBootstrapProvider) Status(_ context.Context, _ string) (HostSession, error) {
	return HostSession{}, nil
}
func (f *fakeBootstrapProvider) WriteFile(_ context.Context, _ string, file BootstrapFile) error {
	f.files = append(f.files, file)
	return nil
}
func (f *fakeBootstrapProvider) Exec(_ context.Context, _ string, spec ExecSpec) (ExecResult, error) {
	f.execSpecs = append(f.execSpecs, spec)
	return f.execRes, f.execErr
}
func (f *fakeBootstrapProvider) Extend(_ context.Context, _ string, _ int) (HostSession, error) {
	return HostSession{}, nil
}
func (f *fakeBootstrapProvider) Stop(_ context.Context, _ string) error { return nil }

func TestBootstrapCloudWorkerKeepsSecretsOutOfArgv(t *testing.T) {
	cfg := BootstrapConfig{
		TailscaleAuthKey:     "tskey-auth-ephemeral-secret-1234",
		HatchetServerURL:     "https://homedesktop.tailde98db.ts.net:8450",
		HatchetGRPCHostPort:  "homedesktop.tailde98db.ts.net:8451",
		HatchetToken:         "eyJhbGciOiJIUzI1NiJ9.secret-hatchet-payload.sig",
		AgyOAuthToken:        `{"token":{"access_token":"ya29.secret-access-token","refresh_token":"1//secret-refresh-token"}}`,
		ForgejoToken:         "fg_secret_token_abcd",
		ForgejoUser:          "hatchery-bot",
		MeliousAPIKey:        "sk-mel-secret-key-xyz",
		ExaAPIKey:            "exa-secret-key-xyz",
		GitHubAppID:          "6130524",
		GitHubInstallationID: "190790156",
		GitHubPrivateKeyPEM:  "-----BEGIN RSA PRIVATE KEY-----\nSUPERSECRETPEMBODY\n-----END RSA PRIVATE KEY-----",
	}
	sess := HostSession{
		ID:       "sess-abc12345-xyz",
		Provider: "nomac",
		State:    StateReady,
	}

	fp := &fakeBootstrapProvider{execRes: ExecResult{ExitCode: 0}}
	if err := BootstrapCloudWorker(context.Background(), fp, sess, cfg); err != nil {
		t.Fatalf("BootstrapCloudWorker error = %v", err)
	}

	if len(fp.files) != 2 {
		t.Fatalf("staged files = %d, want 2 (env + github pem)", len(fp.files))
	}
	if fp.files[0].Path != cloudBootstrapEnvPath {
		t.Fatalf("first staged file = %q, want %q", fp.files[0].Path, cloudBootstrapEnvPath)
	}
	if fp.files[1].Path != cloudGitHubAppKeyPath {
		t.Fatalf("second staged file = %q, want %q", fp.files[1].Path, cloudGitHubAppKeyPath)
	}
	envContent := string(fp.files[0].Content)
	for _, want := range []string{
		"TS_AUTHKEY=",
		"HATCHET_CLIENT_TOKEN=",
		"HATCHERY_IOS_WORKER_TIER='cloud'",
		"HATCHERY_IOS_WORKER_ID='cloud-nomac-sess-abc12345-xyz'",
		"HATCHERY_AGY_OAUTH_TOKEN=",
		"HATCHERY_FORGEJO_TOKEN=",
		"HATCHERY_MELIOUS_API_KEY=",
		"HATCHERY_EXA_API_KEY=",
		"HATCHERY_GITHUB_APP_PRIVATE_KEY_FILE='/tmp/.hatchery-github-app.pem'",
	} {
		if !strings.Contains(envContent, want) {
			t.Fatalf("staged env missing %q", want)
		}
	}

	if len(fp.execSpecs) != 1 {
		t.Fatalf("exec count = %d, want 1", len(fp.execSpecs))
	}
	argvJoined := strings.Join(fp.execSpecs[0].Argv, "\n")

	// Assert ZERO secrets appear anywhere in ExecSpec.Argv.
	for _, secret := range []string{
		cfg.TailscaleAuthKey,
		cfg.HatchetToken,
		"ya29.secret-access-token",
		"1//secret-refresh-token",
		cfg.ForgejoToken,
		cfg.MeliousAPIKey,
		cfg.ExaAPIKey,
		"SUPERSECRETPEMBODY",
	} {
		if strings.Contains(argvJoined, secret) {
			t.Fatalf("ExecSpec.Argv leaked secret %q", secret)
		}
	}

	// Assert key idempotent bootstrap steps are present.
	for _, want := range []string{
		". /tmp/.hatchery-cloud-env",
		"rm -f /tmp/.hatchery-cloud-env",
		"--state=mem: --socket=/tmp/tailscaled.sock",
		"--hostname='nomac-ios-sessabc1'",
		"--accept-routes=false",
		"unset TS_AUTHKEY",
		"100.117.123.66",
		"homedesktop.tailde98db.ts.net",
		"ensure-host-deps.sh",
		"command -v axe >/dev/null 2>&1",
		"unset TS_AUTHKEY HATCHET_CLIENT_TOKEN HATCHERY_AGY_OAUTH_TOKEN HATCHERY_FORGEJO_TOKEN HATCHERY_MELIOUS_API_KEY HATCHERY_EXA_API_KEY HATCHERY_GITHUB_APP_PRIVATE_KEY_FILE",
		`export HOMEBREW_CACHE="$DRIVE_DIR/brew-cache"`,
		"HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_CLEANUP=1 brew install cameroncooke/axe/axe",
		"axe binary not found on PATH after bootstrap",
		`ln -sf "$DRIVE_DIR/bin/hatchery-macos" "$DRIVE_DIR/bin/hatchery-sim"`,
		"hatchery-macos",
		"pgrep -f hatchery-macos",
	} {
		if !strings.Contains(argvJoined, want) {
			t.Fatalf("bootstrap script missing %q:\n%s", want, argvJoined)
		}
	}

	// Ensure axe provisioning runs after PATH + ensure-host-deps.sh and before tailscaled / hatchery-macos.
	depsIdx := strings.Index(argvJoined, "ensure-host-deps.sh")
	axeIdx := strings.Index(argvJoined, "command -v axe >/dev/null 2>&1")
	tsIdx := strings.Index(argvJoined, "--state=mem: --socket=/tmp/tailscaled.sock")
	workerIdx := strings.Index(argvJoined, `nohup "$DRIVE_DIR/bin/hatchery-macos"`)
	if depsIdx < 0 || depsIdx >= axeIdx || axeIdx >= tsIdx || tsIdx >= workerIdx {
		t.Fatalf("unexpected bootstrap step order: deps=%d axe=%d tailscale=%d worker=%d", depsIdx, axeIdx, tsIdx, workerIdx)
	}

	// Verify failed bootstrap (including axe failure) redacts secrets from stderr.
	failProvider := &fakeBootstrapProvider{
		execRes: ExecResult{
			ExitCode: 1,
			Stderr:   "axe binary not found on PATH after bootstrap: " + cfg.TailscaleAuthKey + " and " + cfg.MeliousAPIKey,
		},
	}
	err := BootstrapCloudWorker(context.Background(), failProvider, sess, cfg)
	if err == nil {
		t.Fatal("expected error for non-zero bootstrap exit")
	}
	if !strings.Contains(err.Error(), "axe binary not found on PATH after bootstrap") {
		t.Fatalf("bootstrap error missing axe diagnostic: %v", err)
	}
	if strings.Contains(err.Error(), cfg.TailscaleAuthKey) || strings.Contains(err.Error(), cfg.MeliousAPIKey) {
		t.Fatalf("bootstrap error leaked secret: %v", err)
	}
}

func TestBootstrapCloudWorkerValidation(t *testing.T) {
	ctx := context.Background()
	fp := &fakeBootstrapProvider{}
	validSess := HostSession{ID: "sess-1", Provider: "nomac"}
	validCfg := BootstrapConfig{
		TailscaleAuthKey:    "tskey-auth-1",
		HatchetServerURL:    "https://h.example:8450",
		HatchetGRPCHostPort: "h.example:8451",
		HatchetToken:        "tok",
		DriveDir:            "/Volumes/drive",
		MaxConcurrentRuns:   2,
	}

	if err := BootstrapCloudWorker(ctx, nil, validSess, validCfg); err == nil {
		t.Fatal("expected error for nil provider")
	}
	if err := BootstrapCloudWorker(ctx, fp, HostSession{}, validCfg); err == nil {
		t.Fatal("expected error for empty session ID")
	}
	badCfgs := []BootstrapConfig{
		{HatchetServerURL: "u", HatchetGRPCHostPort: "g", HatchetToken: "t"},
		{TailscaleAuthKey: "k", HatchetGRPCHostPort: "g", HatchetToken: "t"},
		{TailscaleAuthKey: "k", HatchetServerURL: "u", HatchetToken: "t"},
		{TailscaleAuthKey: "k", HatchetServerURL: "u", HatchetGRPCHostPort: "g"},
	}
	for i, bad := range badCfgs {
		if err := BootstrapCloudWorker(ctx, fp, validSess, bad); err == nil {
			t.Fatalf("case %d: expected validation error", i)
		}
	}
	if err := BootstrapCloudWorker(ctx, fp, validSess, validCfg); err != nil {
		t.Fatalf("valid custom DriveDir bootstrap error = %v", err)
	}
	if got := shortSessionID("---"); got != "worker" {
		t.Fatalf("shortSessionID(---) = %q, want worker", got)
	}
}

func TestBuildBootstrapScriptSyntax(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available on PATH")
	}

	cases := []struct {
		name     string
		driveDir string
	}{
		{name: "default_drive_dir", driveDir: ""},
		{name: "custom_drive_dir_with_spaces", driveDir: "/Volumes/hatchery ios drive"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := buildBootstrapScript(
				HostSession{ID: "sess-12345678", Provider: "nomac"},
				BootstrapConfig{DriveDir: tc.driveDir},
			)
			cmd := exec.Command(bashPath, "-n")
			cmd.Stdin = strings.NewReader(script)
			out, runErr := cmd.CombinedOutput()
			if runErr != nil {
				t.Fatalf("bash -n failed: %v\noutput:\n%s\nscript:\n%s", runErr, string(out), script)
			}
		})
	}
}

func TestAxeBootstrapScriptBehavior(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available on PATH")
	}

	snippet := "set -euo pipefail\n" + strings.Join(axeBootstrapLines(), "\n")

	runSnippet := func(t *testing.T, driveDir, pathEnv string) (string, string, error) {
		t.Helper()
		cmd := exec.Command(bashPath, "-c", snippet)
		cmd.Env = []string{
			"DRIVE_DIR=" + driveDir,
			"PATH=" + pathEnv,
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		return stdout.String(), stderr.String(), runErr
	}

	t.Run("pre_staged_axe_skips_brew", func(t *testing.T) {
		driveDir := t.TempDir()
		binDir := filepath.Join(driveDir, "bin")
		brewDir := t.TempDir()
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "axe"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(brewDir, "brew"), []byte("#!/bin/sh\necho 'brew must not be called' >&2\nexit 99\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		_, stderr, runErr := runSnippet(t, driveDir, binDir+":"+brewDir)
		if runErr != nil {
			t.Fatalf("expected zero-latency success when axe is pre-staged, got %v (stderr=%q)", runErr, stderr)
		}
	})

	t.Run("brew_install_with_cached_bottles", func(t *testing.T) {
		driveDir := t.TempDir()
		binDir := filepath.Join(driveDir, "bin")
		cacheDir := filepath.Join(driveDir, "brew-cache")
		brewDir := t.TempDir()
		logPath := filepath.Join(driveDir, "brew.log")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeBrew := "#!/bin/sh\n" +
			"PATH=/usr/bin:/bin\n" +
			"printf 'args=%s\\nno_auto_update=%s\\nno_cleanup=%s\\ncache=%s\\n' \"$*\" \"${HOMEBREW_NO_AUTO_UPDATE:-}\" \"${HOMEBREW_NO_INSTALL_CLEANUP:-}\" \"${HOMEBREW_CACHE:-}\" > " + shellSingleQuote(logPath) + "\n" +
			"printf '#!/bin/sh\\nexit 0\\n' > " + shellSingleQuote(filepath.Join(binDir, "axe")) + "\n" +
			"chmod 755 " + shellSingleQuote(filepath.Join(binDir, "axe")) + "\n"
		if err := os.WriteFile(filepath.Join(brewDir, "brew"), []byte(fakeBrew), 0o755); err != nil {
			t.Fatal(err)
		}

		_, stderr, runErr := runSnippet(t, driveDir, binDir+":"+brewDir)
		if runErr != nil {
			t.Fatalf("expected brew fallback to succeed, got %v (stderr=%q)", runErr, stderr)
		}
		logBytes, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read fake brew log: %v", err)
		}
		logText := string(logBytes)
		for _, want := range []string{
			"args=install cameroncooke/axe/axe\n",
			"no_auto_update=1\n",
			"no_cleanup=1\n",
			"cache=" + cacheDir + "\n",
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("brew log missing %q:\n%s", want, logText)
			}
		}
	})

	t.Run("brew_install_without_brew_cache", func(t *testing.T) {
		driveDir := t.TempDir()
		binDir := filepath.Join(driveDir, "bin")
		brewDir := t.TempDir()
		logPath := filepath.Join(driveDir, "brew.log")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeBrew := "#!/bin/sh\n" +
			"PATH=/usr/bin:/bin\n" +
			"printf 'args=%s\\nno_auto_update=%s\\nno_cleanup=%s\\ncache=%s\\n' \"$*\" \"${HOMEBREW_NO_AUTO_UPDATE:-}\" \"${HOMEBREW_NO_INSTALL_CLEANUP:-}\" \"${HOMEBREW_CACHE:-}\" > " + shellSingleQuote(logPath) + "\n" +
			"printf '#!/bin/sh\\nexit 0\\n' > " + shellSingleQuote(filepath.Join(binDir, "axe")) + "\n" +
			"chmod 755 " + shellSingleQuote(filepath.Join(binDir, "axe")) + "\n"
		if err := os.WriteFile(filepath.Join(brewDir, "brew"), []byte(fakeBrew), 0o755); err != nil {
			t.Fatal(err)
		}

		_, stderr, runErr := runSnippet(t, driveDir, binDir+":"+brewDir)
		if runErr != nil {
			t.Fatalf("expected brew fallback without cache to succeed, got %v (stderr=%q)", runErr, stderr)
		}
		logBytes, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read fake brew log: %v", err)
		}
		logText := string(logBytes)
		for _, want := range []string{
			"args=install cameroncooke/axe/axe\n",
			"no_auto_update=1\n",
			"no_cleanup=1\n",
			"cache=\n",
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("brew log missing %q:\n%s", want, logText)
			}
		}
	})

	t.Run("missing_axe_and_no_brew_fails_fast", func(t *testing.T) {
		driveDir := t.TempDir()
		emptyBin := filepath.Join(driveDir, "bin")
		if err := os.MkdirAll(emptyBin, 0o755); err != nil {
			t.Fatal(err)
		}

		_, stderr, runErr := runSnippet(t, driveDir, emptyBin)
		if runErr == nil {
			t.Fatal("expected non-zero exit when axe and brew are unavailable")
		}
		if !strings.Contains(stderr, "axe binary not found on PATH after bootstrap") {
			t.Fatalf("stderr = %q, want diagnostic message", stderr)
		}
	})

	t.Run("brew_noop_still_missing_axe_fails_fast", func(t *testing.T) {
		driveDir := t.TempDir()
		emptyBin := filepath.Join(driveDir, "bin")
		brewDir := t.TempDir()
		if err := os.MkdirAll(emptyBin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(brewDir, "brew"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		_, stderr, runErr := runSnippet(t, driveDir, emptyBin+":"+brewDir)
		if runErr == nil {
			t.Fatal("expected non-zero exit when axe is still missing after brew")
		}
		if !strings.Contains(stderr, "axe binary not found on PATH after bootstrap") {
			t.Fatalf("stderr = %q, want diagnostic message", stderr)
		}
	})

	t.Run("brew_install_scrubs_bootstrap_secrets_from_env", func(t *testing.T) {
		driveDir := t.TempDir()
		binDir := filepath.Join(driveDir, "bin")
		brewDir := t.TempDir()
		envDumpPath := filepath.Join(driveDir, "brew-env.log")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}

		secretVars := map[string]string{
			"TS_AUTHKEY":                           "tskey-auth-secret-sentinel",
			"HATCHET_CLIENT_TOKEN":                 "hatchet-token-secret-sentinel",
			"HATCHERY_AGY_OAUTH_TOKEN":             "agy-oauth-secret-sentinel",
			"HATCHERY_FORGEJO_TOKEN":               "forgejo-token-secret-sentinel",
			"HATCHERY_MELIOUS_API_KEY":             "melious-key-secret-sentinel",
			"HATCHERY_EXA_API_KEY":                 "exa-key-secret-sentinel",
			"HATCHERY_GITHUB_APP_PRIVATE_KEY_FILE": "/tmp/.hatchery-github-app.pem",
		}

		fakeBrew := "#!/bin/sh\n" +
			"PATH=/usr/bin:/bin\n" +
			"env > " + shellSingleQuote(envDumpPath) + "\n" +
			"printf '#!/bin/sh\\nexit 0\\n' > " + shellSingleQuote(filepath.Join(binDir, "axe")) + "\n" +
			"chmod 755 " + shellSingleQuote(filepath.Join(binDir, "axe")) + "\n"
		if err := os.WriteFile(filepath.Join(brewDir, "brew"), []byte(fakeBrew), 0o755); err != nil {
			t.Fatal(err)
		}

		// Run snippet and print parent-shell secrets afterwards to verify the parent
		// shell keeps them for tailscale up and hatchery-macos while brew never sees them.
		parentCheck := snippet + "\n" +
			`printf 'PARENT_OK=%s|%s|%s|%s|%s|%s|%s\n' "$TS_AUTHKEY" "$HATCHET_CLIENT_TOKEN" "$HATCHERY_AGY_OAUTH_TOKEN" "$HATCHERY_FORGEJO_TOKEN" "$HATCHERY_MELIOUS_API_KEY" "$HATCHERY_EXA_API_KEY" "$HATCHERY_GITHUB_APP_PRIVATE_KEY_FILE"`
		cmd := exec.Command(bashPath, "-c", parentCheck)
		cmd.Env = []string{
			"DRIVE_DIR=" + driveDir,
			"PATH=" + binDir + ":" + brewDir,
		}
		for k, v := range secretVars {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if runErr := cmd.Run(); runErr != nil {
			t.Fatalf("expected scrubbed brew install to succeed, got %v (stderr=%q)", runErr, stderr.String())
		}

		envBytes, err := os.ReadFile(envDumpPath)
		if err != nil {
			t.Fatalf("read fake brew env dump: %v", err)
		}
		envDump := string(envBytes)
		for k, v := range secretVars {
			if strings.Contains(envDump, k+"=") || strings.Contains(envDump, v) {
				t.Fatalf("fake brew process environment leaked %s:\n%s", k, envDump)
			}
		}

		for k, v := range secretVars {
			if !strings.Contains(stdout.String(), v) {
				t.Fatalf("parent shell lost %s after subshell brew install; stdout=%q", k, stdout.String())
			}
		}
	})
}
