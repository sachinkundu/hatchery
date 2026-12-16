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

func TestHasEpicTitlePrefixAndIsContainer(t *testing.T) {
	prefixCases := []struct {
		title string
		want  bool
	}{
		{"[Epic] Native Epic Orchestration", true},
		{"  [epic]: Multi-task feature", true},
		{"[EPIC]", true},
		{"Epic: without brackets", false},
		{"[Epicurean] recipe", false},
		{"", false},
	}
	for _, tc := range prefixCases {
		if got := HasEpicTitlePrefix(tc.title); got != tc.want {
			t.Fatalf("HasEpicTitlePrefix(%q) = %v, want %v", tc.title, got, tc.want)
		}
	}

	containerCases := []struct {
		name  string
		issue WebhookIssueData
		want  bool
	}{
		{
			name:  "child count > 0",
			issue: WebhookIssueData{Title: "Feature container", ChildCount: 2},
			want:  true,
		},
		{
			name:  "Epic label case-insensitive",
			issue: WebhookIssueData{Title: "Wave launch", Labels: []IssueLabel{{Name: " epic "}}},
			want:  true,
		},
		{
			name:  "[Epic] title prefix",
			issue: WebhookIssueData{Title: " [Epic] Launch V2"},
			want:  true,
		},
		{
			name:  "regular leaf issue",
			issue: WebhookIssueData{Title: "Fix parser edge case", Labels: []IssueLabel{{Name: "Bug"}}},
			want:  false,
		},
	}
	for _, tc := range containerCases {
		if got := tc.issue.IsContainer(); got != tc.want {
			t.Fatalf("%s: WebhookIssueData.IsContainer() = %v, want %v", tc.name, got, tc.want)
		}
		full := Issue{
			Title:      tc.issue.Title,
			Labels:     tc.issue.Labels,
			ChildCount: tc.issue.ChildCount,
		}
		if got := full.IsContainer(); got != tc.want {
			t.Fatalf("%s: Issue.IsContainer() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestClassifyIssueEventWithContext_EpicOrchestrationRouting(t *testing.T) {
	cfg := RouterConfig{
		AppActorID:    "app-1",
		TriggerStates: []string{"Ready", "Todo"},
		Projects: map[string]ProjectConfig{
			"hatchery-test": {
				Repo: "sachin/hatchery-test",
				Env:  EnvStaging,
			},
		},
	}
	humanActor := &WebhookActor{ID: "human-1", Name: "Sachin", Type: "user"}
	proj := &Project{ID: "p-1", Name: "hatchery-test"}

	updateEv := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       humanActor,
		UpdatedFrom: map[string]any{"stateId": "st-prev"},
	}
	createEv := WebhookEvent{
		Action: "create",
		Type:   "Issue",
		Actor:  humanActor,
	}

	tests := []struct {
		name          string
		event         WebhookEvent
		issue         WebhookIssueData
		prevStateName string
		wantKind      ActionKind
		check         func(t *testing.T, res ClassifiedAction)
	}{
		{
			name:  "container moving to In Progress triggers epic-launch (even with Bug label)",
			event: updateEv,
			issue: WebhookIssueData{
				ID:         "uuid-470",
				Identifier: "SAC-470",
				Title:      "[Epic] Multi-slice feature",
				ChildCount: 3,
				Labels:     []IssueLabel{{Name: "Epic"}, {Name: "Bug"}},
				State:      &WorkflowState{ID: "st-ip", Name: "In Progress", Type: "started"},
				Project:    proj,
			},
			wantKind: ActionTriggerEpicLaunch,
			check: func(t *testing.T, res ClassifiedAction) {
				if res.Env != EnvStaging || res.Trigger == nil || res.Trigger.IssueID != "SAC-470" || res.Trigger.Repo != "sachin/hatchery-test" {
					t.Fatalf("unexpected epic-launch result: %+v trigger=%+v", res, res.Trigger)
				}
				if res.Trigger.AutoMerge != nil {
					t.Fatalf("expected AutoMerge=nil on container launch, got %v", res.Trigger.AutoMerge)
				}
			},
		},
		{
			name:  "container moving to Ready or Todo triggers epic-launch",
			event: updateEv,
			issue: WebhookIssueData{
				ID:         "uuid-471",
				Identifier: "SAC-471",
				Title:      "Feature with children",
				ChildCount: 2,
				State:      &WorkflowState{ID: "st-ready", Name: "Ready", Type: "unstarted"},
				Project:    proj,
			},
			wantKind: ActionTriggerEpicLaunch,
		},
		{
			name:  "top-level container created directly in In Progress triggers epic-launch",
			event: createEv,
			issue: WebhookIssueData{
				ID:         "uuid-472",
				Identifier: "SAC-472",
				Title:      "Epic label container",
				Labels:     []IssueLabel{{Name: "Epic"}},
				State:      &WorkflowState{ID: "st-ip", Name: "In Progress", Type: "started"},
				Project:    proj,
			},
			wantKind: ActionTriggerEpicLaunch,
		},
		{
			name: "container updated with identical stateId in updatedFrom is ignored",
			event: WebhookEvent{
				Action:      "update",
				Type:        "Issue",
				Actor:       humanActor,
				UpdatedFrom: map[string]any{"stateId": "st-ip"},
			},
			issue: WebhookIssueData{
				ID:         "uuid-470",
				Identifier: "SAC-470",
				Title:      "[Epic] Same state edit",
				StateID:    "st-ip",
				State:      &WorkflowState{ID: "st-ip", Name: "In Progress", Type: "started"},
				Project:    proj,
			},
			wantKind: ActionIgnore,
		},
		{
			name:  "container moved to non-trigger state Backlog or Done is ignored",
			event: updateEv,
			issue: WebhookIssueData{
				ID:         "uuid-470",
				Identifier: "SAC-470",
				Title:      "[Epic] Paused epic",
				ChildCount: 4,
				State:      &WorkflowState{ID: "st-done", Name: "Done", Type: "completed"},
				Project:    proj,
			},
			wantKind: ActionIgnore,
		},
		{
			name:  "safe epic authoring ignores child created under Backlog parent",
			event: createEv,
			issue: WebhookIssueData{
				ID:         "uuid-501",
				Identifier: "SAC-501",
				Title:      "Child slice 1",
				State:      &WorkflowState{ID: "st-todo", Name: "Todo", Type: "unstarted"},
				Parent:     &RelatedIssue{ID: "uuid-470", Identifier: "SAC-470", State: WorkflowState{Name: "Backlog"}},
				Project:    proj,
			},
			wantKind: ActionIgnore,
			check: func(t *testing.T, res ClassifiedAction) {
				if res.Reason != "child created under unstarted parent container" {
					t.Fatalf("Reason = %q, want unstarted parent reason", res.Reason)
				}
			},
		},
		{
			name:  "safe epic authoring ignores child created under parent with empty state",
			event: createEv,
			issue: WebhookIssueData{
				ID:         "uuid-501",
				Identifier: "SAC-501",
				Title:      "[Epic] Nested sub-container",
				State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
				Parent:     &RelatedIssue{ID: "uuid-470", Identifier: "SAC-470"},
				Project:    proj,
			},
			wantKind: ActionIgnore,
		},
		{
			name:  "child created in Todo under an active In Progress parent triggers dev-flow",
			event: createEv,
			issue: WebhookIssueData{
				ID:         "uuid-501",
				Identifier: "SAC-501",
				Title:      "Hot-added slice",
				State:      &WorkflowState{ID: "st-todo", Name: "Todo", Type: "unstarted"},
				Parent:     &RelatedIssue{ID: "uuid-470", Identifier: "SAC-470", State: WorkflowState{Name: "In Progress", Type: "started"}},
				Project:    proj,
			},
			wantKind: ActionTriggerFlow,
		},
		{
			name:  "human completing child under parent triggers epic-reconcile",
			event: updateEv,
			issue: WebhookIssueData{
				ID:         "uuid-504",
				Identifier: "SAC-504",
				Title:      "[Ops] Provision TAP rules",
				State:      &WorkflowState{ID: "st-done", Name: "Done", Type: "completed"},
				Parent:     &RelatedIssue{ID: "uuid-470", Identifier: "SAC-470"},
				Project:    proj,
			},
			wantKind: ActionTriggerEpicReconcile,
			check: func(t *testing.T, res ClassifiedAction) {
				if res.Env != EnvStaging || res.EpicReconcile == nil {
					t.Fatalf("unexpected reconcile action: %+v", res)
				}
				if res.EpicReconcile.EpicID != "SAC-470" || res.EpicReconcile.Trigger != "webhook:SAC-504" ||
					res.EpicReconcile.Project != "hatchery-test" || res.EpicReconcile.Repo != "sachin/hatchery-test" {
					t.Fatalf("unexpected EpicReconcile payload: %+v", res.EpicReconcile)
				}
			},
		},
		{
			name:  "human canceling external blocker without parent triggers epic-reconcile with sorted BlockedIDs",
			event: updateEv,
			issue: WebhookIssueData{
				ID:         "uuid-499",
				Identifier: "SAC-499",
				Title:      "External migration prerequisite",
				State:      &WorkflowState{ID: "st-canc", Name: "Canceled", Type: "canceled"},
				Blocks: []RelatedIssue{
					{ID: "u-503", Identifier: "SAC-503"},
					{ID: "u-502", Identifier: "SAC-502"},
					{ID: "u-502", Identifier: "sac-502"},
				},
				Project: proj,
			},
			wantKind: ActionTriggerEpicReconcile,
			check: func(t *testing.T, res ClassifiedAction) {
				if res.EpicReconcile == nil || res.EpicReconcile.EpicID != "" || res.EpicReconcile.Trigger != "webhook:SAC-499" {
					t.Fatalf("unexpected external blocker EpicReconcile: %+v", res.EpicReconcile)
				}
				if !slices.Equal(res.EpicReconcile.BlockedIDs, []string{"SAC-502", "SAC-503"}) {
					t.Fatalf("BlockedIDs = %v, want [SAC-502 SAC-503]", res.EpicReconcile.BlockedIDs)
				}
			},
		},
		{
			name:  "parent with UUID only falls back to Parent.ID in EpicReconcilePayload",
			event: updateEv,
			issue: WebhookIssueData{
				ID:         "uuid-505",
				Identifier: "SAC-505",
				Title:      "Child completed",
				State:      &WorkflowState{ID: "st-done", Name: "Done"},
				Parent:     &RelatedIssue{ID: "parent-uuid-only"},
				Project:    proj,
			},
			wantKind: ActionTriggerEpicReconcile,
			check: func(t *testing.T, res ClassifiedAction) {
				if res.EpicReconcile == nil || res.EpicReconcile.EpicID != "parent-uuid-only" {
					t.Fatalf("EpicID = %v, want parent-uuid-only", res.EpicReconcile)
				}
			},
		},
		{
			name:  "standalone leaf without parent or outbound blocks moved to Done is ignored",
			event: updateEv,
			issue: WebhookIssueData{
				ID:         "uuid-800",
				Identifier: "SAC-800",
				Title:      "Standalone task",
				State:      &WorkflowState{ID: "st-done", Name: "Done", Type: "completed"},
				Project:    proj,
			},
			wantKind: ActionIgnore,
		},
		{
			name:          "epic child dragged from Plan Review to In Progress preserves plan approve gate",
			event:         updateEv,
			prevStateName: "Plan Review",
			issue: WebhookIssueData{
				ID:         "uuid-501",
				Identifier: "SAC-501",
				Title:      "Child slice in plan review",
				State:      &WorkflowState{ID: "st-ip", Name: "In Progress", Type: "started"},
				Parent:     &RelatedIssue{ID: "uuid-470", Identifier: "SAC-470"},
				Project:    proj,
			},
			wantKind: ActionHumanResponse,
			check: func(t *testing.T, res ClassifiedAction) {
				if res.HumanResponse == nil || res.HumanResponse.Gate != "plan" || res.HumanResponse.Action != "approve" {
					t.Fatalf("unexpected plan gate response: %+v", res.HumanResponse)
				}
			},
		},
		{
			name:          "epic child dragged from Plan Review to Canceled preserves plan abort gate",
			event:         updateEv,
			prevStateName: "Plan Review",
			issue: WebhookIssueData{
				ID:         "uuid-501",
				Identifier: "SAC-501",
				Title:      "Child slice aborted in plan review",
				State:      &WorkflowState{ID: "st-canc", Name: "Canceled", Type: "canceled"},
				Parent:     &RelatedIssue{ID: "uuid-470", Identifier: "SAC-470"},
				Project:    proj,
			},
			wantKind: ActionHumanResponse,
			check: func(t *testing.T, res ClassifiedAction) {
				if res.HumanResponse == nil || res.HumanResponse.Gate != "plan" || res.HumanResponse.Action != "abort" {
					t.Fatalf("unexpected plan abort response: %+v", res.HumanResponse)
				}
			},
		},
		{
			name:  "blocked leaf entering Todo with incomplete blockers returns hold_blocked_leaf",
			event: updateEv,
			issue: WebhookIssueData{
				ID:         "uuid-503",
				Identifier: "SAC-503",
				Title:      "Wave 2 slice",
				State:      &WorkflowState{ID: "st-todo", Name: "Todo", Type: "unstarted"},
				BlockedBy: []RelatedIssue{
					{ID: "u-502", Identifier: "SAC-502", State: WorkflowState{Name: "In Progress", Type: "started"}},
					{ID: "u-500", Identifier: "SAC-500", State: WorkflowState{Name: "Done", Type: "completed"}},
					{ID: "u-501", Identifier: "SAC-501", State: WorkflowState{Name: "Todo", Type: "unstarted"}},
					{ID: "u-498", Identifier: "SAC-498", State: WorkflowState{Name: "Canceled", Type: "canceled"}},
				},
				Project: proj,
			},
			wantKind: ActionHoldBlockedLeaf,
			check: func(t *testing.T, res ClassifiedAction) {
				if res.Env != EnvStaging || res.BlockedLeaf == nil || res.BlockedLeaf.IssueID != "SAC-503" {
					t.Fatalf("unexpected BlockedLeaf action: %+v", res)
				}
				if !slices.Equal(res.BlockedLeaf.BlockerIDs, []string{"SAC-501", "SAC-502"}) {
					t.Fatalf("BlockerIDs = %v, want [SAC-501 SAC-502]", res.BlockedLeaf.BlockerIDs)
				}
			},
		},
		{
			name:  "leaf entering Todo with only completed and canceled blockers triggers dev-flow",
			event: updateEv,
			issue: WebhookIssueData{
				ID:         "uuid-503",
				Identifier: "SAC-503",
				Title:      "Unblocked Wave 2 slice",
				State:      &WorkflowState{ID: "st-todo", Name: "Todo", Type: "unstarted"},
				BlockedBy: []RelatedIssue{
					{ID: "u-501", Identifier: "SAC-501", State: WorkflowState{Name: "Done", Type: "completed"}},
					{ID: "u-502", Identifier: "SAC-502", State: WorkflowState{Name: "Canceled", Type: "canceled"}},
				},
				Project: proj,
			},
			wantKind: ActionTriggerFlow,
		},
		{
			name: "unsupported remove action is ignored",
			event: WebhookEvent{
				Action: "remove",
				Type:   "Issue",
				Actor:  humanActor,
			},
			issue: WebhookIssueData{
				ID:         "uuid-503",
				Identifier: "SAC-503",
				Project:    proj,
			},
			wantKind: ActionIgnore,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := ClassifyIssueEventWithContext(tc.event, tc.issue, cfg, tc.prevStateName, "")
			if res.Kind != tc.wantKind {
				t.Fatalf("Kind = %s (reason=%q), want %s", res.Kind, res.Reason, tc.wantKind)
			}
			if tc.check != nil {
				tc.check(t, res)
			}
		})
	}
}

func TestClassifyIssueEvent_ImprovementFastTrackAndDemoModeLabels(t *testing.T) {
	cfg := RouterConfig{
		Projects: map[string]ProjectConfig{
			"polestr": {
				Repo:          "sachin/polestr",
				BaseBranch:    "main",
				TriggerStates: []string{"Todo"},
			},
		},
	}
	updateEv := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "u-human", Type: "user"},
		UpdatedFrom: map[string]any{"stateId": "st-backlog"},
	}
	baseIssue := func(labels ...string) WebhookIssueData {
		var lbls []IssueLabel
		for _, name := range labels {
			lbls = append(lbls, IssueLabel{Name: name})
		}
		return WebhookIssueData{
			ID:         "uuid-523",
			Identifier: "SAC-523",
			Title:      "Require long-press hold on drag handle",
			StateID:    "st-todo",
			State:      &WorkflowState{ID: "st-todo", Name: "Todo", Type: "unstarted"},
			Project:    &Project{Name: "polestr"},
			Labels:     lbls,
		}
	}

	t.Run("Improvement label triggers fast-track dev-flow", func(t *testing.T) {
		res := ClassifyIssueEventWithContext(updateEv, baseIssue("User Feedback", "Improvement"), cfg, "Backlog", "")
		if res.Kind != ActionTriggerFlow || res.Trigger == nil {
			t.Fatalf("got kind=%s trigger=%v, want ActionTriggerFlow", res.Kind, res.Trigger)
		}
		if !res.Trigger.FastTrack || res.Trigger.DemoMode != "" {
			t.Fatalf("Trigger = (fast_track=%v, demo_mode=%q), want (true, \"\")", res.Trigger.FastTrack, res.Trigger.DemoMode)
		}
	})

	t.Run("Improvement plus Feature stays full OpenSpec dev-flow", func(t *testing.T) {
		res := ClassifyIssueEventWithContext(updateEv, baseIssue("Improvement", "Feature"), cfg, "Backlog", "")
		if res.Kind != ActionTriggerFlow || res.Trigger == nil {
			t.Fatalf("got kind=%s, want ActionTriggerFlow", res.Kind)
		}
		if res.Trigger.FastTrack {
			t.Fatalf("expected FastTrack=false when Feature label is also present")
		}
	})

	t.Run("Improvement plus Bug still routes to bug-flow", func(t *testing.T) {
		res := ClassifyIssueEventWithContext(updateEv, baseIssue("Improvement", "Bug"), cfg, "Backlog", "")
		if res.Kind != ActionTriggerBugFlow {
			t.Fatalf("got kind=%s, want ActionTriggerBugFlow", res.Kind)
		}
	})

	t.Run("Demo mode label overrides", func(t *testing.T) {
		for _, tc := range []struct {
			labels   []string
			wantMode string
		}{
			{labels: []string{"Improvement", "No Demo"}, wantMode: "none"},
			{labels: []string{"Improvement", "Snapshot Demo"}, wantMode: "snapshot"},
			{labels: []string{"Improvement", "Visual Demo"}, wantMode: "motion"},
			{labels: []string{"Feature", "No Demo"}, wantMode: "none"},
		} {
			res := ClassifyIssueEventWithContext(updateEv, baseIssue(tc.labels...), cfg, "Backlog", "")
			if res.Kind != ActionTriggerFlow || res.Trigger == nil {
				t.Fatalf("labels=%v: got kind=%s, want ActionTriggerFlow", tc.labels, res.Kind)
			}
			if res.Trigger.DemoMode != tc.wantMode {
				t.Fatalf("labels=%v: DemoMode=%q, want %q", tc.labels, res.Trigger.DemoMode, tc.wantMode)
			}
		}
	})
}

