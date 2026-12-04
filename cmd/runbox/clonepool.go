package main

// Cloned volume pools in the daemon (rfc GHA-032): one clonePool per uri,
// shared by every volume (of any profile) naming it; its background loop
// swaps latest into active and re-checks free space; the space alarm logs
// layer transitions. Plus the operator side: -volume-rollback and the
// preflight checks.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/clonevol"
	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/scaler"
)

// clonePool is one uri's pool.
type clonePool struct {
	pool  *clonevol.Pool
	space *clonevol.Space
	uri   string
	log   *slog.Logger
	alarm *spaceAlarm

	mu   sync.Mutex
	vols map[string]bool // volume names using it (metrics)
}

// cloneBackendOf: the clonevol registry's backend running real commands (a
// variable so tests can use the fake).
var cloneBackendOf = func(name string) (clonevol.Backend, error) { return clonevol.New(name, clonevol.System) }

// clonePoolDirs: the pool directories of every cloned volume of every
// profile (handed to the dropped user in the root phase), each once.
func clonePoolDirs(res *config.Resolved) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range res.Profiles {
		for _, x := range p.Config.Volumes.Clones() {
			if u := x.Source.Clone.URI; !seen[u] {
				seen[u] = true
				out = append(out, u)
			}
		}
	}
	sort.Strings(out)
	return out
}

// cloneVolumesOf: the profile's cloned volumes as scaler volumes (one
// shared pool per uri).
func (d *daemon) cloneVolumesOf(p config.Profile, pm *metrics.Profile, log *slog.Logger, refs ci.RefFacts) ([]scaler.RunnerVolume, error) {
	var out []scaler.RunnerVolume
	for _, x := range p.Config.Volumes.Clones() {
		cp, err := d.sharedPool(x, pm, log)
		if err != nil {
			return nil, err
		}
		mo, err := x.Mount(true)
		if err != nil {
			return nil, fmt.Errorf("volumes.%s: %w", x.Name, err)
		}
		name := x.Name
		out = append(out, &cloneVol{clonePool: cp, name: name, mount: x.MountPath, st: volumeStager, refs: refs,
			flags:  runtime.Flags{ReadOnly: mo.ReadOnly, NoExec: mo.NoExec, NoSuid: mo.NoSuid, NoDev: mo.NoDev},
			onSkip: func(why string) { pm.ClonePromotion(name, "skipped", why) }, log: cp.log.With("volume", name)})
	}
	return out, nil
}

// sharedPool opens a uri's pool once (volumes and profiles may share it).
func (d *daemon) sharedPool(x config.NamedVolume, pm *metrics.Profile, log *slog.Logger) (*clonePool, error) {
	d.clonesMu.Lock()
	defer d.clonesMu.Unlock()
	cs := x.Source.Clone
	if cp, ok := d.clones[cs.URI]; ok {
		cp.addVolume(x.Name)
		return cp, nil
	}
	be, err := cloneBackendOf(cs.Backend)
	if err != nil {
		return nil, err
	}
	space, err := spaceOf(be, cs)
	if err != nil {
		return nil, fmt.Errorf("volumes.%s.source.clone.space: %w", x.Name, err)
	}
	vol := x.Name
	pool, err := openPool(be, x.Volume, space,
		func(r, why string) { pm.ClonePromotion(vol, r, why) }, func(s float64) { pm.CloneSetup(vol, s) })
	if err != nil {
		return nil, fmt.Errorf("volumes.%s: %w", x.Name, err)
	}
	log = log.With("component", "clonevol", "uri", cs.URI)
	cp := &clonePool{pool: pool, space: space, uri: cs.URI, log: log, alarm: &spaceAlarm{log: log}, vols: map[string]bool{x.Name: true}}
	if d.clones == nil {
		d.clones = map[string]*clonePool{}
	}
	d.clones[cs.URI] = cp
	ctx := d.cloneCtx
	if ctx == nil {
		ctx = context.Background()
	}
	go cp.loop(ctx, cs.Refresh.Interval.Duration)
	if d.cloneStats != nil {
		vl, _ := config.ParseSize(x.MaxSize)
		bl, _ := config.ParseSize(cs.MaxSize)
		d.cloneStats.Add(cs.URI, func() metrics.CloneStats { return cp.stats(cs.Backend, vl, bl) })
	}
	return cp, nil
}

func (c *clonePool) addVolume(name string) {
	c.mu.Lock()
	c.vols[name] = true
	c.mu.Unlock()
}

