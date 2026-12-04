package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/dnsfwd"
	"github.com/bigbadbyte/runbox/internal/rebind"
)

// runDNS is `runbox dns`: the runner DNS forwarder service (rfc
// GHA-018, unit runbox-dns). It reads the same config as the daemon, needs no
// Docker access and only CAP_NET_BIND_SERVICE (port 53).
func runDNS(res *config.Resolved, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return serveDNS(ctx, res, log)
}

// subnetOf: the announced runner subnet, else the /24 of the listen
// address (netfw creates runner networks as /24s).
func subnetOf(l rebind.Listen) netip.Prefix {
	if p, err := netip.ParsePrefix(l.Subnet); err == nil {
		return p.Masked()
	}
	ap, err := netip.ParseAddrPort(l.Addr)
	if err != nil {
		return netip.Prefix{}
	}
	p, _ := ap.Addr().Prefix(24)
	return p
}

// serveDNS runs the forwarder until ctx ends. With dns.listen: auto it
// starts with only its control socket and binds where the daemon tells it
// (or where it was told last time, rfc GHA-020).
func serveDNS(ctx context.Context, res *config.Resolved, log *slog.Logger) error {
	d := res.DNS
	if !d.Enabled {
		return errors.New("dns.enabled is false")
	}
	list, err := dnsfwd.NewServerList(d.Upstreams, dnsfwd.HostSource(hostDNSOf), 30*time.Second)
	if err != nil {
		return err
	}
	if upstreamOverride != nil {
		list = upstreamOverride
	}
	fw := newForwarder(ctx, res, list, log)
	ctl, err := dnsfwd.ListenUnix(d.Control, 0o660)
	if err != nil {
		return fmt.Errorf("dns.control: %w", err)
	}
	mux := http.NewServeMux()
	dnsfwd.ControlRoutes(mux, fw.r.res, fw.r.clients)
	fw.binder.Routes(mux)
	ctlSrv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = ctlSrv.Serve(ctl) }()
	fw.start(d, list)
	<-ctx.Done()
	fw.binder.Close()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = ctlSrv.Shutdown(sctx)
	_ = os.Remove(d.Control)
	log.Info("DNS forwarder stopped")
	return nil
}

// forwarder is the running DNS forwarder: resolver, admitted subnet, binder.
type forwarder struct {
	ctx    context.Context
	r      resolver
	log    *slog.Logger
	binder *rebind.Binder
	subnet atomic.Pointer[netip.Prefix]
}

func newForwarder(ctx context.Context, res *config.Resolved, list *dnsfwd.ServerList, log *slog.Logger) *forwarder {
	f := &forwarder{ctx: ctx, log: log}
	f.subnet.Store(&netip.Prefix{})
	f.r = newResolver(res, func(ip netip.Addr) bool { return f.subnet.Load().Contains(ip) }, list, log)
	f.binder = rebind.New(f.bind, rebind.StatePath())
	return f
}

// bind serves DNS on l (Binder's BindFunc); the admitted subnet follows.
func (f *forwarder) bind(l rebind.Listen) (io.Closer, error) {
	udp, tcp, err := dnsfwd.Listen(f.ctx, l.Addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", l.Addr, err)
	}
	sub := subnetOf(l)
	f.subnet.Store(&sub)
	sctx, stop := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = (&dnsfwd.Server{H: f.r.res}).Serve(sctx, udp, tcp)
	}()
	f.r.res.Stats().SetListening(l.Addr)
	f.log.Info("DNS forwarder listening", "listen", l.Addr, "udpSockets", len(udp), "subnet", sub)
	return rebind.CloserFunc(func() error {
		stop()
		<-done // sockets closed: the address is free again
		f.r.res.Stats().SetListening("")
		return nil
	}), nil
}

// start binds the configured address, else the remembered one, else waits
// for the daemon's announcement; logs the upstreams once.
func (f *forwarder) start(d config.DNSConfig, list *dnsfwd.ServerList) {
	servers := list.Servers()
	f.log.Info("DNS forwarder started", "listen", d.Listen, "upstreams", strings.Join(servers, ","),
		"timeout", d.Timeout.Duration, "attempts", d.Attempts, "cacheEntries", d.Cache.MaxEntries)
	switch len(servers) {
	case 0:
		f.log.Warn("no upstream DNS servers found (dns.upstreams: host found none in the host's resolver files); every query fails until there are")
	case 1:
		f.log.Warn("a single upstream DNS server: the forwarder retries it but can't fail over; add one to dns.upstreams", "server", servers[0])
	}
	startListen(f.binder, d.ListenSpec(), "dns.listen", f.log)
}

