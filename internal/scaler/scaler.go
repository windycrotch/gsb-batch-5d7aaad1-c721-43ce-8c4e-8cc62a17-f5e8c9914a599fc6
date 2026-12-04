// Package scaler keeps the number of ephemeral runner containers equal to
// min(max, min + assigned jobs) and cleans up after them. It is CI-agnostic:
// it consumes ci.Events from a ci.Pool (GitHub, later GitLab, ...).
package scaler

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/runtime"
)

// JobInfo identifies the job a runner is running (labels for resource metrics).
type JobInfo struct {
	Repo     string // owner/repo
	Workflow string // workflow file name (e.g. ci.yml), "" if unknown
	Job      string // job display name
	RunID    string // CI-system job id (GitHub: jobId, a UUID)
	// WorkflowRunID: the run the job belongs to (GitHub: workflowRunId, the
	// number in /actions/runs/<id>); Event: what triggered it.
	WorkflowRunID string `json:",omitempty"`
	Event         string `json:",omitempty"`
	// Backend: the runtime backend the runner ran on (job store, rfc
	// GHA-022); "" in stores written before it = the default backend.
	Backend string `json:",omitempty"`
	// Result: the job's result once completed (rfc GHA-032 refresh rules).
	Result string `json:",omitempty"`
}

// RunnerInfo is a snapshot of one tracked runner (for resource metrics).
type RunnerInfo struct {
	Name      string
	Container string
	Busy      bool
	Started   time.Time
	Job       JobInfo
	Image     runtime.ImageInfo // what it runs ("" fields = unknown)
}

// Runners returns a snapshot of all tracked runners.
func (s *Scaler) Runners() []RunnerInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RunnerInfo, 0, len(s.runners))
	for _, r := range s.runners {
		out = append(out, RunnerInfo{Name: r.name, Container: r.h.ID, Busy: r.busy, Started: r.started, Job: r.job, Image: r.ident.image})
	}
	return out
}

// OnRetire, if set, is called once per runner after its container is
// confirmed gone (resource metrics: final sample, per-job summary).
type RetireHook func(RunnerInfo)

// RegistryCache is the registry cache control client the scaler needs (rfc
// GHA-006). nil = no registry cache.
type RegistryCache interface {
	Register(ctx context.Context, token string) error
	Unregister(ctx context.Context, token string) error
	Sync(ctx context.Context, tokens []string) error
}

// Pool is the subset of ci.Pool the scaler needs.
type Pool interface {
	Accept(ctx context.Context, refs []string) error
	Register(ctx context.Context, runnerName string) (ci.Registration, error)
	Revoke(ctx context.Context, id string) error
}

// Options configures a Scaler. Grouped by concern (embedded, so fields read
// as o.Ledger, o.MaxLifetime, ...).
type Options struct {
	Identity
	Sizing
	Timing
	Admission
	Hooks
	Resources
}

// Sizing: how many runners.
type Sizing struct {
	MinRunners int
	MaxRunners int
	Budget     *Budget // shared cross-profile cap (nil = none)
}

// Admission: the shared ledger books each runner's Need against host
// capacity across all profiles (rfc GHA-011; nil or zero Need = none).
type Admission struct {
	Ledger    *Ledger
	Need      Capacity
	Priority  int
	MaxWait   time.Duration // waiting for room longer: warning + metric (0 = never)
	Advertise bool          // report what fits now, not MaxRunners (rfc GHA-041)
}

// Hooks: observers of the runner lifecycle.
type Hooks struct {
	Metrics *metrics.Profile // nil = disabled
	// BudgetMetrics, if set, receives the global budget usage after each step.
	BudgetMetrics func(used int)
	// BeforeRemove, if set, is called with the runner snapshot right before
	// its container is removed (last chance to read its cgroup and disk).
	BeforeRemove RetireHook
	// Jobs persists runner -> job across daemon restarts (nil = memory only).
	Jobs *JobStore
	// Lifecycle, if set, hears about every runner container started and
	// confirmed gone (e.g. the DNS forwarder link, rfc GHA-018).
	Lifecycle LifecycleObserver
}

// LifecycleObserver is told when runner containers start and are gone.
// Calls must not block for long (they run on the scaler's path).
type LifecycleObserver interface {
	Started(ctx context.Context, name, container string)
	Gone(name, container string)
}

