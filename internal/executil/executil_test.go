package executil

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"sync"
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

func TestBoundedLogWriterLineObserverAndRedaction(t *testing.T) {
	var persisted bytes.Buffer
	secretPrefix := "sk-mel-"
	secretSuffix := strings.Repeat("T3sT", 4)
	secret := secretPrefix + secretSuffix
	w := NewBoundedLogWriter(&persisted, 1024, 256, []string{secret})

	var (
		mu          sync.Mutex
		observed    []string
		seenWritten int64
	)
	w.SetLineObserver(func(line string) {
		// Calling Written() inside the callback verifies we do not hold w.mu during observer invocation.
		written := w.Written()
		mu.Lock()
		observed = append(observed, line)
		seenWritten = written
		mu.Unlock()
	})

	// Split both lines and the secret across multiple Write calls, including CRLF and trailing partial line.
	chunks := []string{
		"line1 token=" + secretPrefix,
		secretSuffix + "\r\nline2 ",
		"inline=" + secret + "\npartial-tail " + secret,
	}
	for _, chunk := range chunks {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatalf("Write(%q): %v", chunk, err)
		}
	}

	mu.Lock()
	beforeFlush := slices.Clone(observed)
	mu.Unlock()
	if len(beforeFlush) != 2 {
		t.Fatalf("observed before flush = %q, want 2 complete lines", beforeFlush)
	}

	w.FlushObserver()
	w.FlushObserver() // second flush must be a no-op

	mu.Lock()
	got := slices.Clone(observed)
	gotWritten := seenWritten
	mu.Unlock()

	want := []string{
		"line1 token=" + microvm.RedactedPlaceholder,
		"line2 inline=" + microvm.RedactedPlaceholder,
		"partial-tail " + microvm.RedactedPlaceholder,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("observed = %q, want %q", got, want)
	}
	if gotWritten <= 0 {
		t.Fatalf("expected positive Written() inside observer callback, got %d", gotWritten)
	}
	for _, line := range got {
		if strings.Contains(line, secret) {
			t.Fatalf("observer leaked secret in line %q", line)
		}
	}
}
