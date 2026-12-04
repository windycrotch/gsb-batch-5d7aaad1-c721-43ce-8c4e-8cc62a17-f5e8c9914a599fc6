package scaler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/driver/github"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

// fakePool records registrations, revocations and accepted jobs. It speaks the
// same neutral API every driver implements.
type fakePool struct {
	mu       sync.Mutex
	nextID   int
	removed  []int64
	acquired []int64
	jitErr   error
}

func (f *fakePool) Register(_ context.Context, name string) (ci.Registration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.jitErr != nil {
		return ci.Registration{}, f.jitErr
	}
	f.nextID++
	return ci.Registration{ID: strconv.Itoa(f.nextID), Env: map[string]string{github.EnvJITConfig: "jit-" + name}}, nil
}

func (f *fakePool) Revoke(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, _ := strconv.ParseInt(id, 10, 64)
	f.removed = append(f.removed, n)
	return nil
}

func (f *fakePool) Accept(_ context.Context, refs []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range refs {
		n, _ := strconv.ParseInt(r, 10, 64)
		f.acquired = append(f.acquired, n)
	}
	return nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func newTest(t *testing.T, min, max int) (*Scaler, *testutil.Fake, *fakePool, *fakePool, *clock) {
	t.Helper()
	rt := testutil.NewFake()
	api := &fakePool{}
	ses := api
	clk := &clock{t: time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)}
	s := New(Options{
		ScaleSetName: "bbb-ci", MinRunners: min, MaxRunners: max,
		NamePrefix: "gha-bbb-ci-", MaxLifetime: 6 * time.Hour, IdleTimeout: 30 * time.Minute,
		Template: runtime.RunnerSpec{Image: "img", Network: "gha-ci", Mounts: []runtime.VolumeMount{{Source: "/srv/gha-shared", Target: "/mnt/shared", Env: "RUNNER_SHARED_DIR"}}},
		Now:      clk.Now,
	}, api, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	return s, rt, api, ses, clk
}

// ev converts a scale set message the same way the github driver does, so these
// tests exercise the real conversion plus the driver-neutral scaler.
func ev(msg *scaleset.RunnerScaleSetMessage) ci.Event { return github.ToEvent(msg) }

func stats(assigned int) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}}
}

// waitFor polls cond until it holds. The deadline is generous on purpose:
// it is only reached when the condition never comes, and a loaded CI runner
// with -race needed over 2 s for a container exit to be noticed (1 s was
// flaky: TestAdmissionShutdownWithdrawsClaim failed the 0.21.2 release).
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func TestScaleUpToAssignedCappedAtMax(t *testing.T) {
	s, rt, _, _, _ := newTest(t, 0, 4)
	ctx := context.Background()
	if err := s.HandleEvent(ctx, ev(stats(2))); err != nil {
		t.Fatal(err)
	}
	if rt.Count() != 2 {
		t.Fatalf("want 2 runners, got %d", rt.Count())
	}
	if err := s.HandleEvent(ctx, ev(stats(10))); err != nil {
		t.Fatal(err)
	}
	if rt.Count() != 4 {
		t.Fatalf("want cap 4, got %d", rt.Count())
	}
	// Spec checks: sysbox runtime, network, cache mount, JIT passed through.
	for _, sp := range rt.Started {
		if sp.Network != "gha-ci" || len(sp.Mounts) != 1 || sp.Mounts[0].Source != "/srv/gha-shared" || sp.Env[github.EnvJITConfig] != "jit-"+sp.Name || sp.ScaleSet != "bbb-ci" {
			t.Fatalf("bad spec: %+v", sp)
		}
	}
}

func TestMinRunnersWarm(t *testing.T) {
	s, rt, _, _, _ := newTest(t, 1, 4)
	if err := s.HandleEvent(context.Background(), ev(stats(0))); err != nil {
		t.Fatal(err)
	}
	if rt.Count() != 1 {
		t.Fatalf("want 1 warm runner, got %d", rt.Count())
	}
	if err := s.HandleEvent(context.Background(), ev(stats(2))); err != nil {
		t.Fatal(err)
	}
	if rt.Count() != 3 {
		t.Fatalf("want min+assigned=3, got %d", rt.Count())
	}
}

