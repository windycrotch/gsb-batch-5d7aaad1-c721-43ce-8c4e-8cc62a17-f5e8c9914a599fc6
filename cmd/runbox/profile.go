// Running profiles: preflight, one Scaler per profile, CI sessions with backoff, the runner spec.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"time"

	dockerbackend "github.com/bigbadbyte/runbox/internal/runtime/docker"
	hostrt "github.com/bigbadbyte/runbox/internal/runtime/host"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/diskimg"
	_ "github.com/bigbadbyte/runbox/internal/driver/github" // registers driver "github"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/scaler"
)

// daemon is the state shared by all profiles of one process.
type daemon struct {
	res                            *config.Resolved
	log                            *slog.Logger
	checkOnly, killBusy, deleteSet bool
	rec                            *metrics.Recorder // nil = metrics off
	onSupervisor                   func(*supervisor) // config reload wiring (rfc GHA-029)
	requestRestart                 func()            // graceful self-restart (rfc GHA-029 restart keys)
	slices                         map[string]string // profile ID -> systemd slice for runners (nil = none)
	gwy                            runnerGateway     // detected runner network (rfc GHA-020)
	shared                                           // set up once by runAll, used by every profile
}

// shared: what runAll sets up for every profile.
type shared struct {
	budget *scaler.Budget // root maxRunners across profiles
	ledger *scaler.Ledger // admission (rfc GHA-011); nil = off
	res    *resMetrics    // per-runner resource metrics; nil = off
	gw     *cacheLink     // registry cache link; nil = off
	dns    *dnsLink       // DNS forwarder link; nil = off (rfc GHA-018)
	// hostDNS: the host's upstream DNS (runners' fallback after the forwarder)
	hostDNS []netip.Addr
	// clones: cloned volume pools by URI (rfc GHA-032), opened on first use;
	// cloneCtx bounds their swap loops; cloneStats reports them.
	clonesMu   sync.Mutex
	clones     map[string]*clonePool
	cloneCtx   context.Context
	cloneStats *metrics.CloneCollector
}

// readyProfile passed preflight.
type readyProfile struct {
	p    config.Profile
	pool ci.Pool
	log  *slog.Logger
	rt   runtime.Backend // the profile's runner.runtime (rfc GHA-022)
}

// runAll runs every profile concurrently. Preflight (docker runtime, network,
// image, cache dir, GitHub credentials) must pass for ALL profiles before any
// listener starts; after that a profile that fails only retries itself.
func (d *daemon) runAll(ctx context.Context) error {
	engine, err := dockerbackend.NewDocker()
	if err != nil {
		return fmt.Errorf("docker client: %w", err)
	}
	if err := d.detectGateway(ctx, engine); err != nil {
		return err
	}
	d.announceListen(ctx) // before the probes: an auto-listen service binds now
	ready, err := d.preflight(ctx)
	if err != nil || d.checkOnly {
		return err
	}
	go d.announceLoop(ctx, d.log.With("component", "listen"))
	shared, err := sharedBackend(d.res)
	if err != nil {
		return err
	}
	if err := d.setupShared(ctx, shared); err != nil {
		return err
	}
	running := countManaged(ctx, ready)
	d.log.Info("runner bounds", "globalMin", d.res.GlobalMin, "globalMax", d.res.GlobalMax,
		"profiles", strings.Join(d.res.Names(), ","), "alreadyRunning", running)
	sup := newSupervisor(ctx, d)
	for _, r := range ready {
		sup.launch(r)
	}
	if d.onSupervisor != nil {
		d.onSupervisor(sup)
	}
	return sup.wait()
}

// configureHostRuntime applies the root's runner.sandbox.host settings to
// the host backend (rfc GHA-026): in the daemon and, before it serves, in
// the privilege helper (same config, read by each process itself).
func configureHostRuntime(res *config.Resolved) {
	if len(res.Profiles) == 0 {
		return
	}
	h := res.Profiles[0].Run.Sandbox.Host // root only: the same in every profile
	if h.Dir != "" {
		hostrt.Dir = h.Dir
	}
	if b, err := runtime.Get(hostrt.Name); err == nil {
		if hb, ok := b.(*hostrt.Backend); ok {
			hb.SetRunMB(h.RunMB)
			hb.SetUserns(hostrt.Userns{Enabled: h.Userns})
		}
	}
}

