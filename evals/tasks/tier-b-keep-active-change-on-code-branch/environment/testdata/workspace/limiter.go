package limiter

import (
	"sync"
	"time"
)

type windowEntry struct {
	start time.Time
	count int
}

// FixedWindowLimiter enforces a per-key request limit over a fixed duration.
type FixedWindowLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	now     func() time.Time
	entries map[string]windowEntry
}

// NewFixedWindowLimiter creates a FixedWindowLimiter with an optional clock function.
func NewFixedWindowLimiter(limit int, window time.Duration, now func() time.Time) *FixedWindowLimiter {
	if now == nil {
		now = time.Now
	}
	return &FixedWindowLimiter{
		limit:   limit,
		window:  window,
		now:     now,
		entries: make(map[string]windowEntry),
	}
}

// Allow reports whether a request for key is permitted in the current window.
func (l *FixedWindowLimiter) Allow(key string) bool {
	return false
}
