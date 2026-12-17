//go:build darwin

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"hatchery/internal/microvm"
)

type fakeMacStreamTransport struct {
	mu       sync.Mutex
	topics   map[string][][]byte
	resetLog []string
	pubErr   error
}

func newFakeMacStreamTransport() *fakeMacStreamTransport {
	return &fakeMacStreamTransport{topics: make(map[string][][]byte)}
}

func (f *fakeMacStreamTransport) Publish(_ context.Context, topic string, message []byte) error {
	if f.pubErr != nil {
		return f.pubErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.topics[topic] = append(f.topics[topic], append([]byte(nil), message...))
	return nil
}

func (f *fakeMacStreamTransport) Subscribe(_ context.Context, topic string) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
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

func (f *fakeMacStreamTransport) Reset(_ context.Context, topic string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.topics, topic)
	f.resetLog = append(f.resetLog, topic)
	return nil
}

func buildTestTarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0644,
			Size:     int64(len(data)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%s): %v", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("Write(%s): %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	for _, args := range [][]string{
		{"add", "README.md"},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func TestMaterializeMacStreamBundles_DesignAndLinearRoundTrip(t *testing.T) {
	t.Parallel()

	jobDir := t.TempDir()
	workDir := filepath.Join(jobDir, "workspace")
	scratchDir := filepath.Join(jobDir, "scratch")
	if err := os.MkdirAll(workDir, 0750); err != nil {
		t.Fatal(err)
	}
	initTestGitRepo(t, workDir)

	tr := newFakeMacStreamTransport()
	designTopic, _ := microvm.BundleStreamTopic(microvm.StreamBundleKindDesign, "design-12345678")
	linearTopic, _ := microvm.BundleStreamTopic(microvm.StreamBundleKindLinear, "linear-12345678")

	designTar := buildTestTarGz(t, map[string][]byte{
		microvm.StreamBundleDesignWalkthroughFile: []byte("# Approved Design\n"),
		"assets/screen-1.png":                     []byte("png-bytes"),
	})
	linearTar := buildTestTarGz(t, map[string][]byte{
		"SAC-349.md":           []byte("# Linear Context\n"),
		"docs/prd.md":          []byte("# Product Spec\n"),
		"attachments/spec.pdf": []byte("%PDF-1.7 pdf-bytes"),
	})

	if err := microvm.PublishStreamBytes(context.Background(), tr, designTopic, designTar, false); err != nil {
		t.Fatalf("publish design: %v", err)
	}
	if err := microvm.PublishStreamBytes(context.Background(), tr, linearTopic, linearTar, false); err != nil {
		t.Fatalf("publish linear: %v", err)
	}

	bundles := []microvm.StreamBundle{
		{Kind: microvm.StreamBundleKindLinear, Topic: linearTopic, TargetDir: microvm.StreamBundleTargetLinear},
		{Kind: microvm.StreamBundleKindDesign, Topic: designTopic, TargetDir: microvm.StreamBundleTargetDesign},
	}
	if err := materializeMacStreamBundles(context.Background(), tr, scratchDir, bundles); err != nil {
		t.Fatalf("materializeMacStreamBundles: %v", err)
	}

	gotDesign, err := os.ReadFile(filepath.Join(scratchDir, microvm.StreamBundleTargetDesign, microvm.StreamBundleDesignWalkthroughFile))
	if err != nil || string(gotDesign) != "# Approved Design\n" {
		t.Fatalf("%s = %q, err=%v", microvm.StreamBundleDesignWalkthroughFile, gotDesign, err)
	}
	gotAsset, err := os.ReadFile(filepath.Join(scratchDir, microvm.StreamBundleTargetDesign, "assets/screen-1.png"))
	if err != nil || string(gotAsset) != "png-bytes" {
		t.Fatalf("asset = %q, err=%v", gotAsset, err)
	}
	gotLinear, err := os.ReadFile(filepath.Join(scratchDir, microvm.StreamBundleTargetLinear, "SAC-349.md"))
	if err != nil || string(gotLinear) != "# Linear Context\n" {
		t.Fatalf("linear = %q, err=%v", gotLinear, err)
	}
	gotDoc, err := os.ReadFile(filepath.Join(scratchDir, microvm.StreamBundleTargetLinear, "docs", "prd.md"))
	if err != nil || string(gotDoc) != "# Product Spec\n" {
		t.Fatalf("doc = %q, err=%v", gotDoc, err)
	}
	gotPDF, err := os.ReadFile(filepath.Join(scratchDir, microvm.StreamBundleTargetLinear, "attachments", "spec.pdf"))
	if err != nil || string(gotPDF) != "%PDF-1.7 pdf-bytes" {
		t.Fatalf("pdf = %q, err=%v", gotPDF, err)
	}

	// Verify the git workspace has zero .hatchery/ pollution and no .git/info/exclude hack.
	if _, err := os.Stat(filepath.Join(workDir, ".hatchery")); !os.IsNotExist(err) {
		t.Fatalf("unexpected .hatchery directory inside git workspace: err=%v", err)
	}
	excludeData, _ := os.ReadFile(filepath.Join(workDir, ".git", "info", "exclude"))
	if strings.Contains(string(excludeData), ".hatchery/") {
		t.Fatalf("unexpected .hatchery/ entry in .git/info/exclude: %q", string(excludeData))
	}
	statusCmd := exec.Command("git", "status", "--porcelain")
	statusCmd.Dir = workDir
	statusOut, err := statusCmd.Output()
	if err != nil || strings.TrimSpace(string(statusOut)) != "" {
		t.Fatalf("git status = %q (err=%v), want clean", string(statusOut), err)
	}
	if len(tr.resetLog) != 2 {
		t.Fatalf("expected 2 reset topics, got %+v", tr.resetLog)
	}
}

func TestMaterializeMacStreamBundles_RejectsUnsafeArchiveAndMissingDesignMD(t *testing.T) {
	t.Parallel()

	t.Run("rejects path traversal", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		tr := newFakeMacStreamTransport()
		topic, _ := microvm.BundleStreamTopic(microvm.StreamBundleKindLinear, "unsafe-12345678")
		badTar := buildTestTarGz(t, map[string][]byte{
			"../escape.txt": []byte("evil"),
		})
		_ = microvm.PublishStreamBytes(context.Background(), tr, topic, badTar, false)
		err := materializeMacStreamBundles(context.Background(), tr, workDir, []microvm.StreamBundle{
			{Kind: microvm.StreamBundleKindLinear, Topic: topic, TargetDir: microvm.StreamBundleTargetLinear},
		})
		if err == nil || !strings.Contains(err.Error(), "unsafe archive path") {
			t.Fatalf("err = %v, want unsafe archive path", err)
		}
	})

	t.Run("allows compressible linear bundle up to 40 MiB uncompressed", func(t *testing.T) {
		t.Parallel()
		scratchDir := t.TempDir()
		tr := newFakeMacStreamTransport()
		topic, _ := microvm.BundleStreamTopic(microvm.StreamBundleKindLinear, "large-12345678")
		// 3 x 10 MiB highly compressible files = 30 MiB uncompressed (> 25 MiB compressed limit, < 40 MiB uncompressed limit).
		bigChunk := bytes.Repeat([]byte("A"), 10<<20)
		largeTar := buildTestTarGz(t, map[string][]byte{
			"docs/part1.md":        bigChunk,
			"docs/part2.md":        bigChunk,
			"attachments/part3.md": bigChunk,
		})
		_ = microvm.PublishStreamBytes(context.Background(), tr, topic, largeTar, false)
		err := materializeMacStreamBundles(context.Background(), tr, scratchDir, []microvm.StreamBundle{
			{Kind: microvm.StreamBundleKindLinear, Topic: topic, TargetDir: microvm.StreamBundleTargetLinear, MaxBytes: 25 << 20},
		})
		if err != nil {
			t.Fatalf("expected 30 MiB uncompressed linear bundle to extract cleanly, got: %v", err)
		}
		info, statErr := os.Stat(filepath.Join(scratchDir, microvm.StreamBundleTargetLinear, "attachments", "part3.md"))
		if statErr != nil || info.Size() != 10<<20 {
			t.Fatalf("part3.md stat = %v (err=%v), want 10 MiB", info, statErr)
		}
	})

	t.Run("rejects disallowed linear context filenames and symlinks", func(t *testing.T) {
		t.Parallel()
		badNames := []string{
			".hidden.md",
			"attachments/.env",
			"attachments/evil.sh",
			"attachments/sub/nested.png",
			"docs/sub/nested.md",
			"other/file.md",
		}
		for _, badName := range badNames {
			scratchDir := t.TempDir()
			tr := newFakeMacStreamTransport()
			topic, _ := microvm.BundleStreamTopic(microvm.StreamBundleKindLinear, "badname-1234567")
			badTar := buildTestTarGz(t, map[string][]byte{badName: []byte("nope")})
			_ = microvm.PublishStreamBytes(context.Background(), tr, topic, badTar, false)
			err := materializeMacStreamBundles(context.Background(), tr, scratchDir, []microvm.StreamBundle{
				{Kind: microvm.StreamBundleKindLinear, Topic: topic, TargetDir: microvm.StreamBundleTargetLinear},
			})
			if err == nil || !strings.Contains(err.Error(), "disallowed entry") {
				t.Errorf("badName=%q: err = %v, want disallowed entry", badName, err)
			}
		}

		// Symlink entry inside linear bundle must also be rejected.
		scratchDir := t.TempDir()
		tr := newFakeMacStreamTransport()
		topic, _ := microvm.BundleStreamTopic(microvm.StreamBundleKindLinear, "symlink-1234567")
		var symBuf bytes.Buffer
		gz := gzip.NewWriter(&symBuf)
		tw := tar.NewWriter(gz)
		_ = tw.WriteHeader(&tar.Header{
			Name:     "attachments/link.pdf",
			Typeflag: tar.TypeSymlink,
			Linkname: "/etc/passwd",
			Mode:     0777,
		})
		_ = tw.Close()
		_ = gz.Close()
		_ = microvm.PublishStreamBytes(context.Background(), tr, topic, symBuf.Bytes(), false)
		err := materializeMacStreamBundles(context.Background(), tr, scratchDir, []microvm.StreamBundle{
			{Kind: microvm.StreamBundleKindLinear, Topic: topic, TargetDir: microvm.StreamBundleTargetLinear},
		})
		if err == nil || !strings.Contains(err.Error(), "non-regular entry") {
			t.Fatalf("symlink err = %v, want non-regular entry", err)
		}
	})

	t.Run("rejects design bundle without walkthrough.md", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		tr := newFakeMacStreamTransport()
		topic, _ := microvm.BundleStreamTopic(microvm.StreamBundleKindDesign, "nodesign-123456")
		noDesignTar := buildTestTarGz(t, map[string][]byte{
			"assets/shot.png": []byte("png"),
		})
		_ = microvm.PublishStreamBytes(context.Background(), tr, topic, noDesignTar, false)
		err := materializeMacStreamBundles(context.Background(), tr, workDir, []microvm.StreamBundle{
			{Kind: microvm.StreamBundleKindDesign, Topic: topic, TargetDir: microvm.StreamBundleTargetDesign},
		})
		if err == nil || !strings.Contains(err.Error(), microvm.StreamBundleDesignWalkthroughFile) {
			t.Fatalf("err = %v, want missing %s error", err, microvm.StreamBundleDesignWalkthroughFile)
		}
	})
}

