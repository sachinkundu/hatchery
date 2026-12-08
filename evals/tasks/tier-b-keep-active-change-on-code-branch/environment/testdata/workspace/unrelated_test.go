package limiter

import "testing"

func TestFormatBanner(t *testing.T) {
	if got := FormatBanner("gw"); got != "service=gw" {
		t.Fatalf("got %q, want service=gw", got)
	}
}
