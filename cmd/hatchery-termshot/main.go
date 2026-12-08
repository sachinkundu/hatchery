package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"hatchery/internal/termshot"
)

const (
	maxInputBytes  = 2 << 20
	defaultTimeout = 2 * time.Minute
)

type cliConfig struct {
	outPath    string
	title      string
	prompt     string
	noPrompt   bool
	allowError bool
	cols       int
	maxLines   int
	timeout    time.Duration
	cmdArgs    []string
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stderr); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "termshot: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stderr io.Writer) error {
	cfg, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	raw, prompt, err := captureInput(cfg, stdin)
	if err != nil {
		return err
	}
	return writeRendered(cfg, raw, prompt)
}

func parseFlags(args []string, stderr io.Writer) (cliConfig, error) {
	fs := flag.NewFlagSet("termshot", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var cfg cliConfig
	fs.StringVar(&cfg.outPath, "out", "", "Output image path (.png or .svg)")
	fs.StringVar(&cfg.title, "title", "Demo", "Window title displayed in header")
	fs.StringVar(&cfg.prompt, "prompt", "", "Optional prompt command line displayed above output")
	fs.BoolVar(&cfg.noPrompt, "no-prompt", false, "Suppress the $ command header line")
	fs.BoolVar(&cfg.allowError, "allow-error", false, "Render output and exit 0 even if command exits non-zero")
	fs.IntVar(&cfg.cols, "cols", 96, "Maximum terminal columns before wrapping")
	fs.IntVar(&cfg.maxLines, "max-lines", 48, "Maximum rendered lines before truncation")
	fs.DurationVar(&cfg.timeout, "timeout", defaultTimeout, "Command execution timeout")

	if err := fs.Parse(args); err != nil {
		return cliConfig{}, err
	}
	if strings.TrimSpace(cfg.outPath) == "" {
		return cliConfig{}, errors.New("--out is required (.png or .svg)")
	}
	ext := strings.ToLower(filepath.Ext(cfg.outPath))
	if ext != ".png" && ext != ".svg" {
		return cliConfig{}, fmt.Errorf("unsupported output extension %q (want .png or .svg)", ext)
	}
	cfg.cmdArgs = fs.Args()
	return cfg, nil
}

func captureInput(cfg cliConfig, stdin io.Reader) (string, string, error) {
	if len(cfg.cmdArgs) == 0 {
		data, err := io.ReadAll(io.LimitReader(stdin, maxInputBytes))
		if err != nil {
			return "", "", fmt.Errorf("read stdin: %w", err)
		}
		prompt := strings.TrimSpace(cfg.prompt)
		if cfg.noPrompt {
			prompt = ""
		}
		return string(data), prompt, nil
	}

	raw, cmdErr := executeCommand(cfg.cmdArgs, cfg.timeout)
	if cmdErr != nil && !cfg.allowError {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			return "", "", fmt.Errorf("command failed: %w\n%s", cmdErr, trimmed)
		}
		return "", "", fmt.Errorf("command failed: %w", cmdErr)
	}

	prompt := strings.TrimSpace(cfg.prompt)
	if prompt == "" && !cfg.noPrompt {
		prompt = strings.Join(cfg.cmdArgs, " ")
	}
	if cfg.noPrompt {
		prompt = ""
	}
	return raw, prompt, nil
}

func executeCommand(cmdArgs []string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var cmd *exec.Cmd
	if len(cmdArgs) == 1 && strings.ContainsAny(cmdArgs[0], " \t|&;<>()$`\"'") {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", cmdArgs[0]) //nolint:gosec // termshot intentionally executes operator/demo commands
	} else {
		cmd = exec.CommandContext(ctx, cmdArgs[0], cmdArgs[1:]...) //nolint:gosec // termshot intentionally executes operator/demo commands
	}
	cmd.Env = commandEnv(os.Environ())

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	data := out.Bytes()
	if len(data) > maxInputBytes {
		data = data[:maxInputBytes]
	}
	return string(data), err
}

func commandEnv(base []string) []string {
	env := make([]string, 0, len(base)+1)
	hasTerm := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "NO_COLOR=") {
			continue
		}
		if strings.HasPrefix(kv, "TERM=") {
			env = append(env, "TERM=xterm-256color")
			hasTerm = true
			continue
		}
		env = append(env, kv)
	}
	if !hasTerm {
		env = append(env, "TERM=xterm-256color")
	}
	return env
}

func writeRendered(cfg cliConfig, raw, prompt string) error {
	cleanOut := filepath.Clean(cfg.outPath)
	if err := os.MkdirAll(filepath.Dir(cleanOut), 0750); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	var buf bytes.Buffer
	opts := termshot.Options{
		Title:    cfg.title,
		Prompt:   prompt,
		Cols:     cfg.cols,
		MaxLines: cfg.maxLines,
	}
	if strings.EqualFold(filepath.Ext(cleanOut), ".svg") {
		if err := termshot.RenderSVG(&buf, raw, opts); err != nil {
			return err
		}
	} else {
		if err := termshot.RenderPNG(&buf, raw, opts); err != nil {
			return err
		}
	}
	if err := os.WriteFile(cleanOut, buf.Bytes(), 0600); err != nil {
		return fmt.Errorf("write %s: %w", cleanOut, err)
	}
	return nil
}
