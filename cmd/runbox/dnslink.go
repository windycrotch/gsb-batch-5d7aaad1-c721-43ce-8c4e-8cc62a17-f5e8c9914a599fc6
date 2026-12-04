package main

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/dnsfwd"
)

// dnsControl is the forwarder control client the link needs (faked in tests).
type dnsControl interface {
	Register(ctx context.Context, ip netip.Addr, c dnsfwd.Client) error
	Unregister(ctx context.Context, ip netip.Addr) error
	Sync(ctx context.Context, all map[netip.Addr]dnsfwd.Client) error
}

// ipLookup returns a runner container's address on the runner network.
type ipLookup func(ctx context.Context, container, network string) (netip.Addr, error)

// dnsLink is the daemon side of the runner DNS forwarder (rfc GHA-018):
// registers each runner's IP with its runner config (AAAA policy, metrics
// labels) and re-syncs the whole set every 30s (forwarder restarts,
// re-adopted runners). nil = no forwarder; all methods are nil-safe.
type dnsLink struct {
	c       dnsControl
	ip      ipLookup
	network string
	log     *slog.Logger

	mu      sync.Mutex
	clients map[string]linkedRunner // container id -> runner
}

type linkedRunner struct {
	ip netip.Addr
	cl dnsfwd.Client
}

// newDNSLink returns nil when no runner config uses the forwarder.
func newDNSLink(res *config.Resolved, c dnsControl, ip ipLookup, log *slog.Logger) *dnsLink {
	if !res.DNS.Enabled || !anyForwarder(res) {
		return nil
	}
	return &dnsLink{c: c, ip: ip, network: networkOf(res), log: log.With("component", "dns-link"), clients: map[string]linkedRunner{}}
}

func anyForwarder(res *config.Resolved) bool {
	for _, p := range res.Profiles {
		if p.Run.UsesForwarder() {
			return true
		}
	}
	return false
}

func networkOf(res *config.Resolved) string {
	if n := networks(res); len(n) > 0 {
		return n[0]
	}
	return ""
}

// observer returns the scaler lifecycle hook for profile p (nil when p's
// runners don't use the forwarder).
func (l *dnsLink) observer(p config.Profile) *dnsObserver {
	if l == nil || !p.Run.UsesForwarder() {
		return nil
	}
	id := metricsID(p)
	return &dnsObserver{l: l, cl: dnsfwd.Client{Profile: id.Profile, ScaleSet: id.ScaleSet, Driver: id.Driver, AAAA: p.Run.DNS.AAAA}}
}

// dnsObserver implements scaler.LifecycleObserver for one profile.
type dnsObserver struct {
	l  *dnsLink
	cl dnsfwd.Client
}

// Started registers the new runner's IP. A failure only means its queries
// count as unknown (root's AAAA policy) until the next sync.
func (o *dnsObserver) Started(ctx context.Context, _, container string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ip, err := o.l.ip(ctx, container, o.l.network)
	if err != nil {
		o.l.log.Debug("runner address unknown; registered at the next sync", "container", short(container), "err", err)
		return
	}
	o.l.mu.Lock()
	o.l.clients[container] = linkedRunner{ip: ip, cl: o.cl}
	o.l.mu.Unlock()
	if err := o.l.c.Register(ctx, ip, o.cl); err != nil {
		o.l.log.Debug("register runner with the DNS forwarder", "ip", ip, "err", err)
	}
}

// Gone unregisters a removed runner.
func (o *dnsObserver) Gone(_, container string) {
	o.l.mu.Lock()
	r, ok := o.l.clients[container]
	delete(o.l.clients, container)
	o.l.mu.Unlock()
	if ok {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = o.l.c.Unregister(ctx, r.ip)
	}
}

// syncOnce pushes the full set of runners.
func (l *dnsLink) syncOnce(ctx context.Context) error {
	l.mu.Lock()
	all := make(map[netip.Addr]dnsfwd.Client, len(l.clients))
	for _, r := range l.clients {
		all[r.ip] = r.cl
	}
	l.mu.Unlock()
	return l.c.Sync(ctx, all)
}

// syncLoop re-syncs every 30s; logs only on state changes (up <-> down).
func (l *dnsLink) syncLoop(ctx context.Context) {
	if l == nil {
		return
	}
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	up := true
	for {
		err := l.syncOnce(ctx)
		switch {
		case err != nil && up:
			l.log.Warn("DNS forwarder unreachable; runners resolve through the fallback (runner.dns.fallback) until it is back", "err", err)
			up = false
		case err == nil && !up:
			l.log.Info("DNS forwarder reachable again; runner addresses re-synced")
			up = true
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// runnerDNS is the DNS list of profile p's runner containers: the
// forwarder, then (fallback) the host's upstreams runners may reach; nil
// with use: host (Docker's default).
func runnerDNS(p config.Profile, d config.DNSConfig, hostDNS []netip.Addr) []string {
	if !p.Run.UsesForwarder() || !d.Enabled {
		return nil
	}
	host, _, err := net.SplitHostPort(d.Listen)
	if err != nil {
		return nil
	}
	out := []string{host}
	if p.Run.DNS.Fallback {
		for _, ip := range hostDNS {
			out = append(out, ip.String())
		}
	}
	return out
}

// short is the first 12 characters of a container id.
func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
