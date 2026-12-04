package scaler

import (
	"time"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// Live is what may change while the scaler runs (rfc GHA-029: config
// reloaded in-process). Each decision reads one snapshot (live()), so it
// never mixes old and new values; runners already started keep the
// template they were started with.
type Live struct {
	MinRunners, MaxRunners int
	Template               runtime.RunnerSpec // Name and Env are filled per runner
	Timeouts               Timeouts
	Need                   Capacity
	Priority               int
	Advertise              bool // rfc GHA-041: report admittable capacity, not MaxRunners
	MaxWait                time.Duration
	CacheRegistries        []string
}

// Timeouts: runner.timeouts (0 = off where noted in Timing).
type Timeouts struct {
	MaxLifetime, IdleTimeout, StartTimeout, JobTimeout, RemoveTimeout time.Duration
}

// live returns the current snapshot.
func (s *Scaler) live() *Live { return s.cur.Load() }

// Update publishes new live values: the next decision uses them. The
// removal timeout default (30s) applies as in New.
func (s *Scaler) Update(l Live) {
	if l.Timeouts.RemoveTimeout <= 0 {
		l.Timeouts.RemoveTimeout = 30 * time.Second
	}
	s.cur.Store(&l)
}

// liveOf: the initial live values from Options.
func liveOf(o Options) Live {
	return Live{MinRunners: o.MinRunners, MaxRunners: o.MaxRunners, Template: o.Template,
		Timeouts: Timeouts{MaxLifetime: o.MaxLifetime, IdleTimeout: o.IdleTimeout, StartTimeout: o.StartTimeout,
			JobTimeout: o.JobTimeout, RemoveTimeout: o.RemoveTimeout},
		Need: o.Need, Priority: o.Priority, Advertise: o.Advertise, MaxWait: o.MaxWait, CacheRegistries: o.CacheRegistries}
}
