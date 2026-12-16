package packs

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"hatchery/internal/linear"
	"hatchery/internal/prompts"
)

func TestMergeProjectConfig_DefaultPackMinimal(t *testing.T) {
	t.Parallel()

	loader, err := NewEmbeddedLoader()
	if err != nil {
		t.Fatalf("NewEmbeddedLoader() error = %v", err)
	}
	defPack := loader.Default()
	repo := t.TempDir()

	eff := MergeProjectConfig(defPack, linear.ProjectConfig{}, ProjectDelta{}, repo)
	if eff.Platform != DefaultPlatform {
		t.Fatalf("Platform = %q, want %q", eff.Platform, DefaultPlatform)
	}
	if eff.CodeRunner != RunnerFirecracker || eff.CIMode != CIModeLocal {
		t.Fatalf("runner/ci_mode = (%q, %q), want (%q, %q)", eff.CodeRunner, eff.CIMode, RunnerFirecracker, CIModeLocal)
	}
	if !slices.Equal(eff.RequiresTools, []string{"git", "sh"}) {
		t.Fatalf("RequiresTools = %v, want [git sh]", eff.RequiresTools)
	}
	if eff.SetupCommand != "" || eff.VerifyCommand != "" || eff.FastVerifyCommand != "" || eff.ExploreCommand != "" {
		t.Fatalf("expected empty commands, got %+v", eff)
	}
	if eff.CommittedUITests || len(eff.FocusHints) != 0 {
		t.Fatalf("unexpected flags/hints: %+v", eff)
	}
	if eff.UIDesign.Enabled || eff.UIDesign.Platform != "" || eff.UIDesign.Provider != "" ||
		eff.UIDesign.DesignSystemPath != "" || eff.UIDesign.ScreensPath != "" || eff.UIDesign.MockupViewport != "" {
		t.Fatalf("expected empty UIDesign for default pack, got %+v", eff.UIDesign)
	}
}

