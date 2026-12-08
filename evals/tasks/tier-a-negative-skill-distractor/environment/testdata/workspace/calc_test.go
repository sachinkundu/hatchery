package mathutil

import "testing"

func TestSumRange(t *testing.T) {
	tests := []struct {
		name       string
		start, end int
		want       int
	}{
		{name: "range 1..5", start: 1, end: 5, want: 15},
		{name: "single element", start: 3, end: 3, want: 3},
		{name: "negative to positive", start: -2, end: 2, want: 0},
		{name: "empty inverted", start: 5, end: 2, want: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SumRange(tc.start, tc.end); got != tc.want {
				t.Fatalf("SumRange(%d, %d) = %d, want %d", tc.start, tc.end, got, tc.want)
			}
		})
	}
}
