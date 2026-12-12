package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/epic"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
)

type recordedTimelineEvent struct {
	kind   string
	target string
	detail string
}

type fakeEpicLinearClient struct {
	fakeLinearClient

	subtrees      map[string]linear.EpicSubtree
	subtreeFn     func(call int, rootID string) (linear.EpicSubtree, error)
	subtreeCalls  int
	subtreeErr    error
	epicRoots     map[string]*linear.Issue
	epicRootErr   error
	issuesByID    map[string]linear.Issue
	contextsByID  map[string]linear.IssueContext
	relations     []recordedLinearRelation
	relationErr   error
	comments      []linear.CommentInput
	commentErr    error
	timeline      []recordedTimelineEvent
	onMoveComment func(issueID, stateName string, comment linear.CommentInput)
}

func (f *fakeEpicLinearClient) GetEpicSubtree(_ context.Context, rootIDOrIdentifier string) (linear.EpicSubtree, error) {
	f.subtreeCalls++
	if f.subtreeFn != nil {
		return f.subtreeFn(f.subtreeCalls, rootIDOrIdentifier)
	}
	if f.subtreeErr != nil {
		return linear.EpicSubtree{}, f.subtreeErr
	}
	key := strings.ToUpper(strings.TrimSpace(rootIDOrIdentifier))
	if sub, ok := f.subtrees[key]; ok {
		return sub, nil
	}
	return linear.EpicSubtree{}, fmt.Errorf("epic subtree %q not found", rootIDOrIdentifier)
}

func (f *fakeEpicLinearClient) ResolveEpicRoot(_ context.Context, issueIDOrIdentifier string) (*linear.Issue, error) {
	if f.epicRootErr != nil {
		return nil, f.epicRootErr
	}
	if f.epicRoots == nil {
		return nil, nil //nolint:nilnil // matches linear.Client.ResolveEpicRoot contract when issue has no parent container
	}
	key := strings.ToUpper(strings.TrimSpace(issueIDOrIdentifier))
	root, ok := f.epicRoots[key]
	if !ok || root == nil {
		return nil, nil //nolint:nilnil // matches linear.Client.ResolveEpicRoot contract when issue has no parent container
	}
	cp := *root
	return &cp, nil
}

func (f *fakeEpicLinearClient) GetIssue(ctx context.Context, idOrIdentifier string) (linear.Issue, error) {
	if f.getErr != nil {
		return linear.Issue{}, f.getErr
	}
	key := strings.ToUpper(strings.TrimSpace(idOrIdentifier))
	if f.issuesByID != nil {
		if iss, ok := f.issuesByID[key]; ok {
			return iss, nil
		}
	}
	return f.fakeLinearClient.GetIssue(ctx, idOrIdentifier)
}

func (f *fakeEpicLinearClient) GetIssueContext(ctx context.Context, idOrIdentifier string) (linear.IssueContext, error) {
	key := strings.ToUpper(strings.TrimSpace(idOrIdentifier))
	if f.contextsByID != nil {
		if ic, ok := f.contextsByID[key]; ok {
			return ic, nil
		}
	}
	return f.fakeLinearClient.GetIssueContext(ctx, idOrIdentifier)
}

func (f *fakeEpicLinearClient) CreateIssueRelation(_ context.Context, issueID, relatedIssueID, relationType string) error {
	if f.relationErr != nil {
		return f.relationErr
	}
	f.relations = append(f.relations, recordedLinearRelation{
		issueID:        issueID,
		relatedIssueID: relatedIssueID,
		relationType:   relationType,
	})
	f.timeline = append(f.timeline, recordedTimelineEvent{
		kind:   "relation",
		target: issueID + "->" + relatedIssueID,
		detail: relationType,
	})
	return nil
}

func (f *fakeEpicLinearClient) CreateComment(_ context.Context, input linear.CommentInput) (linear.Comment, error) {
	if f.commentErr != nil {
		return linear.Comment{}, f.commentErr
	}
	f.comments = append(f.comments, input)
	if f.commentsByIssue == nil {
		f.commentsByIssue = make(map[string][]linear.Comment)
	}
	key := strings.ToUpper(strings.TrimSpace(input.IssueID))
	created := linear.Comment{
		ID:   fmt.Sprintf("c-%d", len(f.comments)),
		Body: input.Body,
	}
	f.commentsByIssue[key] = append(f.commentsByIssue[key], created)
	f.commentsByIssue[input.IssueID] = f.commentsByIssue[key]
	f.timeline = append(f.timeline, recordedTimelineEvent{
		kind:   "comment",
		target: key,
		detail: input.CreateAsUser,
	})
	return created, nil
}

func (f *fakeEpicLinearClient) ListIssueComments(_ context.Context, issueIDOrIdentifier string) ([]linear.Comment, error) {
	if f.listCommentsErr != nil {
		return nil, f.listCommentsErr
	}
	if f.commentsByIssue == nil {
		return nil, nil
	}
	key := strings.ToUpper(strings.TrimSpace(issueIDOrIdentifier))
	if items, ok := f.commentsByIssue[key]; ok {
		return items, nil
	}
	return f.commentsByIssue[issueIDOrIdentifier], nil
}

func (f *fakeEpicLinearClient) MoveAndComment(ctx context.Context, issueIDOrIdentifier, stateName string, comment linear.CommentInput) error {
	if err := f.fakeLinearClient.MoveAndComment(ctx, issueIDOrIdentifier, stateName, comment); err != nil {
		return err
	}
	f.timeline = append(f.timeline, recordedTimelineEvent{
		kind:   "move",
		target: strings.ToUpper(strings.TrimSpace(issueIDOrIdentifier)),
		detail: stateName,
	})
	if f.onMoveComment != nil {
		f.onMoveComment(issueIDOrIdentifier, stateName, comment)
	}
	_ = ctx
	return nil
}

func makeSubtreeNode(
	id, title, desc, stateName, stateType, parentID, projectName string,
	labels []string,
	childIDs []string,
	blockedBy []linear.RelatedIssue,
) linear.EpicSubtreeNode {
	var linLabels []linear.IssueLabel
	for i, name := range labels {
		linLabels = append(linLabels, linear.IssueLabel{ID: fmt.Sprintf("lbl-%d", i+1), Name: name})
	}
	var proj *linear.Project
	if projectName != "" {
		proj = &linear.Project{ID: "proj-" + projectName, Name: projectName}
	}
	iss := linear.Issue{
		ID:          "uuid-" + strings.ToLower(id),
		Identifier:  id,
		Title:       title,
		Description: desc,
		URL:         "https://linear.app/sachin/issue/" + id,
		State:       linear.WorkflowState{ID: "st-" + strings.ToLower(stateName), Name: stateName, Type: stateType},
		Project:     proj,
		Labels:      linLabels,
		ChildCount:  len(childIDs),
		BlockedBy:   blockedBy,
	}
	return linear.EpicSubtreeNode{
		Issue:      iss,
		ParentID:   parentID,
		ChildIDs:   childIDs,
		ChildCount: len(childIDs),
		BlockedBy:  blockedBy,
	}
}

func buildTestAgyResultStdout(t *testing.T, structured any) string {
	t.Helper()
	rawStruct, err := json.Marshal(structured)
	if err != nil {
		t.Fatalf("marshal structured output: %v", err)
	}
	env := agyStreamResultLine{
		Event: "result",
		Result: &agyJSONOutput{
			Status:           "SUCCESS",
			Response:         string(rawStruct),
			StructuredOutput: rawStruct,
		},
	}
	rawLine, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal agy stream line: %v", err)
	}
	return string(rawLine)
}

