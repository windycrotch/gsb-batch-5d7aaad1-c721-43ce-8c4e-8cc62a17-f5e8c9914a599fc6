// runbox (formerly gha-scaleset): GitHub Actions runner scale set backed by ephemeral, Sysbox-isolated
// Docker containers. One container per job; each has its own dockerd.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"github.com/bigbadbyte/runbox/internal/hostpaths"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	dockerbackend "github.com/bigbadbyte/runbox/internal/runtime/docker"
	hostrt "github.com/bigbadbyte/runbox/internal/runtime/host"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/dnsfwd"
	_ "github.com/bigbadbyte/runbox/internal/driver/github" // registers driver "github"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/privdrop"
	"github.com/bigbadbyte/runbox/internal/regcache"
	"github.com/bigbadbyte/runbox/internal/runtime"
)

var version = "dev"

// helperMode: this binary is also every host runner's sandbox helper (rfc
// GHA-017; started by systemd as `runbox host-runner-sandbox <spec>`).
// Also the first thing a dropped child of a serving root parent does: lock
// itself down (rfc GHA-026), before any other code runs.
func helperMode() {
	if len(os.Args) > 1 && os.Args[1] == hostrt.HelperArg {
		os.Exit(hostrt.Helper(os.Args[2:]))
	}
	if err := privdrop.LockDownChild(); err != nil {
		fmt.Fprintln(os.Stderr, "lock down:", err)
		os.Exit(1)
	}
}

func main() {
	helperMode()
	fs, f := newFlagSet()
	m, args := parseMode(os.Args[1:])
	if !m.cache && !m.dns {
		bootstrapFetch(args) // rfc GHA-029: config.src fetched into -config first
	}
	res, err := loadConfig(fs.Parse, f, args, m.cache || m.dns)
	switch {
	case *f.showVersion:
		fmt.Println(version)
		return
	case *f.printSchema:
		os.Stdout.Write(config.Schema())
		return
	case err != nil:
		fatalConfig(err)
	}
	if m.cache {
		os.Exit(runCacheMode(res, m))
	}
	if m.dns {
		os.Exit(runDNSMode(res, m))
	}
	if err := selectProfiles(res, *f.only); err != nil {
		fatalConfig(err)
	}
	if *f.printCfg {
		for _, d := range config.Deprecations() { // stderr: the dump on stdout stays a valid config
			fmt.Fprintln(os.Stderr, "warning: deprecated config:", d)
		}
		fmt.Print(config.Dump(res))
		return
	}
	oneShot(res, f)
	os.Exit(runDaemon(res, f, args))
}

// bootstrapFetch (rfc GHA-029 phase 1): with config.src (CLI/env only),
// fetch the document into -config before it is read. Skipped in the
// dropped child (the root parent fetched) and for -version/-print-schema.
func bootstrapFetch(args []string) {
	if privdrop.IsChild() {
		return
	}
	fs, f := newFlagSet()
	cs, cfgPath, skip := sourceArgs(fs, f, args)
	if skip || cs.Src.Type == "" {
		return
	}
	if err := fetchAtStart(context.Background(), cs, cfgPath, newLogger("info", "text")); err != nil {
		fatalConfig(err)
	}
}

// sourceArgs: the config source settings from env and the command line
// only (the file may not exist yet; it can't set them anyway).
func sourceArgs(fs *flag.FlagSet, f *cliFlags, args []string) (config.ConfigSource, string, bool) {
	args = config.RenameDeprecatedArgs(args)
	args, _, _ = config.ExtractAuxArgs(args)
	args, _, _ = config.RootVolumeArgs(args)
	_ = fs.Parse(args)
	if *f.showVersion || *f.printSchema {
		return config.ConfigSource{}, "", true
	}
	c := config.Default()
	_ = config.ApplyEnv(c, os.LookupEnv)
	_ = f.apply(c)
	return c.ConfigSource, *f.cfgPath, false
}

