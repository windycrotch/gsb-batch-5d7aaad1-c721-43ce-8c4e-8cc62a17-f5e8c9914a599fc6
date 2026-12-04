package metrics

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func perRunRec(t *testing.T, ttl time.Duration, maxRuns int, path string) (*RunnerCollector, *fakeRunners, *Recorder, *PerRun, *time.Time) {
	t.Helper()
	c := NewRunnerCollector(cgFixture(t, "cid1"), nil, nil)
	// relative to the real clock: NewPerRun prunes the loaded state with it
	now := time.Now().UTC().Truncate(time.Second)
	p := NewPerRun(ttl, maxRuns, path, nil)
	p.now = func() time.Time { return now }
	c.EnablePerRun(p)
	src := &fakeRunners{}
	c.Add(src)
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	pr := prometheus.NewRegistry()
	pr.MustRegister(p)
	rec := New("1")
	rec.AddSegment("runners", reg)
	rec.AddSegment("per_run", pr)
	return c, src, rec, p, &now
}

func runSnap(run string) RunnerSnapshot {
	return RunnerSnapshot{Name: "r-" + run, Container: "cid1", Repo: "bigbadbyte/lib-devops", Workflow: "ci.yml", Job: "test",
		RunID: "job-" + run, WorkflowRunID: run, Event: "push"}
}

func TestPerRunHistograms(t *testing.T) {
	c, src, rec, _, _ := perRunRec(t, time.Hour, 10, "")
	// job_info carries the run while the job runs
	src.rs = []RunnerSnapshot{runSnap("1001")}
	_, out := scrapeSeg(t, rec, "?segments=runners,per_run")
	if !strings.Contains(out, `event="push"`) || !strings.Contains(out, `workflow_run_id="1001"`) || !strings.Contains(out, `job_id="job-1001"`) {
		t.Errorf("job_info without run labels:\n%s", grepLines(out, "job_info"))
	}
	src.rs = nil
	c.Finish(testID, runSnap("1001"))
	c.Finish(testID, runSnap("1002"))
	_, out = scrapeSeg(t, rec, "?segments=runners,per_run")
	for _, want := range []string{
		// unchanged family: both runs in one histogram
		`runbox_job_cpu_seconds_count{driver="github",job="test",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",scale_set="bbb-ci",workflow="ci.yml"} 2`,
		// per-run family: one each
		`runbox_run_job_cpu_seconds_count{driver="github",event="push",job="test",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",scale_set="bbb-ci",workflow="ci.yml",workflow_run_id="1001"} 1`,
		`runbox_run_job_cpu_seconds_sum{driver="github",event="push",job="test",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",scale_set="bbb-ci",workflow="ci.yml",workflow_run_id="1002"} 5`,
		`runbox_run_job_cpu_seconds_bucket{driver="github",event="push",job="test",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",scale_set="bbb-ci",workflow="ci.yml",workflow_run_id="1001",le="16"} 1`,
		`runbox_run_job_cpu_seconds_bucket{driver="github",event="push",job="test",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",scale_set="bbb-ci",workflow="ci.yml",workflow_run_id="1001",le="4"} 0`,
		`runbox_run_job_io_bytes_count{driver="github",event="push",job="test",job_mode="host",op="write"`,
		`runbox_run_job_network_bytes_count{direction="rx"`,
		`runbox_run_job_memory_peak_bytes_count{`,
		`runbox_run_job_disk_used_bytes_count{`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestPerRunOffByDefault(t *testing.T) {
	c := NewRunnerCollector(cgFixture(t, "cid1"), nil, nil)
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	rec := New("1")
	rec.AddSegment("runners", reg)
	c.Finish(testID, runSnap("1001"))
	if _, out := scrapeSeg(t, rec, "?segments=runners,per_run"); strings.Contains(out, "runbox_run_job_") {
		t.Error("per-run families exported without EnablePerRun")
	}
}

func TestPerRunTTL(t *testing.T) {
	c, _, rec, p, now := perRunRec(t, time.Hour, 10, "")
	c.Finish(testID, runSnap("1001"))
	*now = now.Add(30 * time.Minute)
	c.Finish(testID, runSnap("1002"))
	*now = now.Add(31 * time.Minute) // 1001 is 61 min old, 1002 31 min
	_, out := scrapeSeg(t, rec, "?segments=runners,per_run")
	if strings.Contains(out, `workflow_run_id="1001"`) || !strings.Contains(out, `workflow_run_id="1002"`) {
		t.Errorf("ttl: want only 1002:\n%s", grepLines(out, "run_job_cpu_seconds_count"))
	}
	*now = now.Add(time.Hour)
	if _, out = scrapeSeg(t, rec, "?segments=runners,per_run"); strings.Contains(out, "runbox_run_job_") || p.Len() != 0 {
		t.Errorf("all expired, still %d observations", p.Len())
	}
	// the unchanged family keeps both
	if !strings.Contains(out, `runbox_job_cpu_seconds_count{driver="github",job="test",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",scale_set="bbb-ci",workflow="ci.yml"} 2`) {
		t.Error("expiry touched runbox_job_*")
	}
}

func TestPerRunMaxRuns(t *testing.T) {
	c, _, rec, _, now := perRunRec(t, 24*time.Hour, 2, "")
	for _, run := range []string{"1", "2", "3"} {
		c.Finish(testID, runSnap(run))
		*now = now.Add(time.Minute)
	}
	c.Finish(testID, runSnap("2")) // a later job of run 2: run 2 is now the newest
	c.Finish(testID, runSnap("4"))
	_, out := scrapeSeg(t, rec, "?segments=runners,per_run")
	for run, want := range map[string]bool{"1": false, "2": true, "3": false, "4": true} {
		if got := strings.Contains(out, `workflow_run_id="`+run+`"`); got != want {
			t.Errorf("run %s exported=%v want %v", run, got, want)
		}
	}
	if !strings.Contains(out, `runbox_run_job_cpu_seconds_count{driver="github",event="push",job="test",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",scale_set="bbb-ci",workflow="ci.yml",workflow_run_id="2"} 2`) {
		t.Error("two jobs of run 2 with the same labels must share one histogram (count 2)")
	}
}

func TestPerRunPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "per-run-metrics.json")
	c, _, _, _, now := perRunRec(t, time.Hour, 10, path)
	c.Finish(testID, runSnap("1001"))
	// restart 10 min later: still there
	c2, _, rec2, p2, now2 := perRunRec(t, time.Hour, 10, path)
	_ = c2
	*now2 = now.Add(10 * time.Minute)
	if _, out := scrapeSeg(t, rec2, "?segments=runners,per_run"); !strings.Contains(out, `runbox_run_job_cpu_seconds_count{driver="github",event="push",job="test",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",scale_set="bbb-ci",workflow="ci.yml",workflow_run_id="1001"} 1`) {
		t.Errorf("run lost across restart (%d obs)", p2.Len())
	}
	// restart after the ttl: dropped at load
	p3 := NewPerRun(time.Hour, 10, path, nil)
	p3.now = func() time.Time { return now.Add(2 * time.Hour) }
	p3.mu.Lock()
	p3.pruneLocked()
	p3.mu.Unlock()
	if p3.Len() != 0 {
		t.Errorf("expired observations survived a restart: %d", p3.Len())
	}
}

