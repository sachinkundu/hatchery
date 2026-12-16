package workflowrt

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
)

// BuildShellCheckScriptCommand returns a portable POSIX sh command that
// validates scriptPath with `shellcheck -S warning` when shellcheck is
// installed, falling back to syntax-only checking (`bash -n` for bash shebangs
// when bash is available, otherwise `sh -n`) with a stderr notice when
// shellcheck is unavailable (for example, in an older guest rootfs image). The
// returned command works both standalone and embedded inside a larger `set -eu`
// script, failing fast with actionable diagnostics on missing files, syntax
// errors, or ShellCheck warnings.
//
// scriptPath is treated as a literal filesystem path and single-quoted via
// ShellQuote.
func BuildShellCheckScriptCommand(scriptPath string) string {
	trimmed := strings.TrimSpace(scriptPath)
	if trimmed == "" {
		return `printf 'shellcheck validation failed: script path is empty\n' >&2; exit 1`
	}
	return buildShellCheckCommandForExpr(ShellQuote(trimmed))
}

// BuildShellCheckScriptExprCommand returns the same POSIX sh validation snippet
// as BuildShellCheckScriptCommand, except scriptPathExpr is an already-quoted
// shell expression (such as workflowrt.ScratchShellPath("demo/run.sh")) that
// expands at shell runtime rather than being single-quoted as a literal path.
//
// The expression is evaluated once into `_sc_path` and referenced via
// `"$_sc_path"` so variable expansion works cleanly in both POSIX sh and zsh
// without double-quoting breakage.
func BuildShellCheckScriptExprCommand(scriptPathExpr string) string {
	trimmed := strings.TrimSpace(scriptPathExpr)
	if trimmed == "" {
		return `printf 'shellcheck validation failed: script path is empty\n' >&2; exit 1`
	}
	return buildShellCheckCommandForExpr(trimmed)
}

func buildShellCheckCommandForExpr(scriptPathExpr string) string {
	lines := []string{
		fmt.Sprintf(`_sc_path=%s`, scriptPathExpr),
		`if [ -z "$_sc_path" ]; then printf 'shellcheck validation failed: script path is empty\n' >&2; exit 1; fi`,
		`if [ ! -f "$_sc_path" ]; then printf 'shellcheck validation failed: script not found: %s\n' "$_sc_path" >&2; exit 1; fi`,
		`if command -v shellcheck >/dev/null 2>&1; then`,
		`  if ! shellcheck -S warning -- "$_sc_path"; then`,
		`    printf 'shellcheck validation failed for %s (fix warnings/errors above)\n' "$_sc_path" >&2`,
		`    exit 1`,
		`  fi`,
		`else`,
		`  _sc_shebang=""`,
		`  IFS= read -r _sc_shebang < "$_sc_path" || true`,
		`  _sc_cr=$(printf '\r')`,
		`  _sc_shebang=${_sc_shebang%"$_sc_cr"}`,
		`  _sc_shell="sh"`,
		`  case "$_sc_shebang" in`,
		`    '#!'*/bash|'#!'*/bash[[:space:]]*|'#!'*[[:space:]]bash|'#!'*[[:space:]]bash[[:space:]]*)`,
		`      if command -v bash >/dev/null 2>&1; then`,
		`        _sc_shell="bash"`,
		`      fi`,
		`      ;;`,
		`  esac`,
		`  printf 'note: shellcheck not installed; running syntax-only check (%s -n) on %s\n' "$_sc_shell" "$_sc_path" >&2`,
		`  if ! "$_sc_shell" -n -- "$_sc_path"; then`,
		`    printf 'syntax check (%s -n) failed for %s (shellcheck not installed)\n' "$_sc_shell" "$_sc_path" >&2`,
		`    exit 1`,
		`  fi`,
		`fi`,
	}
	return strings.Join(lines, "\n")
}

// ValidateShellScript validates a local shell script at scriptPath using
// `shellcheck -S warning` when shellcheck is on PATH, falling back to
// shebang-aware syntax checking (`bash -n` for bash shebangs when bash is
// installed, otherwise `sh -n`) with a stderr notice when shellcheck is not
// installed. It returns nil on success or a descriptive error containing the
// tool's diagnostics on failure.
func ValidateShellScript(ctx context.Context, scriptPath string) error {
	return validateShellScriptWithDeps(ctx, scriptPath, exec.LookPath, os.Stderr)
}

func validateShellScriptWithDeps(
	ctx context.Context,
	scriptPath string,
	lookPath func(string) (string, error),
	stderr io.Writer,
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
	if toolName != "shellcheck" && stderr != nil {
		_, _ = fmt.Fprintf(stderr, "note: shellcheck not installed; running syntax-only check (%s) on %s\n", toolName, trimmed)
	}

	cmd := exec.CommandContext(ctx, cmdPath, args...) //nolint:gosec // G204: cmdPath comes from LookPath ("shellcheck", "bash", or "sh") and scriptPath is stat-validated after "--"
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

	if hasBashShebang(scriptPath) {
		bashPath, bashErr := lookPath("bash")
		if bashErr == nil && strings.TrimSpace(bashPath) != "" {
			return "bash -n", bashPath, []string{"-n", "--", scriptPath}, nil
		}
		if bashErr != nil && !errors.Is(bashErr, exec.ErrNotFound) {
			return "", "", nil, fmt.Errorf("lookup bash: %w", bashErr)
		}
	}

	shPath, shErr := lookPath("sh")
	if shErr != nil {
		return "", "", nil, fmt.Errorf("shellcheck not found and sh fallback unavailable: %w", shErr)
	}
	return "sh -n", shPath, []string{"-n", "--", scriptPath}, nil
}

func hasBashShebang(scriptPath string) bool {
	f, err := os.Open(scriptPath) //nolint:gosec // G304: scriptPath was stat-validated by caller
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	line, readErr := bufio.NewReader(f).ReadString('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false
	}
	return isBashShebangLine(line)
}

func isBashShebangLine(line string) bool {
	trimmed := strings.TrimSpace(strings.TrimRight(line, "\r\n"))
	rest, ok := strings.CutPrefix(trimmed, "#!")
	if !ok {
		return false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return false
	}
	interp := path.Base(fields[0])
	if interp == "bash" {
		return true
	}
	if interp != "env" {
		return false
	}
	for _, tok := range fields[1:] {
		if strings.HasPrefix(tok, "-") || strings.Contains(tok, "=") {
			continue
		}
		return path.Base(tok) == "bash"
	}
	return false
}
