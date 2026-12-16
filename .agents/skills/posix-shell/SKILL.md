---
name: posix-shell
description: >-
  Write portable, fail-fast POSIX sh scripts that run cleanly across BusyBox ash,
  dash, macOS /bin/sh, and bash, and verify them with shellcheck. Use whenever
  authoring or reviewing shell scripts, demo runners, CI steps, or automation
  hooks targeting /bin/sh.
---

# Portable POSIX Shell Craft (`#!/bin/sh`)

Write scripts that behave identically under BusyBox `ash`, Debian `dash`, macOS `/bin/sh`, and `bash`.

## 1. Shebang & Strict Mode

- Always start with an explicit shebang: `#!/bin/sh` for portable POSIX scripts (use `#!/usr/bin/env bash` only when `bash` is guaranteed in the runtime environment and bash features are genuinely needed).
- Enable `set -eu` right after the shebang:
  - `-e` exits immediately on an unchecked non-zero command.
  - `-u` fails on expansion of unset variables.
- Do **not** use `set -o pipefail` under `#!/bin/sh`; it is non-POSIX and fails in `dash` and older BusyBox `ash`.
- Provide defaults for optional environment variables with `${VAR:-}` or `${VAR:-default}` so `set -u` never aborts on legitimate empty inputs.

## 2. `set -e` Suppression Traps

`set -e` is **disabled** in three easy-to-miss places:

1. **Left-hand side of `&&` and `||`, and negated `!` commands:**
   - Only the last command of an `&&`/`||` list can trigger `set -e`. A failure in an earlier element is swallowed.
   - Inside `if cond; then a && b; fi`, a failure in `a` does **not** trigger `set -e` — `a && b` simply stops before `b`, and when it is not a standalone command or is followed by other logic/conditionals, failures can silently slip past `set -e` (whereas if `a && b` is the last command of a script or function and `a` fails, the script/function still exits non-zero).
   - Prefer explicit newline-separated statements inside `if` blocks over chained `&&` / `||`:
     ```sh
     # Prefer:
     if [ -f "$cfg" ]; then
       step_a
       step_b
     fi

     # Avoid:
     [ -f "$cfg" ] && step_a && step_b
     ```
     Notice that `[ -f "$cfg" ] && step_a` as the final line of a script or function also exits `1` when `$cfg` does not exist.
2. **Functions called in conditionals or `&&`/`||` lists:**
   - Calling `if run_setup; then ...` or `run_setup && ok=1` disables `set -e` for the **entire body** of `run_setup` (and every function it calls), so failing commands inside `run_setup` silently continue.
   - Run fallible functions as standalone commands, or check every internal command explicitly (`cmd || return 1`).
3. **Command substitution masked by `export` / `readonly` / `local`:**
   - `val=$(failing_cmd)` exits under `set -e`, whereas `export val=$(failing_cmd)` returns `0` (the status of `export`). Always assign first, then export:
     ```sh
     val=$(failing_cmd)
     export val
     ```

## 3. Quoting, Word Splitting & Option Termination

- Double-quote every parameter and command expansion: `"$var"`, `"$@"`, `"$(cmd)"`.
- Never iterate over `$(ls ...)` or unquoted command output. Use shell globs with an existence guard or `while IFS= read -r`:
  ```sh
  for f in ./*.log; do
    [ -e "$f" ] || continue
    process "$f"
  done
  ```
- Pass `--` before variable path or pattern operands (`rm -rf -- "$dir"`, `grep -F -- "$pat" "$file"`, `mv -- "$src" "$dst"`) so values starting with `-` are never parsed as flags.
- Quote `IFS= read -r line` whenever reading lines so leading/trailing whitespace and backslashes are preserved.

## 4. `printf` Over `echo`

- `echo` behavior varies across shells and implementations (`-n`, `-e`, and backslash escapes like `\n` or `\t`).
- Always use `printf '%s\n' "$value"` for arbitrary text and `printf 'status=%s count=%d\n' "$status" "$count"` for formatted output.
- Never pass a variable as the format string (`printf "$msg"` breaks on `%`); always pass an explicit format literal (`printf '%s\n' "$msg"`).

## 5. Temporary Files & `trap` Cleanup

- Create temporary files and directories with `mktemp` / `mktemp -d`, never predictable `/tmp/name.$$` paths.
- Install a cleanup trap immediately after creating the temp path, and keep the cleanup variable global and immutable for the trap's lifetime:
  ```sh
  tmpdir=$(mktemp -d)
  cleanup() {
    rm -rf -- "$tmpdir"
  }
  trap cleanup EXIT INT TERM
  ```
- Avoid double-quoted traps containing mutable expressions; use single quotes or a dedicated `cleanup` function.

## 6. Avoid Bashisms Under `#!/bin/sh`

| Bashism (avoid in `#!/bin/sh`) | Portable POSIX `sh` |
| :--- | :--- |
| `[[ "$a" == foo* ]]` | `case "$a" in foo*) ... ;; esac` |
| `[ "$a" == "$b" ]` | `[ "$a" = "$b" ]` |
| `local arr=(a b)` / `${arr[@]}` | Positional parameters `set -- a b` + `"$@"` |
| `source ./lib.sh` | `. ./lib.sh` |
| `function foo() { ...; }` | `foo() { ...; }` |
| `cmd <<< "$text"` | `printf '%s\n' "$text" \| cmd` |
| `diff <(cmd1) <(cmd2)` | Write to `"$tmpdir/a"` and `"$tmpdir/b"` |
| `echo -e "a\nb"` / `$'\n'` | `printf 'a\nb\n'` |
| `local x` | Supported in ash/dash/bash, but avoid `local x=$(cmd)` masking; split declaration & assignment or prefix helper vars (`_fn_x`) for strict POSIX |
| `${var/old/new}` / `${var,,}` | `sed` / `tr` (standard `${var#pfx}`, `${var%sfx}`, `${var:-def}` are POSIX) |

## 7. Static Verification

Before finishing any shell script edit:

1. Run `shellcheck -S warning -- <script>` (or `shellcheck -s sh -S warning -- <script>` to enforce POSIX `sh` regardless of shebang).
2. If `shellcheck` is not installed in the current environment, run `sh -n -- <script>` as a minimum syntax check.
3. Fix root causes rather than suppressing diagnostics. If a `# shellcheck disable=SCxxxx` directive is truly unavoidable, place it directly above the affected line with a brief reason.
