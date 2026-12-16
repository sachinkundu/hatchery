package packs

import (
	"io/fs"
	"os"
	"slices"
	"strings"

	"hatchery/internal/linear"
	"hatchery/internal/prompts"
)

const (
	defaultMakefilePath       = "Makefile"
	maxMakefileBytes    int64 = 256 << 10 // 256 KiB
)

// EffectiveProjectConfig holds the merged operational and prompt configuration
// for a target project across three deterministic precedence tiers:
//
//  1. Platform pack defaults (pack.Config and conditionally adopted pack.Config.Conventions)
//  2. Target-repository sparse overrides (.hatchery/config.yaml via ProjectDelta.Config)
//  3. Operator registry explicit overrides (linear.ProjectConfig)
type EffectiveProjectConfig struct {
	Platform          string
	CodeRunner        string
	CIMode            string
	SetupCommand      string
	VerifyCommand     string
	FastVerifyCommand string
	ExploreCommand    string
	FocusHints        []string
	CommittedUITests  bool
	UIDesign          linear.UIDesignConfig
	RequiresTools     []string
}

// MergeProjectConfig merges platform pack defaults, optional repository
// .hatchery/config.yaml overrides, and operator registry overrides into a single
// EffectiveProjectConfig with deterministic precedence:
//
//	Pack Defaults < Repo .hatchery/config.yaml < Registry ProjectConfig
//
// Pack convention paths (design_system_path, screens_path) are adopted ONLY when
// repoRoot is non-empty and the file exists as a regular non-symlink file inside
// repoRoot. Pack convention commands (setup_command, fast_verify_command,
// verify_command) of the form "make <target>" are adopted when repoRoot is
// non-empty ONLY if the repo's Makefile exists as a regular non-symlink file and
// defines <target>; when repoRoot is empty, pack convention commands are adopted
// as fallbacks unless overridden by delta or reg.
func MergeProjectConfig(pack Pack, reg linear.ProjectConfig, delta ProjectDelta, repoRoot string) EffectiveProjectConfig {
	var (
		hasRepoRoot bool
		repoFS      fs.FS
	)
	if trimmedRoot := strings.TrimSpace(repoRoot); trimmedRoot != "" {
		hasRepoRoot = true
		if root, err := os.OpenRoot(trimmedRoot); err == nil {
			defer func() { _ = root.Close() }()
			repoFS = root.FS()
		}
	}

	var eff EffectiveProjectConfig
	applyPackDefaults(&eff, pack, hasRepoRoot, repoFS)
	applyRepoDelta(&eff, delta.Config)
	applyRegistryOverrides(&eff, reg)
	return eff
}

// ResolveStageGuidance returns the platform pack hat guide and optional
// target-repository delta markdown for stage. Hat-neutral or unknown stages
// return ("", "").
func ResolveStageGuidance(pack Pack, delta ProjectDelta, stage prompts.Name) (packGuidance, projectDelta string) {
	hat, ok := StageHat(stage)
	if !ok {
		return "", ""
	}
	return pack.HatGuide(hat), delta.AgentGuidance(hat)
}

func applyPackDefaults(eff *EffectiveProjectConfig, pack Pack, hasRepoRoot bool, repoFS fs.FS) {
	eff.Platform = strings.ToLower(strings.TrimSpace(pack.Config.Name))
	eff.CodeRunner = strings.ToLower(strings.TrimSpace(pack.Config.Runner))
	eff.CIMode = strings.ToLower(strings.TrimSpace(pack.Config.CIMode))
	eff.RequiresTools = slices.Clone(pack.Config.RequiresTools)

	conv := pack.Config.Conventions
	var makeTargets map[string]struct{}
	if hasRepoRoot && repoFS != nil {
		makeTargets = loadMakefileTargets(repoFS, conv.Makefile)
	}

	eff.SetupCommand = adoptConventionCommand(conv.SetupCommand, hasRepoRoot, makeTargets)
	eff.FastVerifyCommand = adoptConventionCommand(conv.FastVerifyCommand, hasRepoRoot, makeTargets)
	eff.VerifyCommand = adoptConventionCommand(conv.VerifyCommand, hasRepoRoot, makeTargets)

	if eff.Platform != "" && eff.Platform != DefaultPlatform {
		eff.UIDesign.Platform = eff.Platform
	}
	if prov := strings.ToLower(strings.TrimSpace(pack.Config.UIDesignProvider)); prov != "" {
		eff.UIDesign.Provider = prov
	}
	if vp := strings.TrimSpace(pack.Config.Viewport); vp != "" {
		eff.UIDesign.MockupViewport = vp
	}
	if hasRepoRoot && repoFS != nil {
		if regularFileExists(repoFS, conv.DesignSystemPath) {
			eff.UIDesign.DesignSystemPath = conv.DesignSystemPath
		}
		if regularFileExists(repoFS, conv.ScreensPath) {
			eff.UIDesign.ScreensPath = conv.ScreensPath
		}
	}
}

