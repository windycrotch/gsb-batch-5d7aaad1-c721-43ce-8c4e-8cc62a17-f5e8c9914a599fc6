// Runner removal: retire, retried removals, lifetime/idle timeouts, shutdown.
package scaler

import (
	"context"
	"time"
)

// assignGrace: how long after start an idle runner may still receive a job
// assignment we haven't heard about (default 2m).
func (s *Scaler) assignGrace() time.Duration {
	if s.o.AssignGrace > 0 {
		return s.o.AssignGrace
	}
	return 2 * time.Minute
}

func (s *Scaler) retryDelay() time.Duration {
	if s.o.WaitRetry > 0 {
		return s.o.WaitRetry
	}
	return 5 * time.Second
}

// retire removes a runner's container; only after the runtime confirms the
// container is gone does it forget the runner, release its budget slot, its
// volume slots and (if it never ran a job) its CI registration (rfc GHA-005).
// If removal fails, the runner stays tracked as pending removal, keeps its
// capacity and is retried by Tick with backoff. Idempotent and safe to call
// concurrently: only one attempt per runner is in flight at a time.
func (s *Scaler) retire(ctx context.Context, name, why string) {
	s.mu.Lock()
	r, ok := s.runners[name]
	if !ok || r.retiring {
		s.mu.Unlock()
		return
	}
	r.retiring = true
	if r.why == "" {
		r.why = why // first reason wins (metrics label)
	}
	h, regID, neverBusy, cacheToken := r.h, r.regID, !r.busy, r.cacheToken
	info := RunnerInfo{Name: r.name, Container: r.h.ID, Busy: r.busy, Started: r.started, Job: r.job, Image: r.ident.image}
	job := r.job
	first := r.attempts == 0
	s.mu.Unlock()
	if first && s.o.BeforeRemove != nil {
		s.o.BeforeRemove(info)
	}

	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.removeTimeout())
	err := s.rt.Remove(rctx, h, s.owner())
	cancel()

	s.mu.Lock()
	r.retiring = false
	if err != nil {
		r.pending = true
		r.attempts++
		delay := s.o.RemoveRetry << min(r.attempts-1, 5)
		r.nextTry = s.o.Now().Add(min(delay, 5*time.Minute))
		attempts, next, reason := r.attempts, r.nextTry, r.why
		s.mu.Unlock()
		s.o.Metrics.RemoveFailed()
		s.log.Warn("remove runner container failed; keeping its slot and retrying", "name", name, "reason", reason,
			"attempt", attempts, "retryAt", next.Format(time.RFC3339), "err", err)
		return
	}
	delete(s.runners, name)
	s.forgetEarly(name)
	why = r.why
	s.mu.Unlock()
	if why == "start timeout" || why == "job timeout" {
		s.resetSticky(ctx, why) // the kept state may be what broke it
	}
	s.releaseGone(ctx, gone{name: name, regID: regID, cacheToken: cacheToken, neverBusy: neverBusy}, job)
	s.finishRemoval(name, h.ID, why)
}

// releaseGone: a runner's container is confirmed gone. Refreshable volumes
// are offered its job first (their data is quiescent, the clone still
// exists); when GitHub hasn't reported the result yet (the usual order)
// they wait for it (rfc GHA-032) and everything else is released now.
func (s *Scaler) releaseGone(ctx context.Context, g gone, job JobInfo) {
	rfs := s.refreshers()
	if len(rfs) == 0 || g.neverBusy {
		s.releaseAll(ctx, g, nil)
		return
	}
	if job.Result == "" {
		s.awaitResult(ctx, rfs, g, job)
		return
	}
	for _, v := range rfs {
		v.(Refresher).Finished(ctx, g.name, job)
	}
	s.releaseAll(ctx, g, nil)
}

// finishRemoval: the bookkeeping once a runner's container is confirmed gone.
func (s *Scaler) finishRemoval(name, container, why string) {
	if s.o.Lifecycle != nil {
		s.o.Lifecycle.Gone(name, container)
	}
	s.o.Metrics.RunnerRemoved(reasonLabel(why))
	s.log.Info("runner removed", "name", name, "reason", why)
}

// gone: what is released for a runner whose container is confirmed gone.
type gone struct {
	name, regID, cacheToken string
	neverBusy               bool
}

