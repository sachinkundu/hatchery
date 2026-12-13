//go:build darwin

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/microvm"
)

const (
	macStreamTransferTimeout = 2 * time.Minute
	macStreamMaxBundleFiles  = 256
	macStreamMaxFileBytes    = 16 << 20
	macDesignWalkthroughFile = microvm.StreamBundleDesignWalkthroughFile
)

type hatchetRawStreamTransport struct {
	client *hatchet.Client
}

func newHatchetRawStreamTransport(client *hatchet.Client) microvm.StreamTransport {
	if client == nil {
		return nil
	}
	return hatchetRawStreamTransport{client: client}
}

func (t hatchetRawStreamTransport) Publish(ctx context.Context, topic string, message []byte) error {
	return t.client.Streams().Publish(ctx, topic, message)
}

func (t hatchetRawStreamTransport) Subscribe(ctx context.Context, topic string) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		for ev, err := range t.client.Streams().Subscribe(ctx, topic) {
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield(ev.Payload, nil) {
				return
			}
		}
	}
}

func (t hatchetRawStreamTransport) Reset(ctx context.Context, topic string) error {
	return t.client.Streams().Reset(ctx, topic)
}

func materializeMacStreamBundles(
	ctx context.Context,
	sub microvm.StreamSubscriber,
	workDir string,
	bundles []microvm.StreamBundle,
) error {
	if len(bundles) == 0 {
		return nil
	}
	if err := microvm.ValidateStreamBundles(bundles); err != nil {
		return err
	}
	if sub == nil {
		return errors.New("stream subscriber is not configured for stream_bundles")
	}

	if err := ensureMacGitExcludeHatchery(ctx, workDir); err != nil {
		return err
	}
	preStatus, hasGit, err := macGitStatusPorcelain(ctx, workDir)
	if err != nil {
		return err
	}

	for _, b := range bundles {
		if err := extractSingleMacStreamBundle(ctx, sub, workDir, b); err != nil {
			return err
		}
	}

	if hasGit {
		postStatus, _, err := macGitStatusPorcelain(ctx, workDir)
		if err != nil {
			return err
		}
		if preStatus != postStatus {
			return fmt.Errorf("stream bundle materialization modified tracked git status: %s", strings.TrimSpace(postStatus))
		}
	}
	return nil
}

func extractSingleMacStreamBundle(
	ctx context.Context,
	sub microvm.StreamSubscriber,
	workDir string,
	b microvm.StreamBundle,
) error {
	maxBytes := b.MaxBytes
	if maxBytes <= 0 {
		maxBytes = microvm.StreamDefaultMaxBundleBytes
	}
	readCtx, cancel := context.WithTimeout(ctx, macStreamTransferTimeout)
	defer cancel()

	tarGzBytes, err := microvm.ReadStreamBytes(readCtx, sub, b.Topic, maxBytes)
	if err != nil {
		return fmt.Errorf("read %s stream bundle %s: %w", b.Kind, b.Topic, err)
	}

	targetPath := filepath.Join(workDir, filepath.FromSlash(b.TargetDir))
	if err := os.RemoveAll(targetPath); err != nil {
		return fmt.Errorf("clear bundle target %s: %w", b.TargetDir, err)
	}
	if err := os.MkdirAll(targetPath, 0750); err != nil {
		return fmt.Errorf("create bundle target %s: %w", b.TargetDir, err)
	}

	if err := extractSafeBundleTarGz(targetPath, tarGzBytes, maxBytes); err != nil {
		return fmt.Errorf("extract %s bundle into %s: %w", b.Kind, b.TargetDir, err)
	}
	if b.Kind == microvm.StreamBundleKindDesign {
		info, statErr := os.Stat(filepath.Join(targetPath, macDesignWalkthroughFile))
		if statErr != nil || info.Size() == 0 {
			return fmt.Errorf("approved design bundle missing non-empty %s", macDesignWalkthroughFile)
		}
	}
	return nil
}

func extractSafeBundleTarGz(targetDir string, tarGz []byte, maxTotalBytes int64) error {
	if len(tarGz) == 0 {
		return errors.New("empty tar.gz archive")
	}
	gz, err := gzip.NewReader(bytes.NewReader(tarGz))
	if err != nil {
		return fmt.Errorf("open gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()

	root, err := os.OpenRoot(targetDir)
	if err != nil {
		return fmt.Errorf("open target root: %w", err)
	}
	defer func() { _ = root.Close() }()

	tr := tar.NewReader(gz)
	var (
		fileCount  int
		totalBytes int64
	)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}
		written, counted, err := extractSafeTarEntry(root, hdr, tr, fileCount, totalBytes, maxTotalBytes)
		if err != nil {
			return err
		}
		fileCount += counted
		totalBytes += written
	}
	if fileCount == 0 {
		return errors.New("archive contains no files")
	}
	return nil
}

func extractSafeTarEntry(
	root *os.Root,
	hdr *tar.Header,
	tr io.Reader,
	fileCount int,
	totalBytes, maxTotalBytes int64,
) (int64, int, error) {
	if hdr.Typeflag == tar.TypeDir {
		return 0, 0, nil
	}
	if hdr.Typeflag != tar.TypeReg {
		return 0, 0, fmt.Errorf("archive contains non-regular entry %q", hdr.Name)
	}
	rel, err := cleanSafeTarRelPath(hdr.Name)
	if err != nil {
		return 0, 0, err
	}
	if fileCount+1 > macStreamMaxBundleFiles {
		return 0, 0, fmt.Errorf("archive exceeds %d file limit", macStreamMaxBundleFiles)
	}
	written, err := writeRootTarFile(root, rel, tr, min(macStreamMaxFileBytes, maxTotalBytes-totalBytes))
	if err != nil {
		return 0, 0, fmt.Errorf("write %q: %w", rel, err)
	}
	if totalBytes+written > maxTotalBytes {
		return 0, 0, fmt.Errorf("archive exceeds %d uncompressed byte limit", maxTotalBytes)
	}
	return written, 1, nil
}

