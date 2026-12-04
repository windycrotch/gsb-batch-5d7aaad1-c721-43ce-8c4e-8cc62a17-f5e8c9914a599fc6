package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/resources"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/scaler"
)

// resMetrics wires per-runner resource metrics (rfc GHA-008) into the
// daemon: one collector for all profiles, segment "runners".
type resMetrics struct {
	c   *metrics.RunnerCollector
	mu  sync.Mutex
	pid map[string]int // container -> init pid (stable for a container's life)
}

// newResMetrics returns nil where cgroup v2 isn't available (non-Linux).
// perRun (rfc GHA-013) is only used when enabled.
func newResMetrics(rec *metrics.Recorder, rt runtime.Backend, mc config.MetricsConfig, log *slog.Logger) *resMetrics {
	perRun := mc.PerRun
	if rec == nil {
		return nil
	}
	if _, err := os.Stat(cgroupV2Probe); goruntime.GOOS != "linux" || err != nil {
		if mc.RunLabels || mc.PerRun.Enabled {
			log.Warn("metrics.runLabels / metrics.perRun need per-runner metrics (Linux, cgroup v2); ignored here", "os", goruntime.GOOS)
		}
		return nil
	}
	m := &resMetrics{pid: map[string]int{}}
	m.c = metrics.NewRunnerCollector(cgroupReader, m.lookupPid(rt), runnerDiskDirs, metricsOptions(mc))
	m.c.SetLogger(log.Info)
	m.c.EnableNested(runnerDockerDir)
	if perRun.Enabled {
		path := filepath.Join(stateDir(), "per-run-metrics.json")
		pr := metrics.NewPerRun(perRun.TTL.Duration, perRun.MaxRuns, path, log.Warn)
		m.c.EnablePerRun(pr)
		preg := prometheus.NewRegistry()
		preg.MustRegister(pr)
		rec.AddSegment("per_run", preg)
		log.Info("per-run metrics enabled", "ttl", perRun.TTL.Duration, "maxRuns", perRun.MaxRuns, "state", path)
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(m.c)
	rec.AddSegment("runners", reg)
	return m
}

// lookupPid resolves a runner's init pid through the backend's PidSource
// (host-kernel backends); backends without one have no pid-based metrics.
func (m *resMetrics) lookupPid(rt runtime.Backend) func(context.Context, string) (int, error) {
	ps, ok := rt.(runtime.PidSource)
	if !ok {
		return func(context.Context, string) (int, error) {
			return 0, errors.New("runtime " + rt.Name() + " has no host pids")
		}
	}
	return func(ctx context.Context, id string) (int, error) {
		m.mu.Lock()
		p, ok := m.pid[id]
		m.mu.Unlock()
		if ok {
			return p, nil
		}
		p, err := ps.Pid(ctx, runtime.Handle{Backend: rt.Name(), ID: id})
		if err == nil && p > 0 {
			m.mu.Lock()
			m.pid[id] = p
			m.mu.Unlock()
		}
		return p, err
	}
}

// track adds a profile's scaler.
func (m *resMetrics) track(id metrics.ProfileID, sc *scaler.Scaler) (untrack func()) {
	if m == nil {
		return func() {}
	}
	src := scalerSource{id: id, sc: sc}
	m.c.Add(src)
	return func() { m.c.Remove(src) }
}

// beforeRemove records the per-job summary and forgets the cached pid.
func (m *resMetrics) beforeRemove(id metrics.ProfileID) scaler.RetireHook {
	if m == nil {
		return nil
	}
	return func(r scaler.RunnerInfo) {
		m.c.Finish(id, snapshot(r))
		m.mu.Lock()
		delete(m.pid, r.Container)
		m.mu.Unlock()
	}
}

// diskLoop refreshes disk usage every 60s and nested containers every 5s.
func (m *resMetrics) diskLoop(ctx context.Context) {
	if m == nil {
		return
	}
	disk := time.NewTicker(60 * time.Second)
	defer disk.Stop()
	nested := time.NewTicker(5 * time.Second)
	defer nested.Stop()
	m.c.RefreshDisk()
	for {
		select {
		case <-ctx.Done():
			return
		case <-disk.C:
			m.c.RefreshDisk()
		case <-nested.C:
			m.c.RefreshNested()
		}
	}
}

type scalerSource struct {
	id metrics.ProfileID
	sc *scaler.Scaler
}

func (s scalerSource) Profile() metrics.ProfileID { return s.id }

// metricsID is a profile's identity in metrics (rfc GHA-017): its metrics
// name ("root" for the root config), scale set and CI driver.
func metricsID(p config.Profile) metrics.ProfileID {
	return metrics.ProfileID{Profile: p.MetricsName(), ScaleSet: p.Config.Name, Driver: p.Driver}
}
func (s scalerSource) RunnerSnapshots() []metrics.RunnerSnapshot {
	rs := s.sc.Runners()
	out := make([]metrics.RunnerSnapshot, 0, len(rs))
	for _, r := range rs {
		out = append(out, snapshot(r))
	}
	return out
}

func snapshot(r scaler.RunnerInfo) metrics.RunnerSnapshot {
	return metrics.RunnerSnapshot{Name: r.Name, Container: r.Container, Repo: r.Job.Repo, Workflow: r.Job.Workflow, Job: r.Job.Job, RunID: r.Job.RunID,
		WorkflowRunID: r.Job.WorkflowRunID, Event: r.Job.Event, Image: r.Image.Ref, ImageVersion: r.Image.Version}
}

var reUpper = regexp.MustCompile(`upperdir=([^,]+)`)

// runnerDockerDir is the runner's private Docker data on the host: Sysbox's
// per-container dir, else its disk image (runner.resources.max.diskMB) or
// its volume (runc).
func runnerDockerDir(id string) string {
	for _, d := range runnerDiskDirs(id) {
		if d.Mount == "/var/lib/docker" {
			return d.Path
		}
	}
	return ""
}

// runnerDiskDirs: the container's writable layer (overlay upperdir of its
// root, from the init process's mountinfo) and Sysbox's per-container
// /var/lib/docker (the runner's own images and containers).
func runnerDiskDirs(id string) []metrics.DiskDir {
	var out []metrics.DiskDir
	if d := filepath.Join(sysboxDockerRoot, id); dirExists(d) {
		out = append(out, metrics.DiskDir{Mount: "/var/lib/docker", Path: d})
	} else if d := mountSourceOf(id, "/var/lib/docker"); d != "" {
		// runner.resources.max.diskMB: /var/lib/docker is a bind of <disk image>/docker
		out = append(out, metrics.DiskDir{Mount: "/var/lib/docker", Path: d})
	}
	if up := upperDir(id); up != "" {
		out = append(out, metrics.DiskDir{Mount: "/", Path: up})
	}
	return out
}

func dirExists(p string) bool { st, err := os.Stat(p); return err == nil && st.IsDir() }

// upperDir finds the root overlay upperdir via the container's cgroup procs.
func upperDir(id string) string {
	cg := cgroupReader.CgroupDir(id) // system.slice or a runner slice
	b, err := os.ReadFile(filepath.Join(cg, "init.scope", "cgroup.procs"))
	if err != nil {
		b, err = os.ReadFile(filepath.Join(cg, "cgroup.procs"))
	}
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	pid, err := strconv.Atoi(first)
	if err != nil {
		return ""
	}
	mi, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "mountinfo"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(mi), "\n") {
		f := strings.Fields(line)
		if len(f) > 4 && f[4] == "/" && strings.Contains(line, " overlay ") {
			if m := reUpper.FindStringSubmatch(line); m != nil {
				return m[1]
			}
		}
	}
	return ""
}