func TestAcquireJobs(t *testing.T) {
	s, _, _, ses, _ := newTest(t, 0, 4)
	msg := stats(2)
	msg.JobAvailableMessages = []*scaleset.JobAvailable{
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 11}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 12}},
	}
	if err := s.HandleEvent(context.Background(), ev(msg)); err != nil {
		t.Fatal(err)
	}
	if len(ses.acquired) != 2 || ses.acquired[0] != 11 || ses.acquired[1] != 12 {
		t.Fatalf("acquired %v", ses.acquired)
	}
}

func TestJobCompletedRemovesContainerAndReplenishes(t *testing.T) {
	s, rt, api, _, _ := newTest(t, 0, 4)
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(1)))
	name := rt.Started[0].Name
	msg := stats(1) // a second job is now queued
	msg.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: name}}
	_ = s.HandleEvent(ctx, ev(msg))
	msg = stats(1)
	msg.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: name, Result: "succeeded"}}
	if err := s.HandleEvent(ctx, ev(msg)); err != nil {
		t.Fatal(err)
	}
	if rt.Count() != 1 || len(rt.Started) != 2 {
		t.Fatalf("want old removed + 1 new, count=%d started=%d", rt.Count(), len(rt.Started))
	}
	if len(api.removed) != 0 {
		t.Fatalf("busy runner should not be deregistered via API: %v", api.removed)
	}
}

func TestContainerExitIsCleanedUp(t *testing.T) {
	s, rt, _, _, _ := newTest(t, 0, 4)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	id := rt.IDs()[0]
	rt.Exit(id)
	waitFor(t, func() bool { return s.Count() == 0 && rt.Count() == 0 })
}

func TestBrokenWaitStreamIsRetried(t *testing.T) {
	rt := testutil.NewFake()
	rt.WaitErrs = 2 // e.g. dockerd restarted twice under live-restore
	s := New(Options{ScaleSetName: "bbb-ci", MaxRunners: 4, NamePrefix: "p-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, WaitRetry: time.Millisecond}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	time.Sleep(20 * time.Millisecond) // watcher burns through the broken waits
	if s.Count() != 1 {
		t.Fatalf("runner must still be tracked after broken waits, count=%d", s.Count())
	}
	rt.Exit(rt.IDs()[0])
	waitFor(t, func() bool { return s.Count() == 0 && rt.Count() == 0 })
}

func TestIdleTimeoutRecyclesAboveMinAndDeregisters(t *testing.T) {
	s, rt, api, _, clk := newTest(t, 0, 4)
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(2)))
	_ = s.HandleEvent(ctx, ev(stats(0))) // jobs vanished (cancelled) before pickup
	clk.Add(31 * time.Minute)
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if rt.Count() != 0 {
		t.Fatalf("idle runners should be recycled, have %d", rt.Count())
	}
	if len(api.removed) != 2 {
		t.Fatalf("idle runners must be deregistered from GitHub, removed=%v", api.removed)
	}
}

func TestIdleTimeoutKeepsMinWarm(t *testing.T) {
	s, rt, _, _, clk := newTest(t, 1, 4)
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(0)))
	clk.Add(time.Hour)
	_ = s.Tick(ctx)
	if rt.Count() != 1 {
		t.Fatalf("min runner should stay, have %d", rt.Count())
	}
}

func TestMaxLifetimeKillsBusyRunner(t *testing.T) {
	s, rt, _, _, clk := newTest(t, 0, 4)
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(1)))
	name := rt.Started[0].Name
	m := stats(1)
	m.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: name}}
	_ = s.HandleEvent(ctx, ev(m))
	clk.Add(7 * time.Hour)
	_ = s.HandleEvent(ctx, ev(stats(0)))
	if rt.Count() != 0 {
		t.Fatalf("runner past max lifetime should be removed, have %d", rt.Count())
	}
}

