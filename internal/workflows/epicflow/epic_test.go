package epicflow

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
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

type recordedTimelineEvent struct {
	kind   string
	target string
	detail string
}

type recordedLinearRelation struct {
	issueID        string
	relatedIssueID string
	relationType   string
}

type fakeEpicLinearClient struct {
	flowtest.FakeLinearClient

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
	if f.GetErr != nil {
		return linear.Issue{}, f.GetErr
	}
	key := strings.ToUpper(strings.TrimSpace(idOrIdentifier))
	if f.issuesByID != nil {
		if iss, ok := f.issuesByID[key]; ok {
			return iss, nil
		}
	}
	return f.FakeLinearClient.GetIssue(ctx, idOrIdentifier)
}

func (f *fakeEpicLinearClient) GetIssueContext(ctx context.Context, idOrIdentifier string) (linear.IssueContext, error) {
	key := strings.ToUpper(strings.TrimSpace(idOrIdentifier))
	if f.contextsByID != nil {
		if ic, ok := f.contextsByID[key]; ok {
			return ic, nil
		}
	}
	return f.FakeLinearClient.GetIssueContext(ctx, idOrIdentifier)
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
	if f.CommentsByIssue == nil {
		f.CommentsByIssue = make(map[string][]linear.Comment)
	}
	key := strings.ToUpper(strings.TrimSpace(input.IssueID))
	created := linear.Comment{
		ID:   fmt.Sprintf("c-%d", len(f.comments)),
		Body: input.Body,
	}
	f.CommentsByIssue[key] = append(f.CommentsByIssue[key], created)
	f.CommentsByIssue[input.IssueID] = f.CommentsByIssue[key]
	f.timeline = append(f.timeline, recordedTimelineEvent{
		kind:   "comment",
		target: key,
		detail: input.CreateAsUser,
	})
	return created, nil
}

func (f *fakeEpicLinearClient) ListIssueComments(_ context.Context, issueIDOrIdentifier string) ([]linear.Comment, error) {
	if f.ListCommentsErr != nil {
		return nil, f.ListCommentsErr
	}
	if f.CommentsByIssue == nil {
		return nil, nil
	}
	key := strings.ToUpper(strings.TrimSpace(issueIDOrIdentifier))
	if items, ok := f.CommentsByIssue[key]; ok {
		return items, nil
	}
	return f.CommentsByIssue[issueIDOrIdentifier], nil
}

