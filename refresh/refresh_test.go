package refresh

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	okx "github.com/tigusigalpa/okx-go"
)

// fakeSleep replaces the real backoff timer. It records every requested delay
// and optionally blocks until released, which lets tests drive backoff waits
// deterministically without sleeping in real time.
type fakeSleep struct {
	mu      sync.Mutex
	delays  []time.Duration
	block   chan struct{}
	release chan struct{}
}

func newFakeSleep() *fakeSleep {
	return &fakeSleep{release: make(chan struct{})}
}

func (f *fakeSleep) sleep(ctx context.Context, d time.Duration) error {
	f.mu.Lock()
	f.delays = append(f.delays, d)
	block := f.block
	f.mu.Unlock()

	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		case <-f.release:
		}
	}
	return ctx.Err()
}

func (f *fakeSleep) snapshot() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]time.Duration, len(f.delays))
	copy(out, f.delays)
	return out
}

func newTestGroup(t *testing.T, policy RetryPolicy) (*Group, *fakeSleep) {
	t.Helper()
	fs := newFakeSleep()
	return NewGroup(WithRetryPolicy(policy), func(g *Group) {
		g.sleep = fs.sleep
	}), fs
}

// waitForSlot polls until the slot for key is in flight, giving the leader
// goroutine time to reach its call without any real-time sleeping.
func waitForSlot(t *testing.T, g *Group, key string, wantWaiters int) {
	t.Helper()
	require.Eventually(t, func() bool {
		inFlight, waiters := g.SlotState(key)
		return inFlight && waiters >= wantWaiters
	}, 2*time.Second, time.Millisecond)
}

func TestDoSuccessRunsOnceAndReleasesSlot(t *testing.T) {
	g, _ := newTestGroup(t, RetryPolicy{MaxAttempts: 3, Backoffs: []time.Duration{time.Millisecond}})

	var calls int
	val, err := Do(g, context.Background(), "k", func(context.Context) (string, error) {
		calls++
		return "ok", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "ok", val)
	assert.Equal(t, 1, calls)

	inFlight, waiters := g.SlotState("k")
	assert.False(t, inFlight)
	assert.Zero(t, waiters)
}

func TestDoSingleFlightSharesOneRemoteResult(t *testing.T) {
	g, fs := newTestGroup(t, RetryPolicy{MaxAttempts: 1})
	fs.block = make(chan struct{})
	key := "GET /api/v5/market/ticker?instId=BTC-USDT"

	var calls int
	var mu sync.Mutex
	started := make(chan struct{})

	leader := make(chan result[string], 1)
	go func() {
		v, err := Do(g, context.Background(), key, func(context.Context) (string, error) {
			mu.Lock()
			calls++
			if calls == 1 {
				close(started)
			}
			mu.Unlock()
			fs.sleep(context.Background(), time.Hour) // block inside the "remote call"
			return "shared", nil
		})
		leader <- result[string]{val: v, err: err}
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("leader never started")
	}

	// Two more refresh requests for the same instId join the in-flight call.
	const waiters = 2
	errs := make(chan error, waiters)
	vals := make(chan string, waiters)
	for i := 0; i < waiters; i++ {
		go func() {
			v, err := Do(g, context.Background(), key, func(context.Context) (string, error) {
				t.Error("waiter must not issue its own remote request")
				return "", nil
			})
			errs <- err
			vals <- v
		}()
	}

	waitForSlot(t, g, key, waiters)

	// Release the leader; all three callers must observe the same outcome.
	close(fs.block)

	select {
	case r := <-leader:
		require.NoError(t, r.err)
		assert.Equal(t, "shared", r.val)
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not finish")
	}
	for i := 0; i < waiters; i++ {
		select {
		case err := <-errs:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("waiter did not finish")
		}
		select {
		case v := <-vals:
			assert.Equal(t, "shared", v)
		case <-time.After(2 * time.Second):
			t.Fatal("waiter value missing")
		}
	}

	mu.Lock()
	assert.Equal(t, 1, calls, "exactly one remote request for the whole group")
	mu.Unlock()

	require.Eventually(t, func() bool {
		inFlight, _ := g.SlotState(key)
		return !inFlight
	}, 2*time.Second, time.Millisecond)
}

func TestDoDistinctKeysDoNotCoalesce(t *testing.T) {
	g, fs := newTestGroup(t, RetryPolicy{MaxAttempts: 1})
	fs.block = make(chan struct{})

	var mu sync.Mutex
	seen := make(map[string]int)
	started := make(chan struct{}, 2)

	run := func(key string) {
		_, _ = Do(g, context.Background(), key, func(context.Context) (string, error) {
			mu.Lock()
			seen[key]++
			started <- struct{}{}
			mu.Unlock()
			fs.sleep(context.Background(), time.Hour)
			return key, nil
		})
	}
	go run("key-A")
	go run("key-B")

	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("both keys should start independently")
		}
	}
	close(fs.block)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return seen["key-A"] == 1 && seen["key-B"] == 1
	}, 2*time.Second, time.Millisecond)
}

