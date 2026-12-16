package workflowrt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// BuildShellCheckScriptCommand returns a portable POSIX sh command that
// validates scriptPath with `shellcheck -S warning` when shellcheck is
// installed, falling back to `sh -n` syntax checking when shellcheck is
// unavailable (for example, in an older guest rootfs image). The returned
// command works both standalone and embedded inside a larger `set -eu` script,
// failing fast with actionable diagnostics on missing files, syntax errors, or
// ShellCheck warnings.
//
// scriptPath is treated as a literal filesystem path and single-quoted via
// ShellQuote.
func BuildShellCheckScriptCommand(scriptPath string) string {
	trimmed := strings.TrimSpace(scriptPath)
	if trimmed == "" {
		return `printf 'shellcheck validation failed: script path is empty\n' >&2; exit 1`
	}
	quoted := ShellQuote(trimmed)
	lines := []string{
		fmt.Sprintf(`if [ ! -f %s ]; then printf 'shellcheck validation failed: script not found: %%s\n' %s >&2; exit 1; fi`, quoted, quoted),
		`if command -v shellcheck >/dev/null 2>&1; then`,
		fmt.Sprintf(`  if ! shellcheck -S warning -- %s; then`, quoted),
		fmt.Sprintf(`    printf 'shellcheck validation failed for %%s (fix warnings/errors above)\n' %s >&2`, quoted),
		`    exit 1`,
		`  fi`,
		`else`,
		fmt.Sprintf(`  if ! sh -n -- %s; then`, quoted),
		fmt.Sprintf(`    printf 'POSIX syntax check (sh -n) failed for %%s (shellcheck not installed)\n' %s >&2`, quoted),
		`    exit 1`,
		`  fi`,
		`fi`,
	}
	return strings.Join(lines, "\n")
}

// ValidateShellScript validates a local shell script at scriptPath using
// `shellcheck -S warning` when shellcheck is on PATH, falling back to `sh -n`
// when shellcheck is not installed. It returns nil on success or a descriptive
// error containing the tool's diagnostics on failure.
func ValidateShellScript(ctx context.Context, scriptPath string) error {
	return validateShellScriptWithLookPath(ctx, scriptPath, exec.LookPath)
}

func validateShellScriptWithLookPath(
	ctx context.Context,
	scriptPath string,
	lookPath func(string) (string, error),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(scriptPath)
	if trimmed == "" {
		return errors.New("shellcheck validation failed: script path is empty")
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		return fmt.Errorf("shellcheck validation failed for %s: %w", trimmed, err)
	}
	if info.IsDir() {
		return fmt.Errorf("shellcheck validation failed for %s: path is a directory", trimmed)
	}

	toolName, cmdPath, args, err := resolveShellCheckCommand(lookPath, trimmed)
	if err != nil {
		return fmt.Errorf("shellcheck validation failed for %s: %w", trimmed, err)
	}

	cmd := exec.CommandContext(ctx, cmdPath, args...) //nolint:gosec // G204: cmdPath comes from LookPath ("shellcheck" or "sh") and scriptPath is stat-validated after "--"
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		detail := strings.TrimSpace(string(out))
		if detail != "" {
			return fmt.Errorf("%s failed for %s: %w\n%s", toolName, trimmed, runErr, detail)
		}
		return fmt.Errorf("%s failed for %s: %w", toolName, trimmed, runErr)
	}
	return nil
}

func resolveShellCheckCommand(
	lookPath func(string) (string, error),
	scriptPath string,
) (toolName, cmdPath string, args []string, err error) {
	scPath, lookErr := lookPath("shellcheck")
	if lookErr == nil && strings.TrimSpace(scPath) != "" {
		return "shellcheck", scPath, []string{"-S", "warning", "--", scriptPath}, nil
	}
	if lookErr != nil && !errors.Is(lookErr, exec.ErrNotFound) {
		return "", "", nil, fmt.Errorf("lookup shellcheck: %w", lookErr)
	}

	shPath, shErr := lookPath("sh")
	if shErr != nil {
		return "", "", nil, fmt.Errorf("shellcheck not found and sh fallback unavailable: %w", shErr)
	}
	return "sh -n", shPath, []string{"-n", "--", scriptPath}, nil
}
