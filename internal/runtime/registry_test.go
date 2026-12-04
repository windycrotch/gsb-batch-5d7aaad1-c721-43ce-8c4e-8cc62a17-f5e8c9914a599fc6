package runtime

import (
	"context"
	"strings"
	"testing"
)

// regBackend is the smallest Backend for registry tests.
type regBackend struct{ name string }

func (b regBackend) Name() string { return b.name }
func (b regBackend) Capabilities() Capabilities {
	return Capabilities{Isolation: IsolationVM, Stats: true}
}
func (b regBackend) Preflight(context.Context, PreflightSpec) error    { return nil }
func (b regBackend) Start(context.Context, RunnerSpec) (Handle, error) { return Handle{}, nil }
func (b regBackend) Wait(context.Context, Handle) error                { return nil }
func (b regBackend) Remove(context.Context, Handle, string) error      { return nil }
func (b regBackend) List(context.Context, string) ([]Container, error) {
	return nil, nil
}
func (b regBackend) CountManaged(context.Context) (int, error) { return 0, nil }
func (b regBackend) InventoryScope() string                    { return b.name }

// isolated swaps in an empty registry for one test.
func isolated(t *testing.T) {
	t.Helper()
	regMu.Lock()
	old := backends
	backends = map[string]Backend{}
	regMu.Unlock()
	t.Cleanup(func() { regMu.Lock(); backends = old; regMu.Unlock() })
}

func TestRegistry(t *testing.T) {
	isolated(t)
	if _, err := Get("zz"); err == nil || !strings.Contains(err.Error(), `runtime "zz" is not available (have: )`) {
		t.Fatalf("empty registry: %v", err)
	}
	Register(regBackend{"zz-b"})
	Register(regBackend{"zz-a"})
	if got := Names(); len(got) != 2 || got[0] != "zz-a" || got[1] != "zz-b" {
		t.Fatalf("names not sorted: %v", got)
	}
	if b, err := Get("zz-a"); err != nil || b.Name() != "zz-a" {
		t.Fatalf("get: %v %v", b, err)
	}
	if _, err := Get("nope"); err == nil || !strings.Contains(err.Error(), "have: zz-a, zz-b") {
		t.Fatalf("unknown: %v", err)
	}
	if c, ok := CapabilitiesOf("zz-a"); !ok || c.Isolation != IsolationVM || !c.Stats {
		t.Fatalf("caps: %+v %v", c, ok)
	}
	if _, ok := CapabilitiesOf("nope"); ok {
		t.Fatal("caps of unknown backend")
	}
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "duplicate backend zz-a") {
			t.Fatalf("duplicate: %v", r)
		}
	}()
	Register(regBackend{"zz-a"})
}
