package metrics

// Cloned volume metrics (rfc GHA-032). Per-profile events (promotions,
// clone setup time) live in segment "core", labelled with the volume; the
// pools' state (base sizes and age, clone sizes, file system space per
// layer, limits) is gathered on scrape by CloneCollector (segment
// "clonevol"). Names follow the RFC.

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// cloneEvents are the per-profile cloned-volume counters.
type cloneEvents struct {
	refresh *prometheus.CounterVec   // volume, result, reason
	setup   *prometheus.HistogramVec // volume
}

func newCloneEvents(o Options) cloneEvents {
	return cloneEvents{
		refresh: counterVec("volume_refresh_total", "Finished runners offered to refresh a cloned volume's base (rfc GHA-032), by result "+
			"(promoted = staged as latest, skipped, failed) and reason (rule, too_large: above source.clone.maxSize; "+
			"low_space: below the free-space reserve; ref_lookup: run ref unknown).",
			pl("volume", "result", "reason")),
		setup: histVec(o, "volume_clone_seconds", "Time to create a runner's clone of the base.", []float64{.005, .01, .05, .1, .5, 1, 5}, pl("volume")),
	}
}

func (e cloneEvents) collectors() []prometheus.Collector {
	return []prometheus.Collector{e.refresh, e.setup}
}

// ClonePromotion counts one refresh outcome of a volume.
func (p *Profile) ClonePromotion(volume, result, reason string) {
	if p == nil {
		return
	}
	l := p.with("volume", volume)
	l["result"], l["reason"] = result, reason
	p.r.cloneEvents.refresh.With(l).Inc()
}

// CloneSetup observes a clone's creation time.
func (p *Profile) CloneSetup(volume string, seconds float64) {
	if p != nil {
		p.r.cloneEvents.setup.With(p.with("volume", volume)).Observe(seconds)
	}
}

// LayerStats: one file system a cloned volume can fill ("pool": the
// pool's own; "host": the host file system holding a sparse image file).
// Values < 0 are unknown and left out.
type LayerStats struct {
	Layer                   string
	Size, Free              int64
	Warn, Reserve, Slack    int64
	BelowWarn, BelowReserve bool
}

// CloneStats is one pool's state; sizes < 0 are unknown and left out,
// never reported as 0 (PROJECT.md invariant 11).
type CloneStats struct {
	Volumes                  []string // the volume names using this pool
	URI, Backend             string
	ActiveBytes, LatestBytes int64
	ActiveAgeSeconds         float64 // 0 = no active base (series left out)
	VolumeLimit, BaseLimit   int64   // 0 = unlimited (series left out)
	Clones                   map[string][2]int64
	Layers                   []LayerStats
}

// CloneCollector reports every registered pool's stats on scrape.
type CloneCollector struct {
	mu    sync.Mutex
	pools map[string]func() CloneStats

	base, age, used, free, sizeLim, cloneLim, clone, level, state *prometheus.Desc
}