// releaseAll is released; keep names volumes left for awaitResult, which
// releases them later.
func (s *Scaler) releaseAll(ctx context.Context, g gone, keep map[string]bool) {
	name, regID, cacheToken, neverBusy := g.name, g.regID, g.cacheToken, g.neverBusy
	s.o.Jobs.drop(name)
	s.o.Budget.Release(s.slot(name))
	s.o.Ledger.Release(s.slot(name))
	s.releaseSlots(name)
	if s.o.Disk != nil {
		if err := s.o.Disk.Release(name); err != nil {
			s.log.Warn("release runner disk image", "name", name, "err", err)
		}
	}
	s.releaseVolumes(name, keep)
	if cacheToken != "" && s.o.RegistryCache != nil {
		// Drops the runner's relayed credentials and grants. A failure is
		// harmless: the next periodic sync removes the token.
		if err := s.o.RegistryCache.Unregister(context.WithoutCancel(ctx), cacheToken); err != nil {
			s.log.Debug("unregister runner from registry cache", "name", name, "err", err)
		}
	}
	if neverBusy && regID != "" {
		// Never got a job: make sure the CI system forgets the registration.
		_ = s.pool.Revoke(context.WithoutCancel(ctx), regID)
	}
}

// retryPendingRemovals retries failed removals whose backoff has elapsed.
func (s *Scaler) retryPendingRemovals(ctx context.Context) {
	now := s.o.Now()
	var due []string
	s.mu.Lock()
	for n, r := range s.runners {
		if r.pending && !r.retiring && !now.Before(r.nextTry) {
			due = append(due, n)
		}
	}
	s.mu.Unlock()
	for _, n := range due {
		s.retire(ctx, n, "")
	}
}

// idle: not busy and not on its way out.
func (r *runner) idle() bool { return !r.busy && !r.pending && !r.retiring }

// Shutdown removes idle runners. Busy runners are left running so a daemon restart
// does not kill in-flight jobs; the next start adopts them (see Adopt). With
// killBusy=true every runner is removed and GitHub fails the running jobs.
// Runners whose removal fails here, or was already pending, keep their
// container and owner labels, so the next process start finds them via Adopt
// and retries.
func (s *Scaler) Shutdown(ctx context.Context, killBusy bool) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	// a stopped profile must not keep other profiles waiting for its claim
	s.o.Ledger.Withdraw(s.ledgerKey())
	s.cancel()
	s.wg.Wait() // watchers stop on s.bg cancel; nothing else mutates runners now
	s.mu.Lock()
	var names []string
	now := s.o.Now()
	for n, r := range s.runners {
		switch {
		case killBusy || r.pending:
			names = append(names, n)
		case r.busy:
			s.log.Info("leaving busy runner running across restart", "name", n)
		case now.Sub(r.started) < s.assignGrace():
			// Idle as far as we know, but the CI system may already have
			// assigned it a job whose "started" message is still in flight;
			// removing it would fail that job. The next process adopts it
			// (it exits by itself after its job, or is recycled by the idle
			// timeout).
			s.log.Info("leaving young runner running across restart (job may be in flight)", "name", n)
		default:
			names = append(names, n)
		}
	}
	s.mu.Unlock()
	for _, n := range names {
		s.retire(ctx, n, "shutdown")
	}
}

// reasonLabel maps free-text removal reasons to a small, fixed label set.
func reasonLabel(why string) string {
	switch why {
	case "job completed":
		return "job_completed"
	case "container exited":
		return "exited"
	case "timeout", "lifetime timeout", "idle timeout":
		return "timeout"
	case "start timeout":
		return "start_timeout"
	case "job timeout":
		return "job_timeout"
	case "shutdown":
		return "shutdown"
	}
	return "other"
}

// resultWait bounds how long a finished runner's disk waits for its job's
// result (a variable so tests can shorten it).
var resultWait = 2 * time.Minute

// awaitResult: the container is gone but GitHub hasn't reported the job's
// result yet. Everything but the refreshable volumes is released now
// (capacity is free for the next runner); they are offered the job once
// the result arrives (setResult), then released, or released unoffered
// after resultWait.
func (s *Scaler) awaitResult(ctx context.Context, rfs []RunnerVolume, g gone, job JobInfo) {
	name := g.name
	keep := map[string]bool{}
	for _, v := range rfs {
		keep[v.Name()] = true
	}
	s.releaseAll(ctx, g, keep)
	ch := make(chan string, 1)
	s.mu.Lock()
	if s.results == nil {
		s.results = map[string]chan string{}
	}
	s.results[name] = ch
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.results, name)
			s.mu.Unlock()
		}()
		select {
		case res := <-ch:
			job.Result = res
			for _, v := range rfs {
				v.(Refresher).Finished(context.WithoutCancel(ctx), name, job)
			}
		case <-time.After(resultWait):
			s.log.Info("no job result reported in time: runner's volumes not offered for refresh", "name", name)
		case <-s.bg.Done():
		}
		for _, v := range rfs {
			if err := v.Release(name); err != nil {
				s.log.Warn("release runner volume", "name", name, "volume", v.Name(), "err", err)
			}
		}
	}()
}