// runCacheMode runs a registry cache subcommand; returns the exit code.
func runCacheMode(res *config.Resolved, m mode) int {
	if m.cacheKey != "" {
		v, err := cacheValue(res, m.cacheKey)
		if err != nil {
			fatalConfig(err)
		}
		fmt.Println(v)
		return 0
	}
	log := newLogger(res.LogLevel, res.LogFormat)
	warnDeprecations(log)
	if m.storage {
		if err := prepareCacheStorage(res, log, m.storageOwner); err != nil {
			fmt.Fprintln(os.Stderr, "registry-cache-storage:", err)
			return 1
		}
		return 0
	}
	if err := runRegistryCache(res, log); err != nil {
		fmt.Fprintln(os.Stderr, "registry-cache:", err)
		return 1
	}
	return 0
}

// runDNSMode runs a DNS forwarder subcommand; returns the exit code.
func runDNSMode(res *config.Resolved, m mode) int {
	if m.dnsKey != "" {
		v, err := dnsValue(res, m.dnsKey)
		if err != nil {
			fatalConfig(err)
		}
		fmt.Println(v)
		return 0
	}
	if err := runDNS(res, newLogger(res.LogLevel, res.LogFormat)); err != nil {
		fmt.Fprintln(os.Stderr, "dns:", err)
		return 1
	}
	return 0
}

func warnDeprecations(log *slog.Logger) {
	for _, d := range config.Deprecations() {
		log.Warn("deprecated config", "note", d)
	}
}

// runDaemon: root setup (and privilege drop), the metrics endpoint, then all
// profiles; returns the exit code.
func runDaemon(res *config.Resolved, f *cliFlags, args []string) int {
	lvl := new(slog.LevelVar)
	log := newLeveledLogger(lvl, res.LogLevel, res.LogFormat)
	logStart(log)
	warnDeprecations(log)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	restart := false
	ctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()
	configureHostRuntime(res) // before the helper (setup) and the backends start
	d := &daemon{res: res, log: log, checkOnly: *f.check, killBusy: *f.killBusy, deleteSet: *f.delete}
	if !d.deleteSet {
		if code, done := d.setup(ctx, *f.cfgPath, args); done {
			return code
		}
	}
	if privdrop.IsChild() && usesHostRuntime(res) {
		useHelper()
	}
	if !d.checkOnly && !d.deleteSet {
		if err := d.startServing(ctx, lvl, f, args, func() { restart = true; cancelAll() }); err != nil {
			log.Error("metrics listener", "err", err)
			return 1
		}
	}
	if err := d.runAll(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("fatal", "err", err)
		return 1
	}
	if restart {
		log.Info("restarting for a config change (busy runners keep running and are adopted)")
		return restartCode
	}
	return 0
}

// setup: rfc GHA-009 privileged setup, then (with user:) re-run unprivileged.
// done = the process should exit with code (setup failed, or the
// unprivileged child ran and finished).
func (d *daemon) setup(ctx context.Context, cfgPath string, args []string) (code int, done bool) {
	engine, err := dockerbackend.NewDocker()
	if err != nil {
		d.log.Error("docker client", "err", err)
		return 1, true
	}
	if d.slices, err = rootPhase(ctx, engine, d.res, d.log, d.checkOnly); err != nil {
		d.log.Error("setup", "err", err)
		return 1, true
	}
	if !d.checkOnly {
		if code, dropped := dropPrivileges(d.res, d.log, cfgPath, args); dropped {
			return code, true
		}
	}
	logCaps(d.log)
	return 0, false
}

// startServing: the metrics endpoint and the config reload wiring (a
// running daemon only: not -check / -delete-scaleset).
func (d *daemon) startServing(ctx context.Context, lvl *slog.LevelVar, f *cliFlags, args []string, restart func()) error {
	if d.res.MetricsListen != "" {
		if err := d.serveMetrics(ctx); err != nil {
			return err
		}
	}
	d.wireReload(ctx, *f.cfgPath, args, lvl, restart)
	return nil
}

func (d *daemon) serveMetrics(ctx context.Context) error {
	d.rec = metrics.New(version, metricsOptions(d.res.Metrics))
	if d.res.RegistryCache.Enabled {
		gwReg := prometheus.NewRegistry()
		gwReg.MustRegister(metrics.NewRegistryCacheCollector(regcache.NewClient(d.res.RegistryCache.Control)))
		d.rec.AddSegment("registry_cache", gwReg)
	}
	if d.res.DNS.Enabled && anyForwarder(d.res) {
		dnsReg := prometheus.NewRegistry()
		dnsReg.MustRegister(metrics.NewDNSCollector(dnsfwd.NewControlClient(d.res.DNS.Control)))
		d.rec.AddSegment("dns", dnsReg)
	}
	addr, err := d.rec.Serve(ctx, d.res.MetricsListen, d.log)
	if err != nil {
		return err
	}
	d.log.Info("metrics listening", "addr", addr, "paths", "/metrics /healthz /readyz")
	return nil
}

