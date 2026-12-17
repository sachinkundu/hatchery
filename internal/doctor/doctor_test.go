package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/packs"
)

type fakeForgeProber struct {
	perms    RepoPermissions
	permsErr error
	hooks    []WebhookInfo
	hooksErr error
}

func (f fakeForgeProber) GetRepoPermissions(context.Context, linear.ProjectConfig) (RepoPermissions, error) {
	return f.perms, f.permsErr
}

func (f fakeForgeProber) ListWebhooks(context.Context, linear.ProjectConfig) ([]WebhookInfo, error) {
	return f.hooks, f.hooksErr
}

type fakeLinearProber struct {
	target    linear.ProjectTarget
	targetErr error
	states    []linear.WorkflowState
	statesErr error
}

func (f fakeLinearProber) ResolveProjectTarget(context.Context, string) (linear.ProjectTarget, error) {
	return f.target, f.targetErr
}

func (f fakeLinearProber) ListTeamStates(context.Context, string) ([]linear.WorkflowState, error) {
	return f.states, f.statesErr
}

type fakeRepoCloner struct {
	dir     string
	err     error
	cleaned *bool
}

func (f fakeRepoCloner) Clone(context.Context, linear.ProjectConfig) (string, func(), error) {
	if f.err != nil {
		return "", nil, f.err
	}
	return f.dir, func() {
		if f.cleaned != nil {
			*f.cleaned = true
		}
	}, nil
}

type fakeSetupRunner struct {
	res SetupResult
	err error
}

func (f fakeSetupRunner) RunSetup(context.Context, string, string) (SetupResult, error) {
	return f.res, f.err
}

type fakeToolProber struct {
	results map[string]ToolProbeResult
	err     error
}

func (f fakeToolProber) ProbeTools(_ context.Context, _ []string) (map[string]ToolProbeResult, error) {
	return f.results, f.err
}