func TestDoRetriesRateLimitAndSucceeds(t *testing.T) {
	policy := RetryPolicy{MaxAttempts: 4, Backoffs: []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond}}
	g, fs := newTestGroup(t, policy)

	var calls int
	val, err := Do(g, context.Background(), "k", func(context.Context) (int, error) {
		calls++
		if calls < 3 {
			return 0, errors.Join(okx.ErrRateLimited, errors.New("50011"))
		}
		return 42, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 42, val)
	assert.Equal(t, 3, calls)
	assert.Equal(t, []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}, fs.snapshot())
}

func TestDoExhaustedRateLimitReturnsTerminalError(t *testing.T) {
	policy := RetryPolicy{MaxAttempts: 3, Backoffs: []time.Duration{time.Millisecond, 2 * time.Millisecond}}
	g, fs := newTestGroup(t, policy)

	var calls int
	_, err := Do(g, context.Background(), "k", func(context.Context) (struct{}, error) {
		calls++
		return struct{}{}, errors.Join(okx.ErrRateLimited, errors.New("50011 too many requests"))
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRefreshExhausted)
	assert.ErrorIs(t, err, okx.ErrRateLimited)

	var exhausted *RefreshExhaustedError
	require.ErrorAs(t, err, &exhausted)
	assert.Equal(t, 3, exhausted.Attempts)
	assert.Equal(t, 3, calls)
	assert.Equal(t, []time.Duration{time.Millisecond, 2 * time.Millisecond}, fs.snapshot())
	assert.Contains(t, err.Error(), "rate-limit retry budget exhausted")
}

func TestDoNonRateLimitErrorsAreNotRetried(t *testing.T) {
	g, fs := newTestGroup(t, RetryPolicy{MaxAttempts: 4, Backoffs: []time.Duration{time.Millisecond}})
	terminal := errors.New("boom")

	var calls int
	_, err := Do(g, context.Background(), "k", func(context.Context) (struct{}, error) {
		calls++
		return struct{}{}, terminal
	})
	require.ErrorIs(t, err, terminal)
	assert.NotErrorIs(t, err, ErrRefreshExhausted)
	assert.Equal(t, 1, calls)
	assert.Empty(t, fs.snapshot(), "no backoff wait for non-rate-limit errors")
}

func TestDoCancellationDuringBackoffStopsWithoutNewRequest(t *testing.T) {
	policy := RetryPolicy{MaxAttempts: 5, Backoffs: []time.Duration{time.Hour}}
	g, fs := newTestGroup(t, policy)
	fs.block = make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	done := make(chan error, 1)
	go func() {
		_, err := Do(g, ctx, "k", func(context.Context) (struct{}, error) {
			calls++
			return struct{}{}, errors.Join(okx.ErrRateLimited, errors.New("50011"))
		})
		done <- err
	}()

	// Wait until the leader is parked in the first backoff wait.
	require.Eventually(t, func() bool {
		inFlight, _ := g.SlotState("k")
		return inFlight && len(fs.snapshot()) == 1
	}, 2*time.Second, time.Millisecond)

	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, ErrRefreshExhausted)
	case <-time.After(2 * time.Second):
		t.Fatal("canceled refresh did not return")
	}

	assert.Equal(t, 1, calls, "no new request after cancellation")
	require.Eventually(t, func() bool {
		inFlight, _ := g.SlotState("k")
		return !inFlight
	}, 2*time.Second, time.Millisecond)

	// The slot is reusable immediately: a fresh context starts a new refresh.
	val, err := Do(g, context.Background(), "k", func(context.Context) (string, error) {
		return "fresh", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "fresh", val)
}

func TestDoCancellationDuringRemoteCallReturnsContextError(t *testing.T) {
	policy := RetryPolicy{MaxAttempts: 3, Backoffs: []time.Duration{time.Millisecond}}
	g, fs := newTestGroup(t, policy)
	fs.block = make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	done := make(chan error, 1)
	go func() {
		_, err := Do(g, ctx, "k", func(callCtx context.Context) (struct{}, error) {
			calls++
			<-callCtx.Done() // emulate a request aborted by context
			return struct{}{}, callCtx.Err()
		})
		done <- err
	}()

	require.Eventually(t, func() bool {
		inFlight, _ := g.SlotState("k")
		return inFlight
	}, 2*time.Second, time.Millisecond)

	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("canceled refresh did not return")
	}
	assert.Equal(t, 1, calls)
	assert.Empty(t, fs.snapshot())
}

