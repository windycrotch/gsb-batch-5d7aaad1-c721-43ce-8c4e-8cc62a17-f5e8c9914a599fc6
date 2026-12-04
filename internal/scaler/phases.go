package scaler

import (
	"bufio"
	"io"
	"strconv"
	"strings"
	"time"
)

// Prep phases: from "a job is queued" to "the job's first step can run",
// sequential and non-overlapping along the critical path. GitHub's
// timestamps are its clock; daemon and container share the host clock.
//
//	queue          GitHub: job queued -> handed to this scale set (GitHub
//	               currently leaves queueTime empty in scale set messages,
//	               so this is usually absent)
//	dispatch       GitHub -> daemon: scale set got the job -> daemon starts a
//	               runner for it (message delivery; includes waiting for a
//	               free slot when maxRunners is reached)
//	admission      runbox: waiting for room for the runner's min
//	               (rfc GHA-011; absent when there was room right away)
//	register       runbox: JIT registration at GitHub (API call)
//	prepare        runbox: volume slots, disk image, registry cache token
//	container      runbox: docker create + start (Sysbox)
//	boot           runner image: container start -> entrypoint running
//	config         runner image: iptables backend, daemon.json, registry config
//	dockerd        runner image: private dockerd start -> ready
//	runner_start   runner image: dockerd ready -> runner process launched
//	runner_session runner + GitHub: runner process start -> GitHub assigned
//	               it the job (listener login, session, assignment)
//	job_fetch      runner + GitHub: assigned -> job downloaded, hook runs
//	volumes        job-started hook: waiting for per-job volumes
//
// Exported as runbox_runner_prep_phase_seconds{phase}; the job's wait
// (queued, or else handed to the scale set -> first step) as
// runbox_runner_prep_seconds. register+prepare+container is
// runbox's own work; dispatch is GitHub's message latency plus any
// slot wait. A runner that was already up when the job came (minRunners)
// has no register..dockerd phases on the critical path; those are skipped.
var PrepPhases = []string{"queue", "dispatch", "admission", "register", "prepare", "container", "boot", "config", "dockerd", "runner_start", "runner_session", "job_fetch", "volumes"}

// Phases is one runner's prep timeline (all times absolute), grouped by
// whose clock wrote it (embedded: fields read as p.Decided, p.JobHook, ...).
type Phases struct {
	DaemonMarks
	ContainerMarks
	CIMarks
}

// DaemonMarks: the daemon's own steps.
type DaemonMarks struct {
	Decided time.Time // scaler decided to start this runner
	// WaitedFrom: the profile started waiting for room for its min (rfc
	// GHA-011); zero = got room right away. admission = WaitedFrom -> Decided.
	WaitedFrom                    time.Time
	Registered, Prepared, Started time.Time
	JobStarted                    time.Time // CI system reported the job as started (daemon clock)
}

// ContainerMarks: written by the runner image (zero if it doesn't).
type ContainerMarks struct {
	Entrypoint, Config, DockerdStart, DockerdReady, RunnerStart, JobHook, JobReady time.Time
}

// CIMarks: the CI system's own timestamps (its clock): queued, handed to
// the pool, assigned to this runner.
type CIMarks struct {
	Queued, PoolAssigned, RunnerAssigned time.Time
}

// ParseContainerPhases reads "<phase> <unix seconds>" lines.
func ParseContainerPhases(r io.Reader, p *Phases) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 {
			continue
		}
		sec, err := strconv.ParseFloat(f[1], 64)
		field, known := containerMarks[f[0]]
		if err != nil || sec <= 0 || !known {
			continue
		}
		if dst := field(p); dst.IsZero() || !firstWins[f[0]] {
			*dst = time.Unix(0, int64(sec*1e9))
		}
	}
}

