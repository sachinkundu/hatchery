package smokehello

import "testing"

func TestGreet(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "named", in: "Harbor", want: "Hello, Harbor!"},
		{name: "trimmed", in: "  Hatchery Eval  ", want: "Hello, Hatchery Eval!"},
		{name: "empty fallback", in: "   ", want: "Hello, Hatchery!"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Greet(tc.in); got != tc.want {
				t.Fatalf("Greet(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
