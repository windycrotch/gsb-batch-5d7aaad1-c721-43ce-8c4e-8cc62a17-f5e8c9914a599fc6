package scaler

import "time"

// Removal-retry backoff (the recycling chain's recovery contract): a deletion
// that keeps failing is retried by the periodic checks with an interval that
// grows with the consecutive failure count and is capped at 5 minutes, so a
// persistently broken runtime cannot make retries tighter and tighter while
// the runner's slot stays occupied.
const (
	// maxRemoveRetryBackoff is the ceiling on every removal retry interval.
	maxRemoveRetryBackoff = 5 * time.Minute
	// defaultRemoveRetry is the first retry delay when Options.RemoveRetry
	// is unset (New applies the same default to the option).
	defaultRemoveRetry = 10 * time.Second
)

// removeRetryBackoff returns the delay before the retry that follows the
// n-th consecutive failed removal (failures >= 1). The base doubles for each
// failure after the first and the result is capped at maxRemoveRetryBackoff.
// It is a pure function so the growth/cap sequence is directly testable.
func removeRetryBackoff(base time.Duration, failures int) time.Duration {
	if base <= 0 {
		base = defaultRemoveRetry
	}
	d := base
	for i := 1; i < failures; i++ {
		if d >= maxRemoveRetryBackoff/2 {
			return maxRemoveRetryBackoff
		}
		d *= 2
	}
	return min(d, maxRemoveRetryBackoff)
}
