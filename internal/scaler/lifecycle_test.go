package scaler

// Regression tests for rfc GHA-004 (budget across CI session reconnects) and
// GHA-005 (failed runner removal must not release capacity). Every test asserts
// both the runtime's actual containers and the budget, not metrics alone.

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

// flakyRT wraps the fake runtime; Remove fails (without removing) while fail
// is set, and counts calls. notFound makes Remove report success for a
// container that is already gone, like Docker.Remove does on NotFound.
type flakyRT struct {
	*testutil.Fake
	mu    sync.Mutex
	fail  bool
	calls atomic.Int32
	gate  chan struct{} // if set, Remove blocks until it is closed
}

func (f *flakyRT) setFail(v bool) { f.mu.Lock(); f.fail = v; f.mu.Unlock() }

func (f *flakyRT) Remove(ctx context.Context, id runtime.Handle, owner string) error {
	f.calls.Add(1)
	f.mu.Lock()
	fail, gate := f.fail, f.gate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if fail {
		return errors.New("injected: docker daemon unavailable")
	}
	return f.Fake.Remove(ctx, id, owner)
}

func lcScaler(t *testing.T, rt runtime.Backend, b *Budget, profile string, max int, clk *clock) *Scaler {
	t.Helper()
	o := Options{Profile: profile, ScaleSetName: "ci", MaxRunners: max, NamePrefix: "gha-" + profile + "-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Budget: b, RemoveRetry: time.Minute}
	if clk != nil {
		o.Now = clk.Now
	}
	s := New(o, &fakePool{}, rt)
	t.Cleanup(func() {
		if f, ok := rt.(*flakyRT); ok {
			f.setFail(false)
		}
		s.Shutdown(context.Background(), true)
	})
	return s
}

func startBusy(t *testing.T, s *Scaler, rt *testutil.Fake, n int) {
	t.Helper()
	ctx := context.Background()
	if err := s.HandleEvent(ctx, ev(stats(n))); err != nil {
		t.Fatal(err)
	}
	m := stats(n)
	for _, sp := range rt.Started[len(rt.Started)-n:] {
		m.JobStartedMessages = append(m.JobStartedMessages, &scaleset.JobStarted{RunnerName: sp.Name})
	}
	if err := s.HandleEvent(ctx, ev(m)); err != nil {
		t.Fatal(err)
	}
}

// --- GHA-004 --------------------------------------------------------------

// Reconnects keep the same Scaler (runProfile): session down/up never adds
// slots, and the slot is released exactly once when the runner exits.
func TestReconnectsKeepOneSlotPerBusyRunner(t *testing.T) {
	rt := testutil.NewFake()
	b := NewBudget(1)
	s := lcScaler(t, rt, b, "default", 1, nil)
	startBusy(t, s, rt, 1)
	for i := 0; i < 5; i++ {
		s.SetOnline(false)
		if err := s.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		s.SetOnline(true)
		if rt.Count() != 1 || b.Used() != 1 {
			t.Fatalf("reconnect %d: containers=%d budget=%d, want 1/1", i+1, rt.Count(), b.Used())
		}
	}
	rt.Exit(rt.IDs()[0])
	waitFor(t, func() bool { return s.Count() == 0 && b.Used() == 0 }) // slot released just after the list drops it
	if b.Used() != 0 || rt.Count() != 0 {
		t.Fatalf("after exit: containers=%d budget=%d, want 0/0", rt.Count(), b.Used())
	}
	// capacity is usable again without a process restart
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	if rt.Count() != 1 || b.Used() != 1 {
		t.Fatalf("new runner after release: containers=%d budget=%d", rt.Count(), b.Used())
	}
}

// Even if Adopt runs again on the same scaler (or a second scaler of the same
// profile adopts the same container), the runner holds one slot (keyed budget).
func TestAdoptIsIdempotentPerRunner(t *testing.T) {
	rt := testutil.NewFake()
	b := NewBudget(1)
	s := lcScaler(t, rt, b, "default", 1, nil)
	startBusy(t, s, rt, 1)
	for i := 0; i < 3; i++ {
		if err := s.Adopt(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	s.Shutdown(context.Background(), false) // daemon restart: busy runner survives
	s2 := lcScaler(t, rt, b, "default", 1, nil)
	for i := 0; i < 3; i++ {
		_ = s2.Adopt(context.Background())
	}
	if rt.Count() != 1 || b.Used() != 1 || s2.Count() != 1 {
		t.Fatalf("containers=%d budget=%d tracked=%d, want 1/1/1", rt.Count(), b.Used(), s2.Count())
	}
	rt.Exit(rt.IDs()[0])
	waitFor(t, func() bool { return s2.Count() == 0 && b.Used() == 0 })
	if b.Used() != 0 {
		t.Fatalf("budget leaked: %d", b.Used())
	}
}

// While the session is down, no runner is started (registration needs it),
// but demand is served as soon as it is back.
func TestOfflineScalerStartsNoRunners(t *testing.T) {
	rt := testutil.NewFake()
	s := lcScaler(t, rt, nil, "default", 2, nil)
	s.SetOnline(false)
	_ = s.HandleEvent(context.Background(), ev(stats(2)))
	_ = s.Tick(context.Background())
	if rt.Count() != 0 {
		t.Fatalf("started %d runners while offline", rt.Count())
	}
	s.SetOnline(true)
	_ = s.Tick(context.Background())
	if rt.Count() != 2 {
		t.Fatalf("want 2 runners once online, got %d", rt.Count())
	}
}

// A runner that exits while the session is down is cleaned up and releases
// its slot exactly once.
func TestRunnerExitWhileOfflineReleasesOnce(t *testing.T) {
	rt := testutil.NewFake()
	b := NewBudget(2)
	s := lcScaler(t, rt, b, "default", 2, nil)
	startBusy(t, s, rt, 2)
	s.SetOnline(false)
	rt.Exit(rt.IDs()[0])
	waitFor(t, func() bool { return s.Count() == 1 })
	if b.Used() != 1 || rt.Count() != 1 {
		t.Fatalf("containers=%d budget=%d, want 1/1", rt.Count(), b.Used())
	}
	s.SetOnline(true)
	_ = s.Tick(context.Background()) // no double release, no overshoot
	if b.Used() != rt.Count() || b.Used() > 2 {
		t.Fatalf("containers=%d budget=%d", rt.Count(), b.Used())
	}
}

// Two profiles share one budget; one profile's session cycling never changes
// the other's reservations.
func TestReconnectOfOneProfileLeavesOthersAlone(t *testing.T) {
	rt := testutil.NewFake()
	b := NewBudget(3)
	a := lcScaler(t, rt, b, "default", 2, nil)
	g := lcScaler(t, rt, b, "gloss", 2, nil)
	startBusy(t, a, rt, 2)
	startBusy(t, g, rt, 1)
	for i := 0; i < 3; i++ {
		g.SetOnline(false)
		_ = g.Tick(context.Background())
		g.SetOnline(true)
	}
	if b.Used() != 3 || rt.Count() != 3 || a.Count() != 2 || g.Count() != 1 {
		t.Fatalf("budget=%d containers=%d default=%d gloss=%d", b.Used(), rt.Count(), a.Count(), g.Count())
	}
}

// Cold-start adoption above a newly lowered cap counts every survivor and
// starts nothing until capacity permits.
func TestAdoptAboveLoweredCap(t *testing.T) {
	rt := testutil.NewFake()
	for i, n := range []string{"gha-default-a", "gha-default-b", "gha-default-c"} {
		rt.Add("default/ci", runtime.Container{Handle: testutil.FakeHandle("old-" + string(rune('a'+i))), Name: n, Running: true, Created: time.Now()})
	}
	b := NewBudget(2) // cap lowered from 3 to 2 across the restart
	s := lcScaler(t, rt, b, "default", 2, nil)
	if err := s.Adopt(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.Used() != 3 || s.Count() != 3 {
		t.Fatalf("adopted: budget=%d tracked=%d, want 3/3", b.Used(), s.Count())
	}
	_ = s.HandleEvent(context.Background(), ev(stats(5)))
	if rt.Count() != 3 {
		t.Fatalf("started above the cap: %d containers", rt.Count())
	}
	rt.Exit("old-a")
	waitFor(t, func() bool { return s.Count() == 2 })
	_ = s.Tick(context.Background())
	if rt.Count() > 2 || b.Used() != rt.Count() {
		t.Fatalf("after one exit: containers=%d budget=%d (cap 2)", rt.Count(), b.Used())
	}
}

// --- GHA-005 --------------------------------------------------------------

// The ticket's reproduction: maxRunners=1, removal fails, reconcile must not
// start a replacement, and the runner stays tracked with its slot.
func TestFailedRemovalKeepsCapacityAndBlocksReplacement(t *testing.T) {
	rt := &flakyRT{Fake: testutil.NewFake(), fail: true}
	b := NewBudget(1)
	clk := &clock{t: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)}
	s := lcScaler(t, rt, b, "default", 1, clk)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	clk.Add(2 * time.Hour) // MaxLifetime exceeded -> retire -> Remove fails
	_ = s.Tick(context.Background())
	if rt.Count() != 1 || s.Count() != 1 || b.Used() != 1 {
		t.Fatalf("containers=%d tracked=%d budget=%d, want 1/1/1", rt.Count(), s.Count(), b.Used())
	}
	for i := 0; i < 3; i++ { // more demand, more ticks: still no replacement
		_ = s.HandleEvent(context.Background(), ev(stats(1)))
		_ = s.Tick(context.Background())
	}
	if rt.Count() != 1 {
		t.Fatalf("replacement started above cap: %d containers", rt.Count())
	}
}

// Persistent failure, then recovery: retried with backoff, then released once.
func TestFailedRemovalRetriesWithBackoffThenReleases(t *testing.T) {
	rt := &flakyRT{Fake: testutil.NewFake(), fail: true}
	b := NewBudget(1)
	clk := &clock{t: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)}
	s := lcScaler(t, rt, b, "default", 1, clk)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	id := rt.IDs()[0]
	clk.Add(2 * time.Hour)
	_ = s.Tick(context.Background()) // attempt 1 fails, next try in 1m
	_ = s.Tick(context.Background()) // too early: no attempt
	if c := rt.calls.Load(); c != 1 {
		t.Fatalf("retried before backoff: %d calls", c)
	}
	clk.Add(61 * time.Second)
	_ = s.Tick(context.Background()) // attempt 2 fails, next try in 2m
	if c := rt.calls.Load(); c != 2 {
		t.Fatalf("want 2 attempts, got %d", c)
	}
	rt.setFail(false)
	clk.Add(121 * time.Second)
	_ = s.HandleEvent(context.Background(), ev(stats(0))) // no new demand
	_ = s.Tick(context.Background())                      // attempt 3 succeeds
	for _, x := range rt.IDs() {
		if x == id {
			t.Fatal("container still present after successful retry")
		}
	}
	if s.Count() != 0 || b.Used() != 0 {
		t.Fatalf("tracked=%d budget=%d, want 0/0", s.Count(), b.Used())
	}
	_ = s.Tick(context.Background())
	if b.Used() != 0 || rt.calls.Load() != 3 {
		t.Fatalf("double release or extra attempt: budget=%d calls=%d", b.Used(), rt.calls.Load())
	}
}

// Volume slots are released only after confirmed removal.
func TestFailedRemovalKeepsVolumeSlots(t *testing.T) {
	rt := &flakyRT{Fake: testutil.NewFake(), fail: true}
	m := &testutil.FakeMounter{}
	clk := &clock{t: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 1, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, RemoveRetry: time.Minute, Now: clk.Now,
		JobVolumes: []*runtime.JobVolume{{Kind: "repo", Base: t.TempDir(), Mount: "/mnt/repo", M: m}}}, &fakePool{}, rt)
	t.Cleanup(func() { rt.setFail(false); s.Shutdown(context.Background(), true) })
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	name := rt.Started[0].Name
	slots, _ := s.o.JobVolumes[0].Slots()
	if len(slots) != 1 {
		t.Fatalf("want 1 volume slot, got %v", slots)
	}
	clk.Add(2 * time.Hour)
	_ = s.Tick(context.Background())
	if slots, _ := s.o.JobVolumes[0].Slots(); len(slots) != 1 || slots[0] != name {
		t.Fatalf("volume slot released while removal failed: %v", slots)
	}
	if len(m.Detached) != 0 {
		t.Fatalf("slot detached while removal failed: %v", m.Detached)
	}
	rt.setFail(false)
	clk.Add(2 * time.Minute)
	_ = s.Tick(context.Background()) // removal succeeds; demand 1 starts a replacement
	slots, _ = s.o.JobVolumes[0].Slots()
	for _, n := range slots {
		if n == name {
			t.Fatalf("old runner's volume slot not released after removal: %v", slots)
		}
	}
	if len(m.Detached) != 1 {
		t.Fatalf("want exactly one detach (old runner), got %v", m.Detached)
	}
}

// Container already gone (Docker NotFound -> success): released normally.
func TestRemovalOfVanishedContainerReleases(t *testing.T) {
	rt := testutil.NewFake()
	b := NewBudget(1)
	s := lcScaler(t, rt, b, "default", 1, nil)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	id := rt.IDs()[0]
	_ = rt.Remove(context.Background(), testutil.FakeHandle(id), "default/ci") // vanished behind our back
	// watcher sees the exit, retire succeeds; the slot is released right
	// after the runner leaves the list (released() runs after the lock), so
	// wait for both rather than read the budget in between (flaky under load)
	waitFor(t, func() bool { return s.Count() == 0 && b.Used() == 0 })
}

// Concurrent retire requests (job completed, timeout, watcher, shutdown) run
// one removal and release once.
func TestConcurrentRetireIsIdempotent(t *testing.T) {
	gate := make(chan struct{})
	rt := &flakyRT{Fake: testutil.NewFake()}
	b := NewBudget(1)
	s := lcScaler(t, rt, b, "default", 1, nil)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	name := rt.Started[0].Name
	rt.mu.Lock()
	rt.gate = gate
	rt.mu.Unlock()
	var wg sync.WaitGroup
	for _, why := range []string{"job completed", "timeout", "container exited", "shutdown"} {
		wg.Add(1)
		go func() { defer wg.Done(); s.retire(context.Background(), name, why) }()
	}
	time.Sleep(20 * time.Millisecond) // let all four reach retire
	close(gate)
	wg.Wait()
	if c := rt.calls.Load(); c != 1 {
		t.Fatalf("want exactly 1 removal attempt, got %d", c)
	}
	if s.Count() != 0 || b.Used() != 0 {
		t.Fatalf("tracked=%d budget=%d", s.Count(), b.Used())
	}
}

// Shutdown with a removal still failing keeps the container (discoverable by
// owner labels); the next process adopts and retries it.
func TestPendingRemovalSurvivesRestart(t *testing.T) {
	rt := &flakyRT{Fake: testutil.NewFake(), fail: true}
	b := NewBudget(1)
	clk := &clock{t: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 1, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Budget: b, RemoveRetry: time.Minute, Now: clk.Now}, &fakePool{}, rt)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	clk.Add(2 * time.Hour)
	_ = s.Tick(context.Background()) // pending
	s.Shutdown(context.Background(), false)
	if rt.Count() != 1 {
		t.Fatalf("container lost on shutdown: %d", rt.Count())
	}
	// process restart: fresh budget, docker healthy again
	rt.setFail(false)
	rt.Exit(rt.IDs()[0]) // it exited meanwhile
	b2 := NewBudget(1)
	s2 := lcScaler(t, rt, b2, "default", 1, nil)
	if err := s2.Adopt(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rt.Count() != 0 || s2.Count() != 0 || b2.Used() != 0 {
		t.Fatalf("leftover not cleaned: containers=%d tracked=%d budget=%d", rt.Count(), s2.Count(), b2.Used())
	}
}

// An exited leftover whose removal fails at Adopt is tracked and retried.
func TestAdoptRetriesFailedLeftoverRemoval(t *testing.T) {
	rt := &flakyRT{Fake: testutil.NewFake(), fail: true}
	rt.Add("default/ci", runtime.Container{Handle: testutil.FakeHandle("dead"), Name: "gha-default-dead", Running: false})
	b := NewBudget(1)
	clk := &clock{t: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)}
	s := lcScaler(t, rt, b, "default", 1, clk)
	_ = s.Adopt(context.Background())
	if s.Count() != 1 || b.Used() != 1 {
		t.Fatalf("failed leftover removal not tracked: tracked=%d budget=%d", s.Count(), b.Used())
	}
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	if rt.Count() != 1 {
		t.Fatalf("replacement started while leftover may still exist: %d", rt.Count())
	}
	rt.setFail(false)
	clk.Add(2 * time.Minute)
	_ = s.Tick(context.Background())
	if rt.Count() != 1 || b.Used() != 1 { // leftover gone, one new runner started
		t.Fatalf("containers=%d budget=%d, want 1/1", rt.Count(), b.Used())
	}
}