// confinement names how a runtime's jobs are kept off the host (metric
// label, startup warning; rfc GHA-017): userns (Sysbox: root inside is not
// root outside), container (namespaces, no host devices, read-only /sys,
// copy-on-write root; no user namespace), sandbox (host runner), vm.
func confinement(c runtime.Capabilities) string {
	switch c.Isolation {
	case runtime.IsolationContainerUserns:
		return "userns"
	case runtime.IsolationContainer:
		return "container"
	case runtime.IsolationProcess:
		return "sandbox"
	case runtime.IsolationVM:
		return "vm"
	}
	return "none"
}

// escapable: a job of this confinement can deliberately reach the host
// (root inside is root outside).
func escapable(conf string) bool { return conf != "userns" && conf != "vm" }

// backendOf resolves a profile's runner.runtime to its backend (rfc
// GHA-022); a variable so tests can supply fakes.
var backendOf = runtime.Get

// sharedBackend is what the daemon-wide services (resource metrics, DNS
// forwarder addresses) ask for runner pids and addresses: the profiles'
// backends, deduplicated in profile order (rfc GHA-017). They only get the
// backend id of a runner, so each lookup goes to the backends that can
// answer until one does.
func sharedBackend(res *config.Resolved) (runtime.Backend, error) {
	var bs []runtime.Backend
	seen := map[string]bool{}
	names := []string{dockerbackend.SysboxName}
	if len(res.Profiles) > 0 {
		names = nil
		for _, p := range res.Profiles {
			names = append(names, p.Run.Runtime)
		}
	}
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		b, err := backendOf(n)
		if err != nil {
			return nil, err
		}
		bs = append(bs, b)
	}
	if len(bs) == 1 {
		return bs[0], nil
	}
	return multiBackend(bs), nil
}

// countManaged sums the running runners of every inventory scope in use
// (each scope once: sysbox-runc and runc count the same Docker engine).
func countManaged(ctx context.Context, ready []readyProfile) int {
	seen, total := map[string]bool{}, 0
	for _, r := range ready {
		if seen[r.rt.InventoryScope()] {
			continue
		}
		seen[r.rt.InventoryScope()] = true
		n, _ := r.rt.CountManaged(ctx)
		total += n
	}
	return total
}

// preflight checks every profile (and the registry cache); all must pass
// before any listener starts.
func (d *daemon) preflight(ctx context.Context) ([]readyProfile, error) {
	var ready []readyProfile
	var errs []error
	for _, p := range d.res.Profiles {
		plog := d.log.With("profile", p.ID, "driver", p.Driver)
		rt, err := backendOf(p.Run.Runtime)
		var pool ci.Pool
		if err == nil {
			pool, err = prepare(ctx, rt, p, plog)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("profile %s: %w", p.ID, err))
			continue
		}
		plog.Info("preflight ok", "url", p.URL, "pool", p.Config.Name, "runtime", p.Run.Runtime,
			"network", p.Run.Network, "image", p.Run.Image)
		if c := confinement(rt.Capabilities()); escapable(c) {
			plog.Warn("runners of this profile are NOT isolated from the host like sysbox-runc runners: protected from accidents, but a job "+
				"can deliberately escape (no user namespace). Trusted jobs only (root runner.allowedRuntimes acknowledges it)",
				"runtime", p.Run.Runtime, "confinement", c)
		}
		ready = append(ready, readyProfile{p, pool, plog, rt})
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if d.res.RegistryCache.Enabled {
		if err := probeCache(ctx, d.res, d.log); err != nil {
			// Not fatal: runners fall back to direct pulls; start order of
			// runbox-registry-cache and runbox must not matter.
			d.log.Warn("registry cache check failed; runners will pull directly until it works", "err", err)
		} else {
			d.log.Info("registry cache ok", "listen", d.res.RegistryCache.Listen)
		}
	}
	if d.res.DNS.Enabled && anyForwarder(d.res) {
		if err := probeDNS(ctx, d.res); err != nil {
			// Not fatal: runners fall back to the host's resolvers
			// (runner.dns.fallback); start order of runbox-dns and runbox must not matter.
			d.log.Warn("DNS forwarder check failed; runners resolve through the fallback until it works", "err", err)
		} else {
			d.log.Info("DNS forwarder ok", "listen", d.res.DNS.Listen)
		}
	}
	return ready, nil
}

