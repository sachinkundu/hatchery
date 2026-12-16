package packs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"gopkg.in/yaml.v3"

	"hatchery/internal/prompts"
)

const (
	projectHatcheryDir = ".hatchery"
	projectConfigPath  = ".hatchery/config.yaml"
	projectAgentsDir   = ".hatchery/agents"

	maxRepoConfigBytes int64 = 64 << 10 // 64 KiB
	maxAgentDeltaBytes int64 = 64 << 10 // 64 KiB
)

var canonicalAgentFiles = map[string]Hat{
	HatArchitect.Filename(): HatArchitect,
	HatBuilder.Filename():   HatBuilder,
	HatReviewer.Filename():  HatReviewer,
	HatQA.Filename():        HatQA,
}

// RepoUIDesignConfig holds optional target-repository UI design overrides from
// .hatchery/config.yaml.
type RepoUIDesignConfig struct {
	DesignSystemPath  string   `yaml:"design_system_path"`
	ScreensPath       string   `yaml:"screens_path"`
	MobbinCollections []string `yaml:"mobbin_collections"`
	MockupViewport    string   `yaml:"mockup_viewport"`
}

// RepoConfig holds optional target-repository overrides loaded from
// .hatchery/config.yaml.
type RepoConfig struct {
	SetupCommand      string             `yaml:"setup_command"`
	VerifyCommand     string             `yaml:"verify_command"`
	FastVerifyCommand string             `yaml:"fast_verify_command"`
	ExploreCommand    string             `yaml:"explore_command"`
	FocusHints        []string           `yaml:"focus_hints"`
	CommittedUITests  *bool              `yaml:"committed_ui_tests"`
	UIDesign          RepoUIDesignConfig `yaml:"ui_design"`
}

// ProjectDelta holds optional repository-level configuration and per-hat
// guidance markdown loaded from .hatchery/config.yaml and .hatchery/agents/*.md.
type ProjectDelta struct {
	HasConfig bool
	Config    RepoConfig
	Agents    map[Hat]string
}

// HasAgentDelta reports whether a non-empty markdown delta is loaded for hat.
func (d ProjectDelta) HasAgentDelta(hat Hat) bool {
	return d.AgentGuidance(hat) != ""
}

// AgentGuidance returns the trimmed markdown delta for hat, or an empty string
// for HatNone or hats without a loaded delta.
func (d ProjectDelta) AgentGuidance(hat Hat) string {
	if hat == HatNone || len(d.Agents) == 0 {
		return ""
	}
	return strings.TrimSpace(d.Agents[hat])
}

// StageDelta returns the project markdown delta for the hat mapped to stage, or
// an empty string when stage is hat-neutral, unknown, or has no project delta.
func (d ProjectDelta) StageDelta(stage prompts.Name) string {
	hat, ok := StageHat(stage)
	if !ok {
		return ""
	}
	return d.AgentGuidance(hat)
}

// LoadProjectDelta loads optional .hatchery/config.yaml and .hatchery/agents/*.md
// deltas from repoRoot using os.OpenRoot to prevent symlink escape and path traversal.
// If .hatchery/ does not exist in repoRoot, it returns an empty ProjectDelta and nil error.
func LoadProjectDelta(repoRoot string) (ProjectDelta, error) {
	trimmed := strings.TrimSpace(repoRoot)
	if trimmed == "" {
		return ProjectDelta{}, errors.New("packs: repo root must not be empty")
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		return ProjectDelta{}, fmt.Errorf("packs: stat repo root %q: %w", trimmed, err)
	}
	if !info.IsDir() {
		return ProjectDelta{}, fmt.Errorf("packs: repo root %q is not a directory", trimmed)
	}
	root, err := os.OpenRoot(trimmed)
	if err != nil {
		return ProjectDelta{}, fmt.Errorf("packs: open repo root %q: %w", trimmed, err)
	}
	defer func() { _ = root.Close() }()
	return LoadProjectDeltaFromFS(root.FS())
}

// LoadProjectDeltaFromFS loads optional .hatchery/config.yaml and
// .hatchery/agents/*.md deltas from fsys. If .hatchery/ does not exist, it
// returns an empty ProjectDelta and nil error.
func LoadProjectDeltaFromFS(fsys fs.FS) (ProjectDelta, error) {
	if fsys == nil {
		return ProjectDelta{}, errors.New("packs: filesystem must not be nil")
	}

	info, err := lstatFS(fsys, projectHatcheryDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ProjectDelta{}, nil
		}
		return ProjectDelta{}, fmt.Errorf("packs: stat %s: %w", projectHatcheryDir, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return ProjectDelta{}, fmt.Errorf("packs: symlink %q is not allowed", projectHatcheryDir)
	}
	if !info.IsDir() {
		return ProjectDelta{}, fmt.Errorf("packs: %q must be a directory", projectHatcheryDir)
	}

	var delta ProjectDelta

	hasCfg, cfg, err := loadRepoConfigFile(fsys)
	if err != nil {
		return ProjectDelta{}, err
	}
	delta.HasConfig = hasCfg
	delta.Config = cfg

	if err := loadProjectAgents(fsys, &delta); err != nil {
		return ProjectDelta{}, err
	}

	return delta, nil
}

