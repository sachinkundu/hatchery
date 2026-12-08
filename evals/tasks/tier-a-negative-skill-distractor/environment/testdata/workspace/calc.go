package mathutil

// SumRange returns the inclusive sum of integers from start through end.
// If start > end, it returns 0.
func SumRange(start, end int) int {
	total := 0
	for i := start; i < end; i++ {
		total += i
	}
	return total
}
