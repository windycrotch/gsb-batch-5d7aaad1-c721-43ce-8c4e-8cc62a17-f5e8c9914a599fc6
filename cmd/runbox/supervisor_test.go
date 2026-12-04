package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/configuration"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/scaler"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

// rfc GHA-029 §3/§4: the supervisor applies reloads to running profiles.

// idlePool: a session that just waits (counts its runs).
type idlePool struct {
	mu   sync.Mutex
	runs int
}

func (p *idlePool) Info() ci.PoolInfo                      { return ci.PoolInfo{} }
func (p *idlePool) Accept(context.Context, []string) error { return nil }
func (p *idlePool) Revoke(context.Context, string) error   { return nil }
func (p *idlePool) Delete(context.Context) error           { return nil }
func (p *idlePool) Register(_ context.Context, n string) (ci.Registration, error) {
	return ci.Registration{ID: n}, nil
}
func (p *idlePool) Run(ctx context.Context, _ ci.Handler) error {
	p.mu.Lock()
	p.runs++
	p.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

func supProfile(id string, max int) config.Profile {
	p := testProfile(id, id)
	p.Config.MaxRunners = max
	p.Config.Run.NamePrefix = "gha-" + id + "-"
	p.Config.Volumes = config.VolumesConfig{}
	return p
}

func newTestSupervisor(t *testing.T) (*supervisor, map[string]*idlePool, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	d := &daemon{log: discard(), res: &config.Resolved{}}
	d.budget = scaler.NewBudget(10)
	pools := map[string]*idlePool{}
	var mu sync.Mutex
	s := newSupervisor(ctx, d)
	s.start = func(_ context.Context, p config.Profile) (readyProfile, error) {
		mu.Lock()
		defer mu.Unlock()
		pool := &idlePool{}
		pools[p.ID] = pool
		return readyProfile{p: p, pool: pool, log: discard(), rt: testutil.NewFake()}, nil
	}
	t.Cleanup(func() { cancel(); _ = s.wait() })
	return s, pools, cancel
}

func waitScaler(t *testing.T, s *supervisor, id string) *scaler.Scaler {
	t.Helper()
	for i := 0; i < 200; i++ {
		s.mu.Lock()
		pr := s.run[id]
		s.mu.Unlock()
		if pr != nil && pr.scaler() != nil {
			return pr.scaler()
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("profile %s not running", id)
	return nil
}

func running(s *supervisor) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	for id := range s.run {
		out[id] = true
	}
	return out
}

func TestSupervisorAddChangeRemove(t *testing.T) {
	s, pools, _ := newTestSupervisor(t)
	a := supProfile("a", 2)
	s.startProfile(a)
	scA := waitScaler(t, s, "a")

	// live change: same scaler instance, new values
	a2 := supProfile("a", 2)
	a2.Config.MinRunners = 1
	s.apply(&config.Resolved{Profiles: []config.Profile{a2}}, []string{"profiles.a.minRunners"})
	if waitScaler(t, s, "a") != scA {
		t.Fatal("a live change must not restart the profile")
	}

	// added profile b
	b := supProfile("b", 1)
	s.apply(&config.Resolved{Profiles: []config.Profile{a2, b}}, []string{"profiles.b.url"})
	waitScaler(t, s, "b")

	// profile-class change of b (labels): b restarts, a untouched
	scB := waitScaler(t, s, "b")
	b2 := supProfile("b", 1)
	b2.Config.Labels = []string{"new"}
	s.apply(&config.Resolved{Profiles: []config.Profile{a2, b2}}, []string{"profiles.b.labels"})
	if waitScaler(t, s, "b") == scB || waitScaler(t, s, "a") != scA {
		t.Fatal("only b restarts")
	}

	// removed profile a
	s.apply(&config.Resolved{Profiles: []config.Profile{b2}}, []string{"profiles.a.url"})
	if r := running(s); r["a"] || !r["b"] {
		t.Fatalf("a removed: %v", r)
	}
	_ = pools
}

// Found live on 0.19.1 (bbb-invoices): a reload that restarts every
// running profile left none running between stop and start; wait()
// returned, the daemon exited 0 and its context cancel failed the
// restarting profile's preflight ("context canceled").
func TestSupervisorRestartOfAllProfilesKeepsDaemon(t *testing.T) {
	s, _, _ := newTestSupervisor(t)
	start := s.start
	s.startProfile(supProfile("a", 1))
	waitScaler(t, s, "a")
	waited := make(chan struct{})
	go func() { _ = s.wait(); close(waited) }()
	s.start = func(ctx context.Context, p config.Profile) (readyProfile, error) {
		time.Sleep(100 * time.Millisecond) // a real preflight (docker info, image) takes time
		return start(ctx, p)
	}
	a2 := supProfile("a", 1)
	a2.Config.Labels = []string{"new"}
	s.apply(&config.Resolved{Profiles: []config.Profile{a2}}, []string{"profiles.a.labels"})
	waitScaler(t, s, "a")
	select {
	case <-waited:
		t.Fatal("wait() returned while the only profile restarted: the daemon would exit")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSupervisorPreflightFailureKeepsOthers(t *testing.T) {
	s, _, _ := newTestSupervisor(t)
	s.startProfile(supProfile("a", 1))
	waitScaler(t, s, "a")
	s.start = func(context.Context, config.Profile) (readyProfile, error) {
		return readyProfile{}, context.DeadlineExceeded
	}
	s.apply(&config.Resolved{Profiles: []config.Profile{supProfile("a", 1), supProfile("c", 1)}}, []string{"profiles.c.url"})
	if r := running(s); !r["a"] || r["c"] {
		t.Fatalf("failed preflight: %v", r)
	}
}

func TestSupervisorSubscribeGlobalMax(t *testing.T) {
	s, _, _ := newTestSupervisor(t)
	rl := &reloader{effective: configuration.NewStatic(nil), cur: &config.Resolved{GlobalMax: 3}}
	s.subscribe(rl)
	rl.effective.Replace(map[string]any{"global": map[string]any{"maxRunners": "3"}})
	if s.d.budget.Limit() != 3 {
		t.Fatalf("budget %d", s.d.budget.Limit())
	}
}

func TestProfilesNeeding(t *testing.T) {
	got := profilesNeeding([]string{"profiles.a.labels", "profiles.b.minRunners", "profiles.c.maxRunners", "user"}, config.ReloadProfile)
	if !got["a"] || got["b"] || !got["c"] || len(got) != 2 {
		t.Fatal(got)
	}
}

// preflightRT: a fake backend whose preflight fails for one image.
type preflightRT struct {
	*testutil.Fake
	mu     sync.Mutex
	bad    string
	images []string
}

func (p *preflightRT) Preflight(_ context.Context, s runtime.PreflightSpec) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.images = append(p.images, s.Image)
	if s.Image == p.bad {
		return errors.New("pull denied")
	}
	return nil
}

// A reloaded runner.image is pulled/checked before new runners use it; a
// failing one keeps the previous runner settings (rfc GHA-029 §4).
func TestSupervisorPreflightsNewImage(t *testing.T) {
	s, _, _ := newTestSupervisor(t)
	rt := &preflightRT{Fake: testutil.NewFake(), bad: "img:broken"}
	s.start = func(_ context.Context, p config.Profile) (readyProfile, error) {
		return readyProfile{p: p, pool: &idlePool{}, log: discard(), rt: rt}, nil
	}
	a := supProfile("a", 2)
	s.startProfile(a)
	waitScaler(t, s, "a")
	s.mu.Lock()
	pr := s.run["a"]
	s.mu.Unlock()

	images := func() []string { rt.mu.Lock(); defer rt.mu.Unlock(); return append([]string(nil), rt.images...) }
	settle := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for pr.profile().Run.Image != want {
			if time.Now().After(deadline) {
				t.Fatalf("image %s, want %s (preflights %v)", pr.profile().Run.Image, want, images())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	good := supProfile("a", 2)
	good.Config.Run.Image = "img:2"
	s.updateLive(pr, good)
	settle("img:2")
	if got := images(); len(got) != 1 || got[0] != "img:2" {
		t.Fatalf("new image preflighted: %v", got)
	}
	bad := supProfile("a", 2)
	bad.Config.Run.Image = "img:broken"
	s.updateLive(pr, bad)
	for len(images()) < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if img := pr.profile().Run.Image; img != "img:2" {
		t.Fatalf("failed image must keep the previous settings: %s", img)
	}
	same := supProfile("a", 3)
	same.Config.Run.Image = "img:2"
	n := len(images())
	s.updateLive(pr, same)
	if len(images()) != n || pr.profile().MaxRunners != 3 {
		t.Fatalf("unchanged image must not be pulled again; other changes apply at once (%d)", pr.profile().MaxRunners)
	}
}

// A removed profile's scale set is deleted once its runners are gone.
func TestSupervisorDeletesRemovedScaleSet(t *testing.T) {
	removePoll = 10 * time.Millisecond
	t.Cleanup(func() { removePoll = 30 * time.Second })
	s, _, _ := newTestSupervisor(t)
	pool := &stubPool{}
	rt := testutil.NewFake()
	s.start = func(_ context.Context, p config.Profile) (readyProfile, error) {
		return readyProfile{p: p, pool: pool, log: discard(), rt: rt}, nil
	}
	s.startProfile(supProfile("gone", 1))
	waitScaler(t, s, "gone")
	s.apply(&config.Resolved{}, []string{"profiles.gone.url"})
	waitUntil(t, func() bool { pool.mu.Lock(); defer pool.mu.Unlock(); return pool.deleted })
	// a profile only restarted (still in the config) keeps its scale set
	pool2 := &stubPool{}
	s.start = func(_ context.Context, p config.Profile) (readyProfile, error) {
		return readyProfile{p: p, pool: pool2, log: discard(), rt: rt}, nil
	}
	s.startProfile(supProfile("kept", 1))
	waitScaler(t, s, "kept")
	k2 := supProfile("kept", 1)
	k2.Config.Labels = []string{"x"}
	s.apply(&config.Resolved{Profiles: []config.Profile{k2}}, []string{"profiles.kept.labels"})
	time.Sleep(50 * time.Millisecond)
	pool2.mu.Lock()
	deleted := pool2.deleted
	pool2.mu.Unlock()
	if deleted {
		t.Fatal("restarted profile's scale set deleted")
	}
}

// slowRT: a backend whose preflight blocks until released (a big image
// unpacking; rfc RBX-002).
type slowRT struct {
	*testutil.Fake
	release chan struct{}
	started chan string
}

func (p *slowRT) Preflight(ctx context.Context, s runtime.PreflightSpec) error {
	p.started <- s.Image
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A new runner image is preflighted in the background: the reload returns
// at once (other changes and later reloads are not held up), the profile
// keeps its previous runner settings until the preflight passes, and a
// newer image supersedes a pending one (rfc RBX-002).
func TestSupervisorPreflightDoesNotBlockReload(t *testing.T) {
	s, _, _ := newTestSupervisor(t)
	rt := &slowRT{Fake: testutil.NewFake(), release: make(chan struct{}), started: make(chan string, 4)}
	s.start = func(_ context.Context, p config.Profile) (readyProfile, error) {
		return readyProfile{p: p, pool: &idlePool{}, log: discard(), rt: rt}, nil
	}
	s.startProfile(supProfile("a", 2))
	waitScaler(t, s, "a")
	s.mu.Lock()
	pr := s.run["a"]
	s.mu.Unlock()

	next := supProfile("a", 2)
	next.Config.Run.Image = "img:2"
	done := make(chan struct{})
	go func() { s.updateLive(pr, next); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("updateLive blocked on the image preflight")
	}
	if got := <-rt.started; got != "img:2" {
		t.Fatalf("preflight of %s", got)
	}
	if img := pr.profile().Run.Image; img == "img:2" {
		t.Fatal("new image applied before its preflight passed")
	}
	newer := supProfile("a", 2)
	newer.Config.Run.Image = "img:3"
	s.updateLive(pr, newer) // supersedes img:2 (its preflight is cancelled)
	if got := <-rt.started; got != "img:3" {
		t.Fatalf("preflight of %s", got)
	}
	close(rt.release)
	deadline := time.Now().Add(3 * time.Second)
	for pr.profile().Run.Image != "img:3" {
		if time.Now().After(deadline) {
			t.Fatalf("img:3 not applied after its preflight: %s", pr.profile().Run.Image)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if pr.profile().Run.Image != "img:3" {
		t.Fatal("the superseded img:2 must never be applied")
	}
}
