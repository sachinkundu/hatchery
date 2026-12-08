package main

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTermshotCLI_StdinAndCommandExecution(t *testing.T) {
	dir := t.TempDir()

	t.Run("stdin to png", func(t *testing.T) {
		outPath := filepath.Join(dir, "nested", "stdin.png")
		var stderr bytes.Buffer
		err := run([]string{"--title", "Stdin Demo", "--prompt", "echo hi", "--out", outPath}, strings.NewReader("hello from stdin\n"), &stderr)
		if err != nil {
			t.Fatalf("run stdin png: %v (stderr=%s)", err, stderr.String())
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read png: %v", err)
		}
		if _, err := png.Decode(bytes.NewReader(data)); err != nil {
			t.Fatalf("invalid png output: %v", err)
		}
	})

	t.Run("command to svg", func(t *testing.T) {
		outPath := filepath.Join(dir, "cmd.svg")
		var stderr bytes.Buffer
		err := run([]string{"--title", "Cmd Demo", "--out", outPath, "--", "/bin/sh", "-c", "printf 'line1\\nline2\\n'"}, strings.NewReader(""), &stderr)
		if err != nil {
			t.Fatalf("run command svg: %v", err)
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read svg: %v", err)
		}
		if !strings.Contains(string(data), "line1") || !strings.Contains(string(data), "Cmd Demo") {
			t.Fatalf("unexpected svg content:\n%s", string(data))
		}
	})

	t.Run("command failure vs allow-error", func(t *testing.T) {
		outFail := filepath.Join(dir, "fail.png")
		var stderr bytes.Buffer
		if err := run([]string{"--out", outFail, "--", "/bin/sh", "-c", "echo boom >&2; exit 2"}, strings.NewReader(""), &stderr); err == nil {
			t.Fatal("expected error when command exits non-zero without --allow-error")
		}

		outAllowed := filepath.Join(dir, "allowed.png")
		if err := run([]string{"--allow-error", "--out", outAllowed, "--", "/bin/sh", "-c", "echo friendly error >&2; exit 2"}, strings.NewReader(""), &stderr); err != nil {
			t.Fatalf("expected --allow-error to succeed, got %v", err)
		}
		if _, err := os.Stat(outAllowed); err != nil {
			t.Fatalf("expected output png at %s: %v", outAllowed, err)
		}
	})

	t.Run("flag validation", func(t *testing.T) {
		var stderr bytes.Buffer
		if err := run([]string{}, strings.NewReader(""), &stderr); err == nil {
			t.Fatal("expected error when --out is missing")
		}
		if err := run([]string{"--out", filepath.Join(dir, "bad.jpg")}, strings.NewReader(""), &stderr); err == nil {
			t.Fatal("expected error on unsupported extension")
		}
	})
}
