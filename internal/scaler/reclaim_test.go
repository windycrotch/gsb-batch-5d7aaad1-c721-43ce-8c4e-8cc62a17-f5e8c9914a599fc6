package scaler

// reclaim_test.go — the recycling-chain contract: a runner's container being
// confirmed gone is the only trusted basis for releasing its global budget
// slot, its shared ledger share and its Lifecycle.Gone notification.
//
// Coverage requested by the task:
//   - normal reclaim: success releases every share exactly once;
//   - consecutive failures: pending state, exponential backoff that grows
//     with the failure count and is capped at 5 minutes, capacity held and
//     no replacement started, then recovery releases exactly once;
//   - concurrent deletion attempts: at most one Remove in flight per runner
//     even under competing retire/Tick callers;
//   - shutdown finalization: a finished deletion releases and the slots are
//     re-claimable by another profile tier sharing budget/ledger; a failing
//     or bounded deletion leaves the runner pending with container and shares
//     intact and is rediscovered by Adopt after restart.
//
// Helpers/fakes carry the rc prefix so this file stays self-contained next to
// the package's other white-box tests (it reuses the shared stats/ev/fakePool
// helpers defined in scaler_test.go).

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

// rcClock is a manually advanced clock (safe for concurrent reads).
type rcClock struct {
	mu sync.Mutex
	t  time.Time
}

func newRCClock() *rcClock {
	return &rcClock{t: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
}

func (c *rcClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *rcClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// rcLife records LifecycleObserver notifications.
type rcLife struct {
	mu      sync.Mutex
	started []string
	gone    []string
}

func (l *rcLife) Started(_ context.Context, name, _ string) {
	l.mu.Lock()
	l.started = append(l.started, name)
	l.mu.Unlock()
}

func (l *rcLife) Gone(name, _ string) {
	l.mu.Lock()
	l.gone = append(l.gone, name)
	l.mu.Unlock()
}

func (l *rcLife) startedNames() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.started...)
}

func (l *rcLife) goneNames() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.gone...)
}

func (l *rcLife) goneCount(name string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, g := range l.gone {
		if g == name {
			n++
		}
	}
	return n
}

// rcRT wraps testutil.Fake with failure injection, an optional blocking gate
// and per-Remove concurrency tracking.
type rcRT struct {
	*testutil.Fake
	fail atomic.Bool
	slow bool // Remove waits for its context deadline and returns ctx.Err

	gateOnce sync.Once
	gate     chan struct{}

	calls    atomic.Int32
	active   atomic.Int32
	maxActMu sync.Mutex
	maxAct   int32
}

func newRCRT() *rcRT { return &rcRT{Fake: testutil.NewFake()} }

func (r *rcRT) setGate() chan struct{} {
	r.gate = make(chan struct{})
	return r.gate
}

func (r *rcRT) closeGate() {
	r.gateOnce.Do(func() {
		if r.gate != nil {
			close(r.gate)
		}
	})
}

func (r *rcRT) MaxActive() int32 {
	r.maxActMu.Lock()
	defer r.maxActMu.Unlock()
	return r.maxAct
}

