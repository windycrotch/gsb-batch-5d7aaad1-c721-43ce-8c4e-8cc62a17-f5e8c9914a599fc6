package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/regcache"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/scaler"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

// stubPool is a ci.Pool that registers runners and records Delete; Run blocks.
type stubPool struct {
	mu      sync.Mutex
	n       int
	deleted bool
	log     *slog.Logger
}

func (p *stubPool) Info() ci.PoolInfo                      { return ci.PoolInfo{} }
func (p *stubPool) Accept(context.Context, []string) error { return nil }
func (p *stubPool) Revoke(context.Context, string) error   { return nil }
func (p *stubPool) Delete(context.Context) error {
	p.mu.Lock()
	p.deleted = true
	p.mu.Unlock()
	return nil
}
func (p *stubPool) Register(_ context.Context, name string) (ci.Registration, error) {
	p.mu.Lock()
	p.n++
	p.mu.Unlock()
	return ci.Registration{ID: name}, nil
}
func (p *stubPool) Run(ctx context.Context, _ ci.Handler) error { <-ctx.Done(); return ctx.Err() }
func (p *stubPool) WithLogger(l *slog.Logger)                   { p.log = l }

// fakeDriver is registered as "testfake" so prepare/preflight can run without GitHub.
type fakeDriver struct {
	mu      sync.Mutex
	spec    ci.PoolSpec
	openErr error
	pool    *stubPool
}

func (f *fakeDriver) Name() string            { return "testfake" }
func (f *fakeDriver) Image() ci.ImageContract { return ci.ImageContract{Contract: "testfake/v1"} }
func (f *fakeDriver) Open(_ context.Context, s ci.PoolSpec) (ci.Pool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spec = s
	if f.openErr != nil {
		return nil, f.openErr
	}
	f.pool = &stubPool{}
	return f.pool, nil
}

var testDriver = &fakeDriver{}

func init() { ci.Register(testDriver) }

// fakeDocker is a runtime.Backend recording preflight and listing (the
// rest from testutil.Fake).
type fakeDocker struct {
	*testutil.Fake
	preErr    error
	pre       runtime.PreflightSpec
	listOwner string
	list      []runtime.Container
}

func newFakeDocker() *fakeDocker { return &fakeDocker{Fake: testutil.NewFake()} }

func (f *fakeDocker) Name() string { return "sysbox-runc" }
func (f *fakeDocker) Preflight(_ context.Context, p runtime.PreflightSpec) error {
	f.pre = p
	return f.preErr
}
func (f *fakeDocker) List(_ context.Context, owner string) ([]runtime.Container, error) {
	f.listOwner = owner
	return f.list, nil
}

// useBackend makes every profile resolve to b (restored at test end).
func useBackend(t *testing.T, b runtime.Backend) {
	t.Helper()
	prev := backendOf
	backendOf = func(string) (runtime.Backend, error) { return b, nil }
	t.Cleanup(func() { backendOf = prev })
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func bufLogger() (*slog.Logger, *syncBuf) {
	b := &syncBuf{}
	return slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})), b
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// testProfile: a profile with no volumes (nothing staged) and the fake driver.
func testProfile(id, name string) config.Profile {
	c := config.Default()
	c.Name, c.Driver = name, "testfake"
	c.MaxRunners = 2
	c.Run.Image, c.Run.Runtime, c.Run.Network = "img:1", "sysbox-runc", "gha-ci"
	c.Run.NamePrefix = "gha-" + id + "-"
	c.Run.Timeouts.Lifetime.Duration = time.Hour
	c.Run.Timeouts.Idle.Duration = time.Hour
	c.Volumes = config.VolumesConfig{}
	return config.Profile{ID: id, Config: c}
}

func scrape(t *testing.T, rec *metrics.Recorder) string {
	t.Helper()
	w := httptest.NewRecorder()
	rec.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return w.Body.String()
}