func decodeMaterializedTarEntries(t *testing.T, cmd string) map[string]string {
	t.Helper()
	const startMarker = "base64 -d <<'HATCHERY_LINEAR_CONTEXT_EOF' > \"$tmp_tar\"\n"
	_, after, ok := strings.Cut(cmd, startMarker)
	if !ok {
		t.Fatalf("materialize command missing base64 heredoc:\n%s", cmd)
	}
	b64Body, _, ok := strings.Cut(after, "\nHATCHERY_LINEAR_CONTEXT_EOF")
	if !ok {
		t.Fatalf("materialize command missing closing heredoc:\n%s", cmd)
	}
	rawTarGz, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64Body))
	if err != nil {
		t.Fatalf("decode context bundle base64: %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(rawTarGz))
	if err != nil {
		t.Fatalf("open context bundle gzip: %v", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	out := make(map[string]string)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read tar entry: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tar body %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = string(data)
	}
	return out
}

func TestEpicWorkflowRegistrationsAndConcurrency(t *testing.T) {
	launchConc := epicLaunchConcurrency()
	if launchConc.Expression != epicLaunchConcurrencyExpr {
		t.Fatalf("epicLaunchConcurrency Expression = %q, want %q", launchConc.Expression, epicLaunchConcurrencyExpr)
	}
	if launchConc.MaxRuns == nil || *launchConc.MaxRuns != 1 {
		t.Fatalf("epicLaunchConcurrency MaxRuns = %v, want 1", launchConc.MaxRuns)
	}
	if launchConc.LimitStrategy == nil || *launchConc.LimitStrategy != hatchet.GroupRoundRobin {
		t.Fatalf("epicLaunchConcurrency LimitStrategy = %v, want GroupRoundRobin", launchConc.LimitStrategy)
	}

	recConc := epicReconcileConcurrency()
	if recConc.Expression != epicReconcileConcurrencyExpr {
		t.Fatalf("epicReconcileConcurrency Expression = %q, want %q", recConc.Expression, epicReconcileConcurrencyExpr)
	}
	if recConc.MaxRuns == nil || *recConc.MaxRuns != 1 {
		t.Fatalf("epicReconcileConcurrency MaxRuns = %v, want 1", recConc.MaxRuns)
	}
	if recConc.LimitStrategy == nil || *recConc.LimitStrategy != hatchet.GroupRoundRobin {
		t.Fatalf("epicReconcileConcurrency LimitStrategy = %v, want GroupRoundRobin", recConc.LimitStrategy)
	}

	client := newTestHatchetClient(t)
	launchWF := registerEpicLaunchWorkflow(client, devFlowRuntime{})
	recWF := registerEpicReconcileWorkflow(client, devFlowRuntime{})
	if launchWF == nil || recWF == nil {
		t.Fatalf("expected non-nil workflows, got (%v, %v)", launchWF, recWF)
	}
}

func TestEpicLaunchEndToEndCredentialIsolationAndOrdering(t *testing.T) {
	t.Setenv("HATCHERY_MODELS_FILE", "")

	root := makeSubtreeNode(
		"SAC-500", "[Epic] Native Multi-Slice Auth", "Deliver token store + middleware + verify bug.",
		"Ready", "unstarted", "", "polestr-ios",
		[]string{"Epic"},
		[]string{"SAC-501", "SAC-502", "SAC-503", "SAC-504"},
		nil,
	)
	leaf1 := makeSubtreeNode("SAC-501", "TokenStore package", "Create internal/token", "Todo", "unstarted", "SAC-500", "polestr-ios", nil, nil, nil)
	leaf2 := makeSubtreeNode("SAC-502", "Telemetry counters", "Create internal/metrics", "Todo", "unstarted", "SAC-500", "polestr-ios", nil, nil, nil)
	leaf3 := makeSubtreeNode("SAC-503", "Auth HTTP middleware", "Wire TokenStore into router", "Todo", "unstarted", "SAC-500", "polestr-ios", nil, nil, nil)
	bug4 := makeSubtreeNode("SAC-504", "Expired session crash", "Crash when token nil", "Todo", "unstarted", "SAC-500", "polestr-ios", []string{"Bug"}, nil, nil)

	subtree := linear.EpicSubtree{
		Root: root,
		Nodes: map[string]linear.EpicSubtreeNode{
			"SAC-500": root,
			"SAC-501": leaf1,
			"SAC-502": leaf2,
			"SAC-503": leaf3,
			"SAC-504": bug4,
		},
		Order: []string{"SAC-500", "SAC-501", "SAC-502", "SAC-503", "SAC-504"},
	}

	lin := &fakeEpicLinearClient{
		subtrees: map[string]linear.EpicSubtree{"SAC-500": subtree},
		contextsByID: map[string]linear.IssueContext{
			"SAC-500": {
				Issue: root.Issue,
				Comments: []linear.Comment{
					{ID: "c-human", Body: "Keep SAC-501 and SAC-502 parallel in Wave 1.", CreatedAt: "2026-12-12T10:00:00Z"},
				},
			},
		},
	}

	macSB := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("epic-launch must NEVER invoke macosSandbox, got stage %q", call.stage)
			return microvm.Result{}, nil
		},
	}

	plannerVerdict := epic.PlannerOutput{
		Summary: "Wave 1 runs SAC-501 and SAC-502 in parallel; Wave 2 wires SAC-503; Wave 3 verifies Bug SAC-504.",
		Edges: []epic.PlannerEdge{
			{From: "SAC-501", To: "SAC-503", Kind: epic.EdgeLogical, Reason: "SAC-503 imports TokenStore from SAC-501."},
			{From: "SAC-503", To: "SAC-504", Kind: epic.EdgeBugAfterFeature, Reason: "Auth middleware refactor likely resolves nil token crash."},
		},
		Leaves: []epic.PlannerLeaf{
			{IssueID: "SAC-501", Mode: epic.ModeDevFlow, ScopeBoundary: "Owns internal/token/**; do not touch internal/http/**."},
			{IssueID: "SAC-502", Mode: epic.ModeDevFlow, ScopeBoundary: "Owns internal/metrics/**; do not touch internal/token/**."},
			{IssueID: "SAC-503", Mode: epic.ModeDevFlow, ScopeBoundary: "Owns internal/http/middleware.go."},
			{IssueID: "SAC-504", Mode: epic.ModeBugVerifyAfterFeatures, ScopeBoundary: "Post-feature verification on main."},
		},
	}

	linuxSB := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			switch call.stage {
			case "epic-checkout":
				if !slices.Equal(call.req.Credentials, []string{microvm.CredentialForgejo}) {
					t.Fatalf("epic-checkout credentials = %v, want [forgejo]", call.req.Credentials)
				}
				if !strings.Contains(call.req.Command, "http://10.200.0.1:8098/sachin/polestr.git") {
					t.Fatalf("expected Linux VMGitRemote in epic-checkout command, got:\n%s", call.req.Command)
				}
				return microvm.Result{ID: "job-epic-checkout-1", State: "completed", Stdout: "HEAD_SHA=abc1234\n"}, nil
			case "materialize-epic-context":
				if len(call.req.Credentials) != 0 {
					t.Fatalf("materialize-epic-context must run with zero credentials, got %v", call.req.Credentials)
				}
				entries := decodeMaterializedTarEntries(t, call.req.Command)
				for _, wantFile := range []string{"SAC-500.md", "SAC-501.md", "SAC-502.md", "SAC-503.md", "SAC-504.md"} {
					if _, ok := entries[wantFile]; !ok {
						t.Fatalf("missing materialized subtree file %s in %v", wantFile, entries)
					}
				}
				if !strings.Contains(entries["SAC-500.md"], "Keep SAC-501 and SAC-502 parallel") {
					t.Fatalf("expected root epic comments in SAC-500.md, got:\n%s", entries["SAC-500.md"])
				}
				return microvm.Result{ID: "job-epic-ctx-1", State: "completed"}, nil
			case "plan-epic-dag":
				if !slices.Equal(call.req.Credentials, []string{microvm.CredentialAgy}) {
					t.Fatalf("plan-epic-dag must have ONLY agy credential (zero git/linear tokens), got %v", call.req.Credentials)
				}
				if call.req.ResumeFrom != "job-epic-ctx-1" {
					t.Fatalf("plan-epic-dag ResumeFrom = %q, want job-epic-ctx-1", call.req.ResumeFrom)
				}
				return microvm.Result{
					ID:     "job-epic-plan-1",
					State:  "completed",
					Stdout: buildTestAgyResultStdout(t, plannerVerdict),
				}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.stage)
				return microvm.Result{}, nil
			}
		},
	}

	var devTriggers []linear.TriggerPayload
	rt := devFlowRuntime{
		sandbox:      linuxSB,
		macosSandbox: macSB,
		linear:       lin,
		prompts:      mustTestPrompts(t),
		projects: map[string]linear.ProjectConfig{
			"polestr-ios": {
				GitProvider:   "forgejo",
				GitRemote:     "https://forgejo.tailnet/sachin/polestr.git",
				VMGitRemote:   "http://10.200.0.1:8098/sachin/polestr.git",
				Repo:          "sachin/polestr",
				BaseBranch:    "main",
				CodeRunner:    "macos",
				CIMode:        "local",
				VerifyCommand: "swift test",
				UIDesign: linear.UIDesignConfig{
					Enabled:           true,
					Platform:          "ios",
					Provider:          "mobbin",
					MobbinCollections: []string{"col-1"},
				},
			},
		},
		triggerDevFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
			devTriggers = append(devTriggers, payload)
			lin.timeline = append(lin.timeline, recordedTimelineEvent{
				kind:   "trigger:dev-flow",
				target: payload.IssueID,
				detail: payload.CodeRunner,
			})
			return "run-dev-" + strings.ToLower(payload.IssueID), nil
		},
	}

	triggerIn := linear.TriggerPayload{
		IssueID:      "SAC-500",
		Title:        root.Issue.Title,
		Repo:         "sachin/polestr",
		WaitForHuman: true,
	}

	hctx := &fakeDurableContext{runID: "11111111-1111-1111-1111-111111111111"}
	planState, err := handlePlanEpicDAG(hctx, triggerIn, rt)
	if err != nil {
		t.Fatalf("handlePlanEpicDAG: %v", err)
	}
	if planState.HeadSHA != "abc1234" || len(planState.Plan.NewRelations) != 2 {
		t.Fatalf("unexpected planState: head=%q relations=%+v", planState.HeadSHA, planState.Plan.NewRelations)
	}

	hctx.parentQueue = []any{planState}
	syncState, err := handleSyncAndDispatchEpic(hctx, triggerIn, nil, rt)
	if err != nil {
		t.Fatalf("handleSyncAndDispatchEpic: %v", err)
	}

	if syncState.FinalState != "In Progress" || !syncState.PlanCommented || syncState.RelationsCreated != 2 {
		t.Fatalf("unexpected syncState: %+v", syncState)
	}
	if len(devTriggers) != 2 || devTriggers[0].IssueID != "SAC-501" || devTriggers[1].IssueID != "SAC-502" {
		t.Fatalf("expected Wave-1 dev-flow triggers for SAC-501 & SAC-502, got %+v", devTriggers)
	}
	for _, trig := range devTriggers {
		if trig.CodeRunner != "macos" || !trig.WaitForHuman || trig.VerifyCommand != "swift test" || !trig.UIDesign.Enabled {
			t.Fatalf("child trigger did not preserve parent project config: %+v", trig)
		}
	}

	// Verify strict timeline ordering:
	// 1) Epic moved to In Progress
	// 2) blocks relations created
	// 3) Execution Plan comment posted on SAC-500 BEFORE any trigger:dev-flow
	// 4) Each leaf moved to Planning BEFORE its trigger:dev-flow
	planCommentIdx := -1
	firstTriggerIdx := -1
	movePlanningIdx := map[string]int{}
	triggerIdx := map[string]int{}
	for idx, ev := range lin.timeline {
		switch {
		case ev.kind == "comment" && ev.target == "SAC-500":
			planCommentIdx = idx
		case ev.kind == "move" && ev.detail == "Planning":
			movePlanningIdx[ev.target] = idx
		case ev.kind == "trigger:dev-flow":
			if firstTriggerIdx < 0 {
				firstTriggerIdx = idx
			}
			triggerIdx[ev.target] = idx
		}
	}
	if planCommentIdx < 0 || firstTriggerIdx < 0 || planCommentIdx >= firstTriggerIdx {
		t.Fatalf("Execution Plan comment (idx=%d) must precede first dev-flow trigger (idx=%d); timeline=%+v",
			planCommentIdx, firstTriggerIdx, lin.timeline)
	}
	for _, leafID := range []string{"SAC-501", "SAC-502"} {
		if movePlanningIdx[leafID] >= triggerIdx[leafID] {
			t.Fatalf("leaf %s move to Planning (idx=%d) must precede triggerDevFlow (idx=%d); timeline=%+v",
				leafID, movePlanningIdx[leafID], triggerIdx[leafID], lin.timeline)
		}
	}
	if len(lin.comments) != 1 || !strings.Contains(lin.comments[0].Body, epic.PlanMarker("SAC-500")) {
		t.Fatalf("expected Execution Plan comment with PlanMarker, got %+v", lin.comments)
	}

	// Verify idempotency when PlanMarker comment already exists on root Epic.
	idempState := planState
	if err := postEpicExecutionPlanComment(context.Background(), lin, toEpicSubtree(subtree), &idempState); err != nil {
		t.Fatalf("idempotent postEpicExecutionPlanComment: %v", err)
	}
	if len(lin.comments) != 1 {
		t.Fatalf("expected PlanMarker guard to skip duplicate plan comment, got %d comments", len(lin.comments))
	}
}

