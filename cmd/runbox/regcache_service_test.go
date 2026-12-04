package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/rebind"
)

func cacheRes(t *testing.T) *config.Resolved {
	t.Helper()
	dir := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	c := config.Default()
	g := c.RegistryCache
	g.Enabled, g.Listen, g.Dir, g.Control = true, addr, filepath.Join(dir, "cache"), filepath.Join(dir, "ctl.sock")
	g.Storage.Cap, g.Storage.Limit, g.Storage.Image = "soft", "1GiB", "none"
	c.Run.Registries = []string{"docker.io", "ghcr.io", "docker.io"}
	return &config.Resolved{RegistryCache: g, Profiles: []config.Profile{{ID: "default", Config: c}}}
}

// The registry cache service as `gha-scaleset registry-cache` runs it: the
// public API answers, the control socket reports stats, it stops on ctx and
// saves its metadata.
func TestServeRegistryCache(t *testing.T) {
	res := cacheRes(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveRegistryCache(ctx, res, slog.New(slog.DiscardHandler)) }()
	var resp *http.Response
	var err error
	for i := 0; i < 100; i++ {
		if resp, err = http.Get("http://" + res.RegistryCache.Listen + "/v2/"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("public API never came up: %v", err)
	}
	resp.Body.Close()
	ctl := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", res.RegistryCache.Control)
	}}}
	r, err := ctl.Get("http://c/stats")
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]int64
	_ = json.NewDecoder(r.Body).Decode(&st)
	r.Body.Close()
	if st["limitBytes"] != 1<<30 {
		t.Errorf("stats limitBytes=%d, want the configured 1GiB", st["limitBytes"])
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("service did not stop")
	}
	if _, err := os.Stat(res.RegistryCache.Control); !os.IsNotExist(err) {
		t.Error("control socket left behind")
	}
}

func TestServeRegistryCacheErrors(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	res := cacheRes(t)
	res.RegistryCache.Enabled = false
	if err := serveRegistryCache(context.Background(), res, log); err == nil || !strings.Contains(err.Error(), "enabled is false") {
		t.Fatalf("disabled: %v", err)
	}
	// rfc GHA-020: a busy listen address is no longer fatal: the service runs
	// on its control socket, logs the error and waits for the daemon's
	// announcement (it may move the address). GET /listen says it isn't bound.
	res = cacheRes(t)
	busy, _ := net.Listen("tcp", "127.0.0.1:0")
	defer busy.Close()
	res.RegistryCache.Listen = busy.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	buf := &syncBuf{}
	go func() { done <- serveRegistryCache(ctx, res, slog.New(slog.NewTextHandler(buf, nil))) }()
	waitFor(t, func() bool { return strings.Contains(buf.String(), "can't listen on registryCache.listen") })
	if st := listenStatus(t, res.RegistryCache.Control); st.Bound {
		t.Fatalf("busy port: must not claim to be bound: %+v", st)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	res = cacheRes(t)
	res.Profiles[0].Config.Run.Registries = nil
	if regs := cacheRegistries(res, log); len(regs) != 0 {
		t.Fatalf("no registries: %v", regs)
	}
	if regs := cacheRegistries(cacheRes(t), log); strings.Join(regs, ",") != "docker.io,ghcr.io" {
		t.Fatalf("registries: union, normalised, sorted, deduplicated: %v", regs)
	}
}

func TestCacheValue(t *testing.T) {
	res := cacheRes(t)
	for key, want := range map[string]string{
		"registryCache.enabled":             "true",
		"registryCache.dir":                 res.RegistryCache.Dir,
		"gateway.listen":                    res.RegistryCache.Listen, // < 0.6.0 name
		"registryCache.control":             res.RegistryCache.Control,
		"registryCache.storage.image":       "none",
		"registryCache.storage.imagePath":   "",
		"registryCache.storage.preallocate": "false",
		"registryCache.storage.limitBytes":  "1073741824",
	} {
		if got, err := cacheValue(res, key); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", key, got, err, want)
		}
	}
	_, port, _ := net.SplitHostPort(res.RegistryCache.Listen)
	if got, _ := cacheValue(res, "registryCache.port"); got != port {
		t.Errorf("port %q", got)
	}
	if _, err := cacheValue(res, "dir"); err == nil {
		t.Error("unknown key must fail")
	}
}

func TestCacheStorageHelpers(t *testing.T) {
	if total, free := fsSize(t.TempDir()); total <= 0 || free <= 0 || free > total {
		t.Fatalf("fsSize %d %d", total, free)
	}
	if total, _ := fsSize("/does/not/exist"); total != 0 {
		t.Fatal("missing dir")
	}
	if !isMountpoint("/") || isMountpoint(t.TempDir()) {
		t.Fatal("isMountpoint")
	}
	if h := humanMap(map[string]int64{"a": 2048}); h["a"] == "" {
		t.Fatal("humanMap")
	}
	// legacy cache dir moved aside, restored on failure, copied in on success
	dir := filepath.Join(t.TempDir(), "cache")
	_ = os.MkdirAll(dir, 0o750)
	_ = os.WriteFile(filepath.Join(dir, "blob"), []byte("x"), 0o640)
	var old legacyCache
	if err := old.moveAside(dir); err != nil || old == "" {
		t.Fatalf("moveAside: %v %q", err, old)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatal("dir must be empty after moving aside")
	}
	old.restore(dir)
	if b, _ := os.ReadFile(filepath.Join(dir, "blob")); string(b) != "x" {
		t.Fatal("restore lost the old cache")
	}
	_ = old.moveAside(dir)
	if err := old.copyInto(dir, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "blob")); string(b) != "x" {
		t.Fatal("copyInto lost the old cache")
	}
	if _, err := os.Stat(string(old)); !os.IsNotExist(err) {
		t.Fatal("old dir must be removed after copying")
	}
	var none legacyCache
	if err := none.moveAside(t.TempDir()); err != nil || none != "" {
		t.Fatal("empty dir is not moved")
	}
	none.restore(dir) // no-op
	if err := none.copyInto(dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := chownTree(dir, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareCacheStorageNeedsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root this would set up real storage")
	}
	err := prepareCacheStorage(cacheRes(t), slog.New(slog.DiscardHandler), "nobody")
	if err == nil || !strings.Contains(err.Error(), "must run as root") {
		t.Fatalf("%v", err)
	}
}

// listenStatus asks a service's control socket GET /listen.
func listenStatus(t *testing.T, sock string) rebind.Status {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	var st rebind.Status
	for i := 0; i < 100; i++ {
		r, err := c.Get("http://c/listen")
		if err == nil {
			_ = json.NewDecoder(r.Body).Decode(&st)
			r.Body.Close()
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("control socket never answered")
	return st
}

// auto: the cache starts unbound and binds where the daemon announces.
func TestRegistryCacheAutoListen(t *testing.T) {
	res := cacheRes(t)
	addr := res.RegistryCache.Listen
	res.RegistryCache.Listen = "auto"
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveRegistryCache(ctx, res, slog.New(slog.DiscardHandler)) }()
	if st := listenStatus(t, res.RegistryCache.Control); st.Bound {
		t.Fatalf("auto: unbound until announced: %+v", st)
	}
	if err := rebind.Announce(ctx, res.RegistryCache.Control, rebind.Listen{Addr: addr}); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://" + addr + "/v2/")
	if err != nil {
		t.Fatalf("announced address not served: %v", err)
	}
	resp.Body.Close()
	if st := listenStatus(t, res.RegistryCache.Control); !st.Bound || st.Addr != addr || st.Source != rebind.SourceDaemon {
		t.Fatalf("status %+v", st)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
