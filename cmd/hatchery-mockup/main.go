package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultViewport      = "393x852"
	defaultDurationMS    = 2400
	defaultFPS           = 24
	defaultScale         = 2.0
	defaultMaxDim        = 1280
	maxDimensionBound    = 16384
	maxFPS               = 60
	maxScale             = 4.0
	maxAssetBytes        = 8 << 20
	defaultRenderTimeout = 2 * time.Minute
)

type renderConfig struct {
	InPath     string
	OutPath    string
	Viewport   string
	Board      string
	Width      int
	Height     int
	Mobile     bool
	DurationMS int
	FPS        int
	Scale      float64
	MaxDim     int
	Animated   bool
}

type validateConfig struct {
	Dir string
}

type cliDeps struct {
	capturer frameCapturer
	encoder  webpEncoder
	timeout  time.Duration
}

func defaultDeps() cliDeps {
	return cliDeps{
		capturer: &chromiumCapturer{},
		encoder:  newCLIWebPEncoder(),
		timeout:  defaultRenderTimeout,
	}
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr, defaultDeps()); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		_, _ = fmt.Fprintf(os.Stderr, "hatchery-mockup: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	if len(args) == 0 {
		writeUsage(stderr)
		return errors.New("subcommand required (render or validate)")
	}

	switch args[0] {
	case "-h", "--help", "help":
		writeUsage(stdout)
		return flag.ErrHelp
	case "render":
		cfg, err := parseRenderFlags(args[1:], stderr)
		if err != nil {
			return err
		}
		timeout := deps.timeout
		if timeout <= 0 {
			timeout = defaultRenderTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return executeRender(ctx, cfg, deps.capturer, deps.encoder)
	case "validate":
		cfg, err := parseValidateFlags(args[1:], stderr)
		if err != nil {
			return err
		}
		return validateStageDir(cfg.Dir)
	default:
		writeUsage(stderr)
		return fmt.Errorf("unknown subcommand %q (expected render or validate)", args[0])
	}
}

func writeUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintln(w, "  hatchery-mockup render --in <file.html> --out <file.png|file.webp> [--viewport 393x852] [--board WxH] [--duration-ms 2400] [--fps 24] [--scale 2] [--max-dim 1280]")
	_, _ = fmt.Fprintln(w, "  hatchery-mockup validate --dir <stage-dir>")
}

func parseRenderFlags(args []string, stderr io.Writer) (renderConfig, error) {
	fs := flag.NewFlagSet("render", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var cfg renderConfig
	fs.StringVar(&cfg.InPath, "in", "", "Input HTML file path")
	fs.StringVar(&cfg.OutPath, "out", "", "Output image path (.png or .webp)")
	fs.StringVar(&cfg.Viewport, "viewport", defaultViewport, "Viewport dimensions WxH")
	fs.StringVar(&cfg.Board, "board", "", "Optional multi-up board dimensions WxH override")
	fs.IntVar(&cfg.DurationMS, "duration-ms", defaultDurationMS, "Animation duration in milliseconds")
	fs.IntVar(&cfg.FPS, "fps", defaultFPS, "Animation frames per second")
	fs.Float64Var(&cfg.Scale, "scale", defaultScale, "Device scale factor")
	fs.IntVar(&cfg.MaxDim, "max-dim", defaultMaxDim, "Maximum output dimension on longest side")

	if err := fs.Parse(args); err != nil {
		return renderConfig{}, err
	}
	if fs.NArg() > 0 {
		return renderConfig{}, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	return validateRenderConfig(cfg)
}

func validateRenderConfig(cfg renderConfig) (renderConfig, error) {
	cfg.InPath = strings.TrimSpace(cfg.InPath)
	cfg.OutPath = strings.TrimSpace(cfg.OutPath)
	cfg.Viewport = strings.TrimSpace(cfg.Viewport)
	cfg.Board = strings.TrimSpace(cfg.Board)

	if cfg.InPath == "" {
		return renderConfig{}, errors.New("--in is required")
	}
	if cfg.OutPath == "" {
		return renderConfig{}, errors.New("--out is required")
	}
	ext := strings.ToLower(filepath.Ext(cfg.OutPath))
	switch ext {
	case ".png":
		cfg.Animated = false
	case ".webp":
		cfg.Animated = true
	default:
		return renderConfig{}, fmt.Errorf("unsupported --out extension %q (want .png or .webp)", ext)
	}

	dimSpec := cfg.Viewport
	cfg.Mobile = true
	if cfg.Board != "" {
		dimSpec = cfg.Board
		cfg.Mobile = false
	}
	w, h, err := parseDimensions(dimSpec)
	if err != nil {
		return renderConfig{}, fmt.Errorf("invalid dimensions %q: %w", dimSpec, err)
	}
	cfg.Width = w
	cfg.Height = h

	if err := validateRenderNumbers(cfg); err != nil {
		return renderConfig{}, err
	}
	return cfg, nil
}

func validateRenderNumbers(cfg renderConfig) error {
	if cfg.DurationMS <= 0 {
		return fmt.Errorf("--duration-ms must be positive, got %d", cfg.DurationMS)
	}
	if cfg.FPS <= 0 || cfg.FPS > maxFPS {
		return fmt.Errorf("--fps must be between 1 and %d, got %d", maxFPS, cfg.FPS)
	}
	if cfg.Scale <= 0 || cfg.Scale > maxScale {
		return fmt.Errorf("--scale must be > 0 and <= %.0f, got %g", maxScale, cfg.Scale)
	}
	if cfg.MaxDim <= 0 || cfg.MaxDim > maxDimensionBound {
		return fmt.Errorf("--max-dim must be between 1 and %d, got %d", maxDimensionBound, cfg.MaxDim)
	}
	return nil
}

func parseValidateFlags(args []string, stderr io.Writer) (validateConfig, error) {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var cfg validateConfig
	fs.StringVar(&cfg.Dir, "dir", "", "Design stage directory to validate")

	if err := fs.Parse(args); err != nil {
		return validateConfig{}, err
	}
	if fs.NArg() > 0 {
		return validateConfig{}, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	cfg.Dir = strings.TrimSpace(cfg.Dir)
	if cfg.Dir == "" {
		return validateConfig{}, errors.New("--dir is required")
	}
	return cfg, nil
}

func parseDimensions(spec string) (int, int, error) {
	normalized := strings.ToLower(strings.TrimSpace(spec))
	parts := strings.Split(normalized, "x")
	if len(parts) != 2 {
		return 0, 0, errors.New("expected WxH format (e.g. 393x852)")
	}
	w, err := strconv.Atoi(parts[0])
	if err != nil || w <= 0 || w > maxDimensionBound {
		return 0, 0, fmt.Errorf("invalid width %q", parts[0])
	}
	h, err := strconv.Atoi(parts[1])
	if err != nil || h <= 0 || h > maxDimensionBound {
		return 0, 0, fmt.Errorf("invalid height %q", parts[1])
	}
	return w, h, nil
}
