package metrics

import "github.com/prometheus/client_golang/prometheus"

// profileLabels are the labels of every per-profile series, in the order of
// ProfileID.values.
var profileLabels = []string{"profile", "scale_set", "driver"}

// ProfileID identifies the runner config (profile) behind per-profile
// series: its name in metrics ("root" for the root config, rfc GHA-017),
// its scale set and its CI driver.
type ProfileID struct {
	Profile, ScaleSet, Driver string
}

// values returns the label values in profileLabels order, plus extra.
func (id ProfileID) values(extra ...string) []string {
	return append([]string{id.Profile, id.ScaleSet, id.Driver}, extra...)
}

// labels returns the profile labels as a label map.
func (id ProfileID) labels() prometheus.Labels {
	return prometheus.Labels{"profile": id.Profile, "scale_set": id.ScaleSet, "driver": id.Driver}
}

// durBuckets are the buckets of the long (job-scale) duration histograms.
var durBuckets = []float64{5, 15, 30, 60, 120, 300, 600, 1200, 1800, 3600, 7200, 14400}

// prepBuckets are the buckets of the runner prep histograms.
var prepBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 8, 13, 20, 30, 45, 60, 90, 120, 180, 300}

// pl returns the profile labels plus extra (a fresh slice).
func pl(extra ...string) []string {
	return append(append([]string{}, profileLabels...), extra...)
}

func gaugeVec(name, help string, labels []string) *prometheus.GaugeVec {
	return prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Name: name, Help: help}, labels)
}

func counterVec(name, help string, labels []string) *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: name, Help: help}, labels)
}

func histVec(o Options, name, help string, buckets []float64, labels []string) *prometheus.HistogramVec {
	return prometheus.NewHistogramVec(o.histOpts(prometheus.HistogramOpts{Namespace: ns, Name: name, Help: help, Buckets: buckets}), labels)
}

// runnerGauges are the build info, cap and runner count gauges.
type runnerGauges struct {
	info          *prometheus.GaugeVec
	globalMax     prometheus.Gauge
	globalUsed    prometheus.Gauge
	desired       *prometheus.GaugeVec
	runners       *prometheus.GaugeVec // state=idle|busy
	minRunners    *prometheus.GaugeVec
	maxRunners    *prometheus.GaugeVec
	listenerUp    *prometheus.GaugeVec
	runtimeInfo   *prometheus.GaugeVec // rfc GHA-017: runtime, confinement
	pendingRemove *prometheus.GaugeVec
	dnsFirewallOK *prometheus.GaugeVec // rfc GHA-018 drift check (no labels; absent until checked)
	queueLength   *prometheus.GaugeVec // rfc GHA-035: waiting jobs by reason
	advertised    *prometheus.GaugeVec // rfc GHA-041: capacity reported to the CI system
}

func newRunnerGauges() runnerGauges {
	return runnerGauges{
		info:       gaugeVec("build_info", "Build info (value is always 1).", []string{"version"}),
		globalMax:  prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Name: "global_max_runners", Help: "Server-wide runner cap (root maxRunners)."}),
		globalUsed: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Name: "global_runners", Help: "Runner containers counted against the server-wide cap."}),
		desired:    gaugeVec("desired_runners", "Target runner count: min(maxRunners, minRunners + assigned jobs).", pl()),
		runners:    gaugeVec("runners", "Runner containers by state.", pl("state")),
		minRunners: gaugeVec("min_runners", "Configured minRunners.", pl()),
		maxRunners: gaugeVec("max_runners", "Configured maxRunners.", pl()),
		listenerUp: gaugeVec("listener_up", "1 while the profile's GitHub message session is active.", pl()),
		runtimeInfo: gaugeVec("runtime_info", "1 per profile: its runner runtime and how its jobs are confined from the host "+
			"(userns: user namespace, root inside is not root outside; container: namespaces, no host devices, read-only /sys, "+
			"a job can deliberately escape; sandbox: host runner in a copy-on-write sandbox; vm: own kernel). rfc GHA-017.", pl("runtime", "confinement")),
		pendingRemove: gaugeVec("runners_pending_removal", "Runners whose container removal failed and is being retried.", pl()),
		dnsFirewallOK: gaugeVec("dns_firewall_ok", "1 while the runner firewall lets runners reach the DNS forwarder (checked every dns.checkInterval; 0: another daemon on the runner network rewrote it, rfc GHA-015). Absent while unchecked.", nil),
		queueLength:   gaugeVec("queue_length", "Jobs assigned to this profile that have no runner yet (target minus current runners), by why they wait: slots (maxRunners reached), cpus/memory/disk/memAvailable (the runner's min didn't fit, rfc GHA-011), reserved (room kept for a higher-priority profile). 0 for reasons that don't apply. rfc GHA-035.", pl("reason")),
		advertised:    gaugeVec("advertised_capacity", "Jobs this profile tells the CI system it can take, sent on every poll. With runner.resources.advertise: admittable, its runners plus how many more of its min fit on the host now (rfc GHA-041); otherwise absent (maxRunners is sent).", pl()),
	}
}

// runnerCounters count runner lifecycle events.
type runnerCounters struct {
	started       *prometheus.CounterVec
	removed       *prometheus.CounterVec // reason
	startFailures *prometheus.CounterVec
	removeFails   *prometheus.CounterVec
	capDeferred   *prometheus.CounterVec
	restarts      *prometheus.CounterVec
	configReloads *prometheus.CounterVec // result (rfc GHA-029; daemon-wide, no profile labels)
}