func loadRepoConfigFile(fsys fs.FS) (bool, RepoConfig, error) {
	_, err := lstatFS(fsys, projectConfigPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, RepoConfig{}, nil
		}
		return false, RepoConfig{}, fmt.Errorf("packs: stat %s: %w", projectConfigPath, err)
	}

	raw, err := readRegularBounded(fsys, projectConfigPath, maxRepoConfigBytes)
	if err != nil {
		return false, RepoConfig{}, fmt.Errorf("packs: read %s: %w", projectConfigPath, err)
	}
	cfg, err := parseRepoConfig(raw)
	if err != nil {
		return false, RepoConfig{}, err
	}
	return true, cfg, nil
}

func parseRepoConfig(raw []byte) (RepoConfig, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return RepoConfig{}, nil
	}

	var cfg RepoConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return RepoConfig{}, nil
		}
		return RepoConfig{}, fmt.Errorf("packs: parse %s: %w", projectConfigPath, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return RepoConfig{}, fmt.Errorf("packs: %s must contain a single YAML document", projectConfigPath)
	}
	return validateRepoConfig(cfg)
}

func validateRepoConfig(cfg RepoConfig) (RepoConfig, error) {
	cmdFields := []struct {
		name string
		dst  *string
	}{
		{name: "setup_command", dst: &cfg.SetupCommand},
		{name: "verify_command", dst: &cfg.VerifyCommand},
		{name: "fast_verify_command", dst: &cfg.FastVerifyCommand},
		{name: "explore_command", dst: &cfg.ExploreCommand},
	}
	for _, field := range cmdFields {
		clean, err := validateCommandFieldWithContext(fmt.Sprintf("packs: %s %s", projectConfigPath, field.name), *field.dst)
		if err != nil {
			return RepoConfig{}, err
		}
		*field.dst = clean
	}

	hints, err := validateStringList(projectConfigPath, "focus_hints", cfg.FocusHints)
	if err != nil {
		return RepoConfig{}, err
	}
	cfg.FocusHints = hints

	ui, err := validateRepoUIDesignConfig(cfg.UIDesign)
	if err != nil {
		return RepoConfig{}, err
	}
	cfg.UIDesign = ui

	return cfg, nil
}

func validateRepoUIDesignConfig(ui RepoUIDesignConfig) (RepoUIDesignConfig, error) {
	designSystemPath, err := validateSafeRelPathWithContext(
		fmt.Sprintf("packs: %s ui_design.design_system_path", projectConfigPath),
		ui.DesignSystemPath,
	)
	if err != nil {
		return RepoUIDesignConfig{}, err
	}
	ui.DesignSystemPath = designSystemPath

	screensPath, err := validateSafeRelPathWithContext(
		fmt.Sprintf("packs: %s ui_design.screens_path", projectConfigPath),
		ui.ScreensPath,
	)
	if err != nil {
		return RepoUIDesignConfig{}, err
	}
	ui.ScreensPath = screensPath

	cols, err := validateStringList(projectConfigPath, "ui_design.mobbin_collections", ui.MobbinCollections)
	if err != nil {
		return RepoUIDesignConfig{}, err
	}
	ui.MobbinCollections = cols

	vp, err := validateViewportWithContext(
		fmt.Sprintf("packs: %s", projectConfigPath),
		"ui_design.mockup_viewport",
		ui.MockupViewport,
	)
	if err != nil {
		return RepoUIDesignConfig{}, err
	}
	ui.MockupViewport = vp

	return ui, nil
}

func validateStringList(source, field string, items []string) ([]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(items))
	for _, raw := range items {
		if strings.ContainsRune(raw, '\x00') {
			return nil, fmt.Errorf("packs: %s %s must not contain NUL bytes", source, field)
		}
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func loadProjectAgents(fsys fs.FS, dst *ProjectDelta) error {
	info, err := lstatFS(fsys, projectAgentsDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("packs: stat %s: %w", projectAgentsDir, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("packs: symlink %q is not allowed", projectAgentsDir)
	}
	if !info.IsDir() {
		return fmt.Errorf("packs: %q must be a directory", projectAgentsDir)
	}

	entries, err := fs.ReadDir(fsys, projectAgentsDir)
	if err != nil {
		return fmt.Errorf("packs: read %s: %w", projectAgentsDir, err)
	}

	agents := make(map[Hat]string)
	for _, entry := range entries {
		hat, text, err := loadProjectAgentEntry(fsys, entry)
		if err != nil {
			return err
		}
		if text != "" {
			agents[hat] = text
		}
	}
	if len(agents) > 0 {
		dst.Agents = agents
	}
	return nil
}

func loadProjectAgentEntry(fsys fs.FS, entry fs.DirEntry) (Hat, string, error) {
	name := entry.Name()
	relPath := path.Join(projectAgentsDir, name)
	if entry.Type()&fs.ModeSymlink != 0 {
		return HatNone, "", fmt.Errorf("packs: symlink %q is not allowed", relPath)
	}
	if entry.IsDir() {
		return HatNone, "", fmt.Errorf("packs: subdirectory %q is not allowed under %s", relPath, projectAgentsDir)
	}
	hat, ok := canonicalAgentFiles[name]
	if !ok {
		return HatNone, "", fmt.Errorf(
			"packs: unsupported file %q in %s (allowed: architect.md, builder.md, reviewer.md, qa.md)",
			name, projectAgentsDir,
		)
	}

	raw, err := readRegularBounded(fsys, relPath, maxAgentDeltaBytes)
	if err != nil {
		return HatNone, "", fmt.Errorf("packs: read %s: %w", relPath, err)
	}
	content := string(raw)
	if strings.Contains(content, "{{") || strings.Contains(content, "}}") {
		return HatNone, "", fmt.Errorf("packs: %s must not contain Go template delimiters ({{ or }})", relPath)
	}
	return hat, strings.TrimSpace(content), nil
}
