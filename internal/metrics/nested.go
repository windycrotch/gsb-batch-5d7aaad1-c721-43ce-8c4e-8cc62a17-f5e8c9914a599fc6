package metrics

import (
	"sort"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigbadbyte/runbox/internal/resources"
)

// Nested container metrics (rfc GHA-012).

// maxNested caps tracked nested containers per runner; more are summed into
// container="_other" so a job starting thousands can't blow up cardinality.
const maxNested = 50

// nestedSample is the last reading of one nested container.
type nestedSample struct {
	n                resources.Nested
	cpuUser, cpuSys  float64
	anon, file, peak float64
	ioRead, ioWrite  float64
	pressure         map[string]map[string]float64
	gone             bool // container no longer exists; kept for the job summary
}

// runnerNested tracks the nested containers seen during one runner's job.
type runnerNested struct {
	seen     map[string]*nestedSample // nested id -> last sample
	order    []string                 // first-seen order (cap)
	hadJobCt bool                     // a `container:` job container existed => mode=container
}

// nestedTracker keeps one runnerNested per runner container.
type nestedTracker struct {
	mu   sync.Mutex
	by   map[string]*runnerNested
	r    *resources.Reader
	dirs func(runnerID string) string // runner's private Docker data dir on the host
}

func newNestedTracker(r *resources.Reader, dirs func(string) string) *nestedTracker {
	return &nestedTracker{by: map[string]*runnerNested{}, r: r, dirs: dirs}
}

// refresh samples a runner's nested containers; containers that vanished keep
// their last sample (marked gone).
func (t *nestedTracker) refresh(runnerID string) *runnerNested {
	if t == nil || t.dirs == nil {
		return nil
	}
	ns, _ := resources.ListNested(t.dirs(runnerID))
	rn := t.runner(runnerID)
	present := map[string]bool{}
	for _, n := range ns {
		present[n.ID] = true
		if n.Role == resources.RoleJob {
			rn.hadJobCt = true
		}
		s, err := t.r.Read(t.r.NestedCgroupDir(runnerID, n.ID), 0)
		if err != nil {
			continue // not running (no cgroup): keep what we had
		}
		t.mu.Lock()
		rn.record(newNestedSample(n, s))
		t.mu.Unlock()
	}
	t.mu.Lock()
	for id, s := range rn.seen {
		if !present[id] {
			s.gone = true
		}
	}
	t.mu.Unlock()
	return rn
}

// runner returns the state of runnerID, creating it on first use.
func (t *nestedTracker) runner(runnerID string) *runnerNested {
	t.mu.Lock()
	defer t.mu.Unlock()
	rn := t.by[runnerID]
	if rn == nil {
		rn = &runnerNested{seen: map[string]*nestedSample{}}
		t.by[runnerID] = rn
	}
	return rn
}

// newNestedSample converts a cgroup sample of nested container n.
func newNestedSample(n resources.Nested, s *resources.Sample) *nestedSample {
	smp := &nestedSample{n: n, cpuUser: s.CPUUserSec, cpuSys: s.CPUSystemSec, anon: s.Memory["anon"], file: s.Memory["file"],
		peak: s.MemPeak, pressure: s.Pressure}
	smp.ioRead, smp.ioWrite = ioTotals(s.IOBytes)
	return smp
}

// record stores smp as the latest sample of its container, keeping the
// highest peak and the most specific role seen so far. Caller holds t.mu.
func (rn *runnerNested) record(smp *nestedSample) {
	id := smp.n.ID
	old, ok := rn.seen[id]
	if !ok {
		rn.order = append(rn.order, id)
	} else {
		if old.peak > smp.peak {
			smp.peak = old.peak
		}
		// The runner creates a service container first and connects it
		// to the job network (with its alias) right after: an early
		// sample may have seen it without the alias. Keep the more
		// specific role once known.
		if rank(old.n.Role) > rank(smp.n.Role) {
			smp.n.Role, smp.n.Service = old.n.Role, old.n.Service
		}
	}
	rn.seen[id] = smp
}

