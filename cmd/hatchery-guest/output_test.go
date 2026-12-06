//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"hatchery/internal/microvm"
)

func TestLogBufferWriteAndFlush(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "disk-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var buf logBuffer
	if n, err := buf.Write([]byte("hello ")); err != nil || n != 6 {
		t.Fatalf("Write 1 = (%d, %v), want (6, nil)", n, err)
	}
	pos, truncated, err := buf.flush(f, 0, 0)
	if err != nil || pos != 6 || truncated {
		t.Fatalf("flush 1 = (%d, %v, %v), want (6, false, nil)", pos, truncated, err)
	}

	if n, err := buf.Write([]byte("world")); err != nil || n != 5 {
		t.Fatalf("Write 2 = (%d, %v), want (5, nil)", n, err)
	}
	pos, truncated, err = buf.flush(f, 0, pos)
	if err != nil || pos != 11 || truncated {
		t.Fatalf("flush 2 = (%d, %v, %v), want (11, false, nil)", pos, truncated, err)
	}

	got := make([]byte, 11)
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello world" {
		t.Fatalf("flushed data = %q, want %q", got, "hello world")
	}

	if _, _, err := buf.flush(f, 0, microvm.MaxLogBytes+1); err == nil {
		t.Fatal("expected error when previous offset exceeds MaxLogBytes")
	}
}

func TestLogBufferTruncation(t *testing.T) {
	var buf logBuffer
	buf.data = make([]byte, microvm.MaxLogBytes-2)
	n, err := buf.Write([]byte("abcd"))
	if err != nil || n != 4 {
		t.Fatalf("Write = (%d, %v), want (4, nil)", n, err)
	}
	if !buf.truncated || len(buf.data) != microvm.MaxLogBytes {
		t.Fatalf("truncated=%v len=%d, want (true, %d)", buf.truncated, len(buf.data), microvm.MaxLogBytes)
	}
}

func TestGuestLogsFlush(t *testing.T) {
	disk, err := os.Create(filepath.Join(t.TempDir(), "result.img"))
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	if err := disk.Truncate(microvm.StderrOffset + 4096); err != nil {
		t.Fatal(err)
	}

	logs := &guestLogs{disk: disk}
	_, _ = logs.stdout.Write([]byte("stdout-line\n"))
	_, _ = logs.stderr.Write([]byte("stderr-line\n"))

	if err := logs.flush(); err != nil {
		t.Fatalf("flush 1: %v", err)
	}
	p, err := microvm.ReadProgress(disk)
	if err != nil {
		t.Fatalf("ReadProgress: %v", err)
	}
	if p.Sequence != 1 || p.Stdout != 12 || p.Stderr != 12 || p.Truncated {
		t.Fatalf("progress = %+v", p)
	}

	out := make([]byte, 12)
	_, _ = disk.ReadAt(out, microvm.StdoutOffset)
	if string(out) != "stdout-line\n" {
		t.Fatalf("stdout on disk = %q", out)
	}
}

func TestArchiveWriterLimit(t *testing.T) {
	var dst bytes.Buffer
	w := &archiveWriter{w: &dst, size: microvm.MaxArchiveBytes - 4}

	if n, err := w.Write([]byte("abcd")); err != nil || n != 4 || w.full {
		t.Fatalf("Write within limit = (%d, %v, full=%v)", n, err, w.full)
	}
	if _, err := w.Write([]byte("x")); err == nil || !w.full {
		t.Fatalf("Write exceeding limit = (err=%v, full=%v), want error and full=true", err, w.full)
	}
}