// startOne builds the profile's scaler via d.newScaler, asks for demand
// runners and returns the scaler (shut down at test end).
func startOne(t *testing.T, d *daemon, rt *testutil.Fake, p config.Profile, pm *metrics.Profile, demand int) *scaler.Scaler {
	t.Helper()
	sc, err := d.newScaler(readyProfile{p: p, pool: &stubPool{}, log: discard()}, rt, pm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sc.Shutdown(context.Background(), true) })
	if err := sc.HandleEvent(context.Background(), ci.Event{Demand: demand}); err != nil {
		t.Fatal(err)
	}
	return sc
}

// The runner container template: config -> spec, slices -> Slice,
// floors only with a min (or admission), IODev only with I/O limits.
func TestRunnerSpecFromConfig(t *testing.T) {
	var ioAt []string
	ioDeviceOf = func(p string) (string, error) { ioAt = append(ioAt, p); return "8:0", nil }
	t.Cleanup(func() { ioDeviceOf = ioDevice })

	p := testProfile("acme", "acme-ci")
	p.Config.Run.Resources.Max = config.ResourceMax{CPUs: 2, MemoryMB: 4096, Pids: 500}
	p.Config.Run.RegistryMirror = "https://mirror.example.com"
	d := &daemon{log: discard(), slices: map[string]string{"acme": "runbox-runners-acme.slice"}}
	s, err := d.runnerSpec(p, discard())
	if err != nil {
		t.Fatal(err)
	}
	if s.Image != "img:1" || s.Network != "gha-ci" || s.CPUs != 2 || s.MemoryMB != 4096 ||
		s.PidsLimit != 500 || s.RegistryMirror != "https://mirror.example.com" || s.Slice != "runbox-runners-acme.slice" {
		t.Fatalf("spec: %+v", s)
	}
	if s.CPUShares != 0 || s.MemoryLowMB != 0 || s.IOWeight != 0 || s.IODev != "" || len(ioAt) != 0 {
		t.Fatalf("no min, no admission, no I/O limits: runtime defaults expected: %+v ioAt=%v", s, ioAt)
	}
	// a profile without a slice stays in Docker's default cgroup
	if s, _ := d.runnerSpec(testProfile("other", "o"), discard()); s.Slice != "" {
		t.Fatalf("profile without slice: Slice=%q", s.Slice)
	}
	// admission on (ledger set): a runner without min still gets explicit shares
	d.ledger = scaler.NewLedger(scaler.Capacity{CPUs: 4}, nil)
	if s, _ := d.runnerSpec(p, discard()); s.CPUShares != 102 || s.MemoryLowMB != 0 {
		t.Fatalf("admission floor: shares=%d memLow=%d", s.CPUShares, s.MemoryLowMB)
	}
	p.Config.Run.Resources.Min = config.ResourceMin{CPUs: 1, MemoryMB: 512}
	s, _ = d.runnerSpec(p, discard())
	wantIO := uint16(0)
	if bfqAvailable() {
		wantIO = 100
	}
	if s.CPUShares != 1024 || s.MemoryLowMB != 512 || s.IOWeight != wantIO {
		t.Fatalf("min floors: shares=%d memLow=%d io=%d (want io %d)", s.CPUShares, s.MemoryLowMB, s.IOWeight, wantIO)
	}
	// I/O limits: device of Docker's root, or of the disk images when capped
	p.Config.Run.Resources.Max.IOReadMBps, p.Config.Run.Resources.Max.IOWriteIOPS = 50, 300
	s, err = d.runnerSpec(p, discard())
	if err != nil || s.IODev != "8:0" || s.IOReadBps != 50<<20 || s.IOWriteIOPS != 300 || s.IOWriteBps != 0 || ioAt[0] != "/var/lib/docker" {
		t.Fatalf("I/O limits: %v %+v at=%v", err, s, ioAt)
	}
	p.Config.Run.Resources.Max.DiskMB = 1024
	if _, err := d.runnerSpec(p, discard()); err != nil || ioAt[1] != filepath.Dir(diskRoot()) {
		t.Fatalf("disk-capped runners: device of %v (%v)", ioAt, err)
	}
	ioDeviceOf = func(string) (string, error) { return "", errors.New("no such device") }
	if _, err := d.runnerSpec(p, discard()); err == nil || !strings.Contains(err.Error(), "runner I/O limits") {
		t.Fatalf("device lookup failure must fail the spec: %v", err)
	}
	p.Config.Volumes = config.VolumesConfig{"bad": {HostPath: "/x", MountPath: "/y", Mode: "zz"}}
	if _, err := d.runnerSpec(p, discard()); err == nil || !strings.Contains(err.Error(), "volumes.bad") {
		t.Fatalf("bad volume mode: %v", err)
	}
}

