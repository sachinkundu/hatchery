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
		"HOME=" + filepath.Join(dir, "home"),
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

	// Verify agy OAuth token was written to tmpfs home with 0600 perms.
	tokenPath := filepath.Join(dir, "home", ".gemini", "antigravity-cli", "antigravity-oauth-token")
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil || string(tokenBytes) != "oauth-secret-xyz" {
		t.Fatalf("agy token file = (%q, %v), want oauth-secret-xyz", tokenBytes, err)
	}
	if info, err := os.Stat(tokenPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("agy token file perm = %v (err=%v), want 0600", info, err)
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
	if got := redactValuesForGuest(nil); got != nil {
		t.Fatalf("redactValuesForGuest(nil) = %v, want nil", got)
	}

	// Passing a regular file as baseDir fails when writing agy/git-askpass helpers.
	notADir := filepath.Join(dir, "blocker")
	if err := os.WriteFile(notADir, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareRuntimeEnv(notADir, input); err == nil {
		t.Fatal("expected error for non-directory baseDir when writing agy token")
	}
	if _, err := prepareRuntimeEnv(notADir, microvm.GuestInput{Secrets: map[string]string{"FORGEJO_TOKEN": "tok"}}); err == nil {
		t.Fatal("expected error for non-directory baseDir when writing git-askpass")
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

func TestMountRuntimeTmpfsWith(t *testing.T) {
	okMount := func(_, _, _ string, _ uintptr, _ string) error { return nil }
	okMkdir := func(_ string, _ os.FileMode) error { return nil }
	okChown := func(_ string, _, _ int) error { return nil }

	if err := mountRuntimeTmpfsWith(okMount, okMkdir, okChown); err != nil {
		t.Fatalf("happy path error: %v", err)
	}
	if err := mountRuntimeTmpfsWith(func(_, _, _ string, _ uintptr, _ string) error { return os.ErrPermission }, okMkdir, okChown); err == nil {
		t.Fatal("expected mount error")
	}
	if err := mountRuntimeTmpfsWith(okMount, func(_ string, _ os.FileMode) error { return os.ErrExist }, okChown); err == nil {
		t.Fatal("expected mkdir error")
	}
	if err := mountRuntimeTmpfsWith(okMount, okMkdir, func(_ string, _, _ int) error { return os.ErrPermission }); err == nil {
		t.Fatal("expected chown error")
	}
}

func TestMountDevPtsWith(t *testing.T) {
	okMount := func(_, _, _ string, _ uintptr, _ string) error { return nil }
	okMkdir := func(_ string, _ os.FileMode) error { return nil }
	missingStat := func(_ string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	okSymlink := func(_, _ string) error { return nil }

	if err := mountDevPtsWith(okMount, okMkdir, missingStat, okSymlink); err != nil {
		t.Fatalf("happy path error: %v", err)
	}
	if err := mountDevPtsWith(okMount, func(_ string, _ os.FileMode) error { return os.ErrPermission }, missingStat, okSymlink); err == nil {
		t.Fatal("expected mkdir error")
	}
	if err := mountDevPtsWith(func(_, _, _ string, _ uintptr, _ string) error { return os.ErrPermission }, okMkdir, missingStat, okSymlink); err == nil {
		t.Fatal("expected mount error")
	}
	if err := mountDevPtsWith(okMount, okMkdir, missingStat, func(_, _ string) error { return os.ErrPermission }); err == nil {
		t.Fatal("expected symlink error")
	}
}

func TestSeedOpenSpecSkills(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	// Missing store is a no-op.
	if err := seedOpenSpecSkills(home, filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("missing skills store should be ignored, got: %v", err)
	}

	store := t.TempDir()
	skillDir := filepath.Join(store, "openspec-apply-change")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Apply"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, ".openspec-target"), []byte("agents"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := seedOpenSpecSkills(home, store); err != nil {
		t.Fatalf("seedOpenSpecSkills: %v", err)
	}
	for _, rel := range []string{
		filepath.Join(".agents", "skills", "openspec-apply-change", "SKILL.md"),
		filepath.Join(".gemini", "config", "skills", "openspec-apply-change", "SKILL.md"),
	} {
		data, err := os.ReadFile(filepath.Join(home, rel))
		if err != nil || string(data) != "# Apply" {
			t.Fatalf("read seeded skill %s = (%q, %v)", rel, data, err)
		}
	}
}
