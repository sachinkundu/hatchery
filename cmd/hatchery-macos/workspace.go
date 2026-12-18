//go:build darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"hatchery/internal/microvm"
)

const gitFallbackCloneTimeout = 5 * time.Minute

func appSupportDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("HATCHERY_IOS_DATA_DIR")); override != "" {
		clean := filepath.Clean(override)
		if err := os.MkdirAll(clean, 0700); err != nil { //nolint:gosec // operator-configured HATCHERY_IOS_DATA_DIR
			return "", err
		}
		return clean, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, "hatchery-ios")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return dir, nil
}

func jobsBaseDir() (string, error) {
	root, err := appSupportDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "jobs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return dir, nil
}

func prepareCacheDir(cacheKey string) (string, error) {
	root, err := appSupportDir()
	if err != nil {
		return "", err
	}
	sanitized := sanitizeCacheKey(cacheKey)
	dir := filepath.Join(root, "caches", sanitized)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return "", err
	}
	return dir, nil
}

func sanitizeCacheKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range trimmed {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		case r == '/' || r == ' ':
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		return "default"
	}
	return out
}

func prepareWorkspace(baseDir, jobID, resumeFrom, workingDir string) (workDir, scratchDir string, err error) {
	return prepareStepWorkspace(context.Background(), baseDir, jobID, microvm.StepInput{
		ResumeFrom: resumeFrom,
		WorkingDir: workingDir,
	})
}

func prepareStepWorkspace(ctx context.Context, baseDir, jobID string, input microvm.StepInput) (workDir, scratchDir string, err error) {
	if input.ResumeFrom != "" && input.WorkingDir != "" {
		return "", "", errors.New("resume_from and working_dir are mutually exclusive")
	}
	jobDir := filepath.Join(baseDir, jobID)
	workDir = filepath.Join(jobDir, "workspace")
	scratchDir = filepath.Join(jobDir, "scratch")
	if err := os.MkdirAll(workDir, 0750); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(scratchDir, 0750); err != nil {
		return "", "", err
	}
	if input.ResumeFrom != "" {
		if err := resumeOrFallbackWorkspace(ctx, baseDir, workDir, scratchDir, input); err != nil {
			return "", "", err
		}
		return workDir, scratchDir, nil
	}
	if input.WorkingDir != "" {
		validated, err := validateWorkingDir(input.WorkingDir)
		if err != nil {
			return "", "", err
		}
		return validated, scratchDir, nil
	}
	return workDir, scratchDir, nil
}

func resumeOrFallbackWorkspace(ctx context.Context, baseDir, workDir, scratchDir string, input microvm.StepInput) error {
	if !microvm.ValidJobID(input.ResumeFrom) {
		return fmt.Errorf("invalid resume_from job ID %q", input.ResumeFrom)
	}
	src := filepath.Join(baseDir, input.ResumeFrom, "workspace")
	if info, err := os.Stat(src); err == nil && info.IsDir() {
		if err := cloneDirectory(src, workDir); err != nil {
			return fmt.Errorf("clone workspace from %s: %w", input.ResumeFrom, err)
		}
		if err := cloneOptionalScratchDir(filepath.Join(baseDir, input.ResumeFrom, "scratch"), scratchDir, input.ResumeFrom); err != nil {
			return err
		}
		return nil
	}
	if strings.TrimSpace(input.GitRemote) == "" {
		return fmt.Errorf("resume_from workspace not found for job %s", input.ResumeFrom)
	}
	return cloneFallbackWorkspace(ctx, workDir, input)
}

func cloneOptionalScratchDir(srcScratch, dstScratch, resumeFrom string) error {
	info, err := os.Stat(srcScratch)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // backward compatibility with older job dirs lacking scratch/
		}
		return fmt.Errorf("stat scratch from %s: %w", resumeFrom, err)
	}
	if !info.IsDir() {
		return nil
	}
	if err := cloneDirectory(srcScratch, dstScratch); err != nil {
		return fmt.Errorf("clone scratch from %s: %w", resumeFrom, err)
	}
	return nil
}

type gitFallbackSpec struct {
	remote     string
	branch     string
	baseBranch string
	cred       string
}

func parseGitFallbackSpec(input microvm.StepInput) (gitFallbackSpec, error) {
	spec := gitFallbackSpec{
		remote:     strings.TrimSpace(input.GitRemote),
		branch:     strings.TrimSpace(input.GitBranch),
		baseBranch: strings.TrimSpace(input.GitBaseBranch),
		cred:       strings.TrimSpace(input.GitCredential),
	}
	if !microvm.ValidGitRemoteURL(spec.remote) {
		return gitFallbackSpec{}, fmt.Errorf("invalid git_remote URL for resume fallback")
	}
	if !microvm.ValidGitFallbackRef(spec.branch) {
		return gitFallbackSpec{}, fmt.Errorf("invalid git_branch %q for resume fallback", spec.branch)
	}
	if spec.baseBranch != "" && !microvm.ValidGitFallbackRef(spec.baseBranch) {
		return gitFallbackSpec{}, fmt.Errorf("invalid git_base_branch %q for resume fallback", spec.baseBranch)
	}
	if spec.cred != "" && spec.cred != microvm.CredentialForgejo && spec.cred != microvm.CredentialGitHub {
		return gitFallbackSpec{}, fmt.Errorf("unsupported git_credential %q for resume fallback", spec.cred)
	}
	return spec, nil
}