// --- Budget ---------------------------------------------------------------

func TestBudgetIsKeyed(t *testing.T) {
	b := NewBudget(2)
	if !b.TryAcquire("a") || !b.TryAcquire("a") || b.Used() != 1 {
		t.Fatalf("re-acquire of a held key must not take a second slot: used=%d", b.Used())
	}
	b.Force("a")
	b.Force("x")
	if b.Used() != 2 || b.TryAcquire("y") {
		t.Fatalf("used=%d, cap must hold", b.Used())
	}
	b.Release("a")
	b.Release("a")
	b.Release("never")
	if b.Used() != 1 || !b.Holds("x") || b.Holds("a") {
		t.Fatalf("release not idempotent: used=%d", b.Used())
	}
	var nb *Budget
	if !nb.TryAcquire("k") || nb.Used() != 0 {
		t.Fatal("nil budget must be unlimited")
	}
}

// Found on bbb-invoices (0.4.0 deploy): a daemon restart removed an idle
// runner 18s after start, while GitHub had already assigned it a job; the
// job failed. Young idle runners must survive Shutdown(false).
func TestShutdownKeepsYoungIdleRunners(t *testing.T) {
	rt := testutil.NewFake()
	clk := &clock{t: time.Date(2026, 11, 6, 18, 37, 0, 0, time.UTC)}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Now: clk.Now}, &fakePool{}, rt)
	_ = s.HandleEvent(context.Background(), ev(stats(1))) // started now, no job reported yet
	clk.Add(18 * time.Second)
	s.Shutdown(context.Background(), false)
	if rt.Count() != 1 {
		t.Fatalf("young idle runner removed on shutdown (job may be in flight): %d containers", rt.Count())
	}
	// an old idle runner is still removed
	s2 := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Now: clk.Now}, &fakePool{}, rt)
	_ = s2.Adopt(context.Background()) // adopted as busy (unknown state) -> kept
	_ = s2.HandleEvent(context.Background(), ev(stats(2)))
	clk.Add(5 * time.Minute)
	before := rt.Count()
	s2.Shutdown(context.Background(), false)
	if rt.Count() != before-1 {
		t.Fatalf("old idle runner should be removed: before=%d after=%d", before, rt.Count())
	}
	s2.Shutdown(context.Background(), true)
}

