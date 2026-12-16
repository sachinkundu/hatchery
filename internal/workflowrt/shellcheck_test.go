package workflowrt

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempExecutable(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatalf("write executable %s: %v", p, err)
	}
	return p
}

func makeShOnlyPathDir(t *testing.T) string {
	t.Helper()
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("locate sh: %v", err)
	}
	binDir := t.TempDir()
	if err := os.Symlink(shPath, filepath.Join(binDir, "sh")); err != nil {
		t.Fatalf("symlink sh: %v", err)
	}
	return binDir
}

func TestBuildShellCheckScriptCommand_EmptyAndMissing(t *testing.T) {
	t.Parallel()

	emptyCmd := BuildShellCheckScriptCommand("   ")
	out, err := exec.Command("/bin/sh", "-c", emptyCmd).CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit for empty script path, got success: %s", out)
	}
	if !strings.Contains(string(out), "script path is empty") {
		t.Fatalf("expected empty path diagnostic, got: %s", out)
	}

	missingPath := filepath.Join(t.TempDir(), "missing.sh")
	missingCmd := BuildShellCheckScriptCommand(missingPath)
	out, err = exec.Command("/bin/sh", "-c", "set -eu\n"+missingCmd).CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit for missing script, got success: %s", out)
	}
	if !strings.Contains(string(out), "script not found") {
		t.Fatalf("expected missing script diagnostic, got: %s", out)
	}
}

func TestBuildShellCheckScriptCommand_ShellCheckStubPath(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	scriptPath := filepath.Join(tmpDir, "it's demo run.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nset -eu\nprintf 'ok\\n'\n"), 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	argsFile := filepath.Join(tmpDir, "args.txt")
	stubDir := t.TempDir()
	writeTempExecutable(t, stubDir, "shellcheck", "#!/bin/sh\nprintf '%s\n' \"$@\" > "+ShellQuote(argsFile)+"\nexit 0\n")

	cmdStr := "set -eu\n" + BuildShellCheckScriptCommand(scriptPath)
	cmd := exec.Command("/bin/sh", "-c", cmdStr)
	cmd.Env = []string{"PATH=" + stubDir + string(os.PathListSeparator) + "/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("expected pass with stub shellcheck, got %v: %s", err, out)
	}

	gotArgsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read recorded args: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(gotArgsBytes)), "\n")
	wantArgs := []string{"-S", "warning", "--", scriptPath}
	if strings.Join(gotArgs, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Fatalf("shellcheck args = %q, want %q", gotArgs, wantArgs)
	}

	// Failing stub shellcheck must surface diagnostics and exit non-zero.
	failDir := t.TempDir()
	writeTempExecutable(t, failDir, "shellcheck", "#!/bin/sh\nprintf 'SC2086: quote expansion\\n'\nexit 1\n")
	failCmd := exec.Command("/bin/sh", "-c", cmdStr)
	failCmd.Env = []string{"PATH=" + failDir + string(os.PathListSeparator) + "/usr/bin:/bin"}
	out, err := failCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected failure when shellcheck returns 1, got success: %s", out)
	}
	if !strings.Contains(string(out), "SC2086: quote expansion") || !strings.Contains(string(out), "shellcheck validation failed") {
		t.Fatalf("expected actionable shellcheck diagnostics, got: %s", out)
	}
}

func TestBuildShellCheckScriptCommand_ShFallback(t *testing.T) {
	t.Parallel()

	shOnlyDir := makeShOnlyPathDir(t)
	tmpDir := t.TempDir()

	validScript := filepath.Join(tmpDir, "valid.sh")
	if err := os.WriteFile(validScript, []byte("#!/bin/sh\nset -eu\nprintf 'hello\\n'\n"), 0o644); err != nil {
		t.Fatalf("write valid script: %v", err)
	}
	cmd := exec.Command("/bin/sh", "-c", "set -eu\n"+BuildShellCheckScriptCommand(validScript))
	cmd.Env = []string{"PATH=" + shOnlyDir}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("expected sh -n fallback to pass valid script, got %v: %s", err, out)
	}

	brokenScript := filepath.Join(tmpDir, "broken.sh")
	if err := os.WriteFile(brokenScript, []byte("#!/bin/sh\nif true; then\n  printf 'unclosed\\n'\n"), 0o644); err != nil {
		t.Fatalf("write broken script: %v", err)
	}
	failCmd := exec.Command("/bin/sh", "-c", "set -eu\n"+BuildShellCheckScriptCommand(brokenScript))
	failCmd.Env = []string{"PATH=" + shOnlyDir}
	out, err := failCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected sh -n fallback to fail broken script, got success: %s", out)
	}
	if !strings.Contains(string(out), "POSIX syntax check (sh -n) failed") {
		t.Fatalf("expected sh -n fallback diagnostic, got: %s", out)
	}
}