func TestMergeProjectConfig_IOSPackConventionsWithRepo(t *testing.T) {
	t.Parallel()

	loader, err := NewEmbeddedLoader()
	if err != nil {
		t.Fatalf("NewEmbeddedLoader() error = %v", err)
	}
	iosPack, err := loader.Get("ios")
	if err != nil {
		t.Fatalf("Get(ios) error = %v", err)
	}

	t.Run("adopts convention docs and matching Makefile targets when present", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeRepoFile(t, repo, "Makefile", `
# Standard iOS Makefile
CHECK := should-not-match
FOO ::= bar
VAR = a:b
.PHONY: generate check-fast check

generate:
	xcodegen generate

check-fast check: generate
	xcodebuild test
`)
		writeRepoFile(t, repo, "docs/design/design-system.md", "# Design System\n")
		writeRepoFile(t, repo, "docs/design/ui-design-and-interactions.md", "# Screens\n")

		reg := linear.ProjectConfig{
			Platform: "ios",
			UIDesign: linear.UIDesignConfig{Enabled: true},
		}
		eff := MergeProjectConfig(iosPack, reg, ProjectDelta{}, repo)

		if eff.Platform != "ios" || eff.CodeRunner != RunnerMacOS || eff.CIMode != CIModeForge {
			t.Fatalf("unexpected core fields: %+v", eff)
		}
		if eff.SetupCommand != "make generate" ||
			eff.FastVerifyCommand != "make check-fast" ||
			eff.VerifyCommand != "make check" {
			t.Fatalf("unexpected convention commands: setup=%q fast=%q verify=%q",
				eff.SetupCommand, eff.FastVerifyCommand, eff.VerifyCommand)
		}
		if !eff.UIDesign.Enabled ||
			eff.UIDesign.Platform != "ios" ||
			eff.UIDesign.Provider != UIDesignProviderMobbin ||
			eff.UIDesign.MockupViewport != "393x852" ||
			eff.UIDesign.DesignSystemPath != "docs/design/design-system.md" ||
			eff.UIDesign.ScreensPath != "docs/design/ui-design-and-interactions.md" {
			t.Fatalf("unexpected UIDesign: %+v", eff.UIDesign)
		}
		if !eff.UIDesign.HasIOSMobbinUIDesign() {
			t.Fatal("expected merged UIDesign.HasIOSMobbinUIDesign() == true")
		}
	})

	t.Run("does not adopt missing convention docs or unsupported Makefile targets", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		// Makefile only declares .PHONY and a variable, plus check: (no generate, no check-fast).
		writeRepoFile(t, repo, "Makefile", `
.PHONY: generate check-fast check
generate := not-a-target
check-fast ::= not-a-target
check:
	swift test
`)
		reg := linear.ProjectConfig{
			Platform: "ios",
			CIMode:   CIModeLocal,
		}
		eff := MergeProjectConfig(iosPack, reg, ProjectDelta{}, repo)

		if eff.SetupCommand != "" {
			t.Fatalf("SetupCommand = %q, want empty when Makefile lacks generate target", eff.SetupCommand)
		}
		if eff.FastVerifyCommand != "" {
			t.Fatalf("FastVerifyCommand = %q, want empty when Makefile lacks check-fast target", eff.FastVerifyCommand)
		}
		if eff.VerifyCommand != "make check" {
			t.Fatalf("VerifyCommand = %q, want make check", eff.VerifyCommand)
		}
		if eff.UIDesign.DesignSystemPath != "" || eff.UIDesign.ScreensPath != "" {
			t.Fatalf("expected missing convention paths to stay empty, got %+v", eff.UIDesign)
		}
		if eff.UIDesign.Enabled || eff.UIDesign.HasMobbinUIDesign() {
			t.Fatalf("expected UIDesign disabled when reg.UIDesign.Enabled is false, got %+v", eff.UIDesign)
		}
	})

	t.Run("repo without Makefile skips make convention commands", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		reg := linear.ProjectConfig{
			Platform:      "ios",
			VerifyCommand: "swift test",
		}
		eff := MergeProjectConfig(iosPack, reg, ProjectDelta{}, repo)
		if eff.SetupCommand != "" || eff.FastVerifyCommand != "" || eff.VerifyCommand != "swift test" {
			t.Fatalf("unexpected commands: setup=%q fast=%q verify=%q",
				eff.SetupCommand, eff.FastVerifyCommand, eff.VerifyCommand)
		}
	})

	t.Run("symlinked convention docs and symlinked Makefile are ignored fail-closed", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeRepoFile(t, repo, "real-makefile", "generate:\n\techo hi\ncheck:\n\techo ok\n")
		writeRepoFile(t, repo, "real-ds.md", "# ds\n")
		if err := os.Symlink("real-makefile", filepath.Join(repo, "Makefile")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(repo, "docs", "design"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../real-ds.md", filepath.Join(repo, "docs", "design", "design-system.md")); err != nil {
			t.Fatal(err)
		}

		eff := MergeProjectConfig(iosPack, linear.ProjectConfig{Platform: "ios"}, ProjectDelta{}, repo)
		if eff.SetupCommand != "" || eff.VerifyCommand != "" || eff.UIDesign.DesignSystemPath != "" {
			t.Fatalf("symlinked conventions must not be adopted: %+v", eff)
		}
	})

	t.Run("empty repoRoot omits convention paths and uses pack convention commands as fallback", func(t *testing.T) {
		t.Parallel()
		eff := MergeProjectConfig(iosPack, linear.ProjectConfig{Platform: "ios"}, ProjectDelta{}, "")
		if eff.SetupCommand != "make generate" ||
			eff.FastVerifyCommand != "make check-fast" ||
			eff.VerifyCommand != "make check" {
			t.Fatalf("expected pack fallback commands when repoRoot is empty, got %+v", eff)
		}
		if eff.UIDesign.DesignSystemPath != "" || eff.UIDesign.ScreensPath != "" {
			t.Fatalf("expected convention paths NOT adopted when repoRoot is empty, got %+v", eff.UIDesign)
		}
	})

	t.Run("nonexistent repoRoot fails closed without adopting convention paths or make targets", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		eff := MergeProjectConfig(iosPack, linear.ProjectConfig{Platform: "ios"}, ProjectDelta{}, missing)
		if eff.SetupCommand != "" || eff.FastVerifyCommand != "" || eff.VerifyCommand != "" {
			t.Fatalf("expected empty make commands for missing repoRoot, got %+v", eff)
		}
		if eff.UIDesign.DesignSystemPath != "" || eff.UIDesign.ScreensPath != "" {
			t.Fatalf("expected empty convention paths for missing repoRoot, got %+v", eff.UIDesign)
		}
	})
}