// newScaler wiring as seen from the runners it starts: template, name
// prefix, MinRunners, budget, ledger Need, BudgetMetrics, job store dir.
func TestNewScalerWiring(t *testing.T) {
	state := t.TempDir()
	t.Setenv("STATE_DIRECTORY", state)
	rt := testutil.NewFake()
	rec := metrics.New("test")
	d := &daemon{log: discard(), rec: rec, slices: map[string]string{"acme": "runbox-runners-acme.slice"}}
	d.budget = scaler.NewBudget(1)
	d.ledger = scaler.NewLedger(scaler.Capacity{CPUs: 4, MemoryMB: 8192}, nil)
	p := testProfile("acme", "acme-ci")
	p.Config.MinRunners = 1
	p.Config.Run.Resources.Min = config.ResourceMin{CPUs: 1.5, MemoryMB: 1024}
	sc := startOne(t, d, rt, p, rec.Profile(metricsID(p)), 0) // MinRunners alone starts one
	if len(rt.Started) != 1 {
		t.Fatalf("MinRunners=1 must start one runner, started %d", len(rt.Started))
	}
	s := rt.Started[0]
	if !strings.HasPrefix(s.Name, "gha-acme-") || s.Slice != "runbox-runners-acme.slice" || s.CPUShares != 1536 ||
		s.MemoryLowMB != 1024 || s.Owner != "acme/acme-ci" || s.Profile != "acme" || s.ScaleSet != "acme-ci" {
		t.Fatalf("started spec: %+v", s)
	}
	if s.RegistryCache.URL != "" {
		t.Fatalf("no registry cache link: %+v", s.RegistryCache)
	}
	if d.budget.Used() != 1 {
		t.Fatalf("budget used %d", d.budget.Used())
	}
	if b := d.ledger.Booked(); b.CPUs != 1.5 || b.MemoryMB != 1024 {
		t.Fatalf("ledger must book the profile's min (Need): %+v", b)
	}
	if m := scrape(t, rec); !strings.Contains(m, "runbox_global_runners 1") {
		t.Fatalf("BudgetMetrics not wired to the recorder:\n%s", grepLines(m, "global_runners"))
	}
	// shared budget: a second profile can't start above the root cap
	rt2 := testutil.NewFake()
	startOne(t, d, rt2, testProfile("b", "b-ci"), nil, 1)
	if len(rt2.Started) != 0 {
		t.Fatal("budget is shared: second profile must be deferred")
	}
	// job store in stateDir(): a started job is persisted per owner
	name := s.Name
	if err := sc.HandleEvent(context.Background(), ci.Event{Demand: 1, Started: []ci.RunnerJob{{Runner: name,
		Job: ci.Job{Name: "build", Owner: "o", Repository: "r", WorkflowRef: "o/r/.github/workflows/ci.yml@main"}}}}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(state, "jobs-acme__acme-ci.json"))
	if err != nil || !strings.Contains(string(b), name) || !strings.Contains(string(b), "ci.yml") {
		t.Fatalf("job store: %v %s", err, b)
	}
	// IdleTimeout passed through: an idle runner above MinRunners is recycled
	p3 := testProfile("idle", "idle-ci")
	p3.Config.Run.Timeouts.Idle.Duration = time.Nanosecond
	rt3 := testutil.NewFake()
	sc3 := startOne(t, &daemon{log: discard()}, rt3, p3, nil, 1)
	time.Sleep(time.Millisecond)
	_ = sc3.HandleEvent(context.Background(), ci.Event{Demand: 0})
	if len(rt3.Removed) != 1 {
		t.Fatalf("idle runner past idleTimeout must be removed: removed=%v", rt3.Removed)
	}
}

