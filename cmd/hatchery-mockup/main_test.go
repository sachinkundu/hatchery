package main

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRenderFlags(t *testing.T) {
	t.Run("defaults for static PNG", func(t *testing.T) {
		var stderr bytes.Buffer
		cfg, err := parseRenderFlags([]string{"--in", "board.html", "--out", "out.png"}, &stderr)
		if err != nil {
			t.Fatalf("parseRenderFlags failed: %v", err)
		}
		if cfg.Width != 393 || cfg.Height != 852 || !cfg.Mobile {
			t.Fatalf("unexpected viewport config: %+v", cfg)
		}
		if cfg.DurationMS != 2400 || cfg.FPS != 24 || cfg.Scale != 2.0 || cfg.MaxDim != 1280 || cfg.Animated {
			t.Fatalf("unexpected defaults: %+v", cfg)
		}
	})

	t.Run("board override disables mobile and webp sets animated", func(t *testing.T) {
		var stderr bytes.Buffer
		cfg, err := parseRenderFlags([]string{
			"--in", "motion.html",
			"--out", "preview-motion.webp",
			"--board", "1200x900",
			"--duration-ms", "1800",
			"--fps", "30",
			"--scale", "1.5",
			"--max-dim", "1024",
		}, &stderr)
		if err != nil {
			t.Fatalf("parseRenderFlags failed: %v", err)
		}
		if cfg.Width != 1200 || cfg.Height != 900 || cfg.Mobile {
			t.Fatalf("expected board override 1200x900 mobile=false, got %+v", cfg)
		}
		if !cfg.Animated || cfg.DurationMS != 1800 || cfg.FPS != 30 || cfg.Scale != 1.5 || cfg.MaxDim != 1024 {
			t.Fatalf("unexpected animated config: %+v", cfg)
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		badArgs := [][]string{
			{"--out", "a.png"},
			{"--in", "a.html"},
			{"--in", "a.html", "--out", "a.jpg"},
			{"--in", "a.html", "--out", "a.png", "--viewport", "bad"},
			{"--in", "a.html", "--out", "a.png", "--board", "0x852"},
			{"--in", "a.html", "--out", "a.png", "--duration-ms", "0"},
			{"--in", "a.html", "--out", "a.png", "--fps", "0"},
			{"--in", "a.html", "--out", "a.png", "--scale", "0"},
			{"--in", "a.html", "--out", "a.png", "--max-dim", "0"},
			{"--in", "a.html", "--out", "a.png", "extra-pos"},
		}
		for i, args := range badArgs {
			var stderr bytes.Buffer
			if _, err := parseRenderFlags(args, &stderr); err == nil {
				t.Errorf("case %d (%v): expected error, got nil", i, args)
			}
		}
	})
}

func TestParseValidateFlags(t *testing.T) {
	var stderr bytes.Buffer
	cfg, err := parseValidateFlags([]string{"--dir", ".hatchery/design/proposal"}, &stderr)
	if err != nil {
		t.Fatalf("parseValidateFlags failed: %v", err)
	}
	if cfg.Dir != ".hatchery/design/proposal" {
		t.Fatalf("got dir %q", cfg.Dir)
	}
	if _, err := parseValidateFlags(nil, &stderr); err == nil {
		t.Fatal("expected error when --dir is missing")
	}
	if _, err := parseValidateFlags([]string{"--dir", "x", "extra"}, &stderr); err == nil {
		t.Fatal("expected error on extra positional args")
	}
}

func TestRunCLI(t *testing.T) {
	var stdout, stderr bytes.Buffer

	if err := run(nil, &stdout, &stderr, cliDeps{}); err == nil {
		t.Fatal("expected error when no subcommand provided")
	}
	if err := run([]string{"--help"}, &stdout, &stderr, cliDeps{}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("expected flag.ErrHelp, got %v", err)
	}
	if err := run([]string{"unknown"}, &stdout, &stderr, cliDeps{}); err == nil || !strings.Contains(err.Error(), "unknown subcommand") {
		t.Fatalf("expected unknown subcommand error, got %v", err)
	}

	// Render subcommand via run()
	dir := t.TempDir()
	htmlPath := filepath.Join(dir, "card.html")
	outPath := filepath.Join(dir, "card.png")
	if err := os.WriteFile(htmlPath, []byte(`<html><body>Hello</body></html>`), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := cliDeps{
		capturer: &stubCapturer{frames: [][]byte{makeTestPNG(t, 400, 800, false)}},
		encoder:  &stubEncoder{},
	}
	if err := run([]string{"render", "--in", htmlPath, "--out", outPath}, &stdout, &stderr, deps); err != nil {
		t.Fatalf("run render failed: %v", err)
	}
	if _, err := os.Stat(outPath); err != nil {
		t.Fatalf("expected output file %s to exist: %v", outPath, err)
	}

	// Validate subcommand via run()
	stageDir := writeValidStageDir(t)
	if err := run([]string{"validate", "--dir", stageDir}, &stdout, &stderr, cliDeps{}); err != nil {
		t.Fatalf("run validate failed: %v", err)
	}
}
