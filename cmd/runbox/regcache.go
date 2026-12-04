package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/diskimg"
	"github.com/bigbadbyte/runbox/internal/privdrop"
	"github.com/bigbadbyte/runbox/internal/rebind"
	"github.com/bigbadbyte/runbox/internal/regcache"
)

// runRegistryCache is `runbox registry-cache`: the registry cache service (rfc
// GHA-006). It reads the same config as the daemon, needs no Docker access and
// no privileges: only its cache dir, its listen address and the control socket.
func runRegistryCache(res *config.Resolved, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return serveRegistryCache(ctx, res, log)
}

// serveRegistryCache runs the registry cache until ctx ends.
func serveRegistryCache(ctx context.Context, res *config.Resolved, log *slog.Logger) error {
	gc := res.RegistryCache
	if !gc.Enabled {
		return errors.New("registryCache.enabled is false")
	}
	regs := cacheRegistries(res, log)
	if err := os.MkdirAll(gc.Dir, 0o750); err != nil {
		return err
	}
	cs, err := openCache(gc, log)
	if err != nil {
		return err
	}
	cs.gw = regcache.New(regcache.Options{Registries: regs, Room: cs.ev.Room, Tags: cs.tags, Rules: cs.rules,
		StaleOnError: gc.StaleOnError, StaleMaxAge: gc.StaleMaxAge.Duration,
		UpstreamTimeout: gc.UpstreamTimeout.Duration, Logger: log.With("component", "registry-cache")}, cs.runners, cs.store)
	log.Info("registry cache serving", "listen", gc.Listen, "registries", strings.Join(regs, ","),
		"cached", cs.store.Count(), "used", regcache.HumanBytes(cs.store.Used()))
	return cs.serve(ctx, gc, log)
}

// cacheRegistries: the registries served, the union of every profile's
// runner.registries.
func cacheRegistries(res *config.Resolved, log *slog.Logger) []string {
	seen := map[string]bool{}
	var regs []string
	for _, p := range res.Profiles {
		for _, r := range p.Run.Registries {
			if n := regcache.NormRegistry(r); !seen[n] {
				seen[n] = true
				regs = append(regs, n)
			}
		}
	}
	sort.Strings(regs)
	if len(regs) == 0 {
		log.Warn("no profile routes any registry through the registry cache (runner.registries); serving nothing")
	}
	return regs
}

// cacheService is the running registry cache: store, eviction, tags, runners.
type cacheService struct {
	limit   int64
	store   *regcache.Store
	ev      *regcache.Evictor
	rules   *regcache.Rules
	tags    *regcache.Tags
	runners *regcache.Runners
	gw      *regcache.RegistryCache
}

// openCache opens the store and tag index and sets up eviction (limit, rules,
// pins), refusing a hard cap that pinned images already exceed.
func openCache(gc config.RegistryCacheConfig, log *slog.Logger) (*cacheService, error) {
	configured, _ := config.ParseSize(gc.Storage.Limit)
	total, free := fsSize(gc.Dir)
	dec := regcache.DecideLimit(configured, total, free)
	log.Info("registry cache "+dec.String(), "dir", gc.Dir, "cap", gc.Storage.Cap)
	store, err := regcache.OpenStore(gc.Dir, nil)
	if err != nil {
		return nil, fmt.Errorf("open cache: %w", err)
	}
	cs := &cacheService{limit: dec.Limit, store: store, rules: cacheRules(gc), runners: regcache.NewRunners()}
	pol := regcache.Policy{Limit: dec.Limit, HardCap: gc.Storage.Cap == "hard",
		HighWater: gc.Eviction.HighWater, LowWater: gc.Eviction.LowWater,
		Strategy: regcache.Strategy(gc.Eviction.Strategy), MaxAge: gc.Eviction.MaxAge.Duration, Rules: cs.rules}
	for _, x := range gc.Eviction.Exclude {
		pol.Exclude = append(pol.Exclude, regexp.MustCompile(x)) // validated at load
	}
	if err := pol.Validate(); err != nil {
		return nil, err
	}
	cs.ev = regcache.NewEvictor(store, pol, nil)
	if err := cs.checkPins(gc, pol.HardCap, log); err != nil {
		return nil, err
	}
	if cs.tags, err = regcache.OpenTags(gc.Dir, nil); err != nil {
		return nil, fmt.Errorf("open tag index: %w", err)
	}
	return cs, nil
}