func TestPublishMacJobLogs_StreamsLargeLogsAndFallsBackOnError(t *testing.T) {
	t.Parallel()

	jobID := "64ab3177-23eb-4f5f-a20c-3d3ed1f191fd"
	jobDir := t.TempDir()
	largeStdout := strings.Repeat("stream-json-line\n", 1000)
	if err := os.WriteFile(filepath.Join(jobDir, "stdout.log"), []byte(largeStdout), 0600); err != nil {
		t.Fatalf("write stdout.log: %v", err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "stderr.log"), []byte("tiny"), 0600); err != nil {
		t.Fatalf("write stderr.log: %v", err)
	}

	tr := newFakeMacStreamTransport()
	res := microvm.Result{
		ID:          jobID,
		Stdout:      largeStdout[:256],
		StdoutBytes: int64(len(largeStdout)),
		Stderr:      "tiny",
		StderrBytes: 4,
	}
	publishMacJobLogs(context.Background(), nil, tr, jobID, jobDir, &res)
	if res.StdoutStreamTopic == "" {
		t.Fatal("expected StdoutStreamTopic to be set for truncated stdout")
	}
	if res.StderrStreamTopic != "" {
		t.Fatalf("expected empty StderrStreamTopic for inline stderr, got %q", res.StderrStreamTopic)
	}

	got, err := microvm.ReadStreamBytes(context.Background(), tr, res.StdoutStreamTopic, microvm.MacMaxLogBytes)
	if err != nil {
		t.Fatalf("ReadStreamBytes: %v", err)
	}
	if string(got) != largeStdout {
		t.Fatalf("decoded log mismatch: got %d bytes, want %d", len(got), len(largeStdout))
	}

	// Publish failure is non-fatal and leaves topic empty so homedesktop falls back to ios-read-log.
	var logged string
	tr.pubErr = errors.New("stream down")
	resFallback := microvm.Result{ID: jobID, Stdout: "a", StdoutBytes: int64(len(largeStdout))}
	publishMacJobLogs(context.Background(), func(msg string) { logged = msg }, tr, jobID, jobDir, &resFallback)
	if resFallback.StdoutStreamTopic != "" {
		t.Fatalf("expected empty topic on publish error, got %q", resFallback.StdoutStreamTopic)
	}
	if !strings.Contains(logged, "falling back to ios-read-log") {
		t.Fatalf("expected fallback warning log, got %q", logged)
	}
}