func findCheck(t *testing.T, report Report, name string) CheckResult {
	t.Helper()
	for _, c := range report.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("check %q not found in report: %+v", name, report.Checks)
	return CheckResult{}
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func sampleProjects() map[string]linear.ProjectConfig {
	return map[string]linear.ProjectConfig{
		"polestr": {
			GitProvider:   "forgejo",
			GitRemote:     "https://forgejo.example/sachin/polestr.git",
			Repo:          "sachin/polestr",
			BaseBranch:    "main",
			Platform:      "ios",
			CodeRunner:    "macos",
			CIMode:        "forge",
			BotUsername:   "hatchery-bot",
			TriggerStates: []string{"Ready", "Todo"},
			SetupCommand:  "make generate",
			UIDesign: linear.UIDesignConfig{
				Enabled:          true,
				Platform:         "ios",
				Provider:         "mobbin",
				DesignSystemPath: "docs/design/design-system.md",
				ScreensPath:      "docs/design/ui-design-and-interactions.md",
			},
		},
		"zero-config": {
			GitProvider:   "forgejo",
			GitRemote:     "https://forgejo.example/sachin/zero.git",
			Repo:          "sachin/zero",
			BaseBranch:    "main",
			TriggerStates: []string{"Todo"},
		},
	}
}

func healthyLinearProber() fakeLinearProber {
	return fakeLinearProber{
		target: linear.ProjectTarget{
			ProjectID:   "proj-1",
			ProjectName: "polestr",
			TeamID:      "team-1",
			TeamKey:     "SAC",
		},
		states: []linear.WorkflowState{
			{ID: "1", Name: "Backlog", Type: "backlog"},
			{ID: "2", Name: "Ready", Type: "unstarted"},
			{ID: "3", Name: "Todo", Type: "unstarted"},
			{ID: "4", Name: "In Progress", Type: "started"},
			{ID: "5", Name: "Testing", Type: "started"},
			{ID: "6", Name: "Done", Type: "completed"},
		},
	}
}

func healthyForgeProber() fakeForgeProber {
	return fakeForgeProber{
		perms: RepoPermissions{FullName: "sachin/polestr", DefaultBranch: "main", Pull: true, Push: true},
		hooks: []WebhookInfo{{ID: 42, URL: "http://192.168.160.1:8100/webhooks/forgejo", Active: true}},
	}
}

func allIOSToolsProber() fakeToolProber {
	return fakeToolProber{
		results: map[string]ToolProbeResult{
			"xcodebuild":   {Found: true, Path: "/usr/bin/xcodebuild"},
			"xcrun":        {Found: true, Path: "/usr/bin/xcrun"},
			"sips":         {Found: true, Path: "/usr/bin/sips"},
			"img2webp":     {Found: true, Path: "/opt/homebrew/bin/img2webp"},
			"axe":          {Found: true, Path: "/opt/homebrew/bin/axe"},
			"lockf":        {Found: true, Path: "/usr/bin/lockf"},
			"hatchery-sim": {Found: true, Path: "/Users/sachin/.local/bin/hatchery-sim"},
		},
	}
}

func TestRunAllSeamsPassIOS(t *testing.T) {
	repoDir := t.TempDir()
	writeFile(t, repoDir, "AGENTS.md", "# Polestr\n")
	writeFile(t, repoDir, "openspec/config.yaml", "schema: spec-driven\n")
	writeFile(t, repoDir, "Makefile", "generate:\n\t@true\n")
	writeFile(t, repoDir, "docs/design/design-system.md", "# Design System\n")
	writeFile(t, repoDir, "docs/design/ui-design-and-interactions.md", "# Screens\n")
	writeFile(t, repoDir, ".hatchery/config.yaml", "setup_command: make generate\n")
	writeFile(t, repoDir, ".hatchery/agents/builder.md", "Prefer value types.\n")

	cleaned := false
	report := Run(context.Background(), Options{
		Project:  "POLESTR",
		RunSetup: true,
	}, Deps{
		LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
		ForgeProber:  healthyForgeProber(),
		LinearProber: healthyLinearProber(),
		RepoCloner:   fakeRepoCloner{dir: repoDir, cleaned: &cleaned},
		SetupRunner:  fakeSetupRunner{res: SetupResult{}},
		ToolProber:   allIOSToolsProber(),
	})

	if !report.Passed {
		t.Fatalf("expected report.Passed=true, got false: %+v", report.Checks)
	}
	if !cleaned {
		t.Fatal("expected temporary repo clone cleanup callback to run")
	}
	if report.Project != "polestr" || report.Platform != "ios" {
		t.Fatalf("unexpected header: project=%q platform=%q", report.Project, report.Platform)
	}
	for _, name := range []string{
		"registry_project", "platform_pack", "git_host_auth", "git_host_webhook",
		"linear_project", "linear_states", "repo_checkout", "convention_agents_md",
		"convention_openspec_config", "convention_makefile", "hatchery_delta",
		"repo_design_system_path", "repo_screens_path", "repo_setup_command", "tool_axe",
	} {
		if got := findCheck(t, report, name); got.Status != StatusPass {
			t.Errorf("check %s = %s (%s), want pass", name, got.Status, got.Detail)
		}
	}
}

func TestRunZeroConfigRepoWarnsWithoutFailing(t *testing.T) {
	repoDir := t.TempDir()
	report := Run(context.Background(), Options{
		Project:          "zero-config",
		RepoDir:          repoDir,
		SkipControlPlane: true,
	}, Deps{
		LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
		ToolProber: fakeToolProber{
			results: map[string]ToolProbeResult{
				"git": {Found: true, Path: "/usr/bin/git"},
				"sh":  {Found: true, Path: "/bin/sh"},
			},
		},
	})

	if !report.Passed {
		t.Fatalf("expected zero-config repo to pass, got failures: %+v", report.Checks)
	}
	if report.Platform != "default" {
		t.Fatalf("platform = %q, want default", report.Platform)
	}
	if got := findCheck(t, report, "convention_agents_md"); got.Status != StatusWarn {
		t.Errorf("convention_agents_md status = %s, want warn", got.Status)
	}
	if got := findCheck(t, report, "convention_makefile"); got.Status != StatusWarn {
		t.Errorf("convention_makefile status = %s, want warn", got.Status)
	}
	if got := findCheck(t, report, "hatchery_delta"); got.Status != StatusPass {
		t.Errorf("hatchery_delta status = %s, want pass", got.Status)
	}
}

func TestRunControlPlaneFailures(t *testing.T) {
	t.Run("missing project", func(t *testing.T) {
		report := Run(context.Background(), Options{Project: "unknown"}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
		})
		if report.Passed {
			t.Fatal("expected Passed=false for missing project")
		}
		if got := findCheck(t, report, "registry_project"); got.Status != StatusFail {
			t.Fatalf("registry_project = %s, want fail", got.Status)
		}
	})

	t.Run("missing push permission, missing webhook, missing Testing state", func(t *testing.T) {
		repoDir := t.TempDir()
		report := Run(context.Background(), Options{
			Project:    "zero-config",
			RepoDir:    repoDir,
			SkipWorker: true,
		}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
			ForgeProber: fakeForgeProber{
				perms: RepoPermissions{Pull: true, Push: false, Admin: false},
				hooks: []WebhookInfo{{ID: 1, URL: "https://unrelated.example/hook", Active: true}},
			},
			LinearProber: fakeLinearProber{
				target: linear.ProjectTarget{ProjectID: "p1", ProjectName: "zero-config", TeamID: "t1", TeamKey: "SAC"},
				states: []linear.WorkflowState{
					{ID: "1", Name: "Todo"},
					{ID: "2", Name: "In Progress"},
					{ID: "3", Name: "Done"},
				},
			},
		})
		if report.Passed {
			t.Fatal("expected Passed=false")
		}
		if got := findCheck(t, report, "git_host_auth"); got.Status != StatusFail {
			t.Errorf("git_host_auth = %s, want fail", got.Status)
		}
		if got := findCheck(t, report, "git_host_webhook"); got.Status != StatusFail {
			t.Errorf("git_host_webhook = %s, want fail", got.Status)
		}
		linStates := findCheck(t, report, "linear_states")
		if linStates.Status != StatusFail || !strings.Contains(linStates.Detail, "Testing") {
			t.Errorf("linear_states = %+v, want fail mentioning Testing", linStates)
		}
	})

	t.Run("partial trigger_states warns without failing", func(t *testing.T) {
		repoDir := t.TempDir()
		writeFile(t, repoDir, "docs/design/design-system.md", "# DS\n")
		writeFile(t, repoDir, "docs/design/ui-design-and-interactions.md", "# Screens\n")

		report := Run(context.Background(), Options{
			Project:    "polestr",
			RepoDir:    repoDir,
			SkipWorker: true,
		}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
			ForgeProber:  healthyForgeProber(),
			LinearProber: fakeLinearProber{
				target: linear.ProjectTarget{ProjectID: "p1", ProjectName: "polestr", TeamID: "t1", TeamKey: "SAC"},
				states: []linear.WorkflowState{
					{ID: "1", Name: "Todo"},
					{ID: "2", Name: "In Progress"},
					{ID: "3", Name: "Testing"},
					{ID: "4", Name: "Done"},
				},
			},
		})
		if !report.Passed {
			t.Fatalf("expected Passed=true with partial trigger states warning: %+v", report.Checks)
		}
		linStates := findCheck(t, report, "linear_states")
		if linStates.Status != StatusWarn || !strings.Contains(linStates.Detail, "Ready") {
			t.Errorf("linear_states = %+v, want warn mentioning Ready", linStates)
		}
	})

	t.Run("webhook scope unavailable warns instead of failing", func(t *testing.T) {
		repoDir := t.TempDir()
		report := Run(context.Background(), Options{
			Project:    "zero-config",
			RepoDir:    repoDir,
			SkipWorker: true,
		}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
			ForgeProber: fakeForgeProber{
				perms:    RepoPermissions{Pull: true, Push: true},
				hooksErr: ErrWebhookScopeUnavailable,
			},
			LinearProber: healthyLinearProber(),
		})
		if !report.Passed {
			t.Fatalf("expected Passed=true when webhook scope unavailable warns: %+v", report.Checks)
		}
		if got := findCheck(t, report, "git_host_webhook"); got.Status != StatusWarn {
			t.Errorf("git_host_webhook = %s, want warn", got.Status)
		}
	})
}

