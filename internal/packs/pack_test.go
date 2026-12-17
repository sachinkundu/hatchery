package packs

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/prompts"
)

func TestNewEmbeddedLoaderAndBuiltInPacks(t *testing.T) {
	t.Parallel()

	loader, err := NewEmbeddedLoader()
	if err != nil {
		t.Fatalf("NewEmbeddedLoader() error = %v", err)
	}

	platforms := loader.Platforms()
	if !slices.Equal(platforms, []string{"default", "ios"}) {
		t.Fatalf("Platforms() = %v, want [default ios]", platforms)
	}
	// Mutating the returned slice must not mutate loader state.
	platforms[0] = "mutated"
	if !slices.Equal(loader.Platforms(), []string{"default", "ios"}) {
		t.Fatalf("Platforms() was mutated: %v", loader.Platforms())
	}

	def := loader.Default()
	if def.Config.Name != DefaultPlatform {
		t.Fatalf("Default().Config.Name = %q, want %q", def.Config.Name, DefaultPlatform)
	}
	if def.Config.Runner != RunnerFirecracker || def.Config.CIMode != CIModeLocal {
		t.Fatalf("default runner/ci_mode = (%q, %q), want (%q, %q)", def.Config.Runner, def.Config.CIMode, RunnerFirecracker, CIModeLocal)
	}
	if !slices.Equal(def.Config.RequiresTools, []string{"git", "sh"}) {
		t.Fatalf("default requires_tools = %v, want [git sh]", def.Config.RequiresTools)
	}
	if def.Config.Conventions.AgentsMD != "AGENTS.md" ||
		def.Config.Conventions.OpenSpecConfig != "openspec/config.yaml" ||
		def.Config.Conventions.Makefile != "Makefile" {
		t.Fatalf("unexpected default conventions: %+v", def.Config.Conventions)
	}

	// Empty platform and case-insensitive lookup should resolve to default.
	for _, query := range []string{"", "  ", "default", "DEFAULT"} {
		got, err := loader.Get(query)
		if err != nil {
			t.Fatalf("Get(%q) error = %v", query, err)
		}
		if got.Config.Name != DefaultPlatform {
			t.Fatalf("Get(%q).Config.Name = %q, want %q", query, got.Config.Name, DefaultPlatform)
		}
	}

	// Verify iOS pack manifest and tools.
	iosPack, err := loader.Get(" iOS ")
	if err != nil {
		t.Fatalf("Get(iOS) error = %v", err)
	}
	if iosPack.Config.Name != "ios" {
		t.Fatalf("ios name = %q, want ios", iosPack.Config.Name)
	}
	if iosPack.Config.Runner != RunnerMacOS || iosPack.Config.CIMode != CIModeForge {
		t.Fatalf("ios runner/ci_mode = (%q, %q), want (%q, %q)", iosPack.Config.Runner, iosPack.Config.CIMode, RunnerMacOS, CIModeForge)
	}
	if iosPack.Config.Viewport != "393x852" {
		t.Fatalf("ios viewport = %q, want 393x852", iosPack.Config.Viewport)
	}
	if iosPack.Config.UIDesignProvider != UIDesignProviderMobbin {
		t.Fatalf("ios ui_design_provider = %q, want %q", iosPack.Config.UIDesignProvider, UIDesignProviderMobbin)
	}
	wantTools := []string{"xcodebuild", "xcrun", "sips", "img2webp", "axe", "lockf", "hatchery-sim"}
	if !slices.Equal(iosPack.Config.RequiresTools, wantTools) {
		t.Fatalf("ios requires_tools = %v, want %v", iosPack.Config.RequiresTools, wantTools)
	}
	wantConv := PackConventions{
		AgentsMD:          "AGENTS.md",
		OpenSpecConfig:    "openspec/config.yaml",
		Makefile:          "Makefile",
		SetupCommand:      "make generate",
		FastVerifyCommand: "make check-fast",
		VerifyCommand:     "make check",
		DesignSystemPath:  "docs/design/design-system.md",
		ScreensPath:       "docs/design/ui-design-and-interactions.md",
	}
	if iosPack.Config.Conventions != wantConv {
		t.Fatalf("ios conventions = %+v, want %+v", iosPack.Config.Conventions, wantConv)
	}

	// Mutating returned RequiresTools must not corrupt cached pack.
	iosPack.Config.RequiresTools[0] = "tampered"
	iosPackReload, err := loader.Get("ios")
	if err != nil {
		t.Fatalf("Get(ios) reload error = %v", err)
	}
	if iosPackReload.Config.RequiresTools[0] != "xcodebuild" {
		t.Fatalf("cached ios requires_tools mutated: %v", iosPackReload.Config.RequiresTools)
	}

	// HasTool checks.
	for _, tool := range wantTools {
		if !iosPackReload.HasTool(tool) || !iosPackReload.HasTool(" "+strings.ToUpper(tool)+" ") {
			t.Fatalf("expected iosPack.HasTool(%q) == true", tool)
		}
	}
	if iosPackReload.HasTool("") || iosPackReload.HasTool("termshot") {
		t.Fatal("expected iosPack.HasTool to return false for empty/absent tools")
	}

	// Fallback HasTool on manually constructed Pack without internal tool map.
	manual := Pack{Config: PackConfig{RequiresTools: []string{"git", "sh"}}}
	if !manual.HasTool("GIT") || manual.HasTool("axe") {
		t.Fatal("manual Pack.HasTool fallback failed")
	}

	// Unknown platform must fail closed with ErrUnknownPlatform.
	if _, err := loader.Get("android"); !errors.Is(err, ErrUnknownPlatform) {
		t.Fatalf("Get(android) error = %v, want ErrUnknownPlatform", err)
	}
}

