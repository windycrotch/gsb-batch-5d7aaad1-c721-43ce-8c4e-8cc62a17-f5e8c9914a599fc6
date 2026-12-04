package metrics

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigbadbyte/runbox/internal/resources"
)

// RunnerSource lists the runners of one profile (scaler.Scaler adapter).
type RunnerSource interface {
	Profile() ProfileID
	RunnerSnapshots() []RunnerSnapshot
}

// RunnerSnapshot identifies one runner container and its job.
type RunnerSnapshot struct {
	Name, Container, Repo, Workflow, Job, RunID string
	WorkflowRunID, Event                        string // rfc GHA-013
	Image, ImageVersion                         string // what the runner ran (0.21.1)
	Pid                                         int
}

// RunnerCollector exports per-runner resource series (segment "runners",
// rfc GHA-008) and per-job summaries observed when a runner is removed.
type RunnerCollector struct {
	r       *resources.Reader
	pid     func(ctx context.Context, id string) (int, error)
	diskDir func(id string) []DiskDir

	mu      sync.Mutex
	sources []RunnerSource
	disk    map[string]map[string]float64 // container -> mount -> bytes (cached)
	// last sample per runner container: the job summary uses it when the
	// container (and its cgroup) is already gone at removal time, which is
	// the normal case (the runner exits after its job).
	last map[string]*resources.Sample

	runnerDescs
	jobHists

	nested *nestedTracker // rfc GHA-012; nil = off
	nd     nestedDescs

	perRun *PerRun // rfc GHA-013; nil = off
	opts   Options
	log    func(msg string, args ...any)
}

// runnerDescs are the per-runner series (runbox_runner_*).
type runnerDescs struct {
	cpu, throttled, cpuLimit, pressure, mem, memPeak, memLimit, oom, ioBytes, ioOps,
	netBytes, netPackets, netErrors, diskUsed, info *prometheus.Desc
}

// jobHists are the per-job summary histograms (runbox_job_*).
type jobHists struct {
	jobCPU, jobMemPeak, jobIO, jobNet, jobDisk *prometheus.HistogramVec
}

// runLabelNames are added to every runner series with Options.RunLabels.
var runLabelNames = []string{"workflow_run_id", "job_id", "event"}

// SetLogger sets where the per-job summary line goes (default: nowhere).
func (c *RunnerCollector) SetLogger(log func(msg string, args ...any)) {
	if log != nil {
		c.log = log
	}
}

// EnablePerRun also records every job summary per workflow run into p
// (families runbox_run_job_*, same buckets as runbox_job_*).
// p is a collector of its own: register it (segment "per_run").
func (c *RunnerCollector) EnablePerRun(p *PerRun) {
	jl := pl("repo", "workflow", "job", "job_mode")
	cl := append(append([]string{}, jl...), "role", "image")
	cpuB, bytesB := prometheus.ExponentialBuckets(1, 4, 10), prometheus.ExponentialBuckets(16<<20, 4, 9)
	p.family("job_cpu_seconds", "CPU seconds used per job.", jl, cpuB)
	p.family("job_memory_peak_bytes", "Peak memory per job.", jl, bytesB)
	p.family("job_io_bytes", "Block I/O bytes per job.", append(append([]string{}, jl...), "op"), bytesB)
	p.family("job_network_bytes", "Network bytes per job.", append(append([]string{}, jl...), "direction"), bytesB)
	p.family("job_disk_used_bytes", "Disk used by the runner at job end.", jl, bytesB)
	p.family("job_container_cpu_seconds", "CPU seconds per nested container and job.", cl, cpuB)
	p.family("job_container_memory_peak_bytes", "Peak memory per nested container and job.", cl, bytesB)
	p.mu.Lock()
	p.opts = c.opts
	p.dropStaleLocked()
	p.mu.Unlock()
	c.perRun = p
}

// EnableNested turns on per-nested-container metrics; dockerDir returns a
// runner's private Docker data dir on the host.
func (c *RunnerCollector) EnableNested(dockerDir func(runnerID string) string) {
	c.nested = newNestedTracker(c.r, dockerDir)
}

