package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"time"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/netfw"
	"github.com/bigbadbyte/runbox/internal/rebind"
)

// networkGatherer reads the runner network (runtime.Docker; faked in tests).
type networkGatherer interface {
	GatherNetwork(ctx context.Context, name string) (netfw.Inputs, error)
}

// runnerGateway is the detected runner network (rfc GHA-020): its gateway
// IP is where the DNS forwarder and the registry cache listen with auto.
type runnerGateway struct {
	ip     netip.Addr
	subnet netip.Prefix
}

// detectGateway resolves auto listen addresses in every start path. The
// root phase already did it (and created the network if needed); the
// unprivileged child and a non-root daemon read the existing network
// through the Docker API (docker group), which needs no privileges.
func (d *daemon) detectGateway(ctx context.Context, dk networkGatherer) error {
	nets := networks(d.res)
	if len(nets) == 0 {
		return nil
	}
	in, err := dk.GatherNetwork(ctx, nets[0])
	if err != nil {
		return fmt.Errorf("runner network %s: %w", nets[0], err)
	}
	if !in.NetworkExists {
		return fmt.Errorf("runner network %s does not exist (the daemon creates it when it starts as root)", nets[0])
	}
	h, err := netfw.Detect(in)
	if err != nil {
		return fmt.Errorf("runner network %s: %w", nets[0], err)
	}
	d.gwy = runnerGateway{ip: h.Gateway, subnet: h.Subnet}
	d.res.ResolveListen(h.Gateway)
	return nil
}

// listenTargets are the services whose listen address the daemon
// announces: control socket and resolved address.
func (d *daemon) listenTargets() map[string]rebind.Listen {
	out := map[string]rebind.Listen{}
	subnet := ""
	if d.gwy.subnet.IsValid() {
		subnet = d.gwy.subnet.String()
	}
	if d.res.DNS.Enabled && anyForwarder(d.res) && config.ListenHost(d.res.DNS.Listen) != "" {
		out[d.res.DNS.Control] = rebind.Listen{Addr: d.res.DNS.Listen, Subnet: subnet}
	}
	if d.res.RegistryCache.Enabled && config.ListenHost(d.res.RegistryCache.Listen) != "" {
		out[d.res.RegistryCache.Control] = rebind.Listen{Addr: d.res.RegistryCache.Listen, Subnet: subnet}
	}
	return out
}

// announceListen tells each service where to listen; returns the first
// error per socket (a service that's down gets it at the next round).
func (d *daemon) announceListen(ctx context.Context) map[string]error {
	errs := map[string]error{}
	for sock, l := range d.listenTargets() {
		actx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := rebind.Announce(actx, sock, l); err != nil {
			errs[sock] = err
		}
		cancel()
	}
	return errs
}

// announceLoop re-announces every 30s (a restarted service binds again);
// logs only on changes per socket.
func (d *daemon) announceLoop(ctx context.Context, log *slog.Logger) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	down := map[string]bool{}
	for {
		d.announceLoopRound(ctx, log, down)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (d *daemon) announceLoopRound(ctx context.Context, log *slog.Logger, down map[string]bool) map[string]error {
	errs := d.announceListen(ctx)
	for sock, l := range d.listenTargets() {
		switch err := errs[sock]; {
		case err != nil && !down[sock]:
			log.Warn("can't tell a service where to listen; runners use their fallback until it is back", "socket", sock, "addr", l.Addr, "err", err)
			down[sock] = true
		case err == nil && down[sock]:
			log.Info("service listening again", "socket", sock, "addr", l.Addr)
			down[sock] = false
		}
	}
	return errs
}
