//go:build darwin

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"hatchery/internal/microvm"
)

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
	dir := filepath.Join(home, "Library", "Application Support", "hatchery-ios")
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

func prepareWorkspace(baseDir, jobID, resumeFrom, workingDir string) (string, error) {
	if resumeFrom != "" && workingDir != "" {
		return "", errors.New("resume_from and working_dir are mutually exclusive")
	}
	jobDir := filepath.Join(baseDir, jobID)
	workDir := filepath.Join(jobDir, "workspace")
	if err := os.MkdirAll(workDir, 0750); err != nil {
		return "", err
	}
	if resumeFrom != "" {
		if !microvm.ValidJobID(resumeFrom) {
			return "", fmt.Errorf("invalid resume_from job ID %q", resumeFrom)
		}
		src := filepath.Join(baseDir, resumeFrom, "workspace")
		info, err := os.Stat(src)
		if err != nil || !info.IsDir() {
			return "", fmt.Errorf("resume_from workspace not found for job %s", resumeFrom)
		}
		if err := cloneDirectory(src, workDir); err != nil {
			return "", fmt.Errorf("clone workspace from %s: %w", resumeFrom, err)
		}
		return workDir, nil
	}
	if workingDir != "" {
		return validateWorkingDir(workingDir)
	}
	return workDir, nil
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