// DiskDir is a host directory holding part of a runner's disk usage.
type DiskDir struct {
	Mount string // label: "/" (writable layer) or "/var/lib/docker" (its own docker)
	Path  string
}

// NewRunnerCollector creates the collector. pid resolves a container's init
// pid (network counters); diskDirs lists host dirs per container.
// opts: optional, DefaultOptions when omitted.
func NewRunnerCollector(r *resources.Reader, pid func(context.Context, string) (int, error), diskDirs func(string) []DiskDir, opts ...Options) *RunnerCollector {
	o := DefaultOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	base := pl("runner", "repo", "workflow", "job")
	l := base // runner series
	if o.RunLabels {
		l = append(append([]string{}, base...), runLabelNames...)
	}
	jl0 := pl("repo", "workflow", "job")
	return &RunnerCollector{
		r: r, pid: pid, diskDir: diskDirs, disk: map[string]map[string]float64{}, last: map[string]*resources.Sample{}, opts: o, log: func(string, ...any) {},
		runnerDescs: newRunnerDescs(base, l),
		jobHists:    newJobHists(o),
		nd:          newNestedDescs(l, jl0, o),
	}
}

// newRunnerDescs builds the per-runner descriptors; l are the runner series
// labels, base the labels of the job_info series before its own.
func newRunnerDescs(base, l []string) runnerDescs {
	d := func(name, help string, extra ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName(ns, "runner", name), help, append(append([]string{}, l...), extra...), nil)
	}
	return runnerDescs{
		cpu:        d("cpu_seconds_total", "CPU time used by the runner container (cgroup).", "mode"),
		throttled:  d("cpu_throttled_seconds_total", "Time the runner was throttled by its CPU limit."),
		cpuLimit:   d("cpu_limit_cores", "CPU limit (0 = unlimited)."),
		pressure:   d("pressure_seconds_total", "Pressure stall time (PSI) per resource; the per-container stand-in for idle/iowait.", "resource", "kind"),
		mem:        d("memory_bytes", "Memory by type (anon is the RSS-like part).", "type"),
		memPeak:    d("memory_peak_bytes", "Peak memory usage."),
		memLimit:   d("memory_limit_bytes", "Memory limit (0 = unlimited)."),
		oom:        d("oom_kills_total", "Processes killed by the OOM killer inside the runner."),
		ioBytes:    d("io_bytes_total", "Block I/O bytes.", "device", "op"),
		ioOps:      d("io_ops_total", "Block I/O operations.", "device", "op"),
		netBytes:   d("network_bytes_total", "Network bytes (all interfaces except lo).", "direction"),
		netPackets: d("network_packets_total", "Network packets.", "direction"),
		netErrors:  d("network_errors_total", "Network errors.", "direction"),
		diskUsed:   d("disk_used_bytes", "Disk used by the runner (writable layer, its own Docker data); refreshed every 60s.", "mount"),
		info: prometheus.NewDesc(prometheus.BuildFQName(ns, "runner", "job_info"), "1 for the job a runner is running (absent while the runner is idle); workflow_run_id: the number in /actions/runs/<id>; event: what triggered the run; job_id: GitHub's job id (run_id: same, deprecated); job_mode: container (the job runs in a `container:` image) or host (on the runner itself).",
			append(append([]string{}, base...), "run_id", "job_mode", "workflow_run_id", "event", "job_id"), nil),
	}
}

// newJobHists builds the per-job summary histograms.
func newJobHists(o Options) jobHists {
	jl := pl("repo", "workflow", "job", "job_mode")
	h := func(name, help string, buckets []float64, extra ...string) *prometheus.HistogramVec {
		return prometheus.NewHistogramVec(o.histOpts(prometheus.HistogramOpts{Namespace: ns, Subsystem: "job", Name: name, Help: help, Buckets: buckets}),
			append(append([]string{}, jl...), extra...))
	}
	bytesB := prometheus.ExponentialBuckets(16<<20, 4, 9) // 16 MiB .. 1 TiB
	return jobHists{
		jobCPU:     h("cpu_seconds", "CPU seconds used per job.", prometheus.ExponentialBuckets(1, 4, 10)),
		jobMemPeak: h("memory_peak_bytes", "Peak memory per job.", bytesB),
		jobIO:      h("io_bytes", "Block I/O bytes per job.", bytesB, "op"),
		jobNet:     h("network_bytes", "Network bytes per job.", bytesB, "direction"),
		jobDisk:    h("disk_used_bytes", "Disk used by the runner at job end.", bytesB),
	}
}