// Remove implements runtime.Backend.
func (r *rcRT) Remove(ctx context.Context, h runtime.Handle, owner string) error {
	r.calls.Add(1)
	cur := r.active.Add(1)
	r.maxActMu.Lock()
	if cur > r.maxAct {
		r.maxAct = cur
	}
	r.maxActMu.Unlock()
	defer r.active.Add(-1)

	if r.gate != nil {
		select {
		case <-r.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if r.slow {
		<-ctx.Done()
		return ctx.Err()
	}
	if r.fail.Load() {
		return errors.New("rc injected: container delete failed")
	}
	return r.Fake.Remove(ctx, h, owner)
}

// rcConfig builds one reclaim-test scaler.
type rcConfig struct {
	profile       string
	min, max      int
	budget        *Budget
	ledger        *Ledger
	need          Capacity
	clk           *rcClock
	life          *rcLife
	rt            runtime.Backend
	removeRetry   time.Duration
	removeTimeout time.Duration
}

func newRCScaler(t *testing.T, c rcConfig) *Scaler {
	t.Helper()
	clk := c.clk
	if clk == nil {
		clk = newRCClock()
	}
	life := c.life
	if life == nil {
		life = &rcLife{}
	}
	rt := c.rt
	if rt == nil {
		rt = newRCRT()
	}
	s := New(Options{
		Identity: Identity{Profile: c.profile, ScaleSetName: "ci", NamePrefix: "gha-" + c.profile + "-"},
		Sizing:   Sizing{MinRunners: c.min, MaxRunners: c.max, Budget: c.budget},
		Timing: Timing{
			MaxLifetime:   time.Hour,
			IdleTimeout:   10 * time.Hour,
			Now:           clk.Now,
			RemoveRetry:   c.removeRetry,
			RemoveTimeout: c.removeTimeout,
		},
		Admission: Admission{Ledger: c.ledger, Need: c.need},
		Hooks:     Hooks{Lifecycle: life},
	}, &fakePool{}, rt)
	t.Cleanup(func() {
		if r, ok := rt.(*rcRT); ok {
			r.closeGate()
			r.fail.Store(false)
		}
		s.Shutdown(context.Background(), true)
	})
	return s
}

// rcWait polls cond until it holds or the deadline expires.
func rcWait(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("rcWait: condition not met")
}

// rcRunnerState snapshots one runner's retirement state (attempts is -1 when
// the runner is no longer tracked).
func rcRunnerState(s *Scaler, name string) (attempts int, pending, retiring bool, nextTry time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runners[name]
	if r == nil {
		return -1, false, false, time.Time{}
	}
	return r.attempts, r.pending, r.retiring, r.nextTry
}

// --- backoff sequence -------------------------------------------------------

// The retry interval grows with the consecutive failure count and is capped
// at 5 minutes (the task's hard bound).
func TestRCRemoveRetryBackoffGrowthAndCap(t *testing.T) {
	cases := []struct {
		base     time.Duration
		failures int
		want     time.Duration
	}{
		{10 * time.Second, 1, 10 * time.Second},
		{10 * time.Second, 2, 20 * time.Second},
		{10 * time.Second, 3, 40 * time.Second},
		{10 * time.Second, 4, 80 * time.Second},
		{10 * time.Second, 5, 160 * time.Second},
		{10 * time.Second, 6, 5 * time.Minute}, // raw shift gives 320s -> cap
		{10 * time.Second, 7, 5 * time.Minute},
		{10 * time.Second, 20, 5 * time.Minute},
		{time.Minute, 1, time.Minute},
		{time.Minute, 2, 2 * time.Minute},
		{time.Minute, 3, 4 * time.Minute},
		{time.Minute, 4, 5 * time.Minute}, // raw doubling gives 8m -> cap
		{0, 2, 20 * time.Second},          // unset base falls back to the 10s default
	}
	for _, tc := range cases {
		if got := removeRetryBackoff(tc.base, tc.failures); got != tc.want {
			t.Errorf("removeRetryBackoff(base=%v failures=%d) = %v, want %v", tc.base, tc.failures, got, tc.want)
		}
	}
	for f := 1; f <= 30; f++ {
		if d := removeRetryBackoff(time.Second, f); d > maxRemoveRetryBackoff {
			t.Fatalf("backoff after %d failures is %v, above the 5-minute cap", f, d)
		}
	}
}

// --- normal reclaim ---------------------------------------------------------

// A job-completed reclaim through the real event path removes the container
// and releases the budget slot, the ledger share and the Gone notification
// exactly once; later ticks and duplicate retire calls change nothing.
func TestRCNormalReclaimReleasesAllSharesExactlyOnce(t *testing.T) {
	rt := newRCRT()
	b := NewBudget(1)
	l := NewLedger(Capacity{CPUs: 1, MemoryMB: 1024}, nil)
	life := &rcLife{}
	s := newRCScaler(t, rcConfig{
		profile: "rcnormal", max: 1, budget: b, ledger: l,
		need: Capacity{CPUs: 1, MemoryMB: 1024}, life: life, rt: rt,
	})
	ctx := context.Background()

	if err := s.HandleEvent(ctx, ev(stats(1))); err != nil {
		t.Fatal(err)
	}
	if rt.Count() != 1 || b.Used() != 1 || l.Booked().MemoryMB != 1024 {
		t.Fatalf("after start: containers=%d budgetUsed=%d ledger=%+v", rt.Count(), b.Used(), l.Booked())
	}
	name := s.Runners()[0].Name

	started := stats(1)
	started.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: name}}
	if err := s.HandleEvent(ctx, ev(started)); err != nil {
		t.Fatal(err)
	}
	completed := stats(0) // no outstanding demand once the job is done
	completed.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: name, Result: "succeeded"}}
	if err := s.HandleEvent(ctx, ev(completed)); err != nil {
		t.Fatal(err)
	}

	if rt.Count() != 0 || s.Count() != 0 {
		t.Fatalf("after reclaim: containers=%d tracked=%d, want 0/0", rt.Count(), s.Count())
	}
	if b.Used() != 0 || b.Holds(s.slot(name)) {
		t.Fatalf("budget slot not released: used=%d holds=%v", b.Used(), b.Holds(s.slot(name)))
	}
	if got := l.Booked(); got.CPUs != 0 || got.MemoryMB != 0 {
		t.Fatalf("ledger share not released: %+v", got)
	}
	if n := life.goneCount(name); n != 1 {
		t.Fatalf("Gone(%q) fired %d times (all: %v), want exactly 1", name, n, life.goneNames())
	}
	if calls := rt.calls.Load(); calls != 1 {
		t.Fatalf("Remove calls=%d, want exactly 1", calls)
	}

	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	s.retire(ctx, name, "duplicate request")
	if b.Used() != 0 || l.Booked().MemoryMB != 0 || life.goneCount(name) != 1 || rt.calls.Load() != 1 {
		t.Fatalf("duplicate retire released again: budget=%d ledger=%+v gone=%v calls=%d",
			b.Used(), l.Booked(), life.goneNames(), rt.calls.Load())
	}
}