func TestValidateShellScriptWithLookPath(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	validScript := filepath.Join(tmpDir, "ok.sh")
	if err := os.WriteFile(validScript, []byte("#!/bin/sh\nset -eu\nprintf 'ok\\n'\n"), 0o644); err != nil {
		t.Fatalf("write valid script: %v", err)
	}
	brokenScript := filepath.Join(tmpDir, "bad.sh")
	if err := os.WriteFile(brokenScript, []byte("#!/bin/sh\nif true; then\n  printf 'missing fi\\n'\n"), 0o644); err != nil {
		t.Fatalf("write broken script: %v", err)
	}

	t.Run("empty path", func(t *testing.T) {
		if err := ValidateShellScript(context.Background(), "  "); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("expected empty path error, got: %v", err)
		}
	})

	t.Run("missing file", func(t *testing.T) {
		if err := ValidateShellScript(context.Background(), filepath.Join(tmpDir, "nope.sh")); err == nil {
			t.Fatal("expected error for missing file")
		}
	})

	t.Run("directory path", func(t *testing.T) {
		if err := ValidateShellScript(context.Background(), tmpDir); err == nil || !strings.Contains(err.Error(), "directory") {
			t.Fatalf("expected directory error, got: %v", err)
		}
	})

	t.Run("shellcheck stub pass and fail", func(t *testing.T) {
		stubDir := t.TempDir()
		passStub := writeTempExecutable(t, stubDir, "sc-pass", "#!/bin/sh\nexit 0\n")
		failStub := writeTempExecutable(t, stubDir, "sc-fail", "#!/bin/sh\nprintf 'SC2154: unset var\\n'\nexit 1\n")

		err := validateShellScriptWithLookPath(context.Background(), validScript, func(name string) (string, error) {
			if name == "shellcheck" {
				return passStub, nil
			}
			return "", exec.ErrNotFound
		})
		if err != nil {
			t.Fatalf("expected nil from passing shellcheck stub, got: %v", err)
		}

		err = validateShellScriptWithLookPath(context.Background(), validScript, func(name string) (string, error) {
			if name == "shellcheck" {
				return failStub, nil
			}
			return "", exec.ErrNotFound
		})
		if err == nil || !strings.Contains(err.Error(), "SC2154: unset var") || !strings.Contains(err.Error(), "shellcheck failed") {
			t.Fatalf("expected shellcheck diagnostic error, got: %v", err)
		}
	})

	t.Run("sh fallback pass and fail", func(t *testing.T) {
		shPath, err := exec.LookPath("sh")
		if err != nil {
			t.Fatalf("locate sh: %v", err)
		}
		shOnlyLookPath := func(name string) (string, error) {
			if name == "sh" {
				return shPath, nil
			}
			return "", exec.ErrNotFound
		}

		if err := validateShellScriptWithLookPath(context.Background(), validScript, shOnlyLookPath); err != nil {
			t.Fatalf("expected sh -n fallback pass, got: %v", err)
		}
		if err := validateShellScriptWithLookPath(context.Background(), brokenScript, shOnlyLookPath); err == nil || !strings.Contains(err.Error(), "sh -n failed") {
			t.Fatalf("expected sh -n fallback error, got: %v", err)
		}
	})

	t.Run("lookup error and missing sh", func(t *testing.T) {
		boom := errors.New("permission denied")
		err := validateShellScriptWithLookPath(context.Background(), validScript, func(string) (string, error) {
			return "", boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("expected wrapped lookup error, got: %v", err)
		}

		err = validateShellScriptWithLookPath(context.Background(), validScript, func(string) (string, error) {
			return "", exec.ErrNotFound
		})
		if err == nil || !strings.Contains(err.Error(), "sh fallback unavailable") {
			t.Fatalf("expected sh fallback unavailable error, got: %v", err)
		}
	})

	t.Run("exported ValidateShellScript on host", func(t *testing.T) {
		if err := ValidateShellScript(context.Background(), validScript); err != nil {
			t.Fatalf("expected valid script to pass ValidateShellScript, got: %v", err)
		}
		if err := ValidateShellScript(context.Background(), brokenScript); err == nil {
			t.Fatal("expected broken script to fail ValidateShellScript")
		}
	})
}