// Resources: what each runner gets besides its container.
type Resources struct {
	// JobVolumes are attached per job on JobStarted: "repo" (owner/repo) and/or
	// "workflow" (owner/repo/workflow file). Each runner gets a slot per volume.
	JobVolumes []*runtime.JobVolume
	// RegistryCache: registry cache control client and what runners get. Runners
	// start even if the registry cache can't be reached (they fall back to upstream).
	RegistryCache   RegistryCache
	CacheURL        string
	CacheRegistries []string
	// Disk, if set, gives each runner its own capped disk (runner.resources.max.diskMB):
	// Prepare before start (host dirs for /var/lib/docker and the work dir),
	// Release after the container is confirmed gone (rfc GHA-009).
	Disk RunnerDisk
	// Volumes are prepared per runner before start and mounted like any
	// start volume (rfc GHA-032: cloned volumes); released after the
	// container is confirmed gone.
	Volumes []RunnerVolume
}

type runner struct {
	name       string
	h          runtime.Handle // backend + backend id
	regID      string         // CI-system runner id from the registration (for Revoke)
	cacheToken string         // registry cache token ("" = none)
	job        JobInfo
	started    time.Time
	busy       bool
	busySince  time.Time
	phases     Phases // prep timeline (rfc: prep metrics)
	ident      ident  // what the runner runs (image), for logs and metrics

	// Retirement (rfc GHA-005). A runner stays in the map, keeping its budget
	// slot, until its container is confirmed gone. retiring marks an attempt in
	// flight (only one at a time); pending means the last attempt failed and
	// Tick retries it at nextTry.
	retiring bool
	pending  bool
	why      string
	attempts int
	nextTry  time.Time
}

// Scaler owns the set of runner containers for one scale set.
type Scaler struct {
	o    Options
	cur  atomic.Pointer[Live] // reloadable values (rfc GHA-029); o keeps the rest
	pool Pool
	rt   runtime.Backend
	log  *slog.Logger

	// opMu serializes Scale and Tick so reconcile never overshoots.
	opMu    sync.Mutex
	mu      sync.Mutex
	runners map[string]*runner // by runner name
	desired int                // last TotalAssignedJobs seen
	// online is true while the CI session is up; without it no runner can be
	// registered, so reconcile only starts runners when online (rfc GHA-004).
	online bool
	wg     sync.WaitGroup
	// ctx for watcher goroutines; cancelled by Shutdown.
	bg     context.Context
	cancel context.CancelFunc
	admissionWait
	jobState
}

// admissionWait (rfc GHA-011): since when this profile waits for room, and
// whether maxWait was already reported for this wait. It also carries the
// last reconcile's queue state (rfc GHA-035), published as
// queue_length{reason}; guarded by s.mu.
type admissionWait struct {
	waitSince   time.Time
	overdue     bool
	lastShort   string
	queueN      int
	queueReason string
}

var _ ci.Handler = (*Scaler)(nil)

// New creates a Scaler. Call Adopt before the pool starts delivering events.
func New(o Options, pool Pool, rt runtime.Backend) *Scaler {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Profile == "" {
		o.Profile = "default"
	}
	if o.RemoveTimeout <= 0 {
		o.RemoveTimeout = 30 * time.Second
	}
	if o.RemoveRetry <= 0 {
		o.RemoveRetry = 10 * time.Second
	}
	bg, cancel := context.WithCancel(context.Background())
	s := &Scaler{o: o, pool: pool, rt: rt, log: o.Logger, runners: map[string]*runner{}, bg: bg, cancel: cancel, online: true}
	s.Update(liveOf(o))
	return s
}

