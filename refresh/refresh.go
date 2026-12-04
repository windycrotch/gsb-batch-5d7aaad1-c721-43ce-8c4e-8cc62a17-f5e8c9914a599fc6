// Package refresh adds an orchestration layer on top of the public OKX
// market-data endpoints used for local cache refresh.
//
// It provides two guarantees on top of the plain SDK calls:
//
//   - Single-flight: concurrent refresh requests carrying the same request
//     identity (HTTP method, endpoint path and every business parameter,
//     including instId) share one in-flight remote call instead of each
//     issuing their own request.
//   - Bounded rate-limit retries: when the remote side answers with a
//     rate-limit error (OKX code 50011, mapped by the SDK to
//     okx.ErrRateLimited), the call is retried with a bounded backoff. Other
//     errors fail immediately without retry.
//
// The three terminal outcomes are deliberately distinguishable by callers:
//
//   - Success: a nil error.
//   - Cancellation: the caller's context was canceled (including while waiting
//     out a backoff). The returned error is the context's own error
//     (context.Canceled or context.DeadlineExceeded, matched with errors.Is),
//     and no further remote request is issued after cancellation. The
//     single-flight slot is released immediately, so the same instId can be
//     refreshed again right away.
//   - Rate-limit terminal state: the retry budget was exhausted. Callers can
//     detect it with errors.Is(err, ErrRefreshExhausted) while
//     errors.Is(err, okx.ErrRateLimited) still matches the underlying cause.
package refresh

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	okx "github.com/tigusigalpa/okx-go"
)

// RetryPolicy configures the bounded backoff applied after rate-limit
// responses.
type RetryPolicy struct {
	// MaxAttempts is the total number of remote attempts, including the
	// initial one. Values below 1 are treated as 1 (no retry).
	MaxAttempts int
	// Backoffs holds the delay waited before each retry. The delay before
	// retry number i (1-based) is Backoffs[min(i-1, len(Backoffs)-1)]; an
	// empty or exhausted list means a zero delay.
	Backoffs []time.Duration
}

// DefaultRetryPolicy retries up to three additional times (four attempts in
// total) with a capped exponential backoff.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts: 4,
		Backoffs:    []time.Duration{200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond},
	}
}

// backoff returns the delay before the retry with the given 1-based index.
func (p RetryPolicy) backoff(retryIndex int) time.Duration {
	if len(p.Backoffs) == 0 || retryIndex < 1 {
		return 0
	}
	idx := retryIndex - 1
	if idx >= len(p.Backoffs) {
		idx = len(p.Backoffs) - 1
	}
	return p.Backoffs[idx]
}

// ErrRefreshExhausted marks the terminal state where a refresh kept receiving
// rate-limit responses until its retry budget was used up.
var ErrRefreshExhausted = errors.New("refresh: rate-limit retry budget exhausted")

// RefreshExhaustedError is returned after the retry budget is spent on
// rate-limit responses. It wraps both ErrRefreshExhausted (for terminal-state
// detection) and the last rate-limit error (for cause inspection).
type RefreshExhaustedError struct {
	// Attempts is the number of remote attempts that were made.
	Attempts int
	// LastErr is the rate-limit error returned by the final attempt.
	LastErr error
}

// Error implements the error interface.
func (e *RefreshExhaustedError) Error() string {
	return ErrRefreshExhausted.Error() + " after " + strconv.Itoa(e.Attempts) + " attempts: " + e.LastErr.Error()
}

// Unwrap exposes the underlying rate-limit error to errors.Is/errors.As.
func (e *RefreshExhaustedError) Unwrap() []error {
	return []error{ErrRefreshExhausted, e.LastErr}
}

// Option customizes a Group.
type Option func(*Group)

// WithRetryPolicy overrides the default retry policy.
func WithRetryPolicy(policy RetryPolicy) Option {
	return func(g *Group) {
		g.policy = policy
	}
}

// call is the shared state of one in-flight refresh, keyed by request
// identity. All waiters for the same identity block on done and receive the
// same value and error.
type call struct {
	done chan struct{}
	// waiters counts the calls that joined the in-flight refresh instead of
	// starting their own. The leader itself is not counted.
	waiters int
	val     any
	err     error
}

// Group coordinates single-flight public market refreshes and applies the
// bounded rate-limit retry policy. A Group is safe for concurrent use and is
// intended to be long-lived; zero value is not usable, create one with
// NewGroup.
type Group struct {
	mu    sync.Mutex
	calls map[string]*call

	policy RetryPolicy
	// sleep waits for d or until ctx is canceled. It is a field so tests can
	// observe the backoff schedule without paying the real delays.
	sleep func(ctx context.Context, d time.Duration) error
}

