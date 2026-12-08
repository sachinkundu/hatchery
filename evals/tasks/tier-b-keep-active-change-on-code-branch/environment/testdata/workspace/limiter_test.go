package limiter

import (
	"testing"
	"time"
)

func TestFixedWindowLimiter(t *testing.T) {
	current := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	lim := NewFixedWindowLimiter(2, time.Minute, func() time.Time { return current })

	if lim.Allow("") {
		t.Fatal("expected empty key to be rejected")
	}
	if !lim.Allow("ip-1") {
		t.Fatal("expected first request to be allowed")
	}
	if !lim.Allow("ip-1") {
		t.Fatal("expected second request to be allowed")
	}
	if lim.Allow("ip-1") {
		t.Fatal("expected third request in window to be rejected")
	}
	if !lim.Allow("ip-2") {
		t.Fatal("expected separate key to have independent budget")
	}

	current = current.Add(time.Minute)
	if !lim.Allow("ip-1") {
		t.Fatal("expected request after window rollover to be allowed")
	}
}
