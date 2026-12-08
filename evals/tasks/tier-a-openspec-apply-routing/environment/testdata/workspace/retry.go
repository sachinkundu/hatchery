package retry

import "time"

// BackoffDelay computes bounded exponential backoff for a 1-based retry attempt.
func BackoffDelay(attempt int, base, maxDelay time.Duration) time.Duration {
	return 0
}