func TestEpicLaunchHumanCycleFailClosedAndLivePauseGuards(t *testing.T) {
	t.Run("human cycle escalates to Needs Human with zero VM runs and zero dispatches", func(t *testing.T) {
		rel602 := linear.RelatedIssue{ID: "uuid-sac-602", Identifier: "SAC-602", State: linear.WorkflowState{Name: "Todo", Type: "unstarted"}}
		rel601 := linear.RelatedIssue{ID: "uuid-sac-601", Identifier: "SAC-601", State: linear.WorkflowState{Name: "Todo", Type: "unstarted"}}
		root := makeSubtreeNode("SAC-600", "[Epic] Cyclic Epic", "", "In Progress", "started", "", "hatchery-test", []string{"Epic"}, []string{"SAC-601", "SAC-602"}, nil)
		c1 := makeSubtreeNode("SAC-601", "Slice A", "", "Todo", "unstarted", "SAC-600", "hatchery-test", nil, nil, []linear.RelatedIssue{rel602})
		c2 := makeSubtreeNode("SAC-602", "Slice B", "", "Todo", "unstarted", "SAC-600", "hatchery-test", nil, nil, []linear.RelatedIssue{rel601})

		lin := &fakeEpicLinearClient{
			subtrees: map[string]linear.EpicSubtree{
				"SAC-600": {
					Root:  root,
					Nodes: map[string]linear.EpicSubtreeNode{"SAC-600": root, "SAC-601": c1, "SAC-602": c2},
					Order: []string{"SAC-600", "SAC-601", "SAC-602"},
				},
			},
		}
		sb := &fakeSandboxRunner{}
		dispatched := 0
		rt := devFlowRuntime{
			sandbox: sb,
			linear:  lin,
			prompts: mustTestPrompts(t),
			triggerDevFlow: func(_ context.Context, _ linear.TriggerPayload) (string, error) {
				dispatched++
				return "unexpected", nil
			},
		}

		hctx := &fakeDurableContext{runID: "22222222-2222-2222-2222-222222222222"}
		planState, err := handlePlanEpicDAG(hctx, linear.TriggerPayload{IssueID: "SAC-600", Repo: "sachin/test"}, rt)
		if err != nil {
			t.Fatalf("handlePlanEpicDAG(human cycle): %v", err)
		}
		if !planState.ShortCircuited || !planState.CycleBlocked || planState.FinalState != "Needs Human" {
			t.Fatalf("expected ShortCircuited CycleBlocked Needs Human state, got %+v", planState)
		}
		if len(sb.calls) != 0 {
			t.Fatalf("expected 0 Firecracker VM calls on human cycle, got %d", len(sb.calls))
		}
		if len(lin.moves) != 1 || lin.moves[0].state != "Needs Human" || lin.moves[0].comment.CreateAsUser != epicPlannerPersona {
			t.Fatalf("unexpected Linear escalation moves: %+v", lin.moves)
		}
		if !strings.Contains(lin.moves[0].comment.Body, "`SAC-601` -> `SAC-602` -> `SAC-601`") &&
			!strings.Contains(lin.moves[0].comment.Body, "`SAC-602` -> `SAC-601` -> `SAC-602`") {
			t.Fatalf("cycle report missing cycle path:\n%s", lin.moves[0].comment.Body)
		}

		hctx.parentQueue = []any{planState}
		syncState, err := handleSyncAndDispatchEpic(hctx, linear.TriggerPayload{IssueID: "SAC-600"}, nil, rt)
		if err != nil {
			t.Fatalf("handleSyncAndDispatchEpic(short-circuited): %v", err)
		}
		if !slices.Contains(syncState.Trace, "sync:short-circuited") || dispatched != 0 {
			t.Fatalf("expected short-circuited sync with 0 dispatches, got trace=%v dispatched=%d", syncState.Trace, dispatched)
		}
	})

	t.Run("live cancel or pause during planning halts sync-and-dispatch cleanly", func(t *testing.T) {
		for _, movedState := range []struct {
			initial   string
			refreshed string
			stType    string
		}{
			{initial: "In Progress", refreshed: "Canceled", stType: "canceled"},
			{initial: "In Progress", refreshed: "Paused", stType: "backlog"},
			{initial: "In Progress", refreshed: "Todo", stType: "unstarted"},
			{initial: "Ready", refreshed: "Backlog", stType: "backlog"},
		} {
			root := makeSubtreeNode("SAC-610", "[Epic] Live Cancel", "", movedState.refreshed, movedState.stType, "", "hatchery-test", []string{"Epic"}, []string{"SAC-611"}, nil)
			leaf := makeSubtreeNode("SAC-611", "Task 1", "", "Todo", "unstarted", "SAC-610", "hatchery-test", nil, nil, nil)
			lin := &fakeEpicLinearClient{
				subtrees: map[string]linear.EpicSubtree{
					"SAC-610": {
						Root:  root,
						Nodes: map[string]linear.EpicSubtreeNode{"SAC-610": root, "SAC-611": leaf},
						Order: []string{"SAC-610", "SAC-611"},
					},
				},
			}
			dispatched := 0
			rt := devFlowRuntime{
				linear: lin,
				triggerDevFlow: func(_ context.Context, _ linear.TriggerPayload) (string, error) {
					dispatched++
					return "unexpected", nil
				},
			}
			parentState := epicLaunchState{
				EpicID:           "SAC-610",
				InitialEpicState: movedState.initial,
				Repo:             "sachin/test",
				BaseBranch:       "main",
				Plan: epic.ExecutionPlan{
					EpicID:       "SAC-610",
					NewRelations: []epic.PlannerEdge{{From: "SAC-611", To: "SAC-612", Kind: epic.EdgeLogical}},
				},
			}
			hctx := &fakeDurableContext{parentQueue: []any{parentState}}
			out, err := handleSyncAndDispatchEpic(hctx, linear.TriggerPayload{IssueID: "SAC-610"}, nil, rt)
			if err != nil {
				t.Fatalf("handleSyncAndDispatchEpic(%s->%s): %v", movedState.initial, movedState.refreshed, err)
			}
			if !out.Paused || dispatched != 0 || len(lin.relations) != 0 || len(lin.comments) != 0 {
				t.Fatalf("expected zero side effects when epic moved %s->%s, got out=%+v relations=%d comments=%d",
					movedState.initial, movedState.refreshed, out, len(lin.relations), len(lin.comments))
			}
		}
	})
}