// Adopt takes over leftover containers from a previous daemon process. Call it
// once per Scaler, before events flow; the Scaler then lives for the whole
// profile lifetime, across CI session reconnects (rfc GHA-004). A runner
// container that survived a daemon restart may be mid-job, but the daemon no
// longer knows its JIT registration state, so the safe choice is: running
// leftovers are kept and watched (they exit on their own after their one job),
// exited ones are removed (and retried like any other removal if that fails).
// Already-tracked runners are skipped, so a repeated call is harmless.
func (s *Scaler) Adopt(ctx context.Context) error {
	cs, err := s.rt.List(ctx, s.owner())
	if err != nil {
		return fmt.Errorf("list leftover runners: %w", err)
	}
	for _, c := range cs {
		s.mu.Lock()
		_, known := s.runners[c.Name]
		s.mu.Unlock()
		if known {
			continue
		}
		r := &runner{name: c.Name, h: c.Handle, started: c.Created, busy: true, busySince: s.o.Now(), cacheToken: c.CacheToken,
			ident: ident{booted: true, image: s.imageInfo(ctx, c.Handle)}}
		r.job = s.storedJob(c)
		s.o.Budget.Force(s.slot(c.Name))
		s.o.Ledger.Force(s.slot(c.Name), s.live().Need)
		if r.cacheToken != "" && s.o.RegistryCache != nil && c.Running {
			if err := s.o.RegistryCache.Register(ctx, r.cacheToken); err != nil {
				s.log.Warn("re-register adopted runner with registry cache failed; it pulls directly until the next sync", "name", c.Name, "err", err)
			}
		}
		s.mu.Lock()
		s.runners[c.Name] = r
		s.mu.Unlock()
		if !c.Running {
			s.log.Info("removing exited leftover runner", "name", c.Name)
			s.retire(ctx, c.Name, "leftover")
			continue
		}
		s.log.Info("adopting running leftover runner", "name", c.Name)
		if s.o.Lifecycle != nil {
			s.o.Lifecycle.Started(ctx, c.Name, c.ID)
		}
		s.watch(r)
	}
	keep := map[string]bool{}
	s.mu.Lock()
	for n := range s.runners {
		keep[n] = true
	}
	s.mu.Unlock()
	s.o.Jobs.prune(keep)
	return nil
}

// SetOnline tells the scaler whether the CI session is up. While offline,
// reconcile starts no runners (registration needs the session); timeouts and
// pending removals are still handled by Tick.
func (s *Scaler) SetOnline(on bool) {
	s.mu.Lock()
	s.online = on
	s.mu.Unlock()
}

// cacheEnabled reports whether runners of this scaler use the registry cache.
func (s *Scaler) cacheEnabled() bool {
	return s.o.RegistryCache != nil && s.o.CacheURL != "" && len(s.live().CacheRegistries) > 0
}

// CacheTokens returns the registry cache tokens of all tracked runners (for a
// process-wide re-sync after a registry cache restart).
func (s *Scaler) CacheTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.runners {
		if r.cacheToken != "" {
			out = append(out, r.cacheToken)
		}
	}
	return out
}

// slot is the budget key of a runner of this scaler.
func (s *Scaler) slot(name string) string { return s.owner() + "/" + name }

// HandleEvent handles one pool event (demand and/or job lifecycle).
func (s *Scaler) HandleEvent(ctx context.Context, ev ci.Event) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if len(ev.Available) > 0 {
		refs := make([]string, 0, len(ev.Available))
		for _, o := range ev.Available {
			refs = append(refs, o.Ref)
		}
		if err := s.pool.Accept(ctx, refs); err != nil {
			return fmt.Errorf("accept jobs: %w", err)
		}
		s.o.Metrics.JobsAcquired(len(refs))
		s.book.add(s.o.Now(), ev.Available...)
	}
	s.book.add(s.o.Now(), ev.Assigned...) // rfc GHA-038: GitHub assigns most jobs directly
	for _, j := range ev.Started {
		s.recordJobStarted(j)
		s.notePrep(j)
		s.markBusy(j.Runner, j.Job.Name, j.Job.Owner+"/"+j.Job.Repository, j.Job.WorkflowRef)
		s.setJob(j)
		// A repo volume attached on the job's claim is confirmed or the runner
		// killed (rfc GHA-038); the rest attaches off the loop (GHA-035).
		s.cmu.Lock()
		done, ok := s.confirmEarly(ctx, j)
		s.cmu.Unlock()
		if ok {
			s.startAttach(j, done)
		}
	}
	for _, j := range ev.Completed {
		s.log.Info("job completed", "runner", j.Runner, "job", j.Job.Name, "repo", j.Job.Repository, "result", j.Result)
		s.recordJobCompleted(j)
		s.setResult(j.Runner, j.Result)
		s.retire(ctx, j.Runner, "job completed")
	}
	if ev.Demand >= 0 {
		s.mu.Lock()
		s.desired = ev.Demand
		s.mu.Unlock()
	}
	s.enforceTimeouts(ctx)
	err := s.reconcile(ctx)
	s.publishState()
	return err
}

