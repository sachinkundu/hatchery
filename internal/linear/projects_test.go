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

	iosRaw := `{"projects":{"ios-app":{"repo":"a/ios","git_remote":"https://x/a/ios.git","code_runner":"macos","ci_mode":"local","setup_command":"xcodegen","verify_command":"swift test"}}}`
	projects, err := ParseProjectRegistry([]byte(iosRaw))
	if err != nil {
		t.Fatalf("ParseProjectRegistry ios-app error = %v", err)
	}
	got := projects["ios-app"]
	if got.CodeRunner != "macos" || got.CIMode != "local" || got.SetupCommand != "xcodegen" || got.VerifyCommand != "swift test" {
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
	if !polestrUI.HasIOSMobbinUIDesign() || polestrUI.DesignSystemPath != "docs/design-system.md" || polestrUI.ScreensPath != "docs/screens.md" || polestrUI.EffectiveViewport() != DefaultMockupViewport {
		t.Fatalf("unexpected polestr ui_design: %+v", polestrUI)
	}
	if !slices.Equal(polestrUI.MobbinCollections, []string{"Polestr UI & Motion References"}) {
		t.Fatalf("polestr MobbinCollections = %#v, want [Polestr UI & Motion References]", polestrUI.MobbinCollections)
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