func TestRunRepoDeltaAndPathValidation(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(t *testing.T, dir string)
		wantCheck string
		wantSub   string
	}{
		{
			name: "unknown field in config.yaml",
			setup: func(t *testing.T, dir string) {
				writeFile(t, dir, ".hatchery/config.yaml", "not_a_real_field: true\n")
			},
			wantCheck: "hatchery_delta",
			wantSub:   "not_a_real_field",
		},
		{
			name: "non-canonical agent filename",
			setup: func(t *testing.T, dir string) {
				writeFile(t, dir, ".hatchery/agents/custom.md", "hi\n")
			},
			wantCheck: "hatchery_delta",
			wantSub:   "custom.md",
		},
		{
			name: "go template delimiters in agent markdown",
			setup: func(t *testing.T, dir string) {
				writeFile(t, dir, ".hatchery/agents/qa.md", "Do {{ .Secret }}\n")
			},
			wantCheck: "hatchery_delta",
			wantSub:   "template delimiters",
		},
		{
			name: "path traversal in design_system_path",
			setup: func(t *testing.T, dir string) {
				writeFile(t, dir, ".hatchery/config.yaml", "ui_design:\n  design_system_path: ../secret.md\n")
			},
			wantCheck: "hatchery_delta",
			wantSub:   "traversal",
		},
		{
			name: "missing explicitly configured design_system_path",
			setup: func(t *testing.T, dir string) {
				writeFile(t, dir, ".hatchery/config.yaml", "ui_design:\n  design_system_path: docs/missing-ds.md\n")
			},
			wantCheck: "repo_design_system_path",
			wantSub:   "does not exist",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := t.TempDir()
			tc.setup(t, repoDir)
			report := Run(context.Background(), Options{
				Project:          "zero-config",
				RepoDir:          repoDir,
				SkipControlPlane: true,
				SkipWorker:       true,
			}, Deps{
				LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
			})
			if report.Passed {
				t.Fatalf("expected Passed=false for %s", tc.name)
			}
			got := findCheck(t, report, tc.wantCheck)
			if got.Status != StatusFail || !strings.Contains(got.Detail, tc.wantSub) {
				t.Fatalf("check %s = %+v, want fail containing %q", tc.wantCheck, got, tc.wantSub)
			}
		})
	}
}

