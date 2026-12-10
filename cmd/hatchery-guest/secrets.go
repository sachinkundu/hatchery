//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"hatchery/internal/executil"
	"hatchery/internal/microvm"
)

const (
	runtimeMount       = "/run"
	runtimeDir         = "/run/hatchery"
	defaultSkillsStore = "/usr/share/hatchery/openspec-skills"
)

var allowedSecretKeys = []string{
	"AGY_OAUTH_TOKEN",
	"GEMINI_API_KEY",
	"MELIOUS_API_KEY",
	"FORGEJO_TOKEN",
	"FORGEJO_USER",
	"GIT_TOKEN",
	"GIT_USER",
	"GIT_AUTHOR_NAME",
	"GIT_AUTHOR_EMAIL",
	"GIT_COMMITTER_NAME",
	"GIT_COMMITTER_EMAIL",
}

func mountRuntimeTmpfs() error {
	return mountRuntimeTmpfsWith(syscall.Mount, os.Mkdir, os.Lchown)
}

func mountDevPts() error {
	return mountDevPtsWith(syscall.Mount, os.Mkdir, os.Lstat, os.Symlink)
}

func mountDevPtsWith(
	mountFn func(source, target, fstype string, flags uintptr, data string) error,
	mkdirFn func(name string, perm os.FileMode) error,
	lstatFn func(name string) (os.FileInfo, error),
	symlinkFn func(oldname, newname string) error,
) error {
	if err := mkdirFn("/dev/pts", 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create /dev/pts: %w", err)
	}
	if err := mountFn("devpts", "/dev/pts", "devpts", syscall.MS_NOSUID|syscall.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620"); err != nil {
		return fmt.Errorf("mount devpts: %w", err)
	}
	if _, err := lstatFn("/dev/ptmx"); errors.Is(err, os.ErrNotExist) {
		if err := symlinkFn("pts/ptmx", "/dev/ptmx"); err != nil {
			return fmt.Errorf("symlink /dev/ptmx: %w", err)
		}
	}
	return nil
}

func mountRuntimeTmpfsWith(
	mountFn func(source, target, fstype string, flags uintptr, data string) error,
	mkdirFn func(name string, perm os.FileMode) error,
	chownFn func(name string, uid, gid int) error,
) error {
	if err := mountFn("tmpfs", runtimeMount, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=0755,size=128m"); err != nil {
		return fmt.Errorf("mount runtime tmpfs: %w", err)
	}
	if err := mkdirFn(runtimeDir, 0700); err != nil {
		return fmt.Errorf("create runtime dir: %w", err)
	}
	if err := chownFn(runtimeDir, guestUser, guestUser); err != nil {
		return fmt.Errorf("chown runtime dir: %w", err)
	}
	return nil
}

// prepareRuntimeEnv builds ephemeral per-step environment variables (model
// selection and injected secrets) and writes any helper scripts (such as
// git-askpass) into baseDir on tmpfs so secrets never touch /work.
func prepareRuntimeEnv(baseDir string, input microvm.GuestInput) ([]string, error) {
	var env []string
	if input.Model != "" {
		env = append(env, "HATCHERY_MODEL="+input.Model, "AGY_MODEL="+input.Model)
	}
	for _, key := range allowedSecretKeys {
		if value := input.Secrets[key]; value != "" {
			env = append(env, key+"="+value)
		}
	}
	agentEnv, err := prepareAgentHomeEnv(baseDir, input.Secrets)
	if err != nil {
		return nil, err
	}
	env = append(env, agentEnv...)
	if input.Secrets["FORGEJO_TOKEN"] != "" || input.Secrets["GIT_TOKEN"] != "" {
		askPass, err := executil.WriteGitAskPass(baseDir)
		if err != nil {
			return nil, err
		}
		if err := chownGuest(askPass); err != nil {
			return nil, fmt.Errorf("chown git-askpass helper: %w", err)
		}
		env = append(env, "GIT_ASKPASS="+askPass, "GIT_TERMINAL_PROMPT=0")
	}
	return env, nil
}

func prepareAgentHomeEnv(baseDir string, secrets map[string]string) ([]string, error) {
	agyToken := secrets["AGY_OAUTH_TOKEN"]
	meliousKey := secrets["MELIOUS_API_KEY"]
	if agyToken == "" && meliousKey == "" {
		return nil, nil
	}
	homeDir, err := ensureGuestHome(baseDir)
	if err != nil {
		return nil, err
	}
	var env []string
	if agyToken != "" {
		if err := writeAgyOAuthToken(homeDir, agyToken); err != nil {
			return nil, err
		}
	}
	if meliousKey != "" {
		cfgPath, err := writeOpenCodeConfig(homeDir)
		if err != nil {
			return nil, err
		}
		env = append(env, "OPENCODE_CONFIG="+cfgPath)
	}
	if err := seedOpenSpecSkills(homeDir, defaultSkillsStore); err != nil {
		return nil, err
	}
	return append(env, "HOME="+homeDir), nil
}

