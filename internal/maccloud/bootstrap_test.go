package maccloud

import (
	"context"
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
		"hatchery-macos",
		"pgrep -f hatchery-macos",
	} {
		if !strings.Contains(argvJoined, want) {
			t.Fatalf("bootstrap script missing %q:\n%s", want, argvJoined)
		}
	}

	// Verify failed bootstrap redacts secrets from stderr.
	failProvider := &fakeBootstrapProvider{
		execRes: ExecResult{
			ExitCode: 1,
			Stderr:   "failed with " + cfg.TailscaleAuthKey + " and " + cfg.MeliousAPIKey,
		},
	}
	err := BootstrapCloudWorker(context.Background(), failProvider, sess, cfg)
	if err == nil {
		t.Fatal("expected error for non-zero bootstrap exit")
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