func TestRunSetupCommandChecks(t *testing.T) {
	repoDir := t.TempDir()
	writeFile(t, repoDir, "docs/design/design-system.md", "# DS\n")
	writeFile(t, repoDir, "docs/design/ui-design-and-interactions.md", "# Screens\n")

	t.Run("skipped without --run-setup emits warn", func(t *testing.T) {
		report := Run(context.Background(), Options{
			Project:          "polestr",
			RepoDir:          repoDir,
			SkipControlPlane: true,
			SkipWorker:       true,
		}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
		})
		if !report.Passed {
			t.Fatalf("expected Passed=true when setup_command skipped with warn: %+v", report.Checks)
		}
		if got := findCheck(t, report, "repo_setup_command"); got.Status != StatusWarn {
			t.Fatalf("repo_setup_command = %+v, want warn", got)
		}
	})

	t.Run("dirty git status after setup fails", func(t *testing.T) {
		report := Run(context.Background(), Options{
			Project:          "polestr",
			RepoDir:          repoDir,
			RunSetup:         true,
			SkipControlPlane: true,
			SkipWorker:       true,
		}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
			SetupRunner:  fakeSetupRunner{res: SetupResult{DirtyEntries: []string{"?? Polestr.xcodeproj/project.pbxproj"}}},
		})
		if report.Passed {
			t.Fatal("expected Passed=false when setup leaves dirty files")
		}
		got := findCheck(t, report, "repo_setup_command")
		if got.Status != StatusFail || !strings.Contains(got.Detail, "Polestr.xcodeproj") {
			t.Fatalf("repo_setup_command = %+v, want fail listing dirty file", got)
		}
	})

	t.Run("setup command failure fails", func(t *testing.T) {
		report := Run(context.Background(), Options{
			Project:          "polestr",
			RepoDir:          repoDir,
			RunSetup:         true,
			SkipControlPlane: true,
			SkipWorker:       true,
		}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
			SetupRunner:  fakeSetupRunner{res: SetupResult{Output: "xcodegen: missing spec"}, err: errors.New("exit status 2")},
		})
		if report.Passed {
			t.Fatal("expected Passed=false on setup error")
		}
		got := findCheck(t, report, "repo_setup_command")
		if got.Status != StatusFail || !strings.Contains(got.Detail, "xcodegen: missing spec") {
			t.Fatalf("repo_setup_command = %+v, want fail with output snippet", got)
		}
	})
}

