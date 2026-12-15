package devflow

import (
	"bytes"
	"context"
	"encoding/base64"
	"iter"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

type fakeRootStreamTransport struct {
	mu       sync.Mutex
	topics   map[string][][]byte
	resetLog []string
	pubErr   error
	subErr   error
}

func newFakeRootStreamTransport() *fakeRootStreamTransport {
	return &fakeRootStreamTransport{topics: make(map[string][][]byte)}
}

func (f *fakeRootStreamTransport) Publish(_ context.Context, topic string, message []byte) error {
	if f.pubErr != nil {
		return f.pubErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.topics[topic] = append(f.topics[topic], append([]byte(nil), message...))
	return nil
}

func (f *fakeRootStreamTransport) Subscribe(_ context.Context, topic string) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		if f.subErr != nil {
			yield(nil, f.subErr)
			return
		}
		f.mu.Lock()
		frames := append([][]byte(nil), f.topics[topic]...)
		f.mu.Unlock()
		for _, frame := range frames {
			if !yield(frame, nil) {
				return
			}
		}
	}
}

func (f *fakeRootStreamTransport) Reset(_ context.Context, topic string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.topics, topic)
	f.resetLog = append(f.resetLog, topic)
	return nil
}

type fakeStreamBundleSandbox struct {
	flowtest.FakeSandboxRunner
	supported bool
	tr        *fakeRootStreamTransport
	reqs      []microvm.Request
	stages    []string
}

func (f *fakeStreamBundleSandbox) RunStep(_ hatchet.Context, stage string, _ int, req microvm.Request) (microvm.Result, error) {
	f.stages = append(f.stages, stage)
	f.reqs = append(f.reqs, req)
	return microvm.Result{ID: "job-stream-1", State: "completed"}, nil
}

func (f *fakeStreamBundleSandbox) SupportsStreamBundles(workspaceJobID string) bool {
	return f.supported && strings.TrimSpace(workspaceJobID) != ""
}

func (f *fakeStreamBundleSandbox) PublishStreamBundle(
	ctx context.Context,
	kind, targetDir string,
	tarGz []byte,
	maxBytes int64,
) (microvm.StreamBundle, error) {
	runner := workflowrt.HatchetMacSandboxRunner{Streams: f.tr}
	return runner.PublishStreamBundle(ctx, kind, targetDir, tarGz, maxBytes)
}

func TestHatchetMacSandboxRunner_StreamLogAndBundleTransport(t *testing.T) {
	t.Parallel()

	reg := workflowrt.NewMacJobWorkerRegistry()
	tr := newFakeRootStreamTransport()
	runner := workflowrt.HatchetMacSandboxRunner{
		Streams: tr,
		Workers: reg,
	}

	jobID := "64ab3177-23eb-4f5f-a20c-3d3ed1f191fd"
	topic, err := microvm.LogStreamTopic(jobID, "stdout.log")
	if err != nil {
		t.Fatalf("LogStreamTopic: %v", err)
	}
	logPayload := strings.Repeat("{\"type\":\"text\",\"content\":\"ok\"}\n", 500)
	if err := microvm.PublishStreamBytes(context.Background(), tr, topic, []byte(logPayload), true); err != nil {
		t.Fatalf("PublishStreamBytes: %v", err)
	}

	reg.RecordLogTopic(jobID, "stdout.log", topic)
	reg.RecordStreamSupport(jobID, true)

	if !runner.SupportsStreamBundles(jobID) {
		t.Fatal("expected SupportsStreamBundles == true")
	}
	if runner.SupportsStreamBundles("other-job") {
		t.Fatal("expected SupportsStreamBundles(other-job) == false")
	}

	gotLog, err := runner.ReadLog(context.Background(), jobID, "stdout.log")
	if err != nil {
		t.Fatalf("ReadLog(stream): %v", err)
	}
	if gotLog != logPayload {
		t.Fatalf("ReadLog mismatch: got %d bytes, want %d", len(gotLog), len(logPayload))
	}

	// PublishStreamBundle publishes raw tar.gz bytes cleanly onto deterministic ios:bundle:<kind>:<hash>.
	tarGz := []byte("fake-tar-gz-bytes")
	bundle, err := runner.PublishStreamBundle(
		context.Background(),
		microvm.StreamBundleKindDesign,
		microvm.StreamBundleTargetDesign,
		tarGz,
		workflowrt.MaxApprovedDesignBundleBytes,
	)
	if err != nil {
		t.Fatalf("PublishStreamBundle: %v", err)
	}
	if !strings.HasPrefix(bundle.Topic, "ios:bundle:design:") {
		t.Fatalf("bundle topic = %q", bundle.Topic)
	}
	// Re-publishing on durable replay must yield the exact same topic and reset prior frames cleanly.
	bundleReplay, err := runner.PublishStreamBundle(
		context.Background(),
		microvm.StreamBundleKindDesign,
		microvm.StreamBundleTargetDesign,
		tarGz,
		workflowrt.MaxApprovedDesignBundleBytes,
	)
	if err != nil {
		t.Fatalf("PublishStreamBundle (replay): %v", err)
	}
	if bundleReplay.Topic != bundle.Topic {
		t.Fatalf("replay topic = %q, want deterministic %q", bundleReplay.Topic, bundle.Topic)
	}
	gotBundle, err := microvm.ReadStreamBytes(context.Background(), tr, bundleReplay.Topic, workflowrt.MaxApprovedDesignBundleBytes)
	if err != nil {
		t.Fatalf("ReadStreamBytes(bundle): %v", err)
	}
	if !bytes.Equal(gotBundle, tarGz) {
		t.Fatalf("bundle bytes = %q, want %q", gotBundle, tarGz)
	}
}

