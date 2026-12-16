package microvm

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"regexp"
	"strings"
)

const (
	// StreamChunkMaxBytes caps each binary frame well below Hatchet's ~4 MiB
	// inline gRPC stream limit so frames never require REST payload offload.
	StreamChunkMaxBytes = 512 << 10

	// StreamMaxBundlesPerStep bounds the number of input stream bundles attached
	// to a single remote sandbox step.
	StreamMaxBundlesPerStep = 4

	// StreamDefaultMaxBundleBytes caps raw streamed tar.gz bundle transfers.
	StreamDefaultMaxBundleBytes int64 = 32 << 20

	// StreamBundleKindDesign identifies an approved design mockup archive.
	StreamBundleKindDesign = "design"
	// StreamBundleKindLinear identifies a hydrated Linear context archive.
	StreamBundleKindLinear = "linear"

	// StreamBundleTargetDesign is the scratch-relative target for approved design bundles.
	StreamBundleTargetDesign = ScratchSubpathDesign + "/approved"
	// StreamBundleDesignWalkthroughFile is the required walkthrough Markdown file inside an approved design bundle.
	StreamBundleDesignWalkthroughFile = "walkthrough.md"
	// StreamBundleTargetLinear is the scratch-relative target for Linear context bundles.
	StreamBundleTargetLinear = ScratchSubpathLinear

	streamFrameData byte = 'D'
	streamFrameEOF  byte = 'E'

	streamEncodingRaw  byte = 0
	streamEncodingGzip byte = 1

	streamDataHeaderLen = 6  // [kind:1][enc:1][seq:4]
	streamEOFHeaderLen  = 46 // [kind:1][enc:1][chunks:4][rawSize:8][sha256:32]
)