func TestRunWorkerToolChecks(t *testing.T) {
	repoDir := t.TempDir()
	writeFile(t, repoDir, "docs/design/design-system.md", "# DS\n")
	writeFile(t, repoDir, "docs/design/ui-design-and-interactions.md", "# Screens\n")

	t.Run("missing axe reports brew install remediation", func(t *testing.T) {
		tools := allIOSToolsProber()
		tools.results["axe"] = ToolProbeResult{Found: false}

		report := Run(context.Background(), Options{
			Project:          "polestr",
			RepoDir:          repoDir,
			SkipControlPlane: true,
		}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
			ToolProber:   tools,
		})
		if report.Passed {
			t.Fatal("expected Passed=false when axe is missing")
		}
		got := findCheck(t, report, "tool_axe")
		if got.Status != StatusFail || !strings.Contains(got.Remediation, "brew install cameroncooke/axe/axe") {
			t.Fatalf("tool_axe = %+v, want fail with brew install cameroncooke/axe/axe remediation", got)
		}
	})

	t.Run("cross-OS runner mismatch warns without failing", func(t *testing.T) {
		report := Run(context.Background(), Options{
			Project:          "polestr",
			RepoDir:          repoDir,
			SkipControlPlane: true,
		}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
			HostOS:       "linux",
		})
		if !report.Passed {
			t.Fatalf("expected Passed=true on cross-OS skip warning: %+v", report.Checks)
		}
		got := findCheck(t, report, "worker_tools_probe")
		if got.Status != StatusWarn || !strings.Contains(got.Remediation, "--worker-ssh") {
			t.Fatalf("worker_tools_probe = %+v, want warn with --worker-ssh remediation", got)
		}
	})
}

