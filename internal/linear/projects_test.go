package linear

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadAndClassifyWithProjectRegistry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "projects.json")
	raw := `{
		"hosts": {
			"local-forgejo": {
				"provider": "forgejo",
				"url": "https://forgejo.local",
				"vm_url": "http://10.200.0.1:8098",
				"auth": {"type": "bot_token", "credential": "forgejo-token", "bot_username": "hatchery-bot"},
				"git_author": {"name": "Hatchery", "email": "hatchery-bot@local"}
			}
		},
		"projects": {
			"hatchery-test": {
				"host": "local-forgejo",
				"repo": "sachin/hatchery-test",
				"trigger_states": ["Todo"],
				"models": {"planner": "gemini-pro"}
			}
		}
	}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}

	projects, err := LoadProjectRegistry(path)
	if err != nil {
		t.Fatalf("LoadProjectRegistry: %v", err)
	}
	cfg := RouterConfig{Projects: projects}
	ev := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "human-1", Type: "user"},
		UpdatedFrom: map[string]any{"stateId": "st-backlog"},
	}
	issue := WebhookIssueData{
		ID:         "uuid-1",
		Identifier: "SAC-400",
		Title:      "Test routing",
		State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
		Project:    &Project{ID: "p-1", Name: "Hatchery-Test"},
	}

	res := ClassifyIssueEvent(ev, issue, cfg)
	if res.Kind != ActionTriggerFlow || res.Trigger == nil {
		t.Fatalf("got %+v, want ActionTriggerFlow", res)
	}
	if res.Trigger.GitProvider != "forgejo" || res.Trigger.Repo != "sachin/hatchery-test" || res.Trigger.BaseBranch != "main" {
		t.Fatalf("unexpected trigger: %+v", res.Trigger)
	}
	if res.Trigger.GitRemote != "https://forgejo.local/sachin/hatchery-test.git" || res.Trigger.VMGitRemote != "http://10.200.0.1:8098/sachin/hatchery-test.git" {
		t.Fatalf("unexpected remotes: %+v", res.Trigger)
	}
	if res.Trigger.BotUsername != "hatchery-bot" || res.Trigger.GitAuthorName != "Hatchery" || res.Trigger.GitAuthorEmail != "hatchery-bot@local" {
		t.Fatalf("unexpected bot attribution: %+v", res.Trigger)
	}

	// Unlisted project is ignored.
	unlisted := issue
	unlisted.Project = &Project{ID: "p-2", Name: "other"}
	if res := ClassifyIssueEvent(ev, unlisted, cfg); res.Kind != ActionIgnore {
		t.Fatalf("unlisted project kind = %s, want ignore", res.Kind)
	}
}

func TestParseProjectRegistry_Errors(t *testing.T) {
	cases := []string{
		`not-json`,
		`{"projects":{}}`,
		`{"projects":{"":{"repo":"a/b","git_remote":"https://x/a/b.git"}}}`,
		`{"projects":{"p":{"git_remote":"https://x/a/b.git"}}}`,
		`{"projects":{"p":{"repo":"a/b"}}}`,
		`{"projects":{"p":{"host":"missing-host","repo":"a/b"}}}`,
		`{"projects":{"p":{"repo":"a/b","git_remote":"https://x/a/b.git","code_runner":"windows"}}}`,
		`{"projects":{"p":{"repo":"a/b","git_remote":"https://x/a/b.git","ci_mode":"invalid"}}}`,
	}
	for _, raw := range cases {
		if _, err := ParseProjectRegistry([]byte(raw)); err == nil {
			t.Fatalf("expected error for %s", raw)
		}
	}
	if _, err := LoadProjectRegistry("/nonexistent/projects.json"); err == nil {
		t.Fatal("expected error for missing file")
	}

	iosRaw := `{"projects":{"ios-app":{"repo":"a/ios","git_remote":"https://x/a/ios.git","code_runner":"macos","ci_mode":"local","setup_command":"xcodegen","verify_command":"swift test","fast_verify_command":"  make check-fast  "}}}`
	projects, err := ParseProjectRegistry([]byte(iosRaw))
	if err != nil {
		t.Fatalf("ParseProjectRegistry ios-app error = %v", err)
	}
	got := projects["ios-app"]
	if got.CodeRunner != "macos" || got.CIMode != "local" || got.SetupCommand != "xcodegen" || got.VerifyCommand != "swift test" || got.FastVerifyCommand != "make check-fast" {
		t.Fatalf("unexpected ios-app config: %+v", got)
	}
}

func TestExploratoryConfig_ParseTrimValidateAndDefaults(t *testing.T) {
	// Zero/unset values use defaults 3 and 2.
	var zero ExploratoryConfig
	if zero.EffectiveMaxBugs() != 3 || zero.EffectiveMaxFixAttempts() != 2 {
		t.Fatalf("zero defaults = (%d, %d), want (3, 2)", zero.EffectiveMaxBugs(), zero.EffectiveMaxFixAttempts())
	}

	raw := `{
		"projects": {
			"qa-app": {
				"repo": "sachin/qa-app",
				"git_remote": "https://forgejo.local/sachin/qa-app.git",
				"exploratory": {
					"enabled": true,
					"max_bugs_per_run": 5,
					"max_fix_attempts": 4,
					"explore_command": "  go test -tags=explore ./...  ",
					"focus_hints": "  webhook auth and replay window  "
				}
			},
			"defaults-app": {
				"repo": "sachin/defaults-app",
				"git_remote": "https://forgejo.local/sachin/defaults-app.git",
				"exploratory": {
					"enabled": true
				}
			}
		}
	}`
	projects, err := ParseProjectRegistry([]byte(raw))
	if err != nil {
		t.Fatalf("ParseProjectRegistry: %v", err)
	}

	qa := projects["qa-app"].Exploratory
	if !qa.Enabled || qa.EffectiveMaxBugs() != 5 || qa.EffectiveMaxFixAttempts() != 4 {
		t.Fatalf("unexpected qa exploratory config: %+v", qa)
	}
	if qa.ExploreCommand != "go test -tags=explore ./..." || qa.FocusHints != "webhook auth and replay window" {
		t.Fatalf("expected trimmed strings, got explore_command=%q focus_hints=%q", qa.ExploreCommand, qa.FocusHints)
	}

	def := projects["defaults-app"].Exploratory
	if !def.Enabled || def.EffectiveMaxBugs() != 3 || def.EffectiveMaxFixAttempts() != 2 {
		t.Fatalf("unexpected defaults-app exploratory config: %+v", def)
	}

	// Negative limits must be rejected.
	negCases := []string{
		`{"projects":{"p":{"repo":"a/b","git_remote":"https://x/a/b.git","exploratory":{"max_bugs_per_run":-1}}}}`,
		`{"projects":{"p":{"repo":"a/b","git_remote":"https://x/a/b.git","exploratory":{"max_fix_attempts":-2}}}}`,
	}
	for _, bad := range negCases {
		if _, err := ParseProjectRegistry([]byte(bad)); err == nil {
			t.Fatalf("expected validation error for %s", bad)
		}
	}

	// Verify deploy/projects.example.json loads cleanly with exploratory config on hatchery-test.
	exampleProjects, err := LoadProjectRegistry(filepath.Join("..", "..", "deploy", "projects.example.json"))
	if err != nil {
		t.Fatalf("LoadProjectRegistry(deploy/projects.example.json): %v", err)
	}
	ht := exampleProjects["hatchery-test"]
	if !ht.Exploratory.Enabled || ht.Exploratory.MaxBugsPerRun != 3 || ht.Exploratory.MaxFixAttempts != 2 {
		t.Fatalf("unexpected hatchery-test exploratory config in projects.example.json: %+v", ht.Exploratory)
	}
}

func TestProjectConfig_EnvValidationAndDefaults(t *testing.T) {
	// Direct EffectiveEnv normalization and defaults.
	effectiveCases := []struct {
		env  string
		want string
	}{
		{env: "", want: EnvProd},
		{env: "   ", want: EnvProd},
		{env: "prod", want: EnvProd},
		{env: "  PROD  ", want: EnvProd},
		{env: "staging", want: EnvStaging},
		{env: "  STAGING  ", want: EnvStaging},
		{env: "unknown", want: EnvProd},
	}
	for _, tc := range effectiveCases {
		cfg := ProjectConfig{Env: tc.env}
		if got := cfg.EffectiveEnv(); got != tc.want {
			t.Fatalf("ProjectConfig{Env: %q}.EffectiveEnv() = %q, want %q", tc.env, got, tc.want)
		}
	}

	raw := `{
		"projects": {
			"omitted": {
				"repo": "sachin/omitted",
				"git_remote": "https://forgejo.local/sachin/omitted.git"
			},
			"explicit-prod": {
				"repo": "sachin/explicit-prod",
				"git_remote": "https://forgejo.local/sachin/explicit-prod.git",
				"env": "prod"
			},
			"explicit-staging": {
				"repo": "sachin/explicit-staging",
				"git_remote": "https://forgejo.local/sachin/explicit-staging.git",
				"env": "staging"
			},
			"normalized-staging": {
				"repo": "sachin/normalized-staging",
				"git_remote": "https://forgejo.local/sachin/normalized-staging.git",
				"env": "  STAGING  "
			},
			"normalized-prod": {
				"repo": "sachin/normalized-prod",
				"git_remote": "https://forgejo.local/sachin/normalized-prod.git",
				"env": "  PROD  "
			}
		}
	}`
	projects, err := ParseProjectRegistry([]byte(raw))
	if err != nil {
		t.Fatalf("ParseProjectRegistry: %v", err)
	}

	wantParsed := map[string]struct {
		env       string
		effective string
	}{
		"omitted":            {env: "", effective: EnvProd},
		"explicit-prod":      {env: EnvProd, effective: EnvProd},
		"explicit-staging":   {env: EnvStaging, effective: EnvStaging},
		"normalized-staging": {env: EnvStaging, effective: EnvStaging},
		"normalized-prod":    {env: EnvProd, effective: EnvProd},
	}
	for name, want := range wantParsed {
		got, ok := projects[name]
		if !ok {
			t.Fatalf("missing parsed project %q", name)
		}
		if got.Env != want.env {
			t.Fatalf("project %q Env = %q, want %q", name, got.Env, want.env)
		}
		if got.EffectiveEnv() != want.effective {
			t.Fatalf("project %q EffectiveEnv() = %q, want %q", name, got.EffectiveEnv(), want.effective)
		}
	}

	// Fail-closed rejection of unknown env values.
	badEnvs := []string{"dev", "production", "stage", "  QA  "}
	for _, bad := range badEnvs {
		badRaw := `{"projects":{"p":{"repo":"a/b","git_remote":"https://x/a/b.git","env":"` + bad + `"}}}`
		_, err := ParseProjectRegistry([]byte(badRaw))
		if err == nil {
			t.Fatalf("expected validation error for env %q", bad)
		}
		if !strings.Contains(err.Error(), `has unsupported env`) {
			t.Fatalf("unexpected error for env %q: %v", bad, err)
		}
	}

	// Verify deploy/projects.example.json loads with expected EffectiveEnv values.
	exampleProjects, err := LoadProjectRegistry(filepath.Join("..", "..", "deploy", "projects.example.json"))
	if err != nil {
		t.Fatalf("LoadProjectRegistry(deploy/projects.example.json): %v", err)
	}
	exampleWant := map[string]string{
		"hatchery-test":     EnvStaging,
		"hatchery-ios-test": EnvStaging,
		"polestr":           EnvProd,
	}
	for name, want := range exampleWant {
		cfg, ok := exampleProjects[name]
		if !ok {
			t.Fatalf("deploy/projects.example.json missing project %q", name)
		}
		if cfg.Env != want || cfg.EffectiveEnv() != want {
			t.Fatalf("deploy/projects.example.json project %q env=%q effective=%q, want %q", name, cfg.Env, cfg.EffectiveEnv(), want)
		}
	}
}

func TestProjectConfig_DockerfileValidationAndNormalization(t *testing.T) {
	raw := `{
		"projects": {
			"omitted": {
				"repo": "sachin/omitted",
				"git_remote": "https://forgejo.local/sachin/omitted.git"
			},
			"blank": {
				"repo": "sachin/blank",
				"git_remote": "https://forgejo.local/sachin/blank.git",
				"dockerfile": "   "
			},
			"explicit": {
				"repo": "sachin/hatchery",
				"git_remote": "https://forgejo.local/sachin/hatchery.git",
				"dockerfile": "  deploy/ci.Dockerfile  "
			},
			"dot-slash": {
				"repo": "sachin/dot-slash",
				"git_remote": "https://forgejo.local/sachin/dot-slash.git",
				"dockerfile": " ./build//linux.Dockerfile "
			}
		}
	}`
	projects, err := ParseProjectRegistry([]byte(raw))
	if err != nil {
		t.Fatalf("ParseProjectRegistry: %v", err)
	}
	wantDF := map[string]string{
		"omitted":   "",
		"blank":     "",
		"explicit":  "deploy/ci.Dockerfile",
		"dot-slash": "build/linux.Dockerfile",
	}
	for name, want := range wantDF {
		if got := projects[name].Dockerfile; got != want {
			t.Fatalf("project %q Dockerfile = %q, want %q", name, got, want)
		}
	}

	badPaths := []string{
		"/etc/Dockerfile",
		"../Dockerfile",
		"deploy/../../Dockerfile",
		".",
		"./",
		`deploy\\ci.Dockerfile`,
		"deploy/ci\\u0000.Dockerfile",
	}
	for _, bad := range badPaths {
		badRaw := `{"projects":{"p":{"repo":"a/b","git_remote":"https://x/a/b.git","dockerfile":"` + bad + `"}}}`
		_, err := ParseProjectRegistry([]byte(badRaw))
		if err == nil {
			t.Fatalf("expected error for dockerfile %q", bad)
		}
		if !strings.Contains(err.Error(), "has invalid dockerfile") {
			t.Fatalf("unexpected error for dockerfile %q: %v", bad, err)
		}
	}

	exampleProjects, err := LoadProjectRegistry(filepath.Join("..", "..", "deploy", "projects.example.json"))
	if err != nil {
		t.Fatalf("LoadProjectRegistry(deploy/projects.example.json): %v", err)
	}
	if _, ok := exampleProjects["hatchery"]; ok {
		t.Fatal("deploy/projects.example.json must not register hatchery as a Hatchery-managed project")
	}
	if len(exampleProjects) != 3 {
		t.Fatalf("deploy/projects.example.json project count = %d, want 3 (hatchery-test, hatchery-ios-test, polestr)", len(exampleProjects))
	}
	for name, cfg := range exampleProjects {
		if cfg.StagingCD {
			t.Fatalf("deploy/projects.example.json project %q unexpectedly enabled staging_cd", name)
		}
	}
}

func TestProjectConfig_StagingCDParsing(t *testing.T) {
	raw := `{
		"projects": {
			"hatchery": {
				"repo": "sachin/hatchery",
				"git_remote": "https://forgejo.local/sachin/hatchery.git",
				"staging_cd": true
			},
			"other": {
				"repo": "sachin/other",
				"git_remote": "https://forgejo.local/sachin/other.git"
			}
		}
	}`
	projects, err := ParseProjectRegistry([]byte(raw))
	if err != nil {
		t.Fatalf("ParseProjectRegistry: %v", err)
	}
	if !projects["hatchery"].StagingCD {
		t.Fatal("expected hatchery.StagingCD = true")
	}
	if projects["other"].StagingCD {
		t.Fatal("expected other.StagingCD = false")
	}

	// staging_cd: true with env: "staging" must fail closed at load time.
	badRaw := `{"projects":{"bad":{"repo":"sachin/hatchery","git_remote":"https://forgejo.local/sachin/hatchery.git","env":"staging","staging_cd":true}}}`
	if _, err := ParseProjectRegistry([]byte(badRaw)); err == nil || !strings.Contains(err.Error(), "cannot enable staging_cd") {
		t.Fatalf("expected staging_cd+env=staging validation error, got %v", err)
	}
}

func TestProjectConfig_UIDesignValidationAndDefaults(t *testing.T) {
	// Zero/omitted config defaults.
	var zero UIDesignConfig
	if zero.EffectiveProvider() != UIProviderNone {
		t.Fatalf("zero EffectiveProvider() = %q, want %q", zero.EffectiveProvider(), UIProviderNone)
	}
	if zero.HasIOSMobbinUIDesign() {
		t.Fatal("zero HasIOSMobbinUIDesign() = true, want false")
	}
	if zero.EffectiveViewport() != DefaultMockupViewport {
		t.Fatalf("zero EffectiveViewport() = %q, want %q", zero.EffectiveViewport(), DefaultMockupViewport)
	}
	if got := (UIDesignConfig{MockupViewport: "  430x932  "}).EffectiveViewport(); got != "430x932" {
		t.Fatalf("custom EffectiveViewport() = %q, want 430x932", got)
	}
	if got := (UIDesignConfig{Enabled: true, Platform: "  IOS  "}).EffectiveProvider(); got != UIProviderMobbin {
		t.Fatalf("ios defaulted EffectiveProvider() = %q, want %q", got, UIProviderMobbin)
	}
	if !(UIDesignConfig{Enabled: true, Platform: "  IOS  "}).HasIOSMobbinUIDesign() {
		t.Fatal("expected enabled iOS config with omitted provider to have HasIOSMobbinUIDesign() == true")
	}

	raw := `{
		"projects": {
			"omitted": {
				"repo": "sachin/omitted",
				"git_remote": "https://forgejo.local/sachin/omitted.git"
			},
			"ios-full": {
				"repo": "sachin/polestr",
				"git_remote": "https://forgejo.local/sachin/polestr.git",
				"ui_design": {
					"enabled": true,
					"platform": "  IOS  ",
					"provider": "  MOBBIN  ",
					"design_system_path": " ./docs//design-system.md ",
					"screens_path": " docs/screens.md ",
					"mobbin_collections": ["  Polestr UI & Motion References  ", "", "   ", "Onboarding"],
					"mockup_viewport": " 430x932 "
				}
			},
			"ios-default-provider": {
				"repo": "sachin/ios-default",
				"git_remote": "https://forgejo.local/sachin/ios-default.git",
				"ui_design": {
					"enabled": true,
					"platform": "ios",
					"mobbin_collections": ["   "]
				}
			},
			"ios-provider-none": {
				"repo": "sachin/ios-skip",
				"git_remote": "https://forgejo.local/sachin/ios-skip.git",
				"ui_design": {
					"enabled": true,
					"platform": "ios",
					"provider": "none"
				}
			},
			"ios-disabled": {
				"repo": "sachin/ios-disabled",
				"git_remote": "https://forgejo.local/sachin/ios-disabled.git",
				"ui_design": {
					"enabled": false,
					"platform": "ios",
					"provider": "mobbin"
				}
			},
			"web-disabled": {
				"repo": "sachin/web-app",
				"git_remote": "https://forgejo.local/sachin/web-app.git",
				"ui_design": {
					"enabled": false,
					"platform": "WEB"
				}
			},
			"android-skip": {
				"repo": "sachin/android-app",
				"git_remote": "https://forgejo.local/sachin/android-app.git",
				"ui_design": {
					"enabled": true,
					"platform": "android",
					"provider": "none"
				}
			},
			"desktop-skip": {
				"repo": "sachin/desktop-app",
				"git_remote": "https://forgejo.local/sachin/desktop-app.git",
				"ui_design": {
					"enabled": false,
					"platform": "desktop",
					"provider": "none"
				}
			}
		}
	}`
	projects, err := ParseProjectRegistry([]byte(raw))
	if err != nil {
		t.Fatalf("ParseProjectRegistry: %v", err)
	}

	omitted := projects["omitted"].UIDesign
	if omitted.HasIOSMobbinUIDesign() || omitted.EffectiveProvider() != UIProviderNone || omitted.EffectiveViewport() != DefaultMockupViewport {
		t.Fatalf("unexpected omitted ui_design: %+v", omitted)
	}

	iosFull := projects["ios-full"].UIDesign
	if !iosFull.HasIOSMobbinUIDesign() || iosFull.Platform != UIPlatformIOS || iosFull.Provider != UIProviderMobbin {
		t.Fatalf("unexpected ios-full ui_design: %+v", iosFull)
	}
	if iosFull.DesignSystemPath != "docs/design-system.md" || iosFull.ScreensPath != "docs/screens.md" {
		t.Fatalf("unexpected ios-full paths: design=%q screens=%q", iosFull.DesignSystemPath, iosFull.ScreensPath)
	}
	wantCols := []string{"Polestr UI & Motion References", "Onboarding"}
	if !slices.Equal(iosFull.MobbinCollections, wantCols) {
		t.Fatalf("ios-full MobbinCollections = %#v, want %#v", iosFull.MobbinCollections, wantCols)
	}
	if iosFull.MockupViewport != "430x932" || iosFull.EffectiveViewport() != "430x932" {
		t.Fatalf("ios-full viewport = %q (effective %q), want 430x932", iosFull.MockupViewport, iosFull.EffectiveViewport())
	}

	iosDef := projects["ios-default-provider"].UIDesign
	if !iosDef.HasIOSMobbinUIDesign() || iosDef.EffectiveProvider() != UIProviderMobbin || iosDef.EffectiveViewport() != DefaultMockupViewport {
		t.Fatalf("unexpected ios-default-provider ui_design: %+v", iosDef)
	}
	if iosDef.MobbinCollections != nil {
		t.Fatalf("expected blank-only mobbin_collections to normalize to nil, got %#v", iosDef.MobbinCollections)
	}

	for _, name := range []string{"ios-provider-none", "ios-disabled", "web-disabled", "android-skip", "desktop-skip"} {
		if projects[name].UIDesign.HasIOSMobbinUIDesign() {
			t.Fatalf("project %q unexpectedly has HasIOSMobbinUIDesign() == true: %+v", name, projects[name].UIDesign)
		}
	}
	if projects["web-disabled"].UIDesign.Platform != "web" || projects["web-disabled"].UIDesign.EffectiveProvider() != UIProviderNone {
		t.Fatalf("unexpected web-disabled ui_design: %+v", projects["web-disabled"].UIDesign)
	}
	if projects["android-skip"].UIDesign.Platform != "android" || projects["android-skip"].UIDesign.EffectiveProvider() != UIProviderNone {
		t.Fatalf("unexpected android-skip ui_design: %+v", projects["android-skip"].UIDesign)
	}

	// Verify deploy/projects.example.json documents ui_design on hatchery-ios-test and polestr ONLY.
	exampleProjects, err := LoadProjectRegistry(filepath.Join("..", "..", "deploy", "projects.example.json"))
	if err != nil {
		t.Fatalf("LoadProjectRegistry(deploy/projects.example.json): %v", err)
	}
	htUI := exampleProjects["hatchery-test"].UIDesign
	if htUI.Enabled || htUI.Platform != "" || htUI.Provider != "" || htUI.HasIOSMobbinUIDesign() {
		t.Fatalf("hatchery-test must remain without ui_design, got %+v", htUI)
	}
	iosTestUI := exampleProjects["hatchery-ios-test"].UIDesign
	if !iosTestUI.HasIOSMobbinUIDesign() || iosTestUI.DesignSystemPath != "docs/design-system.md" || iosTestUI.ScreensPath != "docs/screens.md" || iosTestUI.EffectiveViewport() != DefaultMockupViewport {
		t.Fatalf("unexpected hatchery-ios-test ui_design: %+v", iosTestUI)
	}
	polestrUI := exampleProjects["polestr"].UIDesign
	if !polestrUI.HasIOSMobbinUIDesign() || polestrUI.DesignSystemPath != "docs/design/design-system.md" || polestrUI.ScreensPath != "docs/design/ui-design-and-interactions.md" || polestrUI.EffectiveViewport() != DefaultMockupViewport {
		t.Fatalf("unexpected polestr ui_design: %+v", polestrUI)
	}
	if !slices.Equal(polestrUI.MobbinCollections, []string{"Polestr UI & Motion References"}) {
		t.Fatalf("polestr MobbinCollections = %#v, want [Polestr UI & Motion References]", polestrUI.MobbinCollections)
	}
	if exampleProjects["hatchery-test"].Compound.Enabled || exampleProjects["hatchery-ios-test"].Compound.Enabled {
		t.Fatal("staging example projects must not enable compound")
	}
	if !exampleProjects["polestr"].Compound.Enabled || !slices.Equal(exampleProjects["polestr"].Compound.Reviewers, []string{"sachin"}) {
		t.Fatalf("unexpected polestr compound config: %+v", exampleProjects["polestr"].Compound)
	}
}

func TestProjectConfig_UIDesignFailClosedRejections(t *testing.T) {
	mobbinIOSOnlyErr := `ui_design provider "mobbin" is only supported for platform "ios"`
	cases := []struct {
		name    string
		uiJSON  string
		wantErr string
	}{
		{
			name:    "mobbin on web enabled",
			uiJSON:  `{"enabled":true,"platform":"web","provider":"mobbin"}`,
			wantErr: mobbinIOSOnlyErr,
		},
		{
			name:    "mobbin on android disabled",
			uiJSON:  `{"enabled":false,"platform":"android","provider":"mobbin"}`,
			wantErr: mobbinIOSOnlyErr,
		},
		{
			name:    "mobbin with empty platform",
			uiJSON:  `{"enabled":true,"provider":"mobbin"}`,
			wantErr: mobbinIOSOnlyErr,
		},
		{
			name:    "enabled non-ios web without provider none",
			uiJSON:  `{"enabled":true,"platform":"web"}`,
			wantErr: mobbinIOSOnlyErr,
		},
		{
			name:    "enabled desktop without provider none",
			uiJSON:  `{"enabled":true,"platform":"desktop"}`,
			wantErr: mobbinIOSOnlyErr,
		},
		{
			name:    "enabled empty platform without provider none",
			uiJSON:  `{"enabled":true}`,
			wantErr: mobbinIOSOnlyErr,
		},
		{
			name:    "unsupported platform",
			uiJSON:  `{"enabled":false,"platform":"tvos"}`,
			wantErr: "unsupported ui_design.platform",
		},
		{
			name:    "unsupported provider",
			uiJSON:  `{"enabled":true,"platform":"ios","provider":"figma"}`,
			wantErr: "unsupported ui_design.provider",
		},
		{
			name:    "design_system_path leading slash",
			uiJSON:  `{"enabled":true,"platform":"ios","design_system_path":"/etc/design-system.md"}`,
			wantErr: "invalid ui_design.design_system_path",
		},
		{
			name:    "design_system_path traversal",
			uiJSON:  `{"enabled":true,"platform":"ios","design_system_path":"../secrets.md"}`,
			wantErr: "must not contain traversal",
		},
		{
			name:    "design_system_path nested traversal",
			uiJSON:  `{"enabled":true,"platform":"ios","design_system_path":"docs/../../secrets.md"}`,
			wantErr: "must not contain traversal",
		},
		{
			name:    "design_system_path backslash",
			uiJSON:  `{"enabled":true,"platform":"ios","design_system_path":"docs\\design.md"}`,
			wantErr: "invalid ui_design.design_system_path",
		},
		{
			name:    "design_system_path dot",
			uiJSON:  `{"enabled":true,"platform":"ios","design_system_path":"./"}`,
			wantErr: "invalid ui_design.design_system_path",
		},
		{
			name:    "screens_path traversal",
			uiJSON:  `{"enabled":true,"platform":"ios","screens_path":"../screens.md"}`,
			wantErr: "must not contain traversal",
		},
		{
			name:    "screens_path leading slash",
			uiJSON:  `{"enabled":true,"platform":"ios","screens_path":"/screens.md"}`,
			wantErr: "invalid ui_design.screens_path",
		},
		{
			name:    "screens_path dot",
			uiJSON:  `{"enabled":true,"platform":"ios","screens_path":"."}`,
			wantErr: "invalid ui_design.screens_path",
		},
		{
			name:    "screens_path nul byte",
			uiJSON:  `{"enabled":true,"platform":"ios","screens_path":"docs/screens\u0000.md"}`,
			wantErr: "invalid ui_design.screens_path",
		},
		{
			name:    "viewport zero width",
			uiJSON:  `{"enabled":true,"platform":"ios","mockup_viewport":"000x852"}`,
			wantErr: "invalid ui_design.mockup_viewport",
		},
		{
			name:    "viewport zero height",
			uiJSON:  `{"enabled":true,"platform":"ios","mockup_viewport":"393x000"}`,
			wantErr: "invalid ui_design.mockup_viewport",
		},
		{
			name:    "viewport too few digits",
			uiJSON:  `{"enabled":true,"platform":"ios","mockup_viewport":"99x852"}`,
			wantErr: "invalid ui_design.mockup_viewport",
		},
		{
			name:    "viewport too many digits",
			uiJSON:  `{"enabled":true,"platform":"ios","mockup_viewport":"12345x852"}`,
			wantErr: "invalid ui_design.mockup_viewport",
		},
		{
			name:    "viewport uppercase X",
			uiJSON:  `{"enabled":true,"platform":"ios","mockup_viewport":"393X852"}`,
			wantErr: "invalid ui_design.mockup_viewport",
		},
		{
			name:    "viewport malformed",
			uiJSON:  `{"enabled":true,"platform":"ios","mockup_viewport":"iphone-16"}`,
			wantErr: "invalid ui_design.mockup_viewport",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"projects":{"p":{"repo":"a/b","git_remote":"https://x/a/b.git","ui_design":` + tc.uiJSON + `}}}`
			_, err := ParseProjectRegistry([]byte(raw))
			if err == nil {
				t.Fatalf("expected error containing %q for %s", tc.wantErr, tc.uiJSON)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestProjectConfig_FeedbackValidationAndDefaults(t *testing.T) {
	var zeroFB FeedbackConfig
	if zeroFB.EffectiveIntakeState() != DefaultFeedbackIntakeState {
		t.Fatalf("zero EffectiveIntakeState() = %q, want %q", zeroFB.EffectiveIntakeState(), DefaultFeedbackIntakeState)
	}
	if !slices.Equal(zeroFB.EffectiveIntakeLabels(), []string{DefaultFeedbackIntakeLabel}) {
		t.Fatalf("zero EffectiveIntakeLabels() = %#v, want [%q]", zeroFB.EffectiveIntakeLabels(), DefaultFeedbackIntakeLabel)
	}
	if _, ok := zeroFB.SourceConfig("testflight"); ok {
		t.Fatal("zero SourceConfig(testflight) = true, want false")
	}

	var zeroSrc FeedbackSourceConfig
	if zeroSrc.EffectiveIssuerIDCredential() != "asc-issuer-id" {
		t.Fatalf("zero EffectiveIssuerIDCredential() = %q, want asc-issuer-id", zeroSrc.EffectiveIssuerIDCredential())
	}
	if zeroSrc.EffectiveKeyIDCredential() != "asc-key-id" {
		t.Fatalf("zero EffectiveKeyIDCredential() = %q, want asc-key-id", zeroSrc.EffectiveKeyIDCredential())
	}
	if zeroSrc.EffectivePrivateKeyCredential() != "asc-private-key-p8" {
		t.Fatalf("zero EffectivePrivateKeyCredential() = %q, want asc-private-key-p8", zeroSrc.EffectivePrivateKeyCredential())
	}

	// Unnormalized struct literal lookup should still work case-insensitively and fail closed when disabled.
	literalFB := FeedbackConfig{
		Enabled: true,
		Sources: map[string]FeedbackSourceConfig{
			"TestFlight": {Enabled: true, AppID: "6845384814"},
			"Webhook":    {Enabled: false},
		},
	}
	if src, ok := literalFB.SourceConfig("  testflight "); !ok || src.AppID != "6845384814" {
		t.Fatalf("literal SourceConfig(testflight) = (%+v, %v), want enabled TestFlight", src, ok)
	}
	if _, ok := literalFB.SourceConfig("webhook"); ok {
		t.Fatal("disabled source SourceConfig(webhook) = true, want false")
	}
	if _, ok := literalFB.SourceConfig(" "); ok {
		t.Fatal("empty source SourceConfig('') = true, want false")
	}
	if _, ok := literalFB.SourceConfig("unknown"); ok {
		t.Fatal("unknown source SourceConfig(unknown) = true, want false")
	}
	literalFB.Enabled = false
	if _, ok := literalFB.SourceConfig("testflight"); ok {
		t.Fatal("disabled feedback SourceConfig(testflight) = true, want false")
	}

	raw := `{
		"projects": {
			"omitted": {
				"repo": "sachin/omitted",
				"git_remote": "https://forgejo.local/sachin/omitted.git"
			},
			"full-feedback": {
				"repo": "sachin/polestr",
				"git_remote": "https://forgejo.local/sachin/polestr.git",
				"trigger_states": ["Ready", "Todo"],
				"feedback": {
					"enabled": true,
					"intake_state": "  Triage  ",
					"intake_labels": ["  User Feedback  ", "", "   ", "  Beta  "],
					"assignee": "  Sachin Kundu  ",
					"notify_webhook_url": "  https://hooks.example.com/feedback/polestr  ",
					"sources": {
						"  TestFlight  ": {
							"enabled": true,
							"app_id": " 6845384814 ",
							"bundle_id": " com.voxdez.polestr ",
							"webhook_secret_credential": " asc-polestr-webhook-secret ",
							"issuer_id_credential": " custom-issuer-id ",
							"key_id_credential": " custom-key-id ",
							"private_key_credential": " custom-key.p8 ",
							"poll_fallback": true
						},
						"WEBHOOK": {
							"enabled": true,
							"webhook_secret_credential": "generic-feedback-secret_1"
						}
					}
				}
			},
			"defaults-and-disabled-source": {
				"repo": "sachin/defaults",
				"git_remote": "https://forgejo.local/sachin/defaults.git",
				"feedback": {
					"enabled": true,
					"intake_labels": ["   "],
					"sources": {
						"testflight": {
							"enabled": false
						}
					}
				}
			}
		}
	}`
	projects, err := ParseProjectRegistry([]byte(raw))
	if err != nil {
		t.Fatalf("ParseProjectRegistry: %v", err)
	}

	omitted := projects["omitted"].Feedback
	if omitted.Enabled || omitted.EffectiveIntakeState() != DefaultFeedbackIntakeState {
		t.Fatalf("unexpected omitted feedback: %+v", omitted)
	}

	full := projects["full-feedback"].Feedback
	if !full.Enabled || full.IntakeState != "Triage" || full.EffectiveIntakeState() != "Triage" {
		t.Fatalf("unexpected full intake_state: %+v", full)
	}
	if !slices.Equal(full.EffectiveIntakeLabels(), []string{"User Feedback", "Beta"}) {
		t.Fatalf("EffectiveIntakeLabels() = %#v, want [User Feedback, Beta]", full.EffectiveIntakeLabels())
	}
	if full.Assignee != "Sachin Kundu" || full.NotifyWebhookURL != "https://hooks.example.com/feedback/polestr" {
		t.Fatalf("unexpected assignee/notify_webhook_url: %+v", full)
	}
	tf, ok := full.SourceConfig("TESTFLIGHT")
	if !ok || !tf.PollFallback || tf.AppID != "6845384814" || tf.BundleID != "com.voxdez.polestr" {
		t.Fatalf("unexpected testflight source config: (%+v, %v)", tf, ok)
	}
	if tf.EffectiveIssuerIDCredential() != "custom-issuer-id" ||
		tf.EffectiveKeyIDCredential() != "custom-key-id" ||
		tf.EffectivePrivateKeyCredential() != "custom-key.p8" {
		t.Fatalf("unexpected custom ASC credentials: %+v", tf)
	}
	wh, ok := full.SourceConfig("webhook")
	if !ok || wh.WebhookSecretCredential != "generic-feedback-secret_1" {
		t.Fatalf("unexpected webhook source config: (%+v, %v)", wh, ok)
	}

	defs := projects["defaults-and-disabled-source"].Feedback
	if defs.EffectiveIntakeState() != DefaultFeedbackIntakeState {
		t.Fatalf("defs EffectiveIntakeState() = %q, want %q", defs.EffectiveIntakeState(), DefaultFeedbackIntakeState)
	}
	if !slices.Equal(defs.EffectiveIntakeLabels(), []string{DefaultFeedbackIntakeLabel}) {
		t.Fatalf("defs EffectiveIntakeLabels() = %#v, want [%q]", defs.EffectiveIntakeLabels(), DefaultFeedbackIntakeLabel)
	}
	if _, ok := defs.SourceConfig("testflight"); ok {
		t.Fatal("disabled testflight source must return ok=false")
	}

	// Verify deploy/projects.example.json documents feedback on polestr.
	exampleProjects, err := LoadProjectRegistry(filepath.Join("..", "..", "deploy", "projects.example.json"))
	if err != nil {
		t.Fatalf("LoadProjectRegistry(deploy/projects.example.json): %v", err)
	}
	if exampleProjects["hatchery-test"].Feedback.Enabled || exampleProjects["hatchery-ios-test"].Feedback.Enabled {
		t.Fatal("expected feedback disabled on hatchery-test and hatchery-ios-test in projects.example.json")
	}
	polestrFB := exampleProjects["polestr"].Feedback
	if !polestrFB.Enabled || polestrFB.EffectiveIntakeState() != "Backlog" || polestrFB.Assignee != "Sachin Kundu" {
		t.Fatalf("unexpected polestr feedback in projects.example.json: %+v", polestrFB)
	}
	if !slices.Equal(polestrFB.EffectiveIntakeLabels(), []string{"User Feedback"}) {
		t.Fatalf("unexpected polestr intake_labels: %#v", polestrFB.EffectiveIntakeLabels())
	}
	polestrTF, ok := polestrFB.SourceConfig("testflight")
	if !ok || polestrTF.AppID != "6845384814" || polestrTF.BundleID != "com.voxdez.polestr" || polestrTF.WebhookSecretCredential != "asc-polestr-webhook-secret" {
		t.Fatalf("unexpected polestr testflight source in projects.example.json: (%+v, %v)", polestrTF, ok)
	}
	if polestrTF.EffectiveIssuerIDCredential() != "asc-issuer-id" ||
		polestrTF.EffectiveKeyIDCredential() != "asc-key-id" ||
		polestrTF.EffectivePrivateKeyCredential() != "asc-private-key-p8" {
		t.Fatalf("unexpected default ASC credentials on polestr: %+v", polestrTF)
	}
}

func TestProjectConfig_FeedbackFailClosedRejections(t *testing.T) {
	tooLongCred := strings.Repeat("a", 129)
	tooLongAppID := strings.Repeat("1", 33)

	cases := []struct {
		name        string
		projectJSON string
		wantErr     string
	}{
		{
			name:        "intake_state overlaps default Todo",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"enabled":true,"intake_state":"Todo"}}`,
			wantErr:     "must not overlap trigger_states",
		},
		{
			name:        "intake_state overlaps default Ready case-insensitively",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"enabled":true,"intake_state":"ready"}}`,
			wantErr:     "must not overlap trigger_states",
		},
		{
			name:        "intake_state overlaps custom trigger_states",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","trigger_states":["Queued"],"feedback":{"enabled":true,"intake_state":"queued"}}`,
			wantErr:     "must not overlap trigger_states",
		},
		{
			name:        "default Backlog intake_state overlaps Backlog trigger_states",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","trigger_states":["Backlog"],"feedback":{"enabled":true}}`,
			wantErr:     "must not overlap trigger_states",
		},
		{
			name:        "intake_state Todo rejected even with custom non-Todo trigger_states",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","trigger_states":["Queued"],"feedback":{"enabled":true,"intake_state":"Todo"}}`,
			wantErr:     "must not overlap trigger_states",
		},
		{
			name:        "intake_state Ready rejected even with custom non-Ready trigger_states",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","trigger_states":["Queued"],"feedback":{"enabled":true,"intake_state":"READY"}}`,
			wantErr:     "must not overlap trigger_states",
		},
		{
			name:        "notify_webhook_url non-http scheme",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"notify_webhook_url":"ftp://hooks.example.com/hook"}}`,
			wantErr:     "invalid feedback.notify_webhook_url",
		},
		{
			name:        "notify_webhook_url empty host",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"notify_webhook_url":"https://"}}`,
			wantErr:     "invalid feedback.notify_webhook_url",
		},
		{
			name:        "notify_webhook_url port-only host",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"notify_webhook_url":"https://:8080/hook"}}`,
			wantErr:     "invalid feedback.notify_webhook_url",
		},
		{
			name:        "notify_webhook_url internal whitespace",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"notify_webhook_url":"https://hooks.example.com/bad path"}}`,
			wantErr:     "invalid feedback.notify_webhook_url",
		},
		{
			name:        "empty source key",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"sources":{"   ":{"enabled":false}}}}`,
			wantErr:     "empty source name",
		},
		{
			name:        "duplicate case-insensitive source keys",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"sources":{"TestFlight":{"enabled":false},"testflight":{"enabled":false}}}}`,
			wantErr:     "duplicate source",
		},
		{
			name:        "unsupported source name",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"sources":{"playstore":{"enabled":false}}}}`,
			wantErr:     "unsupported feedback source",
		},
		{
			name:        "enabled testflight missing webhook_secret_credential",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"enabled":true,"sources":{"testflight":{"enabled":true,"app_id":"6845384814"}}}}`,
			wantErr:     "requires webhook_secret_credential",
		},
		{
			name:        "enabled webhook missing webhook_secret_credential",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"enabled":true,"sources":{"webhook":{"enabled":true}}}}`,
			wantErr:     "requires webhook_secret_credential",
		},
		{
			name:        "enabled testflight missing app_id",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"enabled":true,"sources":{"testflight":{"enabled":true,"webhook_secret_credential":"sec"}}}}`,
			wantErr:     "invalid numeric app_id",
		},
		{
			name:        "enabled testflight non-numeric app_id",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"enabled":true,"sources":{"testflight":{"enabled":true,"app_id":"com.voxdez.polestr","webhook_secret_credential":"sec"}}}}`,
			wantErr:     "invalid numeric app_id",
		},
		{
			name:        "enabled testflight too-short app_id",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"enabled":true,"sources":{"testflight":{"enabled":true,"app_id":"123","webhook_secret_credential":"sec"}}}}`,
			wantErr:     "invalid numeric app_id",
		},
		{
			name:        "enabled testflight too-long app_id",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"enabled":true,"sources":{"testflight":{"enabled":true,"app_id":"` + tooLongAppID + `","webhook_secret_credential":"sec"}}}}`,
			wantErr:     "invalid numeric app_id",
		},
		{
			name:        "credential with traversal dots",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"sources":{"webhook":{"enabled":false,"webhook_secret_credential":"../etc/passwd"}}}}`,
			wantErr:     "invalid credential filename",
		},
		{
			name:        "credential with embedded double dots",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"sources":{"testflight":{"enabled":false,"issuer_id_credential":"asc..issuer"}}}}`,
			wantErr:     "invalid credential filename",
		},
		{
			name:        "credential with path separator",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"sources":{"testflight":{"enabled":false,"key_id_credential":"dir/asc-key"}}}}`,
			wantErr:     "invalid credential filename",
		},
		{
			name:        "credential with leading dot",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"sources":{"testflight":{"enabled":false,"private_key_credential":".hidden-key"}}}}`,
			wantErr:     "invalid credential filename",
		},
		{
			name:        "credential exceeding 128 chars",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","feedback":{"sources":{"webhook":{"enabled":false,"webhook_secret_credential":"` + tooLongCred + `"}}}}`,
			wantErr:     "invalid credential filename",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"projects":{"p":` + tc.projectJSON + `}}`
			_, err := ParseProjectRegistry([]byte(raw))
			if err == nil {
				t.Fatalf("expected error containing %q for %s", tc.wantErr, tc.projectJSON)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestCompoundConfig_ParseDefaultsAndValidation(t *testing.T) {
	var zero CompoundConfig
	if zero.Enabled {
		t.Fatal("zero CompoundConfig.Enabled = true, want false (fail-closed)")
	}
	if zero.EffectiveEvalMode() != CompoundEvalModeProject {
		t.Fatalf("EffectiveEvalMode = %q, want %q", zero.EffectiveEvalMode(), CompoundEvalModeProject)
	}
	if zero.EffectiveEvalTasksDir() != DefaultCompoundEvalTasksDir {
		t.Fatalf("EffectiveEvalTasksDir = %q, want %q", zero.EffectiveEvalTasksDir(), DefaultCompoundEvalTasksDir)
	}

	raw := `{
		"projects": {
			"polestr": {
				"repo": "sachin/polestr",
				"git_remote": "https://forgejo.local/sachin/polestr.git",
				"compound": {
					"enabled": true,
					"reviewers": [" sachin ", "SACHIN", "alice", ""],
					"eval_mode": "PROJECT_PLUS_TIER_A",
					"eval_tasks_dir": "evals/tasks/"
				}
			},
			"optout": {
				"repo": "sachin/optout",
				"git_remote": "https://forgejo.local/sachin/optout.git"
			}
		}
	}`
	projects, err := ParseProjectRegistry([]byte(raw))
	if err != nil {
		t.Fatalf("ParseProjectRegistry: %v", err)
	}
	p := projects["polestr"]
	if !p.Compound.Enabled {
		t.Fatal("polestr Compound.Enabled = false, want true")
	}
	if !slices.Equal(p.Compound.Reviewers, []string{"sachin", "alice"}) {
		t.Fatalf("polestr Compound.Reviewers = %v, want [sachin alice]", p.Compound.Reviewers)
	}
	if p.Compound.EffectiveEvalMode() != CompoundEvalModeProjectPlusTierA {
		t.Fatalf("polestr eval_mode = %q", p.Compound.EffectiveEvalMode())
	}
	if p.Compound.EffectiveEvalTasksDir() != "evals/tasks" {
		t.Fatalf("polestr eval_tasks_dir = %q", p.Compound.EffectiveEvalTasksDir())
	}
	if projects["optout"].Compound.Enabled {
		t.Fatal("optout Compound.Enabled = true, want false")
	}

	errCases := []struct {
		name        string
		projectJSON string
		wantErr     string
	}{
		{
			name:        "unsupported eval_mode",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","compound":{"enabled":true,"eval_mode":"fallback"}}`,
			wantErr:     "unsupported compound.eval_mode",
		},
		{
			name:        "eval_tasks_dir traversal",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","compound":{"enabled":true,"eval_tasks_dir":"../evals/tasks"}}`,
			wantErr:     "must not contain traversal",
		},
		{
			name:        "eval_tasks_dir absolute",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","compound":{"enabled":true,"eval_tasks_dir":"/opt/hatchery/evals/tasks"}}`,
			wantErr:     "invalid compound.eval_tasks_dir",
		},
		{
			name:        "eval_tasks_dir protected .git",
			projectJSON: `{"repo":"a/b","git_remote":"https://x/a/b.git","compound":{"enabled":true,"eval_tasks_dir":".git/hooks"}}`,
			wantErr:     "protected compound.eval_tasks_dir",
		},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseProjectRegistry([]byte(`{"projects":{"p":` + tc.projectJSON + `}}`))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestProjectConfig_PlatformValidationAndInference(t *testing.T) {
	if got := ValidPlatforms(); !slices.Equal(got, []string{PlatformDefault, PlatformIOS}) {
		t.Fatalf("ValidPlatforms() = %#v, want [%q %q]", got, PlatformDefault, PlatformIOS)
	}
	// Mutating the returned slice must not affect subsequent calls.
	vp := ValidPlatforms()
	vp[0] = "mutated"
	if got := ValidPlatforms(); !slices.Equal(got, []string{PlatformDefault, PlatformIOS}) {
		t.Fatalf("ValidPlatforms() mutated to %#v", got)
	}

	effectiveCases := []struct {
		name string
		cfg  ProjectConfig
		want string
	}{
		{name: "zero config defaults to default", cfg: ProjectConfig{}, want: PlatformDefault},
		{name: "explicit default", cfg: ProjectConfig{Platform: "default"}, want: PlatformDefault},
		{name: "explicit ios normalized", cfg: ProjectConfig{Platform: "  IOS  "}, want: PlatformIOS},
		{name: "explicit default overrides macos runner", cfg: ProjectConfig{Platform: "default", CodeRunner: "macos"}, want: PlatformDefault},
		{name: "inferred ios from macos code_runner", cfg: ProjectConfig{CodeRunner: "macos"}, want: PlatformIOS},
		{name: "inferred ios from mixed-case macos code_runner", cfg: ProjectConfig{CodeRunner: " MacOS "}, want: PlatformIOS},
		{name: "inferred ios from ui_design platform", cfg: ProjectConfig{UIDesign: UIDesignConfig{Platform: "  ios "}}, want: PlatformIOS},
		{name: "firecracker runner defaults to default", cfg: ProjectConfig{CodeRunner: "firecracker"}, want: PlatformDefault},
	}
	for _, tc := range effectiveCases {
		if got := tc.cfg.EffectivePlatform(); got != tc.want {
			t.Fatalf("%s: EffectivePlatform() = %q, want %q", tc.name, got, tc.want)
		}
	}

	raw := `{
		"projects": {
			"omitted": {
				"repo": "sachin/omitted",
				"git_remote": "https://forgejo.local/sachin/omitted.git"
			},
			"explicit-default": {
				"repo": "sachin/explicit-default",
				"git_remote": "https://forgejo.local/sachin/explicit-default.git",
				"platform": "  DEFAULT  "
			},
			"explicit-ios": {
				"repo": "sachin/explicit-ios",
				"git_remote": "https://forgejo.local/sachin/explicit-ios.git",
				"platform": "  IOS  "
			},
			"inferred-macos": {
				"repo": "sachin/inferred-macos",
				"git_remote": "https://forgejo.local/sachin/inferred-macos.git",
				"code_runner": "macos"
			},
			"inferred-ui-ios": {
				"repo": "sachin/inferred-ui-ios",
				"git_remote": "https://forgejo.local/sachin/inferred-ui-ios.git",
				"ui_design": {
					"enabled": true,
					"platform": "ios"
				}
			},
			"ios-project-minimal-ui": {
				"repo": "sachin/ios-minimal-ui",
				"git_remote": "https://forgejo.local/sachin/ios-minimal-ui.git",
				"platform": "ios",
				"ui_design": {
					"enabled": true
				}
			}
		}
	}`
	projects, err := ParseProjectRegistry([]byte(raw))
	if err != nil {
		t.Fatalf("ParseProjectRegistry: %v", err)
	}

	wantParsed := map[string]struct {
		platform  string
		effective string
	}{
		"omitted":                {platform: "", effective: PlatformDefault},
		"explicit-default":       {platform: PlatformDefault, effective: PlatformDefault},
		"explicit-ios":           {platform: PlatformIOS, effective: PlatformIOS},
		"inferred-macos":         {platform: "", effective: PlatformIOS},
		"inferred-ui-ios":        {platform: "", effective: PlatformIOS},
		"ios-project-minimal-ui": {platform: PlatformIOS, effective: PlatformIOS},
	}
	for name, want := range wantParsed {
		got, ok := projects[name]
		if !ok {
			t.Fatalf("missing parsed project %q", name)
		}
		if got.Platform != want.platform {
			t.Fatalf("project %q Platform = %q, want %q", name, got.Platform, want.platform)
		}
		if got.EffectivePlatform() != want.effective {
			t.Fatalf("project %q EffectivePlatform() = %q, want %q", name, got.EffectivePlatform(), want.effective)
		}
	}

	// Project with platform: "ios" and ui_design: {"enabled": true} (without repeating ui_design.platform)
	// persists resolved platform/provider so runtime helpers work without extra context.
	minUI := projects["ios-project-minimal-ui"]
	if !minUI.UIDesign.IsEnabled() {
		t.Fatalf("ios-project-minimal-ui UIDesign.IsEnabled() = false, want true")
	}
	if minUI.UIDesign.Platform != UIPlatformIOS || minUI.UIDesign.Provider != UIProviderMobbin {
		t.Fatalf("ios-project-minimal-ui UIDesign = (platform=%q, provider=%q), want (%q, %q)",
			minUI.UIDesign.Platform, minUI.UIDesign.Provider, UIPlatformIOS, UIProviderMobbin)
	}
	if !minUI.UIDesign.HasIOSMobbinUIDesign() {
		t.Fatal("ios-project-minimal-ui HasIOSMobbinUIDesign() = false, want true")
	}
	if !minUI.UIDesign.HasMobbinUIDesign() {
		t.Fatal("ios-project-minimal-ui HasMobbinUIDesign() = false, want true")
	}
	if got := minUI.UIDesign.EffectiveProviderForPlatform(minUI.EffectivePlatform()); got != UIProviderMobbin {
		t.Fatalf("ios-project-minimal-ui EffectiveProviderForPlatform = %q, want %q", got, UIProviderMobbin)
	}
	if !minUI.UIDesign.HasMobbinUIDesignForPlatform(minUI.EffectivePlatform()) {
		t.Fatal("ios-project-minimal-ui HasMobbinUIDesignForPlatform = false, want true")
	}

	// Fail-closed rejection of invalid platform values.
	for _, bad := range []string{"web", "android", "macos", "  tvos  "} {
		badRaw := `{"projects":{"p":{"repo":"a/b","git_remote":"https://x/a/b.git","platform":"` + bad + `"}}}`
		_, err := ParseProjectRegistry([]byte(badRaw))
		if err == nil {
			t.Fatalf("expected validation error for platform %q", bad)
		}
		if !strings.Contains(err.Error(), "has unsupported platform") {
			t.Fatalf("unexpected error for platform %q: %v", bad, err)
		}
	}

	// Fail-closed rejection when explicit platform: "default" enables ui_design without provider: "none",
	// or when platform: "ios" explicitly conflicts with ui_design.platform: "web".
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "default platform with enabled ui_design",
			raw:  `{"projects":{"p":{"repo":"a/b","git_remote":"https://x/a/b.git","platform":"default","ui_design":{"enabled":true}}}}`,
		},
		{
			name: "ios platform with web ui_design",
			raw:  `{"projects":{"p":{"repo":"a/b","git_remote":"https://x/a/b.git","platform":"ios","ui_design":{"enabled":true,"platform":"web"}}}}`,
		},
	} {
		if _, err := ParseProjectRegistry([]byte(tc.raw)); err == nil || !strings.Contains(err.Error(), `ui_design provider "mobbin" is only supported for platform "ios"`) {
			t.Fatalf("%s: expected fail-closed ui_design error, got %v", tc.name, err)
		}
	}

	// Verify deploy/projects.example.json sets explicit platforms.
	exampleProjects, err := LoadProjectRegistry(filepath.Join("..", "..", "deploy", "projects.example.json"))
	if err != nil {
		t.Fatalf("LoadProjectRegistry(deploy/projects.example.json): %v", err)
	}
	exampleWant := map[string]string{
		"hatchery-test":     PlatformDefault,
		"hatchery-ios-test": PlatformIOS,
		"polestr":           PlatformIOS,
	}
	for name, want := range exampleWant {
		cfg, ok := exampleProjects[name]
		if !ok {
			t.Fatalf("deploy/projects.example.json missing project %q", name)
		}
		if cfg.Platform != want || cfg.EffectivePlatform() != want {
			t.Fatalf("deploy/projects.example.json project %q platform=%q effective=%q, want %q", name, cfg.Platform, cfg.EffectivePlatform(), want)
		}
	}
}

