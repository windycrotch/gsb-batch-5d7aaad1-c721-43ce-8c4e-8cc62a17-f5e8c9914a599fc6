// Runner timeouts (rfc GHA-026, runner.timeouts): lifetime, idle, start,
// job; the removal timeout is RemoveTimeout.
package scaler

import (
	"context"

	"github.com/bigbadbyte/runbox/internal/runtime"
	"strings"
	"time"
)

// Timing: lifetimes, retries and the clock.
type Timing struct {
	MaxLifetime time.Duration
	IdleTimeout time.Duration
	// StartTimeout (rfc GHA-026): a runner whose image hasn't reported its
	// runner process started (phase runner_start) this long after it was
	// created is stuck at boot and replaced (0 = off).
	StartTimeout time.Duration
	// JobTimeout: a busy runner whose job runs longer is removed (0 = off).
	JobTimeout time.Duration
	Now        func() time.Time
	WaitRetry  time.Duration // delay before re-waiting on a broken wait stream (default 5s)
	// AssignGrace: on Shutdown, idle runners younger than this are left
	// running (a job may be assigned but not yet reported). Default 2m.
	AssignGrace time.Duration
	// RemoveTimeout bounds one container removal attempt (default 30s).
	RemoveTimeout time.Duration
	// RemoveRetry is the first retry delay after a failed removal; it doubles
	// up to 5 minutes (default 10s).
	RemoveRetry time.Duration
	// PrepReadDelay bounds how long to wait for the container's job-started
	// hook mark before reporting prep phases (default 20s).
	PrepReadDelay time.Duration
}

// enforceTimeouts removes runners past a runner.timeouts limit (lifetime,
// job, start) and recycles idle runners above MinRunners past idle.
func (s *Scaler) enforceTimeouts(ctx context.Context) {
	for _, k := range s.timedOut(s.o.Now()) {
		s.log.Warn("runner timed out", "name", k.name, "timeout", k.which)
		s.retire(ctx, k.name, k.which+" timeout")
	}
}

// timeout is one runner past one limit.
type timeout struct{ name, which string }

// timedOut: runners past lifetime, job or start (never booted); idle ones
// past idle while more than minRunners are idle (the warm pool is kept).
func (s *Scaler) timedOut(now time.Time) []timeout {
	l := s.live()
	s.mu.Lock()
	defer s.mu.Unlock()
	idle := 0
	for _, r := range s.runners {
		if r.idle() {
			idle++
		}
	}
	var out []timeout
	for name, r := range s.runners {
		which := limitPassed(r, now, l.Timeouts)
		if which == "" && r.idle() && now.Sub(r.started) > l.Timeouts.IdleTimeout && idle > l.MinRunners {
			which = "idle"
		}
		if which == "" {
			continue
		}
		out = append(out, timeout{name, which})
		if r.idle() {
			idle--
		}
	}
	return out
}

// limitPassed: the hard limit r is past ("" = none).
func limitPassed(r *runner, now time.Time, t Timeouts) string {
	switch {
	case r.pending || r.retiring: // already being removed
	case now.Sub(r.started) > t.MaxLifetime:
		return "lifetime"
	case t.JobTimeout > 0 && r.busy && !r.busySince.IsZero() && now.Sub(r.busySince) > t.JobTimeout:
		return "job"
	case t.StartTimeout > 0 && !r.ident.booted && !r.busy && now.Sub(r.started) > t.StartTimeout:
		return "start"
	}
	return ""
}

// checkBooted (start timeout on): reads the phases file of runners that
// haven't reported runner_start yet; marks them booted once they have.
func (s *Scaler) checkBooted(ctx context.Context) {
	if s.live().Timeouts.StartTimeout <= 0 {
		return
	}
	s.mu.Lock()
	var pending []*runner
	for _, r := range s.runners {
		if !r.ident.booted && !r.busy && !r.retiring && !r.pending {
			pending = append(pending, r)
		}
	}
	s.mu.Unlock()
	for _, r := range pending {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		b, err := s.readPhases(rctx, r.h)
		cancel()
		if err != nil {
			continue
		}
		var ph Phases
		ParseContainerPhases(strings.NewReader(string(b)), &ph)
		if !ph.RunnerStart.IsZero() {
			s.mu.Lock()
			r.ident.booted = true
			s.mu.Unlock()
		}
	}
}

// resetSticky drops the profile's kept runner state (runner.sticky) after a
// failure it may have caused; the next runner starts fresh.
func (s *Scaler) resetSticky(ctx context.Context, why string) {
	key := s.live().Template.Sticky
	if key == "" {
		return
	}
	sr, ok := s.rt.(runtime.StickyResetter)
	if !ok {
		return
	}
	if err := sr.StickyReset(context.WithoutCancel(ctx), key); err != nil {
		s.log.Warn("sticky state reset failed", "key", key, "reason", why, "err", err)
		return
	}
	s.log.Warn("sticky state reset: the next runner starts fresh", "key", key, "reason", why)
}

// stickyRemoveTimeout: a sticky runner's removal first saves its state (a
// docker commit of a full runner root takes tens of seconds), so it gets
// at least this long per attempt.
const stickyRemoveTimeout = 10 * time.Minute

// removeTimeout bounds one removal attempt (runner.timeouts.stop; longer
// for sticky runners).
func (s *Scaler) removeTimeout() time.Duration {
	l := s.live()
	if l.Template.Sticky != "" {
		return max(l.Timeouts.RemoveTimeout, stickyRemoveTimeout)
	}
	return l.Timeouts.RemoveTimeout
}