// NewCloneCollector returns an empty collector (register pools with Add).
func NewCloneCollector() *CloneCollector {
	n := func(s string) string { return prometheus.BuildFQName(ns, "volume", s) }
	vl := []string{"volume", "uri"}
	ll := []string{"volume", "uri", "layer"}
	return &CloneCollector{pools: map[string]func() CloneStats{},
		base:     prometheus.NewDesc(n("base_bytes"), "Size of a cloned volume's base, by slot (active: what runners clone; latest: staged, swapped in after refresh.interval).", []string{"volume", "uri", "backend", "slot"}, nil),
		age:      prometheus.NewDesc(n("base_age_seconds"), "Age of the active base (since it became active).", vl, nil),
		used:     prometheus.NewDesc(n("fs_used_bytes"), "Used space of a file system a cloned volume can fill, by layer (pool: its own; host: the host file system holding a sparse image).", ll, nil),
		free:     prometheus.NewDesc(n("fs_free_bytes"), "Free space of a file system a cloned volume can fill, by layer.", ll, nil),
		sizeLim:  prometheus.NewDesc(n("size_limit_bytes"), "The volume's maxSize: per runner, base + its own growth. Absent = unlimited.", vl, nil),
		cloneLim: prometheus.NewDesc(n("clone_size_limit_bytes"), "source.clone.maxSize: a base never exceeds this. Absent = unlimited.", vl, nil),
		clone:    prometheus.NewDesc(n("clone_bytes"), "Per live clone: kind=own (its growth past the base), kind=total (all it references).", []string{"volume", "uri", "runner", "kind"}, nil),
		level:    prometheus.NewDesc(n("fs_level_bytes"), "Free-space thresholds per layer: level=warn (alarm), reserve (below: new runners wait, nothing promoted), slack (never handed out).", []string{"volume", "uri", "layer", "level"}, nil),
		state:    prometheus.NewDesc(n("fs_below"), "1 while a layer's free space is below a level: level=warn (alarm), reserve (runners held back).", []string{"volume", "uri", "layer", "level"}, nil),
	}
}

// Add registers a pool's stats function (one per URI).
func (c *CloneCollector) Add(uri string, f func() CloneStats) {
	c.mu.Lock()
	c.pools[uri] = f
	c.mu.Unlock()
}

// Describe implements prometheus.Collector.
func (c *CloneCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.base, c.age, c.used, c.free, c.sizeLim, c.cloneLim, c.clone, c.level, c.state} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (c *CloneCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	fs := make([]func() CloneStats, 0, len(c.pools))
	for _, f := range c.pools {
		fs = append(fs, f)
	}
	c.mu.Unlock()
	for _, f := range fs {
		s := f()
		for _, vol := range s.Volumes {
			c.emit(ch, vol, s)
		}
	}
}

func gauge(ch chan<- prometheus.Metric, d *prometheus.Desc, v float64, lv ...string) {
	ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, lv...)
}

func (c *CloneCollector) emit(ch chan<- prometheus.Metric, vol string, s CloneStats) {
	for slot, v := range map[string]int64{"active": s.ActiveBytes, "latest": s.LatestBytes} {
		if v >= 0 {
			gauge(ch, c.base, float64(v), vol, s.URI, s.Backend, slot)
		}
	}
	if s.ActiveAgeSeconds > 0 {
		gauge(ch, c.age, s.ActiveAgeSeconds, vol, s.URI)
	}
	if s.VolumeLimit > 0 {
		gauge(ch, c.sizeLim, float64(s.VolumeLimit), vol, s.URI)
	}
	if s.BaseLimit > 0 {
		gauge(ch, c.cloneLim, float64(s.BaseLimit), vol, s.URI)
	}
	for r, v := range s.Clones {
		gauge(ch, c.clone, float64(v[0]), vol, s.URI, r, "own")
		gauge(ch, c.clone, float64(v[1]), vol, s.URI, r, "total")
	}
	for _, l := range s.Layers {
		c.emitLayer(ch, vol, s.URI, l)
	}
}

func (c *CloneCollector) emitLayer(ch chan<- prometheus.Metric, vol, uri string, l LayerStats) {
	if l.Size < 0 || l.Free < 0 {
		return // unknown: left out
	}
	gauge(ch, c.used, float64(l.Size-l.Free), vol, uri, l.Layer)
	gauge(ch, c.free, float64(l.Free), vol, uri, l.Layer)
	for lvl, v := range map[string]int64{"warn": l.Warn, "reserve": l.Reserve, "slack": l.Slack} {
		gauge(ch, c.level, float64(v), vol, uri, l.Layer, lvl)
	}
	b := func(x bool) float64 {
		if x {
			return 1
		}
		return 0
	}
	gauge(ch, c.state, b(l.BelowWarn), vol, uri, l.Layer, "warn")
	gauge(ch, c.state, b(l.BelowReserve), vol, uri, l.Layer, "reserve")
}