// mountSourceOf returns the host directory mounted at target inside a
// runner container, from the container's Docker config on the host
// (config.v2.json MountPoints): a bind's source, or a local volume's data
// dir (runc runners' /var/lib/docker volume, rfc GHA-017); "" if none.
func mountSourceOf(id, target string) string {
	b, err := os.ReadFile(filepath.Join(dockerContainersRoot, id, "config.v2.json"))
	if err != nil {
		return ""
	}
	var c struct {
		MountPoints map[string]struct{ Source, Destination, Type, Name, Driver string }
	}
	if json.Unmarshal(b, &c) != nil {
		return ""
	}
	for _, m := range c.MountPoints {
		if m.Destination != target {
			continue
		}
		if dirExists(m.Source) {
			return m.Source
		}
		if v := filepath.Join(dockerVolumesRoot, m.Name, "_data"); m.Type == "volume" && m.Name != "" && (m.Driver == "" || m.Driver == "local") && dirExists(v) {
			return v
		}
	}
	return ""
}

// metricsOptions maps the metrics.* switches (rfc GHA-013).
func metricsOptions(mc config.MetricsConfig) metrics.Options {
	return metrics.Options{Exemplars: mc.Exemplars, NativeHistograms: mc.NativeHistograms, RunLabels: mc.RunLabels, LegacyNames: mc.LegacyNames}
}

// cgroupReader is shared by the collector and upperDir (one path cache).
var cgroupReader = resources.NewReader()

// Host paths read for per-runner metrics. Variables only so tests can point
// them at fixtures; production never changes them.
var (
	cgroupV2Probe        = "/sys/fs/cgroup/cgroup.controllers" // exists = cgroup v2
	sysboxDockerRoot     = "/var/lib/sysbox/docker"            // Sysbox per-container /var/lib/docker
	dockerContainersRoot = "/var/lib/docker/containers"        // Docker's per-container config.v2.json
	dockerVolumesRoot    = "/var/lib/docker/volumes"           // local volumes: <name>/_data
	procRoot             = "/proc"                             // <pid>/mountinfo
)