// Admission.Priority and Admission.MaxWait reach the scaler.
func TestNewScalerAdmissionPriorityAndMaxWait(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	mk := func(id string, prio int) config.Profile {
		p := testProfile(id, id+"-ci")
		p.Config.Run.Resources.Min.CPUs = 1
		p.Config.Run.Priority = prio
		return p
	}
	for _, c := range []struct {
		prioB   int
		started bool
	}{{0, false}, {20, true}} {
		d := &daemon{log: discard()}
		d.ledger = scaler.NewLedger(scaler.Capacity{CPUs: 1}, nil)
		d.ledger.Force("x/y/held", scaler.Capacity{CPUs: 1})
		rtA, rtB := testutil.NewFake(), testutil.NewFake()
		startOne(t, d, rtA, mk("a", 10), nil, 1) // no room: queued with priority 10
		d.ledger.Release("x/y/held")
		startOne(t, d, rtB, mk("b", c.prioB), nil, 1)
		if len(rtA.Started) != 0 || (len(rtB.Started) == 1) != c.started {
			t.Fatalf("priority b=%d: a started %d, b started %d (want b started=%v)", c.prioB, len(rtA.Started), len(rtB.Started), c.started)
		}
	}
	// maxWait: a wait longer than it is counted as overdue
	rec := metrics.New("test")
	d := &daemon{log: discard(), rec: rec}
	d.ledger = scaler.NewLedger(scaler.Capacity{CPUs: 1}, nil)
	d.ledger.Force("x/y/held", scaler.Capacity{CPUs: 1})
	p := mk("w", 0)
	p.Config.Run.Timeouts.Admission.Duration = time.Nanosecond
	sc := startOne(t, d, testutil.NewFake(), p, rec.Profile(metricsID(p)), 1)
	time.Sleep(time.Millisecond)
	_ = sc.HandleEvent(context.Background(), ci.Event{Demand: 1})
	if m := scrape(t, rec); !strings.Contains(m, `runbox_admission_overdue_total{driver="testfake",profile="w",scale_set="w-ci"} 1`) {
		t.Fatalf("maxWait not passed through:\n%s", grepLines(m, "admission"))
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

// cacheServer runs an in-process registry cache control socket (and public
// API) like probe_test.go; returns the resolved config and the token set.
func cacheServer(t *testing.T) (config.RegistryCacheConfig, *regcache.Runners) {
	t.Helper()
	dir := t.TempDir()
	st, _ := regcache.OpenStore(filepath.Join(dir, "cache"), nil)
	rs := regcache.NewRunners()
	gw := regcache.New(regcache.Options{}, rs, st)
	pub, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "ctl.sock")
	ctl, err := regcache.ListenUnix(sock, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	s1 := &http.Server{Handler: regcache.Public(gw, rs)}
	s2 := &http.Server{Handler: regcache.Control(rs, gw, st, nil)}
	go func() { _ = s1.Serve(pub) }()
	go func() { _ = s2.Serve(ctl) }()
	t.Cleanup(func() { s1.Close(); s2.Close() })
	return config.RegistryCacheConfig{Enabled: true, Listen: pub.Addr().String(), Control: sock}, rs
}

// The registry cache link per profile: runners of a profile with registries
// get the cache URL, normalized registries and a registered token; the
// periodic sync restores tokens the cache lost; others pull directly.
func TestCacheLinkWiringAndSync(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	if newCacheLink(&config.Resolved{}, discard()) != nil {
		t.Fatal("disabled registry cache must give a nil link")
	}
	gc, rs := cacheServer(t)
	res := &config.Resolved{RegistryCache: gc}
	d := &daemon{res: res, log: discard()}
	d.gw = newCacheLink(res, discard())
	if d.gw == nil || d.gw.url() != "http://"+gc.Listen {
		t.Fatalf("link: %+v", d.gw)
	}
	p := testProfile("acme", "acme-ci")
	p.Config.Run.Registries = []string{"Docker.io", "ghcr.io"}
	rt := testutil.NewFake()
	sc := startOne(t, d, rt, p, nil, 1)
	if len(rt.Started) != 1 {
		t.Fatalf("started %d", len(rt.Started))
	}
	cs := rt.Started[0].RegistryCache
	if cs.URL != "http://"+gc.Listen || strings.Join(cs.Registries, ",") != "docker.io,ghcr.io" || cs.Token == "" || !rs.Known(cs.Token) {
		t.Fatalf("runner cache spec: %+v known=%v", cs, rs.Known(cs.Token))
	}
	// a profile without registries: no cache client, no token
	rt2 := testutil.NewFake()
	startOne(t, d, rt2, testProfile("plain", "plain-ci"), nil, 1)
	if len(rt2.Started) != 1 || rt2.Started[0].RegistryCache.Token != "" {
		t.Fatalf("profile without registries got a cache token: %+v", rt2.Started[0].RegistryCache)
	}
	// re-sync after a registry cache restart (tokens lost)
	d.gw.track(sc)
	rs.Sync(nil)
	if err := d.gw.syncOnce(context.Background()); err != nil || !rs.Known(cs.Token) || rs.Len() != 1 {
		t.Fatalf("syncOnce: %v known=%v len=%d", err, rs.Known(cs.Token), rs.Len())
	}
	// syncLoop: first sync runs at once; unreachable is logged once
	rs.Sync(nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.gw.syncLoop(ctx); close(done) }()
	waitFor(t, func() bool { return rs.Known(cs.Token) })
	cancel()
	<-done
	log, buf := bufLogger()
	bad := &cacheLink{c: regcache.NewClient(filepath.Join(t.TempDir(), "none.sock")), log: log}
	ctx, cancel = context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() { bad.syncLoop(ctx); close(done) }()
	waitFor(t, func() bool { return strings.Contains(buf.String(), "registry cache unreachable") })
	cancel()
	<-done
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func TestPrepare(t *testing.T) {
	ctx := context.Background()
	p := testProfile("acme", "acme-ci")
	p.Config.URL, p.Config.Labels, p.Config.RunnerGroup, p.Config.Token = "https://github.com/acme", []string{"linux", "ACME-CI"}, "g", "tok"
	dk := newFakeDocker()
	dk.list = []runtime.Container{{Handle: testutil.FakeHandle("a")}, {Handle: testutil.FakeHandle("b")}}
	pool, err := prepare(ctx, dk, p, discard())
	if err != nil {
		t.Fatal(err)
	}
	if want := (runtime.PreflightSpec{Network: "gha-ci", Image: "img:1", Contract: "testfake/v1"}); dk.pre != want {
		t.Fatalf("backend preflight: %+v", dk.pre)
	}
	s := testDriver.spec
	if s.Profile != "acme" || s.Name != "acme-ci" || s.URL != "https://github.com/acme" || s.Group != "g" || s.MaxRunners != 2 ||
		s.Credentials.Token != "tok" || s.Version != version || strings.Join(s.Labels, ",") != "acme-ci,linux" {
		t.Fatalf("pool spec: %+v", s)
	}
	if n, err := s.LiveRunners(ctx); n != 2 || err != nil || dk.listOwner != "acme/acme-ci" {
		t.Fatalf("LiveRunners: %d %v owner=%q", n, err, dk.listOwner)
	}
	if sp := pool.(*stubPool); sp.log == nil {
		t.Fatal("pool logger not set")
	}
	for name, c := range map[string]struct {
		dk   *fakeDocker
		mut  func(*config.Profile)
		open error
		want string
	}{
		"driver":  {newFakeDocker(), func(p *config.Profile) { p.Config.Driver = "nope" }, nil, "unknown CI driver"},
		"runtime": {&fakeDocker{Fake: testutil.NewFake(), preErr: errors.New("no sysbox")}, nil, nil, "no sysbox"},
		"volume": {newFakeDocker(), func(p *config.Profile) {
			p.Config.Volumes = config.VolumesConfig{"repo": {HostPath: "/nonexistent/x"}}
		}, nil, "volumes.repo.hostPath"},
		"open": {newFakeDocker(), nil, errors.New("bad credentials"), "bad credentials"},
	} {
		q := testProfile("acme", "acme-ci")
		if c.mut != nil {
			c.mut(&q)
		}
		testDriver.openErr = c.open
		if _, err := prepare(ctx, c.dk, q, discard()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		testDriver.openErr = nil
	}
}

func TestCheckVolumeDirs(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	_ = os.WriteFile(file, nil, 0o600)
	p := testProfile("x", "x")
	p.Config.Volumes = config.VolumesConfig{"shared": {HostPath: dir}, "repo": {HostPath: dir}, "tools": {HostPath: dir, Unsafe: true}}
	if err := checkVolumeDirs(p); err != nil {
		t.Fatal(err)
	}
	p.Config.Volumes = config.VolumesConfig{"workflow": {HostPath: file}}
	if err := checkVolumeDirs(p); err == nil || !strings.Contains(err.Error(), "volumes.workflow.hostPath") || !strings.Contains(err.Error(), "existing directory") {
		t.Fatalf("file as predefined volume: %v", err)
	}
	p.Config.Volumes = config.VolumesConfig{"tools": {HostPath: filepath.Join(dir, "missing")}}
	if err := checkVolumeDirs(p); err == nil || !strings.Contains(err.Error(), "volumes.tools.hostPath") {
		t.Fatalf("missing extra volume: %v", err)
	}
}

func TestPreflight(t *testing.T) {
	ctx := context.Background()
	log, buf := bufLogger()
	res := &config.Resolved{Profiles: []config.Profile{testProfile("a", "a-ci"), testProfile("b", "b-ci")}}
	d := &daemon{res: res, log: log}
	useBackend(t, newFakeDocker())
	ready, err := d.preflight(ctx)
	if err != nil || len(ready) != 2 || ready[0].p.ID != "a" || ready[1].pool == nil || ready[1].log == nil {
		t.Fatalf("preflight: %v %+v", err, ready)
	}
	// one bad profile fails all (no listener starts)
	res.Profiles[1].Config.Driver = "nope"
	if ready, err := d.preflight(ctx); err == nil || ready != nil || !strings.Contains(err.Error(), "profile b") {
		t.Fatalf("one failing profile: %v %v", ready, err)
	}
	res.Profiles = res.Profiles[:1]
	// registry cache down: only a warning
	res.RegistryCache = config.RegistryCacheConfig{Enabled: true, Listen: "127.0.0.1:1", Control: filepath.Join(t.TempDir(), "none.sock")}
	if ready, err := d.preflight(ctx); err != nil || len(ready) != 1 || !strings.Contains(buf.String(), "registry cache check failed") {
		t.Fatalf("cache down: %v %d\n%s", err, len(ready), buf.String())
	}
	res.RegistryCache, _ = cacheServer(t)
	if _, err := d.preflight(ctx); err != nil || !strings.Contains(buf.String(), "registry cache ok") {
		t.Fatalf("cache up: %v\n%s", err, buf.String())
	}
}

func TestSetupShared(t *testing.T) {
	fixturePaths(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := &config.Resolved{GlobalMax: 3, Profiles: []config.Profile{testProfile("a", "a-ci")}}
	d := &daemon{res: res, log: discard()}
	if err := d.setupShared(ctx, testutil.NewFake()); err != nil {
		t.Fatal(err)
	}
	if d.gw != nil || d.ledger != nil || d.shared.res != nil || d.budget == nil {
		t.Fatalf("defaults: gw=%v ledger=%v res=%v budget=%v", d.gw, d.ledger, d.shared.res, d.budget)
	}
	for i := 0; i < 4; i++ {
		d.budget.TryAcquire(string(rune('a' + i)))
	}
	if d.budget.Used() != 3 {
		t.Fatalf("budget = root maxRunners: %d", d.budget.Used())
	}
	// with metrics, a min and the registry cache
	gc, _ := cacheServer(t)
	res.RegistryCache = gc
	res.Host.Capacity = config.HostResources{CPUs: 8, MemoryMB: 8192, DiskMB: 1000}
	res.Profiles[0].Config.Run.Resources.Min.CPUs = 1
	rec := metrics.New("test")
	d = &daemon{res: res, log: discard(), rec: rec}
	if err := d.setupShared(ctx, testutil.NewFake()); err != nil {
		t.Fatal(err)
	}
	if d.gw == nil || d.ledger == nil || d.ledger.Allocatable().CPUs != 8 {
		t.Fatalf("gw=%v ledger=%v", d.gw, d.ledger)
	}
	if (d.shared.res != nil) != cgroupV2Host() {
		t.Fatalf("resource metrics on=%v, want %v", d.shared.res != nil, cgroupV2Host())
	}
	waitFor(t, func() bool {
		return strings.Contains(scrape(t, rec), `runbox_host_allocatable{resource="cpus"} 8`)
	})
	m := scrape(t, rec)
	if !strings.Contains(m, "runbox_global_max_runners 3") {
		t.Fatalf("global max not exported:\n%s", grepLines(m, "global"))
	}
	w := httptest.NewRecorder()
	rec.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != 200 {
		t.Fatalf("readyz after setupShared: %d", w.Code)
	}
	// a min that can never fit fails setup
	res.Profiles[0].Config.Run.Resources.Min.CPUs = 100
	if err := (&daemon{res: res, log: discard()}).setupShared(ctx, testutil.NewFake()); err == nil {
		t.Fatal("impossible min must fail")
	}
}

// rfc GHA-017: per-profile series carry the profile's metrics name ("root"
// for the root config) and its driver.
func TestMetricsID(t *testing.T) {
	root := testProfile(config.DefaultProfile, "bbb-ci")
	if id := metricsID(root); id != (metrics.ProfileID{Profile: "root", ScaleSet: "bbb-ci", Driver: "testfake"}) {
		t.Fatalf("root: %+v", id)
	}
	if id := metricsID(testProfile("gloss", "gloss-ci")); id.Profile != "gloss" || id.Driver != "testfake" {
		t.Fatalf("aux: %+v", id)
	}
	// wired: a started runner shows up under the root's metrics name and driver
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	rec := metrics.New("test")
	d := &daemon{log: discard(), rec: rec}
	startOne(t, d, testutil.NewFake(), root, rec.Profile(metricsID(root)), 1)
	if m := scrape(t, rec); !strings.Contains(m, `runbox_runners_started_total{driver="testfake",profile="root",scale_set="bbb-ci"} 1`) {
		t.Fatalf("root profile series:\n%s", grepLines(m, "runners_started"))
	}
}

func cgroupV2Host() bool {
	_, err := os.Stat(cgroupV2Probe)
	return err == nil && goos() == "linux"
}

func TestLedgerMetrics(t *testing.T) {
	rec := metrics.New("test")
	l := scaler.NewLedger(scaler.Capacity{CPUs: 4, MemoryMB: 1024}, nil)
	l.Force("a/b/c", scaler.Capacity{CPUs: 1})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ledgerMetrics(ctx, l, rec) // exports once, then returns on ctx
	m := scrape(t, rec)
	for _, want := range []string{`runbox_host_allocatable{resource="cpus"} 4`, `runbox_host_booked{resource="cpus"} 1`,
		`runbox_host_allocatable{resource="memory"} 1.073741824e+09`} {
		if !strings.Contains(m, want) {
			t.Errorf("missing %s:\n%s", want, grepLines(m, "host_"))
		}
	}
}

// runProfile with -delete-scaleset only deletes the pool.
func TestRunProfileDelete(t *testing.T) {
	pool := &stubPool{}
	d := &daemon{log: discard(), deleteSet: true}
	if err := d.runProfile(context.Background(), testutil.NewFake(), readyProfile{p: testProfile("a", "a"), pool: pool, log: discard()}, nil, nil); err != nil || !pool.deleted {
		t.Fatalf("delete: %v %v", err, pool.deleted)
	}
}

// noDocker points the Docker client at a socket that doesn't exist, so
// anything that would talk to Docker fails fast and locally.
func noDocker(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "no-docker.sock"))
}

// runAll / runDaemon up to the point where Docker would be needed.
func TestRunAllAndDaemonWithoutDocker(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root the daemon would set up network/firewall")
	}
	noDocker(t)
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	t.Setenv("RUNBOX_DROPPED", "")
	fixturePaths(t)
	ctx := context.Background()
	// no profiles: nothing to preflight; -check exits ok, a real run ends ok
	if err := (&daemon{res: &config.Resolved{}, log: discard(), checkOnly: true}).runAll(ctx); err != nil {
		t.Fatal(err)
	}
	d := &daemon{res: &config.Resolved{GlobalMax: 2}, log: discard()}
	if err := d.runAll(ctx); err != nil || d.budget == nil {
		t.Fatalf("runAll without profiles: %v budget=%v", err, d.budget)
	}
	// a profile whose preflight fails: Docker unreachable
	res := &config.Resolved{LogLevel: "error", Profiles: []config.Profile{testProfile("a", "a-ci")}}
	err := (&daemon{res: res, log: discard()}).runAll(ctx)
	// (fails at the runner network lookup now, before preflight: rfc GHA-020)
	if err == nil || !strings.Contains(err.Error(), "runner network gha-ci") {
		t.Fatalf("unreachable docker must fail before any listener starts: %v", err)
	}
	f := func(check, del bool) *cliFlags {
		path, kill := "", false
		return &cliFlags{cfgPath: &path, check: &check, killBusy: &kill, delete: &del}
	}
	if code := runDaemon(&config.Resolved{LogLevel: "error"}, f(true, false), nil); code != 0 {
		t.Fatalf("-check without profiles: exit %d", code)
	}
	if code := runDaemon(res, f(true, false), nil); code != 1 {
		t.Fatalf("-check with failing preflight: exit %d", code)
	}
	if code := runDaemon(res, f(false, true), nil); code != 1 {
		t.Fatalf("-delete-scaleset with failing preflight: exit %d", code)
	}
	ok := &config.Resolved{MetricsListen: "127.0.0.1:0", LogLevel: "error"}
	if code := runDaemon(ok, f(false, false), nil); code != 0 {
		t.Fatalf("metrics + no profiles: exit %d", code)
	}
	bad := &config.Resolved{MetricsListen: "256.0.0.1:bad", LogLevel: "error"}
	if code := runDaemon(bad, f(false, false), nil); code != 1 {
		t.Fatalf("bad metrics listen: exit %d", code)
	}
}

func TestSetupNotRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root setup changes the host")
	}
	noDocker(t)
	t.Setenv("RUNBOX_DROPPED", "")
	res := &config.Resolved{User: "nobody", Profiles: []config.Profile{testProfile("a", "a")}}
	res.Limits.CPUs = 4
	for _, check := range []bool{true, false} {
		d := &daemon{res: res, log: discard(), checkOnly: check}
		if code, done := d.setup(context.Background(), "", nil); code != 0 || done || d.slices != nil {
			t.Fatalf("check=%v: not root must skip setup and not drop: %d %v %v", check, code, done, d.slices)
		}
	}
	// the dropped child: slices were set up by the parent
	t.Setenv("RUNBOX_DROPPED", "1")
	d := &daemon{res: res, log: discard()}
	if code, done := d.setup(context.Background(), "", nil); code != 0 || done || d.slices["a"] != "runbox-runners-a.slice" {
		t.Fatalf("child: %d %v %v", code, done, d.slices)
	}
}