// checkPins: pinned images must fit a hard cap; warn when they take over half.
func (cs *cacheService) checkPins(gc config.RegistryCacheConfig, hardCap bool, log *slog.Logger) error {
	for _, w := range ruleWarnings(gc) {
		log.Warn("registry cache rule", "note", w)
	}
	byRule, pinned := cs.ev.Usage()
	if hardCap && cs.limit > 0 && pinned > cs.limit {
		return fmt.Errorf("pinned images already hold %s, more than the limit %s: unpin some (registryCache.rules eviction.pin / eviction.exclude) or raise storage.limit",
			regcache.HumanBytes(pinned), regcache.HumanBytes(cs.limit))
	}
	if cs.limit > 0 && pinned*2 > cs.limit {
		log.Warn("pinned images hold more than half of the cache; new images may not fit", "pinned", regcache.HumanBytes(pinned), "limit", regcache.HumanBytes(cs.limit))
	}
	log.Info("registry cache rules", "rules", len(gc.Rules), "pinned", regcache.HumanBytes(pinned), "byRule", fmt.Sprint(humanMap(byRule)))
	return nil
}

// serve runs the control server, the public server (on registryCache.listen,
// or with auto where the daemon announces, rfc GHA-020) and the sweeper
// until ctx ends or the control server fails; then shuts down and saves the
// cache metadata.
func (cs *cacheService) serve(ctx context.Context, gc config.RegistryCacheConfig, log *slog.Logger) error {
	ctl, err := regcache.ListenUnix(gc.Control, 0o660)
	if err != nil {
		return fmt.Errorf("registryCache.control: %w", err)
	}
	// No write timeout on pub: a large layer through a slow upstream takes minutes.
	pub := &http.Server{Handler: regcache.Public(cs.gw, cs.runners), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	binder := rebind.New(cs.bindPublic(pub, log), rebind.StatePath())
	mux := http.NewServeMux()
	listening := func() bool { _, _, b := binder.Current(); return b }
	mux.Handle("/", regcache.ControlWith(cs.runners, cs.gw, cs.store, func() int64 { return cs.limit }, listening))
	binder.Routes(mux)
	ctlSrv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- ctlSrv.Serve(ctl) }()
	startListen(binder, gc.ListenSpec(), "registryCache.listen", log)
	cs.sweep("start", log)
	go cs.sweepLoop(ctx, gc.Eviction.SweepInterval.Duration, log)
	select {
	case <-ctx.Done():
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("registry cache control server", "err", err)
		}
	}
	sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	binder.Close()
	_ = pub.Shutdown(sctx)
	_ = ctlSrv.Shutdown(sctx)
	_ = os.Remove(gc.Control)
	if err := cs.store.SaveMeta(true); err != nil {
		log.Warn("save cache metadata", "err", err)
	}
	log.Info("registry cache stopped")
	return nil
}

// bindPublic serves the registry API on an announced address (Binder's
// BindFunc): each bind gets its own listener on the shared server.
func (cs *cacheService) bindPublic(pub *http.Server, log *slog.Logger) rebind.BindFunc {
	return func(l rebind.Listen) (io.Closer, error) {
		ln, err := net.Listen("tcp", l.Addr)
		if err != nil {
			return nil, fmt.Errorf("listen %s: %w", l.Addr, err)
		}
		go func() { _ = pub.Serve(ln) }()
		log.Info("registry cache listening", "listen", l.Addr)
		return ln, nil // closing the listener ends that Serve; open connections finish
	}
}

