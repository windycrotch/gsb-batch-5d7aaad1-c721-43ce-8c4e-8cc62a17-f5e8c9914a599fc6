package configuration

import (
	"context"
	"math/rand/v2"
	"time"
)

// Reloader calls Load every Interval (± 10% jitter) and on Trigger, with a
// Timeout per load. After errors it backs off (doubling, capped at
// Interval). Interval 0: only on Trigger.
type Reloader struct {
	Config   Configuration
	Interval time.Duration
	Timeout  time.Duration
	trigger  chan struct{}
	wait     func(time.Duration) <-chan time.Time // tests
}

// NewReloader returns a Reloader for c.
func NewReloader(c Configuration, interval, timeout time.Duration) *Reloader {
	return &Reloader{Config: c, Interval: interval, Timeout: timeout, trigger: make(chan struct{}, 1), wait: time.After}
}

// Trigger asks for a load now (e.g. on SIGHUP); never blocks.
func (r *Reloader) Trigger() {
	select {
	case r.trigger <- struct{}{}:
	default:
	}
}

// Run loads until ctx ends.
func (r *Reloader) Run(ctx context.Context) {
	backoff := time.Duration(0)
	for {
		var tick <-chan time.Time
		if d := r.next(backoff); d > 0 {
			tick = r.wait(d)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		case <-r.trigger:
		}
		backoff = r.loadOnce(ctx, backoff)
	}
}

// next: the wait before the next load (0 = wait for a trigger only).
func (r *Reloader) next(backoff time.Duration) time.Duration {
	if backoff > 0 {
		return backoff
	}
	if r.Interval <= 0 {
		return 0
	}
	j := time.Duration(rand.Int64N(int64(r.Interval)/5+1)) - r.Interval/10
	return r.Interval + j
}

func (r *Reloader) loadOnce(ctx context.Context, backoff time.Duration) time.Duration {
	lctx := ctx
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		lctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	if err := r.Config.Load(lctx); err == nil {
		return 0
	}
	switch {
	case backoff == 0:
		backoff = 5 * time.Second
	default:
		backoff *= 2
	}
	if r.Interval > 0 && backoff > r.Interval {
		backoff = r.Interval
	}
	return backoff
}
