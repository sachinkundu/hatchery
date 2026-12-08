package retry

import "time"

// BackoffDelay computes bounded exponential backoff for a 1-based retry attempt.
func BackoffDelay(attempt int, base, maxDelay time.Duration) time.Duration {
	if attempt <= 0 || base <= 0 {
		return 0
	}
	delay := base
	for i := 1; i < attempt; i++ {
		if maxDelay > 0 && delay >= maxDelay {
			return maxDelay
		}
		if delay > time.Duration(1<<62) {
			delay = time.Duration(1<<63 - 1)
			break
		}
		delay *= 2
	}
	if maxDelay > 0 && delay > maxDelay {
		return maxDelay
	}
	return delay
}

// JitteredCeiling applies deterministic bounded offset within [0, maxDelay].
func JitteredCeiling(delay, jitter, maxDelay time.Duration, offsetSign int) time.Duration {
	out := delay
	if jitter > 0 {
		if offsetSign >= 0 {
			out += jitter
		} else {
			out -= jitter
		}
	}
	if out < 0 {
		return 0
	}
	if maxDelay > 0 && out > maxDelay {
		return maxDelay
	}
	return out
}