func applyRepoDelta(eff *EffectiveProjectConfig, cfg RepoConfig) {
	if v := strings.TrimSpace(cfg.SetupCommand); v != "" {
		eff.SetupCommand = v
	}
	if v := strings.TrimSpace(cfg.VerifyCommand); v != "" {
		eff.VerifyCommand = v
	}
	if v := strings.TrimSpace(cfg.FastVerifyCommand); v != "" {
		eff.FastVerifyCommand = v
	}
	if v := strings.TrimSpace(cfg.ExploreCommand); v != "" {
		eff.ExploreCommand = v
	}
	if hints := normalizeNonEmptyStrings(cfg.FocusHints); len(hints) > 0 {
		eff.FocusHints = hints
	}
	if cfg.CommittedUITests != nil {
		eff.CommittedUITests = *cfg.CommittedUITests
	}

	if v := strings.TrimSpace(cfg.UIDesign.DesignSystemPath); v != "" {
		eff.UIDesign.DesignSystemPath = v
	}
	if v := strings.TrimSpace(cfg.UIDesign.ScreensPath); v != "" {
		eff.UIDesign.ScreensPath = v
	}
	if cols := normalizeNonEmptyStrings(cfg.UIDesign.MobbinCollections); len(cols) > 0 {
		eff.UIDesign.MobbinCollections = cols
	}
	if v := strings.TrimSpace(cfg.UIDesign.MockupViewport); v != "" {
		eff.UIDesign.MockupViewport = v
	}
}

func applyRegistryOverrides(eff *EffectiveProjectConfig, reg linear.ProjectConfig) {
	if plat := strings.ToLower(strings.TrimSpace(reg.Platform)); plat != "" {
		eff.Platform = plat
	}
	if eff.Platform == "" {
		eff.Platform = reg.EffectivePlatform()
	}
	if v := strings.ToLower(strings.TrimSpace(reg.CodeRunner)); v != "" {
		eff.CodeRunner = v
	}
	if v := strings.ToLower(strings.TrimSpace(reg.CIMode)); v != "" {
		eff.CIMode = v
	}
	if v := strings.TrimSpace(reg.SetupCommand); v != "" {
		eff.SetupCommand = v
	}
	if v := strings.TrimSpace(reg.VerifyCommand); v != "" {
		eff.VerifyCommand = v
	}
	if v := strings.TrimSpace(reg.FastVerifyCommand); v != "" {
		eff.FastVerifyCommand = v
	}
	if v := strings.TrimSpace(reg.Exploratory.ExploreCommand); v != "" {
		eff.ExploreCommand = v
	}
	if v := strings.TrimSpace(reg.Exploratory.FocusHints); v != "" {
		eff.FocusHints = []string{v}
	}

	applyRegistryUIDesign(&eff.UIDesign, reg.UIDesign)
}

func applyRegistryUIDesign(dst *linear.UIDesignConfig, src linear.UIDesignConfig) {
	if src.Enabled {
		dst.Enabled = true
	}
	if v := strings.ToLower(strings.TrimSpace(src.Platform)); v != "" {
		dst.Platform = v
	}
	if v := strings.ToLower(strings.TrimSpace(src.Provider)); v != "" {
		dst.Provider = v
	}
	if v := strings.TrimSpace(src.DesignSystemPath); v != "" {
		dst.DesignSystemPath = v
	}
	if v := strings.TrimSpace(src.ScreensPath); v != "" {
		dst.ScreensPath = v
	}
	if cols := normalizeNonEmptyStrings(src.MobbinCollections); len(cols) > 0 {
		dst.MobbinCollections = cols
	}
	if v := strings.TrimSpace(src.MockupViewport); v != "" {
		dst.MockupViewport = v
	}
}

func adoptConventionCommand(cmd string, hasRepoRoot bool, makeTargets map[string]struct{}) string {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return ""
	}
	if !hasRepoRoot {
		return trimmed
	}
	target, isMake := parseSimpleMakeTarget(trimmed)
	if !isMake {
		return trimmed
	}
	if _, ok := makeTargets[target]; ok {
		return trimmed
	}
	return ""
}

func parseSimpleMakeTarget(cmd string) (string, bool) {
	fields := strings.Fields(cmd)
	if len(fields) != 2 || fields[0] != "make" {
		return "", false
	}
	target := fields[1]
	if strings.HasPrefix(target, "-") || strings.ContainsRune(target, '=') {
		return "", false
	}
	return target, true
}

func loadMakefileTargets(repoFS fs.FS, makefilePath string) map[string]struct{} {
	relPath := strings.TrimSpace(makefilePath)
	if relPath == "" {
		relPath = defaultMakefilePath
	}
	clean, err := validateSafeRelPathWithContext("makefile", relPath)
	if err != nil || clean == "" {
		return nil
	}
	raw, err := readRegularBounded(repoFS, clean, maxMakefileBytes)
	if err != nil {
		return nil
	}
	return parseMakefileTargets(string(raw))
}

func parseMakefileTargets(content string) map[string]struct{} {
	targets := make(map[string]struct{})
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "\t") {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		colonIdx := strings.IndexByte(line, ':')
		if colonIdx <= 0 {
			continue
		}
		// Skip variable assignments such as "FOO := bar", "FOO ::= bar", "FOO :::= bar", or "FOO = a:b".
		rest := line[colonIdx+1:]
		if strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, ":=") || strings.HasPrefix(rest, "::=") {
			continue
		}
		lhs := line[:colonIdx]
		if strings.ContainsRune(lhs, '=') {
			continue
		}
		for target := range strings.FieldsSeq(lhs) {
			if strings.HasPrefix(target, ".") {
				continue
			}
			targets[target] = struct{}{}
		}
	}
	return targets
}

func normalizeNonEmptyStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, raw := range items {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
