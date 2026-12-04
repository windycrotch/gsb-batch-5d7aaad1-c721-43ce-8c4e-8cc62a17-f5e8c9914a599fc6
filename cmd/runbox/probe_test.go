package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/regcache"
)

// probeCache against an in-process registry cache (no upstream registries needed:
// no profile routes a registry, so it checks control socket + /v2/ only).
func TestProbeCacheControlAndAPI(t *testing.T) {
	dir := t.TempDir()
	st, _ := regcache.OpenStore(filepath.Join(dir, "cache"), nil)
	rs := regcache.NewRunners()
	gw := regcache.New(regcache.Options{}, rs, st)
	pub, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "ctl.sock")
	ctl, err := regcache.ListenUnix(sock, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	s1 := &http.Server{Handler: regcache.Public(gw, rs)}
	s2 := &http.Server{Handler: regcache.Control(rs, gw, st, nil)}
	go func() { _ = s1.Serve(pub) }()
	go func() { _ = s2.Serve(ctl) }()
	t.Cleanup(func() { s1.Close(); s2.Close() })

	res := &config.Resolved{RegistryCache: config.RegistryCacheConfig{Enabled: true, Listen: pub.Addr().String(), Control: sock}}
	if err := probeCache(context.Background(), res, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if rs.Len() != 0 {
		t.Fatal("probe token left registered")
	}
	res.RegistryCache.Control = filepath.Join(dir, "missing.sock")
	if err := probeCache(context.Background(), res, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("missing control socket must fail the probe")
	}
}
