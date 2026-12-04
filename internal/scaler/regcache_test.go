package scaler

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

type fakeCache struct {
	mu   sync.Mutex
	reg  map[string]bool
	ops  []string
	fail bool
}

func newFakeCache() *fakeCache { return &fakeCache{reg: map[string]bool{}} }

func (f *fakeCache) Register(_ context.Context, t string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "reg")
	if f.fail {
		return errors.New("registry cache down")
	}
	f.reg[t] = true
	return nil
}

func (f *fakeCache) Unregister(_ context.Context, t string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "unreg")
	delete(f.reg, t)
	return nil
}

func (f *fakeCache) Sync(_ context.Context, ts []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reg = map[string]bool{}
	for _, t := range ts {
		f.reg[t] = true
	}
	return nil
}

func (f *fakeCache) registered() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.reg) }

func gwScaler(t *testing.T, rt runtime.Backend, gw RegistryCache) *Scaler {
	t.Helper()
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 3, NamePrefix: "gha-default-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, RemoveRetry: time.Minute,
		RegistryCache: gw, CacheURL: "http://10.213.0.1:5500", CacheRegistries: []string{"docker.io", "ghcr.io"}}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	return s
}

func TestRunnerGetsCacheTokenRegisteredAndUnregistered(t *testing.T) {
	rt := testutil.NewFake()
	gw := newFakeCache()
	s := gwScaler(t, rt, gw)
	_ = s.HandleEvent(context.Background(), ev(stats(2)))
	if rt.Count() != 2 || gw.registered() != 2 {
		t.Fatalf("containers=%d registered=%d", rt.Count(), gw.registered())
	}
	toks := map[string]bool{}
	for _, sp := range rt.Started {
		g := sp.RegistryCache
		if g.URL != "http://10.213.0.1:5500" || len(g.Token) < 40 || len(g.Registries) != 2 || !gw.reg[g.Token] {
			t.Fatalf("bad registry cache spec: %+v", g)
		}
		toks[g.Token] = true
	}
	if len(toks) != 2 {
		t.Fatal("runners must get distinct tokens")
	}
	// first runner finishes its job; demand drops to 1 (no replacement)
	m := stats(1)
	m.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: rt.Started[0].Name, Result: "succeeded"}}
	_ = s.HandleEvent(context.Background(), ev(m))
	if gw.registered() != 1 || rt.Count() != 1 {
		t.Fatalf("after completion: registered=%d containers=%d", gw.registered(), rt.Count())
	}
	if gw.reg[rt.Started[0].RegistryCache.Token] {
		t.Fatal("retired runner's token still registered")
	}
	if got := len(s.CacheTokens()); got != 1 {
		t.Fatalf("CacheTokens: %d", got)
	}
}

func TestCacheDownStillStartsRunners(t *testing.T) {
	rt := testutil.NewFake()
	gw := newFakeCache()
	gw.fail = true
	s := gwScaler(t, rt, gw)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	if rt.Count() != 1 {
		t.Fatal("runner must start even if the registry cache is unreachable")
	}
	if rt.Started[0].RegistryCache.Token == "" {
		t.Fatal("runner should still get registry cache config (it registers on the next sync)")
	}
}

func TestNoCacheNoToken(t *testing.T) {
	rt := testutil.NewFake()
	s := gwScaler(t, rt, nil)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	if rt.Started[0].RegistryCache.Token != "" || rt.Started[0].RegistryCache.URL != "" {
		t.Fatalf("no registry cache configured but spec has %+v", rt.Started[0].RegistryCache)
	}
}

func TestAdoptReRegistersCacheToken(t *testing.T) {
	rt := testutil.NewFake()
	rt.Add("default/ci", runtime.Container{Handle: testutil.FakeHandle("old"), Name: "gha-default-old", Running: true, Created: time.Now(), CacheToken: "tokTOKtokTOKtokTOKtok"})
	rt.Add("default/ci", runtime.Container{Handle: testutil.FakeHandle("dead"), Name: "gha-default-dead", Running: false, CacheToken: "deadDEADdeadDEADdead"})
	gw := newFakeCache()
	s := gwScaler(t, rt, gw)
	if err := s.Adopt(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !gw.reg["tokTOKtokTOKtokTOKtok"] || gw.reg["deadDEADdeadDEADdead"] {
		t.Fatalf("adopt: running runner must be re-registered, exited one not: %v", gw.reg)
	}
}

func TestStartFailureUnregistersToken(t *testing.T) {
	rt := testutil.NewFake()
	rt.StartErr = errors.New("boom")
	gw := newFakeCache()
	s := gwScaler(t, rt, gw)
	_ = s.HandleEvent(context.Background(), ev(stats(1)))
	if gw.registered() != 0 {
		t.Fatalf("token of a runner that never started still registered: %d", gw.registered())
	}
}

func TestJobInfoSurvivesDaemonRestart(t *testing.T) {
	rt := testutil.NewFake()
	dir := t.TempDir()
	mk := func() *Scaler {
		return New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-default-",
			MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, Jobs: OpenJobStore(dir, "default/ci")}, &fakePool{}, rt)
	}
	a := mk()
	_ = a.HandleEvent(context.Background(), ev(stats(1)))
	m := stats(1)
	m.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: rt.Started[0].Name, JobDisplayName: "test",
		OwnerName: "bigbadbyte", RepositoryName: "lib-devops", JobWorkflowRef: "bigbadbyte/lib-devops/.github/workflows/ci.yml@refs/heads/main"}}
	_ = a.HandleEvent(context.Background(), ev(m))
	a.Shutdown(context.Background(), false) // busy runner survives
	b := mk()
	if err := b.Adopt(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Shutdown(context.Background(), true) })
	rs := b.Runners()
	if len(rs) != 1 || rs[0].Job.Repo != "bigbadbyte/lib-devops" || rs[0].Job.Workflow != "ci.yml" || rs[0].Job.Job != "test" {
		t.Fatalf("job info lost across restart: %+v", rs)
	}
}