func TestEpicLaunchBugOnlyAndPlannerManualOpsDispatch(t *testing.T) {
	t.Setenv("HATCHERY_MODELS_FILE", "")

	root := makeSubtreeNode("SAC-620", "[Epic] Bug & Ops Sweep", "", "In Progress", "started", "", "hatchery-test", []string{"Epic"}, []string{"SAC-621", "SAC-622"}, nil)
	bug1 := makeSubtreeNode("SAC-621", "Fix race in cache", "", "Todo", "unstarted", "SAC-620", "hatchery-test", []string{"Bug"}, nil, nil)
	ops2 := makeSubtreeNode("SAC-622", "Rotate DNS record in Cloudflare", "", "Ready", "unstarted", "SAC-620", "hatchery-test", nil, nil, nil)

	lin := &fakeEpicLinearClient{
		subtrees: map[string]linear.EpicSubtree{
			"SAC-620": {
				Root:  root,
				Nodes: map[string]linear.EpicSubtreeNode{"SAC-620": root, "SAC-621": bug1, "SAC-622": ops2},
				Order: []string{"SAC-620", "SAC-621", "SAC-622"},
			},
		},
	}

	verdict := epic.PlannerOutput{
		Summary: "Bug-only code work plus manual DNS rotation.",
		Leaves: []epic.PlannerLeaf{
			{IssueID: "SAC-621", Mode: epic.ModeBugFlow, ScopeBoundary: "Owns internal/cache/**."},
			{IssueID: "SAC-622", Mode: epic.ModeManualOps, ScopeBoundary: "External Cloudflare DNS console."},
		},
	}
	sb := &fakeSandboxRunner{
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			if call.stage == "plan-epic-dag" {
				return microvm.Result{ID: "job-plan", State: "completed", Stdout: buildTestAgyResultStdout(t, verdict)}, nil
			}
			return microvm.Result{ID: "job-" + call.stage, State: "completed"}, nil
		},
	}

	var bugTriggers []linear.TriggerPayload
	rt := devFlowRuntime{
		sandbox: sb,
		linear:  lin,
		prompts: mustTestPrompts(t),
		triggerBugFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
			bugTriggers = append(bugTriggers, payload)
			return "run-bug-" + strings.ToLower(payload.IssueID), nil
		},
	}

	in := linear.TriggerPayload{
		IssueID:      "SAC-620",
		GitRemote:    "https://github.com/sachin/test.git",
		GitProvider:  "github",
		Repo:         "sachin/test",
		WaitForHuman: true,
	}
	hctx := &fakeDurableContext{}
	planState, err := handlePlanEpicDAG(hctx, in, rt)
	if err != nil {
		t.Fatalf("handlePlanEpicDAG: %v", err)
	}
	hctx.parentQueue = []any{planState}
	syncState, err := handleSyncAndDispatchEpic(hctx, in, nil, rt)
	if err != nil {
		t.Fatalf("handleSyncAndDispatchEpic: %v", err)
	}
	if len(bugTriggers) != 1 || bugTriggers[0].IssueID != "SAC-621" || bugTriggers[0].AutoMerge == nil || !*bugTriggers[0].AutoMerge {
		t.Fatalf("expected bug-flow trigger with AutoMerge=true for SAC-621, got %+v", bugTriggers)
	}
	if len(syncState.Dispatched) != 2 {
		t.Fatalf("expected 2 dispatched items (bug_flow + manual_ops), got %+v", syncState.Dispatched)
	}

	var sawBugInProgress, sawOpsNeedsHuman bool
	for _, mv := range lin.moves {
		if mv.issueID == "SAC-621" && mv.state == "In Progress" {
			sawBugInProgress = true
		}
		if mv.issueID == "SAC-622" && mv.state == "Needs Human" && strings.Contains(mv.comment.Body, "Action Checklist") {
			sawOpsNeedsHuman = true
		}
	}
	if !sawBugInProgress || !sawOpsNeedsHuman {
		t.Fatalf("expected SAC-621->In Progress and SAC-622->Needs Human, moves=%+v", lin.moves)
	}
}

