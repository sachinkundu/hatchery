package jobrunner

import (
	"testing"
	"time"
)

func TestFormatDuration(t *testing.T) {
	if got := FormatDuration(-time.Second); got != "0s" {
		t.Fatalf("got %q, want 0s", got)
	}
	if got := FormatDuration(1500 * time.Millisecond); got != "1.5s" {
		t.Fatalf("got %q, want 1.5s", got)
	}
}