// spaceOf: the pool's free-space layers (its file system, plus the host
// file system for a sparse managed image) and policy.
func spaceOf(be clonevol.Backend, cs *config.CloneSource) (*clonevol.Space, error) {
	pol, err := cs.Space.Policy()
	if err != nil {
		return nil, err
	}
	layers := []clonevol.Layer{clonevol.PoolLayer(be, cs.URI)}
	if cs.Managed() && !cs.Image.Preallocate {
		layers = append(layers, clonevol.HostLayer(cs.ImageFile()))
	}
	return clonevol.NewSpace(pol, layers...), nil
}

// openPool builds a pool from a cloned volume.
func openPool(be clonevol.Backend, x config.Volume, space *clonevol.Space, onPromotion func(string, string), onSetup func(float64)) (*clonevol.Pool, error) {
	cs := x.Source.Clone
	vol, _ := config.ParseSize(x.MaxSize)   // validated at load
	base, _ := config.ParseSize(cs.MaxSize) // validated at load
	rules := make([]clonevol.Rule, 0, len(cs.Refresh.When))
	for _, r := range cs.Refresh.When {
		rules = append(rules, r)
	}
	steps := make([]clonevol.Step, 0, len(cs.Refresh.Prepare))
	for i, ps := range cs.Refresh.Prepare {
		st, err := clonevol.NewStep(ps.Spec())
		if err != nil {
			return nil, fmt.Errorf("prepare[%d]: %w", i, err)
		}
		steps = append(steps, st)
	}
	return clonevol.Open(be, clonevol.Options{Dir: cs.URI, MaxBase: base, MaxRunner: vol, Interval: cs.Refresh.Interval.Duration,
		Rules: rules, Prepare: steps, Space: space, OnPromotion: onPromotion, OnCloneSetup: onSetup})
}

// loop swaps latest into active every interval and re-checks free space
// every spaceEvery (the gate and the alarm follow it) until ctx ends.
func (c *clonePool) loop(ctx context.Context, every time.Duration) {
	swap := time.NewTicker(min(every, time.Minute))
	defer swap.Stop()
	space := time.NewTicker(spaceEvery)
	defer space.Stop()
	c.checkSpace()
	for {
		select {
		case <-ctx.Done():
			return
		case <-swap.C:
			if ok, err := c.pool.Swap(); err != nil {
				c.log.Error("clone base swap", "err", err)
			} else if ok {
				c.log.Info("new clone base active")
			}
		case <-space.C:
			c.checkSpace()
		}
	}
}

// spaceEvery: how often free space is re-checked (a variable for tests).
var spaceEvery = 10 * time.Second

func (c *clonePool) checkSpace() { c.alarm.observe(c.space.Check()) }

func (c *clonePool) stats(backend string, volLimit, baseLimit int64) metrics.CloneStats {
	s := c.pool.Stats()
	c.mu.Lock()
	vols := make([]string, 0, len(c.vols))
	for v := range c.vols {
		vols = append(vols, v)
	}
	c.mu.Unlock()
	sort.Strings(vols)
	out := metrics.CloneStats{Volumes: vols, URI: c.uri, Backend: backend, ActiveBytes: s.ActiveBytes, LatestBytes: s.LatestBytes,
		ActiveAgeSeconds: s.ActiveAge.Seconds(), VolumeLimit: volLimit, BaseLimit: baseLimit, Clones: s.Clones}
	for _, st := range c.space.Check() {
		l := metrics.LayerStats{Layer: st.Layer, Size: st.Size, Free: st.Free, Warn: st.T.Warn, Reserve: st.T.Reserve, Slack: st.T.Slack,
			BelowWarn: st.Warn, BelowReserve: st.Short}
		if st.Err != nil && st.Size == 0 {
			l.Size, l.Free = -1, -1
		}
		out.Layers = append(out.Layers, l)
	}
	return out
}

// spaceAlarm logs a layer's transitions (warn, short, recovered) once each.
type spaceAlarm struct {
	log  *slog.Logger
	mu   sync.Mutex
	last map[string]string
}

func (a *spaceAlarm) observe(states []clonevol.SpaceState) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.last == nil {
		a.last = map[string]string{}
	}
	for _, st := range states {
		now := "ok"
		switch {
		case st.Err != nil:
			now = a.last[st.Layer] // unknown: no transition
		case st.Short:
			now = "short"
		case st.Warn:
			now = "warn"
		}
		if now == a.last[st.Layer] {
			continue
		}
		args := []any{"layer", st.Layer, "freeBytes", st.Free, "sizeBytes", st.Size, "warnBytes", st.T.Warn,
			"reserveBytes", st.T.Reserve, "resumeBytes", st.T.Resume, "slackBytes", st.T.Slack}
		switch now {
		case "short":
			a.log.Error("cloned volume storage below its free-space reserve: new runners of the profiles using it wait (jobs stay queued), nothing is promoted", args...)
		case "warn":
			a.log.Warn("cloned volume storage low on free space", args...)
		default:
			if a.last[st.Layer] != "" {
				a.log.Info("cloned volume storage has room again", args...)
			}
		}
		a.last[st.Layer] = now
	}
}