// forget drops a runner's state (after its job summary was recorded).
func (t *nestedTracker) forget(runnerID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	delete(t.by, runnerID)
	t.mu.Unlock()
}

// prune drops runners not in live (safety net for missed Finish calls).
func (t *nestedTracker) prune(live map[string]bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	for id := range t.by {
		if !live[id] {
			delete(t.by, id)
		}
	}
	t.mu.Unlock()
}

// samples returns the per-container samples, capped at maxNested (the rest
// summed into "_other"), running ones first then by first-seen.
func (rn *runnerNested) samples(includeGone bool) []*nestedSample {
	if rn == nil {
		return nil
	}
	var out, other []*nestedSample
	for i, id := range rn.order {
		s := rn.seen[id]
		if s == nil || (s.gone && !includeGone) {
			continue
		}
		if i < maxNested {
			out = append(out, s)
		} else {
			other = append(other, s)
		}
	}
	if len(other) > 0 {
		sum := &nestedSample{n: resources.Nested{Name: "_other", Image: "_other", Role: "_other"}, pressure: map[string]map[string]float64{}}
		for _, s := range other {
			sum.cpuUser += s.cpuUser
			sum.cpuSys += s.cpuSys
			sum.anon += s.anon
			sum.file += s.file
			sum.ioRead += s.ioRead
			sum.ioWrite += s.ioWrite
			if s.peak > sum.peak {
				sum.peak = s.peak
			}
		}
		out = append(out, sum)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].n.Name < out[j].n.Name })
	return out
}

// mode is "container" if the job ran in a `container:` image, else "host".
func (rn *runnerNested) mode() string {
	if rn != nil && rn.hadJobCt {
		return "container"
	}
	return "host"
}

// nestedDescs are the per-nested-container series.
type nestedDescs struct {
	cpu, mem, memPeak, io, pressure *prometheus.Desc
	jobCPU, jobMemPeak              *prometheus.HistogramVec
}

func newNestedDescs(runnerLabels []string, jobLabels []string, o Options) nestedDescs {
	cl := append(append([]string{}, runnerLabels...), "job_mode", "container", "image", "role", "service")
	d := func(name, help string, extra ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName(ns, "runner_container", name), help, append(append([]string{}, cl...), extra...), nil)
	}
	jl := append(append([]string{}, jobLabels...), "job_mode", "role", "image")
	h := func(name, help string, buckets []float64) *prometheus.HistogramVec {
		return prometheus.NewHistogramVec(o.histOpts(prometheus.HistogramOpts{Namespace: ns, Subsystem: "job_container", Name: name, Help: help, Buckets: buckets}), jl)
	}
	return nestedDescs{
		cpu:        d("cpu_seconds_total", "CPU time of a container started inside the runner's job (rfc GHA-012); role: job (container:), service, action (docker:// steps), step (docker run, compose, ...).", "mode"),
		mem:        d("memory_bytes", "Memory of a nested container by type.", "type"),
		memPeak:    d("memory_peak_bytes", "Peak memory of a nested container."),
		io:         d("io_bytes_total", "Block I/O bytes of a nested container.", "op"),
		pressure:   d("pressure_seconds_total", "Pressure stall time of a nested container.", "resource", "kind"),
		jobCPU:     h("cpu_seconds", "CPU seconds per nested container and job, observed when the runner is removed.", prometheus.ExponentialBuckets(1, 4, 10)),
		jobMemPeak: h("memory_peak_bytes", "Peak memory per nested container and job.", prometheus.ExponentialBuckets(16<<20, 4, 9)),
	}
}

// rank orders roles by how specific they are (an "action" may still turn
// out to be a service once its network alias is written).
func rank(role string) int {
	switch role {
	case resources.RoleJob, resources.RoleService:
		return 2
	case resources.RoleAction:
		return 1
	}
	return 0
}
