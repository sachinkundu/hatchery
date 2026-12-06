//go:build linux

package main

import (
	"fmt"
	"io"
	"os"
	"sync"

	"hatchery/internal/microvm"
)

type logBuffer struct {
	sync.Mutex
	data      []byte
	redact    []string
	truncated bool
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	clean := microvm.RedactBytes(p, b.redact)
	keep := min(len(clean), microvm.MaxLogBytes-len(b.data))
	b.data = append(b.data, clean[:keep]...)
	b.truncated = b.truncated || len(clean) > keep
	return len(p), nil
}

func (b *logBuffer) flush(w io.WriterAt, offset int64, previous uint64) (uint64, bool, error) {
	b.Lock()
	defer b.Unlock()
	if previous > microvm.MaxLogBytes {
		return 0, false, fmt.Errorf("log offset %d exceeds limit", previous)
	}
	if uint64(len(b.data)) > previous {
		_, err := w.WriteAt(b.data[previous:], offset+int64(previous))
		if err != nil {
			return 0, false, err
		}
	}
	return uint64(len(b.data)), b.truncated, nil
}

type guestLogs struct {
	disk           *os.File
	stdout, stderr logBuffer
	progress       microvm.Progress
}

func (l *guestLogs) setRedaction(secrets []string) {
	l.stdout.Lock()
	l.stdout.redact = secrets
	l.stdout.Unlock()
	l.stderr.Lock()
	l.stderr.redact = secrets
	l.stderr.Unlock()
}

func (l *guestLogs) flush() error {
	out, outTruncated, err := l.stdout.flush(l.disk, microvm.StdoutOffset, l.progress.Stdout)
	if err != nil {
		return err
	}
	in, inTruncated, err := l.stderr.flush(l.disk, microvm.StderrOffset, l.progress.Stderr)
	if err != nil {
		return err
	}
	// The runner reads committed lengths only after the new log bytes are visible.
	if err := l.disk.Sync(); err != nil {
		return err
	}
	l.progress = microvm.Progress{
		Sequence: l.progress.Sequence + 1, Stdout: out, Stderr: in,
		Truncated: outTruncated || inTruncated,
	}
	if err := microvm.WriteProgress(l.disk, l.progress); err != nil {
		return err
	}
	return l.disk.Sync()
}

type archiveWriter struct {
	w    io.Writer
	size int64
	full bool
}

func (w *archiveWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > microvm.MaxArchiveBytes-w.size {
		w.full = true
		return 0, fmt.Errorf("workspace archive exceeds %d bytes", microvm.MaxArchiveBytes)
	}
	n, err := w.w.Write(p)
	w.size += int64(n)
	return n, err
}