func TestServeMetrics(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := &config.Resolved{MetricsListen: "127.0.0.1:0", Metrics: config.MetricsConfig{Exemplars: true}}
	d := &daemon{res: res, log: discard()}
	if err := d.serveMetrics(ctx); err != nil || d.rec == nil {
		t.Fatal(err)
	}
	if strings.Join(d.rec.Segments(), ",") != "core,go" {
		t.Fatalf("segments %v", d.rec.Segments())
	}
	res.RegistryCache = config.RegistryCacheConfig{Enabled: true, Control: filepath.Join(t.TempDir(), "c.sock")}
	if err := d.serveMetrics(ctx); err != nil || !strings.Contains(strings.Join(d.rec.Segments(), ","), "registry_cache") {
		t.Fatalf("registry cache segment: %v %v", err, d.rec.Segments())
	}
	res.MetricsListen = "127.0.0.1:bad"
	if err := d.serveMetrics(ctx); err == nil {
		t.Fatal("bad listen address must fail")
	}
}

func TestLogStartNamesVersion(t *testing.T) {
	var b strings.Builder
	logStart(slog.New(slog.NewTextHandler(&b, nil)))
	got := b.String()
	for _, w := range []string{`msg="runbox starting"`, "version=" + version, "defaultRunnerImage=" + config.DefaultRunnerImage, "role=daemon"} {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in %s", w, got)
		}
	}
}
