package jobsdb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestBackoffPolicy_RetryTime(t *testing.T) {
	baseDelay := 100 * time.Millisecond
	maxDelay := time.Second
	policy := BackoffPolicy{Base: baseDelay, Max: maxDelay}

	start := time.Unix(1000, 0)

	// First failure waits exactly the base delay.
	assert.Equal(t, start.Add(100*time.Millisecond), policy.RetryTime(start, 1))
	// Exponential growth: 2x then 4x the base.
	assert.Equal(t, start.Add(200*time.Millisecond), policy.RetryTime(start, 2))
	assert.Equal(t, start.Add(400*time.Millisecond), policy.RetryTime(start, 3))
	// The delay is clamped at Max.
	assert.Equal(t, start.Add(maxDelay), policy.RetryTime(start, 5))
	assert.Equal(t, start.Add(maxDelay), policy.RetryTime(start, 10))
}

func TestBackoffPolicy_NonPositiveAttemptDefaultsToOne(t *testing.T) {
	policy := BackoffPolicy{Base: 10 * time.Second, Max: time.Minute}
	now := time.Unix(2000, 0)
	assert.Equal(t, now.Add(10*time.Second), policy.RetryTime(now, 0))
	assert.Equal(t, now.Add(10*time.Second), policy.RetryTime(now, -3))
}

func TestBackoffPolicy_ZeroBaseRetriesImmediately(t *testing.T) {
	policy := BackoffPolicy{}
	now := time.Unix(3000, 0)
	// No configured base means a failed job is immediately retryable.
	assert.Equal(t, now, policy.RetryTime(now, 4))
}

func TestIsTerminalState(t *testing.T) {
	assert.True(t, isTerminalState(SucceededState))
	assert.True(t, isTerminalState(FailedState))
	for _, s := range []string{WaitingState, WaitingRetryState, ExecutingState, AbortedState, ""} {
		assert.False(t, isTerminalState(s), "state %q must not be terminal", s)
	}
}