type fakeDisk struct {
	mu       sync.Mutex
	prepared map[string]bool
	released []string
	fail     bool
}

func (d *fakeDisk) Prepare(name string) (string, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail {
		return "", "", errors.New("no space")
	}
	d.prepared[name] = true
	return "/d/" + name + "/docker", "/d/" + name + "/work", nil
}
func (d *fakeDisk) Release(name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.prepared, name)
	d.released = append(d.released, name)
	return nil
}

func TestRunnerDiskLifecycle(t *testing.T) {
	rt := testutil.NewFake()
	disk := &fakeDisk{prepared: map[string]bool{}}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Disk: disk}, &fakePool{}, rt)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	if len(rt.Started) != 1 || rt.Started[0].DiskDocker == "" || rt.Started[0].DiskWork == "" {
		t.Fatalf("spec without disk dirs: %+v", rt.Started)
	}
	s.Shutdown(context.Background(), true)
	if len(disk.prepared) != 0 || len(disk.released) != 1 {
		t.Fatalf("disk not released after removal: %+v", disk)
	}
	// prepare failure: no container started, nothing leaked
	disk.fail = true
	rt2 := testutil.NewFake()
	s2 := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 1, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Disk: disk}, &fakePool{}, rt2)
	_ = s2.HandleEvent(context.Background(), ev(stats(1)))
	if rt2.Count() != 0 {
		t.Fatal("runner started without its disk")
	}
	s2.Shutdown(context.Background(), true)
}