func (f *fakeEpicLinearClient) MoveAndComment(ctx context.Context, issueIDOrIdentifier, stateName string, comment linear.CommentInput) error {
	if err := f.FakeLinearClient.MoveAndComment(ctx, issueIDOrIdentifier, stateName, comment); err != nil {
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
	env := workflowrt.AgyStreamResultLine{
		Event: "result",
		Result: &workflowrt.AgyJSONOutput{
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

	client := flowtest.NewTestHatchetClient(t)
	launchWF := RegisterLaunch(client, workflowrt.Runtime{})
	recWF := RegisterReconcile(client, workflowrt.Runtime{})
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

	macSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			t.Fatalf("epic-launch must NEVER invoke macosSandbox, got stage %q", call.Stage)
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

	linuxSB := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "epic-checkout":
				if !slices.Equal(call.Req.Credentials, []string{microvm.CredentialForgejo}) {
					t.Fatalf("epic-checkout credentials = %v, want [forgejo]", call.Req.Credentials)
				}
				if !strings.Contains(call.Req.Command, "http://10.200.0.1:8098/sachin/polestr.git") {
					t.Fatalf("expected Linux VMGitRemote in epic-checkout command, got:\n%s", call.Req.Command)
				}
				return microvm.Result{ID: "job-epic-checkout-1", State: "completed", Stdout: "HEAD_SHA=abc1234\n"}, nil
			case "materialize-epic-context":
				if len(call.Req.Credentials) != 0 {
					t.Fatalf("materialize-epic-context must run with zero credentials, got %v", call.Req.Credentials)
				}
				entries := decodeMaterializedTarEntries(t, call.Req.Command)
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
				if !slices.Equal(call.Req.Credentials, []string{microvm.CredentialAgy}) {
					t.Fatalf("plan-epic-dag must have ONLY agy credential (zero git/linear tokens), got %v", call.Req.Credentials)
				}
				if call.Req.ResumeFrom != "job-epic-ctx-1" {
					t.Fatalf("plan-epic-dag ResumeFrom = %q, want job-epic-ctx-1", call.Req.ResumeFrom)
				}
				return microvm.Result{
					ID:     "job-epic-plan-1",
					State:  "completed",
					Stdout: buildTestAgyResultStdout(t, plannerVerdict),
				}, nil
			default:
				t.Fatalf("unexpected sandbox stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	var devTriggers []linear.TriggerPayload
	rt := workflowrt.Runtime{
		Sandbox:      linuxSB,
		MacOSSandbox: macSB,
		Linear:       lin,
		Prompts:      flowtest.MustTestPrompts(t),
		Projects: map[string]linear.ProjectConfig{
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
		TriggerDevFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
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

	hctx := &flowtest.FakeDurableContext{RunID: "11111111-1111-1111-1111-111111111111"}
	planState, err := handlePlanEpicDAG(hctx, triggerIn, rt)
	if err != nil {
		t.Fatalf("handlePlanEpicDAG: %v", err)
	}
	if planState.HeadSHA != "abc1234" || len(planState.Plan.NewRelations) != 2 {
		t.Fatalf("unexpected planState: head=%q relations=%+v", planState.HeadSHA, planState.Plan.NewRelations)
	}

	hctx.ParentQueue = []any{planState}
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
		sb := &flowtest.FakeSandboxRunner{}
		dispatched := 0
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  lin,
			Prompts: flowtest.MustTestPrompts(t),
			TriggerDevFlow: func(_ context.Context, _ linear.TriggerPayload) (string, error) {
				dispatched++
				return "unexpected", nil
			},
		}

		hctx := &flowtest.FakeDurableContext{RunID: "22222222-2222-2222-2222-222222222222"}
		planState, err := handlePlanEpicDAG(hctx, linear.TriggerPayload{IssueID: "SAC-600", Repo: "sachin/test"}, rt)
		if err != nil {
			t.Fatalf("handlePlanEpicDAG(human cycle): %v", err)
		}
		if !planState.ShortCircuited || !planState.CycleBlocked || planState.FinalState != "Needs Human" {
			t.Fatalf("expected ShortCircuited CycleBlocked Needs Human state, got %+v", planState)
		}
		if len(sb.Calls) != 0 {
			t.Fatalf("expected 0 Firecracker VM calls on human cycle, got %d", len(sb.Calls))
		}
		if len(lin.Moves) != 1 || lin.Moves[0].State != "Needs Human" || lin.Moves[0].Comment.CreateAsUser != epicPlannerPersona {
			t.Fatalf("unexpected Linear escalation moves: %+v", lin.Moves)
		}
		if !strings.Contains(lin.Moves[0].Comment.Body, "`SAC-601` -> `SAC-602` -> `SAC-601`") &&
			!strings.Contains(lin.Moves[0].Comment.Body, "`SAC-602` -> `SAC-601` -> `SAC-602`") {
			t.Fatalf("cycle report missing cycle path:\n%s", lin.Moves[0].Comment.Body)
		}

		hctx.ParentQueue = []any{planState}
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
			rt := workflowrt.Runtime{
				Linear: lin,
				TriggerDevFlow: func(_ context.Context, _ linear.TriggerPayload) (string, error) {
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
			hctx := &flowtest.FakeDurableContext{ParentQueue: []any{parentState}}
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
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage == "plan-epic-dag" {
				return microvm.Result{ID: "job-plan", State: "completed", Stdout: buildTestAgyResultStdout(t, verdict)}, nil
			}
			return microvm.Result{ID: "job-" + call.Stage, State: "completed"}, nil
		},
	}

	var bugTriggers []linear.TriggerPayload
	rt := workflowrt.Runtime{
		Sandbox: sb,
		Linear:  lin,
		Prompts: flowtest.MustTestPrompts(t),
		TriggerBugFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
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
	hctx := &flowtest.FakeDurableContext{}
	planState, err := handlePlanEpicDAG(hctx, in, rt)
	if err != nil {
		t.Fatalf("handlePlanEpicDAG: %v", err)
	}
	hctx.ParentQueue = []any{planState}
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
	for _, mv := range lin.Moves {
		if mv.IssueID == "SAC-621" && mv.State == "In Progress" {
			sawBugInProgress = true
		}
		if mv.IssueID == "SAC-622" && mv.State == "Needs Human" && strings.Contains(mv.Comment.Body, "Action Checklist") {
			sawOpsNeedsHuman = true
		}
	}
	if !sawBugInProgress || !sawOpsNeedsHuman {
		t.Fatalf("expected SAC-621->In Progress and SAC-622->Needs Human, moves=%+v", lin.Moves)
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
		var expCalls []workflowrt.ExploratoryFlowInput
		rt := workflowrt.Runtime{
			Linear:   lin,
			Projects: projects,
			TriggerDevFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
				devCalls = append(devCalls, payload)
				return "run-dev-502", nil
			},
			TriggerExploratoryFlow: func(_ context.Context, payload workflowrt.ExploratoryFlowInput) (string, error) {
				expCalls = append(expCalls, payload)
				lin.timeline = append(lin.timeline, recordedTimelineEvent{
					kind:   "trigger:exploratory",
					target: strings.Join(payload.Projects, ","),
				})
				return "run-exp-batch-1", nil
			},
		}

		// Pass 1: SAC-502 unblocks and dispatches dev-flow; Bugs SAC-503 & SAC-504 wait for SAC-502.
		st1, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{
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

		st2, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{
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
		rt := workflowrt.Runtime{Linear: lin, Projects: projects}

		// Pass mid-level Feature SAC-710; ResolveEpicRoot promotes reconciliation to active top-level Epic SAC-700!
		st1, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{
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
		for _, mv := range lin.Moves {
			if mv.IssueID == "SAC-710" && mv.State == "Done" {
				rolledUp710 = true
			}
			if mv.IssueID == "SAC-721" && mv.State == "Needs Human" {
				escalated721 = true
			}
		}
		if !rolledUp710 || !escalated721 {
			t.Fatalf("expected SAC-710->Done rollup and SAC-721->Needs Human escalation, moves=%+v", lin.Moves)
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
		lin.Moves = nil

		st2, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{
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
		st3, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{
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
		lin.Moves = nil
		pausedState, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{EpicID: "SAC-700"}, rt)
		if err != nil {
			t.Fatalf("handleEpicReconcile(paused): %v", err)
		}
		if !pausedState.Paused || len(pausedState.Dispatched) != 0 || len(lin.Moves) != 0 {
			t.Fatalf("expected paused reconcile no-op, got state=%+v moves=%+v", pausedState, lin.Moves)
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
		rt := workflowrt.Runtime{
			Linear:   lin,
			Projects: projects,
			TriggerDevFlow: func(_ context.Context, payload linear.TriggerPayload) (string, error) {
				devDispatched = append(devDispatched, payload.IssueID)
				return "run-811", nil
			},
		}
		st, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{EpicID: "SAC-810"}, rt)
		if err != nil {
			t.Fatalf("handleEpicReconcile(partial feature): %v", err)
		}
		if st.Paused || st.EpicID != "SAC-810" || !slices.Equal(devDispatched, []string{"SAC-811"}) {
			t.Fatalf("expected active partial feature SAC-810 to dispatch SAC-811, got state=%+v dispatched=%v", st, devDispatched)
		}
	})
}

func TestEpicValidationChunkedContextAndBlockedIDRootResolution(t *testing.T) {
	t.Setenv("HATCHERY_MODELS_FILE", "")

	// Validation error paths.
	if _, err := handlePlanEpicDAG(&flowtest.FakeDurableContext{}, linear.TriggerPayload{}, workflowrt.Runtime{}); err == nil {
		t.Fatal("expected error when issue_id is empty")
	}
	if _, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{}, workflowrt.Runtime{Linear: &fakeEpicLinearClient{}}); err == nil {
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
	recState, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{
		BlockedIDs: []string{"SAC-981"},
		Trigger:    "webhook:EXT-1",
	}, workflowrt.Runtime{Linear: lin})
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
	sbChunk := &flowtest.FakeSandboxRunner{
		EnsureFn: func(_, _, _ string) (string, error) {
			return "images/test-custom.ext4", nil
		},
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			if call.Stage == "materialize-epic-context" {
				materializeCalls++
			}
			if call.Stage == "plan-epic-dag" {
				if call.Req.Image != "images/test-custom.ext4" {
					t.Fatalf("expected custom rootfs image on plan-epic-dag, got %q", call.Req.Image)
				}
				return microvm.Result{
					ID:     "job-plan-big",
					State:  "completed",
					Stdout: buildTestAgyResultStdout(t, epic.PlannerOutput{Summary: "All slices already completed."}),
				}, nil
			}
			return microvm.Result{ID: fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle), State: "completed"}, nil
		},
	}
	rtChunk := workflowrt.Runtime{
		Sandbox: sbChunk,
		Linear:  linChunk,
		Prompts: flowtest.MustTestPrompts(t),
	}
	bigPlan, err := handlePlanEpicDAG(&flowtest.FakeDurableContext{}, linear.TriggerPayload{
		IssueID:    "SAC-990",
		GitRemote:  "https://forgejo.local/sachin/test.git",
		Repo:       "sachin/test",
		Dockerfile: ".hatchery/Dockerfile",
	}, rtChunk)
	if err != nil {
		t.Fatalf("handlePlanEpicDAG(chunked+dockerfile): %v", err)
	}
	if len(sbChunk.EnsureCalls) != 1 || bigPlan.RootfsImage != "images/test-custom.ext4" || materializeCalls < 1 {
		t.Fatalf("expected EnsureImage + materialize calls, got ensure=%d image=%q materializeCalls=%d",
			len(sbChunk.EnsureCalls), bigPlan.RootfsImage, materializeCalls)
	}
}

func TestEpicHelperEdgeAndErrorPaths(t *testing.T) {
	t.Setenv("HATCHERY_MODELS_FILE", "")

	// 1. 3-chunk materializeEpicContextInFirecrackerChunked (start, append, finish) + error path.
	sb3 := &flowtest.FakeSandboxRunner{}
	chunkState := epicLaunchState{WorkspaceJobID: "ws-0", RootfsImage: "img.ext4"}
	if err := materializeEpicContextInFirecrackerChunked(&flowtest.FakeDurableContext{}, workflowrt.Runtime{Sandbox: sb3}, &chunkState, strings.Repeat("QUJD", 20), 28); err != nil {
		t.Fatalf("materializeEpicContextInFirecrackerChunked(3 chunks): %v", err)
	}
	if len(sb3.Calls) != 3 {
		t.Fatalf("expected 3 chunked materialize calls, got %d", len(sb3.Calls))
	}
	sbFail := &flowtest.FakeSandboxRunner{
		RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
			return microvm.Result{}, errors.New("disk full")
		},
	}
	if err := materializeEpicContextInFirecracker(&flowtest.FakeDurableContext{}, workflowrt.Runtime{Sandbox: sbFail}, &chunkState, "QUJD"); err == nil {
		t.Fatal("expected single-chunk materialize error")
	}
	if err := materializeEpicContextInFirecrackerChunked(&flowtest.FakeDurableContext{}, workflowrt.Runtime{Sandbox: sbFail}, &chunkState, strings.Repeat("QUJD", 20), 28); err == nil {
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
	parsed, err := parseAgyEpicPlannerOutput(workflowrt.AgyJSONOutput{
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
	if _, err := requireEpicLinearClient(workflowrt.Runtime{Linear: &flowtest.FakeLinearClient{}}, "test"); err == nil {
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
	if _, err := handlePlanEpicDAG(&flowtest.FakeDurableContext{}, linear.TriggerPayload{IssueID: "SAC-970"}, workflowrt.Runtime{Linear: lin}); err == nil {
		t.Fatal("expected error when sandbox is nil")
	}
	if _, err := handlePlanEpicDAG(&flowtest.FakeDurableContext{}, linear.TriggerPayload{IssueID: "SAC-970"}, workflowrt.Runtime{Linear: lin, Sandbox: &flowtest.FakeSandboxRunner{}, Prompts: flowtest.MustTestPrompts(t)}); err == nil {
		t.Fatal("expected error when clone URL is missing")
	}
	if _, err := handleSyncAndDispatchEpic(&flowtest.FakeDurableContext{ParentErr: errors.New("parent boom")}, linear.TriggerPayload{}, nil, workflowrt.Runtime{}); err == nil {
		t.Fatal("expected parent read error")
	}
	if _, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{EpicID: "SAC-970"}, workflowrt.Runtime{Linear: lin}); err == nil {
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
	workflowrt.MaybeTriggerEpicReconcileAfterDone(&flowtest.FakeDurableContext{}, workflowrt.Runtime{
		Linear: hookLin,
		TriggerEpicReconcile: func(_ context.Context, payload linear.EpicReconcilePayload) (string, error) {
			reconciledRoots = append(reconciledRoots, payload.EpicID)
			return "run-top", nil
		},
	}, "EXT-99", "sachin/demo", "conclude:EXT-99")
	if !slices.Equal(reconciledRoots, []string{"SAC-975"}) {
		t.Fatalf("expected direct container blocker to reconcile SAC-975, got %v", reconciledRoots)
	}

	// Error & missing-project branches in workflowrt.MaybeTriggerEpicBugVerification.
	errLin := &fakeEpicLinearClient{epicRootErr: errors.New("linear transient 502")}
	workflowrt.MaybeTriggerEpicBugVerification(&flowtest.FakeDurableContext{}, workflowrt.Runtime{
		Linear:                 errLin,
		TriggerExploratoryFlow: func(_ context.Context, _ workflowrt.ExploratoryFlowInput) (string, error) { return "", nil },
	}, "SAC-1", "sachin/unknown")
	noProjEpic := topContainer
	workflowrt.MaybeTriggerEpicBugVerification(&flowtest.FakeDurableContext{}, workflowrt.Runtime{
		Linear:                 &fakeEpicLinearClient{epicRoots: map[string]*linear.Issue{"SAC-1": &noProjEpic}},
		TriggerExploratoryFlow: func(_ context.Context, _ workflowrt.ExploratoryFlowInput) (string, error) { return "", nil },
	}, "SAC-1", "sachin/unmapped-repo")
}

type fakeEpicRepoFileReader map[string][]byte

func (m fakeEpicRepoFileReader) ReadRepoFile(_ context.Context, _, _, filePath string) ([]byte, bool, error) {
	data, ok := m[filePath]
	return data, ok, nil
}

type recordingEpicPromptStore struct {
	base     prompts.Store
	rendered map[prompts.Name]string
}

func (r *recordingEpicPromptStore) Render(name prompts.Name, data any) (string, error) {
	out, err := r.base.Render(name, data)
	if err == nil {
		r.rendered[name] = out
	}
	return out, err
}

func TestEpicFlowPlatformForwardingAndIOSPlannerPackComposition(t *testing.T) {
	projCfg := linear.ProjectConfig{
		GitProvider:       "forgejo",
		GitRemote:         "https://forgejo.local/sachin/polestr.git",
		Repo:              "sachin/polestr",
		BaseBranch:        "main",
		Platform:          linear.PlatformIOS,
		CodeRunner:        "macos",
		CIMode:            "forge",
		FastVerifyCommand: "make check-fast",
	}

	// 1. Verify template & leaf payload platform forwarding for both dev-flow and bug-flow.
	tpl := buildProjectTriggerTemplate("sachin/polestr", projCfg, true)
	if tpl.Platform != linear.PlatformIOS {
		t.Fatalf("buildProjectTriggerTemplate Platform = %q, want ios", tpl.Platform)
	}
	merged := mergeEpicTriggerTemplate(linear.TriggerPayload{IssueID: "SAC-900", Repo: "sachin/polestr"}, projCfg, true)
	if merged.Platform != linear.PlatformIOS {
		t.Fatalf("mergeEpicTriggerTemplate Platform = %q, want ios", merged.Platform)
	}
	explicitOverride := mergeEpicTriggerTemplate(linear.TriggerPayload{IssueID: "SAC-900", Platform: "DEFAULT"}, projCfg, true)
	if explicitOverride.Platform != linear.PlatformDefault {
		t.Fatalf("mergeEpicTriggerTemplate explicit Platform = %q, want default", explicitOverride.Platform)
	}
	devLeaf := buildEpicLeafTriggerPayload(merged, epic.IssueNode{Identifier: "SAC-901", Title: "Slice"}, epic.ReconcileAction{IssueID: "SAC-901"}, false)
	bugLeaf := buildEpicLeafTriggerPayload(merged, epic.IssueNode{Identifier: "SAC-902", Title: "Bug"}, epic.ReconcileAction{IssueID: "SAC-902"}, true)
	if devLeaf.Platform != linear.PlatformIOS || bugLeaf.Platform != linear.PlatformIOS {
		t.Fatalf("leaf trigger Platforms = (dev=%q, bug=%q), want (ios, ios)", devLeaf.Platform, bugLeaf.Platform)
	}

	// 2. End-to-end plan-epic-dag + sync-and-dispatch + reconcile: verify epic_planner gets iOS architect pack + repo delta
	// and dispatched dev-flow & bug-flow triggers carry Platform: "ios".
	rootIssue := linear.Issue{
		ID:         "uuid-e",
		Identifier: "SAC-990",
		Title:      "[Epic] iOS Platform Packs",
		State:      linear.WorkflowState{Name: "In Progress", Type: "started"},
		Project:    &linear.Project{Name: "polestr"},
		ChildCount: 2,
	}
	devChild := linear.Issue{
		ID:         "uuid-d",
		Identifier: "SAC-991",
		Title:      "Implement SwiftUI flow",
		State:      linear.WorkflowState{Name: "Todo", Type: "unstarted"},
	}
	bugChild := linear.Issue{
		ID:         "uuid-b",
		Identifier: "SAC-992",
		Title:      "Fix iOS crash",
		State:      linear.WorkflowState{Name: "Todo", Type: "unstarted"},
		Labels:     []linear.IssueLabel{{Name: "Bug"}},
	}
	lin := &fakeEpicLinearClient{
		subtrees: map[string]linear.EpicSubtree{
			"SAC-990": {
				Root: linear.EpicSubtreeNode{Issue: rootIssue, ChildIDs: []string{"SAC-991", "SAC-992"}, ChildCount: 2},
				Nodes: map[string]linear.EpicSubtreeNode{
					"SAC-990": {Issue: rootIssue, ChildIDs: []string{"SAC-991", "SAC-992"}, ChildCount: 2},
					"SAC-991": {Issue: devChild, ParentID: "SAC-990"},
					"SAC-992": {Issue: bugChild, ParentID: "SAC-990"},
				},
				Order: []string{"SAC-990", "SAC-991", "SAC-992"},
			},
		},
	}

	promptStore := &recordingEpicPromptStore{
		base:     flowtest.MustTestPrompts(t),
		rendered: make(map[prompts.Name]string),
	}
	reader := fakeEpicRepoFileReader{
		".hatchery/agents/architect.md": []byte("EPIC_REPO_ARCH_DELTA"),
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "epic-checkout":
				return microvm.Result{ID: "fc-epic-co", State: "completed", Stdout: "HEAD_SHA=cafe1234\n"}, nil
			case "materialize-epic-context":
				return microvm.Result{ID: "fc-epic-ctx", State: "completed"}, nil
			case "plan-epic-dag":
				return microvm.Result{
					ID:    "fc-epic-plan",
					State: "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{
						Status:   "SUCCESS",
						Response: `{"summary":"Parallel wave 1","new_relations":[],"leaves":[{"issue_id":"SAC-991","mode":"dev_flow"},{"issue_id":"SAC-992","mode":"bug_flow"}]}`,
					}),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	var devTriggers, bugTriggers []linear.TriggerPayload
	rt := workflowrt.Runtime{
		Linear:    lin,
		Sandbox:   sb,
		Prompts:   promptStore,
		RepoFiles: func(_, _ string) (workflowrt.RepoFileReader, error) { return reader, nil },
		Projects:  map[string]linear.ProjectConfig{"polestr": projCfg},
		TriggerDevFlow: func(_ context.Context, p linear.TriggerPayload) (string, error) {
			devTriggers = append(devTriggers, p)
			return "run-dev-1", nil
		},
		TriggerBugFlow: func(_ context.Context, p linear.TriggerPayload) (string, error) {
			bugTriggers = append(bugTriggers, p)
			return "run-bug-1", nil
		},
	}

	planState, err := handlePlanEpicDAG(&flowtest.FakeDurableContext{}, linear.TriggerPayload{IssueID: "SAC-990"}, rt)
	if err != nil {
		t.Fatalf("handlePlanEpicDAG: %v", err)
	}
	plannerPrompt := promptStore.rendered[prompts.EpicPlanner]
	for _, want := range []string{
		"## Platform Pack Guidance (platform: ios)",
		"iOS Platform Pack — Architect Guide",
		"<project_delta>\nEPIC_REPO_ARCH_DELTA\n</project_delta>",
	} {
		if !strings.Contains(plannerPrompt, want) {
			t.Errorf("iOS epic_planner prompt missing %q", want)
		}
	}

	syncCtx := &flowtest.FakeDurableContext{ParentQueue: []any{planState}}
	if _, err := handleSyncAndDispatchEpic(syncCtx, linear.TriggerPayload{IssueID: "SAC-990"}, nil, rt); err != nil {
		t.Fatalf("handleSyncAndDispatchEpic: %v", err)
	}
	if len(devTriggers) != 1 || devTriggers[0].Platform != linear.PlatformIOS {
		t.Fatalf("expected 1 dev-flow trigger with platform=ios, got %+v", devTriggers)
	}

	// Verify handleEpicReconcile also forwards Platform: "ios" on both dev-flow and bug-flow child triggers.
	bugOnlyRoot := linear.Issue{
		ID:         "uuid-eb",
		Identifier: "SAC-995",
		Title:      "[Epic] iOS Bug Wave",
		State:      linear.WorkflowState{Name: "In Progress", Type: "started"},
		Project:    &linear.Project{Name: "polestr"},
		ChildCount: 1,
	}
	bugOnlyLeaf := linear.Issue{
		ID:         "uuid-bl",
		Identifier: "SAC-996",
		Title:      "Fix iOS crash",
		State:      linear.WorkflowState{Name: "Todo", Type: "unstarted"},
		Labels:     []linear.IssueLabel{{Name: "Bug"}},
	}
	lin.subtrees["SAC-995"] = linear.EpicSubtree{
		Root: linear.EpicSubtreeNode{Issue: bugOnlyRoot, ChildIDs: []string{"SAC-996"}, ChildCount: 1},
		Nodes: map[string]linear.EpicSubtreeNode{
			"SAC-995": {Issue: bugOnlyRoot, ChildIDs: []string{"SAC-996"}, ChildCount: 1},
			"SAC-996": {Issue: bugOnlyLeaf, ParentID: "SAC-995"},
		},
		Order: []string{"SAC-995", "SAC-996"},
	}

	devTriggers = nil
	bugTriggers = nil
	recRT := workflowrt.Runtime{
		Linear:   lin,
		Projects: map[string]linear.ProjectConfig{"polestr": projCfg},
		TriggerDevFlow: func(_ context.Context, p linear.TriggerPayload) (string, error) {
			devTriggers = append(devTriggers, p)
			return "run-rec-dev-1", nil
		},
		TriggerBugFlow: func(_ context.Context, p linear.TriggerPayload) (string, error) {
			bugTriggers = append(bugTriggers, p)
			return "run-rec-bug-1", nil
		},
		TriggerExploratoryFlow: func(_ context.Context, _ workflowrt.ExploratoryFlowInput) (string, error) {
			return "run-rec-exp-1", nil
		},
	}
	if _, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{EpicID: planState.EpicID, Project: "polestr"}, recRT); err != nil {
		t.Fatalf("handleEpicReconcile (dev): %v", err)
	}
	if _, err := handleEpicReconcile(&flowtest.FakeDurableContext{}, linear.EpicReconcilePayload{EpicID: "SAC-995", Project: "polestr"}, recRT); err != nil {
		t.Fatalf("handleEpicReconcile (bug): %v", err)
	}
	if len(devTriggers) != 1 || devTriggers[0].Platform != linear.PlatformIOS {
		t.Fatalf("expected reconcile dev-flow trigger with platform=ios, got %+v", devTriggers)
	}
	if len(bugTriggers) != 1 || bugTriggers[0].Platform != linear.PlatformIOS {
		t.Fatalf("expected reconcile bug-flow trigger with platform=ios, got %+v", bugTriggers)
	}
}
