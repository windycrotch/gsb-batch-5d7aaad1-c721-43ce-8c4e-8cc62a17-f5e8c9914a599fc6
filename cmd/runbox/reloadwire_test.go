package main

import (
	"context"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/configuration"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/diskimg"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/scaler"
)

// rfc GHA-029: the in-process reload wiring end to end, without docker: the
// -config file changes, SIGHUP triggers a reload, the effective tree
// changes, the log level follows, and a restart-class key asks for a
// restart.

func TestStartReloadEndToEnd(t *testing.T) {
	key := writeTestKey(t)
	base := "url: https://github.com/x\nname: ci\napp: {clientID: Iv1, installationID: 1, privateKeyFile: " + key + "}\nmaxRunners: 2\n"
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	_ = os.WriteFile(cfg, []byte(base), 0o600)
	args := []string{"-config", cfg}
	res, err := docResolver(args)([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	var restarts atomic.Int32
	lvl := new(slog.LevelVar)
	d := &daemon{res: res, log: discard(), rec: metrics.New("t")}
	d.budget = scaler.NewBudget(5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.wireReload(ctx, cfg, args, lvl, func() { restarts.Add(1) })
	sup := newSupervisor(ctx, d)
	d.onSupervisor(sup)

	write := func(b string) {
		_ = os.WriteFile(cfg, []byte(b), 0o600)
		_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
	}
	write(base + "logLevel: debug\n")
	waitUntil(t, func() bool { return lvl.Level() == slog.LevelDebug })
	if restarts.Load() != 0 {
		t.Fatal("a live key must not restart")
	}
	write(base + "logLevel: debug\nlogFormat: json\n")
	waitUntil(t, func() bool { return restarts.Load() == 1 })
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func TestDocSourceForChild(t *testing.T) {
	t.Setenv(envDocFile, "/run/gha-scaleset/config/document.yaml")
	src, err := docSourceFor(config.ConfigSource{}, "/etc/x.yaml", discard())
	if err != nil || src.Name() != "file:/etc/x.yaml" {
		t.Fatalf("not a child: the owned source: %v %v", src, err)
	}
	t.Setenv("RUNBOX_DROPPED", "1")
	if src, _ := docSourceFor(config.ConfigSource{}, "/etc/x.yaml", discard()); !strings.HasSuffix(src.Name(), "document.yaml") {
		t.Fatalf("child reads the parent's copy: %s", src.Name())
	}
}

func TestSourceArgs(t *testing.T) {
	t.Setenv("RUNBOX_CONFIG_SRC_SECRET", "tok")
	fs, f := newFlagSet()
	cs, path, skip := sourceArgs(fs, f, []string{"-config", "/etc/c.yaml", "--config.src.type", "git",
		"--config.src.url", "https://github.com/o/cfg", "--aux.x.maxRunners", "1", "--volumes.shared.hostPath", "/s"})
	if skip || path != "/etc/c.yaml" || cs.Src.Type != "git" || cs.Src.Secret != "tok" || cs.Src.URL != "https://github.com/o/cfg" {
		t.Fatalf("%+v %s %v", cs, path, skip)
	}
	fs, f = newFlagSet()
	if _, _, skip := sourceArgs(fs, f, []string{"-version"}); !skip {
		t.Fatal("-version skips the fetch")
	}
}

func TestRestartKeys(t *testing.T) {
	a := &config.Resolved{LogFormat: "text"}
	resolve := func(y string) *config.Resolved {
		key := writeTestKey(t)
		r, err := docResolver(nil)([]byte("url: https://github.com/x\napp: {clientID: Iv1, installationID: 1, privateKeyFile: " + key + "}\n" + y))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	_ = a
	if k := restartKeys(resolve(""), resolve("minRunners: 1\nmaxRunners: 2\n")); len(k) != 0 {
		t.Fatalf("live keys: %v", k)
	}
	if k := restartKeys(resolve(""), resolve("logFormat: json\n")); len(k) == 0 || k[0] != "logFormat" {
		t.Fatalf("restart key: %v", k)
	}
}

// Removing (or adding) a profile is topology, never a restart, even though
// its restart-class keys appear in the diff (found live, 2026-11-17).
func TestRestartKeysIgnoreAddedRemovedProfiles(t *testing.T) {
	key := writeTestKey(t)
	base := "url: https://github.com/x\nname: a\napp: {clientID: Iv1, installationID: 1, privateKeyFile: " + key + "}\n"
	withB := base + "aux:\n  b:\n    url: https://github.com/x\n    name: b\n    maxRunners: 1\n"
	a, err := docResolver(nil)([]byte(withB))
	if err != nil {
		t.Fatal(err)
	}
	b, err := docResolver(nil)([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if k := restartKeys(a, b); len(k) != 0 {
		t.Fatalf("removing aux b: %v", k)
	}
	if k := restartKeys(b, a); len(k) != 0 {
		t.Fatalf("adding aux b: %v", k)
	}
	if k := restartOnly([]string{"profiles.a.limits.cpus", "user"}, map[string]bool{"a": true}, map[string]bool{"a": true}); len(k) != 2 {
		t.Fatalf("existing profile's restart key still counts: %v", k)
	}
	if got := treeProfiles(configuration.NewStatic(a.Tree())); !got["b"] || !got["default"] {
		t.Fatalf("treeProfiles: %v", got)
	}
}

func TestLoadFuncAdapter(t *testing.T) {
	var n int
	l := loadFunc(func(context.Context) error { n++; return nil })
	if l.Load(context.Background()) != nil || n != 1 || l.Get("x") != "" || l.Has("x") || l.Keys("*") != nil {
		t.Fatal("adapter")
	}
	if _, err := l.Set("a", 1); err == nil {
		t.Fatal("read-only")
	}
	if _, err := l.Remove("a"); err == nil {
		t.Fatal("read-only")
	}
	if l.Sub("a") != nil || l.Snapshot() != nil {
		t.Fatal("no views")
	}
	l.OnChange(nil, nil)()
	if _, ok := l.Value("x"); ok {
		t.Fatal("no values")
	}
	_ = configuration.AnyKey
}

func TestScrubSourceSecret(t *testing.T) {
	for _, n := range []string{"RUNBOX_CONFIG_SRC_SECRET", "GHA_SCALESET_CONFIG_SRC_SECRET"} {
		t.Setenv(n, "tok")
	}
	scrubSourceSecret()
	for _, n := range []string{"RUNBOX_CONFIG_SRC_SECRET", "GHA_SCALESET_CONFIG_SRC_SECRET"} {
		if _, ok := os.LookupEnv(n); ok {
			t.Fatalf("%s still in the environment the child inherits", n)
		}
	}
}

// rfc GHA-029 §4: per-profile keys that reach the root phase restart too,
// although their own class is live or profile (found reviewing, 2026-11-17).
func TestRootShapeCatchesDerivedChanges(t *testing.T) {
	key := writeTestKey(t)
	base := "url: https://github.com/x\nname: a\napp: {clientID: Iv1, installationID: 1, privateKeyFile: " + key + "}\n"
	res := func(y string) *config.Resolved {
		if !strings.Contains(y, "\nrunner: {") && !strings.HasPrefix(y, "runner: {") {
			y = "runner: {allowedRuntimes: [sysbox-runc, host]}\n" + y
		}
		r, err := docResolver(nil)([]byte(base + y))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	a := res("")
	for name, y := range map[string]string{
		"first host-runtime profile (privilege helper)": "aux:\n  h:\n    url: https://github.com/x\n    name: h\n    runner: {runtime: host}\n",
		"registry mirror (firewall port)":               "runner: {allowedRuntimes: [sysbox-runc, host], registryMirror: \"http://10.213.0.1:5000\"}\n",
		"a volume (capabilities)":                       "volumes: {shared: {hostPath: /srv/x}}\n",
	} {
		if k := rootShapeChanged(a, res(y)); len(k) == 0 {
			t.Errorf("%s: no restart", name)
		}
	}
	// a plain extra sysbox profile changes nothing root-level
	if k := rootShapeChanged(a, res("aux:\n  b:\n    url: https://github.com/x\n    name: b\n")); len(k) != 0 {
		t.Errorf("plain added profile: %v", k)
	}
	if k := rootShapeChanged(a, res("minRunners: 1\nmaxRunners: 3\n")); len(k) != 0 {
		t.Errorf("live keys: %v", k)
	}
}

// "auto" listen addresses resolved at start must not read as a change on
// reload (found live, 2026-11-17: every reload restarted the daemon).
func TestReloadKeepsResolvedListen(t *testing.T) {
	key := writeTestKey(t)
	base := "url: https://github.com/x\nname: a\napp: {clientID: Iv1, installationID: 1, privateKeyFile: " + key + "}\n" +
		"registryCache: {enabled: true, listen: auto, dir: /srv/x, storage: {limit: 1GiB}}\nrunner: {registries: [docker.io]}\n"
	running, err := docResolver(nil)([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	running.ResolveListen(netip.MustParseAddr("10.213.0.1")) // as the daemon does at start
	next, err := withGateway(docResolver(nil), running)([]byte(base + "minRunners: 1\nmaxRunners: 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if k := rootShapeChanged(running, next); len(k) != 0 {
		t.Fatalf("a live change restarts: %v", k)
	}
	if next.RegistryCache.Listen != "10.213.0.1:5500" {
		t.Fatalf("reloaded auto listen: %q", next.RegistryCache.Listen)
	}
	if _, ok := runningGateway(&config.Resolved{}); ok {
		t.Fatal("no resolved listen: no gateway")
	}
}

// A SIGHUP sent right after onSIGHUP returns must reach the trigger, never
// Go's default action (exit). The 0.19.0 release CI died with "signal:
// hangup" because the handler was registered in a goroutine that hadn't
// run yet when the end-to-end test sent its first SIGHUP.
func TestOnSIGHUPRegisteredOnReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan struct{}, 1)
	onSIGHUP(ctx, func() { got <- struct{}{} })
	_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP not delivered to the trigger")
	}
}

// Config with pointer fields (registryCache.rules) resolved twice must not
// read as a root change (0.19.0 prod: every reload restarted).
func TestRootShapeStableWithPointers(t *testing.T) {
	key := writeTestKey(t)
	doc := "url: https://github.com/x\nname: a\napp: {clientID: Iv1, installationID: 1, privateKeyFile: " + key + "}\n" +
		"registryCache: {enabled: true, listen: \"10.213.0.1:5500\", dir: /srv/x, storage: {limit: 1GiB, cap: hard}, " +
		"rules: [{match: '^ghcr\\.io/', eviction: {maxAge: 14d}, staleOnError: true}]}\nrunner: {registries: [ghcr.io]}\n"
	a, err := docResolver(nil)([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	b, err := docResolver(nil)([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if k := rootShapeChanged(a, b); len(k) != 0 {
		t.Fatalf("same config read twice differs: %v", k)
	}
}

// A raised volumes.<name>.source.clone.image.size grows the image in the
// running daemon (no restart); moving the image asks for a restart.
func TestReloadGrowsCloneImage(t *testing.T) {
	key := writeTestKey(t)
	vol := func(size, file string) string {
		return "volumes:\n  dockerdata:\n    mountPath: /var/lib/docker\n    source:\n      clone:\n        uri: /srv/gha/docker\n        image: {size: " + size + ", file: " + file + "}\n"
	}
	base := "url: https://github.com/x\nname: ci\napp: {clientID: Iv1, installationID: 1, privateKeyFile: " + key + "}\nmaxRunners: 2\n"
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	_ = os.WriteFile(cfg, []byte(base+vol("10GiB", "/srv/gha/docker.img")), 0o600)
	args := []string{"-config", cfg}
	res, err := docResolver(args)([]byte(base + vol("10GiB", "/srv/gha/docker.img")))
	if err != nil {
		t.Fatal(err)
	}
	prev := growImage
	t.Cleanup(func() { growImage = prev })
	var grown atomic.Int64
	growImage = func(im diskimg.Image) (string, error) { grown.Store(im.SizeMB); return "grown", nil }
	var restarts atomic.Int32
	d := &daemon{res: res, log: discard(), rec: metrics.New("t")}
	d.budget = scaler.NewBudget(5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.wireReload(ctx, cfg, args, new(slog.LevelVar), func() { restarts.Add(1) })
	d.onSupervisor(newSupervisor(ctx, d))
	write := func(b string) {
		_ = os.WriteFile(cfg, []byte(b), 0o600)
		_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
	}
	write(base + vol("30GiB", "/srv/gha/docker.img"))
	waitUntil(t, func() bool { return grown.Load() == 30<<10 })
	if restarts.Load() != 0 {
		t.Fatal("a size change must not restart")
	}
	write(base + vol("30GiB", "/srv/gha/moved.img"))
	waitUntil(t, func() bool { return restarts.Load() == 1 })
}