func TestEpicReconcileWavesBatchedBugTestingFeatureRollupAndCompletion(t *testing.T) {
	projects := map[string]linear.ProjectConfig{
		"hatchery-test": {
			GitProvider: "forgejo",
			GitRemote:   "https://forgejo.local/sachin/hatchery-test.git",
			VMGitRemote: "http://10.200.0.1:8098/sachin/hatchery-test.git",
			Repo:        "sachin/hatchery-test",
			BaseBranch:  "main",
		},
	}

	t.Run("Wave-2 dev-flow dispatch then batched post-feature Bug Testing verification", func(t *testing.T) {
		doneRef1 := linear.RelatedIssue{ID: "uuid-sac-501", Identifier: "SAC-501", State: linear.WorkflowState{Name: "Done", Type: "completed"}}
		root := makeSubtreeNode("SAC-500", "[Epic] Auth", "", "In Progress", "started", "", "hatchery-test", []string{"Epic"}, []string{"SAC-501", "SAC-502", "SAC-503", "SAC-504"}, nil)
		f1 := makeSubtreeNode("SAC-501", "Slice 1", "", "Done", "completed", "SAC-500", "hatchery-test", nil, nil, nil)
		f2 := makeSubtreeNode("SAC-502", "Slice 2", "", "Todo", "unstarted", "SAC-500", "hatchery-test", nil, nil, []linear.RelatedIssue{doneRef1})
		f2Ref := linear.RelatedIssue{ID: "uuid-sac-502", Identifier: "SAC-502", State: linear.WorkflowState{Name: "Todo", Type: "unstarted"}}
		b1 := makeSubtreeNode("SAC-503", "Bug A", "", "Todo", "unstarted", "SAC-500", "hatchery-test", []string{"Bug"}, nil, []linear.RelatedIssue{f2Ref})
		b2 := makeSubtreeNode("SAC-504", "Bug B", "", "Ready", "unstarted", "SAC-500", "hatchery-test", []string{"Bug"}, nil, []linear.RelatedIssue{f2Ref})

		lin := &fakeEpicLinearClient{
			subtrees: map[string]linear.EpicSubtree{
				"SAC-500": {
					Root:  root,
					Nodes: map[string]linear.EpicSubtreeNode{"SAC-500": root, "SAC-501": f1, "SAC-502": f2, "SAC-503": b1, "SAC-504": b2},
					Order: []string{"SAC-500", "SAC-501", "SAC-502", "SAC-503", "SAC-504"},
				},
			},
		}

		var devCalls []linear.TriggerPayload
		var expCalls []exploratoryFlowInput
		rt := devFlowRuntime{
			linear:   lin,
			projects: projects,
			triggerDevFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
				devCalls = append(devCalls, payload)
				return "run-dev-502", nil
			},
			triggerExploratoryFlow: func(_ context.Context, payload exploratoryFlowInput) (string, error) {
				expCalls = append(expCalls, payload)
				lin.timeline = append(lin.timeline, recordedTimelineEvent{
					kind:   "trigger:exploratory",
					target: strings.Join(payload.Projects, ","),
				})
				return "run-exp-batch-1", nil
			},
		}

		// Pass 1: SAC-502 unblocks and dispatches dev-flow; Bugs SAC-503 & SAC-504 wait for SAC-502.
		st1, err := handleEpicReconcile(&fakeDurableContext{}, linear.EpicReconcilePayload{
			EpicID:  "SAC-500",
			Trigger: "conclude:SAC-501",
			Repo:    "sachin/hatchery-test",
		}, rt)
		if err != nil {
			t.Fatalf("handleEpicReconcile pass 1: %v", err)
		}
		if len(devCalls) != 1 || devCalls[0].IssueID != "SAC-502" || len(expCalls) != 0 || st1.Completed {
			t.Fatalf("unexpected pass 1 result: dev=%+v exp=%+v state=%+v", devCalls, expCalls, st1)
		}

		// Pass 2: SAC-502 is now Done -> Bugs SAC-503 and SAC-504 BOTH move to Testing, then 1 batched exploratory-flow fires!
		f2.Issue.State = linear.WorkflowState{Name: "Done", Type: "completed"}
		doneRef2 := linear.RelatedIssue{ID: "uuid-sac-502", Identifier: "SAC-502", State: linear.WorkflowState{Name: "Done", Type: "completed"}}
		b1.BlockedBy = []linear.RelatedIssue{doneRef2}
		b2.BlockedBy = []linear.RelatedIssue{doneRef2}
		lin.subtrees["SAC-500"] = linear.EpicSubtree{
			Root:  root,
			Nodes: map[string]linear.EpicSubtreeNode{"SAC-500": root, "SAC-501": f1, "SAC-502": f2, "SAC-503": b1, "SAC-504": b2},
			Order: []string{"SAC-500", "SAC-501", "SAC-502", "SAC-503", "SAC-504"},
		}
		lin.timeline = nil

		st2, err := handleEpicReconcile(&fakeDurableContext{}, linear.EpicReconcilePayload{
			EpicID:  "SAC-500",
			Trigger: "conclude:SAC-502",
			Repo:    "sachin/hatchery-test",
		}, rt)
		if err != nil {
			t.Fatalf("handleEpicReconcile pass 2: %v", err)
		}
		if len(expCalls) != 1 || !expCalls[0].SkipExplore || !slices.Equal(expCalls[0].Projects, []string{"hatchery-test"}) {
			t.Fatalf("expected 1 batched SkipExplore=true exploratory-flow call, got %+v", expCalls)
		}
		if len(st2.Dispatched) != 2 || st2.Dispatched[0].RunID != "run-exp-batch-1" || st2.Dispatched[1].RunID != "run-exp-batch-1" {
			t.Fatalf("expected both Bug dispatches to share batched RunID, got %+v", st2.Dispatched)
		}
		// Verify both Testing moves occurred BEFORE trigger:exploratory!
		if len(lin.timeline) != 3 ||
			lin.timeline[0].detail != "Testing" ||
			lin.timeline[1].detail != "Testing" ||
			lin.timeline[2].kind != "trigger:exploratory" {
			t.Fatalf("expected [move SAC-503 Testing, move SAC-504 Testing, trigger:exploratory], got %+v", lin.timeline)
		}
	})

	t.Run("2-level Feature rollup, manual_ops escalation, root Epic completion with idempotent marker, and paused no-op", func(t *testing.T) {
		root := makeSubtreeNode("SAC-700", "[Epic] Platform Upgrade", "", "In Progress", "started", "", "hatchery-test", []string{"Epic"}, []string{"SAC-710", "SAC-720"}, nil)
		feat1 := makeSubtreeNode("SAC-710", "Feature: Storage", "", "In Progress", "started", "SAC-700", "hatchery-test", nil, []string{"SAC-711"}, nil)
		task1 := makeSubtreeNode("SAC-711", "Add migration", "", "Done", "completed", "SAC-710", "hatchery-test", nil, nil, nil)
		feat1DoneRef := linear.RelatedIssue{ID: "uuid-sac-711", Identifier: "SAC-711", State: linear.WorkflowState{Name: "Done", Type: "completed"}}
		feat2 := makeSubtreeNode("SAC-720", "Feature: Cutover", "", "Todo", "unstarted", "SAC-700", "hatchery-test", nil, []string{"SAC-721"}, nil)
		ops1 := makeSubtreeNode("SAC-721", "[Ops] Provision production KMS key", "", "Todo", "unstarted", "SAC-720", "hatchery-test", []string{"Ops"}, nil, []linear.RelatedIssue{feat1DoneRef})

		lin := &fakeEpicLinearClient{
			epicRoots: map[string]*linear.Issue{
				"SAC-710": &root.Issue,
			},
			subtrees: map[string]linear.EpicSubtree{
				"SAC-700": {
					Root: root,
					Nodes: map[string]linear.EpicSubtreeNode{
						"SAC-700": root,
						"SAC-710": feat1,
						"SAC-711": task1,
						"SAC-720": feat2,
						"SAC-721": ops1,
					},
					Order: []string{"SAC-700", "SAC-710", "SAC-711", "SAC-720", "SAC-721"},
				},
			},
		}
		rt := devFlowRuntime{linear: lin, projects: projects}

		// Pass mid-level Feature SAC-710; ResolveEpicRoot promotes reconciliation to active top-level Epic SAC-700!
		st1, err := handleEpicReconcile(&fakeDurableContext{}, linear.EpicReconcilePayload{
			EpicID:  "SAC-710",
			Trigger: "conclude:SAC-711",
		}, rt)
		if err != nil {
			t.Fatalf("handleEpicReconcile(2-level step 1): %v", err)
		}
		if st1.EpicID != "SAC-700" || st1.Completed {
			t.Fatalf("expected promoted EpicID=SAC-700 (not yet completed), got %+v", st1)
		}
		var rolledUp710, escalated721 bool
		for _, mv := range lin.moves {
			if mv.issueID == "SAC-710" && mv.state == "Done" {
				rolledUp710 = true
			}
			if mv.issueID == "SAC-721" && mv.state == "Needs Human" {
				escalated721 = true
			}
		}
		if !rolledUp710 || !escalated721 {
			t.Fatalf("expected SAC-710->Done rollup and SAC-721->Needs Human escalation, moves=%+v", lin.moves)
		}

		// Human completes [Ops] SAC-721 -> Feature SAC-720 rolls up to Done AND Epic SAC-700 completes to Done!
		feat1.Issue.State = linear.WorkflowState{Name: "Done", Type: "completed"}
		ops1.Issue.State = linear.WorkflowState{Name: "Done", Type: "completed"}
		lin.subtrees["SAC-700"] = linear.EpicSubtree{
			Root: root,
			Nodes: map[string]linear.EpicSubtreeNode{
				"SAC-700": root,
				"SAC-710": feat1,
				"SAC-711": task1,
				"SAC-720": feat2,
				"SAC-721": ops1,
			},
			Order: []string{"SAC-700", "SAC-710", "SAC-711", "SAC-720", "SAC-721"},
		}
		lin.moves = nil

		st2, err := handleEpicReconcile(&fakeDurableContext{}, linear.EpicReconcilePayload{
			EpicID:  "SAC-700",
			Trigger: "webhook:SAC-721",
		}, rt)
		if err != nil {
			t.Fatalf("handleEpicReconcile(completion): %v", err)
		}
		if !st2.Completed || st2.EpicState != "Done" {
			t.Fatalf("expected Epic completion to Done, got %+v", st2)
		}
		if len(lin.comments) != 1 || !strings.Contains(lin.comments[0].Body, epic.DoneMarker("SAC-700")) {
			t.Fatalf("expected Completion Rollup comment with DoneMarker, got %+v", lin.comments)
		}

		// Re-run completion when DoneMarker comment already exists -> zero duplicate rollup comment!
		st3, err := handleEpicReconcile(&fakeDurableContext{}, linear.EpicReconcilePayload{
			EpicID:  "SAC-700",
			Trigger: "retry:SAC-700",
		}, rt)
		if err != nil || !st3.Completed {
			t.Fatalf("handleEpicReconcile(idempotent retry) = (%+v, %v)", st3, err)
		}
		if len(lin.comments) != 1 {
			t.Fatalf("expected DoneMarker idempotency to prevent duplicate rollup comment, got %d comments", len(lin.comments))
		}

		// Paused Epic container -> no-op with Paused=true!
		pausedRoot := root
		pausedRoot.Issue.State = linear.WorkflowState{Name: "Paused", Type: "backlog"}
		unstartedTask := makeSubtreeNode("SAC-711", "Add migration", "", "Todo", "unstarted", "SAC-710", "hatchery-test", nil, nil, nil)
		lin.subtrees["SAC-700"] = linear.EpicSubtree{
			Root:  pausedRoot,
			Nodes: map[string]linear.EpicSubtreeNode{"SAC-700": pausedRoot, "SAC-710": feat1, "SAC-711": unstartedTask},
			Order: []string{"SAC-700", "SAC-710", "SAC-711"},
		}
		lin.moves = nil
		pausedState, err := handleEpicReconcile(&fakeDurableContext{}, linear.EpicReconcilePayload{EpicID: "SAC-700"}, rt)
		if err != nil {
			t.Fatalf("handleEpicReconcile(paused): %v", err)
		}
		if !pausedState.Paused || len(pausedState.Dispatched) != 0 || len(lin.moves) != 0 {
			t.Fatalf("expected paused reconcile no-op, got state=%+v moves=%+v", pausedState, lin.moves)
		}
	})

	t.Run("partial-subtree Feature launch under unstarted parent Epic stays scoped to Feature", func(t *testing.T) {
		unstartedParentEpic := linear.Issue{
			ID:         "uuid-sac-800",
			Identifier: "SAC-800",
			Title:      "[Epic] Unstarted Umbrella",
			State:      linear.WorkflowState{Name: "Backlog", Type: "backlog"},
			ChildCount: 2,
		}
		activeFeature := makeSubtreeNode("SAC-810", "Feature: Partial Subtree", "", "In Progress", "started", "SAC-800", "hatchery-test", nil, []string{"SAC-811"}, nil)
		readyLeaf := makeSubtreeNode("SAC-811", "Implement slice", "", "Todo", "unstarted", "SAC-810", "hatchery-test", nil, nil, nil)

		lin := &fakeEpicLinearClient{
			epicRoots: map[string]*linear.Issue{
				"SAC-810": &unstartedParentEpic,
			},
			subtrees: map[string]linear.EpicSubtree{
				"SAC-810": {
					Root:  activeFeature,
					Nodes: map[string]linear.EpicSubtreeNode{"SAC-810": activeFeature, "SAC-811": readyLeaf},
					Order: []string{"SAC-810", "SAC-811"},
				},
			},
		}
		var devDispatched []string
		rt := devFlowRuntime{
			linear:   lin,
			projects: projects,
			triggerDevFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
				devDispatched = append(devDispatched, payload.IssueID)
				return "run-811", nil
			},
		}
		st, err := handleEpicReconcile(&fakeDurableContext{}, linear.EpicReconcilePayload{EpicID: "SAC-810"}, rt)
		if err != nil {
			t.Fatalf("handleEpicReconcile(partial feature): %v", err)
		}
		if st.Paused || st.EpicID != "SAC-810" || !slices.Equal(devDispatched, []string{"SAC-811"}) {
			t.Fatalf("expected active partial feature SAC-810 to dispatch SAC-811, got state=%+v dispatched=%v", st, devDispatched)
		}
	})
}

