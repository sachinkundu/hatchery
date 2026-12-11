package executil

import (
	"bytes"
	"io"
	"strings"
	"sync"

	"hatchery/internal/microvm"
)

const maxObserverLineBytes = 4 << 20

// BoundedLogWriter writes up to Limit bytes of redacted output to Out while
// retaining the trailing PreviewLimit bytes for dashboard previews.
type BoundedLogWriter struct {
	mu           sync.Mutex
	out          io.Writer
	limit        int64
	previewLimit int
	redact       []string
	written      int64
	truncated    bool
	tailBuf      bytes.Buffer
	observer     func(line string)
	observerBuf  []byte
}

// NewBoundedLogWriter creates a BoundedLogWriter with sensible defaults for
// limit (microvm.MaxLogBytes) and previewLimit (microvm.PreviewBytes).
func NewBoundedLogWriter(out io.Writer, limit int64, previewLimit int, redact []string) *BoundedLogWriter {
	if limit <= 0 {
		limit = microvm.MaxLogBytes
	}
	if previewLimit <= 0 {
		previewLimit = microvm.PreviewBytes
	}
	return &BoundedLogWriter{
		out:          out,
		limit:        limit,
		previewLimit: previewLimit,
		redact:       redact,
	}
}

// SetLineObserver registers an optional thread-safe callback invoked with each
// complete newline-delimited, secret-redacted line written to the log writer.
func (w *BoundedLogWriter) SetLineObserver(fn func(line string)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.observer = fn
	w.observerBuf = nil
}

// FlushObserver delivers any trailing partial line buffered for the observer.
func (w *BoundedLogWriter) FlushObserver() {
	w.mu.Lock()
	obs := w.observer
	var line string
	if obs != nil && len(w.observerBuf) > 0 {
		line = microvm.RedactString(strings.TrimSuffix(string(w.observerBuf), "\r"), w.redact)
		w.observerBuf = nil
	}
	w.mu.Unlock()
	if obs != nil && line != "" {
		notifyLineObserver(obs, []string{line})
	}
}

func (w *BoundedLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	clean := microvm.RedactBytes(p, w.redact)
	if err := w.persist(clean); err != nil {
		w.mu.Unlock()
		return 0, err
	}
	w.appendPreview(clean)
	obs, lines := w.collectObserverLinesLocked(clean)
	w.mu.Unlock()

	notifyLineObserver(obs, lines)
	return len(p), nil
}

func (w *BoundedLogWriter) collectObserverLinesLocked(clean []byte) (func(string), []string) {
	if w.observer == nil || len(clean) == 0 {
		return nil, nil
	}
	w.observerBuf = append(w.observerBuf, clean...)
	var lines []string
	for {
		idx := bytes.IndexByte(w.observerBuf, '\n')
		if idx < 0 {
			break
		}
		rawLine := strings.TrimSuffix(string(w.observerBuf[:idx]), "\r")
		lines = append(lines, microvm.RedactString(rawLine, w.redact))
		rem := len(w.observerBuf) - (idx + 1)
		if rem > 0 {
			copy(w.observerBuf, w.observerBuf[idx+1:])
		}
		w.observerBuf = w.observerBuf[:rem]
	}
	if len(w.observerBuf) > maxObserverLineBytes {
		w.observerBuf = w.observerBuf[len(w.observerBuf)-maxObserverLineBytes:]
	}
	return w.observer, lines
}

func notifyLineObserver(obs func(string), lines []string) {
	if obs == nil || len(lines) == 0 {
		return
	}
	for _, line := range lines {
		obs(line)
	}
}

func (w *BoundedLogWriter) persist(clean []byte) error {
	if len(clean) == 0 {
		return nil
	}
	if w.written >= w.limit {
		w.truncated = true
		return nil
	}
	keep := min(int64(len(clean)), w.limit-w.written)
	if w.out != nil {
		if _, err := w.out.Write(clean[:keep]); err != nil {
			return err
		}
	}
	w.written += keep
	if keep < int64(len(clean)) {
		w.truncated = true
	}
	return nil
}

func (w *BoundedLogWriter) appendPreview(clean []byte) {
	if len(clean) >= w.previewLimit {
		w.tailBuf.Reset()
		w.tailBuf.Write(clean[len(clean)-w.previewLimit:])
		return
	}
	if overflow := w.tailBuf.Len() + len(clean) - w.previewLimit; overflow > 0 {
		w.tailBuf.Next(overflow)
	}
	w.tailBuf.Write(clean)
}

// Written returns the number of bytes persisted to the underlying writer.
func (w *BoundedLogWriter) Written() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written
}

// Truncated reports whether output exceeded the capture limit.
func (w *BoundedLogWriter) Truncated() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.truncated
}

// Preview returns the trailing preview bytes.
func (w *BoundedLogWriter) Preview() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.tailBuf.String()
}

// HatchetPreview sanitizes output for Hatchet/PostgreSQL JSONB storage, which
// rejects NUL bytes even when escaped in JSON.
func HatchetPreview(output string) string {
	if strings.ContainsRune(output, 0) {
		return "[Binary output in the saved log]"
	}
	return output
}

var _ io.Writer = (*BoundedLogWriter)(nil)
