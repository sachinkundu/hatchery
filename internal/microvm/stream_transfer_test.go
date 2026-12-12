package microvm

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type memStreamTransport struct {
	mu       sync.Mutex
	topics   map[string][][]byte
	resetLog []string
	pubErr   error
	subErr   error
}

func newMemStreamTransport() *memStreamTransport {
	return &memStreamTransport{topics: make(map[string][][]byte)}
}

func (m *memStreamTransport) Publish(_ context.Context, topic string, message []byte) error {
	if m.pubErr != nil {
		return m.pubErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := append([]byte(nil), message...)
	m.topics[topic] = append(m.topics[topic], cp)
	return nil
}

func (m *memStreamTransport) Subscribe(_ context.Context, topic string) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		if m.subErr != nil {
			yield(nil, m.subErr)
			return
		}
		m.mu.Lock()
		frames := append([][]byte(nil), m.topics[topic]...)
		m.mu.Unlock()
		for _, f := range frames {
			if !yield(f, nil) {
				return
			}
		}
	}
}

func (m *memStreamTransport) Reset(_ context.Context, topic string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.topics, topic)
	m.resetLog = append(m.resetLog, topic)
	return nil
}

func TestStreamTransfer_RoundTripRawAndCompressedMultiChunk(t *testing.T) {
	t.Parallel()

	jobID := "64ab3177-23eb-4f5f-a20c-3d3ed1f191fd"
	topic, err := LogStreamTopic(jobID, "stdout.log")
	if err != nil {
		t.Fatalf("LogStreamTopic: %v", err)
	}

	// Build a >1 MiB payload (forces multiple 512 KiB chunks in raw mode and compresses tightly in gzip mode).
	payload := bytes.Repeat([]byte("{\"type\":\"text\",\"line\":\"xcodebuild test passed\"}\n"), 30000)

	for _, compress := range []bool{false, true} {
		tr := newMemStreamTransport()
		if err := PublishStreamBytes(context.Background(), tr, topic, payload, compress); err != nil {
			t.Fatalf("PublishStreamBytes(compress=%v): %v", compress, err)
		}
		frameCount := len(tr.topics[topic])
		if !compress && frameCount < 3 {
			t.Fatalf("expected multi-chunk raw frames, got %d", frameCount)
		}
		if compress && frameCount != 2 { // 1 data frame + 1 EOF frame
			t.Fatalf("expected compact gzip frames (2), got %d", frameCount)
		}

		// Inject a duplicate chunk 0 to verify idempotent deduplication.
		tr.topics[topic] = append([][]byte{tr.topics[topic][0]}, tr.topics[topic]...)

		got, err := ReadStreamBytes(context.Background(), tr, topic, MacMaxLogBytes)
		if err != nil {
			t.Fatalf("ReadStreamBytes(compress=%v): %v", compress, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("round-trip mismatch (compress=%v): got %d bytes, want %d", compress, len(got), len(payload))
		}
		if len(tr.resetLog) != 1 || tr.resetLog[0] != topic {
			t.Fatalf("expected Reset(%s), got %+v", topic, tr.resetLog)
		}
	}
}

func TestStreamTransfer_EmptyAndFilePublish(t *testing.T) {
	t.Parallel()

	topic, err := BundleStreamTopic(StreamBundleKindDesign, "nonce-12345678")
	if err != nil {
		t.Fatalf("BundleStreamTopic: %v", err)
	}

	tr := newMemStreamTransport()
	if err := PublishStreamBytes(context.Background(), tr, topic, nil, false); err != nil {
		t.Fatalf("PublishStreamBytes(empty): %v", err)
	}
	got, err := ReadStreamBytes(context.Background(), tr, topic, 1024)
	if err != nil {
		t.Fatalf("ReadStreamBytes(empty): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %d bytes, want 0", len(got))
	}

	tmp := filepath.Join(t.TempDir(), "stdout.log")
	content := []byte("hello from macOS simulator\n")
	if err := os.WriteFile(tmp, content, 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := PublishStreamFile(context.Background(), tr, topic, tmp, 1024, true); err != nil {
		t.Fatalf("PublishStreamFile: %v", err)
	}
	got, err = ReadStreamBytes(context.Background(), tr, topic, 1024)
	if err != nil {
		t.Fatalf("ReadStreamBytes(file): %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("file round-trip = %q, want %q", got, content)
	}
}

func TestStreamTransfer_ValidationAndErrorGuards(t *testing.T) {
	t.Parallel()

	if _, err := LogStreamTopic("../bad", "stdout.log"); err == nil {
		t.Error("expected error for invalid jobID")
	}
	if _, err := LogStreamTopic("64ab3177-23eb-4f5f-a20c-3d3ed1f191fd", "secret.log"); err == nil {
		t.Error("expected error for unsupported log name")
	}
	if _, err := BundleStreamTopic("other", "nonce-12345678"); err == nil {
		t.Error("expected error for invalid bundle kind")
	}
	if _, err := BundleStreamTopic(StreamBundleKindLinear, "short"); err == nil {
		t.Error("expected error for short nonce")
	}

	goodTopic, _ := BundleStreamTopic(StreamBundleKindDesign, "nonce-12345678")
	if err := ValidateStreamBundles([]StreamBundle{
		{Kind: StreamBundleKindDesign, Topic: goodTopic, TargetDir: StreamBundleTargetDesign},
	}); err != nil {
		t.Fatalf("ValidateStreamBundles(valid): %v", err)
	}
	if err := ValidateStreamBundles([]StreamBundle{
		{Kind: StreamBundleKindDesign, Topic: goodTopic, TargetDir: StreamBundleTargetLinear},
	}); err == nil {
		t.Error("expected error for mismatched kind/target_dir")
	}
	if err := ValidateStreamBundles([]StreamBundle{
		{Kind: StreamBundleKindDesign, Topic: goodTopic, TargetDir: StreamBundleTargetDesign},
		{Kind: StreamBundleKindDesign, Topic: goodTopic, TargetDir: StreamBundleTargetDesign},
	}); err == nil {
		t.Error("expected error for duplicate target_dir")
	}
	if err := ValidateStreamBundles([]StreamBundle{
		{Kind: StreamBundleKindLinear, Topic: "ios:log:64ab3177-23eb-4f5f-a20c-3d3ed1f191fd:stdout.log", TargetDir: StreamBundleTargetLinear},
	}); err == nil {
		t.Error("expected error for non-bundle topic prefix")
	}

	// Corrupt SHA-256 detected on ReadStreamBytes.
	tr := newMemStreamTransport()
	if err := PublishStreamBytes(context.Background(), tr, goodTopic, []byte("abc"), false); err != nil {
		t.Fatalf("PublishStreamBytes: %v", err)
	}
	eof := tr.topics[goodTopic][len(tr.topics[goodTopic])-1]
	eof[len(eof)-1] ^= 0xff
	if _, err := ReadStreamBytes(context.Background(), tr, goodTopic, 1024); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("corrupt SHA err = %v, want SHA-256 error", err)
	}

	// Decompression bomb guard (small compressed payload expanding past maxBytes).
	big := bytes.Repeat([]byte("A"), 2048)
	tr2 := newMemStreamTransport()
	if err := PublishStreamBytes(context.Background(), tr2, goodTopic, big, true); err != nil {
		t.Fatalf("PublishStreamBytes(big): %v", err)
	}
	if _, err := ReadStreamBytes(context.Background(), tr2, goodTopic, 512); err == nil {
		t.Error("expected size limit error when rawSize exceeds maxBytes")
	}

	// Missing EOF frame returns error.
	tr3 := newMemStreamTransport()
	if err := PublishStreamBytes(context.Background(), tr3, goodTopic, []byte("abc"), false); err != nil {
		t.Fatalf("PublishStreamBytes: %v", err)
	}
	tr3.topics[goodTopic] = tr3.topics[goodTopic][:1]
	if _, err := ReadStreamBytes(context.Background(), tr3, goodTopic, 1024); err == nil {
		t.Error("expected error on missing EOF frame")
	}

	// Propagates subscribe error cleanly.
	trErr := newMemStreamTransport()
	trErr.subErr = errors.New("stream unavailable")
	if _, err := ReadStreamBytes(context.Background(), trErr, goodTopic, 1024); !errors.Is(err, trErr.subErr) {
		t.Errorf("subscribe err = %v, want %v", err, trErr.subErr)
	}

	// Nil publisher/subscriber, bad topic, non-positive maxBytes, and publish error guards.
	if err := PublishStreamBytes(context.Background(), nil, goodTopic, []byte("x"), false); err == nil {
		t.Error("expected error for nil publisher")
	}
	if err := PublishStreamBytes(context.Background(), tr, "bad-topic", []byte("x"), false); err == nil {
		t.Error("expected error for invalid topic on publish")
	}
	if err := PublishStreamFile(context.Background(), tr, goodTopic, "/nonexistent-hatchery-file", 1024, false); err == nil {
		t.Error("expected error for missing file")
	}
	if err := PublishStreamFile(context.Background(), tr, goodTopic, "/nonexistent-hatchery-file", 0, false); err == nil {
		t.Error("expected error for non-positive maxBytes on PublishStreamFile")
	}
	trPubErr := newMemStreamTransport()
	trPubErr.pubErr = errors.New("publish failed")
	if err := PublishStreamBytes(context.Background(), trPubErr, goodTopic, []byte("x"), false); !errors.Is(err, trPubErr.pubErr) {
		t.Errorf("publish err = %v, want %v", err, trPubErr.pubErr)
	}
	if _, err := ReadStreamBytes(context.Background(), nil, goodTopic, 1024); err == nil {
		t.Error("expected error for nil subscriber")
	}
	if _, err := ReadStreamBytes(context.Background(), tr, "bad-topic", 1024); err == nil {
		t.Error("expected error for invalid topic on read")
	}
	if _, err := ReadStreamBytes(context.Background(), tr, goodTopic, 0); err == nil {
		t.Error("expected error for non-positive maxBytes on read")
	}

	// Malformed frame guards: too short, truncated data, out-of-order seq, unknown kind, bad EOF.
	badFrames := []struct {
		name  string
		frame []byte
	}{
		{"too-short", []byte{'D'}},
		{"truncated-data", []byte{'D', 0, 0}},
		{"out-of-order", []byte{'D', 0, 0, 0, 0, 2, 'a'}},
		{"unknown-kind", []byte{'X', 0, 0}},
		{"malformed-eof", []byte{'E', 0, 0}},
	}
	for _, bf := range badFrames {
		trBad := newMemStreamTransport()
		trBad.topics[goodTopic] = [][]byte{bf.frame}
		if _, err := ReadStreamBytes(context.Background(), trBad, goodTopic, 1024); err == nil {
			t.Errorf("expected error for malformed frame %s", bf.name)
		}
	}

	// Too many bundles & out-of-range MaxBytes.
	if err := ValidateStreamBundles([]StreamBundle{
		{Kind: StreamBundleKindDesign, Topic: goodTopic, TargetDir: StreamBundleTargetDesign, MaxBytes: -1},
	}); err == nil {
		t.Error("expected error for negative MaxBytes")
	}
	if err := ValidateStreamBundles(make([]StreamBundle, StreamMaxBundlesPerStep+1)); err == nil {
		t.Error("expected error for too many stream bundles")
	}
}