func TestStartFailureDeregistersJitRunner(t *testing.T) {
	s, rt, api, _, _ := newTest(t, 0, 4)
	rt.StartErr = errors.New("boom")
	if err := s.HandleEvent(context.Background(), ev(stats(1))); err == nil {
		t.Fatal("expected error so the message is redelivered")
	}
	if len(api.removed) != 1 {
		t.Fatalf("JIT registration should be removed on start failure: %v", api.removed)
	}
}

func TestAdoptLeftovers(t *testing.T) {
	s, rt, _, _, _ := newTest(t, 0, 4)
	rt.Add("default/bbb-ci", runtime.Container{Handle: testutil.FakeHandle("old-run"), Name: "gha-bbb-ci-aaaa", Running: true, Created: time.Now()})
	rt.Add("default/bbb-ci", runtime.Container{Handle: testutil.FakeHandle("old-dead"), Name: "gha-bbb-ci-bbbb", Running: false})
	rt.Add("other", runtime.Container{Handle: testutil.FakeHandle("foreign"), Name: "x", Running: true})
	if err := s.Adopt(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.Count() != 1 {
		t.Fatalf("running leftover should be adopted, count=%d", s.Count())
	}
	ids := map[string]bool{}
	for _, id := range rt.IDs() {
		ids[id] = true
	}
	if ids["old-dead"] || !ids["old-run"] || !ids["foreign"] {
		t.Fatalf("unexpected containers after adopt: %v", ids)
	}
	// adopted runner counts toward capacity
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	if s.Count() != 1 {
		t.Fatalf("adopted busy runner should count, got %d", s.Count())
	}
}

func TestNeverRemovesForeignContainers(t *testing.T) {
	s, rt, _, _, _ := newTest(t, 0, 4)
	rt.Add("medo", runtime.Container{Handle: testutil.FakeHandle("medo-db"), Name: "medo-db", Running: true})
	// Even if a bug made the scaler track a foreign container, removal is refused.
	s.mu.Lock()
	s.runners["evil"] = &runner{name: "evil", h: testutil.FakeHandle("medo-db")}
	s.mu.Unlock()
	s.retire(context.Background(), "evil", "test")
	found := false
	for _, id := range rt.IDs() {
		if id == "medo-db" {
			found = true
		}
	}
	if !found {
		t.Fatal("foreign container was removed")
	}
}

func TestShutdownLeavesBusyRunners(t *testing.T) {
	rt := testutil.NewFake()
	// AssignGrace 1ns: the idle runner counts as "old", so only the busy one
	// survives (young idle runners are kept too, see TestShutdownKeepsYoungIdleRunners).
	s := New(Options{ScaleSetName: "bbb-ci", MaxRunners: 4, NamePrefix: "p-", MaxLifetime: time.Hour, IdleTimeout: time.Hour, AssignGrace: time.Nanosecond}, &fakePool{}, rt)
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(2)))
	m := stats(2)
	m.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: rt.Started[0].Name}}
	_ = s.HandleEvent(ctx, ev(m))
	s.Shutdown(ctx, false)
	if rt.Count() != 1 {
		t.Fatalf("busy runner should survive shutdown, have %d", rt.Count())
	}
}

