package metrics

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigbadbyte/runbox/internal/resources"
)

type fakeRunners struct{ rs []RunnerSnapshot }

func (f *fakeRunners) Profile() ProfileID                { return testID }
func (f *fakeRunners) RunnerSnapshots() []RunnerSnapshot { return f.rs }

func cgFixture(t *testing.T, id string) *resources.Reader {
	t.Helper()
	root := t.TempDir()
	cg := filepath.Join(root, "system.slice", "docker-"+id+".scope")
	_ = os.MkdirAll(cg, 0o755)
	w := func(f, c string) { _ = os.WriteFile(filepath.Join(cg, f), []byte(c), 0o644) }
	_ = os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu memory io\n"), 0o644)
	w("cpu.stat", "user_usec 4000000\nsystem_usec 1000000\nthrottled_usec 0\n")
	w("cpu.max", "400000 100000\n")
	w("memory.stat", "anon 1048576\nfile 0\nkernel 0\nsock 0\nshmem 0\n")
	w("memory.peak", "2097152\n")
	w("memory.max", "max\n")
	w("memory.events", "oom_kill 0\n")
	w("io.stat", "8:0 rbytes=100 wbytes=200 rios=1 wios=2\n")
	w("cpu.pressure", "some total=0\n")
	return &resources.Reader{Root: root, Proc: t.TempDir()}
}

func TestRunnerCollector(t *testing.T) {
	r := cgFixture(t, "cid1")
	disk := t.TempDir()
	_ = os.WriteFile(filepath.Join(disk, "f"), make([]byte, 8192), 0o644)
	c := NewRunnerCollector(r, func(context.Context, string) (int, error) { return 0, nil },
		func(string) []DiskDir { return []DiskDir{{Mount: "/", Path: disk}} })
	src := &fakeRunners{rs: []RunnerSnapshot{{Name: "gha-bbb-ci-1", Container: "cid1", Repo: "bigbadbyte/lib-devops", Workflow: "ci.yml", Job: "test", RunID: "42"}}}
	c.Add(src)
	c.RefreshDisk()
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	rec := New("1")
	rec.AddSegment("runners", reg)
	_, out := scrapeSeg(t, rec, "?segments=runners")
	for _, want := range []string{
		`runbox_runner_cpu_seconds_total{driver="github",job="test",mode="user",profile="root",repo="bigbadbyte/lib-devops",runner="gha-bbb-ci-1",scale_set="bbb-ci",workflow="ci.yml"} 4`,
		`runbox_runner_cpu_limit_cores{`,
		`runbox_runner_memory_bytes{driver="github",job="test",profile="root",repo="bigbadbyte/lib-devops",runner="gha-bbb-ci-1",scale_set="bbb-ci",type="anon",workflow="ci.yml"} 1.048576e+06`,
		`runbox_runner_io_bytes_total{device="8:0"`,
		`runbox_runner_disk_used_bytes{`,
		`runbox_runner_job_info{driver="github",event="",job="test",job_id="42",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",run_id="42"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	// runner finishes: per-job histograms observed, runner series go away
	c.Finish(testID, src.rs[0])
	src.rs = nil
	_, out = scrapeSeg(t, rec, "?segments=runners")
	if strings.Contains(out, "runbox_runner_cpu_seconds_total") {
		t.Error("series of a removed runner still exported")
	}
	for _, want := range []string{
		`runbox_job_cpu_seconds_count{driver="github",job="test",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",scale_set="bbb-ci",workflow="ci.yml"} 1`,
		`runbox_job_cpu_seconds_sum{driver="github",job="test",job_mode="host",profile="root",repo="bigbadbyte/lib-devops",scale_set="bbb-ci",workflow="ci.yml"} 5`,
		`runbox_job_io_bytes_sum{driver="github",job="test",job_mode="host",op="write"`,
		`runbox_job_memory_peak_bytes_count{`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing per-job %s", want)
		}
	}
	// a runner that never ran a job is not summarised
	c.Finish(testID, RunnerSnapshot{Name: "idle", Container: "cid1"})
	_, out = scrapeSeg(t, rec, "?segments=runners")
	if strings.Count(out, "runbox_job_cpu_seconds_count") != 1 {
		t.Error("idle runner summarised")
	}
}

func TestRunnerCollectorSkipsGoneContainers(t *testing.T) {
	r := cgFixture(t, "cid1")
	c := NewRunnerCollector(r, nil, nil)
	c.Add(&fakeRunners{rs: []RunnerSnapshot{{Name: "x", Container: "gone"}}})
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	if mfs, err := reg.Gather(); err != nil || len(mfs) != 0 {
		t.Fatalf("gone container must yield nothing: %v %d", err, len(mfs))
	}
}