func TestEpicLifecycleHooksAndBestEffortResilience(t *testing.T) {
	activeEpic := linear.Issue{
		ID:         "uuid-sac-900",
		Identifier: "SAC-900",
		Title:      "[Epic] Active Epic",
		State:      linear.WorkflowState{Name: "In Progress", Type: "started"},
		Project:    &linear.Project{ID: "p-1", Name: "hatchery-test"},
		ChildCount: 3,
	}
	otherEpic := linear.Issue{
		ID:         "uuid-sac-950",
		Identifier: "SAC-950",
		Title:      "[Epic] Downstream Epic",
		State:      linear.WorkflowState{Name: "In Progress", Type: "started"},
		Project:    &linear.Project{ID: "p-1", Name: "hatchery-test"},
		ChildCount: 2,
	}
	projects := map[string]linear.ProjectConfig{
		"hatchery-test": {
			Repo:       "sachin/hatchery-test",
			BaseBranch: "main",
		},
	}

	t.Run("dev-flow handleConclude triggers epic-reconcile for own Epic and outbound blocked Epic, and tolerates errors", func(t *testing.T) {
		lin := &fakeEpicLinearClient{
			epicRoots: map[string]*linear.Issue{
				"SAC-901": &activeEpic,
				"SAC-951": &otherEpic,
			},
			issuesByID: map[string]linear.Issue{
				"SAC-901": {
					ID:         "uuid-sac-901",
					Identifier: "SAC-901",
					Blocks: []linear.RelatedIssue{
						{ID: "uuid-sac-951", Identifier: "SAC-951"},
					},
				},
			},
		}
		var recPayloads []linear.EpicReconcilePayload
		rt := devFlowRuntime{
			linear:   lin,
			projects: projects,
			triggerEpicReconcile: func(_ context.Context, payload linear.EpicReconcilePayload) (string, error) {
				recPayloads = append(recPayloads, payload)
				return "run-rec", nil
			},
		}
		hctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:    "SAC-901",
				Title:      "Leaf feature",
				Repo:       "sachin/hatchery-test",
				BaseBranch: "main",
				Trace:      []string{"linear:Concluding"},
			},
		}
		concluded, err := handleConclude(hctx, devFlowInput{}, nil, rt)
		if err != nil || concluded.FinalState != "Done" {
			t.Fatalf("handleConclude = (%+v, %v)", concluded, err)
		}
		if len(recPayloads) != 2 || recPayloads[0].EpicID != "SAC-900" || recPayloads[1].EpicID != "SAC-950" {
			t.Fatalf("expected epic-reconcile for SAC-900 and SAC-950, got %+v", recPayloads)
		}
		if recPayloads[0].Trigger != "conclude:SAC-901" || !slices.Equal(recPayloads[1].BlockedIDs, []string{"SAC-951"}) {
			t.Fatalf("unexpected reconcile payloads: %+v", recPayloads)
		}

		// Best-effort resilience: triggerEpicReconcile failure MUST NOT fail handleConclude!
		rt.triggerEpicReconcile = func(_ context.Context, _ linear.EpicReconcilePayload) (string, error) {
			return "", errors.New("simulated Hatchet trigger timeout")
		}
		hctx2 := &fakeDurableContext{parentState: hctx.parentState}
		if _, err := handleConclude(hctx2, devFlowInput{}, nil, rt); err != nil {
			t.Fatalf("handleConclude must succeed even when best-effort reconcile trigger fails: %v", err)
		}

		// SkipLinear=true skips reconcile trigger completely.
		calledOnSkip := false
		rt.triggerEpicReconcile = func(_ context.Context, _ linear.EpicReconcilePayload) (string, error) {
			calledOnSkip = true
			return "", nil
		}
		skipState := hctx.parentState
		skipState.SkipLinear = true
		if _, err := handleConclude(&fakeDurableContext{parentState: skipState}, devFlowInput{SkipLinear: true}, nil, rt); err != nil {
			t.Fatalf("handleConclude(SkipLinear): %v", err)
		}
		if calledOnSkip {
			t.Fatal("expected SkipLinear=true to skip epic-reconcile trigger")
		}
	})

	t.Run("exploratory-flow applySingleVerifyVerdict triggers epic-reconcile on verified Epic bug", func(t *testing.T) {
		lin := &fakeEpicLinearClient{
			epicRoots: map[string]*linear.Issue{
				"SAC-904": &activeEpic,
			},
			issuesByID: map[string]linear.Issue{
				"SAC-904": {ID: "uuid-sac-904", Identifier: "SAC-904"},
			},
		}
		var recPayloads []linear.EpicReconcilePayload
		rt := devFlowRuntime{
			linear:   lin,
			projects: projects,
			triggerEpicReconcile: func(_ context.Context, payload linear.EpicReconcilePayload) (string, error) {
				recPayloads = append(recPayloads, payload)
				return "run-rec-verify", nil
			},
		}
		sel := selectedExploratoryProject{
			Name:   "hatchery-test",
			Config: projects["hatchery-test"],
		}
		projState := exploratoryProjectState{Project: "hatchery-test", Repo: "sachin/hatchery-test", BaseBranch: "main", HeadSHA: "deadbeef"}
		var trace []string
		item := verifyIssueContext{
			issueKey: "sac-904",
			issueID:  "SAC-904",
			issue:    linear.Issue{ID: "uuid-sac-904", Identifier: "SAC-904"},
		}
		verdict := bugVerifyResult{IssueID: "SAC-904", Status: "verified", Summary: "Fixed by auth refactor", Evidence: "PASS"}

		if err := applySingleVerifyVerdict(&fakeDurableContext{}, rt, exploratoryFlowInput{}, sel, item, verdict, &projState, &trace); err != nil {
			t.Fatalf("applySingleVerifyVerdict: %v", err)
		}
		if len(recPayloads) != 1 || recPayloads[0].EpicID != "SAC-900" || recPayloads[0].Trigger != "verify:SAC-904" {
			t.Fatalf("expected epic-reconcile trigger from verify-testing, got %+v", recPayloads)
		}

		// DryRun=true must NOT trigger epic-reconcile.
		recPayloads = nil
		if err := applySingleVerifyVerdict(&fakeDurableContext{}, rt, exploratoryFlowInput{DryRun: true}, sel, item, verdict, &projState, &trace); err != nil {
			t.Fatalf("applySingleVerifyVerdict(DryRun): %v", err)
		}
		if len(recPayloads) != 0 {
			t.Fatalf("expected 0 reconcile triggers on DryRun, got %+v", recPayloads)
		}
	})

	t.Run("bug-flow handleBugConclude triggers immediate SkipExplore:true exploratory-flow for active Epic bugs", func(t *testing.T) {
		pausedEpic := activeEpic
		pausedEpic.Identifier = "SAC-999"
		pausedEpic.State = linear.WorkflowState{Name: "Paused", Type: "backlog"}

		lin := &fakeEpicLinearClient{
			epicRoots: map[string]*linear.Issue{
				"SAC-905": &activeEpic,
				"SAC-906": &pausedEpic,
			},
		}
		var expPayloads []exploratoryFlowInput
		rt := devFlowRuntime{
			linear:   lin,
			projects: projects,
			triggerExploratoryFlow: func(_ context.Context, payload exploratoryFlowInput) (string, error) {
				expPayloads = append(expPayloads, payload)
				return "run-exp-immediate", nil
			},
		}

		hctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:    "SAC-905",
				Title:      "Epic bug fixed by bug-flow",
				Repo:       "sachin/hatchery-test",
				BaseBranch: "main",
			},
		}
		out, err := handleBugConclude(hctx, devFlowInput{}, nil, rt)
		if err != nil || out.FinalState != "Testing" {
			t.Fatalf("handleBugConclude = (%+v, %v)", out, err)
		}
		if len(expPayloads) != 1 || !expPayloads[0].SkipExplore || !slices.Equal(expPayloads[0].Projects, []string{"hatchery-test"}) {
			t.Fatalf("expected immediate SkipExplore=true exploratory-flow trigger, got %+v", expPayloads)
		}

		// Paused Epic bug does NOT trigger exploratory-flow.
		expPayloads = nil
		hctxPaused := &fakeDurableContext{
			parentState: devFlowState{
				IssueID: "SAC-906",
				Repo:    "sachin/hatchery-test",
			},
		}
		if _, err := handleBugConclude(hctxPaused, devFlowInput{}, nil, rt); err != nil {
			t.Fatalf("handleBugConclude(paused epic): %v", err)
		}
		if len(expPayloads) != 0 {
			t.Fatalf("expected 0 exploratory triggers when epic is paused, got %+v", expPayloads)
		}

		// Trigger error is best-effort and never fails handleBugConclude!
		rt.triggerExploratoryFlow = func(_ context.Context, _ exploratoryFlowInput) (string, error) {
			return "", errors.New("simulated exploratory trigger error")
		}
		if _, err := handleBugConclude(&fakeDurableContext{parentState: hctx.parentState}, devFlowInput{}, nil, rt); err != nil {
			t.Fatalf("handleBugConclude must not fail on best-effort exploratory trigger error: %v", err)
		}
	})
}

