// Package metrics exposes runbox state in Prometheus format on /metrics.
//
// All per-profile series carry profile="<root|aux name>", scale_set="<name>"
// and driver="<CI driver>" (ProfileID; rfc GHA-017).
// A nil *Recorder is valid and records nothing (metrics disabled).
package metrics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Recorder holds all metrics. Create with New.
type Recorder struct {
	reg *prometheus.Registry // segment "core"
	segments
	runnerGauges
	runnerCounters
	jobMetrics
	admissionMetrics
	cloneEvents
	runnerImages

	opts Options

	ready atomic.Bool
}

// segments maps name -> gatherer, selected with /metrics?segments=a,b
// (default all). "core" = runner/job series, "go" = Go runtime and process.
type segments struct {
	segMu    sync.RWMutex // segments are added after Serve (runners, per_run)
	segs     map[string]prometheus.Gatherer
	segOrder []string
}

// New creates a Recorder with its own registry (plus Go and process
// collectors). opts: optional; DefaultOptions when omitted.
func New(version string, opts ...Options) *Recorder {
	o := DefaultOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	reg := prometheus.NewRegistry()
	goReg := prometheus.NewRegistry()
	goReg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	r := &Recorder{
		reg:              reg,
		segments:         segments{segs: map[string]prometheus.Gatherer{"core": reg, "go": goReg}, segOrder: []string{"core", "go"}},
		runnerGauges:     newRunnerGauges(),
		runnerCounters:   newRunnerCounters(),
		jobMetrics:       newJobMetrics(o),
		admissionMetrics: newAdmissionMetrics(o),
		cloneEvents:      newCloneEvents(o),
		runnerImages:     newRunnerImages(),
		opts:             o,
	}
	for _, c := range r.cloneEvents.collectors() {
		reg.MustRegister(c)
	}
	reg.MustRegister(r.runnerImages.imageInfo)
	for _, c := range r.admissionMetrics.collectors() {
		reg.MustRegister(c)
	}
	for _, c := range r.coreCollectors() {
		reg.MustRegister(c)
	}
	r.info.WithLabelValues(version).Set(1)
	return r
}

// coreCollectors lists the runner and job collectors of segment "core" in
// registration order.
func (r *Recorder) coreCollectors() []prometheus.Collector {
	g, c, j := &r.runnerGauges, &r.runnerCounters, &r.jobMetrics
	return []prometheus.Collector{g.info, g.globalMax, g.globalUsed, g.desired, g.runners, g.minRunners, g.maxRunners,
		g.listenerUp, g.runtimeInfo, g.dnsFirewallOK, g.queueLength, g.advertised, c.configReloads, c.started, c.removed, c.removeFails, g.pendingRemove, c.startFailures, j.jobsStarted, j.jobsCompleted, j.acquired, c.capDeferred,
		j.volAttach, j.volAttachTime, j.earlyAttach, c.restarts, j.startup, j.jobDuration, j.queueWait, j.prepPhase, j.prepTotal}
}

// AddSegment registers an extra metrics segment (e.g. "registry_cache",
// "runners"). Safe while serving; /readyz turns ready only after all
// segments are in (SetReady), so scrapers should gate on it.
func (r *Recorder) AddSegment(name string, g prometheus.Gatherer) {
	if r == nil {
		return
	}
	r.segMu.Lock()
	defer r.segMu.Unlock()
	r.segs[name] = g
	r.segOrder = append(r.segOrder, name)
}

// Segments returns the registered segment names in order.
func (r *Recorder) Segments() []string {
	r.segMu.RLock()
	defer r.segMu.RUnlock()
	return append([]string{}, r.segOrder...)
}

// gatherer returns the gatherers for a ?segments= value ("" = all).
func (r *Recorder) gatherer(q string) (prometheus.Gatherers, error) {
	r.segMu.RLock()
	defer r.segMu.RUnlock()
	if q == "" {
		out := make(prometheus.Gatherers, 0, len(r.segOrder))
		for _, n := range r.segOrder {
			out = append(out, r.segs[n])
		}
		return out, nil
	}
	var out prometheus.Gatherers
	for _, n := range strings.Split(q, ",") {
		n = strings.TrimSpace(n)
		g, ok := r.segs[n]
		if !ok {
			return nil, fmt.Errorf("unknown segment %q (have %s)", n, strings.Join(r.segOrder, ","))
		}
		out = append(out, g)
	}
	return out, nil
}