func TestMergeProjectConfig_ThreeTierPrecedence(t *testing.T) {
	t.Parallel()

	loader, err := NewEmbeddedLoader()
	if err != nil {
		t.Fatalf("NewEmbeddedLoader() error = %v", err)
	}
	iosPack, err := loader.Get("ios")
	if err != nil {
		t.Fatalf("Get(ios) error = %v", err)
	}

	repo := t.TempDir()
	writeRepoFile(t, repo, "Makefile", "generate:\n\techo g\ncheck-fast:\n\techo f\ncheck:\n\techo c\n")
	writeRepoFile(t, repo, "docs/design/design-system.md", "# pack ds\n")
	writeRepoFile(t, repo, "docs/design/ui-design-and-interactions.md", "# pack screens\n")

	boolTrue := true
	boolFalse := false

	delta := ProjectDelta{
		HasConfig: true,
		Config: RepoConfig{
			SetupCommand:      "make repo-setup",
			VerifyCommand:     "make repo-verify",
			FastVerifyCommand: "make repo-fast",
			ExploreCommand:    "make repo-explore",
			FocusHints:        []string{"repo hint 1", "repo hint 2"},
			CommittedUITests:  &boolTrue,
			UIDesign: RepoUIDesignConfig{
				DesignSystemPath:  "docs/repo-ds.md",
				ScreensPath:       "docs/repo-screens.md",
				MobbinCollections: []string{"Repo Collection"},
				MockupViewport:    "402x874",
			},
		},
	}

	// Tier 2 (repo delta) overrides Tier 1 (pack defaults) when registry omits fields.
	tier2 := MergeProjectConfig(iosPack, linear.ProjectConfig{Platform: "ios", UIDesign: linear.UIDesignConfig{Enabled: true}}, delta, repo)
	if tier2.SetupCommand != "make repo-setup" ||
		tier2.VerifyCommand != "make repo-verify" ||
		tier2.FastVerifyCommand != "make repo-fast" ||
		tier2.ExploreCommand != "make repo-explore" {
		t.Fatalf("tier2 commands mismatch: %+v", tier2)
	}
	if !slices.Equal(tier2.FocusHints, []string{"repo hint 1", "repo hint 2"}) {
		t.Fatalf("tier2 FocusHints = %v", tier2.FocusHints)
	}
	if !tier2.CommittedUITests {
		t.Fatal("tier2 CommittedUITests = false, want true")
	}
	if tier2.UIDesign.DesignSystemPath != "docs/repo-ds.md" ||
		tier2.UIDesign.ScreensPath != "docs/repo-screens.md" ||
		!slices.Equal(tier2.UIDesign.MobbinCollections, []string{"Repo Collection"}) ||
		tier2.UIDesign.MockupViewport != "402x874" {
		t.Fatalf("tier2 UIDesign mismatch: %+v", tier2.UIDesign)
	}

	// Tier 3 (registry) overrides both Tier 1 and Tier 2.
	reg := linear.ProjectConfig{
		Platform:          "ios",
		CodeRunner:        RunnerFirecracker,
		CIMode:            CIModeLocal,
		SetupCommand:      "make reg-setup",
		VerifyCommand:     "make reg-verify",
		FastVerifyCommand: "make reg-fast",
		Exploratory: linear.ExploratoryConfig{
			ExploreCommand: "make reg-explore",
			FocusHints:     "registry focus hint",
		},
		UIDesign: linear.UIDesignConfig{
			Enabled:           true,
			Platform:          "ios",
			Provider:          UIDesignProviderNone,
			DesignSystemPath:  "docs/reg-ds.md",
			ScreensPath:       "docs/reg-screens.md",
			MobbinCollections: []string{"Registry Collection"},
			MockupViewport:    "430x932",
		},
	}
	deltaFalse := delta
	deltaFalse.Config.CommittedUITests = &boolFalse

	tier3 := MergeProjectConfig(iosPack, reg, deltaFalse, repo)
	if tier3.CodeRunner != RunnerFirecracker || tier3.CIMode != CIModeLocal {
		t.Fatalf("tier3 runner/ci_mode = (%q, %q)", tier3.CodeRunner, tier3.CIMode)
	}
	if tier3.SetupCommand != "make reg-setup" ||
		tier3.VerifyCommand != "make reg-verify" ||
		tier3.FastVerifyCommand != "make reg-fast" ||
		tier3.ExploreCommand != "make reg-explore" {
		t.Fatalf("tier3 commands mismatch: %+v", tier3)
	}
	if !slices.Equal(tier3.FocusHints, []string{"registry focus hint"}) {
		t.Fatalf("tier3 FocusHints = %v", tier3.FocusHints)
	}
	if tier3.CommittedUITests {
		t.Fatal("tier3 CommittedUITests = true, want false")
	}
	if tier3.UIDesign.Provider != UIDesignProviderNone ||
		tier3.UIDesign.IsEnabled() ||
		tier3.UIDesign.DesignSystemPath != "docs/reg-ds.md" ||
		tier3.UIDesign.ScreensPath != "docs/reg-screens.md" ||
		!slices.Equal(tier3.UIDesign.MobbinCollections, []string{"Registry Collection"}) ||
		tier3.UIDesign.MockupViewport != "430x932" {
		t.Fatalf("tier3 UIDesign mismatch: %+v", tier3.UIDesign)
	}

	// Mutating returned slices must not mutate pack, delta, or registry inputs.
	tier3.RequiresTools[0] = "tampered"
	tier3.FocusHints[0] = "tampered"
	tier3.UIDesign.MobbinCollections[0] = "tampered"
	if iosPack.Config.RequiresTools[0] == "tampered" || reg.UIDesign.MobbinCollections[0] == "tampered" {
		t.Fatal("mutating EffectiveProjectConfig slices corrupted caller inputs")
	}
}

