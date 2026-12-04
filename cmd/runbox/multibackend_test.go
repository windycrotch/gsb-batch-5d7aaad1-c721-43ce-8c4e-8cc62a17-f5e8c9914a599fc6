package main

import (
	"context"
	"testing"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

func TestSharedBackendAcrossRuntimes(t *testing.T) {
	a, b := testutil.NewFake(), testutil.NewFake()
	old := backendOf
	backendOf = func(n string) (runtime.Backend, error) {
		if n == "b" {
			return testutil.Minimal{F: b}, nil // no PidSource
		}
		return a, nil
	}
	t.Cleanup(func() { backendOf = old })
	pa, pb := testProfile("pa", "a"), testProfile("pb", "b")
	pa.Run.Runtime, pb.Run.Runtime = "a", "b"
	one, err := sharedBackend(&config.Resolved{Profiles: []config.Profile{pa, pa}})
	if err != nil || one != runtime.Backend(a) {
		t.Fatalf("one runtime: %v %v", one, err)
	}
	sh, err := sharedBackend(&config.Resolved{Profiles: []config.Profile{pb, pa}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	h, _ := a.Start(ctx, testSpec())
	if p, err := sh.(runtime.PidSource).Pid(ctx, runtime.Handle{ID: h.ID}); err != nil || p != 4242 {
		t.Fatalf("pid via the backend that has it: %d %v", p, err)
	}
	if _, err := sh.(runtime.PidSource).Pid(ctx, runtime.Handle{ID: "nope"}); err == nil {
		t.Fatal("unknown runner must fail")
	}
	if _, err := sh.(runtime.Addresser).Addr(ctx, runtime.Handle{ID: h.ID}, "n"); err == nil {
		t.Fatal("no backend has addresses: must fail")
	}
	backendOf = func(string) (runtime.Backend, error) { return nil, context.Canceled }
	if _, err := sharedBackend(&config.Resolved{Profiles: []config.Profile{pa}}); err == nil {
		t.Fatal("backend error not returned")
	}
}

func TestConfinementLabels(t *testing.T) {
	for iso, want := range map[runtime.Isolation]string{
		runtime.IsolationContainerUserns: "userns", runtime.IsolationContainer: "container",
		runtime.IsolationProcess: "sandbox", runtime.IsolationVM: "vm", "": "none",
	} {
		c := confinement(runtime.Capabilities{Isolation: iso})
		if c != want {
			t.Errorf("%q -> %q, want %q", iso, c, want)
		}
		if escapable(c) != (want != "userns" && want != "vm") {
			t.Errorf("escapable(%q) wrong", c)
		}
	}
}

// sysbox-runc and runc share one Docker engine: its runners count once.
func TestCountManagedPerInventoryScope(t *testing.T) {
	f := testutil.NewFake()
	_, _ = f.Start(context.Background(), testSpec())
	_, _ = f.Start(context.Background(), testSpec())
	other := testutil.NewFake()
	_, _ = other.Start(context.Background(), testSpec())
	ready := []readyProfile{{rt: f}, {rt: testutil.Minimal{F: f}}, {rt: other}}
	if n := countManaged(context.Background(), ready); n != 3 {
		t.Fatalf("countManaged = %d, want 3 (2 in the shared scope + 1)", n)
	}
	if sb, _ := runtime.Get("sysbox-runc"); sb != nil {
		rc, _ := runtime.Get("runc")
		if sb.InventoryScope() != rc.InventoryScope() {
			t.Fatal("Docker backends must share the inventory scope")
		}
	}
}