func TestNewLoaderEmptyDirAndRepoDiskDir(t *testing.T) {
	t.Parallel()

	embedded, err := NewLoader("   ")
	if err != nil {
		t.Fatalf("NewLoader(blank) error = %v", err)
	}
	disk, err := NewLoader(filepath.Join("..", "..", "packs"))
	if err != nil {
		t.Fatalf("NewLoader(repo packs/) error = %v", err)
	}

	if !slices.Equal(embedded.Platforms(), disk.Platforms()) {
		t.Fatalf("embedded platforms %v != disk platforms %v", embedded.Platforms(), disk.Platforms())
	}
	for _, name := range embedded.Platforms() {
		ep, err := embedded.Get(name)
		if err != nil {
			t.Fatalf("embedded.Get(%q) error = %v", name, err)
		}
		dp, err := disk.Get(name)
		if err != nil {
			t.Fatalf("disk.Get(%q) error = %v", name, err)
		}
		if ep.Config.Name != dp.Config.Name ||
			ep.Config.Runner != dp.Config.Runner ||
			ep.Config.CIMode != dp.Config.CIMode ||
			ep.Config.Viewport != dp.Config.Viewport ||
			ep.Config.UIDesignProvider != dp.Config.UIDesignProvider ||
			!slices.Equal(ep.Config.RequiresTools, dp.Config.RequiresTools) ||
			ep.Config.Conventions != dp.Config.Conventions {
			t.Fatalf("pack %q config mismatch between embedded and disk", name)
		}
		for _, hat := range AllHats() {
			if ep.HatGuide(hat) != dp.HatGuide(hat) {
				t.Fatalf("pack %q hat %q guide mismatch between embedded and disk", name, hat)
			}
		}
	}
}

func TestNilLoaderAndZeroPackSafety(t *testing.T) {
	t.Parallel()

	var nilLoader *Loader
	if _, err := nilLoader.Get("default"); err == nil {
		t.Fatal("expected error from nilLoader.Get")
	}
	if def := nilLoader.Default(); def.Config.Name != "" {
		t.Fatalf("expected empty Pack from nilLoader.Default(), got %+v", def)
	}
	if platforms := nilLoader.Platforms(); platforms != nil {
		t.Fatalf("expected nil Platforms() from nilLoader, got %v", platforms)
	}

	var zeroPack Pack
	if zeroPack.HatGuide(HatArchitect) != "" || zeroPack.HatGuide(HatNone) != "" {
		t.Fatal("expected empty HatGuide from zero Pack")
	}
	if zeroPack.StageGuide(prompts.Implementer) != "" {
		t.Fatal("expected empty StageGuide from zero Pack")
	}
}