// containerMarks maps a mark written by the runner image to its field (a new
// mark = one entry here).
var containerMarks = map[string]func(*Phases) *time.Time{
	"entrypoint":    func(p *Phases) *time.Time { return &p.Entrypoint },
	"config":        func(p *Phases) *time.Time { return &p.Config },
	"dockerd_start": func(p *Phases) *time.Time { return &p.DockerdStart },
	"dockerd_ready": func(p *Phases) *time.Time { return &p.DockerdReady },
	"runner_start":  func(p *Phases) *time.Time { return &p.RunnerStart },
	"job_hook":      func(p *Phases) *time.Time { return &p.JobHook },
	"job_ready":     func(p *Phases) *time.Time { return &p.JobReady },
}

// firstWins: marks the hook may write again (later jobs' hooks) keep the
// first value.
var firstWins = map[string]bool{"job_hook": true, "job_ready": true}

// Durations returns the phases that can be computed (missing or
// out-of-order ends skipped) and the total wait: queued -> first step.
func (p Phases) Durations() (map[string]time.Duration, time.Duration) {
	out := map[string]time.Duration{}
	jobArrived := firstSet(p.JobHook, p.JobStarted) // first in-container sign of the job
	for _, sp := range p.spans(jobArrived) {
		if a, b := sp.from, sp.to; !a.IsZero() && !b.IsZero() && !b.Before(a) {
			out[sp.name] = b.Sub(a)
		}
	}
	start := firstSet(p.Queued, p.PoolAssigned, p.Decided)
	end := firstSet(p.JobReady, jobArrived)
	var total time.Duration
	if !start.IsZero() && !end.IsZero() && end.After(start) {
		total = end.Sub(start)
	}
	return out, total
}

type span struct {
	name     string
	from, to time.Time
}

// spans lists the phases in order. A warm runner (up before the job came)
// has no start-up phases on the critical path.
func (p Phases) spans(jobArrived time.Time) []span {
	out := []span{{"queue", p.Queued, p.PoolAssigned}}
	warm := !p.PoolAssigned.IsZero() && !p.Started.IsZero() && p.Started.Before(p.PoolAssigned)
	if warm {
		out = append(out, span{"runner_session", p.PoolAssigned, p.RunnerAssigned})
	} else {
		out = append(out, p.dispatchSpans()...)
		out = append(out,
			span{"register", p.Decided, p.Registered},
			span{"prepare", p.Registered, p.Prepared},
			span{"container", p.Prepared, p.Started},
			span{"boot", p.Started, p.Entrypoint},
			span{"config", p.Entrypoint, p.DockerdStart},
			span{"dockerd", p.DockerdStart, p.DockerdReady},
			span{"runner_start", p.DockerdReady, p.RunnerStart},
			span{"runner_session", p.RunnerStart, p.RunnerAssigned})
	}
	return append(out, span{"job_fetch", p.RunnerAssigned, jobArrived}, span{"volumes", p.JobHook, p.JobReady})
}

// dispatchSpans: handed to the pool -> decision, split by the wait for room.
func (p Phases) dispatchSpans() []span {
	if !p.WaitedFrom.IsZero() && !p.WaitedFrom.Before(p.PoolAssigned) {
		return []span{{"dispatch", p.PoolAssigned, p.WaitedFrom}, {"admission", p.WaitedFrom, p.Decided}}
	}
	return []span{{"dispatch", p.PoolAssigned, p.Decided}}
}

func firstSet(ts ...time.Time) time.Time {
	for _, t := range ts {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

// Summary renders the phases in order for a log line ("register=0.21s ...").
func (p Phases) Summary() string {
	d, total := p.Durations()
	var parts []string
	for _, n := range PrepPhases {
		if v, ok := d[n]; ok {
			parts = append(parts, n+"="+strconv.FormatFloat(v.Seconds(), 'f', 2, 64)+"s")
		}
	}
	return strings.Join(parts, " ") + " total=" + strconv.FormatFloat(total.Seconds(), 'f', 2, 64) + "s"
}
