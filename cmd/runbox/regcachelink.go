package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/regcache"
	"github.com/bigbadbyte/runbox/internal/scaler"
)

// cacheLink is the daemon side of the registry cache (rfc GHA-006): one
// control-socket client for all profiles, and a periodic re-sync of every
// live runner token (after a registry cache restart, or if a register call failed).
// A nil *cacheLink means "no registry cache"; all methods are nil-safe.
type cacheLink struct {
	c      *regcache.Client
	listen string
	log    *slog.Logger

	mu      sync.Mutex
	scalers []*scaler.Scaler
}

func newCacheLink(res *config.Resolved, log *slog.Logger) *cacheLink {
	if !res.RegistryCache.Enabled {
		return nil
	}
	return &cacheLink{c: regcache.NewClient(res.RegistryCache.Control), listen: res.RegistryCache.Listen, log: log.With("component", "registry-cache-link")}
}

func (g *cacheLink) url() string {
	if g == nil {
		return ""
	}
	return "http://" + g.listen
}

// client returns the control client for a profile that routes registries
// through the registry cache (nil otherwise: that profile's runners pull directly).
func (g *cacheLink) client(p config.Profile) scaler.RegistryCache {
	if g == nil || len(p.Run.Registries) == 0 {
		return nil
	}
	return g.c
}

func (g *cacheLink) registries(p config.Profile) []string {
	if g == nil {
		return nil
	}
	out := make([]string, 0, len(p.Run.Registries))
	for _, r := range p.Run.Registries {
		out = append(out, regcache.NormRegistry(r))
	}
	return out
}

func (g *cacheLink) track(s *scaler.Scaler) (untrack func()) {
	if g == nil {
		return func() {}
	}
	g.mu.Lock()
	g.scalers = append(g.scalers, s)
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		for i, x := range g.scalers {
			if x == s {
				g.scalers = append(g.scalers[:i:i], g.scalers[i+1:]...)
				return
			}
		}
	}
}

// syncOnce pushes the full set of live runner tokens to the registry cache.
func (g *cacheLink) syncOnce(ctx context.Context) error {
	g.mu.Lock()
	scs := append([]*scaler.Scaler{}, g.scalers...)
	g.mu.Unlock()
	toks := []string{}
	for _, s := range scs {
		toks = append(toks, s.CacheTokens()...)
	}
	return g.c.Sync(ctx, toks)
}

// syncLoop re-syncs every 30s; logs only on state changes (up <-> down).
func (g *cacheLink) syncLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	up := true
	for {
		err := g.syncOnce(ctx)
		switch {
		case err != nil && up:
			g.log.Warn("registry cache unreachable; runners pull directly from registries until it is back", "err", err)
			up = false
		case err == nil && !up:
			g.log.Info("registry cache reachable again; runner tokens re-synced")
			up = true
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// probeCache checks the control socket and the runner-facing API: it
// registers a throwaway token, asks for the /v2/ ping and (if any profile
// routes a registry) a manifest HEAD of a tiny public image, then unregisters.
func probeCache(ctx context.Context, res *config.Resolved, log *slog.Logger) error {
	c := regcache.NewClient(res.RegistryCache.Control)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := c.Stats(ctx); err != nil {
		return fmt.Errorf("control socket %s: %w", res.RegistryCache.Control, err)
	}
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	tok := "probe-" + base64.RawURLEncoding.EncodeToString(b)
	if err := c.Register(ctx, tok); err != nil {
		return err
	}
	defer func() { _ = c.Unregister(context.WithoutCancel(ctx), tok) }()
	base := "http://" + res.RegistryCache.Listen
	hc := &http.Client{Timeout: 15 * time.Second}
	get := func(method, url string) (int, error) {
		req, _ := http.NewRequestWithContext(ctx, method, url, nil)
		req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json")
		resp, err := hc.Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	}
	if code, err := get(http.MethodGet, base+"/v2/"); err != nil || code != 200 {
		return fmt.Errorf("runner API %s/v2/: %d %v", base, code, err)
	}
	probe := map[string]string{"docker.io": "library/busybox/manifests/latest", "ghcr.io": "containerd/busybox/manifests/1.36"}
	for _, p := range res.Profiles {
		for _, r := range p.Run.Registries {
			path, ok := probe[regcache.NormRegistry(r)]
			if !ok {
				continue
			}
			code, err := get(http.MethodHead, base+"/v2/r/"+tok+"/"+regcache.NormRegistry(r)+"/"+path)
			if err != nil || code != 200 {
				return fmt.Errorf("pull probe %s via the registry cache: %d %v", r, code, err)
			}
			log.Debug("registry cache pull probe ok", "registry", r)
			return nil // one registry is enough to prove the path
		}
	}
	return nil
}