func TestMaterializeDesignAndLinearViaStream_DeferredAndImmediate(t *testing.T) {
	t.Parallel()

	designB64, err := packCleanVisualBundle(demoBundle{
		DemoMarkdown: "# Approved Mockups\n",
		Assets: []forge.AttachmentInput{
			{Name: "01.png", Data: bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 40000)},
		},
	}, microvm.StreamBundleDesignWalkthroughFile)
	if err != nil {
		t.Fatalf("packCleanVisualBundle: %v", err)
	}
	linearBytes, err := workflowrt.PackLinearContextBundleBytes(map[string][]byte{
		"SAC-349.md": []byte("# Issue SAC-349\n"),
	})
	if err != nil {
		t.Fatalf("workflowrt.PackLinearContextBundleBytes: %v", err)
	}
	linearB64 := base64.StdEncoding.EncodeToString(linearBytes)

	t.Run("deferred mode stages bundles with zero RunStep calls", func(t *testing.T) {
		t.Parallel()
		tr := newFakeRootStreamTransport()
		sb := &fakeStreamBundleSandbox{supported: true, tr: tr}
		rt := workflowrt.Runtime{Sandbox: sb}
		state := workflowrt.DevFlowState{
			CodeRunner:               "macos",
			CodeWorkspaceJobID:       "job-checkout-1",
			HasApprovedDesignMockups: true,
			ApprovedDesignBundleB64:  designB64,
			HasLinearContextFiles:    true,
			LinearContextBundleB64:   linearB64,
		}

		linearBundle, linearStaged, err := workflowrt.MaterializeOrStageLinearContextBundle(&flowtest.FakeDurableContext{}, rt, &state, true, workflowrt.LinearContextMacOSMaterialized, "", true)
		if err != nil {
			t.Fatalf("workflowrt.MaterializeOrStageLinearContextBundle: %v", err)
		}
		designBundle, designStaged, err := materializeOrStageApprovedDesignBundle(&flowtest.FakeDurableContext{}, rt, &state, true)
		if err != nil {
			t.Fatalf("materializeOrStageApprovedDesignBundle: %v", err)
		}
		if len(sb.stages) != 0 {
			t.Fatalf("expected 0 RunStep calls in deferred stream mode, got %v", sb.stages)
		}
		if !linearStaged || linearBundle.TargetDir != microvm.StreamBundleTargetLinear {
			t.Fatalf("linearBundle = %+v (staged=%v)", linearBundle, linearStaged)
		}
		if !designStaged || designBundle.TargetDir != microvm.StreamBundleTargetDesign {
			t.Fatalf("designBundle = %+v (staged=%v)", designBundle, designStaged)
		}
		if !slices.Contains(state.Trace, workflowrt.LinearContextMacOSMaterialized) || !slices.Contains(state.Trace, "design:approved-materialized") {
			t.Fatalf("unexpected trace = %v", state.Trace)
		}
		// Verify published stream bytes decode to valid tar.gz matching original linear archive.
		wantLinear, _ := base64.StdEncoding.DecodeString(linearB64)
		gotLinear, err := microvm.ReadStreamBytes(context.Background(), tr, linearBundle.Topic, workflowrt.MaxLinearContextBundleBytes)
		if err != nil || !bytes.Equal(gotLinear, wantLinear) {
			t.Fatalf("streamed linear tar.gz mismatch: err=%v len=%d/%d", err, len(gotLinear), len(wantLinear))
		}
	})

	t.Run("immediate mode uses 1 RunStep instead of chunked shell runs", func(t *testing.T) {
		t.Parallel()
		tr := newFakeRootStreamTransport()
		sb := &fakeStreamBundleSandbox{supported: true, tr: tr}
		rt := workflowrt.Runtime{Sandbox: sb}
		state := workflowrt.DevFlowState{
			CodeRunner:               "macos",
			CodeWorkspaceJobID:       "job-checkout-1",
			HasApprovedDesignMockups: true,
			ApprovedDesignBundleB64:  designB64,
			HasLinearContextFiles:    true,
			LinearContextBundleB64:   linearB64,
		}

		if err := materializeApprovedDesignBundle(&flowtest.FakeDurableContext{}, rt, &state); err != nil {
			t.Fatalf("materializeApprovedDesignBundle: %v", err)
		}
		if err := workflowrt.MaterializeLinearContextBundle(&flowtest.FakeDurableContext{}, rt, &state, true, workflowrt.LinearContextMacOSMaterialized, ""); err != nil {
			t.Fatalf("workflowrt.MaterializeLinearContextBundle: %v", err)
		}
		if len(sb.stages) != 2 {
			t.Fatalf("expected 2 single-step streamed runs (1 design + 1 linear), got %d: %v", len(sb.stages), sb.stages)
		}
		if sb.reqs[0].Command != ":" || len(sb.reqs[0].StreamBundles) != 1 || sb.reqs[0].StreamBundles[0].Kind != microvm.StreamBundleKindDesign {
			t.Fatalf("design req = %+v", sb.reqs[0])
		}
		if sb.reqs[1].Command != ":" || len(sb.reqs[1].StreamBundles) != 1 || sb.reqs[1].StreamBundles[0].Kind != microvm.StreamBundleKindLinear {
			t.Fatalf("linear req = %+v", sb.reqs[1])
		}
	})
}

