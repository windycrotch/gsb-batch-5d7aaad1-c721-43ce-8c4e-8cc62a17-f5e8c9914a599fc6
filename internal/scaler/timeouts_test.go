package scaler

import (
	"context"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

// rfc GHA-026: runner.timeouts.start - a runner whose image never reports
// runner_start is replaced; one that booted is kept.
func TestStartTimeout(t *testing.T) {
	rt := testutil.NewFake()
	clk := &clock{t: time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)}
	rec := metrics.New("t")
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: 10 * time.Hour, StartTimeout: 5 * time.Minute, Now: clk.Now,
		Metrics: rec.Profile(metrics.ProfileID{Profile: "root", ScaleSet: "ci", Driver: "github"})}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(2)))
	ids := rt.IDs()
	if len(ids) != 2 {
		t.Fatalf("want 2 runners, got %v", ids)
	}
	booted, stuck := ids[0], ids[1]
	rt.SetFile(booted, "/run/gha-phases", "entrypoint 1.0\nrunner_start 2.0\n")
	clk.Add(6 * time.Minute)
	_ = s.Tick(ctx)
	left := rt.IDs()
	found := map[string]bool{}
	for _, id := range left {
		found[id] = true
	}
	if !found[booted] || found[stuck] || len(left) != 2 {
		t.Fatalf("booted kept, stuck replaced: have %v (booted %s stuck %s)", left, booted, stuck)
	}
	if !contains(scrapeAll(t, rec), `runbox_runners_removed_total{driver="github",profile="root",reason="start_timeout",scale_set="ci"} 1`) {
		t.Fatal("start_timeout reason not counted")
	}
}

// runner.timeouts.job - a busy runner past the job limit is removed.
func TestJobTimeout(t *testing.T) {
	rt := testutil.NewFake()
	clk := &clock{t: time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 1, NamePrefix: "gha-ci-",
		MaxLifetime: 6 * time.Hour, IdleTimeout: 10 * time.Hour, JobTimeout: time.Hour, Now: clk.Now}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(1)))
	m := stats(1)
	m.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: rt.Started[0].Name}}
	_ = s.HandleEvent(ctx, ev(m))
	clk.Add(30 * time.Minute)
	_ = s.Tick(ctx)
	if rt.Count() != 1 {
		t.Fatal("removed before the job timeout")
	}
	clk.Add(31 * time.Minute)
	_ = s.Tick(ctx)
	if len(rt.Removed) != 1 {
		t.Fatalf("busy runner past job timeout not removed: removed %v", rt.Removed)
	}
}

func TestReasonLabels(t *testing.T) {
	for why, want := range map[string]string{"start timeout": "start_timeout", "job timeout": "job_timeout",
		"lifetime timeout": "timeout", "idle timeout": "timeout", "timeout": "timeout", "x": "other"} {
		if got := reasonLabel(why); got != want {
			t.Errorf("%q -> %q, want %q", why, got, want)
		}
	}
}

func scrapeAll(t *testing.T, rec *metrics.Recorder) string {
	t.Helper()
	w := httptest.NewRecorder()
	rec.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return w.Body.String()
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func TestStickyRemoveTimeout(t *testing.T) {
	s := &Scaler{o: Options{}}
	s.Update(Live{Timeouts: Timeouts{RemoveTimeout: 30 * time.Second}})
	if s.removeTimeout() != 30*time.Second {
		t.Fatal("ephemeral")
	}
	s.Update(Live{Timeouts: Timeouts{RemoveTimeout: 30 * time.Second}, Template: runtime.RunnerSpec{Sticky: "p/ci"}})
	if s.removeTimeout() != stickyRemoveTimeout {
		t.Fatal("sticky")
	}
}
