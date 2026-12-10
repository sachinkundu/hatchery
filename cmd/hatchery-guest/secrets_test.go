//go:build linux

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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

func TestMountGuestTmpWith(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), ".hatchery")
	if err := os.MkdirAll(baseDir, 0700); err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(t.TempDir(), "tmp-target")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Plant a symlink inside baseDir/tmp pointing at a private victim directory
	// (simulating an attacker on a resumed workspace.ext4).
	victimDir := filepath.Join(t.TempDir(), "victim")
	if err := os.MkdirAll(victimDir, 0700); err != nil {
		t.Fatal(err)
	}
	victimFile := filepath.Join(victimDir, "keep")
	if err := os.WriteFile(victimFile, []byte("intact"), 0600); err != nil {
		t.Fatal(err)
	}
	plantedTmp := filepath.Join(baseDir, "tmp")
	if err := os.Symlink(victimDir, plantedTmp); err != nil {
		t.Fatal(err)
	}

	var gotSource, gotTarget string
	var gotMountFlags uintptr
	var mounted bool
	okMount := func(src, dst, _ string, flags uintptr, _ string) error {
		mounted = true
		gotSource = src
		gotTarget = dst
		gotMountFlags = flags
		return nil
	}

	if err := mountGuestTmpWith(baseDir, targetDir, os.Lstat, os.RemoveAll, os.MkdirAll, os.Chmod, os.Stat, okMount); err != nil {
		t.Fatalf("happy path with planted symlink error: %v", err)
	}
	if !mounted || gotSource != plantedTmp || gotTarget != targetDir || gotMountFlags != syscall.MS_BIND {
		t.Fatalf("mount = (%v, %q -> %q, %#x)", mounted, gotSource, gotTarget, gotMountFlags)
	}

	// Verify victimDir was neither chmodded nor deleted.
	victimInfo, err := os.Lstat(victimDir)
	if err != nil {
		t.Fatalf("victimDir stat: %v", err)
	}
	if victimInfo.Mode().Perm() != 0700 || victimInfo.Mode()&os.ModeSticky != 0 {
		t.Fatalf("victimDir mode = %v, want 0700 without sticky bit", victimInfo.Mode())
	}
	if data, err := os.ReadFile(victimFile); err != nil || string(data) != "intact" {
		t.Fatalf("victimFile = (%q, %v), want intact", data, err)
	}

	// Verify baseDir/tmp is now a real directory with sticky 01777 permissions.
	tmpInfo, err := os.Lstat(plantedTmp)
	if err != nil {
		t.Fatalf("lstat tmp: %v", err)
	}
	if tmpInfo.Mode()&os.ModeSymlink != 0 || !tmpInfo.IsDir() {
		t.Fatalf("tmp mode = %v, want real directory", tmpInfo.Mode())
	}
	if tmpInfo.Mode()&os.ModeSticky == 0 || tmpInfo.Mode().Perm() != 0777 {
		t.Fatalf("tmp mode = %v, want sticky 0777", tmpInfo.Mode())
	}

	// Stale files from a previous boot are wiped on re-mount.
	staleFile := filepath.Join(plantedTmp, "stale-secret")
	if err := os.WriteFile(staleFile, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := mountGuestTmpWith(baseDir, targetDir, os.Lstat, os.RemoveAll, os.MkdirAll, os.Chmod, os.Stat, okMount); err != nil {
		t.Fatalf("remount error: %v", err)
	}
	if _, err := os.Lstat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale file to be wiped, stat err = %v", err)
	}

	// Cleanup unmounts /tmp and removes baseDir/tmp.
	var unmounted string
	cleanupGuestTmpWith(baseDir, targetDir, func(target string, _ int) error {
		unmounted = target
		return nil
	}, os.RemoveAll)
	if unmounted != targetDir {
		t.Fatalf("unmounted = %q, want %q", unmounted, targetDir)
	}
	if _, err := os.Lstat(plantedTmp); !os.IsNotExist(err) {
		t.Fatalf("expected cleanup to remove %s, err = %v", plantedTmp, err)
	}

	// Symlinked baseToolDir is rejected without mounting.
	symlinkBase := filepath.Join(t.TempDir(), "symlink-tool")
	if err := os.Symlink(victimDir, symlinkBase); err != nil {
		t.Fatal(err)
	}
	mounted = false
	if err := mountGuestTmpWith(symlinkBase, targetDir, os.Lstat, os.RemoveAll, os.MkdirAll, os.Chmod, os.Stat, okMount); err == nil {
		t.Fatal("expected error for symlinked baseToolDir")
	}
	if mounted {
		t.Fatal("expected no mount when baseToolDir is a symlink")
	}

	// Missing target /tmp is a clean no-op.
	mounted = false
	missingTarget := filepath.Join(t.TempDir(), "missing-tmp")
	if err := mountGuestTmpWith(baseDir, missingTarget, os.Lstat, os.RemoveAll, os.MkdirAll, os.Chmod, os.Stat, okMount); err != nil {
		t.Fatalf("missing /tmp should succeed: %v", err)
	}
	if mounted {
		t.Fatal("expected no mount when /tmp does not exist")
	}

	// Non-directory /tmp skips bind mount cleanly.
	fileTarget := filepath.Join(t.TempDir(), "file-tmp")
	if err := os.WriteFile(fileTarget, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := mountGuestTmpWith(baseDir, fileTarget, os.Lstat, os.RemoveAll, os.MkdirAll, os.Chmod, os.Stat, okMount); err != nil {
		t.Fatalf("non-dir /tmp should succeed: %v", err)
	}
	if mounted {
		t.Fatal("expected no mount when /tmp is not a directory")
	}

	// Error paths propagate cleanly.
	if err := mountGuestTmpWith(baseDir, targetDir, os.Lstat, func(_ string) error { return os.ErrPermission }, os.MkdirAll, os.Chmod, os.Stat, okMount); err == nil {
		t.Fatal("expected removeAll error")
	}
	if err := mountGuestTmpWith(baseDir, targetDir, os.Lstat, os.RemoveAll, func(_ string, _ os.FileMode) error { return os.ErrPermission }, os.Chmod, os.Stat, okMount); err == nil {
		t.Fatal("expected mkdir error")
	}
	if err := mountGuestTmpWith(baseDir, targetDir, os.Lstat, os.RemoveAll, os.MkdirAll, func(_ string, _ os.FileMode) error { return os.ErrPermission }, os.Stat, okMount); err == nil {
		t.Fatal("expected chmod error")
	}
	if err := mountGuestTmpWith(baseDir, targetDir, os.Lstat, os.RemoveAll, os.MkdirAll, os.Chmod, func(_ string) (os.FileInfo, error) { return nil, os.ErrPermission }, okMount); err == nil {
		t.Fatal("expected stat error")
	}
	if err := mountGuestTmpWith(baseDir, targetDir, os.Lstat, os.RemoveAll, os.MkdirAll, os.Chmod, os.Stat, func(_, _, _ string, _ uintptr, _ string) error { return os.ErrPermission }); err == nil {
		t.Fatal("expected bind mount error")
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
		filepath.Join(".config", "opencode", "skills", "openspec-apply-change", "SKILL.md"),
	} {
		data, err := os.ReadFile(filepath.Join(home, rel))
		if err != nil || string(data) != "# Apply" {
			t.Fatalf("read seeded skill %s = (%q, %v)", rel, data, err)
		}
	}
}

