//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"hatchery/internal/microvm"
)

func TestPrepareRuntimeEnvAndGitAskPass(t *testing.T) {
	dir := t.TempDir()
	input := microvm.GuestInput{
		Request: microvm.Request{
			Command: "git push",
			Model:   "gemini-4-neon-high",
		},
		Secrets: map[string]string{
			"AGY_OAUTH_TOKEN": "oauth-secret-xyz",
			"FORGEJO_TOKEN":   "forgejo-pat-xyz",
			"FORGEJO_USER":    "hatchery-bot",
			"UNEXPECTED_KEY":  "ignored-value",
		},
	}

	env, err := prepareRuntimeEnv(dir, input)
	if err != nil {
		t.Fatalf("prepareRuntimeEnv: %v", err)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"HATCHERY_MODEL=gemini-4-neon-high",
		"AGY_MODEL=gemini-4-neon-high",
		"AGY_OAUTH_TOKEN=oauth-secret-xyz",
		"FORGEJO_TOKEN=forgejo-pat-xyz",
		"FORGEJO_USER=hatchery-bot",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=" + filepath.Join(dir, "git-askpass"),
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("env missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "UNEXPECTED_KEY") {
		t.Fatalf("env must not include non-allowlisted key:\n%s", joined)
	}

	// Execute git-askpass to confirm username and password prompts work.
	askPass := filepath.Join(dir, "git-askpass")
	cmdUser := exec.Command(askPass, "Username for 'https://git.example.com':")
	cmdUser.Env = env
	outUser, err := cmdUser.Output()
	if err != nil || strings.TrimSpace(string(outUser)) != "hatchery-bot" {
		t.Fatalf("git-askpass username = (%q, %v), want hatchery-bot", outUser, err)
	}
	cmdPass := exec.Command(askPass, "Password for 'https://hatchery-bot@git.example.com':")
	cmdPass.Env = env
	outPass, err := cmdPass.Output()
	if err != nil || strings.TrimSpace(string(outPass)) != "forgejo-pat-xyz" {
		t.Fatalf("git-askpass password = (%q, %v), want forgejo-pat-xyz", outPass, err)
	}

	// Verify script does not embed the token value on disk.
	scriptBytes, err := os.ReadFile(askPass)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(scriptBytes), "forgejo-pat-xyz") {
		t.Fatal("git-askpass script must not embed raw token on disk")
	}

	// Redact values exclude FORGEJO_USER.
	redact := redactValuesForGuest(input.Secrets)
	if len(redact) != 2 {
		t.Fatalf("redactValuesForGuest len = %d (%v), want 2", len(redact), redact)
	}
}

func TestGuestLogsRedaction(t *testing.T) {
	disk, err := os.Create(filepath.Join(t.TempDir(), "result.img"))
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	if err := disk.Truncate(microvm.StderrOffset + 4096); err != nil {
		t.Fatal(err)
	}

	logs := &guestLogs{disk: disk}
	logs.setRedaction([]string{"super-secret-oauth"})
	msg := []byte("token=super-secret-oauth ok\n")
	if n, err := logs.stdout.Write(msg); err != nil || n != len(msg) {
		t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len(msg))
	}
	if err := logs.flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	out := make([]byte, logs.progress.Stdout)
	if _, err := disk.ReadAt(out, microvm.StdoutOffset); err != nil {
		t.Fatal(err)
	}
	if string(out) != "token=[REDACTED] ok\n" {
		t.Fatalf("redacted stdout = %q, want %q", out, "token=[REDACTED] ok\n")
	}
}