func TestUIDesignConfig_GenericCapabilityHelpers(t *testing.T) {
	cases := []struct {
		name               string
		ui                 UIDesignConfig
		projectPlatform    string
		wantEnabled        bool
		wantProvider       string
		wantProviderForPlt string
		wantMobbin         bool
		wantMobbinForPlt   bool
		wantIOSMobbin      bool
	}{
		{
			name:               "zero config",
			ui:                 UIDesignConfig{},
			projectPlatform:    PlatformIOS,
			wantEnabled:        false,
			wantProvider:       UIProviderNone,
			wantProviderForPlt: UIProviderNone,
			wantMobbin:         false,
			wantMobbinForPlt:   false,
			wantIOSMobbin:      false,
		},
		{
			name:               "enabled with ios project platform only",
			ui:                 UIDesignConfig{Enabled: true},
			projectPlatform:    "  IOS  ",
			wantEnabled:        true,
			wantProvider:       UIProviderNone,
			wantProviderForPlt: UIProviderMobbin,
			wantMobbin:         false,
			wantMobbinForPlt:   true,
			wantIOSMobbin:      false,
		},
		{
			name:               "enabled with default project platform only",
			ui:                 UIDesignConfig{Enabled: true},
			projectPlatform:    PlatformDefault,
			wantEnabled:        true,
			wantProvider:       UIProviderNone,
			wantProviderForPlt: UIProviderNone,
			wantMobbin:         false,
			wantMobbinForPlt:   false,
			wantIOSMobbin:      false,
		},
		{
			name:               "enabled with provider none overrides ios project platform",
			ui:                 UIDesignConfig{Enabled: true, Provider: "  NONE  "},
			projectPlatform:    PlatformIOS,
			wantEnabled:        false,
			wantProvider:       UIProviderNone,
			wantProviderForPlt: UIProviderNone,
			wantMobbin:         false,
			wantMobbinForPlt:   false,
			wantIOSMobbin:      false,
		},
		{
			name:               "enabled with explicit mobbin provider",
			ui:                 UIDesignConfig{Enabled: true, Provider: "mobbin"},
			projectPlatform:    PlatformIOS,
			wantEnabled:        true,
			wantProvider:       UIProviderMobbin,
			wantProviderForPlt: UIProviderMobbin,
			wantMobbin:         true,
			wantMobbinForPlt:   true,
			wantIOSMobbin:      false,
		},
		{
			name:               "enabled with ui_design.platform ios",
			ui:                 UIDesignConfig{Enabled: true, Platform: UIPlatformIOS},
			projectPlatform:    PlatformDefault,
			wantEnabled:        true,
			wantProvider:       UIProviderMobbin,
			wantProviderForPlt: UIProviderMobbin,
			wantMobbin:         true,
			wantMobbinForPlt:   true,
			wantIOSMobbin:      true,
		},
		{
			name:               "disabled with explicit mobbin provider",
			ui:                 UIDesignConfig{Enabled: false, Platform: UIPlatformIOS, Provider: UIProviderMobbin},
			projectPlatform:    PlatformIOS,
			wantEnabled:        false,
			wantProvider:       UIProviderMobbin,
			wantProviderForPlt: UIProviderMobbin,
			wantMobbin:         false,
			wantMobbinForPlt:   false,
			wantIOSMobbin:      false,
		},
		{
			name:               "ui_design.platform web overrides ios projectPlatform",
			ui:                 UIDesignConfig{Enabled: true, Platform: "web"},
			projectPlatform:    PlatformIOS,
			wantEnabled:        true,
			wantProvider:       UIProviderNone,
			wantProviderForPlt: UIProviderNone,
			wantMobbin:         false,
			wantMobbinForPlt:   false,
			wantIOSMobbin:      false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.ui.IsEnabled(); got != tc.wantEnabled {
				t.Errorf("IsEnabled() = %v, want %v", got, tc.wantEnabled)
			}
			if got := tc.ui.EffectiveProvider(); got != tc.wantProvider {
				t.Errorf("EffectiveProvider() = %q, want %q", got, tc.wantProvider)
			}
			if got := tc.ui.EffectiveProviderForPlatform(tc.projectPlatform); got != tc.wantProviderForPlt {
				t.Errorf("EffectiveProviderForPlatform(%q) = %q, want %q", tc.projectPlatform, got, tc.wantProviderForPlt)
			}
			if got := tc.ui.HasMobbinUIDesign(); got != tc.wantMobbin {
				t.Errorf("HasMobbinUIDesign() = %v, want %v", got, tc.wantMobbin)
			}
			if got := tc.ui.HasMobbinUIDesignForPlatform(tc.projectPlatform); got != tc.wantMobbinForPlt {
				t.Errorf("HasMobbinUIDesignForPlatform(%q) = %v, want %v", tc.projectPlatform, got, tc.wantMobbinForPlt)
			}
			if got := tc.ui.HasIOSMobbinUIDesign(); got != tc.wantIOSMobbin {
				t.Errorf("HasIOSMobbinUIDesign() = %v, want %v", got, tc.wantIOSMobbin)
			}
		})
	}
}