var (
	streamTopicPattern = regexp.MustCompile(`^ios:(?:log|bundle):[a-zA-Z0-9._:-]{1,180}$`)
	streamNoncePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{8,64}$`)
)

// StreamBundle describes a validated tar.gz archive published to a Hatchet
// Durable Stream topic for direct workspace extraction on remote workers.
type StreamBundle struct {
	Kind      string `json:"kind"`
	Topic     string `json:"topic"`
	TargetDir string `json:"target_dir"`
	MaxBytes  int64  `json:"max_bytes,omitempty"`
}

// StreamPublisher publishes binary frames to a durable stream topic.
type StreamPublisher interface {
	Publish(ctx context.Context, topic string, message []byte) error
}

// StreamSubscriber reads binary frames from a durable stream topic and can
// advance/reset a consumed one-shot topic.
type StreamSubscriber interface {
	Subscribe(ctx context.Context, topic string) iter.Seq2[[]byte, error]
	Reset(ctx context.Context, topic string) error
}

// StreamTransport combines durable stream publishing and reading.
type StreamTransport interface {
	StreamPublisher
	StreamSubscriber
}

// ValidStreamTopic reports whether topic matches Hatchery's strict iOS transfer topic format.
func ValidStreamTopic(topic string) bool {
	return streamTopicPattern.MatchString(strings.TrimSpace(topic))
}

// LogStreamTopic returns the validated durable stream topic name for a macOS job log file.
func LogStreamTopic(jobID, name string) (string, error) {
	cleanID := strings.TrimSpace(jobID)
	if !ValidJobID(cleanID) {
		return "", fmt.Errorf("invalid job ID %q for log stream", jobID)
	}
	cleanName := strings.TrimSpace(name)
	if cleanName != "stdout.log" && cleanName != "stderr.log" {
		return "", fmt.Errorf("unsupported log stream name %q", name)
	}
	return fmt.Sprintf("ios:log:%s:%s", cleanID, cleanName), nil
}

// BundleStreamTopic returns a validated durable stream topic name for an input archive bundle.
func BundleStreamTopic(kind, nonce string) (string, error) {
	cleanKind := strings.TrimSpace(kind)
	if cleanKind != StreamBundleKindDesign && cleanKind != StreamBundleKindLinear {
		return "", fmt.Errorf("unsupported stream bundle kind %q", kind)
	}
	cleanNonce := strings.TrimSpace(nonce)
	if !streamNoncePattern.MatchString(cleanNonce) {
		return "", fmt.Errorf("invalid stream bundle nonce %q", nonce)
	}
	return fmt.Sprintf("ios:bundle:%s:%s", cleanKind, cleanNonce), nil
}

// ValidateStreamBundle enforces strict allowlists on bundle kind, target directory, topic, and size.
func ValidateStreamBundle(b StreamBundle) error {
	switch b.Kind {
	case StreamBundleKindDesign:
		if b.TargetDir != StreamBundleTargetDesign {
			return fmt.Errorf("stream bundle kind %q must target %q", b.Kind, StreamBundleTargetDesign)
		}
	case StreamBundleKindLinear:
		if b.TargetDir != StreamBundleTargetLinear {
			return fmt.Errorf("stream bundle kind %q must target %q", b.Kind, StreamBundleTargetLinear)
		}
	default:
		return fmt.Errorf("unsupported stream bundle kind %q", b.Kind)
	}
	if !strings.HasPrefix(b.Topic, "ios:bundle:") || !ValidStreamTopic(b.Topic) {
		return fmt.Errorf("invalid stream bundle topic %q", b.Topic)
	}
	if b.MaxBytes < 0 || b.MaxBytes > StreamDefaultMaxBundleBytes {
		return fmt.Errorf("stream bundle max_bytes %d out of range", b.MaxBytes)
	}
	return nil
}

// ValidateStreamBundles validates all stream bundles attached to a step request.
func ValidateStreamBundles(bundles []StreamBundle) error {
	if len(bundles) > StreamMaxBundlesPerStep {
		return fmt.Errorf("too many stream bundles (%d > %d)", len(bundles), StreamMaxBundlesPerStep)
	}
	seenTargets := make(map[string]struct{}, len(bundles))
	for _, b := range bundles {
		if err := ValidateStreamBundle(b); err != nil {
			return err
		}
		if _, dup := seenTargets[b.TargetDir]; dup {
			return fmt.Errorf("duplicate stream bundle target %q", b.TargetDir)
		}
		seenTargets[b.TargetDir] = struct{}{}
	}
	return nil
}

// PublishStreamFile reads up to maxBytes from path and publishes it to topic.
func PublishStreamFile(ctx context.Context, pub StreamPublisher, topic, path string, maxBytes int64, compress bool) error {
	if maxBytes <= 0 {
		return errors.New("stream maxBytes must be positive")
	}
	f, err := os.Open(path) //nolint:gosec // caller passes validated job artifact path
	if err != nil {
		return fmt.Errorf("open stream file: %w", err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return fmt.Errorf("read stream file: %w", err)
	}
	return PublishStreamBytes(ctx, pub, topic, data, compress)
}

// PublishStreamBytes frames data (optionally gzip-compressed) into bounded binary chunks
// followed by an integrity-checked EOF frame on the given durable stream topic.
func PublishStreamBytes(ctx context.Context, pub StreamPublisher, topic string, data []byte, compress bool) error {
	if pub == nil {
		return errors.New("stream publisher is nil")
	}
	if !ValidStreamTopic(topic) {
		return fmt.Errorf("invalid stream topic %q", topic)
	}

	rawSum := sha256.Sum256(data)
	encoding := streamEncodingRaw
	wire := data
	if compress {
		compressed, err := gzipBytes(data)
		if err != nil {
			return fmt.Errorf("compress stream payload: %w", err)
		}
		encoding = streamEncodingGzip
		wire = compressed
	}

	var seq uint32
	for off := 0; off < len(wire); off += StreamChunkMaxBytes {
		end := min(off+StreamChunkMaxBytes, len(wire))
		frame := make([]byte, streamDataHeaderLen+(end-off))
		frame[0] = streamFrameData
		frame[1] = encoding
		binary.BigEndian.PutUint32(frame[2:6], seq)
		copy(frame[streamDataHeaderLen:], wire[off:end])
		if err := pub.Publish(ctx, topic, frame); err != nil {
			return fmt.Errorf("publish stream chunk %d to %s: %w", seq, topic, err)
		}
		seq++
	}

	eof := make([]byte, streamEOFHeaderLen)
	eof[0] = streamFrameEOF
	eof[1] = encoding
	binary.BigEndian.PutUint32(eof[2:6], seq)
	binary.BigEndian.PutUint64(eof[6:14], uint64(len(data)))
	copy(eof[14:46], rawSum[:])
	if err := pub.Publish(ctx, topic, eof); err != nil {
		return fmt.Errorf("publish stream EOF to %s: %w", topic, err)
	}
	return nil
}

// ReadStreamBytes subscribes to a framed one-shot durable stream topic, verifies sequence,
// size limits, and SHA-256 integrity, returns the original bytes, and best-effort resets the topic.
func ReadStreamBytes(ctx context.Context, sub StreamSubscriber, topic string, maxBytes int64) ([]byte, error) {
	if sub == nil {
		return nil, errors.New("stream subscriber is nil")
	}
	if !ValidStreamTopic(topic) {
		return nil, fmt.Errorf("invalid stream topic %q", topic)
	}
	if maxBytes <= 0 {
		return nil, errors.New("stream maxBytes must be positive")
	}

	wire, meta, err := collectStreamFrames(ctx, sub, topic, maxBytes)
	if err != nil {
		return nil, err
	}

	decoded, err := decodeStreamPayload(wire, meta, maxBytes)
	if err != nil {
		return nil, err
	}

	_ = sub.Reset(ctx, topic)
	return decoded, nil
}

type streamEOFMeta struct {
	encoding    byte
	totalChunks uint32
	rawSize     uint64
	sha256Sum   [32]byte
}

func collectStreamFrames(ctx context.Context, sub StreamSubscriber, topic string, maxBytes int64) ([]byte, streamEOFMeta, error) {
	var (
		wireBuf     bytes.Buffer
		expectedSeq uint32
		wireCap     = maxBytes + (64 << 10) // allow slight gzip header overhead for incompressible data
	)

	for payload, err := range sub.Subscribe(ctx, topic) {
		if err != nil {
			return nil, streamEOFMeta{}, fmt.Errorf("subscribe stream %s: %w", topic, err)
		}
		if len(payload) < 2 {
			return nil, streamEOFMeta{}, fmt.Errorf("stream %s frame too short (%d bytes)", topic, len(payload))
		}
		switch payload[0] {
		case streamFrameData:
			if err := appendStreamDataFrame(&wireBuf, payload, topic, &expectedSeq, wireCap, maxBytes); err != nil {
				return nil, streamEOFMeta{}, err
			}
		case streamFrameEOF:
			meta, parseErr := parseStreamEOF(payload, topic, expectedSeq, maxBytes)
			if parseErr != nil {
				return nil, streamEOFMeta{}, parseErr
			}
			return wireBuf.Bytes(), meta, nil
		default:
			return nil, streamEOFMeta{}, fmt.Errorf("stream %s unknown frame kind %q", topic, payload[0])
		}
	}

	if ctx.Err() != nil {
		return nil, streamEOFMeta{}, fmt.Errorf("read stream %s: %w", topic, ctx.Err())
	}
	return nil, streamEOFMeta{}, fmt.Errorf("stream %s ended before EOF frame", topic)
}

func appendStreamDataFrame(
	wireBuf *bytes.Buffer,
	payload []byte,
	topic string,
	expectedSeq *uint32,
	wireCap, maxBytes int64,
) error {
	if len(payload) < streamDataHeaderLen {
		return fmt.Errorf("stream %s data frame truncated", topic)
	}
	seq := binary.BigEndian.Uint32(payload[2:6])
	if seq < *expectedSeq {
		return nil // ignore duplicate delivery
	}
	if seq != *expectedSeq {
		return fmt.Errorf("stream %s out-of-order chunk %d (want %d)", topic, seq, *expectedSeq)
	}
	chunk := payload[streamDataHeaderLen:]
	if int64(wireBuf.Len())+int64(len(chunk)) > wireCap {
		return fmt.Errorf("stream %s exceeds %d byte limit", topic, maxBytes)
	}
	wireBuf.Write(chunk)
	*expectedSeq++
	return nil
}

func parseStreamEOF(payload []byte, topic string, expectedSeq uint32, maxBytes int64) (streamEOFMeta, error) {
	if len(payload) != streamEOFHeaderLen {
		return streamEOFMeta{}, fmt.Errorf("stream %s malformed EOF frame (%d bytes)", topic, len(payload))
	}
	if maxBytes < 0 {
		return streamEOFMeta{}, errors.New("stream maxBytes must be non-negative")
	}
	meta := streamEOFMeta{
		encoding:    payload[1],
		totalChunks: binary.BigEndian.Uint32(payload[2:6]),
		rawSize:     binary.BigEndian.Uint64(payload[6:14]),
	}
	copy(meta.sha256Sum[:], payload[14:46])
	if meta.totalChunks != expectedSeq {
		return streamEOFMeta{}, fmt.Errorf("stream %s chunk count mismatch: got %d, want %d", topic, expectedSeq, meta.totalChunks)
	}
	if meta.rawSize > uint64(maxBytes) {
		return streamEOFMeta{}, fmt.Errorf("stream %s raw size %d exceeds limit %d", topic, meta.rawSize, maxBytes)
	}
	return meta, nil
}

func decodeStreamPayload(wire []byte, meta streamEOFMeta, maxBytes int64) ([]byte, error) {
	var decoded []byte
	switch meta.encoding {
	case streamEncodingRaw:
		decoded = wire
	case streamEncodingGzip:
		raw, err := gunzipBounded(wire, maxBytes)
		if err != nil {
			return nil, fmt.Errorf("decompress stream payload: %w", err)
		}
		decoded = raw
	default:
		return nil, fmt.Errorf("unsupported stream encoding %d", meta.encoding)
	}

	if uint64(len(decoded)) != meta.rawSize {
		return nil, fmt.Errorf("stream decoded size %d != expected %d", len(decoded), meta.rawSize)
	}
	if sum := sha256.Sum256(decoded); sum != meta.sha256Sum {
		return nil, errors.New("stream SHA-256 integrity mismatch")
	}
	return decoded, nil
}

func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(data); err != nil {
		_ = gz.Close()
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gunzipBounded(wire []byte, maxBytes int64) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(wire))
	if err != nil {
		return nil, err
	}
	defer func() { _ = gz.Close() }()

	out, err := io.ReadAll(io.LimitReader(gz, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > maxBytes {
		return nil, fmt.Errorf("decompressed payload exceeds %d byte limit", maxBytes)
	}
	return out, nil
}