// setupShared: registry cache link, resource metrics, budget, admission.
// dk is only used for per-runner pid lookups (runtime.Backend so tests can
// pass a fake; production passes *runtime.Docker).
func (d *daemon) setupShared(ctx context.Context, dk runtime.Backend) error {
	d.cloneCtx = ctx
	if d.rec != nil && len(clonePoolDirs(d.res)) > 0 {
		d.cloneStats = metrics.NewCloneCollector()
		reg := prometheus.NewRegistry()
		reg.MustRegister(d.cloneStats)
		d.rec.AddSegment("clonevol", reg)
	}
	d.gw = newCacheLink(d.res, d.log)
	if d.gw != nil {
		go d.gw.syncLoop(ctx)
	}
	d.setupDNS(ctx, dk)
	d.shared.res = newResMetrics(d.rec, dk, d.res.Metrics, d.log)
	go d.shared.res.diskLoop(ctx)
	// Root maxRunners caps all profiles together; per-profile maxRunners caps each.
	d.budget = scaler.NewBudget(d.res.GlobalMax)
	ledger, err := newLedger(d.res, d.log)
	if err != nil {
		return err
	}
	d.ledger = ledger
	if ledger != nil {
		go ledgerMetrics(ctx, ledger, d.rec)
	}
	d.rec.SetGlobalMax(d.res.GlobalMax)
	d.rec.SetReady()
	return nil
}

func prepare(ctx context.Context, rt runtime.Backend, p config.Profile, log *slog.Logger) (ci.Pool, error) {
	drv, err := ci.Get(p.Driver)
	if err != nil {
		return nil, err
	}
	auth := runtime.ImageAuth{Username: p.Run.ImageAuth.Username, Password: p.Run.ImageAuth.Password}
	if err := rt.Preflight(ctx, runtime.PreflightSpec{Network: p.Run.Network, Image: p.Run.Image, Contract: drv.Image().Contract, Auth: auth}); err != nil {
		return nil, err
	}
	if err := checkVolumeDirs(p); err != nil {
		return nil, err
	}
	owner := runtime.OwnerKey(p.ID, p.Config.Name)
	pool, err := drv.Open(ctx, ci.PoolSpec{
		Profile: p.ID, Name: p.Config.Name, Labels: p.AllLabels(), MaxRunners: p.MaxRunners,
		Group: p.RunnerGroup, URL: p.URL, Version: version,
		Credentials: ci.Credentials{AppID: p.App.ClientID, InstallationID: p.App.InstallationID, PrivateKey: p.App.PrivateKey, Token: p.Token},
		LiveRunners: func(ctx context.Context) (int, error) {
			cs, err := rt.List(ctx, owner)
			return len(cs), err
		},
	})
	if err != nil {
		return nil, err
	}
	if lp, ok := pool.(interface{ WithLogger(*slog.Logger) }); ok {
		lp.WithLogger(log)
	}
	if err := checkRefRules(ctx, p, pool, log); err != nil {
		return nil, err
	}
	return pool, nil
}

