package metrics

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigbadbyte/runbox/internal/resources"
)

// Describe implements prometheus.Collector.
func (c *RunnerCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.cpu, c.throttled, c.cpuLimit, c.pressure, c.mem, c.memPeak, c.memLimit, c.oom,
		c.ioBytes, c.ioOps, c.netBytes, c.netPackets, c.netErrors, c.diskUsed, c.info} {
		ch <- d
	}
	for _, h := range c.hists() {
		h.Describe(ch)
	}
	for _, d := range []*prometheus.Desc{c.nd.cpu, c.nd.mem, c.nd.memPeak, c.nd.io, c.nd.pressure} {
		ch <- d
	}
}

// hists lists the per-job histograms (runner and nested container).
func (c *RunnerCollector) hists() []*prometheus.HistogramVec {
	return []*prometheus.HistogramVec{c.jobCPU, c.jobMemPeak, c.jobIO, c.jobNet, c.jobDisk, c.nd.jobCPU, c.nd.jobMemPeak}
}

// Collect implements prometheus.Collector.
func (c *RunnerCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	live := map[string]bool{}
	for _, src := range c.snapshotSources() {
		id := src.Profile()
		for _, r := range src.RunnerSnapshots() {
			if c.collectRunner(ctx, ch, id, r) {
				live[r.Container] = true
			}
		}
	}
	c.nested.prune(live)
	for _, h := range c.hists() {
		h.Collect(ch)
	}
}

// emitter sends const metrics with a fixed label prefix.
type emitter struct {
	ch     chan<- prometheus.Metric
	labels []string
}

// emit sends one metric with the prefix labels plus extra.
func (e emitter) emit(d *prometheus.Desc, t prometheus.ValueType, v float64, extra ...string) {
	e.ch <- prometheus.MustNewConstMetric(d, t, v, append(append([]string{}, e.labels...), extra...)...)
}

// emitMap emits one series per key of m (key as the extra label).
func (e emitter) emitMap(d *prometheus.Desc, t prometheus.ValueType, m map[string]float64) {
	for k, v := range m {
		e.emit(d, t, v, k)
	}
}

// emitMap2 emits one series per key pair of m (both keys as extra labels).
func (e emitter) emitMap2(d *prometheus.Desc, t prometheus.ValueType, m map[string]map[string]float64) {
	for a, inner := range m {
		for b, v := range inner {
			e.emit(d, t, v, a, b)
		}
	}
}

// collectRunner reads one runner's sample and emits its series; false when
// the container is gone or not started yet.
func (c *RunnerCollector) collectRunner(ctx context.Context, ch chan<- prometheus.Metric, id ProfileID, r RunnerSnapshot) bool {
	pid := r.Pid
	if pid == 0 && c.pid != nil {
		pid, _ = c.pid(ctx, r.Container)
	}
	s, err := c.r.Read(c.r.CgroupDir(r.Container), pid)
	if err != nil {
		return false // container gone or not started yet
	}
	c.mu.Lock()
	c.last[r.Container] = s
	c.mu.Unlock()
	lv := id.values(r.Name, r.Repo, r.Workflow, r.Job)
	info := append(append([]string{}, lv...), r.RunID)
	if c.opts.RunLabels {
		lv = append(lv, r.WorkflowRunID, r.RunID, r.Event)
	}
	rn := c.nested.refresh(r.Container)
	mode := rn.mode()
	for _, ns := range rn.samples(false) {
		c.emitNested(emitter{ch, append(append([]string{}, lv...), mode, ns.n.Name, ns.n.Image, ns.n.Role, ns.n.Service)}, ns)
	}
	e := emitter{ch, lv}
	c.emitSample(e, s)
	c.emitDisk(e, r.Container)
	if r.hasJob() {
		ch <- prometheus.MustNewConstMetric(c.info, prometheus.GaugeValue, 1, append(info, mode, r.WorkflowRunID, r.Event, r.RunID)...)
	}
	return true
}

// emitNested emits one nested container's series.
func (c *RunnerCollector) emitNested(e emitter, ns *nestedSample) {
	e.emit(c.nd.cpu, prometheus.CounterValue, ns.cpuUser, "user")
	e.emit(c.nd.cpu, prometheus.CounterValue, ns.cpuSys, "system")
	e.emit(c.nd.mem, prometheus.GaugeValue, ns.anon, "anon")
	e.emit(c.nd.mem, prometheus.GaugeValue, ns.file, "file")
	e.emit(c.nd.memPeak, prometheus.GaugeValue, ns.peak)
	e.emit(c.nd.io, prometheus.CounterValue, ns.ioRead, "read")
	e.emit(c.nd.io, prometheus.CounterValue, ns.ioWrite, "write")
	e.emitMap2(c.nd.pressure, prometheus.CounterValue, ns.pressure)
}

// emitSample emits a runner's own cgroup and network series.
func (c *RunnerCollector) emitSample(e emitter, s *resources.Sample) {
	e.emit(c.cpu, prometheus.CounterValue, s.CPUUserSec, "user")
	e.emit(c.cpu, prometheus.CounterValue, s.CPUSystemSec, "system")
	e.emit(c.throttled, prometheus.CounterValue, s.CPUThrottledSec)
	e.emit(c.cpuLimit, prometheus.GaugeValue, s.CPULimitCores)
	e.emitMap2(c.pressure, prometheus.CounterValue, s.Pressure)
	e.emitMap(c.mem, prometheus.GaugeValue, s.Memory)
	e.emit(c.memPeak, prometheus.GaugeValue, s.MemPeak)
	e.emit(c.memLimit, prometheus.GaugeValue, s.MemLimit)
	e.emit(c.oom, prometheus.CounterValue, s.OOMKills)
	e.emitMap2(c.ioBytes, prometheus.CounterValue, s.IOBytes)
	e.emitMap2(c.ioOps, prometheus.CounterValue, s.IOOps)
	e.emitMap(c.netBytes, prometheus.CounterValue, s.NetBytes)
	e.emitMap(c.netPackets, prometheus.CounterValue, s.NetPackets)
	e.emitMap(c.netErrors, prometheus.CounterValue, s.NetErrors)
}

// emitDisk emits the cached disk usage of a runner container.
func (c *RunnerCollector) emitDisk(e emitter, container string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e.emitMap(c.diskUsed, prometheus.GaugeValue, c.disk[container])
}
