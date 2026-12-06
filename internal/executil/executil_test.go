package executil

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"hatchery/internal/microvm"
)

func TestBoundedLogWriterTailLimitAndRedaction(t *testing.T) {
	var persisted bytes.Buffer
	w := NewBoundedLogWriter(&persisted, 24, 16, []string{"super-secret-token"})

	if _, err := w.Write([]byte("token=super-secret-token tail1234")); err != nil {
		t.Fatal(err)
	}
	if w.Written() != 24 {
		t.Fatalf("Written() = %d, want 24", w.Written())
	}
	if !w.Truncated() {
		t.Fatal("expected Truncated()=true")
	}
	if strings.Contains(persisted.String(), "super-secret-token") {
		t.Fatalf("persisted log leaked secret: %q", persisted.String())
	}
	if !strings.Contains(persisted.String(), microvm.RedactedPlaceholder) {
		t.Fatalf("persisted log missing redaction placeholder: %q", persisted.String())
	}
	if strings.Contains(w.Preview(), "super-secret-token") {
		t.Fatalf("preview leaked secret: %q", w.Preview())
	}
	if len(w.Preview()) != 16 {
		t.Fatalf("Preview() len = %d, want 16 (%q)", len(w.Preview()), w.Preview())
	}
}

func TestBoundedLogWriterLargeWrite(t *testing.T) {
	var persisted bytes.Buffer
	w := NewBoundedLogWriter(&persisted, 10, 8, nil)

	large := bytes.Repeat([]byte("x"), 100)
	if _, err := w.Write(large); err != nil {
		t.Fatal(err)
	}
	if w.Written() != 10 {
		t.Fatalf("Written() = %d, want 10", w.Written())
	}
	if len(w.Preview()) != 8 {
		t.Fatalf("Preview() len = %d, want 8", len(w.Preview()))
	}
}

func TestHatchetPreview(t *testing.T) {
	if got := HatchetPreview("ok\n"); got != "ok\n" {
		t.Fatalf("got %q", got)
	}
	if got := HatchetPreview("a\x00b"); !strings.Contains(got, "Binary") {
		t.Fatalf("expected binary placeholder, got %q", got)
	}
}

func TestWriteGitAskPass(t *testing.T) {
	dir := t.TempDir()
	path, err := WriteGitAskPass(dir)
	if err != nil {
		t.Fatalf("WriteGitAskPass() error = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if info.Mode().Perm() != 0700 {
		t.Fatalf("mode = %o, want 0700", info.Mode().Perm())
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !strings.Contains(string(content), "GIT_TOKEN") || !strings.Contains(string(content), "FORGEJO_TOKEN") {
		t.Fatalf("unexpected script content: %s", content)
	}
}
