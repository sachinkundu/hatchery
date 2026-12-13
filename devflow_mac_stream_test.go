package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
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
	fakeSandboxRunner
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
	runner := hatchetMacSandboxRunner{streams: f.tr}
	return runner.PublishStreamBundle(ctx, kind, targetDir, tarGz, maxBytes)
}

func TestHatchetMacSandboxRunner_StreamLogAndBundleTransport(t *testing.T) {
	t.Parallel()

	reg := newMacJobWorkerRegistry()
	tr := newFakeRootStreamTransport()
	runner := hatchetMacSandboxRunner{
		streams: tr,
		workers: reg,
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
		maxApprovedDesignBundleBytes,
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
		maxApprovedDesignBundleBytes,
	)
	if err != nil {
		t.Fatalf("PublishStreamBundle (replay): %v", err)
	}
	if bundleReplay.Topic != bundle.Topic {
		t.Fatalf("replay topic = %q, want deterministic %q", bundleReplay.Topic, bundle.Topic)
	}
	gotBundle, err := microvm.ReadStreamBytes(context.Background(), tr, bundleReplay.Topic, maxApprovedDesignBundleBytes)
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
	}, designWalkthroughFile)
	if err != nil {
		t.Fatalf("packCleanVisualBundle: %v", err)
	}
	linearBytes, err := packLinearContextBundleBytes(map[string][]byte{
		"SAC-349.md": []byte("# Issue SAC-349\n"),
	})
	if err != nil {
		t.Fatalf("packLinearContextBundleBytes: %v", err)
	}
	linearB64 := base64.StdEncoding.EncodeToString(linearBytes)

	t.Run("deferred mode stages bundles with zero RunStep calls", func(t *testing.T) {
		t.Parallel()
		tr := newFakeRootStreamTransport()
		sb := &fakeStreamBundleSandbox{supported: true, tr: tr}
		rt := devFlowRuntime{sandbox: sb}
		state := devFlowState{
			CodeRunner:               "macos",
			CodeWorkspaceJobID:       "job-checkout-1",
			HasApprovedDesignMockups: true,
			ApprovedDesignBundleB64:  designB64,
			HasLinearContextFiles:    true,
			LinearContextBundleB64:   linearB64,
		}

		linearBundle, linearStaged, err := materializeOrStageLinearContextBundle(&fakeDurableContext{}, rt, &state, true, linearContextMacOSMaterialized, "", true)
		if err != nil {
			t.Fatalf("materializeOrStageLinearContextBundle: %v", err)
		}
		designBundle, designStaged, err := materializeOrStageApprovedDesignBundle(&fakeDurableContext{}, rt, &state, true)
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
		if !slices.Contains(state.Trace, linearContextMacOSMaterialized) || !slices.Contains(state.Trace, "design:approved-materialized") {
			t.Fatalf("unexpected trace = %v", state.Trace)
		}
		// Verify published stream bytes decode to valid tar.gz matching original linear archive.
		wantLinear, _ := base64.StdEncoding.DecodeString(linearB64)
		gotLinear, err := microvm.ReadStreamBytes(context.Background(), tr, linearBundle.Topic, maxLinearContextBundleBytes)
		if err != nil || !bytes.Equal(gotLinear, wantLinear) {
			t.Fatalf("streamed linear tar.gz mismatch: err=%v len=%d/%d", err, len(gotLinear), len(wantLinear))
		}
	})

	t.Run("immediate mode uses 1 RunStep instead of chunked shell runs", func(t *testing.T) {
		t.Parallel()
		tr := newFakeRootStreamTransport()
		sb := &fakeStreamBundleSandbox{supported: true, tr: tr}
		rt := devFlowRuntime{sandbox: sb}
		state := devFlowState{
			CodeRunner:               "macos",
			CodeWorkspaceJobID:       "job-checkout-1",
			HasApprovedDesignMockups: true,
			ApprovedDesignBundleB64:  designB64,
			HasLinearContextFiles:    true,
			LinearContextBundleB64:   linearB64,
		}

		if err := materializeApprovedDesignBundle(&fakeDurableContext{}, rt, &state); err != nil {
			t.Fatalf("materializeApprovedDesignBundle: %v", err)
		}
		if err := materializeLinearContextBundle(&fakeDurableContext{}, rt, &state, true, linearContextMacOSMaterialized, ""); err != nil {
			t.Fatalf("materializeLinearContextBundle: %v", err)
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

	dctx := &fakeDurableContext{}
	stripped := nonDurableContext(dctx)
	if _, ok := stripped.(hatchet.Context); ok {
		t.Fatalf("nonDurableContext(fakeDurableContext) still implements hatchet.Context: %T", stripped)
	}
	if _, ok := stripped.(hatchet.DurableContext); ok {
		t.Fatalf("nonDurableContext(fakeDurableContext) still implements hatchet.DurableContext: %T", stripped)
	}
	var nilCtx context.Context
	if nonDurableContext(nilCtx) == nil {
		t.Fatal("nonDurableContext(nilCtx) = nil, want non-nil background context")
	}

	now := time.Date(2026, 12, 13, 9, 12, 0, 0, time.UTC)
	fresh := now.Add(-15 * time.Second)
	stale := now.Add(-10 * time.Minute)
	if !shouldRecordFreshMacLogTopics(microvm.Result{}, now) {
		t.Fatal("nil FinishedAt should record fresh stream topics")
	}
	if !shouldRecordFreshMacLogTopics(microvm.Result{FinishedAt: &fresh}, now) {
		t.Fatal("15s-old FinishedAt should record fresh stream topics")
	}
	if shouldRecordFreshMacLogTopics(microvm.Result{FinishedAt: &stale}, now) {
		t.Fatal("10m-old memoized FinishedAt must skip one-shot log stream topics")
	}
}