// runProfile owns one profile for the lifetime of the process: one Scaler
// (runner lifecycle, budget slots, watchers, housekeeping) created and adopted
// once, and the CI session, which is the only part retried on errors (CI
// system down, revoked credentials, rate limit), with backoff. Busy runners
// keep exactly one budget slot across any number of reconnects (rfc GHA-004).
// Errors only restart this profile's session and never affect other profiles.
// onScaler, if set, is told the profile's scaler once it runs (config
// reload hands it new live values, rfc GHA-029).
func (d *daemon) runProfile(ctx context.Context, dk runtime.Backend, r readyProfile, pm *metrics.Profile, onScaler func(*scaler.Scaler)) error {
	if d.deleteSet {
		return r.pool.Delete(ctx)
	}
	sc, err := d.newScaler(r, dk, pm)
	if err != nil {
		return err
	}
	if err := sc.Adopt(ctx); err != nil {
		return err
	}
	defer d.gw.track(sc)()
	defer d.shared.res.track(metricsID(r.p), sc)()
	if onScaler != nil {
		onScaler(sc)
	}
	sc.CleanupStaleSlots()
	defer sc.Shutdown(context.WithoutCancel(ctx), d.killBusy)
	// Housekeeping runs for the whole profile lifetime: timeouts, pending
	// removals and (while online) reconcile, independent of the session.
	hctx, stop := context.WithCancel(ctx)
	var hk sync.WaitGroup
	hk.Add(1)
	go func() { defer hk.Done(); housekeeping(hctx, sc, r.log) }()
	hk.Add(1)
	go func() { defer hk.Done(); sc.WatchClaims(hctx) }() // rfc GHA-038: early repo-volume attach
	defer func() { stop(); hk.Wait() }()                  // joined before Shutdown (LIFO)
	return sessions(ctx, r, sc, pm)
}

// housekeeping ticks the scaler every 30 s until ctx ends.
func housekeeping(ctx context.Context, sc *scaler.Scaler, log *slog.Logger) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := sc.Tick(ctx); err != nil && ctx.Err() == nil {
				log.Warn("housekeeping", "err", err)
			}
		}
	}
}

// sessions runs CI sessions back to back, with backoff after failures.
func sessions(ctx context.Context, r readyProfile, sc *scaler.Scaler, pm *metrics.Profile) error {
	backoff := sessionBackoff
	for {
		err := runSession(ctx, r.pool, sc, pm)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		pm.Restarted()
		r.log.Error("CI session ended, reconnecting", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 5*time.Minute)
	}
}

func jobVolumes(cfg *config.Config) []*runtime.JobVolume {
	var out []*runtime.JobVolume
	for _, kind := range []string{config.VolRepo, config.VolWorkflow} {
		v := cfg.Volumes.Get(kind)
		if v.HostPath == "" {
			continue
		}
		perm, _ := config.ParseMode(v.Mode) // validated at load
		out = append(out, &runtime.JobVolume{Kind: kind, Base: v.HostPath, Mount: v.MountPath,
			ReadOnly: !perm.Write, NoExec: !perm.Exec, M: runtime.HostMounter{}})
	}
	return out
}

// stageDir holds staging mounts that carry volume flags (ro/noexec/...),
// kept across restarts (RuntimeDirectoryPreserve=restart).
func stageDir() string { return filepath.Join(runDir(), "stage") }

// startMounts builds the mounts applied at container start: the shared volume
// (managed: always nosuid,nodev) and every extra volume, with their mode.
// volumeStager stages volume flags on the host; a variable only so tests can
// record staging instead of mounting.
var volumeStager runtime.Stager = runtime.HostStager{Dir: stageDir()}