// recLifecycle records LifecycleObserver calls.
type recLifecycle struct {
	mu            sync.Mutex
	started, gone []string
}

func (l *recLifecycle) Started(_ context.Context, name, _ string) {
	l.mu.Lock()
	l.started = append(l.started, name)
	l.mu.Unlock()
}

func (l *recLifecycle) Gone(name, _ string) {
	l.mu.Lock()
	l.gone = append(l.gone, name)
	l.mu.Unlock()
}

// rfc GHA-018: the lifecycle observer hears about starts and confirmed removals.
func TestLifecycleObserver(t *testing.T) {
	rt := testutil.NewFake()
	l := &recLifecycle{}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 1, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, Hooks: Hooks{Lifecycle: l}}, &fakePool{}, rt)
	if err := s.HandleEvent(context.Background(), ci.Event{Demand: 1}); err != nil {
		t.Fatal(err)
	}
	if len(l.started) != 1 || len(l.gone) != 0 {
		t.Fatalf("started %v gone %v", l.started, l.gone)
	}
	s.Shutdown(context.Background(), true)
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.gone) != 1 || l.gone[0] != l.started[0] {
		t.Fatalf("gone %v", l.gone)
	}
}

// refreshDisk records the order of Finished and Release (rfc GHA-032).
// refreshVol is a RunnerVolume + Refresher (+ optional Gate) recording
// the order of calls.
type refreshVol struct {
	mu       sync.Mutex
	order    []string
	jobs     map[string]JobInfo
	released []string
	closed   string // Gate: non-empty = closed with this reason
}

