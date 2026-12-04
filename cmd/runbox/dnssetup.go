package main

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/bigbadbyte/runbox/internal/dnsfwd"
	"github.com/bigbadbyte/runbox/internal/hostnet"
	"github.com/bigbadbyte/runbox/internal/netfw"
	"github.com/bigbadbyte/runbox/internal/runtime"
)

// hostDNSOf reads the host's upstream DNS (runners' fallback); a variable so
// tests don't read the real /etc.
var hostDNSOf = hostnet.HostDNS

// setupDNS creates the forwarder link (rfc GHA-018) and its drift check.
func (d *daemon) setupDNS(ctx context.Context, rt runtime.Backend) {
	d.hostDNS = hostDNSOf()
	lookup := func(context.Context, string, string) (netip.Addr, error) {
		return netip.Addr{}, errors.New("runtime has no container addresses")
	}
	if a, ok := rt.(runtime.Addresser); ok {
		lookup = func(ctx context.Context, id, network string) (netip.Addr, error) {
			return a.Addr(ctx, runtime.Handle{Backend: rt.Name(), ID: id}, network)
		}
	}
	d.dns = newDNSLink(d.res, dnsfwd.NewControlClient(d.res.DNS.Control), lookup, d.log)
	if d.dns == nil {
		return
	}
	go d.dns.syncLoop(ctx)
	go d.firewallCheckLoop(ctx, netfw.IPTables)
	if len(d.hostDNS) == 1 {
		d.log.Warn("the host has a single upstream DNS server; the forwarder retries it but can't fail over (add a second one to dns.upstreams or the host's resolver)",
			"server", d.hostDNS[0])
	}
}

// firewallCheckLoop checks every dns.checkInterval that the runner firewall
// still opens the forwarder's port (another daemon on the same runner
// network rewrites the chain from its own config, rfc GHA-015). It warns on
// change and exports runbox_dns_firewall_ok; it never re-adds rules.
func (d *daemon) firewallCheckLoop(ctx context.Context, run netfw.Runner) {
	gw, ok := d.dnsGateway()
	if !ok {
		return
	}
	var want []netfw.Rule
	for _, p := range dnsHostPorts(d.res, gw.String()) {
		want = append(want, netfw.HostPortRule(gw, p))
	}
	t := time.NewTicker(d.res.DNS.CheckInterval.Duration)
	defer t.Stop()
	okBefore := true
	for {
		miss, err := netfw.Missing(run, want)
		switch {
		case err != nil:
			d.checkUnavailable(err)
			return // can't read the firewall (unprivileged): unknown, not "missing"
		case len(miss) > 0 && okBefore:
			d.log.Warn("runner firewall no longer lets runners reach the DNS forwarder (another runbox on this runner network rewrote it? rfc GHA-015); runners use the fallback; restart runbox to restore",
				"missing", len(miss), "chain", netfw.ChainHost)
		case len(miss) == 0 && !okBefore:
			d.log.Info("runner firewall opens the DNS forwarder again")
		}
		d.rec.SetDNSFirewallOK(len(miss) == 0)
		okBefore = len(miss) == 0
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// checkUnavailable: the firewall can't be read from here (the dropped
// daemon has no CAP_NET_ADMIN). Not a failure; the forwarder's
// silent_clients metric covers runners that can't reach it.
func (d *daemon) checkUnavailable(err error) {
	d.log.Info("DNS forwarder firewall check off: can't read the runner firewall as this user (runbox_dns_silent_clients shows runners that can't reach the forwarder)",
		"err", err)
}

// dnsGateway is the forwarder's listen IP (the runner bridge IP).
func (d *daemon) dnsGateway() (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(d.res.DNS.Listen)
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr(), true
}