func ensureGuestHome(baseDir string) (string, error) {
	homeDir := filepath.Join(baseDir, "home")
	if err := os.MkdirAll(homeDir, 0700); err != nil {
		return "", fmt.Errorf("create guest home dir: %w", err)
	}
	if err := chownGuest(homeDir); err != nil {
		return "", fmt.Errorf("chown guest home dir: %w", err)
	}
	return homeDir, nil
}

func writeAgyOAuthToken(homeDir, token string) error {
	cliDir := filepath.Join(homeDir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(cliDir, 0700); err != nil {
		return fmt.Errorf("create agy config dir: %w", err)
	}
	tokenPath := filepath.Join(cliDir, "antigravity-oauth-token")
	if err := os.WriteFile(tokenPath, []byte(token), 0600); err != nil {
		return fmt.Errorf("write agy oauth token: %w", err)
	}
	for _, p := range []string{homeDir, filepath.Join(homeDir, ".gemini"), cliDir, tokenPath} {
		if err := chownGuest(p); err != nil {
			return fmt.Errorf("chown agy path: %w", err)
		}
	}
	return nil
}

func writeOpenCodeConfig(homeDir string) (string, error) {
	cfgDir := filepath.Join(homeDir, ".config", "opencode")
	if err := os.MkdirAll(cfgDir, 0700); err != nil {
		return "", fmt.Errorf("create opencode config dir: %w", err)
	}
	data, err := microvm.OpenCodeMeliousConfigJSON()
	if err != nil {
		return "", fmt.Errorf("marshal opencode config: %w", err)
	}
	cfgPath := filepath.Join(cfgDir, "opencode.json")
	if err := os.WriteFile(cfgPath, data, 0600); err != nil {
		return "", fmt.Errorf("write opencode config: %w", err)
	}
	for _, p := range []string{homeDir, filepath.Join(homeDir, ".config"), cfgDir, cfgPath} {
		if err := chownGuest(p); err != nil {
			return "", fmt.Errorf("chown opencode path: %w", err)
		}
	}
	return cfgPath, nil
}

// seedOpenSpecSkills symlinks pre-baked OpenSpec skills from skillsStore into
// the ephemeral guest HOME directory (.agents/skills, .gemini/config/skills,
// and .config/opencode/skills) so agy and opencode discover them without
// modifying the cloned target repository.
func seedOpenSpecSkills(homeDir, skillsStore string) error {
	entries, err := os.ReadDir(skillsStore)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read openspec skills store: %w", err)
	}
	targets := []string{
		filepath.Join(homeDir, ".agents", "skills"),
		filepath.Join(homeDir, ".gemini", "config", "skills"),
		filepath.Join(homeDir, ".config", "opencode", "skills"),
	}
	for _, dstRoot := range targets {
		if err := os.MkdirAll(dstRoot, 0755); err != nil { //nolint:gosec // guest user skill discovery directory
			return fmt.Errorf("create skills dir %s: %w", dstRoot, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			src := filepath.Join(skillsStore, entry.Name())
			dst := filepath.Join(dstRoot, entry.Name())
			if err := os.Symlink(src, dst); err != nil && !errors.Is(err, os.ErrExist) {
				return fmt.Errorf("symlink skill %s: %w", entry.Name(), err)
			}
			_ = chownGuest(dst)
		}
	}
	for _, dir := range []string{
		filepath.Join(homeDir, ".agents"),
		filepath.Join(homeDir, ".agents", "skills"),
		filepath.Join(homeDir, ".gemini"),
		filepath.Join(homeDir, ".gemini", "config"),
		filepath.Join(homeDir, ".gemini", "config", "skills"),
		filepath.Join(homeDir, ".config"),
		filepath.Join(homeDir, ".config", "opencode"),
		filepath.Join(homeDir, ".config", "opencode", "skills"),
	} {
		if err := chownGuest(dir); err != nil {
			return fmt.Errorf("chown skills dir %s: %w", dir, err)
		}
	}
	return nil
}

func chownGuest(path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	return os.Lchown(path, guestUser, guestUser)
}

func redactValuesForGuest(secrets map[string]string) []string {
	if len(secrets) == 0 {
		return nil
	}
	sensitive := make(map[string]string, 5)
	for _, key := range []string{"AGY_OAUTH_TOKEN", "GEMINI_API_KEY", "MELIOUS_API_KEY", "FORGEJO_TOKEN", "GIT_TOKEN"} {
		if v := secrets[key]; v != "" {
			sensitive[key] = v
		}
	}
	return microvm.RedactValues(sensitive)
}