// volumeRollback: -volume-rollback <volume>: the previous base of that
// volume becomes active again (each uri once; every profile and volume
// using the same uri sees it).
func volumeRollback(res *config.Resolved, volume string, out io.Writer) int {
	code, done, found := 0, map[string]bool{}, false
	for _, p := range res.Profiles {
		x, ok := p.Config.Volumes[volume]
		if !ok || x.Source.Clone == nil {
			continue
		}
		found = true
		cs := x.Source.Clone
		if done[cs.URI] {
			continue
		}
		done[cs.URI] = true
		if err := rollbackOne(x); err != nil {
			fmt.Fprintf(out, "profile %s: volumes.%s: %v\n", p.ID, volume, err)
			code = 1
			continue
		}
		fmt.Fprintf(out, "profile %s: volumes.%s: previous base of %s is active again (every volume and profile using %s sees it)\n",
			p.ID, volume, cs.URI, cs.URI)
	}
	if !found {
		fmt.Fprintf(out, "volumes.%s is not a cloned volume of the selected profiles\n", volume)
		return 1
	}
	return code
}

func rollbackOne(x config.Volume) error {
	be, err := cloneBackendOf(x.Source.Clone.Backend)
	if err != nil {
		return err
	}
	pool, err := openPool(be, x, nil, nil, nil)
	if err != nil {
		return err
	}
	return pool.Rollback()
}

// checkClonePools (preflight, -check): each cloned volume's uri is a
// directory on a file system its backend handles; low space is reported.
func checkClonePools(p config.Profile) error {
	for _, x := range p.Config.Volumes.Clones() {
		if err := checkClonePool(x); err != nil {
			return err
		}
	}
	return nil
}

func checkClonePool(x config.NamedVolume) error {
	cs := x.Source.Clone
	key := "volumes." + x.Name + ".source.clone"
	be, err := cloneBackendOf(cs.Backend)
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	hint := " (or set source.clone.image.size: the daemon then creates and mounts a btrfs image there when it starts as root)"
	if cs.Managed() {
		hint = " (source.clone.image is set: the image is mounted by the root phase; start runbox as root, with user: to drop privileges)"
	}
	if st, err := os.Stat(cs.URI); err != nil || !st.IsDir() {
		return fmt.Errorf("%s.uri %s must be an existing directory on %s%s", key, cs.URI, cs.Backend, hint)
	}
	if err := be.Check(cs.URI); err != nil {
		return fmt.Errorf("%s.uri: %w%s", key, err, hint)
	}
	if sp, err := spaceOf(be, cs); err == nil {
		(&spaceAlarm{log: slog.Default().With("volume", x.Name, "uri", cs.URI)}).observe(sp.Check())
	}
	return nil
}

// cloneState describes a clone directory for a failure log line: owner,
// mode, and whether this process can list it.
func cloneState(dir string) string {
	st, err := os.Stat(dir)
	if err != nil {
		return "stat: " + err.Error()
	}
	s := fmt.Sprintf("mode=%v", st.Mode())
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		s += fmt.Sprintf(" owner=%d:%d", sys.Uid, sys.Gid)
	}
	if _, err := os.ReadDir(dir); err != nil {
		s += " list=" + err.Error()
	}
	return s
}

// plainRepoRE: a rule's repo pattern that is a literal owner/repo.
var plainRepoRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// checkRefRules (preflight): refresh rules on refs need a driver that can
// look runs up, and its credentials need read access to runs and branches.
// Checked for every literal repo a ref rule names; rules with a repo regex
// are only reported (no repository to probe).
func checkRefRules(ctx context.Context, p config.Profile, pool ci.Pool, log *slog.Logger) error {
	rf, can := pool.(ci.RefFacts)
	for _, x := range p.Config.Volumes.Clones() {
		for i, r := range x.Source.Clone.Refresh.When {
			if !r.NeedsRef() {
				continue
			}
			key := fmt.Sprintf("volumes.%s.source.clone.refresh.when[%d]", x.Name, i)
			if !can {
				return fmt.Errorf("%s: driver %s can't report run refs (refs, protectedRef)", key, p.Driver)
			}
			if !plainRepoRE.MatchString(strings.ReplaceAll(r.Repo, `\.`, ".")) {
				log.Warn(key+": refs/protectedRef with a repo pattern: read access to runs and branches is only checked for literal owner/repo",
					"repo", r.Repo)
				continue
			}
			owner, repo, _ := strings.Cut(strings.ReplaceAll(r.Repo, `\.`, "."), "/")
			if err := rf.CheckRefAccess(ctx, owner, repo); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		}
	}
	return nil
}