func newProfileScaler(t *testing.T, rt *testutil.Fake, profile string, max int, b *Budget) *Scaler {
	t.Helper()
	s := New(Options{Profile: profile, ScaleSetName: "ci", MaxRunners: max, NamePrefix: "gha-" + profile + "-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, Budget: b}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	return s
}

func TestProfilesNeverTouchEachOther(t *testing.T) {
	rt := testutil.NewFake()
	a := newProfileScaler(t, rt, "default", 4, nil)
	g := newProfileScaler(t, rt, "gloss", 4, nil)
	ctx := context.Background()
	_ = a.HandleEvent(ctx, ev(stats(1)))
	_ = g.HandleEvent(ctx, ev(stats(1)))
	if rt.Count() != 2 {
		t.Fatalf("want 2 runners, got %d", rt.Count())
	}
	for _, sp := range rt.Started {
		if sp.Owner != sp.Profile+"/ci" || !strings.HasPrefix(sp.Name, "gha-"+sp.Profile+"-") {
			t.Fatalf("bad ownership labels: %+v", sp)
		}
	}
	// gloss shutting down (killBusy) removes only its own runner.
	g.Shutdown(ctx, true)
	if rt.Count() != 1 || a.Count() != 1 {
		t.Fatalf("other profile's runner affected: containers=%d default=%d", rt.Count(), a.Count())
	}
	// A restarted gloss scaler must not adopt default's runner, even with the same scale set name.
	g2 := newProfileScaler(t, rt, "gloss", 4, nil)
	if err := g2.Adopt(ctx); err != nil {
		t.Fatal(err)
	}
	if g2.Count() != 0 {
		t.Fatalf("gloss adopted a foreign runner")
	}
}

func TestRootMaxIsGlobalCapAcrossProfiles(t *testing.T) {
	rt := testutil.NewFake()
	b := NewBudget(3) // root maxRunners
	a := newProfileScaler(t, rt, "default", 3, b)
	g := newProfileScaler(t, rt, "gloss", 2, b)
	ctx := context.Background()
	_ = a.HandleEvent(ctx, ev(stats(3)))
	_ = g.HandleEvent(ctx, ev(stats(2)))
	if rt.Count() != 3 || b.Used() != 3 {
		t.Fatalf("global cap 3 exceeded: containers=%d used=%d", rt.Count(), b.Used())
	}
	if g.Count() != 0 {
		t.Fatalf("gloss should be deferred while default holds all slots, has %d", g.Count())
	}
	// a runner of default finishes -> gloss gets the slot on its next tick
	rt.Exit(rt.IDs()[0])
	waitFor(t, func() bool { return a.Count() == 2 })
	_ = a.HandleEvent(ctx, ev(stats(0)))
	if err := g.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if g.Count() != 1 || b.Used() != 3 {
		t.Fatalf("freed slot should go to gloss: gloss=%d used=%d", g.Count(), b.Used())
	}
}

func TestBudgetReleasedOnStartFailure(t *testing.T) {
	rt := testutil.NewFake()
	rt.StartErr = errors.New("boom")
	b := NewBudget(2)
	s := newProfileScaler(t, rt, "default", 2, b)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	if b.Used() != 0 {
		t.Fatalf("slot leaked on failed start: used=%d", b.Used())
	}
}

func TestAdoptLegacyContainersAsDefault(t *testing.T) {
	// Containers from before profiles existed are listed by the runtime under
	// "default/<scale set>" (ownerOf fallback); verify the scaler adopts them.
	rt := testutil.NewFake()
	rt.Add("default/ci", runtime.Container{Handle: testutil.FakeHandle("legacy"), Name: "gha-bbb-ci-old", Running: true, Created: time.Now()})
	b := NewBudget(4)
	s := newProfileScaler(t, rt, "default", 4, b)
	if err := s.Adopt(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.Count() != 1 || b.Used() != 1 {
		t.Fatalf("legacy runner not adopted/counted: count=%d used=%d", s.Count(), b.Used())
	}
}

// A slow volume attach must not block the event loop (rfc GHA-035): attach
// runs off HandleEvent, so a blocked mount doesn't delay handling.
func TestAttachDoesNotBlockEventLoop(t *testing.T) {
	rt := testutil.NewFake()
	m := &testutil.FakeMounter{Block: make(chan struct{})} // stalls every attach
	base := t.TempDir()
	repo := &runtime.JobVolume{Kind: "repo", Base: base + "/repos", Mount: "/mnt/repo", M: m}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, JobVolumes: []*runtime.JobVolume{repo}}, &fakePool{}, rt)
	t.Cleanup(func() { close(m.Block); s.Shutdown(context.Background(), true) })
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	sp := rt.Started[0]
	msg := stats(1)
	msg.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: sp.Name, JobMessageBase: scaleset.JobMessageBase{OwnerName: "o", RepositoryName: "r"}}}
	done := make(chan struct{})
	go func() { _ = s.HandleEvent(context.Background(), ev(msg)); close(done) }()
	select {
	case <-done: // returns even though the attach is still blocked
	case <-time.After(2 * time.Second):
		t.Fatal("HandleEvent blocked on the volume attach")
	}
}

