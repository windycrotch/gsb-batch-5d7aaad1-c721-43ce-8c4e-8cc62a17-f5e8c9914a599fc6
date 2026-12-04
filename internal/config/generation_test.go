package config

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func generationTestBase() *Config {
	return &Config{
		Issuers: []IssuerConfig{{
			Issuer:    "https://token.actions.githubusercontent.com",
			Provider:  "github",
			Audiences: []string{"sts.amazonaws.com"},
		}},
		RoleSessionName: "gen-test",
		Cache:           &Cache{TTL: 0},
		RoleMappings: []RoleMapping{{
			Subject: Patterns{"org/repo"},
			Roles:   []RoleEntry{{Role: "arn:aws:iam::123456789012:role/Gen"}},
		}},
	}
}

// TestProvider_GenerationStampsEveryPublishedSnapshot pins the generation
// identity contract: static providers stamp one stable generation, a reload
// publishes a fresh monotonic generation on the swapped pointer, and a failed
// reload leaves the last-good generation in place.
func TestProvider_GenerationStampsEveryPublishedSnapshot(t *testing.T) {
	t.Run("static provider stamps once", func(t *testing.T) {
		cfg := generationTestBase()
		p := NewStaticProvider(cfg)
		assert.Equal(t, uint64(1), p.Get().Generation)
		assert.Same(t, cfg, p.Get())
		assert.Equal(t, "1", cfg.GenerationLabel())
	})

	t.Run("reload increments generation only on successful swap", func(t *testing.T) {
		var payload []byte = []byte(`{"role_mappings":[{"subject":"org/repo","roles":["arn:aws:iam::123456789012:role/A"]}]}`)
		p := NewProvider(generationTestBase(), time.Second, "json", func(context.Context) ([]byte, error) {
			return payload, nil
		})
		// The constructor stamps the pristine base as generation 1.
		require.Equal(t, uint64(1), p.Get().Generation)

		require.NoError(t, p.Refresh(context.Background()))
		first := p.Get()
		assert.Equal(t, uint64(2), first.Generation, "first successful refresh publishes generation 2")

		// Same bytes: the unchanged fast path keeps the same pointer/generation.
		require.NoError(t, p.Refresh(context.Background()))
		assert.Same(t, first, p.Get())
		assert.Equal(t, uint64(2), p.Get().Generation)

		// A rejected payload must not advance the generation or replace current.
		payload = []byte(`{"role_mappings":[{"subject":".*","roles":["arn:aws:iam::123456789012:role/B"]}]}`)
		err := p.Refresh(context.Background())
		require.Error(t, err)
		assert.Same(t, first, p.Get(), "failed reload keeps the last-good pointer")
		assert.Equal(t, uint64(2), p.Get().Generation)
		assert.Equal(t, int32(1), p.failures.Load())

		// A valid new payload publishes generation 3.
		payload = []byte(`{"role_mappings":[{"subject":"org/repo","roles":["arn:aws:iam::123456789012:role/B"]}]}`)
		require.NoError(t, p.Refresh(context.Background()))
		assert.Equal(t, uint64(3), p.Get().Generation)
		assert.NotSame(t, first, p.Get())
		assert.Equal(t, int32(0), p.failures.Load())
	})

	t.Run("fetch failure keeps last good", func(t *testing.T) {
		base := generationTestBase()
		fail := false
		p := NewProvider(base, time.Second, "json", func(context.Context) ([]byte, error) {
			if fail {
				return nil, errors.New("s3 unavailable")
			}
			return []byte(`{"role_mappings":[{"subject":"org/repo","roles":["arn:aws:iam::123456789012:role/A"]}]}`), nil
		})
		require.NoError(t, p.Refresh(context.Background()))
		good := p.Get()
		fail = true
		require.Error(t, p.Refresh(context.Background()))
		assert.Same(t, good, p.Get())
		assert.Equal(t, good.Generation, p.Get().Generation)
	})
}

// TestProvider_DueGateUsesInjectedClock verifies the interval gate advances
// with the injected clock (and stays conservative at t=0), so request-driven
// refreshes are deterministic in tests and immune to coarse wall clocks.
func TestProvider_DueGateUsesInjectedClock(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := NewProvider(generationTestBase(), time.Second, "json", nil, WithClock(func() time.Time { return now }))

	// No attempt yet: always due.
	assert.True(t, p.due(time.Second, false))

	// Store a snapshot of the attempt time; advancing the clock must not move it.
	attemptAt := now
	p.lastAttemptAt.Store(&attemptAt)
	p.lastAttempt.Store(attemptAt.UnixNano())
	// Same instant: not due for a positive interval, even a 1ns one.
	assert.False(t, p.due(time.Second, false))
	assert.False(t, p.due(time.Nanosecond, false), "a zero monotonic delta is never enough")

	now = now.Add(2 * time.Second)
	assert.True(t, p.due(time.Second, false), "after the interval elapses it is due")

	// Failure backoff stretches the wait: a fresh attempt snapshot with one
	// failure makes the gate wait 2x the interval.
	attemptAt = now
	p.lastAttemptAt.Store(&attemptAt)
	p.failures.Store(1)
	now = now.Add(time.Second)
	assert.False(t, p.due(time.Second, false), "one failure doubles the interval to 2s")
	now = now.Add(time.Second)
	assert.True(t, p.due(time.Second, false))
}

// TestPinnedConfigContextRoundTrip guards the request-context pin seam used by
// the AWS consumer so account/tag resolution stays on the request generation.
func TestPinnedConfigContextRoundTrip(t *testing.T) {
	cfg := generationTestBase()
	assert.Nil(t, PinnedConfigFromContext(context.Background()))
	ctx := WithPinnedConfig(context.Background(), cfg)
	assert.Same(t, cfg, PinnedConfigFromContext(ctx))
	assert.Equal(t, ctx, WithPinnedConfig(ctx, nil), "nil cfg does not replace the context")
}