func TestCustomFilesystemLoaderAndIgnoredEntries(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
	writeValidPackDir(t, root, "web", `
name: web
runner: firecracker
ci_mode: forge
viewport: 1440x900
ui_design_provider: none
requires_tools:
  - node
  - pnpm
  - NODE
conventions:
  agents_md: AGENTS.md
  openspec_config: openspec/config.yaml
  makefile: Makefile
  verify_command: pnpm test
`)
	// Hidden directory and top-level regular file should be skipped cleanly.
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("docs"), 0o644); err != nil {
		t.Fatal(err)
	}

	loader, err := NewLoader(root)
	if err != nil {
		t.Fatalf("NewLoader(custom) error = %v", err)
	}
	if !slices.Equal(loader.Platforms(), []string{"default", "web"}) {
		t.Fatalf("Platforms() = %v, want [default web]", loader.Platforms())
	}
	webPack, err := loader.Get("web")
	if err != nil {
		t.Fatalf("Get(web) error = %v", err)
	}
	if !slices.Equal(webPack.Config.RequiresTools, []string{"node", "pnpm"}) {
		t.Fatalf("expected deduplicated tools [node pnpm], got %v", webPack.Config.RequiresTools)
	}
	if webPack.Config.Viewport != "1440x900" {
		t.Fatalf("web viewport = %q, want 1440x900", webPack.Config.Viewport)
	}
}

func TestLoaderErrorCases(t *testing.T) {
	t.Parallel()

	t.Run("nonexistent directory", func(t *testing.T) {
		t.Parallel()
		if _, err := NewLoader(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
			t.Fatal("expected error for nonexistent directory")
		}
	})

	t.Run("file instead of directory", func(t *testing.T) {
		t.Parallel()
		filePath := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := NewLoader(filePath); err == nil {
			t.Fatal("expected error for file path")
		}
	})

	t.Run("nil fs", func(t *testing.T) {
		t.Parallel()
		if _, err := newLoaderFromFS(nil); err == nil {
			t.Fatal("expected error for nil fs")
		}
	})

	t.Run("missing default pack", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeValidPackDir(t, root, "ios", validManifestYAML("ios", "macos", "forge"))
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), `required "default" pack not found`) {
			t.Fatalf("expected missing default error, got %v", err)
		}
	})

	t.Run("missing pack.yaml", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "default"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "pack.yaml") {
			t.Fatalf("expected missing pack.yaml error, got %v", err)
		}
	})

	t.Run("missing hat guide", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		if err := os.Remove(filepath.Join(root, "default", "qa.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "qa.md") {
			t.Fatalf("expected missing qa.md error, got %v", err)
		}
	})

	t.Run("empty hat guide", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		if err := os.WriteFile(filepath.Join(root, "default", "builder.md"), []byte("   \n\t "), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "builder.md is empty") {
			t.Fatalf("expected empty builder.md error, got %v", err)
		}
	})

	t.Run("invalid directory name", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		writeValidPackDir(t, root, "Invalid_Name", validManifestYAML("default", "firecracker", "local"))
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "invalid pack name") {
			t.Fatalf("expected invalid directory name error, got %v", err)
		}
	})
}