func TestDoWaiterContextCancellationDoesNotDisturbLeader(t *testing.T) {
	g, fs := newTestGroup(t, RetryPolicy{MaxAttempts: 1})
	fs.block = make(chan struct{})
	key := "k"

	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		_, _ = Do(g, context.Background(), key, func(context.Context) (string, error) {
			fs.sleep(context.Background(), time.Hour)
			return "done", nil
		})
	}()

	// Ensure the leader owns the slot before the waiter joins, otherwise the
	// waiter could legitimately become a leader of its own refresh.
	waitForSlot(t, g, key, 0)

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterErr := make(chan error, 1)
	go func() {
		_, err := Do(g, waiterCtx, key, func(context.Context) (string, error) {
			t.Error("waiter must not issue its own remote request")
			return "", nil
		})
		waiterErr <- err
	}()

	waitForSlot(t, g, key, 1)
	cancelWaiter()
	select {
	case err := <-waiterErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not return after cancellation")
	}

	// Leader is still in flight and can finish successfully.
	inFlight, _ := g.SlotState(key)
	assert.True(t, inFlight)
	close(fs.block)
	select {
	case <-leaderDone:
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not finish")
	}
}

func TestDoDeadlineExceededDuringBackoff(t *testing.T) {
	policy := RetryPolicy{MaxAttempts: 5, Backoffs: []time.Duration{time.Hour}}
	g, fs := newTestGroup(t, policy)
	fs.block = make(chan struct{})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	var calls int
	_, err := Do(g, ctx, "k", func(context.Context) (struct{}, error) {
		calls++
		return struct{}{}, errors.Join(okx.ErrRateLimited, errors.New("50011"))
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NotErrorIs(t, err, ErrRefreshExhausted)
	assert.Equal(t, 1, calls)

	require.Eventually(t, func() bool {
		inFlight, _ := g.SlotState("k")
		return !inFlight
	}, 2*time.Second, time.Millisecond)
}

func TestDoThreeOutcomesAreDistinguishable(t *testing.T) {
	rateLimited := errors.Join(okx.ErrRateLimited, errors.New("50011"))

	t.Run("success", func(t *testing.T) {
		g, _ := newTestGroup(t, RetryPolicy{MaxAttempts: 1})
		_, err := Do(g, context.Background(), "k", func(context.Context) (int, error) { return 1, nil })
		require.NoError(t, err)
	})

	t.Run("rate limit terminal", func(t *testing.T) {
		g, _ := newTestGroup(t, RetryPolicy{MaxAttempts: 1})
		_, err := Do(g, context.Background(), "k", func(context.Context) (int, error) { return 0, rateLimited })
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrRefreshExhausted)
		assert.ErrorIs(t, err, okx.ErrRateLimited)
		assert.NotErrorIs(t, err, context.Canceled)
	})

	t.Run("canceled", func(t *testing.T) {
		g, _ := newTestGroup(t, RetryPolicy{MaxAttempts: 1})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := Do(g, ctx, "k", func(context.Context) (int, error) { return 0, rateLimited })
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, ErrRefreshExhausted)
	})
}

func TestNewGroupNormalizesInvalidAttempts(t *testing.T) {
	g := NewGroup(WithRetryPolicy(RetryPolicy{MaxAttempts: 0}))
	assert.Equal(t, 1, g.policy.MaxAttempts)
}

func TestRequestKey(t *testing.T) {
	params := map[string]string{"limit": "100", "instId": "BTC-USDT", "bar": "1m"}
	got := RequestKey("GET", "/api/v5/market/candles", params)
	assert.Equal(t, "GET /api/v5/market/candles?bar=1m&instId=BTC-USDT&limit=100", got)

	// Map iteration order must not affect the identity.
	shuffled := map[string]string{}
	for k, v := range params {
		shuffled[k] = v
	}
	assert.Equal(t, got, RequestKey("GET", "/api/v5/market/candles", shuffled))

	assert.NotEqual(t,
		RequestKey("GET", "/api/v5/market/ticker", map[string]string{"instId": "BTC-USDT"}),
		RequestKey("GET", "/api/v5/market/ticker", map[string]string{"instId": "ETH-USDT"}),
	)
	assert.NotEqual(t,
		RequestKey("GET", "/api/v5/market/ticker", map[string]string{"instId": "BTC-USDT"}),
		RequestKey("GET", "/api/v5/market/candles", map[string]string{"instId": "BTC-USDT"}),
	)
}

type result[T any] struct {
	val T
	err error
}