// State written by a version with another label set (0.12: no driver label)
// must be dropped, never exported with shifted labels (rfc GHA-017).
func TestPerRunDropsOldLabelSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "per-run-metrics.json")
	now := time.Now().UTC().Truncate(time.Second)
	old := `[{"f":"job_cpu_seconds","l":["default","bbb-ci","o/r","ci.yml","test","host","1001","push"],"v":5,"r":"1001","t":"` +
		now.Add(-time.Minute).Format(time.RFC3339) + `"}]`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	var logged []string
	p := NewPerRun(time.Hour, 10, path, func(msg string, _ ...any) { logged = append(logged, msg) })
	p.now = func() time.Time { return now }
	c := NewRunnerCollector(cgFixture(t, "cid1"), nil, nil)
	c.EnablePerRun(p)
	pr := prometheus.NewRegistry()
	pr.MustRegister(p)
	rec := New("1")
	rec.AddSegment("per_run", pr)
	if _, out := scrapeSeg(t, rec, "?segments=per_run"); strings.Contains(out, "runbox_run_job_") {
		t.Errorf("old label set exported:\n%s", out)
	}
	if p.Len() != 0 || len(logged) != 1 || !strings.Contains(logged[0], "label set") {
		t.Errorf("want the stale observation dropped and logged once: len=%d log=%v", p.Len(), logged)
	}
	c.Finish(testID, runSnap("1002")) // new observations still work
	if _, out := scrapeSeg(t, rec, "?segments=per_run"); !strings.Contains(out, `workflow_run_id="1002"`) {
		t.Error("new observation missing after dropping the old ones")
	}
}

func TestPerRunSkipsJobsWithoutRun(t *testing.T) {
	c, _, _, p, _ := perRunRec(t, time.Hour, 10, "")
	s := runSnap("")
	c.Finish(testID, s)
	if p.Len() != 0 {
		t.Errorf("job without workflow_run_id recorded: %d", p.Len())
	}
}

// TestPerRunCost measures daemon memory and scrape size per run (4 jobs),
// the numbers the README quotes. Run with -v.
func TestPerRunCost(t *testing.T) {
	if testing.Short() {
		t.Skip("sizing")
	}
	const runs, jobs = 500, 4
	c, _, rec, _, _ := perRunRec(t, 24*time.Hour, runs, "")
	base := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	_, out0 := scrapeSeg(t, rec, "?segments=runners,per_run")
	before := base()
	for i := 0; i < runs; i++ {
		for j := 0; j < jobs; j++ {
			s := runSnap(fmt.Sprint(100000 + i))
			s.Job = fmt.Sprint("job", j)
			c.Finish(testID, s)
		}
	}
	heap := base() - before
	_, out := scrapeSeg(t, rec, "?segments=runners,per_run")
	series := strings.Count(out, "\nrunbox_run_job_")
	t.Logf("per run (%d jobs): %d series, %.1f KiB stored, %.1f KiB scrape; per series %d B scrape",
		jobs, series/runs, float64(heap)/runs/1024, float64(len(out)-len(out0))/runs/1024, (len(out)-len(out0))/series)
}

func grepLines(s, sub string) string {
	var b strings.Builder
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			b.WriteString(l + "\n")
		}
	}
	return b.String()
}