func newRefreshVol() *refreshVol { return &refreshVol{jobs: map[string]JobInfo{}} }

func (v *refreshVol) Name() string { return "data" }

func (v *refreshVol) Prepare(name string) (runtime.VolumeMount, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.order = append(v.order, "prepare:"+name)
	return runtime.VolumeMount{Source: "/pool/clones/" + name, Target: "/var/lib/docker"}, nil
}

func (v *refreshVol) Finished(_ context.Context, name string, j JobInfo) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.order = append(v.order, "finished:"+name)
	v.jobs[name] = j
}

func (v *refreshVol) Release(name string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.order = append(v.order, "release:"+name)
	v.released = append(v.released, name)
	return nil
}

func (v *refreshVol) Open() (bool, string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.closed == "", v.closed
}

// after: the calls recorded after (and excluding) the prepares.
func (v *refreshVol) after() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []string
	for _, o := range v.order {
		if !strings.HasPrefix(o, "prepare:") {
			out = append(out, o)
		}
	}
	return strings.Join(out, ",")
}

// A finished runner is offered to the volume (with its job facts and
// result) after its container is gone and before Release; never-busy
// runners and failed removals are not.
func TestRefresherOrdering(t *testing.T) {
	rt := &flakyRT{Fake: testutil.NewFake()}
	d := newRefreshVol()
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, RemoveRetry: time.Minute, Volumes: []RunnerVolume{d}}, &fakePool{}, rt)
	t.Cleanup(func() { rt.setFail(false); s.Shutdown(context.Background(), true) })
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(2)))
	busy, idle := rt.Started[0].Name, rt.Started[1].Name
	m := stats(2)
	m.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: busy, JobMessageBase: scaleset.JobMessageBase{
		OwnerName: "org", RepositoryName: "app", JobWorkflowRef: "org/app/.github/workflows/build.yml@refs/heads/main", EventName: "push"}}}
	_ = s.HandleEvent(ctx, ev(m))

	rt.setFail(true) // removal fails: no promotion, no release yet
	done := stats(1)
	done.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: busy, Result: "succeeded"}}
	_ = s.HandleEvent(ctx, ev(done))
	if d.after() != "" {
		t.Fatalf("container not confirmed gone: nothing may happen yet: %v", d.after())
	}
	rt.setFail(false)
	s.retryPendingRemovals(ctx)
	for i := 0; i < 50 && !strings.Contains(d.after(), "release:"+busy); i++ {
		time.Sleep(10 * time.Millisecond)
		s.o.Now = func() time.Time { return time.Now().Add(time.Hour) }
		s.retryPendingRemovals(ctx)
	}
	if got := d.after(); got != "finished:"+busy+",release:"+busy {
		t.Fatalf("order %s", got)
	}
	j := d.jobs[busy]
	if j.Repo != "org/app" || j.Workflow != "build.yml" || j.Event != "push" || j.Result != "succeeded" {
		t.Fatalf("facts %+v", j)
	}
	s.retire(ctx, idle, "idle timeout")
	if strings.Contains(d.after(), "finished:"+idle) {
		t.Fatal("a runner that never ran a job is not offered")
	}
}