// --- consecutive failures ---------------------------------------------------

// Ten consecutive failed deletions follow the computed backoff schedule
// (including the 5-minute cap), the runner keeps consuming budget and ledger
// and no replacement is started; recovery then completes the chain and every
// share is released once (the warm min is allowed to refill afterwards).
func TestRCConsecutiveFailuresBackoffHoldAndRecover(t *testing.T) {
	rt := newRCRT()
	b := NewBudget(1)
	l := NewLedger(Capacity{CPUs: 1, MemoryMB: 1024}, nil) // exactly one runner's need
	clk := newRCClock()
	life := &rcLife{}
	const base = time.Second
	s := newRCScaler(t, rcConfig{
		profile: "rcback", min: 1, max: 2, budget: b, ledger: l,
		need: Capacity{CPUs: 1, MemoryMB: 1024}, clk: clk, life: life, rt: rt,
		removeRetry: base,
	})
	ctx := context.Background()

	// The warm minimum starts one runner (target = min + queued jobs).
	if err := s.HandleEvent(ctx, ev(stats(0))); err != nil {
		t.Fatal(err)
	}
	name := s.Runners()[0].Name
	if b.Used() != 1 || l.Booked().CPUs != 1 {
		t.Fatalf("warm start: budget=%d ledger=%+v", b.Used(), l.Booked())
	}

	rt.fail.Store(true)
	clk.Add(2 * time.Hour) // past MaxLifetime -> first retirement attempt
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if att, pending, retiring, next := rcRunnerState(s, name); att != 1 || !pending || retiring {
		t.Fatalf("after attempt 1: attempts=%d pending=%v retiring=%v next=%v", att, pending, retiring, next)
	} else if d := next.Sub(clk.Now()); d != removeRetryBackoff(base, 1) {
		t.Fatalf("backoff after failure 1 = %v, want %v", d, removeRetryBackoff(base, 1))
	}

	// Drive failures 2..10, advancing the clock to each due retry.
	for want := 2; want <= 10; want++ {
		_, _, _, next := rcRunnerState(s, name)
		clk.Add(next.Sub(clk.Now()))
		if err := s.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		att, pending, retiring, nextTry := rcRunnerState(s, name)
		if att != want || !pending || retiring {
			t.Fatalf("after attempt %d: attempts=%d pending=%v retiring=%v", want, att, pending, retiring)
		}
		if d := nextTry.Sub(clk.Now()); d != removeRetryBackoff(base, want) || d > maxRemoveRetryBackoff {
			t.Fatalf("after failure %d: backoff=%v, want %v (cap %v)", want, d, removeRetryBackoff(base, want), maxRemoveRetryBackoff)
		}
		if got := rt.calls.Load(); got != int32(want) {
			t.Fatalf("Remove calls after failure %d = %d, want %d", want, got, want)
		}
	}

	// Persistent failure: container, tracked runner, budget and ledger all
	// remain occupied; lifecycle Gone has not fired.
	if rt.Count() != 1 || s.Count() != 1 {
		t.Fatalf("persistent failure: containers=%d tracked=%d, want 1/1", rt.Count(), s.Count())
	}
	if b.Used() != 1 || !b.Holds(s.slot(name)) {
		t.Fatalf("budget slot leaked/released while deletion fails: used=%d", b.Used())
	}
	if got := l.Booked(); got.CPUs != 1 || got.MemoryMB != 1024 {
		t.Fatalf("ledger share released while deletion fails: %+v", got)
	}
	if g := life.goneNames(); len(g) != 0 {
		t.Fatalf("Gone notified before confirmed deletion: %v", g)
	}

	// Heavy demand plus periodic checks must not start a replacement: the
	// pending runner still counts toward the target and holds both shares.
	for i := 0; i < 3; i++ {
		if err := s.HandleEvent(ctx, ev(stats(5))); err != nil {
			t.Fatal(err)
		}
		if err := s.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if rt.Count() != 1 || b.Used() != 1 || l.Booked().CPUs != 1 {
		t.Fatalf("replacement started during pending retry: containers=%d budget=%d ledger=%+v",
			rt.Count(), b.Used(), l.Booked())
	}

	// Recovery on the next due retry: the old runner completes retirement and
	// releases its shares exactly once; the warm minimum refills the freed
	// capacity with a NEW runner (the old key must be gone from accounting).
	rt.fail.Store(false)
	_, _, _, next := rcRunnerState(s, name)
	clk.Add(next.Sub(clk.Now()))
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if g := life.goneCount(name); g != 1 {
		t.Fatalf("Gone(%q) count after recovery = %d, want 1 (all=%v)", name, g, life.goneNames())
	}
	if b.Holds(s.slot(name)) {
		t.Fatal("old runner's budget key still held after confirmed removal")
	}
	if oldBooked := l.booked[s.slot(name)]; oldBooked != (Capacity{}) {
		t.Fatalf("old runner's ledger key still booked: %+v", oldBooked)
	}
	// MinRunners=1 refills the warm pool after the release.
	newName := ""
	if rs := s.Runners(); len(rs) == 1 {
		newName = rs[0].Name
	}
	if newName == "" || newName == name || rt.Count() != 1 || s.Count() != 1 {
		t.Fatalf("warm refill: runners=%v containers=%d", s.Runners(), rt.Count())
	}
	if b.Used() != 1 || !b.Holds(s.slot(newName)) {
		t.Fatalf("refill budget: used=%d holdsNew=%v", b.Used(), b.Holds(s.slot(newName)))
	}
	l.mu.Lock()
	keys := make([]string, 0, len(l.booked))
	for k := range l.booked {
		keys = append(keys, k)
	}
	l.mu.Unlock()
	if len(keys) != 1 || keys[0] != s.slot(newName) {
		t.Fatalf("ledger bookings after refill: %v, want only %s", keys, s.slot(newName))
	}
	if calls := rt.calls.Load(); calls != 11 {
		t.Fatalf("Remove calls after recovery = %d, want 11 (10 failed + 1 success)", calls)
	}

	// No further attempts/releases for the forgotten old runner.
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	s.retire(ctx, name, "late duplicate")
	if life.goneCount(name) != 1 || rt.calls.Load() != 11 || b.Used() != 1 {
		t.Fatalf("post-recovery duplicate caused extra work: gone=%v calls=%d budget=%d",
			life.goneNames(), rt.calls.Load(), b.Used())
	}
}

// --- concurrent deletion attempts ------------------------------------------

// Twelve competing retire callers plus a hammer of periodic Ticks must result
// in exactly one Remove attempt per runner; while that attempt is in flight
// none of the three released resources may be touched.
func TestRCConcurrentRemoveSingleFlight(t *testing.T) {
	rt := newRCRT()
	rt.setGate() // Remove blocks on the gate until the test closes it
	b := NewBudget(1)
	l := NewLedger(Capacity{CPUs: 1, MemoryMB: 1024}, nil)
	life := &rcLife{}
	s := newRCScaler(t, rcConfig{
		profile: "rcconc", max: 1, budget: b, ledger: l,
		need: Capacity{CPUs: 1, MemoryMB: 1024}, life: life, rt: rt,
		removeTimeout: 5 * time.Second,
	})
	ctx := context.Background()

	if err := s.HandleEvent(ctx, ev(stats(1))); err != nil {
		t.Fatal(err)
	}
	name := s.Runners()[0].Name
	if err := s.HandleEvent(ctx, ev(stats(0))); err != nil { // demand back to 0
		t.Fatal(err)
	}

	var callers sync.WaitGroup
	reasons := []string{"job completed", "lifetime timeout", "container exited", "shutdown"}
	for i := 0; i < 12; i++ {
		callers.Add(1)
		go func(i int) {
			defer callers.Done()
			s.retire(ctx, name, reasons[i%len(reasons)])
		}(i)
	}

	rcWait(t, func() bool { return rt.active.Load() == 1 })
	// The single attempt is in flight: the trusted resources are still held.
	if att, pending, retiring, _ := rcRunnerState(s, name); att != 0 || !retiring || pending {
		t.Fatalf("in-flight state: attempts=%d pending=%v retiring=%v", att, pending, retiring)
	}
	if b.Used() != 1 || !b.Holds(s.slot(name)) || l.Booked().CPUs != 1 {
		t.Fatalf("resources released while Remove in flight: budget=%d ledger=%+v", b.Used(), l.Booked())
	}
	if g := life.goneNames(); len(g) != 0 {
		t.Fatalf("Gone before confirmed disappearance: %v", g)
	}
	if rt.calls.Load() != 1 || rt.MaxActive() != 1 {
		t.Fatalf("already overlapping: calls=%d maxActive=%d", rt.calls.Load(), rt.MaxActive())
	}

	// Periodic checks and further retire requests during the blocked attempt
	// must not start a second deletion.
	stop := make(chan struct{})
	var ticks sync.WaitGroup
	ticks.Add(1)
	go func() {
		defer ticks.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = s.Tick(ctx)
			time.Sleep(2 * time.Millisecond)
		}
	}()
	time.Sleep(50 * time.Millisecond)
	if rt.calls.Load() != 1 || rt.MaxActive() != 1 {
		t.Fatalf("overlapping deletion attempts under Tick hammer: calls=%d maxActive=%d",
			rt.calls.Load(), rt.MaxActive())
	}

	rt.closeGate()
	close(stop)
	ticks.Wait()
	callers.Wait()

	if rt.calls.Load() != 1 || rt.MaxActive() != 1 || rt.active.Load() != 0 {
		t.Fatalf("after concurrent retire: calls=%d maxActive=%d active=%d",
			rt.calls.Load(), rt.MaxActive(), rt.active.Load())
	}
	if rt.Count() != 0 || s.Count() != 0 {
		t.Fatalf("container/tracked after single removal: containers=%d tracked=%d", rt.Count(), s.Count())
	}
	if b.Used() != 0 || l.Booked().CPUs != 0 {
		t.Fatalf("shares not released once: budget=%d ledger=%+v", b.Used(), l.Booked())
	}
	if n := life.goneCount(name); n != 1 {
		t.Fatalf("Gone count=%d (all=%v), want exactly 1", n, life.goneNames())
	}
}

