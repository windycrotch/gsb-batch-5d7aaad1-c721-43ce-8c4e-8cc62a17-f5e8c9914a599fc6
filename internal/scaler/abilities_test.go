package scaler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

// A backend without the optional abilities (rfc GHA-022): the scaler
// reports them as errors instead of type-switching on concrete backends.
func TestBackendWithoutOptionalAbilities(t *testing.T) {
	f := testutil.NewFake()
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 1, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour}, &fakePool{}, testutil.Minimal{F: f})
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	if _, err := s.volumeAttacher(context.Background(), testutil.FakeHandle("x")); err == nil || !strings.Contains(err.Error(), "runtime minimal can't attach per-job volumes") {
		t.Fatalf("attacher: %v", err)
	}
	if _, err := s.readFile(context.Background(), testutil.FakeHandle("x"), "/run/gha-phases"); err == nil || !strings.Contains(err.Error(), "runtime minimal can't read runner files") {
		t.Fatalf("readFile: %v", err)
	}
	// with the full fake both abilities resolve
	s2 := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 1, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour}, &fakePool{}, f)
	t.Cleanup(func() { s2.Shutdown(context.Background(), true) })
	id, _ := f.Start(context.Background(), runtime.RunnerSpec{Name: "gha-ci-r1", Image: "img"})
	if _, err := s2.volumeAttacher(context.Background(), id); err != nil {
		t.Fatalf("fake attacher: %v", err)
	}
}

// Job store entries carry the backend; an adopted runner only gets a job
// recorded on its own backend. Entries without one predate GHA-022 (sysbox-runc).
func TestJobStoreBackend(t *testing.T) {
	for _, c := range []struct {
		stored, runner string
		want           bool
	}{
		{"", "sysbox-runc", true}, {"", "runc", false}, {"runc", "runc", true},
		{"sysbox-runc", "host", false}, {"host", "", true},
	} {
		if got := sameBackend(c.stored, c.runner); got != c.want {
			t.Errorf("sameBackend(%q, %q) = %v", c.stored, c.runner, got)
		}
	}
	dir := t.TempDir()
	js := OpenJobStore(dir, "default/ci")
	js.put("r1", JobInfo{Repo: "o/r", Backend: "runc"})
	if j, ok := OpenJobStore(dir, "default/ci").get("r1"); !ok || j.Backend != "runc" {
		t.Fatalf("backend not persisted: %+v", j)
	}
}
