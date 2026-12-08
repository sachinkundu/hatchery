package retry

import (
	"testing"
	"time"
)

func TestBackoffDelay(t *testing.T) {
	tests := []struct {
		name     string
		attempt  int
		base     time.Duration
		maxDelay time.Duration
		want     time.Duration
	}{
		{name: "zero attempt", attempt: 0, base: 100 * time.Millisecond, maxDelay: time.Second, want: 0},
		{name: "negative base", attempt: 2, base: -10 * time.Millisecond, maxDelay: time.Second, want: 0},
		{name: "first attempt", attempt: 1, base: 100 * time.Millisecond, maxDelay: time.Second, want: 100 * time.Millisecond},
		{name: "third attempt", attempt: 3, base: 100 * time.Millisecond, maxDelay: time.Second, want: 400 * time.Millisecond},
		{name: "clamped", attempt: 5, base: 100 * time.Millisecond, maxDelay: 500 * time.Millisecond, want: 500 * time.Millisecond},
		{name: "overflow clamped", attempt: 100, base: 100 * time.Millisecond, maxDelay: 5 * time.Second, want: 5 * time.Second},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := BackoffDelay(tc.attempt, tc.base, tc.maxDelay); got != tc.want {
				t.Fatalf("BackoffDelay(%d, %v, %v) = %v, want %v", tc.attempt, tc.base, tc.maxDelay, got, tc.want)
			}
		})
	}
}