// --- shutdown finalization --------------------------------------------------

// Graceful shutdown completes an old idle runner's deletion within the
// attempt bound and releases the shared budget/ledger; a second profile tier
// using the same budget and ledger can immediately claim the freed slot.
func TestRCShutdownReleasesAndOtherProfileReclaims(t *testing.T) {
	rt := newRCRT()
	b := NewBudget(1)
	l := NewLedger(Capacity{CPUs: 1, MemoryMB: 2048}, nil)
	clk := newRCClock()
	life := &rcLife{}
	ctx := context.Background()

	a := newRCScaler(t, rcConfig{
		profile: "rctiera", min: 1, max: 1, budget: b, ledger: l,
		need: Capacity{CPUs: 1, MemoryMB: 2048}, clk: clk, life: life, rt: rt,
	})
	if err := a.HandleEvent(ctx, ev(stats(0))); err != nil {
		t.Fatal(err)
	}
	aName := a.Runners()[0].Name
	if b.Used() != 1 || l.Booked().MemoryMB != 2048 {
		t.Fatalf("tier A start: budget=%d ledger=%+v", b.Used(), l.Booked())
	}

	clk.Add(3 * time.Minute) // past AssignGrace: the idle runner is shutdown-eligible
	a.Shutdown(ctx, false)

	if a.Count() != 0 || rt.Count() != 0 {
		t.Fatalf("A shutdown did not complete removal: tracked=%d containers=%d", a.Count(), rt.Count())
	}
	if b.Used() != 0 || b.Holds(a.slot(aName)) {
		t.Fatalf("A budget slot not released at shutdown: used=%d holds=%v", b.Used(), b.Holds(a.slot(aName)))
	}
	if got := l.Booked(); got.CPUs != 0 || got.MemoryMB != 0 {
		t.Fatalf("A ledger share not released at shutdown: %+v", got)
	}
	if n := life.goneCount(aName); n != 1 {
		t.Fatalf("A Gone count=%d (all=%v), want 1", n, life.goneNames())
	}

	// Another config tier (profile B) shares the daemon-wide budget and
	// ledger exactly like setupShared wires them; the freed slot is claimable.
	bb := newRCScaler(t, rcConfig{
		profile: "rctierb", min: 1, max: 1, budget: b, ledger: l,
		need: Capacity{CPUs: 1, MemoryMB: 2048}, clk: clk, life: life, rt: rt,
	})
	if err := bb.HandleEvent(ctx, ev(stats(0))); err != nil {
		t.Fatal(err)
	}
	bName := bb.Runners()[0].Name
	if bName == aName {
		t.Fatal("tier B reused tier A's runner name")
	}
	if bb.Count() != 1 || rt.Count() != 1 {
		t.Fatalf("tier B reclaim: tracked=%d containers=%d", bb.Count(), rt.Count())
	}
	if b.Used() != 1 || !b.Holds(bb.slot(bName)) || b.Holds(a.slot(aName)) {
		t.Fatalf("shared budget after B claim: used=%d holdsB=%v holdsA=%v",
			b.Used(), b.Holds(bb.slot(bName)), b.Holds(a.slot(aName)))
	}
	if got := l.Booked(); got.CPUs != 1 || got.MemoryMB != 2048 {
		t.Fatalf("shared ledger after B claim: %+v", got)
	}
	l.mu.Lock()
	bookedKeys := make([]string, 0, len(l.booked))
	for k := range l.booked {
		bookedKeys = append(bookedKeys, k)
	}
	l.mu.Unlock()
	if len(bookedKeys) != 1 || bookedKeys[0] != bb.slot(bName) {
		t.Fatalf("ledger keys after cross-tier reclaim: %v, want %s", bookedKeys, bb.slot(bName))
	}
	if life.goneCount(aName) != 1 || life.goneCount(bName) != 0 {
		t.Fatalf("lifecycle after cross-tier claim: gone=%v", life.goneNames())
	}
}