// waitAttached polls the fake mounter (up to 15 s, see waitFor): per-job
// volume attach runs off the event loop (rfc GHA-035).
func waitAttached(m *testutil.FakeMounter, dst string) string {
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		if src := m.AttachedSrc(dst); src != "" {
			return src
		}
		time.Sleep(5 * time.Millisecond)
	}
	return ""
}

func TestJobVolumesLifecycleInScaler(t *testing.T) {
	rt := testutil.NewFake()
	m := &testutil.FakeMounter{}
	base := t.TempDir()
	repo := &runtime.JobVolume{Kind: "repo", Base: base + "/repos", Mount: "/mnt/repo", M: m}
	wf := &runtime.JobVolume{Kind: "workflow", Base: base + "/workflows", Mount: "/mnt/workflow", M: m}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, JobVolumes: []*runtime.JobVolume{repo, wf}}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	ctx := context.Background()

	_ = s.HandleEvent(ctx, ev(stats(1)))
	sp := rt.Started[0]
	if len(sp.JobSlots) != 2 || sp.JobSlots[0].Kind != "repo" || sp.JobSlots[1].Kind != "workflow" ||
		sp.JobSlots[1].Slot != runtime.SlotDir(base+"/workflows", sp.Name) || sp.JobSlots[1].Mount != "/mnt/workflow" {
		t.Fatalf("slots not passed to runtime: %+v", sp.JobSlots)
	}
	m2 := stats(1)
	m2.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: sp.Name, JobMessageBase: scaleset.JobMessageBase{
		OwnerName: "bigbadbyte", RepositoryName: "lib-devops",
		JobWorkflowRef: "bigbadbyte/lib-devops/.github/workflows/chart-base-release.yaml@refs/heads/main"}}}
	_ = s.HandleEvent(ctx, ev(m2))
	// Attach runs off the event loop now (rfc GHA-035); wait for it.
	if got := waitAttached(m, sp.JobSlots[0].Slot); got != base+"/repos/bigbadbyte/lib-devops" {
		t.Fatalf("repo attach %q", got)
	}
	if got := waitAttached(m, sp.JobSlots[1].Slot); got != base+"/workflows/bigbadbyte/lib-devops/chart-base-release" {
		t.Fatalf("workflow attach %q", got)
	}
	m3 := stats(0)
	m3.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: sp.Name}}
	_ = s.HandleEvent(ctx, ev(m3))
	for _, js := range sp.JobSlots {
		if m.AttachedSrc(js.Slot) != "" {
			t.Fatalf("%s slot still attached", js.Kind)
		}
	}
	for _, v := range []*runtime.JobVolume{repo, wf} {
		if names, _ := v.Slots(); len(names) != 0 {
			t.Fatalf("%s slot dirs left: %v", v.Kind, names)
		}
	}
}

func TestBadWorkflowRefSkipsOnlyWorkflowVolume(t *testing.T) {
	rt := testutil.NewFake()
	m := &testutil.FakeMounter{}
	base := t.TempDir()
	repo := &runtime.JobVolume{Kind: "repo", Base: base + "/repos", Mount: "/mnt/repo", M: m}
	wf := &runtime.JobVolume{Kind: "workflow", Base: base + "/workflows", Mount: "/mnt/workflow", M: m}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 1, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, JobVolumes: []*runtime.JobVolume{repo, wf}}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	sp := rt.Started[0]
	msg := stats(1)
	msg.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: sp.Name, JobMessageBase: scaleset.JobMessageBase{
		OwnerName: "o", RepositoryName: "r", JobWorkflowRef: ""}}}
	_ = s.HandleEvent(context.Background(), ev(msg))
	if waitAttached(m, sp.JobSlots[0].Slot) == "" {
		t.Fatal("repo volume should still attach")
	}
	if m.AttachedSrc(sp.JobSlots[1].Slot) != "" {
		t.Fatal("workflow volume attached despite unparseable ref")
	}
}