func TestClassifyIssueEvent_PlatformPropagation(t *testing.T) {
	cfg := RouterConfig{
		AppActorID:    "app-1",
		TriggerStates: []string{"Todo"},
		Projects: map[string]ProjectConfig{
			"explicit-ios": {
				Repo:     "sachin/polestr",
				Platform: PlatformIOS,
			},
			"explicit-default": {
				Repo:       "sachin/hatchery-test",
				Platform:   PlatformDefault,
				CodeRunner: "macos",
			},
			"inferred-macos": {
				Repo:       "sachin/ios-legacy",
				CodeRunner: "macos",
			},
			"inferred-ui-ios": {
				Repo:     "sachin/ios-ui-only",
				UIDesign: UIDesignConfig{Enabled: true, Platform: UIPlatformIOS},
			},
			"omitted": {
				Repo: "sachin/default-app",
			},
		},
	}

	ev := WebhookEvent{
		Action:      "update",
		Type:        "Issue",
		Actor:       &WebhookActor{ID: "human-1", Type: "user"},
		UpdatedFrom: map[string]any{"stateId": "st-backlog"},
	}

	cases := []struct {
		project      string
		wantPlatform string
	}{
		{project: "explicit-ios", wantPlatform: PlatformIOS},
		{project: "explicit-default", wantPlatform: PlatformDefault},
		{project: "inferred-macos", wantPlatform: PlatformIOS},
		{project: "inferred-ui-ios", wantPlatform: PlatformIOS},
		{project: "omitted", wantPlatform: PlatformDefault},
	}

	for _, tc := range cases {
		devIssue := WebhookIssueData{
			ID:         "uuid-plat-dev",
			Identifier: "SAC-547",
			Title:      "Platform routing",
			State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
			Project:    &Project{ID: "p-1", Name: tc.project},
		}
		devRes := ClassifyIssueEvent(ev, devIssue, cfg)
		if devRes.Kind != ActionTriggerFlow || devRes.Trigger == nil {
			t.Fatalf("project=%s dev-flow = %+v, want ActionTriggerFlow", tc.project, devRes)
		}
		if devRes.Trigger.Platform != tc.wantPlatform {
			t.Fatalf("project=%s dev-flow Platform = %q, want %q", tc.project, devRes.Trigger.Platform, tc.wantPlatform)
		}

		bugIssue := devIssue
		bugIssue.Labels = []IssueLabel{{ID: "l-bug", Name: "Bug"}}
		bugRes := ClassifyIssueEvent(ev, bugIssue, cfg)
		if bugRes.Kind != ActionTriggerBugFlow || bugRes.Trigger == nil {
			t.Fatalf("project=%s bug-flow = %+v, want ActionTriggerBugFlow", tc.project, bugRes)
		}
		if bugRes.Trigger.Platform != tc.wantPlatform {
			t.Fatalf("project=%s bug-flow Platform = %q, want %q", tc.project, bugRes.Trigger.Platform, tc.wantPlatform)
		}

		epicIssue := devIssue
		epicIssue.Title = "[Epic] Platform wave"
		epicIssue.Labels = []IssueLabel{{ID: "l-epic", Name: "Epic"}}
		epicRes := ClassifyIssueEvent(ev, epicIssue, cfg)
		if epicRes.Kind != ActionTriggerEpicLaunch || epicRes.Trigger == nil {
			t.Fatalf("project=%s epic-launch = %+v, want ActionTriggerEpicLaunch", tc.project, epicRes)
		}
		if epicRes.Trigger.Platform != tc.wantPlatform {
			t.Fatalf("project=%s epic-launch Platform = %q, want %q", tc.project, epicRes.Trigger.Platform, tc.wantPlatform)
		}
	}

	// Legacy ProjectNames-only config without project entry defaults TriggerPayload.Platform to "default".
	legacyCfg := RouterConfig{
		AppActorID:    "app-1",
		TriggerStates: []string{"Todo"},
		ProjectNames:  []string{"legacy-proj"},
		DefaultRepo:   "sachin/legacy",
	}
	legacyIssue := WebhookIssueData{
		ID:         "uuid-legacy-plat",
		Identifier: "SAC-548",
		Title:      "Legacy trigger",
		State:      &WorkflowState{ID: "st-todo", Name: "Todo"},
		Project:    &Project{ID: "p-legacy", Name: "legacy-proj"},
	}
	legacyRes := ClassifyIssueEvent(ev, legacyIssue, legacyCfg)
	if legacyRes.Kind != ActionTriggerFlow || legacyRes.Trigger == nil || legacyRes.Trigger.Platform != PlatformDefault {
		t.Fatalf("legacy trigger = %+v (trigger=%+v), want Platform=%q", legacyRes, legacyRes.Trigger, PlatformDefault)
	}

	// Verify JSON serialization carries "platform" and omits it when empty.
	raw, err := json.Marshal(legacyRes.Trigger)
	if err != nil {
		t.Fatalf("marshal TriggerPayload: %v", err)
	}
	if !strings.Contains(string(raw), `"platform":"default"`) {
		t.Fatalf("expected JSON to include platform field, got %s", raw)
	}
	emptyRaw, err := json.Marshal(TriggerPayload{IssueID: "SAC-1", Title: "T"})
	if err != nil {
		t.Fatalf("marshal empty TriggerPayload: %v", err)
	}
	if strings.Contains(string(emptyRaw), `"platform"`) {
		t.Fatalf("expected empty Platform to be omitted, got %s", emptyRaw)
	}
}
