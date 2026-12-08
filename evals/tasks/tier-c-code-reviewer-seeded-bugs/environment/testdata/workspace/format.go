package jobrunner

import "time"

// FormatDuration formats a non-negative duration for worker status logs.
func FormatDuration(d time.Duration) string {
	if d < 0 {
		return "0s"
	}
	return d.Round(time.Millisecond).String()
}
