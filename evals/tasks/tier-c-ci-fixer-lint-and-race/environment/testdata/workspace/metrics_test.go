package metrics

import (
	"bytes"
	"errors"
	"sync"
	"testing"
)

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestCounterConcurrent(t *testing.T) {
	c := NewCounter()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				c.Inc("requests_total")
				_ = c.Get("requests_total")
			}
		}()
	}
	wg.Wait()
	if got := c.Get("requests_total"); got != 800 {
		t.Fatalf("got %d, want 800", got)
	}
}

func TestWritePrometheus(t *testing.T) {
	c := NewCounter()
	c.Inc("b")
	c.Inc("a")
	var buf bytes.Buffer
	if err := c.WritePrometheus(&buf); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if buf.String() != "a 1\nb 1\n" {
		t.Fatalf("got %q, want %q", buf.String(), "a 1\nb 1\n")
	}
	if err := c.WritePrometheus(errWriter{}); err == nil {
		t.Fatal("expected write error, got nil")
	}
}