// NewGroup creates a Group with the default retry policy unless overridden.
func NewGroup(opts ...Option) *Group {
	g := &Group{
		calls:  make(map[string]*call),
		policy: DefaultRetryPolicy(),
		sleep:  sleepWithContext,
	}
	for _, opt := range opts {
		opt(g)
	}
	if g.policy.MaxAttempts < 1 {
		g.policy.MaxAttempts = 1
	}
	return g
}

// SlotState reports whether a refresh for key is currently in flight and how
// many callers have joined it as waiters (the leader itself is not counted).
// It is mainly intended for tests and observability; the snapshot reflects the
// state at the instant of the call.
func (g *Group) SlotState(key string) (inFlight bool, waiters int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c, ok := g.calls[key]
	if !ok {
		return false, 0
	}
	return true, c.waiters
}

// Do executes fn with single-flight coordination for the given key and bounded
// retries on okx.ErrRateLimited.
//
// Concurrent Do calls with the same key share the leader's result. The leader
// runs fn against its own context; if that context is canceled while a remote
// attempt is in flight or during a backoff wait, Do returns the context error
// without issuing any further request and releases the key immediately.
// Waiters whose own context is canceled while blocked on the leader return
// their context error without disturbing the shared refresh.
//
// fn must be idempotent: every attempt (the initial one and every retry) is
// invoked with the exact same arguments, so request business parameters never
// change across retries.
func Do[T any](g *Group, ctx context.Context, key string, fn func(ctx context.Context) (T, error)) (T, error) {
	var zero T

	g.mu.Lock()
	if c, ok := g.calls[key]; ok {
		c.waiters++
		g.mu.Unlock()

		select {
		case <-c.done:
			if c.err != nil {
				return zero, c.err
			}
			return c.val.(T), nil
		case <-ctx.Done():
			return zero, ctx.Err()
		}
	}

	c := &call{done: make(chan struct{})}
	g.calls[key] = c
	g.mu.Unlock()

	anyFn := func(ctx context.Context) (any, error) {
		return fn(ctx)
	}
	c.val, c.err = g.execute(ctx, anyFn)

	g.mu.Lock()
	delete(g.calls, key)
	close(c.done)
	g.mu.Unlock()

	if c.err != nil {
		return zero, c.err
	}
	return c.val.(T), nil
}

// execute runs the retry loop for the leader of a single-flight slot.
func (g *Group) execute(ctx context.Context, fn func(ctx context.Context) (any, error)) (any, error) {
	var lastRateLimitErr error

	for attempt := 1; attempt <= g.policy.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		val, err := fn(ctx)
		if err == nil {
			return val, nil
		}

		// A context that has expired while the remote call was in flight takes
		// precedence: no further request must be issued and the slot must be
		// released straight away.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}

		if !errors.Is(err, okx.ErrRateLimited) {
			// Non-rate-limit errors are terminal and are not retried.
			return nil, err
		}
		lastRateLimitErr = err

		if attempt == g.policy.MaxAttempts {
			return nil, &RefreshExhaustedError{Attempts: attempt, LastErr: err}
		}

		// Bounded backoff. Context cancellation during the wait returns
		// immediately and guarantees no new request is sent.
		if waitErr := g.sleep(ctx, g.policy.backoff(attempt)); waitErr != nil {
			return nil, waitErr
		}
	}

	return nil, &RefreshExhaustedError{Attempts: g.policy.MaxAttempts, LastErr: lastRateLimitErr}
}

// sleepWithContext blocks for d, or until ctx is done, in which case it
// returns the context's error.
func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RequestKey builds the single-flight identity of a public request. It covers
// the HTTP method, the endpoint path and every business parameter, so calls
// for the same instId on the same endpoint coalesce while different instIds,
// endpoints or parameters (bar, limit, ...) stay separate.
//
// Parameters are sorted by name, which makes the key independent of map
// iteration order.
func RequestKey(method, path string, params map[string]string) string {
	var b strings.Builder
	b.Grow(len(method) + 1 + len(path) + 1)
	b.WriteString(method)
	b.WriteByte(' ')
	b.WriteString(path)

	if len(params) > 0 {
		keys := make([]string, 0, len(params))
		for k := range params {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		b.WriteByte('?')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte('&')
			}
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(params[k])
		}
	}
	return b.String()
}