func (s *Scaler) target() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.live()
	return min(l.MaxRunners, l.MinRunners+s.desired)
}

// reconcile starts runners until the target count is reached. Every tracked
// runner counts, including ones whose removal is still pending: a container
// that may still be running never makes room for a replacement (rfc GHA-005).
// Scale-down happens naturally: each runner exits after one job and idle
// runners are recycled.
func (s *Scaler) reconcile(ctx context.Context) error {
	want := s.target()
	for {
		s.mu.Lock()
		have, online := len(s.runners), s.online
		s.mu.Unlock()
		if have >= want || !online {
			if have >= want {
				s.o.Ledger.Withdraw(s.ledgerKey())
				s.noteAdmitted()
				s.setQueue(0, "")
			}
			return nil
		}
		if ok, reason := s.volumesOpen(); !ok {
			// A volume's storage can't take another runner (rfc GHA-032:
			// below its free-space reserve): GitHub keeps the job queued.
			s.setQueue(want-have, reason)
			return nil
		}
		name := s.o.NamePrefix + randHex(4)
		l := s.live()
		if refused := s.o.Ledger.TryBook(s.ledgerKey(), s.slot(name), l.Need, l.Priority); refused != nil {
			// No room for this profile's min: GitHub keeps the job queued; we
			// retry on the next message/tick once another runner is gone.
			s.deferAdmission(refused, have, want)
			s.setQueue(want-have, refusalReason(refused))
			return nil
		}
		waitedFrom := s.waitSince
		s.noteAdmitted()
		if !s.o.Budget.TryAcquire(s.slot(name)) {
			s.o.Ledger.Release(s.slot(name))
			// Global cap reached: GitHub keeps the job queued; we retry on the
			// next message/tick once another profile's runner is gone.
			s.log.Info("global runner cap reached, deferring", "have", have, "want", want, "globalUsed", s.o.Budget.Used())
			s.o.Metrics.CapDeferred()
			s.setQueue(want-have, "slots")
			return nil
		}
		if err := s.startRunner(ctx, name, waitedFrom); err != nil {
			s.o.Budget.Release(s.slot(name))
			s.o.Ledger.Release(s.slot(name))
			s.o.Metrics.RunnerStartFailed()
			return err
		}
		s.o.Metrics.RunnerStarted()
	}
}

func (s *Scaler) startRunner(ctx context.Context, name string, waitedFrom time.Time) error {
	ph := Phases{Decided: s.o.Now(), WaitedFrom: waitedFrom}
	var undo rollback
	reg, err := s.pool.Register(ctx, name)
	if err != nil {
		return fmt.Errorf("register runner: %w", err)
	}
	ph.Registered = s.o.Now()
	if reg.ID != "" {
		// unregister so it doesn't linger as offline in the CI system
		undo.add(func() { _ = s.pool.Revoke(context.WithoutCancel(ctx), reg.ID) })
	}
	spec, cacheToken, err := s.prepareSpec(ctx, name, reg, &undo)
	if err != nil {
		undo.run()
		return err
	}
	ph.Prepared = s.o.Now()
	id, err := s.rt.Start(ctx, spec)
	if err != nil {
		undo.run()
		s.resetSticky(ctx, "start failed")
		return fmt.Errorf("start runner container: %w", err)
	}
	ph.Started = s.o.Now()
	r := &runner{name: name, h: id, started: ph.Started, regID: reg.ID, cacheToken: cacheToken, phases: ph,
		ident: ident{image: s.imageInfo(ctx, id)}}
	s.mu.Lock()
	s.runners[name] = r
	n := len(s.runners)
	s.mu.Unlock()
	if s.o.Lifecycle != nil {
		s.o.Lifecycle.Started(ctx, name, id.ID)
	}
	s.log.Info("runner started", "name", name, "container", short(id.ID), "runners", n,
		"register", ph.Registered.Sub(ph.Decided).Round(time.Millisecond), "prepare", ph.Prepared.Sub(ph.Registered).Round(time.Millisecond),
		"container", ph.Started.Sub(ph.Prepared).Round(time.Millisecond),
		"image", r.ident.image.Ref, "imageVersion", r.ident.image.Version, "imageRevision", r.ident.image.Revision, "imageID", short(r.ident.image.ID))
	s.watch(r)
	return nil
}