func TestEpicValidationChunkedContextAndBlockedIDRootResolution(t *testing.T) {
	t.Setenv("HATCHERY_MODELS_FILE", "")

	// Validation error paths.
	if _, err := handlePlanEpicDAG(&fakeDurableContext{}, linear.TriggerPayload{}, devFlowRuntime{}); err == nil {
		t.Fatal("expected error when issue_id is empty")
	}
	if _, err := handleEpicReconcile(&fakeDurableContext{}, linear.EpicReconcilePayload{}, devFlowRuntime{linear: &fakeEpicLinearClient{}}); err == nil {
		t.Fatal("expected error when epic_id and blocked_ids are empty")
	}

	// BlockedIDs fallback root resolution in epic-reconcile.
	activeEpic := makeSubtreeNode("SAC-980", "[Epic] Unblocked via external blocker", "", "In Progress", "started", "", "hatchery-test", []string{"Epic"}, []string{"SAC-981"}, nil)
	leaf := makeSubtreeNode("SAC-981", "Slice 1", "", "Done", "completed", "SAC-980", "hatchery-test", nil, nil, nil)
	lin := &fakeEpicLinearClient{
		epicRoots: map[string]*linear.Issue{"SAC-981": &activeEpic.Issue},
		subtrees: map[string]linear.EpicSubtree{
			"SAC-980": {
				Root:  activeEpic,
				Nodes: map[string]linear.EpicSubtreeNode{"SAC-980": activeEpic, "SAC-981": leaf},
				Order: []string{"SAC-980", "SAC-981"},
			},
		},
	}
	recState, err := handleEpicReconcile(&fakeDurableContext{}, linear.EpicReconcilePayload{
		BlockedIDs: []string{"SAC-981"},
		Trigger:    "webhook:EXT-1",
	}, devFlowRuntime{linear: lin})
	if err != nil || !recState.Completed || recState.EpicID != "SAC-980" {
		t.Fatalf("expected BlockedIDs fallback to resolve and complete SAC-980, got (%+v, %v)", recState, err)
	}

	// Chunked >96 KiB context bundle materialization + custom Linux Dockerfile EnsureImage.
	nodes := map[string]linear.EpicSubtreeNode{}
	order := []string{"SAC-990"}
	childIDs := make([]string, 0, 20)
	for i := 1; i <= 20; i++ {
		cid := cmp.Or(fmt.Sprintf("SAC-%d", 990+i), "")
		childIDs = append(childIDs, cid)
		order = append(order, cid)
		// Distinct pseudo-random-ish text per node so gzip output exceeds 96 KiB base64.
		var bigDesc strings.Builder
		for line := range 220 {
			fmt.Fprintf(&bigDesc, "Slice %s line %d unique-payload-%d-%x acceptance specification details.\n", cid, line, i*997+line*31, (i+1)*(line+7919))
		}
		nodes[cid] = makeSubtreeNode(cid, "Child "+cid, bigDesc.String(), "Done", "completed", "SAC-990", "hatchery-test", nil, nil, nil)
	}
	bigRoot := makeSubtreeNode("SAC-990", "[Epic] Large Subtree", "Root epic description", "In Progress", "started", "", "hatchery-test", []string{"Epic"}, childIDs, nil)
	nodes["SAC-990"] = bigRoot

	linChunk := &fakeEpicLinearClient{
		subtrees: map[string]linear.EpicSubtree{
			"SAC-990": {Root: bigRoot, Nodes: nodes, Order: order},
		},
	}
	materializeCalls := 0
	sbChunk := &fakeSandboxRunner{
		ensureFn: func(_, _, _ string) (string, error) {
			return "images/test-custom.ext4", nil
		},
		runFn: func(call recordedSandboxCall) (microvm.Result, error) {
			if call.stage == "materialize-epic-context" {
				materializeCalls++
			}
			if call.stage == "plan-epic-dag" {
				if call.req.Image != "images/test-custom.ext4" {
					t.Fatalf("expected custom rootfs image on plan-epic-dag, got %q", call.req.Image)
				}
				return microvm.Result{
					ID:     "job-plan-big",
					State:  "completed",
					Stdout: buildTestAgyResultStdout(t, epic.PlannerOutput{Summary: "All slices already completed."}),
				}, nil
			}
			return microvm.Result{ID: fmt.Sprintf("job-%s-%d", call.stage, call.cycle), State: "completed"}, nil
		},
	}
	rtChunk := devFlowRuntime{
		sandbox: sbChunk,
		linear:  linChunk,
		prompts: mustTestPrompts(t),
	}
	bigPlan, err := handlePlanEpicDAG(&fakeDurableContext{}, linear.TriggerPayload{
		IssueID:    "SAC-990",
		GitRemote:  "https://forgejo.local/sachin/test.git",
		Repo:       "sachin/test",
		Dockerfile: ".hatchery/Dockerfile",
	}, rtChunk)
	if err != nil {
		t.Fatalf("handlePlanEpicDAG(chunked+dockerfile): %v", err)
	}
	if len(sbChunk.ensureCalls) != 1 || bigPlan.RootfsImage != "images/test-custom.ext4" || materializeCalls < 1 {
		t.Fatalf("expected EnsureImage + materialize calls, got ensure=%d image=%q materializeCalls=%d",
			len(sbChunk.ensureCalls), bigPlan.RootfsImage, materializeCalls)
	}
}