func TestNonDurableContextAndFreshMacLogTopicGuard(t *testing.T) {
	t.Parallel()

	dctx := &flowtest.FakeDurableContext{}
	stripped := workflowrt.NonDurableContext(dctx)
	if _, ok := stripped.(hatchet.Context); ok {
		t.Fatalf("workflowrt.NonDurableContext(flowtest.FakeDurableContext) still implements hatchet.Context: %T", stripped)
	}
	if _, ok := stripped.(hatchet.DurableContext); ok {
		t.Fatalf("workflowrt.NonDurableContext(flowtest.FakeDurableContext) still implements hatchet.DurableContext: %T", stripped)
	}
	var nilCtx context.Context
	if workflowrt.NonDurableContext(nilCtx) == nil {
		t.Fatal("workflowrt.NonDurableContext(nilCtx) = nil, want non-nil background context")
	}

	now := time.Date(2026, 12, 13, 9, 12, 0, 0, time.UTC)
	fresh := now.Add(-15 * time.Second)
	stale := now.Add(-10 * time.Minute)
	if !workflowrt.ShouldRecordFreshMacLogTopics(microvm.Result{}, now) {
		t.Fatal("nil FinishedAt should record fresh stream topics")
	}
	if !workflowrt.ShouldRecordFreshMacLogTopics(microvm.Result{FinishedAt: &fresh}, now) {
		t.Fatal("15s-old FinishedAt should record fresh stream topics")
	}
	if workflowrt.ShouldRecordFreshMacLogTopics(microvm.Result{FinishedAt: &stale}, now) {
		t.Fatal("10m-old memoized FinishedAt must skip one-shot log stream topics")
	}
}

func TestDurableMacWorkspaceHintsSurviveWorkerRestart(t *testing.T) {
	t.Parallel()

	state := workflowrt.DevFlowState{
		IssueID:    "SAC-503",
		Repo:       "sachin/polestr",
		CodeRunner: "macos",
		Branch:     "hatchery/fix-sac-503",
		BaseBranch: "main",
	}
	state.RecordCodeWorkspaceResult(microvm.Result{
		ID:                      "job-ios-1",
		WorkerID:                "worker-mac-local-1",
		StreamTransferSupported: true,
	})
	if state.CodeWorkspaceJobID != "job-ios-1" || state.CodeWorkerID != "worker-mac-local-1" || !state.MacStreamTransferSupported {
		t.Fatalf("unexpected durable workspace state: %+v", state)
	}

	// Simulate hatchery.service restart with a cold, empty in-memory macJobWorkerRegistry.
	restartedRT := workflowrt.Runtime{
		MacOSSandbox: workflowrt.HatchetMacSandboxRunner{
			Streams: newFakeRootStreamTransport(),
			Workers: workflowrt.NewMacJobWorkerRegistry(),
		},
	}
	codeRT, err := restartedRT.WithCodeRunner(state)
	if err != nil {
		t.Fatalf("withCodeRunner: %v", err)
	}
	mac, ok := codeRT.Sandbox.(workflowrt.HatchetMacSandboxRunner)
	if !ok {
		t.Fatalf("sandbox = %T, want workflowrt.HatchetMacSandboxRunner", codeRT.Sandbox)
	}
	if !mac.SupportsStreamBundles(state.CodeWorkspaceJobID) {
		t.Fatal("SupportsStreamBundles = false after worker restart, want true from durable state")
	}
	sbLabels := mac.DesiredSandboxLabels(state.CodeWorkspaceJobID)
	if sbLabels["worker_id"] == nil || sbLabels["worker_id"].Value != "worker-mac-local-1" {
		t.Fatalf("desiredSandboxLabels = %+v, want worker_id=worker-mac-local-1", sbLabels)
	}
	logLabels := mac.DesiredReadLogLabels(state.CodeWorkspaceJobID)
	if logLabels["worker_id"] == nil || logLabels["worker_id"].Value != "worker-mac-local-1" || !logLabels["worker_id"].Required {
		t.Fatalf("desiredReadLogLabels = %+v, want required worker_id=worker-mac-local-1", logLabels)
	}
}

