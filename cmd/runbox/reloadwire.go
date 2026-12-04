package main

import (
	"context"
	"github.com/bigbadbyte/runbox/internal/brand"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bigbadbyte/runbox/internal/configuration"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/privdrop"
)

// Reload wiring (rfc GHA-029 §5, §6).
//
// Without user: one process: the document source (the -config file, or
// git in phase 3), the reloader, and the supervisor.
//
// With user: the root parent owns the source and its secret. On every
// change it resolves the document (the existing checks), then:
//   - only live/profile/topology keys changed: writes the new document to
//     docFile (root-owned dir, child-readable 0640) and sends SIGHUP to the
//     child, which reloads from docFile in-process;
//   - a restart-class key changed (root phase: firewall, slices, user:,
//     helper policy, other services): stops the child gracefully (busy
//     runners are left running) and runs the root phase and the child
//     again (exit code restartCode, systemd restarts the unit).
// The child never sees the source or its secret.

// restartCode: exit code asking systemd (Restart=always) for a new start.
const restartCode = 75

// envDocFile: in the child, the document the parent keeps current.
const envDocFile = brand.EnvPrefix + "CONFIG_DOC"

// docSourceFor: the document source of this process: in a dropped child
// the copy the root parent keeps current; else the owned source.
func docSourceFor(cs config.ConfigSource, cfgPath string, log *slog.Logger) (configuration.Source, error) {
	if f := os.Getenv(envDocFile); f != "" && privdrop.IsChild() {
		return configuration.FileSource{Path: f}, nil
	}
	src, _, err := ownedDocSource(cs, cfgPath, log)
	return src, err
}

// docResolver resolves a document exactly as loadConfig resolves -config:
// defaults < document < env < flags; aux and volume overrides from env and
// the original CLI arguments.
func docResolver(args []string) resolveDoc {
	return func(doc []byte) (*config.Resolved, error) {
		fs, f := newFlagSet()
		_, rest := parseMode(args)
		return loadDocConfig(fs.Parse, f, rest, doc)
	}
}

// startReload sets up the document reloader for a running daemon (child or
// single process) and its triggers: the interval and SIGHUP.
func (d *daemon) startReload(ctx context.Context, cfgPath string, args []string, interval time.Duration) *reloader {
	log := d.log.With("component", "config")
	src, err := docSourceFor(d.res.ConfigSource, cfgPath, log)
	if err != nil {
		log.Error("config reload disabled: source", "err", err)
		src = fileSource(cfgPath)
	}
	doc := configuration.NewReloadable(configuration.WithWholeSource(src), configuration.WithLogger(log))
	if err := doc.Load(ctx); err != nil {
		d.log.Warn("config reload: initial read failed; reloads retry", "err", err)
	}
	rl := newReloader(doc, withGateway(docResolver(args), d.res), d.res, log)
	rl.obs = d.rec
	ld := configuration.NewReloader(loadFunc(rl.load), interval, timeoutOr(d.res.ConfigSource))
	onSIGHUP(ctx, ld.Trigger) // registered before startReload returns
	go ld.Run(ctx)
	d.restartOnRootKeys(rl)
	return rl
}

// wireReload: once the profiles run, start the reloader, subscribe the
// supervisor and the live log level; restart asks for a graceful restart.
func (d *daemon) wireReload(ctx context.Context, cfgPath string, args []string, lvl *slog.LevelVar, restart func()) {
	d.requestRestart = restart
	d.onSupervisor = func(s *supervisor) {
		rl := d.startReload(ctx, cfgPath, args, d.res.ConfigSource.Interval.Duration)
		s.subscribe(rl)
		rl.effective.OnChange([]string{"logLevel"}, func(configuration.Change) {
			_ = lvl.UnmarshalText([]byte(rl.current().LogLevel))
		})
		rl.effective.OnChange([]string{"profiles"}, func(c configuration.Change) {
			if changedImageSize(c.Keys) {
				growCloneImages(rl.current(), d.log)
			}
		})
	}
}

// restartOnRootKeys: a change of a restart-class key can't be applied by
// this (possibly dropped) process: ask for a graceful restart.
func (d *daemon) restartOnRootKeys(rl *reloader) {
	started := rl.current() // what this process's root phase was built from
	rl.effective.OnChange([]string{configuration.AnyKey}, func(c configuration.Change) {
		keys := restartOnly(c.Keys, treeProfiles(c.Old), treeProfiles(c.New))
		for _, k := range rootShapeChanged(started, rl.current()) {
			keys = append(keys, "root:"+k)
		}
		if len(keys) > 0 && d.requestRestart != nil {
			d.log.Warn("config reload: these keys need a restart (root phase or another service); restarting gracefully, busy runners keep running",
				"keys", strings.Join(keys, ","))
			d.requestRestart()
		}
	})
}

// withGateway: a reloaded config gets its "auto" listen addresses
// resolved with the same runner-network gateway as the running one (rfc
// GHA-020), so an unchanged setting doesn't read as a change. The gateway
// is the one the running config was resolved with (its listen host).
func withGateway(resolve resolveDoc, running *config.Resolved) resolveDoc {
	return func(doc []byte) (*config.Resolved, error) {
		r, err := resolve(doc)
		if err != nil {
			return nil, err
		}
		if gw, ok := runningGateway(running); ok {
			r.ResolveListen(gw)
		}
		return r, nil
	}
}

// runningGateway: the gateway the running config's auto listens resolved to.
func runningGateway(r *config.Resolved) (netip.Addr, bool) {
	for _, l := range []string{r.RegistryCache.Listen, r.DNS.Listen} {
		if h := config.ListenHost(l); h != "" {
			if a, err := netip.ParseAddr(h); err == nil {
				return a, true
			}
		}
	}
	return netip.Addr{}, false
}

// treeProfiles: the profile ids in an effective tree.
func treeProfiles(c configuration.Reader) map[string]bool {
	out := map[string]bool{}
	for _, k := range c.Keys("profiles.*") {
		rest := strings.TrimPrefix(k, "profiles.")
		id, _, _ := strings.Cut(rest, ".")
		out[id] = true
	}
	return out
}

// loadFunc adapts a load function to configuration.Configuration for the
// module's Reloader (only Load is used).
type loadFunc func(ctx context.Context) error

func (f loadFunc) Load(ctx context.Context) error { return f(ctx) }

func (loadFunc) Get(string) string                                    { return "" }
func (loadFunc) Value(string) (any, bool)                             { return nil, false }
func (loadFunc) Has(string) bool                                      { return false }
func (loadFunc) Keys(string) []string                                 { return nil }
func (loadFunc) Set(string, any) (any, error)                         { return nil, configuration.ErrReadOnly }
func (loadFunc) Remove(string) (any, error)                           { return nil, configuration.ErrReadOnly }
func (loadFunc) Sub(string) configuration.Configuration               { return nil }
func (loadFunc) Snapshot() configuration.Configuration                { return nil }
func (loadFunc) OnChange([]string, func(configuration.Change)) func() { return func() {} }

// onSIGHUP calls trigger on every SIGHUP (systemctl reload) until ctx
// ends. The handler is registered before it returns (a SIGHUP arriving
// right after must not hit Go's default action, which ends the process);
// the loop runs in its own goroutine.
func onSIGHUP(ctx context.Context, trigger func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				trigger()
			}
		}
	}()
}

// changedImageSize: a reload changed some cloned volume's image size (any
// volume name).
func changedImageSize(keys []string) bool {
	for _, k := range keys {
		if strings.Contains(k, ".volumes.") && strings.HasSuffix(k, ".source.clone.image.size") {
			return true
		}
	}
	return false
}
