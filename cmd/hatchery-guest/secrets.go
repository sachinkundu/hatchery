//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"hatchery/internal/microvm"
)

const (
	runtimeMount = "/run"
	runtimeDir   = "/run/hatchery"
)

var allowedSecretKeys = []string{
	"AGY_OAUTH_TOKEN",
	"GEMINI_API_KEY",
	"FORGEJO_TOKEN",
	"FORGEJO_USER",
	"GIT_AUTHOR_NAME",
	"GIT_AUTHOR_EMAIL",
	"GIT_COMMITTER_NAME",
	"GIT_COMMITTER_EMAIL",
}

//nolint:gosec // shell helper reads tokens from runtime env; contains no hardcoded secret
const gitAskPassScript = `#!/bin/sh
case "$1" in
  *Username*|*username*) printf '%s\n' "${FORGEJO_USER:-x-access-token}" ;;
  *) printf '%s\n' "${FORGEJO_TOKEN:-}" ;;
esac
`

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
	if token := input.Secrets["AGY_OAUTH_TOKEN"]; token != "" {
		homeDir, err := writeAgyOAuthToken(baseDir, token)
		if err != nil {
			return nil, err
		}
		env = append(env, "HOME="+homeDir)
	}
	if input.Secrets["FORGEJO_TOKEN"] != "" {
		askPass := filepath.Join(baseDir, "git-askpass")
		if err := os.WriteFile(askPass, []byte(gitAskPassScript), 0700); err != nil { //nolint:gosec // executable script in tmpfs runtimeDir
			return nil, fmt.Errorf("write git-askpass helper: %w", err)
		}
		if err := chownGuest(askPass); err != nil {
			return nil, fmt.Errorf("chown git-askpass helper: %w", err)
		}
		env = append(env, "GIT_ASKPASS="+askPass, "GIT_TERMINAL_PROMPT=0")
	}
	return env, nil
}

func writeAgyOAuthToken(baseDir, token string) (string, error) {
	homeDir := filepath.Join(baseDir, "home")
	cliDir := filepath.Join(homeDir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(cliDir, 0700); err != nil {
		return "", fmt.Errorf("create agy config dir: %w", err)
	}
	tokenPath := filepath.Join(cliDir, "antigravity-oauth-token")
	if err := os.WriteFile(tokenPath, []byte(token), 0600); err != nil {
		return "", fmt.Errorf("write agy oauth token: %w", err)
	}
	for _, p := range []string{homeDir, filepath.Join(homeDir, ".gemini"), cliDir, tokenPath} {
		if err := chownGuest(p); err != nil {
			return "", fmt.Errorf("chown agy path: %w", err)
		}
	}
	return homeDir, nil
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
	sensitive := make(map[string]string, 3)
	for _, key := range []string{"AGY_OAUTH_TOKEN", "GEMINI_API_KEY", "FORGEJO_TOKEN"} {
		if v := secrets[key]; v != "" {
			sensitive[key] = v
		}
	}
	return microvm.RedactValues(sensitive)
}