// rfc GHA-012: nested containers are exported per container, the job's mode
// is "container" when a job container exists, histograms keep containers
// that ended before the runner did.
func TestNestedContainers(t *testing.T) {
	r := cgFixture(t, "cid1")
	dockerDir := t.TempDir()
	mk := func(id, name, image string, labels map[string]string, ep []string, aliases []string) {
		d := filepath.Join(dockerDir, "containers", id)
		_ = os.MkdirAll(d, 0o755)
		nets := map[string]any{}
		if aliases != nil {
			nets["github_network_x"] = map[string]any{"Aliases": aliases}
		}
		b, _ := json.Marshal(map[string]any{"Name": "/" + name, "Config": map[string]any{"Image": image, "Labels": labels, "Entrypoint": ep},
			"State": map[string]any{"Running": true}, "NetworkSettings": map[string]any{"Networks": nets}})
		_ = os.WriteFile(filepath.Join(d, "config.v2.json"), b, 0o644)
		cg := filepath.Join(r.CgroupDir("cid1"), "docker", id)
		_ = os.MkdirAll(cg, 0o755)
		w := func(f, c string) { _ = os.WriteFile(filepath.Join(cg, f), []byte(c), 0o644) }
		w("cpu.stat", "user_usec 3000000\nsystem_usec 500000\n")
		w("memory.stat", "anon 2097152\nfile 1048576\n")
		w("memory.peak", "4194304\n")
		w("io.stat", "8:0 rbytes=10 wbytes=20\n")
	}
	lbl := map[string]string{"ab12cd": ""}
	jobID, svcID, stepID := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	mk(jobID, "1f2e3d_node22_aa11bb", "node:22", lbl, []string{"tail", "-f", "/dev/null"}, []string{"1f2e3d"})
	mk(svcID, "63ceaa62272b4c4ca3c3e825ac925f3c_postgres16_cc22dd", "docker.io/library/postgres:16", lbl, []string{"docker-entrypoint.sh"}, []string{"db"})
	mk(stepID, "eager_hopper", "alpine:3.20", nil, []string{"sh"}, nil)
	c := NewRunnerCollector(r, nil, nil)
	c.EnableNested(func(string) string { return dockerDir })
	src := &fakeRunners{rs: []RunnerSnapshot{{Name: "gha-bbb-ci-1", Container: "cid1", Repo: "o/r", Workflow: "ci.yml", Job: "test", RunID: "9"}}}
	c.Add(src)
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	rec := New("1")
	rec.AddSegment("runners", reg)
	_, out := scrapeSeg(t, rec, "?segments=runners")
	for _, want := range []string{
		`runbox_runner_container_cpu_seconds_total{container="1f2e3d_node22_aa11bb",driver="github",image="node:22",job="test",job_mode="container",mode="user",profile="root",repo="o/r",role="job",runner="gha-bbb-ci-1",scale_set="bbb-ci",service="",workflow="ci.yml"} 3`,
		`runbox_runner_container_memory_peak_bytes{container="63ceaa62272b4c4ca3c3e825ac925f3c_postgres16_cc22dd",driver="github",image="postgres:16",job="test",job_mode="container",profile="root",repo="o/r",role="service",runner="gha-bbb-ci-1",scale_set="bbb-ci",service="db",workflow="ci.yml"} 4.194304e+06`,
		`role="step"`,
		`runbox_runner_job_info{driver="github",event="",job="test",job_id=`, `job_mode="container"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	_ = os.RemoveAll(filepath.Join(dockerDir, "containers", stepID)) // step container ends before the job
	c.RefreshNested()
	c.Finish(testID, src.rs[0])
	src.rs = nil
	_, out = scrapeSeg(t, rec, "?segments=runners")
	for _, want := range []string{
		`runbox_job_container_cpu_seconds_count{driver="github",image="alpine:3.20",job="test",job_mode="container",profile="root",repo="o/r",role="step",scale_set="bbb-ci",workflow="ci.yml"} 1`,
		`runbox_job_container_memory_peak_bytes_count{driver="github",image="postgres:16",job="test",job_mode="container",profile="root",repo="o/r",role="service",scale_set="bbb-ci",workflow="ci.yml"} 1`,
		`runbox_job_cpu_seconds_count{driver="github",job="test",job_mode="container",profile="root",repo="o/r",scale_set="bbb-ci",workflow="ci.yml"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing per-job %s", want)
		}
	}
	if strings.Contains(out, "runbox_runner_container_cpu_seconds_total") {
		t.Error("live nested series must go with the runner")
	}
}

// A plain job (no job container) is job_mode="host".
func TestJobModeHost(t *testing.T) {
	r := cgFixture(t, "cid2")
	c := NewRunnerCollector(r, nil, nil)
	c.EnableNested(func(string) string { return t.TempDir() })
	src := &fakeRunners{rs: []RunnerSnapshot{{Name: "x", Container: "cid2", Repo: "o/r", Workflow: "w.yml", Job: "j"}}}
	c.Add(src)
	c.Finish(testID, src.rs[0])
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	rec := New("1")
	rec.AddSegment("runners", reg)
	_, out := scrapeSeg(t, rec, "?segments=runners")
	if !strings.Contains(out, `runbox_job_cpu_seconds_count{driver="github",job="j",job_mode="host",`) {
		t.Fatalf("plain job not job_mode=host:\n%s", out)
	}
}

// The runner exits after its job, so its cgroup is usually gone when the
// daemon removes it: the summary must use the last periodic sample.
func TestFinishAfterContainerExited(t *testing.T) {
	r := cgFixture(t, "cid3")
	c := NewRunnerCollector(r, nil, nil)
	c.EnableNested(func(string) string { return t.TempDir() })
	src := &fakeRunners{rs: []RunnerSnapshot{{Name: "x", Container: "cid3", Repo: "o/r", Workflow: "w.yml", Job: "j"}}}
	c.Add(src)
	c.RefreshNested() // periodic sample while the job runs
	_ = os.RemoveAll(r.CgroupDir("cid3"))
	c.Finish(testID, src.rs[0])
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	rec := New("1")
	rec.AddSegment("runners", reg)
	_, out := scrapeSeg(t, rec, "?segments=runners")
	if !strings.Contains(out, `runbox_job_cpu_seconds_sum{driver="github",job="j",job_mode="host",profile="root",repo="o/r",scale_set="bbb-ci",workflow="w.yml"} 5`) {
		t.Fatalf("job summary lost when the runner exited first:\n%s", out)
	}
}

// testID is the profile of the test fixtures: the root config.
var testID = ProfileID{Profile: "root", ScaleSet: "bbb-ci", Driver: "github"}