func TestLocalAndSSHToolProbers(t *testing.T) {
	t.Run("LocalToolProber resolves executables in augmented PATH", func(t *testing.T) {
		home := t.TempDir()
		binDir := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		axePath := filepath.Join(binDir, "axe")
		if err := os.WriteFile(axePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		prober := LocalToolProber{HomeDir: home, BasePath: t.TempDir()}
		res, err := prober.ProbeTools(context.Background(), []string{"axe", "definitely-not-a-tool-xyz"})
		if err != nil {
			t.Fatalf("ProbeTools: %v", err)
		}
		if !res["axe"].Found || res["axe"].Path != axePath {
			t.Fatalf("axe = %+v, want found at %s", res["axe"], axePath)
		}
		if res["definitely-not-a-tool-xyz"].Found {
			t.Fatalf("unexpectedly found nonexistent tool: %+v", res["definitely-not-a-tool-xyz"])
		}
	})

	t.Run("SSHToolProber rejects unsafe host and parses probe output", func(t *testing.T) {
		bad := SSHToolProber{Host: "-oProxyCommand=evil"}
		if _, err := bad.ProbeTools(context.Background(), []string{"axe"}); err == nil {
			t.Fatal("expected error for option-injection ssh host")
		}

		good := SSHToolProber{
			Host: "mac-worker.tailnet",
			RunCmd: func(_ context.Context, host, script string) (string, error) {
				if host != "mac-worker.tailnet" || !strings.Contains(script, "command -v axe") {
					t.Fatalf("unexpected ssh invocation: host=%q script=%q", host, script)
				}
				return "axe=/opt/homebrew/bin/axe\nimg2webp=\n", nil
			},
		}
		res, err := good.ProbeTools(context.Background(), []string{"axe", "img2webp"})
		if err != nil {
			t.Fatalf("ProbeTools: %v", err)
		}
		if !res["axe"].Found || res["axe"].Path != "/opt/homebrew/bin/axe" {
			t.Fatalf("axe = %+v, want found", res["axe"])
		}
		if res["img2webp"].Found {
			t.Fatalf("img2webp = %+v, want missing", res["img2webp"])
		}
	})
}

func TestHTTPForgeProberForgejoAndGitHub(t *testing.T) {
	t.Run("Forgejo", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "token fj-secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			switch r.URL.Path {
			case "/api/v1/repos/sachin/polestr":
				_, _ = w.Write([]byte(`{"full_name":"sachin/polestr","default_branch":"main","permissions":{"admin":false,"push":true,"pull":true}}`))
			case "/api/v1/repos/sachin/polestr/hooks":
				_, _ = w.Write([]byte(`[{"id":7,"active":true,"events":["pull_request"],"config":{"url":"http://192.168.160.1:8100/webhooks/forgejo"}}]`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		prober := &HTTPForgeProber{
			HTTPClient:         srv.Client(),
			ForgejoToken:       "fj-secret",
			ForgejoURLOverride: srv.URL,
		}
		cfg := linear.ProjectConfig{GitProvider: "forgejo", Repo: "sachin/polestr", GitRemote: srv.URL + "/sachin/polestr.git"}
		perms, err := prober.GetRepoPermissions(context.Background(), cfg)
		if err != nil || !perms.Push {
			t.Fatalf("GetRepoPermissions = (%+v, %v), want push=true", perms, err)
		}
		hooks, err := prober.ListWebhooks(context.Background(), cfg)
		if err != nil || len(hooks) != 1 || !hooks[0].Active {
			t.Fatalf("ListWebhooks = (%+v, %v), want 1 active hook", hooks, err)
		}
	})

	t.Run("GitHub", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer gh-secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			switch r.URL.Path {
			case "/repos/sachin/demo":
				_, _ = w.Write([]byte(`{"full_name":"sachin/demo","default_branch":"main","permissions":{"admin":true,"push":true,"pull":true}}`))
			case "/repos/sachin/demo/hooks":
				http.Error(w, "forbidden", http.StatusForbidden)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		prober := &HTTPForgeProber{
			HTTPClient:        srv.Client(),
			GitHubTokenSource: forge.StaticTokenSource("gh-secret"),
			GitHubURLOverride: srv.URL,
		}
		cfg := linear.ProjectConfig{GitProvider: "github", Repo: "sachin/demo"}
		perms, err := prober.GetRepoPermissions(context.Background(), cfg)
		if err != nil || !perms.Push || !perms.Admin {
			t.Fatalf("GetRepoPermissions = (%+v, %v), want push+admin", perms, err)
		}
		if _, err := prober.ListWebhooks(context.Background(), cfg); !errors.Is(err, ErrWebhookScopeUnavailable) {
			t.Fatalf("ListWebhooks err = %v, want ErrWebhookScopeUnavailable", err)
		}
	})
}

func TestFormatTextAndJSON(t *testing.T) {
	report := Report{
		Project:  "polestr",
		Platform: "ios",
		Passed:   false,
		Checks: []CheckResult{
			{Seam: SeamControlPlane, Name: "registry_project", Status: StatusPass, Detail: "found polestr"},
			{Seam: SeamRepo, Name: "convention_makefile", Status: StatusWarn, Detail: "missing Makefile", Remediation: "Add Makefile"},
			{Seam: SeamWorker, Name: "tool_axe", Status: StatusFail, Detail: "missing axe", Remediation: "brew install cameroncooke/axe/axe"},
		},
	}

	var textBuf bytes.Buffer
	if err := FormatText(&textBuf, report, false); err != nil {
		t.Fatalf("FormatText plain: %v", err)
	}
	plain := textBuf.String()
	for _, want := range []string{"[PASS]", "[WARN]", "[FAIL]", "brew install cameroncooke/axe/axe", "Result: FAILED (1 passed, 1 warnings, 1 failed)"} {
		if !strings.Contains(plain, want) {
			t.Errorf("plain output missing %q:\n%s", want, plain)
		}
	}

	var colorBuf bytes.Buffer
	if err := FormatText(&colorBuf, report, true); err != nil {
		t.Fatalf("FormatText color: %v", err)
	}
	if !strings.Contains(colorBuf.String(), ansiRed) || !strings.Contains(colorBuf.String(), ansiGreen) {
		t.Errorf("expected ANSI color codes in colored output:\n%s", colorBuf.String())
	}

	var jsonBuf bytes.Buffer
	if err := FormatJSON(&jsonBuf, report); err != nil {
		t.Fatalf("FormatJSON: %v", err)
	}
	var decoded Report
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal JSON output: %v", err)
	}
	if decoded.Project != "polestr" || decoded.Platform != "ios" || decoded.Passed || len(decoded.Checks) != 3 {
		t.Fatalf("unexpected decoded JSON report: %+v", decoded)
	}
}

func TestRunUnknownPlatformPackFails(t *testing.T) {
	projects := map[string]linear.ProjectConfig{
		"weird": {
			GitProvider: "forgejo",
			GitRemote:   "https://forgejo.example/sachin/weird.git",
			Repo:        "sachin/weird",
			BaseBranch:  "main",
			Platform:    "android",
		},
	}
	report := Run(context.Background(), Options{
		Project:          "weird",
		SkipControlPlane: true,
		SkipWorker:       true,
	}, Deps{
		LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return projects, nil },
		LoadPacks:    packs.NewLoader,
	})
	if report.Passed {
		t.Fatal("expected Passed=false for unknown platform pack")
	}
	if got := findCheck(t, report, "platform_pack"); got.Status != StatusFail {
		t.Fatalf("platform_pack = %+v, want fail", got)
	}
}

