//go:build linux

package main

import (
	"bytes"
	"os"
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
