package packs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"hatchery/internal/prompts"
)

// Built-in platform, runner, CI mode, and UI design provider constants.
const (
	DefaultPlatform = "default"

	RunnerFirecracker = "firecracker"
	RunnerMacOS       = "macos"

	CIModeLocal = "local"
	CIModeForge = "forge"

	UIDesignProviderNone   = "none"
	UIDesignProviderMobbin = "mobbin"

	manifestFilename = "pack.yaml"
	minViewportDim   = 100
	maxViewportDim   = 4096
)

var (
	packNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	viewportRe = regexp.MustCompile(`^(\d{3,4})x(\d{3,4})$`)
	toolNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,63}$`)
)

// PackConventions declares default repository file paths and commands for a platform pack.
type PackConventions struct {
	AgentsMD          string `yaml:"agents_md"`
	OpenSpecConfig    string `yaml:"openspec_config"`
	Makefile          string `yaml:"makefile"`
	SetupCommand      string `yaml:"setup_command"`
	FastVerifyCommand string `yaml:"fast_verify_command"`
	VerifyCommand     string `yaml:"verify_command"`
	DesignSystemPath  string `yaml:"design_system_path"`
	ScreensPath       string `yaml:"screens_path"`
}

// PackConfig is the validated schema of a platform pack's pack.yaml manifest.
type PackConfig struct {
	Name             string          `yaml:"name"`
	Runner           string          `yaml:"runner"`
	CIMode           string          `yaml:"ci_mode"`
	Viewport         string          `yaml:"viewport"`
	UIDesignProvider string          `yaml:"ui_design_provider"`
	RequiresTools    []string        `yaml:"requires_tools"`
	Conventions      PackConventions `yaml:"conventions"`
}

// Pack bundles a validated platform PackConfig with its hat markdown guides.
type Pack struct {
	Config PackConfig
	guides map[Hat]string
	tools  map[string]struct{}
}

// HatGuide returns the markdown guide for hat, or an empty string for HatNone or unknown hats.
func (p Pack) HatGuide(hat Hat) string {
	if hat == HatNone || len(p.guides) == 0 {
		return ""
	}
	return p.guides[hat]
}

// StageGuide returns the markdown guide for the hat mapped to stage, or an empty string
// when the stage is hat-neutral or unknown.
func (p Pack) StageGuide(stage prompts.Name) string {
	hat, ok := StageHat(stage)
	if !ok {
		return ""
	}
	return p.HatGuide(hat)
}

// HasTool reports whether tool is declared in the pack's requires_tools list (case-insensitive).
func (p Pack) HasTool(tool string) bool {
	key := strings.ToLower(strings.TrimSpace(tool))
	if key == "" {
		return false
	}
	if p.tools != nil {
		_, ok := p.tools[key]
		return ok
	}
	for _, candidate := range p.Config.RequiresTools {
		if strings.EqualFold(strings.TrimSpace(candidate), key) {
			return true
		}
	}
	return false
}

func (p Pack) clone() Pack {
	cloned := p
	cloned.Config.RequiresTools = slices.Clone(p.Config.RequiresTools)
	return cloned
}

func buildPack(cfg PackConfig, guides map[Hat]string) Pack {
	toolSet := make(map[string]struct{}, len(cfg.RequiresTools))
	for _, tool := range cfg.RequiresTools {
		toolSet[strings.ToLower(tool)] = struct{}{}
	}
	return Pack{
		Config: cfg,
		guides: guides,
		tools:  toolSet,
	}
}

func parsePackConfig(dirName string, raw []byte) (PackConfig, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return PackConfig{}, fmt.Errorf("packs: %q %s is empty", dirName, manifestFilename)
	}

	var cfg PackConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return PackConfig{}, fmt.Errorf("packs: parse %q %s: %w", dirName, manifestFilename, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return PackConfig{}, fmt.Errorf("packs: %q %s must contain a single YAML document", dirName, manifestFilename)
	}

	return validatePackConfig(dirName, cfg)
}

func validatePackConfig(dirName string, cfg PackConfig) (PackConfig, error) {
	name := strings.ToLower(strings.TrimSpace(cfg.Name))
	if err := validatePackName(name); err != nil {
		return PackConfig{}, fmt.Errorf("packs: %q manifest name: %w", dirName, err)
	}
	if name != dirName {
		return PackConfig{}, fmt.Errorf("packs: directory %q does not match manifest name %q", dirName, name)
	}
	cfg.Name = name

	runner, err := validateRunner(name, cfg.Runner)
	if err != nil {
		return PackConfig{}, err
	}
	cfg.Runner = runner

	ciMode, err := validateCIMode(name, cfg.CIMode)
	if err != nil {
		return PackConfig{}, err
	}
	cfg.CIMode = ciMode

	viewport, err := validateViewport(name, cfg.Viewport)
	if err != nil {
		return PackConfig{}, err
	}
	cfg.Viewport = viewport

	provider, err := validateUIDesignProvider(name, cfg.UIDesignProvider)
	if err != nil {
		return PackConfig{}, err
	}
	cfg.UIDesignProvider = provider

	tools, err := validateRequiredTools(name, cfg.RequiresTools)
	if err != nil {
		return PackConfig{}, err
	}
	cfg.RequiresTools = tools

	conventions, err := validateConventions(name, cfg.Conventions)
	if err != nil {
		return PackConfig{}, err
	}
	cfg.Conventions = conventions

	return cfg, nil
}

func validatePackName(name string) error {
	if name == "" {
		return errors.New("must not be empty")
	}
	if !packNameRe.MatchString(name) {
		return fmt.Errorf("invalid pack name %q (must match %s)", name, packNameRe.String())
	}
	return nil
}

func validateRunner(packName, raw string) (string, error) {
	runner := strings.ToLower(strings.TrimSpace(raw))
	switch runner {
	case RunnerFirecracker, RunnerMacOS:
		return runner, nil
	case "":
		return "", fmt.Errorf("packs: %q runner is required", packName)
	default:
		return "", fmt.Errorf("packs: %q has unsupported runner %q", packName, raw)
	}
}

func validateCIMode(packName, raw string) (string, error) {
	ciMode := strings.ToLower(strings.TrimSpace(raw))
	switch ciMode {
	case CIModeLocal, CIModeForge:
		return ciMode, nil
	case "":
		return "", fmt.Errorf("packs: %q ci_mode is required", packName)
	default:
		return "", fmt.Errorf("packs: %q has unsupported ci_mode %q", packName, raw)
	}
}

func validateViewport(packName, raw string) (string, error) {
	return validateViewportWithContext(fmt.Sprintf("packs: %q", packName), "viewport", raw)
}

func validateViewportWithContext(prefix, field, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	m := viewportRe.FindStringSubmatch(trimmed)
	if len(m) != 3 {
		return "", fmt.Errorf("%s has invalid %s %q (expected WxH, e.g. 393x852)", prefix, field, raw)
	}
	w, errW := strconv.Atoi(m[1])
	h, errH := strconv.Atoi(m[2])
	if errW != nil || errH != nil || w < minViewportDim || w > maxViewportDim || h < minViewportDim || h > maxViewportDim {
		return "", fmt.Errorf("%s %s %q dimensions must be between %d and %d", prefix, field, raw, minViewportDim, maxViewportDim)
	}
	return fmt.Sprintf("%dx%d", w, h), nil
}

func validateUIDesignProvider(packName, raw string) (string, error) {
	provider := strings.ToLower(strings.TrimSpace(raw))
	switch provider {
	case "", UIDesignProviderNone, UIDesignProviderMobbin:
		return provider, nil
	default:
		return "", fmt.Errorf("packs: %q has unsupported ui_design_provider %q", packName, raw)
	}
}

func validateRequiredTools(packName string, tools []string) ([]string, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(tools))
	out := make([]string, 0, len(tools))
	for _, raw := range tools {
		tool := strings.TrimSpace(raw)
		if !toolNameRe.MatchString(tool) {
			return nil, fmt.Errorf("packs: %q has invalid requires_tools entry %q", packName, raw)
		}
		key := strings.ToLower(tool)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, tool)
	}
	return out, nil
}

func validateConventions(packName string, conv PackConventions) (PackConventions, error) {
	pathFields := []struct {
		name string
		dst  *string
	}{
		{name: "agents_md", dst: &conv.AgentsMD},
		{name: "openspec_config", dst: &conv.OpenSpecConfig},
		{name: "makefile", dst: &conv.Makefile},
		{name: "design_system_path", dst: &conv.DesignSystemPath},
		{name: "screens_path", dst: &conv.ScreensPath},
	}
	for _, field := range pathFields {
		clean, err := validateSafeRelPath(packName, field.name, *field.dst)
		if err != nil {
			return PackConventions{}, err
		}
		*field.dst = clean
	}

	cmdFields := []struct {
		name string
		dst  *string
	}{
		{name: "setup_command", dst: &conv.SetupCommand},
		{name: "fast_verify_command", dst: &conv.FastVerifyCommand},
		{name: "verify_command", dst: &conv.VerifyCommand},
	}
	for _, field := range cmdFields {
		clean, err := validateCommandField(packName, field.name, *field.dst)
		if err != nil {
			return PackConventions{}, err
		}
		*field.dst = clean
	}

	return conv, nil
}

func validateSafeRelPath(packName, field, raw string) (string, error) {
	return validateSafeRelPathWithContext(fmt.Sprintf("packs: %q conventions.%s", packName, field), raw)
}

func validateSafeRelPathWithContext(fieldLabel, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, "\\\x00") || hasDrivePrefix(trimmed) {
		return "", fmt.Errorf("%s must be a safe relative path: %q", fieldLabel, raw)
	}
	for seg := range strings.SplitSeq(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%s must not contain path traversal: %q", fieldLabel, raw)
		}
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == "" || !fs.ValidPath(clean) {
		return "", fmt.Errorf("%s is invalid: %q", fieldLabel, raw)
	}
	return clean, nil
}

func hasDrivePrefix(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func validateCommandField(packName, field, raw string) (string, error) {
	return validateCommandFieldWithContext(fmt.Sprintf("packs: %q conventions.%s", packName, field), raw)
}

func validateCommandFieldWithContext(fieldLabel, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.ContainsAny(trimmed, "\x00\r\n") {
		return "", fmt.Errorf("%s must be a single-line command", fieldLabel)
	}
	return trimmed, nil
}