func TestPrepareRuntimeEnvMeliousAndOpenCodeConfig(t *testing.T) {
	t.Run("melious only writes ephemeral opencode.json and single HOME", func(t *testing.T) {
		dir := t.TempDir()
		input := microvm.GuestInput{
			Request: microvm.Request{
				Command: "opencode run --standalone hi",
				Model:   "melious/glm-5.3",
			},
			Secrets: map[string]string{
				"MELIOUS_API_KEY": "sk-mel-test-secret",
				"GIT_TOKEN":       "ghs-install-token-xyz",
			},
		}
		env, err := prepareRuntimeEnv(dir, input)
		if err != nil {
			t.Fatalf("prepareRuntimeEnv: %v", err)
		}

		wantHome := filepath.Join(dir, "home")
		wantCfg := filepath.Join(wantHome, ".config", "opencode", "opencode.json")
		homeCount := 0
		for _, kv := range env {
			if strings.HasPrefix(kv, "HOME=") {
				homeCount++
			}
		}
		if homeCount != 1 {
			t.Fatalf("HOME entries = %d, want 1; env=%v", homeCount, env)
		}
		for _, want := range []string{
			"MELIOUS_API_KEY=sk-mel-test-secret",
			"HOME=" + wantHome,
			"OPENCODE_CONFIG=" + wantCfg,
		} {
			if !slices.Contains(env, want) {
				t.Errorf("env missing %q: %v", want, env)
			}
		}

		info, err := os.Stat(wantCfg)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("opencode.json stat = (%v, %v), want 0600", info, err)
		}
		raw, err := os.ReadFile(wantCfg)
		if err != nil {
			t.Fatalf("read opencode.json: %v", err)
		}
		if strings.Contains(string(raw), "sk-mel-test-secret") {
			t.Fatal("opencode.json must not embed raw MELIOUS_API_KEY")
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid opencode.json: %v", err)
		}
		if _, ok := doc["providers"]; !ok {
			t.Fatalf("opencode.json missing providers: %s", raw)
		}
		if _, ok := doc["agents"]; !ok {
			t.Fatalf("opencode.json missing agents: %s", raw)
		}

		// Redaction must include both MELIOUS_API_KEY and GIT_TOKEN.
		redact := redactValuesForGuest(input.Secrets)
		if !slices.Contains(redact, "sk-mel-test-secret") || !slices.Contains(redact, "ghs-install-token-xyz") {
			t.Fatalf("redactValuesForGuest = %v, want MELIOUS_API_KEY and GIT_TOKEN", redact)
		}
	})

	t.Run("agy and melious together emit single HOME and both config files", func(t *testing.T) {
		dir := t.TempDir()
		env, err := prepareRuntimeEnv(dir, microvm.GuestInput{
			Request: microvm.Request{Command: "echo ok"},
			Secrets: map[string]string{
				"AGY_OAUTH_TOKEN": "oauth-secret-both",
				"MELIOUS_API_KEY": "sk-mel-secret-both",
			},
		})
		if err != nil {
			t.Fatalf("prepareRuntimeEnv: %v", err)
		}
		homeCount := 0
		for _, kv := range env {
			if strings.HasPrefix(kv, "HOME=") {
				homeCount++
			}
		}
		if homeCount != 1 {
			t.Fatalf("HOME entries = %d, want 1; env=%v", homeCount, env)
		}
		tokenPath := filepath.Join(dir, "home", ".gemini", "antigravity-cli", "antigravity-oauth-token")
		if _, err := os.Stat(tokenPath); err != nil {
			t.Fatalf("missing agy token file: %v", err)
		}
		cfgPath := filepath.Join(dir, "home", ".config", "opencode", "opencode.json")
		if _, err := os.Stat(cfgPath); err != nil {
			t.Fatalf("missing opencode.json: %v", err)
		}
		if !slices.Contains(env, "OPENCODE_CONFIG="+cfgPath) {
			t.Fatalf("env missing OPENCODE_CONFIG=%s", cfgPath)
		}
	})
}