// prepareSpec builds the runner's container spec: per-job volume slots, its
// own disk, registry cache token. Each step registers its cleanup in undo.
func (s *Scaler) prepareSpec(ctx context.Context, name string, reg ci.Registration, undo *rollback) (runtime.RunnerSpec, string, error) {
	l := s.live()
	spec := l.Template
	spec.Name, spec.ScaleSet, spec.Profile, spec.Owner = name, s.o.ScaleSetName, s.o.Profile, s.owner()
	spec.JobSlots, spec.Env = nil, reg.Env
	undo.add(func() { s.releaseSlots(name) })
	for _, v := range s.o.JobVolumes {
		slot, err := v.PrepareSlot(name)
		if err != nil {
			return spec, "", fmt.Errorf("prepare %s volume slot: %w", v.Kind, err)
		}
		spec.JobSlots = append(spec.JobSlots, runtime.JobSlot{Kind: v.Kind, Slot: slot, Mount: v.Mount})
	}
	if s.o.Disk != nil {
		dd, wd, err := s.o.Disk.Prepare(name)
		if err != nil {
			return spec, "", fmt.Errorf("prepare runner disk: %w", err)
		}
		spec.DiskDocker, spec.DiskWork = dd, wd
		undo.add(func() {
			if err := s.o.Disk.Release(name); err != nil {
				s.log.Warn("release runner disk", "name", name, "err", err)
			}
		})
	}
	if err := s.prepareVolumes(name, &spec, undo); err != nil {
		return spec, "", err
	}
	if !s.cacheEnabled() {
		return spec, "", nil
	}
	token := randToken()
	// Register before the container starts so its first pull is served.
	// A failure only means this runner pulls directly (registry cache fallback).
	if err := s.o.RegistryCache.Register(ctx, token); err != nil {
		s.log.Warn("registry cache unreachable; runner pulls directly", "name", name, "err", err)
	}
	undo.add(func() { _ = s.o.RegistryCache.Unregister(context.WithoutCancel(ctx), token) })
	spec.RegistryCache = runtime.CacheSpec{URL: s.o.CacheURL, Token: token, Registries: l.CacheRegistries}
	return spec, token, nil
}

// rollback runs cleanups in reverse order (a failed start undoes what the
// steps before it set up).
type rollback []func()

func (r *rollback) add(f func()) { *r = append(*r, f) }

func (r rollback) run() {
	for i := len(r) - 1; i >= 0; i-- {
		r[i]()
	}
}

// watch removes the container when the runner process exits on its own (normal
// end of an ephemeral runner, crash, or OOM).
func (s *Scaler) watch(r *runner) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			err := s.rt.Wait(s.bg, r.h)
			if s.bg.Err() != nil {
				return // shutting down
			}
			if err == nil {
				s.retire(s.bg, r.name, "container exited")
				return
			}
			// The wait stream broke (e.g. dockerd restarted with live-restore):
			// the container may still be running, so wait again.
			s.log.Warn("waiting for runner container failed, retrying", "name", r.name, "err", err)
			select {
			case <-s.bg.Done():
				return
			case <-time.After(s.retryDelay()):
			}
		}
	}()
}

// Tick runs periodic housekeeping (timeouts + reconcile) independent of messages.
func (s *Scaler) Tick(ctx context.Context) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	defer s.publishState()
	s.retryPendingRemovals(ctx)
	s.checkBooted(ctx)
	s.expireEarly(ctx)
	s.enforceTimeouts(ctx)
	return s.reconcile(ctx)
}

// Count returns the current number of runners.
func (s *Scaler) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.runners)
}

func (s *Scaler) owner() string { return runtime.OwnerKey(s.o.Profile, s.o.ScaleSetName) }

// randToken returns a 256-bit URL-safe random token (runner registry cache token).
func randToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