func cloneFallbackWorkspace(ctx context.Context, workDir string, input microvm.StepInput) error {
	spec, err := parseGitFallbackSpec(input)
	if err != nil {
		return err
	}

	authDir, err := os.MkdirTemp("", "hatchery-ios-fallback-git-*")
	if err != nil {
		return fmt.Errorf("create ephemeral git fallback auth dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(authDir) }()

	env := setEnvVar(ensureLocalBinPath(os.Environ()), "GIT_TERMINAL_PROMPT", "0")
	secrets := make(map[string]string)
	if spec.cred != "" {
		env, err = applyMacCredential(env, secrets, spec.cred, authDir, false)
		if err != nil {
			return fmt.Errorf("prepare git fallback credential %q: %w", spec.cred, err)
		}
	}
	redact := microvm.RedactValues(secrets)

	cloneCtx, cancel := context.WithTimeout(ctx, gitFallbackCloneTimeout)
	defer cancel()

	branchErr := runFallbackGitClone(cloneCtx, env, spec.remote, spec.branch, workDir, redact)
	if branchErr == nil {
		return nil
	}
	if spec.baseBranch == "" || spec.baseBranch == spec.branch {
		return branchErr
	}
	return cloneFallbackFromBase(cloneCtx, env, spec, workDir, redact, branchErr)
}

func cloneFallbackFromBase(
	ctx context.Context,
	env []string,
	spec gitFallbackSpec,
	workDir string,
	redact []string,
	branchErr error,
) error {
	if err := resetFallbackWorkDir(workDir); err != nil {
		return err
	}
	if baseErr := runFallbackGitClone(ctx, env, spec.remote, spec.baseBranch, workDir, redact); baseErr != nil {
		return fmt.Errorf("git fallback clone branch %s (%w); base %s (%w)", spec.branch, branchErr, spec.baseBranch, baseErr)
	}
	checkoutCmd := exec.CommandContext(ctx, "git", "-C", workDir, "checkout", "-b", spec.branch) //nolint:gosec // branch and workDir validated above
	checkoutCmd.Env = env
	if out, err := checkoutCmd.CombinedOutput(); err != nil {
		msg := microvm.RedactString(strings.TrimSpace(string(out)), redact)
		return fmt.Errorf("git fallback checkout -b %s: %w (%s)", spec.branch, err, msg)
	}
	return nil
}

func runFallbackGitClone(ctx context.Context, env []string, remote, branch, workDir string, redact []string) error {
	cmd := exec.CommandContext(ctx, "git", "clone", "--branch", branch, "--single-branch", "--", remote, workDir) //nolint:gosec // remote and branch strictly validated by ValidGitRemoteURL and ValidGitFallbackRef
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := microvm.RedactString(strings.TrimSpace(string(out)), redact)
		return fmt.Errorf("git clone branch %s: %w (%s)", branch, err, msg)
	}
	return nil
}

func resetFallbackWorkDir(workDir string) error {
	if err := os.RemoveAll(workDir); err != nil {
		return fmt.Errorf("clean fallback workspace: %w", err)
	}
	if err := os.MkdirAll(workDir, 0750); err != nil {
		return fmt.Errorf("recreate fallback workspace: %w", err)
	}
	return nil
}

// cloneDirectory copies src contents into dst using APFS copy-on-write (cp -cR)
// when supported, falling back to a standard recursive copy (cp -R) on volumes
// that do not support APFS clones.
func cloneDirectory(src, dst string) error {
	srcContents := filepath.Clean(src) + "/."
	if out, err := exec.Command("/bin/cp", "-cR", srcContents, dst).CombinedOutput(); err == nil { //nolint:gosec // fixed /bin/cp binary cloning validated workspace directories
		return nil
	} else if fallbackOut, fallbackErr := exec.Command("/bin/cp", "-R", srcContents, dst).CombinedOutput(); fallbackErr != nil { //nolint:gosec // fixed /bin/cp binary fallback
		return fmt.Errorf("cp -cR failed (%w: %s); cp -R failed (%w: %s)", err, strings.TrimSpace(string(out)), fallbackErr, strings.TrimSpace(string(fallbackOut)))
	}
	return nil
}

func readJobLog(baseDir string, input microvm.LogReadInput) (microvm.LogReadResult, error) {
	if !microvm.ValidJobID(input.JobID) {
		return microvm.LogReadResult{}, fmt.Errorf("invalid job_id %q", input.JobID)
	}
	if input.Name != "stdout.log" && input.Name != "stderr.log" {
		return microvm.LogReadResult{}, fmt.Errorf("unsupported log stream %q", input.Name)
	}
	if input.Offset < 0 {
		return microvm.LogReadResult{}, fmt.Errorf("invalid negative offset %d", input.Offset)
	}
	limit := input.Limit
	if limit <= 0 || limit > microvm.DefaultLogReadChunkBytes {
		limit = microvm.DefaultLogReadChunkBytes
	}
	logPath := filepath.Join(baseDir, input.JobID, input.Name)
	f, err := os.Open(logPath) //nolint:gosec // jobID and log stream name are strictly validated above
	if err != nil {
		return microvm.LogReadResult{}, fmt.Errorf("open %s for job %s: %w", input.Name, input.JobID, err)
	}
	defer func() { _ = f.Close() }()

	if input.Offset > 0 {
		if _, err := f.Seek(input.Offset, io.SeekStart); err != nil {
			return microvm.LogReadResult{}, fmt.Errorf("seek %s for job %s to %d: %w", input.Name, input.JobID, input.Offset, err)
		}
	}

	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return microvm.LogReadResult{}, fmt.Errorf("read %s for job %s: %w", input.Name, input.JobID, err)
	}
	eof := int64(len(data)) <= limit
	if !eof {
		data = data[:limit]
	}
	return microvm.LogReadResult{
		Content:    string(data),
		NextOffset: input.Offset + int64(len(data)),
		EOF:        eof,
	}, nil
}