// Found live (rfc GHA-032): the container usually exits before GitHub
// reports the job's result. Capacity is released at once; the disk waits
// for the result and is then offered with it; without a result in time it
// is released unpromoted.
func TestRefresherWaitsForResult(t *testing.T) {
	prev := resultWait
	resultWait = 200 * time.Millisecond
	t.Cleanup(func() { resultWait = prev })
	rt := testutil.NewFake()
	b := NewBudget(2)
	d := newRefreshVol()
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, RemoveRetry: time.Minute, Volumes: []RunnerVolume{d}, Budget: b}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(2)))
	early, never := rt.Started[0].Name, rt.Started[1].Name
	m := stats(2)
	base := scaleset.JobMessageBase{OwnerName: "org", RepositoryName: "app", JobWorkflowRef: "org/app/.github/workflows/b.yml@x", EventName: "push"}
	m.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: early, JobMessageBase: base}, {RunnerName: never, JobMessageBase: base}}
	_ = s.HandleEvent(ctx, ev(m))

	s.retire(ctx, early, "container exited") // exit before the completion message
	if b.Used() != 1 || s.Count() != 1 {
		t.Fatalf("capacity released at once: used=%d count=%d", b.Used(), s.Count())
	}
	d.mu.Lock()
	released := len(d.released)
	d.mu.Unlock()
	if released != 0 {
		t.Fatal("the volume waits for the result")
	}
	done := stats(1)
	done.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: early, Result: "succeeded", JobMessageBase: base}}
	_ = s.HandleEvent(ctx, ev(done))
	waitFor(t, func() bool { d.mu.Lock(); defer d.mu.Unlock(); return len(d.released) == 1 })
	got := d.after()
	d.mu.Lock()
	j := d.jobs[early]
	d.mu.Unlock()
	if got != "finished:"+early+",release:"+early || j.Result != "succeeded" || j.Repo != "org/app" {
		t.Fatalf("order %s facts %+v", got, j)
	}

	s.retire(ctx, never, "container exited") // no result ever comes
	waitFor(t, func() bool { d.mu.Lock(); defer d.mu.Unlock(); return len(d.released) == 2 })
	if strings.Contains(d.after(), "finished:"+never) {
		t.Fatal("no result in time: released without being offered")
	}
}