func newRunnerCounters() runnerCounters {
	return runnerCounters{
		started:       counterVec("runners_started_total", "Runner containers started.", pl()),
		removed:       counterVec("runners_removed_total", "Runner containers removed, by reason.", pl("reason")),
		removeFails:   counterVec("runner_remove_failures_total", "Failed attempts to remove a runner container (retried; the runner keeps its capacity slot).", pl()),
		startFailures: counterVec("runner_start_failures_total", "Failed runner starts (JIT config, volume slot or container start).", pl()),
		capDeferred:   counterVec("global_cap_deferrals_total", "Runner starts deferred because the server-wide cap was reached.", pl()),
		restarts:      counterVec("profile_restarts_total", "Profile listener restarts after errors.", pl()),
		configReloads: counterVec("config_reloads_total", "Config reload attempts by result: unchanged, applied, invalid (does not resolve; the current config stays), error (fetch failed; the current config stays) (rfc GHA-029).", []string{"result"}),
	}
}

// jobMetrics are the job counters and the job/prep timing histograms.
type jobMetrics struct {
	jobsStarted   *prometheus.CounterVec
	jobsCompleted *prometheus.CounterVec // result
	acquired      *prometheus.CounterVec
	volAttach     *prometheus.CounterVec   // kind, result=ok|error
	volAttachTime *prometheus.HistogramVec // kind, phase=scheduled|mount (rfc GHA-035)|claimed (GHA-038)
	earlyAttach   *prometheus.CounterVec   // result (rfc GHA-038)
	startup       *prometheus.HistogramVec // container start -> job started
	jobDuration   *prometheus.HistogramVec // job started -> completed
	queueWait     *prometheus.HistogramVec // job queued -> runner assigned (GitHub timestamps)
	prepPhase     *prometheus.HistogramVec // per prep phase (register, prepare, container, boot, ...)
	prepTotal     *prometheus.HistogramVec // decision to start a runner -> job's first step can run
}

func newJobMetrics(o Options) jobMetrics {
	return jobMetrics{
		jobsStarted:   counterVec("jobs_started_total", "Jobs started on this profile's runners.", pl()),
		jobsCompleted: counterVec("jobs_completed_total", "Jobs completed, by GitHub result.", pl("result")),
		acquired:      counterVec("jobs_acquired_total", "Jobs acquired from GitHub.", pl()),
		volAttach:     counterVec("volume_attach_total", "Per-job volume attachments, by kind and result.", pl("kind", "result")),
		volAttachTime: histVec(o, "volume_attach_seconds", "Per-job volume attach latency, by kind and phase: scheduled (job reported started until the attach runs; shows event-loop queueing), mount (the attach's mount syscalls; rfc GHA-035) and claimed (the job-started hook's claim until the repo volume was attached on it; rfc GHA-038).", prepBuckets, pl("kind", "phase")),
		earlyAttach:   counterVec("volume_early_attach_total", "Per-job volumes attached on the job's own claim before the CI system's start message (rfc GHA-038), by result: attached, confirmed (the start message agreed), mismatch (it did not: runner killed), expired (no start message in time: runner killed), no_offer (the claim matched no job of this pool: waited for the start message).", pl("result")),
		startup:       histVec(o, "runner_startup_seconds", "Runner container start until its job started.", durBuckets, pl()),
		jobDuration:   histVec(o, "job_duration_seconds", "Job started until completed.", durBuckets, pl()),
		prepPhase: histVec(o, "runner_prep_phase_seconds",
			"Job wait, per phase (sequential, add up to runner_prep_seconds): queue (GitHub), dispatch (GitHub message to the daemon, incl. waiting for a free slot), register, prepare, container (runbox), boot, config, dockerd (runner image), runner_session (runner login + GitHub assignment), job_fetch (job download), volumes (per-job volumes). Warm runners skip register..dockerd.",
			prepBuckets, pl("phase")),
		prepTotal: histVec(o, "runner_prep_seconds",
			"Job handed to this scale set by GitHub (or queued, when GitHub reports it) until its first step can run: the sum of the prep phases.", prepBuckets, pl()),
		queueWait: histVec(o, "job_queue_seconds", "Job queued until a runner was assigned (GitHub timestamps).", durBuckets, pl()),
	}
}

// admissionMetrics are the resource admission series (rfc GHA-011).
type admissionMetrics struct {
	admDeferred *prometheus.CounterVec   // resource
	admOverdue  *prometheus.CounterVec   // waits beyond maxWait
	admWait     *prometheus.HistogramVec // first deferral -> got room
	allocatable *prometheus.GaugeVec     // resource
	booked      *prometheus.GaugeVec     // resource
}

func newAdmissionMetrics(o Options) admissionMetrics {
	return admissionMetrics{
		admDeferred: counterVec("admission_deferred_total", "Runner starts deferred because the runner's min didn't fit (rfc GHA-011), by resource: cpus, memory, disk, memAvailable, or reserved (room kept for a waiting profile).", pl("resource")),
		admOverdue:  counterVec("admission_overdue_total", "Waits for room that exceeded runner.resources.maxWait.", pl()),
		admWait:     histVec(o, "admission_wait_seconds", "Time a profile waited for room for its runner's min (first deferral until a runner got it).", durBuckets, pl()),
		allocatable: gaugeVec("host_allocatable", "What runner mins may book: host.capacity - host.reserve (cpus in cores, memory/disk in bytes).", []string{"resource"}),
		booked:      gaugeVec("host_booked", "Sum of the mins of all runners (all profiles).", []string{"resource"}),
	}
}

// collectors lists the admission collectors in registration order.
func (a *admissionMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{a.admDeferred, a.admOverdue, a.admWait, a.allocatable, a.booked}
}