func startMounts(p config.Profile, st runtime.Stager) ([]runtime.VolumeMount, error) {
	var out []runtime.VolumeMount
	add := func(name string, v config.Volume, managed bool, env string) error {
		perm, err := config.ParseMode(v.Mode)
		if err != nil {
			return fmt.Errorf("volumes.%s: %w", name, err)
		}
		caps := config.HostCapabilities()
		f := runtime.Flags{ReadOnly: !perm.Write, NoExec: !perm.Exec, NoSuid: managed && caps.StagedMounts, NoDev: managed && caps.StagedMounts}
		src := v.HostPath
		// Read-only alone is applied by Docker itself; staging is only needed for
		// noexec/nosuid/nodev (Linux only; rejected at config load elsewhere).
		if f.NoExec || f.NoSuid || f.NoDev {
			if src, err = st.Stage(p.ID+"-"+name, v.HostPath, f); err != nil {
				return fmt.Errorf("volumes.%s: %w", name, err)
			}
		}
		out = append(out, runtime.VolumeMount{Source: src, Target: v.MountPath, ReadOnly: !perm.Write, Env: env})
		return nil
	}
	if v := p.Volumes.Shared(); v.HostPath != "" {
		if err := add(config.VolShared, v, true, "RUNNER_SHARED_DIR"); err != nil {
			return nil, err
		}
	}
	for _, x := range p.Volumes.Extra() {
		if err := add(x.Name, x.Volume, false, ""); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ledgerMetrics exports allocatable/booked every 5 s.
func ledgerMetrics(ctx context.Context, l *scaler.Ledger, rec *metrics.Recorder) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		a, b := l.Allocatable(), l.Booked()
		rec.SetHostCapacity(metrics.Capacity(a), metrics.Capacity(b))
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sessionBackoff is the first delay before reconnecting a failed CI session
// (doubles up to 5 minutes). A variable so tests can shorten it.
var sessionBackoff = 5 * time.Second

// newScaler builds the profile's Scaler from its config.
func (d *daemon) newScaler(r readyProfile, dk runtime.Backend, pm *metrics.Profile) (*scaler.Scaler, error) {
	p, cfg := r.p, r.p.Config
	tmpl, err := d.runnerSpec(p, r.log)
	if err != nil {
		return nil, err
	}
	var disk scaler.RunnerDisk
	if mx := cfg.Run.Resources.Max; mx.DiskMB > 0 {
		disk = runnerDisk{sizeMB: mx.DiskMB, x: diskimg.System}
	}
	refs, _ := r.pool.(ci.RefFacts)
	vols, err := d.cloneVolumesOf(p, pm, r.log, refs)
	if err != nil {
		return nil, err
	}
	rec := d.rec
	o := scaler.Options{}
	o.Identity = scaler.Identity{Profile: p.ID, ScaleSetName: cfg.Name, NamePrefix: cfg.Run.NamePrefix,
		LegacyNamePrefix: cfg.LegacyNamePrefix(p.ID), Template: tmpl, Logger: r.log.With("component", "scaler")}
	o.Sizing = scaler.Sizing{MinRunners: cfg.MinRunners, MaxRunners: cfg.MaxRunners, Budget: d.budget}
	t := cfg.Run.Timeouts
	o.Timing = scaler.Timing{MaxLifetime: t.Lifetime.Duration, IdleTimeout: t.Idle.Duration, StartTimeout: t.Start.Duration,
		JobTimeout: t.Job.Duration, RemoveTimeout: t.Stop.Duration}
	o.Admission = scaler.Admission{Ledger: d.ledger, Need: needOf(cfg.Run.Resources), Priority: cfg.Run.Priority,
		MaxWait: t.Admission.Duration, Advertise: cfg.Run.Resources.Advertise == "admittable"}
	o.Hooks = scaler.Hooks{Metrics: pm, BudgetMetrics: func(used int) { rec.SetGlobalUsed(used) },
		BeforeRemove: d.shared.res.beforeRemove(metricsID(p)), Jobs: scaler.OpenJobStore(stateDir(), runtime.OwnerKey(p.ID, cfg.Name))}
	if obs := d.dns.observer(p); obs != nil {
		o.Hooks.Lifecycle = obs
	}
	o.Resources = scaler.Resources{JobVolumes: jobVolumes(cfg), RegistryCache: d.gw.client(p), CacheURL: d.gw.url(),
		CacheRegistries: d.gw.registries(p), Disk: disk, Volumes: vols}
	return scaler.New(o, r.pool, dk), nil
}

// runnerSpec is the container template of a profile's runners: image,
// limits, floors (rfc GHA-011), mounts, I/O device.
func (d *daemon) runnerSpec(p config.Profile, log *slog.Logger) (runtime.RunnerSpec, error) {
	cfg := p.Config
	mounts, err := startMounts(p, volumeStager)
	if err != nil {
		return runtime.RunnerSpec{}, err
	}
	mx := cfg.Run.Resources.Max
	tmpl := runtime.RunnerSpec{
		Image:          cfg.Run.Image,
		Network:        cfg.Run.Network,
		CPUs:           mx.CPUs,
		MemoryMB:       mx.MemoryMB,
		PidsLimit:      mx.Pids,
		Mounts:         mounts,
		RegistryMirror: cfg.Run.RegistryMirror,
		Slice:          d.slices[p.ID],
		IOReadBps:      uint64(mx.IOReadMBps) << 20,
		IOWriteBps:     uint64(mx.IOWriteMBps) << 20,
		IOReadIOPS:     uint64(mx.IOReadIOPS),
		IOWriteIOPS:    uint64(mx.IOWriteIOPS),
	}
	sb := cfg.Run.Sandbox
	tmpl.Sandbox = runtime.SandboxSpec{TmpMB: sb.TmpMB, TmpNoexec: sb.TmpNoexec, ShmMB: sb.ShmMB, ReadOnly: sb.ReadOnly}
	if cfg.Run.Sticky.Enabled {
		tmpl.Sticky = runtime.OwnerKey(p.ID, cfg.Name) // one state per profile's scale set
	}
	if d.res != nil {
		tmpl.DNS = runnerDNS(p, d.res.DNS, d.hostDNS)
	}
	tmpl.CPUShares, tmpl.IOWeight, tmpl.MemoryLowMB = floors(cfg.Run.Resources, d.ledger != nil)
	if tmpl.IOWeight > 0 && !bfqAvailable() {
		// Docker's --blkio-weight is written as io.bfq.weight, which only
		// exists with the BFQ I/O scheduler; without it container start
		// fails ("openat2 .../io.bfq.weight: no such file"). Skip the I/O
		// floor then (CPU and memory floors are unaffected).
		tmpl.IOWeight = 0
		bfqWarnOnce.Do(func() {
			log.Info("I/O weight floor skipped: the BFQ I/O scheduler is not available (runner.resources.min still sets cpu.weight and memory.low)")
		})
	}
	if tmpl.IOReadBps > 0 || tmpl.IOWriteBps > 0 || tmpl.IOReadIOPS > 0 || tmpl.IOWriteIOPS > 0 {
		// the device holding runner data: the disk images if capped, else Docker's root
		at := "/var/lib/docker"
		if mx.DiskMB > 0 {
			at = filepath.Dir(diskRoot())
		}
		if tmpl.IODev, err = ioDeviceOf(at); err != nil {
			return runtime.RunnerSpec{}, fmt.Errorf("runner I/O limits: find the disk of %s: %w", at, err)
		}
	}
	return tmpl, nil
}

// runSession runs one CI session (listener) against the long-lived Scaler.
// The scaler starts runners only while a session is up.
func runSession(ctx context.Context, pool ci.Pool, sc *scaler.Scaler, pm *metrics.Profile) error {
	sc.SetOnline(true)
	pm.ListenerUp(true)
	defer func() {
		sc.SetOnline(false)
		pm.ListenerUp(false)
	}()
	return pool.Run(ctx, sc)
}

// floors maps runner.resources.min to the kernel floors (rfc GHA-011):
// cpu.weight via shares, 1024 per guaranteed CPU (like kubelet for
// requests), io.weight 100 per guaranteed CPU (10..1000), memory.low.
//
// When admission is on (any profile has a min), every runner gets explicit
// shares, runners without a min those of a min of 0.1 CPU: OCI runtimes map
// shares to cpu.weight differently (measured: runc 1024 -> 100, 12288 ->
// 742; sysbox-runc linear, 1024 -> 39, 12288 -> 469) and a runner left at
// the runtime default (weight 100) would outweigh a 1-CPU min under
// sysbox. With explicit shares everywhere the weights stay proportional
// among runners whatever the mapping. Without admission: runtime defaults,
// exactly as before.
func floors(r config.Resources, admission bool) (cpuShares int64, ioWeight uint16, memLowMB int64) {
	c := r.Min.CPUs
	if c <= 0 && admission {
		c = 0.1
	}
	if c > 0 {
		cpuShares = max(2, int64(c*1024+0.5))
		ioWeight = uint16(min(1000, max(10, int64(c*100+0.5))))
	}
	return cpuShares, ioWeight, r.Min.MemoryMB
}