// startListen binds an explicit listen address, else the remembered one,
// else waits for the daemon's announcement (rfc GHA-020).
func startListen(b *rebind.Binder, spec config.ListenSpec, key string, log *slog.Logger) {
	if !spec.Auto {
		if err := b.Set(rebind.Listen{Addr: spec.Addr.String()}, rebind.SourceConfig); err != nil {
			log.Error("can't listen on "+key+"; waiting for the daemon", "listen", spec.Addr.String(), "err", err)
		}
		return
	}
	if l, ok, err := b.Restore(); err != nil {
		log.Warn("remembered listen address not usable; waiting for the daemon", "listen", l.Addr, "err", err)
	} else if !ok {
		log.Info(key + ": auto; waiting for runbox to announce the runner network's gateway IP")
	}
}

// sweepLoop sweeps every interval, and right away (at most every 10s) when
// the hard cap refuses a write, so space frees up for the next pull.
func (cs *cacheService) sweepLoop(ctx context.Context, interval time.Duration, log *slog.Logger) {
	kick := make(chan struct{}, 1)
	cs.store.OnFull(func() {
		select {
		case kick <- struct{}{}:
		default:
		}
	})
	t := time.NewTicker(interval)
	defer t.Stop()
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cs.sweep("interval", log)
			last = time.Now()
		case <-kick:
			if time.Since(last) < 10*time.Second {
				continue
			}
			cs.sweep("cache full", log)
			last = time.Now()
		}
	}
}

func (cs *cacheService) sweep(why string, log *slog.Logger) {
	r := cs.ev.Sweep()
	if len(r.Digests) > 0 {
		cs.tags.Forget(r.Digests)
	}
	byRule, pinned := cs.ev.Usage()
	cs.gw.Stats().RecordSweep(r, byRule, pinned)
	if r.Removed > 0 {
		log.Info("cache sweep", "trigger", why, "reason", r.Reason, "images", r.Images, "removed", r.Removed,
			"freed", regcache.HumanBytes(r.Freed), "used", regcache.HumanBytes(r.After), "limit", regcache.HumanBytes(cs.limit))
	}
}

// fsSize returns total and free bytes of the filesystem holding dir.
func fsSize(dir string) (total, free int64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0
	}
	return int64(st.Blocks) * int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize)
}

// cacheValue returns one resolved registry cache setting for shell helpers.
func cacheValue(res *config.Resolved, key string) (string, error) {
	g := res.RegistryCache
	if rest, ok := strings.CutPrefix(key, "gateway."); ok { // helpers from < 0.6.0
		key = "registryCache." + rest
	}
	switch key {
	case "registryCache.enabled":
		return fmt.Sprint(g.Enabled), nil
	case "registryCache.dir":
		return g.Dir, nil
	case "registryCache.listen":
		return g.Listen, nil
	case "registryCache.control":
		return g.Control, nil
	case "registryCache.storage.image":
		return g.Storage.Image, nil
	case "registryCache.storage.imagePath":
		return g.ImagePath(), nil
	case "registryCache.storage.preallocate":
		return fmt.Sprint(g.Storage.Preallocate), nil
	case "registryCache.storage.limitBytes":
		n, err := config.ParseSize(g.Storage.Limit)
		return fmt.Sprint(n), err
	case "registryCache.port":
		return fmt.Sprint(g.ListenSpec().Addr.Port()), nil
	}
	return "", fmt.Errorf("unknown registry cache key %q", key)
}

