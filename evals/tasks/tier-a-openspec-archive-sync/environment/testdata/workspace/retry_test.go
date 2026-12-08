package retry

import (
	"testing"
	"time"
)

func TestBackoffAndJitter(t *testing.T) {
	if got := BackoffDelay(5, 100*time.Millisecond, 500*time.Millisecond); got != 500*time.Millisecond {
		t.Fatalf("got %v, want 500ms", got)
	}
	if got := JitteredCeiling(450*time.Millisecond, 100*time.Millisecond, 500*time.Millisecond, 1); got != 500*time.Millisecond {
		t.Fatalf("got %v, want 500ms", got)
	}
}