// When deletion keeps failing at shutdown, Shutdown returns promptly with the
// runner retained as pending: container still exists, budget and ledger still
// held, no Gone. A following process Adopts the leftover and recovers.
func TestRCShutdownFailureRetainsPendingAndRestartAdopts(t *testing.T) {
	rt := newRCRT()
	rt.fail.Store(true)
	b := NewBudget(1)
	l := NewLedger(Capacity{CPUs: 1, MemoryMB: 1024}, nil)
	clk := newRCClock()
	life := &rcLife{}
	s := newRCScaler(t, rcConfig{
		profile: "rcshut", min: 1, max: 1, budget: b, ledger: l,
		need: Capacity{CPUs: 1, MemoryMB: 1024}, clk: clk, life: life, rt: rt,
		removeRetry: time.Second,
	})
	ctx := context.Background()

	if err := s.HandleEvent(ctx, ev(stats(0))); err != nil {
		t.Fatal(err)
	}
	name := s.Runners()[0].Name
	clk.Add(2 * time.Hour)
	if err := s.Tick(ctx); err != nil { // first failure -> pending with backoff
		t.Fatal(err)
	}
	if calls := rt.calls.Load(); calls != 1 {
		t.Fatalf("setup calls=%d, want 1", calls)
	}

	shutdownDone := make(chan struct{})
	start := time.Now()
	go func() {
		s.Shutdown(ctx, false)
		close(shutdownDone)
	}()
	select {
	case <-shutdownDone:
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("Shutdown took %v despite fast-failing removal", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown blocked on a persistently failing removal")
	}

	// No mixed intermediate result: the container and every share survive.
	if rt.Count() != 1 || s.Count() != 1 {
		t.Fatalf("after failed shutdown: containers=%d tracked=%d, want 1/1", rt.Count(), s.Count())
	}
	if b.Used() != 1 || !b.Holds(s.slot(name)) || l.Booked().CPUs != 1 {
		t.Fatalf("shutdown released shares while container remains: budget=%d ledger=%+v", b.Used(), l.Booked())
	}
	if att, pending, retiring, _ := rcRunnerState(s, name); !pending || retiring || att < 2 {
		t.Fatalf("runner not retained as pending after shutdown: attempts=%d pending=%v retiring=%v", att, pending, retiring)
	}
	if g := life.goneNames(); len(g) != 0 {
		t.Fatalf("Gone fired during failed shutdown: %v", g)
	}
	if calls := rt.calls.Load(); calls != 2 { // Tick attempt + Shutdown's own retry
		t.Fatalf("Remove calls after shutdown=%d, want 2", calls)
	}

	// Process restart: the runtime is healthy again; a fresh scaler adopts the
	// surviving container (rebuilds budget/ledger shares) and its exit is
	// cleaned through the same confirmed-gone path.
	rt.fail.Store(false)
	b2 := NewBudget(1)
	l2 := NewLedger(Capacity{CPUs: 1, MemoryMB: 1024}, nil)
	life2 := &rcLife{}
	s2 := newRCScaler(t, rcConfig{
		profile: "rcshut", min: 0, max: 1, budget: b2, ledger: l2,
		need: Capacity{CPUs: 1, MemoryMB: 1024}, life: life2, rt: rt,
	})
	if err := s2.Adopt(ctx); err != nil {
		t.Fatal(err)
	}
	if s2.Count() != 1 || b2.Used() != 1 || l2.Booked().CPUs != 1 {
		t.Fatalf("adopt leftover: tracked=%d budget=%d ledger=%+v", s2.Count(), b2.Used(), l2.Booked())
	}
	rt.Exit(rt.IDs()[0]) // the adopted runner finishes; its watcher removes it
	rcWait(t, func() bool { return s2.Count() == 0 && b2.Used() == 0 })
	rcWait(t, func() bool { return life2.goneCount(name) == 1 }) // Gone is emitted after release
	if rt.Count() != 0 || l2.Booked().MemoryMB != 0 {
		t.Fatalf("post-restart cleanup: containers=%d ledger=%+v", rt.Count(), l2.Booked())
	}
	if n := life2.goneCount(name); n != 1 {
		t.Fatalf("restart Gone count=%d (all=%v), want 1", n, life2.goneNames())
	}
}

// A deletion that exceeds the per-attempt bound during shutdown is cancelled
// by the bounded context: Shutdown returns in bounded time and the runner is
// kept pending instead of hanging the stop or releasing anything early.
func TestRCShutdownBoundedAttemptKeepsPending(t *testing.T) {
	rt := &rcRT{Fake: testutil.NewFake(), slow: true}
	b := NewBudget(1)
	l := NewLedger(Capacity{CPUs: 1}, nil)
	life := &rcLife{}
	s := newRCScaler(t, rcConfig{
		profile: "rcbound", max: 1, budget: b, ledger: l,
		need: Capacity{CPUs: 1}, life: life, rt: rt,
		removeTimeout: 120 * time.Millisecond,
	})
	ctx := context.Background()
	if err := s.HandleEvent(ctx, ev(stats(1))); err != nil {
		t.Fatal(err)
	}
	name := s.Runners()[0].Name

	start := time.Now()
	s.Shutdown(ctx, true) // killBusy: the runner is removed on shutdown
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Shutdown not bounded by RemoveTimeout: took %v", d)
	}
	if rt.Count() != 1 || s.Count() != 1 {
		t.Fatalf("after bounded shutdown: containers=%d tracked=%d, want 1/1", rt.Count(), s.Count())
	}
	if b.Used() != 1 || l.Booked().CPUs != 1 {
		t.Fatalf("shares released despite unresolved deletion: budget=%d ledger=%+v", b.Used(), l.Booked())
	}
	if att, pending, retiring, _ := rcRunnerState(s, name); !pending || retiring || att != 1 {
		t.Fatalf("bounded attempt state: attempts=%d pending=%v retiring=%v", att, pending, retiring)
	}
	if g := life.goneNames(); len(g) != 0 {
		t.Fatalf("Gone fired for unresolved deletion: %v", g)
	}
}