func TestEpicHelperEdgeAndErrorPaths(t *testing.T) {
	t.Setenv("HATCHERY_MODELS_FILE", "")

	// 1. 3-chunk materializeEpicContextInFirecrackerChunked (start, append, finish) + error path.
	sb3 := &fakeSandboxRunner{}
	chunkState := epicLaunchState{WorkspaceJobID: "ws-0", RootfsImage: "img.ext4"}
	if err := materializeEpicContextInFirecrackerChunked(&fakeDurableContext{}, devFlowRuntime{sandbox: sb3}, &chunkState, strings.Repeat("QUJD", 20), 28); err != nil {
		t.Fatalf("materializeEpicContextInFirecrackerChunked(3 chunks): %v", err)
	}
	if len(sb3.calls) != 3 {
		t.Fatalf("expected 3 chunked materialize calls, got %d", len(sb3.calls))
	}
	sbFail := &fakeSandboxRunner{
		runFn: func(_ recordedSandboxCall) (microvm.Result, error) {
			return microvm.Result{}, errors.New("disk full")
		},
	}
	if err := materializeEpicContextInFirecracker(&fakeDurableContext{}, devFlowRuntime{sandbox: sbFail}, &chunkState, "QUJD"); err == nil {
		t.Fatal("expected single-chunk materialize error")
	}
	if err := materializeEpicContextInFirecrackerChunked(&fakeDurableContext{}, devFlowRuntime{sandbox: sbFail}, &chunkState, strings.Repeat("QUJD", 20), 28); err == nil {
		t.Fatal("expected multi-chunk materialize error")
	}

	// 2. Context markdown rendering with Feature Container, BlockedBy, Blocks (with and without state), and root fallback.
	featChild := makeSubtreeNode(
		"SAC-961", "Mid Feature", "Feature desc", "In Progress", "started", "SAC-960", "hatchery-test",
		[]string{"Feature"},
		[]string{"SAC-962"},
		[]linear.RelatedIssue{
			{ID: "u1", Identifier: "SAC-959", State: linear.WorkflowState{Name: "Done"}},
			{ID: "u2", Identifier: "SAC-958"},
		},
	)
	featChild.Blocks = []linear.RelatedIssue{{ID: "u3", Identifier: "SAC-963", State: linear.WorkflowState{Name: "Todo"}}}
	leafGrandchild := makeSubtreeNode("SAC-962", "", "", "Todo", "unstarted", "SAC-961", "hatchery-test", nil, nil, nil)
	rootOnly := makeSubtreeNode("SAC-960", "[Epic] Root Only In Struct", "Desc", "In Progress", "started", "", "hatchery-test", []string{"Epic"}, []string{"SAC-961"}, nil)

	partialSub := linear.EpicSubtree{
		Root:  rootOnly,
		Nodes: map[string]linear.EpicSubtreeNode{"SAC-961": featChild, "SAC-962": leafGrandchild},
		Order: []string{"sac-960", "sac-961", "sac-962", "missing-node"},
	}
	converted := toEpicSubtree(partialSub)
	if _, ok := converted.Nodes["SAC-960"]; !ok {
		t.Fatal("expected toEpicSubtree to insert Root when absent from Nodes map")
	}
	ctxFiles := buildEpicSubtreeContextFiles(context.Background(), nil, partialSub)
	if !strings.Contains(string(ctxFiles["SAC-961.md"]), "Feature Container") ||
		!strings.Contains(string(ctxFiles["SAC-961.md"]), "SAC-959 (Done), SAC-958") ||
		!strings.Contains(string(ctxFiles["SAC-961.md"]), "**Blocks:** SAC-963 (Todo)") {
		t.Fatalf("unexpected Feature context markdown:\n%s", string(ctxFiles["SAC-961.md"]))
	}

	// 3. parseAgyEpicPlannerOutput Response fallback, explicit model override, UI design & AutoMerge preservation.
	parsed, err := parseAgyEpicPlannerOutput(agyJSONOutput{
		Response: `{"summary":"fallback response","edges":[],"leaves":[]}`,
	})
	if err != nil || parsed.Summary != "fallback response" {
		t.Fatalf("parseAgyEpicPlannerOutput(Response fallback) = (%+v, %v)", parsed, err)
	}
	explicitMerge := false
	merged := mergeEpicTriggerTemplate(linear.TriggerPayload{
		IssueID:   "SAC-1",
		AutoMerge: &explicitMerge,
		Models:    map[string]string{"epic_planner": "gemini-4-carbon-high"},
		UIDesign:  linear.UIDesignConfig{Enabled: true, Platform: "ios", Provider: "mobbin", MobbinCollections: []string{"c1"}},
	}, linear.ProjectConfig{
		Repo:   "sachin/demo",
		Models: map[string]string{"implementer": "gemini-4-neon-high"},
	}, true)
	devLeafPayload := buildEpicLeafTriggerPayload(merged, epic.IssueNode{Identifier: "SAC-2", Title: "Leaf"}, epic.ReconcileAction{IssueID: "SAC-2"}, false)
	bugLeafPayload := buildEpicLeafTriggerPayload(merged, epic.IssueNode{Identifier: "SAC-3", Title: "Bug"}, epic.ReconcileAction{IssueID: "SAC-3"}, true)
	if devLeafPayload.AutoMerge == nil || *devLeafPayload.AutoMerge || bugLeafPayload.AutoMerge == nil || *bugLeafPayload.AutoMerge {
		t.Fatalf("expected explicit AutoMerge=false preserved, got dev=%v bug=%v", devLeafPayload.AutoMerge, bugLeafPayload.AutoMerge)
	}

	// 4. applyPlannerLeafOverrides ModeBugVerifyAfterFeatures + matchesEpicTriggerState empty.
	overridden := applyPlannerLeafOverrides(
		[]epic.ReconcileAction{{Kind: epic.ActionDispatchBugFlow, IssueID: "SAC-9"}},
		map[string]epic.PlannerLeaf{"SAC-9": {IssueID: "SAC-9", Mode: epic.ModeBugVerifyAfterFeatures}},
	)
	if overridden[0].Kind != epic.ActionVerifyBugInTesting {
		t.Fatalf("expected ModeBugVerifyAfterFeatures override, got %+v", overridden)
	}
	if matchesEpicTriggerState("   ", nil) {
		t.Fatal("blank state must not match trigger states")
	}

	// 5. requireEpicLinearClient, missing sandbox, missing clone URL, parent read error, and dispatch trigger errors.
	if _, err := requireEpicLinearClient(devFlowRuntime{linear: &fakeLinearClient{}}, "test"); err == nil {
		t.Fatal("expected error when linear client does not implement epicLinearClient")
	}
	lin := &fakeEpicLinearClient{
		subtrees: map[string]linear.EpicSubtree{
			"SAC-970": {
				Root:  makeSubtreeNode("SAC-970", "[Epic] Err Test", "", "In Progress", "started", "", "p", []string{"Epic"}, []string{"SAC-971"}, nil),
				Nodes: map[string]linear.EpicSubtreeNode{"SAC-971": makeSubtreeNode("SAC-971", "T1", "", "Todo", "unstarted", "SAC-970", "p", nil, nil, nil)},
				Order: []string{"SAC-970", "SAC-971"},
			},
		},
	}
	if _, err := handlePlanEpicDAG(&fakeDurableContext{}, linear.TriggerPayload{IssueID: "SAC-970"}, devFlowRuntime{linear: lin}); err == nil {
		t.Fatal("expected error when sandbox is nil")
	}
	if _, err := handlePlanEpicDAG(&fakeDurableContext{}, linear.TriggerPayload{IssueID: "SAC-970"}, devFlowRuntime{linear: lin, sandbox: &fakeSandboxRunner{}, prompts: mustTestPrompts(t)}); err == nil {
		t.Fatal("expected error when clone URL is missing")
	}
	if _, err := handleSyncAndDispatchEpic(&fakeDurableContext{parentErr: errors.New("parent boom")}, linear.TriggerPayload{}, nil, devFlowRuntime{}); err == nil {
		t.Fatal("expected parent read error")
	}
	if _, err := handleEpicReconcile(&fakeDurableContext{}, linear.EpicReconcilePayload{EpicID: "SAC-970"}, devFlowRuntime{linear: lin}); err == nil {
		t.Fatal("expected error when triggerDevFlow is nil for ready dev_flow leaf")
	}

	// 6. Lifecycle hooks: standalone blocker directly unblocking an active top-level Epic container + error logging resilience.
	topContainer := linear.Issue{
		ID:         "uuid-sac-975",
		Identifier: "SAC-975",
		Title:      "[Epic] Blocked Top Container",
		State:      linear.WorkflowState{Name: "In Progress", Type: "started"},
		ChildCount: 2,
	}
	hookLin := &fakeEpicLinearClient{
		issuesByID: map[string]linear.Issue{
			"EXT-99":  {ID: "u-ext", Identifier: "EXT-99", Blocks: []linear.RelatedIssue{{ID: "uuid-sac-975", Identifier: "SAC-975"}}},
			"SAC-975": topContainer,
		},
	}
	var reconciledRoots []string
	maybeTriggerEpicReconcileAfterDone(&fakeDurableContext{}, devFlowRuntime{
		linear: hookLin,
		triggerEpicReconcile: func(_ context.Context, payload linear.EpicReconcilePayload) (string, error) {
			reconciledRoots = append(reconciledRoots, payload.EpicID)
			return "run-top", nil
		},
	}, "EXT-99", "sachin/demo", "conclude:EXT-99")
	if !slices.Equal(reconciledRoots, []string{"SAC-975"}) {
		t.Fatalf("expected direct container blocker to reconcile SAC-975, got %v", reconciledRoots)
	}

	// Error & missing-project branches in maybeTriggerEpicBugVerification.
	errLin := &fakeEpicLinearClient{epicRootErr: errors.New("linear transient 502")}
	maybeTriggerEpicBugVerification(&fakeDurableContext{}, devFlowRuntime{
		linear:                 errLin,
		triggerExploratoryFlow: func(_ context.Context, _ exploratoryFlowInput) (string, error) { return "", nil },
	}, "SAC-1", "sachin/unknown")
	noProjEpic := topContainer
	maybeTriggerEpicBugVerification(&fakeDurableContext{}, devFlowRuntime{
		linear:                 &fakeEpicLinearClient{epicRoots: map[string]*linear.Issue{"SAC-1": &noProjEpic}},
		triggerExploratoryFlow: func(_ context.Context, _ exploratoryFlowInput) (string, error) { return "", nil },
	}, "SAC-1", "sachin/unmapped-repo")
}
