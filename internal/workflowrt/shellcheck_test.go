package workflowrt

import (
	"bytes"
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

func makeShellsOnlyPathDir(t *testing.T, names ...string) string {
	t.Helper()
	binDir := t.TempDir()
	for _, name := range names {
		binPath, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("locate %s: %v", name, err)
		}
		if err := os.Symlink(binPath, filepath.Join(binDir, name)); err != nil {
			t.Fatalf("symlink %s: %v", name, err)
		}
	}
	return binDir
}

func TestIsBashShebangLine(t *testing.T) {
	t.Parallel()

	cases := []struct {
		line string
		want bool
	}{
		{"#!/bin/bash\n", true},
		{"#!/bin/bash -eu\r\n", true},
		{"#!/usr/local/bin/bash\n", true},
		{"#!/usr/bin/env bash\n", true},
		{"#!/usr/bin/env -S bash -euo pipefail\n", true},
		{"#! /usr/bin/env FOO=bar bash\n", true},
		{"#!/bin/sh\n", false},
		{"#!/usr/bin/env sh\n", false},
		{"#!/bin/dash\n", false},
		{"#!/bin/rbash\n", false},
		{"# #!/bin/bash\n", false},
		{"echo hello\n", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isBashShebangLine(tc.line); got != tc.want {
			t.Errorf("isBashShebangLine(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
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

func TestBuildShellCheckScriptCommand_ShAndBashFallback(t *testing.T) {
	t.Parallel()

	shOnlyDir := makeShellsOnlyPathDir(t, "sh")
	shAndBashDir := makeShellsOnlyPathDir(t, "sh", "bash")
	tmpDir := t.TempDir()

	validSh := filepath.Join(tmpDir, "valid.sh")
	if err := os.WriteFile(validSh, []byte("#!/bin/sh\nset -eu\nprintf 'hello\\n'\n"), 0o644); err != nil {
		t.Fatalf("write valid script: %v", err)
	}
	cmd := exec.Command("/bin/sh", "-c", "set -eu\n"+BuildShellCheckScriptCommand(validSh))
	cmd.Env = []string{"PATH=" + shOnlyDir}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("expected sh -n fallback to pass valid script, got %v: %s", err, out)
	}
	if !strings.Contains(string(out), "shellcheck not installed; running syntax-only check (sh -n)") {
		t.Fatalf("expected syntax-only fallback notice, got: %s", out)
	}

	brokenSh := filepath.Join(tmpDir, "broken.sh")
	if err := os.WriteFile(brokenSh, []byte("#!/bin/sh\nif true; then\n  printf 'unclosed\\n'\n"), 0o644); err != nil {
		t.Fatalf("write broken script: %v", err)
	}
	failCmd := exec.Command("/bin/sh", "-c", "set -eu\n"+BuildShellCheckScriptCommand(brokenSh))
	failCmd.Env = []string{"PATH=" + shOnlyDir}
	out, err = failCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected sh -n fallback to fail broken script, got success: %s", out)
	}
	if !strings.Contains(string(out), "syntax check (sh -n) failed") {
		t.Fatalf("expected sh -n fallback diagnostic, got: %s", out)
	}

	// Bash-specific syntax (arrays + process substitution) must pass via bash -n when bash shebang is present.
	validBash := filepath.Join(tmpDir, "valid_bash.sh")
	bashBody := "#!/usr/bin/env bash\r\nset -euo pipefail\narr=(one two)\nprintf '%s\\n' \"${arr[@]}\"\n"
	if err := os.WriteFile(validBash, []byte(bashBody), 0o644); err != nil {
		t.Fatalf("write valid bash script: %v", err)
	}
	bashCmd := exec.Command("/bin/sh", "-c", "set -eu\n"+BuildShellCheckScriptCommand(validBash))
	bashCmd.Env = []string{"PATH=" + shAndBashDir}
	out, err = bashCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("expected bash -n fallback to pass valid bash script, got %v: %s", err, out)
	}
	if !strings.Contains(string(out), "shellcheck not installed; running syntax-only check (bash -n)") {
		t.Fatalf("expected bash -n fallback notice, got: %s", out)
	}

	brokenBash := filepath.Join(tmpDir, "broken_bash.sh")
	if err := os.WriteFile(brokenBash, []byte("#!/bin/bash\nif [[ -n ok ]]; then\n  echo missing fi\n"), 0o644); err != nil {
		t.Fatalf("write broken bash script: %v", err)
	}
	brokenBashCmd := exec.Command("/bin/sh", "-c", "set -eu\n"+BuildShellCheckScriptCommand(brokenBash))
	brokenBashCmd.Env = []string{"PATH=" + shAndBashDir}
	out, err = brokenBashCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected bash -n fallback to fail broken bash script, got success: %s", out)
	}
	if !strings.Contains(string(out), "syntax check (bash -n) failed") {
		t.Fatalf("expected bash -n failure diagnostic, got: %s", out)
	}
}

func TestValidateShellScriptWithDeps(t *testing.T) {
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
	validBash := filepath.Join(tmpDir, "ok_bash.sh")
	if err := os.WriteFile(validBash, []byte("#!/usr/bin/env bash\nset -euo pipefail\narr=(a b)\nprintf '%s\\n' \"${arr[@]}\"\n"), 0o644); err != nil {
		t.Fatalf("write valid bash script: %v", err)
	}
	brokenBash := filepath.Join(tmpDir, "bad_bash.sh")
	if err := os.WriteFile(brokenBash, []byte("#!/bin/bash\nif [[ true ]]; then\n  echo unclosed\n"), 0o644); err != nil {
		t.Fatalf("write broken bash script: %v", err)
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

		var stderr bytes.Buffer
		err := validateShellScriptWithDeps(context.Background(), validScript, func(name string) (string, error) {
			if name == "shellcheck" {
				return passStub, nil
			}
			return "", exec.ErrNotFound
		}, &stderr)
		if err != nil {
			t.Fatalf("expected nil from passing shellcheck stub, got: %v", err)
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected no fallback notice when shellcheck ran, got: %q", stderr.String())
		}

		err = validateShellScriptWithDeps(context.Background(), validScript, func(name string) (string, error) {
			if name == "shellcheck" {
				return failStub, nil
			}
			return "", exec.ErrNotFound
		}, &stderr)
		if err == nil || !strings.Contains(err.Error(), "SC2154: unset var") || !strings.Contains(err.Error(), "shellcheck failed") {
			t.Fatalf("expected shellcheck diagnostic error, got: %v", err)
		}
	})

	t.Run("sh and bash fallback pass, fail, and emit stderr notice", func(t *testing.T) {
		shPath, err := exec.LookPath("sh")
		if err != nil {
			t.Fatalf("locate sh: %v", err)
		}
		bashPath, err := exec.LookPath("bash")
		if err != nil {
			t.Fatalf("locate bash: %v", err)
		}
		noShellCheckLookPath := func(name string) (string, error) {
			switch name {
			case "sh":
				return shPath, nil
			case "bash":
				return bashPath, nil
			default:
				return "", exec.ErrNotFound
			}
		}

		var shStderr bytes.Buffer
		if err := validateShellScriptWithDeps(context.Background(), validScript, noShellCheckLookPath, &shStderr); err != nil {
			t.Fatalf("expected sh -n fallback pass, got: %v", err)
		}
		if !strings.Contains(shStderr.String(), "running syntax-only check (sh -n)") {
			t.Fatalf("expected sh -n notice on stderr, got: %q", shStderr.String())
		}
		if err := validateShellScriptWithDeps(context.Background(), brokenScript, noShellCheckLookPath, &shStderr); err == nil || !strings.Contains(err.Error(), "sh -n failed") {
			t.Fatalf("expected sh -n fallback error, got: %v", err)
		}

		var bashStderr bytes.Buffer
		if err := validateShellScriptWithDeps(context.Background(), validBash, noShellCheckLookPath, &bashStderr); err != nil {
			t.Fatalf("expected bash -n fallback pass for bash script, got: %v", err)
		}
		if !strings.Contains(bashStderr.String(), "running syntax-only check (bash -n)") {
			t.Fatalf("expected bash -n notice on stderr, got: %q", bashStderr.String())
		}
		if err := validateShellScriptWithDeps(context.Background(), brokenBash, noShellCheckLookPath, &bashStderr); err == nil || !strings.Contains(err.Error(), "bash -n failed") {
			t.Fatalf("expected bash -n fallback error, got: %v", err)
		}
	})

	t.Run("lookup error and missing sh", func(t *testing.T) {
		boom := errors.New("permission denied")
		err := validateShellScriptWithDeps(context.Background(), validScript, func(string) (string, error) {
			return "", boom
		}, nil)
		if !errors.Is(err, boom) {
			t.Fatalf("expected wrapped lookup error, got: %v", err)
		}

		err = validateShellScriptWithDeps(context.Background(), validScript, func(string) (string, error) {
			return "", exec.ErrNotFound
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "sh fallback unavailable") {
			t.Fatalf("expected sh fallback unavailable error, got: %v", err)
		}
	})

	t.Run("exported ValidateShellScript on host", func(t *testing.T) {
		if err := ValidateShellScript(context.Background(), validScript); err != nil {
			t.Fatalf("expected valid script to pass ValidateShellScript, got: %v", err)
		}
		if err := ValidateShellScript(context.Background(), validBash); err != nil {
			t.Fatalf("expected valid bash script to pass ValidateShellScript, got: %v", err)
		}
		if err := ValidateShellScript(context.Background(), brokenScript); err == nil {
			t.Fatal("expected broken script to fail ValidateShellScript")
		}
	})
}

func TestBuildShellCheckScriptExprCommand(t *testing.T) {
	t.Parallel()

	emptyCmd := BuildShellCheckScriptExprCommand("   ")
	if out, err := exec.Command("/bin/sh", "-c", emptyCmd).CombinedOutput(); err == nil || !strings.Contains(string(out), "script path is empty") {
		t.Fatalf("expected empty expr diagnostic, got err=%v out=%s", err, out)
	}

	baseTmp := t.TempDir()
	scratchDir := filepath.Join(baseTmp, "it's scratch dir")
	demoDir := filepath.Join(scratchDir, "demo")
	if err := os.MkdirAll(demoDir, 0o755); err != nil {
		t.Fatalf("mkdir demo dir: %v", err)
	}
	scriptPath := filepath.Join(demoDir, "run.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nset -eu\nprintf 'demo ok\\n'\n"), 0o755); err != nil {
		t.Fatalf("write run.sh: %v", err)
	}

	argsFile := filepath.Join(baseTmp, "expr-args.txt")
	stubDir := t.TempDir()
	writeTempExecutable(t, stubDir, "shellcheck", "#!/bin/sh\nprintf '%s\n' \"$@\" > "+ShellQuote(argsFile)+"\nexit 0\n")

	exprCmd := "set -eu\n" + BuildShellCheckScriptExprCommand(ScratchShellPath("demo/run.sh"))
	cmd := exec.Command("/bin/sh", "-c", exprCmd)
	cmd.Env = []string{
		"PATH=" + stubDir + string(os.PathListSeparator) + "/usr/bin:/bin",
		EnvScratchDir + "=" + scratchDir,
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("BuildShellCheckScriptExprCommand pass failed: %v\n%s", err, out)
	}

	gotArgsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read recorded args: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(gotArgsBytes)), "\n")
	wantArgs := []string{"-S", "warning", "--", scriptPath}
	if strings.Join(gotArgs, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Fatalf("shellcheck expr args = %q, want %q", gotArgs, wantArgs)
	}

	// Failing stub shellcheck must surface diagnostics and fail non-zero.
	failDir := t.TempDir()
	writeTempExecutable(t, failDir, "shellcheck", "#!/bin/sh\nprintf 'SC2086: Double quote to prevent globbing\\n'\nexit 1\n")
	failCmd := exec.Command("/bin/sh", "-c", exprCmd)
	failCmd.Env = []string{
		"PATH=" + failDir + string(os.PathListSeparator) + "/usr/bin:/bin",
		EnvScratchDir + "=" + scratchDir,
	}
	out, err := failCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected failure when stub shellcheck exits 1, got success: %s", out)
	}
	if !strings.Contains(string(out), "SC2086: Double quote to prevent globbing") || !strings.Contains(string(out), "shellcheck validation failed") {
		t.Fatalf("expected actionable shellcheck expr diagnostics, got: %s", out)
	}

	// Fallback to sh -n when shellcheck is absent works with expanded scratch path.
	shOnlyDir := makeShellsOnlyPathDir(t, "sh")
	fallbackCmd := exec.Command("/bin/sh", "-c", exprCmd)
	fallbackCmd.Env = []string{
		"PATH=" + shOnlyDir,
		EnvScratchDir + "=" + scratchDir,
	}
	out, err = fallbackCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("expected sh -n fallback pass on expr path, got %v: %s", err, out)
	}
	if !strings.Contains(string(out), "running syntax-only check (sh -n)") {
		t.Fatalf("expected sh -n fallback notice, got: %s", out)
	}
}