func TestStaleSlotsCleanedOnlyForOwnPrefix(t *testing.T) {
	base := t.TempDir()
	m := &testutil.FakeMounter{}
	rv := &runtime.JobVolume{Kind: "repo", Base: base, M: m}
	for _, n := range []string{"gha-ci-dead", "gha-gloss-live"} {
		if _, err := rv.PrepareSlot(n); err != nil {
			t.Fatal(err)
		}
	}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, JobVolumes: []*runtime.JobVolume{rv}}, &fakePool{}, testutil.NewFake())
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	s.CleanupStaleSlots()
	names, _ := rv.Slots()
	if len(names) != 1 || names[0] != "gha-gloss-live" {
		t.Fatalf("want only other profile's slot left, got %v", names)
	}
}

// Runners started before the upgrade to 1.0.0 are named gha-<x>-...: their
// stale slots are released too (rfc RBX-001), still only this profile's.
func TestStaleSlotsCleanedForLegacyPrefix(t *testing.T) {
	base := t.TempDir()
	m := &testutil.FakeMounter{}
	rv := &runtime.JobVolume{Kind: "repo", Base: base, M: m}
	for _, n := range []string{"rbx-ci-dead", "gha-ci-dead", "gha-gloss-live"} {
		if _, err := rv.PrepareSlot(n); err != nil {
			t.Fatal(err)
		}
	}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "rbx-ci-", LegacyNamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, JobVolumes: []*runtime.JobVolume{rv}}, &fakePool{}, testutil.NewFake())
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	s.CleanupStaleSlots()
	names, _ := rv.Slots()
	if len(names) != 1 || names[0] != "gha-gloss-live" {
		t.Fatalf("want only other profile's slot left, got %v", names)
	}
}

func TestScalerRecordsMetrics(t *testing.T) {
	rec := metrics.New("t")
	pm := rec.Profile(metrics.ProfileID{Profile: "root", ScaleSet: "ci", Driver: "github"})
	used := -1
	b := NewBudget(4)
	rt := testutil.NewFake()
	clk := &clock{t: time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 4, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, Now: clk.Now, Budget: b, Metrics: pm,
		BudgetMetrics: func(n int) { used = n }}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(2)))
	if used != 2 {
		t.Fatalf("budget usage not published: %d", used)
	}
	name := rt.Started[0].Name
	clk.Add(40 * time.Second)
	m := stats(2)
	m.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: name}}
	_ = s.HandleEvent(ctx, ev(m))
	clk.Add(2 * time.Minute)
	m = stats(1)
	m.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: name, Result: "failed"}}
	_ = s.HandleEvent(ctx, ev(m))

	srv := httptest.NewServer(rec.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, w := range []string{
		`runbox_runners_started_total{driver="github",profile="root",scale_set="ci"} 2`,
		`runbox_jobs_completed_total{driver="github",profile="root",result="failed",scale_set="ci"} 1`,
		`runbox_runner_startup_seconds_sum{driver="github",profile="root",scale_set="ci"} 40`,
		`runbox_job_duration_seconds_sum{driver="github",profile="root",scale_set="ci"} 120`,
		`runbox_runners_removed_total{driver="github",profile="root",reason="job_completed",scale_set="ci"} 1`,
		`runbox_desired_runners{driver="github",profile="root",scale_set="ci"} 1`,
	} {
		if !strings.Contains(string(body), w) {
			t.Errorf("missing %s", w)
		}
	}
}