func TestManifestValidationRejectsMalformedYAMLAndPathTraversal(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		manifest  string
		wantError string
	}{
		{
			name:      "empty manifest",
			manifest:  "   \n",
			wantError: "is empty",
		},
		{
			name:      "malformed YAML syntax",
			manifest:  "name: [unclosed",
			wantError: "parse",
		},
		{
			name: "unknown YAML field rejected",
			manifest: `
name: default
runner: firecracker
ci_mode: local
unexpected_field: boom
`,
			wantError: "unexpected_field",
		},
		{
			name: "multi-document YAML rejected",
			manifest: `
name: default
runner: firecracker
ci_mode: local
---
name: second
`,
			wantError: "single YAML document",
		},
		{
			name: "empty name",
			manifest: `
runner: firecracker
ci_mode: local
`,
			wantError: "must not be empty",
		},
		{
			name: "name directory mismatch",
			manifest: `
name: ios
runner: firecracker
ci_mode: local
`,
			wantError: "does not match manifest name",
		},
		{
			name: "missing runner",
			manifest: `
name: default
ci_mode: local
`,
			wantError: "runner is required",
		},
		{
			name: "unsupported runner",
			manifest: `
name: default
runner: kubernetes
ci_mode: local
`,
			wantError: "unsupported runner",
		},
		{
			name: "missing ci_mode",
			manifest: `
name: default
runner: firecracker
`,
			wantError: "ci_mode is required",
		},
		{
			name: "unsupported ci_mode",
			manifest: `
name: default
runner: firecracker
ci_mode: remote
`,
			wantError: "unsupported ci_mode",
		},
		{
			name: "invalid viewport format",
			manifest: `
name: default
runner: firecracker
ci_mode: local
viewport: 393*852
`,
			wantError: "invalid viewport",
		},
		{
			name: "viewport too small",
			manifest: `
name: default
runner: firecracker
ci_mode: local
viewport: 050x852
`,
			wantError: "dimensions must be between",
		},
		{
			name: "viewport too large",
			manifest: `
name: default
runner: firecracker
ci_mode: local
viewport: 5000x852
`,
			wantError: "dimensions must be between",
		},
		{
			name: "unsupported ui_design_provider",
			manifest: `
name: default
runner: firecracker
ci_mode: local
ui_design_provider: figma
`,
			wantError: "unsupported ui_design_provider",
		},
		{
			name: "invalid requires_tools entry",
			manifest: `
name: default
runner: firecracker
ci_mode: local
requires_tools:
  - /usr/bin/git
`,
			wantError: "invalid requires_tools entry",
		},
		{
			name: "path traversal in agents_md",
			manifest: `
name: default
runner: firecracker
ci_mode: local
conventions:
  agents_md: ../AGENTS.md
`,
			wantError: "path traversal",
		},
		{
			name: "nested path traversal in design_system_path",
			manifest: `
name: default
runner: firecracker
ci_mode: local
conventions:
  design_system_path: docs/../../etc/passwd
`,
			wantError: "path traversal",
		},
		{
			name: "absolute path in openspec_config",
			manifest: `
name: default
runner: firecracker
ci_mode: local
conventions:
  openspec_config: /etc/openspec/config.yaml
`,
			wantError: "safe relative path",
		},
		{
			name: "backslash path in screens_path",
			manifest: `
name: default
runner: firecracker
ci_mode: local
conventions:
  screens_path: docs\design\screens.md
`,
			wantError: "safe relative path",
		},
		{
			name: "windows drive path in makefile",
			manifest: `
name: default
runner: firecracker
ci_mode: local
conventions:
  makefile: C:Makefile
`,
			wantError: "safe relative path",
		},
		{
			name: "dot path in agents_md",
			manifest: `
name: default
runner: firecracker
ci_mode: local
conventions:
  agents_md: .
`,
			wantError: "is invalid",
		},
		{
			name: "multiline command rejected",
			manifest: `
name: default
runner: firecracker
ci_mode: local
conventions:
  verify_command: "make check\nrm -rf /"
`,
			wantError: "single-line command",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeValidPackDir(t, root, "default", tc.manifest)
			_, err := NewLoader(root)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantError)
			}
			if !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantError)
			}
		})
	}
}