// Add registers a profile's runner source.
func (c *RunnerCollector) Add(src RunnerSource) {
	c.mu.Lock()
	c.sources = append(c.sources, src)
	c.mu.Unlock()
}

// Remove unregisters src (a profile stopped or restarted, rfc GHA-029).
func (c *RunnerCollector) Remove(src RunnerSource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, s := range c.sources {
		if s == src {
			c.sources = append(c.sources[:i:i], c.sources[i+1:]...)
			return
		}
	}
}

// hasJob reports whether the runner is (or was) running a job.
func (r RunnerSnapshot) hasJob() bool { return r.Repo != "" || r.Job != "" }

// snapshotSources returns a copy of the registered sources.
func (c *RunnerCollector) snapshotSources() []RunnerSource {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]RunnerSource{}, c.sources...)
}

// RefreshNested samples every runner's nested containers and the runner's
// own cgroup (call every few seconds, independent of scrapes, so
// short-lived containers and runners that exit before removal still end up
// in the per-job histograms; rfc GHA-012).
func (c *RunnerCollector) RefreshNested() {
	if c.nested == nil {
		return
	}
	for _, src := range c.snapshotSources() {
		for _, r := range src.RunnerSnapshots() {
			if r.hasJob() { // only while a job runs
				c.refreshRunner(r.Container)
			}
		}
	}
}

// refreshRunner samples one busy runner's nested containers and its own
// totals: the summary at removal needs a recent sample if the container
// exits before the daemon removes it.
func (c *RunnerCollector) refreshRunner(container string) {
	c.nested.refresh(container)
	s, err := c.r.Read(c.r.CgroupDir(container), 0)
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.last[container]; old != nil {
		s.NetBytes, s.NetPackets, s.NetErrors = old.NetBytes, old.NetPackets, old.NetErrors // netns read only on scrapes
	}
	c.last[container] = s
}

// RefreshDisk walks each live runner's disk dirs (call every ~60s); dirs of
// runners no longer listed are dropped.
func (c *RunnerCollector) RefreshDisk() {
	if c.diskDir == nil {
		return
	}
	live := map[string]map[string]float64{}
	for _, src := range c.snapshotSources() {
		for _, r := range src.RunnerSnapshots() {
			m := map[string]float64{}
			for _, d := range c.diskDir(r.Container) {
				if n, err := resources.DirSize(d.Path); err == nil {
					m[d.Mount] = float64(n)
				}
			}
			live[r.Container] = m
		}
	}
	c.mu.Lock()
	c.disk = live
	c.mu.Unlock()
}

// diskUsage sums the sizes of a runner's disk dirs (0 without diskDir).
func (c *RunnerCollector) diskUsage(container string) float64 {
	var disk float64
	if c.diskDir == nil {
		return 0
	}
	for _, d := range c.diskDir(container) {
		if n, err := resources.DirSize(d.Path); err == nil {
			disk += float64(n)
		}
	}
	return disk
}

// ioTotals sums read and write bytes over all block devices.
func ioTotals(io map[string]map[string]float64) (rd, wr float64) {
	for _, ops := range io {
		rd += ops["read"]
		wr += ops["write"]
	}
	return rd, wr
}

// jobObserver records job summary observations into the histograms and,
// with per-run metrics on, collects them for PerRun.
type jobObserver struct {
	c   *RunnerCollector
	run Run
	obs []PerRunObs
}