// A RunnerVolume's mount is added to the runner's spec like any start
// volume; it is prepared before the container starts.
func TestRunnerVolumeMounted(t *testing.T) {
	rt := testutil.NewFake()
	v := newRefreshVol()
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 1, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Volumes: []RunnerVolume{v}}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	if len(rt.Started) != 1 {
		t.Fatal("runner started")
	}
	sp := rt.Started[0]
	found := false
	for _, m := range sp.Mounts {
		if m.Target == "/var/lib/docker" && m.Source == "/pool/clones/"+sp.Name {
			found = true
		}
	}
	if !found || sp.DiskDocker != "" {
		t.Fatalf("mounts %+v diskDocker %q", sp.Mounts, sp.DiskDocker)
	}
}

// A closed Gate holds every new runner back (jobs stay queued, reason in
// queue_length); opening it lets them start.
func TestRunnerVolumeGate(t *testing.T) {
	rt := testutil.NewFake()
	v := newRefreshVol()
	v.closed = "space"
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Volumes: []RunnerVolume{v}}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(2)))
	if len(rt.Started) != 0 {
		t.Fatal("closed gate: nothing starts")
	}
	s.mu.Lock()
	n, reason := s.queueN, s.queueReason
	s.mu.Unlock()
	if n != 2 || reason != "space" {
		t.Fatalf("queue %d %q", n, reason)
	}
	v.mu.Lock()
	v.closed = ""
	v.mu.Unlock()
	_ = s.HandleEvent(ctx, ev(stats(2)))
	if len(rt.Started) != 2 {
		t.Fatalf("open gate: started %d", len(rt.Started))
	}
}