// upstreamOverride replaces the configured upstreams (tests only: a fake
// upstream on loopback, which dns.upstreams rightly refuses).
var upstreamOverride *dnsfwd.ServerList

// resolver is the forwarder's resolver and client map.
type resolver struct {
	res     *dnsfwd.Resolver
	clients *dnsfwd.Clients
}

// newResolver wires the config into a dnsfwd.Resolver; unknown runner
// addresses get the root runner config's AAAA policy. inSubnet admits the
// runner subnet (registered runners are admitted anyway).
func newResolver(res *config.Resolved, inSubnet func(netip.Addr) bool, list *dnsfwd.ServerList, log *slog.Logger) resolver {
	d := res.DNS
	def := dnsfwd.Client{Profile: config.RootMetricsName, AAAA: dnsfwd.PolicyOnlyIfNoA}
	if len(res.Profiles) > 0 {
		id := metricsID(res.Profiles[0])
		def = dnsfwd.Client{Profile: id.Profile, ScaleSet: id.ScaleSet, Driver: id.Driver, AAAA: res.Profiles[0].Run.DNS.AAAA}
	}
	clients := dnsfwd.NewClients(def)
	r := dnsfwd.NewResolver(dnsfwd.Options{
		Admit:     func(ip netip.Addr) bool { return inSubnet(ip) || clients.Known(ip) },
		HostProbe: isHostAddr,
		Servers:   list.Servers,
		Retry:     dnsfwd.RetryConfig{Timeout: d.Timeout.Duration, Attempts: d.Attempts},
		Cache: dnsfwd.CacheConfig{MaxEntries: d.Cache.MaxEntries, MinTTL: d.Cache.MinTTL.Duration, MaxTTL: d.Cache.MaxTTL.Duration,
			NegativeTTL: d.Cache.NegativeTTL.Duration, ServeStale: d.Cache.ServeStale.Duration},
		Clients: clients,
	})
	r.Stats().SetUpstreams(list.Servers())
	list.OnChange = func(old, cur []string) {
		r.Flush()
		r.Stats().UpstreamsChanged(cur)
		log.Info("upstream DNS servers changed; cache flushed", "from", strings.Join(old, ","), "to", strings.Join(cur, ","))
	}
	return resolver{res: r, clients: clients}
}

// isHostAddr: ip is one of this host's own addresses (re-read per call;
// only the probe path asks, once per daemon start).
func isHostAddr(ip netip.Addr) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if h, ok := netip.AddrFromSlice(n.IP); ok && h.Unmap() == ip {
				return true
			}
		}
	}
	return false
}

// probeDNS checks the forwarder: control socket, then one lookup through
// the runner-facing address (for -check and startup).
func probeDNS(ctx context.Context, res *config.Resolved) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := dnsfwd.NewControlClient(res.DNS.Control).Stats(ctx); err != nil {
		return fmt.Errorf("control socket %s: %w", res.DNS.Control, err)
	}
	rc, n, err := dnsfwd.Probe(ctx, res.DNS.Listen, "github.com")
	if err != nil {
		return fmt.Errorf("lookup via %s: %w", res.DNS.Listen, err)
	}
	if rc != "NOERROR" || n == 0 {
		return fmt.Errorf("lookup of github.com via %s: %s, %d addresses", res.DNS.Listen, rc, n)
	}
	return nil
}

// dnsValue returns one resolved dns setting for shell helpers.
func dnsValue(res *config.Resolved, key string) (string, error) {
	d := res.DNS
	switch key {
	case "dns.enabled":
		return fmt.Sprint(d.Enabled && anyForwarder(res)), nil
	case "dns.listen":
		return d.Listen, nil // "auto" unless set: the daemon announces the address
	case "dns.control":
		return d.Control, nil
	case "dns.port":
		return fmt.Sprint(d.ListenSpec().Addr.Port()), nil
	}
	return "", fmt.Errorf("unknown dns key %q", key)
}