// observe records v into h (exemplar run) and remembers it as family fam.
func (o *jobObserver) observe(h *prometheus.HistogramVec, fam string, v float64, labels ...string) {
	o.c.opts.observe(h.WithLabelValues(labels...), v, o.run)
	if o.c.perRun != nil {
		o.obs = append(o.obs, PerRunObs{Family: fam, Labels: labels, Value: v})
	}
}

// jobTotals are the summed job figures that go into the summary log line.
type jobTotals struct {
	rd, wr, disk float64
}

// Finish records a runner's per-job summary from its final sample. Call
// right before the container is removed. Runners that never ran a job are
// skipped.
func (c *RunnerCollector) Finish(id ProfileID, r RunnerSnapshot) {
	if !r.hasJob() {
		return
	}
	s := c.finalSample(r)
	if s == nil {
		c.nested.forget(r.Container)
		return
	}
	o := &jobObserver{c: c, run: Run{WorkflowRunID: r.WorkflowRunID, Runner: r.Name, Event: r.Event}}
	defer func() { c.perRun.add(r.WorkflowRunID, r.Event, o.obs) }()
	rn := c.nested.refresh(r.Container)
	mode := rn.mode()
	for _, ns := range rn.samples(true) { // incl. containers that already ended
		jl := id.values(r.Repo, r.Workflow, r.Job, mode, ns.n.Role, ns.n.Image)
		o.observe(c.nd.jobCPU, "job_container_cpu_seconds", ns.cpuUser+ns.cpuSys, jl...)
		o.observe(c.nd.jobMemPeak, "job_container_memory_peak_bytes", ns.peak, jl...)
	}
	c.nested.forget(r.Container)
	lv := id.values(r.Repo, r.Workflow, r.Job, mode)
	t := c.observeJob(o, s, r.Container, lv)
	c.log("job summary", "run", r.WorkflowRunID, "event", r.Event, "repo", r.Repo, "workflow", r.Workflow, "job", r.Job,
		"runner", r.Name, "job_mode", mode, "cpu_s", round2(s.CPUUserSec+s.CPUSystemSec), "mem_peak", int64(s.MemPeak),
		"io_read", int64(t.rd), "io_write", int64(t.wr), "net_rx", int64(s.NetBytes["rx"]), "net_tx", int64(s.NetBytes["tx"]), "disk", int64(t.disk),
		"image", imageLabel(r.Image), "imageVersion", r.ImageVersion)
}

// finalSample reads the runner's cgroup one last time, falling back to the
// last periodic sample when the container already exited (nil if none).
func (c *RunnerCollector) finalSample(r RunnerSnapshot) *resources.Sample {
	pid := r.Pid
	if pid == 0 && c.pid != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		pid, _ = c.pid(ctx, r.Container)
		cancel()
	}
	s, err := c.r.Read(c.r.CgroupDir(r.Container), pid)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		s = c.last[r.Container] // container already exited: last periodic sample
	}
	delete(c.last, r.Container)
	return s
}

// observeJob records the runner's own per-job histograms (labels lv) from s
// and returns the totals for the summary log line.
func (c *RunnerCollector) observeJob(o *jobObserver, s *resources.Sample, container string, lv []string) jobTotals {
	with := func(extra string) []string { return append(append([]string{}, lv...), extra) }
	var t jobTotals
	o.observe(c.jobCPU, "job_cpu_seconds", s.CPUUserSec+s.CPUSystemSec, lv...)
	o.observe(c.jobMemPeak, "job_memory_peak_bytes", s.MemPeak, lv...)
	t.rd, t.wr = ioTotals(s.IOBytes)
	o.observe(c.jobIO, "job_io_bytes", t.rd, with("read")...)
	o.observe(c.jobIO, "job_io_bytes", t.wr, with("write")...)
	o.observe(c.jobNet, "job_network_bytes", s.NetBytes["rx"], with("rx")...)
	o.observe(c.jobNet, "job_network_bytes", s.NetBytes["tx"], with("tx")...)
	t.disk = c.diskUsage(container)
	o.observe(c.jobDisk, "job_disk_used_bytes", t.disk, lv...)
	return t
}

func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }
