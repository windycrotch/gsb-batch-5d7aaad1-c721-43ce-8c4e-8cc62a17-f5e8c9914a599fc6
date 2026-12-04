package metrics

import (
	"context"
	"fmt"
	"github.com/prometheus/client_golang/prometheus"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

func scrape(t *testing.T, base, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestEndpointsAndSeries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := New("1.2.3")
	addr, err := r.Serve(ctx, "127.0.0.1:0", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + addr

	if code, _ := scrape(t, base, "/healthz"); code != 200 {
		t.Fatalf("healthz %d", code)
	}
	if code, _ := scrape(t, base, "/readyz"); code != 503 {
		t.Fatalf("readyz before ready = %d, want 503", code)
	}
	r.SetReady()
	r.SetGlobalMax(6)
	r.SetGlobalUsed(2)
	p := r.Profile(ProfileID{Profile: "gloss", ScaleSet: "gloss-ci", Driver: "github"})
	p.Limits(1, 3)
	p.ListenerUp(true)
	p.State(2, 1, 1)
	p.RunnerStarted()
	p.JobsAcquired(2)
	p.JobStarted(45*time.Second, 3*time.Second, Run{})
	p.JobCompleted("succeeded", 90*time.Second, Run{})
	p.JobCompleted("", 0, Run{})
	p.RunnerRemoved("job_completed")
	p.VolumeAttach("repo", true)
	p.VolumeAttach("workflow", false)
	p.VolumeAttachTime("repo", "scheduled", 2*time.Second)
	p.VolumeAttachTime("repo", "mount", 10*time.Millisecond)
	p.QueueLength(3, "memory")
	p.CapDeferred()
	p.Restarted()
	p.RunnerStartFailed()

	if code, _ := scrape(t, base, "/readyz"); code != 200 {
		t.Fatalf("readyz after ready = %d", code)
	}
	code, body := scrape(t, base, "/metrics")
	if code != 200 {
		t.Fatalf("metrics %d", code)
	}
	want := []string{
		`runbox_build_info{version="1.2.3"} 1`,
		`runbox_global_max_runners 6`,
		`runbox_global_runners 2`,
		`runbox_min_runners{driver="github",profile="gloss",scale_set="gloss-ci"} 1`,
		`runbox_max_runners{driver="github",profile="gloss",scale_set="gloss-ci"} 3`,
		`runbox_listener_up{driver="github",profile="gloss",scale_set="gloss-ci"} 1`,
		`runbox_desired_runners{driver="github",profile="gloss",scale_set="gloss-ci"} 2`,
		`runbox_runners{driver="github",profile="gloss",scale_set="gloss-ci",state="busy"} 1`,
		`runbox_runners{driver="github",profile="gloss",scale_set="gloss-ci",state="idle"} 1`,
		`runbox_runners_started_total{driver="github",profile="gloss",scale_set="gloss-ci"} 1`,
		`runbox_jobs_acquired_total{driver="github",profile="gloss",scale_set="gloss-ci"} 2`,
		`runbox_jobs_started_total{driver="github",profile="gloss",scale_set="gloss-ci"} 1`,
		`runbox_jobs_completed_total{driver="github",profile="gloss",result="succeeded",scale_set="gloss-ci"} 1`,
		`runbox_jobs_completed_total{driver="github",profile="gloss",result="unknown",scale_set="gloss-ci"} 1`,
		`runbox_runners_removed_total{driver="github",profile="gloss",reason="job_completed",scale_set="gloss-ci"} 1`,
		`runbox_volume_attach_total{driver="github",kind="repo",profile="gloss",result="ok",scale_set="gloss-ci"} 1`,
		`runbox_volume_attach_total{driver="github",kind="workflow",profile="gloss",result="error",scale_set="gloss-ci"} 1`,
		`runbox_volume_attach_seconds_sum{driver="github",kind="repo",phase="scheduled",profile="gloss",scale_set="gloss-ci"} 2`,
		`runbox_volume_attach_seconds_count{driver="github",kind="repo",phase="mount",profile="gloss",scale_set="gloss-ci"} 1`,
		`runbox_queue_length{driver="github",profile="gloss",reason="memory",scale_set="gloss-ci"} 3`,
		`runbox_queue_length{driver="github",profile="gloss",reason="slots",scale_set="gloss-ci"} 0`,
		`runbox_queue_length{driver="github",profile="gloss",reason="space",scale_set="gloss-ci"} 0`,
		`runbox_global_cap_deferrals_total{driver="github",profile="gloss",scale_set="gloss-ci"} 1`,
		`runbox_profile_restarts_total{driver="github",profile="gloss",scale_set="gloss-ci"} 1`,
		`runbox_runner_start_failures_total{driver="github",profile="gloss",scale_set="gloss-ci"} 1`,
		`runbox_runner_startup_seconds_count{driver="github",profile="gloss",scale_set="gloss-ci"} 1`,
		`runbox_job_duration_seconds_sum{driver="github",profile="gloss",scale_set="gloss-ci"} 90`,
		`runbox_job_queue_seconds_sum{driver="github",profile="gloss",scale_set="gloss-ci"} 3`,
		`process_resident_memory_bytes`,
		`go_goroutines`,
	}
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("missing %s", w)
		}
	}
}

func TestNilRecorderIsNoop(t *testing.T) {
	var r *Recorder
	r.SetReady()
	r.SetGlobalMax(1)
	r.SetGlobalUsed(1)
	p := r.Profile(ProfileID{Profile: "x", ScaleSet: "y"}) // nil
	p.Limits(0, 1)
	p.State(1, 1, 0)
	p.RunnerStarted()
	p.JobStarted(time.Second, time.Second, Run{})
	p.JobCompleted("ok", time.Second, Run{})
	p.VolumeAttach("repo", true)
	p.VolumeAttachTime("repo", "mount", time.Second)
	p.QueueLength(1, "slots")
	p.ListenerUp(true)
}

// Segments are added after Serve (runners, per_run): no race with scrapes.
func TestAddSegmentWhileServing(t *testing.T) {
	rec := New("1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			_, _ = rec.gatherer("")
		}
	}()
	for i := 0; i < 50; i++ {
		rec.AddSegment(fmt.Sprint("s", i), prometheus.NewRegistry())
	}
	<-done
	if len(rec.Segments()) != 52 {
		t.Fatal(len(rec.Segments()))
	}
}

// runner_image_info counts live runners per image and version; an image
// that no longer runs drops out (no stale series).
func TestRunnerImages(t *testing.T) {
	r := New("t")
	p := r.Profile(ProfileID{Profile: "a", ScaleSet: "a", Driver: "github"})
	old, cur := RunnerImage{Ref: "x:0.21.0", Version: "0.21.0"}, RunnerImage{Ref: "x:0.21.1", Version: "0.21.1"}
	p.RunnerImages([]RunnerImage{old, cur, cur})
	got := strings.Join(series(t, r.reg), "\n")
	for _, w := range []string{
		`runbox_runner_image_info{driver=github,image=x:0.21.0,profile=a,scale_set=a,version=0.21.0} 1`,
		`runbox_runner_image_info{driver=github,image=x:0.21.1,profile=a,scale_set=a,version=0.21.1} 2`,
	} {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %s", w)
		}
	}
	p.RunnerImages([]RunnerImage{cur})
	if got := strings.Join(series(t, r.reg), "\n"); strings.Contains(got, "image=x:0.21.0") {
		t.Fatal("a gone image must drop out")
	}
	var nilP *Profile
	nilP.RunnerImages(nil)
	if imageLabel("ghcr.io/x/r@sha256:0123456789abcdef0123") != "ghcr.io/x/r@sha256:0123456789ab" || imageLabel("x:1") != "x:1" {
		t.Fatal("imageLabel")
	}
}