// prepareCacheStorage is `runbox registry-cache-storage`: the root
// ExecStartPre of the registry cache unit. Creates the cache dir and, with
// cap: hard (default), the ext4 image of exactly the limit, loop-mounted at
// the dir (grown online when the limit grew; shrinking refused). An existing
// plain-directory cache is moved into a new image. Idempotent.
func prepareCacheStorage(res *config.Resolved, log *slog.Logger, owner string) error {
	g := res.RegistryCache
	if os.Geteuid() != 0 {
		return errors.New("registry-cache-storage must run as root (systemd ExecStartPre=+)")
	}
	uid, gid, _, err := privdrop.Target(owner)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(g.Dir, 0o750); err != nil {
		return err
	}
	img := g.ImagePath()
	if img == "" {
		log.Info("registry cache storage: plain directory (no disk image)", "dir", g.Dir, "cap", g.Storage.Cap)
		return os.Chown(g.Dir, int(uid), int(gid))
	}
	limit, err := config.ParseSize(g.Storage.Limit)
	if err != nil || limit <= 0 {
		return errors.New("registryCache.storage.cap: hard needs an explicit registryCache.storage.limit (the default depends on free space and would change the image size on every start); set the limit, or storage.image: none")
	}
	sizeMB := (limit + 1<<20 - 1) >> 20
	action, err := mountCacheImage(g, img, sizeMB, log)
	if err != nil {
		return err
	}
	if err := chownTree(g.Dir, int(uid), int(gid)); err != nil {
		return err
	}
	if err := os.Chmod(g.Dir, 0o750); err != nil {
		return err
	}
	_ = os.RemoveAll(filepath.Join(g.Dir, "lost+found"))
	dio, derr := diskimg.DirectIO(g.Dir) // also switches a device attached by an older version
	log.Info("registry cache storage: disk image "+action, "image", img, "dir", g.Dir, "sizeMB", sizeMB, "preallocate", g.Storage.Preallocate, "directIO", dio)
	if !dio {
		log.Warn("registry cache image: loop device without direct I/O (writes are cached twice, slower); the kernel refused it for this backing file system", "dir", g.Dir, "err", derr)
	}
	return nil
}

// mountCacheImage creates/grows and mounts the cache disk image at g.Dir. A
// plain-directory cache from before (first image, dir not a mount) is moved
// aside and copied into the image; on failure it is put back so the service
// still works.
func mountCacheImage(g config.RegistryCacheConfig, img string, sizeMB int64, log *slog.Logger) (string, error) {
	_, statErr := os.Stat(img)
	var old legacyCache
	if errors.Is(statErr, os.ErrNotExist) && !isMountpoint(g.Dir) {
		if err := old.moveAside(g.Dir); err != nil {
			return "", err
		}
	}
	action, err := diskimg.Ensure(diskimg.System, diskimg.Image{File: img, Mount: g.Dir, SizeMB: sizeMB,
		Preallocate: g.Storage.Preallocate, NoExec: true})
	if err != nil {
		old.restore(g.Dir)
		return "", fmt.Errorf("registry cache image %s: %w", img, err)
	}
	// The mount must be real (and visible to us): copying into an unmounted
	// dir would silently leave the cache on the host disk.
	if !isMountpoint(g.Dir) {
		old.restore(g.Dir)
		return "", fmt.Errorf("%s is not mounted at %s after setup (running in a private mount namespace? use runbox-registry-cache-storage.service, not ExecStartPre=+ of the sandboxed unit)", img, g.Dir)
	}
	return action, old.copyInto(g.Dir, log)
}

// legacyCache is a non-empty plain cache dir moved aside ("" = none).
type legacyCache string

func (l *legacyCache) moveAside(dir string) error {
	if ents, _ := os.ReadDir(dir); len(ents) == 0 {
		return nil
	}
	aside := dir + ".pre-image"
	if err := os.Rename(dir, aside); err != nil {
		return fmt.Errorf("move existing cache aside: %w", err)
	}
	*l = legacyCache(aside)
	return os.MkdirAll(dir, 0o750)
}

func (l legacyCache) restore(dir string) {
	if l != "" {
		_ = os.Remove(dir)
		_ = os.Rename(string(l), dir)
	}
}