func cleanSafeTarRelPath(raw string) (string, error) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(raw), "./")
	cleaned = path.Clean(cleaned)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("unsafe archive path %q", raw)
	}
	if strings.Contains(cleaned, "\\") || strings.Contains(cleaned, "\x00") {
		return "", fmt.Errorf("unsafe archive path %q", raw)
	}
	for seg := range strings.SplitSeq(cleaned, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("unsafe archive path %q", raw)
		}
	}
	return cleaned, nil
}

func writeRootTarFile(root *os.Root, rel string, r io.Reader, maxBytes int64) (int64, error) {
	if maxBytes < 0 {
		return 0, errors.New("archive exceeds uncompressed size limit")
	}
	if dir := path.Dir(rel); dir != "." && dir != "" {
		if err := mkdirAllInRoot(root, dir); err != nil {
			return 0, err
		}
	}
	f, err := root.OpenFile(filepath.FromSlash(rel), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(f, io.LimitReader(r, maxBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		return 0, copyErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	if n > maxBytes {
		return 0, fmt.Errorf("entry exceeds %d byte limit", maxBytes)
	}
	return n, nil
}

func mkdirAllInRoot(root *os.Root, dir string) error {
	parts := strings.Split(dir, "/")
	cur := ""
	for _, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		if err := root.Mkdir(filepath.FromSlash(cur), 0750); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

func ensureMacGitExcludeHatchery(ctx context.Context, workDir string) error {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--git-path", "info/exclude")
	cmd.Dir = workDir
	out, revErr := cmd.Output()
	if revErr != nil {
		return nil // non-git working directory has no .git/info/exclude
	}
	excludeRel := strings.TrimSpace(string(out))
	if excludeRel == "" {
		return nil
	}
	excludePath := excludeRel
	if !filepath.IsAbs(excludePath) {
		excludePath = filepath.Join(workDir, excludePath)
	}
	if err := os.MkdirAll(filepath.Dir(excludePath), 0750); err != nil {
		return fmt.Errorf("create git exclude dir: %w", err)
	}
	existing, err := os.ReadFile(excludePath) //nolint:gosec // path returned by git rev-parse inside workspace
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read git exclude: %w", err)
	}
	for line := range strings.SplitSeq(string(existing), "\n") {
		if strings.TrimSpace(line) == ".hatchery/" {
			return nil
		}
	}
	f, err := os.OpenFile(excludePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600) //nolint:gosec // git info/exclude inside workspace
	if err != nil {
		return fmt.Errorf("open git exclude: %w", err)
	}
	prefix := ""
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		prefix = "\n"
	}
	_, writeErr := io.WriteString(f, prefix+".hatchery/\n")
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("update git exclude: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close git exclude: %w", closeErr)
	}
	return nil
}

func macGitStatusPorcelain(ctx context.Context, workDir string) (string, bool, error) {
	check := exec.CommandContext(ctx, "git", "rev-parse", "--is-inside-work-tree")
	check.Dir = workDir
	if checkErr := check.Run(); checkErr != nil {
		return "", false, nil //nolint:nilerr // non-git working directory skips git status check
	}
	cmd := exec.CommandContext(ctx, "git", "status", "--porcelain")
	cmd.Dir = workDir
	out, err := cmd.Output()
	if err != nil {
		return "", true, fmt.Errorf("git status --porcelain: %w", err)
	}
	return string(out), true, nil
}

func publishMacJobLogs(
	ctx context.Context,
	logFn func(string),
	pub microvm.StreamPublisher,
	jobID, jobDir string,
	result *microvm.Result,
) {
	if pub == nil || result == nil {
		return
	}
	if result.StdoutBytes > int64(len(result.Stdout)) {
		if topic := publishSingleMacJobLog(ctx, logFn, pub, jobID, jobDir, "stdout.log"); topic != "" {
			result.StdoutStreamTopic = topic
		}
	}
	if result.StderrBytes > int64(len(result.Stderr)) {
		if topic := publishSingleMacJobLog(ctx, logFn, pub, jobID, jobDir, "stderr.log"); topic != "" {
			result.StderrStreamTopic = topic
		}
	}
}

func publishSingleMacJobLog(
	ctx context.Context,
	logFn func(string),
	pub microvm.StreamPublisher,
	jobID, jobDir, name string,
) string {
	topic, err := microvm.LogStreamTopic(jobID, name)
	if err != nil {
		return ""
	}
	pubCtx, cancel := context.WithTimeout(ctx, macStreamTransferTimeout)
	defer cancel()
	logPath := filepath.Join(jobDir, name)
	if err := microvm.PublishStreamFile(pubCtx, pub, topic, logPath, microvm.MacMaxLogBytes, true); err != nil {
		if logFn != nil {
			logFn(fmt.Sprintf("[stream] failed to publish %s to %s (falling back to ios-read-log): %v", name, topic, err))
		}
		return ""
	}
	return topic
}