func selectProfiles(res *config.Resolved, only string) error {
	if only == "" {
		return nil
	}
	want := map[string]bool{}
	for _, n := range strings.Split(only, ",") {
		want[strings.TrimSpace(n)] = true
	}
	var keep []config.Profile
	for _, p := range res.Profiles {
		if want[p.ID] {
			keep = append(keep, p)
			delete(want, p.ID)
		}
	}
	if len(want) > 0 {
		var miss []string
		for n := range want {
			miss = append(miss, n)
		}
		return fmt.Errorf("-profile: unknown or inactive profile(s) %s (active: %s)", strings.Join(miss, ","), strings.Join(res.Names(), ","))
	}
	res.Profiles = keep
	return nil
}

// stateDir is where the daemon keeps small state files: systemd's
// $STATE_DIRECTORY (StateDirectory= of the unit), else /var/lib/runbox
// (/var/lib/gha-scaleset on a host upgraded from 0.2x, rfc RBX-001) if
// writable, else none (state kept in memory only).
func stateDir() string {
	if d := os.Getenv("STATE_DIRECTORY"); d != "" {
		return d // systemd created it
	}
	d := hostpaths.Host.Pick("", "/var/lib/runbox", "/var/lib/gha-scaleset")
	if err := os.MkdirAll(d, 0o700); err == nil {
		return d
	}
	return ""
}

// runDir is the daemon's runtime dir (RuntimeDirectory=, kept across
// restarts): staging mounts and the config document.
func runDir() string {
	return hostpaths.Host.Pick(os.Getenv("RUNTIME_DIRECTORY"), "/run/runbox", "/run/gha-scaleset")
}

func newLogger(level, format string) *slog.Logger {
	return newLeveledLogger(new(slog.LevelVar), level, format)
}

// newLeveledLogger: the level lives in lvl, so logLevel reloads live.
func newLeveledLogger(lvl *slog.LevelVar, level, format string) *slog.Logger {
	_ = lvl.UnmarshalText([]byte(level))
	opts := &slog.HandlerOptions{Level: lvl}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}

// oneShot handles the flags that act on profiles and exit
// (-delete-scaleset runs through the daemon; -sticky-reset here).
func oneShot(res *config.Resolved, f *cliFlags) {
	if (*f.delete || *f.stickyReset || *f.volumeRollback != "") && *f.only == "" {
		fatalConfig(errors.New("-delete-scaleset, -sticky-reset and -volume-rollback need an explicit -profile list"))
	}
	if *f.stickyReset {
		os.Exit(stickyReset(res))
	}
	if *f.volumeRollback != "" {
		os.Exit(volumeRollback(res, *f.volumeRollback, os.Stderr))
	}
}

// stickyReset drops the kept state of every selected sticky profile.
func stickyReset(res *config.Resolved) int {
	code := 0
	for _, p := range res.Profiles {
		if !p.Run.Sticky.Enabled {
			fmt.Fprintf(os.Stderr, "profile %s: runner.sticky is off, nothing to reset\n", p.ID)
			continue
		}
		key := runtime.OwnerKey(p.ID, p.Config.Name)
		b, err := backendOf(p.Run.Runtime)
		if err == nil {
			if sr, ok := b.(runtime.StickyResetter); ok {
				err = sr.StickyReset(context.Background(), key)
			} else {
				err = fmt.Errorf("runtime %s keeps no state", p.Run.Runtime)
			}
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "profile %s: %v\n", p.ID, err)
			code = 1
			continue
		}
		fmt.Printf("profile %s: sticky state %s dropped\n", p.ID, key)
	}
	return code
}

// logStart: the first line of every daemon start (and of its dropped
// child): which build this is and the runner image it defaults to.
func logStart(log *slog.Logger) {
	role := "daemon"
	if privdrop.IsChild() {
		role = "daemon (dropped child)"
	}
	log.Info(brand.Name+" starting", "version", version, "role", role, "defaultRunnerImage", config.DefaultRunnerImage)
}