func TestHatsAndExhaustiveStageMapping(t *testing.T) {
	t.Parallel()

	hats := AllHats()
	if !slices.Equal(hats, []Hat{HatArchitect, HatBuilder, HatReviewer, HatQA}) {
		t.Fatalf("AllHats() = %v", hats)
	}
	hats[0] = HatNone
	if AllHats()[0] != HatArchitect {
		t.Fatal("AllHats() returned alias to package slice")
	}

	parseCases := []struct {
		raw    string
		want   Hat
		wantOK bool
	}{
		{"architect", HatArchitect, true},
		{"  BUILDER ", HatBuilder, true},
		{"Reviewer", HatReviewer, true},
		{"qa", HatQA, true},
		{"", HatNone, false},
		{"unknown", HatNone, false},
	}
	for _, tc := range parseCases {
		got, ok := ParseHat(tc.raw)
		if got != tc.want || ok != tc.wantOK {
			t.Fatalf("ParseHat(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}

	if HatNone.Filename() != "" || HatBuilder.Filename() != "builder.md" {
		t.Fatalf("unexpected Hat.Filename(): none=%q builder=%q", HatNone.Filename(), HatBuilder.Filename())
	}

	expectedMapping := map[prompts.Name]Hat{
		prompts.Proposer:          HatArchitect,
		prompts.Designer:          HatArchitect,
		prompts.SpecTasks:         HatArchitect,
		prompts.EpicPlanner:       HatArchitect,
		prompts.DemoPlanner:       HatArchitect,
		prompts.Implementer:       HatBuilder,
		prompts.BugFixer:          HatBuilder,
		prompts.CIFixer:           HatBuilder,
		prompts.PRFeedback:        HatBuilder,
		prompts.ProposalReviewer:  HatReviewer,
		prompts.DesignReviewer:    HatReviewer,
		prompts.SpecTasksReviewer: HatReviewer,
		prompts.CodeReviewer:      HatReviewer,
		prompts.BugReviewer:       HatReviewer,
		prompts.DemoVerifier:      HatReviewer,
		prompts.BugReproducer:     HatQA,
		prompts.BugVerifier:       HatQA,
		prompts.ExploratoryTester: HatQA,
		prompts.FeedbackTriager:   HatQA,
		prompts.Archiver:          HatNone,
		prompts.Compounder:        HatNone,
	}

	allStages := prompts.AllNames()
	if len(allStages) != len(expectedMapping) {
		t.Fatalf("prompts.AllNames() has %d stages, expectedMapping has %d — keep StageHat in sync", len(allStages), len(expectedMapping))
	}

	loader, err := NewEmbeddedLoader()
	if err != nil {
		t.Fatalf("NewEmbeddedLoader() error = %v", err)
	}
	iosPack, err := loader.Get("ios")
	if err != nil {
		t.Fatalf("Get(ios) error = %v", err)
	}

	for _, stage := range allStages {
		if _, declared := stageHats[stage]; !declared {
			t.Fatalf("prompt stage %q is missing from stageHats map", stage)
		}
		wantHat, ok := expectedMapping[stage]
		if !ok {
			t.Fatalf("prompt stage %q missing from test expectation", stage)
		}
		gotHat, gotOK := StageHat(stage)
		wantOK := wantHat != HatNone
		if gotHat != wantHat || gotOK != wantOK {
			t.Fatalf("StageHat(%q) = (%q, %v), want (%q, %v)", stage, gotHat, gotOK, wantHat, wantOK)
		}

		guide := iosPack.StageGuide(stage)
		if !wantOK {
			if guide != "" {
				t.Fatalf("expected empty StageGuide for hat-neutral stage %q, got %d bytes", stage, len(guide))
			}
			continue
		}
		if guide == "" || guide != iosPack.HatGuide(wantHat) {
			t.Fatalf("StageGuide(%q) did not match HatGuide(%q)", stage, wantHat)
		}
	}

	if hat, ok := StageHat(prompts.Name("nonexistent")); hat != HatNone || ok {
		t.Fatalf("StageHat(nonexistent) = (%q, %v), want (\"\", false)", hat, ok)
	}
	if iosPack.StageGuide(prompts.Name("nonexistent")) != "" {
		t.Fatal("expected empty StageGuide for unknown stage")
	}
}

func TestBuiltInIOSPackGuideContent(t *testing.T) {
	t.Parallel()

	loader, err := NewEmbeddedLoader()
	if err != nil {
		t.Fatalf("NewEmbeddedLoader() error = %v", err)
	}

	defPack := loader.Default()
	for _, hat := range AllHats() {
		if strings.TrimSpace(defPack.HatGuide(hat)) == "" {
			t.Fatalf("default pack missing content for hat %q", hat)
		}
	}
	if !strings.Contains(defPack.HatGuide(HatBuilder), "termshot") {
		t.Fatal("default builder guide must reference termshot")
	}

	iosPack, err := loader.Get("ios")
	if err != nil {
		t.Fatalf("Get(ios) error = %v", err)
	}

	architect := iosPack.HatGuide(HatArchitect)
	for _, required := range []string{
		"Mobbin",
		"hatchery-mockup",
		"/usr/share/hatchery/mockup-kit/",
		"iphone-frame.css",
		"sf-icons.svg",
		"sensoryFeedback",
		"Dynamic Type",
		`@Environment(\.accessibilityReduceMotion)`,
		"VoiceOver",
		"change-scoped states",
		"design system",
		"chmod 444",
		"light-only",
	} {
		if !strings.Contains(architect, required) {
			t.Errorf("packs/ios/architect.md missing required guidance %q", required)
		}
	}
	if strings.Contains(architect, "Loading/Skeleton") {
		t.Error("packs/ios/architect.md must not contain the old blanket Loading/Skeleton mandate")
	}

	builder := iosPack.HatGuide(HatBuilder)
	for _, required := range []string{
		"HATCHERY_IOS_DERIVED_DATA_DIR",
		"CODE_SIGNING_ALLOWED=NO",
		"hatchery-sim",
		"SIMULATOR_DESTINATION",
		"/usr/bin/lockf -k -t 1800",
		"HATCHERY_IOS_SIM_LOCK",
		"HATCHERY_IOS_SIM_UDID",
		"sips -Z 1280",
		"recordVideo",
		"<= 8 MiB",
		"libwebp",
		"img2webp -loop 0 -d 42 -lossy -q 75",
		"axe",
		"axe describe-ui --agent",
		"-test-timeouts-enabled YES -default-test-execution-time-allowance 60 -maximum-test-execution-time-allowance 90",
		"bound",
	} {
		if !strings.Contains(builder, required) {
			t.Errorf("packs/ios/builder.md missing required guidance %q", required)
		}
	}

	reviewer := iosPack.HatGuide(HatReviewer)
	for _, required := range []string{
		"Criterion 5",
		"change-scoped states",
		"design system",
		"sensoryFeedback",
		`@Environment(\.accessibilityReduceMotion)`,
		"UIView.setAnimationsEnabled(false)",
		"static `.png`",
		"chmod 444",
	} {
		if !strings.Contains(reviewer, required) {
			t.Errorf("packs/ios/reviewer.md missing required guidance %q", required)
		}
	}
	if strings.Contains(reviewer, "Loading/Skeleton") {
		t.Error("packs/ios/reviewer.md must not contain the old blanket Loading/Skeleton mandate")
	}

	qa := iosPack.HatGuide(HatQA)
	for _, required := range []string{
		"hatchery-sim",
		"SIMULATOR_DESTINATION",
		"axe",
		"axe describe-ui --agent",
		"xcrun simctl",
		"/usr/bin/lockf -k -t 1800",
		"-test-timeouts-enabled YES -default-test-execution-time-allowance 60 -maximum-test-execution-time-allowance 90",
		"bound",
	} {
		if !strings.Contains(qa, required) {
			t.Errorf("packs/ios/qa.md missing required guidance %q", required)
		}
	}
}

func TestNewLoaderFromEnv(t *testing.T) {
	t.Run("unset falls back to embedded packs", func(t *testing.T) {
		t.Setenv(EnvPacksDir, "")
		loader, err := NewLoaderFromEnv()
		if err != nil {
			t.Fatalf("NewLoaderFromEnv() error = %v", err)
		}
		if !slices.Equal(loader.Platforms(), []string{"default", "ios"}) {
			t.Fatalf("Platforms() = %v, want [default ios]", loader.Platforms())
		}
	})

	t.Run("configured directory loads disk packs", func(t *testing.T) {
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		writeValidPackDir(t, root, "custom", validManifestYAML("custom", "firecracker", "forge"))
		t.Setenv(EnvPacksDir, root)

		loader, err := NewLoaderFromEnv()
		if err != nil {
			t.Fatalf("NewLoaderFromEnv() error = %v", err)
		}
		if !slices.Equal(loader.Platforms(), []string{"custom", "default"}) {
			t.Fatalf("Platforms() = %v, want [custom default]", loader.Platforms())
		}
	})

	t.Run("invalid directory fails closed", func(t *testing.T) {
		t.Setenv(EnvPacksDir, filepath.Join(t.TempDir(), "missing"))
		if _, err := NewLoaderFromEnv(); err == nil {
			t.Fatal("expected error for missing HATCHERY_PACKS_DIR")
		}
	})
}

func TestLoaderRejectsSymlinksAndNonRegularFiles(t *testing.T) {
	t.Parallel()

	t.Run("symlinked pack directory rejected", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		if err := os.Symlink("default", filepath.Join(root, "linked")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error for pack dir, got %v", err)
		}
	})

	t.Run("intra-root symlinked pack.yaml rejected", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		alt := filepath.Join(root, "default", "alt.yaml")
		if err := os.WriteFile(alt, []byte(validManifestYAML("default", "firecracker", "local")), 0o644); err != nil {
			t.Fatal(err)
		}
		manifestPath := filepath.Join(root, "default", manifestFilename)
		if err := os.Remove(manifestPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("alt.yaml", manifestPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error for pack.yaml, got %v", err)
		}
	})

	t.Run("escaping symlinked hat guide rejected", func(t *testing.T) {
		t.Parallel()
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "secret.md")
		if err := os.WriteFile(outsideFile, []byte("# outside"), 0o644); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		qaPath := filepath.Join(root, "default", HatQA.Filename())
		if err := os.Remove(qaPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, qaPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error for escaping hat guide, got %v", err)
		}
	})

	t.Run("intra-root symlinked hat guide rejected", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		qaPath := filepath.Join(root, "default", HatQA.Filename())
		if err := os.Remove(qaPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(HatBuilder.Filename(), qaPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error for intra-root hat guide, got %v", err)
		}
	})

	t.Run("directory where hat guide expected rejected as non-regular", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		qaPath := filepath.Join(root, "default", HatQA.Filename())
		if err := os.Remove(qaPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(qaPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error, got %v", err)
		}
	})
}

func TestLoaderRejectsOversizedFiles(t *testing.T) {
	t.Parallel()

	t.Run("oversized pack.yaml rejected", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		base := validManifestYAML("default", "firecracker", "local")
		pad := "# " + strings.Repeat("a", int(maxPackManifestBytes)-len(base)+10) + "\n"
		writeValidPackDir(t, root, "default", base+pad)
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversized pack.yaml error, got %v", err)
		}
	})

	t.Run("oversized hat guide rejected", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		oversize := strings.Repeat("x", int(maxPackGuideBytes)+1)
		if err := os.WriteFile(filepath.Join(root, "default", HatBuilder.Filename()), []byte(oversize), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := NewLoader(root); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversized hat guide error, got %v", err)
		}
	})

	t.Run("exact size limit hat guide accepted", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeValidPackDir(t, root, "default", validManifestYAML("default", "firecracker", "local"))
		exact := strings.Repeat("x", int(maxPackGuideBytes))
		if err := os.WriteFile(filepath.Join(root, "default", HatBuilder.Filename()), []byte(exact), 0o644); err != nil {
			t.Fatal(err)
		}
		loader, err := NewLoader(root)
		if err != nil {
			t.Fatalf("expected exact-limit hat guide to succeed, got %v", err)
		}
		if len(loader.Default().HatGuide(HatBuilder)) != int(maxPackGuideBytes) {
			t.Fatalf("unexpected hat guide length: %d", len(loader.Default().HatGuide(HatBuilder)))
		}
	})
}

func writeValidPackDir(t *testing.T, root, name, manifest string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, manifestFilename), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	for _, hat := range AllHats() {
		body := "# " + name + " " + string(hat) + " guide\n"
		if err := os.WriteFile(filepath.Join(dir, hat.Filename()), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", hat.Filename(), err)
		}
	}
}

func validManifestYAML(name, runner, ciMode string) string {
	return "name: " + name + "\nrunner: " + runner + "\nci_mode: " + ciMode + "\n"
}