func (v *refreshVol) Runners() ([]string, error) {
	return []string{"gha-default-live", "gha-default-stale", "other-profile-x"}, nil
}

// After a crash: clones of runners this scaler doesn't know (its prefix
// only) are released; live and other profiles' are kept.
func TestCleanupStaleVolumes(t *testing.T) {
	rt := testutil.NewFake()
	v := newRefreshVol()
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 1, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Volumes: []RunnerVolume{v}}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	s.mu.Lock()
	s.runners["gha-default-live"] = &runner{name: "gha-default-live"}
	s.mu.Unlock()
	s.CleanupStaleSlots()
	if got := strings.Join(v.released, ","); got != "gha-default-stale" {
		t.Fatalf("released %s", got)
	}
}

// The image a runner runs is recorded at start, reported in Runners() (job
// summaries) and per version in runner_image_info.
func TestRunnerImageRecorded(t *testing.T) {
	rt := testutil.NewFake()
	m := metrics.New("t")
	pm := m.Profile(metrics.ProfileID{Profile: "default", ScaleSet: "ci", Driver: "github"})
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Template: runtime.RunnerSpec{Image: "ghcr.io/x/gha-runner:0.21.1"},
		Metrics: pm}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	_ = s.HandleEvent(context.Background(), ev(stats(2)))
	rs := s.Runners()
	if len(rs) != 2 || rs[0].Image.Ref != "ghcr.io/x/gha-runner:0.21.1" || rs[0].Image.Version != "fake-0.21.1" {
		t.Fatalf("runners %+v", rs)
	}
	s.publishState()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	b := rec.Body
	if !strings.Contains(b.String(), `runbox_runner_image_info{driver="github",image="ghcr.io/x/gha-runner:0.21.1",profile="default",scale_set="ci",version="fake-0.21.1"} 2`) {
		t.Fatalf("metric missing:\n%s", grepLines(b.String(), "runner_image_info"))
	}
}

func grepLines(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
