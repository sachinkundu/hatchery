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