func (l legacyCache) copyInto(dir string, log *slog.Logger) error {
	if l == "" {
		return nil
	}
	out, err := exec.Command("cp", "-a", string(l)+"/.", dir+"/").CombinedOutput()
	if err != nil {
		return fmt.Errorf("copy existing cache into the image: %v: %s (old cache kept at %s)", err, strings.TrimSpace(string(out)), l)
	}
	if err := os.RemoveAll(string(l)); err != nil {
		log.Warn("old cache dir not removed", "dir", string(l), "err", err)
	}
	log.Info("existing cache moved into the disk image", "from", string(l))
	return nil
}

// chownTree chowns the mount point and, when the cache is new or was moved
// in, everything below (cheap: only top-level dirs need it otherwise).
func chownTree(root string, uid, gid int) error {
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Name() == "lost+found" && d.IsDir() {
			return filepath.SkipDir
		}
		return os.Lchown(p, uid, gid)
	})
}

// mountinfoPath is /proc/self/mountinfo (a variable for tests).
var mountinfoPath = "/proc/self/mountinfo"

func isMountpoint(dir string) bool {
	b, err := os.ReadFile(mountinfoPath)
	if err != nil {
		return false
	}
	clean := filepath.Clean(dir)
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) > 4 && f[4] == clean {
			return true
		}
	}
	return false
}

// cacheRules builds per-image rules (rfc GHA-010) from config; nil without
// rules (then the plain defaults apply, as before).
func cacheRules(gc config.RegistryCacheConfig) *regcache.Rules {
	def := regcache.Settings{Rule: regcache.DefaultRule, MaxAge: gc.Eviction.MaxAge.Duration, StaleOnError: gc.StaleOnError,
		StaleMaxAge: gc.StaleMaxAge.Duration, UpstreamTimeout: gc.UpstreamTimeout.Duration, Cache: true}
	r := &regcache.Rules{Default: def}
	for i, c := range gc.Rules {
		x := regcache.Rule{Name: regcache.RuleName(i, c.Match), Match: regexp.MustCompile(c.Match), StaleOnError: c.StaleOnError}
		if c.Eviction != nil {
			x.Pin = c.Eviction.Pin
			if c.Eviction.MaxAge != nil {
				x.MaxAge = c.Eviction.MaxAge.Duration
			}
		}
		if c.StaleMaxAge != nil {
			x.StaleMaxAge = c.StaleMaxAge.Duration
		}
		if c.UpstreamTimeout != nil {
			x.UpstreamTimeout = c.UpstreamTimeout.Duration
		}
		if c.Cache != nil && !*c.Cache {
			x.NoCache = true
		}
		r.List = append(r.List, x)
	}
	return r
}

// ruleWarnings: settings that can't do what they seem to (rfc GHA-010).
func ruleWarnings(gc config.RegistryCacheConfig) []string {
	var out []string
	for i, c := range gc.Rules {
		maxAge := gc.Eviction.MaxAge.Duration
		pin := false
		if c.Eviction != nil {
			pin = c.Eviction.Pin
			if c.Eviction.MaxAge != nil {
				maxAge = c.Eviction.MaxAge.Duration
			}
		}
		stale := gc.StaleMaxAge.Duration
		if c.StaleMaxAge != nil {
			stale = c.StaleMaxAge.Duration
		}
		on := gc.StaleOnError
		if c.StaleOnError != nil {
			on = *c.StaleOnError
		}
		if on && !pin && stale > maxAge {
			out = append(out, fmt.Sprintf("rules[%d] (%s): staleMaxAge %s > maxAge %s: images are deleted after maxAge since last use, so the effective outage window is %s",
				i, c.Match, stale, maxAge, maxAge))
		}
		for j := 0; j < i; j++ {
			if gc.Rules[j].Match == c.Match {
				out = append(out, fmt.Sprintf("rules[%d] (%s) never applies: rules[%d] has the same match", i, c.Match, j))
			}
		}
	}
	return out
}

func humanMap(m map[string]int64) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = regcache.HumanBytes(v)
	}
	return out
}