// Handler serves /metrics[?segments=core,go,registry_cache,runners], /healthz
// (process alive) and /readyz (all profiles passed preflight).
func (r *Recorder) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, req *http.Request) {
		g, err := r.gatherer(req.URL.Query().Get("segments"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// OpenMetrics (only format with exemplars) when the scraper asks for
		// it; protobuf (native histograms) is negotiated by promhttp anyway.
		promhttp.HandlerFor(r.opts.withLegacy(g), promhttp.HandlerOpts{EnableOpenMetrics: r.opts.Exemplars}).ServeHTTP(w, req)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !r.ready.Load() {
			http.Error(w, "not ready\n", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

// Serve listens on addr until ctx ends. Returns the bound address (for :0).
func (r *Recorder) Serve(ctx context.Context, addr string, log *slog.Logger) (string, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	srv := &http.Server{Handler: r.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("metrics server", "err", err)
		}
	}()
	return ln.Addr().String(), nil
}

// SetReady marks all profiles as having passed preflight.
func (r *Recorder) SetReady() {
	if r != nil {
		r.ready.Store(true)
	}
}

// SetGlobalMax records the server-wide cap.
// ConfigReload counts one config reload attempt by result (rfc GHA-029).
func (r *Recorder) ConfigReload(result string) {
	if r != nil {
		r.configReloads.WithLabelValues(result).Inc()
	}
}

func (r *Recorder) SetGlobalMax(n int) {
	if r != nil {
		r.globalMax.Set(float64(n))
	}
}

// SetDNSFirewallOK records the DNS forwarder firewall check (rfc GHA-018).
func (r *Recorder) SetDNSFirewallOK(ok bool) {
	if r == nil {
		return
	}
	v := 0.0
	if ok {
		v = 1
	}
	r.dnsFirewallOK.WithLabelValues().Set(v)
}

// SetGlobalUsed records runners counted against the cap.
func (r *Recorder) SetGlobalUsed(n int) {
	if r != nil {
		r.globalUsed.Set(float64(n))
	}
}

// Profile returns a recorder bound to one profile (nil-safe).
func (r *Recorder) Profile(id ProfileID) *Profile {
	if r == nil {
		return nil
	}
	return &Profile{r: r, l: id.labels()}
}

// Profile records metrics for one profile. A nil *Profile records nothing.
type Profile struct {
	r *Recorder
	l prometheus.Labels
}

func (p *Profile) with(k, v string) prometheus.Labels {
	out := prometheus.Labels{k: v}
	for a, b := range p.l {
		out[a] = b
	}
	return out
}

// Limits records configured min/max.
func (p *Profile) Limits(min, max int) {
	if p == nil {
		return
	}
	p.r.minRunners.With(p.l).Set(float64(min))
	p.r.maxRunners.With(p.l).Set(float64(max))
}

// Runtime records the profile's runner runtime and confinement.
func (p *Profile) Runtime(runtime, confinement string) {
	if p == nil {
		return
	}
	l := p.with("runtime", runtime)
	l["confinement"] = confinement
	p.r.runtimeInfo.With(l).Set(1)
}

// ListenerUp records whether the GitHub session is active.
func (p *Profile) ListenerUp(up bool) {
	if p == nil {
		return
	}
	v := 0.0
	if up {
		v = 1
	}
	p.r.listenerUp.With(p.l).Set(v)
}

// Restarted counts a profile restart.
func (p *Profile) Restarted() {
	if p != nil {
		p.r.restarts.With(p.l).Inc()
	}
}

// State records current runner counts and target.
func (p *Profile) State(desired, idle, busy int) {
	if p == nil {
		return
	}
	p.r.desired.With(p.l).Set(float64(desired))
	p.r.runners.With(p.with("state", "idle")).Set(float64(idle))
	p.r.runners.With(p.with("state", "busy")).Set(float64(busy))
}

// queueReasons are every reason label of queue_length, so each publish can
// zero the ones that don't apply (no stale non-zero series).
var queueReasons = []string{"slots", "cpus", "memory", "disk", "memAvailable", "reserved", "space"}

// QueueLength sets the waiting-job count for one reason and zeroes the
// others, so only the current blocker shows a non-zero value (rfc GHA-035).
// reason "" or n <= 0 zeroes them all.
func (p *Profile) QueueLength(n int, reason string) {
	if p == nil {
		return
	}
	for _, r := range queueReasons {
		v := 0.0
		if n > 0 && r == reason {
			v = float64(n)
		}
		p.r.queueLength.With(p.with("reason", r)).Set(v)
	}
}

// VolumeAttachTime records a per-job volume attach latency for one phase
// ("scheduled" or "mount") (rfc GHA-035).
func (p *Profile) VolumeAttachTime(kind, phase string, d time.Duration) {
	if p == nil {
		return
	}
	l := p.with("kind", kind)
	l["phase"] = phase
	p.r.volAttachTime.With(l).Observe(d.Seconds())
}

// RunnerStarted counts a started runner container.
func (p *Profile) RunnerStarted() {
	if p != nil {
		p.r.started.With(p.l).Inc()
	}
}

// RunnerStartFailed counts a failed start.
func (p *Profile) RunnerStartFailed() {
	if p != nil {
		p.r.startFailures.With(p.l).Inc()
	}
}

// RemoveFailed counts one failed removal attempt.
func (p *Profile) RemoveFailed() {
	if p == nil {
		return
	}
	p.r.removeFails.With(p.l).Inc()
}

// PendingRemoval records how many runners wait for a retried removal.
func (p *Profile) PendingRemoval(n int) {
	if p == nil {
		return
	}
	p.r.pendingRemove.With(p.l).Set(float64(n))
}

// RunnerRemoved counts a removal by reason.
func (p *Profile) RunnerRemoved(reason string) {
	if p != nil {
		p.r.removed.With(p.with("reason", reason)).Inc()
	}
}

// JobsAcquired counts acquired jobs.
func (p *Profile) JobsAcquired(n int) {
	if p != nil {
		p.r.acquired.With(p.l).Add(float64(n))
	}
}

// CapDeferred counts a start deferred by the global cap.
func (p *Profile) CapDeferred() {
	if p != nil {
		p.r.capDeferred.With(p.l).Inc()
	}
}

// JobStarted records a job start; startup is container start -> job start.
// Prep records one runner's prep phases and total (seconds).
func (p *Profile) Prep(phases map[string]time.Duration, total time.Duration, run Run) {
	if p == nil {
		return
	}
	for name, d := range phases {
		p.r.opts.observe(p.r.prepPhase.With(withLabel(p.l, "phase", name)), d.Seconds(), run)
	}
	if total > 0 {
		p.r.opts.observe(p.r.prepTotal.With(p.l), total.Seconds(), run)
	}
}

func withLabel(l prometheus.Labels, k, v string) prometheus.Labels {
	out := prometheus.Labels{k: v}
	for a, b := range l {
		out[a] = b
	}
	return out
}

func (p *Profile) JobStarted(startup, queued time.Duration, run Run) {
	if p == nil {
		return
	}
	p.r.jobsStarted.With(p.l).Inc()
	if startup > 0 {
		p.r.opts.observe(p.r.startup.With(p.l), startup.Seconds(), run)
	}
	if queued > 0 {
		p.r.opts.observe(p.r.queueWait.With(p.l), queued.Seconds(), run)
	}
}

// JobCompleted records a completed job and its duration (0 = unknown).
func (p *Profile) JobCompleted(result string, d time.Duration, run Run) {
	if p == nil {
		return
	}
	if result == "" {
		result = "unknown"
	}
	p.r.jobsCompleted.With(p.with("result", result)).Inc()
	if d > 0 {
		p.r.opts.observe(p.r.jobDuration.With(p.l), d.Seconds(), run)
	}
}

// EarlyAttach counts one early repo-volume attach outcome (rfc GHA-038).
// AdvertisedCapacity records the capacity reported to the CI system (rfc GHA-041).
func (p *Profile) AdvertisedCapacity(n int) {
	if p == nil {
		return
	}
	p.r.advertised.With(p.l).Set(float64(n))
}

func (p *Profile) EarlyAttach(result string) {
	if p == nil {
		return
	}
	p.r.earlyAttach.With(p.with("result", result)).Inc()
}

// VolumeAttach records a per-job volume attachment.
func (p *Profile) VolumeAttach(kind string, ok bool) {
	if p == nil {
		return
	}
	res := "ok"
	if !ok {
		res = "error"
	}
	l := p.with("kind", kind)
	l["result"] = res
	p.r.volAttach.With(l).Inc()
}

// AdmissionDeferred counts a start deferred for lack of room (rfc GHA-011).
func (p *Profile) AdmissionDeferred(resource string) {
	if p != nil {
		p.r.admDeferred.With(p.with("resource", resource)).Inc()
	}
}

// AdmissionOverdue counts a wait that exceeded maxWait.
func (p *Profile) AdmissionOverdue() {
	if p != nil {
		p.r.admOverdue.With(p.l).Inc()
	}
}

// AdmissionWait records how long a profile waited for room.
func (p *Profile) AdmissionWait(d time.Duration) {
	if p != nil {
		p.r.admWait.With(p.l).Observe(d.Seconds())
	}
}

// Capacity is an amount of host resources (cpus in cores, memory and disk
// in MiB).
type Capacity struct {
	CPUs     float64
	MemoryMB int64
	DiskMB   int64
}

// SetHostCapacity exports allocatable and booked (cpus cores, memory/disk MiB in, bytes out).
func (r *Recorder) SetHostCapacity(allocatable, booked Capacity) {
	if r == nil {
		return
	}
	setCapacity(r.allocatable, allocatable)
	setCapacity(r.booked, booked)
}

// setCapacity sets the cpus, memory and disk series of g (MiB -> bytes).
func setCapacity(g *prometheus.GaugeVec, c Capacity) {
	g.WithLabelValues("cpus").Set(c.CPUs)
	g.WithLabelValues("memory").Set(float64(c.MemoryMB) * (1 << 20))
	g.WithLabelValues("disk").Set(float64(c.DiskMB) * (1 << 20))
}