func TestMergeProjectConfig_NonMakePackCommandAndZeroPackFallback(t *testing.T) {
	t.Parallel()

	webPack := Pack{
		Config: PackConfig{
			Name:          "web",
			Runner:        RunnerFirecracker,
			CIMode:        CIModeForge,
			RequiresTools: []string{"pnpm"},
			Conventions: PackConventions{
				VerifyCommand: "pnpm test",
			},
		},
	}
	repo := t.TempDir()
	eff := MergeProjectConfig(webPack, linear.ProjectConfig{}, ProjectDelta{}, repo)
	if eff.VerifyCommand != "pnpm test" {
		t.Fatalf("VerifyCommand = %q, want pnpm test", eff.VerifyCommand)
	}

	// Zero pack falls back to reg.EffectivePlatform().
	zeroEff := MergeProjectConfig(Pack{}, linear.ProjectConfig{CodeRunner: RunnerMacOS}, ProjectDelta{}, "")
	if zeroEff.Platform != linear.PlatformIOS || zeroEff.CodeRunner != RunnerMacOS {
		t.Fatalf("zero pack fallback = %+v", zeroEff)
	}
}

func TestResolveStageGuidance(t *testing.T) {
	t.Parallel()

	loader, err := NewEmbeddedLoader()
	if err != nil {
		t.Fatalf("NewEmbeddedLoader() error = %v", err)
	}
	iosPack, err := loader.Get("ios")
	if err != nil {
		t.Fatalf("Get(ios) error = %v", err)
	}

	delta := ProjectDelta{
		Agents: map[Hat]string{
			HatArchitect: "project architect notes",
			HatBuilder:   "project builder notes",
			HatReviewer:  "project reviewer notes",
			HatQA:        "project qa notes",
		},
	}

	for _, stage := range prompts.AllNames() {
		hat, hasHat := StageHat(stage)
		gotPack, gotDelta := ResolveStageGuidance(iosPack, delta, stage)
		if !hasHat {
			if gotPack != "" || gotDelta != "" {
				t.Fatalf("hat-neutral stage %q returned (%q, %q), want empty", stage, gotPack, gotDelta)
			}
			continue
		}
		if gotPack != iosPack.HatGuide(hat) {
			t.Fatalf("stage %q pack guidance mismatch for hat %q", stage, hat)
		}
		if gotDelta != delta.AgentGuidance(hat) {
			t.Fatalf("stage %q project delta mismatch for hat %q: got %q", stage, hat, gotDelta)
		}
	}

	// Missing delta for a hat returns pack guidance with empty delta.
	partial := ProjectDelta{Agents: map[Hat]string{HatBuilder: "only builder"}}
	gotPack, gotDelta := ResolveStageGuidance(iosPack, partial, prompts.CodeReviewer)
	if gotPack != iosPack.HatGuide(HatReviewer) || gotDelta != "" {
		t.Fatalf("partial delta mismatch: packEmpty=%v delta=%q", gotPack == "", gotDelta)
	}

	// Unknown stage returns ("", "").
	gotPack, gotDelta = ResolveStageGuidance(iosPack, delta, prompts.Name("nonexistent"))
	if gotPack != "" || gotDelta != "" {
		t.Fatalf("unknown stage returned (%q, %q), want empty", gotPack, gotDelta)
	}
}
