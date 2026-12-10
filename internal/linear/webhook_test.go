package linear

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func signBody(body, secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"action":"update","type":"Issue"}`)
	secret := []byte("whsec_test")
	sig := signBody(body, secret)

	if !VerifySignature(body, sig, secret) {
		t.Fatal("expected valid signature to pass")
	}
	if VerifySignature(body, sig, []byte("wrong")) {
		t.Fatal("expected wrong secret to fail")
	}
	if VerifySignature(body, "not-hex!", secret) {
		t.Fatal("expected malformed hex signature to fail")
	}
	if VerifySignature(body, "", secret) {
		t.Fatal("expected empty signature to fail")
	}
	if VerifySignature(body, sig, nil) {
		t.Fatal("expected empty secret to fail")
	}
}

func TestVerifyTimestamp(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	if err := VerifyTimestamp(0, now, DefaultWebhookReplayWindow); err != nil {
		t.Fatalf("zero timestamp should be ignored, got %v", err)
	}
	if err := VerifyTimestamp(now.Add(-2*time.Minute).UnixMilli(), now, DefaultWebhookReplayWindow); err != nil {
		t.Fatalf("recent timestamp failed: %v", err)
	}
	if err := VerifyTimestamp(now.Add(-10*time.Minute).UnixMilli(), now, DefaultWebhookReplayWindow); err == nil {
		t.Fatal("expected stale timestamp to fail")
	}
	if err := VerifyTimestamp(now.Add(10*time.Minute).UnixMilli(), now, DefaultWebhookReplayWindow); err == nil {
		t.Fatal("expected far-future timestamp to fail")
	}
}

func TestClassifyIssueEvent(t *testing.T) {
	cfg := RouterConfig{
		AppActorID:    "app-1",
		TriggerStates: []string{"Ready", "Todo"},
		ProjectNames:  []string{"hatchery"},
		TeamKeys:      []string{"SAC"},
		DefaultRepo:   "sachin/hatchery",
	}

	issue := WebhookIssueData{
		ID:         "uuid-1",
		Identifier: "SAC-299",
		Title:      "Wire dev-flow",
		State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
		Team:       &Team{ID: "t1", Key: "SAC"},
		Project:    &Project{ID: "p1", Name: "hatchery"},
	}

	// Self-authored event is ignored.
	selfEv := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "app-1", Type: "application"},
		UpdatedFrom: map[string]any{"stateId": "st-backlog"},
	}
	if res := ClassifyIssueEvent(selfEv, issue, cfg); res.Kind != ActionIgnore {
		t.Fatalf("self event kind = %s, want ignore", res.Kind)
	}

	// Update without stateId change is ignored.
	noStateEv := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "human-1", Type: "user"},
		UpdatedFrom: map[string]any{"title": "Old title"},
	}
	if res := ClassifyIssueEvent(noStateEv, issue, cfg); res.Kind != ActionIgnore {
		t.Fatalf("non-state update kind = %s, want ignore", res.Kind)
	}

	// Human moving issue to Todo triggers dev-flow.
	triggerEv := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "human-1", Type: "user"},
		UpdatedFrom: map[string]any{"stateId": "st-backlog"},
	}
	res := ClassifyIssueEvent(triggerEv, issue, cfg)
	if res.Kind != ActionTriggerFlow || res.Trigger == nil {
		t.Fatalf("got %+v, want ActionTriggerFlow", res)
	}
	if res.Trigger.IssueID != "SAC-299" || res.Trigger.Repo != "sachin/hatchery" || !res.Trigger.WaitForHuman {
		t.Fatalf("unexpected trigger payload: %+v", res.Trigger)
	}

	// Out-of-scope project is ignored.
	otherIssue := issue
	otherIssue.Project = &Project{ID: "p2", Name: "other"}
	if res := ClassifyIssueEvent(triggerEv, otherIssue, cfg); res.Kind != ActionIgnore {
		t.Fatalf("out-of-scope project kind = %s, want ignore", res.Kind)
	}

	// Empty ProjectNames fails closed (ignores all events).
	emptyScopeCfg := cfg
	emptyScopeCfg.ProjectNames = nil
	if res := ClassifyIssueEvent(triggerEv, issue, emptyScopeCfg); res.Kind != ActionIgnore {
		t.Fatalf("empty ProjectNames kind = %s, want ignore", res.Kind)
	}
}

func TestClassifyCommentEventAndParseHumanCommand(t *testing.T) {
	cfg := RouterConfig{
		AppActorID:   "app-1",
		ProjectNames: []string{"hatchery"},
		TeamKeys:     []string{"SAC"},
	}
	issue := Issue{
		ID:         "uuid-1",
		Identifier: "SAC-299",
		Title:      "Wire dev-flow",
		State:      WorkflowState{ID: "st-plan", Name: "Plan Review"},
		Team:       Team{ID: "t1", Key: "SAC"},
		Project:    &Project{ID: "p1", Name: "hatchery"},
	}

	ev := WebhookEvent{
		Action: "create",
		Type:   "Comment",
		Actor:  &WebhookActor{ID: "human-1", Type: "user"},
	}

	// Self-authored comment ignored.
	selfComment := WebhookCommentData{ID: "c1", Body: "/approve", IssueID: "uuid-1", UserID: "app-1"}
	if res := ClassifyCommentEvent(ev, selfComment, issue, cfg); res.Kind != ActionIgnore {
		t.Fatalf("self comment kind = %s, want ignore", res.Kind)
	}

	// Human /approve in Plan Review -> plan gate approve.
	approveComment := WebhookCommentData{ID: "c2", Body: "/approve looks great", IssueID: "uuid-1", UserID: "human-1"}
	res := ClassifyCommentEvent(ev, approveComment, issue, cfg)
	if res.Kind != ActionHumanResponse || res.HumanResponse == nil {
		t.Fatalf("got %+v, want ActionHumanResponse", res)
	}
	if res.HumanResponse.Gate != "plan" || res.HumanResponse.Action != "approve" || res.HumanResponse.Feedback != "looks great" {
		t.Fatalf("unexpected human response: %+v", res.HumanResponse)
	}

	// Explicit gate and multiline feedback.
	cmd, ok := ParseHumanCommand("/revise pr Split the handler\nand add unit tests", "In Progress")
	if !ok || cmd.Gate != "pr" || cmd.Action != "revise" || cmd.Feedback != "Split the handler\nand add unit tests" {
		t.Fatalf("unexpected cmd: %+v (ok=%v)", cmd, ok)
	}

	// Auth escalation inference in Needs Human.
	cmd, ok = ParseHumanCommand("/resume refreshed oauth token", "Needs Human")
	if !ok || cmd.Gate != "auth" || cmd.Action != "resume" {
		t.Fatalf("unexpected auth cmd: %+v (ok=%v)", cmd, ok)
	}

	// Non-command comment ignored.
	if _, ok := ParseHumanCommand("Just a normal discussion note", "Plan Review"); ok {
		t.Fatal("expected normal comment to be ignored")
	}

	// Abort + CI gate + ParseWebhook validation.
	cmd, ok = ParseHumanCommand("/abort ci stopping this run", "In Progress")
	if !ok || cmd.Gate != "ci-escalation" || cmd.Action != "abort" || cmd.Feedback != "stopping this run" {
		t.Fatalf("unexpected abort cmd: %+v (ok=%v)", cmd, ok)
	}
	cmd, ok = ParseHumanCommand("/resume", "Needs Human")
	if !ok || cmd.Gate != "ci-escalation" || cmd.Action != "resume" {
		t.Fatalf("unexpected resume cmd: %+v (ok=%v)", cmd, ok)
	}
	if _, err := ParseWebhook([]byte(`{}`)); err == nil {
		t.Fatal("expected error for missing type/action")
	}
}

func TestClassifyIssueEventWithContext_PlanReviewBoardDrags(t *testing.T) {
	cfg := RouterConfig{
		AppActorID:   "app-1",
		ProjectNames: []string{"hatchery-test"},
	}
	baseEvent := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "human-1", Name: "Sachin", Type: "user"},
		UpdatedFrom: map[string]any{"stateId": "st-plan-review"},
	}
	makeIssue := func(stateName string) WebhookIssueData {
		return WebhookIssueData{
			ID:         "iss-1",
			Identifier: "SAC-303",
			Title:      "Add Multiply",
			State:      &WorkflowState{ID: "st-new", Name: stateName},
			Project:    &Project{ID: "p-1", Name: "hatchery-test"},
		}
	}

	// Plan Review -> Planning = revise with human feedback.
	rev := ClassifyIssueEventWithContext(baseEvent, makeIssue("Planning"), cfg, "Plan Review", "Add overflow note")
	if rev.Kind != ActionHumanResponse || rev.HumanResponse == nil || rev.HumanResponse.Gate != "plan" || rev.HumanResponse.Action != "revise" || rev.HumanResponse.Feedback != "Add overflow note" {
		t.Fatalf("revise transition = %+v", rev)
	}

	// Plan Review -> In Progress = approve.
	app := ClassifyIssueEventWithContext(baseEvent, makeIssue("In Progress"), cfg, "Plan Review", "")
	if app.Kind != ActionHumanResponse || app.HumanResponse == nil || app.HumanResponse.Gate != "plan" || app.HumanResponse.Action != "approve" {
		t.Fatalf("approve transition = %+v", app)
	}

	// Plan Review -> Canceled = abort.
	ab := ClassifyIssueEventWithContext(baseEvent, makeIssue("Canceled"), cfg, "Plan Review", "")
	if ab.Kind != ActionHumanResponse || ab.HumanResponse == nil || ab.HumanResponse.Gate != "plan" || ab.HumanResponse.Action != "abort" {
		t.Fatalf("abort transition = %+v", ab)
	}
}

func TestCollectFeedbackSinceLastBotComment(t *testing.T) {
	comments := []Comment{
		{ID: "c1", Body: "Early human note", CreatedAt: "2026-12-06T12:00:00Z", User: &Actor{ID: "u1"}},
		{ID: "c2", Body: "Plan v1", CreatedAt: "2026-12-06T12:01:00Z", BotActor: &Actor{ID: "app-1"}},
		{ID: "c4", Body: "Second feedback point", CreatedAt: "2026-12-06T12:04:00Z", User: &Actor{ID: "u1"}},
		{ID: "c3", Body: "First feedback point", CreatedAt: "2026-12-06T12:03:00Z", User: &Actor{ID: "u1"}},
	}
	got := CollectFeedbackSinceLastBotComment(comments, "app-1")
	want := "First feedback point\n\nSecond feedback point"
	if got != want {
		t.Fatalf("feedback = %q, want %q", got, want)
	}
}

func TestClassifyIssueEvent_BugLabelRoutingAndReproGate(t *testing.T) {
	cfg := RouterConfig{
		AppActorID:    "app-1",
		TriggerStates: []string{"Ready", "Todo"},
		ProjectNames:  []string{"hatchery-test"},
		DefaultRepo:   "sachin/hatchery-test",
	}
	humanMoveToTodo := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "human-1", Type: "user"},
		UpdatedFrom: map[string]any{"stateId": "st-backlog"},
	}

	bugIssue := WebhookIssueData{
		ID:         "uuid-bug-1",
		Identifier: "SAC-600",
		Title:      "Fix nil pointer on empty repo",
		State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
		Project:    &Project{ID: "p-1", Name: "hatchery-test"},
		Labels:     []IssueLabel{{ID: "l-1", Name: " Bug "}},
	}
	if !bugIssue.HasLabel("bug") || bugIssue.HasLabel("") || bugIssue.HasLabel("feature") {
		t.Fatalf("unexpected WebhookIssueData.HasLabel on %+v", bugIssue.Labels)
	}

	// Bug-labeled issue entering Todo triggers bug-flow with WaitForHuman=true and AutoMerge=true.
	res := ClassifyIssueEvent(humanMoveToTodo, bugIssue, cfg)
	if res.Kind != ActionTriggerBugFlow || res.Trigger == nil {
		t.Fatalf("got %+v, want ActionTriggerBugFlow", res)
	}
	if !res.Trigger.WaitForHuman {
		t.Fatal("CRITICAL: WaitForHuman must remain true on bug-flow triggers")
	}
	if res.Trigger.AutoMerge == nil || !*res.Trigger.AutoMerge {
		t.Fatalf("AutoMerge = %v, want *true", res.Trigger.AutoMerge)
	}

	// Self-authored application event on a Bug issue is ignored.
	selfEv := humanMoveToTodo
	selfEv.Actor = &WebhookActor{ID: "other-app", Type: "application"}
	if res := ClassifyIssueEvent(selfEv, bugIssue, cfg); res.Kind != ActionIgnore {
		t.Fatalf("self-authored bug event kind = %s, want ignore", res.Kind)
	}

	// Non-bug issue entering Todo triggers dev-flow with AutoMerge == nil.
	featureIssue := bugIssue
	featureIssue.Labels = []IssueLabel{{ID: "l-2", Name: "Enhancement"}}
	devRes := ClassifyIssueEvent(humanMoveToTodo, featureIssue, cfg)
	if devRes.Kind != ActionTriggerFlow || devRes.Trigger == nil || !devRes.Trigger.WaitForHuman || devRes.Trigger.AutoMerge != nil {
		t.Fatalf("non-bug trigger = %+v, want ActionTriggerFlow with WaitForHuman=true and AutoMerge=nil", devRes)
	}

	// Explicit /resume repro and /abort repro commands.
	cmd, ok := ParseHumanCommand("/resume repro Run with HATCHERY_DEBUG=1 and empty payload", "Needs Human")
	if !ok || cmd.Gate != "repro" || cmd.Action != "resume" || cmd.Feedback != "Run with HATCHERY_DEBUG=1 and empty payload" {
		t.Fatalf("unexpected /resume repro cmd: %+v (ok=%v)", cmd, ok)
	}
	cmd, ok = ParseHumanCommand("/abort repro", "Needs Human")
	if !ok || cmd.Gate != "repro" || cmd.Action != "abort" || cmd.Feedback != "" {
		t.Fatalf("unexpected /abort repro cmd: %+v (ok=%v)", cmd, ok)
	}
	cmd, ok = ParseHumanCommand("/abort reproduce transient local state", "In Progress")
	if !ok || cmd.Gate != "repro" || cmd.Action != "abort" || cmd.Feedback != "transient local state" {
		t.Fatalf("unexpected /abort reproduce cmd: %+v (ok=%v)", cmd, ok)
	}

	// Implicit repro gate inference in Needs Human when feedback mentions repro/reproduce.
	cmd, ok = ParseHumanCommand("/resume Steps to reproduce: post empty JSON to /webhooks/linear", "Needs Human")
	if !ok || cmd.Gate != "repro" || cmd.Action != "resume" {
		t.Fatalf("expected inferred repro gate, got %+v (ok=%v)", cmd, ok)
	}
}

func TestClassifyEvents_EnvPropagation(t *testing.T) {
	cfg := RouterConfig{
		AppActorID:    "app-1",
		TriggerStates: []string{"Ready", "Todo"},
		Projects: map[string]ProjectConfig{
			"polestr": {
				Repo: "sachin/polestr",
				Env:  EnvProd,
			},
			"hatchery-default": {
				Repo: "sachin/hatchery",
			},
			"hatchery-test": {
				Repo: "sachin/hatchery-test",
				Env:  EnvStaging,
			},
		},
	}

	updateEv := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "human-1", Type: "user"},
		UpdatedFrom: map[string]any{"stateId": "st-backlog"},
	}
	commentEv := WebhookEvent{
		Action: "create",
		Type:   "Comment",
		Actor:  &WebhookActor{ID: "human-1", Type: "user"},
	}

	cases := []struct {
		project string
		wantEnv string
	}{
		{project: "polestr", wantEnv: EnvProd},
		{project: "hatchery-default", wantEnv: EnvProd},
		{project: "hatchery-test", wantEnv: EnvStaging},
	}

	for _, tc := range cases {
		// 1. ActionTriggerFlow (dev-flow)
		devIssue := WebhookIssueData{
			ID:         "uuid-dev",
			Identifier: "SAC-701",
			Title:      "Feature work",
			State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
			Project:    &Project{ID: "p-1", Name: tc.project},
		}
		devRes := ClassifyIssueEvent(updateEv, devIssue, cfg)
		if devRes.Kind != ActionTriggerFlow || devRes.Env != tc.wantEnv {
			t.Fatalf("project=%s dev-flow = (%s, env=%q), want (%s, %q)", tc.project, devRes.Kind, devRes.Env, ActionTriggerFlow, tc.wantEnv)
		}

		// 2. ActionTriggerBugFlow (bug-flow)
		bugIssue := devIssue
		bugIssue.Identifier = "SAC-702"
		bugIssue.Labels = []IssueLabel{{ID: "l-bug", Name: "Bug"}}
		bugRes := ClassifyIssueEvent(updateEv, bugIssue, cfg)
		if bugRes.Kind != ActionTriggerBugFlow || bugRes.Env != tc.wantEnv {
			t.Fatalf("project=%s bug-flow = (%s, env=%q), want (%s, %q)", tc.project, bugRes.Kind, bugRes.Env, ActionTriggerBugFlow, tc.wantEnv)
		}

		// 3. ActionHumanResponse via Plan Review board drag
		planIssue := devIssue
		planIssue.Identifier = "SAC-703"
		planIssue.State = &WorkflowState{ID: "st-in-progress", Name: "In Progress"}
		dragRes := ClassifyIssueEventWithContext(updateEv, planIssue, cfg, "Plan Review", "")
		if dragRes.Kind != ActionHumanResponse || dragRes.Env != tc.wantEnv {
			t.Fatalf("project=%s plan drag = (%s, env=%q), want (%s, %q)", tc.project, dragRes.Kind, dragRes.Env, ActionHumanResponse, tc.wantEnv)
		}

		// 4. ActionHumanResponse via comment command
		fullIssue := Issue{
			ID:         "uuid-comment",
			Identifier: "SAC-704",
			State:      WorkflowState{ID: "st-nh", Name: "Needs Human"},
			Project:    &Project{ID: "p-1", Name: tc.project},
		}
		comment := WebhookCommentData{ID: "c-1", Body: "/resume auth", IssueID: fullIssue.ID, UserID: "human-1"}
		commentRes := ClassifyCommentEvent(commentEv, comment, fullIssue, cfg)
		if commentRes.Kind != ActionHumanResponse || commentRes.Env != tc.wantEnv {
			t.Fatalf("project=%s comment = (%s, env=%q), want (%s, %q)", tc.project, commentRes.Kind, commentRes.Env, ActionHumanResponse, tc.wantEnv)
		}
	}

	// Legacy ProjectNames-only config defaults Env to EnvProd.
	legacyCfg := RouterConfig{
		AppActorID:    "app-1",
		TriggerStates: []string{"Todo"},
		ProjectNames:  []string{"legacy-proj"},
		DefaultRepo:   "sachin/legacy",
	}
	legacyIssue := WebhookIssueData{
		ID:         "uuid-legacy",
		Identifier: "SAC-705",
		Title:      "Legacy trigger",
		State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
		Project:    &Project{ID: "p-legacy", Name: "legacy-proj"},
	}
	legacyRes := ClassifyIssueEvent(updateEv, legacyIssue, legacyCfg)
	if legacyRes.Kind != ActionTriggerFlow || legacyRes.Env != EnvProd {
		t.Fatalf("legacy trigger = (%s, env=%q), want (%s, %q)", legacyRes.Kind, legacyRes.Env, ActionTriggerFlow, EnvProd)
	}
	legacyCommentRes := ClassifyCommentEvent(commentEv, WebhookCommentData{
		ID:      "c-legacy",
		Body:    "/approve plan",
		IssueID: "uuid-legacy",
		UserID:  "human-1",
	}, Issue{
		ID:         "uuid-legacy",
		Identifier: "SAC-705",
		State:      WorkflowState{ID: "st-plan", Name: "Plan Review"},
		Project:    &Project{ID: "p-legacy", Name: "legacy-proj"},
	}, legacyCfg)
	if legacyCommentRes.Kind != ActionHumanResponse || legacyCommentRes.Env != EnvProd {
		t.Fatalf("legacy comment = (%s, env=%q), want (%s, %q)", legacyCommentRes.Kind, legacyCommentRes.Env, ActionHumanResponse, EnvProd)
	}
}

func TestClassifyIssueEvent_DockerfilePropagation(t *testing.T) {
	cfg := RouterConfig{
		AppActorID:    "app-1",
		TriggerStates: []string{"Todo"},
		Projects: map[string]ProjectConfig{
			"hatchery": {
				Repo:       "sachin/hatchery",
				Dockerfile: "deploy/ci.Dockerfile",
			},
			"hatchery-test": {
				Repo: "sachin/hatchery-test",
			},
		},
	}
	ev := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "human-1", Type: "user"},
		UpdatedFrom: map[string]any{"stateId": "st-backlog"},
	}

	devIssue := WebhookIssueData{
		ID:         "uuid-df-1",
		Identifier: "SAC-395",
		Title:      "Wire project dockerfile",
		State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
		Project:    &Project{ID: "p-hatchery", Name: "hatchery"},
	}
	devRes := ClassifyIssueEvent(ev, devIssue, cfg)
	if devRes.Kind != ActionTriggerFlow || devRes.Trigger == nil {
		t.Fatalf("got %+v, want ActionTriggerFlow", devRes)
	}
	if devRes.Trigger.Dockerfile != "deploy/ci.Dockerfile" {
		t.Fatalf("dev Trigger.Dockerfile = %q, want deploy/ci.Dockerfile", devRes.Trigger.Dockerfile)
	}

	bugIssue := devIssue
	bugIssue.Labels = []IssueLabel{{ID: "l-bug", Name: "Bug"}}
	bugRes := ClassifyIssueEvent(ev, bugIssue, cfg)
	if bugRes.Kind != ActionTriggerBugFlow || bugRes.Trigger == nil {
		t.Fatalf("got %+v, want ActionTriggerBugFlow", bugRes)
	}
	if bugRes.Trigger.Dockerfile != "deploy/ci.Dockerfile" {
		t.Fatalf("bug Trigger.Dockerfile = %q, want deploy/ci.Dockerfile", bugRes.Trigger.Dockerfile)
	}

	defaultIssue := devIssue
	defaultIssue.Project = &Project{ID: "p-test", Name: "hatchery-test"}
	defaultRes := ClassifyIssueEvent(ev, defaultIssue, cfg)
	if defaultRes.Kind != ActionTriggerFlow || defaultRes.Trigger == nil {
		t.Fatalf("got %+v, want ActionTriggerFlow", defaultRes)
	}
	if defaultRes.Trigger.Dockerfile != "" {
		t.Fatalf("default Trigger.Dockerfile = %q, want empty", defaultRes.Trigger.Dockerfile)
	}
}

func TestClassifyIssueEvent_PropagatesStagingCD(t *testing.T) {
	cfg := RouterConfig{
		AppActorID:    "app-1",
		TriggerStates: []string{"Todo"},
		Projects: map[string]ProjectConfig{
			"hatchery": {
				Repo:      "sachin/hatchery",
				StagingCD: true,
			},
			"hatchery-test": {
				Repo: "sachin/hatchery-test",
			},
		},
	}
	ev := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "human-1", Type: "user"},
		UpdatedFrom: map[string]any{"stateId": "st-backlog"},
	}

	devIssue := WebhookIssueData{
		ID:         "uuid-cd-1",
		Identifier: "SAC-447",
		Title:      "Enable staging CD",
		State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
		Project:    &Project{ID: "p-hatchery", Name: "hatchery"},
	}
	devRes := ClassifyIssueEvent(ev, devIssue, cfg)
	if devRes.Kind != ActionTriggerFlow || devRes.Trigger == nil || !devRes.Trigger.StagingCD {
		t.Fatalf("dev trigger = %+v, want StagingCD=true", devRes.Trigger)
	}

	bugIssue := devIssue
	bugIssue.Labels = []IssueLabel{{ID: "l-bug", Name: "Bug"}}
	bugRes := ClassifyIssueEvent(ev, bugIssue, cfg)
	if bugRes.Kind != ActionTriggerBugFlow || bugRes.Trigger == nil || !bugRes.Trigger.StagingCD {
		t.Fatalf("bug trigger = %+v, want StagingCD=true", bugRes.Trigger)
	}

	otherIssue := devIssue
	otherIssue.Project = &Project{ID: "p-test", Name: "hatchery-test"}
	otherRes := ClassifyIssueEvent(ev, otherIssue, cfg)
	if otherRes.Kind != ActionTriggerFlow || otherRes.Trigger == nil || otherRes.Trigger.StagingCD {
		t.Fatalf("other trigger = %+v, want StagingCD=false", otherRes.Trigger)
	}
}

func TestClassifyIssueEvent_UIDesignPropagation(t *testing.T) {
	polestrUI := UIDesignConfig{
		Enabled:           true,
		Platform:          UIPlatformIOS,
		Provider:          UIProviderMobbin,
		DesignSystemPath:  "docs/design-system.md",
		ScreensPath:       "docs/screens.md",
		MobbinCollections: []string{"Polestr UI & Motion References"},
		MockupViewport:    DefaultMockupViewport,
	}
	cfg := RouterConfig{
		AppActorID:    "app-1",
		TriggerStates: []string{"Todo"},
		Projects: map[string]ProjectConfig{
			"polestr": {
				Repo:     "sachin/polestr",
				UIDesign: polestrUI,
			},
			"hatchery-test": {
				Repo: "sachin/hatchery-test",
			},
		},
	}
	ev := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "human-1", Type: "user"},
		UpdatedFrom: map[string]any{"stateId": "st-backlog"},
	}

	iosIssue := WebhookIssueData{
		ID:         "uuid-ui-1",
		Identifier: "SAC-406",
		Title:      "Redesign workout summary screen",
		State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
		Project:    &Project{ID: "p-polestr", Name: "polestr"},
	}
	devRes := ClassifyIssueEvent(ev, iosIssue, cfg)
	if devRes.Kind != ActionTriggerFlow || devRes.Trigger == nil {
		t.Fatalf("got %+v, want ActionTriggerFlow", devRes)
	}
	if !devRes.Trigger.UIDesign.HasIOSMobbinUIDesign() ||
		devRes.Trigger.UIDesign.DesignSystemPath != "docs/design-system.md" ||
		devRes.Trigger.UIDesign.ScreensPath != "docs/screens.md" ||
		devRes.Trigger.UIDesign.MockupViewport != DefaultMockupViewport ||
		!slices.Equal(devRes.Trigger.UIDesign.MobbinCollections, polestrUI.MobbinCollections) {
		t.Fatalf("unexpected dev Trigger.UIDesign: %+v", devRes.Trigger.UIDesign)
	}
	// Mutating trigger collections must not mutate registry slice.
	devRes.Trigger.UIDesign.MobbinCollections[0] = "mutated"
	if cfg.Projects["polestr"].UIDesign.MobbinCollections[0] != "Polestr UI & Motion References" {
		t.Fatalf("registry MobbinCollections was aliased/mutated: %#v", cfg.Projects["polestr"].UIDesign.MobbinCollections)
	}

	nonIOSIssue := iosIssue
	nonIOSIssue.Project = &Project{ID: "p-test", Name: "hatchery-test"}
	nonIOSRes := ClassifyIssueEvent(ev, nonIOSIssue, cfg)
	if nonIOSRes.Kind != ActionTriggerFlow || nonIOSRes.Trigger == nil {
		t.Fatalf("got %+v, want ActionTriggerFlow", nonIOSRes)
	}
	if nonIOSRes.Trigger.UIDesign.HasIOSMobbinUIDesign() {
		t.Fatalf("non-iOS Trigger.UIDesign unexpectedly enabled: %+v", nonIOSRes.Trigger.UIDesign)
	}
	encodedNonIOS, err := json.Marshal(nonIOSRes.Trigger)
	if err != nil {
		t.Fatalf("marshal non-iOS TriggerPayload: %v", err)
	}
	if strings.Contains(string(encodedNonIOS), `"ui_design"`) {
		t.Fatalf("expected zero UIDesign to be omitted via omitzero, got %s", encodedNonIOS)
	}
}
