package linear

import (
	"os"
	"path/filepath"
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