func TestRunEdgeCases(t *testing.T) {
	t.Run("empty project name fails", func(t *testing.T) {
		report := Run(context.Background(), Options{Project: "   "}, Deps{})
		if report.Passed {
			t.Fatal("expected Passed=false for empty project name")
		}
		if got := findCheck(t, report, "registry_project"); got.Status != StatusFail {
			t.Fatalf("registry_project = %+v, want fail", got)
		}
	})

	t.Run("inactive webhook fails", func(t *testing.T) {
		repoDir := t.TempDir()
		report := Run(context.Background(), Options{
			Project:    "zero-config",
			RepoDir:    repoDir,
			SkipWorker: true,
		}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
			ForgeProber: fakeForgeProber{
				perms: RepoPermissions{Pull: true, Push: true},
				hooks: []WebhookInfo{{ID: 9, URL: "http://192.168.160.1:8100/webhooks/forgejo", Active: false}},
			},
			LinearProber: healthyLinearProber(),
		})
		if report.Passed {
			t.Fatal("expected Passed=false for inactive webhook")
		}
		got := findCheck(t, report, "git_host_webhook")
		if got.Status != StatusFail || !strings.Contains(got.Detail, "inactive") {
			t.Fatalf("git_host_webhook = %+v, want fail mentioning inactive", got)
		}
	})

	t.Run("symlink design_system_path is rejected", func(t *testing.T) {
		repoDir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside.md")
		if err := os.WriteFile(outside, []byte("# Outside\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeFile(t, repoDir, "docs/design/ui-design-and-interactions.md", "# Screens\n")
		if err := os.Symlink(outside, filepath.Join(repoDir, "docs", "design", "design-system.md")); err != nil {
			t.Fatal(err)
		}
		report := Run(context.Background(), Options{
			Project:          "polestr",
			RepoDir:          repoDir,
			SkipControlPlane: true,
			SkipWorker:       true,
		}, Deps{
			LoadProjects: func(string) (map[string]linear.ProjectConfig, error) { return sampleProjects(), nil },
		})
		if report.Passed {
			t.Fatal("expected Passed=false when design_system_path is a symlink")
		}
		if got := findCheck(t, report, "repo_design_system_path"); got.Status != StatusFail {
			t.Fatalf("repo_design_system_path = %+v, want fail", got)
		}
	})

	t.Run("ShellSetupRunner detects clean vs dirty working tree", func(t *testing.T) {
		repoDir := t.TempDir()
		runGit(t, repoDir, "init", "-b", "main")
		runGit(t, repoDir, "config", "user.email", "test@example.com")
		runGit(t, repoDir, "config", "user.name", "Test")
		writeFile(t, repoDir, "README.md", "hello\n")
		runGit(t, repoDir, "add", "README.md")
		runGit(t, repoDir, "commit", "-m", "init")

		runner := ShellSetupRunner{}
		cleanRes, err := runner.RunSetup(context.Background(), repoDir, "true")
		if err != nil || len(cleanRes.DirtyEntries) != 0 {
			t.Fatalf("clean RunSetup = (%+v, %v), want clean", cleanRes, err)
		}

		dirtyRes, err := runner.RunSetup(context.Background(), repoDir, "touch generated.tmp")
		if err != nil || len(dirtyRes.DirtyEntries) == 0 {
			t.Fatalf("dirty RunSetup = (%+v, %v), want dirty entry", dirtyRes, err)
		}
	})

	t.Run("ShellSetupRunner scrubs secret env vars and isolates HOME/TMPDIR", func(t *testing.T) {
		repoDir := t.TempDir()
		runGit(t, repoDir, "init", "-b", "main")
		runGit(t, repoDir, "config", "user.email", "test@example.com")
		runGit(t, repoDir, "config", "user.name", "Test")
		writeFile(t, repoDir, "README.md", "hello\n")
		runGit(t, repoDir, "add", "README.md")
		runGit(t, repoDir, "commit", "-m", "init")

		t.Setenv("FORGEJO_TOKEN", "secret-forgejo-tok")
		t.Setenv("GITHUB_TOKEN", "secret-github-tok")
		t.Setenv("GITHUB_APP_PRIVATE_KEY", "secret-pem-key")
		t.Setenv("LINEAR_CLIENT_SECRET", "secret-linear-val")
		t.Setenv("HATCHET_CLIENT_TOKEN", "secret-hatchet-jwt")
		parentHome := os.Getenv("HOME")

		runner := ShellSetupRunner{DeveloperDir: "/Applications/Xcode.app/Contents/Developer"}
		res, err := runner.RunSetup(context.Background(), repoDir, "env")
		if err != nil {
			t.Fatalf("RunSetup(env): %v", err)
		}
		for _, forbidden := range []string{
			"FORGEJO_TOKEN", "secret-forgejo-tok",
			"GITHUB_TOKEN", "secret-github-tok",
			"GITHUB_APP_PRIVATE_KEY", "secret-pem-key",
			"LINEAR_CLIENT_SECRET", "secret-linear-val",
			"HATCHET_CLIENT_TOKEN", "secret-hatchet-jwt",
		} {
			if strings.Contains(res.Output, forbidden) {
				t.Fatalf("child env leaked %q:\n%s", forbidden, res.Output)
			}
		}
		if !strings.Contains(res.Output, "DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer") {
			t.Fatalf("expected explicit DEVELOPER_DIR in child env:\n%s", res.Output)
		}
		if parentHome != "" && strings.Contains(res.Output, "HOME="+parentHome+"\n") {
			t.Fatalf("expected isolated temp HOME, got parent HOME %q:\n%s", parentHome, res.Output)
		}
		if !strings.Contains(res.Output, "TMPDIR=") || !strings.Contains(res.Output, "PATH=") {
			t.Fatalf("expected TMPDIR and PATH in child env:\n%s", res.Output)
		}
	})

	t.Run("GitRepoCloner shallow-clones local git repository and cleans up", func(t *testing.T) {
		originDir := t.TempDir()
		runGit(t, originDir, "init", "-b", "main")
		runGit(t, originDir, "config", "user.email", "test@example.com")
		runGit(t, originDir, "config", "user.name", "Test")
		writeFile(t, originDir, "AGENTS.md", "# Demo\n")
		runGit(t, originDir, "add", "AGENTS.md")
		runGit(t, originDir, "commit", "-m", "init")

		cloner := GitRepoCloner{}
		dir, cleanup, err := cloner.Clone(context.Background(), linear.ProjectConfig{
			GitRemote:  "file://" + originDir,
			BaseBranch: "main",
		})
		if err != nil {
			t.Fatalf("Clone: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "AGENTS.md")); err != nil {
			cleanup()
			t.Fatalf("expected AGENTS.md in clone: %v", err)
		}
		cleanup()
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected temp clone dir to be removed, stat err=%v", err)
		}
	})
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
}