func TestDurableTaskUsesPinnedResolvedModelsAcrossModelsJSONEdit(t *testing.T) {
	t.Parallel()

	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := models.DefaultConfig()
	cfg.Envs[models.EnvProd] = models.EnvRouting{ActiveProfile: models.ProfileMeliousReviews}
	saved := flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

	rt := workflowrt.Runtime{
		ModelsFile: modelsPath,
		WorkerEnv:  models.EnvProd,
	}
	initialIn, err := rt.ResolveBugFlowInput(workflowrt.DevFlowInput{IssueID: "SAC-503", Repo: "sachin/polestr"}, "")
	if err != nil {
		t.Fatalf("resolveBugFlowInput: %v", err)
	}
	state := workflowrt.DevFlowState{IssueID: initialIn.IssueID, Repo: initialIn.Repo, ResolvedModels: initialIn.Models}
	if state.ResolvedModels.BugReviewer != "melious/glm-5.3" {
		t.Fatalf("initial BugReviewer = %q, want melious/glm-5.3", state.ResolvedModels.BugReviewer)
	}

	// Mutate models.json mid-run to switch profile to all-ultra.
	cfg.Envs[models.EnvProd] = models.EnvRouting{ActiveProfile: models.ProfileAllUltra}
	flowtest.SaveTestModelsConfig(t, modelsPath, cfg, saved.Version)

	// In-flight run must keep its pinned models so durable replays stay deterministic.
	pinnedBugIn, err := rt.ResolveBugFlowInputForState(workflowrt.DevFlowInput{IssueID: "SAC-503", Repo: "sachin/polestr"}, state)
	if err != nil {
		t.Fatalf("resolveBugFlowInputForState: %v", err)
	}
	if pinnedBugIn.Models.BugReviewer != "melious/glm-5.3" {
		t.Fatalf("pinned BugReviewer drifted to %q after models.json edit", pinnedBugIn.Models.BugReviewer)
	}

	pinnedDevIn, err := rt.ResolveDevFlowInputForState(workflowrt.DevFlowInput{IssueID: "SAC-503", Repo: "sachin/polestr"}, state)
	if err != nil {
		t.Fatalf("resolveDevFlowInputForState: %v", err)
	}
	if pinnedDevIn.Models.CodeReviewer != state.ResolvedModels.CodeReviewer {
		t.Fatalf("pinned CodeReviewer drifted to %q, want %q", pinnedDevIn.Models.CodeReviewer, state.ResolvedModels.CodeReviewer)
	}

	var wrappedModel string
	wrapped := WrapResolvedDurableTask(rt, nil, func(_ hatchet.DurableContext, in workflowrt.DevFlowInput, _ *hatchet.Task, _ workflowrt.Runtime) (workflowrt.DevFlowState, error) {
		wrappedModel = in.Models.CodeReviewer
		return state, nil
	})
	if _, err := wrapped(&flowtest.FakeDurableContext{ParentState: state}, workflowrt.DevFlowInput{IssueID: "SAC-503", Repo: "sachin/polestr"}); err != nil {
		t.Fatalf("wrapped: %v", err)
	}
	if wrappedModel != state.ResolvedModels.CodeReviewer {
		t.Fatalf("wrapped CodeReviewer = %q, want pinned %q", wrappedModel, state.ResolvedModels.CodeReviewer)
	}

	// A fresh run starting at intake picks up the newly edited models.json immediately.
	freshIn, err := rt.ResolveBugFlowInput(workflowrt.DevFlowInput{IssueID: "SAC-505", Repo: "sachin/polestr"}, "")
	if err != nil {
		t.Fatalf("fresh resolveBugFlowInput: %v", err)
	}
	if freshIn.Models.BugReviewer == "melious/glm-5.3" {
		t.Fatalf("fresh run should pick up updated all-ultra profile, got %q", freshIn.Models.BugReviewer)
	}
}
